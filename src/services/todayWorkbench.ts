/** 「今日聚焦」全宽双列 AI 指挥台的状态判定纯函数（便于 Node 单测直连）。 */

/** 判断当前主窗口是否应展开为全宽双列「今日聚焦」指挥台。 */
export function shouldUseWideTodayWorkbench(input: {
  activeView: string;
  searchActive: boolean;
  selectedMessageId: string | null;
}): boolean {
  return input.activeView === 'today' && !input.searchActive && !input.selectedMessageId;
}

/** 仅在「全部账号」视角下复用菜单栏全局 AI 概览，避免单账号视图串入其他账号数据。 */
export function canUseGlobalOverviewInToday(accountId: string): boolean {
  return accountId === 'all';
}

/** 判断在无弹窗、无勾选、无搜索词时按 Esc 是否应退出「今日聚焦」分栏阅读态并返回全景工作台。 */
export function shouldExitTodayReadingOnEscape(input: {
  activeView: string;
  searchActive: boolean;
  selectedMessageId: string | null;
  hasBlockingOverlay: boolean;
  checkedCount: number;
  hasSearchQuery: boolean;
}): boolean {
  if (input.hasBlockingOverlay || input.checkedCount > 0 || input.hasSearchQuery) {
    return false;
  }
  return input.activeView === 'today' && !input.searchActive && Boolean(input.selectedMessageId);
}
