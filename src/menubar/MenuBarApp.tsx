import React, { useCallback, useEffect, useRef, useState } from 'react';
import {
  Archive,
  Check,
  Clock,
  ExternalLink,
  Loader2,
  PenSquare,
  RefreshCw,
  Settings,
  Sparkles,
} from 'lucide-react';
import {
  mailClient,
  MenuBarActionItem,
  MenuBarSnapshot,
} from '../services/mailClient';
import {
  actionTypeMeta,
  formatRelativeSyncTime,
  overviewSourceMeta,
  priorityDotColorClass,
  shouldHideMenuBarOnKey,
} from '../services/menubarHelpers';
import { AIUnavailableHint } from '../components/AIUnavailableHint';

/**
 * macOS 顶部菜单栏原生 Popover 面板（Ambient Inbox）。
 * - 瞬时层 0ms 读取本地快照，绝不同步阻塞等大模型；
 * - 语义层展示指纹缓存的 AI 概览与 Top 行动建议；
 * - 严格保持 Draft-Only 安全红线：回复与催办仅唤醒主窗口打开草稿撰写弹窗。
 */
export function MenuBarApp() {
  const [snapshot, setSnapshot] = useState<MenuBarSnapshot | null>(null);
  const [loading, setLoading] = useState(true);
  const [syncing, setSyncing] = useState(false);
  const [refreshingAI, setRefreshingAI] = useState(false);
  const [busyActionId, setBusyActionId] = useState<string | null>(null);
  const [toast, setToast] = useState<string | null>(null);
  const toastTimerRef = useRef<number | null>(null);

  const showToast = useCallback((msg: string) => {
    setToast(msg);
    if (toastTimerRef.current) window.clearTimeout(toastTimerRef.current);
    toastTimerRef.current = window.setTimeout(() => setToast(null), 2200);
  }, []);

  const loadSnapshot = useCallback(async () => {
    try {
      const next = await mailClient.getMenuBarSnapshot();
      setSnapshot(next);
    } catch {
      // 保持已有快照不闪烁
    } finally {
      setLoading(false);
    }
  }, []);

  useEffect(() => {
    void loadSnapshot();
    const offMenuBar = mailClient.onMenuBarUpdated(() => {
      void loadSnapshot();
    });
    const offMail = mailClient.onMailUpdated(() => {
      void loadSnapshot();
    });
    const onFocus = () => {
      void loadSnapshot();
    };
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.isComposing) return;
      if (shouldHideMenuBarOnKey(e.key)) {
        e.preventDefault();
        void mailClient.hideMenuBarPanel();
      }
    };
    window.addEventListener('focus', onFocus);
    window.addEventListener('keydown', onKeyDown);
    return () => {
      offMenuBar();
      offMail();
      window.removeEventListener('focus', onFocus);
      window.removeEventListener('keydown', onKeyDown);
      if (toastTimerRef.current) window.clearTimeout(toastTimerRef.current);
    };
  }, [loadSnapshot]);

  const handleSyncNow = async () => {
    if (syncing) return;
    setSyncing(true);
    try {
      await mailClient.triggerBackgroundSyncNow();
      await loadSnapshot();
      showToast('已完成同步');
    } catch {
      showToast('同步失败，请稍后重试');
    } finally {
      setSyncing(false);
    }
  };

  const handleRefreshOverview = async () => {
    if (refreshingAI) return;
    setRefreshingAI(true);
    try {
      const next = await mailClient.refreshMenuBarOverview(true);
      setSnapshot(next);
      showToast(next.overview.source === 'ai' ? 'AI 概览已更新' : '已按最新本地状态刷新');
    } catch {
      showToast('刷新概览失败');
    } finally {
      setRefreshingAI(false);
    }
  };

  const handlePrimaryAction = async (item: MenuBarActionItem) => {
    const meta = actionTypeMeta(item.actionType);
    if (meta.mainWindowAction === 'archive_noise') {
      const ids = item.noiseMessageIds ?? [];
      if (ids.length === 0) return;
      setBusyActionId(item.id);
      try {
        await mailClient.batchSetLocalArchived(ids, true);
        await loadSnapshot();
        showToast(`已本地归档 ${ids.length} 封通知`);
      } catch {
        showToast('批量归档失败');
      } finally {
        setBusyActionId(null);
      }
      return;
    }
    if (!item.messageId) {
      await mailClient.openMainWindowFromMenuBar('focus-today', '');
      return;
    }
    await mailClient.openMainWindowFromMenuBar(meta.mainWindowAction, item.messageId);
  };

  const handleArchiveSingle = async (item: MenuBarActionItem) => {
    if (!item.messageId) return;
    setBusyActionId(item.id);
    try {
      await mailClient.setLocalArchived(item.messageId, true);
      await loadSnapshot();
      showToast('已标记完成并本地归档');
    } catch {
      showToast('归档失败');
    } finally {
      setBusyActionId(null);
    }
  };

  const handleSnoozeSingle = async (item: MenuBarActionItem) => {
    if (!item.messageId) return;
    setBusyActionId(item.id);
    try {
      const until = new Date(Date.now() + 3 * 3600 * 1000).toISOString();
      await mailClient.setLocalSnoozed(item.messageId, until);
      await loadSnapshot();
      showToast('已推迟 3 小时提醒');
    } catch {
      showToast('推迟失败');
    } finally {
      setBusyActionId(null);
    }
  };

  const overview = snapshot?.overview;
  const sourceMeta = overview ? overviewSourceMeta(overview.source, overview.stale) : null;

  return (
    <div className="menubar-shell flex h-full w-full flex-col overflow-hidden text-zinc-900 select-none">
      {/* 顶栏：品牌状态 + 手动同步 + 唤醒主窗口 */}
      <header className="flex shrink-0 items-center justify-between border-b border-black/[0.06] bg-white/55 px-4 py-3 backdrop-blur-md">
        <div className="flex min-w-0 items-center gap-2">
          <div className="flex h-6 w-6 shrink-0 items-center justify-center rounded-lg bg-gradient-to-br from-indigo-500 to-blue-600 text-white shadow-xs">
            <Sparkles className="h-3.5 w-3.5" />
          </div>
          <div className="min-w-0">
            <div className="text-[13px] font-semibold leading-tight text-zinc-900">Aura Mail</div>
            <div className="mt-0.5 text-[10.5px] leading-none text-zinc-500">
              {snapshot ? formatRelativeSyncTime(snapshot.lastSyncAt) : '正在读取状态…'}
            </div>
          </div>
        </div>
        <div className="flex shrink-0 items-center gap-1">
          <button
            type="button"
            disabled={syncing}
            onClick={() => void handleSyncNow()}
            title="立即同步"
            aria-label="立即同步"
            className="flex h-7 w-7 items-center justify-center rounded-lg text-zinc-600 transition hover:bg-black/[0.06] hover:text-zinc-900 disabled:opacity-50"
          >
            <RefreshCw className={`h-3.5 w-3.5 ${syncing ? 'animate-spin text-blue-600' : ''}`} />
          </button>
          <button
            type="button"
            onClick={() => void mailClient.openMainWindowFromMenuBar('focus-today', '')}
            title="打开主窗口"
            aria-label="打开主窗口"
            className="flex h-7 w-7 items-center justify-center rounded-lg text-zinc-600 transition hover:bg-black/[0.06] hover:text-zinc-900"
          >
            <ExternalLink className="h-3.5 w-3.5" />
          </button>
        </div>
      </header>

      {/* 可滚动主体区域 */}
      <main className="flex-1 space-y-3 overflow-y-auto px-3.5 py-3">
        {loading && !snapshot ? (
          <div className="flex h-44 items-center justify-center gap-2 text-[12px] text-zinc-500">
            <Loader2 className="h-3.5 w-3.5 animate-spin" />
            <span>正在生成收件箱概览…</span>
          </div>
        ) : (
          <>
            {/* 四格数字状态带 */}
            <section className="grid grid-cols-4 gap-2">
              {[
                { label: '收件未读', value: snapshot?.unreadCount ?? 0, tone: 'text-zinc-900' },
                { label: '待你行动', value: snapshot?.actionCount ?? 0, tone: 'text-blue-700' },
                { label: '超期跟进', value: snapshot?.waitingCount ?? 0, tone: 'text-rose-600' },
                { label: '已折叠', value: snapshot?.noiseCount ?? 0, tone: 'text-zinc-500' },
              ].map((stat) => (
                <button
                  key={stat.label}
                  type="button"
                  onClick={() => void mailClient.openMainWindowFromMenuBar('focus-today', '')}
                  className="rounded-xl border border-black/[0.06] bg-white/75 px-2 py-2 text-left transition hover:bg-white"
                >
                  <div className={`text-[18px] font-semibold leading-tight tabular-nums ${stat.tone}`}>
                    {stat.value}
                  </div>
                  <div className="mt-0.5 text-[10px] text-zinc-500">{stat.label}</div>
                </button>
              ))}
            </section>

            {/* AI 服务不可用中性提示 */}
            {snapshot?.aiUnavailable?.unavailable && (
              <AIUnavailableHint
                state={snapshot.aiUnavailable}
                retrying={refreshingAI}
                onRetry={() => void handleRefreshOverview()}
              />
            )}

            {/* AI 概览卡片 */}
            <section className="rounded-2xl border border-indigo-500/14 bg-gradient-to-br from-indigo-50/75 via-white/90 to-blue-50/55 p-3 shadow-2xs">
              <div className="flex items-center justify-between gap-2">
                <div className="flex items-center gap-1.5">
                  <Sparkles className="h-3.5 w-3.5 text-indigo-600" />
                  <span className="text-[11.5px] font-semibold text-zinc-800">收件箱概览</span>
                  {sourceMeta && (
                    <span
                      className={`rounded-md px-1.5 py-0.5 text-[10px] font-medium ${
                        sourceMeta.tone === 'ai'
                          ? 'bg-indigo-500/12 text-indigo-700'
                          : 'bg-black/[0.05] text-zinc-600'
                      }`}
                    >
                      {sourceMeta.label}
                    </span>
                  )}
                </div>
                <button
                  type="button"
                  disabled={refreshingAI || !snapshot?.aiEnabled || !snapshot?.llmConfigured}
                  onClick={() => void handleRefreshOverview()}
                  title={
                    snapshot?.aiEnabled && snapshot?.llmConfigured
                      ? '重新调用 AI 刷新概览'
                      : '请在设置中开启 AI 引擎后刷新'
                  }
                  className="inline-flex h-6 items-center gap-1 rounded-lg border border-black/[0.06] bg-white/80 px-2 text-[10.5px] font-medium text-zinc-600 transition hover:bg-white hover:text-zinc-900 disabled:opacity-45"
                >
                  {refreshingAI ? (
                    <Loader2 className="h-2.5 w-2.5 animate-spin" />
                  ) : (
                    <RefreshCw className="h-2.5 w-2.5" />
                  )}
                  <span>刷新</span>
                </button>
              </div>
              <p className="mt-2 text-[12.5px] leading-relaxed font-medium text-zinc-800">
                {overview?.headline || '暂无概览数据'}
              </p>
              {overview && overview.bullets.length > 0 && (
                <ul className="mt-1.5 space-y-1">
                  {overview.bullets.map((bullet, idx) => (
                    <li
                      key={`${idx}-${bullet}`}
                      className="flex items-start gap-1.5 text-[11px] leading-relaxed text-zinc-600"
                    >
                      <span className="mt-1.5 h-1 w-1 shrink-0 rounded-full bg-indigo-400" />
                      <span>{bullet}</span>
                    </li>
                  ))}
                </ul>
              )}
            </section>

            {/* 下一步行动建议列表 */}
            <section className="space-y-1.5">
              <div className="flex items-center justify-between px-0.5">
                <h2 className="text-[11px] font-semibold tracking-wide text-zinc-500">
                  下一步行动建议
                </h2>
                <span className="text-[10px] text-zinc-400">回复仅起草草稿</span>
              </div>

              {!overview || overview.nextActions.length === 0 ? (
                <div className="rounded-xl border border-dashed border-black/[0.08] bg-white/50 px-3 py-5 text-center text-[11.5px] text-zinc-500">
                  当前没有需要立即处理的建议事项
                </div>
              ) : (
                <div className="space-y-1.5">
                  {overview.nextActions.map((item) => {
                    const meta = actionTypeMeta(item.actionType);
                    const busy = busyActionId === item.id;
                    const isNoise = item.actionType === 'archive_noise';
                    return (
                      <article
                        key={item.id}
                        className="group relative rounded-xl border border-black/[0.06] bg-white/80 p-2.5 transition hover:border-blue-500/20 hover:bg-white"
                      >
                        <div className="flex items-start justify-between gap-2">
                          <div className="min-w-0 flex-1">
                            <div className="flex items-center gap-1.5">
                              <span
                                className={`h-1.5 w-1.5 shrink-0 rounded-full ${priorityDotColorClass(item.priority)}`}
                              />
                              <span className="rounded bg-black/[0.05] px-1.5 py-0.5 text-[9.5px] font-medium text-zinc-600">
                                {meta.label}
                              </span>
                              {item.senderName && (
                                <span className="truncate text-[10.5px] text-zinc-500">
                                  {item.senderName}
                                </span>
                              )}
                            </div>
                            <button
                              type="button"
                              onClick={() =>
                                void (item.messageId
                                  ? mailClient.openMainWindowFromMenuBar('open-message', item.messageId)
                                  : handlePrimaryAction(item))
                              }
                              className="mt-1 block w-full truncate text-left text-[12px] font-medium text-zinc-900 hover:text-blue-700"
                            >
                              {item.title}
                            </button>
                            <p className="mt-0.5 line-clamp-1 text-[10.5px] text-zinc-500">
                              {item.reason}
                            </p>
                          </div>
                        </div>

                        {/* 固定高度动作条，零布局抖动 */}
                        <div className="mt-2 flex h-6 items-center justify-between gap-1.5">
                          <button
                            type="button"
                            disabled={busy}
                            onClick={() => void handlePrimaryAction(item)}
                            className="inline-flex h-6 items-center gap-1 rounded-lg bg-zinc-900 px-2.5 text-[10.5px] font-medium text-white transition hover:bg-zinc-800 disabled:opacity-50"
                          >
                            {busy ? (
                              <Loader2 className="h-3 w-3 animate-spin" />
                            ) : isNoise ? (
                              <Archive className="h-3 w-3" />
                            ) : null}
                            <span>{item.suggestedAction || meta.primaryButtonLabel}</span>
                          </button>

                          {!isNoise && item.messageId && (
                            <div className="flex items-center gap-1 opacity-75 transition-opacity group-hover:opacity-100">
                              <button
                                type="button"
                                disabled={busy}
                                onClick={() => void handleArchiveSingle(item)}
                                title="完成并本地归档"
                                aria-label="完成并本地归档"
                                className="flex h-6 w-6 items-center justify-center rounded-lg border border-black/[0.06] bg-white text-zinc-500 transition hover:bg-emerald-50 hover:text-emerald-600"
                              >
                                <Check className="h-3 w-3" />
                              </button>
                              <button
                                type="button"
                                disabled={busy}
                                onClick={() => void handleSnoozeSingle(item)}
                                title="稍后 3 小时提醒"
                                aria-label="稍后 3 小时提醒"
                                className="flex h-6 w-6 items-center justify-center rounded-lg border border-black/[0.06] bg-white text-zinc-500 transition hover:bg-amber-50 hover:text-amber-600"
                              >
                                <Clock className="h-3 w-3" />
                              </button>
                            </div>
                          )}
                        </div>
                      </article>
                    );
                  })}
                </div>
              )}
            </section>
          </>
        )}
      </main>

      {/* 底部轻提示浮层（不挤占布局高度） */}
      {toast && (
        <div className="pointer-events-none fixed inset-x-0 bottom-12 z-30 flex justify-center">
          <div className="rounded-full bg-zinc-900/90 px-3 py-1 text-[11px] font-medium text-white shadow-lg">
            {toast}
          </div>
        </div>
      )}

      {/* 固定底栏：撰写 / 工作台 / 设置 */}
      <footer className="flex shrink-0 items-center justify-between border-t border-black/[0.06] bg-white/60 px-3 py-2 backdrop-blur-md">
        <button
          type="button"
          onClick={() => void mailClient.openMainWindowFromMenuBar('compose', '')}
          className="inline-flex h-7 items-center gap-1.5 rounded-lg px-2.5 text-[11.5px] font-medium text-zinc-700 transition hover:bg-black/[0.06] hover:text-zinc-900"
        >
          <PenSquare className="h-3.5 w-3.5" />
          <span>撰写新邮件</span>
        </button>
        <div className="flex items-center gap-1">
          <button
            type="button"
            onClick={() => void mailClient.openMainWindowFromMenuBar('focus-today', '')}
            className="inline-flex h-7 items-center gap-1 rounded-lg px-2.5 text-[11.5px] font-medium text-indigo-700 transition hover:bg-indigo-500/10"
          >
            <span>进入工作台</span>
          </button>
          <button
            type="button"
            onClick={() => void mailClient.openMainWindowFromMenuBar('open-settings', '')}
            title="打开设置"
            aria-label="打开设置"
            className="flex h-7 w-7 items-center justify-center rounded-lg text-zinc-600 transition hover:bg-black/[0.06] hover:text-zinc-900"
          >
            <Settings className="h-3.5 w-3.5" />
          </button>
        </div>
      </footer>
    </div>
  );
}
