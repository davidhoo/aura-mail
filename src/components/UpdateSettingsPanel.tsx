import React, { useEffect, useMemo } from 'react';
import {
  CheckCircle2,
  Clock,
  Download,
  ExternalLink,
  Loader2,
  RefreshCw,
  RotateCw,
  ShieldAlert,
  ShieldCheck,
} from 'lucide-react';
import { formatBytes, mailClient } from '../services/mailClient';
import type { UseUpdaterResult } from '../hooks/useUpdater';
import { renderMarkdownToEmailHTML } from '../utils/markdownEmail';

interface UpdateSettingsPanelProps {
  updater: UseUpdaterResult;
  onToast: (msg: string) => void;
}

const RELEASES_URL = 'https://github.com/liuweifeng/aura-mail/releases';

function formatVersionDate(raw?: string): string {
  if (!raw) return '';
  const match = /^(\d{4}-\d{2}-\d{2})/.exec(raw);
  return match ? match[1] : '';
}

function formatCheckedAt(timestamp: number): string {
  if (!timestamp) return '';
  const date = new Date(timestamp);
  if (Number.isNaN(date.getTime())) return '';
  const now = new Date();
  const sameDay =
    date.getFullYear() === now.getFullYear() &&
    date.getMonth() === now.getMonth() &&
    date.getDate() === now.getDate();
  const pad = (n: number) => String(n).padStart(2, '0');
  const time = `${pad(date.getHours())}:${pad(date.getMinutes())}`;
  if (sameDay) return `今天 ${time}`;
  return `${date.getFullYear()}-${pad(date.getMonth() + 1)}-${pad(date.getDate())} ${time}`;
}

export const UpdateSettingsPanel: React.FC<UpdateSettingsPanelProps> = ({ updater, onToast }) => {
  const {
    status,
    checking,
    installing,
    progress,
    checkError,
    installError,
    autoCheck,
    installedReady,
    setAutoCheck,
    refreshStatus,
    checkForUpdates,
    downloadAndInstall,
    restartToUpdate,
  } = updater;

  useEffect(() => {
    void refreshStatus();
  }, [refreshStatus]);

  const update = status?.update;
  const currentVersion = status?.currentVersion?.trim() ?? '';
  const changelogHtml = useMemo(() => {
    const notes = update?.notes?.trim();
    return notes ? renderMarkdownToEmailHTML(notes) : '';
  }, [update?.notes]);
  const percent = progress ? Math.round(Math.min(1, Math.max(0, progress.percent)) * 100) : 0;
  const hasProgress = installing || (progress !== null && progress.total > 0);
  const showChangelog = Boolean(update && (status?.available || installedReady));
  const checkedAtLabel = formatCheckedAt(status?.checkedAt ?? 0);

  const openReleases = () => {
    void mailClient.openExternalURL(RELEASES_URL).catch(() => {
      onToast('无法打开 GitHub Releases 页面，请稍后重试');
    });
  };

  return (
    <div className="space-y-4">
      {/* 当前版本与检查入口 */}
      <div className="rounded-2xl border border-black/[0.06] bg-white p-4 shadow-2xs">
        <div className="flex flex-wrap items-start justify-between gap-3">
          <div>
            <div className="text-[11px] text-zinc-400">当前版本</div>
            <div className="mt-0.5 text-[24px] font-semibold leading-none tracking-tight text-zinc-900">
              {currentVersion ? `v${currentVersion}` : '未检测到版本'}
            </div>
            <div className="mt-1.5 text-[11.5px] text-zinc-500">
              更新源固定为 GitHub Releases（liuweifeng/aura-mail），所有更新包均需通过签名校验
            </div>
          </div>

          <div className="flex flex-col items-end gap-2">
            {checking ? (
              <span className="inline-flex items-center gap-1.5 rounded-full bg-blue-50 px-2.5 py-1 text-[11px] font-medium text-blue-700">
                <Loader2 className="h-3 w-3 animate-spin" />
                <span>正在检查…</span>
              </span>
            ) : status?.available ? (
              <span className="inline-flex items-center gap-1.5 rounded-full bg-emerald-50 px-2.5 py-1 text-[11px] font-medium text-emerald-700">
                <span className="h-1.5 w-1.5 rounded-full bg-emerald-500" />
                <span>发现新版本</span>
              </span>
            ) : installedReady ? (
              <span className="inline-flex items-center gap-1.5 rounded-full bg-emerald-50 px-2.5 py-1 text-[11px] font-medium text-emerald-700">
                <span className="h-1.5 w-1.5 rounded-full bg-emerald-500" />
                <span>待重启生效</span>
              </span>
            ) : checkError ? (
              <span className="inline-flex items-center gap-1.5 rounded-full bg-rose-50 px-2.5 py-1 text-[11px] font-medium text-rose-700">
                <ShieldAlert className="h-3 w-3" />
                <span>检查失败</span>
              </span>
            ) : status?.pendingRelease ? (
              <span className="inline-flex items-center gap-1.5 rounded-full bg-zinc-100 px-2.5 py-1 text-[11px] font-medium text-zinc-600">
                <Clock className="h-3 w-3 text-zinc-500" />
                <span>暂无可用更新</span>
              </span>
            ) : status?.checkedAt ? (
              <span className="inline-flex items-center gap-1.5 rounded-full bg-zinc-100 px-2.5 py-1 text-[11px] font-medium text-zinc-600">
                <CheckCircle2 className="h-3 w-3 text-emerald-600" />
                <span>已是最新</span>
              </span>
            ) : (
              <span className="inline-flex items-center gap-1.5 rounded-full bg-zinc-100 px-2.5 py-1 text-[11px] font-medium text-zinc-500">
                <span>未检查</span>
              </span>
            )}
            <button
              type="button"
              onClick={() => void checkForUpdates()}
              disabled={checking || installing || !status?.enabled}
              className="inline-flex items-center gap-1.5 rounded-xl border border-black/[0.08] bg-white px-3.5 py-2 text-[12.5px] font-medium text-zinc-700 transition hover:bg-zinc-50 disabled:opacity-50"
            >
              <RefreshCw className={`h-3.5 w-3.5 ${checking ? 'animate-spin' : ''}`} />
              <span>{checking ? '正在检查更新…' : '检查更新'}</span>
            </button>
          </div>
        </div>

        {status && !status.enabled && (
          <div className="mt-3 flex items-start justify-between gap-3 rounded-xl border border-amber-500/20 bg-amber-50/70 px-3 py-2.5 text-[11.5px] leading-relaxed text-amber-900">
            <div className="flex items-start gap-2">
              <ShieldAlert className="mt-0.5 h-3.5 w-3.5 shrink-0 text-amber-600" />
              <span>{status.disabledReason || '当前版本不支持应用内自动更新，可前往 GitHub Releases 手动下载新版本。'}</span>
            </div>
            <button
              type="button"
              onClick={openReleases}
              className="inline-flex shrink-0 items-center gap-1 font-medium text-amber-800 hover:underline"
            >
              <span>打开发布页</span>
              <ExternalLink className="h-3 w-3" />
            </button>
          </div>
        )}

        {status?.rolledBack && (
          <div className="mt-3 flex items-start gap-2 rounded-xl border border-amber-500/20 bg-amber-50/70 px-3 py-2.5 text-[11.5px] leading-relaxed text-amber-900">
            <ShieldAlert className="mt-0.5 h-3.5 w-3.5 shrink-0 text-amber-600" />
            <span>
              上次更新到 v{status.rolledBack} 未能正常启动，已自动回滚到当前版本，应用可继续正常使用。
            </span>
          </div>
        )}

        {checkError && (
          <div className="mt-3 flex items-start gap-2 rounded-xl border border-rose-500/20 bg-rose-50 px-3 py-2.5 text-[11.5px] leading-relaxed text-rose-700">
            <ShieldAlert className="mt-0.5 h-3.5 w-3.5 shrink-0" />
            <span>{checkError}</span>
          </div>
        )}

        {!checking && !checkError && status?.pendingRelease && (
          <div className="mt-3 flex items-start gap-2 rounded-xl border border-black/[0.06] bg-zinc-50 px-3 py-2.5 text-[11.5px] leading-relaxed text-zinc-600">
            <Clock className="mt-0.5 h-3.5 w-3.5 shrink-0 text-zinc-400" />
            <span>
              {status.latestVersion
                ? `GitHub 上最新正式版本为 v${status.latestVersion}，但更新清单尚未就绪，可能正在发布中，请稍后再试。`
                : '暂未找到可用的正式发布更新清单，可能正在发布中，请稍后再试。'}
            </span>
          </div>
        )}

        {!checking && !checkError && !status?.pendingRelease && status?.enabled && status.checkedAt > 0 && (
          <div className="mt-3 text-[11.5px] leading-relaxed text-zinc-500">
            {status.available && update ? (
              <span>
                发现新版本 <span className="font-medium text-zinc-800">v{update.version}</span>
                {formatVersionDate(update.date) ? `（${formatVersionDate(update.date)}）` : ''}
                {checkedAtLabel ? ` · 检查于 ${checkedAtLabel}` : ''}
              </span>
            ) : installedReady ? (
              <span>新版本 v{update?.version} 已安装，重启后生效。</span>
            ) : (
              <span>当前已是最新版本{checkedAtLabel ? ` · 上次检查于 ${checkedAtLabel}` : ''}</span>
            )}
          </div>
        )}
      </div>

      {/* 下载并安装（检测到新版本时紧贴当前版本卡下方，无需滚动跳过更新日志） */}
      {status?.available && update && !installedReady && (
        <div className="rounded-2xl border border-blue-500/20 bg-blue-50/35 p-4">
          <div className="flex flex-wrap items-start justify-between gap-3">
            <div>
              <div className="flex items-center gap-1.5 text-[13px] font-semibold text-zinc-900">
                <Download className="h-3.5 w-3.5 text-blue-600" />
                <span>安装新版本 v{update.version}</span>
              </div>
              <p className="mt-1 max-w-[430px] text-[11.5px] leading-relaxed text-zinc-600">
                下载完成后会先校验更新包签名与完整性，校验通过才会替换应用并自动重启；任何失败都不会修改当前应用，旧版本仍可继续正常使用。
              </p>
            </div>
            <button
              type="button"
              onClick={() => void downloadAndInstall()}
              disabled={installing || checking}
              className="inline-flex shrink-0 items-center gap-1.5 rounded-xl bg-blue-600 px-4 py-2 text-[12.5px] font-medium text-white transition hover:bg-blue-700 disabled:opacity-50"
            >
              {installing ? (
                <Loader2 className="h-3.5 w-3.5 animate-spin" />
              ) : (
                <Download className="h-3.5 w-3.5" />
              )}
              <span>{installing ? '正在下载并校验…' : installError ? '重试下载并安装' : '下载并安装更新'}</span>
            </button>
          </div>

          {hasProgress && (
            <div className="mt-3 rounded-xl border border-black/[0.05] bg-white/85 px-3 py-2.5">
              <div className="flex items-center justify-between text-[11.5px] font-medium text-zinc-700">
                <span>
                  {progress && progress.total > 0
                    ? percent >= 100
                      ? '下载完成，正在校验签名并安装…'
                      : '正在下载更新包…'
                    : '正在准备下载…'}
                </span>
                <span className="tabular-nums text-zinc-500">{percent}%</span>
              </div>
              <div className="mt-1.5 h-1.5 w-full overflow-hidden rounded-full bg-zinc-200/80">
                <div
                  className="h-full rounded-full bg-blue-600 transition-all duration-200"
                  style={{ width: `${progress && progress.total > 0 ? percent : 8}%` }}
                />
              </div>
              {progress && progress.total > 0 && (
                <div className="mt-1 text-[10.5px] tabular-nums text-zinc-500">
                  {formatBytes(progress.downloaded)} / {formatBytes(progress.total)}
                </div>
              )}
            </div>
          )}

          {installError && (
            <div className="mt-3 flex items-start gap-2 rounded-xl border border-rose-500/20 bg-rose-50 px-3 py-2.5 text-[11.5px] leading-relaxed text-rose-700">
              <ShieldAlert className="mt-0.5 h-3.5 w-3.5 shrink-0" />
              <div>
                <div>{installError}</div>
                <div className="mt-0.5 text-rose-600/90">当前版本未受任何影响，可继续正常使用。</div>
              </div>
            </div>
          )}
        </div>
      )}

      {/* 已安装待重启 */}
      {installedReady && (
        <div className="rounded-2xl border border-emerald-500/25 bg-emerald-50/50 p-4">
          <div className="flex flex-wrap items-start justify-between gap-3">
            <div className="flex items-start gap-2">
              <CheckCircle2 className="mt-0.5 h-4 w-4 shrink-0 text-emerald-600" />
              <div>
                <div className="text-[13px] font-semibold text-zinc-900">
                  新版本 v{update?.version} 已安装并通过签名校验
                </div>
                <p className="mt-0.5 text-[11.5px] leading-relaxed text-zinc-600">
                  应用即将自动重启以启用新版本；若没有自动重启，请点击右侧按钮。
                </p>
              </div>
            </div>
            <button
              type="button"
              onClick={restartToUpdate}
              className="inline-flex shrink-0 items-center gap-1.5 rounded-xl bg-zinc-900 px-4 py-2 text-[12.5px] font-medium text-white transition hover:bg-zinc-800"
            >
              <RotateCw className="h-3.5 w-3.5" />
              <span>立即重启</span>
            </button>
          </div>
        </div>
      )}

      {/* 更新日志 */}
      {showChangelog && update && (
        <div className="rounded-2xl border border-black/[0.06] bg-white p-4">
          <div className="mb-2 flex items-center justify-between gap-2">
            <div className="text-[13px] font-semibold text-zinc-900">
              更新日志 · v{update.version}
            </div>
            <span className="text-[10.5px] text-zinc-400">来源于 CHANGELOG.md</span>
          </div>
          {changelogHtml ? (
            <div
              className="max-h-[240px] overflow-y-auto rounded-xl border border-black/[0.05] bg-zinc-50/60 px-3.5 py-2.5"
              dangerouslySetInnerHTML={{ __html: changelogHtml }}
            />
          ) : (
            <div className="rounded-xl border border-black/[0.05] bg-zinc-50/60 px-3.5 py-3 text-[12px] text-zinc-500">
              该版本暂无更新说明。
            </div>
          )}
        </div>
      )}

      {/* 启动静默检查偏好 */}
      <div className="flex items-start justify-between gap-4 rounded-2xl border border-black/[0.06] bg-white p-4">
        <div>
          <div className="text-[13px] font-semibold text-zinc-900">启动后自动检查更新</div>
          <p className="mt-0.5 text-[11.5px] leading-relaxed text-zinc-500">
            开启后，每次启动应用都会在后台静默检查一次 GitHub Releases；发现新版本会提示你查看更新日志并选择是否安装。关闭后仅在你手动点击「检查更新」时联网。
          </p>
        </div>
        <button
          type="button"
          role="switch"
          aria-checked={autoCheck}
          aria-label="启动后自动检查更新"
          onClick={() => {
            const next = !autoCheck;
            setAutoCheck(next);
            onToast(next ? '已开启启动后自动检查更新' : '已关闭启动后自动检查更新');
          }}
          className={`relative mt-0.5 h-5 w-9 shrink-0 rounded-full transition ${
            autoCheck ? 'bg-blue-600' : 'bg-zinc-300'
          }`}
        >
          <span
            className={`absolute top-0.5 left-0.5 h-4 w-4 rounded-full bg-white shadow-xs transition-transform ${
              autoCheck ? 'translate-x-4' : 'translate-x-0'
            }`}
          />
        </button>
      </div>

      {/* 安全说明 */}
      <div className="flex items-start gap-3 rounded-2xl border border-blue-500/15 bg-blue-50/35 p-3.5">
        <ShieldCheck className="mt-0.5 h-4 w-4 shrink-0 text-blue-600" />
        <div className="text-[11.5px] leading-relaxed text-zinc-600">
          <div className="font-medium text-zinc-800">签名与安全校验</div>
          <p className="mt-0.5">
            更新清单与更新包均由发布密钥签名，应用会校验签名、应用标识、平台与版本号，拒绝未签名或被篡改的更新；新版本首次启动失败时会自动回滚到旧版本，不会把应用弄坏。
          </p>
        </div>
      </div>
    </div>
  );
};
