package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func TestSimplifiedAndTraditionalMarksDoNotOverlap(t *testing.T) {
	for _, r := range traditionalChineseMarks {
		if strings.ContainsRune(simplifiedChineseMarks, r) {
			t.Fatalf("简繁特征字重叠：%c", r)
		}
	}
}

func TestMailTextAlreadySimplifiedChinese(t *testing.T) {
	cases := []struct {
		name string
		text string
		want bool
	}{
		{
			name: "简体中文保留时间地点和未确定",
			text: "三号会议室在 2026-12-18 15:00 的同步尚未确定。请写信给 alex@example.com",
			want: true,
		},
		{
			name: "英文需要翻译",
			text: "The Friday sync at Harbor Hall is not yet confirmed.",
			want: false,
		},
		{
			name: "繁体需要翻译",
			text: "這是一封繁體中文郵件，會議尚未確定，請盡快回覆。",
			want: false,
		},
		{
			name: "日文需要翻译",
			text: "会議はまだ未定です。",
			want: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := mailTextAlreadySimplifiedChinese(tc.text); got != tc.want {
				t.Fatalf("mailTextAlreadySimplifiedChinese() = %v，期望 %v", got, tc.want)
			}
		})
	}
}

func TestReadableMailBodyKeepsParagraphsNotHTML(t *testing.T) {
	body := readableMailBody(MessageDetail{
		BodyType: "html",
		BodyHTML: `<html><body><p>The Friday sync at Harbor Hall on 2026-12-18 15:00 is not yet confirmed.</p><p>Please write to <a href="https://example.com/schedule">alex@example.com</a>.</p><script>alert(1)</script></body></html>`,
	})
	if strings.Contains(body, "<") || strings.Contains(body, "alert") {
		t.Fatalf("可读正文不应包含 HTML 或脚本：%q", body)
	}
	if !strings.Contains(body, "\n") {
		t.Fatalf("富文本应保留段落：%q", body)
	}
	if !strings.Contains(body, "Harbor Hall") || !strings.Contains(body, "2026-12-18") || !strings.Contains(body, "15:00") {
		t.Fatalf("应保留时间和地点：%q", body)
	}
	if !strings.Contains(body, "alex@example.com") || !strings.Contains(body, "https://example.com/schedule") {
		t.Fatalf("应保留邮箱和链接：%q", body)
	}
}

func TestTranslateMessageOffline(t *testing.T) {
	var mu sync.Mutex
	var requests [][]byte
	mode := "faithful"
	scripted := ""
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		requests = append(requests, raw)
		current := mode
		reply := scripted
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch current {
		case "partial":
			_, _ = w.Write([]byte(chatCompletionJSON(`{"sourceLanguage":"英语","subject":"半截主题","body":"半截"}`)))
		case "absolute":
			content, _ := json.Marshal(map[string]string{
				"sourceLanguage": "英语",
				"subject":        "Harbor Hall 的周五同步",
				"body":           "Harbor Hall 在 2026-12-18 15:00 的周五同步已经确定。\n请写信给 alex@example.com，或打开 https://example.com/schedule。",
			})
			_, _ = w.Write([]byte(chatCompletionJSON(string(content))))
		case "scripted":
			_, _ = w.Write([]byte(chatCompletionJSON(reply)))
		default:
			content, _ := json.Marshal(map[string]string{
				"sourceLanguage": "英语",
				"subject":        "Harbor Hall 的周五同步",
				"body":           "Harbor Hall 在 2026-12-18 15:00 的周五同步尚未确定。\n请写信给 alex@example.com，或打开 https://example.com/schedule。",
			})
			_, _ = w.Write([]byte(chatCompletionJSON(string(content))))
		}
	}))
	defer mock.Close()

	store, svc := newTranslationTestService(t, mock)
	ctx := context.Background()

	t.Run("简体中文不请求模型", func(t *testing.T) {
		before := translationRequestCount(&mu, &requests)
		subject := "三号会议室的周五同步"
		body := "三号会议室在 2026-12-18 15:00 的同步尚未确定。\n请写信给 alex@example.com，或查看 https://example.com/schedule。"
		msg := seedTranslationMessage(t, store, "zh-plain", subject, "text", "", body)
		tr, err := svc.TranslateMessage(ctx, msg.ID, false)
		if err != nil {
			t.Fatalf("简体中文翻译失败：%v", err)
		}
		if !tr.AlreadySimplified || tr.SourceLanguage != "简体中文" || tr.Subject != subject || tr.Body != body {
			t.Fatalf("简体中文应保持原文：%+v", tr)
		}
		if translationRequestCount(&mu, &requests) != before {
			t.Fatalf("简体中文不应请求模型")
		}
		again, err := svc.TranslateMessage(ctx, msg.ID, true)
		if err != nil || !again.AlreadySimplified || translationRequestCount(&mu, &requests) != before {
			t.Fatalf("重新翻译简体中文仍不应请求模型：%+v err=%v", again, err)
		}
		if got := mustMessageSubject(t, store, msg.ID); got != subject {
			t.Fatalf("列表主题被改写：%q", got)
		}
	})

	t.Run("非中文会请求并保留时间地点和未确定状态", func(t *testing.T) {
		mu.Lock()
		mode = "faithful"
		mu.Unlock()
		before := translationRequestCount(&mu, &requests)
		subject := "Friday sync at Harbor Hall"
		htmlBody := `<html><body><p>The Friday sync at Harbor Hall on 2026-12-18 15:00 is not yet confirmed.</p><p>Please write to <a href="https://example.com/schedule">alex@example.com</a>.</p></body></html>`
		msg := seedTranslationMessage(t, store, "en-html", subject, "html", htmlBody, "flattened preview without the line break")
		tr, err := svc.TranslateMessage(ctx, msg.ID, false)
		if err != nil {
			t.Fatalf("英文翻译失败：%v", err)
		}
		if tr.AlreadySimplified || tr.SourceLanguage != "英语" {
			t.Fatalf("应识别为需要翻译的英语：%+v", tr)
		}
		if tr.Subject != "Harbor Hall 的周五同步" {
			t.Fatalf("译后主题不符合预期：%q", tr.Subject)
		}
		for _, token := range []string{"Harbor Hall", "2026-12-18", "15:00", "尚未确定", "alex@example.com", "https://example.com/schedule", "\n"} {
			if !strings.Contains(tr.Subject+"\n"+tr.Body, token) {
				t.Fatalf("译文丢失 %q：%+v", token, tr)
			}
		}
		if strings.Contains(tr.Body, "已经确定") {
			t.Fatalf("译文把未确定写成了已确定：%q", tr.Body)
		}
		if translationRequestCount(&mu, &requests) != before+1 {
			t.Fatalf("非中文应正好请求一次模型")
		}
		raw := latestTranslationRequest(&mu, &requests)
		var payload struct {
			Model    string `json:"model"`
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.Unmarshal(raw, &payload); err != nil {
			t.Fatalf("无法解析模型请求：%v", err)
		}
		if payload.Model != "deepseek-chat" {
			t.Fatalf("应复用已配置模型，实际：%s", payload.Model)
		}
		joined := payload.Messages[0].Content + "\n" + payload.Messages[1].Content
		if strings.Contains(joined, "<p") || strings.Contains(joined, "<a ") || strings.Contains(joined, "<html") {
			t.Fatalf("不应把 HTML 原样交给模型：%s", joined)
		}
		if !strings.Contains(joined, "Harbor Hall") || !strings.Contains(joined, "not yet confirmed") || !strings.Contains(joined, "2026-12-18 15:00") {
			t.Fatalf("请求应包含原文的时间、地点和未确定状态：%s", joined)
		}
		if !strings.Contains(joined, "\n") || !strings.Contains(joined, "alex@example.com") {
			t.Fatalf("请求应保留段落、邮箱和链接：%s", joined)
		}
		cachedView, err := svc.TranslateMessage(ctx, msg.ID, false)
		if err != nil || cachedView.Body != tr.Body || translationRequestCount(&mu, &requests) != before+1 {
			t.Fatalf("同一封邮件再次打开应直接使用上次译文：%+v err=%v", cachedView, err)
		}
		cached, err := svc.GetCachedMailTranslation(msg.ID)
		if err != nil || cached.Body != tr.Body || cached.Subject != tr.Subject {
			t.Fatalf("内存译文与返回结果不一致：%+v err=%v", cached, err)
		}
		if got := mustMessageSubject(t, store, msg.ID); got != subject {
			t.Fatalf("服务器与列表主题应保持原文：%q", got)
		}
		listed, err := svc.ListMessages(MessageListQuery{AccountID: msg.AccountID, View: "inbox"})
		if err != nil {
			t.Fatalf("读取列表失败：%v", err)
		}
		found := false
		for _, item := range listed {
			if item.ID == msg.ID {
				found = true
				if item.Subject != subject {
					t.Fatalf("列表主题被改成译文：%q", item.Subject)
				}
			}
		}
		if !found {
			t.Fatalf("列表里找不到原邮件")
		}
	})

	t.Run("失败时不留下半截译文", func(t *testing.T) {
		mu.Lock()
		mode = "faithful"
		mu.Unlock()
		subject := "Release plan at Harbor Hall"
		body := "The release plan at Harbor Hall on 2026-12-18 15:00 is not yet confirmed.\nWrite to alex@example.com and open https://example.com/schedule."
		msg := seedTranslationMessage(t, store, "en-plain", subject, "text", "", body)
		good, err := svc.TranslateMessage(ctx, msg.ID, false)
		if err != nil {
			t.Fatalf("首次翻译失败：%v", err)
		}
		mu.Lock()
		mode = "partial"
		mu.Unlock()
		partial, err := svc.TranslateMessage(ctx, msg.ID, true)
		if err == nil {
			t.Fatalf("半截译文应视为失败")
		}
		if partial.Subject != "" || partial.Body != "" || strings.Contains(partial.Subject+partial.Body, "半截") {
			t.Fatalf("失败时不应返回半截译文：%+v", partial)
		}
		cached, cacheErr := svc.GetCachedMailTranslation(msg.ID)
		if cacheErr != nil || cached.Body != good.Body || strings.Contains(cached.Body, "半截") || strings.Contains(cached.Subject, "半截") {
			t.Fatalf("失败后应保留上一次完整译文：%+v err=%v", cached, cacheErr)
		}

		mu.Lock()
		mode = "absolute"
		mu.Unlock()
		absoluteMsg := seedTranslationMessage(t, store, "en-absolute", subject, "text", "", body)
		absolute, absErr := svc.TranslateMessage(ctx, absoluteMsg.ID, false)
		if absErr == nil || absolute.Body != "" {
			t.Fatalf("把尚未确定写成已经确定时应丢弃结果：%+v err=%v", absolute, absErr)
		}
		empty, _ := svc.GetCachedMailTranslation(absoluteMsg.ID)
		if empty.TranslatedAt != 0 || empty.Body != "" {
			t.Fatalf("失败的译文不应写入内存：%+v", empty)
		}

		mu.Lock()
		mode = "faithful"
		mu.Unlock()
		kept, err := svc.TranslateMessage(ctx, absoluteMsg.ID, false)
		if err != nil {
			t.Fatalf("补上一次完整译文失败：%v", err)
		}
		onlyConfirmed, _ := json.Marshal(map[string]string{
			"sourceLanguage": "英语",
			"subject":        "Harbor Hall 的周五同步",
			"body":           "Harbor Hall 在 2026-12-18 15:00 的周五同步已确认。\n请写信给 alex@example.com，或打开 https://example.com/schedule。",
		})
		mu.Lock()
		mode = "scripted"
		scripted = string(onlyConfirmed)
		mu.Unlock()
		rejected, rejErr := svc.TranslateMessage(ctx, absoluteMsg.ID, true)
		if rejErr == nil || rejected.Body != "" {
			t.Fatalf("只写成已确认时应丢弃：%+v err=%v", rejected, rejErr)
		}
		still, _ := svc.GetCachedMailTranslation(absoluteMsg.ID)
		if still.Body != kept.Body || strings.Contains(still.Body, "已确认") {
			t.Fatalf("已确认的失败结果不应覆盖完整译文：%+v", still)
		}
	})

	t.Run("普通英文短语可以译成中文且链接仍保留", func(t *testing.T) {
		subject := "Weekly Status Update"
		body := "Action Required: Quarterly Business Review.\nView Details, Join Meeting and Reset Password. Good Morning. Next Steps from Human Resources: https://example.com/status"
		accepted, _ := json.Marshal(map[string]string{
			"sourceLanguage": "英语",
			"subject":        "每周状态更新",
			"body":           "需要处理：季度业务回顾。\n查看详情、加入会议并重置密码。早上好。人力资源的后续步骤：https://example.com/status",
		})
		mu.Lock()
		mode = "scripted"
		scripted = string(accepted)
		mu.Unlock()
		msg := seedTranslationMessage(t, store, "en-ordinary", subject, "text", "", body)
		tr, err := svc.TranslateMessage(ctx, msg.ID, false)
		if err != nil {
			t.Fatalf("普通英文短语译成中文应被接受：%v", err)
		}
		if strings.Contains(tr.Subject, "Weekly Status Update") || strings.Contains(tr.Body, "Action Required") || strings.Contains(tr.Body, "Human Resources") {
			t.Fatalf("普通短语应允许译成中文：%+v", tr)
		}
		if !strings.Contains(tr.Subject, "每周状态更新") || !strings.Contains(tr.Body, "查看详情") || !strings.Contains(tr.Body, "https://example.com/status") {
			t.Fatalf("译文应是中文并保留链接：%+v", tr)
		}

		dropped, _ := json.Marshal(map[string]string{
			"sourceLanguage": "英语",
			"subject":        "每周状态更新",
			"body":           "需要处理：季度业务回顾。\n查看详情、加入会议并重置密码。早上好。人力资源的后续步骤。",
		})
		mu.Lock()
		scripted = string(dropped)
		mu.Unlock()
		lost, lostErr := svc.TranslateMessage(ctx, msg.ID, true)
		if lostErr == nil || lost.Body != "" {
			t.Fatalf("丢掉链接的译文应被拒绝：%+v err=%v", lost, lostErr)
		}
		cached, _ := svc.GetCachedMailTranslation(msg.ID)
		if !strings.Contains(cached.Body, "https://example.com/status") {
			t.Fatalf("丢掉链接后应保留上一次带链接的译文：%+v", cached)
		}
	})

	t.Run("同一封邮件可以同时有已确认和未确定", func(t *testing.T) {
		subject := "Room plan"
		body := "The date 2026-12-18 is confirmed, but the room is not yet confirmed."
		for _, phrase := range []string{"尚未确定", "未定", "有待确定", "尚未敲定", "待确认"} {
			content, _ := json.Marshal(map[string]string{
				"sourceLanguage": "英语",
				"subject":        "会议室安排",
				"body":           "日期 2026-12-18 已确认，但会议室" + phrase + "。",
			})
			mu.Lock()
			mode = "scripted"
			scripted = string(content)
			mu.Unlock()
			msg := seedTranslationMessage(t, store, "en-mixed-"+phrase, subject, "text", "", body)
			tr, err := svc.TranslateMessage(ctx, msg.ID, false)
			if err != nil {
				t.Fatalf("译成 %s 时应接受：%v", phrase, err)
			}
			if !strings.Contains(tr.Body, "2026-12-18") || !strings.Contains(tr.Body, "已确认") || !strings.Contains(tr.Body, phrase) {
				t.Fatalf("日期和两种状态都应留下：%+v", tr)
			}
		}
	})

	t.Run("未配置大模型不发请求", func(t *testing.T) {
		before := translationRequestCount(&mu, &requests)
		disabled := &MailService{
			store:        store,
			creds:        svc.creds,
			aiHTTPClient: svc.aiHTTPClient,
		}
		_, err := disabled.SaveAIConfig(SaveAIConfigInput{
			Enabled:          false,
			DecisionEndpoint: mock.URL + "/v1/systemone",
			DecisionModel:    "decision-model",
			LLMEndpoint:      mock.URL + "/v1/chat/completions",
			LLMModel:         "deepseek-chat",
			IntranetOnly:     true,
		})
		if err != nil {
			t.Fatalf("保存关闭状态失败：%v", err)
		}
		msg := seedTranslationMessage(t, store, "en-off", "Friday sync at Harbor Hall", "text", "", "The Friday sync at Harbor Hall on 2026-12-18 15:00 is not yet confirmed.")
		tr, err := disabled.TranslateMessage(ctx, msg.ID, false)
		if err == nil || err.Error() != "AI 引擎当前已关闭，请在「设置 → AI 引擎」中开启" {
			t.Fatalf("未配置大模型的提示应与 AI 摘要一致：%v %+v", err, tr)
		}
		if tr.Body != "" || tr.Subject != "" {
			t.Fatalf("未配置时不应返回译文：%+v", tr)
		}
		if translationRequestCount(&mu, &requests) != before {
			t.Fatalf("未配置大模型不应发请求")
		}
	})
}

func chatCompletionJSON(content string) string {
	payload := map[string]any{
		"model": "deepseek-chat",
		"choices": []map[string]any{
			{"message": map[string]string{"role": "assistant", "content": content}},
		},
	}
	raw, _ := json.Marshal(payload)
	return string(raw)
}

func newTranslationTestService(t *testing.T, mock *httptest.Server) (*MailStore, *MailService) {
	t.Helper()
	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开测试数据库失败：%v", err)
	}
	t.Cleanup(func() { store.Close() })
	acc := Account{
		ID: "acc-translate", Label: "邮箱", Email: "me@example.com",
		Provider: ProviderIMAP, Endpoint: "imap.example.com:993", AuthMode: "password",
	}
	if err := store.UpsertAccount(acc); err != nil {
		t.Fatalf("写入测试账号失败：%v", err)
	}
	inbox := Folder{
		ID: folderLocalID(acc.ID, "inbox"), AccountID: acc.ID, RemoteID: "inbox",
		DisplayName: "收件箱", FolderType: "inbox",
	}
	if err := store.UpsertFolders([]Folder{inbox}); err != nil {
		t.Fatalf("写入测试文件夹失败：%v", err)
	}
	svc := &MailService{
		store:        store,
		creds:        newCredentialStoreWithBackend(newMemorySecretBackend()),
		aiHTTPClient: mock.Client(),
	}
	if _, err := svc.SaveAIConfig(SaveAIConfigInput{
		Enabled:          true,
		DecisionEndpoint: mock.URL + "/v1/systemone",
		DecisionModel:    "decision-model",
		LLMEndpoint:      mock.URL + "/v1/chat/completions",
		LLMModel:         "deepseek-chat",
		IntranetOnly:     true,
		ReplyTone:        "concise",
		FollowUpHours:    48,
	}); err != nil {
		t.Fatalf("保存 AI 配置失败：%v", err)
	}
	return store, svc
}

func seedTranslationMessage(t *testing.T, store *MailStore, remoteID, subject, bodyType, bodyHTML, bodyText string) MessageSummary {
	t.Helper()
	msg := MessageSummary{
		ID:          messageLocalID("acc-translate", remoteID),
		AccountID:   "acc-translate",
		FolderID:    folderLocalID("acc-translate", "inbox"),
		RemoteID:    remoteID,
		Subject:     subject,
		SenderName:  "同事",
		SenderEmail: "alex@example.com",
		To:          []EmailAddress{{Name: "我", Email: "me@example.com"}},
		BodyPreview: bodyText,
		ReceivedAt:  1797177000000,
		BodyCached:  true,
	}
	if err := store.UpsertMessageSummaries([]MessageSummary{msg}); err != nil {
		t.Fatalf("写入测试邮件失败：%v", err)
	}
	if err := store.SaveCachedBody(msg.ID, bodyType, bodyHTML, bodyText, 200); err != nil {
		t.Fatalf("写入测试正文失败：%v", err)
	}
	return msg
}

func mustMessageSubject(t *testing.T, store *MailStore, messageID string) string {
	t.Helper()
	msg, err := store.GetMessageSummary(messageID)
	if err != nil {
		t.Fatalf("读取邮件主题失败：%v", err)
	}
	return msg.Subject
}

func translationRequestCount(mu *sync.Mutex, requests *[][]byte) int {
	mu.Lock()
	defer mu.Unlock()
	return len(*requests)
}

func latestTranslationRequest(mu *sync.Mutex, requests *[][]byte) []byte {
	mu.Lock()
	defer mu.Unlock()
	if len(*requests) == 0 {
		return nil
	}
	return append([]byte(nil), (*requests)[len(*requests)-1]...)
}
