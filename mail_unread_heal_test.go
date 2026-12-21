package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// TestHealFolderUnreadCountIfComplete 验证本地未读计数自愈的判定规则：
// 1) 本地已覆盖完整文件夹时按本地实际未读修正 folders.unread_count（不改 total_count）；
// 2) 本地只同步了窗口子集（本地邮件数 < folders.total_count）时绝不修改，避免把服务器未读数改小；
// 3) 本地已归档邮件与零散远端搜索缓存不影响有效未读口径。
func TestHealFolderUnreadCountIfComplete(t *testing.T) {
	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	defer store.Close()

	acc := Account{ID: "acc-heal", Label: "公司 Exchange", Email: "alex@example.com", Provider: ProviderExchangeEWS, Endpoint: "https://mail.example.com/EWS/Exchange.asmx"}
	if err := store.UpsertAccount(acc); err != nil {
		t.Fatalf("写入账号失败：%v", err)
	}

	// 场景 1：旧库脏计数（文件夹 unread_count=2，本地 2 封均已读）→ 自愈为 0，total_count 保持 2
	complete := Folder{ID: "fld-complete", AccountID: acc.ID, RemoteID: "r-complete", DisplayName: "已对齐收件箱", FolderType: "inbox", UnreadCount: 2, TotalCount: 2}
	_ = store.UpsertFolders([]Folder{complete})
	_, _ = store.db.Exec(`UPDATE folders SET counts_source = 'window' WHERE id = ?`, complete.ID)
	_ = store.UpsertMessageSummaries([]MessageSummary{
		{ID: "m1", AccountID: acc.ID, FolderID: complete.ID, RemoteID: "r1", Subject: "邮件1", ReceivedAt: 2, IsRead: true},
		{ID: "m2", AccountID: acc.ID, FolderID: complete.ID, RemoteID: "r2", Subject: "邮件2", ReceivedAt: 1, IsRead: true},
	})
	if !store.HealFolderUnreadCountIfComplete(complete.ID) {
		t.Fatalf("本地已覆盖完整文件夹且存在漂移时应返回已修正")
	}
	f, err := store.GetFolder(complete.ID)
	if err != nil {
		t.Fatalf("读取文件夹失败：%v", err)
	}
	if f.UnreadCount != 0 || f.TotalCount != 2 {
		t.Fatalf("期望未读数自愈为 0 且 total_count 保持 2，实际 unread=%d total=%d", f.UnreadCount, f.TotalCount)
	}
	if store.HealFolderUnreadCountIfComplete(complete.ID) {
		t.Fatalf("已对齐的文件夹不应重复报告修正")
	}

	// 场景 2：本地只同步了窗口子集（total_count=58，本地仅 5 封/3 封未读，文件夹 unread_count=32）→ 跳过，绝不改小
	partial := Folder{ID: "fld-partial", AccountID: acc.ID, RemoteID: "r-partial", DisplayName: "窗口子集收件箱", FolderType: "inbox", UnreadCount: 32, TotalCount: 58}
	_ = store.UpsertFolders([]Folder{partial})
	_, _ = store.db.Exec(`UPDATE folders SET counts_source = 'window' WHERE id = ?`, partial.ID)
	msgs := make([]MessageSummary, 0, 5)
	for i := 0; i < 5; i++ {
		msgs = append(msgs, MessageSummary{
			ID:         messageLocalID(acc.ID, "partial-"+string(rune('a'+i))),
			AccountID:  acc.ID,
			FolderID:   partial.ID,
			RemoteID:   "partial-" + string(rune('a'+i)),
			Subject:    "窗口邮件",
			ReceivedAt: int64(100 + i),
			IsRead:     i >= 3, // 3 封未读 + 2 封已读
		})
	}
	_ = store.UpsertMessageSummaries(msgs)
	if store.HealFolderUnreadCountIfComplete(partial.ID) {
		t.Fatalf("本地仅为同步窗口子集时不应按本地未读修正")
	}
	f2, _ := store.GetFolder(partial.ID)
	if f2.UnreadCount != 32 {
		t.Fatalf("窗口子集文件夹未读数不应被改小，期望 32 实际 %d", f2.UnreadCount)
	}

	// 场景 3：本地已归档未读邮件不计入有效未读、零散远端搜索缓存不计入本地总数
	mixed := Folder{ID: "fld-mixed", AccountID: acc.ID, RemoteID: "r-mixed", DisplayName: "混合收件箱", FolderType: "inbox", UnreadCount: 5, TotalCount: 3}
	_ = store.UpsertFolders([]Folder{mixed})
	_, _ = store.db.Exec(`UPDATE folders SET counts_source = 'window' WHERE id = ?`, mixed.ID)
	_ = store.UpsertMessageSummaries([]MessageSummary{
		{ID: "mx1", AccountID: acc.ID, FolderID: mixed.ID, RemoteID: "mx1", Subject: "已读", ReceivedAt: 4, IsRead: true},
		{ID: "mx2", AccountID: acc.ID, FolderID: mixed.ID, RemoteID: "mx2", Subject: "已读", ReceivedAt: 3, IsRead: true},
		{ID: "mx3", AccountID: acc.ID, FolderID: mixed.ID, RemoteID: "mx3", Subject: "未读", ReceivedAt: 2, IsRead: false},
		{ID: "mx4", AccountID: acc.ID, FolderID: mixed.ID, RemoteID: "mx4", Subject: "已归档未读", ReceivedAt: 1, IsRead: false, LocalArchived: true},
		{ID: "mx5", AccountID: acc.ID, FolderID: mixed.ID, RemoteID: "mx5", Subject: "远端搜索缓存", ReceivedAt: 5, IsRead: false, Source: "remote-search"},
	})
	if !store.HealFolderUnreadCountIfComplete(mixed.ID) {
		t.Fatalf("本地实际邮件数覆盖 total_count 时应执行自愈（归档与远端搜索缓存按口径排除）")
	}
	f3, _ := store.GetFolder(mixed.ID)
	if f3.UnreadCount != 1 {
		t.Fatalf("期望按有效未读修正为 1（排除已归档与远端搜索缓存），实际 %d", f3.UnreadCount)
	}
	if f3.TotalCount != 3 {
		t.Fatalf("自愈不应修改 total_count，期望 3 实际 %d", f3.TotalCount)
	}

	if store.HealFolderUnreadCountIfComplete("not-exist-folder") {
		t.Fatalf("不存在的文件夹不应报告修正")
	}
}

// 来源未知的旧 EWS 未读数不能仅凭相同的邮件数量重算。
func TestStartupHealPreservesUnknownLegacyUnread(t *testing.T) {
	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	defer store.Close()

	ewsAcc := Account{
		ID: "acc-ews-heal", Label: "公司 Exchange", Email: "alex@example.com", DisplayName: "测试读者",
		Provider: ProviderExchangeEWS, Endpoint: "https://mail.example.com/EWS/Exchange.asmx",
		EASFallbackEndpoint: "https://eas.example.com/Microsoft-Server-ActiveSync", AuthMode: "basic",
	}
	graphAcc := Account{
		ID: "acc-graph-heal", Label: "私人 Outlook", Email: "graph-reader@example.test", DisplayName: "测试读者",
		Provider: ProviderExchangeGraph, Endpoint: "https://graph.microsoft.com/v1.0", AuthMode: "token",
	}
	// 暂停账号的脏值不应被触碰
	pausedAcc := Account{
		ID: "acc-ews-paused", Label: "已暂停 Exchange", Email: "paused@example.com",
		Provider: ProviderExchangeEWS, Endpoint: "https://mail.example.com/EWS/Exchange.asmx", Paused: true,
	}
	for _, a := range []Account{ewsAcc, graphAcc, pausedAcc} {
		if err := store.UpsertAccount(a); err != nil {
			t.Fatalf("写入账号失败：%v", err)
		}
	}

	ewsInbox := Folder{ID: "fld-ews-inbox", AccountID: ewsAcc.ID, RemoteID: "ews-inbox", DisplayName: "收件箱", FolderType: "inbox", UnreadCount: 2, TotalCount: 2}
	graphInbox := Folder{ID: "fld-graph-inbox", AccountID: graphAcc.ID, RemoteID: "graph-inbox", DisplayName: "收件箱", FolderType: "inbox", UnreadCount: 32, TotalCount: 58}
	pausedInbox := Folder{ID: "fld-paused-inbox", AccountID: pausedAcc.ID, RemoteID: "paused-inbox", DisplayName: "收件箱", FolderType: "inbox", UnreadCount: 9, TotalCount: 1}
	_ = store.UpsertFolders([]Folder{ewsInbox, graphInbox, pausedInbox})

	// EWS 双通道：本地 2 封已读（旧版重复累加残留 unread_count=2）
	_ = store.UpsertMessageSummaries([]MessageSummary{
		{ID: "e1", AccountID: ewsAcc.ID, FolderID: ewsInbox.ID, RemoteID: "ews-1", Subject: "已读邮件1", ReceivedAt: 2, IsRead: true},
		{ID: "e2", AccountID: ewsAcc.ID, FolderID: ewsInbox.ID, RemoteID: "ews-2", Subject: "已读邮件2", ReceivedAt: 1, IsRead: true},
	})
	// Graph：本地仅同步窗口子集（52/58），5 封已读样本 + 服务器未读 32 不得改小
	_ = store.UpsertMessageSummaries([]MessageSummary{
		{ID: "g1", AccountID: graphAcc.ID, FolderID: graphInbox.ID, RemoteID: "graph-1", Subject: "窗口邮件", ReceivedAt: 2, IsRead: true},
	})
	// 暂停账号：本地 1 封已读，脏值 9 保持不动
	_ = store.UpsertMessageSummaries([]MessageSummary{
		{ID: "p1", AccountID: pausedAcc.ID, FolderID: pausedInbox.ID, RemoteID: "paused-1", Subject: "已读邮件", ReceivedAt: 1, IsRead: true},
	})

	svc := &MailService{store: store, creds: newCredentialStoreWithBackend(newMemorySecretBackend())}
	svc.healStoredUnreadCountsOnStartup()

	if f, _ := store.GetFolder(ewsInbox.ID); f.UnreadCount != 2 || f.TotalCount != 2 {
		t.Fatalf("来源未知的 EWS 旧库须保留 unread=2（total 保持 2），实际 unread=%d total=%d", f.UnreadCount, f.TotalCount)
	}
	if f, _ := store.GetFolder(graphInbox.ID); f.UnreadCount != 32 || f.TotalCount != 58 {
		t.Fatalf("Graph 账号服务器未读（32）与窗口计数（58）不得被本地重算改小，实际 unread=%d total=%d", f.UnreadCount, f.TotalCount)
	}
	if f, _ := store.GetFolder(pausedInbox.ID); f.UnreadCount != 9 {
		t.Fatalf("暂停账号不应被启动自愈改动，实际 unread=%d", f.UnreadCount)
	}
	if got := store.GetInboxUnreadCount(); got != 34 {
		t.Fatalf("活跃账号收件箱未读总数应为 34（EWS 2 + Graph 32），实际 %d", got)
	}

	// 重复执行应保持幂等
	svc.healStoredUnreadCountsOnStartup()
	if f, _ := store.GetFolder(ewsInbox.ID); f.UnreadCount != 2 {
		t.Fatalf("重复自愈应保持幂等，实际 unread=%d", f.UnreadCount)
	}
}

// ewsFindItemEnvelope 包装 FindItem 响应，供同步路径回归测试复用。
func ewsFindItemEnvelope(items string) string {
	return `<?xml version="1.0" encoding="utf-8"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types"><s:Body><m:FindItemResponse><m:ResponseMessages><m:FindItemResponseMessage ResponseClass="Success"><m:RootFolder IncludesLastItemInRange="true"><t:Items>` + items + `</t:Items></m:RootFolder></m:FindItemResponseMessage></m:ResponseMessages></m:FindItemResponse></s:Body></s:Envelope>`
}

// newDualEWSFindItemFixture 构造双通道 EWS 账号 + 一个收件箱文件夹 + EWS FindItem 模拟服务（返回固定 IsRead 邮件）。
func newDualEWSFindItemFixture(t *testing.T, folderUnread, folderTotal int, localRead bool) (*MailService, *MailStore, Account, Folder) {
	t.Helper()
	received := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	ewsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if strings.Contains(string(raw), "<m:GetFolder") {
			unread := folderUnread
			if folderTotal == 1 && localRead {
				unread = 0
			}
			_, _ = io.WriteString(w, ewsUnreadFolderEnvelope("AAMkADcx-inbox", unread, folderTotal))
			return
		}
		if !strings.Contains(string(raw), "<m:FindItem") {
			http.NotFound(w, r)
			return
		}
		readXML := "true"
		if !localRead {
			readXML = "false"
		}
		items := `<t:Message><t:ItemId Id="AAMkADcx-ews-1"/><t:Subject>已读邮件</t:Subject><t:DateTimeReceived>` +
			received.Format(time.RFC3339Nano) +
			`</t:DateTimeReceived><t:HasAttachments>false</t:HasAttachments><t:IsRead>` + readXML +
			`</t:IsRead><t:From><t:Mailbox><t:Name>同事</t:Name><t:EmailAddress>colleague@example.com</t:EmailAddress></t:Mailbox></t:From></t:Message>`
		w.Header().Set("Content-Type", "text/xml; charset=utf-8")
		_, _ = w.Write([]byte(ewsFindItemEnvelope(items)))
	}))
	t.Cleanup(ewsSrv.Close)

	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	t.Cleanup(func() { store.Close() })

	acc := Account{
		ID: "acc-ews-heal-sync", Label: "公司 Exchange", Email: "alex@example.com", DisplayName: "测试读者",
		Provider: ProviderExchangeEWS, Endpoint: ewsSrv.URL + "/EWS/Exchange.asmx",
		EASFallbackEndpoint: "https://eas.example.com/Microsoft-Server-ActiveSync", AuthMode: "basic",
	}
	_ = store.UpsertAccount(acc)
	creds := newCredentialStoreWithBackend(newMemorySecretBackend())
	_ = creds.SaveAccountSecret(acc.ID, AccountSecret{AuthMode: "basic", Username: "alex@example.com", Password: "secret"})

	inbox := Folder{ID: "fld-ews-inbox", AccountID: acc.ID, RemoteID: "AAMkADcx-inbox", EASRemoteID: "17", DisplayName: "收件箱", FolderType: "inbox", UnreadCount: folderUnread, TotalCount: folderTotal}
	_ = store.UpsertFolders([]Folder{inbox})
	_ = store.UpsertMessageSummaries([]MessageSummary{{
		ID: "msg-ews-1", AccountID: acc.ID, FolderID: inbox.ID, RemoteID: "AAMkADcx-ews-1",
		Subject: "已读邮件", SenderName: "同事", SenderEmail: "colleague@example.com",
		ReceivedAt: received.UnixMilli(), IsRead: localRead,
	}})

	svc := &MailService{store: store, creds: creds, ewsClient: newEWSClient(ewsSrv.Client().Transport), easClient: newEASClient(ewsSrv.Client())}
	return svc, store, acc, inbox
}

// TestSyncFolderHealsLegacyUnreadDrift 回归：旧库脏计数在本文件夹同步（SyncFolder）后自愈为正确值。
func TestSyncFolderHealsLegacyUnreadDrift(t *testing.T) {
	svc, store, acc, inbox := newDualEWSFindItemFixture(t, 2, 1, true)

	if _, err := svc.SyncFolder(context.Background(), acc.ID, inbox.ID); err != nil {
		t.Fatalf("SyncFolder 失败：%v", err)
	}
	f, _ := store.GetFolder(inbox.ID)
	if f.UnreadCount != 0 {
		t.Fatalf("同步后应把旧库脏未读数 2 自愈为本地实际值 0，实际 %d", f.UnreadCount)
	}
}

// TestBackgroundPollHealsLegacyUnreadDrift 回归：旧库脏计数在后台轮询（含双通道 tracked upsert 合并路径）后自愈，
// 且不改变本轮 tracked upsert 关于「不重复计未读」的行为。
func TestBackgroundPollHealsLegacyUnreadDrift(t *testing.T) {
	svc, store, _, inbox := newDualEWSFindItemFixture(t, 2, 1, true)

	svc.runBackgroundPollOnce(SyncSettings{AutoSyncMinutes: 3, EnableNotifications: false})
	f, _ := store.GetFolder(inbox.ID)
	if f.UnreadCount != 0 {
		t.Fatalf("后台轮询后应把旧库脏未读数 2 自愈为本地实际值 0，实际 %d", f.UnreadCount)
	}
}

// TestBackgroundPollDoesNotHealPartialWindowFolder 回归：本地只同步窗口子集的文件夹即使经后台轮询也不得被本地重算改小。
func TestBackgroundPollDoesNotHealPartialWindowFolder(t *testing.T) {
	svc, store, _, inbox := newDualEWSFindItemFixture(t, 32, 58, false)

	svc.runBackgroundPollOnce(SyncSettings{AutoSyncMinutes: 3, EnableNotifications: false})
	f, _ := store.GetFolder(inbox.ID)
	if f.UnreadCount != 32 {
		t.Fatalf("本地仅为窗口子集（1/58）时后台轮询不应改动服务器未读数 32，实际 %d", f.UnreadCount)
	}
}

// TestHealSkipsGraphAndIMAPEvenWhenLocallyComplete 验证协议白名单过滤：
// 即便 Graph / IMAP 账号本地已完整覆盖文件夹（localTotal >= totalCount，若误按本地重算会把 unread_count=5 改为 0），
// 也不得对这两个协议执行本地未读重算——它们的未读数以服务器权威统计为准。
func TestHealSkipsGraphAndIMAPEvenWhenLocallyComplete(t *testing.T) {
	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	defer store.Close()

	graphAcc := Account{
		ID: "acc-graph-complete", Label: "私人 Outlook", Email: "graph@example.com", DisplayName: "测试读者",
		Provider: ProviderExchangeGraph, Endpoint: "https://graph.microsoft.com/v1.0", AuthMode: "token",
	}
	imapAcc := Account{
		ID: "acc-imap-complete", Label: "通用 IMAP", Email: "imap@example.com", DisplayName: "测试读者",
		Provider: ProviderIMAP, Endpoint: "imap.example.com:993", AuthMode: "password",
	}
	for _, a := range []Account{graphAcc, imapAcc} {
		if err := store.UpsertAccount(a); err != nil {
			t.Fatalf("写入账号失败：%v", err)
		}
	}

	// 本地均已完整覆盖（localTotal == totalCount=1），但文件夹 unread_count=5 与本地已读状态不一致
	graphInbox := Folder{ID: "fld-graph-complete", AccountID: graphAcc.ID, RemoteID: "graph-inbox", DisplayName: "收件箱", FolderType: "inbox", UnreadCount: 5, TotalCount: 1}
	imapInbox := Folder{ID: "fld-imap-complete", AccountID: imapAcc.ID, RemoteID: "INBOX", DisplayName: "收件箱", FolderType: "inbox", UnreadCount: 5, TotalCount: 1}
	_ = store.UpsertFolders([]Folder{graphInbox, imapInbox})
	_ = store.UpsertMessageSummaries([]MessageSummary{
		{ID: "gm1", AccountID: graphAcc.ID, FolderID: graphInbox.ID, RemoteID: "graph-1", Subject: "已读邮件", ReceivedAt: 1, IsRead: true},
		{ID: "im1", AccountID: imapAcc.ID, FolderID: imapInbox.ID, RemoteID: "imap-1", Subject: "已读邮件", ReceivedAt: 1, IsRead: true},
	})

	svc := &MailService{store: store, creds: newCredentialStoreWithBackend(newMemorySecretBackend())}

	// 账号级与指定文件夹两种调用方式都必须因协议不符而跳过
	for _, acc := range []Account{graphAcc, imapAcc} {
		if svc.healExchangeAccountUnreadCounts(store, acc) {
			t.Fatalf("%s 账号不应执行本次本地未读重算", acc.Provider)
		}
	}
	if svc.healExchangeAccountUnreadCounts(store, graphAcc, graphInbox.ID) {
		t.Fatalf("Graph 账号指定文件夹调用也不应执行本地未读重算")
	}
	if svc.healExchangeAccountUnreadCounts(store, imapAcc, imapInbox.ID) {
		t.Fatalf("IMAP 账号指定文件夹调用也不应执行本地未读重算")
	}

	// 启动自愈同样不得改动 Graph / IMAP 的服务器未读数
	svc.healStoredUnreadCountsOnStartup()
	if f, _ := store.GetFolder(graphInbox.ID); f.UnreadCount != 5 || f.TotalCount != 1 {
		t.Fatalf("Graph 账号未读数不应被本地重算改动，期望 unread=5 total=1，实际 unread=%d total=%d", f.UnreadCount, f.TotalCount)
	}
	if f, _ := store.GetFolder(imapInbox.ID); f.UnreadCount != 5 || f.TotalCount != 1 {
		t.Fatalf("IMAP 账号未读数不应被本地重算改动，期望 unread=5 total=1，实际 unread=%d total=%d", f.UnreadCount, f.TotalCount)
	}
}

// TestBackgroundPollHealsEmptyInboxLegacyUnreadDrift 回归：收件箱同步返回空列表（0 封邮件）时，
// 后台轮询不再提前跳过，仍应执行自愈把残留脏未读数修正为 0。
func TestBackgroundPollHealsEmptyInboxLegacyUnreadDrift(t *testing.T) {
	ewsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if strings.Contains(string(raw), "<m:GetFolder") {
			_, _ = io.WriteString(w, ewsUnreadFolderEnvelope("AAMkADcx-inbox", 0, 0))
			return
		}
		if !strings.Contains(string(raw), "<m:FindItem") {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/xml; charset=utf-8")
		_, _ = w.Write([]byte(ewsFindItemEnvelope("")))
	}))
	defer ewsSrv.Close()

	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	defer store.Close()

	acc := Account{
		ID: "acc-ews-empty-heal", Label: "公司 Exchange", Email: "alex@example.com", DisplayName: "测试读者",
		Provider: ProviderExchangeEWS, Endpoint: ewsSrv.URL + "/EWS/Exchange.asmx",
		EASFallbackEndpoint: "https://eas.example.com/Microsoft-Server-ActiveSync", AuthMode: "basic",
	}
	_ = store.UpsertAccount(acc)
	creds := newCredentialStoreWithBackend(newMemorySecretBackend())
	_ = creds.SaveAccountSecret(acc.ID, AccountSecret{AuthMode: "basic", Username: "alex@example.com", Password: "secret"})

	// 空收件箱残留脏计数：本地 0 封邮件、total_count=0，unread_count=5
	inbox := Folder{ID: "fld-empty-inbox", AccountID: acc.ID, RemoteID: "AAMkADcx-inbox", EASRemoteID: "17", DisplayName: "收件箱", FolderType: "inbox", UnreadCount: 5, TotalCount: 0}
	_ = store.UpsertFolders([]Folder{inbox})

	svc := &MailService{store: store, creds: creds, ewsClient: newEWSClient(ewsSrv.Client().Transport), easClient: newEASClient(ewsSrv.Client())}
	svc.runBackgroundPollOnce(SyncSettings{AutoSyncMinutes: 3, EnableNotifications: false})

	f, _ := store.GetFolder(inbox.ID)
	if f.UnreadCount != 0 {
		t.Fatalf("空收件箱同步后轮询也应把脏未读数 5 自愈为 0，实际 %d", f.UnreadCount)
	}
}

func ewsUnreadFolderEnvelope(id string, unread, total int) string {
	return fmt.Sprintf(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types"><s:Body><m:GetFolderResponse><m:ResponseMessages><m:GetFolderResponseMessage ResponseClass="Success"><m:ResponseCode>NoError</m:ResponseCode><m:Folders><t:Folder><t:FolderId Id="%s"/><t:UnreadCount>%d</t:UnreadCount><t:TotalCount>%d</t:TotalCount></t:Folder></m:Folders></m:GetFolderResponseMessage></m:ResponseMessages></m:GetFolderResponse></s:Body></s:Envelope>`, id, unread, total)
}
