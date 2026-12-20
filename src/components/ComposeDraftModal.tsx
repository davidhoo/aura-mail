import React, { useEffect, useMemo, useRef, useState } from 'react';
import { Portal, Z_LAYER } from './FloatingLayer';
import {
  Bold,
  CheckCircle2,
  ChevronDown,
  ChevronRight,
  CloudUpload,
  Code,
  Columns2,
  Eye,
  FileEdit,
  Forward,
  Heading2,
  ImagePlus,
  Italic,
  Link2,
  List,
  ListOrdered,
  Loader2,
  Lock,
  Paperclip,
  PenLine,
  Quote,
  Reply,
  ReplyAll,
  Save,
  Send,
  ShieldAlert,
  Sparkles,
  UserPen,
  Wand2,
  X,
} from 'lucide-react';
import {
  Account,
  DraftAttachmentRef,
  formatBytes,
  formatFullDateTime,
  ForwardMailInput,
  InlineAttachmentInput,
  LocalDraft,
  mailClient,
  MessageDetail,
  OutgoingAttachment,
  parseEmailList,
  ReplyMailInput,
  SendMailInput,
} from '../services/mailClient';
import { sanitizeMailHtml } from '../utils/mailReaderTools';
import {
  isRichHtmlSignature,
  prepareRichSignatureForSend,
  sanitizeSignatureHtml,
  wrapSignatureHtmlBlock,
} from '../utils/signatureHtml';
import {
  extractReferencedContentIds,
  renderMarkdownToEmailHTML,
} from '../utils/markdownEmail';
import { RecipientInput } from './RecipientInput';

export interface ComposeContext {
  mode: 'compose' | 'reply' | 'reply-all' | 'forward';
  draft?: Partial<LocalDraft>;
  replyToMessageId?: string;
  quotedMessage?: MessageDetail;
}

interface ComposeDraftModalProps {
  open: boolean;
  accounts: Account[];
  composeCtx: ComposeContext | null;
  onClose: () => void;
  onSaveDraft: (draft: LocalDraft, silent?: boolean) => Promise<LocalDraft>;
  onSyncDraftToServer: (draft: LocalDraft, bodyHtml: string) => Promise<LocalDraft>;
  onSendMail: (input: SendMailInput) => Promise<void>;
  onReplyMail: (input: ReplyMailInput) => Promise<void>;
  onForwardMail: (input: ForwardMailInput) => Promise<void>;
  onOpenAccountSettings: () => void;
  onOpenAISettings?: () => void;
}

type EditorViewMode = 'write' | 'split' | 'preview';

interface InlineImageEntry extends InlineAttachmentInput {
  previewDataUrl: string;
}

function withSignature(baseBody: string, signature?: string): string {
  const sig = (signature || '').trim();
  if (!sig) return baseBody;
  // 富文本 HTML 签名不在 Markdown 文本区里插入源码，由独立可视化签名块渲染并在发信时自动拼接
  if (isRichHtmlSignature(sig)) return baseBody;
  if (baseBody.includes(sig)) return baseBody;
  if (!baseBody.trim()) return `\n\n--\n${sig}`;
  return `${baseBody}\n\n--\n${sig}`;
}

function readFileAsDataUrl(file: Blob): Promise<string> {
  return new Promise((resolve, reject) => {
    const reader = new FileReader();
    reader.onload = () => resolve(typeof reader.result === 'string' ? reader.result : '');
    reader.onerror = () => reject(new Error('读取图片数据失败'));
    reader.readAsDataURL(file);
  });
}

export const ComposeDraftModal: React.FC<ComposeDraftModalProps> = ({
  open,
  accounts,
  composeCtx,
  onClose,
  onSaveDraft,
  onSyncDraftToServer,
  onSendMail,
  onReplyMail,
  onForwardMail,
  onOpenAccountSettings,
  onOpenAISettings,
}) => {
  const [draftId, setDraftId] = useState('');
  const [remoteId, setRemoteId] = useState('');
  const [syncedToServer, setSyncedToServer] = useState(false);
  const [accountId, setAccountId] = useState('');
  const [to, setTo] = useState('');
  const [cc, setCc] = useState('');
  const [bcc, setBcc] = useState('');
  const [showBcc, setShowBcc] = useState(false);
  const [subject, setSubject] = useState('');
  const [body, setBody] = useState('');
  const [highImportance, setHighImportance] = useState(false);
  const [aiBarOpen, setAiBarOpen] = useState(false);
  const [aiPrompt, setAiPrompt] = useState('');
  const [aiDrafting, setAiDrafting] = useState(false);
  const [aiInlineError, setAiInlineError] = useState<string | null>(null);
  const [aiConfigured, setAiConfigured] = useState(true);
  const [editorMode, setEditorMode] = useState<EditorViewMode>('write');
  const [attachments, setAttachments] = useState<OutgoingAttachment[]>([]);
  // 续写服务器草稿时保留的附件引用（展示用，发送时由后端按需取回字节）
  const [draftAttachmentRefs, setDraftAttachmentRefs] = useState<DraftAttachmentRef[]>([]);
  const [inlineImages, setInlineImages] = useState<InlineImageEntry[]>([]);
  const [uploadingImage, setUploadingImage] = useState(false);
  const [saving, setSaving] = useState(false);
  const [syncingDraft, setSyncingDraft] = useState(false);
  const [autoSaveState, setAutoSaveState] = useState<'idle' | 'saving' | 'saved'>('idle');
  const [lastSavedTime, setLastSavedTime] = useState('');
  const [sending, setSending] = useState(false);
  const [errorMsg, setErrorMsg] = useState<string | null>(null);
  const [quotedMessage, setQuotedMessage] = useState<MessageDetail | null>(null);
  const [quoteExpanded, setQuoteExpanded] = useState(true);
  const [includeRichSignature, setIncludeRichSignature] = useState(true);

  const textareaRef = useRef<HTMLTextAreaElement>(null);
  const aiPromptInputRef = useRef<HTMLInputElement>(null);
  const imageInputRef = useRef<HTMLInputElement>(null);
  const lastSavedSnapshotRef = useRef<string>('');
  const draftIdRef = useRef<string>('');
  const remoteIdRef = useRef<string>('');
  const autoSaveTimerRef = useRef<number | null>(null);
  // 撰写会话标识：每次打开弹窗 / 切换草稿时递增，用于丢弃跨草稿返回的 AI 生成结果。
  const composeSessionRef = useRef(0);
  // 始终保持最新的账号列表引用，供初始化 effect 在不依赖 accounts 的情况下读取，
  // 避免后台刷新元数据（accounts 数组更新）重新初始化正在编辑的草稿内容。
  const accountsRef = useRef<Account[]>(accounts);
  accountsRef.current = accounts;
  // 最新正文引用：用于 AI 润色回写前确认正文仍与请求发起时一致。
  const bodyRef = useRef(body);
  bodyRef.current = body;

  const mode = composeCtx?.mode ?? 'compose';
  const targetMessageId = composeCtx?.replyToMessageId || composeCtx?.draft?.replyToMessageId;

  const makeSnapshot = (
    accIdVal: string,
    toVal: string,
    ccVal: string,
    bccVal: string,
    subjVal: string,
    bodyVal: string
  ) => JSON.stringify([accIdVal, toVal.trim(), ccVal.trim(), bccVal.trim(), subjVal.trim(), bodyVal]);

  const formatClockTime = (ts: number) => {
    const d = new Date(ts);
    return `${String(d.getHours()).padStart(2, '0')}:${String(d.getMinutes()).padStart(2, '0')}:${String(d.getSeconds()).padStart(2, '0')}`;
  };

  useEffect(() => {
    if (!open) {
      // 关闭弹窗同样开启新会话，使旧草稿在途的 AI 请求结果/错误/loading 状态全部作废，
      // 避免污染重新打开的另一个草稿。
      composeSessionRef.current += 1;
      return;
    }
    // 每次打开弹窗 / 切换草稿开启新的撰写会话，使此前发出的 AI 生成结果作废。
    composeSessionRef.current += 1;
    // 仅在「打开撰写窗口」或「切换草稿」时初始化编辑器内容；不依赖 accounts，
    // 否则后台推送/同步刷新 accounts 会清空用户正在编辑的正文、收件人与主题。
    const currentAccounts = accountsRef.current;
    const activeAccounts = currentAccounts.filter((a) => !a.paused);
    const requestedAcc = currentAccounts.find((a) => a.id === composeCtx?.draft?.accountId);
    const initAcc =
      (requestedAcc && (!requestedAcc.paused || mode !== 'compose')
        ? requestedAcc
        : activeAccounts[0]) ?? currentAccounts[0];
    const initAccId = initAcc?.id || '';
    const initDraftId = composeCtx?.draft?.id || '';
    const initRemoteId = composeCtx?.draft?.remoteId || '';
    const initTo = composeCtx?.draft?.to || '';
    const initCc = composeCtx?.draft?.cc || '';
    const initBcc = composeCtx?.draft?.bcc || '';
    const initSubject = composeCtx?.draft?.subject || '';
    const rawBody = composeCtx?.draft?.body || '';
    const initBody = initDraftId ? rawBody : withSignature(rawBody, initAcc?.signature);

    setDraftId(initDraftId);
    draftIdRef.current = initDraftId;
    setRemoteId(initRemoteId);
    remoteIdRef.current = initRemoteId;
    setSyncedToServer(Boolean(composeCtx?.draft?.syncedToServer));
    setAccountId(initAccId);
    setTo(initTo);
    setCc(initCc);
    setBcc(initBcc);
    setShowBcc(Boolean(initBcc));
    setSubject(initSubject);
    setBody(initBody);
    setEditorMode('write');
    setAttachments([]);
    setDraftAttachmentRefs([...(composeCtx?.draft?.attachments || [])]);
    setInlineImages([]);
    setAutoSaveState('idle');
    setLastSavedTime(
      composeCtx?.draft?.updatedAt ? formatClockTime(composeCtx.draft.updatedAt) : ''
    );
    setErrorMsg(null);
    setHighImportance(false);
    setAiBarOpen(false);
    setAiPrompt('');
    setAiInlineError(null);
    // 新会话开始时重置 AI 生成 loading，避免旧会话请求因会话校验而不再回调 setAiDrafting(false) 导致卡住
    setAiDrafting(false);
    setQuotedMessage(composeCtx?.quotedMessage ?? null);
    setQuoteExpanded(true);
    setIncludeRichSignature(true);
    lastSavedSnapshotRef.current = makeSnapshot(
      initAccId,
      initTo,
      initCc,
      initBcc,
      initSubject,
      initBody
    );
  }, [open, composeCtx]);

  // 打开撰写弹窗时读取一次 AI 配置，供辅助条判断是否展示「未配置」引导（失败时不误报，退化为按需报错）
  useEffect(() => {
    if (!open) return;
    let cancelled = false;
    setAiConfigured(true);
    void mailClient
      .getAIConfig()
      .then((cfg) => {
        if (cancelled) return;
        setAiConfigured(
          Boolean(cfg.enabled && cfg.llmEndpoint.trim() && cfg.llmModel.trim())
        );
      })
      .catch(() => {
        if (!cancelled) setAiConfigured(true);
      });
    return () => {
      cancelled = true;
    };
  }, [open]);

  // 若回复/转发草稿未预先附带原邮件正文，打开弹窗时按需补拉一次以便展示原文与原附件清单
  useEffect(() => {
    if (!open || mode === 'compose' || !targetMessageId || composeCtx?.quotedMessage) return;
    let cancelled = false;
    void mailClient
      .getMessageDetail(targetMessageId)
      .then((detail) => {
        if (!cancelled) setQuotedMessage(detail);
      })
      .catch(() => {});
    return () => {
      cancelled = true;
    };
  }, [open, mode, targetMessageId, composeCtx?.quotedMessage]);

  // 1.5 秒防抖自动静默保存本地草稿，防止误关或崩溃丢字
  useEffect(() => {
    if (!open || sending) return;
    const accIdVal = accountId || accounts[0]?.id || '';
    const curSnapshot = makeSnapshot(accIdVal, to, cc, bcc, subject, body);
    if (curSnapshot === lastSavedSnapshotRef.current) return;

    const hasMeaningfulContent =
      Boolean(to.trim()) ||
      Boolean(cc.trim()) ||
      Boolean(bcc.trim()) ||
      Boolean(subject.trim()) ||
      Boolean(body.trim());
    if (!hasMeaningfulContent) return;

    // 发生新编辑时标记与远端草稿存在本地未同步差异
    setSyncedToServer(false);

    if (autoSaveTimerRef.current) {
      window.clearTimeout(autoSaveTimerRef.current);
    }
    autoSaveTimerRef.current = window.setTimeout(() => {
      setAutoSaveState('saving');
      void onSaveDraft(
        {
          id: draftIdRef.current,
          accountId: accIdVal,
          replyToMessageId: targetMessageId,
          to: to.trim(),
          cc: cc.trim(),
          bcc: bcc.trim(),
          subject: subject.trim(),
          body,
          remoteId: remoteIdRef.current,
          syncedToServer: false,
          updatedAt: Date.now(),
        },
        true
      )
        .then((saved) => {
          draftIdRef.current = saved.id;
          setDraftId(saved.id);
          if (saved.remoteId) {
            remoteIdRef.current = saved.remoteId;
            setRemoteId(saved.remoteId);
          }
          lastSavedSnapshotRef.current = curSnapshot;
          setAutoSaveState('saved');
          setLastSavedTime(formatClockTime(saved.updatedAt || Date.now()));
        })
        .catch(() => {
          setAutoSaveState('idle');
        });
    }, 1500);

    return () => {
      if (autoSaveTimerRef.current) {
        window.clearTimeout(autoSaveTimerRef.current);
        autoSaveTimerRef.current = null;
      }
    };
  }, [open, sending, accountId, accounts, to, cc, bcc, subject, body, targetMessageId, onSaveDraft]);

  // 支持从访达直接拖拽本地文件到打开的撰写弹窗中作为附件
  useEffect(() => {
    if (!open) return;
    return mailClient.onFileDrop((paths) => {
      void mailClient
        .inspectLocalFiles(paths)
        .then((files) => {
          setAttachments((prev) => {
            const existing = new Set(prev.map((f) => f.path));
            return [...prev, ...files.filter((f) => !existing.has(f.path))];
          });
        })
        .catch((err) => {
          setErrorMsg(err instanceof Error ? err.message : '添加拖拽附件失败');
        });
    });
  }, [open]);

  const cidPreviewMap = useMemo(() => {
    const map: Record<string, string> = {};
    for (const img of inlineImages) {
      map[img.contentId] = img.previewDataUrl;
    }
    return map;
  }, [inlineImages]);

  const selectableAccounts = accounts.filter((a) => !a.paused);
  const selectedAccount =
    accounts.find((a) => a.id === accountId) ?? selectableAccounts[0] ?? accounts[0];
  const richSignatureHtml = useMemo(() => {
    const raw = selectedAccount?.signature || '';
    if (!isRichHtmlSignature(raw)) return '';
    return sanitizeSignatureHtml(raw);
  }, [selectedAccount?.signature]);

  const previewHtml = useMemo(() => {
    if (editorMode === 'write') return '';
    const mainHtml = body.trim() ? renderMarkdownToEmailHTML(body, cidPreviewMap) : '';
    const sigHtml =
      includeRichSignature && richSignatureHtml ? wrapSignatureHtmlBlock(richSignatureHtml) : '';
    return `${mainHtml}${sigHtml}`;
  }, [body, cidPreviewMap, editorMode, includeRichSignature, richSignatureHtml]);

  if (!open) return null;

  const isReadOnly = selectedAccount?.readOnlyMode ?? false;
  const isPaused = selectedAccount?.paused ?? false;

  // 在光标处插入或包裹 Markdown 语法
  const applyMarkdownWrap = (before: string, after: string, placeholder: string) => {
    const el = textareaRef.current;
    if (!el) {
      setBody((prev) => `${prev}${before}${placeholder}${after}`);
      return;
    }
    const start = el.selectionStart ?? body.length;
    const end = el.selectionEnd ?? body.length;
    const selected = body.slice(start, end);
    const inner = selected || placeholder;
    const next = body.slice(0, start) + before + inner + after + body.slice(end);
    setBody(next);
    requestAnimationFrame(() => {
      el.focus();
      const selStart = start + before.length;
      el.setSelectionRange(selStart, selStart + inner.length);
    });
  };

  // 为当前选中行或光标所在行添加块级前缀（标题、列表、引用）
  const applyLinePrefix = (prefix: string, placeholder: string) => {
    const el = textareaRef.current;
    if (!el) {
      setBody((prev) => `${prev}\n${prefix}${placeholder}`);
      return;
    }
    const start = el.selectionStart ?? body.length;
    const end = el.selectionEnd ?? body.length;
    const lineStart = body.lastIndexOf('\n', Math.max(0, start - 1)) + 1;
    const selected = body.slice(start, end);

    if (!selected) {
      const insertText = `${prefix}${placeholder}`;
      const next = body.slice(0, start) + (start > lineStart ? '\n' : '') + insertText + body.slice(end);
      const offset = start + (start > lineStart ? 1 : 0) + prefix.length;
      setBody(next);
      requestAnimationFrame(() => {
        el.focus();
        el.setSelectionRange(offset, offset + placeholder.length);
      });
      return;
    }

    const prefixed = selected
      .split('\n')
      .map((line) => `${prefix}${line}`)
      .join('\n');
    const next = body.slice(0, start) + prefixed + body.slice(end);
    setBody(next);
    requestAnimationFrame(() => {
      el.focus();
      el.setSelectionRange(start, start + prefixed.length);
    });
  };

  const insertInlineImageBlob = async (file: Blob, altLabel = '截图') => {
    setUploadingImage(true);
    setErrorMsg(null);
    try {
      const dataUrl = await readFileAsDataUrl(file);
      if (!dataUrl) throw new Error('图片内容为空');
      const mimeType = file.type || 'image/png';
      const saved = await mailClient.savePastedImage(dataUrl, mimeType);
      const cid = `img-${Date.now()}-${Math.random().toString(36).slice(2, 7)}`;
      setInlineImages((prev) => [
        ...prev,
        {
          contentId: cid,
          path: saved.path,
          name: saved.name,
          contentType: saved.contentType,
          previewDataUrl: dataUrl,
        },
      ]);
      const mdTag = `![${altLabel}](cid:${cid})`;
      const el = textareaRef.current;
      if (el) {
        const start = el.selectionStart ?? body.length;
        const end = el.selectionEnd ?? body.length;
        const next = body.slice(0, start) + mdTag + body.slice(end);
        setBody(next);
        requestAnimationFrame(() => {
          el.focus();
          const pos = start + mdTag.length;
          el.setSelectionRange(pos, pos);
        });
      } else {
        setBody((prev) => (prev ? `${prev}\n${mdTag}` : mdTag));
      }
    } catch (err) {
      setErrorMsg(err instanceof Error ? err.message : '插入图片失败');
    } finally {
      setUploadingImage(false);
    }
  };

  const handleTextareaPaste = (e: React.ClipboardEvent<HTMLTextAreaElement>) => {
    const items = Array.from(e.clipboardData?.items || []);
    const imageItem = items.find((item) => item.type.startsWith('image/'));
    if (!imageItem) return;
    const blob = imageItem.getAsFile();
    if (!blob) return;
    e.preventDefault();
    void insertInlineImageBlob(blob, '截图');
  };

  const handleSelectInlineImages = async (e: React.ChangeEvent<HTMLInputElement>) => {
    const files = Array.from(e.target.files || []);
    e.target.value = '';
    for (const file of files) {
      await insertInlineImageBlob(file, file.name.replace(/\.[^.]+$/, '') || '图片');
    }
  };

  const openAiBarWithFocus = () => {
    setAiBarOpen(true);
    requestAnimationFrame(() => aiPromptInputRef.current?.focus());
  };

  const toggleAiBar = () => {
    if (aiBarOpen) {
      setAiBarOpen(false);
      return;
    }
    openAiBarWithFocus();
  };

  const closeAiBar = (returnFocusToEditor = false) => {
    setAiBarOpen(false);
    if (returnFocusToEditor) {
      requestAnimationFrame(() => textareaRef.current?.focus());
    }
  };

  const handleTextareaKeyDown = (e: React.KeyboardEvent<HTMLTextAreaElement>) => {
    if ((e.metaKey || e.ctrlKey) && !e.shiftKey) {
      const k = e.key.toLowerCase();
      if (k === 'b') {
        e.preventDefault();
        applyMarkdownWrap('**', '**', '加粗文字');
      } else if (k === 'i') {
        e.preventDefault();
        applyMarkdownWrap('*', '*', '斜体文字');
      } else if (k === 'j') {
        e.preventDefault();
        toggleAiBar();
      }
    }
  };

  const handlePickAttachments = async () => {
    setErrorMsg(null);
    try {
      const files = await mailClient.pickAttachments();
      if (files.length === 0) return;
      setAttachments((prev) => {
        const existing = new Set(prev.map((f) => f.path));
        return [...prev, ...files.filter((f) => !existing.has(f.path))];
      });
    } catch (err) {
      setErrorMsg(err instanceof Error ? err.message : '选择附件失败');
    }
  };

  // 关闭前若有未落盘的实质修改，静默保存一份到本地草稿，避免误关丢字
  const handleSafeClose = () => {
    if (autoSaveTimerRef.current) {
      window.clearTimeout(autoSaveTimerRef.current);
      autoSaveTimerRef.current = null;
    }
    const accIdVal = selectedAccount?.id || accountId;
    const curSnapshot = makeSnapshot(accIdVal, to, cc, bcc, subject, body);
    const hasMeaningfulContent =
      Boolean(to.trim()) ||
      Boolean(cc.trim()) ||
      Boolean(bcc.trim()) ||
      Boolean(subject.trim()) ||
      Boolean(body.trim());
    if (!sending && hasMeaningfulContent && curSnapshot !== lastSavedSnapshotRef.current) {
      void onSaveDraft(
        {
          id: draftIdRef.current,
          accountId: accIdVal,
          replyToMessageId: targetMessageId,
          to: to.trim(),
          cc: cc.trim(),
          bcc: bcc.trim(),
          subject: subject.trim(),
          body,
          remoteId: remoteIdRef.current,
          syncedToServer: false,
          updatedAt: Date.now(),
        },
        true
      ).catch(() => {});
    }
    onClose();
  };

  const handleSave = async () => {
    if (autoSaveTimerRef.current) {
      window.clearTimeout(autoSaveTimerRef.current);
      autoSaveTimerRef.current = null;
    }
    setSaving(true);
    setErrorMsg(null);
    try {
      const accIdVal = selectedAccount?.id || accountId;
      const saved = await onSaveDraft({
        id: draftIdRef.current,
        accountId: accIdVal,
        replyToMessageId: targetMessageId,
        to: to.trim(),
        cc: cc.trim(),
        bcc: bcc.trim(),
        subject: subject.trim(),
        body,
        remoteId: remoteIdRef.current,
        syncedToServer: false,
        updatedAt: Date.now(),
      });
      draftIdRef.current = saved.id;
      setDraftId(saved.id);
      lastSavedSnapshotRef.current = makeSnapshot(accIdVal, to, cc, bcc, subject, body);
      onClose();
    } catch (err) {
      setErrorMsg(err instanceof Error ? err.message : '保存草稿失败');
    } finally {
      setSaving(false);
    }
  };

  const handleSyncDraft = async () => {
    if (!selectedAccount) {
      setErrorMsg('请先接入一个邮箱账号');
      return;
    }
    if (selectedAccount.readOnlyMode) {
      setErrorMsg('当前账号开启了只读保护模式，草稿仅保存在本地');
      return;
    }
    if (autoSaveTimerRef.current) {
      window.clearTimeout(autoSaveTimerRef.current);
      autoSaveTimerRef.current = null;
    }
    setSyncingDraft(true);
    setErrorMsg(null);
    try {
      const mainHtml = body.trim() ? renderMarkdownToEmailHTML(body) : '';
      const sigHtml =
        includeRichSignature && richSignatureHtml ? wrapSignatureHtmlBlock(richSignatureHtml) : '';
      const bodyHtml = `${mainHtml}${sigHtml}`;
      const synced = await onSyncDraftToServer(
        {
          id: draftIdRef.current,
          accountId: selectedAccount.id,
          replyToMessageId: targetMessageId,
          to: to.trim(),
          cc: cc.trim(),
          bcc: bcc.trim(),
          subject: subject.trim(),
          body,
          remoteId: remoteIdRef.current,
          syncedToServer: true,
          updatedAt: Date.now(),
        },
        bodyHtml
      );
      draftIdRef.current = synced.id;
      setDraftId(synced.id);
      remoteIdRef.current = synced.remoteId || '';
      setRemoteId(synced.remoteId || '');
      setSyncedToServer(Boolean(synced.syncedToServer));
      lastSavedSnapshotRef.current = makeSnapshot(
        selectedAccount.id,
        to,
        cc,
        bcc,
        subject,
        body
      );
      setAutoSaveState('saved');
      setLastSavedTime(formatClockTime(synced.updatedAt || Date.now()));
    } catch (err) {
      setErrorMsg(err instanceof Error ? err.message : '同步草稿到服务器失败');
    } finally {
      setSyncingDraft(false);
    }
  };

  const handleSend = async () => {
    if (!selectedAccount) {
      setErrorMsg('请先接入一个邮箱账号');
      return;
    }
    if (selectedAccount.readOnlyMode) {
      setErrorMsg('当前账号开启了只读保护模式，请先在设置中关闭只读保护');
      return;
    }
    const toList = parseEmailList(to);
    const ccList = parseEmailList(cc);
    const bccList = parseEmailList(bcc);
    const attachmentPaths = attachments.map((a) => a.path);

    if ((mode === 'compose' || mode === 'forward') && toList.length === 0) {
      setErrorMsg('请填写至少一个收件人邮箱');
      return;
    }
    if (mode === 'compose' && !subject.trim()) {
      setErrorMsg('请填写邮件主题');
      return;
    }
    if (mode !== 'forward' && !body.trim() && attachmentPaths.length === 0) {
      setErrorMsg('请填写邮件正文');
      return;
    }

    // 渲染 Markdown 为兼容邮件客户端的内联样式 HTML，仅附带正文中实际引用到的内联截图
    const mainBodyHtml = body.trim() ? renderMarkdownToEmailHTML(body) : '';
    const referencedCids = extractReferencedContentIds(body);
    const activeInlineAttachments: InlineAttachmentInput[] = inlineImages
      .filter((img) => referencedCids.has(img.contentId))
      .map(({ contentId, path, name, contentType }) => ({
        contentId,
        path,
        name,
        contentType,
      }));

    // 若账号配置了富文本签名且已勾选附带，拼接富文本 HTML 并将签名内的 data:image 自动转为标准 cid: 内联附件
    let finalBodyText = body;
    let bodyHtml = mainBodyHtml;
    if (includeRichSignature && richSignatureHtml) {
      const preparedSig = await prepareRichSignatureForSend(richSignatureHtml);
      if (preparedSig.html) {
        bodyHtml = `${mainBodyHtml}${preparedSig.html}`;
      }
      if (preparedSig.plainText) {
        finalBodyText = finalBodyText.trim()
          ? `${finalBodyText.trimEnd()}\n\n--\n${preparedSig.plainText}`
          : `\n\n--\n${preparedSig.plainText}`;
      }
      if (preparedSig.inlineAttachments.length > 0) {
        activeInlineAttachments.push(...preparedSig.inlineAttachments);
      }
    }

    setSending(true);
    setErrorMsg(null);
    if (autoSaveTimerRef.current) {
      window.clearTimeout(autoSaveTimerRef.current);
      autoSaveTimerRef.current = null;
    }
    const activeDraftId = draftIdRef.current || draftId || undefined;
    try {
      if (mode === 'forward' && targetMessageId) {
        await onForwardMail({
          accountId: selectedAccount.id,
          messageId: targetMessageId,
          to: toList,
          cc: ccList,
          bcc: bccList,
          body: finalBodyText,
          bodyHtml,
          attachmentPaths,
          inlineAttachments: activeInlineAttachments,
          draftId: activeDraftId,
        });
      } else if ((mode === 'reply' || mode === 'reply-all') && targetMessageId) {
        await onReplyMail({
          accountId: selectedAccount.id,
          messageId: targetMessageId,
          replyAll: mode === 'reply-all',
          to: toList,
          cc: ccList,
          bcc: bccList,
          subject: subject.trim(),
          body: finalBodyText,
          bodyHtml,
          attachmentPaths,
          inlineAttachments: activeInlineAttachments,
          draftId: activeDraftId,
        });
      } else {
        await onSendMail({
          accountId: selectedAccount.id,
          to: toList,
          cc: ccList,
          bcc: bccList,
          subject: subject.trim(),
          body: finalBodyText,
          bodyHtml,
          importance: highImportance ? 'high' : 'normal',
          attachmentPaths,
          inlineAttachments: activeInlineAttachments,
          draftId: activeDraftId,
        });
      }
      onClose();
    } catch (err) {
      setErrorMsg(err instanceof Error ? err.message : '发送邮件失败');
    } finally {
      setSending(false);
    }
  };

  const handleKeyDown = (e: React.KeyboardEvent) => {
    if ((e.metaKey || e.ctrlKey) && e.key === 'Enter' && !sending && !isReadOnly) {
      e.preventDefault();
      void handleSend();
    }
  };

  const handleRunAIDraft = async (draftMode: 'expand' | 'polish') => {
    // 绑定本次请求归属的撰写会话与发起时的正文快照，返回后若已切换草稿或正文被修改则丢弃结果，
    // 防止把 A 草稿的润色结果误写到 B 草稿并自动保存。
    const requestSession = composeSessionRef.current;
    const requestBody = body;
    setAiDrafting(true);
    setAiInlineError(null);
    try {
      const generated = await mailClient.draftWithAI({
        mode: draftMode,
        instruction: aiPrompt.trim(),
        currentBody: requestBody,
        subject: subject.trim(),
        quotedContext: quotedMessage?.bodyText || quotedMessage?.bodyPreview || '',
      });
      const sameSession =
        composeSessionRef.current === requestSession && bodyRef.current === requestBody;
      if (generated && sameSession) {
        setBody(generated);
        if (draftMode === 'expand') {
          setAiPrompt('');
        }
      }
    } catch (err) {
      // 仅在仍处于同一撰写会话时才把错误展示给用户，避免旧草稿的报错污染新草稿
      if (composeSessionRef.current === requestSession) {
        setAiInlineError(err instanceof Error ? err.message : 'AI 生成草稿失败');
      }
    } finally {
      if (composeSessionRef.current === requestSession) {
        setAiDrafting(false);
      }
    }
  };

  const senderDisplay = selectedAccount
    ? selectedAccount.displayName
      ? `${selectedAccount.displayName} <${selectedAccount.email}>`
      : `${selectedAccount.label} <${selectedAccount.email}>`
    : '未接入账号';

  return (
    <Portal>
      <div
        onClick={handleSafeClose}
        onKeyDown={handleKeyDown}
        style={{ zIndex: Z_LAYER.modal }}
        className="fixed inset-0 flex items-center justify-center bg-zinc-950/25 p-4 backdrop-blur-[4px]"
      >
      <div
        onClick={(e) => e.stopPropagation()}
        className={`glass-capsule flex max-h-[88vh] w-full flex-col rounded-2xl border border-black/[0.08] p-4 transition-[max-width] duration-200 ${
          editorMode === 'split' ? 'max-w-[920px]' : 'max-w-[680px]'
        }`}
      >
        <div className="mb-3 flex shrink-0 items-center justify-between gap-2">
          <div className="flex min-w-0 items-center gap-2 text-[13.5px] font-semibold text-zinc-900">
            {mode === 'reply' ? (
              <Reply className="h-4 w-4 shrink-0 text-blue-600" />
            ) : mode === 'reply-all' ? (
              <ReplyAll className="h-4 w-4 shrink-0 text-blue-600" />
            ) : mode === 'forward' ? (
              <Forward className="h-4 w-4 shrink-0 text-blue-600" />
            ) : (
              <FileEdit className="h-4 w-4 shrink-0 text-blue-600" />
            )}
            <span className="truncate">
              {mode === 'reply'
                ? '回复邮件'
                : mode === 'reply-all'
                  ? '回复全部'
                  : mode === 'forward'
                    ? '转发邮件（保留原正文与原附件）'
                    : '撰写新邮件'}
            </span>
            {autoSaveState === 'saving' ? (
              <span className="inline-flex shrink-0 items-center gap-1 rounded-full bg-zinc-500/10 px-2 py-0.5 text-[10.5px] font-normal text-zinc-500">
                <Loader2 className="h-2.5 w-2.5 animate-spin" />
                <span>自动保存中…</span>
              </span>
            ) : syncedToServer && remoteId ? (
              <span className="inline-flex shrink-0 items-center gap-1 rounded-full bg-emerald-500/10 px-2 py-0.5 text-[10.5px] font-medium text-emerald-700">
                <CheckCircle2 className="h-3 w-3" />
                <span>已同步服务器草稿箱{lastSavedTime ? ` · ${lastSavedTime}` : ''}</span>
              </span>
            ) : lastSavedTime ? (
              <span className="shrink-0 rounded-full bg-zinc-500/10 px-2 py-0.5 text-[10.5px] font-normal text-zinc-500">
                已自动保存 {lastSavedTime}
              </span>
            ) : null}
          </div>
          <button
            onClick={handleSafeClose}
            className="rounded-lg p-1 text-zinc-400 hover:bg-black/[0.05] hover:text-zinc-700"
          >
            <X className="h-4 w-4" />
          </button>
        </div>

        <div className="min-h-0 flex-1 space-y-2 overflow-y-auto pr-0.5">
          {composeCtx?.draft?.source === 'mcp-agent' && (
            <div className="flex items-center gap-2 rounded-xl border border-indigo-500/20 bg-indigo-50/75 px-3 py-1.5 text-[11.5px] text-indigo-900">
              <Sparkles className="h-3.5 w-3.5 shrink-0 text-indigo-600" />
              <span>
                此草稿由本机 Agent
                {composeCtx.draft.sourceAgent ? `（${composeCtx.draft.sourceAgent}）` : ''}
                通过 Local MCP 生成，请核对收件人与正文后再手动发送。
              </span>
            </div>
          )}
          {/* 发件人行 */}
          <div className="flex items-center justify-between gap-2 rounded-xl border border-black/[0.07] bg-zinc-50/85 px-3 py-1.5 text-[12px]">
            <div className="flex min-w-0 flex-1 items-center gap-2">
              <span className="shrink-0 text-zinc-400">发件人</span>
              {selectableAccounts.length > 1 && mode === 'compose' ? (
                <select
                  value={accountId}
                  onChange={(e) => setAccountId(e.target.value)}
                  className="min-w-0 flex-1 bg-transparent font-medium text-zinc-800 focus:outline-none"
                >
                  {selectableAccounts.map((acc) => (
                    <option key={acc.id} value={acc.id}>
                      {acc.displayName ? `${acc.displayName} <${acc.email}>` : `${acc.label} <${acc.email}>`}
                    </option>
                  ))}
                </select>
              ) : (
                <span className="truncate font-medium text-zinc-800">
                  {senderDisplay}
                  {isPaused ? '（已暂停使用）' : ''}
                </span>
              )}
            </div>
            <button
              type="button"
              onClick={() => {
                onClose();
                onOpenAccountSettings();
              }}
              title="在设置中修改发件人姓名与邮件签名"
              className="inline-flex shrink-0 items-center gap-1 rounded-md px-1.5 py-0.5 text-[11px] text-blue-600 hover:bg-blue-500/10"
            >
              <UserPen className="h-3 w-3" />
              <span>姓名/签名</span>
            </button>
          </div>

          <RecipientInput
            label="收件人"
            accountId={selectedAccount?.id || accountId}
            value={to}
            onChange={setTo}
            placeholder="输入姓名或邮箱自动补全…"
            rightSlot={
              !showBcc ? (
                <button
                  type="button"
                  onClick={(e) => {
                    e.stopPropagation();
                    setShowBcc(true);
                  }}
                  className="shrink-0 rounded-md px-1.5 py-0.5 text-[11px] font-medium text-zinc-500 hover:bg-black/[0.05] hover:text-zinc-800"
                >
                  + 密送
                </button>
              ) : null
            }
          />

          <RecipientInput
            label="抄送"
            accountId={selectedAccount?.id || accountId}
            value={cc}
            onChange={setCc}
            placeholder="输入姓名或邮箱（可选）…"
          />

          {showBcc && (
            <RecipientInput
              label="密送"
              accountId={selectedAccount?.id || accountId}
              value={bcc}
              onChange={setBcc}
              placeholder="输入密送邮箱 BCC（可选）…"
            />
          )}

          <input
            value={subject}
            onChange={(e) => setSubject(e.target.value)}
            disabled={mode === 'forward'}
            placeholder="邮件主题…"
            className="w-full rounded-xl border border-black/[0.07] bg-white px-3 py-2 text-[13px] focus:border-blue-400 focus:outline-none disabled:bg-zinc-50 disabled:text-zinc-500"
          />

          {/* Markdown 编辑器容器：轻量格式栏 + 编写/分栏/预览切换 */}
          <div className="overflow-hidden rounded-xl border border-black/[0.07] bg-white focus-within:border-blue-400">
            <div className="flex flex-wrap items-center justify-between gap-2 border-b border-black/[0.06] bg-zinc-50/90 px-2 py-1.5">
              {/* 左侧轻量 Markdown 格式快捷按钮 */}
              <div className="flex items-center gap-0.5">
                <button
                  type="button"
                  disabled={editorMode === 'preview'}
                  onClick={() => applyLinePrefix('## ', '小节标题')}
                  title="标题 (##)"
                  className="rounded-md p-1.5 text-zinc-600 transition hover:bg-black/[0.06] hover:text-zinc-900 disabled:opacity-35"
                >
                  <Heading2 className="h-3.5 w-3.5" />
                </button>
                <button
                  type="button"
                  disabled={editorMode === 'preview'}
                  onClick={() => applyMarkdownWrap('**', '**', '加粗文字')}
                  title="加粗 (⌘B)"
                  className="rounded-md p-1.5 text-zinc-600 transition hover:bg-black/[0.06] hover:text-zinc-900 disabled:opacity-35"
                >
                  <Bold className="h-3.5 w-3.5" />
                </button>
                <button
                  type="button"
                  disabled={editorMode === 'preview'}
                  onClick={() => applyMarkdownWrap('*', '*', '斜体文字')}
                  title="斜体 (⌘I)"
                  className="rounded-md p-1.5 text-zinc-600 transition hover:bg-black/[0.06] hover:text-zinc-900 disabled:opacity-35"
                >
                  <Italic className="h-3.5 w-3.5" />
                </button>
                <span className="mx-1 h-3.5 w-px bg-black/[0.08]" />
                <button
                  type="button"
                  disabled={editorMode === 'preview'}
                  onClick={() => applyLinePrefix('- ', '列表项')}
                  title="无序列表"
                  className="rounded-md p-1.5 text-zinc-600 transition hover:bg-black/[0.06] hover:text-zinc-900 disabled:opacity-35"
                >
                  <List className="h-3.5 w-3.5" />
                </button>
                <button
                  type="button"
                  disabled={editorMode === 'preview'}
                  onClick={() => applyLinePrefix('1. ', '有序列表项')}
                  title="有序列表"
                  className="rounded-md p-1.5 text-zinc-600 transition hover:bg-black/[0.06] hover:text-zinc-900 disabled:opacity-35"
                >
                  <ListOrdered className="h-3.5 w-3.5" />
                </button>
                <button
                  type="button"
                  disabled={editorMode === 'preview'}
                  onClick={() => applyLinePrefix('> ', '引用内容')}
                  title="引用块"
                  className="rounded-md p-1.5 text-zinc-600 transition hover:bg-black/[0.06] hover:text-zinc-900 disabled:opacity-35"
                >
                  <Quote className="h-3.5 w-3.5" />
                </button>
                <button
                  type="button"
                  disabled={editorMode === 'preview'}
                  onClick={() => applyMarkdownWrap('\n```\n', '\n```\n', '代码片段')}
                  title="代码块"
                  className="rounded-md p-1.5 text-zinc-600 transition hover:bg-black/[0.06] hover:text-zinc-900 disabled:opacity-35"
                >
                  <Code className="h-3.5 w-3.5" />
                </button>
                <span className="mx-1 h-3.5 w-px bg-black/[0.08]" />
                <button
                  type="button"
                  disabled={editorMode === 'preview'}
                  onClick={() => applyMarkdownWrap('[', '](https://)', '链接文字')}
                  title="插入链接"
                  className="rounded-md p-1.5 text-zinc-600 transition hover:bg-black/[0.06] hover:text-zinc-900 disabled:opacity-35"
                >
                  <Link2 className="h-3.5 w-3.5" />
                </button>
                <span className="mx-1 h-3.5 w-px bg-black/[0.08]" />
                <button
                  type="button"
                  disabled={editorMode === 'preview' || uploadingImage}
                  onClick={() => imageInputRef.current?.click()}
                  title="插入内联图片（也支持在正文直接 ⌘V 粘贴截图）"
                  className="inline-flex items-center gap-1 rounded-md px-1.5 py-1 text-[11px] font-medium text-zinc-600 transition hover:bg-black/[0.06] hover:text-zinc-900 disabled:opacity-35"
                >
                  {uploadingImage ? (
                    <Loader2 className="h-3.5 w-3.5 animate-spin text-blue-500" />
                  ) : (
                    <ImagePlus className="h-3.5 w-3.5" />
                  )}
                  <span>插图</span>
                </button>
                <input
                  ref={imageInputRef}
                  type="file"
                  accept="image/png,image/jpeg,image/gif,image/webp"
                  multiple
                  onChange={(e) => void handleSelectInlineImages(e)}
                  className="hidden"
                />
              </div>

              {/* 右侧：统一 AI 辅助入口 + 编写 / 分栏 / 预览切换 */}
              <div className="flex items-center gap-1.5">
                <button
                  type="button"
                  disabled={aiDrafting}
                  aria-expanded={aiBarOpen}
                  aria-controls="compose-ai-bar"
                  onClick={toggleAiBar}
                  title="打开 AI 辅助条：按一句话意图扩写或润色当前正文（仅填草稿，不会自动发送；⌘J）"
                  className={`inline-flex h-6 items-center gap-1 rounded-md px-2 text-[11px] font-medium transition disabled:opacity-50 ${
                    aiBarOpen
                      ? 'bg-indigo-600 text-white hover:bg-indigo-700'
                      : 'text-indigo-600 hover:bg-indigo-500/10'
                  }`}
                >
                  {aiDrafting ? (
                    <Loader2 className="h-3 w-3 animate-spin" />
                  ) : (
                    <Sparkles className="h-3 w-3" />
                  )}
                  <span>AI 辅助</span>
                </button>
                <span className="h-3.5 w-px bg-black/[0.08]" aria-hidden="true" />
                <div className="inline-flex items-center rounded-lg bg-black/[0.05] p-0.5 text-[11px]">
                <button
                  type="button"
                  onClick={() => setEditorMode('write')}
                  className={`inline-flex items-center gap-1 rounded-md px-2 py-0.5 font-medium transition ${
                    editorMode === 'write'
                      ? 'bg-white text-zinc-900 shadow-xs'
                      : 'text-zinc-500 hover:text-zinc-800'
                  }`}
                >
                  <PenLine className="h-3 w-3" />
                  <span>编写</span>
                </button>
                <button
                  type="button"
                  onClick={() => setEditorMode('split')}
                  className={`inline-flex items-center gap-1 rounded-md px-2 py-0.5 font-medium transition ${
                    editorMode === 'split'
                      ? 'bg-white text-zinc-900 shadow-xs'
                      : 'text-zinc-500 hover:text-zinc-800'
                  }`}
                >
                  <Columns2 className="h-3 w-3" />
                  <span>分栏</span>
                </button>
                <button
                  type="button"
                  onClick={() => setEditorMode('preview')}
                  className={`inline-flex items-center gap-1 rounded-md px-2 py-0.5 font-medium transition ${
                    editorMode === 'preview'
                      ? 'bg-white text-zinc-900 shadow-xs'
                      : 'text-zinc-500 hover:text-zinc-800'
                  }`}
                >
                  <Eye className="h-3 w-3" />
                  <span>预览</span>
                </button>
                </div>
              </div>
            </div>

            {aiBarOpen && (
              <div id="compose-ai-bar" className="border-b border-indigo-500/15 bg-indigo-50/55 px-2.5 py-2">
                <div className="flex flex-wrap items-center gap-1.5">
                <Wand2 className="h-3.5 w-3.5 shrink-0 text-indigo-600" />
                <input
                  ref={aiPromptInputRef}
                  value={aiPrompt}
                  onChange={(e) => setAiPrompt(e.target.value)}
                  onKeyDown={(e) => {
                    if (e.nativeEvent.isComposing) return;
                    if (e.key === 'Escape') {
                      e.preventDefault();
                      e.stopPropagation();
                      closeAiBar(true);
                      return;
                    }
                    if (e.key === 'Enter' && aiPrompt.trim() && !aiDrafting) {
                      e.preventDefault();
                      void handleRunAIDraft('expand');
                    }
                  }}
                  placeholder="输入一句话意图（如：礼貌同意并确认周三下午 3 点评审）…"
                  className="min-w-[200px] flex-1 rounded-lg border border-indigo-500/20 bg-white px-2.5 py-1 text-[12px] text-zinc-800 outline-none focus:border-indigo-500/45"
                />
                <button
                  type="button"
                  disabled={aiDrafting || !aiPrompt.trim()}
                  onClick={() => void handleRunAIDraft('expand')}
                  className="inline-flex h-7 items-center gap-1 rounded-lg bg-indigo-600 px-2.5 text-[11.5px] font-medium text-white transition hover:bg-indigo-700 disabled:opacity-40"
                >
                  {aiDrafting ? <Loader2 className="h-3 w-3 animate-spin" /> : null}
                  <span>扩写草稿</span>
                </button>
                <button
                  type="button"
                  disabled={aiDrafting || !body.trim()}
                  onClick={() => void handleRunAIDraft('polish')}
                  className="inline-flex h-7 items-center gap-1 rounded-lg border border-indigo-500/25 bg-white px-2.5 text-[11.5px] font-medium text-indigo-700 transition hover:bg-indigo-50 disabled:opacity-40"
                >
                  <span>润色正文</span>
                </button>
                <button
                  type="button"
                  onClick={() => closeAiBar(true)}
                  title="收起 AI 辅助 (Esc)"
                  aria-label="收起 AI 辅助"
                  className="ml-auto rounded-md p-1 text-indigo-500/70 transition hover:bg-indigo-500/10 hover:text-indigo-700 disabled:opacity-40"
                >
                  <X className="h-3.5 w-3.5" />
                </button>
                </div>
                {!aiConfigured && (
                  <div className="mt-1.5 flex flex-wrap items-center justify-between gap-2 rounded-lg border border-amber-500/20 bg-amber-50/75 px-2.5 py-1.5 text-[11px] text-amber-900">
                    <span className="inline-flex min-w-0 items-center gap-1">
                      <Sparkles className="h-3 w-3 shrink-0 text-amber-600" />
                      <span>AI 助手尚未配置或未启用，配置后即可一键扩写与润色；手动写信不受影响。</span>
                    </span>
                    <button
                      type="button"
                      onClick={() => {
                        handleSafeClose();
                        (onOpenAISettings ?? onOpenAccountSettings)();
                      }}
                      className="shrink-0 font-medium text-blue-700 hover:underline"
                    >
                      前往 AI 设置
                    </button>
                  </div>
                )}
                {aiInlineError && (
                  <div
                    role="alert"
                    className="mt-1.5 flex flex-wrap items-center justify-between gap-2 rounded-lg border border-rose-500/20 bg-rose-50/75 px-2.5 py-1.5 text-[11px] text-rose-700"
                  >
                    <span className="min-w-0">{aiInlineError}</span>
                    <button
                      type="button"
                      onClick={() => {
                        handleSafeClose();
                        (onOpenAISettings ?? onOpenAccountSettings)();
                      }}
                      className="shrink-0 font-medium text-blue-700 hover:underline"
                    >
                      前往 AI 设置
                    </button>
                  </div>
                )}
              </div>
            )}

            <div
              className={`grid ${
                editorMode === 'split' ? 'grid-cols-2 divide-x divide-black/[0.06]' : 'grid-cols-1'
              }`}
            >
              {editorMode !== 'preview' && (
                <textarea
                  ref={textareaRef}
                  rows={10}
                  value={body}
                  onChange={(e) => setBody(e.target.value)}
                  onPaste={handleTextareaPaste}
                  onKeyDown={handleTextareaKeyDown}
                  placeholder={
                    mode === 'compose'
                      ? '支持 Markdown 排版（标题 / 列表 / 加粗 / 代码块 / 表格），直接 ⌘V 粘贴截图；发送时将自动渲染为富文本 HTML…'
                      : mode === 'forward'
                        ? '补充转发说明（支持 Markdown 与 ⌘V 截图，服务器会自动附带原邮件正文与原附件）…'
                        : '编写回复内容（支持 Markdown 与 ⌘V 截图，发送时将自动渲染为富文本 HTML）…'
                  }
                  style={{
                    fontFamily: 'var(--aura-reader-font)',
                    fontSize: 'var(--aura-reader-size)',
                    lineHeight: 'var(--aura-reader-lh)',
                  }}
                  className={`${
                    mode !== 'compose' && quotedMessage && quoteExpanded ? 'h-[180px]' : 'h-[250px]'
                  } w-full resize-none bg-white px-3 py-2.5 text-zinc-800 focus:outline-none`}
                />
              )}

              {editorMode !== 'write' && (
                <div
                  className={`${
                    mode !== 'compose' && quotedMessage && quoteExpanded ? 'h-[180px]' : 'h-[250px]'
                  } overflow-y-auto bg-zinc-50/40 px-4 py-3`}
                >
                  {previewHtml ? (
                    <div
                      // renderMarkdownToEmailHTML 与 sanitizeSignatureHtml 已做严格安全清洗
                      dangerouslySetInnerHTML={{ __html: previewHtml }}
                    />
                  ) : (
                    <div className="flex h-full items-center justify-center text-[12px] text-zinc-400">
                      输入 Markdown 正文后即可在此预览发信效果
                    </div>
                  )}
                </div>
              )}
            </div>

            {/* 富文本邮件签名可视化预览区（发信时自动渲染附带，可单封邮件一键开关） */}
            {richSignatureHtml && (
              <div className="border-t border-black/[0.06] bg-white/95 px-3 py-2">
                <div className="mb-1 flex items-center justify-between gap-2">
                  <label className="inline-flex cursor-pointer items-center gap-1.5 text-[11px] font-medium text-zinc-500 hover:text-zinc-800">
                    <input
                      type="checkbox"
                      checked={includeRichSignature}
                      onChange={(e) => setIncludeRichSignature(e.target.checked)}
                      className="h-3.5 w-3.5 rounded border-zinc-300 accent-blue-600"
                    />
                    <span>附带富文本签名</span>
                  </label>
                  <button
                    type="button"
                    onClick={onOpenAccountSettings}
                    className="text-[10.5px] text-zinc-400 hover:text-blue-600"
                  >
                    编辑签名
                  </button>
                </div>
                {includeRichSignature && (
                  <div
                    className="max-h-[120px] overflow-y-auto rounded-lg border border-black/[0.04] bg-zinc-50/40 px-3 py-2"
                    // richSignatureHtml 已通过 DOMParser 白名单严格清洗脚本与事件属性
                    dangerouslySetInnerHTML={{ __html: richSignatureHtml }}
                  />
                )}
              </div>
            )}

            {/* 回复 / 转发的原邮件引用正文（仅作对照与发送效果预览，最终由 Exchange 服务端原生附带，避免重复拼接） */}
            {mode !== 'compose' && quotedMessage && (
              <div className="border-t border-black/[0.06] bg-zinc-50/75">
                <div className="flex flex-wrap items-center justify-between gap-2 px-3 py-1.5">
                  <button
                    type="button"
                    onClick={() => setQuoteExpanded((v) => !v)}
                    className="inline-flex min-w-0 items-center gap-1.5 text-[11px] font-medium text-zinc-600 hover:text-zinc-900"
                  >
                    {quoteExpanded ? (
                      <ChevronDown className="h-3.5 w-3.5 shrink-0 text-zinc-400" />
                    ) : (
                      <ChevronRight className="h-3.5 w-3.5 shrink-0 text-zinc-400" />
                    )}
                    <span className="truncate">
                      {mode === 'forward'
                        ? '原邮件正文（发送转发时服务器将自动附带以下原文与原附件）'
                        : '原邮件正文（发送回复时服务器将自动附带以下原文；回复不含原附件）'}
                    </span>
                  </button>
                  <button
                    type="button"
                    onClick={() => {
                      const rawText = (quotedMessage.bodyText || quotedMessage.bodyPreview || '').trim();
                      if (!rawText) return;
                      const quotedLines = rawText
                        .split(/\r?\n/)
                        .slice(0, 40)
                        .map((line) => `> ${line}`)
                        .join('\n');
                      const header = `> 在 ${formatFullDateTime(quotedMessage.receivedAt)}，${quotedMessage.senderName || quotedMessage.senderEmail} 写道：\n`;
                      setBody((prev) => `${prev ? prev.trimEnd() + '\n\n' : ''}${header}${quotedLines}\n`);
                    }}
                    title="将原邮件纯文本按引用块插入上方编辑器，便于逐段点评"
                    className="shrink-0 rounded-md border border-black/[0.08] bg-white px-2 py-0.5 text-[10.5px] font-medium text-zinc-600 transition hover:border-blue-300 hover:text-blue-700"
                  >
                    插入引用片段
                  </button>
                </div>

                {quoteExpanded && (
                  <div className="border-t border-black/[0.05] bg-white/80 px-3 py-2">
                    <div className="mb-1.5 flex flex-wrap items-center gap-x-3 gap-y-0.5 text-[11px] text-zinc-500">
                      <span>
                        发件人：
                        <strong className="font-medium text-zinc-700">
                          {quotedMessage.senderName || quotedMessage.senderEmail}
                        </strong>
                        {quotedMessage.senderEmail ? ` <${quotedMessage.senderEmail}>` : ''}
                      </span>
                      <span>时间：{formatFullDateTime(quotedMessage.receivedAt)}</span>
                      <span>主题：{quotedMessage.subject}</span>
                    </div>
                    {quotedMessage.bodyType === 'html' && quotedMessage.bodyHtml ? (
                      <iframe
                        title="原邮件引用正文"
                        sandbox=""
                        srcDoc={`<!doctype html><html><head><meta charset="utf-8"><meta http-equiv="Content-Security-Policy" content="default-src 'none'; img-src data:; style-src 'unsafe-inline';"><style>body{margin:0;padding:6px 10px;font-family:-apple-system,BlinkMacSystemFont,'SF Pro Text','PingFang SC',sans-serif;font-size:12.5px;line-height:1.6;color:#52525b;border-left:2px solid #e4e4e7;word-break:break-word;}img{max-width:100%;height:auto;}table{max-width:100%!important;}</style></head><body>${sanitizeMailHtml(quotedMessage.bodyHtml)}</body></html>`}
                        className="h-[155px] w-full rounded-lg border border-black/[0.05] bg-zinc-50/40"
                      />
                    ) : (
                      <div className="max-h-[155px] overflow-y-auto rounded-lg border-l-2 border-zinc-200 bg-zinc-50/50 px-3 py-2 text-[12px] leading-relaxed whitespace-pre-wrap text-zinc-600 select-text">
                        {quotedMessage.bodyText || quotedMessage.bodyPreview || '（原邮件无文本内容）'}
                      </div>
                    )}
                  </div>
                )}
              </div>
            )}

            <div className="flex items-center justify-between border-t border-black/[0.05] bg-zinc-50/60 px-3 py-1 text-[10.5px] text-zinc-400">
              <span>支持 Markdown 格式与 ⌘V 粘贴截图，发送时以渲染后的富文本 HTML 发出</span>
              {inlineImages.length > 0 && (
                <span className="text-blue-600">已插入 {inlineImages.length} 张内联图</span>
              )}
            </div>
          </div>

          {/* 转发自动保留的原邮件附件 + 用户新添加的本地附件 */}
          {(() => {
            const origAtts =
              mode === 'forward'
                ? (quotedMessage?.attachments || []).filter((a) => !a.isInline)
                : [];
            if (origAtts.length === 0 && attachments.length === 0 && draftAttachmentRefs.length === 0) return null;
            return (
              <div className="flex flex-wrap gap-1.5 rounded-xl border border-black/[0.06] bg-zinc-50/80 p-2">
                {draftAttachmentRefs.map((att, idx) => (
                  <span
                    key={`draft-att-${att.remoteId || att.name}-${idx}`}
                    title="原服务器草稿附件：发送时按需取回并随信发出"
                    className="inline-flex items-center gap-1.5 rounded-lg border border-blue-500/20 bg-blue-50/80 px-2 py-1 text-[11.5px] text-blue-800"
                  >
                    <Paperclip className="h-3 w-3 text-blue-600" />
                    <span className="max-w-[180px] truncate font-medium">{att.name}</span>
                    {att.sizeBytes ? (
                      <span className="text-[10.5px] tabular-nums text-blue-600/80">
                        {formatBytes(att.sizeBytes)}
                      </span>
                    ) : null}
                    <span className="rounded bg-blue-600/10 px-1 py-0.2 text-[9.5px] font-medium text-blue-700">
                      草稿附件 · 自动保留
                    </span>
                  </span>
                ))}
                {origAtts.map((att) => (
                  <span
                    key={`orig-${att.id}`}
                    title="原邮件附件：转发时将由服务器自动完整保留并随信发出"
                    className="inline-flex items-center gap-1.5 rounded-lg border border-blue-500/20 bg-blue-50/80 px-2 py-1 text-[11.5px] text-blue-800"
                  >
                    <Paperclip className="h-3 w-3 text-blue-600" />
                    <span className="max-w-[180px] truncate font-medium">{att.name}</span>
                    <span className="text-[10.5px] tabular-nums text-blue-600/80">
                      {formatBytes(att.sizeBytes)}
                    </span>
                    <span className="rounded bg-blue-600/10 px-1 py-0.2 text-[9.5px] font-medium text-blue-700">
                      原附件 · 自动保留
                    </span>
                  </span>
                ))}
                {attachments.map((att) => (
                  <span
                    key={att.path}
                    className="inline-flex items-center gap-1.5 rounded-lg border border-black/[0.07] bg-white px-2 py-1 text-[11.5px] text-zinc-700"
                  >
                    <Paperclip className="h-3 w-3 text-blue-500" />
                    <span className="max-w-[180px] truncate font-medium">{att.name}</span>
                    <span className="text-[10.5px] tabular-nums text-zinc-400">
                      {formatBytes(att.sizeBytes)}
                    </span>
                    <button
                      type="button"
                      onClick={() =>
                        setAttachments((prev) => prev.filter((item) => item.path !== att.path))
                      }
                      className="rounded p-0.5 text-zinc-400 hover:bg-black/[0.06] hover:text-zinc-700"
                    >
                      <X className="h-3 w-3" />
                    </button>
                  </span>
                ))}
              </div>
            );
          })()}
        </div>

        {errorMsg && (
          <div className="mt-2.5 flex shrink-0 items-start gap-1.5 rounded-xl border border-rose-500/20 bg-rose-50 px-3 py-2 text-[11.5px] text-rose-700">
            <ShieldAlert className="mt-0.5 h-3.5 w-3.5 shrink-0" />
            <span>{errorMsg}</span>
          </div>
        )}

        <div className="mt-3 flex shrink-0 items-center justify-between gap-2">
          <div className="flex items-center gap-2">
            <button
              type="button"
              disabled={sending || saving}
              onClick={() => void handlePickAttachments()}
              title="选择本地文件作为附件（也支持直接从访达拖入窗口）"
              className="inline-flex items-center gap-1 rounded-xl border border-black/[0.08] bg-white px-2.5 py-1.5 text-[12px] font-medium text-zinc-700 transition hover:bg-zinc-50"
            >
              <Paperclip className="h-3.5 w-3.5 text-zinc-500" />
              <span>添加附件</span>
            </button>
            {mode === 'compose' && (
              <button
                type="button"
                disabled={sending || saving}
                onClick={() => setHighImportance((v) => !v)}
                title="标记为高重要性邮件（接收方将看到红色感叹号提示）"
                className={`inline-flex items-center gap-1 rounded-xl border px-2.5 py-1.5 text-[12px] font-medium transition ${
                  highImportance
                    ? 'border-rose-500/30 bg-rose-50 text-rose-700'
                    : 'border-black/[0.08] bg-white text-zinc-600 hover:bg-zinc-50'
                }`}
              >
                <span className="font-bold">!</span>
                <span>{highImportance ? '高重要' : '标为重要'}</span>
              </button>
            )}
            {isReadOnly && (
              <span className="inline-flex items-center gap-1 text-[11px] text-amber-700">
                <Lock className="h-3.5 w-3.5 shrink-0" />
                <span>只读锁定中</span>
              </span>
            )}
          </div>

          <div className="flex items-center gap-2">
            <button
              type="button"
              disabled={syncingDraft || saving || sending || isReadOnly || isPaused || !selectedAccount}
              onClick={() => void handleSyncDraft()}
              title={
                isPaused
                  ? '该账号已暂停使用，草稿仅保存在本地'
                  : isReadOnly
                    ? '只读模式下仅可保存在本地草稿'
                    : '将当前草稿同步至 Exchange/Outlook 服务器「草稿」文件夹（可在手机/网页端继续编辑）'
              }
              className="inline-flex items-center gap-1 rounded-xl border border-black/[0.08] bg-white px-2.5 py-1.5 text-[12px] font-medium text-zinc-700 transition hover:bg-zinc-50 disabled:cursor-not-allowed disabled:opacity-50"
            >
              {syncingDraft ? (
                <Loader2 className="h-3.5 w-3.5 animate-spin text-blue-500" />
              ) : syncedToServer && remoteId ? (
                <CheckCircle2 className="h-3.5 w-3.5 text-emerald-600" />
              ) : (
                <CloudUpload className="h-3.5 w-3.5 text-blue-500" />
              )}
              <span>
                {syncingDraft
                  ? '同步中…'
                  : syncedToServer && remoteId
                    ? '更新云端草稿'
                    : '同步服务器草稿'}
              </span>
            </button>
            <button
              disabled={saving || sending || syncingDraft}
              onClick={handleSave}
              className="inline-flex items-center gap-1 rounded-xl border border-black/[0.08] bg-white px-3 py-1.5 text-[12px] font-medium text-zinc-700 transition hover:bg-zinc-50 disabled:opacity-50"
            >
              <Save className="h-3.5 w-3.5" />
              <span>{saving ? '保存中…' : '存草稿'}</span>
            </button>
            <button
              disabled={sending || saving || syncingDraft || isReadOnly || isPaused || !selectedAccount}
              onClick={handleSend}
              className="inline-flex items-center gap-1.5 rounded-xl bg-blue-600 px-4 py-1.5 text-[12.5px] font-medium text-white transition hover:bg-blue-700 disabled:cursor-not-allowed disabled:opacity-50"
            >
              {sending ? (
                <Loader2 className="h-3.5 w-3.5 animate-spin" />
              ) : (
                <Send className="h-3.5 w-3.5" />
              )}
              <span>{sending ? '发送中…' : mode === 'forward' ? '发送转发' : '发送邮件'}</span>
            </button>
          </div>
        </div>
      </div>
      </div>
    </Portal>
  );
};
