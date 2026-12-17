package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/emersion/go-imap/v2"
)

func TestSearchLocalMatchesContactOnFromToCcAndBcc(t *testing.T) {
	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	defer store.Close()

	const (
		accID = "acc-contact"
		inbox = "fld-inbox"
		sent  = "fld-sent"
	)
	if err := store.UpsertAccount(Account{ID: accID, Label: "邮箱", Email: "me@example.com", Provider: ProviderIMAP}); err != nil {
		t.Fatalf("写入账号失败：%v", err)
	}
	if err := store.UpsertFolders([]Folder{
		{ID: inbox, AccountID: accID, RemoteID: "inbox", DisplayName: "收件箱", FolderType: "inbox"},
		{ID: sent, AccountID: accID, RemoteID: "sent", DisplayName: "已发送", FolderType: "sent"},
	}); err != nil {
		t.Fatalf("写入文件夹失败：%v", err)
	}

	messages := []MessageSummary{
		{ID: "m-from", AccountID: accID, FolderID: inbox, RemoteID: "from", Subject: "无关主题甲", SenderName: "李", SenderEmail: "li@example.com", ReceivedAt: 500},
		{ID: "m-to", AccountID: accID, FolderID: sent, RemoteID: "to", Subject: "无关主题乙", SenderName: "我", SenderEmail: "me@example.com", To: []EmailAddress{{Name: "李", Email: "li@example.com"}}, ReceivedAt: 400},
		{ID: "m-cc", AccountID: accID, FolderID: inbox, RemoteID: "cc", Subject: "无关主题丙", SenderName: "同事", SenderEmail: "other@example.com", Cc: []EmailAddress{{Name: "李", Email: "li@example.com"}}, ReceivedAt: 300},
		{ID: "m-bcc", AccountID: accID, FolderID: sent, RemoteID: "bcc", Subject: "无关主题丁", SenderName: "我", SenderEmail: "me@example.com", ReceivedAt: 200},
		{ID: "m-ali", AccountID: accID, FolderID: inbox, RemoteID: "ali", Subject: "无关主题戊", SenderName: "阿丽", SenderEmail: "ali@example.com", To: []EmailAddress{{Name: "阿丽", Email: "ali@example.com"}}, ReceivedAt: 150},
		{ID: "m-ali-body", AccountID: accID, FolderID: inbox, RemoteID: "ali-body", Subject: "报价单", SenderName: "同事", SenderEmail: "other@example.com", ReceivedAt: 140},
		{ID: "m-body", AccountID: accID, FolderID: inbox, RemoteID: "body", Subject: "会议通知", SenderName: "同事", SenderEmail: "other@example.com", ReceivedAt: 130},
		{ID: "m-name", AccountID: accID, FolderID: inbox, RemoteID: "name", Subject: "周报", SenderName: "同事", SenderEmail: "other@example.com", To: []EmailAddress{{Name: "张三", Email: "zhangsan@example.com"}}, ReceivedAt: 120},
		{ID: "m-us", AccountID: accID, FolderID: inbox, RemoteID: "us", Subject: "下划线地址", SenderEmail: "a_b@example.com", ReceivedAt: 110},
		{ID: "m-ux", AccountID: accID, FolderID: inbox, RemoteID: "ux", Subject: "通配符干扰", SenderEmail: "axb@example.com", ReceivedAt: 100},
	}
	if err := store.UpsertMessageSummaries(messages); err != nil {
		t.Fatalf("写入邮件失败：%v", err)
	}
	if err := store.SaveCachedBodyWithBcc("m-bcc", "text", "", "密送正文", []EmailAddress{{Name: "李", Email: "li@example.com"}}, 20); err != nil {
		t.Fatalf("写入密送失败：%v", err)
	}
	if err := store.SaveCachedBody("m-ali-body", "text", "", "请写到 ali@example.com", 20); err != nil {
		t.Fatalf("写入干扰正文失败：%v", err)
	}
	if err := store.SaveCachedBody("m-body", "text", "", "请写到 li@example.com 谢谢", 20); err != nil {
		t.Fatalf("写入正文失败：%v", err)
	}

	assertIDs := func(query string, want []string, forbid []string) {
		t.Helper()
		hits, err := store.SearchLocal(accID, query, 20)
		if err != nil {
			t.Fatalf("搜索 %q 失败：%v", query, err)
		}
		got := map[string]bool{}
		for _, hit := range hits {
			got[hit.ID] = true
		}
		for _, id := range want {
			if !got[id] {
				t.Errorf("搜索 %q 应命中 %s，实际 %v", query, id, got)
			}
		}
		for _, id := range forbid {
			if got[id] {
				t.Errorf("搜索 %q 不应命中 %s，实际 %v", query, id, got)
			}
		}
	}

	assertIDs("li@example.com", []string{"m-from", "m-to", "m-cc", "m-bcc", "m-body"}, []string{"m-ali", "m-ali-body", "m-name"})
	assertIDs("li@", []string{"m-from", "m-to", "m-cc", "m-bcc", "m-body"}, []string{"m-ali", "m-ali-body"})
	assertIDs("张三", []string{"m-name"}, []string{"m-from", "m-ali"})
	assertIDs("a_b@example.com", []string{"m-us"}, []string{"m-ux"})
	assertIDs("周报", []string{"m-name"}, nil)
}

func TestIMAPTextFallbackIncludesToAndCc(t *testing.T) {
	criteria := imapTextFallbackCriteria("li@example.com", []imap.Flag{imap.FlagDeleted})
	if len(criteria.Header) != 0 {
		t.Fatalf("回退条件不能把主题和收件人同时 AND：%+v", criteria.Header)
	}
	if len(criteria.Or) != 1 {
		t.Fatalf("回退条件应是一组 OR，实际 %d 组", len(criteria.Or))
	}
	left, right := criteria.Or[0][0], criteria.Or[0][1]
	if len(left.Or) != 1 || len(right.Or) != 1 {
		t.Fatalf("主题/发件人与收件人/抄送应各自成组：左 %+v 右 %+v", left.Or, right.Or)
	}
	keys := map[string]int{}
	var walk func(*imap.SearchCriteria)
	walk = func(c *imap.SearchCriteria) {
		for _, header := range c.Header {
			keys[header.Key]++
			if header.Value != "li@example.com" {
				t.Errorf("条件 %s 的查询词不正确：%q", header.Key, header.Value)
			}
		}
		for _, pair := range c.Or {
			walk(&pair[0])
			walk(&pair[1])
		}
	}
	walk(criteria)
	for _, key := range []string{"Subject", "From", "To", "Cc"} {
		if keys[key] != 1 {
			t.Errorf("回退条件应包含且只包含一次 %s，实际 %v", key, keys)
		}
	}
	if len(criteria.NotFlag) != 1 || criteria.NotFlag[0] != imap.FlagDeleted {
		t.Fatalf("回退条件应排除已删除邮件：%v", criteria.NotFlag)
	}
}

func TestEWSContactSearchFoldersCoverSentAndArchive(t *testing.T) {
	folders := []Folder{
		{ID: "in", FolderType: "inbox"},
		{ID: "out", FolderType: "sent"},
		{ID: "arc", FolderType: "archive"},
		{ID: "junk", FolderType: "junk"},
	}
	scopes := ewsContactSearchFolders(folders, "fallback-inbox")
	got := map[string]EWSSearchFolder{}
	for _, scope := range scopes {
		got[scope.DistinguishedID] = scope
	}
	if got["inbox"].FolderID != "in" || got["inbox"].Traversal != "Shallow" {
		t.Fatalf("收件箱范围不正确：%+v", got["inbox"])
	}
	if got["sentitems"].FolderID != "out" || got["sentitems"].Traversal != "Shallow" {
		t.Fatalf("已发送范围不正确：%+v", got["sentitems"])
	}
	if got["archive"].FolderID != "arc" || !got["archive"].Optional || got["archive"].Traversal != "Shallow" {
		t.Fatalf("归档范围不正确：%+v", got["archive"])
	}
	if _, ok := got["junkemail"]; ok {
		t.Fatalf("不应把垃圾邮件夹纳入联系人检索：%+v", scopes)
	}

	withoutArchive := ewsContactSearchFolders([]Folder{{ID: "in", FolderType: "inbox"}}, "")
	if len(withoutArchive) != 2 || withoutArchive[1].DistinguishedID != "sentitems" {
		t.Fatalf("没有归档夹时仍应检索已发送：%+v", withoutArchive)
	}
}

func TestEWSSearchMessagesReadsInboxAndSent(t *testing.T) {
	var seen []string
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body := string(raw)
		if !strings.Contains(body, "<m:FindItem") || !strings.Contains(body, "li@example.com") {
			http.NotFound(w, r)
			return
		}
		if strings.Contains(body, `Traversal="Deep"`) {
			t.Errorf("FindItem 不应发送文档未列出的 Traversal=Deep")
		}
		traversal := "other"
		if strings.Contains(body, `Traversal="Shallow"`) {
			traversal = "Shallow"
		}
		folder := ""
		switch {
		case strings.Contains(body, `Id="sentitems"`):
			folder = "sentitems"
		case strings.Contains(body, `Id="archive"`):
			folder = "archive"
		case strings.Contains(body, `Id="inbox"`):
			folder = "inbox"
		}
		seen = append(seen, folder+"/"+traversal)
		w.Header().Set("Content-Type", "text/xml; charset=utf-8")
		switch folder {
		case "inbox":
			_, _ = w.Write([]byte(ewsFindItemEnvelope(`<t:Message><t:ItemId Id="ews-in"/><t:Subject>对方来信</t:Subject><t:DateTimeReceived>2026-12-01T00:00:00Z</t:DateTimeReceived><t:IsRead>true</t:IsRead><t:From><t:Mailbox><t:Name>李</t:Name><t:EmailAddress>li@example.com</t:EmailAddress></t:Mailbox></t:From></t:Message>`)))
		case "sentitems":
			_, _ = w.Write([]byte(ewsFindItemEnvelope(`<t:Message><t:ItemId Id="ews-sent"/><t:Subject>发给对方</t:Subject><t:DateTimeReceived>2026-12-02T00:00:00Z</t:DateTimeReceived><t:IsRead>true</t:IsRead><t:From><t:Mailbox><t:Name>我</t:Name><t:EmailAddress>me@example.com</t:EmailAddress></t:Mailbox></t:From></t:Message>`)))
		default:
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="utf-8"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types"><s:Body><m:FindItemResponse><m:ResponseMessages><m:FindItemResponseMessage ResponseClass="Error"><m:MessageText>folder missing</m:MessageText><m:ResponseCode>ErrorFolderNotFound</m:ResponseCode></m:FindItemResponseMessage></m:ResponseMessages></m:FindItemResponse></s:Body></s:Envelope>`))
		}
	}))
	defer server.Close()

	client := newEWSClient(server.Client().Transport)
	hits, err := client.SearchMessages(context.Background(), "acc-ews", server.URL, EWSAuthBasic, "me@example.com", "secret", "li@example.com", 10, []EWSSearchFolder{
		{DistinguishedID: "inbox", FolderID: "fld-inbox", Traversal: "Shallow"},
		{DistinguishedID: "sentitems", FolderID: "fld-sent", Traversal: "Shallow"},
		{DistinguishedID: "archive", FolderID: "fld-archive", Traversal: "Shallow", Optional: true},
	})
	if err != nil {
		t.Fatalf("EWS 检索失败：%v，请求 %v", err, seen)
	}
	byRemote := map[string]MessageSummary{}
	for _, hit := range hits {
		byRemote[hit.RemoteID] = hit
	}
	if byRemote["ews-in"].FolderID != "fld-inbox" || byRemote["ews-in"].Source != "remote-search" {
		t.Fatalf("收件箱命中不正确：%+v", byRemote["ews-in"])
	}
	if byRemote["ews-sent"].FolderID != "fld-sent" || byRemote["ews-sent"].Subject != "发给对方" {
		t.Fatalf("已发送命中不正确：%+v", byRemote["ews-sent"])
	}
	joined := strings.Join(seen, ",")
	for _, want := range []string{"inbox/Shallow", "sentitems/Shallow", "archive/Shallow"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("应请求 %s，实际 %s", want, joined)
		}
	}
	for _, got := range seen {
		if strings.HasSuffix(got, "/Deep") || strings.Contains(got, "Deep") {
			t.Fatalf("FindItem 不应深遍历，实际 %s", joined)
		}
	}
}

func TestEWSSearchFindItemStaysShallow(t *testing.T) {
	var seen []string
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body := string(raw)
		if strings.Contains(body, `Traversal="Deep"`) {
			t.Errorf("FindItem 不应发送 Traversal=Deep")
		}
		seen = append(seen, map[bool]string{true: "shallow", false: "other"}[strings.Contains(body, `Traversal="Shallow"`)])
		w.Header().Set("Content-Type", "text/xml; charset=utf-8")
		_, _ = w.Write([]byte(ewsFindItemEnvelope(`<t:Message><t:ItemId Id="ews-shallow"/><t:Subject>浅层已发送</t:Subject><t:DateTimeReceived>2026-12-03T00:00:00Z</t:DateTimeReceived><t:IsRead>true</t:IsRead><t:From><t:Mailbox><t:Name>我</t:Name><t:EmailAddress>me@example.com</t:EmailAddress></t:Mailbox></t:From></t:Message>`)))
	}))
	defer server.Close()

	client := newEWSClient(server.Client().Transport)
	hits, err := client.SearchMessages(context.Background(), "acc-ews", server.URL, EWSAuthBasic, "me@example.com", "secret", "li@example.com", 5, []EWSSearchFolder{
		{DistinguishedID: "sentitems", FolderID: "fld-sent", Traversal: "Deep"},
	})
	if err != nil || len(hits) != 1 || hits[0].RemoteID != "ews-shallow" || hits[0].FolderID != "fld-sent" {
		t.Fatalf("即使调用方填写 Deep，FindItem 也只应浅层检索已发送：err=%v hits=%+v seen=%v", err, hits, seen)
	}
	if len(seen) != 1 || seen[0] != "shallow" {
		t.Fatalf("应只发送一次 Shallow，不再深遍历后回退，实际 %v", seen)
	}
}

func TestEWSSearchSentWithoutLocalFolderDoesNotBorrowInbox(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body := string(raw)
		w.Header().Set("Content-Type", "text/xml; charset=utf-8")
		switch {
		case strings.Contains(body, `Id="sentitems"`):
			_, _ = w.Write([]byte(ewsFindItemEnvelope(`<t:Message><t:ItemId Id="ews-sent"/><t:Subject>已发送</t:Subject><t:DateTimeReceived>2026-12-02T00:00:00Z</t:DateTimeReceived><t:IsRead>true</t:IsRead><t:From><t:Mailbox><t:Name>我</t:Name><t:EmailAddress>me@example.com</t:EmailAddress></t:Mailbox></t:From></t:Message>`)))
		case strings.Contains(body, `Id="archive"`):
			_, _ = w.Write([]byte(ewsFindItemEnvelope(`<t:Message><t:ItemId Id="ews-archive"/><t:Subject>归档</t:Subject><t:DateTimeReceived>2026-12-03T00:00:00Z</t:DateTimeReceived><t:IsRead>true</t:IsRead><t:From><t:Mailbox><t:Name>我</t:Name><t:EmailAddress>me@example.com</t:EmailAddress></t:Mailbox></t:From></t:Message>`)))
		default:
			_, _ = w.Write([]byte(ewsFindItemEnvelope(`<t:Message><t:ItemId Id="ews-in"/><t:Subject>收件箱</t:Subject><t:DateTimeReceived>2026-12-01T00:00:00Z</t:DateTimeReceived><t:IsRead>true</t:IsRead><t:From><t:Mailbox><t:Name>李</t:Name><t:EmailAddress>li@example.com</t:EmailAddress></t:Mailbox></t:From></t:Message>`)))
		}
	}))
	defer server.Close()

	client := newEWSClient(server.Client().Transport)
	hits, err := client.SearchMessages(context.Background(), "acc-ews", server.URL, EWSAuthBasic, "me@example.com", "secret", "li@example.com", 10, []EWSSearchFolder{
		{DistinguishedID: "inbox", FolderID: "fld-inbox", Traversal: "Shallow"},
		{DistinguishedID: "sentitems", FolderID: "", Traversal: "Shallow"},
		{DistinguishedID: "archive", FolderID: "", Traversal: "Shallow", Optional: true},
	})
	if err != nil {
		t.Fatalf("检索失败：%v", err)
	}
	byRemote := map[string]MessageSummary{}
	for _, hit := range hits {
		byRemote[hit.RemoteID] = hit
	}
	sent, ok := byRemote["ews-sent"]
	if !ok {
		t.Fatalf("应返回已发送命中，实际 %+v", hits)
	}
	if sent.FolderID == "fld-inbox" {
		t.Fatalf("已发送 FolderID 为空时，命中不应写成收件箱，实际 %q", sent.FolderID)
	}
	if sent.FolderID != "" {
		t.Fatalf("已发送没有本地 id 时应留空，实际 %q", sent.FolderID)
	}
	archive, ok := byRemote["ews-archive"]
	if !ok || archive.FolderID == "fld-inbox" || archive.FolderID != "" {
		t.Fatalf("归档没有本地 id 时也不应借用收件箱，实际 %+v", archive)
	}
	if byRemote["ews-in"].FolderID != "fld-inbox" {
		t.Fatalf("收件箱命中应保留自己的文件夹 id，实际 %+v", byRemote["ews-in"])
	}
}

func TestEWSSearchUpsertKeepsExistingRecipientEmails(t *testing.T) {
	const remoteID = "ews-search-keep"
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body := string(raw)
		w.Header().Set("Content-Type", "text/xml; charset=utf-8")
		if !strings.Contains(body, "<m:FindItem") {
			http.NotFound(w, r)
			return
		}
		if strings.Contains(body, `Id="sentitems"`) || strings.Contains(body, `Id="archive"`) {
			_, _ = w.Write([]byte(ewsFindItemEnvelope("")))
			return
		}
		_, _ = w.Write([]byte(ewsFindItemEnvelope(`<t:Message><t:ItemId Id="` + remoteID + `"/><t:Subject>搜索后的主题</t:Subject><t:DateTimeReceived>2026-12-04T00:00:00Z</t:DateTimeReceived><t:IsRead>true</t:IsRead><t:DisplayTo>赵强</t:DisplayTo><t:From><t:Mailbox><t:Name>李</t:Name><t:EmailAddress>li@example.com</t:EmailAddress></t:Mailbox></t:From></t:Message>`)))
	}))
	defer server.Close()

	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	defer store.Close()

	acc := Account{
		ID:       "acc-search",
		Label:    "公司 EWS",
		Email:    "me@example.com",
		Provider: ProviderExchangeEWS,
		Endpoint: server.URL,
		AuthMode: string(EWSAuthBasic),
		Username: "me@example.com",
	}
	if err := store.UpsertAccount(acc); err != nil {
		t.Fatalf("写入账号失败：%v", err)
	}
	creds := newCredentialStoreWithBackend(newMemorySecretBackend())
	if err := creds.SaveAccountSecret(acc.ID, AccountSecret{AuthMode: "basic", Username: "me@example.com", Password: "secret"}); err != nil {
		t.Fatalf("写入凭据失败：%v", err)
	}
	inbox := Folder{ID: "fld-inbox", AccountID: acc.ID, RemoteID: "inbox", DisplayName: "收件箱", FolderType: "inbox"}
	if err := store.UpsertFolders([]Folder{inbox}); err != nil {
		t.Fatalf("写入文件夹失败：%v", err)
	}
	msg := MessageSummary{
		ID:          messageLocalID(acc.ID, remoteID),
		AccountID:   acc.ID,
		FolderID:    inbox.ID,
		RemoteID:    remoteID,
		Subject:     "旧主题",
		SenderName:  "李",
		SenderEmail: "li@example.com",
		To:          []EmailAddress{{Name: "赵强", Email: "zhaoqiang@example.com"}},
		Cc:          []EmailAddress{{Name: "张三", Email: "zhangsan@example.com"}},
		ReceivedAt:  1_700_000_000_000,
		Source:      "local",
	}
	if err := store.UpsertMessageSummaries([]MessageSummary{msg}); err != nil {
		t.Fatalf("写入已有收件人失败：%v", err)
	}

	svc := &MailService{
		store:     store,
		creds:     creds,
		ewsClient: newEWSClient(server.Client().Transport),
	}
	if _, err := svc.SearchMessages(context.Background(), SearchRequest{
		AccountID:     acc.ID,
		Query:         "li@example.com",
		IncludeRemote: true,
		Limit:         10,
	}); err != nil {
		t.Fatalf("搜索入库失败：%v", err)
	}
	kept, err := store.GetMessageSummary(msg.ID)
	if err != nil {
		t.Fatalf("读取摘要失败：%v", err)
	}
	if kept.Subject != "搜索后的主题" {
		t.Fatalf("搜索结果应更新同一封邮件，实际主题 %q", kept.Subject)
	}
	if len(kept.To) != 1 || kept.To[0].Email != "zhaoqiang@example.com" || kept.To[0].Name != "赵强" {
		t.Fatalf("只有显示名、没有 @ 的搜索结果不应清掉已有收件人邮箱，实际 To=%+v", kept.To)
	}
	if len(kept.Cc) != 1 || kept.Cc[0].Email != "zhangsan@example.com" {
		t.Fatalf("搜索结果没有抄送邮箱时不应清掉已有抄送，实际 Cc=%+v", kept.Cc)
	}
}

func TestEWSSearchSentWithoutLocalFolderOpensDetail(t *testing.T) {
	const remoteID = "ews-sent-history"
	const bodyText = "已发送历史正文"
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body := string(raw)
		w.Header().Set("Content-Type", "text/xml; charset=utf-8")
		switch {
		case strings.Contains(body, "<m:GetItem"):
			_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><GetItemResponse><ResponseMessages><GetItemResponseMessage ResponseClass="Success"><Items><Message><Subject>历史已发送</Subject><DateTimeReceived>2026-12-02T00:00:00Z</DateTimeReceived><From><Mailbox><Name>我</Name><EmailAddress>me@example.com</EmailAddress></Mailbox></From><Body BodyType="Text">` + bodyText + `</Body></Message></Items></GetItemResponseMessage></ResponseMessages></GetItemResponse></s:Body></s:Envelope>`))
		case strings.Contains(body, `Id="sentitems"`):
			_, _ = w.Write([]byte(ewsFindItemEnvelope(`<t:Message><t:ItemId Id="` + remoteID + `"/><t:Subject>历史已发送</t:Subject><t:DateTimeReceived>2026-12-02T00:00:00Z</t:DateTimeReceived><t:IsRead>true</t:IsRead><t:From><t:Mailbox><t:Name>我</t:Name><t:EmailAddress>me@example.com</t:EmailAddress></t:Mailbox></t:From></t:Message>`)))
		default:
			_, _ = w.Write([]byte(ewsFindItemEnvelope("")))
		}
	}))
	defer server.Close()

	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	defer store.Close()

	acc := Account{
		ID:       "acc-sent-open",
		Label:    "公司 EWS",
		Email:    "me@example.com",
		Provider: ProviderExchangeEWS,
		Endpoint: server.URL,
		AuthMode: string(EWSAuthBasic),
		Username: "me@example.com",
	}
	if err := store.UpsertAccount(acc); err != nil {
		t.Fatalf("写入账号失败：%v", err)
	}
	creds := newCredentialStoreWithBackend(newMemorySecretBackend())
	if err := creds.SaveAccountSecret(acc.ID, AccountSecret{AuthMode: "basic", Username: "me@example.com", Password: "secret"}); err != nil {
		t.Fatalf("写入凭据失败：%v", err)
	}
	inbox := Folder{ID: "fld-inbox", AccountID: acc.ID, RemoteID: "inbox", DisplayName: "收件箱", FolderType: "inbox"}
	if err := store.UpsertFolders([]Folder{inbox}); err != nil {
		t.Fatalf("写入文件夹失败：%v", err)
	}

	svc := &MailService{
		store:     store,
		creds:     creds,
		ewsClient: newEWSClient(server.Client().Transport),
	}
	result, err := svc.SearchMessages(context.Background(), SearchRequest{
		AccountID:     acc.ID,
		Query:         "me@example.com",
		IncludeRemote: true,
		Limit:         10,
	})
	if err != nil {
		t.Fatalf("搜索失败：%v", err)
	}
	if result.RemoteError != "" {
		t.Fatalf("远端检索失败：%s", result.RemoteError)
	}
	var hit MessageSummary
	for _, item := range result.RemoteMatches {
		if item.RemoteID == remoteID {
			hit = item
			break
		}
	}
	if hit.ID == "" {
		t.Fatalf("应返回已发送命中，实际 %+v", result.RemoteMatches)
	}
	if hit.FolderID == "" || hit.FolderID == inbox.ID {
		t.Fatalf("已发送命中不应落在空文件夹或收件箱，实际 %q", hit.FolderID)
	}

	detail, err := svc.GetMessageDetail(context.Background(), hit.ID)
	if err != nil {
		t.Fatalf("打开检索命中失败：%v", err)
	}
	if !strings.Contains(detail.BodyText, bodyText) {
		t.Fatalf("应读到已发送正文，实际 %q", detail.BodyText)
	}
	if detail.FolderID == "" || detail.FolderID == inbox.ID {
		t.Fatalf("打开后的文件夹不应是收件箱，实际 %q", detail.FolderID)
	}
	folder, err := store.GetFolder(detail.FolderID)
	if err != nil {
		t.Fatalf("读取文件夹失败：%v", err)
	}
	if folder.FolderType != "sent" || folder.FolderType == "inbox" {
		t.Fatalf("应建立或复用已发送文件夹，实际 %+v", folder)
	}

	stored, err := store.GetMessageSummary(hit.ID)
	if err != nil {
		t.Fatalf("读取摘要失败：%v", err)
	}
	if stored.FolderID != folder.ID || stored.FolderID == inbox.ID {
		t.Fatalf("入库文件夹不正确，实际 %q", stored.FolderID)
	}
}

func TestEWSSearchUpsertKeepsExistingNonInboxFolder(t *testing.T) {
	const remoteID = "ews-kept-folder"
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body := string(raw)
		w.Header().Set("Content-Type", "text/xml; charset=utf-8")
		if strings.Contains(body, `Id="sentitems"`) || strings.Contains(body, `Id="archive"`) {
			_, _ = w.Write([]byte(ewsFindItemEnvelope("")))
			return
		}
		_, _ = w.Write([]byte(ewsFindItemEnvelope(`<t:Message><t:ItemId Id="` + remoteID + `"/><t:Subject>搜索后的主题</t:Subject><t:DateTimeReceived>2026-12-04T00:00:00Z</t:DateTimeReceived><t:IsRead>true</t:IsRead><t:DisplayTo>赵强</t:DisplayTo><t:From><t:Mailbox><t:Name>李</t:Name><t:EmailAddress>li@example.com</t:EmailAddress></t:Mailbox></t:From></t:Message>`)))
	}))
	defer server.Close()

	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	defer store.Close()

	acc := Account{
		ID:       "acc-keep-folder",
		Label:    "公司 EWS",
		Email:    "me@example.com",
		Provider: ProviderExchangeEWS,
		Endpoint: server.URL,
		AuthMode: string(EWSAuthBasic),
		Username: "me@example.com",
	}
	if err := store.UpsertAccount(acc); err != nil {
		t.Fatalf("写入账号失败：%v", err)
	}
	creds := newCredentialStoreWithBackend(newMemorySecretBackend())
	if err := creds.SaveAccountSecret(acc.ID, AccountSecret{AuthMode: "basic", Username: "me@example.com", Password: "secret"}); err != nil {
		t.Fatalf("写入凭据失败：%v", err)
	}
	inbox := Folder{ID: "fld-inbox", AccountID: acc.ID, RemoteID: "inbox", DisplayName: "收件箱", FolderType: "inbox"}
	project := Folder{ID: "fld-project", AccountID: acc.ID, RemoteID: "project", DisplayName: "项目", FolderType: "custom"}
	if err := store.UpsertFolders([]Folder{inbox, project}); err != nil {
		t.Fatalf("写入文件夹失败：%v", err)
	}
	msg := MessageSummary{
		ID:          messageLocalID(acc.ID, remoteID),
		AccountID:   acc.ID,
		FolderID:    project.ID,
		RemoteID:    remoteID,
		Subject:     "旧主题",
		SenderName:  "李",
		SenderEmail: "li@example.com",
		To:          []EmailAddress{{Name: "赵强", Email: "zhaoqiang@example.com"}},
		Cc:          []EmailAddress{{Name: "张三", Email: "zhangsan@example.com"}},
		ReceivedAt:  1_700_000_000_000,
		Source:      "local",
	}
	if err := store.UpsertMessageSummaries([]MessageSummary{msg}); err != nil {
		t.Fatalf("写入已有邮件失败：%v", err)
	}

	svc := &MailService{
		store:     store,
		creds:     creds,
		ewsClient: newEWSClient(server.Client().Transport),
	}
	if _, err := svc.SearchMessages(context.Background(), SearchRequest{
		AccountID:     acc.ID,
		Query:         "li@example.com",
		IncludeRemote: true,
		Limit:         10,
	}); err != nil {
		t.Fatalf("搜索入库失败：%v", err)
	}
	kept, err := store.GetMessageSummary(msg.ID)
	if err != nil {
		t.Fatalf("读取摘要失败：%v", err)
	}
	if kept.FolderID != project.ID || kept.FolderID == "" || kept.FolderID == inbox.ID {
		t.Fatalf("搜索入库不应把已有文件夹改成空或收件箱，实际 %q", kept.FolderID)
	}
	if len(kept.To) != 1 || kept.To[0].Email != "zhaoqiang@example.com" {
		t.Fatalf("没有 @ 的搜索结果不应清掉已有收件人邮箱，实际 To=%+v", kept.To)
	}

	cleared := kept
	cleared.FolderID = ""
	cleared.Subject = "空文件夹更新"
	if err := store.UpsertMessageSummaries([]MessageSummary{cleared}); err != nil {
		t.Fatalf("空文件夹更新失败：%v", err)
	}
	after, err := store.GetMessageSummary(msg.ID)
	if err != nil {
		t.Fatalf("读取摘要失败：%v", err)
	}
	if after.FolderID != project.ID {
		t.Fatalf("空 folder_id 不应覆盖已有文件夹，实际 %q", after.FolderID)
	}
}

func TestEnsureEWSSearchFolderReusesTypeWithoutInbox(t *testing.T) {
	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	defer store.Close()

	acc := Account{ID: "acc-folder-resolve", Label: "公司 EWS", Email: "me@example.com", Provider: ProviderExchangeEWS}
	if err := store.UpsertAccount(acc); err != nil {
		t.Fatalf("写入账号失败：%v", err)
	}
	inbox := Folder{ID: "fld-inbox", AccountID: acc.ID, RemoteID: "inbox", DisplayName: "收件箱", FolderType: "inbox"}
	sent := Folder{ID: "fld-sent", AccountID: acc.ID, RemoteID: "sent", DisplayName: "已发送", FolderType: "sent"}
	if err := store.UpsertFolders([]Folder{inbox, sent}); err != nil {
		t.Fatalf("写入文件夹失败：%v", err)
	}
	folders := []Folder{inbox, sent}
	if got := ensureEWSSearchFolder(store, acc, &folders, "sentitems", inbox.ID); got != sent.ID {
		t.Fatalf("已有已发送文件夹时应复用，实际 %q", got)
	}
	if got := ensureEWSSearchFolder(store, acc, &folders, "inbox", inbox.ID); got != "" {
		t.Fatalf("不应把收件箱范围再解析成新文件夹，实际 %q", got)
	}

	onlyInbox := []Folder{inbox}
	onlyStore, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	defer onlyStore.Close()
	if err := onlyStore.UpsertAccount(acc); err != nil {
		t.Fatalf("写入账号失败：%v", err)
	}
	if err := onlyStore.UpsertFolders([]Folder{inbox}); err != nil {
		t.Fatalf("写入收件箱失败：%v", err)
	}
	created := ensureEWSSearchFolder(onlyStore, acc, &onlyInbox, "archive", inbox.ID)
	if created == "" || created == inbox.ID {
		t.Fatalf("没有归档夹时应建立非收件箱文件夹，实际 %q", created)
	}
	folder, err := onlyStore.GetFolder(created)
	if err != nil {
		t.Fatalf("读取新建文件夹失败：%v", err)
	}
	if folder.FolderType != "archive" || folder.FolderType == "inbox" {
		t.Fatalf("新建文件夹类型应为归档，实际 %+v", folder)
	}
}
