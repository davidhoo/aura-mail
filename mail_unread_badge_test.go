package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type recordedBroadcasts struct {
	mu      sync.Mutex
	reasons []string
}

func (r *recordedBroadcasts) record(reason string) {
	r.mu.Lock()
	r.reasons = append(r.reasons, reason)
	r.mu.Unlock()
}

func (r *recordedBroadcasts) snapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, len(r.reasons))
	copy(out, r.reasons)
	return out
}

func (r *recordedBroadcasts) reset() {
	r.mu.Lock()
	r.reasons = nil
	r.mu.Unlock()
}

func newUnreadTestService(t *testing.T, acc Account, secret *AccountSecret, graphClient *GraphClient) (*MailService, *MailStore, *recordedBroadcasts) {
	t.Helper()
	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开测试数据库失败：%v", err)
	}
	t.Cleanup(func() { store.Close() })
	if err := store.UpsertAccount(acc); err != nil {
		t.Fatalf("写入账号失败：%v", err)
	}
	creds := newCredentialStoreWithBackend(newMemorySecretBackend())
	if secret != nil {
		if err := creds.SaveAccountSecret(acc.ID, *secret); err != nil {
			t.Fatalf("写入账号凭据失败：%v", err)
		}
	}
	rec := &recordedBroadcasts{}
	svc := &MailService{
		store:           store,
		creds:           creds,
		graphClient:     graphClient,
		mailUpdatedHook: rec.record,
	}
	return svc, store, rec
}

func TestSetMessageReadUpdatesUnreadAndBroadcasts(t *testing.T) {
	// 模拟远端返回 HTTP 502，验证即使远端同步失败仍更新本地未读数并广播 read-state
	failSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "upstream unavailable", http.StatusBadGateway)
	}))
	defer failSrv.Close()

	acc := Account{
		ID:       "acc-read-test",
		Label:    "测试账号",
		Email:    "user@example.com",
		Provider: ProviderExchangeGraph,
		Endpoint: failSrv.URL,
		AuthMode: "token",
	}
	svc, store, rec := newUnreadTestService(t, acc, &AccountSecret{AccessToken: "fake-token"}, &GraphClient{httpClient: failSrv.Client()})

	inbox := Folder{ID: "fld-inbox", AccountID: acc.ID, RemoteID: "r-inbox", DisplayName: "收件箱", FolderType: "inbox", UnreadCount: 2, TotalCount: 3}
	child := Folder{ID: "fld-child", AccountID: acc.ID, RemoteID: "r-child", ParentRemoteID: "r-inbox", DisplayName: "子夹A", FolderType: "custom", UnreadCount: 1, TotalCount: 1}
	if err := store.UpsertFolders([]Folder{inbox, child}); err != nil {
		t.Fatalf("写入文件夹失败：%v", err)
	}
	if err := store.UpsertMessageSummaries([]MessageSummary{
		{ID: "m-unread", AccountID: acc.ID, FolderID: inbox.ID, RemoteID: "rm-1", Subject: "未读", ReceivedAt: 3, IsRead: false},
		{ID: "m-arch-unread", AccountID: acc.ID, FolderID: inbox.ID, RemoteID: "rm-2", Subject: "已归档未读", ReceivedAt: 2, IsRead: false, LocalArchived: true},
		{ID: "m-child", AccountID: acc.ID, FolderID: child.ID, RemoteID: "rm-3", Subject: "子夹未读", ReceivedAt: 1, IsRead: false},
	}); err != nil {
		t.Fatalf("写入邮件失败：%v", err)
	}

	// 1) 未读 → 已读：远端失败仍应扣减未读数并广播 read-state；不影响子夹与汇总口径
	if err := svc.SetMessageRead(context.Background(), "m-unread", true); err == nil {
		t.Fatalf("远端返回 502 时应上报同步失败错误")
	}
	if f, _ := store.GetFolder(inbox.ID); f.UnreadCount != 1 {
		t.Fatalf("期望收件箱未读数降为 1，实际 %d", f.UnreadCount)
	}
	if got := store.GetInboxUnreadCount(); got != 1 {
		t.Fatalf("期望全局收件箱汇总为 1（不含子夹），实际 %d", got)
	}
	if reasons := rec.snapshot(); len(reasons) != 1 || reasons[0] != "read-state" {
		t.Fatalf("期望广播一次 read-state，实际 %v", reasons)
	}

	// 2) 幂等重复设为已读：不再重复扣减，也不重复广播
	rec.reset()
	_ = svc.SetMessageRead(context.Background(), "m-unread", true)
	if f, _ := store.GetFolder(inbox.ID); f.UnreadCount != 1 {
		t.Fatalf("重复标记已读不应重复扣减，期望 1 实际 %d", f.UnreadCount)
	}
	if reasons := rec.snapshot(); len(reasons) != 0 {
		t.Fatalf("状态未变化时不应广播，实际 %v", reasons)
	}

	// 3) 已归档未读 → 已读：不扣减收件箱未读数，仍广播 read-state 供视图同步
	rec.reset()
	_ = svc.SetMessageRead(context.Background(), "m-arch-unread", true)
	if f, _ := store.GetFolder(inbox.ID); f.UnreadCount != 1 {
		t.Fatalf("已归档邮件切换已读不应改动收件箱未读数，期望 1 实际 %d", f.UnreadCount)
	}
	if reasons := rec.snapshot(); len(reasons) != 1 || reasons[0] != "read-state" {
		t.Fatalf("已归档邮件已读状态变更仍应广播 read-state，实际 %v", reasons)
	}

	// 4) 已读 → 未读：收件箱未读数恢复为 2
	rec.reset()
	_ = svc.SetMessageRead(context.Background(), "m-unread", false)
	if f, _ := store.GetFolder(inbox.ID); f.UnreadCount != 2 {
		t.Fatalf("标记未读后收件箱未读数应恢复为 2，实际 %d", f.UnreadCount)
	}
	if reasons := rec.snapshot(); len(reasons) != 1 || reasons[0] != "read-state" {
		t.Fatalf("期望广播一次 read-state，实际 %v", reasons)
	}
}

func TestSetMessageReadReadOnlyBatchAndMissingID(t *testing.T) {
	acc := Account{
		ID:           "acc-ro-test",
		Label:        "只读测试账号",
		Email:        "ro@example.com",
		Provider:     ProviderExchangeGraph,
		Endpoint:     "https://graph.example.com/v1.0",
		ReadOnlyMode: true,
	}
	svc, store, rec := newUnreadTestService(t, acc, nil, nil)

	inbox := Folder{ID: "fld-ro-inbox", AccountID: acc.ID, RemoteID: "r-inbox", DisplayName: "收件箱", FolderType: "inbox", UnreadCount: 2, TotalCount: 2}
	_ = store.UpsertFolders([]Folder{inbox})
	_ = store.UpsertMessageSummaries([]MessageSummary{
		{ID: "ro-1", AccountID: acc.ID, FolderID: inbox.ID, RemoteID: "rm-ro-1", Subject: "邮件1", ReceivedAt: 2, IsRead: false},
		{ID: "ro-2", AccountID: acc.ID, FolderID: inbox.ID, RemoteID: "rm-ro-2", Subject: "邮件2", ReceivedAt: 1, IsRead: false},
	})

	// 批量标记含重复 ID 与不存在 ID：已存在项仍提交且仅广播一次，同时返回明确错误
	err := svc.BatchSetRead(context.Background(), BatchReadInput{
		MessageIDs: []string{"ro-1", "ro-1", "ro-2", "missing-id"},
		IsRead:     true,
	})
	if err == nil {
		t.Fatalf("包含不存在 ID 时应返回明确错误")
	}
	if f, _ := store.GetFolder(inbox.ID); f.UnreadCount != 0 {
		t.Fatalf("期望批量标已读后未读数为 0，实际 %d", f.UnreadCount)
	}
	if reasons := rec.snapshot(); len(reasons) != 1 || reasons[0] != "read-state" {
		t.Fatalf("期望批量标已读仅广播一次 read-state，实际 %v", reasons)
	}

	// 单封不存在 ID 返回错误
	if err := svc.SetMessageRead(context.Background(), "not-exist", true); err == nil {
		t.Fatalf("单封不存在 ID 应返回明确错误")
	}

	// 只读账号单封切回未读：也应更新计数并广播
	rec.reset()
	if err := svc.SetMessageRead(context.Background(), "ro-1", false); err != nil {
		t.Fatalf("只读账号单封本地标记未读不应报错：%v", err)
	}
	if f, _ := store.GetFolder(inbox.ID); f.UnreadCount != 1 {
		t.Fatalf("期望未读数恢复为 1，实际 %d", f.UnreadCount)
	}
	if reasons := rec.snapshot(); len(reasons) != 1 || reasons[0] != "read-state" {
		t.Fatalf("期望广播一次 read-state，实际 %v", reasons)
	}
}

func TestDeleteAndMoveRespectLocalArchivedUnreadAndFolderIDs(t *testing.T) {
	var seq atomic.Int64
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/mailFolders/deleteditems") {
			_, _ = w.Write([]byte(`{"id":"r-trash"}`))
			return
		}
		n := seq.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"id":"moved-remote-%d"}`, n)
	}))
	defer srv.Close()

	acc := Account{
		ID:       "acc-dm-test",
		Label:    "移动删除测试",
		Email:    "dm@example.com",
		Provider: ProviderExchangeGraph,
		Endpoint: srv.URL,
		AuthMode: "token",
	}
	svc, store, rec := newUnreadTestService(t, acc, &AccountSecret{AccessToken: "fake-token"}, &GraphClient{httpClient: srv.Client()})

	inbox := Folder{ID: "fld-dm-inbox", AccountID: acc.ID, RemoteID: "r-inbox", DisplayName: "收件箱", FolderType: "inbox", UnreadCount: 2, TotalCount: 4}
	target := Folder{ID: "fld-dm-target", AccountID: acc.ID, RemoteID: "r-target", DisplayName: "项目", FolderType: "custom", UnreadCount: 0, TotalCount: 0}
	trash := Folder{ID: "fld-dm-trash", AccountID: acc.ID, RemoteID: "r-trash", DisplayName: "已删除邮件", FolderType: "deleted", UnreadCount: 0, TotalCount: 0}
	_ = store.UpsertFolders([]Folder{inbox, target, trash})
	_ = store.UpsertMessageSummaries([]MessageSummary{
		{ID: "dm-arch-del", AccountID: acc.ID, FolderID: inbox.ID, RemoteID: "rm-1", Subject: "归档后删除", ReceivedAt: 4, IsRead: false, LocalArchived: true},
		{ID: "dm-del", AccountID: acc.ID, FolderID: inbox.ID, RemoteID: "rm-2", Subject: "普通未读删除", ReceivedAt: 3, IsRead: false, LocalArchived: false},
		{ID: "dm-arch-move", AccountID: acc.ID, FolderID: inbox.ID, RemoteID: "rm-3", Subject: "归档后移动", ReceivedAt: 2, IsRead: false, LocalArchived: true},
		{ID: "dm-move", AccountID: acc.ID, FolderID: inbox.ID, RemoteID: "rm-4", Subject: "普通未读移动", ReceivedAt: 1, IsRead: false, LocalArchived: false},
		{ID: "dm-in-trash", AccountID: acc.ID, FolderID: trash.ID, RemoteID: "rm-5", Subject: "已在废纸篓", ReceivedAt: 1, IsRead: false},
	})

	// 0) 已在废纸篓的邮件禁止再次删除（不扣任何未读数）
	if err := svc.DeleteMessage(context.Background(), "dm-in-trash"); err == nil {
		t.Fatalf("已在废纸篓的邮件应拒绝再次删除")
	}
	if _, err := store.GetMessageSummary("dm-in-trash"); err != nil {
		t.Fatalf("拒绝删除后废纸篓邮件不应被移除：%v", err)
	}

	// 1) 删除已归档未读邮件：不重复扣减源夹（保持 2），废纸篓 +1，广播 delete-message
	if err := svc.DeleteMessage(context.Background(), "dm-arch-del"); err != nil {
		t.Fatalf("删除已归档未读邮件失败：%v", err)
	}
	if f, _ := store.GetFolder(inbox.ID); f.UnreadCount != 2 {
		t.Fatalf("删除已归档未读邮件不应重复扣减源夹，期望 2 实际 %d", f.UnreadCount)
	}
	if f, _ := store.GetFolder(trash.ID); f.UnreadCount != 1 {
		t.Fatalf("软删除未读邮件应更新废纸篓未读数为 1，实际 %d", f.UnreadCount)
	}
	if reasons := rec.snapshot(); len(reasons) != 1 || reasons[0] != "delete-message" {
		t.Fatalf("期望广播一次 delete-message，实际 %v", reasons)
	}

	// 2) 删除普通未读邮件：源夹扣减为 1，废纸篓 +1（变为 2）
	rec.reset()
	if err := svc.DeleteMessage(context.Background(), "dm-del"); err != nil {
		t.Fatalf("删除普通未读邮件失败：%v", err)
	}
	if f, _ := store.GetFolder(inbox.ID); f.UnreadCount != 1 {
		t.Fatalf("删除普通未读邮件后源夹期望 1，实际 %d", f.UnreadCount)
	}
	if f, _ := store.GetFolder(trash.ID); f.UnreadCount != 2 {
		t.Fatalf("软删除普通未读邮件后废纸篓期望 2，实际 %d", f.UnreadCount)
	}

	// 3) 移动已归档未读邮件（重置 local_archived=0）：验证真实 folder_id、remote_id、local_archived 与未读数
	rec.reset()
	moved, err := svc.MoveMessages(context.Background(), MoveMessagesInput{
		MessageIDs:     []string{"dm-arch-move"},
		TargetFolderID: target.ID,
	})
	if err != nil || moved != 1 {
		t.Fatalf("移动已归档未读邮件失败：moved=%d err=%v", moved, err)
	}
	if m, _ := store.GetMessageSummary("dm-arch-move"); m.FolderID != target.ID || m.LocalArchived || m.RemoteID == "rm-3" {
		t.Fatalf("移动后归属/远端ID/归档标记异常：%+v", m)
	}
	if f, _ := store.GetFolder(inbox.ID); f.UnreadCount != 1 {
		t.Fatalf("移动已归档未读邮件不应扣减源夹，期望 1 实际 %d", f.UnreadCount)
	}
	if f, _ := store.GetFolder(target.ID); f.UnreadCount != 1 {
		t.Fatalf("移动到目标夹后恢复未归档，目标夹未读数应为 1，实际 %d", f.UnreadCount)
	}

	// 4) 移动普通未读邮件（含重复 ID 去重）：严格断言 folder_id 与新 remote_id
	moved, err = svc.MoveMessages(context.Background(), MoveMessagesInput{
		MessageIDs:     []string{"dm-move", "dm-move"},
		TargetFolderID: target.ID,
	})
	if err != nil || moved != 1 {
		t.Fatalf("移动普通未读邮件失败：moved=%d err=%v", moved, err)
	}
	if m, _ := store.GetMessageSummary("dm-move"); m.FolderID != target.ID || m.RemoteID == "rm-4" {
		t.Fatalf("移动后普通邮件归属/远端ID异常：%+v", m)
	}
	if f, _ := store.GetFolder(inbox.ID); f.UnreadCount != 0 {
		t.Fatalf("移动普通未读邮件后源夹期望 0，实际 %d", f.UnreadCount)
	}
	if f, _ := store.GetFolder(target.ID); f.UnreadCount != 2 {
		t.Fatalf("移动普通未读邮件后目标夹期望 2，实际 %d", f.UnreadCount)
	}
}

func TestMoveUniqueConstraintRollbackPreservesState(t *testing.T) {
	// 远端始终返回同一个已存在的 remote_id，触发 UNIQUE(account_id, remote_id) 冲突
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"occupied-remote-id"}`))
	}))
	defer srv.Close()

	acc := Account{
		ID:       "acc-uniq-test",
		Label:    "唯一约束测试",
		Email:    "uniq@example.com",
		Provider: ProviderExchangeGraph,
		Endpoint: srv.URL,
		AuthMode: "token",
	}
	svc, store, _ := newUnreadTestService(t, acc, &AccountSecret{AccessToken: "fake-token"}, &GraphClient{httpClient: srv.Client()})

	inbox := Folder{ID: "fld-u-inbox", AccountID: acc.ID, RemoteID: "r-inbox", DisplayName: "收件箱", FolderType: "inbox", UnreadCount: 1, TotalCount: 1}
	target := Folder{ID: "fld-u-target", AccountID: acc.ID, RemoteID: "r-target", DisplayName: "项目", FolderType: "custom", UnreadCount: 1, TotalCount: 1}
	_ = store.UpsertFolders([]Folder{inbox, target})
	_ = store.UpsertMessageSummaries([]MessageSummary{
		{ID: "u-src", AccountID: acc.ID, FolderID: inbox.ID, RemoteID: "rm-src", Subject: "待移动", ReceivedAt: 2, IsRead: false},
		{ID: "u-dst", AccountID: acc.ID, FolderID: target.ID, RemoteID: "occupied-remote-id", Subject: "占用行", ReceivedAt: 1, IsRead: false},
	})

	moved, err := svc.MoveMessages(context.Background(), MoveMessagesInput{
		MessageIDs:     []string{"u-src"},
		TargetFolderID: target.ID,
	})
	if err == nil || moved != 0 {
		t.Fatalf("撞唯一约束时必须返回 error 且 moved=0，实际 moved=%d err=%v", moved, err)
	}
	if m, _ := store.GetMessageSummary("u-src"); m.FolderID != inbox.ID || m.RemoteID != "rm-src" {
		t.Fatalf("事务回滚后源邮件不应变更：%+v", m)
	}
	if f, _ := store.GetFolder(inbox.ID); f.UnreadCount != 1 {
		t.Fatalf("事务回滚后源夹未读数应保持 1，实际 %d", f.UnreadCount)
	}
	if f, _ := store.GetFolder(target.ID); f.UnreadCount != 1 {
		t.Fatalf("事务回滚后目标夹未读数应保持 1，实际 %d", f.UnreadCount)
	}
}

func TestConcurrentReadArchiveMoveAtomicity(t *testing.T) {
	// 1) 归档 A 与标读 A 并发交错：仍未读的 B 在场时角标绝不变 0
	for i := 0; i < 15; i++ {
		acc := Account{ID: fmt.Sprintf("acc-race-%d", i), Label: "并发", Email: "race@example.com", Provider: ProviderExchangeGraph, Endpoint: "https://graph.example.com/v1.0", ReadOnlyMode: true}
		svc, store, _ := newUnreadTestService(t, acc, nil, nil)
		inbox := Folder{ID: fmt.Sprintf("fld-race-%d", i), AccountID: acc.ID, RemoteID: "r-inbox", DisplayName: "收件箱", FolderType: "inbox", UnreadCount: 2, TotalCount: 2}
		_ = store.UpsertFolders([]Folder{inbox})
		_ = store.UpsertMessageSummaries([]MessageSummary{
			{ID: fmt.Sprintf("ra-%d", i), AccountID: acc.ID, FolderID: inbox.ID, RemoteID: "rm-a", Subject: "A", ReceivedAt: 2, IsRead: false},
			{ID: fmt.Sprintf("rb-%d", i), AccountID: acc.ID, FolderID: inbox.ID, RemoteID: "rm-b", Subject: "B", ReceivedAt: 1, IsRead: false},
		})
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			_ = svc.SetMessageRead(context.Background(), fmt.Sprintf("ra-%d", i), true)
		}()
		go func() {
			defer wg.Done()
			_ = svc.SetLocalArchived(fmt.Sprintf("ra-%d", i), true)
		}()
		wg.Wait()
		if f, _ := store.GetFolder(inbox.ID); f.UnreadCount != 1 {
			t.Fatalf("第 %d 轮归档与标读交错后未读数应保持 1，实际 %d", i, f.UnreadCount)
		}
	}

	// 2) 移动远端等待期间 A 被标已读：提交时应按最新 is_read=true 记账，目标夹不得误 +1
	started := make(chan struct{})
	release := make(chan struct{})
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/move") {
			close(started)
			<-release
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"moved-after-read"}`))
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	acc := Account{ID: "acc-mv-read", Label: "移动并发", Email: "mv@example.com", Provider: ProviderExchangeGraph, Endpoint: srv.URL, AuthMode: "token"}
	svc, store, _ := newUnreadTestService(t, acc, &AccountSecret{AccessToken: "fake-token"}, &GraphClient{httpClient: srv.Client()})
	inbox := Folder{ID: "fld-mr-inbox", AccountID: acc.ID, RemoteID: "r-inbox", DisplayName: "收件箱", FolderType: "inbox", UnreadCount: 1, TotalCount: 1}
	target := Folder{ID: "fld-mr-target", AccountID: acc.ID, RemoteID: "r-target", DisplayName: "归档夹", FolderType: "custom", UnreadCount: 0, TotalCount: 0}
	_ = store.UpsertFolders([]Folder{inbox, target})
	_ = store.UpsertMessageSummaries([]MessageSummary{
		{ID: "mr-a", AccountID: acc.ID, FolderID: inbox.ID, RemoteID: "rm-mr-a", Subject: "A", ReceivedAt: 1, IsRead: false},
	})

	done := make(chan error, 1)
	go func() {
		_, err := svc.MoveMessages(context.Background(), MoveMessagesInput{
			MessageIDs:     []string{"mr-a"},
			TargetFolderID: target.ID,
		})
		done <- err
	}()
	<-started
	if err := svc.SetMessageRead(context.Background(), "mr-a", true); err != nil {
		t.Fatalf("移动等待期间标读失败：%v", err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("移动完成返回错误：%v", err)
	}
	if f, _ := store.GetFolder(inbox.ID); f.UnreadCount != 0 {
		t.Fatalf("源夹期望 0，实际 %d", f.UnreadCount)
	}
	if f, _ := store.GetFolder(target.ID); f.UnreadCount != 0 {
		t.Fatalf("移动前已被标读，目标夹不得按旧状态误 +1，实际 %d", f.UnreadCount)
	}
}

func TestSyncAccountPreservesLocalArchivedExclusionAndOutboxOrthogonal(t *testing.T) {
	// Graph 整账号同步（部分窗口）：服务器 unread=5, total=20
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "/mailFolders") && !strings.Contains(r.URL.Path, "/messages"):
			_, _ = w.Write([]byte(`{"value":[{"id":"g-inbox","displayName":"Inbox","unreadItemCount":5,"totalItemCount":20}]}`))
		case strings.Contains(r.URL.Path, "/messages"):
			_, _ = w.Write([]byte(`{"value":[
				{"id":"gm-1","subject":"未读1","receivedDateTime":"2026-12-15T10:00:00Z","isRead":false,"from":{"emailAddress":{"name":"发件人","address":"sender@example.com"}}},
				{"id":"gm-2","subject":"未读2","receivedDateTime":"2026-12-15T09:00:00Z","isRead":false,"from":{"emailAddress":{"name":"发件人","address":"sender@example.com"}}}
			]}`))
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()

	acc := Account{ID: "acc-g-arch", Label: "Graph归档", Email: "g@example.com", Provider: ProviderExchangeGraph, Endpoint: srv.URL, AuthMode: "token", SyncWindowDays: 30}
	svc, store, _ := newUnreadTestService(t, acc, &AccountSecret{AccessToken: "fake-token"}, &GraphClient{httpClient: srv.Client()})
	inbox := Folder{ID: folderLocalID(acc.ID, "g-inbox"), AccountID: acc.ID, RemoteID: "g-inbox", DisplayName: "收件箱", FolderType: "inbox", UnreadCount: 5, TotalCount: 20}
	_ = store.UpsertFolders([]Folder{inbox})
	_ = store.UpsertMessageSummaries([]MessageSummary{
		{ID: messageLocalID(acc.ID, "gm-1"), AccountID: acc.ID, FolderID: inbox.ID, RemoteID: "gm-1", Subject: "未读1", ReceivedAt: 2, IsRead: false},
		{ID: messageLocalID(acc.ID, "gm-2"), AccountID: acc.ID, FolderID: inbox.ID, RemoteID: "gm-2", Subject: "未读2", ReceivedAt: 1, IsRead: false},
	})

	// 归档 1 封未读 → 5 变 4
	if err := svc.SetLocalArchived(messageLocalID(acc.ID, "gm-1"), true); err != nil {
		t.Fatalf("归档失败：%v", err)
	}
	if f, _ := store.GetFolder(inbox.ID); f.UnreadCount != 4 {
		t.Fatalf("归档后期望 4，实际 %d", f.UnreadCount)
	}

	// 整账号同步 → 不得把本地已归档的未读重新加回 5，也不得清零未同步历史
	if _, err := svc.SyncAccount(context.Background(), acc.ID); err != nil {
		t.Fatalf("整账号同步失败：%v", err)
	}
	if f, _ := store.GetFolder(inbox.ID); f.UnreadCount != 4 {
		t.Fatalf("整账号同步后仍应排除已归档未读保持 4，实际 %d", f.UnreadCount)
	}

	// 叠加：同一封已归档邮件又存在 outbox 待标已读（false → true），同步后绝不能重复扣减两次
	gm1ID := messageLocalID(acc.ID, "gm-1")
	_ = store.MarkLocalRead(gm1ID, true)
	payload := encodeOutboxRead(true, false)
	_, _ = store.UpsertPendingStatusWrite(acc.ID, gm1ID, outboxFieldRead, payload, "offline", time.Now().Add(time.Hour).UnixMilli())
	// 手动模拟 UpsertFolders 刚写回 5 后调一次校准：gm-1 只应扣 1 次（5 → 4）
	_ = store.UpsertFolders([]Folder{{ID: inbox.ID, AccountID: acc.ID, RemoteID: "g-inbox", DisplayName: "收件箱", FolderType: "inbox", UnreadCount: 5, TotalCount: 20}})
	_, _, _ = store.CommitFolderUnreadObservation(acc.ID, inbox.ID, inbox.RemoteID, 5, 20, time.Now().UnixNano(), map[string]folderRemoteUnreadState{"gm-1": folderRemoteUnread})
	if f, _ := store.GetFolder(inbox.ID); f.UnreadCount != 4 {
		t.Fatalf("已归档且在 outbox 待标已读的同一封邮件不得重复扣减，期望 4 实际 %d", f.UnreadCount)
	}

	// 取消归档 gm-2（假设 gm-2 归档后再取消）应精准恢复
	_ = store.UpsertFolders([]Folder{{ID: inbox.ID, AccountID: acc.ID, RemoteID: "g-inbox", DisplayName: "收件箱", FolderType: "inbox", UnreadCount: 5, TotalCount: 20}})
	_ = store.SetLocalArchived(gm1ID, false)
	_ = store.MarkLocalRead(gm1ID, false)
	_ = store.DeletePendingStatusWrite(gm1ID, outboxFieldRead)
	if err := svc.SetLocalArchived(messageLocalID(acc.ID, "gm-2"), true); err != nil {
		t.Fatalf("归档 gm-2 失败：%v", err)
	}
	if err := svc.SetLocalArchived(messageLocalID(acc.ID, "gm-2"), false); err != nil {
		t.Fatalf("取消归档 gm-2 失败：%v", err)
	}
	if f, _ := store.GetFolder(inbox.ID); f.UnreadCount != 5 {
		t.Fatalf("归档再取消归档后未读数应恢复为 5，实际 %d", f.UnreadCount)
	}
}

func TestBatchDeleteDuplicatesRemoteSearchAndHookReentrancy(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	acc := Account{ID: "acc-misc", Label: "杂项回归", Email: "misc@example.com", Provider: ProviderExchangeGraph, Endpoint: srv.URL, AuthMode: "token"}
	svc, store, _ := newUnreadTestService(t, acc, &AccountSecret{AccessToken: "fake-token"}, &GraphClient{httpClient: srv.Client()})
	inbox := Folder{ID: "fld-misc-inbox", AccountID: acc.ID, RemoteID: "r-inbox", DisplayName: "收件箱", FolderType: "inbox", UnreadCount: 2, TotalCount: 2}
	trash := Folder{ID: "fld-misc-trash", AccountID: acc.ID, RemoteID: "r-trash", DisplayName: "已删除邮件", FolderType: "deleted", UnreadCount: 0, TotalCount: 0}
	_ = store.UpsertFolders([]Folder{inbox, trash})
	_ = store.UpsertMessageSummaries([]MessageSummary{
		{ID: "x-a", AccountID: acc.ID, FolderID: inbox.ID, RemoteID: "rx-a", Subject: "A", ReceivedAt: 3, IsRead: false},
		{ID: "x-b", AccountID: acc.ID, FolderID: inbox.ID, RemoteID: "rx-b", Subject: "B", ReceivedAt: 2, IsRead: false},
		{ID: "x-rs", AccountID: acc.ID, FolderID: inbox.ID, RemoteID: "rx-rs", Subject: "历史搜索", ReceivedAt: 1, IsRead: false, Source: "remote-search"},
	})

	// P2-7：remote-search 邮件保留真实 source 且标读不误扣文件夹未读数
	rs, err := store.GetMessageSummary("x-rs")
	if err != nil || rs.Source != "remote-search" {
		t.Fatalf("readMessageSummary 必须保留真实 source='remote-search'，实际 %+v err=%v", rs, err)
	}
	if err := svc.SetMessageRead(context.Background(), "x-rs", true); err != nil {
		t.Fatalf("标读 remote-search 邮件失败：%v", err)
	}
	if f, _ := store.GetFolder(inbox.ID); f.UnreadCount != 2 {
		t.Fatalf("标读 remote-search 邮件不得误扣文件夹未读数，期望 2 实际 %d", f.UnreadCount)
	}

	// P2-2：BatchDeleteMessages([A, A, B]) 去重后两封均被删除，不因重复 A 跳过 B
	if err := svc.BatchDeleteMessages(context.Background(), BatchDeleteInput{MessageIDs: []string{"x-a", "x-a", "x-b"}}); err != nil {
		t.Fatalf("去重批量删除失败：%v", err)
	}
	if _, err := store.GetMessageSummary("x-a"); err == nil {
		t.Fatalf("x-a 应已被删除")
	}
	if _, err := store.GetMessageSummary("x-b"); err == nil {
		t.Fatalf("x-b 不得因重复 x-a 而被跳过")
	}
	if f, _ := store.GetFolder(inbox.ID); f.UnreadCount != 0 {
		t.Fatalf("两封普通未读删除后源夹应为 0，实际 %d", f.UnreadCount)
	}

	// P3-3：mailUpdatedHook 内重入调用 SetMessageRead / GetMessageSummary 不死锁
	_ = store.UpsertMessageSummaries([]MessageSummary{
		{ID: "x-reent", AccountID: acc.ID, FolderID: inbox.ID, RemoteID: "rx-reent", Subject: "重入", ReceivedAt: 4, IsRead: false},
	})
	_ = store.UpsertFolders([]Folder{{ID: inbox.ID, AccountID: acc.ID, RemoteID: "r-inbox", DisplayName: "收件箱", FolderType: "inbox", UnreadCount: 1, TotalCount: 1}})
	var reentered atomic.Bool
	svc.menuBarHookMu.Lock()
	svc.mailUpdatedHook = func(reason string) {
		if reason == "read-state" && reentered.CompareAndSwap(false, true) {
			_, _ = store.GetMessageSummary("x-reent")
			_ = svc.SetMessageRead(context.Background(), "x-reent", false)
		}
	}
	svc.menuBarHookMu.Unlock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = svc.SetMessageRead(context.Background(), "x-reent", true)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatalf("mailUpdatedHook 重入调用发生死锁")
	}
	if !reentered.Load() {
		t.Fatalf("期望触发一次重入 hook")
	}
	if m, _ := store.GetMessageSummary("x-reent"); m.IsRead {
		t.Fatalf("重入切回未读后最终 isRead 应为 false，实际 true")
	}
	if f, _ := store.GetFolder(inbox.ID); f.UnreadCount != 1 {
		t.Fatalf("重入切回未读后最终未读数应为 1，实际 %d", f.UnreadCount)
	}
}

func TestIMAPMoveRebindDuplicateAndInboxNegativeClamp(t *testing.T) {
	acc := Account{ID: "acc-imap-m", Label: "IMAP移动", Email: "im@example.com", Provider: ProviderIMAP, Endpoint: "imaps://imap.example.com:993", AuthMode: "password"}
	_, store, _ := newUnreadTestService(t, acc, nil, nil)
	inbox := Folder{ID: "im-inbox", AccountID: acc.ID, RemoteID: "INBOX", DisplayName: "收件箱", FolderType: "inbox", UnreadCount: 1, TotalCount: 1}
	target := Folder{ID: "im-target", AccountID: acc.ID, RemoteID: "Projects", DisplayName: "项目", FolderType: "custom", UnreadCount: 1, TotalCount: 1}
	_ = store.UpsertFolders([]Folder{inbox, target})
	_ = store.UpsertMessageSummaries([]MessageSummary{
		{ID: "im-src", AccountID: acc.ID, FolderID: inbox.ID, RemoteID: "imap:1:10:INBOX", Subject: "源", ReceivedAt: 2, IsRead: false},
		// 并发同步已先将同一封邮件以新 remote_id 插入目标夹且未读
		{ID: "im-dup", AccountID: acc.ID, FolderID: target.ID, RemoteID: "imap:2:20:Projects", Subject: "副本", ReceivedAt: 2, IsRead: false},
	})
	res, err := store.MoveAndRebindMessageLocalAtomic(acc.ID, "im-src", target.ID, "imap:2:20:Projects")
	if err != nil || !res.Moved {
		t.Fatalf("IMAP 重绑合并失败：%+v err=%v", res, err)
	}
	if f, _ := store.GetFolder(inbox.ID); f.UnreadCount != 0 {
		t.Fatalf("源夹期望 0，实际 %d", f.UnreadCount)
	}
	if f, _ := store.GetFolder(target.ID); f.UnreadCount != 1 {
		t.Fatalf("合并重复副本后目标夹不得重复 +1，期望 1 实际 %d", f.UnreadCount)
	}

	// P3-1：多主夹含负值时每条先钳制非负再求和（-3 与 2 → 2）
	accNeg := Account{ID: "acc-neg", Label: "负值测试", Email: "neg@example.com", Provider: ProviderExchangeGraph, Endpoint: "https://graph.example.com/v1.0"}
	_ = store.UpsertAccount(accNeg)
	_ = store.UpsertFolders([]Folder{
		{ID: "neg-1", AccountID: accNeg.ID, RemoteID: "n1", DisplayName: "收件箱1", FolderType: "inbox", UnreadCount: -3},
		{ID: "neg-2", AccountID: accNeg.ID, RemoteID: "n2", DisplayName: "收件箱2", FolderType: "inbox", UnreadCount: 2},
	})
	if got := store.GetInboxUnreadCount(); got != 2 {
		t.Fatalf("期望逐条钳制非负后汇总为 2，实际 %d", got)
	}
}

func TestDualEWSFallbackDoesNotZeroHistoricalUnread(t *testing.T) {
	// 双通道 EWS：EWS 正常返回目录权威 unread=12, total=50，但 FindItem 不可达时单页回退 EAS（返回 0 封）
	ewsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body := string(raw)
		if strings.Contains(body, "<m:FindFolder") {
			w.Header().Set("Content-Type", "text/xml; charset=utf-8")
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="utf-8"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types"><s:Body><m:FindFolderResponse><m:ResponseMessages><m:FindFolderResponseMessage ResponseClass="Success"><m:RootFolder IncludesLastItemInRange="true"><t:Folders><t:Folder><t:FolderId Id="ews-inbox-id"/><t:DisplayName>Inbox</t:DisplayName><t:TotalCount>50</t:TotalCount><t:UnreadCount>12</t:UnreadCount><t:ChildFolderCount>0</t:ChildFolderCount></t:Folder></t:Folders></m:RootFolder></m:FindFolderResponseMessage></m:ResponseMessages></m:FindFolderResponse></s:Body></s:Envelope>`))
			return
		}
		http.Error(w, "unreachable", http.StatusServiceUnavailable)
	}))
	defer ewsSrv.Close()

	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	defer store.Close()
	acc := Account{
		ID: "acc-dual-hist", Label: "双通道历史", Email: "hist@example.com",
		Provider: ProviderExchangeEWS, Endpoint: ewsSrv.URL + "/EWS/Exchange.asmx",
		EASFallbackEndpoint: "https://eas.example.com/Microsoft-Server-ActiveSync", AuthMode: "basic",
	}
	_ = store.UpsertAccount(acc)
	inbox := Folder{ID: "fld-dh-inbox", AccountID: acc.ID, RemoteID: "ews-inbox-id", EASRemoteID: "17", DisplayName: "收件箱", FolderType: "inbox", UnreadCount: 12, TotalCount: 50}
	_ = store.UpsertFolders([]Folder{inbox})
	creds := newCredentialStoreWithBackend(newMemorySecretBackend())
	_ = creds.SaveAccountSecret(acc.ID, AccountSecret{AuthMode: "basic", Username: "hist@example.com", Password: "secret"})
	svc := &MailService{store: store, creds: creds, ewsClient: newEWSClient(ewsSrv.Client().Transport)}

	// 即使回退/部分窗口且返回 0 封，也不得把 EWS 权威未读 12 清零
	_, _ = svc.SyncFolder(context.Background(), acc.ID, inbox.ID)
	if f, _ := store.GetFolder(inbox.ID); f.UnreadCount != 12 {
		t.Fatalf("部分窗口回退不应清零历史权威未读数 12，实际 %d", f.UnreadCount)
	}
}

// TestP1BatchReadBlockedDoesNotOverwriteNewerIntent 对抗复现 P1-1：
// 批量标读 [A, B] 为已读，阻塞 A 的 Graph PATCH，期间单封把 B 标回未读并成功，
// 放行 A 后断言：B 的本地 isRead 仍为 false、unread_count == 1、远端绝不再把 B 写成 true。
func TestP1BatchReadBlockedDoesNotOverwriteNewerIntent(t *testing.T) {
	aStarted := make(chan struct{})
	releaseA := make(chan struct{})
	var mu sync.Mutex
	remoteB := []bool{}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body := string(raw)
		if strings.Contains(r.URL.Path, "/rm-a") {
			close(aStarted)
			<-releaseA
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"rm-a","isRead":true}`))
			return
		}
		if strings.Contains(r.URL.Path, "/rm-b") {
			mu.Lock()
			remoteB = append(remoteB, strings.Contains(body, `"isRead":true`))
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"rm-b"}`))
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	acc := Account{ID: "acc-p1-intent", Label: "意图版本", Email: "intent@example.com", Provider: ProviderExchangeGraph, Endpoint: srv.URL, AuthMode: "token"}
	svc, store, _ := newUnreadTestService(t, acc, &AccountSecret{AccessToken: "fake-token"}, &GraphClient{httpClient: srv.Client()})
	inbox := Folder{ID: "fld-p1-intent", AccountID: acc.ID, RemoteID: "r-inbox", DisplayName: "收件箱", FolderType: "inbox", UnreadCount: 2, TotalCount: 2}
	_ = store.UpsertFolders([]Folder{inbox})
	_ = store.UpsertMessageSummaries([]MessageSummary{
		{ID: "msg-a", AccountID: acc.ID, FolderID: inbox.ID, RemoteID: "rm-a", Subject: "A", ReceivedAt: 2, IsRead: false},
		{ID: "msg-b", AccountID: acc.ID, FolderID: inbox.ID, RemoteID: "rm-b", Subject: "B", ReceivedAt: 1, IsRead: false},
	})

	batchDone := make(chan error, 1)
	go func() {
		batchDone <- svc.BatchSetRead(context.Background(), BatchReadInput{
			MessageIDs: []string{"msg-a", "msg-b"},
			IsRead:     true,
		})
	}()
	<-aStarted
	// 批量已先提交 A/B 本地状态（unread=0），此时单封把 B 标回未读并立即完成
	if err := svc.SetMessageRead(context.Background(), "msg-b", false); err != nil {
		t.Fatalf("单封标回 B 未读失败：%v", err)
	}
	close(releaseA)
	if err := <-batchDone; err != nil {
		t.Fatalf("批量标读返回意外错误：%v", err)
	}
	if b, _ := store.GetMessageSummary("msg-b"); b.IsRead {
		t.Fatalf("旧批次不得把已被新意图标回未读的 B 覆写为已读")
	}
	if f, _ := store.GetFolder(inbox.ID); f.UnreadCount != 1 {
		t.Fatalf("最终收件箱未读数应为 1，实际 %d", f.UnreadCount)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(remoteB) != 1 || remoteB[0] != false {
		t.Fatalf("B 远端只应收到新意图 false，不得再被旧批次写成 true，实际 %v", remoteB)
	}
}

// TestP1SyncAccountArchivedRemoteAlreadyReadDoesNotZeroVisibleUnread 对抗复现 P1-2：
// 服务器初始 2 未读（A、B），本地归档 A（显示 1）→ 另一端先把 A 标已读（服务器 unread=1、A.isRead=true、B.isRead=false）
// → 整账号同步后断言 A 已读且角标仍为 1 → 取消归档 A 仍为 1。对照组：另一端未读 A 时保持 1、取消归档变 2。
func TestP1SyncAccountArchivedRemoteAlreadyReadDoesNotZeroVisibleUnread(t *testing.T) {
	var serverUnread atomic.Int64
	var aRemoteRead atomic.Bool
	serverUnread.Store(2)
	aRemoteRead.Store(false)

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "/mailFolders/inbox"):
			_, _ = w.Write([]byte(`{"id":"g-inbox"}`))
		case strings.Contains(r.URL.Path, "/mailFolders") && !strings.Contains(r.URL.Path, "/messages"):
			_, _ = fmt.Fprintf(w, `{"value":[{"id":"g-inbox","displayName":"Inbox","unreadItemCount":%d,"totalItemCount":20}]}`, serverUnread.Load())
		case strings.Contains(r.URL.Path, "/messages"):
			_, _ = fmt.Fprintf(w, `{"value":[
				{"id":"ga","subject":"A","receivedDateTime":"2026-12-15T10:00:00Z","isRead":%t,"from":{"emailAddress":{"name":"发件人","address":"sender@example.com"}}},
				{"id":"gb","subject":"B","receivedDateTime":"2026-12-15T09:00:00Z","isRead":false,"from":{"emailAddress":{"name":"发件人","address":"sender@example.com"}}}
			]}`, aRemoteRead.Load())
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()

	acc := Account{ID: "acc-p1-arch", Label: "归档同步", Email: "arch@example.com", Provider: ProviderExchangeGraph, Endpoint: srv.URL, AuthMode: "token", SyncWindowDays: 30}
	svc, store, _ := newUnreadTestService(t, acc, &AccountSecret{AccessToken: "fake-token"}, &GraphClient{httpClient: srv.Client()})
	if _, err := svc.SyncAccount(context.Background(), acc.ID); err != nil {
		t.Fatalf("初始同步失败：%v", err)
	}
	inboxID := folderLocalID(acc.ID, "g-inbox")
	msgAID := messageLocalID(acc.ID, "ga")
	if f, _ := store.GetFolder(inboxID); f.UnreadCount != 2 {
		t.Fatalf("初始同步后期望 2，实际 %d", f.UnreadCount)
	}
	// 本地归档未读 A → 角标 1
	if err := svc.SetLocalArchived(msgAID, true); err != nil {
		t.Fatalf("归档 A 失败：%v", err)
	}
	if f, _ := store.GetFolder(inboxID); f.UnreadCount != 1 {
		t.Fatalf("归档 A 后期望 1，实际 %d", f.UnreadCount)
	}

	// 对照组：另一端仍未读 A → 同步保持 1 → 取消归档恢复 2 → 再归档回 1
	if _, err := svc.SyncAccount(context.Background(), acc.ID); err != nil {
		t.Fatalf("对照组同步失败：%v", err)
	}
	if f, _ := store.GetFolder(inboxID); f.UnreadCount != 1 {
		t.Fatalf("对照组另一端未读 A 时同步应保持 1，实际 %d", f.UnreadCount)
	}
	if err := svc.SetLocalArchived(msgAID, false); err != nil {
		t.Fatalf("取消归档失败：%v", err)
	}
	if f, _ := store.GetFolder(inboxID); f.UnreadCount != 2 {
		t.Fatalf("对照组取消归档未读 A 应恢复为 2，实际 %d", f.UnreadCount)
	}
	if err := svc.SetLocalArchived(msgAID, true); err != nil {
		t.Fatalf("再次归档 A 失败：%v", err)
	}

	// 核心反例：另一端先把 A 标为已读（服务器 unread=1、A.isRead=true、B.isRead=false）
	serverUnread.Store(1)
	aRemoteRead.Store(true)
	if _, err := svc.SyncAccount(context.Background(), acc.ID); err != nil {
		t.Fatalf("同步失败：%v", err)
	}
	if m, _ := store.GetMessageSummary(msgAID); !m.IsRead {
		t.Fatalf("同步后 A 应更新为已读")
	}
	if f, _ := store.GetFolder(inboxID); f.UnreadCount != 1 {
		t.Fatalf("另一端已读 A 后不得把可见未读 B 错扣到 0，期望 1 实际 %d", f.UnreadCount)
	}
	if err := svc.SetLocalArchived(msgAID, false); err != nil {
		t.Fatalf("取消归档已读 A 失败：%v", err)
	}
	if f, _ := store.GetFolder(inboxID); f.UnreadCount != 1 {
		t.Fatalf("取消归档已读 A 后角标应仍为 1，实际 %d", f.UnreadCount)
	}
}

// TestP1DualEWSFallbackEASDoesNotOverwriteAuthoritativeCounts 对抗复现 P1-3：
// 真实本地 TLS/WBXML EAS 服务返回 1 封已读邮件；双通道 EWS 账号 EWS 不可达触发回退 EAS 成功（SyncedCount=1），
// 断言原有 EWS 权威统计 unread=12, total=50 绝不被覆盖为 0/1。
func TestP1DualEWSFallbackEASDoesNotOverwriteAuthoritativeCounts(t *testing.T) {
	easSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cmd := r.URL.Query().Get("Cmd")
		raw, _ := io.ReadAll(r.Body)
		tree, _ := wbxmlDecode(raw)
		writeWB := func(node *wbNode) {
			b, _ := wbxmlEncode(node)
			w.Header().Set("Content-Type", "application/vnd.ms-sync.wbxml")
			_, _ = w.Write(b)
		}
		switch cmd {
		case "FolderSync":
			writeWB(wbElem(cpFolderHierarchy, "FolderSync",
				wbText(cpFolderHierarchy, "Status", "1"),
				wbText(cpFolderHierarchy, "SyncKey", "1"),
				wbElem(cpFolderHierarchy, "Changes",
					wbElem(cpFolderHierarchy, "Add",
						wbText(cpFolderHierarchy, "ServerId", "17"),
						wbText(cpFolderHierarchy, "ParentId", "0"),
						wbText(cpFolderHierarchy, "DisplayName", "收件箱"),
						wbText(cpFolderHierarchy, "Type", "2"),
					),
				),
			))
		case "Sync":
			col := tree.child("Collections").child("Collection")
			reqSK := strings.TrimSpace(col.childText("SyncKey"))
			if reqSK == "0" {
				writeWB(wbElem(cpAirSync, "Sync",
					wbElem(cpAirSync, "Collections",
						wbElem(cpAirSync, "Collection",
							wbText(cpAirSync, "SyncKey", "1"),
							wbText(cpAirSync, "CollectionId", "17"),
							wbText(cpAirSync, "Status", "1"),
						),
					),
				))
				return
			}
			if reqSK == "2" {
				writeWB(wbElem(cpAirSync, "Sync", wbElem(cpAirSync, "Collections", wbElem(cpAirSync, "Collection",
					wbText(cpAirSync, "SyncKey", "3"), wbText(cpAirSync, "CollectionId", "17"), wbText(cpAirSync, "Status", "1"),
					wbElem(cpAirSync, "Commands", wbElem(cpAirSync, "Add", wbText(cpAirSync, "ServerId", "17:2"),
						wbElem(cpAirSync, "ApplicationData", wbText(cpEmail, "Subject", "更早未读邮件"),
							wbText(cpEmail, "From", "sender@example.test"), wbText(cpEmail, "DateReceived", "2026-10-01T10:00:00.000Z"), wbText(cpEmail, "Read", "0")),
					)),
				))))
				return
			}
			writeWB(wbElem(cpAirSync, "Sync",
				wbElem(cpAirSync, "Collections",
					wbElem(cpAirSync, "Collection",
						wbText(cpAirSync, "SyncKey", "2"),
						wbElem(cpAirSync, "MoreAvailable"),
						wbText(cpAirSync, "CollectionId", "17"),
						wbText(cpAirSync, "Status", "1"),
						wbElem(cpAirSync, "Commands",
							wbElem(cpAirSync, "Add",
								wbText(cpAirSync, "ServerId", "17:1"),
								wbElem(cpAirSync, "ApplicationData",
									wbText(cpEmail, "Subject", "窗口已读邮件"),
									wbText(cpEmail, "From", "sender@example.com"),
									wbText(cpEmail, "DateReceived", "2026-12-15T10:00:00.000Z"),
									wbText(cpEmail, "Read", "1"),
								),
							),
						),
					),
				),
			))
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer easSrv.Close()

	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	defer store.Close()

	acc := Account{
		ID:                  "acc-p1-dual-wb",
		Label:               "双通道WBXML",
		Email:               "dual@example.com",
		Provider:            ProviderExchangeEWS,
		Endpoint:            "https://127.0.0.1:1/EWS/Exchange.asmx",
		EASFallbackEndpoint: easSrv.URL + "/Microsoft-Server-ActiveSync",
		AuthMode:            "basic",
		SyncWindowDays:      30,
	}
	_ = store.UpsertAccount(acc)
	inbox := Folder{ID: "fld-p1-dual-inbox", AccountID: acc.ID, RemoteID: "ews-inbox-id", EASRemoteID: "17", DisplayName: "收件箱", FolderType: "inbox", UnreadCount: 12, TotalCount: 50}
	_ = store.UpsertFolders([]Folder{inbox})
	// 显式标记已有 EWS 权威统计基准
	_, _, _ = store.CommitFolderUnreadObservation(acc.ID, inbox.ID, inbox.RemoteID, 12, 50, time.Now().UnixNano(), nil)

	creds := newCredentialStoreWithBackend(newMemorySecretBackend())
	_ = creds.SaveAccountSecret(acc.ID, AccountSecret{AuthMode: "basic", Username: "dual@example.com", Password: "secret"})
	svc := &MailService{store: store, creds: creds, ewsClient: newEWSClient(nil), easClient: newEASClient(easSrv.Client())}

	res, err := svc.SyncAccount(context.Background(), acc.ID)
	if err != nil || res.SyncedCount != 1 {
		t.Fatalf("双通道回退 EAS SyncAccount 应成功同步 1 封，实际 synced=%d err=%v", res.SyncedCount, err)
	}
	if f, _ := store.GetFolder(inbox.ID); f.UnreadCount != 12 || f.TotalCount != 50 {
		t.Fatalf("SyncAccount 回退 EAS 绝不得把 EWS 权威 12/50 覆盖为窗口统计，实际 %d/%d", f.UnreadCount, f.TotalCount)
	}
	res2, err := svc.SyncFolder(context.Background(), acc.ID, inbox.ID)
	if err != nil || res2.SyncedCount != 1 {
		t.Fatalf("双通道回退 EAS SyncFolder 应成功同步 1 封，实际 synced=%d err=%v", res2.SyncedCount, err)
	}
	if f, _ := store.GetFolder(inbox.ID); f.UnreadCount != 12 || f.TotalCount != 50 {
		t.Fatalf("SyncFolder 回退 EAS 绝不得把 EWS 权威 12/50 覆盖为窗口统计，实际 %d/%d", f.UnreadCount, f.TotalCount)
	}
	older, err := svc.LoadOlderMessages(context.Background(), acc.ID, inbox.ID)
	if err != nil || older.SyncedCount != 1 {
		t.Fatalf("EAS 历史翻页应确实入库一封新邮件，实际 %+v %v", older, err)
	}
	if f, _ := store.GetFolder(inbox.ID); f.UnreadCount != 12 || f.TotalCount != 50 {
		t.Fatalf("EAS 历史翻页绝不得改写权威 12/50，实际 %d/%d", f.UnreadCount, f.TotalCount)
	}
}

// TestP2SearchLocalAndIMAPDeleteGuardAndEWSMissingItem 覆盖 P2-2/P2-3/P2-7。
func TestP2SearchLocalAndIMAPDeleteGuardAndEWSMissingItem(t *testing.T) {
	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	defer store.Close()
	acc := Account{ID: "acc-p2-guard", Label: "回归", Email: "g@example.com", Provider: ProviderIMAP, Endpoint: "imaps://imap.example.com:993"}
	_ = store.UpsertAccount(acc)
	inbox := Folder{ID: "f-p2-in", AccountID: acc.ID, RemoteID: "INBOX", DisplayName: "收件箱", FolderType: "inbox", UnreadCount: 1, TotalCount: 1}
	target := Folder{ID: "f-p2-dst", AccountID: acc.ID, RemoteID: "Done", DisplayName: "已完成", FolderType: "custom", UnreadCount: 0, TotalCount: 0}
	_ = store.UpsertFolders([]Folder{inbox, target})
	_ = store.UpsertMessageSummaries([]MessageSummary{
		{ID: "rs-1", AccountID: acc.ID, FolderID: inbox.ID, RemoteID: "r-rs-1", Subject: "历史检索关键字", ReceivedAt: 1, IsRead: false, Source: "remote-search"},
		{ID: "mv-1", AccountID: acc.ID, FolderID: target.ID, RemoteID: "imap:1:2:Done", Subject: "已重绑", ReceivedAt: 2, IsRead: false},
	})

	// P2-7: SearchLocal 保留真实 source='remote-search'
	matches, err := store.SearchLocal(acc.ID, "历史检索关键字", 10)
	if err != nil || len(matches) != 1 || matches[0].Source != "remote-search" {
		t.Fatalf("SearchLocal 必须保留真实 source='remote-search'，实际 %+v err=%v", matches, err)
	}

	// P2-3: 源夹对账 DeleteMessageLocalIfInFolder 不误删已重绑到目标夹的主键行
	if err := store.DeleteMessageLocalIfInFolder("mv-1", inbox.ID); err != nil {
		t.Fatalf("DeleteMessageLocalIfInFolder 不应报错：%v", err)
	}
	if _, err := store.GetMessageSummary("mv-1"); err != nil {
		t.Fatalf("已重绑到目标夹的邮件不得被源夹对账误删：%v", err)
	}

	// P2-2: EWS MoveMessages 请求 [A, B] 仅返回 A 时必须返回缺项错误
	ewsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/xml; charset=utf-8")
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="utf-8"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types"><s:Body><m:MoveItemResponse><m:ResponseMessages><m:MoveItemResponseMessage ResponseClass="Success"><m:Items><t:Message><t:ItemId Id="new-a"/></t:Message></m:Items></m:MoveItemResponseMessage></m:ResponseMessages></m:MoveItemResponse></s:Body></s:Envelope>`))
	}))
	defer ewsSrv.Close()
	ewsClient := newEWSClient(ewsSrv.Client().Transport)
	idMap, err := ewsClient.MoveMessages(context.Background(), ewsSrv.URL, EWSAuthBasic, "u", "p", []string{"old-a", "old-b"}, "dst-fld")
	if err == nil {
		t.Fatalf("EWS MoveMessages 缺项响应必须返回错误")
	}
	if len(idMap) != 0 {
		t.Fatalf("期望仅保留已确认成功的 old-a -> new-a，实际 %+v", idMap)
	}
}
