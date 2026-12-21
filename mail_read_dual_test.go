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

// easReadTestRecord 记录模拟 ActiveSync 服务器收到的回写内容。
type easReadTestRecord struct {
	collectionID string
	serverID     string
	read         string
	flagStatus   string
	categories   []string
	replySource  string
	syncCalls    int
	serverIDs    []string // 每次 Change 使用的 ServerId，便于校验自愈后是否换用新 ID
}

// easRefreshAdd 描述目录刷新（ServerId 过期自愈）时返回的服务器邮件快照。
type easRefreshAdd struct {
	serverID   string
	subject    string
	from       string
	date       string
	read       string   // 默认 "0"（服务器尚未被本次回写修改）
	flagStatus string   // 可选："2" 表示 flagged
	categories []string // 可选：服务器旧分类标签
}

// newEASReadTestServer 构造模拟 ActiveSync 服务器：
// onChange 返回该次 Sync Change 的 Status（"1" 成功，其余如 "6"/"8"/"5" 为失败）；nil 视为成功。
// refreshAdd 非空时，在目录刷新（无 Commands 的 Sync）响应中返回该 ServerId 的 Add 邮件，用于验证过期 ServerId 自愈。
func newEASReadTestServer(t *testing.T, onChange func(rec easReadTestRecord) string, refreshAdd *easRefreshAdd) (*httptest.Server, *easReadTestRecord) {
	t.Helper()
	rec := &easReadTestRecord{}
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
		switch cmd {
		case "SmartReply":
			if src := reqTree.child("Source"); src != nil {
				rec.replySource = src.childText("FolderId") + "/" + src.childText("ItemId")
			}
			w.WriteHeader(http.StatusOK)
		case "Sync":
			rec.syncCalls++
			col := reqTree.child("Collections").child("Collection")
			colID := col.childText("CollectionId")
			if col.childText("SyncKey") == "0" {
				writeWB(wbElem(cpAirSync, "Sync",
					wbElem(cpAirSync, "Collections",
						wbElem(cpAirSync, "Collection",
							wbText(cpAirSync, "SyncKey", "sk-init"),
							wbText(cpAirSync, "CollectionId", colID),
							wbText(cpAirSync, "Status", "1"),
						),
					),
				))
				return
			}
			if cmds := col.child("Commands"); cmds != nil {
				reqSK := strings.TrimSpace(col.childText("SyncKey"))
				if reqSK == "" || reqSK == "0" {
					http.Error(w, "invalid SyncKey for Sync Change", http.StatusBadRequest)
					return
				}
				if ch := cmds.child("Change"); ch != nil {
					rec.collectionID = colID
					rec.serverID = ch.childText("ServerId")
					rec.serverIDs = append(rec.serverIDs, rec.serverID)
					if ad := ch.child("ApplicationData"); ad != nil {
						if v := ad.childText("Read"); v != "" {
							rec.read = v
						}
						if fl := ad.child("Flag"); fl != nil {
							rec.flagStatus = fl.childText("FlagStatus")
						}
						if cats := ad.child("Categories"); cats != nil {
							var names []string
							for _, c := range cats.children("Category") {
								names = append(names, strings.TrimSpace(c.Text))
							}
							rec.categories = names
						}
					}
					st := "1"
					if onChange != nil {
						if got := onChange(*rec); got != "" {
							st = got
						}
					}
					writeWB(wbElem(cpAirSync, "Sync",
						wbElem(cpAirSync, "Collections",
							wbElem(cpAirSync, "Collection",
								wbText(cpAirSync, "SyncKey", fmt.Sprintf("sk-next-%d", rec.syncCalls)),
								wbText(cpAirSync, "CollectionId", colID),
								wbText(cpAirSync, "Status", "1"),
								wbElem(cpAirSync, "Responses",
									wbElem(cpAirSync, "Change",
										wbText(cpAirSync, "ServerId", rec.serverID),
										wbText(cpAirSync, "Status", st),
									),
								),
							),
						),
					))
				}
				return
			}
			// 目录刷新（无 Commands）：用于服务端 ServerId 过期后的自愈重试
			var cmdsResp []*wbNode
			if refreshAdd != nil {
				readVal := refreshAdd.read
				if readVal == "" {
					readVal = "0"
				}
				appData := []*wbNode{
					wbText(cpEmail, "Subject", refreshAdd.subject),
					wbText(cpEmail, "From", refreshAdd.from),
					wbText(cpEmail, "DateReceived", refreshAdd.date),
					wbText(cpEmail, "Read", readVal),
				}
				if refreshAdd.flagStatus != "" {
					appData = append(appData, wbElem(cpEmail, "Flag", wbText(cpEmail, "FlagStatus", refreshAdd.flagStatus)))
				}
				if len(refreshAdd.categories) > 0 {
					var catNodes []*wbNode
					for _, c := range refreshAdd.categories {
						catNodes = append(catNodes, wbText(cpEmail, "Category", c))
					}
					appData = append(appData, wbElem(cpEmail, "Categories", catNodes...))
				}
				cmdsResp = append(cmdsResp, wbElem(cpAirSync, "Add",
					wbText(cpAirSync, "ServerId", refreshAdd.serverID),
					wbElem(cpAirSync, "ApplicationData", appData...),
				))
			}
			writeWB(wbElem(cpAirSync, "Sync",
				wbElem(cpAirSync, "Collections",
					wbElem(cpAirSync, "Collection",
						wbText(cpAirSync, "SyncKey", "sk-3"),
						wbText(cpAirSync, "CollectionId", colID),
						wbText(cpAirSync, "Status", "1"),
						wbElem(cpAirSync, "Commands", cmdsResp...),
					),
				),
			))
		default:
			http.NotFound(w, r)
		}
	}))
	return srv, rec
}

type dualReadFixture struct {
	svc      *MailService
	store    *MailStore
	acc      Account
	inboxID  string
	folder   Folder
	msg      MessageSummary
	received time.Time
}

// newDualReadFixture 构造双通道 EWS 账号（带 EAS 备用通道）及一封「外网 EAS 收取」的未读邮件，
// 且不设置 EAS 熔断窗口（模拟空闲超过 60s 或重启后点击预览）。
func newDualReadFixture(t *testing.T, easURL string) dualReadFixture {
	t.Helper()
	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	t.Cleanup(func() { store.Close() })

	acc := Account{
		ID:                  "acc-dual-eas-read",
		Label:               "公司 Exchange",
		Email:               "alex@example.com",
		DisplayName:         "张明",
		Provider:            ProviderExchangeEWS,
		Endpoint:            "https://mail.corp.example.com/EWS/Exchange.asmx",
		EASFallbackEndpoint: easURL,
		AuthMode:            "basic",
	}
	_ = store.UpsertAccount(acc)
	creds := newCredentialStoreWithBackend(newMemorySecretBackend())
	_ = creds.SaveAccountSecret(acc.ID, AccountSecret{
		AuthMode:        "basic",
		Username:        "alex@example.com",
		Password:        "secret",
		DeviceID:        "APPLTESTDEVICE123456789012",
		ProtocolVersion: "14.1",
		PolicyKey:       "PK-1",
	})

	inbox := Folder{
		ID: "fld-inbox", AccountID: acc.ID,
		RemoteID:    "AAMkADcx-inbox-ews-id",
		EASRemoteID: "17",
		DisplayName: "收件箱", FolderType: "inbox",
		UnreadCount: 1,
	}
	_ = store.UpsertFolders([]Folder{inbox})
	if _, err := store.UpsertFoldersDual(acc.ID, []Folder{{DisplayName: "收件箱", FolderType: "inbox", EASRemoteID: "17"}}, true); err != nil {
		t.Fatalf("写入 EAS 目录映射失败：%v", err)
	}
	if err := store.UpdateFolderEASSyncKey(inbox.ID, "17", "sk-ready-0"); err != nil {
		t.Fatalf("写入目录初始 EASSyncKey 失败：%v", err)
	}
	if f, gErr := store.GetFolder(inbox.ID); gErr == nil {
		inbox = f
	}

	received := time.Date(2026, 12, 15, 12, 34, 48, 137000000, time.UTC)
	msg := MessageSummary{
		ID:          "msg-eas-unread",
		AccountID:   acc.ID,
		FolderID:    inbox.ID,
		RemoteID:    "eas:0a1b2c3d4e5f60718293a4b5",
		EASRemoteID: "17:1",
		Subject:     "外网收到的未读邮件",
		SenderName:  "同事",
		SenderEmail: "colleague@example.com",
		ReceivedAt:  received.UnixMilli(),
		IsRead:      false,
	}
	_ = store.UpsertMessageSummaries([]MessageSummary{msg})

	svc := &MailService{
		store:     store,
		creds:     creds,
		ewsClient: newEWSClient(httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})).Client().Transport),
	}
	return dualReadFixture{svc: svc, store: store, acc: acc, inboxID: inbox.ID, folder: inbox, msg: msg, received: received}
}

// TestSetMessageReadOnEASFetchedMessageOutsideEASWindow 回归：外网（EAS 熔断窗口已过期）预览 EAS 收取的邮件，
// SetMessageRead 必须真正通过 EAS 回写已读，而不是被 EWS 侧 no-op 短路成"成功"。
func TestSetMessageReadOnEASFetchedMessageOutsideEASWindow(t *testing.T) {
	easSrv, rec := newEASReadTestServer(t, nil, nil)
	defer easSrv.Close()

	f := newDualReadFixture(t, easSrv.URL)
	f.svc.easClient = newEASClient(easSrv.Client())

	if err := f.svc.SetMessageRead(context.Background(), f.msg.ID, true); err != nil {
		t.Fatalf("SetMessageRead 失败：%v", err)
	}
	if rec.serverID != "17:1" || rec.collectionID != "17" || rec.read != "1" {
		t.Fatalf("期望通过 EAS 回写 17/17:1 Read=1，实际 collection=%q serverID=%q read=%q syncCalls=%d",
			rec.collectionID, rec.serverID, rec.read, rec.syncCalls)
	}
	updated, err := f.store.GetMessageSummary(f.msg.ID)
	if err != nil || !updated.IsRead {
		t.Fatalf("本地已读状态未更新：%+v err=%v", updated, err)
	}
	accs, _ := f.svc.ListAccounts()
	if len(accs) != 1 || accs[0].ActiveTransport != "eas" {
		t.Fatalf("外网 EAS 写入成功后通道状态应保持 eas，实际：%+v", accs)
	}
}

// TestSetMessageReadStaleEASServerIDSelfHeals 回归：新邮件顺延导致本地 ServerId 过期（状态码 6），
// 应自动刷新目录映射并用新 ServerId 重试一次成功，而不是静默失败。
func TestSetMessageReadStaleEASServerIDSelfHeals(t *testing.T) {
	date := time.Date(2026, 12, 15, 12, 34, 48, 137000000, time.UTC).Format("2006-01-02T15:04:05.000Z")
	easSrv, rec := newEASReadTestServer(t, func(r easReadTestRecord) string {
		if r.serverID == "17:1" {
			return "6" // 过期的 ServerId
		}
		return "1"
	}, &easRefreshAdd{
		serverID: "17:9",
		subject:  "外网收到的未读邮件",
		from:     `"同事" <colleague@example.com>`,
		date:     date,
	})
	defer easSrv.Close()

	f := newDualReadFixture(t, easSrv.URL)
	f.svc.easClient = newEASClient(easSrv.Client())

	if err := f.svc.SetMessageRead(context.Background(), f.msg.ID, true); err != nil {
		t.Fatalf("过期 ServerId 应自动刷新映射并重试成功，实际错误：%v", err)
	}
	if rec.serverID != "17:9" || rec.read != "1" {
		t.Fatalf("期望自愈后使用新 ServerId 17:9 回写 Read=1，实际 serverID=%q read=%q", rec.serverID, rec.read)
	}
	refreshed, _ := f.store.GetMessageSummary(f.msg.ID)
	if refreshed.EASRemoteID != "17:9" {
		t.Fatalf("目录刷新后本地 eas_remote_id 应更新为 17:9，实际 %q", refreshed.EASRemoteID)
	}
	if !refreshed.IsRead {
		t.Fatalf("自愈刷新目录快照（服务器仍为未读）后，应重新落库本次已读状态，实际 is_read=false")
	}
}

// TestSetMessageReadEASFailureSurfacesError 回归：EAS 回写失败（非过期类）必须返回错误，不得静默当作成功。
func TestSetMessageReadEASFailureSurfacesError(t *testing.T) {
	easSrv, rec := newEASReadTestServer(t, func(r easReadTestRecord) string { return "5" }, nil)
	defer easSrv.Close()

	f := newDualReadFixture(t, easSrv.URL)
	f.svc.easClient = newEASClient(easSrv.Client())

	err := f.svc.SetMessageRead(context.Background(), f.msg.ID, true)
	if err == nil {
		t.Fatalf("EAS 回写返回状态码 5 时必须返回错误，不能静默成功（record=%+v）", rec)
	}
	if !strings.Contains(err.Error(), "状态码 5") {
		t.Fatalf("错误信息应包含 EAS 状态码便于诊断，实际：%v", err)
	}
}

// TestPureEASSetMessageReadUsesEASIDs 回归：纯 EAS 账号回写已读必须使用 EAS ServerId / CollectionId
// （本地 remote_id 存储为 eas: 前缀指纹，不能直接当 EAS ID 传给服务器）。
func TestPureEASSetMessageReadUsesEASIDs(t *testing.T) {
	easSrv, rec := newEASReadTestServer(t, nil, nil)
	defer easSrv.Close()

	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	defer store.Close()

	acc := Account{
		ID:       "acc-pure-eas",
		Label:    "公司 ActiveSync",
		Email:    "alex@example.com",
		Provider: ProviderExchangeEAS,
		Endpoint: easSrv.URL,
		AuthMode: "eas-basic",
	}
	_ = store.UpsertAccount(acc)
	creds := newCredentialStoreWithBackend(newMemorySecretBackend())
	_ = creds.SaveAccountSecret(acc.ID, AccountSecret{
		AuthMode:        "eas-basic",
		Username:        "alex@example.com",
		Password:        "secret",
		DeviceID:        "APPLTESTDEVICE123456789012",
		ProtocolVersion: "14.1",
		PolicyKey:       "PK-1",
	})
	folders, err := store.UpsertFoldersDual(acc.ID, []Folder{{DisplayName: "收件箱", FolderType: "inbox", EASRemoteID: "17"}}, true)
	if err != nil || len(folders) != 1 || folders[0].RemoteID != "eas:17" {
		t.Fatalf("纯 EAS 目录应按 eas: 前缀指纹存储：%+v err=%v", folders, err)
	}
	inbox := folders[0]
	if err := store.UpdateFolderEASSyncKey(inbox.ID, "17", "sk-ready-0"); err != nil {
		t.Fatalf("写入目录初始 EASSyncKey 失败：%v", err)
	}

	received := time.Date(2026, 12, 15, 12, 34, 48, 137000000, time.UTC)
	if err := store.UpsertMessageSummariesDual([]MessageSummary{{
		AccountID:   acc.ID,
		FolderID:    inbox.ID,
		EASRemoteID: "17:1",
		Subject:     "纯 EAS 未读邮件",
		SenderName:  "同事",
		SenderEmail: "colleague@example.com",
		ReceivedAt:  received.UnixMilli(),
	}}, true); err != nil {
		t.Fatalf("写入 EAS 邮件失败：%v", err)
	}
	msgs, _ := store.ListMessages(MessageListQuery{AccountID: acc.ID, View: "inbox"})
	if len(msgs) != 1 || !strings.HasPrefix(msgs[0].RemoteID, "eas:") || msgs[0].EASRemoteID != "17:1" {
		t.Fatalf("纯 EAS 邮件应按 eas: 指纹 + eas_remote_id 存储：%+v", msgs)
	}

	svc := &MailService{
		store:     store,
		creds:     creds,
		ewsClient: newEWSClient(easSrv.Client().Transport),
		easClient: newEASClient(easSrv.Client()),
	}
	if err := svc.SetMessageRead(context.Background(), msgs[0].ID, true); err != nil {
		t.Fatalf("纯 EAS SetMessageRead 失败：%v", err)
	}
	if rec.collectionID != "17" || rec.serverID != "17:1" || rec.read != "1" {
		t.Fatalf("纯 EAS 回写应使用 CollectionId=17 / ServerId=17:1，实际 collection=%q serverID=%q read=%q",
			rec.collectionID, rec.serverID, rec.read)
	}
}

// TestEASFetchedItemWritesRouteThroughEAS 回归：双通道账号在外网窗口外对 EAS 收取的邮件
// 星标 / 分类 / 回复也应走 EAS，而不是被 EWS 侧短路或报错。
func TestEASFetchedItemWritesRouteThroughEAS(t *testing.T) {
	easSrv, rec := newEASReadTestServer(t, nil, nil)
	defer easSrv.Close()

	f := newDualReadFixture(t, easSrv.URL)
	f.svc.easClient = newEASClient(easSrv.Client())
	ctx := context.Background()

	// 星标：应通过 EAS 回写 FlagStatus=2
	if starred, err := f.svc.ToggleLocalStar(ctx, f.msg.ID); err != nil || !starred {
		t.Fatalf("ToggleLocalStar 失败：starred=%v err=%v", starred, err)
	}
	if rec.flagStatus != "2" || rec.serverID != "17:1" {
		t.Fatalf("星标应通过 EAS 回写 FlagStatus=2，实际 serverID=%q flag=%q", rec.serverID, rec.flagStatus)
	}

	// 分类标签：应通过 EAS 回写 Category
	if _, err := f.svc.UpdateMessageCategories(ctx, f.msg.ID, []string{"重要"}); err != nil {
		t.Fatalf("UpdateMessageCategories 失败：%v", err)
	}
	if len(rec.categories) != 1 || rec.categories[0] != "重要" || rec.serverID != "17:1" {
		t.Fatalf("分类应通过 EAS 回写 Category=重要，实际 serverID=%q categories=%v", rec.serverID, rec.categories)
	}

	// 回复：应通过 EAS SmartReply 并带上正确的 FolderId/ItemId
	if err := f.svc.ReplyMail(ctx, ReplyMailInput{AccountID: f.acc.ID, MessageID: f.msg.ID, Body: "收到，谢谢"}); err != nil {
		t.Fatalf("ReplyMail 失败：%v", err)
	}
	if rec.replySource != "17/17:1" {
		t.Fatalf("回复应走 EAS SmartReply 并使用 17/17:1，实际：%q", rec.replySource)
	}
}

// newEASChangeResponseServer 构造模拟 ActiveSync 服务器：SyncKey=0 返回 sk-1，Sync Change 返回 step2Response 构造的响应树。
func newEASChangeResponseServer(t *testing.T, step2Response func(colID string) *wbNode) *httptest.Server {
	t.Helper()
	return httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodOptions {
			w.Header().Set("MS-ASProtocolVersions", "14.1")
			w.WriteHeader(http.StatusOK)
			return
		}
		if r.URL.Query().Get("Cmd") != "Sync" {
			http.NotFound(w, r)
			return
		}
		rawReq, _ := io.ReadAll(r.Body)
		reqTree, _ := wbxmlDecode(rawReq)
		col := reqTree.child("Collections").child("Collection")
		colID := col.childText("CollectionId")
		var node *wbNode
		if col.childText("SyncKey") == "0" {
			node = wbElem(cpAirSync, "Sync", wbElem(cpAirSync, "Collections", wbElem(cpAirSync, "Collection",
				wbText(cpAirSync, "SyncKey", "sk-1"),
				wbText(cpAirSync, "CollectionId", colID),
				wbText(cpAirSync, "Status", "1"),
			)))
		} else {
			if cmds := col.child("Commands"); cmds != nil {
				reqSK := strings.TrimSpace(col.childText("SyncKey"))
				if reqSK == "" || reqSK == "0" {
					http.Error(w, "invalid SyncKey for Sync Change", http.StatusBadRequest)
					return
				}
			}
			node = step2Response(colID)
		}
		b, _ := wbxmlEncode(node)
		w.Header().Set("Content-Type", "application/vnd.ms-sync.wbxml")
		_, _ = w.Write(b)
	}))
}

// TestSetMessageReadEASGlobalSyncStatusErrorSurfaces 回归：Step 2 返回顶层全局错误（<Sync><Status>12</Status></Sync>，
// 响应不含 Collections）时必须报错，不得静默当作成功。
func TestSetMessageReadEASGlobalSyncStatusErrorSurfaces(t *testing.T) {
	srv := newEASChangeResponseServer(t, func(colID string) *wbNode {
		return wbElem(cpAirSync, "Sync", wbText(cpAirSync, "Status", "12"))
	})
	defer srv.Close()

	f := newDualReadFixture(t, srv.URL)
	f.svc.easClient = newEASClient(srv.Client())

	err := f.svc.SetMessageRead(context.Background(), f.msg.ID, true)
	if err == nil || !strings.Contains(err.Error(), "状态码 12") {
		t.Fatalf("顶层 <Sync><Status>12</Status> 应返回明确错误，实际 err=%v", err)
	}
}

// TestSetMessageReadEASMissingCollectionsSurfacesError 回归：Step 2 响应既无 Collections 也无顶层成功状态时必须报错。
func TestSetMessageReadEASMissingCollectionsSurfacesError(t *testing.T) {
	srv := newEASChangeResponseServer(t, func(colID string) *wbNode {
		return wbElem(cpAirSync, "Sync")
	})
	defer srv.Close()

	f := newDualReadFixture(t, srv.URL)
	f.svc.easClient = newEASClient(srv.Client())

	err := f.svc.SetMessageRead(context.Background(), f.msg.ID, true)
	if err == nil || !strings.Contains(err.Error(), "未收到目录响应") {
		t.Fatalf("缺少 Collections 且无顶层成功状态时应返回错误，实际 err=%v", err)
	}
}

// TestMoveMessagesDualResolvesDynamicEASID 回归：老内网 EWS 邮件（初始无 eas_remote_id）在外网走 EAS 移动时，
// 动态解析出的 ServerId 必须用于回查移动映射并写回本地新的 eas_remote_id。
func TestMoveMessagesDualResolvesDynamicEASID(t *testing.T) {
	received := time.Date(2026, 12, 15, 13, 0, 0, 0, time.UTC)
	date := received.Format("2006-01-02T15:04:05.000Z")
	const moveSubject = "季度规划评审"

	var recSrcMsg, recSrcFld, recDstFld string
	easSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
		switch cmd {
		case "Sync":
			col := reqTree.child("Collections").child("Collection")
			colID := col.childText("CollectionId")
			if col.childText("SyncKey") == "0" {
				writeWB(wbElem(cpAirSync, "Sync", wbElem(cpAirSync, "Collections", wbElem(cpAirSync, "Collection",
					wbText(cpAirSync, "SyncKey", "sk-1"),
					wbText(cpAirSync, "CollectionId", colID),
					wbText(cpAirSync, "Status", "1"),
				))))
				return
			}
			writeWB(wbElem(cpAirSync, "Sync", wbElem(cpAirSync, "Collections", wbElem(cpAirSync, "Collection",
				wbText(cpAirSync, "SyncKey", "sk-2"),
				wbText(cpAirSync, "CollectionId", colID),
				wbText(cpAirSync, "Status", "1"),
				wbElem(cpAirSync, "Commands",
					wbElem(cpAirSync, "Add",
						wbText(cpAirSync, "ServerId", "17:7"),
						wbElem(cpAirSync, "ApplicationData",
							wbText(cpEmail, "Subject", moveSubject),
							wbText(cpEmail, "From", `"同事" <colleague@example.com>`),
							wbText(cpEmail, "DateReceived", date),
							wbText(cpEmail, "Read", "0"),
						),
					),
				),
			))))
		case "MoveItems":
			mv := reqTree.child("Move")
			recSrcMsg = mv.childText("SrcMsgId")
			recSrcFld = mv.childText("SrcFldId")
			recDstFld = mv.childText("DstFldId")
			writeWB(wbElem(cpMove, "MoveItems",
				wbElem(cpMove, "Response",
					wbText(cpMove, "SrcMsgId", recSrcMsg),
					wbText(cpMove, "Status", "3"),
					wbText(cpMove, "DstMsgId", "18:moved-17:7"),
				),
			))
		default:
			http.NotFound(w, r)
		}
	}))
	defer easSrv.Close()

	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	defer store.Close()

	acc := Account{
		ID: "acc-dual-move", Label: "公司 Exchange", Email: "alex@example.com", DisplayName: "张明",
		Provider: ProviderExchangeEWS, Endpoint: "https://mail.corp.example.com/EWS/Exchange.asmx",
		EASFallbackEndpoint: easSrv.URL, AuthMode: "basic",
	}
	_ = store.UpsertAccount(acc)
	creds := newCredentialStoreWithBackend(newMemorySecretBackend())
	_ = creds.SaveAccountSecret(acc.ID, AccountSecret{AuthMode: "basic", Username: "alex@example.com", Password: "secret", DeviceID: "APPLTESTDEVICE123456789012", ProtocolVersion: "14.1", PolicyKey: "PK-1"})

	inbox := Folder{ID: "fld-inbox", AccountID: acc.ID, RemoteID: "AAMkADcx-inbox", DisplayName: "收件箱", FolderType: "inbox"}
	archive := Folder{ID: "fld-archive", AccountID: acc.ID, RemoteID: "AAMkADcx-archive", DisplayName: "归档", FolderType: "custom"}
	_ = store.UpsertFolders([]Folder{inbox, archive})
	if _, err := store.UpsertFoldersDual(acc.ID, []Folder{
		{ID: "tmp-inbox-eas", DisplayName: "收件箱", FolderType: "inbox", EASRemoteID: "17"},
		{ID: "tmp-archive-eas", DisplayName: "归档", FolderType: "custom", EASRemoteID: "18"},
	}, true); err != nil {
		t.Fatalf("写入 EAS 目录映射失败：%v", err)
	}

	msg := MessageSummary{
		ID: "msg-ews-only", AccountID: acc.ID, FolderID: inbox.ID,
		RemoteID: "AAMkADcx-ews-msg-1", // 仅内网 EWS 收取过，无 eas_remote_id
		Subject:  moveSubject, SenderName: "同事", SenderEmail: "colleague@example.com",
		ReceivedAt: received.UnixMilli(), IsRead: false,
	}
	_ = store.UpsertMessageSummaries([]MessageSummary{msg})

	svc := &MailService{store: store, creds: creds, ewsClient: newEWSClient(easSrv.Client().Transport), easClient: newEASClient(easSrv.Client())}
	// 模拟处于外网 EAS 通道
	svc.markTransportActive(acc.ID, "eas", time.Minute)

	moved, err := svc.MoveMessages(context.Background(), MoveMessagesInput{MessageIDs: []string{msg.ID}, TargetFolderID: archive.ID})
	if err != nil || moved != 1 {
		t.Fatalf("双通道 EAS 移动失败：moved=%d err=%v", moved, err)
	}
	if recSrcMsg != "17:7" || recSrcFld != "17" || recDstFld != "18" {
		t.Fatalf("EAS MoveItems 应使用动态解析的 ServerId 17:7 / 17 -> 18，实际 src=%q fld=%q dst=%q", recSrcMsg, recSrcFld, recDstFld)
	}
	after, _ := store.GetMessageSummary(msg.ID)
	if after.FolderID != archive.ID || after.EASRemoteID != "18:moved-17:7" {
		t.Fatalf("移动后本地应更新到归档目录且回写新 eas_remote_id，实际 folder=%q easRemoteID=%q", after.FolderID, after.EASRemoteID)
	}
}

// TestPureEASMoveMessagesMissingIndexAbortsLocally 回归：纯 EAS 账号移动缺少 EAS 索引的邮件时必须报错中止，绝不本地误移动。
func TestPureEASMoveMessagesMissingIndexAbortsLocally(t *testing.T) {
	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	defer store.Close()

	acc := Account{ID: "acc-pure-move", Label: "公司 ActiveSync", Email: "alex@example.com", Provider: ProviderExchangeEAS, Endpoint: "https://eas.example.com/Microsoft-Server-ActiveSync", AuthMode: "eas-basic"}
	_ = store.UpsertAccount(acc)
	creds := newCredentialStoreWithBackend(newMemorySecretBackend())
	_ = creds.SaveAccountSecret(acc.ID, AccountSecret{AuthMode: "eas-basic", Username: "alex@example.com", Password: "secret", DeviceID: "APPLTESTDEVICE123456789012", ProtocolVersion: "14.1", PolicyKey: "PK-1"})

	folders, err := store.UpsertFoldersDual(acc.ID, []Folder{
		{ID: "tmp-inbox-eas", DisplayName: "收件箱", FolderType: "inbox", EASRemoteID: "17"},
		{ID: "tmp-archive-eas", DisplayName: "归档", FolderType: "custom", EASRemoteID: "18"},
	}, true)
	if err != nil || len(folders) != 2 {
		t.Fatalf("写入纯 EAS 目录失败：%+v err=%v", folders, err)
	}
	inbox, archive := folders[0], folders[1]

	msg := MessageSummary{
		ID: "msg-no-eas-index", AccountID: acc.ID, FolderID: inbox.ID,
		RemoteID: "eas:0a1b2c3d4e5f60718293a4b5", // 指纹形式且缺少 eas_remote_id
		Subject:  "缺少 EAS 索引的邮件", SenderEmail: "colleague@example.com", ReceivedAt: time.Now().UnixMilli(), IsRead: true,
	}
	_ = store.UpsertMessageSummaries([]MessageSummary{msg})

	svc := &MailService{store: store, creds: creds, ewsClient: newEWSClient(nil)}
	if _, err := svc.MoveMessages(context.Background(), MoveMessagesInput{MessageIDs: []string{msg.ID}, TargetFolderID: archive.ID}); err == nil {
		t.Fatalf("缺少 EAS 索引时移动应返回错误")
	}
	after, _ := store.GetMessageSummary(msg.ID)
	if after.FolderID != inbox.ID {
		t.Fatalf("远端未移动成功时不得本地移动邮件，实际 folder=%q", after.FolderID)
	}
}

// TestPureEASReadPathsUseEASFolderID 回归：纯 EAS 账号读路径（fetchFolderPageDual / LoadOlderMessages）
// 也必须传 EAS 目录 ID，而不是 eas: 前缀的本地 remote_id。
func TestPureEASReadPathsUseEASFolderID(t *testing.T) {
	var seenCollections []string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodOptions {
			w.Header().Set("MS-ASProtocolVersions", "14.1")
			w.WriteHeader(http.StatusOK)
			return
		}
		if r.URL.Query().Get("Cmd") != "Sync" {
			http.NotFound(w, r)
			return
		}
		rawReq, _ := io.ReadAll(r.Body)
		reqTree, _ := wbxmlDecode(rawReq)
		col := reqTree.child("Collections").child("Collection")
		colID := col.childText("CollectionId")
		seenCollections = append(seenCollections, colID)
		sk := "sk-2"
		if col.childText("SyncKey") == "0" {
			sk = "sk-1"
		}
		b, _ := wbxmlEncode(wbElem(cpAirSync, "Sync", wbElem(cpAirSync, "Collections", wbElem(cpAirSync, "Collection",
			wbText(cpAirSync, "SyncKey", sk),
			wbText(cpAirSync, "CollectionId", colID),
			wbText(cpAirSync, "Status", "1"),
		))))
		w.Header().Set("Content-Type", "application/vnd.ms-sync.wbxml")
		_, _ = w.Write(b)
	}))
	defer srv.Close()

	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	defer store.Close()

	acc := Account{ID: "acc-pure-read", Label: "公司 ActiveSync", Email: "alex@example.com", Provider: ProviderExchangeEAS, Endpoint: srv.URL, AuthMode: "eas-basic", SyncWindowDays: 30}
	_ = store.UpsertAccount(acc)
	secret := AccountSecret{AuthMode: "eas-basic", Username: "alex@example.com", Password: "secret", DeviceID: "APPLTESTDEVICE123456789012", ProtocolVersion: "14.1", PolicyKey: "PK-1"}
	creds := newCredentialStoreWithBackend(newMemorySecretBackend())
	_ = creds.SaveAccountSecret(acc.ID, secret)

	folders, err := store.UpsertFoldersDual(acc.ID, []Folder{{DisplayName: "收件箱", FolderType: "inbox", EASRemoteID: "17"}}, true)
	if err != nil || len(folders) != 1 || folders[0].RemoteID != "eas:17" {
		t.Fatalf("纯 EAS 目录应按 eas: 前缀指纹存储：%+v err=%v", folders, err)
	}
	folder := folders[0]

	svc := &MailService{store: store, creds: creds, easClient: newEASClient(srv.Client())}
	if _, viaEAS, err := svc.fetchFolderPageDual(context.Background(), acc, secret, folder, "", 20); err != nil || !viaEAS {
		t.Fatalf("fetchFolderPageDual 失败：viaEAS=%v err=%v", viaEAS, err)
	}
	if _, err := svc.LoadOlderMessages(context.Background(), acc.ID, folder.ID); err != nil {
		t.Fatalf("LoadOlderMessages 失败：%v", err)
	}
	if len(seenCollections) == 0 {
		t.Fatalf("未观察到任何 EAS Sync 请求")
	}
	for _, col := range seenCollections {
		if col != "17" {
			t.Fatalf("纯 EAS 读路径应传 CollectionId=17，实际出现 %q", col)
		}
	}
}

// TestBackgroundPollMergesEASFetchedMessagesWithoutDoubleUnread 回归（新 Bug）：外网 EAS 收取的未读邮件，
// 连上 VPN 后 EWS 再同步（remote_id 升级为 EWS ItemId）时不得被误判为新邮件重复累加未读数或重复入库；
// 同时真正新到的 EWS 未读邮件仍应正确 +1。
func TestBackgroundPollMergesEASFetchedMessagesWithoutDoubleUnread(t *testing.T) {
	t1 := time.Date(2026, 12, 15, 12, 34, 48, 137000000, time.UTC)
	t2 := time.Date(2026, 12, 15, 12, 33, 48, 218000000, time.UTC)
	t3 := time.Date(2026, 12, 15, 13, 5, 0, 0, time.UTC)

	includeThird := false
	ewsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if strings.Contains(string(raw), "<m:GetFolder") {
			n := 2
			if includeThird {
				n = 3
			}
			_, _ = io.WriteString(w, ewsUnreadFolderEnvelope("AAMkADcx-inbox", n, n))
			return
		}
		if !strings.Contains(string(raw), "<m:FindItem") {
			http.NotFound(w, r)
			return
		}
		items := `<t:Message><t:ItemId Id="AAMkADcx-ews-1"/><t:Subject>组件 is ready for dev in 示例设计系统</t:Subject><t:DateTimeReceived>` + t1.Format(time.RFC3339Nano) + `</t:DateTimeReceived><t:HasAttachments>false</t:HasAttachments><t:IsRead>false</t:IsRead><t:From><t:Mailbox><t:Name>Figma</t:Name><t:EmailAddress>figma@example.com</t:EmailAddress></t:Mailbox></t:From></t:Message>` +
			`<t:Message><t:ItemId Id="AAMkADcx-ews-2"/><t:Subject>组件 is ready for dev in 示例设计系统</t:Subject><t:DateTimeReceived>` + t2.Format(time.RFC3339Nano) + `</t:DateTimeReceived><t:HasAttachments>false</t:HasAttachments><t:IsRead>false</t:IsRead><t:From><t:Mailbox><t:Name>Figma</t:Name><t:EmailAddress>figma@example.com</t:EmailAddress></t:Mailbox></t:From></t:Message>`
		if includeThird {
			items += `<t:Message><t:ItemId Id="AAMkADcx-ews-3"/><t:Subject>真正新到的邮件</t:Subject><t:DateTimeReceived>` + t3.Format(time.RFC3339Nano) + `</t:DateTimeReceived><t:HasAttachments>false</t:HasAttachments><t:IsRead>false</t:IsRead><t:From><t:Mailbox><t:Name>同事</t:Name><t:EmailAddress>colleague@example.com</t:EmailAddress></t:Mailbox></t:From></t:Message>`
		}
		w.Header().Set("Content-Type", "text/xml; charset=utf-8")
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="utf-8"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types"><s:Body><m:FindItemResponse><m:ResponseMessages><m:FindItemResponseMessage ResponseClass="Success"><m:RootFolder IncludesLastItemInRange="true"><t:Items>` + items + `</t:Items></m:RootFolder></m:FindItemResponseMessage></m:ResponseMessages></m:FindItemResponse></s:Body></s:Envelope>`))
	}))
	defer ewsSrv.Close()

	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	defer store.Close()

	acc := Account{
		ID: "acc-poll-dual", Label: "公司 Exchange", Email: "alex@example.com", DisplayName: "张明",
		Provider: ProviderExchangeEWS, Endpoint: ewsSrv.URL + "/EWS/Exchange.asmx",
		EASFallbackEndpoint: "https://eas.example.com/Microsoft-Server-ActiveSync", AuthMode: "basic",
	}
	_ = store.UpsertAccount(acc)
	creds := newCredentialStoreWithBackend(newMemorySecretBackend())
	_ = creds.SaveAccountSecret(acc.ID, AccountSecret{AuthMode: "basic", Username: "alex@example.com", Password: "secret"})

	inbox := Folder{ID: "fld-inbox", AccountID: acc.ID, RemoteID: "AAMkADcx-inbox", EASRemoteID: "17", DisplayName: "收件箱", FolderType: "inbox", UnreadCount: 2}
	_ = store.UpsertFolders([]Folder{inbox})
	if _, err := store.UpsertFoldersDual(acc.ID, []Folder{{DisplayName: "收件箱", FolderType: "inbox", EASRemoteID: "17"}}, true); err != nil {
		t.Fatalf("写入 EAS 目录映射失败：%v", err)
	}

	// 外网 EAS 先收到 2 封未读邮件（remote_id 为 eas: 指纹，eas_remote_id=17:1/17:2，无 InternetMessageID）
	if err := store.UpsertMessageSummariesDual([]MessageSummary{
		{AccountID: acc.ID, FolderID: inbox.ID, EASRemoteID: "17:1", Subject: "组件 is ready for dev in 示例设计系统", SenderName: "Figma", SenderEmail: "figma@example.com", ReceivedAt: t1.UnixMilli(), IsRead: false},
		{AccountID: acc.ID, FolderID: inbox.ID, EASRemoteID: "17:2", Subject: "组件 is ready for dev in 示例设计系统", SenderName: "Figma", SenderEmail: "figma@example.com", ReceivedAt: t2.UnixMilli(), IsRead: false},
	}, true); err != nil {
		t.Fatalf("写入 EAS 未读邮件失败：%v", err)
	}
	store.RecalculateFolderUnreadCount(inbox.ID)
	if got := store.GetInboxUnreadCount(); got != 2 {
		t.Fatalf("初始未读数应为 2，实际 %d", got)
	}

	svc := &MailService{store: store, creds: creds, ewsClient: newEWSClient(ewsSrv.Client().Transport), easClient: newEASClient(ewsSrv.Client())}

	// 第 1 次后台轮询：连上 VPN 后 EWS 返回同样 2 封邮件（remote_id 为 EWS ItemId）
	svc.runBackgroundPollOnce(SyncSettings{AutoSyncMinutes: 3, EnableNotifications: false})
	if got := store.GetInboxUnreadCount(); got != 2 {
		t.Fatalf("EAS 收取的邮件经 EWS 再同步后未读数不应重复累加，期望 2 实际 %d", got)
	}
	msgs, _ := store.ListMessages(MessageListQuery{AccountID: acc.ID, View: "inbox"})
	if len(msgs) != 2 {
		t.Fatalf("不应出现重复邮件行，期望 2 实际 %d：%+v", len(msgs), msgs)
	}
	for _, m := range msgs {
		if !strings.HasPrefix(m.RemoteID, "AAMkADcx-ews-") {
			t.Fatalf("合并后 remote_id 应升级为 EWS ItemId，实际 %q", m.RemoteID)
		}
	}

	// 第 2 次后台轮询：真正新到 1 封 EWS 未读邮件，未读数应正确 +1 到 3
	includeThird = true
	svc.runBackgroundPollOnce(SyncSettings{AutoSyncMinutes: 3, EnableNotifications: false})
	if got := store.GetInboxUnreadCount(); got != 3 {
		t.Fatalf("真正新到的 1 封未读邮件应只 +1（2→3），实际 %d", got)
	}
	msgsAfter, _ := store.ListMessages(MessageListQuery{AccountID: acc.ID, View: "inbox"})
	if len(msgsAfter) != 3 {
		t.Fatalf("期望共 3 封邮件，实际 %d", len(msgsAfter))
	}
}

// TestUpdateMessageCategoriesStaleEASServerIDSelfHealKeepsLocal 回归：分类标签回写命中过期 ServerId 自愈刷新目录快照后，
// 本地分类必须仍保持用户本次修改的标签（不能被服务器旧标签覆盖）。
func TestUpdateMessageCategoriesStaleEASServerIDSelfHealKeepsLocal(t *testing.T) {
	date := time.Date(2026, 12, 15, 12, 34, 48, 137000000, time.UTC).Format("2006-01-02T15:04:05.000Z")
	easSrv, rec := newEASReadTestServer(t, func(r easReadTestRecord) string {
		if r.serverID == "17:1" {
			return "6"
		}
		return "1"
	}, &easRefreshAdd{
		serverID:   "17:9",
		subject:    "外网收到的未读邮件",
		from:       `"同事" <colleague@example.com>`,
		date:       date,
		flagStatus: "2",
		categories: []string{"旧标签"},
	})
	defer easSrv.Close()

	f := newDualReadFixture(t, easSrv.URL)
	f.svc.easClient = newEASClient(easSrv.Client())

	clean, err := f.svc.UpdateMessageCategories(context.Background(), f.msg.ID, []string{"新标签"})
	if err != nil {
		t.Fatalf("过期 ServerId 自愈后分类同步应成功：%v", err)
	}
	if len(clean) != 1 || clean[0] != "新标签" {
		t.Fatalf("返回分类应为本次修改的 [新标签]，实际 %v", clean)
	}
	if rec.serverID != "17:9" || len(rec.categories) != 1 || rec.categories[0] != "新标签" {
		t.Fatalf("自愈重试应使用新 ServerId 17:9 回写 [新标签]，实际 serverID=%q categories=%v", rec.serverID, rec.categories)
	}
	changed, _ := f.store.GetMessageSummary(f.msg.ID)
	if len(changed.Categories) != 1 || changed.Categories[0] != "新标签" {
		t.Fatalf("目录快照刷新后本地分类应保持本次修改，实际：%v", changed.Categories)
	}
}

// TestToggleLocalStarStaleEASServerIDSelfHealKeepsLocal 回归：星标回写命中过期 ServerId 自愈刷新目录快照后，
// 本地星标必须与用户本次操作（取消星标）一致，不能被服务器旧 flagged 状态覆盖。
func TestToggleLocalStarStaleEASServerIDSelfHealKeepsLocal(t *testing.T) {
	date := time.Date(2026, 12, 15, 12, 34, 48, 137000000, time.UTC).Format("2006-01-02T15:04:05.000Z")
	easSrv, rec := newEASReadTestServer(t, func(r easReadTestRecord) string {
		if r.serverID == "17:1" {
			return "6"
		}
		return "1"
	}, &easRefreshAdd{
		serverID:   "17:9",
		subject:    "外网收到的未读邮件",
		from:       `"同事" <colleague@example.com>`,
		date:       date,
		flagStatus: "2", // 服务器快照仍为已星标
	})
	defer easSrv.Close()

	f := newDualReadFixture(t, easSrv.URL)
	f.svc.easClient = newEASClient(easSrv.Client())
	_ = f.store.SetLocalStarred(f.msg.ID, true)

	starred, err := f.svc.ToggleLocalStar(context.Background(), f.msg.ID)
	if err != nil || starred {
		t.Fatalf("ToggleLocalStar 应取消星标：starred=%v err=%v", starred, err)
	}
	if rec.serverID != "17:9" {
		t.Fatalf("自愈重试应使用新 ServerId 17:9，实际 %q", rec.serverID)
	}
	after, _ := f.store.GetMessageSummary(f.msg.ID)
	if after.LocalStarred {
		t.Fatalf("目录快照刷新后本地星标应保持本次取消操作（false），实际仍为已星标")
	}
}
