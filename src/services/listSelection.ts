/**
 * 每份邮件列表在本次运行期间记住上次打开的邮件。
 * 列表身份由账号、视图、文件夹共同决定；搜索是临时列表，不写入这份记忆。
 * 当前打开的邮件从这份列表消失时，按消失前的屏幕行序改选下一封。
 * 切到另一份列表时不就近另选：记忆还在就恢复，已经不在就留白。
 */

export interface ListScope {
  accountId: string;
  view: string;
  folderId: string | null;
}

export interface NotificationTargetScope {
  accountId: string;
  view: 'inbox' | 'archived' | 'snoozed' | 'folder';
  folderId: string | null;
}

/**
 * 点击新邮件通知后，解析目标邮件所在的列表范围：
 * 已本地归档或稍后处理的邮件切到对应聚合视图，收件箱邮件切到所在账号收件箱，其余切到所在文件夹。
 */
export function notificationMessageScope(input: {
  accountId: string;
  folderId: string;
  localArchived?: boolean;
  localSnoozedUntil?: string;
  folderType?: string | null;
}): NotificationTargetScope {
  const accountId = input.accountId.trim() || 'all';
  const folderId = input.folderId.trim() || null;
  if (input.localArchived) {
    return { accountId, view: 'archived', folderId: null };
  }
  if ((input.localSnoozedUntil ?? '').trim()) {
    return { accountId, view: 'snoozed', folderId: null };
  }
  if (input.folderType === 'inbox') {
    return { accountId, view: 'inbox', folderId: null };
  }
  return { accountId, view: 'folder', folderId };
}

const SEP = '\u001f';

/** 非文件夹视图不把 folderId 算进身份，避免从文件夹退回收件箱时串号。 */
export function listSelectionKey(scope: ListScope): string {
  const folder = scope.view === 'folder' ? (scope.folderId ?? '') : '';
  return `${scope.accountId}${SEP}${scope.view}${SEP}${folder}`;
}

/** 搜索按「账号 + 关键词」单独成列表，避免沿用进入搜索前的选中邮件。 */
export function selectionModeKey(scope: ListScope, searchQuery: string): string {
  const query = searchQuery.trim();
  if (query) return `search${SEP}${scope.accountId}${SEP}${query}`;
  return listSelectionKey(scope);
}

/** 点击或 J/K 打开邮件时，写入哪一份记忆。搜索不回写进入搜索前的列表。 */
export function openedMessageMemoryTarget(input: {
  remember: boolean;
  searchActive: boolean;
  inCurrentResults: boolean;
}): 'list' | 'search' | 'none' {
  if (!input.remember) return 'none';
  if (input.searchActive) return input.inCurrentResults ? 'search' : 'none';
  if (!input.inCurrentResults) return 'none';
  return 'list';
}

const LOCAL_DRAFT_PREFIX = 'local-draft:';

/** 本地草稿没有邮件 id，用单独前缀放进同一套列表记忆。 */
export function localDraftSelectionId(draftId: string): string {
  return `${LOCAL_DRAFT_PREFIX}${draftId}`;
}

export function localDraftIdFromSelection(selectionId: string): string | null {
  return selectionId.startsWith(LOCAL_DRAFT_PREFIX)
    ? selectionId.slice(LOCAL_DRAFT_PREFIX.length)
    : null;
}

export interface DraftIdentity {
  id: string;
  accountId: string;
  remoteId?: string;
}

/** 草稿箱按当前账号过滤，并藏起已经在本地草稿里出现过的服务器副本。 */
export function draftsForAccount<L extends DraftIdentity, S extends DraftIdentity>(
  accountId: string,
  localDrafts: readonly L[],
  serverDrafts: readonly S[]
): { local: L[]; server: S[] } {
  const inAccount = (row: DraftIdentity) => accountId === 'all' || row.accountId === accountId;
  const local = localDrafts.filter(inAccount);
  const localRemote = new Set(local.map((d) => (d.remoteId || '').trim()).filter(Boolean));
  const server = serverDrafts.filter((row) => {
    if (!inAccount(row)) return false;
    const remoteId = (row.remoteId || '').trim();
    return !remoteId || !localRemote.has(remoteId);
  });
  return { local, server };
}

/**
 * 打开服务器草稿会在本地留下同一 remoteId 的副本，列表里原行会被藏起来。
 * 记忆要改指这封本地草稿，不能因为原行消失就把选中删掉。
 */
export function rememberedDraftAfterLocalCopy(
  rememberedId: string | null,
  localDrafts: readonly { id: string; remoteId?: string }[],
  serverDrafts: readonly { id: string; remoteId?: string }[],
  visibleIds: ReadonlySet<string>
): string | null {
  if (!rememberedId || visibleIds.has(rememberedId)) return rememberedId;
  const hidden = serverDrafts.find((row) => row.id === rememberedId);
  const remoteId = (hidden?.remoteId || '').trim();
  if (!remoteId) return rememberedId;
  const local = localDrafts.find((draft) => (draft.remoteId || '').trim() === remoteId);
  if (!local) return rememberedId;
  const nextId = localDraftSelectionId(local.id);
  return visibleIds.has(nextId) ? nextId : rememberedId;
}

/** 当前账号草稿箱里真正看得到的行。其他账号的草稿变化不能算进这份列表。 */
export function draftScrollIdentity(
  accountId: string,
  localDrafts: readonly DraftIdentity[],
  serverDrafts: readonly DraftIdentity[]
): string {
  const rows = draftsForAccount(accountId, localDrafts, serverDrafts);
  return `${rows.local.map((row) => row.id).join(SEP)}\u001e${rows.server.map((row) => row.id).join(SEP)}`;
}

/** 搜索只跟账号走。同一账号里换文件夹或视图时，已经返回的结果仍然有效。 */
export function sameAccountScope(prevScopeKey: string, nextScopeKey: string): boolean {
  return prevScopeKey.split(SEP)[0] === nextScopeKey.split(SEP)[0];
}

/**
 * 屏幕上的邮件行顺序。分组标题不是邻居。
 * 搜索用本次结果（本地命中在前）；今日聚焦按待行动、等回复、各噪音组内邮件的先后。
 */
export function screenRowIds(input: {
  searchActive: boolean;
  view: string;
  searchIds?: readonly string[];
  messageIds?: readonly string[];
  todayActionIds?: readonly string[];
  todayWaitingIds?: readonly string[];
  todayNoiseMessageIds?: readonly (readonly string[])[];
  draftIds?: readonly string[];
}): string[] {
  if (input.searchActive) return [...(input.searchIds ?? [])];
  if (input.view === 'today') {
    const ids = [...(input.todayActionIds ?? []), ...(input.todayWaitingIds ?? [])];
    for (const group of input.todayNoiseMessageIds ?? []) ids.push(...group);
    return ids;
  }
  if (input.view === 'drafts') return [...(input.draftIds ?? [])];
  return [...(input.messageIds ?? [])];
}

/**
 * 移动到目标文件夹后，当前视图还会不会留下这些邮件。
 * 未读、星标、归档、稍后处理不按文件夹过滤。今日聚焦要等列表刷新后再判断。
 */
export function moveRemovesFromView(input: {
  view: string;
  folderId: string | null;
  targetFolderId: string;
  targetFolderType: string;
}): boolean {
  switch (input.view) {
    case 'folder':
      return input.folderId !== input.targetFolderId;
    case 'inbox':
      return input.targetFolderType !== 'inbox';
    default:
      return false;
  }
}

/** 锚点离开可见列表后，先取下面第一封还在的，没有再取上面最近的一封。 */
function nextRemainingId(
  orderedIds: readonly string[],
  anchorId: string,
  visibleIds: ReadonlySet<string>
): string | null {
  const index = orderedIds.indexOf(anchorId);
  if (index < 0) return null;
  for (let i = index + 1; i < orderedIds.length; i += 1) {
    const id = orderedIds[i];
    if (id !== anchorId && visibleIds.has(id)) return id;
  }
  for (let i = index - 1; i >= 0; i -= 1) {
    const id = orderedIds[i];
    if (id !== anchorId && visibleIds.has(id)) return id;
  }
  return null;
}

/** 操作前的行序里跳过被移走的邮件，先向下再向上。 */
export function nextRowAfterDeparture(
  orderedIds: readonly string[],
  anchorId: string,
  removedIds: ReadonlySet<string>
): string | null {
  const visibleIds = new Set<string>();
  for (const id of orderedIds) {
    if (!removedIds.has(id)) visibleIds.add(id);
  }
  return nextRemainingId(orderedIds, anchorId, visibleIds);
}

/**
 * 打开服务器草稿的请求返回时，只有这次点击之后人没有离开过，才能弹出撰写窗口。
 * 切走再切回来、或进出搜索后选中被恢复成同一封，序号已经变了，旧请求必须作废。
 */
export function serverDraftOpenStillCurrent(input: {
  requestScopeKey: string;
  currentScopeKey: string;
  searchActive: boolean;
  selectedId: string | null;
  serverMessageId: string;
  localDraftId: string;
  requestEpoch: number;
  currentEpoch: number;
}): boolean {
  if (input.requestEpoch !== input.currentEpoch) return false;
  if (input.searchActive) return false;
  if (input.requestScopeKey !== input.currentScopeKey) return false;
  return (
    input.selectedId === input.serverMessageId ||
    input.selectedId === localDraftSelectionId(input.localDraftId)
  );
}

export type SearchBodyState = 'idle' | 'pending' | 'error' | 'results';

/** 搜索框有内容时，列表处在哪一种展示。失败不能继续伪装成「正在检索」。 */
export function searchBodyState(input: {
  query: string;
  resultQuery?: string | null;
  hasResult: boolean;
  searching: boolean;
  error?: string | null;
}): SearchBodyState {
  const query = input.query.trim();
  if (!query) return 'idle';
  if (input.hasResult && (input.resultQuery ?? '').trim() === query) return 'results';
  if (!input.searching && input.error) return 'error';
  return 'pending';
}

/** 搜索框里已经有关键词时，J/K 不能落到被挡住的文件夹列表。 */
export function searchOwnsNavigation(query: string): boolean {
  return query.trim().length > 0;
}

/** 只有当前关键词自己的结果返回后，才允许在搜索结果里移动。 */
export function searchResultsReady(
  committedQuery: string,
  resultQuery: string | null | undefined,
  hasResult: boolean
): boolean {
  const query = committedQuery.trim();
  return query.length > 0 && hasResult && (resultQuery ?? '').trim() === query;
}

export function rememberSelection(
  memory: Map<string, string>,
  scope: ListScope,
  messageId: string
): void {
  memory.set(listSelectionKey(scope), messageId);
}

export function forgetSelectionIfMatch(
  memory: Map<string, string>,
  scope: ListScope,
  messageIds: readonly string[]
): void {
  const key = listSelectionKey(scope);
  const current = memory.get(key);
  if (current && messageIds.includes(current)) memory.delete(key);
}

export function forgetMessageEverywhere(
  memory: Map<string, string>,
  messageIds: readonly string[]
): void {
  if (messageIds.length === 0) return;
  const drop = new Set(messageIds);
  for (const [key, id] of [...memory]) {
    if (drop.has(id)) memory.delete(key);
  }
}

export function forgetAccountSelections(memory: Map<string, string>, accountId: string): void {
  const prefix = `${accountId}${SEP}`;
  for (const key of [...memory.keys()]) {
    if (key.startsWith(prefix)) memory.delete(key);
  }
}

export interface SelectionDecisionInput {
  /** 当前列表已经成功加载。失败或尚未返回时必须为 false，这样不会把记忆当成「邮件已不在列表里」删掉。 */
  ready: boolean;
  searchActive: boolean;
  /** 当前列表身份（含搜索）与上次已经对齐过的身份不同。 */
  scopeChanged: boolean;
  selectedId: string | null;
  rememberedId: string | null;
  visibleIds: ReadonlySet<string>;
  searchPinnedId: string | null;
  /**
   * 同一列表刷新前的屏幕行序。当前打开的邮件从这份列表消失时，用它选下一封。
   * 切到另一份列表时不使用这份顺序。
   */
  previousOrderedIds?: readonly string[];
}

export interface SelectionDecision {
  action: 'keep' | 'clear' | 'load';
  loadId: string | null;
  /** 记住的邮件已不在当前列表中。 */
  dropRemembered: boolean;
  /** 仅在需要改写搜索钉选时出现；null 表示清除。 */
  nextSearchPin?: string | null;
  /** 列表数据已经就绪并完成本次对齐。 */
  markApplied: boolean;
  /**
   * 同一列表里改选下一封。调用方按手动打开处理（写入当前列表或搜索钉选，并沿用已读规则）。
   * 恢复另一份列表的记忆时为 false。
   */
  advance: boolean;
}

function decision(
  action: SelectionDecision['action'],
  extra: Partial<SelectionDecision> = {}
): SelectionDecision {
  return {
    action,
    loadId: null,
    dropRemembered: false,
    markApplied: false,
    advance: false,
    ...extra,
  };
}

/** 同一列表里，当前打开的那封已经不在可见行中时，改选下一封。换列表不走这里。 */
function advanceWithinSameList(
  orderedIds: readonly string[] | undefined,
  anchorId: string,
  visibleIds: ReadonlySet<string>,
  kind: 'list' | 'search'
): SelectionDecision {
  const nextId = nextRemainingId(orderedIds ?? [], anchorId, visibleIds);
  if (!nextId) {
    return decision('clear', {
      dropRemembered: kind === 'list',
      nextSearchPin: kind === 'search' ? null : undefined,
      markApplied: true,
    });
  }
  if (kind === 'search') {
    return decision('load', {
      loadId: nextId,
      nextSearchPin: nextId,
      markApplied: true,
      advance: true,
    });
  }
  return decision('load', { loadId: nextId, markApplied: true, advance: true });
}

/**
 * 决定切换列表或列表刷新后，右侧详情应保持、清空，还是加载某一封。
 * 同一份列表里当前打开的邮件消失时，按刷新前的行序改选下一封。
 * 切到另一份列表时，记忆已经不在就清空，不就近另选。
 * 同一份列表里用户另开了不在列表中的会话邮件时，不抢回列表记忆。
 */
export function decideSelection(input: SelectionDecisionInput): SelectionDecision {
  if (!input.ready) {
    const keepId = input.searchActive ? input.searchPinnedId : input.rememberedId;
    if (input.selectedId && input.selectedId !== keepId) return decision('clear');
    return decision('keep');
  }

  if (input.searchActive) {
    const pin = input.searchPinnedId;
    if (pin && !input.visibleIds.has(pin)) {
      // 换了关键词是另一份临时列表，记忆不在就留白。同一次结果里钉选消失才改选下一封。
      if (!input.scopeChanged && input.selectedId === pin) {
        return advanceWithinSameList(input.previousOrderedIds, pin, input.visibleIds, 'search');
      }
      const clear = input.scopeChanged || input.selectedId === pin;
      return decision(clear && input.selectedId ? 'clear' : 'keep', {
        nextSearchPin: null,
        markApplied: true,
      });
    }
    if (pin && input.visibleIds.has(pin)) {
      // 选中被清空（例如搜索结果迟到）时也要把钉选加载回来；已打开其他邮件时不抢回。
      const shouldLoad =
        input.selectedId !== pin && (input.scopeChanged || input.selectedId === null);
      if (shouldLoad) return decision('load', { loadId: pin, markApplied: true });
      return decision('keep', { markApplied: true });
    }
    if (input.scopeChanged && input.selectedId) return decision('clear', { markApplied: true });
    return decision('keep', { markApplied: true });
  }

  const remembered = input.rememberedId;
  if (remembered && !input.visibleIds.has(remembered)) {
    // 切列表：那份记忆已经不在，留白。同一列表且当前正打开这封：改选下一封。
    if (!input.scopeChanged && input.selectedId === remembered) {
      return advanceWithinSameList(input.previousOrderedIds, remembered, input.visibleIds, 'list');
    }
    const clear = input.scopeChanged ? Boolean(input.selectedId) : input.selectedId === remembered;
    return decision(clear ? 'clear' : 'keep', { dropRemembered: true, markApplied: true });
  }

  if (remembered && input.visibleIds.has(remembered)) {
    // scopeChanged 覆盖切列表；selectedId 为空覆盖「结果还没对齐就离开搜索 / 快速切回」。
    // 同一列表里正在看一封不在列表中的会话邮件时 selectedId 非空，不能抢回。
    const shouldLoad =
      input.selectedId !== remembered && (input.scopeChanged || input.selectedId === null);
    if (shouldLoad) return decision('load', { loadId: remembered, markApplied: true });
    return decision('keep', { markApplied: true });
  }

  if (input.scopeChanged && input.selectedId) return decision('clear', { markApplied: true });
  return decision('keep', { markApplied: true });
}
