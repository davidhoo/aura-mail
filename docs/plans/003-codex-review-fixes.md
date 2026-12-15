# 003 — 核心引擎与前后端稳定性审查修复记录

针对核心同步引擎、AI 隔离护栏、草稿编辑器与界面交互的全量代码审查结论，集中修复 5 项高优先级问题与 11 项功能/数据一致性问题。

## 目标

- 修复双通道重复发信、AI 纯内网隔离缺口、草稿被后台刷新清空、AI 润色覆盖另一封草稿、续写服务器草稿丢失密送与附件等 5 个 P1 问题。
- 按审查「建议修复顺序」处理 11 个 P2 功能与数据一致性问题。
- 不破坏现有视觉语言、数据契约与 `AGENTS.md` 红线；不做与问题无关的重构。

## 范围

- Go 后端：`mail_dual_transport.go`、`ai_engine.go`、`mail_service.go`、`mail_push.go`、`mail_store.go`、`mail_types.go`、`ai_briefing.go`、`ai_decision.go`、`exchange_graph.go`（如需）、相关 `_test.go`。
- 前端：`src/components/ComposeDraftModal.tsx`、`src/components/TodayBriefingPane.tsx`、`src/components/MailListPane.tsx`、`src/App.tsx`（如需）。
- 新增回归测试覆盖上述问题。

## 决策

### P1-1 双通道重复发信（`mail_dual_transport.go`）

- **根因**：`runEWSDual` 在 EWS 分支把 `ewsProbeTimeout`（3s）用于所有操作，包括写操作；服务端已受理但回执超时，会被 `isNetworkUnreachableError` 判为内网不可达并自动切 EAS 再发一次。
- **决策**：
  - 写操作不再使用 3s 探测超时，改用由调用方 `ctx` 控制的正常超时（写操作本身不自行缩短超时）。
  - EWS 写操作返回超时/网络类错误时，**不自动切换 EAS 重试**，直接把「投递结果未知」错误返回给用户，避免重复投递。
  - 只读操作（同步/拉取）保持原有「探测超时 + 自动切 EAS」调度不变。
  - 新增 `runEWSDualWrite`（写操作专用调度）并替换 `SendMail`、`ReplyMail`、`ForwardMail`、`DeleteMessage`、`SetMessageRead` 等写路径上的调用；只读路径继续使用 `runEWSDual`。

### P1-2 AI 纯内网隔离（`ai_engine.go`）

- **根因**：仅在发起请求前校验配置 URL；默认 HTTP 客户端跟随重定向；直接信任 `.internal/.local/.corp` 等后缀。
- **决策**：
  - 为 `intranetOnly` 模式提供带 `DialContext` / `Control` 的实际连接层校验：解析目标主机名并校验每个目标 IP 为回环或私有网段（含 IPv4/IPv6 私有、链路本地），否则拒绝连接。
  - `http.Client.CheckRedirect` 在 `intranetOnly` 时对每一跳重定向执行同样的 URL/IP 校验，禁止跳转到外部地址。
  - 收紧域名后缀信任：`.internal/.local/.corp` 仅在解析后 IP 仍属于私有/回环网段时放行（做 DNS 解析校验）；无法解析或解析为公网 IP 一律拦截。
  - 关闭 `intranetOnly` 时保持原有行为不变。
  - 修改后同步更新 `SaveAIConfig` 校验与 `TestAIConnection` 调用路径（两者共用同一客户端校验）。

### P1-3 后台刷新清空撰写中草稿（`src/components/ComposeDraftModal.tsx`）

- **根因**：初始化 `useEffect` 依赖 `accounts` 数组；后台刷新元数据后 `accounts` 变化导致重新初始化编辑器。
- **决策**：
  - 初始化仅在「打开弹窗」或「切换草稿（draftId / remoteId 变化）」时执行，依赖移除 `accounts`。
  - 默认账号选择改为在打开时以 ref 读取最新 `accounts`，避免因账号列表刷新重新初始化。
  - 保持「同一打开会话内编辑内容不被覆盖」。

### P1-4 AI 润色覆盖另一封草稿（`src/components/ComposeDraftModal.tsx`）

- **根因**：`handleRunAIDraft` 返回后直接 `setBody(generated)`，未校验当前草稿身份与编辑版本。
- **决策**：
  - 每次 `handleRunAIDraft` 发起时记录会话标识（当前 draftId/remoteId + 发起时的 `body` 快照 + 会话计数器）。
  - 返回后仅当会话标识仍一致且正文仍与发起时一致（未被用户修改/未切换草稿）才回写；否则丢弃结果。
  - 关闭/重开弹窗（`open` 变化）或切换草稿时使会话标识失效。

### P1-5 续写服务器草稿丢失密送与附件（`mail_service.go` / `mail_types.go`）

- **根因**：`OpenServerDraft` 只映射 `To/Cc/Subject/Body`，`LocalDraft` 无密送与附件字段；`RemoteBodyResult` 未拉取 Graph 草稿的 `bccRecipients`。
- **决策**：
  - `RemoteBodyResult` 增加 `Bcc []EmailAddress`；Graph `FetchMessageBody` 增加读取 `bccRecipients`（`$select` 增补 `bccRecipients`）。
  - `LocalDraft` 增加可选的附件引用字段（保持向后兼容的 JSON/DB 列），用于本地保存服务器草稿的附件引用；发送/续写时按需从原服务器草稿下载附件字节。
  - `OpenServerDraft` 映射 `Bcc` 与附件元信息；发送草稿时若本地附件路径为空，则通过原草稿附件按需抓取补全。
  - 优先在草稿原地编辑发送（Graph/EWS 对已有 RemoteID 的草稿沿用原草稿 ID），发送成功后清理原服务器草稿（已有 `cleanupDraftAfterSend` 路径）。

### P2-6 默认同步包含草稿目录（`mail_service.go`）

- 同步主循环 `isPrimary` 增加 `f.FolderType == "drafts"`，使账号同步后服务器草稿目录一并进入本地索引。

### P2-7 发送后清理服务器草稿索引（`mail_service.go`）

- `cleanupDraftAfterSend` 删除本地草稿后，同时按原 `RemoteID` 从本地 `messages` 索引移除对应服务器草稿记录（Graph/EWS 均处理），避免列表残留「已发送草稿」。

### P2-8 关闭自动同步后不建立 EAS 推送（`mail_push.go`）

- `startEASPushSupervisor` 的 `reconcile()` 读取 `store.GetSyncSettings()`；`AutoSyncMinutes <= 0` 时跳过创建新 worker，并停止已有 worker。Ping 只在允许自动同步时建立。

### P2-9 定时轮询触发 AI 分流（`mail_service.go`）

- `runBackgroundPollOnce` 在 `newlyArrived` 非空时按账号调用 `triggerAutoDecisionAsync`（与该函数内已有开关判断一致：`cfg.Enabled && cfg.AutoAnalyzeOnSync`）。

### P2-10 Dock 未读数不重复扣减（`mail_service.go` / `mail_store.go`）

- 根因：`SetLocalArchived` 对未读邮件归档时扣减未读数，后续 `SetMessageRead` 又把同一封未读归档邮件再次扣减。
- 决策：未读计数以「文件夹内未读且未归档」口径为准；归档/已读变更时重新按本地数据修正，或保证已归档邮件不参与未读扣减（`SetMessageRead` 对已归档邮件不扣减；`SetLocalArchived` 扣减后归档邮件不再被扣）。以最小改动实现并在测试中验证「两封未读 → 归档一封 → 打开归档邮件」结果仍为 1。

### P2-11 系统待办未归档前持续保留（`ai_briefing.go`）

- 根因：`GetTodayBriefing` 只看收件箱最近 80 封并在 20 条处截断；`系统待办` 也被 20 条上限与 80 封窗口挤出。
- 决策：
  - 从本地 SQLite 独立查询未归档的「系统待办」记录（`local_archived = 0`、AI 分类为系统待办），不依赖 80 封窗口。
  - 「待你行动」上限 20 条对系统待办豁免：系统待办单独保留，直到用户归档才消失。
  - 保持按需同步方向：只查询本地库，不扩大邮件拉取范围。

### P2-12 已回复邮件不再显示待答复（`ai_decision.go`）

- 根因：今日聚焦读旧 AI 分类，未结合 `lastVerb`。
- 决策：在 `GetTodayBriefing` 组装 / 展示层对 `lastVerb == "replied" | "replied_all" | "forwarded"` 的已处理邮件排除出「待你行动」；同步调整 `evaluateDecisionTruthTable` 的已回复分支（已回复统一归为已处理，不落 action）。

### P2-13 手动分流破坏跟进雷达（`ai_decision.go`）

- 根因：`sent_by_me` 分支无条件写 `fyi_sent`，覆盖了已发出的「等回复（waiting）」记录。
- 决策：`evaluateDecisionTruthTable` 的 `sent_by_me` 分支保留既有 `waiting` 分类（若已有 `waiting` meta 则不改写为 `fyi_sent`）；已发出且已有 waiting 记录的，手动强制分流也不降级。

### P2-14 跨账号简报缓存串号（`src/components/TodayBriefingPane.tsx`）

- 根因：`digests` / `expandedGroups` 只以 `group.id`（`noise-cc` / `noise-system`）为 key，切换账号后串用旧结果。
- 决策：缓存 key 加入账号维度（`accountId + ':' + groupId`），切换账号后自然隔离；或在 `accountId` 变化时清空缓存。以 key 拼账号优先（避免额外 effect）。

### P2-15 今日聚焦 J/K 导航选错邮件（`src/App.tsx`）

- 根因：`messages` 在 `today` 视图不刷新（`refreshMessages` 对 today 直接 return），J/K 仍用旧 `messages`。
- 决策：`today` 视图下 J/K 在「今日聚焦」可见列表（actionMessages + waitingItems + noiseGroup.messages 的合集）内导航；不把旧收件箱 `messages` 当作导航源。同步避免选中后误标已读（仅在确实打开今日聚焦列表中的邮件时加载）。

### P2-16 草稿箱内全局搜索失效（`src/components/MailListPane.tsx`）

- 根因：渲染顺序 `activeView === 'drafts'` 分支先于 `isSearchMode` 分支，搜索结果获得了但不展示。
- 决策：把 `isSearchMode` 分支提前到 `drafts` 分支之前（或让 `drafts` 分支服从 `isSearchMode`），保证搜索态优先渲染搜索结果。

## 步骤

1. 后端 P1-1、P1-2：`mail_dual_transport.go`、`ai_engine.go` + 单测。
2. 前端 P1-3、P1-4：`ComposeDraftModal.tsx`。
3. 后端 P1-5：`mail_types.go`、`exchange_graph.go`、`mail_service.go`、`mail_store.go`。
4. 后端 P2-6 ~ P2-13。
5. 前端 P2-14 ~ P2-16。
6. 全量验证。

## 验证

- `go test -count=1 ./...`
- `go test -race -count=1 ./...`
- `go vet ./...`
- `pnpm build`
- 新增回归测试覆盖：双通道超时不重复投递、内网模式重定向/公网 IP 拦截、草稿初始化不因 accounts 变化重跑、AI 润色跨草稿不回写、服务器草稿保留 Bcc/附件、草稿目录默认同步、发送后清理草稿索引、自动同步关闭不建 Ping、轮询触发分流、未读计数、系统待办保留、已回复不显示待答复、手动分流保留 waiting、前端 smoke 检查。

## 实施结果（按序）

### P1
1. **双通道重复发信** — 新增 `runEWSDualWrite` + `isDefiniteNetUnreachableError`（`mail_dual_transport.go`），写路径（Send/Reply/Forward/Delete/SetRead/Create/Rename/DeleteFolder/Move/SetFlag/UpdateCategories/RespondMeeting/SetOofSettings）改用 `runEWSDualWrite`；写操作用调用方完整 ctx，超时等结果未知错误不再自动切 EAS 重试。只读路径保留 `runEWSDual`。
2. **AI 纯内网隔离** — `ai_engine.go` 新增 `isIntranetIP`/`resolveIntranetHost`/`newAIHTTPGuardClient`；连接层 DialContext 与 `CheckRedirect` 均校验目标为回环/私网，禁用代理；不再无条件信任 `.internal/.local/.corp` 后缀（需解析为私网）。`getAIHTTPClient(intranetOnly)` 在隔离时返回受保护客户端。
3. **后台刷新清空草稿** — `ComposeDraftModal.tsx` 初始化 effect 依赖从 `[open, composeCtx, accounts]` 改为 `[open, composeCtx]`，用 `accountsRef` 读取最新账号列表。
4. **AI 润色覆盖另一草稿** — 新增 `composeSessionRef`（每次打开/切草稿递增）与 `bodyRef`，`handleRunAIDraft` 记录发起会话与正文快照，返回时校验会话与正文未变才回写。
5. **续写服务器草稿丢密送/附件** — `RemoteBodyResult` 增加 `Bcc`，Graph `FetchMessageBody` 追加 `bccRecipients`、EWS 追加 `BccRecipients` 解析；`MessageDetail` 增加 `bcc`；`message_bodies` 增加 `bcc_json` 列缓存密送；`LocalDraft` 增加 `Attachments []DraftAttachmentRef`（`local_drafts.attachments_json`）；`OpenServerDraft` 填充 Bcc 与附件引用；`SendMail/ReplyMail/ForwardMail` 通过 `resolveDraftAttachmentPayloads` 按需取回草稿附件字节；前端展示草稿附件引用。

### P2
6. 默认同步 `isPrimary` 增加 `f.FolderType == "drafts"`（`mail_service.go`）。
7. `cleanupDraftAfterSend` 发送后按 `RemoteID` 清理本地草稿索引记录（新增 `DeleteDraftMessageByRemoteID`）。
8. `startEASPushSupervisor` 的 reconcile 读取 `AutoSyncMinutes`，为 0 时停止并跳过 EAS Ping worker。
9. `runBackgroundPollOnce` 对 `newlyArrived` 的账号调用 `triggerAutoDecisionAsync`。
10. `SetMessageRead` 对已归档邮件（`LocalArchived`）不再调整未读计数，避免重复扣减。
11. 新增 `ListUnarchivedSystemTodos`，`GetTodayBriefing` 独立查询未归档系统待办并豁免 20 条上限。
12. `GetTodayBriefing` 跳过 `LastVerb != ""` 且旧分类为 action 的邮件（系统待办除外）。
13. `AnalyzeMessagesSystemOne` 对 `sent_by_me` 且已有 `waiting` 记录保留 waiting，不降级为 fyi_sent。
14. `TodayBriefingPane` 的 `digests`/`expandedGroups` 缓存键加 `accountId::` 前缀；App 传入 `accountId`。
15. `App.tsx` 键盘 J/K 在 `today` 视图基于 `todayBriefing` 可见列表导航。
16. `MailListPane.tsx` 的 `drafts` 分支加 `!isSearchMode` 条件，让搜索结果分支优先。

### 验证
- `go build ./...`：通过
- `go vet ./...`：通过
- `go test -count=1 ./...`：通过
- `go test -race -count=1 ./...`：通过
- `pnpm build`：通过（存在 Vite 分包体积 > 500 KB 的既有警告）
- 新增回归测试：`TestDualTransportWriteDoesNotRetryOnTimeout`、`TestIntranetGuardBlocksRedirectAndPublicTarget`、`TestOpenServerDraftPreservesBccAndAttachments`、`TestGraphFetchMessageBodyParsesBcc`、`TestArchivedUnreadDoesNotDoubleDecrement`、`TestSystemTodoPersistsBeyondActionCap`、`TestRepliedMailExcludedFromActionList`、`TestManualTriagePreservesWaitingFollowUp`

## 复审加固记录

1. **AI 内网客户端（P1-2 回归）** — `ai_engine.go` 新增 `resolveIntranetIPs`（单次解析、返回全部经校验 IP），`DialContext` 直接拨返回的 IP 并逐个尝试（`localhost` 回退 `127.0.0.1`/`::1`，兼容仅监听 IPv4 的本地服务）；`validateAIEndpointGuardrail`/`CheckRedirect` 仍用 `resolveIntranetHost`。`MailService` 新增 `aiGuardMu`/`aiGuardedClient` 缓存复用受保护客户端（`getAIGuardedClient`），避免每次调用新建 Transport 泄漏连接池。新增测试 `TestIntranetGuardClientReuseAndLocalhostFallback`。
2. **续写草稿丢附件（P1-5 遗漏）** — `resolveDraftAttachmentPayloads` 对缺失/查找失败/`DownloadAttachment` 失败/`os.ReadFile` 失败均返回明确错误并中止发送，不再静默丢附件。新增测试 `TestResolveDraftAttachmentFailsLoudly`。
3. **系统待办边界（P2-11）** — `ListUnarchivedSystemTodos` 增加 `f.folder_type = 'inbox'`，移到废纸篓/其他目录的系统待办不再被召回。测试 `TestSystemTodoPersistsBeyondActionCap` 补充该边界。
4. **搜索态 J/K 导航（P2-15 边界）** — `App.tsx` 的 J/K 导航优先使用搜索激活态的 `searchResult`（local+remote），再回退 `todayBriefing`/`messages`；依赖数组补 `committedSearchQuery`、`searchResult`。
5. **AI 润色会话边界（P1-4 边界）** — `ComposeDraftModal.tsx`：`!open` 时也递增 `composeSessionRef`；`catch`/`finally` 均校验会话才 `setErrorMsg`/`setAiDrafting(false)`；新会话初始化重置 `aiDrafting`。

### 复审后验证
- `go vet ./...`：通过
- `go test -count=1 ./...`：通过
- `go test -race -count=1 ./...`：通过
- `pnpm build`：通过
- `git diff --check`：通过
