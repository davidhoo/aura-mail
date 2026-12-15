import React, { useEffect, useState } from 'react';
import {
  Bot,
  CalendarPlus,
  Check,
  CheckCircle2,
  Clock,
  Copy,
  Cpu,
  FileText,
  Paperclip,
  Reply,
  Send,
  SendHorizonal,
  Sparkles,
  Star,
  Wand2,
  X,
} from 'lucide-react';
import { EmailItem, MailAccount, MCPConfig, PrivacyGuardrails } from '../types';

interface EmailReaderProps {
  email: EmailItem;
  account?: MailAccount;
  mcpConfig: MCPConfig;
  initialDraftIntentId?: string | null;
  privacy: PrivacyGuardrails;
  onClose: () => void;
  onArchive: (id: string) => void;
  onSnooze: (id: string) => void;
  onToggleStar: (id: string) => void;
  onMarkWaiting: (id: string) => void;
  onSendReply: (emailId: string, body: string, trackFollowUp: boolean) => void;
  onCopyMCPRef: (email: EmailItem) => void;
  onSimulateAgentDraft: (email: EmailItem) => { allowed: boolean; draftBody?: string; reason?: string };
}

export const EmailReader: React.FC<EmailReaderProps> = ({
  email,
  account,
  mcpConfig,
  initialDraftIntentId,
  privacy,
  onClose,
  onArchive,
  onSnooze,
  onToggleStar,
  onMarkWaiting,
  onSendReply,
  onCopyMCPRef,
  onSimulateAgentDraft,
}) => {
  const [composerOpen, setComposerOpen] = useState(false);
  const [draftText, setDraftText] = useState('');
  const [draftSource, setDraftSource] = useState<'user' | 'mcp-agent'>('user');
  const [intentInput, setIntentInput] = useState('');
  const [isGenerating, setIsGenerating] = useState(false);
  const [trackFollowUp, setTrackFollowUp] = useState(true);
  const [actionAdded, setActionAdded] = useState(false);
  const [copiedRef, setCopiedRef] = useState(false);

  useEffect(() => {
    setActionAdded(false);
    setCopiedRef(false);
    setDraftSource('user');
    if (initialDraftIntentId) {
      const target = email.intentReplies.find((r) => r.id === initialDraftIntentId);
      if (target) {
        setDraftText(target.draftBody);
        setComposerOpen(true);
        return;
      }
    }
    setComposerOpen(false);
    setDraftText('');
    setIntentInput('');
  }, [email.id, initialDraftIntentId]);

  const handleCopyRefClick = () => {
    onCopyMCPRef(email);
    setCopiedRef(true);
    setTimeout(() => setCopiedRef(false), 1800);
  };

  const handleTriggerAgentDraft = () => {
    const res = onSimulateAgentDraft(email);
    if (!res.allowed || !res.draftBody) return;
    setComposerOpen(true);
    setDraftSource('mcp-agent');
    setIsGenerating(true);
    setDraftText('');
    setTimeout(() => {
      setDraftText(res.draftBody || '');
      setIsGenerating(false);
    }, 360);
  };

  const handleSelectIntentChip = (body: string) => {
    setComposerOpen(true);
    setIsGenerating(true);
    setDraftText('');
    setTimeout(() => {
      setDraftText(body);
      setIsGenerating(false);
    }, 260);
  };

  const handleExpandCustomIntent = () => {
    const raw = intentInput.trim();
    if (!raw) return;
    setIsGenerating(true);
    setTimeout(() => {
      const expanded = `${email.senderName}你好，\n\n关于「${email.subject.replace(/^Re:\s*/i, '')}」，我的意见如下：\n${raw}。\n\n如有任何细节需要进一步对齐，随时告诉我，我们可以直接推进。\n\n谢谢！`;
      setDraftText(expanded);
      setIntentInput('');
      setIsGenerating(false);
    }, 320);
  };

  const handleSend = () => {
    if (!draftText.trim()) return;
    onSendReply(email.id, draftText.trim(), trackFollowUp);
    setComposerOpen(false);
    setDraftText('');
  };

  return (
    <div className="relative flex h-full flex-col bg-white/95">
      {/* 顶部栏 */}
      <header className="flex shrink-0 items-center justify-between gap-3 border-b border-black/[0.05] px-6 py-3.5">
        <div className="flex min-w-0 items-center gap-2.5">
          <button
            onClick={onClose}
            title="关闭阅读视图 (Esc)"
            className="flex h-7 w-7 shrink-0 items-center justify-center rounded-lg text-zinc-400 transition hover:bg-black/[0.05] hover:text-zinc-800"
          >
            <X className="h-4 w-4" />
          </button>
          <h2 className="truncate text-[15px] font-semibold text-zinc-900">
            {email.subject}
          </h2>
        </div>

        <div className="flex shrink-0 items-center gap-1.5">
          {account && (
            <span
              title={`${account.email} (${account.protocolLabel})`}
              className="hidden items-center gap-1.5 rounded-lg bg-zinc-100/90 px-2 py-1 text-[11px] font-medium text-zinc-600 xl:inline-flex"
            >
              <span className={`h-1.5 w-1.5 rounded-full ${account.colorDot}`} />
              <span>{account.label}</span>
            </span>
          )}
          <button
            onClick={handleCopyRefClick}
            title={`复制 MCP 引用 URI (aura://mail/${email.id}) 发给编码 Agent`}
            className="inline-flex items-center gap-1 rounded-lg border border-black/[0.07] bg-white px-2 py-1 text-[11.5px] font-medium text-zinc-600 transition hover:border-indigo-500/30 hover:bg-indigo-50/50 hover:text-indigo-700"
          >
            {copiedRef ? (
              <Check className="h-3 w-3 text-emerald-600" />
            ) : (
              <Copy className="h-3 w-3" />
            )}
            <span>{copiedRef ? '已复制 URI' : 'MCP 引用'}</span>
          </button>
          <button
            onClick={handleTriggerAgentDraft}
            title={
              mcpConfig.enabled
                ? '模拟外部编码 Agent 通过 Local MCP 读取此邮件并回写草稿'
                : '请先在设置中开启 Local MCP Server'
            }
            className="inline-flex items-center gap-1 rounded-lg border border-indigo-500/20 bg-indigo-50/60 px-2 py-1 text-[11.5px] font-medium text-indigo-700 transition hover:bg-indigo-600 hover:text-white"
          >
            <Bot className="h-3 w-3" />
            <span>Agent 拟稿</span>
          </button>
          <button
            onClick={() => onToggleStar(email.id)}
            title="星标 (S)"
            className={`flex h-7 w-7 items-center justify-center rounded-lg transition ${
              email.starred
                ? 'bg-amber-500/12 text-amber-500'
                : 'text-zinc-400 hover:bg-black/[0.05] hover:text-zinc-700'
            }`}
          >
            <Star className={`h-4 w-4 ${email.starred ? 'fill-amber-500' : ''}`} />
          </button>
          <button
            onClick={() => onMarkWaiting(email.id)}
            title="移入等 TA 回复雷达 (F)"
            className={`inline-flex items-center gap-1 rounded-lg border px-2.5 py-1 text-[11.5px] font-medium transition ${
              email.category === 'waiting'
                ? 'border-rose-500/25 bg-rose-50 text-rose-700'
                : 'border-black/[0.07] bg-white text-zinc-600 hover:bg-zinc-50'
            }`}
          >
            <SendHorizonal className="h-3 w-3" />
            <span>{email.category === 'waiting' ? '追踪中' : '追踪回复'}</span>
          </button>
        </div>
      </header>

      {/* 可滚动正文区（底部预留安全区，绝不被悬浮胶囊遮挡） */}
      <div className="flex-1 overflow-y-auto px-6 pt-5 pb-52">
        <div className="mx-auto max-w-[680px]">
          {/* AI-First 脉络洞察卡片 */}
          <div className="ai-insight-card mb-6 rounded-2xl p-4">
            <div className="mb-2.5 flex flex-wrap items-center justify-between gap-2">
              <div className="flex items-center gap-1.5 text-[12px] font-semibold text-indigo-800">
                <Sparkles className="h-3.5 w-3.5 text-indigo-600" />
                <span>AI 脉络总结</span>
              </div>
              <div className="flex items-center gap-2 text-[11px] text-indigo-600/80">
                <span className="inline-flex items-center gap-1">
                  <Cpu className="h-3 w-3" />
                  {email.decisionMeta.modelName} · {email.decisionMeta.latencyMs}ms
                </span>
                {privacy.showDecisionConfidence && (
                  <span className="rounded-full bg-indigo-500/10 px-2 py-0.5 font-medium">
                    {email.decisionMeta.intentLabel} ({email.decisionMeta.confidence}%)
                  </span>
                )}
              </div>
            </div>

            <ul className="space-y-1.5 text-[13px] leading-relaxed text-zinc-700">
              {email.aiSummaryPoints.map((pt, idx) => (
                <li key={idx} className="flex items-start gap-2">
                  <span className="mt-2 h-1.5 w-1.5 shrink-0 rounded-full bg-indigo-400" />
                  <span>{pt}</span>
                </li>
              ))}
            </ul>

            <div className="mt-3 flex flex-wrap items-center justify-between gap-2 border-t border-indigo-500/10 pt-2.5 text-[11.5px] text-zinc-500">
              <span>判定依据：{email.decisionMeta.reason}</span>
            </div>

            {email.extractedAction && (
              <div className="mt-3 flex items-center justify-between gap-3 rounded-xl bg-white/80 px-3 py-2 ring-1 ring-indigo-500/12">
                <div className="flex items-center gap-2 text-[12.5px]">
                  <CalendarPlus className="h-4 w-4 shrink-0 text-blue-600" />
                  <div>
                    <div className="font-medium text-zinc-800">
                      {email.extractedAction.label}
                    </div>
                    <div className="text-[11px] text-zinc-500">
                      {email.extractedAction.detail}
                    </div>
                  </div>
                </div>
                <button
                  onClick={() => setActionAdded(true)}
                  disabled={actionAdded}
                  className={`shrink-0 rounded-lg px-2.5 py-1 text-[11.5px] font-medium transition ${
                    actionAdded
                      ? 'bg-emerald-500/12 text-emerald-700'
                      : 'bg-zinc-900 text-white hover:bg-zinc-700'
                  }`}
                >
                  {actionAdded ? (
                    <span className="inline-flex items-center gap-1">
                      <CheckCircle2 className="h-3.5 w-3.5" />
                      已加入
                    </span>
                  ) : email.extractedAction.type === 'calendar' ? (
                    '写入日历'
                  ) : (
                    '转入待办'
                  )}
                </button>
              </div>
            )}
          </div>

          {/* 原始邮件 Thread（完全可溯源） */}
          <div className="space-y-5">
            {email.messages.map((msg, idx) => (
              <article
                key={msg.id}
                className={`rounded-2xl border p-5 ${
                  idx === email.messages.length - 1
                    ? 'border-black/[0.07] bg-white shadow-[0_2px_10px_rgba(15,23,42,0.03)]'
                    : 'border-black/[0.045] bg-zinc-50/70'
                }`}
              >
                <div className="mb-3.5 flex items-start justify-between gap-3">
                  <div className="flex items-center gap-3">
                    <div
                      className={`flex h-9 w-9 shrink-0 items-center justify-center rounded-full text-[12.5px] font-semibold ${msg.avatarBg} ${msg.avatarText}`}
                    >
                      {msg.senderName.slice(0, 1)}
                    </div>
                    <div>
                      <div className="flex items-center gap-2">
                        <span className="text-[13.5px] font-semibold text-zinc-900">
                          {msg.senderName}
                        </span>
                        <span className="text-[11.5px] text-zinc-400">
                          {msg.senderRole}
                        </span>
                      </div>
                      <div className="mt-0.5 text-[11.5px] text-zinc-400">
                        发送至 {msg.to.join('、')}
                        {msg.cc && msg.cc.length > 0 && ` · 抄送 ${msg.cc.join('、')}`}
                      </div>
                    </div>
                  </div>
                  <span className="shrink-0 text-[11.5px] tabular-nums text-zinc-400">
                    {msg.timestamp}
                  </span>
                </div>

                <div className="whitespace-pre-line text-[14px] leading-[1.78] text-zinc-700">
                  {msg.body}
                </div>

                {msg.attachments && msg.attachments.length > 0 && (
                  <div className="mt-4 space-y-2 border-t border-black/[0.05] pt-3.5">
                    {msg.attachments.map((att, aIdx) => (
                      <div
                        key={aIdx}
                        className="flex flex-wrap items-center justify-between gap-2 rounded-xl border border-black/[0.06] bg-zinc-50/80 px-3 py-2"
                      >
                        <div className="flex items-center gap-2.5">
                          <div className="flex h-7 w-7 items-center justify-center rounded-lg bg-white text-zinc-500 shadow-xs">
                            <FileText className="h-3.5 w-3.5" />
                          </div>
                          <div>
                            <div className="flex items-center gap-1.5 text-[12.5px] font-medium text-zinc-800">
                              <Paperclip className="h-3 w-3 shrink-0 text-zinc-400" />
                              <span className="truncate">{att.name}</span>
                              <span className="shrink-0 whitespace-nowrap text-[11px] font-normal text-zinc-400">
                                ({att.size})
                              </span>
                            </div>
                            {att.aiHint && (
                              <div className="mt-0.5 text-[11px] text-indigo-600">
                                {att.aiHint}
                              </div>
                            )}
                          </div>
                        </div>
                      </div>
                    ))}
                  </div>
                )}
              </article>
            ))}
          </div>
        </div>
      </div>

      {/* 底部渐隐过渡层 + 悬浮交互区 */}
      <div className="pointer-events-none absolute inset-x-0 bottom-0 bg-gradient-to-t from-white via-white/95 to-transparent px-6 pt-10 pb-5">
        <div className="pointer-events-auto mx-auto max-w-[680px]">
          {composerOpen ? (
            /* 展开的 AI 意图回复面板 */
            <div className="glass-capsule rounded-2xl border border-black/[0.08] p-3.5">
              <div className="mb-2.5 flex items-center justify-between">
                <div className="flex items-center gap-2 text-[12px] font-medium text-zinc-700">
                  {draftSource === 'mcp-agent' ? (
                    <>
                      <Bot className="h-3.5 w-3.5 text-indigo-600" />
                      <span>外部 Agent 已通过 MCP 回写草稿（仅草稿 · 需你确认发送）</span>
                    </>
                  ) : (
                    <>
                      <Sparkles className="h-3.5 w-3.5 text-indigo-500" />
                      <span>回复给 {email.senderName}</span>
                    </>
                  )}
                </div>
                <button
                  onClick={() => setComposerOpen(false)}
                  className="rounded-lg p-1 text-zinc-400 hover:bg-black/[0.05] hover:text-zinc-700"
                >
                  <X className="h-3.5 w-3.5" />
                </button>
              </div>

              {/* 大白话意图扩写栏 */}
              <div className="mb-2.5 flex items-center gap-2 rounded-xl bg-zinc-100/80 px-2.5 py-1.5">
                <Wand2 className="h-3.5 w-3.5 shrink-0 text-indigo-500" />
                <input
                  type="text"
                  value={intentInput}
                  onChange={(e) => setIntentInput(e.target.value)}
                  onKeyDown={(e) => {
                    if (e.key === 'Enter') {
                      e.preventDefault();
                      handleExpandCustomIntent();
                    }
                  }}
                  placeholder="输入一句简短意图（如：同意，但推迟到周五），按回车由内网模型扩写..."
                  className="w-full bg-transparent text-[12px] text-zinc-800 placeholder:text-zinc-400 focus:outline-none"
                />
                <button
                  onClick={handleExpandCustomIntent}
                  className="shrink-0 rounded-lg bg-white px-2 py-0.5 text-[11px] font-medium text-indigo-600 shadow-xs hover:bg-indigo-50"
                >
                  扩写
                </button>
              </div>

              <textarea
                rows={5}
                value={isGenerating ? '内网大模型正在结合上下文生成草稿...' : draftText}
                onChange={(e) => setDraftText(e.target.value)}
                onKeyDown={(e) => {
                  if ((e.metaKey || e.ctrlKey) && e.key === 'Enter') {
                    e.preventDefault();
                    handleSend();
                  }
                }}
                placeholder="在此审阅或修改回复内容..."
                className="w-full resize-none rounded-xl border border-black/[0.06] bg-white px-3 py-2.5 text-[13.5px] leading-relaxed text-zinc-800 focus:border-blue-500/40 focus:outline-none"
              />

              <div className="mt-2.5 flex flex-wrap items-center justify-between gap-2">
                <label className="flex cursor-pointer items-center gap-1.5 text-[11.5px] text-zinc-500">
                  <input
                    type="checkbox"
                    checked={trackFollowUp}
                    onChange={(e) => setTrackFollowUp(e.target.checked)}
                    className="rounded border-zinc-300 text-blue-600 focus:ring-blue-500"
                  />
                  <span>发送后若 48h 未回，自动加入「等 TA 回复」</span>
                </label>

                <div className="flex items-center gap-2">
                  {privacy.neverAutoSend && (
                    <span className="text-[11px] text-zinc-400">
                      人工确认后发出
                    </span>
                  )}
                  <button
                    onClick={handleSend}
                    disabled={!draftText.trim() || isGenerating}
                    className="inline-flex items-center gap-1.5 rounded-xl bg-zinc-900 px-3.5 py-1.5 text-[12.5px] font-medium text-white transition hover:bg-zinc-700 disabled:opacity-40"
                  >
                    <Send className="h-3.5 w-3.5" />
                    <span>发送</span>
                    <kbd className="rounded bg-white/15 px-1 text-[10px]">⌘↵</kbd>
                  </button>
                </div>
              </div>
            </div>
          ) : (
            /* 收起态：AI 意图回复芯片 + 悬浮快捷键审阅胶囊 */
            <div className="flex flex-col items-center gap-2.5">
              {email.intentReplies.length > 0 && (
                <div className="flex flex-wrap items-center justify-center gap-1.5">
                  {email.intentReplies.map((opt) => (
                    <button
                      key={opt.id}
                      onClick={() => handleSelectIntentChip(opt.draftBody)}
                      className="inline-flex items-center gap-1 rounded-full border border-indigo-500/15 bg-white/95 px-2.5 py-1 text-[11.5px] font-medium text-zinc-700 shadow-xs backdrop-blur-md transition hover:-translate-y-0.5 hover:border-indigo-500/35 hover:bg-indigo-50/70 hover:text-indigo-800"
                    >
                      <Sparkles className="h-3 w-3 shrink-0 text-indigo-500" />
                      <span>{opt.label}</span>
                    </button>
                  ))}
                </div>
              )}

              {/* 升级版悬浮审阅胶囊 */}
              <div className="glass-capsule inline-flex items-center gap-1 rounded-full border border-black/[0.07] p-1.5">
                <button
                  onClick={() => onArchive(email.id)}
                  className="inline-flex items-center gap-1.5 rounded-full px-3 py-1.5 text-[12.5px] font-medium text-zinc-700 transition hover:bg-emerald-500/12 hover:text-emerald-700"
                >
                  <Check className="h-3.5 w-3.5" />
                  <span>完成</span>
                  <kbd className="rounded bg-black/[0.05] px-1 text-[10px] text-zinc-400">
                    E
                  </kbd>
                </button>
                <button
                  onClick={() => onSnooze(email.id)}
                  className="inline-flex items-center gap-1.5 rounded-full px-3 py-1.5 text-[12.5px] font-medium text-zinc-700 transition hover:bg-amber-500/12 hover:text-amber-700"
                >
                  <Clock className="h-3.5 w-3.5" />
                  <span>稍后</span>
                  <kbd className="rounded bg-black/[0.05] px-1 text-[10px] text-zinc-400">
                    L
                  </kbd>
                </button>
                <div className="mx-0.5 h-4 w-px bg-black/[0.08]" />
                <button
                  onClick={() => setComposerOpen(true)}
                  className="inline-flex items-center gap-1.5 rounded-full bg-zinc-900 px-3.5 py-1.5 text-[12.5px] font-medium text-white transition hover:bg-zinc-700"
                >
                  <Reply className="h-3.5 w-3.5" />
                  <span>回复</span>
                  <kbd className="rounded bg-white/15 px-1 text-[10px]">R</kbd>
                </button>
              </div>
            </div>
          )}
        </div>
      </div>
    </div>
  );
};
