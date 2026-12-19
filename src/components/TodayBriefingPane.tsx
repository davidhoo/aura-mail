import React, { useEffect, useRef, useState } from 'react';
import {
  Archive,
  BellOff,
  Check,
  ChevronDown,
  ChevronRight,
  ChevronUp,
  Clock,
  LayoutDashboard,
  Loader2,
  RefreshCw,
  Send,
  Sparkles,
  Wand2,
} from 'lucide-react';
import {
  AIUnavailableState,
  formatMailTime,
  mailClient,
  MenuBarActionItem,
  MenuBarSnapshot,
  MessageSummary,
  TodayBriefingData,
  WaitingFollowUpItem,
} from '../services/mailClient';
import { useScrollSelectedMessage } from '../hooks/useScrollSelectedMessage';
import { AIUnavailableHint } from './AIUnavailableHint';
import {
  followUpToggleLabel,
  shouldAutoExpandFollowUps,
  todayTriageBarState,
  visibleFollowUpCount,
} from '../services/progressiveDisclosure';
import {
  actionTypeMeta,
  overviewSourceMeta,
  priorityDotColorClass,
} from '../services/menubarHelpers';
import {
  canUseGlobalOverviewInToday,
  resolveTodayHeroMode,
} from '../services/todayWorkbench';

interface TodayBriefingPaneProps {
  data: TodayBriefingData | null;
  accountId: string;
  loading: boolean;
  loadError?: string | null;
  triaging: boolean;
  /** 决策服务熔断中的中性提示状态（由 App 统一监听广播维护） */
  aiUnavailable?: AIUnavailableState | null;
  retryingAI?: boolean;
  onRetryAI?: () => void;
  selectedMessageId: string | null;
  scrollToken?: string;
  /** 全宽双列 AI 指挥台模式（未选中具体邮件时启用） */
  wideMode?: boolean;
  /** 与顶部菜单栏同源的全局 AI 快照（仅全部账号视图下消费，防止跨账号串号） */
  globalSnapshot?: MenuBarSnapshot | null;
  refreshingOverview?: boolean;
  onRefreshOverview?: () => void;
  onTriggerNextAction?: (item: MenuBarActionItem) => void;
  onExitReading?: () => void;
  onSelectMessage: (msg: MessageSummary) => void;
  onRunTriage: (force?: boolean) => void;
  onRefresh: () => void;
  onArchiveLocal: (messageId: string) => void;
  onSnoozeLocal: (messageId: string) => void;
  onArchiveGroup: (messageIds: string[]) => void;
  onComposeFollowUp: (item: WaitingFollowUpItem) => void;
  onNotify: (msg: string) => void;
}

export const TodayBriefingPane: React.FC<TodayBriefingPaneProps> = ({
  data,
  accountId,
  loading,
  loadError = null,
  triaging,
  aiUnavailable = null,
  retryingAI = false,
  onRetryAI,
  selectedMessageId,
  scrollToken = '',
  wideMode = false,
  globalSnapshot = null,
  refreshingOverview = false,
  onRefreshOverview,
  onTriggerNextAction,
  onExitReading,
  onSelectMessage,
  onRunTriage,
  onRefresh,
  onArchiveLocal,
  onSnoozeLocal,
  onArchiveGroup,
  onComposeFollowUp,
  onNotify,
}) => {
  const [expandedGroups, setExpandedGroups] = useState<Record<string, boolean>>({});
  const [digests, setDigests] = useState<Record<string, string>>({});
  const [digestLoading, setDigestLoading] = useState<string | null>(null);
  const [waitingExpanded, setWaitingExpanded] = useState(false);
  const triageButtonRef = useRef<HTMLButtonElement | null>(null);
  const triageProgressRef = useRef<HTMLDivElement | null>(null);
  const triageTriggeredRef = useRef(false);
  const triageFocusOwnedRef = useRef(false);
  // 折叠组缓存的键加入账号维度，避免在「全部账号」生成总结后切到账号 B 仍显示旧总结（跨账号串号）
  const groupKey = (groupId: string) => `${accountId}::${groupId}`;

  const actionMsgs = data?.actionMessages || [];
  const waitingItems = data?.waitingItems || [];
  const noiseGroups = data?.noiseGroups || [];
  const foldedCount = noiseGroups.reduce((sum, g) => sum + g.count, 0);
  const triageState = todayTriageBarState({
    triaging,
    aiUnavailable: Boolean(aiUnavailable?.unavailable),
    hasData: Boolean(data),
    unanalyzedCount: data?.unanalyzedCount,
  });
  const visibleWaitingCount = visibleFollowUpCount(waitingItems.length, waitingExpanded);
  const waitingToggleLabel = followUpToggleLabel(waitingItems.length, waitingExpanded);

  // 仅在「全部账号」视角下复用菜单栏同源全局 AI 概览，杜绝单账号视图串号
  const allowGlobalOverview = canUseGlobalOverviewInToday(accountId);
  const globalOverview = allowGlobalOverview ? globalSnapshot?.overview ?? null : null;
  const overviewSource = globalOverview
    ? overviewSourceMeta(globalOverview.source, globalOverview.stale)
    : null;
  const nextActions = globalOverview?.nextActions ?? [];

  // 切换账号时恢复跟进雷达默认折叠态
  useEffect(() => {
    setWaitingExpanded(false);
  }, [accountId]);

  // 恢复选中时展开所在噪音组，并把该行滚入可视区
  useEffect(() => {
    if (!selectedMessageId || !data) return;
    const group = data.noiseGroups.find((g) => g.messages.some((m) => m.id === selectedMessageId));
    if (!group) return;
    const key = `${accountId}::${group.id}`;
    setExpandedGroups((prev) => (prev[key] ? prev : { ...prev, [key]: true }));
  }, [selectedMessageId, data, accountId]);

  // 恢复选中的邮件位于第 4 条及以后时自动展开跟进雷达，确保能滚入可视区
  useEffect(() => {
    if (shouldAutoExpandFollowUps(selectedMessageId, waitingItems)) {
      setWaitingExpanded(true);
    }
  }, [selectedMessageId, waitingItems]);

  // 触发分类后按钮进入 disabled/进度态时，把焦点交给进度状态条，避免焦点掉回 document.body
  useEffect(() => {
    if (triaging) {
      if (triageTriggeredRef.current) {
        triageTriggeredRef.current = false;
        requestAnimationFrame(() => {
          const el = triageProgressRef.current;
          if (el) {
            el.focus({ preventScroll: true });
            triageFocusOwnedRef.current = true;
          }
        });
      }
    } else if (triageFocusOwnedRef.current) {
      triageFocusOwnedRef.current = false;
      requestAnimationFrame(() => triageButtonRef.current?.focus({ preventScroll: true }));
    }
  }, [triaging]);

  const selectedGroupId =
    data?.noiseGroups.find((group) => group.messages.some((message) => message.id === selectedMessageId))
      ?.id ?? '';
  const selectedGroupOpen = selectedGroupId
    ? Boolean(expandedGroups[`${accountId}::${selectedGroupId}`])
    : false;
  useScrollSelectedMessage(
    selectedMessageId,
    `${scrollToken}:${selectedGroupId}:${selectedGroupOpen ? 1 : 0}:${waitingExpanded ? 1 : 0}`
  );

  const handleGenerateDigest = async (groupId: string, messageIds: string[]) => {
    const key = groupKey(groupId);
    setDigestLoading(key);
    try {
      const text = await mailClient.generateNoiseDigest(messageIds);
      setDigests((prev) => ({ ...prev, [key]: text }));
    } catch (err) {
      onNotify(err instanceof Error ? err.message : '生成折叠简报失败');
    } finally {
      setDigestLoading(null);
    }
  };

  // 待分类渐进操作条（全宽与窄栏共用）
  const renderTriageStatusBar = () => (
    <>
      {triageState === 'progress' && (
        <div className="mt-2 border-t border-indigo-500/10 pt-2" aria-live="polite">
          <div
            ref={triageProgressRef}
            role="status"
            tabIndex={-1}
            onBlur={() => {
              triageFocusOwnedRef.current = false;
            }}
            className="flex items-center gap-1.5 text-[11px] text-indigo-700 outline-none"
          >
            <Loader2 className="h-3 w-3 shrink-0 animate-spin text-indigo-600" />
            <span>
              正在智能分类近期邮件…（剩余约 {Math.max(0, data?.unanalyzedCount ?? 0)} 封）
            </span>
          </div>
          <div className="mt-1.5 h-0.5 w-full overflow-hidden rounded-full bg-indigo-500/15">
            <div className="aura-triage-progress h-full w-1/3 rounded-full bg-indigo-500" />
          </div>
        </div>
      )}
      {triageState === 'unavailable' && (
        <div className="mt-2 border-t border-indigo-500/10 pt-2">
          <AIUnavailableHint
            state={aiUnavailable}
            retrying={retryingAI || triaging}
            onRetry={() => onRetryAI?.()}
          />
        </div>
      )}
      {triageState === 'pending' && (
        <div className="mt-2 flex items-center justify-between gap-2 border-t border-indigo-500/10 pt-2 text-[11px] text-zinc-500">
          <span>还有 {data?.unanalyzedCount ?? 0} 封近期邮件待 AI 分类</span>
          <button
            ref={triageButtonRef}
            type="button"
            disabled={triaging}
            onClick={() => {
              triageTriggeredRef.current = true;
              onRunTriage(false);
            }}
            className="shrink-0 rounded-lg px-2 py-0.5 font-medium text-indigo-600 transition hover:bg-indigo-500/10 hover:underline disabled:opacity-50"
          >
            立即分类
          </button>
        </div>
      )}
    </>
  );

  // 区块：待你行动
  const renderActionSection = () => (
    <div>
      <div className="mb-2 flex items-center justify-between px-1">
        <span className="text-[11.5px] font-semibold text-zinc-700">待你行动</span>
        <span className="rounded-full bg-blue-500/10 px-1.5 py-0.2 text-[10.5px] font-medium text-blue-700 tabular-nums">
          {actionMsgs.length}
        </span>
      </div>
      {actionMsgs.length === 0 ? (
        <div className="rounded-2xl border border-dashed border-black/[0.08] bg-white/60 px-3 py-6 text-center text-[11.5px] text-zinc-400">
          暂无需要拍板或答复的事项
        </div>
      ) : (
        <div className="space-y-1.5">
          {actionMsgs.map((msg) => {
            const selected = selectedMessageId === msg.id;
            return (
              <div
                key={msg.id}
                data-msg-id={msg.id}
                onClick={() => onSelectMessage(msg)}
                className={`group cursor-pointer rounded-2xl border p-3 transition ${
                  selected
                    ? 'border-blue-500/35 bg-blue-50/65 shadow-xs'
                    : 'border-black/[0.05] bg-white/85 hover:border-black/[0.1] hover:bg-white'
                }`}
              >
                <div className="relative flex h-5 items-center justify-between gap-2">
                  <div className="flex min-w-0 items-center gap-1.5">
                    <span className="truncate text-[12.5px] font-semibold text-zinc-900">
                      {msg.senderName}
                    </span>
                    {msg.ai?.intentLabel && (
                      <span
                        className={`shrink-0 rounded-full px-1.5 py-0.2 text-[10px] font-medium ${
                          msg.ai.intentLabel === '系统待办'
                            ? 'bg-amber-500/12 text-amber-700'
                            : msg.ai.priority === 'high'
                              ? 'bg-rose-500/12 text-rose-700'
                              : 'bg-blue-500/12 text-blue-700'
                        }`}
                      >
                        {msg.ai.intentLabel}
                      </span>
                    )}
                  </div>
                  <div className="relative flex h-5 shrink-0 items-center">
                    <span className="text-[10.5px] tabular-nums text-zinc-400 transition-opacity group-hover:opacity-0">
                      {formatMailTime(msg.receivedAt)}
                    </span>
                    <div
                      onClick={(e) => e.stopPropagation()}
                      className="pointer-events-none absolute right-0 flex items-center gap-0.5 opacity-0 transition-opacity group-hover:pointer-events-auto group-hover:opacity-100"
                    >
                      <button
                        type="button"
                        onClick={() => onSnoozeLocal(msg.id)}
                        title="稍后处理"
                        aria-label="稍后处理"
                        className="rounded p-1 text-zinc-400 hover:bg-black/[0.06] hover:text-zinc-700"
                      >
                        <Clock className="h-3.5 w-3.5" />
                      </button>
                      <button
                        type="button"
                        onClick={() => onArchiveLocal(msg.id)}
                        title="完成归档（仅本地）"
                        aria-label="完成归档（仅本地）"
                        className="rounded p-1 text-zinc-400 hover:bg-black/[0.06] hover:text-emerald-600"
                      >
                        <Archive className="h-3.5 w-3.5" />
                      </button>
                    </div>
                  </div>
                </div>
                <div className="mt-0.5 truncate text-[12px] font-medium text-zinc-800">
                  {msg.subject}
                </div>
                <p className="mt-0.5 line-clamp-1 text-[11px] text-zinc-500">
                  {msg.ai?.oneLineAsk || msg.ai?.reason || msg.bodyPreview}
                </p>
              </div>
            );
          })}
        </div>
      )}
    </div>
  );

  // 区块：下一步行动建议（仅全宽指挥台且全部账号视图下复用 #59 同源建议）
  const renderNextActionsSection = () => {
    if (!allowGlobalOverview || !globalOverview || nextActions.length === 0) {
      return null;
    }
    return (
      <div>
        <div className="mb-2 flex items-center justify-between px-1">
          <span className="inline-flex items-center gap-1.5 text-[11.5px] font-semibold text-zinc-700">
            <Sparkles className="h-3.5 w-3.5 text-indigo-600" />
            下一步行动建议
          </span>
          <span className="text-[10.5px] text-zinc-400">与菜单栏同源 · 回复仅起草草稿</span>
        </div>
        <div className="space-y-2">
          {nextActions.map((item) => {
            const meta = actionTypeMeta(item.actionType);
            const isNoise = item.actionType === 'archive_noise';
            return (
              <article
                key={item.id}
                className="group rounded-2xl border border-indigo-500/12 bg-white/90 p-3.5 transition hover:border-indigo-500/25 hover:bg-white"
              >
                <div className="flex items-start justify-between gap-3">
                  <div className="min-w-0 flex-1">
                    <div className="flex items-center gap-1.5">
                      <span
                        className={`h-1.5 w-1.5 shrink-0 rounded-full ${priorityDotColorClass(item.priority)}`}
                      />
                      <span className="rounded bg-black/[0.05] px-1.5 py-0.5 text-[10px] font-medium text-zinc-600">
                        {meta.label}
                      </span>
                      {item.senderName && (
                        <span className="truncate text-[11px] text-zinc-500">
                          {item.senderName}
                        </span>
                      )}
                    </div>
                    <div className="mt-1 truncate text-[13px] font-semibold text-zinc-900">
                      {item.title}
                    </div>
                    <p className="mt-0.5 line-clamp-1 text-[11.5px] text-zinc-500">
                      {item.reason}
                    </p>
                  </div>
                  <div className="flex shrink-0 items-center gap-1.5 pt-1">
                    {!isNoise && item.messageId && (
                      <>
                        <button
                          type="button"
                          onClick={() => onArchiveLocal(item.messageId!)}
                          title="完成并本地归档"
                          aria-label="完成并本地归档"
                          className="flex h-7 w-7 items-center justify-center rounded-lg border border-black/[0.06] bg-white text-zinc-400 transition hover:bg-emerald-50 hover:text-emerald-600"
                        >
                          <Check className="h-3.5 w-3.5" />
                        </button>
                        <button
                          type="button"
                          onClick={() => onSnoozeLocal(item.messageId!)}
                          title="稍后处理"
                          aria-label="稍后处理"
                          className="flex h-7 w-7 items-center justify-center rounded-lg border border-black/[0.06] bg-white text-zinc-400 transition hover:bg-amber-50 hover:text-amber-600"
                        >
                          <Clock className="h-3.5 w-3.5" />
                        </button>
                      </>
                    )}
                    <button
                      type="button"
                      onClick={() => onTriggerNextAction?.(item)}
                      className="inline-flex h-7 items-center gap-1 rounded-lg bg-zinc-900 px-3 text-[11px] font-medium text-white transition hover:bg-zinc-800"
                    >
                      {isNoise && <Archive className="h-3 w-3" />}
                      <span>{item.suggestedAction || meta.primaryButtonLabel}</span>
                    </button>
                  </div>
                </div>
              </article>
            );
          })}
        </div>
      </div>
    );
  };

  // 区块：等 TA 回复（跟进雷达）
  const renderWaitingSection = () => (
    <div>
      <div className="mb-2 flex items-center justify-between px-1">
        <span className="inline-flex items-center gap-1 text-[11.5px] font-semibold text-zinc-700">
          <Send className="h-3 w-3 text-rose-500" />
          等 TA 回复（超 {data?.followUpHours || 48}h）
        </span>
        <span className="rounded-full bg-rose-500/10 px-1.5 py-0.2 text-[10.5px] font-medium text-rose-700 tabular-nums">
          {waitingItems.length}
        </span>
      </div>
      {waitingItems.length === 0 ? (
        <div className="rounded-2xl border border-dashed border-black/[0.08] bg-white/60 px-3 py-5 text-center text-[11.5px] text-zinc-400">
          暂无超期未回复的跟进项
        </div>
      ) : (
        <div className="space-y-1.5">
          <div id="briefing-follow-up-list" className="space-y-1.5">
            {waitingItems.slice(0, visibleWaitingCount).map((item) => (
              <div
                key={item.message.id}
                data-msg-id={item.message.id}
                onClick={() => onSelectMessage(item.message)}
                className={`cursor-pointer rounded-2xl border p-3 transition ${
                  selectedMessageId === item.message.id
                    ? 'border-rose-500/35 bg-rose-50/50'
                    : 'border-black/[0.05] bg-white/85 hover:border-black/[0.1] hover:bg-white'
                }`}
              >
                <div className="flex items-center justify-between gap-2">
                  <span className="truncate text-[12px] font-semibold text-zinc-900">
                    发给：{item.recipient}
                  </span>
                  <span className="shrink-0 rounded-full bg-rose-500/10 px-1.5 py-0.2 text-[10px] font-medium text-rose-700 tabular-nums">
                    已等 {item.waitingHours}h
                  </span>
                </div>
                <div className="mt-0.5 truncate text-[12px] text-zinc-700">
                  {item.message.subject}
                </div>
                <div
                  className="mt-2 flex items-center justify-end gap-1.5"
                  onClick={(e) => e.stopPropagation()}
                >
                  <button
                    type="button"
                    onClick={() => onComposeFollowUp(item)}
                    className="inline-flex items-center gap-1 rounded-lg border border-rose-500/20 bg-rose-50/70 px-2 py-1 text-[11px] font-medium text-rose-700 transition hover:bg-rose-600 hover:text-white"
                  >
                    <Wand2 className="h-3 w-3" />
                    <span>一键催办草稿</span>
                  </button>
                </div>
              </div>
            ))}
          </div>
          {waitingToggleLabel && (
            <button
              type="button"
              aria-expanded={waitingExpanded}
              aria-controls="briefing-follow-up-list"
              onClick={() => setWaitingExpanded((v) => !v)}
              className="flex w-full items-center justify-center gap-1 rounded-xl border border-black/[0.06] bg-white/70 py-1.5 text-[11px] font-medium text-zinc-600 transition hover:bg-white hover:text-zinc-900"
            >
              {waitingExpanded ? (
                <ChevronUp className="h-3.5 w-3.5 text-zinc-400" />
              ) : (
                <ChevronDown className="h-3.5 w-3.5 text-zinc-400" />
              )}
              <span>{waitingToggleLabel}</span>
            </button>
          )}
        </div>
      )}
    </div>
  );

  // 区块：CC 与系统噪音折叠简报
  const renderNoiseSection = () => {
    if (noiseGroups.length === 0) {
      return wideMode ? (
        <div>
          <div className="mb-2 flex items-center justify-between px-1">
            <span className="inline-flex items-center gap-1 text-[11.5px] font-semibold text-zinc-700">
              <BellOff className="h-3 w-3 text-zinc-400" />
              噪音折叠简报
            </span>
            <span className="text-[10.5px] text-zinc-400">0 封已降噪</span>
          </div>
          <div className="rounded-2xl border border-dashed border-black/[0.08] bg-white/60 px-3 py-5 text-center text-[11.5px] text-zinc-400">
            当前无折叠的抄送或系统自动播报
          </div>
        </div>
      ) : null;
    }

    return (
      <div>
        <div className="mb-2 flex items-center justify-between px-1">
          <span className="inline-flex items-center gap-1 text-[11.5px] font-semibold text-zinc-700">
            <BellOff className="h-3 w-3 text-zinc-400" />
            噪音折叠简报
          </span>
          <span className="text-[10.5px] text-zinc-400">{foldedCount} 封已降噪</span>
        </div>
        <div className="space-y-2">
          {noiseGroups.map((group) => {
            const key = groupKey(group.id);
            const expanded = Boolean(expandedGroups[key]);
            const digest = digests[key];
            return (
              <div
                key={group.id}
                className="rounded-2xl border border-black/[0.06] bg-white/80 p-3"
              >
                <div className="flex items-center justify-between gap-2">
                  <button
                    type="button"
                    onClick={() =>
                      setExpandedGroups((prev) => ({ ...prev, [key]: !expanded }))
                    }
                    className="flex min-w-0 items-center gap-1.5 text-left text-[12px] font-semibold text-zinc-800"
                  >
                    {expanded ? (
                      <ChevronDown className="h-3.5 w-3.5 text-zinc-400" />
                    ) : (
                      <ChevronRight className="h-3.5 w-3.5 text-zinc-400" />
                    )}
                    <span className="truncate">{group.title}</span>
                    <span className="rounded-full bg-black/[0.05] px-1.5 py-0.2 text-[10px] font-medium text-zinc-500">
                      {group.count}
                    </span>
                  </button>
                  <div className="flex shrink-0 items-center gap-1">
                    <button
                      type="button"
                      disabled={digestLoading === key}
                      onClick={() => void handleGenerateDigest(group.id, group.messageIds)}
                      className="inline-flex items-center gap-1 rounded-lg bg-indigo-50 px-2 py-0.5 text-[10.5px] font-medium text-indigo-700 transition hover:bg-indigo-100 disabled:opacity-50"
                    >
                      {digestLoading === key ? (
                        <Loader2 className="h-3 w-3 animate-spin" />
                      ) : (
                        <Sparkles className="h-3 w-3" />
                      )}
                      <span>AI 折叠总结</span>
                    </button>
                    <button
                      type="button"
                      onClick={() => onArchiveGroup(group.messageIds)}
                      title="整组本地归档"
                      aria-label={`整组本地归档：${group.title}`}
                      className="rounded-lg p-1 text-zinc-400 transition hover:bg-black/[0.06] hover:text-emerald-600"
                    >
                      <Archive className="h-3.5 w-3.5" />
                    </button>
                  </div>
                </div>

                {digest && (
                  <div className="mt-2 whitespace-pre-wrap rounded-xl bg-indigo-50/55 px-2.5 py-2 text-[11.5px] leading-relaxed text-zinc-700">
                    {digest}
                  </div>
                )}

                {expanded && (
                  <div className="mt-2 space-y-1 border-t border-black/[0.05] pt-2">
                    {group.messages.map((m) => (
                      <button
                        key={m.id}
                        type="button"
                        data-msg-id={m.id}
                        onClick={() => onSelectMessage(m)}
                        className={`flex w-full items-center justify-between gap-2 rounded-lg px-2 py-1.5 text-left text-[11.5px] transition ${
                          selectedMessageId === m.id
                            ? 'bg-blue-50 text-blue-800'
                            : 'text-zinc-700 hover:bg-black/[0.04]'
                        }`}
                      >
                        <span className="truncate font-medium">{m.subject}</span>
                        <span className="shrink-0 text-[10.5px] text-zinc-400">
                          {m.senderName}
                        </span>
                      </button>
                    ))}
                  </div>
                )}
              </div>
            );
          })}
        </div>
      </div>
    );
  };

  // 全宽双列指挥台 Hero 卡片（显式区分 global-ready / global-loading / single-account 三态）
  const renderWideHeroCard = () => {
    const heroMode = resolveTodayHeroMode(accountId, Boolean(globalOverview));
    const isGlobalScope = heroMode !== 'single-account';
    const metrics: Array<{ label: string; value: number | string; tone: string }> = isGlobalScope
      ? [
          {
            label: '收件未读',
            value: globalSnapshot ? globalSnapshot.unreadCount : '—',
            tone: 'text-zinc-900',
          },
          { label: '待你行动', value: actionMsgs.length, tone: 'text-blue-700' },
          { label: '超期跟进', value: waitingItems.length, tone: 'text-rose-600' },
          { label: '已折叠', value: foldedCount, tone: 'text-zinc-500' },
        ]
      : [
          { label: '待你行动', value: actionMsgs.length, tone: 'text-blue-700' },
          { label: '超期跟进', value: waitingItems.length, tone: 'text-rose-600' },
          { label: '已折叠', value: foldedCount, tone: 'text-zinc-500' },
          { label: '待分类', value: data?.unanalyzedCount ?? 0, tone: 'text-indigo-600' },
        ];

    return (
      <div className="rounded-3xl border border-indigo-500/14 bg-gradient-to-br from-indigo-50/75 via-white/92 to-blue-50/55 p-5 shadow-xs">
        <div className="flex flex-col gap-4 lg:flex-row lg:items-center lg:justify-between">
          <div className="min-w-0 flex-1">
            {heroMode === 'global-ready' && globalOverview ? (
              <>
                <div className="flex items-center gap-2">
                  <Sparkles className="h-4 w-4 text-indigo-600" />
                  <span className="text-[12px] font-semibold text-zinc-800">收件箱全局态势</span>
                  {overviewSource && (
                    <span
                      className={`rounded-md px-1.5 py-0.5 text-[10.5px] font-medium ${
                        overviewSource.tone === 'ai'
                          ? 'bg-indigo-500/12 text-indigo-700'
                          : 'bg-black/[0.05] text-zinc-600'
                      }`}
                    >
                      {overviewSource.label}
                    </span>
                  )}
                  {onRefreshOverview && (
                    <button
                      type="button"
                      disabled={
                        refreshingOverview ||
                        !globalSnapshot?.aiEnabled ||
                        !globalSnapshot?.llmConfigured
                      }
                      onClick={onRefreshOverview}
                      title={
                        globalSnapshot?.aiEnabled && globalSnapshot?.llmConfigured
                          ? '重新调用 AI 刷新全局概览'
                          : '请在设置中开启 AI 引擎后刷新'
                      }
                      aria-label="刷新全局 AI 概览"
                      className="inline-flex h-6 items-center gap-1 rounded-lg border border-black/[0.06] bg-white/80 px-2 text-[10.5px] font-medium text-zinc-600 transition hover:bg-white hover:text-zinc-900 disabled:opacity-45"
                    >
                      {refreshingOverview ? (
                        <Loader2 className="h-2.5 w-2.5 animate-spin" />
                      ) : (
                        <RefreshCw className="h-2.5 w-2.5" />
                      )}
                      <span>刷新概览</span>
                    </button>
                  )}
                </div>
                <p className="mt-2 text-[15px] leading-relaxed font-semibold text-zinc-900">
                  {globalOverview.headline}
                </p>
                {globalOverview.bullets.length > 0 && (
                  <ul className="mt-2 space-y-1">
                    {globalOverview.bullets.map((bullet, idx) => (
                      <li
                        key={`${idx}-${bullet}`}
                        className="flex items-start gap-2 text-[12px] leading-relaxed text-zinc-600"
                      >
                        <span className="mt-2 h-1.5 w-1.5 shrink-0 rounded-full bg-indigo-400" />
                        <span>{bullet}</span>
                      </li>
                    ))}
                  </ul>
                )}
              </>
            ) : heroMode === 'global-loading' ? (
              <>
                <div className="flex items-center gap-2">
                  <Sparkles className="h-4 w-4 text-indigo-600" />
                  <span className="text-[12px] font-semibold text-zinc-800">收件箱全局态势</span>
                  <span className="rounded-md bg-black/[0.05] px-1.5 py-0.5 text-[10.5px] font-medium text-zinc-600">
                    {refreshingOverview ? '刷新中…' : '同步中 / 暂未加载'}
                  </span>
                  {onRefreshOverview && (
                    <button
                      type="button"
                      disabled={refreshingOverview}
                      onClick={onRefreshOverview}
                      title="重新拉取或刷新全局 AI 概览"
                      aria-label="刷新全局 AI 概览"
                      className="inline-flex h-6 items-center gap-1 rounded-lg border border-black/[0.06] bg-white/80 px-2 text-[10.5px] font-medium text-zinc-600 transition hover:bg-white hover:text-zinc-900 disabled:opacity-45"
                    >
                      {refreshingOverview ? (
                        <Loader2 className="h-2.5 w-2.5 animate-spin" />
                      ) : (
                        <RefreshCw className="h-2.5 w-2.5" />
                      )}
                      <span>刷新概览</span>
                    </button>
                  )}
                </div>
                <p className="mt-2 text-[14.5px] leading-relaxed font-medium text-zinc-800">
                  当前有{' '}
                  <span className="rounded bg-blue-500/10 px-1.5 py-0.5 font-semibold text-blue-700">
                    {actionMsgs.length} 项待你行动
                  </span>
                  、{' '}
                  <span className="rounded bg-rose-500/10 px-1.5 py-0.5 font-semibold text-rose-700">
                    {waitingItems.length} 项超期等回复
                  </span>
                  ；已折叠{' '}
                  <span className="font-semibold text-zinc-900">{foldedCount} 封</span> CC 与系统通知。
                </p>
                <p className="mt-1 text-[11.5px] text-zinc-500">
                  正在同步跨账号 AI 全局概览与未读计数，已先展示本地实时统计。
                </p>
              </>
            ) : (
              <>
                <div className="flex items-center gap-2">
                  <Sparkles className="h-4 w-4 text-indigo-600" />
                  <span className="text-[12px] font-semibold text-zinc-800">当前账号简报</span>
                </div>
                <p className="mt-2 text-[14.5px] leading-relaxed font-medium text-zinc-800">
                  当前有{' '}
                  <span className="rounded bg-blue-500/10 px-1.5 py-0.5 font-semibold text-blue-700">
                    {actionMsgs.length} 项待你行动
                  </span>
                  、{' '}
                  <span className="rounded bg-rose-500/10 px-1.5 py-0.5 font-semibold text-rose-700">
                    {waitingItems.length} 项超期等回复
                  </span>
                  ；已折叠{' '}
                  <span className="font-semibold text-zinc-900">{foldedCount} 封</span> CC 与系统通知。
                </p>
                <p className="mt-1 text-[11.5px] text-zinc-500">
                  切换至「全部账号」可查看与顶部菜单栏同源的跨账号 AI 全局概览与下一步行动建议。
                </p>
              </>
            )}
          </div>

          <div className="grid shrink-0 grid-cols-4 gap-2.5 lg:w-[340px]">
            {metrics.map((metric) => (
              <div
                key={metric.label}
                className="rounded-2xl border border-black/[0.06] bg-white/80 px-3 py-2.5 text-center"
              >
                <div className={`text-[22px] font-semibold leading-tight tabular-nums ${metric.tone}`}>
                  {metric.value}
                </div>
                <div className="mt-0.5 text-[10.5px] text-zinc-500">{metric.label}</div>
              </div>
            ))}
          </div>
        </div>

        {renderTriageStatusBar()}
      </div>
    );
  };

  return (
    <section
      className={`flex h-full flex-col ${
        wideMode ? 'bg-white/35' : 'border-r border-black/[0.06] bg-white/55'
      }`}
    >
      {/* 顶部原生拖拽标题栏 */}
      <div className="native-titlebar-height app-drag-region flex shrink-0 items-center justify-between border-b border-black/[0.05] px-4">
        <div className="flex items-center gap-2">
          <Sparkles className="h-4 w-4 text-indigo-600" />
          <h1 className="text-[14px] font-semibold text-zinc-900">今日聚焦</h1>
          {wideMode && (
            <span className="rounded-full bg-indigo-500/10 px-2 py-0.5 text-[10.5px] font-medium text-indigo-700">
              AI 指挥台
            </span>
          )}
        </div>
        <div className="app-no-drag flex items-center gap-1.5">
          {!wideMode && selectedMessageId && onExitReading && (
            <button
              type="button"
              onClick={onExitReading}
              title="返回全宽指挥台 (Esc)"
              aria-label="返回全宽指挥台"
              className="inline-flex h-6 items-center gap-1 rounded-lg border border-black/[0.08] bg-white/80 px-2 text-[11px] font-medium text-zinc-600 transition hover:bg-white hover:text-zinc-900"
            >
              <LayoutDashboard className="h-3 w-3" />
              <span>全景工作台</span>
            </button>
          )}
          <button
            type="button"
            disabled={triaging}
            onClick={() => onRunTriage(true)}
            title="重新使用 AI 整理近期收件箱邮件"
            className="inline-flex h-6 items-center gap-1 rounded-lg border border-indigo-500/20 bg-indigo-50/80 px-2 text-[11px] font-medium text-indigo-700 transition hover:bg-indigo-100/80 disabled:opacity-50"
          >
            {triaging ? (
              <Loader2 className="h-3 w-3 animate-spin" />
            ) : (
              <Sparkles className="h-3 w-3" />
            )}
            <span>智能分类</span>
          </button>
          <button
            type="button"
            disabled={loading}
            onClick={onRefresh}
            title="刷新今日简报"
            aria-label="刷新今日简报"
            className="flex h-6 w-6 items-center justify-center rounded-lg text-zinc-500 transition hover:bg-black/[0.05] hover:text-zinc-900"
          >
            <RefreshCw className={`h-3.5 w-3.5 ${loading ? 'animate-spin text-blue-600' : ''}`} />
          </button>
        </div>
      </div>

      <div className="flex-1 overflow-y-auto">
        {!data && loading ? (
          <div className="mt-16 flex items-center justify-center gap-2 text-[12.5px] text-zinc-400">
            <Loader2 className="h-3.5 w-3.5 animate-spin" />
            <span>正在加载…</span>
          </div>
        ) : !data && loadError ? (
          <div className="mx-auto mt-16 max-w-[280px] text-center">
            <p className="text-[13px] font-medium text-zinc-700">今日聚焦加载失败</p>
            <p className="mt-1 text-[12px] leading-relaxed text-zinc-500">{loadError}</p>
            <button
              type="button"
              onClick={onRefresh}
              className="mt-3 inline-flex items-center gap-1.5 rounded-xl border border-black/[0.07] bg-white/80 px-3 py-1.5 text-[12px] font-medium text-zinc-700 transition hover:bg-white"
            >
              重试
            </button>
          </div>
        ) : wideMode ? (
          <div className="mx-auto w-full max-w-[1160px] space-y-5 px-6 py-5">
            {renderWideHeroCard()}
            <div className="grid grid-cols-1 items-start gap-5 lg:grid-cols-12">
              <div className="space-y-5 lg:col-span-7">
                {renderNextActionsSection()}
                {renderActionSection()}
              </div>
              <div className="space-y-5 lg:col-span-5">
                {renderWaitingSection()}
                {renderNoiseSection()}
              </div>
            </div>
          </div>
        ) : (
          <div className="space-y-5 px-3.5 py-4">
            <div className="rounded-2xl border border-indigo-500/12 bg-gradient-to-br from-indigo-50/65 via-white/95 to-blue-50/45 p-3.5">
              <p className="text-[12.5px] leading-relaxed text-zinc-700">
                当前有{' '}
                <span className="rounded bg-blue-500/10 px-1.5 py-0.5 font-semibold text-blue-700">
                  {actionMsgs.length} 项待你行动
                </span>
                、{' '}
                <span className="rounded bg-rose-500/10 px-1.5 py-0.5 font-semibold text-rose-700">
                  {waitingItems.length} 项超期等回复
                </span>
                ；已折叠{' '}
                <span className="font-semibold text-zinc-900">{foldedCount} 封</span> CC 与系统通知。
              </p>
              {renderTriageStatusBar()}
            </div>
            {renderActionSection()}
            {renderWaitingSection()}
            {renderNoiseSection()}
          </div>
        )}
      </div>
    </section>
  );
};
