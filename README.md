# Aura Mail

> 面向 AI 原生工作流设计的 macOS 桌面工作邮件客户端：Apple 原生通透美学 + 纯 Go 多协议 Exchange 同步引擎 + 双层 AI 推理工作台。

[![Docs](https://img.shields.io/badge/Docs-新手完全指南-2563eb?logo=gitbook&logoColor=white)](https://liuweifeng.github.io/aura-mail/)
[![macOS](https://img.shields.io/badge/macOS-Apple%20Silicon%20%7C%20Intel-000000?logo=apple)](https://github.com/liuweifeng/aura-mail/releases)
[![CI](https://github.com/liuweifeng/aura-mail/actions/workflows/ci.yml/badge.svg)](https://github.com/liuweifeng/aura-mail/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/liuweifeng/aura-mail?label=release&logo=github&logoColor=white)](https://github.com/liuweifeng/aura-mail/releases)
[![Downloads](https://img.shields.io/github/downloads/liuweifeng/aura-mail/total?logo=github&logoColor=white)](https://github.com/liuweifeng/aura-mail/releases)
[![Go](https://img.shields.io/badge/Go-1.27+-00ADD8?logo=go&logoColor=white)](https://go.dev/)
[![React](https://img.shields.io/badge/React-19-61DAFB?logo=react&logoColor=black)](https://react.dev/)
[![License: MITNC-1.0](https://img.shields.io/badge/License-MITNC--1.0-red.svg)](./LICENSE)

> **📖 完整图文新手指南与配置教程（零基础上手）**：[https://liuweifeng.github.io/aura-mail/](https://liuweifeng.github.io/aura-mail/)

**Aura Mail** 致力于把工作邮箱从「按时间倒序堆砌的电子信封列表」，升级为「低干扰、键盘优先、隐私可控的 AI 幕僚长工作台」。它基于 **MyGo（纯 Go 后端 + macOS 原生 WKWebView）** 与 **React 19 / TypeScript / Tailwind CSS v4** 构建，原生支持企业 Exchange（Graph / EWS / ActiveSync 双通道）、通用 IMAP / SMTP 邮箱与完全可选的本机/内网 AI 邮件助手。

![Aura Mail 今日聚焦与 AI 阅读器主界面](./docs/screenshots/01-today-briefing.png)

> *注：所有界面截图均基于虚构示例数据渲染。*

---

## 界面预览

| 收件箱时间线 & 会议邀请卡片 | Markdown 分栏撰信 & AI 扩写润色 |
| :---: | :---: |
| ![收件箱时间线与会议邀请](./docs/screenshots/02-inbox-meeting.png) | ![Markdown 撰信与 AI 润色](./docs/screenshots/03-compose-ai.png) |
| **AI 邮件助手 & 纯内网硬隔离** | **外观与字体实时排版定制** |
| ![AI 邮件助手设置](./docs/screenshots/04-settings-ai.png) | ![外观与字体定制](./docs/screenshots/05-settings-appearance.png) |

---

## 核心特性

### 1. 多协议邮件引擎（纯 Go 零 CGO）
- **Microsoft Graph（M365 / Outlook）**：支持 OAuth 2.0（自动刷新 Token）与 Access Token 快速接入。
- **自建 Exchange EWS**：支持 NTLM / Basic / Bearer 鉴权，内网直连同步。
- **免 VPN Exchange ActiveSync（EAS）**：纯 Go 实现 WBXML 编解码、设备策略协商与 **EAS Ping 秒级实时推送**。
- **通用 IMAP / SMTP 邮箱**：密码、授权码或网页授权（Gmail / Outlook 的 XOAUTH2）接入，仅建立 TLS / STARTTLS 加密连接；支持 IDLE 实时推送、同步、搜索、收发、草稿、附件、已读/星标/分类回写、文件夹改名与会议邀请回执。
- **单账号双通道无缝容灾**：内网优先走高速 EWS，离开内网或未连 VPN 自动无感切至 EAS，共享同一套本地 SQLite 索引、附件缓存与系统钥匙串凭据；所有写操作严格防止超时重复发信。
- **完整办公协同能力**：服务器草稿箱双向同步与续写（保留密送与附件）、会议邀请卡片一键回应（接受/暂定/谢绝）、外出自动回复（OOF）、富文本 HTML 签名与内联插图、原生 A4 PDF 打印导出。

### 2. 今日聚焦 & AI 邮件助手（完全可选）
- **今日聚焦工作台**：自动区分「待你行动 / 系统待办 / 跟进雷达（等 TA 回复超期浮现）/ CC 与系统噪音折叠简报」，并支持一键切回经典「收件箱」。
- **两个可独立配置的 AI 助手（不配置也能 100% 正常收发邮件）**：
  - **阅读摘要与写信助手（推荐先配）**：提炼长邮件要点、识别纯图通知、提供快捷回复建议及写信扩写润色；支持一键填入 **Ollama、LM Studio、DeepSeek 或企业内网 OpenAI 兼容网关**。
  - **邮件智能分类服务（可选进阶）**：毫秒级整理收件箱，自动识别待行动、系统待办、仅抄送与通知邮件。
- **安全与隐私红线**：
  - **绝不自动发信或删除**：AI 最高权限仅限生成草稿，所有发送/删除必须由用户在界面显式确认。
  - **仅限本机与公司内网（硬隔离）**：默认开启，底层网络层执行单次 DNS 校验 + 直拨私网/回环 IP、禁止外部重定向并禁用系统代理。
  - **macOS Keychain 加密存储**：所有邮箱密码、Token 与 AI API Key 仅存系统钥匙串（服务名 `net.liuweifeng.auramail`），绝不明文落盘。

### 3. Apple 原生通透美学与全键盘审阅流
- 浅色通透 Liquid Glass 视觉语言、零布局抖动（Zero Layout Shift）卡片交互。
- **全键盘操作**：长按 `⌘` 在界面对应位置浮现快捷键提示；支持 `⌘K` 全局搜索（兼容中文输入法）、`⌘,` 设置中心、`J/K` 或 `↑/↓` 切换、`E` 归档、`L` 稍后、`S` 星标、`R` 回复、`C` 撰信、`⌘↵` 发送、`Esc` 返回。
- **macOS 原生桌面集成**：Dock 图标未读红点实时同步、原生新邮件系统通知（点击直达对应邮件）。
- **外观与字体实时定制**：内置系统原生、清雅衬线、圆润柔和与本机自定义字体，支持整体缩放、正文独立排版及防超小字号拉齐。

---

## 下载与安装

前往 [GitHub Releases](https://github.com/liuweifeng/aura-mail/releases) 下载对应芯片架构的安装包：

- **Apple Silicon（M1–M6 等全系芯片）**：`aura-mail-<version>-arm64.dmg`（或 `.zip`）
- **Intel Mac**：`aura-mail-<version>-amd64.dmg`（或 `.zip`）

将 `Aura Mail.app` 拖入 `/Applications` 即可使用。

> **关于 macOS 首次启动提示与签名说明**：
> 当前公开版本使用固定自签名代码签名证书（无 Apple Developer 公证），**同证书签名保证跨版本升级时 macOS Keychain 授权保持一致**；但首次从浏览器下载打开时，macOS Gatekeeper 可能提示「无法验证开发者」。可通过以下任一方式放行一次即可：
> 1. 在访达中右键点击 `Aura Mail.app` → 点击「打开」→ 确认打开；
> 2. 或在终端执行：`xattr -dr com.apple.quarantine "/Applications/Aura Mail.app"`

---

## 快速配置

> 完整图文手把手指南请直接访问 **[Aura Mail 新手官网](https://liuweifeng.github.io/aura-mail/)**。

1. 启动后按 `⌘,` 打开设置中心，在 **「邮箱账号」** 选择邮箱类型（公司 Exchange、Outlook / Microsoft 365 或通用 IMAP / SMTP 邮箱），填写必填信息即可连接（可选参数已默认折叠）。
2. 如需开启双通道容灾，可在已添加的 EWS 账号卡片中点击 **「开启免 VPN 备用通道」** 绑定 ActiveSync 地址。
3. **AI 助手默认关闭**，不配置也能正常收发全部邮件；如需开启，前往 **「设置 → AI 助手」** 选择本机 Ollama / LM Studio / DeepSeek 等一键预设并点击「测试连接」即可。

---

## 本地开发与构建

### 环境要求
- macOS 14+
- Go 1.27+（见 [`go.mod`](./go.mod)）
- Node.js 22+ 与 **`pnpm`**（请勿使用 `npm` 或 `yarn`）

### 常用命令

```bash
# 安装前端依赖
pnpm install

# 启动桌面端热更新开发模式（MyGo 桌面壳 + Vite）
pnpm dev

# 仅在浏览器预览前端界面
pnpm run dev:web

# 运行全量 Go 单元测试（含竞态检测）
go test -race -count=1 ./...

# 构建前端与 TypeScript 校验
pnpm build

# 重新生成 Go -> TypeScript IPC 绑定（修改 Go 导出方法或结构体后执行）
pnpm run mygo:generate

# 构建 macOS .app 应用包（输出至 build/darwin-arm64/Aura Mail.app）
pnpm run mygo:build

# 检查本机 MyGo 依赖环境
pnpm run mygo:doctor
```

---

## 项目结构

```text
aura-mail/
├── main.go                    # MyGo 应用入口、原生菜单栏与窗口集成
├── mygo.config.ts             # 应用元数据、Bundle ID (net.liuweifeng.auramail) 与 macOS Info.plist
├── mygo.ts                    # MyGo 自动生成的类型化 IPC 前端绑定
├── mail_service.go            # 邮件核心引擎：多账号同步、收发、草稿、附件、通知与 Dock 角标
├── mail_store.go              # 本地 SQLite + FTS5 全文索引与四层按需缓存
├── mail_dual_transport.go     # EWS / EAS 双通道智能路由与写操作防重发保护
├── mail_push.go               # EAS Ping 实时推送调度器
├── mail_oof.go                # Exchange 外出自动回复（EWS / EAS）
├── mail_types.go              # 前后端共享核心数据契约
├── exchange_graph.go          # Microsoft Graph 客户端（OAuth / 同步 / 发信 / 头像）
├── exchange_ews.go            # Exchange EWS 客户端（NTLM / Basic / Bearer）
├── exchange_eas.go            # Exchange ActiveSync 客户端（纯 Go WBXML + Ping）
├── wbxml.go                   # 纯 Go WBXML 编解码器
├── imap_client.go             # IMAP 客户端（会话复用 / 同步 / 正文与附件 / 标志 / 移动 / 搜索 / IDLE）
├── imap_oauth.go              # Gmail / Outlook 的 IMAP XOAUTH2 网页授权
├── imap_message.go            # IMAP 远端标识、MIME 结构解析与字符集解码
├── smtp_client.go             # SMTP 发信客户端（隐式 TLS / 强制 STARTTLS）
├── mail_imap.go               # IMAP 账号接入、增量对账、发信与草稿回写
├── credentials.go             # macOS Keychain 分片加密凭据存储
├── ai_engine.go               # 双层 AI 客户端、纯内网网络层隔离护栏与配置管理
├── ai_decision.go             # System 1 毫秒级分类分流与真值表决策逻辑
├── ai_llm.go                  # System 2 多模态摘要、意图草稿与润色引擎
├── ai_briefing.go             # 今日聚焦简报组装、系统待办持续保留与跟进雷达
├── src/
│   ├── App.tsx                # 主应用状态编排、全局搜索与全键盘快捷键
│   ├── components/            # 侧栏、邮件列表、今日聚焦、阅读器、撰写弹窗、设置中心等组件
│   ├── services/              # MyGo IPC 适配层、联系人名片缓存与字体排版服务
│   └── utils/                 # Markdown 邮件渲染、富文本签名处理与阅读器打印/查找工具
├── docs/
│   ├── ARCHITECTURE.md        # 系统架构与安全设计文档
│   └── plans/                 # 关键演进阶段与质量复盘记录
└── .github/workflows/         # CI 校验与 Tag 自动发布流水线
```

---

## 相关文档

- [新手完全指南官网（GitHub Pages）](https://liuweifeng.github.io/aura-mail/)
- [系统架构设计](./docs/ARCHITECTURE.md)
- [发布流程与代码签名](./docs/RELEASE_AND_SIGNING.md)
- [更新日志](./CHANGELOG.md)
- [参与贡献](./CONTRIBUTING.md)
- [安全政策](./SECURITY.md)
- [Agent 协作规范](./AGENTS.md)

## License

本项目基于 [MITNC-1.0（MIT + NO CLAUDE License）](./LICENSE) 源码可用许可（source-available，非 OSI 开源许可）发布。

该许可沿用 MIT 式条款，允许使用、复制、修改、合并、发布、分发、再许可与销售本项目；但明确排除 **Anthropic, PBC** 及其关联方（含代表其行事的个人与自动化系统）的一切权利，并保留文本与数据挖掘权利。具体条款以 [LICENSE](./LICENSE) 为准，许可文本来自上游仓库 [the-shop/mitnc](https://github.com/the-shop/mitnc)。
