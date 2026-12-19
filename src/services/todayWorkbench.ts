/** 「今日聚焦」全宽双列 AI 指挥台的状态判定纯函数（便于 Node 单测直连）。 */

export type TodayHeroMode = 'global-ready' | 'global-loading' | 'single-account';

export type TodayNextActionKind =
  | 'archive_noise'
  | 'compose_followup'
  | 'open_message'
  | 'draft_reply'
  | 'noop';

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

/** 显式区分 Hero 三态：全部账号已就绪、全部账号加载/空快照占位、单账号视角。 */
export function resolveTodayHeroMode(accountId: string, hasGlobalOverview: boolean): TodayHeroMode {
  if (!canUseGlobalOverviewInToday(accountId)) {
    return 'single-account';
  }
  return hasGlobalOverview ? 'global-ready' : 'global-loading';
}

/**
 * 解析「下一步行动建议」的执行类型。
 * followup 未命中 waitingItems 时必须保守降级为 open_message，严禁误落入 draft_reply 给发件人自己起草 Re: 回复。
 */
export function resolveTodayNextActionKind(input: {
  actionType: string;
  hasMessageId: boolean;
  hasMatchedWaitingItem: boolean;
}): TodayNextActionKind {
  if (input.actionType === 'archive_noise') {
    return 'archive_noise';
  }
  if (!input.hasMessageId) {
    return 'noop';
  }
  if (input.actionType === 'followup') {
    return input.hasMatchedWaitingItem ? 'compose_followup' : 'open_message';
  }
  if (input.actionType === 'reply') {
    return 'draft_reply';
  }
  return 'open_message';
}

/** 判断在无弹窗、无勾选、无搜索词且未被局部浮层/输入框消费时，按 Esc 是否应退出「今日聚焦」分栏阅读态并返回全景工作台。 */
export function shouldExitTodayReadingOnEscape(input: {
  activeView: string;
  searchActive: boolean;
  selectedMessageId: string | null;
  hasBlockingOverlay: boolean;
  checkedCount: number;
  hasSearchQuery: boolean;
  defaultPrevented?: boolean;
}): boolean {
  if (
    input.defaultPrevented ||
    input.hasBlockingOverlay ||
    input.checkedCount > 0 ||
    input.hasSearchQuery
  ) {
    return false;
  }
  return input.activeView === 'today' && !input.searchActive && Boolean(input.selectedMessageId);
}
