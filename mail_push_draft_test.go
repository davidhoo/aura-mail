package main

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestEASPingPushAndHeartbeatNegotiation(t *testing.T) {
	var pingCalls int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cmd := r.URL.Query().Get("Cmd")
		rawReq, _ := io.ReadAll(r.Body)
		reqTree, err := wbxmlDecode(rawReq)
		if err != nil {
			t.Fatalf("解码 EAS %s 请求失败：%v", cmd, err)
		}
		w.Header().Set("Content-Type", "application/vnd.ms-sync.wbxml")
		if cmd == "Ping" {
			call := atomic.AddInt32(&pingCalls, 1)
			if call == 1 {
				// 首次模拟服务器要求调整心跳区间（Status=5）
				resp := wbElem(cpPing, "Ping",
					wbText(cpPing, "Status", "5"),
					wbText(cpPing, "HeartbeatInterval", "300"),
				)
				out, _ := wbxmlEncode(resp)
				_, _ = w.Write(out)
				return
			}
			// 第二次校验已采纳 300s 心跳，并返回 Status=2 告知收件箱有新邮件
			if reqTree.childText("HeartbeatInterval") != "300" {
				t.Fatalf("期望第二次 Ping 采纳服务器协商心跳 300s，实际：%q", reqTree.childText("HeartbeatInterval"))
			}
			resp := wbElem(cpPing, "Ping",
				wbText(cpPing, "Status", "2"),
				wbElem(cpPing, "Folders",
					wbText(cpPing, "Folder", "17"),
				),
			)
			out, _ := wbxmlEncode(resp)
			_, _ = w.Write(out)
			return
		}
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer server.Close()

	eas := newEASClient(server.Client())
	r1, err := eas.Ping(context.Background(), server.URL, "u", "p", "DEV1", "14.1", "111", []string{"17"}, 480, nil)
	if err != nil || r1.Status != "5" || r1.HeartbeatInterval != 300 {
		t.Fatalf("期望首次 Ping 返回 Status=5 与 HeartbeatInterval=300，实际：%+v err=%v", r1, err)
	}
	r2, err := eas.Ping(context.Background(), server.URL, "u", "p", "DEV1", "14.1", "111", []string{"17"}, r1.HeartbeatInterval, nil)
	if err != nil || r2.Status != "2" || len(r2.ChangedFolderIDs) != 1 || r2.ChangedFolderIDs[0] != "17" {
		t.Fatalf("期望第二次 Ping 返回 Status=2 与变更目录 17，实际：%+v err=%v", r2, err)
	}
}

func TestOpenServerDraftAndContinueEditing(t *testing.T) {
	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开测试数据库失败：%v", err)
	}
	defer store.Close()

	acc := Account{
		ID:       "acc-draft",
		Label:    "公司 Exchange",
		Email:    "me@example.com",
		Provider: ProviderExchangeEWS,
		Endpoint: "https://mail.corp.internal/EWS/Exchange.asmx",
		AuthMode: "basic",
	}
	_ = store.UpsertAccount(acc)
	draftsFolder := Folder{
		ID:          folderLocalID(acc.ID, "drafts-remote"),
		AccountID:   acc.ID,
		RemoteID:    "drafts-remote",
		DisplayName: "草稿",
		FolderType:  "drafts",
	}
	_ = store.UpsertFolders([]Folder{draftsFolder})

	srvDraft := MessageSummary{
		ID:          messageLocalID(acc.ID, "ews-draft-99"),
		AccountID:   acc.ID,
		FolderID:    draftsFolder.ID,
		RemoteID:    "ews-draft-99",
		Subject:     "季度规划初稿",
		SenderName:  "我",
		SenderEmail: "me@example.com",
		To:          []EmailAddress{{Name: "老板", Email: "boss@example.com"}},
		BodyPreview: "这是在公司电脑写了一半的草稿正文",
		ReceivedAt:  time.Now().UnixMilli(),
		BodyCached:  true,
	}
	_ = store.UpsertMessageSummaries([]MessageSummary{srvDraft})
	_ = store.SaveCachedBody(srvDraft.ID, "text", "", "这是在公司电脑写了一半的草稿正文", 200)

	svc := &MailService{
		store: store,
		creds: newCredentialStoreWithBackend(newMemorySecretBackend()),
	}

	listed, err := svc.ListServerDrafts(acc.ID)
	if err != nil || len(listed) != 1 || listed[0].RemoteID != "ews-draft-99" {
		t.Fatalf("期望列出 1 封服务器草稿，实际：%+v err=%v", listed, err)
	}

	opened, err := svc.OpenServerDraft(context.Background(), srvDraft.ID)
	if err != nil {
		t.Fatalf("打开服务器草稿续写失败：%v", err)
	}
	if opened.RemoteID != "ews-draft-99" || !opened.SyncedToServer || !strings.Contains(opened.To, "boss@example.com") || opened.Body != "这是在公司电脑写了一半的草稿正文" {
		t.Fatalf("打开的服务器草稿内容不符合预期：%+v", opened)
	}

	// 再次打开同一远端草稿应复用同一本地 ID 而不产生重复记录
	opened2, err := svc.OpenServerDraft(context.Background(), srvDraft.ID)
	if err != nil || opened2.ID != opened.ID {
		t.Fatalf("重复打开同一远端草稿应复用 ID，first=%s second=%s err=%v", opened.ID, opened2.ID, err)
	}
}

func TestDualTransportDoesNotExtendFallbackTTLAndMatchesEASAttachmentID(t *testing.T) {
	if !isLikelyEASAttachmentID("17:8:0") || !isLikelyEASAttachmentID("17%3A8%3A0") {
		t.Fatalf("期望识别标准与 URL 编码格式的 EAS FileReference")
	}
	if isLikelyEASAttachmentID("AAMkAGVmMDEzMTM4LTZmYWUtNDdkNC1hMDZiLTU1OGY5OTZhYmY4OA==") {
		t.Fatalf("不应把 EWS Base64 AttachmentId 误判为 EAS FileReference")
	}

	svc := &MailService{}
	acc := Account{
		ID:                  "acc-dual-ttl",
		Provider:            ProviderExchangeEWS,
		Endpoint:            "https://mail.corp.internal/EWS/Exchange.asmx",
		EASFallbackEndpoint: "https://eas.example.com/Microsoft-Server-ActiveSync",
	}
	// 预设一个仅剩 40ms 的 EAS 熔断窗口
	svc.markTransportActive(acc.ID, "eas", 40*time.Millisecond)
	ewsCalled := false
	// 在窗口内走 EAS 成功不应延长到期时间
	viaEAS, err := svc.runEWSDual(context.Background(), acc,
		func(ctx context.Context) error { ewsCalled = true; return nil },
		func(ctx context.Context) error { return nil },
	)
	if err != nil || !viaEAS || ewsCalled {
		t.Fatalf("熔断窗口内应走 EAS，viaEAS=%v ewsCalled=%v err=%v", viaEAS, ewsCalled, err)
	}

	// 等待 60ms 窗口自然到期后，应自动探测并切回内网 EWS
	time.Sleep(60 * time.Millisecond)
	viaEAS2, err := svc.runEWSDual(context.Background(), acc,
		func(ctx context.Context) error { ewsCalled = true; return nil },
		func(ctx context.Context) error { return nil },
	)
	if err != nil || viaEAS2 || !ewsCalled {
		t.Fatalf("熔断到期后应自动探测并切回内网 EWS，viaEAS=%v ewsCalled=%v err=%v", viaEAS2, ewsCalled, err)
	}
}

func TestDualTransportWriteDoesNotRetryOnTimeout(t *testing.T) {
	svc := &MailService{}
	acc := Account{
		ID:                  "acc-dual-write",
		Provider:            ProviderExchangeEWS,
		Endpoint:            "https://mail.corp.internal/EWS/Exchange.asmx",
		EASFallbackEndpoint: "https://eas.example.com/Microsoft-Server-ActiveSync",
	}
	// 模拟服务端已受理但回执超时：EWS 写操作用尽上下文超时，返回 DeadlineExceeded
	ewsCalls := 0
	easCalls := 0
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	viaEAS, err := svc.runEWSDualWrite(ctx, acc,
		func(c context.Context) error {
			ewsCalls++
			<-c.Done()
			return c.Err()
		},
		func(c context.Context) error {
			easCalls++
			return nil
		},
	)
	if ewsCalls != 1 || easCalls != 0 {
		t.Fatalf("超时后不应再切换 EAS 重试，ewsCalls=%d easCalls=%d", ewsCalls, easCalls)
	}
	if err == nil {
		t.Fatalf("投递结果未知应返回错误，而不是当作成功")
	}
	if viaEAS {
		t.Fatalf("未切换 EAS 时 viaEAS 应为 false")
	}

	// 连接被拒（明确不可达）时仍可安全熔断切换 EAS
	svc2 := &MailService{}
	ewsCalls, easCalls = 0, 0
	viaEAS, err = svc2.runEWSDualWrite(context.Background(), acc,
		func(c context.Context) error {
			ewsCalls++
			return &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}
		},
		func(c context.Context) error {
			easCalls++
			return nil
		},
	)
	if err != nil || !viaEAS || ewsCalls != 1 || easCalls != 1 {
		t.Fatalf("连接被拒时应熔断切 EAS，viaEAS=%v ewsCalls=%d easCalls=%d err=%v", viaEAS, ewsCalls, easCalls, err)
	}
}

func TestInboxUnreadCountAndDockBadgeFormat(t *testing.T) {
	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	defer store.Close()

	_ = store.UpsertAccount(Account{ID: "acc-active", Provider: ProviderExchangeEWS, Email: "a@corp.internal", Label: "活跃", Paused: false})
	_ = store.UpsertAccount(Account{ID: "acc-paused", Provider: ProviderExchangeEWS, Email: "b@corp.internal", Label: "暂停", Paused: true})
	_ = store.UpsertFolders([]Folder{
		{ID: "fld-1", AccountID: "acc-active", RemoteID: "r1", DisplayName: "收件箱", FolderType: "inbox", UnreadCount: 7},
		{ID: "fld-2", AccountID: "acc-active", RemoteID: "r2", DisplayName: "已发送", FolderType: "sent", UnreadCount: 5},
		{ID: "fld-3", AccountID: "acc-paused", RemoteID: "r3", DisplayName: "收件箱", FolderType: "inbox", UnreadCount: 12},
	})

	if got := store.GetInboxUnreadCount(); got != 7 {
		t.Fatalf("期望仅汇总活跃账号收件箱未读数 7，实际 %d", got)
	}
	if formatDockBadgeLabel(0) != "" || formatDockBadgeLabel(7) != "7" || formatDockBadgeLabel(1200) != "999+" {
		t.Fatalf("Dock Badge 格式化异常：%q / %q / %q", formatDockBadgeLabel(0), formatDockBadgeLabel(7), formatDockBadgeLabel(1200))
	}
}

func TestOpenServerDraftPreservesBccAndAttachments(t *testing.T) {
	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开测试数据库失败：%v", err)
	}
	defer store.Close()

	acc := Account{
		ID:       "acc-graph-draft",
		Label:    "公司 Outlook",
		Email:    "me@example.com",
		Provider: ProviderExchangeGraph,
	}
	_ = store.UpsertAccount(acc)
	draftsFolder := Folder{
		ID:          folderLocalID(acc.ID, "graph-drafts"),
		AccountID:   acc.ID,
		RemoteID:    "graph-drafts",
		DisplayName: "草稿",
		FolderType:  "drafts",
	}
	_ = store.UpsertFolders([]Folder{draftsFolder})

	srvDraft := MessageSummary{
		ID:          messageLocalID(acc.ID, "graph-draft-1"),
		AccountID:   acc.ID,
		FolderID:    draftsFolder.ID,
		RemoteID:    "graph-draft-1",
		Subject:     "方案评审初稿",
		SenderName:  "我",
		SenderEmail: "me@example.com",
		To:          []EmailAddress{{Name: "同事", Email: "boss@example.com"}},
		BodyPreview: "正文",
		ReceivedAt:  time.Now().UnixMilli(),
		BodyCached:  true,
	}
	_ = store.UpsertMessageSummaries([]MessageSummary{srvDraft})
	_ = store.SaveCachedBodyWithBcc(srvDraft.ID, "text", "", "续写中的正文", []EmailAddress{{Name: "密送人", Email: "audit@corp.internal"}}, 200)
	att := AttachmentMeta{
		ID:          "att-1",
		MessageID:   srvDraft.ID,
		RemoteID:    "remote-att-1",
		Name:        "方案.pdf",
		ContentType: "application/pdf",
		SizeBytes:   1024,
	}
	_ = store.UpsertAttachments(srvDraft.ID, []AttachmentMeta{att})

	svc := &MailService{
		store: store,
		creds: newCredentialStoreWithBackend(newMemorySecretBackend()),
	}

	opened, err := svc.OpenServerDraft(context.Background(), srvDraft.ID)
	if err != nil {
		t.Fatalf("打开服务器草稿失败：%v", err)
	}
	if !strings.Contains(opened.Bcc, "audit@corp.internal") {
		t.Fatalf("续写服务器草稿应保留密送人，实际 Bcc=%q", opened.Bcc)
	}
	if len(opened.Attachments) != 1 || opened.Attachments[0].Name != "方案.pdf" || opened.Attachments[0].RemoteID != "remote-att-1" {
		t.Fatalf("续写服务器草稿应保留附件引用，实际：%+v", opened.Attachments)
	}

	// 保存后重新读取应保留附件引用（验证 attachments_json 持久化）
	reloaded, err := store.GetLocalDraft(opened.ID)
	if err != nil {
		t.Fatalf("重新读取草稿失败：%v", err)
	}
	if len(reloaded.Attachments) != 1 || reloaded.Bcc != opened.Bcc {
		t.Fatalf("草稿重新读取后附件/密送丢失：%+v", reloaded)
	}
}

func TestGraphFetchMessageBodyParsesBcc(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "/attachments") {
			_, _ = w.Write([]byte(`{"value":[]}`))
			return
		}
		_, _ = w.Write([]byte(`{
			"id":"graph-draft-1",
			"body":{"contentType":"text","content":"正文"},
			"hasAttachments":false,
			"toRecipients":[{"emailAddress":{"name":"同事","address":"boss@example.com"}}],
			"ccRecipients":[],
			"bccRecipients":[{"emailAddress":{"name":"密送人","address":"audit@corp.internal"}}],
			"internetMessageHeaders":[]
		}`))
	}))
	defer srv.Close()

	client := newGraphClient(srv.Client())
	res, err := client.FetchMessageBody(context.Background(), srv.URL, "msg-1", "graph-draft-1", "token")
	if err != nil {
		t.Fatalf("拉取 Graph 正文失败：%v", err)
	}
	if len(res.Bcc) != 1 || res.Bcc[0].Email != "audit@corp.internal" {
		t.Fatalf("Graph FetchMessageBody 应解析 bccRecipients，实际：%+v", res.Bcc)
	}
}

func TestArchivedUnreadDoesNotDoubleDecrement(t *testing.T) {
	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开测试数据库失败：%v", err)
	}
	defer store.Close()

	acc := Account{ID: "acc-unread", Provider: ProviderExchangeEWS, Email: "a@corp.internal", Label: "未读测试"}
	_ = store.UpsertAccount(acc)
	folder := Folder{ID: "fld-inbox", AccountID: acc.ID, RemoteID: "inbox-r", DisplayName: "收件箱", FolderType: "inbox", UnreadCount: 2}
	_ = store.UpsertFolders([]Folder{folder})
	_ = store.UpsertMessageSummaries([]MessageSummary{
		{ID: "m1", AccountID: acc.ID, FolderID: folder.ID, RemoteID: "r1", Subject: "邮件1", ReceivedAt: 2, IsRead: false},
		{ID: "m2", AccountID: acc.ID, FolderID: folder.ID, RemoteID: "r2", Subject: "邮件2", ReceivedAt: 1, IsRead: false},
	})

	svc := &MailService{store: store, creds: newCredentialStoreWithBackend(newMemorySecretBackend())}
	if got := store.GetInboxUnreadCount(); got != 2 {
		t.Fatalf("初始未读数应为 2，实际 %d", got)
	}
	// 归档一封未读邮件 → 未读数 1
	if err := svc.SetLocalArchived("m1", true); err != nil {
		t.Fatalf("归档失败：%v", err)
	}
	if got := store.GetInboxUnreadCount(); got != 1 {
		t.Fatalf("归档一封未读邮件后未读数应为 1，实际 %d", got)
	}
	// 打开已归档的未读邮件（标记已读）→ 不应再扣减，仍为 1
	_ = store.MarkLocalRead("m1", false) // 确保其仍为未读
	if err := svc.SetMessageRead(context.Background(), "m1", true); err != nil {
		// 离线环境无账号凭据，可能返回同步错误，但其本地未读调整应已发生
	}
	if got := store.GetInboxUnreadCount(); got != 1 {
		t.Fatalf("打开已归档未读邮件不应重复扣减未读数，实际 %d", got)
	}
}

// TestResolveDraftAttachmentFailsLoudly 验证草稿附件拉取失败时返回错误而非静默丢附件。
func TestResolveDraftAttachmentFailsLoudly(t *testing.T) {
	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开测试数据库失败：%v", err)
	}
	defer store.Close()

	svc := &MailService{store: store, creds: newCredentialStoreWithBackend(newMemorySecretBackend())}

	// 场景 A：草稿附件引用缺少可用的远程/消息信息 → 显式报错
	d1, err := store.SaveDraft(LocalDraft{
		AccountID: "acc-x",
		To:        "boss@example.com",
		Subject:   "带附件草稿",
		Body:      "正文",
		Attachments: []DraftAttachmentRef{
			{Name: "合同.pdf", MessageID: "", RemoteID: ""},
		},
	})
	if err != nil {
		t.Fatalf("保存草稿失败：%v", err)
	}
	if _, err := svc.resolveDraftAttachmentPayloads(context.Background(), store, d1.ID, nil); err == nil {
		t.Fatalf("草稿附件信息缺失时应返回错误中止发送，而不是静默丢附件")
	}

	// 场景 B：草稿附件记录存在但本地附件记录找不到 → 显式报错
	d2, err := store.SaveDraft(LocalDraft{
		AccountID: "acc-x",
		To:        "boss@example.com",
		Subject:   "带附件草稿2",
		Body:      "正文",
		Attachments: []DraftAttachmentRef{
			{Name: "合同.pdf", MessageID: "msg-missing", RemoteID: "remote-att-missing"},
		},
	})
	if err != nil {
		t.Fatalf("保存草稿失败：%v", err)
	}
	if _, err := svc.resolveDraftAttachmentPayloads(context.Background(), store, d2.ID, nil); err == nil {
		t.Fatalf("本地找不到草稿附件记录时应返回错误中止发送，而不是静默丢附件")
	}
}
