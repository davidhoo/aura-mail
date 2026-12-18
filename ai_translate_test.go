package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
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
		subject := "Friday sync at Harbor Hall"
		htmlBody := `<html><body><p>The Friday sync at Harbor Hall on 2026-12-18 15:00 is not yet confirmed.</p><p>Please write to <a href="https://example.com/schedule">alex@example.com</a>.</p></body></html>`
		full := htmlScriptedReply(t, htmlBody, "Harbor Hall 的周五同步", func(text string) string {
			switch strings.TrimSpace(text) {
			case "The Friday sync at Harbor Hall on 2026-12-18 15:00 is not yet confirmed.":
				return "Harbor Hall 在 2026-12-18 15:00 的周五同步尚未确定。"
			case "Please write to alex@example.com.":
				return "请写信给 alex@example.com。"
			default:
				t.Fatalf("未预期的文本段：%q", text)
				return text
			}
		})
		mu.Lock()
		mode, scripted = "scripted", full
		mu.Unlock()
		before := translationRequestCount(&mu, &requests)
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
		for _, token := range []string{"Harbor Hall", "2026-12-18", "15:00", "尚未确定", "alex@example.com", "https://example.com/schedule", "<p", `href="https://example.com/schedule"`} {
			if !strings.Contains(tr.Subject+"\n"+tr.Body, token) {
				t.Fatalf("译文丢失 %q：%+v", token, tr)
			}
		}
		if !strings.Contains(tr.Body, "</a>") || strings.Contains(tr.Body, "The Friday sync") {
			t.Fatalf("富文本译文应保留标签，并替换可见文字：%s", tr.Body)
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

	t.Run("富文本译文保留样式链接和图片地址", func(t *testing.T) {
		subject := "Weekly Status Update"
		htmlBody := `<div style="color:#155;font-family:Georgia,serif"><p style="color:#1a73e8">Weekly Status Update</p><p>Please <a href="https://example.com/status" style="color:blue">View Details</a>.</p><img src="https://example.com/banner.png" alt="Banner" style="width:120px"><pre><code>keep this code</code></pre><script>alert(1)</script><style>.x{color:red}</style></div>`
		full := htmlScriptedReply(t, htmlBody, "每周状态更新", func(text string) string {
			switch strings.TrimSpace(text) {
			case "Weekly Status Update":
				return "每周状态更新"
			case "Please View Details.":
				return "请查看详情。"
			default:
				t.Fatalf("未预期的文本段：%q", text)
				return text
			}
		})
		mu.Lock()
		mode = "scripted"
		scripted = full
		mu.Unlock()
		msg := seedTranslationMessage(t, store, "en-layout", subject, "html", htmlBody, "plain fallback")
		tr, err := svc.TranslateMessage(ctx, msg.ID, false)
		if err != nil {
			t.Fatalf("带样式的 HTML 应能翻译：%v", err)
		}
		for _, token := range []string{
			`style="color:#155;font-family:Georgia,serif"`,
			`style="color:#1a73e8"`,
			`href="https://example.com/status"`,
			`style="color:blue"`,
			`src="https://example.com/banner.png"`,
			`style="width:120px"`,
			"<pre>", "<code>", "keep this code", "</code>",
			"<script>", "alert(1)", "</script>",
			"<style>", ".x{color:red}", "</style>",
			"<img", "<a ", "</a>",
			"每周状态更新", "查看详情",
		} {
			if !strings.Contains(tr.Body, token) {
				t.Fatalf("译文应保留原有标签和地址，实际缺少 %q：%s", token, tr.Body)
			}
		}
		if strings.Contains(tr.Body, "Weekly Status Update") || strings.Contains(tr.Body, "View Details") {
			t.Fatalf("可见文字应换成简体中文：%s", tr.Body)
		}
		raw := latestTranslationRequest(&mu, &requests)
		var payload struct {
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.Unmarshal(raw, &payload); err != nil || len(payload.Messages) < 2 {
			t.Fatalf("无法解析模型请求：%v", err)
		}
		userPrompt := payload.Messages[1].Content
		for _, hidden := range []string{"<p", "<a ", "<img", "<style", "<script", "alert(1)", "keep this code", "banner.png", "color:#1a73e8"} {
			if strings.Contains(userPrompt, hidden) {
				t.Fatalf("不应把标签、代码、脚本或图片地址交给模型：%s", userPrompt)
			}
		}
		if !strings.Contains(userPrompt, "View Details") || !strings.Contains(userPrompt, "https://example.com/status") && !strings.Contains(tr.Body, "https://example.com/status") {
			t.Fatalf("链接应被保留：prompt=%s body=%s", userPrompt, tr.Body)
		}

		shortPieces, splitErr := splitHTMLForTranslation(htmlBody)
		if splitErr != nil {
			t.Fatal(splitErr)
		}
		shortTexts, _ := htmlTextsWithinBudget(shortPieces)
		if len(shortTexts) < 2 {
			t.Fatalf("样式邮件至少应有两段可见文字：%v", shortTexts)
		}
		shortPayload, _ := json.Marshal(map[string]any{
			"sourceLanguage": "英语",
			"subject":        "每周状态更新",
			"texts":          shortTexts[:len(shortTexts)-1],
		})
		mu.Lock()
		scripted = string(shortPayload)
		mu.Unlock()
		lost, lostErr := svc.TranslateMessage(ctx, msg.ID, true)
		if lostErr == nil || lost.Body != "" || strings.Contains(lost.Body, "<") {
			t.Fatalf("少返回一段文本时不应留下半截 HTML：%+v err=%v", lost, lostErr)
		}
		cached, _ := svc.GetCachedMailTranslation(msg.ID)
		if cached.Body != tr.Body || !strings.Contains(cached.Body, `src="https://example.com/banner.png"`) || !strings.Contains(cached.Body, "查看详情") {
			t.Fatalf("失败后应保留上一份完整 HTML 译文：%s", cached.Body)
		}

		fresh := seedTranslationMessage(t, store, "en-layout-short", subject, "html", htmlBody, "plain fallback")
		rejected, rejErr := svc.TranslateMessage(ctx, fresh.ID, false)
		if rejErr == nil || rejected.Body != "" {
			t.Fatalf("没有旧译文时，少一段文本也不应写入半截 HTML：%+v err=%v", rejected, rejErr)
		}
		empty, _ := svc.GetCachedMailTranslation(fresh.ID)
		if empty.TranslatedAt != 0 || empty.Body != "" {
			t.Fatalf("失败的 HTML 译文不应写入内存：%+v", empty)
		}
	})

	t.Run("营销邮件按整句翻译且失败时保留上次完整译文", func(t *testing.T) {
		const preview = `<div style="display:none">Preview text about the offer and the product name.</div>`
		const start = preview + `<table><tr><td class="offer" style="color:blue">
`
		const end = `</td><td><button>Get started</button></td></tr></table><img src="https://example.com/banner.png">`
		const body = start + `<span>Claim</span> <span>up to</span> <span>$500</span> <span>in credits for</span>
<a href="https://example.com/product">Example API</a>` + end
		msg := seedTranslationMessage(t, store, "offer", "Offer", "html", body, "")
		reply := func(texts ...string) (MailTranslation, error) {
			data, _ := json.Marshal(map[string]any{"sourceLanguage": "英语", "subject": "优惠", "texts": texts})
			mu.Lock()
			mode, scripted = "scripted", string(data)
			mu.Unlock()
			return svc.TranslateMessage(ctx, msg.ID, true)
		}
		const offer = "领取最高 $500 的 Example API 额度"
		tr, err := reply(offer, "开始使用")
		var payload struct {
			MaxTokens int `json:"max_tokens"`
			Messages  []struct{ Content string }
		}
		if e := json.Unmarshal(latestTranslationRequest(&mu, &requests), &payload); e != nil || len(payload.Messages) < 2 || payload.MaxTokens != 4096 {
			t.Fatalf("模型请求或输出上限异常：%+v，%v", payload, e)
		}
		prompt := payload.Messages[1].Content
		_, raw, ok := strings.Cut(prompt, "文本段：\n")
		var got []string
		if !ok || json.Unmarshal([]byte(raw), &got) != nil || !slices.Equal(got, []string{"Claim up to $500 in credits for Example API", "Get started"}) || strings.Contains(prompt, "Preview") {
			t.Fatalf("请求应只含两段可见文字：%s", prompt)
		}
		want := start + `<span>领取最高</span> <span></span> <span>$500</span> <span>的 Example API 额度</span>
<a href="https://example.com/product"></a>` + strings.Replace(end, "Get started", "开始使用", 1)
		if err != nil || tr.Body != want {
			t.Fatalf("应保留原有标签、金额和隐藏预览：%q，%v", tr.Body, err)
		}
		for _, bad := range [][]string{{offer}, {offer, " "}} {
			if partial, err := reply(bad...); err == nil || partial != (MailTranslation{}) {
				t.Fatalf("无效译文应整封丢弃：%v，%+v，%v", bad, partial, err)
			}
			if cached, _ := svc.GetCachedMailTranslation(msg.ID); cached != tr {
				t.Fatalf("失败结果覆盖了完整译文：%+v", cached)
			}
		}
		for _, rewritten := range []string{"领取最高 1,200 美元额度", "领取最高 1200 美元额度", "领取最高一千二百美元额度"} {
			normalized, err := reply(rewritten, "开始")
			if err != nil || !strings.Contains(normalized.Body, "$500") || strings.Contains(normalized.Body, "1200") || strings.Contains(normalized.Body, "1,200") {
				t.Fatalf("改写金额应写回原文 $500：%q，%v，%s", rewritten, err, normalized.Body)
			}
		}
		extra, err := reply("领取最高 5000 美元额度", "开始")
		if err != nil || strings.Count(extra.Body, "$500") != 1 || strings.Contains(extra.Body, "5000") {
			t.Fatalf("对不上的金额应丢掉并补回原文：%v，%s", err, extra.Body)
		}
		dup, err := reply("领取 $500 和 $500", "开始")
		if err != nil || strings.Count(dup.Body, "$500") != 1 {
			t.Fatalf("多出来的相同金额不应再写一份：%v，%s", err, dup.Body)
		}
	})

	t.Run("正文过长时尾部文字和标签留在原处", func(t *testing.T) {
		subject := "Long note"
		head := strings.Repeat("Hello ", 1000)
		tail := `Keep this tail https://example.com/tail`
		htmlBody := `<div style="margin:8px"><p>` + head + `</p><p style="color:#123">` + tail + `</p><img src="https://example.com/banner.png" alt="Banner"></div>`
		pieces, err := splitHTMLForTranslation(htmlBody)
		if err != nil {
			t.Fatal(err)
		}
		texts, _ := htmlTextsWithinBudget(pieces)
		if len(texts) != 1 || strings.Contains(texts[0], "Keep this tail") {
			t.Fatalf("超长正文只应送出前面的文本段：%d %q", len(texts), texts)
		}
		payload, _ := json.Marshal(map[string]any{
			"sourceLanguage": "英语",
			"subject":        "长邮件",
			"texts":          []string{"你好"},
		})
		mu.Lock()
		mode = "scripted"
		scripted = string(payload)
		mu.Unlock()
		msg := seedTranslationMessage(t, store, "en-long-html", subject, "html", htmlBody, "plain")
		tr, err := svc.TranslateMessage(ctx, msg.ID, false)
		if err != nil {
			t.Fatalf("超长 HTML 翻译失败：%v", err)
		}
		for _, token := range []string{
			`style="margin:8px"`,
			`style="color:#123"`,
			tail,
			`src="https://example.com/banner.png"`,
			"<img",
			"</p>",
			"你好",
		} {
			if !strings.Contains(tr.Body, token) {
				t.Fatalf("尾部原文或标签丢失 %q：%s", token, tr.Body)
			}
		}
		if !strings.Contains(tr.Body, "</div>") || strings.Count(tr.Body, "<p") != 2 {
			t.Fatalf("不应为了截断删掉后半封邮件的标签：%s", tr.Body)
		}
		raw := latestTranslationRequest(&mu, &requests)
		if strings.Contains(string(raw), "Keep this tail") || strings.Contains(string(raw), "banner.png") || strings.Contains(string(raw), "<p") {
			t.Fatalf("请求不应包含未送出的尾部或标签：%s", raw)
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

func TestHTMLTranslationBoundaries(t *testing.T) {
	for _, tag := range []string{"p", "td", "th", "li", "h1", "h2", "h3", "h4", "h5", "h6", "blockquote", "figcaption", "dt", "dd", "caption", "button", "div"} {
		t.Run(tag, func(t *testing.T) {
			wrap := func(text string) string { return "<" + tag + ">" + text + "</" + tag + ">" }
			doc, err := splitHTMLForTranslation("<div>" + wrap(`<b>First</b><br><em>offer</em>`) + wrap(`Second <a href="https://example.com">offer</a>`) + "</div>")
			if err != nil {
				t.Fatal(err)
			}
			texts, _ := htmlTextsWithinBudget(doc)
			if !slices.Equal(texts, []string{"First offer", "Second offer"}) {
				t.Fatalf("相邻块应各自成段：%q", texts)
			}
		})
	}
}

func TestHTMLTranslationHiddenAndNumbers(t *testing.T) {
	const hidden = `<div STYLE="color:red; DiSpLaY : NoNe !important; width:0"><p>Preview</p></div><div HIDDEN="hidden"><span>Secret</span></div><noscript>Fallback</noscript><textarea>Input</textarea><pre>Sample</pre><code>Code</code><script>Script</script><style>Style</style>`
	const body = `<p><label>Use</label> <sup>30</sup> <u>days</u> <small>for</small> <strong>&#36;1,500.00</strong> <i>per</i> <sub>team</sub><span hidden>Skip</span></p>`
	doc, err := splitHTMLForTranslation(hidden + body)
	if err != nil {
		t.Fatal(err)
	}
	texts, sent := htmlTextsWithinBudget(doc)
	if !slices.Equal(texts, []string{"Use 30 days for $1,500.00 per team"}) {
		t.Fatalf("只应发送合并后的可见文字：%q", texts)
	}
	got, err := applyHTMLTranslations(doc, sent, []string{"使用 30 天收费 $1,500.00 每个<团队>"})
	want := hidden + `<p><label>使用</label> <sup>30</sup> <u>天收费</u> <small></small> <strong>&#36;1,500.00</strong> <i>每个&lt;团队&gt;</i> <sub></sub><span hidden>Skip</span></p>`
	if err != nil || got != want {
		t.Fatalf("隐藏节点、数字或转义结果异常：%s，%v", got, err)
	}
	got, err = applyHTMLTranslations(doc, sent, []string{"使用 30 天收费 1500 每个团队"})
	want = hidden + `<p><label>使用</label> <sup>30</sup> <u>天收费</u> <small></small> <strong>&#36;1,500.00</strong> <i>每个团队</i> <sub></sub><span hidden>Skip</span></p>`
	if err != nil || got != want {
		t.Fatalf("只改金额写法时应按原节点写回：%s，%v", got, err)
	}
	got, err = applyHTMLTranslations(doc, sent, []string{"使用 31 天收费 1500 每个团队"})
	want = hidden + `<p><label>使用  天收费 $1,500.00 每个团队 30</label> <sup></sup> <u></u> <small></small> <strong></strong> <i></i> <sub></sub><span hidden>Skip</span></p>`
	if err != nil || got != want {
		t.Fatalf("对不上的数字应丢弃，缺的原文数字补在段末：%s，%v", got, err)
	}
}

func TestHTMLTranslationBudget(t *testing.T) {
	head := strings.Repeat("A", mailTranslationMaxRunes-2)
	for _, tc := range []struct{ body, sent, want string }{
		{`<b>$500</b> left`, head, `<b>$500</b> left`},
		{`<b>日本語</b> left`, head + "日本", `<b>語</b> left`},
	} {
		doc, err := splitHTMLForTranslation("<p>" + head + tc.body + "</p>")
		if err != nil {
			t.Fatal(err)
		}
		texts, sent := htmlTextsWithinBudget(doc)
		if !slices.Equal(texts, []string{tc.sent}) {
			t.Fatal("截断位置不正确")
		}
		got, err := applyHTMLTranslations(doc, sent, []string{"译文"})
		if err != nil || got != "<p>译文"+tc.want+"</p>" {
			t.Fatalf("截断后原文应留在原节点：%s，%v", got, err)
		}
	}
}

func htmlScriptedReply(t *testing.T, rawHTML, subject string, translate func(string) string) string {
	t.Helper()
	pieces, err := splitHTMLForTranslation(rawHTML)
	if err != nil {
		t.Fatalf("拆分 HTML 失败：%v", err)
	}
	texts, _ := htmlTextsWithinBudget(pieces)
	out := make([]string, len(texts))
	for i, text := range texts {
		out[i] = translate(text)
		if strings.TrimSpace(out[i]) == "" {
			t.Fatalf("测试译文为空：%q", text)
		}
	}
	payload, err := json.Marshal(map[string]any{
		"sourceLanguage": "英语",
		"subject":        subject,
		"texts":          out,
	})
	if err != nil {
		t.Fatalf("构造译文失败：%v", err)
	}
	return string(payload)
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
