package main

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestAIConfigGuardrailAndConnectivity(t *testing.T) {
	if _, err := validateAIEndpointGuardrail("http://127.0.0.1:8000/v1/systemone", true); err != nil {
		t.Fatalf("本机回环地址应被纯内网隔离放行：%v", err)
	}
	if _, err := validateAIEndpointGuardrail("https://api.openai.com/v1/chat/completions", true); err == nil {
		t.Fatalf("纯内网隔离开启时应硬拦截公网模型地址")
	}
	if _, err := validateAIEndpointGuardrail("https://api.openai.com/v1/chat/completions", false); err != nil {
		t.Fatalf("关闭纯内网隔离后应允许合法 HTTPS 地址：%v", err)
	}

	mockAI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/systemone":
			_, _ = w.Write([]byte(`{"answers":{"needs_action":{"type":"noul","noul":0.95}},"latency_ms":28.5,"model":"decision-model-preview"}`))
		case "/v1/chat/completions":
			_, _ = w.Write([]byte(`{"model":"deepseek-chat","choices":[{"message":{"role":"assistant","content":"大模型连通成功"}}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mockAI.Close()

	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开测试数据库失败：%v", err)
	}
	defer store.Close()

	creds := newCredentialStoreWithBackend(newMemorySecretBackend())
	svc := &MailService{
		store:        store,
		creds:        creds,
		aiHTTPClient: mockAI.Client(),
	}

	saved, err := svc.SaveAIConfig(SaveAIConfigInput{
		Enabled:           true,
		DecisionEndpoint:  mockAI.URL + "/v1/systemone",
		DecisionModel:     "decision-model",
		DecisionAPIKey:    "sk-test-decision",
		LLMEndpoint:       mockAI.URL + "/v1/chat/completions",
		LLMModel:          "deepseek-chat",
		IntranetOnly:      true,
		ReplyTone:         "concise",
		FollowUpHours:     48,
		AutoAnalyzeOnSync: true,
	})
	if err != nil {
		t.Fatalf("保存 AI 配置失败：%v", err)
	}
	if !saved.DecisionHasKey || saved.LLMHasKey {
		t.Fatalf("Keychain 密钥状态不符合预期：%+v", saved)
	}

	res1, err := svc.TestAIConnection(context.Background(), "decision")
	if err != nil || !res1.OK || !strings.Contains(res1.Message, "连接成功") {
		t.Fatalf("邮件智能分类连接测试失败：%+v err=%v", res1, err)
	}
	res2, err := svc.TestAIConnection(context.Background(), "llm")
	if err != nil || !res2.OK || !strings.Contains(res2.Message, "大模型连通成功") {
		t.Fatalf("大模型连通测试失败：%+v err=%v", res2, err)
	}
}

func TestSystemOneDecisionTriageAndTruthTable(t *testing.T) {
	mockJev := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"answers": {
				"needs_email_reply": {"type":"noul","noul":0.92},
				"needs_external_portal_action": {"type":"noul","noul":0.04},
				"is_automated_notice": {"type":"noul","noul":0.05},
				"cc_mentions_me": {"type":"noul","noul":0.10},
				"is_urgent": {"type":"noul","noul":0.85},
				"is_sensitive_hr": {"type":"noul","noul":0.10},
				"intent_kind": {"type":"choice","choice":"decision","confidence":0.94}
			},
			"latency_ms": 34.2,
			"model": "decision-model-preview"
		}`))
	}))
	defer mockJev.Close()

	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	defer store.Close()

	acc := Account{ID: "acc-ai-1", Label: "公司", Email: "me@corp.internal", Provider: ProviderExchangeEWS, Endpoint: "https://mail.corp.internal/EWS/Exchange.asmx", AuthMode: "basic"}
	_ = store.UpsertAccount(acc)
	inbox := Folder{ID: folderLocalID(acc.ID, "inbox"), AccountID: acc.ID, RemoteID: "inbox", DisplayName: "收件箱", FolderType: "inbox"}
	_ = store.UpsertFolders([]Folder{inbox})

	m1 := MessageSummary{
		ID:          messageLocalID(acc.ID, "m-decision"),
		AccountID:   acc.ID,
		FolderID:    inbox.ID,
		RemoteID:    "m-decision",
		Subject:     "请拍板 Q1 预算方案",
		SenderName:  "陈总",
		SenderEmail: "vp@corp.internal",
		To:          []EmailAddress{{Name: "我", Email: "me@corp.internal"}},
		BodyPreview: "请今天 18:00 前确认是否保留 4 张 GPU 节点预算。",
		ReceivedAt:  1797177000000,
	}
	_ = store.UpsertMessageSummaries([]MessageSummary{m1})

	svc := &MailService{
		store:        store,
		creds:        newCredentialStoreWithBackend(newMemorySecretBackend()),
		aiHTTPClient: mockJev.Client(),
	}
	_, _ = svc.SaveAIConfig(SaveAIConfigInput{
		Enabled:          true,
		DecisionEndpoint: mockJev.URL + "/v1/systemone",
		DecisionModel:    "decision-model",
		LLMEndpoint:      mockJev.URL + "/v1/chat/completions",
		LLMModel:         "deepseek-chat",
		IntranetOnly:     true,
	})

	res, err := svc.AnalyzeMessagesSystemOne(context.Background(), acc.ID, []string{m1.ID}, true)
	if err != nil {
		t.Fatalf("System 1 分流失败：%v", err)
	}
	meta := res[m1.ID]
	if meta.Category != "action" || meta.IntentLabel != "需拍板" || meta.Priority != "high" || meta.Confidence < 90 {
		t.Fatalf("期望判定为高优需拍板，实际：%+v", meta)
	}

	// 验证 ListMessages 自动附带 AI 元数据
	listed, err := svc.ListMessages(MessageListQuery{AccountID: acc.ID, View: "inbox"})
	if err != nil || len(listed) != 1 || listed[0].AI == nil || listed[0].AI.IntentLabel != "需拍板" {
		t.Fatalf("期望 ListMessages 自动附带 AI 决策结果，实际：%+v err=%v", listed, err)
	}
}

func TestLLMSummarizeAndDraftOnly(t *testing.T) {
	mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"model":"deepseek-chat","choices":[{"message":{"role":"assistant","content":"{\"oneLineAsk\":\"确认本周五18:00上线方案\",\"summaryPoints\":[\"集成测试全部通过\",\"需要技术负责人拍板发布窗口\"],\"deadline\":\"本周五 18:00\",\"extractedAction\":{\"type\":\"task\",\"label\":\"确认上线发布\",\"detail\":\"回复确认周五发布窗口\"},\"intentReplies\":[{\"id\":\"r1\",\"label\":\"同意按期上线\",\"tone\":\"approve\",\"draftBody\":\"你好，方案已确认，同意按周五 18:00 窗口上线。\"}]}"}}]}`))
	}))
	defer mockLLM.Close()

	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	defer store.Close()

	acc := Account{ID: "acc-llm-1", Label: "公司", Email: "me@corp.internal", Provider: ProviderExchangeEWS, Endpoint: "https://mail.corp.internal/EWS/Exchange.asmx", AuthMode: "basic"}
	_ = store.UpsertAccount(acc)
	inbox := Folder{ID: folderLocalID(acc.ID, "inbox"), AccountID: acc.ID, RemoteID: "inbox", DisplayName: "收件箱", FolderType: "inbox"}
	_ = store.UpsertFolders([]Folder{inbox})

	msg := MessageSummary{
		ID:          messageLocalID(acc.ID, "m-sum"),
		AccountID:   acc.ID,
		FolderID:    inbox.ID,
		RemoteID:    "m-sum",
		Subject:     "上线发布确认",
		SenderName:  "研发",
		SenderEmail: "dev@corp.internal",
		BodyPreview: "测试已通过，请确认周五 18:00 发布。",
		ReceivedAt:  1797177000000,
		BodyCached:  true,
	}
	_ = store.UpsertMessageSummaries([]MessageSummary{msg})
	_ = store.SaveCachedBody(msg.ID, "text", "", "测试已全部通过，请你确认本周五 18:00 是否按期发布。", 200)

	svc := &MailService{
		store:        store,
		creds:        newCredentialStoreWithBackend(newMemorySecretBackend()),
		aiHTTPClient: mockLLM.Client(),
	}
	_, _ = svc.SaveAIConfig(SaveAIConfigInput{
		Enabled:          true,
		DecisionEndpoint: mockLLM.URL + "/v1/systemone",
		DecisionModel:    "decision-model",
		LLMEndpoint:      mockLLM.URL + "/v1/chat/completions",
		LLMModel:         "deepseek-chat",
		IntranetOnly:     true,
	})

	meta, err := svc.SummarizeMessageWithAI(context.Background(), msg.ID, false)
	if err != nil {
		t.Fatalf("AI 摘要失败：%v", err)
	}
	if meta.OneLineAsk != "确认本周五18:00上线方案" || len(meta.SummaryPoints) != 2 || len(meta.IntentReplies) != 1 {
		t.Fatalf("AI 摘要字段不符合预期：%+v", meta)
	}
	if meta.ExtractedAction == nil || meta.ExtractedAction.Label != "确认上线发布" {
		t.Fatalf("期望解析出建议行动项，实际：%+v", meta.ExtractedAction)
	}
}

func TestTodayBriefingAndWaitingRadar(t *testing.T) {
	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	defer store.Close()

	acc := Account{ID: "acc-brief", Label: "公司", Email: "me@corp.internal", Provider: ProviderExchangeEWS, Endpoint: "https://mail.corp.internal/EWS/Exchange.asmx", AuthMode: "basic"}
	_ = store.UpsertAccount(acc)
	inbox := Folder{ID: folderLocalID(acc.ID, "inbox"), AccountID: acc.ID, RemoteID: "inbox", DisplayName: "收件箱", FolderType: "inbox"}
	sent := Folder{ID: folderLocalID(acc.ID, "sent"), AccountID: acc.ID, RemoteID: "sent", DisplayName: "已发送", FolderType: "sent"}
	_ = store.UpsertFolders([]Folder{inbox, sent})

	now := time.Now()
	mAction := MessageSummary{ID: messageLocalID(acc.ID, "a1"), AccountID: acc.ID, FolderID: inbox.ID, RemoteID: "a1", Subject: "预算拍板", SenderName: "陈总", SenderEmail: "vp@corp.internal", ReceivedAt: now.UnixMilli()}
	mSys := MessageSummary{ID: messageLocalID(acc.ID, "s1"), AccountID: acc.ID, FolderID: inbox.ID, RemoteID: "s1", Subject: "构建成功通知", SenderName: "CI", SenderEmail: "noreply@corp.internal", ReceivedAt: now.UnixMilli() - 1000}
	mSent := MessageSummary{ID: messageLocalID(acc.ID, "w1"), AccountID: acc.ID, FolderID: sent.ID, RemoteID: "w1", ConversationID: "conv-w1", Subject: "请确认采购协议", SenderName: "我", SenderEmail: "me@corp.internal", To: []EmailAddress{{Name: "法务张敏", Email: "legal@corp.internal"}}, ReceivedAt: now.Add(-60 * time.Hour).UnixMilli()}
	_ = store.UpsertMessageSummaries([]MessageSummary{mAction, mSys, mSent})

	_ = store.UpsertMessageAIMeta(MessageAIMeta{MessageID: mAction.ID, Category: "action", IntentLabel: "需拍板", Priority: "high", DecidedAt: now.UnixMilli()})
	_ = store.UpsertMessageAIMeta(MessageAIMeta{MessageID: mSys.ID, Category: "system", IntentLabel: "系统通知", Priority: "low", DecidedAt: now.UnixMilli()})

	svc := &MailService{store: store, creds: newCredentialStoreWithBackend(newMemorySecretBackend())}
	_, _ = svc.SaveAIConfig(SaveAIConfigInput{Enabled: false, IntranetOnly: true, FollowUpHours: 48})
	briefing, err := svc.GetTodayBriefing(context.Background(), acc.ID)
	if err != nil {
		t.Fatalf("获取今日聚焦失败：%v", err)
	}
	if len(briefing.ActionMessages) != 1 || len(briefing.WaitingItems) != 1 || len(briefing.NoiseGroups) != 1 {
		t.Fatalf("期望 1 项待行动、1 项跟进雷达、1 组系统噪音，实际：%+v", briefing)
	}
	if briefing.WaitingItems[0].WaitingHours < 59 || briefing.WaitingItems[0].Recipient != "法务张敏" {
		t.Fatalf("跟进雷达信息不符合预期：%+v", briefing.WaitingItems[0])
	}
}

func TestDecisionTruthTableExcludesSystemPortalsCCAndWeeklyReports(t *testing.T) {
	f := func(v float64) *float64 { return &v }

	// 1. 考勤审批/安全中心设备激活/需求确认：归入 system / 系统待办，绝不进入 action / 待答复
	ehrMsg := MessageSummary{
		ID:          "m-ehr",
		Subject:     "【考勤管理】周远提交的请假单需要您审批",
		SenderName:  "ehr",
		SenderEmail: "ehr@corp.internal",
		To:          []EmailAddress{{Name: "张明", Email: "zhangming@example.com"}},
	}
	ehrMeta := evaluateDecisionTruthTable(ehrMsg, "direct_to", map[string]systemOneAnswer{
		"needs_email_reply":            {Type: "noul", Noul: f(0.12)},
		"needs_external_portal_action": {Type: "noul", Noul: f(0.95)},
		"is_automated_notice":          {Type: "noul", Noul: f(0.97)},
		"intent_kind":                  {Type: "choice", Choice: "portal_action", Confidence: 0.96},
	}, "jev")
	if ehrMeta.Category != "action" || ehrMeta.IntentLabel != "系统待办" || ehrMeta.Priority != "low" {
		t.Fatalf("直发给我的外部系统待办应归类为 action/系统待办(low)，实际：%+v", ehrMeta)
	}
	ehrCCMeta := evaluateDecisionTruthTable(ehrMsg, "cc_only", map[string]systemOneAnswer{
		"needs_email_reply":            {Type: "noul", Noul: f(0.12)},
		"needs_external_portal_action": {Type: "noul", Noul: f(0.95)},
		"is_automated_notice":          {Type: "noul", Noul: f(0.97)},
		"intent_kind":                  {Type: "choice", Choice: "portal_action", Confidence: 0.96},
	}, "jev")
	if ehrCCMeta.Category != "system" || ehrCCMeta.IntentLabel != "系统待办" {
		t.Fatalf("仅抄送的系统待办应保持 system/系统待办，实际：%+v", ehrCCMeta)
	}

	// 2. 林晓发给老板并抄送我的邮件：正文未点名我，即使对主收件人有回复诉求，我也应归为 cc / 仅抄送
	ccMsg := MessageSummary{
		ID:          "m-cc",
		Subject:     "Re: 研发资源支持",
		SenderName:  "林晓",
		SenderEmail: "linxiao@example.com",
		To:          []EmailAddress{{Name: "周远", Email: "zhouyuan@example.com"}},
		Cc:          []EmailAddress{{Name: "张明", Email: "zhangming@example.com"}},
	}
	role := detectRecipientRole("zhangming@example.com", "张明", ccMsg)
	if role != "cc_only" {
		t.Fatalf("期望识别为 cc_only，实际：%s", role)
	}
	ccMeta := evaluateDecisionTruthTable(ccMsg, role, map[string]systemOneAnswer{
		"needs_email_reply":            {Type: "noul", Noul: f(0.88)},
		"needs_external_portal_action": {Type: "noul", Noul: f(0.02)},
		"is_automated_notice":          {Type: "noul", Noul: f(0.03)},
		"cc_mentions_me":               {Type: "noul", Noul: f(0.15)},
		"intent_kind":                  {Type: "choice", Choice: "reply_needed", Confidence: 0.90},
	}, "jev")
	if ccMeta.Category != "cc" || ccMeta.IntentLabel != "仅抄送" {
		t.Fatalf("抄送我的邮件未点名时应归为 cc/仅抄送，实际：%+v", ccMeta)
	}

	// 3. 发给老板的周报不应进入「等 TA 回复」跟进雷达
	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开测试数据库失败：%v", err)
	}
	defer store.Close()
	acc := Account{ID: "acc-w", Label: "公司", Email: "zhangming@example.com", DisplayName: "张明", Provider: ProviderExchangeEWS, Endpoint: "https://mail.corp.internal/EWS/Exchange.asmx", AuthMode: "basic"}
	_ = store.UpsertAccount(acc)
	sent := Folder{ID: folderLocalID(acc.ID, "sent"), AccountID: acc.ID, RemoteID: "sent", DisplayName: "已发送", FolderType: "sent"}
	_ = store.UpsertFolders([]Folder{sent})
	report := MessageSummary{
		ID:          messageLocalID(acc.ID, "r-1"),
		AccountID:   acc.ID,
		FolderID:    sent.ID,
		RemoteID:    "r-1",
		Subject:     "前端开发团队工作周报（12月7日-12月11日）",
		SenderName:  "张明",
		SenderEmail: "zhangming@example.com",
		To:          []EmailAddress{{Name: "林晓", Email: "linxiao@example.com"}},
		ReceivedAt:  time.Now().Add(-72 * time.Hour).UnixMilli(),
	}
	_ = store.UpsertMessageSummaries([]MessageSummary{report})
	svc := &MailService{store: store, creds: newCredentialStoreWithBackend(newMemorySecretBackend())}
	_, _ = svc.SaveAIConfig(SaveAIConfigInput{Enabled: false, IntranetOnly: true, FollowUpHours: 48})
	b, err := svc.GetTodayBriefing(context.Background(), acc.ID)
	if err != nil {
		t.Fatalf("获取今日聚焦失败：%v", err)
	}
	if len(b.WaitingItems) != 0 {
		t.Fatalf("发给老板的周报不应进入跟进雷达，实际：%+v", b.WaitingItems)
	}
}

func TestLLMSummarizeImageOnlyNotification(t *testing.T) {
	var sawImageURL bool
	mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if strings.Contains(string(raw), `"type":"image_url"`) && strings.Contains(string(raw), "data:image/png;base64,") {
			sawImageURL = true
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"model":"deepseek-chat","choices":[{"message":{"role":"assistant","content":"{\"oneLineAsk\":\"园区积分停车制度自下月起恢复积分\",\"summaryPoints\":[\"图片通知明确积分恢复时间\",\"停车积分规则按原制度执行\"],\"deadline\":\"\",\"extractedAction\":null,\"intentReplies\":[]}"}}]}`))
	}))
	defer mockLLM.Close()

	dir := t.TempDir()
	store, err := openMailStore(dir)
	if err != nil {
		t.Fatalf("打开测试数据库失败：%v", err)
	}
	defer store.Close()

	acc := Account{ID: "acc-img", Label: "公司", Email: "me@example.com", Provider: ProviderExchangeEWS, Endpoint: "https://mail.corp.internal/EWS/Exchange.asmx", AuthMode: "basic"}
	_ = store.UpsertAccount(acc)
	inbox := Folder{ID: folderLocalID(acc.ID, "inbox"), AccountID: acc.ID, RemoteID: "inbox", DisplayName: "收件箱", FolderType: "inbox"}
	_ = store.UpsertFolders([]Folder{inbox})

	msg := MessageSummary{
		ID:          messageLocalID(acc.ID, "m-img-1"),
		AccountID:   acc.ID,
		FolderID:    inbox.ID,
		RemoteID:    "m-img-1",
		Subject:     "关于《园区积分停车管理制度》积分恢复的通知",
		SenderName:  "行政部",
		SenderEmail: "admin@example.com",
		ReceivedAt:  time.Now().UnixMilli(),
		BodyCached:  true,
	}
	_ = store.UpsertMessageSummaries([]MessageSummary{msg})
	_ = store.SaveCachedBody(msg.ID, "html", `<html><body><img src="cid:image001.png@test"/></body></html>`, "", 200)

	// 写入一张 >= 8KB 的模拟 PNG 文件作为内联图片附件
	fakePNG := make([]byte, 10*1024)
	copy(fakePNG, []byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A})
	attID := attachmentLocalID(msg.ID, "att-img-1")
	_ = store.UpsertAttachments(msg.ID, []AttachmentMeta{{
		ID:          attID,
		MessageID:   msg.ID,
		RemoteID:    "att-img-1",
		Name:        "image001.png",
		ContentType: "image/png",
		SizeBytes:   int64(len(fakePNG)),
		IsInline:    true,
		ContentID:   "image001.png@test",
	}})
	if _, err := store.SaveAttachmentFile(acc.ID, msg.ID, attID, "image001.png", fakePNG); err != nil {
		t.Fatalf("保存测试内联图片失败：%v", err)
	}

	svc := &MailService{
		store:        store,
		creds:        newCredentialStoreWithBackend(newMemorySecretBackend()),
		aiHTTPClient: mockLLM.Client(),
	}
	_, _ = svc.SaveAIConfig(SaveAIConfigInput{
		Enabled:          true,
		DecisionEndpoint: mockLLM.URL + "/v1/systemone",
		DecisionModel:    "decision-model",
		LLMEndpoint:      mockLLM.URL + "/v1/chat/completions",
		LLMModel:         "deepseek-chat",
		IntranetOnly:     true,
	})

	meta, err := svc.SummarizeMessageWithAI(context.Background(), msg.ID, true)
	if err != nil {
		t.Fatalf("纯图邮件摘要失败：%v", err)
	}
	if !sawImageURL {
		t.Fatalf("期望向多模态大模型发送内联图片 image_url")
	}
	if !strings.Contains(meta.OneLineAsk, "积分停车") {
		t.Fatalf("期望摘要包含图片理解结果，实际：%+v", meta)
	}
}

// TestIntranetGuardBlocksRedirectAndPublicTarget 验证纯内网隔离在实际连接层与重定向层生效：
// 1) 本地地址 302 重定向到外部地址会被拦截；2) 公网 IP 与不可解析域名被拦截。
func TestIntranetGuardBlocksRedirectAndPublicTarget(t *testing.T) {
	// 受保护客户端对公网 IP / 外部域名应直接拒绝连接
	client := newAIHTTPGuardClient(nil, 5*time.Second)
	if _, err := client.Get("http://example.com/"); err == nil {
		t.Fatalf("纯内网隔离客户端应拒绝连接公网域名")
	}
	if _, err := client.Get("http://1.1.1.1/"); err == nil {
		t.Fatalf("纯内网隔离客户端应拒绝连接公网 IP")
	}

	// 本地服务返回 302 跳转到外部地址：重定向校验应拦截
	redirectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://example.com/leak", http.StatusFound)
	}))
	defer redirectSrv.Close()
	if _, err := client.Get(redirectSrv.URL); err == nil {
		t.Fatalf("纯内网隔离客户端应拦截指向外部地址的重定向")
	}

	// 本机回环应正常放行
	okSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	defer okSrv.Close()
	resp, err := client.Get(okSrv.URL)
	if err != nil {
		t.Fatalf("纯内网隔离客户端应放行本机回环地址：%v", err)
	}
	resp.Body.Close()

	// .internal 后缀若解析到公网或无法解析，不应被直接信任
	if err := resolveIntranetHost("evil.internal"); err == nil {
		t.Fatalf(".internal 域名不应因后缀被无条件信任（仅当解析结果属于私网/回环才放行）")
	}
	if _, err := validateAIEndpointGuardrail("https://api.example.com/v1/chat/completions", true); err == nil {
		t.Fatalf("纯内网隔离应拦截公网域名")
	}
	if _, err := validateAIEndpointGuardrail("https://10.0.0.8/v1/chat/completions", true); err != nil {
		t.Fatalf("私网 IP 应被纯内网隔离放行：%v", err)
	}
}

// TestSystemTodoPersistsBeyondActionCap 验证在收到大量更高优先级邮件后，未归档的系统待办仍持续保留。
func TestSystemTodoPersistsBeyondActionCap(t *testing.T) {
	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	defer store.Close()

	acc := Account{ID: "acc-sys-todo", Label: "公司", Email: "me@corp.internal", DisplayName: "我", Provider: ProviderExchangeEWS, Endpoint: "https://mail.corp.internal/EWS/Exchange.asmx", AuthMode: "basic"}
	_ = store.UpsertAccount(acc)
	inbox := Folder{ID: folderLocalID(acc.ID, "inbox"), AccountID: acc.ID, RemoteID: "inbox", DisplayName: "收件箱", FolderType: "inbox"}
	_ = store.UpsertFolders([]Folder{inbox})

	now := time.Now()
	msgs := make([]MessageSummary, 0, 30)
	for i := 0; i < 25; i++ {
		id := messageLocalID(acc.ID, "hi-"+string(rune('a'+i)))
		msgs = append(msgs, MessageSummary{ID: id, AccountID: acc.ID, FolderID: inbox.ID, RemoteID: id, Subject: "高优邮件", SenderName: "老板", SenderEmail: "boss@corp.internal", To: []EmailAddress{{Email: "me@corp.internal"}}, ReceivedAt: now.UnixMilli() - int64(i)})
	}
	sysID := messageLocalID(acc.ID, "sys-todo-1")
	msgs = append(msgs, MessageSummary{ID: sysID, AccountID: acc.ID, FolderID: inbox.ID, RemoteID: sysID, Subject: "请假单审批", SenderName: "ehr", SenderEmail: "ehr@corp.internal", To: []EmailAddress{{Email: "me@corp.internal"}}, ReceivedAt: now.Add(-48 * time.Hour).UnixMilli()})
	_ = store.UpsertMessageSummaries(msgs)
	for i := 0; i < 25; i++ {
		_ = store.UpsertMessageAIMeta(MessageAIMeta{MessageID: msgs[i].ID, Category: "action", IntentLabel: "需拍板", Priority: "high", DecidedAt: now.UnixMilli()})
	}
	_ = store.UpsertMessageAIMeta(MessageAIMeta{MessageID: sysID, Category: "action", IntentLabel: "系统待办", Priority: "low", DecidedAt: now.UnixMilli()})

	svc := &MailService{store: store, creds: newCredentialStoreWithBackend(newMemorySecretBackend())}
	_, _ = svc.SaveAIConfig(SaveAIConfigInput{Enabled: false, IntranetOnly: true, FollowUpHours: 48})
	briefing, err := svc.GetTodayBriefing(context.Background(), acc.ID)
	if err != nil {
		t.Fatalf("获取今日聚焦失败：%v", err)
	}
	found := false
	for _, m := range briefing.ActionMessages {
		if m.ID == sysID {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("未归档的系统待办应在高优邮件超 20 条窗口后仍保留，action=%d", len(briefing.ActionMessages))
	}

	// 把该系统待办移入废纸篓（非收件箱目录）后不应再被召回「今日推荐 → 待你行动」
	trash := Folder{ID: folderLocalID(acc.ID, "deleted"), AccountID: acc.ID, RemoteID: "deleted", DisplayName: "已删除邮件", FolderType: "deleted"}
	_ = store.UpsertFolders([]Folder{trash})
	_ = store.MoveMessageLocal(sysID, trash.ID, sysID)
	listAfter, lErr := store.ListUnarchivedSystemTodos(acc.ID, 60)
	if lErr != nil {
		t.Fatalf("查询系统待办失败：%v", lErr)
	}
	for _, m := range listAfter {
		if m.ID == sysID {
			t.Fatalf("已移入废纸篓的系统待办不应再被 ListUnarchivedSystemTodos 召回")
		}
	}
}

// TestRepliedMailExcludedFromActionList 验证 lastVerb 已更新为 replied 的邮件不再显示为待答复。
func TestRepliedMailExcludedFromActionList(t *testing.T) {
	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	defer store.Close()

	acc := Account{ID: "acc-replied", Label: "公司", Email: "me@corp.internal", Provider: ProviderExchangeEWS, Endpoint: "https://mail.corp.internal/EWS/Exchange.asmx", AuthMode: "basic"}
	_ = store.UpsertAccount(acc)
	inbox := Folder{ID: folderLocalID(acc.ID, "inbox"), AccountID: acc.ID, RemoteID: "inbox", DisplayName: "收件箱", FolderType: "inbox"}
	_ = store.UpsertFolders([]Folder{inbox})

	now := time.Now()
	replied := MessageSummary{ID: messageLocalID(acc.ID, "rep-1"), AccountID: acc.ID, FolderID: inbox.ID, RemoteID: "rep-1", Subject: "需要回复的事", SenderName: "同事", SenderEmail: "boss@corp.internal", ReceivedAt: now.UnixMilli()}
	_ = store.UpsertMessageSummaries([]MessageSummary{replied})
	_ = store.UpsertMessageAIMeta(MessageAIMeta{MessageID: replied.ID, Category: "action", IntentLabel: "待答复", Priority: "medium", DecidedAt: now.UnixMilli()})
	// 模拟用户已通过 UI 回复该邮件
	_ = store.MarkMessageLastVerb(replied.ID, "replied")

	svc := &MailService{store: store, creds: newCredentialStoreWithBackend(newMemorySecretBackend())}
	_, _ = svc.SaveAIConfig(SaveAIConfigInput{Enabled: false, IntranetOnly: true, FollowUpHours: 48})
	briefing, err := svc.GetTodayBriefing(context.Background(), acc.ID)
	if err != nil {
		t.Fatalf("获取今日聚焦失败：%v", err)
	}
	if len(briefing.ActionMessages) != 0 {
		t.Fatalf("已回复邮件不应再显示为待答复，实际：%+v", briefing.ActionMessages)
	}
}

// TestManualTriagePreservesWaitingFollowUp 验证对已发送邮件手动/强制分流不会把「等回复(waiting)」覆盖为 fyi_sent。
func TestManualTriagePreservesWaitingFollowUp(t *testing.T) {
	mockJev := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"answers": {
				"needs_email_reply": {"type":"noul","noul":0.9},
				"needs_external_portal_action": {"type":"noul","noul":0.05},
				"is_automated_notice": {"type":"noul","noul":0.05},
				"cc_mentions_me": {"type":"noul","noul":0.1},
				"is_urgent": {"type":"noul","noul":0.4},
				"is_sensitive_hr": {"type":"noul","noul":0.1},
				"intent_kind": {"type":"choice","choice":"reply_needed","confidence":0.9}
			},
			"latency_ms": 20,
			"model": "decision-model-preview"
		}`))
	}))
	defer mockJev.Close()

	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	defer store.Close()

	acc := Account{ID: "acc-wait", Label: "公司", Email: "me@corp.internal", DisplayName: "我", Provider: ProviderExchangeEWS, Endpoint: "https://mail.corp.internal/EWS/Exchange.asmx", AuthMode: "basic"}
	_ = store.UpsertAccount(acc)
	sent := Folder{ID: folderLocalID(acc.ID, "sent"), AccountID: acc.ID, RemoteID: "sent", DisplayName: "已发送", FolderType: "sent"}
	_ = store.UpsertFolders([]Folder{sent})

	now := time.Now()
	sm := MessageSummary{ID: messageLocalID(acc.ID, "w-1"), AccountID: acc.ID, FolderID: sent.ID, RemoteID: "w-1", Subject: "采购协议确认", SenderName: "我", SenderEmail: "me@corp.internal", To: []EmailAddress{{Name: "王五", Email: "boss@corp.internal"}}, ReceivedAt: now.Add(-60 * time.Hour).UnixMilli()}
	_ = store.UpsertMessageSummaries([]MessageSummary{sm})
	// 预先由跟进雷达写入 waiting 分类
	_ = store.UpsertMessageAIMeta(MessageAIMeta{MessageID: sm.ID, Category: "waiting", IntentLabel: "等回复", Priority: "medium", Confidence: 80, Reason: "明确期待对方回复", DecisionModel: "jev", DecidedAt: now.UnixMilli()})

	svc := &MailService{
		store:        store,
		creds:        newCredentialStoreWithBackend(newMemorySecretBackend()),
		aiHTTPClient: mockJev.Client(),
	}
	_, _ = svc.SaveAIConfig(SaveAIConfigInput{
		Enabled:          true,
		DecisionEndpoint: mockJev.URL + "/v1/systemone",
		DecisionModel:    "decision-model-preview",
		LLMEndpoint:      mockJev.URL + "/v1/chat/completions",
		LLMModel:         "deepseek-chat",
		IntranetOnly:     true,
	})

	// 强制重新分流该已发送邮件
	_, _ = svc.AnalyzeMessagesSystemOne(context.Background(), acc.ID, []string{sm.ID}, true)
	meta, ok, err := store.GetMessageAIMeta(sm.ID)
	if err != nil || !ok {
		t.Fatalf("读取 AI 元数据失败：%v", err)
	}
	if meta.Category != "waiting" {
		t.Fatalf("手动分流不应覆盖等回复(waiting)为 fyi_sent，实际：%+v", meta)
	}
}

// TestIntranetGuardClientReuseAndLocalhostFallback 验证：
// 1) localhost 解析出的多个回环 IP 会逐个尝试（仅监听 127.0.0.1 的服务仍可连上）；
// 2) 受保护的隔离客户端在 MailService 上缓存复用，不会每次请求新建 Transport。
func TestIntranetGuardClientReuseAndLocalhostFallback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()

	// 仅监听 127.0.0.1 的本地服务：用 localhost 访问应成功（localhost 解析包含 ::1 与 127.0.0.1 时逐个尝试）
	_, port, err := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatalf("解析测试服务地址失败：%v", err)
	}
	localhostURL := "http://localhost:" + port + "/"
	client := newAIHTTPGuardClient(nil, 5*time.Second)
	resp, err := client.Get(localhostURL)
	if err != nil {
		t.Fatalf("localhost 应能连接到仅监听 127.0.0.1 的本地服务：%v", err)
	}
	resp.Body.Close()

	// aiGuardedClient 缓存复用
	svc := &MailService{}
	c1 := svc.getAIHTTPClient(true)
	c2 := svc.getAIHTTPClient(true)
	if c1 != c2 {
		t.Fatalf("纯内网隔离客户端应在 MailService 上缓存复用，不应每次新建 Transport")
	}
}

// TestGroupBroadcastNotificationNotAction 复现 Issue #15：
// 收件人只有邮件组别名、Cc 为空、正文为面向各团队/各位的群发通知（即使带截止时间），
// 不应被识别为真人直发待答复，而应归入 cc/仅知悉、low，不进入「待你行动」。
func TestGroupBroadcastNotificationNotAction(t *testing.T) {
	noul := func(v float64) *float64 { return &v }
	msg := MessageSummary{
		ID:          "m-group-broadcast",
		Subject:     "新版本发布前请各团队配合检查",
		SenderName:  "同事",
		SenderEmail: "sender@example.com",
		To: []EmailAddress{
			{Name: "team-release", Email: "team-release@example.com"},
			{Name: "OpsProject", Email: "ops-project@example.com"},
		},
		BodyPreview: "Hi all，本周将发布新版本，请各团队在周五 18:00 前配合完成发布前检查清单，感谢各位支持！",
	}

	role := detectRecipientRole("me@example.com", "我", msg)
	if role != "group_broadcast" {
		t.Fatalf("期望识别为 group_broadcast，实际：%s", role)
	}

	// 模拟旧模型给出的偏高信号：needs_email_reply / reply_needed / is_urgent 都很高，但正文未点名我
	meta := evaluateDecisionTruthTable(msg, role, map[string]systemOneAnswer{
		"needs_email_reply":            {Type: "noul", Noul: noul(0.85)},
		"needs_external_portal_action": {Type: "noul", Noul: noul(0.02)},
		"is_automated_notice":          {Type: "noul", Noul: noul(0.10)},
		"cc_mentions_me":               {Type: "noul", Noul: noul(0.05)},
		"explicitly_asks_me":           {Type: "noul", Noul: noul(0.05)},
		"is_urgent":                    {Type: "noul", Noul: noul(0.99)},
		"is_sensitive_hr":              {Type: "noul", Noul: noul(0.05)},
		"intent_kind":                  {Type: "choice", Choice: "reply_needed", Confidence: 0.85},
	}, "decision-model")
	if meta.Category != "cc" || meta.IntentLabel != "仅知悉" || meta.Priority != "low" {
		t.Fatalf("邮件组群发通知应归为 cc/仅知悉/low，实际：%+v", meta)
	}
	if !strings.Contains(meta.Reason, "群发") && !strings.Contains(meta.Reason, "邮件组") {
		t.Fatalf("期望 reason 说明群发/邮件组未点名，实际：%s", meta.Reason)
	}

	// 老版本分类模型未返回 explicitly_asks_me 时（默认 0.5）也必须保持保护，不能误升为待你行动
	legacy := evaluateDecisionTruthTable(msg, role, map[string]systemOneAnswer{
		"needs_email_reply":            {Type: "noul", Noul: noul(0.85)},
		"needs_external_portal_action": {Type: "noul", Noul: noul(0.02)},
		"is_automated_notice":          {Type: "noul", Noul: noul(0.10)},
		"is_urgent":                    {Type: "noul", Noul: noul(0.99)},
		"intent_kind":                  {Type: "choice", Choice: "reply_needed", Confidence: 0.85},
	}, "decision-model")
	if legacy.Category != "cc" || legacy.Priority != "low" {
		t.Fatalf("缺少 explicitly_asks_me 时应保守归为知悉/low，实际：%+v", legacy)
	}
}

// TestRecipientRoleDetectionAndProtectedScenarios 覆盖角色识别与真值表保护边界：
// 个人直发/Cc 点名/正文点名邮件组仍进待你行动；会议邀请与系统待办既有规则不回归。
func TestRecipientRoleDetectionAndProtectedScenarios(t *testing.T) {
	noul := func(v float64) *float64 { return &v }
	me := "me@example.com"
	cases := []struct {
		name string
		to   []EmailAddress
		cc   []EmailAddress
		want string
	}{
		{name: "直发给我", to: []EmailAddress{{Name: "我", Email: me}}, want: "direct_to"},
		{name: "抄送给我", to: []EmailAddress{{Name: "老板", Email: "boss@example.com"}}, cc: []EmailAddress{{Name: "我", Email: me}}, want: "cc_only"},
		{name: "邮件组群发", to: []EmailAddress{{Name: "team-release", Email: "team-release@example.com"}, {Name: "OpsProject", Email: "ops-project@example.com"}}, want: "group_broadcast"},
		{name: "收件人不是我", to: []EmailAddress{{Name: "老板", Email: "boss@example.com"}}, want: "not_addressed"},
		{name: "To 与 Cc 都非我（保留旧保守 Cc 兜底）", to: []EmailAddress{{Name: "老板", Email: "boss@example.com"}}, cc: []EmailAddress{{Name: "同事", Email: "other@example.com"}}, want: "cc_only"},
		{name: "To/Cc 为空保留保守直发兜底", want: "direct_to"},
		{name: "个人地址含 all 子串不误判为邮件组", to: []EmailAddress{{Name: "Allison", Email: "allison@example.com"}}, want: "not_addressed"},
		{name: "个人地址含 dev 子串不误判为邮件组", to: []EmailAddress{{Name: "Devon", Email: "devon@example.com"}}, want: "not_addressed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			msg := MessageSummary{ID: "m-role", Subject: "测试", SenderEmail: "sender@example.com", To: tc.to, Cc: tc.cc}
			if got := detectRecipientRole(me, "我", msg); got != tc.want {
				t.Fatalf("期望 %s，实际 %s", tc.want, got)
			}
		})
	}

	// 正文明确点名我：邮件组通知仍进入待你行动
	named := MessageSummary{
		ID:          "m-group-named",
		Subject:     "版本发布检查清单",
		SenderName:  "同事",
		SenderEmail: "sender@example.com",
		To:          []EmailAddress{{Name: "team-release", Email: "team-release@example.com"}},
	}
	namedMeta := evaluateDecisionTruthTable(named, "group_broadcast", map[string]systemOneAnswer{
		"needs_email_reply":            {Type: "noul", Noul: noul(0.86)},
		"needs_external_portal_action": {Type: "noul", Noul: noul(0.02)},
		"is_automated_notice":          {Type: "noul", Noul: noul(0.05)},
		"explicitly_asks_me":           {Type: "noul", Noul: noul(0.92)},
		"is_urgent":                    {Type: "noul", Noul: noul(0.30)},
		"intent_kind":                  {Type: "choice", Choice: "reply_needed", Confidence: 0.88},
	}, "decision-model")
	if namedMeta.Category != "action" || namedMeta.IntentLabel != "待答复" || namedMeta.Priority != "medium" {
		t.Fatalf("正文明确点名我的邮件组通知仍应进入待你行动，实际：%+v", namedMeta)
	}

	// 收件人不是我，但正文明确点名我（如 Bcc 个人请求）也仍可进入待你行动
	notAddressedNamed := evaluateDecisionTruthTable(named, "not_addressed", map[string]systemOneAnswer{
		"needs_email_reply":            {Type: "noul", Noul: noul(0.90)},
		"needs_external_portal_action": {Type: "noul", Noul: noul(0.02)},
		"is_automated_notice":          {Type: "noul", Noul: noul(0.05)},
		"explicitly_asks_me":           {Type: "noul", Noul: noul(0.95)},
		"is_urgent":                    {Type: "noul", Noul: noul(0.20)},
		"intent_kind":                  {Type: "choice", Choice: "reply_needed", Confidence: 0.90},
	}, "decision-model")
	if notAddressedNamed.Category != "action" || notAddressedNamed.Priority != "medium" {
		t.Fatalf("正文明确点名我的未直发邮件仍应进入待你行动，实际：%+v", notAddressedNamed)
	}

	// Cc 我且正文明确点名我：进入待你行动
	ccNamed := evaluateDecisionTruthTable(named, "cc_only", map[string]systemOneAnswer{
		"needs_email_reply":            {Type: "noul", Noul: noul(0.88)},
		"needs_external_portal_action": {Type: "noul", Noul: noul(0.02)},
		"is_automated_notice":          {Type: "noul", Noul: noul(0.05)},
		"cc_mentions_me":               {Type: "noul", Noul: noul(0.90)},
		"is_urgent":                    {Type: "noul", Noul: noul(0.20)},
		"intent_kind":                  {Type: "choice", Choice: "reply_needed", Confidence: 0.88},
	}, "decision-model")
	if ccNamed.Category != "action" || ccNamed.IntentLabel != "待答复" {
		t.Fatalf("Cc 我且正文点名我应进入待你行动，实际：%+v", ccNamed)
	}

	// 会议邀请 request：直发给我的与发给邮件组的都保持「会议确认」既有规则
	meeting := MessageSummary{
		ID:          "m-meeting",
		Subject:     "项目评审会议邀请",
		SenderName:  "同事",
		SenderEmail: "sender@example.com",
		To:          []EmailAddress{{Name: "我", Email: me}},
		Meeting:     &MeetingInfo{MessageType: "request", UserResponse: "none"},
	}
	meetingMeta := evaluateDecisionTruthTable(meeting, "direct_to", map[string]systemOneAnswer{
		"needs_email_reply":            {Type: "noul", Noul: noul(0.30)},
		"needs_external_portal_action": {Type: "noul", Noul: noul(0.02)},
		"is_automated_notice":          {Type: "noul", Noul: noul(0.02)},
		"is_urgent":                    {Type: "noul", Noul: noul(0.30)},
		"intent_kind":                  {Type: "choice", Choice: "meeting", Confidence: 0.90},
	}, "decision-model")
	if meetingMeta.Category != "action" || meetingMeta.IntentLabel != "会议确认" {
		t.Fatalf("直发会议邀请应保持 action/会议确认，实际：%+v", meetingMeta)
	}
	groupMeeting := meeting
	groupMeeting.ID = "m-meeting-group"
	groupMeeting.To = []EmailAddress{{Name: "team-release", Email: "team-release@example.com"}}
	groupMeetingRole := detectRecipientRole(me, "我", groupMeeting)
	if groupMeetingRole != "group_broadcast" {
		t.Fatalf("期望会议邀请收件人为邮件组时识别为 group_broadcast，实际：%s", groupMeetingRole)
	}
	groupMeetingMeta := evaluateDecisionTruthTable(groupMeeting, groupMeetingRole, map[string]systemOneAnswer{
		"needs_email_reply":            {Type: "noul", Noul: noul(0.30)},
		"needs_external_portal_action": {Type: "noul", Noul: noul(0.02)},
		"is_automated_notice":          {Type: "noul", Noul: noul(0.02)},
		"explicitly_asks_me":           {Type: "noul", Noul: noul(0.10)},
		"is_urgent":                    {Type: "noul", Noul: noul(0.30)},
		"intent_kind":                  {Type: "choice", Choice: "meeting", Confidence: 0.90},
	}, "decision-model")
	if groupMeetingMeta.Category != "action" || groupMeetingMeta.IntentLabel != "会议确认" {
		t.Fatalf("发给邮件组的会议邀请 request 也不应被误伤，实际：%+v", groupMeetingMeta)
	}

	// 系统待办：直发给我的仍进待你行动；发给邮件组的只归为系统通知
	portalAns := map[string]systemOneAnswer{
		"needs_email_reply":            {Type: "noul", Noul: noul(0.10)},
		"needs_external_portal_action": {Type: "noul", Noul: noul(0.95)},
		"is_automated_notice":          {Type: "noul", Noul: noul(0.96)},
		"intent_kind":                  {Type: "choice", Choice: "portal_action", Confidence: 0.95},
	}
	portalDirect := MessageSummary{ID: "m-portal-direct", Subject: "考勤审批", SenderName: "ehr", SenderEmail: "ehr@example.com", To: []EmailAddress{{Name: "我", Email: me}}}
	portalDirectMeta := evaluateDecisionTruthTable(portalDirect, "direct_to", portalAns, "decision-model")
	if portalDirectMeta.Category != "action" || portalDirectMeta.IntentLabel != "系统待办" || portalDirectMeta.Priority != "low" {
		t.Fatalf("直发系统待办应保持 action/系统待办/low，实际：%+v", portalDirectMeta)
	}
	portalGroup := MessageSummary{ID: "m-portal-group", Subject: "考勤审批", SenderName: "ehr", SenderEmail: "ehr@example.com", To: []EmailAddress{{Name: "all_staff", Email: "all_staff@example.com"}}}
	portalGroupMeta := evaluateDecisionTruthTable(portalGroup, "group_broadcast", portalAns, "decision-model")
	if portalGroupMeta.Category != "system" || portalGroupMeta.IntentLabel != "系统待办" {
		t.Fatalf("群发给邮件组的系统待办不应进入待你行动，实际：%+v", portalGroupMeta)
	}
}

// TestGroupBroadcastPipelineAndForceReclassify 验证 System 1 入参已包含 Cc 收件人/收件人数/邮件组信号，
// 并验证对已入库的错误 action/high 记录执行 force 重新分类后会降级为 cc/low，同时保留既有 AI 摘要字段。
func TestGroupBroadcastPipelineAndForceReclassify(t *testing.T) {
	var captured map[string]any
	mockJev := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			State map[string]any `json:"state"`
		}
		_ = json.Unmarshal(raw, &req)
		captured = req.State
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"answers": {
				"needs_email_reply": {"type":"noul","noul":0.86},
				"needs_external_portal_action": {"type":"noul","noul":0.02},
				"is_automated_notice": {"type":"noul","noul":0.08},
				"cc_mentions_me": {"type":"noul","noul":0.04},
				"explicitly_asks_me": {"type":"noul","noul":0.04},
				"is_urgent": {"type":"noul","noul":0.99},
				"is_sensitive_hr": {"type":"noul","noul":0.02},
				"intent_kind": {"type":"choice","choice":"reply_needed","confidence":0.85}
			},
			"latency_ms": 18,
			"model": "decision-model-preview"
		}`))
	}))
	defer mockJev.Close()

	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	defer store.Close()

	acc := Account{ID: "acc-group-1", Label: "公司", Email: "me@example.com", DisplayName: "我", Provider: ProviderExchangeEWS, Endpoint: "https://mail.example.com/EWS/Exchange.asmx", AuthMode: "basic"}
	_ = store.UpsertAccount(acc)
	inbox := Folder{ID: folderLocalID(acc.ID, "inbox"), AccountID: acc.ID, RemoteID: "inbox", DisplayName: "收件箱", FolderType: "inbox"}
	_ = store.UpsertFolders([]Folder{inbox})

	msg := MessageSummary{
		ID:          messageLocalID(acc.ID, "m-group-pipe"),
		AccountID:   acc.ID,
		FolderID:    inbox.ID,
		RemoteID:    "m-group-pipe",
		Subject:     "新版本发布前请各团队配合检查",
		SenderName:  "同事",
		SenderEmail: "sender@example.com",
		To: []EmailAddress{
			{Name: "team-release", Email: "team-release@example.com"},
			{Name: "OpsProject", Email: "ops-project@example.com"},
		},
		BodyPreview: "Hi all，请各团队在周五 18:00 前配合完成发布前检查清单，感谢各位支持！",
		ReceivedAt:  1797298077580,
	}
	_ = store.UpsertMessageSummaries([]MessageSummary{msg})

	// 模拟修复前已入库的错误分类（action/待答复/high）与已生成的 AI 摘要
	_ = store.UpsertMessageAIMeta(MessageAIMeta{
		MessageID:     msg.ID,
		Category:      "action",
		IntentLabel:   "待答复",
		Priority:      "high",
		Confidence:    85,
		Reason:        "真人发件需你待答复（紧急度 99%）",
		OneLineAsk:    "各团队周五 18:00 前完成发布前检查清单",
		SummaryPoints: []string{"要点一", "要点二"},
		Deadline:      "周五 18:00",
		DecisionModel: "decision-model",
		DecidedAt:     1797324233839,
		SummarizedAt:  1797308719828,
	})

	svc := &MailService{
		store:        store,
		creds:        newCredentialStoreWithBackend(newMemorySecretBackend()),
		aiHTTPClient: mockJev.Client(),
	}
	_, _ = svc.SaveAIConfig(SaveAIConfigInput{
		Enabled:          true,
		DecisionEndpoint: mockJev.URL + "/v1/systemone",
		DecisionModel:    "decision-model",
		LLMEndpoint:      mockJev.URL + "/v1/chat/completions",
		LLMModel:         "deepseek-chat",
		IntranetOnly:     true,
	})

	// 使用现有 force 重算路径重新分类（等价于前端「智能分类」按钮 / AnalyzeMessagesSystemOne(force=true)）
	res, err := svc.AnalyzeMessagesSystemOne(context.Background(), acc.ID, []string{msg.ID}, true)
	if err != nil {
		t.Fatalf("重新分类失败：%v", err)
	}
	meta := res[msg.ID]
	if meta.Category != "cc" || meta.IntentLabel != "仅知悉" || meta.Priority != "low" {
		t.Fatalf("已错判邮件 force 重算后应降级为 cc/仅知悉/low，实际：%+v", meta)
	}
	if captured == nil {
		t.Fatalf("未捕获 System 1 state")
	}
	if captured["my_role"] != "group_broadcast" {
		t.Fatalf("state.my_role 期望 group_broadcast，实际：%v", captured["my_role"])
	}
	if captured["has_group_recipient"] != true {
		t.Fatalf("state.has_group_recipient 期望 true，实际：%v", captured["has_group_recipient"])
	}
	if captured["recipient_count"] != float64(2) {
		t.Fatalf("state.recipient_count 期望 2，实际：%v", captured["recipient_count"])
	}
	ccList, _ := captured["cc_recipients"].([]any)
	if len(ccList) != 0 {
		t.Fatalf("state.cc_recipients 期望为空数组，实际：%v", captured["cc_recipients"])
	}
	toList, _ := captured["to_recipients"].([]any)
	if len(toList) != 2 || !strings.Contains(toList[0].(string), "team-release@example.com") {
		t.Fatalf("state.to_recipients 应包含邮箱信息，实际：%v", captured["to_recipients"])
	}

	// 重新读取持久化结果，确认摘要字段未被分类重算清空
	stored, ok, err := store.GetMessageAIMeta(msg.ID)
	if err != nil || !ok {
		t.Fatalf("读取重算后的 AI 元数据失败：%v", err)
	}
	if stored.Category != "cc" || stored.OneLineAsk != "各团队周五 18:00 前完成发布前检查清单" || len(stored.SummaryPoints) != 2 || stored.Deadline != "周五 18:00" {
		t.Fatalf("重算不应丢失既有 AI 摘要字段，实际：%+v", stored)
	}

	// 「今日聚焦」中不再进入待你行动，而是折叠进「抄送与知悉类邮件」
	briefing, err := svc.GetTodayBriefing(context.Background(), acc.ID)
	if err != nil {
		t.Fatalf("获取今日聚焦失败：%v", err)
	}
	if len(briefing.ActionMessages) != 0 {
		t.Fatalf("邮件组群发通知不应出现在待你行动，实际：%+v", briefing.ActionMessages)
	}
	folded := false
	for _, g := range briefing.NoiseGroups {
		if g.BadgeType != "cc" {
			continue
		}
		for _, id := range g.MessageIDs {
			if id == msg.ID {
				folded = true
			}
		}
	}
	if !folded {
		t.Fatalf("邮件组群发通知应折叠进抄送与知悉类邮件，实际：%+v", briefing.NoiseGroups)
	}
}

func clearDecisionEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		envAuraDecisionProvider,
		envAuraDecisionEndpoint,
		envAuraDecisionModel,
		envAuraDecisionKey,
		envAuraDecisionAPIKey,
		envTypesafeAPIKey,
		"OPENROUTER_API_KEY",
		"OPENCODE_API_KEY",
		"DIGITALOCEAN_TOKEN",
	} {
		t.Setenv(k, "")
	}
}

func newTestAIService(t *testing.T, client *http.Client) (*MailService, *MailStore, *memorySecretBackend) {
	t.Helper()
	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开测试数据库失败：%v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	backend := newMemorySecretBackend()
	creds := newCredentialStoreWithBackend(backend)
	svc := &MailService{
		store:        store,
		creds:        creds,
		aiHTTPClient: client,
	}
	return svc, store, backend
}

func TestDecisionPresetsAndNormalize(t *testing.T) {
	clearDecisionEnv(t)
	svc, store, _ := newTestAIService(t, nil)

	cfg, err := svc.GetAIConfig()
	if err != nil {
		t.Fatalf("读取 AI 配置失败：%v", err)
	}
	if len(cfg.DecisionPresets) != 2 {
		t.Fatalf("当前仅应内置 typesafe 与 local 两个预设，实际：%d %+v", len(cfg.DecisionPresets), cfg.DecisionPresets)
	}
	if cfg.DecisionPresets[0].ID != "typesafe" || cfg.DecisionPresets[1].ID != "local" {
		t.Fatalf("预设顺序不符合预期：%+v", cfg.DecisionPresets)
	}
	if cfg.DecisionConfigSource != "default" || cfg.DecisionKeySource != "none" {
		t.Fatalf("默认来源标记不符合预期：config=%s key=%s", cfg.DecisionConfigSource, cfg.DecisionKeySource)
	}

	// 保存 DecisionProvider=typesafe 且留空地址/模型时应自动补齐
	saved, err := svc.SaveAIConfig(SaveAIConfigInput{
		Enabled:          false,
		DecisionProvider: "TypeSafe",
		IntranetOnly:     true,
		FollowUpHours:    48,
	})
	if err != nil {
		t.Fatalf("保存预设配置失败：%v", err)
	}
	if saved.DecisionProvider != "typesafe" || saved.DecisionEndpoint != typesafeDecisionEndpoint || saved.DecisionModel != typesafeDecisionModel {
		t.Fatalf("typesafe 预设自动补齐失败：%+v", saved)
	}
	if saved.DecisionConfigSource != "settings" {
		t.Fatalf("保存后配置来源应为 settings，实际：%s", saved.DecisionConfigSource)
	}

	// 确认 SQLite 中不保存任何派生字段
	var raw string
	if err := store.db.QueryRow(`SELECT value FROM app_meta WHERE key = 'ai_config_json'`).Scan(&raw); err != nil {
		t.Fatalf("读取 app_meta 失败：%v", err)
	}
	for _, forbidden := range []string{"decisionPresets", "decisionConfigSource", "decisionKeySource", "decisionEnvVar"} {
		if strings.Contains(raw, forbidden) {
			t.Fatalf("派生字段 %s 不应写入 SQLite：%s", forbidden, raw)
		}
	}
}

func TestDecisionEnvTypesafeConservativeDefaults(t *testing.T) {
	clearDecisionEnv(t)
	t.Setenv(envTypesafeAPIKey, "ts-env-secret-key")
	svc, store, backend := newTestAIService(t, nil)

	cfg, err := svc.GetAIConfig()
	if err != nil {
		t.Fatalf("读取 AI 配置失败：%v", err)
	}
	if cfg.DecisionProvider != "typesafe" || cfg.DecisionEndpoint != typesafeDecisionEndpoint || cfg.DecisionModel != typesafeDecisionModel {
		t.Fatalf("TYPESAFE_API_KEY 应预填 TypeSafe 预设，实际：%+v", cfg)
	}
	if !cfg.DecisionHasKey || cfg.DecisionConfigSource != "env" || cfg.DecisionKeySource != "env" || cfg.DecisionEnvVar != envTypesafeAPIKey {
		t.Fatalf("环境变量来源字段不符合预期：%+v", cfg)
	}
	// 最保守策略：绝不自动开启 Enabled，绝不自动关闭 IntranetOnly
	if cfg.Enabled {
		t.Fatalf("环境变量绝不应自动开启 Enabled")
	}
	if !cfg.IntranetOnly {
		t.Fatalf("环境变量绝不应自动关闭 IntranetOnly")
	}

	// 测试连接时仍必须被 validateAIEndpointGuardrail 硬拦截
	res, err := svc.TestAIConnection(context.Background(), "decision")
	if err != nil || res.OK || !strings.Contains(res.Message, "仅限本机与内网") {
		t.Fatalf("开启内网隔离时公网 TypeSafe 预设仍应被硬拦截，实际：res=%+v err=%v", res, err)
	}

	// 环境变量 Key 绝不写入钥匙串与 SQLite
	if _, gErr := backend.Get(keychainAIDecisionKey); gErr == nil {
		t.Fatalf("环境变量 Key 不应写入钥匙串")
	}
	var raw string
	_ = store.db.QueryRow(`SELECT value FROM app_meta WHERE key = 'ai_config_json'`).Scan(&raw)
	if strings.Contains(raw, "ts-env-secret-key") {
		t.Fatalf("环境变量 Key 绝不应写入 SQLite")
	}
}

func TestDecisionEnvNativeDoesNotOverrideSavedCustom(t *testing.T) {
	clearDecisionEnv(t)
	svc, _, _ := newTestAIService(t, nil)

	// 用户已显式保存本机/内网预设
	_, err := svc.SaveAIConfig(SaveAIConfigInput{
		Enabled:          true,
		DecisionProvider: "local",
		DecisionEndpoint: "http://127.0.0.1:9000/v1/systemone",
		DecisionModel:    "openjev-4b",
		IntranetOnly:     true,
		FollowUpHours:    48,
	})
	if err != nil {
		t.Fatalf("保存本机自定义配置失败：%v", err)
	}

	// 原生 TYPESAFE_API_KEY 不得覆盖用户已保存的决策配置
	t.Setenv(envTypesafeAPIKey, "ts-native-key")
	cfg, _ := svc.GetAIConfig()
	if cfg.DecisionProvider != "local" || cfg.DecisionEndpoint != "http://127.0.0.1:9000/v1/systemone" || cfg.DecisionModel != "openjev-4b" {
		t.Fatalf("原生 TYPESAFE_API_KEY 不应覆盖已保存的本机配置：%+v", cfg)
	}
	if cfg.DecisionConfigSource != "settings" || cfg.DecisionKeySource != "none" || cfg.DecisionHasKey {
		t.Fatalf("未覆盖时来源应维持 settings/none：%+v", cfg)
	}

	// 显式 AURA_DECISION_* 可以覆盖，但仍绝不改写 Enabled/IntranetOnly
	t.Setenv(envAuraDecisionProvider, "typesafe")
	t.Setenv(envAuraDecisionKey, "aura-explicit-key")
	cfg2, _ := svc.GetAIConfig()
	if cfg2.DecisionProvider != "typesafe" || cfg2.DecisionEndpoint != typesafeDecisionEndpoint || cfg2.DecisionKeySource != "env" || cfg2.DecisionEnvVar != envAuraDecisionKey {
		t.Fatalf("显式 AURA_DECISION_* 应覆盖预设：%+v", cfg2)
	}
	if !cfg2.IntranetOnly || !cfg2.Enabled {
		t.Fatalf("显式环境变量仍不应改写用户已保存的 Enabled/IntranetOnly：%+v", cfg2)
	}
}

func TestDecisionEnvPriorityAndNoSQLitePollution(t *testing.T) {
	clearDecisionEnv(t)

	var gotAuth, gotModel string
	mockAI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		var body struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		gotModel = body.Model
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"answers":{"needs_action":{"type":"noul","noul":0.91}},"latency_ms":12,"model":"custom-env-model"}`))
	}))
	defer mockAI.Close()

	svc, store, backend := newTestAIService(t, mockAI.Client())

	// 先保存一份用户原始本机配置
	_, err := svc.SaveAIConfig(SaveAIConfigInput{
		Enabled:          false,
		DecisionProvider: "local",
		DecisionEndpoint: "http://127.0.0.1:8123/v1/systemone",
		DecisionModel:    "saved-local-model",
		IntranetOnly:     true,
		FollowUpHours:    48,
	})
	if err != nil {
		t.Fatalf("保存初始配置失败：%v", err)
	}

	// 注入显式 AURA_DECISION_* 覆盖（指向本机 mock server）
	t.Setenv(envAuraDecisionProvider, "typesafe")
	t.Setenv(envAuraDecisionEndpoint, mockAI.URL+"/v1/systemone")
	t.Setenv(envAuraDecisionModel, "custom-env-model")
	t.Setenv(envAuraDecisionKey, "env-bearer-token")

	envCfg, _ := svc.GetAIConfig()
	// 在环境变量预填态下仅修改 Enabled=true 并保存
	saved, err := svc.SaveAIConfig(SaveAIConfigInput{
		Enabled:           true,
		DecisionProvider:  envCfg.DecisionProvider,
		DecisionEndpoint:  envCfg.DecisionEndpoint,
		DecisionModel:     envCfg.DecisionModel,
		LLMEndpoint:       envCfg.LLMEndpoint,
		LLMModel:          envCfg.LLMModel,
		IntranetOnly:      true,
		ReplyTone:         envCfg.ReplyTone,
		FollowUpHours:     envCfg.FollowUpHours,
		AutoAnalyzeOnSync: true,
	})
	if err != nil {
		t.Fatalf("环境变量预填态保存开关失败：%v", err)
	}
	if !saved.Enabled || saved.DecisionEndpoint != mockAI.URL+"/v1/systemone" || saved.DecisionModel != "custom-env-model" {
		t.Fatalf("保存后合并态应保持环境变量预填：%+v", saved)
	}

	// 调用测试连接验证确实使用环境变量 Key 与覆盖后的 model
	res, err := svc.TestAIConnection(context.Background(), "decision")
	if err != nil || !res.OK {
		t.Fatalf("环境变量覆盖后测试连接失败：res=%+v err=%v", res, err)
	}
	if gotAuth != "Bearer env-bearer-token" || gotModel != "custom-env-model" {
		t.Fatalf("请求未携带环境变量 Key/Model：auth=%q model=%q", gotAuth, gotModel)
	}

	// 确认 SQLite 未被环境变量临时值污染，钥匙串也没有写入环境变量 Key
	stored := store.GetAIConfig()
	if stored.DecisionProvider != "local" || stored.DecisionEndpoint != "http://127.0.0.1:8123/v1/systemone" || stored.DecisionModel != "saved-local-model" {
		t.Fatalf("SQLite 原始配置不应被环境变量污染：%+v", stored)
	}
	if _, gErr := backend.Get(keychainAIDecisionKey); gErr == nil {
		t.Fatalf("钥匙串不应写入环境变量 Key")
	}

	// 清空环境变量后应自动恢复原始本机配置
	clearDecisionEnv(t)
	after, _ := svc.GetAIConfig()
	if after.DecisionProvider != "local" || after.DecisionEndpoint != "http://127.0.0.1:8123/v1/systemone" || after.DecisionModel != "saved-local-model" || after.DecisionHasKey {
		t.Fatalf("清空环境变量后应恢复原始配置：%+v", after)
	}
}

func TestDecisionEnvUnifiedAcrossServicesAndBreakers(t *testing.T) {
	clearDecisionEnv(t)
	mockCalled := make(chan string, 1)
	mockAI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case mockCalled <- r.Header.Get("Authorization"):
		default:
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"answers": {
				"needs_email_reply": {"type":"noul","noul":0.92},
				"needs_external_portal_action": {"type":"noul","noul":0.05},
				"is_automated_notice": {"type":"noul","noul":0.02},
				"cc_mentions_me": {"type":"noul","noul":0.05},
				"is_urgent": {"type":"noul","noul":0.80},
				"is_sensitive_hr": {"type":"noul","noul":0.01},
				"intent_kind": {"type":"choice","choice":"decision","confidence":0.95}
			},
			"latency_ms": 15,
			"model": "env-unified-model"
		}`))
	}))
	defer mockAI.Close()

	svc, store, _ := newTestAIService(t, mockAI.Client())
	acc := Account{ID: "acc-env-1", Label: "测试", Email: "me@example.test", Provider: ProviderExchangeEWS, Endpoint: "https://mail.example.test/EWS/Exchange.asmx", AuthMode: "basic"}
	_ = store.UpsertAccount(acc)
	inbox := Folder{ID: folderLocalID(acc.ID, "inbox"), AccountID: acc.ID, RemoteID: "inbox", DisplayName: "收件箱", FolderType: "inbox"}
	_ = store.UpsertFolders([]Folder{inbox})
	_ = store.UpsertMessageSummaries([]MessageSummary{{
		ID:          messageLocalID(acc.ID, "m-env-1"),
		AccountID:   acc.ID,
		FolderID:    inbox.ID,
		RemoteID:    "m-env-1",
		Subject:     "请确认发布窗口",
		SenderName:  "同事",
		SenderEmail: "peer@example.test",
		To:          []EmailAddress{{Name: "我", Email: "me@example.test"}},
		BodyPreview: "请回复确认今晚是否发布。",
		ReceivedAt:  time.Now().UnixMilli(),
	}})

	// 先将 Enabled=true 存入 SQLite（仅打开总开关，决策地址仍为默认）
	_, _ = svc.SaveAIConfig(SaveAIConfigInput{
		Enabled:           true,
		DecisionProvider:  "local",
		IntranetOnly:      true,
		FollowUpHours:     48,
		AutoAnalyzeOnSync: true,
	})

	t.Setenv(envAuraDecisionEndpoint, mockAI.URL+"/v1/systemone")
	t.Setenv(envAuraDecisionModel, "env-unified-model")
	t.Setenv(envAuraDecisionKey, "env-unified-key")

	cur := svc.currentAIConfig()
	if cur.DecisionEndpoint != mockAI.URL+"/v1/systemone" || cur.DecisionModel != "env-unified-model" {
		t.Fatalf("currentAIConfig 应返回合并后的环境变量配置：%+v", cur)
	}
	if breakerConfigFingerprint(cur) != mockAI.URL+"/v1/systemone|env-unified-model" {
		t.Fatalf("熔断器 key 应跟随环境变量生效配置：%s", breakerConfigFingerprint(cur))
	}

	briefing, err := svc.GetTodayBriefing(context.Background(), acc.ID)
	if err != nil || briefing.UnanalyzedCount != 1 {
		t.Fatalf("GetTodayBriefing 应正常读取并统计待分类邮件：%+v err=%v", briefing, err)
	}

	svc.triggerAutoDecisionAsync(acc.ID)
	select {
	case auth := <-mockCalled:
		if auth != "Bearer env-unified-key" {
			t.Fatalf("triggerAutoDecisionAsync 未携带环境变量 Key，实际：%q", auth)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("triggerAutoDecisionAsync 未走环境变量合并后的决策地址")
	}
}

func TestDecisionEnvIgnoresUnconfiguredThirdPartyVars(t *testing.T) {
	clearDecisionEnv(t)
	t.Setenv("OPENROUTER_API_KEY", "sk-or-ignored")
	t.Setenv("OPENCODE_API_KEY", "oc-ignored")
	t.Setenv("DIGITALOCEAN_TOKEN", "do-ignored")

	svc, _, _ := newTestAIService(t, nil)
	cfg, err := svc.GetAIConfig()
	if err != nil {
		t.Fatalf("读取 AI 配置失败：%v", err)
	}
	if cfg.DecisionProvider != "" || cfg.DecisionEndpoint != defaultAIDecisionEndpoint || cfg.DecisionConfigSource != "default" || cfg.DecisionHasKey {
		t.Fatalf("未内置的第三方环境变量不应影响配置：%+v", cfg)
	}
}

type countingSecretBackend struct {
	inner  *memorySecretBackend
	counts map[string]int
}

func newCountingSecretBackend() *countingSecretBackend {
	return &countingSecretBackend{
		inner:  newMemorySecretBackend(),
		counts: make(map[string]int),
	}
}

func (c *countingSecretBackend) Get(key string) ([]byte, error) {
	c.counts[key]++
	return c.inner.Get(key)
}

func (c *countingSecretBackend) Set(key string, val []byte) error {
	return c.inner.Set(key, val)
}

func (c *countingSecretBackend) Delete(key string) error {
	return c.inner.Delete(key)
}

func TestDecisionEnvFirstSavePreservesTypesafeAndGuardrail(t *testing.T) {
	clearDecisionEnv(t)
	t.Setenv(envTypesafeAPIKey, "ts-first-save-key")
	svc, store, backend := newTestAIService(t, nil)

	prefill, err := svc.GetAIConfig()
	if err != nil {
		t.Fatalf("读取预填配置失败：%v", err)
	}

	// 1. 空库 + TYPESAFE_API_KEY + 保持 IntranetOnly=true 开启 AI：必须被硬拦截且不落盘
	if _, err := svc.SaveAIConfig(SaveAIConfigInput{
		Enabled:           true,
		DecisionProvider:  prefill.DecisionProvider,
		DecisionEndpoint:  prefill.DecisionEndpoint,
		DecisionModel:     prefill.DecisionModel,
		LLMEndpoint:       prefill.LLMEndpoint,
		LLMModel:          prefill.LLMModel,
		IntranetOnly:      true,
		ReplyTone:         prefill.ReplyTone,
		FollowUpHours:     prefill.FollowUpHours,
		AutoAnalyzeOnSync: true,
	}); err == nil {
		t.Fatalf("空库仅设 TYPESAFE_API_KEY 且保持内网隔离时开启 AI 必须被拦截")
	}
	if _, hasSaved, explicit := store.GetAIConfigWithMeta(); hasSaved || explicit {
		t.Fatalf("被拦截的首次保存不应落盘：hasSaved=%v explicit=%v", hasSaved, explicit)
	}

	// 2. 用户显式关闭 IntranetOnly 并开启 AI：保存后仍应保留 TypeSafe 预填与环境变量 Key 来源
	saved, err := svc.SaveAIConfig(SaveAIConfigInput{
		Enabled:           true,
		DecisionProvider:  prefill.DecisionProvider,
		DecisionEndpoint:  prefill.DecisionEndpoint,
		DecisionModel:     prefill.DecisionModel,
		LLMEndpoint:       prefill.LLMEndpoint,
		LLMModel:          prefill.LLMModel,
		IntranetOnly:      false,
		ReplyTone:         prefill.ReplyTone,
		FollowUpHours:     prefill.FollowUpHours,
		AutoAnalyzeOnSync: true,
	})
	if err != nil {
		t.Fatalf("显式关闭内网隔离后首次保存失败：%v", err)
	}
	if !saved.Enabled || saved.IntranetOnly || saved.DecisionProvider != "typesafe" || saved.DecisionConfigSource != "env" || saved.DecisionKeySource != "env" || !saved.DecisionHasKey {
		t.Fatalf("首次保存后仍应保留 TypeSafe 环境变量预填：%+v", saved)
	}
	afterGet, _ := svc.GetAIConfig()
	if afterGet.DecisionProvider != "typesafe" || afterGet.DecisionEndpoint != typesafeDecisionEndpoint || !afterGet.DecisionHasKey {
		t.Fatalf("重新读取配置不应退回 local：%+v", afterGet)
	}
	if _, gErr := backend.Get(keychainAIDecisionKey); gErr == nil {
		t.Fatalf("环境变量 Key 不应写入钥匙串")
	}

	// 3. 撤除 TYPESAFE_API_KEY 后应恢复默认占位地址（SQLite 未被污染）
	t.Setenv(envTypesafeAPIKey, "")
	restored, _ := svc.GetAIConfig()
	if restored.DecisionProvider != "" || restored.DecisionEndpoint != defaultAIDecisionEndpoint || restored.DecisionHasKey {
		t.Fatalf("撤除环境变量后应恢复默认本机占位配置：%+v", restored)
	}
}

func TestDecisionEnvKeyAndModelDoNotHijackCustomEndpoint(t *testing.T) {
	clearDecisionEnv(t)
	svc, _, _ := newTestAIService(t, nil)

	// 情形 A：自定义内网地址（DecisionProvider=""）+ 仅设 AURA_DECISION_KEY，绝不改道至公网 TypeSafe
	if _, err := svc.SaveAIConfig(SaveAIConfigInput{
		Enabled:          true,
		DecisionProvider: "",
		DecisionEndpoint: "http://127.0.0.1:9100/v1/systemone",
		DecisionModel:    "my-custom-jev",
		IntranetOnly:     true,
		FollowUpHours:    48,
	}); err != nil {
		t.Fatalf("保存自定义内网地址失败：%v", err)
	}
	t.Setenv(envAuraDecisionKey, "internal-only-key")
	cfgA, _ := svc.GetAIConfig()
	if cfgA.DecisionProvider != "" || cfgA.DecisionEndpoint != "http://127.0.0.1:9100/v1/systemone" || cfgA.DecisionModel != "my-custom-jev" || !cfgA.DecisionHasKey || cfgA.DecisionKeySource != "env" {
		t.Fatalf("AURA_DECISION_KEY 不应改写自定义内网地址或模型：%+v", cfgA)
	}

	// 情形 B：已保存 local + 自定义端口/模型 + 仅设 AURA_DECISION_MODEL，不应重置地址为默认 8000
	clearDecisionEnv(t)
	if _, err := svc.SaveAIConfig(SaveAIConfigInput{
		Enabled:          true,
		DecisionProvider: "local",
		DecisionEndpoint: "http://127.0.0.1:9200/v1/systemone",
		DecisionModel:    "openjev-4b",
		IntranetOnly:     true,
		FollowUpHours:    48,
	}); err != nil {
		t.Fatalf("保存 local 自定义地址失败：%v", err)
	}
	t.Setenv(envAuraDecisionModel, "openjev-8b")
	cfgB, _ := svc.GetAIConfig()
	if cfgB.DecisionProvider != "local" || cfgB.DecisionEndpoint != "http://127.0.0.1:9200/v1/systemone" || cfgB.DecisionModel != "openjev-8b" {
		t.Fatalf("仅设 AURA_DECISION_MODEL 不应重置自定义地址：%+v", cfgB)
	}

	// 情形 C：从非默认地址改回默认占位地址（DecisionProvider=""），或显式保存 local 预设后，均不应被原生 TYPESAFE_API_KEY 覆盖
	clearDecisionEnv(t)
	if _, err := svc.SaveAIConfig(SaveAIConfigInput{
		Enabled:          false,
		DecisionProvider: "",
		DecisionEndpoint: defaultAIDecisionEndpoint,
		DecisionModel:    defaultAIDecisionModel,
		IntranetOnly:     true,
		FollowUpHours:    48,
	}); err != nil {
		t.Fatalf("从自定义地址切回默认占位地址失败：%v", err)
	}
	t.Setenv(envTypesafeAPIKey, "ts-should-not-override")
	cfgC1, _ := svc.GetAIConfig()
	if cfgC1.DecisionProvider != "" || cfgC1.DecisionEndpoint != defaultAIDecisionEndpoint || cfgC1.DecisionHasKey {
		t.Fatalf("曾显式配置决策服务后切回默认占位地址不应被 TYPESAFE_API_KEY 覆盖：%+v", cfgC1)
	}
	clearDecisionEnv(t)
	if _, err := svc.SaveAIConfig(SaveAIConfigInput{
		Enabled:          false,
		DecisionProvider: "local",
		DecisionEndpoint: defaultAIDecisionEndpoint,
		DecisionModel:    defaultAIDecisionModel,
		IntranetOnly:     true,
		FollowUpHours:    48,
	}); err != nil {
		t.Fatalf("显式保存 local 预设失败：%v", err)
	}
	t.Setenv(envTypesafeAPIKey, "ts-should-not-override")
	cfgC, _ := svc.GetAIConfig()
	if cfgC.DecisionProvider != "local" || cfgC.DecisionEndpoint != defaultAIDecisionEndpoint || cfgC.DecisionHasKey {
		t.Fatalf("显式保存 local（即使等于默认地址）后不应被 TYPESAFE_API_KEY 覆盖：%+v", cfgC)
	}
}

func TestDecisionEnvTypesafeKeySafetyAndEndpointLookup(t *testing.T) {
	clearDecisionEnv(t)

	gotAuth := ""
	mockAI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"answers":{"needs_action":{"type":"noul","noul":0.88}},"latency_ms":10,"model":"mock"}`))
	}))
	defer mockAI.Close()

	svc, _, _ := newTestAIService(t, mockAI.Client())
	_, _ = svc.SaveAIConfig(SaveAIConfigInput{Enabled: true, IntranetOnly: true, FollowUpHours: 48})

	// AURA_DECISION_PROVIDER=typesafe + 自定义 AURA_DECISION_ENDPOINT + TYPESAFE_API_KEY：不得外发原生 Key
	t.Setenv(envAuraDecisionProvider, "typesafe")
	t.Setenv(envAuraDecisionEndpoint, mockAI.URL+"/v1/systemone")
	t.Setenv(envTypesafeAPIKey, "ts-do-not-leak")
	cfg, _ := svc.GetAIConfig()
	if cfg.DecisionHasKey || cfg.DecisionKeySource != "none" {
		t.Fatalf("自定义地址下不应自动携带原生 TYPESAFE_API_KEY：%+v", cfg)
	}
	res, err := svc.TestAIConnection(context.Background(), "decision")
	if err != nil || !res.OK || gotAuth != "" {
		t.Fatalf("自定义地址请求不应携带 TYPESAFE_API_KEY：res=%+v err=%v auth=%q", res, err, gotAuth)
	}

	// 仅设 AURA_DECISION_ENDPOINT=官方地址 + TYPESAFE_API_KEY：自动反查 typesafe 并复用原生 Key
	clearDecisionEnv(t)
	t.Setenv(envAuraDecisionEndpoint, typesafeDecisionEndpoint)
	t.Setenv(envTypesafeAPIKey, "ts-official-key")
	cfgOfficial, _ := svc.GetAIConfig()
	if cfgOfficial.DecisionProvider != "typesafe" || !cfgOfficial.DecisionHasKey || cfgOfficial.DecisionEnvVar != envTypesafeAPIKey {
		t.Fatalf("官方地址应反查 typesafe 并复用 TYPESAFE_API_KEY：%+v", cfgOfficial)
	}

	// 未知 AURA_DECISION_PROVIDER（无 endpoint）应给出明确警示
	clearDecisionEnv(t)
	t.Setenv(envAuraDecisionProvider, "unknown-provider")
	cfgUnknown, _ := svc.GetAIConfig()
	if cfgUnknown.DecisionEnvWarning == "" || !strings.Contains(cfgUnknown.DecisionEnvWarning, "unknown-provider") {
		t.Fatalf("未知 AURA_DECISION_PROVIDER 应返回警示：%+v", cfgUnknown)
	}
}

func TestDecisionEnvKeyPrecedenceAndHotPathKeychainReads(t *testing.T) {
	clearDecisionEnv(t)
	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开测试数据库失败：%v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	backend := newCountingSecretBackend()
	svc := &MailService{
		store: store,
		creds: newCredentialStoreWithBackend(backend),
	}

	// 验证优先级：AURA_DECISION_KEY > AURA_DECISION_API_KEY > TYPESAFE_API_KEY
	t.Setenv(envTypesafeAPIKey, "key-native")
	t.Setenv(envAuraDecisionAPIKey, "key-alias")
	cfg1, k1, _ := svc.resolveDecisionAIConfig(true)
	if k1 != "key-alias" || cfg1.DecisionEnvVar != envAuraDecisionAPIKey {
		t.Fatalf("应优先使用 AURA_DECISION_API_KEY：key=%q var=%q", k1, cfg1.DecisionEnvVar)
	}
	t.Setenv(envAuraDecisionKey, "key-primary")
	cfg2, k2, _ := svc.resolveDecisionAIConfig(true)
	if k2 != "key-primary" || cfg2.DecisionEnvVar != envAuraDecisionKey {
		t.Fatalf("应优先使用 AURA_DECISION_KEY：key=%q var=%q", k2, cfg2.DecisionEnvVar)
	}

	// 已保存 typesafe + 钥匙串有 Key 时，钥匙串优先于原生 TYPESAFE_API_KEY
	clearDecisionEnv(t)
	_, _ = svc.SaveAIConfig(SaveAIConfigInput{
		Enabled:          false,
		DecisionProvider: "typesafe",
		DecisionAPIKey:   "key-keychain",
		IntranetOnly:     true,
		FollowUpHours:    48,
	})
	t.Setenv(envTypesafeAPIKey, "key-native")
	cfg3, k3, _ := svc.resolveDecisionAIConfig(true)
	if k3 != "key-keychain" || cfg3.DecisionKeySource != "keychain" {
		t.Fatalf("已保存 typesafe 且钥匙串存在 Key 时应优先钥匙串：key=%q source=%q", k3, cfg3.DecisionKeySource)
	}

	// 热路径 currentAIConfig 不应读取无关的 keychainAILLMKey，且无原生冲突时不读决策 Key
	clearDecisionEnv(t)
	beforeLLM := backend.counts[keychainAILLMKey]
	beforeDecision := backend.counts[keychainAIDecisionKey]
	_ = svc.currentAIConfig()
	if backend.counts[keychainAILLMKey] != beforeLLM {
		t.Fatalf("currentAIConfig 不应读取无关的 LLM Key")
	}
	if backend.counts[keychainAIDecisionKey] != beforeDecision {
		t.Fatalf("无原生 TYPESAFE_API_KEY 冲突时 currentAIConfig 不应读取钥匙串")
	}

	// 已保存 typesafe + 钥匙串 Key，通过 AURA_DECISION_PROVIDER=local 切换预设（无 env Key）时不得跨服务携带旧钥匙串 Key
	t.Setenv(envAuraDecisionProvider, "local")
	cfg4, k4, _ := svc.resolveDecisionAIConfig(true)
	if k4 != "" || cfg4.DecisionHasKey || cfg4.DecisionKeySource != "none" || cfg4.DecisionProvider != "local" {
		t.Fatalf("切换为不同预设时不应复用原预设钥匙串 Key：cfg=%+v key=%q", cfg4, k4)
	}

	// 仅通过 AURA_DECISION_ENDPOINT 切换至另一端点（无 env Key）时同样不得复用旧钥匙串 Key
	clearDecisionEnv(t)
	t.Setenv(envAuraDecisionEndpoint, "https://other.example.test/v1/systemone")
	cfg5, k5, _ := svc.resolveDecisionAIConfig(true)
	if k5 != "" || cfg5.DecisionHasKey || cfg5.DecisionKeySource != "none" {
		t.Fatalf("仅切换 AURA_DECISION_ENDPOINT 时不应复用原服务钥匙串 Key：cfg=%+v key=%q", cfg5, k5)
	}
}

func TestDecisionEnvLegacyUpgradeAndExplicitKeyOnPreservedEnv(t *testing.T) {
	clearDecisionEnv(t)

	// 1. 模拟旧版无 decisionExplicit 字段且 Enabled=true, IntranetOnly=false 的云端 LLM 用户记录：
	// 升级后即使本机存在 TYPESAFE_API_KEY，也绝不静默切换至公网 TypeSafe
	svcLegacy, storeLegacy, _ := newTestAIService(t, nil)
	legacyJSON := `{"enabled":true,"decisionEndpoint":"http://127.0.0.1:8000/v1/systemone","decisionModel":"decision-model","llmEndpoint":"https://api.example.test/v1/chat/completions","llmModel":"chat","intranetOnly":false,"replyTone":"concise","followUpHours":48,"autoAnalyzeOnSync":true}`
	if _, err := storeLegacy.db.Exec(`INSERT OR REPLACE INTO app_meta(key, value) VALUES('ai_config_json', ?)`, legacyJSON); err != nil {
		t.Fatalf("写入旧版配置夹具失败：%v", err)
	}
	t.Setenv(envTypesafeAPIKey, "ts-legacy-should-not-hijack")
	gotLegacy, _ := svcLegacy.GetAIConfig()
	if gotLegacy.DecisionProvider != "" || gotLegacy.DecisionEndpoint != defaultAIDecisionEndpoint || gotLegacy.DecisionHasKey {
		t.Fatalf("旧版已开启 AI 且关闭内网隔离的用户升级后不应被 TYPESAFE_API_KEY 静默切到公网：%+v", gotLegacy)
	}

	// 2. 空库 TYPESAFE_API_KEY 态下直接调 SaveAIConfig 传入 DecisionAPIKey：
	// 不得因 preservedEnv 跳过 explicit 标记而回退到 127.0.0.1:8000
	clearDecisionEnv(t)
	t.Setenv(envTypesafeAPIKey, "ts-env-fallback")
	svcNew, _, _ := newTestAIService(t, nil)
	prefill, _ := svcNew.GetAIConfig()
	saved, err := svcNew.SaveAIConfig(SaveAIConfigInput{
		Enabled:           true,
		DecisionProvider:  prefill.DecisionProvider,
		DecisionEndpoint:  prefill.DecisionEndpoint,
		DecisionModel:     prefill.DecisionModel,
		DecisionAPIKey:    "ts-user-keychain-key",
		LLMEndpoint:       prefill.LLMEndpoint,
		LLMModel:          prefill.LLMModel,
		IntranetOnly:      false,
		ReplyTone:         prefill.ReplyTone,
		FollowUpHours:     prefill.FollowUpHours,
		AutoAnalyzeOnSync: true,
	})
	if err != nil {
		t.Fatalf("传入 DecisionAPIKey 保存失败：%v", err)
	}
	if saved.DecisionProvider != "typesafe" || saved.DecisionEndpoint != typesafeDecisionEndpoint || saved.DecisionKeySource != "keychain" || !saved.DecisionHasKey {
		t.Fatalf("直接传入 DecisionAPIKey 时应保留 TypeSafe 地址并优先钥匙串 Key：%+v", saved)
	}

	// 3. 新版空库 + TYPESAFE_API_KEY 首次保存（未改动决策字段）：落盘 JSON 必须显式包含 "decisionExplicit":false，
	// 防止二次读取误入旧版兼容分支
	clearDecisionEnv(t)
	t.Setenv(envTypesafeAPIKey, "ts-explicit-false-check")
	svcFresh, storeFresh, _ := newTestAIService(t, nil)
	pf, _ := svcFresh.GetAIConfig()
	if _, err := svcFresh.SaveAIConfig(SaveAIConfigInput{
		Enabled:           true,
		DecisionProvider:  pf.DecisionProvider,
		DecisionEndpoint:  pf.DecisionEndpoint,
		DecisionModel:     pf.DecisionModel,
		LLMEndpoint:       pf.LLMEndpoint,
		LLMModel:          pf.LLMModel,
		IntranetOnly:      false,
		ReplyTone:         pf.ReplyTone,
		FollowUpHours:     pf.FollowUpHours,
		AutoAnalyzeOnSync: true,
	}); err != nil {
		t.Fatalf("空库保存失败：%v", err)
	}
	var raw string
	if err := storeFresh.db.QueryRow(`SELECT value FROM app_meta WHERE key = 'ai_config_json'`).Scan(&raw); err != nil {
		t.Fatalf("读取 app_meta 失败：%v", err)
	}
	if !strings.Contains(raw, `"decisionExplicit":false`) {
		t.Fatalf("落盘 JSON 应显式写入 \"decisionExplicit\":false，实际：%s", raw)
	}
	if _, _, explicit := storeFresh.GetAIConfigWithMeta(); explicit {
		t.Fatalf("二次读取不应误判为已显式保存决策配置")
	}
}
