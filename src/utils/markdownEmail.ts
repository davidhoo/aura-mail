/**
 * 轻量级 Markdown -> 邮件安全内联 HTML 渲染器。
 * - 先对所有原始文本做严格 HTML 转义，防止 XSS 注入；
 * - 全部使用邮件客户端（Outlook / Apple Mail / Gmail）兼容的内联样式；
 * - 支持标题、加粗、斜体、删除线、行内代码、代码块、无序/有序列表、引用、分割线、表格、安全链接与内联图片（cid:）。
 */

function escapeHtml(raw: string): string {
  return raw
    .replace(/&/g, '&amp;')
    .replace(/</g, '&lt;')
    .replace(/>/g, '&gt;')
    .replace(/"/g, '&quot;')
    .replace(/'/g, '&#39;');
}

function sanitizeHref(rawUrl: string): string {
  const trimmed = rawUrl.trim();
  if (/^(https?:|mailto:)/i.test(trimmed)) {
    return escapeHtml(trimmed);
  }
  return '';
}

function resolveImageSrc(rawSrc: string, cidPreviewMap?: Record<string, string>): string {
  const trimmed = rawSrc.trim();
  if (/^cid:/i.test(trimmed)) {
    const cid = trimmed.slice(4).trim();
    if (cidPreviewMap && cidPreviewMap[cid]) {
      return cidPreviewMap[cid];
    }
    return `cid:${escapeHtml(cid)}`;
  }
  if (/^https?:\/\//i.test(trimmed)) {
    return escapeHtml(trimmed);
  }
  return '';
}

function renderInline(raw: string, cidPreviewMap?: Record<string, string>): string {
  // 1. 提取行内代码，避免内部字符被二次解析（使用纯文本占位符避免任何 NUL 控制字符残留）
  const codeTokens: string[] = [];
  let text = raw.replace(/`([^`\n]+)`/g, (_m, code: string) => {
    const idx = codeTokens.length;
    codeTokens.push(
      `<code style="font-family:ui-monospace,SFMono-Regular,Menlo,Monaco,Consolas,monospace;font-size:12.5px;background:#f4f4f5;color:#18181b;padding:1px 5px;border-radius:4px;border:1px solid #e4e4e7;">${escapeHtml(code)}</code>`
    );
    return `@@AURACODE${idx}@@`;
  });

  // 2. 提取图片 ![alt](src)
  const imgTokens: string[] = [];
  text = text.replace(/!\[([^\]]*)\]\(([^)\s]+)\)/g, (_m, alt: string, src: string) => {
    const resolved = resolveImageSrc(src, cidPreviewMap);
    if (!resolved) return escapeHtml(_m);
    const idx = imgTokens.length;
    imgTokens.push(
      `<img src="${resolved}" alt="${escapeHtml(alt)}" style="max-width:100%;height:auto;border-radius:8px;border:1px solid #e4e4e7;margin:6px 0;display:block;" />`
    );
    return `@@AURAIMG${idx}@@`;
  });

  // 3. 提取链接 [label](url)
  const linkTokens: string[] = [];
  text = text.replace(/\[([^\]]+)\]\(([^)\s]+)\)/g, (_m, label: string, href: string) => {
    const safe = sanitizeHref(href);
    if (!safe) return escapeHtml(label);
    const idx = linkTokens.length;
    linkTokens.push(
      `<a href="${safe}" target="_blank" rel="noopener noreferrer" style="color:#2563eb;text-decoration:underline;">${escapeHtml(label)}</a>`
    );
    return `@@AURALINK${idx}@@`;
  });

  // 4. 转义剩余正文文本
  text = escapeHtml(text);

  // 5. 加粗、删除线、斜体
  text = text.replace(/\*\*([^*\n]+)\*\*/g, '<strong style="font-weight:600;color:#09090b;">$1</strong>');
  text = text.replace(/~~([^~\n]+)~~/g, '<del style="color:#71717a;">$1</del>');
  text = text.replace(/(^|[^*])\*([^*\n]+)\*(?!\*)/g, '$1<em>$2</em>');

  // 6. 还原占位符
  text = text.replace(/@@AURALINK(\d+)@@/g, (_m, i: string) => linkTokens[Number(i)] || '');
  text = text.replace(/@@AURAIMG(\d+)@@/g, (_m, i: string) => imgTokens[Number(i)] || '');
  text = text.replace(/@@AURACODE(\d+)@@/g, (_m, i: string) => codeTokens[Number(i)] || '');

  return text;
}

function isTableSeparator(line: string): boolean {
  const trimmed = line.trim();
  if (!trimmed.includes('|')) return false;
  const cells = trimmed
    .replace(/^\|/, '')
    .replace(/\|$/, '')
    .split('|')
    .map((c) => c.trim());
  return cells.length > 0 && cells.every((c) => /^:?-{3,}:?$/.test(c));
}

function parseTableCells(line: string): string[] {
  return line
    .trim()
    .replace(/^\|/, '')
    .replace(/\|$/, '')
    .split('|')
    .map((c) => c.trim());
}

/**
 * 将 Markdown 源码渲染为适合邮件正文发送的内联样式 HTML。
 * - 发送时省略 `cidPreviewMap`，输出 `<img src="cid:..." />` 配合后端内联附件；
 * - 撰写实时预览时传入 `cidPreviewMap`，将 `cid:` 映射为本地 `data:` URL 以便直接展示截图。
 */
export function renderMarkdownToEmailHTML(
  markdown: string,
  cidPreviewMap?: Record<string, string>
): string {
  const normalized = markdown.replace(/\r\n?/g, '\n');
  const lines = normalized.split('\n');
  const blocks: string[] = [];

  let i = 0;
  while (i < lines.length) {
    const line = lines[i];
    const trimmed = line.trim();

    if (!trimmed) {
      i += 1;
      continue;
    }

    // 围栏代码块 ```
    if (trimmed.startsWith('```')) {
      const codeLines: string[] = [];
      i += 1;
      while (i < lines.length && !lines[i].trim().startsWith('```')) {
        codeLines.push(lines[i]);
        i += 1;
      }
      if (i < lines.length) i += 1;
      blocks.push(
        `<pre style="margin:10px 0;padding:12px 14px;background:#f4f4f5;border:1px solid #e4e4e7;border-radius:8px;overflow-x:auto;font-family:ui-monospace,SFMono-Regular,Menlo,Monaco,Consolas,monospace;font-size:12.5px;line-height:1.55;color:#18181b;"><code>${escapeHtml(codeLines.join('\n'))}</code></pre>`
      );
      continue;
    }

    // 水平分割线 --- / *** / ___
    if (/^(-{3,}|\*{3,}|_{3,})$/.test(trimmed)) {
      blocks.push('<hr style="border:none;border-top:1px solid #e4e4e7;margin:14px 0;" />');
      i += 1;
      continue;
    }

    // 标题 # ~ ####
    const headingMatch = trimmed.match(/^(#{1,4})\s+(.+)$/);
    if (headingMatch) {
      const level = headingMatch[1].length;
      const sizes = ['20px', '17px', '15px', '14px'];
      const tag = `h${level}`;
      blocks.push(
        `<${tag} style="margin:14px 0 8px;font-size:${sizes[level - 1]};font-weight:600;line-height:1.35;color:#09090b;">${renderInline(headingMatch[2], cidPreviewMap)}</${tag}>`
      );
      i += 1;
      continue;
    }

    // 引用块 >
    if (/^>\s?/.test(trimmed)) {
      const quoteLines: string[] = [];
      while (i < lines.length && /^>\s?/.test(lines[i].trim())) {
        quoteLines.push(lines[i].trim().replace(/^>\s?/, ''));
        i += 1;
      }
      blocks.push(
        `<blockquote style="margin:10px 0;padding:8px 14px;border-left:3px solid #3b82f6;background:#f8fafc;color:#3f3f46;border-radius:0 6px 6px 0;">${quoteLines.map((l) => renderInline(l, cidPreviewMap)).join('<br />')}</blockquote>`
      );
      continue;
    }

    // 基础表格
    if (trimmed.includes('|') && i + 1 < lines.length && isTableSeparator(lines[i + 1])) {
      const headers = parseTableCells(line);
      i += 2;
      const rows: string[][] = [];
      while (i < lines.length && lines[i].trim() && lines[i].includes('|')) {
        rows.push(parseTableCells(lines[i]));
        i += 1;
      }
      const thHTML = headers
        .map(
          (h) =>
            `<th style="text-align:left;padding:7px 10px;border:1px solid #e4e4e7;background:#f4f4f5;font-weight:600;color:#18181b;">${renderInline(h, cidPreviewMap)}</th>`
        )
        .join('');
      const trHTML = rows
        .map(
          (r) =>
            `<tr>${headers
              .map(
                (_h, idx) =>
                  `<td style="padding:7px 10px;border:1px solid #e4e4e7;color:#27272a;">${renderInline(r[idx] || '', cidPreviewMap)}</td>`
              )
              .join('')}</tr>`
        )
        .join('');
      blocks.push(
        `<table style="border-collapse:collapse;width:100%;margin:10px 0;font-size:13px;"><thead><tr>${thHTML}</tr></thead><tbody>${trHTML}</tbody></table>`
      );
      continue;
    }

    // 无序列表 - / * / +
    if (/^[-*+]\s+/.test(trimmed)) {
      const items: string[] = [];
      while (i < lines.length && /^[-*+]\s+/.test(lines[i].trim())) {
        const content = lines[i].trim().replace(/^[-*+]\s+/, '');
        items.push(`<li style="margin:3px 0;">${renderInline(content, cidPreviewMap)}</li>`);
        i += 1;
      }
      blocks.push(
        `<ul style="margin:8px 0;padding-left:22px;list-style-type:disc;">${items.join('')}</ul>`
      );
      continue;
    }

    // 有序列表 1.
    if (/^\d+\.\s+/.test(trimmed)) {
      const items: string[] = [];
      while (i < lines.length && /^\d+\.\s+/.test(lines[i].trim())) {
        const content = lines[i].trim().replace(/^\d+\.\s+/, '');
        items.push(`<li style="margin:3px 0;">${renderInline(content, cidPreviewMap)}</li>`);
        i += 1;
      }
      blocks.push(
        `<ol style="margin:8px 0;padding-left:22px;list-style-type:decimal;">${items.join('')}</ol>`
      );
      continue;
    }

    // 签名分割符 `--` 单独一行时按轻量签名样式处理
    if (trimmed === '--') {
      const sigLines: string[] = [];
      i += 1;
      while (i < lines.length) {
        sigLines.push(lines[i]);
        i += 1;
      }
      blocks.push(
        `<div style="margin-top:16px;padding-top:10px;border-top:1px solid #e4e4e7;color:#71717a;font-size:12.5px;line-height:1.6;">${sigLines.map((l) => renderInline(l, cidPreviewMap)).join('<br />')}</div>`
      );
      continue;
    }

    // 普通段落（连续非特殊行合并为一个段落，单换行转 <br/>）
    const paraLines: string[] = [];
    while (i < lines.length) {
      const cur = lines[i];
      const curTrimmed = cur.trim();
      if (
        !curTrimmed ||
        curTrimmed.startsWith('```') ||
        /^(-{3,}|\*{3,}|_{3,})$/.test(curTrimmed) ||
        /^#{1,4}\s+/.test(curTrimmed) ||
        /^>\s?/.test(curTrimmed) ||
        /^[-*+]\s+/.test(curTrimmed) ||
        /^\d+\.\s+/.test(curTrimmed) ||
        curTrimmed === '--' ||
        (curTrimmed.includes('|') && i + 1 < lines.length && isTableSeparator(lines[i + 1]))
      ) {
        break;
      }
      paraLines.push(cur);
      i += 1;
    }
    if (paraLines.length > 0) {
      blocks.push(
        `<p style="margin:0 0 10px;">${paraLines.map((l) => renderInline(l, cidPreviewMap)).join('<br />')}</p>`
      );
    }
  }

  return `<div style="font-family:-apple-system,BlinkMacSystemFont,'SF Pro Text','PingFang SC','Segoe UI',Roboto,Helvetica,Arial,sans-serif;font-size:14px;line-height:1.65;color:#18181b;word-break:break-word;">${blocks.join('')}</div>`;
}

/**
 * 提取 Markdown 正文中实际引用到的 `cid:` 内联图片 ID 集合，发送时仅附带仍在正文中的内联图。
 */
export function extractReferencedContentIds(markdown: string): Set<string> {
  const result = new Set<string>();
  const re = /!\[[^\]]*\]\(cid:([^)\s]+)\)/gi;
  let match: RegExpExecArray | null = re.exec(markdown);
  while (match) {
    if (match[1]) result.add(match[1].trim());
    match = re.exec(markdown);
  }
  return result;
}
