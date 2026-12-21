package main

import (
	"context"
	"encoding/base64"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
)

// newIMAPTestService 组装一套「内存 IMAP + 极简 SMTP + 临时 SQLite」的 MailService。
func newIMAPTestService(t *testing.T, caps imap.CapSet) (*MailService, *imapTestServer, *smtpTestServer) {
	t.Helper()
	imapSrv := startIMAPTestServer(t, caps)
	smtpSrv := startSMTPTestServer(t, imapSrv.serverTLS)
	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	prevDelay := imapSentCopyDelay
	imapSentCopyDelay = 0
	svc := &MailService{
		store:      store,
		creds:      newCredentialStoreWithBackend(newMemorySecretBackend()),
		imapClient: imapSrv.client(t),
		smtpClient: &SMTPClient{tlsConfig: imapSrv.clientTLS},
	}
	t.Cleanup(func() {
		svc.imapBG.Wait()
		imapSentCopyDelay = prevDelay
		store.Close()
	})
	return svc, imapSrv, smtpSrv
}

func connectIMAPTestAccount(t *testing.T, svc *MailService, imapSrv *imapTestServer, smtpSrv *smtpTestServer) Account {
	t.Helper()
	acc, err := svc.ConnectIMAP(context.Background(), IMAPConnectInput{
		Label:      "测试邮箱",
		Email:      testMailUser,
		Password:   testMailPass,
		IMAPServer: imapSrv.endpoint,
		SMTPServer: smtpSrv.endpoint,
	})
	if err != nil {
		t.Fatalf("接入 IMAP 账号失败：%v", err)
	}
	return acc
}

func imapTestFolder(t *testing.T, svc *MailService, accountID, folderType string) Folder {
	t.Helper()
	folders, err := svc.ListFolders(accountID)
	if err != nil {
		t.Fatalf("读取文件夹失败：%v", err)
	}
	for _, f := range folders {
		if f.FolderType == folderType || f.RemoteID == folderType {
			return f
		}
	}
	t.Fatalf("未找到文件夹 %q：%+v", folderType, folders)
	return Folder{}
}

func imapTestLocalMessages(t *testing.T, svc *MailService, folder Folder) map[string]MessageSummary {
	t.Helper()
	list, err := svc.ListMessages(MessageListQuery{AccountID: folder.AccountID, FolderID: folder.ID, View: "folder", Limit: 100})
	if err != nil {
		t.Fatalf("读取本地邮件失败：%v", err)
	}
	out := make(map[string]MessageSummary, len(list))
	for _, m := range list {
		out[m.InternetMessageID] = m
	}
	return out
}

// imapTestServerMessages 用一条独立会话直接查看服务器上某个邮件夹的现状（按 Message-ID 索引）。
func imapTestServerMessages(t *testing.T, imapSrv *imapTestServer, mailbox string) map[string]MessageSummary {
	t.Helper()
	res, err := imapSrv.client(t).FetchFolderMessages(context.Background(), imapSrv.auth("observer"), "observer", mailbox, 0, 100, nil)
	if err != nil {
		t.Fatalf("查看服务器邮件夹 %s 失败：%v", mailbox, err)
	}
	out := make(map[string]MessageSummary, len(res.Messages))
	for _, m := range res.Messages {
		out[m.InternetMessageID] = m
	}
	return out
}

func TestIMAPAccountConnectSyncAndReconcile(t *testing.T) {
	svc, imapSrv, smtpSrv := newIMAPTestService(t, imapTestCaps())
	imapSrv.append(t, "INBOX", testPlainMessage)
	imapSrv.append(t, "INBOX", testAlternativeMessage(), imap.FlagSeen)
	imapSrv.append(t, "INBOX", testAttachmentMessage())
	ctx := context.Background()

	// 错误的 SMTP 凭据：收信通过也不得创建「能收不能发」的半可用账号
	if _, err := svc.ConnectIMAP(ctx, IMAPConnectInput{Email: testMailUser, Password: testMailPass, IMAPServer: imapSrv.endpoint, SMTPServer: "smtps://127.0.0.1:1"}); err == nil {
		t.Fatalf("SMTP 不可用时不应接入成功")
	}
	if accounts, _ := svc.store.ListAccounts(); len(accounts) != 0 {
		t.Fatalf("接入失败后不应残留账号：%+v", accounts)
	}

	acc := connectIMAPTestAccount(t, svc, imapSrv, smtpSrv)
	if acc.Provider != ProviderIMAP || acc.Endpoint != imapSrv.endpoint || acc.SMTPEndpoint != smtpSrv.endpoint || acc.AuthMode != "password" || acc.ReadOnlyMode {
		t.Fatalf("账号字段不正确：%+v", acc)
	}
	if secret, err := svc.creds.LoadAccountSecret(acc.ID); err != nil || secret.Password != testMailPass || secret.Username != testMailUser {
		t.Fatalf("凭据未正确存入钥匙串后端：%+v %v", secret, err)
	}

	inbox := imapTestFolder(t, svc, acc.ID, "inbox")
	if inbox.UnreadCount != 2 || inbox.DisplayName != "收件箱" {
		t.Fatalf("收件箱不正确：%+v", inbox)
	}
	local := imapTestLocalMessages(t, svc, inbox)
	if len(local) != 3 {
		t.Fatalf("首次同步应落库 3 封：%d", len(local))
	}
	plain, alt, att := local["<plain-1@example.com>"], local["<alt-2@example.com>"], local["<att-3@example.com>"]

	// 读信：内联图片被替换为 data URI，读信本身不改动服务器已读状态
	detail, err := svc.GetMessageDetail(ctx, alt.ID)
	if err != nil {
		t.Fatalf("读取正文失败：%v", err)
	}
	if detail.BodyType != "html" || !strings.Contains(detail.BodyHTML, "data:image/png;base64,") || len(detail.Attachments) != 1 {
		t.Fatalf("正文或内联图片不正确：%+v", detail)
	}
	if _, err := svc.GetMessageDetail(ctx, plain.ID); err != nil {
		t.Fatalf("读取正文失败：%v", err)
	}
	if imapTestServerMessages(t, imapSrv, "INBOX")["<plain-1@example.com>"].IsRead {
		t.Fatalf("读取正文不应把服务器邮件标为已读")
	}

	// 已读与星标回写
	if err := svc.SetMessageRead(ctx, plain.ID, true); err != nil {
		t.Fatalf("标记已读失败：%v", err)
	}
	if starred, err := svc.ToggleLocalStar(ctx, plain.ID); err != nil || !starred {
		t.Fatalf("加星标失败：%v %v", starred, err)
	}
	if got := imapTestServerMessages(t, imapSrv, "INBOX")["<plain-1@example.com>"]; !got.IsRead || !got.LocalStarred {
		t.Fatalf("已读 / 星标未回写服务器：%+v", got)
	}
	if got := imapTestFolder(t, svc, acc.ID, "inbox").UnreadCount; got != 1 {
		t.Fatalf("标记已读后未读数应为 1：%d", got)
	}

	// 其他客户端的改动：删除一封、把一封改回未读、新到一封 → 刷新后本地对齐
	observer := imapSrv.client(t)
	obAuth := imapSrv.auth("other-client")
	if err := observer.ExpungeMessage(ctx, obAuth, IMAPMessageRef{RemoteID: att.RemoteID}); err != nil {
		t.Fatalf("模拟其他客户端删除失败：%v", err)
	}
	if err := observer.SetFlags(ctx, obAuth, IMAPMessageRef{RemoteID: alt.RemoteID}, nil, []imap.Flag{imap.FlagSeen}); err != nil {
		t.Fatalf("模拟其他客户端改未读失败：%v", err)
	}
	imapSrv.append(t, "INBOX", "From: eve@example.com\nSubject: new one\nMessage-ID: <new-4@example.com>\n\nfresh\n")

	res, err := svc.SyncFolder(ctx, acc.ID, inbox.ID)
	if err != nil || res.SyncedCount != 1 {
		t.Fatalf("刷新收件箱不正确：%+v %v", res, err)
	}
	local = imapTestLocalMessages(t, svc, inbox)
	if _, exists := local["<att-3@example.com>"]; exists || len(local) != 3 {
		t.Fatalf("服务器已删除的邮件应从本地回收：%d 封", len(local))
	}
	if local["<alt-2@example.com>"].IsRead || !local["<plain-1@example.com>"].IsRead || !local["<plain-1@example.com>"].LocalStarred {
		t.Fatalf("已读 / 星标未与服务器对齐：%+v", local)
	}
	if local["<alt-2@example.com>"].ID != alt.ID || !local["<alt-2@example.com>"].BodyCached {
		t.Fatalf("对账不应改动既有邮件的本地 ID 与正文缓存")
	}
	if got := imapTestFolder(t, svc, acc.ID, "inbox").UnreadCount; got != 2 {
		t.Fatalf("对账后未读数应为 2：%d", got)
	}

	// 服务器端检索命中未加载的邮件夹
	imapSrv.append(t, "Projects", "From: zed@example.com\nSubject: quarterly budget\nMessage-ID: <proj-1@example.com>\n\nnumbers\n")
	search, err := svc.SearchMessages(ctx, SearchRequest{AccountID: acc.ID, Query: "budget", IncludeRemote: true})
	if err != nil || len(search.RemoteMatches) != 1 || search.RemoteMatches[0].InternetMessageID != "<proj-1@example.com>" {
		t.Fatalf("服务器端检索不正确：%+v %v", search, err)
	}
	if _, err := svc.GetMessageDetail(ctx, search.RemoteMatches[0].ID); err != nil {
		t.Fatalf("检索命中的邮件应可直接打开：%v", err)
	}

	// 更新凭据：错误密码被拒且不落盘
	if _, err := svc.UpdateAccountCredential(ctx, UpdateAccountCredentialInput{AccountID: acc.ID, Password: "wrong"}); err == nil {
		t.Fatalf("错误密码不应通过凭据更新")
	}
	if secret, _ := svc.creds.LoadAccountSecret(acc.ID); secret.Password != testMailPass {
		t.Fatalf("凭据更新失败后不应覆盖原密码")
	}
	if _, err := svc.UpdateAccountCredential(ctx, UpdateAccountCredentialInput{AccountID: acc.ID, Password: testMailPass}); err != nil {
		t.Fatalf("正确密码更新凭据失败：%v", err)
	}
}

func TestIMAPAccountSendReplyForward(t *testing.T) {
	svc, imapSrv, smtpSrv := newIMAPTestService(t, imapTestCaps())
	imapSrv.append(t, "INBOX", testAlternativeMessage(), imap.FlagSeen)
	imapSrv.append(t, "INBOX", testAttachmentMessage())
	ctx := context.Background()
	acc := connectIMAPTestAccount(t, svc, imapSrv, smtpSrv)
	inbox := imapTestFolder(t, svc, acc.ID, "inbox")
	sent := imapTestFolder(t, svc, acc.ID, "sent")
	local := imapTestLocalMessages(t, svc, inbox)
	alt, att := local["<alt-2@example.com>"], local["<att-3@example.com>"]

	// 新邮件：密送只进信封；「已发送」副本保留密送名单
	if err := svc.SendMail(ctx, SendMailInput{
		AccountID: acc.ID,
		To:        []string{"alice@example.com"},
		Bcc:       []string{"secret@example.com"},
		Subject:   "你好",
		Body:      "正文",
		BodyHTML:  "<p>正文</p>",
	}); err != nil {
		t.Fatalf("发送失败：%v", err)
	}
	svc.imapBG.Wait()
	got := smtpSrv.received()
	if len(got) != 1 || len(got[0].Rcpt) != 2 || strings.Contains(got[0].Data, "secret@example.com") {
		t.Fatalf("外发邮件不正确：%+v", got)
	}
	serverSent := imapTestServerMessages(t, imapSrv, "Sent")
	if len(serverSent) != 1 {
		t.Fatalf("「已发送」应有 1 封副本：%d", len(serverSent))
	}
	localSent := imapTestLocalMessages(t, svc, sent)
	if len(localSent) != 1 {
		t.Fatalf("本地「已发送」应同步到 1 封：%d", len(localSent))
	}
	for _, m := range localSent {
		detail, err := svc.GetMessageDetail(ctx, m.ID)
		if err != nil || len(detail.Bcc) != 1 || detail.Bcc[0].Email != "secret@example.com" || !m.IsRead {
			t.Fatalf("「已发送」副本应保留密送名单且为已读：%+v %v", detail, err)
		}
	}

	// 回复全部：线程头、引用原文、内联图随信带出，原邮件标记已回复
	if err := svc.ReplyMail(ctx, ReplyMailInput{MessageID: alt.ID, ReplyAll: true, Body: "收到", BodyHTML: "<p>收到</p>"}); err != nil {
		t.Fatalf("回复失败：%v", err)
	}
	svc.imapBG.Wait()
	got = smtpSrv.received()
	if len(got) != 2 {
		t.Fatalf("应发出第 2 封邮件：%d", len(got))
	}
	reply := got[1]
	if strings.Join(reply.Rcpt, ",") != "bob@example.com,carol@example.com" {
		t.Fatalf("回复全部的收件人不正确：%v", reply.Rcpt)
	}
	for _, want := range []string{
		"In-Reply-To: <alt-2@example.com>\r\n",
		"References: <root-0@example.com>\r\n <alt-2@example.com>\r\n",
		"Content-ID: <logo@example.com>\r\n",
		"Content-Type: multipart/related;",
	} {
		if !strings.Contains(reply.Data, want) {
			t.Errorf("回复报文缺少 %q", want)
		}
	}
	if !strings.Contains(reply.Data, "Subject: =?utf-8?b?UmU6IHByb2plY3Q=?=") && !strings.Contains(reply.Data, "Subject: Re: project") {
		t.Errorf("回复主题不正确：\n%s", reply.Data[:400])
	}
	if got := imapTestServerMessages(t, imapSrv, "INBOX")["<alt-2@example.com>"]; got.LastVerb != "replied" {
		t.Fatalf("原邮件未在服务器标记为已回复：%+v", got)
	}
	if m, _ := svc.store.GetMessageSummary(alt.ID); m.LastVerb != "replied_all" {
		t.Fatalf("本地未记录回复状态：%+v", m)
	}
	if n := len(imapTestServerMessages(t, imapSrv, "Sent")); n != 2 {
		t.Fatalf("「已发送」应有 2 封副本：%d", n)
	}

	// 转发：原附件随信带出
	if err := svc.ForwardMail(ctx, ForwardMailInput{MessageID: att.ID, To: []string{"alice@example.com"}, Body: "请看"}); err != nil {
		t.Fatalf("转发失败：%v", err)
	}
	svc.imapBG.Wait()
	got = smtpSrv.received()
	if len(got) != 3 {
		t.Fatalf("应发出第 3 封邮件：%d", len(got))
	}
	fwd := got[2].Data
	if !strings.Contains(fwd, "Content-Disposition: attachment;") || !strings.Contains(fwd, "JVBERi0xLjcgZmFrZQ==") {
		t.Fatalf("转发未带出原附件：\n%s", fwd)
	}
	if got := imapTestServerMessages(t, imapSrv, "INBOX")["<att-3@example.com>"]; got.LastVerb != "forwarded" {
		t.Fatalf("原邮件未在服务器标记为已转发：%+v", got)
	}

	// 提交后断连：结果未知原样上抛，不补存副本、不标记原邮件
	smtpSrv.dropAfterData = true
	if err := svc.SendMail(ctx, SendMailInput{AccountID: acc.ID, To: []string{"alice@example.com"}, Subject: "x", Body: "y"}); err != errSMTPOutcomeUnknown {
		t.Fatalf("结果未知应原样返回：%v", err)
	}
	svc.imapBG.Wait()
	if n := len(imapTestServerMessages(t, imapSrv, "Sent")); n != 3 {
		t.Fatalf("结果未知时不应补存「已发送」副本：%d", n)
	}

	// 只读保护模式拦截发信
	if _, err := svc.UpdateAccountProfile(UpdateAccountProfileInput{AccountID: acc.ID, Label: acc.Label, ReadOnlyMode: true}); err != nil {
		t.Fatalf("开启只读保护失败：%v", err)
	}
	smtpSrv.dropAfterData = false
	if err := svc.SendMail(ctx, SendMailInput{AccountID: acc.ID, To: []string{"alice@example.com"}, Subject: "x", Body: "y"}); err == nil || len(smtpSrv.received()) != 3 {
		t.Fatalf("只读保护模式下不应发出邮件：%v", err)
	}
}

func TestIMAPAccountMoveDeleteAndDrafts(t *testing.T) {
	svc, imapSrv, smtpSrv := newIMAPTestService(t, imapTestCaps())
	imapSrv.append(t, "INBOX", testPlainMessage)
	imapSrv.append(t, "INBOX", testAttachmentMessage())
	ctx := context.Background()
	acc := connectIMAPTestAccount(t, svc, imapSrv, smtpSrv)
	inbox := imapTestFolder(t, svc, acc.ID, "inbox")
	projects := imapTestFolder(t, svc, acc.ID, "Projects")
	trash := imapTestFolder(t, svc, acc.ID, "deleted")
	local := imapTestLocalMessages(t, svc, inbox)
	plain, att := local["<plain-1@example.com>"], local["<att-3@example.com>"]

	// 移动：本地行 ID 不变（正文缓存、AI 决策等随行保留），服务器位置同步变化
	if n, err := svc.MoveMessages(ctx, MoveMessagesInput{MessageIDs: []string{plain.ID}, TargetFolderID: projects.ID}); err != nil || n != 1 {
		t.Fatalf("移动失败：%d %v", n, err)
	}
	moved, err := svc.store.GetMessageSummary(plain.ID)
	if err != nil || moved.FolderID != projects.ID {
		t.Fatalf("移动后本地归属不正确：%+v %v", moved, err)
	}
	if _, _, mailbox, ok := parseIMAPRemoteID(moved.RemoteID); !ok || mailbox != "Projects" {
		t.Fatalf("移动后远端 ID 不正确：%q", moved.RemoteID)
	}
	if _, err := svc.GetMessageDetail(ctx, plain.ID); err != nil {
		t.Fatalf("移动后的邮件应可正常打开：%v", err)
	}
	if len(imapTestServerMessages(t, imapSrv, "Projects")) != 1 || len(imapTestServerMessages(t, imapSrv, "INBOX")) != 1 {
		t.Fatalf("服务器上的移动结果不正确")
	}

	// 删除：只移入「已删除」，不做不可逆清除
	if err := svc.DeleteMessage(ctx, att.ID); err != nil {
		t.Fatalf("删除失败：%v", err)
	}
	if _, err := svc.store.GetMessageSummary(att.ID); err == nil {
		t.Fatalf("删除后本地行应移除")
	}
	if _, ok := imapTestServerMessages(t, imapSrv, "Trash")["<att-3@example.com>"]; !ok {
		t.Fatalf("被删除的邮件应出现在服务器「已删除」邮件夹")
	}
	if _, err := svc.SyncFolder(ctx, acc.ID, trash.ID); err != nil {
		t.Fatalf("同步已删除邮件夹失败：%v", err)
	}
	inTrash := imapTestLocalMessages(t, svc, trash)["<att-3@example.com>"]
	if err := svc.DeleteMessage(ctx, inTrash.ID); err == nil {
		t.Fatalf("已在「已删除」中的邮件不应被彻底清除")
	}
	if _, ok := imapTestServerMessages(t, imapSrv, "Trash")["<att-3@example.com>"]; !ok {
		t.Fatalf("「已删除」中的邮件被不可逆清除了")
	}

	// 文件夹：可新建；改名会改写下级邮件夹与邮件的远端 ID；删除先把邮件移入「已删除」
	created, err := svc.CreateFolder(ctx, CreateFolderInput{AccountID: acc.ID, ParentFolderID: projects.ID, DisplayName: "归档 2026"})
	if err != nil || created.RemoteID != "Projects/归档 2026" || created.ParentRemoteID != "Projects" {
		t.Fatalf("新建文件夹不正确：%+v %v", created, err)
	}
	if _, err := svc.RenameFolder(ctx, RenameFolderInput{AccountID: acc.ID, FolderID: inbox.ID, DisplayName: "x"}); err == nil {
		t.Fatalf("系统邮件夹不允许重命名")
	}
	renamed, err := svc.RenameFolder(ctx, RenameFolderInput{AccountID: acc.ID, FolderID: projects.ID, DisplayName: "ArchiveBox"})
	if err != nil || renamed.RemoteID != "ArchiveBox" {
		t.Fatalf("重命名文件夹失败：%+v %v", renamed, err)
	}
	renamedMsg, err := svc.store.GetMessageSummary(plain.ID)
	if err != nil {
		t.Fatalf("改名后原邮件丢失：%v", err)
	}
	if _, _, mailbox, ok := parseIMAPRemoteID(renamedMsg.RemoteID); !ok || mailbox != "ArchiveBox" || renamedMsg.ID != plain.ID {
		t.Fatalf("改名后邮件远端 ID 未跟着更新：%+v", renamedMsg)
	}
	children, _ := svc.ListFolders(acc.ID)
	var child Folder
	for _, f := range children {
		if f.RemoteID == "ArchiveBox/归档 2026" {
			child = f
		}
	}
	if child.ID == "" || child.RemoteID != "ArchiveBox/归档 2026" || child.ParentRemoteID != "ArchiveBox" {
		t.Fatalf("下级邮件夹未跟着改名：%+v", child)
	}
	if err := svc.DeleteFolder(ctx, DeleteFolderInput{AccountID: acc.ID, FolderID: renamed.ID}); err != nil {
		t.Fatalf("删除文件夹失败：%v", err)
	}
	if _, err := svc.store.GetFolder(renamed.ID); err == nil {
		t.Fatalf("删除后本地文件夹应消失")
	}
	if _, err := svc.store.GetFolder(child.ID); err == nil {
		t.Fatalf("下级文件夹应一并删除")
	}
	if _, ok := imapTestServerMessages(t, imapSrv, "Trash")["<plain-1@example.com>"]; !ok {
		t.Fatalf("文件夹里的邮件应被移入「已删除」，而不是被清除")
	}
	remaining, err := imapSrv.client(t).ListFolders(ctx, imapSrv.auth("check"))
	if err != nil {
		t.Fatalf("列出邮件夹失败：%v", err)
	}
	for _, f := range remaining {
		if f.RemoteID == "ArchiveBox" || strings.HasPrefix(f.RemoteID, "ArchiveBox/") {
			t.Fatalf("邮件夹删除后仍在服务器上：%s", f.RemoteID)
		}
	}

	// 草稿：写入服务器 → 更新时替换旧版本 → 丢弃时清除；全程不发信
	draft, err := svc.SyncDraftToServer(ctx, LocalDraft{AccountID: acc.ID, To: "alice@example.com", Subject: "草稿 v1", Body: "第一版"}, "<p>第一版</p>")
	if err != nil || draft.RemoteID == "" || !draft.SyncedToServer {
		t.Fatalf("同步草稿失败：%+v %v", draft, err)
	}
	draft.Subject = "草稿 v2"
	draft, err = svc.SyncDraftToServer(ctx, draft, "<p>第二版</p>")
	if err != nil {
		t.Fatalf("更新草稿失败：%v", err)
	}
	serverDrafts := imapTestServerMessages(t, imapSrv, "Drafts")
	if len(serverDrafts) != 1 {
		t.Fatalf("更新草稿后服务器应只保留最新一版：%d", len(serverDrafts))
	}
	for _, m := range serverDrafts {
		if m.Subject != "草稿 v2" {
			t.Fatalf("服务器草稿不是最新版本：%+v", m)
		}
	}
	if err := svc.DeleteLocalDraft(ctx, draft.ID); err != nil {
		t.Fatalf("丢弃草稿失败：%v", err)
	}
	if n := len(imapTestServerMessages(t, imapSrv, "Drafts")); n != 0 {
		t.Fatalf("丢弃草稿后服务器不应残留：%d", n)
	}
	if n := len(smtpSrv.received()); n != 0 {
		t.Fatalf("草稿操作不得触发任何发信：%d", n)
	}
}

func TestIMAPAccountUIDValidityRebind(t *testing.T) {
	svc, imapSrv, smtpSrv := newIMAPTestService(t, imapTestCaps())
	one := "From: a@example.com\nSubject: one\nMessage-ID: <one@example.com>\n\n1\n"
	two := "From: a@example.com\nSubject: two\nMessage-ID: <two@example.com>\n\n2\n"
	three := "From: a@example.com\nSubject: three\nMessage-ID: <three@example.com>\n\n3\n"
	imapSrv.append(t, "Projects", one)
	imapSrv.append(t, "Projects", two)
	imapSrv.append(t, "Projects", three)
	ctx := context.Background()
	acc := connectIMAPTestAccount(t, svc, imapSrv, smtpSrv)
	projects := imapTestFolder(t, svc, acc.ID, "Projects")
	if _, err := svc.SyncFolder(ctx, acc.ID, projects.ID); err != nil {
		t.Fatalf("同步失败：%v", err)
	}
	before := imapTestLocalMessages(t, svc, projects)
	if len(before) != 3 {
		t.Fatalf("应同步到 3 封：%d", len(before))
	}
	// 给「one」留下只存在于本地的状态：稍后处理 + 已缓存正文
	if err := svc.store.SetLocalSnoozed(before["<one@example.com>"].ID, "2030-01-01T09:00:00Z"); err != nil {
		t.Fatalf("设置稍后处理失败：%v", err)
	}
	if _, err := svc.GetMessageDetail(ctx, before["<one@example.com>"].ID); err != nil {
		t.Fatalf("读取正文失败：%v", err)
	}

	// 服务器重建邮件夹：UIDVALIDITY 变化，且邮件顺序（UID）与之前不同，「two」不复存在
	if err := imapSrv.user.Delete("Projects"); err != nil {
		t.Fatalf("删除邮件夹失败：%v", err)
	}
	if err := imapSrv.user.Create("Projects", nil); err != nil {
		t.Fatalf("重建邮件夹失败：%v", err)
	}
	imapSrv.append(t, "Projects", three)
	imapSrv.append(t, "Projects", one)

	if _, err := svc.SyncFolder(ctx, acc.ID, projects.ID); err != nil {
		t.Fatalf("UIDVALIDITY 变化后同步失败：%v", err)
	}
	after := imapTestLocalMessages(t, svc, projects)
	if len(after) != 2 {
		t.Fatalf("重建后本地应剩 2 封：%+v", after)
	}
	if _, exists := after["<two@example.com>"]; exists {
		t.Fatalf("服务器上已不存在的邮件应被回收")
	}
	gotOne := after["<one@example.com>"]
	if gotOne.ID != before["<one@example.com>"].ID || gotOne.LocalSnoozedUntil != "2030-01-01T09:00:00Z" || !gotOne.BodyCached {
		t.Fatalf("UIDVALIDITY 变化后本地状态丢失：%+v", gotOne)
	}
	oldValidity, _, _, _ := parseIMAPRemoteID(before["<one@example.com>"].RemoteID)
	newValidity, newUID, _, ok := parseIMAPRemoteID(gotOne.RemoteID)
	if !ok || newValidity == oldValidity || newUID != 2 {
		t.Fatalf("远端 ID 未改绑到新 UID：%q", gotOne.RemoteID)
	}
	// 改绑后的邮件仍能正常读写服务器
	if err := svc.SetMessageRead(ctx, gotOne.ID, true); err != nil {
		t.Fatalf("改绑后标记已读失败：%v", err)
	}
	if !imapTestServerMessages(t, imapSrv, "Projects")["<one@example.com>"].IsRead {
		t.Fatalf("改绑后已读状态未写到正确的邮件上")
	}
}

func TestIMAPAccountCategoriesMeetingAndIdle(t *testing.T) {
	svc, imapSrv, smtpSrv := newIMAPTestService(t, imapTestCaps())
	imapSrv.append(t, "INBOX", "From: a@example.com\nSubject: tagged\nMessage-ID: <tag-1@example.com>\n\nhello\n", imap.Flag("Project"))
	imapSrv.append(t, "INBOX", strings.Join([]string{
		"From: alice@example.com",
		"To: user@example.com",
		"Subject: weekly",
		"Message-ID: <meet-1@example.com>",
		"Content-Type: text/calendar; method=REQUEST; charset=utf-8",
		"",
		"BEGIN:VCALENDAR",
		"METHOD:REQUEST",
		"BEGIN:VEVENT",
		"UID:meet-1@example.com",
		"DTSTART:20261220T090000Z",
		"DTEND:20261220T100000Z",
		"SUMMARY:weekly",
		"LOCATION:room",
		"ORGANIZER;CN=Alice:mailto:alice@example.com",
		"END:VEVENT",
		"END:VCALENDAR",
		"",
	}, "\n"))
	ctx := context.Background()
	acc := connectIMAPTestAccount(t, svc, imapSrv, smtpSrv)
	inbox := imapTestFolder(t, svc, acc.ID, "inbox")
	local := imapTestLocalMessages(t, svc, inbox)
	tagged := local["<tag-1@example.com>"]
	if len(tagged.Categories) != 1 || !strings.EqualFold(tagged.Categories[0], "Project") {
		t.Fatalf("服务器关键字未同步为分类：%+v", tagged.Categories)
	}
	if _, err := svc.UpdateMessageCategories(ctx, tagged.ID, []string{"Urgent"}); err != nil {
		t.Fatalf("回写分类失败：%v", err)
	}
	if got := imapTestServerMessages(t, imapSrv, "INBOX")["<tag-1@example.com>"].Categories; len(got) != 1 || !strings.EqualFold(got[0], "Urgent") {
		t.Fatalf("分类未写回服务器：%+v", got)
	}
	if _, err := svc.UpdateMessageCategories(ctx, tagged.ID, []string{"has space"}); err == nil {
		t.Fatalf("含空格的分类应被拒绝")
	}

	meeting := local["<meet-1@example.com>"]
	if meeting.Meeting == nil || meeting.Meeting.MessageType != "request" || meeting.Meeting.OrganizerEmail != "alice@example.com" || meeting.Meeting.Location != "room" {
		t.Fatalf("会议邀请未解析：%+v", meeting.Meeting)
	}
	if _, err := svc.RespondToMeeting(ctx, RespondMeetingInput{MessageID: meeting.ID, Response: "accept", Comment: "ok"}); err != nil {
		t.Fatalf("回应会议失败：%v", err)
	}
	svc.imapBG.Wait()
	sent := smtpSrv.received()
	if len(sent) != 1 || strings.Join(sent[0].Rcpt, ",") != "alice@example.com" || !strings.Contains(sent[0].Data, "text/calendar; method=REPLY") {
		t.Fatalf("会议回执不正确：%+v", sent)
	}
	var b64 strings.Builder
	inCal := false
	for _, line := range strings.Split(sent[0].Data, "\n") {
		line = strings.TrimRight(line, "\r")
		if strings.Contains(line, "text/calendar") {
			inCal = true
			continue
		}
		if inCal && strings.HasPrefix(line, "--") {
			break
		}
		if inCal && line != "" && !strings.Contains(line, ":") {
			b64.WriteString(line)
		}
	}
	cal, err := base64.StdEncoding.DecodeString(b64.String())
	if err != nil || !strings.Contains(string(cal), "METHOD:REPLY") || !strings.Contains(string(cal), "PARTSTAT=ACCEPTED") || !strings.Contains(string(cal), "UID:meet-1@example.com") {
		t.Fatalf("会议回执正文不正确：%s %v", cal, err)
	}

	idleCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go svc.runIMAPIdleLoop(idleCtx, acc.ID)
	time.Sleep(200 * time.Millisecond)
	imapSrv.append(t, "INBOX", "From: eve@example.com\nSubject: pushed\nMessage-ID: <push-1@example.com>\n\nfresh\n")
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, ok := imapTestLocalMessages(t, svc, inbox)["<push-1@example.com>"]; ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("IDLE 通知后没有同步到新邮件")
		}
		time.Sleep(40 * time.Millisecond)
	}
}

func TestIMAPDeleteFolderMovesUnsyncedRemoteMessages(t *testing.T) {
	svc, imapSrv, smtpSrv := newIMAPTestService(t, imapTestCaps())
	acc := connectIMAPTestAccount(t, svc, imapSrv, smtpSrv)
	ctx := context.Background()

	// 创建自定义文件夹，并绕过本地同步直接在服务器上投递一封未同步邮件（复现按需同步丢信边界）
	fld, err := svc.CreateFolder(ctx, CreateFolderInput{AccountID: acc.ID, DisplayName: "UnsyncedBox"})
	if err != nil {
		t.Fatalf("新建文件夹失败：%v", err)
	}
	imapSrv.append(t, "UnsyncedBox", "From: bob@example.com\nSubject: hidden\nMessage-ID: <unsynced-1@example.com>\n\nnever synced locally\n")

	// 本地 SQLite 中该夹 0 封邮件，但服务器上仍有 1 封
	if refs, err := svc.store.ListIMAPFolderRefs(fld.ID); err != nil || len(refs) != 0 {
		t.Fatalf("预期本地未同步该文件夹邮件：len=%d err=%v", len(refs), err)
	}

	if err := svc.DeleteFolder(ctx, DeleteFolderInput{AccountID: acc.ID, FolderID: fld.ID}); err != nil {
		t.Fatalf("删除含未同步邮件的文件夹失败：%v", err)
	}
	if _, ok := imapTestServerMessages(t, imapSrv, "Trash")["<unsynced-1@example.com>"]; !ok {
		t.Fatalf("服务器上未同步到本地的邮件未移入「已删除」，存在永久丢信风险")
	}
}

func TestIMAPRenameThenRecreateSameNameFolder(t *testing.T) {
	svc, imapSrv, smtpSrv := newIMAPTestService(t, imapTestCaps())
	acc := connectIMAPTestAccount(t, svc, imapSrv, smtpSrv)
	ctx := context.Background()

	projects := imapTestFolder(t, svc, acc.ID, "Projects")
	renamed, err := svc.RenameFolder(ctx, RenameFolderInput{AccountID: acc.ID, FolderID: projects.ID, DisplayName: "ProjectsOld"})
	if err != nil || renamed.RemoteID != "ProjectsOld" {
		t.Fatalf("重命名失败：%+v %v", renamed, err)
	}
	// 改名后再次创建同名文件夹并同步，不得触发 SQLite folders.id 主键冲突
	recreated, err := svc.CreateFolder(ctx, CreateFolderInput{AccountID: acc.ID, DisplayName: "Projects"})
	if err != nil || recreated.RemoteID != "Projects" {
		t.Fatalf("重命名后再建同名文件夹失败：%+v %v", recreated, err)
	}
	if _, err := svc.SyncAccount(ctx, acc.ID); err != nil {
		t.Fatalf("重建同名文件夹后同步失败：%v", err)
	}
}

func TestIMAPSecurityGuardsAndSanitization(t *testing.T) {
	// 1. 会话指纹必须包含 AccessToken
	fp1 := imapAuthFingerprint(IMAPAuth{Endpoint: "imaps://imap.gmail.com:993", Username: "u@example.com", AccessToken: "tok-1"})
	fp2 := imapAuthFingerprint(IMAPAuth{Endpoint: "imaps://imap.gmail.com:993", Username: "u@example.com", AccessToken: "tok-2"})
	if fp1 == fp2 {
		t.Fatalf("OAuth AccessToken 变化后会话指纹未变化")
	}

	// 2. SMTP 底层拒绝含 Bcc 头或控制字符
	sc := newSMTPClient()
	if err := sc.Send(context.Background(), SMTPAuth{}, "a@example.com", []string{"b@example.com"}, []byte("From: a@example.com\r\nBcc: secret@example.com\r\n\r\nhi\r\n")); err == nil {
		t.Fatalf("含 Bcc 头的报文应被 SMTP 底层拒绝")
	}
	if err := sc.Send(context.Background(), SMTPAuth{}, "a@example.com", []string{"bad\t@example.com"}, []byte("From: a@example.com\r\n\r\nhi\r\n")); err == nil {
		t.Fatalf("含制表符的收件人地址应被拒绝")
	}

	// 3. SMTP XOAUTH2 首次 334 错误应回复空响应，第二次才返回错误
	xa := &smtpXOAuth2Auth{username: "u@example.com", token: "tok"}
	resp, err := xa.Next([]byte(`{"status":"400"}`), true)
	if err != nil || len(resp) != 0 {
		t.Fatalf("首次 334 挑战应返回空响应：resp=%q err=%v", resp, err)
	}
	if _, err := xa.Next([]byte("535 auth failed"), true); err == nil {
		t.Fatalf("二次挑战应返回拒绝错误")
	}

	// 4. 附件文件名路径穿越与 RTLO 双向覆写字符清洗
	if got := sanitizeIMAPAttachmentName("../../evil\u202efdp.exe"); strings.Contains(got, "/") || strings.Contains(got, "..") || strings.ContainsRune(got, '\u202e') {
		t.Fatalf("附件名清洗不彻底：%q", got)
	}
	if got := sanitizeFileName(".."); got != "attachment.bin" {
		t.Fatalf("sanitizeFileName 未拦截 ..：%q", got)
	}

	// 5. iCalendar 时区解析与回复安全转义
	ev, ok := parseICalendarEvent(strings.Join([]string{
		"BEGIN:VCALENDAR",
		"METHOD:REQUEST",
		"BEGIN:VEVENT",
		"UID:ev-1@example.com",
		"SEQUENCE:3",
		"SUMMARY:评审,测试",
		"DTSTART;TZID=Asia/Shanghai:20260501T100000",
		"DTEND;TZID=Asia/Shanghai:20260501T110000",
		"ORGANIZER;CN=Alice, Dev:mailto:alice@example.com",
		"END:VEVENT",
		"END:VCALENDAR",
	}, "\r\n"))
	if !ok || ev.Sequence != "3" || ev.Start.UTC().Hour() != 2 {
		t.Fatalf("iCalendar TZID 或 SEQUENCE 解析异常：%+v", ev)
	}
	replyICS := buildICalendarReply(ev, "Bob, Lead\r\nINJECT:1", "bob@example.com", "DECLINED", "busy\r\nline2")
	if !strings.Contains(replyICS, "SEQUENCE:3") || !strings.Contains(replyICS, `CN="Bob, LeadINJECT:1"`) || strings.Contains(replyICS, "\r\nINJECT:") {
		t.Fatalf("iCalendar 回复转义不合规：%s", replyICS)
	}
}

func TestIMAPUnreadObservationWithoutNewMessages(t *testing.T) {
	svc, server, smtp := newIMAPTestService(t, imapTestCaps())
	server.append(t, "INBOX", testPlainMessage)
	acc := connectIMAPTestAccount(t, svc, server, smtp)
	inbox := imapTestFolder(t, svc, acc.ID, "inbox")
	row := imapTestLocalMessages(t, svc, inbox)["<plain-1@example.com>"]
	ctx := context.Background()
	if err := server.client(t).SetFlags(ctx, server.auth("reader"), IMAPMessageRef{RemoteID: row.RemoteID}, []imap.Flag{imap.FlagSeen}, nil); err != nil {
		t.Fatal(err)
	}
	result, err := svc.SyncAccount(ctx, acc.ID)
	if err != nil || result.SyncedCount != 0 {
		t.Fatalf("应成功同步空增量页：%+v %v", result, err)
	}
	if got := imapTestFolder(t, svc, acc.ID, "inbox").UnreadCount; got != 0 {
		t.Fatalf("空页的权威未读为零，实际 %d", got)
	}
	if err := svc.store.DeleteMessageLocalIfInFolder(row.ID, inbox.ID, "imap:1:100:INBOX"); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.store.GetMessageSummary(row.ID); err != nil {
		t.Fatalf("旧远端身份不得回收当前邮件：%v", err)
	}
}

func TestIMAPConfirmedMoveLocalFailureReconcilesWithoutReplay(t *testing.T) {
	svc, server, smtp := newIMAPTestService(t, imapTestCaps())
	server.append(t, "INBOX", testPlainMessage)
	acc := connectIMAPTestAccount(t, svc, server, smtp)
	inbox := imapTestFolder(t, svc, acc.ID, "inbox")
	target := imapTestFolder(t, svc, acc.ID, "Projects")
	row := imapTestLocalMessages(t, svc, inbox)["<plain-1@example.com>"]
	if _, err := svc.store.db.Exec(`CREATE TRIGGER test_reject_rebind BEFORE UPDATE OF folder_id ON messages WHEN OLD.folder_id != NEW.folder_id BEGIN SELECT RAISE(ABORT, 'fixture'); END`); err != nil {
		t.Fatal(err)
	}
	moved, err := svc.MoveMessages(context.Background(), MoveMessagesInput{MessageIDs: []string{row.ID}, TargetFolderID: target.ID})
	if err == nil || moved != 0 || !strings.Contains(err.Error(), "本地更新失败") {
		t.Fatalf("应报告远端成功、本地失败：%d %v", moved, err)
	}
	if len(imapTestServerMessages(t, server, "Projects")) != 1 || len(imapTestServerMessages(t, server, "INBOX")) != 0 {
		t.Fatal("只读对账不得重放移动")
	}
	if ft := imapTestFolder(t, svc, acc.ID, "Projects"); ft.UnreadCount != 1 {
		t.Fatalf("目标夹未对账：%+v", ft)
	}
}

func TestIMAPMoveReportsUnreadReconciliationFailure(t *testing.T) {
	for _, failedFolder := range []string{"", "INBOX", "Projects"} {
		t.Run("对账失败夹="+failedFolder, func(t *testing.T) {
			svc, server, smtp := newIMAPTestService(t, imapTestCaps())
			server.append(t, "INBOX", testPlainMessage)
			acc := connectIMAPTestAccount(t, svc, server, smtp)
			inbox := imapTestFolder(t, svc, acc.ID, "inbox")
			target := imapTestFolder(t, svc, acc.ID, "Projects")
			row := imapTestLocalMessages(t, svc, inbox)["<plain-1@example.com>"]
			ctx := context.Background()
			// 先取得目标夹的权威统计，使后续移动不靠本地增量。
			if _, err := svc.SyncFolder(ctx, acc.ID, target.ID); err != nil {
				t.Fatal(err)
			}
			if failedFolder != "" {
				// 仅拒绝指定文件夹的统计写入，不干扰远端 MOVE 或本地重绑。
				if _, err := svc.store.db.Exec(`CREATE TRIGGER test_reject_move_reconcile
					BEFORE UPDATE OF server_unread_count ON folders WHEN OLD.remote_id = '` + failedFolder + `'
					BEGIN SELECT RAISE(ABORT, 'fixture'); END`); err != nil {
					t.Fatal(err)
				}
			}
			moved, err := svc.MoveMessages(ctx, MoveMessagesInput{MessageIDs: []string{row.ID}, TargetFolderID: target.ID})
			if moved != 1 {
				t.Fatalf("必须保留已移动的数量：%d %v", moved, err)
			}
			if failedFolder == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else {
				label := "目标文件夹"
				if failedFolder == "INBOX" {
					label = "源文件夹"
				}
				if err == nil || !strings.Contains(err.Error(), "服务器已完成移动，未读统计待同步核对") ||
					!strings.Contains(err.Error(), "不要重复移动") || !strings.Contains(err.Error(), label+"同步失败") {
					t.Fatalf("应报告已移动但需同步核对，实际：%v", err)
				}
				if _, err := svc.store.db.Exec(`DROP TRIGGER test_reject_move_reconcile`); err != nil {
					t.Fatal(err)
				}
				folderID := target.ID
				if failedFolder == "INBOX" {
					folderID = inbox.ID
				}
				if _, err := svc.SyncFolder(ctx, acc.ID, folderID); err != nil {
					t.Fatal(err)
				}
			}
			if gotInbox, gotTarget := imapTestFolder(t, svc, acc.ID, "inbox").UnreadCount, imapTestFolder(t, svc, acc.ID, "Projects").UnreadCount; gotInbox != 0 || gotTarget != 1 {
				t.Fatalf("核对后源夹/目标夹未读应为 0/1，实际 %d/%d", gotInbox, gotTarget)
			}
			if len(imapTestServerMessages(t, server, "Projects")) != 1 || len(imapTestServerMessages(t, server, "INBOX")) != 0 {
				t.Fatal("只读核对不得重放移动")
			}
		})
	}
}
