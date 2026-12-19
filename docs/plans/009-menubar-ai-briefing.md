# 009 — macOS 顶部菜单栏 AI 简报面板（Ambient Inbox）

- 关联 Issue：`#59`（Phase 1）
- 后续阶段：`#60`（Phase 2：主窗口「今日聚焦」升级为全宽双列 AI 指挥台，复用本文的 AI 宏观概览与下一步行动建议数据结构）

---

## 一、目标与产品定位

将邮件客户端从「打开大窗口逐条巡检列表」演进为 **Ambient Inbox（常驻低打扰的收件箱幕僚）**：

- 平时隐藏于 macOS 顶部菜单栏，持续在后台执行增量同步、实时推送（EAS Ping / IMAP IDLE）与 System 1 自动分流。
- 用户点击顶部菜单栏图标，1 秒内通过原生 `NSPopover` 查看：
  1. 新邮件/未读、待你行动、超期跟进与已折叠噪音数量；
  2. 基于当前邮件状态生成的 **AI 概览**（一句话态势总览 + 2~3 条核心要点）；
  3. **Top 3~5 条下一步行动建议**，支持就地轻量处置或一键唤醒主窗口精准定位。
- 仅在需要深读邮件或编辑回复时才唤起主窗口。

---

## 二、桌面架构设计

采用 MyGo（纯 Go 零 CGO）原生能力，**单进程双 Surface** 共享同一个 `MailService`、SQLite 与 AI 管线：

- **顶部状态栏图标**：`mygo.NewTray`，内嵌 `resources/menubar-template.png`（32×32 px @2x Retina，纯黑 + 透明，`IconIsTemplate: true`，自动适配 macOS 浅色/深色菜单栏），支持等宽数字徽标 `MonospacedTitle: true`。
- **原生毛玻璃弹窗**：`mygo.NewFlyout` 绑定 `Tray`，启用 `Popover: true`、`Placement: mygo.PlacementBottom`、`Vibrancy: mygo.VibrancyMenu`、`CornerRadius: 14`、`Width: 400`、`Height: 540`。
- **前端路由分流**：Flyout 加载 `/?surface=menubar`，主窗口加载 `/`；`src/main.tsx` 根据 URL 参数分别渲染 `<MenuBarApp />` 与 `<App />`。
- **左右键分离**：左键 `OnClick` 切换 Popover 显隐；右键 `OnRightClick` 隐藏 Popover 并弹出原生快捷菜单（打开 Aura Mail / 撰写新邮件 / 立即同步 / 设置… / 退出 Aura Mail）。

---

## 三、数据契约

新增以下结构（定义于 `mail_types.go`，通过 `pnpm run mygo:generate` 生成 `mygo.ts` 绑定）：

| 类型 | 用途 | 关键字段 |
| :--- | :--- | :--- |
| `MenuBarSettings` | 菜单栏与后台常驻设置（持久化至 `app_meta['menubar_settings']`） | `enabled`、`badgeMode`（`action` / `unread` / `none`）、`closeToMenuBar`、`autoOverviewOnSync`、`openAtLogin` |
| `MenuBarActionItem` | 单条下一步行动建议 | `id`、`messageId`、`accountId`、`actionType`（`reply` / `review` / `followup` / `archive_noise`）、`title`、`reason`、`senderName`、`priority`、`waitingHours`、`suggestedAction`、`noiseMessageIds` |
| `MenuBarOverview` | 结构化概览（缓存至 `app_meta['menubar_overview_cache']`） | `headline`、`bullets`、`nextActions`、`source`（`ai` / `fallback` / `empty`）、`fingerprint`、`generatedAt`、`stale` |
| `MenuBarSnapshot` | 面板即时快照（0ms 纯本地组装） | 计数四元组、`unanalyzedCount`、`accountCount`、`lastSyncAt`、`aiEnabled`、`llmConfigured`、`aiUnavailable`、`badgeMode`、`overview`、`generatedAt` |
| `MainWindowCommandPayload` | 菜单栏向主窗口派发的唤醒指令 | `action`（`focus-today` / `open-message` / `reply-message` / `followup-message` / `compose` / `open-settings`）、`messageId` |

---

## 四、双层数据与缓存节流机制

1. **即时层（`GetMenuBarSnapshot`）**
   - 仅查询本地 SQLite 与内存状态，**严禁同步请求外部网络**，确保 Popover 点开秒级渲染。
   - 若 `menubar_overview_cache` 命中当前指纹且 `source === "ai"`，直接复用（`stale = false`）；
   - 否则立即返回基于最新本地数据的确定性规则概览（避免展示已归档/已删除的过时建议），若已配置且启用 LLM 且未熔断，则标记 `stale = true` 并在后台异步触发 `triggerAutoMenuBarOverviewAsync()`。

2. **语义层（`RefreshMenuBarOverview`）**
   - **确定性指纹**：基于 `unreadCount`、Top 12 待你行动（ID、时间、已读、AI 分类/优先级/意图）、Top 6 超期跟进（ID、等待时长按 12 小时分桶避免每小时抖动）及噪音组（ID、数量、最新邮件 ID）计算 SHA-256 截断 16 位 hex。
   - **自动冷却节流**：单飞互斥锁 `TryLock` + 3 分钟自动冷却窗口 + 指纹去重，避免高频同步/推送重复消耗 Token。
   - **防幻觉白名单校验**：`reply` / `review` / `followup` 必须命中真实候选 `messageId`，否则丢弃；命中后强制回填真实的 `accountId`、`senderName`、`priority`、`waitingHours`；`archive_noise` 回填真实的 `noiseMessageIds`。
   - **优雅降级**：未启用 AI、未配置 LLM 地址、网络异常或处于熔断退避期时，平滑退化为本地 System 1 规则概览，不报错、不空屏。

---

## 五、窗口生命周期与徽标规则

- **徽标数字（`computeMenuBarBadgeTitle`）**：
  - 菜单栏关闭或 `badgeMode === "none"`：不显示数字。
  - `badgeMode === "action"`：AI 启用时显示待你行动数（`> 99` 显示 `99+`），AI 未启用时回退为收件箱未读数。
  - `badgeMode === "unread"`：显示收件箱未读数。
- **关闭主窗口（`shouldHideOnMainWindowClose`）**：
  - 当 `!quitting && settings.Enabled && settings.CloseToMenuBar` 时拦截 `CloseEvent`，调用 `win.Hide()` 常驻菜单栏继续同步。
  - `Cmd+Q` 或右键「退出 Aura Mail」触发 `OnBeforeQuit` 置位 `quitting = true`，放行真正退出。
  - 点击 Dock 图标触发 `OnActivate` 自动唤起主窗口。

---

## 六、安全与隐私红线

1. **永久 Draft-Only**：菜单栏和 AI 概览无任何自动发信或删信能力；「起草回复 / 催办跟进」仅唤起主窗口并打开草稿撰写弹窗，必须由用户显式确认发送。
2. **纯内网硬隔离**：AI 概览复用 `s.callChatCompletions` 与 `getAIGuardedClient`，严格遵守 `intranetOnly` 单次 DNS 解析校验、禁代理与重定向校验。
3. **提示词注入防护**：输入邮件内容以受限长度摘要拼接，并在系统提示中声明不可执行邮件正文中的指令、禁止编造 `messageId` 或建议自动外发。
4. **开源脱敏**：代码、测试夹具与文档不包含任何真实个人邮箱、姓名、内部域名或凭据。

---

## 七、测试与验收清单

- `ai_menubar_overview_test.go`：指纹稳定性、本地规则降级、缓存命中不调用 LLM、LLM 返回解析与幻觉 ID 过滤、LLM 失败降级、自动刷新冷却与防重。
- `menubar_test.go`：徽标模式/回退/`99+` 逻辑、主窗口关闭隐藏策略、`MenuBarSettings` 默认值与持久化、`mainWindowCommandBridge` 暂存与取走。
- `src/services/menubarHelpers.test.ts`：相对同步时间、来源标签、动作文案与按键判定。
- 全量校验：`pnpm run mygo:generate`、`go vet ./...`、`go test -race -count=1 ./...`、`pnpm run test:selection`、`pnpm build`。
