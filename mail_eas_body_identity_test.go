package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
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
	date        string
	convID      string
	html        string
	attachments []syntheticEASAttachment
}

// syntheticEASBodyServer 模拟会复用 ServerId 的 ActiveSync 服务器：
// itemByServerID 可故意让旧 ServerId 指向另一封邮件，用于验证正文归属校验与自愈路径。
type syntheticEASBodyServer struct {
	syncAdds       []syntheticEASMessage
	itemByServerID map[string]syntheticEASMessage
	itemByLongID   map[string]syntheticEASMessage
	searchResults  []syntheticEASMessage
	searchEnabled  bool
	itemCalls      atomic.Int32
	searchCalls    atomic.Int32
	syncCalls      atomic.Int32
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
			adds := make([]*wbNode, 0, len(cfg.syncAdds))
			for _, m := range cfg.syncAdds {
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
