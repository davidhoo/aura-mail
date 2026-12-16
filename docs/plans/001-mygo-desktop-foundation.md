# Aura Mail MyGo 桌面基础

## 目标

- 使用 `mygo v1.0.0-beta.13` 为现有 React/Vite 原型增加可运行的桌面应用壳。
- 保留当前 Liquid Glass 视觉语言、TypeScript 数据契约和键盘优先交互。
- 建立第一阶段可扩展的本地状态持久化入口，为后续真实邮件同步与 IPC 服务做准备。

## 范围

- 增加 MyGo web 前端配置、Go 应用入口和版本锁定的 Go 模块。
- 增加一个只负责保存与读取前端工作区状态的本地 JSON Store。
- 增加前端持久化适配器。桌面运行时使用 MyGo IPC，浏览器原型继续使用 `localStorage` 回退。
- 保持现有 mock 邮件数据与 UI 行为，暂不接入真实邮件协议、AI 服务和 MCP HTTP Server。

## 决策

- 采用 MyGo 的 web frontend 模式。现有 React 页面通过 Vite 开发服务器加载，生产构建由 MyGo 内嵌 `dist`。
- Go 模块、运行时和 CLI 都固定为 `v1.0.0-beta.13`，脚本直接使用官方 Go CLI，避免 npm 发布渠道的版本滞后与漂移。
- 本阶段持久化整个可序列化的工作区快照，不保存凭据、令牌或邮件服务密码。
- MyGo 运行时的绑定由生成文件 `mygo.ts` 提供。浏览器开发时没有绑定则安全回退到 `localStorage`。

## 步骤

1. 增加 `mygo.config.ts`、`main.go`、`go.mod` 和资源目录，配置窗口尺寸、隐藏标题栏和 Vite 开发地址。
2. 增加 Go `WorkspaceStore` 绑定，使用 MyGo 用户数据目录写入原子替换的 JSON 文件。
3. 增加前端 Store 适配器，并在 `App` 初始化和状态变化时接入快照读写。
4. 补充开发命令、忽略构建产物和阶段文档。

## 验证

- `pnpm build` 必须通过，确保浏览器原型构建不受影响。
- `go test ./...` 必须通过，验证本地 Store 的序列化与原子保存逻辑。
- 在具备 MyGo CLI 的环境运行 `pnpm run mygo:doctor`，确认桌面依赖诊断可执行。
- `pnpm run mygo:build` 生成 macOS `.app`。本阶段关闭 DMG 生成，避免把磁盘镜像签名和挂载依赖带入桌面骨架。
- 后续阶段再用 `pnpm run dev` 启动桌面壳并验证真实 IPC。当前阶段不把未安装本机 WebView 或签名环境视为代码失败。
