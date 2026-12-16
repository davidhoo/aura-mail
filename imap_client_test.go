package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"
)

// ---- 测试夹具：内存 IMAP 服务器 + 极简 SMTP 服务器（均为本机回环 + 自签证书） ----

const (
	testMailUser = "user@example.com"
	testMailPass = "app-password"
)

// testTLSPair 借用 httptest 的自签证书，返回服务端与（信任该证书的）客户端 TLS 配置。
func testTLSPair(t *testing.T) (serverCfg, clientCfg *tls.Config) {
	t.Helper()
	ts := httptest.NewUnstartedServer(http.NotFoundHandler())
	ts.StartTLS()
	defer ts.Close()
	serverCfg = &tls.Config{Certificates: ts.TLS.Certificates}
	clientCfg = ts.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	clientCfg.NextProtos = nil
	return serverCfg, clientCfg
}

type imapTestServer struct {
	user      *imapmemserver.User
	endpoint  string // imaps://127.0.0.1:port
	clientTLS *tls.Config
	serverTLS *tls.Config
}

type discardLogger struct{}

func (discardLogger) Printf(string, ...any) {}

func imapTestCaps() imap.CapSet {
	return imap.CapSet{
		imap.CapIMAP4rev1: {},
		imap.CapNamespace: {},
		imap.CapUIDPlus:   {},
		imap.CapESearch:   {},
		imap.CapMove:      {},
	}
}

func startIMAPTestServer(t *testing.T, caps imap.CapSet) *imapTestServer {
	t.Helper()
	serverTLS, clientTLS := testTLSPair(t)
	mem := imapmemserver.New()
	user := imapmemserver.NewUser(testMailUser, testMailPass)
	for _, name := range []string{"INBOX", "Sent", "Drafts", "Trash", "Projects"} {
		if err := user.Create(name, nil); err != nil {
			t.Fatalf("创建测试邮件夹失败：%v", err)
		}
	}
	mem.AddUser(user)
	srv := imapserver.New(&imapserver.Options{
		NewSession: func(*imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			return mem.NewSession(), nil, nil
		},
		Caps:   caps,
		Logger: discardLogger{},
	})
	ln, err := tls.Listen("tcp", "127.0.0.1:0", serverTLS)
	if err != nil {
		t.Fatalf("监听失败：%v", err)
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return &imapTestServer{
		user:      user,
		endpoint:  "imaps://" + ln.Addr().String(),
		clientTLS: clientTLS,
		serverTLS: serverTLS,
	}
}

func (s *imapTestServer) auth(accountID string) IMAPAuth {
	return IMAPAuth{AccountID: accountID, Endpoint: s.endpoint, Username: testMailUser, Password: testMailPass}
}

func (s *imapTestServer) client(t *testing.T) *IMAPClient {
	t.Helper()
	c := newIMAPClient()
	c.tlsConfig = s.clientTLS
	t.Cleanup(c.CloseAll)
	return c
}

func (s *imapTestServer) append(t *testing.T, mailbox, raw string, flags ...imap.Flag) {
	t.Helper()
	raw = strings.ReplaceAll(strings.ReplaceAll(raw, "\r\n", "\n"), "\n", "\r\n")
	if _, err := s.user.Append(mailbox, bytes.NewReader([]byte(raw)), &imap.AppendOptions{Flags: flags, Time: time.Now()}); err != nil {
		t.Fatalf("写入测试邮件失败：%v", err)
	}
}

const testPlainMessage = `From: Alice <alice@example.com>
To: user@example.com
Subject: =?utf-8?B?5ZGo5oql?=
Message-ID: <plain-1@example.com>
Date: Mon, 02 Mar 2026 10:00:00 +0800
Importance: high
Content-Type: text/plain; charset=utf-8

第一行正文
第二行正文
`

func testAlternativeMessage() string {
	html := "<html><head><style>p{color:red}</style></head><body><p>你好，<b>世界</b></p><img src=\"cid:logo@example.com\"></body></html>"
	return `From: Bob <bob@example.com>
To: user@example.com
Cc: carol@example.com
Subject: Re: project
Message-ID: <alt-2@example.com>
In-Reply-To: <root-0@example.com>
References: <root-0@example.com> <mid-1@example.com>
Date: Mon, 02 Mar 2026 11:00:00 +0800
List-Unsubscribe: <mailto:leave@example.com>
MIME-Version: 1.0
Content-Type: multipart/related; boundary="rel"

--rel
Content-Type: multipart/alternative; boundary="alt"

--alt
Content-Type: text/plain; charset=utf-8
Content-Transfer-Encoding: quoted-printable

plain =E4=BD=A0=E5=A5=BD
--alt
Content-Type: text/html; charset=utf-8
Content-Transfer-Encoding: base64

` + base64.StdEncoding.EncodeToString([]byte(html)) + `
--alt--
--rel
Content-Type: image/png; name="logo.png"
Content-ID: <logo@example.com>
Content-Disposition: inline; filename="logo.png"
Content-Transfer-Encoding: base64

` + base64.StdEncoding.EncodeToString([]byte("PNGDATA")) + `
--rel--
`
}

func testAttachmentMessage() string {
	return `From: Dave <dave@example.com>
To: user@example.com
Subject: report
Message-ID: <att-3@example.com>
Date: Mon, 02 Mar 2026 12:00:00 +0800
MIME-Version: 1.0
Content-Type: multipart/mixed; boundary="mix"

--mix
Content-Type: text/plain; charset=utf-8

see attachment
--mix
Content-Type: application/pdf; name="=?utf-8?B?5oql5ZGKLnBkZg==?="
Content-Disposition: attachment; filename="=?utf-8?B?5oql5ZGKLnBkZg==?="
Content-Transfer-Encoding: base64

` + base64.StdEncoding.EncodeToString([]byte("%PDF-1.7 fake")) + `
--mix--
`
}

// smtpTestServer 是只够测试用的极简 SMTP 服务器（隐式 TLS、AUTH PLAIN/LOGIN、单连接单邮件）。
type smtpTestServer struct {
	endpoint string
	mu       sync.Mutex
	messages []smtpTestMessage
	// dropAfterData 为 true 时，收完报文后不回应答直接断开，模拟「结果未知」
	dropAfterData bool
	// rejectRcpt 非空时拒绝该收件人
	rejectRcpt string
}

type smtpTestMessage struct {
	From string
	Rcpt []string
	Data string
}

func startSMTPTestServer(t *testing.T, serverTLS *tls.Config) *smtpTestServer {
	t.Helper()
	ln, err := tls.Listen("tcp", "127.0.0.1:0", serverTLS)
	if err != nil {
		t.Fatalf("监听失败：%v", err)
	}
	s := &smtpTestServer{endpoint: "smtps://" + ln.Addr().String()}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go s.serve(conn)
		}
	}()
	return s
}

func (s *smtpTestServer) serve(conn net.Conn) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	r := bufio.NewReader(conn)
	say := func(line string) { fmt.Fprintf(conn, "%s\r\n", line) }
	say("220 test ESMTP")
	var msg smtpTestMessage
	authed := false
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		upper := strings.ToUpper(line)
		switch {
		case strings.HasPrefix(upper, "EHLO"), strings.HasPrefix(upper, "HELO"):
			say("250-test")
			say("250 AUTH LOGIN PLAIN")
		case strings.HasPrefix(upper, "AUTH PLAIN"):
			raw, _ := base64.StdEncoding.DecodeString(strings.TrimSpace(line[len("AUTH PLAIN"):]))
			if string(raw) == "\x00"+testMailUser+"\x00"+testMailPass {
				authed = true
				say("235 ok")
			} else {
				say("535 authentication failed")
			}
		case strings.HasPrefix(upper, "MAIL FROM:"):
			if !authed {
				say("530 authentication required")
				continue
			}
			msg.From = strings.Trim(strings.Fields(line[len("MAIL FROM:"):])[0], "<>")
			say("250 ok")
		case strings.HasPrefix(upper, "RCPT TO:"):
			addr := strings.Trim(strings.TrimSpace(line[len("RCPT TO:"):]), "<>")
			if s.rejectRcpt != "" && addr == s.rejectRcpt {
				say("550 no such user")
				continue
			}
			msg.Rcpt = append(msg.Rcpt, addr)
			say("250 ok")
		case upper == "DATA":
			say("354 go ahead")
			var data strings.Builder
			for {
				l, err := r.ReadString('\n')
				if err != nil {
					return
				}
				if l == ".\r\n" {
					break
				}
				data.WriteString(strings.TrimPrefix(l, "."))
			}
			if s.dropAfterData {
				return
			}
			msg.Data = data.String()
			s.mu.Lock()
			s.messages = append(s.messages, msg)
			s.mu.Unlock()
			msg = smtpTestMessage{}
			say("250 queued")
		case upper == "QUIT":
			say("221 bye")
			return
		default:
			say("502 not implemented")
		}
	}
}

func (s *smtpTestServer) received() []smtpTestMessage {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]smtpTestMessage(nil), s.messages...)
}

// ---- 纯函数 ----

func TestNormalizeMailServerEndpoint(t *testing.T) {
	cases := []struct {
		raw, kind, want string
		wantErr         bool
	}{
		{"imap.example.com", "imap", "imaps://imap.example.com:993", false},
		{"imap.example.com:993", "imap", "imaps://imap.example.com:993", false},
		{"imap.example.com:143", "imap", "imap://imap.example.com:143", false},
		{"imap://imap.example.com", "imap", "imap://imap.example.com:143", false},
		{"IMAPS://imap.example.com:1993/", "imap", "imaps://imap.example.com:1993", false},
		{"smtp.example.com", "smtp", "smtps://smtp.example.com:465", false},
		{"smtp.example.com:587", "smtp", "smtp://smtp.example.com:587", false},
		{"smtps://smtp.example.com:465", "smtp", "smtps://smtp.example.com:465", false},
		{"", "imap", "", true},
		{"https://imap.example.com", "imap", "", true},
		{"imap.example.com:abc", "imap", "", true},
		{"user@imap.example.com", "imap", "", true},
	}
	for _, c := range cases {
		got, err := normalizeMailServerEndpoint(c.raw, c.kind)
		if (err != nil) != c.wantErr || got != c.want {
			t.Errorf("normalizeMailServerEndpoint(%q, %q) = %q, %v；期望 %q，出错=%v", c.raw, c.kind, got, err, c.want, c.wantErr)
		}
	}
}

func TestIMAPRemoteIDRoundTrip(t *testing.T) {
	id := imapRemoteID(7, 42, "Projects/2026: Q1")
	v, uid, mailbox, ok := parseIMAPRemoteID(id)
	if !ok || v != 7 || uid != 42 || mailbox != "Projects/2026: Q1" {
		t.Fatalf("远端 ID 往返失败：%q → %d %d %q %v", id, v, uid, mailbox, ok)
	}
	for _, bad := range []string{"", "AAMk-ews-id", "imap:1:0:INBOX", "imap:x:1:INBOX", "imap:1:2:"} {
		if _, _, _, ok := parseIMAPRemoteID(bad); ok {
			t.Errorf("非法远端 ID 不应解析成功：%q", bad)
		}
	}
	// 会话 ID 必须带前缀，不能被误判为 Exchange ConversationIndex GUID
	if got := extractConversationGUID(imapConversationID(nil, nil, "0123456789abcdef0123456789abcdef")); got != "" {
		t.Errorf("IMAP 会话 ID 被误判为 Exchange 会话 GUID：%q", got)
	}
}

func TestIMAPDecodeHelpers(t *testing.T) {
	full := base64.StdEncoding.EncodeToString([]byte("你好，世界。这是一段用于测试截断的正文。"))
	// partial fetch 可能截在 base64 四字节组与 UTF-8 字符中间
	got := decodeCharsetText(decodeTransferEncoding([]byte(full[:len(full)-7]), "base64"), "utf-8")
	if !strings.HasPrefix(got, "你好，世界") || strings.ContainsRune(got, '\uFFFD') {
		t.Errorf("截断的 base64 解码结果不正确：%q", got)
	}
	if got := string(decodeTransferEncoding([]byte("a=3Db=\r\nc"), "quoted-printable")); got != "a=bc" {
		t.Errorf("quoted-printable 解码不正确：%q", got)
	}
	gbk := []byte{0xc4, 0xe3, 0xba, 0xc3} // 「你好」的 GBK 编码
	if got := decodeCharsetText(gbk, "gb2312"); got != "你好" {
		t.Errorf("GB2312 解码不正确：%q", got)
	}
	if got := decodeCharsetText(gbk, ""); got != "你好" {
		t.Errorf("未声明字符集时应按 GB18030 兜底：%q", got)
	}
	preview := buildIMAPPreview("<html><head><style>p{color:red}</style></head><body><p>Hello&nbsp;&amp;\n  世界</p><p>第二段", true)
	if preview != "Hello & 世界 第二段" {
		t.Errorf("HTML 预览不正确：%q", preview)
	}
}

func TestBuildIMAPFoldersSpecialUse(t *testing.T) {
	items := []*imap.ListData{
		{Mailbox: "INBOX", Delim: '/'},
		{Mailbox: "[Gmail]/Sent Mail", Delim: '/', Attrs: []imap.MailboxAttr{imap.MailboxAttrSent}},
		{Mailbox: "[Gmail]/Trash", Delim: '/', Attrs: []imap.MailboxAttr{imap.MailboxAttrTrash}},
		{Mailbox: "Drafts", Delim: '/'},
		{Mailbox: "Work", Delim: '/'},
		{Mailbox: "Work/Sent", Delim: '/'},
	}
	unseen, total := uint32(3), uint32(9)
	folders := buildIMAPFolders("acc-1", items, map[string]*imap.StatusData{"INBOX": {NumUnseen: &unseen, NumMessages: &total}})
	byRemote := make(map[string]Folder)
	for _, f := range folders {
		byRemote[f.RemoteID] = f
	}
	check := func(remote, wantType, wantName, wantParent string) {
		t.Helper()
		f, ok := byRemote[remote]
		if !ok || f.FolderType != wantType || f.DisplayName != wantName || f.ParentRemoteID != wantParent {
			t.Errorf("邮件夹 %q 识别不正确：%+v", remote, f)
		}
	}
	check("INBOX", "inbox", "收件箱", "")
	check("[Gmail]/Sent Mail", "sent", "已发送", "") // 父夹 [Gmail] 不可选中，子夹挂到顶层
	check("[Gmail]/Trash", "deleted", "已删除", "")
	check("Drafts", "drafts", "草稿", "") // 未声明 SPECIAL-USE，按命名兜底
	check("Work", "custom", "Work", "")
	check("Work/Sent", "custom", "Sent", "Work") // 深层同名目录不得被误判为系统「已发送」
	if f := byRemote["INBOX"]; f.UnreadCount != 3 || f.TotalCount != 9 {
		t.Errorf("收件箱计数不正确：%+v", f)
	}
	if byRemote["Work"].ChildFolderCount != 1 {
		t.Errorf("子文件夹计数不正确：%+v", byRemote["Work"])
	}
}

// ---- 对接内存 IMAP 服务器 ----

func TestIMAPClientSyncReadAndMutate(t *testing.T) {
	srv := startIMAPTestServer(t, imapTestCaps())
	srv.append(t, "INBOX", testPlainMessage)
	srv.append(t, "INBOX", testAlternativeMessage(), imap.FlagSeen)
	srv.append(t, "INBOX", testAttachmentMessage())
	client := srv.client(t)
	auth := srv.auth("acc-1")
	ctx := context.Background()

	folders, err := client.ListFolders(ctx, auth)
	if err != nil {
		t.Fatalf("列出邮件夹失败：%v", err)
	}
	types := make(map[string]string)
	var inbox Folder
	for _, f := range folders {
		types[f.RemoteID] = f.FolderType
		if f.FolderType == "inbox" {
			inbox = f
		}
	}
	if types["INBOX"] != "inbox" || types["Sent"] != "sent" || types["Drafts"] != "drafts" || types["Trash"] != "deleted" || types["Projects"] != "custom" {
		t.Fatalf("邮件夹类型识别不正确：%v", types)
	}
	if inbox.TotalCount != 3 || inbox.UnreadCount != 2 {
		t.Fatalf("收件箱计数不正确：%+v", inbox)
	}

	// 首次同步：三封都是新邮件，按 UID 从新到旧
	sync1, err := client.FetchFolderMessages(ctx, auth, inbox.ID, "INBOX", 0, 50, nil)
	if err != nil {
		t.Fatalf("同步收件箱失败：%v", err)
	}
	if len(sync1.Messages) != 3 || sync1.HasMore || !sync1.UnseenKnown || sync1.Unseen != 2 || len(sync1.Flags) != 3 {
		t.Fatalf("首次同步结果不正确：%d 封 hasMore=%v unseen=%d flags=%d", len(sync1.Messages), sync1.HasMore, sync1.Unseen, len(sync1.Flags))
	}
	att, alt, plain := sync1.Messages[0], sync1.Messages[1], sync1.Messages[2]
	if plain.Subject != "周报" || plain.SenderEmail != "alice@example.com" || plain.SenderName != "Alice" ||
		plain.BodyPreview != "第一行正文 第二行正文" || plain.IsRead || plain.Importance != "high" ||
		plain.InternetMessageID != "<plain-1@example.com>" || plain.ConversationID != "mid:plain-1@example.com" {
		t.Errorf("纯文本邮件摘要不正确：%+v", plain)
	}
	if alt.BodyPreview != "plain 你好" || !alt.IsRead || alt.HasAttachments || alt.ConversationID != "mid:root-0@example.com" ||
		len(alt.Cc) != 1 || alt.Cc[0].Email != "carol@example.com" {
		t.Errorf("multipart/alternative 邮件摘要不正确：%+v", alt)
	}
	if !att.HasAttachments || att.BodyPreview != "see attachment" {
		t.Errorf("带附件邮件摘要不正确：%+v", att)
	}

	// 正文与附件
	body, err := client.FetchMessageBody(ctx, auth, alt.ID, IMAPMessageRef{RemoteID: alt.RemoteID})
	if err != nil {
		t.Fatalf("拉取正文失败：%v", err)
	}
	if body.BodyType != "html" || !strings.Contains(body.BodyHTML, "<b>世界</b>") || !strings.Contains(body.BodyText, "你好") || !body.IsAutomated {
		t.Errorf("HTML 正文不正确：%+v", body)
	}
	if len(body.Attachments) != 1 || !body.Attachments[0].IsInline || body.Attachments[0].ContentID != "logo@example.com" || body.Attachments[0].Name != "logo.png" {
		t.Fatalf("内联图片附件不正确：%+v", body.Attachments)
	}
	if data, err := client.DownloadAttachment(ctx, auth, IMAPMessageRef{RemoteID: alt.RemoteID}, body.Attachments[0].RemoteID); err != nil || string(data) != "PNGDATA" {
		t.Errorf("下载内联图片不正确：%q %v", data, err)
	}
	attBody, err := client.FetchMessageBody(ctx, auth, att.ID, IMAPMessageRef{RemoteID: att.RemoteID})
	if err != nil || len(attBody.Attachments) != 1 || attBody.Attachments[0].Name != "报告.pdf" || attBody.Attachments[0].IsInline || attBody.BodyType != "text" {
		t.Fatalf("带附件邮件正文不正确：%+v %v", attBody, err)
	}
	if data, err := client.DownloadAttachment(ctx, auth, IMAPMessageRef{RemoteID: att.RemoteID}, attBody.Attachments[0].RemoteID); err != nil || string(data) != "%PDF-1.7 fake" {
		t.Errorf("下载附件不正确：%q %v", data, err)
	}
	// 读信不得把邮件隐式标为已读
	known := map[string]bool{plain.RemoteID: true, alt.RemoteID: true, att.RemoteID: true}
	sync2, err := client.FetchFolderMessages(ctx, auth, inbox.ID, "INBOX", 0, 50, known)
	if err != nil {
		t.Fatalf("二次同步失败：%v", err)
	}
	_, attUID, _, _ := parseIMAPRemoteID(att.RemoteID)
	_, plainUID, _, _ := parseIMAPRemoteID(plain.RemoteID)
	if len(sync2.Messages) != 0 || sync2.Flags[attUID].Seen || sync2.Unseen != 2 {
		t.Fatalf("已知邮件不应重复拉取，且读信不应改动已读状态：%d 封 flags=%+v unseen=%d", len(sync2.Messages), sync2.Flags, sync2.Unseen)
	}

	// 标志回写
	if err := client.SetFlags(ctx, auth, IMAPMessageRef{RemoteID: plain.RemoteID}, []imap.Flag{imap.FlagSeen, imap.FlagFlagged}, nil); err != nil {
		t.Fatalf("回写标志失败：%v", err)
	}
	sync3, _ := client.FetchFolderMessages(ctx, auth, inbox.ID, "INBOX", 0, 50, known)
	if st := sync3.Flags[plainUID]; !st.Seen || !st.Flagged || sync3.Unseen != 1 {
		t.Fatalf("标志回写后快照不正确：%+v unseen=%d", st, sync3.Unseen)
	}

	// 移动：返回目标邮件夹中的新远端 ID，源邮件夹快照中消失
	moved, err := client.MoveMessage(ctx, auth, IMAPMessageRef{RemoteID: att.RemoteID, InternetMessageID: att.InternetMessageID}, "Projects")
	if err != nil {
		t.Fatalf("移动失败：%v", err)
	}
	if _, _, mailbox, ok := parseIMAPRemoteID(moved); !ok || mailbox != "Projects" {
		t.Fatalf("移动后的远端 ID 不正确：%q", moved)
	}
	sync4, _ := client.FetchFolderMessages(ctx, auth, inbox.ID, "INBOX", 0, 50, known)
	if _, alive := sync4.Flags[attUID]; alive || sync4.Total != 2 {
		t.Fatalf("移动后源邮件夹仍能看到该邮件：%+v", sync4.Flags)
	}
	if found, err := client.FindByMessageID(ctx, auth, "Projects", "<att-3@example.com>"); err != nil || found != moved {
		t.Fatalf("目标邮件夹按 Message-ID 查找不正确：%q %v", found, err)
	}

	// 草稿：追加、定位、清除
	draftRaw := buildMIMEMessage(mimeMessageOptions{FromEmail: testMailUser, To: []string{"alice@example.com"}, Subject: "草稿", BodyText: "未完成", MessageID: "<draft-9@example.com>"})
	draftID, err := client.AppendMessage(ctx, auth, "Drafts", draftRaw, []imap.Flag{imap.FlagDraft, imap.FlagSeen}, time.Now())
	if err != nil || draftID == "" {
		t.Fatalf("追加草稿失败：%q %v", draftID, err)
	}
	if err := client.ExpungeMessage(ctx, auth, IMAPMessageRef{RemoteID: draftID}); err != nil {
		t.Fatalf("清除草稿失败：%v", err)
	}
	if found, err := client.FindByMessageID(ctx, auth, "Drafts", "<draft-9@example.com>"); err != nil || found != "" {
		t.Fatalf("草稿清除后仍可找到：%q %v", found, err)
	}

	// 服务器端检索
	hits, err := client.SearchFolder(ctx, auth, inbox.ID, "INBOX", "project", 10)
	if err != nil || len(hits) != 1 || hits[0].InternetMessageID != "<alt-2@example.com>" || hits[0].Source != "remote-search" {
		t.Fatalf("服务器端检索结果不正确：%+v %v", hits, err)
	}

	// 新建邮件夹
	if name, err := client.CreateFolder(ctx, auth, "Projects", "2026"); err != nil || name != "Projects/2026" {
		t.Fatalf("新建子邮件夹不正确：%q %v", name, err)
	}
}

func TestIMAPClientPaging(t *testing.T) {
	srv := startIMAPTestServer(t, imapTestCaps())
	for i := 1; i <= 7; i++ {
		srv.append(t, "INBOX", fmt.Sprintf("From: a@example.com\nSubject: m%d\nMessage-ID: <m%d@example.com>\n\nbody %d\n", i, i, i))
	}
	client := srv.client(t)
	auth := srv.auth("acc-1")
	ctx := context.Background()

	page1, err := client.FetchFolderMessages(ctx, auth, "fld", "INBOX", 0, 3, nil)
	if err != nil || len(page1.Messages) != 3 || !page1.HasMore || page1.Messages[0].Subject != "m7" || page1.Messages[2].Subject != "m5" {
		t.Fatalf("首页不正确：%+v %v", page1.Messages, err)
	}
	_, oldest, _, _ := parseIMAPRemoteID(page1.Messages[2].RemoteID)
	page2, err := client.FetchFolderMessages(ctx, auth, "fld", "INBOX", oldest, 3, nil)
	if err != nil || len(page2.Messages) != 3 || !page2.HasMore || page2.Messages[0].Subject != "m4" || page2.Messages[2].Subject != "m2" {
		t.Fatalf("第二页不正确：%+v %v", page2.Messages, err)
	}
	_, oldest, _, _ = parseIMAPRemoteID(page2.Messages[2].RemoteID)
	page3, err := client.FetchFolderMessages(ctx, auth, "fld", "INBOX", oldest, 3, nil)
	if err != nil || len(page3.Messages) != 1 || page3.HasMore || page3.Messages[0].Subject != "m1" {
		t.Fatalf("末页不正确：%+v %v", page3.Messages, err)
	}

	// 首页快照向下覆盖到本地已加载的最早一封：更早页里被服务器删除的邮件也能被发现
	known := make(map[string]bool)
	for _, m := range append(page1.Messages, page2.Messages...) {
		known[m.RemoteID] = true
	}
	if err := client.ExpungeMessage(ctx, auth, IMAPMessageRef{RemoteID: page2.Messages[1].RemoteID}); err != nil {
		t.Fatalf("删除测试邮件失败：%v", err)
	}
	_, goneUID, _, _ := parseIMAPRemoteID(page2.Messages[1].RemoteID)
	_, lowUID, _, _ := parseIMAPRemoteID(page2.Messages[2].RemoteID)
	snap, err := client.FetchFolderMessages(ctx, auth, "fld", "INBOX", 0, 3, known)
	if err != nil {
		t.Fatalf("快照同步失败：%v", err)
	}
	if _, alive := snap.Flags[goneUID]; alive || snap.FromUID != lowUID || len(snap.Flags) != 5 || len(snap.Messages) != 0 {
		t.Fatalf("快照不正确：from=%d flags=%v new=%d", snap.FromUID, snap.Flags, len(snap.Messages))
	}
}

func TestIMAPClientWithoutMoveOrUIDPlus(t *testing.T) {
	// 既无 MOVE 也无 UIDPLUS 的老服务器：移动退化为 COPY + \Deleted，新 UID 靠 Message-ID 找回
	srv := startIMAPTestServer(t, imap.CapSet{imap.CapIMAP4rev1: {}})
	srv.append(t, "INBOX", testPlainMessage)
	srv.append(t, "INBOX", testAttachmentMessage())
	client := srv.client(t)
	auth := srv.auth("acc-1")
	ctx := context.Background()

	first, err := client.FetchFolderMessages(ctx, auth, "fld", "INBOX", 0, 50, nil)
	if err != nil || len(first.Messages) != 2 {
		t.Fatalf("同步失败：%d %v", len(first.Messages), err)
	}
	plain := first.Messages[1]
	moved, err := client.MoveMessage(ctx, auth, IMAPMessageRef{RemoteID: plain.RemoteID, InternetMessageID: plain.InternetMessageID}, "Trash")
	if err != nil {
		t.Fatalf("移动失败：%v", err)
	}
	if _, _, mailbox, ok := parseIMAPRemoteID(moved); !ok || mailbox != "Trash" {
		t.Fatalf("未能按 Message-ID 找回新 UID：%q", moved)
	}
	after, err := client.FetchFolderMessages(ctx, auth, "fld", "INBOX", 0, 50, map[string]bool{plain.RemoteID: true, first.Messages[0].RemoteID: true})
	if err != nil {
		t.Fatalf("同步失败：%v", err)
	}
	_, plainUID, _, _ := parseIMAPRemoteID(plain.RemoteID)
	_, otherUID, _, _ := parseIMAPRemoteID(first.Messages[0].RemoteID)
	if _, alive := after.Flags[plainUID]; alive {
		t.Fatalf("被移走的邮件仍被视为存活")
	}
	// 关键：不得用整夹 EXPUNGE，另一封邮件必须原样保留
	if _, alive := after.Flags[otherUID]; !alive {
		t.Fatalf("移动一封邮件波及了邮件夹内的其他邮件")
	}
}

func TestIMAPClientRejectsBadLoginAndPlaintext(t *testing.T) {
	srv := startIMAPTestServer(t, imapTestCaps())
	client := srv.client(t)
	ctx := context.Background()

	bad := srv.auth("acc-bad")
	bad.Password = "wrong"
	if err := client.Verify(ctx, bad); err == nil || !strings.Contains(err.Error(), "IMAP 登录失败") {
		t.Fatalf("错误密码应返回登录失败：%v", err)
	}
	if err := client.Verify(ctx, srv.auth("acc-ok")); err != nil {
		t.Fatalf("正确凭据校验失败：%v", err)
	}

	// 不支持 STARTTLS 的明文服务器：必须拒绝，不能把密码明文发出去
	mem := imapmemserver.New()
	mem.AddUser(imapmemserver.NewUser(testMailUser, testMailPass))
	plainSrv := imapserver.New(&imapserver.Options{
		NewSession: func(*imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			return mem.NewSession(), nil, nil
		},
		InsecureAuth: true,
		Logger:       discardLogger{},
	})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("监听失败：%v", err)
	}
	go func() { _ = plainSrv.Serve(ln) }()
	t.Cleanup(func() { _ = plainSrv.Close() })
	err = client.Verify(ctx, IMAPAuth{AccountID: "acc-plain", Endpoint: "imap://" + ln.Addr().String(), Username: testMailUser, Password: testMailPass})
	if err == nil || !strings.Contains(err.Error(), "STARTTLS") {
		t.Fatalf("明文服务器应被拒绝：%v", err)
	}

	// 支持 STARTTLS 的 143 端口服务器：升级加密后正常登录
	mem2 := imapmemserver.New()
	mem2.AddUser(imapmemserver.NewUser(testMailUser, testMailPass))
	startTLSSrv := imapserver.New(&imapserver.Options{
		NewSession: func(*imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			return mem2.NewSession(), nil, nil
		},
		TLSConfig: srv.serverTLS,
		Logger:    discardLogger{},
	})
	ln2, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("监听失败：%v", err)
	}
	go func() { _ = startTLSSrv.Serve(ln2) }()
	t.Cleanup(func() { _ = startTLSSrv.Close() })
	if err := client.Verify(ctx, IMAPAuth{AccountID: "acc-starttls", Endpoint: "imap://" + ln2.Addr().String(), Username: testMailUser, Password: testMailPass}); err != nil {
		t.Fatalf("STARTTLS 登录失败：%v", err)
	}
}

func TestIMAPClientContextCancel(t *testing.T) {
	srv := startIMAPTestServer(t, imapTestCaps())
	client := srv.client(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := client.ListFolders(ctx, srv.auth("acc-1")); err == nil {
		t.Fatalf("已取消的 ctx 应返回错误")
	}
	// 取消后会话必须可恢复
	if _, err := client.ListFolders(context.Background(), srv.auth("acc-1")); err != nil {
		t.Fatalf("取消后重新连接失败：%v", err)
	}
}

// ---- SMTP ----

func TestSMTPClientSend(t *testing.T) {
	serverTLS, clientTLS := testTLSPair(t)
	srv := startSMTPTestServer(t, serverTLS)
	client := &SMTPClient{tlsConfig: clientTLS}
	auth := SMTPAuth{Endpoint: srv.endpoint, Username: testMailUser, Password: testMailPass}
	ctx := context.Background()

	if err := client.Verify(ctx, auth); err != nil {
		t.Fatalf("SMTP 校验失败：%v", err)
	}
	bad := auth
	bad.Password = "wrong"
	if err := client.Verify(ctx, bad); err == nil || !strings.Contains(err.Error(), "SMTP 登录失败") {
		t.Fatalf("错误密码应返回登录失败：%v", err)
	}

	raw := buildMIMEMessage(mimeMessageOptions{
		FromName: "测试", FromEmail: testMailUser,
		To: []string{"alice@example.com"}, Bcc: []string{"secret@example.com"},
		Subject: "你好", BodyText: ".以点开头的行\n第二行", MessageID: "<out-1@example.com>", OmitBcc: true,
	})
	if err := client.Send(ctx, auth, testMailUser, []string{"alice@example.com", "secret@example.com", "ALICE@example.com"}, raw); err != nil {
		t.Fatalf("发送失败：%v", err)
	}
	got := srv.received()
	if len(got) != 1 || got[0].From != testMailUser || len(got[0].Rcpt) != 2 {
		t.Fatalf("服务器收到的信封不正确：%+v", got)
	}
	if strings.Contains(strings.ToLower(got[0].Data), "bcc:") || strings.Contains(got[0].Data, "secret@example.com") {
		t.Fatalf("外发报文泄露了密送收件人：\n%s", got[0].Data)
	}
	if !strings.Contains(got[0].Data, "Message-ID: <out-1@example.com>") {
		t.Fatalf("外发报文缺少 Message-ID：\n%s", got[0].Data)
	}

	// 收件人被拒：确定失败，且没有任何邮件被投递
	srv.rejectRcpt = "nobody@example.com"
	err := client.Send(ctx, auth, testMailUser, []string{"nobody@example.com"}, raw)
	if err == nil || !strings.Contains(err.Error(), "550") || len(srv.received()) != 1 {
		t.Fatalf("收件人被拒应返回确定失败：%v", err)
	}

	// 报文提交后连接中断：结果未知，不得被当作普通失败（上层据此禁止自动重发）
	srv.dropAfterData = true
	if err := client.Send(ctx, auth, testMailUser, []string{"alice@example.com"}, raw); err != errSMTPOutcomeUnknown {
		t.Fatalf("提交后断连应返回结果未知：%v", err)
	}
}

func TestBuildMIMEMessageThreadingHeaders(t *testing.T) {
	raw := string(buildMIMEMessage(mimeMessageOptions{
		FromEmail: testMailUser, To: []string{"alice@example.com"}, Bcc: []string{"secret@example.com"},
		Subject: "Re: x", BodyText: "hi",
		MessageID: "<new@example.com>", InReplyTo: "<parent@example.com>", References: "<root@example.com>  <parent@example.com>",
	}))
	for _, want := range []string{
		"Message-ID: <new@example.com>\r\n",
		"In-Reply-To: <parent@example.com>\r\n",
		"References: <root@example.com>\r\n <parent@example.com>\r\n",
		"Bcc: secret@example.com\r\n", // 存入「已发送」的副本保留密送名单
	} {
		if !strings.Contains(raw, want) {
			t.Errorf("报文缺少 %q：\n%s", want, raw)
		}
	}
	// 旧调用方（EAS）不传 Message-ID 时仍自动生成
	if legacy := string(buildRFC5322MIME("", testMailUser, []string{"a@example.com"}, nil, nil, "s", "b", "", nil)); !strings.Contains(legacy, "Message-ID: <aura-") {
		t.Errorf("旧签名未生成 Message-ID：\n%s", legacy)
	}
}
