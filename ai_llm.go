package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"
)

var dataURIImageRegex = regexp.MustCompile(`(?i)data:image/(png|jpeg|jpg|webp|gif);base64,[A-Za-z0-9+/=]+`)

// collectSummaryImages 提取邮件正文中的内嵌图片（优先已落盘内联图片附件，其次 HTML 内嵌 data URI），过滤签名小图标，最多取 3 张。
func collectSummaryImages(detail MessageDetail, textLen int) []string {
	const (
		maxImages     = 3
		maxSingleSize = 4 << 20 // 4 MB
	)
	minSize := int64(8 * 1024) // 纯图邮件保留 >= 8KB 的正文图（排除极小像素追踪点/分割线）
	if textLen >= 150 {
		minSize = 32 * 1024 // 有较多文字时仅附带 >= 32KB 的正文大图/截图，排除小签名 Logo
	}

	out := make([]string, 0, maxImages)
	seen := make(map[string]struct{})
	addImage := func(dataURL string) {
		if len(out) >= maxImages || dataURL == "" {
			return
		}
		if _, ok := seen[dataURL]; ok {
			return
		}
		seen[dataURL] = struct{}{}
		out = append(out, dataURL)
	}

	// 1. 优先读取已落盘的内联图片附件（纯图通知邮件如红头公告通常为 image001.png）
	for _, att := range detail.Attachments {
		if len(out) >= maxImages {
			break
		}
		ct := strings.ToLower(strings.TrimSpace(att.ContentType))
		isImg := strings.HasPrefix(ct, "image/")
		if !isImg {
			lowerName := strings.ToLower(att.Name)
			isImg = strings.HasSuffix(lowerName, ".png") || strings.HasSuffix(lowerName, ".jpg") || strings.HasSuffix(lowerName, ".jpeg") || strings.HasSuffix(lowerName, ".webp")
		}
		if !isImg {
			continue
		}
		// 有足够文字时只取内联图；纯图邮件（文字 < 150 字）也可纳入图片附件
		if !att.IsInline && textLen >= 150 {
			continue
		}
		if strings.TrimSpace(att.LocalPath) == "" {
			continue
		}
		raw, err := os.ReadFile(att.LocalPath)
		if err != nil || int64(len(raw)) < minSize || int64(len(raw)) > maxSingleSize {
			continue
		}
		mimeType := ct
		if !strings.HasPrefix(mimeType, "image/") {
			mimeType = "image/png"
		}
		addImage("data:" + mimeType + ";base64," + base64.StdEncoding.EncodeToString(raw))
	}

	// 2. 回退扫描渲染后 HTML 中的 data:image/...;base64,...（覆盖内联已展开或直接内嵌 base64 的情况）
	if len(out) < maxImages && strings.Contains(strings.ToLower(detail.BodyHTML), "data:image/") {
		matches := dataURIImageRegex.FindAllString(detail.BodyHTML, maxImages*2)
		for _, m := range matches {
			if len(out) >= maxImages {
				break
			}
			// base64 长度约为原字节的 4/3
			if int64(len(m)*3/4) < minSize || int64(len(m)*3/4) > maxSingleSize {
				continue
			}
			addImage(m)
		}
	}
	return out
}

// AIDraftInput 用于在撰写/回复弹窗内调用 System 2 (DeepSeek) 扩写意图或润色草稿（严格 Draft-Only，仅返回文本）。
type AIDraftInput struct {
	Mode          string `json:"mode"` // expand | polish
	Instruction   string `json:"instruction,omitempty"`
	CurrentBody   string `json:"currentBody,omitempty"`
	Subject       string `json:"subject,omitempty"`
	QuotedContext string `json:"quotedContext,omitempty"`
	Tone          string `json:"tone,omitempty"` // concise | warm | formal
}

func toneDescription(tone string) string {
	switch strings.ToLower(strings.TrimSpace(tone)) {
	case "warm":
		return "温和友好、礼貌自然"
	case "formal":
		return "正式商务、严谨得体"
	default:
		return "简洁干练、直奔主题"
	}
}

// extractJSONObject 从大模型返回文本中剥离 Markdown 代码块围栏并提取最外层 JSON 对象。
func extractJSONObject(raw string) string {
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(s, "```") {
		if idx := strings.Index(s, "\n"); idx >= 0 {
			s = s[idx+1:]
		}
		if end := strings.LastIndex(s, "```"); end >= 0 {
			s = s[:end]
		}
		s = strings.TrimSpace(s)
	}
	start := strings.IndexByte(s, '{')
	end := strings.LastIndexByte(s, '}')
	if start >= 0 && end > start {
		return s[start : end+1]
	}
	return s
}

// SummarizeMessageWithAI 调用 System 2 (DeepSeek) 对单封邮件（及同主题脉络）生成一句话诉求、3条要点与快捷意图回复草稿，并持久化缓存。
func (s *MailService) SummarizeMessageWithAI(ctx context.Context, messageID string, force bool) (MessageAIMeta, error) {
	store, err := s.ensureStore()
	if err != nil {
		return MessageAIMeta{}, err
	}
	cfg, err := s.GetAIConfig()
	if err != nil {
		return MessageAIMeta{}, err
	}
	if !cfg.Enabled {
		return MessageAIMeta{}, errors.New("AI 引擎当前已关闭，请在「设置 → AI 引擎」中开启")
	}

	if !force {
		if existing, ok, gErr := store.GetMessageAIMeta(messageID); gErr == nil && ok && existing.SummarizedAt > 0 && existing.OneLineAsk != "" {
			return existing, nil
		}
	}

	detail, err := s.GetMessageDetail(ctx, messageID)
	if err != nil {
		return MessageAIMeta{}, fmt.Errorf("读取邮件内容失败：%w", err)
	}

	bodyText := strings.TrimSpace(detail.BodyText)
	if bodyText == "" && strings.TrimSpace(detail.BodyHTML) != "" {
		bodyText = stripHTMLToPlainText(detail.BodyHTML)
	}
	if bodyText == "" {
		bodyText = strings.TrimSpace(detail.BodyPreview)
	}
	textRuneLen := len([]rune(bodyText))
	if textRuneLen > 4000 {
		bodyText = string([]rune(bodyText)[:4000]) + "\n……（正文已截断）"
	}

	summaryImages := collectSummaryImages(detail, textRuneLen)
	imageHint := ""
	if len(summaryImages) > 0 {
		imageHint = fmt.Sprintf("\n4. 本邮件附带了 %d 张正文图片（可能是红头通知、制度海报、表格或截图），请务必仔细识别图片中的全部关键文字、日期、规则与数字，并将其纳入摘要与诉求；不要说「没有正文」。", len(summaryImages))
	}
	if bodyText == "" && len(summaryImages) > 0 {
		bodyText = "（本邮件无纯文本正文，全部内容位于下方附带的正文图片中，请直接阅读图片内容进行总结）"
	}

	var threadCtx strings.Builder
	if len(detail.ThreadMessages) > 1 {
		threadCtx.WriteString("\n【同主题历史往来脉络】\n")
		startIdx := 0
		if len(detail.ThreadMessages) > 5 {
			startIdx = len(detail.ThreadMessages) - 5
		}
		for _, tm := range detail.ThreadMessages[startIdx:] {
			if tm.ID == detail.ID {
				continue
			}
			fmt.Fprintf(&threadCtx, "- %s（%s）：%s\n", tm.SenderName, time.UnixMilli(tm.ReceivedAt).Format("01-02 15:04"), strings.TrimSpace(tm.BodyPreview))
		}
	}

	systemPrompt := fmt.Sprintf(`你是 Aura Mail 内置的高效中文工作邮件助手。请分析用户提供的邮件，严格返回合法 JSON 对象（不要输出任何多余解释或 Markdown 围栏）。
要求：
1. 全部使用简体中文；
2. 快捷回复草稿语气风格：%s；
3. JSON 结构必须严格符合：
{
  "oneLineAsk": "不超过32字的一句话核心诉求或结论",
  "summaryPoints": ["要点1", "要点2", "要点3"],
  "deadline": "明确截止时间（如无则为空字符串）",
  "extractedAction": {"type": "task或calendar", "label": "简短行动标题", "detail": "具体说明"} 或 null,
  "intentReplies": [
    {"id": "r1", "label": "4~8字按钮标题", "tone": "approve|clarify|defer|followup", "draftBody": "可直接使用的完整回复正文（不含主题与签名）"}
  ]
}%s
注意：若是无需回复的系统通知、全员公告或纯抄送，intentReplies 可返回空数组 []。`, toneDescription(cfg.ReplyTone), imageHint)

	userPrompt := fmt.Sprintf(
		"主题：%s\n发件人：%s <%s>\n时间：%s\n\n【邮件正文】\n%s%s",
		detail.Subject,
		detail.SenderName,
		detail.SenderEmail,
		time.UnixMilli(detail.ReceivedAt).Format("2006-01-02 15:04"),
		bodyText,
		threadCtx.String(),
	)

	// 大模型连续无法连接时进入短退避，退避期内直接给出中性提示，不再白等 45 秒超时
	if err := s.allowLLMCall(cfg); err != nil {
		return MessageAIMeta{}, err
	}
	llmCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	content, modelUsed, _, err := s.callChatCompletionsWithImages(llmCtx, cfg, systemPrompt, userPrompt, summaryImages, true, 1200)
	if err != nil {
		return MessageAIMeta{}, s.recordLLMCallFailure(cfg, err)
	}
	// 统一经持锁的 recordLLMCallSuccess 访问退避状态，不直接读 s.aiLLMBreaker
	s.recordLLMCallSuccess()
	if modelUsed == "" {
		modelUsed = cfg.LLMModel
	}

	var parsed struct {
		OneLineAsk      string             `json:"oneLineAsk"`
		SummaryPoints   []string           `json:"summaryPoints"`
		Deadline        string             `json:"deadline"`
		ExtractedAction *AIExtractedAction `json:"extractedAction"`
		IntentReplies   []AIIntentReply    `json:"intentReplies"`
	}
	if err := json.Unmarshal([]byte(extractJSONObject(content)), &parsed); err != nil {
		return MessageAIMeta{}, fmt.Errorf("AI 摘要结果格式解析失败，请稍后重试或更换模型：%w", err)
	}

	existing, _, _ := store.GetMessageAIMeta(messageID)
	meta := existing
	meta.MessageID = messageID
	meta.OneLineAsk = strings.TrimSpace(parsed.OneLineAsk)
	meta.SummaryPoints = nonNilStrings(parsed.SummaryPoints)
	meta.Deadline = strings.TrimSpace(parsed.Deadline)
	if parsed.ExtractedAction != nil && strings.TrimSpace(parsed.ExtractedAction.Label) != "" {
		meta.ExtractedAction = parsed.ExtractedAction
	} else {
		meta.ExtractedAction = nil
	}
	cleanReplies := make([]AIIntentReply, 0, len(parsed.IntentReplies))
	for i, r := range parsed.IntentReplies {
		if strings.TrimSpace(r.Label) == "" || strings.TrimSpace(r.DraftBody) == "" {
			continue
		}
		if strings.TrimSpace(r.ID) == "" {
			r.ID = fmt.Sprintf("reply-%d", i+1)
		}
		cleanReplies = append(cleanReplies, r)
	}
	meta.IntentReplies = cleanReplies
	meta.SummaryModel = modelUsed
	meta.SummarizedAt = time.Now().UnixMilli()

	if err := store.UpsertMessageAIMeta(meta); err != nil {
		return MessageAIMeta{}, err
	}
	return meta, nil
}

// DraftWithAI 调用 System 2 (DeepSeek) 根据一句话意图扩写或润色草稿（严格 Draft-Only，绝不对外发送）。
func (s *MailService) DraftWithAI(ctx context.Context, input AIDraftInput) (string, error) {
	cfg, err := s.GetAIConfig()
	if err != nil {
		return "", err
	}
	if !cfg.Enabled {
		return "", errors.New("AI 引擎当前已关闭，请在「设置 → AI 引擎」中开启")
	}
	tone := strings.TrimSpace(input.Tone)
	if tone == "" {
		tone = cfg.ReplyTone
	}

	var sysPrompt, userPrompt string
	if strings.EqualFold(strings.TrimSpace(input.Mode), "polish") {
		if strings.TrimSpace(input.CurrentBody) == "" {
			return "", errors.New("请先输入需要润色的草稿正文")
		}
		sysPrompt = fmt.Sprintf("你是 Aura Mail 邮件润色助手。请将用户的中文邮件草稿润色为「%s」的职场表达，保持原意完整、逻辑清晰。直接输出润色后的正文，不要添加主题行、解释或多余引号。", toneDescription(tone))
		userPrompt = fmt.Sprintf("邮件主题：%s\n\n待润色正文：\n%s", input.Subject, input.CurrentBody)
	} else {
		if strings.TrimSpace(input.Instruction) == "" {
			return "", errors.New("请先输入一句写作意图（例如：礼貌同意并确认周三下午开会）")
		}
		sysPrompt = fmt.Sprintf("你是 Aura Mail 邮件撰稿助手。请根据用户的一句话意图与邮件上下文，生成一封「%s」的简体中文邮件正文。直接输出可发送的正文内容（不含主题行与落款签名），不要加任何解释。", toneDescription(tone))
		quoted := strings.TrimSpace(input.QuotedContext)
		if len([]rune(quoted)) > 2000 {
			quoted = string([]rune(quoted)[:2000])
		}
		userPrompt = fmt.Sprintf("邮件主题：%s\n用户意图：%s\n现有草稿：%s\n原邮件上下文：%s", input.Subject, input.Instruction, input.CurrentBody, quoted)
	}

	if err := s.allowLLMCall(cfg); err != nil {
		return "", err
	}
	llmCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	reply, _, _, err := s.callChatCompletions(llmCtx, cfg, sysPrompt, userPrompt, false, 1000)
	if err != nil {
		return "", s.recordLLMCallFailure(cfg, err)
	}
	// 统一经持锁的 recordLLMCallSuccess 访问退避状态，不直接读 s.aiLLMBreaker
	s.recordLLMCallSuccess()
	return strings.TrimSpace(reply), nil
}
