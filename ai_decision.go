package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"strings"
	"sync"
	"time"
	"unicode"
)

// buildDecisionQuestions 集中定义 System 1 决策模型的原子判断问题集（遵循 TypeSafe 原则：一个问题只判断一件事，模型做判断，代码做决策）。
func buildDecisionQuestions() map[string]systemOneQuestion {
	return map[string]systemOneQuestion{
		"needs_email_reply": {
			Type:         "noul",
			Instructions: "Does a human sender expect the recipient to write an email reply to this message?",
			Criteria: map[string]string{
				"true":  "A real person directly asks the recipient personally (by name or direct To) a question, requests approval/decision via email reply, or clearly expects a written reply to this email thread.",
				"false": "Automated system notification, link to approve/verify in an external portal/OA/HR system, FYI broadcast, group/mailing-list broadcast addressed to a team or general audience (such as 各业务/各位/all/everyone) even with a deadline today, or no email reply is expected from the user.",
			},
		},
		"needs_external_portal_action": {
			Type:         "noul",
			Instructions: "Is this an automated system notification directing the user to click a link or perform an approval/confirmation inside an external system (such as HR attendance, OA workflow, ticket/requirement platform, or security activation portal)?",
			Criteria: map[string]string{
				"true":  "System-generated alert asking the user to click a link, verify a device, or approve/confirm a request in an external portal rather than replying by email.",
				"false": "Human-to-human email conversation, or pure informational broadcast with no external portal action.",
			},
		},
		"is_automated_notice": {
			Type:         "noul",
			Instructions: "Is this email generated automatically by a software system, OA/HR platform, security center, CI/CD, billing system, or mass mailer?",
			Criteria: map[string]string{
				"true":  "Sent by an automated system, platform notice, bot, workflow engine, or mass newsletter.",
				"false": "Personally written and sent by a human colleague or external contact.",
			},
		},
		"cc_mentions_me": {
			Type:         "noul",
			Instructions: "Looking at `my_name` and `my_role`, if `my_role` is `cc_only`, does the email content explicitly call out or address `my_name` personally asking them to reply or handle something?",
			Criteria: map[string]string{
				"true":  "The message body explicitly names or @mentions `my_name` with a direct question or task for them.",
				"false": "The message is addressed to `to_recipients` or general readers and does not explicitly ask `my_name` to reply.",
			},
		},
		"explicitly_asks_me": {
			Type:         "noul",
			Instructions: "Considering `my_name`, `my_email`, `my_role`, `to_recipients`, and `cc_recipients`, does this email explicitly name or personally ask `me` (the user) to reply or handle something, rather than being a group/mailing-list broadcast addressed to a team or general audience (such as 各业务/各位/all/everyone)?",
			Criteria: map[string]string{
				"true":  "The message body explicitly names or @mentions `my_name` (or otherwise clearly asks `me` personally) to reply, confirm, or handle something.",
				"false": "Addressed to a mailing list/group alias or a general audience (各业务/各位/all/everyone), or `my_name` is not explicitly called out to reply or handle anything.",
			},
		},
		"is_urgent": {
			Type:         "noul",
			Instructions: "Does this email indicate high urgency, a tight deadline today/soon, or a blocking issue?",
			Criteria: map[string]string{
				"true":  "Explicitly mentions urgent action, tight deadline, production incident, or blocking review.",
				"false": "Normal work pace with no urgent time pressure.",
			},
		},
		"is_sensitive_hr": {
			Type:         "noul",
			Instructions: "Does this email involve confidential HR topics such as salary, bonus, offer letter, interview feedback, or personnel changes?",
			Criteria: map[string]string{
				"true":  "Discusses compensation, payroll, hiring offer, interview evaluation, performance review, or HR disciplinary matters.",
				"false": "Regular business, engineering, product, attendance notice, or operational communication.",
			},
		},
		"intent_kind": {
			Type:         "choice",
			Instructions: "Which category best describes the primary purpose of this email?",
			Criteria: map[string]string{
				"decision":      "A human colleague asks the recipient to approve, sign off, or make a key decision via email",
				"reply_needed":  "A human colleague asks a question or requests feedback, status update, or collaboration reply via email",
				"meeting":       "Schedules, updates, or requests confirmation for a meeting",
				"portal_action": "Automated system notice asking the user to click a link or approve/confirm in an external system (HR/OA/ticket/security)",
				"fyi":           "Shares information, progress update, group/mailing-list broadcast, or CC thread where no direct email reply is required",
				"system_notice": "Automated informational notification, report, bill, or broadcast with no action required",
			},
		},
	}
}

// buildSentFollowUpQuestions 判断用户自己发出的邮件是否真的在期待对方回复（区分周报/日报/汇报与真正需要跟进的沟通）。
func buildSentFollowUpQuestions() map[string]systemOneQuestion {
	return map[string]systemOneQuestion{
		"expects_recipient_reply": {
			Type:         "noul",
			Instructions: "Does the sender of this outgoing email clearly expect a reply, confirmation, approval, or follow-up response from the recipient?",
			Criteria: map[string]string{
				"true":  "Explicitly asks a question, requests approval/review/resources, proposes a schedule needing confirmation, or awaits a specific answer.",
				"false": "One-way status report (such as weekly/daily/monthly report), work summary, meeting minutes, FYI sharing, or courtesy acknowledgment that does not require a reply.",
			},
		},
	}
}

// recipientGroupTokens 是邮件组/群发别名常见词元（按分隔符与驼峰拆分后整词匹配，避免误伤 allison/devon 等个人地址）。
var recipientGroupTokens = map[string]struct{}{
	"release": {}, "group": {}, "team": {}, "list": {}, "all": {},
	"notice": {}, "announce": {}, "announcement": {}, "dev": {},
	"project": {}, "everyone": {}, "broadcast": {}, "distribution": {},
	"dist": {}, "dl": {}, "mailer": {}, "notify": {}, "notification": {},
	"notifications": {}, "noreply": {}, "newsletter": {}, "news": {},
	"updates": {}, "support": {}, "admin": {}, "service": {}, "info": {},
	"contact": {}, "postmaster": {}, "staff": {}, "members": {}, "office": {},
	"ops": {}, "sre": {}, "qa": {}, "hr": {}, "it": {}, "corp": {},
	"company": {}, "security": {}, "billing": {}, "sales": {}, "marketing": {},
}

// recipientGroupSubstrings 覆盖中文邮件组/群发显示名（中文无词边界，按子串匹配）。
var recipientGroupSubstrings = []string{
	"邮件组", "群组", "群发", "全员", "公告", "通知组", "项目组", "团队", "各业务", "所有人",
}

// splitRecipientTokens 将显示名或邮箱本地部分按非字母数字与驼峰边界拆成小写词元。
func splitRecipientTokens(raw string) []string {
	var b strings.Builder
	var prev rune
	started := false
	for _, r := range raw {
		if unicode.IsUpper(r) && started && (unicode.IsLower(prev) || unicode.IsDigit(prev)) {
			b.WriteByte(' ')
		}
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(unicode.ToLower(r))
		} else {
			b.WriteByte(' ')
		}
		prev = r
		started = true
	}
	return strings.Fields(b.String())
}

func emailLocalPart(email string) string {
	e := strings.TrimSpace(email)
	if i := strings.Index(e, "@"); i >= 0 {
		return e[:i]
	}
	return e
}

// isGroupRecipient 判断单个收件人是否更像邮件组/群发别名而非个人邮箱。
func isGroupRecipient(r EmailAddress) bool {
	for _, label := range []string{strings.TrimSpace(r.Name), emailLocalPart(r.Email)} {
		if label == "" {
			continue
		}
		lower := strings.ToLower(label)
		for _, sub := range recipientGroupSubstrings {
			if strings.Contains(lower, sub) {
				return true
			}
		}
		for _, tok := range splitRecipientTokens(label) {
			if _, ok := recipientGroupTokens[tok]; ok {
				return true
			}
		}
	}
	return false
}

func hasGroupRecipient(lists ...[]EmailAddress) bool {
	for _, list := range lists {
		for _, r := range list {
			if isGroupRecipient(r) {
				return true
			}
		}
	}
	return false
}

// formatRecipientList 将收件人格式化为「显示名 <邮箱>」列表，便于 System 1 判断收件目标是否为本人。
func formatRecipientList(list []EmailAddress) []string {
	out := make([]string, 0, len(list))
	for _, r := range list {
		name := strings.TrimSpace(r.Name)
		email := strings.TrimSpace(r.Email)
		switch {
		case name != "" && email != "":
			out = append(out, fmt.Sprintf("%s <%s>", name, email))
		case email != "":
			out = append(out, email)
		case name != "":
			out = append(out, name)
		}
	}
	return out
}

// detectRecipientRole 识别我在邮件中的收件人角色：
// direct_to（To 命中我）/ cc_only（Cc 命中我）/ group_broadcast（邮件组或群发别名）/
// not_addressed（收件人里没有我）/ sent_by_me（发件人是我）。
func detectRecipientRole(accountEmail, accountName string, msg MessageSummary) string {
	meEmail := strings.ToLower(strings.TrimSpace(accountEmail))
	meName := strings.TrimSpace(accountName)
	matchesMe := func(r EmailAddress) bool {
		if meEmail != "" && strings.EqualFold(strings.TrimSpace(r.Email), meEmail) {
			return true
		}
		if meName != "" && strings.TrimSpace(r.Name) != "" && strings.EqualFold(strings.TrimSpace(r.Name), meName) {
			return true
		}
		return false
	}
	if meEmail != "" && strings.EqualFold(strings.TrimSpace(msg.SenderEmail), meEmail) {
		return "sent_by_me"
	}
	for _, r := range msg.To {
		if matchesMe(r) {
			return "direct_to"
		}
	}
	for _, r := range msg.Cc {
		if matchesMe(r) {
			return "cc_only"
		}
	}
	// 收件人里找不到我时不再兜底 direct_to：
	// 1. 收件人包含邮件组/群发别名 → group_broadcast；
	// 2. To 与 Cc 都非空（旧版保守规则，避免把抄送给群组/别名的邮件误判为直发）→ cc_only；
	// 3. 其余 To/Cc 非空但无我 → not_addressed；
	// 4. To/Cc 均缺失（解析不到收件人）时保留 direct_to 保守兜底，避免误降级直发邮件。
	hasTo := len(msg.To) > 0
	hasCc := len(msg.Cc) > 0
	if hasTo || hasCc {
		if hasGroupRecipient(msg.To, msg.Cc) {
			return "group_broadcast"
		}
		if hasTo && hasCc {
			return "cc_only"
		}
		return "not_addressed"
	}
	return "direct_to"
}

// isLikelySystemSenderEmail 扩展识别企业常见系统发件号（考勤/OA/安全中心/测试平台/告警/noreply）。
func isLikelySystemSenderEmail(senderName, senderEmail string) bool {
	if isLikelySystemNoReplyEmail(senderEmail) {
		return true
	}
	lowerEmail := strings.ToLower(strings.TrimSpace(senderEmail))
	local := strings.SplitN(lowerEmail, "@", 2)[0]
	for _, kw := range []string{"security", "ehr", "oa_", "hr_notice", "testcenter", "jira", "gitlab", "jenkins", "monitor", "zabbix", "grafana", "system", "admin", "notice", "notify", "workflow", "approve"} {
		if local == kw || strings.Contains(local, kw) {
			return true
		}
	}
	lowerName := strings.ToLower(strings.TrimSpace(senderName))
	for _, kw := range []string{"系统", "安全中心", "考勤", "ehr", "通知", "提醒", "机器人", "bot", "workflow"} {
		if strings.Contains(lowerName, kw) {
			return true
		}
	}
	return false
}

// evaluateDecisionTruthTable 将 System 1 的校准概率与确定性事实组合为清晰的分类、意图标签与优先级。
func evaluateDecisionTruthTable(msg MessageSummary, role string, ans map[string]systemOneAnswer, modelName string) MessageAIMeta {
	noulProb := func(key string) float64 {
		if a, ok := ans[key]; ok && a.Noul != nil {
			return *a.Noul
		}
		return 0.5
	}
	pReply := noulProb("needs_email_reply")
	pPortal := noulProb("needs_external_portal_action")
	pAuto := noulProb("is_automated_notice")
	pCCMention := noulProb("cc_mentions_me")
	pExplicit := noulProb("explicitly_asks_me")
	pUrgent := noulProb("is_urgent")
	pHR := noulProb("is_sensitive_hr")

	intentChoice := ""
	intentConf := 0.0
	if a, ok := ans["intent_kind"]; ok {
		intentChoice = strings.TrimSpace(a.Choice)
		intentConf = a.Confidence
	}

	meta := MessageAIMeta{
		MessageID:     msg.ID,
		SensitiveHR:   pHR >= 0.75,
		DecisionModel: modelName,
		DecidedAt:     time.Now().UnixMilli(),
	}

	// 1. 自己发出的邮件
	if role == "sent_by_me" {
		meta.Category = "fyi_sent"
		meta.IntentLabel = "已发出"
		meta.Priority = "low"
		meta.Confidence = 90
		meta.Reason = "由你发出的邮件"
		return meta
	}

	// 2. 系统通知 / 外部系统待办（小程序管理员确认、考勤/OA 审批、权限确认等）
	isSysSender := isLikelySystemSenderEmail(msg.SenderName, msg.SenderEmail)
	if isSysSender || pAuto >= 0.65 || intentChoice == "portal_action" || intentChoice == "system_notice" {
		if pPortal >= 0.60 || intentChoice == "portal_action" {
			meta.IntentLabel = "系统待办"
			meta.Priority = "low"
			meta.Confidence = int(math.Round(math.Max(pPortal, intentConf) * 100))
			if role != "direct_to" {
				// 仅抄送/群发给邮件组/未直发我的系统待办不打扰主行动区
				meta.Category = "system"
				if role == "cc_only" {
					meta.Reason = "你在抄送列表的系统待办提醒，知悉即可"
				} else {
					meta.Reason = "未直接发给你的系统待办提醒，知悉即可"
				}
			} else {
				// 直发给我的外部系统待办进入「待你行动」（排在真人邮件之后，未归档前持续保留）
				meta.Category = "action"
				meta.Reason = "直发给你的系统待办，需在外部平台确认或审批（处理后归档即可销项）"
			}
		} else {
			meta.Category = "system"
			meta.IntentLabel = "系统通知"
			meta.Priority = "low"
			meta.Confidence = int(math.Round(math.Max(pAuto, intentConf) * 100))
			meta.Reason = "AI 识别为系统自动通知或周期播报"
		}
		return meta
	}

	// 3. 仅抄送（Cc）/ 邮件组群发 / 收件人里没有我：
	// 除非正文明确点名要求我本人回复（cc_only 兼容旧信号 cc_mentions_me），否则一律归为知悉类，不进入待你行动。
	// 待回应的会议邀请（request 且尚未回应）属于明确行动项，不在此处降级，避免误伤会议邀请。
	isPendingMeetingRequest := msg.Meeting != nil && msg.Meeting.MessageType == "request" && msg.Meeting.UserResponse == "none"
	if role != "direct_to" && !isPendingMeetingRequest {
		mentionProb := pExplicit
		if role == "cc_only" {
			mentionProb = math.Max(pCCMention, pExplicit)
		}
		if mentionProb < 0.75 {
			meta.Category = "cc"
			meta.Priority = "low"
			meta.Confidence = int(math.Round(math.Max(1-mentionProb, 0.80) * 100))
			switch role {
			case "cc_only":
				meta.IntentLabel = "仅抄送"
				meta.Reason = "你在抄送列表且正文未直接点名你回复，知悉即可"
			case "group_broadcast":
				meta.IntentLabel = "仅知悉"
				meta.Reason = "群发/邮件组通知，未点名你回复，知悉即可"
			default:
				meta.IntentLabel = "仅知悉"
				meta.Reason = "收件人未直接包含你且正文未点名你回复，知悉即可"
			}
			return meta
		}
	}

	// 4. 真人直发给我（或抄送/群发但明确点名我，或待回应会议邀请），且明确需要我回复邮件 / 拍板 / 确认会议
	if (pReply >= 0.65 || intentChoice == "decision" || intentChoice == "reply_needed" || (msg.Meeting != nil && msg.Meeting.MessageType == "request" && msg.Meeting.UserResponse == "none")) &&
		msg.LastVerb == "" {
		meta.Category = "action"
		switch {
		case msg.Meeting != nil && msg.Meeting.MessageType == "request":
			meta.IntentLabel = "会议确认"
		case intentChoice == "decision":
			meta.IntentLabel = "需拍板"
		default:
			meta.IntentLabel = "待答复"
		}
		if pUrgent >= 0.68 || msg.Importance == "high" {
			meta.Priority = "high"
		} else {
			meta.Priority = "medium"
		}
		meta.Confidence = int(math.Round(math.Max(pReply, intentConf) * 100))
		if meta.Priority == "high" {
			meta.Reason = fmt.Sprintf("真人发件需你%s（紧急度 %.0f%%）", meta.IntentLabel, pUrgent*100)
		} else {
			meta.Reason = fmt.Sprintf("真人发件需你%s（回复概率 %.0f%%）", meta.IntentLabel, pReply*100)
		}
		return meta
	}

	// 5. 其余一般知悉类邮件（或你已回复的邮件）
	meta.Category = "cc"
	if msg.LastVerb != "" {
		meta.IntentLabel = "已处理"
		meta.Reason = "你已回复或转发该邮件"
	} else {
		meta.IntentLabel = "仅知悉"
		meta.Reason = "信息同步类邮件，无需回复"
	}
	meta.Priority = "low"
	meta.Confidence = int(math.Round(math.Max(1-pReply, intentConf) * 100))
	return meta
}

var periodicReportSubjectKeywords = []string{
	"周报", "日报", "月报", "季报", "年报",
	"weekly report", "daily report", "会议纪要", "工作总结", "工作汇报",
}

func isPeriodicReportSubject(subject string) bool {
	lowerSubj := strings.ToLower(strings.TrimSpace(subject))
	for _, kw := range periodicReportSubjectKeywords {
		if strings.Contains(lowerSubj, kw) {
			return true
		}
	}
	return false
}

// evaluateSentExpectsReply 使用 System 1 判断一封已发邮件是否真的在等待对方回复（周报/汇报返回 false）。
func (s *MailService) evaluateSentExpectsReply(ctx context.Context, store *MailStore, cfg AIConfig, decisionKey string, msg MessageSummary) bool {
	if existing, ok, err := store.GetMessageAIMeta(msg.ID); err == nil && ok && existing.DecidedAt > 0 {
		if existing.Category == "waiting" {
			return true
		}
		if existing.Category == "fyi_sent" {
			return false
		}
	}
	// 快速本地兜底：常见周报/日报/月报/纪要标题直接排除（即使 AI 关闭或超时也能防误报）
	if isPeriodicReportSubject(msg.Subject) {
		_ = store.UpsertMessageAIMeta(MessageAIMeta{
			MessageID:     msg.ID,
			Category:      "fyi_sent",
			IntentLabel:   "周期汇报",
			Priority:      "low",
			Confidence:    95,
			Reason:        "汇报/纪要类邮件，通常无需对方回复",
			DecisionModel: "rule",
			DecidedAt:     time.Now().UnixMilli(),
		})
		return false
	}
	if !cfg.Enabled {
		return true
	}

	snippet := strings.TrimSpace(msg.BodyPreview)
	if _, _, bodyText, ok, bErr := store.GetCachedBody(msg.ID); bErr == nil && ok && strings.TrimSpace(bodyText) != "" {
		snippet = strings.TrimSpace(bodyText)
	}
	if len([]rune(snippet)) > 1000 {
		snippet = string([]rune(snippet)[:1000])
	}
	toNames := make([]string, 0, len(msg.To))
	for _, r := range msg.To {
		if n := strings.TrimSpace(r.Name); n != "" {
			toNames = append(toNames, n)
		} else if e := strings.TrimSpace(r.Email); e != "" {
			toNames = append(toNames, e)
		}
	}
	state := map[string]any{
		"subject":         msg.Subject,
		"to_recipients":   toNames,
		"content_snippet": snippet,
	}
	qCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	resp, _, callErr := s.callSystemOneWithKey(qCtx, cfg, decisionKey, state, buildSentFollowUpQuestions())
	cancel()
	if callErr != nil {
		return false
	}
	prob := 0.5
	if a, ok := resp.Answers["expects_recipient_reply"]; ok && a.Noul != nil {
		prob = *a.Noul
	}
	modelUsed := resp.Model
	if modelUsed == "" {
		modelUsed = cfg.DecisionModel
	}
	expects := prob >= 0.70
	cat := "fyi_sent"
	label := "无需回复"
	reason := fmt.Sprintf("单向汇报/同步邮件（期待回复概率 %.0f%%）", prob*100)
	if expects {
		cat = "waiting"
		label = "等回复"
		reason = fmt.Sprintf("明确期待对方回复（概率 %.0f%%）", prob*100)
	}
	_ = store.UpsertMessageAIMeta(MessageAIMeta{
		MessageID:     msg.ID,
		Category:      cat,
		IntentLabel:   label,
		Priority:      "medium",
		Confidence:    int(math.Round(math.Max(prob, 1-prob) * 100)),
		Reason:        reason,
		DecisionModel: modelUsed,
		DecidedAt:     time.Now().UnixMilli(),
	})
	return expects
}

func (s *MailService) attachAIMetaToSummaries(store *MailStore, msgs []MessageSummary) []MessageSummary {
	if len(msgs) == 0 || store == nil {
		return msgs
	}
	ids := make([]string, len(msgs))
	for i, m := range msgs {
		ids[i] = m.ID
	}
	metaMap, err := store.GetMessageAIMetaMap(ids)
	if err != nil || len(metaMap) == 0 {
		return msgs
	}
	for i := range msgs {
		if meta, ok := metaMap[msgs[i].ID]; ok {
			cp := meta
			msgs[i].AI = &cp
		}
	}
	return msgs
}

const (
	// autoDecisionConsecutiveFailureLimit 自动分流中连续多少次网络类失败即判定服务不可用并早停剩余请求。
	autoDecisionConsecutiveFailureLimit = 3
	// autoDecisionBreakerThreshold 自动分流连续多少轮失败后进入熔断（每轮已经早停，不会打满整批）。
	autoDecisionBreakerThreshold = 2
	// aiUnavailableLogInterval 服务不可用期间的最长日志间隔，避免每次同步/推送都刷日志。
	aiUnavailableLogInterval = 10 * time.Minute
)

// AnalyzeMessagesSystemOne 对指定邮件列表批量执行 System 1 毫秒级分类分流并持久化。
// force=false 用于自动路径（同步/推送/轮询）：决策服务熔断期间直接跳过，不向不可达的网关发起请求；
// force=true 为手动触发（今日聚焦「智能分类」/邮件列表快捷分类）：不受熔断限制，并重置熔断状态后立即重试。
func (s *MailService) AnalyzeMessagesSystemOne(ctx context.Context, accountID string, messageIDs []string, force bool) (map[string]MessageAIMeta, error) {
	return s.analyzeMessagesSystemOneBounded(ctx, accountID, messageIDs, force, autoDecisionConsecutiveFailureLimit)
}

// analyzeMessagesSystemOneBounded 是 AnalyzeMessagesSystemOne 的实现核心，consecutiveLimit 为连续网络类失败的早停阈值。
func (s *MailService) analyzeMessagesSystemOneBounded(ctx context.Context, accountID string, messageIDs []string, force bool, consecutiveLimit int) (map[string]MessageAIMeta, error) {
	store, err := s.ensureStore()
	if err != nil {
		return nil, err
	}
	cfg, decisionKey, err := s.resolveDecisionAIConfig(true)
	if err != nil {
		return nil, err
	}
	if !cfg.Enabled {
		return map[string]MessageAIMeta{}, nil
	}

	// 未显式指定 messageIDs 时，与今日聚焦保持一致拉取最近 80 封收件箱邮件，避免只跑前 25 封导致剩余未分流数永远卡住
	var targets []MessageSummary
	if len(messageIDs) == 0 {
		list, lErr := store.ListMessages(MessageListQuery{
			AccountID: accountID,
			View:      "inbox",
			Limit:     80,
		})
		if lErr != nil {
			return nil, lErr
		}
		targets = list
	} else {
		for _, id := range messageIDs {
			if m, gErr := store.GetMessageSummary(id); gErr == nil {
				targets = append(targets, m)
			}
			if len(targets) >= 80 {
				break
			}
		}
	}
	if len(targets) == 0 {
		return map[string]MessageAIMeta{}, nil
	}

	ids := make([]string, len(targets))
	for i, m := range targets {
		ids[i] = m.ID
	}
	existingMap, _ := store.GetMessageAIMetaMap(ids)

	// 只对确实需要请求模型的邮件判断熔断：没有待分类邮件时即使熔断中也应正常返回空结果
	hasPending := false
	for _, m := range targets {
		if force {
			hasPending = true
			break
		}
		if ex, ok := existingMap[m.ID]; !ok || ex.DecidedAt == 0 {
			hasPending = true
			break
		}
	}

	breaker := s.decisionBreaker(cfg)
	if !force && hasPending && !breaker.AllowAuto() {
		return map[string]MessageAIMeta{}, fmt.Errorf("%s", aiUnavailableMessage(AIModelDecision))
	}

	accountMap := make(map[string]Account)
	if accs, aErr := store.ListAccounts(); aErr == nil {
		for _, a := range accs {
			accountMap[a.ID] = a
		}
	}

	questions := buildDecisionQuestions()
	results := make(map[string]MessageAIMeta)
	var mu sync.Mutex
	var wg sync.WaitGroup
	// System 1 单次耗时约 40ms，并发度 6 可在 1 秒内完成 80 封收件箱全量分流
	sem := make(chan struct{}, 6)

	// 批量早停：连续 N 次网络类失败即视为服务不可用，取消剩余请求（已分派的请求随后会被跳过），
	// 失败邮件保持未分类，等退避到期或手动重试后再补。
	var camMu sync.Mutex
	consecutiveNetworkFails := 0
	callTimeoutFails := 0
	hadHealthyResult := false // 本轮是否至少有一次真正成功
	stopped := false
	batchErr := error(nil)
	if consecutiveLimit < 1 {
		consecutiveLimit = 1
	}
	stopBatch := func(reason error) {
		camMu.Lock()
		defer camMu.Unlock()
		if stopped {
			return
		}
		stopped = true
		batchErr = reason
	}
	batchStopped := func() bool {
		camMu.Lock()
		defer camMu.Unlock()
		return stopped
	}
	// 一次成功即打断「连续失败」：部分成功说明服务仍可达，后续网络类失败重新从 1 开始计数
	recordSuccess := func() {
		camMu.Lock()
		consecutiveNetworkFails = 0
		callTimeoutFails = 0
		hadHealthyResult = true
		camMu.Unlock()
	}
	recordFailure := func(fail aiCallFailure) {
		camMu.Lock()
		if fail.unavailable {
			consecutiveNetworkFails++
			shouldStop := consecutiveNetworkFails >= consecutiveLimit
			camMu.Unlock()
			if shouldStop {
				stopBatch(fail.err)
			}
			return
		}
		// 非网络类失败（配置/鉴权/取消）单独计数：大量超时取消通常说明用户已离开或上层超时，也应停下
		callTimeoutFails++
		timedOut := errors.Is(ctx.Err(), context.DeadlineExceeded)
		shouldStop := consecutiveNetworkFails == 0 && callTimeoutFails >= consecutiveLimit && timedOut
		camMu.Unlock()
		if shouldStop {
			stopBatch(fail.err)
		}
	}

	for _, msg := range targets {
		if !force {
			if ex, ok := existingMap[msg.ID]; ok && ex.DecidedAt > 0 {
				mu.Lock()
				results[msg.ID] = ex
				mu.Unlock()
				continue
			}
		}

		wg.Add(1)
		go func(m MessageSummary) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			if batchStopped() {
				return
			}

			snippet := strings.TrimSpace(m.BodyPreview)
			if _, _, bodyText, ok, bErr := store.GetCachedBody(m.ID); bErr == nil && ok && strings.TrimSpace(bodyText) != "" {
				snippet = strings.TrimSpace(bodyText)
			}
			if len([]rune(snippet)) > 1200 {
				snippet = string([]rune(snippet)[:1200])
			}

			acc := accountMap[m.AccountID]
			role := detectRecipientRole(acc.Email, acc.DisplayName, m)
			toRecipients := formatRecipientList(m.To)
			ccRecipients := formatRecipientList(m.Cc)
			state := map[string]any{
				"my_name":             acc.DisplayName,
				"my_email":            acc.Email,
				"my_role":             role,
				"to_recipients":       toRecipients,
				"cc_recipients":       ccRecipients,
				"recipient_count":     len(m.To) + len(m.Cc),
				"has_group_recipient": hasGroupRecipient(m.To, m.Cc),
				"sender":              fmt.Sprintf("%s <%s>", m.SenderName, m.SenderEmail),
				"subject":             m.Subject,
				"content_snippet":     snippet,
				"importance":          m.Importance,
				"is_meeting":          m.Meeting != nil,
				"already_replied":     m.LastVerb != "",
			}

			qCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			resp, _, callErr := s.callSystemOneWithKey(qCtx, cfg, decisionKey, state, questions)
			cancel()
			if callErr != nil {
				fail := newAICallFailure(AIModelDecision, callErr, nil, nil)
				if fail.unavailable {
					breaker.RequestFailed()
				}
				recordFailure(fail)
				return
			}
			breaker.RecordSuccess()
			recordSuccess()
			modelUsed := resp.Model
			if modelUsed == "" {
				modelUsed = cfg.DecisionModel
			}
			meta := evaluateDecisionTruthTable(m, role, resp.Answers, modelUsed)
			// 手动/强制分流不得把已发出邮件的「等回复（waiting）」跟进记录降级为 fyi_sent，
			// 否则会破坏「等 TA 回复」跟进雷达。
			if role == "sent_by_me" && meta.Category == "fyi_sent" {
				if ex, ok := existingMap[m.ID]; ok && ex.Category == "waiting" {
					meta.Category = ex.Category
					meta.IntentLabel = ex.IntentLabel
					meta.Priority = ex.Priority
					meta.Confidence = ex.Confidence
					meta.Reason = ex.Reason
				}
			}
			_ = store.UpsertMessageAIMeta(meta)
			mu.Lock()
			results[m.ID] = meta
			mu.Unlock()
		}(msg)
	}
	wg.Wait()

	camMu.Lock()
	batchFailed := stopped
	camMu.Unlock()

	// 熔断状态在每次请求返回时即已实时登记（失败计数 / 成功清零）。以下两种「整批没有任何成功」的情况
	// 再补记一次本轮失败，保证连续失败语义不打折：
	//   - 手动重试（force，穿透熔断，可重复重算同一批邮件）整批仍连不上 → 立即重新退避；
	//   - 自动批次首个请求就断开、来不及轮内触发熔断 → 立即进入退避。
	// 自动批次的常规早停已由逐请求登记覆盖，这里不再重复计数（避免退避档位被加速）。
	if batchFailed && !hadHealthyResult && (force || breaker.Snapshot().FailureStreak == 0) {
		breaker.BatchFailed()
	}
	s.emitAIUnavailableState()
	return results, batchErr
}

// triggerAutoDecisionAsync 在同步新邮件完成后后台静默执行 System 1 毫秒级分流，绝不阻塞同步响应。
// 单飞：同一时间只允许一个自动分流任务（同步/后台轮询/EAS push/IMAP 同步会频繁重复触发）。
// 熔断：决策服务连续失败进入退避期后直接跳过，不再向不可达的网关发起任何请求。
func (s *MailService) triggerAutoDecisionAsync(accountID string) {
	cfg, _, err := s.resolveDecisionAIConfig(false)
	if err != nil {
		return
	}
	if !cfg.Enabled || !cfg.AutoAnalyzeOnSync {
		return
	}
	if allow, blocker := s.autoDecisionGate(cfg); !allow {
		s.noteAIDecisionSkipped(blocker)
		return
	}
	// 已有自动分流任务在执行（可能跨账号）：本次触发直接合并跳过，不同步叠加请求
	if !s.autoDecisionMu.TryLock() {
		return
	}
	go func() {
		defer s.autoDecisionMu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if res, err := s.analyzeMessagesSystemOneBounded(ctx, accountID, nil, false, autoDecisionConsecutiveFailureLimit); err == nil && len(res) > 0 {
			_ = MailUpdated.Broadcast("ai-decision")
			s.notifyMenuBarSync()
			s.triggerAutoMenuBarOverviewAsync()
		}
	}()
}

// noteAIDecisionSkipped 记录一次因熔断被跳过的自动分流：
// 只在最近一次记录距今超过 10 分钟时打一条日志（同步/推送再频繁也不刷屏），并向前端广播可用性状态。
func (s *MailService) noteAIDecisionSkipped(blocker *AIUnavailableState) {
	if blocker == nil {
		return
	}
	s.aiBreakerMu.Lock()
	shouldLog := s.aiDecisionSkipLogAt.IsZero() || s.breakerNow().Sub(s.aiDecisionSkipLogAt) >= aiUnavailableLogInterval
	if shouldLog {
		s.aiDecisionSkipLogAt = s.breakerNow()
	}
	s.aiBreakerMu.Unlock()
	if shouldLog {
		log.Printf("ai decision breaker: 决策服务暂不可用（连续失败 %d 次），已跳过本次自动分流，约 %d 秒后重试", blocker.FailureStreak, blocker.RetryInSec)
	}
	s.emitAIUnavailableState()
}
