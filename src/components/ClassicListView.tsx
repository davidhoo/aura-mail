import React, { useState } from 'react';
import { Check, Clock, Sparkles } from 'lucide-react';
import { EmailItem, MailAccount, NavView } from '../types';

interface ClassicListViewProps {
  view: NavView;
  emails: EmailItem[];
  accounts: MailAccount[];
  activeAccountId: string;
  selectedEmailId: string | null;
  compact: boolean;
  onSelectEmail: (id: string) => void;
  onArchiveEmail: (id: string) => void;
  onSnoozeEmail: (id: string) => void;
}

const VIEW_TITLES: Record<NavView, { title: string; desc: string }> = {
  today: { title: '今日聚焦', desc: 'AI 实时分流简报' },
  inbox: { title: '全部收件箱', desc: '经典全量时间线，保留 AI 意图标签与快速筛选' },
  'needs-reply': { title: '待我回复', desc: '决策模型识别出包含明确提问或审批请求的邮件' },
  'waiting-on': { title: '等 TA 回复', desc: '你发出去且对方尚未给出结果的跟进事项' },
  snoozed: { title: '稍后处理', desc: '已延后提醒的邮件' },
  archived: { title: '已归档', desc: '已完成处理的历史邮件' },
};

export const ClassicListView: React.FC<ClassicListViewProps> = ({
  view,
  emails,
  accounts,
  activeAccountId,
  selectedEmailId,
  compact,
  onSelectEmail,
  onArchiveEmail,
  onSnoozeEmail,
}) => {
  const [filter, setFilter] = useState<'all' | 'unread' | 'action'>('all');
  const getAccount = (accountId: string) => accounts.find((a) => a.id === accountId);

  const filtered = emails.filter((e) => {
    if (filter === 'unread') return e.unread;
    if (filter === 'action') return e.category === 'action' || e.category === 'waiting';
    return true;
  });

  const meta = VIEW_TITLES[view];

  return (
    <div
      className={`flex h-full flex-col overflow-y-auto ${
        compact ? 'px-4 py-5' : 'px-8 py-7'
      }`}
    >
      <div className={compact ? 'w-full' : 'mx-auto w-full max-w-[780px]'}>
        <header className="mb-5 flex flex-wrap items-end justify-between gap-3">
          <div>
            <h1 className="text-[20px] font-semibold tracking-tight text-zinc-900">
              {meta.title}
            </h1>
            <p className="mt-0.5 text-[12.5px] text-zinc-500">{meta.desc}</p>
          </div>

          {view === 'inbox' && (
            <div className="flex items-center rounded-xl bg-black/[0.04] p-0.5 text-[12px]">
              {(
                [
                  ['all', '全部'],
                  ['action', '仅看重要'],
                  ['unread', '未读'],
                ] as const
              ).map(([key, label]) => (
                <button
                  key={key}
                  onClick={() => setFilter(key)}
                  className={`rounded-lg px-2.5 py-1 font-medium transition ${
                    filter === key
                      ? 'bg-white text-zinc-900 shadow-xs'
                      : 'text-zinc-500 hover:text-zinc-800'
                  }`}
                >
                  {label}
                </button>
              ))}
            </div>
          )}
        </header>

        {filtered.length === 0 ? (
          <div className="rounded-2xl border border-dashed border-zinc-200 bg-white/50 py-14 text-center text-[13px] text-zinc-400">
            当前视图下没有符合条件的邮件。
          </div>
        ) : (
          <div className="space-y-1.5">
            {filtered.map((email) => {
              const isSelected = selectedEmailId === email.id;
              return (
                <div
                  key={email.id}
                  onClick={() => onSelectEmail(email.id)}
                  className={`group flex cursor-pointer items-start gap-3 rounded-2xl border px-3.5 py-3 transition-[background-color,border-color,box-shadow] ${
                    isSelected
                      ? 'border-blue-500/35 bg-blue-50/55 shadow-xs'
                      : 'border-black/[0.045] bg-white/80 hover:border-black/[0.1] hover:bg-white'
                  }`}
                >
                  <div className="relative mt-0.5 shrink-0">
                    <div
                      className={`flex h-8 w-8 items-center justify-center rounded-full text-[12px] font-semibold ${email.avatarBg} ${email.avatarText}`}
                    >
                      {email.senderName.slice(0, 1)}
                    </div>
                    {email.unread && (
                      <span className="absolute -top-0.5 -right-0.5 h-2 w-2 rounded-full bg-blue-500 ring-2 ring-white" />
                    )}
                  </div>

                  <div className="min-w-0 flex-1">
                    <div className="flex h-6 items-center justify-between gap-2">
                      <div className="flex items-center gap-2 truncate">
                        {activeAccountId === 'all' && getAccount(email.accountId) && (
                          <span
                            title={`${getAccount(email.accountId)?.label} (${getAccount(email.accountId)?.protocolLabel})`}
                            className={`h-2 w-2 shrink-0 rounded-full ${getAccount(email.accountId)?.colorDot}`}
                          />
                        )}
                        <span
                          className={`text-[13px] ${
                            email.unread
                              ? 'font-semibold text-zinc-900'
                              : 'font-medium text-zinc-700'
                          }`}
                        >
                          {email.senderName}
                        </span>
                        <span className="rounded-md bg-zinc-100 px-1.5 py-0.5 text-[10.5px] font-medium text-zinc-600">
                          {email.decisionMeta.intentLabel}
                        </span>
                      </div>

                      <div className="relative flex h-6 shrink-0 items-center justify-end">
                        {!email.archived && (
                          <div className="pointer-events-none absolute right-0 flex items-center gap-1 opacity-0 transition-opacity group-hover:pointer-events-auto group-hover:opacity-100">
                            <button
                              onClick={(e) => {
                                e.stopPropagation();
                                onArchiveEmail(email.id);
                              }}
                              title="归档 (E)"
                              className="flex h-6 w-6 items-center justify-center rounded-lg bg-zinc-100 text-zinc-600 transition-colors hover:bg-emerald-500 hover:text-white"
                            >
                              <Check className="h-3.5 w-3.5" />
                            </button>
                            <button
                              onClick={(e) => {
                                e.stopPropagation();
                                onSnoozeEmail(email.id);
                              }}
                              title="稍后 (L)"
                              className="flex h-6 w-6 items-center justify-center rounded-lg bg-zinc-100 text-zinc-600 transition-colors hover:bg-amber-500 hover:text-white"
                            >
                              <Clock className="h-3.5 w-3.5" />
                            </button>
                          </div>
                        )}
                        <span
                          className={`text-[11px] tabular-nums text-zinc-400 transition-opacity ${
                            !email.archived ? 'group-hover:opacity-0' : ''
                          }`}
                        >
                          {email.timeLabel}
                        </span>
                      </div>
                    </div>

                    <div className="mt-0.5 truncate text-[13px] font-medium text-zinc-800">
                      {email.subject}
                    </div>
                    <div className="mt-0.5 flex items-center gap-1 truncate text-[12px] text-zinc-500">
                      <Sparkles className="h-3 w-3 shrink-0 text-indigo-400" />
                      <span className="truncate">{email.oneLineAsk}</span>
                    </div>
                  </div>
                </div>
              );
            })}
          </div>
        )}
      </div>
    </div>
  );
};
