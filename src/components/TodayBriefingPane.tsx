import React, { useEffect, useRef, useState } from 'react';
import {
  Archive,
  BellOff,
  ChevronDown,
  ChevronRight,
  ChevronUp,
  Clock,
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

  return (
    <section className="flex h-full flex-col border-r border-black/[0.06] bg-white/55">
      {/* 顶部原生拖拽标题栏 */}
      <div className="native-titlebar-height app-drag-region flex shrink-0 items-center justify-between border-b border-black/[0.05] px-4">
        <div className="flex items-center gap-1.5">
          <Sparkles className="h-4 w-4 text-indigo-600" />
          <h1 className="text-[14px] font-semibold text-zinc-900">今日聚焦</h1>
        </div>
        <div className="app-no-drag flex items-center gap-1">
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
            className="flex h-6 w-6 items-center justify-center rounded-lg text-zinc-500 transition hover:bg-black/[0.05] hover:text-zinc-900"
          >
            <RefreshCw className={`h-3.5 w-3.5 ${loading ? 'animate-spin text-blue-600' : ''}`} />
          </button>
        </div>
      </div>

      <div className="flex-1 space-y-5 overflow-y-auto px-3.5 py-4">
        {!data && loading ? (
          <div className="mt-12 flex items-center justify-center gap-2 text-[12.5px] text-zinc-400">
            <Loader2 className="h-3.5 w-3.5 animate-spin" />
            <span>正在加载…</span>
          </div>
        ) : !data && loadError ? (
          <div className="mx-auto mt-12 max-w-[280px] text-center">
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
        ) : (
        <>
        {/* 自然语言简报头 */}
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
          {/* P1-5 待分类渐进操作条：进行中进度 > 服务不可用中性提示 > 空闲单行操作 > 全部完成即隐藏 */}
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
        </div>

        {/* 区块一：待你行动 */}
        <div>
          <div className="mb-2 flex items-center justify-between px-1">
            <span className="text-[11.5px] font-semibold text-zinc-700">待你行动</span>
            <span className="rounded-full bg-blue-500/10 px-1.5 py-0.2 text-[10.5px] font-medium text-blue-700 tabular-nums">
              {actionMsgs.length}
            </span>
          </div>
          {actionMsgs.length === 0 ? (
            <div className="rounded-xl border border-dashed border-black/[0.08] bg-white/60 px-3 py-5 text-center text-[11.5px] text-zinc-400">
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
                            className="rounded p-1 text-zinc-400 hover:bg-black/[0.06] hover:text-zinc-700"
                          >
                            <Clock className="h-3.5 w-3.5" />
                          </button>
                          <button
                            type="button"
                            onClick={() => onArchiveLocal(msg.id)}
                            title="完成归档（仅本地）"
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

        {/* 区块二：等 TA 回复（跟进雷达） */}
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
            <div className="rounded-xl border border-dashed border-black/[0.08] bg-white/60 px-3 py-4 text-center text-[11.5px] text-zinc-400">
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
                  <div className="mt-2 flex items-center justify-end gap-1.5" onClick={(e) => e.stopPropagation()}>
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

        {/* 区块三：CC 与系统噪音折叠简报 */}
        {noiseGroups.length > 0 && (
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
        )}
        </>
        )}
      </div>
    </section>
  );
};
