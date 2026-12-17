package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// syntheticEASAttachment 是脱敏合成的 EAS 正文附件元信息夹具。
type syntheticEASAttachment struct {
	name        string
	fileRef     string
	contentType string
	size        string
	inline      bool
}

// syntheticEASMessage 是脱敏合成的 EAS 单封邮件夹具（匿名发件人、example.org 域名与合成正文）。
type syntheticEASMessage struct {
	serverID    string
	longID      string
	subject     string
	from        string
	to          string
	date        string
	convID      string
	html        string
	attachments []syntheticEASAttachment
}

// syntheticEASBodyServer 模拟会复用 ServerId 的 ActiveSync 服务器：
// itemByServerID 可故意让旧 ServerId 指向另一封邮件，用于验证正文归属校验与自愈路径。
type syntheticEASBodyServer struct {
	mu             sync.Mutex
	syncAdds       []syntheticEASMessage
	itemByServerID map[string]syntheticEASMessage
	itemByLongID   map[string]syntheticEASMessage
	searchResults  []syntheticEASMessage
	searchEnabled  bool
	itemCalls      atomic.Int32
	searchCalls    atomic.Int32
	syncCalls      atomic.Int32
}

func (c *syntheticEASBodyServer) setSyncAdds(adds []syntheticEASMessage) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.syncAdds = append([]syntheticEASMessage(nil), adds...)
}

func (c *syntheticEASBodyServer) syncSnapshot() []syntheticEASMessage {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]syntheticEASMessage(nil), c.syncAdds...)
}

func newSyntheticEASBodyServer(t *testing.T, cfg *syntheticEASBodyServer) *httptest.Server {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodOptions {
			w.Header().Set("MS-ASProtocolVersions", "14.1")
			w.WriteHeader(http.StatusOK)
			return
		}
		cmd := r.URL.Query().Get("Cmd")
		rawReq, _ := io.ReadAll(r.Body)
		reqTree, _ := wbxmlDecode(rawReq)
		writeWB := func(node *wbNode) {
			b, _ := wbxmlEncode(node)
			w.Header().Set("Content-Type", "application/vnd.ms-sync.wbxml")
			_, _ = w.Write(b)
		}
		writeFetchProps := func(propsChildren []*wbNode) *wbNode {
			return wbElem(cpItemOperations, "ItemOperations",
				wbText(cpItemOperations, "Status", "1"),
				wbElem(cpItemOperations, "Response",
					wbElem(cpItemOperations, "Fetch",
						wbText(cpItemOperations, "Status", "1"),
						wbElem(cpItemOperations, "Properties", propsChildren...),
					),
				),
			)
		}
		messageProps := func(m syntheticEASMessage) []*wbNode {
			children := []*wbNode{
				wbText(cpEmail, "Subject", m.subject),
				wbText(cpEmail, "From", m.from),
				wbText(cpEmail, "To", m.to),
				wbText(cpEmail, "DateReceived", m.date),
				wbText(cpEmail2, "ConversationId", m.convID),
				wbElem(cpAirSyncBase, "Body",
					wbText(cpAirSyncBase, "Type", "2"),
					wbText(cpAirSyncBase, "Data", m.html),
				),
			}
			if len(m.attachments) > 0 {
				attNodes := make([]*wbNode, 0, len(m.attachments))
				for _, a := range m.attachments {
					inline := "0"
					if a.inline {
						inline = "1"
					}
					ct := a.contentType
					if ct == "" {
						ct = "application/octet-stream"
					}
					attNodes = append(attNodes, wbElem(cpAirSyncBase, "Attachment",
						wbText(cpAirSyncBase, "DisplayName", a.name),
						wbText(cpAirSyncBase, "FileReference", a.fileRef),
						wbText(cpAirSyncBase, "ContentType", ct),
						wbText(cpAirSyncBase, "EstimatedDataSize", a.size),
						wbText(cpAirSyncBase, "IsInline", inline),
					))
				}
				children = append(children, wbElem(cpAirSyncBase, "Attachments", attNodes...))
			}
			return children
		}
		messageAddNode := func(m syntheticEASMessage) *wbNode {
			appChildren := []*wbNode{
				wbText(cpEmail, "Subject", m.subject),
				wbText(cpEmail, "From", m.from),
				wbText(cpEmail, "DateReceived", m.date),
				wbText(cpEmail, "Read", "0"),
				wbText(cpEmail2, "ConversationId", m.convID),
			}
			return wbElem(cpAirSync, "Add",
				wbText(cpAirSync, "ServerId", m.serverID),
				wbElem(cpAirSync, "ApplicationData", appChildren...),
			)
		}

		switch cmd {
		case "Sync":
			cfg.syncCalls.Add(1)
			col := reqTree.child("Collections").child("Collection")
			colID := col.childText("CollectionId")
			if col.childText("SyncKey") == "0" {
				writeWB(wbElem(cpAirSync, "Sync",
					wbElem(cpAirSync, "Collections",
						wbElem(cpAirSync, "Collection",
							wbText(cpAirSync, "SyncKey", "sk-synth-1"),
							wbText(cpAirSync, "CollectionId", colID),
							wbText(cpAirSync, "Status", "1"),
						),
					),
				))
				return
			}
			syncAdds := cfg.syncSnapshot()
			adds := make([]*wbNode, 0, len(syncAdds))
			for _, m := range syncAdds {
				adds = append(adds, messageAddNode(m))
			}
			writeWB(wbElem(cpAirSync, "Sync",
				wbElem(cpAirSync, "Collections",
					wbElem(cpAirSync, "Collection",
						wbText(cpAirSync, "SyncKey", "sk-synth-2"),
						wbText(cpAirSync, "CollectionId", colID),
						wbText(cpAirSync, "Status", "1"),
						wbElem(cpAirSync, "Commands", adds...),
					),
				),
			))
		case "ItemOperations":
			cfg.itemCalls.Add(1)
			fetch := reqTree.child("Fetch")
			longID := strings.TrimSpace(fetch.childText("LongId"))
			serverID := strings.TrimSpace(fetch.childText("ServerId"))
			var (
				m  syntheticEASMessage
				ok bool
			)
			if longID != "" {
				m, ok = cfg.itemByLongID[longID]
			} else {
				m, ok = cfg.itemByServerID[serverID]
			}
			if !ok {
				writeWB(wbElem(cpItemOperations, "ItemOperations",
					wbText(cpItemOperations, "Status", "1"),
					wbElem(cpItemOperations, "Response",
						wbElem(cpItemOperations, "Fetch",
							wbText(cpItemOperations, "Status", "6"),
						),
					),
				))
				return
			}
			writeWB(writeFetchProps(messageProps(m)))
		case "Search":
			cfg.searchCalls.Add(1)
			if !cfg.searchEnabled {
				http.NotFound(w, r)
				return
			}
			results := make([]*wbNode, 0, len(cfg.searchResults))
			for _, m := range cfg.searchResults {
				results = append(results, wbElem(cpSearch, "Result",
					wbText(cpSearch, "LongId", m.longID),
					wbElem(cpSearch, "Properties",
						wbText(cpEmail, "Subject", m.subject),
						wbText(cpEmail, "From", m.from),
						wbText(cpEmail, "DateReceived", m.date),
						wbText(cpEmail2, "ConversationId", m.convID),
					),
				))
			}
			storeChildren := append([]*wbNode{wbText(cpSearch, "Status", "1")}, results...)
			writeWB(wbElem(cpSearch, "Search",
				wbText(cpSearch, "Status", "1"),
				wbElem(cpSearch, "Response",
					wbElem(cpSearch, "Store", storeChildren...),
				),
			))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func syntheticBodyMessage(serverID, subject, sender, date, convID, bodyHTML string, atts ...syntheticEASAttachment) syntheticEASMessage {
	return syntheticEASMessage{
		serverID:    serverID,
		longID:      "LongId-" + serverID,
		subject:     subject,
		from:        sender,
		date:        date,
		convID:      convID,
		html:        bodyHTML,
		attachments: atts,
	}
}

// TestEASBodyFetchRejectsStaleServerIDMismatchAndSelfHeals 回归 Issue #22：
// 本地 eas_remote_id 过期命中另一封邮件时，必须拒绝返回内容并刷新映射重取，绝不把另一封邮件的正文/附件写成本地这封的缓存。
func TestEASBodyFetchRejectsStaleServerIDMismatchAndSelfHeals(t *testing.T) {
	dateA := "2026-12-15T10:00:00.000Z"
	dateB := "2026-12-14T09:00:00.000Z"
	msgA := syntheticBodyMessage("17:9", "合成标题甲", `"发件人甲" <sender-a@example.org>`, dateA, "11111111111111111111111111111111",
		"<html><body><p>合成正文甲</p></body></html>",
		syntheticEASAttachment{name: "合成附件甲.txt", fileRef: "17:9:0", size: "128"},
	)
	msgB := syntheticBodyMessage("17:1", "合成标题乙", `"发件人乙" <sender-b@example.org>`, dateB, "22222222222222222222222222222222",
		"<html><body><p>合成正文乙</p></body></html>",
		syntheticEASAttachment{name: "合成附件乙.txt", fileRef: "17:1:0", size: "256"},
	)
	server := newSyntheticEASBodyServer(t, &syntheticEASBodyServer{
		syncAdds: []syntheticEASMessage{
			syntheticBodyMessage("17:9", "合成标题甲", `"发件人甲" <sender-a@example.org>`, dateA, "11111111111111111111111111111111", ""),
			syntheticBodyMessage("17:2", "合成标题乙", `"发件人乙" <sender-b@example.org>`, dateB, "22222222222222222222222222222222", ""),
		},
		itemByServerID: map[string]syntheticEASMessage{
			"17:1": msgB, // 过期 ServerId 指向另一封邮件
			"17:9": msgA,
			"17:2": msgB,
		},
	})

	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	defer store.Close()

	acc := Account{
		ID:             "acc-synth-eas-mismatch",
		Label:          "合成测试邮箱",
		Email:          "owner@example.org",
		Provider:       ProviderExchangeEAS,
		Endpoint:       server.URL,
		AuthMode:       "eas-basic",
		SyncWindowDays: 30,
		MaxBodyCacheMB: 10,
	}
	_ = store.UpsertAccount(acc)
	creds := newCredentialStoreWithBackend(newMemorySecretBackend())
	_ = creds.SaveAccountSecret(acc.ID, AccountSecret{
		AuthMode:        "eas-basic",
		Username:        "owner@example.org",
		Password:        "anon-pass",
		DeviceID:        "APPLSYNTHETICDEVICE000001",
		ProtocolVersion: "14.1",
		PolicyKey:       "PK-SYNTH",
	})
	folders, err := store.UpsertFoldersDual(acc.ID, []Folder{{DisplayName: "收件箱", FolderType: "inbox", EASRemoteID: "17"}}, true)
	if err != nil || len(folders) != 1 {
		t.Fatalf("写入目录失败：%v", err)
	}
	inbox := folders[0]

	recvA := parseRFC3339Millis(dateA)
	recvB := parseRFC3339Millis(dateB)
	summaryA := MessageSummary{
		ID: "msg-synth-body-a", AccountID: acc.ID, FolderID: inbox.ID,
		RemoteID: "eas:aaaaaaaaaaaaaaaaaaaaaaaa", EASRemoteID: "17:1", // 过期映射，实际指向乙
		ConversationID: "11111111111111111111111111111111", ConversationGUID: "11111111111111111111111111111111",
		Subject: "合成标题甲", SenderName: "发件人甲", SenderEmail: "sender-a@example.org",
		ReceivedAt: recvA, BodyPreview: "合成正文甲",
	}
	summaryB := MessageSummary{
		ID: "msg-synth-body-b", AccountID: acc.ID, FolderID: inbox.ID,
		RemoteID: "AAMkADcx-synthetic-ews-b", EASRemoteID: "17:2",
		ConversationID: "22222222222222222222222222222222", ConversationGUID: "22222222222222222222222222222222",
		Subject: "合成标题乙", SenderName: "发件人乙", SenderEmail: "sender-b@example.org",
		ReceivedAt: recvB, BodyPreview: "合成正文乙",
	}
	if err := store.UpsertMessageSummaries([]MessageSummary{summaryA, summaryB}); err != nil {
		t.Fatalf("写入合成邮件失败：%v", err)
	}

	svc := &MailService{store: store, creds: creds, easClient: newEASClient(server.Client())}
	detail, err := svc.GetMessageDetail(context.Background(), summaryA.ID)
	if err != nil {
		t.Fatalf("正文归属自愈失败：%v", err)
	}
	if !strings.Contains(detail.BodyHTML, "合成正文甲") || strings.Contains(detail.BodyHTML, "合成正文乙") {
		t.Fatalf("正文应重取为邮件甲，实际：%q", detail.BodyHTML)
	}
	if len(detail.Attachments) != 1 || detail.Attachments[0].Name != "合成附件甲.txt" {
		t.Fatalf("附件应来自邮件甲，实际：%+v", detail.Attachments)
	}
	if _, _, cachedText, ok, _ := store.GetCachedBody(summaryA.ID); !ok || strings.Contains(cachedText, "合成正文乙") {
		t.Fatalf("缓存正文必须属于邮件甲，实际 ok=%v text=%q", ok, cachedText)
	}
	refreshedA, _ := store.GetMessageSummary(summaryA.ID)
	if refreshedA.EASRemoteID != "17:9" {
		t.Fatalf("自愈后邮件甲 eas_remote_id 应更新为 17:9，实际 %q", refreshedA.EASRemoteID)
	}
	// 第二次打开命中已校验缓存，不得再串回邮件乙
	detailAgain, err := svc.GetMessageDetail(context.Background(), summaryA.ID)
	if err != nil || strings.Contains(detailAgain.BodyHTML, "合成正文乙") || !strings.Contains(detailAgain.BodyHTML, "合成正文甲") {
		t.Fatalf("再次打开缓存正文异常：err=%v html=%q", err, detailAgain.BodyHTML)
	}
}

// TestEASBodyFetchMismatchFallsBackToSearchLongID 回归 Issue #22：
// 目录刷新仍返回错误映射时，通过 Search(Mailbox) 换取 LongId 拉取正文，且同样校验返回邮件的身份归属后才写入缓存。
func TestEASBodyFetchMismatchFallsBackToSearchLongID(t *testing.T) {
	dateA := "2026-12-15T10:00:00.000Z"
	dateB := "2026-12-14T09:00:00.000Z"
	msgA := syntheticBodyMessage("17:1", "合成标题甲", `"发件人甲" <sender-a@example.org>`, dateA, "11111111111111111111111111111111",
		"<html><body><p>合成正文甲</p></body></html>",
		syntheticEASAttachment{name: "合成附件甲.txt", fileRef: "17:9:0", size: "128"},
	)
	msgB := syntheticBodyMessage("17:1", "合成标题乙", `"发件人乙" <sender-b@example.org>`, dateB, "22222222222222222222222222222222",
		"<html><body><p>合成正文乙</p></body></html>",
	)
	cfg := &syntheticEASBodyServer{
		// 目录刷新仍把邮件甲报成旧 17:1（服务器侧也把 17:1 错配给乙），只能靠 Search LongId 定位
		syncAdds: []syntheticEASMessage{
			syntheticBodyMessage("17:1", "合成标题甲", `"发件人甲" <sender-a@example.org>`, dateA, "11111111111111111111111111111111", ""),
		},
		itemByServerID: map[string]syntheticEASMessage{
			"17:1": msgB,
		},
		itemByLongID: map[string]syntheticEASMessage{
			"LongId-17:1": msgA,
		},
		searchResults: []syntheticEASMessage{msgA},
		searchEnabled: true,
	}
	server := newSyntheticEASBodyServer(t, cfg)

	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	defer store.Close()

	acc := Account{ID: "acc-synth-eas-search", Label: "合成测试邮箱", Email: "owner@example.org", Provider: ProviderExchangeEAS, Endpoint: server.URL, AuthMode: "eas-basic", SyncWindowDays: 30, MaxBodyCacheMB: 10}
	_ = store.UpsertAccount(acc)
	creds := newCredentialStoreWithBackend(newMemorySecretBackend())
	_ = creds.SaveAccountSecret(acc.ID, AccountSecret{AuthMode: "eas-basic", Username: "owner@example.org", Password: "anon-pass", DeviceID: "APPLSYNTHETICDEVICE000001", ProtocolVersion: "14.1", PolicyKey: "PK-SYNTH"})
	folders, _ := store.UpsertFoldersDual(acc.ID, []Folder{{DisplayName: "收件箱", FolderType: "inbox", EASRemoteID: "17"}}, true)
	inbox := folders[0]

	receivedA := parseRFC3339Millis(dateA)
	summaryA := MessageSummary{
		ID: "msg-synth-search-a", AccountID: acc.ID, FolderID: inbox.ID,
		RemoteID: "eas:bbbbbbbbbbbbbbbbbbbbbbbb", EASRemoteID: "17:1",
		ConversationID: "11111111111111111111111111111111", ConversationGUID: "11111111111111111111111111111111",
		Subject: "合成标题甲", SenderName: "发件人甲", SenderEmail: "sender-a@example.org",
		ReceivedAt: receivedA, BodyPreview: "合成正文甲",
	}
	_ = store.UpsertMessageSummaries([]MessageSummary{summaryA})

	svc := &MailService{store: store, creds: creds, easClient: newEASClient(server.Client())}
	detail, err := svc.GetMessageDetail(context.Background(), summaryA.ID)
	if err != nil {
		t.Fatalf("Search LongId 兜底自愈失败：%v", err)
	}
	if !strings.Contains(detail.BodyHTML, "合成正文甲") || strings.Contains(detail.BodyHTML, "合成正文乙") {
		t.Fatalf("LongId 拉取正文应属于邮件甲，实际：%q", detail.BodyHTML)
	}
	if len(detail.Attachments) != 1 || detail.Attachments[0].Name != "合成附件甲.txt" {
		t.Fatalf("LongId 拉取附件应来自邮件甲，实际：%+v", detail.Attachments)
	}
	if cfg.searchCalls.Load() == 0 {
		t.Fatalf("期望触发 Search(Mailbox) 兜底定位")
	}
	if _, _, text, ok, _ := store.GetCachedBody(summaryA.ID); !ok || strings.Contains(text, "合成正文乙") {
		t.Fatalf("LongId 兜底后缓存正文必须正确，ok=%v text=%q", ok, text)
	}
}

// TestEASBodyFetchResolvesCollidingEASRemoteIDBeforeFetch 回归 Issue #22：
// 同目录两封不同邮件已存在相同 eas_remote_id 时，取正文前先按指纹刷新映射消解冲突，绝不带着冲突 ServerId 直接向服务器请求。
func TestEASBodyFetchResolvesCollidingEASRemoteIDBeforeFetch(t *testing.T) {
	dateA := "2026-12-15T10:00:00.000Z"
	dateB := "2026-12-14T09:00:00.000Z"
	msgA := syntheticBodyMessage("17:9", "合成标题甲", `"发件人甲" <sender-a@example.org>`, dateA, "11111111111111111111111111111111",
		"<html><body><p>合成正文甲</p></body></html>",
		syntheticEASAttachment{name: "合成附件甲.txt", fileRef: "17:9:0", size: "128"},
	)
	msgB := syntheticBodyMessage("17:1", "合成标题乙", `"发件人乙" <sender-b@example.org>`, dateB, "22222222222222222222222222222222",
		"<html><body><p>合成正文乙</p></body></html>",
	)
	cfg := &syntheticEASBodyServer{
		syncAdds: []syntheticEASMessage{
			syntheticBodyMessage("17:9", "合成标题甲", `"发件人甲" <sender-a@example.org>`, dateA, "11111111111111111111111111111111", ""),
			syntheticBodyMessage("17:2", "合成标题乙", `"发件人乙" <sender-b@example.org>`, dateB, "22222222222222222222222222222222", ""),
		},
		itemByServerID: map[string]syntheticEASMessage{
			"17:1": msgB, // 若带着冲突映射直接请求会取错
			"17:9": msgA,
			"17:2": msgB,
		},
	}
	server := newSyntheticEASBodyServer(t, cfg)

	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	defer store.Close()

	acc := Account{ID: "acc-synth-eas-collide", Label: "合成测试邮箱", Email: "owner@example.org", Provider: ProviderExchangeEAS, Endpoint: server.URL, AuthMode: "eas-basic", SyncWindowDays: 30, MaxBodyCacheMB: 10}
	_ = store.UpsertAccount(acc)
	creds := newCredentialStoreWithBackend(newMemorySecretBackend())
	_ = creds.SaveAccountSecret(acc.ID, AccountSecret{AuthMode: "eas-basic", Username: "owner@example.org", Password: "anon-pass", DeviceID: "APPLSYNTHETICDEVICE000001", ProtocolVersion: "14.1", PolicyKey: "PK-SYNTH"})
	folders, _ := store.UpsertFoldersDual(acc.ID, []Folder{{DisplayName: "收件箱", FolderType: "inbox", EASRemoteID: "17"}}, true)
	inbox := folders[0]

	summaryA := MessageSummary{
		ID: "msg-synth-collide-a", AccountID: acc.ID, FolderID: inbox.ID,
		RemoteID: "eas:eeeeeeeeeeeeeeeeeeeeeeee", EASRemoteID: "17:1",
		ConversationID: "11111111111111111111111111111111", ConversationGUID: "11111111111111111111111111111111",
		Subject: "合成标题甲", SenderName: "发件人甲", SenderEmail: "sender-a@example.org",
		ReceivedAt: parseRFC3339Millis(dateA), BodyPreview: "合成正文甲",
	}
	summaryB := MessageSummary{
		ID: "msg-synth-collide-b", AccountID: acc.ID, FolderID: inbox.ID,
		RemoteID: "AAMkADcx-synthetic-ews-collide-b", EASRemoteID: "17:1",
		ConversationID: "22222222222222222222222222222222", ConversationGUID: "22222222222222222222222222222222",
		Subject: "合成标题乙", SenderName: "发件人乙", SenderEmail: "sender-b@example.org",
		ReceivedAt: parseRFC3339Millis(dateB), BodyPreview: "合成正文乙",
	}
	_ = store.UpsertMessageSummaries([]MessageSummary{summaryA, summaryB})

	svc := &MailService{store: store, creds: creds, easClient: newEASClient(server.Client())}
	detail, err := svc.GetMessageDetail(context.Background(), summaryA.ID)
	if err != nil {
		t.Fatalf("冲突映射前置消解失败：%v", err)
	}
	if !strings.Contains(detail.BodyHTML, "合成正文甲") || strings.Contains(detail.BodyHTML, "合成正文乙") {
		t.Fatalf("冲突映射消解后应取回邮件甲正文，实际：%q", detail.BodyHTML)
	}
	if len(detail.Attachments) != 1 || detail.Attachments[0].Name != "合成附件甲.txt" {
		t.Fatalf("冲突映射消解后附件应来自邮件甲，实际：%+v", detail.Attachments)
	}
	afterA, _ := store.GetMessageSummary(summaryA.ID)
	afterB, _ := store.GetMessageSummary(summaryB.ID)
	if afterA.EASRemoteID != "17:9" || afterB.EASRemoteID != "17:2" {
		t.Fatalf("冲突映射应按指纹消解为 17:9/17:2，实际 A=%q B=%q", afterA.EASRemoteID, afterB.EASRemoteID)
	}
	if cfg.itemCalls.Load() != 1 {
		t.Fatalf("应先刷新映射再直接取正确 ServerId（期望仅 1 次 ItemOperations），实际 %d 次", cfg.itemCalls.Load())
	}
}

// TestLegacyCollidingEASCacheMigratesAndAutoCorrectsOnReopen 回归 Issue #22：
// 模拟历史脏库：两封不同邮件共用同一 eas_remote_id，且邮件甲缓存了邮件乙的正文与附件。
// 重新打开数据库时旧缓存自动失效、冲突映射清空；再次打开邮件甲按需重取正确正文并校验归属后回写缓存。
func TestLegacyCollidingEASCacheMigratesAndAutoCorrectsOnReopen(t *testing.T) {
	dateA := "2026-12-15T10:00:00.000Z"
	dateB := "2026-12-14T09:00:00.000Z"
	dir := t.TempDir()

	store, err := openMailStore(dir)
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	acc := Account{ID: "acc-synth-legacy", Label: "合成测试邮箱", Email: "owner@example.org", Provider: ProviderExchangeEAS, Endpoint: "https://eas.example.org/Microsoft-Server-ActiveSync", AuthMode: "eas-basic", SyncWindowDays: 30, MaxBodyCacheMB: 10}
	_ = store.UpsertAccount(acc)
	folders, _ := store.UpsertFoldersDual(acc.ID, []Folder{{DisplayName: "收件箱", FolderType: "inbox", EASRemoteID: "17"}}, true)
	inbox := folders[0]

	receivedA := parseRFC3339Millis(dateA)
	receivedB := parseRFC3339Millis(dateB)
	msgA := MessageSummary{
		ID: "msg-synth-legacy-a", AccountID: acc.ID, FolderID: inbox.ID,
		RemoteID: "eas:cccccccccccccccccccccccc", EASRemoteID: "17:1",
		ConversationID: "11111111111111111111111111111111", ConversationGUID: "11111111111111111111111111111111",
		Subject: "合成标题甲", SenderName: "发件人甲", SenderEmail: "sender-a@example.org",
		ReceivedAt: receivedA, BodyPreview: "合成正文甲", HasAttachments: true,
	}
	msgB := MessageSummary{
		ID: "msg-synth-legacy-b", AccountID: acc.ID, FolderID: inbox.ID,
		RemoteID: "AAMkADcx-synthetic-ews-b", EASRemoteID: "17:1", // 与邮件甲共用同一 EAS ServerId
		ConversationID: "22222222222222222222222222222222", ConversationGUID: "22222222222222222222222222222222",
		Subject: "合成标题乙", SenderName: "发件人乙", SenderEmail: "sender-b@example.org",
		ReceivedAt: receivedB, BodyPreview: "合成正文乙",
	}
	if err := store.UpsertMessageSummaries([]MessageSummary{msgA, msgB}); err != nil {
		t.Fatalf("写入历史邮件失败：%v", err)
	}
	// 模拟旧版本把邮件乙的正文与附件错写到邮件甲名下（未验证缓存版本）
	if err := store.SaveCachedBodyWithBcc(msgA.ID, "html", "<html><body><p>合成正文乙</p></body></html>", "合成正文乙", nil, 10); err != nil {
		t.Fatalf("写入历史脏正文失败：%v", err)
	}
	_, _ = store.db.Exec(`UPDATE message_bodies SET cache_version = 0, origin_fingerprint = '' WHERE message_id = ?`, msgA.ID)
	_, _ = store.db.Exec(`UPDATE messages SET body_cached = 1 WHERE id = ?`, msgA.ID)
	if err := store.UpsertAttachments(msgA.ID, []AttachmentMeta{{
		ID: "att-synth-wrong", MessageID: msgA.ID, RemoteID: "17:1:0", Name: "合成附件乙.txt", SizeBytes: 256,
	}}); err != nil {
		t.Fatalf("写入历史脏附件失败：%v", err)
	}
	_ = store.Close()

	// 重新打开：迁移应自动失效风险缓存并清理重复 eas_remote_id
	reopened, err := openMailStore(dir)
	if err != nil {
		t.Fatalf("重新打开数据库失败：%v", err)
	}
	defer reopened.Close()
	if _, _, _, ok, _ := reopened.GetCachedBody(msgA.ID); ok {
		t.Fatalf("重开后历史错位正文缓存应已自动失效")
	}
	afterA, _ := reopened.GetMessageSummary(msgA.ID)
	afterB, _ := reopened.GetMessageSummary(msgB.ID)
	if afterA.BodyCached {
		t.Fatalf("重开后邮件甲 body_cached 应清零")
	}
	if afterA.EASRemoteID != "" || afterB.EASRemoteID != "" {
		t.Fatalf("重开后冲突的 eas_remote_id 应全部清空，实际 A=%q B=%q", afterA.EASRemoteID, afterB.EASRemoteID)
	}
	if atts, _ := reopened.ListAttachments(msgA.ID); len(atts) != 0 {
		t.Fatalf("重开后错位附件记录应清理，实际：%+v", atts)
	}

	server := newSyntheticEASBodyServer(t, &syntheticEASBodyServer{
		syncAdds: []syntheticEASMessage{
			syntheticBodyMessage("17:9", "合成标题甲", `"发件人甲" <sender-a@example.org>`, dateA, "11111111111111111111111111111111", ""),
			syntheticBodyMessage("17:2", "合成标题乙", `"发件人乙" <sender-b@example.org>`, dateB, "22222222222222222222222222222222", ""),
		},
		itemByServerID: map[string]syntheticEASMessage{
			"17:9": syntheticBodyMessage("17:9", "合成标题甲", `"发件人甲" <sender-a@example.org>`, dateA, "11111111111111111111111111111111",
				"<html><body><p>合成正文甲</p></body></html>",
				syntheticEASAttachment{name: "合成附件甲.txt", fileRef: "17:9:0", size: "128"},
			),
			"17:2": syntheticBodyMessage("17:2", "合成标题乙", `"发件人乙" <sender-b@example.org>`, dateB, "22222222222222222222222222222222",
				"<html><body><p>合成正文乙</p></body></html>",
			),
		},
	})
	acc.Endpoint = server.URL
	if err := reopened.UpsertAccount(acc); err != nil {
		t.Fatalf("更新合成账号 EAS 地址失败：%v", err)
	}
	creds := newCredentialStoreWithBackend(newMemorySecretBackend())
	_ = creds.SaveAccountSecret(acc.ID, AccountSecret{AuthMode: "eas-basic", Username: "owner@example.org", Password: "anon-pass", DeviceID: "APPLSYNTHETICDEVICE000001", ProtocolVersion: "14.1", PolicyKey: "PK-SYNTH"})
	svc := &MailService{store: reopened, creds: creds, easClient: newEASClient(server.Client())}

	detail, err := svc.GetMessageDetail(context.Background(), msgA.ID)
	if err != nil {
		t.Fatalf("重开自动纠正失败：%v", err)
	}
	if !strings.Contains(detail.BodyHTML, "合成正文甲") || strings.Contains(detail.BodyHTML, "合成正文乙") {
		t.Fatalf("重开后应自动重取正确正文，实际：%q", detail.BodyHTML)
	}
	if len(detail.Attachments) != 1 || detail.Attachments[0].Name != "合成附件甲.txt" {
		t.Fatalf("重开后附件应重新取回邮件甲的附件，实际：%+v", detail.Attachments)
	}
	var version int
	var origin string
	if err := reopened.db.QueryRow(`SELECT cache_version, origin_fingerprint FROM message_bodies WHERE message_id = ?`, msgA.ID).Scan(&version, &origin); err != nil {
		t.Fatalf("读取重写后的缓存元数据失败：%v", err)
	}
	if version != bodyCacheVersion || origin == "" {
		t.Fatalf("重取缓存应写入当前缓存版本与身份指纹，实际 version=%d origin=%q", version, origin)
	}
}

// TestUpsertMessageSummariesDualClearsCollidingEASRemoteIDWithoutMerging 回归 Issue #22：
// 两封不同邮件被服务端分配到同一个 EAS ServerId 时，不得按 eas_remote_id 合并成一条，也不能让旧邮件继续持有冲突映射。
func TestUpsertMessageSummariesDualClearsCollidingEASRemoteIDWithoutMerging(t *testing.T) {
	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	defer store.Close()

	accID := "acc-synth-upsert-collision"
	_ = store.UpsertAccount(Account{
		ID: accID, Label: "合成测试邮箱", Email: "owner@example.org",
		Provider: ProviderExchangeEWS, Endpoint: "https://ews.example.org/EWS/Exchange.asmx",
		EASFallbackEndpoint: "https://eas.example.org/Microsoft-Server-ActiveSync", AuthMode: "basic",
	})
	folders, _ := store.UpsertFoldersDual(accID, []Folder{{DisplayName: "收件箱", FolderType: "inbox", EASRemoteID: "17"}}, true)
	inbox := folders[0]

	t1 := time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)

	// 先写入邮件乙占用 17:1
	if err := store.UpsertMessageSummariesDual([]MessageSummary{{
		AccountID: accID, FolderID: inbox.ID, EASRemoteID: "17:1",
		ConversationID: "22222222222222222222222222222222", Subject: "合成标题乙",
		SenderName: "发件人乙", SenderEmail: "sender-b@example.org", ReceivedAt: t1.UnixMilli(),
	}}, true); err != nil {
		t.Fatalf("写入邮件乙失败：%v", err)
	}
	// 再写入内容完全不同的邮件甲，服务端复用了同一个 17:1
	if err := store.UpsertMessageSummariesDual([]MessageSummary{{
		AccountID: accID, FolderID: inbox.ID, EASRemoteID: "17:1",
		ConversationID: "11111111111111111111111111111111", Subject: "合成标题甲",
		SenderName: "发件人甲", SenderEmail: "sender-a@example.org", ReceivedAt: t2.UnixMilli(),
	}}, true); err != nil {
		t.Fatalf("写入邮件甲失败：%v", err)
	}

	msgs, _ := store.ListMessages(MessageListQuery{AccountID: accID, View: "inbox"})
	if len(msgs) != 2 {
		t.Fatalf("不同邮件共用 eas_remote_id 不得合并，期望 2 行实际 %d：%+v", len(msgs), msgs)
	}
	var foundA, foundB bool
	for _, m := range msgs {
		switch m.Subject {
		case "合成标题甲":
			foundA = true
			if m.EASRemoteID != "17:1" {
				t.Fatalf("最新同步的邮件甲应保留 17:1 映射，实际 %q", m.EASRemoteID)
			}
		case "合成标题乙":
			foundB = true
			if m.EASRemoteID != "" {
				t.Fatalf("旧邮件乙的冲突映射应被清空，实际 %q", m.EASRemoteID)
			}
		}
	}
	if !foundA || !foundB {
		t.Fatalf("两封邮件应各自独立保留：%+v", msgs)
	}
}

// TestCachedBodyProvenanceMismatchInvalidatesCache 验证正文缓存的身份指纹失配时自动失效，防止合并/改绑后旧正文被继续复用。
func TestCachedBodyProvenanceMismatchInvalidatesCache(t *testing.T) {
	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	defer store.Close()

	accID := "acc-synth-provenance"
	_ = store.UpsertAccount(Account{ID: accID, Label: "合成测试邮箱", Email: "owner@example.org", Provider: ProviderExchangeEAS, Endpoint: "https://eas.example.org/Microsoft-Server-ActiveSync", AuthMode: "eas-basic"})
	folders, _ := store.UpsertFoldersDual(accID, []Folder{{DisplayName: "收件箱", FolderType: "inbox", EASRemoteID: "17"}}, true)
	inbox := folders[0]
	summary := MessageSummary{
		ID: "msg-synth-provenance", AccountID: accID, FolderID: inbox.ID,
		RemoteID: "eas:dddddddddddddddddddddddd", EASRemoteID: "17:1",
		ConversationID: "11111111111111111111111111111111", ConversationGUID: "11111111111111111111111111111111",
		Subject: "合成标题甲", SenderName: "发件人甲", SenderEmail: "sender-a@example.org",
		ReceivedAt: time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC).UnixMilli(),
	}
	_ = store.UpsertMessageSummaries([]MessageSummary{summary})
	_ = store.SaveCachedBody(summary.ID, "text", "", "合成正文甲", 10)

	if _, _, text, ok, err := store.GetCachedBodyChecked(summary.ID, summary); err != nil || !ok || text != "合成正文甲" {
		t.Fatalf("未变更时应命中已校验缓存：ok=%v text=%q err=%v", ok, text, err)
	}
	changed := summary
	changed.Subject = "合成标题不同"
	if _, _, _, ok, err := store.GetCachedBodyChecked(summary.ID, changed); err != nil || ok {
		t.Fatalf("邮件身份变化后旧正文缓存应自动失效：ok=%v err=%v", ok, err)
	}
	if _, _, _, ok, _ := store.GetCachedBody(summary.ID); ok {
		t.Fatalf("失效后的正文缓存应从库中移除")
	}
	if after, _ := store.GetMessageSummary(summary.ID); after.BodyCached {
		t.Fatalf("失效后 body_cached 应清零")
	}
}

// TestUpsertMessageSummariesDualPrefersNormalizedMessageIDForCrossProtocolMerge 回归补充要求：
// EWS 与 EAS 跨协议识别同一封邮件时，规范化 RFC 5322 Message-ID 优先于内容指纹，合并后保留本地主键与正文缓存。
func TestUpsertMessageSummariesDualPrefersNormalizedMessageIDForCrossProtocolMerge(t *testing.T) {
	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	defer store.Close()

	accID := "acc-synth-mid-merge"
	_ = store.UpsertAccount(Account{
		ID: accID, Label: "合成测试邮箱", Email: "owner@example.org",
		Provider: ProviderExchangeEWS, Endpoint: "https://ews.example.org/EWS/Exchange.asmx",
		EASFallbackEndpoint: "https://eas.example.org/Microsoft-Server-ActiveSync", AuthMode: "basic",
	})
	folders, _ := store.UpsertFoldersDual(accID, []Folder{{DisplayName: "收件箱", FolderType: "inbox", EASRemoteID: "17"}}, true)
	inbox := folders[0]
	t1 := time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)
	t2 := t1.Add(10 * time.Minute) // 超出指纹时间容差，只能靠 Message-ID 命中

	// 外网 EAS 先收到的邮件：本地 remote_id 为稳定内容指纹
	if err := store.UpsertMessageSummariesDual([]MessageSummary{{
		AccountID: accID, FolderID: inbox.ID, EASRemoteID: "17:1",
		ConversationID:    "11111111111111111111111111111111",
		InternetMessageID: "<synthetic-mid-a@example.org>",
		Subject:           "合成标题甲", SenderName: "发件人甲", SenderEmail: "sender-a@example.org",
		ReceivedAt: t1.UnixMilli(), BodyPreview: "合成正文甲",
	}}, true); err != nil {
		t.Fatalf("写入 EAS 邮件失败：%v", err)
	}
	beforeList, _ := store.ListMessages(MessageListQuery{AccountID: accID, View: "inbox"})
	if len(beforeList) != 1 || !strings.HasPrefix(beforeList[0].RemoteID, "eas:") {
		t.Fatalf("EAS 邮件应以稳定指纹存储：%+v", beforeList)
	}
	originalID := beforeList[0].ID
	if err := store.SaveCachedBody(originalID, "text", "", "合成正文甲", 10); err != nil {
		t.Fatalf("写入正文缓存失败：%v", err)
	}

	// 连上 VPN 后 EWS 再同步到同一封邮件：标题/时间与会话元数据均变化，但 Message-ID 相同（无尖括号）
	if err := store.UpsertMessageSummariesDual([]MessageSummary{{
		AccountID: accID, FolderID: inbox.ID, RemoteID: "AAMkADcx-synthetic-ews-a",
		ConversationID:    "different-conversation-id",
		InternetMessageID: "synthetic-mid-a@example.org",
		Subject:           "合成标题甲-更新", SenderName: "发件人甲", SenderEmail: "sender-a@example.org",
		ReceivedAt: t2.UnixMilli(),
	}}, false); err != nil {
		t.Fatalf("EWS 合并失败：%v", err)
	}
	afterList, _ := store.ListMessages(MessageListQuery{AccountID: accID, View: "inbox"})
	if len(afterList) != 1 {
		t.Fatalf("相同 Message-ID 应合并为同一行，实际 %d：%+v", len(afterList), afterList)
	}
	merged := afterList[0]
	if merged.ID != originalID || merged.RemoteID != "AAMkADcx-synthetic-ews-a" {
		t.Fatalf("合并应保留本地稳定主键并升级 EWS ItemId，实际 id=%q remote=%q", merged.ID, merged.RemoteID)
	}
	if _, _, text, ok, _ := store.GetCachedBody(originalID); !ok || text != "合成正文甲" {
		t.Fatalf("合并后应保留已有正文缓存，ok=%v text=%q", ok, text)
	}
}

// TestUpsertMessageSummariesDualDuplicateMessageIDFallsBackToFingerprint 回归补充要求：
// Message-ID 本地重复或同批次重复时不可靠，必须退回内容指纹，既不能按弱键硬并，也不能把不同邮件合二为一。
func TestUpsertMessageSummariesDualDuplicateMessageIDFallsBackToFingerprint(t *testing.T) {
	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	defer store.Close()

	accID := "acc-synth-mid-dup"
	_ = store.UpsertAccount(Account{
		ID: accID, Label: "合成测试邮箱", Email: "owner@example.org",
		Provider: ProviderExchangeEWS, Endpoint: "https://ews.example.org/EWS/Exchange.asmx",
		EASFallbackEndpoint: "https://eas.example.org/Microsoft-Server-ActiveSync", AuthMode: "basic",
	})
	folders, _ := store.UpsertFoldersDual(accID, []Folder{{DisplayName: "收件箱", FolderType: "inbox", EASRemoteID: "17"}}, true)
	inbox := folders[0]
	t1 := time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)
	t2 := t1.Add(time.Hour)

	// 两条不同邮件误带相同 Message-ID：指纹不同，应各自入库为 2 行
	if err := store.UpsertMessageSummariesDual([]MessageSummary{
		{
			AccountID: accID, FolderID: inbox.ID, EASRemoteID: "17:1",
			ConversationID:    "11111111111111111111111111111111",
			InternetMessageID: "<dup-mid@example.org>",
			Subject:           "合成标题甲", SenderEmail: "sender-a@example.org", ReceivedAt: t1.UnixMilli(),
		},
		{
			AccountID: accID, FolderID: inbox.ID, EASRemoteID: "17:2",
			ConversationID:    "22222222222222222222222222222222",
			InternetMessageID: "<dup-mid@example.org>",
			Subject:           "合成标题乙", SenderEmail: "sender-b@example.org", ReceivedAt: t2.UnixMilli(),
		},
	}, true); err != nil {
		t.Fatalf("写入重复 Message-ID 邮件失败：%v", err)
	}
	firstList, _ := store.ListMessages(MessageListQuery{AccountID: accID, View: "inbox"})
	if len(firstList) != 2 {
		t.Fatalf("重复 Message-ID 的不同邮件不应被合并，期望 2 行实际 %d：%+v", len(firstList), firstList)
	}
	var idA, idB string
	for _, m := range firstList {
		if m.Subject == "合成标题甲" {
			idA = m.ID
		}
		if m.Subject == "合成标题乙" {
			idB = m.ID
		}
	}

	// 本地已有两条相同 Message-ID 时，新同步邮件即使携带该 Message-ID，也只能按内容指纹命中其中一条
	if err := store.UpsertMessageSummariesDual([]MessageSummary{{
		AccountID: accID, FolderID: inbox.ID, EASRemoteID: "17:3",
		ConversationID:    "11111111111111111111111111111111",
		InternetMessageID: "dup-mid@example.org",
		Subject:           "合成标题甲", SenderEmail: "sender-a@example.org", ReceivedAt: t1.UnixMilli(),
	}}, true); err != nil {
		t.Fatalf("写入重复 Message-ID 更新失败：%v", err)
	}
	secondList, _ := store.ListMessages(MessageListQuery{AccountID: accID, View: "inbox"})
	if len(secondList) != 2 {
		t.Fatalf("重复 Message-ID 场景不得新增或合并行，期望 2 行实际 %d", len(secondList))
	}
	if got, _ := store.GetMessageSummary(idA); got.EASRemoteID != "17:3" {
		t.Fatalf("内容指纹命中的邮件甲应更新映射为 17:3，实际 %q", got.EASRemoteID)
	}
	if got, _ := store.GetMessageSummary(idB); got.EASRemoteID != "17:2" {
		t.Fatalf("邮件乙不应被重复 Message-ID 误合并，实际映射 %q", got.EASRemoteID)
	}

	// 同批次两条新邮件共用同一 Message-ID：Message-ID 视为不可靠，按指纹分别插入
	if err := store.UpsertMessageSummariesDual([]MessageSummary{
		{
			AccountID: accID, FolderID: inbox.ID, EASRemoteID: "17:7",
			ConversationID:    "33333333333333333333333333333333",
			InternetMessageID: "<same-batch-dup@example.org>",
			Subject:           "合成标题丙", SenderEmail: "sender-c@example.org", ReceivedAt: t1.UnixMilli(),
		},
		{
			AccountID: accID, FolderID: inbox.ID, EASRemoteID: "17:8",
			ConversationID:    "44444444444444444444444444444444",
			InternetMessageID: "<same-batch-dup@example.org>",
			Subject:           "合成标题丁", SenderEmail: "sender-d@example.org", ReceivedAt: t2.UnixMilli(),
		},
	}, true); err != nil {
		t.Fatalf("写入同批次重复 Message-ID 失败：%v", err)
	}
	finalList, _ := store.ListMessages(MessageListQuery{AccountID: accID, View: "inbox"})
	if len(finalList) != 4 {
		t.Fatalf("同批次重复 Message-ID 的两封不同邮件应各自入库，期望 4 行实际 %d", len(finalList))
	}
}

// TestCheckFetchedBodyOwnershipPrefersMessageID 验证按协议 ID 取回正文后的归属校验：
// Message-ID 一致且无头部冲突时优先判归属；Message-ID 不一致直接拒绝；缺失时退回内容指纹。
func TestCheckFetchedBodyOwnershipPrefersMessageID(t *testing.T) {
	t0 := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC).UnixMilli()
	summary := MessageSummary{
		InternetMessageID: "<mid-a@example.org>",
		Subject:           "合成标题甲",
		SenderEmail:       "sender-a@example.org",
		ReceivedAt:        t0,
	}
	base := RemoteBodyResult{
		InternetMessageID: "mid-a@example.org",
		Subject:           "合成标题甲",
		SenderEmail:       "sender-a@example.org",
		ReceivedAt:        t0 + 2000,
	}
	if got := checkFetchedBodyOwnership(summary, base, false); got != easOwnershipMatched {
		t.Fatalf("Message-ID 规范化一致应判定归属匹配，实际 %v", got)
	}
	wrongMID := base
	wrongMID.InternetMessageID = "mid-b@example.org"
	if got := checkFetchedBodyOwnership(summary, wrongMID, false); got != easOwnershipMismatch {
		t.Fatalf("Message-ID 不一致应判定归属失配，实际 %v", got)
	}
	conflictSubject := base
	conflictSubject.Subject = "合成标题不同"
	if got := checkFetchedBodyOwnership(summary, conflictSubject, false); got != easOwnershipMismatch {
		t.Fatalf("Message-ID 相同但标题冲突仍应拒绝，实际 %v", got)
	}
	noMID := base
	noMID.InternetMessageID = ""
	if got := checkFetchedBodyOwnership(summary, noMID, false); got != easOwnershipMatched {
		t.Fatalf("Message-ID 缺失时应退回指纹匹配，实际 %v", got)
	}
}

// TestEASSyncKeyResetInvalidatesOldServerIDsAndRemapsByFingerprint 回归补充要求：
// EAS 每次 SyncKey=0 重同步先作废旧 eas_remote_id，再按服务器元数据+内容指纹重映射；
// 纯 EAS 邮件的本地主键来自稳定内容指纹，不来自协议 ServerId。
func TestEASSyncKeyResetInvalidatesOldServerIDsAndRemapsByFingerprint(t *testing.T) {
	dateA := "2026-12-15T10:00:00.000Z"
	dateB := "2026-12-14T09:00:00.000Z"
	cfg := &syntheticEASBodyServer{syncAdds: []syntheticEASMessage{
		syntheticBodyMessage("17:1", "合成标题甲", `"发件人甲" <sender-a@example.org>`, dateA, "11111111111111111111111111111111", ""),
	}}
	server := newSyntheticEASBodyServer(t, cfg)

	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	defer store.Close()
	acc := Account{ID: "acc-synth-eas-reset", Label: "合成测试邮箱", Email: "owner@example.org", Provider: ProviderExchangeEAS, Endpoint: server.URL, AuthMode: "eas-basic", SyncWindowDays: 30, MaxBodyCacheMB: 10}
	_ = store.UpsertAccount(acc)
	creds := newCredentialStoreWithBackend(newMemorySecretBackend())
	_ = creds.SaveAccountSecret(acc.ID, AccountSecret{AuthMode: "eas-basic", Username: "owner@example.org", Password: "anon-pass", DeviceID: "APPLSYNTHETICDEVICE000001", ProtocolVersion: "14.1", PolicyKey: "PK-SYNTH"})
	folders, _ := store.UpsertFoldersDual(acc.ID, []Folder{{DisplayName: "收件箱", FolderType: "inbox", EASRemoteID: "17"}}, true)
	inbox := folders[0]
	svc := &MailService{store: store, creds: creds, easClient: newEASClient(server.Client())}

	if _, err := svc.SyncFolder(context.Background(), acc.ID, inbox.ID); err != nil {
		t.Fatalf("首次 EAS 同步失败：%v", err)
	}
	first, _ := store.ListMessages(MessageListQuery{AccountID: acc.ID, View: "inbox"})
	if len(first) != 1 || first[0].EASRemoteID != "17:1" {
		t.Fatalf("首次同步应写入 1 封邮件并映射 17:1：%+v", first)
	}
	if !strings.HasPrefix(first[0].RemoteID, "eas:") || first[0].ID == messageLocalID(acc.ID, "17:1") {
		t.Fatalf("EAS 邮件本地 remote_id/主键必须由客户端稳定指纹生成而非协议 ServerId：id=%q remote=%q", first[0].ID, first[0].RemoteID)
	}
	idA := first[0].ID

	// 服务端 SyncKey 重置重编号：原邮件甲改为 17:9，新邮件乙复用 17:1
	cfg.setSyncAdds([]syntheticEASMessage{
		syntheticBodyMessage("17:9", "合成标题甲", `"发件人甲" <sender-a@example.org>`, dateA, "11111111111111111111111111111111", ""),
		syntheticBodyMessage("17:1", "合成标题乙", `"发件人乙" <sender-b@example.org>`, dateB, "22222222222222222222222222222222", ""),
	})
	if _, err := svc.SyncFolder(context.Background(), acc.ID, inbox.ID); err != nil {
		t.Fatalf("重编号后 EAS 同步失败：%v", err)
	}
	second, _ := store.ListMessages(MessageListQuery{AccountID: acc.ID, View: "inbox"})
	if len(second) != 2 {
		t.Fatalf("重编号后应保留原邮件并新增另一封，期望 2 行实际 %d：%+v", len(second), second)
	}
	var idB string
	for _, m := range second {
		switch m.Subject {
		case "合成标题甲":
			if m.ID != idA || m.EASRemoteID != "17:9" {
				t.Fatalf("原邮件甲应按指纹重映射到 17:9 且保持本地主键，实际 id=%q eas=%q", m.ID, m.EASRemoteID)
			}
		case "合成标题乙":
			idB = m.ID
			if m.EASRemoteID != "17:1" {
				t.Fatalf("新邮件乙应映射到 17:1，实际 %q", m.EASRemoteID)
			}
		}
	}
	if idB == "" || idB == idA {
		t.Fatalf("新邮件应使用独立本地主键：idA=%q idB=%q", idA, idB)
	}

	// 再次 SyncKey 重置后，页面外的旧邮件不得继续沿用上一同步状态的 ServerId
	cfg.setSyncAdds([]syntheticEASMessage{
		syntheticBodyMessage("17:2", "合成标题乙", `"发件人乙" <sender-b@example.org>`, dateB, "22222222222222222222222222222222", ""),
	})
	if _, err := svc.SyncFolder(context.Background(), acc.ID, inbox.ID); err != nil {
		t.Fatalf("再次重置后 EAS 同步失败：%v", err)
	}
	afterA, _ := store.GetMessageSummary(idA)
	afterB, _ := store.GetMessageSummary(idB)
	if afterA.EASRemoteID != "" {
		t.Fatalf("SyncKey 重置后页面外旧邮件的 ServerId 映射应失效，实际 %q", afterA.EASRemoteID)
	}
	if afterB.EASRemoteID != "17:2" {
		t.Fatalf("页面内邮件乙应按指纹重映射为 17:2，实际 %q", afterB.EASRemoteID)
	}
}

// TestRepairEASRemoteIDCollisionsInvalidatesVerifiedBodies 回归补充要求（Thunderbird Repair Folder 思路）：
// 检测 eas_remote_id 重复 → 清理该目录冲突映射 → 失效/清理受影响邮件正文与附件缓存；非冲突邮件缓存不受影响。
func TestRepairEASRemoteIDCollisionsInvalidatesVerifiedBodies(t *testing.T) {
	dir := t.TempDir()
	store, err := openMailStore(dir)
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	acc := Account{ID: "acc-synth-repair", Label: "合成测试邮箱", Email: "owner@example.org", Provider: ProviderExchangeEAS, Endpoint: "https://eas.example.org/Microsoft-Server-ActiveSync", AuthMode: "eas-basic"}
	_ = store.UpsertAccount(acc)
	folders, _ := store.UpsertFoldersDual(acc.ID, []Folder{{DisplayName: "收件箱", FolderType: "inbox", EASRemoteID: "17"}}, true)
	inbox := folders[0]
	baseTime := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	msgs := []MessageSummary{
		{ID: "msg-repair-a", AccountID: acc.ID, FolderID: inbox.ID, RemoteID: "eas:111111111111111111111111", EASRemoteID: "17:1", Subject: "合成标题甲", SenderEmail: "sender-a@example.org", ReceivedAt: baseTime.UnixMilli()},
		{ID: "msg-repair-b", AccountID: acc.ID, FolderID: inbox.ID, RemoteID: "eas:222222222222222222222222", EASRemoteID: "17:1", Subject: "合成标题乙", SenderEmail: "sender-b@example.org", ReceivedAt: baseTime.Add(time.Hour).UnixMilli()},
		{ID: "msg-repair-c", AccountID: acc.ID, FolderID: inbox.ID, RemoteID: "eas:333333333333333333333333", EASRemoteID: "17:9", Subject: "合成标题丙", SenderEmail: "sender-c@example.org", ReceivedAt: baseTime.Add(2 * time.Hour).UnixMilli()},
	}
	if err := store.UpsertMessageSummaries(msgs); err != nil {
		t.Fatalf("写入待修复邮件失败：%v", err)
	}
	_ = store.SaveCachedBody("msg-repair-a", "text", "", "独有正文词甲", 10)
	_ = store.SaveCachedBody("msg-repair-b", "text", "", "独有正文词乙", 10)
	_ = store.SaveCachedBody("msg-repair-c", "text", "", "独有正文词丙", 10)
	_ = store.UpsertAttachments("msg-repair-a", []AttachmentMeta{{ID: "att-repair-a", MessageID: "msg-repair-a", RemoteID: "17:1:0", Name: "合成附件甲.txt"}})
	_ = store.Close()

	reopened, err := openMailStore(dir)
	if err != nil {
		t.Fatalf("重新打开数据库失败：%v", err)
	}
	defer reopened.Close()
	for _, id := range []string{"msg-repair-a", "msg-repair-b"} {
		if _, _, _, ok, _ := reopened.GetCachedBody(id); ok {
			t.Fatalf("冲突邮件 %s 的现有版本正文缓存也应失效", id)
		}
		got, _ := reopened.GetMessageSummary(id)
		if got.EASRemoteID != "" || got.BodyCached {
			t.Fatalf("冲突邮件 %s 应清空 ServerId 与 body_cached，实际 eas=%q cached=%v", id, got.EASRemoteID, got.BodyCached)
		}
	}
	if atts, _ := reopened.ListAttachments("msg-repair-a"); len(atts) != 0 {
		t.Fatalf("冲突邮件附件缓存应清理：%+v", atts)
	}
	if hits, _ := reopened.SearchLocal(acc.ID, "独有正文词甲", 10); len(hits) != 0 {
		t.Fatalf("冲突邮件 FTS 正文索引应清空，实际：%+v", hits)
	}
	if _, _, textC, ok, _ := reopened.GetCachedBody("msg-repair-c"); !ok || textC != "独有正文词丙" {
		t.Fatalf("非冲突邮件正文缓存应保留，ok=%v text=%q", ok, textC)
	}
	if gotC, _ := reopened.GetMessageSummary("msg-repair-c"); gotC.EASRemoteID != "17:9" || !gotC.BodyCached {
		t.Fatalf("非冲突邮件映射与缓存状态不应受影响：%+v", gotC)
	}
}
