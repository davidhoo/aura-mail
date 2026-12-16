import { useEffect, useMemo, useState } from 'react';

/** 阅读远程图片的本机偏好。默认关闭，避免追踪像素在打开邮件时回连。 */
export interface RemoteImageSettings {
  /** 为 true 时，所有邮件的阅读、打印与导出 PDF 都加载 http/https 图片。 */
  loadAll: boolean;
}

export const DEFAULT_REMOTE_IMAGE_SETTINGS: RemoteImageSettings = {
  loadAll: false,
};

const STORAGE_KEY = 'aura-mail.remote-images.v1';
const CHANGE_EVENT = 'aura-mail:remote-images-changed';
const ALLOWED_STORAGE_KEY = 'aura-mail.remote-images.allowed.v1';
const ALLOWED_CHANGE_EVENT = 'aura-mail:remote-images-allowed-changed';
/** 逐封放行只保留最近使用的记录，避免本机偏好无限变长。 */
const MAX_ALLOWED_MESSAGES = 2000;

export function loadRemoteImageSettings(): RemoteImageSettings {
  try {
    const raw = window.localStorage.getItem(STORAGE_KEY);
    if (!raw) return { ...DEFAULT_REMOTE_IMAGE_SETTINGS };
    const parsed = JSON.parse(raw) as Partial<RemoteImageSettings>;
    return {
      loadAll: parsed?.loadAll === true,
    };
  } catch {
    return { ...DEFAULT_REMOTE_IMAGE_SETTINGS };
  }
}

export function saveRemoteImageSettings(next: RemoteImageSettings): RemoteImageSettings {
  const normalized: RemoteImageSettings = { loadAll: next.loadAll === true };
  try {
    window.localStorage.setItem(STORAGE_KEY, JSON.stringify(normalized));
  } catch {
    // 忽略受限存储环境异常
  }
  window.dispatchEvent(new CustomEvent<RemoteImageSettings>(CHANGE_EVENT, { detail: normalized }));
  return normalized;
}

/** 订阅并更新远程图片偏好（设置页与阅读器即时同步）。 */
export function useRemoteImageSettings(): [
  RemoteImageSettings,
  (patch: Partial<RemoteImageSettings>) => void,
] {
  const [settings, setSettings] = useState<RemoteImageSettings>(() => loadRemoteImageSettings());

  useEffect(() => {
    const onChanged = (ev: Event) => {
      const detail = (ev as CustomEvent<RemoteImageSettings>).detail;
      if (detail) {
        setSettings({ loadAll: detail.loadAll === true });
      }
    };
    window.addEventListener(CHANGE_EVENT, onChanged);
    return () => window.removeEventListener(CHANGE_EVENT, onChanged);
  }, []);

  const updateSettings = (patch: Partial<RemoteImageSettings>) => {
    const current = loadRemoteImageSettings();
    const next = saveRemoteImageSettings({
      loadAll: patch.loadAll === undefined ? current.loadAll : patch.loadAll === true,
    });
    setSettings(next);
  };

  return [settings, updateSettings];
}

function normalizeAllowedIds(raw: unknown): string[] {
  if (!Array.isArray(raw)) return [];
  const seen = new Set<string>();
  const ids: string[] = [];
  for (const item of raw) {
    if (typeof item !== 'string') continue;
    const id = item.trim();
    if (!id || seen.has(id)) continue;
    seen.add(id);
    ids.push(id);
  }
  if (ids.length > MAX_ALLOWED_MESSAGES) {
    return ids.slice(ids.length - MAX_ALLOWED_MESSAGES);
  }
  return ids;
}

/** 读取用户曾点过「加载此邮件图片」的邮件 id。全局开关关闭时，这些邮件再次打开仍自动加载。 */
export function loadAllowedRemoteImageMessageIds(): string[] {
  try {
    const raw = window.localStorage.getItem(ALLOWED_STORAGE_KEY);
    if (!raw) return [];
    return normalizeAllowedIds(JSON.parse(raw));
  } catch {
    return [];
  }
}

export function isRemoteImagesAllowedForMessage(messageId: string): boolean {
  const id = messageId.trim();
  if (!id) return false;
  return loadAllowedRemoteImageMessageIds().includes(id);
}

/** 记住这一封可以加载远程图片，并把最近使用的记录留在列表末尾。 */
export function rememberRemoteImagesForMessage(messageId: string): string[] {
  const id = messageId.trim();
  const current = loadAllowedRemoteImageMessageIds();
  if (!id) return current;
  const next = current.filter((item) => item !== id);
  next.push(id);
  const capped = next.length > MAX_ALLOWED_MESSAGES ? next.slice(next.length - MAX_ALLOWED_MESSAGES) : next;
  try {
    window.localStorage.setItem(ALLOWED_STORAGE_KEY, JSON.stringify(capped));
  } catch {
    // 忽略受限存储环境异常
  }
  window.dispatchEvent(new CustomEvent<string[]>(ALLOWED_CHANGE_EVENT, { detail: capped }));
  return capped;
}

/** 订阅逐封放行记录，阅读器切换邮件时立即知道是否跳过提示。 */
export function useAllowedRemoteImageMessages(): [
  ReadonlySet<string>,
  (messageId: string) => void,
] {
  const [ids, setIds] = useState<string[]>(() => loadAllowedRemoteImageMessageIds());

  useEffect(() => {
    const onChanged = (ev: Event) => {
      const detail = (ev as CustomEvent<string[]>).detail;
      setIds(Array.isArray(detail) ? normalizeAllowedIds(detail) : loadAllowedRemoteImageMessageIds());
    };
    window.addEventListener(ALLOWED_CHANGE_EVENT, onChanged);
    return () => window.removeEventListener(ALLOWED_CHANGE_EVENT, onChanged);
  }, []);

  const allowed = useMemo(() => new Set(ids), [ids]);

  const allowMessage = (messageId: string) => {
    setIds(rememberRemoteImagesForMessage(messageId));
  };

  return [allowed, allowMessage];
}
