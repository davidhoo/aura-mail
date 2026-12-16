# 004 — 右键菜单与全站浮层层叠修复、统一右键菜单组件

关联 Issue：[#5 右键菜单：修复 WebView 默认菜单泄露与浮层层叠/裁剪，规划统一右键菜单](https://github.com/liuweifeng/aura-mail/issues/5)

## 目标

- 消除主界面空白处右键泄露 WebView 默认菜单（`返回 / 重新加载 / 检查元素` 等浏览器项）。
- 修复自定义右键菜单与全站浮层（下拉、popover、modal、toast 等）被 `backdrop-filter` / `overflow-hidden` / 层叠上下文困住、遮挡或裁剪的问题。
- 建立全站统一的浮层 Portal 与 z-index 层级表。
- 抽出统一右键菜单组件（macOS Liquid Glass 风格：图标、分隔线、禁用态、快捷键提示、Esc/点外关闭、键盘导航），并落地 Issue 规划表中的合理右键项。

## 范围

- Go：`context_menu.go`（新增）、`context_menu_test.go`（新增）、`main.go`、`mail_service.go`（含 `SaveAttachmentAs`）。
- 前端新增：`src/components/FloatingLayer.tsx`、`src/components/ContextMenu.tsx`、`src/utils/clipboard.ts`。
- 前端修改：`src/App.tsx`、`src/components/MailSidebar.tsx`、`src/components/MailListPane.tsx`、`src/components/MailDetailPane.tsx`、`src/components/RecipientInput.tsx`、`src/components/SettingsModal.tsx`、`src/components/ComposeDraftModal.tsx`、`src/components/AISettingsModal.tsx`、`src/components/CommandBarModal.tsx`、`src/components/ShortcutHint.tsx`、`src/services/mailClient.ts`、`mygo.ts`（生成）。

## 决策

### A. mygo `Page.OnContextMenu`

- 编辑区（`input` / `textarea` / `contenteditable`）：保留原生编辑菜单，仅移除 `返回 / 前进 / 重新加载 / 停止 / 检查元素`。
- 非编辑区：未选中文字直接 `PreventDefault()`；选中文字时只保留原生 `copy` 项（沿用 WebView 原生复制行为）。
- 页面内 `onContextMenu` + `preventDefault` 的自定义菜单不会进入回调，互不影响。
- 主窗口与打印预览窗口均安装同一策略；纯函数 `applyNativeContextMenuPolicy` 便于单测。

### B. 统一 Portal 与 z-index 层级表

- `#aura-floating-root` 挂载点由 App 根容器最后渲染（`display: contents`），与侧栏/主内容区同级，位于 `#root` 内从而保留界面缩放 `--aura-ui-zoom` 与字体变量；脱离 `.glass-sidebar` 的 `backdrop-filter`、滚动容器 `overflow` 等祖先。
- 层级表（高 → 低）：`toast 1400 > contextMenu 1300 > dropdown/popover 1250 > modal 1200 > hintBar 1000 > inlineHint 200`。
  - dropdown/popover 高于 modal：收件人自动补全、设置类弹层可能在模态框内打开；
  - toast 最高：模态框打开时操作反馈仍可见。
- 锚定浮层使用 `computeAnchoredLayerRect` + `useAnchoredLayerStyle`：基于锚点矩形 fixed 定位、视口边距钳制、下方空间不足自动向上翻转、resize / 捕获滚动实时更新。

### C. 统一 `ContextMenu` 与落地右键项

- 组件统一通过 `Portal` 渲染，`Z_LAYER.contextMenu`，按实测尺寸钳制视口；支持图标、分隔线、禁用态、快捷键提示、危险项、Esc / 点外 / 滚动 / 失焦关闭、↑↓ 高亮、Enter/Space 触发。
- 邮件列表单封：打开邮件、回复、回复全部、转发、标已读/未读、加星标/取消、稍后处理、归档（仅本地）、移动到文件夹…、复制发件人、复制主题、打印…、删除到已删除邮件…。
- 邮件列表多选：批量标已读/未读、批量加星标/取消星标、批量本地归档/取消、移动、批量删除。
- 阅读区/正文：复制邮件链接 `aura://mail/<id>`、标为已读/未读、移动到文件夹…、搜索该发件人、打印…；选中文字时提供「复制选中文字」。
  - 富文本正文位于沙箱 iframe，右键事件不会冒泡到父文档。为支持正文内右键，`buildSafeIframeDoc` 注入一段仅允许随机 CSP nonce 执行的极小桥接脚本，`postMessage` 转发右键坐标与选区；父窗口校验 `event.source === iframe.contentWindow` 后弹出统一阅读区菜单。iframe 沙箱仍不授予 `allow-same-origin`，邮件 HTML 仍经过脚本/事件属性清理与 CSP 限制，正文脚本无法访问父页面 DOM 或应用 IPC。
- 文件夹：新建子文件夹…、重命名…、删除文件夹…（自定义文件夹）、标为全部已读、同步此文件夹。
- 账号（侧栏邮箱账号）：立即同步该账号、暂停 / 恢复账号、打开账号设置。
- 附件：预览 / 按需打开附件、另存为…（新增后端 `SaveAttachmentAs` + 系统保存对话框）、在访达中显示、复制文件名。
- 撰写 / 正文编辑：保留原生编辑菜单（A 项策略）。
- 暂缓项（原因）：
  - 文件夹「清空废纸篓」：应用仅提供安全软删除保护，暂无永久硬删后端通路，避免不可恢复删除；
  - 撰写区「AI 润色选中文字」：Issue 标注为「可加」，本次不做。

### D. 二次复审修补

- **缩放坐标换算**：新增 `getUiZoom()` 读取 `--aura-ui-zoom`；`computeAnchoredLayerRect`、`useAnchoredLayerStyle`、`ContextMenu` 将视口像素（指针坐标、`getBoundingClientRect`、`window.innerWidth/innerHeight`）统一除以缩放系数换算回 `#root` 局部坐标系（`offsetWidth/offsetHeight` 与 CSS 尺寸本身为局部 px）；正文 iframe 内坐标先乘以缩放系数折算为父页面视口像素再交给 `ContextMenu` 统一换算，85% / 100% / 120% 缩放下不再错位或越界。
- **统一关闭浮层事件**：新增 `CLOSE_FLOATING_EVENT = 'aura:close-floating'` 与 `closeAllFloatingLayers()`；正文 iframe 桥接脚本同时转发 `pointerdown` 与 `contextmenu`，父窗口校验 `event.source`、派发统一关闭事件并清理阅读区 popover / 菜单后再弹出新菜单；`ContextMenu`、`RecipientInput` 监听该事件自动关闭；所有打开右键菜单的入口先调用 `closeAllFloatingLayers()`，保证任意时刻全站最多只有一个右键菜单。
- **`ContextMenu` 键盘修正**：首次 `ArrowUp` 落到最后一项；用 `activeIndexRef` 避免鼠标 hover 导致全局监听反复解绑重建；对菜单处理的键与无修饰符单键快捷键使用 `stopImmediatePropagation()`，放行 `⌘/Ctrl/Alt` 系统组合键。
- **只读/暂停/废纸篓权限禁用态**：文件夹菜单按所属账号 `readOnlyMode` / `paused` 禁用新建/重命名/删除/标为全部已读，暂停账号另禁用同步；邮件列表与阅读区菜单在只读保护或暂停账号下禁用服务器写操作（回复/转发/标已读/移动/删除等），保留打开、复制、打印、本地归档/稍后/星标等纯本地/只读操作；位于 `deleted` 文件夹时禁用「删除到已删除邮件…」。
- **细节**：iframe 桥接 nonce 改用 `crypto.getRandomValues` 生成 16 字节随机十六进制；同步更新相关注释。

## 验证

- `go vet ./...`
- `go test -race -count=1 ./...`（含 `context_menu_test.go` 5 个策略单测）
- `pnpm build`
- `pnpm mygo:build`
- `git diff --check` 与改动文件 `gofmt -l`
