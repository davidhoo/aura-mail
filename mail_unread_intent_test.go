package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestReadIntentSurvivesConcurrentSyncAndRepeatedOfflineWrite(t *testing.T) {
	for _, offline := range []bool{false, true} {
		t.Run(fmt.Sprint(offline), func(t *testing.T) {
			entered, release := make(chan struct{}), make(chan struct{})
			var once, releaseOnce sync.Once
			unblock := func() { releaseOnce.Do(func() { close(release) }) }
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodPatch:
					once.Do(func() { close(entered); <-release })
					if offline {
						w.WriteHeader(503)
					} else {
						w.WriteHeader(204)
					}
				case strings.HasSuffix(r.URL.Path, "/$batch"):
					_, _ = io.WriteString(w, `{"responses":[{"id":"1","status":200,"body":{"id":"a","parentFolderId":"in","isRead":false}}]}`)
				case strings.HasSuffix(r.URL.Path, "/mailFolders/inbox"):
					_, _ = io.WriteString(w, `{"id":"in"}`)
				case strings.HasSuffix(r.URL.Path, "/mailFolders/in"):
					_, _ = io.WriteString(w, `{"id":"in","unreadItemCount":1,"totalItemCount":20}`)
				case strings.HasSuffix(r.URL.Path, "/messages"):
					_, _ = io.WriteString(w, `{"value":[{"id":"a","isRead":false,"receivedDateTime":"2026-12-20T09:00:00Z"}]}`)
				default:
					_, _ = io.WriteString(w, `{"value":[{"id":"in","displayName":"Inbox","unreadItemCount":1,"totalItemCount":20}]}`)
				}
			}))
			defer server.Close()
			defer unblock()
			acc := Account{ID: "read-test", Provider: ProviderExchangeGraph, Endpoint: server.URL, AuthMode: "token", SyncWindowDays: 30}
			svc, store, _ := newUnreadTestService(t, acc, &AccountSecret{AccessToken: "fixture-token"}, newGraphClient(server.Client()))
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
			defer cancel()
			if _, err := svc.SyncAccount(ctx, acc.ID); err != nil {
				t.Fatal(err)
			}
			id := messageLocalID(acc.ID, "a")
			first := make(chan error, 1)
			go func() { first <- svc.SetMessageRead(ctx, id, true) }()
			select {
			case <-entered:
			case <-ctx.Done():
				t.Fatal("写回未开始")
			}
			var second chan error
			if offline {
				second = make(chan error, 1)
				go func() { second <- svc.SetMessageRead(ctx, id, true) }()
				for store.GetReadIntentVersion(id) < 2 {
					select {
					case <-ctx.Done():
						t.Fatal("第二次提交超时")
					case <-time.After(time.Millisecond):
					}
				}
			}
			if _, err := svc.SyncAccount(ctx, acc.ID); err != nil {
				t.Fatal(err)
			}
			unblock()
			if err := <-first; err != nil {
				t.Fatal(err)
			}
			if offline {
				if err := <-second; err == nil {
					t.Fatal("应返回远端失败")
				}
			}
			m, err := store.GetMessageSummary(id)
			if err != nil || !m.IsRead || store.GetInboxUnreadCount() != 0 {
				t.Fatalf("读态与未读数不一致：%t/%d，%v", m.IsRead, store.GetInboxUnreadCount(), err)
			}
			tasks, err := store.ListAllPendingStatusWrites(acc.ID)
			if err != nil {
				t.Fatal(err)
			}
			if offline {
				if len(tasks) != 1 {
					t.Fatal("应保留最新一项")
				}
				p, err := decodeOutboxBoolPayload(tasks[0].PayloadJSON)
				if err != nil || !p.BaseKnown || p.BaseValue || p.IntentVersion != 2 {
					t.Fatalf("待写基准不正确：%+v %v", p, err)
				}
			} else if len(tasks) != 0 {
				t.Fatal("成功确认未出队")
			}
		})
	}
}

func TestOlderReadIntentCannotBorrowNewVersion(t *testing.T) {
	acc := Account{ID: "read-order", Provider: ProviderExchangeGraph}
	_, s, _ := newUnreadTestService(t, acc, nil, nil)
	if err := s.UpsertFolders([]Folder{{ID: "in", RemoteID: "in", AccountID: acc.ID, FolderType: "inbox", UnreadCount: 1}}); err != nil {
		t.Fatal(err)
	}
	row := MessageSummary{ID: "a", RemoteID: "remote-a", AccountID: acc.ID, FolderID: "in"}
	if err := s.UpsertMessageSummaries([]MessageSummary{row}); err != nil {
		t.Fatal(err)
	}
	a, err := s.commitReadIntent(row.ID, "in", true, true, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, rev, ok, err := s.pendingReadIntent(row.ID, a.IntentVer)
	if !ok || err != nil {
		t.Fatal("缺少第一项写回")
	}
	b, err := s.commitReadIntent(row.ID, "in", false, true, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, ok, err := s.pendingReadIntent(row.ID, a.IntentVer); ok || err != nil {
		t.Fatal("旧版本不应可消费")
	}
	if err := s.completeReadIntent(row.ID, true, a.IntentVer, rev, time.Now().UnixNano()); err != nil {
		t.Fatal(err)
	}
	p, rev, ok, err := s.pendingReadIntent(row.ID, b.IntentVer)
	if !ok || err != nil || p.Value || !p.BaseValue {
		t.Fatalf("较新任务被错误清理：%+v %t %v", p, ok, err)
	}
	row.Source = "remote-search"
	row.IsRead = true
	if err := s.UpsertMessageSummaries([]MessageSummary{row}); err != nil {
		t.Fatal(err)
	}
	if m, _ := s.GetMessageSummary(row.ID); m.IsRead {
		t.Fatal("远端搜索覆盖待写读态")
	}
	if err := s.completeReadIntent(row.ID, false, b.IntentVer, rev, time.Now().UnixNano()); err != nil {
		t.Fatal(err)
	}
	if tasks, _ := s.ListAllPendingStatusWrites(acc.ID); len(tasks) != 0 || s.GetInboxUnreadCount() != 1 {
		t.Fatal("任务确认未正确清理")
	}
}

func TestEASMoveConfirmationIsScopedToSource(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		req, err := wbxmlDecode(raw)
		if err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		moves := req.children("Move")
		if len(moves) != 1 {
			t.Errorf("重复 ServerId 必须拆成不同源夹的请求")
			w.WriteHeader(400)
			return
		}
		folder := moves[0].childText("SrcFldId")
		var response []*wbNode
		switch folder {
		case "first", "duplicate-destination":
			response = append(response, wbElem(cpMove, "Response", wbText(cpMove, "SrcMsgId", "same"), wbText(cpMove, "DstMsgId", "new"), wbText(cpMove, "Status", "3")))
		case "second":
			response = append(response, wbElem(cpMove, "Response", wbText(cpMove, "SrcMsgId", "same"), wbText(cpMove, "Status", "1")))
		case "same-folder":
			response = append(response, wbElem(cpMove, "Response", wbText(cpMove, "SrcMsgId", "same"), wbText(cpMove, "Status", "4")))
		}
		data, e := wbxmlEncode(wbElem(cpMove, "MoveItems", response...))
		if e != nil {
			t.Error(e)
		}
		_, _ = w.Write(data)
	}))
	defer server.Close()
	client := newEASClient(server.Client())
	request := func(folders ...string) (map[string]string, error) {
		items := make([]struct{ SrcMsgID, SrcFldID string }, 0, len(folders))
		for _, f := range folders {
			items = append(items, struct{ SrcMsgID, SrcFldID string }{"same", f})
		}
		return client.MoveMessages(context.Background(), server.URL, "fixture", "fixture", "device", "14.1", "0", items, "target", nil)
	}
	result, err := request("first", "second")
	if err == nil || len(result) != 1 || result[easMoveKey("first", "same")] != "new" {
		t.Fatalf("跨夹响应串绑：%v %v", result, err)
	}
	if result, err = request("first", "duplicate-destination"); err == nil || len(result) != 0 {
		t.Fatalf("歧义目标不得提交：%v %v", result, err)
	}
	if result, err = request("missing"); err == nil || len(result) != 0 {
		t.Fatalf("缺项不得算成功：%v %v", result, err)
	}
	if result, err = request("same-folder"); err != nil || len(result) != 0 {
		t.Fatalf("同夹不得产生移动：%v %v", result, err)
	}
}

func TestUnreadSchemaMigrationPreservesUnknownLegacyCounts(t *testing.T) {
	dir := t.TempDir()
	store, err := openMailStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	acc := Account{ID: "legacy", Provider: ProviderExchangeEWS}
	if err = store.UpsertAccount(acc); err != nil {
		t.Fatal(err)
	}
	f := Folder{ID: "in", AccountID: acc.ID, RemoteID: "in", FolderType: "inbox", UnreadCount: 1, TotalCount: 2}
	if err = store.UpsertFolders([]Folder{f}); err != nil {
		t.Fatal(err)
	}
	if err = store.UpsertMessageSummaries([]MessageSummary{{ID: "a", RemoteID: "a", AccountID: acc.ID, FolderID: f.ID, IsRead: true}, {ID: "b", RemoteID: "b", AccountID: acc.ID, FolderID: f.ID, IsRead: true}}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`DROP TRIGGER messages_read_revision_insert; DROP TRIGGER messages_read_revision_update`); err != nil {
		t.Fatal(err)
	}
	for _, column := range []struct{ table, name string }{{"messages", "read_state_revision"}, {"messages", "read_intent_ver"}, {"messages", "read_ack_ns"}, {"messages", "read_local_only"}, {"messages", "count_remote_absent"}, {"folders", "counts_source"}, {"folders", "server_unread_count"}, {"folders", "counts_observed_ns"}} {
		if _, err = store.db.Exec("ALTER TABLE " + column.table + " DROP COLUMN " + column.name); err != nil {
			t.Fatal(err)
		}
	}
	if err = store.Close(); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		store, err = openMailStore(dir)
		if err != nil {
			t.Fatal(err)
		}
		svc := &MailService{store: store}
		svc.healStoredUnreadCountsOnStartup()
		got, err := store.GetFolder(f.ID)
		if err != nil || got.UnreadCount != 1 || got.TotalCount != 2 {
			t.Fatalf("旧库统计被误改：%+v %v", got, err)
		}
		if err = store.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestEASSoftDeleteKeepsConfirmedTrashUnread(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("Cmd") != "MoveItems" {
			t.Error("只应发起一次软删除移动")
			w.WriteHeader(400)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		request, err := wbxmlDecode(raw)
		if err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		move := request.child("Move")
		if move == nil || move.childText("DstFldId") != "trash" || move.childText("SrcMsgId") != "in:1" {
			t.Error("软删除的源或目标身份不符")
			w.WriteHeader(400)
			return
		}
		response, err := wbxmlEncode(wbElem(cpMove, "MoveItems", wbElem(cpMove, "Response", wbText(cpMove, "SrcMsgId", "in:1"), wbText(cpMove, "DstMsgId", "trash:1"), wbText(cpMove, "Status", "3"))))
		if err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		_, _ = w.Write(response)
	}))
	defer server.Close()
	acc := Account{ID: "test-eas-trash", Provider: ProviderExchangeEAS, AuthMode: "basic", Endpoint: server.URL}
	svc, store, _ := newUnreadTestService(t, acc, &AccountSecret{Username: "fixture", Password: "fixture", DeviceID: "fixture", ProtocolVersion: "14.1"}, nil)
	svc.easClient = newEASClient(server.Client())
	if err := store.UpsertFolders([]Folder{{ID: "in", RemoteID: "in", AccountID: acc.ID, FolderType: "inbox", UnreadCount: 1}, {ID: "trash", RemoteID: "trash", AccountID: acc.ID, FolderType: "deleted"}}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertMessageSummaries([]MessageSummary{{ID: "a", AccountID: acc.ID, FolderID: "in", RemoteID: "in:1", EASRemoteID: "in:1"}}); err != nil {
		t.Fatal(err)
	}
	if err := svc.DeleteMessage(context.Background(), "a"); err != nil {
		t.Fatal(err)
	}
	store.RecalculateFolderUnreadCount("trash")
	f, err := store.GetFolder("trash")
	if err != nil || f.UnreadCount != 1 {
		t.Fatalf("废纸篓重算后应保留未读：%+v %v", f, err)
	}
	m, err := store.GetMessageSummary("a")
	if err != nil || m.FolderID != "trash" || m.EASRemoteID != "trash:1" {
		t.Fatalf("未保留已确认迁移的邮件：%+v %v", m, err)
	}
}

func TestRemoteAbsentMessageDoesNotDecrementSourceOnDeleteOrMove(t *testing.T) {
	for _, tc := range []struct {
		name         string
		targetUnread int
		apply        func(*MailStore) error
	}{
		{"软删除", 1, func(s *MailStore) error {
			res, err := s.DeleteMessageLocalAtomic("m1", "target", true)
			if err == nil && (!res.Found || res.SourceChanged || !res.TargetChanged) {
				return fmt.Errorf("软删除增量不符：%+v", res)
			}
			return err
		}},
		{"移动并改绑", 1, func(s *MailStore) error {
			res, err := s.MoveMessageLocalDualAtomic("m1", "target", "new-id", false)
			if err == nil && (!res.Moved || res.SourceDelta != 0 || res.TargetDelta != 1) {
				return fmt.Errorf("移动增量不符：%+v", res)
			}
			return err
		}},
		{"IMAP 有目标 UID", 1, func(s *MailStore) error {
			res, err := s.MoveAndRebindMessageLocalAtomic("account", "m1", "target", "imap:2:1:目标")
			if err == nil && (!res.Moved || res.PendingRebind || res.SourceDelta != 0 || res.TargetDelta != 1) {
				return fmt.Errorf("IMAP 重绑增量不符：%+v", res)
			}
			return err
		}},
		{"IMAP 无目标 UID", 0, func(s *MailStore) error {
			res, err := s.MoveAndRebindMessageLocalAtomic("account", "m1", "target", "")
			if err == nil && (!res.Moved || !res.PendingRebind || res.SourceDelta != 0 || res.TargetDelta != 0) {
				return fmt.Errorf("IMAP 待重绑增量不符：%+v", res)
			}
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			acc := Account{ID: "account", Provider: ProviderIMAP}
			_, store, _ := newUnreadTestService(t, acc, nil, nil)
			if err := store.UpsertFolders([]Folder{
				{ID: "source", AccountID: acc.ID, RemoteID: "INBOX", FolderType: "inbox"},
				{ID: "target", AccountID: acc.ID, RemoteID: "目标"},
			}); err != nil {
				t.Fatal(err)
			}
			if err := store.UpsertMessageSummaries([]MessageSummary{
				{ID: "m1", AccountID: acc.ID, FolderID: "source", RemoteID: "imap:1:1:INBOX", LocalArchived: true},
				{ID: "m2", AccountID: acc.ID, FolderID: "source", RemoteID: "imap:1:2:INBOX"},
			}); err != nil {
				t.Fatal(err)
			}
			// 远端快照只剩 m2；m1 保留本地缓存，但取消归档也不计入源夹。
			committed, _, err := store.CommitFolderUnreadObservation(acc.ID, "source", "INBOX", 1, 1, time.Now().UnixNano(), map[string]folderRemoteUnreadState{
				"imap:1:1:INBOX": folderRemoteAbsent,
			})
			if err != nil || !committed {
				t.Fatalf("应提交排除 m1 的远端统计：%t %v", committed, err)
			}
			if _, err := store.SetLocalArchivedAtomic("m1", false); err != nil {
				t.Fatal(err)
			}
			if err := tc.apply(store); err != nil {
				t.Fatal(err)
			}
			if got := store.GetInboxUnreadCount(); got != 1 {
				t.Fatalf("源夹应仍保留 m2 的一封未读，实际 %d", got)
			}
			if folder, err := store.GetFolder("target"); err != nil || folder.UnreadCount != tc.targetUnread {
				t.Fatalf("目标未读应为 %d，实际 %d：%v", tc.targetUnread, folder.UnreadCount, err)
			}
		})
	}
}
