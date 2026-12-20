package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	mcpMaxTextAttachmentBytes = 64 * 1024 // 64KB 纯文本小附件读取上限
	mcpDefaultSearchLimit     = 10
	mcpMaxSearchLimit         = 30
	mcpMailURIPrefix          = "aura://mail/"
)

var mcpAllowedTextAttachmentExts = map[string]bool{
	".txt":  true,
	".md":   true,
	".json": true,
	".csv":  true,
	".log":  true,
}

func mcpToolDefinitions() []map[string]any {
	return []map[string]any{
		{
			"name":        "list_accounts",
			"description": "列出已在 Aura Mail 中显式授权给 Local MCP Server 的邮箱账号（不包含任何凭据与未授权账号；包含已缓存的暂停账号并标注 paused 状态）。",
			"inputSchema": map[string]any{
				"type":                 "object",
				"properties":           map[string]any{},
				"additionalProperties": false,
			},
		},
		{
			"name":        "get_today_briefing",
			"description": "获取已授权邮箱范围内的今日聚焦态势（待你行动、超期跟进与未读统计，已排除归档/稍后/已回复及敏感 HR 邮件并脱敏）。",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"account_id": map[string]any{"type": "string", "description": "可选，限定单个已授权账号 ID"},
				},
				"additionalProperties": false,
			},
		},
		{
			"name":        "search_messages",
			"description": "基于本地 SQLite 检索已授权邮箱的邮件摘要（零远端网络请求，排除密送人侧信道，自动过滤敏感 HR 邮件并脱敏）。",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"query":        map[string]any{"type": "string", "description": "搜索关键词"},
					"account_id":   map[string]any{"type": "string", "description": "可选，限定已授权账号 ID"},
					"sender":       map[string]any{"type": "string", "description": "可选，按发件人姓名或邮箱过滤"},
					"unread_only":  map[string]any{"type": "boolean", "description": "可选，仅返回未读邮件"},
					"starred_only": map[string]any{"type": "boolean", "description": "可选，仅返回星标邮件"},
					"limit":        map[string]any{"type": "integer", "description": "返回上限，默认 10，最大 30"},
				},
				"required":             []string{"query"},
				"additionalProperties": false,
			},
		},
		{
			"name":        "read_message",
			"description": "读取单封已授权邮件详情（优先读本地缓存，内容经 PII 脱敏与不可信边界包裹）。",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"message_id":               map[string]any{"type": "string", "description": "邮件 ID 或 aura://mail/<id> URI"},
					"fetch_if_missing":         map[string]any{"type": "boolean", "description": "本地未缓存正文时是否按需拉取远端（默认 false）"},
					"include_text_attachments": map[string]any{"type": "boolean", "description": "在权限开启时是否读取已下载的纯文本小附件（<=64KB，默认 false）"},
				},
				"required":             []string{"message_id"},
				"additionalProperties": false,
			},
		},
		{
			"name":        "create_draft",
			"description": "永久 Draft-Only：在 Aura Mail 本地草稿箱创建一封新草稿（不会发送、不会自动同步至服务器），需用户在界面人工核对后发送。",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"account_id": map[string]any{"type": "string", "description": "已授权目标账号 ID"},
					"to":         map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "收件人邮箱列表"},
					"cc":         map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "可选抄送邮箱列表"},
					"subject":    map[string]any{"type": "string", "description": "邮件主题"},
					"body":       map[string]any{"type": "string", "description": "纯文本草稿正文"},
				},
				"required":             []string{"account_id", "to", "subject", "body"},
				"additionalProperties": false,
			},
		},
		{
			"name":        "create_reply_draft",
			"description": "永久 Draft-Only：基于指定已授权邮件在本地草稿箱生成回复/回复全部草稿（不会发送、不会自动同步服务器；需同时开启 readEmails 与 createDrafts 权限）。",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"message_id": map[string]any{"type": "string", "description": "原邮件 ID 或 aura://mail/<id> URI"},
					"reply_all":  map[string]any{"type": "boolean", "description": "是否回复全部（默认 false）"},
					"body":       map[string]any{"type": "string", "description": "纯文本回复草稿正文"},
				},
				"required":             []string{"message_id", "body"},
				"additionalProperties": false,
			},
		},
	}
}

func mcpToolSuccess(data any) map[string]any {
	raw, _ := json.MarshalIndent(data, "", "  ")
	return map[string]any{
		"content": []map[string]any{
			{"type": "text", "text": string(raw)},
		},
	}
}

func mcpToolError(msg string) map[string]any {
	return map[string]any{
		"isError": true,
		"content": []map[string]any{
			{"type": "text", "text": msg},
		},
	}
}

func normalizeMCPMessageID(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if strings.HasPrefix(strings.ToLower(trimmed), mcpMailURIPrefix) {
		return strings.TrimSpace(trimmed[len(mcpMailURIPrefix):])
	}
	return trimmed
}

func (s *MailService) sanitizeMCPText(cfg MCPConfig, text string) string {
	if cfg.PIIRedaction {
		text = redactPIIForMCP(text)
	}
	return wrapUntrustedEmailContent(text)
}

func (s *MailService) sanitizeMCPAddresses(cfg MCPConfig, addrs []EmailAddress) []map[string]string {
	out := make([]map[string]string, 0, len(addrs))
	for _, a := range addrs {
		name := a.Name
		if strings.TrimSpace(name) != "" {
			name = s.sanitizeMCPText(cfg, name)
		}
		out = append(out, map[string]string{
			"name":  name,
			"email": a.Email,
		})
	}
	return out
}

func extractCachedPlainBody(store *MailStore, msg MessageSummary) (string, bool) {
	bt, bh, tx, ok, _ := store.GetCachedBodyChecked(msg.ID, msg)
	if !ok {
		return "", false
	}
	if strings.TrimSpace(tx) != "" {
		return tx, true
	}
	if bt == "html" {
		return stripHTMLToPlainText(bh), true
	}
	return "", true
}

func (s *MailService) authorizeMCPAccounts(store *MailStore, requestedAccountID string) (map[string]Account, []Account, error) {
	accounts, err := store.ListAccounts()
	if err != nil {
		return nil, nil, err
	}
	allowedMap := make(map[string]Account)
	allowedList := make([]Account, 0)
	for _, acc := range accounts {
		if acc.MCPAccessible {
			allowedMap[acc.ID] = acc
			allowedList = append(allowedList, acc)
		}
	}
	reqID := strings.TrimSpace(requestedAccountID)
	if reqID != "" {
		acc, ok := allowedMap[reqID]
		if !ok {
			return nil, nil, errors.New("目标账号不存在或未授权给 Local MCP Server")
		}
		return map[string]Account{acc.ID: acc}, []Account{acc}, nil
	}
	return allowedMap, allowedList, nil
}

func (s *MailService) executeMCPTool(ctx context.Context, clientName, toolName string, rawArgs json.RawMessage, start time.Time) map[string]any {
	store, err := s.ensureStore()
	if err != nil {
		s.recordMCPAudit(clientName, "tools/call", toolName, "", "error", "store_unavailable", start)
		return mcpToolError("本地数据库不可用")
	}
	cfg, err := store.GetMCPConfig()
	if err != nil {
		s.recordMCPAudit(clientName, "tools/call", toolName, "", "error", "config_unavailable", start)
		return mcpToolError("无法读取 MCP 配置")
	}

	switch toolName {
	case "list_accounts":
		_, allowed, err := s.authorizeMCPAccounts(store, "")
		if err != nil {
			s.recordMCPAudit(clientName, "tools/call", toolName, "", "error", "list_accounts_failed", start)
			return mcpToolError(err.Error())
		}
		out := make([]map[string]any, 0, len(allowed))
		for _, a := range allowed {
			out = append(out, map[string]any{
				"id":           a.ID,
				"label":        a.Label,
				"email":        a.Email,
				"provider":     string(a.Provider),
				"syncStatus":   a.SyncStatus,
				"paused":       a.Paused,
				"readOnlyMode": a.ReadOnlyMode,
			})
		}
		s.recordMCPAudit(clientName, "tools/call", toolName, fmt.Sprintf("%d 个已授权账号", len(out)), "allowed", "", start)
		return mcpToolSuccess(map[string]any{"accounts": out})

	case "get_today_briefing":
		if !cfg.Permissions.ReadEmails {
			s.recordMCPAudit(clientName, "tools/call", toolName, "", "blocked", "permission_denied", start)
			return mcpToolError("已关闭「读取邮件与简报」权限")
		}
		var args struct {
			AccountID string `json:"account_id"`
		}
		if len(strings.TrimSpace(string(rawArgs))) > 0 {
			if err := json.Unmarshal(rawArgs, &args); err != nil {
				s.recordMCPAudit(clientName, "tools/call", toolName, "", "error", "invalid_args", start)
				return mcpToolError("参数格式错误")
			}
		}
		data, err := s.buildMCPTodayBriefing(ctx, store, cfg, args.AccountID)
		if err != nil {
			s.recordMCPAudit(clientName, "tools/call", toolName, args.AccountID, "blocked", "account_denied", start)
			return mcpToolError(err.Error())
		}
		s.recordMCPAudit(clientName, "tools/call", toolName, args.AccountID, "allowed", "", start)
		return mcpToolSuccess(data)

	case "search_messages":
		if !cfg.Permissions.ReadEmails {
			s.recordMCPAudit(clientName, "tools/call", toolName, "", "blocked", "permission_denied", start)
			return mcpToolError("已关闭「读取邮件与简报」权限")
		}
		var args struct {
			Query       string `json:"query"`
			AccountID   string `json:"account_id"`
			Sender      string `json:"sender"`
			UnreadOnly  bool   `json:"unread_only"`
			StarredOnly bool   `json:"starred_only"`
			Limit       int    `json:"limit"`
		}
		if err := json.Unmarshal(rawArgs, &args); err != nil {
			s.recordMCPAudit(clientName, "tools/call", toolName, "", "error", "invalid_args", start)
			return mcpToolError("参数格式错误")
		}
		q := strings.TrimSpace(args.Query)
		if q == "" {
			s.recordMCPAudit(clientName, "tools/call", toolName, "", "error", "empty_query", start)
			return mcpToolError("搜索关键词不能为空")
		}
		res, skippedSensitive, err := s.runMCPSearch(store, cfg, q, args.AccountID, args.Sender, args.UnreadOnly, args.StarredOnly, args.Limit)
		if err != nil {
			s.recordMCPAudit(clientName, "tools/call", toolName, q, "blocked", "search_denied", start)
			return mcpToolError(err.Error())
		}
		reason := ""
		if skippedSensitive > 0 {
			reason = fmt.Sprintf("filtered_sensitive:%d", skippedSensitive)
		}
		s.recordMCPAudit(clientName, "tools/call", toolName, q, "allowed", reason, start)
		return mcpToolSuccess(res)

	case "read_message":
		if !cfg.Permissions.ReadEmails {
			s.recordMCPAudit(clientName, "tools/call", toolName, "", "blocked", "permission_denied", start)
			return mcpToolError("已关闭「读取邮件与简报」权限")
		}
		var args struct {
			MessageID              string `json:"message_id"`
			FetchIfMissing         bool   `json:"fetch_if_missing"`
			IncludeTextAttachments bool   `json:"include_text_attachments"`
		}
		if err := json.Unmarshal(rawArgs, &args); err != nil {
			s.recordMCPAudit(clientName, "tools/call", toolName, "", "error", "invalid_args", start)
			return mcpToolError("参数格式错误")
		}
		msgID := normalizeMCPMessageID(args.MessageID)
		if msgID == "" {
			s.recordMCPAudit(clientName, "tools/call", toolName, "", "error", "empty_message_id", start)
			return mcpToolError("message_id 不能为空")
		}
		data, targetSummary, status, reason, err := s.readMCPMessage(ctx, store, cfg, msgID, args.FetchIfMissing, args.IncludeTextAttachments)
		s.recordMCPAudit(clientName, "tools/call", toolName, targetSummary, status, reason, start)
		if err != nil {
			return mcpToolError(err.Error())
		}
		return mcpToolSuccess(data)

	case "create_draft":
		if !cfg.Permissions.CreateDrafts {
			s.recordMCPAudit(clientName, "tools/call", toolName, "", "blocked", "permission_denied", start)
			return mcpToolError("已关闭「允许创建本地草稿」权限")
		}
		var args struct {
			AccountID string   `json:"account_id"`
			To        []string `json:"to"`
			Cc        []string `json:"cc"`
			Subject   string   `json:"subject"`
			Body      string   `json:"body"`
		}
		if err := json.Unmarshal(rawArgs, &args); err != nil {
			s.recordMCPAudit(clientName, "tools/call", toolName, "", "error", "invalid_args", start)
			return mcpToolError("参数格式错误")
		}
		accountID := strings.TrimSpace(args.AccountID)
		if accountID == "" {
			s.recordMCPAudit(clientName, "tools/call", toolName, "", "error", "empty_account_id", start)
			return mcpToolError("account_id 不能为空")
		}
		if _, _, err := s.authorizeMCPAccounts(store, accountID); err != nil {
			s.recordMCPAudit(clientName, "tools/call", toolName, accountID, "blocked", "account_denied", start)
			return mcpToolError(err.Error())
		}
		toStr := strings.Join(cleanAddrSlice(args.To), ", ")
		if toStr == "" {
			s.recordMCPAudit(clientName, "tools/call", toolName, args.Subject, "error", "empty_recipients", start)
			return mcpToolError("收件人列表不能为空")
		}
		draft, err := store.SaveDraft(LocalDraft{
			AccountID:      accountID,
			To:             toStr,
			Cc:             strings.Join(cleanAddrSlice(args.Cc), ", "),
			Subject:        strings.TrimSpace(args.Subject),
			Body:           args.Body,
			SyncedToServer: false,
			Source:         "mcp-agent",
			SourceAgent:    sanitizeAuditText(clientName, 64),
		})
		if err != nil {
			s.recordMCPAudit(clientName, "tools/call", toolName, args.Subject, "error", "save_draft_failed", start)
			return mcpToolError("保存本地草稿失败：" + err.Error())
		}
		_ = MailUpdated.Broadcast("mcp-draft")
		s.recordMCPAudit(clientName, "tools/call", toolName, draft.Subject, "allowed", "draft_only", start)
		return mcpToolSuccess(map[string]any{
			"draftId":        draft.ID,
			"accountId":      draft.AccountID,
			"syncedToServer": false,
			"source":         draft.Source,
			"message":        "已写入 Aura Mail 本地草稿箱（永久 Draft-Only，请提示用户在客户端人工核对后发送）。",
		})

	case "create_reply_draft":
		if !cfg.Permissions.CreateDrafts || !cfg.Permissions.ReadEmails {
			s.recordMCPAudit(clientName, "tools/call", toolName, "", "blocked", "permission_denied", start)
			return mcpToolError("需要同时开启「读取邮件与简报」与「允许创建本地草稿」权限")
		}
		var args struct {
			MessageID string `json:"message_id"`
			ReplyAll  bool   `json:"reply_all"`
			Body      string `json:"body"`
		}
		if err := json.Unmarshal(rawArgs, &args); err != nil {
			s.recordMCPAudit(clientName, "tools/call", toolName, "", "error", "invalid_args", start)
			return mcpToolError("参数格式错误")
		}
		msgID := normalizeMCPMessageID(args.MessageID)
		if msgID == "" {
			s.recordMCPAudit(clientName, "tools/call", toolName, "", "error", "empty_message_id", start)
			return mcpToolError("message_id 不能为空")
		}
		msg, err := store.GetMessageSummary(msgID)
		if err != nil {
			s.recordMCPAudit(clientName, "tools/call", toolName, msgID, "error", "message_not_found", start)
			return mcpToolError("未找到指定邮件")
		}
		msg = s.attachAIMetaToSummaries(store, []MessageSummary{msg})[0]
		allowedMap, _, err := s.authorizeMCPAccounts(store, msg.AccountID)
		if err != nil {
			s.recordMCPAudit(clientName, "tools/call", toolName, msgID, "blocked", "account_denied", start)
			return mcpToolError(err.Error())
		}
		acc := allowedMap[msg.AccountID]
		cachedBody, _ := extractCachedPlainBody(store, msg)
		if cfg.Permissions.BlockSensitiveHR && isSensitiveHRMessage(msg, cachedBody) {
			s.recordMCPAudit(clientName, "tools/call", toolName, msgID, "blocked", "sensitive_hr_blocked", start)
			return mcpToolError("该邮件被判定为 HR/薪资敏感邮件，已按安全策略拦截")
		}
		toList, ccList := buildMCPReplyRecipients(acc.Email, msg, args.ReplyAll)
		subj := strings.TrimSpace(msg.Subject)
		if !strings.HasPrefix(strings.ToLower(subj), "re:") {
			subj = "Re: " + subj
		}
		draft, err := store.SaveDraft(LocalDraft{
			AccountID:        msg.AccountID,
			ReplyToMessageID: msg.ID,
			To:               strings.Join(toList, ", "),
			Cc:               strings.Join(ccList, ", "),
			Subject:          subj,
			Body:             args.Body,
			SyncedToServer:   false,
			Source:           "mcp-agent",
			SourceAgent:      sanitizeAuditText(clientName, 64),
		})
		if err != nil {
			s.recordMCPAudit(clientName, "tools/call", toolName, msgID, "error", "save_draft_failed", start)
			return mcpToolError("保存回复草稿失败：" + err.Error())
		}
		_ = MailUpdated.Broadcast("mcp-draft")
		s.recordMCPAudit(clientName, "tools/call", toolName, draft.Subject, "allowed", "draft_only", start)
		return mcpToolSuccess(map[string]any{
			"draftId":          draft.ID,
			"accountId":        draft.AccountID,
			"replyToMessageId": draft.ReplyToMessageID,
			"to":               toList,
			"cc":               ccList,
			"subject":          s.sanitizeMCPText(cfg, draft.Subject),
			"syncedToServer":   false,
			"source":           draft.Source,
			"message":          "已写入 Aura Mail 本地草稿箱（永久 Draft-Only，请提示用户在客户端人工核对后发送）。",
		})

	default:
		s.recordMCPAudit(clientName, "tools/call", toolName, "", "blocked", "tool_not_allowed", start)
		return mcpToolError("不支持或被禁用的工具：" + toolName)
	}
}

func (s *MailService) executeMCPResourceRead(ctx context.Context, clientName, uri string, start time.Time) (map[string]any, *jsonRPCError) {
	store, err := s.ensureStore()
	if err != nil {
		s.recordMCPAudit(clientName, "resources/read", "", uri, "error", "store_unavailable", start)
		return nil, &jsonRPCError{Code: -32603, Message: "本地数据库不可用"}
	}
	cfg, err := store.GetMCPConfig()
	if err != nil {
		return nil, &jsonRPCError{Code: -32603, Message: "无法读取 MCP 配置"}
	}
	if !cfg.Permissions.ReadEmails {
		s.recordMCPAudit(clientName, "resources/read", "", uri, "blocked", "permission_denied", start)
		return nil, &jsonRPCError{Code: -32001, Message: "已关闭「读取邮件与简报」权限"}
	}

	trimmed := strings.TrimSpace(uri)
	if trimmed == "aura://today/briefing" {
		data, err := s.buildMCPTodayBriefing(ctx, store, cfg, "")
		if err != nil {
			s.recordMCPAudit(clientName, "resources/read", "", trimmed, "blocked", "account_denied", start)
			return nil, &jsonRPCError{Code: -32001, Message: err.Error()}
		}
		raw, _ := json.MarshalIndent(data, "", "  ")
		s.recordMCPAudit(clientName, "resources/read", "", trimmed, "allowed", "", start)
		return map[string]any{
			"contents": []map[string]any{
				{"uri": trimmed, "mimeType": "application/json", "text": string(raw)},
			},
		}, nil
	}

	if strings.HasPrefix(strings.ToLower(trimmed), mcpMailURIPrefix) {
		msgID := normalizeMCPMessageID(trimmed)
		data, target, status, reason, err := s.readMCPMessage(ctx, store, cfg, msgID, false, false)
		s.recordMCPAudit(clientName, "resources/read", "", target, status, reason, start)
		if err != nil {
			return nil, &jsonRPCError{Code: -32001, Message: err.Error()}
		}
		raw, _ := json.MarshalIndent(data, "", "  ")
		return map[string]any{
			"contents": []map[string]any{
				{"uri": trimmed, "mimeType": "application/json", "text": string(raw)},
			},
		}, nil
	}

	s.recordMCPAudit(clientName, "resources/read", "", trimmed, "error", "resource_not_found", start)
	return nil, &jsonRPCError{Code: -32002, Message: "不支持的资源 URI：" + trimmed}
}

func (s *MailService) buildMCPTodayBriefing(ctx context.Context, store *MailStore, cfg MCPConfig, requestedAccountID string) (map[string]any, error) {
	_, allowed, err := s.authorizeMCPAccounts(store, requestedAccountID)
	if err != nil {
		return nil, err
	}
	if len(allowed) == 0 {
		return map[string]any{
			"securityNotice": mcpSecurityNotice,
			"accountCount":   0,
			"unreadCount":    0,
			"actionCount":    0,
			"waitingCount":   0,
			"actionItems":    []any{},
			"waitingItems":   []any{},
			"message":        "暂无授权给 Local MCP Server 的邮箱账号。",
		}, nil
	}

	unreadCount := 0
	seenFiltered := make(map[string]struct{})
	actionItems := make([]map[string]any, 0)
	waitingItems := make([]map[string]any, 0)

	for _, acc := range allowed {
		// 统计非归档、非稍后、非敏感的收件箱未读数
		if inboxMsgs, err := store.ListMessages(MessageListQuery{
			AccountID: acc.ID,
			View:      "inbox",
			Limit:     80,
		}); err == nil {
			inboxMsgs = s.attachAIMetaToSummaries(store, inboxMsgs)
			for _, m := range inboxMsgs {
				if m.LocalArchived || strings.TrimSpace(m.LocalSnoozedUntil) != "" {
					continue
				}
				bodyText := ""
				if m.BodyCached {
					bodyText, _ = extractCachedPlainBody(store, m)
				}
				if cfg.Permissions.BlockSensitiveHR && isSensitiveHRMessage(m, bodyText) {
					seenFiltered[m.ID] = struct{}{}
					continue
				}
				if !m.IsRead {
					unreadCount++
				}
			}
		}

		// 复用纯本地零网络模式简报口径（已排除归档/稍后/已回复，包含超期跟进且包含暂停账号）
		brief, err := s.getTodayBriefingInternal(ctx, acc.ID, false, true)
		if err != nil {
			continue
		}
		for _, m := range brief.ActionMessages {
			bodyText := ""
			if m.BodyCached {
				bodyText, _ = extractCachedPlainBody(store, m)
			}
			if cfg.Permissions.BlockSensitiveHR && isSensitiveHRMessage(m, bodyText) {
				seenFiltered[m.ID] = struct{}{}
				continue
			}
			preview := m.BodyPreview
			priority := "medium"
			if m.AI != nil {
				if strings.TrimSpace(m.AI.OneLineAsk) != "" {
					preview = m.AI.OneLineAsk
				}
				if m.AI.Priority != "" {
					priority = m.AI.Priority
				}
			}
			senderName := m.SenderName
			if strings.TrimSpace(senderName) != "" {
				senderName = s.sanitizeMCPText(cfg, senderName)
			}
			actionItems = append(actionItems, map[string]any{
				"uri":         mcpMailURIPrefix + m.ID,
				"messageId":   m.ID,
				"accountId":   m.AccountID,
				"subject":     s.sanitizeMCPText(cfg, m.Subject),
				"senderName":  senderName,
				"senderEmail": m.SenderEmail,
				"receivedAt":  m.ReceivedAt,
				"priority":    priority,
				"summary":     s.sanitizeMCPText(cfg, preview),
			})
		}

		for _, w := range brief.WaitingItems {
			m := w.Message
			bodyText := ""
			if m.BodyCached {
				bodyText, _ = extractCachedPlainBody(store, m)
			}
			if cfg.Permissions.BlockSensitiveHR && isSensitiveHRMessage(m, bodyText) {
				seenFiltered[m.ID] = struct{}{}
				continue
			}
			recipient := w.Recipient
			if strings.TrimSpace(recipient) != "" {
				recipient = s.sanitizeMCPText(cfg, recipient)
			}
			waitingItems = append(waitingItems, map[string]any{
				"uri":          mcpMailURIPrefix + m.ID,
				"messageId":    m.ID,
				"accountId":    m.AccountID,
				"subject":      s.sanitizeMCPText(cfg, m.Subject),
				"recipient":    recipient,
				"waitingHours": w.WaitingHours,
				"receivedAt":   m.ReceivedAt,
			})
		}
	}

	return map[string]any{
		"securityNotice":         mcpSecurityNotice,
		"accountCount":           len(allowed),
		"unreadCount":            unreadCount,
		"actionCount":            len(actionItems),
		"waitingCount":           len(waitingItems),
		"filteredSensitiveCount": len(seenFiltered),
		"actionItems":            actionItems,
		"waitingItems":           waitingItems,
	}, nil
}

func (s *MailService) runMCPSearch(store *MailStore, cfg MCPConfig, query, accountID, sender string, unreadOnly, starredOnly bool, limit int) (map[string]any, int, error) {
	if limit <= 0 {
		limit = mcpDefaultSearchLimit
	}
	if limit > mcpMaxSearchLimit {
		limit = mcpMaxSearchLimit
	}
	_, allowedList, err := s.authorizeMCPAccounts(store, accountID)
	if err != nil {
		return nil, 0, err
	}
	if len(allowedList) == 0 {
		return map[string]any{
			"securityNotice": mcpSecurityNotice,
			"results":        []any{},
			"message":        "暂无授权给 Local MCP Server 的邮箱账号。",
		}, 0, nil
	}

	candidateLimit := limit * 4
	if candidateLimit < 60 {
		candidateLimit = 60
	}
	if candidateLimit > 200 {
		candidateLimit = 200
	}
	candidates, err := store.SearchLocalForMCP(accountID, query, candidateLimit)
	if err != nil {
		return nil, 0, err
	}
	candidates = s.attachAIMetaToSummaries(store, candidates)

	senderFilter := strings.ToLower(strings.TrimSpace(sender))
	results := make([]map[string]any, 0, limit)
	skippedSensitive := 0

	for _, m := range candidates {
		if unreadOnly && m.IsRead {
			continue
		}
		if starredOnly && !m.LocalStarred {
			continue
		}
		if senderFilter != "" {
			sn := strings.ToLower(m.SenderName)
			se := strings.ToLower(m.SenderEmail)
			if !strings.Contains(sn, senderFilter) && !strings.Contains(se, senderFilter) {
				continue
			}
		}
		bodyText := ""
		if m.BodyCached {
			bodyText, _ = extractCachedPlainBody(store, m)
		}
		if cfg.Permissions.BlockSensitiveHR && isSensitiveHRMessage(m, bodyText) {
			skippedSensitive++
			continue
		}
		senderName := m.SenderName
		if strings.TrimSpace(senderName) != "" {
			senderName = s.sanitizeMCPText(cfg, senderName)
		}
		results = append(results, map[string]any{
			"uri":            mcpMailURIPrefix + m.ID,
			"messageId":      m.ID,
			"accountId":      m.AccountID,
			"subject":        s.sanitizeMCPText(cfg, m.Subject),
			"senderName":     senderName,
			"senderEmail":    m.SenderEmail,
			"receivedAt":     m.ReceivedAt,
			"isRead":         m.IsRead,
			"starred":        m.LocalStarred,
			"hasAttachments": m.HasAttachments,
			"preview":        s.sanitizeMCPText(cfg, m.BodyPreview),
		})
		if len(results) >= limit {
			break
		}
	}

	return map[string]any{
		"securityNotice":         mcpSecurityNotice,
		"query":                  query,
		"count":                  len(results),
		"filteredSensitiveCount": skippedSensitive,
		"results":                results,
	}, skippedSensitive, nil
}

func (s *MailService) readMCPMessage(ctx context.Context, store *MailStore, cfg MCPConfig, msgID string, fetchIfMissing, includeTextAttachments bool) (map[string]any, string, string, string, error) {
	msg, err := store.GetMessageSummary(msgID)
	if err != nil {
		return nil, msgID, "error", "message_not_found", errors.New("未找到指定邮件")
	}
	msg = s.attachAIMetaToSummaries(store, []MessageSummary{msg})[0]
	allowedMap, _, err := s.authorizeMCPAccounts(store, msg.AccountID)
	if err != nil {
		return nil, msgID, "blocked", "account_denied", err
	}
	acc := allowedMap[msg.AccountID]

	// 第一轮敏感检查（基于元数据与 AI 标记）
	if cfg.Permissions.BlockSensitiveHR && isSensitiveHRMessage(msg, "") {
		return nil, msgID, "blocked", "sensitive_hr_blocked", errors.New("该邮件被判定为 HR/薪资敏感邮件，已按安全策略拦截")
	}

	bodyCached := false
	plainBody := ""
	var attachments []AttachmentMeta

	if cached, ok := extractCachedPlainBody(store, msg); ok {
		bodyCached = true
		plainBody = cached
		attachments, _ = store.ListAttachments(msg.ID)
	} else if fetchIfMissing {
		if acc.Paused {
			return nil, msgID, "blocked", "account_paused", errors.New("目标账号已暂停同步，无法按需拉取远端正文")
		}
		detail, dErr := s.GetMessageDetail(ctx, msg.ID)
		if dErr != nil {
			return nil, msgID, "error", "remote_fetch_failed", fmt.Errorf("按需拉取远端正文失败：%v", dErr)
		}
		bodyCached = true
		if strings.TrimSpace(detail.BodyText) != "" {
			plainBody = detail.BodyText
		} else if detail.BodyType == "html" {
			plainBody = stripHTMLToPlainText(detail.BodyHTML)
		}
		attachments = detail.Attachments
	} else {
		attachments, _ = store.ListAttachments(msg.ID)
	}

	// 第二轮敏感检查（基于完整正文，防止仅正文含敏感词漏网）
	if cfg.Permissions.BlockSensitiveHR && isSensitiveHRMessage(msg, plainBody) {
		return nil, msgID, "blocked", "sensitive_hr_blocked", errors.New("该邮件正文被判定为 HR/薪资敏感邮件，已按安全策略拦截")
	}

	attOut := make([]map[string]any, 0, len(attachments))
	for _, att := range attachments {
		// 严禁暴露本地绝对路径 localPath
		entry := map[string]any{
			"id":          att.ID,
			"name":        att.Name,
			"contentType": att.ContentType,
			"sizeBytes":   att.SizeBytes,
			"isInline":    att.IsInline,
			"downloaded":  att.Downloaded,
		}
		if includeTextAttachments && cfg.Permissions.ReadAttachments && att.Downloaded {
			content, skipReason := readSafeMCPTextAttachment(store.attachmentDir, msg.AccountID, msg.ID, att)
			if skipReason != "" {
				entry["textContentSkippedReason"] = skipReason
			} else {
				// 第三轮敏感检查：若纯文本附件含 HR/薪资敏感词，直接拦截整封邮件
				if cfg.Permissions.BlockSensitiveHR && isSensitiveHRMessage(msg, content) {
					return nil, msgID, "blocked", "sensitive_hr_blocked", errors.New("该邮件附件包含 HR/薪资敏感内容，已按安全策略拦截")
				}
				entry["textContent"] = s.sanitizeMCPText(cfg, content)
			}
		}
		attOut = append(attOut, entry)
	}

	bodyPayload := ""
	hint := ""
	if bodyCached {
		bodyPayload = s.sanitizeMCPText(cfg, plainBody)
	} else {
		hint = "正文尚未缓存在本地；可传 fetch_if_missing: true 按需拉取，或在 Aura Mail 中打开该邮件。"
	}

	senderName := msg.SenderName
	if strings.TrimSpace(senderName) != "" {
		senderName = s.sanitizeMCPText(cfg, senderName)
	}
	res := map[string]any{
		"securityNotice": mcpSecurityNotice,
		"uri":            mcpMailURIPrefix + msg.ID,
		"messageId":      msg.ID,
		"accountId":      msg.AccountID,
		"subject":        s.sanitizeMCPText(cfg, msg.Subject),
		"senderName":     senderName,
		"senderEmail":    msg.SenderEmail,
		"to":             s.sanitizeMCPAddresses(cfg, msg.To),
		"cc":             s.sanitizeMCPAddresses(cfg, msg.Cc),
		"receivedAt":     msg.ReceivedAt,
		"isRead":         msg.IsRead,
		"bodyCached":     bodyCached,
		"body":           bodyPayload,
		"attachments":    attOut,
	}
	if hint != "" {
		res["hint"] = hint
	}
	return res, sanitizeAuditText(redactPIIForMCP(msg.Subject), 80), "allowed", "", nil
}

// readSafeMCPTextAttachment 仅允许读取当前邮件专属附件目录内、已下载、双端扩展名白名单、
// <=64KB 且无 NUL 字节的合法 UTF-8 纯文本文件，并通过句柄读取消除 stat/read TOCTOU。
func readSafeMCPTextAttachment(attachmentRoot, accountID, messageID string, att AttachmentMeta) (string, string) {
	if strings.TrimSpace(attachmentRoot) == "" || strings.TrimSpace(att.LocalPath) == "" {
		return "", "file_missing"
	}
	if !mcpAllowedTextAttachmentExts[strings.ToLower(filepath.Ext(att.Name))] {
		return "", "unsupported_extension"
	}
	msgBaseDir := filepath.Join(attachmentRoot, sanitizePathSegment(accountID), sanitizePathSegment(messageID))
	absBase, err := filepath.EvalSymlinks(msgBaseDir)
	if err != nil {
		return "", "path_out_of_scope"
	}
	absTarget, err := filepath.EvalSymlinks(att.LocalPath)
	if err != nil {
		return "", "file_missing"
	}
	rel, err := filepath.Rel(absBase, absTarget)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", "path_out_of_scope"
	}
	// 同时校验真实解析后文件扩展名，防止元数据篡改绕过白名单
	if !mcpAllowedTextAttachmentExts[strings.ToLower(filepath.Ext(absTarget))] {
		return "", "unsupported_extension"
	}
	f, err := os.Open(absTarget)
	if err != nil {
		return "", "file_missing"
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return "", "not_regular_file"
	}
	if info.Size() > mcpMaxTextAttachmentBytes {
		return "", "too_large"
	}
	raw, err := io.ReadAll(io.LimitReader(f, mcpMaxTextAttachmentBytes+1))
	if err != nil {
		return "", "read_failed"
	}
	if len(raw) > mcpMaxTextAttachmentBytes {
		return "", "too_large"
	}
	if !utf8.Valid(raw) {
		return "", "invalid_utf8"
	}
	for _, b := range raw {
		if b == 0 {
			return "", "binary_content"
		}
	}
	return string(raw), ""
}

func cleanAddrSlice(in []string) []string {
	out := make([]string, 0, len(in))
	seen := make(map[string]bool)
	for _, item := range in {
		trimmed := strings.TrimSpace(item)
		if trimmed == "" {
			continue
		}
		key := strings.ToLower(trimmed)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, trimmed)
	}
	return out
}

func buildMCPReplyRecipients(selfEmail string, msg MessageSummary, replyAll bool) (to, cc []string) {
	selfLower := strings.ToLower(strings.TrimSpace(selfEmail))
	seen := make(map[string]bool)
	addUnique := func(dst *[]string, addr string) {
		a := strings.TrimSpace(addr)
		if a == "" {
			return
		}
		low := strings.ToLower(a)
		if low == selfLower || seen[low] {
			return
		}
		seen[low] = true
		*dst = append(*dst, a)
	}
	addUnique(&to, msg.SenderEmail)
	if replyAll {
		for _, r := range msg.To {
			addUnique(&to, r.Email)
		}
		for _, r := range msg.Cc {
			addUnique(&cc, r.Email)
		}
	}
	if len(to) == 0 && strings.TrimSpace(msg.SenderEmail) != "" {
		to = append(to, strings.TrimSpace(msg.SenderEmail))
	}
	return to, cc
}

// ---- 暴露给前端设置的 MyGo IPC 接口 ----

func (s *MailService) fillMCPConfigRuntime(cfg MCPConfig) MCPConfig {
	cfg.Host = mcpLoopbackHost
	if s.creds != nil {
		if tok, err := s.creds.LoadMCPToken(); err == nil && tok != "" {
			cfg.HasToken = true
			cfg.TokenHint = maskMCPToken(tok)
		}
	}
	running, listenAddr, lastErr := s.mcpState().snapshot()
	cfg.Running = running
	cfg.ListenAddr = listenAddr
	cfg.LastError = lastErr
	return cfg
}

// GetMCPConfig 返回当前 Local MCP Server 配置与派生运行态（严禁包含明文 Token）。
func (s *MailService) GetMCPConfig() (MCPConfig, error) {
	store, err := s.ensureStore()
	if err != nil {
		return MCPConfig{}, err
	}
	cfg, err := store.GetMCPConfig()
	if err != nil {
		return MCPConfig{}, err
	}
	return s.fillMCPConfigRuntime(cfg), nil
}

// SaveMCPConfig 原子校验、切换本机 127.0.0.1 监听器并持久化配置。
// 若目标端口已被占用，则保持旧监听与旧持久化配置完全不变并返回错误。
func (s *MailService) SaveMCPConfig(cfg MCPConfig) (MCPConfig, error) {
	store, err := s.ensureStore()
	if err != nil {
		return MCPConfig{}, err
	}
	norm, err := normalizeMCPConfig(cfg)
	if err != nil {
		return MCPConfig{}, err
	}

	rt := s.mcpState()
	rt.opMu.Lock()
	defer rt.opMu.Unlock()

	if _, applyErr := s.applyMCPServerStateLocked(norm); applyErr != nil {
		prev, gErr := store.GetMCPConfig()
		if gErr != nil {
			prev = norm
		}
		return s.fillMCPConfigRuntime(prev), applyErr
	}

	saved, err := store.SaveMCPConfig(norm)
	if err != nil {
		return s.fillMCPConfigRuntime(norm), err
	}
	return s.fillMCPConfigRuntime(saved), nil
}

// RotateMCPToken 生成全新的高熵 Bearer Token 写入钥匙串，热更新运行中服务并清空旧会话。
func (s *MailService) RotateMCPToken() (MCPConfig, error) {
	if s.creds == nil {
		return MCPConfig{}, errors.New("钥匙串存储未初始化")
	}
	store, err := s.ensureStore()
	if err != nil {
		return MCPConfig{}, err
	}
	rt := s.mcpState()
	rt.opMu.Lock()
	defer rt.opMu.Unlock()

	tok, err := generateMCPToken()
	if err != nil {
		return MCPConfig{}, err
	}
	if err := s.creds.SaveMCPToken(tok); err != nil {
		return MCPConfig{}, err
	}
	rt.setTokenAndClearSessions(tok)
	cfg, err := store.GetMCPConfig()
	if err != nil {
		return MCPConfig{}, err
	}
	return s.fillMCPConfigRuntime(cfg), nil
}

// BuildMCPClientSnippet 按需从钥匙串读取 Token 并组装客户端接入片段，仅供用户点击复制时一次性写入剪贴板。
func (s *MailService) BuildMCPClientSnippet(format string) (string, error) {
	store, err := s.ensureStore()
	if err != nil {
		return "", err
	}
	cfg, err := store.GetMCPConfig()
	if err != nil {
		return "", err
	}
	rt := s.mcpState()
	rt.opMu.Lock()
	tok, err := s.ensureMCPToken()
	rt.opMu.Unlock()
	if err != nil {
		return "", err
	}
	endpoint := fmt.Sprintf("http://%s:%d/mcp", mcpLoopbackHost, cfg.Port)
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "claude-cli":
		return fmt.Sprintf(`claude mcp add --transport http aura-mail %s --header "Authorization: Bearer %s"`, endpoint, tok), nil
	case "codex-toml":
		return fmt.Sprintf("[mcp_servers.aura-mail]\nurl = %q\nhttp_headers = { Authorization = %q }\n", endpoint, "Bearer "+tok), nil
	default:
		snippet := map[string]any{
			"mcpServers": map[string]any{
				"aura-mail": map[string]any{
					"url": endpoint,
					"headers": map[string]any{
						"Authorization": "Bearer " + tok,
					},
				},
			},
		}
		raw, err := json.MarshalIndent(snippet, "", "  ")
		if err != nil {
			return "", err
		}
		return string(raw), nil
	}
}

// SetAccountMCPAccessible 显式授权或撤销单个账号的 MCP 读取权限。
func (s *MailService) SetAccountMCPAccessible(accountID string, accessible bool) (Account, error) {
	store, err := s.ensureStore()
	if err != nil {
		return Account{}, err
	}
	return store.SetAccountMCPAccessible(accountID, accessible)
}

// ListMCPAuditLogs 返回最近的 MCP 审计日志。
func (s *MailService) ListMCPAuditLogs(limit int) ([]MCPAuditLog, error) {
	store, err := s.ensureStore()
	if err != nil {
		return nil, err
	}
	return store.ListMCPAuditLogs(limit)
}

// ClearMCPAuditLogs 清空本地 MCP 审计日志。
func (s *MailService) ClearMCPAuditLogs() error {
	store, err := s.ensureStore()
	if err != nil {
		return err
	}
	return store.ClearMCPAuditLogs()
}
