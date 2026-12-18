package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	nethtml "golang.org/x/net/html"
)

const mailTranslationMaxRunes = 6000

// MailTranslation 是一次阅读时的本地译文。只存在于当前进程内存，不写入 SQLite，也不回写服务器。
type MailTranslation struct {
	MessageID         string `json:"messageId"`
	SourceLanguage    string `json:"sourceLanguage,omitempty"`
	AlreadySimplified bool   `json:"alreadySimplified,omitempty"`
	Subject           string `json:"subject,omitempty"`
	Body              string `json:"body,omitempty"`
	TranslatedAt      int64  `json:"translatedAt,omitempty"`
	Model             string `json:"model,omitempty"`
}

const mailTranslationSystemPrompt = `你是 Aura Mail 的邮件翻译助手。请把用户给出的邮件主题和正文翻译成简体中文。源语言由你判断，目标语言固定为简体中文。只返回一个合法 JSON 对象，不要输出 Markdown 围栏或解释。
用户给出一整段正文时，返回：
{
  "sourceLanguage": "源语言的简体中文名称，例如英语、日语、法语、繁体中文",
  "subject": "译后主题",
  "body": "译后正文"
}
用户给出文本段 JSON 数组时，返回：
{
  "sourceLanguage": "源语言的简体中文名称",
  "subject": "译后主题",
  "texts": ["与文本段一一对应的译文"]
}
规则：
1. 保留正文原有段落，段落之间用换行分隔，不要并成一段，也不要加入原文没有的标题。文本段必须按原顺序返回同样数量的字符串，不要合并、拆分、增删，也不要返回 HTML。
2. 数字、日期、时间、链接、邮箱和代码保持原样，不要翻译、改写或省略。人名、地名和专有名词尽量保持原样。
3. 不确定的事项保持不确定。not yet confirmed、TBD、pending 可以译成「尚未确定」「未定」「有待确定」「尚未敲定」或「待确认」。不要把原本不确定的事改写成「已经确定」或「已确认」。已经确定的事可以照实写成已确认。
4. 不要翻译附件，不要补充原文没有的结论。`

// 简体里常见、繁体正文里几乎不会出现的字。用于本地判断，避免已是简体中文时仍去请求模型。
const simplifiedChineseMarks = "这个们来对时会说为与过从发经现开关问题国学业书长门车东马见语请谢让给应该没将并总样点电话机网络邮确认议论报间系边么着只体简复尽无万实条术头"

// 繁体里常见、简体正文里几乎不会出现的字。
const traditionalChineseMarks = "這個們來對時會說為與過從發經現開關問題國學業書長門車東馬見語請謝讓給應該沒將並總樣點電話機網絡郵確認議論報間係邊麼著隻體簡復盡無萬實條術頭後還裡髮"

var (
	mailCodeFenceRE       = regexp.MustCompile("(?s)```.*?```")
	mailInlineCodeRE      = regexp.MustCompile("`[^`\\n]+`")
	mailURLRE             = regexp.MustCompile(`https?://[^\s<>"'，。、；：！？）】」』]+`)
	mailEmailRE           = regexp.MustCompile(`[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}`)
	mailTimeRE            = regexp.MustCompile(`\d{4}-\d{1,2}-\d{1,2}|\d{1,2}:\d{2}(?::\d{2})?`)
	mailAnchorRE          = regexp.MustCompile(`(?is)<a\b[^>]*?\bhref\s*=\s*["']([^"']+)["'][^>]*>(.*?)</a>`)
	mailBlockTagRE        = regexp.MustCompile(`(?i)<\s*/?\s*(?:p|div|h[1-6]|li|tr|blockquote|section|article|pre|table|br)\b[^>]*>`)
	mailUncertainSourceRE = regexp.MustCompile(`(?i)(?:\bnot yet (?:confirmed|decided|determined|finalized|settled)\b|\byet to be (?:confirmed|decided|determined)\b|\bto be (?:confirmed|determined|decided)\b|\btbd\b|\bunconfirmed\b|\bundecided\b|\bpending confirmation\b|尚未确定|还未确定|仍未确定|暂未确定|尚未确认|还未确认|仍未确认|暂未确认|尚未决定|待定)`)
	mailUncertainOutputRE = regexp.MustCompile(`尚未确定|还未确定|仍未确定|暂未确定|尚未确认|还未确认|仍未确认|暂未确认|尚未决定|还未决定|有待确定|尚未敲定|待确认|待定|未定`)
)

// TranslateMessage 用当前已配置的阅读与写信助手，把主题和可读正文译成简体中文。
// 源语言由模型判断。译文只留在本次运行的内存里，不写回服务器，也不改列表里的原主题。
// 已经是简体中文时不请求模型。force 为 true 时忽略旧译文并重新翻译；失败不会覆盖上一次完整译文。
// 富文本只翻译可见文本节点，再填回原来的 HTML，不把整封 HTML 交给模型重写。
func (s *MailService) TranslateMessage(ctx context.Context, messageID string, force bool) (MailTranslation, error) {
	messageID = strings.TrimSpace(messageID)
	if messageID == "" {
		return MailTranslation{}, errors.New("找不到要翻译的邮件")
	}
	if _, err := s.ensureStore(); err != nil {
		return MailTranslation{}, err
	}
	detail, err := s.GetMessageDetail(ctx, messageID)
	if err != nil {
		return MailTranslation{}, fmt.Errorf("读取邮件内容失败：%w", err)
	}
	if strings.TrimSpace(detail.BodyHTML) != "" && !strings.EqualFold(strings.TrimSpace(detail.BodyType), "text") {
		return s.translateHTMLMessage(ctx, messageID, force, detail)
	}

	subject := strings.TrimSpace(detail.Subject)
	rawBody := readableMailBody(detail)
	if mailTextAlreadySimplifiedChinese(subject + "\n" + rawBody) {
		tr := MailTranslation{
			MessageID:         messageID,
			SourceLanguage:    "简体中文",
			AlreadySimplified: true,
			Subject:           subject,
			Body:              rawBody,
			TranslatedAt:      time.Now().UnixMilli(),
		}
		s.putMailTranslation(tr)
		return tr, nil
	}

	body, truncated := trimMailTranslationBody(rawBody)
	if !force {
		if cached, ok := s.cachedMailTranslation(messageID); ok && !cached.AlreadySimplified {
			return cached, nil
		}
	}

	content, modelUsed, err := s.requestMailTranslation(ctx, mailTranslationUserPrompt(subject, body, truncated))
	if err != nil {
		return MailTranslation{}, err
	}
	var parsed struct {
		SourceLanguage string `json:"sourceLanguage"`
		Subject        string `json:"subject"`
		Body           string `json:"body"`
	}
	if err := json.Unmarshal([]byte(extractJSONObject(content)), &parsed); err != nil {
		return MailTranslation{}, errors.New("AI 翻译结果格式解析失败，请稍后重试")
	}
	parsed.SourceLanguage = strings.TrimSpace(parsed.SourceLanguage)
	parsed.Subject = strings.TrimSpace(parsed.Subject)
	parsed.Body = strings.TrimSpace(parsed.Body)
	if err := validateMailTranslation(subject, body, parsed.SourceLanguage, parsed.Subject, parsed.Body); err != nil {
		return MailTranslation{}, err
	}

	tr := MailTranslation{
		MessageID:      messageID,
		SourceLanguage: parsed.SourceLanguage,
		Subject:        parsed.Subject,
		Body:           parsed.Body,
		TranslatedAt:   time.Now().UnixMilli(),
		Model:          modelUsed,
	}
	s.putMailTranslation(tr)
	return tr, nil
}

func (s *MailService) translateHTMLMessage(ctx context.Context, messageID string, force bool, detail MessageDetail) (MailTranslation, error) {
	subject := strings.TrimSpace(detail.Subject)
	rawHTML := detail.BodyHTML
	pieces, err := splitHTMLForTranslation(rawHTML)
	if err != nil {
		return MailTranslation{}, err
	}
	visible := visibleHTMLText(pieces)
	if mailTextAlreadySimplifiedChinese(subject + "\n" + visible) {
		tr := MailTranslation{
			MessageID:         messageID,
			SourceLanguage:    "简体中文",
			AlreadySimplified: true,
			Subject:           subject,
			Body:              rawHTML,
			TranslatedAt:      time.Now().UnixMilli(),
		}
		s.putMailTranslation(tr)
		return tr, nil
	}
	texts, sent := htmlTextsWithinBudget(pieces)
	if !force {
		if cached, ok := s.cachedMailTranslation(messageID); ok && !cached.AlreadySimplified {
			return cached, nil
		}
	}
	truncated := len(sent) < countSendableHTMLPieces(pieces)
	for _, item := range sent {
		if item.suffix != "" {
			truncated = true
		}
	}
	content, modelUsed, err := s.requestMailTranslation(ctx, mailHTMLTranslationUserPrompt(subject, texts, truncated))
	if err != nil {
		return MailTranslation{}, err
	}
	var parsed struct {
		SourceLanguage string   `json:"sourceLanguage"`
		Subject        string   `json:"subject"`
		Texts          []string `json:"texts"`
	}
	if err := json.Unmarshal([]byte(extractJSONObject(content)), &parsed); err != nil {
		return MailTranslation{}, errors.New("AI 翻译结果格式解析失败，请稍后重试")
	}
	parsed.SourceLanguage = strings.TrimSpace(parsed.SourceLanguage)
	parsed.Subject = strings.TrimSpace(parsed.Subject)
	if err := validateMailTranslationSegments(subject, texts, parsed.SourceLanguage, parsed.Subject, parsed.Texts); err != nil {
		return MailTranslation{}, err
	}
	translatedHTML, err := applyHTMLTranslations(pieces, sent, parsed.Texts)
	if err != nil {
		return MailTranslation{}, err
	}
	tr := MailTranslation{
		MessageID:      messageID,
		SourceLanguage: parsed.SourceLanguage,
		Subject:        parsed.Subject,
		Body:           translatedHTML,
		TranslatedAt:   time.Now().UnixMilli(),
		Model:          modelUsed,
	}
	s.putMailTranslation(tr)
	return tr, nil
}

func (s *MailService) requestMailTranslation(ctx context.Context, userPrompt string) (string, string, error) {
	cfg, err := s.GetAIConfig()
	if err != nil {
		return "", "", err
	}
	if !cfg.Enabled {
		return "", "", errors.New("AI 引擎当前已关闭，请在「设置 → AI 引擎」中开启")
	}
	if err := s.allowLLMCall(cfg); err != nil {
		return "", "", err
	}
	llmCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	content, modelUsed, _, err := s.callChatCompletions(
		llmCtx,
		cfg,
		mailTranslationSystemPrompt,
		userPrompt,
		true,
		4096,
	)
	if err != nil {
		return "", "", s.recordLLMCallFailure(cfg, err)
	}
	s.recordLLMCallSuccess()
	if modelUsed == "" {
		modelUsed = cfg.LLMModel
	}
	return content, modelUsed, nil
}

// GetCachedMailTranslation 返回本次运行里已经得到的译文。没有记录时返回空结果，绝不调用模型。
func (s *MailService) GetCachedMailTranslation(messageID string) (MailTranslation, error) {
	tr, ok := s.cachedMailTranslation(strings.TrimSpace(messageID))
	if !ok {
		return MailTranslation{}, nil
	}
	return tr, nil
}

func (s *MailService) cachedMailTranslation(messageID string) (MailTranslation, bool) {
	if messageID == "" {
		return MailTranslation{}, false
	}
	s.mailTranslationMu.Lock()
	defer s.mailTranslationMu.Unlock()
	tr, ok := s.mailTranslations[messageID]
	return tr, ok
}

func (s *MailService) putMailTranslation(tr MailTranslation) {
	if tr.MessageID == "" || tr.TranslatedAt == 0 {
		return
	}
	s.mailTranslationMu.Lock()
	defer s.mailTranslationMu.Unlock()
	if s.mailTranslations == nil {
		s.mailTranslations = make(map[string]MailTranslation)
	}
	s.mailTranslations[tr.MessageID] = tr
}

func mailTranslationUserPrompt(subject, body string, truncated bool) string {
	note := ""
	if truncated {
		note = "正文过长，下面只给出前一部分，请只翻译这一部分。\n"
	}
	return fmt.Sprintf("%s主题：\n%s\n\n正文：\n%s", note, subject, body)
}

func mailHTMLTranslationUserPrompt(subject string, texts []string, truncated bool) string {
	note := ""
	if truncated {
		note = "正文过长，下面只给出前面的文本段，请只翻译这些文本段。后面的文字会保持原文。\n"
	}
	raw, _ := json.Marshal(texts)
	return fmt.Sprintf("%s主题：\n%s\n\n文本段：\n%s", note, subject, raw)
}

type htmlPiece struct {
	raw    string
	text   string
	send   bool
	suffix string
}

type htmlSend struct {
	index  int
	suffix string
}

func splitHTMLForTranslation(raw string) ([]htmlPiece, error) {
	z := nethtml.NewTokenizer(strings.NewReader(raw))
	pieces := make([]htmlPiece, 0, 32)
	stack := make([]string, 0, 8)
	var rebuilt strings.Builder
	for {
		tt := z.Next()
		if tt == nethtml.ErrorToken {
			if err := z.Err(); err != nil && !errors.Is(err, io.EOF) {
				return nil, errors.New("译文没有保留原文结构，已丢弃这次结果")
			}
			break
		}
		tokenRaw := string(z.Raw())
		rebuilt.WriteString(tokenRaw)
		switch tt {
		case nethtml.StartTagToken, nethtml.SelfClosingTagToken:
			name, _ := z.TagName()
			tag := strings.ToLower(string(name))
			pieces = append(pieces, htmlPiece{raw: tokenRaw})
			if tt != nethtml.SelfClosingTagToken && !strings.HasSuffix(strings.TrimSpace(tokenRaw), "/>") && !isVoidHTMLTag(tag) {
				stack = append(stack, tag)
			}
		case nethtml.EndTagToken:
			name, _ := z.TagName()
			tag := strings.ToLower(string(name))
			pieces = append(pieces, htmlPiece{raw: tokenRaw})
			for i := len(stack) - 1; i >= 0; i-- {
				if stack[i] == tag {
					stack = stack[:i]
					break
				}
			}
		case nethtml.TextToken:
			text := string(z.Text())
			send := htmlTextNeedsTranslation(text) && !htmlAncestorSkipsText(stack)
			pieces = append(pieces, htmlPiece{raw: tokenRaw, text: text, send: send})
		default:
			pieces = append(pieces, htmlPiece{raw: tokenRaw})
		}
	}
	if rebuilt.String() != raw {
		return nil, errors.New("译文没有保留原文结构，已丢弃这次结果")
	}
	return pieces, nil
}

func isVoidHTMLTag(tag string) bool {
	switch tag {
	case "area", "base", "br", "col", "embed", "hr", "img", "input", "link", "meta", "param", "source", "track", "wbr":
		return true
	default:
		return false
	}
}

func htmlAncestorSkipsText(stack []string) bool {
	for _, tag := range stack {
		switch tag {
		case "script", "style", "noscript", "pre", "code", "textarea":
			return true
		}
	}
	return false
}

func htmlTextNeedsTranslation(text string) bool {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return false
	}
	return strings.IndexFunc(trimmed, unicode.IsLetter) >= 0
}

func visibleHTMLText(pieces []htmlPiece) string {
	var b strings.Builder
	for _, piece := range pieces {
		if piece.text == "" || !htmlTextNeedsTranslation(piece.text) {
			continue
		}
		if piece.send {
			if b.Len() > 0 {
				b.WriteByte('\n')
			}
			b.WriteString(piece.text)
		}
	}
	return b.String()
}

func countSendableHTMLPieces(pieces []htmlPiece) int {
	n := 0
	for _, piece := range pieces {
		if piece.send {
			n++
		}
	}
	return n
}

func htmlTextsWithinBudget(pieces []htmlPiece) ([]string, []htmlSend) {
	remaining := mailTranslationMaxRunes
	texts := make([]string, 0)
	sent := make([]htmlSend, 0)
	for i, piece := range pieces {
		if !piece.send {
			continue
		}
		n := utf8.RuneCountInString(piece.text)
		if n <= remaining {
			texts = append(texts, piece.text)
			sent = append(sent, htmlSend{index: i})
			remaining -= n
			continue
		}
		if len(texts) > 0 || remaining == 0 {
			break
		}
		rs := []rune(piece.text)
		texts = append(texts, string(rs[:remaining]))
		sent = append(sent, htmlSend{index: i, suffix: string(rs[remaining:])})
		break
	}
	return texts, sent
}

func applyHTMLTranslations(pieces []htmlPiece, sent []htmlSend, translated []string) (string, error) {
	if len(translated) != len(sent) {
		return "", errors.New("译文文本段数量与原文不一致，已丢弃这次结果")
	}
	replacements := make(map[int]string, len(sent))
	for i, item := range sent {
		text := translated[i]
		if strings.TrimSpace(text) == "" {
			return "", errors.New("AI 翻译结果不完整，已丢弃这次结果")
		}
		replacements[item.index] = html.EscapeString(text) + html.EscapeString(item.suffix)
	}
	var b strings.Builder
	for i, piece := range pieces {
		if replaced, ok := replacements[i]; ok {
			b.WriteString(replaced)
			continue
		}
		b.WriteString(piece.raw)
	}
	return b.String(), nil
}

func validateMailTranslationSegments(sourceSubject string, sources []string, sourceLanguage, translatedSubject string, translated []string) error {
	if len(sources) != len(translated) {
		return errors.New("译文文本段数量与原文不一致，已丢弃这次结果")
	}
	for i := range sources {
		if strings.TrimSpace(sources[i]) != "" && strings.TrimSpace(translated[i]) == "" {
			return errors.New("AI 翻译结果不完整，已丢弃这次结果")
		}
		if strings.Contains(sources[i], "\n") && !strings.Contains(translated[i], "\n") {
			return errors.New("译文没有保留原文段落，已丢弃这次结果")
		}
	}
	return validateMailTranslation(sourceSubject, strings.Join(sources, "\n"), sourceLanguage, translatedSubject, strings.Join(translated, "\n"))
}

// readableMailBody 取当前可读正文。富文本先按段落拆开，不把 HTML 原样交给模型。
func readableMailBody(detail MessageDetail) string {
	if htmlText := strings.TrimSpace(detail.BodyHTML); htmlText != "" {
		return htmlToReadableParagraphs(htmlText)
	}
	if text := strings.TrimSpace(detail.BodyText); text != "" {
		return text
	}
	return strings.TrimSpace(detail.BodyPreview)
}

func htmlToReadableParagraphs(raw string) string {
	expanded := mailAnchorRE.ReplaceAllStringFunc(raw, func(match string) string {
		sub := mailAnchorRE.FindStringSubmatch(match)
		if len(sub) < 3 {
			return match
		}
		href := strings.TrimSpace(html.UnescapeString(sub[1]))
		text := strings.TrimSpace(stripHTMLToPlainText(sub[2]))
		lower := strings.ToLower(href)
		switch {
		case href == "" || strings.HasPrefix(lower, "javascript:"):
			return text
		case strings.HasPrefix(lower, "mailto:"):
			email := href[len("mailto:"):]
			if i := strings.IndexByte(email, '?'); i >= 0 {
				email = email[:i]
			}
			email = strings.TrimSpace(email)
			if email == "" || strings.Contains(text, email) {
				return text
			}
			if text == "" {
				return email
			}
			return text + " " + email
		default:
			if strings.Contains(text, href) {
				return text
			}
			if text == "" {
				return href
			}
			return text + " " + href
		}
	})
	withBreaks := mailBlockTagRE.ReplaceAllString(expanded, "\n")
	return stripHTMLToPlainText(withBreaks)
}

func trimMailTranslationBody(body string) (string, bool) {
	rs := []rune(body)
	if len(rs) <= mailTranslationMaxRunes {
		return body, false
	}
	return string(rs[:mailTranslationMaxRunes]), true
}

// mailTextAlreadySimplifiedChinese 判断可读文本是否已经是简体中文。
// 链接、邮箱和代码不参与判断，避免中文邮件里的地址把整封信当成外文。
func mailTextAlreadySimplifiedChinese(text string) bool {
	sample := mailCodeFenceRE.ReplaceAllString(text, " ")
	sample = mailInlineCodeRE.ReplaceAllString(sample, " ")
	sample = mailURLRE.ReplaceAllString(sample, " ")
	sample = mailEmailRE.ReplaceAllString(sample, " ")

	var han, latin, kana, hangul, other, trad, simp int
	for _, r := range sample {
		switch {
		case isMailHan(r):
			han++
			if strings.ContainsRune(traditionalChineseMarks, r) {
				trad++
			}
			if strings.ContainsRune(simplifiedChineseMarks, r) {
				simp++
			}
		case isMailKana(r):
			kana++
		case isMailHangul(r):
			hangul++
		case unicode.IsLetter(r) && unicode.Is(unicode.Latin, r):
			latin++
		case unicode.IsLetter(r):
			other++
		}
	}
	if kana > 0 || hangul > 0 || other > 0 {
		return false
	}
	if han == 0 {
		return latin == 0
	}
	if trad > 0 && simp == 0 {
		return false
	}
	if trad >= 2 && trad > simp {
		return false
	}
	if latin >= 16 && latin*3 >= han {
		return false
	}
	return true
}

func isMailHan(r rune) bool {
	return unicode.Is(unicode.Han, r)
}

func isMailKana(r rune) bool {
	return (r >= 0x3040 && r <= 0x30FF) || (r >= 0x31F0 && r <= 0x31FF)
}

func isMailHangul(r rune) bool {
	return (r >= 0xAC00 && r <= 0xD7AF) || (r >= 0x1100 && r <= 0x11FF)
}

func validateMailTranslation(sourceSubject, sourceBody, sourceLanguage, translatedSubject, translatedBody string) error {
	if sourceLanguage == "" {
		return errors.New("AI 翻译结果不完整，已丢弃这次结果")
	}
	if strings.TrimSpace(sourceSubject) != "" && translatedSubject == "" {
		return errors.New("AI 翻译结果不完整，已丢弃这次结果")
	}
	if strings.TrimSpace(sourceBody) != "" && translatedBody == "" {
		return errors.New("AI 翻译结果不完整，已丢弃这次结果")
	}
	if strings.Contains(sourceBody, "\n") && !strings.Contains(translatedBody, "\n") {
		return errors.New("译文没有保留原文段落，已丢弃这次结果")
	}

	source := sourceSubject + "\n" + sourceBody
	translated := translatedSubject + "\n" + translatedBody
	if err := requirePreservedTokens("时间", uniqueMailTokens(mailTimeRE, source), translated); err != nil {
		return err
	}
	if err := requirePreservedTokens("链接", uniqueMailTokens(mailURLRE, source), translated); err != nil {
		return err
	}
	if err := requirePreservedTokens("邮箱", uniqueMailTokens(mailEmailRE, source), translated); err != nil {
		return err
	}
	for _, fence := range mailCodeFenceRE.FindAllString(source, -1) {
		if !strings.Contains(translated, fence) {
			return errors.New("译文改写了原文中的代码，已丢弃这次结果")
		}
	}
	// 同一封邮件可以既有已确定的事，也有未确定的事。只要不确定的说法还在，就不要因为别处出现「已确认」而整封丢弃。
	if mailUncertainSourceRE.MatchString(source) && !mailUncertainOutputRE.MatchString(translated) {
		return errors.New("译文没有保留尚未确定的状态，已丢弃这次结果")
	}
	return nil
}

func requirePreservedTokens(kind string, tokens []string, translated string) error {
	for _, token := range tokens {
		if token == "" || strings.Contains(translated, token) {
			continue
		}
		return fmt.Errorf("译文丢失了原文中的%s「%s」，已丢弃这次结果", kind, token)
	}
	return nil
}

func uniqueMailTokens(re *regexp.Regexp, text string) []string {
	found := re.FindAllString(text, -1)
	out := make([]string, 0, len(found))
	seen := make(map[string]struct{}, len(found))
	for _, token := range found {
		token = strings.TrimRight(token, ".,);:!?。，、；：）》」』")
		if token == "" {
			continue
		}
		if _, ok := seen[token]; ok {
			continue
		}
		seen[token] = struct{}{}
		out = append(out, token)
	}
	return out
}
