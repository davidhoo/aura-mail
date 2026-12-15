import React from 'react';
import {
  Archive,
  Clock,
  Cpu,
  Inbox,
  Layers,
  Lock,
  MessageSquareReply,
  PenSquare,
  Plug,
  Plus,
  Search,
  SendHorizonal,
  Settings2,
  Sparkles,
} from 'lucide-react';
import {
  AIProviderConfig,
  MailAccount,
  MCPConfig,
  NavView,
  PrivacyGuardrails,
} from '../types';

interface SidebarProps {
  activeView: NavView;
  onSelectView: (view: NavView) => void;
  accounts: MailAccount[];
  activeAccountId: string; // 'all' 或具体 account.id
  onSelectAccount: (accountId: string) => void;
  counts: {
    todayAction: number;
    inboxAll: number;
    needsReply: number;
    waitingOn: number;
    snoozed: number;
    archived: number;
  };
  providers: AIProviderConfig[];
  privacy: PrivacyGuardrails;
  mcpConfig: MCPConfig;
  onOpenCommandBar: () => void;
  onOpenSettings: (initialTab?: 'providers' | 'routing' | 'privacy' | 'behavior' | 'accounts' | 'mcp') => void;
  onOpenCompose: () => void;
}

export const Sidebar: React.FC<SidebarProps> = ({
  activeView,
  onSelectView,
  accounts,
  activeAccountId,
  onSelectAccount,
  counts,
  providers,
  privacy,
  mcpConfig,
  onOpenCommandBar,
  onOpenSettings,
  onOpenCompose,
}) => {
  const decisionProvider = providers.find((p) => p.type === 'decision-model');
  const connectedCount = providers.filter((p) => p.status === 'connected' && p.enabled).length;

  const mainNavItems: {
    id: NavView;
    label: string;
    icon: React.ReactNode;
    count?: number;
    badgeTone?: 'blue' | 'amber' | 'rose' | 'neutral';
  }[] = [
    {
      id: 'today',
      label: '今日聚焦',
      icon: <Sparkles className="h-[15px] w-[15px]" />,
      count: counts.todayAction,
      badgeTone: 'blue',
    },
    {
      id: 'inbox',
      label: '全部收件箱',
      icon: <Inbox className="h-[15px] w-[15px]" />,
      count: counts.inboxAll,
      badgeTone: 'neutral',
    },
  ];

  const trackingNavItems: {
    id: NavView;
    label: string;
    icon: React.ReactNode;
    count?: number;
    badgeTone?: 'blue' | 'amber' | 'rose' | 'neutral';
  }[] = [
    {
      id: 'needs-reply',
      label: '待我回复',
      icon: <MessageSquareReply className="h-[15px] w-[15px]" />,
      count: counts.needsReply,
      badgeTone: 'amber',
    },
    {
      id: 'waiting-on',
      label: '等 TA 回复',
      icon: <SendHorizonal className="h-[15px] w-[15px]" />,
      count: counts.waitingOn,
      badgeTone: 'rose',
    },
    {
      id: 'snoozed',
      label: '稍后处理',
      icon: <Clock className="h-[15px] w-[15px]" />,
      count: counts.snoozed,
      badgeTone: 'neutral',
    },
    {
      id: 'archived',
      label: '已归档',
      icon: <Archive className="h-[15px] w-[15px]" />,
      count: counts.archived,
      badgeTone: 'neutral',
    },
  ];

  const renderBadge = (count?: number, tone: 'blue' | 'amber' | 'rose' | 'neutral' = 'neutral') => {
    if (!count || count <= 0) return null;
    const toneClass = {
      blue: 'bg-blue-500/12 text-blue-700',
      amber: 'bg-amber-500/15 text-amber-700',
      rose: 'bg-rose-500/12 text-rose-700',
      neutral: 'bg-zinc-900/[0.06] text-zinc-600',
    }[tone];
    return (
      <span
        className={`rounded-full px-1.5 py-0.5 text-[11px] font-medium tabular-nums ${toneClass}`}
      >
        {count}
      </span>
    );
  };

  return (
    <aside className="glass-sidebar flex h-full w-[236px] shrink-0 flex-col justify-between border-r border-black/[0.06] px-3 py-3 select-none">
      <div className="min-h-0 flex-1 overflow-y-auto pr-0.5">
        {/* 顶部操作 */}
        <div className="mb-3 flex items-center justify-end px-1.5">
          <div className="flex items-center gap-1">
            <button
              onClick={onOpenCompose}
              title="撰写新邮件 (C)"
              className="flex h-7 w-7 items-center justify-center rounded-lg text-zinc-600 transition hover:bg-black/[0.06] hover:text-zinc-900"
            >
              <PenSquare className="h-[15px] w-[15px]" />
            </button>
            <button
              onClick={() => onOpenSettings('providers')}
              title="AI 引擎、账号与 MCP 设置 (⌘,)"
              className="flex h-7 w-7 items-center justify-center rounded-lg text-zinc-600 transition hover:bg-black/[0.06] hover:text-zinc-900"
            >
              <Settings2 className="h-[15px] w-[15px]" />
            </button>
          </div>
        </div>

        {/* ⌘K 全局 AI 指令栏入口 */}
        <button
          onClick={onOpenCommandBar}
          className="group mb-4 flex w-full items-center justify-between rounded-xl border border-black/[0.06] bg-white/65 px-2.5 py-1.5 text-left text-[12.5px] text-zinc-500 shadow-[0_1px_2px_rgba(0,0,0,0.03)] transition hover:border-blue-500/25 hover:bg-white/90 hover:text-zinc-700"
        >
          <span className="flex items-center gap-2">
            <Search className="h-3.5 w-3.5 text-zinc-400 transition group-hover:text-blue-500" />
            <span>搜索或问 AI...</span>
          </span>
          <kbd className="rounded-md bg-black/[0.05] px-1.5 py-0.5 text-[10px] font-medium text-zinc-500">
            ⌘K
          </kbd>
        </button>

        {/* 主视图切换 */}
        <div className="mb-1 px-2 text-[11px] font-medium tracking-wide text-zinc-400">
          工作台
        </div>
        <nav className="mb-4 space-y-0.5">
          {mainNavItems.map((item) => {
            const active = activeView === item.id;
            return (
              <button
                key={item.id}
                onClick={() => onSelectView(item.id)}
                className={`flex w-full items-center justify-between rounded-xl px-2.5 py-2 text-[13.5px] transition ${
                  active
                    ? 'bg-white/90 font-medium text-zinc-900 shadow-[0_1px_3px_rgba(15,23,42,0.07),inset_0_1px_0_rgba(255,255,255,0.9)]'
                    : 'text-zinc-600 hover:bg-black/[0.04] hover:text-zinc-900'
                }`}
              >
                <span className="flex items-center gap-2.5">
                  <span className={active ? 'text-blue-600' : 'text-zinc-400'}>
                    {item.icon}
                  </span>
                  <span>{item.label}</span>
                </span>
                {renderBadge(item.count, item.badgeTone)}
              </button>
            );
          })}
        </nav>

        {/* 闭环跟进双轨 */}
        <div className="mb-1 px-2 text-[11px] font-medium tracking-wide text-zinc-400">
          跟进闭环
        </div>
        <nav className="mb-4 space-y-0.5">
          {trackingNavItems.map((item) => {
            const active = activeView === item.id;
            return (
              <button
                key={item.id}
                onClick={() => onSelectView(item.id)}
                className={`flex w-full items-center justify-between rounded-xl px-2.5 py-1.5 text-[13px] transition ${
                  active
                    ? 'bg-white/90 font-medium text-zinc-900 shadow-[0_1px_3px_rgba(15,23,42,0.07)]'
                    : 'text-zinc-600 hover:bg-black/[0.04] hover:text-zinc-900'
                }`}
              >
                <span className="flex items-center gap-2.5">
                  <span className={active ? 'text-zinc-900' : 'text-zinc-400'}>
                    {item.icon}
                  </span>
                  <span>{item.label}</span>
                </span>
                {renderBadge(item.count, item.badgeTone)}
              </button>
            );
          })}
        </nav>

        {/* 多账号聚合 / 切换区 */}
        <div className="mb-1 flex items-center justify-between px-2">
          <span className="text-[11px] font-medium tracking-wide text-zinc-400">
            邮箱账号 ({accounts.length})
          </span>
          <button
            onClick={() => onOpenSettings('accounts')}
            title="管理或添加新邮箱账号"
            className="flex h-4 w-4 items-center justify-center rounded text-zinc-400 hover:bg-black/[0.06] hover:text-zinc-800"
          >
            <Plus className="h-3 w-3" />
          </button>
        </div>
        <div className="space-y-0.5">
          <button
            onClick={() => onSelectAccount('all')}
            className={`flex w-full items-center justify-between rounded-xl px-2.5 py-1.5 text-[12.5px] transition ${
              activeAccountId === 'all'
                ? 'bg-white/85 font-medium text-zinc-900 shadow-xs'
                : 'text-zinc-600 hover:bg-black/[0.04]'
            }`}
          >
            <span className="flex items-center gap-2">
              <Layers className="h-3.5 w-3.5 text-zinc-400" />
              <span>全部账号聚合</span>
            </span>
          </button>

          {accounts.map((acc) => {
            const active = activeAccountId === acc.id;
            return (
              <button
                key={acc.id}
                onClick={() => onSelectAccount(acc.id)}
                title={`${acc.email} · ${acc.protocolLabel}`}
                className={`flex w-full items-center justify-between gap-2 rounded-xl px-2.5 py-1.5 text-left text-[12.5px] transition ${
                  active
                    ? 'bg-white/85 font-medium text-zinc-900 shadow-xs'
                    : 'text-zinc-600 hover:bg-black/[0.04]'
                }`}
              >
                <span className="flex min-w-0 items-center gap-2">
                  <span className={`h-2 w-2 shrink-0 rounded-full ${acc.colorDot}`} />
                  <span className="truncate">{acc.label}</span>
                </span>
                <span className="shrink-0 rounded bg-black/[0.04] px-1 py-0.5 text-[9.5px] font-medium text-zinc-400">
                  {acc.protocol === 'exchange'
                    ? 'EWS'
                    : acc.protocol === 'gmail-api'
                      ? 'Gmail'
                      : acc.protocol === 'jmap'
                        ? 'JMAP'
                        : 'IMAP'}
                </span>
              </button>
            );
          })}
        </div>
      </div>

      {/* 底部：AI 引擎 + Local MCP Server 状态微件 */}
      <div className="space-y-1.5 border-t border-black/[0.05] pt-2.5">
        <button
          onClick={() => onOpenSettings('providers')}
          className="group w-full rounded-xl border border-indigo-500/15 bg-white/75 p-2.5 text-left shadow-[0_1px_4px_rgba(79,70,229,0.04)] transition hover:border-indigo-500/30 hover:bg-white"
        >
          <div className="flex items-center justify-between">
            <span className="flex items-center gap-1.5 text-[11.5px] font-medium text-zinc-800">
              <span className="relative flex h-2 w-2">
                <span className="absolute inline-flex h-full w-full animate-ping rounded-full bg-emerald-400 opacity-60" />
                <span className="relative inline-flex h-2 w-2 rounded-full bg-emerald-500" />
              </span>
              <span>AI 引擎就绪</span>
            </span>
            {privacy.intranetOnlyMode && (
              <span className="inline-flex items-center gap-0.5 rounded-full bg-emerald-500/10 px-1.5 py-0.5 text-[10px] font-medium text-emerald-700">
                <Lock className="h-2.5 w-2.5" />
                纯内网
              </span>
            )}
          </div>
          <div className="mt-1 flex items-center justify-between text-[11px] text-zinc-500">
            <span className="flex items-center gap-1 truncate">
              <Cpu className="h-3 w-3 text-indigo-500" />
              <span>{connectedCount} 个模型协同中</span>
            </span>
            <span className="tabular-nums text-zinc-400 group-hover:text-indigo-600">
              {decisionProvider?.latencyMs ?? 18}ms
            </span>
          </div>
        </button>

        {/* Local MCP Server 快捷入口 */}
        <button
          onClick={() => onOpenSettings('mcp')}
          className="flex w-full items-center justify-between rounded-xl border border-black/[0.05] bg-white/65 px-2.5 py-1.5 text-[11px] text-zinc-600 transition hover:border-indigo-500/25 hover:bg-white"
        >
          <span className="flex items-center gap-1.5 font-medium">
            <Plug
              className={`h-3 w-3 ${
                mcpConfig.enabled ? 'text-indigo-500' : 'text-zinc-400'
              }`}
            />
            <span>Local MCP Server</span>
          </span>
          <span
            className={`font-mono text-[10px] ${
              mcpConfig.enabled ? 'text-emerald-600' : 'text-zinc-400'
            }`}
          >
            {mcpConfig.enabled ? `:${mcpConfig.port}` : '已关闭'}
          </span>
        </button>
      </div>
    </aside>
  );
};
