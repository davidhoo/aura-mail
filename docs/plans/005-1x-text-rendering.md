# 005 — 外接非视网膜屏（1x）邮件正文文字发虚修复

关联 Issue：[#11 外接非视网膜屏（1x）上邮件正文文字发虚/「长毛」](https://github.com/liuweifeng/aura-mail/issues/11)

## 目标

- 修复外接 1x 非视网膜屏上邮件正文与界面文字发虚、笔画变细的问题。
- Retina（2x）屏保持原有灰度平滑观感。
- 不破坏界面缩放、字体设置、右键浮层/坐标换算、打印与 PDF 导出；兼容用户已保存的界面缩放偏好。

## 范围

- 前端：`src/index.css`、`index.html`、`src/components/MailDetailPane.tsx`、`src/utils/mailReaderTools.ts`。
- Go：`main.go`（显式固定主窗口默认页面缩放并关闭手势/滚轮缩放）、`main_test.go`（新增回归测试）。

## 决策

### A. 根因与实测（WKWebView，`devicePixelRatio=1` vs `2`）

- **主因：无条件 `-webkit-font-smoothing: antialiased`**。除 `src/index.css` 与正文 iframe 样式外，`index.html` 的 `body` 还带有 Tailwind `antialiased` 类，导致全局与正文都强制关闭 macOS CoreText 的系统字体平滑（LCD 次像素抗锯齿与笔画加重），退化为纯灰度抗锯齿。1x 屏每个 CSS px 只有 1 个物理像素，字形发细、边缘发虚；2x 屏每 CSS px 有 4 个物理像素，差异不明显。
  - 实测 1x：`antialiased` 使实心深色像素减少约 25%、总墨水减少约 15%、中间灰边缘占比（mid/dark）从 1.38 升至 1.85；2x 下相对变化明显更小。
- **`text-rendering: optimizeLegibility`**：开启额外字距/连字调整，在 1x 下可能引入分数像素定位；实测对当前示例字形无可见收益，统一恢复默认 `auto`（直接移除声明）。
- **CSS `zoom`（界面缩放）**：实测 WKWebView 的 `zoom` 按缩放后字号重新排版并矢量栅格化，并非位图重采样；`0.94 / 1.07 / 1.14` 与等效字号、以及 zoom 容器内 iframe 的深浅像素统计均一致，未发现额外模糊。因此保留现有 `#root { zoom }` 与全部界面缩放预设，不改变已保存偏好与浮层坐标换算。
- **WebView 页面缩放**：`RoleZoomIn/Out/ResetZoom` 默认从 100% 开始且不随窗口持久化；`Page.SetZoomFactor` 在 1x 下改变的是有效 `devicePixelRatio`。仍显式声明主窗口 `ZoomFactor: 1`、关闭 `PinchZoom` / `ZoomControl`，保留菜单三个缩放角色（`⌘0` 可重置回 100%）。
- **正文 iframe 透明背景**：子像素抗锯齿要求不透明绘制背景；正文 iframe 原先 `background: transparent` 且父容器为半透明 `bg-white/80`，1x 下会进一步退化为灰度抗锯齿。正文 iframe 文档与正文渲染容器改为不透明白底，让系统字体平滑在 1x 生效。

### B. 修复方案

- 全局样式：移除无条件的 `-webkit-font-smoothing: antialiased`、`-moz-osx-font-smoothing: grayscale` 与 `text-rendering: optimizeLegibility`，仅在 `@media (min-resolution: 2dppx)` 下启用灰度平滑。
- 移除 `index.html` 的 `body.antialiased` 类。
- 正文 iframe：移除无条件平滑与 `optimizeLegibility`，仅在 `2dppx` 下启用灰度平滑；`html, body` 使用不透明白底；正文渲染区容器使用 `bg-white`。
- 打印模板：将 `-webkit-font-smoothing` 收敛到 `@media screen and (min-resolution: 2dppx)`，不影响打印/PDF 输出。
- 主窗口选项：`main.go` 抽出 `buildMainWindowOptions()`，显式设置 `Page: PageOptions{ZoomFactor: 1, PinchZoom: false, ZoomControl: false}`；`main_test.go` 验证菜单缩放角色（含 `RoleResetZoom`）与主窗口默认 100% 缩放。

## 步骤

1. 用原生 WKWebView 在 1x/2x 下对比 `antialiased`、`optimizeLegibility`、CSS `zoom`（0.94/1.07/1.14）、iframe 与页面缩放，确认主因并量化。
2. 修改全局/iframe/打印字体平滑与正文背景，移除 `body.antialiased`。
3. 固定主窗口默认页面缩放并补 Go 单测。
4. 运行构建、静态检查与完整测试，复核 1x/2x 计算样式与媒体查询。

## 验证

- `pnpm build`
- `pnpm mygo:build`
- `go vet ./...`
- `go test -race -count=1 ./...`
- 原生 WKWebView 1x/2x 验证：`min-resolution: 2dppx` 在 1x 为 false、2x 为 true；计算样式 `-webkit-font-smoothing` 1x 为默认 `auto`、2x 为 `antialiased`；1x 下移除 `antialiased` 后深色笔画与系统平滑恢复，2x 保持原观感。
