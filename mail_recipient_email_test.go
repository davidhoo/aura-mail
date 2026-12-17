package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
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
