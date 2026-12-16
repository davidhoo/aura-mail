import React, { useEffect, useRef, useState } from 'react';
import { Portal, Z_LAYER } from './FloatingLayer';
import {
  Check,
  CheckCircle2,
  ChevronDown,
  ChevronRight,
  Code2,
  ExternalLink,
  HardDrive,
  HelpCircle,
  ImagePlus,
  Inbox,
  KeyRound,
  Loader2,
  Lock,
  Mail,
  PauseCircle,
  PlayCircle,
  Plus,
  RefreshCw,
  Server,
  ShieldAlert,
  ShieldCheck,
  Smartphone,
  Sparkles,
  Trash2,
  Type,
  Unlock,
  X,
} from 'lucide-react';
import { AISettingsPanel } from './AISettingsPanel';
import { AppearanceSettingsPanel } from './AppearanceSettingsPanel';
import { OofPanel } from './OofPanel';
import {
  Account,
  CacheStats,
  EASConnectInput,
  EWSConnectInput,
  IMAPConnectInput,
  IMAPOAuthLoginInput,
  formatBytes,
  formatFullDateTime,
  GraphOAuthLoginInput,
  GraphTokenConnectInput,
  mailClient,
  SyncSettings,
} from '../services/mailClient';
import { SettingsSection } from './MailSidebar';
import { useRemoteImageSettings } from '../services/remoteImages';
import { isRichHtmlSignature, sanitizeSignatureHtml } from '../utils/signatureHtml';

/** 富文本邮件签名编辑器：支持直接从 Apple Mail / Outlook / 网页粘贴带颜色、字号、表格和图片的签名，并可切 HTML 源码微调。 */
const RichSignatureEditor: React.FC<{
  value: string;
  onChange: (next: string) => void;
}> = ({ value, onChange }) => {
  const [sourceMode, setSourceMode] = useState(false);
  const editorRef = useRef<HTMLDivElement>(null);
  const fileInputRef = useRef<HTMLInputElement>(null);
  const lastHtmlRef = useRef<string>(value);

  useEffect(() => {
    if (sourceMode) return;
    const el = editorRef.current;
    if (!el) return;
    if (el.innerHTML !== value) {
      el.innerHTML = isRichHtmlSignature(value)
        ? sanitizeSignatureHtml(value)
        : value
            .replace(/&/g, '&amp;')
            .replace(/</g, '&lt;')
            .replace(/>/g, '&gt;')
            .replace(/\n/g, '<br>');
      lastHtmlRef.current = el.innerHTML;
    }
  }, [value, sourceMode]);

  const emitFromEditor = () => {
    const el = editorRef.current;
    if (!el) return;
    const raw = el.innerHTML;
    lastHtmlRef.current = raw;
    if (!el.textContent?.trim() && !el.querySelector('img')) {
      onChange('');
      return;
    }
    onChange(sanitizeSignatureHtml(raw));
  };

  const insertHtmlAtCursor = (html: string) => {
    const el = editorRef.current;
    if (!el) return;
    el.focus();
    const sel = window.getSelection();
    if (sel && sel.rangeCount > 0 && el.contains(sel.anchorNode)) {
      const range = sel.getRangeAt(0);
      range.deleteContents();
      const frag = range.createContextualFragment(html);
      const lastNode = frag.lastChild;
      range.insertNode(frag);
      if (lastNode) {
        range.setStartAfter(lastNode);
        range.collapse(true);
        sel.removeAllRanges();
        sel.addRange(range);
      }
    } else {
      el.innerHTML = `${el.innerHTML}${html}`;
    }
    emitFromEditor();
  };

  const readBlobAsDataUrl = (file: Blob): Promise<string> =>
    new Promise((resolve, reject) => {
      const reader = new FileReader();
      reader.onload = () => resolve(typeof reader.result === 'string' ? reader.result : '');
      reader.onerror = () => reject(new Error('读取图片失败'));
      reader.readAsDataURL(file);
    });

  const handlePaste = async (e: React.ClipboardEvent<HTMLDivElement>) => {
    const dt = e.clipboardData;
    if (!dt) return;

    // 1. 优先处理剪贴板直接粘贴的图片文件
    const imageFiles = Array.from(dt.files || []).filter((f) => f.type.startsWith('image/'));
    if (imageFiles.length > 0 && !dt.getData('text/html')) {
      e.preventDefault();
      for (const file of imageFiles) {
        if (file.size > 2 * 1024 * 1024) continue;
        const dataUrl = await readBlobAsDataUrl(file);
        if (dataUrl) {
          insertHtmlAtCursor(
            `<img src="${dataUrl}" alt="签名图片" style="max-width:260px;height:auto;vertical-align:middle;" />`
          );
        }
      }
      return;
    }

    // 2. 优先提取富文本 HTML（完整保留字体、颜色、字号、粗体与图片）
    const html = dt.getData('text/html');
    if (html && html.trim()) {
      e.preventDefault();
      const cleaned = sanitizeSignatureHtml(html);
      if (cleaned) {
        insertHtmlAtCursor(cleaned);
      }
      return;
    }
  };

  const handleInsertImageFile = async (e: React.ChangeEvent<HTMLInputElement>) => {
    const file = e.target.files?.[0];
    e.target.value = '';
    if (!file || !file.type.startsWith('image/')) return;
    if (file.size > 2 * 1024 * 1024) return;
    const dataUrl = await readBlobAsDataUrl(file);
    if (!dataUrl) return;
    const imgTag = `<img src="${dataUrl}" alt="${file.name.replace(/"/g, '')}" style="max-width:260px;height:auto;vertical-align:middle;" />`;
    if (sourceMode) {
      onChange(`${value}${imgTag}`);
    } else {
      insertHtmlAtCursor(imgTag);
    }
  };

  return (
    <div className="block">
      <div className="mb-1 flex flex-wrap items-center justify-between gap-2">
        <span className="text-[11px] font-medium text-zinc-500">
          默认邮件签名（支持直接从 Outlook / Apple Mail / 网页粘贴带颜色、字号与图片的富文本）
        </span>
        <div className="flex items-center gap-1">
          <button
            type="button"
            onClick={() => fileInputRef.current?.click()}
            title="插入签名 Logo 或二维码图片（2 MB 以内，发信时自动转为内联 cid 附件）"
            className="inline-flex items-center gap-1 rounded-md border border-black/[0.07] bg-white px-1.5 py-0.5 text-[10.5px] text-zinc-600 hover:bg-zinc-50 hover:text-zinc-900"
          >
            <ImagePlus className="h-3 w-3" />
            <span>插图</span>
          </button>
          <button
            type="button"
            onClick={() => setSourceMode((v) => !v)}
            title="在可视化编辑与 HTML 源码之间切换"
            className={`inline-flex items-center gap-1 rounded-md border px-1.5 py-0.5 text-[10.5px] transition ${
              sourceMode
                ? 'border-blue-500/30 bg-blue-50 text-blue-700'
                : 'border-black/[0.07] bg-white text-zinc-600 hover:bg-zinc-50 hover:text-zinc-900'
            }`}
          >
            <Code2 className="h-3 w-3" />
            <span>{sourceMode ? '返回可视化' : 'HTML 源码'}</span>
          </button>
          {value.trim() && (
            <button
              type="button"
              onClick={() => onChange('')}
              className="rounded-md px-1.5 py-0.5 text-[10.5px] text-zinc-400 hover:bg-rose-50 hover:text-rose-600"
            >
              清空
            </button>
          )}
          <input
            ref={fileInputRef}
            type="file"
            accept="image/png,image/jpeg,image/gif,image/webp"
            onChange={(e) => void handleInsertImageFile(e)}
            className="hidden"
          />
        </div>
      </div>

      {sourceMode ? (
        <textarea
          rows={5}
          value={value}
          onChange={(e) => onChange(e.target.value)}
          spellCheck={false}
          placeholder="可粘贴或微调富文本 HTML 签名代码…"
          className="w-full resize-y rounded-lg border border-black/[0.08] bg-zinc-50/70 px-2.5 py-1.5 font-mono text-[11.5px] leading-relaxed text-zinc-900 focus:border-blue-400 focus:bg-white focus:outline-none"
        />
      ) : (
        <div
          ref={editorRef}
          contentEditable
          suppressContentEditableWarning
          onInput={emitFromEditor}
          onBlur={emitFromEditor}
          onPaste={(e) => void handlePaste(e)}
          data-placeholder="直接 ⌘V 粘贴带颜色/字体/图片的邮件签名，或在此输入纯文本签名…"
          className="min-h-[82px] max-h-[200px] overflow-y-auto rounded-lg border border-black/[0.08] bg-white px-3 py-2 text-[12.5px] leading-relaxed text-zinc-900 focus:border-blue-400 focus:outline-none empty:before:text-zinc-400 empty:before:content-[attr(data-placeholder)]"
        />
      )}
    </div>
  );
};

interface SettingsModalProps {
  open: boolean;
  initialSection: SettingsSection;
  accounts: Account[];
  cacheStats: CacheStats;
  onClose: () => void;
  onAccountAdded: (account: Account) => void;
  onAccountRemoved: (accountId: string) => void;
  onSyncAccount: (accountId: string) => void;
  onAccountUpdated: (account: Account) => void;
  onCacheStatsUpdated: (stats: CacheStats) => void;
  onToast: (msg: string) => void;
}

type ConnectMode = 'eas' | 'ews' | 'graph-oauth' | 'graph-token' | 'imap';

/** 单个已接入账号的可编辑配置卡片（含发件人姓名、只读保护开关、同步窗口与凭据更新）。 */
const AccountConfigCard: React.FC<{
  acc: Account;
  onSync: () => void;
  onUpdated: (updated: Account) => void;
  onRemoved: () => void;
  onToast: (msg: string) => void;
}> = ({ acc, onSync, onUpdated, onRemoved, onToast }) => {
  const [label, setLabel] = useState(acc.label);
  const [displayName, setDisplayName] = useState(acc.displayName || '');
  const [signature, setSignature] = useState(acc.signature || '');
  const [savingProfile, setSavingProfile] = useState(false);

  const [credOpen, setCredOpen] = useState(false);
  const [newSecret, setNewSecret] = useState('');
  const [savingCred, setSavingCred] = useState(false);
  const [credError, setCredError] = useState<string | null>(null);
  const [togglingPause, setTogglingPause] = useState(false);

  const [easEditing, setEasEditing] = useState(false);
  const [easFallbackInput, setEasFallbackInput] = useState(
    acc.easFallbackEndpoint || ''
  );
  const [savingEasFallback, setSavingEasFallback] = useState(false);
  const [easFallbackError, setEasFallbackError] = useState<string | null>(null);

  useEffect(() => {
    setLabel(acc.label);
    setDisplayName(acc.displayName || '');
    setSignature(acc.signature || '');
    if (acc.easFallbackEndpoint) {
      setEasFallbackInput(acc.easFallbackEndpoint);
    }
  }, [acc.label, acc.displayName, acc.signature, acc.easFallbackEndpoint]);

  const profileDirty =
    label.trim() !== acc.label ||
    displayName.trim() !== (acc.displayName || '') ||
    signature !== (acc.signature || '');

  const handleSaveProfile = async (nextReadOnly = acc.readOnlyMode) => {
    setSavingProfile(true);
    try {
      const updated = await mailClient.updateAccountProfile({
        accountId: acc.id,
        label: label.trim() || acc.label,
        displayName: displayName.trim(),
        signature,
        readOnlyMode: nextReadOnly,
      });
      onUpdated(updated);
      onToast(
        nextReadOnly !== acc.readOnlyMode
          ? nextReadOnly
            ? `已为「${updated.label}」开启只读保护模式`
            : `已为「${updated.label}」放开写操作（支持发送、回复与移入废纸篓）`
          : `已保存「${updated.label}」发件人设置`
      );
    } catch (err) {
      onToast(err instanceof Error ? err.message : '保存账号设置失败');
    } finally {
      setSavingProfile(false);
    }
  };

  const handleUpdatePolicy = async (syncWindowDays: number, maxBodyCacheMB: number) => {
    try {
      const updated = await mailClient.updateSyncPolicy({
        accountId: acc.id,
        syncWindowDays,
        maxBodyCacheMB,
      });
      onUpdated(updated);
      onToast(`已更新同步策略：近 ${syncWindowDays} 天 · 正文上限 ${maxBodyCacheMB} MB`);
    } catch (err) {
      onToast(err instanceof Error ? err.message : '更新同步策略失败');
    }
  };

  const handleUpdateCredential = async () => {
    if (!newSecret.trim()) return;
    setSavingCred(true);
    setCredError(null);
    try {
      const updated = await mailClient.updateAccountCredential({
        accountId: acc.id,
        accessToken: acc.provider === 'exchange-graph' ? newSecret.trim() : undefined,
        password: acc.provider !== 'exchange-graph' ? newSecret : undefined,
      });
      setNewSecret('');
      setCredOpen(false);
      onUpdated(updated);
      onToast(`已更新「${updated.label}」钥匙串凭据并通过连通性校验`);
    } catch (err) {
      setCredError(err instanceof Error ? err.message : '凭据校验失败');
    } finally {
      setSavingCred(false);
    }
  };

  const handleTogglePause = async () => {
    setTogglingPause(true);
    try {
      const nextPaused = !acc.paused;
      const updated = await mailClient.setAccountPaused(acc.id, nextPaused);
      onUpdated(updated);
      onToast(
        nextPaused
          ? `已暂停「${updated.label}」（停止同步并移出聚合视图，本地缓存与凭据保留）`
          : `已恢复「${updated.label}」使用`
      );
    } catch (err) {
      onToast(err instanceof Error ? err.message : '更新账号状态失败');
    } finally {
      setTogglingPause(false);
    }
  };

  const handleSaveEASFallback = async () => {
    if (!easFallbackInput.trim()) return;
    setSavingEasFallback(true);
    setEasFallbackError(null);
    try {
      const updated = await mailClient.configureAccountEASFallback({
        accountId: acc.id,
        easEndpoint: easFallbackInput.trim(),
      });
      setEasEditing(false);
      onUpdated(updated);
      if (updated.lastSyncError) {
        onToast(updated.lastSyncError);
      } else {
        onToast(`已为「${updated.label}」绑定外网免 VPN 备用通道（内网优先 EWS，外网自动切 EAS）`);
      }
    } catch (err) {
      setEasFallbackError(err instanceof Error ? err.message : '绑定免 VPN 通道失败');
    } finally {
      setSavingEasFallback(false);
    }
  };

  const handleClearEASFallback = async () => {
    setSavingEasFallback(true);
    setEasFallbackError(null);
    try {
      const updated = await mailClient.clearAccountEASFallback(acc.id);
      setEasEditing(false);
      onUpdated(updated);
      onToast(`已移除「${updated.label}」的外网免 VPN 备用通道`);
    } catch (err) {
      setEasFallbackError(err instanceof Error ? err.message : '移除免 VPN 通道失败');
    } finally {
      setSavingEasFallback(false);
    }
  };

  return (
    <div
      className={`rounded-2xl border p-4 shadow-[0_1px_3px_rgba(15,23,42,0.03)] transition ${
        acc.paused
          ? 'border-zinc-300/70 bg-zinc-50/85'
          : 'border-black/[0.06] bg-white'
      }`}
    >
      {acc.paused && (
        <div className="mb-3 flex items-center justify-between gap-2 rounded-xl border border-zinc-300/60 bg-white/90 px-3 py-2 text-[11.5px] text-zinc-600">
          <span className="flex items-center gap-1.5">
            <PauseCircle className="h-3.5 w-3.5 shrink-0 text-zinc-500" />
            <span>
              该账号已暂停使用：不参与同步、不出现在聚合收件箱，本地缓存与钥匙串凭据已完整保留。
            </span>
          </span>
          <button
            type="button"
            disabled={togglingPause}
            onClick={() => void handleTogglePause()}
            className="inline-flex shrink-0 items-center gap-1 rounded-lg bg-blue-600 px-2.5 py-1 text-[11px] font-medium text-white hover:bg-blue-700 disabled:opacity-50"
          >
            <PlayCircle className="h-3 w-3" />
            <span>立即恢复</span>
          </button>
        </div>
      )}

      <div className="flex items-start justify-between gap-3">
        <div className="min-w-0">
          <div className="flex flex-wrap items-center gap-2">
            <span
              className={`h-2.5 w-2.5 rounded-full ${acc.paused ? 'bg-zinc-400' : acc.colorDot}`}
            />
            <span className={`text-[13.5px] font-semibold ${acc.paused ? 'text-zinc-500' : 'text-zinc-900'}`}>
              {acc.label}
            </span>
            <span className="rounded-full bg-blue-500/10 px-2 py-0.5 text-[10.5px] font-medium text-blue-700">
              {acc.provider === 'imap'
                ? 'IMAP / SMTP'
                : acc.provider === 'exchange-graph'
                  ? 'Exchange Graph'
                  : acc.provider === 'exchange-eas'
                    ? 'Exchange ActiveSync (免 VPN)'
                    : acc.easFallbackEndpoint
                      ? 'Exchange 双通道 (EWS + EAS)'
                      : 'Exchange EWS'}
            </span>
            {acc.provider === 'exchange-ews' && acc.easFallbackEndpoint && !acc.paused && (
              <span
                className={`inline-flex items-center gap-1 rounded-full px-2 py-0.5 text-[10.5px] font-medium ${
                  acc.activeTransport === 'eas'
                    ? 'bg-teal-500/12 text-teal-700'
                    : 'bg-sky-500/10 text-sky-700'
                }`}
              >
                <Smartphone className="h-2.5 w-2.5" />
                {acc.activeTransport === 'eas' ? '当前走免 VPN (EAS)' : '当前走内网 (EWS)'}
              </span>
            )}
            {acc.paused ? (
              <span className="inline-flex items-center gap-1 rounded-full bg-zinc-500/15 px-2 py-0.5 text-[10.5px] font-medium text-zinc-600">
                <PauseCircle className="h-2.5 w-2.5" />
                已暂停
              </span>
            ) : acc.readOnlyMode ? (
              <span className="inline-flex items-center gap-1 rounded-full bg-emerald-500/10 px-2 py-0.5 text-[10.5px] font-medium text-emerald-700">
                <Lock className="h-2.5 w-2.5" />
                只读保护
              </span>
            ) : (
              <span className="inline-flex items-center gap-1 rounded-full bg-amber-500/12 px-2 py-0.5 text-[10.5px] font-medium text-amber-800">
                <Unlock className="h-2.5 w-2.5" />
                读写已放开
              </span>
            )}
          </div>
          <div className="mt-1 truncate font-mono text-[11.5px] text-zinc-500">
            {acc.displayName ? `${acc.displayName} <${acc.email}>` : acc.email} · {acc.endpoint}
          </div>
          <div className="mt-0.5 text-[11px] text-zinc-400">
            {acc.paused
              ? '已暂停同步与后台轮询'
              : acc.lastSyncAt > 0
                ? `上次同步：${formatFullDateTime(acc.lastSyncAt)}`
                : '尚未完成同步'}
            {!acc.paused && acc.lastSyncError ? ` · 错误：${acc.lastSyncError}` : ''}
          </div>
        </div>

        <div className="flex shrink-0 items-center gap-1.5">
          <button
            type="button"
            disabled={togglingPause}
            onClick={() => void handleTogglePause()}
            title={
              acc.paused
                ? '恢复该账号同步与收发'
                : '暂停使用（保留缓存与凭据，停止同步并从聚合视图隐藏）'
            }
            className={`inline-flex items-center gap-1 rounded-lg border px-2 py-1 text-[11.5px] font-medium transition disabled:opacity-50 ${
              acc.paused
                ? 'border-blue-500/30 bg-blue-50/80 text-blue-700 hover:bg-blue-100/80'
                : 'border-black/[0.08] text-zinc-600 hover:bg-zinc-50'
            }`}
          >
            {acc.paused ? (
              <>
                <PlayCircle className="h-3 w-3" />
                <span>恢复</span>
              </>
            ) : (
              <>
                <PauseCircle className="h-3 w-3" />
                <span>暂停</span>
              </>
            )}
          </button>
          <button
            onClick={() => setCredOpen((v) => !v)}
            title="更新 Token 或密码"
            className="inline-flex items-center gap-1 rounded-lg border border-black/[0.08] px-2 py-1 text-[11.5px] font-medium text-zinc-600 hover:bg-zinc-50"
          >
            <KeyRound className="h-3 w-3" />
            <span>凭据</span>
          </button>
          <button
            disabled={acc.paused}
            onClick={onSync}
            title={acc.paused ? '账号已暂停，请先恢复后再同步' : '立即同步此账号'}
            className="inline-flex items-center gap-1 rounded-lg border border-black/[0.08] px-2.5 py-1 text-[11.5px] font-medium text-zinc-700 hover:bg-zinc-50 disabled:cursor-not-allowed disabled:opacity-40"
          >
            <RefreshCw className="h-3 w-3" />
            <span>同步</span>
          </button>
          <button
            onClick={async () => {
              await mailClient.removeAccount(acc.id);
              onRemoved();
              onToast(`已从本机移除「${acc.label}」（仅清理本地缓存与钥匙串，未改动服务器）`);
            }}
            title="仅从本机移除（不影响服务器邮件）"
            className="rounded-lg p-1.5 text-zinc-400 hover:bg-rose-50 hover:text-rose-600"
          >
            <Trash2 className="h-3.5 w-3.5" />
          </button>
        </div>
      </div>

      {/* 发件人显示姓名 + 账号别名 + 默认签名编辑 */}
      <div className="mt-3 space-y-2 border-t border-black/[0.04] pt-3">
        <div className="grid grid-cols-12 items-end gap-2">
          <label className="col-span-5 block">
            <span className="mb-1 block text-[11px] font-medium text-zinc-500">
              发件人姓名（展示用）
            </span>
            <input
              value={displayName}
              onChange={(e) => setDisplayName(e.target.value)}
              placeholder="例如：张明 / Alex Chen"
              className="w-full rounded-lg border border-black/[0.08] bg-zinc-50/70 px-2.5 py-1.5 text-[12px] text-zinc-900 focus:border-blue-400 focus:bg-white focus:outline-none"
            />
          </label>
          <label className="col-span-5 block">
            <span className="mb-1 block text-[11px] font-medium text-zinc-500">
              侧边栏账号别名
            </span>
            <input
              value={label}
              onChange={(e) => setLabel(e.target.value)}
              placeholder="例如：公司 Exchange"
              className="w-full rounded-lg border border-black/[0.08] bg-zinc-50/70 px-2.5 py-1.5 text-[12px] text-zinc-900 focus:border-blue-400 focus:bg-white focus:outline-none"
            />
          </label>
          <div className="col-span-2">
            <button
              disabled={!profileDirty || savingProfile}
              onClick={() => void handleSaveProfile(acc.readOnlyMode)}
              className="inline-flex w-full items-center justify-center gap-1 rounded-lg bg-zinc-900 px-2.5 py-1.5 text-[11.5px] font-medium text-white transition hover:bg-zinc-700 disabled:cursor-not-allowed disabled:opacity-40"
            >
              <Check className="h-3 w-3" />
              <span>保存</span>
            </button>
          </div>
        </div>
        <RichSignatureEditor value={signature} onChange={setSignature} />
      </div>

      {!acc.paused && <OofPanel acc={acc} onToast={onToast} />}

      {/* 更新 Token / 密码折叠区 */}
      {credOpen && (
        <div className="mt-3 rounded-xl border border-blue-500/15 bg-blue-50/40 p-3">
          <div className="mb-1.5 text-[11.5px] font-medium text-zinc-800">
            {acc.provider === 'exchange-graph'
              ? '更新 Microsoft Graph Access Token（若需测试发信/删除，请在 Graph Explorer 勾选 Mail.ReadWrite 与 Mail.Send）'
              : acc.provider === 'imap' && acc.authMode === 'oauth'
                ? '该账号使用浏览器网页授权，访问令牌会自动续期。若续期失败，请移除账号后重新授权登录。'
                : acc.provider === 'imap'
                  ? '更新 IMAP / SMTP 密码或授权码（收信与发信同时校验，仅加密存入 macOS 钥匙串）'
                  : '更新邮箱密码 / Token（仅加密存入 macOS 钥匙串）'}
          </div>
          {!(acc.provider === 'imap' && acc.authMode === 'oauth') && (
            <div className="flex gap-2">
              <input
                type="password"
                value={newSecret}
                onChange={(e) => setNewSecret(e.target.value)}
                placeholder={
                  acc.provider === 'exchange-graph'
                    ? '粘贴新的 Access Token…'
                    : acc.provider === 'imap'
                      ? '输入新密码或授权码…'
                      : '输入新密码或 Bearer Token…'
                }
                className="min-w-0 flex-1 rounded-lg border border-black/[0.08] bg-white px-2.5 py-1.5 font-mono text-[11.5px] focus:border-blue-400 focus:outline-none"
              />
              <button
                disabled={savingCred || !newSecret.trim()}
                onClick={() => void handleUpdateCredential()}
                className="shrink-0 rounded-lg bg-blue-600 px-3 py-1.5 text-[11.5px] font-medium text-white hover:bg-blue-700 disabled:opacity-50"
              >
                {savingCred ? '验证中…' : '更新并校验'}
              </button>
            </div>
          )}
          {credError && (
            <div className="mt-1.5 text-[11px] text-rose-700">{credError}</div>
          )}
        </div>
      )}

      {/* 外网免 VPN 备用通道配置（仅自建 Exchange EWS 账号） */}
      {acc.provider === 'exchange-ews' && (
        <div className="mt-3 rounded-xl border border-teal-500/18 bg-teal-50/45 p-3">
          <div className="flex flex-wrap items-center justify-between gap-2">
            <div className="flex items-center gap-1.5 text-[11.5px] font-medium text-teal-900">
              <Smartphone className="h-3.5 w-3.5 text-teal-600" />
              <span>外网免 VPN 备用通道（离网自动切换，无需重复建号）</span>
            </div>
            {acc.easFallbackEndpoint && !easEditing ? (
              <div className="flex items-center gap-1.5">
                <button
                  type="button"
                  onClick={() => setEasEditing(true)}
                  className="rounded-md border border-teal-500/25 bg-white px-2 py-0.5 text-[11px] font-medium text-teal-800 hover:bg-teal-50"
                >
                  修改地址
                </button>
                <button
                  type="button"
                  disabled={savingEasFallback}
                  onClick={() => void handleClearEASFallback()}
                  className="rounded-md border border-black/[0.08] bg-white px-2 py-0.5 text-[11px] text-zinc-600 hover:border-rose-300 hover:text-rose-600 disabled:opacity-50"
                >
                  移除
                </button>
              </div>
            ) : (
              !easEditing && (
                <button
                  type="button"
                  onClick={() => setEasEditing(true)}
                  className="rounded-md bg-teal-600 px-2.5 py-1 text-[11px] font-medium text-white hover:bg-teal-700"
                >
                  开启免 VPN 备用通道
                </button>
              )
            )}
          </div>

          {acc.easFallbackEndpoint && !easEditing ? (
            <div className="mt-1.5 text-[11px] leading-relaxed text-teal-800/90">
              <div className="truncate font-mono text-[11px] text-teal-900">
                {acc.easFallbackEndpoint}
              </div>
              <div className="mt-0.5 text-teal-800/75">
                公司内网自动走高速 EWS；离开内网或未连 VPN 时约 4 秒自动无感切换至 EAS，共享同一套本地索引、缓存与账号密码。
              </div>
            </div>
          ) : easEditing ? (
            <div className="mt-2 space-y-2">
              <div className="text-[11px] text-teal-800/80">
                复用当前账号用户名与钥匙串密码，自动协商 iPad 设备策略；内网不可达时无感切换外网收发。
              </div>
              <div className="flex gap-2">
                <input
                  value={easFallbackInput}
                  onChange={(e) => setEasFallbackInput(e.target.value)}
                  autoComplete="off"
                  autoCorrect="off"
                  autoCapitalize="none"
                  spellCheck={false}
                  placeholder="例如：mail.example.com"
                  className="min-w-0 flex-1 rounded-lg border border-black/[0.08] bg-white px-2.5 py-1.5 font-mono text-[11.5px] text-zinc-900 focus:border-teal-500 focus:outline-none"
                />
                <button
                  type="button"
                  disabled={savingEasFallback || !easFallbackInput.trim()}
                  onClick={() => void handleSaveEASFallback()}
                  className="shrink-0 rounded-lg bg-teal-600 px-3 py-1.5 text-[11.5px] font-medium text-white hover:bg-teal-700 disabled:opacity-50"
                >
                  {savingEasFallback ? '验证中…' : '测试并绑定'}
                </button>
                <button
                  type="button"
                  onClick={() => {
                    setEasEditing(false);
                    setEasFallbackError(null);
                  }}
                  className="shrink-0 rounded-lg border border-black/[0.08] bg-white px-2.5 py-1.5 text-[11.5px] text-zinc-600 hover:bg-zinc-50"
                >
                  取消
                </button>
              </div>
              {easFallbackError && (
                <div className="text-[11px] text-rose-700">{easFallbackError}</div>
              )}
            </div>
          ) : (
            <div className="mt-1 text-[11px] text-teal-800/75">
              绑定后无需添加两个重复账号：在公司自动走 EWS，在外无 VPN 自动无缝切至 ActiveSync。
            </div>
          )}
        </div>
      )}

      {/* 写操作开关 + 同步策略 */}
      <div className="mt-3 flex flex-wrap items-center justify-between gap-3 border-t border-black/[0.04] pt-2.5 text-[11.5px] text-zinc-600">
        <div className="flex flex-wrap items-center gap-3">
          {/* IMAP 按「最新在前」逐页加载，不受时间窗约束，故不展示该选项 */}
          {acc.provider !== 'imap' && (
            <label className="flex items-center gap-1.5">
              <span>同步时间窗</span>
              <select
                value={acc.syncWindowDays}
                onChange={(e) =>
                  void handleUpdatePolicy(Number(e.target.value), acc.maxBodyCacheMB)
                }
                className="rounded-lg border border-black/[0.08] bg-zinc-50 px-2 py-0.5 font-medium text-zinc-800"
              >
                <option value={7}>最近 7 天</option>
                <option value={14}>最近 14 天</option>
                <option value={30}>最近 30 天（推荐）</option>
                <option value={90}>最近 90 天</option>
              </select>
            </label>
          )}
          <label className="flex items-center gap-1.5">
            <span>正文缓存上限</span>
            <select
              value={acc.maxBodyCacheMB}
              onChange={(e) =>
                void handleUpdatePolicy(acc.syncWindowDays, Number(e.target.value))
              }
              className="rounded-lg border border-black/[0.08] bg-zinc-50 px-2 py-0.5 font-medium text-zinc-800"
            >
              <option value={50}>50 MB</option>
              <option value={100}>100 MB</option>
              <option value={200}>200 MB（推荐）</option>
              <option value={500}>500 MB</option>
            </select>
          </label>
        </div>

        <button
          disabled={savingProfile}
          onClick={() => void handleSaveProfile(!acc.readOnlyMode)}
          className="inline-flex items-center gap-2 text-[11.5px] font-medium text-zinc-700"
        >
          <span>只读保护锁</span>
          <span
            className={`relative inline-flex h-5 w-9 items-center rounded-full transition ${
              acc.readOnlyMode ? 'bg-emerald-500' : 'bg-zinc-300'
            }`}
          >
            <span
              className={`inline-block h-4 w-4 rounded-full bg-white shadow-xs transition ${
                acc.readOnlyMode ? 'translate-x-4.5' : 'translate-x-0.5'
              }`}
            />
          </span>
        </button>
      </div>
    </div>
  );
};

export const SettingsModal: React.FC<SettingsModalProps> = ({
  open,
  initialSection,
  accounts,
  cacheStats,
  onClose,
  onAccountAdded,
  onAccountRemoved,
  onSyncAccount,
  onAccountUpdated,
  onCacheStatsUpdated,
  onToast,
}) => {
  const [section, setSection] = useState<SettingsSection>(initialSection);
  const [remoteImages, updateRemoteImages] = useRemoteImageSettings();
  const [adding, setAdding] = useState(false);
  const [connectMode, setConnectMode] = useState<ConnectMode>('eas');
  const [showAdvancedConnect, setShowAdvancedConnect] = useState(false);
  const [submitting, setSubmitting] = useState(false);
  const [errorMsg, setErrorMsg] = useState<string | null>(null);

  // 公司邮箱（免 VPN 随时收发 / ActiveSync）表单
  const [easLabel, setEasLabel] = useState('公司邮箱');
  const [easDisplayName, setEasDisplayName] = useState('');
  const [easEndpoint, setEasEndpoint] = useState('');
  const [easEmail, setEasEmail] = useState('');
  const [easUsername, setEasUsername] = useState('');
  const [easPassword, setEasPassword] = useState('');
  const [easWindowDays, setEasWindowDays] = useState(30);

  // Graph OAuth 表单（私人 Outlook / Microsoft 365）
  const [oauthLabel, setOauthLabel] = useState('私人 Outlook');
  const [oauthDisplayName, setOauthDisplayName] = useState('');
  const [oauthTenant, setOauthTenant] = useState('common');
  const [oauthClientId, setOauthClientId] = useState('');
  const [oauthWindowDays, setOauthWindowDays] = useState(30);

  // Graph Token 快速体验表单
  const [tokenLabel, setTokenLabel] = useState('私人 Outlook (Token)');
  const [tokenDisplayName, setTokenDisplayName] = useState('');
  const [tokenEndpoint, setTokenEndpoint] = useState('https://graph.microsoft.com/v1.0');
  const [tokenMailbox, setTokenMailbox] = useState('');
  const [accessToken, setAccessToken] = useState('');

  // 公司自建 Exchange EWS 表单
  const [ewsLabel, setEwsLabel] = useState('公司 Exchange');
  const [ewsDisplayName, setEwsDisplayName] = useState('');
  const [ewsEndpoint, setEwsEndpoint] = useState('');
  const [ewsEmail, setEwsEmail] = useState('');
  const [ewsUsername, setEwsUsername] = useState('');
  const [ewsPassword, setEwsPassword] = useState('');
  const [ewsAuthType, setEwsAuthType] = useState<'ntlm' | 'basic' | 'bearer'>('ntlm');
  const [ewsWindowDays, setEwsWindowDays] = useState(30);

  // 通用 IMAP / SMTP 表单
  const [imapLabel, setImapLabel] = useState('IMAP 邮箱');
  const [imapDisplayName, setImapDisplayName] = useState('');
  const [imapEmail, setImapEmail] = useState('');
  const [imapServer, setImapServer] = useState('');
  const [imapSmtpServer, setImapSmtpServer] = useState('');
  const [imapUsername, setImapUsername] = useState('');
  const [imapPassword, setImapPassword] = useState('');
  const [imapAuthKind, setImapAuthKind] = useState<'password' | 'oauth'>('password');
  const [imapOAuthProvider, setImapOAuthProvider] = useState<'gmail' | 'microsoft'>('gmail');
  const [imapClientId, setImapClientId] = useState('');
  const [imapClientSecret, setImapClientSecret] = useState('');
  const [imapTenant, setImapTenant] = useState('common');

  const [clearingCache, setClearingCache] = useState<'body' | 'attachment' | null>(null);
  const [syncSettings, setSyncSettings] = useState<SyncSettings>({
    autoSyncMinutes: 3,
    enableNotifications: true,
  });

  useEffect(() => {
    if (open) {
      setSection(initialSection);
      setErrorMsg(null);
      if (accounts.length === 0 && initialSection === 'accounts') {
        setAdding(true);
      }
      void mailClient.getSyncSettings().then(setSyncSettings).catch(() => {});
    } else {
      setAccessToken('');
      setEwsPassword('');
      setEasPassword('');
      setImapPassword('');
      setImapClientSecret('');
      setErrorMsg(null);
    }
  }, [open, initialSection, accounts.length]);

  if (!open) return null;

  const handleGraphOAuthLogin = async () => {
    setErrorMsg(null);
    setSubmitting(true);
    try {
      const payload: GraphOAuthLoginInput = {
        label: oauthLabel.trim(),
        displayName: oauthDisplayName.trim(),
        tenantId: oauthTenant.trim() || 'common',
        clientId: oauthClientId.trim(),
        endpoint: 'https://graph.microsoft.com/v1.0',
        syncWindowDays: oauthWindowDays,
        maxBodyCacheMB: 200,
      };
      const acc = await mailClient.loginExchangeGraphOAuth(payload);
      onAccountAdded(acc);
      setAdding(false);
      onToast(`已接入 ${acc.email}（近 ${acc.syncWindowDays} 天按需同步）`);
    } catch (err) {
      setErrorMsg(err instanceof Error ? err.message : 'OAuth 登录失败');
    } finally {
      setSubmitting(false);
    }
  };

  const handleGraphTokenConnect = async () => {
    setErrorMsg(null);
    setSubmitting(true);
    try {
      const payload: GraphTokenConnectInput = {
        label: tokenLabel.trim(),
        displayName: tokenDisplayName.trim(),
        endpoint: tokenEndpoint.trim() || 'https://graph.microsoft.com/v1.0',
        mailbox: tokenMailbox.trim(),
        accessToken: accessToken.trim(),
        syncWindowDays: oauthWindowDays,
        maxBodyCacheMB: 200,
      };
      const acc = await mailClient.connectExchangeGraphToken(payload);
      setAccessToken('');
      onAccountAdded(acc);
      setAdding(false);
      onToast(`已接入 ${acc.email}（Token 已加密存入 macOS 钥匙串）`);
    } catch (err) {
      setErrorMsg(err instanceof Error ? err.message : 'Graph Token 连接失败');
    } finally {
      setSubmitting(false);
    }
  };

  const handleEWSConnect = async () => {
    setErrorMsg(null);
    setSubmitting(true);
    try {
      const payload: EWSConnectInput = {
        label: ewsLabel.trim(),
        displayName: ewsDisplayName.trim(),
        endpoint: ewsEndpoint.trim(),
        email: ewsEmail.trim(),
        username: ewsUsername.trim() || ewsEmail.trim(),
        password: ewsPassword,
        authType: ewsAuthType,
        syncWindowDays: ewsWindowDays,
        maxBodyCacheMB: 200,
      };
      const acc = await mailClient.connectExchangeEWS(payload);
      setEwsPassword('');
      onAccountAdded(acc);
      setAdding(false);
      onToast(`已接入公司 Exchange：${acc.email}`);
    } catch (err) {
      setErrorMsg(err instanceof Error ? err.message : 'EWS 连接失败');
    } finally {
      setSubmitting(false);
    }
  };

  const handleIMAPConnect = async () => {
    setErrorMsg(null);
    setSubmitting(true);
    try {
      const payload: IMAPConnectInput = {
        label: imapLabel.trim(),
        displayName: imapDisplayName.trim(),
        email: imapEmail.trim(),
        username: imapUsername.trim() || imapEmail.trim(),
        password: imapPassword,
        imapServer: imapServer.trim(),
        smtpServer: imapSmtpServer.trim(),
        syncWindowDays: 30,
        maxBodyCacheMB: 200,
      };
      const acc = await mailClient.connectIMAP(payload);
      setImapPassword('');
      onAccountAdded(acc);
      setAdding(false);
      onToast(`已接入 IMAP 邮箱：${acc.email}`);
    } catch (err) {
      setErrorMsg(err instanceof Error ? err.message : 'IMAP 连接失败');
    } finally {
      setSubmitting(false);
    }
  };

  const applyImapOAuthPreset = (provider: 'gmail' | 'microsoft') => {
    setImapOAuthProvider(provider);
    setImapAuthKind('oauth');
    if (provider === 'gmail') {
      setImapServer('imap.gmail.com:993');
      setImapSmtpServer('smtp.gmail.com:465');
      if (imapLabel === 'IMAP 邮箱' || imapLabel === 'Outlook') setImapLabel('Gmail');
    } else {
      setImapServer('outlook.office365.com:993');
      setImapSmtpServer('smtp.office365.com:587');
      if (imapLabel === 'IMAP 邮箱' || imapLabel === 'Gmail') setImapLabel('Outlook');
    }
  };

  const handleIMAPOAuth = async () => {
    setErrorMsg(null);
    setSubmitting(true);
    try {
      const payload: IMAPOAuthLoginInput = {
        label: imapLabel.trim(),
        displayName: imapDisplayName.trim(),
        email: imapEmail.trim(),
        provider: imapOAuthProvider,
        clientId: imapClientId.trim(),
        clientSecret: imapOAuthProvider === 'gmail' ? imapClientSecret : '',
        tenantId: imapOAuthProvider === 'microsoft' ? imapTenant.trim() : '',
        imapServer: imapServer.trim(),
        smtpServer: imapSmtpServer.trim(),
        syncWindowDays: 30,
        maxBodyCacheMB: 200,
      };
      const acc = await mailClient.loginIMAPOAuth(payload);
      setImapClientSecret('');
      onAccountAdded(acc);
      setAdding(false);
      onToast(`已接入 IMAP 邮箱：${acc.email}`);
    } catch (err) {
      setErrorMsg(err instanceof Error ? err.message : 'IMAP 授权失败');
    } finally {
      setSubmitting(false);
    }
  };

  const handleEASConnect = async () => {
    setErrorMsg(null);
    setSubmitting(true);
    try {
      const payload: EASConnectInput = {
        label: easLabel.trim(),
        displayName: easDisplayName.trim(),
        endpoint: easEndpoint.trim(),
        email: easEmail.trim(),
        username: easUsername.trim() || easEmail.trim(),
        password: easPassword,
        syncWindowDays: easWindowDays,
        maxBodyCacheMB: 200,
      };
      const acc = await mailClient.connectExchangeEAS(payload);
      setEasPassword('');
      onAccountAdded(acc);
      setAdding(false);
      if (acc.lastSyncError) {
        onToast(acc.lastSyncError);
      } else {
        onToast(`已成功接入公司邮箱（免 VPN）：${acc.email}`);
      }
    } catch (err) {
      setErrorMsg(err instanceof Error ? err.message : '连接失败，请核对邮箱地址、服务器地址和密码');
    } finally {
      setSubmitting(false);
    }
  };

  const handleClearBodyCache = async () => {
    setClearingCache('body');
    try {
      const stats = await mailClient.clearBodyCache();
      onCacheStatsUpdated(stats);
      onToast('已清理本地正文缓存（仅删本地副本，绝不影响服务器邮件）');
    } finally {
      setClearingCache(null);
    }
  };

  const handleClearAttachmentCache = async () => {
    setClearingCache('attachment');
    try {
      const stats = await mailClient.clearAttachmentCache();
      onCacheStatsUpdated(stats);
      onToast('已清理本地附件缓存');
    } finally {
      setClearingCache(null);
    }
  };

  const navTabs: { id: SettingsSection; label: string; icon: React.ReactNode }[] = [
    { id: 'accounts', label: '邮箱账号', icon: <Mail className="h-4 w-4" /> },
    { id: 'ai-roadmap', label: 'AI 助手', icon: <Sparkles className="h-4 w-4" /> },
    { id: 'appearance', label: '外观与字体', icon: <Type className="h-4 w-4" /> },
    { id: 'cache', label: '同步与空间', icon: <HardDrive className="h-4 w-4" /> },
    { id: 'safety', label: '隐私与安全', icon: <ShieldCheck className="h-4 w-4" /> },
  ];

  return (
    <Portal>
      <div
        onClick={onClose}
        style={{ zIndex: Z_LAYER.modal }}
        className="fixed inset-0 flex items-center justify-center bg-zinc-950/25 p-6 backdrop-blur-[5px]"
      >
      <div
        onClick={(e) => e.stopPropagation()}
        className="glass-capsule flex h-[660px] w-full max-w-[900px] overflow-hidden rounded-3xl border border-black/[0.08]"
      >
        {/* 左侧导航 */}
        <aside className="flex w-[204px] shrink-0 flex-col justify-between border-r border-black/[0.06] bg-zinc-50/80 p-4">
          <div>
            <div className="mb-4 px-2">
              <div className="text-[14px] font-semibold text-zinc-900">Aura 设置</div>
              <div className="mt-0.5 text-[11px] text-zinc-400">
                邮箱账号 · 按需缓存 · 安全
              </div>
            </div>
            <nav className="space-y-1">
              {navTabs.map((item) => {
                const active = section === item.id;
                return (
                  <button
                    key={item.id}
                    onClick={() => setSection(item.id)}
                    className={`flex w-full items-center gap-2.5 rounded-xl px-2.5 py-2 text-[13px] transition ${
                      active
                        ? 'bg-white font-medium text-zinc-900 shadow-xs'
                        : 'text-zinc-600 hover:bg-black/[0.04] hover:text-zinc-900'
                    }`}
                  >
                    <span className={active ? 'text-blue-600' : 'text-zinc-400'}>
                      {item.icon}
                    </span>
                    <span>{item.label}</span>
                  </button>
                );
              })}
            </nav>
          </div>

          <div className="rounded-xl border border-blue-500/15 bg-blue-50/70 p-2.5 text-[11px] text-blue-900">
            <div className="flex items-center gap-1.5 font-medium">
              <ShieldCheck className="h-3.5 w-3.5 text-blue-600" />
              <span>软删除 + 人工确认</span>
            </div>
            <p className="mt-1 leading-relaxed text-blue-800/80">
              所有删除仅移入服务器「已删除邮件」并需弹窗二次确认，可随时为单账号开启只读保护锁。
            </p>
          </div>
        </aside>

        {/* 右侧主体 */}
        <div className="flex min-w-0 flex-1 flex-col bg-white/92">
          <header className="flex shrink-0 items-center justify-between border-b border-black/[0.05] px-6 py-4">
            <div>
              <h2 className="text-[15px] font-semibold text-zinc-900">
                {navTabs.find((t) => t.id === section)?.label}
              </h2>
              <p className="mt-0.5 text-[12px] text-zinc-400">
                {section === 'accounts' &&
                  '添加和管理公司邮箱与个人邮箱，设置发件人姓名、签名与只读保护'}
                {section === 'ai-roadmap' &&
                  '可选配置 AI 摘要、写信润色与智能分类；不开启也能正常收发全部邮件'}
                {section === 'appearance' &&
                  '定制界面字体风格、全局缩放比例，以及邮件正文阅读与撰写排版'}
                {section === 'cache' &&
                  '管理新邮件提醒频率、桌面通知与本地缓存空间（仅按需下载，不爆盘）'}
                {section === 'safety' &&
                  '所有删除均进废纸篓可恢复，密码仅存系统钥匙串，AI 绝不自动发信'}
              </p>
            </div>
            <button
              onClick={onClose}
              className="rounded-xl p-1.5 text-zinc-400 hover:bg-black/[0.05] hover:text-zinc-800"
            >
              <X className="h-4 w-4" />
            </button>
          </header>

          <div className="min-h-0 flex-1 overflow-y-auto px-6 py-4">
            {/* Tab 1: 账号与发件人 */}
            {section === 'accounts' && (
              <div className="space-y-4">
                {accounts.map((acc) => (
                  <AccountConfigCard
                    key={acc.id}
                    acc={acc}
                    onSync={() => onSyncAccount(acc.id)}
                    onUpdated={onAccountUpdated}
                    onRemoved={() => onAccountRemoved(acc.id)}
                    onToast={onToast}
                  />
                ))}

                {adding ? (
                  <div className="rounded-2xl border border-blue-500/25 bg-blue-50/30 p-4">
                    <div className="mb-3 flex items-center justify-between">
                      <div>
                        <span className="text-[13.5px] font-semibold text-zinc-900">
                          添加邮箱账号
                        </span>
                        <span className="ml-2 text-[11.5px] text-zinc-500">
                          第 1 步选邮箱类型 → 第 2 步填必填项即可连接
                        </span>
                      </div>
                      {accounts.length > 0 && (
                        <button
                          onClick={() => setAdding(false)}
                          className="text-[12px] text-zinc-500 hover:text-zinc-800"
                        >
                          收起
                        </button>
                      )}
                    </div>

                    <div className="mb-3 grid grid-cols-2 gap-2">
                      {(
                        [
                          {
                            id: 'eas',
                            title: '公司邮箱（免 VPN 随时收发）',
                            sub: '推荐 · 手机能配就能用（ActiveSync）',
                            icon: <Smartphone className="h-3.5 w-3.5 text-teal-600" />,
                          },
                          {
                            id: 'ews',
                            title: '公司邮箱（内网 / VPN 直连）',
                            sub: '高速直连 Exchange，支持绑定免 VPN 备用',
                            icon: <Server className="h-3.5 w-3.5 text-indigo-600" />,
                          },
                          {
                            id: 'graph-oauth',
                            title: 'Outlook / Microsoft 365',
                            sub: '通过微软网页安全授权登录（自动续期）',
                            icon: <KeyRound className="h-3.5 w-3.5 text-blue-600" />,
                          },
                          {
                            id: 'graph-token',
                            title: 'Outlook 临时令牌速测',
                            sub: '适合开发者粘贴临时 Token 快速体验',
                            icon: <CheckCircle2 className="h-3.5 w-3.5 text-sky-600" />,
                          },
                          {
                            id: 'imap',
                            title: '通用邮箱 (IMAP / SMTP)',
                            sub: '密码、授权码或网页授权 · 仅加密连接',
                            icon: <Inbox className="h-3.5 w-3.5 text-amber-600" />,
                          },
                        ] as const
                      ).map((m) => (
                        <button
                          key={m.id}
                          onClick={() => {
                            setConnectMode(m.id);
                            setShowAdvancedConnect(false);
                            setErrorMsg(null);
                          }}
                          className={`rounded-xl border p-2.5 text-left transition ${
                            m.id === 'imap' ? 'col-span-2' : ''
                          } ${
                            connectMode === m.id
                              ? 'border-blue-500 bg-white shadow-xs'
                              : 'border-black/[0.06] bg-white/70 hover:bg-white'
                          }`}
                        >
                          <div className="flex items-center gap-1.5 text-[12px] font-semibold text-zinc-900">
                            {m.icon}
                            <span>{m.title}</span>
                          </div>
                          <div className="mt-0.5 text-[10.5px] text-zinc-500">{m.sub}</div>
                        </button>
                      ))}
                    </div>

                    {connectMode === 'eas' && (
                      <div className="space-y-2.5">
                        <div className="flex items-start gap-2 rounded-xl border border-teal-500/20 bg-white/85 p-3 text-[11.5px] leading-relaxed text-zinc-600">
                          <HelpCircle className="mt-0.5 h-3.5 w-3.5 shrink-0 text-teal-600" />
                          <div>
                            <div className="font-medium text-zinc-800">
                              填这 3 项即可：服务器地址一般与手机自带邮件里填的 Exchange 服务器相同（如 mail.example.com）
                            </div>
                            <div className="mt-0.5 text-[11px] text-zinc-500">
                              首次接入若收到「新移动设备确认」邮件，在网页邮箱确认放行后再点同步即可；密码仅加密存 macOS 钥匙串。
                            </div>
                          </div>
                        </div>

                        <div className="grid grid-cols-2 gap-2">
                          <label className="block">
                            <span className="mb-1 block text-[11px] font-medium text-zinc-600">
                              公司邮箱 <span className="text-rose-500">*</span>
                            </span>
                            <input
                              inputMode="email"
                              autoComplete="off"
                              autoCorrect="off"
                              autoCapitalize="none"
                              spellCheck={false}
                              value={easEmail}
                              onChange={(e) => setEasEmail(e.target.value)}
                              placeholder="name@example.com"
                              className="w-full rounded-xl border border-black/[0.08] bg-white px-3 py-2 text-[12.5px] focus:border-blue-400 focus:outline-none"
                            />
                          </label>
                          <label className="block">
                            <span className="mb-1 block text-[11px] font-medium text-zinc-600">
                              服务器地址 <span className="text-rose-500">*</span>
                            </span>
                            <input
                              autoComplete="off"
                              autoCorrect="off"
                              autoCapitalize="none"
                              spellCheck={false}
                              value={easEndpoint}
                              onChange={(e) => setEasEndpoint(e.target.value)}
                              placeholder="例如：mail.example.com"
                              className="w-full rounded-xl border border-black/[0.08] bg-white px-3 py-2 font-mono text-[12px] focus:border-blue-400 focus:outline-none"
                            />
                          </label>
                        </div>

                        <label className="block">
                          <span className="mb-1 block text-[11px] font-medium text-zinc-600">
                            邮箱密码 <span className="text-rose-500">*</span>
                          </span>
                          <input
                            type="password"
                            autoComplete="off"
                            value={easPassword}
                            onChange={(e) => setEasPassword(e.target.value)}
                            placeholder="输入邮箱密码（仅加密存入 macOS 系统钥匙串）"
                            className="w-full rounded-xl border border-black/[0.08] bg-white px-3 py-2 text-[12.5px] focus:border-blue-400 focus:outline-none"
                          />
                        </label>

                        <button
                          type="button"
                          onClick={() => setShowAdvancedConnect((v) => !v)}
                          className="inline-flex items-center gap-1 text-[11.5px] font-medium text-zinc-500 hover:text-zinc-800"
                        >
                          {showAdvancedConnect ? (
                            <ChevronDown className="h-3.5 w-3.5" />
                          ) : (
                            <ChevronRight className="h-3.5 w-3.5" />
                          )}
                          <span>更多选项（可选：登录用户名、发件人姓名、同步天数）</span>
                        </button>

                        {showAdvancedConnect && (
                          <div className="grid grid-cols-2 gap-2 rounded-xl border border-black/[0.06] bg-white/80 p-3">
                            <input
                              value={easLabel}
                              onChange={(e) => setEasLabel(e.target.value)}
                              placeholder="侧边栏别名（如：公司邮箱）"
                              className="rounded-lg border border-black/[0.08] bg-white px-2.5 py-1.5 text-[12px] focus:border-blue-400 focus:outline-none"
                            />
                            <input
                              value={easDisplayName}
                              onChange={(e) => setEasDisplayName(e.target.value)}
                              placeholder="发件人姓名（如：张明）"
                              className="rounded-lg border border-black/[0.08] bg-white px-2.5 py-1.5 text-[12px] focus:border-blue-400 focus:outline-none"
                            />
                            <input
                              autoComplete="off"
                              autoCorrect="off"
                              autoCapitalize="none"
                              spellCheck={false}
                              value={easUsername}
                              onChange={(e) => setEasUsername(e.target.value)}
                              placeholder="登录用户名（留空默认同邮箱）"
                              className="rounded-lg border border-black/[0.08] bg-white px-2.5 py-1.5 font-mono text-[11.5px] focus:border-blue-400 focus:outline-none"
                            />
                            <select
                              value={easWindowDays}
                              onChange={(e) => setEasWindowDays(Number(e.target.value))}
                              className="rounded-lg border border-black/[0.08] bg-white px-2.5 py-1.5 text-[12px] text-zinc-700"
                            >
                              <option value={7}>默认同步近 7 天</option>
                              <option value={14}>默认同步近 14 天</option>
                              <option value={30}>默认同步近 30 天（推荐）</option>
                            </select>
                          </div>
                        )}

                        <div className="flex items-center justify-between pt-1">
                          <span className="text-[11px] text-zinc-400">
                            默认同步近 {easWindowDays} 天邮件，接入后可随时在卡片上调整
                          </span>
                          <button
                            disabled={submitting || !easEndpoint.trim() || !easPassword}
                            onClick={handleEASConnect}
                            className="inline-flex items-center gap-1.5 rounded-xl bg-teal-600 px-4 py-2 text-[12.5px] font-medium text-white transition hover:bg-teal-700 disabled:opacity-50"
                          >
                            {submitting && <Loader2 className="h-3.5 w-3.5 animate-spin" />}
                            <span>{submitting ? '正在验证并连接…' : '验证并接入账号'}</span>
                          </button>
                        </div>
                      </div>
                    )}

                    {connectMode === 'graph-oauth' && (
                      <div className="space-y-2.5">
                        <div className="rounded-xl border border-blue-500/15 bg-white/85 p-3 text-[11.5px] leading-relaxed text-zinc-600">
                          <div className="flex items-center justify-between gap-2">
                            <span className="font-medium text-zinc-800">
                              通过微软官方登录页授权（需填写微软应用 Client ID，支持自动续期）
                            </span>
                            <button
                              onClick={() =>
                                mailClient.openExternalURL(
                                  'https://portal.azure.com/#view/Microsoft_AAD_RegisteredApps/ApplicationsListBlade'
                                )
                              }
                              className="inline-flex shrink-0 items-center gap-1 font-medium text-blue-600 hover:underline"
                            >
                              <span>前往 Azure 创建应用</span>
                              <ExternalLink className="h-3 w-3" />
                            </button>
                          </div>
                          <div className="mt-1 text-[11px] text-zinc-500">
                            注册应用时将重定向 URI 设为本机回环 <code className="rounded bg-zinc-100 px-1">http://localhost</code>，并允许公共客户端流即可。
                          </div>
                        </div>

                        <label className="block">
                          <span className="mb-1 block text-[11px] font-medium text-zinc-600">
                            Microsoft 应用 ID (Client ID) <span className="text-rose-500">*</span>
                          </span>
                          <input
                            autoComplete="off"
                            autoCorrect="off"
                            autoCapitalize="none"
                            spellCheck={false}
                            value={oauthClientId}
                            onChange={(e) => setOauthClientId(e.target.value)}
                            placeholder="例如：11111111-2222-3333-4444-555555555555"
                            className="w-full rounded-xl border border-black/[0.08] bg-white px-3 py-2 font-mono text-[12px] focus:border-blue-400 focus:outline-none"
                          />
                        </label>

                        <button
                          type="button"
                          onClick={() => setShowAdvancedConnect((v) => !v)}
                          className="inline-flex items-center gap-1 text-[11.5px] font-medium text-zinc-500 hover:text-zinc-800"
                        >
                          {showAdvancedConnect ? (
                            <ChevronDown className="h-3.5 w-3.5" />
                          ) : (
                            <ChevronRight className="h-3.5 w-3.5" />
                          )}
                          <span>更多选项（可选：组织 Tenant ID、别名、同步天数）</span>
                        </button>

                        {showAdvancedConnect && (
                          <div className="grid grid-cols-2 gap-2 rounded-xl border border-black/[0.06] bg-white/80 p-3">
                            <input
                              value={oauthLabel}
                              onChange={(e) => setOauthLabel(e.target.value)}
                              placeholder="侧边栏别名（如：个人 Outlook）"
                              className="rounded-lg border border-black/[0.08] bg-white px-2.5 py-1.5 text-[12px] focus:border-blue-400 focus:outline-none"
                            />
                            <input
                              value={oauthDisplayName}
                              onChange={(e) => setOauthDisplayName(e.target.value)}
                              placeholder="发件人姓名（可选）"
                              className="rounded-lg border border-black/[0.08] bg-white px-2.5 py-1.5 text-[12px] focus:border-blue-400 focus:outline-none"
                            />
                            <input
                              autoComplete="off"
                              autoCorrect="off"
                              autoCapitalize="none"
                              spellCheck={false}
                              value={oauthTenant}
                              onChange={(e) => setOauthTenant(e.target.value)}
                              placeholder="Tenant ID（个人保持 common）"
                              className="rounded-lg border border-black/[0.08] bg-white px-2.5 py-1.5 font-mono text-[11.5px] focus:border-blue-400 focus:outline-none"
                            />
                            <select
                              value={oauthWindowDays}
                              onChange={(e) => setOauthWindowDays(Number(e.target.value))}
                              className="rounded-lg border border-black/[0.08] bg-white px-2.5 py-1.5 text-[12px] text-zinc-800"
                            >
                              <option value={14}>同步近 14 天</option>
                              <option value={30}>同步近 30 天（推荐）</option>
                              <option value={90}>同步近 90 天</option>
                            </select>
                          </div>
                        )}

                        <div className="flex items-center justify-between pt-1">
                          <span className="text-[11px] text-zinc-400">
                            点击后将在默认浏览器中打开微软安全登录页
                          </span>
                          <button
                            disabled={submitting || !oauthClientId.trim()}
                            onClick={handleGraphOAuthLogin}
                            className="inline-flex items-center gap-1.5 rounded-xl bg-blue-600 px-4 py-2 text-[12.5px] font-medium text-white transition hover:bg-blue-700 disabled:opacity-50"
                          >
                            {submitting && <Loader2 className="h-3.5 w-3.5 animate-spin" />}
                            <span>{submitting ? '请在浏览器中完成授权…' : '在浏览器中登录'}</span>
                          </button>
                        </div>
                      </div>
                    )}

                    {connectMode === 'graph-token' && (
                      <div className="space-y-2.5">
                        <div className="rounded-xl border border-sky-500/20 bg-white/85 p-3 text-[11.5px] leading-relaxed text-zinc-600">
                          <div className="flex items-center justify-between gap-2">
                            <span className="font-medium text-zinc-800">
                              在微软 Graph Explorer 登录后复制 Access Token，10 秒快速体验（有效期约 1 小时）
                            </span>
                            <button
                              onClick={() =>
                                mailClient.openExternalURL(
                                  'https://developer.microsoft.com/graph/graph-explorer'
                                )
                              }
                              className="inline-flex shrink-0 items-center gap-1 font-medium text-blue-600 hover:underline"
                            >
                              <span>打开 Graph Explorer</span>
                              <ExternalLink className="h-3 w-3" />
                            </button>
                          </div>
                        </div>

                        <label className="block">
                          <span className="mb-1 block text-[11px] font-medium text-zinc-600">
                            Access Token <span className="text-rose-500">*</span>
                          </span>
                          <input
                            type="password"
                            autoComplete="off"
                            value={accessToken}
                            onChange={(e) => setAccessToken(e.target.value)}
                            placeholder="粘贴临时 Access Token（仅加密存入系统钥匙串）"
                            className="w-full rounded-xl border border-black/[0.08] bg-white px-3 py-2 font-mono text-[12px] focus:border-blue-400 focus:outline-none"
                          />
                        </label>

                        <button
                          type="button"
                          onClick={() => setShowAdvancedConnect((v) => !v)}
                          className="inline-flex items-center gap-1 text-[11.5px] font-medium text-zinc-500 hover:text-zinc-800"
                        >
                          {showAdvancedConnect ? (
                            <ChevronDown className="h-3.5 w-3.5" />
                          ) : (
                            <ChevronRight className="h-3.5 w-3.5" />
                          )}
                          <span>更多选项（可选：别名、自定义接口地址、指定邮箱）</span>
                        </button>

                        {showAdvancedConnect && (
                          <div className="grid grid-cols-2 gap-2 rounded-xl border border-black/[0.06] bg-white/80 p-3">
                            <input
                              value={tokenLabel}
                              onChange={(e) => setTokenLabel(e.target.value)}
                              placeholder="账号别名"
                              className="rounded-lg border border-black/[0.08] bg-white px-2.5 py-1.5 text-[12px] focus:border-blue-400 focus:outline-none"
                            />
                            <input
                              value={tokenDisplayName}
                              onChange={(e) => setTokenDisplayName(e.target.value)}
                              placeholder="发件人姓名（可选）"
                              className="rounded-lg border border-black/[0.08] bg-white px-2.5 py-1.5 text-[12px] focus:border-blue-400 focus:outline-none"
                            />
                            <input
                              autoComplete="off"
                              autoCorrect="off"
                              autoCapitalize="none"
                              spellCheck={false}
                              value={tokenEndpoint}
                              onChange={(e) => setTokenEndpoint(e.target.value)}
                              placeholder="https://graph.microsoft.com/v1.0"
                              className="rounded-lg border border-black/[0.08] bg-white px-2.5 py-1.5 font-mono text-[11.5px] focus:border-blue-400 focus:outline-none"
                            />
                            <input
                              inputMode="email"
                              autoComplete="off"
                              autoCorrect="off"
                              autoCapitalize="none"
                              spellCheck={false}
                              value={tokenMailbox}
                              onChange={(e) => setTokenMailbox(e.target.value)}
                              placeholder="指定邮箱（默认留空自动识别）"
                              className="rounded-lg border border-black/[0.08] bg-white px-2.5 py-1.5 font-mono text-[11.5px] focus:border-blue-400 focus:outline-none"
                            />
                          </div>
                        )}

                        <div className="flex justify-end pt-1">
                          <button
                            disabled={submitting || !accessToken.trim()}
                            onClick={handleGraphTokenConnect}
                            className="inline-flex items-center gap-1.5 rounded-xl bg-zinc-900 px-4 py-2 text-[12.5px] font-medium text-white transition hover:bg-zinc-800 disabled:opacity-50"
                          >
                            {submitting && <Loader2 className="h-3.5 w-3.5 animate-spin" />}
                            <span>{submitting ? '正在验证并同步…' : '验证并接入'}</span>
                          </button>
                        </div>
                      </div>
                    )}

                    {connectMode === 'ews' && (
                      <div className="space-y-2.5">
                        <div className="flex items-start gap-2 rounded-xl border border-indigo-500/20 bg-white/85 p-3 text-[11.5px] leading-relaxed text-zinc-600">
                          <HelpCircle className="mt-0.5 h-3.5 w-3.5 shrink-0 text-indigo-600" />
                          <div>
                            <div className="font-medium text-zinc-800">
                              适合在公司内网或连着 VPN 使用，接入后还可在账号卡片一键绑定「外网免 VPN 备用通道」
                            </div>
                            <div className="mt-0.5 text-[11px] text-zinc-500">
                              EWS 地址通常为公司网页邮箱域名加上 <code className="rounded bg-zinc-100 px-1">/EWS/Exchange.asmx</code>（可向公司 IT 确认）。
                            </div>
                          </div>
                        </div>

                        <div className="grid grid-cols-2 gap-2">
                          <label className="block">
                            <span className="mb-1 block text-[11px] font-medium text-zinc-600">
                              公司邮箱 <span className="text-rose-500">*</span>
                            </span>
                            <input
                              inputMode="email"
                              autoComplete="off"
                              autoCorrect="off"
                              autoCapitalize="none"
                              spellCheck={false}
                              value={ewsEmail}
                              onChange={(e) => setEwsEmail(e.target.value)}
                              placeholder="name@example.com"
                              className="w-full rounded-xl border border-black/[0.08] bg-white px-3 py-2 text-[12.5px] focus:border-blue-400 focus:outline-none"
                            />
                          </label>
                          <label className="block">
                            <span className="mb-1 block text-[11px] font-medium text-zinc-600">
                              密码 / Token <span className="text-rose-500">*</span>
                            </span>
                            <input
                              type="password"
                              value={ewsPassword}
                              onChange={(e) => setEwsPassword(e.target.value)}
                              placeholder="邮箱密码（仅加密存钥匙串）"
                              className="w-full rounded-xl border border-black/[0.08] bg-white px-3 py-2 text-[12.5px] focus:border-blue-400 focus:outline-none"
                            />
                          </label>
                        </div>

                        <label className="block">
                          <span className="mb-1 block text-[11px] font-medium text-zinc-600">
                            EWS 服务器地址 <span className="text-rose-500">*</span>
                          </span>
                          <input
                            autoComplete="off"
                            autoCorrect="off"
                            autoCapitalize="none"
                            spellCheck={false}
                            value={ewsEndpoint}
                            onChange={(e) => setEwsEndpoint(e.target.value)}
                            placeholder="https://mail.example.com/EWS/Exchange.asmx"
                            className="w-full rounded-xl border border-black/[0.08] bg-white px-3 py-2 font-mono text-[12px] focus:border-blue-400 focus:outline-none"
                          />
                        </label>

                        <button
                          type="button"
                          onClick={() => setShowAdvancedConnect((v) => !v)}
                          className="inline-flex items-center gap-1 text-[11.5px] font-medium text-zinc-500 hover:text-zinc-800"
                        >
                          {showAdvancedConnect ? (
                            <ChevronDown className="h-3.5 w-3.5" />
                          ) : (
                            <ChevronRight className="h-3.5 w-3.5" />
                          )}
                          <span>更多选项（可选：认证方式、域账号、发件人姓名、同步天数）</span>
                        </button>

                        {showAdvancedConnect && (
                          <div className="grid grid-cols-2 gap-2 rounded-xl border border-black/[0.06] bg-white/80 p-3">
                            <input
                              value={ewsLabel}
                              onChange={(e) => setEwsLabel(e.target.value)}
                              placeholder="侧边栏别名（如：公司邮箱）"
                              className="rounded-lg border border-black/[0.08] bg-white px-2.5 py-1.5 text-[12px] focus:border-blue-400 focus:outline-none"
                            />
                            <input
                              value={ewsDisplayName}
                              onChange={(e) => setEwsDisplayName(e.target.value)}
                              placeholder="发件人姓名（如：张明）"
                              className="rounded-lg border border-black/[0.08] bg-white px-2.5 py-1.5 text-[12px] focus:border-blue-400 focus:outline-none"
                            />
                            <select
                              value={ewsAuthType}
                              onChange={(e) =>
                                setEwsAuthType(e.target.value as 'ntlm' | 'basic' | 'bearer')
                              }
                              className="rounded-lg border border-black/[0.08] bg-white px-2.5 py-1.5 text-[12px] text-zinc-800"
                            >
                              <option value="ntlm">NTLM（公司域账号推荐）</option>
                              <option value="basic">Basic Auth (HTTPS)</option>
                              <option value="bearer">OAuth Bearer Token</option>
                            </select>
                            <input
                              autoComplete="off"
                              autoCorrect="off"
                              autoCapitalize="none"
                              spellCheck={false}
                              value={ewsUsername}
                              onChange={(e) => setEwsUsername(e.target.value)}
                              placeholder={
                                ewsAuthType === 'bearer'
                                  ? '用户名（可选）'
                                  : '登录用户名（留空默认同邮箱）'
                              }
                              className="rounded-lg border border-black/[0.08] bg-white px-2.5 py-1.5 font-mono text-[11.5px] focus:border-blue-400 focus:outline-none"
                            />
                            <select
                              value={ewsWindowDays}
                              onChange={(e) => setEwsWindowDays(Number(e.target.value))}
                              className="col-span-2 rounded-lg border border-black/[0.08] bg-white px-2.5 py-1.5 text-[12px] text-zinc-700"
                            >
                              <option value={14}>默认同步近 14 天</option>
                              <option value={30}>默认同步近 30 天（推荐）</option>
                              <option value={90}>默认同步近 90 天</option>
                            </select>
                          </div>
                        )}

                        <div className="flex items-center justify-between pt-1">
                          <span className="text-[11px] text-zinc-400">
                            默认认证：{ewsAuthType.toUpperCase()} · 同步近 {ewsWindowDays} 天
                          </span>
                          <button
                            disabled={submitting || !ewsEndpoint.trim() || !ewsPassword}
                            onClick={handleEWSConnect}
                            className="inline-flex items-center gap-1.5 rounded-xl bg-zinc-900 px-4 py-2 text-[12.5px] font-medium text-white transition hover:bg-zinc-800 disabled:opacity-50"
                          >
                            {submitting && <Loader2 className="h-3.5 w-3.5 animate-spin" />}
                            <span>{submitting ? '正在验证并同步…' : '验证并接入账号'}</span>
                          </button>
                        </div>
                      </div>
                    )}

                    {connectMode === 'imap' && (
                      <div className="space-y-2.5">
                        <div className="flex items-start gap-2 rounded-xl border border-amber-500/20 bg-white/85 p-3 text-[11.5px] leading-relaxed text-zinc-600">
                          <HelpCircle className="mt-0.5 h-3.5 w-3.5 shrink-0 text-amber-600" />
                          <div>
                            <div className="font-medium text-zinc-800">
                              支持 Gmail、iCloud、QQ、163、Fastmail 及各类标准 IMAP / SMTP 邮箱（全程加密传输）
                            </div>
                            <div className="mt-0.5 text-[11px] text-zinc-500">
                              {imapAuthKind === 'oauth'
                                ? '使用浏览器网页授权登录，自动续期；Gmail 桌面应用需同时填客户端 ID 与客户端密钥（仅存系统钥匙串，无需登记回调地址）。'
                                : '仅建立 TLS / STARTTLS 加密连接（IMAP 993/143，SMTP 465/587）；开启了两步验证的邮箱请填写应用专用密码或授权码。'}
                            </div>
                          </div>
                        </div>

                        <div className="flex gap-2">
                          {(
                            [
                              { id: 'password' as const, label: '密码或授权码' },
                              { id: 'oauth' as const, label: '网页授权（Gmail / Outlook）' },
                            ]
                          ).map((item) => (
                            <button
                              key={item.id}
                              type="button"
                              onClick={() => {
                                setImapAuthKind(item.id);
                                setErrorMsg(null);
                                if (item.id === 'oauth') applyImapOAuthPreset(imapOAuthProvider);
                              }}
                              className={`rounded-lg border px-2.5 py-1 text-[11.5px] font-medium transition ${
                                imapAuthKind === item.id
                                  ? 'border-blue-500 bg-white text-blue-700 shadow-2xs'
                                  : 'border-black/[0.08] bg-white/70 text-zinc-600 hover:bg-white'
                              }`}
                            >
                              {item.label}
                            </button>
                          ))}
                        </div>

                        {imapAuthKind === 'password' ? (
                          <>
                            <div className="grid grid-cols-2 gap-2">
                              <label className="block">
                                <span className="mb-1 block text-[11px] font-medium text-zinc-600">
                                  邮箱地址 <span className="text-rose-500">*</span>
                                </span>
                                <input
                                  inputMode="email"
                                  autoComplete="off"
                                  autoCorrect="off"
                                  autoCapitalize="none"
                                  spellCheck={false}
                                  value={imapEmail}
                                  onChange={(e) => setImapEmail(e.target.value)}
                                  placeholder="name@example.com"
                                  className="w-full rounded-xl border border-black/[0.08] bg-white px-3 py-2 text-[12.5px] focus:border-blue-400 focus:outline-none"
                                />
                              </label>
                              <label className="block">
                                <span className="mb-1 block text-[11px] font-medium text-zinc-600">
                                  密码或授权码 <span className="text-rose-500">*</span>
                                </span>
                                <input
                                  type="password"
                                  autoComplete="off"
                                  value={imapPassword}
                                  onChange={(e) => setImapPassword(e.target.value)}
                                  placeholder="仅加密存入 macOS 钥匙串"
                                  className="w-full rounded-xl border border-black/[0.08] bg-white px-3 py-2 text-[12.5px] focus:border-blue-400 focus:outline-none"
                                />
                              </label>
                            </div>
                            <div className="grid grid-cols-2 gap-2">
                              <label className="block">
                                <span className="mb-1 block text-[11px] font-medium text-zinc-600">
                                  收信服务器 (IMAP) <span className="text-rose-500">*</span>
                                </span>
                                <input
                                  autoComplete="off"
                                  autoCorrect="off"
                                  autoCapitalize="none"
                                  spellCheck={false}
                                  value={imapServer}
                                  onChange={(e) => setImapServer(e.target.value)}
                                  placeholder="imap.example.com:993"
                                  className="w-full rounded-xl border border-black/[0.08] bg-white px-3 py-2 font-mono text-[12px] focus:border-blue-400 focus:outline-none"
                                />
                              </label>
                              <label className="block">
                                <span className="mb-1 block text-[11px] font-medium text-zinc-600">
                                  发信服务器 (SMTP) <span className="text-rose-500">*</span>
                                </span>
                                <input
                                  autoComplete="off"
                                  autoCorrect="off"
                                  autoCapitalize="none"
                                  spellCheck={false}
                                  value={imapSmtpServer}
                                  onChange={(e) => setImapSmtpServer(e.target.value)}
                                  placeholder="smtp.example.com:465"
                                  className="w-full rounded-xl border border-black/[0.08] bg-white px-3 py-2 font-mono text-[12px] focus:border-blue-400 focus:outline-none"
                                />
                              </label>
                            </div>
                          </>
                        ) : (
                          <div className="grid grid-cols-3 gap-2">
                            <label className="block">
                              <span className="mb-1 block text-[11px] font-medium text-zinc-600">
                                邮箱服务商 <span className="text-rose-500">*</span>
                              </span>
                              <select
                                value={imapOAuthProvider}
                                onChange={(e) =>
                                  applyImapOAuthPreset(e.target.value as 'gmail' | 'microsoft')
                                }
                                className="w-full rounded-xl border border-black/[0.08] bg-white px-2.5 py-2 text-[12px] text-zinc-800"
                              >
                                <option value="gmail">Gmail</option>
                                <option value="microsoft">Outlook / Microsoft 365</option>
                              </select>
                            </label>
                            <label className="block">
                              <span className="mb-1 block text-[11px] font-medium text-zinc-600">
                                客户端 ID <span className="text-rose-500">*</span>
                              </span>
                              <input
                                autoComplete="off"
                                spellCheck={false}
                                value={imapClientId}
                                onChange={(e) => setImapClientId(e.target.value)}
                                placeholder="OAuth Client ID"
                                className="w-full rounded-xl border border-black/[0.08] bg-white px-3 py-2 font-mono text-[12px] focus:border-blue-400 focus:outline-none"
                              />
                            </label>
                            {imapOAuthProvider === 'microsoft' ? (
                              <label className="block">
                                <span className="mb-1 block text-[11px] font-medium text-zinc-600">
                                  租户 ID（默认 common）
                                </span>
                                <input
                                  autoComplete="off"
                                  spellCheck={false}
                                  value={imapTenant}
                                  onChange={(e) => setImapTenant(e.target.value)}
                                  placeholder="common"
                                  className="w-full rounded-xl border border-black/[0.08] bg-white px-3 py-2 font-mono text-[12px] focus:border-blue-400 focus:outline-none"
                                />
                              </label>
                            ) : (
                              <label className="block">
                                <span className="mb-1 block text-[11px] font-medium text-zinc-600">
                                  客户端密钥 <span className="text-rose-500">*</span>
                                </span>
                                <input
                                  type="password"
                                  autoComplete="off"
                                  spellCheck={false}
                                  value={imapClientSecret}
                                  onChange={(e) => setImapClientSecret(e.target.value)}
                                  placeholder="仅存系统钥匙串"
                                  className="w-full rounded-xl border border-black/[0.08] bg-white px-3 py-2 font-mono text-[12px] focus:border-blue-400 focus:outline-none"
                                />
                              </label>
                            )}
                          </div>
                        )}

                        <button
                          type="button"
                          onClick={() => setShowAdvancedConnect((v) => !v)}
                          className="inline-flex items-center gap-1 text-[11.5px] font-medium text-zinc-500 hover:text-zinc-800"
                        >
                          {showAdvancedConnect ? (
                            <ChevronDown className="h-3.5 w-3.5" />
                          ) : (
                            <ChevronRight className="h-3.5 w-3.5" />
                          )}
                          <span>
                            {imapAuthKind === 'oauth'
                              ? '更多选项（可选：邮箱地址、别名、发件人姓名）'
                              : '更多选项（可选：登录用户名、别名、发件人姓名）'}
                          </span>
                        </button>

                        {showAdvancedConnect && (
                          <div className="grid grid-cols-2 gap-2 rounded-xl border border-black/[0.06] bg-white/80 p-3">
                            <input
                              value={imapLabel}
                              onChange={(e) => setImapLabel(e.target.value)}
                              placeholder="侧边栏别名（如：个人邮箱）"
                              className="rounded-lg border border-black/[0.08] bg-white px-2.5 py-1.5 text-[12px] focus:border-blue-400 focus:outline-none"
                            />
                            <input
                              value={imapDisplayName}
                              onChange={(e) => setImapDisplayName(e.target.value)}
                              placeholder="发件人姓名（如：张明）"
                              className="rounded-lg border border-black/[0.08] bg-white px-2.5 py-1.5 text-[12px] focus:border-blue-400 focus:outline-none"
                            />
                            {imapAuthKind === 'password' ? (
                              <input
                                autoComplete="off"
                                autoCorrect="off"
                                autoCapitalize="none"
                                spellCheck={false}
                                value={imapUsername}
                                onChange={(e) => setImapUsername(e.target.value)}
                                placeholder="登录用户名（留空默认同邮箱）"
                                className="col-span-2 rounded-lg border border-black/[0.08] bg-white px-2.5 py-1.5 font-mono text-[11.5px] focus:border-blue-400 focus:outline-none"
                              />
                            ) : (
                              <input
                                inputMode="email"
                                autoComplete="off"
                                autoCorrect="off"
                                autoCapitalize="none"
                                spellCheck={false}
                                value={imapEmail}
                                onChange={(e) => setImapEmail(e.target.value)}
                                placeholder="邮箱地址（可选，留空自动识别）"
                                className="col-span-2 rounded-lg border border-black/[0.08] bg-white px-2.5 py-1.5 font-mono text-[11.5px] focus:border-blue-400 focus:outline-none"
                              />
                            )}
                          </div>
                        )}

                        <div className="flex items-center justify-between gap-3 pt-1">
                          <span className="text-[11px] text-zinc-400">
                            {imapAuthKind === 'oauth'
                              ? `将自动连接官方 ${imapOAuthProvider === 'gmail' ? 'Gmail' : 'Outlook'} 服务器并在浏览器完成授权`
                              : '接入后自动开启实时推送，按最新在前分页按需加载'}
                          </span>
                          <button
                            disabled={
                              submitting ||
                              (imapAuthKind === 'password'
                                ? !imapServer.trim() ||
                                  !imapSmtpServer.trim() ||
                                  !imapEmail.trim() ||
                                  !imapPassword
                                : !imapClientId.trim() ||
                                  (imapOAuthProvider === 'gmail' && !imapClientSecret))
                            }
                            onClick={imapAuthKind === 'oauth' ? handleIMAPOAuth : handleIMAPConnect}
                            className="inline-flex shrink-0 items-center gap-1.5 rounded-xl bg-zinc-900 px-4 py-2 text-[12.5px] font-medium text-white transition hover:bg-zinc-800 disabled:opacity-50"
                          >
                            {submitting && <Loader2 className="h-3.5 w-3.5 animate-spin" />}
                            <span>
                              {submitting
                                ? '正在验证并同步…'
                                : imapAuthKind === 'oauth'
                                  ? '在浏览器中授权'
                                  : '验证并接入账号'}
                            </span>
                          </button>
                        </div>
                      </div>
                    )}

                    {errorMsg && (
                      <div className="mt-3 flex items-start gap-2 rounded-xl border border-rose-500/20 bg-rose-50 px-3 py-2 text-[11.5px] text-rose-700">
                        <ShieldAlert className="mt-0.5 h-3.5 w-3.5 shrink-0" />
                        <span>{errorMsg}</span>
                      </div>
                    )}
                  </div>
                ) : (
                  <button
                    onClick={() => setAdding(true)}
                    className="flex w-full items-center justify-center gap-1.5 rounded-2xl border border-dashed border-zinc-300 py-3 text-[12.5px] font-medium text-zinc-600 transition hover:border-blue-400 hover:bg-blue-50/30 hover:text-blue-700"
                  >
                    <Plus className="h-4 w-4" />
                    <span>添加新的邮箱账号</span>
                  </button>
                )}
              </div>
            )}

            {/* Tab 2: 按需同步与缓存 */}
            {section === 'cache' && (
              <div className="space-y-4">
                <div className="grid grid-cols-3 gap-3">
                  <div className="rounded-2xl border border-black/[0.06] bg-white p-3.5">
                    <div className="text-[11px] text-zinc-400">已索引邮件列表</div>
                    <div className="mt-1 text-[20px] font-semibold tabular-nums text-zinc-900">
                      {cacheStats.metadataCount} 封
                    </div>
                    <div className="mt-0.5 text-[11px] text-zinc-500">
                      覆盖 {cacheStats.folderCount} 个文件夹
                    </div>
                  </div>
                  <div className="rounded-2xl border border-black/[0.06] bg-white p-3.5">
                    <div className="text-[11px] text-zinc-400">已缓存邮件正文</div>
                    <div className="mt-1 text-[20px] font-semibold tabular-nums text-zinc-900">
                      {formatBytes(cacheStats.bodyCacheBytes)}
                    </div>
                    <div className="mt-0.5 text-[11px] text-zinc-500">
                      已缓存 {cacheStats.bodyCachedCount} 封完整正文
                    </div>
                  </div>
                  <div className="rounded-2xl border border-black/[0.06] bg-white p-3.5">
                    <div className="text-[11px] text-zinc-400">已下载附件文件</div>
                    <div className="mt-1 text-[20px] font-semibold tabular-nums text-zinc-900">
                      {formatBytes(cacheStats.attachmentCacheBytes)}
                    </div>
                    <div className="mt-0.5 text-[11px] text-zinc-500">
                      已下载 {cacheStats.attachmentCachedCount} 个附件
                    </div>
                  </div>
                </div>

                <div className="rounded-2xl border border-black/[0.06] bg-white p-4">
                  <div className="text-[13px] font-semibold text-zinc-900">
                    后台定时收信与新邮件桌面通知
                  </div>
                  <div className="mt-0.5 text-[11.5px] text-zinc-500">
                    后台按需增量检查各账号收件箱新邮件，仅拉取轻量元数据，发现新未读邮件时更新角标并提醒。
                  </div>
                  <div className="mt-3 flex flex-wrap items-center justify-between gap-4 border-t border-black/[0.04] pt-3 text-[12px] text-zinc-700">
                    <label className="flex items-center gap-2">
                      <span>自动轮询频率</span>
                      <select
                        value={syncSettings.autoSyncMinutes}
                        onChange={async (e) => {
                          const next: SyncSettings = {
                            ...syncSettings,
                            autoSyncMinutes: Number(e.target.value),
                          };
                          setSyncSettings(next);
                          await mailClient.updateSyncSettings(next);
                          onToast(
                            next.autoSyncMinutes === 0
                              ? '已关闭后台自动轮询'
                              : `已设置为每 ${next.autoSyncMinutes} 分钟自动检查新邮件`
                          );
                        }}
                        className="rounded-lg border border-black/[0.08] bg-zinc-50 px-2.5 py-1 font-medium text-zinc-800"
                      >
                        <option value={0}>关闭自动同步</option>
                        <option value={1}>每 1 分钟</option>
                        <option value={3}>每 3 分钟（推荐）</option>
                        <option value={5}>每 5 分钟</option>
                        <option value={10}>每 10 分钟</option>
                      </select>
                    </label>

                    <button
                      onClick={async () => {
                        const next: SyncSettings = {
                          ...syncSettings,
                          enableNotifications: !syncSettings.enableNotifications,
                        };
                        setSyncSettings(next);
                        await mailClient.updateSyncSettings(next);
                        onToast(next.enableNotifications ? '已开启新邮件系统通知' : '已静音新邮件系统通知');
                      }}
                      className="inline-flex items-center gap-2 font-medium text-zinc-700"
                    >
                      <span>macOS 新邮件桌面通知</span>
                      <span
                        className={`relative inline-flex h-5 w-9 items-center rounded-full transition ${
                          syncSettings.enableNotifications ? 'bg-blue-600' : 'bg-zinc-300'
                        }`}
                      >
                        <span
                          className={`inline-block h-4 w-4 rounded-full bg-white shadow-xs transition ${
                            syncSettings.enableNotifications ? 'translate-x-4.5' : 'translate-x-0.5'
                          }`}
                        />
                      </span>
                    </button>
                  </div>
                </div>

                <div className="flex items-center justify-between rounded-2xl border border-black/[0.06] bg-white p-4">
                  <div>
                    <div className="text-[13px] font-semibold text-zinc-900">清理本地缓存副本</div>
                    <div className="mt-0.5 text-[11.5px] text-zinc-500">
                      仅删除本机缓存的正文或附件文件，保留邮件列表元数据，绝不触碰远程服务器。
                    </div>
                  </div>
                  <div className="flex shrink-0 items-center gap-2">
                    <button
                      disabled={clearingCache !== null}
                      onClick={handleClearBodyCache}
                      className="rounded-xl border border-black/[0.08] px-3 py-1.5 text-[12px] font-medium text-zinc-700 hover:bg-zinc-50 disabled:opacity-50"
                    >
                      {clearingCache === 'body' ? '清理中…' : '清理正文缓存'}
                    </button>
                    <button
                      disabled={clearingCache !== null}
                      onClick={handleClearAttachmentCache}
                      className="rounded-xl border border-black/[0.08] px-3 py-1.5 text-[12px] font-medium text-zinc-700 hover:bg-zinc-50 disabled:opacity-50"
                    >
                      {clearingCache === 'attachment' ? '清理中…' : '清理附件缓存'}
                    </button>
                  </div>
                </div>
              </div>
            )}

            {/* Tab 3: 安全护栏说明 */}
            {section === 'safety' && (
              <div className="space-y-3">
                {[
                  {
                    title: '删除邮件仅移入废纸篓，绝不永久硬删',
                    desc: '点击删除前都会弹窗二次确认，且仅将邮件移入邮箱「已删除邮件」文件夹，随时可找回，不会发生不可逆误删。',
                  },
                  {
                    title: '发信必须由您亲手确认，AI 绝不擅自发送',
                    desc: 'AI 助手最多只能帮您生成回复草稿或润色内容；真正发出邮件必须由您在界面点击「发送邮件」或按下 ⌘↵。',
                  },
                  {
                    title: '随时为任意账号开启「只读保护锁」',
                    desc: '在「邮箱账号」中可随时给任意账号上锁；锁定后，该账号仅允许浏览与搜索，彻底禁止发送、回复与删除操作。',
                  },
                  {
                    title: '密码与密钥只存 macOS 系统钥匙串',
                    desc: '所有邮箱密码、登录令牌与 AI API Key 均交由 macOS 原生钥匙串加密保存，绝不以明文形式写入本地数据库或配置文件。',
                  },
                ].map((item) => (
                  <div
                    key={item.title}
                    className="flex items-start gap-3 rounded-2xl border border-blue-500/15 bg-blue-50/35 p-4"
                  >
                    <ShieldCheck className="mt-0.5 h-4 w-4 shrink-0 text-blue-600" />
                    <div>
                      <div className="text-[13px] font-semibold text-zinc-900">{item.title}</div>
                      <p className="mt-0.5 text-[12px] leading-relaxed text-zinc-600">
                        {item.desc}
                      </p>
                    </div>
                  </div>
                ))}
                <div className="flex items-center justify-between gap-5 rounded-2xl border border-black/[0.08] bg-white px-4 py-3.5 shadow-[0_1px_2px_rgba(15,23,42,0.03)]">
                  <div>
                    <div className="text-[13px] font-semibold text-zinc-900">
                      允许所有邮件加载远程图片
                    </div>
                    <p className="mt-0.5 text-[12px] leading-relaxed text-zinc-500">
                      关闭时，含远程图片的邮件会单独提示。点过「加载此邮件图片」的邮件，下次打开会自动加载。开启后，阅读、打印和导出 PDF
                      都会请求邮件中的 http/https 图片，发件人可能据此知道你打开了邮件。随邮件附带的图片始终显示。
                    </p>
                  </div>
                  <button
                    type="button"
                    role="switch"
                    aria-checked={remoteImages.loadAll}
                    aria-label="允许所有邮件加载远程图片"
                    onClick={() => updateRemoteImages({ loadAll: !remoteImages.loadAll })}
                    className={`relative h-5 w-9 shrink-0 rounded-full transition ${
                      remoteImages.loadAll ? 'bg-blue-600' : 'bg-zinc-300'
                    }`}
                  >
                    <span
                      className={`absolute top-0.5 left-0.5 h-4 w-4 rounded-full bg-white shadow-xs transition-transform ${
                        remoteImages.loadAll ? 'translate-x-4' : 'translate-x-0'
                      }`}
                    />
                  </button>
                </div>
              </div>
            )}

            {/* Tab 2: 外观与字体排版 */}
            {section === 'appearance' && <AppearanceSettingsPanel onToast={onToast} />}

            {/* Tab 3: AI 双层推理引擎配置 */}
            {section === 'ai-roadmap' && <AISettingsPanel onToast={onToast} />}
          </div>
        </div>
      </div>
      </div>
    </Portal>
  );
};
