package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/image/tiff"
)

func TestCredentialStoreChunkingForLargeEnterpriseToken(t *testing.T) {
	creds := newCredentialStoreWithBackend(newMemorySecretBackend())
	largeToken := strings.Repeat("eyJhbGciOiJSUzI1NiJ9.", 180) // > 3600 bytes，超过 mygo.MaxSecretSize
	secret := AccountSecret{
		AuthMode:     "oauth",
		AccessToken:  largeToken,
		RefreshToken: strings.Repeat("rftok-", 120),
		ExpiresAt:    time.Now().Add(time.Hour).UnixMilli(),
		ClientID:     "client-123",
		TenantID:     "common",
	}

	if err := creds.SaveAccountSecret("acc-big", secret); err != nil {
		t.Fatalf("保存超长凭据失败：%v", err)
	}
	loaded, err := creds.LoadAccountSecret("acc-big")
	if err != nil {
		t.Fatalf("读取超长凭据失败：%v", err)
	}
	if loaded.AccessToken != secret.AccessToken || loaded.RefreshToken != secret.RefreshToken {
		t.Fatalf("分片重组后的凭据与原始值不一致")
	}
	if err := creds.DeleteAccountSecret("acc-big"); err != nil {
		t.Fatalf("删除分片凭据失败：%v", err)
	}
	if _, err := creds.LoadAccountSecret("acc-big"); err == nil {
		t.Fatalf("删除后仍能读取到凭据")
	}
}

func TestMailStoreLRUEvictionPreservesMetadata(t *testing.T) {
	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开本地数据库失败：%v", err)
	}
	defer store.Close()

	acc := Account{
		ID:             "acc-1",
		Label:          "测试邮箱",
		Email:          "me@outlook.com",
		Provider:       ProviderExchangeGraph,
		Endpoint:       defaultGraphEndpoint,
		AuthMode:       "token",
		SyncWindowDays: 30,
		MaxBodyCacheMB: 10,
		ReadOnlyMode:   true,
	}
	if err := store.UpsertAccount(acc); err != nil {
		t.Fatalf("写入账号失败：%v", err)
	}
	if err := store.UpsertFolders([]Folder{{
		ID:          "fld-inbox",
		AccountID:   "acc-1",
		RemoteID:    "remote-inbox",
		DisplayName: "收件箱",
		FolderType:  "inbox",
	}}); err != nil {
		t.Fatalf("写入文件夹失败：%v", err)
	}

	if err := store.UpsertMessageSummaries([]MessageSummary{
		{
			ID: "m1", AccountID: "acc-1", FolderID: "fld-inbox", RemoteID: "r1",
			Subject: "第一封邮件", SenderName: "张三", SenderEmail: "zhang@corp.com",
			ReceivedAt: 1000, BodyPreview: "摘要一",
		},
		{
			ID: "m2", AccountID: "acc-1", FolderID: "fld-inbox", RemoteID: "r2",
			Subject: "第二封邮件", SenderName: "李四", SenderEmail: "li@corp.com",
			ReceivedAt: 2000, BodyPreview: "摘要二",
		},
	}); err != nil {
		t.Fatalf("写入邮件元数据失败：%v", err)
	}

	if err := store.SaveCachedBody("m1", "text", "", strings.Repeat("A", 600), 10); err != nil {
		t.Fatalf("缓存 m1 正文失败：%v", err)
	}
	time.Sleep(5 * time.Millisecond)
	if err := store.SaveCachedBody("m2", "text", "", strings.Repeat("B", 600), 10); err != nil {
		t.Fatalf("缓存 m2 正文失败：%v", err)
	}

	// 将容量上限压到 700 字节，m1 应该被 LRU 淘汰，但 m1 的元数据依然完好
	if err := store.enforceBodyCacheBytes(700); err != nil {
		t.Fatalf("执行 LRU 淘汰失败：%v", err)
	}
	if _, _, _, ok, _ := store.GetCachedBody("m1"); ok {
		t.Fatalf("期望最久未访问的 m1 正文被淘汰")
	}
	if _, _, _, ok, _ := store.GetCachedBody("m2"); !ok {
		t.Fatalf("期望最近访问的 m2 正文保留")
	}
	if summary, err := store.GetMessageSummary("m1"); err != nil || summary.BodyCached {
		t.Fatalf("期望 m1 元数据保留且 BodyCached=false，实际 err=%v cached=%v", err, summary.BodyCached)
	}
}

func TestMailServiceExchangeGraphReadOnlyFlow(t *testing.T) {
	attachmentPayload := []byte("hello aura attachment")
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Fatalf("安全铁线违背：Graph 只读同步发起了非 GET 请求 %s %s", r.Method, r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer test-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/v1.0/me":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"displayName":       "私人测试",
				"mail":              "tester@outlook.com",
				"userPrincipalName": "tester@outlook.com",
			})
		case r.URL.Path == "/v1.0/me/mailFolders":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"value": []map[string]any{
					{"id": "inbox-id", "displayName": "Inbox", "unreadItemCount": 1, "totalItemCount": 10},
				},
			})
		case r.URL.Path == "/v1.0/me/mailFolders/inbox-id/messages":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"value": []map[string]any{
					{
						"id":               "remote-msg-1",
						"subject":          "欢迎使用 Aura Mail",
						"bodyPreview":      "这是一封测试邮件预览",
						"receivedDateTime": "2026-12-12T08:00:00Z",
						"isRead":           false,
						"hasAttachments":   true,
						"from": map[string]any{
							"emailAddress": map[string]string{"name": "Outlook 团队", "address": "team@outlook.com"},
						},
					},
				},
			})
		case r.URL.Path == "/v1.0/me/messages/remote-msg-1":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":             "remote-msg-1",
				"hasAttachments": true,
				"body":           map[string]string{"contentType": "html", "content": "<p>完整 HTML 正文内容</p>"},
			})
		case r.URL.Path == "/v1.0/me/messages/remote-msg-1/attachments":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"value": []map[string]any{
					{"id": "att-1", "name": "设计方案.txt", "contentType": "text/plain", "size": len(attachmentPayload), "isInline": false},
				},
			})
		case r.URL.Path == "/v1.0/me/messages/remote-msg-1/attachments/att-1":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"contentBytes": base64.StdEncoding.EncodeToString(attachmentPayload),
			})
		case r.URL.Path == "/v1.0/me/messages" && r.URL.Query().Get("$search") != "":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"value": []map[string]any{
					{
						"id":               "remote-old-2023",
						"subject":          "2023 年度归档合同",
						"bodyPreview":      "历史老邮件命中结果",
						"receivedDateTime": "2023-05-01T10:00:00Z",
						"isRead":           true,
						"from": map[string]any{
							"emailAddress": map[string]string{"name": "法务部", "address": "legal@corp.com"},
						},
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	defer store.Close()

	svc := &MailService{
		store:       store,
		creds:       newCredentialStoreWithBackend(newMemorySecretBackend()),
		graphClient: newGraphClient(server.Client()),
		ewsClient:   newEWSClient(server.Client().Transport),
	}

	ctx := context.Background()
	acc, err := svc.ConnectExchangeGraphToken(ctx, GraphTokenConnectInput{
		Label:          "私人 Outlook",
		Endpoint:       server.URL + "/v1.0",
		AccessToken:    "test-token",
		SyncWindowDays: 30,
		MaxBodyCacheMB: 100,
	})
	if err != nil {
		t.Fatalf("Graph Token 只读接入失败：%v", err)
	}
	if acc.ReadOnlyMode || acc.Email != "tester@outlook.com" {
		t.Fatalf("账号信息异常：%+v", acc)
	}

	// 验证 L1 已同步且正文尚未预下载
	msgs, err := svc.ListMessages(MessageListQuery{AccountID: acc.ID, View: "inbox"})
	if err != nil || len(msgs) != 1 {
		t.Fatalf("期望收件箱有 1 封元数据，实际 err=%v len=%d", err, len(msgs))
	}
	if msgs[0].BodyCached {
		t.Fatalf("L1 同步阶段不应预下载正文")
	}

	// 验证 L2 按需拉取正文与附件清单
	detail, err := svc.GetMessageDetail(ctx, msgs[0].ID)
	if err != nil {
		t.Fatalf("按需拉取正文失败：%v", err)
	}
	if !detail.FetchedFromRemote || !strings.Contains(detail.BodyHTML, "完整 HTML 正文内容") || len(detail.Attachments) != 1 {
		t.Fatalf("按需正文结果异常：%+v", detail)
	}
	// 第二次读取应直接命中本地缓存
	cachedDetail, err := svc.GetMessageDetail(ctx, msgs[0].ID)
	if err != nil || cachedDetail.FetchedFromRemote {
		t.Fatalf("第二次读取应命中本地 L2 缓存")
	}

	// 验证 L3 按需下载附件
	att, err := svc.DownloadAttachment(ctx, detail.Attachments[0].ID)
	if err != nil || !att.Downloaded || att.LocalPath == "" {
		t.Fatalf("按需下载附件失败：err=%v att=%+v", err, att)
	}
	content, err := os.ReadFile(att.LocalPath)
	if err != nil || string(content) != string(attachmentPayload) {
		t.Fatalf("下载的附件内容不匹配：%q", string(content))
	}

	// 验证双轨搜索（含服务端历史老邮件）
	searchRes, err := svc.SearchMessages(ctx, SearchRequest{
		AccountID:     acc.ID,
		Query:         "合同",
		IncludeRemote: true,
	})
	if err != nil || !searchRes.RemoteSearched || len(searchRes.RemoteMatches) != 1 {
		t.Fatalf("服务端历史搜索失败：err=%v res=%+v", err, searchRes)
	}
}

func TestMailServiceExchangeEWSReadOnlyFlow(t *testing.T) {
	attData := base64.StdEncoding.EncodeToString([]byte("ews-file-bytes"))
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodyBytes := make([]byte, 64<<10)
		n, _ := r.Body.Read(bodyBytes)
		reqXML := string(bodyBytes[:n])
		if strings.Contains(reqXML, "DeleteItem") || strings.Contains(reqXML, "MoveItem") || strings.Contains(reqXML, "SendItem") {
			t.Fatalf("安全铁线违背：EWS 不允许发起删改或发送请求")
		}
		w.Header().Set("Content-Type", "text/xml; charset=utf-8")
		switch {
		case strings.Contains(reqXML, "<m:GetFolder>"):
			_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><GetFolderResponse><ResponseMessages><GetFolderResponseMessage ResponseClass="Success"><Folders><Folder><DisplayName>收件箱</DisplayName></Folder></Folders></GetFolderResponseMessage></ResponseMessages></GetFolderResponse></s:Body></s:Envelope>`))
		case strings.Contains(reqXML, "<m:FindFolder"):
			if !strings.Contains(reqXML, `Traversal="Deep"`) {
				t.Fatalf("期望 EWS FindFolder 使用 Traversal=\"Deep\" 以拉取子收件箱")
			}
			_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><FindFolderResponse><ResponseMessages><FindFolderResponseMessage ResponseClass="Success"><RootFolder IncludesLastItemInRange="true"><Folders><Folder><FolderId Id="ews-inbox"/><ParentFolderId Id="msgfolderroot"/><FolderClass>IPF.Note</FolderClass><DisplayName>收件箱</DisplayName><TotalCount>5</TotalCount><UnreadCount>1</UnreadCount><ChildFolderCount>1</ChildFolderCount></Folder><Folder><FolderId Id="ews-sub-inbox"/><ParentFolderId Id="ews-inbox"/><FolderClass>IPF.Note</FolderClass><DisplayName>项目告警</DisplayName><TotalCount>12</TotalCount><UnreadCount>3</UnreadCount><ChildFolderCount>0</ChildFolderCount></Folder><Folder><FolderId Id="ews-notes"/><ParentFolderId Id="msgfolderroot"/><FolderClass>IPF.StickyNote</FolderClass><DisplayName>注释</DisplayName><TotalCount>2</TotalCount><UnreadCount>0</UnreadCount></Folder></Folders></RootFolder></FindFolderResponseMessage></ResponseMessages></FindFolderResponse></s:Body></s:Envelope>`))
		case strings.Contains(reqXML, "<m:FindItem"):
			_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><FindItemResponse><ResponseMessages><FindItemResponseMessage ResponseClass="Success"><RootFolder IncludesLastItemInRange="true" IndexedPagingOffset="1"><Items><Message><ItemId Id="ews-msg-1"/><Subject>公司内网 EWS 测试</Subject><DateTimeReceived>2026-12-12T09:30:00Z</DateTimeReceived><HasAttachments>true</HasAttachments><IsRead>false</IsRead><Preview>内网邮件摘要</Preview><From><Mailbox><Name>架构组</Name><EmailAddress>arch@company.internal</EmailAddress></Mailbox></From></Message></Items></RootFolder></FindItemResponseMessage></ResponseMessages></FindItemResponse></s:Body></s:Envelope>`))
		case strings.Contains(reqXML, "<m:GetItem>"):
			_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><GetItemResponse><ResponseMessages><GetItemResponseMessage ResponseClass="Success"><Items><Message><Body BodyType="Text">自建 Exchange 正文内容</Body><Attachments><FileAttachment><AttachmentId Id="ews-att-1"/><Name>内网报告.pdf</Name><ContentType>application/pdf</ContentType><Size>14</Size><IsInline>false</IsInline></FileAttachment></Attachments></Message></Items></GetItemResponseMessage></ResponseMessages></GetItemResponse></s:Body></s:Envelope>`))
		case strings.Contains(reqXML, "<m:GetAttachment>"):
			_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><GetAttachmentResponse><ResponseMessages><GetAttachmentResponseMessage ResponseClass="Success"><Attachments><FileAttachment><Content>` + attData + `</Content></FileAttachment></Attachments></GetAttachmentResponseMessage></ResponseMessages></GetAttachmentResponse></s:Body></s:Envelope>`))
		default:
			http.Error(w, "unknown soap action", http.StatusBadRequest)
		}
	}))
	defer server.Close()

	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	defer store.Close()

	svc := &MailService{
		store:       store,
		creds:       newCredentialStoreWithBackend(newMemorySecretBackend()),
		graphClient: newGraphClient(server.Client()),
		ewsClient:   newEWSClient(server.Client().Transport),
	}

	ctx := context.Background()
	acc, err := svc.ConnectExchangeEWS(ctx, EWSConnectInput{
		Label:    "公司 Exchange",
		Endpoint: server.URL + "/EWS/Exchange.asmx",
		Email:    "me@company.internal",
		Username: "CORP\\me",
		Password: "secret-password",
		AuthType: EWSAuthBasic,
	})
	if err != nil {
		t.Fatalf("EWS 只读接入失败：%v", err)
	}
	folders, err := svc.ListFolders(acc.ID)
	if err != nil || len(folders) != 2 {
		t.Fatalf("期望过滤非邮件目录后保留主收件箱+子收件箱共 2 个，实际 err=%v len=%d folders=%+v", err, len(folders), folders)
	}
	var foundSub bool
	for _, f := range folders {
		if f.DisplayName == "项目告警" && f.ParentRemoteID == "ews-inbox" {
			foundSub = true
		}
	}
	if !foundSub {
		t.Fatalf("未正确解析出收件箱子文件夹：%+v", folders)
	}
	msgs, err := svc.ListMessages(MessageListQuery{AccountID: acc.ID, View: "inbox"})
	if err != nil || len(msgs) != 1 || msgs[0].Subject != "公司内网 EWS 测试" {
		t.Fatalf("EWS 收件箱同步结果异常：err=%v msgs=%+v", err, msgs)
	}
	detail, err := svc.GetMessageDetail(ctx, msgs[0].ID)
	if err != nil || detail.BodyText != "自建 Exchange 正文内容" || len(detail.Attachments) != 1 {
		t.Fatalf("EWS 按需拉取正文失败：err=%v detail=%+v", err, detail)
	}
	att, err := svc.DownloadAttachment(ctx, detail.Attachments[0].ID)
	if err != nil || !att.Downloaded {
		t.Fatalf("EWS 按需下载附件失败：err=%v att=%+v", err, att)
	}
}

func TestMailServiceWriteOperationsAndDisplayName(t *testing.T) {
	var (
		gotSend     bool
		gotReply    bool
		gotMoveDel  bool
		gotReadUpd  bool
		gotFromName string
	)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodyBytes := make([]byte, 64<<10)
		n, _ := r.Body.Read(bodyBytes)
		reqXML := string(bodyBytes[:n])
		w.Header().Set("Content-Type", "text/xml; charset=utf-8")
		switch {
		case strings.Contains(reqXML, "<m:GetFolder>"):
			_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><GetFolderResponse><ResponseMessages><GetFolderResponseMessage ResponseClass="Success"><Folders><Folder><DisplayName>收件箱</DisplayName></Folder></Folders></GetFolderResponseMessage></ResponseMessages></GetFolderResponse></s:Body></s:Envelope>`))
		case strings.Contains(reqXML, "<m:FindFolder"):
			_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><FindFolderResponse><ResponseMessages><FindFolderResponseMessage ResponseClass="Success"><RootFolder IncludesLastItemInRange="true"><Folders><Folder><FolderId Id="ews-inbox"/><ParentFolderId Id="msgfolderroot"/><FolderClass>IPF.Note</FolderClass><DisplayName>收件箱</DisplayName><TotalCount>1</TotalCount><UnreadCount>1</UnreadCount></Folder></Folders></RootFolder></FindFolderResponseMessage></ResponseMessages></FindFolderResponse></s:Body></s:Envelope>`))
		case strings.Contains(reqXML, "<m:FindItem"):
			_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><FindItemResponse><ResponseMessages><FindItemResponseMessage ResponseClass="Success"><RootFolder IncludesLastItemInRange="true"><Items><Message><ItemId Id="ews-msg-w1"/><Subject>测试原邮件</Subject><DateTimeReceived>2026-12-12T09:30:00Z</DateTimeReceived><IsRead>false</IsRead><From><Mailbox><Name>同事A</Name><EmailAddress>a@company.internal</EmailAddress></Mailbox></From></Message></Items></RootFolder></FindItemResponseMessage></ResponseMessages></FindItemResponse></s:Body></s:Envelope>`))
		case strings.Contains(reqXML, "<m:GetItem>"):
			_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><GetItemResponse><ResponseMessages><GetItemResponseMessage ResponseClass="Success"><Items><Message><ItemId Id="ews-msg-w1" ChangeKey="ck-123"/></Message></Items></GetItemResponseMessage></ResponseMessages></GetItemResponse></s:Body></s:Envelope>`))
		case strings.Contains(reqXML, "<m:UpdateItem"):
			gotReadUpd = true
			_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><UpdateItemResponse><ResponseMessages><UpdateItemResponseMessage ResponseClass="Success"/></ResponseMessages></UpdateItemResponse></s:Body></s:Envelope>`))
		case strings.Contains(reqXML, "<m:CreateItem") && strings.Contains(reqXML, "<t:Message>"):
			gotSend = true
			if strings.Contains(reqXML, "<t:Name>张明</t:Name>") {
				gotFromName = "张明"
			}
			_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><CreateItemResponse><ResponseMessages><CreateItemResponseMessage ResponseClass="Success"/></ResponseMessages></CreateItemResponse></s:Body></s:Envelope>`))
		case strings.Contains(reqXML, "<t:ReplyToItem>") || strings.Contains(reqXML, "<t:ReplyAllToItem>"):
			gotReply = true
			_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><CreateItemResponse><ResponseMessages><CreateItemResponseMessage ResponseClass="Success"/></ResponseMessages></CreateItemResponse></s:Body></s:Envelope>`))
		case strings.Contains(reqXML, `DeleteType="MoveToDeletedItems"`):
			gotMoveDel = true
			_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><DeleteItemResponse><ResponseMessages><DeleteItemResponseMessage ResponseClass="Success"/></ResponseMessages></DeleteItemResponse></s:Body></s:Envelope>`))
		default:
			http.Error(w, "unexpected soap", http.StatusBadRequest)
		}
	}))
	defer server.Close()

	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	defer store.Close()

	svc := &MailService{
		store:       store,
		creds:       newCredentialStoreWithBackend(newMemorySecretBackend()),
		graphClient: newGraphClient(server.Client()),
		ewsClient:   newEWSClient(server.Client().Transport),
	}

	ctx := context.Background()
	acc, err := svc.ConnectExchangeEWS(ctx, EWSConnectInput{
		Label:       "公司 Exchange",
		DisplayName: "初始名",
		Endpoint:    server.URL + "/EWS/Exchange.asmx",
		Email:       "me@company.internal",
		Username:    "CORP\\me",
		Password:    "pwd",
		AuthType:    EWSAuthBasic,
	})
	if err != nil {
		t.Fatalf("接入失败：%v", err)
	}

	// 测试修改发件人显示姓名 + 锁定只读模式拦截
	acc, err = svc.UpdateAccountProfile(UpdateAccountProfileInput{
		AccountID:    acc.ID,
		Label:        "公司 Exchange",
		DisplayName:  "张明",
		ReadOnlyMode: true,
	})
	if err != nil || acc.DisplayName != "张明" || !acc.ReadOnlyMode {
		t.Fatalf("更新账号资料失败：err=%v acc=%+v", err, acc)
	}
	if err := svc.SendMail(ctx, SendMailInput{AccountID: acc.ID, To: []string{"to@company.internal"}, Subject: "拦截测试", Body: "hi"}); err == nil {
		t.Fatalf("只读保护开启时应拒绝发信")
	}

	// 关闭只读保护后，执行发送、回复、同步已读、软删除
	acc, err = svc.UpdateAccountProfile(UpdateAccountProfileInput{
		AccountID:    acc.ID,
		Label:        "公司 Exchange",
		DisplayName:  "张明",
		ReadOnlyMode: false,
	})
	if err != nil {
		t.Fatalf("解除只读保护失败：%v", err)
	}
	if err := svc.SendMail(ctx, SendMailInput{AccountID: acc.ID, To: []string{"to@company.internal"}, Subject: "发送测试", Body: "hello"}); err != nil {
		t.Fatalf("发送失败：%v", err)
	}
	msgs, _ := svc.ListMessages(MessageListQuery{AccountID: acc.ID, View: "inbox"})
	if len(msgs) != 1 {
		t.Fatalf("期望收件箱 1 封邮件")
	}
	if err := svc.SetMessageRead(ctx, msgs[0].ID, true); err != nil {
		t.Fatalf("同步已读失败：%v", err)
	}
	if err := svc.ReplyMail(ctx, ReplyMailInput{AccountID: acc.ID, MessageID: msgs[0].ID, Body: "收到，谢谢"}); err != nil {
		t.Fatalf("回复失败：%v", err)
	}
	if err := svc.DeleteMessage(ctx, msgs[0].ID); err != nil {
		t.Fatalf("安全软删除失败：%v", err)
	}
	if !gotSend || gotFromName != "张明" || !gotReply || !gotMoveDel || !gotReadUpd {
		t.Fatalf("写操作断言未全部触发：send=%v from=%q reply=%v moveDel=%v read=%v", gotSend, gotFromName, gotReply, gotMoveDel, gotReadUpd)
	}
	after, _ := svc.ListMessages(MessageListQuery{AccountID: acc.ID, View: "inbox"})
	if len(after) != 0 {
		t.Fatalf("删除后本地列表应移除该邮件，实际剩余 %d", len(after))
	}
}

func TestMailServiceFolderManagementAndMoveMessages(t *testing.T) {
	var (
		gotCreate bool
		gotRename bool
		gotMove   bool
		gotDelFld bool
	)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodyBytes := make([]byte, 64<<10)
		n, _ := r.Body.Read(bodyBytes)
		reqXML := string(bodyBytes[:n])
		w.Header().Set("Content-Type", "text/xml; charset=utf-8")
		switch {
		case strings.Contains(reqXML, "<m:GetFolder>"):
			_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><GetFolderResponse><ResponseMessages><GetFolderResponseMessage ResponseClass="Success"><Folders><Folder><FolderId Id="ews-custom-1" ChangeKey="fk-1"/><DisplayName>收件箱</DisplayName></Folder></Folders></GetFolderResponseMessage></ResponseMessages></GetFolderResponse></s:Body></s:Envelope>`))
		case strings.Contains(reqXML, "<m:FindFolder"):
			_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><FindFolderResponse><ResponseMessages><FindFolderResponseMessage ResponseClass="Success"><RootFolder IncludesLastItemInRange="true"><Folders><Folder><FolderId Id="ews-inbox"/><ParentFolderId Id="msgfolderroot"/><FolderClass>IPF.Note</FolderClass><DisplayName>收件箱</DisplayName><TotalCount>1</TotalCount><UnreadCount>1</UnreadCount></Folder></Folders></RootFolder></FindFolderResponseMessage></ResponseMessages></FindFolderResponse></s:Body></s:Envelope>`))
		case strings.Contains(reqXML, "<m:FindItem"):
			_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><FindItemResponse><ResponseMessages><FindItemResponseMessage ResponseClass="Success"><RootFolder IncludesLastItemInRange="true"><Items><Message><ItemId Id="ews-msg-m1"/><Subject>待移动邮件</Subject><DisplayTo>张三; 李四</DisplayTo><DateTimeReceived>2026-12-12T09:30:00Z</DateTimeReceived><IsRead>false</IsRead><From><Mailbox><Name>王五</Name><EmailAddress>w@corp.internal</EmailAddress></Mailbox></From></Message></Items></RootFolder></FindItemResponseMessage></ResponseMessages></FindItemResponse></s:Body></s:Envelope>`))
		case strings.Contains(reqXML, "<m:CreateFolder>"):
			gotCreate = true
			_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><CreateFolderResponse><ResponseMessages><CreateFolderResponseMessage ResponseClass="Success"><Folders><Folder><FolderId Id="ews-custom-1"/></Folder></Folders></CreateFolderResponseMessage></ResponseMessages></CreateFolderResponse></s:Body></s:Envelope>`))
		case strings.Contains(reqXML, "<m:UpdateFolder>"):
			gotRename = true
			_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><UpdateFolderResponse><ResponseMessages><UpdateFolderResponseMessage ResponseClass="Success"/></ResponseMessages></UpdateFolderResponse></s:Body></s:Envelope>`))
		case strings.Contains(reqXML, "<m:MoveItem>"):
			gotMove = true
			_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><MoveItemResponse><ResponseMessages><MoveItemResponseMessage ResponseClass="Success"><Items><Message><ItemId Id="ews-msg-m1-moved"/></Message></Items></MoveItemResponseMessage></ResponseMessages></MoveItemResponse></s:Body></s:Envelope>`))
		case strings.Contains(reqXML, `<m:DeleteFolder DeleteType="MoveToDeletedItems">`):
			gotDelFld = true
			_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><DeleteFolderResponse><ResponseMessages><DeleteFolderResponseMessage ResponseClass="Success"/></ResponseMessages></DeleteFolderResponse></s:Body></s:Envelope>`))
		default:
			http.Error(w, "unexpected soap", http.StatusBadRequest)
		}
	}))
	defer server.Close()

	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	defer store.Close()

	svc := &MailService{
		store:       store,
		creds:       newCredentialStoreWithBackend(newMemorySecretBackend()),
		graphClient: newGraphClient(server.Client()),
		ewsClient:   newEWSClient(server.Client().Transport),
	}

	ctx := context.Background()
	acc, err := svc.ConnectExchangeEWS(ctx, EWSConnectInput{
		Label: "公司", Endpoint: server.URL + "/EWS/Exchange.asmx",
		Email: "me@corp.internal", Username: "me", Password: "pwd", AuthType: EWSAuthBasic,
	})
	if err != nil {
		t.Fatalf("接入失败：%v", err)
	}

	folders, _ := svc.ListFolders(acc.ID)
	inbox := folders[0]

	// 禁止删除系统默认收件箱
	if err := svc.DeleteFolder(ctx, DeleteFolderInput{AccountID: acc.ID, FolderID: inbox.ID}); err == nil {
		t.Fatalf("系统默认文件夹应禁止删除")
	}

	// 在收件箱下新建子文件夹并重命名
	sub, err := svc.CreateFolder(ctx, CreateFolderInput{
		AccountID: acc.ID, ParentFolderID: inbox.ID, DisplayName: "核心项目",
	})
	if err != nil || sub.ParentRemoteID != inbox.RemoteID {
		t.Fatalf("创建子文件夹失败：err=%v sub=%+v", err, sub)
	}
	renamed, err := svc.RenameFolder(ctx, RenameFolderInput{
		AccountID: acc.ID, FolderID: sub.ID, DisplayName: "Q4核心项目",
	})
	if err != nil || renamed.DisplayName != "Q4核心项目" {
		t.Fatalf("重命名文件夹失败：err=%v renamed=%+v", err, renamed)
	}

	// 验证 DisplayTo 已解析且移动邮件后更新 folder_id 和新 remote_id
	msgs, _ := svc.ListMessages(MessageListQuery{AccountID: acc.ID, View: "inbox"})
	if len(msgs) != 1 || len(msgs[0].To) != 2 {
		t.Fatalf("期望解析出 2 个 DisplayTo 收件人，实际 %+v", msgs)
	}
	movedCount, err := svc.MoveMessages(ctx, MoveMessagesInput{
		MessageIDs: []string{msgs[0].ID}, TargetFolderID: sub.ID,
	})
	if err != nil || movedCount != 1 {
		t.Fatalf("移动邮件失败：err=%v moved=%d", err, movedCount)
	}
	movedList, _ := svc.ListMessages(MessageListQuery{AccountID: acc.ID, View: "folder", FolderID: sub.ID})
	if len(movedList) != 1 || movedList[0].RemoteID != "ews-msg-m1-moved" {
		t.Fatalf("移动后目标文件夹数据异常：%+v", movedList)
	}

	// 删除自定义文件夹
	if err := svc.DeleteFolder(ctx, DeleteFolderInput{AccountID: acc.ID, FolderID: sub.ID}); err != nil {
		t.Fatalf("删除自定义文件夹失败：%v", err)
	}
	if !gotCreate || !gotRename || !gotMove || !gotDelFld {
		t.Fatalf("断言未全部触发：create=%v rename=%v move=%v del=%v", gotCreate, gotRename, gotMove, gotDelFld)
	}
}

func TestMailServiceForwardAttachmentBCCAndSignature(t *testing.T) {
	var (
		gotSaveOnly  bool
		gotCreateAtt bool
		gotSendItem  bool
		gotForward   bool
		gotBcc       bool
	)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodyBytes := make([]byte, 128<<10)
		n, _ := r.Body.Read(bodyBytes)
		reqXML := string(bodyBytes[:n])
		w.Header().Set("Content-Type", "text/xml; charset=utf-8")
		switch {
		case strings.Contains(reqXML, "<m:GetFolder>"):
			_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><GetFolderResponse><ResponseMessages><GetFolderResponseMessage ResponseClass="Success"><Folders><Folder><DisplayName>收件箱</DisplayName></Folder></Folders></GetFolderResponseMessage></ResponseMessages></GetFolderResponse></s:Body></s:Envelope>`))
		case strings.Contains(reqXML, "<m:FindFolder"):
			_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><FindFolderResponse><ResponseMessages><FindFolderResponseMessage ResponseClass="Success"><RootFolder IncludesLastItemInRange="true"><Folders><Folder><FolderId Id="ews-inbox"/><ParentFolderId Id="msgfolderroot"/><FolderClass>IPF.Note</FolderClass><DisplayName>收件箱</DisplayName><TotalCount>1</TotalCount><UnreadCount>0</UnreadCount></Folder></Folders></RootFolder></FindFolderResponseMessage></ResponseMessages></FindFolderResponse></s:Body></s:Envelope>`))
		case strings.Contains(reqXML, "<m:FindItem"):
			_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><FindItemResponse><ResponseMessages><FindItemResponseMessage ResponseClass="Success"><RootFolder IncludesLastItemInRange="true"><Items><Message><ItemId Id="ews-msg-f1"/><Subject>需转发邮件</Subject><DateTimeReceived>2026-12-12T09:30:00Z</DateTimeReceived><IsRead>true</IsRead><From><Mailbox><Name>同事</Name><EmailAddress>colleague@corp.internal</EmailAddress></Mailbox></From></Message></Items></RootFolder></FindItemResponseMessage></ResponseMessages></FindItemResponse></s:Body></s:Envelope>`))
		case strings.Contains(reqXML, "<m:GetItem>"):
			_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><GetItemResponse><ResponseMessages><GetItemResponseMessage ResponseClass="Success"><Items><Message><ItemId Id="ews-msg-f1" ChangeKey="ck-f1"/></Message></Items></GetItemResponseMessage></ResponseMessages></GetItemResponse></s:Body></s:Envelope>`))
		case strings.Contains(reqXML, "<t:ForwardItem>"):
			gotForward = true
			if strings.Contains(reqXML, "<t:BccRecipients>") {
				gotBcc = true
			}
			_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><CreateItemResponse><ResponseMessages><CreateItemResponseMessage ResponseClass="Success"/></ResponseMessages></CreateItemResponse></s:Body></s:Envelope>`))
		case strings.Contains(reqXML, `MessageDisposition="SaveOnly"`):
			gotSaveOnly = true
			if strings.Contains(reqXML, "<t:BccRecipients>") {
				gotBcc = true
			}
			_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><CreateItemResponse><ResponseMessages><CreateItemResponseMessage ResponseClass="Success"><Items><Message><ItemId Id="draft-att-1" ChangeKey="ck-d1"/></Message></Items></CreateItemResponseMessage></ResponseMessages></CreateItemResponse></s:Body></s:Envelope>`))
		case strings.Contains(reqXML, "<m:CreateAttachment>"):
			gotCreateAtt = true
			_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><CreateAttachmentResponse><ResponseMessages><CreateAttachmentResponseMessage ResponseClass="Success"/></ResponseMessages></CreateAttachmentResponse></s:Body></s:Envelope>`))
		case strings.Contains(reqXML, `<m:SendItem SaveItemToFolder="true">`):
			gotSendItem = true
			_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><SendItemResponse><ResponseMessages><SendItemResponseMessage ResponseClass="Success"/></ResponseMessages></SendItemResponse></s:Body></s:Envelope>`))
		default:
			http.Error(w, "unexpected soap", http.StatusBadRequest)
		}
	}))
	defer server.Close()

	tmpDir := t.TempDir()
	attPath := tmpDir + "/demo.txt"
	if err := os.WriteFile(attPath, []byte("attachment-demo-bytes"), 0o600); err != nil {
		t.Fatalf("写入临时附件失败：%v", err)
	}

	store, err := openMailStore(tmpDir)
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	defer store.Close()

	svc := &MailService{
		store:       store,
		creds:       newCredentialStoreWithBackend(newMemorySecretBackend()),
		graphClient: newGraphClient(server.Client()),
		ewsClient:   newEWSClient(server.Client().Transport),
	}

	ctx := context.Background()
	acc, err := svc.ConnectExchangeEWS(ctx, EWSConnectInput{
		Label: "公司", Endpoint: server.URL + "/EWS/Exchange.asmx",
		Email: "me@corp.internal", Username: "me", Password: "pwd", AuthType: EWSAuthBasic,
	})
	if err != nil {
		t.Fatalf("接入失败：%v", err)
	}
	acc, err = svc.UpdateAccountProfile(UpdateAccountProfileInput{
		AccountID: acc.ID, Label: "公司", DisplayName: "张明", Signature: "-- \n张明 | 前端开发", ReadOnlyMode: false,
	})
	if err != nil || !strings.Contains(acc.Signature, "张明") {
		t.Fatalf("保存账号签名失败：err=%v acc=%+v", err, acc)
	}

	// 测试带本地附件与密送发送
	if err := svc.SendMail(ctx, SendMailInput{
		AccountID: acc.ID, To: []string{"to@corp.internal"}, Bcc: []string{"bcc@corp.internal"},
		Subject: "附件测试", Body: "见附件", AttachmentPaths: []string{attPath},
	}); err != nil {
		t.Fatalf("带附件发信失败：%v", err)
	}

	// 测试转发邮件
	msgs, _ := svc.ListMessages(MessageListQuery{AccountID: acc.ID, View: "inbox"})
	if err := svc.ForwardMail(ctx, ForwardMailInput{
		AccountID: acc.ID, MessageID: msgs[0].ID, To: []string{"boss@corp.internal"},
		Bcc: []string{"audit@corp.internal"}, Body: "请审阅",
	}); err != nil {
		t.Fatalf("转发邮件失败：%v", err)
	}

	if !gotSaveOnly || !gotCreateAtt || !gotSendItem || !gotForward || !gotBcc {
		t.Fatalf("里程碑 B 断言未全部触发：saveOnly=%v createAtt=%v sendItem=%v forward=%v bcc=%v", gotSaveOnly, gotCreateAtt, gotSendItem, gotForward, gotBcc)
	}
}

func TestMailServiceInlineCIDThreadFlagAndSyncSettings(t *testing.T) {
	inlineImgBytes := []byte("fake-png-bytes")
	inlineImgB64 := base64.StdEncoding.EncodeToString(inlineImgBytes)
	var gotFlagUpdate bool

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodyBytes := make([]byte, 64<<10)
		n, _ := r.Body.Read(bodyBytes)
		reqXML := string(bodyBytes[:n])
		w.Header().Set("Content-Type", "text/xml; charset=utf-8")
		switch {
		case strings.Contains(reqXML, "<m:GetFolder>"):
			_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><GetFolderResponse><ResponseMessages><GetFolderResponseMessage ResponseClass="Success"><Folders><Folder><DisplayName>收件箱</DisplayName></Folder></Folders></GetFolderResponseMessage></ResponseMessages></GetFolderResponse></s:Body></s:Envelope>`))
		case strings.Contains(reqXML, "<m:FindFolder"):
			_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><FindFolderResponse><ResponseMessages><FindFolderResponseMessage ResponseClass="Success"><RootFolder IncludesLastItemInRange="true"><Folders><Folder><FolderId Id="ews-inbox"/><ParentFolderId Id="msgfolderroot"/><FolderClass>IPF.Note</FolderClass><DisplayName>收件箱</DisplayName><TotalCount>2</TotalCount><UnreadCount>1</UnreadCount></Folder></Folders></RootFolder></FindFolderResponseMessage></ResponseMessages></FindFolderResponse></s:Body></s:Envelope>`))
		case strings.Contains(reqXML, "<m:FindItem"):
			_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><FindItemResponse><ResponseMessages><FindItemResponseMessage ResponseClass="Success"><RootFolder IncludesLastItemInRange="true"><Items><Message><ItemId Id="ews-c1"/><ConversationId Id="conv-99"/><Subject>设计评审</Subject><DateTimeReceived>2026-12-12T08:00:00Z</DateTimeReceived><HasAttachments>true</HasAttachments><IsRead>true</IsRead><Flag><FlagStatus>NotFlagged</FlagStatus></Flag><From><Mailbox><Name>设计师</Name><EmailAddress>design@corp.internal</EmailAddress></Mailbox></From></Message><Message><ItemId Id="ews-c2"/><ConversationId Id="conv-99"/><Subject>Re: 设计评审</Subject><DateTimeReceived>2026-12-12T09:00:00Z</DateTimeReceived><HasAttachments>false</HasAttachments><IsRead>false</IsRead><Flag><FlagStatus>Flagged</FlagStatus></Flag><From><Mailbox><Name>产品</Name><EmailAddress>pm@corp.internal</EmailAddress></Mailbox></From></Message></Items></RootFolder></FindItemResponseMessage></ResponseMessages></FindItemResponse></s:Body></s:Envelope>`))
		case strings.Contains(reqXML, "<m:GetItem>") && strings.Contains(reqXML, "item:Body"):
			_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><GetItemResponse><ResponseMessages><GetItemResponseMessage ResponseClass="Success"><Items><Message><Body BodyType="HTML">&lt;p&gt;图表：&lt;img src="cid:img001@corp"/&gt;&lt;/p&gt;</Body><Attachments><FileAttachment><AttachmentId Id="att-inline-1"/><Name>chart.png</Name><ContentType>image/png</ContentType><ContentId>img001@corp</ContentId><Size>14</Size><IsInline>true</IsInline></FileAttachment></Attachments></Message></Items></GetItemResponseMessage></ResponseMessages></GetItemResponse></s:Body></s:Envelope>`))
		case strings.Contains(reqXML, "<m:GetItem>"):
			_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><GetItemResponse><ResponseMessages><GetItemResponseMessage ResponseClass="Success"><Items><Message><ItemId Id="ews-c1" ChangeKey="ck-c1"/></Message></Items></GetItemResponseMessage></ResponseMessages></GetItemResponse></s:Body></s:Envelope>`))
		case strings.Contains(reqXML, "<m:GetAttachment>"):
			_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><GetAttachmentResponse><ResponseMessages><GetAttachmentResponseMessage ResponseClass="Success"><Attachments><FileAttachment><Content>` + inlineImgB64 + `</Content></FileAttachment></Attachments></GetAttachmentResponseMessage></ResponseMessages></GetAttachmentResponse></s:Body></s:Envelope>`))
		case strings.Contains(reqXML, "<m:UpdateItem") && strings.Contains(reqXML, "item:Flag"):
			gotFlagUpdate = true
			_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><UpdateItemResponse><ResponseMessages><UpdateItemResponseMessage ResponseClass="Success"/></ResponseMessages></UpdateItemResponse></s:Body></s:Envelope>`))
		default:
			http.Error(w, "unexpected soap", http.StatusBadRequest)
		}
	}))
	defer server.Close()

	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	defer store.Close()

	svc := &MailService{
		store:       store,
		creds:       newCredentialStoreWithBackend(newMemorySecretBackend()),
		graphClient: newGraphClient(server.Client()),
		ewsClient:   newEWSClient(server.Client().Transport),
	}

	ctx := context.Background()
	acc, err := svc.ConnectExchangeEWS(ctx, EWSConnectInput{
		Label: "公司", Endpoint: server.URL + "/EWS/Exchange.asmx",
		Email: "me@corp.internal", Username: "me", Password: "pwd", AuthType: EWSAuthBasic,
	})
	if err != nil {
		t.Fatalf("接入失败：%v", err)
	}

	// 验证后台同步配置读写
	updatedCfg, err := svc.UpdateSyncSettings(SyncSettings{AutoSyncMinutes: 5, EnableNotifications: false})
	if err != nil || updatedCfg.AutoSyncMinutes != 5 || updatedCfg.EnableNotifications {
		t.Fatalf("同步设置读写异常：err=%v cfg=%+v", err, updatedCfg)
	}

	msgs, _ := svc.ListMessages(MessageListQuery{AccountID: acc.ID, View: "inbox"})
	if len(msgs) != 2 {
		t.Fatalf("期望 2 封邮件，实际 %d", len(msgs))
	}
	// msgs 按时间倒序，msgs[0] 是 Flagged 的 ews-c2，msgs[1] 是带内嵌图片的 ews-c1
	if !msgs[0].LocalStarred {
		t.Fatalf("期望服务端 Flagged 邮件同步为星标状态")
	}

	// 验证内嵌图片 cid: 自动替换为 data:image/png;base64,... 且返回 2 封会话脉络
	detail, err := svc.GetMessageDetail(ctx, msgs[1].ID)
	if err != nil {
		t.Fatalf("获取正文失败：%v", err)
	}
	if !strings.Contains(detail.BodyHTML, "data:image/png;base64,"+inlineImgB64) {
		t.Fatalf("内嵌 cid: 图片未替换为 data URI：%s", detail.BodyHTML)
	}
	if len(detail.ThreadMessages) != 2 {
		t.Fatalf("期望同会话脉络包含 2 封往来邮件，实际 %d", len(detail.ThreadMessages))
	}

	// 验证切换星标同步回写至 Exchange Flag
	starred, err := svc.ToggleLocalStar(ctx, msgs[1].ID)
	if err != nil || !starred || !gotFlagUpdate {
		t.Fatalf("星标回写服务器失败：err=%v starred=%v gotFlag=%v", err, starred, gotFlagUpdate)
	}
}

func TestMailServiceSuggestContactsLocalAndEWSDirectory(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodyBytes := make([]byte, 64<<10)
		n, _ := r.Body.Read(bodyBytes)
		reqXML := string(bodyBytes[:n])
		w.Header().Set("Content-Type", "text/xml; charset=utf-8")
		switch {
		case strings.Contains(reqXML, "<m:GetFolder>"):
			_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><GetFolderResponse><ResponseMessages><GetFolderResponseMessage ResponseClass="Success"><Folders><Folder><DisplayName>收件箱</DisplayName></Folder></Folders></GetFolderResponseMessage></ResponseMessages></GetFolderResponse></s:Body></s:Envelope>`))
		case strings.Contains(reqXML, "<m:FindFolder"):
			_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><FindFolderResponse><ResponseMessages><FindFolderResponseMessage ResponseClass="Success"><RootFolder IncludesLastItemInRange="true"><Folders><Folder><FolderId Id="ews-inbox"/><ParentFolderId Id="msgfolderroot"/><FolderClass>IPF.Note</FolderClass><DisplayName>收件箱</DisplayName></Folder></Folders></RootFolder></FindFolderResponseMessage></ResponseMessages></FindFolderResponse></s:Body></s:Envelope>`))
		case strings.Contains(reqXML, "<m:FindItem"):
			_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><FindItemResponse><ResponseMessages><FindItemResponseMessage ResponseClass="Success"><RootFolder IncludesLastItemInRange="true"><Items><Message><ItemId Id="ews-ct-1"/><Subject>周报</Subject><DateTimeReceived>2026-12-12T08:00:00Z</DateTimeReceived><From><Mailbox><Name>张三</Name><EmailAddress>zhangsan@corp.internal</EmailAddress></Mailbox></From></Message></Items></RootFolder></FindItemResponseMessage></ResponseMessages></FindItemResponse></s:Body></s:Envelope>`))
		case strings.Contains(reqXML, "<m:ResolveNames"):
			// 模拟 EWS 常见的 Warning + MultipleResults 多人候选返回
			_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><ResolveNamesResponse><ResponseMessages><ResolveNamesResponseMessage ResponseClass="Warning"><ResponseCode>ErrorNameResolutionMultipleResults</ResponseCode><ResolutionSet><Resolution><Mailbox><Name>张三</Name><EmailAddress>zhangsan@corp.internal</EmailAddress></Mailbox></Resolution><Resolution><Mailbox><Name>张四</Name><EmailAddress>zhangsi@corp.internal</EmailAddress></Mailbox></Resolution></ResolutionSet></ResolveNamesResponseMessage></ResponseMessages></ResolveNamesResponse></s:Body></s:Envelope>`))
		default:
			http.Error(w, "unexpected soap", http.StatusBadRequest)
		}
	}))
	defer server.Close()

	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	defer store.Close()

	svc := &MailService{
		store:       store,
		creds:       newCredentialStoreWithBackend(newMemorySecretBackend()),
		graphClient: newGraphClient(server.Client()),
		ewsClient:   newEWSClient(server.Client().Transport),
	}

	ctx := context.Background()
	acc, err := svc.ConnectExchangeEWS(ctx, EWSConnectInput{
		Label: "公司", Endpoint: server.URL + "/EWS/Exchange.asmx",
		Email: "me@corp.internal", Username: "me", Password: "pwd", AuthType: EWSAuthBasic,
	})
	if err != nil {
		t.Fatalf("接入失败：%v", err)
	}

	suggestions, err := svc.SuggestContacts(ctx, acc.ID, "张")
	if err != nil || len(suggestions) != 1 {
		t.Fatalf("单字查询应命中本地联系人 1 条，实际 err=%v list=%+v", err, suggestions)
	}
	// 两字查询会同时查询公司 EWS 通讯录并自动去重
	suggestions2, err := svc.SuggestContacts(ctx, acc.ID, "zhang")
	if err != nil || len(suggestions2) != 2 {
		t.Fatalf("期望本地 + EWS 通讯录去重后共 2 条，实际 err=%v list=%+v", err, suggestions2)
	}
	if suggestions2[0].Source != "local" || suggestions2[1].Source != "directory" {
		t.Fatalf("期望本地优先、目录补充，实际 %+v", suggestions2)
	}
}

func TestMailServiceSendMarkdownHTMLAndInlineImage(t *testing.T) {
	var createdBody, createAttBody, sentItemBody string

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body := string(raw)
		w.Header().Set("Content-Type", "text/xml; charset=utf-8")

		switch {
		case strings.Contains(body, "GetFolder"):
			_, _ = w.Write([]byte(`<?xml version="1.0"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types"><s:Body><m:GetFolderResponse><m:ResponseMessages><m:GetFolderResponseMessage ResponseClass="Success"><m:Folders><t:Folder><t:FolderId Id="ews-inbox"/><t:DisplayName>收件箱</t:DisplayName><t:TotalCount>0</t:TotalCount><t:UnreadCount>0</t:UnreadCount></t:Folder></m:Folders></m:GetFolderResponseMessage></m:ResponseMessages></m:GetFolderResponse></s:Body></s:Envelope>`))
		case strings.Contains(body, "FindFolder"):
			_, _ = w.Write([]byte(`<?xml version="1.0"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types"><s:Body><m:FindFolderResponse><m:ResponseMessages><m:FindFolderResponseMessage ResponseClass="Success"><m:RootFolder IncludesLastItemInRange="true"><t:Folders><t:Folder><t:FolderId Id="ews-inbox"/><t:DisplayName>收件箱</t:DisplayName><t:FolderClass>IPF.Note</t:FolderClass><t:TotalCount>0</t:TotalCount><t:UnreadCount>0</t:UnreadCount></t:Folder></t:Folders></m:RootFolder></m:FindFolderResponseMessage></m:ResponseMessages></m:FindFolderResponse></s:Body></s:Envelope>`))
		case strings.Contains(body, "FindItem"):
			_, _ = w.Write([]byte(`<?xml version="1.0"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types"><s:Body><m:FindItemResponse><m:ResponseMessages><m:FindItemResponseMessage ResponseClass="Success"><m:RootFolder IncludesLastItemInRange="true"><t:Items/></m:RootFolder></m:FindItemResponseMessage></m:ResponseMessages></m:FindItemResponse></s:Body></s:Envelope>`))
		case strings.Contains(body, "CreateItem"):
			createdBody = body
			_, _ = w.Write([]byte(`<?xml version="1.0"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types"><s:Body><m:CreateItemResponse><m:ResponseMessages><m:CreateItemResponseMessage ResponseClass="Success"><m:Items><t:Message><t:ItemId Id="draft-html-1" ChangeKey="ck-1"/></t:Message></m:Items></m:CreateItemResponseMessage></m:ResponseMessages></m:CreateItemResponse></s:Body></s:Envelope>`))
		case strings.Contains(body, "CreateAttachment"):
			createAttBody = body
			_, _ = w.Write([]byte(`<?xml version="1.0"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages"><s:Body><m:CreateAttachmentResponse><m:ResponseMessages><m:CreateAttachmentResponseMessage ResponseClass="Success"/></m:ResponseMessages></m:CreateAttachmentResponse></s:Body></s:Envelope>`))
		case strings.Contains(body, "GetItem"):
			_, _ = w.Write([]byte(`<?xml version="1.0"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types"><s:Body><m:GetItemResponse><m:ResponseMessages><m:GetItemResponseMessage ResponseClass="Success"><m:Items><t:Message><t:ItemId Id="draft-html-1" ChangeKey="ck-2"/></t:Message></m:Items></m:GetItemResponseMessage></m:ResponseMessages></m:GetItemResponse></s:Body></s:Envelope>`))
		case strings.Contains(body, "SendItem"):
			sentItemBody = body
			_, _ = w.Write([]byte(`<?xml version="1.0"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages"><s:Body><m:SendItemResponse><m:ResponseMessages><m:SendItemResponseMessage ResponseClass="Success"/></m:ResponseMessages></m:SendItemResponse></s:Body></s:Envelope>`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	defer store.Close()

	svc := &MailService{
		store:       store,
		creds:       newCredentialStoreWithBackend(newMemorySecretBackend()),
		graphClient: newGraphClient(server.Client()),
		ewsClient:   newEWSClient(server.Client().Transport),
	}

	ctx := context.Background()
	acc, err := svc.ConnectExchangeEWS(ctx, EWSConnectInput{
		Label: "公司", Endpoint: server.URL + "/EWS/Exchange.asmx",
		Email: "me@corp.internal", Username: "me", Password: "pwd", AuthType: EWSAuthBasic,
	})
	if err != nil {
		t.Fatalf("接入失败：%v", err)
	}

	// 1x1 透明 PNG
	pasted, err := svc.SavePastedImage("data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg==", "image/png")
	if err != nil {
		t.Fatalf("保存粘贴截图失败：%v", err)
	}
	if pasted.Path == "" || pasted.SizeBytes == 0 || pasted.ContentType != "image/png" {
		t.Fatalf("粘贴截图返回值异常：%+v", pasted)
	}

	err = svc.SendMail(ctx, SendMailInput{
		AccountID: acc.ID,
		To:        []string{"alice@corp.internal"},
		Subject:   "Markdown HTML 发信测试",
		Body:      "# 标题\n\n**加粗** ![截图](cid:img-test-1)",
		BodyHTML:  `<div><h2>标题</h2><p><strong>加粗</strong> <img src="cid:img-test-1"/></p></div>`,
		InlineAttachments: []InlineAttachmentInput{
			{
				ContentID:   "img-test-1",
				Path:        pasted.Path,
				Name:        pasted.Name,
				ContentType: pasted.ContentType,
			},
		},
	})
	if err != nil {
		t.Fatalf("发送 HTML 邮件失败：%v", err)
	}
	if !strings.Contains(createdBody, `MessageDisposition="SaveOnly"`) || !strings.Contains(createdBody, `BodyType="HTML"`) {
		t.Fatalf("期望 EWS CreateItem 使用 SaveOnly 与 HTML 正文，实际：%s", createdBody)
	}
	// 验证 EWS FileAttachmentType 严格元素顺序：ContentId -> IsInline -> Content
	idxCID := strings.Index(createAttBody, "<t:ContentId>img-test-1</t:ContentId>")
	idxInline := strings.Index(createAttBody, "<t:IsInline>true</t:IsInline>")
	idxContent := strings.Index(createAttBody, "<t:Content>")
	if idxCID < 0 || idxInline < 0 || idxContent < 0 || !(idxCID < idxInline && idxInline < idxContent) {
		t.Fatalf("期望 EWS 内联附件按 ContentId -> IsInline -> Content 顺序输出，实际：%s", createAttBody)
	}
	if !strings.Contains(sentItemBody, `Id="draft-html-1" ChangeKey="ck-2"`) {
		t.Fatalf("期望 SendItem 使用刷新后的 ChangeKey，实际：%s", sentItemBody)
	}
}

func TestMailServiceDraftAutoSaveAndServerSync(t *testing.T) {
	var createDraftCount, updateDraftCount, deleteDraftCount int

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body := string(raw)
		w.Header().Set("Content-Type", "text/xml; charset=utf-8")

		switch {
		case strings.Contains(body, "GetFolder"):
			_, _ = w.Write([]byte(`<?xml version="1.0"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types"><s:Body><m:GetFolderResponse><m:ResponseMessages><m:GetFolderResponseMessage ResponseClass="Success"><m:Folders><t:Folder><t:FolderId Id="ews-inbox"/><t:DisplayName>收件箱</t:DisplayName><t:TotalCount>0</t:TotalCount><t:UnreadCount>0</t:UnreadCount></t:Folder></m:Folders></m:GetFolderResponseMessage></m:ResponseMessages></m:GetFolderResponse></s:Body></s:Envelope>`))
		case strings.Contains(body, "FindFolder"):
			_, _ = w.Write([]byte(`<?xml version="1.0"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types"><s:Body><m:FindFolderResponse><m:ResponseMessages><m:FindFolderResponseMessage ResponseClass="Success"><m:RootFolder IncludesLastItemInRange="true"><t:Folders><t:Folder><t:FolderId Id="ews-inbox"/><t:DisplayName>收件箱</t:DisplayName><t:FolderClass>IPF.Note</t:FolderClass><t:TotalCount>0</t:TotalCount><t:UnreadCount>0</t:UnreadCount></t:Folder></t:Folders></m:RootFolder></m:FindFolderResponseMessage></m:ResponseMessages></m:FindFolderResponse></s:Body></s:Envelope>`))
		case strings.Contains(body, "FindItem"):
			_, _ = w.Write([]byte(`<?xml version="1.0"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types"><s:Body><m:FindItemResponse><m:ResponseMessages><m:FindItemResponseMessage ResponseClass="Success"><m:RootFolder IncludesLastItemInRange="true"><t:Items/></m:RootFolder></m:FindItemResponseMessage></m:ResponseMessages></m:FindItemResponse></s:Body></s:Envelope>`))
		case strings.Contains(body, "CreateItem") && strings.Contains(body, `Id="drafts"`):
			createDraftCount++
			_, _ = w.Write([]byte(`<?xml version="1.0"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types"><s:Body><m:CreateItemResponse><m:ResponseMessages><m:CreateItemResponseMessage ResponseClass="Success"><m:Items><t:Message><t:ItemId Id="remote-draft-99" ChangeKey="ck-d1"/></t:Message></m:Items></m:CreateItemResponseMessage></m:ResponseMessages></m:CreateItemResponse></s:Body></s:Envelope>`))
		case strings.Contains(body, "CreateItem"):
			_, _ = w.Write([]byte(`<?xml version="1.0"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages"><s:Body><m:CreateItemResponse><m:ResponseMessages><m:CreateItemResponseMessage ResponseClass="Success"/></m:ResponseMessages></m:CreateItemResponse></s:Body></s:Envelope>`))
		case strings.Contains(body, "GetItem"):
			_, _ = w.Write([]byte(`<?xml version="1.0"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types"><s:Body><m:GetItemResponse><m:ResponseMessages><m:GetItemResponseMessage ResponseClass="Success"><m:Items><t:Message><t:ItemId Id="remote-draft-99" ChangeKey="ck-d2"/></t:Message></m:Items></m:GetItemResponseMessage></m:ResponseMessages></m:GetItemResponse></s:Body></s:Envelope>`))
		case strings.Contains(body, "UpdateItem"):
			updateDraftCount++
			_, _ = w.Write([]byte(`<?xml version="1.0"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages"><s:Body><m:UpdateItemResponse><m:ResponseMessages><m:UpdateItemResponseMessage ResponseClass="Success"/></m:ResponseMessages></m:UpdateItemResponse></s:Body></s:Envelope>`))
		case strings.Contains(body, "DeleteItem") && strings.Contains(body, `DeleteType="MoveToDeletedItems"`):
			deleteDraftCount++
			_, _ = w.Write([]byte(`<?xml version="1.0"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages"><s:Body><m:DeleteItemResponse><m:ResponseMessages><m:DeleteItemResponseMessage ResponseClass="Success"/></m:ResponseMessages></m:DeleteItemResponse></s:Body></s:Envelope>`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	defer store.Close()

	svc := &MailService{
		store:       store,
		creds:       newCredentialStoreWithBackend(newMemorySecretBackend()),
		graphClient: newGraphClient(server.Client()),
		ewsClient:   newEWSClient(server.Client().Transport),
	}

	ctx := context.Background()
	acc, err := svc.ConnectExchangeEWS(ctx, EWSConnectInput{
		Label: "公司", Endpoint: server.URL + "/EWS/Exchange.asmx",
		Email: "me@corp.internal", Username: "me", Password: "pwd", AuthType: EWSAuthBasic,
	})
	if err != nil {
		t.Fatalf("接入失败：%v", err)
	}

	// 1. 首次本地自动保存
	localSaved, err := svc.SaveDraft(LocalDraft{
		AccountID: acc.ID,
		To:        "alice@corp.internal",
		Bcc:       "audit@corp.internal",
		Subject:   "周报草稿 v1",
		Body:      "第一版内容",
	})
	if err != nil || localSaved.ID == "" || localSaved.Bcc != "audit@corp.internal" {
		t.Fatalf("本地保存草稿失败：err=%v draft=%+v", err, localSaved)
	}

	// 2. 同步至服务器草稿箱（应新建 1 条）
	synced, err := svc.SyncDraftToServer(ctx, localSaved, "<p>第一版内容</p>")
	if err != nil || !synced.SyncedToServer || synced.RemoteID != "remote-draft-99" || createDraftCount != 1 {
		t.Fatalf("首次同步草稿异常：err=%v draft=%+v createCount=%d", err, synced, createDraftCount)
	}

	// 3. 再次编辑并同步（应原地更新，不再新建）
	synced.Subject = "周报草稿 v2"
	synced.Body = "第二版内容"
	synced2, err := svc.SyncDraftToServer(ctx, synced, "<p>第二版内容</p>")
	if err != nil || !synced2.SyncedToServer || createDraftCount != 1 || updateDraftCount != 1 {
		t.Fatalf("二次同步草稿应原地更新：err=%v create=%d update=%d", err, createDraftCount, updateDraftCount)
	}

	// 4. 正式发送后自动软删除服务器草稿并清理本地草稿
	if err := svc.SendMail(ctx, SendMailInput{
		AccountID: acc.ID,
		To:        []string{"alice@corp.internal"},
		Subject:   "周报正式版",
		Body:      "正文",
		DraftID:   synced2.ID,
	}); err != nil {
		t.Fatalf("发信失败：%v", err)
	}
	if deleteDraftCount != 1 {
		t.Fatalf("期望发信后自动软删除服务器草稿 1 次，实际 %d", deleteDraftCount)
	}
	remaining, _ := svc.ListDrafts()
	if len(remaining) != 0 {
		t.Fatalf("期望本地草稿已被清理，实际剩余 %d 条", len(remaining))
	}
}

func TestSearchLocalContactsFiltersProxyAndNoReplySenders(t *testing.T) {
	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	defer store.Close()

	accID := "acc-proxy-test"
	if err := store.UpsertAccount(Account{
		ID: accID, Label: "公司", Email: "me@corp.internal", Provider: ProviderExchangeEWS,
	}); err != nil {
		t.Fatalf("写入账号失败：%v", err)
	}
	if err := store.UpsertFolders([]Folder{
		{ID: "f-inbox", AccountID: accID, RemoteID: "inbox", DisplayName: "收件箱", FolderType: "inbox"},
	}); err != nil {
		t.Fatalf("写入目录失败：%v", err)
	}

	now := time.Now().UnixMilli()
	msgs := []MessageSummary{
		// 1. Figma 代发（no-reply + via Figma + 多动态展示名）
		{ID: "m1", AccountID: accID, FolderID: "f-inbox", RemoteID: "r1", SenderName: "张璐璐_垂直社区 via Figma", SenderEmail: "no-reply@email.figma.com", ReceivedAt: now},
		{ID: "m2", AccountID: accID, FolderID: "f-inbox", RemoteID: "r2", SenderName: "王阳_信息流 via Figma", SenderEmail: "no-reply@email.figma.com", ReceivedAt: now - 1},
		// 2. 企业内部无 noreply 字样，但固定邮箱地址 + 多个不同动态展示名的业务代发
		{ID: "m3", AccountID: accID, FolderID: "f-inbox", RemoteID: "r3", SenderName: "张璐璐", SenderEmail: "workflow@corp.internal", ReceivedAt: now - 2},
		{ID: "m4", AccountID: accID, FolderID: "f-inbox", RemoteID: "r4", SenderName: "王阳", SenderEmail: "workflow@corp.internal", ReceivedAt: now - 3},
		// 3. 单封带代发标识的通知邮箱
		{ID: "m5", AccountID: accID, FolderID: "f-inbox", RemoteID: "r5", SenderName: "李四 via 审批中心", SenderEmail: "oa@corp.internal", ReceivedAt: now - 4},
		// 4. 机器人 / 通知邮箱
		{ID: "m6", AccountID: accID, FolderID: "f-inbox", RemoteID: "r6", SenderName: "cibot", SenderEmail: "cibot@corp.internal", ReceivedAt: now - 5},
		{ID: "m7", AccountID: accID, FolderID: "f-inbox", RemoteID: "r7", SenderName: "alchemy_notify", SenderEmail: "alchemy_notify@corp.internal", ReceivedAt: now - 6},
		{ID: "m8", AccountID: accID, FolderID: "f-inbox", RemoteID: "r8", SenderName: "postmaster", SenderEmail: "postmaster@outlook.com", ReceivedAt: now - 7},
		// 5. 真实同事（包含仅空格差异的姓名与含 robert 的真实邮箱）
		{ID: "m9", AccountID: accID, FolderID: "f-inbox", RemoteID: "r9", SenderName: "张璐璐", SenderEmail: "lulu@corp.internal", ReceivedAt: now - 8},
		{ID: "m10", AccountID: accID, FolderID: "f-inbox", RemoteID: "r10", SenderName: "张 璐璐", SenderEmail: "lulu@corp.internal", ReceivedAt: now - 9},
		{ID: "m11", AccountID: accID, FolderID: "f-inbox", RemoteID: "r11", SenderName: "Robert Chen", SenderEmail: "robert@corp.internal", ReceivedAt: now - 10},
	}
	if err := store.UpsertMessageSummaries(msgs); err != nil {
		t.Fatalf("写入测试邮件失败：%v", err)
	}

	// 搜「张璐璐」只应返回真实同事 lulu@corp.internal，不能出现 Figma 或 workflow 代发邮箱
	hits, err := store.SearchLocalContacts(accID, "张璐璐", 20)
	if err != nil {
		t.Fatalf("查询联系人失败：%v", err)
	}
	if len(hits) != 1 || hits[0].Email != "lulu@corp.internal" {
		t.Fatalf("搜「张璐璐」应仅命中真实同事，实际结果：%+v", hits)
	}

	// 空查询应仅保留 2 位真实同事（lulu 与 robert），所有代发与机器人均已过滤
	allHits, err := store.SearchLocalContacts(accID, "", 20)
	if err != nil {
		t.Fatalf("空查询联系人失败：%v", err)
	}
	if len(allHits) != 2 {
		t.Fatalf("期望仅保留 2 位真实同事，实际返回 %d 条：%+v", len(allHits), allHits)
	}
	gotEmails := map[string]bool{}
	for _, h := range allHits {
		gotEmails[h.Email] = true
	}
	if !gotEmails["lulu@corp.internal"] || !gotEmails["robert@corp.internal"] {
		t.Fatalf("期望保留 lulu 与 robert，实际：%+v", allHits)
	}
}

func TestAutomatedHeaderDetectionAndZeroFalsePositive(t *testing.T) {
	// 1. 真实 Figma .eml 协议指纹
	if !detectAutomatedByHeaders(map[string]string{
		"return-path": "bounces+3302489-c8c5-alex=example.com@email.figma.com",
		"x-sg-eid":    "u001.HSJQ3Zp...",
		"reply-to":    "Figma <support+notifications@figma.com>",
	}) {
		t.Fatalf("应识别出 SendGrid / VERP / 通知 Reply-To 协议指纹")
	}
	// 2. 弱信号绝不误伤真人（例如高管秘书 Sender != From、真人自定义 Reply-To、普通 SRS0 转发）
	if detectAutomatedByHeaders(map[string]string{
		"sender":      "assistant@corp.internal",
		"from":        "ceo@corp.internal",
		"reply-to":    "ceo.personal@corp.internal",
		"return-path": "SRS0=abc=def=corp.internal=alice@forwarder.example.com",
	}) {
		t.Fatalf("普通真人转发或秘书代发不应被误判为机器自动邮件")
	}

	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	defer store.Close()

	accID := "acc-header-test"
	_ = store.UpsertAccount(Account{ID: accID, Label: "公司", Email: "me@corp.internal", Provider: ProviderExchangeEWS})
	_ = store.UpsertFolders([]Folder{{ID: "f-inbox", AccountID: accID, RemoteID: "inbox", DisplayName: "收件箱", FolderType: "inbox"}})

	now := time.Now().UnixMilli()
	_ = store.UpsertMessageSummaries([]MessageSummary{
		// 冷门自定义域名系统邮件（无 noreply、无 via，仅单封，后续 L2 标记 is_automated=1）
		{
			ID: "m-auto-only", AccountID: accID, FolderID: "f-inbox", RemoteID: "r1",
			SenderName: "审批中心", SenderEmail: "hello@custom-saas.example",
			To:         []EmailAddress{{Name: `张明_研发团队 "(Figma)"`, Email: "alex@example.com"}},
			ReceivedAt: now,
		},
		// 真人同事偶尔通过工具发了 1 封自动邮件，但也发过 1 封正常邮件（绝不能误伤）
		{ID: "m-human-auto", AccountID: accID, FolderID: "f-inbox", RemoteID: "r2", SenderName: "Alice", SenderEmail: "alice@corp.internal", ReceivedAt: now - 1},
		{ID: "m-human-normal", AccountID: accID, FolderID: "f-inbox", RemoteID: "r3", SenderName: "Alice", SenderEmail: "alice@corp.internal", ReceivedAt: now - 2},
	})
	_ = store.SetMessageAutomated("m-auto-only", true)
	_ = store.SetMessageAutomated("m-human-auto", true)

	hits, err := store.SearchLocalContacts(accID, "", 20)
	if err != nil {
		t.Fatalf("查询本地联系人失败：%v", err)
	}
	byEmail := map[string]ContactSuggestion{}
	for _, h := range hits {
		byEmail[h.Email] = h
	}
	if _, leaked := byEmail["hello@custom-saas.example"]; leaked {
		t.Fatalf("纯自动通知发件人应被过滤，实际结果：%+v", hits)
	}
	if _, ok := byEmail["alice@corp.internal"]; !ok {
		t.Fatalf("发过正常邮件的真人同事 alice 不应被误伤，实际结果：%+v", hits)
	}
	if cleaned, ok := byEmail["alex@example.com"]; !ok || cleaned.Name != "张明_研发团队" {
		t.Fatalf("期望清洗 To 中的 \"(Figma)\" 脏后缀，实际：%+v", cleaned)
	}
}

func TestAccountPauseSkipsSyncAggregationAndWrite(t *testing.T) {
	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	defer store.Close()

	svc := &MailService{
		store: store,
		creds: newCredentialStoreWithBackend(newMemorySecretBackend()),
	}

	_ = store.UpsertAccount(Account{
		ID: "acc-personal", Label: "私人 Outlook", Email: "me@outlook.com", Provider: ProviderExchangeGraph, ReadOnlyMode: false,
	})
	_ = store.UpsertAccount(Account{
		ID: "acc-work", Label: "公司 Exchange", Email: "me@corp.internal", Provider: ProviderExchangeEWS, ReadOnlyMode: false,
	})
	_ = store.UpsertFolders([]Folder{
		{ID: "f-p-inbox", AccountID: "acc-personal", RemoteID: "p-in", DisplayName: "收件箱", FolderType: "inbox"},
		{ID: "f-w-inbox", AccountID: "acc-work", RemoteID: "w-in", DisplayName: "收件箱", FolderType: "inbox"},
	})
	now := time.Now().UnixMilli()
	_ = store.UpsertMessageSummaries([]MessageSummary{
		{ID: "m-p1", AccountID: "acc-personal", FolderID: "f-p-inbox", RemoteID: "rp1", Subject: "个人账单", SenderName: "Outlook", SenderEmail: "bill@personal.test", ReceivedAt: now},
		{ID: "m-w1", AccountID: "acc-work", FolderID: "f-w-inbox", RemoteID: "rw1", Subject: "项目评审", SenderName: "同事甲", SenderEmail: "colleague@corp.internal", ReceivedAt: now - 1},
	})

	// 1. 暂停个人账号
	pausedAcc, err := svc.SetAccountPaused("acc-personal", true)
	if err != nil || !pausedAcc.Paused {
		t.Fatalf("暂停账号失败：err=%v acc=%+v", err, pausedAcc)
	}

	// 2. 聚合收件箱、本地全局搜索、全局联系人联想均应自动排除已暂停账号
	allInbox, err := store.ListMessages(MessageListQuery{AccountID: "all", View: "inbox"})
	if err != nil || len(allInbox) != 1 || allInbox[0].AccountID != "acc-work" {
		t.Fatalf("暂停后聚合收件箱应仅包含活跃账号邮件，实际：err=%v list=%+v", err, allInbox)
	}
	searchHits, err := store.SearchLocal("all", "账单", 20)
	if err != nil || len(searchHits) != 0 {
		t.Fatalf("暂停后全局搜索不应命中已暂停账号邮件，实际：%+v", searchHits)
	}
	contacts, err := store.SearchLocalContacts("all", "", 20)
	if err != nil || len(contacts) != 1 || contacts[0].Email != "colleague@corp.internal" {
		t.Fatalf("暂停后全局联系人联想应排除已暂停账号，实际：%+v", contacts)
	}

	// 3. 针对已暂停账号的同步与发信应被明确拦截
	if _, err := svc.SyncAccount(context.Background(), "acc-personal"); err == nil {
		t.Fatalf("已暂停账号不应允许执行同步")
	}
	if err := svc.SendMail(context.Background(), SendMailInput{
		AccountID: "acc-personal", To: []string{"test@example.com"}, Subject: "test", Body: "hi",
	}); err == nil {
		t.Fatalf("已暂停账号不应允许发信")
	}

	// 4. 恢复账号后数据无损立即回归聚合收件箱
	resumed, err := svc.SetAccountPaused("acc-personal", false)
	if err != nil || resumed.Paused {
		t.Fatalf("恢复账号失败：err=%v acc=%+v", err, resumed)
	}
	allInboxAfter, _ := store.ListMessages(MessageListQuery{AccountID: "all", View: "inbox"})
	if len(allInboxAfter) != 2 {
		t.Fatalf("恢复后应完整找回 2 封邮件，实际 %d", len(allInboxAfter))
	}
}

func TestWBXMLRoundTripAndExchangeEASReadOnlyFlow(t *testing.T) {
	// 1. WBXML 跨 Code Page 编解码往返校验
	sample := wbElem(cpProvision, "Provision",
		wbElem(cpSettings, "DeviceInformation",
			wbElem(cpSettings, "Set",
				wbText(cpSettings, "Model", "iPad14,3"),
				wbText(cpSettings, "OS", "iPadOS 18.4"),
			),
		),
		wbElem(cpProvision, "Policies",
			wbElem(cpProvision, "Policy",
				wbText(cpProvision, "PolicyType", "MS-EAS-Provisioning-WBXML"),
			),
		),
	)
	encoded, err := wbxmlEncode(sample)
	if err != nil {
		t.Fatalf("WBXML 编码失败：%v", err)
	}
	decoded, err := wbxmlDecode(encoded)
	if err != nil {
		t.Fatalf("WBXML 解码失败：%v", err)
	}
	if decoded.Tag != "Provision" || decoded.child("DeviceInformation").child("Set").childText("Model") != "iPad14,3" {
		t.Fatalf("WBXML 往返还原不一致：\n%s", formatWBTree(decoded, 0))
	}

	// 2. 端到端模拟 Exchange 2016 ActiveSync (iPad 设备握手 -> L0 目录 -> L1 元数据 -> L2 正文 -> L3 附件)
	var seenUserAgent, seenDeviceType, seenDeviceID string
	provisionStep := 0

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodOptions {
			seenUserAgent = r.Header.Get("User-Agent")
			w.Header().Set("MS-ASProtocolVersions", "12.1,14.0,14.1,16.0,16.1")
			w.Header().Set("MS-ASProtocolCommands", "Sync,FolderSync,Provision,ItemOperations,Search")
			w.WriteHeader(http.StatusOK)
			return
		}

		cmd := r.URL.Query().Get("Cmd")
		seenDeviceType = r.URL.Query().Get("DeviceType")
		seenDeviceID = r.URL.Query().Get("DeviceId")
		rawReq, _ := io.ReadAll(r.Body)
		reqTree, _ := wbxmlDecode(rawReq)

		writeWB := func(node *wbNode) {
			b, _ := wbxmlEncode(node)
			w.Header().Set("Content-Type", "application/vnd.ms-sync.wbxml")
			_, _ = w.Write(b)
		}

		switch cmd {
		case "Provision":
			provisionStep++
			if provisionStep == 1 {
				writeWB(wbElem(cpProvision, "Provision",
					wbText(cpProvision, "Status", "1"),
					wbElem(cpProvision, "Policies",
						wbElem(cpProvision, "Policy",
							wbText(cpProvision, "PolicyType", "MS-EAS-Provisioning-WBXML"),
							wbText(cpProvision, "Status", "1"),
							wbText(cpProvision, "PolicyKey", "TEMP-KEY-123"),
						),
					),
				))
				return
			}
			writeWB(wbElem(cpProvision, "Provision",
				wbText(cpProvision, "Status", "1"),
				wbElem(cpProvision, "Policies",
					wbElem(cpProvision, "Policy",
						wbText(cpProvision, "PolicyType", "MS-EAS-Provisioning-WBXML"),
						wbText(cpProvision, "Status", "1"),
						wbText(cpProvision, "PolicyKey", "FINAL-KEY-999"),
					),
				),
			))
		case "FolderSync":
			writeWB(wbElem(cpFolderHierarchy, "FolderSync",
				wbText(cpFolderHierarchy, "Status", "1"),
				wbText(cpFolderHierarchy, "SyncKey", "fs-1"),
				wbElem(cpFolderHierarchy, "Changes",
					wbElem(cpFolderHierarchy, "Add",
						wbText(cpFolderHierarchy, "ServerId", "5"),
						wbText(cpFolderHierarchy, "ParentId", "0"),
						wbText(cpFolderHierarchy, "DisplayName", "收件箱"),
						wbText(cpFolderHierarchy, "Type", "2"),
					),
					wbElem(cpFolderHierarchy, "Add",
						wbText(cpFolderHierarchy, "ServerId", "5-sub"),
						wbText(cpFolderHierarchy, "ParentId", "5"),
						wbText(cpFolderHierarchy, "DisplayName", "周报"),
						wbText(cpFolderHierarchy, "Type", "12"),
					),
					wbElem(cpFolderHierarchy, "Add",
						wbText(cpFolderHierarchy, "ServerId", "cal-1"),
						wbText(cpFolderHierarchy, "ParentId", "0"),
						wbText(cpFolderHierarchy, "DisplayName", "日历"),
						wbText(cpFolderHierarchy, "Type", "8"),
					),
				),
			))
		case "Sync":
			col := reqTree.child("Collections").child("Collection")
			sk := col.childText("SyncKey")
			colID := col.childText("CollectionId")
			if sk == "0" {
				writeWB(wbElem(cpAirSync, "Sync",
					wbElem(cpAirSync, "Collections",
						wbElem(cpAirSync, "Collection",
							wbText(cpAirSync, "SyncKey", "sync-key-1"),
							wbText(cpAirSync, "CollectionId", colID),
							wbText(cpAirSync, "Status", "1"),
						),
					),
				))
				return
			}
			writeWB(wbElem(cpAirSync, "Sync",
				wbElem(cpAirSync, "Collections",
					wbElem(cpAirSync, "Collection",
						wbText(cpAirSync, "SyncKey", "sync-key-2"),
						wbText(cpAirSync, "CollectionId", colID),
						wbText(cpAirSync, "Status", "1"),
						wbElem(cpAirSync, "Commands",
							wbElem(cpAirSync, "Add",
								wbText(cpAirSync, "ServerId", colID+":1001"),
								wbElem(cpAirSync, "ApplicationData",
									wbText(cpEmail, "Subject", "免 VPN ActiveSync 验证邮件"),
									wbText(cpEmail, "From", `"张三" <zhangsan@example.com>`),
									wbText(cpEmail, "To", `"张明" <alex@example.com>`),
									wbText(cpEmail, "DateReceived", "2026-12-13T10:30:00.000Z"),
									wbText(cpEmail, "Read", "0"),
									wbElem(cpAirSyncBase, "Body",
										wbText(cpAirSyncBase, "Type", "1"),
										wbText(cpAirSyncBase, "Data", "这是 200 字截断摘要预览"),
									),
									wbElem(cpAirSyncBase, "Attachments",
										wbElem(cpAirSyncBase, "Attachment",
											wbText(cpAirSyncBase, "DisplayName", "spec.pdf"),
											wbText(cpAirSyncBase, "FileReference", "5:1001:0"),
											wbText(cpAirSyncBase, "EstimatedDataSize", "12"),
										),
									),
								),
							),
						),
					),
				),
			))
		case "ItemOperations":
			fetch := reqTree.child("Fetch")
			if ref := fetch.childText("FileReference"); ref != "" {
				writeWB(wbElem(cpItemOperations, "ItemOperations",
					wbText(cpItemOperations, "Status", "1"),
					wbElem(cpItemOperations, "Response",
						wbElem(cpItemOperations, "Fetch",
							wbText(cpItemOperations, "Status", "1"),
							wbElem(cpItemOperations, "Properties",
								wbText(cpItemOperations, "Data", base64.StdEncoding.EncodeToString([]byte("PDF-OK-BYTES"))),
							),
						),
					),
				))
				return
			}
			writeWB(wbElem(cpItemOperations, "ItemOperations",
				wbText(cpItemOperations, "Status", "1"),
				wbElem(cpItemOperations, "Response",
					wbElem(cpItemOperations, "Fetch",
						wbText(cpItemOperations, "Status", "1"),
						wbElem(cpItemOperations, "Properties",
							wbElem(cpAirSyncBase, "Body",
								wbText(cpAirSyncBase, "Type", "2"),
								wbText(cpAirSyncBase, "Data", "<p>完整的免 VPN HTML 正文</p>"),
							),
							wbElem(cpAirSyncBase, "Attachments",
								wbElem(cpAirSyncBase, "Attachment",
									wbText(cpAirSyncBase, "DisplayName", "spec.pdf"),
									wbText(cpAirSyncBase, "FileReference", "5:1001:0"),
									wbText(cpAirSyncBase, "EstimatedDataSize", "12"),
									wbText(cpAirSyncBase, "ContentType", "application/pdf"),
								),
							),
						),
					),
				),
			))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	defer store.Close()

	svc := &MailService{
		store:       store,
		creds:       newCredentialStoreWithBackend(newMemorySecretBackend()),
		graphClient: newGraphClient(server.Client()),
		ewsClient:   newEWSClient(server.Client().Transport),
		easClient:   newEASClient(server.Client()),
	}

	ctx := context.Background()
	acc, err := svc.ConnectExchangeEAS(ctx, EASConnectInput{
		Label:    "公司 Exchange 免 VPN",
		Endpoint: server.URL,
		Email:    "alex@example.com",
		Username: "alex@example.com",
		Password: "secret",
	})
	if err != nil {
		t.Fatalf("EAS 接入失败：%v", err)
	}
	if !acc.ReadOnlyMode || acc.Provider != ProviderExchangeEAS {
		t.Fatalf("EAS 第一阶段应默认开启只读保护：%+v", acc)
	}
	if !strings.Contains(seenUserAgent, "Apple-iPad") || seenDeviceType != "iPad" || !strings.HasPrefix(seenDeviceID, "APPL") {
		t.Fatalf("期望模拟 iPadOS 客户端，实际 UA=%q DeviceType=%q DeviceID=%q", seenUserAgent, seenDeviceType, seenDeviceID)
	}

	// 验证 L0 多级目录（已过滤日历）且 EAS 收件箱与子目录未读数已自动基于元数据统计
	folders, _ := svc.ListFolders(acc.ID)
	if len(folders) != 2 {
		t.Fatalf("期望保留 2 个邮件目录（收件箱+子目录周报），实际 %+v", folders)
	}
	for _, f := range folders {
		if f.UnreadCount != 1 {
			t.Fatalf("期望 EAS 目录「%s」未读数自动统计为 1，实际 %d", f.DisplayName, f.UnreadCount)
		}
	}

	// 验证 L1 元数据已拉取但正文尚未拉取
	msgs, _ := svc.ListMessages(MessageListQuery{AccountID: acc.ID, View: "inbox"})
	if len(msgs) != 1 || msgs[0].Subject != "免 VPN ActiveSync 验证邮件" || msgs[0].BodyCached {
		t.Fatalf("L1 元数据状态异常：%+v", msgs)
	}

	// 验证 L2 按需拉取正文与 L3 按需下载附件
	detail, err := svc.GetMessageDetail(ctx, msgs[0].ID)
	if err != nil || !strings.Contains(detail.BodyHTML, "完整的免 VPN HTML 正文") || len(detail.Attachments) != 1 {
		t.Fatalf("L2 按需拉取正文异常：err=%v detail=%+v", err, detail)
	}
	att, err := svc.DownloadAttachment(ctx, detail.Attachments[0].ID)
	if err != nil || !att.Downloaded {
		t.Fatalf("L3 按需下载附件失败：err=%v att=%+v", err, att)
	}
	content, _ := os.ReadFile(att.LocalPath)
	if string(content) != "PDF-OK-BYTES" {
		t.Fatalf("附件内容不匹配：%q", string(content))
	}
}

func TestEASFirstConnectEOFTurnsIntoFriendlyActivationHint(t *testing.T) {
	// 模拟企业网关：OPTIONS 认证通过，随后在未确认激活邮件前直接断开 Provision 连接（EOF）
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodOptions {
			w.Header().Set("MS-ASProtocolVersions", "14.1")
			w.WriteHeader(http.StatusOK)
			return
		}
		// 模拟网关直接断开连接产生 EOF
		if hj, ok := w.(http.Hijacker); ok {
			conn, _, err := hj.Hijack()
			if err == nil {
				_ = conn.Close()
				return
			}
		}
		w.WriteHeader(http.StatusForbidden)
	}))
	defer server.Close()

	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	defer store.Close()

	svc := &MailService{
		store:       store,
		creds:       newCredentialStoreWithBackend(newMemorySecretBackend()),
		graphClient: newGraphClient(server.Client()),
		ewsClient:   newEWSClient(server.Client().Transport),
		easClient:   newEASClient(server.Client()),
	}

	acc, err := svc.ConnectExchangeEAS(context.Background(), EASConnectInput{
		Label:    "公司 Exchange 免 VPN",
		Endpoint: server.URL,
		Email:    "alex@example.com",
		Username: "alex@example.com",
		Password: "secret",
	})
	if err != nil {
		t.Fatalf("首次隔离断连(EOF)应优雅保存账号与固定 DeviceId 而不应报底层错误：%v", err)
	}
	if !strings.Contains(acc.LastSyncError, "移动设备激活邮件") || strings.Contains(acc.LastSyncError, "EOF") {
		t.Fatalf("期望返回友好中文激活引导而非裸 EOF，实际：%q", acc.LastSyncError)
	}
	secret, sErr := svc.creds.LoadAccountSecret(acc.ID)
	if sErr != nil || !strings.HasPrefix(secret.DeviceID, "APPL") {
		t.Fatalf("期望持久化固定 iPad DeviceId 以便确认邮件后直接同步，实际：%+v", secret)
	}
}

func TestMailServiceExchangeEASWriteAndGALFlow(t *testing.T) {
	var seenSendMIME, seenReplyItem, seenForwardItem string
	var seenReadVal, seenFlagStatus string
	var seenMoves []string
	var createdFolderName, renamedFolderName, deletedFolderNewParent string
	var seenGALQuery string

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
		case "SendMail":
			if mimeNode := reqTree.child("Mime"); mimeNode != nil {
				seenSendMIME = string(mimeNode.Opaque)
			}
			// 模拟企业反代网关在 SendMail 空响应体上错标 Content-Encoding: gzip，回归验证不会报 gzip: invalid header
			w.Header().Set("Content-Encoding", "gzip")
			w.WriteHeader(http.StatusOK)
		case "SmartReply":
			if src := reqTree.child("Source"); src != nil {
				seenReplyItem = src.childText("FolderId") + "/" + src.childText("ItemId")
			}
			w.WriteHeader(http.StatusOK)
		case "SmartForward":
			if src := reqTree.child("Source"); src != nil {
				seenForwardItem = src.childText("FolderId") + "/" + src.childText("ItemId")
			}
			w.WriteHeader(http.StatusOK)
		case "MoveItems":
			var responses []*wbNode
			for _, mv := range reqTree.children("Move") {
				srcMsg := mv.childText("SrcMsgId")
				srcFld := mv.childText("SrcFldId")
				dstFld := mv.childText("DstFldId")
				seenMoves = append(seenMoves, srcFld+":"+srcMsg+"->"+dstFld)
				responses = append(responses, wbElem(cpMove, "Response",
					wbText(cpMove, "SrcMsgId", srcMsg),
					wbText(cpMove, "Status", "3"),
					wbText(cpMove, "DstMsgId", dstFld+":moved-"+srcMsg),
				))
			}
			writeWB(wbElem(cpMove, "MoveItems", responses...))
		case "Sync":
			col := reqTree.child("Collections").child("Collection")
			sk := col.childText("SyncKey")
			colID := col.childText("CollectionId")
			if sk == "0" {
				writeWB(wbElem(cpAirSync, "Sync",
					wbElem(cpAirSync, "Collections",
						wbElem(cpAirSync, "Collection",
							wbText(cpAirSync, "SyncKey", "sk-1"),
							wbText(cpAirSync, "CollectionId", colID),
							wbText(cpAirSync, "Status", "1"),
						),
					),
				))
				return
			}
			if cmds := col.child("Commands"); cmds != nil {
				if sk == "" || sk == "0" {
					http.Error(w, "invalid SyncKey for Sync Change", http.StatusBadRequest)
					return
				}
				if ch := cmds.child("Change"); ch != nil {
					if appData := ch.child("ApplicationData"); appData != nil {
						if rv := appData.childText("Read"); rv != "" {
							seenReadVal = rv
						}
						if fl := appData.child("Flag"); fl != nil {
							seenFlagStatus = fl.childText("FlagStatus")
						}
					}
				}
			}
			writeWB(wbElem(cpAirSync, "Sync",
				wbElem(cpAirSync, "Collections",
					wbElem(cpAirSync, "Collection",
						wbText(cpAirSync, "SyncKey", "sk-2"),
						wbText(cpAirSync, "CollectionId", colID),
						wbText(cpAirSync, "Status", "1"),
					),
				),
			))
		case "FolderSync":
			writeWB(wbElem(cpFolderHierarchy, "FolderSync",
				wbText(cpFolderHierarchy, "Status", "1"),
				wbText(cpFolderHierarchy, "SyncKey", "fsk-1"),
			))
		case "FolderCreate":
			createdFolderName = reqTree.childText("DisplayName")
			writeWB(wbElem(cpFolderHierarchy, "FolderCreate",
				wbText(cpFolderHierarchy, "Status", "1"),
				wbText(cpFolderHierarchy, "SyncKey", "fsk-2"),
				wbText(cpFolderHierarchy, "ServerId", "custom-99"),
			))
		case "FolderUpdate":
			parentID := reqTree.childText("ParentId")
			if parentID == "4" {
				deletedFolderNewParent = parentID
			} else {
				renamedFolderName = reqTree.childText("DisplayName")
			}
			writeWB(wbElem(cpFolderHierarchy, "FolderUpdate",
				wbText(cpFolderHierarchy, "Status", "1"),
				wbText(cpFolderHierarchy, "SyncKey", "fsk-3"),
			))
		case "Search":
			st := reqTree.child("Store")
			if st != nil && st.childText("Name") == "GAL" {
				seenGALQuery = st.childText("Query")
				writeWB(wbElem(cpSearch, "Search",
					wbText(cpSearch, "Status", "1"),
					wbElem(cpSearch, "Response",
						wbElem(cpSearch, "Store",
							wbText(cpSearch, "Status", "1"),
							wbElem(cpSearch, "Result",
								wbElem(cpSearch, "Properties",
									wbText(cpGAL, "DisplayName", "李四"),
									wbText(cpGAL, "EmailAddress", "lisi@example.com"),
								),
							),
						),
					),
				))
				return
			}
			http.NotFound(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	defer store.Close()

	creds := newCredentialStoreWithBackend(newMemorySecretBackend())
	acc := Account{
		ID:             "acc-eas-write",
		Label:          "公司 EAS",
		Email:          "alex@example.com",
		DisplayName:    "张明",
		Provider:       ProviderExchangeEAS,
		Endpoint:       server.URL,
		AuthMode:       "eas-basic",
		Username:       "alex@example.com",
		SyncWindowDays: 30,
		MaxBodyCacheMB: 100,
		ReadOnlyMode:   false,
	}
	_ = store.UpsertAccount(acc)
	_ = creds.SaveAccountSecret(acc.ID, AccountSecret{
		AuthMode:        "eas-basic",
		Username:        "alex@example.com",
		Password:        "secret",
		DeviceID:        "APPLTESTDEVICE123456789012",
		ProtocolVersion: "14.1",
		PolicyKey:       "FINAL-KEY-999",
	})

	inbox := Folder{ID: folderLocalID(acc.ID, "5"), AccountID: acc.ID, RemoteID: "5", DisplayName: "收件箱", FolderType: "inbox"}
	deleted := Folder{ID: folderLocalID(acc.ID, "4"), AccountID: acc.ID, RemoteID: "4", DisplayName: "已删除邮件", FolderType: "deleted"}
	archive := Folder{ID: folderLocalID(acc.ID, "8"), AccountID: acc.ID, RemoteID: "8", DisplayName: "归档", FolderType: "custom"}
	_ = store.UpsertFolders([]Folder{inbox, deleted, archive})
	_ = store.UpdateFolderEASSyncKey(inbox.ID, "5", "sk-ready-0")

	msg := MessageSummary{
		ID:          messageLocalID(acc.ID, "5:100"),
		AccountID:   acc.ID,
		FolderID:    inbox.ID,
		RemoteID:    "5:100",
		Subject:     "周会纪要",
		SenderName:  "张三",
		SenderEmail: "zhangsan@example.com",
		ReceivedAt:  time.Now().UnixMilli(),
		IsRead:      false,
	}
	_ = store.UpsertMessageSummaries([]MessageSummary{msg})

	svc := &MailService{
		store:       store,
		creds:       creds,
		graphClient: newGraphClient(server.Client()),
		ewsClient:   newEWSClient(server.Client().Transport),
		easClient:   newEASClient(server.Client()),
	}
	ctx := context.Background()

	// 1. 发信（含 HTML + 内联图 + 中文文件名附件）
	tmpDir := t.TempDir()
	attPath := filepath.Join(tmpDir, "项目计划.txt")
	imgPath := filepath.Join(tmpDir, "shot.png")
	_ = os.WriteFile(attPath, []byte("hello attachment"), 0o600)
	_ = os.WriteFile(imgPath, []byte("PNGDATA"), 0o600)

	if err := svc.SendMail(ctx, SendMailInput{
		AccountID:       acc.ID,
		To:              []string{"lisi@example.com"},
		Subject:         "测试免 VPN 发信",
		Body:            "纯文本",
		BodyHTML:        "<p>你好 <img src=\"cid:img1\"></p>",
		AttachmentPaths: []string{attPath},
		InlineAttachments: []InlineAttachmentInput{
			{ContentID: "img1", Path: imgPath, Name: "shot.png", ContentType: "image/png"},
		},
	}); err != nil {
		t.Fatalf("EAS SendMail 失败：%v", err)
	}
	if !strings.Contains(seenSendMIME, "multipart/mixed") || !strings.Contains(seenSendMIME, "multipart/related") || !strings.Contains(seenSendMIME, "Content-ID: <img1>") {
		t.Fatalf("EAS SendMail MIME 结构异常：%s", seenSendMIME)
	}

	// 2. 回复与转发
	if err := svc.ReplyMail(ctx, ReplyMailInput{AccountID: acc.ID, MessageID: msg.ID, Body: "收到"}); err != nil {
		t.Fatalf("EAS ReplyMail 失败：%v", err)
	}
	if seenReplyItem != "5/5:100" {
		t.Fatalf("SmartReply Source 异常：%q", seenReplyItem)
	}
	if err := svc.ForwardMail(ctx, ForwardMailInput{AccountID: acc.ID, MessageID: msg.ID, To: []string{"lisi@example.com"}, Body: "请查收"}); err != nil {
		t.Fatalf("EAS ForwardMail 失败：%v", err)
	}
	if seenForwardItem != "5/5:100" {
		t.Fatalf("SmartForward Source 异常：%q", seenForwardItem)
	}

	// 3. 已读与星标回写
	if err := svc.SetMessageRead(ctx, msg.ID, true); err != nil || seenReadVal != "1" {
		t.Fatalf("EAS SetMessageRead 失败：err=%v read=%q", err, seenReadVal)
	}
	if starred, err := svc.ToggleLocalStar(ctx, msg.ID); err != nil || !starred || seenFlagStatus != "2" {
		t.Fatalf("EAS ToggleLocalStar 失败：err=%v starred=%v flag=%q", err, starred, seenFlagStatus)
	}

	// 4. 移动与安全软删除（移入 deleted=4）
	movedCount, err := svc.MoveMessages(ctx, MoveMessagesInput{MessageIDs: []string{msg.ID}, TargetFolderID: archive.ID})
	if err != nil || movedCount != 1 {
		t.Fatalf("EAS MoveMessages 失败：err=%v count=%d", err, movedCount)
	}
	if err := svc.DeleteMessage(ctx, msg.ID); err != nil {
		t.Fatalf("EAS 软删除失败：%v", err)
	}
	if len(seenMoves) != 2 || !strings.HasSuffix(seenMoves[1], "->4") {
		t.Fatalf("期望软删除通过 MoveItems 移入已删除目录 4，实际：%v", seenMoves)
	}

	// 5. 自定义文件夹创建、重命名与安全软删除
	created, err := svc.CreateFolder(ctx, CreateFolderInput{AccountID: acc.ID, ParentFolderID: inbox.ID, DisplayName: "外网项目"})
	if err != nil || createdFolderName != "外网项目" || created.RemoteID != "custom-99" {
		t.Fatalf("EAS CreateFolder 失败：err=%v folder=%+v", err, created)
	}
	if _, err := svc.RenameFolder(ctx, RenameFolderInput{AccountID: acc.ID, FolderID: created.ID, DisplayName: "外网项目-归档"}); err != nil || renamedFolderName != "外网项目-归档" {
		t.Fatalf("EAS RenameFolder 失败：err=%v renamed=%q", err, renamedFolderName)
	}
	if err := svc.DeleteFolder(ctx, DeleteFolderInput{AccountID: acc.ID, FolderID: created.ID}); err != nil || deletedFolderNewParent != "4" {
		t.Fatalf("EAS DeleteFolder 软删除失败：err=%v parent=%q", err, deletedFolderNewParent)
	}

	// 6. 公司 GAL 通讯录联想
	suggestions, err := svc.SuggestContacts(ctx, acc.ID, "li")
	if err != nil || seenGALQuery != "li" {
		t.Fatalf("EAS GAL 联想失败：err=%v query=%q", err, seenGALQuery)
	}
	foundGAL := false
	for _, s := range suggestions {
		if s.Email == "lisi@example.com" && s.Source == "directory" {
			foundGAL = true
		}
	}
	if !foundGAL {
		t.Fatalf("期望返回公司 GAL 联系人李四，实际：%+v", suggestions)
	}
}

func TestDualTransportEWSAutoFallbackToEASAndDedup(t *testing.T) {
	// 构造真实一致的 16 字节 Conversation GUID（与实测 Exchange 2016 EWS Base64 末尾 16 字节 == EAS Opaque 完全一致）
	sharedGUIDBytes := []byte{0x11, 0xf7, 0xa9, 0xf0, 0x69, 0x11, 0x0d, 0x40, 0x85, 0x18, 0x97, 0x75, 0xd9, 0x2e, 0xb9, 0xf2}
	ewsConvBytes := append([]byte{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08}, sharedGUIDBytes...)
	ewsConvB64 := base64.StdEncoding.EncodeToString(ewsConvBytes)

	// 1. 内网 EWS 模拟服务器
	ewsServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body := string(raw)
		w.Header().Set("Content-Type", "text/xml; charset=utf-8")
		switch {
		case strings.Contains(body, "<m:GetFolder"):
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="utf-8"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types"><s:Body><m:GetFolderResponse><m:ResponseMessages><m:GetFolderResponseMessage ResponseClass="Success"><m:Folders><t:Folder><t:FolderId Id="ews-inbox" ChangeKey="ck1"/><t:DisplayName>收件箱</t:DisplayName><t:UnreadCount>1</t:UnreadCount><t:TotalCount>1</t:TotalCount></t:Folder></m:Folders></m:GetFolderResponseMessage></m:ResponseMessages></m:GetFolderResponse></s:Body></s:Envelope>`))
		case strings.Contains(body, "<m:FindFolder"):
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="utf-8"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types"><s:Body><m:FindFolderResponse><m:ResponseMessages><m:FindFolderResponseMessage ResponseClass="Success"><m:RootFolder IncludesLastItemInRange="true"><t:Folders><t:Folder><t:FolderId Id="ews-inbox" ChangeKey="ck1"/><t:ParentFolderId Id="msgfolderroot"/><t:FolderClass>IPF.Note</t:FolderClass><t:DisplayName>收件箱</t:DisplayName><t:UnreadCount>1</t:UnreadCount><t:TotalCount>1</t:TotalCount></t:Folder><t:Folder><t:FolderId Id="ews-sub-weekly" ChangeKey="ck2"/><t:ParentFolderId Id="ews-inbox"/><t:FolderClass>IPF.Note</t:FolderClass><t:DisplayName>周报</t:DisplayName><t:UnreadCount>0</t:UnreadCount><t:TotalCount>0</t:TotalCount></t:Folder></t:Folders></m:RootFolder></m:FindFolderResponseMessage></m:ResponseMessages></m:FindFolderResponse></s:Body></s:Envelope>`))
		case strings.Contains(body, "<m:FindItem"):
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="utf-8"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types"><s:Body><m:FindItemResponse><m:ResponseMessages><m:FindItemResponseMessage ResponseClass="Success"><m:RootFolder IncludesLastItemInRange="true"><t:Items><t:Message><t:ItemId Id="ews-msg-1" ChangeKey="m1"/><t:Subject>Q4 架构评审</t:Subject><t:DateTimeReceived>2026-12-13T08:00:00Z</t:DateTimeReceived><t:HasAttachments>false</t:HasAttachments><t:ConversationId Id="` + ewsConvB64 + `"/><t:IsRead>false</t:IsRead><t:From><t:Mailbox><t:Name>张三</t:Name><t:EmailAddress>zhangsan@example.com</t:EmailAddress></t:Mailbox></t:From></t:Message></t:Items></m:RootFolder></m:FindItemResponseMessage></m:ResponseMessages></m:FindItemResponse></s:Body></s:Envelope>`))
		case strings.Contains(body, "<m:GetItem"):
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="utf-8"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types"><s:Body><m:GetItemResponse><m:ResponseMessages><m:GetItemResponseMessage ResponseClass="Success"><m:Items><t:Message><t:ItemId Id="ews-msg-1" ChangeKey="m1"/><t:Body BodyType="HTML">&lt;p&gt;内网拉取的完整正文&lt;/p&gt;</t:Body></t:Message></m:Items></m:GetItemResponseMessage></m:ResponseMessages></m:GetItemResponse></s:Body></s:Envelope>`))
		default:
			http.NotFound(w, r)
		}
	}))

	// 2. 外网免 VPN ActiveSync 模拟服务器
	easSendCount := 0
	easProvisionStep := 0
	easServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
		case "Provision":
			easProvisionStep++
			pk := "TEMP-PK"
			if easProvisionStep >= 2 {
				pk = "FINAL-PK"
			}
			writeWB(wbElem(cpProvision, "Provision",
				wbText(cpProvision, "Status", "1"),
				wbElem(cpProvision, "Policies",
					wbElem(cpProvision, "Policy",
						wbText(cpProvision, "PolicyType", "MS-EAS-Provisioning-WBXML"),
						wbText(cpProvision, "Status", "1"),
						wbText(cpProvision, "PolicyKey", pk),
					),
				),
			))
		case "FolderSync":
			writeWB(wbElem(cpFolderHierarchy, "FolderSync",
				wbText(cpFolderHierarchy, "Status", "1"),
				wbText(cpFolderHierarchy, "SyncKey", "fs-1"),
				wbElem(cpFolderHierarchy, "Changes",
					wbElem(cpFolderHierarchy, "Add",
						wbText(cpFolderHierarchy, "ServerId", "5"),
						wbText(cpFolderHierarchy, "ParentId", "0"),
						wbText(cpFolderHierarchy, "DisplayName", "收件箱"),
						wbText(cpFolderHierarchy, "Type", "2"),
					),
					wbElem(cpFolderHierarchy, "Add",
						wbText(cpFolderHierarchy, "ServerId", "5-sub"),
						wbText(cpFolderHierarchy, "ParentId", "5"),
						wbText(cpFolderHierarchy, "DisplayName", "周报"),
						wbText(cpFolderHierarchy, "Type", "12"),
					),
				),
			))
		case "Sync":
			col := reqTree.child("Collections").child("Collection")
			colID := col.childText("CollectionId")
			if col.childText("SyncKey") == "0" {
				writeWB(wbElem(cpAirSync, "Sync",
					wbElem(cpAirSync, "Collections",
						wbElem(cpAirSync, "Collection",
							wbText(cpAirSync, "SyncKey", "sk-1"),
							wbText(cpAirSync, "CollectionId", colID),
							wbText(cpAirSync, "Status", "1"),
						),
					),
				))
				return
			}
			var adds []*wbNode
			if colID == "5" {
				// 第 1 封：与 EWS 完全相同的邮件（毫秒差 692ms + 相同 16 字节 ConversationId）
				adds = append(adds, wbElem(cpAirSync, "Add",
					wbText(cpAirSync, "ServerId", "5:1001"),
					wbElem(cpAirSync, "ApplicationData",
						wbText(cpEmail, "Subject", "Q4 架构评审"),
						wbText(cpEmail, "From", `"张三" <zhangsan@example.com>`),
						wbText(cpEmail, "DateReceived", "2026-12-13T08:00:00.692Z"),
						wbText(cpEmail, "Read", "0"),
						wbOpaqueNode(cpEmail2, "ConversationId", sharedGUIDBytes),
					),
				))
				// 第 2 封：离开内网后新收到的外网邮件
				adds = append(adds, wbElem(cpAirSync, "Add",
					wbText(cpAirSync, "ServerId", "5:1002"),
					wbElem(cpAirSync, "ApplicationData",
						wbText(cpEmail, "Subject", "下班后紧急通知"),
						wbText(cpEmail, "From", `"李四" <lisi@example.com>`),
						wbText(cpEmail, "DateReceived", "2026-12-13T11:30:00.100Z"),
						wbText(cpEmail, "Read", "0"),
					),
				))
			}
			writeWB(wbElem(cpAirSync, "Sync",
				wbElem(cpAirSync, "Collections",
					wbElem(cpAirSync, "Collection",
						wbText(cpAirSync, "SyncKey", "sk-2"),
						wbText(cpAirSync, "CollectionId", colID),
						wbText(cpAirSync, "Status", "1"),
						wbElem(cpAirSync, "Commands", adds...),
					),
				),
			))
		case "SendMail":
			easSendCount++
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer easServer.Close()

	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	defer store.Close()

	svc := &MailService{
		store:       store,
		creds:       newCredentialStoreWithBackend(newMemorySecretBackend()),
		graphClient: newGraphClient(ewsServer.Client()),
		ewsClient:   newEWSClient(ewsServer.Client().Transport),
		easClient:   newEASClient(easServer.Client()),
	}
	ctx := context.Background()

	// Step 1：在内网接入 EWS 并拉取 1 封邮件且缓存其 L2 正文
	acc, err := svc.ConnectExchangeEWS(ctx, EWSConnectInput{
		Label:    "公司 Exchange",
		Endpoint: ewsServer.URL + "/EWS/Exchange.asmx",
		Email:    "alex@example.com",
		Username: "alex@example.com",
		Password: "secret",
		AuthType: EWSAuthBasic,
	})
	if err != nil {
		t.Fatalf("EWS 接入失败：%v", err)
	}
	_, _ = svc.UpdateAccountProfile(UpdateAccountProfileInput{AccountID: acc.ID, Label: acc.Label, DisplayName: "张明", ReadOnlyMode: false})

	msgsBefore, _ := svc.ListMessages(MessageListQuery{AccountID: acc.ID, View: "inbox"})
	if len(msgsBefore) != 1 {
		t.Fatalf("期望内网同步到 1 封邮件，实际 %d", len(msgsBefore))
	}
	if _, err := svc.GetMessageDetail(ctx, msgsBefore[0].ID); err != nil {
		t.Fatalf("内网拉取正文失败：%v", err)
	}

	// Step 2：绑定免 VPN ActiveSync 备用通道
	accWithEAS, err := svc.ConfigureAccountEASFallback(ctx, ConfigureEASFallbackInput{
		AccountID:   acc.ID,
		EASEndpoint: easServer.URL,
	})
	if err != nil || accWithEAS.EASFallbackEndpoint == "" {
		t.Fatalf("绑定 EAS 备用通道失败：err=%v acc=%+v", err, accWithEAS)
	}

	// Step 3：关闭内网 EWS 服务器，模拟离开公司内网无 VPN 环境
	ewsServer.Close()

	// Step 4：直接点击同步 -> 自动熔断切换至 EAS，且与原有目录/邮件 0 重复合并
	syncRes, err := svc.SyncAccount(ctx, acc.ID)
	if err != nil {
		t.Fatalf("外网自动切 EAS 同步失败：%v", err)
	}
	if !strings.Contains(syncRes.Message, "EAS") {
		t.Fatalf("期望同步结果提示通过 EAS 免 VPN 通道完成，实际：%q", syncRes.Message)
	}

	foldersAfter, _ := svc.ListFolders(acc.ID)
	if len(foldersAfter) != 2 {
		t.Fatalf("期望双通道目录完美去重合一为 2 个，实际 %d 个：%+v", len(foldersAfter), foldersAfter)
	}

	msgsAfter, _ := svc.ListMessages(MessageListQuery{AccountID: acc.ID, View: "inbox"})
	if len(msgsAfter) != 2 {
		t.Fatalf("期望老邮件 0 重复 + 新收 1 封外网邮件共 2 封，实际 %d 封：%+v", len(msgsAfter), msgsAfter)
	}
	var oldMerged MessageSummary
	for _, m := range msgsAfter {
		if m.Subject == "Q4 架构评审" {
			oldMerged = m
		}
	}
	if !oldMerged.BodyCached || oldMerged.EASRemoteID != "5:1001" || oldMerged.RemoteID != "ews-msg-1" {
		t.Fatalf("期望老邮件保留原 EWS RemoteID 与 L2 正文缓存并补齐 EASRemoteID，实际：%+v", oldMerged)
	}

	// 验证实时通道状态标记为 eas
	accounts, _ := svc.ListAccounts()
	if len(accounts) != 1 || accounts[0].ActiveTransport != "eas" {
		t.Fatalf("期望实时通道状态为 eas，实际：%+v", accounts)
	}

	// Step 5：外网直接发信自动走 EAS 通道成功
	if err := svc.SendMail(ctx, SendMailInput{
		AccountID: acc.ID,
		To:        []string{"zhangsan@example.com"},
		Subject:   "在家免 VPN 发信测试",
		Body:      "已自动切 EAS 发送",
	}); err != nil || easSendCount != 1 {
		t.Fatalf("外网自动切 EAS 发信失败：err=%v count=%d", err, easSendCount)
	}
}

func TestMergeDuplicateEASAccountPreservesDeviceID(t *testing.T) {
	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	defer store.Close()

	creds := newCredentialStoreWithBackend(newMemorySecretBackend())
	_ = store.UpsertAccount(Account{
		ID:       "acc-ews-1",
		Label:    "公司 Exchange",
		Email:    "alex@example.com",
		Provider: ProviderExchangeEWS,
		Endpoint: "https://mail.example.com/EWS/Exchange.asmx",
		AuthMode: "basic",
		Username: "alex@example.com",
	})
	_ = creds.SaveAccountSecret("acc-ews-1", AccountSecret{
		AuthMode: "basic",
		Username: "alex@example.com",
		Password: "corp-password",
	})

	_ = store.UpsertAccount(Account{
		ID:       "acc-eas-1",
		Label:    "公司 Exchange (免 VPN)",
		Email:    "alex@example.com",
		Provider: ProviderExchangeEAS,
		Endpoint: "https://eas.example.com/Microsoft-Server-ActiveSync",
		AuthMode: "eas-basic",
		Username: "alex@example.com",
	})
	_ = creds.SaveAccountSecret("acc-eas-1", AccountSecret{
		AuthMode:        "eas-basic",
		Username:        "alex@example.com",
		Password:        "corp-password",
		DeviceID:        "APPLAPPROVED12345678901234",
		PolicyKey:       "APPROVED-POLICY-888",
		ProtocolVersion: "14.1",
	})

	svc := &MailService{store: store, creds: creds}
	svc.mergeDuplicateEASAccountsOnce(store)

	accounts, _ := svc.ListAccounts()
	if len(accounts) != 1 || accounts[0].ID != "acc-ews-1" || accounts[0].EASFallbackEndpoint != "https://eas.example.com/Microsoft-Server-ActiveSync" {
		t.Fatalf("期望自动合并为单个双通道主账号，实际：%+v", accounts)
	}
	mergedSec, err := creds.LoadAccountSecret("acc-ews-1")
	if err != nil || mergedSec.DeviceID != "APPLAPPROVED12345678901234" || mergedSec.PolicyKey != "APPROVED-POLICY-888" || mergedSec.Password != "corp-password" {
		t.Fatalf("期望无损继承已激活放行的 iPad DeviceID 与 PolicyKey，实际：err=%v sec=%+v", err, mergedSec)
	}
}

func TestEASSyncKeyResetServerIDShiftDoesNotCorruptConversation(t *testing.T) {
	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	defer store.Close()

	accID := "acc-dual-shift"
	_ = store.UpsertAccount(Account{
		ID:                  accID,
		Label:               "公司 Exchange",
		Email:               "alex@example.com",
		Provider:            ProviderExchangeEWS,
		Endpoint:            "https://mail.example.com/EWS/Exchange.asmx",
		EASFallbackEndpoint: "https://eas.example.com/Microsoft-Server-ActiveSync",
		AuthMode:            "basic",
	})
	inbox := Folder{ID: "fld-inbox", AccountID: accID, RemoteID: "ews-inbox", EASRemoteID: "17", DisplayName: "收件箱", FolderType: "inbox"}
	sent := Folder{ID: "fld-sent", AccountID: accID, RemoteID: "ews-sent", EASRemoteID: "31", DisplayName: "已发送邮件", FolderType: "sent"}
	_ = store.UpsertFolders([]Folder{inbox, sent})

	t1 := time.Date(2026, 12, 13, 18, 51, 0, 0, time.Local).UnixMilli()
	t2 := time.Date(2026, 12, 13, 19, 29, 13, 30, time.Local).UnixMilli()

	// 第 1 次 EAS Sync：安全提醒占 17:1
	if err := store.UpsertMessageSummariesDual([]MessageSummary{
		{
			AccountID:      accID,
			FolderID:       inbox.ID,
			RemoteID:       "17:1",
			ConversationID: "33658b7297334141bdf8c9006310f9be",
			Subject:        "企业 Exchange 邮箱移动设备激活提醒",
			SenderName:     "集团信息安全中心",
			SenderEmail:    "security_notice@corp.example.com",
			ReceivedAt:     t1,
		},
	}, true); err != nil {
		t.Fatalf("首次 EAS 同步写入失败：%v", err)
	}

	// 第 2 次 EAS Sync（新邮件进来导致 ServerId 整体顺延）：
	// - 新邮件「测试邮件客户端」占 17:1（且在已发送邮件占 31:1）
	// - 原安全提醒顺延变成 17:2
	if err := store.UpsertMessageSummariesDual([]MessageSummary{
		{
			AccountID:      accID,
			FolderID:       inbox.ID,
			RemoteID:       "17:1",
			ConversationID: "644430fd6b9d3147801fc7d113eebfb4",
			Subject:        "测试邮件客户端",
			SenderName:     "张明",
			SenderEmail:    "alex@example.com",
			ReceivedAt:     t2,
		},
		{
			AccountID:      accID,
			FolderID:       inbox.ID,
			RemoteID:       "17:2",
			ConversationID: "33658b7297334141bdf8c9006310f9be",
			Subject:        "企业 Exchange 邮箱移动设备激活提醒",
			SenderName:     "集团信息安全中心",
			SenderEmail:    "security_notice@corp.example.com",
			ReceivedAt:     t1,
		},
		{
			AccountID:      accID,
			FolderID:       sent.ID,
			RemoteID:       "31:1",
			ConversationID: "644430fd6b9d3147801fc7d113eebfb4",
			Subject:        "测试邮件客户端",
			SenderName:     "张明",
			SenderEmail:    "alex@example.com",
			ReceivedAt:     t2,
		},
	}, true); err != nil {
		t.Fatalf("二次 EAS 同步写入失败：%v", err)
	}

	inboxMsgs, _ := store.ListMessages(MessageListQuery{AccountID: accID, FolderID: inbox.ID, View: "folder"})
	if len(inboxMsgs) != 2 {
		t.Fatalf("期望收件箱包含 2 封独立邮件（0 重复 0 覆盖），实际 %d：%+v", len(inboxMsgs), inboxMsgs)
	}
	sentMsgs, _ := store.ListMessages(MessageListQuery{AccountID: accID, FolderID: sent.ID, View: "folder"})
	if len(sentMsgs) != 1 {
		t.Fatalf("期望已发送邮件独立保留 1 封副本，实际 %d", len(sentMsgs))
	}

	// 验证两封收件箱邮件的 conversation_guid 严格独立，互不串脉络！
	for _, m := range inboxMsgs {
		if m.Subject == "企业 Exchange 邮箱移动设备激活提醒" {
			if m.ConversationGUID != "33658b7297334141bdf8c9006310f9be" || m.EASRemoteID != "17:2" {
				t.Fatalf("安全提醒邮件被串台：%+v", m)
			}
			thread, _ := store.ListConversationMessages(accID, m.ConversationID)
			if len(thread) != 1 {
				t.Fatalf("安全提醒邮件不应与测试邮件混入同一会话脉络，实际会话长度=%d", len(thread))
			}
		}
		if m.Subject == "测试邮件客户端" {
			if m.ConversationGUID != "644430fd6b9d3147801fc7d113eebfb4" || m.EASRemoteID != "17:1" {
				t.Fatalf("测试邮件字段异常：%+v", m)
			}
		}
	}

	// 验证自发自收场景（inbox 与 sent 各存 1 封同发件人/同主题/同时间邮件）：会话脉络应智能去重只显示 1 封，不显示成 2 封往来邮件
	var inboxTestMsg MessageSummary
	for _, m := range inboxMsgs {
		if m.Subject == "测试邮件客户端" {
			inboxTestMsg = m
		}
	}
	threadSelf, err := store.ListConversationMessages(accID, inboxTestMsg.ConversationID, inboxTestMsg.ID)
	if err != nil || len(threadSelf) != 1 || threadSelf[0].ID != inboxTestMsg.ID {
		t.Fatalf("自发自收邮件脉络应去重为 1 封，实际=%d list=%+v err=%v", len(threadSelf), threadSelf, err)
	}
}

func TestUpsertAttachmentsDedupsCrossProtocolDuplicates(t *testing.T) {
	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	defer store.Close()

	accID := "acc-att-dedup"
	_ = store.UpsertAccount(Account{ID: accID, Label: "公司", Email: "me@corp.com", Provider: ProviderExchangeEWS, Endpoint: "https://mail.corp.com/EWS/Exchange.asmx", AuthMode: "basic"})
	sent := Folder{ID: "fld-sent", AccountID: accID, RemoteID: "sent", DisplayName: "已发送邮件", FolderType: "sent"}
	_ = store.UpsertFolders([]Folder{sent})
	msg := MessageSummary{ID: "msg-weekly", AccountID: accID, FolderID: sent.ID, RemoteID: "ews-weekly", Subject: "前端周报", SenderEmail: "me@corp.com", ReceivedAt: time.Now().UnixMilli(), HasAttachments: true}
	_ = store.UpsertMessageSummaries([]MessageSummary{msg})

	// 第 1 次（内网 EWS）写入附件
	if err := store.UpsertAttachments(msg.ID, []AttachmentMeta{
		{ID: "att-ews", MessageID: msg.ID, RemoteID: "AAMkLongEWSAttachmentId==", Name: "周报.docx", ContentType: "application/vnd.openxmlformats-officedocument.wordprocessingml.document", SizeBytes: 6884, IsInline: false},
	}); err != nil {
		t.Fatalf("写入 EWS 附件失败：%v", err)
	}
	// 第 2 次（外网 EAS）拉取同一封邮件正文，返回不同的 FileReference 且 ContentType 为空
	if err := store.UpsertAttachments(msg.ID, []AttachmentMeta{
		{ID: "att-eas", MessageID: msg.ID, RemoteID: "31:5:0", Name: "周报.docx", ContentType: "", SizeBytes: 6884, IsInline: false},
	}); err != nil {
		t.Fatalf("写入 EAS 附件失败：%v", err)
	}

	atts, err := store.ListAttachments(msg.ID)
	if err != nil || len(atts) != 1 {
		t.Fatalf("期望跨协议附件自动合并为 1 个，实际 %d 个：%+v", len(atts), atts)
	}
	if atts[0].RemoteID != "31:5:0" || atts[0].ContentType == "" {
		t.Fatalf("期望保留原 ContentType 并更新最新 RemoteID，实际：%+v", atts[0])
	}
}

func TestRemoteSearchDoesNotPolluteInboxAndCursorIsolated(t *testing.T) {
	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	defer store.Close()

	accID := "acc-search-iso"
	_ = store.UpsertAccount(Account{ID: accID, Label: "公司", Email: "me@corp.com", Provider: ProviderExchangeEWS, Endpoint: "https://mail.corp.com/EWS/Exchange.asmx", AuthMode: "basic"})
	inbox := Folder{ID: "fld-inbox", AccountID: accID, RemoteID: "inbox", DisplayName: "收件箱", FolderType: "inbox"}
	_ = store.UpsertFolders([]Folder{inbox})

	now := time.Now().UnixMilli()
	// 1. 正常同步 1 封近期邮件
	_ = store.UpsertMessageSummariesDual([]MessageSummary{
		{ID: "msg-recent", AccountID: accID, FolderID: inbox.ID, RemoteID: "ews-1", Subject: "近期邮件", SenderEmail: "a@corp.com", ReceivedAt: now, Source: "local"},
	}, false)
	// 2. 服务端历史搜索写入 1 封去年零散邮件（source = remote-search）
	_ = store.UpsertMessageSummariesDual([]MessageSummary{
		{ID: "msg-old-search", AccountID: accID, FolderID: inbox.ID, RemoteID: "ews-old", Subject: "去年历史项目", SenderEmail: "b@corp.com", ReceivedAt: now - 200*24*3600*1000, Source: "remote-search"},
	}, false)

	// 收件箱正常列表绝不能混入 remote-search 导致历史时间线断层
	inboxList, _ := store.ListMessages(MessageListQuery{AccountID: accID, View: "inbox"})
	if len(inboxList) != 1 || inboxList[0].ID != "msg-recent" {
		t.Fatalf("期望收件箱仅显示连续同步的 1 封邮件，实际 %+v", inboxList)
	}
	// 但本地搜索依然能命中并支持点开详情
	localHits, _ := store.SearchLocal(accID, "去年历史项目", 10)
	if len(localHits) != 1 {
		t.Fatalf("期望本地搜索仍能找到已缓存的历史搜索结果，实际 %d", len(localHits))
	}

	// 3. 游标隔离校验：EAS 10 位 SyncKey 绝不能被 EWS 当成数字偏移量
	if _, ok := parseEWSCursorOffset("eas:1439959663"); ok {
		t.Fatalf("EWS 不应解析 eas: 前缀游标")
	}
	if _, ok := parseEWSCursorOffset("1439959663"); ok {
		t.Fatalf("EWS 不应将超长历史 EAS SyncKey 当成偏移量")
	}
	if off, ok := parseEWSCursorOffset("ews:100"); !ok || off != 100 {
		t.Fatalf("期望正确解析 ews:100，实际 off=%d ok=%v", off, ok)
	}
}

func TestEASGzipResponseAndStatus6SelfHeal(t *testing.T) {
	var seenAcceptEncoding string
	fetchAttempts := 0

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAcceptEncoding = r.Header.Get("Accept-Encoding")
		cmd := r.URL.Query().Get("Cmd")
		rawReq, _ := io.ReadAll(r.Body)
		reqTree, _ := wbxmlDecode(rawReq)

		writeGzipWB := func(node *wbNode) {
			b, _ := wbxmlEncode(node)
			var gzBuf bytes.Buffer
			gw := gzip.NewWriter(&gzBuf)
			_, _ = gw.Write(b)
			_ = gw.Close()
			w.Header().Set("Content-Type", "application/vnd.ms-sync.wbxml")
			w.Header().Set("Content-Encoding", "gzip")
			_, _ = w.Write(gzBuf.Bytes())
		}

		switch cmd {
		case "ItemOperations":
			fetchAttempts++
			sid := reqTree.child("Fetch").childText("ServerId")
			if sid == "23:1" {
				// 首次旧 ServerId 过期，返回状态码 6
				writeGzipWB(wbElem(cpItemOperations, "ItemOperations",
					wbText(cpItemOperations, "Status", "1"),
					wbElem(cpItemOperations, "Response",
						wbElem(cpItemOperations, "Fetch",
							wbText(cpItemOperations, "Status", "6"),
						),
					),
				))
				return
			}
			// 刷新后的新 ServerId 23:2，返回 gzip 压缩的完整会议邀请 HTML
			writeGzipWB(wbElem(cpItemOperations, "ItemOperations",
				wbText(cpItemOperations, "Status", "1"),
				wbElem(cpItemOperations, "Response",
					wbElem(cpItemOperations, "Fetch",
						wbText(cpItemOperations, "Status", "1"),
						wbElem(cpItemOperations, "Properties",
							wbElem(cpAirSyncBase, "Body",
								wbText(cpAirSyncBase, "Type", "2"),
								wbText(cpAirSyncBase, "Data", "<html><body><p>完整会议邀请与子目录正文内容</p></body></html>"),
							),
						),
					),
				),
			))
		case "Sync":
			col := reqTree.child("Collections").child("Collection")
			colID := col.childText("CollectionId")
			if col.childText("SyncKey") == "0" {
				writeGzipWB(wbElem(cpAirSync, "Sync",
					wbElem(cpAirSync, "Collections",
						wbElem(cpAirSync, "Collection",
							wbText(cpAirSync, "SyncKey", "sk-sub-1"),
							wbText(cpAirSync, "CollectionId", colID),
							wbText(cpAirSync, "Status", "1"),
						),
					),
				))
				return
			}
			writeGzipWB(wbElem(cpAirSync, "Sync",
				wbElem(cpAirSync, "Collections",
					wbElem(cpAirSync, "Collection",
						wbText(cpAirSync, "SyncKey", "sk-sub-2"),
						wbText(cpAirSync, "CollectionId", colID),
						wbText(cpAirSync, "Status", "1"),
						wbElem(cpAirSync, "Commands",
							wbElem(cpAirSync, "Add",
								wbText(cpAirSync, "ServerId", "23:2"),
								wbElem(cpAirSync, "ApplicationData",
									wbText(cpEmail, "Subject", "构建通知 #661"),
									wbText(cpEmail, "From", `"mobile_notify" <mobile_notify@corp.example.com>`),
									wbText(cpEmail, "DateReceived", "2026-12-11T07:56:54.459Z"),
									wbText(cpEmail, "Read", "1"),
								),
							),
						),
					),
				),
			))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	defer store.Close()

	creds := newCredentialStoreWithBackend(newMemorySecretBackend())
	acc := Account{
		ID:                  "acc-heal",
		Label:               "公司 Exchange",
		Email:               "me@example.com",
		Provider:            ProviderExchangeEWS,
		Endpoint:            "https://127.0.0.1:1/EWS/Exchange.asmx", // 模拟外网不可达
		EASFallbackEndpoint: server.URL,
		AuthMode:            "basic",
		SyncWindowDays:      30,
		MaxBodyCacheMB:      100,
	}
	_ = store.UpsertAccount(acc)
	_ = creds.SaveAccountSecret(acc.ID, AccountSecret{
		Username:        "me@example.com",
		Password:        "secret",
		DeviceID:        "APPLHEAL123456789012345678",
		ProtocolVersion: "14.1",
		PolicyKey:       "PK-HEAL",
	})
	sub := Folder{ID: "fld-sub", AccountID: acc.ID, RemoteID: "ews-sub", EASRemoteID: "23", DisplayName: "上线通知", FolderType: "custom"}
	_ = store.UpsertFolders([]Folder{sub})
	recvAt := parseRFC3339Millis("2026-12-11T07:56:54.459Z")
	msg := MessageSummary{
		ID:          "msg-sub-1",
		AccountID:   acc.ID,
		FolderID:    sub.ID,
		RemoteID:    "ews-msg-sub-1",
		EASRemoteID: "23:1", // 故意放过期的旧 ServerId
		Subject:     "构建通知 #661",
		SenderEmail: "mobile_notify@corp.example.com",
		ReceivedAt:  recvAt,
	}
	_ = store.UpsertMessageSummaries([]MessageSummary{msg})

	svc := &MailService{
		store:       store,
		creds:       creds,
		graphClient: newGraphClient(server.Client()),
		ewsClient:   newEWSClient(server.Client().Transport),
		easClient:   newEASClient(server.Client()),
	}

	detail, err := svc.GetMessageDetail(context.Background(), msg.ID)
	if err != nil {
		t.Fatalf("期望状态码 6 自动刷新子目录并解压 gzip 正文成功，实际报错：%v", err)
	}
	if seenAcceptEncoding != "gzip" {
		t.Fatalf("期望显式发送 Accept-Encoding: gzip 透传上游完整压缩流，实际：%q", seenAcceptEncoding)
	}
	if fetchAttempts != 2 || !strings.Contains(detail.BodyHTML, "完整会议邀请与子目录正文内容") {
		t.Fatalf("期望经历 1 次状态码 6 自愈重试并成功还原完整正文，attempts=%d html=%q", fetchAttempts, detail.BodyHTML)
	}
}

func TestContactProfileAvatarSyncEWSAndEAS(t *testing.T) {
	// 合法最小 PNG 字节头（>= 16 字节）
	samplePNG := []byte{
		0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A,
		0x00, 0x00, 0x00, 0x0D, 0x49, 0x48, 0x44, 0x52,
		0x00, 0x00, 0x00, 0x01,
	}
	samplePNGB64 := base64.StdEncoding.EncodeToString(samplePNG)

	var easGALCalls int
	easServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rawReq, _ := io.ReadAll(r.Body)
		reqTree, err := wbxmlDecode(rawReq)
		if err != nil {
			t.Fatalf("解码 EAS Search 请求失败：%v", err)
		}
		easGALCalls++
		storeNode := reqTree.child("Store")
		if storeNode == nil || storeNode.childText("Name") != "GAL" {
			t.Fatalf("期望 EAS Search(GAL) 请求")
		}
		opts := storeNode.child("Options")
		if opts == nil || opts.child("Picture") == nil {
			t.Fatalf("期望 EAS Search(GAL) 携带 Picture 头像选项")
		}
		respTree := wbElem(cpSearch, "Search",
			wbText(cpSearch, "Status", "1"),
			wbElem(cpSearch, "Response",
				wbElem(cpSearch, "Store",
					wbText(cpSearch, "Status", "1"),
					wbElem(cpSearch, "Result",
						wbElem(cpSearch, "Properties",
							wbText(cpGAL, "DisplayName", "王小明"),
							wbText(cpGAL, "EmailAddress", "xiaoming@example.com"),
							wbText(cpGAL, "Title", "资深架构师"),
							wbText(cpGAL, "Company", "示例科技研发中心"),
							wbText(cpGAL, "Office", "示例科技大厦 3F"),
							wbText(cpGAL, "MobilePhone", "13800001234"),
							wbElem(cpGAL, "Picture",
								wbText(cpGAL, "Status", "1"),
								wbText(cpGAL, "Data", samplePNGB64),
							),
						),
					),
				),
			),
		)
		out, _ := wbxmlEncode(respTree)
		w.Header().Set("Content-Type", "application/vnd.ms-sync.wbxml")
		_, _ = w.Write(out)
	}))
	defer easServer.Close()

	var ewsCalls int
	ewsServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rawReq, _ := io.ReadAll(r.Body)
		bodyStr := string(rawReq)
		ewsCalls++
		w.Header().Set("Content-Type", "text/xml; charset=utf-8")
		if strings.Contains(bodyStr, "<m:ResolveNames") {
			_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><ResolveNamesResponse><ResponseMessages><ResolveNamesResponseMessage ResponseClass="Success"><ResolutionSet><Resolution><Mailbox><Name>李华</Name><EmailAddress>lihua@example.com</EmailAddress></Mailbox><Contact><DisplayName>李华</DisplayName><CompanyName>示例科技技术部</CompanyName><Department>基础架构</Department><JobTitle>技术专家</JobTitle><OfficeLocation>北京总部</OfficeLocation><PhoneNumbers><Entry Key="MobilePhone">13900005678</Entry></PhoneNumbers></Contact></Resolution></ResolutionSet></ResolveNamesResponseMessage></ResponseMessages></ResolveNamesResponse></s:Body></s:Envelope>`))
			return
		}
		if strings.Contains(bodyStr, "<m:GetUserPhoto") {
			_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><GetUserPhotoResponse ResponseClass="Success"><HasChanged>true</HasChanged><PictureData>` + samplePNGB64 + `</PictureData></GetUserPhotoResponse></s:Body></s:Envelope>`))
			return
		}
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer ewsServer.Close()

	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开测试数据库失败：%v", err)
	}
	defer store.Close()

	creds := newCredentialStoreWithBackend(newMemorySecretBackend())
	easAcc := Account{
		ID:       "acc-eas-avatar",
		Label:    "公司 EAS",
		Email:    "me@example.com",
		Provider: ProviderExchangeEAS,
		Endpoint: easServer.URL,
		AuthMode: "eas-basic",
		Username: "me@example.com",
	}
	ewsAcc := Account{
		ID:       "acc-ews-avatar",
		Label:    "公司 EWS",
		Email:    "me@example.com",
		Provider: ProviderExchangeEWS,
		Endpoint: ewsServer.URL + "/EWS/Exchange.asmx",
		AuthMode: string(EWSAuthBasic),
		Username: "me@example.com",
	}
	_ = store.UpsertAccount(easAcc)
	_ = store.UpsertAccount(ewsAcc)
	_ = creds.SaveAccountSecret(easAcc.ID, AccountSecret{AuthMode: "eas-basic", Username: "me@example.com", Password: "p", DeviceID: "APPLAVATAR1234567890123456", ProtocolVersion: "14.1", PolicyKey: "111"})
	_ = creds.SaveAccountSecret(ewsAcc.ID, AccountSecret{AuthMode: "basic", Username: "me@example.com", Password: "p"})

	svc := &MailService{
		store:       store,
		creds:       creds,
		graphClient: newGraphClient(easServer.Client()),
		ewsClient:   newEWSClient(ewsServer.Client().Transport),
		easClient:   newEASClient(easServer.Client()),
	}

	// 1. EAS 通道拉取真实头像 + 组织名片，同时自动跳过 no-reply 系统号
	resEAS, err := svc.ResolveContactProfiles(context.Background(), easAcc.ID, []string{"xiaoming@example.com", "no-reply@figma.com"})
	if err != nil {
		t.Fatalf("EAS 拉取名片失败：%v", err)
	}
	p1 := resEAS["xiaoming@example.com"]
	if !p1.HasPhoto || !strings.HasPrefix(p1.AvatarDataURL, "data:image/png;base64,") {
		t.Fatalf("期望 EAS 解析出真实 PNG 头像，实际：%+v", p1)
	}
	if p1.Title != "资深架构师" || p1.Company != "示例科技研发中心" || p1.MobilePhone != "13800001234" {
		t.Fatalf("期望 EAS 解析出职位/公司/手机，实际：%+v", p1)
	}
	if easGALCalls != 1 {
		t.Fatalf("no-reply 系统号应直接负缓存不打服务端，期望 1 次 GAL 调用，实际：%d", easGALCalls)
	}

	// 2. 再次查询命中本地 SQLite 缓存，0 远端请求
	if _, err := svc.ResolveContactProfiles(context.Background(), easAcc.ID, []string{"xiaoming@example.com"}); err != nil {
		t.Fatalf("二次查询失败：%v", err)
	}
	if easGALCalls != 1 {
		t.Fatalf("期望命中本地 SQLite 缓存不重复请求服务端，实际调用次数：%d", easGALCalls)
	}

	// 3. EWS 通道拉取同事完整名片 + GetUserPhoto 高清头像
	resEWS, err := svc.ResolveContactProfiles(context.Background(), ewsAcc.ID, []string{"lihua@example.com"})
	if err != nil {
		t.Fatalf("EWS 拉取名片失败：%v", err)
	}
	p2 := resEWS["lihua@example.com"]
	if !p2.HasPhoto || !strings.HasPrefix(p2.AvatarDataURL, "data:image/png;base64,") || p2.Department != "基础架构" || p2.Title != "技术专家" {
		t.Fatalf("期望 EWS 解析出头像与部门职位，实际：%+v", p2)
	}
	if ewsCalls != 2 {
		t.Fatalf("期望 EWS 执行 ResolveNames + GetUserPhoto 共 2 次调用，实际：%d", ewsCalls)
	}
}

func TestNativeMailStatesImportanceLastVerbAndCategories(t *testing.T) {
	catXML := `<?xml version="1.0" encoding="utf-8"?><categories><category name="核心项目" color="0"/><category name="待跟进" color="7"/></categories>`
	catXMLB64 := base64.StdEncoding.EncodeToString([]byte(catXML))

	var gotEWSUpdateCat bool
	var gotEWSImportanceHigh bool
	ewsServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rawReq, _ := io.ReadAll(r.Body)
		bodyStr := string(rawReq)
		w.Header().Set("Content-Type", "text/xml; charset=utf-8")
		switch {
		case strings.Contains(bodyStr, "<m:FindFolder"):
			_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><FindFolderResponse><ResponseMessages><FindFolderResponseMessage ResponseClass="Success"><RootFolder IncludesLastItemInRange="true"><Folders><Folder><FolderId Id="ews-inbox"/><DisplayName>Inbox</DisplayName><FolderClass>IPF.Note</FolderClass><TotalCount>1</TotalCount><UnreadCount>0</UnreadCount></Folder></Folders></RootFolder></FindFolderResponseMessage></ResponseMessages></FindFolderResponse></s:Body></s:Envelope>`))
		case strings.Contains(bodyStr, "<m:GetUserConfiguration"):
			_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><GetUserConfigurationResponse><ResponseMessages><GetUserConfigurationResponseMessage ResponseClass="Success"><UserConfiguration><XmlData>` + catXMLB64 + `</XmlData></UserConfiguration></GetUserConfigurationResponseMessage></ResponseMessages></GetUserConfigurationResponse></s:Body></s:Envelope>`))
		case strings.Contains(bodyStr, "<m:FindItem"):
			_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><FindItemResponse><ResponseMessages><FindItemResponseMessage ResponseClass="Success"><RootFolder IncludesLastItemInRange="true"><Items><Message><ItemId Id="ews-m1"/><ConversationId Id="conv-1"/><Subject>紧急发布评审</Subject><DateTimeReceived>2026-12-13T10:00:00Z</DateTimeReceived><HasAttachments>false</HasAttachments><IsRead>true</IsRead><Importance>High</Importance><Flag><FlagStatus>Complete</FlagStatus></Flag><Categories><String>核心项目</String></Categories><ExtendedProperty><ExtendedFieldURI PropertyTag="0x1081" PropertyType="Integer"/><Value>102</Value></ExtendedProperty><From><Mailbox><Name>张三</Name><EmailAddress>zhangsan@corp.internal</EmailAddress></Mailbox></From></Message></Items></RootFolder></FindItemResponseMessage></ResponseMessages></FindItemResponse></s:Body></s:Envelope>`))
		case strings.Contains(bodyStr, "<m:GetItem"):
			_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><GetItemResponse><ResponseMessages><GetItemResponseMessage ResponseClass="Success"><Items><Message><ItemId Id="ews-m1" ChangeKey="ck-1"/></Message></Items></GetItemResponseMessage></ResponseMessages></GetItemResponse></s:Body></s:Envelope>`))
		case strings.Contains(bodyStr, "<m:UpdateItem") && strings.Contains(bodyStr, "item:Categories"):
			if strings.Contains(bodyStr, "待跟进") {
				gotEWSUpdateCat = true
			}
			_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><UpdateItemResponse><ResponseMessages><UpdateItemResponseMessage ResponseClass="Success"/></ResponseMessages></UpdateItemResponse></s:Body></s:Envelope>`))
		case strings.Contains(bodyStr, "<m:CreateItem"):
			if strings.Contains(bodyStr, "<t:Importance>High</t:Importance>") {
				gotEWSImportanceHigh = true
			}
			_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><CreateItemResponse><ResponseMessages><CreateItemResponseMessage ResponseClass="Success"><Items><Message><ItemId Id="sent-1" ChangeKey="ck-s1"/></Message></Items></CreateItemResponseMessage></ResponseMessages></CreateItemResponse></s:Body></s:Envelope>`))
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer ewsServer.Close()

	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开测试数据库失败：%v", err)
	}
	defer store.Close()

	creds := newCredentialStoreWithBackend(newMemorySecretBackend())
	acc := Account{
		ID:           "acc-ews-states",
		Label:        "公司 EWS",
		Email:        "me@corp.internal",
		Provider:     ProviderExchangeEWS,
		Endpoint:     ewsServer.URL + "/EWS/Exchange.asmx",
		AuthMode:     string(EWSAuthBasic),
		Username:     "me@corp.internal",
		ReadOnlyMode: false,
	}
	_ = store.UpsertAccount(acc)
	_ = creds.SaveAccountSecret(acc.ID, AccountSecret{AuthMode: "basic", Username: "me@corp.internal", Password: "p"})

	svc := &MailService{
		store:       store,
		creds:       creds,
		graphClient: newGraphClient(ewsServer.Client()),
		ewsClient:   newEWSClient(ewsServer.Client().Transport),
		easClient:   newEASClient(ewsServer.Client()),
	}

	if _, err := svc.SyncAccount(context.Background(), acc.ID); err != nil {
		t.Fatalf("EWS 同步失败：%v", err)
	}
	msgs, err := svc.ListMessages(MessageListQuery{AccountID: acc.ID, View: "inbox"})
	if err != nil || len(msgs) != 1 {
		t.Fatalf("期望列出 1 封邮件，err=%v len=%d", err, len(msgs))
	}
	m := msgs[0]
	if m.Importance != "high" || m.LastVerb != "replied" || m.FlagStatus != "complete" || len(m.Categories) != 1 || m.Categories[0] != "核心项目" {
		t.Fatalf("期望完整对齐 Importance/LastVerb/FlagStatus/Categories，实际：%+v", m)
	}

	presets, err := svc.ListCategoryPresets(acc.ID)
	if err != nil || len(presets) < 2 {
		t.Fatalf("期望同步 CategoryList 预设色板，实际：%+v err=%v", presets, err)
	}

	updated, err := svc.UpdateMessageCategories(context.Background(), m.ID, []string{"核心项目", "待跟进"})
	if err != nil || !gotEWSUpdateCat || len(updated) != 2 {
		t.Fatalf("期望双向写回分类标签成功，gotEWSUpdateCat=%v updated=%v err=%v", gotEWSUpdateCat, updated, err)
	}

	if err := svc.SendMail(context.Background(), SendMailInput{
		AccountID:  acc.ID,
		To:         []string{"zhangsan@corp.internal"},
		Subject:    "高优通知",
		Body:       "请尽快确认",
		Importance: "high",
	}); err != nil || !gotEWSImportanceHigh {
		t.Fatalf("期望高重要性发信成功，gotEWSImportanceHigh=%v err=%v", gotEWSImportanceHigh, err)
	}

	// 验证 EAS 解析 Importance / LastVerbExecuted / Categories / FlagStatus=Complete
	easNode := wbElem(cpAirSync, "ApplicationData",
		wbText(cpEmail, "Subject", "EAS 状态测试"),
		wbText(cpEmail, "From", "bob@corp.internal"),
		wbText(cpEmail, "DateReceived", "2026-12-13T10:30:00Z"),
		wbText(cpEmail, "Read", "1"),
		wbText(cpEmail, "Importance", "2"),
		wbText(cpEmail2, "LastVerbExecuted", "3"),
		wbElem(cpEmail, "Flag", wbText(cpEmail, "FlagStatus", "1")),
		wbElem(cpEmail, "Categories", wbText(cpEmail, "Category", "蓝色类别"), wbText(cpEmail, "Category", "项目A")),
	)
	easMsg := parseEASMessageSummary("acc-eas", "f-1", "17:1", easNode, "local")
	if easMsg.Importance != "high" || easMsg.LastVerb != "forwarded" || easMsg.FlagStatus != "complete" || len(easMsg.Categories) != 2 {
		t.Fatalf("期望 EAS 完整解析 Importance/LastVerb/FlagStatus/Categories，实际：%+v", easMsg)
	}
}

func TestMeetingInviteParseAndRespondEWSAndEAS(t *testing.T) {
	var gotEASResponseCode string
	easServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rawReq, _ := io.ReadAll(r.Body)
		reqTree, err := wbxmlDecode(rawReq)
		if err != nil {
			t.Fatalf("解码 EAS MeetingResponse 失败：%v", err)
		}
		if r.URL.Query().Get("Cmd") == "MeetingResponse" {
			if req := reqTree.child("Request"); req != nil {
				gotEASResponseCode = req.childText("UserResponse")
			}
			resp := wbElem(cpMeetingResponse, "MeetingResponse",
				wbElem(cpMeetingResponse, "Result",
					wbText(cpMeetingResponse, "RequestId", "17:8"),
					wbText(cpMeetingResponse, "Status", "1"),
					wbText(cpMeetingResponse, "CalendarId", "9:101"),
				),
			)
			out, _ := wbxmlEncode(resp)
			w.Header().Set("Content-Type", "application/vnd.ms-sync.wbxml")
			_, _ = w.Write(out)
			return
		}
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer easServer.Close()

	var gotEWSAccept bool
	ewsServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rawReq, _ := io.ReadAll(r.Body)
		bodyStr := string(rawReq)
		w.Header().Set("Content-Type", "text/xml; charset=utf-8")
		switch {
		case strings.Contains(bodyStr, "<m:FindItem"):
			_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><FindItemResponse><ResponseMessages><FindItemResponseMessage ResponseClass="Success"><RootFolder IncludesLastItemInRange="true"><Items><MeetingRequest><ItemId Id="ews-mtg-1"/><Subject>架构设计评审</Subject><DateTimeReceived>2026-12-13T08:00:00Z</DateTimeReceived><IsRead>false</IsRead><Start>2026-12-15T06:00:00Z</Start><End>2026-12-15T07:00:00Z</End><Location>会议室 502</Location><MyResponseType>NoResponseReceived</MyResponseType><Organizer><Mailbox><Name>架构师</Name><EmailAddress>arch@corp.internal</EmailAddress></Mailbox></Organizer></MeetingRequest></Items></RootFolder></FindItemResponseMessage></ResponseMessages></FindItemResponse></s:Body></s:Envelope>`))
		case strings.Contains(bodyStr, "<m:GetItem"):
			_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><GetItemResponse><ResponseMessages><GetItemResponseMessage ResponseClass="Success"><Items><MeetingRequest><ItemId Id="ews-mtg-1" ChangeKey="ck-m1"/></MeetingRequest></Items></GetItemResponseMessage></ResponseMessages></GetItemResponse></s:Body></s:Envelope>`))
		case strings.Contains(bodyStr, "<t:AcceptItem>"):
			gotEWSAccept = true
			_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><CreateItemResponse><ResponseMessages><CreateItemResponseMessage ResponseClass="Success"/></ResponseMessages></CreateItemResponse></s:Body></s:Envelope>`))
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer ewsServer.Close()

	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开测试数据库失败：%v", err)
	}
	defer store.Close()

	creds := newCredentialStoreWithBackend(newMemorySecretBackend())
	easAcc := Account{ID: "acc-eas-mtg", Label: "EAS", Email: "me@corp.internal", Provider: ProviderExchangeEAS, Endpoint: easServer.URL, AuthMode: "eas-basic", Username: "me@corp.internal"}
	ewsAcc := Account{ID: "acc-ews-mtg", Label: "EWS", Email: "me@corp.internal", Provider: ProviderExchangeEWS, Endpoint: ewsServer.URL + "/EWS/Exchange.asmx", AuthMode: string(EWSAuthBasic), Username: "me@corp.internal"}
	_ = store.UpsertAccount(easAcc)
	_ = store.UpsertAccount(ewsAcc)
	_ = creds.SaveAccountSecret(easAcc.ID, AccountSecret{AuthMode: "eas-basic", Username: "me@corp.internal", Password: "p", DeviceID: "APPLMTG1234567890123456789", ProtocolVersion: "14.1", PolicyKey: "111"})
	_ = creds.SaveAccountSecret(ewsAcc.ID, AccountSecret{AuthMode: "basic", Username: "me@corp.internal", Password: "p"})

	easFolder := Folder{ID: folderLocalID(easAcc.ID, "17"), AccountID: easAcc.ID, RemoteID: "17", DisplayName: "收件箱", FolderType: "inbox"}
	ewsFolder := Folder{ID: folderLocalID(ewsAcc.ID, "inbox"), AccountID: ewsAcc.ID, RemoteID: "inbox", DisplayName: "收件箱", FolderType: "inbox"}
	_ = store.UpsertFolders([]Folder{easFolder, ewsFolder})

	// 1. EAS 解析会议邀请并执行「暂定」回应
	easAppData := wbElem(cpAirSync, "ApplicationData",
		wbText(cpEmail, "Subject", "Q1 规划会"),
		wbText(cpEmail, "From", "pm@corp.internal"),
		wbText(cpEmail, "DateReceived", "2026-12-13T09:00:00Z"),
		wbText(cpEmail, "MessageClass", "IPM.Schedule.Meeting.Request"),
		wbElem(cpEmail, "MeetingRequest",
			wbText(cpEmail, "StartTime", "20261216T020000Z"),
			wbText(cpEmail, "EndTime", "20261216T030000Z"),
			wbText(cpEmail, "Location", "腾讯会议 123456"),
			wbText(cpEmail, "Organizer", "产品经理 <pm@corp.internal>"),
			wbText(cpEmail, "ResponseRequested", "1"),
		),
	)
	easMsg := parseEASMessageSummary(easAcc.ID, easFolder.ID, "17:8", easAppData, "local")
	if easMsg.Meeting == nil || easMsg.Meeting.Location != "腾讯会议 123456" || easMsg.Meeting.StartTime == 0 {
		t.Fatalf("期望 EAS 解析出完整会议邀请结构，实际：%+v", easMsg.Meeting)
	}
	_ = store.UpsertMessageSummaries([]MessageSummary{easMsg})

	svc := &MailService{
		store:       store,
		creds:       creds,
		graphClient: newGraphClient(easServer.Client()),
		ewsClient:   newEWSClient(ewsServer.Client().Transport),
		easClient:   newEASClient(easServer.Client()),
	}

	updatedEAS, err := svc.RespondToMeeting(context.Background(), RespondMeetingInput{MessageID: easMsg.ID, Response: "tentative"})
	if err != nil || gotEASResponseCode != "2" || updatedEAS.UserResponse != "tentative" {
		t.Fatalf("期望 EAS 会议暂定回应成功，code=%q updated=%+v err=%v", gotEASResponseCode, updatedEAS, err)
	}

	// 2. EWS 解析 MeetingRequest 并执行「接受」回应
	ewsPage, err := svc.ewsClient.FetchFolderMessages(context.Background(), ewsAcc.ID, ewsFolder.ID, "inbox", ewsAcc.Endpoint, EWSAuthBasic, "me@corp.internal", "p", 30, "", 20)
	if err != nil || len(ewsPage.Messages) != 1 || ewsPage.Messages[0].Meeting == nil || ewsPage.Messages[0].Meeting.Location != "会议室 502" {
		t.Fatalf("期望 EWS 解析出 MeetingRequest，page=%+v err=%v", ewsPage.Messages, err)
	}
	_ = store.UpsertMessageSummaries(ewsPage.Messages)
	updatedEWS, err := svc.RespondToMeeting(context.Background(), RespondMeetingInput{MessageID: ewsPage.Messages[0].ID, Response: "accept"})
	if err != nil || !gotEWSAccept || updatedEWS.UserResponse != "accepted" {
		t.Fatalf("期望 EWS 接受会议成功，gotEWSAccept=%v updated=%+v err=%v", gotEWSAccept, updatedEWS, err)
	}
}

func TestRecipientEmailBackfillOnL2AndDualMerge(t *testing.T) {
	ewsServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rawReq, _ := io.ReadAll(r.Body)
		bodyStr := string(rawReq)
		w.Header().Set("Content-Type", "text/xml; charset=utf-8")
		if strings.Contains(bodyStr, "<m:GetItem") {
			_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><GetItemResponse><ResponseMessages><GetItemResponseMessage ResponseClass="Success"><Items><Message><Body BodyType="HTML">&lt;p&gt;测试报告正文&lt;/p&gt;</Body><ToRecipients><Mailbox><Name>赵强</Name><EmailAddress>zhaoqiang@example.com</EmailAddress></Mailbox><Mailbox><Name>周梅</Name><EmailAddress>zhoumei@example.com</EmailAddress></Mailbox></ToRecipients><CcRecipients><Mailbox><Name>张三</Name><EmailAddress>zhangsan@example.com</EmailAddress></Mailbox></CcRecipients></Message></Items></GetItemResponseMessage></ResponseMessages></GetItemResponse></s:Body></s:Envelope>`))
			return
		}
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer ewsServer.Close()

	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开测试数据库失败：%v", err)
	}
	defer store.Close()

	creds := newCredentialStoreWithBackend(newMemorySecretBackend())
	acc := Account{
		ID:       "acc-ews-recip",
		Label:    "公司 EWS",
		Email:    "me@example.com",
		Provider: ProviderExchangeEWS,
		Endpoint: ewsServer.URL + "/EWS/Exchange.asmx",
		AuthMode: string(EWSAuthBasic),
		Username: "me@example.com",
	}
	_ = store.UpsertAccount(acc)
	_ = creds.SaveAccountSecret(acc.ID, AccountSecret{AuthMode: "basic", Username: "me@example.com", Password: "p"})
	inbox := Folder{ID: folderLocalID(acc.ID, "inbox"), AccountID: acc.ID, RemoteID: "inbox", DisplayName: "收件箱", FolderType: "inbox"}
	_ = store.UpsertFolders([]Folder{inbox})

	// 模拟历史旧邮件：正文已缓存，但 L1 的 To 只有展示名没有邮箱
	msg := MessageSummary{
		ID:          messageLocalID(acc.ID, "ews-old-1"),
		AccountID:   acc.ID,
		FolderID:    inbox.ID,
		RemoteID:    "ews-old-1",
		Subject:     "测试反馈",
		SenderName:  "天河系统",
		SenderEmail: "qa_testcenter@corp.example.com",
		To:          []EmailAddress{{Name: "赵强", Email: ""}, {Name: "周梅", Email: ""}},
		ReceivedAt:  time.Now().UnixMilli(),
		BodyCached:  true,
	}
	_ = store.UpsertMessageSummaries([]MessageSummary{msg})
	_ = store.SaveCachedBody(msg.ID, "html", "<p>缓存正文</p>", "缓存正文", 200)

	svc := &MailService{
		store:       store,
		creds:       creds,
		graphClient: newGraphClient(ewsServer.Client()),
		ewsClient:   newEWSClient(ewsServer.Client().Transport),
		easClient:   newEASClient(ewsServer.Client()),
	}

	// 打开已缓存旧邮件，应自动自愈补齐收件人与抄送人的真实邮箱
	detail, err := svc.GetMessageDetail(context.Background(), msg.ID)
	if err != nil {
		t.Fatalf("获取详情失败：%v", err)
	}
	if len(detail.To) != 2 || detail.To[0].Email != "zhaoqiang@example.com" || len(detail.Cc) != 1 || detail.Cc[0].Email != "zhangsan@example.com" {
		t.Fatalf("期望自动补齐收件人/抄送人完整邮箱，实际 To=%+v Cc=%+v", detail.To, detail.Cc)
	}

	// 再模拟一次 EWS L1 同步（无邮箱 DisplayTo），严禁覆盖已补齐的完整邮箱
	ewsL1OnlyName := msg
	ewsL1OnlyName.To = []EmailAddress{{Name: "赵强", Email: ""}}
	ewsL1OnlyName.Cc = nil
	if err := store.UpsertMessageSummariesDual([]MessageSummary{ewsL1OnlyName}, false); err != nil {
		t.Fatalf("双通道合并失败：%v", err)
	}
	reloaded, err := store.GetMessageSummary(msg.ID)
	if err != nil || len(reloaded.To) != 2 || reloaded.To[0].Email != "zhaoqiang@example.com" {
		t.Fatalf("EWS 无邮箱 DisplayTo 不应覆盖已有完整邮箱，实际 To=%+v err=%v", reloaded.To, err)
	}
}

func TestResolveMalformedPrefixedCIDInlineImages(t *testing.T) {
	tmpDir := t.TempDir()
	imgPath := filepath.Join(tmpDir, "ATT00001.png")
	// 写入最小 PNG 字节用于验证 data URI 还原
	pngBytes := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0x00, 0x00, 0x00, 0x0d}
	if err := os.WriteFile(imgPath, pngBytes, 0o600); err != nil {
		t.Fatalf("写入测试图片失败：%v", err)
	}

	svc := &MailService{}
	cid1 := "68c1b418435128ab59401ba47250e0a8.png"
	htmlBody := `<p>漏洞截图：</p><img src="https://portal.example.comcid:` + cid1 + `" alt="poc"><img src="CID:` + cid1 + `">`
	atts := []AttachmentMeta{
		{
			ID:          "att-1",
			Name:        "ATT00001.png",
			ContentType: "image/png",
			ContentID:   cid1,
			IsInline:    false,
			SizeBytes:   int64(len(pngBytes)),
			Downloaded:  true,
			LocalPath:   imgPath,
		},
	}

	rendered := svc.resolveInlineCIDImages(context.Background(), MessageSummary{}, htmlBody, atts)
	if strings.Contains(rendered, "portal.example.com") || strings.Contains(strings.ToLower(rendered), "cid:") {
		t.Fatalf("畸形前缀 cid 或标准 CID 未完全替换为 data URI：%s", rendered)
	}
	wantPrefix := `src="data:image/png;base64,`
	if strings.Count(rendered, wantPrefix) != 2 {
		t.Fatalf("期望两处 img 均被替换为合法 data URI，实际结果：%s", rendered)
	}
}

func TestResolveOutlookFileURLInlineImages(t *testing.T) {
	tmpDir := t.TempDir()
	imgPath := filepath.Join(tmpDir, "logo.png")
	pngBytes := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0x00, 0x00, 0x00, 0x0d}
	if err := os.WriteFile(imgPath, pngBytes, 0o600); err != nil {
		t.Fatalf("写入测试图片失败：%v", err)
	}
	svc := &MailService{}
	fileSrc := `file:///C:/Users/example/AppData/Local/Microsoft/Windows/INetCache/Content.MSO/F48213B7.tmp`
	htmlBody := `<p>签名</p><img border="0" width="178" height="60" id="_x0000_i1025" src="` + fileSrc + `" style="width: 1.8541in; height: 0.625in;">` +
		`<span id="cid:image001.jpg@01DD0000.AABBCCDD">&lt;image001.jpg&gt;</span>` +
		`<img src="https://cdn.example.com/remote.png" alt="remote">` +
		`<img src="data:image/png;base64,Y2lkOmZvbw==" alt="embedded">`
	atts := []AttachmentMeta{
		{
			ID:              "att-logo",
			Name:            "image001.png",
			ContentType:     "image/png",
			ContentLocation: fileSrc,
			IsInline:        true,
			SizeBytes:       int64(len(pngBytes)),
			Downloaded:      true,
			LocalPath:       imgPath,
		},
		{
			ID:          "att-shot",
			Name:        "image001.jpg",
			ContentType: "image/jpeg",
			ContentID:   "image001.jpg@01DD0000.AABBCCDD",
			IsInline:    true,
			SizeBytes:   int64(len(pngBytes)),
			Downloaded:  true,
			LocalPath:   imgPath,
		},
	}

	rendered := svc.resolveInlineCIDImages(context.Background(), MessageSummary{}, htmlBody, atts)
	if strings.Contains(strings.ToLower(rendered), "file:") || strings.Contains(rendered, "&lt;image001.jpg&gt;") {
		t.Fatalf("本地路径或 Outlook 占位未被替换：%s", rendered)
	}
	if strings.Count(rendered, `src="data:image/`) < 2 {
		t.Fatalf("期望 file:// 与 cid 占位都换成内联图片，实际：%s", rendered)
	}
	if !strings.Contains(rendered, `src="https://cdn.example.com/remote.png"`) || !strings.Contains(rendered, `src="data:image/png;base64,Y2lkOmZvbw=="`) {
		t.Fatalf("远程图片和已内嵌的 data URI 不应被改写：%s", rendered)
	}
}

func TestPastedTIFFCIDLinkRendersAsImage(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 4, 3))
	img.Set(0, 0, color.RGBA{R: 255, A: 255})
	var tiffBuf bytes.Buffer
	if err := tiff.Encode(&tiffBuf, img, nil); err != nil {
		t.Fatalf("编码 TIFF 失败：%v", err)
	}
	tmpDir := t.TempDir()
	imgPath := filepath.Join(tmpDir, "pasted.tiff")
	if err := os.WriteFile(imgPath, tiffBuf.Bytes(), 0o600); err != nil {
		t.Fatalf("写入测试图片失败：%v", err)
	}
	cid := "1E2CFD2E-AC47-4997-890E-98FCEC9383FD"
	htmlBody := `<p>通知截图如下。</p><a href="cid:` + cid + `">粘贴的图形-1.tiff</a><a href="https://example.com/note">说明</a>`
	atts := []AttachmentMeta{{
		ID:          "att-tiff",
		Name:        "粘贴的图形-1.tiff",
		ContentType: "image/tiff",
		ContentID:   cid,
		IsInline:    false,
		SizeBytes:   int64(tiffBuf.Len()),
		Downloaded:  true,
		LocalPath:   imgPath,
	}}

	rendered := (&MailService{}).resolveInlineCIDImages(context.Background(), MessageSummary{}, htmlBody, atts)
	if strings.Contains(rendered, "href=\"cid:") || strings.Contains(rendered, "粘贴的图形-1.tiff</a>") {
		t.Fatalf("粘贴的 TIFF 仍是附件链接：%s", rendered)
	}
	if !strings.Contains(rendered, `alt="粘贴的图形-1.tiff"`) || !strings.Contains(rendered, `href="https://example.com/note"`) {
		t.Fatalf("图片说明或无关链接不正确：%s", rendered)
	}
	const prefix = `src="data:image/png;base64,`
	i := strings.Index(rendered, prefix)
	if i < 0 {
		t.Fatalf("TIFF 未转成 PNG：%s", rendered)
	}
	raw := rendered[i+len(prefix):]
	if end := strings.Index(raw, `"`); end >= 0 {
		raw = raw[:end]
	}
	decoded, err := base64.StdEncoding.DecodeString(raw)
	if err != nil {
		t.Fatalf("PNG data URI 无法解码：%v", err)
	}
	got, err := png.Decode(bytes.NewReader(decoded))
	if err != nil {
		t.Fatalf("PNG data URI 无法解码为图片：%v", err)
	}
	if got.Bounds().Dx() != 4 || got.Bounds().Dy() != 3 {
		t.Fatalf("期望 4x3 PNG，实际 %v", got.Bounds())
	}
}

func TestUnresolvedOutlookFileImageUsesPlaceholder(t *testing.T) {
	svc := &MailService{}
	htmlBody := `<img border="0" width="178" height="60" src="file:///C:/Users/example/AppData/Local/Microsoft/Windows/INetCache/Content.MSO/F48213B7.tmp" style="width: 1.8541in; height: 0.625in;">`
	rendered := svc.resolveInlineCIDImages(context.Background(), MessageSummary{}, htmlBody, nil)
	if strings.Contains(strings.ToLower(rendered), "file:") {
		t.Fatalf("无法解析的本地图片仍指向 file://：%s", rendered)
	}
	if !strings.Contains(rendered, missingInlineImageSrc) || !strings.Contains(rendered, `width="178"`) {
		t.Fatalf("应保留原尺寸并换成占位图，实际：%s", rendered)
	}
}
