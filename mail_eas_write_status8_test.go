package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// Issue #40 回归：外网 EAS 回写已读返回状态码 8（Object not found）时的自愈链路。
// 覆盖三种真实成因：目录 CollectionId 过期（FolderSync 后集合 ID 变化）、ServerId 过期（重同步后顺延）、
// 重同步后 ServerId 变化且服务器汇总窗口不含该邮件时仍需按目录映射重定位。

const easStatus8Subject = "季度复盘材料"
const easStatus8Sender = "同事"
const easStatus8SenderEmail = "sender-a@example.org"

// easStatus8Server 是可控的合成 ActiveSync 服务器：只有当前目录映射（CollectionId）下带有效 ServerId 的 Change 才会成功，
// 其余（旧 CollectionId、旧 ServerId、已被复用给别的邮件的 ServerId）一律返回状态码 8，与其在服务器上的真实表现一致。
type easStatus8Server struct {
	mu sync.Mutex

	folderSyncCalls   int
	collectionChanges []string // 每次 Change/MoveItems 使用的 CollectionId
	writeServerIDs    []string // 每次 Change 使用的 ServerId
	lastRead          string
	lastFlag          string
	lastCategories    []string

	restoreServerID string // 目录重同步响应里该邮件的当前 ServerId（为空表示服务器汇总窗口已不含该邮件）
	reuseServerID   bool   // 重同步后当前 ServerId 仍指向别的邮件（确实无法按内容指纹定位）
}

func newEASStatus8Server(t *testing.T, restoreServerID string, reuseServerID bool) (*httptest.Server, *easStatus8Server) {
	t.Helper()
	st := &easStatus8Server{restoreServerID: restoreServerID, reuseServerID: reuseServerID}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodOptions {
			w.Header().Set("MS-ASProtocolVersions", "14.1")
			w.WriteHeader(http.StatusOK)
			return
		}
		cmd := r.URL.Query().Get("Cmd")
		raw, _ := io.ReadAll(r.Body)
		tree, _ := wbxmlDecode(raw)
		writeWB := func(node *wbNode) {
			b, _ := wbxmlEncode(node)
			w.Header().Set("Content-Type", "application/vnd.ms-sync.wbxml")
			_, _ = w.Write(b)
		}
		st.mu.Lock()
		defer st.mu.Unlock()
		switch cmd {
		case "FolderSync":
			st.folderSyncCalls++
			writeWB(wbElem(cpFolderHierarchy, "FolderSync",
				wbText(cpFolderHierarchy, "Status", "1"),
				wbElem(cpFolderHierarchy, "Changes",
					wbElem(cpFolderHierarchy, "Add",
						wbText(cpFolderHierarchy, "ServerId", "21"),
						wbText(cpFolderHierarchy, "ParentId", "0"),
						wbText(cpFolderHierarchy, "DisplayName", "收件箱"),
						wbText(cpFolderHierarchy, "Type", "2"),
					),
				),
			))
		case "Sync":
			col := tree.child("Collections").child("Collection")
			colID := col.childText("CollectionId")
			if col.childText("SyncKey") == "0" {
				// 只有当前目录映射（21）才能拿到 SyncKey；旧映射一律对象不存在
				if colID != "21" {
					writeWB(wbElem(cpAirSync, "Sync", wbElem(cpAirSync, "Collections", wbElem(cpAirSync, "Collection",
						wbText(cpAirSync, "CollectionId", colID),
						wbText(cpAirSync, "Status", "8"),
					))))
					return
				}
				writeWB(wbElem(cpAirSync, "Sync", wbElem(cpAirSync, "Collections", wbElem(cpAirSync, "Collection",
					wbText(cpAirSync, "SyncKey", "sk-1"),
					wbText(cpAirSync, "CollectionId", colID),
					wbText(cpAirSync, "Status", "1"),
				))))
				return
			}
			cmds := col.child("Commands")
			if cmds == nil {
				// 目录首页刷新：只返回仍有效的邮件（重发时 ServerId 已顺延；被复用时不返回旧邮件）
				var adds []*wbNode
				serverID := ""
				if !st.reuseServerID {
					serverID = st.restoreServerID
				}
				if serverID != "" && colID == "21" {
					adds = append(adds, wbElem(cpAirSync, "Add",
						wbText(cpAirSync, "ServerId", serverID),
						wbElem(cpAirSync, "ApplicationData",
							wbText(cpEmail, "Subject", easStatus8Subject),
							wbText(cpEmail, "From", `"`+easStatus8Sender+`" <`+easStatus8SenderEmail+`>`),
							wbText(cpEmail, "DateReceived", time.Date(2026, 2, 3, 9, 15, 27, 431000000, time.UTC).Format("2006-01-02T15:04:05.000Z")),
							wbText(cpEmail, "Read", "0"),
						),
					))
				}
				writeWB(wbElem(cpAirSync, "Sync", wbElem(cpAirSync, "Collections", wbElem(cpAirSync, "Collection",
					wbText(cpAirSync, "SyncKey", "sk-2"),
					wbText(cpAirSync, "CollectionId", colID),
					wbText(cpAirSync, "Status", "1"),
					wbElem(cpAirSync, "Commands", adds...),
				))))
				return
			}
			ch := cmds.child("Change")
			serverID := ""
			if ch != nil {
				serverID = ch.childText("ServerId")
			}
			st.collectionChanges = append(st.collectionChanges, colID)
			st.writeServerIDs = append(st.writeServerIDs, serverID)
			if ad := ch.child("ApplicationData"); ad != nil {
				if v := ad.childText("Read"); v != "" {
					st.lastRead = v
				}
				if fl := ad.child("Flag"); fl != nil {
					st.lastFlag = fl.childText("FlagStatus")
				}
				if cats := ad.child("Categories"); cats != nil {
					var names []string
					for _, c := range cats.children("Category") {
						names = append(names, strings.TrimSpace(c.Text))
					}
					st.lastCategories = names
				}
			}
			// 只有当前目录映射 + 当前有效 ServerId 才能写成功，其余一律对象不存在
			status := "1"
			if colID != "21" || serverID == "" || serverID != st.restoreServerID {
				status = "8"
			}
			writeWB(wbElem(cpAirSync, "Sync", wbElem(cpAirSync, "Collections", wbElem(cpAirSync, "Collection",
				wbText(cpAirSync, "SyncKey", "sk-3"),
				wbText(cpAirSync, "CollectionId", colID),
				wbText(cpAirSync, "Status", "1"),
				wbElem(cpAirSync, "Responses",
					wbElem(cpAirSync, "Change",
						wbText(cpAirSync, "ServerId", serverID),
						wbText(cpAirSync, "Status", status),
					),
				),
			))))
		default:
			http.NotFound(w, r)
		}
	}))
	return srv, st
}

// newStatus8Fixture 构造一个「目录映射已过期」的双通道 EWS 账号：本地收件箱仍映射 17，
// 但服务器上的收件箱 CollectionId 已变为 21，邮件 ServerId 也已过期。
func newStatus8Fixture(t *testing.T, easURL string) dualReadFixture {
	t.Helper()
	// 覆盖为同一目录同时具备 EWS（AAMkADcx-inbox）与 EAS（17）身份，与真实双通道账号一致
	f := newDualReadFixture(t, easURL)
	// 同一封邮件同时具备 EWS 身份与该目录下的 EAS 身份：对应外网 EAS 新收、随后内网同步合并的真实形态
	// （EAS ServerId 按目录编号，这里用 17:11 避免与另一目录的 17:1 混淆）
	received := time.Date(2026, 2, 3, 9, 15, 27, 431000000, time.UTC)
	msg := MessageSummary{
		ID:          "msg-status8",
		AccountID:   f.acc.ID,
		FolderID:    f.folder.ID,
		RemoteID:    f.folder.RemoteID,
		EASRemoteID: "17:11",
		Subject:     easStatus8Subject,
		SenderName:  easStatus8Sender,
		SenderEmail: easStatus8SenderEmail,
		ReceivedAt:  received.UnixMilli(),
		IsRead:      false,
	}
	if err := f.store.UpsertMessageSummaries([]MessageSummary{msg}); err != nil {
		t.Fatalf("写入邮件失败：%v", err)
	}
	_ = f.store.UpsertFolders([]Folder{{ID: f.folder.ID, AccountID: f.acc.ID, RemoteID: f.folder.RemoteID, EASRemoteID: "17", DisplayName: "收件箱", FolderType: "inbox", UnreadCount: 1}})
	f.msg = msg
	f.received = received
	return f
}

// TestSetMessageReadEASStatus8StaleFolderAndServerIDSelfHeals 根因回归：已读回写命中状态码 8 时，
// 旧代码只刷新目录内 ServerId 而没有刷新 folders.eas_remote_id（CollectionId=17 已失效），重试仍用旧 CollectionId
// 必然继续失败。修复后必须先按 FolderSync 刷新目录映射，再按内容指纹重定位 ServerId 并重试成功。
func TestSetMessageReadEASStatus8StaleFolderAndServerIDSelfHeals(t *testing.T) {
	srv, st := newEASStatus8Server(t, "21:11", false)
	defer srv.Close()

	f := newStatus8Fixture(t, srv.URL)
	f.svc.easClient = newEASClient(srv.Client())
	// 已处于外网 EAS 通道（模拟重连 VPN 前的外网会话）
	f.svc.markTransportActive(f.acc.ID, "eas", time.Minute)

	if err := f.svc.SetMessageRead(context.Background(), f.msg.ID, true); err != nil {
		t.Fatalf("状态码 8 应通过刷新目录映射 + 重定位 ServerId 自愈成功，实际错误：%v", err)
	}
	if st.folderSyncCalls == 0 {
		t.Fatalf("状态码 8 时必须触发 FolderSync 刷新目录映射")
	}
	if len(st.collectionChanges) == 0 || st.collectionChanges[len(st.collectionChanges)-1] != "21" {
		t.Fatalf("自愈重试必须使用刷新后的 CollectionId=21，实际 %v", st.collectionChanges)
	}
	if st.writeServerIDs[len(st.writeServerIDs)-1] != "21:11" || st.lastRead != "1" {
		t.Fatalf("自愈重试必须使用重定位后的 ServerId=21:11 回写 Read=1，实际 serverID=%q read=%q",
			st.writeServerIDs[len(st.writeServerIDs)-1], st.lastRead)
	}
	folder, _ := f.store.GetFolder(f.folder.ID)
	if folder.EASRemoteID != "21" {
		t.Fatalf("目录 EAS 映射应刷新为 21，实际 %q", folder.EASRemoteID)
	}
	after, _ := f.store.GetMessageSummary(f.msg.ID)
	if after.EASRemoteID != "21:11" {
		t.Fatalf("邮件 eas_remote_id 应重定位为 21:11，实际 %q", after.EASRemoteID)
	}
	if !after.IsRead {
		t.Fatalf("回写成功后本地应保持已读")
	}
	if unread := f.store.GetInboxUnreadCount(); unread != 0 {
		t.Fatalf("已读后收件箱未读红点应清零，实际 %d", unread)
	}
}

// TestSetMessageReadEASStatus8NoInvalidLongIDWritePreservesError 回归真实协议约束：
// AirSync Sync/Change 只接受真实目录 CollectionId + 目录内 ServerId，Search 换来的 LongId 不能用于 Sync 回写。
// 当目录重同步的汇总窗口已不含该邮件（无法按内容指纹重定位）时，不得发出空 CollectionId/LongId 的非法 Sync 请求，
// 必须保留原始状态码 8 错误如实上报，本地已读状态仍然生效。
func TestSetMessageReadEASStatus8NoInvalidLongIDWritePreservesError(t *testing.T) {
	var (
		mu              sync.Mutex
		seenWrites      []string
		invalidRequests []string
		searchCalls     int
	)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodOptions {
			w.Header().Set("MS-ASProtocolVersions", "14.1")
			w.WriteHeader(http.StatusOK)
			return
		}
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
			// 目录映射已重建：新 CollectionId=21
			writeWB(wbElem(cpFolderHierarchy, "FolderSync",
				wbText(cpFolderHierarchy, "Status", "1"),
				wbElem(cpFolderHierarchy, "Changes",
					wbElem(cpFolderHierarchy, "Add",
						wbText(cpFolderHierarchy, "ServerId", "21"),
						wbText(cpFolderHierarchy, "ParentId", "0"),
						wbText(cpFolderHierarchy, "DisplayName", "收件箱"),
						wbText(cpFolderHierarchy, "Type", "2"),
					),
				),
			))
		case "Search":
			mu.Lock()
			searchCalls++
			mu.Unlock()
			// 即使服务器能搜到 LongId，也不能用于 Sync 回写（协议无此能力）
			writeWB(wbElem(cpSearch, "Search",
				wbText(cpSearch, "Status", "1"),
				wbElem(cpSearch, "Response",
					wbElem(cpSearch, "Store",
						wbText(cpSearch, "Status", "1"),
						wbElem(cpSearch, "Result",
							wbText(cpSearch, "LongId", "AAMkAD-status8-longid"),
							wbElem(cpSearch, "Properties",
								wbText(cpEmail, "Subject", easStatus8Subject),
								wbText(cpEmail, "From", `"`+easStatus8Sender+`" <`+easStatus8SenderEmail+`>`),
								wbText(cpEmail, "DateReceived", time.Date(2026, 2, 3, 9, 15, 27, 431000000, time.UTC).Format("2006-01-02T15:04:05.000Z")),
							),
						),
					),
				),
			))
		case "Sync":
			col := tree.child("Collections").child("Collection")
			colID := col.childText("CollectionId")
			// 真实协议约束：AirSync Sync 必须带真实 CollectionId，空 CollectionId 直接拒绝（HTTP 400）
			if strings.TrimSpace(colID) == "" {
				mu.Lock()
				invalidRequests = append(invalidRequests, "empty-collection")
				mu.Unlock()
				http.Error(w, "invalid CollectionId", http.StatusBadRequest)
				return
			}
			if col.childText("SyncKey") == "0" {
				status := "1"
				if colID != "21" {
					status = "8"
				}
				writeWB(wbElem(cpAirSync, "Sync", wbElem(cpAirSync, "Collections", wbElem(cpAirSync, "Collection",
					wbText(cpAirSync, "SyncKey", "sk-1"),
					wbText(cpAirSync, "CollectionId", colID),
					wbText(cpAirSync, "Status", status),
				))))
				return
			}
			if cmds := col.child("Commands"); cmds != nil {
				sid := cmds.child("Change").childText("ServerId")
				mu.Lock()
				seenWrites = append(seenWrites, colID+"/"+sid)
				// 真实服务器约束：Sync/Change 的 ServerId 只能是目录内 ServerId，不能是 Search 返回的 LongId
				if strings.TrimSpace(sid) == "" || strings.HasPrefix(sid, "AAMkAD") {
					invalidRequests = append(invalidRequests, colID+"/"+sid)
					mu.Unlock()
					http.Error(w, "invalid ServerId for Sync Change", http.StatusBadRequest)
					return
				}
				mu.Unlock()
				// 该邮件已不在服务器汇总窗口内，任何合法写入都返回状态码 8
				writeWB(wbElem(cpAirSync, "Sync", wbElem(cpAirSync, "Collections", wbElem(cpAirSync, "Collection",
					wbText(cpAirSync, "SyncKey", "sk-3"),
					wbText(cpAirSync, "CollectionId", colID),
					wbText(cpAirSync, "Status", "1"),
					wbElem(cpAirSync, "Responses",
						wbElem(cpAirSync, "Change",
							wbText(cpAirSync, "ServerId", sid),
							wbText(cpAirSync, "Status", "8"),
						),
					),
				))))
				return
			}
			// 目录首页刷新：服务器汇总窗口已不含该邮件
			writeWB(wbElem(cpAirSync, "Sync", wbElem(cpAirSync, "Collections", wbElem(cpAirSync, "Collection",
				wbText(cpAirSync, "SyncKey", "sk-2"),
				wbText(cpAirSync, "CollectionId", colID),
				wbText(cpAirSync, "Status", "1"),
			))))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	f := newStatus8Fixture(t, srv.URL)
	f.svc.easClient = newEASClient(srv.Client())
	f.svc.markTransportActive(f.acc.ID, "eas", time.Minute)

	err := f.svc.SetMessageRead(context.Background(), f.msg.ID, true)
	if err == nil || !strings.Contains(err.Error(), "状态码 8") {
		t.Fatalf("无法合法重定位时应保留原始状态码 8 错误，实际 err=%v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(invalidRequests) != 0 {
		t.Fatalf("不得发出空 CollectionId 或 LongId 的非法 Sync 回写请求，实际：%v", invalidRequests)
	}
	if searchCalls != 0 {
		t.Fatalf("状态回写不应调用 Search（LongId 不能用于 Sync 回写），实际调用 %d 次", searchCalls)
	}
	if len(seenWrites) == 0 {
		t.Fatalf("应至少尝试过协议合法的 Sync/Change")
	}
	for _, w := range seenWrites {
		parts := strings.SplitN(w, "/", 2)
		if len(parts) != 2 || parts[0] == "" || !strings.Contains(parts[1], ":") {
			t.Fatalf("Sync/Change 应使用真实 CollectionId + 目录内 ServerId，实际 %q", w)
		}
	}
	after, _ := f.store.GetMessageSummary(f.msg.ID)
	if !after.IsRead {
		t.Fatalf("写回失败时本地仍应保持用户本次已读")
	}
}

// TestSetMessageReadEASStatus8UnwritableKeepsLocalRead 回归：服务器确实无法写回（目录与 ServerId 都失效，
// 兜底也失败）时，本地必须保持用户本次已读、未读红点必须消失，且错误信息必须如实说明未同步成功。
func TestSetMessageReadEASStatus8UnwritableKeepsLocalRead(t *testing.T) {
	srv, st := newEASStatus8Server(t, "", false)
	defer srv.Close()

	f := newStatus8Fixture(t, srv.URL)
	f.svc.easClient = newEASClient(srv.Client())
	// 已处于外网 EAS 通道（模拟重连 VPN 前的外网会话）
	f.svc.markTransportActive(f.acc.ID, "eas", time.Minute)

	before := f.store.GetInboxUnreadCount()
	if before != 1 {
		t.Fatalf("初始未读数应为 1，实际 %d", before)
	}
	err := f.svc.SetMessageRead(context.Background(), f.msg.ID, true)
	if err == nil {
		t.Fatalf("服务器无法写回时不得静默当作同步成功")
	}
	if !strings.Contains(err.Error(), "状态码 8") {
		t.Fatalf("错误信息应保留 EAS 状态码便于排查，实际：%v", err)
	}
	if !strings.Contains(err.Error(), "本地") {
		t.Fatalf("错误信息应说明本地状态已更新，实际：%v", err)
	}
	after, _ := f.store.GetMessageSummary(f.msg.ID)
	if !after.IsRead {
		t.Fatalf("服务器写回失败时本地仍应保持用户本次已读")
	}
	if unread := f.store.GetInboxUnreadCount(); unread != 0 {
		t.Fatalf("本封已读后未读数应减为 0，实际 %d", unread)
	}
	if len(st.writeServerIDs) == 0 {
		t.Fatalf("应先尝试过一次原始回写")
	}
}

// TestSetMessageReadEASStatus8ReusedServerIDDoesNotCrossWrite 回归 #22 身份校验：目录刷新后旧 ServerId
// 已被别的邮件复用（本地映射冲突）时，必须拒绝复用并报错，绝不把已读写到另一封邮件上。
func TestSetMessageReadEASStatus8ReusedServerIDDoesNotCrossWrite(t *testing.T) {
	srv, st := newEASStatus8Server(t, "21:11", true)
	defer srv.Close()

	f := newStatus8Fixture(t, srv.URL)
	f.svc.easClient = newEASClient(srv.Client())
	// 已处于外网 EAS 通道（模拟重连 VPN 前的外网会话）
	f.svc.markTransportActive(f.acc.ID, "eas", time.Minute)

	err := f.svc.SetMessageRead(context.Background(), f.msg.ID, true)
	if err == nil {
		t.Fatalf("无法定位该邮件时必须报错，不能把状态写到其他邮件")
	}
	for _, id := range st.writeServerIDs {
		if id == "21:11" {
			t.Fatalf("不得把已读写到未确认归属的 ServerId 21:11 上")
		}
	}
	after, _ := f.store.GetMessageSummary(f.msg.ID)
	if !after.IsRead {
		t.Fatalf("写回失败时本地仍应保持用户本次已读")
	}
}

// TestToggleStarEASStatus8StaleFolderSelfHeals 回归：星标回写同样走状态码 8 自愈（刷新目录映射后重试）。
func TestToggleStarEASStatus8StaleFolderSelfHeals(t *testing.T) {
	srv, st := newEASStatus8Server(t, "21:11", false)
	defer srv.Close()

	f := newStatus8Fixture(t, srv.URL)
	f.svc.easClient = newEASClient(srv.Client())
	// 已处于外网 EAS 通道（模拟重连 VPN 前的外网会话）
	f.svc.markTransportActive(f.acc.ID, "eas", time.Minute)

	starred, err := f.svc.ToggleLocalStar(context.Background(), f.msg.ID)
	if err != nil || !starred {
		t.Fatalf("星标切换失败：starred=%v err=%v", starred, err)
	}
	if st.folderSyncCalls == 0 {
		t.Fatalf("星标回写命中状态码 8 时也必须刷新目录映射")
	}
	if st.writeServerIDs[len(st.writeServerIDs)-1] != "21:11" || st.lastFlag != "2" {
		t.Fatalf("自愈重试应使用 21:11 回写 FlagStatus=2，实际 serverID=%q flag=%q",
			st.writeServerIDs[len(st.writeServerIDs)-1], st.lastFlag)
	}
	after, _ := f.store.GetMessageSummary(f.msg.ID)
	if !after.LocalStarred {
		t.Fatalf("星标自愈后本地应保持已星标")
	}
}

// TestUpdateCategoriesEASStatus8StaleFolderSelfHeals 回归：分类回写同样走状态码 8 自愈，且本地标签保持用户本次修改。
func TestUpdateCategoriesEASStatus8StaleFolderSelfHeals(t *testing.T) {
	srv, st := newEASStatus8Server(t, "21:11", false)
	defer srv.Close()

	f := newStatus8Fixture(t, srv.URL)
	f.svc.easClient = newEASClient(srv.Client())
	// 已处于外网 EAS 通道（模拟重连 VPN 前的外网会话）
	f.svc.markTransportActive(f.acc.ID, "eas", time.Minute)

	clean, err := f.svc.UpdateMessageCategories(context.Background(), f.msg.ID, []string{"待跟进"})
	if err != nil {
		t.Fatalf("分类同步失败：%v", err)
	}
	if len(clean) != 1 || clean[0] != "待跟进" {
		t.Fatalf("返回分类应为本次修改的 [待跟进]，实际 %v", clean)
	}
	if st.folderSyncCalls == 0 {
		t.Fatalf("分类回写命中状态码 8 时也必须刷新目录映射")
	}
	if st.writeServerIDs[len(st.writeServerIDs)-1] != "21:11" || len(st.lastCategories) != 1 || st.lastCategories[0] != "待跟进" {
		t.Fatalf("自愈重试应使用 21:11 回写 [待跟进]，实际 serverID=%q categories=%v",
			st.writeServerIDs[len(st.writeServerIDs)-1], st.lastCategories)
	}
	after, _ := f.store.GetMessageSummary(f.msg.ID)
	if len(after.Categories) != 1 || after.Categories[0] != "待跟进" {
		t.Fatalf("本地分类应保持本次修改，实际 %v", after.Categories)
	}
}

// TestSetMessageReadEASStatus8ConcurrentFolderSyncKeepsLocalRead 回归「红点不消」：
// 已读回写被服务器拒绝后，若同一目录又发生一次 SyncKey=0 全量重同步（手动刷新/实时推送都会触发），
// 只能把「服务器已是已读」作为证据；服务器仍报未读时不得拿新映射去覆盖本地，未读红点也不能重新出现。
func TestSetMessageReadEASStatus8ConcurrentFolderSyncKeepsLocalRead(t *testing.T) {
	date := time.Date(2026, 2, 3, 9, 15, 27, 431000000, time.UTC).Format("2006-01-02T15:04:05.000Z")
	easSrv, _ := newEASReadTestServer(t, func(r easReadTestRecord) string {
		// 服务器始终拒绝该邮件的已读回写
		if r.serverID == "17:11" {
			return "8"
		}
		return "1"
	}, &easRefreshAdd{
		serverID: "17:11",
		subject:  easStatus8Subject,
		from:     `"` + easStatus8Sender + `" <` + easStatus8SenderEmail + `>`,
		date:     date,
		read:     "0", // 服务器仍认为未读
	})
	defer easSrv.Close()

	f := newStatus8Fixture(t, easSrv.URL)
	f.svc.easClient = newEASClient(easSrv.Client())
	f.svc.markTransportActive(f.acc.ID, "eas", time.Minute)
	ctx := context.Background()

	if err := f.svc.SetMessageRead(ctx, f.msg.ID, true); err == nil {
		t.Fatalf("服务器拒绝写回时应如实返回错误")
	}
	after, _ := f.store.GetMessageSummary(f.msg.ID)
	if !after.IsRead {
		t.Fatalf("回写失败时本地仍应保持用户本次已读")
	}

	// 之后的目录重同步只是服务器旧状态的镜像，不得据此把本地已读清零
	secret := AccountSecret{AuthMode: "basic", Username: "owner@example.com", Password: "secret", DeviceID: "APPLTESTDEVICE123456789012", ProtocolVersion: "14.1", PolicyKey: "PK-1"}
	if _, err := f.svc.syncEASFolderFirstPage(ctx, f.store, f.acc, secret, f.folder, easFolderRemoteID(f.folder)); err != nil {
		t.Fatalf("目录重同步失败：%v", err)
	}
	synced, _ := f.store.GetMessageSummary(f.msg.ID)
	msgs, _ := f.store.ListMessages(MessageListQuery{AccountID: f.acc.ID, FolderID: f.folder.ID, View: "folder"})
	for _, m := range msgs {
		if m.ID == f.msg.ID {
			synced = m
		}
	}
	if !synced.IsRead {
		t.Fatalf("目录重同步不得把本地已读覆盖回未读（红点消不掉）")
	}
	if unread := f.store.GetInboxUnreadCount(); unread != 0 {
		t.Fatalf("未读红点应保持为 0，实际 %d", unread)
	}
}

// TestToggleLocalStarEASStatus8UnwritableSurfacesError 回归必改项：服务器无法接受星标回写时必须如实返回错误，
// 提示本地已更新但暂未同步到服务器，并保留 EAS 状态码；本地星标仍以用户本次操作为准。
func TestToggleLocalStarEASStatus8UnwritableSurfacesError(t *testing.T) {
	srv, st := newEASStatus8Server(t, "", false)
	defer srv.Close()

	f := newStatus8Fixture(t, srv.URL)
	f.svc.easClient = newEASClient(srv.Client())
	f.svc.markTransportActive(f.acc.ID, "eas", time.Minute)

	starred, err := f.svc.ToggleLocalStar(context.Background(), f.msg.ID)
	if err == nil {
		t.Fatalf("服务器拒绝星标回写时必须返回错误，不能静默当作同步成功")
	}
	if !starred {
		t.Fatalf("ToggleLocalStar 应返回本地切换后的目标状态 true")
	}
	if !strings.Contains(err.Error(), "本地已更新") || !strings.Contains(err.Error(), "暂未同步到服务器") {
		t.Fatalf("错误信息应提示本地已更新、暂未同步到服务器，实际：%v", err)
	}
	if !strings.Contains(err.Error(), "状态码 8") {
		t.Fatalf("错误信息应保留 EAS 状态码便于排查，实际：%v", err)
	}
	if len(st.writeServerIDs) == 0 {
		t.Fatalf("应先尝试过原始星标回写")
	}
	after, _ := f.store.GetMessageSummary(f.msg.ID)
	if !after.LocalStarred {
		t.Fatalf("同步失败时本地星标应保持用户本次切换结果")
	}
}

// TestSyncEASFolderFirstPageRebindsPureEASRowWhenServerIDShifts 回归必改项 2：目录重同步后 ServerId 顺延
// （旧 17:1 → 新 17:5）时，纯 EAS 指纹行的 eas_remote_id 必须绑定为本次响应的新 ServerId，
// 否则后续已读/星标/分类回写缺 EAS 身份会误走内网 EWS。
func TestSyncEASFolderFirstPageRebindsPureEASRowWhenServerIDShifts(t *testing.T) {
	received := time.Date(2026, 3, 4, 10, 20, 30, 123000000, time.UTC)
	date := received.Format("2006-01-02T15:04:05.000Z")
	easSrv, _ := newEASReadTestServer(t, nil, &easRefreshAdd{
		serverID: "17:5", // 重同步后 ServerId 顺延变化
		subject:  "目录重同步顺延测试",
		from:     `"同事" <sender-a@example.org>`,
		date:     date,
	})
	defer easSrv.Close()

	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	defer store.Close()

	acc := Account{
		ID: "acc-synth-rebind", Label: "公司 Exchange", Email: "owner@example.org",
		Provider: ProviderExchangeEWS, Endpoint: "https://mail.corp.example.org/EWS/Exchange.asmx",
		EASFallbackEndpoint: easSrv.URL, AuthMode: "basic",
	}
	_ = store.UpsertAccount(acc)
	creds := newCredentialStoreWithBackend(newMemorySecretBackend())
	_ = creds.SaveAccountSecret(acc.ID, AccountSecret{AuthMode: "basic", Username: "owner@example.org", Password: "secret", DeviceID: "APPLTESTDEVICE123456789012", ProtocolVersion: "14.1", PolicyKey: "PK-1"})
	inbox := Folder{ID: "fld-synth-rebind", AccountID: acc.ID, RemoteID: "AAMkADcx-inbox", DisplayName: "收件箱", FolderType: "inbox"}
	_ = store.UpsertFolders([]Folder{inbox})
	if _, err := store.UpsertFoldersDual(acc.ID, []Folder{{DisplayName: "收件箱", FolderType: "inbox", EASRemoteID: "17"}}, true); err != nil {
		t.Fatalf("写入目录映射失败：%v", err)
	}
	if got, gErr := store.GetFolder(inbox.ID); gErr == nil {
		inbox = got
	}

	// 同一封邮件在本地既有内网 EWS 行（先入库），也有纯 EAS 指纹行（后入库，旧 ServerId=17:1）
	ewsRow := MessageSummary{
		ID: "msg-synth-ews-same", AccountID: acc.ID, FolderID: inbox.ID,
		RemoteID: "AAMkADcx-same-ews", Subject: "目录重同步顺延测试", SenderName: "同事",
		SenderEmail: "sender-a@example.org", ReceivedAt: received.UnixMilli(),
	}
	pureEASRow := MessageSummary{
		ID: "msg-synth-pure-eas", AccountID: acc.ID, FolderID: inbox.ID,
		RemoteID: "eas:dddddddddddddddddddddddd", EASRemoteID: "17:1",
		Subject: "目录重同步顺延测试", SenderName: "同事", SenderEmail: "sender-a@example.org",
		ReceivedAt: received.UnixMilli(),
	}
	if err := store.UpsertMessageSummaries([]MessageSummary{ewsRow, pureEASRow}); err != nil {
		t.Fatalf("写入邮件失败：%v", err)
	}

	svc := &MailService{store: store, creds: creds, easClient: newEASClient(easSrv.Client())}
	secret := AccountSecret{AuthMode: "basic", Username: "owner@example.org", Password: "secret", DeviceID: "APPLTESTDEVICE123456789012", ProtocolVersion: "14.1", PolicyKey: "PK-1"}

	if _, err := svc.syncEASFolderFirstPage(context.Background(), store, acc, secret, inbox, easFolderRemoteID(inbox)); err != nil {
		t.Fatalf("目录重同步失败：%v", err)
	}
	afterPure, _ := store.GetMessageSummary(pureEASRow.ID)
	if afterPure.RemoteID != "eas:dddddddddddddddddddddddd" {
		t.Fatalf("纯 EAS 指纹行 remote_id 应保持指纹形态，实际 %q", afterPure.RemoteID)
	}
	if afterPure.EASRemoteID != "17:5" {
		t.Fatalf("ServerId 顺延后纯 EAS 指纹行应绑定新 ServerId=17:5，实际 %q", afterPure.EASRemoteID)
	}
}
