import { useEffect, useState } from 'react';
import { ContactProfile, mailClient } from './mailClient';

const profileCache = new Map<string, ContactProfile>();
const inflightEmails = new Set<string>();
const listeners = new Set<() => void>();

function notifyListeners() {
  for (const fn of listeners) {
    fn();
  }
}

export function getCachedContactProfile(email?: string): ContactProfile | undefined {
  const key = (email || '').trim().toLowerCase();
  if (!key) return undefined;
  return profileCache.get(key);
}

/** 批量异步拉取并缓存同事真实头像与组织名片（自动去重防并发风暴）。 */
export async function prefetchContactProfiles(accountId: string, emails: string[]): Promise<void> {
  const pending: string[] = [];
  const seen = new Set<string>();
  for (const raw of emails) {
    const key = (raw || '').trim().toLowerCase();
    if (!key || !key.includes('@') || seen.has(key)) continue;
    seen.add(key);
    if (profileCache.has(key) || inflightEmails.has(key)) continue;
    pending.push(key);
    inflightEmails.add(key);
  }
  if (pending.length === 0) return;

  try {
    // 分批调用（每批最多 8 个），兼顾首屏响应与后端限流
    for (let i = 0; i < pending.length; i += 8) {
      const batch = pending.slice(i, i + 8);
      try {
        const res = await mailClient.resolveContactProfiles(accountId || 'all', batch);
        let updated = false;
        for (const [k, v] of Object.entries(res || {})) {
          const norm = k.trim().toLowerCase();
          if (norm) {
            profileCache.set(norm, v);
            updated = true;
          }
        }
        if (updated) {
          notifyListeners();
        }
      } catch {
        // 静默忽略网络瞬断，保持字母头像回退
      }
    }
  } finally {
    for (const key of pending) {
      inflightEmails.delete(key);
    }
  }
}

/** React Hook：订阅指定邮箱列表的同事头像与组织名片，并在缺失时自动按需懒拉取。 */
export function useContactProfiles(
  accountId: string,
  emails: string[]
): Record<string, ContactProfile> {
  const [, setVersion] = useState(0);

  useEffect(() => {
    const onUpdate = () => setVersion((v) => v + 1);
    listeners.add(onUpdate);
    return () => {
      listeners.delete(onUpdate);
    };
  }, []);

  const depKey = emails
    .map((e) => (e || '').trim().toLowerCase())
    .filter((e) => e.includes('@'))
    .slice(0, 40)
    .join(',');

  useEffect(() => {
    if (!depKey) return;
    const list = depKey.split(',');
    void prefetchContactProfiles(accountId, list);
  }, [accountId, depKey]);

  const snapshot: Record<string, ContactProfile> = {};
  for (const raw of emails) {
    const key = (raw || '').trim().toLowerCase();
    if (!key) continue;
    const cached = profileCache.get(key);
    if (cached) {
      snapshot[key] = cached;
    }
  }
  return snapshot;
}
