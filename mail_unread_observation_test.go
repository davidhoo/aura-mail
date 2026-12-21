package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestGraphSyncFolderUnreadUsesOutOfPageEvidence(t *testing.T) {
	var folderReads, batchReads atomic.Int32
	var mode atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1.0/me/mailFolders/folder/messages":
			_, _ = fmt.Fprint(w, `{"value":[]}`)
		case "/v1.0/me/mailFolders/folder":
			n := folderReads.Add(1)
			if mode.Load() == 2 && n%2 == 0 {
				_, _ = fmt.Fprint(w, `{"id":"folder","unreadItemCount":9,"totalItemCount":30}`)
				return
			}
			_, _ = fmt.Fprint(w, `{"id":"folder","unreadItemCount":7,"totalItemCount":30}`)
		case "/v1.0/$batch":
			batchReads.Add(1)
			var request struct {
				Requests []struct{ ID, Method, URL string }
			}
			if r.Method != "POST" || json.NewDecoder(r.Body).Decode(&request) != nil || len(request.Requests) != 3 {
				t.Error("必须只发一次批量只读请求核验三个候选")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			var responses []map[string]any
			for _, req := range request.Requests {
				id, _, _ := strings.Cut(strings.TrimPrefix(req.URL, "/me/messages/"), "?")
				resp := map[string]any{"id": req.ID, "status": http.StatusOK}
				if req.Method != "GET" || !strings.HasSuffix(req.URL, "?$select=id,isRead,parentFolderId") {
					t.Errorf("批查必须仅请求身份与读态属性，收到 %q %q", req.Method, req.URL)
				}
				switch id {
				case "old-archived":
					resp["body"] = map[string]any{"id": id, "parentFolderId": "folder", "isRead": true}
				case "old-intent":
					resp["body"] = map[string]any{"id": id, "parentFolderId": "folder", "isRead": false}
				case "old-moved":
					resp["body"] = map[string]any{"id": id, "parentFolderId": "other", "isRead": true}
					if mode.Load() == 1 {
						resp["status"] = http.StatusTooManyRequests
						resp["body"] = nil
					}
				default:
					t.Errorf("批查了无关候选 %q", id)
				}
				responses = append([]map[string]any{resp}, responses...) // Graph 响应顺序独立于请求顺序。
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"responses": responses})
		default:
			t.Errorf("收到非预期请求：%s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	acc := Account{ID: "test-graph-observation", Label: "统计回归", Email: "reader@example.test", Provider: ProviderExchangeGraph, Endpoint: server.URL, AuthMode: "token", SyncWindowDays: 30}
	svc, store, _ := newUnreadTestService(t, acc, &AccountSecret{AccessToken: "fixture-token"}, newGraphClient(server.Client()))
	folder := Folder{ID: "folder-local", AccountID: acc.ID, RemoteID: "folder", UnreadCount: 12, TotalCount: 50}
	if err := store.UpsertFolders([]Folder{folder}); err != nil {
		t.Fatal(err)
	}
	for _, item := range []MessageSummary{
		{ID: "a", RemoteID: "old-archived", LocalArchived: true, IsRead: false},
		{ID: "b", RemoteID: "old-intent", IsRead: true},
		{ID: "c", RemoteID: "old-moved", IsRead: false},
		{ID: "d", RemoteID: "old-unrelated", IsRead: false},
	} {
		item.AccountID, item.FolderID = acc.ID, folder.ID
		if err := store.UpsertMessageSummaries([]MessageSummary{item}); err != nil {
			t.Fatal(err)
		}
	}
	for _, intent := range []struct {
		id   string
		read bool
	}{{"b", true}, {"c", false}} {
		if _, err := store.UpsertPendingStatusWrite(acc.ID, intent.id, outboxFieldRead, encodeOutboxRead(intent.read, !intent.read), "测试保留任务", time.Now().Add(time.Hour).UnixMilli()); err != nil {
			t.Fatal(err)
		}
	}
	for _, scenario := range []struct {
		mode     int32
		verified bool
		reads    int32
	}{{0, true, 2}, {1, false, 1}, {2, false, 2}} {
		mode.Store(scenario.mode)
		folderReads.Store(0)
		result, err := svc.SyncFolder(context.Background(), acc.ID, folder.ID)
		if err != nil {
			t.Fatal(err)
		}
		if result.SyncedCount != 0 || strings.Contains(result.Message, folderUnreadUnverifiedNote) == scenario.verified {
			t.Fatalf("空页统计状态不符：%+v", result)
		}
		if n := folderReads.Load(); n != scenario.reads {
			t.Fatalf("目录统计观测应为 %d 次，实际 %d", scenario.reads, n)
		}
		f, err := store.GetFolder(folder.ID)
		if err != nil || f.UnreadCount != 6 || f.TotalCount != 30 {
			t.Fatalf("期待提交或保留统计 6/30，实际 %+v，错误 %v", f, err)
		}
	}
	if err := svc.SetLocalArchived("a", false); err != nil {
		t.Fatal(err)
	}
	a, err := store.GetMessageSummary("a")
	if err != nil || !a.IsRead || a.LocalArchived {
		t.Fatalf("页外远端已读应更新缓存且取消归档不改读态：%+v %v", a, err)
	}
	if f, err := store.GetFolder(folder.ID); err != nil || f.UnreadCount != 6 {
		t.Fatalf("取消归档已读项不应增加未读：%+v %v", f, err)
	}
	if n := batchReads.Load(); n != 3 {
		t.Fatalf("期待三轮各一次批查，实际 %d", n)
	}
}

func TestFolderUnreadObservationRejectsOvertakenAck(t *testing.T) {
	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	acc := Account{ID: "test-ack-fence", Label: "统计回归", Email: "reader@example.test", Provider: ProviderExchangeGraph}
	if err := store.UpsertAccount(acc); err != nil {
		t.Fatal(err)
	}
	folder := Folder{ID: "folder-local", AccountID: acc.ID, RemoteID: "folder", UnreadCount: 4, TotalCount: 6}
	if err := store.UpsertFolders([]Folder{folder}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertMessageSummaries([]MessageSummary{{ID: "message", RemoteID: "message", AccountID: acc.ID, FolderID: folder.ID}}); err != nil {
		t.Fatal(err)
	}
	read, err := store.commitReadIntent("message", folder.ID, true, true, time.Now().UnixMilli())
	if err != nil || !read.UnreadChanged {
		t.Fatalf("标读并入队失败：%+v %v", read, err)
	}
	_, revision, ok, err := store.pendingReadIntent("message", read.IntentVer)
	if err != nil || !ok {
		t.Fatalf("待确认读态未入队：%t %v", ok, err)
	}
	started := time.Now().UnixNano()
	if err := store.completeReadIntent("message", true, read.IntentVer, revision, started+1); err != nil {
		t.Fatal(err)
	}
	if _, _, ok, err := store.pendingReadIntent("message", read.IntentVer); err != nil || ok {
		t.Fatalf("确认后未原子出队：%t %v", ok, err)
	}
	committed, changed, err := store.CommitFolderUnreadObservation(acc.ID, folder.ID, folder.RemoteID, 4, 6, started, nil)
	if err != nil || committed || changed {
		t.Fatalf("已被确认写回超越的旧统计不得提交：%t %t %v", committed, changed, err)
	}
	f, err := store.GetFolder(folder.ID)
	if err != nil || f.UnreadCount != 3 {
		t.Fatalf("旧采样覆盖了确认后的本地统计：%+v %v", f, err)
	}
	committed, changed, err = store.CommitFolderUnreadObservation(acc.ID, folder.ID, folder.RemoteID, 2, 6, started+2, nil)
	if err != nil || !committed || !changed {
		t.Fatalf("较新的观测应提交：%t %t %v", committed, changed, err)
	}
}
