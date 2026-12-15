# 安全政策（Security Policy）

## 核心安全设计原则

Aura Mail 面向真实工作邮件场景设计，以下安全边界为代码级强制约束：

1. **凭据绝不明文落盘**：所有账号密码、OAuth Token、AI API Key 均通过 macOS Keychain（服务名 `net.liuweifeng.auramail`）加密存储，不写入 SQLite 数据库、配置文件或日志。
2. **AI 严格遵循 Human-in-the-Loop（Draft-Only）**：内置 AI 引擎仅允许生成摘要、分类标签与草稿建议，严禁自动对外发送或删除邮件；最终对外操作必须由用户在界面显式确认。
3. **纯内网硬隔离**：开启「纯内网硬隔离」模式后，Go 底层 HTTP 客户端在 `DialContext` 与 `CheckRedirect` 阶段强制执行单次 DNS 校验与私网/回环 IP 直拨，并禁用系统代理，防止通过公网域名、DNS Rebinding 或 302 重定向外泄邮件数据。
4. **软删除保护**：删除邮件默认移动至邮箱「已删除邮件」目录，不执行不可逆硬删除。

## 报告安全漏洞

如果你发现了安全漏洞（如凭据泄露、内网隔离绕过、HTML 渲染 XSS、协议注入等），**请勿直接提交公开 Issue**。

请通过 GitHub 仓库的 **Security → Advisories → Report a vulnerability**（私有安全公告）提交复现步骤、影响版本与修复建议。我们会在收到报告后尽快确认并协同发布修复版本。
