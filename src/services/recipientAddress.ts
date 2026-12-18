import type { EmailAddress, MessageDetail, MessageSummary } from './mailClient';

// 前后端统一校验收件人邮箱：先于去空白拒绝 C0/C1 控制字符（含 U+0085）与零宽/格式字符（含 U+FEFF），再剥离可选 smtp: 前缀并拒绝 EX 路由、多 @、空本地部/域名及内部空白。
export function recipientAddress(raw: string | undefined) {
  if (!raw || /[\x00-\x1f\x7f-\x9f\p{Cf}]/u.test(raw)) {
    return '';
  }
  let value = raw.trim();
  if (/^smtp:/i.test(value)) {
    value = value.slice(5).trim();
  }
  if (!value || /^\/o=/i.test(value) || /^ex:/i.test(value)) {
    return '';
  }
  return /^[^\s<>@:]+@[^\s<>@:]+$/.test(value) ? value : '';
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

function countValidRecipientEmails(list: EmailAddress[] | undefined): number {
  if (!list || list.length === 0) return 0;
  let count = 0;
  for (const item of list) {
    if (recipientAddress(item.email)) count += 1;
  }
  return count;
}

// 按目标条目逐项补空：保留目标原有顺序、已有有效地址与未解析条目，绝不删减条目或按重排/重名猜测身份。
function mergeRecipientListPerItem(
  target: EmailAddress[] | undefined,
  source: EmailAddress[] | undefined
): EmailAddress[] | undefined {
  if (!source || source.length === 0 || countValidRecipientEmails(source) === 0) {
    return target;
  }
  if (!target || target.length === 0) {
    return source
      .map((item) => ({ name: item.name, email: recipientAddress(item.email) }))
      .filter((item) => item.name.trim() !== '' || item.email !== '');
  }
  if (target.length !== source.length) {
    return target;
  }
  const nameCounts = new Map<string, number>();
  for (let i = 0; i < target.length; i += 1) {
    const na = target[i].name.trim();
    const nb = source[i].name.trim();
    if (!na || !nb || na.toLowerCase() !== nb.toLowerCase()) {
      return target;
    }
    const ea = recipientAddress(target[i].email);
    const eb = recipientAddress(source[i].email);
    if (ea && eb && ea.toLowerCase() !== eb.toLowerCase()) {
      return target;
    }
    const key = na.toLowerCase();
    nameCounts.set(key, (nameCounts.get(key) ?? 0) + 1);
  }
  const out = target.map((item) => ({ ...item }));
  for (let i = 0; i < out.length; i += 1) {
    const ea = recipientAddress(out[i].email);
    const eb = recipientAddress(source[i].email);
    const key = out[i].name.trim().toLowerCase();
    if (!ea && eb && nameCounts.get(key) === 1) {
      out[i].email = eb;
    }
  }
  return out;
}

function sameAddressList(a: EmailAddress[] | undefined, b: EmailAddress[] | undefined): boolean {
  const la = a ?? [];
  const lb = b ?? [];
  if (la.length !== lb.length) return false;
  for (let i = 0; i < la.length; i += 1) {
    if (la[i].name !== lb[i].name || la[i].email !== lb[i].email) return false;
  }
  return true;
}

export type RecipientDetailPatch = Pick<
  MessageDetail,
  'id' | 'to' | 'cc' | 'recipientWarning' | 'syncedSiblingIds'
>;

export interface VersionedRecipientPatch {
  version: number;
  detail: RecipientDetailPatch;
}

export function recipientListsConflict(
  a: EmailAddress[] | undefined,
  b: EmailAddress[] | undefined
): boolean {
  const la = (a ?? []).filter((item) => item.name.trim() !== '' || item.email.trim() !== '');
  const lb = (b ?? []).filter((item) => item.name.trim() !== '' || item.email.trim() !== '');
  if (la.length === 0 || lb.length === 0) return false;
  if (la.length !== lb.length) return true;
  for (let i = 0; i < la.length; i += 1) {
    const na = la[i].name.trim().toLowerCase();
    const nb = lb[i].name.trim().toLowerCase();
    if (na && nb && na !== nb) return true;
    const ea = recipientAddress(la[i].email).toLowerCase();
    const eb = recipientAddress(lb[i].email).toLowerCase();
    if (ea && eb && ea !== eb) return true;
  }
  return false;
}

// 仅提取回填列表所需的轻量字段，避免把正文或内嵌图片长期滞留在补丁历史中。
export function toMinimalRecipientPatch(detail: RecipientDetailPatch): RecipientDetailPatch {
  const normalizeList = (list: EmailAddress[] | undefined) =>
    list?.map((item) => ({
      name: item.name,
      email: recipientAddress(item.email),
    }));
  return {
    id: detail.id,
    to: normalizeList(detail.to) ?? [],
    cc: normalizeList(detail.cc),
    recipientWarning: detail.recipientWarning,
    syncedSiblingIds: detail.syncedSiblingIds ? [...detail.syncedSiblingIds] : undefined,
  };
}

// 根据仍在途中的列表/聚焦/搜索请求起始版本回收已过期补丁，既防止丢失慢请求所需补丁，也避免无界增长。
export function pruneObsoleteRecipientPatches(
  patches: readonly VersionedRecipientPatch[],
  activeSnapshotVersions: Iterable<number>
): VersionedRecipientPatch[] {
  let minVersion = Infinity;
  for (const v of activeSnapshotVersions) {
    if (v < minVersion) minVersion = v;
  }
  if (!Number.isFinite(minVersion)) {
    return [];
  }
  return patches.filter((entry) => entry.version > minVersion);
}

// 详情回填后只更新当前邮件以及后端确认的跨文件夹副本 ID，避免前端自行放宽匹配。
export function patchSummaryRecipients(
  m: MessageSummary,
  detail: RecipientDetailPatch
): MessageSummary {
  if (m.id === detail.id) {
    return { ...m, to: detail.to ?? m.to, cc: detail.cc ?? m.cc, bodyCached: true };
  }
  if (!detail.syncedSiblingIds || !detail.syncedSiblingIds.includes(m.id)) {
    return m;
  }
  if (recipientListsConflict(m.to, detail.to) || recipientListsConflict(m.cc, detail.cc)) {
    return m;
  }
  const nextTo = mergeRecipientListPerItem(m.to, detail.to);
  const nextCc = mergeRecipientListPerItem(m.cc, detail.cc);
  if (sameAddressList(m.to, nextTo) && sameAddressList(m.cc, nextCc)) return m;
  return { ...m, to: nextTo ?? m.to, cc: nextCc ?? m.cc };
}

// 防止列表/今日聚焦/搜索在飞行期间返回的旧快照覆盖较新的详情回填补丁。
export function applyPendingRecipientPatches(
  m: MessageSummary,
  patches: readonly VersionedRecipientPatch[],
  sinceVersion: number
): MessageSummary {
  let cur = m;
  for (const entry of patches) {
    if (entry.version > sinceVersion) {
      cur = patchSummaryRecipients(cur, entry.detail);
    }
  }
  return cur;
}
