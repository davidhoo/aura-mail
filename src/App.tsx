import React, { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { Folder as FolderIcon, FolderInput, FolderPlus, Loader2, Pencil, RotateCcw, Search, Trash2, X } from 'lucide-react';
import { ComposeContext, ComposeDraftModal } from './components/ComposeDraftModal';
import { MailDetailPane } from './components/MailDetailPane';
import { MailListPane } from './components/MailListPane';
import { MailSidebar, SettingsSection, SidebarView } from './components/MailSidebar';
import { SettingsModal } from './components/SettingsModal';
import { TodayBriefingPane } from './components/TodayBriefingPane';
import { FLOATING_HOST_ID, Portal, Z_LAYER } from './components/FloatingLayer';
import { useCommandHints } from './hooks/useCommandHints';
import { isRemoteImagesAllowedForMessage, loadRemoteImageSettings } from './services/remoteImages';
import { loadTypographySettings } from './services/typography';
import { buildPrintableMailHtml, printMailDetail } from './utils/mailReaderTools';
import { useListPaneWidth } from './hooks/useListPaneWidth';
import { useUpdater } from './hooks/useUpdater';
import {
  applyPendingRecipientPatches,
  patchSummaryRecipients,
  pruneObsoleteRecipientPatches,
  recipientAddress,
  toMinimalRecipientPatch,
  VersionedRecipientPatch,
} from './services/recipientAddress';
import {
  Account,
  AttachmentMeta,
  CacheStats,
  CategoryPreset,
  Folder,
  formatRecipientEntry,
  ForwardMailInput,
  LocalDraft,
  isDesktopRuntime,
  mailClient,
  MailDragPayload,
  MailTranslation,
  MenuBarActionItem,
  MenuBarSnapshot,
  MessageDetail,
  MessageSummary,
  ReplyMailInput,
  SearchResult,
  SendMailInput,
  TodayBriefingData,
  AIUnavailableState,
  WaitingFollowUpItem,
} from './services/mailClient';
import {
  decideSelection,
  draftsForAccount,
  forgetAccountSelections,
  forgetMessageEverywhere,
  forgetSelectionIfMatch,
  listSelectionKey,
  localDraftIdFromSelection,
  localDraftSelectionId,
  moveRemovesFromView,
  nextRowAfterDeparture,
  notificationMessageScope,
  openedMessageMemoryTarget,
  rememberedDraftAfterLocalCopy,
  sameAccountScope,
  screenRowIds,
  serverDraftOpenStillCurrent,
  searchOwnsNavigation,
  searchResultsReady,
  selectionModeKey,
  draftScrollIdentity,
} from './services/listSelection';
import { contactSearchRequest } from './services/contactSearch';
import {
  canUseGlobalOverviewInToday,
  resolveTodayNextActionKind,
  shouldExitTodayReadingOnEscape,
  shouldUseWideTodayWorkbench,
} from './services/todayWorkbench';
import {
  createReadCommitTracker,
  shouldMarkReadOnOpen,
} from './services/progressiveDisclosure';

/** 当前屏幕上的行序。列表还没加载好时返回空，避免拿上一份列表的行当邻居。 */
function orderedRowIds(input: {
  searchActive: boolean;
  query: string;
  view: string;
  accountId: string;
  searchResult: SearchResult | null;
  messages: readonly MessageSummary[];
  today: TodayBriefingData | null;
  listReady: boolean;
  metadataReady: boolean;
  localDrafts: readonly LocalDraft[];
  serverDrafts: readonly MessageSummary[];
}): string[] {
  if (input.searchActive) {
    const result = input.searchResult;
    const ready = Boolean(result && result.query.trim() === input.query.trim());
    const searchIds =
      ready && result
        ? [...result.localMatches, ...result.remoteMatches].map((message) => message.id)
        : [];
    return screenRowIds({ searchActive: true, view: input.view, searchIds });
  }
  if (input.view === 'drafts') {
    if (!input.metadataReady) return [];
    const rows = draftsForAccount(input.accountId, input.localDrafts, input.serverDrafts);
    return screenRowIds({
      searchActive: false,
      view: 'drafts',
      draftIds: [
        ...rows.local.map((draft) => localDraftSelectionId(draft.id)),
        ...rows.server.map((message) => message.id),
      ],
    });
  }
  if (!input.listReady || (input.view === 'today' && !input.today)) return [];
  if (input.view === 'today' && input.today) {
    return screenRowIds({
      searchActive: false,
      view: 'today',
      todayActionIds: input.today.actionMessages.map((message) => message.id),
      todayWaitingIds: input.today.waitingItems.map((item) => item.message.id),
      todayNoiseMessageIds: input.today.noiseGroups.map((group) =>
        group.messages.map((message) => message.id)
      ),
    });
  }
  return screenRowIds({
    searchActive: false,
    view: input.view,
    messageIds: input.messages.map((message) => message.id),
  });
}

const INITIAL_STATS: CacheStats = {
  accountCount: 0,
  folderCount: 0,
  metadataCount: 0,
  bodyCachedCount: 0,
  bodyCacheBytes: 0,
  attachmentCachedCount: 0,
  attachmentCacheBytes: 0,
  defaultSyncWindowDays: 30,
  defaultMaxBodyCacheMB: 200,
};

export function App() {
  const [accounts, setAccounts] = useState<Account[]>([]);
  const [folders, setFolders] = useState<Folder[]>([]);
  const [messages, setMessages] = useState<MessageSummary[]>([]);
  const [todayBriefing, setTodayBriefing] = useState<TodayBriefingData | null>(null);
  const [briefingLoading, setBriefingLoading] = useState(false);
  const [todayGlobalSnapshot, setTodayGlobalSnapshot] = useState<MenuBarSnapshot | null>(null);
  const [refreshingTodayOverview, setRefreshingTodayOverview] = useState(false);
  const [drafts, setDrafts] = useState<LocalDraft[]>([]);
  const [serverDrafts, setServerDrafts] = useState<MessageSummary[]>([]);
  const [categoryPresets, setCategoryPresets] = useState<CategoryPreset[]>([]);
  const [cacheStats, setCacheStats] = useState<CacheStats>(INITIAL_STATS);

  const [activeView, setActiveView] = useState<SidebarView>('inbox');
  const [activeAccountId, setActiveAccountId] = useState<string>('all');
  const [activeFolderId, setActiveFolderId] = useState<string | null>(null);

  // 始终记录当前最新视图参数与请求序号，防止异步同步回调因过期闭包或乱序返回覆盖列表与正文
  const activeQueryRef = useRef<{
    accountId: string;
    folderId: string | null;
    view: SidebarView;
  }>({
    accountId: 'all',
    folderId: null,
    view: 'inbox',
  });
  activeQueryRef.current = {
    accountId: activeAccountId,
    folderId: activeFolderId,
    view: activeView,
  };
  const listReqIdRef = useRef(0);
  const detailReqIdRef = useRef(0);
  const todayReqIdRef = useRef(0);
  const detailPatchVersionRef = useRef(0);
  const detailPatchHistoryRef = useRef<VersionedRecipientPatch[]>([]);
  const snapshotTokenSeqRef = useRef(0);
  const activeSnapshotVersionsRef = useRef<Map<number, number>>(new Map());
  const openServerDraftSeqRef = useRef(0);
  const pendingServerDraftRef = useRef<{ messageId: string } | null>(null);

  const [selectedMessageId, setSelectedMessageId] = useState<string | null>(null);
  const [selectedSummary, setSelectedSummary] = useState<MessageSummary | null>(null);
  // 当前 messages / todayBriefing 对应的列表身份；null 表示这份列表还没加载完
  const [listLoadedKey, setListLoadedKey] = useState<string | null>(null);
  const [listLoadError, setListLoadError] = useState<string | null>(null);
  const [metadataReady, setMetadataReady] = useState(false);
  const [checkedMessageIds, setCheckedMessageIds] = useState<string[]>([]);
  const [messageDetail, setMessageDetail] = useState<MessageDetail | null>(null);
  const [detailLoading, setDetailLoading] = useState(false);
  const [detailError, setDetailError] = useState<string | null>(null);
  const [downloadingAttachmentId, setDownloadingAttachmentId] = useState<string | null>(null);

  // 同步与搜索状态
  const [syncing, setSyncing] = useState(false);
  const [aiTriaging, setAiTriaging] = useState(false);
  // AI 服务（邮件智能分类 / 阅读与写信助手）熔断中的中性状态；恢复为 null
  const [aiUnavailable, setAiUnavailable] = useState<AIUnavailableState | null>(null);
  const [aiRetrying, setAiRetrying] = useState(false);
  const [aiSummarizing, setAiSummarizing] = useState(false);
  const [mailTranslation, setMailTranslation] = useState<MailTranslation | null>(null);
  const [translationView, setTranslationView] = useState<'original' | 'translated'>('original');
  const [translatingIds, setTranslatingIds] = useState<string[]>([]);
  const [syncHint, setSyncHint] = useState<string | null>(null);
  const [loadingOlder, setLoadingOlder] = useState(false);

  const searchInputRef = useRef<HTMLInputElement | null>(null);
  const [searchQuery, setSearchQuery] = useState('');
  const [committedSearchQuery, setCommittedSearchQuery] = useState('');
  const [searchResult, setSearchResult] = useState<SearchResult | null>(null);
  const [searchError, setSearchError] = useState<string | null>(null);
  const [searching, setSearching] = useState(false);
  const searchSeqRef = useRef(0);

  // 仅本次运行有效：每份列表（账号 + 视图 + 文件夹）记住上次打开的邮件。退出即丢。
  const listMemoryRef = useRef(new Map<string, string>());
  const searchPinnedRef = useRef<string | null>(null);
  // 点击新邮件通知后待定位的目标邮件；列表刷新完成后由选中对齐逻辑打开并标为已读
  const pendingNotificationTargetRef = useRef<{ id: string; scopeKey: string } | null>(null);
  const notificationOpenSeqRef = useRef(0);
  const appliedScopeRef = useRef('');
  // 当前这份列表上一次已经对齐过的屏幕行序，供刷新后选下一封。
  const screenOrderRef = useRef<{ key: string; ids: string[] } | null>(null);
  const openRowLikeClickRef = useRef<(id: string, opts?: { markRead?: boolean }) => void>(() => {});
  const selectedIdRef = useRef<string | null>(null);
  const selectedSummaryRef = useRef<MessageSummary | null>(null);
  const translationCacheRef = useRef(new Map<string, MailTranslation>());
  const translatingIdsRef = useRef(new Set<string>());
  const messageDetailRef = useRef<MessageDetail | null>(null);
  const messagesRef = useRef(messages);
  const todayBriefingRef = useRef(todayBriefing);
  const listLoadedKeyRef = useRef(listLoadedKey);
  const searchResultRef = useRef(searchResult);
  const searchActiveRef = useRef(false);
  const committedSearchQueryRef = useRef('');
  const draftsRef = useRef(drafts);
  const serverDraftsRef = useRef(serverDrafts);
  const metadataReadyRef = useRef(metadataReady);
  const metadataReqIdRef = useRef(0);
  const foldersReqIdRef = useRef(0);
  const manualReadVersionByIdRef = useRef(new Map<string, number>());
  const metadataRefreshTimerRef = useRef<number | null>(null);
  selectedIdRef.current = selectedMessageId;
  selectedSummaryRef.current = selectedSummary;
  messageDetailRef.current = messageDetail;
  messagesRef.current = messages;
  todayBriefingRef.current = todayBriefing;
  listLoadedKeyRef.current = listLoadedKey;
  searchResultRef.current = searchResult;
  searchActiveRef.current = committedSearchQuery.trim().length > 0;
  committedSearchQueryRef.current = committedSearchQuery;
  draftsRef.current = drafts;
  serverDraftsRef.current = serverDrafts;
  metadataReadyRef.current = metadataReady;

  // 再次打开同一封邮件时直接显示这次运行里的译文，不自动发起新的翻译。
  useEffect(() => {
    const id = selectedSummary?.id;
    if (!id) {
      setMailTranslation(null);
      setTranslationView('original');
      return;
    }
    const local = translationCacheRef.current.get(id);
    if (local?.translatedAt) {
      setMailTranslation(local);
      setTranslationView(local.alreadySimplified ? 'original' : 'translated');
    } else {
      setMailTranslation(null);
      setTranslationView('original');
    }
    if (!isDesktopRuntime()) return;
    let cancelled = false;
    void mailClient.getCachedMailTranslation(id).then((cached) => {
      if (cancelled) return;
      if (cached?.translatedAt && cached.messageId === id) {
        translationCacheRef.current.set(id, cached);
        setMailTranslation(cached);
        setTranslationView(cached.alreadySimplified ? 'original' : 'translated');
        return;
      }
      if (translationCacheRef.current.get(id)?.translatedAt) return;
      setMailTranslation(null);
      setTranslationView('original');
    }).catch(() => {});
    return () => {
      cancelled = true;
    };
  }, [selectedSummary?.id]);

  const scopeKey = listSelectionKey({
    accountId: activeAccountId,
    view: activeView,
    folderId: activeFolderId,
  });
  const [prevScopeKey, setPrevScopeKey] = useState(scopeKey);
  const searchOn = committedSearchQuery.trim().length > 0;
  const [prevSearchOn, setPrevSearchOn] = useState(searchOn);
  const [prevCommittedQuery, setPrevCommittedQuery] = useState(committedSearchQuery);

  const blankOpenMessage = () => {
    detailReqIdRef.current += 1;
    setSelectedMessageId(null);
    setSelectedSummary(null);
    setMessageDetail(null);
    setDetailError(null);
    setDetailLoading(false);
  };

  // 切换列表时先于绘制对齐选中态，避免右侧仍停留在上一份列表的邮件
  if (scopeKey !== prevScopeKey) {
    setPrevScopeKey(scopeKey);
    // 离开这次点击所在的列表后，旧的打开请求不能再弹出撰写窗口。
    if (pendingServerDraftRef.current) {
      openServerDraftSeqRef.current += 1;
      pendingServerDraftRef.current = null;
    }
    setListLoadedKey(null);
    setListLoadError(null);
    setCheckedMessageIds([]);
    if (activeView === 'today') {
      setTodayBriefing(null);
      setBriefingLoading(true);
    }
    if (activeView !== 'drafts') setMessages([]);
    if (searchOn) {
      // 同一账号下搜索不区分文件夹。清掉结果却不重新检索时，界面会一直停在「正在检索」。
      if (!sameAccountScope(prevScopeKey, scopeKey)) {
        searchPinnedRef.current = null;
        setSearchResult(null);
        setSearchError(null);
        if (selectedMessageId) blankOpenMessage();
      }
    } else {
      const remembered = listMemoryRef.current.get(scopeKey) ?? null;
      if (selectedMessageId !== remembered) blankOpenMessage();
    }
  }
  if (searchOn !== prevSearchOn) {
    setPrevSearchOn(searchOn);
    if (searchOn && pendingServerDraftRef.current) {
      openServerDraftSeqRef.current += 1;
      pendingServerDraftRef.current = null;
    }
    setCheckedMessageIds([]);
    if (searchOn) {
      searchPinnedRef.current = null;
      if (selectedMessageId) blankOpenMessage();
    } else if (scopeKey === prevScopeKey) {
      const remembered = listMemoryRef.current.get(scopeKey) ?? null;
      if (selectedMessageId !== remembered) blankOpenMessage();
    }
  }
  // 关键词一变就是一份新的临时列表：清掉上一词的勾选和钉选，并作废还在飞的请求
  if (committedSearchQuery !== prevCommittedQuery) {
    setPrevCommittedQuery(committedSearchQuery);
    setCheckedMessageIds([]);
    searchPinnedRef.current = null;
    searchSeqRef.current += 1;
    setSearchResult(null);
    setSearchError(null);
    setSearching(committedSearchQuery.trim().length > 0);
  }

  // 长按 Command 键柔和浮现全局快捷键提示
  const rawCommandHints = useCommandHints(320);

  // 列表与详情可拖拽分栏宽度（保持原尺寸为最小值，持久化偏好）
  const {
    mainRef,
    listPaneRef,
    listWidth,
    minWidth: listMinWidth,
    maxWidth: listMaxWidth,
    isResizing: isResizingListPane,
    handleResizeStart: handleListPaneResizeStart,
    resetListWidth: resetListPaneWidth,
    handleSeparatorKeyDown: handleListPaneSeparatorKeyDown,
  } = useListPaneWidth();

  // 弹窗状态
  const [settingsOpen, setSettingsOpen] = useState(false);
  const [settingsSection, setSettingsSection] = useState<SettingsSection>('accounts');
  const [composeOpen, setComposeOpen] = useState(false);
  const [composeCtx, setComposeCtx] = useState<ComposeContext | null>(null);
  const [pendingDeleteMsgs, setPendingDeleteMsgs] = useState<MessageSummary[]>([]);
  const [deleting, setDeleting] = useState(false);

  // 文件夹管理与移动邮件弹窗状态
  const [folderDialog, setFolderDialog] = useState<
    | { mode: 'create'; accountId: string; parentFolder?: Folder }
    | { mode: 'rename'; folder: Folder }
    | null
  >(null);
  const [folderNameInput, setFolderNameInput] = useState('');
  const [folderSubmitting, setFolderSubmitting] = useState(false);
  const [pendingDeleteFolder, setPendingDeleteFolder] = useState<Folder | null>(null);
  const [movingMsgs, setMovingMsgs] = useState<MessageSummary[]>([]);
  const [moveFilter, setMoveFilter] = useState('');
  const [movingBusy, setMovingBusy] = useState(false);

  // Toast 轻提示
  const [toast, setToast] = useState<string | null>(null);
  const showToast = useCallback((text: string) => {
    setToast(text);
  }, []);

  useEffect(() => {
    if (!toast) return;
    const timer = window.setTimeout(() => setToast(null), 3600);
    return () => window.clearTimeout(timer);
  }, [toast]);

  // 应用内自动更新：启动后静默检查（可关闭），设置页与原生菜单共用同一状态
  const updater = useUpdater({
    onUpdateFound: (next) => {
      if (next.update) {
        showToast(
          `发现新版本 v${next.update.version}，可在「设置 → 软件更新」中查看更新日志并安装`
        );
      }
    },
    onRolledBack: (version) => {
      showToast(`上次更新到 v${version} 未能正常启动，已自动回滚，当前版本可正常使用`);
    },
  });

  const refreshFoldersOnly = useCallback(async () => {
    const reqId = ++foldersReqIdRef.current;
    try {
      const allFolders = await mailClient.listFolders('all');
      if (reqId === foldersReqIdRef.current) setFolders(allFolders);
    } catch {
      // 保留最后一份已提交的计数，下一次更新事件会重新拉取。
    }
  }, []);

  const refreshMetadata = useCallback(async () => {
    const reqId = ++metadataReqIdRef.current;
    const foldersReqId = ++foldersReqIdRef.current;
    const results = await Promise.allSettled([
      mailClient.listAccounts(),
      mailClient.listFolders('all'),
      mailClient.listDrafts(),
      mailClient.listServerDrafts('all'),
      mailClient.getCacheStats(),
      mailClient.listCategoryPresets('all'),
    ]);
    const [accsRes, foldersRes, draftsRes, srvDraftsRes, statsRes, presetsRes] = results;
    // 文件夹快照使用独立序号守卫，避免局部 refreshFoldersOnly 吞掉全量账号/草稿更新
    if (foldersReqId === foldersReqIdRef.current && foldersRes.status === 'fulfilled') {
      setFolders(foldersRes.value);
    }
    if (reqId !== metadataReqIdRef.current) return;
    if (accsRes.status === 'fulfilled') setAccounts(accsRes.value);
    if (draftsRes.status === 'fulfilled') setDrafts(draftsRes.value);
    if (srvDraftsRes.status === 'fulfilled') setServerDrafts(srvDraftsRes.value);
    if (statsRes.status === 'fulfilled') setCacheStats(statsRes.value);
    if (presetsRes.status === 'fulfilled') setCategoryPresets(presetsRes.value);
    if (
      accsRes.status === 'fulfilled' &&
      draftsRes.status === 'fulfilled' &&
      srvDraftsRes.status === 'fulfilled'
    ) {
      setMetadataReady(true);
    }
  }, []);

  // 合并短时间内连续到达的元数据刷新请求（如同步完成后的事件与调用方刷新），避免重复打 6 个 IPC
  const scheduleMetadataRefresh = useCallback(() => {
    if (metadataRefreshTimerRef.current !== null) return;
    metadataRefreshTimerRef.current = window.setTimeout(() => {
      metadataRefreshTimerRef.current = null;
      void refreshMetadata();
    }, 60);
  }, [refreshMetadata]);

  useEffect(() => {
    return () => {
      if (metadataRefreshTimerRef.current !== null) {
        window.clearTimeout(metadataRefreshTimerRef.current);
        metadataRefreshTimerRef.current = null;
      }
    };
  }, []);

  const [readCommits] = useState(createReadCommitTracker);
  const mergeReadCommit = readCommits.merge;

  const applyReadStateLocally = useCallback(
    (messageId: string, isRead: boolean, version: number) => {
      const patch = <T extends MessageSummary>(m: T): T =>
        m.id === messageId && m.readStateRevision < version
          ? { ...m, isRead, readStateRevision: version }
          : m;
      // 全部使用函数式 updater，避免覆盖并发到达的新列表/详情
      setMessages((prev) => prev.map(patch));
      setSelectedSummary((prev) => {
        if (!prev || prev.id !== messageId) return prev;
        const next = patch(prev);
        selectedSummaryRef.current = next;
        return next;
      });
      setMessageDetail((prev) => {
        if (!prev || prev.id !== messageId) return prev;
        const next = patch(prev);
        messageDetailRef.current = next;
        return next;
      });
      setSearchResult((prev) =>
        prev
          ? {
              ...prev,
              localMatches: prev.localMatches.map(patch),
              remoteMatches: prev.remoteMatches.map(patch),
            }
          : prev
      );
      setTodayBriefing((prev) =>
        prev
          ? {
              ...prev,
              actionMessages: prev.actionMessages.map(patch),
              waitingItems: prev.waitingItems.map((item) => ({
                ...item,
                message: patch(item.message),
              })),
              noiseGroups: prev.noiseGroups.map((group) => ({
                ...group,
                messages: group.messages.map(patch),
              })),
            }
          : prev
      );
    },
    []
  );

  const refreshTodayGlobalSnapshot = useCallback(async () => {
    if (!canUseGlobalOverviewInToday(activeQueryRef.current.accountId)) {
      return;
    }
    try {
      const snap = await mailClient.getMenuBarSnapshot();
      if (
        activeQueryRef.current.view === 'today' &&
        canUseGlobalOverviewInToday(activeQueryRef.current.accountId)
      ) {
        setTodayGlobalSnapshot(snap);
      }
    } catch {
      // 忽略瞬时快照拉取失败，保留已有展示
    }
  }, []);

  const refreshTodayBriefing = useCallback(async (accId?: string): Promise<boolean> => {
    const targetAcc = accId ?? activeQueryRef.current.accountId;
    const stillThisBriefing = () =>
      activeQueryRef.current.view === 'today' && activeQueryRef.current.accountId === targetAcc;
    const key = listSelectionKey({ accountId: targetAcc, view: 'today', folderId: null });
    const reqId = ++todayReqIdRef.current;
    const patchVersionAtStart = detailPatchVersionRef.current;
    const readSeqAtStart = readCommits.snapshot();
    const snapshotToken = ++snapshotTokenSeqRef.current;
    activeSnapshotVersionsRef.current.set(snapshotToken, patchVersionAtStart);
    if (stillThisBriefing()) setBriefingLoading(true);
    try {
      const data = await mailClient.getTodayBriefing(targetAcc);
      if (reqId === todayReqIdRef.current && stillThisBriefing()) {
        const patches = detailPatchHistoryRef.current;
        const mergePatch = (m: MessageSummary) =>
          mergeReadCommit(
            applyPendingRecipientPatches(m, patches, patchVersionAtStart),
            readSeqAtStart
          );
        setTodayBriefing({
          ...data,
          actionMessages: data.actionMessages.map(mergePatch),
          waitingItems: data.waitingItems.map((item) => ({
            ...item,
            message: mergePatch(item.message),
          })),
          noiseGroups: data.noiseGroups.map((group) => ({
            ...group,
            messages: group.messages.map(mergePatch),
          })),
        });
        setListLoadError(null);
        setListLoadedKey(key);
        if (canUseGlobalOverviewInToday(targetAcc)) {
          void refreshTodayGlobalSnapshot();
        }
      }
      return true;
    } catch (err) {
      if (reqId === todayReqIdRef.current && stillThisBriefing()) {
        const text = err instanceof Error ? err.message : '今日聚焦加载失败';
        if (listLoadedKeyRef.current === key) showToast(text);
        else setListLoadError(text);
      }
      return false;
    } finally {
      activeSnapshotVersionsRef.current.delete(snapshotToken);
      detailPatchHistoryRef.current = pruneObsoleteRecipientPatches(
        detailPatchHistoryRef.current,
        activeSnapshotVersionsRef.current.values()
      );
      if (reqId === todayReqIdRef.current && stillThisBriefing()) setBriefingLoading(false);
    }
  }, [mergeReadCommit, showToast]);

  const refreshMessages = useCallback(
    async (override?: { accountId: string; folderId: string | null; view: SidebarView }) => {
      const target = override ?? activeQueryRef.current;
      const key = listSelectionKey(target);
      const stillThisList = () => listSelectionKey(activeQueryRef.current) === key;
      if (target.view === 'drafts') {
        if (stillThisList()) setListLoadedKey(key);
        return;
      }
      if (target.view === 'today') {
        await refreshTodayBriefing(target.accountId);
        return;
      }
      const reqId = ++listReqIdRef.current;
      const patchVersionAtStart = detailPatchVersionRef.current;
      const readSeqAtStart = readCommits.snapshot();
      const snapshotToken = ++snapshotTokenSeqRef.current;
      activeSnapshotVersionsRef.current.set(snapshotToken, patchVersionAtStart);
      try {
        const list = await mailClient.listMessages({
          accountId: target.accountId,
          folderId: target.view === 'folder' ? target.folderId ?? undefined : undefined,
          view: target.view,
          limit: 300,
        });
        if (reqId === listReqIdRef.current && stillThisList()) {
          const patches = detailPatchHistoryRef.current;
          setMessages(
            list.map((m) =>
              mergeReadCommit(
                applyPendingRecipientPatches(m, patches, patchVersionAtStart),
                readSeqAtStart
              )
            )
          );
          setListLoadError(null);
          setListLoadedKey(key);
        }
      } catch (err) {
        if (reqId === listReqIdRef.current && stillThisList()) {
          const text = err instanceof Error ? err.message : '邮件列表加载失败';
          // 已经展示过的列表保持原样；首次失败不能记成空列表，否则会丢掉选中记忆
          if (listLoadedKeyRef.current === key) showToast(text);
          else setListLoadError(text);
        }
      } finally {
        activeSnapshotVersionsRef.current.delete(snapshotToken);
        detailPatchHistoryRef.current = pruneObsoleteRecipientPatches(
          detailPatchHistoryRef.current,
          activeSnapshotVersionsRef.current.values()
        );
      }
    },
    [mergeReadCommit, refreshTodayBriefing, showToast]
  );

  useEffect(() => {
    void refreshMetadata();
  }, [refreshMetadata]);

  useEffect(() => {
    void refreshMessages({
      accountId: activeAccountId,
      folderId: activeFolderId,
      view: activeView,
    });
  }, [activeAccountId, activeFolderId, activeView, refreshMessages]);

  // 监听 Go 后端推送的同步进度与后台新邮件通知
  useEffect(() => {
    const offProgress = mailClient.onSyncProgress((ev) => {
      if (ev.stage === 'done' || ev.stage === 'error') {
        setSyncHint(null);
      } else {
        setSyncHint(ev.message);
      }
    });
    const offUpdated = mailClient.onMailUpdated((reason) => {
      if (reason === 'read-state') return;
      scheduleMetadataRefresh();
      void refreshMessages();
    });
    const offReadCommitted = mailClient.onReadStateCommitted((commits) => {
      for (const commit of commits) {
        if (!readCommits.accept(commit)) continue;
        applyReadStateLocally(commit.messageId, commit.isRead, commit.version);
      }
      void refreshFoldersOnly();
      if (activeQueryRef.current.view === 'unread') void refreshMessages();
    });
    const offAIUnavailable = mailClient.onAIUnavailable((st) => {
      setAiUnavailable(st?.unavailable ? st : null);
      if (st?.unavailable) {
        // 熔断开始后，今日聚焦里「还有 N 封待分类」的提示由中性状态提示取代
        setAiTriaging(false);
      }
    });
    return () => {
      offProgress();
      offUpdated();
      offReadCommitted();
      offAIUnavailable();
    };
  }, [applyReadStateLocally, readCommits, refreshFoldersOnly, refreshMessages, scheduleMetadataRefresh]);

  const messageInCurrentList = (messageId: string) => {
    const scope = activeQueryRef.current;
    if (listLoadedKeyRef.current !== listSelectionKey(scope)) return true;
    if (scope.view === 'drafts') {
      if (!metadataReadyRef.current) return true;
      const rows = draftsForAccount(scope.accountId, draftsRef.current, serverDraftsRef.current);
      return (
        rows.local.some((draft) => localDraftSelectionId(draft.id) === messageId) ||
        rows.server.some((message) => message.id === messageId)
      );
    }
    if (scope.view === 'today') {
      const data = todayBriefingRef.current;
      if (!data) return false;
      return (
        data.actionMessages.some((m) => m.id === messageId) ||
        data.waitingItems.some((item) => item.message.id === messageId) ||
        data.noiseGroups.some((group) => group.messages.some((m) => m.id === messageId))
      );
    }
    return messagesRef.current.some((m) => m.id === messageId);
  };

  const clearVisibleSelection = useCallback(() => {
    detailReqIdRef.current += 1;
    setSelectedMessageId(null);
    setSelectedSummary(null);
    setMessageDetail(null);
    setDetailError(null);
    setDetailLoading(false);
  }, []);

  // current：只忘掉当前列表的记录。everywhere：删除/移走后，任何列表都不要再恢复这封。
  // 当前打开的邮件离开屏幕上的行时，按操作前的顺序改选下一封，而不是直接清空。
  // 搜索只改搜索钉选，不覆盖进入搜索前那份列表记住的邮件。
  const dismissSelection = useCallback(
    (messageIds: string[], mode: 'current' | 'everywhere') => {
      if (messageIds.length === 0) return;
      const removed = new Set(messageIds);
      const searching = searchActiveRef.current;
      const scope = activeQueryRef.current;
      const anchorId = selectedIdRef.current;
      const orderedIds = orderedRowIds({
        searchActive: searching,
        query: committedSearchQueryRef.current,
        view: scope.view,
        accountId: scope.accountId,
        searchResult: searchResultRef.current,
        messages: messagesRef.current,
        today: todayBriefingRef.current,
        listReady: listLoadedKeyRef.current === listSelectionKey(scope),
        metadataReady: metadataReadyRef.current,
        localDrafts: draftsRef.current,
        serverDrafts: serverDraftsRef.current,
      });
      const anchorOnScreen = Boolean(anchorId && orderedIds.includes(anchorId));
      const anchorLeaves = Boolean(anchorId && removed.has(anchorId) && anchorOnScreen);

      if (mode === 'everywhere') forgetMessageEverywhere(listMemoryRef.current, messageIds);
      else if (!searching) forgetSelectionIfMatch(listMemoryRef.current, scope, messageIds);

      const hideRemovedSearchRows = () => {
        if (!searching) return;
        setSearchResult((prev) => {
          if (!prev) return prev;
          const localMatches = prev.localMatches.filter((message) => !removed.has(message.id));
          const remoteMatches = prev.remoteMatches.filter((message) => !removed.has(message.id));
          if (
            localMatches.length === prev.localMatches.length &&
            remoteMatches.length === prev.remoteMatches.length
          ) {
            return prev;
          }
          return { ...prev, localMatches, remoteMatches };
        });
      };

      if (!anchorLeaves) {
        if (searching && searchPinnedRef.current && removed.has(searchPinnedRef.current)) {
          searchPinnedRef.current = null;
        }
        if (anchorId && removed.has(anchorId)) clearVisibleSelection();
        hideRemovedSearchRows();
        return;
      }

      const nextId = nextRowAfterDeparture(orderedIds, anchorId!, removed);
      if (searching) {
        searchPinnedRef.current = nextId;
      } else if (nextId) {
        listMemoryRef.current.set(listSelectionKey(scope), nextId);
      }
      if (nextId) openRowLikeClickRef.current(nextId, { markRead: false });
      else clearVisibleSelection();
      hideRemovedSearchRows();
    },
    [clearVisibleSelection]
  );

  const loadMessageDetail = useCallback(
    async (msg: MessageSummary, opts?: { remember?: boolean; markRead?: boolean }) => {
      const remember = opts?.remember !== false;
      // 恢复上次选中时只打开详情。用户若已手动标为未读，不能再写回已读。
      const markRead = opts?.markRead !== false;
      // 用户主动打开其他邮件时，放弃尚未完成的通知定位请求
      pendingNotificationTargetRef.current = null;
      const searchingNow = searchActiveRef.current;
      const result = searchResultRef.current;
      const inCurrentResults = searchingNow
        ? [...(result?.localMatches ?? []), ...(result?.remoteMatches ?? [])].some((m) => m.id === msg.id)
        : messageInCurrentList(msg.id);
      const memoryTarget = openedMessageMemoryTarget({
        remember,
        searchActive: searchingNow,
        inCurrentResults,
      });
      if (memoryTarget === 'search') searchPinnedRef.current = msg.id;
      else if (memoryTarget === 'list') {
        listMemoryRef.current.set(listSelectionKey(activeQueryRef.current), msg.id);
      }
      const reqId = ++detailReqIdRef.current;
      const manualVerAtStart = manualReadVersionByIdRef.current.get(msg.id) ?? 0;
      const readSeqAtStart = readCommits.snapshot();
      setSelectedMessageId(msg.id);
      setSelectedSummary(msg);
      setDetailLoading(true);
      setDetailError(null);
      setMessageDetail(null);

      try {
        const detail = await mailClient.getMessageDetail(msg.id);
        if (reqId !== detailReqIdRef.current) return;
        const patchVersion = ++detailPatchVersionRef.current;
        if (activeSnapshotVersionsRef.current.size > 0) {
          const minimalDetail = toMinimalRecipientPatch(detail);
          detailPatchHistoryRef.current = pruneObsoleteRecipientPatches(
            [
              ...detailPatchHistoryRef.current.filter((entry) => entry.detail.id !== minimalDetail.id),
              { version: patchVersion, detail: minimalDetail },
            ],
            activeSnapshotVersionsRef.current.values()
          );
        } else if (detailPatchHistoryRef.current.length > 0) {
          detailPatchHistoryRef.current = [];
        }
        const manualChangedDuringFetch = (manualReadVersionByIdRef.current.get(detail.id) ?? 0) > manualVerAtStart;
        const mergedDetail = mergeReadCommit(detail, readSeqAtStart);
        setMessageDetail(mergedDetail);
        setSelectedSummary(mergedDetail);
        messageDetailRef.current = mergedDetail;
        selectedSummaryRef.current = mergedDetail;
        // 详情里的收件人/抄送可能刚从 GetItem 回填。仅写回当前邮件与后端确认的跨文件夹副本 ID。
        const patchRecipients = (m: MessageSummary): MessageSummary =>
          patchSummaryRecipients(m, mergedDetail);
        setMessages((prev) => prev.map(patchRecipients));
        setSearchResult((prev) =>
          prev
            ? {
                ...prev,
                localMatches: prev.localMatches.map(patchRecipients),
                remoteMatches: prev.remoteMatches.map(patchRecipients),
              }
            : prev
        );
        setTodayBriefing((prev) =>
          prev
            ? {
                ...prev,
                actionMessages: prev.actionMessages.map(patchRecipients),
                waitingItems: prev.waitingItems.map((item) => ({
                  ...item,
                  message: patchRecipients(item.message),
                })),
                noiseGroups: prev.noiseGroups.map((group) => ({
                  ...group,
                  messages: group.messages.map(patchRecipients),
                })),
              }
            : prev
        );
        // 显式打开未读邮件且拉取期间未被用户手动切读态时才标为已读（排除已归档与 remote-search 对未读数的扣减）
        if (markRead && !manualChangedDuringFetch && !mergedDetail.isRead) {
          void mailClient.setMessageRead(mergedDetail.id, true).catch((err) => {
            showToast(err instanceof Error ? `标记已读失败：${err.message}` : '标记已读失败');
          });
        } else if (mergedDetail.fetchedFromRemote) {
          setMessages((prev) =>
            prev.map((m) => (m.id === mergedDetail.id ? { ...m, bodyCached: true } : m))
          );
        }
        const stats = await mailClient.getCacheStats();
        setCacheStats(stats);
      } catch (err) {
        if (reqId !== detailReqIdRef.current) return;
        setDetailError(err instanceof Error ? err.message : '按需拉取正文失败');
      } finally {
        if (reqId === detailReqIdRef.current) {
          setDetailLoading(false);
        }
      }
    },
    [mergeReadCommit, showToast]
  );

  const loadDetailRef = useRef(loadMessageDetail);
  loadDetailRef.current = loadMessageDetail;

  const selectLocalDraft = useCallback((draft: LocalDraft, opts?: { remember?: boolean }) => {
    const remember = opts?.remember !== false;
    if (remember && !searchActiveRef.current) {
      listMemoryRef.current.set(
        listSelectionKey(activeQueryRef.current),
        localDraftSelectionId(draft.id)
      );
    }
    detailReqIdRef.current += 1;
    setSelectedMessageId(localDraftSelectionId(draft.id));
    setSelectedSummary(null);
    setMessageDetail(null);
    setDetailError(null);
    setDetailLoading(false);
  }, []);

  // 改选下一封默认不自动标已读（避免「未读邮件」列表刷新移除 A 后自动改选 B 触发 A→B→C 级联标读）。
  openRowLikeClickRef.current = (id: string, opts?: { markRead?: boolean }) => {
    const localId = localDraftIdFromSelection(id);
    if (localId) {
      const draft = draftsRef.current.find((item) => item.id === localId);
      if (!draft) {
        clearVisibleSelection();
        return;
      }
      selectLocalDraft(draft);
      return;
    }
    const searching = searchActiveRef.current;
    const result = searchResultRef.current;
    const briefing = todayBriefingRef.current;
    const message =
      (searching && result
        ? [...result.localMatches, ...result.remoteMatches].find((item) => item.id === id)
        : undefined) ??
      messagesRef.current.find((item) => item.id === id) ??
      (briefing
        ? [
            ...briefing.actionMessages,
            ...briefing.waitingItems.map((item) => item.message),
            ...briefing.noiseGroups.flatMap((group) => group.messages),
          ].find((item) => item.id === id)
        : undefined) ??
      serverDraftsRef.current.find((item) => item.id === id) ??
      null;
    if (!message) {
      clearVisibleSelection();
      return;
    }
    const shouldMark =
      opts?.markRead ??
      shouldMarkReadOnOpen('advance', activeQueryRef.current.view, searching);
    void loadMessageDetail(message, shouldMark ? undefined : { markRead: false });
  };

  // 列表数据到达后，按该列表自己的记忆恢复或清空右侧详情
  useEffect(() => {
    const scope = {
      accountId: activeAccountId,
      view: activeView,
      folderId: activeFolderId,
    };
    const query = committedSearchQuery.trim();
    const searchActive = query.length > 0;
    const modeKey = selectionModeKey(scope, query);
    const listKey = listSelectionKey(scope);
    let visibleMessages: MessageSummary[] | null = null;
    let visibleIds: Set<string> | null = null;
    let orderedIds: string[] = [];
    if (searchActive) {
      if (searchResult && searchResult.query.trim() === query) {
        visibleMessages = [...searchResult.localMatches, ...searchResult.remoteMatches];
        orderedIds = screenRowIds({
          searchActive: true,
          view: activeView,
          searchIds: visibleMessages.map((message) => message.id),
        });
        visibleIds = new Set(orderedIds);
      }
    } else if (activeView === 'drafts') {
      if (metadataReady && listLoadedKey === listKey) {
        const rows = draftsForAccount(activeAccountId, drafts, serverDrafts);
        visibleMessages = rows.server;
        orderedIds = screenRowIds({
          searchActive: false,
          view: 'drafts',
          draftIds: [
            ...rows.local.map((draft) => localDraftSelectionId(draft.id)),
            ...rows.server.map((message) => message.id),
          ],
        });
        visibleIds = new Set(orderedIds);
      }
    } else if (activeView === 'today') {
      if (listLoadedKey === listKey && todayBriefing) {
        orderedIds = screenRowIds({
          searchActive: false,
          view: 'today',
          todayActionIds: todayBriefing.actionMessages.map((message) => message.id),
          todayWaitingIds: todayBriefing.waitingItems.map((item) => item.message.id),
          todayNoiseMessageIds: todayBriefing.noiseGroups.map((group) =>
            group.messages.map((message) => message.id)
          ),
        });
        visibleMessages = [
          ...todayBriefing.actionMessages,
          ...todayBriefing.waitingItems.map((item) => item.message),
          ...todayBriefing.noiseGroups.flatMap((group) => group.messages),
        ];
        visibleIds = new Set(orderedIds);
      }
    } else if (listLoadedKey === listKey) {
      visibleMessages = messages;
      orderedIds = screenRowIds({
        searchActive: false,
        view: activeView,
        messageIds: messages.map((message) => message.id),
      });
      visibleIds = new Set(orderedIds);
    }

    const previousOrderedIds =
      screenOrderRef.current?.key === modeKey ? screenOrderRef.current.ids : [];
    if (visibleIds) screenOrderRef.current = { key: modeKey, ids: orderedIds };

    const pendingTarget = pendingNotificationTargetRef.current;
    if (pendingTarget) {
      if (pendingTarget.scopeKey !== listKey || searchActive) {
        pendingNotificationTargetRef.current = null;
      } else if (visibleIds) {
        pendingNotificationTargetRef.current = null;
        appliedScopeRef.current = modeKey;
        const targetMessage =
          visibleMessages?.find((message) => message.id === pendingTarget.id) ?? null;
        if (targetMessage) {
          listMemoryRef.current.set(listKey, targetMessage.id);
          // 通知点击等同用户主动打开邮件：加载正文详情并标为已读
          void loadDetailRef.current(targetMessage, { remember: true, markRead: true });
        } else {
          showToast('该邮件已不在当前列表中，可能已被删除或移动');
          if (selectedIdRef.current) clearVisibleSelection();
        }
        return;
      }
    }

    const storedId = searchActive ? null : (listMemoryRef.current.get(listKey) ?? null);
    let rememberedId = storedId;
    if (!searchActive && activeView === 'drafts' && visibleIds && storedId) {
      const resolved = rememberedDraftAfterLocalCopy(storedId, drafts, serverDrafts, visibleIds);
      if (resolved && resolved !== storedId) {
        listMemoryRef.current.set(listKey, resolved);
        rememberedId = resolved;
      }
    }
    const selectedId =
      rememberedId !== storedId && selectedIdRef.current === storedId
        ? null
        : selectedIdRef.current;
    const decision = decideSelection({
      ready: visibleIds !== null,
      searchActive,
      scopeChanged: appliedScopeRef.current !== modeKey,
      selectedId,
      rememberedId,
      visibleIds: visibleIds ?? new Set<string>(),
      searchPinnedId: searchPinnedRef.current,
      previousOrderedIds,
    });
    if (decision.dropRemembered) listMemoryRef.current.delete(listKey);
    if (decision.nextSearchPin !== undefined) searchPinnedRef.current = decision.nextSearchPin;
    if (decision.markApplied) appliedScopeRef.current = modeKey;
    if (decision.action === 'clear') {
      if (selectedIdRef.current) clearVisibleSelection();
    } else if (decision.action === 'load' && decision.loadId && decision.advance) {
      // 刷新/列表移除引起的自动改选绝不自动标读，防止未读邮件列表级联全部标读
      if (!searchActive) listMemoryRef.current.set(listKey, decision.loadId);
      openRowLikeClickRef.current(decision.loadId, { markRead: false });
    } else if (decision.action === 'load' && decision.loadId) {
      const localDraftId = localDraftIdFromSelection(decision.loadId);
      if (localDraftId) {
        const draft = drafts.find((item) => item.id === localDraftId) ?? null;
        if (draft) selectLocalDraft(draft, { remember: false });
        else if (selectedIdRef.current) clearVisibleSelection();
      } else {
        const msg = visibleMessages?.find((message) => message.id === decision.loadId) ?? null;
        // 恢复详情不标已读，避免覆盖用户刚刚手动标成的未读
        if (msg) void loadDetailRef.current(msg, { remember: false, markRead: false });
        else if (selectedIdRef.current) clearVisibleSelection();
      }
    }
  }, [
    activeAccountId,
    activeFolderId,
    activeView,
    clearVisibleSelection,
    committedSearchQuery,
    drafts,
    listLoadedKey,
    messages,
    metadataReady,
    searchResult,
    selectLocalDraft,
    serverDrafts,
    showToast,
    todayBriefing,
  ]);

  const handleSyncAllOrActive = useCallback(async () => {
    if (accounts.length === 0 || syncing) return;
    setSyncing(true);
    try {
      const targetIds =
        activeAccountId !== 'all'
          ? accounts
              .filter((a) => a.id === activeAccountId && !a.paused)
              .map((a) => a.id)
          : accounts.filter((a) => !a.paused).map((a) => a.id);

      if (targetIds.length === 0) {
        showToast('没有可同步的启用账号（已暂停账号不会参与同步）');
        return;
      }

      let totalSynced = 0;
      let lastMessage = '';
      for (const accId of targetIds) {
        if (activeView === 'folder' && activeFolderId) {
          const res = await mailClient.syncFolder(accId, activeFolderId);
          totalSynced += res.syncedCount;
          lastMessage = res.message;
        } else {
          const res = await mailClient.syncAccount(accId);
          totalSynced += res.syncedCount;
          lastMessage = res.message;
        }
      }
      scheduleMetadataRefresh();
      await refreshMessages();
      showToast(
        targetIds.length === 1 && lastMessage
          ? lastMessage
          : `同步完成：更新 ${totalSynced} 封近期邮件元数据`
      );
    } catch (err) {
      showToast(err instanceof Error ? err.message : '同步失败');
    } finally {
      setSyncing(false);
      setSyncHint(null);
    }
  }, [
    accounts,
    activeAccountId,
    activeFolderId,
    activeView,
    refreshMessages,
    scheduleMetadataRefresh,
    showToast,
    syncing,
  ]);

  const handleSyncSingleAccount = useCallback(
    async (accountId: string) => {
      setSyncing(true);
      try {
        const res = await mailClient.syncAccount(accountId);
        scheduleMetadataRefresh();
        await refreshMessages();
        showToast(res.message);
      } catch (err) {
        showToast(err instanceof Error ? err.message : '同步失败');
      } finally {
        setSyncing(false);
        setSyncHint(null);
      }
    },
    [refreshMessages, scheduleMetadataRefresh, showToast]
  );

  const handleSyncFolderFromSidebar = useCallback(
    async (accountId: string, folderId: string) => {
      try {
        const res = await mailClient.syncFolder(accountId, folderId);
        scheduleMetadataRefresh();
        await refreshMessages();
        showToast(res.message);
      } catch (err) {
        showToast(err instanceof Error ? err.message : '同步文件夹失败');
      }
    },
    [refreshMessages, scheduleMetadataRefresh, showToast]
  );

  const handleMarkFolderRead = useCallback(
    async (folder: Folder) => {
      try {
        const all: MessageSummary[] = [];
        const pageSize = 500;
        for (let offset = 0; offset < 5000; offset += pageSize) {
          const page = await mailClient.listMessages({
            accountId: folder.accountId,
            folderId: folder.id,
            view: 'folder',
            limit: pageSize,
            offset,
          });
          all.push(...page);
          if (page.length < pageSize) break;
        }
        const unreadIds = all.filter((m) => !m.isRead).map((m) => m.id);
        const truncated = all.length >= 5000;
        if (unreadIds.length === 0) {
          showToast(
            folder.unreadCount > 0 || truncated
              ? `「${folder.displayName}」在已检查的本地邮件中未发现未读；未扫描或未同步的邮件不在本次范围内`
              : `「${folder.displayName}」中没有未读邮件`
          );
          return;
        }
        for (const id of unreadIds) manualReadVersionByIdRef.current.set(id, (manualReadVersionByIdRef.current.get(id) ?? 0) + 1);
        await mailClient.batchSetRead({ messageIds: unreadIds, isRead: true, folderId: folder.id });
        await refreshMetadata();
        if (activeView === 'folder' && activeFolderId === folder.id) {
          await refreshMessages();
        }
        showToast(
          truncated
            ? `已处理「${folder.displayName}」前 5000 封本地邮件中的 ${unreadIds.length} 封未读（更早历史邮件未包含）`
            : `已将「${folder.displayName}」中 ${unreadIds.length} 封邮件标为已读`
        );
      } catch (err) {
        showToast(err instanceof Error ? err.message : '标为全部已读失败');
      }
    },
    [activeFolderId, activeView, refreshMessages, refreshMetadata, showToast]
  );

  const handleToggleAccountPaused = useCallback(
    async (acc: Account) => {
      try {
        const updated = await mailClient.setAccountPaused(acc.id, !acc.paused);
        setAccounts((prev) => prev.map((a) => (a.id === updated.id ? updated : a)));
        if (updated.paused && activeAccountId === updated.id) {
          activeQueryRef.current = { accountId: 'all', folderId: null, view: 'inbox' };
          setActiveAccountId('all');
          setActiveFolderId(null);
          setActiveView('inbox');
          void refreshMessages({ accountId: 'all', folderId: null, view: 'inbox' });
        } else {
          if (updated.paused && selectedSummary?.accountId === updated.id && selectedMessageId) {
            dismissSelection([selectedMessageId], 'current');
          }
          void refreshMessages();
        }
        void refreshMetadata();
        void mailClient.getCacheStats().then(setCacheStats);
        showToast(
          updated.paused
            ? `已暂停账号「${updated.label}」，不再自动同步`
            : `已恢复账号「${updated.label}」`
        );
      } catch (err) {
        showToast(err instanceof Error ? err.message : '更新账号暂停状态失败');
      }
    },
    [activeAccountId, dismissSelection, refreshMessages, refreshMetadata, selectedMessageId, selectedSummary?.accountId, showToast]
  );

  const activeFolder = useMemo(
    () => folders.find((f) => f.id === activeFolderId) ?? null,
    [folders, activeFolderId]
  );

  const handleLoadOlder = useCallback(async () => {
    const activeList = accounts.filter((a) => !a.paused);
    if (loadingOlder || activeList.length === 0) return;
    let targetAccountId =
      activeAccountId !== 'all' ? activeAccountId : activeList[0].id;
    let targetFolderId = activeView === 'folder' ? activeFolderId : null;
    if (!targetFolderId) {
      const inbox = folders.find(
        (f) => f.accountId === targetAccountId && f.folderType === 'inbox'
      );
      if (!inbox) {
        showToast('请先完成一次只读同步');
        return;
      }
      targetFolderId = inbox.id;
    }

    setLoadingOlder(true);
    try {
      const res = await mailClient.loadOlderMessages(targetAccountId, targetFolderId);
      await refreshMetadata();
      await refreshMessages();
      showToast(res.message);
    } catch (err) {
      showToast(err instanceof Error ? err.message : '加载更早邮件失败');
    } finally {
      setLoadingOlder(false);
    }
  }, [
    accounts,
    activeAccountId,
    activeFolderId,
    activeView,
    folders,
    loadingOlder,
    refreshMessages,
    refreshMetadata,
    showToast,
  ]);

  const clearSearch = useCallback(() => {
    searchSeqRef.current += 1;
    setSearchQuery('');
    setCommittedSearchQuery('');
    setSearchResult(null);
    setSearchError(null);
    setSearching(false);
  }, []);

  // 点击「新邮件」系统通知：定位目标邮件所在账号/文件夹，切到对应视图并打开详情
  const openMessageFromNotification = useCallback(
    async (messageId: string) => {
      const id = messageId.trim();
      if (!id) return;
      const seq = ++notificationOpenSeqRef.current;
      pendingNotificationTargetRef.current = null;
      try {
        const location = await mailClient.locateMessage(id);
        if (seq !== notificationOpenSeqRef.current) return;
        const summary = location.message;
        const target = notificationMessageScope({
          accountId: summary.accountId,
          folderId: summary.folderId,
          localArchived: summary.localArchived,
          localSnoozedUntil: summary.localSnoozedUntil,
          folderType: location.folder?.folderType,
        });
        const nextScope = {
          accountId: target.accountId,
          folderId: target.folderId,
          view: target.view as SidebarView,
        };
        const targetScopeKey = listSelectionKey(nextScope);
        const sameScope = listSelectionKey(activeQueryRef.current) === targetScopeKey;
        activeQueryRef.current = nextScope;
        searchActiveRef.current = false;
        searchPinnedRef.current = null;
        listMemoryRef.current.set(targetScopeKey, summary.id);
        pendingNotificationTargetRef.current = { id: summary.id, scopeKey: targetScopeKey };
        clearSearch();
        setCheckedMessageIds([]);
        if (sameScope) {
          // 当前列表范围相同（例如从搜索或旧列表点回同一视图）：主动刷新，确保目标邮件进入可见列表
          setListLoadedKey(null);
          void refreshMessages(nextScope);
        } else {
          setActiveAccountId(target.accountId);
          setActiveFolderId(target.folderId);
          setActiveView(target.view as SidebarView);
        }
      } catch (err) {
        if (seq !== notificationOpenSeqRef.current) return;
        pendingNotificationTargetRef.current = null;
        const detail = err instanceof Error ? err.message.trim() : '';
        showToast(
          detail
            ? `无法打开通知对应的邮件：${detail}`
            : '无法打开通知对应的邮件，可能已被删除或移动'
        );
      }
    },
    [clearSearch, refreshMessages, showToast]
  );

  // 订阅系统通知点击事件；前端挂载就绪后取出应用启动期间暂存的点击
  useEffect(() => {
    const off = mailClient.onNotificationClick((messageId) => {
      void openMessageFromNotification(messageId);
    });
    void mailClient
      .notificationClickReady()
      .then((pendingMessageId) => {
        if (pendingMessageId) void openMessageFromNotification(pendingMessageId);
      })
      .catch(() => {});
    return off;
  }, [openMessageFromNotification]);

  const handleSearchQueryChange = useCallback((q: string, isComposing: boolean) => {
    setSearchQuery(q);
    if (!q.trim()) {
      searchSeqRef.current += 1;
      setCommittedSearchQuery('');
      setSearchResult(null);
      setSearchError(null);
      setSearching(false);
      return;
    }
    if (!isComposing) {
      setCommittedSearchQuery(q);
    }
  }, []);

  const handleRunSearch = useCallback(
    async (includeRemote: boolean, overrideQuery?: string) => {
      const q = (overrideQuery ?? committedSearchQuery ?? searchQuery).trim();
      if (!q) {
        searchSeqRef.current += 1;
        setSearchResult(null);
        setSearchError(null);
        setSearching(false);
        return;
      }
      if (q !== committedSearchQuery.trim()) {
        setCommittedSearchQuery(q);
      }
      const seq = ++searchSeqRef.current;
      const patchVersionAtStart = detailPatchVersionRef.current;
      const readSeqAtStart = readCommits.snapshot();
      const snapshotToken = ++snapshotTokenSeqRef.current;
      activeSnapshotVersionsRef.current.set(snapshotToken, patchVersionAtStart);
      const accountId = activeAccountId;
      setSearching(true);
      setSearchError(null);
      try {
        const res = await mailClient.searchMessages({
          accountId,
          query: q,
          includeRemote,
          limit: 30,
        });
        if (seq !== searchSeqRef.current || activeQueryRef.current.accountId !== accountId) return;
        const patches = detailPatchHistoryRef.current;
        const mergePatch = (m: MessageSummary) =>
          mergeReadCommit(
            applyPendingRecipientPatches(m, patches, patchVersionAtStart),
            readSeqAtStart
          );
        setSearchResult({
          ...res,
          localMatches: res.localMatches.map(mergePatch),
          remoteMatches: res.remoteMatches.map(mergePatch),
        });
        setSearchError(null);
      } catch (err) {
        if (seq === searchSeqRef.current) {
          const text = err instanceof Error ? err.message : '搜索失败';
          // 同一关键词已经有结果时保留它们；只有根本没拿到结果才进入失败态，避免一直停在「正在检索」
          setSearchResult((prev) => (prev && prev.query.trim() === q ? prev : null));
          setSearchError(text);
          showToast(text);
        }
      } finally {
        activeSnapshotVersionsRef.current.delete(snapshotToken);
        detailPatchHistoryRef.current = pruneObsoleteRecipientPatches(
          detailPatchHistoryRef.current,
          activeSnapshotVersionsRef.current.values()
        );
        if (seq === searchSeqRef.current) setSearching(false);
      }
    },
    [activeAccountId, committedSearchQuery, mergeReadCommit, searchQuery, showToast]
  );

  // 仅在中文输入法确认上屏后防抖执行本地秒级检索，避免拼音中间态频繁闪切
  useEffect(() => {
    const q = committedSearchQuery.trim();
    if (!q) {
      setSearchResult(null);
      return;
    }
    const timer = window.setTimeout(() => {
      void handleRunSearch(false, q);
    }, 180);
    return () => window.clearTimeout(timer);
  }, [committedSearchQuery, handleRunSearch]);

  const handleSearchSender = useCallback((query: string) => {
    const request = contactSearchRequest(query, committedSearchQuery);
    if (!request) return;
    // 只把邮箱写入现有搜索框。不改当前视图和文件夹，退出搜索后仍回到原来打开的邮件。
    setSearchQuery(request.query);
    searchInputRef.current?.focus();
    if (request.rerun) {
      // 查询词没变时效果不会重跑。再点同一个人必须重新检索，结果还在就保持可见。
      void handleRunSearch(false, request.query);
      return;
    }
    setCommittedSearchQuery(request.query);
  }, [committedSearchQuery, handleRunSearch]);

  // 本地轻量状态操作（绝不删改服务器）
  const applyLocalStar = useCallback((messageId: string, starred: boolean) => {
    setMessages((prev) =>
      prev.map((m) => (m.id === messageId ? { ...m, localStarred: starred } : m))
    );
    setMessageDetail((prev) =>
      prev && prev.id === messageId ? { ...prev, localStarred: starred } : prev
    );
    setSelectedSummary((prev) =>
      prev && prev.id === messageId ? { ...prev, localStarred: starred } : prev
    );
  }, []);

  const handleToggleStar = useCallback(
    async (messageId: string) => {
      const current =
        messagesRef.current.find((m) => m.id === messageId)?.localStarred ??
        (messageDetailRef.current?.id === messageId ? messageDetailRef.current.localStarred : undefined) ??
        (selectedSummaryRef.current?.id === messageId ? selectedSummaryRef.current.localStarred : false);
      const next = !current;
      try {
        const confirmed = await mailClient.toggleLocalStar(messageId);
        applyLocalStar(messageId, confirmed);
      } catch (err) {
        // Go 侧已先切换本地星标，失败只表示暂未同步到服务器：UI 仍按用户本次操作展示并如实提示
        applyLocalStar(messageId, next);
        showToast(err instanceof Error ? err.message : '已更新本地星标，但同步至服务器失败');
      }
    },
    [applyLocalStar, showToast]
  );

  const handleBatchStar = useCallback(
    async (msgs: MessageSummary[], starred: boolean) => {
      if (msgs.length === 0) return;
      try {
        const changedIds = new Set<string>();
        let syncFailedText = '';
        for (const m of msgs) {
          if (m.localStarred === starred) continue;
          try {
            const next = await mailClient.toggleLocalStar(m.id);
            if (next === starred) changedIds.add(m.id);
          } catch (err) {
            // Go 侧已先切换本地星标，仅服务器同步失败：本地仍生效并继续处理其余邮件，聚合提示
            changedIds.add(m.id);
            if (!syncFailedText) {
              syncFailedText = err instanceof Error ? err.message : '已更新本地星标，但同步至服务器失败';
            }
          }
        }
        if (changedIds.size > 0) {
          setMessages((prev) =>
            prev.map((m) => (changedIds.has(m.id) ? { ...m, localStarred: starred } : m))
          );
          setMessageDetail((prev) =>
            prev && changedIds.has(prev.id) ? { ...prev, localStarred: starred } : prev
          );
          setSelectedSummary((prev) =>
            prev && changedIds.has(prev.id) ? { ...prev, localStarred: starred } : prev
          );
        }
        showToast(
          syncFailedText
            ? syncFailedText
            : changedIds.size > 0
              ? `已${starred ? '为' : '取消'} ${changedIds.size} 封邮件${starred ? '加星标' : '星标'}`
              : '星标状态无需变更'
        );
      } catch (err) {
        showToast(err instanceof Error ? err.message : '批量更新星标失败');
      }
    },
    [showToast]
  );

  const handleUpdateCategories = useCallback(
    async (messageId: string, categories: string[]) => {
      try {
        const updated = await mailClient.updateMessageCategories(messageId, categories);
        setMessages((prev) =>
          prev.map((m) => (m.id === messageId ? { ...m, categories: updated } : m))
        );
        setMessageDetail((prev) =>
          prev && prev.id === messageId ? { ...prev, categories: updated } : prev
        );
        setSelectedSummary((prev) =>
          prev && prev.id === messageId ? { ...prev, categories: updated } : prev
        );
        void refreshMetadata();
      } catch (err) {
        showToast(err instanceof Error ? err.message : '更新分类标签失败');
      }
    },
    [refreshMetadata, showToast]
  );

  const handleRespondMeeting = useCallback(
    async (messageId: string, response: 'accept' | 'tentative' | 'decline') => {
      try {
        const updated = await mailClient.respondToMeeting({ messageId, response });
        setMessages((prev) =>
          prev.map((m) => (m.id === messageId ? { ...m, meeting: updated } : m))
        );
        setMessageDetail((prev) =>
          prev && prev.id === messageId ? { ...prev, meeting: updated } : prev
        );
        setSelectedSummary((prev) =>
          prev && prev.id === messageId ? { ...prev, meeting: updated } : prev
        );
        const label = response === 'accept' ? '已接受会议邀请并同步到日历' : response === 'tentative' ? '已标记为暂定并同步到日历' : '已谢绝会议邀请';
        showToast(label);
      } catch (err) {
        showToast(err instanceof Error ? err.message : '回应会议邀请失败');
      }
    },
    [showToast]
  );

  const handleRunAITriage = useCallback(async (force = true) => {
    if (aiTriaging) return;
    setAiTriaging(true);
    try {
      const ids = activeView === 'today' ? [] : messages.slice(0, 40).map((m) => m.id);
      const res = await mailClient.analyzeMessagesSystemOne(activeAccountId, ids, force);
      const count = Object.keys(res || {}).length;
      await refreshMessages();
      if (activeView === 'today') {
        await refreshTodayBriefing(activeAccountId);
      }
      showToast(
        count > 0
          ? `AI 已完成 ${count} 封邮件智能分类`
          : '暂无待分类邮件（如需开启自动分类，请前往「设置 → AI 助手」）'
      );
    } catch (err) {
      // 服务不可用统一渲染为一条中性提示，不再逐封或逐次弹出底层网络错误
      const st = await mailClient.getAIUnavailableState().catch(() => null);
      setAiUnavailable(st?.unavailable ? st : null);
      showToast(
        st?.unavailable
          ? '邮件智能分类服务暂时无法连接，已暂停自动重试，稍后自动恢复'
          : err instanceof Error
            ? err.message
            : 'AI 智能分类失败，请检查「设置 → AI 助手」'
      );
    } finally {
      setAiTriaging(false);
    }
  }, [activeAccountId, activeView, aiTriaging, messages, refreshMessages, refreshTodayBriefing, showToast]);

  // 手动重试：清空后端熔断状态后立即重新分流，失败时保持中性提示
  const handleRetryAIDecision = useCallback(async () => {
    if (aiRetrying) return;
    setAiRetrying(true);
    try {
      const res = await mailClient.retryAIDecision(activeAccountId);
      const count = Object.keys(res || {}).length;
      const st = await mailClient.getAIUnavailableState().catch(() => null);
      setAiUnavailable(st?.unavailable ? st : null);
      await refreshMessages();
      if (activeView === 'today') await refreshTodayBriefing(activeAccountId);
      showToast(
        st?.unavailable
          ? '暂时仍连不上邮件智能分类服务，已安排稍后自动重试'
          : count > 0
            ? `已恢复连接并完成 ${count} 封邮件智能分类`
            : '邮件智能分类服务已恢复'
      );
    } catch (err) {
      const st = await mailClient.getAIUnavailableState().catch(() => null);
      setAiUnavailable(st?.unavailable ? st : null);
      showToast(
        st?.unavailable
          ? '邮件智能分类服务暂时无法连接，已暂停自动重试，稍后自动恢复'
          : err instanceof Error
            ? err.message
            : '重试邮件智能分类服务失败'
      );
    } finally {
      setAiRetrying(false);
    }
  }, [activeAccountId, activeView, aiRetrying, refreshMessages, refreshTodayBriefing, showToast]);

  const handleComposeFollowUp = useCallback(
    (item: WaitingFollowUpItem) => {
      const toStr = (item.message.to || [])
        .map((r) => formatRecipientEntry({ name: r.name || '', email: r.email || '' }))
        .filter(Boolean)
        .join(', ');
      const subj = item.message.subject.toLowerCase().startsWith('re:')
        ? item.message.subject
        : `Re: ${item.message.subject}`;
      setComposeCtx({
        mode: 'compose',
        draft: {
          accountId: item.message.accountId,
          to: toStr,
          subject: subj,
          body: `你好，之前发送的关于「${item.message.subject}」的邮件已等待约 ${item.waitingHours} 小时，方便时请帮忙同步下最新进展，谢谢！`,
        },
      });
      setComposeOpen(true);
    },
    []
  );

  const handleArchiveGroup = useCallback(
    async (messageIds: string[]) => {
      await mailClient.batchSetLocalArchived(messageIds, true);
      if (activeQueryRef.current.view !== 'archived') dismissSelection(messageIds, 'current');
      await refreshTodayBriefing();
      showToast(`已将 ${messageIds.length} 封折叠邮件归档（仅本地，服务器原邮件不变）`);
    },
    [dismissSelection, refreshTodayBriefing, showToast]
  );

  const handleArchiveLocal = useCallback(
    async (messageId: string, archived: boolean) => {
      await mailClient.setLocalArchived(messageId, archived);
      const view = activeQueryRef.current.view;
      const leaves = archived ? view !== 'archived' : view === 'archived';
      if (leaves) dismissSelection([messageId], 'current');
      await refreshMessages();
      showToast(archived ? '已仅在本地归档（服务器原邮件保持不变）' : '已取消本地归档');
    },
    [dismissSelection, refreshMessages, showToast]
  );

  const handleBatchArchiveLocal = useCallback(
    async (ids: string[], archived: boolean) => {
      if (ids.length === 0) return;
      try {
        for (const id of ids) {
          await mailClient.setLocalArchived(id, archived);
        }
        const idSet = new Set(ids);
        setCheckedMessageIds((prev) => prev.filter((id) => !idSet.has(id)));
        const view = activeQueryRef.current.view;
        const leaves = archived ? view !== 'archived' : view === 'archived';
        if (leaves) dismissSelection(ids, 'current');
        await refreshMessages();
        showToast(
          archived
            ? `已将 ${ids.length} 封邮件仅在本地归档（服务器原邮件保持不变）`
            : `已取消 ${ids.length} 封邮件的本地归档`
        );
      } catch (err) {
        showToast(err instanceof Error ? err.message : '批量归档失败');
      }
    },
    [dismissSelection, refreshMessages, showToast]
  );

  const handleSnoozeLocal = useCallback(
    async (messageId: string) => {
      await mailClient.setLocalSnoozed(messageId, '明天上午 09:00');
      if (activeQueryRef.current.view !== 'snoozed') dismissSelection([messageId], 'current');
      await refreshMessages();
      showToast('已加入本地稍后处理（不影响服务器邮件）');
    },
    [dismissSelection, refreshMessages, showToast]
  );

  const noteManualReadIntent = useCallback((ids: readonly string[]) => {
    for (const id of ids) manualReadVersionByIdRef.current.set(id, (manualReadVersionByIdRef.current.get(id) ?? 0) + 1);
  }, []);

  const handleToggleRead = useCallback(async (messageId: string, isRead: boolean) => {
    noteManualReadIntent([messageId]);
    try {
      await mailClient.setMessageRead(messageId, isRead);
    } catch (err) {
      showToast(err instanceof Error ? err.message : '更新已读状态失败');
    }
  }, [noteManualReadIntent, showToast]);

  const handleConfirmDelete = useCallback(async () => {
    if (pendingDeleteMsgs.length === 0 || deleting) return;
    setDeleting(true);
    try {
      const ids = pendingDeleteMsgs.map((m) => m.id);
      if (ids.length === 1) {
        await mailClient.deleteMessage(ids[0]);
      } else {
        await mailClient.batchDeleteMessages({ messageIds: ids });
      }
      dismissSelection(ids, 'everywhere');
      setCheckedMessageIds((prev) => prev.filter((id) => !ids.includes(id)));
      setPendingDeleteMsgs([]);
      await refreshMetadata();
      await refreshMessages();
      showToast(
        ids.length === 1
          ? '已移入服务器「已删除邮件」（可在废纸篓恢复）'
          : `已将 ${ids.length} 封邮件移入服务器「已删除邮件」`
      );
    } catch (err) {
      showToast(err instanceof Error ? err.message : '删除失败');
    } finally {
      setDeleting(false);
    }
  }, [deleting, dismissSelection, pendingDeleteMsgs, refreshMessages, refreshMetadata, showToast]);

  const handleBatchSetRead = useCallback(async (ids: string[], isRead: boolean) => {
    if (ids.length === 0) return;
    noteManualReadIntent(ids);
    try {
      await mailClient.batchSetRead({ messageIds: ids, isRead });
      setCheckedMessageIds([]);
      showToast('已更新所选邮件的读态');
    } catch (err) {
      showToast(err instanceof Error ? err.message : '批量更新已读状态失败');
    }
  }, [noteManualReadIntent, showToast]);

  const handleMoveMessagesToFolder = useCallback(
    async (messageIds: string[], targetFolder: Folder) => {
      if (messageIds.length === 0 || movingBusy) return;
      setMovingBusy(true);
      try {
        const moved = await mailClient.moveMessages({
          messageIds,
          targetFolderId: targetFolder.id,
        });
        const scope = activeQueryRef.current;
        // 邮件还留在当前视图时不改选中。搜索里则在本次结果中改选，不跳进目标文件夹。
        const leaves =
          searchActiveRef.current ||
          moveRemovesFromView({
            view: scope.view,
            folderId: scope.folderId,
            targetFolderId: targetFolder.id,
            targetFolderType: targetFolder.folderType,
          });
        if (leaves) dismissSelection(messageIds, 'current');
        setCheckedMessageIds((prev) => prev.filter((id) => !messageIds.includes(id)));
        setMovingMsgs([]);
        setMoveFilter('');
        await refreshMetadata();
        await refreshMessages();
        showToast(
          moved > 0
            ? `已移动 ${moved} 封邮件至「${targetFolder.displayName}」`
            : '邮件已在目标文件夹中'
        );
      } catch (err) {
        showToast(err instanceof Error ? err.message : '移动邮件失败');
      } finally {
        setMovingBusy(false);
      }
    },
    [dismissSelection, movingBusy, refreshMessages, refreshMetadata, showToast]
  );

  const handleDropMessagesToFolder = useCallback(
    (payload: MailDragPayload, targetFolder: Folder) => {
      if (payload.accountId !== targetFolder.accountId) {
        showToast('暂仅支持在同一邮箱账号的文件夹之间拖拽移动邮件');
        return;
      }
      void handleMoveMessagesToFolder(payload.messageIds, targetFolder);
    },
    [handleMoveMessagesToFolder, showToast]
  );

  const handleSubmitFolderDialog = useCallback(async () => {
    if (!folderDialog || folderSubmitting) return;
    const trimmed = folderNameInput.trim();
    if (!trimmed) return;
    setFolderSubmitting(true);
    try {
      if (folderDialog.mode === 'create') {
        const created = await mailClient.createFolder({
          accountId: folderDialog.accountId,
          parentFolderId: folderDialog.parentFolder?.id,
          displayName: trimmed,
        });
        await refreshMetadata();
        showToast(`已创建文件夹「${created.displayName}」`);
      } else {
        const updated = await mailClient.renameFolder({
          accountId: folderDialog.folder.accountId,
          folderId: folderDialog.folder.id,
          displayName: trimmed,
        });
        await refreshMetadata();
        showToast(`已将文件夹重命名为「${updated.displayName}」`);
      }
      setFolderDialog(null);
      setFolderNameInput('');
    } catch (err) {
      showToast(err instanceof Error ? err.message : '操作文件夹失败');
    } finally {
      setFolderSubmitting(false);
    }
  }, [folderDialog, folderNameInput, folderSubmitting, refreshMetadata, showToast]);

  const handleConfirmDeleteFolder = useCallback(async () => {
    if (!pendingDeleteFolder || folderSubmitting) return;
    setFolderSubmitting(true);
    try {
      const target = pendingDeleteFolder;
      await mailClient.deleteFolder({
        accountId: target.accountId,
        folderId: target.id,
      });
      if (activeFolderId === target.id) {
        setActiveView('inbox');
        setActiveFolderId(null);
      }
      setPendingDeleteFolder(null);
      await refreshMetadata();
      await refreshMessages();
      showToast(`已将文件夹「${target.displayName}」移入服务器已删除邮件`);
    } catch (err) {
      showToast(err instanceof Error ? err.message : '删除文件夹失败');
    } finally {
      setFolderSubmitting(false);
    }
  }, [activeFolderId, folderSubmitting, pendingDeleteFolder, refreshMessages, refreshMetadata, showToast]);

  const handleOpenAttachment = useCallback(
    async (att: AttachmentMeta) => {
      setDownloadingAttachmentId(att.id);
      try {
        const updated = await mailClient.openAttachment(att.id);
        setMessageDetail((prev) =>
          prev
            ? {
                ...prev,
                attachments: prev.attachments.map((a) =>
                  a.id === updated.id ? updated : a
                ),
              }
            : prev
        );
        const stats = await mailClient.getCacheStats();
        setCacheStats(stats);
      } catch (err) {
        showToast(err instanceof Error ? err.message : '按需下载附件失败');
      } finally {
        setDownloadingAttachmentId(null);
      }
    },
    [showToast]
  );

  const handleRevealAttachment = useCallback(
    async (att: AttachmentMeta) => {
      try {
        await mailClient.revealAttachment(att.id);
      } catch (err) {
        showToast(err instanceof Error ? err.message : '打开访达失败');
      }
    },
    [showToast]
  );

  const handleSaveAttachmentAs = useCallback(
    async (att: AttachmentMeta) => {
      try {
        const savedPath = await mailClient.saveAttachmentAs(att.id);
        if (!savedPath) return; // 用户取消保存对话框
        setMessageDetail((prev) =>
          prev
            ? {
                ...prev,
                attachments: prev.attachments.map((a) =>
                  a.id === att.id ? { ...a, downloaded: true } : a
                ),
              }
            : prev
        );
        showToast(`已另存附件「${att.name}」`);
      } catch (err) {
        showToast(err instanceof Error ? err.message : '另存附件失败');
      }
    },
    [showToast]
  );

  const handlePrintMessage = useCallback(
    async (msg: MessageSummary) => {
      try {
        const detail = await mailClient.getMessageDetail(msg.id);
        const typography = loadTypographySettings();
        const allowRemoteImages =
          loadRemoteImageSettings().loadAll || isRemoteImagesAllowedForMessage(detail.id);
        if (isDesktopRuntime()) {
          const html = buildPrintableMailHtml(detail, allowRemoteImages, typography);
          await mailClient.printMailHTML(detail.subject || msg.subject || '邮件打印', html);
        } else {
          printMailDetail(detail, allowRemoteImages);
        }
      } catch (err) {
        showToast(err instanceof Error ? err.message : '打印邮件失败');
      }
    },
    [showToast]
  );

  const handleOpenReply = useCallback(
    (detail: MessageDetail, replyAll: boolean, initialDraftBody?: string) => {
      const acc = accounts.find((a) => a.id === detail.accountId);
      const myEmailLower = (acc?.email || '').toLowerCase();
      const replySubject = detail.subject.toLowerCase().startsWith('re:')
        ? detail.subject
        : `Re: ${detail.subject}`;

      const toEntries = detail.senderEmail
        ? [formatRecipientEntry({ name: detail.senderName || '', email: detail.senderEmail })]
        : [];
      const toEmailSet = new Set(
        detail.senderEmail ? [detail.senderEmail.trim().toLowerCase()] : []
      );
      const ccMap = new Map<string, string>();
      if (replyAll) {
        for (const r of [...(detail.to || []), ...(detail.cc || [])]) {
          const email = recipientAddress(r.email);
          const lower = email.toLowerCase();
          if (email && lower !== myEmailLower && !toEmailSet.has(lower) && !ccMap.has(lower)) {
            ccMap.set(lower, formatRecipientEntry({ name: r.name || '', email }));
          }
        }
      }

      setComposeCtx({
        mode: replyAll ? 'reply-all' : 'reply',
        replyToMessageId: detail.id,
        quotedMessage: detail,
        draft: {
          accountId: detail.accountId,
          replyToMessageId: detail.id,
          to: toEntries.join(', '),
          cc: Array.from(ccMap.values()).join(', '),
          subject: replySubject,
          body: initialDraftBody || '',
        },
      });
      setComposeOpen(true);
    },
    [accounts]
  );

  const handleSummarizeAI = useCallback(
    async (messageId: string, force = false) => {
      if (aiSummarizing) return;
      setAiSummarizing(true);
      try {
        const meta = await mailClient.summarizeMessageWithAI(messageId, force);
        setMessages((prev) =>
          prev.map((m) => (m.id === messageId ? { ...m, ai: meta } : m))
        );
        setMessageDetail((prev) =>
          prev && prev.id === messageId ? { ...prev, ai: meta } : prev
        );
        setSelectedSummary((prev) =>
          prev && prev.id === messageId ? { ...prev, ai: meta } : prev
        );
      } catch (err) {
        showToast(err instanceof Error ? err.message : 'AI 摘要生成失败');
      } finally {
        setAiSummarizing(false);
      }
    },
    [aiSummarizing, showToast]
  );

  const handleTranslate = useCallback(
    async (messageId: string, force = false) => {
      // 按邮件分别记录进行中的请求。A 还在翻译时，B 的点击要发出；同一封不要重复发。
      if (translatingIdsRef.current.has(messageId)) return;
      translatingIdsRef.current.add(messageId);
      setTranslatingIds(Array.from(translatingIdsRef.current));
      try {
        const result = await mailClient.translateMessage(messageId, force);
        translationCacheRef.current.set(messageId, result);
        if (selectedSummaryRef.current?.id !== messageId) return;
        setMailTranslation(result);
        setTranslationView(result.alreadySimplified ? 'original' : 'translated');
      } catch (err) {
        if (selectedSummaryRef.current?.id === messageId) {
          showToast(err instanceof Error ? err.message : '翻译失败');
        }
      } finally {
        translatingIdsRef.current.delete(messageId);
        setTranslatingIds(Array.from(translatingIdsRef.current));
      }
    },
    [showToast]
  );

  const handleQuickReplySummary = useCallback(
    async (summary: MessageSummary, replyAll: boolean) => {
      try {
        const detail = await mailClient.getMessageDetail(summary.id);
        handleOpenReply(detail, replyAll);
      } catch (err) {
        showToast(err instanceof Error ? err.message : '加载原邮件失败');
      }
    },
    [handleOpenReply, showToast]
  );

  const handleOpenForward = useCallback(
    async (summary: MessageSummary) => {
      const fwdSubject = summary.subject.toLowerCase().startsWith('fwd:')
        ? summary.subject
        : `Fwd: ${summary.subject}`;
      let quoted: MessageDetail | undefined =
        messageDetail && messageDetail.id === summary.id ? messageDetail : undefined;
      if (!quoted) {
        try {
          quoted = await mailClient.getMessageDetail(summary.id);
        } catch {
          // 网络异常时仍允许打开转发弹窗，由服务端按原邮件 ID 执行原生转发
        }
      }
      setComposeCtx({
        mode: 'forward',
        replyToMessageId: summary.id,
        quotedMessage: quoted,
        draft: {
          accountId: summary.accountId,
          replyToMessageId: summary.id,
          to: '',
          cc: '',
          subject: fwdSubject,
          body: '',
        },
      });
      setComposeOpen(true);
    },
    [messageDetail]
  );

  const handleForwardMail = useCallback(
    async (input: ForwardMailInput) => {
      await mailClient.forwardMail(input);
      const updatedDrafts = await mailClient.listDrafts();
      setDrafts(updatedDrafts);
      showToast('邮件已转发');
      const sentFolder = folders.find(
        (f) => f.accountId === input.accountId && f.folderType === 'sent'
      );
      if (sentFolder) {
        void mailClient
          .syncFolder(input.accountId, sentFolder.id)
          .then(() => {
            void refreshMetadata();
            void refreshMessages();
          })
          .catch(() => {});
      }
    },
    [folders, refreshMessages, refreshMetadata, showToast]
  );

  const handleSendMail = useCallback(
    async (input: SendMailInput) => {
      await mailClient.sendMail(input);
      const updatedDrafts = await mailClient.listDrafts();
      setDrafts(updatedDrafts);
      showToast('邮件已发送，正在刷新「已发送邮件」…');
      // 异步刷新该账号已发送目录
      const sentFolder = folders.find(
        (f) => f.accountId === input.accountId && f.folderType === 'sent'
      );
      if (sentFolder) {
        void mailClient
          .syncFolder(input.accountId, sentFolder.id)
          .then(() => {
            void refreshMetadata();
            void refreshMessages();
          })
          .catch(() => {});
      }
    },
    [folders, refreshMessages, refreshMetadata, showToast]
  );

  const handleReplyMail = useCallback(
    async (input: ReplyMailInput) => {
      await mailClient.replyMail(input);
      const updatedDrafts = await mailClient.listDrafts();
      setDrafts(updatedDrafts);
      showToast(input.replyAll ? '已回复全部' : '回复已发送');
      const sentFolder = folders.find(
        (f) => f.accountId === input.accountId && f.folderType === 'sent'
      );
      if (sentFolder) {
        void mailClient
          .syncFolder(input.accountId, sentFolder.id)
          .then(() => {
            void refreshMetadata();
            void refreshMessages();
          })
          .catch(() => {});
      }
    },
    [folders, refreshMessages, refreshMetadata, showToast]
  );

  const handleSaveDraft = useCallback(
    async (draft: LocalDraft, silent = false): Promise<LocalDraft> => {
      const saved = await mailClient.saveDraft(draft);
      const updated = await mailClient.listDrafts();
      setDrafts(updated);
      if (!silent) {
        showToast('已保存至本地草稿（未向服务器发送）');
      }
      return saved;
    },
    [showToast]
  );

  const handleSyncDraftToServer = useCallback(
    async (draft: LocalDraft, bodyHtml: string): Promise<LocalDraft> => {
      const synced = await mailClient.syncDraftToServer(draft, bodyHtml);
      const updated = await mailClient.listDrafts();
      setDrafts(updated);
      showToast('草稿已同步至服务器「草稿」文件夹');
      // 异步刷新该账号「草稿」文件夹以保持目录树一致
      const draftsFolder = folders.find(
        (f) => f.accountId === synced.accountId && f.folderType === 'drafts'
      );
      if (draftsFolder) {
        void mailClient
          .syncFolder(synced.accountId, draftsFolder.id)
          .then(() => {
            void refreshMetadata();
            void refreshMessages();
          })
          .catch(() => {});
      }
      return synced;
    },
    [folders, refreshMessages, refreshMetadata, showToast]
  );

  const handleDeleteDraft = useCallback(
    async (draftId: string) => {
      await mailClient.deleteLocalDraft(draftId);
      setDrafts((prev) => prev.filter((d) => d.id !== draftId));
      dismissSelection([localDraftSelectionId(draftId)], 'everywhere');
      showToast('已删除草稿');
    },
    [dismissSelection, showToast]
  );

  const handleOpenServerDraft = useCallback(
    async (messageId: string) => {
      const seq = ++openServerDraftSeqRef.current;
      const openedKey = listSelectionKey(activeQueryRef.current);
      pendingServerDraftRef.current = { messageId };
      try {
        const draft = await mailClient.openServerDraft(messageId);
        await refreshMetadata();
        const stillCurrent = serverDraftOpenStillCurrent({
          requestScopeKey: openedKey,
          currentScopeKey: listSelectionKey(activeQueryRef.current),
          searchActive: searchActiveRef.current,
          selectedId: selectedIdRef.current,
          serverMessageId: messageId,
          localDraftId: draft.id,
          requestEpoch: seq,
          currentEpoch: openServerDraftSeqRef.current,
        });
        // 记忆仍指向这封服务器草稿时，改到本地副本。只写当初那份列表。
        if (listMemoryRef.current.get(openedKey) === messageId) {
          listMemoryRef.current.set(openedKey, localDraftSelectionId(draft.id));
        }
        if (!stillCurrent) {
          const returnedToSameDraft =
            !searchActiveRef.current &&
            listSelectionKey(activeQueryRef.current) === openedKey &&
            (selectedIdRef.current === messageId ||
              selectedIdRef.current === localDraftSelectionId(draft.id));
          if (returnedToSameDraft) selectLocalDraft(draft, { remember: false });
          return;
        }
        pendingServerDraftRef.current = null;
        selectLocalDraft(draft, { remember: false });
        setComposeCtx({ mode: 'compose', draft });
        setComposeOpen(true);
      } catch (err) {
        if (seq !== openServerDraftSeqRef.current) return;
        showToast(err instanceof Error ? err.message : '打开服务器草稿失败');
      }
    },
    [refreshMetadata, selectLocalDraft, showToast]
  );

  const focusSearch = useCallback(() => {
    searchInputRef.current?.focus();
    searchInputRef.current?.select();
  }, []);

  useEffect(() => {
    const pending = pendingServerDraftRef.current;
    if (!pending || selectedMessageId === pending.messageId) return;
    openServerDraftSeqRef.current += 1;
    pendingServerDraftRef.current = null;
  }, [selectedMessageId]);

  // 响应 macOS 原生菜单栏事件（消除与 WebView 快捷键冲突）
  useEffect(() => {
    return mailClient.onMenuAction((action) => {
      switch (action) {
        case 'open-settings':
          setSettingsSection('accounts');
          setSettingsOpen(true);
          break;
        case 'compose':
          setComposeCtx({
            mode: 'compose',
            draft: { accountId: activeAccountId !== 'all' ? activeAccountId : accounts[0]?.id || '' },
          });
          setComposeOpen(true);
          break;
        case 'sync':
          void handleSyncAllOrActive();
          break;
        case 'search':
          focusSearch();
          break;
        case 'check-updates':
          setSettingsSection('updates');
          setSettingsOpen(true);
          void updater.checkForUpdates();
          break;
      }
    });
  }, [focusSearch, handleSyncAllOrActive, updater.checkForUpdates]);

  // 响应顶部菜单栏 AI 简报面板唤醒指令（严守 Draft-Only：回复与催办仅打开草稿撰写弹窗）
  const handleMainWindowCommand = useCallback(
    async (cmd: { action: string; messageId?: string }) => {
      const targetId = (cmd.messageId ?? '').trim();
      switch (cmd.action) {
        case 'focus-today':
          clearSearch();
          setActiveFolderId(null);
          setActiveView('today');
          void refreshTodayBriefing(activeAccountId);
          break;
        case 'open-message':
          if (targetId) {
            await openMessageFromNotification(targetId);
          }
          break;
        case 'reply-message':
        case 'followup-message':
          if (!targetId) break;
          await openMessageFromNotification(targetId);
          try {
            const loc = await mailClient.locateMessage(targetId);
            await handleQuickReplySummary(loc.message, false);
          } catch (err) {
            showToast(err instanceof Error ? err.message : '无法打开目标邮件草稿');
          }
          break;
        case 'compose':
          setComposeCtx({
            mode: 'compose',
            draft: { accountId: activeAccountId !== 'all' ? activeAccountId : accounts[0]?.id || '' },
          });
          setComposeOpen(true);
          break;
        case 'open-settings':
          setSettingsSection('cache');
          setSettingsOpen(true);
          break;
      }
    },
    [
      accounts,
      activeAccountId,
      clearSearch,
      handleQuickReplySummary,
      openMessageFromNotification,
      refreshTodayBriefing,
      showToast,
    ]
  );

  useEffect(() => {
    const off = mailClient.onMainWindowCommand((cmd) => {
      void handleMainWindowCommand(cmd);
    });
    void mailClient
      .mainWindowCommandReady()
      .then((pending) => {
        if (pending) void handleMainWindowCommand(pending);
      })
      .catch(() => {});
    return off;
  }, [handleMainWindowCommand]);

  // 与顶部菜单栏同源订阅全局 AI 概览更新（仅「今日聚焦 · 全部账号」视图消费，防止跨账号串号）
  useEffect(() => {
    if (activeView !== 'today' || !canUseGlobalOverviewInToday(activeAccountId)) {
      return;
    }
    void refreshTodayGlobalSnapshot();
    return mailClient.onMenuBarUpdated(() => {
      void refreshTodayGlobalSnapshot();
    });
  }, [activeAccountId, activeView, refreshTodayGlobalSnapshot]);

  const handleRefreshTodayOverview = useCallback(async () => {
    if (refreshingTodayOverview || !canUseGlobalOverviewInToday(activeAccountId)) return;
    setRefreshingTodayOverview(true);
    try {
      const next = await mailClient.refreshMenuBarOverview(true);
      if (canUseGlobalOverviewInToday(activeQueryRef.current.accountId)) {
        setTodayGlobalSnapshot(next);
      }
      showToast(next.overview.source === 'ai' ? '全局 AI 概览已更新' : '已按最新本地状态刷新');
    } catch {
      showToast('刷新全局概览失败');
    } finally {
      setRefreshingTodayOverview(false);
    }
  }, [activeAccountId, refreshingTodayOverview, showToast]);

  // 严守 Draft-Only：今日聚焦行动建议仅打开阅读或草稿撰写弹窗，绝不自动外发
  const handleTriggerTodayNextAction = useCallback(
    async (item: MenuBarActionItem) => {
      const targetId = (item.messageId ?? '').trim();
      const waitItem = targetId
        ? todayBriefing?.waitingItems.find((w) => w.message.id === targetId)
        : undefined;
      const kind = resolveTodayNextActionKind({
        actionType: item.actionType,
        hasMessageId: Boolean(targetId),
        hasMatchedWaitingItem: Boolean(waitItem),
      });

      if (kind === 'archive_noise') {
        const ids = item.noiseMessageIds ?? [];
        if (ids.length > 0) {
          await handleArchiveGroup(ids);
        }
        return;
      }
      if (kind === 'noop') return;

      if (kind === 'compose_followup' && waitItem) {
        handleComposeFollowUp(waitItem);
        return;
      }

      const localSummary =
        todayBriefing?.actionMessages.find((m) => m.id === targetId) ??
        todayBriefing?.waitingItems.find((w) => w.message.id === targetId)?.message ??
        todayBriefing?.noiseGroups.flatMap((g) => g.messages).find((m) => m.id === targetId) ??
        null;

      if (kind === 'open_message') {
        // followup 未命中 waitingItems 时保守降级为打开原邮件，严禁误给发件人自己起草 Re: 回复
        if (localSummary) {
          await loadMessageDetail(localSummary);
        } else {
          await openMessageFromNotification(targetId);
        }
        if (item.actionType === 'followup') {
          showToast('该跟进项状态已更新，已为您打开原邮件查看');
        }
        return;
      }

      try {
        const summary = localSummary ?? (await mailClient.locateMessage(targetId)).message;
        await loadMessageDetail(summary);
        await handleQuickReplySummary(summary, false);
      } catch (err) {
        showToast(err instanceof Error ? err.message : '无法打开目标邮件草稿');
      }
    },
    [
      handleArchiveGroup,
      handleComposeFollowUp,
      handleQuickReplySummary,
      loadMessageDetail,
      openMessageFromNotification,
      showToast,
      todayBriefing,
    ]
  );

  // 退出「今日聚焦」分栏阅读态并清除列表记忆，平滑回到全宽双列 AI 指挥台
  const handleExitTodayReading = useCallback(() => {
    listMemoryRef.current.delete(scopeKey);
    blankOpenMessage();
  }, [scopeKey]);

  // 键盘优先审阅流（仅处理非输入框状态，兼容中文输入法组合态，且与原生菜单协同）
  useEffect(() => {
    const quickViews: Exclude<SidebarView, 'folder'>[] = [
      'today',
      'inbox',
      'unread',
      'starred',
      'drafts',
      'snoozed',
      'archived',
    ];

    const onKeyDown = (e: KeyboardEvent) => {
      if (e.isComposing || e.keyCode === 229) {
        return;
      }
      if ((e.metaKey || e.ctrlKey) && !e.altKey && e.key.toLowerCase() === 'k') {
        e.preventDefault();
        focusSearch();
        return;
      }
      if ((e.metaKey || e.ctrlKey) && !e.altKey && e.key === ',') {
        e.preventDefault();
        setSettingsSection('accounts');
        setSettingsOpen((o) => !o);
        return;
      }
      if ((e.metaKey || e.ctrlKey) && e.shiftKey && !e.altKey && e.key.toLowerCase() === 'r') {
        e.preventDefault();
        void handleSyncAllOrActive();
        return;
      }
      // ⌘1 ~ ⌘7 快速切换左侧主视图（与长按 Command 提示完全对齐）
      if (
        (e.metaKey || e.ctrlKey) &&
        !e.shiftKey &&
        !e.altKey &&
        !settingsOpen &&
        !composeOpen &&
        e.key >= '1' &&
        e.key <= '7'
      ) {
        const targetView = quickViews[Number(e.key) - 1];
        if (targetView) {
          e.preventDefault();
          setActiveView(targetView);
          setActiveFolderId(null);
          setCheckedMessageIds([]);
          clearSearch();
          return;
        }
      }
      if (e.key === 'Escape') {
        if (pendingDeleteMsgs.length > 0) setPendingDeleteMsgs([]);
        else if (pendingDeleteFolder) setPendingDeleteFolder(null);
        else if (folderDialog) setFolderDialog(null);
        else if (movingMsgs.length > 0) setMovingMsgs([]);
        else if (settingsOpen) setSettingsOpen(false);
        else if (composeOpen) setComposeOpen(false);
        else if (checkedMessageIds.length > 0) setCheckedMessageIds([]);
        else if (searchQuery) {
          clearSearch();
        } else if (
          shouldExitTodayReadingOnEscape({
            activeView,
            searchActive: committedSearchQuery.trim().length > 0,
            selectedMessageId,
            hasBlockingOverlay: false,
            checkedCount: 0,
            hasSearchQuery: false,
            defaultPrevented: e.defaultPrevented,
          })
        ) {
          handleExitTodayReading();
        }
        return;
      }

      const targetEl = e.target as HTMLElement | null;
      const tag = targetEl?.tagName;
      if (tag === 'INPUT' || tag === 'TEXTAREA' || tag === 'SELECT' || targetEl?.isContentEditable) {
        return;
      }
      // 严禁拦截带 Command / Control / Option 修饰键的系统组合键（如 ⌘C 复制、⌘A 全选、⌘V 粘贴）
      if (e.metaKey || e.ctrlKey || e.altKey) {
        return;
      }
      if (
        settingsOpen ||
        composeOpen ||
        pendingDeleteMsgs.length > 0 ||
        pendingDeleteFolder ||
        folderDialog ||
        movingMsgs.length > 0
      )
        return;

      const key = e.key.toLowerCase();
      if (key === 'c') {
        e.preventDefault();
        setComposeCtx({
          mode: 'compose',
          draft: { accountId: activeAccountId !== 'all' ? activeAccountId : accounts[0]?.id || '' },
        });
        setComposeOpen(true);
      } else if (key === 'j' || key === 'k' || key === 'arrowdown' || key === 'arrowup') {
        const goNext = key === 'j' || key === 'arrowdown';
        const step = (ids: string[]) => {
          if (ids.length === 0) return -1;
          const idx = ids.findIndex((id) => id === selectedMessageId);
          if (idx === -1) return 0;
          return goNext ? Math.min(idx + 1, ids.length - 1) : Math.max(idx - 1, 0);
        };
        // 搜索框里已有关键词时，结果没回来就不能碰到被挡住的文件夹邮件，否则会把它们标成已读。
        const typedQuery = searchQuery.trim() || committedSearchQuery.trim();
        if (searchOwnsNavigation(typedQuery)) {
          if (
            !searchResult ||
            !searchResultsReady(committedSearchQuery, searchResult.query, true)
          ) {
            return;
          }
          const navList = [...searchResult.localMatches, ...searchResult.remoteMatches];
          const nextIdx = step(navList.map((message) => message.id));
          if (nextIdx < 0) return;
          e.preventDefault();
          void loadMessageDetail(navList[nextIdx]);
          return;
        }
        if (activeView === 'drafts') {
          const rows = draftsForAccount(activeAccountId, drafts, serverDrafts);
          const items = [
            ...rows.local.map((draft) => ({ id: localDraftSelectionId(draft.id), draft, message: null as MessageSummary | null })),
            ...rows.server.map((message) => ({ id: message.id, draft: null as LocalDraft | null, message })),
          ];
          const nextIdx = step(items.map((item) => item.id));
          if (nextIdx < 0) return;
          e.preventDefault();
          const next = items[nextIdx];
          if (next.draft) selectLocalDraft(next.draft);
          else if (next.message) void loadMessageDetail(next.message, { markRead: false });
          return;
        }
        // 今日聚焦用当前视图的可见列表；其他视图只用这份列表，避免误开上一份列表的邮件。
        const navList: MessageSummary[] =
          activeView === 'today' && todayBriefing
            ? [
                ...todayBriefing.actionMessages,
                ...todayBriefing.waitingItems.map((it) => it.message),
                ...todayBriefing.noiseGroups.flatMap((g) => g.messages),
              ]
            : activeView === 'today'
              ? []
              : messages;
        const nextIdx = step(navList.map((message) => message.id));
        if (nextIdx < 0) return;
        e.preventDefault();
        void loadMessageDetail(navList[nextIdx]);
      } else if (key === 's' && selectedMessageId) {
        e.preventDefault();
        void handleToggleStar(selectedMessageId);
      } else if (key === 'e' && selectedMessageId) {
        e.preventDefault();
        void handleArchiveLocal(selectedMessageId, true);
      } else if (key === 'l' && selectedMessageId) {
        e.preventDefault();
        void handleSnoozeLocal(selectedMessageId);
      } else if (key === 'r' && messageDetail) {
        e.preventDefault();
        handleOpenReply(messageDetail, false);
      } else if (key === 'f' && messageDetail) {
        e.preventDefault();
        handleOpenForward(messageDetail);
      }
    };

    window.addEventListener('keydown', onKeyDown);
    return () => window.removeEventListener('keydown', onKeyDown);
  }, [
    accounts,
    activeAccountId,
    activeView,
    checkedMessageIds.length,
    clearSearch,
    committedSearchQuery,
    composeOpen,
    drafts,
    selectLocalDraft,
    serverDrafts,
    focusSearch,
    folderDialog,
    handleArchiveLocal,
    handleExitTodayReading,
    handleOpenForward,
    handleOpenReply,
    handleSnoozeLocal,
    handleSyncAllOrActive,
    handleToggleStar,
    loadMessageDetail,
    messageDetail,
    messages,
    movingMsgs.length,
    pendingDeleteFolder,
    pendingDeleteMsgs.length,
    searchQuery,
    searchResult,
    selectedMessageId,
    settingsOpen,
    todayBriefing,
  ]);

  const activeAccountForDetail = useMemo(() => {
    const targetAccId = messageDetail?.accountId ?? selectedSummary?.accountId;
    return accounts.find((a) => a.id === targetAccId);
  }, [accounts, messageDetail?.accountId, selectedSummary?.accountId]);

  const categoryColorMap = useMemo(() => {
    const map: Record<string, string> = {};
    for (const p of categoryPresets) {
      map[p.name] = p.color;
    }
    return map;
  }, [categoryPresets]);

  const isSearchActive = committedSearchQuery.trim().length > 0;
  const isTodayWideWorkbench = shouldUseWideTodayWorkbench({
    activeView,
    searchActive: isSearchActive,
    selectedMessageId,
  });
  const openedLocalDraftId = selectedMessageId ? localDraftIdFromSelection(selectedMessageId) : null;
  const openedLocalDraft = openedLocalDraftId
    ? drafts.find((draft) => draft.id === openedLocalDraftId) ?? null
    : null;
  const scopedDrafts = draftsForAccount(activeAccountId, drafts, serverDrafts);
  const listScrollToken = isSearchActive
    ? `search:${committedSearchQuery}:${searchResult?.query ?? ''}:${
        searchResult ? searchResult.localMatches.length + searchResult.remoteMatches.length : 0
      }`
    : activeView === 'drafts'
      ? `drafts:${listLoadedKey ?? ''}:${activeAccountId}:${draftScrollIdentity(activeAccountId, drafts, serverDrafts)}`
      : `${listLoadedKey ?? ''}:${scopeKey}:${listLoadError ?? ''}`;
  const hasBlockingModal =
    settingsOpen ||
    composeOpen ||
    pendingDeleteMsgs.length > 0 ||
    Boolean(pendingDeleteFolder) ||
    Boolean(folderDialog) ||
    movingMsgs.length > 0;
  const showShortcutHints = rawCommandHints && !hasBlockingModal;

  return (
    <div className="macos-aura-bg aura-app-shell flex overflow-hidden">
      {/* 左栏：原生标题栏对齐侧边栏 */}
      <MailSidebar
        activeView={activeView}
        activeAccountId={activeAccountId}
        activeFolderId={activeFolderId}
        accounts={accounts}
        folders={folders}
        draftCount={scopedDrafts.local.length + scopedDrafts.server.length}
        cacheStats={cacheStats}
        syncing={syncing}
        searchInputRef={searchInputRef}
        searchQuery={searchQuery}
        searching={searching}
        showShortcutHints={showShortcutHints}
        onSelectView={(v) => {
          setActiveView(v);
          setActiveFolderId(null);
          setCheckedMessageIds([]);
          clearSearch();
        }}
        onSelectAccount={(accId) => {
          setActiveAccountId(accId);
          setActiveFolderId(null);
          setCheckedMessageIds([]);
          if (activeView === 'folder') {
            setActiveView('inbox');
          }
        }}
        onSelectFolder={(accId, folderId) => {
          activeQueryRef.current = { accountId: accId, folderId, view: 'folder' };
          setActiveAccountId(accId);
          setActiveFolderId(folderId);
          setActiveView('folder');
          setCheckedMessageIds([]);
          clearSearch();
          // 后台触发一次该文件夹的只读刷新；仅在用户仍停留在此文件夹时更新列表
          void mailClient
            .syncFolder(accId, folderId)
            .then(() => {
              void refreshMetadata();
              const cur = activeQueryRef.current;
              if (cur.view === 'folder' && cur.folderId === folderId && cur.accountId === accId) {
                void refreshMessages(cur);
              }
            })
            .catch(() => {});
        }}
        onSyncNow={() => void handleSyncAllOrActive()}
        onSearchQueryChange={handleSearchQueryChange}
        onRunSearch={(includeRemote) => void handleRunSearch(includeRemote)}
        onClearSearch={clearSearch}
        onOpenCompose={() => {
          setComposeCtx({
            mode: 'compose',
            draft: { accountId: activeAccountId !== 'all' ? activeAccountId : accounts[0]?.id || '' },
          });
          setComposeOpen(true);
        }}
        onOpenSettings={(sec = 'accounts') => {
          setSettingsSection(sec);
          setSettingsOpen(true);
        }}
        onRequestCreateFolder={(accountId, parentFolder) => {
          setFolderNameInput('');
          setFolderDialog({ mode: 'create', accountId, parentFolder });
        }}
        onRequestRenameFolder={(folder) => {
          setFolderNameInput(folder.displayName);
          setFolderDialog({ mode: 'rename', folder });
        }}
        onRequestDeleteFolder={(folder) => setPendingDeleteFolder(folder)}
        onDropMessagesToFolder={handleDropMessagesToFolder}
        onSyncFolder={(accId, folderId) => void handleSyncFolderFromSidebar(accId, folderId)}
        onMarkFolderRead={(folder) => void handleMarkFolderRead(folder)}
        onSyncAccount={(accId) => void handleSyncSingleAccount(accId)}
        onToggleAccountPaused={(acc) => void handleToggleAccountPaused(acc)}
      />

      {/* 中栏 + 右栏：今日聚焦未选邮件时展开为全宽双列 AI 指挥台，其余场景保持双栏阅读 */}
      <main ref={mainRef} className="flex min-w-0 flex-1 overflow-hidden">
        <div
          ref={isTodayWideWorkbench ? undefined : listPaneRef}
          style={isTodayWideWorkbench ? undefined : { width: `${listWidth}px` }}
          className={
            isTodayWideWorkbench
              ? 'h-full min-w-0 flex-1 overflow-hidden'
              : `h-full shrink-0 ${isResizingListPane ? 'pointer-events-none' : ''}`
          }
        >
          {activeView === 'today' && !isSearchActive ? (
            <TodayBriefingPane
              data={todayBriefing}
              accountId={activeAccountId}
              loading={briefingLoading}
              loadError={listLoadedKey === scopeKey ? null : listLoadError}
              triaging={aiTriaging}
              aiUnavailable={aiUnavailable ?? todayBriefing?.aiUnavailable ?? null}
              retryingAI={aiRetrying}
              onRetryAI={() => void handleRetryAIDecision()}
              selectedMessageId={selectedMessageId}
              scrollToken={listScrollToken}
              wideMode={isTodayWideWorkbench}
              globalSnapshot={todayGlobalSnapshot}
              refreshingOverview={refreshingTodayOverview}
              onRefreshOverview={() => void handleRefreshTodayOverview()}
              onTriggerNextAction={(item) => void handleTriggerTodayNextAction(item)}
              onExitReading={handleExitTodayReading}
              onSelectMessage={(msg) => void loadMessageDetail(msg)}
              onRunTriage={(force) => void handleRunAITriage(force)}
              onRefresh={() => void refreshTodayBriefing()}
              onArchiveLocal={(id) => void handleArchiveLocal(id, true)}
              onSnoozeLocal={(id) => void handleSnoozeLocal(id)}
              onArchiveGroup={(ids) => void handleArchiveGroup(ids)}
              onComposeFollowUp={handleComposeFollowUp}
              onNotify={showToast}
            />
          ) : (
          <MailListPane
            activeView={activeView}
            activeAccountId={activeAccountId}
            activeFolder={activeFolder}
            accounts={accounts}
            messages={messages}
            drafts={drafts}
            serverDrafts={serverDrafts}
            categoryColorMap={categoryColorMap}
            selectedMessageId={selectedMessageId}
            checkedMessageIds={checkedMessageIds}
            searchQuery={committedSearchQuery}
            searchResult={searchResult}
            searchError={searchError}
            searching={searching}
            loadingOlder={loadingOlder}
            syncHint={syncHint}
            scrollToken={listScrollToken}
            listLoading={!searchOn && activeView !== 'drafts' && listLoadedKey !== scopeKey && !listLoadError}
            listLoadError={!searchOn && activeView !== 'drafts' && listLoadedKey !== scopeKey ? listLoadError : null}
            onRetryList={() => void refreshMessages()}
            onRunSearch={(includeRemote) => void handleRunSearch(includeRemote)}
            onClearSearch={clearSearch}
            onSelectMessage={(msg) => void loadMessageDetail(msg)}
            onCheckedChange={setCheckedMessageIds}
            onToggleStar={(id) => void handleToggleStar(id)}
            onToggleRead={(id, isRead) => void handleToggleRead(id, isRead)}
            onArchiveLocal={(id, archived) => void handleArchiveLocal(id, archived)}
            onSnoozeLocal={(id) => void handleSnoozeLocal(id)}
            onRequestDelete={(msgs) => setPendingDeleteMsgs(msgs)}
            onRequestMove={(msgs) => {
              setMoveFilter('');
              setMovingMsgs(msgs);
            }}
            onBatchSetRead={(ids, isRead) => void handleBatchSetRead(ids, isRead)}
            onQuickReply={(msg, replyAll) => void handleQuickReplySummary(msg, replyAll)}
            onQuickForward={(msg) => handleOpenForward(msg)}
            onLoadOlder={() => void handleLoadOlder()}
            onOpenDraft={(draft) => {
              selectLocalDraft(draft);
              setComposeCtx({
                mode: draft.replyToMessageId ? 'reply' : 'compose',
                replyToMessageId: draft.replyToMessageId,
                draft,
              });
              setComposeOpen(true);
            }}
            onOpenServerDraft={(messageId) => {
              const msg = serverDrafts.find((item) => item.id === messageId);
              if (msg) void loadMessageDetail(msg, { markRead: false });
              void handleOpenServerDraft(messageId);
            }}
            onDeleteDraft={(id) => void handleDeleteDraft(id)}
            onOpenConnectAccount={() => {
              setSettingsSection('accounts');
              setSettingsOpen(true);
            }}
            onRunAITriage={() => void handleRunAITriage()}
            aiTriaging={aiTriaging}
            onBatchStar={(msgs, starred) => void handleBatchStar(msgs, starred)}
            onBatchArchiveLocal={(ids, archived) => void handleBatchArchiveLocal(ids, archived)}
            onPrintMessage={(msg) => void handlePrintMessage(msg)}
            onToast={showToast}
          />
          )}
        </div>

        {!isTodayWideWorkbench && (
        <>
        {/* 列表与详情之间的可拖拽分栏手柄（覆盖边界，零额外宽度占用与零布局抖动） */}
        <div
          role="separator"
          aria-orientation="vertical"
          aria-label="调整列表与详情分栏宽度"
          aria-valuemin={listMinWidth}
          aria-valuemax={listMaxWidth}
          aria-valuenow={listWidth}
          tabIndex={0}
          onPointerDown={handleListPaneResizeStart}
          onDoubleClick={resetListPaneWidth}
          onKeyDown={handleListPaneSeparatorKeyDown}
          title="拖动调整列表宽度（双击恢复默认）"
          className="app-no-drag group relative z-20 -mr-[6px] -ml-[2px] h-full w-[8px] shrink-0 cursor-col-resize select-none focus:outline-none"
        >
          <div
            className={`pointer-events-none absolute inset-y-0 left-[1px] w-[2px] transition-colors duration-150 ${
              isResizingListPane
                ? 'bg-blue-500/75'
                : 'bg-transparent group-hover:bg-blue-500/40 group-focus-visible:bg-blue-500/60'
            }`}
          />
        </div>

        <div
          className={`h-full min-w-0 flex-1 overflow-hidden ${
            isResizingListPane ? 'pointer-events-none' : ''
          }`}
        >
          <MailDetailPane
            selectedSummary={selectedSummary}
            detail={messageDetail}
            openedDraft={openedLocalDraft}
            onEditDraft={(draft) => {
              selectLocalDraft(draft);
              setComposeCtx({
                mode: draft.replyToMessageId ? 'reply' : 'compose',
                replyToMessageId: draft.replyToMessageId,
                draft,
              });
              setComposeOpen(true);
            }}
            account={activeAccountForDetail}
            categoryPresets={categoryPresets}
            categoryColorMap={categoryColorMap}
            loading={detailLoading}
            error={detailError}
            downloadingAttachmentId={downloadingAttachmentId}
            disableShortcuts={hasBlockingModal}
            showShortcutHints={showShortcutHints}
            onRetryFetch={() => {
              if (!selectedSummary) return;
              // 单独重试地址补拉时，保持当前未读标记和列表选择记忆。
              void loadMessageDetail(
                selectedSummary,
                messageDetail?.recipientWarning ? { markRead: false, remember: false } : undefined
              );
            }}
            onToggleStar={(id) => void handleToggleStar(id)}
            onUpdateCategories={handleUpdateCategories}
            onRespondMeeting={handleRespondMeeting}
            onArchiveLocal={(id, archived) => void handleArchiveLocal(id, archived)}
            onSnoozeLocal={(id) => void handleSnoozeLocal(id)}
            onToggleRead={(id, isRead) => void handleToggleRead(id, isRead)}
            onReply={(detail, replyAll, initialDraftBody) =>
              handleOpenReply(detail, replyAll, initialDraftBody)
            }
            onForward={(detail) => handleOpenForward(detail)}
            onSummarizeAI={handleSummarizeAI}
            aiSummarizing={aiSummarizing}
            translation={mailTranslation}
            translationView={translationView}
            translating={translatingIds.includes(selectedSummary?.id ?? '')}
            onTranslate={(messageId, force) => void handleTranslate(messageId, force)}
            onTranslationViewChange={setTranslationView}
            onComposeTo={(name, email) => {
              const targetAccId =
                selectedSummary?.accountId ||
                (activeAccountId !== 'all' ? activeAccountId : accounts.find((a) => !a.paused)?.id || accounts[0]?.id || '');
              setComposeCtx({
                mode: 'compose',
                draft: {
                  accountId: targetAccId,
                  to: formatRecipientEntry({ name, email }),
                },
              });
              setComposeOpen(true);
            }}
            onRequestMove={(msg) => {
              setMoveFilter('');
              setMovingMsgs([msg]);
            }}
            onRequestDelete={(msg) => setPendingDeleteMsgs([msg])}
            onSelectThreadMessage={(msg) => void loadMessageDetail(msg)}
            onOpenAttachment={(att) => void handleOpenAttachment(att)}
            onRevealAttachment={(att) => void handleRevealAttachment(att)}
            onSaveAttachmentAs={(att) => void handleSaveAttachmentAs(att)}
            onSearchSender={handleSearchSender}
            onNotify={showToast}
          />
        </div>
        </>
        )}
      </main>

      {/* 账号、按需缓存与安全设置弹窗 */}
      <SettingsModal
        open={settingsOpen}
        initialSection={settingsSection}
        accounts={accounts}
        cacheStats={cacheStats}
        updater={updater}
        onClose={() => setSettingsOpen(false)}
        onAccountAdded={(acc) => {
          activeQueryRef.current = { accountId: acc.id, folderId: null, view: 'inbox' };
          setActiveAccountId(acc.id);
          setActiveFolderId(null);
          setActiveView('inbox');
          void refreshMetadata();
          void refreshMessages({ accountId: acc.id, folderId: null, view: 'inbox' });
        }}
        onAccountRemoved={(accId) => {
          forgetAccountSelections(listMemoryRef.current, accId);
          const open = selectedSummaryRef.current;
          if (open?.accountId === accId) dismissSelection([open.id], 'everywhere');
          if (activeAccountId === accId) {
            setActiveAccountId('all');
          }
          void refreshMetadata();
          void refreshMessages();
        }}
        onSyncAccount={(accId) => void handleSyncSingleAccount(accId)}
        onAccountUpdated={(updated) => {
          setAccounts((prev) => prev.map((a) => (a.id === updated.id ? updated : a)));
          if (updated.paused && activeAccountId === updated.id) {
            activeQueryRef.current = { accountId: 'all', folderId: null, view: 'inbox' };
            setActiveAccountId('all');
            setActiveFolderId(null);
            setActiveView('inbox');
            void refreshMessages({ accountId: 'all', folderId: null, view: 'inbox' });
          } else {
            const open = selectedSummaryRef.current;
            if (updated.paused && open?.accountId === updated.id) {
              dismissSelection([open.id], 'current');
            }
            void refreshMessages();
          }
          void mailClient.getCacheStats().then(setCacheStats);
        }}
        onCacheStatsUpdated={(stats) => {
          setCacheStats(stats);
          void refreshMessages();
        }}
        onToast={showToast}
      />

      {/* 撰写 / 回复 / 本地草稿弹窗 */}
      <ComposeDraftModal
        open={composeOpen}
        accounts={accounts}
        composeCtx={composeCtx}
        onClose={() => setComposeOpen(false)}
        onSaveDraft={handleSaveDraft}
        onSyncDraftToServer={handleSyncDraftToServer}
        onSendMail={handleSendMail}
        onReplyMail={handleReplyMail}
        onForwardMail={handleForwardMail}
        onOpenAccountSettings={() => {
          setSettingsSection('accounts');
          setSettingsOpen(true);
        }}
        onOpenAISettings={() => {
          setSettingsSection('ai-roadmap');
          setSettingsOpen(true);
        }}
      />

      {/* 安全软删除二次确认弹窗（支持单封与批量） */}
      {pendingDeleteMsgs.length > 0 && (
        <Portal>
          <div
            onClick={() => !deleting && setPendingDeleteMsgs([])}
            style={{ zIndex: Z_LAYER.modal }}
            className="fixed inset-0 flex items-center justify-center bg-zinc-950/25 p-4 backdrop-blur-[4px]"
          >
          <div
            onClick={(e) => e.stopPropagation()}
            className="glass-capsule w-full max-w-[420px] rounded-2xl border border-black/[0.08] p-5"
          >
            <div className="flex items-start gap-3">
              <div className="flex h-9 w-9 shrink-0 items-center justify-center rounded-xl bg-rose-500/12 text-rose-600">
                <Trash2 className="h-4.5 w-4.5" />
              </div>
              <div className="min-w-0 flex-1">
                <h3 className="text-[14px] font-semibold text-zinc-900">
                  {pendingDeleteMsgs.length === 1
                    ? '移入服务器「已删除邮件」？'
                    : `将选中的 ${pendingDeleteMsgs.length} 封邮件移入「已删除邮件」？`}
                </h3>
                <p className="mt-1 line-clamp-2 text-[12.5px] text-zinc-700">
                  {pendingDeleteMsgs.length === 1
                    ? pendingDeleteMsgs[0].subject
                    : `${pendingDeleteMsgs[0].subject} 等 ${pendingDeleteMsgs.length} 封邮件`}
                </p>
                <p className="mt-1.5 text-[11.5px] leading-relaxed text-zinc-500">
                  此操作属于安全软删除，邮件将移至服务器的「已删除邮件（废纸篓）」文件夹，不会永久销毁，随时可恢复。
                </p>
              </div>
            </div>
            <div className="mt-4 flex justify-end gap-2">
              <button
                disabled={deleting}
                onClick={() => setPendingDeleteMsgs([])}
                className="rounded-xl px-3.5 py-1.5 text-[12.5px] text-zinc-600 hover:bg-black/[0.05] disabled:opacity-50"
              >
                取消
              </button>
              <button
                disabled={deleting}
                onClick={() => void handleConfirmDelete()}
                className="inline-flex items-center gap-1.5 rounded-xl bg-rose-600 px-4 py-1.5 text-[12.5px] font-medium text-white hover:bg-rose-700 disabled:opacity-50"
              >
                {deleting && <Loader2 className="h-3.5 w-3.5 animate-spin" />}
                <span>{deleting ? '正在移入…' : '确认移入已删除邮件'}</span>
              </button>
            </div>
          </div>
          </div>
        </Portal>
      )}

      {/* 新建 / 重命名文件夹弹窗 */}
      {folderDialog && (
        <Portal>
          <div
            onClick={() => !folderSubmitting && setFolderDialog(null)}
            style={{ zIndex: Z_LAYER.modal }}
            className="fixed inset-0 flex items-center justify-center bg-zinc-950/25 p-4 backdrop-blur-[4px]"
          >
          <form
            onSubmit={(e) => {
              e.preventDefault();
              void handleSubmitFolderDialog();
            }}
            onClick={(e) => e.stopPropagation()}
            className="glass-capsule w-full max-w-[400px] rounded-2xl border border-black/[0.08] p-5"
          >
            <div className="flex items-center gap-2 text-[14px] font-semibold text-zinc-900">
              {folderDialog.mode === 'create' ? (
                <FolderPlus className="h-4 w-4 text-blue-600" />
              ) : (
                <Pencil className="h-4 w-4 text-blue-600" />
              )}
              <span>
                {folderDialog.mode === 'create'
                  ? folderDialog.parentFolder
                    ? `在「${folderDialog.parentFolder.displayName}」下新建子文件夹`
                    : '新建文件夹'
                  : `重命名「${folderDialog.folder.displayName}」`}
              </span>
            </div>
            <input
              autoFocus
              value={folderNameInput}
              onChange={(e) => setFolderNameInput(e.target.value)}
              placeholder="输入文件夹名称…"
              className="mt-3 w-full rounded-xl border border-black/[0.08] bg-white px-3 py-2 text-[13px] focus:border-blue-400 focus:outline-none"
            />
            <div className="mt-4 flex justify-end gap-2">
              <button
                type="button"
                disabled={folderSubmitting}
                onClick={() => setFolderDialog(null)}
                className="rounded-xl px-3 py-1.5 text-[12.5px] text-zinc-600 hover:bg-black/[0.05]"
              >
                取消
              </button>
              <button
                type="submit"
                disabled={folderSubmitting || !folderNameInput.trim()}
                className="inline-flex items-center gap-1.5 rounded-xl bg-blue-600 px-4 py-1.5 text-[12.5px] font-medium text-white hover:bg-blue-700 disabled:opacity-50"
              >
                {folderSubmitting && <Loader2 className="h-3.5 w-3.5 animate-spin" />}
                <span>{folderDialog.mode === 'create' ? '创建' : '保存'}</span>
              </button>
            </div>
          </form>
          </div>
        </Portal>
      )}

      {/* 删除自定义文件夹二次确认弹窗 */}
      {pendingDeleteFolder && (
        <Portal>
          <div
            onClick={() => !folderSubmitting && setPendingDeleteFolder(null)}
            style={{ zIndex: Z_LAYER.modal }}
            className="fixed inset-0 flex items-center justify-center bg-zinc-950/25 p-4 backdrop-blur-[4px]"
          >
          <div
            onClick={(e) => e.stopPropagation()}
            className="glass-capsule w-full max-w-[410px] rounded-2xl border border-black/[0.08] p-5"
          >
            <div className="flex items-start gap-3">
              <div className="flex h-9 w-9 shrink-0 items-center justify-center rounded-xl bg-rose-500/12 text-rose-600">
                <Trash2 className="h-4.5 w-4.5" />
              </div>
              <div className="min-w-0 flex-1">
                <h3 className="text-[14px] font-semibold text-zinc-900">
                  删除自定义文件夹「{pendingDeleteFolder.displayName}」？
                </h3>
                <p className="mt-1.5 text-[12px] leading-relaxed text-zinc-500">
                  将把该文件夹（及其中邮件）移入服务器废纸篓/已删除邮件。系统默认文件夹受保护不可删除。
                </p>
              </div>
            </div>
            <div className="mt-4 flex justify-end gap-2">
              <button
                disabled={folderSubmitting}
                onClick={() => setPendingDeleteFolder(null)}
                className="rounded-xl px-3.5 py-1.5 text-[12.5px] text-zinc-600 hover:bg-black/[0.05]"
              >
                取消
              </button>
              <button
                disabled={folderSubmitting}
                onClick={() => void handleConfirmDeleteFolder()}
                className="inline-flex items-center gap-1.5 rounded-xl bg-rose-600 px-4 py-1.5 text-[12.5px] font-medium text-white hover:bg-rose-700 disabled:opacity-50"
              >
                {folderSubmitting && <Loader2 className="h-3.5 w-3.5 animate-spin" />}
                <span>确认删除文件夹</span>
              </button>
            </div>
          </div>
          </div>
        </Portal>
      )}

      {/* 移动到文件夹选择器弹窗（支持关键词搜索与从废纸篓恢复到收件箱） */}
      {movingMsgs.length > 0 && (() => {
        const ownerAccountId = movingMsgs[0].accountId;
        const candidateFolders = folders.filter(
          (f) =>
            f.accountId === ownerAccountId &&
            (!moveFilter.trim() ||
              f.displayName.toLowerCase().includes(moveFilter.trim().toLowerCase()))
        );
        const inboxFolder = folders.find(
          (f) => f.accountId === ownerAccountId && f.folderType === 'inbox'
        );
        const isFromDeleted = activeFolder?.folderType === 'deleted';

        return (
          <Portal>
          <div
            onClick={() => !movingBusy && setMovingMsgs([])}
            style={{ zIndex: Z_LAYER.modal }}
            className="fixed inset-0 flex items-center justify-center bg-zinc-950/25 p-4 backdrop-blur-[4px]"
          >
            <div
              onClick={(e) => e.stopPropagation()}
              className="glass-capsule flex max-h-[520px] w-full max-w-[420px] flex-col rounded-2xl border border-black/[0.08] p-4"
            >
              <div className="mb-3 flex items-center justify-between">
                <div className="flex items-center gap-1.5 text-[13.5px] font-semibold text-zinc-900">
                  <FolderInput className="h-4 w-4 text-blue-600" />
                  <span>
                    移动 {movingMsgs.length} 封邮件到文件夹
                  </span>
                </div>
                <button
                  onClick={() => setMovingMsgs([])}
                  className="rounded-lg p-1 text-zinc-400 hover:bg-black/[0.05]"
                >
                  <X className="h-4 w-4" />
                </button>
              </div>

              <div className="mb-2.5 flex items-center gap-2 rounded-xl border border-black/[0.08] bg-white px-2.5 py-1.5">
                <Search className="h-3.5 w-3.5 text-zinc-400" />
                <input
                  autoFocus
                  value={moveFilter}
                  onChange={(e) => setMoveFilter(e.target.value)}
                  placeholder="输入文件夹名快速筛选…"
                  className="min-w-0 flex-1 bg-transparent text-[12.5px] focus:outline-none"
                />
              </div>

              {isFromDeleted && inboxFolder && (
                <button
                  disabled={movingBusy}
                  onClick={() =>
                    void handleMoveMessagesToFolder(
                      movingMsgs.map((m) => m.id),
                      inboxFolder
                    )
                  }
                  className="mb-2 flex w-full items-center gap-2 rounded-xl border border-emerald-500/20 bg-emerald-50/70 px-3 py-2 text-left text-[12.5px] font-medium text-emerald-800 hover:bg-emerald-50"
                >
                  <RotateCcw className="h-3.5 w-3.5" />
                  <span>一键恢复到「{inboxFolder.displayName}」</span>
                </button>
              )}

              <div className="min-h-0 flex-1 space-y-0.5 overflow-y-auto">
                {candidateFolders.map((f) => (
                  <button
                    key={f.id}
                    disabled={movingBusy}
                    onClick={() =>
                      void handleMoveMessagesToFolder(
                        movingMsgs.map((m) => m.id),
                        f
                      )
                    }
                    className="flex w-full items-center justify-between rounded-xl px-3 py-2 text-left text-[12.5px] text-zinc-700 transition hover:bg-blue-500/10 hover:text-blue-700 disabled:opacity-50"
                  >
                    <span className="flex min-w-0 items-center gap-2">
                      <FolderIcon className="h-3.5 w-3.5 shrink-0 text-zinc-400" />
                      <span className="truncate">{f.displayName}</span>
                    </span>
                    {f.parentRemoteId ? (
                      <span className="shrink-0 text-[10.5px] text-zinc-400">子文件夹</span>
                    ) : null}
                  </button>
                ))}
                {candidateFolders.length === 0 && (
                  <div className="py-8 text-center text-[12px] text-zinc-400">
                    没有匹配的文件夹
                  </div>
                )}
              </div>
            </div>
          </div>
          </Portal>
        );
      })()}

      {/* 长按 Command 键时浮现的底部轻量导航快捷键提示 */}
      <Portal>
      <div
        aria-hidden="true"
        style={{ zIndex: Z_LAYER.hintBar }}
        className={`pointer-events-none fixed bottom-5 left-1/2 -translate-x-1/2 transition-all duration-150 ${
          showShortcutHints && !toast
            ? 'translate-y-0 scale-100 opacity-100'
            : 'translate-y-1 scale-95 opacity-0'
        }`}
      >
        <div className="flex items-center gap-3 rounded-full border border-white/10 bg-zinc-900/86 px-3.5 py-1.5 text-[11px] text-zinc-200 shadow-[0_10px_30px_rgba(15,23,42,0.28)] backdrop-blur-xl">
          <span className="inline-flex items-center gap-1">
            <kbd className="rounded bg-white/15 px-1.5 py-0.5 font-sans text-[10px] font-medium text-white">J</kbd>
            <kbd className="rounded bg-white/15 px-1.5 py-0.5 font-sans text-[10px] font-medium text-white">K</kbd>
            <span className="text-zinc-400">或</span>
            <kbd className="rounded bg-white/15 px-1.5 py-0.5 font-sans text-[10px] font-medium text-white">↑/↓</kbd>
            <span>切换邮件</span>
          </span>
          <span className="h-3 w-px bg-white/15" />
          <span className="inline-flex items-center gap-1">
            <kbd className="rounded bg-white/15 px-1.5 py-0.5 font-sans text-[10px] font-medium text-white">Esc</kbd>
            <span>返回 / 清除</span>
          </span>
        </div>
      </div>
      </Portal>

      {/* 轻提示 Toast */}
      {toast && (
        <Portal>
          <div
            style={{ zIndex: Z_LAYER.toast }}
            className="pointer-events-none fixed bottom-5 left-1/2 -translate-x-1/2"
          >
            <div className="glass-capsule pointer-events-auto rounded-full border border-black/[0.08] px-4 py-2 text-[12.5px] font-medium text-zinc-800">
              {toast}
            </div>
          </div>
        </Portal>
      )}

      {/* 全站统一浮层挂载点（Portal 目标）：位于根容器顶层、脱离侧栏与主内容区的层叠上下文/裁剪 */}
      <div id={FLOATING_HOST_ID} aria-hidden="true" className="contents" />
    </div>
  );
}

export default App;
