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
  MessageDetail,
  MessageSummary,
  ReplyMailInput,
  SearchResult,
  SendMailInput,
  TodayBriefingData,
  WaitingFollowUpItem,
} from './services/mailClient';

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

  const [selectedMessageId, setSelectedMessageId] = useState<string | null>(null);
  const [selectedSummary, setSelectedSummary] = useState<MessageSummary | null>(null);
  const [checkedMessageIds, setCheckedMessageIds] = useState<string[]>([]);
  const [messageDetail, setMessageDetail] = useState<MessageDetail | null>(null);
  const [detailLoading, setDetailLoading] = useState(false);
  const [detailError, setDetailError] = useState<string | null>(null);
  const [downloadingAttachmentId, setDownloadingAttachmentId] = useState<string | null>(null);

  // 同步与搜索状态
  const [syncing, setSyncing] = useState(false);
  const [aiTriaging, setAiTriaging] = useState(false);
  const [aiSummarizing, setAiSummarizing] = useState(false);
  const [syncHint, setSyncHint] = useState<string | null>(null);
  const [loadingOlder, setLoadingOlder] = useState(false);

  const searchInputRef = useRef<HTMLInputElement | null>(null);
  const [searchQuery, setSearchQuery] = useState('');
  const [committedSearchQuery, setCommittedSearchQuery] = useState('');
  const [searchResult, setSearchResult] = useState<SearchResult | null>(null);
  const [searching, setSearching] = useState(false);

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

  const refreshMetadata = useCallback(async () => {
    try {
      const [accs, allFolders, allDrafts, srvDrafts, stats, presets] = await Promise.all([
        mailClient.listAccounts(),
        mailClient.listFolders('all'),
        mailClient.listDrafts(),
        mailClient.listServerDrafts('all'),
        mailClient.getCacheStats(),
        mailClient.listCategoryPresets('all'),
      ]);
      setAccounts(accs);
      setFolders(allFolders);
      setDrafts(allDrafts);
      setServerDrafts(srvDrafts);
      setCacheStats(stats);
      setCategoryPresets(presets);
    } catch {
      // 忽略启动阶段瞬时错误
    }
  }, []);

  const refreshTodayBriefing = useCallback(async (accId?: string) => {
    const targetAcc = accId ?? activeQueryRef.current.accountId;
    setBriefingLoading(true);
    try {
      const data = await mailClient.getTodayBriefing(targetAcc);
      setTodayBriefing(data);
    } catch {
      // 忽略瞬时错误
    } finally {
      setBriefingLoading(false);
    }
  }, []);

  const refreshMessages = useCallback(
    async (override?: { accountId: string; folderId: string | null; view: SidebarView }) => {
      const target = override ?? activeQueryRef.current;
      if (target.view === 'drafts') return;
      if (target.view === 'today') {
        await refreshTodayBriefing(target.accountId);
        return;
      }
      const reqId = ++listReqIdRef.current;
      try {
        const list = await mailClient.listMessages({
          accountId: target.accountId,
          folderId: target.view === 'folder' ? target.folderId ?? undefined : undefined,
          view: target.view,
          limit: 300,
        });
        if (reqId === listReqIdRef.current) {
          setMessages(list);
        }
      } catch {
        if (reqId === listReqIdRef.current) {
          setMessages([]);
        }
      }
    },
    []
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
    const offUpdated = mailClient.onMailUpdated(() => {
      void refreshMetadata();
      void refreshMessages();
    });
    return () => {
      offProgress();
      offUpdated();
    };
  }, [refreshMessages, refreshMetadata]);

  const loadMessageDetail = useCallback(
    async (msg: MessageSummary) => {
      const reqId = ++detailReqIdRef.current;
      setSelectedMessageId(msg.id);
      setSelectedSummary(msg);
      setDetailLoading(true);
      setDetailError(null);
      setMessageDetail(null);

      try {
        const detail = await mailClient.getMessageDetail(msg.id);
        if (reqId !== detailReqIdRef.current) return;
        setMessageDetail(detail);
        setSelectedSummary(detail);
        // 标记为已读（未开启只读锁时会同步至服务器）；同步失败必须给出可见反馈，不再静默吞错
        if (!detail.isRead) {
          void mailClient.setMessageRead(detail.id, true).catch((err) => {
            showToast(
              err instanceof Error
                ? `已读状态同步失败：${err.message}`
                : '已读状态同步失败，请检查网络后重试'
            );
          });
          setMessages((prev) =>
            prev.map((m) => (m.id === detail.id ? { ...m, isRead: true, bodyCached: true } : m))
          );
          setMessageDetail((prev) => (prev && prev.id === detail.id ? { ...prev, isRead: true } : prev));
        } else if (detail.fetchedFromRemote) {
          setMessages((prev) =>
            prev.map((m) => (m.id === detail.id ? { ...m, bodyCached: true } : m))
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
    [showToast]
  );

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
      await refreshMetadata();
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
    refreshMetadata,
    showToast,
    syncing,
  ]);

  const handleSyncSingleAccount = useCallback(
    async (accountId: string) => {
      setSyncing(true);
      try {
        const res = await mailClient.syncAccount(accountId);
        await refreshMetadata();
        await refreshMessages();
        showToast(res.message);
      } catch (err) {
        showToast(err instanceof Error ? err.message : '同步失败');
      } finally {
        setSyncing(false);
        setSyncHint(null);
      }
    },
    [refreshMessages, refreshMetadata, showToast]
  );

  const handleSyncFolderFromSidebar = useCallback(
    async (accountId: string, folderId: string) => {
      try {
        const res = await mailClient.syncFolder(accountId, folderId);
        await refreshMetadata();
        await refreshMessages();
        showToast(res.message);
      } catch (err) {
        showToast(err instanceof Error ? err.message : '同步文件夹失败');
      }
    },
    [refreshMessages, refreshMetadata, showToast]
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
        if (unreadIds.length === 0) {
          showToast(`「${folder.displayName}」中没有未读邮件`);
          return;
        }
        await mailClient.batchSetRead({ messageIds: unreadIds, isRead: true });
        await refreshMetadata();
        if (activeView === 'folder' && activeFolderId === folder.id) {
          await refreshMessages();
        }
        showToast(`已将「${folder.displayName}」中 ${unreadIds.length} 封邮件标为已读`);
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
          setSelectedMessageId(null);
          setSelectedSummary(null);
          setMessageDetail(null);
          void refreshMessages({ accountId: 'all', folderId: null, view: 'inbox' });
        } else {
          if (updated.paused && selectedSummary?.accountId === updated.id) {
            setSelectedMessageId(null);
            setSelectedSummary(null);
            setMessageDetail(null);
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
    [activeAccountId, refreshMessages, refreshMetadata, selectedSummary?.accountId, showToast]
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
    setSearchQuery('');
    setCommittedSearchQuery('');
    setSearchResult(null);
  }, []);

  const handleSearchSender = useCallback((query: string) => {
    const q = query.trim();
    if (!q) return;
    setSearchQuery(q);
    setCommittedSearchQuery(q);
  }, []);

  const handleSearchQueryChange = useCallback((q: string, isComposing: boolean) => {
    setSearchQuery(q);
    if (!q.trim()) {
      setCommittedSearchQuery('');
      setSearchResult(null);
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
        setSearchResult(null);
        return;
      }
      if (q !== committedSearchQuery.trim()) {
        setCommittedSearchQuery(q);
      }
      setSearching(true);
      try {
        const res = await mailClient.searchMessages({
          accountId: activeAccountId,
          query: q,
          includeRemote,
          limit: 30,
        });
        setSearchResult(res);
      } catch (err) {
        showToast(err instanceof Error ? err.message : '搜索失败');
      } finally {
        setSearching(false);
      }
    },
    [activeAccountId, committedSearchQuery, searchQuery, showToast]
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

  // 本地轻量状态操作（绝不删改服务器）
  const handleToggleStar = useCallback(
    async (messageId: string) => {
      const next = await mailClient.toggleLocalStar(messageId);
      setMessages((prev) =>
        prev.map((m) => (m.id === messageId ? { ...m, localStarred: next } : m))
      );
      setMessageDetail((prev) =>
        prev && prev.id === messageId ? { ...prev, localStarred: next } : prev
      );
      setSelectedSummary((prev) =>
        prev && prev.id === messageId ? { ...prev, localStarred: next } : prev
      );
    },
    []
  );

  const handleBatchStar = useCallback(
    async (msgs: MessageSummary[], starred: boolean) => {
      if (msgs.length === 0) return;
      try {
        const changedIds = new Set<string>();
        for (const m of msgs) {
          if (m.localStarred === starred) continue;
          const next = await mailClient.toggleLocalStar(m.id);
          if (next === starred) changedIds.add(m.id);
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
          changedIds.size > 0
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
      showToast(err instanceof Error ? err.message : 'AI 智能分类失败，请检查「设置 → AI 助手」');
    } finally {
      setAiTriaging(false);
    }
  }, [activeAccountId, activeView, aiTriaging, messages, refreshMessages, refreshTodayBriefing, showToast]);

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
      for (const id of messageIds) {
        await mailClient.setLocalArchived(id, true);
      }
      await refreshTodayBriefing();
      showToast(`已将 ${messageIds.length} 封折叠邮件归档（仅本地，服务器原邮件不变）`);
    },
    [refreshTodayBriefing, showToast]
  );

  const handleArchiveLocal = useCallback(
    async (messageId: string, archived: boolean) => {
      await mailClient.setLocalArchived(messageId, archived);
      if (selectedMessageId === messageId && activeView !== 'archived') {
        setSelectedMessageId(null);
        setSelectedSummary(null);
        setMessageDetail(null);
      }
      await refreshMessages();
      showToast(archived ? '已仅在本地归档（服务器原邮件保持不变）' : '已取消本地归档');
    },
    [activeView, refreshMessages, selectedMessageId, showToast]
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
        if (
          archived &&
          selectedMessageId &&
          idSet.has(selectedMessageId) &&
          activeView !== 'archived'
        ) {
          setSelectedMessageId(null);
          setSelectedSummary(null);
          setMessageDetail(null);
        }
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
    [activeView, refreshMessages, selectedMessageId, showToast]
  );

  const handleSnoozeLocal = useCallback(
    async (messageId: string) => {
      await mailClient.setLocalSnoozed(messageId, '明天上午 09:00');
      if (selectedMessageId === messageId) {
        setSelectedMessageId(null);
        setSelectedSummary(null);
        setMessageDetail(null);
      }
      await refreshMessages();
      showToast('已加入本地稍后处理（不影响服务器邮件）');
    },
    [refreshMessages, selectedMessageId, showToast]
  );

  const handleToggleRead = useCallback(
    async (messageId: string, isRead: boolean) => {
      try {
        await mailClient.setMessageRead(messageId, isRead);
      } catch (err) {
        showToast(err instanceof Error ? err.message : '已读状态同步失败（本地已更新）');
      }
      setMessages((prev) =>
        prev.map((m) => (m.id === messageId ? { ...m, isRead } : m))
      );
      setMessageDetail((prev) =>
        prev && prev.id === messageId ? { ...prev, isRead } : prev
      );
      setSelectedSummary((prev) =>
        prev && prev.id === messageId ? { ...prev, isRead } : prev
      );
    },
    [showToast]
  );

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
      if (selectedMessageId && ids.includes(selectedMessageId)) {
        setSelectedMessageId(null);
        setSelectedSummary(null);
        setMessageDetail(null);
      }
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
  }, [deleting, pendingDeleteMsgs, refreshMessages, refreshMetadata, selectedMessageId, showToast]);

  const handleBatchSetRead = useCallback(
    async (ids: string[], isRead: boolean) => {
      if (ids.length === 0) return;
      try {
        await mailClient.batchSetRead({ messageIds: ids, isRead });
        const idSet = new Set(ids);
        setMessages((prev) =>
          prev.map((m) => (idSet.has(m.id) ? { ...m, isRead } : m))
        );
        setCheckedMessageIds([]);
        await refreshMetadata();
        showToast(`已将 ${ids.length} 封邮件标为${isRead ? '已读' : '未读'}`);
      } catch (err) {
        showToast(err instanceof Error ? err.message : '批量更新已读状态失败');
      }
    },
    [refreshMetadata, showToast]
  );

  const handleMoveMessagesToFolder = useCallback(
    async (messageIds: string[], targetFolder: Folder) => {
      if (messageIds.length === 0 || movingBusy) return;
      setMovingBusy(true);
      try {
        const moved = await mailClient.moveMessages({
          messageIds,
          targetFolderId: targetFolder.id,
        });
        if (selectedMessageId && messageIds.includes(selectedMessageId)) {
          setSelectedMessageId(null);
          setSelectedSummary(null);
          setMessageDetail(null);
        }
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
    [movingBusy, refreshMessages, refreshMetadata, selectedMessageId, showToast]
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
          const email = r.email?.trim();
          const lower = email?.toLowerCase() || '';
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
      showToast('已删除草稿');
    },
    [showToast]
  );

  const handleOpenServerDraft = useCallback(
    async (messageId: string) => {
      try {
        const draft = await mailClient.openServerDraft(messageId);
        await refreshMetadata();
        setComposeCtx({ mode: 'compose', draft });
        setComposeOpen(true);
      } catch (err) {
        showToast(err instanceof Error ? err.message : '打开服务器草稿失败');
      }
    },
    [refreshMetadata, showToast]
  );

  const focusSearch = useCallback(() => {
    searchInputRef.current?.focus();
    searchInputRef.current?.select();
  }, []);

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
      }
    });
  }, [focusSearch, handleSyncAllOrActive]);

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
        // 搜索激活态下中栏展示的是搜索结果，J/K 必须在搜索结果内导航，避免选到屏幕外的旧列表邮件。
        // 非搜索态：今日聚焦视图用当前视图的可见列表导航（待你行动 → 等 TA 回复 → 噪音组），
        // 其他视图回退到 messages，避免误用旧收件箱列表打开无关邮件并标为已读。
        const isSearchNow = committedSearchQuery.trim().length > 0 && searchResult !== null;
        const navList: MessageSummary[] = isSearchNow
          ? [...searchResult.localMatches, ...searchResult.remoteMatches]
          : activeView === 'today' && todayBriefing
            ? [
                ...todayBriefing.actionMessages,
                ...todayBriefing.waitingItems.map((it) => it.message),
                ...todayBriefing.noiseGroups.flatMap((g) => g.messages),
              ]
            : messages;
        if (navList.length === 0) return;
        e.preventDefault();
        const goNext = key === 'j' || key === 'arrowdown';
        const idx = navList.findIndex((m) => m.id === selectedMessageId);
        const nextIdx =
          idx === -1
            ? 0
            : goNext
              ? Math.min(idx + 1, navList.length - 1)
              : Math.max(idx - 1, 0);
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
    focusSearch,
    folderDialog,
    handleArchiveLocal,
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
        draftCount={
          drafts.length +
          serverDrafts.filter(
            (m) => !drafts.some((d) => d.remoteId && d.remoteId === m.remoteId)
          ).length
        }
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

      {/* 中栏 + 右栏：两栏自适应邮件列表与按需阅读器 */}
      <main ref={mainRef} className="flex min-w-0 flex-1 overflow-hidden">
        <div
          ref={listPaneRef}
          style={{ width: `${listWidth}px` }}
          className={`h-full shrink-0 ${isResizingListPane ? 'pointer-events-none' : ''}`}
        >
          {activeView === 'today' && !isSearchActive ? (
            <TodayBriefingPane
              data={todayBriefing}
              accountId={activeAccountId}
              loading={briefingLoading}
              triaging={aiTriaging}
              selectedMessageId={selectedMessageId}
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
            searching={searching}
            loadingOlder={loadingOlder}
            syncHint={syncHint}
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
              setComposeCtx({
                mode: draft.replyToMessageId ? 'reply' : 'compose',
                replyToMessageId: draft.replyToMessageId,
                draft,
              });
              setComposeOpen(true);
            }}
            onOpenServerDraft={(messageId) => void handleOpenServerDraft(messageId)}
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
            account={activeAccountForDetail}
            categoryPresets={categoryPresets}
            categoryColorMap={categoryColorMap}
            loading={detailLoading}
            error={detailError}
            downloadingAttachmentId={downloadingAttachmentId}
            disableShortcuts={hasBlockingModal}
            showShortcutHints={showShortcutHints}
            onRetryFetch={() => {
              if (selectedSummary) void loadMessageDetail(selectedSummary);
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
      </main>

      {/* 账号、按需缓存与安全设置弹窗 */}
      <SettingsModal
        open={settingsOpen}
        initialSection={settingsSection}
        accounts={accounts}
        cacheStats={cacheStats}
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
          if (activeAccountId === accId) {
            setActiveAccountId('all');
          }
          setSelectedMessageId(null);
          setSelectedSummary(null);
          setMessageDetail(null);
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
            setSelectedMessageId(null);
            setSelectedSummary(null);
            setMessageDetail(null);
            void refreshMessages({ accountId: 'all', folderId: null, view: 'inbox' });
          } else {
            if (updated.paused && selectedSummary?.accountId === updated.id) {
              setSelectedMessageId(null);
              setSelectedSummary(null);
              setMessageDetail(null);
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
