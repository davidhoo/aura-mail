package main

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"errors"
	"fmt"
	"math"
	"net"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
)

const (
	imapDialTimeout        = 20 * time.Second
	imapLoginTimeout       = 40 * time.Second
	imapIdleProbeAfter     = 30 * time.Second // 会话空闲超过该时长，复用前先 NOOP 探活
	imapProbeTimeout       = 8 * time.Second
	imapMaxBodyBytes       = 8 << 20   // 单封正文部件最多拉取 8MB，防止异常巨型正文拖垮渲染
	imapMaxAttachmentBytes = 50 << 20  // 单附件最大 50MB，防止恶意或超大附件撑爆内存
	imapMaxCalendarBytes   = 256 << 10 // text/calendar 部件最大 256KB
	imapIdleRenewInterval  = 20 * time.Minute
)

// errIMAPMessageGone 表示邮件在服务器上已不存在（被其他客户端删除 / 移动，或 UIDVALIDITY 重置后无法重新定位）。
var errIMAPMessageGone = errors.New("这封邮件在服务器上已不存在，可能已被其他客户端移动或删除，请刷新后重试")

// IMAPAuth 是一次 IMAP 操作所需的连接与认证信息。
type IMAPAuth struct {
	AccountID   string
	Endpoint    string // imaps://host:993（隐式 TLS）或 imap://host:143（STARTTLS）
	Username    string
	Password    string
	AccessToken string // 非空时使用 XOAUTH2，不再发送密码
}

// IMAPMessageRef 定位服务器上的一封邮件；UIDVALIDITY 变化时凭 Message-ID 重新定位。
type IMAPMessageRef struct {
	RemoteID          string
	InternetMessageID string
}

// IMAPFlagState 是与本地状态相关的两个服务器标志。
type IMAPFlagState struct {
	Seen       bool
	Flagged    bool
	Categories []string // 服务器上的自定义关键字，对应用户分类
}

// IMAPFolderSync 是一次邮件夹同步的结果。IMAP 邮件除标志外不可变，
// 因此已在本地的邮件只回传标志快照，不重复拉取信封与预览。
type IMAPFolderSync struct {
	Messages    []MessageSummary         // 本地尚不存在的新邮件
	HasMore     bool                     // 是否还有更早的邮件
	UIDValidity uint32                   // 当前邮件夹 UIDVALIDITY
	FromUID     uint32                   // 快照覆盖范围下界：UID >= FromUID 且不在 Flags 中的本地邮件已在服务器消失
	Flags       map[uint32]IMAPFlagState // 快照范围内仍存活邮件的标志
	Unseen      int                      // 邮件夹未读数；UnseenKnown 为 false 时不可用
	UnseenKnown bool
	UnseenUIDs  map[uint32]bool // 与未读总数来自同一次 UID SEARCH。
	Total       int
}

// IMAPClient 管理每个账号一条有状态的 IMAP 长连接。
// IMAP 的 SELECT / UID 语义依赖连接状态，因此同一账号的操作串行执行并复用同一会话。
type IMAPClient struct {
	tlsConfig *tls.Config // 仅单测注入自签根证书；生产环境为 nil，使用系统根证书严格校验
	// onRebind 在 UIDVALIDITY 变化、邮件被重新定位到新 UID 时回调，由上层持久化新的远端 ID。
	onRebind func(accountID, oldRemoteID, newRemoteID string)

	mu       sync.Mutex
	sessions map[string]*imapSession
}

type imapSession struct {
	lock        chan struct{} // 容量 1 的信号量，获取时可被 ctx 取消
	client      *imapclient.Client
	fingerprint string
	lastUsed    time.Time
	mailbox     string // 当前已 SELECT 的邮件夹
	validity    uint32
}

func newIMAPClient() *IMAPClient {
	return &IMAPClient{sessions: make(map[string]*imapSession)}
}

func (s *imapSession) reset() {
	if s.client != nil {
		_ = s.client.Close()
	}
	s.client = nil
	s.mailbox = ""
	s.validity = 0
}

// normalizeMailPassword 去掉 Google「应用专用密码」复制时带上的空格。
// 只在去掉空白后恰好是 16 位字母或数字时才生效，普通密码里的空格会保留。
func normalizeMailPassword(password string) string {
	if !strings.ContainsAny(password, " \t\r\n") {
		return password
	}
	compact := strings.Map(func(r rune) rune {
		switch r {
		case ' ', '\t', '\r', '\n':
			return -1
		default:
			return r
		}
	}, password)
	if len(compact) != 16 {
		return password
	}
	for _, r := range compact {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')) {
			return password
		}
	}
	return compact
}

func gmailIMAPHost(host string) bool {
	host = strings.ToLower(strings.TrimSpace(host))
	return host == "imap.gmail.com" || host == "gmail.com" || strings.HasSuffix(host, ".gmail.com") || strings.HasSuffix(host, ".googlemail.com")
}

func imapClientClosed(cl *imapclient.Client) bool {
	select {
	case <-cl.Closed():
		return true
	default:
		return false
	}
}

func imapAuthFingerprint(auth IMAPAuth) string {
	// 密码与 OAuth AccessToken 均纳入指纹，避免令牌续期或认证方式切换后仍复用旧连接
	sum := sha256.Sum256([]byte(
		auth.Endpoint + "\x00" +
			auth.Username + "\x00" +
			normalizeMailPassword(auth.Password) + "\x00" +
			auth.AccessToken,
	))
	return string(sum[:])
}

func (c *IMAPClient) session(accountID string) *imapSession {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sessions == nil {
		c.sessions = make(map[string]*imapSession)
	}
	sess := c.sessions[accountID]
	if sess == nil {
		sess = &imapSession{lock: make(chan struct{}, 1)}
		c.sessions[accountID] = sess
	}
	return sess
}

func closeIMAPSession(sess *imapSession, timeout time.Duration) {
	if sess == nil {
		return
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case sess.lock <- struct{}{}:
		sess.reset()
		<-sess.lock
	case <-timer.C:
		// 在途命令长时间未释放锁，跳过阻塞以防卡死调用方
	}
}

// DropSession 关闭并移除账号会话（账号被移除、暂停或凭据更新时调用）。
func (c *IMAPClient) DropSession(accountID string) {
	c.mu.Lock()
	sess := c.sessions[accountID]
	delete(c.sessions, accountID)
	c.mu.Unlock()
	if sess == nil {
		return
	}
	closeIMAPSession(sess, 2*time.Second)
}

// CloseAll 关闭全部会话（应用退出时调用）。
func (c *IMAPClient) CloseAll() {
	c.mu.Lock()
	list := make([]*imapSession, 0, len(c.sessions))
	for id, sess := range c.sessions {
		list = append(list, sess)
		delete(c.sessions, id)
	}
	c.mu.Unlock()
	var wg sync.WaitGroup
	for _, sess := range list {
		wg.Add(1)
		go func(s *imapSession) {
			defer wg.Done()
			closeIMAPSession(s, 2*time.Second)
		}(sess)
	}
	wg.Wait()
}

// withSession 在账号会话上串行执行 fn。
// retry 仅用于幂等操作：复用的旧连接在执行中途断开时自动重连重试一次。
func (c *IMAPClient) withSession(ctx context.Context, auth IMAPAuth, retry bool, fn func(cl *imapclient.Client, sess *imapSession) error) error {
	if strings.TrimSpace(auth.AccountID) == "" {
		return errors.New("IMAP 会话缺少账号标识")
	}
	sess := c.session(auth.AccountID)
	select {
	case sess.lock <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-sess.lock }()

	for attempt := 0; ; attempt++ {
		reused, err := c.ensureConnected(ctx, sess, auth)
		if err != nil {
			return err
		}
		cl := sess.client
		// go-imap 的命令不接受 context，且自行管理连接读写超时；取消时直接关闭连接让在途命令立刻返回
		stop := context.AfterFunc(ctx, func() { _ = cl.Close() })
		err = fn(cl, sess)
		cancelled := !stop()
		sess.lastUsed = time.Now()
		if cancelled || imapClientClosed(cl) {
			sess.reset()
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err != nil && retry && reused && attempt == 0 {
				continue
			}
		}
		return wrapIMAPError(err)
	}
}

// ensureConnected 保证会话持有一条已登录的可用连接；返回值表示是否复用了既有连接。
func (c *IMAPClient) ensureConnected(ctx context.Context, sess *imapSession, auth IMAPAuth) (bool, error) {
	fp := imapAuthFingerprint(auth)
	if sess.client != nil {
		switch {
		case sess.fingerprint != fp || imapClientClosed(sess.client):
			sess.reset()
		case time.Since(sess.lastUsed) > imapIdleProbeAfter:
			cl := sess.client
			done := make(chan error, 1)
			go func() { done <- cl.Noop().Wait() }()
			timer := time.NewTimer(imapProbeTimeout)
			select {
			case err := <-done:
				if err != nil {
					sess.reset()
				}
			case <-timer.C:
				sess.reset()
			case <-ctx.Done():
				sess.reset()
				timer.Stop()
				return false, ctx.Err()
			}
			timer.Stop()
		}
	}
	if sess.client != nil {
		return true, nil
	}
	cl, err := c.dial(ctx, auth)
	if err != nil {
		return false, err
	}
	sess.client = cl
	sess.fingerprint = fp
	sess.lastUsed = time.Now()
	sess.mailbox = ""
	sess.validity = 0
	return false, nil
}

func (c *IMAPClient) dial(ctx context.Context, auth IMAPAuth) (*imapclient.Client, error) {
	return c.dialWithHandler(ctx, auth, nil)
}

func (c *IMAPClient) dialWithHandler(ctx context.Context, auth IMAPAuth, handler *imapclient.UnilateralDataHandler) (*imapclient.Client, error) {
	host, port, implicitTLS, err := parseMailServerEndpoint(auth.Endpoint, "imap")
	if err != nil {
		return nil, err
	}
	auth.Password = normalizeMailPassword(auth.Password)
	if strings.TrimSpace(auth.Username) == "" || (auth.Password == "" && strings.TrimSpace(auth.AccessToken) == "") {
		return nil, errors.New("IMAP 账号缺少用户名或凭据，请在设置中更新")
	}
	addr := net.JoinHostPort(host, port)

	tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if c.tlsConfig != nil {
		tlsCfg = c.tlsConfig.Clone()
	}
	tlsCfg.ServerName = host
	opts := &imapclient.Options{TLSConfig: tlsCfg, WordDecoder: imapWordDecoder, UnilateralDataHandler: handler}

	dctx, cancel := context.WithTimeout(ctx, imapLoginTimeout)
	defer cancel()
	dialer := &net.Dialer{Timeout: imapDialTimeout}
	var conn net.Conn
	if implicitTLS {
		conn, err = (&tls.Dialer{NetDialer: dialer, Config: tlsCfg}).DialContext(dctx, "tcp", addr)
	} else {
		conn, err = dialer.DialContext(dctx, "tcp", addr)
	}
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("无法连接 IMAP 服务器 %s：%w", addr, err)
	}
	// 握手与登录阶段同样受 ctx 与总超时约束
	stop := context.AfterFunc(dctx, func() { _ = conn.Close() })
	defer stop()

	fail := func(cl *imapclient.Client, format string, args ...any) (*imapclient.Client, error) {
		if cl != nil {
			_ = cl.Close()
		} else {
			_ = conn.Close()
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf(format, args...)
	}

	var cl *imapclient.Client
	if implicitTLS {
		cl = imapclient.New(conn, opts)
	} else {
		// 143 端口必须先升级到 TLS；服务器不支持 STARTTLS 时直接失败，绝不明文发送密码
		cl, err = imapclient.NewStartTLS(conn, opts)
		if err != nil {
			return fail(nil, "IMAP 服务器 %s 的 STARTTLS 加密升级失败，已拒绝明文登录：%v", addr, err)
		}
	}
	if err := cl.WaitGreeting(); err != nil {
		return fail(cl, "IMAP 服务器 %s 握手失败：%v", addr, err)
	}
	if cl.State() != imap.ConnStateAuthenticated {
		if strings.TrimSpace(auth.AccessToken) != "" {
			if err := cl.Authenticate(newXOAuth2Client(auth.Username, auth.AccessToken)); err != nil {
				return fail(cl, "IMAP OAuth 登录失败，请重新授权：%v", err)
			}
		} else if cl.Caps().Has(imap.CapLoginDisabled) {
			return fail(cl, "该 IMAP 服务器已禁用密码登录，请改用网页授权（XOAUTH2）")
		} else if err := cl.Login(auth.Username, auth.Password).Wait(); err != nil {
			var ie *imap.Error
			if errors.As(err, &ie) {
				text := strings.TrimSpace(ie.Text)
				if gmailIMAPHost(host) && strings.Contains(strings.ToLower(text), "invalid credentials") {
					return fail(cl, "Gmail 不接受账号登录密码，也不接受 OAuth 客户端密钥。请到 Google 账号的「应用专用密码」生成 16 位密码后再填入；用户名填写完整的 Gmail 地址")
				}
				return fail(cl, "IMAP 登录失败，请检查用户名与密码（多数邮箱需使用「客户端授权码 / 应用专用密码」）：%s", text)
			}
			return fail(cl, "IMAP 登录失败：%v", err)
		}
	}
	// 部分邮箱服务商要求登录后声明客户端身份（RFC 2971 ID），否则后续 SELECT 会被拒绝。
	// Gmail 的 ID 响应里含有未加引号的地址，当前 IMAP 库解析失败会把整条连接关掉，所以跳过。
	if !gmailIMAPHost(host) && cl.Caps().Has(imap.CapID) {
		_, _ = cl.ID(&imap.IDData{Name: "Aura Mail", Version: "1.0", Vendor: "Aura Mail"}).Wait()
	}
	if imapClientClosed(cl) {
		if gmailIMAPHost(host) {
			return fail(cl, "Gmail 在登录后断开了连接。请到 Gmail 网页版的「设置 → 转发和 POP/IMAP」开启 IMAP 后再试")
		}
		return fail(cl, "IMAP 服务器 %s 在登录后断开了连接", addr)
	}
	return cl, nil
}

func wrapIMAPError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, errIMAPMessageGone) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	var ie *imap.Error
	if errors.As(err, &ie) {
		text := strings.TrimSpace(ie.Text)
		if text == "" {
			text = string(ie.Code)
		}
		return fmt.Errorf("IMAP 服务器拒绝了请求：%s", text)
	}
	return err
}

// selectMailbox 选中邮件夹并返回其 UIDVALIDITY；已选中同一邮件夹时直接复用。
func (s *imapSession) selectMailbox(cl *imapclient.Client, mailbox string) (uint32, error) {
	if mailbox == "" {
		return 0, errors.New("邮件夹名称为空")
	}
	if s.mailbox == mailbox {
		return s.validity, nil
	}
	validity, _, err := s.refreshMailbox(cl, mailbox)
	return validity, err
}

// refreshMailbox 重新 SELECT 邮件夹，返回 UIDVALIDITY 与服务器当前给出的邮件总数。
// 分页依赖准确的邮件总数，这里不复用客户端按 EXISTS / EXPUNGE 通知累计出来的计数，
// 以免个别服务器的通知不规范时算错序号范围。
func (s *imapSession) refreshMailbox(cl *imapclient.Client, mailbox string) (validity uint32, total uint32, err error) {
	if mailbox == "" {
		return 0, 0, errors.New("邮件夹名称为空")
	}
	s.mailbox = ""
	data, err := cl.Select(mailbox, nil).Wait()
	if err != nil {
		var ie *imap.Error
		if errors.As(err, &ie) {
			return 0, 0, fmt.Errorf("无法打开邮件夹「%s」：%s", mailbox, strings.TrimSpace(ie.Text))
		}
		return 0, 0, err
	}
	s.mailbox = mailbox
	s.validity = data.UIDValidity
	return data.UIDValidity, data.NumMessages, nil
}

func searchUIDsByMessageID(cl *imapclient.Client, messageID string) ([]imap.UID, error) {
	mid := normalizeMessageID(messageID)
	if mid == "" {
		return nil, nil
	}
	data, err := cl.UIDSearch(&imap.SearchCriteria{
		Header:  []imap.SearchCriteriaHeaderField{{Key: "Message-ID", Value: "<" + mid + ">"}},
		NotFlag: []imap.Flag{imap.FlagDeleted},
	}, nil).Wait()
	if err != nil {
		return nil, err
	}
	return data.AllUIDs(), nil
}

func maxIMAPUID(uids []imap.UID) uint32 {
	var out uint32
	for _, u := range uids {
		if uint32(u) > out {
			out = uint32(u)
		}
	}
	return out
}

// resolveUID 选中邮件所在邮件夹并返回其当前 UID。
// 若 UIDVALIDITY 已变化（服务器重建了邮件夹），旧 UID 全部作废，此时凭 Message-ID 重新定位并通知上层改写远端 ID。
func (c *IMAPClient) resolveUID(cl *imapclient.Client, sess *imapSession, accountID string, ref IMAPMessageRef) (uid uint32, mailbox string, err error) {
	validity, uid, mailbox, ok := parseIMAPRemoteID(ref.RemoteID)
	if !ok {
		return 0, "", errors.New("邮件标识无效，无法定位服务器上的邮件")
	}
	current, err := sess.selectMailbox(cl, mailbox)
	if err != nil {
		return 0, "", err
	}
	if current == validity {
		return uid, mailbox, nil
	}
	uids, err := searchUIDsByMessageID(cl, ref.InternetMessageID)
	if err != nil {
		return 0, "", err
	}
	if len(uids) > 1 {
		return 0, "", errors.New("服务器邮件标识有歧义，未修改任何邮件")
	}
	newUID := maxIMAPUID(uids)
	if newUID == 0 {
		return 0, "", errIMAPMessageGone
	}
	if c.onRebind != nil {
		c.onRebind(accountID, ref.RemoteID, imapRemoteID(current, newUID, mailbox))
	}
	return newUID, mailbox, nil
}

// Verify 用给定凭据新建连接并登录，用于接入账号与更新凭据时校验。
func (c *IMAPClient) Verify(ctx context.Context, auth IMAPAuth) error {
	cl, err := c.dial(ctx, auth)
	if err != nil {
		return err
	}
	_ = cl.Logout().Wait()
	_ = cl.Close()
	return nil
}

// ListFolders 列出全部可选中的邮件夹，并附带未读数与总数。
func (c *IMAPClient) ListFolders(ctx context.Context, auth IMAPAuth) ([]Folder, error) {
	var folders []Folder
	err := c.withSession(ctx, auth, true, func(cl *imapclient.Client, sess *imapSession) error {
		caps := cl.Caps()
		opts := &imap.ListOptions{}
		if caps.Has(imap.CapListExtended) || caps.Has(imap.CapIMAP4rev2) {
			opts.ReturnSpecialUse = caps.Has(imap.CapSpecialUse) || caps.Has(imap.CapIMAP4rev2)
		}
		if caps.Has(imap.CapListStatus) || caps.Has(imap.CapIMAP4rev2) {
			opts.ReturnStatus = &imap.StatusOptions{NumMessages: true, NumUnseen: true}
		}
		items, err := cl.List("", "*", opts).Collect()
		if err != nil {
			return err
		}

		selectable := make([]*imap.ListData, 0, len(items))
		for _, it := range items {
			if it == nil || it.Mailbox == "" || imapHasMailboxAttr(it.Attrs, imap.MailboxAttrNoSelect) || imapHasMailboxAttr(it.Attrs, imap.MailboxAttrNonExistent) {
				continue
			}
			selectable = append(selectable, it)
		}

		// 服务器不支持 LIST-STATUS 时，用流水线 STATUS 一次性补齐计数
		statuses := make(map[string]*imap.StatusData, len(selectable))
		var pending []*imapclient.StatusCommand
		var pendingNames []string
		for _, it := range selectable {
			if it.Status != nil {
				statuses[it.Mailbox] = it.Status
				continue
			}
			pending = append(pending, cl.Status(it.Mailbox, &imap.StatusOptions{NumMessages: true, NumUnseen: true}))
			pendingNames = append(pendingNames, it.Mailbox)
		}
		for i, cmd := range pending {
			if data, err := cmd.Wait(); err == nil && data != nil {
				statuses[pendingNames[i]] = data
			}
		}
		if imapClientClosed(cl) {
			return errors.New("IMAP 连接在读取邮件夹列表时中断")
		}

		folders = buildIMAPFolders(auth.AccountID, selectable, statuses)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("读取 IMAP 邮件夹列表失败：%w", err)
	}
	return folders, nil
}

func imapHasMailboxAttr(attrs []imap.MailboxAttr, want imap.MailboxAttr) bool {
	for _, a := range attrs {
		if strings.EqualFold(string(a), string(want)) {
			return true
		}
	}
	return false
}

// classifyIMAPFolderName 在服务器未声明 SPECIAL-USE 时，按常见命名兜底识别系统邮件夹。
func classifyIMAPFolderName(name string) string {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "sent", "sent items", "sent messages", "sent mail", "已发送", "已发送邮件", "已发邮件", "发件箱":
		return "sent"
	case "drafts", "draft", "草稿", "草稿箱", "草稿夹":
		return "drafts"
	case "trash", "deleted", "deleted items", "deleted messages", "已删除", "已删除邮件", "废纸篓", "垃圾箱", "回收站":
		return "deleted"
	case "junk", "junk email", "junk e-mail", "spam", "bulk mail", "垃圾邮件", "广告邮件":
		return "junk"
	case "archive", "archives", "归档", "存档":
		return "archive"
	}
	return "custom"
}

// buildIMAPFolders 把 LIST 结果转换为本地 Folder：识别系统邮件夹、还原父子层级并统计子夹数量。
func buildIMAPFolders(accountID string, items []*imap.ListData, statuses map[string]*imap.StatusData) []Folder {
	names := make(map[string]bool, len(items))
	for _, it := range items {
		names[it.Mailbox] = true
	}

	type entry struct {
		data   *imap.ListData
		leaf   string
		parent string
		depth  int
		kind   string
	}
	entries := make([]*entry, 0, len(items))
	taken := make(map[string]bool)
	for _, it := range items {
		e := &entry{data: it, leaf: it.Mailbox, kind: "custom"}
		if it.Delim != 0 {
			segs := strings.Split(it.Mailbox, string(it.Delim))
			e.leaf = segs[len(segs)-1]
			e.depth = len(segs) - 1
			if len(segs) > 1 {
				e.parent = strings.Join(segs[:len(segs)-1], string(it.Delim))
			}
		}
		switch {
		case strings.EqualFold(it.Mailbox, "INBOX"):
			e.kind = "inbox"
		case imapHasMailboxAttr(it.Attrs, imap.MailboxAttrSent):
			e.kind = "sent"
		case imapHasMailboxAttr(it.Attrs, imap.MailboxAttrDrafts):
			e.kind = "drafts"
		case imapHasMailboxAttr(it.Attrs, imap.MailboxAttrTrash):
			e.kind = "deleted"
		case imapHasMailboxAttr(it.Attrs, imap.MailboxAttrJunk):
			e.kind = "junk"
		case imapHasMailboxAttr(it.Attrs, imap.MailboxAttrArchive):
			e.kind = "archive"
		}
		if e.kind != "custom" {
			if taken[e.kind] {
				e.kind = "custom"
			} else {
				taken[e.kind] = true
			}
		}
		entries = append(entries, e)
	}
	// 命名兜底只看顶层或 INBOX 直属子夹（如 INBOX.Sent），避免把用户自建的深层同名目录误判为系统邮件夹
	for _, e := range entries {
		if e.kind != "custom" {
			continue
		}
		if e.depth > 1 || (e.depth == 1 && !strings.EqualFold(e.parent, "INBOX")) {
			continue
		}
		if kind := classifyIMAPFolderName(e.leaf); kind != "custom" && !taken[kind] {
			e.kind = kind
			taken[kind] = true
		}
	}

	childCount := make(map[string]int)
	for _, e := range entries {
		if e.parent != "" && names[e.parent] {
			childCount[e.parent]++
		}
	}

	folders := make([]Folder, 0, len(entries))
	for _, e := range entries {
		f := Folder{
			ID:               folderLocalID(accountID, e.data.Mailbox),
			AccountID:        accountID,
			RemoteID:         e.data.Mailbox,
			DisplayName:      imapFolderDisplayName(e.leaf, e.kind),
			FolderType:       e.kind,
			ChildFolderCount: childCount[e.data.Mailbox],
		}
		// 父夹不可选中（如 [Gmail]）时，子夹直接挂到顶层
		if e.parent != "" && names[e.parent] {
			f.ParentRemoteID = e.parent
		}
		f.TotalCount, f.UnreadCount = -1, -1
		if st := statuses[e.data.Mailbox]; st != nil && st.NumMessages != nil && st.NumUnseen != nil {
			f.TotalCount, f.UnreadCount = int(*st.NumMessages), int(*st.NumUnseen)
		}
		folders = append(folders, f)
	}
	return folders
}

// imapFolderDisplayName 为系统邮件夹的英文缺省名提供中文显示名；用户自定义名称与中文名保持原样。
func imapFolderDisplayName(leaf, kind string) string {
	isASCII := true
	for _, r := range leaf {
		if r > 0x7f {
			isASCII = false
			break
		}
	}
	if !isASCII {
		return leaf
	}
	switch kind {
	case "inbox":
		return "收件箱"
	case "sent":
		return "已发送"
	case "drafts":
		return "草稿"
	case "deleted":
		return "已删除"
	case "junk":
		return "垃圾邮件"
	case "archive":
		return "归档"
	}
	return leaf
}

// FetchFolderMessages 按 UID 从新到旧分页同步邮件夹。
//   - beforeUID == 0：首页，取最新一页，并附带标志快照与未读数；
//   - beforeUID > 0：加载更早的一页（UID < beforeUID）。
//
// known 是本地已有邮件的远端 ID 集合：已知邮件只回传标志，不重复拉取信封与预览。
func (c *IMAPClient) FetchFolderMessages(ctx context.Context, auth IMAPAuth, folderID, mailbox string, beforeUID uint32, pageSize int, known map[string]bool) (IMAPFolderSync, error) {
	if pageSize <= 0 {
		pageSize = 50
	}
	var out IMAPFolderSync
	err := c.withSession(ctx, auth, true, func(cl *imapclient.Client, sess *imapSession) error {
		out = IMAPFolderSync{Flags: make(map[uint32]IMAPFlagState)}
		validity, total, err := sess.refreshMailbox(cl, mailbox)
		if err != nil {
			return err
		}
		out.UIDValidity = validity
		out.Total = int(total)

		// 用序号定位「最新一页」，避免对超大邮件夹做全量 UID SEARCH
		endSeq := total
		if beforeUID > 0 {
			if beforeUID <= 1 || total == 0 {
				return nil
			}
			data, err := cl.Search(&imap.SearchCriteria{
				UID: []imap.UIDSet{{imap.UIDRange{Start: imap.UID(beforeUID), Stop: imap.UID(math.MaxUint32)}}},
			}, nil).Wait()
			if err != nil {
				return err
			}
			for _, seq := range data.AllSeqNums() {
				if seq > 0 && seq-1 < endSeq {
					endSeq = seq - 1
				}
			}
		}

		type pageEntry struct {
			uid   uint32
			flags []imap.Flag
		}
		var entries []pageEntry
		startSeq := uint32(1)
		if endSeq > 0 {
			if endSeq > uint32(pageSize) {
				startSeq = endSeq - uint32(pageSize) + 1
			}
			msgs, err := cl.Fetch(imap.SeqSet{imap.SeqRange{Start: startSeq, Stop: endSeq}}, &imap.FetchOptions{UID: true, Flags: true}).Collect()
			if err != nil {
				return err
			}
			for _, m := range msgs {
				if m.UID == 0 {
					continue
				}
				entries = append(entries, pageEntry{uid: uint32(m.UID), flags: m.Flags})
			}
			out.HasMore = startSeq > 1
		}

		lowestPageUID := uint32(0)
		var newUIDs []imap.UID
		for _, e := range entries {
			if lowestPageUID == 0 || e.uid < lowestPageUID {
				lowestPageUID = e.uid
			}
			if imapHasFlag(e.flags, imap.FlagDeleted) {
				continue // 已标记删除、等待清除的邮件视同不存在
			}
			out.Flags[e.uid] = IMAPFlagState{Seen: imapHasFlag(e.flags, imap.FlagSeen), Flagged: imapHasFlag(e.flags, imap.FlagFlagged), Categories: imapCategoriesFromFlags(e.flags)}
			if !known[imapRemoteID(validity, e.uid, mailbox)] {
				newUIDs = append(newUIDs, imap.UID(e.uid))
			}
		}

		if beforeUID == 0 {
			// 首页：把快照向下扩展到本地已加载的最早一封，用于回收已在服务器消失的邮件并对齐已读 / 星标
			out.FromUID = lowestPageUID
			if out.FromUID == 0 {
				out.FromUID = 1 // 邮件夹已清空
			}
			minLocal := uint32(0)
			for remoteID := range known {
				if v, uid, mb, ok := parseIMAPRemoteID(remoteID); ok && v == validity && mb == mailbox && (minLocal == 0 || uid < minLocal) {
					minLocal = uid
				}
			}
			if minLocal > 0 && minLocal < out.FromUID && total > 0 {
				older, err := cl.Fetch(imap.UIDSet{imap.UIDRange{Start: imap.UID(minLocal), Stop: imap.UID(out.FromUID - 1)}}, &imap.FetchOptions{UID: true, Flags: true}).Collect()
				if err != nil {
					return err
				}
				for _, m := range older {
					if m.UID == 0 || imapHasFlag(m.Flags, imap.FlagDeleted) {
						continue
					}
					out.Flags[uint32(m.UID)] = IMAPFlagState{Seen: imapHasFlag(m.Flags, imap.FlagSeen), Flagged: imapHasFlag(m.Flags, imap.FlagFlagged), Categories: imapCategoriesFromFlags(m.Flags)}
				}
				out.FromUID = minLocal
			}

			if unseen, ok := imapUnseenUIDs(cl); ok {
				out.UnseenUIDs = unseen
				out.Unseen = len(unseen)
				out.UnseenKnown = true
			}
		}

		if len(newUIDs) > 0 {
			msgs, err := fetchIMAPSummaries(cl, auth.AccountID, folderID, mailbox, validity, newUIDs, "local")
			if err != nil {
				return err
			}
			out.Messages = msgs
		}
		return nil
	})
	if err != nil {
		return IMAPFolderSync{}, fmt.Errorf("同步邮件夹「%s」失败：%w", mailbox, err)
	}
	return out, nil
}

// imapUnseenUIDs 从同一份查询获取权威未读总数和候选的未读身份。
func imapUnseenUIDs(cl *imapclient.Client) (map[uint32]bool, bool) {
	criteria := &imap.SearchCriteria{NotFlag: []imap.Flag{imap.FlagSeen, imap.FlagDeleted}}
	data, err := cl.UIDSearch(criteria, nil).Wait()
	if err != nil {
		return nil, false
	}
	out := make(map[uint32]bool)
	for _, uid := range data.AllUIDs() {
		out[uint32(uid)] = true
	}
	return out, true
}

// fetchIMAPSummaries 拉取一批邮件的信封、结构与正文预览，按 UID 从新到旧返回。
func fetchIMAPSummaries(cl *imapclient.Client, accountID, folderID, mailbox string, validity uint32, uids []imap.UID, source string) ([]MessageSummary, error) {
	if len(uids) == 0 {
		return nil, nil
	}
	msgs, err := cl.Fetch(imap.UIDSetNum(uids...), &imap.FetchOptions{
		UID:           true,
		Flags:         true,
		Envelope:      true,
		InternalDate:  true,
		RFC822Size:    true,
		BodyStructure: &imap.FetchItemBodyStructure{Extended: true},
		BodySection: []*imap.FetchItemBodySection{{
			Specifier:    imap.PartSpecifierHeader,
			HeaderFields: []string{"References", "Importance", "X-Priority"},
			Peek:         true,
		}},
	}).Collect()
	if err != nil {
		return nil, err
	}

	type previewPlan struct {
		ref    *imapPartRef
		isHTML bool
	}
	type previewGroup struct {
		path []int
		size int64
		uids []imap.UID
	}
	summaries := make([]MessageSummary, 0, len(msgs))
	plans := make(map[uint32]previewPlan)
	calendars := make(map[uint32]imapPartRef)
	index := make(map[uint32]int)
	groups := make(map[string]*previewGroup)

	for _, m := range msgs {
		if m.UID == 0 || imapHasFlag(m.Flags, imap.FlagDeleted) {
			continue
		}
		uid := uint32(m.UID)
		remoteID := imapRemoteID(validity, uid, mailbox)
		env := m.Envelope
		if env == nil {
			env = &imap.Envelope{}
		}
		var headers map[string]string
		if len(m.BodySection) > 0 {
			headers = parseIMAPHeaderFields(m.BodySection[0].Bytes)
		}
		layout := analyzeIMAPBodyStructure(m.BodyStructure)

		subject := strings.TrimSpace(env.Subject)
		if subject == "" {
			subject = "（无主题）"
		}
		from := imapAddressesToEmail(env.From)
		if len(from) == 0 {
			from = imapAddressesToEmail(env.Sender)
		}
		senderName, senderEmail := "未知发件人", ""
		if len(from) > 0 {
			senderName, senderEmail = from[0].Name, from[0].Email
		}
		received := m.InternalDate
		if received.IsZero() {
			received = env.Date
		}
		hasAttachments := false
		for _, att := range layout.Attachments {
			if !imapAttachmentFromPart("", att).IsInline {
				hasAttachments = true
				break
			}
		}
		flagged := imapHasFlag(m.Flags, imap.FlagFlagged)
		summary := MessageSummary{
			ID:                messageLocalID(accountID, remoteID),
			AccountID:         accountID,
			FolderID:          folderID,
			RemoteID:          remoteID,
			ConversationID:    imapConversationID(parseMessageIDList(headers["references"]), env.InReplyTo, env.MessageID),
			InternetMessageID: bracketMessageID(env.MessageID),
			Subject:           subject,
			SenderName:        senderName,
			SenderEmail:       senderEmail,
			To:                imapAddressesToEmail(env.To),
			Cc:                imapAddressesToEmail(env.Cc),
			ReceivedAt:        received.UnixMilli(),
			IsRead:            imapHasFlag(m.Flags, imap.FlagSeen),
			HasAttachments:    hasAttachments,
			LocalStarred:      flagged,
			Importance:        imapImportanceFromHeaders(headers),
			Categories:        imapCategoriesFromFlags(m.Flags),
			Source:            source,
		}
		if ref := imapCalendarPart(layout); ref != nil && ref.Part.Size <= 256*1024 {
			calendars[uid] = *ref
		}
		if flagged {
			summary.FlagStatus = "flagged"
		}
		switch {
		case imapHasFlag(m.Flags, imap.FlagAnswered):
			summary.LastVerb = "replied"
		case imapHasFlag(m.Flags, imap.FlagForwarded):
			summary.LastVerb = "forwarded"
		}

		// 预览优先取纯文本部件，其次 HTML；只拉取部件开头的一小段
		var plan previewPlan
		size := int64(imapPreviewPlainBytes)
		if layout.Plain != nil && layout.Plain.Part.Size > 0 {
			plan = previewPlan{ref: layout.Plain}
		} else if layout.HTML != nil {
			plan = previewPlan{ref: layout.HTML, isHTML: true}
			size = imapPreviewHTMLBytes
		} else if layout.Plain != nil {
			plan = previewPlan{ref: layout.Plain}
		}
		if plan.ref != nil {
			plans[uid] = plan
			key := fmt.Sprintf("%s/%d", imapPartPathString(plan.ref.Path), size)
			g := groups[key]
			if g == nil {
				g = &previewGroup{path: plan.ref.Path, size: size}
				groups[key] = g
			}
			g.uids = append(g.uids, m.UID)
		}
		index[uid] = len(summaries)
		summaries = append(summaries, summary)
	}

	for uid, ref := range calendars {
		i, ok := index[uid]
		if !ok {
			continue
		}
		parts, err := cl.Fetch(imap.UIDSetNum(imap.UID(uid)), &imap.FetchOptions{
			UID: true,
			BodySection: []*imap.FetchItemBodySection{{
				Part: ref.Path,
				Peek: true,
			}},
		}).Collect()
		if err != nil || len(parts) == 0 || len(parts[0].BodySection) == 0 {
			continue
		}
		if ev, ok := parseICalendarEvent(decodeIMAPTextPart(parts[0].BodySection[0].Bytes, ref.Part)); ok {
			info := ev.meetingInfo()
			summaries[i].Meeting = &info
		}
	}

	// 部件路径相同的邮件合并成一次 partial fetch，通常 2~3 个往返即可拿齐整页预览
	for _, g := range groups {
		parts, err := cl.Fetch(imap.UIDSetNum(g.uids...), &imap.FetchOptions{
			UID: true,
			BodySection: []*imap.FetchItemBodySection{{
				Part:    g.path,
				Partial: &imap.SectionPartial{Offset: 0, Size: g.size},
				Peek:    true,
			}},
		}).Collect()
		if err != nil {
			if imapClientClosed(cl) {
				return nil, err
			}
			continue // 预览拉取失败不影响列表本身
		}
		for _, p := range parts {
			uid := uint32(p.UID)
			plan, ok := plans[uid]
			i, ok2 := index[uid]
			if !ok || !ok2 || len(p.BodySection) == 0 {
				continue
			}
			text := decodeIMAPTextPart(p.BodySection[0].Bytes, plan.ref.Part)
			summaries[i].BodyPreview = buildIMAPPreview(text, plan.isHTML)
		}
	}

	sort.SliceStable(summaries, func(i, j int) bool {
		_, ui, _, _ := parseIMAPRemoteID(summaries[i].RemoteID)
		_, uj, _, _ := parseIMAPRemoteID(summaries[j].RemoteID)
		return ui > uj
	})
	return summaries, nil
}

// FetchMessageBody 按需拉取单封邮件的正文、完整收件人与附件清单（不含附件字节）。
func (c *IMAPClient) FetchMessageBody(ctx context.Context, auth IMAPAuth, messageID string, ref IMAPMessageRef) (RemoteBodyResult, error) {
	var out RemoteBodyResult
	err := c.withSession(ctx, auth, true, func(cl *imapclient.Client, sess *imapSession) error {
		out = RemoteBodyResult{}
		uid, _, err := c.resolveUID(cl, sess, auth.AccountID, ref)
		if err != nil {
			return err
		}
		uidSet := imap.UIDSetNum(imap.UID(uid))
		msgs, err := cl.Fetch(uidSet, &imap.FetchOptions{
			UID:           true,
			InternalDate:  true,
			Envelope:      true,
			BodyStructure: &imap.FetchItemBodyStructure{Extended: true},
			BodySection:   []*imap.FetchItemBodySection{{Specifier: imap.PartSpecifierHeader, Peek: true}},
		}).Collect()
		if err != nil {
			return err
		}
		if len(msgs) == 0 {
			return errIMAPMessageGone
		}
		m := msgs[0]
		if m.Envelope != nil {
			out.To = imapAddressesToEmail(m.Envelope.To)
			out.Cc = imapAddressesToEmail(m.Envelope.Cc)
			out.Bcc = imapAddressesToEmail(m.Envelope.Bcc)
			out.Subject = strings.TrimSpace(m.Envelope.Subject)
			out.InternetMessageID = bracketMessageID(m.Envelope.MessageID)
			from := imapAddressesToEmail(m.Envelope.From)
			if len(from) == 0 {
				from = imapAddressesToEmail(m.Envelope.Sender)
			}
			if len(from) > 0 {
				out.SenderName = strings.TrimSpace(from[0].Name)
				out.SenderEmail = strings.TrimSpace(from[0].Email)
			}
			received := m.InternalDate
			if received.IsZero() {
				received = m.Envelope.Date
			}
			if !received.IsZero() {
				out.ReceivedAt = received.UnixMilli()
			}
		}
		var headers map[string]string
		if len(m.BodySection) > 0 {
			headers = parseIMAPHeaderFields(m.BodySection[0].Bytes)
			out.IsAutomated = detectAutomatedByHeaders(headers)
			if m.Envelope != nil {
				out.ConversationID = imapConversationID(parseMessageIDList(headers["references"]), m.Envelope.InReplyTo, m.Envelope.MessageID)
			}
			if out.InternetMessageID == "" {
				out.InternetMessageID = bracketMessageID(headers["message-id"])
			}
			if out.Subject == "" {
				out.Subject = strings.TrimSpace(headers["subject"])
			}
		}

		layout := analyzeIMAPBodyStructure(m.BodyStructure)
		for _, att := range layout.Attachments {
			out.Attachments = append(out.Attachments, imapAttachmentFromPart(messageID, att))
		}

		bodyRef, isHTML := layout.HTML, true
		if bodyRef == nil {
			bodyRef, isHTML = layout.Plain, false
		}
		out.BodyType = "text"
		if bodyRef == nil {
			return nil
		}
		section := &imap.FetchItemBodySection{Part: bodyRef.Path, Peek: true}
		if int64(bodyRef.Part.Size) > imapMaxBodyBytes {
			section.Partial = &imap.SectionPartial{Offset: 0, Size: imapMaxBodyBytes}
		}
		parts, err := cl.Fetch(uidSet, &imap.FetchOptions{UID: true, BodySection: []*imap.FetchItemBodySection{section}}).Collect()
		if err != nil {
			return err
		}
		if len(parts) == 0 || len(parts[0].BodySection) == 0 {
			return nil
		}
		text := decodeIMAPTextPart(parts[0].BodySection[0].Bytes, bodyRef.Part)
		if isHTML {
			out.BodyType = "html"
			out.BodyHTML = text
			out.BodyText = stripHTMLToPlainText(text)
		} else {
			out.BodyText = text
		}
		return nil
	})
	if err != nil {
		return RemoteBodyResult{}, err
	}
	return out, nil
}

// DownloadAttachment 下载并解码一个附件部件（attachmentRemoteID 形如 part:2 或 part:1.2）。
func (c *IMAPClient) DownloadAttachment(ctx context.Context, auth IMAPAuth, ref IMAPMessageRef, attachmentRemoteID string) ([]byte, error) {
	path, ok := parseIMAPPartPath(attachmentRemoteID)
	if !ok {
		return nil, errors.New("附件标识无效")
	}
	var out []byte
	err := c.withSession(ctx, auth, true, func(cl *imapclient.Client, sess *imapSession) error {
		out = nil
		uid, _, err := c.resolveUID(cl, sess, auth.AccountID, ref)
		if err != nil {
			return err
		}
		// 第一步：仅轻量拉取 BodyStructure，先校验编码与体积上限，避免超大附件一次性撑爆内存
		metaMsgs, err := cl.Fetch(imap.UIDSetNum(imap.UID(uid)), &imap.FetchOptions{
			UID:           true,
			BodyStructure: &imap.FetchItemBodyStructure{Extended: true},
		}).Collect()
		if err != nil {
			return err
		}
		if len(metaMsgs) == 0 {
			return errIMAPMessageGone
		}
		encoding := ""
		var encodedLimit uint32 = uint32(imapMaxAttachmentBytes * 4 / 3)
		want := imapPartPathString(path)
		for _, att := range analyzeIMAPBodyStructure(metaMsgs[0].BodyStructure).Attachments {
			if imapPartPathString(att.Path) == want {
				encoding = att.Part.Encoding
				if att.Part.Size > encodedLimit {
					return fmt.Errorf("附件体积超过上限（最大支持 %d MB）", imapMaxAttachmentBytes>>20)
				}
				break
			}
		}
		// 第二步：受上限保护地拉取附件内容
		msgs, err := cl.Fetch(imap.UIDSetNum(imap.UID(uid)), &imap.FetchOptions{
			UID: true,
			BodySection: []*imap.FetchItemBodySection{{
				Part:    path,
				Peek:    true,
				Partial: &imap.SectionPartial{Size: int64(encodedLimit) + 1},
			}},
		}).Collect()
		if err != nil {
			return err
		}
		if len(msgs) == 0 {
			return errIMAPMessageGone
		}
		m := msgs[0]
		if len(m.BodySection) == 0 {
			return errors.New("服务器未返回附件内容")
		}
		if int64(len(m.BodySection[0].Bytes)) > int64(encodedLimit) {
			return fmt.Errorf("附件体积超过上限（最大支持 %d MB）", imapMaxAttachmentBytes>>20)
		}
		decoded := decodeTransferEncoding(m.BodySection[0].Bytes, encoding)
		if len(decoded) > imapMaxAttachmentBytes {
			return fmt.Errorf("附件解码后体积超过上限（最大支持 %d MB）", imapMaxAttachmentBytes>>20)
		}
		out = decoded
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// SetFlags 增删邮件标志（\Seen / \Flagged / \Answered 等），幂等。
func (c *IMAPClient) SetFlags(ctx context.Context, auth IMAPAuth, ref IMAPMessageRef, add, remove []imap.Flag) error {
	return c.withSession(ctx, auth, true, func(cl *imapclient.Client, sess *imapSession) error {
		uid, _, err := c.resolveUID(cl, sess, auth.AccountID, ref)
		if err != nil {
			return err
		}
		uidSet := imap.UIDSetNum(imap.UID(uid))
		if len(add) > 0 {
			if err := cl.Store(uidSet, &imap.StoreFlags{Op: imap.StoreFlagsAdd, Silent: true, Flags: add}, nil).Close(); err != nil {
				return err
			}
		}
		if len(remove) > 0 {
			if err := cl.Store(uidSet, &imap.StoreFlags{Op: imap.StoreFlagsDel, Silent: true, Flags: remove}, nil).Close(); err != nil {
				return err
			}
		}
		return nil
	})
}

// MoveMessage 把邮件移动到目标邮件夹，返回它在目标邮件夹中的新远端 ID；无法确定新 UID 时返回空串。
func (c *IMAPClient) MoveMessage(ctx context.Context, auth IMAPAuth, ref IMAPMessageRef, targetMailbox string) (string, error) {
	newRemoteID := ""
	err := c.withSession(ctx, auth, false, func(cl *imapclient.Client, sess *imapSession) error {
		uid, mailbox, err := c.resolveUID(cl, sess, auth.AccountID, ref)
		if err != nil {
			return err
		}
		if mailbox == targetMailbox {
			newRemoteID = imapRemoteID(sess.validity, uid, mailbox)
			return nil
		}
		uidSet := imap.UIDSetNum(imap.UID(uid))
		caps := cl.Caps()
		var destValidity uint32
		var destUIDs []imap.UID

		if caps.Has(imap.CapMove) || caps.Has(imap.CapIMAP4rev2) || caps.Has(imap.CapUIDPlus) {
			// 支持 MOVE 时原子移动；仅支持 UIDPLUS 时由库退化为 COPY + \Deleted + UID EXPUNGE（只清除这一封）
			data, err := cl.Move(uidSet, targetMailbox).Wait()
			if err != nil {
				return err
			}
			destValidity = data.UIDValidity
			if set, ok := data.DestUIDs.(imap.UIDSet); ok {
				destUIDs, _ = set.Nums()
			}
		} else {
			// 既无 MOVE 也无 UIDPLUS：只复制并标记删除，绝不执行会波及其他邮件的整夹 EXPUNGE
			data, err := cl.Copy(uidSet, targetMailbox).Wait()
			if err != nil {
				return err
			}
			destValidity = data.UIDValidity
			destUIDs, _ = data.DestUIDs.Nums()
			if err := cl.Store(uidSet, &imap.StoreFlags{Op: imap.StoreFlagsAdd, Silent: true, Flags: []imap.Flag{imap.FlagDeleted}}, nil).Close(); err != nil {
				return err
			}
		}

		if destValidity != 0 && len(destUIDs) > 0 {
			newRemoteID = imapRemoteID(destValidity, uint32(destUIDs[0]), targetMailbox)
			return nil
		}
		// 服务器未回传 COPYUID：到目标邮件夹按 Message-ID 找回新 UID（失败不影响移动本身已成功）
		if normalizeMessageID(ref.InternetMessageID) == "" {
			return nil
		}
		validity, err := sess.selectMailbox(cl, targetMailbox)
		if err != nil {
			return nil
		}
		if uids, err := searchUIDsByMessageID(cl, ref.InternetMessageID); err == nil {
			if len(uids) == 1 {
				newRemoteID = imapRemoteID(validity, uint32(uids[0]), targetMailbox)
			}
		}
		return nil
	})
	return newRemoteID, err
}

// ExpungeMessage 彻底删除一封邮件：标记 \Deleted，并在服务器支持 UIDPLUS 时只清除这一封。
// 不支持 UIDPLUS 时仅保留 \Deleted 标记（本应用视同已删除），不做整夹 EXPUNGE。
func (c *IMAPClient) ExpungeMessage(ctx context.Context, auth IMAPAuth, ref IMAPMessageRef) error {
	return c.withSession(ctx, auth, true, func(cl *imapclient.Client, sess *imapSession) error {
		uid, _, err := c.resolveUID(cl, sess, auth.AccountID, ref)
		if errors.Is(err, errIMAPMessageGone) {
			return nil
		}
		if err != nil {
			return err
		}
		uidSet := imap.UIDSetNum(imap.UID(uid))
		if err := cl.Store(uidSet, &imap.StoreFlags{Op: imap.StoreFlagsAdd, Silent: true, Flags: []imap.Flag{imap.FlagDeleted}}, nil).Close(); err != nil {
			return err
		}
		caps := cl.Caps()
		if caps.Has(imap.CapUIDPlus) || caps.Has(imap.CapIMAP4rev2) {
			return cl.UIDExpunge(uidSet).Close()
		}
		return nil
	})
}

// AppendMessage 把一封完整报文追加到邮件夹（保存草稿 / 已发送副本），服务器支持 UIDPLUS 时返回新远端 ID。
func (c *IMAPClient) AppendMessage(ctx context.Context, auth IMAPAuth, mailbox string, raw []byte, flags []imap.Flag, date time.Time) (string, error) {
	remoteID := ""
	err := c.withSession(ctx, auth, false, func(cl *imapclient.Client, sess *imapSession) error {
		cmd := cl.Append(mailbox, int64(len(raw)), &imap.AppendOptions{Flags: flags, Time: date})
		if _, err := cmd.Write(raw); err != nil {
			_ = cmd.Close()
			return err
		}
		if err := cmd.Close(); err != nil {
			return err
		}
		data, err := cmd.Wait()
		if err != nil {
			return err
		}
		if data != nil && data.UID != 0 && data.UIDValidity != 0 {
			remoteID = imapRemoteID(data.UIDValidity, uint32(data.UID), mailbox)
		}
		return nil
	})
	return remoteID, err
}

// FindByMessageID 在邮件夹中按 Message-ID 查找邮件，返回其远端 ID；未找到返回空串。
func (c *IMAPClient) FindByMessageID(ctx context.Context, auth IMAPAuth, mailbox, messageID string) (string, error) {
	remoteID := ""
	err := c.withSession(ctx, auth, true, func(cl *imapclient.Client, sess *imapSession) error {
		remoteID = ""
		validity, _, err := sess.refreshMailbox(cl, mailbox)
		if err != nil {
			return err
		}
		uids, err := searchUIDsByMessageID(cl, messageID)
		if err != nil {
			return err
		}
		if uid := maxIMAPUID(uids); uid > 0 {
			remoteID = imapRemoteID(validity, uid, mailbox)
		}
		return nil
	})
	return remoteID, err
}

// ResolveByMessageIDs 在邮件夹中批量按 Message-ID 定位邮件，返回 Message-ID（不含尖括号）→ 新远端 ID。
// 用于 UIDVALIDITY 变化后把本地邮件重新绑定到新 UID，保住星标、归档与 AI 决策等本地状态。
func (c *IMAPClient) ResolveByMessageIDs(ctx context.Context, auth IMAPAuth, mailbox string, messageIDs []string) (map[string]string, error) {
	out := make(map[string]string)
	if len(messageIDs) == 0 {
		return out, nil
	}
	err := c.withSession(ctx, auth, true, func(cl *imapclient.Client, sess *imapSession) error {
		validity, err := sess.selectMailbox(cl, mailbox)
		if err != nil {
			return err
		}
		type pendingSearch struct {
			mid string
			cmd *imapclient.SearchCommand
		}
		var pending []pendingSearch
		for _, raw := range messageIDs {
			mid := normalizeMessageID(raw)
			if mid == "" {
				continue
			}
			pending = append(pending, pendingSearch{mid: mid, cmd: cl.UIDSearch(&imap.SearchCriteria{
				Header: []imap.SearchCriteriaHeaderField{{Key: "Message-ID", Value: "<" + mid + ">"}},
			}, nil)})
		}
		for _, p := range pending {
			data, err := p.cmd.Wait()
			if err != nil {
				continue
			}
			if uid := maxIMAPUID(data.AllUIDs()); uid > 0 {
				out[p.mid] = imapRemoteID(validity, uid, mailbox)
			}
		}
		return nil
	})
	return out, err
}

// SearchFolder 在单个邮件夹内做服务器端全文检索，返回最新的若干封匹配邮件。
func (c *IMAPClient) SearchFolder(ctx context.Context, auth IMAPAuth, folderID, mailbox, query string, limit int) ([]MessageSummary, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return nil, nil
	}
	if limit <= 0 {
		limit = 20
	}
	var out []MessageSummary
	err := c.withSession(ctx, auth, true, func(cl *imapclient.Client, sess *imapSession) error {
		out = nil
		validity, err := sess.selectMailbox(cl, mailbox)
		if err != nil {
			return err
		}
		notDeleted := []imap.Flag{imap.FlagDeleted}
		data, err := cl.UIDSearch(&imap.SearchCriteria{Text: []string{query}, NotFlag: notDeleted}, nil).Wait()
		if err != nil {
			if imapClientClosed(cl) {
				return err
			}
			// 部分服务器不支持或限制 TEXT 全文检索，改为在主题、发件人、收件人和抄送之间取并集
			data, err = cl.UIDSearch(imapTextFallbackCriteria(query, notDeleted), nil).Wait()
			if err != nil {
				return err
			}
		}
		uids := data.AllUIDs()
		sort.Slice(uids, func(i, j int) bool { return uids[i] > uids[j] })
		if len(uids) > limit {
			uids = uids[:limit]
		}
		out, err = fetchIMAPSummaries(cl, auth.AccountID, folderID, mailbox, validity, uids, "remote-search")
		return err
	})
	return out, err
}

// imapTextFallbackCriteria 在服务器拒绝 TEXT 时，用主题、发件人、收件人、抄送的并集继续检索。
// IMAP 的 OR 只能连接两个条件，所以分成（主题 OR 发件人）OR（收件人 OR 抄送），避免四项被 AND 在一起。
func imapTextFallbackCriteria(query string, notDeleted []imap.Flag) *imap.SearchCriteria {
	header := func(key string) imap.SearchCriteria {
		return imap.SearchCriteria{Header: []imap.SearchCriteriaHeaderField{{Key: key, Value: query}}}
	}
	return &imap.SearchCriteria{
		NotFlag: notDeleted,
		Or: [][2]imap.SearchCriteria{{
			{Or: [][2]imap.SearchCriteria{{header("Subject"), header("From")}}},
			{Or: [][2]imap.SearchCriteria{{header("To"), header("Cc")}}},
		}},
	}
}

// CreateFolder 新建邮件夹，返回完整邮件夹名。parentMailbox 为空表示建在个人命名空间顶层。
func (c *IMAPClient) CreateFolder(ctx context.Context, auth IMAPAuth, parentMailbox, name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", errors.New("文件夹名称不能为空")
	}
	full := ""
	err := c.withSession(ctx, auth, false, func(cl *imapclient.Client, sess *imapSession) error {
		prefix, delim := "", rune(0)
		if parentMailbox != "" {
			items, err := cl.List("", parentMailbox, nil).Collect()
			if err != nil {
				return err
			}
			if len(items) == 0 || items[0].Delim == 0 {
				return errors.New("该邮件夹不支持创建子文件夹")
			}
			delim = items[0].Delim
			prefix = parentMailbox + string(delim)
		} else {
			// 部分服务器（如 Courier / Cyrus）要求个人邮件夹建在 INBOX. 命名空间下
			if cl.Caps().Has(imap.CapNamespace) || cl.Caps().Has(imap.CapIMAP4rev2) {
				if ns, err := cl.Namespace().Wait(); err == nil && ns != nil && len(ns.Personal) > 0 {
					prefix, delim = ns.Personal[0].Prefix, ns.Personal[0].Delim
				}
			}
			if delim == 0 {
				if items, err := cl.List("", "", nil).Collect(); err == nil && len(items) > 0 {
					delim = items[0].Delim
				}
			}
		}
		if delim != 0 && strings.ContainsRune(name, delim) {
			return fmt.Errorf("文件夹名称不能包含层级分隔符「%c」", delim)
		}
		full = prefix + name
		if err := cl.Create(full, nil).Wait(); err != nil {
			return err
		}
		_ = cl.Subscribe(full).Wait()
		return nil
	})
	if err != nil {
		return "", err
	}
	return full, nil
}

// errIMAPIdleUnsupported 表示服务器没有 IDLE 扩展，调用方应退回定时轮询。
var errIMAPIdleUnsupported = errors.New("imap idle unsupported")

// IdleMailbox 在独立连接上对一个邮件夹执行 IDLE。邮件数量变化时调用 onChange（使用其他连接同步），直到 ctx 取消或连接断开。
func (c *IMAPClient) IdleMailbox(ctx context.Context, auth IMAPAuth, mailbox string, onChange func()) error {
	if mailbox == "" {
		return errors.New("邮件夹名称为空")
	}
	changes := make(chan struct{}, 1)
	signal := func() {
		select {
		case changes <- struct{}{}:
		default:
		}
	}
	cl, err := c.dialWithHandler(ctx, auth, &imapclient.UnilateralDataHandler{
		Mailbox: func(data *imapclient.UnilateralDataMailbox) {
			if data != nil && data.NumMessages != nil {
				signal()
			}
		},
		Expunge: func(uint32) { signal() },
		Fetch: func(message *imapclient.FetchMessageData) {
			if message != nil {
				_, _ = message.Collect()
				signal()
			}
		},
	})
	if err != nil {
		return err
	}
	defer cl.Close()
	// 取消 ctx 时立刻关闭底层连接，打断 Select / Idle / Wait 阻塞
	stopCancel := context.AfterFunc(ctx, func() { _ = cl.Close() })
	defer stopCancel()

	if !cl.Caps().Has(imap.CapIdle) {
		return errIMAPIdleUnsupported
	}
	if _, err := cl.Select(mailbox, nil).Wait(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return wrapIMAPError(err)
	}
	select {
	case <-changes:
	default:
	}
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		cmd, err := cl.Idle()
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return wrapIMAPError(err)
		}
		// RFC 2177 要求单次 IDLE 不超过 29 分钟，定时发送 DONE 续约并探测半开连接
		renewTimer := time.NewTimer(imapIdleRenewInterval)
		select {
		case <-ctx.Done():
			renewTimer.Stop()
			_ = cmd.Close()
			_ = cmd.Wait()
			return ctx.Err()
		case <-cl.Closed():
			renewTimer.Stop()
			_ = cmd.Close()
			_ = cmd.Wait()
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return errors.New("IMAP IDLE 连接已断开")
		case <-renewTimer.C:
			if err := cmd.Close(); err != nil {
				return wrapIMAPError(err)
			}
			if err := cmd.Wait(); err != nil {
				return wrapIMAPError(err)
			}
		case <-changes:
			renewTimer.Stop()
			if err := cmd.Close(); err != nil {
				return wrapIMAPError(err)
			}
			if err := cmd.Wait(); err != nil {
				return wrapIMAPError(err)
			}
			if onChange != nil {
				onChange()
			}
		}
	}
}

// GetMailboxDelimiter 向服务器查询指定邮件夹（或默认命名空间）的真实层级分隔符。
func (c *IMAPClient) GetMailboxDelimiter(ctx context.Context, auth IMAPAuth, mailbox string) (string, error) {
	delim := ""
	err := c.withSession(ctx, auth, true, func(cl *imapclient.Client, sess *imapSession) error {
		if mailbox != "" {
			if items, err := cl.List("", mailbox, nil).Collect(); err == nil && len(items) > 0 && items[0].Delim != 0 {
				delim = string(items[0].Delim)
				return nil
			}
		}
		if cl.Caps().Has(imap.CapNamespace) || cl.Caps().Has(imap.CapIMAP4rev2) {
			if ns, err := cl.Namespace().Wait(); err == nil && ns != nil && len(ns.Personal) > 0 && ns.Personal[0].Delim != 0 {
				delim = string(ns.Personal[0].Delim)
				return nil
			}
		}
		if items, err := cl.List("", "", nil).Collect(); err == nil && len(items) > 0 && items[0].Delim != 0 {
			delim = string(items[0].Delim)
		}
		return nil
	})
	return delim, err
}

// ListSubmailboxes 实时列出服务器上指定邮件夹的全部下级子夹名。
func (c *IMAPClient) ListSubmailboxes(ctx context.Context, auth IMAPAuth, mailbox, delim string) ([]string, error) {
	if mailbox == "" || delim == "" {
		return nil, nil
	}
	var subs []string
	err := c.withSession(ctx, auth, true, func(cl *imapclient.Client, sess *imapSession) error {
		items, err := cl.List("", mailbox+delim+"*", nil).Collect()
		if err != nil {
			return wrapIMAPError(err)
		}
		subs = make([]string, 0, len(items))
		for _, item := range items {
			if item.Mailbox != "" && item.Mailbox != mailbox {
				subs = append(subs, item.Mailbox)
			}
		}
		return nil
	})
	return subs, err
}

// MoveAllMailboxMessages 把服务器上 srcMailbox 中所有未标记 \Deleted 的邮件批量移入 targetMailbox。
// 用于安全删夹前清空远端全部邮件（含尚未同步到本地的邮件），严禁永久丢信。
func (c *IMAPClient) MoveAllMailboxMessages(ctx context.Context, auth IMAPAuth, srcMailbox, targetMailbox string) (int, error) {
	if srcMailbox == "" || strings.EqualFold(srcMailbox, "INBOX") {
		return 0, errors.New("不能清空该邮件夹")
	}
	moved := 0
	err := c.withSession(ctx, auth, false, func(cl *imapclient.Client, sess *imapSession) error {
		if _, err := sess.selectMailbox(cl, srcMailbox); err != nil {
			return err
		}
		data, err := cl.UIDSearch(&imap.SearchCriteria{NotFlag: []imap.Flag{imap.FlagDeleted}}, nil).Wait()
		if err != nil {
			return wrapIMAPError(err)
		}
		uids := data.AllUIDs()
		if len(uids) == 0 {
			return nil
		}
		if strings.TrimSpace(targetMailbox) == "" {
			return errors.New("未找到「已删除」文件夹，为防止永久丢信已中止删除非空文件夹")
		}
		if srcMailbox == targetMailbox {
			return nil
		}
		caps := cl.Caps()
		const batchSize = 100
		for start := 0; start < len(uids); start += batchSize {
			end := start + batchSize
			if end > len(uids) {
				end = len(uids)
			}
			var uidSet imap.UIDSet
			for _, u := range uids[start:end] {
				uidSet.AddNum(u)
			}
			if caps.Has(imap.CapMove) || caps.Has(imap.CapIMAP4rev2) || caps.Has(imap.CapUIDPlus) {
				if _, err := cl.Move(uidSet, targetMailbox).Wait(); err != nil {
					return wrapIMAPError(err)
				}
			} else {
				if _, err := cl.Copy(uidSet, targetMailbox).Wait(); err != nil {
					return wrapIMAPError(err)
				}
				if err := cl.Store(uidSet, &imap.StoreFlags{Op: imap.StoreFlagsAdd, Silent: true, Flags: []imap.Flag{imap.FlagDeleted}}, nil).Close(); err != nil {
					return wrapIMAPError(err)
				}
			}
			moved += end - start
		}
		return nil
	})
	return moved, err
}

// RenameMailboxTree 重命名邮件夹。若服务器没有连带改名下级邮件夹，再逐个改名。
func (c *IMAPClient) RenameMailboxTree(ctx context.Context, auth IMAPAuth, oldName, newName, delim string) error {
	if oldName == "" || newName == "" || oldName == newName {
		return errors.New("邮件夹名称无效")
	}
	return c.withSession(ctx, auth, false, func(cl *imapclient.Client, sess *imapSession) error {
		if sess.mailbox == oldName || (delim != "" && strings.HasPrefix(sess.mailbox, oldName+delim)) {
			if _, err := sess.selectMailbox(cl, "INBOX"); err != nil {
				sess.mailbox = ""
			}
		}
		if err := cl.Rename(oldName, newName, nil).Wait(); err != nil {
			return wrapIMAPError(err)
		}
		_ = cl.Subscribe(newName).Wait()
		if delim == "" {
			return nil
		}
		items, err := cl.List("", oldName+delim+"*", nil).Collect()
		if err != nil {
			return wrapIMAPError(err)
		}
		sort.Slice(items, func(i, j int) bool {
			return strings.Count(items[i].Mailbox, delim) < strings.Count(items[j].Mailbox, delim)
		})
		for _, item := range items {
			renamed, ok := renameMailboxPath(item.Mailbox, oldName, newName, delim)
			if !ok || renamed == item.Mailbox {
				continue
			}
			if err := cl.Rename(item.Mailbox, renamed, nil).Wait(); err != nil {
				return wrapIMAPError(err)
			}
			_ = cl.Subscribe(renamed).Wait()
		}
		return nil
	})
}

// DeleteMailbox 删除一个空邮件夹。调用方必须先把其中邮件移走。
func (c *IMAPClient) DeleteMailbox(ctx context.Context, auth IMAPAuth, mailbox string) error {
	if mailbox == "" || strings.EqualFold(mailbox, "INBOX") {
		return errors.New("不能删除该邮件夹")
	}
	return c.withSession(ctx, auth, false, func(cl *imapclient.Client, sess *imapSession) error {
		if sess.mailbox == mailbox {
			if _, err := sess.selectMailbox(cl, "INBOX"); err != nil {
				return err
			}
		}
		if err := cl.Delete(mailbox).Wait(); err != nil {
			return wrapIMAPError(err)
		}
		sess.mailbox = ""
		return nil
	})
}

// FetchTextCalendar 读取邮件中的 text/calendar 部件，供会议回应使用。
func (c *IMAPClient) FetchTextCalendar(ctx context.Context, auth IMAPAuth, ref IMAPMessageRef) (string, error) {
	var out string
	err := c.withSession(ctx, auth, true, func(cl *imapclient.Client, sess *imapSession) error {
		uid, _, err := c.resolveUID(cl, sess, auth.AccountID, ref)
		if err != nil {
			return err
		}
		msgs, err := cl.Fetch(imap.UIDSetNum(imap.UID(uid)), &imap.FetchOptions{
			UID:           true,
			BodyStructure: &imap.FetchItemBodyStructure{Extended: true},
		}).Collect()
		if err != nil {
			return err
		}
		if len(msgs) == 0 {
			return errIMAPMessageGone
		}
		refPart := imapCalendarPart(analyzeIMAPBodyStructure(msgs[0].BodyStructure))
		if refPart == nil {
			return errors.New("这封邮件里没有会议邀请")
		}
		if refPart.Part.Size > imapMaxCalendarBytes {
			return errors.New("会议邀请内容体积过大，已拒绝加载")
		}
		parts, err := cl.Fetch(imap.UIDSetNum(imap.UID(uid)), &imap.FetchOptions{
			BodySection: []*imap.FetchItemBodySection{{
				Part:    refPart.Path,
				Peek:    true,
				Partial: &imap.SectionPartial{Size: imapMaxCalendarBytes},
			}},
		}).Collect()
		if err != nil {
			return err
		}
		if len(parts) == 0 || len(parts[0].BodySection) == 0 {
			return errors.New("服务器未返回会议内容")
		}
		out = decodeIMAPTextPart(parts[0].BodySection[0].Bytes, refPart.Part)
		return nil
	})
	return out, err
}
