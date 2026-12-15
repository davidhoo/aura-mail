# Exchange / Microsoft Graph 只读接入

## 目标

- 优先打通 Exchange / Microsoft 365 的安全只读连接验证。
- 为后续增量收件箱同步复用同一套 Go 服务和前端账号配置。
- 让真实账号配置只在连接测试期间驻留内存，不写入工作区快照。

## 范围

- 增加 Go `ExchangeService`，通过 Microsoft Graph `/v1.0/me` 或 `/v1.0/users/{mailbox}` 验证 Bearer Token。
- 增加前端 Exchange 配置区和连接测试反馈。
- 连接成功后才允许把 Exchange 账号加入本地工作区。
- 暂不实现自动刷新 OAuth Token、EWS Basic Auth、收件箱增量同步和邮件写操作。

## 决策

- 先以 Microsoft Graph OAuth Bearer Token 为默认路径，兼容 Microsoft 365 和支持 Graph 的 Exchange 部署。
- Endpoint 只允许 HTTPS，HTTP 客户端强制 TLS 1.2 或更高版本。
- Access Token 只进入一次 IPC 调用，不进入 `WorkspaceStore`、日志或 `MailAccount`。
- 所有 Graph 调用保持只读，阶段内不暴露发送、删除或草稿写入接口。

## 步骤

1. 在 Go 侧绑定 `ExchangeService.TestConnection`，校验 Endpoint、请求身份资料并返回脱敏结果。
2. 在账号设置页增加 Graph Endpoint、Mailbox 和 Access Token 的临时输入框。
3. 连接测试成功后接入现有账号列表，保留现有视觉和多账号筛选行为。
4. 用户提供真实账号配置后验证租户权限、Endpoint 和 token 范围，再进入增量同步。

## 验证

- `go test ./...` 覆盖成功响应、HTTPS 校验和 TLS 配置。
- `pnpm build` 验证前端类型与构建产物。
- `pnpm run mygo:generate` 验证类型化 IPC 客户端更新。
- 使用真实配置时只做身份读取验证，不发送邮件、不写入草稿。
