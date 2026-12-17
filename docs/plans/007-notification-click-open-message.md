# 007 — 点击「新邮件」通知直达对应邮件

关联 Issue：[#36 点击「新邮件」通知直达对应邮件](https://github.com/liuweifeng/aura-mail/issues/36)

## 目标

- 点击 macOS 原生「新邮件」通知后，主窗口被唤起并聚焦，同时定位并打开通知对应的邮件详情。
- 无论当前处于今日聚焦、搜索、其他文件夹或账号视图，都能自动切到目标邮件所在视图并选中、加载正文。
- 应用退出后点击系统通知中心保留的通知，重新启动后也能定位到对应邮件；目标邮件已删除或找不到时给出友好轻提示，不崩溃、不空白。
- 保持现有通知行为不变：设置开关、静音、实时推送标记、Dock 红点与轻跳。

## 范围

- Go：`notification_click.go`（通知 ID 解析、前端就绪桥接、`mail:notification-click` 事件）、`mail_service.go`（`LocateMessage` / `NotificationClickReady`）、`mail_types.go`（`MessageLocation`）、`main.go`（`App.OnNotificationClick`、窗口恢复/聚焦、事件推送）。
- 前端：`src/App.tsx`（通知订阅与目标邮件打开流程）、`src/services/mailClient.ts`、`src/services/listSelection.ts`。
- 生成文件：`mygo.ts`（`pnpm mygo:generate`）。
- 测试：`notification_click_test.go`、`src/services/listSelection.test.ts`。

## 决策

### A. 通知点击事件与启动暂存

- 沿用 `mygo.App.OnNotificationClick`，在 `App.Run()` 之前注册，保证因点击通知而启动应用时也能收到 ID；从 `mail-new-<messageID>` 解析目标邮件 ID。
- Go 侧新增 `mail:notification-click` 事件，把目标邮件 ID 推给主窗口前端；点击时先恢复最小化、显示并聚焦主窗口（`App.Show` + `Window.Show/Focus`），再推送事件。
- 前端在 React 挂载并订阅事件后调用 `NotificationClickReady`；Go 侧在此之前收到的点击（含启动时点击）暂存最后一次目标邮件 ID，等待前端就绪时取走，避免页面尚未订阅时事件丢失。
- 通知 ID 沿用 `mail-new-` + `newlyArrived[0].ID`，多封汇总通知打开其中第一封（与通知正文展示的发件人/主题一致）。

### B. 定位与切换视图

- Go 侧 `LocateMessage` 按邮件 ID 返回本地摘要与所在文件夹；本地不存在时返回明确的中文错误。
- 前端根据摘要状态解析目标列表范围（`notificationMessageScope`）：
  - 本地归档 → `archived` 视图；稍后处理 → `snoozed` 视图；
  - 收件箱目录 → 该账号 `inbox` 视图；
  - 其他目录 → 该账号对应 `folder` 视图。
- 切换时清除搜索并退出今日聚焦，记录目标列表记忆，待列表刷新后由选中对齐逻辑找到目标邮件、加载正文详情并标为已读；若目标不在列表中则提示「该邮件已不在当前列表中，可能已被删除或移动」。
- 当前视图范围已与目标一致时（例如从搜索点回同一视图），主动刷新列表，确保新到邮件进入可见列表。

## 步骤

1. 新增通知 ID 解析、前端就绪桥接与事件，扩展 `MailService` 的 `LocateMessage` / `NotificationClickReady`，更新 `main.go` 的通知点击处理并恢复/聚焦窗口。
2. 运行 `pnpm mygo:generate` 更新 `mygo.ts`。
3. 前端新增通知订阅、目标范围解析与待定位邮件处理，补单元测试。
4. 更新 README 功能描述，运行完整校验。

## 验证

- `go vet ./...`
- `go test -race -count=1 ./...`
- `pnpm test:selection`
- `pnpm build`
- `pnpm mygo:build`（本地无私钥时按既有兼容方式通过）
- 脱敏检查：新增文件不出现真实邮箱、真实姓名、公司或凭据信息
- 人工验证：点击单封/多封通知、在今日聚焦/搜索/其他文件夹/最小化窗口状态下点击、应用退出后点击通知中心保留通知、目标邮件已删除时点击。
