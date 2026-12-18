package main

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestUpsertMessageSummariesPreservesBackfilledRecipientEmails(t *testing.T) {
	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开测试数据库失败：%v", err)
	}
	defer store.Close()

	acc := Account{ID: "acc-ews", Label: "公司 EWS", Email: "me@example.com", Provider: ProviderExchangeEWS, Endpoint: "https://mail.example.com/EWS/Exchange.asmx"}
	if err := store.UpsertAccount(acc); err != nil {
		t.Fatalf("写入账号失败：%v", err)
	}
	inbox := Folder{ID: "folder-inbox", AccountID: acc.ID, RemoteID: "inbox", DisplayName: "收件箱", FolderType: "inbox"}
	if err := store.UpsertFolders([]Folder{inbox}); err != nil {
		t.Fatalf("写入文件夹失败：%v", err)
	}

	msg := MessageSummary{
		ID:          "msg-ews-recip",
		AccountID:   acc.ID,
		FolderID:    inbox.ID,
		RemoteID:    "ews-item-1",
		Subject:     "周报",
		SenderName:  "原发件人",
		SenderEmail: "sender@example.com",
		To: []EmailAddress{
			{Name: "赵强", Email: "zhaoqiang@example.com"},
			{Name: "周梅", Email: "zhoumei@example.com"},
		},
		Cc: []EmailAddress{
			{Name: "张三", Email: "zhangsan@example.com"},
		},
		ReceivedAt: time.Now().UnixMilli(),
		Source:     "local",
	}
	if err := store.UpsertMessageSummaries([]MessageSummary{msg}); err != nil {
		t.Fatalf("写入已回填收件人失败：%v", err)
	}

	// FindItem 的 DisplayTo 只有姓名，抄送经常是空列表。发件人邮箱应照常更新。
	displayTo := msg
	displayTo.SenderName = "新发件人"
	displayTo.SenderEmail = "updated-sender@example.com"
	displayTo.To = []EmailAddress{{Name: "赵强", Email: ""}, {Name: "周梅", Email: ""}}
	displayTo.Cc = nil
	if err := store.UpsertMessageSummaries([]MessageSummary{displayTo}); err != nil {
		t.Fatalf("DisplayTo 覆盖写入失败：%v", err)
	}
	kept, err := store.GetMessageSummary(msg.ID)
	if err != nil {
		t.Fatalf("读取摘要失败：%v", err)
	}
	if len(kept.To) != 2 || kept.To[0].Email != "zhaoqiang@example.com" || kept.To[1].Email != "zhoumei@example.com" {
		t.Fatalf("空邮箱 DisplayTo 不应覆盖已有收件人，实际 To=%+v", kept.To)
	}
	if len(kept.Cc) != 1 || kept.Cc[0].Email != "zhangsan@example.com" {
		t.Fatalf("空抄送不应覆盖已回填抄送，实际 Cc=%+v", kept.Cc)
	}
	if kept.SenderEmail != "updated-sender@example.com" || kept.SenderName != "新发件人" {
		t.Fatalf("发件人邮箱不应被收件人保护挡住，实际 name=%q email=%q", kept.SenderName, kept.SenderEmail)
	}

	// 新值本身带邮箱时仍要更新，避免把旧地址冻住。
	refreshed := msg
	refreshed.SenderEmail = "updated-sender@example.com"
	refreshed.To = []EmailAddress{{Name: "赵强", Email: "zhaoqiang@example.com"}, {Name: "新同事", Email: "new@example.com"}}
	refreshed.Cc = []EmailAddress{{Name: "李四", Email: "lisi@example.com"}}
	if err := store.UpsertMessageSummaries([]MessageSummary{refreshed}); err != nil {
		t.Fatalf("带邮箱的新收件人写入失败：%v", err)
	}
	updated, err := store.GetMessageSummary(msg.ID)
	if err != nil {
		t.Fatalf("读取更新后摘要失败：%v", err)
	}
	if len(updated.To) != 2 || updated.To[1].Email != "new@example.com" {
		t.Fatalf("含邮箱的新 to_json 应覆盖旧值，实际 To=%+v", updated.To)
	}
	if len(updated.Cc) != 1 || updated.Cc[0].Email != "lisi@example.com" {
		t.Fatalf("含邮箱的新 cc_json 应覆盖旧值，实际 Cc=%+v", updated.Cc)
	}
}

func TestGetMessageDetailMergesPartialRecipientEmails(t *testing.T) {
	getItemCalls := 0
	ewsServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rawReq, _ := io.ReadAll(r.Body)
		bodyStr := string(rawReq)
		w.Header().Set("Content-Type", "text/xml; charset=utf-8")
		if strings.Contains(bodyStr, "<m:GetItem") {
			getItemCalls++
			_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><GetItemResponse><ResponseMessages><GetItemResponseMessage ResponseClass="Success"><Items><Message><Subject>测试反馈</Subject><From><Mailbox><Name>天河系统</Name><EmailAddress>qa_testcenter@corp.example.com</EmailAddress></Mailbox></From><Body BodyType="HTML">&lt;p&gt;测试报告正文&lt;/p&gt;</Body><ToRecipients><Mailbox><Name>赵强</Name><EmailAddress>zhaoqiang@example.com</EmailAddress></Mailbox><Mailbox><Name>全体员工</Name></Mailbox></ToRecipients><CcRecipients><Mailbox><Name>张三</Name><EmailAddress>zhangsan@example.com</EmailAddress></Mailbox><Mailbox><Name>未解析联系人</Name></Mailbox></CcRecipients></Message></Items></GetItemResponseMessage></ResponseMessages></GetItemResponse></s:Body></s:Envelope>`))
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
		ID:       "acc-ews-partial",
		Label:    "公司 EWS",
		Email:    "me@example.com",
		Provider: ProviderExchangeEWS,
		Endpoint: ewsServer.URL + "/EWS/Exchange.asmx",
		AuthMode: string(EWSAuthBasic),
		Username: "me@example.com",
	}
	if err := store.UpsertAccount(acc); err != nil {
		t.Fatalf("写入账号失败：%v", err)
	}
	if err := creds.SaveAccountSecret(acc.ID, AccountSecret{AuthMode: "basic", Username: "me@example.com", Password: "p"}); err != nil {
		t.Fatalf("写入凭据失败：%v", err)
	}
	inbox := Folder{ID: folderLocalID(acc.ID, "inbox"), AccountID: acc.ID, RemoteID: "inbox", DisplayName: "收件箱", FolderType: "inbox"}
	if err := store.UpsertFolders([]Folder{inbox}); err != nil {
		t.Fatalf("写入文件夹失败：%v", err)
	}

	msg := MessageSummary{
		ID:          messageLocalID(acc.ID, "ews-partial-1"),
		AccountID:   acc.ID,
		FolderID:    inbox.ID,
		RemoteID:    "ews-partial-1",
		Subject:     "测试反馈",
		SenderName:  "天河系统",
		SenderEmail: "qa_testcenter@corp.example.com",
		To:          []EmailAddress{{Name: "赵强", Email: ""}, {Name: "全体员工", Email: ""}},
		Cc:          []EmailAddress{{Name: "张三", Email: ""}},
		ReceivedAt:  time.Now().UnixMilli(),
	}
	if err := store.UpsertMessageSummaries([]MessageSummary{msg}); err != nil {
		t.Fatalf("写入 DisplayTo 摘要失败：%v", err)
	}

	svc := &MailService{
		store:       store,
		creds:       creds,
		graphClient: newGraphClient(ewsServer.Client()),
		ewsClient:   newEWSClient(ewsServer.Client().Transport),
		easClient:   newEASClient(ewsServer.Client()),
	}

	detail, err := svc.GetMessageDetail(context.Background(), msg.ID)
	if err != nil {
		t.Fatalf("首次获取详情失败：%v", err)
	}
	if detail.SenderEmail != msg.SenderEmail {
		t.Fatalf("发件人邮箱不应被收件人合并改写，实际 %q", detail.SenderEmail)
	}
	if len(detail.To) != 2 || detail.To[0].Email != "zhaoqiang@example.com" || detail.To[0].Name != "赵强" {
		t.Fatalf("有邮箱的收件人应保留，实际 To=%+v", detail.To)
	}
	if detail.To[1].Name != "全体员工" || strings.Contains(detail.To[1].Email, "@") {
		t.Fatalf("没有 SMTP 的条目应保留姓名且不编造邮箱，实际 %+v", detail.To[1])
	}
	if len(detail.Cc) != 2 || detail.Cc[0].Email != "zhangsan@example.com" || detail.Cc[1].Name != "未解析联系人" {
		t.Fatalf("抄送应保留有效邮箱和未解析姓名，实际 Cc=%+v", detail.Cc)
	}
	if getItemCalls != 1 {
		t.Fatalf("首次打开应只请求一次 GetItem，实际 %d", getItemCalls)
	}

	again, err := svc.GetMessageDetail(context.Background(), msg.ID)
	if err != nil {
		t.Fatalf("再次获取详情失败：%v", err)
	}
	if getItemCalls != 1 {
		t.Fatalf("部分缺邮箱的邮件不应在再次打开时重复自愈，GetItem 次数=%d", getItemCalls)
	}
	if len(again.To) != 2 || again.To[0].Email != "zhaoqiang@example.com" || again.Cc[0].Email != "zhangsan@example.com" {
		t.Fatalf("再次打开应读到已合并的地址，实际 To=%+v Cc=%+v", again.To, again.Cc)
	}

	displayTo := msg
	displayTo.To = []EmailAddress{{Name: "赵强", Email: ""}}
	displayTo.Cc = nil
	if err := store.UpsertMessageSummaries([]MessageSummary{displayTo}); err != nil {
		t.Fatalf("同步空 DisplayTo 失败：%v", err)
	}
	reloaded, err := store.GetMessageSummary(msg.ID)
	if err != nil || len(reloaded.To) != 2 || reloaded.To[0].Email != "zhaoqiang@example.com" || len(reloaded.Cc) != 2 || reloaded.Cc[0].Email != "zhangsan@example.com" {
		t.Fatalf("纯 EWS 同步不应把已合并邮箱盖回空串，实际 To=%+v Cc=%+v err=%v", reloaded.To, reloaded.Cc, err)
	}
}

func TestCachedBodyHealStillReadsRecipientsWhenConversationFieldIsValid(t *testing.T) {
	ewsServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		bodyStr := string(body)
		if strings.Contains(bodyStr, "message:ConversationId") {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><s:Fault><faultcode>a:ErrorInvalidRequest</faultcode><faultstring>请求无效。</faultstring></s:Fault></s:Body></s:Envelope>`))
			return
		}
		if !strings.Contains(bodyStr, "message:ToRecipients") || !strings.Contains(bodyStr, "message:CcRecipients") {
			t.Error("补拉缺少收件人或抄送字段")
		}
		if strings.Contains(bodyStr, "item:Body") {
			t.Errorf("已缓存正文时不应为了补邮箱重下正文")
		}
		_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><GetItemResponse><ResponseMessages><GetItemResponseMessage ResponseClass="Success"><Items><Message><ToRecipients><Mailbox><Name>赵强</Name><EmailAddress>zhaoqiang@example.com</EmailAddress></Mailbox></ToRecipients></Message></Items></GetItemResponseMessage></ResponseMessages></GetItemResponse></s:Body></s:Envelope>`))
	}))
	defer ewsServer.Close()

	svc, store, msg := cachedRecipientFixture(t, ewsServer)
	detail, err := svc.GetMessageDetail(context.Background(), msg.ID)
	if err != nil {
		t.Fatalf("打开已缓存邮件失败：%v", err)
	}
	if len(detail.To) != 1 || detail.To[0].Email != "zhaoqiang@example.com" || detail.To[0].Name != "赵强" {
		t.Fatalf("已缓存正文的邮件应补回收件人邮箱，实际 %+v", detail.To)
	}
	saved, err := store.GetMessageSummary(msg.ID)
	if err != nil || len(saved.To) != 1 || saved.To[0].Email != detail.To[0].Email {
		t.Fatalf("缓存补拉未持久化：%v", err)
	}
	// 反复用只有姓名的摘要同步，关闭测试服务和数据库，再从磁盘离线读取。
	for i := 0; i < 3; i++ {
		if err := store.UpsertMessageSummaries([]MessageSummary{msg}); err != nil {
			t.Fatal(err)
		}
	}
	ewsServer.Close()
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := openMailStore(filepath.Dir(store.dbPath))
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	offline := &MailService{store: reopened, creds: svc.creds, ewsClient: svc.ewsClient}
	again, err := offline.GetMessageDetail(context.Background(), msg.ID)
	if err != nil || again.RecipientWarning != "" || again.FetchedFromRemote || len(again.To) != 1 || again.To[0].Email != detail.To[0].Email {
		t.Fatalf("多次同步后离线重开应保留地址：%v", err)
	}
}

func cachedRecipientFixture(t *testing.T, ewsServer *httptest.Server) (*MailService, *MailStore, MessageSummary) {
	t.Helper()
	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开测试数据库失败：%v", err)
	}
	t.Cleanup(func() { store.Close() })
	creds := newCredentialStoreWithBackend(newMemorySecretBackend())
	acc := Account{
		ID:       "acc-ews-cached",
		Label:    "公司 EWS",
		Email:    "me@example.com",
		Provider: ProviderExchangeEWS,
		Endpoint: ewsServer.URL + "/EWS/Exchange.asmx",
		AuthMode: string(EWSAuthBasic),
		Username: "me@example.com",
	}
	if err := store.UpsertAccount(acc); err != nil {
		t.Fatalf("写入账号失败：%v", err)
	}
	if err := creds.SaveAccountSecret(acc.ID, AccountSecret{AuthMode: "basic", Username: "me@example.com", Password: "p"}); err != nil {
		t.Fatalf("写入凭据失败：%v", err)
	}
	inbox := Folder{ID: folderLocalID(acc.ID, "inbox"), AccountID: acc.ID, RemoteID: "inbox", DisplayName: "收件箱", FolderType: "inbox"}
	if err := store.UpsertFolders([]Folder{inbox}); err != nil {
		t.Fatalf("写入文件夹失败：%v", err)
	}
	msg := MessageSummary{
		ID:          messageLocalID(acc.ID, "ews-cached-1"),
		AccountID:   acc.ID,
		FolderID:    inbox.ID,
		RemoteID:    "ews-cached-1",
		Subject:     "测试反馈",
		SenderName:  "天河系统",
		SenderEmail: "qa_testcenter@corp.example.com",
		To:          []EmailAddress{{Name: "赵强", Email: ""}},
		ReceivedAt:  time.Now().UnixMilli(),
	}
	if err := store.UpsertMessageSummaries([]MessageSummary{msg}); err != nil {
		t.Fatalf("写入摘要失败：%v", err)
	}
	if err := store.SaveCachedBody(msg.ID, "text", "", "缓存正文", 200); err != nil {
		t.Fatalf("写入缓存正文失败：%v", err)
	}
	svc := &MailService{
		store:     store,
		creds:     creds,
		ewsClient: newEWSClient(ewsServer.Client().Transport),
		easClient: newEASClient(ewsServer.Client()),
	}
	return svc, store, msg
}

func TestFetchMessageBodyRequestsItemConversationId(t *testing.T) {
	var request string
	ewsServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		request = string(body)
		_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><GetItemResponse><ResponseMessages><GetItemResponseMessage ResponseClass="Success"><Items><Message><Body BodyType="Text">hi</Body></Message></Items></GetItemResponseMessage></ResponseMessages></GetItemResponse></s:Body></s:Envelope>`))
	}))
	defer ewsServer.Close()
	_, err := newEWSClient(ewsServer.Client().Transport).FetchMessageBody(context.Background(), ewsServer.URL+"/EWS/Exchange.asmx", EWSAuthBasic, "me@example.com", "p", "m1", "ews-1")
	if err != nil {
		t.Fatalf("拉取正文失败：%v", err)
	}
	if strings.Contains(request, "message:ConversationId") {
		t.Fatal("message:ConversationId 会让 Exchange GetItem 返回 ErrorInvalidRequest")
	}
	if !strings.Contains(request, "item:ConversationId") {
		t.Fatal("正文 GetItem 应请求 item:ConversationId")
	}
}

func TestParseEASAddressListKeepsCommaInsideQuotedName(t *testing.T) {
	raw := `"Doe, Jane" <jane@example.com>; "Roe, Richard" <richard@example.com>`
	got := parseEASAddressList(raw)
	if len(got) != 2 {
		t.Fatalf("带逗号的引号显示名不应被拆碎，实际 %+v", got)
	}
	if got[0].Name != "Doe, Jane" || got[0].Email != "jane@example.com" {
		t.Fatalf("第一条地址解析错误：%+v", got[0])
	}
	if got[1].Name != "Roe, Richard" || got[1].Email != "richard@example.com" {
		t.Fatalf("第二条地址解析错误：%+v", got[1])
	}

	plain := `"张明" <alex@example.com>, "李四" <li@example.com>`
	plainGot := parseEASAddressList(plain)
	if len(plainGot) != 2 || plainGot[0].Email != "alex@example.com" || plainGot[1].Email != "li@example.com" {
		t.Fatalf("标准逗号分隔地址应保持原样，实际 %+v", plainGot)
	}
}

func writeRecipientItem(w http.ResponseWriter, recipients string) {
	_, _ = io.WriteString(w, `<Envelope><Body><GetItemResponse><ResponseMessages><GetItemResponseMessage ResponseClass="Success"><Items><Message>`+recipients+`</Message></Items></GetItemResponseMessage></ResponseMessages></GetItemResponse></Body></Envelope>`)
}

func TestRecipientRetryAfterTimeoutAndAtomicWriteFailure(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeRecipientItem(w, `<ToRecipients><Mailbox><Name>收件人甲</Name><EmailAddress>one@example.test</EmailAddress></Mailbox></ToRecipients><CcRecipients><Mailbox><Name>抄送甲</Name><EmailAddress>copy@example.test</EmailAddress></Mailbox></CcRecipients>`)
	}))
	defer server.Close()
	svc, store, msg := cachedRecipientFixture(t, server)
	expired, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	detail, err := svc.GetMessageDetail(expired, msg.ID)
	if err != nil || detail.BodyText != "缓存正文" || detail.RecipientWarning == "" || store.recipientsRecentlyChecked(msg.ID) {
		t.Fatalf("超时仍应显示缓存正文并提示可重试：%v", err)
	}
	if _, err := store.db.Exec(`CREATE TRIGGER fail_check BEFORE UPDATE OF recipients_checked_at ON message_bodies BEGIN SELECT RAISE(ABORT, '模拟写入失败'); END`); err != nil {
		t.Fatal(err)
	}
	detail, err = svc.GetMessageDetail(context.Background(), msg.ID)
	if err != nil || len(detail.Cc) != 1 || detail.To[0].Email == "" || !strings.Contains(detail.RecipientWarning, "保存") {
		t.Fatalf("写入失败仍应展示本次获取的地址并提示：%v", err)
	}
	saved, err := store.GetMessageSummary(msg.ID)
	if err != nil || saved.To[0].Email != "" || len(saved.Cc) != 0 {
		t.Fatal("时间戳写入失败时收件人和抄送应一起回滚")
	}
	if _, err := store.db.Exec("DROP TRIGGER fail_check"); err != nil {
		t.Fatal(err)
	}
	detail, err = svc.GetMessageDetail(context.Background(), msg.ID)
	if err != nil || detail.RecipientWarning != "" || !store.recipientsRecentlyChecked(msg.ID) {
		t.Fatalf("重试后应清除提示并落库：%v", err)
	}
}

func TestCachedRecipientPartialRetryAndDirectoryResolution(t *testing.T) {
	var getItems, lookups atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if strings.Contains(string(raw), "<m:GetItem") {
			getItems.Add(1)
			writeRecipientItem(w, `<ToRecipients><Mailbox><Name>已知收件人</Name></Mailbox><Mailbox><Name>目录收件人</Name><RoutingType>EX</RoutingType><EmailAddress>/o=Test/cn=Entry</EmailAddress></Mailbox></ToRecipients><CcRecipients><Mailbox><Name>目录收件人</Name><EmailAddress>EX:/o=Test/cn=Entry</EmailAddress></Mailbox></CcRecipients>`)
			return
		}
		if !strings.Contains(string(raw), "<m:UnresolvedEntry>EX:/o=Test/cn=Entry</m:UnresolvedEntry>") {
			t.Error("目录解析必须使用原始 EX 地址")
		}
		entry := `<Resolution><Mailbox><EmailAddress>resolved@example.test</EmailAddress><RoutingType>SMTP</RoutingType></Mailbox></Resolution>`
		switch lookups.Add(1) {
		case 1:
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		case 2:
			entry += `<Resolution><Mailbox><Name>同名联系人</Name></Mailbox></Resolution>`
		}
		_, _ = io.WriteString(w, `<Envelope><Body><ResolveNamesResponse><ResponseMessages><ResolveNamesResponseMessage ResponseClass="Success"><ResolutionSet>`+entry+`</ResolutionSet></ResolveNamesResponseMessage></ResponseMessages></ResolveNamesResponse></Body></Envelope>`)
	}))
	defer server.Close()
	svc, store, msg := cachedRecipientFixture(t, server)
	msg.To = []EmailAddress{{Name: "已知收件人", Email: "known@example.test"}, {Name: "目录收件人"}}
	if err := store.UpsertMessageSummaries([]MessageSummary{msg}); err != nil {
		t.Fatal(err)
	}
	open := func() MessageDetail {
		t.Helper()
		d, err := svc.GetMessageDetail(context.Background(), msg.ID)
		if err != nil || len(d.To) != 2 || d.To[0].Email != msg.To[0].Email {
			t.Fatalf("不应丢失已有地址：%v", err)
		}
		return d
	}
	if d := open(); d.RecipientWarning == "" || d.To[1].Email != "" {
		t.Fatal("目录故障应允许重试，不能展示 EX 路由地址")
	}
	if d := open(); d.RecipientWarning != "" || d.To[1].Email != "" {
		t.Fatal("多候选时不应自动选择邮箱")
	}
	open()
	if getItems.Load() != 2 || lookups.Load() != 2 {
		t.Fatal("同一 EX 地址应去重，确认无唯一结果后不应立即重复补拉")
	}
	if _, err := store.db.Exec("UPDATE message_bodies SET recipients_checked_at = 1"); err != nil {
		t.Fatal(err)
	}
	if d := open(); d.To[1].Email != "resolved@example.test" || len(d.Cc) != 1 || d.Cc[0].Email != d.To[1].Email {
		t.Fatal("限频期结束后应补齐唯一 SMTP 地址")
	}
}

func TestCachedRecipientDualTransportFallback(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if strings.Contains(string(raw), "item:Body") {
			t.Error("缓存命中时 EWS 不应请求正文")
		}
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()
	item := syntheticFallbackEASMessage()
	item.to = "remote@example.test"
	cfg := &syntheticEASBodyServer{itemByServerID: map[string]syntheticEASMessage{"17:3": item}}
	svc, store, _, msg := newDualEWSReadFixture(t, server, newSyntheticEASBodyServer(t, cfg))
	msg.To = []EmailAddress{{Name: "收件人甲"}}
	if err := store.UpsertMessageSummaries([]MessageSummary{msg}); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveCachedBody(msg.ID, "text", "", "缓存正文", 200); err != nil {
		t.Fatal(err)
	}
	d, err := svc.GetMessageDetail(context.Background(), msg.ID)
	if err != nil || d.BodyText != "缓存正文" || d.RecipientWarning != "" || cfg.itemCalls.Load() != 1 || len(d.To) != 1 || d.To[0].Email != item.to {
		t.Fatalf("EWS 失败后应通过 EAS 补齐地址并保留缓存正文：%v", err)
	}
}

func TestEWSResolveDNPreservesSMTPAddressOnEXRouting(t *testing.T) {
	var resolveCalls atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		req := string(raw)
		w.Header().Set("Content-Type", "text/xml; charset=utf-8")
		if strings.Contains(req, "<m:GetItem") {
			writeRecipientItem(w,
				`<Body BodyType="Text">正文</Body>`+
					`<ToRecipients>`+
					`<Mailbox><Name>收件人甲</Name><RoutingType>EX</RoutingType><EmailAddress>direct-smtp@example.test</EmailAddress></Mailbox>`+
					`<Mailbox><Name>收件人乙</Name><RoutingType>EX</RoutingType><EmailAddress>EX:prefixed-smtp@example.test</EmailAddress></Mailbox>`+
					`<Mailbox><Name>目录收件人</Name><RoutingType>EX</RoutingType><EmailAddress>/o=TestOrg/ou=First/cn=Recipients/cn=u1</EmailAddress></Mailbox>`+
					`</ToRecipients>`+
					`<CcRecipients>`+
					`<Mailbox><Name>抄送甲</Name><RoutingType>EX</RoutingType><EmailAddress>SMTP:cc-smtp@example.test</EmailAddress></Mailbox>`+
					`</CcRecipients>`,
			)
			return
		}
		if strings.Contains(req, "<m:ResolveNames") {
			resolveCalls.Add(1)
			if !strings.Contains(req, "<m:UnresolvedEntry>EX:/o=TestOrg/ou=First/cn=Recipients/cn=u1</m:UnresolvedEntry>") {
				t.Errorf("仅 /o= 目录地址应触发 ResolveNames，实际请求：%s", req)
			}
			_, _ = io.WriteString(w, `<Envelope><Body><ResolveNamesResponse><ResponseMessages><ResolveNamesResponseMessage ResponseClass="Success"><ResolutionSet><Resolution><Mailbox><EmailAddress>resolved-u1@example.test</EmailAddress><RoutingType>SMTP</RoutingType></Mailbox></Resolution></ResolutionSet></ResolveNamesResponseMessage></ResponseMessages></ResolveNamesResponse></Body></Envelope>`)
			return
		}
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer server.Close()

	client := newEWSClient(server.Client().Transport)
	res, err := client.FetchMessageRecipients(context.Background(), server.URL+"/EWS/Exchange.asmx", EWSAuthBasic, "me@example.com", "p", "ews-ex-smtp")
	if err != nil {
		t.Fatalf("FetchMessageRecipients 失败：%v", err)
	}
	if res.RecipientLookupFailed {
		t.Fatalf("不应标记目录解析失败")
	}
	if resolveCalls.Load() != 1 {
		t.Fatalf("应仅对 /o= 条目发起 1 次 ResolveNames，实际 %d", resolveCalls.Load())
	}
	if len(res.To) != 3 ||
		res.To[0].Email != "direct-smtp@example.test" ||
		res.To[1].Email != "prefixed-smtp@example.test" ||
		res.To[2].Email != "resolved-u1@example.test" {
		t.Fatalf("EX 路由上的有效 SMTP 地址不应被清空，实际 To=%+v", res.To)
	}
	if len(res.Cc) != 1 || res.Cc[0].Email != "cc-smtp@example.test" {
		t.Fatalf("抄送 EX 路由上的 SMTP 地址应保留，实际 Cc=%+v", res.Cc)
	}
}

func TestEWSSiblingFolderCopiesShareRecipientsAndCooldown(t *testing.T) {
	var resolveCalls atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		req := string(raw)
		w.Header().Set("Content-Type", "text/xml; charset=utf-8")
		if strings.Contains(req, "<m:GetItem") {
			if strings.Contains(req, `Id="ews-sub-1"`) {
				writeRecipientItem(w,
					`<Subject>跨文件夹同步测试</Subject>`+
						`<InternetMessageId>&lt;shared-mid-1@example.org&gt;</InternetMessageId>`+
						`<ConversationId Id="conv-shared-1"/>`+
						`<From><Mailbox><Name>Sender A</Name><EmailAddress>sender@example.test</EmailAddress></Mailbox></From>`+
						`<Body BodyType="Text">子文件夹正文</Body>`+
						`<ToRecipients>`+
						`<Mailbox><Name>Recipient A</Name><RoutingType>EX</RoutingType><EmailAddress>recip-a@example.test</EmailAddress></Mailbox>`+
						`<Mailbox><Name>Dist List</Name></Mailbox>`+
						`</ToRecipients>`+
						`<CcRecipients>`+
						`<Mailbox><Name>Cc User A</Name><EmailAddress>cc-a@example.test</EmailAddress></Mailbox>`+
						`</CcRecipients>`,
				)
				return
			}
			if strings.Contains(req, `Id="ews-inbox-uncached"`) {
				// 模拟本次远端目录解析暂时失败，本地子文件夹已有完整地址
				writeRecipientItem(w,
					`<Subject>未缓存收件箱副本</Subject>`+
						`<InternetMessageId>&lt;shared-mid-2@example.org&gt;</InternetMessageId>`+
						`<ConversationId Id="conv-shared-2"/>`+
						`<From><Mailbox><Name>Sender B</Name><EmailAddress>sender2@example.test</EmailAddress></Mailbox></From>`+
						`<Body BodyType="Text">未缓存正文</Body>`+
						`<ToRecipients>`+
						`<Mailbox><Name>Directory User</Name><RoutingType>EX</RoutingType><EmailAddress>/o=Test/cn=User2</EmailAddress></Mailbox>`+
						`</ToRecipients>`,
				)
				return
			}
		}
		if strings.Contains(req, "<m:ResolveNames") {
			resolveCalls.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开测试数据库失败：%v", err)
	}
	defer store.Close()

	creds := newCredentialStoreWithBackend(newMemorySecretBackend())
	acc := Account{
		ID:       "acc-ews-sibling",
		Label:    "公司 EWS",
		Email:    "me@example.test",
		Provider: ProviderExchangeEWS,
		Endpoint: server.URL + "/EWS/Exchange.asmx",
		AuthMode: string(EWSAuthBasic),
		Username: "me@example.test",
	}
	if err := store.UpsertAccount(acc); err != nil {
		t.Fatal(err)
	}
	if err := creds.SaveAccountSecret(acc.ID, AccountSecret{AuthMode: "basic", Username: "me@example.test", Password: "p"}); err != nil {
		t.Fatal(err)
	}
	inbox := Folder{ID: folderLocalID(acc.ID, "inbox"), AccountID: acc.ID, RemoteID: "inbox", DisplayName: "收件箱", FolderType: "inbox"}
	sub := Folder{ID: folderLocalID(acc.ID, "sub-1"), AccountID: acc.ID, RemoteID: "sub-1", DisplayName: "Custom Folder", FolderType: "custom"}
	if err := store.UpsertFolders([]Folder{inbox, sub}); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UnixMilli()
	inboxMsg := MessageSummary{
		ID:                messageLocalID(acc.ID, "ews-inbox-1"),
		AccountID:         acc.ID,
		FolderID:          inbox.ID,
		RemoteID:          "ews-inbox-1",
		ConversationID:    "conv-shared-1",
		InternetMessageID: "shared-mid-1@example.org",
		Subject:           "跨文件夹同步测试",
		SenderName:        "Sender A",
		SenderEmail:       "sender@example.test",
		To:                []EmailAddress{{Name: "Recipient A", Email: ""}, {Name: "Dist List", Email: ""}},
		ReceivedAt:        now,
	}
	subMsg := MessageSummary{
		ID:                messageLocalID(acc.ID, "ews-sub-1"),
		AccountID:         acc.ID,
		FolderID:          sub.ID,
		RemoteID:          "ews-sub-1",
		ConversationID:    "conv-shared-1",
		InternetMessageID: "<shared-mid-1@example.org>",
		Subject:           "跨文件夹同步测试",
		SenderName:        "Sender A",
		SenderEmail:       "sender@example.test",
		To:                []EmailAddress{{Name: "Recipient A", Email: ""}, {Name: "Dist List", Email: ""}},
		ReceivedAt:        now,
	}
	otherMsg := MessageSummary{
		ID:                messageLocalID(acc.ID, "ews-inbox-other"),
		AccountID:         acc.ID,
		FolderID:          inbox.ID,
		RemoteID:          "ews-inbox-other",
		ConversationID:    "conv-other",
		InternetMessageID: "<other-mid@example.org>",
		Subject:           "另一封邮件",
		SenderName:        "Sender A",
		SenderEmail:       "sender@example.test",
		To:                []EmailAddress{{Name: "Recipient A", Email: ""}},
		ReceivedAt:        now,
	}
	if err := store.UpsertMessageSummaries([]MessageSummary{inboxMsg, subMsg, otherMsg}); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveCachedBody(inboxMsg.ID, "text", "", "收件箱缓存正文", 200); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertMessageAIMeta(MessageAIMeta{
		MessageID: inboxMsg.ID,
		Category:  "action",
		DecidedAt: now,
	}); err != nil {
		t.Fatal(err)
	}

	svc := &MailService{
		store:     store,
		creds:     creds,
		ewsClient: newEWSClient(server.Client().Transport),
		easClient: newEASClient(server.Client()),
	}

	// 1. 先打开子文件夹副本，补齐完整地址，并返回确认联动的副本 ID
	subDetail, err := svc.GetMessageDetail(context.Background(), subMsg.ID)
	if err != nil {
		t.Fatalf("打开子文件夹邮件失败：%v", err)
	}
	if subDetail.RecipientWarning != "" || len(subDetail.To) != 2 || subDetail.To[0].Email != "recip-a@example.test" || len(subDetail.Cc) != 1 || subDetail.Cc[0].Email != "cc-a@example.test" {
		t.Fatalf("子文件夹详情应完整解析地址：%v", subDetail)
	}
	if len(subDetail.SyncedSiblingIDs) != 1 || subDetail.SyncedSiblingIDs[0] != inboxMsg.ID {
		t.Fatalf("应返回后端确认的跨文件夹副本 ID，实际 %+v", subDetail.SyncedSiblingIDs)
	}

	// 2. 验证收件箱副本和今日聚焦均已同步收件人与抄送，另一封邮件未被误改
	inboxReloaded, err := store.GetMessageSummary(inboxMsg.ID)
	if err != nil || len(inboxReloaded.To) != 2 || inboxReloaded.To[0].Email != "recip-a@example.test" || len(inboxReloaded.Cc) != 1 || inboxReloaded.Cc[0].Email != "cc-a@example.test" {
		t.Fatalf("收件箱副本应同步补齐收件人与抄送，实际 To=%+v Cc=%+v err=%v", inboxReloaded.To, inboxReloaded.Cc, err)
	}
	otherReloaded, err := store.GetMessageSummary(otherMsg.ID)
	if err != nil || otherReloaded.To[0].Email != "" || len(otherReloaded.Cc) != 0 {
		t.Fatalf("不同邮件不应被同账号跨文件夹同步误改，实际 %+v", otherReloaded)
	}
	briefing, err := svc.GetTodayBriefing(context.Background(), acc.ID)
	if err != nil || len(briefing.ActionMessages) == 0 || briefing.ActionMessages[0].To[0].Email != "recip-a@example.test" {
		t.Fatalf("今日聚焦里的收件箱副本应携带补齐后的邮箱，实际 %+v err=%v", briefing.ActionMessages, err)
	}

	// 3. 即使账号暂停且远端 404，从收件箱打开缓存邮件也不应出现警告，应保持与子文件夹一致
	if _, err := store.SetAccountPaused(acc.ID, true); err != nil {
		t.Fatal(err)
	}
	inboxDetail, err := svc.GetMessageDetail(context.Background(), inboxMsg.ID)
	if err != nil {
		t.Fatalf("打开收件箱缓存邮件失败：%v", err)
	}
	if inboxDetail.RecipientWarning != "" || len(inboxDetail.To) != 2 || inboxDetail.To[0].Email != "recip-a@example.test" || len(inboxDetail.Cc) != 1 || inboxDetail.Cc[0].Email != "cc-a@example.test" {
		t.Fatalf("收件箱副本应与子文件夹表现一致且无警告，实际 warning=%q To=%+v Cc=%+v", inboxDetail.RecipientWarning, inboxDetail.To, inboxDetail.Cc)
	}

	// 4. 在另一收件箱目录/新同步副本中插入新记录（仅含 DisplayTo）时，应继承同账号其他文件夹已解析副本的地址
	inboxAlt := Folder{ID: folderLocalID(acc.ID, "inbox-alt"), AccountID: acc.ID, RemoteID: "inbox-alt", DisplayName: "Alt Inbox", FolderType: "custom"}
	if err := store.UpsertFolders([]Folder{inboxAlt}); err != nil {
		t.Fatal(err)
	}
	lateInbox := MessageSummary{
		ID:                messageLocalID(acc.ID, "ews-inbox-late"),
		AccountID:         acc.ID,
		FolderID:          inboxAlt.ID,
		RemoteID:          "ews-inbox-late",
		ConversationID:    "conv-shared-1",
		InternetMessageID: "shared-mid-1@example.org",
		Subject:           "跨文件夹同步测试",
		SenderName:        "Sender A",
		SenderEmail:       "sender@example.test",
		To:                []EmailAddress{{Name: "Recipient A", Email: ""}, {Name: "Dist List", Email: ""}},
		ReceivedAt:        now,
	}
	if err := store.UpsertMessageSummaries([]MessageSummary{lateInbox}); err != nil {
		t.Fatal(err)
	}
	lateReloaded, err := store.GetMessageSummary(lateInbox.ID)
	if err != nil || len(lateReloaded.To) != 2 || lateReloaded.To[0].Email != "recip-a@example.test" || len(lateReloaded.Cc) != 1 {
		t.Fatalf("后同步的跨文件夹副本应继承同封邮件已解析地址，实际 To=%+v Cc=%+v err=%v", lateReloaded.To, lateReloaded.Cc, err)
	}
	if err := store.UpsertMessageSummaries([]MessageSummary{lateInbox}); err != nil {
		t.Fatal(err)
	}
	lateAfterDisplayTo, _ := store.GetMessageSummary(lateInbox.ID)
	if len(lateAfterDisplayTo.To) != 2 || lateAfterDisplayTo.To[0].Email != "recip-a@example.test" {
		t.Fatalf("空 DisplayTo 保护不能被破坏，实际 %+v", lateAfterDisplayTo.To)
	}

	// 5. 未缓存收件箱副本遇 ResolveNames 临时失败时，由同账号子文件夹已解析副本兜底补全且不误报警告
	if err := store.UpsertAccount(Account{
		ID:       acc.ID,
		Label:    acc.Label,
		Email:    acc.Email,
		Provider: acc.Provider,
		Endpoint: acc.Endpoint,
		AuthMode: acc.AuthMode,
		Username: acc.Username,
		Paused:   false,
	}); err != nil {
		t.Fatal(err)
	}
	legacySub := MessageSummary{
		ID:                messageLocalID(acc.ID, "ews-sub-legacy"),
		AccountID:         acc.ID,
		FolderID:          sub.ID,
		RemoteID:          "ews-sub-legacy",
		ConversationID:    "conv-shared-2",
		InternetMessageID: "<shared-mid-2@example.org>",
		Subject:           "未缓存收件箱副本",
		SenderName:        "Sender B",
		SenderEmail:       "sender2@example.test",
		To:                []EmailAddress{{Name: "Directory User", Email: "dir2@example.test"}},
		ReceivedAt:        now,
	}
	if err := store.UpsertMessageSummaries([]MessageSummary{legacySub}); err != nil {
		t.Fatal(err)
	}
	uncachedInbox := MessageSummary{
		ID:                messageLocalID(acc.ID, "ews-inbox-uncached"),
		AccountID:         acc.ID,
		FolderID:          inbox.ID,
		RemoteID:          "ews-inbox-uncached",
		ConversationID:    "conv-shared-2",
		InternetMessageID: "<shared-mid-2@example.org>",
		Subject:           "未缓存收件箱副本",
		SenderName:        "Sender B",
		SenderEmail:       "sender2@example.test",
		To:                []EmailAddress{{Name: "Directory User", Email: ""}},
		ReceivedAt:        now,
	}
	if _, err := store.db.Exec(`INSERT INTO messages(id, account_id, folder_id, remote_id, conversation_id, internet_message_id, subject, sender_name, sender_email, to_json, cc_json, received_at, source) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, '[{"name":"Directory User","email":""}]', '[]', ?, 'local')`,
		uncachedInbox.ID, acc.ID, inbox.ID, uncachedInbox.RemoteID, uncachedInbox.ConversationID, uncachedInbox.InternetMessageID, uncachedInbox.Subject, uncachedInbox.SenderName, uncachedInbox.SenderEmail, now); err != nil {
		t.Fatal(err)
	}
	uncachedDetail, err := svc.GetMessageDetail(context.Background(), uncachedInbox.ID)
	if err != nil {
		t.Fatalf("打开未缓存收件箱副本失败：%v", err)
	}
	if resolveCalls.Load() != 1 {
		t.Fatalf("预期触发 1 次 ResolveNames 失败后由同账号子文件夹副本兜底，实际 %d", resolveCalls.Load())
	}
	if uncachedDetail.RecipientWarning != "" || len(uncachedDetail.To) != 1 || uncachedDetail.To[0].Email != "dir2@example.test" {
		t.Fatalf("子文件夹已解析该 EX 地址时不应再误报警告，实际 warning=%q To=%+v", uncachedDetail.RecipientWarning, uncachedDetail.To)
	}
}

func TestEWSRejectsInvalidEXAndNonEXRecipientEmails(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		req := string(raw)
		w.Header().Set("Content-Type", "text/xml; charset=utf-8")
		if strings.Contains(req, "<m:GetItem") {
			writeRecipientItem(w,
				`<ToRecipients>`+
					`<Mailbox><Name>Double At EX</Name><RoutingType> EX </RoutingType><EmailAddress>a@b@c.test</EmailAddress></Mailbox>`+
					`<Mailbox><Name>Empty Local EX</Name><RoutingType>EX</RoutingType><EmailAddress>@example.test</EmailAddress></Mailbox>`+
					`<Mailbox><Name>Empty Domain EX</Name><RoutingType>EX</RoutingType><EmailAddress>user@</EmailAddress></Mailbox>`+
					`<Mailbox><Name>Valid Trimmed EX</Name><RoutingType> EX </RoutingType><EmailAddress>  valid-ex@example.test  </EmailAddress></Mailbox>`+
					`<Mailbox><Name>Prefix SMTP</Name><RoutingType>SMTP</RoutingType><EmailAddress>SMTP:clean@example.test</EmailAddress></Mailbox>`+
					`<Mailbox><Name>Bad Prefix NonEX</Name><RoutingType>SMTP</RoutingType><EmailAddress>sip:bad@example.test</EmailAddress></Mailbox>`+
					`<Mailbox><Name>Dir Entry</Name><RoutingType> EX </RoutingType><EmailAddress>/o=TestOrg/cn=u1</EmailAddress></Mailbox>`+
					`</ToRecipients>`,
			)
			return
		}
		if strings.Contains(req, "<m:ResolveNames") {
			_, _ = io.WriteString(w, `<Envelope><Body><ResolveNamesResponse><ResponseMessages><ResolveNamesResponseMessage ResponseClass="Success"><ResolutionSet><Resolution><Mailbox><EmailAddress>  smtp:resolved@example.test </EmailAddress><RoutingType> SMTP </RoutingType></Mailbox></Resolution></ResolutionSet></ResolveNamesResponseMessage></ResponseMessages></ResolveNamesResponse></Body></Envelope>`)
			return
		}
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer server.Close()

	client := newEWSClient(server.Client().Transport)
	res, err := client.FetchMessageRecipients(context.Background(), server.URL+"/EWS/Exchange.asmx", EWSAuthBasic, "me@example.test", "p", "ews-invalid-ex")
	if err != nil {
		t.Fatalf("FetchMessageRecipients 失败：%v", err)
	}
	if len(res.To) != 7 {
		t.Fatalf("应保留 7 个收件人条目，实际 %+v", res.To)
	}
	for idx, want := range []string{"", "", "", "valid-ex@example.test", "clean@example.test", "", "resolved@example.test"} {
		if res.To[idx].Email != want {
			t.Fatalf("条目 %d (%s) 期望邮箱 %q，实际 %q", idx, res.To[idx].Name, want, res.To[idx].Email)
		}
	}
}

func TestSiblingSyncRejectsSameFolderAndConflictingCandidates(t *testing.T) {
	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开测试数据库失败：%v", err)
	}
	defer store.Close()

	acc := Account{ID: "acc-anti", Label: "测试 EWS", Email: "me@example.test", Provider: ProviderExchangeEWS, Endpoint: "https://mail.example.test/EWS/Exchange.asmx"}
	if err := store.UpsertAccount(acc); err != nil {
		t.Fatal(err)
	}
	inbox := Folder{ID: folderLocalID(acc.ID, "inbox"), AccountID: acc.ID, RemoteID: "inbox", DisplayName: "收件箱", FolderType: "inbox"}
	sub1 := Folder{ID: folderLocalID(acc.ID, "sub-1"), AccountID: acc.ID, RemoteID: "sub-1", DisplayName: "Folder A", FolderType: "custom"}
	sub2 := Folder{ID: folderLocalID(acc.ID, "sub-2"), AccountID: acc.ID, RemoteID: "sub-2", DisplayName: "Folder B", FolderType: "custom"}
	if err := store.UpsertFolders([]Folder{inbox, sub1, sub2}); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UnixMilli()

	// 反例 1：同一文件夹两封无 Message-ID 的邮件相隔 3 秒，严禁相互串写
	noMidA := MessageSummary{
		ID:             messageLocalID(acc.ID, "no-mid-a"),
		AccountID:      acc.ID,
		FolderID:       inbox.ID,
		RemoteID:       "no-mid-a",
		ConversationID: "conv-same",
		Subject:        "相同标题",
		SenderEmail:    "sender@example.test",
		To:             []EmailAddress{{Name: "Recipient A", Email: "orig@example.test"}},
		ReceivedAt:     now,
	}
	noMidB := MessageSummary{
		ID:             messageLocalID(acc.ID, "no-mid-b"),
		AccountID:      acc.ID,
		FolderID:       inbox.ID,
		RemoteID:       "no-mid-b",
		ConversationID: "conv-same",
		Subject:        "相同标题",
		SenderEmail:    "sender@example.test",
		To:             []EmailAddress{{Name: "Recipient A", Email: "other@example.test"}},
		Cc:             []EmailAddress{{Name: "Cc User", Email: "cc@example.test"}},
		ReceivedAt:     now + 3000,
	}
	if err := store.UpsertMessageSummaries([]MessageSummary{noMidA, noMidB}); err != nil {
		t.Fatal(err)
	}
	gotNoMidA, _ := store.GetMessageSummary(noMidA.ID)
	if gotNoMidA.To[0].Email != "orig@example.test" || len(gotNoMidA.Cc) != 0 {
		t.Fatalf("同文件夹无 Message-ID 邮件不应串写，实际 %+v", gotNoMidA)
	}

	// 反例 2：跨文件夹重复 Message-ID 但相隔 10 天且会话不同，严禁串写
	dupInbox := MessageSummary{
		ID:                messageLocalID(acc.ID, "dup-inbox"),
		AccountID:         acc.ID,
		FolderID:          inbox.ID,
		RemoteID:          "dup-inbox",
		ConversationID:    "conv-1",
		InternetMessageID: "<dup-cross@example.org>",
		Subject:           "重复 ID 测试",
		SenderEmail:       "sender@example.test",
		To:                []EmailAddress{{Name: "Recipient A", Email: "keep@example.test"}},
		ReceivedAt:        now,
	}
	dupSub := MessageSummary{
		ID:                messageLocalID(acc.ID, "dup-sub"),
		AccountID:         acc.ID,
		FolderID:          sub1.ID,
		RemoteID:          "dup-sub",
		ConversationID:    "conv-2",
		InternetMessageID: "<dup-cross@example.org>",
		Subject:           "重复 ID 测试",
		SenderEmail:       "sender@example.test",
		To:                []EmailAddress{{Name: "Recipient A", Email: "hijack@example.test"}},
		Cc:                []EmailAddress{{Name: "Cc User", Email: "cc@example.test"}},
		ReceivedAt:        now - 10*24*3600*1000,
	}
	if err := store.UpsertMessageSummaries([]MessageSummary{dupInbox, dupSub}); err != nil {
		t.Fatal(err)
	}
	gotDupInbox, _ := store.GetMessageSummary(dupInbox.ID)
	if gotDupInbox.To[0].Email != "keep@example.test" || len(gotDupInbox.Cc) != 0 {
		t.Fatalf("跨目录相隔 10 天且会话不同的重复 Message-ID 不应串写，实际 %+v", gotDupInbox)
	}

	// 反例 3：大小写不同的 Message-ID（保留大小写语义）不得误认作同一副本
	caseInbox := MessageSummary{
		ID:                messageLocalID(acc.ID, "case-inbox"),
		AccountID:         acc.ID,
		FolderID:          inbox.ID,
		RemoteID:          "case-inbox",
		ConversationID:    "conv-case",
		InternetMessageID: "<CaseSensitive@example.org>",
		Subject:           "大小写校验",
		SenderEmail:       "sender@example.test",
		To:                []EmailAddress{{Name: "Recipient A", Email: ""}},
		ReceivedAt:        now,
	}
	caseSub := MessageSummary{
		ID:                messageLocalID(acc.ID, "case-sub"),
		AccountID:         acc.ID,
		FolderID:          sub1.ID,
		RemoteID:          "case-sub",
		ConversationID:    "conv-case",
		InternetMessageID: "<casesensitive@example.org>",
		Subject:           "大小写校验",
		SenderEmail:       "sender@example.test",
		To:                []EmailAddress{{Name: "Recipient A", Email: "wrong@example.test"}},
		ReceivedAt:        now,
	}
	if err := store.UpsertMessageSummaries([]MessageSummary{caseInbox, caseSub}); err != nil {
		t.Fatal(err)
	}
	gotCaseInbox, _ := store.GetMessageSummary(caseInbox.ID)
	if gotCaseInbox.To[0].Email != "" {
		t.Fatalf("Message-ID 大小写不同不应误认为同封副本，实际 %+v", gotCaseInbox)
	}

	// 反例 4：多个副本自身收件人冲突时，不得由较旧或任一冲突副本胜出覆盖目标
	conflictInbox := MessageSummary{
		ID:                messageLocalID(acc.ID, "conflict-inbox"),
		AccountID:         acc.ID,
		FolderID:          inbox.ID,
		RemoteID:          "conflict-inbox",
		ConversationID:    "conv-conflict",
		InternetMessageID: "<conflict-mid@example.org>",
		Subject:           "冲突副本测试",
		SenderEmail:       "sender@example.test",
		To:                []EmailAddress{{Name: "Recipient A", Email: ""}},
		ReceivedAt:        now,
	}
	conflictSub1 := MessageSummary{
		ID:                messageLocalID(acc.ID, "conflict-sub1"),
		AccountID:         acc.ID,
		FolderID:          sub1.ID,
		RemoteID:          "conflict-sub1",
		ConversationID:    "conv-conflict",
		InternetMessageID: "<conflict-mid@example.org>",
		Subject:           "冲突副本测试",
		SenderEmail:       "sender@example.test",
		To:                []EmailAddress{{Name: "Recipient A", Email: "one@example.test"}},
		ReceivedAt:        now,
	}
	conflictSub2 := MessageSummary{
		ID:                messageLocalID(acc.ID, "conflict-sub2"),
		AccountID:         acc.ID,
		FolderID:          sub2.ID,
		RemoteID:          "conflict-sub2",
		ConversationID:    "conv-conflict",
		InternetMessageID: "<conflict-mid@example.org>",
		Subject:           "冲突副本测试",
		SenderEmail:       "sender@example.test",
		To:                []EmailAddress{{Name: "Recipient A", Email: "two@example.test"}},
		ReceivedAt:        now,
	}
	if err := store.UpsertMessageSummaries([]MessageSummary{conflictSub1, conflictSub2, conflictInbox}); err != nil {
		t.Fatal(err)
	}
	gotConflict, _ := store.GetMessageSummary(conflictInbox.ID)
	if gotConflict.To[0].Email != "" {
		t.Fatalf("多副本收件人存在冲突时应拒绝同步并保持原样，实际 %+v", gotConflict)
	}
}

func TestRecipientPerItemMergePreservesUnresolvedDuplicateReorderedAndShortLists(t *testing.T) {
	// 1. 短列表不得裁掉目标里未解析的通讯组条目
	targetShort := []EmailAddress{{Name: "Recipient A", Email: "a@example.test"}, {Name: "Dist List", Email: ""}}
	shortSource := []EmailAddress{{Name: "Recipient A", Email: "a@example.test"}}
	if got := mergeSiblingRecipientList(targetShort, shortSource); len(got) != 2 || got[1].Name != "Dist List" {
		t.Fatalf("短列表不应裁减目标条目数，实际 %+v", got)
	}

	// 2. 重名条目不得仅凭姓名推断地址
	dupTarget := []EmailAddress{{Name: "Dup User", Email: ""}, {Name: "Dup User", Email: ""}}
	dupSource := []EmailAddress{{Name: "Dup User", Email: "d1@example.test"}, {Name: "Dup User", Email: "d2@example.test"}}
	if got := mergeSiblingRecipientList(dupTarget, dupSource); got[0].Email != "" || got[1].Email != "" {
		t.Fatalf("重名条目存在歧义时不应填错邮箱，实际 %+v", got)
	}
	dupLocal := []EmailAddress{{Name: "Dup User", Email: "d1@example.test"}, {Name: "Dup User", Email: "d2@example.test"}, {Name: "Other", Email: ""}}
	dupRemoteMixed := []EmailAddress{{Name: "Dup User", Email: ""}, {Name: "Dup User", Email: ""}, {Name: "Other", Email: "o@example.test"}}
	if got := adoptRemoteRecipientList(dupLocal, dupRemoteMixed); got[0].Email != "" || got[1].Email != "" || got[2].Email != "o@example.test" {
		t.Fatalf("重名条目不应从本地按姓名回填，实际 %+v", got)
	}

	// 3. 重排列表不应按姓名跨位置猜测
	reorderedTarget := []EmailAddress{{Name: "Recipient A", Email: ""}, {Name: "Recipient B", Email: ""}}
	reorderedSource := []EmailAddress{{Name: "Recipient B", Email: "b@example.test"}, {Name: "Recipient A", Email: "a@example.test"}}
	if got := mergeSiblingRecipientList(reorderedTarget, reorderedSource); got[0].Email != "" || got[1].Email != "" {
		t.Fatalf("顺序变化时不应用显示名猜测，实际 %+v", got)
	}
	reorderedRemoteMixed := []EmailAddress{{Name: "Recipient A", Email: ""}, {Name: "Recipient B", Email: "b@example.test"}}
	reorderedLocal := []EmailAddress{{Name: "Recipient B", Email: "b@example.test"}, {Name: "Recipient A", Email: "a@example.test"}}
	if got := adoptRemoteRecipientList(reorderedLocal, reorderedRemoteMixed); got[0].Email != "" || got[1].Email != "b@example.test" {
		t.Fatalf("远程重排列表不应按姓名猜测填充，实际 %+v", got)
	}

	// 4. 目标含未解析条目且来源也有同结构时，只逐项补空不丢条目
	mixedTarget := []EmailAddress{{Name: "Recipient A", Email: ""}, {Name: "Dist List", Email: ""}}
	mixedSource := []EmailAddress{{Name: "Recipient A", Email: "a@example.test"}, {Name: "Dist List", Email: ""}}
	if got := mergeSiblingRecipientList(mixedTarget, mixedSource); len(got) != 2 || got[0].Email != "a@example.test" || got[1].Name != "Dist List" || got[1].Email != "" {
		t.Fatalf("逐项补空应保留通讯组条目并补上唯一已知邮箱，实际 %+v", got)
	}
}

func TestPartialLookupFailureNotMaskedBySiblingCooldownAndCompleteSuppressesWarning(t *testing.T) {
	var failDirectory atomic.Bool
	var resolveCalls atomic.Int64
	failDirectory.Store(true)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		req := string(raw)
		w.Header().Set("Content-Type", "text/xml; charset=utf-8")
		if strings.Contains(req, "<m:GetItem") {
			if strings.Contains(req, `Id="ews-inbox-fail"`) {
				writeRecipientItem(w,
					`<Subject>冷却与失败区分</Subject>`+
						`<InternetMessageId>&lt;cooldown-mid@example.org&gt;</InternetMessageId>`+
						`<ConversationId Id="conv-cooldown"/>`+
						`<From><Mailbox><Name>Sender A</Name><EmailAddress>sender@example.test</EmailAddress></Mailbox></From>`+
						`<Body BodyType="Text">正文</Body>`+
						`<ToRecipients>`+
						`<Mailbox><Name>Recipient A</Name><EmailAddress>a@example.test</EmailAddress></Mailbox>`+
						`<Mailbox><Name>Dist List</Name><RoutingType>EX</RoutingType><EmailAddress>/o=Test/cn=DL</EmailAddress></Mailbox>`+
						`</ToRecipients>`,
				)
				return
			}
			if strings.Contains(req, `Id="ews-inbox-complete-local"`) {
				writeRecipientItem(w,
					`<Subject>本地已完整</Subject>`+
						`<InternetMessageId>&lt;complete-mid@example.org&gt;</InternetMessageId>`+
						`<ConversationId Id="conv-complete"/>`+
						`<From><Mailbox><Name>Sender A</Name><EmailAddress>sender@example.test</EmailAddress></Mailbox></From>`+
						`<Body BodyType="Text">完整正文</Body>`+
						`<ToRecipients>`+
						`<Mailbox><Name>Recipient A</Name><RoutingType>EX</RoutingType><EmailAddress>/o=Test/cn=UserA</EmailAddress></Mailbox>`+
						`</ToRecipients>`,
				)
				return
			}
		}
		if strings.Contains(req, "<m:ResolveNames") {
			resolveCalls.Add(1)
			if failDirectory.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			_, _ = io.WriteString(w, `<Envelope><Body><ResolveNamesResponse><ResponseMessages><ResolveNamesResponseMessage ResponseClass="Success"><ResolutionSet><Resolution><Mailbox><EmailAddress>dl@example.test</EmailAddress><RoutingType>SMTP</RoutingType></Mailbox></Resolution></ResolutionSet></ResolveNamesResponseMessage></ResponseMessages></ResolveNamesResponse></Body></Envelope>`)
			return
		}
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer server.Close()

	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	creds := newCredentialStoreWithBackend(newMemorySecretBackend())
	acc := Account{
		ID:       "acc-cooldown",
		Label:    "公司 EWS",
		Email:    "me@example.test",
		Provider: ProviderExchangeEWS,
		Endpoint: server.URL + "/EWS/Exchange.asmx",
		AuthMode: string(EWSAuthBasic),
		Username: "me@example.test",
	}
	_ = store.UpsertAccount(acc)
	_ = creds.SaveAccountSecret(acc.ID, AccountSecret{AuthMode: "basic", Username: "me@example.test", Password: "p"})
	inbox := Folder{ID: folderLocalID(acc.ID, "inbox"), AccountID: acc.ID, RemoteID: "inbox", DisplayName: "收件箱", FolderType: "inbox"}
	sub := Folder{ID: folderLocalID(acc.ID, "sub"), AccountID: acc.ID, RemoteID: "sub", DisplayName: "Subfolder", FolderType: "custom"}
	_ = store.UpsertFolders([]Folder{inbox, sub})

	now := time.Now().UnixMilli()
	subMsg := MessageSummary{
		ID:                messageLocalID(acc.ID, "ews-sub-checked"),
		AccountID:         acc.ID,
		FolderID:          sub.ID,
		RemoteID:          "ews-sub-checked",
		ConversationID:    "conv-cooldown",
		InternetMessageID: "<cooldown-mid@example.org>",
		Subject:           "冷却与失败区分",
		SenderEmail:       "sender@example.test",
		To:                []EmailAddress{{Name: "Recipient A", Email: "a@example.test"}, {Name: "Dist List", Email: ""}},
		ReceivedAt:        now,
	}
	inboxFailMsg := MessageSummary{
		ID:                messageLocalID(acc.ID, "ews-inbox-fail"),
		AccountID:         acc.ID,
		FolderID:          inbox.ID,
		RemoteID:          "ews-inbox-fail",
		ConversationID:    "conv-cooldown",
		InternetMessageID: "<cooldown-mid@example.org>",
		Subject:           "冷却与失败区分",
		SenderEmail:       "sender@example.test",
		To:                []EmailAddress{{Name: "Recipient A", Email: ""}, {Name: "Dist List", Email: ""}},
		ReceivedAt:        now,
	}
	completeMsg := MessageSummary{
		ID:                messageLocalID(acc.ID, "ews-inbox-complete-local"),
		AccountID:         acc.ID,
		FolderID:          inbox.ID,
		RemoteID:          "ews-inbox-complete-local",
		ConversationID:    "conv-complete",
		InternetMessageID: "<complete-mid@example.org>",
		Subject:           "本地已完整",
		SenderEmail:       "sender@example.test",
		To:                []EmailAddress{{Name: "Recipient A", Email: "a@example.test"}},
		ReceivedAt:        now,
	}
	if err := store.UpsertMessageSummaries([]MessageSummary{subMsg, inboxFailMsg, completeMsg}); err != nil {
		t.Fatal(err)
	}
	_ = store.SaveCachedBody(subMsg.ID, "text", "", "子文件夹正文", 200)
	checked23hAgo := time.Now().Add(-23 * time.Hour).UnixMilli()
	if _, err := store.db.Exec(`UPDATE message_bodies SET recipients_checked_at = ? WHERE message_id = ?`, checked23hAgo, subMsg.ID); err != nil {
		t.Fatal(err)
	}

	svc := &MailService{store: store, creds: creds, ewsClient: newEWSClient(server.Client().Transport)}

	// 反例 A：另一个副本 23h 前曾检查，但本次未缓存副本目录查询失败且仍缺通讯组邮箱 -> 必须警告、不写冷却、不刷新旧副本时间
	dFail, err := svc.GetMessageDetail(context.Background(), inboxFailMsg.ID)
	if err != nil {
		t.Fatalf("打开邮件失败：%v", err)
	}
	if dFail.RecipientWarning == "" {
		t.Fatalf("目录解析临时失败且仍缺邮箱时不能被另一副本冷却掩盖，应显示警告")
	}
	if store.recipientsRecentlyChecked(inboxFailMsg.ID) {
		t.Fatalf("临时失败后不应记录冷却时间")
	}
	var subCheckedAfter int64
	_ = store.db.QueryRow(`SELECT recipients_checked_at FROM message_bodies WHERE message_id = ?`, subMsg.ID).Scan(&subCheckedAfter)
	if subCheckedAfter != checked23hAgo {
		t.Fatalf("临时失败不得刷新既有副本的检查时间，期望 %d 实际 %d", checked23hAgo, subCheckedAfter)
	}

	// 反例 B：本地已具备完整邮箱时，即使本次目录失败且未进入副本合并分支，也不得误报警告
	dComplete, err := svc.GetMessageDetail(context.Background(), completeMsg.ID)
	if err != nil {
		t.Fatalf("打开本地已完整邮件失败：%v", err)
	}
	if dComplete.RecipientWarning != "" || len(dComplete.To) != 1 || dComplete.To[0].Email != "a@example.test" {
		t.Fatalf("全部收件人已有有效地址时不应触发多余告警，实际 warning=%q To=%+v", dComplete.RecipientWarning, dComplete.To)
	}

	// 反例 A2：目录服务恢复后，显式重试同一封邮件不得被另一副本冷却拦截，必须发起新请求并补齐地址
	failDirectory.Store(false)
	beforeRetryResolveCalls := resolveCalls.Load()
	dRetry, err := svc.GetMessageDetail(context.Background(), inboxFailMsg.ID)
	if err != nil {
		t.Fatalf("显式重试打开邮件失败：%v", err)
	}
	if resolveCalls.Load() <= beforeRetryResolveCalls {
		t.Fatalf("上次临时失败后显式重试被副本冷却拦截，未触发目录请求")
	}
	if dRetry.RecipientWarning != "" || len(dRetry.To) != 2 || dRetry.To[0].Email != "a@example.test" || dRetry.To[1].Email != "dl@example.test" {
		t.Fatalf("重试补齐后应消除告警并保留全部收件人地址，实际 warning=%q To=%+v", dRetry.RecipientWarning, dRetry.To)
	}
	if !store.recipientsRecentlyChecked(inboxFailMsg.ID) {
		t.Fatalf("重试补齐全部地址后应记录当前邮件检查冷却时间")
	}
}

func TestDisplayNameWithAtSignDoesNotBreakDisplayToProtection(t *testing.T) {
	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	acc := Account{ID: "acc-at-name", Label: "测试 EWS", Email: "me@example.test", Provider: ProviderExchangeEWS, Endpoint: "https://mail.example.test/EWS/Exchange.asmx"}
	_ = store.UpsertAccount(acc)
	inbox := Folder{ID: folderLocalID(acc.ID, "inbox"), AccountID: acc.ID, RemoteID: "inbox", DisplayName: "收件箱", FolderType: "inbox"}
	_ = store.UpsertFolders([]Folder{inbox})

	now := time.Now().UnixMilli()
	msg := MessageSummary{
		ID:                messageLocalID(acc.ID, "at-name-1"),
		AccountID:         acc.ID,
		FolderID:          inbox.ID,
		RemoteID:          "at-name-1",
		ConversationID:    "conv-at",
		InternetMessageID: "<at-name@example.org>",
		Subject:           "显示名含 @ 保护",
		SenderEmail:       "sender@example.test",
		To:                []EmailAddress{{Name: "ops@team", Email: "ops@example.test"}},
		Cc:                []EmailAddress{{Name: "cc@group", Email: "cc@example.test"}},
		ReceivedAt:        now,
	}
	if err := store.UpsertMessageSummaries([]MessageSummary{msg}); err != nil {
		t.Fatal(err)
	}

	// DisplayTo 名称里含有 @ 但 email 为空时，严禁通过 LIKE '%@%' 绕过 #32 保护并覆盖已回填地址
	emptyEmailWithAtInName := msg
	emptyEmailWithAtInName.To = []EmailAddress{{Name: "ops@team", Email: ""}}
	emptyEmailWithAtInName.Cc = []EmailAddress{{Name: "cc@group", Email: ""}}
	for _, fn := range []func([]MessageSummary) error{
		store.UpsertMessageSummaries,
		func(m []MessageSummary) error { return store.UpsertMessageSummariesDual(m, false) },
		func(m []MessageSummary) error { return store.UpsertMessageSummariesDual(m, true) },
	} {
		if err := fn([]MessageSummary{emptyEmailWithAtInName}); err != nil {
			t.Fatal(err)
		}
		got, _ := store.GetMessageSummary(msg.ID)
		if len(got.To) != 1 || got.To[0].Email != "ops@example.test" || len(got.Cc) != 1 || got.Cc[0].Email != "cc@example.test" {
			t.Fatalf("DisplayTo 仅名称含 @ 时不应覆盖已有邮箱，实际 To=%+v Cc=%+v", got.To, got.Cc)
		}
	}

	// 反过来：旧记录仅有含 @ 的显示名（实际无邮箱）时，收到真实邮箱必须能正常更新
	msgNoEmail := MessageSummary{
		ID:                messageLocalID(acc.ID, "at-name-2"),
		AccountID:         acc.ID,
		FolderID:          inbox.ID,
		RemoteID:          "at-name-2",
		ConversationID:    "conv-at-2",
		InternetMessageID: "<at-name-2@example.org>",
		Subject:           "无邮箱含 @ 显示名更新",
		SenderEmail:       "sender@example.test",
		To:                []EmailAddress{{Name: "ops@team", Email: ""}},
		Cc:                []EmailAddress{{Name: "cc@group", Email: ""}},
		ReceivedAt:        now,
	}
	if err := store.UpsertMessageSummaries([]MessageSummary{msgNoEmail}); err != nil {
		t.Fatal(err)
	}
	resolved := msgNoEmail
	resolved.To = []EmailAddress{{Name: "ops@team", Email: "ops@example.test"}}
	resolved.Cc = []EmailAddress{{Name: "cc@group", Email: "cc@example.test"}}
	if err := store.UpsertMessageSummariesDual([]MessageSummary{resolved}, false); err != nil {
		t.Fatal(err)
	}
	got2, _ := store.GetMessageSummary(msgNoEmail.ID)
	if len(got2.To) != 1 || got2.To[0].Email != "ops@example.test" || len(got2.Cc) != 1 || got2.Cc[0].Email != "cc@example.test" {
		t.Fatalf("显示名含 @ 但无实际邮箱的旧记录应允许被真实邮箱更新，实际 To=%+v Cc=%+v", got2.To, got2.Cc)
	}
}

func TestSingleColumnCcBackfillAndBothArrivalOrders(t *testing.T) {
	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	acc := Account{ID: "acc-cc-order", Label: "测试 EWS", Email: "me@example.test", Provider: ProviderExchangeEWS, Endpoint: "https://mail.example.test/EWS/Exchange.asmx"}
	_ = store.UpsertAccount(acc)
	inbox := Folder{ID: folderLocalID(acc.ID, "inbox"), AccountID: acc.ID, RemoteID: "inbox", DisplayName: "收件箱", FolderType: "inbox"}
	sub := Folder{ID: folderLocalID(acc.ID, "sub"), AccountID: acc.ID, RemoteID: "sub", DisplayName: "Subfolder", FolderType: "custom"}
	_ = store.UpsertFolders([]Folder{inbox, sub})

	now := time.Now().UnixMilli()

	// 到达顺序 1：先简后全（收件箱先入库且 To 有效但 Cc 为空，后入库的子文件夹完整摘要需反向补齐收件箱 Cc）
	inboxFirst := MessageSummary{
		ID:                messageLocalID(acc.ID, "cc-order-1-inbox"),
		AccountID:         acc.ID,
		FolderID:          inbox.ID,
		RemoteID:          "cc-order-1-inbox",
		ConversationID:    "conv-cc-1",
		InternetMessageID: "<cc-order-1@example.org>",
		Subject:           "先简后全单列抄送",
		SenderEmail:       "sender@example.test",
		To:                []EmailAddress{{Name: "Recipient A", Email: "a@example.test"}},
		Cc:                nil,
		ReceivedAt:        now,
	}
	subLater := MessageSummary{
		ID:                messageLocalID(acc.ID, "cc-order-1-sub"),
		AccountID:         acc.ID,
		FolderID:          sub.ID,
		RemoteID:          "cc-order-1-sub",
		ConversationID:    "conv-cc-1",
		InternetMessageID: "<cc-order-1@example.org>",
		Subject:           "先简后全单列抄送",
		SenderEmail:       "sender@example.test",
		To:                []EmailAddress{{Name: "Recipient A", Email: "a@example.test"}},
		Cc:                []EmailAddress{{Name: "Cc User A", Email: "cc@example.test"}},
		ReceivedAt:        now,
	}
	if err := store.UpsertMessageSummaries([]MessageSummary{inboxFirst}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertMessageSummariesDual([]MessageSummary{subLater}, false); err != nil {
		t.Fatal(err)
	}
	gotInboxFirst, _ := store.GetMessageSummary(inboxFirst.ID)
	if len(gotInboxFirst.Cc) != 1 || gotInboxFirst.Cc[0].Email != "cc@example.test" {
		t.Fatalf("先简后全到达顺序下，后到完整副本应补齐既有副本缺失的 Cc，实际 %+v", gotInboxFirst.Cc)
	}

	// 到达顺序 2：先全后简（子文件夹先入库完整 To+Cc，收件箱后入库时 To 有效而 Cc 为空，入库与缓存详情均应补齐 Cc）
	subFirst := MessageSummary{
		ID:                messageLocalID(acc.ID, "cc-order-2-sub"),
		AccountID:         acc.ID,
		FolderID:          sub.ID,
		RemoteID:          "cc-order-2-sub",
		ConversationID:    "conv-cc-2",
		InternetMessageID: "<cc-order-2@example.org>",
		Subject:           "先全后简单列抄送",
		SenderEmail:       "sender@example.test",
		To:                []EmailAddress{{Name: "Recipient A", Email: "a@example.test"}},
		Cc:                []EmailAddress{{Name: "Cc User B", Email: "cc-b@example.test"}},
		ReceivedAt:        now,
	}
	inboxLater := MessageSummary{
		ID:                messageLocalID(acc.ID, "cc-order-2-inbox"),
		AccountID:         acc.ID,
		FolderID:          inbox.ID,
		RemoteID:          "cc-order-2-inbox",
		ConversationID:    "conv-cc-2",
		InternetMessageID: "<cc-order-2@example.org>",
		Subject:           "先全后简单列抄送",
		SenderEmail:       "sender@example.test",
		To:                []EmailAddress{{Name: "Recipient A", Email: "a@example.test"}},
		Cc:                nil,
		ReceivedAt:        now,
	}
	if err := store.UpsertMessageSummariesDual([]MessageSummary{subFirst}, true); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertMessageSummaries([]MessageSummary{inboxLater}); err != nil {
		t.Fatal(err)
	}
	gotInboxLater, _ := store.GetMessageSummary(inboxLater.ID)
	if len(gotInboxLater.Cc) != 1 || gotInboxLater.Cc[0].Email != "cc-b@example.test" {
		t.Fatalf("先全后简到达顺序下，后到收件箱副本应立即补齐 Cc，实际 %+v", gotInboxLater.Cc)
	}

	// 历史缓存正文场景：收件箱缓存正文存在、To 完整而 Cc 为空，打开详情时应从可靠副本补齐 Cc（无需网络）
	if _, err := store.db.Exec(`UPDATE messages SET cc_json = '[]' WHERE id = ?`, inboxLater.ID); err != nil {
		t.Fatal(err)
	}
	_ = store.SaveCachedBody(inboxLater.ID, "text", "", "缓存正文", 200)
	svc := &MailService{store: store}
	dCached, err := svc.GetMessageDetail(context.Background(), inboxLater.ID)
	if err != nil {
		t.Fatalf("打开缓存详情失败：%v", err)
	}
	if dCached.RecipientWarning != "" || len(dCached.Cc) != 1 || dCached.Cc[0].Email != "cc-b@example.test" {
		t.Fatalf("命中缓存正文时缺失的单列 Cc 应从跨文件夹副本补齐，实际 warning=%q Cc=%+v", dCached.RecipientWarning, dCached.Cc)
	}
}

func TestDualTransportSameFolderWeakMatchPreservesCachedDetailAndAddresses(t *testing.T) {
	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	acc := Account{
		ID:       "acc-dual-guard",
		Label:    "测试账号",
		Email:    "me@example.test",
		Provider: ProviderExchangeEWS,
		Endpoint: "https://mail.example.test/EWS/Exchange.asmx",
	}
	_ = store.UpsertAccount(acc)
	inbox := Folder{ID: folderLocalID(acc.ID, "inbox"), AccountID: acc.ID, RemoteID: "inbox", DisplayName: "收件箱", FolderType: "inbox"}
	_ = store.UpsertFolders([]Folder{inbox})

	baseTime := time.Now().UnixMilli()
	svc := &MailService{store: store}

	cases := []struct {
		name    string
		ewsID   string
		ewsMID  string
		ewsGUID string
		easID   string
		easMID  string
		easGUID string
	}{
		{
			name:    "缺 Message-ID 的同目录弱匹配",
			ewsID:   "ews-no-mid",
			ewsMID:  "",
			ewsGUID: "11111111111111111111111111111101",
			easID:   "eas-no-mid",
			easMID:  "",
			easGUID: "22222222222222222222222222222201",
		},
		{
			name:    "明确不同 Message-ID 的同目录弱匹配",
			ewsID:   "ews-diff-mid",
			ewsMID:  "<ews-unique@example.org>",
			ewsGUID: "11111111111111111111111111111102",
			easID:   "eas-diff-mid",
			easMID:  "<eas-other@example.org>",
			easGUID: "22222222222222222222222222222202",
		},
		{
			name:    "同目录重号 Message-ID 但不同 GUID 与冲突收件人",
			ewsID:   "ews-same-mid",
			ewsMID:  "<shared-same-mid@example.org>",
			ewsGUID: "11111111111111111111111111111103",
			easID:   "eas-same-mid",
			easMID:  "<shared-same-mid@example.org>",
			easGUID: "22222222222222222222222222222203",
		},
	}

	for idx, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t0 := baseTime + int64(idx)*100_000
			ewsMsg := MessageSummary{
				ID:                messageLocalID(acc.ID, tc.ewsID),
				AccountID:         acc.ID,
				FolderID:          inbox.ID,
				RemoteID:          tc.ewsID,
				ConversationGUID:  tc.ewsGUID,
				ConversationID:    tc.ewsGUID,
				InternetMessageID: tc.ewsMID,
				Subject:           "双通道同主题对照",
				SenderName:        "Sender A",
				SenderEmail:       "sender@example.test",
				To:                []EmailAddress{{Name: "Recipient A", Email: "a@example.test"}},
				Cc:                []EmailAddress{{Name: "Cc A", Email: "ca@example.test"}},
				ReceivedAt:        t0,
			}
			if err := store.UpsertMessageSummariesDual([]MessageSummary{ewsMsg}, false); err != nil {
				t.Fatal(err)
			}
			origBody := fmt.Sprintf("原始EWS正文-%d", idx)
			if err := store.SaveCachedBody(ewsMsg.ID, "text", "", origBody, 200); err != nil {
				t.Fatal(err)
			}

			// 同一文件夹、同发件人同主题、相差 1 秒、不同会话 GUID 与不同 To/Cc 的另一封邮件通过 EAS 通道写入
			easMsg := MessageSummary{
				ID:                messageLocalID(acc.ID, tc.easID),
				AccountID:         acc.ID,
				FolderID:          inbox.ID,
				RemoteID:          tc.easID,
				ConversationGUID:  tc.easGUID,
				ConversationID:    tc.easGUID,
				InternetMessageID: tc.easMID,
				Subject:           "双通道同主题对照",
				SenderName:        "Sender A",
				SenderEmail:       "sender@example.test",
				To:                []EmailAddress{{Name: "Recipient B", Email: "b@example.test"}},
				Cc:                []EmailAddress{{Name: "Cc B", Email: "cb@example.test"}},
				ReceivedAt:        t0 + 1000,
			}
			if err := store.UpsertMessageSummariesDual([]MessageSummary{easMsg}, true); err != nil {
				t.Fatal(err)
			}

			detail, err := svc.GetMessageDetail(context.Background(), ewsMsg.ID)
			if err != nil {
				t.Fatalf("读取详情失败：%v", err)
			}
			if detail.BodyText != origBody || detail.RecipientWarning != "" {
				t.Fatalf("弱匹配不得污染原正文或产生告警，实际 body=%q warning=%q", detail.BodyText, detail.RecipientWarning)
			}
			if len(detail.To) != 1 || detail.To[0].Email != "a@example.test" || len(detail.Cc) != 1 || detail.Cc[0].Email != "ca@example.test" {
				t.Fatalf("同目录弱匹配绝不能覆盖已有有效 To/Cc，实际 To=%+v Cc=%+v", detail.To, detail.Cc)
			}
			if len(detail.SyncedSiblingIDs) != 0 {
				t.Fatalf("同目录不同邮件不得确认 SyncedSiblingIDs，实际 %+v", detail.SyncedSiblingIDs)
			}
		})
	}
}

func TestCrossFolderSiblingConflictBlocksEntirePropagationAndPairwiseCheck(t *testing.T) {
	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	acc := Account{
		ID:       "acc-sibling-guard",
		Label:    "测试账号",
		Email:    "me@example.test",
		Provider: ProviderExchangeEWS,
		Endpoint: "https://mail.example.test/EWS/Exchange.asmx",
	}
	_ = store.UpsertAccount(acc)
	inbox := Folder{ID: folderLocalID(acc.ID, "inbox"), AccountID: acc.ID, RemoteID: "inbox", DisplayName: "收件箱", FolderType: "inbox"}
	sub1 := Folder{ID: folderLocalID(acc.ID, "sub1"), AccountID: acc.ID, RemoteID: "sub1", DisplayName: "Sub1", FolderType: "custom"}
	sub2 := Folder{ID: folderLocalID(acc.ID, "sub2"), AccountID: acc.ID, RemoteID: "sub2", DisplayName: "Sub2", FolderType: "custom"}
	_ = store.UpsertFolders([]Folder{inbox, sub1, sub2})

	now := time.Now().UnixMilli()

	// 场景 A：目标 To 有两名无邮箱显示名，来源 To 仅一名不同显示名且带完整 Cc -> 不得传播 Cc，也不得返回 SyncedSiblingIds
	targetA := MessageSummary{
		ID:                messageLocalID(acc.ID, "conflict-target-a"),
		AccountID:         acc.ID,
		FolderID:          inbox.ID,
		RemoteID:          "conflict-target-a",
		ConversationID:    "conv-conflict-a",
		InternetMessageID: "<conflict-a@example.org>",
		Subject:           "仅显示名冲突测试",
		SenderEmail:       "sender@example.test",
		To:                []EmailAddress{{Name: "Recipient A", Email: ""}, {Name: "Recipient B", Email: ""}},
		Cc:                nil,
		ReceivedAt:        now,
	}
	siblingA := MessageSummary{
		ID:                messageLocalID(acc.ID, "conflict-sib-a"),
		AccountID:         acc.ID,
		FolderID:          sub1.ID,
		RemoteID:          "conflict-sib-a",
		ConversationID:    "conv-conflict-a",
		InternetMessageID: "<conflict-a@example.org>",
		Subject:           "仅显示名冲突测试",
		SenderEmail:       "sender@example.test",
		To:                []EmailAddress{{Name: "Other Name", Email: ""}},
		Cc:                []EmailAddress{{Name: "Cc A", Email: "cc@example.test"}},
		ReceivedAt:        now,
	}
	if err := store.UpsertMessageSummaries([]MessageSummary{targetA, siblingA}); err != nil {
		t.Fatal(err)
	}
	_, syncedA, err := store.HealRecipientsFromSiblings(&targetA)
	if err != nil {
		t.Fatal(err)
	}
	if len(syncedA) != 0 || len(targetA.Cc) != 0 || len(targetA.To) != 2 {
		t.Fatalf("To 列仅显示名冲突时应拒绝整组跨副本传播与 Cc 写入，实际 synced=%+v To=%+v Cc=%+v", syncedA, targetA.To, targetA.Cc)
	}

	// 场景 B：两个候选分别比目标早 5 秒与晚 5 秒（两两相距 10 秒 > 5 秒窗口），候选中任一对存在冲突即整组拒绝
	targetB := MessageSummary{
		ID:                messageLocalID(acc.ID, "pairwise-target-b"),
		AccountID:         acc.ID,
		FolderID:          inbox.ID,
		RemoteID:          "pairwise-target-b",
		ConversationID:    "conv-pairwise-b",
		InternetMessageID: "<pairwise-b@example.org>",
		Subject:           "候选组两两时间差检验",
		SenderEmail:       "sender@example.test",
		To:                []EmailAddress{{Name: "Recipient A", Email: ""}},
		Cc:                nil,
		ReceivedAt:        now,
	}
	sibEarly := MessageSummary{
		ID:                messageLocalID(acc.ID, "pairwise-sib-early"),
		AccountID:         acc.ID,
		FolderID:          sub1.ID,
		RemoteID:          "pairwise-sib-early",
		ConversationID:    "conv-pairwise-b",
		InternetMessageID: "<pairwise-b@example.org>",
		Subject:           "候选组两两时间差检验",
		SenderEmail:       "sender@example.test",
		To:                []EmailAddress{{Name: "Recipient A", Email: "a@example.test"}},
		ReceivedAt:        now - 5000,
	}
	sibLate := MessageSummary{
		ID:                messageLocalID(acc.ID, "pairwise-sib-late"),
		AccountID:         acc.ID,
		FolderID:          sub2.ID,
		RemoteID:          "pairwise-sib-late",
		ConversationID:    "conv-pairwise-b",
		InternetMessageID: "<pairwise-b@example.org>",
		Subject:           "候选组两两时间差检验",
		SenderEmail:       "sender@example.test",
		To:                []EmailAddress{{Name: "Recipient A", Email: "a@example.test"}},
		Cc:                []EmailAddress{{Name: "Cc A", Email: "cc@example.test"}},
		ReceivedAt:        now + 5000,
	}
	if err := store.UpsertMessageSummaries([]MessageSummary{targetB, sibEarly, sibLate}); err != nil {
		t.Fatal(err)
	}
	_, syncedB, err := store.HealRecipientsFromSiblings(&targetB)
	if err != nil {
		t.Fatal(err)
	}
	if len(syncedB) != 0 || targetB.To[0].Email != "" || len(targetB.Cc) != 0 {
		t.Fatalf("候选组两两之间超过 5 秒窗口时应整组拒绝同步，实际 synced=%+v To=%+v Cc=%+v", syncedB, targetB.To, targetB.Cc)
	}
}

func TestFailedRemoteMergePreservesUnresolvedEntriesAndPlaceholderList(t *testing.T) {
	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	acc := Account{ID: "acc-preserve", Label: "测试账号", Email: "me@example.test", Provider: ProviderExchangeEWS, Endpoint: "https://mail.example.test/EWS/Exchange.asmx"}
	_ = store.UpsertAccount(acc)
	inbox := Folder{ID: folderLocalID(acc.ID, "inbox"), AccountID: acc.ID, RemoteID: "inbox", DisplayName: "收件箱", FolderType: "inbox"}
	_ = store.UpsertFolders([]Folder{inbox})

	msg := MessageSummary{
		ID:                messageLocalID(acc.ID, "preserve-1"),
		AccountID:         acc.ID,
		FolderID:          inbox.ID,
		RemoteID:          "preserve-1",
		InternetMessageID: "<preserve-1@example.org>",
		Subject:           "远端失败保留未解析条目",
		SenderEmail:       "sender@example.test",
		To: []EmailAddress{
			{Name: "Recipient A", Email: "a@example.test"},
			{Name: "Dist List", Email: ""},
		},
		ReceivedAt: time.Now().UnixMilli(),
	}
	if err := store.UpsertMessageSummaries([]MessageSummary{msg}); err != nil {
		t.Fatal(err)
	}
	_ = store.SaveCachedBody(msg.ID, "text", "", "正文", 100)

	// Case 1：远端目录失败且只回传了缩水列表（缺少通讯组条目），绝不能通过删项凑完整或写入冷却
	summaryCopy := msg
	_, warning := applyMessageRecipients(store, &summaryCopy, RemoteBodyResult{
		To:                    []EmailAddress{{Name: "Recipient A", Email: "a@example.test"}},
		RecipientLookupFailed: true,
	})
	if warning != recipientFetchWarning {
		t.Fatalf("远端失败保留缺失项时必须显示告警，实际 warning=%q", warning)
	}
	if len(summaryCopy.To) != 2 || summaryCopy.To[1].Name != "Dist List" || summaryCopy.To[1].Email != "" {
		t.Fatalf("不得通过删减缺失项凑完整，实际 To=%+v", summaryCopy.To)
	}
	if store.recipientsRecentlyChecked(msg.ID) {
		t.Fatalf("仍有缺失项且远端失败时不得进入冷却")
	}

	// Case 2：纯占位列表（尚无任何有效邮箱）收到空摘要更新时，绝不能清空原占位列表
	placeholderMsg := MessageSummary{
		ID:                messageLocalID(acc.ID, "preserve-placeholder"),
		AccountID:         acc.ID,
		FolderID:          inbox.ID,
		RemoteID:          "preserve-placeholder",
		InternetMessageID: "<preserve-placeholder@example.org>",
		Subject:           "纯占位保留",
		SenderEmail:       "sender@example.test",
		To: []EmailAddress{
			{Name: "Recipient A", Email: ""},
			{Name: "Dist List", Email: ""},
		},
		Cc:         []EmailAddress{{Name: "Cc A", Email: ""}},
		ReceivedAt: time.Now().UnixMilli(),
	}
	if err := store.UpsertMessageSummaries([]MessageSummary{placeholderMsg}); err != nil {
		t.Fatal(err)
	}
	emptyIncoming := placeholderMsg
	emptyIncoming.To = nil
	emptyIncoming.Cc = nil
	if err := store.UpsertMessageSummariesDual([]MessageSummary{emptyIncoming}, true); err != nil {
		t.Fatal(err)
	}
	gotPlaceholder, _ := store.GetMessageSummary(placeholderMsg.ID)
	if len(gotPlaceholder.To) != 2 || len(gotPlaceholder.Cc) != 1 {
		t.Fatalf("纯占位列表收到空摘要时不得被清空，实际 To=%+v Cc=%+v", gotPlaceholder.To, gotPlaceholder.Cc)
	}
}

func TestConcurrentGetMessageDetailRacePreservesCompletedResult(t *testing.T) {
	var getItemCount atomic.Int32
	req1Started := make(chan struct{})
	releaseReq1 := make(chan struct{})

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		req := string(raw)
		w.Header().Set("Content-Type", "text/xml; charset=utf-8")
		if strings.Contains(req, "<m:GetItem") {
			n := getItemCount.Add(1)
			if n == 1 {
				close(req1Started)
				<-releaseReq1
				// 第 1 个请求晚到且返回 EX 待解析地址，随后 ResolveNames 失败
				writeRecipientItem(w,
					`<Subject>并发竞态测试</Subject>`+
						`<InternetMessageId>&lt;race-1@example.org&gt;</InternetMessageId>`+
						`<ConversationId Id="conv-race"/>`+
						`<From><Mailbox><Name>Sender A</Name><EmailAddress>sender@example.test</EmailAddress></Mailbox></From>`+
						`<Body BodyType="Text">正文内容</Body>`+
						`<ToRecipients><Mailbox><Name>Dist List</Name><RoutingType>EX</RoutingType><EmailAddress>/o=Test/cn=DL</EmailAddress></Mailbox></ToRecipients>`,
				)
				return
			}
			// 第 2 个请求先返回完整 SMTP 地址并成功落库
			writeRecipientItem(w,
				`<Subject>并发竞态测试</Subject>`+
					`<InternetMessageId>&lt;race-1@example.org&gt;</InternetMessageId>`+
					`<ConversationId Id="conv-race"/>`+
					`<From><Mailbox><Name>Sender A</Name><EmailAddress>sender@example.test</EmailAddress></Mailbox></From>`+
					`<Body BodyType="Text">正文内容</Body>`+
					`<ToRecipients><Mailbox><Name>Dist List</Name><EmailAddress>dl@example.test</EmailAddress></Mailbox></ToRecipients>`,
			)
			return
		}
		if strings.Contains(req, "<m:ResolveNames") {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer server.Close()

	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	creds := newCredentialStoreWithBackend(newMemorySecretBackend())
	acc := Account{
		ID:       "acc-race",
		Label:    "公司 EWS",
		Email:    "me@example.test",
		Provider: ProviderExchangeEWS,
		Endpoint: server.URL + "/EWS/Exchange.asmx",
		AuthMode: string(EWSAuthBasic),
		Username: "me@example.test",
	}
	_ = store.UpsertAccount(acc)
	_ = creds.SaveAccountSecret(acc.ID, AccountSecret{AuthMode: "basic", Username: "me@example.test", Password: "p"})
	inbox := Folder{ID: folderLocalID(acc.ID, "inbox"), AccountID: acc.ID, RemoteID: "inbox", DisplayName: "收件箱", FolderType: "inbox"}
	_ = store.UpsertFolders([]Folder{inbox})

	msg := MessageSummary{
		ID:                messageLocalID(acc.ID, "ews-race-item"),
		AccountID:         acc.ID,
		FolderID:          inbox.ID,
		RemoteID:          "ews-race-item",
		ConversationID:    "conv-race",
		InternetMessageID: "<race-1@example.org>",
		Subject:           "并发竞态测试",
		SenderEmail:       "sender@example.test",
		To:                []EmailAddress{{Name: "Dist List", Email: ""}},
		ReceivedAt:        time.Now().UnixMilli(),
	}
	_ = store.UpsertMessageSummaries([]MessageSummary{msg})
	svc := &MailService{store: store, creds: creds, ewsClient: newEWSClient(server.Client().Transport)}

	var wg sync.WaitGroup
	var d1, d2 MessageDetail
	var err1, err2 error

	wg.Add(1)
	go func() {
		defer wg.Done()
		d1, err1 = svc.GetMessageDetail(context.Background(), msg.ID)
	}()

	<-req1Started
	d2, err2 = svc.GetMessageDetail(context.Background(), msg.ID)
	if err2 != nil {
		close(releaseReq1)
		wg.Wait()
		t.Fatalf("第二个请求失败：%v", err2)
	}
	close(releaseReq1)
	wg.Wait()

	if err1 != nil {
		t.Fatalf("第一个请求失败：%v", err1)
	}
	if len(d2.To) != 1 || d2.To[0].Email != "dl@example.test" || d2.RecipientWarning != "" {
		t.Fatalf("先完成请求应拿到完整地址，实际 warning=%q To=%+v", d2.RecipientWarning, d2.To)
	}
	if len(d1.To) != 1 || d1.To[0].Email != "dl@example.test" || d1.RecipientWarning != "" {
		t.Fatalf("晚到失败的请求也必须返回事务内已完成的最新完整结果与无告警，实际 warning=%q To=%+v", d1.RecipientWarning, d1.To)
	}
	if !store.recipientsRecentlyChecked(msg.ID) {
		t.Fatalf("晚到失败请求不得清零先完成请求写入的检查时间")
	}
}

func TestNormalizedMessageIDTabWhitespacePlanAndSearchFieldURI(t *testing.T) {
	// 1. 验证 NBSP、前导 U+0085 与内部 U+FEFF 校验前后端统一拒绝，tab/CRLF 嵌套尖括号保留大小写规范化
	if got := normalizeRecipientSMTPEmail("user\u00a0name@example.test"); got != "" {
		t.Fatalf("含 Unicode 空白的地址必须拒绝，实际 %q", got)
	}
	if got := normalizeRecipientSMTPEmail("\u0085one@example.test"); got != "" || isValidSMTPEnvelopeAddress("\u0085one@example.test") {
		t.Fatalf("含前导 U+0085 控制字符的地址必须拒绝，实际 %q", got)
	}
	if got := normalizeRecipientSMTPEmail("one\ufeff@example.test"); got != "" || isValidSMTPEnvelopeAddress("one\ufeff@example.test") {
		t.Fatalf("含内部 U+FEFF 零宽字符的地址必须拒绝，实际 %q", got)
	}
	if got := normalizeMessageID("\t <Tab-Case@example.ORG> \r\n"); got != "Tab-Case@example.ORG" {
		t.Fatalf("normalizeMessageID 未正确剔除制表符与尖括号或保留大小写，实际 %q", got)
	}

	// 2. 验证 EWS 搜索请求包含 message:InternetMessageId
	var sawSearchMID atomic.Bool
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if strings.Contains(string(raw), `FieldURI="message:InternetMessageId"`) {
			sawSearchMID.Store(true)
		}
		w.Header().Set("Content-Type", "text/xml; charset=utf-8")
		_, _ = io.WriteString(w, `<Envelope><Body><FindItemResponse><ResponseMessages><FindItemResponseMessage ResponseClass="Success"><RootFolder TotalItemsInView="0"><Items/></RootFolder></FindItemResponseMessage></ResponseMessages></FindItemResponse></Body></Envelope>`)
	}))
	defer server.Close()
	client := newEWSClient(server.Client().Transport)
	_, err := client.findEWSByQuery(
		context.Background(),
		"acc-norm",
		server.URL+"/EWS/Exchange.asmx",
		EWSAuthBasic,
		"me@example.test",
		"p",
		"查询关键词",
		10,
		"msgfolderroot",
		"inbox",
	)
	if err != nil || !sawSearchMID.Load() {
		t.Fatalf("EWS 搜索应请求 message:InternetMessageId，err=%v saw=%v", err, sawSearchMID.Load())
	}

	// 3. 验证旧库迁移规范化回填与制表符冲突匹配、以及 EXPLAIN QUERY PLAN 命中双列索引
	dir := t.TempDir()
	store, err := openMailStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	acc := Account{ID: "acc-norm", Label: "测试账号", Email: "me@example.test", Provider: ProviderExchangeEWS}
	_ = store.UpsertAccount(acc)
	inbox := Folder{ID: folderLocalID(acc.ID, "inbox"), AccountID: acc.ID, RemoteID: "inbox", DisplayName: "收件箱", FolderType: "inbox"}
	sub := Folder{ID: folderLocalID(acc.ID, "sub"), AccountID: acc.ID, RemoteID: "sub", DisplayName: "Subfolder", FolderType: "custom"}
	_ = store.UpsertFolders([]Folder{inbox, sub})

	now := time.Now().UnixMilli()
	// 模拟老版本写入：internet_message_id 含制表符且 normalized_message_id 尚未回填，重置迁移标记后重启库验证自动回填
	_, err = store.db.Exec(`INSERT INTO messages (
		id, account_id, folder_id, remote_id, conversation_id, internet_message_id, normalized_message_id,
		subject, sender_name, sender_email, to_json, cc_json, received_at, source
	) VALUES (?, ?, ?, ?, ?, ?, '', ?, ?, ?, ?, ?, ?, 'local')`,
		"legacy-tab-inbox", acc.ID, inbox.ID, "legacy-tab-inbox", "conv-tab", "\t <Tab-Case@example.ORG> \n",
		"制表符规范化主题", "Sender A", "sender@example.test",
		`[{"name":"Recipient A","email":"a@example.test"}]`,
		`[{"name":"Other Cc","email":"other@example.test"}]`,
		now,
	)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = store.db.Exec(`DELETE FROM app_meta WHERE key = 'norm_mid_backfill_v1'`)
	_ = store.Close()

	reopened, err := openMailStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()

	// 同账号跨文件夹另一封有冲突收件人的同规范化 Message-ID 记录（仅 Cc 不同），必须识别到含制表符的旧记录并拒绝同步
	conflictSub := MessageSummary{
		ID:                messageLocalID(acc.ID, "tab-sub"),
		AccountID:         acc.ID,
		FolderID:          sub.ID,
		RemoteID:          "tab-sub",
		ConversationID:    "conv-tab",
		InternetMessageID: "<Tab-Case@example.ORG>",
		Subject:           "制表符规范化主题",
		SenderEmail:       "sender@example.test",
		To:                []EmailAddress{{Name: "Recipient A", Email: ""}},
		Cc:                []EmailAddress{{Name: "Sub Cc", Email: "subcc@example.test"}},
		ReceivedAt:        now,
	}
	_ = reopened.UpsertMessageSummaries([]MessageSummary{conflictSub})
	_, syncedIDs, err := reopened.HealRecipientsFromSiblings(&conflictSub)
	if err != nil {
		t.Fatal(err)
	}
	if len(syncedIDs) != 0 || conflictSub.To[0].Email != "" {
		t.Fatalf("含制表符的冲突记录必须在规范化查询中被准确命中并阻止同步，实际 synced=%+v To=%+v", syncedIDs, conflictSub.To)
	}

	// 验证 EXPLAIN QUERY PLAN 使用两列索引 idx_messages_account_norm_mid 且不包裹 TRIM
	rows, err := reopened.db.Query(
		`EXPLAIN QUERY PLAN SELECT id FROM messages WHERE account_id = ? AND normalized_message_id = ? AND id != ?`,
		acc.ID, "Tab-Case@example.ORG", "x",
	)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var planDetails []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatal(err)
		}
		planDetails = append(planDetails, detail)
	}
	joinedPlan := strings.Join(planDetails, " | ")
	if !strings.Contains(joinedPlan, "idx_messages_account_norm_mid") || strings.Contains(strings.ToUpper(joinedPlan), "TRIM") {
		t.Fatalf("查询计划应直接命中 idx_messages_account_norm_mid 且无 TRIM，实际：%s", joinedPlan)
	}
	t.Logf("EXPLAIN QUERY PLAN: %s", joinedPlan)
}

func isRaceDetectorEnabled() bool {
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		return false
	}
	for _, s := range bi.Settings {
		if s.Key == "-race" && s.Value == "true" {
			return true
		}
	}
	return false
}

func seedAccountMessagesForPerf(t testing.TB, store *MailStore, accID, inboxID string, baseTime int64, total int) []MessageSummary {
	tx, err := store.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	stmt, err := tx.Prepare(`INSERT INTO messages (
		id, account_id, folder_id, remote_id, conversation_id, internet_message_id, normalized_message_id,
		subject, sender_name, sender_email, to_json, cc_json, received_at, source
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'Sender', 'sender@example.test', '[{"name":"Recipient","email":"r@example.test"}]', '[]', ?, 'local')`)
	if err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	defer stmt.Close()

	batch := make([]MessageSummary, 0, 80)
	for i := 0; i < total; i++ {
		rid := fmt.Sprintf("bulk-remote-%05d", i)
		mid := fmt.Sprintf("<bulk-mid-%05d@example.org>", i)
		normMID := normalizeMessageID(mid)
		id := messageLocalID(accID, rid)
		ts := baseTime + int64(i)
		if _, err := stmt.Exec(id, accID, inboxID, rid, fmt.Sprintf("conv-%05d", i), mid, normMID, fmt.Sprintf("Bulk Subject %d", i), ts); err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}
		if i < 80 {
			batch = append(batch, MessageSummary{
				ID:                id,
				AccountID:         accID,
				FolderID:          inboxID,
				RemoteID:          rid,
				ConversationID:    fmt.Sprintf("conv-%05d", i),
				InternetMessageID: mid,
				Subject:           fmt.Sprintf("Bulk Subject %d", i),
				SenderName:        "Sender",
				SenderEmail:       "sender@example.test",
				To:                []EmailAddress{{Name: "Recipient", Email: ""}},
				ReceivedAt:        ts,
			})
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return batch
}

func seedTwentyThousandMessages(t testing.TB, store *MailStore, accID, inboxID string, baseTime int64) []MessageSummary {
	return seedAccountMessagesForPerf(t, store, accID, inboxID, baseTime, 20000)
}

func assertUpsertQueryPlansIndexed(t *testing.T, store *MailStore, accID string, batch []MessageSummary) {
	t.Helper()
	queries := []struct {
		name      string
		sql       string
		args      []any
		wantIndex string
	}{
		{
			name:      "preloadExistingByAccountRemoteTx",
			sql:       `EXPLAIN QUERY PLAN SELECT id, remote_id, to_json, cc_json FROM messages WHERE account_id = ? AND remote_id IN (?, ?)`,
			args:      []any{accID, batch[0].RemoteID, batch[1].RemoteID},
			wantIndex: "sqlite_autoindex_messages_",
		},
		{
			name:      "reconcileUpsertedSiblingsTx_id",
			sql:       `EXPLAIN QUERY PLAN SELECT account_id, normalized_message_id FROM messages WHERE id IN (?, ?) AND normalized_message_id != ''`,
			args:      []any{batch[0].ID, batch[1].ID},
			wantIndex: "sqlite_autoindex_messages_",
		},
		{
			name:      "reconcileUpsertedSiblingsTx_mid",
			sql:       `EXPLAIN QUERY PLAN SELECT m.id, m.account_id, m.folder_id, m.internet_message_id, m.conversation_id, m.conversation_guid, m.subject, m.sender_email, m.to_json, m.cc_json, m.received_at, m.body_cached, COALESCE(b.recipients_checked_at, 0) FROM messages m LEFT JOIN message_bodies b ON b.message_id = m.id WHERE m.account_id = ? AND m.normalized_message_id IN (?, ?)`,
			args:      []any{accID, normalizeMessageID(batch[0].InternetMessageID), normalizeMessageID(batch[1].InternetMessageID)},
			wantIndex: "idx_messages_account_norm_mid",
		},
		{
			name:      "refreshMessagesFTSTx_body",
			sql:       `EXPLAIN QUERY PLAN SELECT body_text FROM message_bodies WHERE message_id = ?`,
			args:      []any{batch[0].ID},
			wantIndex: "sqlite_autoindex_message_bodies_",
		},
	}
	for _, q := range queries {
		rows, err := store.db.Query(q.sql, q.args...)
		if err != nil {
			t.Fatalf("EXPLAIN QUERY PLAN(%s) 失败：%v", q.name, err)
		}
		var plans []string
		for rows.Next() {
			var id, parent, notused int
			var detail string
			if sErr := rows.Scan(&id, &parent, &notused, &detail); sErr != nil {
				rows.Close()
				t.Fatalf("读取 %s 执行计划失败：%v", q.name, sErr)
			}
			plans = append(plans, detail)
		}
		if rErr := rows.Err(); rErr != nil {
			rows.Close()
			t.Fatalf("遍历 %s 执行计划失败：%v", q.name, rErr)
		}
		rows.Close()
		joined := strings.Join(plans, " | ")
		if strings.Contains(strings.ToUpper(joined), "SCAN ") || !strings.Contains(joined, q.wantIndex) {
			t.Fatalf("%s 未命中预期索引 %q 或退化为全表扫描：%s", q.name, q.wantIndex, joined)
		}
	}
}

func TestUpsertBatch80In20kAccountPerformance(t *testing.T) {
	runBatch := func(total int) (*MailStore, []MessageSummary, time.Duration) {
		store, err := openMailStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		acc := Account{ID: "acc-perf", Label: "性能测试账号", Email: "me@example.test", Provider: ProviderExchangeEWS}
		_ = store.UpsertAccount(acc)
		inbox := Folder{ID: folderLocalID(acc.ID, "inbox"), AccountID: acc.ID, RemoteID: "inbox", DisplayName: "收件箱", FolderType: "inbox"}
		_ = store.UpsertFolders([]Folder{inbox})

		baseTime := time.Now().UnixMilli()
		batch := seedAccountMessagesForPerf(t, store, acc.ID, inbox.ID, baseTime, total)
		// 先预热一条无关查询计划编译，避免首次编译干扰 200 vs 20,000 缩放比较
		if err := store.UpsertMessageSummaries(batch[:1]); err != nil {
			_ = store.Close()
			t.Fatal(err)
		}
		start := time.Now()
		if err := store.UpsertMessageSummaries(batch); err != nil {
			_ = store.Close()
			t.Fatal(err)
		}
		return store, batch, time.Since(start)
	}

	smallStore, _, elapsed200 := runBatch(200)
	_ = smallStore.Close()

	largeStore, batch20k, elapsed20k := runBatch(20000)
	defer largeStore.Close()

	assertUpsertQueryPlansIndexed(t, largeStore, "acc-perf", batch20k)

	raceEnabled := isRaceDetectorEnabled()
	maxAbs := 250 * time.Millisecond
	scaleFloor := 50 * time.Millisecond
	if raceEnabled {
		// modernc.org/sqlite 为纯 Go 实现，-race 下存在约 30x 内存插桩开销；
		// 共享 CI 虚机上放宽绝对时间上限，同时结合索引计划与 100 倍数据量缩放校验防 O(N) 退化。
		maxAbs = 2 * time.Second
		scaleFloor = 500 * time.Millisecond
	}
	scaleLimit := elapsed200 * 6
	if scaleLimit < scaleFloor {
		scaleLimit = scaleFloor
	}
	t.Logf("批量重复写入 80 条摘要耗时（race=%v）：200行=%v，20,000行=%v（绝对上限=%v，缩放上限=%v）",
		raceEnabled, elapsed200, elapsed20k, maxAbs, scaleLimit)
	if elapsed20k > maxAbs {
		t.Fatalf("20,000 行批量 upsert 耗时 %v 超过上限 %v", elapsed20k, maxAbs)
	}
	if elapsed20k > scaleLimit {
		t.Fatalf("20,000 行批量 upsert 耗时 %v 相对 200 行耗时 %v 出现异常线性放大（上限 %v）", elapsed20k, elapsed200, scaleLimit)
	}

	// 验证同批次存在重复 (account_id, remote_id) 时，FTS 批量刷新不留重复条目
	dupBatch := []MessageSummary{batch20k[0], batch20k[0]}
	dupBatch[1].Subject = "Bulk Subject 0 Updated"
	if err := largeStore.UpsertMessageSummaries(dupBatch); err != nil {
		t.Fatal(err)
	}
	var ftsCount int
	var ftsSubj string
	if err := largeStore.db.QueryRow(`SELECT COUNT(*), COALESCE(MAX(subject), '') FROM messages_fts WHERE message_id = ?`, batch20k[0].ID).Scan(&ftsCount, &ftsSubj); err != nil || ftsCount != 1 || ftsSubj != dupBatch[1].Subject {
		t.Fatalf("重复摘要批量刷新 FTS 结果异常：count=%d subj=%q err=%v", ftsCount, ftsSubj, err)
	}
}

func BenchmarkUpsertMessageSummaries80In20kAccount(b *testing.B) {
	store, err := openMailStore(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	defer store.Close()

	acc := Account{ID: "acc-bench", Label: "基准测试账号", Email: "me@example.test", Provider: ProviderExchangeEWS}
	_ = store.UpsertAccount(acc)
	inbox := Folder{ID: folderLocalID(acc.ID, "inbox"), AccountID: acc.ID, RemoteID: "inbox", DisplayName: "收件箱", FolderType: "inbox"}
	_ = store.UpsertFolders([]Folder{inbox})

	batch := seedTwentyThousandMessages(b, store, acc.ID, inbox.ID, time.Now().UnixMilli())
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := store.UpsertMessageSummaries(batch); err != nil {
			b.Fatal(err)
		}
	}
}

func seedBaselineD9c99ebDatabase(t *testing.T, dir string, withDirtyRow bool) {
	t.Helper()
	dbPath := filepath.Join(dir, "aura_mail.db")
	db, err := sql.Open("sqlite", dbPath+"?_pragma=journal_mode(WAL)&_pragma=foreign_keys(ON)&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatalf("打开旧库失败：%v", err)
	}
	defer db.Close()

	// 严格复刻 d9c99eb 基线表结构（messages 表不含 normalized_message_id 列，也无 idx_messages_account_norm_mid 索引）
	baselineSchema := `
CREATE TABLE IF NOT EXISTS accounts (
	id TEXT PRIMARY KEY,
	label TEXT NOT NULL,
	email TEXT NOT NULL,
	display_name TEXT NOT NULL DEFAULT '',
	signature TEXT NOT NULL DEFAULT '',
	provider TEXT NOT NULL,
	endpoint TEXT NOT NULL,
	eas_fallback_endpoint TEXT NOT NULL DEFAULT '',
	smtp_endpoint TEXT NOT NULL DEFAULT '',
	tenant_id TEXT NOT NULL DEFAULT '',
	client_id TEXT NOT NULL DEFAULT '',
	auth_mode TEXT NOT NULL,
	username TEXT NOT NULL DEFAULT '',
	color_dot TEXT NOT NULL DEFAULT 'bg-blue-500',
	sync_window_days INTEGER NOT NULL DEFAULT 30,
	max_body_cache_mb INTEGER NOT NULL DEFAULT 200,
	read_only_mode INTEGER NOT NULL DEFAULT 1,
	paused INTEGER NOT NULL DEFAULT 0,
	sync_status TEXT NOT NULL DEFAULT 'idle',
	last_sync_at INTEGER NOT NULL DEFAULT 0,
	last_sync_error TEXT NOT NULL DEFAULT '',
	created_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS folders (
	id TEXT PRIMARY KEY,
	account_id TEXT NOT NULL,
	remote_id TEXT NOT NULL,
	eas_remote_id TEXT NOT NULL DEFAULT '',
	parent_remote_id TEXT NOT NULL DEFAULT '',
	display_name TEXT NOT NULL,
	folder_type TEXT NOT NULL DEFAULT 'custom',
	unread_count INTEGER NOT NULL DEFAULT 0,
	total_count INTEGER NOT NULL DEFAULT 0,
	child_folder_count INTEGER NOT NULL DEFAULT 0,
	next_cursor TEXT NOT NULL DEFAULT '',
	has_more INTEGER NOT NULL DEFAULT 0,
	UNIQUE(account_id, remote_id),
	FOREIGN KEY(account_id) REFERENCES accounts(id) ON DELETE CASCADE
);
CREATE TABLE IF NOT EXISTS messages (
	id TEXT PRIMARY KEY,
	account_id TEXT NOT NULL,
	folder_id TEXT NOT NULL,
	remote_id TEXT NOT NULL,
	eas_remote_id TEXT NOT NULL DEFAULT '',
	conversation_id TEXT NOT NULL DEFAULT '',
	conversation_guid TEXT NOT NULL DEFAULT '',
	internet_message_id TEXT NOT NULL DEFAULT '',
	subject TEXT NOT NULL DEFAULT '',
	sender_name TEXT NOT NULL DEFAULT '',
	sender_email TEXT NOT NULL DEFAULT '',
	to_json TEXT NOT NULL DEFAULT '[]',
	cc_json TEXT NOT NULL DEFAULT '[]',
	received_at INTEGER NOT NULL DEFAULT 0,
	body_preview TEXT NOT NULL DEFAULT '',
	is_read INTEGER NOT NULL DEFAULT 0,
	has_attachments INTEGER NOT NULL DEFAULT 0,
	local_starred INTEGER NOT NULL DEFAULT 0,
	flag_status TEXT NOT NULL DEFAULT '',
	importance TEXT NOT NULL DEFAULT 'normal',
	last_verb TEXT NOT NULL DEFAULT '',
	categories_json TEXT NOT NULL DEFAULT '[]',
	meeting_json TEXT NOT NULL DEFAULT '',
	local_archived INTEGER NOT NULL DEFAULT 0,
	local_snoozed_until TEXT NOT NULL DEFAULT '',
	body_cached INTEGER NOT NULL DEFAULT 0,
	is_automated INTEGER NOT NULL DEFAULT 0,
	source TEXT NOT NULL DEFAULT 'local',
	UNIQUE(account_id, remote_id),
	FOREIGN KEY(account_id) REFERENCES accounts(id) ON DELETE CASCADE,
	FOREIGN KEY(folder_id) REFERENCES folders(id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_messages_account_folder_time ON messages(account_id, folder_id, received_at DESC);
CREATE INDEX IF NOT EXISTS idx_messages_folder_id ON messages(folder_id);
CREATE INDEX IF NOT EXISTS idx_messages_received_at ON messages(received_at DESC);
CREATE TABLE IF NOT EXISTS message_bodies (
	message_id TEXT PRIMARY KEY,
	body_type TEXT NOT NULL DEFAULT 'text',
	body_html TEXT NOT NULL DEFAULT '',
	body_text TEXT NOT NULL DEFAULT '',
	bcc_json TEXT NOT NULL DEFAULT '[]',
	byte_size INTEGER NOT NULL DEFAULT 0,
	last_accessed_at INTEGER NOT NULL DEFAULT 0,
	cache_version INTEGER NOT NULL DEFAULT 0,
	origin_fingerprint TEXT NOT NULL DEFAULT '',
	recipients_checked_at INTEGER NOT NULL DEFAULT 0,
	FOREIGN KEY(message_id) REFERENCES messages(id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_message_bodies_lru ON message_bodies(last_accessed_at ASC);
CREATE TABLE IF NOT EXISTS attachments (
	id TEXT PRIMARY KEY,
	message_id TEXT NOT NULL,
	remote_id TEXT NOT NULL,
	name TEXT NOT NULL,
	content_type TEXT NOT NULL DEFAULT 'application/octet-stream',
	size_bytes INTEGER NOT NULL DEFAULT 0,
	is_inline INTEGER NOT NULL DEFAULT 0,
	content_id TEXT NOT NULL DEFAULT '',
	content_location TEXT NOT NULL DEFAULT '',
	local_path TEXT NOT NULL DEFAULT '',
	UNIQUE(message_id, remote_id),
	FOREIGN KEY(message_id) REFERENCES messages(id) ON DELETE CASCADE
);
CREATE TABLE IF NOT EXISTS local_drafts (
	id TEXT PRIMARY KEY,
	account_id TEXT NOT NULL DEFAULT '',
	reply_to_message_id TEXT NOT NULL DEFAULT '',
	to_addr TEXT NOT NULL DEFAULT '',
	cc_addr TEXT NOT NULL DEFAULT '',
	bcc_addr TEXT NOT NULL DEFAULT '',
	subject TEXT NOT NULL DEFAULT '',
	body TEXT NOT NULL DEFAULT '',
	remote_id TEXT NOT NULL DEFAULT '',
	synced_to_server INTEGER NOT NULL DEFAULT 0,
	updated_at INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS app_meta (key TEXT PRIMARY KEY, value TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS contact_profiles (email TEXT PRIMARY KEY);
CREATE TABLE IF NOT EXISTS category_presets (account_id TEXT NOT NULL, name TEXT NOT NULL, color TEXT NOT NULL DEFAULT 'blue', PRIMARY KEY(account_id, name));
CREATE TABLE IF NOT EXISTS message_ai_meta (message_id TEXT PRIMARY KEY);
CREATE VIRTUAL TABLE IF NOT EXISTS messages_fts USING fts5(message_id UNINDEXED, account_id UNINDEXED, subject, sender_name, sender_email, body_preview, body_text);
`
	if _, err := db.Exec(baselineSchema); err != nil {
		t.Fatalf("写入基线结构失败：%v", err)
	}
	if withDirtyRow {
		now := time.Now().UnixMilli()
		if _, err := db.Exec(`INSERT INTO accounts (id, label, email, provider, endpoint, auth_mode, created_at) VALUES ('acc-old', '旧账号', 'me@example.test', 'exchange_ews', 'https://mail.example.test/EWS/Exchange.asmx', 'basic', ?)`, now); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO folders (id, account_id, remote_id, display_name, folder_type) VALUES ('f-old-inbox', 'acc-old', 'inbox', '收件箱', 'inbox'), ('f-old-sub', 'acc-old', 'sub', 'Sub', 'custom')`); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO messages (
			id, account_id, folder_id, remote_id, conversation_id, conversation_guid, internet_message_id,
			subject, sender_name, sender_email, to_json, cc_json, received_at, source
		) VALUES (?, 'acc-old', 'f-old-inbox', 'r-old-1', 'conv-old', '11111111111111111111111111111111', ?, '旧库迁移主题', 'Sender A', 'sender@example.test', ?, ?, ?, 'local')`,
			"msg-old-1", "\t <Legacy-Old@example.ORG> \n",
			`[{"name":"Recipient A","email":"a@example.test"}]`,
			`[{"name":"Cc A","email":"ca@example.test"}]`,
			now,
		); err != nil {
			t.Fatal(err)
		}
	}
}

func TestLegacyBaselineSchemaUpgradeWithoutNormalizedMIDColumn(t *testing.T) {
	// 1. 空白基线旧库升级并连续打开两次
	emptyDir := t.TempDir()
	seedBaselineD9c99ebDatabase(t, emptyDir, false)
	for round := 1; round <= 2; round++ {
		st, err := openMailStore(emptyDir)
		if err != nil {
			t.Fatalf("空白基线旧库第 %d 次打开失败：%v", round, err)
		}
		_ = st.Close()
	}

	// 2. 有数据且含脏 Message-ID 的基线旧库升级并连续打开两次
	dataDir := t.TempDir()
	seedBaselineD9c99ebDatabase(t, dataDir, true)
	for round := 1; round <= 2; round++ {
		st, err := openMailStore(dataDir)
		if err != nil {
			t.Fatalf("含数据基线旧库第 %d 次打开失败：%v", round, err)
		}
		if round == 2 {
			var normMID string
			if err := st.db.QueryRow(`SELECT normalized_message_id FROM messages WHERE id = 'msg-old-1'`).Scan(&normMID); err != nil {
				_ = st.Close()
				t.Fatalf("读取回填 normalized_message_id 失败：%v", err)
			}
			if normMID != "Legacy-Old@example.ORG" {
				_ = st.Close()
				t.Fatalf("旧库升级后 normalized_message_id 回填错误，期望 Legacy-Old@example.ORG 实际 %q", normMID)
			}
		}
		_ = st.Close()
	}
}

func TestConflictBypassPathsDisplayNameOnlyAndEASStableKeyCollision(t *testing.T) {
	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	acc := Account{ID: "acc-bypass", Label: "测试账号", Email: "me@example.test", Provider: ProviderExchangeEWS}
	_ = store.UpsertAccount(acc)
	inbox := Folder{ID: folderLocalID(acc.ID, "inbox"), AccountID: acc.ID, RemoteID: "inbox", DisplayName: "收件箱", FolderType: "inbox"}
	_ = store.UpsertFolders([]Folder{inbox})

	now := time.Now().UnixMilli()

	// 路径 A：同目录相隔 1 秒，缺 Message-ID 与 GUID，原 To 仅显示名、来件带不同显示名 To 与新 Cc -> 不得替换也不得混入 Cc
	origOnlyName := MessageSummary{
		ID:          messageLocalID(acc.ID, "path-a-orig"),
		AccountID:   acc.ID,
		FolderID:    inbox.ID,
		RemoteID:    "path-a-orig",
		Subject:     "仅显示名弱匹配冲突",
		SenderEmail: "sender@example.test",
		To:          []EmailAddress{{Name: "Recipient A", Email: ""}},
		ReceivedAt:  now,
	}
	if err := store.UpsertMessageSummariesDual([]MessageSummary{origOnlyName}, false); err != nil {
		t.Fatal(err)
	}
	conflictOnlyName := MessageSummary{
		AccountID:   acc.ID,
		FolderID:    inbox.ID,
		EASRemoteID: "17:10",
		Subject:     "仅显示名弱匹配冲突",
		SenderEmail: "sender@example.test",
		To:          []EmailAddress{{Name: "Recipient B", Email: ""}},
		Cc:          []EmailAddress{{Name: "Cc A", Email: "ca@example.test"}},
		ReceivedAt:  now + 1000,
	}
	if err := store.UpsertMessageSummariesDual([]MessageSummary{conflictOnlyName}, true); err != nil {
		t.Fatal(err)
	}
	gotOrig, _ := store.GetMessageSummary(origOnlyName.ID)
	if len(gotOrig.To) != 1 || gotOrig.To[0].Name != "Recipient A" || len(gotOrig.Cc) != 0 {
		t.Fatalf("仅显示名冲突时不得替换原名单或混入抄送，实际 To=%+v Cc=%+v", gotOrig.To, gotOrig.Cc)
	}

	// 路径 B：两条 EAS 条目同秒、同发件人同主题、无 Message-ID 和 GUID、To 有效且互相冲突 -> 稳定键不得碰撞 ON CONFLICT 覆盖
	tSameSec := (now/1000)*1000 + 200
	easA := MessageSummary{
		AccountID:   acc.ID,
		FolderID:    inbox.ID,
		EASRemoteID: "17:20",
		Subject:     "同秒 EAS 稳定键消歧",
		SenderEmail: "sender@example.test",
		To:          []EmailAddress{{Name: "Recipient A", Email: "a@example.test"}},
		ReceivedAt:  tSameSec,
	}
	easB := MessageSummary{
		AccountID:   acc.ID,
		FolderID:    inbox.ID,
		EASRemoteID: "17:21",
		Subject:     "同秒 EAS 稳定键消歧",
		SenderEmail: "sender@example.test",
		To:          []EmailAddress{{Name: "Recipient B", Email: "b@example.test"}},
		ReceivedAt:  tSameSec + 100,
	}
	stored, err := store.UpsertMessageSummariesDualIdentities([]MessageSummary{easA, easB}, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(stored) != 2 || stored[0].ID == "" || stored[1].ID == "" || stored[0].ID == stored[1].ID {
		t.Fatalf("同秒冲突的两条 EAS 邮件必须消歧为不同本地 ID，实际 %+v", stored)
	}
	gotA, _ := store.GetMessageSummary(stored[0].ID)
	gotB, _ := store.GetMessageSummary(stored[1].ID)
	if gotA.To[0].Email != "a@example.test" || gotB.To[0].Email != "b@example.test" {
		t.Fatalf("同秒稳定键碰撞不得覆盖前者有效地址，gotA=%+v gotB=%+v", gotA.To, gotB.To)
	}
}

func TestApplyMessageRecipientsTxPropagatesPostWriteRecipientsOnly(t *testing.T) {
	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	acc := Account{ID: "acc-postwrite", Label: "测试账号", Email: "me@example.test", Provider: ProviderExchangeEWS}
	_ = store.UpsertAccount(acc)
	inbox := Folder{ID: folderLocalID(acc.ID, "inbox"), AccountID: acc.ID, RemoteID: "inbox", DisplayName: "收件箱", FolderType: "inbox"}
	sub := Folder{ID: folderLocalID(acc.ID, "sub"), AccountID: acc.ID, RemoteID: "sub", DisplayName: "Sub", FolderType: "custom"}
	_ = store.UpsertFolders([]Folder{inbox, sub})

	now := time.Now().UnixMilli()
	msgInbox := MessageSummary{
		ID:                messageLocalID(acc.ID, "pw-inbox"),
		AccountID:         acc.ID,
		FolderID:          inbox.ID,
		RemoteID:          "pw-inbox",
		ConversationID:    "conv-pw",
		ConversationGUID:  "11111111111111111111111111111199",
		InternetMessageID: "<pw-mid@example.org>",
		Subject:           "写后传播校验",
		SenderEmail:       "sender@example.test",
		To:                []EmailAddress{{Name: "Recipient A", Email: ""}},
		ReceivedAt:        now,
	}
	msgSub := msgInbox
	msgSub.ID = messageLocalID(acc.ID, "pw-sub")
	msgSub.FolderID = sub.ID
	msgSub.RemoteID = "pw-sub"
	if err := store.UpsertMessageSummaries([]MessageSummary{msgInbox, msgSub}); err != nil {
		t.Fatal(err)
	}
	_ = store.SaveCachedBody(msgInbox.ID, "text", "", "正文1", 10)
	_ = store.SaveCachedBody(msgSub.ID, "text", "", "正文2", 10)

	// 一侧写后变为不同的 To（Recipient B）与新增 Cc：传播必须基于写后最终结果判冲突并整组拒绝
	_, _, _, syncedIDs, err := store.ApplyMessageRecipientsTx(
		msgInbox.ID,
		[]EmailAddress{{Name: "Recipient B", Email: "b@example.test"}},
		[]EmailAddress{{Name: "Cc A", Email: "cc@example.test"}},
		false,
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(syncedIDs) != 0 || len(store.ConfirmedSiblingIDs(msgInbox.ID)) != 0 {
		t.Fatalf("写后最终 To 与另一副本冲突时不得传播或返回 SyncedSiblingIDs，实际 synced=%+v", syncedIDs)
	}
	gotSub, _ := store.GetMessageSummary(msgSub.ID)
	if len(gotSub.To) != 1 || gotSub.To[0].Name != "Recipient A" || len(gotSub.Cc) != 0 {
		t.Fatalf("写后 To 冲突时另一副本不得被单独写入新 Cc，实际 To=%+v Cc=%+v", gotSub.To, gotSub.Cc)
	}
}

func TestBackfillMigrationRollbackOnTriggerAndDegradedMIDConsistency(t *testing.T) {
	dir := t.TempDir()
	store, err := openMailStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	acc := Account{ID: "acc-mig-err", Label: "测试账号", Email: "me@example.test", Provider: ProviderExchangeEWS}
	_ = store.UpsertAccount(acc)
	inbox := Folder{ID: folderLocalID(acc.ID, "inbox"), AccountID: acc.ID, RemoteID: "inbox", DisplayName: "收件箱", FolderType: "inbox"}
	_ = store.UpsertFolders([]Folder{inbox})

	now := time.Now().UnixMilli()
	for i := 1; i <= 2; i++ {
		_, err := store.db.Exec(`INSERT INTO messages (
			id, account_id, folder_id, remote_id, internet_message_id, normalized_message_id,
			subject, sender_email, to_json, cc_json, received_at, source
		) VALUES (?, ?, ?, ?, ?, '', '回填事务测试', 'sender@example.test', '[]', '[]', ?, 'local')`,
			fmt.Sprintf("mig-row-%d", i), acc.ID, inbox.ID, fmt.Sprintf("r-mig-%d", i),
			fmt.Sprintf("\t <Mig-Row-%d@example.ORG> \n", i), now+int64(i),
		)
		if err != nil {
			t.Fatal(err)
		}
	}
	_, _ = store.db.Exec(`DELETE FROM app_meta WHERE key = 'norm_mid_backfill_v1'`)
	// 使用触发器制造第 2 行回填失败，验证整批回滚且不落 norm_mid_backfill_v1 标记
	_, err = store.db.Exec(`CREATE TRIGGER fail_second_backfill BEFORE UPDATE OF normalized_message_id ON messages WHEN NEW.id = 'mig-row-2' BEGIN SELECT RAISE(ABORT, 'inject backfill failure'); END;`)
	if err != nil {
		t.Fatal(err)
	}
	_ = store.Close()

	if badStore, openErr := openMailStore(dir); openErr == nil {
		_ = badStore.Close()
		t.Fatalf("回填触发失败时 openMailStore 必须返回错误并回滚")
	}

	rawDB, err := sql.Open("sqlite", filepath.Join(dir, "aura_mail.db"))
	if err != nil {
		t.Fatal(err)
	}
	var doneVal string
	if err := rawDB.QueryRow(`SELECT value FROM app_meta WHERE key = 'norm_mid_backfill_v1'`).Scan(&doneVal); err == nil {
		_ = rawDB.Close()
		t.Fatalf("回填失败回滚后绝不能写入 norm_mid_backfill_v1，实际=%q", doneVal)
	}
	var backfilledCount int
	_ = rawDB.QueryRow(`SELECT COUNT(*) FROM messages WHERE normalized_message_id != ''`).Scan(&backfilledCount)
	if backfilledCount != 0 {
		_ = rawDB.Close()
		t.Fatalf("触发器回滚后提交行数必须为 0/2，实际 %d", backfilledCount)
	}
	_, _ = rawDB.Exec(`DROP TRIGGER fail_second_backfill`)
	_ = rawDB.Close()

	repairedStore, err := openMailStore(dir)
	if err != nil {
		t.Fatalf("移除故障后重开数据库应回填成功：%v", err)
	}
	defer repairedStore.Close()
	_ = repairedStore.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE normalized_message_id != ''`).Scan(&backfilledCount)
	if backfilledCount != 2 {
		t.Fatalf("故障移除重开后必须全部回填 2/2，实际 %d", backfilledCount)
	}

	// 问题 B：已有有效 ID 时收到退化原值 " <> "，两列必须共同保留，不得不同步
	keepMsg := MessageSummary{
		ID:                messageLocalID(acc.ID, "mid-keep"),
		AccountID:         acc.ID,
		FolderID:          inbox.ID,
		RemoteID:          "mid-keep",
		ConversationID:    "conv-mid-keep",
		ConversationGUID:  "11111111111111111111111111111188",
		InternetMessageID: "<valid-keep@example.org>",
		Subject:           "退化 Message-ID 一致性",
		SenderEmail:       "sender@example.test",
		To:                []EmailAddress{{Name: "Recipient A", Email: "a@example.test"}},
		ReceivedAt:        now,
	}
	if err := repairedStore.UpsertMessageSummaries([]MessageSummary{keepMsg}); err != nil {
		t.Fatal(err)
	}
	degraded := keepMsg
	degraded.InternetMessageID = " <> "
	for _, fn := range []func([]MessageSummary) error{
		repairedStore.UpsertMessageSummaries,
		func(m []MessageSummary) error { return repairedStore.UpsertMessageSummariesDual(m, false) },
		func(m []MessageSummary) error { return repairedStore.UpsertMessageSummariesDual(m, true) },
	} {
		if err := fn([]MessageSummary{degraded}); err != nil {
			t.Fatal(err)
		}
		var rawMID, normMID string
		_ = repairedStore.db.QueryRow(`SELECT internet_message_id, normalized_message_id FROM messages WHERE id = ?`, keepMsg.ID).Scan(&rawMID, &normMID)
		if rawMID != "<valid-keep@example.org>" || normMID != "valid-keep@example.org" {
			t.Fatalf("退化原值 ' <> ' 写入时两列必须同步保留原有效值，实际 raw=%q norm=%q", rawMID, normMID)
		}
	}
}

func TestExpiredPositiveCooldownFailureAllowsExplicitRetryAfterSiblingUpdate(t *testing.T) {
	var failDirectory atomic.Bool
	var resolveCalls atomic.Int64
	failDirectory.Store(true)

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		req := string(raw)
		w.Header().Set("Content-Type", "text/xml; charset=utf-8")
		if strings.Contains(req, "<m:GetItem") {
			writeRecipientItem(w,
				`<Subject>过期正冷却重试测试</Subject>`+
					`<InternetMessageId>&lt;expired-25h@example.org&gt;</InternetMessageId>`+
					`<ConversationId Id="conv-expired-25h"/>`+
					`<From><Mailbox><Name>Sender A</Name><EmailAddress>sender@example.test</EmailAddress></Mailbox></From>`+
					`<Body BodyType="Text">缓存正文内容</Body>`+
					`<ToRecipients>`+
					`<Mailbox><Name>Recipient A</Name><EmailAddress>a@example.test</EmailAddress></Mailbox>`+
					`<Mailbox><Name>Dist List</Name><RoutingType>EX</RoutingType><EmailAddress>/o=Test/cn=DL</EmailAddress></Mailbox>`+
					`</ToRecipients>`,
			)
			return
		}
		if strings.Contains(req, "<m:ResolveNames") {
			resolveCalls.Add(1)
			if failDirectory.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			_, _ = io.WriteString(w, `<Envelope><Body><ResolveNamesResponse><ResponseMessages><ResolveNamesResponseMessage ResponseClass="Success"><ResolutionSet><Resolution><Mailbox><EmailAddress>dl@example.test</EmailAddress><RoutingType>SMTP</RoutingType></Mailbox></Resolution></ResolutionSet></ResolveNamesResponseMessage></ResponseMessages></ResolveNamesResponse></Body></Envelope>`)
			return
		}
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer server.Close()

	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	creds := newCredentialStoreWithBackend(newMemorySecretBackend())
	acc := Account{
		ID:       "acc-expired-25h",
		Label:    "公司 EWS",
		Email:    "me@example.test",
		Provider: ProviderExchangeEWS,
		Endpoint: server.URL + "/EWS/Exchange.asmx",
		AuthMode: string(EWSAuthBasic),
		Username: "me@example.test",
	}
	_ = store.UpsertAccount(acc)
	_ = creds.SaveAccountSecret(acc.ID, AccountSecret{AuthMode: "basic", Username: "me@example.test", Password: "p"})
	inbox := Folder{ID: folderLocalID(acc.ID, "inbox"), AccountID: acc.ID, RemoteID: "inbox", DisplayName: "收件箱", FolderType: "inbox"}
	sub := Folder{ID: folderLocalID(acc.ID, "sub"), AccountID: acc.ID, RemoteID: "sub", DisplayName: "Sub", FolderType: "custom"}
	_ = store.UpsertFolders([]Folder{inbox, sub})

	now := time.Now().UnixMilli()
	targetMsg := MessageSummary{
		ID:                messageLocalID(acc.ID, "exp-inbox"),
		AccountID:         acc.ID,
		FolderID:          inbox.ID,
		RemoteID:          "exp-inbox",
		ConversationID:    "conv-expired-25h",
		InternetMessageID: "<expired-25h@example.org>",
		Subject:           "过期正冷却重试测试",
		SenderEmail:       "sender@example.test",
		To:                []EmailAddress{{Name: "Recipient A", Email: "a@example.test"}, {Name: "Dist List", Email: ""}},
		ReceivedAt:        now,
	}
	sibMsg := targetMsg
	sibMsg.ID = messageLocalID(acc.ID, "exp-sub")
	sibMsg.FolderID = sub.ID
	sibMsg.RemoteID = "exp-sub"
	if err := store.UpsertMessageSummaries([]MessageSummary{targetMsg, sibMsg}); err != nil {
		t.Fatal(err)
	}
	_ = store.SaveCachedBody(targetMsg.ID, "text", "", "目标正文", 100)
	_ = store.SaveCachedBody(sibMsg.ID, "text", "", "副本正文", 100)

	checked25hAgo := time.Now().Add(-25 * time.Hour).UnixMilli()
	if _, err := store.db.Exec(`UPDATE message_bodies SET recipients_checked_at = ? WHERE message_id = ?`, checked25hAgo, targetMsg.ID); err != nil {
		t.Fatal(err)
	}

	svc := &MailService{store: store, creds: creds, ewsClient: newEWSClient(server.Client().Transport)}
	dFail, err := svc.GetMessageDetail(context.Background(), targetMsg.ID)
	if err != nil {
		t.Fatal(err)
	}
	if dFail.RecipientWarning == "" {
		t.Fatalf("25h 过期记录目录失败时应展示告警")
	}
	var afterFailChecked int64
	_ = store.db.QueryRow(`SELECT recipients_checked_at FROM message_bodies WHERE message_id = ?`, targetMsg.ID).Scan(&afterFailChecked)
	if afterFailChecked != -1 {
		t.Fatalf("过期正时间戳在目录失败后必须写入 -1 标记，实际 %d", afterFailChecked)
	}

	// 另一同缺项副本随后获得近期确定冷却时间（1h 前），目标仍应保持 -1 而不继承冷却
	checked1hAgo := time.Now().Add(-1 * time.Hour).UnixMilli()
	if _, err := store.db.Exec(`UPDATE message_bodies SET recipients_checked_at = ? WHERE message_id = ?`, checked1hAgo, sibMsg.ID); err != nil {
		t.Fatal(err)
	}

	// 目录恢复后显式重试必须实际触发目录请求并补齐地址
	failDirectory.Store(false)
	beforeCalls := resolveCalls.Load()
	dRetry, err := svc.GetMessageDetail(context.Background(), targetMsg.ID)
	if err != nil {
		t.Fatal(err)
	}
	if resolveCalls.Load() <= beforeCalls {
		t.Fatalf("25h 过期目标失败后显式重试不得被后续副本冷却拦截")
	}
	if dRetry.RecipientWarning != "" || len(dRetry.To) != 2 || dRetry.To[1].Email != "dl@example.test" {
		t.Fatalf("显式重试应成功补齐地址并清空告警，实际 warning=%q To=%+v", dRetry.RecipientWarning, dRetry.To)
	}
}

type easMockFolderItem struct {
	serverID string
	toHeader string
	bodyHTML string
	dateISO  string
}

func newEASResyncMockServer(t *testing.T, colID string, itemsFn func() []easMockFolderItem, detailsBySID map[string]easMockFolderItem) *httptest.Server {
	t.Helper()
	return httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodOptions {
			w.Header().Set("MS-ASProtocolVersions", "14.1")
			w.WriteHeader(http.StatusOK)
			return
		}
		rawReq, _ := io.ReadAll(r.Body)
		reqTree, _ := wbxmlDecode(rawReq)
		writeWB := func(node *wbNode) {
			b, _ := wbxmlEncode(node)
			w.Header().Set("Content-Type", "application/vnd.ms-sync.wbxml")
			_, _ = w.Write(b)
		}
		switch r.URL.Query().Get("Cmd") {
		case "Sync":
			col := reqTree.child("Collections").child("Collection")
			reqColID := col.childText("CollectionId")
			if col.childText("SyncKey") == "0" {
				writeWB(wbElem(cpAirSync, "Sync",
					wbElem(cpAirSync, "Collections",
						wbElem(cpAirSync, "Collection",
							wbText(cpAirSync, "SyncKey", "sk-1"),
							wbText(cpAirSync, "CollectionId", reqColID),
							wbText(cpAirSync, "Status", "1"),
						),
					),
				))
				return
			}
			var addNodes []*wbNode
			for _, it := range itemsFn() {
				appData := []*wbNode{
					wbText(cpEmail, "Subject", "重刷同主题邮件"),
					wbText(cpEmail, "From", "Sender A <sender@example.test>"),
					wbText(cpEmail, "DateReceived", it.dateISO),
					wbText(cpEmail, "Read", "0"),
				}
				if it.toHeader != "" {
					appData = append(appData, wbText(cpEmail, "To", it.toHeader))
				}
				addNodes = append(addNodes, wbElem(cpAirSync, "Add",
					wbText(cpAirSync, "ServerId", it.serverID),
					wbElem(cpAirSync, "ApplicationData", appData...),
				))
			}
			writeWB(wbElem(cpAirSync, "Sync",
				wbElem(cpAirSync, "Collections",
					wbElem(cpAirSync, "Collection",
						wbText(cpAirSync, "SyncKey", "sk-2"),
						wbText(cpAirSync, "CollectionId", colID),
						wbText(cpAirSync, "Status", "1"),
						wbElem(cpAirSync, "Commands", addNodes...),
					),
				),
			))
		case "ItemOperations":
			fetch := reqTree.child("Fetch")
			sid := fetch.childText("ServerId")
			it, ok := detailsBySID[sid]
			if !ok {
				writeWB(wbElem(cpItemOperations, "ItemOperations",
					wbText(cpItemOperations, "Status", "1"),
					wbElem(cpItemOperations, "Response",
						wbElem(cpItemOperations, "Fetch", wbText(cpItemOperations, "Status", "8")),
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
							wbText(cpEmail, "Subject", "重刷同主题邮件"),
							wbText(cpEmail, "From", "Sender A <sender@example.test>"),
							wbText(cpEmail, "DateReceived", it.dateISO),
							wbText(cpEmail, "To", it.toHeader),
							wbElem(cpAirSyncBase, "Body",
								wbText(cpAirSyncBase, "Type", "2"),
								wbText(cpAirSyncBase, "Data", it.bodyHTML),
							),
						),
					),
				),
			))
		default:
			http.NotFound(w, r)
		}
	}))
}

func TestSyncEASFolderFirstPageOmittedToAndCheckOwnership(t *testing.T) {
	for _, tc := range []struct {
		name      string
		secondISO string
	}{
		{name: "时间完全相同", secondISO: "2026-12-18T08:00:00Z"},
		{name: "时间相差 100ms", secondISO: "2026-12-18T08:00:00.100Z"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var omitSecondTo atomic.Bool
			item1 := easMockFolderItem{
				serverID: "17:1",
				toHeader: "Recipient A <a@example.test>",
				bodyHTML: "<p>Body For Mail 1</p>",
				dateISO:  "2026-12-18T08:00:00Z",
			}
			item2 := easMockFolderItem{
				serverID: "17:2",
				toHeader: "Recipient B <b@example.test>",
				bodyHTML: "<p>Body For Mail 2</p>",
				dateISO:  tc.secondISO,
			}
			srv := newEASResyncMockServer(
				t,
				"17",
				func() []easMockFolderItem {
					list := []easMockFolderItem{item1, item2}
					if omitSecondTo.Load() {
						list[1].toHeader = ""
					}
					return list
				},
				map[string]easMockFolderItem{
					"17:1": item1,
					"17:2": item2,
				},
			)
			defer srv.Close()

			store, err := openMailStore(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			creds := newCredentialStoreWithBackend(newMemorySecretBackend())
			acc := Account{
				ID:       "acc-eas-omit-to",
				Label:    "测试 EAS",
				Email:    "me@example.test",
				Provider: ProviderExchangeEAS,
				Endpoint: srv.URL + "/Microsoft-Server-ActiveSync",
				AuthMode: "basic",
				Username: "me@example.test",
			}
			_ = store.UpsertAccount(acc)
			sec := AccountSecret{AuthMode: "basic", Username: "me@example.test", Password: "p", DeviceID: "DEV1234567890", ProtocolVersion: "14.1", PolicyKey: "PK-1"}
			_ = creds.SaveAccountSecret(acc.ID, sec)
			folders, err := store.UpsertFoldersDual(acc.ID, []Folder{{DisplayName: "收件箱", FolderType: "inbox", EASRemoteID: "17"}}, true)
			if err != nil || len(folders) != 1 {
				t.Fatalf("写入文件夹失败：%+v err=%v", folders, err)
			}
			inbox := folders[0]
			svc := &MailService{
				store:     store,
				creds:     creds,
				easClient: newEASClient(srv.Client()),
			}

			// 首次完整同步：拆为基础键与 #1
			if _, err := svc.syncEASFolderFirstPage(context.Background(), store, acc, sec, inbox, "17"); err != nil {
				t.Fatalf("首次 syncEASFolderFirstPage 失败：%v", err)
			}
			rows1, _ := store.ListMessages(MessageListQuery{AccountID: acc.ID, FolderID: inbox.ID, View: "folder"})
			if len(rows1) != 2 {
				t.Fatalf("期望 2 行消歧记录，实际 %d", len(rows1))
			}

			// 重刷：第二条省略 To 列表，按原顺序返回
			omitSecondTo.Store(true)
			if _, err := svc.syncEASFolderFirstPage(context.Background(), store, acc, sec, inbox, "17"); err != nil {
				t.Fatalf("重刷 syncEASFolderFirstPage 失败：%v", err)
			}
			rows2, _ := store.ListMessages(MessageListQuery{AccountID: acc.ID, FolderID: inbox.ID, View: "folder"})
			if len(rows2) != 2 {
				t.Fatalf("重刷后仍应为 2 行，实际 %d", len(rows2))
			}
			var id1, id2 string
			for _, r := range rows2 {
				if r.EASRemoteID == "17:1" {
					id1 = r.ID
				} else if r.EASRemoteID == "17:2" {
					id2 = r.ID
				}
			}
			if id1 == "" || id2 == "" || id1 == id2 {
				t.Fatalf("重刷后两条记录必须各自保留唯一 ServerId 17:1 与 17:2，实际 rows=%+v", rows2)
			}

			// 连续打开两次（远程拉取 + 本地缓存）验证正文与 To 归属完全正确
			for openRound := 1; openRound <= 2; openRound++ {
				d1, err := svc.GetMessageDetail(context.Background(), id1)
				if err != nil {
					t.Fatalf("第 %d 次打开 Mail 1 失败：%v", openRound, err)
				}
				if !strings.Contains(d1.BodyHTML, "Body For Mail 1") || len(d1.To) != 1 || d1.To[0].Email != "a@example.test" {
					t.Fatalf("第 %d 次打开 Mail 1 正文或收件人串错：body=%q To=%+v", openRound, d1.BodyHTML, d1.To)
				}
				d2, err := svc.GetMessageDetail(context.Background(), id2)
				if err != nil {
					t.Fatalf("第 %d 次打开 Mail 2 失败：%v", openRound, err)
				}
				if !strings.Contains(d2.BodyHTML, "Body For Mail 2") || len(d2.To) != 1 || d2.To[0].Email != "b@example.test" {
					t.Fatalf("第 %d 次打开 Mail 2 正文或收件人串错：body=%q To=%+v", openRound, d2.BodyHTML, d2.To)
				}
			}
		})
	}

	// 弱匹配下出现明确收件人冲突时，写缓存前必须拒绝
	now := time.Now().UnixMilli()
	status := checkFetchedBodyOwnership(
		MessageSummary{
			Subject:     "重刷同主题邮件",
			SenderEmail: "sender@example.test",
			ReceivedAt:  now,
			To:          []EmailAddress{{Name: "Recipient A", Email: "a@example.test"}},
		},
		RemoteBodyResult{
			Subject:     "重刷同主题邮件",
			SenderEmail: "sender@example.test",
			ReceivedAt:  now,
			To:          []EmailAddress{{Name: "Recipient B", Email: "b@example.test"}},
			BodyText:    "Wrong body",
		},
		false,
	)
	if status != easOwnershipMismatch {
		t.Fatalf("弱匹配下收件人冲突必须拒绝归属，期望 easOwnershipMismatch 实际 %v", status)
	}
}

func TestMixedFolderFullRefreshDoesNotDuplicateServerID(t *testing.T) {
	item1 := easMockFolderItem{
		serverID: "17:1",
		toHeader: "Recipient A <a@example.test>",
		bodyHTML: "<p>Mixed Body 1</p>",
		dateISO:  "2026-12-18T08:00:00Z",
	}
	item2 := easMockFolderItem{
		serverID: "17:2",
		toHeader: "Recipient B <b@example.test>",
		bodyHTML: "<p>Mixed Body 2</p>",
		dateISO:  "2026-12-18T08:00:00Z",
	}
	srv := newEASResyncMockServer(
		t,
		"17",
		func() []easMockFolderItem { return []easMockFolderItem{item1, item2} },
		map[string]easMockFolderItem{"17:1": item1, "17:2": item2},
	)
	defer srv.Close()

	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	creds := newCredentialStoreWithBackend(newMemorySecretBackend())
	acc := Account{
		ID:                  "acc-mixed-refresh",
		Label:               "混合测试账号",
		Email:               "me@example.test",
		Provider:            ProviderExchangeEWS,
		Endpoint:            "https://ews.example.test/EWS/Exchange.asmx",
		EASFallbackEndpoint: srv.URL + "/Microsoft-Server-ActiveSync",
		AuthMode:            "basic",
		Username:            "me@example.test",
	}
	_ = store.UpsertAccount(acc)
	sec := AccountSecret{AuthMode: "basic", Username: "me@example.test", Password: "p", DeviceID: "DEV1234567890", ProtocolVersion: "14.1", PolicyKey: "PK-1"}
	_ = creds.SaveAccountSecret(acc.ID, sec)
	folders, err := store.UpsertFoldersDual(acc.ID, []Folder{{DisplayName: "收件箱", FolderType: "inbox", EASRemoteID: "17"}}, true)
	if err != nil {
		t.Fatal(err)
	}
	inbox := folders[0]

	// 写入 1 条无关 EWS 记录触发混合目录 pinPureEASMessageServerIDs / restorePureEASMessageServerIDs 逻辑
	if err := store.UpsertMessageSummariesDual([]MessageSummary{{
		ID:          messageLocalID(acc.ID, "ews-unrelated"),
		AccountID:   acc.ID,
		FolderID:    inbox.ID,
		RemoteID:    "ews-unrelated",
		Subject:     "无关 EWS 记录",
		SenderEmail: "other@example.test",
		ReceivedAt:  time.Now().UnixMilli(),
	}}, false); err != nil {
		t.Fatal(err)
	}

	svc := &MailService{
		store:     store,
		creds:     creds,
		ewsClient: newEWSClient(srv.Client().Transport),
		easClient: newEASClient(srv.Client()),
	}

	// 连续两次完整刷新混合目录
	for round := 1; round <= 2; round++ {
		if _, err := svc.syncEASFolderFirstPage(context.Background(), store, acc, sec, inbox, "17"); err != nil {
			t.Fatalf("混合目录第 %d 次刷新失败：%v", round, err)
		}
	}

	rows, _ := store.ListMessages(MessageListQuery{AccountID: acc.ID, FolderID: inbox.ID, View: "folder"})
	var id1, id2 string
	for _, r := range rows {
		if r.RemoteID == "ews-unrelated" {
			continue
		}
		if r.EASRemoteID == "17:1" {
			id1 = r.ID
		} else if r.EASRemoteID == "17:2" {
			id2 = r.ID
		}
		if store.HasConflictingEASRemoteID(acc.ID, inbox.ID, r.EASRemoteID, r.ID) {
			t.Fatalf("混合目录连续刷新后不应出现重复 ServerId 映射：%s (%s)", r.EASRemoteID, r.ID)
		}
	}
	if id1 == "" || id2 == "" || id1 == id2 {
		t.Fatalf("混合目录两次刷新后应保留两条唯一映射行，实际 rows=%+v", rows)
	}

	d1, err := svc.GetMessageDetail(context.Background(), id1)
	if err != nil || !strings.Contains(d1.BodyHTML, "Mixed Body 1") || d1.To[0].Email != "a@example.test" {
		t.Fatalf("Mail 1 打开失败或内容错误：err=%v body=%q To=%+v", err, d1.BodyHTML, d1.To)
	}
	d2, err := svc.GetMessageDetail(context.Background(), id2)
	if err != nil || !strings.Contains(d2.BodyHTML, "Mixed Body 2") || d2.To[0].Email != "b@example.test" {
		t.Fatalf("Mail 2 打开失败或内容错误：err=%v body=%q To=%+v", err, d2.BodyHTML, d2.To)
	}
}

func TestSameFolderDuplicateMIDCrossDayDifferentSubjectNotMerged(t *testing.T) {
	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	acc := Account{ID: "acc-dup-mid-xday", Label: "测试账号", Email: "me@example.test", Provider: ProviderExchangeEWS}
	_ = store.UpsertAccount(acc)
	inbox := Folder{ID: folderLocalID(acc.ID, "inbox"), AccountID: acc.ID, RemoteID: "inbox", DisplayName: "收件箱", FolderType: "inbox"}
	_ = store.UpsertFolders([]Folder{inbox})
	now := time.Now().UnixMilli()

	// 场景 A：EAS 同会话 GUID、同 Message-ID、同发件人同 To，但主题与远端 ID 不同且相隔 48h，仅第二条有 Cc
	eas1 := MessageSummary{
		AccountID:         acc.ID,
		FolderID:          inbox.ID,
		EASRemoteID:       "17:1",
		ConversationID:    "111111111111111111111111111111aa",
		ConversationGUID:  "111111111111111111111111111111aa",
		InternetMessageID: "<xday-eas@example.org>",
		Subject:           "首封主题",
		SenderEmail:       "sender@example.test",
		To:                []EmailAddress{{Name: "Recipient A", Email: "a@example.test"}},
		ReceivedAt:        now - 48*3600*1000,
	}
	stored1, err := store.UpsertMessageSummariesDualIdentities([]MessageSummary{eas1}, true)
	if err != nil {
		t.Fatal(err)
	}
	_ = store.SaveCachedBody(stored1[0].ID, "text", "", "首封旧正文", 50)

	eas2 := eas1
	eas2.EASRemoteID = "17:2"
	eas2.Subject = "跨天重号新主题"
	eas2.Cc = []EmailAddress{{Name: "Cc Only 2", Email: "cc2@example.test"}}
	eas2.ReceivedAt = now
	stored2, err := store.UpsertMessageSummariesDualIdentities([]MessageSummary{eas2}, true)
	if err != nil {
		t.Fatal(err)
	}
	if stored2[0].ID == stored1[0].ID {
		t.Fatalf("EAS 同目录跨天重号且主题不同时绝不能合并为同一行：%s", stored1[0].ID)
	}
	gotEAS1, _ := store.GetMessageSummary(stored1[0].ID)
	if len(gotEAS1.Cc) != 0 || gotEAS1.Subject != "首封主题" {
		t.Fatalf("EAS 旧行不应被混入新 Cc 或改写主题，实际 subject=%q Cc=%+v", gotEAS1.Subject, gotEAS1.Cc)
	}

	// 场景 B：EWS 均无会话 GUID、同 Message-ID、同发件人同 To，不同 RemoteID 与主题且相隔 48h，仅第二条有 Cc
	ews1 := MessageSummary{
		ID:                messageLocalID(acc.ID, "ews-xday-1"),
		AccountID:         acc.ID,
		FolderID:          inbox.ID,
		RemoteID:          "ews-xday-1",
		InternetMessageID: "<xday-ews@example.org>",
		Subject:           "EWS 首封主题",
		SenderEmail:       "sender@example.test",
		To:                []EmailAddress{{Name: "Recipient A", Email: "a@example.test"}},
		ReceivedAt:        now - 48*3600*1000,
	}
	ews2 := MessageSummary{
		ID:                messageLocalID(acc.ID, "ews-xday-2"),
		AccountID:         acc.ID,
		FolderID:          inbox.ID,
		RemoteID:          "ews-xday-2",
		InternetMessageID: "<xday-ews@example.org>",
		Subject:           "EWS 跨天重号新主题",
		SenderEmail:       "sender@example.test",
		To:                []EmailAddress{{Name: "Recipient A", Email: "a@example.test"}},
		Cc:                []EmailAddress{{Name: "Cc Only 2", Email: "cc2@example.test"}},
		ReceivedAt:        now,
	}
	if err := store.UpsertMessageSummariesDual([]MessageSummary{ews1}, false); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertMessageSummariesDual([]MessageSummary{ews2}, false); err != nil {
		t.Fatal(err)
	}
	gotEWS1, _ := store.GetMessageSummary(ews1.ID)
	gotEWS2, _ := store.GetMessageSummary(ews2.ID)
	if gotEWS1.RemoteID != "ews-xday-1" || gotEWS1.Subject != "EWS 首封主题" || len(gotEWS1.Cc) != 0 {
		t.Fatalf("EWS 首行被跨天重号覆写，实际 remote=%q subject=%q Cc=%+v", gotEWS1.RemoteID, gotEWS1.Subject, gotEWS1.Cc)
	}
	if gotEWS2.ID == "" || gotEWS2.RemoteID != "ews-xday-2" || len(gotEWS2.Cc) != 1 {
		t.Fatalf("EWS 第二封应独立保留，实际 %+v", gotEWS2)
	}
}

func TestEWSEntryRejectsLeadingU0085InBothNormalAndEXRoutes(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		req := string(raw)
		w.Header().Set("Content-Type", "text/xml; charset=utf-8")
		if strings.Contains(req, "<m:GetItem") {
			writeRecipientItem(w,
				`<Subject>EWS 控制字符测试</Subject>`+
					`<InternetMessageId>&lt;u0085@example.org&gt;</InternetMessageId>`+
					`<ConversationId Id="conv-u0085"/>`+
					`<From><Mailbox><Name>Sender A</Name><EmailAddress>sender@example.test</EmailAddress></Mailbox></From>`+
					`<ToRecipients>`+
					"<Mailbox><Name>Normal U0085</Name><EmailAddress>\u0085normal@example.test</EmailAddress></Mailbox>"+
					"<Mailbox><Name>EX Direct U0085</Name><RoutingType>EX</RoutingType><EmailAddress>\u0085exdirect@example.test</EmailAddress></Mailbox>"+
					`<Mailbox><Name>EX Resolve U0085</Name><RoutingType>EX</RoutingType><EmailAddress>/o=Test/cn=U0085</EmailAddress></Mailbox>`+
					`</ToRecipients>`,
			)
			return
		}
		if strings.Contains(req, "<m:ResolveNames") {
			_, _ = io.WriteString(w, `<Envelope><Body><ResolveNamesResponse><ResponseMessages><ResolveNamesResponseMessage ResponseClass="Success"><ResolutionSet><Resolution><Mailbox><EmailAddress>`+"\u0085resolved@example.test"+`</EmailAddress><RoutingType>SMTP</RoutingType></Mailbox></Resolution></ResolutionSet></ResolveNamesResponseMessage></ResponseMessages></ResolveNamesResponse></Body></Envelope>`)
			return
		}
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer server.Close()

	client := newEWSClient(server.Client().Transport)
	res, err := client.FetchMessageRecipients(context.Background(), server.URL+"/EWS/Exchange.asmx", EWSAuthBasic, "me@example.test", "p", "ews-u0085")
	if err != nil {
		t.Fatalf("FetchMessageRecipients 失败：%v", err)
	}
	if len(res.To) != 3 {
		t.Fatalf("期望返回 3 条保留显示名的条目，实际 %+v", res.To)
	}
	for i, item := range res.To {
		if item.Email != "" {
			t.Fatalf("第 %d 条含前导 U+0085 的地址未被拒绝，实际 %+v", i, item)
		}
	}
}

func TestMigrateAddsMissingNormalizedMIDColumnAndChecksError(t *testing.T) {
	dir := t.TempDir()
	seedBaselineD9c99ebDatabase(t, dir, false)

	// 1. 缺列时应通过 ensureTableColumn 补列成功
	st, err := openMailStore(dir)
	if err != nil {
		t.Fatalf("补列打开失败：%v", err)
	}
	defer st.Close()

	// 2. 当目标表不存在或 ALTER TABLE 失败时，ensureTableColumn 必须显式返回错误而非静默忽略
	if err := ensureTableColumn(st.db, "nonexistent_table_for_test", "normalized_message_id", "TEXT NOT NULL DEFAULT ''"); err == nil {
		t.Fatalf("ensureTableColumn 对不存在的表触发 ALTER TABLE 失败时必须返回错误")
	}
}

func TestServerIDSwapWithMetadataLessBodyResponseProtectsCache(t *testing.T) {
	for _, mixed := range []bool{false, true} {
		for _, tc := range []struct {
			name      string
			secondISO string
		}{
			{name: "时间完全相同", secondISO: "2026-12-18T08:00:00Z"},
			{name: "时间相差100ms", secondISO: "2026-12-18T08:00:00.100Z"},
		} {
			mode := "纯EAS"
			if mixed {
				mode = "混合目录"
			}
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				var swapped atomic.Bool
				itemA := easMockFolderItem{
					serverID: "17:1",
					toHeader: "Recipient A <a@example.test>",
					bodyHTML: "<p>MetadataLess Body A</p>",
					dateISO:  "2026-12-18T08:00:00Z",
				}
				itemB := easMockFolderItem{
					serverID: "17:2",
					toHeader: "Recipient B <b@example.test>",
					bodyHTML: "<p>MetadataLess Body B</p>",
					dateISO:  tc.secondISO,
				}
				srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method == http.MethodOptions {
						w.Header().Set("MS-ASProtocolVersions", "14.1")
						w.WriteHeader(http.StatusOK)
						return
					}
					rawReq, _ := io.ReadAll(r.Body)
					reqTree, _ := wbxmlDecode(rawReq)
					writeWB := func(node *wbNode) {
						b, _ := wbxmlEncode(node)
						w.Header().Set("Content-Type", "application/vnd.ms-sync.wbxml")
						_, _ = w.Write(b)
					}
					switch r.URL.Query().Get("Cmd") {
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
						var addList []easMockFolderItem
						if !swapped.Load() {
							addList = []easMockFolderItem{itemA, itemB}
						} else {
							// 换号后：先返回占用旧号 17:1 且省略 To 的 B，再返回移至新号 17:9 的完整 A
							bSwap := itemB
							bSwap.serverID = "17:1"
							bSwap.toHeader = ""
							aSwap := itemA
							aSwap.serverID = "17:9"
							addList = []easMockFolderItem{bSwap, aSwap}
						}
						var cmds []*wbNode
						for _, it := range addList {
							app := []*wbNode{
								wbText(cpEmail, "Subject", "换号无元数据对照"),
								wbText(cpEmail, "From", "Sender A <sender@example.test>"),
								wbText(cpEmail, "DateReceived", it.dateISO),
								wbText(cpEmail, "Read", "0"),
							}
							if it.toHeader != "" {
								app = append(app, wbText(cpEmail, "To", it.toHeader))
							}
							cmds = append(cmds, wbElem(cpAirSync, "Add",
								wbText(cpAirSync, "ServerId", it.serverID),
								wbElem(cpAirSync, "ApplicationData", app...),
							))
						}
						writeWB(wbElem(cpAirSync, "Sync",
							wbElem(cpAirSync, "Collections",
								wbElem(cpAirSync, "Collection",
									wbText(cpAirSync, "SyncKey", "sk-2"),
									wbText(cpAirSync, "CollectionId", "17"),
									wbText(cpAirSync, "Status", "1"),
									wbElem(cpAirSync, "Commands", cmds...),
								),
							),
						))
					case "ItemOperations":
						sid := reqTree.child("Fetch").childText("ServerId")
						var chosen easMockFolderItem
						switch sid {
						case "17:1":
							if swapped.Load() {
								chosen = itemB
							} else {
								chosen = itemA
							}
						case "17:2":
							chosen = itemB
						case "17:9":
							chosen = itemA
						}
						// 刻意仅返回 To 与 Body（缺 Subject/From/DateReceived/InternetMessageId/ConversationId 全部身份元数据）
						writeWB(wbElem(cpItemOperations, "ItemOperations",
							wbText(cpItemOperations, "Status", "1"),
							wbElem(cpItemOperations, "Response",
								wbElem(cpItemOperations, "Fetch",
									wbText(cpItemOperations, "Status", "1"),
									wbElem(cpItemOperations, "Properties",
										wbText(cpEmail, "To", chosen.toHeader),
										wbElem(cpAirSyncBase, "Body",
											wbText(cpAirSyncBase, "Type", "2"),
											wbText(cpAirSyncBase, "Data", chosen.bodyHTML),
										),
									),
								),
							),
						))
					default:
						http.NotFound(w, r)
					}
				}))
				defer srv.Close()

				store, err := openMailStore(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				defer store.Close()
				creds := newCredentialStoreWithBackend(newMemorySecretBackend())
				acc := Account{
					ID:                  "acc-swap-p0",
					Label:               "测试账号",
					Email:               "me@example.test",
					Provider:            ProviderExchangeEWS,
					Endpoint:            "https://ews.example.test/EWS/Exchange.asmx",
					EASFallbackEndpoint: srv.URL + "/Microsoft-Server-ActiveSync",
					AuthMode:            "basic",
					Username:            "me@example.test",
				}
				if !mixed {
					acc.Provider = ProviderExchangeEAS
					acc.Endpoint = acc.EASFallbackEndpoint
					acc.EASFallbackEndpoint = ""
				}
				_ = store.UpsertAccount(acc)
				sec := AccountSecret{AuthMode: "basic", Username: "me@example.test", Password: "p", DeviceID: "DEV1234567890", ProtocolVersion: "14.1", PolicyKey: "PK-1"}
				_ = creds.SaveAccountSecret(acc.ID, sec)
				folders, _ := store.UpsertFoldersDual(acc.ID, []Folder{{DisplayName: "收件箱", FolderType: "inbox", EASRemoteID: "17"}}, true)
				inbox := folders[0]
				if mixed {
					_ = store.UpsertMessageSummariesDual([]MessageSummary{{
						ID: messageLocalID(acc.ID, "ews-other"), AccountID: acc.ID, FolderID: inbox.ID,
						RemoteID: "ews-other", Subject: "无关 EWS", SenderEmail: "other@example.test", ReceivedAt: time.Now().UnixMilli(),
					}}, false)
				}
				svc := &MailService{store: store, creds: creds, easClient: newEASClient(srv.Client())}

				if _, err := svc.syncEASFolderFirstPage(context.Background(), store, acc, sec, inbox, "17"); err != nil {
					t.Fatalf("首次同步失败：%v", err)
				}
				rows, _ := store.ListMessages(MessageListQuery{AccountID: acc.ID, FolderID: inbox.ID, View: "folder"})
				var idA, idB string
				for _, r := range rows {
					if r.EASRemoteID == "17:1" {
						idA = r.ID
					} else if r.EASRemoteID == "17:2" {
						idB = r.ID
					}
				}
				if idA == "" || idB == "" {
					t.Fatalf("首次同步未生成独立 ID：%v", rows)
				}

				// 切换为换号场景，固定使用刷新前的原本地 ID idA / idB 连续打开两次
				swapped.Store(true)
				for round := 1; round <= 2; round++ {
					dA, err := svc.GetMessageDetail(context.Background(), idA)
					if err != nil {
						t.Fatalf("第 %d 次打开原 A 失败：%v", round, err)
					}
					if !strings.Contains(dA.BodyHTML, "MetadataLess Body A") || len(dA.To) != 1 || dA.To[0].Email != "a@example.test" {
						t.Fatalf("第 %d 次打开原 A 串入错误正文或收件人：body=%q To=%+v", round, dA.BodyHTML, dA.To)
					}
				}
				for round := 1; round <= 2; round++ {
					dB, err := svc.GetMessageDetail(context.Background(), idB)
					if err != nil {
						t.Fatalf("第 %d 次打开原 B 失败：%v", round, err)
					}
					if !strings.Contains(dB.BodyHTML, "MetadataLess Body B") || len(dB.To) != 1 || dB.To[0].Email != "b@example.test" {
						t.Fatalf("第 %d 次打开原 B 串入错误正文或收件人：body=%q To=%+v", round, dB.BodyHTML, dB.To)
					}
				}
			})
		}
	}
}

func TestOmittedToRepeatedResyncDoesNotProliferateAndRecoversCleanly(t *testing.T) {
	// 覆盖：双缺 To 连刷 3 次 + 立即恢复完整摘要；以及仅返回 1 条缺 To 连续 3 次部分刷新后恢复完整
	for _, partialSingle := range []bool{false, true} {
		name := "双缺To连刷并恢复"
		if partialSingle {
			name = "单条部分缺To连刷并恢复"
		}
		t.Run(name, func(t *testing.T) {
			var syncMode atomic.Int32 // 0: 初始完整, 1: 缺 To, 2: 恢复完整
			item1 := easMockFolderItem{
				serverID: "17:1",
				toHeader: "Recipient A <a@example.test>",
				bodyHTML: "<p>Stable Body 1</p>",
				dateISO:  "2026-12-18T08:00:00Z",
			}
			item2 := easMockFolderItem{
				serverID: "17:2",
				toHeader: "Recipient B <b@example.test>",
				bodyHTML: "<p>Stable Body 2</p>",
				dateISO:  "2026-12-18T08:00:00.100Z",
			}
			srv := newEASResyncMockServer(
				t,
				"17",
				func() []easMockFolderItem {
					switch syncMode.Load() {
					case 1:
						c1 := item1
						c1.toHeader = ""
						c2 := item2
						c2.toHeader = ""
						if partialSingle {
							return []easMockFolderItem{c2}
						}
						return []easMockFolderItem{c1, c2}
					default:
						return []easMockFolderItem{item1, item2}
					}
				},
				map[string]easMockFolderItem{"17:1": item1, "17:2": item2},
			)
			defer srv.Close()

			store, err := openMailStore(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			creds := newCredentialStoreWithBackend(newMemorySecretBackend())
			acc := Account{
				ID: "acc-prolif", Label: "测试 EAS", Email: "me@example.test",
				Provider: ProviderExchangeEAS, Endpoint: srv.URL + "/Microsoft-Server-ActiveSync",
				AuthMode: "basic", Username: "me@example.test",
			}
			_ = store.UpsertAccount(acc)
			sec := AccountSecret{AuthMode: "basic", Username: "me@example.test", Password: "p", DeviceID: "DEV1234567890", ProtocolVersion: "14.1", PolicyKey: "PK-1"}
			_ = creds.SaveAccountSecret(acc.ID, sec)
			folders, _ := store.UpsertFoldersDual(acc.ID, []Folder{{DisplayName: "收件箱", FolderType: "inbox", EASRemoteID: "17"}}, true)
			inbox := folders[0]
			svc := &MailService{store: store, creds: creds, easClient: newEASClient(srv.Client())}

			if _, err := svc.syncEASFolderFirstPage(context.Background(), store, acc, sec, inbox, "17"); err != nil {
				t.Fatal(err)
			}
			countRows := func() int {
				var c int
				_ = store.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE account_id = ? AND folder_id = ?`, acc.ID, inbox.ID).Scan(&c)
				return c
			}
			if c := countRows(); c != 2 {
				t.Fatalf("初始期望 2 行，实际 %d", c)
			}
			initRows, _ := store.ListMessages(MessageListQuery{AccountID: acc.ID, FolderID: inbox.ID, View: "folder"})
			var id1, id2 string
			for _, r := range initRows {
				if r.EASRemoteID == "17:1" {
					id1 = r.ID
				} else if r.EASRemoteID == "17:2" {
					id2 = r.ID
				}
			}

			// 连续重刷 3 次（缺 To）
			syncMode.Store(1)
			for round := 1; round <= 3; round++ {
				if _, err := svc.syncEASFolderFirstPage(context.Background(), store, acc, sec, inbox, "17"); err != nil {
					t.Fatalf("缺 To 第 %d 次刷新失败：%v", round, err)
				}
				if c := countRows(); c != 2 {
					t.Fatalf("缺 To 第 %d 次刷新发生增行：期望 2 实际 %d", round, c)
				}
			}

			// 在缺 To 模式下严格校验本地状态、操作目标与详情结果，绝不吞掉错误或增殖行
			for _, id := range []string{id1, id2} {
				rowState, _ := store.GetMessageSummary(id)
				if rowState.EASRemoteID != "" {
					t.Fatalf("多候选缺 To 歧义未核验前不应盲绑定 eas_remote_id，实际 %s -> %q", id, rowState.EASRemoteID)
				}
				if _, _, targetErr := svc.resolveEASMessageTarget(context.Background(), store, acc, sec, rowState); targetErr == nil {
					t.Fatalf("多候选缺 To 未核验时 resolveEASMessageTarget(%s) 必须拒绝返回操作目标", id)
				}
			}
			// 服务端 ItemOperations 带完整可比 To：双缺时两封均应通过候选探针核验并正常打开；单条仅返回 17:2 时仅 id2 可验证打开，id1 安全失败且不增行
			d1Mid, err1Mid := svc.GetMessageDetail(context.Background(), id1)
			d1Mid2, err1Mid2 := svc.GetMessageDetail(context.Background(), id1)
			d2Mid, err2Mid := svc.GetMessageDetail(context.Background(), id2)
			d2Mid2, err2Mid2 := svc.GetMessageDetail(context.Background(), id2)
			if partialSingle {
				if err1Mid == nil || err1Mid2 == nil {
					t.Fatalf("仅返回 17:2 时原 Mail 1 不得借 17:2 错开：err1=%v err2=%v", err1Mid, err1Mid2)
				}
			} else {
				if err1Mid != nil || err1Mid2 != nil || !strings.Contains(d1Mid.BodyHTML, "Stable Body 1") || !strings.Contains(d1Mid2.BodyHTML, "Stable Body 1") || d1Mid.To[0].Email != "a@example.test" {
					t.Fatalf("双缺 To 但详情含可比邮箱时，Mail 1 两次打开都应成功并归属正确：err1=%v err2=%v body=%q To=%+v", err1Mid, err1Mid2, d1Mid.BodyHTML, d1Mid.To)
				}
			}
			if err2Mid != nil || err2Mid2 != nil || !strings.Contains(d2Mid.BodyHTML, "Stable Body 2") || !strings.Contains(d2Mid2.BodyHTML, "Stable Body 2") || d2Mid.To[0].Email != "b@example.test" {
				t.Fatalf("详情含可比邮箱时，Mail 2 两次打开都应成功并归属正确：err1=%v err2=%v body=%q To=%+v", err2Mid, err2Mid2, d2Mid.BodyHTML, d2Mid.To)
			}
			if c := countRows(); c != 2 {
				t.Fatalf("重试期间不得增行：期望 2 实际 %d", c)
			}

			// 恢复完整摘要后必须保持 2 行且原两 ID 映射、操作目标和内容均正常
			syncMode.Store(2)
			if _, err := svc.syncEASFolderFirstPage(context.Background(), store, acc, sec, inbox, "17"); err != nil {
				t.Fatal(err)
			}
			if c := countRows(); c != 2 {
				t.Fatalf("恢复完整摘要后行数必须保持 2，实际 %d", c)
			}
			for id, wantSID := range map[string]string{id1: "17:1", id2: "17:2"} {
				rowAfter, _ := store.GetMessageSummary(id)
				if _, gotSID, tErr := svc.resolveEASMessageTarget(context.Background(), store, acc, sec, rowAfter); tErr != nil || gotSID != wantSID {
					t.Fatalf("恢复完整后 %s 操作目标应为 %q，实际 sid=%q err=%v", id, wantSID, gotSID, tErr)
				}
			}
			d1, err := svc.GetMessageDetail(context.Background(), id1)
			if err != nil || !strings.Contains(d1.BodyHTML, "Stable Body 1") || d1.To[0].Email != "a@example.test" {
				t.Fatalf("恢复后打开原 ID1 失败或内容错：err=%v body=%q To=%+v", err, d1.BodyHTML, d1.To)
			}
			d2, err := svc.GetMessageDetail(context.Background(), id2)
			if err != nil || !strings.Contains(d2.BodyHTML, "Stable Body 2") || d2.To[0].Email != "b@example.test" {
				t.Fatalf("恢复后打开原 ID2 失败或内容错：err=%v body=%q To=%+v", err, d2.BodyHTML, d2.To)
			}
		})
	}
}

func TestMixedFolderPinInvalidateUpsertRestoreRespectsCrossDayRejection(t *testing.T) {
	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	acc := Account{ID: "acc-pin-xday", Label: "混合测试", Email: "me@example.test", Provider: ProviderExchangeEWS}
	_ = store.UpsertAccount(acc)
	inbox := Folder{ID: folderLocalID(acc.ID, "inbox"), AccountID: acc.ID, RemoteID: "inbox", DisplayName: "收件箱", FolderType: "inbox"}
	_ = store.UpsertFolders([]Folder{inbox})

	t0 := time.Now().Add(-48 * time.Hour).UnixMilli()
	// 1 条无关 EWS 行 + 1 条旧纯 EAS 行
	_ = store.UpsertMessageSummariesDual([]MessageSummary{{
		ID: messageLocalID(acc.ID, "ews-other"), AccountID: acc.ID, FolderID: inbox.ID,
		RemoteID: "ews-other", Subject: "无关 EWS", SenderEmail: "other@example.test", ReceivedAt: t0,
	}}, false)
	oldStored, err := store.UpsertMessageSummariesDualIdentities([]MessageSummary{{
		AccountID: acc.ID, FolderID: inbox.ID, EASRemoteID: "17:1",
		ConversationID: "111111111111111111111111111111cc", ConversationGUID: "111111111111111111111111111111cc",
		InternetMessageID: "<mix-xday@example.org>", Subject: "旧日重号主题",
		SenderEmail: "sender@example.test", To: []EmailAddress{{Name: "Recipient A", Email: "a@example.test"}},
		ReceivedAt: t0,
	}}, true)
	if err != nil {
		t.Fatal(err)
	}
	oldID := oldStored[0].ID

	svc := &MailService{store: store}
	// 按服务层全顺序执行：pin -> 失效 -> 双通道入库 -> restore
	pinnedRows, prevEASByID := svc.pinPureEASMessageServerIDs(store, acc, inbox)
	_ = store.InvalidateFolderEASRemoteIDs(acc.ID, inbox.ID)

	newCand := MessageSummary{
		AccountID: acc.ID, FolderID: inbox.ID, EASRemoteID: "17:9",
		ConversationID: "111111111111111111111111111111cc", ConversationGUID: "111111111111111111111111111111cc",
		InternetMessageID: "<mix-xday@example.org>", Subject: "次日重号新主题",
		SenderEmail: "sender@example.test", To: []EmailAddress{{Name: "Recipient A", Email: "a@example.test"}},
		Cc:         []EmailAddress{{Name: "Cc New", Email: "cc@example.test"}},
		ReceivedAt: t0 + 24*3600*1000 + 1,
	}
	inserted, stored, err := store.upsertMessageSummariesDualWithHints([]MessageSummary{newCand}, true, prevEASByID)
	if err != nil {
		t.Fatal(err)
	}
	svc.restorePureEASMessageServerIDs(store, acc, inbox, []MessageSummary{newCand}, inserted, stored, pinnedRows)

	gotNew, _ := store.GetMessageSummary(stored[0].ID)
	gotOld, _ := store.GetMessageSummary(oldID)
	if stored[0].ID == oldID || gotNew.EASRemoteID != "17:9" {
		t.Fatalf("restore 后新跨天行必须独立保存并保留 ServerId 17:9，实际 oldID=%s newID=%s newEAS=%q", oldID, stored[0].ID, gotNew.EASRemoteID)
	}
	if gotOld.EASRemoteID != "" || len(gotOld.Cc) != 0 {
		t.Fatalf("restore 绝不能把新跨天行的 ServerId 或 Cc 改抢给旧行，实际 oldEAS=%q oldCc=%+v", gotOld.EASRemoteID, gotOld.Cc)
	}
}

func TestCrossProtocolDuplicateMIDStrict10MinuteWindowBothDirections(t *testing.T) {
	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	acc := Account{ID: "acc-10m", Label: "测试账号", Email: "me@example.test", Provider: ProviderExchangeEWS}
	_ = store.UpsertAccount(acc)
	inbox := Folder{ID: folderLocalID(acc.ID, "inbox"), AccountID: acc.ID, RemoteID: "inbox", DisplayName: "收件箱", FolderType: "inbox"}
	_ = store.UpsertFolders([]Folder{inbox})

	baseTime := time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC).UnixMilli()

	for idx, tc := range []struct {
		name     string
		ewsFirst bool
		delta    time.Duration
	}{
		{name: "EAS先到_10分1毫秒", ewsFirst: false, delta: 10*time.Minute + time.Millisecond},
		{name: "EWS先到_10分1毫秒", ewsFirst: true, delta: 10*time.Minute + time.Millisecond},
		{name: "EAS先到_12小时", ewsFirst: false, delta: 12 * time.Hour},
		{name: "EWS先到_12小时", ewsFirst: true, delta: 12 * time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t0 := baseTime + int64(idx)*100_000_000
			mid := fmt.Sprintf("<xproto-10m-%d@example.org>", idx)
			origBody := fmt.Sprintf("第一封缓存正文-%d", idx)

			first := MessageSummary{
				AccountID:         acc.ID,
				FolderID:          inbox.ID,
				InternetMessageID: mid,
				Subject:           fmt.Sprintf("原跨协议主题-%d", idx),
				SenderEmail:       "sender@example.test",
				To:                []EmailAddress{{Name: "Recipient A", Email: "a@example.test"}},
				ReceivedAt:        t0,
			}
			second := MessageSummary{
				AccountID:         acc.ID,
				FolderID:          inbox.ID,
				InternetMessageID: mid,
				Subject:           fmt.Sprintf("新跨协议主题-%d", idx),
				SenderEmail:       "sender@example.test",
				To:                []EmailAddress{{Name: "Recipient A", Email: "a@example.test"}},
				Cc:                []EmailAddress{{Name: "New Cc", Email: "newcc@example.test"}},
				ReceivedAt:        t0 + tc.delta.Milliseconds(),
			}

			var firstStoredID string
			if tc.ewsFirst {
				first.ID = messageLocalID(acc.ID, fmt.Sprintf("ews-first-%d", idx))
				first.RemoteID = fmt.Sprintf("ews-first-%d", idx)
				second.EASRemoteID = fmt.Sprintf("17:%d", idx+10)
				if err := store.UpsertMessageSummariesDual([]MessageSummary{first}, false); err != nil {
					t.Fatal(err)
				}
				firstStoredID = first.ID
				_ = store.SaveCachedBody(firstStoredID, "text", "", origBody, 100)
				if err := store.UpsertMessageSummariesDual([]MessageSummary{second}, true); err != nil {
					t.Fatal(err)
				}
			} else {
				first.EASRemoteID = fmt.Sprintf("17:%d", idx+20)
				second.ID = messageLocalID(acc.ID, fmt.Sprintf("ews-second-%d", idx))
				second.RemoteID = fmt.Sprintf("ews-second-%d", idx)
				st, err := store.UpsertMessageSummariesDualIdentities([]MessageSummary{first}, true)
				if err != nil {
					t.Fatal(err)
				}
				firstStoredID = st[0].ID
				_ = store.SaveCachedBody(firstStoredID, "text", "", origBody, 100)
				if err := store.UpsertMessageSummariesDual([]MessageSummary{second}, false); err != nil {
					t.Fatal(err)
				}
			}

			svc := &MailService{store: store}
			d1, err := svc.GetMessageDetail(context.Background(), firstStoredID)
			if err != nil {
				t.Fatal(err)
			}
			if d1.Subject != first.Subject || len(d1.Cc) != 0 || d1.BodyText != origBody {
				t.Fatalf("超过10分钟跨协议重号绝不能改写原主题、混入新 Cc 或破坏缓存正文，实际 subject=%q Cc=%+v body=%q", d1.Subject, d1.Cc, d1.BodyText)
			}
		})
	}
}

func TestIdentityLessBodyNotCachedAcrossSwapFailureAndRecovers(t *testing.T) {
	// 1) 四组矩阵：纯EAS / 混合目录 × 时间相同 / 相差 100ms（换号 + B占旧号 + 无身份正文响应 + Sync 503）
	for _, mixed := range []bool{false, true} {
		for _, tc := range []struct {
			name      string
			secondISO string
		}{
			{name: "时间相同", secondISO: "2026-12-18T08:00:00Z"},
			{name: "时间相差100ms", secondISO: "2026-12-18T08:00:00.100Z"},
		} {
			mode := "纯EAS"
			if mixed {
				mode = "混合目录"
			}
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				var phase atomic.Int32 // 0: 初始, 1: 换号且Sync双缺To, 2: Sync 503, 3: 恢复完整To
				itemA := easMockFolderItem{serverID: "17:1", toHeader: "Recipient A <a@example.test>", bodyHTML: "<p>Secret Body A</p>", dateISO: "2026-12-18T08:00:00Z"}
				itemB := easMockFolderItem{serverID: "17:2", toHeader: "Recipient B <b@example.test>", bodyHTML: "<p>Secret Body B</p>", dateISO: tc.secondISO}

				srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method == http.MethodOptions {
						w.Header().Set("MS-ASProtocolVersions", "14.1")
						w.WriteHeader(http.StatusOK)
						return
					}
					rawReq, _ := io.ReadAll(r.Body)
					reqTree, _ := wbxmlDecode(rawReq)
					writeWB := func(node *wbNode) {
						b, _ := wbxmlEncode(node)
						w.Header().Set("Content-Type", "application/vnd.ms-sync.wbxml")
						_, _ = w.Write(b)
					}
					switch r.URL.Query().Get("Cmd") {
					case "Sync":
						col := reqTree.child("Collections").child("Collection")
						colID := col.childText("CollectionId")
						if phase.Load() == 2 {
							w.WriteHeader(http.StatusServiceUnavailable)
							return
						}
						if col.childText("SyncKey") == "0" {
							writeWB(wbElem(cpAirSync, "Sync", wbElem(cpAirSync, "Collections", wbElem(cpAirSync, "Collection",
								wbText(cpAirSync, "SyncKey", "sk-1"), wbText(cpAirSync, "CollectionId", colID), wbText(cpAirSync, "Status", "1")))))
							return
						}
						var addList []easMockFolderItem
						switch phase.Load() {
						case 0:
							addList = []easMockFolderItem{itemA, itemB}
						case 1:
							b1 := itemB
							b1.serverID = "17:1"
							b1.toHeader = ""
							a9 := itemA
							a9.serverID = "17:9"
							a9.toHeader = ""
							addList = []easMockFolderItem{b1, a9}
						case 3:
							b1 := itemB
							b1.serverID = "17:1"
							a9 := itemA
							a9.serverID = "17:9"
							addList = []easMockFolderItem{b1, a9}
						}
						var cmds []*wbNode
						for _, it := range addList {
							app := []*wbNode{
								wbText(cpEmail, "Subject", "无身份正文保护"),
								wbText(cpEmail, "From", "Sender A <sender@example.test>"),
								wbText(cpEmail, "DateReceived", it.dateISO),
								wbText(cpEmail, "Read", "0"),
							}
							if it.toHeader != "" {
								app = append(app, wbText(cpEmail, "To", it.toHeader))
							}
							cmds = append(cmds, wbElem(cpAirSync, "Add", wbText(cpAirSync, "ServerId", it.serverID), wbElem(cpAirSync, "ApplicationData", app...)))
						}
						writeWB(wbElem(cpAirSync, "Sync", wbElem(cpAirSync, "Collections", wbElem(cpAirSync, "Collection",
							wbText(cpAirSync, "SyncKey", "sk-2"), wbText(cpAirSync, "CollectionId", "17"), wbText(cpAirSync, "Status", "1"), wbElem(cpAirSync, "Commands", cmds...)))))
					case "ItemOperations":
						sid := reqTree.child("Fetch").childText("ServerId")
						body := ""
						switch sid {
						case "17:1":
							if phase.Load() >= 1 {
								body = itemB.bodyHTML
							} else {
								body = itemA.bodyHTML
							}
						case "17:2":
							body = itemB.bodyHTML
						case "17:9":
							body = itemA.bodyHTML
						}
						// 严格无 To/Cc 与无任何身份元数据，仅返回 Body
						writeWB(wbElem(cpItemOperations, "ItemOperations",
							wbText(cpItemOperations, "Status", "1"),
							wbElem(cpItemOperations, "Response", wbElem(cpItemOperations, "Fetch",
								wbText(cpItemOperations, "Status", "1"),
								wbElem(cpItemOperations, "Properties", wbElem(cpAirSyncBase, "Body", wbText(cpAirSyncBase, "Type", "2"), wbText(cpAirSyncBase, "Data", body))),
							)),
						))
					default:
						http.NotFound(w, r)
					}
				}))
				defer srv.Close()

				store, err := openMailStore(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				defer store.Close()
				creds := newCredentialStoreWithBackend(newMemorySecretBackend())
				acc := Account{
					ID: "acc-p01", Label: "测试账号", Email: "me@example.test",
					Provider: ProviderExchangeEWS, Endpoint: "https://ews.example.test/EWS/Exchange.asmx",
					EASFallbackEndpoint: srv.URL + "/Microsoft-Server-ActiveSync", AuthMode: "basic", Username: "me@example.test",
				}
				if !mixed {
					acc.Provider = ProviderExchangeEAS
					acc.Endpoint = acc.EASFallbackEndpoint
					acc.EASFallbackEndpoint = ""
				}
				_ = store.UpsertAccount(acc)
				sec := AccountSecret{AuthMode: "basic", Username: "me@example.test", Password: "p", DeviceID: "DEV1234567890", ProtocolVersion: "14.1", PolicyKey: "PK-1"}
				_ = creds.SaveAccountSecret(acc.ID, sec)
				folders, _ := store.UpsertFoldersDual(acc.ID, []Folder{{DisplayName: "收件箱", FolderType: "inbox", EASRemoteID: "17"}}, true)
				inbox := folders[0]
				if mixed {
					_ = store.UpsertMessageSummariesDual([]MessageSummary{{
						ID: messageLocalID(acc.ID, "ews-unrel"), AccountID: acc.ID, FolderID: inbox.ID,
						RemoteID: "ews-unrel", Subject: "无关", SenderEmail: "other@example.test", ReceivedAt: time.Now().UnixMilli(),
					}}, false)
				}
				svc := &MailService{store: store, creds: creds, easClient: newEASClient(srv.Client())}
				if _, err := svc.syncEASFolderFirstPage(context.Background(), store, acc, sec, inbox, "17"); err != nil {
					t.Fatal(err)
				}
				initRows, _ := store.ListMessages(MessageListQuery{AccountID: acc.ID, FolderID: inbox.ID, View: "folder"})
				var idA string
				for _, r := range initRows {
					if r.EASRemoteID == "17:1" {
						idA = r.ID
					}
				}

				// 验证 HTTP 503 下 Unknown 正文严禁落缓存
				phase.Store(2)
				if _, err := svc.GetMessageDetail(context.Background(), idA); err == nil {
					t.Fatalf("确认刷新返回 HTTP 503 时严禁放行 Unknown 正文")
				}
				if _, _, _, cached, _ := store.GetCachedBodyChecked(idA, MessageSummary{}); cached {
					t.Fatalf("HTTP 503 失败后严禁把 Unknown 正文写入缓存")
				}

				// 验证换号 + 双缺 To 下两次打开均拒绝且不缓存 B 的正文
				phase.Store(1)
				for round := 1; round <= 2; round++ {
					if _, err := svc.GetMessageDetail(context.Background(), idA); err == nil {
						t.Fatalf("第 %d 次打开无法核实归属的 Unknown 正文必须报错", round)
					}
					if _, _, bodyText, cached, _ := store.GetCachedBody(idA); cached {
						t.Fatalf("第 %d 次失败不得写入错缓存：body=%q", round, bodyText)
					}
				}

				// 恢复完整 A、B 摘要后应正确绑定并仍不能放行缺身份多候选或错缓存
				phase.Store(3)
				if _, err := svc.syncEASFolderFirstPage(context.Background(), store, acc, sec, inbox, "17"); err != nil {
					t.Fatal(err)
				}
				afterA, _ := store.GetMessageSummary(idA)
				if afterA.EASRemoteID != "17:9" {
					t.Fatalf("恢复完整摘要后原 A 应绑回 17:9，实际 %q", afterA.EASRemoteID)
				}
				if _, _, bodyText, cached, _ := store.GetCachedBody(idA); cached {
					t.Fatalf("恢复摘要前不应残留 B 缓存：body=%q", bodyText)
				}
			})
		}
	}

	// 2) C 占旧号 + 刷新返回缺 To 的 B/A 与完整 C，allowConfirm=false 同样禁止写错缓存
	t.Run("C占旧号与allowConfirm=false拦截Unknown", func(t *testing.T) {
		var swapped atomic.Bool
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodOptions {
				w.Header().Set("MS-ASProtocolVersions", "14.1")
				w.WriteHeader(http.StatusOK)
				return
			}
			rawReq, _ := io.ReadAll(r.Body)
			reqTree, _ := wbxmlDecode(rawReq)
			writeWB := func(node *wbNode) {
				b, _ := wbxmlEncode(node)
				w.Header().Set("Content-Type", "application/vnd.ms-sync.wbxml")
				_, _ = w.Write(b)
			}
			switch r.URL.Query().Get("Cmd") {
			case "Sync":
				col := reqTree.child("Collections").child("Collection")
				if col.childText("SyncKey") == "0" {
					writeWB(wbElem(cpAirSync, "Sync", wbElem(cpAirSync, "Collections", wbElem(cpAirSync, "Collection",
						wbText(cpAirSync, "SyncKey", "sk-1"), wbText(cpAirSync, "CollectionId", "17"), wbText(cpAirSync, "Status", "1")))))
					return
				}
				var cmds []*wbNode
				addNode := func(sid, to string) {
					app := []*wbNode{
						wbText(cpEmail, "Subject", "三封同主题"),
						wbText(cpEmail, "From", "Sender A <sender@example.test>"),
						wbText(cpEmail, "DateReceived", "2026-12-18T08:00:00Z"),
					}
					if to != "" {
						app = append(app, wbText(cpEmail, "To", to))
					}
					cmds = append(cmds, wbElem(cpAirSync, "Add", wbText(cpAirSync, "ServerId", sid), wbElem(cpAirSync, "ApplicationData", app...)))
				}
				if !swapped.Load() {
					addNode("17:1", "Recipient A <a@example.test>")
					addNode("17:2", "Recipient B <b@example.test>")
				} else {
					addNode("17:1", "Recipient C <c@example.test>")
					addNode("17:8", "")
					addNode("17:9", "")
				}
				writeWB(wbElem(cpAirSync, "Sync", wbElem(cpAirSync, "Collections", wbElem(cpAirSync, "Collection",
					wbText(cpAirSync, "SyncKey", "sk-2"), wbText(cpAirSync, "CollectionId", "17"), wbText(cpAirSync, "Status", "1"), wbElem(cpAirSync, "Commands", cmds...)))))
			case "ItemOperations":
				sid := reqTree.child("Fetch").childText("ServerId")
				body := "<p>Body A</p>"
				if sid == "17:1" && swapped.Load() {
					body = "<p>Body C Only</p>"
				} else if sid == "17:8" {
					body = "<p>Body B Only</p>"
				}
				writeWB(wbElem(cpItemOperations, "ItemOperations",
					wbText(cpItemOperations, "Status", "1"),
					wbElem(cpItemOperations, "Response", wbElem(cpItemOperations, "Fetch",
						wbText(cpItemOperations, "Status", "1"),
						wbElem(cpItemOperations, "Properties", wbElem(cpAirSyncBase, "Body", wbText(cpAirSyncBase, "Type", "2"), wbText(cpAirSyncBase, "Data", body))),
					)),
				))
			}
		}))
		defer srv.Close()

		store, err := openMailStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		creds := newCredentialStoreWithBackend(newMemorySecretBackend())
		acc := Account{ID: "acc-c-swap", Label: "测试 EAS", Email: "me@example.test", Provider: ProviderExchangeEAS, Endpoint: srv.URL + "/Microsoft-Server-ActiveSync", AuthMode: "basic", Username: "me@example.test"}
		_ = store.UpsertAccount(acc)
		sec := AccountSecret{AuthMode: "basic", Username: "me@example.test", Password: "p", DeviceID: "DEV1234567890", ProtocolVersion: "14.1", PolicyKey: "PK-1"}
		_ = creds.SaveAccountSecret(acc.ID, sec)
		folders, _ := store.UpsertFoldersDual(acc.ID, []Folder{{DisplayName: "收件箱", FolderType: "inbox", EASRemoteID: "17"}}, true)
		inbox := folders[0]
		svc := &MailService{store: store, creds: creds, easClient: newEASClient(srv.Client())}

		if _, err := svc.syncEASFolderFirstPage(context.Background(), store, acc, sec, inbox, "17"); err != nil {
			t.Fatal(err)
		}
		rows, _ := store.ListMessages(MessageListQuery{AccountID: acc.ID, FolderID: inbox.ID, View: "folder"})
		var idA string
		var sumA MessageSummary
		for _, r := range rows {
			if r.EASRemoteID == "17:1" {
				idA = r.ID
				sumA = r
			}
		}

		swapped.Store(true)
		if _, err := svc.fetchEASBodyDirect(context.Background(), store, acc, sec, inbox, "17:8", sumA, false); err == nil {
			t.Fatalf("allowConfirm=false 且存在歧义/无身份响应时绝不能放行")
		}
		if _, err := svc.GetMessageDetail(context.Background(), idA); err == nil {
			t.Fatalf("C 占旧号且 B/A 缺 To 时，GetMessageDetail(A) 必须报错且不得写入 C 或 B 正文")
		}
		if _, _, bodyText, cached, _ := store.GetCachedBody(idA); cached {
			t.Fatalf("错误期间不得向原 A 写入缓存，实际 %q", bodyText)
		}
	})
}

func TestAmbiguousOmittedToPreservesCacheRejectsWrongTargetAndThreeItemsOrder(t *testing.T) {
	// 1) A/B 先缓存正文，换号双缺 To：原本地 ID 读原缓存不报错，操作目标必须拒绝（不返回另一封 ServerId），恢复完整 To 后恢复精确目标
	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	var syncMode atomic.Int32 // 0: 初始A(17:1)/B(17:2), 1: 交换并双缺To B(17:1)/A(17:2), 2: 恢复完整 B(17:1)/A(17:2)
	itemA := easMockFolderItem{serverID: "17:1", toHeader: "Recipient A <a@example.test>", bodyHTML: "<p>Cached Body A</p>", dateISO: "2026-12-18T08:00:00Z"}
	itemB := easMockFolderItem{serverID: "17:2", toHeader: "Recipient B <b@example.test>", bodyHTML: "<p>Cached Body B</p>", dateISO: "2026-12-18T08:00:00.100Z"}
	itemC := easMockFolderItem{serverID: "17:3", toHeader: "Recipient C <c@example.test>", bodyHTML: "<p>Cached Body C</p>", dateISO: "2026-12-18T08:00:00.200Z"}

	srv := newEASResyncMockServer(
		t,
		"17",
		func() []easMockFolderItem {
			switch syncMode.Load() {
			case 1:
				b1 := itemB
				b1.serverID = "17:1"
				b1.toHeader = ""
				a2 := itemA
				a2.serverID = "17:2"
				a2.toHeader = ""
				return []easMockFolderItem{b1, a2}
			case 2:
				b1 := itemB
				b1.serverID = "17:1"
				a2 := itemA
				a2.serverID = "17:2"
				return []easMockFolderItem{b1, a2}
			case 3:
				return []easMockFolderItem{itemA, itemB, itemC}
			case 4:
				cPartial := itemC
				cPartial.serverID = "17:99"
				cPartial.toHeader = ""
				return []easMockFolderItem{cPartial}
			case 5:
				c0 := itemC
				c0.toHeader = ""
				b0 := itemB
				b0.toHeader = ""
				a0 := itemA
				a0.toHeader = ""
				return []easMockFolderItem{c0, b0, a0}
			default:
				return []easMockFolderItem{itemA, itemB}
			}
		},
		map[string]easMockFolderItem{"17:1": itemA, "17:2": itemB, "17:3": itemC},
	)
	defer srv.Close()

	creds := newCredentialStoreWithBackend(newMemorySecretBackend())
	acc := Account{
		ID: "acc-p02", Label: "混合测试", Email: "me@example.test", Provider: ProviderExchangeEWS,
		Endpoint: "https://ews.example.test/EWS/Exchange.asmx", EASFallbackEndpoint: srv.URL + "/Microsoft-Server-ActiveSync", AuthMode: "basic", Username: "me@example.test",
	}
	_ = store.UpsertAccount(acc)
	sec := AccountSecret{AuthMode: "basic", Username: "me@example.test", Password: "p", DeviceID: "DEV1234567890", ProtocolVersion: "14.1", PolicyKey: "PK-1"}
	_ = creds.SaveAccountSecret(acc.ID, sec)
	folders, _ := store.UpsertFoldersDual(acc.ID, []Folder{{DisplayName: "收件箱", FolderType: "inbox", EASRemoteID: "17"}}, true)
	inbox := folders[0]
	svc := &MailService{store: store, creds: creds, easClient: newEASClient(srv.Client())}

	if _, err := svc.syncEASFolderFirstPage(context.Background(), store, acc, sec, inbox, "17"); err != nil {
		t.Fatal(err)
	}
	rows, _ := store.ListMessages(MessageListQuery{AccountID: acc.ID, FolderID: inbox.ID, View: "folder"})
	var idA, idB string
	for _, r := range rows {
		if r.EASRemoteID == "17:1" {
			idA = r.ID
		} else if r.EASRemoteID == "17:2" {
			idB = r.ID
		}
	}

	// 先分别打开 A、B 使其正文缓存
	dA0, err := svc.GetMessageDetail(context.Background(), idA)
	if err != nil || !strings.Contains(dA0.BodyHTML, "Cached Body A") {
		t.Fatalf("缓存 A 失败：%v %q", err, dA0.BodyHTML)
	}
	dB0, err := svc.GetMessageDetail(context.Background(), idB)
	if err != nil || !strings.Contains(dB0.BodyHTML, "Cached Body B") {
		t.Fatalf("缓存 B 失败：%v %q", err, dB0.BodyHTML)
	}

	// 服务器交换 A/B 编号并均缺 To 返回：原 ID 保留各自缓存且不受影响，但操作目标必须清空并拒绝
	syncMode.Store(1)
	if _, err := svc.syncEASFolderFirstPage(context.Background(), store, acc, sec, inbox, "17"); err != nil {
		t.Fatal(err)
	}
	sumAAfterSwap, _ := store.GetMessageSummary(idA)
	sumBAfterSwap, _ := store.GetMessageSummary(idB)
	if sumAAfterSwap.EASRemoteID != "" || sumBAfterSwap.EASRemoteID != "" {
		t.Fatalf("换号双缺 To 绝不能按 prevEASByID 错绑：A=%q B=%q", sumAAfterSwap.EASRemoteID, sumBAfterSwap.EASRemoteID)
	}
	if _, gotSID, tErr := svc.resolveEASMessageTarget(context.Background(), store, acc, sec, sumAAfterSwap); tErr == nil {
		t.Fatalf("双缺 To 未核验时 resolveEASMessageTarget(A) 不得返回错绑编号 %q", gotSID)
	}
	for round := 1; round <= 2; round++ {
		if dA, eA := svc.GetMessageDetail(context.Background(), idA); eA != nil || !strings.Contains(dA.BodyHTML, "Cached Body A") || dA.To[0].Email != "a@example.test" {
			t.Fatalf("第 %d 次读缓存 A 应继续返回原正文与 To：%v %q", round, eA, dA.BodyHTML)
		}
		if dB, eB := svc.GetMessageDetail(context.Background(), idB); eB != nil || !strings.Contains(dB.BodyHTML, "Cached Body B") || dB.To[0].Email != "b@example.test" {
			t.Fatalf("第 %d 次读缓存 B 应继续返回原正文与 To：%v %q", round, eB, dB.BodyHTML)
		}
	}

	// 恢复完整 To 后，原 A 绑到新 17:2、原 B 绑到 17:1
	syncMode.Store(2)
	if _, err := svc.syncEASFolderFirstPage(context.Background(), store, acc, sec, inbox, "17"); err != nil {
		t.Fatal(err)
	}
	sumARecov, _ := store.GetMessageSummary(idA)
	if _, gotSID, tErr := svc.resolveEASMessageTarget(context.Background(), store, acc, sec, sumARecov); tErr != nil || gotSID != "17:2" {
		t.Fatalf("恢复完整 To 后原 A 应准确指向 17:2，实际 sid=%q err=%v", gotSID, tErr)
	}

	// 2) 加入 C：完整三条稳定为 3 行；仅返回缺 To 的 C(17:99) 时不增行且不把 17:99 错绑给原 A；C/B/A 三缺到达仍保持 3 行且不乱绑
	syncMode.Store(3)
	if _, err := svc.syncEASFolderFirstPage(context.Background(), store, acc, sec, inbox, "17"); err != nil {
		t.Fatal(err)
	}
	rows3, _ := store.ListMessages(MessageListQuery{AccountID: acc.ID, FolderID: inbox.ID, View: "folder"})
	if len(rows3) != 3 {
		t.Fatalf("三条完整同步应稳定为 3 行，实际 %d", len(rows3))
	}

	syncMode.Store(4)
	if _, err := svc.syncEASFolderFirstPage(context.Background(), store, acc, sec, inbox, "17"); err != nil {
		t.Fatal(err)
	}
	rows4, _ := store.ListMessages(MessageListQuery{AccountID: acc.ID, FolderID: inbox.ID, View: "folder"})
	if len(rows4) != 3 {
		t.Fatalf("仅返回缺 To 的 C 时行数必须稳定为 3，实际 %d", len(rows4))
	}
	sumAPartial, _ := store.GetMessageSummary(idA)
	if _, gotSID, tErr := svc.resolveEASMessageTarget(context.Background(), store, acc, sec, sumAPartial); tErr == nil {
		t.Fatalf("部分刷新仅返回缺 To 的 C 时不得把原 A 指向 %q", gotSID)
	}

	syncMode.Store(5)
	if _, err := svc.syncEASFolderFirstPage(context.Background(), store, acc, sec, inbox, "17"); err != nil {
		t.Fatal(err)
	}
	rows5, _ := store.ListMessages(MessageListQuery{AccountID: acc.ID, FolderID: inbox.ID, View: "folder"})
	if len(rows5) != 3 {
		t.Fatalf("三条缺 To 按 C/B/A 到达行数必须仍为 3，实际 %d", len(rows5))
	}
	for _, r := range rows5 {
		if r.EASRemoteID != "" {
			t.Fatalf("C/B/A 三缺到达未核验时不应擅自绑定任何 ServerId，实际 %s -> %q", r.ID, r.EASRemoteID)
		}
	}
}

func TestWeakFieldsMatchedRejectedUnderAmbiguityAndLegacyCacheInvalidated(t *testing.T) {
	// P0-1：四组矩阵（纯EAS / 混合目录 × 同秒 / 差100ms），旧号响应带相同 Subject/From/Date 但无 To/Cc
	for _, variant := range []string{"纯EAS", "混合目录", "升级EWS", "仅A有编号", "仅B有编号", "不同编号"} {
		mixed := variant == "混合目录" || variant == "升级EWS"
		for _, tc := range []struct {
			name      string
			secondISO string
		}{
			{name: "同秒", secondISO: "2026-12-18T08:00:00Z"},
			{name: "相差100ms", secondISO: "2026-12-18T08:00:00.100Z"},
		} {
			t.Run(variant+"/"+tc.name, func(t *testing.T) {
				var phase atomic.Int32 // 0: 初始, 1: 换号后 17:1 为 B 且 Sync 缺 To/503, 2: 恢复完整 17:9->A 17:1->B
				itemA := easMockFolderItem{serverID: "17:1", toHeader: "Recipient A <a@example.test>", bodyHTML: "<p>Real Body A</p>", dateISO: "2026-12-18T08:00:00Z"}
				itemB := easMockFolderItem{serverID: "17:2", toHeader: "Recipient B <b@example.test>", bodyHTML: "<p>Real Body B</p>", dateISO: tc.secondISO}

				srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method == http.MethodOptions {
						w.Header().Set("MS-ASProtocolVersions", "14.1")
						w.WriteHeader(http.StatusOK)
						return
					}
					rawReq, _ := io.ReadAll(r.Body)
					reqTree, _ := wbxmlDecode(rawReq)
					writeWB := func(node *wbNode) {
						b, _ := wbxmlEncode(node)
						w.Header().Set("Content-Type", "application/vnd.ms-sync.wbxml")
						_, _ = w.Write(b)
					}
					switch r.URL.Query().Get("Cmd") {
					case "Sync":
						col := reqTree.child("Collections").child("Collection")
						colID := col.childText("CollectionId")
						if col.childText("SyncKey") == "0" {
							writeWB(wbElem(cpAirSync, "Sync", wbElem(cpAirSync, "Collections", wbElem(cpAirSync, "Collection",
								wbText(cpAirSync, "SyncKey", "sk-1"), wbText(cpAirSync, "CollectionId", colID), wbText(cpAirSync, "Status", "1")))))
							return
						}
						var addList []easMockFolderItem
						switch phase.Load() {
						case 0:
							addList = []easMockFolderItem{itemA, itemB}
						case 1:
							b1 := itemB
							b1.serverID = "17:1"
							b1.toHeader = ""
							a9 := itemA
							a9.serverID = "17:9"
							a9.toHeader = ""
							addList = []easMockFolderItem{b1, a9}
						case 2:
							b1 := itemB
							b1.serverID = "17:1"
							a9 := itemA
							a9.serverID = "17:9"
							addList = []easMockFolderItem{b1, a9}
						}
						var cmds []*wbNode
						for _, it := range addList {
							app := []*wbNode{
								wbText(cpEmail, "Subject", "弱字段欺骗主题"),
								wbText(cpEmail, "From", "Sender A <sender@example.test>"),
								wbText(cpEmail, "DateReceived", it.dateISO),
								wbText(cpEmail, "Read", "0"),
							}
							if it.toHeader != "" {
								app = append(app, wbText(cpEmail, "To", it.toHeader))
							}
							cmds = append(cmds, wbElem(cpAirSync, "Add", wbText(cpAirSync, "ServerId", it.serverID), wbElem(cpAirSync, "ApplicationData", app...)))
						}
						writeWB(wbElem(cpAirSync, "Sync", wbElem(cpAirSync, "Collections", wbElem(cpAirSync, "Collection",
							wbText(cpAirSync, "SyncKey", "sk-2"), wbText(cpAirSync, "CollectionId", "17"), wbText(cpAirSync, "Status", "1"), wbElem(cpAirSync, "Commands", cmds...)))))
					case "ItemOperations":
						sid := reqTree.child("Fetch").childText("ServerId")
						var chosen easMockFolderItem
						includeTo := false
						switch sid {
						case "17:1":
							if phase.Load() >= 1 {
								chosen = itemB
								includeTo = phase.Load() == 2
							} else {
								chosen = itemA
								includeTo = true
							}
						case "17:2":
							chosen = itemB
							includeTo = phase.Load() == 2
						case "17:9":
							chosen = itemA
							includeTo = phase.Load() == 2
						}
						props := []*wbNode{
							wbText(cpEmail, "Subject", "弱字段欺骗主题"),
							wbText(cpEmail, "From", "Sender A <sender@example.test>"),
							wbText(cpEmail, "DateReceived", chosen.dateISO),
							wbElem(cpAirSyncBase, "Body", wbText(cpAirSyncBase, "Type", "2"), wbText(cpAirSyncBase, "Data", chosen.bodyHTML)),
						}
						if includeTo {
							props = append(props, wbText(cpEmail, "To", chosen.toHeader))
						}
						writeWB(wbElem(cpItemOperations, "ItemOperations",
							wbText(cpItemOperations, "Status", "1"),
							wbElem(cpItemOperations, "Response", wbElem(cpItemOperations, "Fetch",
								wbText(cpItemOperations, "Status", "1"),
								wbElem(cpItemOperations, "Properties", props...),
							)),
						))
					default:
						http.NotFound(w, r)
					}
				}))
				defer srv.Close()

				dir := t.TempDir()
				store, err := openMailStore(dir)
				if err != nil {
					t.Fatal(err)
				}
				creds := newCredentialStoreWithBackend(newMemorySecretBackend())
				acc := Account{
					ID: "acc-weak-p01", Label: "测试账号", Email: "me@example.test",
					Provider: ProviderExchangeEWS, Endpoint: srv.URL + "/EWS/Exchange.asmx",
					EASFallbackEndpoint: srv.URL + "/Microsoft-Server-ActiveSync", AuthMode: "basic", Username: "me@example.test",
				}
				if !mixed {
					acc.Provider = ProviderExchangeEAS
					acc.Endpoint = acc.EASFallbackEndpoint
					acc.EASFallbackEndpoint = ""
				}
				_ = store.UpsertAccount(acc)
				sec := AccountSecret{AuthMode: "basic", Username: "me@example.test", Password: "p", DeviceID: "DEV1234567890", ProtocolVersion: "14.1", PolicyKey: "PK-1"}
				_ = creds.SaveAccountSecret(acc.ID, sec)
				folders, _ := store.UpsertFoldersDual(acc.ID, []Folder{{DisplayName: "收件箱", FolderType: "inbox", EASRemoteID: "17"}}, true)
				inbox := folders[0]
				if mixed {
					_ = store.UpsertMessageSummariesDual([]MessageSummary{{
						ID: messageLocalID(acc.ID, "ews-unrel"), AccountID: acc.ID, FolderID: inbox.ID,
						RemoteID: "ews-unrel", Subject: "无关", SenderEmail: "other@example.test", ReceivedAt: time.Now().UnixMilli(),
					}}, false)
				}
				svc := &MailService{store: store, creds: creds, ewsClient: newEWSClient(srv.Client().Transport), easClient: newEASClient(srv.Client())}
				if _, err := svc.syncEASFolderFirstPage(context.Background(), store, acc, sec, inbox, "17"); err != nil {
					t.Fatal(err)
				}
				rows, _ := store.ListMessages(MessageListQuery{AccountID: acc.ID, FolderID: inbox.ID, View: "folder"})
				var idA, idB string
				for _, r := range rows {
					if r.EASRemoteID == "17:1" {
						idA = r.ID
					} else if r.EASRemoteID == "17:2" {
						idB = r.ID
					}
				}

				for i, id := range []string{idA, idB} {
					m, err := store.GetMessageSummary(id)
					if err != nil {
						t.Fatal(err)
					}
					viaEAS := true
					switch {
					case variant == "升级EWS" && i == 1:
						m.RemoteID, m.ID, m.EASRemoteID = "ews-alt", "alt", ""
						viaEAS = false
					case variant == "不同编号" || variant == "仅A有编号" && i == 0 || variant == "仅B有编号" && i == 1:
						m.InternetMessageID = fmt.Sprintf("synthetic-%d", i)
					default:
						continue
					}
					stored, err := store.UpsertMessageSummariesDualIdentities([]MessageSummary{m}, viaEAS)
					if err != nil || len(stored) != 1 || stored[0].ID != id {
						t.Fatalf("升级未复用原行 %v", err)
					}
				}
				// 换号且 ItemOperations(17:1) 返回相同 Subject/From/Date（无 To/Cc）：绝不能仅凭弱字段放行或污染 A 缓存
				phase.Store(1)
				for round := 1; round <= 2; round++ {
					if _, err := svc.GetMessageDetail(context.Background(), idA); err == nil {
						t.Fatalf("第 %d 次打开原 A 命中弱字段无 To 响应时必须拒绝", round)
					}
					if _, _, bodyText, cached, _ := store.GetCachedBody(idA); cached {
						t.Fatalf("第 %d 次拒绝后不得把 B 正文写入 A 缓存：%q", round, bodyText)
					}
				}

				// 版本 2 与已误升到版本 3 的错误缓存必须同时覆盖，连续重开不得恢复脏数据。
				reopened := store
				defer func() { _ = reopened.Close() }()
				for _, version := range []int{2, 3} {
					if err := reopened.SaveCachedBody(idA, "html", itemB.bodyHTML, "Real Body B", 50); err != nil {
						t.Fatal(err)
					}
					if err := reopened.UpsertAttachments(idA, []AttachmentMeta{{ID: "test-attachment", MessageID: idA, RemoteID: "17:1:0", Name: "合成附件"}}); err != nil {
						t.Fatal(err)
					}
					if _, err := reopened.db.Exec("UPDATE message_bodies SET cache_version=? WHERE message_id=?", version, idA); err != nil {
						t.Fatal(err)
					}
					for range 2 {
						if err := reopened.Close(); err != nil {
							t.Fatal(err)
						}
						next, err := openMailStore(dir)
						if err != nil {
							t.Fatal(err)
						}
						reopened = next
						var count int
						if err := reopened.db.QueryRow("SELECT (SELECT count(*) FROM message_bodies WHERE message_id=?1)+(SELECT count(*) FROM attachments WHERE message_id=?1)+(SELECT count(*) FROM messages_fts WHERE message_id=?1 AND body_text!='')+(SELECT body_cached FROM messages WHERE id=?1)", idA).Scan(&count); err != nil || count != 0 {
							t.Fatalf("版本 %d 清理后仍有 %d 项残留 %v", version, count, err)
						}
					}
				}
				// 恢复完整摘要后打开 A 与 B 均应返回各自真实正文
				phase.Store(2)
				svc2 := &MailService{store: reopened, creds: creds, ewsClient: newEWSClient(srv.Client().Transport), easClient: newEASClient(srv.Client())}
				if _, err := svc2.syncEASFolderFirstPage(context.Background(), reopened, acc, sec, inbox, "17"); err != nil {
					t.Fatal(err)
				}
				dA, err := svc2.GetMessageDetail(context.Background(), idA)
				if err != nil || !strings.Contains(dA.BodyHTML, "Real Body A") {
					t.Fatalf("恢复后打开原 A 失败或正文错：err=%v body=%q", err, dA.BodyHTML)
				}
				dB, err := svc2.GetMessageDetail(context.Background(), idB)
				if err != nil || !strings.Contains(dB.BodyHTML, "Real Body B") {
					t.Fatalf("恢复后打开原 B 失败或正文错：err=%v body=%q", err, dB.BodyHTML)
				}
			})
		}
	}
}

func TestSharedCcCannotVerifyProbeOrSearchLongIDUnderDifferentTo(t *testing.T) {
	// P0-2：A、B To 不同但共享 Cc；先探测 B 仅返回共享 Cc（无 To），或直接探测不可用但 Search 返回 B 的 LongId -> 均拒绝污染 A
	for _, viaSearchFallback := range []bool{false, true} {
		name := "待核表探测拒绝仅共享Cc"
		if viaSearchFallback {
			name = "SearchLongId拒绝仅共享Cc"
		}
		t.Run(name, func(t *testing.T) {
			var swapped atomic.Bool
			var allowFullProbeA atomic.Bool

			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodOptions {
					w.Header().Set("MS-ASProtocolVersions", "14.1")
					w.WriteHeader(http.StatusOK)
					return
				}
				rawReq, _ := io.ReadAll(r.Body)
				reqTree, _ := wbxmlDecode(rawReq)
				writeWB := func(node *wbNode) {
					b, _ := wbxmlEncode(node)
					w.Header().Set("Content-Type", "application/vnd.ms-sync.wbxml")
					_, _ = w.Write(b)
				}
				switch r.URL.Query().Get("Cmd") {
				case "Sync":
					col := reqTree.child("Collections").child("Collection")
					if col.childText("SyncKey") == "0" {
						writeWB(wbElem(cpAirSync, "Sync", wbElem(cpAirSync, "Collections", wbElem(cpAirSync, "Collection",
							wbText(cpAirSync, "SyncKey", "sk-1"), wbText(cpAirSync, "CollectionId", "17"), wbText(cpAirSync, "Status", "1")))))
						return
					}
					var cmds []*wbNode
					addNode := func(sid, to, cc string) {
						app := []*wbNode{
							wbText(cpEmail, "Subject", "共享抄送人消歧"),
							wbText(cpEmail, "From", "Sender A <sender@example.test>"),
							wbText(cpEmail, "DateReceived", "2026-12-18T08:00:00Z"),
						}
						if to != "" {
							app = append(app, wbText(cpEmail, "To", to))
						}
						if cc != "" {
							app = append(app, wbText(cpEmail, "Cc", cc))
						}
						cmds = append(cmds, wbElem(cpAirSync, "Add", wbText(cpAirSync, "ServerId", sid), wbElem(cpAirSync, "ApplicationData", app...)))
					}
					if !swapped.Load() {
						addNode("17:1", "Recipient A <a@example.test>", "Shared Cc <sharedcc@example.test>")
						addNode("17:2", "Recipient B <b@example.test>", "Shared Cc <sharedcc@example.test>")
					} else {
						// B 在前、A 在后且两摘要均省略 To 和 Cc
						addNode("17:1", "", "")
						addNode("17:9", "", "")
					}
					writeWB(wbElem(cpAirSync, "Sync", wbElem(cpAirSync, "Collections", wbElem(cpAirSync, "Collection",
						wbText(cpAirSync, "SyncKey", "sk-2"), wbText(cpAirSync, "CollectionId", "17"), wbText(cpAirSync, "Status", "1"), wbElem(cpAirSync, "Commands", cmds...)))))
				case "ItemOperations":
					fetch := reqTree.child("Fetch")
					sid := fetch.childText("ServerId")
					longID := fetch.childText("LongId")
					if viaSearchFallback && sid != "" && swapped.Load() {
						writeWB(wbElem(cpItemOperations, "ItemOperations", wbText(cpItemOperations, "Status", "1"),
							wbElem(cpItemOperations, "Response", wbElem(cpItemOperations, "Fetch", wbText(cpItemOperations, "Status", "6")))))
						return
					}
					var props []*wbNode
					if longID == "long-B" || sid == "17:1" {
						// B 的响应：有相同 Subject/From/Date 与共享 Cc，但故意省略 To
						props = []*wbNode{
							wbText(cpEmail, "Subject", "共享抄送人消歧"),
							wbText(cpEmail, "From", "Sender A <sender@example.test>"),
							wbText(cpEmail, "DateReceived", "2026-12-18T08:00:00Z"),
							wbText(cpEmail, "Cc", "Shared Cc <sharedcc@example.test>"),
							wbElem(cpAirSyncBase, "Body", wbText(cpAirSyncBase, "Type", "2"), wbText(cpAirSyncBase, "Data", "<p>Wrong Body B SharedCc</p>")),
						}
					} else if sid == "17:9" && allowFullProbeA.Load() {
						props = []*wbNode{
							wbText(cpEmail, "Subject", "共享抄送人消歧"),
							wbText(cpEmail, "From", "Sender A <sender@example.test>"),
							wbText(cpEmail, "DateReceived", "2026-12-18T08:00:00Z"),
							wbText(cpEmail, "To", "Recipient A <a@example.test>"),
							wbText(cpEmail, "Cc", "Shared Cc <sharedcc@example.test>"),
							wbElem(cpAirSyncBase, "Body", wbText(cpAirSyncBase, "Type", "2"), wbText(cpAirSyncBase, "Data", "<p>True Body A</p>")),
						}
					} else {
						writeWB(wbElem(cpItemOperations, "ItemOperations", wbText(cpItemOperations, "Status", "1"),
							wbElem(cpItemOperations, "Response", wbElem(cpItemOperations, "Fetch", wbText(cpItemOperations, "Status", "6")))))
						return
					}
					writeWB(wbElem(cpItemOperations, "ItemOperations", wbText(cpItemOperations, "Status", "1"),
						wbElem(cpItemOperations, "Response", wbElem(cpItemOperations, "Fetch", wbText(cpItemOperations, "Status", "1"),
							wbElem(cpItemOperations, "Properties", props...)))))
				case "Search":
					if !viaSearchFallback {
						http.NotFound(w, r)
						return
					}
					writeWB(wbElem(cpSearch, "Search",
						wbText(cpSearch, "Status", "1"),
						wbElem(cpSearch, "Response",
							wbElem(cpSearch, "Store",
								wbText(cpSearch, "Status", "1"),
								wbElem(cpSearch, "Result",
									wbText(cpSearch, "LongId", "long-B"),
									wbText(cpSearch, "CollectionId", "17"),
									wbElem(cpSearch, "Properties",
										wbText(cpEmail, "Subject", "共享抄送人消歧"),
										wbText(cpEmail, "From", "Sender A <sender@example.test>"),
										wbText(cpEmail, "DateReceived", "2026-12-18T08:00:00Z"),
									),
								),
							),
						),
					))
				}
			}))
			defer srv.Close()

			store, err := openMailStore(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			creds := newCredentialStoreWithBackend(newMemorySecretBackend())
			acc := Account{ID: "acc-shared-cc", Label: "测试 EAS", Email: "me@example.test", Provider: ProviderExchangeEAS, Endpoint: srv.URL + "/Microsoft-Server-ActiveSync", AuthMode: "basic", Username: "me@example.test"}
			_ = store.UpsertAccount(acc)
			sec := AccountSecret{AuthMode: "basic", Username: "me@example.test", Password: "p", DeviceID: "DEV1234567890", ProtocolVersion: "14.1", PolicyKey: "PK-1"}
			_ = creds.SaveAccountSecret(acc.ID, sec)
			folders, _ := store.UpsertFoldersDual(acc.ID, []Folder{{DisplayName: "收件箱", FolderType: "inbox", EASRemoteID: "17"}}, true)
			inbox := folders[0]
			svc := &MailService{store: store, creds: creds, easClient: newEASClient(srv.Client())}

			if _, err := svc.syncEASFolderFirstPage(context.Background(), store, acc, sec, inbox, "17"); err != nil {
				t.Fatal(err)
			}
			rows, _ := store.ListMessages(MessageListQuery{AccountID: acc.ID, FolderID: inbox.ID, View: "folder"})
			var idA string
			var sumA MessageSummary
			for _, r := range rows {
				if r.EASRemoteID == "17:1" {
					idA = r.ID
					sumA = r
				}
			}

			// 换号 + 省略 To/Cc：两候选写入待核表
			swapped.Store(true)
			if _, err := svc.syncEASFolderFirstPage(context.Background(), store, acc, sec, inbox, "17"); err != nil {
				t.Fatal(err)
			}
			if _, err := svc.GetMessageDetail(context.Background(), idA); err == nil {
				t.Fatalf("仅共享 Cc 而无区分 To 时绝不能把 B 正文返给原 A")
			}
			afterA, _ := store.GetMessageSummary(idA)
			if afterA.EASRemoteID != "" {
				t.Fatalf("不得误把 B 的 ServerId 确认给 A，实际 %q", afterA.EASRemoteID)
			}
			if pending := store.GetPendingEASRemoteIDs(acc.ID, inbox.ID, sumA); len(pending) != 2 {
				t.Fatalf("未确认前待核表应仍保留 2 个候选，实际 %+v", pending)
			}
			if _, _, bodyText, cached, _ := store.GetCachedBody(idA); cached {
				t.Fatalf("不得将 B 缓存到 A，实际 %q", bodyText)
			}

			// 待核表探测若返回明确区分兄弟 B 的 To=a@example.test，必须成功核定并连续两次正确打开 A
			if !viaSearchFallback {
				allowFullProbeA.Store(true)
				for round := 1; round <= 2; round++ {
					dA, err := svc.GetMessageDetail(context.Background(), idA)
					if err != nil || !strings.Contains(dA.BodyHTML, "True Body A") {
						t.Fatalf("第 %d 次通过完整区分 To 核验 A 失败：err=%v body=%q", round, err, dA.BodyHTML)
					}
				}
				confirmedA, _ := store.GetMessageSummary(idA)
				if confirmedA.EASRemoteID != "17:9" {
					t.Fatalf("核验通过后 A 应绑到 17:9，实际 %q", confirmedA.EASRemoteID)
				}
			}
		})
	}
}

func TestPendingProbeLateResponseDoesNotOverwriteCompleteResyncOrMove(t *testing.T) {
	// P0-3 + P0-4：
	// 1) 在途探测遇完整重刷：A 已绑定 17:9 且待核表清零，释放旧 17:1 响应不得覆盖回 17:1
	// 2) 在途探测遇 MoveMessageLocalDual 跨目录移动：释放旧目录响应不得跨目录写入源号
	// 3) P0-4：使用换号前保存的旧摘要（仍带 EASRemoteID=17:1）调用 resolveEASMessageTarget，待核表未核定时必须拒绝
	for _, scenario := range []string{"resync", "move", "roundtrip", "syncMove", "ewsMove", "ewsReuse"} {
		t.Run(scenario, func(t *testing.T) {
			var syncPhase atomic.Int32 // 0: 初始 17:1/17:2, 1: 缺To 17:2/17:1, 2: 恢复 17:9/17:2
			var blockProbe atomic.Bool
			probeStarted := make(chan struct{})
			releaseProbe := make(chan struct{})
			var probeOnce sync.Once

			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodOptions {
					w.Header().Set("MS-ASProtocolVersions", "14.1")
					w.WriteHeader(http.StatusOK)
					return
				}
				rawReq, _ := io.ReadAll(r.Body)
				reqTree, _ := wbxmlDecode(rawReq)
				writeWB := func(node *wbNode) {
					b, _ := wbxmlEncode(node)
					w.Header().Set("Content-Type", "application/vnd.ms-sync.wbxml")
					_, _ = w.Write(b)
				}
				switch r.URL.Query().Get("Cmd") {
				case "Sync":

					if blockProbe.Load() && scenario == "syncMove" {
						probeOnce.Do(func() { close(probeStarted) })
						<-releaseProbe
						writeWB(wbElem(cpAirSync, "Sync", wbElem(cpAirSync, "Collections", wbElem(cpAirSync, "Collection", wbText(cpAirSync, "SyncKey", "sk-2"), wbText(cpAirSync, "CollectionId", "17"), wbText(cpAirSync, "Status", "1")))))
						return
					}
					col := reqTree.child("Collections").child("Collection")
					// 初始故意回送源目录。只有在目的目录明确确认后才能使用该编号。
					responseFolder, firstID := "17", "17:1"
					if col.childText("CollectionId") == "20" && syncPhase.Load() == 3 {
						responseFolder = "20"
						if scenario == "ewsMove" {
							firstID = "20:7"
						}
					}
					if col.childText("SyncKey") == "0" {
						writeWB(wbElem(cpAirSync, "Sync", wbElem(cpAirSync, "Collections", wbElem(cpAirSync, "Collection",
							wbText(cpAirSync, "SyncKey", "sk-1"), wbText(cpAirSync, "CollectionId", responseFolder), wbText(cpAirSync, "Status", "1")))))
						return
					}
					var cmds []*wbNode
					switch syncPhase.Load() {
					case 0, 3:
						cmds = append(cmds,
							wbElem(cpAirSync, "Add", wbText(cpAirSync, "ServerId", firstID), wbElem(cpAirSync, "ApplicationData",
								wbText(cpEmail, "Subject", "并发代次防护"), wbText(cpEmail, "From", "Sender A <sender@example.test>"), wbText(cpEmail, "DateReceived", "2026-12-18T08:00:00Z"), wbText(cpEmail, "To", "Recipient A <a@example.test>"))),
							wbElem(cpAirSync, "Add", wbText(cpAirSync, "ServerId", "17:2"), wbElem(cpAirSync, "ApplicationData",
								wbText(cpEmail, "Subject", "并发代次防护"), wbText(cpEmail, "From", "Sender A <sender@example.test>"), wbText(cpEmail, "DateReceived", "2026-12-18T08:00:00.100Z"), wbText(cpEmail, "To", "Recipient B <b@example.test>"))),
						)
					case 1:
						cmds = append(cmds,
							wbElem(cpAirSync, "Add", wbText(cpAirSync, "ServerId", "17:2"), wbElem(cpAirSync, "ApplicationData",
								wbText(cpEmail, "Subject", "并发代次防护"), wbText(cpEmail, "From", "Sender A <sender@example.test>"), wbText(cpEmail, "DateReceived", "2026-12-18T08:00:00.100Z"))),
							wbElem(cpAirSync, "Add", wbText(cpAirSync, "ServerId", "17:1"), wbElem(cpAirSync, "ApplicationData",
								wbText(cpEmail, "Subject", "并发代次防护"), wbText(cpEmail, "From", "Sender A <sender@example.test>"), wbText(cpEmail, "DateReceived", "2026-12-18T08:00:00Z"))),
						)
					default:
						cmds = append(cmds,
							wbElem(cpAirSync, "Add", wbText(cpAirSync, "ServerId", "17:9"), wbElem(cpAirSync, "ApplicationData",
								wbText(cpEmail, "Subject", "并发代次防护"), wbText(cpEmail, "From", "Sender A <sender@example.test>"), wbText(cpEmail, "DateReceived", "2026-12-18T08:00:00Z"), wbText(cpEmail, "To", "Recipient A <a@example.test>"))),
							wbElem(cpAirSync, "Add", wbText(cpAirSync, "ServerId", "17:2"), wbElem(cpAirSync, "ApplicationData",
								wbText(cpEmail, "Subject", "并发代次防护"), wbText(cpEmail, "From", "Sender A <sender@example.test>"), wbText(cpEmail, "DateReceived", "2026-12-18T08:00:00.100Z"), wbText(cpEmail, "To", "Recipient B <b@example.test>"))),
						)
					}
					writeWB(wbElem(cpAirSync, "Sync", wbElem(cpAirSync, "Collections", wbElem(cpAirSync, "Collection",
						wbText(cpAirSync, "SyncKey", "sk-2"), wbText(cpAirSync, "CollectionId", responseFolder), wbText(cpAirSync, "Status", "1"), wbElem(cpAirSync, "Commands", cmds...)))))
				case "ItemOperations":
					sid := reqTree.child("Fetch").childText("ServerId")
					if blockProbe.Load() && sid == "17:1" {
						probeOnce.Do(func() { close(probeStarted) })
						<-releaseProbe
					}
					toHdr := "Recipient A <a@example.test>"
					body := "<p>Body A</p>"
					if sid == "17:2" {
						toHdr = "Recipient B <b@example.test>"
						body = "<p>Body B</p>"
					}
					writeWB(wbElem(cpItemOperations, "ItemOperations", wbText(cpItemOperations, "Status", "1"),
						wbElem(cpItemOperations, "Response", wbElem(cpItemOperations, "Fetch", wbText(cpItemOperations, "Status", "1"),
							wbElem(cpItemOperations, "Properties",
								wbText(cpEmail, "Subject", "并发代次防护"),
								wbText(cpEmail, "From", "Sender A <sender@example.test>"),
								wbText(cpEmail, "To", toHdr),
								wbElem(cpAirSyncBase, "Body", wbText(cpAirSyncBase, "Type", "2"), wbText(cpAirSyncBase, "Data", body)),
							)))))
				}
			}))
			defer srv.Close()

			store, err := openMailStore(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			creds := newCredentialStoreWithBackend(newMemorySecretBackend())
			acc := Account{ID: "acc-p03-" + scenario, Label: "测试 EAS", Email: "me@example.test", Provider: ProviderExchangeEAS, Endpoint: srv.URL + "/Microsoft-Server-ActiveSync", AuthMode: "basic", Username: "me@example.test"}
			_ = store.UpsertAccount(acc)
			sec := AccountSecret{AuthMode: "basic", Username: "me@example.test", Password: "p", DeviceID: "DEV1234567890", ProtocolVersion: "14.1", PolicyKey: "PK-1"}
			_ = creds.SaveAccountSecret(acc.ID, sec)
			folders, _ := store.UpsertFoldersDual(acc.ID, []Folder{
				{DisplayName: "收件箱", FolderType: "inbox", EASRemoteID: "17"},
				{DisplayName: "目标夹", FolderType: "custom", EASRemoteID: "20"},
			}, true)
			var inbox, targetFolder Folder
			for _, f := range folders {
				if f.EASRemoteID == "17" {
					inbox = f
				} else {
					targetFolder = f
				}
			}
			svc := &MailService{store: store, creds: creds, easClient: newEASClient(srv.Client())}

			// 首次完整同步并记录刷新前的旧 A 摘要快照（EASRemoteID="17:1"）
			if _, err := svc.syncEASFolderFirstPage(context.Background(), store, acc, sec, inbox, "17"); err != nil {
				t.Fatal(err)
			}
			rows, _ := store.ListMessages(MessageListQuery{AccountID: acc.ID, FolderID: inbox.ID, View: "folder"})
			var staleA MessageSummary
			for _, r := range rows {
				if r.EASRemoteID == "17:1" {
					staleA = r
				}
			}
			if staleA.ID == "" {
				t.Fatalf("未找到初始 A 行：%+v", rows)
			}

			if scenario == "ewsMove" || scenario == "ewsReuse" {
				if err := store.MoveMessageLocalDual(staleA.ID, targetFolder.ID, "ews-alt", false); err != nil {
					t.Fatal(err)
				}
				fresh, err := store.GetMessageSummary(staleA.ID)
				if err != nil || easMessageRemoteID(fresh) != "" {
					t.Fatalf("跨目录移动后不应保留源编号 %v", err)
				}
				for _, m := range []MessageSummary{staleA, fresh} {
					if _, sid, err := svc.resolveEASMessageTarget(context.Background(), store, acc, sec, m); err == nil || sid != "" {
						t.Fatal("未确认目标编号时必须拒绝解析")
					}
				}
				syncPhase.Store(3)
				want := "20:7"
				if scenario == "ewsReuse" {
					want = "17:1"
				}
				f, sid, err := svc.resolveEASMessageTarget(context.Background(), store, acc, sec, fresh)
				if err != nil || sid != want || f.ID != targetFolder.ID {
					t.Fatalf("目的目录重新确认后应可解析 %v", err)
				}
				return
			}
			// 进入双缺 To 模式后，数据库两行均清空映射且入待核表
			syncPhase.Store(1)
			if _, err := svc.syncEASFolderFirstPage(context.Background(), store, acc, sec, inbox, "17"); err != nil {
				t.Fatal(err)
			}
			latestA, _ := store.GetMessageSummary(staleA.ID)
			if _, _, errStale := svc.resolveEASMessageTarget(context.Background(), store, acc, sec, staleA); errStale == nil {
				t.Fatalf("P0-4：使用刷新前旧快照调用 resolveEASMessageTarget 在待核态必须拒绝，实际放行")
			}
			if _, _, errLatest := svc.resolveEASMessageTarget(context.Background(), store, acc, sec, latestA); errLatest == nil {
				t.Fatalf("P0-4：使用最新库摘要调用 resolveEASMessageTarget 在待核态必须拒绝，实际放行")
			}

			// 发起在途待核验探测并在 ItemOperations(17:1) 阻塞
			blockProbe.Store(true)
			done := make(chan struct{})
			go func() {
				defer close(done)
				if scenario == "syncMove" {
					if _, sid, err := svc.resolveEASMessageTarget(context.Background(), store, acc, sec, latestA); err == nil || sid != "" {
						t.Error("阻塞同步后返回了错配的操作目标")
					}
					return
				}
				_, _ = svc.probePendingEASBody(context.Background(), store, acc, sec, inbox, latestA)
			}()
			select {
			case <-probeStarted:
			case <-time.After(5 * time.Second):
				close(releaseProbe)
				t.Fatal("等待阻塞请求超时")
			}

			syncPhase.Store(2)
			if scenario == "resync" {
				if _, err := svc.syncEASFolderFirstPage(context.Background(), store, acc, sec, inbox, "17"); err != nil {
					close(releaseProbe)
					<-done
					t.Fatal(err)
				}
			} else {
				if err := store.MoveMessageLocalDual(staleA.ID, targetFolder.ID, "20:5", true); err != nil {
					close(releaseProbe)
					<-done
					t.Fatal(err)
				}
			}

			if scenario == "roundtrip" {
				if err := store.MoveMessageLocalDual(staleA.ID, inbox.ID, "", true); err != nil {
					close(releaseProbe)
					<-done
					t.Fatal(err)
				}
			}
			close(releaseProbe)
			<-done

			afterA, _ := store.GetMessageSummary(staleA.ID)
			if scenario == "resync" {
				if afterA.EASRemoteID != "17:9" {
					t.Fatalf("晚到探测响应不得覆盖完整重刷确认的新映射 17:9，实际 %q", afterA.EASRemoteID)
				}
				if _, gotSID, tErr := svc.resolveEASMessageTarget(context.Background(), store, acc, sec, afterA); tErr != nil || gotSID != "17:9" {
					t.Fatalf("操作目标必须返回 17:9，实际 %q err=%v", gotSID, tErr)
				}
			} else {
				if scenario == "roundtrip" {
					if afterA.FolderID != inbox.ID || easMessageRemoteID(afterA) != "" || store.HasPendingMappingsForMessage(afterA) {
						t.Fatal("往返移动后旧候选或源编号仍然有效")
					}
					return
				}
				if afterA.FolderID != targetFolder.ID || afterA.EASRemoteID != "20:5" {
					t.Fatalf("跨目录移动后晚到旧目录探测不得覆盖目标目录编号 20:5，实际 folder=%q eas=%q", afterA.FolderID, afterA.EASRemoteID)
				}
			}
		})
	}
}

func TestPendingMappingsCleanedOnOrphanMigrateAccountFolderDeleteAndReset(t *testing.T) {
	dir := t.TempDir()
	store, err := openMailStore(dir)
	if err != nil {
		t.Fatal(err)
	}

	acc1 := Account{ID: "acc-clean-1", Label: "账号1", Email: "u1@example.test", Provider: ProviderExchangeEAS}
	acc2 := Account{ID: "acc-clean-2", Label: "账号2", Email: "u2@example.test", Provider: ProviderExchangeEAS}
	_ = store.UpsertAccount(acc1)
	_ = store.UpsertAccount(acc2)
	f1 := Folder{ID: "f-clean-1", AccountID: acc1.ID, RemoteID: "r1", DisplayName: "Folder1", FolderType: "inbox"}
	f2 := Folder{ID: "f-clean-2", AccountID: acc1.ID, RemoteID: "r2", DisplayName: "Folder2", FolderType: "custom"}
	f3 := Folder{ID: "f-clean-3", AccountID: acc2.ID, RemoteID: "r3", DisplayName: "Folder3", FolderType: "inbox"}
	_ = store.UpsertFolders([]Folder{f1, f2, f3})

	now := time.Now().UnixMilli()
	countPending := func(where string, args ...any) int {
		var c int
		_ = store.db.QueryRow(`SELECT COUNT(*) FROM eas_pending_mappings WHERE `+where, args...).Scan(&c)
		return c
	}

	// 1. 在不同文件夹通过双缺 To 写入待核候选
	seedPending := func(acc Account, fld Folder, subj string) {
		m1 := MessageSummary{AccountID: acc.ID, FolderID: fld.ID, EASRemoteID: "17:1", Subject: subj, SenderEmail: "sender@example.test", To: []EmailAddress{{Name: "A", Email: "a@example.test"}}, ReceivedAt: now}
		m2 := MessageSummary{AccountID: acc.ID, FolderID: fld.ID, EASRemoteID: "17:2", Subject: subj, SenderEmail: "sender@example.test", To: []EmailAddress{{Name: "B", Email: "b@example.test"}}, ReceivedAt: now + 100}
		_ = store.UpsertMessageSummariesDual([]MessageSummary{m1, m2}, true)
		m1.To, m2.To = nil, nil
		_ = store.UpsertMessageSummariesDual([]MessageSummary{m1, m2}, true)
	}
	seedPending(acc1, f1, "重置目录待核主题")
	seedPending(acc1, f2, "单删目录待核主题")
	seedPending(acc2, f3, "删号级联待核主题")

	// 额外插入两条孤立记录（账号不存在、目录不存在）
	_, _ = store.db.Exec(`INSERT INTO eas_pending_mappings (account_id, folder_id, fp_key, eas_remote_id, sync_generation, updated_at) VALUES ('ghost-acc', ?, 'fp1', '1:1', 1, ?)`, f1.ID, now)
	_, _ = store.db.Exec(`INSERT INTO eas_pending_mappings (account_id, folder_id, fp_key, eas_remote_id, sync_generation, updated_at) VALUES (?, 'ghost-fld', 'fp2', '1:2', 1, ?)`, acc1.ID, now)

	ghost := easFolderGenMetaKey(acc1.ID, "orphan")
	if _, err := store.db.Exec("INSERT INTO app_meta(key,value) VALUES (?, '5')", ghost); err != nil {
		t.Fatal(err)
	}
	checkGen := func(key string, want int) {
		t.Helper()
		var count int
		if err := store.db.QueryRow("SELECT COUNT(*) FROM app_meta WHERE key=?", key).Scan(&count); err != nil || count != want {
			t.Fatalf("目录代次键数量期望 %d 实得 %d %v", want, count, err)
		}
	}
	// 2. 重开数据库验证 migrate() 自动清理孤立行
	_ = store.Close()
	store, err = openMailStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if got := countPending("account_id = 'ghost-acc' OR folder_id = 'ghost-fld'"); got != 0 {
		t.Fatalf("migrate 必须清理所有孤立待核记录，实际残留 %d 条", got)
	}

	checkGen(ghost, 0)
	checkGen(easFolderGenMetaKey(acc2.ID, f3.ID), 1)
	// 3. 目录同步重置后仅刷新其他指纹：旧指纹候选必须清空且不可跨周期复用
	if err := store.InvalidateFolderEASRemoteIDs(acc1.ID, f1.ID); err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateFolderCursor(f1.ID, "", false); err != nil {
		t.Fatal(err)
	}
	otherMsg := MessageSummary{AccountID: acc1.ID, FolderID: f1.ID, EASRemoteID: "17:50", Subject: "完全不同新主题", SenderEmail: "other@example.test", To: []EmailAddress{{Name: "X", Email: "x@example.test"}}, ReceivedAt: now + 50000}
	if err := store.UpsertMessageSummariesDual([]MessageSummary{otherMsg}, true); err != nil {
		t.Fatal(err)
	}
	if got := countPending("account_id = ? AND folder_id = ?", acc1.ID, f1.ID); got != 0 {
		t.Fatalf("目录重置并仅刷新其他指纹后不得残留旧待核记录，实际 %d 条", got)
	}

	// 4. 单独删除目录与删除含多目录账号均必须清空各自待核表记录
	if err := store.DeleteFolderLocal(f2.ID); err != nil {
		t.Fatal(err)
	}
	if got := countPending("folder_id = ?", f2.ID); got != 0 {
		t.Fatalf("DeleteFolderLocal 后不得残留待核记录，实际 %d 条", got)
	}
	if err := store.DeleteAccountLocal(acc2.ID); err != nil {
		t.Fatal(err)
	}
	checkGen(easFolderGenMetaKey(acc2.ID, f3.ID), 0)
	checkGen(easFolderGenMetaKey(acc1.ID, f1.ID), 1)
	checkGen(easFolderGenMetaKey(acc1.ID, f2.ID), 0)
	if got := countPending("account_id = ?", acc2.ID); got != 0 {
		t.Fatalf("DeleteAccountLocal 后不得残留待核记录，实际 %d 条", got)
	}
}

func newEASProofFixture(t *testing.T) (*MailStore, MessageSummary) {
	t.Helper()
	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.UpsertAccount(Account{ID: "account", Provider: ProviderExchangeEAS, Email: "account@example.test"}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertFolders([]Folder{{ID: "folder", AccountID: "account", RemoteID: "17"}, {ID: "target", AccountID: "account", RemoteID: "18"}}); err != nil {
		t.Fatal(err)
	}
	m := MessageSummary{ID: "original", AccountID: "account", FolderID: "folder", RemoteID: "eas:17:1", EASRemoteID: "17:1", Subject: "合成指纹", SenderEmail: "sender@example.test", ReceivedAt: 1700000000000, To: []EmailAddress{{Email: "a@example.test"}}, Cc: []EmailAddress{{Email: "group@example.test"}}, InternetMessageID: "mid-a", BodyPreview: "preview-alpha"}
	if err := store.UpsertMessageSummaries([]MessageSummary{m}); err != nil {
		t.Fatal(err)
	}
	return store, m
}

func TestEASBodyProofRequiresExclusiveEvidence(t *testing.T) {
	store, a := newEASProofFixture(t)
	weak := RemoteBodyResult{Subject: a.Subject, SenderEmail: a.SenderEmail, ReceivedAt: a.ReceivedAt, Cc: a.Cc}
	if ok, _ := verifyEASBodyForTarget(store, a, weak, false); !ok {
		t.Fatal("单封邮件误拒")
	}
	b := a
	b.ID, b.RemoteID, b.EASRemoteID, b.InternetMessageID = "other", "ews-other", "", "mid-b"
	b.To = []EmailAddress{{Email: "b@example.test"}}
	b.BodyPreview = "preview-beta"
	if err := store.UpsertMessageSummaries([]MessageSummary{b}); err != nil {
		t.Fatal(err)
	}
	if err := store.saveFetchedBody(a, weak, true, 50); err == nil {
		t.Fatal("写事务未发现新增的同指纹候选")
	}
	for _, tc := range []struct {
		name, mid, body string
		to              []EmailAddress
		want            bool
	}{
		{"共享抄送", "", "", nil, false},
		{"响应编号", "mid-a", "", nil, true},
		{"错误编号", "mid-b", "", a.To, false},
		{"独有收件人", "", "", a.To, true},
		{"独有预览", "", a.BodyPreview, nil, true},
		{"同时含两份预览", "", a.BodyPreview + " " + b.BodyPreview, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := weak
			res.InternetMessageID, res.BodyText, res.To = tc.mid, tc.body, tc.to
			if ok, _ := verifyEASBodyForTarget(store, a, res, true); ok != tc.want {
				t.Fatalf("正文校验结果 %v", ok)
			}
		})
	}
	for _, preview := range []string{"", a.BodyPreview, "短"} {
		if _, err := store.db.Exec("UPDATE messages SET body_preview=? WHERE id=?", preview, b.ID); err != nil {
			t.Fatal(err)
		}
		weak.BodyText = a.BodyPreview
		if ok, _ := verifyEASBodyForTarget(store, a, weak, false); ok {
			t.Fatal("预览不足以排除另一封邮件")
		}
	}
	if excludesByAddress(a.To, a.To, []EmailAddress{{Name: "其他", Email: a.To[0].Email}, b.To[0]}) || excludesByAddress(a.To, a.To, []EmailAddress{b.To[0], {Name: "未解析"}}) {
		t.Fatal("重叠或不完整的地址列不能证明互斥")
	}
}

func TestLegacyAmbiguityQueryFailureDoesNotUpgrade(t *testing.T) {
	store, m := newEASProofFixture(t)
	if err := store.SaveCachedBody(m.ID, "text", "", m.BodyPreview, 50); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec("UPDATE message_bodies SET cache_version=3; DROP TABLE eas_pending_mappings"); err != nil {
		t.Fatal(err)
	}
	if err := store.repairLegacyBodyCache(); err == nil {
		t.Fatal("候选查询失败必须中止升级")
	}
	var version int
	if err := store.db.QueryRow("SELECT cache_version FROM message_bodies WHERE message_id=?", m.ID).Scan(&version); err != nil || version != 3 {
		t.Fatalf("查询失败后版本变动 %d %v", version, err)
	}
}

func TestEASPendingGenerationIsScopedToFingerprint(t *testing.T) {
	store, a := newEASProofFixture(t)
	b := a
	b.ID, b.RemoteID, b.InternetMessageID, b.Subject, b.EASRemoteID = "other", "ews-other", "mid-b", "其他合成指纹", ""
	if err := store.UpsertMessageSummaries([]MessageSummary{b}); err != nil {
		t.Fatal(err)
	}
	add := func(m MessageSummary, id string, gen int) {
		t.Helper()
		if _, err := store.db.Exec("INSERT INTO eas_pending_mappings(account_id,folder_id,fp_key,eas_remote_id,sync_generation) VALUES(?,?,?,?,?)", m.AccountID, m.FolderID, easPendingFingerprintKey(m), id, gen); err != nil {
			t.Fatal(err)
		}
	}
	add(a, "17:3", 1)
	add(b, "17:4", 2)
	candidates := store.GetPendingEASRemoteIDs(b.AccountID, b.FolderID, b)
	if len(candidates) != 1 {
		t.Fatal("缺少独立候选")
	}
	if err := store.MoveMessageLocalDual(a.ID, "target", "", false); err != nil {
		t.Fatal(err)
	}
	moved, err := store.GetMessageSummary(a.ID)
	if err != nil || easMessageRemoteID(moved) != "" || store.HasPendingMappingsForMessage(a) {
		t.Fatal("移动后仍可回退到历史源编号")
	}
	if err := store.MoveMessageLocalDual(a.ID, a.FolderID, "", true); err != nil {
		t.Fatal(err)
	}
	if err := store.ConfirmPendingEASRemoteID(a.ID, candidates[0]); err == nil {
		t.Fatal("错误指纹不能确认")
	}
	add(a, "17:5", 3)
	if _, err := store.db.Exec("INSERT OR REPLACE INTO app_meta(key,value) VALUES(?,'3')", easFolderGenMetaKey(a.AccountID, a.FolderID)); err != nil {
		t.Fatal(err)
	}
	if err := store.ConfirmPendingEASRemoteID(b.ID, candidates[0]); err != nil {
		t.Fatalf("其他指纹更新不得使当前候选失效 %v", err)
	}
	if err := store.ConfirmPendingEASRemoteID(b.ID, candidates[0]); err == nil {
		t.Fatal("重复确认必须失败")
	}
}
