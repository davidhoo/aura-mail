# 010 — 主窗口「今日聚焦」升级为全宽双列 AI 指挥台

- 关联 Issue：`#60`（Phase 2）
- 前置依赖：`#59` / PR `#61`（已合入 `main`）

---

## 一、背景与目标

此前主窗口中 `TodayBriefingPane` 被限制在左侧固定列表宽度（`listWidth`）内，右侧占据 60%+ 宽度的 `MailDetailPane` 在未选中邮件时留白较多，使「今日聚焦」更像一条细长列表。

Phase 2 将「今日聚焦」升级为 **全宽双列 AI 指挥台**，并与 `#59` 菜单栏面板共享同一套 AI 宏观概览缓存与下一步行动建议引擎。

---

## 二、布局状态机与键盘协作

| 状态 | 判定条件 | 布局表现 | 退出/切换 |
| :--- | :--- | :--- | :--- |
| **全宽双列指挥台** | `activeView === 'today' && !isSearchActive && !selectedMessageId` | 横跨中栏 + 右栏全宽，隐藏拖拽分栏手柄与空 `MailDetailPane`；内部采用 `max-w-[1160px]` 居中 Hero + 7/5 双列网格 | 点击任意邮件卡片或行动建议项进入分栏阅读态 |
| **分栏阅读态** | `activeView === 'today' && !isSearchActive && Boolean(selectedMessageId)` | 恢复左侧 `listWidth` 紧凑单列 + 可拖拽手柄 + 右侧 `MailDetailPane` | 点击顶栏「全景工作台」按钮或按 `Esc`（无弹窗/勾选/搜索词时）清除该视图列表记忆并回到全宽指挥台 |

---

## 三、同源数据复用与防跨账号串号

- **全部账号视图（`accountId === 'all'`）**：
  - 复用 `mailClient.getMenuBarSnapshot()` / `mailClient.refreshMenuBarOverview(true)`，在 Hero 区展示同源 AI 宏观概览（来源标签、一句话态势、要点、手动刷新），在左主列展示同源「下一步行动建议」（Top 3~5）。
- **单账号视图（`accountId !== 'all'`）**：
  - 由 `canUseGlobalOverviewInToday(accountId)` 拦截全局快照展示，退回该账号独立的自然语言简报头与本地四格统计（`待你行动` / `超期跟进` / `已折叠` / `待分类`），**严防跨账号串号**。

---

## 四、视觉与安全红线

1. **2026 Apple 原生通透美学与 Zero Layout Shift**：
   - 保持柔和浅色玻璃卡片与克制强调色；待办卡片悬停操作保持固定高度与绝对定位透明度过渡，无行高抖动。
2. **永久 Draft-Only**：
   - 「下一步行动建议」中的回复与催办仅打开草稿撰写弹窗，由用户显式确认发送，绝不自动外发或删信。
3. **可访问性**：
   - 返回全景工作台、刷新概览、本地归档、稍后提醒等按钮均提供清晰 `aria-label` 与 `title`。

---

## 五、验收清单

- `src/services/todayWorkbench.test.ts` 覆盖全宽判定、防跨账号串号、`Esc` 返回条件。
- `go vet ./...`、`go test -race -count=1 ./...`、`pnpm run test:selection`、`pnpm build`、`pnpm run mygo:build`、`git diff --check` 全部 0 报错通过。
