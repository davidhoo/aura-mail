import React, { useEffect, useState } from 'react';
import { CloudOff, Loader2, RotateCcw } from 'lucide-react';
import { AIUnavailableState } from '../services/mailClient';

interface AIUnavailableHintProps {
  state: AIUnavailableState | null;
  retrying: boolean;
  onRetry: () => void;
  /** 是否展示「剩余 N 秒后自动重试」的倒计时（熔断退避到期前的自动探测） */
  showCountdown?: boolean;
}

const formatRemain = (sec: number): string => {
  if (sec <= 0) return '即将自动重试';
  if (sec < 60) return `约 ${sec} 秒后自动重试`;
  const minutes = Math.ceil(sec / 60);
  return `约 ${minutes} 分钟后自动重试`;
};

/** 把剩余秒数在本地按整秒递减，避免为了倒计时反复调用后端。 */
const useRemainingSec = (state: AIUnavailableState | null): number => {
  const [remain, setRemain] = useState(state?.retryInSec ?? 0);

  useEffect(() => {
    setRemain(state?.retryInSec ?? 0);
    if (!state?.unavailable || !state.retryAt) return;
    const timer = window.setInterval(() => {
      setRemain(Math.max(0, Math.ceil((state.retryAt! - Date.now()) / 1000)));
    }, 1000);
    return () => window.clearInterval(timer);
  }, [state?.unavailable, state?.retryAt, state?.retryInSec]);

  return remain;
};

/**
 * 中性提示：AI 服务（邮件智能分类 / 阅读与写信助手）暂时不可用时统一展示，
 * 不把网络不可达渲染成每封邮件各自报错，并提供手动重试入口。
 */
export const AIUnavailableHint: React.FC<AIUnavailableHintProps> = ({
  state,
  retrying,
  onRetry,
  showCountdown = true,
}) => {
  const remain = useRemainingSec(state);
  if (!state?.unavailable) return null;

  const isDecision = (state.scope ?? 'decision') === 'decision';
  const title = isDecision
    ? '邮件智能分类服务暂时无法连接'
    : 'AI 助手服务暂时无法连接';
  const detail = isDecision
    ? '已暂停自动重试，稍后自动恢复；恢复前的新邮件保持未分类，不会丢失。'
    : '暂时无法生成摘要或起草回复，稍后自动恢复。';

  return (
    <div
      role="status"
      className="flex items-start gap-2 rounded-2xl border border-amber-500/18 bg-amber-50/70 px-3 py-2.5 text-[11.5px] text-amber-900"
    >
      <CloudOff className="mt-0.5 h-3.5 w-3.5 shrink-0 text-amber-600" />
      <div className="min-w-0 flex-1">
        <p className="font-medium leading-relaxed">{title}</p>
        <p className="mt-0.5 leading-relaxed text-amber-800/80">{detail}</p>
        {showCountdown && (
          <p className="mt-1 text-[11px] text-amber-800/70">{formatRemain(remain)}</p>
        )}
      </div>
      <button
        type="button"
        disabled={retrying}
        onClick={onRetry}
        className="inline-flex shrink-0 items-center gap-1 rounded-lg border border-amber-600/20 bg-white/80 px-2 py-1 text-[11px] font-medium text-amber-900 transition hover:bg-white disabled:opacity-50"
      >
        {retrying ? (
          <Loader2 className="h-3 w-3 animate-spin" />
        ) : (
          <RotateCcw className="h-3 w-3" />
        )}
        <span>{retrying ? '重试中…' : '立即重试'}</span>
      </button>
    </div>
  );
};
