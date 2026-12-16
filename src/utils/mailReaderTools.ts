import { formatBytes, formatFullDateTime, MessageDetail } from '../services/mailClient';
import {
  loadTypographySettings,
  MONO_STACK,
  resolveReaderFontStack,
  TypographySettings,
} from '../services/typography';

function escapeHtml(raw: string): string {
  return raw
    .replace(/&/g, '&amp;')
    .replace(/</g, '&lt;')
    .replace(/>/g, '&gt;')
    .replace(/"/g, '&quot;')
    .replace(/'/g, '&#39;');
}

/** 清理潜在脚本标签与内联事件处理器，保持与沙箱 CSP 双重隔离。 */
export function sanitizeMailHtml(rawHtml: string): string {
  return rawHtml
    .replace(/<script\b[^<]*(?:(?!<\/script>)<[^<]*)*<\/script>/gi, '')
    .replace(/\son[a-z]+\s*=\s*(?:"[^"]*"|'[^']*'|[^\s>]+)/gi, '');
}

/**
 * 在离线 DOM 中安全遍历文本节点，为关键词注入 `<mark>` 高亮与锚点 ID。
 * 全程不执行脚本，不破坏原有 HTML 结构与表格布局。
 */
export function highlightHtmlForFind(
  sanitizedHtml: string,
  rawQuery: string,
  activeIndex: number
): { html: string; count: number } {
  const query = rawQuery.trim();
  if (!query) {
    return { html: sanitizedHtml, count: 0 };
  }

  const parser = new DOMParser();
  const doc = parser.parseFromString(`<div>${sanitizedHtml}</div>`, 'text/html');
  const root = doc.body.firstElementChild;
  if (!root) {
    return { html: sanitizedHtml, count: 0 };
  }

  const lowerQuery = query.toLowerCase();
  const queryLen = query.length;
  const walker = doc.createTreeWalker(root, NodeFilter.SHOW_TEXT, {
    acceptNode(node) {
      const parentTag = node.parentElement?.tagName.toLowerCase();
      if (parentTag === 'style' || parentTag === 'script' || parentTag === 'noscript') {
        return NodeFilter.FILTER_REJECT;
      }
      if (!node.nodeValue || !node.nodeValue.toLowerCase().includes(lowerQuery)) {
        return NodeFilter.FILTER_SKIP;
      }
      return NodeFilter.FILTER_ACCEPT;
    },
  });

  const textNodes: Text[] = [];
  let cur = walker.nextNode();
  while (cur) {
    textNodes.push(cur as Text);
    cur = walker.nextNode();
  }

  let total = 0;
  const marks: HTMLElement[] = [];

  for (const textNode of textNodes) {
    const val = textNode.nodeValue || '';
    const lowerVal = val.toLowerCase();
    let cursor = 0;
    let matchIdx = lowerVal.indexOf(lowerQuery, cursor);
    if (matchIdx === -1) continue;

    const frag = doc.createDocumentFragment();
    while (matchIdx !== -1) {
      if (matchIdx > cursor) {
        frag.appendChild(doc.createTextNode(val.slice(cursor, matchIdx)));
      }
      const mark = doc.createElement('mark');
      mark.className = 'aura-find-hit';
      mark.id = `aura-find-${total}`;
      mark.textContent = val.slice(matchIdx, matchIdx + queryLen);
      frag.appendChild(mark);
      marks.push(mark);
      total += 1;

      cursor = matchIdx + queryLen;
      matchIdx = lowerVal.indexOf(lowerQuery, cursor);
    }
    if (cursor < val.length) {
      frag.appendChild(doc.createTextNode(val.slice(cursor)));
    }
    textNode.parentNode?.replaceChild(frag, textNode);
  }

  if (total > 0) {
    const normalizedIdx = ((activeIndex % total) + total) % total;
    marks[normalizedIdx]?.classList.add('aura-find-active');
  }

  return { html: root.innerHTML, count: total };
}

/** 构造带完整信头与正文的打印文档 HTML，用于唤起 macOS 原生打印面板（含存为 PDF）。 */
export function buildPrintableMailHtml(
  detail: MessageDetail,
  allowRemoteImages: boolean,
  typography?: TypographySettings
): string {
  const typo = typography ?? loadTypographySettings();
  const readerFont = resolveReaderFontStack(typo);
  const readerSize = typo.readerFontSize;
  const readerLineHeight = typo.readerLineHeight;
  const csp = allowRemoteImages
    ? "default-src 'none'; img-src https: http: data: cid:; style-src 'unsafe-inline'; font-src data: https:;"
    : "default-src 'none'; img-src data:; style-src 'unsafe-inline';";

  const toText = (detail.to || [])
    .map((r) => (r.name && r.name !== r.email ? `${r.name} <${r.email}>` : r.email || r.name))
    .filter(Boolean)
    .join('、');
  const ccText = (detail.cc || [])
    .map((r) => (r.name && r.name !== r.email ? `${r.name} <${r.email}>` : r.email || r.name))
    .filter(Boolean)
    .join('、');
  const visibleAttachments = (detail.attachments || []).filter((a) => !a.isInline);
  const attText = visibleAttachments
    .map((a) => `${a.name} (${formatBytes(a.sizeBytes)})`)
    .join('、');

  const bodyContent =
    detail.bodyType === 'html' && detail.bodyHtml
      ? sanitizeMailHtml(detail.bodyHtml)
      : `<pre style="margin:0;font-family:${readerFont};font-size:${readerSize}px;line-height:${readerLineHeight};white-space:pre-wrap;color:#18181b;">${escapeHtml(
          detail.bodyText || detail.bodyPreview || '（此邮件无正文内容）'
        )}</pre>`;

  return `<!doctype html>
<html>
<head>
<meta charset="utf-8" />
<meta http-equiv="Content-Security-Policy" content="${csp}" />
<title>${escapeHtml(detail.subject || 'Aura Mail')}</title>
<style>
  @page { margin: 16mm 14mm; }
  html, body {
    margin: 0;
    padding: 0;
    font-family: ${readerFont};
    font-size: ${readerSize}px;
    line-height: ${readerLineHeight};
    color: #18181b;
    background: #ffffff;
    word-break: break-word;
  }
  @media screen and (min-resolution: 2dppx) {
    html, body {
      -webkit-font-smoothing: antialiased;
      -moz-osx-font-smoothing: grayscale;
    }
  }
  .mail-print-header {
    padding-bottom: 14px;
    margin-bottom: 18px;
    border-bottom: 1px solid #d4d4d8;
  }
  .mail-print-subject {
    margin: 0 0 10px;
    font-size: 19px;
    font-weight: 600;
    line-height: 1.35;
    color: #09090b;
  }
  .mail-print-meta {
    width: 100%;
    border-collapse: collapse;
    font-size: 12.5px;
    color: #3f3f46;
  }
  .mail-print-meta td {
    padding: 2px 0;
    vertical-align: top;
  }
  .mail-print-meta td.label {
    width: 58px;
    color: #71717a;
    white-space: nowrap;
  }
  img { max-width: 100%; height: auto; }
  table { max-width: 100%; }
  pre, code { white-space: pre-wrap; font-family: ${MONO_STACK}; }
  blockquote {
    margin: 12px 0;
    padding-left: 12px;
    border-left: 2px solid #d4d4d8;
    color: #52525b;
  }
</style>
</head>
<body>
  <header class="mail-print-header">
    <h1 class="mail-print-subject">${escapeHtml(detail.subject || '（无主题）')}</h1>
    <table class="mail-print-meta">
      <tr>
        <td class="label">发件人：</td>
        <td>${escapeHtml(detail.senderName || '')}${detail.senderEmail ? ` &lt;${escapeHtml(detail.senderEmail)}&gt;` : ''}</td>
      </tr>
      ${toText ? `<tr><td class="label">收件人：</td><td>${escapeHtml(toText)}</td></tr>` : ''}
      ${ccText ? `<tr><td class="label">抄送：</td><td>${escapeHtml(ccText)}</td></tr>` : ''}
      <tr>
        <td class="label">时间：</td>
        <td>${escapeHtml(formatFullDateTime(detail.receivedAt))}</td>
      </tr>
      ${attText ? `<tr><td class="label">附件：</td><td>${escapeHtml(attText)}</td></tr>` : ''}
    </table>
  </header>
  <main>${bodyContent}</main>
</body>
</html>`;
}

/** 通过隐藏 iframe 唤起 macOS 原生打印面板（可直接存为 PDF）。 */
export function printMailDetail(detail: MessageDetail, allowRemoteImages: boolean): void {
  const html = buildPrintableMailHtml(detail, allowRemoteImages);
  const iframe = document.createElement('iframe');
  iframe.style.position = 'fixed';
  iframe.style.right = '0';
  iframe.style.bottom = '0';
  iframe.style.width = '0';
  iframe.style.height = '0';
  iframe.style.border = '0';
  iframe.style.visibility = 'hidden';

  const cleanup = () => {
    window.setTimeout(() => {
      if (iframe.parentNode) {
        iframe.parentNode.removeChild(iframe);
      }
    }, 1000);
  };

  iframe.onload = () => {
    try {
      const win = iframe.contentWindow;
      if (win) {
        win.focus();
        win.print();
      } else {
        window.print();
      }
    } catch {
      window.print();
    } finally {
      cleanup();
    }
  };

  document.body.appendChild(iframe);
  iframe.srcdoc = html;
}
