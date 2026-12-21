package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
)

func TestOutboxIdempotentMergeAndRevisionCAS(t *testing.T) {
	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开测试数据库失败：%v", err)
	}
	defer store.Close()

	acc := Account{ID: "acc-outbox-cas", Label: "测试", Email: "me@example.test", Provider: ProviderExchangeGraph, Endpoint: "https://graph.example.test", AuthMode: "oauth"}
	_ = store.UpsertAccount(acc)
	folder := Folder{ID: "fld-1", AccountID: acc.ID, RemoteID: "inbox", DisplayName: "收件箱", FolderType: "inbox"}
	_ = store.UpsertFolders([]Folder{folder})
	msg := MessageSummary{ID: "msg-cas-1", AccountID: acc.ID, FolderID: folder.ID, RemoteID: "m1", Subject: "CAS 测试", SenderEmail: "a@example.test"}
	_ = store.UpsertMessageSummaries([]MessageSummary{msg})

	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC).UnixMilli()
	rev1, err := store.UpsertPendingStatusWrite(acc.ID, msg.ID, outboxFieldRead, encodeOutboxBool(true), "net down", now)
	if err != nil || rev1 != 1 {
		t.Fatalf("首次入队失败：rev=%d err=%v", rev1, err)
	}
	rev2, err := store.UpsertPendingStatusWrite(acc.ID, msg.ID, outboxFieldRead, encodeOutboxBool(false), "net down", now)
	if err != nil || rev2 != 2 {
		t.Fatalf("二次覆盖入队失败：rev=%d err=%v", rev2, err)
	}
	rev3, err := store.UpsertPendingStatusWrite(acc.ID, msg.ID, outboxFieldRead, encodeOutboxBool(true), "net down", now)
	if err != nil || rev3 != 3 {
		t.Fatalf("三次覆盖入队失败：rev=%d err=%v", rev3, err)
	}

	items, err := store.ListAllPendingStatusWrites(acc.ID)
	if err != nil || len(items) != 1 || items[0].Revision != 3 {
		t.Fatalf("同 (message_id, field) 应合并为 1 条且 revision=3：%+v err=%v", items, err)
	}

	// 模拟旧 revision 消费完成：CAS 不得误删最新的 revision=3 记录
	if err := store.CompletePendingStatusWriteIfRevision(msg.ID, outboxFieldRead, rev1); err != nil {
		t.Fatalf("CAS 删除报错：%v", err)
	}
	if left, _ := store.ListAllPendingStatusWrites(acc.ID); len(left) != 1 || left[0].Revision != 3 {
		t.Fatalf("旧 revision 完成不应误删新 revision：%+v", left)
	}

	// 匹配最新 revision 才允许删除
	if err := store.CompletePendingStatusWriteIfRevision(msg.ID, outboxFieldRead, rev3); err != nil {
		t.Fatalf("匹配最新 revision 删除失败：%v", err)
	}
	if left, _ := store.ListAllPendingStatusWrites(acc.ID); len(left) != 0 {
		t.Fatalf("队列应已清空：%+v", left)
	}
}

func TestOutboxOfflineQueueAndAutoFlushOnSync(t *testing.T) {
	var failWrites atomic.Bool
	failWrites.Store(true)

	var mu sync.Mutex
	serverRead := false
	serverFlag := "notFlagged"
	serverCats := []string{"旧标签"}
	var gotReads []bool
	var gotFlags []string
	var gotCats [][]string

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "/mailFolders") && !strings.Contains(r.URL.Path, "/messages"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"value": []map[string]any{
					{"id": "inbox-1", "displayName": "收件箱", "unreadItemCount": 1, "totalItemCount": 1, "wellKnownName": "inbox"},
				},
			})
		case strings.Contains(r.URL.Path, "/messages/m-1") && r.Method == http.MethodPatch:
			if failWrites.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":{"message":"temporary unavailable"}}`))
				return
			}
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			if v, ok := body["isRead"].(bool); ok {
				serverRead = v
				gotReads = append(gotReads, v)
			}
			if fl, ok := body["flag"].(map[string]any); ok {
				if st, ok := fl["flagStatus"].(string); ok {
					serverFlag = st
					gotFlags = append(gotFlags, st)
				}
			}
			if cats, ok := body["categories"].([]any); ok {
				next := make([]string, 0, len(cats))
				for _, c := range cats {
					if s, ok := c.(string); ok {
						next = append(next, s)
					}
				}
				serverCats = next
				gotCats = append(gotCats, next)
			}
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "m-1"})
		case strings.Contains(r.URL.Path, "/messages"):
			mu.Lock()
			sr, sf, sc := serverRead, serverFlag, append([]string(nil), serverCats...)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"value": []map[string]any{
					{
						"id":               "m-1",
						"subject":          "离线写回闭环测试",
						"from":             map[string]any{"emailAddress": map[string]any{"name": "同事", "address": "peer@example.test"}},
						"receivedDateTime": "2026-12-20T08:00:00Z",
						"isRead":           sr,
						"flag":             map[string]any{"flagStatus": sf},
						"categories":       sc,
						"bodyPreview":      "测试弱网离线写回",
					},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开测试数据库失败：%v", err)
	}
	defer store.Close()

	creds := newCredentialStoreWithBackend(newMemorySecretBackend())
	acc := Account{
		ID:           "acc-graph-outbox",
		Label:        "Graph 测试",
		Email:        "me@example.test",
		Provider:     ProviderExchangeGraph,
		Endpoint:     srv.URL,
		AuthMode:     "oauth",
		ReadOnlyMode: false,
	}
	_ = store.UpsertAccount(acc)
	_ = creds.SaveAccountSecret(acc.ID, AccountSecret{AuthMode: "oauth", AccessToken: "tok-test"})

	svc := &MailService{
		store:       store,
		creds:       creds,
		graphClient: newGraphClient(srv.Client()),
	}

	ctx := context.Background()
	if _, err := svc.SyncAccount(ctx, acc.ID); err != nil {
		t.Fatalf("首次同步失败：%v", err)
	}
	msgs, _ := svc.ListMessages(MessageListQuery{AccountID: acc.ID, View: "inbox"})
	if len(msgs) != 1 {
		t.Fatalf("期望 1 封邮件，实际 %d", len(msgs))
	}
	msgID := msgs[0].ID

	// 断网/503 期间依次执行已读、星标、分类标签更新：均应本地生效 + 入队 + 返回含「自动重试」提示的错误
	if err := svc.SetMessageRead(ctx, msgID, true); err == nil || !strings.Contains(err.Error(), "自动重试") {
		t.Fatalf("已读失败应入队并提示自动重试，实际：%v", err)
	}
	if starred, err := svc.ToggleLocalStar(ctx, msgID); !starred || err == nil || !strings.Contains(err.Error(), "自动重试") {
		t.Fatalf("星标失败应保留本地 true 并入队：starred=%v err=%v", starred, err)
	}
	if cats, err := svc.UpdateMessageCategories(ctx, msgID, []string{"重要", "待办"}); len(cats) != 2 || err == nil || !strings.Contains(err.Error(), "自动重试") {
		t.Fatalf("分类失败应保留本地新标签并入队：cats=%v err=%v", cats, err)
	}
	if pending, _ := store.ListAllPendingStatusWrites(acc.ID); len(pending) != 3 {
		t.Fatalf("应有 3 条待同步记录，实际：%d %+v", len(pending), pending)
	}

	// 服务器恢复但仍返回旧状态（未读/无星标/旧标签）：触发 SyncAccount 后不得覆盖本地，且结束自动补写清空队列
	failWrites.Store(false)
	if _, err := svc.SyncAccount(ctx, acc.ID); err != nil {
		t.Fatalf("恢复后 SyncAccount 失败：%v", err)
	}

	after, _ := store.GetMessageSummary(msgID)
	if !after.IsRead || !after.LocalStarred || strings.Join(after.Categories, ",") != "重要,待办" {
		t.Fatalf("同步后本地最新状态不得被服务器旧状态覆盖：%+v", after)
	}
	if unread := store.GetInboxUnreadCount(); unread != 0 {
		t.Fatalf("Graph 同步恢复待同步已读状态并补写后未读数应为 0，实际：%d", unread)
	}
	if pending, _ := store.ListAllPendingStatusWrites(acc.ID); len(pending) != 0 {
		t.Fatalf("联网同步后待同步队列应全部清空，实际：%+v", pending)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(gotReads) != 1 || !gotReads[0] || len(gotFlags) != 1 || gotFlags[0] != "flagged" || len(gotCats) != 1 {
		t.Fatalf("服务器未收到完整补写：reads=%v flags=%v cats=%v", gotReads, gotFlags, gotCats)
	}
}

func TestOutboxIMAPCategoriesMergeRemovedFlags(t *testing.T) {
	svc, imapSrv, smtpSrv := newIMAPTestService(t, imapTestCaps())
	imapSrv.append(t, "INBOX", "From: peer@example.test\nTo: me@example.test\nSubject: 标签测试\nMessage-ID: <cat-outbox-1@example.test>\n\nbody\n", imap.Flag("CatA"))
	acc := connectIMAPTestAccount(t, svc, imapSrv, smtpSrv)
	ctx := context.Background()

	msgs, _ := svc.ListMessages(MessageListQuery{AccountID: acc.ID, View: "inbox"})
	if len(msgs) != 1 {
		t.Fatalf("期望 1 封邮件，实际 %d", len(msgs))
	}
	msgID := msgs[0].ID

	// 模拟离线连续改标签：CatA -> CatB -> CatC
	store, _ := svc.ensureStore()
	nowMs := time.Now().UnixMilli()
	_, _ = store.UpsertPendingStatusWrite(acc.ID, msgID, outboxFieldCategories, encodeOutboxCategories([]string{"CatB"}, []string{"CatA"}), "offline", nowMs)
	_, _ = store.UpsertPendingStatusWrite(acc.ID, msgID, outboxFieldCategories, encodeOutboxCategories([]string{"CatC"}, []string{"CatB"}), "offline", nowMs)

	items, _ := store.ListAllPendingStatusWrites(acc.ID)
	if len(items) != 1 {
		t.Fatalf("连续改标签应合并为 1 条记录，实际：%d", len(items))
	}
	payload, err := decodeOutboxCategories(items[0].PayloadJSON)
	if err != nil {
		t.Fatalf("解码分类载荷失败：%v", err)
	}
	removedSet := map[string]bool{}
	for _, r := range payload.Removed {
		removedSet[r] = true
	}
	if !removedSet["CatA"] || !removedSet["CatB"] {
		t.Fatalf("连续改分类的 Removed 集合必须同时保留 CatA 与 CatB，实际：%+v", payload)
	}
	if flushed := svc.flushPendingStatusWrites(ctx, acc.ID); flushed != 1 {
		t.Fatalf("期望补写成功 1 条，实际：%d", flushed)
	}
	after, _ := store.GetMessageSummary(msgID)
	if strings.Join(after.Categories, ",") != "CatC" {
		t.Fatalf("补写后本地标签应为 CatC，实际：%v", after.Categories)
	}
	srvMsgs := imapTestServerMessages(t, imapSrv, "INBOX")
	gotSrv, ok := srvMsgs["<cat-outbox-1@example.test>"]
	if !ok || len(gotSrv.Categories) != 1 || !strings.EqualFold(gotSrv.Categories[0], "CatC") {
		t.Fatalf("补写后服务器端应精确仅保留 CatC（移除 CatA 与 CatB），实际：%v", gotSrv.Categories)
	}
}

func TestBatchSetReadQueuesAllWithoutShortCircuit(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":{"message":"service down"}}`))
	}))
	defer srv.Close()

	store, _ := openMailStore(t.TempDir())
	defer store.Close()
	creds := newCredentialStoreWithBackend(newMemorySecretBackend())
	acc := Account{ID: "acc-batch-outbox", Label: "批量", Email: "me@example.test", Provider: ProviderExchangeGraph, Endpoint: srv.URL, AuthMode: "oauth"}
	_ = store.UpsertAccount(acc)
	_ = creds.SaveAccountSecret(acc.ID, AccountSecret{AuthMode: "oauth", AccessToken: "tok"})
	folder := Folder{ID: "fld-b", AccountID: acc.ID, RemoteID: "inbox", DisplayName: "收件箱", FolderType: "inbox", UnreadCount: 3}
	_ = store.UpsertFolders([]Folder{folder})

	ids := []string{"mb-1", "mb-2", "mb-3"}
	for _, id := range ids {
		_ = store.UpsertMessageSummaries([]MessageSummary{{ID: id, AccountID: acc.ID, FolderID: folder.ID, RemoteID: id, Subject: id, IsRead: false}})
	}

	svc := &MailService{store: store, creds: creds, graphClient: newGraphClient(srv.Client())}
	if err := svc.BatchSetRead(context.Background(), BatchReadInput{MessageIDs: ids, IsRead: true}); err == nil {
		t.Fatalf("批量回写失败应返回错误")
	}
	for _, id := range ids {
		m, _ := store.GetMessageSummary(id)
		if !m.IsRead {
			t.Fatalf("第 1 封失败后不应中断剩余邮件本地标已读：%s", id)
		}
	}
	if pending, _ := store.ListAllPendingStatusWrites(acc.ID); len(pending) != 3 {
		t.Fatalf("3 封邮件应全部入队，实际：%d", len(pending))
	}
}

func TestOutboxNonRetryableAndBackoffDrop(t *testing.T) {
	var status atomic.Int32
	status.Store(http.StatusUnauthorized)

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(int(status.Load()))
		_, _ = w.Write([]byte(`{"error":{"message":"err"}}`))
	}))
	defer srv.Close()

	store, _ := openMailStore(t.TempDir())
	defer store.Close()
	creds := newCredentialStoreWithBackend(newMemorySecretBackend())
	acc := Account{ID: "acc-backoff", Label: "退避", Email: "me@example.test", Provider: ProviderExchangeGraph, Endpoint: srv.URL, AuthMode: "oauth"}
	_ = store.UpsertAccount(acc)
	_ = creds.SaveAccountSecret(acc.ID, AccountSecret{AuthMode: "oauth", AccessToken: "tok"})
	folder := Folder{ID: "fld-bo", AccountID: acc.ID, RemoteID: "inbox", DisplayName: "收件箱", FolderType: "inbox"}
	_ = store.UpsertFolders([]Folder{folder})
	msg := MessageSummary{ID: "msg-bo", AccountID: acc.ID, FolderID: folder.ID, RemoteID: "r1", Subject: "退避"}
	_ = store.UpsertMessageSummaries([]MessageSummary{msg})

	curTime := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	svc := &MailService{
		store:       store,
		creds:       creds,
		graphClient: newGraphClient(srv.Client()),
		outboxNowFn: func() time.Time { return curTime },
	}

	// 401 永久错误绝不入队
	if err := svc.SetMessageRead(context.Background(), msg.ID, true); err == nil || strings.Contains(err.Error(), "自动重试") {
		t.Fatalf("401 永久错误不应提示自动重试：%v", err)
	}
	if pending, _ := store.ListAllPendingStatusWrites(acc.ID); len(pending) != 0 {
		t.Fatalf("401 永久错误不应入队：%+v", pending)
	}

	// 503 可重试错误进入指数退避，达到 outboxMaxAttempts 后自动放弃
	status.Store(http.StatusServiceUnavailable)
	_ = svc.SetMessageRead(context.Background(), msg.ID, false)
	for i := 1; i <= outboxMaxAttempts; i++ {
		if flushed := svc.flushPendingStatusWrites(context.Background(), acc.ID); flushed != 0 {
			t.Fatalf("503 期间不应计为成功")
		}
		curTime = curTime.Add(20 * time.Minute)
	}
	if pending, _ := store.ListAllPendingStatusWrites(acc.ID); len(pending) != 0 {
		t.Fatalf("达到最大重试上限 %d 后应自动放弃并清理记录：%+v", outboxMaxAttempts, pending)
	}
}

func TestOutboxReadOnlyModeAndDraftOnlySafety(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	store, _ := openMailStore(t.TempDir())
	defer store.Close()
	creds := newCredentialStoreWithBackend(newMemorySecretBackend())
	acc := Account{ID: "acc-ro", Label: "只读", Email: "me@example.test", Provider: ProviderExchangeGraph, Endpoint: srv.URL, AuthMode: "oauth", ReadOnlyMode: false}
	_ = store.UpsertAccount(acc)
	_ = creds.SaveAccountSecret(acc.ID, AccountSecret{AuthMode: "oauth", AccessToken: "tok"})
	folder := Folder{ID: "fld-ro", AccountID: acc.ID, RemoteID: "inbox", DisplayName: "收件箱", FolderType: "inbox"}
	_ = store.UpsertFolders([]Folder{folder})
	msg := MessageSummary{ID: "msg-ro", AccountID: acc.ID, FolderID: folder.ID, RemoteID: "r1", Subject: "只读"}
	_ = store.UpsertMessageSummaries([]MessageSummary{msg})

	svc := &MailService{store: store, creds: creds, graphClient: newGraphClient(srv.Client())}

	// 先制造 1 条待同步状态，随后打开只读保护锁应立即清空队列
	_ = svc.SetMessageRead(context.Background(), msg.ID, true)
	if pending, _ := store.ListAllPendingStatusWrites(acc.ID); len(pending) != 1 {
		t.Fatalf("预期已入队 1 条，实际：%d", len(pending))
	}
	if _, err := svc.UpdateAccountProfile(UpdateAccountProfileInput{AccountID: acc.ID, Label: "只读", ReadOnlyMode: true}); err != nil {
		t.Fatalf("切换只读锁失败：%v", err)
	}
	if pending, _ := store.ListAllPendingStatusWrites(acc.ID); len(pending) != 0 {
		t.Fatalf("打开只读锁应立即清空队列：%+v", pending)
	}
	// 只读模式下再修改状态也不得入队
	if err := svc.SetMessageRead(context.Background(), msg.ID, false); err != nil {
		t.Fatalf("只读模式下仅更新本地不应报错：%v", err)
	}
	if pending, _ := store.ListAllPendingStatusWrites(acc.ID); len(pending) != 0 {
		t.Fatalf("只读模式下不得入队：%+v", pending)
	}

	// 验证 SendMail / DeleteMessage 失败绝不进入 pending_status_writes
	_, _ = svc.UpdateAccountProfile(UpdateAccountProfileInput{AccountID: acc.ID, Label: "读写", ReadOnlyMode: false})
	_ = svc.SendMail(context.Background(), SendMailInput{AccountID: acc.ID, To: []string{"to@example.test"}, Subject: "测试发信", Body: "hi"})
	_ = svc.DeleteMessage(context.Background(), msg.ID)
	if pending, _ := store.ListAllPendingStatusWrites(acc.ID); len(pending) != 0 {
		t.Fatalf("发送或删除邮件绝不得进入 pending_status_writes：%+v", pending)
	}
}

func TestUpdateMessageCategoriesEASStatus8HintAndSyncLocalReadGuard(t *testing.T) {
	// 1. UpdateMessageCategories 命中 EAS Status 8 时应统一附加「本地已更新」「暂未同步到服务器」「自动重试」提示
	srv, _ := newEASStatus8Server(t, "", false)
	defer srv.Close()
	f := newStatus8Fixture(t, srv.URL)
	f.svc.easClient = newEASClient(srv.Client())
	f.svc.markTransportActive(f.acc.ID, "eas", time.Minute)

	cats, err := f.svc.UpdateMessageCategories(context.Background(), f.msg.ID, []string{"跟进中"})
	if len(cats) != 1 || cats[0] != "跟进中" {
		t.Fatalf("本地标签应更新为跟进中，实际：%v", cats)
	}
	if err == nil || !strings.Contains(err.Error(), "本地已更新") || !strings.Contains(err.Error(), "暂未同步到服务器") || !strings.Contains(err.Error(), "自动重试") {
		t.Fatalf("UpdateMessageCategories 应统一 withEASWriteHintQueued 提示，实际：%v", err)
	}

	// 2. 验证 fetchFolderPageDualWithPersist 在 SyncKey=0 清空旧 EAS 映射前捕获本地已读并在入库后恢复
	syncSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodOptions {
			w.Header().Set("MS-ASProtocolVersions", "14.1")
			w.WriteHeader(http.StatusOK)
			return
		}
		raw, _ := ioReadAllLimit(r)
		tree, _ := wbxmlDecode(raw)
		writeWB := func(node *wbNode) {
			b, _ := wbxmlEncode(node)
			w.Header().Set("Content-Type", "application/vnd.ms-sync.wbxml")
			_, _ = w.Write(b)
		}
		switch r.URL.Query().Get("Cmd") {
		case "FolderSync":
			writeWB(wbElem(cpFolderHierarchy, "FolderSync",
				wbText(cpFolderHierarchy, "Status", "1"),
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
							wbText(cpAirSync, "SyncKey", "sk-1"),
							wbText(cpAirSync, "CollectionId", "17"),
							wbText(cpAirSync, "Status", "1"),
						),
					),
				))
				return
			}
			// 服务器仍返回未读（Read=0）
			writeWB(wbElem(cpAirSync, "Sync",
				wbElem(cpAirSync, "Collections",
					wbElem(cpAirSync, "Collection",
						wbText(cpAirSync, "SyncKey", "sk-2"),
						wbText(cpAirSync, "CollectionId", "17"),
						wbText(cpAirSync, "Status", "1"),
						wbElem(cpAirSync, "Commands",
							wbElem(cpAirSync, "Add",
								wbText(cpAirSync, "ServerId", "17:99"),
								wbElem(cpAirSync, "ApplicationData",
									wbText(cpEmail, "Subject", easStatus8Subject),
									wbText(cpEmail, "From", easStatus8Sender+" <"+easStatus8SenderEmail+">"),
									wbText(cpEmail, "DateReceived", "2026-02-03T09:15:27.431Z"),
									wbText(cpEmail, "Read", "0"),
								),
							),
						),
					),
				),
			))
		}
	}))
	defer syncSrv.Close()

	f2 := newStatus8Fixture(t, syncSrv.URL)
	f2.svc.easClient = newEASClient(syncSrv.Client())
	f2.svc.markTransportActive(f2.acc.ID, "eas", time.Minute)
	// 本地标记已读（无队列记录，纯粹靠 captureLocalReadOverEASTargets 保护）
	_ = f2.store.MarkLocalRead(f2.msg.ID, true)

	if _, err := f2.svc.SyncFolder(context.Background(), f2.acc.ID, f2.folder.ID); err != nil {
		t.Fatalf("EAS SyncFolder 失败：%v", err)
	}
	after, _ := f2.store.GetMessageSummary(f2.msg.ID)
	if !after.IsRead {
		t.Fatalf("EAS SyncFolder 清空旧映射重同步后，本地已读状态不得被服务器旧未读覆盖：%+v", after)
	}

	// 验证 fetchEASOlderBatch 同样在清空映射前捕获并恢复本地已读
	_ = f2.store.UpdateFolderCursor(f2.folder.ID, "", false)
	if _, err := f2.svc.fetchEASOlderBatch(context.Background(), f2.store, f2.acc, AccountSecret{Username: "u", Password: "p", DeviceID: "dev", ProtocolVersion: "14.1"}, f2.folder, "17"); err != nil {
		t.Fatalf("fetchEASOlderBatch 失败：%v", err)
	}
	afterOlder, _ := f2.store.GetMessageSummary(f2.msg.ID)
	if !afterOlder.IsRead {
		t.Fatalf("fetchEASOlderBatch 重同步后，本地已读状态不得被服务器旧未读覆盖：%+v", afterOlder)
	}
}

func TestOutboxConcurrencyNoOverwriteAndMidBatchReadOnly(t *testing.T) {
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	var patchCalls atomic.Int32

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := patchCalls.Add(1)
		if n == 1 {
			select {
			case started <- struct{}{}:
			default:
			}
			<-release
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"r1"}`))
	}))
	defer srv.Close()

	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开测试数据库失败：%v", err)
	}
	defer store.Close()
	creds := newCredentialStoreWithBackend(newMemorySecretBackend())
	acc := Account{ID: "acc-race", Label: "并发", Email: "me@example.test", Provider: ProviderExchangeGraph, Endpoint: srv.URL, AuthMode: "oauth", ReadOnlyMode: false}
	_ = store.UpsertAccount(acc)
	_ = creds.SaveAccountSecret(acc.ID, AccountSecret{AuthMode: "oauth", AccessToken: "tok"})
	folder := Folder{ID: "fld-race", AccountID: acc.ID, RemoteID: "inbox", DisplayName: "收件箱", FolderType: "inbox", UnreadCount: 2}
	_ = store.UpsertFolders([]Folder{folder})
	_ = store.UpsertMessageSummaries([]MessageSummary{
		{ID: "mr-1", AccountID: acc.ID, FolderID: folder.ID, RemoteID: "r1", Subject: "s1", IsRead: false},
		{ID: "mr-2", AccountID: acc.ID, FolderID: folder.ID, RemoteID: "r2", Subject: "s2", IsRead: false},
	})
	nowMs := time.Now().UnixMilli()
	_, _ = store.UpsertPendingStatusWrite(acc.ID, "mr-1", outboxFieldRead, encodeOutboxBool(true), "offline", nowMs)
	_, _ = store.UpsertPendingStatusWrite(acc.ID, "mr-2", outboxFieldRead, encodeOutboxBool(true), "offline", nowMs)

	svc := &MailService{store: store, creds: creds, graphClient: newGraphClient(srv.Client())}

	// 启动后台消费第 1 条并阻塞在服务端，期间并发开启只读锁并尝试反向修改 mr-1
	done := make(chan int, 1)
	go func() {
		done <- svc.flushPendingStatusWrites(context.Background(), acc.ID)
	}()
	select {
	case <-started:
	case n := <-done:
		t.Fatalf("flush 在发出首个 PATCH 前提前结束：%d", n)
	case <-time.After(5 * time.Second):
		t.Fatalf("等待首个 PATCH 请求超时")
	}

	// 中途开启只读保护锁：应立即清空队列并阻止 mr-2 发出远端请求
	if _, err := svc.UpdateAccountProfile(UpdateAccountProfileInput{AccountID: acc.ID, Label: "并发", ReadOnlyMode: true}); err != nil {
		t.Fatalf("中途开启只读锁失败：%v", err)
	}
	// 同时在 mr-1 远端返回前排队反向修改（因锁保护会等旧请求返回后按用户最新操作落库）
	userDone := make(chan error, 1)
	go func() {
		userDone <- svc.SetMessageRead(context.Background(), "mr-1", false)
	}()

	close(release)
	<-done
	if err := <-userDone; err != nil {
		t.Fatalf("只读模式下反向修改本地不应报错：%v", err)
	}

	if m1, _ := store.GetMessageSummary("mr-1"); m1.IsRead {
		t.Fatalf("用户最新操作 false 不得被在途旧 flush 结果覆盖为 true：%+v", m1)
	}
	if patchCalls.Load() != 1 {
		t.Fatalf("中途开启只读锁后 mr-2 不得再发出远端请求，实际调用次数：%d", patchCalls.Load())
	}
	if pending, _ := store.ListAllPendingStatusWrites(acc.ID); len(pending) != 0 {
		t.Fatalf("只读模式下队列应保持为空：%+v", pending)
	}
}

func TestOutboxErrorClassificationSanitizeAndBackoffWindow(t *testing.T) {
	// 1. 精确状态码匹配：trace/request ID 含 401/403 的临时错误仍应可重试
	for _, msg := range []string{
		"gateway error request_id=940132",
		"temporary upstream code=50403",
	} {
		if !isRetryableStatusWriteError(errors.New(msg)) {
			t.Fatalf("临时错误不应被裸数字 401/403 误判为不可重试：%s", msg)
		}
	}
	if isRetryableStatusWriteError(context.Canceled) {
		t.Fatalf("context.Canceled 不应计为可重试故障")
	}
	if isRetryableStatusWriteError(errors.New("HTTP 403 forbidden")) {
		t.Fatalf("HTTP 403 应为不可重试错误")
	}

	// 2. 错误脱敏：剥离绝对/相对路径 URL query 参数与控制字符
	raw := errors.New("POST https://mail.example.test/Microsoft-Server-ActiveSync?Cmd=Sync&User=alice%40example.test&DeviceId=DEV123\n\x1bfailed path=/Microsoft-Server-ActiveSync?User=bob&DeviceId=DEV456")
	cleaned := sanitizeOutboxError(raw)
	if strings.Contains(cleaned, "alice") || strings.Contains(cleaned, "bob") || strings.Contains(cleaned, "DEV123") || strings.Contains(cleaned, "DEV456") || strings.Contains(cleaned, "\n") || strings.Contains(cleaned, "\x1b") {
		t.Fatalf("错误脱敏不完整：%q", cleaned)
	}
	if isRetryableStatusWriteError(errors.New("资源不存在（404）")) {
		t.Fatalf("中文括号（404）应为不可重试错误")
	}

	// 3. 验证未到期不重试 & resolveValidSecret 失败推进退避不形成 IPC 风暴
	store, _ := openMailStore(t.TempDir())
	defer store.Close()
	acc := Account{ID: "acc-sec-bo", Label: "凭据退避", Email: "me@example.test", Provider: ProviderExchangeGraph, Endpoint: "https://graph.example.test", AuthMode: "oauth"}
	_ = store.UpsertAccount(acc)
	folder := Folder{ID: "fld-sec", AccountID: acc.ID, RemoteID: "inbox", DisplayName: "收件箱", FolderType: "inbox"}
	_ = store.UpsertFolders([]Folder{folder})
	_ = store.UpsertMessageSummaries([]MessageSummary{{ID: "ms-1", AccountID: acc.ID, FolderID: folder.ID, RemoteID: "r1", Subject: "s1"}})

	curTime := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	_, _ = store.UpsertPendingStatusWrite(acc.ID, "ms-1", outboxFieldRead, encodeOutboxBool(true), "init", curTime.UnixMilli())

	// 不存入钥匙串凭据，触发 resolveValidSecret 失败
	svc := &MailService{
		store:       store,
		creds:       newCredentialStoreWithBackend(newMemorySecretBackend()),
		outboxNowFn: func() time.Time { return curTime },
	}
	svc.flushPendingStatusWrites(context.Background(), acc.ID)
	items, _ := store.ListAllPendingStatusWrites(acc.ID)
	if len(items) != 1 || items[0].Attempts != 1 || items[0].NextRetryAt <= curTime.UnixMilli() {
		t.Fatalf("resolveValidSecret 失败应递增 attempts 并推进 next_retry_at 退避：%+v", items)
	}
	if store.HasDuePendingStatusWrites(curTime.UnixMilli()) {
		t.Fatalf("退避未到期前 HasDuePendingStatusWrites 应返回 false")
	}
}

func TestOutboxIMAPOnlineMergeCaseFoldAndIdleProtection(t *testing.T) {
	svc, imapSrv, smtpSrv := newIMAPTestService(t, imapTestCaps())
	imapSrv.append(t, "INBOX", "From: peer@example.test\nTo: me@example.test\nSubject: 分类合并\nMessage-ID: <cat-case-1@example.test>\n\nbody\n", imap.Flag("CatA"))
	acc := connectIMAPTestAccount(t, svc, imapSrv, smtpSrv)
	ctx := context.Background()
	store, _ := svc.ensureStore()

	msgs, _ := svc.ListMessages(MessageListQuery{AccountID: acc.ID, View: "inbox"})
	msgID := msgs[0].ID

	// 1. 大小写回滚语义：CatA -> CatB -> cata，cata 不得被旧 Removed 中的 CatA 误删
	nowMs := time.Now().UnixMilli()
	_, _ = store.UpsertPendingStatusWrite(acc.ID, msgID, outboxFieldCategories, encodeOutboxCategories([]string{"CatB"}, []string{"CatA"}), "offline", nowMs)
	_, _ = store.UpsertPendingStatusWrite(acc.ID, msgID, outboxFieldCategories, encodeOutboxCategories([]string{"cata"}, []string{"CatB"}), "offline", nowMs)
	mergedItems, _ := store.ListAllPendingStatusWrites(acc.ID)
	mergedPayload, _ := decodeOutboxCategories(mergedItems[0].PayloadJSON)
	for _, r := range mergedPayload.Removed {
		if strings.EqualFold(r, "CatA") {
			t.Fatalf("大小写回滚到 cata 后 Removed 不应保留 CatA：%+v", mergedPayload)
		}
	}

	// 2. 在线调用 UpdateMessageCategories 应使用合并后的 Removed 集合移除旧标签并清空队列
	_, _ = store.UpsertPendingStatusWrite(acc.ID, msgID, outboxFieldCategories, encodeOutboxCategories([]string{"CatB"}, []string{"CatA"}), "offline", nowMs)
	if _, err := svc.UpdateMessageCategories(ctx, msgID, []string{"CatC"}); err != nil {
		t.Fatalf("在线 UpdateMessageCategories 失败：%v", err)
	}
	if left, _ := store.ListAllPendingStatusWrites(acc.ID); len(left) != 0 {
		t.Fatalf("在线成功完成分类修改后队列应已清空：%+v", left)
	}
	gotSrv := imapTestServerMessages(t, imapSrv, "INBOX")["<cat-case-1@example.test>"]
	if len(gotSrv.Categories) != 1 || !strings.EqualFold(gotSrv.Categories[0], "CatC") {
		t.Fatalf("在线补写应精准仅保留 CatC（移除历史 CatA 与 CatB），实际：%v", gotSrv.Categories)
	}

	// 3. IMAP IDLE 回调应保护待同步状态并自动补写
	_ = store.MarkLocalRead(msgID, true)
	_, _ = store.UpsertPendingStatusWrite(acc.ID, msgID, outboxFieldRead, encodeOutboxBool(true), "offline", nowMs)
	svc.syncIMAPInboxFromIdle(ctx, acc.ID)
	if after, _ := store.GetMessageSummary(msgID); !after.IsRead {
		t.Fatalf("IMAP IDLE 同步不得覆盖待同步的本地已读状态")
	}
	if !imapTestServerMessages(t, imapSrv, "INBOX")["<cat-case-1@example.test>"].IsRead {
		t.Fatalf("IMAP IDLE 后应自动补写已读状态到服务器")
	}
}

func TestOutboxUnreadCountNoDoubleDecrementAndFingerprintColumns(t *testing.T) {
	// 1. 2 封未读 + SyncFolder 拉回旧状态：绝不双重扣减未读数；SyncAccount 覆写服务器统计后精准校准（含非首页）
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/mailFolders/inbox-1"):
			_, _ = w.Write([]byte(`{"id":"inbox-1","unreadItemCount":2,"totalItemCount":2}`))
		case strings.HasSuffix(r.URL.Path, "/$batch"):
			var request struct {
				Requests []struct {
					ID  string `json:"id"`
					URL string `json:"url"`
				} `json:"requests"`
			}
			_ = json.NewDecoder(r.Body).Decode(&request)
			var replies []map[string]any
			for _, q := range request.Requests {
				id := "u-1"
				if strings.Contains(q.URL, "u-2") {
					id = "u-2"
				}
				replies = append(replies, map[string]any{"id": q.ID, "status": 200, "body": map[string]any{"id": id, "parentFolderId": "inbox-1", "isRead": false}})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"responses": replies})
		case strings.Contains(r.URL.Path, "/mailFolders") && !strings.Contains(r.URL.Path, "/messages"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"value": []map[string]any{
					{"id": "inbox-1", "displayName": "收件箱", "unreadItemCount": 2, "totalItemCount": 2, "wellKnownName": "inbox"},
				},
			})
		case r.Method == http.MethodPatch:
			w.WriteHeader(http.StatusServiceUnavailable)
		case strings.Contains(r.URL.Path, "/messages"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"value": []map[string]any{
					{"id": "u-1", "subject": "未读1", "from": map[string]any{"emailAddress": map[string]any{"address": "a@example.test"}}, "receivedDateTime": "2026-12-20T08:00:00Z", "isRead": false},
					{"id": "u-2", "subject": "未读2", "from": map[string]any{"emailAddress": map[string]any{"address": "b@example.test"}}, "receivedDateTime": "2026-12-20T08:01:00Z", "isRead": false},
				},
			})
		}
	}))
	defer srv.Close()

	store, _ := openMailStore(t.TempDir())
	defer store.Close()
	creds := newCredentialStoreWithBackend(newMemorySecretBackend())
	acc := Account{ID: "acc-unread-guard", Label: "未读保护", Email: "me@example.test", Provider: ProviderExchangeGraph, Endpoint: srv.URL, AuthMode: "oauth"}
	_ = store.UpsertAccount(acc)
	_ = creds.SaveAccountSecret(acc.ID, AccountSecret{AuthMode: "oauth", AccessToken: "tok"})
	svc := &MailService{store: store, creds: creds, graphClient: newGraphClient(srv.Client())}
	ctx := context.Background()

	if _, err := svc.SyncAccount(ctx, acc.ID); err != nil {
		t.Fatalf("首次 SyncAccount 失败：%v", err)
	}
	if unread := store.GetInboxUnreadCount(); unread != 2 {
		t.Fatalf("首次同步后应为 2 封未读，实际 %d", unread)
	}
	msgs, _ := svc.ListMessages(MessageListQuery{AccountID: acc.ID, View: "inbox"})
	u1 := msgs[0].ID
	if msgs[0].RemoteID != "u-1" {
		u1 = msgs[1].ID
	}
	// 离线标 1 封已读：本地未读数变为 1
	_ = svc.SetMessageRead(ctx, u1, true)
	if unread := store.GetInboxUnreadCount(); unread != 1 {
		t.Fatalf("离线标 1 封已读后未读数应为 1，实际 %d", unread)
	}
	// SyncFolder 拉回服务器旧状态（未覆写 folders.unread_count）：不得双重扣减为 0
	folders, _ := store.ListFolders(acc.ID)
	if _, err := svc.SyncFolder(ctx, acc.ID, folders[0].ID); err != nil {
		t.Fatalf("SyncFolder 失败：%v", err)
	}
	if unread := store.GetInboxUnreadCount(); unread != 1 {
		t.Fatalf("SyncFolder 不得将未读数双重扣减，预期 1，实际 %d", unread)
	}
	// SyncAccount 以服务器旧统计 2 覆写 unread_count 后按待同步队列校准回 1
	if _, err := svc.SyncAccount(ctx, acc.ID); err != nil {
		t.Fatalf("二次 SyncAccount 失败：%v", err)
	}
	if unread := store.GetInboxUnreadCount(); unread != 1 {
		t.Fatalf("SyncAccount 覆写服务器旧未读数后应按队列校准为 1，实际 %d", unread)
	}

	// 2. 回归 ListFolderEASLocalReadRows 5 个指纹列：3s 内同发件人同主题但 To/Message-ID 不同绝不误标已读
	baseTime := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	easFld := Folder{ID: "fld-eas-fp", AccountID: acc.ID, RemoteID: "eas-inbox", EASRemoteID: "17", DisplayName: "收件箱", FolderType: "inbox"}
	_ = store.UpsertFolders([]Folder{easFld})
	m1 := MessageSummary{
		ID:                "eas-fp-1",
		AccountID:         acc.ID,
		FolderID:          easFld.ID,
		RemoteID:          "eas:1",
		EASRemoteID:       "17:1",
		Subject:           "每日报表",
		SenderName:        "系统",
		SenderEmail:       "bot@example.test",
		To:                []EmailAddress{{Email: "alice@example.test"}},
		InternetMessageID: "<report-1@example.test>",
		ConversationGUID:  "guid-1",
		ReceivedAt:        baseTime.UnixMilli(),
		IsRead:            true,
	}
	_ = store.UpsertMessageSummariesDual([]MessageSummary{m1}, true)
	m2Candidate := MessageSummary{
		Subject:           "每日报表",
		SenderName:        "系统",
		SenderEmail:       "bot@example.test",
		To:                []EmailAddress{{Email: "bob@example.test"}},
		InternetMessageID: "<report-2@example.test>",
		ConversationGUID:  "guid-2",
		ReceivedAt:        baseTime.Add(1 * time.Second).UnixMilli(),
		IsRead:            false,
	}
	if kept := svc.captureLocalReadOverEASTargets(store, acc, easFld, []MessageSummary{m2Candidate}); len(kept) != 0 {
		t.Fatalf("To/Message-ID/ConversationGUID 不同的新未读邮件不得被误匹配为本地已读：%v", kept)
	}

	// 3. 验证 restorePendingStatusWritesForFolder 在细粒度锁被占用时跳过，不覆写用户正在写入的新值
	unlock := svc.lockStatusWrite(u1, outboxFieldRead)
	_ = store.MarkLocalRead(u1, false)
	svc.restorePendingStatusWritesForFolder(store, acc.ID, folders[0].ID)
	unlock()
	if cur, _ := store.GetMessageSummary(u1); cur.IsRead {
		t.Fatalf("细粒度锁占用期间 restorePendingStatusWritesForFolder 不得覆盖本地值")
	}

	// 还原上述锁测试直接注入的行，真实读取路径不会裸写 is_read。
	_ = store.MarkLocalRead(u1, true)
	// 4. 往返切换（未读 -> 已读 -> 未读）后 BaseValue 仍为 false，SyncAccount 校准 delta 应为 0（绝不虚增为 3）
	_ = svc.SetMessageRead(ctx, u1, false)
	if _, err := svc.SyncAccount(ctx, acc.ID); err != nil {
		t.Fatalf("往返切换后 SyncAccount 失败：%v", err)
	}
	if unread := store.GetInboxUnreadCount(); unread != 2 {
		t.Fatalf("往返切换回到未读后 SyncAccount 未读数应保持 2，实际 %d", unread)
	}

	// 5. 多端已同步时（serverSeen == wantRead），pendingReadUnreadDelta 应返回 0
	if d := pendingReadUnreadDelta(outboxBoolPayload{Value: true, BaseKnown: true, BaseValue: false}, map[string]bool{"m-x": true}, "m-x"); d != 0 {
		t.Fatalf("serverSeen 已与目标值一致时 delta 应为 0，实际 %d", d)
	}
}

func ioReadAllLimit(r *http.Request) ([]byte, error) {
	defer r.Body.Close()
	buf := make([]byte, 0, 1024)
	tmp := make([]byte, 1024)
	for {
		n, err := r.Body.Read(tmp)
		if n > 0 {
			buf = append(buf, tmp[:n]...)
		}
		if err != nil {
			break
		}
	}
	return buf, nil
}
