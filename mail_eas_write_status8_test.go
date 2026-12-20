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
	syncZeroCalls     int
	changeSyncKeys    []string // 每次 Change 携带的 SyncKey
	collectionChanges []string // 每次 Change/MoveItems 使用的 CollectionId
	writeServerIDs    []string // 每次 Change 使用的 ServerId
	lastRead          string
	lastFlag          string
	lastCategories    []string

	currentSyncKey     string
	initialSyncPending bool
	knownServerIDs     map[string]bool
	seq                int

	restoreServerID string // 目录重同步响应里该邮件的当前 ServerId（为空表示服务器汇总窗口已不含该邮件）
	reuseServerID   bool   // 重同步后当前 ServerId 仍指向别的邮件（确实无法按内容指纹定位）
}

func newEASStatus8Server(t *testing.T, restoreServerID string, reuseServerID bool) (*httptest.Server, *easStatus8Server) {
	t.Helper()
	st := &easStatus8Server{
		restoreServerID: restoreServerID,
		reuseServerID:   reuseServerID,
		currentSyncKey:  "sk-ready-0",
		knownServerIDs:  map[string]bool{},
	}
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
			reqSK := strings.TrimSpace(col.childText("SyncKey"))
			if reqSK == "0" {
				st.syncZeroCalls++
				// 真实 Exchange ActiveSync 语义：SyncKey=0 会立刻清空 IdMapping 与 SyncState
				st.knownServerIDs = map[string]bool{}
				st.initialSyncPending = true
				// 只有当前目录映射（21）才能拿到 SyncKey；旧映射一律对象不存在
				if colID != "21" {
					writeWB(wbElem(cpAirSync, "Sync", wbElem(cpAirSync, "Collections", wbElem(cpAirSync, "Collection",
						wbText(cpAirSync, "CollectionId", colID),
						wbText(cpAirSync, "Status", "8"),
					))))
					return
				}
				st.seq++
				st.currentSyncKey = fmt.Sprintf("sk-init-%d", st.seq)
				writeWB(wbElem(cpAirSync, "Sync", wbElem(cpAirSync, "Collections", wbElem(cpAirSync, "Collection",
					wbText(cpAirSync, "SyncKey", st.currentSyncKey),
					wbText(cpAirSync, "CollectionId", colID),
					wbText(cpAirSync, "Status", "1"),
				))))
				return
			}
			cmds := col.child("Commands")
			if cmds == nil {
				// 目录首页刷新：完成内容同步后才退出 initialSyncPending 并填充 IdMapping
				var adds []*wbNode
				serverID := ""
				if !st.reuseServerID {
					serverID = st.restoreServerID
				}
				st.knownServerIDs = map[string]bool{}
				if serverID != "" && colID == "21" {
					st.knownServerIDs[serverID] = true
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
				st.initialSyncPending = false
				st.seq++
				st.currentSyncKey = fmt.Sprintf("sk-ready-%d", st.seq)
				writeWB(wbElem(cpAirSync, "Sync", wbElem(cpAirSync, "Collections", wbElem(cpAirSync, "Collection",
					wbText(cpAirSync, "SyncKey", st.currentSyncKey),
					wbText(cpAirSync, "CollectionId", colID),
					wbText(cpAirSync, "Status", "1"),
					wbElem(cpAirSync, "Commands", adds...),
				))))
				return
			}
			if reqSK == "" || reqSK == "0" {
				http.Error(w, "invalid SyncKey for Sync Change", http.StatusBadRequest)
				return
			}
			ch := cmds.child("Change")
			serverID := ""
			if ch != nil {
				serverID = ch.childText("ServerId")
			}
			st.changeSyncKeys = append(st.changeSyncKeys, reqSK)
			st.collectionChanges = append(st.collectionChanges, colID)
			st.writeServerIDs = append(st.writeServerIDs, serverID)
			if reqSK != st.currentSyncKey {
				writeWB(wbElem(cpAirSync, "Sync", wbElem(cpAirSync, "Collections", wbElem(cpAirSync, "Collection",
					wbText(cpAirSync, "CollectionId", colID),
					wbText(cpAirSync, "Status", "3"),
				))))
				return
			}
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
			// 只有完成内容同步、当前目录映射 + 当前有效 IdMapping 内 ServerId 才能写成功，其余一律状态码 8
			status := "1"
			if st.initialSyncPending || colID != "21" || serverID == "" || !st.knownServerIDs[serverID] {
				status = "8"
			} else {
				st.seq++
				st.currentSyncKey = fmt.Sprintf("sk-next-%d", st.seq)
			}
			writeWB(wbElem(cpAirSync, "Sync", wbElem(cpAirSync, "Collections", wbElem(cpAirSync, "Collection",
				wbText(cpAirSync, "SyncKey", st.currentSyncKey),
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
	_ = f.store.UpdateFolderEASSyncKey(f.folder.ID, "17", "sk-ready-0")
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
	if st.syncZeroCalls != 1 {
		t.Fatalf("自愈重建 SyncState 后应直接复用新 SyncKey 回写，严禁再次发 SyncKey=0，实际 SyncKey=0 次数：%d", st.syncZeroCalls)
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
				reqSK := strings.TrimSpace(col.childText("SyncKey"))
				if reqSK == "" || reqSK == "0" {
					mu.Lock()
					invalidRequests = append(invalidRequests, "empty-or-zero-synckey")
					mu.Unlock()
					http.Error(w, "invalid SyncKey for Sync Change", http.StatusBadRequest)
					return
				}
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

// strictEASSyncState 严格模拟真实 Exchange ActiveSync (MS-ASCMD) 状态机：
// 1. SyncKey=0 立即清空服务端 IdMapping 并置 initialSyncPending=true；
// 2. 只有完成内容拉取后才退出 initialSyncPending 并填充 knownServerIDs；
// 3. Change 必须携带与当前状态一致的非零 SyncKey，否则返回 Status=3；
// 4. 在 initialSyncPending==true 或 ServerId 不在 knownServerIDs 中时返回 Status=8；
// 5. 每次成功 Sync 推进 currentSyncKey。
type strictEASSyncState struct {
	mu                 sync.Mutex
	folderID           string
	items              []easStrictItem
	currentSyncKey     string
	initialSyncPending bool
	knownServerIDs     map[string]bool
	seq                int
	moreAvailable      bool

	syncZeroCalls  int
	changeSyncKeys []string
	changeIDs      []string
	lastRead       map[string]string
	lastFlag       map[string]string
	lastCategories map[string][]string
	invalidCalls   []string
}

type easStrictItem struct {
	serverID string
	subject  string
	from     string
	date     string
	read     string
}

func newStrictEASSyncServer(t *testing.T, folderID string, items []easStrictItem, moreAvailable bool) (*httptest.Server, *strictEASSyncState) {
	t.Helper()
	st := &strictEASSyncState{
		folderID:       folderID,
		items:          items,
		knownServerIDs: map[string]bool{},
		moreAvailable:  moreAvailable,
		lastRead:       map[string]string{},
		lastFlag:       map[string]string{},
		lastCategories: map[string][]string{},
	}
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
			writeWB(wbElem(cpFolderHierarchy, "FolderSync",
				wbText(cpFolderHierarchy, "Status", "1"),
				wbElem(cpFolderHierarchy, "Changes",
					wbElem(cpFolderHierarchy, "Add",
						wbText(cpFolderHierarchy, "ServerId", st.folderID),
						wbText(cpFolderHierarchy, "ParentId", "0"),
						wbText(cpFolderHierarchy, "DisplayName", "收件箱"),
						wbText(cpFolderHierarchy, "Type", "2"),
					),
				),
			))
		case "Sync":
			col := tree.child("Collections").child("Collection")
			colID := col.childText("CollectionId")
			reqSK := strings.TrimSpace(col.childText("SyncKey"))
			if reqSK == "0" {
				st.syncZeroCalls++
				st.knownServerIDs = map[string]bool{}
				st.initialSyncPending = true
				if colID != st.folderID {
					writeWB(wbElem(cpAirSync, "Sync", wbElem(cpAirSync, "Collections", wbElem(cpAirSync, "Collection",
						wbText(cpAirSync, "CollectionId", colID),
						wbText(cpAirSync, "Status", "8"),
					))))
					return
				}
				st.seq++
				st.currentSyncKey = fmt.Sprintf("sk-init-%d", st.seq)
				writeWB(wbElem(cpAirSync, "Sync", wbElem(cpAirSync, "Collections", wbElem(cpAirSync, "Collection",
					wbText(cpAirSync, "SyncKey", st.currentSyncKey),
					wbText(cpAirSync, "CollectionId", colID),
					wbText(cpAirSync, "Status", "1"),
				))))
				return
			}
			cmds := col.child("Commands")
			if cmds == nil {
				if colID != st.folderID {
					writeWB(wbElem(cpAirSync, "Sync", wbElem(cpAirSync, "Collections", wbElem(cpAirSync, "Collection",
						wbText(cpAirSync, "CollectionId", colID),
						wbText(cpAirSync, "Status", "8"),
					))))
					return
				}
				if reqSK != st.currentSyncKey {
					writeWB(wbElem(cpAirSync, "Sync", wbElem(cpAirSync, "Collections", wbElem(cpAirSync, "Collection",
						wbText(cpAirSync, "CollectionId", colID),
						wbText(cpAirSync, "Status", "3"),
					))))
					return
				}
				st.knownServerIDs = map[string]bool{}
				var adds []*wbNode
				for _, it := range st.items {
					st.knownServerIDs[it.serverID] = true
					readVal := it.read
					if readVal == "" {
						readVal = "0"
					}
					adds = append(adds, wbElem(cpAirSync, "Add",
						wbText(cpAirSync, "ServerId", it.serverID),
						wbElem(cpAirSync, "ApplicationData",
							wbText(cpEmail, "Subject", it.subject),
							wbText(cpEmail, "From", it.from),
							wbText(cpEmail, "DateReceived", it.date),
							wbText(cpEmail, "Read", readVal),
						),
					))
				}
				st.initialSyncPending = false
				st.seq++
				st.currentSyncKey = fmt.Sprintf("sk-ready-%d", st.seq)
				colChildren := []*wbNode{
					wbText(cpAirSync, "SyncKey", st.currentSyncKey),
					wbText(cpAirSync, "CollectionId", colID),
					wbText(cpAirSync, "Status", "1"),
				}
				if st.moreAvailable {
					colChildren = append(colChildren, wbElem(cpAirSync, "MoreAvailable"))
				}
				colChildren = append(colChildren, wbElem(cpAirSync, "Commands", adds...))
				writeWB(wbElem(cpAirSync, "Sync", wbElem(cpAirSync, "Collections", wbElem(cpAirSync, "Collection", colChildren...))))
				return
			}
			if reqSK == "" || reqSK == "0" {
				st.invalidCalls = append(st.invalidCalls, "empty-or-zero-synckey")
				http.Error(w, "invalid SyncKey for Sync Change", http.StatusBadRequest)
				return
			}
			st.changeSyncKeys = append(st.changeSyncKeys, reqSK)
			ch := cmds.child("Change")
			sid := ch.childText("ServerId")
			st.changeIDs = append(st.changeIDs, sid)
			if colID != st.folderID {
				writeWB(wbElem(cpAirSync, "Sync", wbElem(cpAirSync, "Collections", wbElem(cpAirSync, "Collection",
					wbText(cpAirSync, "CollectionId", colID),
					wbText(cpAirSync, "Status", "8"),
				))))
				return
			}
			if reqSK != st.currentSyncKey {
				writeWB(wbElem(cpAirSync, "Sync", wbElem(cpAirSync, "Collections", wbElem(cpAirSync, "Collection",
					wbText(cpAirSync, "CollectionId", colID),
					wbText(cpAirSync, "Status", "3"),
				))))
				return
			}
			if st.initialSyncPending || !st.knownServerIDs[sid] {
				writeWB(wbElem(cpAirSync, "Sync", wbElem(cpAirSync, "Collections", wbElem(cpAirSync, "Collection",
					wbText(cpAirSync, "SyncKey", st.currentSyncKey),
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
			if ad := ch.child("ApplicationData"); ad != nil {
				if v := ad.childText("Read"); v != "" {
					st.lastRead[sid] = v
				}
				if fl := ad.child("Flag"); fl != nil {
					st.lastFlag[sid] = fl.childText("FlagStatus")
				}
				if cats := ad.child("Categories"); cats != nil {
					var names []string
					for _, c := range cats.children("Category") {
						names = append(names, strings.TrimSpace(c.Text))
					}
					st.lastCategories[sid] = names
				}
			}
			st.seq++
			st.currentSyncKey = fmt.Sprintf("sk-next-%d", st.seq)
			writeWB(wbElem(cpAirSync, "Sync", wbElem(cpAirSync, "Collections", wbElem(cpAirSync, "Collection",
				wbText(cpAirSync, "SyncKey", st.currentSyncKey),
				wbText(cpAirSync, "CollectionId", colID),
				wbText(cpAirSync, "Status", "1"),
				wbElem(cpAirSync, "Responses",
					wbElem(cpAirSync, "Change",
						wbText(cpAirSync, "ServerId", sid),
						wbText(cpAirSync, "Status", "1"),
					),
				),
			))))
		default:
			http.NotFound(w, r)
		}
	}))
	return srv, st
}

func newStrictEASFixture(t *testing.T, easURL string) (dualReadFixture, AccountSecret) {
	t.Helper()
	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	t.Cleanup(func() { store.Close() })
	acc := Account{
		ID: "acc-strict-eas", Label: "公司 Exchange", Email: "owner@example.org",
		Provider: ProviderExchangeEAS, Endpoint: easURL, AuthMode: "eas-basic", SyncWindowDays: 30,
	}
	_ = store.UpsertAccount(acc)
	sec := AccountSecret{
		AuthMode: "eas-basic", Username: "owner@example.org", Password: "secret",
		DeviceID: "APPLTESTDEVICE123456789012", ProtocolVersion: "14.1", PolicyKey: "PK-1",
	}
	creds := newCredentialStoreWithBackend(newMemorySecretBackend())
	_ = creds.SaveAccountSecret(acc.ID, sec)
	folders, err := store.UpsertFoldersDual(acc.ID, []Folder{{DisplayName: "收件箱", FolderType: "inbox", EASRemoteID: "17"}}, true)
	if err != nil || len(folders) != 1 {
		t.Fatalf("创建目录失败：%+v err=%v", folders, err)
	}
	svc := &MailService{store: store, creds: creds}
	return dualReadFixture{svc: svc, store: store, acc: acc, inboxID: folders[0].ID, folder: folders[0]}, sec
}

// TestEASSetMessageReadReusesSyncedKeyWithoutReset 回归 #66 核心路径：
// 目录完成首次同步后，连续标已读（2 封邮件）、标星、设分类都必须复用并推进 eas_sync_key，0 次 SyncKey=0。
func TestEASSetMessageReadReusesSyncedKeyWithoutReset(t *testing.T) {
	d1 := time.Date(2026, 4, 1, 9, 0, 0, 0, time.UTC).Format("2006-01-02T15:04:05.000Z")
	d2 := time.Date(2026, 4, 1, 9, 5, 0, 0, time.UTC).Format("2006-01-02T15:04:05.000Z")
	srv, st := newStrictEASSyncServer(t, "17", []easStrictItem{
		{serverID: "17:1", subject: "邮件一", from: `"甲" <sender-a@example.org>`, date: d1},
		{serverID: "17:2", subject: "邮件二", from: `"乙" <sender-b@example.org>`, date: d2},
	}, false)
	defer srv.Close()

	f, sec := newStrictEASFixture(t, srv.URL)
	f.svc.easClient = newEASClient(srv.Client())
	ctx := context.Background()

	// 首次同步建立 SyncState
	page, viaEAS, err := f.svc.fetchFolderPageDual(ctx, f.acc, sec, f.folder, "", 50)
	if err != nil || !viaEAS {
		t.Fatalf("首次同步失败：viaEAS=%v err=%v", viaEAS, err)
	}
	if err := f.store.UpsertMessageSummariesDual(page.Messages, true); err != nil {
		t.Fatalf("入库失败：%v", err)
	}
	st.mu.Lock()
	afterSyncZero := st.syncZeroCalls
	st.mu.Unlock()
	if afterSyncZero != 1 {
		t.Fatalf("首次同步应发 1 次 SyncKey=0，实际 %d", afterSyncZero)
	}

	msgs, _ := f.store.ListMessages(MessageListQuery{AccountID: f.acc.ID, FolderID: f.folder.ID, View: "folder"})
	if len(msgs) != 2 {
		t.Fatalf("期望 2 封邮件，实际 %d", len(msgs))
	}
	var m1, m2 MessageSummary
	for _, m := range msgs {
		if m.EASRemoteID == "17:1" {
			m1 = m
		} else if m.EASRemoteID == "17:2" {
			m2 = m
		}
	}

	if err := f.svc.SetMessageRead(ctx, m1.ID, true); err != nil {
		t.Fatalf("第 1 封标已读失败：%v", err)
	}
	if err := f.svc.SetMessageRead(ctx, m2.ID, true); err != nil {
		t.Fatalf("第 2 封标已读失败：%v", err)
	}
	if starred, err := f.svc.ToggleLocalStar(ctx, m1.ID); err != nil || !starred {
		t.Fatalf("标星失败：starred=%v err=%v", starred, err)
	}
	if _, err := f.svc.UpdateMessageCategories(ctx, m2.ID, []string{"重要"}); err != nil {
		t.Fatalf("设分类失败：%v", err)
	}

	st.mu.Lock()
	defer st.mu.Unlock()
	if st.syncZeroCalls != afterSyncZero {
		t.Fatalf("已有有效 eas_sync_key 时回写不得再发 SyncKey=0，同步后=%d 当前=%d", afterSyncZero, st.syncZeroCalls)
	}
	if len(st.invalidCalls) != 0 {
		t.Fatalf("不得发出非法 SyncKey 请求：%v", st.invalidCalls)
	}
	if st.lastRead["17:1"] != "1" || st.lastRead["17:2"] != "1" || st.lastFlag["17:1"] != "2" || len(st.lastCategories["17:2"]) != 1 {
		t.Fatalf("回写状态异常：read=%v flag=%v cat=%v", st.lastRead, st.lastFlag, st.lastCategories)
	}
	folderAfter, _ := f.store.GetFolder(f.folder.ID)
	if folderAfter.EASSyncKey != st.currentSyncKey {
		t.Fatalf("本地 eas_sync_key 应推进到 %q，实际 %q", st.currentSyncKey, folderAfter.EASSyncKey)
	}
}

// TestEASPushThenSetMessageReadReusesPushedSyncKey 回归：EAS Ping 推送拉新后立即标已读，
// 应直接复用推送落库的 eas_sync_key 一次成功，不发 SyncKey=0。
func TestEASPushThenSetMessageReadReusesPushedSyncKey(t *testing.T) {
	d1 := time.Date(2026, 4, 2, 10, 0, 0, 0, time.UTC).Format("2006-01-02T15:04:05.000Z")
	srv, st := newStrictEASSyncServer(t, "17", []easStrictItem{
		{serverID: "17:10", subject: "实时推送新邮件", from: `"甲" <sender-a@example.org>`, date: d1},
	}, false)
	defer srv.Close()

	f, sec := newStrictEASFixture(t, srv.URL)
	f.svc.easClient = newEASClient(srv.Client())
	f.svc.handleEASPushFolderChange(context.Background(), f.store, f.acc, sec, f.folder)

	st.mu.Lock()
	afterPushZero := st.syncZeroCalls
	st.mu.Unlock()
	if afterPushZero != 1 {
		t.Fatalf("推送拉新应触发 1 次 SyncKey=0，实际 %d", afterPushZero)
	}
	msgs, _ := f.store.ListMessages(MessageListQuery{AccountID: f.acc.ID, FolderID: f.folder.ID, View: "folder"})
	if len(msgs) != 1 {
		t.Fatalf("推送后应入库 1 封邮件，实际 %d", len(msgs))
	}
	if err := f.svc.SetMessageRead(context.Background(), msgs[0].ID, true); err != nil {
		t.Fatalf("推送后立即标已读应直接成功，实际：%v", err)
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.syncZeroCalls != afterPushZero {
		t.Fatalf("推送后标已读应复用 eas_sync_key，不得再发 SyncKey=0（%d -> %d）", afterPushZero, st.syncZeroCalls)
	}
	if st.lastRead["17:10"] != "1" {
		t.Fatalf("服务端应收到 17:10 Read=1，实际 %v", st.lastRead)
	}
}

// TestEASSetMessageReadStatus3InvalidSyncKeySelfHeals 回归：服务端返回 Status=3（Invalid SyncKey）时，
// 应自动清空失效 key、重同步建链获取 freshSK 并直接携 freshSK 重试成功，且推进落库新 SyncKey。
func TestEASSetMessageReadStatus3InvalidSyncKeySelfHeals(t *testing.T) {
	d1 := time.Date(2026, 4, 3, 10, 0, 0, 0, time.UTC).Format("2006-01-02T15:04:05.000Z")
	srv, st := newStrictEASSyncServer(t, "17", []easStrictItem{
		{serverID: "17:1", subject: "SyncKey 失效恢复", from: `"甲" <sender-a@example.org>`, date: d1},
	}, false)
	defer srv.Close()

	f, sec := newStrictEASFixture(t, srv.URL)
	f.svc.easClient = newEASClient(srv.Client())
	ctx := context.Background()

	// 先完成一次同步，然后把本地 eas_sync_key 故意改为过期值触发 Status=3
	page, _, err := f.svc.fetchFolderPageDual(ctx, f.acc, sec, f.folder, "", 50)
	if err != nil {
		t.Fatalf("首次同步失败：%v", err)
	}
	_ = f.store.UpsertMessageSummariesDual(page.Messages, true)
	_ = f.store.UpdateFolderEASSyncKey(f.folder.ID, "17", "sk-stale-999")
	msgs, _ := f.store.ListMessages(MessageListQuery{AccountID: f.acc.ID, FolderID: f.folder.ID, View: "folder"})

	if err := f.svc.SetMessageRead(ctx, msgs[0].ID, true); err != nil {
		t.Fatalf("Status=3 应自动重同步并携新 SyncKey 自愈成功，实际：%v", err)
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.syncZeroCalls != 2 {
		t.Fatalf("Status=3 应仅在首次同步和自愈重同步各发 1 次 SyncKey=0（共 2 次），实际 %d", st.syncZeroCalls)
	}
	if len(st.changeSyncKeys) != 2 || st.changeSyncKeys[0] != "sk-stale-999" || !strings.HasPrefix(st.changeSyncKeys[1], "sk-ready-") {
		t.Fatalf("请求 changeSyncKeys 序列异常：%v", st.changeSyncKeys)
	}
	if st.lastRead["17:1"] != "1" {
		t.Fatalf("自愈后服务端应收到 17:1 Read=1，实际 %v", st.lastRead)
	}
	folderAfter, _ := f.store.GetFolder(f.folder.ID)
	if folderAfter.EASSyncKey != st.currentSyncKey {
		t.Fatalf("自愈后本地 eas_sync_key 应更新为 %q，实际 %q", st.currentSyncKey, folderAfter.EASSyncKey)
	}
	if folderAfter.NextCursor != "eas:w30:"+st.currentSyncKey {
		t.Fatalf("自愈后本地 eas: 游标应推进为 %q，实际 %q", "eas:w30:"+st.currentSyncKey, folderAfter.NextCursor)
	}
}

// TestEASSetMessageReadColdStartWithoutSyncKeyBootstrapsAndSucceeds 回归：
// 老库升级后目录 eas_sync_key 为空时，首次标已读自动完成建链同步再回写成功。
func TestEASSetMessageReadColdStartWithoutSyncKeyBootstrapsAndSucceeds(t *testing.T) {
	d1 := time.Date(2026, 4, 4, 10, 0, 0, 0, time.UTC)
	srv, st := newStrictEASSyncServer(t, "17", []easStrictItem{
		{serverID: "17:7", subject: "冷启动邮件", from: `"甲" <sender-a@example.org>`, date: d1.Format("2006-01-02T15:04:05.000Z")},
	}, false)
	defer srv.Close()

	f, _ := newStrictEASFixture(t, srv.URL)
	f.svc.easClient = newEASClient(srv.Client())
	if err := f.store.UpsertMessageSummariesDual([]MessageSummary{{
		AccountID: f.acc.ID, FolderID: f.folder.ID, EASRemoteID: "17:3",
		Subject: "冷启动邮件", SenderName: "甲", SenderEmail: "sender-a@example.org", ReceivedAt: d1.UnixMilli(),
	}}, true); err != nil {
		t.Fatalf("入库失败：%v", err)
	}
	msgs, _ := f.store.ListMessages(MessageListQuery{AccountID: f.acc.ID, FolderID: f.folder.ID, View: "folder"})
	if err := f.svc.SetMessageRead(context.Background(), msgs[0].ID, true); err != nil {
		t.Fatalf("冷启动缺 eas_sync_key 应自动建链并重定位后成功，实际：%v", err)
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.syncZeroCalls != 1 {
		t.Fatalf("冷启动建链只应发 1 次 SyncKey=0，实际 %d", st.syncZeroCalls)
	}
	if st.lastRead["17:7"] != "1" {
		t.Fatalf("应按指纹重定位到 17:7 并写 Read=1，实际 %v", st.lastRead)
	}
}

// TestEASConcurrentSetMessageReadSerializesSyncKey 回归：并发对同目录多封邮件标已读时，
// 按目录互斥锁串行推进 SyncKey，全部成功无竞态、无 Status=3/8。
func TestEASConcurrentSetMessageReadSerializesSyncKey(t *testing.T) {
	base := time.Date(2026, 4, 5, 10, 0, 0, 0, time.UTC)
	items := make([]easStrictItem, 0, 5)
	for i := 0; i < 5; i++ {
		items = append(items, easStrictItem{
			serverID: fmt.Sprintf("17:%d", i+1),
			subject:  fmt.Sprintf("并发测试邮件 %d", i+1),
			from:     `"甲" <sender-a@example.org>`,
			date:     base.Add(time.Duration(i) * time.Minute).Format("2006-01-02T15:04:05.000Z"),
		})
	}
	srv, st := newStrictEASSyncServer(t, "17", items, false)
	defer srv.Close()

	f, sec := newStrictEASFixture(t, srv.URL)
	f.svc.easClient = newEASClient(srv.Client())
	ctx := context.Background()
	page, _, err := f.svc.fetchFolderPageDual(ctx, f.acc, sec, f.folder, "", 50)
	if err != nil {
		t.Fatalf("首次同步失败：%v", err)
	}
	_ = f.store.UpsertMessageSummariesDual(page.Messages, true)
	msgs, _ := f.store.ListMessages(MessageListQuery{AccountID: f.acc.ID, FolderID: f.folder.ID, View: "folder"})
	if len(msgs) != 5 {
		t.Fatalf("期望 5 封邮件，实际 %d", len(msgs))
	}

	var wg sync.WaitGroup
	errs := make([]error, len(msgs))
	for i, m := range msgs {
		wg.Add(1)
		go func(idx int, id string) {
			defer wg.Done()
			errs[idx] = f.svc.SetMessageRead(ctx, id, true)
		}(i, m.ID)
	}
	wg.Wait()
	for i, e := range errs {
		if e != nil {
			t.Fatalf("并发标已读第 %d 封失败：%v", i, e)
		}
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.syncZeroCalls != 1 {
		t.Fatalf("并发标已读不应触发额外 SyncKey=0 重置，实际 %d", st.syncZeroCalls)
	}
	if len(st.lastRead) != 5 {
		t.Fatalf("5 封邮件应全部回写成功，实际 %v", st.lastRead)
	}
}

// TestEASApplySyncChangeRejectsEmptyOrZeroSyncKey 回归：协议层拒绝空或 "0" SyncKey，不发 HTTP 请求。
func TestEASApplySyncChangeRejectsEmptyOrZeroSyncKey(t *testing.T) {
	called := false
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		http.Error(w, "should not be called", http.StatusInternalServerError)
	}))
	defer srv.Close()
	client := newEASClient(srv.Client())
	for _, badKey := range []string{"", " ", "0"} {
		if _, err := client.SetReadStatus(context.Background(), srv.URL, "u", "p", "DEV", "14.1", "PK", "17", badKey, "17:1", true, nil); err == nil {
			t.Fatalf("syncKey=%q 必须被本地拒绝", badKey)
		}
	}
	if called {
		t.Fatalf("传入空或 0 syncKey 时不得发出任何 HTTP 请求")
	}
}

// TestEASWriteAdvancesFolderNextCursorForLoadOlder 回归：标已读推进 SyncKey 后，
// folders.next_cursor 中指向旧 SyncKey 的 eas: 游标同步推进，保证后续 LoadOlderMessages 连续。
func TestEASWriteAdvancesFolderNextCursorForLoadOlder(t *testing.T) {
	d1 := time.Date(2026, 4, 6, 10, 0, 0, 0, time.UTC).Format("2006-01-02T15:04:05.000Z")
	srv, st := newStrictEASSyncServer(t, "17", []easStrictItem{
		{serverID: "17:1", subject: "游标推进测试", from: `"甲" <sender-a@example.org>`, date: d1},
	}, true)
	defer srv.Close()

	f, sec := newStrictEASFixture(t, srv.URL)
	f.svc.easClient = newEASClient(srv.Client())
	ctx := context.Background()

	page, _, err := f.svc.fetchFolderPageDual(ctx, f.acc, sec, f.folder, "", 50)
	if err != nil || !page.HasMore {
		t.Fatalf("首页同步失败：hasMore=%v err=%v", page.HasMore, err)
	}
	_ = f.store.UpsertMessageSummariesDual(page.Messages, true)
	f.svc.saveFirstPageCursor(f.store, f.acc.Provider, f.folder, page.NextCursor, page.HasMore, true)

	msgs, _ := f.store.ListMessages(MessageListQuery{AccountID: f.acc.ID, FolderID: f.folder.ID, View: "folder"})
	if err := f.svc.SetMessageRead(ctx, msgs[0].ID, true); err != nil {
		t.Fatalf("标已读失败：%v", err)
	}
	folderAfter, _ := f.store.GetFolder(f.folder.ID)
	st.mu.Lock()
	wantSK := st.currentSyncKey
	st.mu.Unlock()
	if folderAfter.NextCursor != "eas:"+wantSK || !folderAfter.HasMore {
		t.Fatalf("标已读后翻页游标应推进为 %q 且保留 hasMore=true，实际 cursor=%q hasMore=%v",
			"eas:"+wantSK, folderAfter.NextCursor, folderAfter.HasMore)
	}
}

// TestEASFetchAndWriteTopLevelStatus12SelfHeals 回归：顶层 <Sync><Status>12</Status></Sync>
// 在冷启动和常规写回两条路径都必须保留状态码 12 并触发 FolderSync 刷新目录映射 -> 重建 SyncState -> 重试成功。
func TestEASFetchAndWriteTopLevelStatus12SelfHeals(t *testing.T) {
	d1 := time.Date(2026, 4, 7, 10, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	folderSyncCalls := 0
	currentSK := ""
	known := map[string]bool{}
	seq := 0
	lastRead := ""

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
		mu.Lock()
		defer mu.Unlock()
		switch cmd {
		case "FolderSync":
			folderSyncCalls++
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
			reqSK := strings.TrimSpace(col.childText("SyncKey"))
			if colID != "21" {
				// 顶层全局目录结构变更 Status=12（无 Collections）
				writeWB(wbElem(cpAirSync, "Sync", wbText(cpAirSync, "Status", "12")))
				return
			}
			if reqSK == "0" {
				known = map[string]bool{}
				seq++
				currentSK = fmt.Sprintf("sk-init-%d", seq)
				writeWB(wbElem(cpAirSync, "Sync", wbElem(cpAirSync, "Collections", wbElem(cpAirSync, "Collection",
					wbText(cpAirSync, "SyncKey", currentSK),
					wbText(cpAirSync, "CollectionId", colID),
					wbText(cpAirSync, "Status", "1"),
				))))
				return
			}
			if col.child("Commands") == nil {
				known = map[string]bool{"21:5": true}
				seq++
				currentSK = fmt.Sprintf("sk-ready-%d", seq)
				writeWB(wbElem(cpAirSync, "Sync", wbElem(cpAirSync, "Collections", wbElem(cpAirSync, "Collection",
					wbText(cpAirSync, "SyncKey", currentSK),
					wbText(cpAirSync, "CollectionId", colID),
					wbText(cpAirSync, "Status", "1"),
					wbElem(cpAirSync, "Commands",
						wbElem(cpAirSync, "Add",
							wbText(cpAirSync, "ServerId", "21:5"),
							wbElem(cpAirSync, "ApplicationData",
								wbText(cpEmail, "Subject", "顶层 12 自愈测试"),
								wbText(cpEmail, "From", `"甲" <sender-a@example.org>`),
								wbText(cpEmail, "DateReceived", d1.Format("2006-01-02T15:04:05.000Z")),
								wbText(cpEmail, "Read", "0"),
							),
						),
					),
				))))
				return
			}
			ch := col.child("Commands").child("Change")
			sid := ch.childText("ServerId")
			if reqSK != currentSK {
				writeWB(wbElem(cpAirSync, "Sync", wbElem(cpAirSync, "Collections", wbElem(cpAirSync, "Collection",
					wbText(cpAirSync, "CollectionId", colID),
					wbText(cpAirSync, "Status", "3"),
				))))
				return
			}
			if !known[sid] {
				writeWB(wbElem(cpAirSync, "Sync", wbElem(cpAirSync, "Collections", wbElem(cpAirSync, "Collection",
					wbText(cpAirSync, "SyncKey", currentSK),
					wbText(cpAirSync, "CollectionId", colID),
					wbText(cpAirSync, "Status", "1"),
					wbElem(cpAirSync, "Responses", wbElem(cpAirSync, "Change", wbText(cpAirSync, "ServerId", sid), wbText(cpAirSync, "Status", "8"))),
				))))
				return
			}
			lastRead = ch.child("ApplicationData").childText("Read")
			seq++
			currentSK = fmt.Sprintf("sk-next-%d", seq)
			writeWB(wbElem(cpAirSync, "Sync", wbElem(cpAirSync, "Collections", wbElem(cpAirSync, "Collection",
				wbText(cpAirSync, "SyncKey", currentSK),
				wbText(cpAirSync, "CollectionId", colID),
				wbText(cpAirSync, "Status", "1"),
				wbElem(cpAirSync, "Responses", wbElem(cpAirSync, "Change", wbText(cpAirSync, "ServerId", sid), wbText(cpAirSync, "Status", "1"))),
			))))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// 场景 A：冷启动遇顶层 Status=12 自愈成功
	f1 := newStatus8Fixture(t, srv.URL)
	f1.svc.easClient = newEASClient(srv.Client())
	_ = f1.store.UpdateFolderEASSyncKey(f1.folder.ID, "17", "")
	f1.svc.markTransportActive(f1.acc.ID, "eas", time.Minute)
	_ = f1.store.UpsertMessageSummariesDual([]MessageSummary{{
		AccountID: f1.acc.ID, FolderID: f1.folder.ID, EASRemoteID: "17:5",
		Subject: "顶层 12 自愈测试", SenderName: "甲", SenderEmail: "sender-a@example.org", ReceivedAt: d1.UnixMilli(),
	}}, true)
	msgs1, _ := f1.store.ListMessages(MessageListQuery{AccountID: f1.acc.ID, FolderID: f1.folder.ID, View: "folder"})
	var target1 MessageSummary
	for _, m := range msgs1 {
		if m.Subject == "顶层 12 自愈测试" {
			target1 = m
		}
	}
	if err := f1.svc.SetMessageRead(context.Background(), target1.ID, true); err != nil {
		t.Fatalf("冷启动顶层 Status=12 应自愈成功，实际：%v", err)
	}
	mu.Lock()
	if folderSyncCalls == 0 || lastRead != "1" {
		mu.Unlock()
		t.Fatalf("冷启动顶层 12 应触发 FolderSync 并写 Read=1，folderSync=%d lastRead=%q", folderSyncCalls, lastRead)
	}
	folderSyncCalls, lastRead = 0, ""
	mu.Unlock()

	// 场景 B：常规写回遇顶层 Status=12 自愈成功
	f2 := newStatus8Fixture(t, srv.URL)
	f2.svc.easClient = newEASClient(srv.Client())
	f2.svc.markTransportActive(f2.acc.ID, "eas", time.Minute)
	_ = f2.store.UpsertMessageSummariesDual([]MessageSummary{{
		AccountID: f2.acc.ID, FolderID: f2.folder.ID, EASRemoteID: "17:5",
		Subject: "顶层 12 自愈测试", SenderName: "甲", SenderEmail: "sender-a@example.org", ReceivedAt: d1.UnixMilli(),
	}}, true)
	msgs2, _ := f2.store.ListMessages(MessageListQuery{AccountID: f2.acc.ID, FolderID: f2.folder.ID, View: "folder"})
	var target2 MessageSummary
	for _, m := range msgs2 {
		if m.Subject == "顶层 12 自愈测试" {
			target2 = m
		}
	}
	if err := f2.svc.SetMessageRead(context.Background(), target2.ID, true); err != nil {
		t.Fatalf("常规写回顶层 Status=12 应自愈成功，实际：%v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if folderSyncCalls == 0 || lastRead != "1" {
		t.Fatalf("常规写回顶层 12 应触发 FolderSync 并写 Read=1，folderSync=%d lastRead=%q", folderSyncCalls, lastRead)
	}
}

// TestEASWriteReReadsCurrentTargetUnderLockPreventsCrossWrite 回归：
// 锁外旧 easMsgID 在并发重同步顺延后可能已指向另一封邮件；进入目录锁后必须通过 currentEASTarget 重读最新目标。
func TestEASWriteReReadsCurrentTargetUnderLockPreventsCrossWrite(t *testing.T) {
	d1 := time.Date(2026, 4, 8, 10, 0, 0, 0, time.UTC)
	d2 := time.Date(2026, 4, 8, 10, 1, 0, 0, time.UTC)
	srv, st := newStrictEASSyncServer(t, "17", []easStrictItem{
		{serverID: "17:1", subject: "邮件 B（占据旧 17:1）", from: `"乙" <sender-b@example.org>`, date: d2.Format("2006-01-02T15:04:05.000Z")},
		{serverID: "17:2", subject: "邮件 A（顺延至 17:2）", from: `"甲" <sender-a@example.org>`, date: d1.Format("2006-01-02T15:04:05.000Z")},
	}, false)
	defer srv.Close()

	f, sec := newStrictEASFixture(t, srv.URL)
	f.svc.easClient = newEASClient(srv.Client())
	ctx := context.Background()

	// 先完成一次同步（服务端已知 17:1=B, 17:2=A）
	page, _, err := f.svc.fetchFolderPageDual(ctx, f.acc, sec, f.folder, "", 50)
	if err != nil {
		t.Fatalf("同步失败：%v", err)
	}
	if err := f.store.UpsertMessageSummariesDual(page.Messages, true); err != nil {
		t.Fatalf("入库失败：%v", err)
	}
	msgs, _ := f.store.ListMessages(MessageListQuery{AccountID: f.acc.ID, FolderID: f.folder.ID, View: "folder"})
	var msgA MessageSummary
	for _, m := range msgs {
		if m.EASRemoteID == "17:2" {
			msgA = m
		}
	}
	if msgA.ID == "" {
		t.Fatalf("未找到邮件 A")
	}
	// 故意传入锁外过期的旧 ServerId="17:1"（此时 17:1 已是邮件 B）
	_, err = f.svc.easItemWriteWithSelfHealResult(ctx, f.store, f.acc, sec, f.folder, msgA, "17:1",
		func(cc context.Context, fldID, syncKey, msgID string, updater func(string)) (string, error) {
			return f.svc.getEASClient().SetReadStatus(cc, f.acc.Endpoint, sec.Username, sec.Password, sec.DeviceID, sec.ProtocolVersion, sec.PolicyKey, fldID, syncKey, msgID, true, updater)
		})
	if err != nil {
		t.Fatalf("锁内重读 currentEASTarget 后应写成功，实际：%v", err)
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.lastRead["17:2"] != "1" || st.lastRead["17:1"] != "" {
		t.Fatalf("必须改写最新目标 17:2，绝不串写旧 17:1，实际 lastRead=%v", st.lastRead)
	}
}

// TestEASUpsertFoldersDualClearsSyncKeyAndEASCursorOnRemap 回归：
// 目录 eas_remote_id 变更时必须清空 eas_sync_key 和 eas: 前缀游标，但不影响 ews: 游标；
// 同时验证老库 eas_remote_id=""、remote_id="eas:17" 时 UpdateFolderEASSyncKey 正常落库。
func TestEASUpsertFoldersDualClearsSyncKeyAndEASCursorOnRemap(t *testing.T) {
	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	defer store.Close()

	acc := Account{ID: "acc-remap", Label: "双通道", Email: "owner@example.org", Provider: ProviderExchangeEWS, Endpoint: "https://mail.corp.example.org/EWS/Exchange.asmx", AuthMode: "basic"}
	_ = store.UpsertAccount(acc)

	// 场景 1：双通道目录从 17 重映射为 21，eas_sync_key 和 eas: 游标应清空
	inboxEAS := Folder{ID: "fld-1", AccountID: acc.ID, RemoteID: "ews-inbox", EASRemoteID: "17", DisplayName: "收件箱", FolderType: "inbox", NextCursor: "eas:w30:sk-old-17", HasMore: true}
	_ = store.UpsertFolders([]Folder{inboxEAS})
	_, _ = store.UpsertFoldersDual(acc.ID, []Folder{{DisplayName: "收件箱", FolderType: "inbox", EASRemoteID: "17"}}, true)
	_ = store.UpdateFolderEASSyncKey(inboxEAS.ID, "17", "sk-old-17")
	_ = store.UpdateFolderCursor(inboxEAS.ID, "eas:w30:sk-old-17", true)
	if _, err := store.UpsertFoldersDual(acc.ID, []Folder{{DisplayName: "收件箱", FolderType: "inbox", EASRemoteID: "21"}}, true); err != nil {
		t.Fatalf("重映射失败：%v", err)
	}
	after, _ := store.GetFolder(inboxEAS.ID)
	if after.EASRemoteID != "21" || after.EASSyncKey != "" || after.NextCursor != "" || after.HasMore {
		t.Fatalf("目录重映射 17->21 后应清空 eas_sync_key 与 eas: 游标，实际：%+v", after)
	}

	// 场景 2：目录保留 ews:50 游标时重映射，ews:50 不得被清空
	_ = store.UpdateFolderCursor(inboxEAS.ID, "ews:50", true)
	_ = store.UpdateFolderEASSyncKey(inboxEAS.ID, "21", "sk-21")
	if _, err := store.UpsertFoldersDual(acc.ID, []Folder{{DisplayName: "收件箱", FolderType: "inbox", EASRemoteID: "22"}}, true); err != nil {
		t.Fatalf("重映射失败：%v", err)
	}
	afterEWS, _ := store.GetFolder(inboxEAS.ID)
	if afterEWS.EASSyncKey != "" || afterEWS.NextCursor != "ews:50" || !afterEWS.HasMore {
		t.Fatalf("重映射应清空 eas_sync_key 并保留 ews:50 游标，实际：%+v", afterEWS)
	}

	// 场景 3：老库行 eas_remote_id="" 且 remote_id="eas:17"，UpdateFolderEASSyncKey 必须能正常落库
	legacy := Folder{ID: "fld-legacy", AccountID: acc.ID, RemoteID: "eas:17", EASRemoteID: "", DisplayName: "旧目录", FolderType: "custom"}
	_ = store.UpsertFolders([]Folder{legacy})
	if err := store.UpdateFolderEASSyncKey(legacy.ID, "17", "sk-legacy-1"); err != nil {
		t.Fatalf("老库 eas:17 写入 SyncKey 失败：%v", err)
	}
	gotLegacy, _ := store.GetFolder(legacy.ID)
	if gotLegacy.EASSyncKey != "sk-legacy-1" {
		t.Fatalf("老库 eas:17 应成功落库 eas_sync_key=sk-legacy-1，实际 %q", gotLegacy.EASSyncKey)
	}
}

// TestEASWriteAdvancesWindowedCursorAndLoadOlderContinuous 回归：
// 验证 eas:w30:<sk> 推进、ews:50 隔离以及标已读后实调 LoadOlderMessages 连续翻页无 Status=3。
func TestEASWriteAdvancesWindowedCursorAndLoadOlderContinuous(t *testing.T) {
	d1 := time.Date(2026, 4, 9, 10, 0, 0, 0, time.UTC).Format("2006-01-02T15:04:05.000Z")
	srv, st := newStrictEASSyncServer(t, "17", []easStrictItem{
		{serverID: "17:1", subject: "带窗口游标测试", from: `"甲" <sender-a@example.org>`, date: d1},
	}, true)
	defer srv.Close()

	f, sec := newStrictEASFixture(t, srv.URL)
	f.svc.easClient = newEASClient(srv.Client())
	ctx := context.Background()

	// 先验证 ews:50 不会被 AdvanceFolderEASCursor 误改
	_ = f.store.UpdateFolderCursor(f.folder.ID, "ews:50", true)
	_ = f.store.AdvanceFolderEASCursor(f.folder.ID, "sk-ready-2", "sk-next-3")
	if got, _ := f.store.GetFolder(f.folder.ID); got.NextCursor != "ews:50" {
		t.Fatalf("AdvanceFolderEASCursor 不得误改 ews: 游标，实际 %q", got.NextCursor)
	}

	page, _, err := f.svc.fetchFolderPageDual(ctx, f.acc, sec, f.folder, "", 50)
	if err != nil {
		t.Fatalf("首页同步失败：%v", err)
	}
	_ = f.store.UpsertMessageSummariesDual(page.Messages, true)
	_ = f.store.UpdateFolderCursor(f.folder.ID, "eas:w30:"+page.NextCursor, true)

	msgs, _ := f.store.ListMessages(MessageListQuery{AccountID: f.acc.ID, FolderID: f.folder.ID, View: "folder"})
	if err := f.svc.SetMessageRead(ctx, msgs[0].ID, true); err != nil {
		t.Fatalf("标已读失败：%v", err)
	}
	st.mu.Lock()
	afterWriteSK := st.currentSyncKey
	afterWriteZero := st.syncZeroCalls
	st.mu.Unlock()
	if got, _ := f.store.GetFolder(f.folder.ID); got.NextCursor != "eas:w30:"+afterWriteSK {
		t.Fatalf("eas:w30: 游标应保留前缀并推进为 %q，实际 %q", "eas:w30:"+afterWriteSK, got.NextCursor)
	}

	// 实调 LoadOlderMessages，因游标已同步推进，不得再触发 SyncKey=0 重置
	if _, err := f.svc.LoadOlderMessages(ctx, f.acc.ID, f.folder.ID); err != nil {
		t.Fatalf("LoadOlderMessages 失败：%v", err)
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.syncZeroCalls != afterWriteZero {
		t.Fatalf("标已读推进 eas:w30: 游标后 LoadOlderMessages 不应触发 SyncKey=0（%d -> %d）", afterWriteZero, st.syncZeroCalls)
	}
}

// TestEASSetMessageReadStatus3ClearsStaleCursorOnRetryFailure 回归：
// Status=3 且阶段 2 重同步临时失败时，必须清理 next_cursor 中的失效 SyncKey，避免下次重复捞回。
func TestEASSetMessageReadStatus3ClearsStaleCursorOnRetryFailure(t *testing.T) {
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
		raw, _ := io.ReadAll(r.Body)
		tree, _ := wbxmlDecode(raw)
		col := tree.child("Collections").child("Collection")
		colID := col.childText("CollectionId")
		if col.child("Commands") != nil {
			b, _ := wbxmlEncode(wbElem(cpAirSync, "Sync", wbElem(cpAirSync, "Collections", wbElem(cpAirSync, "Collection",
				wbText(cpAirSync, "CollectionId", colID),
				wbText(cpAirSync, "Status", "3"),
			))))
			w.Header().Set("Content-Type", "application/vnd.ms-sync.wbxml")
			_, _ = w.Write(b)
			return
		}
		http.Error(w, "temporary failure", http.StatusInternalServerError)
	}))
	defer srv.Close()

	f, _ := newStrictEASFixture(t, srv.URL)
	f.svc.easClient = newEASClient(srv.Client())
	_ = f.store.UpdateFolderEASSyncKey(f.folder.ID, "17", "sk-bad-old")
	_ = f.store.UpdateFolderCursor(f.folder.ID, "eas:w30:sk-bad-old", true)
	d1 := time.Date(2026, 4, 10, 10, 0, 0, 0, time.UTC)
	_ = f.store.UpsertMessageSummariesDual([]MessageSummary{{
		AccountID: f.acc.ID, FolderID: f.folder.ID, EASRemoteID: "17:1",
		Subject: "失效游标清理测试", SenderName: "甲", SenderEmail: "sender-a@example.org", ReceivedAt: d1.UnixMilli(),
	}}, true)
	msgs, _ := f.store.ListMessages(MessageListQuery{AccountID: f.acc.ID, FolderID: f.folder.ID, View: "folder"})

	if err := f.svc.SetMessageRead(context.Background(), msgs[0].ID, true); err == nil {
		t.Fatalf("重同步失败时必须返回错误")
	}
	after, _ := f.store.GetFolder(f.folder.ID)
	if after.EASSyncKey != "" || after.NextCursor != "" || after.HasMore {
		t.Fatalf("Status=3 重试失败后应同时清空 eas_sync_key 与失效 next_cursor，实际：%+v", after)
	}
}

// TestEASStatus6AndColdStartMissingFromFirstPage 回归：
// 覆盖 Status=6 自愈成功，以及冷启动目标邮件不在首页时保留 Status=8 不盲写。
func TestEASStatus6AndColdStartMissingFromFirstPage(t *testing.T) {
	d1 := time.Date(2026, 4, 11, 10, 0, 0, 0, time.UTC)
	srv, st := newStrictEASSyncServer(t, "17", []easStrictItem{
		{serverID: "17:9", subject: "存在的邮件", from: `"甲" <sender-a@example.org>`, date: d1.Format("2006-01-02T15:04:05.000Z")},
	}, false)
	defer srv.Close()

	f, _ := newStrictEASFixture(t, srv.URL)
	f.svc.easClient = newEASClient(srv.Client())
	_ = f.store.UpsertMessageSummariesDual([]MessageSummary{{
		AccountID: f.acc.ID, FolderID: f.folder.ID, EASRemoteID: "17:1",
		Subject: "不在首页的历史邮件", SenderName: "乙", SenderEmail: "sender-b@example.org", ReceivedAt: d1.Add(-24 * time.Hour).UnixMilli(),
	}}, true)
	msgs, _ := f.store.ListMessages(MessageListQuery{AccountID: f.acc.ID, FolderID: f.folder.ID, View: "folder"})
	err := f.svc.SetMessageRead(context.Background(), msgs[0].ID, true)
	if err == nil || !strings.Contains(err.Error(), "状态码 8") {
		t.Fatalf("冷启动目标不在首页时应保留状态码 8 拒写，实际：%v", err)
	}
	st.mu.Lock()
	if len(st.changeIDs) != 0 {
		st.mu.Unlock()
		t.Fatalf("目标不在首页时不得发起 Change 盲写，实际：%v", st.changeIDs)
	}
	st.mu.Unlock()

	// 再验证 Status=6（Not found）可自愈成功
	dateStr := time.Date(2026, 12, 15, 12, 34, 48, 137000000, time.UTC).Format("2006-01-02T15:04:05.000Z")
	srv6, rec6 := newEASReadTestServer(t, func(r easReadTestRecord) string {
		if r.serverID == "17:1" {
			return "6"
		}
		return "1"
	}, &easRefreshAdd{
		serverID: "17:8", subject: "外网收到的未读邮件", from: `"同事" <colleague@example.com>`, date: dateStr,
	})
	defer srv6.Close()
	f6 := newDualReadFixture(t, srv6.URL)
	f6.svc.easClient = newEASClient(srv6.Client())
	if err := f6.svc.SetMessageRead(context.Background(), f6.msg.ID, true); err != nil {
		t.Fatalf("Status=6 应自愈成功，实际：%v", err)
	}
	if rec6.serverID != "17:8" || rec6.read != "1" {
		t.Fatalf("Status=6 自愈后应使用 17:8 写 Read=1，实际 serverID=%q read=%q", rec6.serverID, rec6.read)
	}
}

// TestEASSyncAccountAndSyncFolderPersistSyncKeyForWrite 回归：
// 通过 SyncAccount / SyncFolder 端到端同步后直接标已读复用 eas_sync_key，0 次额外 SyncKey=0。
func TestEASSyncAccountAndSyncFolderPersistSyncKeyForWrite(t *testing.T) {
	d1 := time.Date(2026, 4, 12, 10, 0, 0, 0, time.UTC).Format("2006-01-02T15:04:05.000Z")
	srv, st := newStrictEASSyncServer(t, "17", []easStrictItem{
		{serverID: "17:1", subject: "SyncAccount 同步邮件", from: `"甲" <sender-a@example.org>`, date: d1},
	}, false)
	defer srv.Close()

	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	defer store.Close()
	acc := Account{
		ID: "acc-strict-sync", Label: "公司 Exchange", Email: "owner@example.org",
		Provider: ProviderExchangeEAS, Endpoint: srv.URL, AuthMode: "eas-basic", SyncWindowDays: 30,
	}
	_ = store.UpsertAccount(acc)
	sec := AccountSecret{
		AuthMode: "eas-basic", Username: "owner@example.org", Password: "secret",
		DeviceID: "APPLTESTDEVICE123456789012", ProtocolVersion: "14.1", PolicyKey: "PK-1",
	}
	creds := newCredentialStoreWithBackend(newMemorySecretBackend())
	_ = creds.SaveAccountSecret(acc.ID, sec)
	svc := &MailService{store: store, creds: creds, easClient: newEASClient(srv.Client())}
	ctx := context.Background()

	if _, err := svc.SyncAccount(ctx, acc.ID); err != nil {
		t.Fatalf("SyncAccount 失败：%v", err)
	}
	folders, _ := store.ListFolders(acc.ID)
	if len(folders) != 1 {
		t.Fatalf("SyncAccount 后应有 1 个收件箱目录，实际 %d", len(folders))
	}
	inbox := folders[0]
	st.mu.Lock()
	afterAccZero := st.syncZeroCalls
	st.mu.Unlock()
	msgs, _ := store.ListMessages(MessageListQuery{AccountID: acc.ID, FolderID: inbox.ID, View: "folder"})
	if len(msgs) != 1 {
		t.Fatalf("SyncAccount 后应有 1 封邮件，实际 %d", len(msgs))
	}
	if err := svc.SetMessageRead(ctx, msgs[0].ID, true); err != nil {
		t.Fatalf("SyncAccount 后标已读应直接成功，实际：%v", err)
	}
	st.mu.Lock()
	if st.syncZeroCalls != afterAccZero {
		st.mu.Unlock()
		t.Fatalf("SyncAccount 后标已读不得再发 SyncKey=0（%d -> %d）", afterAccZero, st.syncZeroCalls)
	}
	st.mu.Unlock()

	if _, err := svc.SyncFolder(ctx, acc.ID, inbox.ID); err != nil {
		t.Fatalf("SyncFolder 失败：%v", err)
	}
	st.mu.Lock()
	afterFldZero := st.syncZeroCalls
	st.mu.Unlock()
	if err := svc.SetMessageRead(ctx, msgs[0].ID, false); err != nil {
		t.Fatalf("SyncFolder 后标未读应直接成功，实际：%v", err)
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.syncZeroCalls != afterFldZero {
		t.Fatalf("SyncFolder 后标未读不得再发 SyncKey=0（%d -> %d）", afterFldZero, st.syncZeroCalls)
	}
}

// TestEASBootstrappedStatus3ClearsInvalidKeyAndCursor 回归：
// 冷启动建链后回写命中 Status=3 时，提前返回仍必须清空刚落库的失效 eas_sync_key 与 eas: 游标，且不重复发 SyncKey=0。
func TestEASBootstrappedStatus3ClearsInvalidKeyAndCursor(t *testing.T) {
	d1 := time.Date(2026, 4, 13, 10, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	syncZeroCalls := 0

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
		raw, _ := io.ReadAll(r.Body)
		tree, _ := wbxmlDecode(raw)
		col := tree.child("Collections").child("Collection")
		colID := col.childText("CollectionId")
		reqSK := strings.TrimSpace(col.childText("SyncKey"))
		writeWB := func(node *wbNode) {
			b, _ := wbxmlEncode(node)
			w.Header().Set("Content-Type", "application/vnd.ms-sync.wbxml")
			_, _ = w.Write(b)
		}
		mu.Lock()
		defer mu.Unlock()
		if reqSK == "0" {
			syncZeroCalls++
			writeWB(wbElem(cpAirSync, "Sync", wbElem(cpAirSync, "Collections", wbElem(cpAirSync, "Collection",
				wbText(cpAirSync, "SyncKey", "sk-init-1"),
				wbText(cpAirSync, "CollectionId", colID),
				wbText(cpAirSync, "Status", "1"),
			))))
			return
		}
		if col.child("Commands") == nil {
			writeWB(wbElem(cpAirSync, "Sync", wbElem(cpAirSync, "Collections", wbElem(cpAirSync, "Collection",
				wbText(cpAirSync, "SyncKey", "sk-ready-1"),
				wbText(cpAirSync, "CollectionId", colID),
				wbText(cpAirSync, "Status", "1"),
				wbElem(cpAirSync, "Commands",
					wbElem(cpAirSync, "Add",
						wbText(cpAirSync, "ServerId", "17:1"),
						wbElem(cpAirSync, "ApplicationData",
							wbText(cpEmail, "Subject", "冷启动 3 清理测试"),
							wbText(cpEmail, "From", `"甲" <sender-a@example.org>`),
							wbText(cpEmail, "DateReceived", d1.Format("2006-01-02T15:04:05.000Z")),
							wbText(cpEmail, "Read", "0"),
						),
					),
				),
			))))
			return
		}
		// 模拟刚建链完就被其他设备重置，Change 返回 Status=3
		writeWB(wbElem(cpAirSync, "Sync", wbElem(cpAirSync, "Collections", wbElem(cpAirSync, "Collection",
			wbText(cpAirSync, "CollectionId", colID),
			wbText(cpAirSync, "Status", "3"),
		))))
	}))
	defer srv.Close()

	f, _ := newStrictEASFixture(t, srv.URL)
	f.svc.easClient = newEASClient(srv.Client())
	_ = f.store.UpsertMessageSummariesDual([]MessageSummary{{
		AccountID: f.acc.ID, FolderID: f.folder.ID, EASRemoteID: "17:1",
		Subject: "冷启动 3 清理测试", SenderName: "甲", SenderEmail: "sender-a@example.org", ReceivedAt: d1.UnixMilli(),
	}}, true)
	msgs, _ := f.store.ListMessages(MessageListQuery{AccountID: f.acc.ID, FolderID: f.folder.ID, View: "folder"})

	err := f.svc.SetMessageRead(context.Background(), msgs[0].ID, true)
	if err == nil || !strings.Contains(err.Error(), "状态码 3") {
		t.Fatalf("应返回状态码 3 错误，实际：%v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if syncZeroCalls != 1 {
		t.Fatalf("冷启动建链后命中 Status=3 不应重复发第二轮 SyncKey=0，实际 %d", syncZeroCalls)
	}
	after, _ := f.store.GetFolder(f.folder.ID)
	if after.EASSyncKey != "" || after.NextCursor != "" || after.HasMore {
		t.Fatalf("冷启动建链后命中 Status=3 应清空失效 eas_sync_key 与游标，实际：%+v", after)
	}
}

// TestEASRetryInitCollectionStatus12PreservesError 回归：
// 首页摘要截断触发 retryInit 后若集合级 Status=12，必须保留 easSyncStatusError 供上层识别刷新目录。
func TestEASRetryInitCollectionStatus12PreservesError(t *testing.T) {
	step := 0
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
		step++
		raw, _ := io.ReadAll(r.Body)
		tree, _ := wbxmlDecode(raw)
		colID := tree.child("Collections").child("Collection").childText("CollectionId")
		writeWB := func(node *wbNode) {
			b, _ := wbxmlEncode(node)
			w.Header().Set("Content-Type", "application/vnd.ms-sync.wbxml")
			_, _ = w.Write(b)
		}
		switch step {
		case 1:
			writeWB(wbElem(cpAirSync, "Sync", wbElem(cpAirSync, "Collections", wbElem(cpAirSync, "Collection",
				wbText(cpAirSync, "SyncKey", "sk-init-1"),
				wbText(cpAirSync, "CollectionId", colID),
				wbText(cpAirSync, "Status", "1"),
			))))
		case 2:
			// 触发 EOF 截断兜底进入 retryInit
			w.Header().Set("Content-Type", "application/vnd.ms-sync.wbxml")
			w.Header().Set("Content-Length", "100")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte{0x03, 0x01})
		default:
			// retryInit 返回集合级 Status=12
			writeWB(wbElem(cpAirSync, "Sync", wbElem(cpAirSync, "Collections", wbElem(cpAirSync, "Collection",
				wbText(cpAirSync, "CollectionId", colID),
				wbText(cpAirSync, "Status", "12"),
			))))
		}
	}))
	defer srv.Close()

	client := newEASClient(srv.Client())
	_, err := client.FetchFolderMessages(context.Background(), "acc", "fld", "17", srv.URL, "u", "p", "DEV", "14.1", "PK", 30, "", 50, nil)
	if !isEASFolderHierarchyChangedError(err) {
		t.Fatalf("retryInit 集合级 Status=12 必须返回可识别的目录变更错误，实际：%v", err)
	}
}
