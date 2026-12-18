package main

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/smtp"
	"net/textproto"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	smtpDialTimeout = 20 * time.Second
	smtpBaseTimeout = 90 * time.Second
)

// errSMTPOutcomeUnknown 表示报文已开始提交、但未收到服务器的最终应答：邮件可能已发出，也可能没有。
// 这种情况绝不自动重发，否则对方可能收到两封。
var errSMTPOutcomeUnknown = errors.New("发送结果未知：邮件提交过程中连接中断，可能已经发出。请先到「已发送」确认，再决定是否重发")

// SMTPAuth 是一次 SMTP 发信所需的连接与认证信息。
type SMTPAuth struct {
	Endpoint    string // smtps://host:465（隐式 TLS）或 smtp://host:587（STARTTLS）
	Username    string
	Password    string
	AccessToken string // 非空时使用 XOAUTH2，不再发送密码
}

// SMTPClient 通过 SMTP 提交邮件。每次发信新建连接，全程 TLS，拒绝明文认证。
type SMTPClient struct {
	tlsConfig *tls.Config // 仅单测注入自签根证书；生产环境为 nil
}

func newSMTPClient() *SMTPClient { return &SMTPClient{} }

// smtpLoginAuth 实现 AUTH LOGIN（部分服务商不支持 AUTH PLAIN）。
type smtpLoginAuth struct {
	username, password string
}

func (a *smtpLoginAuth) Start(server *smtp.ServerInfo) (string, []byte, error) {
	if !server.TLS {
		return "", nil, errors.New("拒绝在未加密连接上发送密码")
	}
	return "LOGIN", nil, nil
}

func (a *smtpLoginAuth) Next(fromServer []byte, more bool) ([]byte, error) {
	if !more {
		return nil, nil
	}
	prompt := strings.ToLower(strings.TrimSpace(string(fromServer)))
	switch {
	case strings.HasPrefix(prompt, "username"):
		return []byte(a.username), nil
	case strings.HasPrefix(prompt, "password"):
		return []byte(a.password), nil
	}
	return nil, fmt.Errorf("SMTP 服务器返回了无法识别的认证提示：%s", fromServer)
}

type smtpXOAuth2Auth struct {
	username, token string
	sawError        bool
}

func (a *smtpXOAuth2Auth) Start(server *smtp.ServerInfo) (string, []byte, error) {
	if !server.TLS {
		return "", nil, errors.New("拒绝在未加密连接上发送令牌")
	}
	return "XOAUTH2", xoauth2InitialResponse(a.username, a.token), nil
}

func (a *smtpXOAuth2Auth) Next(fromServer []byte, more bool) ([]byte, error) {
	if !more {
		return nil, nil
	}
	if a.sawError {
		msg := strings.TrimSpace(string(fromServer))
		if len(msg) > 200 {
			msg = msg[:200] + "…"
		}
		return nil, fmt.Errorf("SMTP OAuth 登录被拒绝：%s", msg)
	}
	// 按 Google / Microsoft XOAUTH2 规范，首次收到 334 错误挑战时需回空响应以换取标准 535 应答
	a.sawError = true
	return []byte{}, nil
}

// connect 建立已加密、已认证的 SMTP 会话。
func (c *SMTPClient) connect(ctx context.Context, auth SMTPAuth, timeout time.Duration) (*smtp.Client, net.Conn, error) {
	host, port, implicitTLS, err := parseMailServerEndpoint(auth.Endpoint, "smtp")
	if err != nil {
		return nil, nil, err
	}
	auth.Password = normalizeMailPassword(auth.Password)
	if strings.TrimSpace(auth.Username) == "" || (auth.Password == "" && strings.TrimSpace(auth.AccessToken) == "") {
		return nil, nil, errors.New("SMTP 账号缺少用户名或凭据，请在设置中更新")
	}
	addr := net.JoinHostPort(host, port)
	tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if c.tlsConfig != nil {
		tlsCfg = c.tlsConfig.Clone()
	}
	tlsCfg.ServerName = host

	dialer := &net.Dialer{Timeout: smtpDialTimeout}
	var conn net.Conn
	if implicitTLS {
		conn, err = (&tls.Dialer{NetDialer: dialer, Config: tlsCfg}).DialContext(ctx, "tcp", addr)
	} else {
		conn, err = dialer.DialContext(ctx, "tcp", addr)
	}
	if err != nil {
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		return nil, nil, fmt.Errorf("无法连接 SMTP 服务器 %s：%w", addr, err)
	}
	_ = conn.SetDeadline(time.Now().Add(timeout))
	// 握手与认证阶段同样响应 ctx 取消
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()

	fail := func(format string, args ...any) (*smtp.Client, net.Conn, error) {
		_ = conn.Close()
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		return nil, nil, fmt.Errorf(format, args...)
	}

	cl, err := smtp.NewClient(conn, host)
	if err != nil {
		return fail("SMTP 服务器 %s 握手失败：%v", addr, err)
	}
	if err := cl.Hello("localhost"); err != nil {
		return fail("SMTP 服务器 %s 握手失败：%v", addr, err)
	}
	if !implicitTLS {
		// 587 端口必须先升级到 TLS；服务器不支持 STARTTLS 时直接失败，绝不明文发送密码
		if ok, _ := cl.Extension("STARTTLS"); !ok {
			return fail("SMTP 服务器 %s 不支持 STARTTLS 加密，已拒绝明文认证", addr)
		}
		if err := cl.StartTLS(tlsCfg); err != nil {
			return fail("SMTP 服务器 %s 的 STARTTLS 加密升级失败：%v", addr, err)
		}
	}

	ok, mechs := cl.Extension("AUTH")
	if !ok {
		return fail("SMTP 服务器 %s 未提供密码认证方式", addr)
	}
	mechSet := make(map[string]bool)
	for _, m := range strings.Fields(strings.ToUpper(mechs)) {
		mechSet[m] = true
	}
	var mech smtp.Auth
	switch {
	case strings.TrimSpace(auth.AccessToken) != "" && mechSet["XOAUTH2"]:
		mech = &smtpXOAuth2Auth{username: auth.Username, token: auth.AccessToken}
	case strings.TrimSpace(auth.AccessToken) != "":
		return fail("SMTP 服务器 %s 不支持 XOAUTH2 授权", addr)
	case mechSet["PLAIN"]:
		mech = smtp.PlainAuth("", auth.Username, auth.Password, host)
	case mechSet["LOGIN"]:
		mech = &smtpLoginAuth{username: auth.Username, password: auth.Password}
	default:
		return fail("SMTP 服务器 %s 仅支持 %s 认证（可能需要 OAuth 授权），当前版本暂不支持", addr, strings.TrimSpace(mechs))
	}
	if err := cl.Auth(mech); err != nil {
		var te *textproto.Error
		if errors.As(err, &te) {
			return fail("SMTP 登录失败，请检查用户名与密码（多数邮箱需使用「客户端授权码 / 应用专用密码」）：%s", strings.TrimSpace(te.Msg))
		}
		return fail("SMTP 登录失败：%v", err)
	}
	return cl, conn, nil
}

// Verify 校验 SMTP 服务器可达且凭据有效（不发送任何邮件）。
func (c *SMTPClient) Verify(ctx context.Context, auth SMTPAuth) error {
	cl, conn, err := c.connect(ctx, auth, smtpBaseTimeout)
	if err != nil {
		return err
	}
	_ = cl.Quit()
	_ = conn.Close()
	return nil
}

// Send 提交一封完整的 RFC 5322 报文。recipients 为信封收件人（含密送），raw 中不得包含 Bcc 头。
// 返回 errSMTPOutcomeUnknown 时调用方不得自动重试。
func (c *SMTPClient) Send(ctx context.Context, auth SMTPAuth, from string, recipients []string, raw []byte) error {
	from = strings.TrimSpace(from)
	var rcpts []string
	seen := make(map[string]bool)
	for _, r := range recipients {
		r = strings.TrimSpace(r)
		if key := strings.ToLower(r); r != "" && !seen[key] {
			seen[key] = true
			rcpts = append(rcpts, r)
		}
	}
	if from == "" || len(rcpts) == 0 {
		return errors.New("发件人或收件人为空")
	}
	for _, addr := range append([]string{from}, rcpts...) {
		if !isValidSMTPEnvelopeAddress(addr) {
			return fmt.Errorf("邮箱地址格式不正确：%s", addr)
		}
	}
	if rawContainsBccHeader(raw) {
		return errors.New("安全保护：外发 SMTP 报文头不得包含 Bcc 字段")
	}

	// 大附件按 1MB / 20 秒追加超时预算
	timeout := smtpBaseTimeout + time.Duration(len(raw)>>20)*20*time.Second
	cl, conn, err := c.connect(ctx, auth, timeout)
	if err != nil {
		return err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()

	definite := func(stage string, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var te *textproto.Error
		if errors.As(err, &te) {
			return fmt.Errorf("SMTP 服务器拒绝了%s：%d %s", stage, te.Code, strings.TrimSpace(te.Msg))
		}
		return fmt.Errorf("SMTP %s失败：%w", stage, err)
	}

	if err := cl.Mail(from); err != nil {
		return definite("发件人", err)
	}
	for _, r := range rcpts {
		if err := cl.Rcpt(r); err != nil {
			return definite("收件人 "+r+" ", err)
		}
	}
	w, err := cl.Data()
	if err != nil {
		return definite("邮件提交", err)
	}
	// 报文正文尚未写完就出错：结束符没有发出，服务器不会投递，属于确定失败
	if _, err := w.Write(raw); err != nil {
		return definite("邮件提交", err)
	}
	// Close 会发出结束符并等待最终应答：此后只有服务器明确回复拒绝才算确定失败，其余一律按「结果未知」处理
	if err := w.Close(); err != nil {
		var te *textproto.Error
		if errors.As(err, &te) {
			return fmt.Errorf("SMTP 服务器拒绝了这封邮件：%d %s", te.Code, strings.TrimSpace(te.Msg))
		}
		return errSMTPOutcomeUnknown
	}
	_ = cl.Quit()
	return nil
}

// hasDisallowedAddressRune 检测非法 UTF-8、C0/C1 控制字符（含 U+0085）与 Unicode 格式/零宽字符（含 U+FEFF）。
func hasDisallowedAddressRune(s string) bool {
	if !utf8.ValidString(s) {
		return true
	}
	for _, r := range s {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return true
		}
	}
	return false
}

// isValidSMTPEnvelopeAddress 拒绝所有 Unicode 空白、控制字符、格式/零宽字符、尖括号、冒号、/o= 目录路由及缺少有效本地部/域名或含多个 @ 的地址。
func isValidSMTPEnvelopeAddress(addr string) bool {
	if addr == "" || hasDisallowedAddressRune(addr) {
		return false
	}
	if strings.HasPrefix(strings.ToLower(addr), "/o=") {
		return false
	}
	at := -1
	for i, r := range addr {
		if unicode.IsSpace(r) || r == '<' || r == '>' || r == ':' {
			return false
		}
		if r == '@' {
			if at >= 0 {
				return false
			}
			at = i
		}
	}
	return at > 0 && at < len(addr)-1
}

// rawContainsBccHeader 扫描报文头区域（首个空行前）是否包含 Bcc 头，作为外发防密送泄露的底层护栏。
func rawContainsBccHeader(raw []byte) bool {
	header := raw
	if idx := strings.Index(string(raw), "\r\n\r\n"); idx >= 0 {
		header = raw[:idx]
	} else if idx := strings.Index(string(raw), "\n\n"); idx >= 0 {
		header = raw[:idx]
	}
	for _, line := range strings.Split(strings.ReplaceAll(string(header), "\r\n", "\n"), "\n") {
		if len(line) >= 4 && strings.EqualFold(line[:4], "bcc:") {
			return true
		}
	}
	return false
}

// newOutgoingMessageID 生成全局唯一的 Message-ID（含尖括号），域名取发件人邮箱域。
func newOutgoingMessageID(fromEmail string) string {
	domain := "localhost"
	if i := strings.LastIndex(fromEmail, "@"); i >= 0 && i < len(fromEmail)-1 {
		domain = strings.ToLower(strings.TrimSpace(fromEmail[i+1:]))
	}
	buf := make([]byte, 8)
	_, _ = rand.Read(buf)
	return fmt.Sprintf("<aura-%d.%s@%s>", time.Now().UnixNano(), hex.EncodeToString(buf), domain)
}
