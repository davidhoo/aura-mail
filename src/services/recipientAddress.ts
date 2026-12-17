import type { MessageDetail } from './mailClient';

// 旧缓存可能包含 EX 路由地址。名片、复制和撰写共用同一判断。
export function recipientAddress(raw: string | undefined) {
  const value = raw?.trim() ?? '';
  return /^[^\s<>@:]+@[^\s<>@:]+$/.test(value) && !/^\/o=/i.test(value) ? value : '';
}

export function recipientHint(
  loading: boolean,
  error: string | null,
  detail: Pick<MessageDetail, 'recipientWarning'> | null
) {
  if (loading && !detail) return '正在获取邮箱地址';
  if (detail?.recipientWarning || (!detail && error)) return '暂时无法获取邮箱地址';
  return '未提供邮箱地址';
}
