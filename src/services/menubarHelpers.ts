/** 菜单栏 AI 简报面板的纯逻辑辅助函数（方便 Node 单测直连）。 */

export function formatRelativeSyncTime(unixMs: number, nowMs = Date.now()): string {
  if (!unixMs || unixMs <= 0) return '尚未同步';
  const diffSec = Math.max(0, Math.floor((nowMs - unixMs) / 1000));
  if (diffSec < 15) return '刚刚同步';
  if (diffSec < 60) return `${diffSec} 秒前同步`;
  const diffMin = Math.floor(diffSec / 60);
  if (diffMin < 60) return `${diffMin} 分钟前同步`;
  const diffHour = Math.floor(diffMin / 60);
  if (diffHour < 24) return `${diffHour} 小时前同步`;
  const diffDay = Math.floor(diffHour / 24);
  return `${diffDay} 天前同步`;
}

export function overviewSourceMeta(source: string, stale: boolean): {
  label: string;
  tone: 'ai' | 'fallback' | 'empty';
} {
  if (source === 'ai' && !stale) {
    return { label: 'AI 概览', tone: 'ai' };
  }
  if (source === 'empty') {
    return { label: '实时状态', tone: 'empty' };
  }
  if (stale) {
    return { label: '待更新 · 规则概览', tone: 'fallback' };
  }
  return { label: '规则概览', tone: 'fallback' };
}

export function actionTypeMeta(actionType: string): {
  label: string;
  primaryButtonLabel: string;
  mainWindowAction: 'reply-message' | 'open-message' | 'followup-message' | 'archive_noise';
} {
  switch (actionType) {
    case 'reply':
      return {
        label: '需回复',
        primaryButtonLabel: '起草回复',
        mainWindowAction: 'reply-message',
      };
    case 'followup':
      return {
        label: '等回复',
        primaryButtonLabel: '起草催办',
        mainWindowAction: 'followup-message',
      };
    case 'archive_noise':
      return {
        label: '低噪清理',
        primaryButtonLabel: '一键归档',
        mainWindowAction: 'archive_noise',
      };
    default:
      return {
        label: '待审阅',
        primaryButtonLabel: '打开查看',
        mainWindowAction: 'open-message',
      };
  }
}

export function priorityDotColorClass(priority: string): string {
  switch (priority) {
    case 'high':
      return 'bg-rose-500';
    case 'low':
      return 'bg-zinc-400';
    default:
      return 'bg-blue-500';
  }
}

export function shouldHideMenuBarOnKey(key: string): boolean {
  return key === 'Escape';
}
