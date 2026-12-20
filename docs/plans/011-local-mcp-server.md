# 011 — Local MCP Server（本机受控邮件上下文网关）

## 目标
为 Aura Mail 提供内置、默认关闭、零云端中转的本机受控 MCP Server，使本机编码与办公 Agent（Antigravity、Claude Code、Codex、Cursor 等）能够在安全护栏下检索/读取已授权邮件上下文并生成本地草稿。

## 已确认设计取舍
1. **传输协议**：`v0.5.0` 专注 Streamable HTTP（`http://127.0.0.1:<port>/mcp`，默认 `41327`），零额外进程桥接；`stdio` 桥接延后按需评估。
2. **正文拉取策略**：搜索与简报严格走本地 SQLite 检索（零远端网络请求，搜索排除密送人侧信道）；`read_message` 优先读取 L2 本地缓存，仅当调用方显式传 `fetch_if_missing: true` 且账号未暂停时按需拉取远端并二次执行敏感检测。
3. **附件读取深度**：默认仅暴露附件元信息（绝不含 `localPath`）；开启 `readAttachments` 后仅限当前邮件专属受控目录内已下载的 `.txt/.md/.json/.csv/.log` 纯文本小附件（≤64KB，双端扩展名白名单、UTF-8 且无 NUL 字节，通过句柄读取防 TOCTOU），经 PII 脱敏、HR 敏感词拦截与边界包裹。
4. **密钥暴露最小化**：前端平时仅展示脱敏尾号（`aura_mcp_••••xxxx`），点击「复制带密钥配置」时由后端按需读取钥匙串组装片段并一次性写入剪贴板；切换端口采用先监听后落盘停旧服务的原子策略。

## 关键实现文件
- 后端：`mcp_config.go`、`mcp_redact.go`、`mcp_server.go`、`mcp_tools.go`、`credentials.go`、`mail_types.go`、`mail_store.go`、`mail_store_helpers.go`、`mail_store_cache.go`、`mail_service.go`、`main.go`
- 前端：`src/components/MCPSettingsPanel.tsx`、`src/components/SettingsModal.tsx`、`src/components/MailSidebar.tsx`、`src/components/MailDetailPane.tsx`、`src/components/MailListPane.tsx`、`src/components/ComposeDraftModal.tsx`、`src/services/mailClient.ts`
- 测试：`mcp_redact_test.go`、`mcp_server_test.go`、`mcp_tools_test.go`
