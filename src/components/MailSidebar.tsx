import React, { useEffect, useMemo, useRef, useState } from 'react';
import {
  Archive,
  ChevronDown,
  ChevronRight,
  Clock,
  FileEdit,
  Folder as FolderIcon,
  FolderPlus,
  HardDrive,
  Inbox,
  Layers,
  Loader2,
  MailCheck,
  MailOpen,
  Pause,
  Pencil,
  PenSquare,
  Play,
  Plus,
  RefreshCw,
  Search,
  Send,
  Settings2,
  ShieldCheck,
  Sparkles,
  Star,
  Trash2,
  X,
} from 'lucide-react';
import {
  Account,
  CacheStats,
  Folder,
  formatBytes,
  MAIL_DRAG_MIME,
  MailDragPayload,
} from '../services/mailClient';
import { ShortcutHint } from './ShortcutHint';
import { ContextMenu, ContextMenuItem } from './ContextMenu';
import { closeAllFloatingLayers } from './FloatingLayer';
import {
  accountStatusBadge,
  computeInboxUnreadBadge,
  folderOwnUnreadBadge,
  folderTreeContainsId,
  splitFolderRoots,
} from '../services/progressiveDisclosure';

export type SidebarView =
  | 'today'
  | 'inbox'
  | 'unread'
  | 'starred'
  | 'drafts'
  | 'snoozed'
  | 'archived'
  | 'folder';

export type SettingsSection = 'accounts' | 'appearance' | 'cache' | 'safety' | 'ai-roadmap' | 'mcp' | 'updates';

interface MailSidebarProps {
  activeView: SidebarView;
  activeAccountId: string;
  activeFolderId: string | null;
  accounts: Account[];
  folders: Folder[];
  draftCount: number;
  cacheStats: CacheStats;
  syncing: boolean;
  searchInputRef: React.RefObject<HTMLInputElement | null>;
  searchQuery: string;
  searching: boolean;
  showShortcutHints: boolean;
  onSelectView: (view: SidebarView) => void;
  onSelectAccount: (accountId: string) => void;
  onSelectFolder: (accountId: string, folderId: string) => void;
  onSyncNow: () => void;
  onSearchQueryChange: (q: string, isComposing: boolean) => void;
  onRunSearch: (includeRemote: boolean) => void;
  onClearSearch: () => void;
  onOpenCompose: () => void;
  onOpenSettings: (section?: SettingsSection) => void;
  onRequestCreateFolder: (accountId: string, parentFolder?: Folder) => void;
  onRequestRenameFolder: (folder: Folder) => void;
  onRequestDeleteFolder: (folder: Folder) => void;
  onDropMessagesToFolder: (payload: MailDragPayload, targetFolder: Folder) => void;
  onSyncFolder?: (accountId: string, folderId: string) => void;
  onMarkFolderRead?: (folder: Folder) => void;
  onSyncAccount?: (accountId: string) => void;
  onToggleAccountPaused?: (account: Account) => void;
}

interface FolderTreeNode {
  folder: Folder;
  children: FolderTreeNode[];
}

function getFolderIcon(folderType: string) {
  switch (folderType) {
    case 'inbox':
      return <Inbox className="h-3.5 w-3.5" />;
    case 'sent':
      return <Send className="h-3.5 w-3.5" />;
    case 'drafts':
      return <FileEdit className="h-3.5 w-3.5" />;
    case 'archive':
      return <Archive className="h-3.5 w-3.5" />;
    case 'deleted':
      return <Trash2 className="h-3.5 w-3.5" />;
    default:
      return <FolderIcon className="h-3.5 w-3.5" />;
  }
}

function buildFolderTree(flatFolders: Folder[]): FolderTreeNode[] {
  const byRemoteId = new Map<string, FolderTreeNode>();
  for (const folder of flatFolders) {
    byRemoteId.set(folder.remoteId, { folder, children: [] });
  }

  const roots: FolderTreeNode[] = [];
  for (const folder of flatFolders) {
    const node = byRemoteId.get(folder.remoteId)!;
    const parent = folder.parentRemoteId ? byRemoteId.get(folder.parentRemoteId) : undefined;
    if (parent && parent !== node) {
      parent.children.push(node);
    } else {
      roots.push(node);
    }
  }
  return roots;
}

export const MailSidebar: React.FC<MailSidebarProps> = ({
  activeView,
  activeAccountId,
  activeFolderId,
  accounts,
  folders,
  draftCount,
  cacheStats,
  syncing,
  searchInputRef,
  searchQuery,
  searching,
  showShortcutHints,
  onSelectView,
  onSelectAccount,
  onSelectFolder,
  onSyncNow,
  onSearchQueryChange,
  onRunSearch,
  onClearSearch,
  onOpenCompose,
  onOpenSettings,
  onRequestCreateFolder,
  onRequestRenameFolder,
  onRequestDeleteFolder,
  onDropMessagesToFolder,
  onSyncFolder,
  onMarkFolderRead,
  onSyncAccount,
  onToggleAccountPaused,
}) => {
  const [collapsedMap, setCollapsedMap] = useState<Record<string, boolean>>({});
  const [customFoldersExpanded, setCustomFoldersExpanded] = useState(false);
  const [dragOverFolderId, setDragOverFolderId] = useState<string | null>(null);
  const composingRef = useRef(false);
  const [folderMenu, setFolderMenu] = useState<{
    x: number;
    y: number;
    folder: Folder;
  } | null>(null);
  const [accountMenu, setAccountMenu] = useState<{
    x: number;
    y: number;
    account: Account;
  } | null>(null);

  const inboxUnreadCount = useMemo(
    () => computeInboxUnreadBadge(accounts, folders, activeAccountId),
    [accounts, folders, activeAccountId]
  );

  const navItems: {
    id: Exclude<SidebarView, 'folder'>;
    label: string;
    icon: React.ReactNode;
    shortcut: string;
    badge?: number;
  }[] = [
    { id: 'today', label: '今日聚焦', icon: <Sparkles className="h-[15px] w-[15px] text-indigo-500" />, shortcut: '⌘1' },
    {
      id: 'inbox',
      label: '收件箱',
      icon: <Inbox className="h-[15px] w-[15px]" />,
      shortcut: '⌘2',
      badge: inboxUnreadCount > 0 ? inboxUnreadCount : undefined,
    },
    { id: 'unread', label: '未读邮件', icon: <MailOpen className="h-[15px] w-[15px]" />, shortcut: '⌘3' },
    { id: 'starred', label: '星标邮件', icon: <Star className="h-[15px] w-[15px]" />, shortcut: '⌘4' },
    {
      id: 'drafts',
      label: '草稿箱',
      icon: <FileEdit className="h-[15px] w-[15px]" />,
      shortcut: '⌘5',
      badge: draftCount > 0 ? draftCount : undefined,
    },
    { id: 'snoozed', label: '稍后处理', icon: <Clock className="h-[15px] w-[15px]" />, shortcut: '⌘6' },
    { id: 'archived', label: '本地归档', icon: <Archive className="h-[15px] w-[15px]" />, shortcut: '⌘7' },
  ];

  const activeAccounts = accounts.filter((a) => !a.paused);
  const selectedAccountObj = accounts.find((a) => a.id === activeAccountId);
  const folderOwnerAccountId =
    activeAccountId !== 'all'
      ? selectedAccountObj?.paused
        ? null
        : activeAccountId
      : activeAccounts.length === 1
        ? activeAccounts[0].id
        : null;

  const scopedFolders = useMemo(() => {
    if (!folderOwnerAccountId) return [];
    return folders.filter((f) => f.accountId === folderOwnerAccountId);
  }, [folderOwnerAccountId, folders]);

  const folderTree = useMemo(() => buildFolderTree(scopedFolders), [scopedFolders]);
  const { system: systemFolderRoots, custom: customFolderRoots } = useMemo(
    () => splitFolderRoots(folderTree),
    [folderTree]
  );
  const activeInCustomFolders = useMemo(
    () =>
      activeView === 'folder' &&
      folderTreeContainsId(customFolderRoots, activeFolderId),
    [activeView, customFolderRoots, activeFolderId]
  );

  // 切换账号时「更多文件夹」恢复默认折叠；选中自定义文件夹（或其子孙节点）时自动展开
  useEffect(() => {
    setCustomFoldersExpanded(false);
  }, [folderOwnerAccountId]);
  useEffect(() => {
    if (activeInCustomFolders) setCustomFoldersExpanded(true);
  }, [activeInCustomFolders, activeFolderId]);

  const toggleExpand = (folderId: string, defaultExpanded: boolean) => {
    setCollapsedMap((prev) => {
      const currentExpanded = prev[folderId] !== undefined ? !prev[folderId] : defaultExpanded;
      return { ...prev, [folderId]: currentExpanded };
    });
  };

  const handleDragOver = (e: React.DragEvent, folder: Folder) => {
    if (
      e.dataTransfer.types.includes(MAIL_DRAG_MIME) ||
      e.dataTransfer.types.includes('text/plain')
    ) {
      e.preventDefault();
      e.dataTransfer.dropEffect = 'move';
      if (dragOverFolderId !== folder.id) {
        setDragOverFolderId(folder.id);
      }
    }
  };

  const handleDrop = (e: React.DragEvent, folder: Folder) => {
    e.preventDefault();
    setDragOverFolderId(null);
    const raw =
      e.dataTransfer.getData(MAIL_DRAG_MIME) || e.dataTransfer.getData('text/plain');
    if (!raw) return;
    try {
      const payload = JSON.parse(raw) as MailDragPayload;
      if (payload && Array.isArray(payload.messageIds) && payload.messageIds.length > 0) {
        onDropMessagesToFolder(payload, folder);
      }
    } catch {
      // 忽略非邮件拖拽载荷
    }
  };

  const renderFolderNode = (node: FolderTreeNode, depth: number): React.ReactNode => {
    const { folder, children } = node;
    const hasChildren = children.length > 0;
    const defaultExpanded = folder.folderType === 'inbox' || depth > 0;
    const isExpanded =
      collapsedMap[folder.id] !== undefined ? !collapsedMap[folder.id] : defaultExpanded;
    const active = activeView === 'folder' && activeFolderId === folder.id;
    const isDragOver = dragOverFolderId === folder.id;

    return (
      <div key={folder.id}>
        <div
          style={{ paddingLeft: `${depth * 14 + 4}px` }}
          onDragOver={(e) => handleDragOver(e, folder)}
          onDragLeave={() => {
            if (dragOverFolderId === folder.id) setDragOverFolderId(null);
          }}
          onDrop={(e) => handleDrop(e, folder)}
          onContextMenu={(e) => {
            e.preventDefault();
            e.stopPropagation();
            closeAllFloatingLayers();
            setAccountMenu(null);
            setFolderMenu({ x: e.clientX, y: e.clientY, folder });
          }}
          className={`group flex w-full items-center justify-between gap-1 rounded-xl pr-1.5 py-1 text-[12.5px] transition ${
            isDragOver
              ? 'bg-blue-500/15 font-medium text-blue-700 ring-1 ring-blue-500/50'
              : active
                ? 'bg-white/90 font-medium text-zinc-900 shadow-xs'
                : 'text-zinc-600 hover:bg-black/[0.04] hover:text-zinc-900'
          }`}
        >
          <div className="flex min-w-0 flex-1 items-center gap-1">
            {hasChildren ? (
              <button
                type="button"
                onClick={(e) => {
                  e.stopPropagation();
                  toggleExpand(folder.id, defaultExpanded);
                }}
                title={isExpanded ? '折叠子文件夹' : '展开子文件夹'}
                className="flex h-4 w-4 shrink-0 items-center justify-center rounded text-zinc-400 hover:bg-black/[0.06] hover:text-zinc-700"
              >
                {isExpanded ? (
                  <ChevronDown className="h-3 w-3" />
                ) : (
                  <ChevronRight className="h-3 w-3" />
                )}
              </button>
            ) : (
              <span className="h-4 w-4 shrink-0" />
            )}

            <button
              type="button"
              onClick={() => onSelectFolder(folder.accountId, folder.id)}
              className="flex min-w-0 flex-1 items-center gap-2 py-0.5 text-left"
            >
              <span className={active || isDragOver ? 'text-blue-600' : 'text-zinc-400'}>
                {getFolderIcon(folder.folderType)}
              </span>
              <span className="truncate">{folder.displayName}</span>
            </button>
          </div>

          <div className="relative flex h-5 shrink-0 items-center justify-end">
            {folderOwnUnreadBadge(folder) !== undefined && (
              <span className="rounded-full bg-blue-500/10 px-1.5 py-0.5 text-[10.5px] font-medium tabular-nums text-blue-700 transition-opacity group-hover:opacity-0 group-has-[.folder-add-btn:focus-visible]:opacity-0">
                {folderOwnUnreadBadge(folder)}
              </span>
            )}
            <button
              type="button"
              onClick={(e) => {
                e.stopPropagation();
                onRequestCreateFolder(folder.accountId, folder);
              }}
              title={`在「${folder.displayName}」下新建子文件夹`}
              className="folder-add-btn pointer-events-none absolute right-0 flex h-5 w-5 items-center justify-center rounded text-zinc-400 opacity-0 transition-opacity group-hover:pointer-events-auto group-hover:opacity-100 focus-visible:pointer-events-auto focus-visible:opacity-100 focus-visible:outline-none focus-visible:ring-1 focus-visible:ring-blue-500/50 hover:bg-black/[0.06] hover:text-zinc-800"
            >
              <Plus className="h-3 w-3" />
            </button>
          </div>
        </div>

        {hasChildren && isExpanded && (
          <div className="mt-0.5 space-y-0.5">
            {children.map((child) => renderFolderNode(child, depth + 1))}
          </div>
        )}
      </div>
    );
  };

  const totalCacheBytes = cacheStats.bodyCacheBytes + cacheStats.attachmentCacheBytes;
  const allReadOnly =
    activeAccounts.length > 0 && activeAccounts.every((a) => a.readOnlyMode);

  const folderMenuItems: ContextMenuItem[] = (() => {
    if (!folderMenu) return [];
    const target = folderMenu.folder;
    const ownerAccount = accounts.find((a) => a.id === target.accountId);
    const ownerPaused = ownerAccount?.paused ?? false;
    const readOnly = ownerAccount?.readOnlyMode ?? false;
    // 只读保护模式 / 暂停账号下禁用服务器写操作；暂停账号下额外禁用同步（只读同步仍允许）
    const folderMutationBlocked = !ownerAccount || ownerPaused || readOnly;
    const items: ContextMenuItem[] = [
      {
        id: 'create-subfolder',
        label: '新建子文件夹…',
        icon: <FolderPlus className="h-3.5 w-3.5" />,
        disabled: folderMutationBlocked,
        onSelect: () => onRequestCreateFolder(target.accountId, target),
      },
    ];
    if (target.folderType === 'custom') {
      items.push(
        {
          id: 'rename-folder',
          label: '重命名…',
          icon: <Pencil className="h-3.5 w-3.5" />,
          disabled: folderMutationBlocked,
          onSelect: () => onRequestRenameFolder(target),
        },
        {
          id: 'delete-folder',
          label: '删除文件夹…',
          icon: <Trash2 className="h-3.5 w-3.5" />,
          danger: true,
          disabled: folderMutationBlocked,
          onSelect: () => onRequestDeleteFolder(target),
        }
      );
    }
    items.push(
      { id: 'folder-sep', separator: true },
      {
        id: 'mark-folder-read',
        label: '标为全部已读',
        icon: <MailCheck className="h-3.5 w-3.5" />,
        disabled:
          target.unreadCount <= 0 || !onMarkFolderRead || folderMutationBlocked,
        onSelect: () => onMarkFolderRead?.(target),
      },
      {
        id: 'sync-folder',
        label: '同步此文件夹',
        icon: <RefreshCw className="h-3.5 w-3.5" />,
        disabled: !onSyncFolder || ownerPaused,
        onSelect: () => onSyncFolder?.(target.accountId, target.id),
      }
    );
    return items;
  })();

  const accountMenuItems: ContextMenuItem[] = (() => {
    if (!accountMenu) return [];
    const target = accountMenu.account;
    return [
      {
        id: 'sync-account',
        label: '立即同步该账号',
        icon: <RefreshCw className="h-3.5 w-3.5" />,
        disabled: target.paused || syncing || !onSyncAccount,
        onSelect: () => onSyncAccount?.(target.id),
      },
      {
        id: 'toggle-pause',
        label: target.paused ? '恢复账号' : '暂停账号',
        icon: target.paused ? (
          <Play className="h-3.5 w-3.5" />
        ) : (
          <Pause className="h-3.5 w-3.5" />
        ),
        disabled: !onToggleAccountPaused,
        onSelect: () => onToggleAccountPaused?.(target),
      },
      { id: 'account-sep', separator: true },
      {
        id: 'account-settings',
        label: '打开账号设置',
        icon: <Settings2 className="h-3.5 w-3.5" />,
        onSelect: () => onOpenSettings('accounts'),
      },
    ];
  })();

  return (
    <aside className="glass-sidebar flex h-full w-[248px] shrink-0 flex-col border-r border-black/[0.06] select-none">
      {/* 顶部原生标题栏对齐区：自动避让 macOS 红黄绿交通灯，支持原生拖动 */}
      <div className="native-titlebar-sidebar app-drag-region flex shrink-0 items-center justify-end gap-1 pr-3">
        <div className="app-no-drag flex items-center gap-0.5">
          <button
            onClick={onSyncNow}
            disabled={syncing || accounts.length === 0}
            title="同步邮件"
            className="relative flex h-7 w-7 items-center justify-center rounded-lg text-zinc-500 transition hover:bg-black/[0.06] hover:text-zinc-900 disabled:opacity-40"
          >
            <RefreshCw className={`h-[14px] w-[14px] ${syncing ? 'animate-spin text-blue-600' : ''}`} />
            <ShortcutHint keys="⌘⇧R" visible={showShortcutHints} placement="bottom-corner" />
          </button>
          <button
            onClick={onOpenCompose}
            title="撰写新邮件"
            className="relative flex h-7 w-7 items-center justify-center rounded-lg text-zinc-500 transition hover:bg-black/[0.06] hover:text-zinc-900"
          >
            <PenSquare className="h-[14px] w-[14px]" />
            <ShortcutHint keys="C" visible={showShortcutHints} placement="bottom-corner" />
          </button>
          <button
            onClick={() => onOpenSettings('accounts')}
            title="账号、发件人与缓存设置"
            className="relative flex h-7 w-7 items-center justify-center rounded-lg text-zinc-500 transition hover:bg-black/[0.06] hover:text-zinc-900"
          >
            <Settings2 className="h-[14px] w-[14px]" />
            <ShortcutHint keys="⌘," visible={showShortcutHints} placement="bottom-corner" />
          </button>
        </div>
      </div>

      <div className="min-h-0 flex-1 overflow-y-auto px-3 pb-3">
        {/* 唯一全局搜索输入框（任意视图可用，完整兼容中文输入法 IME 组合态） */}
        <form
          onSubmit={(e) => {
            e.preventDefault();
            if (composingRef.current) return;
            onRunSearch(true);
          }}
          className="relative mb-3.5 flex w-full items-center gap-1.5 rounded-xl border border-black/[0.07] bg-white/80 px-2.5 py-1.5 shadow-[0_1px_2px_rgba(0,0,0,0.03)] transition focus-within:border-blue-500/40 focus-within:bg-white focus-within:shadow-[0_0_0_3px_rgba(59,130,246,0.08)]"
        >
          <Search className="h-3.5 w-3.5 shrink-0 text-zinc-400" />
          <input
            ref={searchInputRef}
            type="text"
            value={searchQuery}
            autoComplete="off"
            autoCorrect="off"
            autoCapitalize="off"
            spellCheck={false}
            onCompositionStart={() => {
              composingRef.current = true;
            }}
            onCompositionEnd={(e) => {
              composingRef.current = false;
              onSearchQueryChange(e.currentTarget.value, false);
            }}
            onChange={(e) => {
              const nativeComposing = Boolean(
                (e.nativeEvent as InputEvent | undefined)?.isComposing
              );
              onSearchQueryChange(e.target.value, composingRef.current || nativeComposing);
            }}
            onKeyDown={(e) => {
              if (composingRef.current || e.nativeEvent.isComposing || e.keyCode === 229) {
                return;
              }
              if (e.key === 'Escape') {
                e.preventDefault();
                e.stopPropagation();
                e.nativeEvent.stopPropagation();
                if (searchQuery) {
                  onClearSearch();
                } else {
                  e.currentTarget.blur();
                }
              }
            }}
            placeholder="搜索本地与历史邮件…"
            className="min-w-0 flex-1 bg-transparent text-[12.5px] text-zinc-900 placeholder:text-zinc-400 focus:outline-none select-text"
          />
          {searching && <Loader2 className="h-3.5 w-3.5 shrink-0 animate-spin text-blue-500" />}
          {searchQuery && !searching && (
            <button
              type="button"
              onClick={onClearSearch}
              title="清除搜索"
              className="rounded p-0.5 text-zinc-400 transition hover:bg-black/[0.06] hover:text-zinc-700"
            >
              <X className="h-3.5 w-3.5" />
            </button>
          )}
          <ShortcutHint keys="⌘K" visible={showShortcutHints} placement="inline-right" />
        </form>

        {/* 基础邮箱视图 */}
        <div className="mb-1 px-2 text-[11px] font-medium tracking-wide text-zinc-400">
          邮件视图
        </div>
        <nav className="mb-4 space-y-0.5">
          {navItems.map((item) => {
            const active = activeView === item.id;
            return (
              <button
                key={item.id}
                onClick={() => onSelectView(item.id)}
                className={`relative flex min-h-[32px] w-full items-center justify-between rounded-xl px-2.5 py-1.5 text-[13px] transition ${
                  active
                    ? 'bg-white/90 font-medium text-zinc-900 shadow-[0_1px_3px_rgba(15,23,42,0.07)]'
                    : 'text-zinc-600 hover:bg-black/[0.04] hover:text-zinc-900'
                }`}
              >
                <span className="flex items-center gap-2.5">
                  <span className={active ? 'text-blue-600' : 'text-zinc-400'}>
                    {item.icon}
                  </span>
                  <span>{item.label}</span>
                </span>
                <span className="inline-flex h-5 shrink-0 items-center justify-end">
                  {item.badge !== undefined && (
                    <span
                      className={`inline-flex h-5 items-center justify-center rounded-full bg-zinc-900/[0.06] px-1.5 text-[11px] leading-none font-medium tabular-nums text-zinc-600 transition-opacity duration-150 ${
                        showShortcutHints ? 'opacity-0' : 'opacity-100'
                      }`}
                    >
                      {item.badge}
                    </span>
                  )}
                </span>
                <ShortcutHint keys={item.shortcut} visible={showShortcutHints} placement="inline-right" />
              </button>
            );
          })}
        </nav>

        {/* 邮箱账号列表 */}
        <div className="mb-1 flex items-center justify-between px-2">
          <span className="text-[11px] font-medium tracking-wide text-zinc-400">
            邮箱账号 ({accounts.length})
          </span>
          <button
            onClick={() => onOpenSettings('accounts')}
            title="添加邮箱账号"
            className="flex h-4 w-4 items-center justify-center rounded text-zinc-400 hover:bg-black/[0.06] hover:text-zinc-800"
          >
            <Plus className="h-3 w-3" />
          </button>
        </div>

        <div className="mb-4 space-y-0.5">
          {activeAccounts.length > 1 && (
            <button
              onClick={() => onSelectAccount('all')}
              className={`flex w-full items-center gap-2 rounded-xl px-2.5 py-1.5 text-[12.5px] transition ${
                activeAccountId === 'all' && activeView !== 'folder'
                  ? 'bg-white/85 font-medium text-zinc-900 shadow-xs'
                  : 'text-zinc-600 hover:bg-black/[0.04]'
              }`}
            >
              <Layers className="h-3.5 w-3.5 text-zinc-400" />
              <span>全部账号聚合</span>
            </button>
          )}

          {accounts.length === 0 ? (
            <button
              onClick={() => onOpenSettings('accounts')}
              className="mt-1 flex w-full items-center justify-center gap-1.5 rounded-xl border border-dashed border-zinc-300/90 bg-white/50 px-2.5 py-2.5 text-[12px] font-medium text-zinc-600 transition hover:border-blue-400 hover:bg-white hover:text-blue-600"
            >
              <Plus className="h-3.5 w-3.5" />
              <span>接入邮箱账号</span>
            </button>
          ) : (
            accounts.map((acc) => {
              const selected = activeAccountId === acc.id;
              const badge = accountStatusBadge(acc);
              const providerLabel =
                acc.provider === 'imap'
                  ? 'IMAP'
                  : acc.provider === 'exchange-graph'
                    ? 'Graph'
                    : acc.provider === 'exchange-eas'
                      ? 'EAS'
                      : 'EWS';
              return (
                <button
                  key={acc.id}
                  onClick={() =>
                    acc.paused ? onOpenSettings('accounts') : onSelectAccount(acc.id)
                  }
                  onContextMenu={(e) => {
                    e.preventDefault();
                    e.stopPropagation();
                    closeAllFloatingLayers();
                    setFolderMenu(null);
                    setAccountMenu({ x: e.clientX, y: e.clientY, account: acc });
                  }}
                  title={
                    acc.paused
                      ? `${acc.email} · 已暂停使用，点击前往设置恢复`
                      : acc.easFallbackEndpoint
                        ? `${acc.email} · 双通道已启用（内网 EWS / 外网免 VPN EAS），当前走 ${
                            acc.activeTransport === 'eas' ? 'EAS 免 VPN' : 'EWS 内网'
                          }`
                        : `${acc.email} · ${providerLabel} · 最近 ${acc.syncWindowDays} 天按需同步`
                  }
                  className={`flex w-full items-center justify-between gap-2 rounded-xl px-2.5 py-1.5 text-left text-[12.5px] transition ${
                    acc.paused
                      ? 'text-zinc-400 opacity-75 hover:bg-black/[0.03] hover:text-zinc-600'
                      : selected
                        ? 'bg-white/90 font-medium text-zinc-900 shadow-xs'
                        : 'text-zinc-600 hover:bg-black/[0.04]'
                  }`}
                >
                  <span className="flex min-w-0 items-center gap-2">
                    <span
                      className={`h-2 w-2 shrink-0 rounded-full ${
                        acc.paused
                          ? 'bg-zinc-300'
                          : acc.syncStatus === 'error'
                            ? 'bg-rose-500'
                            : acc.easFallbackEndpoint && acc.activeTransport === 'eas'
                              ? 'bg-teal-500'
                              : acc.colorDot
                      }`}
                    />
                    <span className="truncate">{acc.label}</span>
                  </span>
                  {badge && (
                    <span
                      className={`shrink-0 rounded px-1.5 py-0.5 text-[9.5px] font-medium ${
                        badge.tone === 'paused'
                          ? 'bg-zinc-500/12 text-zinc-500'
                          : badge.tone === 'error'
                            ? 'bg-rose-500/12 text-rose-700'
                            : 'bg-teal-500/12 text-teal-700'
                      }`}
                    >
                      {badge.label}
                    </span>
                  )}
                </button>
              );
            })
          )}
        </div>

        {/* L0 多级文件夹树（支持拖拽落点、新建子目录与右键菜单） */}
        {folderOwnerAccountId && folderTree.length > 0 && (
          <div>
            <div className="mb-1 flex items-center justify-between px-2">
              <span className="text-[11px] font-medium tracking-wide text-zinc-400">
                服务器文件夹
              </span>
              <button
                type="button"
                onClick={() => onRequestCreateFolder(folderOwnerAccountId)}
                title="在当前账号下新建文件夹"
                className="flex h-4 w-4 items-center justify-center rounded text-zinc-400 hover:bg-black/[0.06] hover:text-zinc-800"
              >
                <FolderPlus className="h-3 w-3" />
              </button>
            </div>
            <div className="space-y-0.5">
              {systemFolderRoots.map((node) => renderFolderNode(node, 0))}
              {customFolderRoots.length > 0 && (
                <>
                  <button
                    type="button"
                    aria-expanded={customFoldersExpanded}
                    aria-controls="sidebar-custom-folders"
                    onClick={() => setCustomFoldersExpanded((v) => !v)}
                    title={
                      customFoldersExpanded ? '收起自定义文件夹' : '展开自定义文件夹'
                    }
                    className="flex w-full items-center gap-1.5 rounded-xl px-1.5 py-1 text-left text-[12px] font-medium text-zinc-500 transition hover:bg-black/[0.04] hover:text-zinc-800"
                  >
                    {customFoldersExpanded ? (
                      <ChevronDown className="h-3 w-3 shrink-0 text-zinc-400" />
                    ) : (
                      <ChevronRight className="h-3 w-3 shrink-0 text-zinc-400" />
                    )}
                    <FolderIcon className="h-3.5 w-3.5 shrink-0 text-zinc-400" />
                    <span className="truncate">
                      更多文件夹 ({customFolderRoots.length})
                    </span>
                  </button>
                  {customFoldersExpanded && (
                    <div id="sidebar-custom-folders" className="space-y-0.5">
                      {customFolderRoots.map((node) => renderFolderNode(node, 0))}
                    </div>
                  )}
                </>
              )}
            </div>
          </div>
        )}
      </div>

      {/* 底部安全策略与本地按需缓存状态 */}
      <div className="space-y-1.5 border-t border-black/[0.05] p-3">
        <button
          onClick={() => onOpenSettings('safety')}
          className={`flex w-full items-center justify-between rounded-xl border px-2.5 py-1.5 text-[11px] transition ${
            allReadOnly
              ? 'border-emerald-500/20 bg-emerald-50/70 text-emerald-800 hover:bg-emerald-50'
              : 'border-blue-500/20 bg-blue-50/60 text-blue-800 hover:bg-blue-50'
          }`}
        >
          <span className="flex items-center gap-1.5 font-medium">
            <ShieldCheck
              className={`h-3.5 w-3.5 ${
                allReadOnly ? 'text-emerald-600' : 'text-blue-600'
              }`}
            />
            <span>{allReadOnly ? '只读保护已锁' : '写操作已放开'}</span>
          </span>
          <span className="text-[10px] opacity-80">
            {allReadOnly ? '零删改' : '软删保护'}
          </span>
        </button>

        <button
          onClick={() => onOpenSettings('cache')}
          className="flex w-full items-center justify-between rounded-xl border border-black/[0.05] bg-white/70 px-2.5 py-1.5 text-[11px] text-zinc-600 transition hover:bg-white"
        >
          <span className="flex items-center gap-1.5 font-medium">
            <HardDrive className="h-3 w-3 text-zinc-400" />
            <span>按需缓存</span>
          </span>
          <span className="text-[10.5px] tabular-nums text-zinc-500">
            {formatBytes(totalCacheBytes)}
          </span>
        </button>
      </div>

      {/* 文件夹统一右键菜单（Portal 顶层渲染，脱离玻璃侧栏层叠上下文） */}
      <ContextMenu
        position={folderMenu ? { x: folderMenu.x, y: folderMenu.y } : null}
        onClose={() => setFolderMenu(null)}
        items={folderMenuItems}
        ariaLabel="文件夹操作"
      />
      {/* 邮箱账号统一右键菜单 */}
      <ContextMenu
        position={accountMenu ? { x: accountMenu.x, y: accountMenu.y } : null}
        onClose={() => setAccountMenu(null)}
        items={accountMenuItems}
        ariaLabel="账号操作"
      />
    </aside>
  );
};
