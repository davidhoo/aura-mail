# Aura Mail 系统架构与设计文档

本文档说明 **Aura Mail** 的真实运行架构、纯 Go 多协议同步引擎、四层本地缓存与安全隔离机制、AI 双层推理管线，以及后续演进规划。

---

## 一、总体架构

Aura Mail 采用 **MyGo（纯 Go 零 CGO 原生桌面框架 + macOS WKWebView）** 作为桌面容器，前端采用 **React 19 + TypeScript + Tailwind CSS v4**，通过类型化 IPC 绑定（`mygo.ts`）与后端通信。

```text
┌────────────────────────────────────────────────────────────────────────┐
│               macOS 桌面前端 (React 19 + Tailwind CSS v4)              │
│   今日聚焦 / 全量邮件列表 / 沙箱阅读器 / Markdown 撰写 / ⌘K / 设置中心   │
└──────────────────────────────────┬─────────────────────────────────────┘
                                   │ MyGo Typed IPC & Event Stream
┌──────────────────────────────────┴─────────────────────────────────────┐
│                      纯 Go 本地核心引擎 (Zero CGO)                      │
│                                                                        │
│  ┌──────────────────────┐  ┌──────────────────────┐  ┌──────────────┐  │
│  │  Exchange 多协议引擎  │  │  AI 双层推理与隔离层  │  │ macOS 原生集成 │  │
│  │  • Microsoft Graph   │  │  • System 1 决策分流 │  │ • 原生通知    │  │
│  │  • Exchange EWS      │  │  • System 2 摘要拟稿 │  │ • Dock 角标   │  │
│  │  • ActiveSync (EAS)  │  │  • 纯内网直拨护栏     │  │ • 原生打印/PDF │  │
│  │  • 双通道容灾 & Ping  │  │  • Draft-Only 红线   │  │ • 菜单栏快捷键 │  │
│  └──────────┬───────────┘  └──────────┬───────────┘  └──────────────┘  │
│             └──────────────┬──────────┘                                │
│                            ▼                                           │
│             ┌──────────────────────────────────────┐                   │
│             │   SQLite (modernc.org/sqlite) + FTS5 │                   │
│             │   + macOS Keychain 分片加密凭据库     │                   │
│             └──────────────────────────────────────┘                   │
└────────────────────────────────────────────────────────────────────────┘
```

---

## 二、多协议同步与双通道容灾

### 1. 支持协议

| 协议 | 实现文件 | 鉴权方式 | 能力覆盖 |
| :--- | :--- | :--- | :--- |
| **Microsoft Graph** | `exchange_graph.go` | OAuth 2.0 (PKCE/Refresh) / Bearer Token | 同步、搜索、收发、草稿、附件、星标/已读/分类、会议回应、头像 |
| **Exchange EWS** | `exchange_ews.go` | NTLM / Basic / Bearer | 内网直连同步、收发、草稿、附件、GAL 通讯录、会议、OOF |
| **Exchange ActiveSync** | `exchange_eas.go` + `wbxml.go` | Basic + 设备策略协商 | 免 VPN 同步、EAS Ping 实时推送、收发、附件、GAL、会议、OOF |

### 2. 单账号双通道调度（`mail_dual_transport.go`）
- **读操作（`runEWSDual`）**：优先尝试内网 EWS（短探测超时），仅当明确判断为网络不可达时熔断并自动切至外网 EAS，后续按冷却周期探测切回内网。
- **写操作（`runEWSDualWrite`）**：使用调用方完整上下文超时，绝不使用短探测超时；仅在明确连接被拒/不可达时切换 EAS，若出现超时等结果未知错误则直接报错返回，**杜绝服务端已受理后重复投递**。

---

## 三、四层按需本地存储与凭据安全

1. **L1 索引层**：SQLite 持久化文件夹树、邮件元数据（摘要、发件人/收件人、会话线索、本地星标/归档/稍后处理）及 **FTS5 全文检索表**。
2. **L2 正文按需缓存**：点击阅读时拉取并缓存 HTML/纯文本正文及密送信息，按账号可配体积上限执行 LRU 淘汰。
3. **L3 附件按需下载**：内联图片按需提取并做 `cid:` 本地安全替换，普通附件点击后落盘到受控缓存目录并按容量上限清理。
4. **L4 凭据隔离层（`credentials.go`）**：所有密码、OAuth Token、EAS DeviceID/PolicyKey 与 AI API Key 均通过 `mygo.Secrets` 写入 macOS Keychain（服务名 `net.liuweifeng.auramail`），支持超长 JWT 自动分片，绝不明文落盘至 SQLite 或 JSON。

---

## 四、AI 双层推理管线与安全护栏

### 1. 双层模型协同
- **System 1（`ai_decision.go`）**：接入 TypeSafe System One 协议，对每封邮件提出原子级校准问题（是否需邮件回复、是否需跳转外部系统待办、是否自动通知、抄送是否点名、是否紧急、是否敏感人事），再由确定性真值表代码映射为分类（`action` / `waiting` / `cc` / `system`）、意图标签与优先级。
- **System 2（`ai_llm.go`）**：接入任意 OpenAI 兼容 `/v1/chat/completions` 接口（支持多模态 `image_url` 看图理解纯图通知），按需生成一句话诉求、3 点脉络摘要、截止时间、建议行动、快捷意图回复草稿及撰写润色。
- **今日聚焦简报（`ai_briefing.go`）**：综合收件箱分流结果、独立召回的未归档「系统待办」（豁免 20 条展示上限）与超期「跟进雷达」，生成高信噪比工作台。

### 2. 网络层与行为层硬护栏（`ai_engine.go`）
- **纯内网硬隔离**：`intranetOnly` 开启时，复用受保护的 HTTP 客户端（`getAIGuardedClient`）：
  - `DialContext` 执行单次 `net.LookupIP`，要求全部解析结果均属于本机回环/私网/链路本地网段，并直接对已校验 IP 拨号（消除 DNS Rebinding TOCTOU）；
  - `Proxy: nil` 禁用系统代理，防止经代理旁路访问公网；
  - `CheckRedirect` 逐跳校验重定向协议与目标主机，禁止 302 跳转至外部地址。
- **Draft-Only 红线**：AI 模块仅能生成本地摘要或写入编辑器草稿，无任何调用发信/删信接口的路径。

---

## 五、后续演进规划

- **更多邮箱协议**：扩展 IMAP / SMTP (SSL/TLS)、Gmail API (OAuth 2.0) 与 JMAP (RFC 8620) 适配器。
- **Local MCP Server**：在客户端内托管仅绑定 `127.0.0.1` 的受控 MCP Server（Bearer Token + Origin 校验 + PII 脱敏 + HR 敏感拦截 + 审计日志 + 永久 Draft-Only），面向本机编码/办公 Agent 提供结构化邮件上下文。
