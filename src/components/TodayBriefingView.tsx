import React, { useState } from 'react';
import {
  BellOff,
  Check,
  ChevronDown,
  ChevronRight,
  Clock,
  Layers,
  Send,
  Sparkles,
} from 'lucide-react';
import { EmailItem, MailAccount, NoiseGroup, PrivacyGuardrails } from '../types';

interface TodayBriefingViewProps {
  actionEmails: EmailItem[];
  waitingEmails: EmailItem[];
  noiseGroups: NoiseGroup[];
  allEmails: EmailItem[];
  accounts: MailAccount[];
  activeAccountId: string;
  selectedEmailId: string | null;
  compact: boolean;
  privacy: PrivacyGuardrails;
  onSelectEmail: (id: string, autoDraftId?: string) => void;
  onArchiveEmail: (id: string) => void;
  onSnoozeEmail: (id: string) => void;
  onArchiveNoiseGroup: (groupId: string) => void;
}

export const TodayBriefingView: React.FC<TodayBriefingViewProps> = ({
  actionEmails,
  waitingEmails,
  noiseGroups,
  allEmails,
  accounts,
  activeAccountId,
  selectedEmailId,
  compact,
  privacy,
  onSelectEmail,
  onArchiveEmail,
  onSnoozeEmail,
  onArchiveNoiseGroup,
}) => {
  const [expandedGroups, setExpandedGroups] = useState<Record<string, boolean>>({});
  const activeAccount = accounts.find((a) => a.id === activeAccountId);
  const getAccount = (accountId: string) => accounts.find((a) => a.id === accountId);

  const toggleGroup = (id: string) => {
    setExpandedGroups((prev) => ({ ...prev, [id]: !prev[id] }));
  };

  const activeNoiseGroups = noiseGroups.filter((g) => !g.archived);
  const foldedCount = allEmails.filter(
    (e) =>
      !e.archived &&
      e.noiseGroupId &&
      activeNoiseGroups.some((g) => g.id === e.noiseGroupId)
  ).length;

  return (
    <div
      className={`flex h-full flex-col overflow-y-auto ${
        compact ? 'px-4 py-5' : 'px-8 py-8'
      }`}
    >
      <div className={compact ? 'w-full' : 'mx-auto w-full max-w-[780px]'}>
        {/* 顶部自然语言 AI 简报头（升级版 Fog 灵感） */}
        <header className="mb-7">
          <div className="mb-2 flex items-center gap-2">
            <span className="inline-flex items-center gap-1.5 rounded-full border border-indigo-500/15 bg-indigo-50/80 px-2.5 py-0.5 text-[11.5px] font-medium text-indigo-700">
              <Sparkles className="h-3 w-3" />
              AI 实时分流简报
            </span>
            {activeAccount ? (
              <span className="inline-flex items-center gap-1.5 rounded-full bg-black/[0.04] px-2 py-0.5 text-[11px] font-medium text-zinc-600">
                <span className={`h-1.5 w-1.5 rounded-full ${activeAccount.colorDot}`} />
                {activeAccount.label} · {activeAccount.protocolLabel}
              </span>
            ) : (
              <span className="text-[11.5px] text-zinc-400">
                已聚合 {accounts.length} 个邮箱账号 · 2026 年 12 月 12 日
              </span>
            )}
          </div>

          <h1
            className={`font-semibold tracking-tight text-zinc-900 ${
              compact ? 'text-[19px] leading-snug' : 'text-[24px] leading-snug'
            }`}
          >
            上午好。
          </h1>
          <p
            className={`mt-1.5 leading-relaxed text-zinc-600 ${
              compact ? 'text-[13px]' : 'text-[15px]'
            }`}
          >
            今天有{' '}
            <span className="inline-flex items-center gap-1 rounded-md bg-blue-500/10 px-1.5 py-0.5 font-medium text-blue-700">
              {actionEmails.length} 项待你决策回复
            </span>
            、{' '}
            <span className="inline-flex items-center gap-1 rounded-md bg-rose-500/10 px-1.5 py-0.5 font-medium text-rose-700">
              {waitingEmails.length} 项等 TA 回复已超期
            </span>
            ；决策模型已自动折叠{' '}
            <span className="font-medium text-zinc-800">
              {foldedCount} 封 CC 与系统通知
            </span>
            。
          </p>
        </header>

        {/* 区块一：待你行动（Action Needed） */}
        <section className="mb-7">
          <div className="mb-2.5 flex items-center justify-between px-1">
            <div className="flex items-center gap-2">
              <h2 className="text-[12.5px] font-semibold tracking-wide text-zinc-800">
                待你行动
              </h2>
              <span className="rounded-full bg-blue-500/10 px-2 py-0.5 text-[11px] font-medium text-blue-700 tabular-nums">
                {actionEmails.length}
              </span>
            </div>
            {!compact && (
              <span className="text-[11.5px] text-zinc-400">
                按 <kbd className="rounded bg-black/[0.05] px-1">J</kbd> /{' '}
                <kbd className="rounded bg-black/[0.05] px-1">K</kbd> 切换，
                <kbd className="rounded bg-black/[0.05] px-1">E</kbd> 归档
              </span>
            )}
          </div>

          {actionEmails.length === 0 ? (
            <div className="rounded-2xl border border-dashed border-zinc-200 bg-white/50 px-5 py-7 text-center text-[13px] text-zinc-400">
              太棒了，需要你拍板和回复的事项已全部清空。
            </div>
          ) : (
            <div className="space-y-2">
              {actionEmails.map((email) => {
                const isSelected = selectedEmailId === email.id;
                return (
                  <div
                    key={email.id}
                    onClick={() => onSelectEmail(email.id)}
                    className={`group relative cursor-pointer rounded-2xl border p-3.5 transition-[background-color,border-color,box-shadow] ${
                      isSelected
                        ? 'border-blue-500/35 bg-blue-50/55 shadow-[0_2px_12px_rgba(59,130,246,0.08)]'
                        : 'border-black/[0.05] bg-white/85 hover:border-black/[0.11] hover:bg-white hover:shadow-[0_4px_16px_rgba(15,23,42,0.05)]'
                    }`}
                  >
                    <div className="flex items-start gap-3">
                      {/* 头像 + 未读点 */}
                      <div className="relative mt-0.5 shrink-0">
                        <div
                          className={`flex h-9 w-9 items-center justify-center rounded-full text-[12.5px] font-semibold ${email.avatarBg} ${email.avatarText}`}
                        >
                          {email.senderName.slice(0, 1)}
                        </div>
                        {email.unread && (
                          <span className="absolute -top-0.5 -right-0.5 h-2.5 w-2.5 rounded-full bg-blue-500 ring-2 ring-white" />
                        )}
                      </div>

                      {/* 内容主体 */}
                      <div className="min-w-0 flex-1">
                        <div className="flex h-6 items-center justify-between gap-2">
                          <div className="flex items-center gap-2 truncate">
                            {activeAccountId === 'all' && getAccount(email.accountId) && (
                              <span
                                title={`${getAccount(email.accountId)?.label} (${getAccount(email.accountId)?.protocolLabel})`}
                                className={`h-2 w-2 shrink-0 rounded-full ${getAccount(email.accountId)?.colorDot}`}
                              />
                            )}
                            <span className="text-[13.5px] font-semibold text-zinc-900">
                              {email.senderName}
                            </span>
                            {!compact && (
                              <span className="truncate text-[11.5px] text-zinc-400">
                                {email.senderRole}
                              </span>
                            )}
                          </div>

                          <div className="relative flex h-6 shrink-0 items-center justify-end">
                            {/* 悬停快捷操作：绝对定位叠加，不改变行高，彻底消除抖动 */}
                            <div className="pointer-events-none absolute right-0 flex items-center gap-1 opacity-0 transition-opacity group-hover:pointer-events-auto group-hover:opacity-100">
                              <button
                                onClick={(e) => {
                                  e.stopPropagation();
                                  onArchiveEmail(email.id);
                                }}
                                title="完成并归档 (E)"
                                className="flex h-6 w-6 items-center justify-center rounded-lg bg-zinc-100 text-zinc-600 transition-colors hover:bg-emerald-500 hover:text-white"
                              >
                                <Check className="h-3.5 w-3.5" />
                              </button>
                              <button
                                onClick={(e) => {
                                  e.stopPropagation();
                                  onSnoozeEmail(email.id);
                                }}
                                title="稍后处理 (L)"
                                className="flex h-6 w-6 items-center justify-center rounded-lg bg-zinc-100 text-zinc-600 transition-colors hover:bg-amber-500 hover:text-white"
                              >
                                <Clock className="h-3.5 w-3.5" />
                              </button>
                            </div>
                            <span className="text-[11.5px] tabular-nums text-zinc-400 transition-opacity group-hover:opacity-0">
                              {email.timeLabel}
                            </span>
                          </div>
                        </div>

                        <div className="mt-0.5 truncate text-[13.5px] font-medium text-zinc-800">
                          {email.subject}
                        </div>

                        {/* AI 一句话核心诉求 */}
                        <div className="mt-1.5 flex items-start gap-1.5 rounded-xl bg-zinc-50/90 px-2.5 py-1.5 text-[12.5px] leading-relaxed text-zinc-600 ring-1 ring-black/[0.03]">
                          <Sparkles className="mt-0.5 h-3.5 w-3.5 shrink-0 text-indigo-500" />
                          <span className={compact ? 'line-clamp-2' : ''}>
                            {email.oneLineAsk}
                          </span>
                        </div>

                        {/* 决策模型语义标签行 */}
                        <div className="mt-2 flex flex-wrap items-center gap-1.5">
                          <span
                            className={`rounded-md px-1.5 py-0.5 text-[11px] font-medium ${
                              email.decisionMeta.priority === 'high'
                                ? 'bg-blue-500/10 text-blue-700'
                                : 'bg-zinc-100 text-zinc-600'
                            }`}
                          >
                            {email.decisionMeta.intentLabel}
                          </span>
                          {email.decisionMeta.deadline && (
                            <span className="rounded-md bg-amber-500/12 px-1.5 py-0.5 text-[11px] font-medium text-amber-700">
                              截止 {email.decisionMeta.deadline}
                            </span>
                          )}
                          {email.decisionMeta.waitingDuration && (
                            <span className="text-[11px] text-zinc-400">
                              · {email.decisionMeta.waitingDuration}
                            </span>
                          )}
                          {privacy.showDecisionConfidence && !compact && (
                            <span
                              title={`决策模型 ${email.decisionMeta.modelName}（${email.decisionMeta.latencyMs}ms）：${email.decisionMeta.reason}`}
                              className="ml-auto cursor-help rounded-md bg-indigo-500/[0.06] px-1.5 py-0.5 text-[10.5px] text-indigo-600/80"
                            >
                              置信度 {email.decisionMeta.confidence}%
                            </span>
                          )}
                        </div>
                      </div>
                    </div>
                  </div>
                );
              })}
            </div>
          )}
        </section>

        {/* 区块二：跟进雷达（等 TA 回复） */}
        <section className="mb-7">
          <div className="mb-2.5 flex items-center justify-between px-1">
            <div className="flex items-center gap-2">
              <h2 className="text-[12.5px] font-semibold tracking-wide text-zinc-800">
                跟进雷达 · 等 TA 回复
              </h2>
              <span className="rounded-full bg-rose-500/10 px-2 py-0.5 text-[11px] font-medium text-rose-700 tabular-nums">
                {waitingEmails.length}
              </span>
            </div>
            {!compact && (
              <span className="text-[11.5px] text-zinc-400">
                超过 48h 未回复自动浮现
              </span>
            )}
          </div>

          <div className="space-y-2">
            {waitingEmails.map((email) => {
              const isSelected = selectedEmailId === email.id;
              return (
                <div
                  key={email.id}
                  onClick={() => onSelectEmail(email.id)}
                  className={`group flex cursor-pointer items-center justify-between gap-3 rounded-2xl border p-3.5 transition-all ${
                    isSelected
                      ? 'border-rose-400/40 bg-rose-50/45 shadow-[0_2px_12px_rgba(244,63,94,0.07)]'
                      : 'border-black/[0.05] bg-white/80 hover:border-black/[0.11] hover:bg-white'
                  }`}
                >
                  <div className="flex min-w-0 items-center gap-3">
                    <div
                      className={`flex h-8 w-8 shrink-0 items-center justify-center rounded-full text-[12px] font-semibold ${email.avatarBg} ${email.avatarText}`}
                    >
                      {email.senderName.slice(0, 1)}
                    </div>
                    <div className="min-w-0">
                      <div className="flex items-center gap-2">
                        <span className="text-[13px] font-semibold text-zinc-900">
                          {email.senderName}
                        </span>
                        <span className="rounded-md bg-rose-500/10 px-1.5 py-0.5 text-[10.5px] font-medium text-rose-700">
                          {email.decisionMeta.waitingDuration}
                        </span>
                      </div>
                      <div className="mt-0.5 truncate text-[12.5px] text-zinc-600">
                        {email.subject}
                      </div>
                    </div>
                  </div>

                  {/* 一键 AI 催办 */}
                  <button
                    onClick={(e) => {
                      e.stopPropagation();
                      const firstNudge = email.intentReplies[0]?.id;
                      onSelectEmail(email.id, firstNudge);
                    }}
                    className="inline-flex shrink-0 items-center gap-1.5 rounded-xl border border-rose-500/20 bg-rose-50/80 px-3 py-1.5 text-[12px] font-medium text-rose-700 transition hover:bg-rose-600 hover:text-white"
                  >
                    <Send className="h-3 w-3" />
                    <span>一键催办</span>
                  </button>
                </div>
              );
            })}
          </div>
        </section>

        {/* 区块三：噪音折叠简报（CC 与系统通知） */}
        <section className="pb-6">
          <div className="mb-2.5 flex items-center justify-between px-1">
            <div className="flex items-center gap-2">
              <BellOff className="h-3.5 w-3.5 text-zinc-400" />
              <h2 className="text-[12.5px] font-semibold tracking-wide text-zinc-700">
                已折叠的 CC 与系统通知
              </h2>
            </div>
            <span className="text-[11.5px] text-zinc-400">
              免打扰摘要 · 可随时展开核对
            </span>
          </div>

          {activeNoiseGroups.length === 0 ? (
            <div className="rounded-2xl border border-dashed border-zinc-200 bg-white/40 px-4 py-5 text-center text-[12.5px] text-zinc-400">
              今日所有 CC 与系统通知均已归档。
            </div>
          ) : (
            <div className="space-y-2.5">
              {activeNoiseGroups.map((group) => {
                const isExpanded = !!expandedGroups[group.id];
                const groupEmails = allEmails.filter(
                  (e) => e.noiseGroupId === group.id && !e.archived
                );

                return (
                  <div
                    key={group.id}
                    className="overflow-hidden rounded-2xl border border-black/[0.05] bg-white/65 backdrop-blur-md transition hover:border-black/[0.09]"
                  >
                    <div className="p-3.5">
                      <div className="flex items-start justify-between gap-3">
                        <button
                          onClick={() => toggleGroup(group.id)}
                          className="flex items-start gap-2.5 text-left"
                        >
                          <span className="mt-0.5 flex h-6 w-6 shrink-0 items-center justify-center rounded-lg bg-zinc-900/[0.05] text-zinc-500">
                            {isExpanded ? (
                              <ChevronDown className="h-3.5 w-3.5" />
                            ) : (
                              <ChevronRight className="h-3.5 w-3.5" />
                            )}
                          </span>
                          <div>
                            <div className="flex items-center gap-2">
                              <span className="text-[13.5px] font-semibold text-zinc-800">
                                {group.title}
                              </span>
                              <span className="rounded-full bg-zinc-900/[0.06] px-2 py-0.5 text-[10.5px] font-medium text-zinc-500">
                                {groupEmails.length} 封
                              </span>
                            </div>
                            <p className="mt-1 text-[12.5px] leading-relaxed text-zinc-600">
                              {group.aiConclusion}
                            </p>
                          </div>
                        </button>

                        <button
                          onClick={() => onArchiveNoiseGroup(group.id)}
                          className="shrink-0 rounded-xl border border-black/[0.06] bg-white px-2.5 py-1 text-[11.5px] font-medium text-zinc-600 transition hover:bg-zinc-900 hover:text-white"
                        >
                          全部归档
                        </button>
                      </div>

                      {!isExpanded && !compact && (
                        <ul className="mt-2.5 space-y-1 border-t border-black/[0.04] pt-2.5 pl-8 text-[12px] text-zinc-500">
                          {group.keyHighlights.map((hl, idx) => (
                            <li key={idx} className="flex items-center gap-2">
                              <span className="h-1 w-1 rounded-full bg-zinc-300" />
                              <span>{hl}</span>
                            </li>
                          ))}
                        </ul>
                      )}
                    </div>

                    {/* 展开明细 */}
                    {isExpanded && (
                      <div className="border-t border-black/[0.05] bg-white/80 px-3 py-2">
                        {groupEmails.map((mail) => (
                          <div
                            key={mail.id}
                            onClick={() => onSelectEmail(mail.id)}
                            className={`flex cursor-pointer items-center justify-between gap-2 rounded-xl px-2.5 py-2 text-[12.5px] transition ${
                              selectedEmailId === mail.id
                                ? 'bg-blue-50 text-blue-900'
                                : 'hover:bg-zinc-100/80'
                            }`}
                          >
                            <div className="flex min-w-0 items-center gap-2">
                              <Layers className="h-3.5 w-3.5 shrink-0 text-zinc-400" />
                              <span className="shrink-0 font-medium text-zinc-700">
                                {mail.senderName}
                              </span>
                              <span className="truncate text-zinc-500">
                                {mail.subject}
                              </span>
                            </div>
                            <span className="shrink-0 text-[11px] text-zinc-400">
                              {mail.timeLabel}
                            </span>
                          </div>
                        ))}
                      </div>
                    )}
                  </div>
                );
              })}
            </div>
          )}
        </section>
      </div>
    </div>
  );
};
