/**
 * 渐进式交互（Issue #54）的纯决策函数。
 *
 * 页面只负责渲染与状态切换，折叠阈值、默认态与徽标收敛规则统一集中在这里，
 * 便于用 `node --experimental-strip-types --test` 覆盖默认态与边界状态。
 */

/** 附件区超过 4 个时才折叠，避免少量附件多出一次无意义点击。 */
export const ATTACHMENT_FOLD_LIMIT = 4;
/** 跟进雷达默认最多展示 3 条，其余由「查看全部 (N)」展开。 */
export const FOLLOW_UP_VISIBLE_LIMIT = 3;
/** 建议行动说明超过约一行（约 36 个字符或含换行）才视为需要「详情」展开。 */
export const AI_ACTION_DETAIL_LONG_LENGTH = 36;

const COMMON_SYSTEM_FOLDER_TYPES = new Set(['inbox', 'drafts', 'sent', 'deleted', 'archive', 'junk']);

export function isCommonSystemFolder(folderType: string): boolean {
  return COMMON_SYSTEM_FOLDER_TYPES.has(folderType);
}

export interface FolderTreeLike<F> {
  folder: F;
  children: FolderTreeLike<F>[];
}

export interface FolderLike {
  id: string;
  folderType: string;
}

export interface SplitFolderRootsResult<N> {
  system: N[];
  custom: N[];
}

/** 将顶层文件夹节点分为「常用系统文件夹」与「自定义文件夹」两组，自定义组默认折叠进「更多文件夹」。 */
export function splitFolderRoots<F extends FolderLike, N extends FolderTreeLike<F>>(
  roots: N[]
): SplitFolderRootsResult<N> {
  const system: N[] = [];
  const custom: N[] = [];
  for (const node of roots) {
    if (isCommonSystemFolder(node.folder.folderType)) {
      system.push(node);
    } else {
      custom.push(node);
    }
  }
  return { system, custom };
}

/** 当前选中的文件夹是否位于这组节点（含子孙节点）内，用于自动展开「更多文件夹」。 */
export function folderTreeContainsId<F extends { id: string }, N extends FolderTreeLike<F>>(
  roots: N[],
  folderId: string | null | undefined
): boolean {
  if (!folderId) return false;
  const stack: FolderTreeLike<F>[] = [...roots];
  while (stack.length > 0) {
    const node = stack.pop()!;
    if (node.folder.id === folderId) return true;
    stack.push(...node.children);
  }
  return false;
}

export type AccountStatusTone = 'paused' | 'error' | 'eas';

export interface AccountStatusBadge {
  label: string;
  tone: AccountStatusTone;
}

/**
 * 账号行默认只显示状态圆点 + 别名；只有异常 / 暂停 / 切换到外网免 VPN 通道时才展示轻量状态徽标。
 * 协议类型与同步窗口信息不再常驻右侧，改由账号行 title 提示承载。
 */
export function accountStatusBadge(account: {
  paused?: boolean;
  syncStatus?: string;
  easFallbackEndpoint?: string;
  activeTransport?: string;
}): AccountStatusBadge | null {
  if (account.paused) return { label: '已暂停', tone: 'paused' };
  if (account.syncStatus === 'error') return { label: '同步异常', tone: 'error' };
  if (account.easFallbackEndpoint && account.activeTransport === 'eas') {
    return { label: '免VPN', tone: 'eas' };
  }
  return null;
}

export function visibleAttachmentCount(total: number, expanded: boolean): number {
  if (expanded || total <= ATTACHMENT_FOLD_LIMIT) return total;
  return ATTACHMENT_FOLD_LIMIT;
}

export function attachmentToggleLabel(total: number, expanded: boolean): string | null {
  if (total <= ATTACHMENT_FOLD_LIMIT) return null;
  return expanded ? '收起部分附件' : `显示全部 (${total})`;
}

export interface AiSummaryLike {
  summaryPoints?: string[];
  intentReplies?: unknown[];
  extractedAction?: {
    label?: string;
    detail?: string;
  } | null;
  summarizedAt?: number;
  summaryModel?: string;
}

export function isLongActionDetail(detail: string | null | undefined): boolean {
  const text = (detail || '').trim();
  if (!text) return false;
  return text.length > AI_ACTION_DETAIL_LONG_LENGTH || /\r?\n/.test(text);
}

/**
 * 仅当摘要卡确实存在可展开内容（要点、一键拟稿、较长建议行动说明、模型/生成时间）时才显示「详情」，
 * 避免没有额外信息的摘要卡出现无意义的折叠按钮。
 */
export function hasExpandableAiDetails(
  ai: AiSummaryLike | null | undefined,
  hasDetail: boolean
): boolean {
  if (!ai) return false;
  if ((ai.summaryPoints?.length ?? 0) > 0) return true;
  if (hasDetail && (ai.intentReplies?.length ?? 0) > 0) return true;
  if (isLongActionDetail(ai.extractedAction?.detail)) return true;
  if ((ai.summarizedAt ?? 0) > 0) return true;
  if ((ai.summaryModel || '').trim().length > 0) return true;
  return false;
}

/** 摘要卡展开区底部元数据文案：`由 {model} 于 {time} 生成`，缺模型时退化为 `{time} 生成`。 */
export function aiSummaryMetaText(input: {
  timeLabel?: string;
  summaryModel?: string;
}): string {
  const model = (input.summaryModel || '').trim();
  const time = (input.timeLabel || '').trim();
  if (model && time) return `由 ${model} 于 ${time} 生成`;
  if (model) return `由 ${model} 生成`;
  if (time) return `${time} 生成`;
  return '';
}

export function visibleFollowUpCount(total: number, expanded: boolean): number {
  if (expanded || total <= FOLLOW_UP_VISIBLE_LIMIT) return total;
  return FOLLOW_UP_VISIBLE_LIMIT;
}

export function followUpToggleLabel(total: number, expanded: boolean): string | null {
  if (total <= FOLLOW_UP_VISIBLE_LIMIT) return null;
  return expanded ? '收起' : `查看全部 (${total})`;
}

/** 外部导航/通知恢复选中的邮件落在第 4 条及以后时，自动展开跟进雷达，保证能滚入可视区。 */
export function shouldAutoExpandFollowUps(
  selectedMessageId: string | null | undefined,
  items: { message: { id: string } }[]
): boolean {
  if (!selectedMessageId) return false;
  const index = items.findIndex((item) => item.message.id === selectedMessageId);
  return index >= FOLLOW_UP_VISIBLE_LIMIT;
}

export type TodayTriageBarState = 'progress' | 'unavailable' | 'pending' | 'hidden';

/**
 * 今日聚焦「还有 N 封待 AI 分类」单行渐进条的状态机：
 * 进行中（进度条）> 服务不可用（中性提示 + 重试）> 空闲待分类（立即分类）> 全部完成（隐藏）。
 */
export function todayTriageBarState(input: {
  triaging: boolean;
  aiUnavailable?: boolean | null;
  hasData: boolean;
  unanalyzedCount?: number | null;
}): TodayTriageBarState {
  if (input.triaging) return 'progress';
  if (input.aiUnavailable) return 'unavailable';
  if (input.hasData && (input.unanalyzedCount ?? 0) > 0) return 'pending';
  return 'hidden';
}

export interface UnreadAccountLike {
  id: string;
  paused?: boolean;
}

export interface UnreadFolderLike {
  id: string;
  accountId: string;
  folderType: string;
  unreadCount: number;
}

/**
 * 文件夹行仅显示自身未读数（严禁累加子文件夹未读数）；0 或负数不显示角标。
 */
export function folderOwnUnreadBadge(folder: { unreadCount: number }): number | undefined {
  return folder.unreadCount > 0 ? folder.unreadCount : undefined;
}

/**
 * 计算顶端「邮件视图 → 收件箱」未读汇总角标：
 * - 口径与后端 GetInboxUnreadCount 一致，仅汇总未暂停账号的主收件箱（folderType === 'inbox'），不含各子文件夹；
 * - activeAccountId === 'all' 时汇总全部未暂停账号；选中单账号时仅取该账号（若已暂停则返回 0）。
 */
export function computeInboxUnreadBadge(
  accounts: readonly UnreadAccountLike[],
  folders: readonly UnreadFolderLike[],
  activeAccountId: string
): number {
  const activeAccountIds = new Set(
    accounts.filter((a) => !a.paused).map((a) => a.id)
  );
  if (activeAccountId !== 'all' && !activeAccountIds.has(activeAccountId)) {
    return 0;
  }
  let total = 0;
  for (const folder of folders) {
    if (folder.folderType !== 'inbox') continue;
    if (activeAccountId === 'all') {
      if (!activeAccountIds.has(folder.accountId)) continue;
    } else if (folder.accountId !== activeAccountId) {
      continue;
    }
    if (folder.unreadCount > 0) {
      total += folder.unreadCount;
    }
  }
  return total;
}

export type OpenMessageReason = 'user-open' | 'notification' | 'advance' | 'restore';

/**
 * 判定打开邮件时是否自动标为已读：
 * 仅用户显式点击/键盘明确打开或点击通知才自动标读；
 * 刷新/列表移除导致的自动改选（advance）与恢复选中（restore）严禁自动标读，杜绝未读列表 A→B→C 级联标读。
 */
export function shouldMarkReadOnOpen(
  reason: OpenMessageReason,
  view: string,
  searchActive: boolean
): boolean {
  if (reason !== 'user-open' && reason !== 'notification') return false;
  return searchActive || view !== 'drafts';
}

/** 已落库读态按版本合并；网络完成不参与界面读态结算。 */
export function createReadCommitTracker() {
  let sequence = 0;
  const latest = new Map<string, { version: number; isRead: boolean; sequence: number }>();
  return {
    snapshot: () => sequence,
    accept({messageId, version, isRead}: {messageId: string; version: number; isRead: boolean}) {
      if ((latest.get(messageId)?.version ?? -1) >= version) return false;
      latest.set(messageId, {version, isRead, sequence: ++sequence});
      return true;
    },
    merge<T extends {id: string; isRead: boolean; readStateRevision?: number}>(message: T, since: number): T {
      const commit = latest.get(message.id);
      return commit && (message.readStateRevision !== undefined ? commit.version > message.readStateRevision : commit.sequence > since)
        ? {...message, isRead: commit.isRead, readStateRevision: commit.version} : message;
    },
  };
}
