import { InlineAttachmentInput, mailClient } from '../services/mailClient';

const BLOCKED_TAGS = new Set([
  'script',
  'style',
  'iframe',
  'object',
  'embed',
  'form',
  'input',
  'button',
  'textarea',
  'select',
  'meta',
  'link',
  'title',
  'base',
  'head',
]);

/** 判断账号签名是否为富文本 HTML（兼容旧版纯文本签名）。 */
export function isRichHtmlSignature(raw?: string): boolean {
  const s = (raw || '').trim();
  if (!s) return false;
  return /<\s*(div|p|span|b|strong|i|em|u|br|img|a|table|tr|td|th|font|hr|ul|ol|li|h[1-6])\b/i.test(
    s
  );
}

/**
 * 清洗从 Apple Mail / Outlook / Word / 网页复制来的富文本 HTML 签名：
 * 保留字体、颜色、字号、加粗、链接、表格与安全图片（data:image / https / http），
 * 严格移除脚本、内联事件处理器和危险协议，避免 XSS 与样式污染。
 */
export function sanitizeSignatureHtml(rawHtml: string): string {
  const trimmed = (rawHtml || '').trim();
  if (!trimmed) return '';

  const parser = new DOMParser();
  const doc = parser.parseFromString(`<div>${trimmed}</div>`, 'text/html');
  const root = doc.body.firstElementChild;
  if (!root) return '';

  const cleanNode = (node: Element) => {
    const children = Array.from(node.children);
    for (const child of children) {
      const tag = child.tagName.toLowerCase();
      if (BLOCKED_TAGS.has(tag)) {
        child.remove();
        continue;
      }
      // 清理危险属性
      for (const attr of Array.from(child.attributes)) {
        const name = attr.name.toLowerCase();
        const val = attr.value.trim();
        if (name.startsWith('on') || name === 'srcdoc') {
          child.removeAttribute(attr.name);
          continue;
        }
        if (name === 'href') {
          if (!/^(https?:|mailto:|tel:)/i.test(val)) {
            child.removeAttribute(attr.name);
          }
          continue;
        }
        if (name === 'src') {
          if (!/^(data:image\/(png|jpeg|jpg|gif|webp);base64,|https?:\/\/)/i.test(val)) {
            child.removeAttribute(attr.name);
          }
          continue;
        }
        if (name === 'style') {
          // 剔除 expression() / javascript: 等危险 CSS
          if (/expression\s*\(|javascript:|url\s*\(\s*['"]?\s*javascript:/i.test(val)) {
            child.removeAttribute(attr.name);
          }
        }
      }
      if (tag === 'img' && !child.getAttribute('src')) {
        child.remove();
        continue;
      }
      cleanNode(child);
    }
  };

  cleanNode(root);
  return root.innerHTML.trim();
}

/** 将富文本签名转为整洁的纯文本（用于 text/plain 邮件回退部分）。 */
export function signatureHtmlToPlainText(raw?: string): string {
  const s = (raw || '').trim();
  if (!s) return '';
  if (!isRichHtmlSignature(s)) return s;
  const parser = new DOMParser();
  const doc = parser.parseFromString(`<div>${s}</div>`, 'text/html');
  const root = doc.body.firstElementChild as HTMLElement | null;
  if (!root) return s;
  // 把块级结束与 <br> 转为换行，保留清晰行结构
  root.querySelectorAll('br').forEach((br) => br.replaceWith('\n'));
  root.querySelectorAll('div, p, li, tr').forEach((el) => {
    el.append('\n');
  });
  return (root.textContent || '')
    .replace(/\u00a0/g, ' ')
    .replace(/\n{3,}/g, '\n\n')
    .trim();
}

/** 构造用于展示或发信的富文本签名包裹块（自带柔和顶部留白）。 */
export function wrapSignatureHtmlBlock(rawSignatureHtml: string): string {
  const clean = sanitizeSignatureHtml(rawSignatureHtml);
  if (!clean) return '';
  return `<div style="margin-top:18px;padding-top:10px;border-top:1px solid #f0f0f2;">${clean}</div>`;
}

/**
 * 发信前提取富文本签名中内嵌的 `data:image/...;base64,...` 图片，
 * 落盘并通过后端转为标准 `cid:` 内联附件，保证 Outlook / Apple Mail / 手机端原生显示不丢图。
 */
export async function prepareRichSignatureForSend(rawSignatureHtml: string): Promise<{
  html: string;
  plainText: string;
  inlineAttachments: InlineAttachmentInput[];
}> {
  const clean = sanitizeSignatureHtml(rawSignatureHtml);
  if (!clean) {
    return { html: '', plainText: '', inlineAttachments: [] };
  }
  const plainText = signatureHtmlToPlainText(clean);

  const parser = new DOMParser();
  const doc = parser.parseFromString(`<div>${clean}</div>`, 'text/html');
  const root = doc.body.firstElementChild;
  if (!root) {
    return { html: wrapSignatureHtmlBlock(clean), plainText, inlineAttachments: [] };
  }

  const inlineAttachments: InlineAttachmentInput[] = [];
  const imgs = Array.from(root.querySelectorAll('img'));
  let seq = 0;
  for (const img of imgs) {
    const src = (img.getAttribute('src') || '').trim();
    const match = src.match(/^data:(image\/(?:png|jpeg|jpg|gif|webp));base64,(.+)$/i);
    if (!match) continue;
    const mimeType = match[1].toLowerCase();
    try {
      const saved = await mailClient.savePastedImage(src, mimeType);
      seq += 1;
      const cid = `aura-sig-${Date.now()}-${seq}@auramail.local`;
      img.setAttribute('src', `cid:${cid}`);
      inlineAttachments.push({
        contentId: cid,
        path: saved.path,
        name: saved.name,
        contentType: saved.contentType,
      });
    } catch {
      // 单张签名图落盘失败时保留原 data URI，不阻断发信
    }
  }

  return {
    html: `<div style="margin-top:18px;padding-top:10px;border-top:1px solid #f0f0f2;">${root.innerHTML.trim()}</div>`,
    plainText,
    inlineAttachments,
  };
}
