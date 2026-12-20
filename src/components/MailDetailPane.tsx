import React, { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState } from 'react';
import { contactSearchLabel } from '../services/contactSearch';
import {
  Archive,
  Briefcase,
  Building2,
  Calendar,
  Check,
  CheckCircle2,
  ChevronDown,
  ChevronRight,
  ChevronUp,
  Clock,
  CloudDownload,
  Code2,
  Copy,
  Eye,
  FileDown,
  FileText,
  FolderInput,
  FolderOpen,
  Forward,
  HardDrive,
  Image as ImageIcon,
  Languages,
  Loader2,
  Mail,
  MailOpen,
  MapPin,
  MessageSquare,
  MoreHorizontal,
  Paperclip,
  PenLine,
  Phone,
  Plus,
  Printer,
  Reply,
  ReplyAll,
  Search,
  ShieldAlert,
  Sparkles,
  Star,
  Tag,
  Trash2,
  Wand2,
  X,
} from 'lucide-react';
import {
  Account,
  AttachmentMeta,
  CategoryPreset,
  ContactProfile,
  EmailAddress,
  formatBytes,
  formatFullDateTime,
  formatMailTime,
  getCategoryChipStyle,
  isDesktopRuntime,
  LocalDraft,
  mailClient,
  MailTranslation,
  MessageDetail,
  MessageSummary,
} from '../services/mailClient';
import { prefetchContactProfiles, useContactProfiles } from '../services/contactProfiles';
import { useAllowedRemoteImageMessages, useRemoteImageSettings } from '../services/remoteImages';
import {
  MONO_STACK,
  resolveReaderFontStack,
  TypographySettings,
  UI_SCALE_ZOOM,
  useTypographySettings,
} from '../services/typography';
import {
  buildPrintableMailHtml,
  highlightHtmlForFind,
  printMailDetail,
  sanitizeMailHtml,
} from '../utils/mailReaderTools';
import { recipientAddress, recipientHint } from '../services/recipientAddress';
import { ShortcutHint } from './ShortcutHint';
import {
  CLOSE_FLOATING_EVENT,
  Portal,
  closeAllFloatingLayers,
  getUiZoom,
  useAnchoredLayerStyle,
  Z_LAYER,
} from './FloatingLayer';
import { ContextMenu, ContextMenuItem } from './ContextMenu';
import { copyTextToClipboard } from '../utils/clipboard';
import {
  aiSummaryMetaText,
  attachmentToggleLabel,
  hasExpandableAiDetails,
  visibleAttachmentCount,
} from '../services/progressiveDisclosure';

interface MailDetailPaneProps {
  selectedSummary: MessageSummary | null;
  detail: MessageDetail | null;
  openedDraft?: LocalDraft | null;
  onEditDraft?: (draft: LocalDraft) => void;
  account?: Account;
  categoryPresets?: CategoryPreset[];
  categoryColorMap?: Record<string, string>;
  loading: boolean;
  error: string | null;
  downloadingAttachmentId: string | null;
  disableShortcuts?: boolean;
  showShortcutHints?: boolean;
  onRetryFetch: () => void;
  onToggleStar: (messageId: string) => void;
  onUpdateCategories?: (messageId: string, categories: string[]) => Promise<void>;
  onRespondMeeting?: (
    messageId: string,
    response: 'accept' | 'tentative' | 'decline'
  ) => Promise<void>;
  onArchiveLocal: (messageId: string, archived: boolean) => void;
  onSnoozeLocal: (messageId: string) => void;
  onToggleRead: (messageId: string, isRead: boolean) => void;
  onReply: (detail: MessageDetail, replyAll: boolean, initialDraftBody?: string) => void;
  onForward: (detail: MessageDetail) => void;
  onSummarizeAI?: (messageId: string, force?: boolean) => Promise<void>;
  aiSummarizing?: boolean;
  translation?: MailTranslation | null;
  translationView?: 'original' | 'translated';
  translating?: boolean;
  onTranslate?: (messageId: string, force?: boolean) => void;
  onTranslationViewChange?: (view: 'original' | 'translated') => void;
  onComposeTo?: (name: string, email: string) => void;
  onRequestMove: (msg: MessageSummary) => void;
  onRequestDelete: (msg: MessageSummary) => void;
  onSelectThreadMessage: (msg: MessageSummary) => void;
  onOpenAttachment: (att: AttachmentMeta) => void;
  onRevealAttachment: (att: AttachmentMeta) => void;
  onSaveAttachmentAs?: (att: AttachmentMeta) => void;
  onSearchSender?: (query: string) => void;
  onNotify?: (msg: string) => void;
}

/** 仿 macOS Apple Mail 联系人地址胶囊：点击展开同事名片卡，展示头像、职位部门、办公地/电话、完整邮箱及一键复制/写信。 */
const AddressPopoverChip: React.FC<{
  name: string;
  email: string;
  chipKey: string;
  openKey: string | null;
  profile?: ContactProfile;
  accountId?: string;
  onToggle: (key: string | null) => void;
  emphasize?: boolean;
  onCopy: (text: string, label: string) => void;
  onComposeTo?: (name: string, email: string) => void;
  emptyAddressHint?: string;
  onSearchContact?: (email: string) => void;
}> = ({
  name,
  email,
  chipKey,
  openKey,
  profile,
  accountId,
  onToggle,
  emphasize,
  onCopy,
  onComposeTo,
  emptyAddressHint = '未提供邮箱地址',
  onSearchContact,
}) => {
  const isOpen = openKey === chipKey;
  const triggerRef = useRef<HTMLButtonElement | null>(null);
  // 名片卡通过 Portal 固定定位到触发胶囊下方，避免被阅读器头部/主内容区 overflow-hidden 或层叠上下文裁剪遮挡
  const popoverStyle = useAnchoredLayerStyle(isOpen, triggerRef, {
    width: 300,
    offset: 6,
    maxHeight: 380,
  });
  const displayName = (name || '').trim() || profile?.displayName || email;
  const addr = (email || '').trim();
  const formattedFull =
    displayName && addr && displayName.toLowerCase() !== addr.toLowerCase()
      ? `${displayName} <${addr}>`
      : addr || displayName;
  const orgLine = [profile?.title, profile?.department, profile?.company]
    .filter((v): v is string => Boolean(v && v.trim()))
    .join(' · ');
  const phoneVal = profile?.mobilePhone || profile?.phone || '';
  const initial = (displayName || addr || '?').slice(0, 1).toUpperCase();
  const searchLabel = contactSearchLabel(displayName, addr);

  return (
    <span className="relative inline-flex items-center">
      <button
        ref={triggerRef}
        type="button"
        onClick={(e) => {
          e.stopPropagation();
          const nextOpen = !isOpen;
          onToggle(nextOpen ? chipKey : null);
          if (nextOpen && addr && !profile) {
            void prefetchContactProfiles(accountId || 'all', [addr]);
          }
        }}
        title={addr ? `${displayName} <${addr}> · 点击查看同事名片或复制地址` : displayName}
        className={`group inline-flex max-w-[240px] items-center rounded-md text-left transition ${
          isOpen
            ? emphasize
              ? 'bg-blue-500 px-1.5 py-0.5 font-semibold text-white shadow-xs'
              : 'bg-blue-500 px-2 py-0.5 font-medium text-white shadow-xs'
            : emphasize
              ? 'px-1 py-0.5 font-semibold text-zinc-900 hover:bg-blue-500/10 hover:text-blue-700'
              : 'bg-black/[0.04] px-2 py-0.5 font-medium text-zinc-700 hover:bg-blue-500/12 hover:text-blue-700'
        }`}
      >
        <span className="truncate">{displayName}</span>
      </button>

      {isOpen && popoverStyle && (
        <Portal>
          <div
            onClick={(e) => e.stopPropagation()}
            style={popoverStyle}
            className="overflow-x-hidden overflow-y-auto rounded-2xl border border-black/[0.09] bg-white/96 p-2.5 shadow-[0_14px_36px_rgba(15,23,42,0.16)] backdrop-blur-xl"
          >
          <div className="rounded-xl bg-zinc-50/95 p-2.5 select-text">
            <div className="flex items-start gap-2.5">
              <div className="flex h-10 w-10 shrink-0 items-center justify-center overflow-hidden rounded-full bg-blue-500/12 text-[14px] font-semibold text-blue-700 ring-1 ring-black/[0.05]">
                {profile?.hasPhoto && profile.avatarDataUrl ? (
                  <img
                    src={profile.avatarDataUrl}
                    alt={displayName}
                    className="h-full w-full object-cover"
                  />
                ) : (
                  initial
                )}
              </div>
              <div className="min-w-0 flex-1">
                <div className="truncate text-[13px] font-semibold text-zinc-900">{displayName}</div>
                {addr ? (
                  <div className="mt-0.5 break-all text-[12px] tracking-[-0.005em] text-zinc-500">
                    {addr}
                  </div>
                ) : (
                  <div className="mt-0.5 text-[11px] text-zinc-400">
                    {emptyAddressHint}
                  </div>
                )}
              </div>
            </div>

            {(orgLine || profile?.office || phoneVal) && (
              <div className="mt-2 space-y-1 border-t border-black/[0.06] pt-2 text-[11px] text-zinc-600">
                {orgLine && (
                  <div className="flex items-start gap-1.5">
                    {profile?.title ? (
                      <Briefcase className="mt-0.5 h-3 w-3 shrink-0 text-zinc-400" />
                    ) : (
                      <Building2 className="mt-0.5 h-3 w-3 shrink-0 text-zinc-400" />
                    )}
                    <span className="leading-snug">{orgLine}</span>
                  </div>
                )}
                {profile?.office && (
                  <div className="flex items-start gap-1.5">
                    <MapPin className="mt-0.5 h-3 w-3 shrink-0 text-zinc-400" />
                    <span className="leading-snug">{profile.office}</span>
                  </div>
                )}
                {phoneVal && (
                  <button
                    type="button"
                    onClick={() => onCopy(phoneVal, `已复制电话：${phoneVal}`)}
                    className="flex items-center gap-1.5 rounded px-0.5 text-left text-zinc-600 transition hover:text-blue-600"
                    title="点击复制电话号码"
                  >
                    <Phone className="h-3 w-3 shrink-0 text-zinc-400" />
                    <span className="tabular-nums">{phoneVal}</span>
                  </button>
                )}
              </div>
            )}
          </div>

          <div className="mt-1.5 space-y-0.5">
            {addr && (
              <button
                type="button"
                onClick={() => {
                  onCopy(addr, `已复制邮箱：${addr}`);
                  onToggle(null);
                }}
                className="flex w-full items-center gap-2 rounded-lg px-2.5 py-1.5 text-left text-[12px] text-zinc-700 transition hover:bg-blue-500 hover:text-white"
              >
                <Copy className="h-3.5 w-3.5 shrink-0" />
                <span>复制电子邮件地址</span>
              </button>
            )}
            {addr && displayName.toLowerCase() !== addr.toLowerCase() && (
              <button
                type="button"
                onClick={() => {
                  onCopy(formattedFull, `已复制：${formattedFull}`);
                  onToggle(null);
                }}
                className="flex w-full items-center gap-2 rounded-lg px-2.5 py-1.5 text-left text-[12px] text-zinc-700 transition hover:bg-blue-500 hover:text-white"
              >
                <Check className="h-3.5 w-3.5 shrink-0" />
                <span>复制「姓名与地址」</span>
              </button>
            )}
            {addr && onComposeTo && (
              <button
                type="button"
                onClick={() => {
                  onComposeTo(displayName, addr);
                  onToggle(null);
                }}
                className="flex w-full items-center gap-2 rounded-lg px-2.5 py-1.5 text-left text-[12px] text-zinc-700 transition hover:bg-blue-500 hover:text-white"
              >
                <PenLine className="h-3.5 w-3.5 shrink-0" />
                <span>新建邮件发给此人</span>
              </button>
            )}
            {searchLabel && onSearchContact && (
              <button
                type="button"
                title={searchLabel.title}
                onClick={() => {
                  onSearchContact(searchLabel.query);
                  onToggle(null);
                }}
                className="flex w-full min-w-0 items-center gap-2 overflow-hidden rounded-lg px-2.5 py-1.5 text-left text-[12px] text-zinc-700 transition hover:bg-blue-500 hover:text-white"
              >
                <Search className="h-3.5 w-3.5 shrink-0" />
                <span className="flex min-w-0 flex-1 items-center">
                  <span className="shrink-0">{searchLabel.prefix}</span>
                  <span className="min-w-0 truncate">{searchLabel.name}</span>
                  <span className="shrink-0">{searchLabel.suffix}</span>
                </span>
              </button>
            )}
          </div>
          </div>
        </Portal>
      )}
    </span>
  );
};

function createIframeScriptNonce(): string {
  try {
    if (typeof crypto !== 'undefined' && typeof crypto.getRandomValues === 'function') {
      const bytes = new Uint8Array(16);
      crypto.getRandomValues(bytes);
      return Array.from(bytes, (b) => b.toString(16).padStart(2, '0')).join('');
    }
  } catch {
    // 忽略受限环境异常，回退到随机串
  }
  return `n${Math.random().toString(36).slice(2)}${Date.now().toString(36)}`;
}

/** 沙箱仅放行带随机 nonce 的正文桥接脚本，默认阻止远程追踪图片。 */
function buildSafeIframeDoc(
  rawHtml: string,
  allowRemoteImages: boolean,
  typography: TypographySettings,
  hasFindHit: boolean
): string {
  // iframe 沙箱不授予 same-origin，正文脚本无法访问父页面 DOM 或应用 IPC。
  const scriptNonce = createIframeScriptNonce();
  const baseCsp = allowRemoteImages
    ? "default-src 'none'; img-src https: http: data: cid:; style-src 'unsafe-inline'; font-src data: https:;"
    : "default-src 'none'; img-src data:; style-src 'unsafe-inline';";
  const csp = `${baseCsp} script-src 'nonce-${scriptNonce}';`;

  // 基础脚本标签与事件属性清理（搭配 CSP + sandbox 双保险）
  const sanitized = sanitizeMailHtml(rawHtml);
  const readerFont = resolveReaderFontStack(typography);
  const readerLH = typography.readerLineHeight;
  // 外层 iframe 用反向 zoom 抵消 #root 的位图缩放，正文按设备像素 1:1 绘制。
  // 字号和内边距乘上界面缩放，直接栅格化到最终大小，避免再做一次位图放大。
  const uiZoom = UI_SCALE_ZOOM[typography.uiScale] ?? 1;
  const readerSize = Math.round(typography.readerFontSize * uiZoom * 10) / 10;
  const padTop = Math.round(16 * uiZoom * 10) / 10;
  const padX = Math.round(20 * uiZoom * 10) / 10;
  const padBottom = Math.round(28 * uiZoom * 10) / 10;
  const minSizeOverride = typography.enforceMinReaderFontSize
    ? `
  body, p, div, span, td, th, li, font {
    font-size: ${readerSize}px !important;
    line-height: ${readerLH} !important;
  }
  h1 { font-size: ${Math.round(readerSize * 1.45)}px !important; line-height: 1.35 !important; }
  h2 { font-size: ${Math.round(readerSize * 1.28)}px !important; line-height: 1.4 !important; }
  h3 { font-size: ${Math.round(readerSize * 1.14)}px !important; line-height: 1.45 !important; }`
    : '';

  return String.raw`<!doctype html>
<html>
<head>
<meta charset="utf-8" />
<meta http-equiv="Content-Security-Policy" content="${csp}" />
<base target="_blank" />
<style>
  html, body {
    height: auto !important;
    min-height: 0 !important;
    max-height: none !important;
    margin: 0;
    padding: ${padTop}px ${padX}px ${padBottom}px;
    font-family: ${readerFont};
    font-size: ${readerSize}px;
    line-height: ${readerLH};
    color: #18181b;
    background: #ffffff;
    word-break: break-word;
  }
  html { overflow-y: hidden !important; }
  body { display: flow-root; overflow: visible !important; }
  /* 仅在 2x 及以上高分屏启用灰度字体平滑；1x 屏保留系统默认抗锯齿与笔画加重 */
  @media (min-resolution: 2dppx) {
    html, body {
      -webkit-font-smoothing: antialiased;
      -moz-osx-font-smoothing: grayscale;
    }
  }
  img { max-width: 100%; height: auto; }
  table { max-width: 100%; }
  pre, code { white-space: pre-wrap; font-family: ${MONO_STACK}; }
  a { color: #2563eb; }
  blockquote {
    margin: 12px 0;
    padding-left: 12px;
    border-left: 2px solid #d4d4d8;
    color: #52525b;
  }${minSizeOverride}
  mark.aura-find-hit {
    background: #fef08a;
    color: #18181b;
    padding: 0 2px;
    border-radius: 3px;
  }
  mark.aura-find-active {
    background: #f59e0b;
    color: #ffffff;
    box-shadow: 0 0 0 2px rgba(245, 158, 11, 0.35);
  }
</style>
<script nonce="${scriptNonce}">
(function () {
  function post(type, payload) {
    try {
      var msg = { type: type };
      if (payload) for (var k in payload) msg[k] = payload[k];
      window.parent.postMessage(msg, '*');
    } catch (_) {}
  }
  document.addEventListener('DOMContentLoaded', function () {
    // 以打开邮件时的窗口高度换算 vh，避免 100vh 加上内边距后反复撑高 iframe。
    document.querySelectorAll('style, [style*="vh" i]').forEach(function (node) {
      var inline = node.localName !== 'style';
      var css = inline ? node.getAttribute('style') : node.textContent;
      var fixed = css.replace(/(^|[\s:,(+-])(\d+(?:\.\d+)?|\.\d+)[dls]?vh\b/gi, function (_, prefix, value) {
        return prefix + (Number(value) * ${window.innerHeight} / 100) + 'px';
      });
      if (fixed === css) return;
      if (inline) node.setAttribute('style', fixed);
      else node.textContent = fixed;
    });
    var root = document.documentElement;
    var body = document.body;
    var lastHeight = 0;
    var hit = ${hasFindHit} && document.querySelector('mark.aura-find-active');
    function reportLayout() {
      // 根节点的 scrollHeight 不会小于视口。用自然高度支持回缩，同时计入溢出定高容器的正文。
      var contentBottom = body.getBoundingClientRect().top + body.scrollHeight;
      var height = Math.ceil(Math.max(root.getBoundingClientRect().height, contentBottom));
      if (height === lastHeight) return;
      lastHeight = height;
      post('aura-mail-body-layout', {
        height: height,
        findY: hit ? hit.getBoundingClientRect().top : undefined
      });
      hit = null;
    }
    reportLayout();
    new ResizeObserver(reportLayout).observe(root);
    window.addEventListener('load', reportLayout, true);
  });
  window.addEventListener('keydown', function (e) {
    if ((e.metaKey || e.ctrlKey) && !e.shiftKey && e.key.toLowerCase() === 'f') {
      e.preventDefault();
      post('aura-mail-body-find');
    }
  });
  window.addEventListener('pointerdown', function () {
    post('aura-mail-body-pointerdown');
  }, true);
  window.addEventListener('contextmenu', function (e) {
    e.preventDefault();
    var selection = '';
    try {
      var sel = window.getSelection();
      if (sel && !sel.isCollapsed) selection = String(sel.toString() || '');
    } catch (_) {}
    post('aura-mail-body-contextmenu', {
      x: e.clientX,
      y: e.clientY,
      innerWidth: window.innerWidth,
      innerHeight: window.innerHeight,
      selection: selection
    });
  });
})();
</script>
</head>
<body>${sanitized}
</body>
</html>`;
}

/** 收到时间下方、与最下面一行地址对齐的翻译入口。译文只改阅读区，不进入顶部回复工具条。 */

function visibleTextFromHtml(raw: string): string {
  if (typeof DOMParser === 'undefined') return raw;
  const doc = new DOMParser().parseFromString(raw, 'text/html');
  doc.querySelectorAll('script,style,noscript').forEach((node) => node.remove());
  doc.body?.querySelectorAll('p,div,li,tr,h1,h2,h3,h4,h5,h6,blockquote,pre').forEach((node) => {
    node.appendChild(doc.createTextNode('\n'));
  });
  return (doc.body?.textContent || '')
    .replace(/\u00a0/g, ' ')
    .replace(/\n{3,}/g, '\n\n')
    .trim();
}
const MailTranslationControl: React.FC<{
  messageId: string;
  translation: MailTranslation | null;
  view: 'original' | 'translated';
  translating: boolean;
  onTranslate: (messageId: string, force?: boolean) => void;
  onViewChange: (view: 'original' | 'translated') => void;
}> = ({ messageId, translation, view, translating, onTranslate, onViewChange }) => {
  if (translation?.alreadySimplified) {
    return (
      <button
        type="button"
        disabled
        title="这封邮件已是简体中文，正文保持原文"
        className="inline-flex h-5 cursor-default items-center rounded-md px-1.5 text-[11.5px] font-medium whitespace-nowrap text-zinc-400"
      >
        已是简体中文
      </button>
    );
  }

  if (translation?.translatedAt) {
    const toggleClass = (active: boolean) =>
      `h-4 rounded px-1.5 text-[11px] font-medium whitespace-nowrap ${
        active ? 'bg-white text-zinc-800 shadow-2xs' : 'text-zinc-500 hover:text-zinc-800'
      }`;
    return (
      <div className="flex items-center gap-1.5 whitespace-nowrap">
        {translation.sourceLanguage ? (
          <span className="text-[11px] text-zinc-500">{translation.sourceLanguage}</span>
        ) : null}
        <div className="inline-flex h-5 items-center rounded-md bg-black/[0.04] p-px">
          <button
            type="button"
            aria-pressed={view === 'original'}
            onClick={() => onViewChange('original')}
            className={toggleClass(view === 'original')}
          >
            原文
          </button>
          <button
            type="button"
            aria-pressed={view === 'translated'}
            onClick={() => onViewChange('translated')}
            className={toggleClass(view === 'translated')}
          >
            译文
          </button>
        </div>
        <button
          type="button"
          disabled={translating}
          onClick={() => onTranslate(messageId, true)}
          className="inline-flex h-5 items-center gap-1 rounded-md px-1 text-[11.5px] font-medium whitespace-nowrap text-blue-600 transition hover:bg-blue-500/10 disabled:opacity-50"
        >
          {translating ? <Loader2 className="h-3 w-3 animate-spin" /> : null}
          <span>重新翻译</span>
        </button>
      </div>
    );
  }

  return (
    <button
      type="button"
      disabled={translating}
      title="识别语言并译为简体中文"
      onClick={() => onTranslate(messageId, false)}
      className="inline-flex h-5 items-center gap-1 rounded-md px-1.5 text-[11.5px] font-medium whitespace-nowrap text-blue-600 transition hover:bg-blue-500/10 disabled:opacity-50"
    >
      {translating ? (
        <Loader2 className="h-3 w-3 animate-spin" />
      ) : (
        <Languages className="h-3 w-3" />
      )}
      <span>翻译</span>
    </button>
  );
};

export const MailDetailPane: React.FC<MailDetailPaneProps> = ({
  selectedSummary,
  detail,
  openedDraft = null,
  onEditDraft,
  account,
  categoryPresets = [],
  categoryColorMap,
  loading,
  error,
  downloadingAttachmentId,
  disableShortcuts = false,
  showShortcutHints = false,
  onRetryFetch,
  onToggleStar,
  onUpdateCategories,
  onRespondMeeting,
  onArchiveLocal,
  onSnoozeLocal,
  onToggleRead,
  onReply,
  onForward,
  onSummarizeAI,
  aiSummarizing = false,
  translation = null,
  translationView = 'original',
  translating = false,
  onTranslate,
  onTranslationViewChange,
  onComposeTo,
  onRequestMove,
  onRequestDelete,
  onSelectThreadMessage,
  onOpenAttachment,
  onRevealAttachment,
  onSaveAttachmentAs,
  onSearchSender,
  onNotify,
}) => {
  const [typography] = useTypographySettings();
  const [remoteImages, updateRemoteImages] = useRemoteImageSettings();
  const [allowedRemoteImageMessages, allowRemoteImagesForMessage] = useAllowedRemoteImageMessages();
  const [viewMode, setViewMode] = useState<'rich' | 'plain'>('rich');
  const messageId = detail?.id || selectedSummary?.id || '';
  const allowRemoteImages =
    remoteImages.loadAll || (messageId !== '' && allowedRemoteImageMessages.has(messageId));
  const [threadExpanded, setThreadExpanded] = useState(false);
  const [openAddressKey, setOpenAddressKey] = useState<string | null>(null);
  const [recipientsExpanded, setRecipientsExpanded] = useState(false);
  const [exportingPdf, setExportingPdf] = useState(false);
  const [categoryMenuOpen, setCategoryMenuOpen] = useState(false);
  // 展开状态记录归属邮件 id，从 A 切到 B 首帧即自动恢复收起，不依赖 effect 时序
  const [aiDetailExpandedFor, setAiDetailExpandedFor] = useState<string | null>(null);
  const [attachmentsExpandedFor, setAttachmentsExpandedFor] = useState<string | null>(null);
  const [moreMenuOpen, setMoreMenuOpen] = useState(false);
  const [moreMenuActiveIndex, setMoreMenuActiveIndex] = useState(-1);
  const [detailContextMenu, setDetailContextMenu] = useState<{
    x: number;
    y: number;
    selection?: string;
  } | null>(null);
  const [attachmentMenu, setAttachmentMenu] = useState<{
    x: number;
    y: number;
    att: AttachmentMeta;
  } | null>(null);
  const moreButtonRef = useRef<HTMLButtonElement | null>(null);
  const moreMenuRef = useRef<HTMLDivElement | null>(null);
  const moreMenuItemsRef = useRef<ContextMenuItem[]>([]);
  const moreMenuActiveIndexRef = useRef(-1);
  moreMenuActiveIndexRef.current = moreMenuActiveIndex;
  const aiCardRef = useRef<HTMLDivElement | null>(null);
  const aiDetailButtonRef = useRef<HTMLButtonElement | null>(null);
  const [newCategoryName, setNewCategoryName] = useState('');
  const [savingCategories, setSavingCategories] = useState(false);
  const [meetingResponding, setMeetingResponding] = useState<'accept' | 'tentative' | 'decline' | null>(null);

  // 正文内查找（⌘F）状态（含中文输入法 IME 组合态保护）
  const [findOpen, setFindOpen] = useState(false);
  const [findQuery, setFindQuery] = useState('');
  const [findIndex, setFindIndex] = useState(0);
  const findComposingRef = useRef(false);
  const findInputRef = useRef<HTMLInputElement>(null);
  const readerRef = useRef<HTMLDivElement>(null);
  const headerRef = useRef<HTMLElement>(null);
  const plainBodyRef = useRef<HTMLDivElement>(null);
  const richIframeRef = useRef<HTMLIFrameElement | null>(null);

  useEffect(() => {
    setThreadExpanded(false);
    setOpenAddressKey(null);
    setRecipientsExpanded(false);
    setCategoryMenuOpen(false);
    setAiDetailExpandedFor(null);
    setAttachmentsExpandedFor(null);
    setMoreMenuOpen(false);
    setMoreMenuActiveIndex(-1);
    setDetailContextMenu(null);
    setAttachmentMenu(null);
    setNewCategoryName('');
    setFindOpen(false);
    setFindQuery('');
    setFindIndex(0);
  }, [selectedSummary?.id]);

  // 点击空白处或按 Escape 时自动关闭联系人地址浮层与标签浮层
  useEffect(() => {
    if (!openAddressKey && !categoryMenuOpen) return;
    const onDocClick = () => {
      setOpenAddressKey(null);
      setCategoryMenuOpen(false);
    };
    const onKey = (e: KeyboardEvent) => {
      if (e.key === 'Escape') {
        e.preventDefault();
        e.stopImmediatePropagation();
        e.stopPropagation();
        setOpenAddressKey(null);
        setCategoryMenuOpen(false);
      }
    };
    window.addEventListener('click', onDocClick);
    window.addEventListener('keydown', onKey, true);
    return () => {
      window.removeEventListener('click', onDocClick);
      window.removeEventListener('keydown', onKey, true);
    };
  }, [openAddressKey, categoryMenuOpen]);

  const openFindBar = useCallback(() => {
    if (!detail) return;
    setFindOpen(true);
    requestAnimationFrame(() => {
      findInputRef.current?.focus();
      findInputRef.current?.select();
    });
  }, [detail]);

  // 已经读到正文时，屏幕上方异步生成的摘要不应推走正在阅读的段落。
  useLayoutEffect(() => {
    const reader = readerRef.current;
    const header = headerRef.current;
    if (!reader || !header) return;
    let previousHeight = header.offsetHeight;
    const observer = new ResizeObserver(() => {
      const height = header.offsetHeight;
      // 折叠时浏览器会自动把越界的滚动位置限制在末尾，避免重复扣减。
      const atBottom = reader.scrollTop + reader.clientHeight >= reader.scrollHeight - 1;
      if (reader.scrollTop >= previousHeight && !(height < previousHeight && atBottom)) {
        reader.scrollTop += height - previousHeight;
      }
      previousHeight = height;
    });
    observer.observe(header);
    return () => observer.disconnect();
  }, [selectedSummary?.id]);

  // 沙箱内的布局和交互事件通过桥接脚本转发，只接收当前正文窗口的消息。
  useLayoutEffect(() => {
    const onMessage = (e: MessageEvent) => {
      const frame = richIframeRef.current;
      if (!frame || e.source !== frame.contentWindow) return;
      const data = e.data as
        | {
            type?: string;
            height?: number;
            findY?: number;
            x?: number;
            y?: number;
            innerWidth?: number;
            innerHeight?: number;
            selection?: string;
          }
        | null
        | undefined;
      if (!data) return;
      if (data.type === 'aura-mail-body-layout') {
        const reader = readerRef.current;
        const { height, findY } = data;
        if (!reader || typeof height !== 'number' || !Number.isFinite(height) || height <= 0) return;
        // 反向 zoom 后 iframe 内外都是视口像素，只有外层滚动量需要换回界面坐标。
        frame.style.height = `${height}px`;
        if (typeof findY === 'number' && Number.isFinite(findY)) {
          const viewport = reader.getBoundingClientRect();
          const hitY = frame.getBoundingClientRect().top + findY;
          reader.scrollTop += (hitY - viewport.top - viewport.height / 2) / getUiZoom();
        }
        return;
      }
      if (data.type === 'aura-mail-body-find') {
        if (!disableShortcuts) openFindBar();
        return;
      }
      if (data.type === 'aura-mail-body-pointerdown') {
        closeAllFloatingLayers();
        setOpenAddressKey(null);
        setCategoryMenuOpen(false);
        setDetailContextMenu(null);
        setAttachmentMenu(null);
        return;
      }
      if (data.type !== 'aura-mail-body-contextmenu') return;
      const rect = frame.getBoundingClientRect();
      // iframe 反向 zoom 之后，内部 CSS 像素和视口像素不再等于界面缩放系数。
      // 用 iframe 自己的视口对 getBoundingClientRect 的比例折算，再交给 ContextMenu 除掉 #root zoom。
      const localX = typeof data.x === 'number' && Number.isFinite(data.x) ? data.x : 0;
      const localY = typeof data.y === 'number' && Number.isFinite(data.y) ? data.y : 0;
      const innerWidth =
        typeof data.innerWidth === 'number' && data.innerWidth > 0 ? data.innerWidth : rect.width;
      const innerHeight =
        typeof data.innerHeight === 'number' && data.innerHeight > 0 ? data.innerHeight : rect.height;
      closeAllFloatingLayers();
      setOpenAddressKey(null);
      setCategoryMenuOpen(false);
      setAttachmentMenu(null);
      setDetailContextMenu({
        x: rect.left + localX * (rect.width / innerWidth),
        y: rect.top + localY * (rect.height / innerHeight),
        selection: typeof data.selection === 'string' ? data.selection : '',
      });
    };
    window.addEventListener('message', onMessage);
    return () => window.removeEventListener('message', onMessage);
  }, [disableShortcuts, openFindBar]);

  // 统一关闭浮层事件（iframe 内点击/右键等）：关闭阅读区内所有 popover / 菜单
  useEffect(() => {
    const closeFloating = () => {
      setOpenAddressKey(null);
      setCategoryMenuOpen(false);
      setMoreMenuOpen(false);
      setMoreMenuActiveIndex(-1);
      setDetailContextMenu(null);
      setAttachmentMenu(null);
    };
    window.addEventListener(CLOSE_FLOATING_EVENT, closeFloating);
    return () => window.removeEventListener(CLOSE_FLOATING_EVENT, closeFloating);
  }, []);

  // 分类标签浮层与「⋯ 更多」菜单共用 Portal + 固定定位锚点，兼容 --aura-ui-zoom 与窄窗口钳制
  const categoryMenuStyle = useAnchoredLayerStyle(categoryMenuOpen, moreButtonRef, {
    width: 240,
    offset: 6,
    maxHeight: 380,
    align: 'end',
  });
  const moreMenuStyle = useAnchoredLayerStyle(moreMenuOpen, moreButtonRef, {
    width: 220,
    offset: 6,
    maxHeight: 420,
    align: 'end',
  });
  const moreMenuPositioned = moreMenuStyle !== null;

  // 浮层定位样式就绪后再把焦点交给菜单容器（键盘 ↑/↓/Enter/Esc 由下方捕获监听处理）
  useEffect(() => {
    if (moreMenuOpen && moreMenuPositioned) {
      moreMenuRef.current?.focus({ preventScroll: true });
    }
  }, [moreMenuOpen, moreMenuPositioned]);

  const activateMoreMenuItem = useCallback((item: ContextMenuItem) => {
    if (item.separator || item.disabled) return;
    setMoreMenuOpen(false);
    setMoreMenuActiveIndex(-1);
    void item.onSelect?.();
    // 仅在执行本地动作且焦点未被新弹层接管时把焦点还给「⋯ 更多」按钮
    if (item.id !== 'more-categories' && item.id !== 'more-move' && item.id !== 'more-delete') {
      requestAnimationFrame(() => {
        if (document.activeElement === document.body) {
          moreButtonRef.current?.focus({ preventScroll: true });
        }
      });
    }
  }, []);

  // 「⋯ 更多」菜单：↑/↓ 移动高亮、Enter/Space 执行、Esc/点击外部关闭并归还焦点；
  // 捕获阶段拦截单键快捷键，避免菜单打开时误触 J/K/E/L/S 等全局操作。
  useEffect(() => {
    if (!moreMenuOpen) return;
    const onPointerDown = (e: PointerEvent) => {
      const target = e.target as Node | null;
      if (!target) return;
      if (moreMenuRef.current?.contains(target) || moreButtonRef.current?.contains(target)) return;
      setMoreMenuOpen(false);
      setMoreMenuActiveIndex(-1);
      requestAnimationFrame(() => {
        if (document.activeElement === document.body || !document.activeElement) {
          moreButtonRef.current?.focus({ preventScroll: true });
        }
      });
    };
    const onKeyDown = (e: KeyboardEvent) => {
      if ((e.metaKey || e.ctrlKey || e.altKey) && e.key !== 'Escape') return;
      if (e.key === 'Tab') {
        setMoreMenuOpen(false);
        setMoreMenuActiveIndex(-1);
        return;
      }
      const handledKey =
        e.key === 'Escape' ||
        e.key === 'ArrowDown' ||
        e.key === 'ArrowUp' ||
        e.key === 'Enter' ||
        e.key === ' ';
      if (handledKey) {
        e.preventDefault();
        e.stopImmediatePropagation();
        if (e.key === 'Escape') {
          setMoreMenuOpen(false);
          setMoreMenuActiveIndex(-1);
          requestAnimationFrame(() => moreButtonRef.current?.focus({ preventScroll: true }));
          return;
        }
        const list = moreMenuItemsRef.current;
        if (e.key === 'ArrowDown' || e.key === 'ArrowUp') {
          if (list.length === 0) return;
          setMoreMenuActiveIndex((prev) => {
            const step = e.key === 'ArrowDown' ? 1 : -1;
            let next = prev < 0 && step < 0 ? list.length : prev;
            for (let i = 0; i < list.length; i++) {
              next = (next + step + list.length) % list.length;
              const candidate = list[next];
              if (candidate && !candidate.separator && !candidate.disabled) return next;
            }
            return prev;
          });
          return;
        }
        const currentItem = list[moreMenuActiveIndexRef.current];
        if (currentItem && !currentItem.separator && !currentItem.disabled) {
          activateMoreMenuItem(currentItem);
        }
        return;
      }
      if (!e.metaKey && !e.ctrlKey && !e.altKey) {
        e.stopImmediatePropagation();
      }
    };
    const onScroll = (e: Event) => {
      const target = e.target as Node | null;
      if (target && moreMenuRef.current?.contains(target)) return;
      setMoreMenuOpen(false);
      setMoreMenuActiveIndex(-1);
    };
    const close = () => {
      setMoreMenuOpen(false);
      setMoreMenuActiveIndex(-1);
    };
    window.addEventListener('pointerdown', onPointerDown, true);
    window.addEventListener('keydown', onKeyDown, true);
    window.addEventListener('scroll', onScroll, true);
    window.addEventListener('resize', close);
    window.addEventListener('blur', close);
    window.addEventListener(CLOSE_FLOATING_EVENT, close);
    return () => {
      window.removeEventListener('pointerdown', onPointerDown, true);
      window.removeEventListener('keydown', onKeyDown, true);
      window.removeEventListener('scroll', onScroll, true);
      window.removeEventListener('resize', close);
      window.removeEventListener('blur', close);
      window.removeEventListener(CLOSE_FLOATING_EVENT, close);
    };
  }, [moreMenuOpen, activateMoreMenuItem]);

  const handleCopyAddress = useCallback(
    (text: string, toastMsg: string) => {
      void copyTextToClipboard(text).then((ok) => {
        if (ok) {
          onNotify?.(toastMsg);
        } else {
          onNotify?.('复制失败，请手动选中复制');
        }
      });
    },
    [onNotify]
  );

  useEffect(() => {
    setFindIndex(0);
  }, [findQuery, viewMode]);

  const handlePrint = useCallback(() => {
    if (!detail) return;
    if (isDesktopRuntime()) {
      const html = buildPrintableMailHtml(detail, allowRemoteImages, typography);
      void mailClient.printMailHTML(detail.subject || '邮件打印', html).catch((err) => {
        onNotify?.(err instanceof Error ? err.message : '唤起系统打印面板失败');
      });
      return;
    }
    printMailDetail(detail, allowRemoteImages);
  }, [detail, allowRemoteImages, onNotify, typography]);

  const handleExportPDF = useCallback(async () => {
    if (!detail || exportingPdf) return;
    if (!isDesktopRuntime()) {
      printMailDetail(detail, allowRemoteImages);
      return;
    }
    setExportingPdf(true);
    try {
      const html = buildPrintableMailHtml(detail, allowRemoteImages);
      const savedPath = await mailClient.exportMailPDF(detail.subject || 'mail', html);
      if (savedPath) {
        onNotify?.(`PDF 已导出至 ${savedPath}`);
      }
    } catch (err) {
      onNotify?.(err instanceof Error ? err.message : '导出 PDF 失败');
    } finally {
      setExportingPdf(false);
    }
  }, [detail, allowRemoteImages, exportingPdf, onNotify]);

  // 监听阅读器快捷键：⌘F 正文内查找，⌘P 打印 / 导出 PDF
  useEffect(() => {
    if (!detail || disableShortcuts) return;
    const onKeyDown = (e: KeyboardEvent) => {
      if ((e.metaKey || e.ctrlKey) && !e.shiftKey && e.key.toLowerCase() === 'f') {
        e.preventDefault();
        openFindBar();
      } else if ((e.metaKey || e.ctrlKey) && !e.shiftKey && e.key.toLowerCase() === 'p') {
        e.preventDefault();
        handlePrint();
      } else if (e.key === 'Escape' && findOpen) {
        e.preventDefault();
        e.stopImmediatePropagation();
        e.stopPropagation();
        setFindOpen(false);
        setFindQuery('');
      }
    };
    window.addEventListener('keydown', onKeyDown, true);
    return () => window.removeEventListener('keydown', onKeyDown, true);
  }, [detail, disableShortcuts, findOpen, openFindBar, handlePrint]);

  const visibleAttachments = useMemo(
    () => (detail?.attachments ?? []).filter((a) => !a.isInline),
    [detail?.attachments]
  );

  const hasRemoteImages = useMemo(() => {
    if (!detail?.bodyHtml) return false;
    return /<img[^>]+src=["']https?:\/\//i.test(detail.bodyHtml);
  }, [detail?.bodyHtml]);

  const openMessageId = selectedSummary?.id || '';
  const translationForMessage =
    translation && openMessageId && translation.messageId === openMessageId ? translation : null;
  const showingTranslation = Boolean(
    translationForMessage &&
      !translationForMessage.alreadySimplified &&
      translationView === 'translated'
  );
  // 富文本译文仍走原来的 iframe，只换可见文字，不把 HTML 拆成纯文本。
  const translatedRichHtml =
    showingTranslation && detail?.bodyType === 'html' && detail.bodyHtml && translationForMessage?.body
      ? translationForMessage.body
      : '';
  const isRichView = Boolean(
    detail?.bodyType === 'html' && viewMode === 'rich' && (translatedRichHtml || detail.bodyHtml)
  );
  const activeFindQuery = findOpen ? findQuery.trim() : '';

  const richFindResult = useMemo(() => {
    const richHtml = translatedRichHtml || detail?.bodyHtml || '';
    if (!isRichView || !richHtml) return { html: '', count: 0 };
    const sanitized = sanitizeMailHtml(richHtml);
    if (!activeFindQuery) return { html: sanitized, count: 0 };
    return highlightHtmlForFind(sanitized, activeFindQuery, findIndex);
  }, [isRichView, translatedRichHtml, detail?.bodyHtml, activeFindQuery, findIndex]);

  const plainTextContent = useMemo(() => {
    if (showingTranslation && translationForMessage?.body) {
      if (detail?.bodyType === 'html' && translatedRichHtml) return visibleTextFromHtml(translatedRichHtml);
      return translationForMessage.body;
    }
    return detail?.bodyText || detail?.bodyPreview || '（此邮件无正文内容）';
  }, [
    showingTranslation,
    translationForMessage?.body,
    translatedRichHtml,
    detail?.bodyType,
    detail?.bodyText,
    detail?.bodyPreview,
  ]);

  const plainParts = useMemo(() => {
    if (isRichView || !activeFindQuery) return { parts: [plainTextContent], count: 0 };
    const lowerText = plainTextContent.toLowerCase();
    const lowerQ = activeFindQuery.toLowerCase();
    const parts: string[] = [];
    let cursor = 0;
    let count = 0;
    let idx = lowerText.indexOf(lowerQ, cursor);
    while (idx !== -1) {
      if (idx > cursor) parts.push(plainTextContent.slice(cursor, idx));
      parts.push(plainTextContent.slice(idx, idx + activeFindQuery.length));
      count += 1;
      cursor = idx + activeFindQuery.length;
      idx = lowerText.indexOf(lowerQ, cursor);
    }
    if (cursor < plainTextContent.length) parts.push(plainTextContent.slice(cursor));
    return { parts, count };
  }, [isRichView, plainTextContent, activeFindQuery]);

  const totalFindCount = isRichView ? richFindResult.count : plainParts.count;
  const normalizedFindIndex =
    totalFindCount > 0 ? ((findIndex % totalFindCount) + totalFindCount) % totalFindCount : 0;

  const iframeSrcDoc = useMemo(() => {
    if (!isRichView || !richFindResult.html) return '';
    return buildSafeIframeDoc(richFindResult.html, allowRemoteImages, typography, richFindResult.count > 0);
  }, [isRichView, richFindResult, allowRemoteImages, typography]);

  // 纯文本模式自动平滑滚动到当前高亮命中项
  useEffect(() => {
    if (isRichView || !activeFindQuery || totalFindCount === 0) return;
    const container = plainBodyRef.current;
    if (!container) return;
    const target = container.querySelector<HTMLElement>(
      `mark[data-find-idx="${normalizedFindIndex}"]`
    );
    target?.scrollIntoView({ block: 'center', behavior: 'smooth' });
  }, [isRichView, activeFindQuery, totalFindCount, normalizedFindIndex]);

  const stepFind = (delta: number) => {
    if (totalFindCount === 0) return;
    setFindIndex((prev) => (prev + delta + totalFindCount) % totalFindCount);
  };

  const detailContactEmails = useMemo(() => {
    const src = detail ?? selectedSummary;
    if (!src) return [];
    const list: string[] = [];
    if (src.senderEmail) list.push(src.senderEmail);
    for (const r of (src.to || []).slice(0, 6)) {
      if (r.email) list.push(r.email);
    }
    for (const r of (src.cc || []).slice(0, 4)) {
      if (r.email) list.push(r.email);
    }
    return list;
  }, [detail, selectedSummary]);

  const contactProfiles = useContactProfiles(
    selectedSummary?.accountId || account?.id || 'all',
    detailContactEmails
  );

  if (!selectedSummary) {
    if (openedDraft) {
      return (
        <div className="flex h-full flex-col bg-white/70">
          <div className="native-titlebar-height app-drag-region shrink-0 border-b border-black/[0.04]" />
          <div className="flex min-h-0 flex-1 flex-col px-8 py-6">
            <div className="mb-4 flex items-start justify-between gap-3">
              <div className="min-w-0">
                <p className="text-[11px] font-medium text-blue-600">草稿</p>
                <h2 className="mt-1 truncate text-[18px] font-semibold text-zinc-900">
                  {openedDraft.subject || '（无主题草稿）'}
                </h2>
                <p className="mt-1 truncate text-[12.5px] text-zinc-500">
                  收件人：{openedDraft.to || '未填写'}
                </p>
              </div>
              {onEditDraft && (
                <button
                  type="button"
                  onClick={() => onEditDraft(openedDraft)}
                  className="inline-flex shrink-0 items-center gap-1.5 rounded-xl bg-zinc-900 px-3 py-1.5 text-[12.5px] font-medium text-white transition hover:bg-zinc-800"
                >
                  <PenLine className="h-3.5 w-3.5" />
                  <span>继续编辑</span>
                </button>
              )}
            </div>
            <div className="min-h-0 flex-1 overflow-y-auto whitespace-pre-wrap text-[13.5px] leading-relaxed text-zinc-800">
              {openedDraft.body || '（空白正文）'}
            </div>
          </div>
        </div>
      );
    }
    return (
      <div className="flex h-full flex-col bg-white/70">
        <div className="native-titlebar-height app-drag-region shrink-0 border-b border-black/[0.04]" />
        <div className="flex flex-1 flex-col items-center justify-center p-8 text-center">
          <div className="mb-3 flex h-12 w-12 items-center justify-center rounded-2xl bg-black/[0.04] text-zinc-400">
            <Mail className="h-5 w-5" />
          </div>
          <p className="text-[13.5px] font-medium text-zinc-700">选择一封邮件开始阅读</p>
          <p className="mt-1 max-w-[320px] text-[12px] text-zinc-400">
            点击左侧邮件即可阅读正文（支持按需缓存）；使用 J / K 上下切换，⌘K 快速搜索邮件。
          </p>
        </div>
      </div>
    );
  }

  const current = detail ?? selectedSummary;

  // 只读保护模式或暂停账号下禁用服务器写操作（仍保留复制、打印、本地归档/稍后/星标等只读/本地操作）
  const accountServerWriteBlocked = !account || account.readOnlyMode || account.paused;

  // 阅读区/正文右键菜单：输入框、可编辑区或已选中文字时不拦截，让原生复制/编辑菜单生效
  const handleDetailContextMenu = (e: React.MouseEvent<HTMLDivElement>) => {
    const target = e.target as HTMLElement | null;
    if (target?.closest('input, textarea, select, [contenteditable="true"]')) return;
    const selection = window.getSelection();
    if (selection && !selection.isCollapsed && selection.toString().trim().length > 0) return;
    e.preventDefault();
    e.stopPropagation();
    closeAllFloatingLayers();
    setDetailContextMenu({ x: e.clientX, y: e.clientY });
  };

  const selectedBodyText = (detailContextMenu?.selection || '').trim();
  const detailContextItems: ContextMenuItem[] = [
    ...(selectedBodyText
      ? ([
          {
            id: 'copy-selection',
            label: '复制选中文字',
            icon: <Copy className="h-3.5 w-3.5" />,
            onSelect: () =>
              handleCopyAddress(detailContextMenu?.selection || '', '已复制选中文字'),
          },
          { id: 'detail-selection-sep', separator: true },
        ] as ContextMenuItem[])
      : []),
    {
      id: 'copy-link',
      label: '复制邮件链接',
      icon: <Copy className="h-3.5 w-3.5" />,
      onSelect: () => handleCopyAddress(`aura://mail/${current.id}`, '已复制邮件链接'),
    },
    {
      id: 'toggle-read',
      label: current.isRead ? '标为未读' : '标为已读',
      icon: current.isRead ? (
        <MailOpen className="h-3.5 w-3.5" />
      ) : (
        <Mail className="h-3.5 w-3.5" />
      ),
      disabled: accountServerWriteBlocked,
      onSelect: () => onToggleRead(current.id, !current.isRead),
    },
    {
      id: 'move',
      label: '移动到文件夹…',
      icon: <FolderInput className="h-3.5 w-3.5" />,
      disabled: accountServerWriteBlocked,
      onSelect: () => onRequestMove(current),
    },
    {
      id: 'search-sender',
      label: '搜索该发件人',
      icon: <Search className="h-3.5 w-3.5" />,
      disabled: !current.senderEmail || !onSearchSender,
      onSelect: () => {
        if (current.senderEmail) onSearchSender?.(current.senderEmail);
      },
    },
    { id: 'detail-sep', separator: true },
    {
      id: 'print',
      label: '打印…',
      icon: <Printer className="h-3.5 w-3.5" />,
      shortcut: '⌘P',
      disabled: !detail,
      onSelect: handlePrint,
    },
  ];

  // P1-2 顶部操作栏收口：「⋯ 更多」菜单保留全部低频操作与权限规则
  const moreMenuItems: ContextMenuItem[] = [];
  moreMenuItems.push(
    {
      id: 'more-toggle-read',
      label: current.isRead ? '标为未读' : '标为已读',
      icon: current.isRead ? (
        <MailOpen className="h-3.5 w-3.5" />
      ) : (
        <Mail className="h-3.5 w-3.5" />
      ),
      disabled: accountServerWriteBlocked,
      onSelect: () => onToggleRead(current.id, !current.isRead),
    },
    {
      id: 'more-toggle-star',
      label: current.localStarred ? '取消星标' : '加星标',
      icon: (
        <Star
          className={`h-3.5 w-3.5 ${current.localStarred ? 'fill-amber-400 text-amber-400' : ''}`}
        />
      ),
      shortcut: 'S',
      onSelect: () => onToggleStar(current.id),
    }
  );
  if (onUpdateCategories) {
    moreMenuItems.push({
      id: 'more-categories',
      label: '管理分类标签…',
      icon: <Tag className="h-3.5 w-3.5" />,
      disabled: accountServerWriteBlocked,
      onSelect: () => {
        closeAllFloatingLayers();
        setMoreMenuOpen(false);
        setMoreMenuActiveIndex(-1);
        setCategoryMenuOpen(true);
      },
    });
  }
  moreMenuItems.push(
    {
      id: 'more-snooze',
      label: '稍后处理',
      icon: <Clock className="h-3.5 w-3.5" />,
      shortcut: 'L',
      onSelect: () => onSnoozeLocal(current.id),
    },
    {
      id: 'more-archive',
      label: current.localArchived ? '取消本地归档' : '归档（仅本地）',
      icon: <Archive className="h-3.5 w-3.5 text-emerald-600" />,
      shortcut: 'E',
      onSelect: () => onArchiveLocal(current.id, !current.localArchived),
    },
    { id: 'more-sep-1', separator: true },
    {
      id: 'more-move',
      label: '移动到文件夹…',
      icon: <FolderInput className="h-3.5 w-3.5" />,
      disabled: accountServerWriteBlocked,
      onSelect: () => onRequestMove(current),
    }
  );
  if (detail?.bodyType === 'html') {
    moreMenuItems.push({
      id: 'more-view-mode',
      label: viewMode === 'rich' ? '切换为纯文本视图' : '切换为富文本视图',
      icon: <Code2 className="h-3.5 w-3.5" />,
      onSelect: () => setViewMode((m) => (m === 'rich' ? 'plain' : 'rich')),
    });
  } else if (!detail) {
    moreMenuItems.push({
      id: 'more-view-mode',
      label: '切换纯文本 / 富文本视图',
      icon: <Code2 className="h-3.5 w-3.5" />,
      disabled: true,
    });
  }
  moreMenuItems.push(
    {
      id: 'more-print',
      label: '打印…',
      icon: <Printer className="h-3.5 w-3.5" />,
      shortcut: '⌘P',
      disabled: !detail,
      onSelect: handlePrint,
    },
    {
      id: 'more-export-pdf',
      label: exportingPdf ? '正在导出 PDF…' : '导出为 A4 PDF…',
      icon: exportingPdf ? (
        <Loader2 className="h-3.5 w-3.5 animate-spin" />
      ) : (
        <FileDown className="h-3.5 w-3.5" />
      ),
      disabled: !detail || exportingPdf,
      onSelect: () => void handleExportPDF(),
    },
    {
      id: 'more-copy-mcp-ref',
      label: '复制 MCP 引用',
      icon: <Copy className="h-3.5 w-3.5" />,
      onSelect: () =>
        handleCopyAddress(
          `aura://mail/${current.id}`,
          `已复制 MCP 引用：aura://mail/${current.id}`
        ),
    },
    { id: 'more-sep-2', separator: true },
    {
      id: 'more-delete',
      label: '删除（移入「已删除邮件」）…',
      icon: <Trash2 className="h-3.5 w-3.5" />,
      danger: true,
      disabled: accountServerWriteBlocked,
      onSelect: () => onRequestDelete(current),
    }
  );
  moreMenuItemsRef.current = moreMenuItems;

  const toolbar = (
    <>
      {/* 顶部原生拖拽标题栏 + 阅读操作工具条（主栏只留高频主路径，低频操作收进「⋯ 更多」） */}
      <div className="native-titlebar-height app-drag-region flex shrink-0 items-center justify-between gap-2 border-b border-black/[0.05] px-4">
        <div className="app-no-drag flex min-w-0 items-center gap-1">
          {detail && (
            <>
              <button
                type="button"
                onClick={() => onReply(detail, false)}
                title="回复发件人"
                className="relative inline-flex h-7 shrink-0 items-center gap-1 rounded-lg border border-black/[0.07] bg-white px-2.5 text-[12px] font-medium whitespace-nowrap text-zinc-700 transition hover:bg-zinc-50"
              >
                <Reply className="h-3.5 w-3.5" />
                <span>回复</span>
                <ShortcutHint keys="R" visible={showShortcutHints} placement="bottom-corner" />
              </button>
              <button
                type="button"
                onClick={() => onReply(detail, true)}
                title="回复全部收件人与抄送"
                className="inline-flex h-7 shrink-0 items-center gap-1 rounded-lg border border-black/[0.07] bg-white px-2.5 text-[12px] font-medium whitespace-nowrap text-zinc-700 transition hover:bg-zinc-50"
              >
                <ReplyAll className="h-3.5 w-3.5" />
                <span>回复全部</span>
              </button>
              <button
                type="button"
                onClick={() => onForward(detail)}
                title="转发邮件（保留原正文与原附件）"
                className="relative inline-flex h-7 shrink-0 items-center gap-1 rounded-lg border border-black/[0.07] bg-white px-2.5 text-[12px] font-medium whitespace-nowrap text-zinc-700 transition hover:bg-zinc-50"
              >
                <Forward className="h-3.5 w-3.5" />
                <span>转发</span>
                <ShortcutHint keys="F" visible={showShortcutHints} placement="bottom-corner" />
              </button>
              {onSummarizeAI && (
                <button
                  type="button"
                  disabled={aiSummarizing}
                  onClick={() => void onSummarizeAI(detail.id, Boolean(current.ai?.oneLineAsk))}
                  title={
                    current.ai?.oneLineAsk
                      ? '重新调用 DeepSeek 生成 AI 摘要与快捷回复草稿'
                      : '调用 DeepSeek 生成一句话诉求、要点摘要与快捷意图草稿'
                  }
                  className={`inline-flex h-7 shrink-0 items-center gap-1 rounded-lg border px-2.5 text-[12px] font-medium whitespace-nowrap transition disabled:opacity-50 ${
                    current.ai?.oneLineAsk
                      ? 'border-indigo-500/25 bg-indigo-50/80 text-indigo-700 hover:bg-indigo-100/70'
                      : 'border-black/[0.07] bg-white text-zinc-700 hover:border-indigo-500/25 hover:bg-indigo-50/60 hover:text-indigo-700'
                  }`}
                >
                  {aiSummarizing ? (
                    <Loader2 className="h-3.5 w-3.5 animate-spin text-indigo-600" />
                  ) : (
                    <Sparkles className="h-3.5 w-3.5 text-indigo-500" />
                  )}
                  <span>{current.ai?.oneLineAsk ? '更新摘要' : 'AI 摘要'}</span>
                </button>
              )}
            </>
          )}
        </div>

        <div className="app-no-drag flex shrink-0 items-center gap-1.5">
          {detail && (
            <span
              title={detail.fetchedFromRemote ? '刚按需拉取并缓存' : '本地已缓存'}
              className="inline-flex shrink-0 items-center gap-1 rounded-full bg-black/[0.04] px-2 py-0.5 text-[10.5px] whitespace-nowrap text-zinc-500"
            >
              {detail.fetchedFromRemote ? (
                <>
                  <CloudDownload className="h-3 w-3 text-blue-500" />
                  <span className="hidden min-[680px]:inline">刚按需拉取并缓存</span>
                </>
              ) : (
                <>
                  <HardDrive className="h-3 w-3 text-emerald-600" />
                  <span className="hidden min-[680px]:inline">本地已缓存</span>
                </>
              )}
            </span>
          )}
          {detail && (
            <button
              type="button"
              onClick={() => (findOpen ? (setFindOpen(false), setFindQuery('')) : openFindBar())}
              title="正文内查找"
              className={`relative flex h-7 w-7 items-center justify-center rounded-lg transition ${
                findOpen
                  ? 'bg-blue-500/12 text-blue-600'
                  : 'text-zinc-500 hover:bg-black/[0.05] hover:text-zinc-900'
              }`}
            >
              <Search className="h-3.5 w-3.5" />
              <ShortcutHint keys="⌘F" visible={showShortcutHints} placement="bottom-corner" />
            </button>
          )}
          <button
            ref={moreButtonRef}
            type="button"
            onClick={() => {
              setMoreMenuActiveIndex(-1);
              if (moreMenuOpen) {
                setMoreMenuOpen(false);
                return;
              }
              closeAllFloatingLayers();
              setCategoryMenuOpen(false);
              setOpenAddressKey(null);
              setMoreMenuOpen(true);
            }}
            title="更多操作"
            aria-label="更多操作"
            aria-haspopup="menu"
            aria-expanded={moreMenuOpen}
            aria-controls={moreMenuOpen ? 'detail-more-menu' : undefined}
            className={`inline-flex h-7 w-7 items-center justify-center rounded-lg transition ${
              moreMenuOpen
                ? 'bg-black/[0.06] text-zinc-900'
                : 'text-zinc-500 hover:bg-black/[0.05] hover:text-zinc-900'
            }`}
          >
            <MoreHorizontal className="h-4 w-4" />
          </button>
        </div>
      </div>

      {/* 分类标签浮层（从「⋯ 更多」进入，Portal + useAnchoredLayerStyle 固定定位） */}
      {onUpdateCategories && categoryMenuOpen && categoryMenuStyle && (
        <Portal>
          <div
            onClick={(e) => e.stopPropagation()}
            style={categoryMenuStyle}
            role="dialog"
            aria-label="管理分类标签"
            className="overflow-y-auto rounded-xl border border-black/[0.09] bg-white/96 p-2.5 shadow-[0_14px_36px_rgba(15,23,42,0.16)] backdrop-blur-xl"
          >
            <div className="mb-1.5 flex items-center justify-between text-[11px] font-semibold text-zinc-500">
              <span>Exchange 分类标签</span>
              {savingCategories && <Loader2 className="h-3 w-3 animate-spin text-blue-500" />}
            </div>
            <div className="max-h-44 space-y-0.5 overflow-y-auto">
              {(() => {
                const currentCats = current.categories || [];
                const allNames = Array.from(
                  new Set([
                    ...categoryPresets.map((p) => p.name),
                    ...currentCats,
                    '红色类别',
                    '橙色类别',
                    '黄色类别',
                    '绿色类别',
                    '蓝色类别',
                    '紫色类别',
                  ])
                );
                return allNames.map((name) => {
                  const checked = currentCats.includes(name);
                  const st = getCategoryChipStyle(name, categoryColorMap);
                  return (
                    <button
                      key={name}
                      type="button"
                      disabled={savingCategories || accountServerWriteBlocked}
                      onClick={async () => {
                        const next = checked
                          ? currentCats.filter((c) => c !== name)
                          : [...currentCats, name];
                        setSavingCategories(true);
                        try {
                          await onUpdateCategories(current.id, next);
                        } finally {
                          setSavingCategories(false);
                        }
                      }}
                      className="flex w-full items-center justify-between rounded-lg px-2 py-1.5 text-left text-[12px] text-zinc-700 transition hover:bg-black/[0.045] disabled:cursor-not-allowed disabled:opacity-45"
                    >
                      <span className="flex min-w-0 items-center gap-2">
                        <span className={`h-2 w-2 shrink-0 rounded-full ${st.dot}`} />
                        <span className="truncate">{name}</span>
                      </span>
                      {checked && <Check className="h-3.5 w-3.5 shrink-0 text-blue-600" />}
                    </button>
                  );
                });
              })()}
            </div>
            <form
              onSubmit={async (e) => {
                e.preventDefault();
                const trimmed = newCategoryName.trim();
                if (!trimmed || savingCategories || accountServerWriteBlocked) return;
                const currentCats = current.categories || [];
                if (currentCats.includes(trimmed)) {
                  setNewCategoryName('');
                  return;
                }
                setSavingCategories(true);
                try {
                  await onUpdateCategories(current.id, [...currentCats, trimmed]);
                  setNewCategoryName('');
                } finally {
                  setSavingCategories(false);
                }
              }}
              className="mt-2 flex items-center gap-1 border-t border-black/[0.06] pt-2"
            >
              <input
                type="text"
                value={newCategoryName}
                disabled={accountServerWriteBlocked}
                onChange={(e) => setNewCategoryName(e.target.value)}
                placeholder="新建自定义标签…"
                className="min-w-0 flex-1 rounded-lg border border-black/[0.08] bg-zinc-50 px-2 py-1 text-[11.5px] text-zinc-800 outline-none focus:border-blue-500/40 focus:bg-white disabled:opacity-45"
              />
              <button
                type="submit"
                disabled={!newCategoryName.trim() || savingCategories || accountServerWriteBlocked}
                className="flex h-6 w-6 shrink-0 items-center justify-center rounded-lg bg-blue-600 text-white transition hover:bg-blue-700 disabled:opacity-40"
              >
                <Plus className="h-3.5 w-3.5" />
              </button>
            </form>
          </div>
        </Portal>
      )}

      {/* P1-2 「⋯ 更多」下拉菜单（Portal + Z_LAYER.dropdown + useAnchoredLayerStyle） */}
      {moreMenuOpen && moreMenuStyle && (
        <Portal>
          <div
            ref={moreMenuRef}
            id="detail-more-menu"
            role="menu"
            aria-label="更多操作"
            tabIndex={-1}
            style={moreMenuStyle}
            onClick={(e) => e.stopPropagation()}
            onContextMenu={(e) => {
              e.preventDefault();
              e.stopPropagation();
            }}
            className="glass-capsule overflow-y-auto rounded-xl border border-black/[0.08] p-1 text-[12.5px] text-zinc-800 shadow-lg outline-none"
          >
            {moreMenuItems.map((item, idx) =>
              item.separator ? (
                <div
                  key={item.id}
                  role="separator"
                  className="my-1 border-t border-black/[0.06]"
                />
              ) : (
                <button
                  key={item.id}
                  type="button"
                  role="menuitem"
                  disabled={item.disabled}
                  onMouseEnter={() => {
                    if (!item.disabled) setMoreMenuActiveIndex(idx);
                  }}
                  onClick={() => activateMoreMenuItem(item)}
                  className={`flex w-full items-center gap-2 rounded-lg px-2.5 py-1.5 text-left transition ${
                    item.disabled
                      ? 'cursor-default text-zinc-400 opacity-50'
                      : item.danger
                        ? moreMenuActiveIndex === idx
                          ? 'bg-rose-50 text-rose-700'
                          : 'text-rose-600 hover:bg-rose-50'
                        : moreMenuActiveIndex === idx
                          ? 'bg-black/[0.06]'
                          : 'hover:bg-black/[0.05]'
                  }`}
                >
                  <span
                    className={`flex h-3.5 w-3.5 shrink-0 items-center justify-center ${
                      item.danger ? '' : 'text-zinc-500'
                    }`}
                  >
                    {item.icon}
                  </span>
                  <span className="min-w-0 flex-1 truncate">{item.label}</span>
                  {item.shortcut && (
                    <span className="shrink-0 text-[10.5px] font-normal tabular-nums text-zinc-400">
                      {item.shortcut}
                    </span>
                  )}
                </button>
              )
            )}
          </div>
        </Portal>
      )}
    </>
  );

  const messageInfo = (
    <>
      {/* 邮件头部信息 */}
      <header ref={headerRef} className="shrink-0 border-b border-black/[0.05] px-6 py-4">
        <div className="flex items-start justify-between gap-4">
          <div className="min-w-0 flex-1">
            <div className="flex flex-wrap items-center gap-2">
              {current.importance === 'high' && (
                <span className="inline-flex shrink-0 items-center gap-0.5 rounded-full bg-rose-500/12 px-2 py-0.5 text-[10.5px] font-semibold text-rose-600">
                  ! 重要
                </span>
              )}
              {current.localStarred && (
                <span
                  title="已加星标"
                  aria-label="已加星标"
                  className="inline-flex shrink-0 items-center justify-center text-amber-500"
                >
                  <Star className="h-3.5 w-3.5 fill-amber-400 text-amber-400" />
                </span>
              )}
              <h2 className="text-[17px] leading-snug font-semibold text-zinc-950">
                {showingTranslation && translationForMessage?.subject
                  ? translationForMessage.subject
                  : current.subject}
              </h2>
            </div>
            {(current.lastVerb ||
              current.flagStatus === 'complete' ||
              current.localArchived ||
              (current.categories && current.categories.length > 0)) && (
              <div className="mt-1.5 flex flex-wrap items-center gap-1.5">
                {current.lastVerb === 'replied' && (
                  <span className="inline-flex items-center gap-1 rounded-full bg-black/[0.04] px-2 py-0.5 text-[10.5px] text-zinc-500">
                    <Reply className="h-3 w-3" />
                    <span>已回复</span>
                  </span>
                )}
                {current.lastVerb === 'replied_all' && (
                  <span className="inline-flex items-center gap-1 rounded-full bg-black/[0.04] px-2 py-0.5 text-[10.5px] text-zinc-500">
                    <ReplyAll className="h-3 w-3" />
                    <span>已回复全部</span>
                  </span>
                )}
                {current.lastVerb === 'forwarded' && (
                  <span className="inline-flex items-center gap-1 rounded-full bg-black/[0.04] px-2 py-0.5 text-[10.5px] text-zinc-500">
                    <Forward className="h-3 w-3" />
                    <span>已转发</span>
                  </span>
                )}
                {!current.localStarred && current.flagStatus === 'complete' && (
                  <span className="inline-flex items-center gap-1 rounded-full bg-emerald-500/10 px-2 py-0.5 text-[10.5px] font-medium text-emerald-700">
                    <CheckCircle2 className="h-3 w-3" />
                    <span>旗标已完成</span>
                  </span>
                )}
                {current.localArchived && (
                  <span className="inline-flex items-center gap-1 rounded-full bg-emerald-500/10 px-2 py-0.5 text-[10.5px] font-medium text-emerald-700">
                    <Archive className="h-3 w-3" />
                    <span>已本地归档</span>
                  </span>
                )}
                {(current.categories || []).map((cat) => {
                  const st = getCategoryChipStyle(cat, categoryColorMap);
                  return (
                    <span
                      key={cat}
                      className={`inline-flex items-center gap-1 rounded-full border px-2 py-0.5 text-[10.5px] font-medium ${st.bg} ${st.text}`}
                    >
                      <span className={`h-1.5 w-1.5 rounded-full ${st.dot}`} />
                      <span>{cat}</span>
                      {onUpdateCategories && !accountServerWriteBlocked && (
                        <button
                          type="button"
                          onClick={() =>
                            void onUpdateCategories(
                              current.id,
                              (current.categories || []).filter((c) => c !== cat)
                            )
                          }
                          title={`移除标签「${cat}」`}
                          className="ml-0.5 rounded-full p-0.5 opacity-60 transition hover:bg-black/10 hover:opacity-100"
                        >
                          <X className="h-2.5 w-2.5" />
                        </button>
                      )}
                    </span>
                  );
                })}
              </div>
            )}
          </div>
          {account && (
            <span className="inline-flex shrink-0 items-center gap-1.5 rounded-full bg-black/[0.04] px-2.5 py-0.5 text-[11px] font-medium text-zinc-600">
              <span className={`h-1.5 w-1.5 rounded-full ${account.colorDot}`} />
              <span>{account.label}</span>
            </span>
          )}
        </div>

        <div className="mt-3 grid grid-cols-[auto_minmax(0,1fr)_auto] items-start gap-x-2.5 gap-y-1 text-[12.5px]">
          {(() => {
            const senderProf = contactProfiles[(current.senderEmail || '').trim().toLowerCase()];
            return (
              <div className="col-start-1 row-start-1 mt-0.5 flex h-8 w-8 shrink-0 items-center justify-center overflow-hidden rounded-full bg-blue-500/12 text-[12px] font-semibold text-blue-700 ring-1 ring-black/[0.04]">
                {senderProf?.hasPhoto && senderProf.avatarDataUrl ? (
                  <img
                    src={senderProf.avatarDataUrl}
                    alt={current.senderName || current.senderEmail}
                    className="h-full w-full object-cover"
                  />
                ) : (
                  (current.senderName || current.senderEmail || '?').slice(0, 1).toUpperCase()
                )}
              </div>
            );
          })()}
          {/* 发件人与收到时间同一行。翻译按钮不跟时间挤在这一行。 */}
          <div className="col-start-2 row-start-1 flex min-w-0 flex-wrap items-center gap-1.5">
            <AddressPopoverChip
              name={current.senderName}
              email={current.senderEmail}
              chipKey="sender"
              openKey={openAddressKey}
              profile={contactProfiles[(current.senderEmail || '').trim().toLowerCase()]}
              accountId={current.accountId}
              onToggle={setOpenAddressKey}
              emphasize
              onCopy={handleCopyAddress}
              onComposeTo={onComposeTo}
              onSearchContact={onSearchSender}
            />
            {current.senderEmail &&
              current.senderName &&
              current.senderName.toLowerCase() !== current.senderEmail.toLowerCase() && (
                <span className="truncate text-[12px] tracking-[-0.005em] text-zinc-400 select-text">
                  {current.senderEmail}
                </span>
              )}
          </div>
          <div className="col-start-3 row-start-1 mt-0.5 justify-self-end">
            <span className="text-[11.5px] tabular-nums whitespace-nowrap text-zinc-400">
              {formatFullDateTime(current.receivedAt)}
            </span>
          </div>
          {(() => {
            const toList: EmailAddress[] = current.to || [];
            const ccList: EmailAddress[] = current.cc || [];
            const maxInline = recipientsExpanded ? 999 : 5;
            const emptyAddressHint = recipientHint(loading, error, detail);
            const renderGroup = (label: string, prefix: string, list: EmailAddress[]) => {
              if (list.length === 0) return null;
              const visible = list.slice(0, maxInline);
              const hiddenCount = list.length - visible.length;
              const allEmails = list.map((r) => recipientAddress(r.email)).filter(Boolean);
              return (
                <div className="flex flex-wrap items-center gap-1.5 text-[11.5px] leading-snug text-zinc-500">
                  <span className="shrink-0 text-zinc-400">{label}：</span>
                  {visible.map((r, idx) => (
                    <AddressPopoverChip
                      key={`${prefix}-${idx}-${r.email || r.name}`}
                      name={r.name}
                      email={recipientAddress(r.email)}
                      chipKey={`${prefix}-${idx}`}
                      openKey={openAddressKey}
                      profile={contactProfiles[(r.email || '').trim().toLowerCase()]}
                      accountId={current.accountId}
                      onToggle={setOpenAddressKey}
                      onCopy={handleCopyAddress}
                      onComposeTo={onComposeTo}
                      emptyAddressHint={emptyAddressHint}
                      onSearchContact={onSearchSender}
                    />
                  ))}
                  {hiddenCount > 0 && (
                    <button
                      type="button"
                      onClick={() => setRecipientsExpanded(true)}
                      className="rounded-md bg-black/[0.045] px-1.5 py-0.5 text-[10.5px] font-medium text-zinc-600 transition hover:bg-blue-500/10 hover:text-blue-700"
                    >
                      +{hiddenCount} 人
                    </button>
                  )}
                  {recipientsExpanded && list.length > 5 && (
                    <button
                      type="button"
                      onClick={() => setRecipientsExpanded(false)}
                      className="rounded-md px-1.5 py-0.5 text-[10.5px] text-zinc-400 hover:bg-black/[0.045] hover:text-zinc-700"
                    >
                      收起
                    </button>
                  )}
                  {list.length > 1 && allEmails.length > 0 && (
                    <button
                      type="button"
                      onClick={() =>
                        handleCopyAddress(allEmails.join(', '), `已复制 ${allEmails.length} 个${label}邮箱`)
                      }
                      title={`复制 ${allEmails.length} 个${label}邮箱`}
                      className="inline-flex items-center gap-0.5 rounded px-1 py-0.5 text-[10.5px] text-zinc-400 transition hover:bg-black/[0.05] hover:text-zinc-700"
                    >
                      <Copy className="h-2.5 w-2.5" />
                    </button>
                  )}
                </div>
              );
            };
            const addressRows = [
              { key: 'to', node: renderGroup('收件人', 'to', toList) },
              { key: 'cc', node: renderGroup('抄送', 'cc', ccList) },
            ].filter((row) => row.node);
            const buttonRow = addressRows.length === 0 ? 2 : addressRows.length + 1;
            return (
              <>
                {addressRows.map((row, index) => (
                  <div key={row.key} className="col-start-2 min-w-0" style={{ gridRow: index + 2 }}>
                    {row.node}
                  </div>
                ))}
                {onTranslate && onTranslationViewChange ? (
                  <div className="col-start-3 self-center justify-self-end" style={{ gridRow: buttonRow }}>
                    <MailTranslationControl
                      messageId={current.id}
                      translation={translationForMessage}
                      view={translationView}
                      translating={translating}
                      onTranslate={onTranslate}
                      onViewChange={onTranslationViewChange}
                    />
                  </div>
                ) : null}
                {detail?.recipientWarning ? (
                  <div
                    role="status"
                    className="col-start-2 flex items-center gap-2 text-[11px] text-zinc-500"
                    style={{ gridRow: addressRows.length + 2 }}
                  >
                    {detail.recipientWarning}
                    <button type="button" className="text-blue-600 hover:underline" onClick={onRetryFetch}>
                      重试
                    </button>
                  </div>
                ) : null}
              </>
            );
          })()}
        </div>

        {/* P1-1 System 2 (DeepSeek) AI 摘要卡：默认只留「一句话诉求 + 建议行动」，其余按需展开（Draft-Only） */}
        {current.ai?.oneLineAsk &&
          (() => {
            const ai = current.ai;
            const hasDetails = hasExpandableAiDetails(ai, Boolean(detail));
            const expanded = hasDetails && aiDetailExpandedFor === current.id;
            const metaText = aiSummaryMetaText({
              timeLabel: ai.summarizedAt ? formatFullDateTime(ai.summarizedAt) : '',
              summaryModel: ai.summaryModel,
            });
            const detailsId = `ai-summary-details-${current.id}`;
            return (
              <div
                ref={aiCardRef}
                onKeyDown={(e) => {
                  if (e.key !== 'Escape' || !expanded) return;
                  const active = document.activeElement as HTMLElement | null;
                  if (!active || !aiCardRef.current?.contains(active)) return;
                  e.preventDefault();
                  e.stopPropagation();
                  e.nativeEvent.stopPropagation();
                  setAiDetailExpandedFor(null);
                  aiDetailButtonRef.current?.focus({ preventScroll: true });
                }}
                className="mt-3 rounded-2xl border border-indigo-500/15 bg-gradient-to-br from-indigo-50/70 via-white/95 to-blue-50/50 p-3 shadow-[0_1px_4px_rgba(79,70,229,0.06)]"
              >
                <div className="flex flex-wrap items-start justify-between gap-2">
                  <div className="flex min-w-0 flex-1 items-start gap-1.5 text-[12.5px] font-semibold text-zinc-900">
                    <Sparkles className="mt-0.5 h-3.5 w-3.5 shrink-0 text-indigo-600" />
                    <span className="min-w-0 line-clamp-2 leading-snug break-words [overflow-wrap:anywhere]">
                      {ai.oneLineAsk}
                    </span>
                  </div>
                  <div className="flex max-w-full shrink-0 flex-wrap items-center justify-end gap-1.5">
                    {ai.deadline && (
                      <span className="inline-flex items-center gap-1 rounded-full bg-rose-500/10 px-2 py-0.5 text-[10.5px] font-medium text-rose-700">
                        <Clock className="h-3 w-3" />
                        <span>截止：{ai.deadline}</span>
                      </span>
                    )}
                    {ai.intentLabel && (
                      <span className="rounded-full bg-indigo-500/10 px-2 py-0.5 text-[10.5px] font-medium text-indigo-700">
                        {ai.intentLabel}
                      </span>
                    )}
                    {hasDetails && (
                      <button
                        ref={aiDetailButtonRef}
                        type="button"
                        aria-expanded={expanded}
                        aria-controls={expanded ? detailsId : undefined}
                        onClick={() =>
                          setAiDetailExpandedFor((prev) =>
                            prev === current.id ? null : current.id
                          )
                        }
                        title={expanded ? '收起摘要详情' : '展开要点、一键拟稿与生成信息'}
                        className="inline-flex items-center gap-0.5 rounded-lg px-2 py-0.5 text-[11px] font-medium text-indigo-700 transition hover:bg-indigo-500/10"
                      >
                        <span>{expanded ? '收起' : '详情'}</span>
                        {expanded ? (
                          <ChevronUp className="h-3 w-3" />
                        ) : (
                          <ChevronDown className="h-3 w-3" />
                        )}
                      </button>
                    )}
                  </div>
                </div>

                {ai.extractedAction?.label && (
                  <div className="mt-2 rounded-xl bg-white/80 px-2.5 py-1.5 text-[11.5px] text-zinc-700 ring-1 ring-black/[0.04]">
                    <div className="flex items-start gap-1.5">
                      <CheckCircle2 className="mt-0.5 h-3.5 w-3.5 shrink-0 text-emerald-600" />
                      <div className="min-w-0 flex-1">
                        <div className="flex flex-wrap items-center gap-x-1.5 gap-y-1">
                          <span className="shrink-0 whitespace-nowrap font-medium text-zinc-900">
                            建议行动
                          </span>
                          <span className="shrink-0 whitespace-nowrap rounded-full bg-emerald-600/12 px-2 py-0.5 font-medium text-emerald-700">
                            {ai.extractedAction.label}
                          </span>
                        </div>
                        {ai.extractedAction.detail && (
                          <div
                            className={`mt-1 leading-relaxed text-zinc-500 ${
                              expanded ? '' : 'line-clamp-1'
                            }`}
                          >
                            {ai.extractedAction.detail}
                          </div>
                        )}
                      </div>
                    </div>
                  </div>
                )}

                {expanded && (
                  <div id={detailsId}>
                    {ai.summaryPoints && ai.summaryPoints.length > 0 && (
                      <ul className="mt-2 space-y-1 text-[12px] leading-relaxed text-zinc-700">
                        {ai.summaryPoints.map((pt, i) => (
                          <li key={i} className="flex items-start gap-1.5">
                            <span className="mt-1.5 h-1 w-1 shrink-0 rounded-full bg-indigo-400" />
                            <span>{pt}</span>
                          </li>
                        ))}
                      </ul>
                    )}

                    {detail && ai.intentReplies && ai.intentReplies.length > 0 && (
                      <div className="mt-2.5 flex flex-wrap items-center gap-1.5 border-t border-indigo-500/10 pt-2">
                        <span className="inline-flex items-center gap-1 text-[11px] font-medium text-zinc-500">
                          <Wand2 className="h-3 w-3 text-indigo-500" />
                          一键拟稿：
                        </span>
                        {ai.intentReplies.map((r) => (
                          <button
                            key={r.id || r.label}
                            type="button"
                            onClick={() => onReply(detail, false, r.draftBody)}
                            title="填入回复草稿窗口（不会自动发送）"
                            className="inline-flex items-center gap-1 rounded-full border border-indigo-500/20 bg-white/95 px-2.5 py-1 text-[11.5px] font-medium text-indigo-700 shadow-2xs transition hover:border-indigo-500/40 hover:bg-indigo-600 hover:text-white"
                          >
                            <span>{r.label}</span>
                          </button>
                        ))}
                      </div>
                    )}

                    {metaText && (
                      <div className="mt-2 flex justify-end text-[10.5px] tabular-nums text-zinc-400">
                        <span>{metaText}</span>
                      </div>
                    )}
                  </div>
                )}
              </div>
            );
          })()}

        {/* 结构化会议邀请卡片（对齐 Exchange MeetingRequest / MeetingResponse） */}
        {current.meeting && (
          <div className="mt-3 rounded-2xl border border-blue-500/15 bg-gradient-to-r from-blue-50/75 via-white/90 to-indigo-50/55 p-3 shadow-[0_1px_4px_rgba(37,99,235,0.05)]">
            <div className="flex flex-wrap items-center justify-between gap-3">
              <div className="flex min-w-0 items-center gap-3">
                {(() => {
                  const startMs = current.meeting.startTime || current.receivedAt;
                  const startDate = new Date(startMs);
                  const monthLabel = `${startDate.getMonth() + 1}月`;
                  const dayNum = startDate.getDate();
                  const weekDays = ['周日', '周一', '周二', '周三', '周四', '周五', '周六'];
                  const pad = (n: number) => String(n).padStart(2, '0');
                  const endDate = current.meeting.endTime ? new Date(current.meeting.endTime) : null;
                  const timeRange = current.meeting.allDay
                    ? `${startDate.getFullYear()}年${monthLabel}${dayNum}日（${weekDays[startDate.getDay()]}）全天`
                    : endDate
                      ? `${startDate.getMonth() + 1}月${dayNum}日 ${weekDays[startDate.getDay()]} ${pad(startDate.getHours())}:${pad(startDate.getMinutes())} – ${pad(endDate.getHours())}:${pad(endDate.getMinutes())}`
                      : `${formatFullDateTime(startMs)}（${weekDays[startDate.getDay()]}）`;
                  const isCancel = current.meeting.messageType === 'cancellation';
                  return (
                    <>
                      <div
                        className={`flex h-11 w-11 shrink-0 flex-col items-center justify-center overflow-hidden rounded-xl border shadow-2xs ${
                          isCancel
                            ? 'border-rose-500/20 bg-white'
                            : 'border-blue-500/20 bg-white'
                        }`}
                      >
                        <div
                          className={`w-full py-0.5 text-center text-[9.5px] font-semibold text-white ${
                            isCancel ? 'bg-rose-500' : 'bg-blue-500'
                          }`}
                        >
                          {monthLabel}
                        </div>
                        <div className="flex flex-1 items-center justify-center text-[15px] font-bold tabular-nums text-zinc-900">
                          {dayNum}
                        </div>
                      </div>
                      <div className="min-w-0 space-y-0.5">
                        <div className="flex flex-wrap items-center gap-1.5 text-[12.5px] font-semibold text-zinc-900">
                          <Calendar className={`h-3.5 w-3.5 shrink-0 ${isCancel ? 'text-rose-500' : 'text-blue-600'}`} />
                          <span>
                            {isCancel
                              ? '此会议已取消'
                              : current.meeting.messageType === 'update'
                                ? '会议时间/内容已更新'
                                : current.meeting.messageType === 'response'
                                  ? '会议邀请回执'
                                  : '会议邀请'}
                          </span>
                          {current.meeting.userResponse && current.meeting.userResponse !== 'none' && (
                            <span
                              className={`rounded-full px-2 py-0.5 text-[10.5px] font-medium ${
                                current.meeting.userResponse === 'accepted'
                                  ? 'bg-emerald-500/12 text-emerald-700'
                                  : current.meeting.userResponse === 'tentative'
                                    ? 'bg-amber-500/15 text-amber-700'
                                    : 'bg-rose-500/12 text-rose-700'
                              }`}
                            >
                              {current.meeting.userResponse === 'accepted'
                                ? '已接受'
                                : current.meeting.userResponse === 'tentative'
                                  ? '已暂定'
                                  : '已谢绝'}
                            </span>
                          )}
                        </div>
                        <div className="text-[12px] text-zinc-700">{timeRange}</div>
                        <div className="flex flex-wrap items-center gap-x-3 gap-y-0.5 text-[11px] text-zinc-500">
                          {current.meeting.location && (
                            <span className="inline-flex items-center gap-1">
                              <MapPin className="h-3 w-3 shrink-0 text-zinc-400" />
                              <span className="truncate max-w-[260px]">{current.meeting.location}</span>
                            </span>
                          )}
                          {(current.meeting.organizerName || current.meeting.organizerEmail) && (
                            <span>
                              组织者：{current.meeting.organizerName || current.meeting.organizerEmail}
                            </span>
                          )}
                        </div>
                      </div>
                    </>
                  );
                })()}
              </div>

              {onRespondMeeting &&
                current.meeting.messageType !== 'cancellation' &&
                current.meeting.messageType !== 'response' && (
                  <div className="flex shrink-0 items-center gap-1.5">
                    {(
                      [
                        { key: 'accept', state: 'accepted', label: '接受', activeCls: 'bg-emerald-600 text-white border-emerald-600' },
                        { key: 'tentative', state: 'tentative', label: '暂定', activeCls: 'bg-amber-500 text-white border-amber-500' },
                        { key: 'decline', state: 'declined', label: '谢绝', activeCls: 'bg-rose-600 text-white border-rose-600' },
                      ] as const
                    ).map((btn) => {
                      const active = current.meeting?.userResponse === btn.state;
                      const busy = meetingResponding === btn.key;
                      return (
                        <button
                          key={btn.key}
                          type="button"
                          disabled={meetingResponding !== null}
                          onClick={async () => {
                            setMeetingResponding(btn.key);
                            try {
                              await onRespondMeeting(current.id, btn.key);
                            } finally {
                              setMeetingResponding(null);
                            }
                          }}
                          className={`inline-flex h-7 items-center gap-1 rounded-lg border px-2.5 text-[12px] font-medium transition disabled:opacity-50 ${
                            active
                              ? btn.activeCls
                              : 'border-black/[0.08] bg-white/90 text-zinc-700 hover:bg-zinc-100'
                          }`}
                        >
                          {busy ? (
                            <Loader2 className="h-3 w-3 animate-spin" />
                          ) : active ? (
                            <Check className="h-3 w-3" />
                          ) : null}
                          <span>{btn.label}</span>
                        </button>
                      );
                    })}
                  </div>
                )}
            </div>
          </div>
        )}

        {/* 同主题会话脉络条（存在 2 封及以上往来邮件时展示） */}
        {detail?.threadMessages && detail.threadMessages.length > 1 && (
          <div className="mt-3 rounded-xl border border-black/[0.06] bg-zinc-50/75 px-3 py-2 text-[12px]">
            <button
              type="button"
              onClick={() => setThreadExpanded((v) => !v)}
              className="flex w-full items-center justify-between text-left font-medium text-zinc-700 hover:text-zinc-950"
            >
              <span className="flex items-center gap-1.5">
                {threadExpanded ? (
                  <ChevronDown className="h-3.5 w-3.5 text-zinc-400" />
                ) : (
                  <ChevronRight className="h-3.5 w-3.5 text-zinc-400" />
                )}
                <MessageSquare className="h-3.5 w-3.5 text-blue-500" />
                <span>同主题往来会话（共 {detail.threadMessages.length} 封）</span>
              </span>
              <span className="text-[11px] font-normal text-zinc-400">
                {threadExpanded ? '收起脉络' : '展开查看上下游邮件'}
              </span>
            </button>
            {threadExpanded && (
              <div className="mt-2 space-y-1 border-t border-black/[0.05] pt-2">
                {detail.threadMessages.map((tm) => {
                  const isCurrent = tm.id === detail.id;
                  return (
                    <button
                      key={tm.id}
                      type="button"
                      onClick={() => !isCurrent && onSelectThreadMessage(tm)}
                      className={`flex w-full items-center justify-between gap-2 rounded-lg px-2 py-1.5 text-left text-[11.5px] transition ${
                        isCurrent
                          ? 'bg-blue-500/10 font-semibold text-blue-800'
                          : 'text-zinc-600 hover:bg-white hover:text-zinc-900'
                      }`}
                    >
                      <span className="min-w-0 flex-1 truncate">
                        <span className="mr-1.5 font-medium">{tm.senderName}</span>
                        <span className="text-zinc-400">
                          {tm.bodyPreview || tm.subject}
                        </span>
                      </span>
                      <span className="shrink-0 text-[10.5px] tabular-nums text-zinc-400">
                        {formatMailTime(tm.receivedAt)}
                      </span>
                    </button>
                  );
                })}
              </div>
            )}
          </div>
        )}

        {/* 远程图片隐私拦截提示条 */}
        {detail?.bodyType === 'html' && viewMode === 'rich' && hasRemoteImages && !allowRemoteImages && (
          <div className="mt-3 flex flex-wrap items-center justify-between gap-2 rounded-xl border border-amber-500/20 bg-amber-50/75 px-3 py-1.5 text-[11.5px] text-amber-900">
            <span className="flex min-w-0 items-center gap-1.5">
              <ImageIcon className="h-3.5 w-3.5 shrink-0 text-amber-600" />
              <span>已默认拦截远程图片以防追踪像素泄露阅读状态</span>
            </span>
            <span className="flex shrink-0 items-center gap-1">
              <button
                type="button"
                onClick={() => {
                  if (messageId) allowRemoteImagesForMessage(messageId);
                }}
                className="rounded-lg bg-amber-600/15 px-2.5 py-0.5 font-medium text-amber-900 hover:bg-amber-600/25"
              >
                加载此邮件图片
              </button>
              <button
                type="button"
                onClick={() => {
                  updateRemoteImages({ loadAll: true });
                  onNotify?.('已允许所有邮件加载远程图片');
                }}
                className="rounded-lg px-2 py-0.5 font-medium text-amber-800/80 hover:bg-amber-600/10 hover:text-amber-950"
              >
                始终加载
              </button>
            </span>
          </div>
        )}
      </header>

      {/* P1-3 L3 附件按需下载条：4 个以内全量展示，超过 4 个默认只显示前 4 个 */}
      {visibleAttachments.length > 0 && (() => {
        const attachmentsExpanded = attachmentsExpandedFor === current.id;
        const shownCount = visibleAttachmentCount(
          visibleAttachments.length,
          attachmentsExpanded
        );
        const toggleLabel = attachmentToggleLabel(
          visibleAttachments.length,
          attachmentsExpanded
        );
        const shownAttachments = visibleAttachments.slice(0, shownCount);
        return (
        <div className="shrink-0 border-b border-black/[0.05] bg-zinc-50/60 px-6 py-2.5">
          <div className="mb-1.5 flex items-center gap-1.5 text-[11px] font-medium text-zinc-500">
            <Paperclip className="h-3 w-3" />
            <span>附件 ({visibleAttachments.length}) · 仅在点击时按需下载</span>
          </div>
          <div id="detail-attachments-list" className="flex flex-wrap gap-2">
            {shownAttachments.map((att) => {
              const busy = downloadingAttachmentId === att.id;
              return (
                <div
                  key={att.id}
                  onContextMenu={(e) => {
                    e.preventDefault();
                    e.stopPropagation();
                    closeAllFloatingLayers();
                    setAttachmentMenu({ x: e.clientX, y: e.clientY, att });
                  }}
                  className="flex items-center gap-2 rounded-xl border border-black/[0.07] bg-white px-2.5 py-1.5 text-[12px] shadow-[0_1px_2px_rgba(15,23,42,0.03)]"
                >
                  <FileText className="h-3.5 w-3.5 shrink-0 text-blue-500" />
                  <span className="max-w-[180px] truncate font-medium text-zinc-800" title={att.name}>
                    {att.name}
                  </span>
                  <span className="text-[10.5px] tabular-nums text-zinc-400">
                    {formatBytes(att.sizeBytes)}
                  </span>
                  <button
                    disabled={busy}
                    onClick={() => onOpenAttachment(att)}
                    className="inline-flex items-center gap-1 rounded-lg bg-blue-500/10 px-2 py-0.5 text-[11px] font-medium text-blue-700 hover:bg-blue-500/20 disabled:opacity-50"
                  >
                    {busy ? (
                      <Loader2 className="h-3 w-3 animate-spin" />
                    ) : (
                      <Eye className="h-3 w-3" />
                    )}
                    <span>{att.downloaded ? '预览' : '按需打开'}</span>
                  </button>
                  {att.downloaded && (
                    <button
                      onClick={() => onRevealAttachment(att)}
                      title="在访达中显示"
                      className="rounded-lg p-1 text-zinc-400 hover:bg-black/[0.05] hover:text-zinc-800"
                    >
                      <FolderOpen className="h-3.5 w-3.5" />
                    </button>
                  )}
                </div>
              );
            })}
            {toggleLabel && (
              <button
                type="button"
                aria-expanded={attachmentsExpanded}
                aria-controls="detail-attachments-list"
                onClick={() =>
                  setAttachmentsExpandedFor((prev) =>
                    prev === current.id ? null : current.id
                  )
                }
                title={
                  attachmentsExpanded
                    ? '收起并只显示前 4 个附件'
                    : `展开查看全部 ${visibleAttachments.length} 个附件`
                }
                className="inline-flex items-center gap-1 rounded-xl border border-dashed border-indigo-500/25 bg-white/80 px-2.5 py-1.5 text-[11.5px] font-medium text-indigo-700 transition hover:bg-indigo-50"
              >
                {attachmentsExpanded ? (
                  <ChevronUp className="h-3.5 w-3.5" />
                ) : (
                  <ChevronDown className="h-3.5 w-3.5" />
                )}
                <span>{toggleLabel}</span>
              </button>
            )}
          </div>
        </div>
        );
      })()}
    </>
  );

  return (
    <div
      className="flex h-full min-w-0 flex-col bg-white/80"
      onContextMenu={handleDetailContextMenu}
    >
      {toolbar}

      {/* 查找条悬浮在滚动区上方，定位到正文深处时仍可操作。 */}
      <div className="relative h-0 shrink-0">
        {findOpen && detail && (
          <div
            style={{ zIndex: Z_LAYER.inlineHint }}
            className="glass-capsule absolute top-3 right-5 flex items-center gap-1.5 rounded-xl border border-black/[0.1] px-2.5 py-1.5 shadow-md"
          >
            <Search className="h-3.5 w-3.5 shrink-0 text-zinc-400" />
            <input
              ref={findInputRef}
              value={findQuery}
              autoComplete="off"
              autoCorrect="off"
              autoCapitalize="off"
              spellCheck={false}
              onCompositionStart={() => {
                findComposingRef.current = true;
              }}
              onCompositionEnd={(e) => {
                findComposingRef.current = false;
                setFindQuery(e.currentTarget.value);
              }}
              onChange={(e) => setFindQuery(e.target.value)}
              onKeyDown={(e) => {
                if (findComposingRef.current || e.nativeEvent.isComposing || e.keyCode === 229) {
                  return;
                }
                if (e.key === 'Enter') {
                  e.preventDefault();
                  stepFind(e.shiftKey ? -1 : 1);
                } else if (e.key === 'Escape') {
                  e.preventDefault();
                  e.stopPropagation();
                  e.nativeEvent.stopPropagation();
                  setFindOpen(false);
                  setFindQuery('');
                }
              }}
              placeholder="在正文中查找…"
              className="w-[170px] bg-transparent text-[12px] text-zinc-900 focus:outline-none"
            />
            <span className="min-w-[44px] text-right text-[11px] tabular-nums text-zinc-400">
              {activeFindQuery
                ? totalFindCount > 0
                  ? `${normalizedFindIndex + 1}/${totalFindCount}`
                  : '0/0'
                : ''}
            </span>
            <button
              type="button"
              disabled={totalFindCount === 0}
              onClick={() => stepFind(-1)}
              title="上一处 (Shift+Enter)"
              className="rounded-md p-1 text-zinc-500 hover:bg-black/[0.06] hover:text-zinc-900 disabled:opacity-35"
            >
              <ChevronUp className="h-3.5 w-3.5" />
            </button>
            <button
              type="button"
              disabled={totalFindCount === 0}
              onClick={() => stepFind(1)}
              title="下一处 (Enter)"
              className="rounded-md p-1 text-zinc-500 hover:bg-black/[0.06] hover:text-zinc-900 disabled:opacity-35"
            >
              <ChevronDown className="h-3.5 w-3.5" />
            </button>
            <button
              type="button"
              onClick={() => {
                setFindOpen(false);
                setFindQuery('');
              }}
              title="关闭查找 (Esc)"
              className="rounded-md p-1 text-zinc-400 hover:bg-black/[0.06] hover:text-zinc-800"
            >
              <X className="h-3.5 w-3.5" />
            </button>
          </div>
        )}
      </div>

      <div
        key={selectedSummary.id}
        ref={readerRef}
        className="flex min-h-0 flex-1 flex-col overflow-y-auto bg-white [overflow-anchor:none]"
      >
        {messageInfo}
        {loading ? (
          <div className="flex flex-1 flex-col items-center justify-center gap-2 text-zinc-400">
            <Loader2 className="h-5 w-5 animate-spin text-blue-500" />
            <span className="text-[12.5px]">正在向服务器按需拉取邮件正文…</span>
          </div>
        ) : error ? (
          <div className="mx-auto mt-12 max-w-[420px] rounded-2xl border border-rose-500/20 bg-rose-50/70 p-5 text-center">
            <ShieldAlert className="mx-auto mb-2 h-5 w-5 text-rose-600" />
            <div className="text-[13px] font-semibold text-rose-900">拉取正文失败</div>
            <p className="mt-1 text-[12px] text-rose-700">{error}</p>
            <button
              onClick={onRetryFetch}
              className="mt-3 rounded-xl bg-rose-600 px-3.5 py-1.5 text-[12px] font-medium text-white hover:bg-rose-700"
            >
              重试拉取
            </button>
          </div>
        ) : detail ? (
          isRichView ? (
            <iframe
              ref={richIframeRef}
              title={detail.subject}
              sandbox="allow-scripts allow-popups allow-popups-to-escape-sandbox"
              srcDoc={iframeSrcDoc}
              className="mail-body-iframe"
            />
          ) : (
            <div ref={plainBodyRef} className="px-6 py-5">
              <pre
                style={{
                  fontFamily: 'var(--aura-reader-font)',
                  fontSize: 'var(--aura-reader-size)',
                  lineHeight: 'var(--aura-reader-lh)',
                }}
                className="whitespace-pre-wrap wrap-anywhere text-zinc-800"
              >
                {activeFindQuery && plainParts.count > 0
                  ? (() => {
                      let matchCursor = -1;
                      const lowerQ = activeFindQuery.toLowerCase();
                      return plainParts.parts.map((part, idx) => {
                        if (part.toLowerCase() === lowerQ) {
                          matchCursor += 1;
                          const isCurrent = matchCursor === normalizedFindIndex;
                          return (
                            <mark
                              key={idx}
                              data-find-idx={matchCursor}
                              className={
                                isCurrent
                                  ? 'rounded bg-amber-500 px-0.5 text-white shadow-xs'
                                  : 'rounded bg-yellow-200 px-0.5 text-zinc-900'
                              }
                            >
                              {part}
                            </mark>
                          );
                        }
                        return <React.Fragment key={idx}>{part}</React.Fragment>;
                      });
                    })()
                  : plainTextContent}
              </pre>
            </div>
          )
        ) : null}
      </div>

      {/* 阅读区/正文统一右键菜单 */}
      <ContextMenu
        position={detailContextMenu}
        onClose={() => setDetailContextMenu(null)}
        items={detailContextItems}
        ariaLabel="邮件操作"
      />
      {/* 附件统一右键菜单 */}
      <ContextMenu
        position={attachmentMenu ? { x: attachmentMenu.x, y: attachmentMenu.y } : null}
        onClose={() => setAttachmentMenu(null)}
        items={
          attachmentMenu
            ? [
                {
                  id: 'att-open',
                  label: attachmentMenu.att.downloaded ? '预览附件' : '按需打开附件',
                  icon: <Eye className="h-3.5 w-3.5" />,
                  disabled: downloadingAttachmentId === attachmentMenu.att.id,
                  onSelect: () => onOpenAttachment(attachmentMenu.att),
                },
                {
                  id: 'att-save',
                  label: '另存为…',
                  icon: <FileDown className="h-3.5 w-3.5" />,
                  onSelect: () =>
                    onSaveAttachmentAs
                      ? onSaveAttachmentAs(attachmentMenu.att)
                      : onRevealAttachment(attachmentMenu.att),
                },
                {
                  id: 'att-reveal',
                  label: '在访达中显示',
                  icon: <FolderOpen className="h-3.5 w-3.5" />,
                  onSelect: () => onRevealAttachment(attachmentMenu.att),
                },
                { id: 'att-sep', separator: true },
                {
                  id: 'att-copy-name',
                  label: '复制文件名',
                  icon: <Copy className="h-3.5 w-3.5" />,
                  onSelect: () => handleCopyAddress(attachmentMenu.att.name, '已复制附件文件名'),
                },
              ]
            : []
        }
        ariaLabel="附件操作"
      />
    </div>
  );
};
