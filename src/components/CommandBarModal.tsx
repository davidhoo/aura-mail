import React, { useEffect, useRef, useState } from 'react';
import { Portal, Z_LAYER } from './FloatingLayer';
import {
  ArrowRight,
  Cpu,
  Search,
  Settings2,
  Sparkles,
  X,
} from 'lucide-react';
import { EmailItem } from '../types';

interface CommandBarModalProps {
  open: boolean;
  emails: EmailItem[];
  onClose: () => void;
  onSelectEmail: (id: string) => void;
  onOpenSettings: () => void;
}

const PRESET_PROMPTS = [
  '汇总今天所有需要我拍板或回复的事，按截止时间排序',
  '目前有哪些发出去超期还没收到回复的跟进项？',
  '11 月内部推理集群的云账单花了多少钱？超预算了吗？',
];

export const CommandBarModal: React.FC<CommandBarModalProps> = ({
  open,
  emails,
  onClose,
  onSelectEmail,
  onOpenSettings,
}) => {
  const [query, setQuery] = useState('');
  const [aiAnswer, setAiAnswer] = useState<string | null>(null);
  const [loading, setLoading] = useState(false);
  const inputRef = useRef<HTMLInputElement>(null);

  useEffect(() => {
    if (open) {
      setQuery('');
      setAiAnswer(null);
      setLoading(false);
      setTimeout(() => inputRef.current?.focus(), 40);
    }
  }, [open]);

  if (!open) return null;

  const matchedEmails = query.trim()
    ? emails.filter(
        (e) =>
          e.subject.toLowerCase().includes(query.toLowerCase()) ||
          e.senderName.toLowerCase().includes(query.toLowerCase()) ||
          e.oneLineAsk.toLowerCase().includes(query.toLowerCase())
      )
    : [];

  const runAiQuery = (q: string) => {
    const prompt = q.trim();
    if (!prompt) return;
    setQuery(prompt);
    setLoading(true);
    setAiAnswer(null);

    setTimeout(() => {
      if (prompt.includes('拍板') || prompt.includes('截止') || prompt.includes('今日')) {
        setAiAnswer(
          '基于内网大模型检索，今天最紧迫的 3 项待办按截止时间排序如下：\n\n1. 【今日 18:00 前 · 最高优】陈志远（技术 VP）：确认 2027 Q1 4 张 H200 推理节点预算是否全额保留。\n2. 【今天内 · 中高优】许佳宁（HRBP）：给出 Mac 客户端前端架构师陆沉的终面评语与 P7+ 定级意见（对方周四前需回复竞品 Offer）。\n3. 【周三 14:30 前】周明轩：确认星辰科技纯内网模式安全问卷，并确认周三下午 14:30 技术评审会（你该时段日历空闲）。'
        );
      } else if (prompt.includes('超期') || prompt.includes('跟进') || prompt.includes('回复')) {
        setAiAnswer(
          '决策模型监测到 2 项超过 48 小时未收到对方回复的跟进项：\n\n• 法务部 · 张敏：《年度 AI 模型推理服务采购协议 V2》已发出 3 天未回，可能影响 1 月算力锁单。\n• 设计部 · 苏婉清：《macOS 26 液态玻璃动效参数排期》已发出 51 小时未回，研发明天下午需要参数。\n\n建议直接在「今日聚焦 → 跟进雷达」点击“一键催办”。'
        );
      } else if (prompt.includes('账单') || prompt.includes('钱') || prompt.includes('算力')) {
        setAiAnswer(
          '已从折叠的「系统通知与财务账单」中提取：2026 年 11 月内部推理集群结算单总费用为 ¥28,420.00，环比上月下降 6.1%，当前预算使用率为 81.2%，未触发 ¥35,000 预算预警。'
        );
      } else {
        setAiAnswer(
          `已通过公司内网大模型（corp-qwen3-72b）检索你的全部工作邮件：\n针对「${prompt}」，共扫描 ${emails.length} 封活跃会话，找到 ${matchedEmails.length} 封高度相关邮件。你可以直接点击下方结果进入对应线程，或在阅读页使用一键意图拟稿。`
        );
      }
      setLoading(false);
    }, 340);
  };

  return (
    <Portal>
      <div
        onClick={onClose}
        style={{ zIndex: Z_LAYER.modal }}
        className="fixed inset-0 flex items-start justify-center bg-zinc-950/20 px-4 pt-[11vh] backdrop-blur-[4px]"
      >
      <div
        onClick={(e) => e.stopPropagation()}
        className="glass-capsule w-full max-w-[620px] overflow-hidden rounded-2xl border border-black/[0.08]"
      >
        {/* 输入头部 */}
        <div className="flex items-center gap-2.5 border-b border-black/[0.06] px-4 py-3.5">
          <Search className="h-4 w-4 shrink-0 text-indigo-500" />
          <input
            ref={inputRef}
            type="text"
            value={query}
            onChange={(e) => setQuery(e.target.value)}
            onKeyDown={(e) => {
              if (e.key === 'Enter') {
                e.preventDefault();
                runAiQuery(query);
              } else if (e.key === 'Escape') {
                onClose();
              }
            }}
            placeholder="搜索邮件，或直接向内网 AI 提问（回车执行）..."
            className="w-full bg-transparent text-[14px] text-zinc-900 placeholder:text-zinc-400 focus:outline-none"
          />
          <button
            onClick={() => runAiQuery(query)}
            className="inline-flex shrink-0 items-center gap-1 rounded-lg bg-indigo-600 px-2.5 py-1 text-[11.5px] font-medium text-white hover:bg-indigo-500"
          >
            <Sparkles className="h-3 w-3" />
            <span>问 AI</span>
          </button>
          <button
            onClick={onClose}
            className="rounded-lg p-1 text-zinc-400 hover:bg-black/[0.05] hover:text-zinc-700"
          >
            <X className="h-4 w-4" />
          </button>
        </div>

        {/* 内容体 */}
        <div className="max-h-[420px] overflow-y-auto p-3.5">
          {/* AI 回答区 */}
          {loading && (
            <div className="mb-3 flex items-center gap-2 rounded-xl bg-indigo-50/70 px-3.5 py-3 text-[12.5px] text-indigo-700">
              <Cpu className="h-4 w-4 animate-spin" />
              <span>正在调用公司内网大模型检索上下文...</span>
            </div>
          )}

          {aiAnswer && (
            <div className="ai-insight-card mb-3.5 rounded-xl p-3.5">
              <div className="mb-1.5 flex items-center justify-between text-[11.5px] font-medium text-indigo-700">
                <span className="inline-flex items-center gap-1">
                  <Sparkles className="h-3.5 w-3.5" />
                  内网 AI 跨邮件回答
                </span>
                <span className="text-indigo-500/80">corp-qwen3-72b · 纯内网</span>
              </div>
              <div className="whitespace-pre-line text-[13px] leading-relaxed text-zinc-700">
                {aiAnswer}
              </div>
            </div>
          )}

          {/* 快捷提问示例 */}
          {!aiAnswer && !loading && !query.trim() && (
            <div className="mb-3">
              <div className="mb-1.5 px-2 text-[11px] font-medium text-zinc-400">
                试试直接问 AI
              </div>
              <div className="space-y-1">
                {PRESET_PROMPTS.map((p, idx) => (
                  <button
                    key={idx}
                    onClick={() => runAiQuery(p)}
                    className="flex w-full items-center justify-between rounded-xl px-2.5 py-2 text-left text-[13px] text-zinc-700 transition hover:bg-indigo-50/70 hover:text-indigo-900"
                  >
                    <span className="flex items-center gap-2">
                      <Sparkles className="h-3.5 w-3.5 shrink-0 text-indigo-500" />
                      <span>{p}</span>
                    </span>
                    <ArrowRight className="h-3.5 w-3.5 text-zinc-300" />
                  </button>
                ))}
              </div>
            </div>
          )}

          {/* 匹配的邮件列表 */}
          {matchedEmails.length > 0 && (
            <div className="mb-3">
              <div className="mb-1.5 px-2 text-[11px] font-medium text-zinc-400">
                匹配到的邮件 ({matchedEmails.length})
              </div>
              <div className="space-y-1">
                {matchedEmails.slice(0, 5).map((e) => (
                  <button
                    key={e.id}
                    onClick={() => {
                      onSelectEmail(e.id);
                      onClose();
                    }}
                    className="flex w-full items-center justify-between gap-3 rounded-xl px-2.5 py-2 text-left transition hover:bg-black/[0.04]"
                  >
                    <div className="min-w-0">
                      <div className="truncate text-[13px] font-medium text-zinc-900">
                        {e.subject}
                      </div>
                      <div className="truncate text-[11.5px] text-zinc-500">
                        {e.senderName} · {e.oneLineAsk}
                      </div>
                    </div>
                    <span className="shrink-0 rounded-md bg-zinc-100 px-1.5 py-0.5 text-[10.5px] text-zinc-500">
                      {e.decisionMeta.intentLabel}
                    </span>
                  </button>
                ))}
              </div>
            </div>
          )}

          {/* 快捷系统操作 */}
          <div className="border-t border-black/[0.05] pt-2.5">
            <button
              onClick={() => {
                onClose();
                onOpenSettings();
              }}
              className="flex w-full items-center justify-between rounded-xl px-2.5 py-2 text-[12.5px] text-zinc-600 transition hover:bg-black/[0.04] hover:text-zinc-900"
            >
              <span className="flex items-center gap-2">
                <Settings2 className="h-3.5 w-3.5 text-zinc-400" />
                <span>打开 AI 引擎接入与模型路由设置</span>
              </span>
              <kbd className="rounded bg-black/[0.05] px-1.5 py-0.5 text-[10px] text-zinc-400">
                ⌘,
              </kbd>
            </button>
          </div>
        </div>
      </div>
      </div>
    </Portal>
  );
};
