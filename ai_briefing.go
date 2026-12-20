package main

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// WaitingFollowUpItem 表示「等 TA 回复」跟进雷达中超期未获对方回复的已发邮件。
type WaitingFollowUpItem struct {
	Message      MessageSummary `json:"message"`
	WaitingHours int            `json:"waitingHours"`
	Recipient    string         `json:"recipient"`
}

// AINoiseGroup 表示按类别折叠的 CC 或系统通知邮件组。
type AINoiseGroup struct {
	ID         string           `json:"id"`
	Title      string           `json:"title"`
	BadgeType  string           `json:"badgeType"` // cc | system
	Count      int              `json:"count"`
	Messages   []MessageSummary `json:"messages"`
	MessageIDs []string         `json:"messageIds"`
}

// TodayBriefingData 汇总「今日聚焦」页面的三大模块（纯本地毫秒级组装，按需调用大模型）。
type TodayBriefingData struct {
	ActionMessages  []MessageSummary      `json:"actionMessages"`
	WaitingItems    []WaitingFollowUpItem `json:"waitingItems"`
	NoiseGroups     []AINoiseGroup        `json:"noiseGroups"`
	UnanalyzedCount int                   `json:"unanalyzedCount"`
	FollowUpHours   int                   `json:"followUpHours"`
	// AIUnavailable 表示决策服务（邮件智能分类）当前熔断中：此时 unanalyzedCount 保留但从属于服务不可用提示，
	// 前端渲染一条中性提示 + 手动重试，而不是让每封邮件各自报错。
	AIUnavailable *AIUnavailableState `json:"aiUnavailable,omitempty"`
}

// GetTodayBriefing 基于本地 SQLite 与 System 1 分流结果毫秒级组装「今日聚焦」简报。
func (s *MailService) GetTodayBriefing(ctx context.Context, accountID string) (TodayBriefingData, error) {
	return s.getTodayBriefingInternal(ctx, accountID, true, false)
}

func (s *MailService) getTodayBriefingInternal(ctx context.Context, accountID string, allowRemoteAI, includePaused bool) (TodayBriefingData, error) {
	store, err := s.ensureStore()
	if err != nil {
		return TodayBriefingData{}, err
	}
	cfg := s.currentAIConfig()
	inboxMsgs, err := store.ListMessages(MessageListQuery{
		AccountID: accountID,
		View:      "inbox",
		Limit:     80,
	})
	if err != nil {
		return TodayBriefingData{}, err
	}
	inboxMsgs = s.attachAIMetaToSummaries(store, inboxMsgs)

	accounts, _ := store.ListAccounts()
	accMap := make(map[string]Account, len(accounts))
	for _, a := range accounts {
		accMap[a.ID] = a
	}

	actionList := make([]MessageSummary, 0)
	ccList := make([]MessageSummary, 0)
	sysList := make([]MessageSummary, 0)
	unanalyzed := 0

	for _, m := range inboxMsgs {
		if m.LocalArchived || m.LocalSnoozedUntil != "" {
			continue
		}
		if m.AI == nil || m.AI.DecidedAt == 0 {
			unanalyzed++
			continue
		}
		// 已回复/已转发（lastVerb 更新）的邮件不再显示为待答复，即使旧 AI 分类仍为 action
		if m.LastVerb != "" && m.AI.Category == "action" && m.AI.IntentLabel != "系统待办" {
			continue
		}
		switch m.AI.Category {
		case "action":
			actionList = append(actionList, m)
		case "system":
			// 兼容历史已分流记录：直发给我的「系统待办」在未归档前直接纳入「待你行动」
			if m.AI.IntentLabel == "系统待办" {
				acc := accMap[m.AccountID]
				if detectRecipientRole(acc.Email, acc.DisplayName, m) == "direct_to" {
					actionList = append(actionList, m)
					continue
				}
			}
			sysList = append(sysList, m)
		case "cc":
			ccList = append(ccList, m)
		}
	}

	// 待你行动：高优排前，同优先级按时间倒序
	priorityRank := func(p string) int {
		switch p {
		case "high":
			return 0
		case "medium":
			return 1
		default:
			return 2
		}
	}
	sort.SliceStable(actionList, func(i, j int) bool {
		pi := priorityRank(actionList[i].AI.Priority)
		pj := priorityRank(actionList[j].AI.Priority)
		if pi != pj {
			return pi < pj
		}
		return actionList[i].ReceivedAt > actionList[j].ReceivedAt
	})
	// 未归档的「系统待办」从本地 SQLite 独立查询并豁免 20 条窗口上限，保证收到更多邮件或更高优邮件后仍持续保留，
	// 直到用户归档处置才消失（符合 1144954 提交承诺的「未归档前持续保留」）。
	isActionTodo := func(m MessageSummary) bool {
		if m.AI == nil || m.AI.IntentLabel != "系统待办" {
			return false
		}
		// 兼容历史已分流记录：Category 为 action 或 system 的「系统待办」均归入待你行动
		return m.AI.Category == "action" || m.AI.Category == "system"
	}
	seenAction := make(map[string]struct{}, len(actionList))
	for _, m := range actionList {
		seenAction[m.ID] = struct{}{}
	}
	if sysTodos, tErr := store.ListUnarchivedSystemTodos(accountID, 60); tErr == nil && len(sysTodos) > 0 {
		for _, m := range sysTodos {
			if _, ok := seenAction[m.ID]; ok {
				continue
			}
			acc := accMap[m.AccountID]
			if detectRecipientRole(acc.Email, acc.DisplayName, m) != "direct_to" {
				continue
			}
			if attached := s.attachAIMetaToSummaries(store, []MessageSummary{m}); len(attached) == 1 {
				m = attached[0]
			}
			actionList = append(actionList, m)
			seenAction[m.ID] = struct{}{}
		}
	}
	// 先做 20 条窗口截断，但始终保留其中全部未归档系统待办（无论条数）
	if len(actionList) > 20 {
		kept := make([]MessageSummary, 0, 20+len(actionList))
		normalCount := 0
		for _, m := range actionList {
			if isActionTodo(m) {
				kept = append(kept, m)
				continue
			}
			if normalCount < 20 {
				kept = append(kept, m)
				normalCount++
			}
		}
		actionList = kept
	}

	// 跟进雷达：扫描近 14 天内自己发出的邮件，MCP 路径走纯本地零网络模式
	waitingItems := s.computeWaitingFollowUps(ctx, store, cfg, accountID, cfg.FollowUpHours, allowRemoteAI, includePaused)

	noiseGroups := make([]AINoiseGroup, 0, 2)
	if len(ccList) > 0 {
		ids := make([]string, len(ccList))
		for i, m := range ccList {
			ids[i] = m.ID
		}
		noiseGroups = append(noiseGroups, AINoiseGroup{
			ID:         "noise-cc",
			Title:      "抄送与知悉类邮件",
			BadgeType:  "cc",
			Count:      len(ccList),
			Messages:   ccList,
			MessageIDs: ids,
		})
	}
	if len(sysList) > 0 {
		ids := make([]string, len(sysList))
		for i, m := range sysList {
			ids[i] = m.ID
		}
		noiseGroups = append(noiseGroups, AINoiseGroup{
			ID:         "noise-system",
			Title:      "系统通知与自动播报",
			BadgeType:  "system",
			Count:      len(sysList),
			Messages:   sysList,
			MessageIDs: ids,
		})
	}

	return TodayBriefingData{
		ActionMessages:  actionList,
		WaitingItems:    waitingItems,
		NoiseGroups:     noiseGroups,
		UnanalyzedCount: unanalyzed,
		FollowUpHours:   cfg.FollowUpHours,
		AIUnavailable:   s.unavailableState(cfg),
	}, nil
}

func (s *MailService) computeWaitingFollowUps(ctx context.Context, store *MailStore, cfg AIConfig, accountID string, thresholdHours int, allowRemoteAI, includePaused bool) []WaitingFollowUpItem {
	if thresholdHours <= 0 {
		thresholdHours = 48
	}
	accounts, err := store.ListAccounts()
	if err != nil {
		return []WaitingFollowUpItem{}
	}
	now := time.Now()
	maxAgeMs := now.AddDate(0, 0, -14).UnixMilli()
	cutoffMs := now.Add(-time.Duration(thresholdHours) * time.Hour).UnixMilli()

	items := make([]WaitingFollowUpItem, 0)
	// 仅在确实需要调用 System 1 判定已发邮件时懒加载一次决策配置与密钥，跨账号复用避免无效读钥匙串
	var sentKey string
	sentKeyLoaded := false
	for _, acc := range accounts {
		if !includePaused && acc.Paused {
			continue
		}
		if accountID != "" && accountID != "all" && acc.ID != accountID {
			continue
		}
		folders, fErr := store.ListFolders(acc.ID)
		if fErr != nil {
			continue
		}
		var sentFolderID string
		for _, f := range folders {
			if f.FolderType == "sent" {
				sentFolderID = f.ID
				break
			}
		}
		if sentFolderID == "" {
			continue
		}
		sentMsgs, mErr := store.ListMessages(MessageListQuery{
			AccountID: acc.ID,
			FolderID:  sentFolderID,
			View:      "folder",
			Limit:     30,
		})
		if mErr != nil {
			continue
		}
		for _, sm := range sentMsgs {
			if sm.LocalArchived || sm.ReceivedAt < maxAgeMs || sm.ReceivedAt > cutoffMs {
				continue
			}
			// 过滤发给自己的测试/备忘邮件
			if len(sm.To) == 1 && strings.EqualFold(strings.TrimSpace(sm.To[0].Email), strings.TrimSpace(acc.Email)) {
				continue
			}
			// 检查同会话是否已有他人在发出之后回复
			hasLaterReply := false
			if sm.ConversationID != "" {
				if thread, tErr := store.ListConversationMessages(acc.ID, sm.ConversationID, sm.ID); tErr == nil {
					for _, tm := range thread {
						if tm.ReceivedAt > sm.ReceivedAt+5000 && !strings.EqualFold(strings.TrimSpace(tm.SenderEmail), strings.TrimSpace(acc.Email)) {
							hasLaterReply = true
							break
						}
					}
				}
			}
			if hasLaterReply {
				continue
			}
			if !allowRemoteAI {
				// 纯本地零网络模式：仅读取既有 AI 缓存或本地周期汇报标题规则，绝不发起 HTTP 请求或读钥匙串
				if existing, ok, mErr := store.GetMessageAIMeta(sm.ID); mErr == nil && ok && existing.DecidedAt > 0 {
					if existing.Category != "waiting" {
						continue
					}
				} else if isPeriodicReportSubject(sm.Subject) {
					continue
				}
			} else {
				// 用 System 1（带本地缓存）判定该已发邮件是否确实期待对方回复，排除周报/日报/工作汇报等单向邮件
				if !sentKeyLoaded && cfg.Enabled {
					if resolvedCfg, key, rErr := s.resolveDecisionAIConfig(true); rErr == nil {
						cfg = resolvedCfg
						sentKey = key
					}
					sentKeyLoaded = true
				}
				if !s.evaluateSentExpectsReply(ctx, store, cfg, sentKey, sm) {
					continue
				}
			}
			recipient := "收件人"
			if len(sm.To) > 0 {
				recipient = sm.To[0].Name
				if recipient == "" {
					recipient = sm.To[0].Email
				}
				if len(sm.To) > 1 {
					recipient = fmt.Sprintf("%s 等 %d 人", recipient, len(sm.To))
				}
			}
			hours := int(now.Sub(time.UnixMilli(sm.ReceivedAt)).Hours())
			items = append(items, WaitingFollowUpItem{
				Message:      sm,
				WaitingHours: hours,
				Recipient:    recipient,
			})
			if len(items) >= 12 {
				break
			}
		}
	}
	return items
}

// GenerateNoiseDigest 按需调用 System 2 (DeepSeek) 将一组折叠的 CC/系统邮件压缩成 2~3 行简报结论。
func (s *MailService) GenerateNoiseDigest(ctx context.Context, messageIDs []string) (string, error) {
	store, err := s.ensureStore()
	if err != nil {
		return "", err
	}
	cfg, err := s.GetAIConfig()
	if err != nil {
		return "", err
	}
	if !cfg.Enabled {
		return "", errors.New("AI 引擎当前已关闭，请在「设置 → AI 引擎」中开启")
	}
	if len(messageIDs) == 0 {
		return "", errors.New("没有可汇总的邮件")
	}
	var sb strings.Builder
	count := 0
	for _, id := range messageIDs {
		m, gErr := store.GetMessageSummary(id)
		if gErr != nil {
			continue
		}
		count++
		fmt.Fprintf(&sb, "%d. [%s] %s — %s\n", count, m.SenderName, m.Subject, strings.TrimSpace(m.BodyPreview))
		if count >= 20 {
			break
		}
	}
	if count == 0 {
		return "", errors.New("未找到对应邮件内容")
	}

	sysPrompt := "你是 Aura Mail 邮件简报助手。请将以下多封抄送/系统通知邮件按主题归纳为 2~4 条极简中文结论（用 • 开头），重点指出有无异常、账单金额或值得留意的变更；全部正常则一句话放心概括。"
	llmCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	reply, _, _, err := s.callChatCompletions(llmCtx, cfg, sysPrompt, sb.String(), false, 400)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(reply), nil
}
