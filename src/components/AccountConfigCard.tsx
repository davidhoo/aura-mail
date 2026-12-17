import React, { useEffect, useRef, useState } from 'react';
import {
  AlertCircle,
  Check,
  CheckCircle2,
  ChevronDown,
  ChevronRight,
  Code2,
  Eye,
  EyeOff,
  ImagePlus,
  KeyRound,
  Loader2,
  Lock,
  PauseCircle,
  PlayCircle,
  RefreshCw,
  ShieldCheck,
  Smartphone,
  Trash2,
  Unlock,
  User,
  X,
} from 'lucide-react';
import { Portal, Z_LAYER } from './FloatingLayer';
import { OofPanel } from './OofPanel';
import { Account, formatFullDateTime, mailClient } from '../services/mailClient';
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
          默认邮件签名（支持直接从 Outlook / Apple Mail / 网页粘贴富文本与图片）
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

/** 返回弹窗内当前可聚焦的交互元素列表（按 DOM 顺序）。 */
function getFocusableElements(container: HTMLElement): HTMLElement[] {
  const selector = [
    'a[href]',
    'button:not([disabled])',
    'input:not([disabled])',
    'select:not([disabled])',
    'textarea:not([disabled])',
    '[tabindex]:not([tabindex="-1"])',
  ].join(', ');
  return Array.from(container.querySelectorAll<HTMLElement>(selector)).filter(
    (el) => !el.hasAttribute('disabled') && el.getAttribute('aria-hidden') !== 'true'
  );
}

/** 弹窗可访问性焦点管理：打开移入焦点、Tab/Shift+Tab 焦点陷阱、Esc 关闭、关闭后还原焦点。 */
function useDialogFocusTrap({
  open,
  dialogRef,
  initialFocusRef,
  onClose,
  disableClose = false,
}: {
  open: boolean;
  dialogRef: React.RefObject<HTMLDivElement | null>;
  initialFocusRef?: React.RefObject<HTMLElement | null>;
  onClose: () => void;
  disableClose?: boolean;
}) {
  const previousFocusRef = useRef<HTMLElement | null>(null);
  const wasOpenRef = useRef(false);
  const onCloseRef = useRef(onClose);
  const disableCloseRef = useRef(disableClose);

  onCloseRef.current = onClose;
  disableCloseRef.current = disableClose;

  useEffect(() => {
    if (open && !wasOpenRef.current) {
      previousFocusRef.current =
        document.activeElement instanceof HTMLElement ? document.activeElement : null;
      wasOpenRef.current = true;

      const timer = window.setTimeout(() => {
        const dialog = dialogRef.current;
        if (!dialog) return;
        const preferred = initialFocusRef?.current;
        if (preferred && !preferred.hasAttribute('disabled')) {
          preferred.focus();
          return;
        }
        const focusable = getFocusableElements(dialog);
        if (focusable.length > 0) {
          focusable[0].focus();
        } else {
          dialog.focus();
        }
      }, 30);

      return () => window.clearTimeout(timer);
    }

    if (!open && wasOpenRef.current) {
      wasOpenRef.current = false;
      const prev = previousFocusRef.current;
      previousFocusRef.current = null;
      if (prev && prev.isConnected) {
        window.requestAnimationFrame(() => {
          if (prev.isConnected) prev.focus();
        });
      }
    }
  }, [open, dialogRef, initialFocusRef]);

  useEffect(() => {
    if (!open) return;

    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === 'Escape') {
        e.preventDefault();
        e.stopImmediatePropagation();
        if (!disableCloseRef.current) {
          onCloseRef.current();
        }
        return;
      }

      if (e.key === 'Tab') {
        const dialog = dialogRef.current;
        if (!dialog) return;

        const focusable = getFocusableElements(dialog);
        if (focusable.length === 0) {
          e.preventDefault();
          dialog.focus();
          return;
        }

        const first = focusable[0];
        const last = focusable[focusable.length - 1];
        const active =
          document.activeElement instanceof HTMLElement ? document.activeElement : null;

        if (!active || !dialog.contains(active)) {
          e.preventDefault();
          (e.shiftKey ? last : first).focus();
          return;
        }

        if (e.shiftKey && active === first) {
          e.preventDefault();
          last.focus();
          return;
        }

        if (!e.shiftKey && active === last) {
          e.preventDefault();
          first.focus();
        }
      }
    };

    window.addEventListener('keydown', onKeyDown, true);
    return () => window.removeEventListener('keydown', onKeyDown, true);
  }, [open, dialogRef]);
}

/** 返回账号协议的中文展示标签。 */
function getProviderLabel(acc: Account): string {
  if (acc.provider === 'imap') {
    return acc.authMode === 'oauth' ? 'IMAP / SMTP · OAuth' : 'IMAP / SMTP';
  }
  if (acc.provider === 'exchange-graph') return 'Exchange Graph';
  if (acc.provider === 'exchange-eas') return 'Exchange ActiveSync';
  return acc.easFallbackEndpoint ? 'Exchange 双通道 (EWS + EAS)' : 'Exchange EWS';
}

/** 独立居中「更新凭据」对话框：挂在 Portal 顶层（Z_LAYER.dropdown），点击「凭据」后立即可见，不受卡片滚动位置限制。 */
const CredentialUpdateDialog: React.FC<{
  acc: Account;
  open: boolean;
  onClose: () => void;
  onUpdated: (updated: Account) => void;
  onToast: (msg: string) => void;
}> = ({ acc, open, onClose, onUpdated, onToast }) => {
  const [secret, setSecret] = useState('');
  const [showSecret, setShowSecret] = useState(false);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [succeeded, setSucceeded] = useState(false);
  const dialogRef = useRef<HTMLDivElement>(null);
  const inputRef = useRef<HTMLInputElement>(null);
  const closeTimerRef = useRef<number | null>(null);

  const isImapOAuth = acc.provider === 'imap' && acc.authMode === 'oauth';
  const isGraph = acc.provider === 'exchange-graph';

  useDialogFocusTrap({
    open,
    dialogRef,
    initialFocusRef: inputRef,
    onClose,
    disableClose: saving,
  });

  useEffect(() => {
    if (!open) {
      if (closeTimerRef.current !== null) {
        window.clearTimeout(closeTimerRef.current);
        closeTimerRef.current = null;
      }
      setSecret('');
      setShowSecret(false);
      setSaving(false);
      setError(null);
      setSucceeded(false);
      return;
    }
    return () => {
      if (closeTimerRef.current !== null) {
        window.clearTimeout(closeTimerRef.current);
        closeTimerRef.current = null;
      }
    };
  }, [open]);

  if (!open) return null;

  const handleSubmit = async (e?: React.FormEvent) => {
    e?.preventDefault();
    if (isImapOAuth || saving || !secret.trim()) return;
    setSaving(true);
    setError(null);
    setSucceeded(false);
    try {
      const updated = await mailClient.updateAccountCredential({
        accountId: acc.id,
        accessToken: isGraph ? secret.trim() : undefined,
        password: !isGraph ? secret : undefined,
      });
      setSucceeded(true);
      setSecret('');
      onUpdated(updated);
      onToast(`已更新「${updated.label}」钥匙串凭据并通过连通性校验`);
      closeTimerRef.current = window.setTimeout(() => {
        closeTimerRef.current = null;
        onClose();
      }, 650);
    } catch (err) {
      setError(err instanceof Error ? err.message : '凭据校验失败，请检查后重试');
    } finally {
      setSaving(false);
    }
  };

  return (
    <Portal>
      <div
        onClick={() => {
          if (!saving) onClose();
        }}
        style={{ zIndex: Z_LAYER.dropdown }}
        className="fixed inset-0 flex items-center justify-center bg-zinc-950/20 p-4 backdrop-blur-[2px]"
      >
        <div
          ref={dialogRef}
          tabIndex={-1}
          role="dialog"
          aria-modal="true"
          aria-labelledby={`cred-dialog-title-${acc.id}`}
          onClick={(e) => e.stopPropagation()}
          className="w-full max-w-[440px] overflow-hidden rounded-2xl border border-black/[0.08] bg-white/95 shadow-[0_24px_60px_rgba(15,23,42,0.2)] backdrop-blur-2xl focus:outline-none"
        >
          {/* 弹窗头部 */}
          <div className="flex items-start justify-between gap-3 border-b border-black/[0.05] px-5 py-4">
            <div className="flex min-w-0 items-start gap-2.5">
              <div className="flex h-8 w-8 shrink-0 items-center justify-center rounded-xl bg-blue-500/10 text-blue-600">
                <KeyRound className="h-4 w-4" />
              </div>
              <div className="min-w-0">
                <h3
                  id={`cred-dialog-title-${acc.id}`}
                  className="text-[13.5px] font-semibold text-zinc-900"
                >
                  更新账号凭据
                </h3>
                <p className="mt-0.5 truncate font-mono text-[11px] text-zinc-500" title={acc.email}>
                  {acc.label} · {acc.email}
                </p>
              </div>
            </div>
            <button
              type="button"
              disabled={saving}
              onClick={onClose}
              aria-label="关闭凭据弹窗"
              className="rounded-lg p-1 text-zinc-400 hover:bg-black/[0.05] hover:text-zinc-700 disabled:opacity-40"
            >
              <X className="h-4 w-4" />
            </button>
          </div>

          {/* 弹窗内容区 */}
          <form onSubmit={(e) => void handleSubmit(e)} className="space-y-3.5 px-5 py-4">
            <div className="rounded-xl border border-blue-500/15 bg-blue-50/55 px-3 py-2.5 text-[11.5px] leading-relaxed text-zinc-700">
              {isGraph
                ? '更新 Microsoft Graph Access Token。若需测试发信或删除邮件，请在 Graph Explorer 中勾选 Mail.ReadWrite 与 Mail.Send 权限。'
                : isImapOAuth
                  ? '该账号使用浏览器 OAuth 网页授权，访问令牌会自动续期。若长期失效或续期失败，请移除账号后重新授权登录。'
                  : acc.provider === 'imap'
                    ? '输入新的 IMAP / SMTP 密码或应用专用授权码；保存前将同时校验收信与发信连通性，并仅加密存入 macOS 钥匙串。'
                    : '输入新的邮箱密码或 Bearer Token；保存前将校验服务器连通性，并仅加密存入 macOS 钥匙串。'}
            </div>

            {!isImapOAuth && (
              <div>
                <label className="mb-1.5 flex items-center justify-between text-[11.5px] font-medium text-zinc-700">
                  <span>{isGraph ? 'Access Token' : '新密码 / 授权码'}</span>
                  <span className="inline-flex items-center gap-1 text-[10.5px] font-normal text-zinc-400">
                    <ShieldCheck className="h-3 w-3 text-emerald-600" />
                    macOS 钥匙串加密存储
                  </span>
                </label>
                <div className="relative flex items-center">
                  <input
                    ref={inputRef}
                    type={showSecret ? 'text' : 'password'}
                    value={secret}
                    disabled={saving || succeeded}
                    onChange={(e) => {
                      setSecret(e.target.value);
                      if (error) setError(null);
                    }}
                    placeholder={
                      isGraph
                        ? '粘贴新的 Access Token…'
                        : acc.provider === 'imap'
                          ? '输入新密码或授权码…'
                          : '输入新密码或 Bearer Token…'
                    }
                    className="w-full rounded-xl border border-black/[0.1] bg-zinc-50/70 py-2 pr-9 pl-3 font-mono text-[12px] text-zinc-900 transition focus:border-blue-500 focus:bg-white focus:outline-none disabled:opacity-60"
                  />
                  <button
                    type="button"
                    onClick={() => setShowSecret((v) => !v)}
                    aria-label={showSecret ? '隐藏内容' : '显示内容'}
                    aria-pressed={showSecret}
                    title={showSecret ? '隐藏内容' : '显示内容'}
                    className="absolute right-2 rounded-md p-1 text-zinc-400 hover:bg-black/[0.04] hover:text-zinc-700 focus:outline-none focus-visible:ring-2 focus-visible:ring-blue-500/40"
                  >
                    {showSecret ? <EyeOff className="h-3.5 w-3.5" /> : <Eye className="h-3.5 w-3.5" />}
                  </button>
                </div>
                {!secret.trim() && !error && !succeeded && (
                  <p className="mt-1.5 text-[11px] text-zinc-400">
                    输入完成后按 Enter 或点击「更新并校验」即可验证连通性。
                  </p>
                )}
              </div>
            )}

            {error && (
              <div className="flex items-start gap-2 rounded-xl border border-rose-500/20 bg-rose-50/85 px-3 py-2 text-[11.5px] leading-relaxed text-rose-700">
                <AlertCircle className="mt-0.5 h-3.5 w-3.5 shrink-0" />
                <span className="min-w-0 break-words">{error}</span>
              </div>
            )}

            {succeeded && (
              <div className="flex items-center gap-2 rounded-xl border border-emerald-500/20 bg-emerald-50/90 px-3 py-2 text-[11.5px] font-medium text-emerald-700">
                <CheckCircle2 className="h-4 w-4 shrink-0" />
                <span>凭据校验通过，已安全写入钥匙串</span>
              </div>
            )}

            <div className="flex items-center justify-end gap-2 pt-1">
              <button
                type="button"
                disabled={saving}
                onClick={onClose}
                className="rounded-xl border border-black/[0.08] bg-white px-3.5 py-1.5 text-[12px] font-medium text-zinc-600 hover:bg-zinc-50 disabled:opacity-40"
              >
                {isImapOAuth ? '知道了' : '取消'}
              </button>
              {!isImapOAuth && (
                <button
                  type="submit"
                  disabled={saving || succeeded || !secret.trim()}
                  className="inline-flex items-center gap-1.5 rounded-xl bg-blue-600 px-4 py-1.5 text-[12px] font-medium text-white shadow-xs transition hover:bg-blue-700 disabled:cursor-not-allowed disabled:opacity-45"
                >
                  {saving && <Loader2 className="h-3.5 w-3.5 animate-spin" />}
                  <span>{saving ? '校验中…' : succeeded ? '已更新' : '更新并校验'}</span>
                </button>
              )}
            </div>
          </form>
        </div>
      </div>
    </Portal>
  );
};

/** 轻量移除账号二次确认弹窗：避免误触垃圾桶直接清理本地缓存与钥匙串。 */
const RemoveAccountDialog: React.FC<{
  acc: Account;
  open: boolean;
  onClose: () => void;
  onConfirm: () => Promise<void>;
}> = ({ acc, open, onClose, onConfirm }) => {
  const [removing, setRemoving] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const dialogRef = useRef<HTMLDivElement>(null);
  const cancelBtnRef = useRef<HTMLButtonElement>(null);

  useDialogFocusTrap({
    open,
    dialogRef,
    initialFocusRef: cancelBtnRef,
    onClose,
    disableClose: removing,
  });

  useEffect(() => {
    if (!open) {
      setRemoving(false);
      setError(null);
    }
  }, [open]);

  if (!open) return null;

  return (
    <Portal>
      <div
        onClick={() => {
          if (!removing) onClose();
        }}
        style={{ zIndex: Z_LAYER.dropdown }}
        className="fixed inset-0 flex items-center justify-center bg-zinc-950/20 p-4 backdrop-blur-[2px]"
      >
        <div
          ref={dialogRef}
          tabIndex={-1}
          role="dialog"
          aria-modal="true"
          aria-labelledby={`remove-dialog-title-${acc.id}`}
          onClick={(e) => e.stopPropagation()}
          className="w-full max-w-[400px] rounded-2xl border border-black/[0.08] bg-white/95 p-5 shadow-[0_24px_60px_rgba(15,23,42,0.2)] backdrop-blur-2xl focus:outline-none"
        >
          <div className="flex items-start gap-3">
            <div className="flex h-8 w-8 shrink-0 items-center justify-center rounded-xl bg-rose-500/10 text-rose-600">
              <Trash2 className="h-4 w-4" />
            </div>
            <div className="min-w-0">
              <h3
                id={`remove-dialog-title-${acc.id}`}
                className="text-[13.5px] font-semibold text-zinc-900"
              >
                从本机移除「{acc.label}」？
              </h3>
              <p className="mt-1 text-[11.5px] leading-relaxed text-zinc-500">
                仅清理本机 SQLite 缓存与 macOS 钥匙串凭据，不会删除服务器上的任何邮件。如只想暂时停用，建议改为点击「暂停」。
              </p>
            </div>
          </div>
          {error && (
            <div className="mt-3 flex items-start gap-2 rounded-xl border border-rose-500/20 bg-rose-50/85 px-3 py-2 text-[11.5px] leading-relaxed text-rose-700">
              <AlertCircle className="mt-0.5 h-3.5 w-3.5 shrink-0" />
              <span className="min-w-0 break-words">{error}</span>
            </div>
          )}
          <div className="mt-4 flex items-center justify-end gap-2">
            <button
              ref={cancelBtnRef}
              type="button"
              disabled={removing}
              onClick={onClose}
              className="rounded-xl border border-black/[0.08] bg-white px-3.5 py-1.5 text-[12px] font-medium text-zinc-600 hover:bg-zinc-50 disabled:opacity-40"
            >
              取消
            </button>
            <button
              type="button"
              disabled={removing}
              onClick={async () => {
                setRemoving(true);
                setError(null);
                try {
                  await onConfirm();
                } catch (err) {
                  setError(err instanceof Error ? err.message : '移除账号失败，请稍后重试');
                } finally {
                  setRemoving(false);
                }
              }}
              className="inline-flex items-center gap-1.5 rounded-xl bg-rose-600 px-3.5 py-1.5 text-[12px] font-medium text-white hover:bg-rose-700 disabled:opacity-50"
            >
              {removing && <Loader2 className="h-3.5 w-3.5 animate-spin" />}
              <span>{removing ? '移除中…' : '确认移除'}</span>
            </button>
          </div>
        </div>
      </div>
    </Portal>
  );
};

/** 单个已接入账号的可编辑配置卡片：头部概览 + 高频策略条 + 分层折叠设置 + 独立凭据弹窗。 */
export const AccountConfigCard: React.FC<{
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

  const [identityOpen, setIdentityOpen] = useState(false);
  const [easSectionOpen, setEasSectionOpen] = useState(false);
  const [credDialogOpen, setCredDialogOpen] = useState(false);
  const [removeDialogOpen, setRemoveDialogOpen] = useState(false);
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

  const identitySummary = [
    acc.displayName?.trim() || '未设发件人姓名',
    acc.signature?.trim() ? '已设签名' : '无签名',
  ].join(' · ');

  return (
    <div
      className={`rounded-2xl border p-4 shadow-[0_1px_3px_rgba(15,23,42,0.03)] transition ${
        acc.paused
          ? 'border-zinc-300/70 bg-zinc-50/85'
          : 'border-black/[0.07] bg-white'
      }`}
    >
      {/* 1. Primary 身份信息 + Primary 操作栏 */}
      <div className="flex flex-wrap items-start justify-between gap-3">
        <div className="min-w-0 flex-1">
          <div className="flex flex-wrap items-center gap-1.5">
            <span
              className={`h-2.5 w-2.5 shrink-0 rounded-full ${
                acc.paused ? 'bg-zinc-400' : acc.colorDot
              }`}
            />
            <span
              className={`text-[14px] font-semibold tracking-[-0.01em] ${
                acc.paused ? 'text-zinc-500' : 'text-zinc-900'
              }`}
            >
              {acc.label}
            </span>
            <span className="rounded-full bg-blue-500/10 px-2 py-0.5 text-[10.5px] font-medium text-blue-700">
              {getProviderLabel(acc)}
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
            {!acc.paused && acc.syncStatus === 'syncing' && (
              <span className="inline-flex items-center gap-1 rounded-full bg-blue-500/10 px-2 py-0.5 text-[10.5px] font-medium text-blue-700">
                <Loader2 className="h-2.5 w-2.5 animate-spin" />
                同步中
              </span>
            )}
          </div>

          <div
            className="mt-1 truncate font-mono text-[11.5px] text-zinc-500"
            title={`${acc.displayName ? `${acc.displayName} <${acc.email}>` : acc.email} · ${acc.endpoint}`}
          >
            {acc.displayName ? `${acc.displayName} <${acc.email}>` : acc.email} · {acc.endpoint}
          </div>

          <div className="mt-0.5 text-[11px] text-zinc-400">
            {acc.paused
              ? '已暂停同步与后台轮询，本地缓存与钥匙串凭据已完整保留'
              : acc.syncStatus === 'syncing'
                ? acc.lastSyncAt > 0
                  ? `正在同步邮件…（上次同步：${formatFullDateTime(acc.lastSyncAt)}）`
                  : '正在同步邮件…'
                : acc.lastSyncAt > 0
                  ? `上次同步：${formatFullDateTime(acc.lastSyncAt)}`
                  : '尚未完成同步'}
          </div>
        </div>

        {/* 右侧主要操作按钮组 */}
        <div className="flex shrink-0 flex-wrap items-center gap-1.5">
          {acc.paused ? (
            <button
              type="button"
              disabled={togglingPause}
              onClick={() => void handleTogglePause()}
              title="恢复该账号同步与收发"
              className="inline-flex items-center gap-1 rounded-lg bg-blue-600 px-2.5 py-1 text-[11.5px] font-medium text-white shadow-2xs transition hover:bg-blue-700 disabled:opacity-50"
            >
              <PlayCircle className="h-3.5 w-3.5" />
              <span>恢复使用</span>
            </button>
          ) : (
            <button
              type="button"
              onClick={onSync}
              title="立即同步此账号"
              className="inline-flex items-center gap-1 rounded-lg border border-black/[0.08] bg-white px-2.5 py-1 text-[11.5px] font-medium text-zinc-700 shadow-2xs transition hover:bg-zinc-50"
            >
              <RefreshCw className="h-3 w-3" />
              <span>同步</span>
            </button>
          )}
          <button
            type="button"
            onClick={() => setCredDialogOpen(true)}
            title="更新 Token 或密码"
            className="inline-flex items-center gap-1 rounded-lg border border-black/[0.08] bg-white px-2.5 py-1 text-[11.5px] font-medium text-zinc-700 shadow-2xs transition hover:border-blue-500/30 hover:bg-blue-50/50 hover:text-blue-700"
          >
            <KeyRound className="h-3 w-3" />
            <span>凭据</span>
          </button>
          {!acc.paused && (
            <button
              type="button"
              disabled={togglingPause}
              onClick={() => void handleTogglePause()}
              title="暂停使用（保留缓存与凭据，停止同步并从聚合视图隐藏）"
              className="inline-flex items-center gap-1 rounded-lg border border-black/[0.08] bg-white px-2 py-1 text-[11.5px] font-medium text-zinc-600 transition hover:bg-zinc-50 disabled:opacity-50"
            >
              <PauseCircle className="h-3 w-3" />
              <span>暂停</span>
            </button>
          )}
          <button
            type="button"
            onClick={() => setRemoveDialogOpen(true)}
            title="仅从本机移除（不影响服务器邮件）"
            className="rounded-lg p-1.5 text-zinc-400 transition hover:bg-rose-50 hover:text-rose-600"
          >
            <Trash2 className="h-3.5 w-3.5" />
          </button>
        </div>
      </div>

      {/* 同步错误高亮条：独立展示，方便一键定位凭据或网络问题 */}
      {!acc.paused && acc.lastSyncError && (
        <div className="mt-2.5 flex flex-wrap items-center justify-between gap-2 rounded-xl border border-rose-500/20 bg-rose-50/75 px-3 py-2 text-[11.5px] text-rose-700">
          <span className="flex min-w-0 flex-1 items-center gap-1.5">
            <AlertCircle className="h-3.5 w-3.5 shrink-0" />
            <span className="truncate" title={acc.lastSyncError}>
              同步异常：{acc.lastSyncError}
            </span>
          </span>
          <button
            type="button"
            onClick={() => setCredDialogOpen(true)}
            className="shrink-0 rounded-md bg-white/90 px-2 py-0.5 text-[11px] font-medium text-rose-700 shadow-2xs ring-1 ring-rose-500/20 hover:bg-white"
          >
            检查凭据
          </button>
        </div>
      )}

      {/* 2. 高频核心控制条：只读保护锁 + 同步时间窗 + 正文缓存上限 */}
      <div className="mt-3 flex flex-wrap items-center justify-between gap-x-4 gap-y-2 rounded-xl border border-black/[0.05] bg-zinc-50/75 px-3 py-2 text-[11.5px] text-zinc-600">
        <div className="flex flex-wrap items-center gap-x-3 gap-y-1.5">
          {/* IMAP 按「最新在前」逐页加载，不受时间窗约束，故不展示该选项 */}
          {acc.provider !== 'imap' && (
            <label className="flex items-center gap-1.5">
              <span className="text-zinc-500">同步窗口</span>
              <select
                value={acc.syncWindowDays}
                onChange={(e) =>
                  void handleUpdatePolicy(Number(e.target.value), acc.maxBodyCacheMB)
                }
                className="rounded-lg border border-black/[0.08] bg-white px-2 py-0.5 text-[11.5px] font-medium text-zinc-800 focus:border-blue-400 focus:outline-none"
              >
                <option value={7}>近 7 天</option>
                <option value={14}>近 14 天</option>
                <option value={30}>近 30 天（推荐）</option>
                <option value={90}>近 90 天</option>
              </select>
            </label>
          )}
          <label className="flex items-center gap-1.5">
            <span className="text-zinc-500">正文缓存</span>
            <select
              value={acc.maxBodyCacheMB}
              onChange={(e) =>
                void handleUpdatePolicy(acc.syncWindowDays, Number(e.target.value))
              }
              className="rounded-lg border border-black/[0.08] bg-white px-2 py-0.5 text-[11.5px] font-medium text-zinc-800 focus:border-blue-400 focus:outline-none"
            >
              <option value={50}>50 MB</option>
              <option value={100}>100 MB</option>
              <option value={200}>200 MB（推荐）</option>
              <option value={500}>500 MB</option>
            </select>
          </label>
        </div>

        <button
          type="button"
          disabled={savingProfile}
          onClick={() => void handleSaveProfile(!acc.readOnlyMode)}
          title={
            acc.readOnlyMode
              ? '当前为只读保护模式（禁止发信与删信），点击放开写操作'
              : '当前允许发信与移入废纸篓，点击开启只读保护'
          }
          className="inline-flex items-center gap-2 text-[11.5px] font-medium text-zinc-700 disabled:opacity-50"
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

      {/* 3. 次要 / 进阶设置分组（默认折叠，按需展开） */}
      <div className="mt-2.5 space-y-2">
        {/* 3.1 发件人姓名、侧边栏别名与默认签名 */}
        <div className="rounded-xl border border-black/[0.06] bg-white/70">
          <button
            type="button"
            onClick={() => setIdentityOpen((v) => !v)}
            className="flex w-full items-center justify-between gap-2 px-3 py-2 text-left transition hover:bg-zinc-50/70"
          >
            <span className="flex min-w-0 items-center gap-1.5 text-[12px] font-medium text-zinc-800">
              <User className="h-3.5 w-3.5 shrink-0 text-zinc-500" />
              <span>身份与邮件签名</span>
              {profileDirty && (
                <span className="rounded-full bg-amber-500/15 px-1.5 py-0.2 text-[10px] font-medium text-amber-700">
                  未保存
                </span>
              )}
            </span>
            <span className="flex shrink-0 items-center gap-1.5 text-[11px] text-zinc-400">
              <span className="hidden max-w-[220px] truncate sm:inline">{identitySummary}</span>
              {identityOpen ? (
                <ChevronDown className="h-3.5 w-3.5" />
              ) : (
                <ChevronRight className="h-3.5 w-3.5" />
              )}
            </span>
          </button>

          {identityOpen && (
            <div className="space-y-2.5 border-t border-black/[0.05] px-3 py-3">
              <div className="grid grid-cols-12 items-end gap-2">
                <label className="col-span-12 block sm:col-span-5">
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
                <label className="col-span-8 block sm:col-span-5">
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
                <div className="col-span-4 sm:col-span-2">
                  <button
                    type="button"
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
          )}
        </div>

        {/* 3.2 外网免 VPN 备用通道配置（仅自建 Exchange EWS 账号） */}
        {acc.provider === 'exchange-ews' && (
          <div className="rounded-xl border border-teal-500/18 bg-teal-50/35">
            <button
              type="button"
              onClick={() => setEasSectionOpen((v) => !v)}
              className="flex w-full items-center justify-between gap-2 px-3 py-2 text-left transition hover:bg-teal-50/60"
            >
              <span className="flex min-w-0 items-center gap-1.5 text-[12px] font-medium text-teal-900">
                <Smartphone className="h-3.5 w-3.5 shrink-0 text-teal-600" />
                <span>外网免 VPN 备用通道</span>
              </span>
              <span className="flex shrink-0 items-center gap-1.5 text-[11px] text-teal-800/75">
                <span className="hidden max-w-[220px] truncate font-mono sm:inline">
                  {acc.easFallbackEndpoint ? `已绑定 · ${acc.easFallbackEndpoint}` : '未开启'}
                </span>
                {easSectionOpen ? (
                  <ChevronDown className="h-3.5 w-3.5" />
                ) : (
                  <ChevronRight className="h-3.5 w-3.5" />
                )}
              </span>
            </button>

            {easSectionOpen && (
              <div className="border-t border-teal-500/12 px-3 py-2.5">
                <div className="flex flex-wrap items-center justify-between gap-2">
                  <span className="text-[11px] text-teal-800/80">
                    离网自动切换至 ActiveSync，共享同一套本地索引、缓存与账号密码。
                  </span>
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
                  <div className="mt-1.5 truncate font-mono text-[11px] text-teal-900">
                    当前地址：{acc.easFallbackEndpoint}
                  </div>
                ) : easEditing ? (
                  <div className="mt-2 space-y-2">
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
                ) : null}
              </div>
            )}
          </div>
        )}

        {/* 3.3 外出自动回复（Exchange EWS / EAS） */}
        {!acc.paused && <OofPanel acc={acc} onToast={onToast} />}
      </div>

      {/* 独立居中凭据更新弹窗 */}
      <CredentialUpdateDialog
        acc={acc}
        open={credDialogOpen}
        onClose={() => setCredDialogOpen(false)}
        onUpdated={onUpdated}
        onToast={onToast}
      />

      {/* 移除账号二次确认弹窗 */}
      <RemoveAccountDialog
        acc={acc}
        open={removeDialogOpen}
        onClose={() => setRemoveDialogOpen(false)}
        onConfirm={async () => {
          await mailClient.removeAccount(acc.id);
          setRemoveDialogOpen(false);
          onRemoved();
          onToast(`已从本机移除「${acc.label}」（仅清理本地缓存与钥匙串，未改动服务器）`);
        }}
      />
    </div>
  );
};
