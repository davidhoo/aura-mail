package main

import (
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/egoist/mygo"
	"github.com/emersion/go-sasl"
)

const (
	gmailIMAPServer     = "imap.gmail.com:993"
	gmailSMTPServer     = "smtp.gmail.com:465"
	microsoftIMAPServer = "outlook.office365.com:993"
	microsoftSMTPServer = "smtp.office365.com:587"
	gmailOAuthTenant    = "google"
)

type imapOAuthEndpoints struct {
	Authorize string
	Token     string
	Scope     string
	Google    bool
}

type imapOAuthToken struct {
	AccessToken  string
	RefreshToken string
	ExpiresIn    int
	Email        string
	Name         string
}

type xoauth2Client struct {
	username string
	token    string
	sawError bool
}

func newXOAuth2Client(username, token string) sasl.Client {
	return &xoauth2Client{username: username, token: token}
}

func xoauth2InitialResponse(username, token string) []byte {
	return []byte("user=" + username + "\x01auth=Bearer " + token + "\x01\x01")
}

func (c *xoauth2Client) Start() (string, []byte, error) {
	return "XOAUTH2", xoauth2InitialResponse(c.username, c.token), nil
}

func (c *xoauth2Client) Next(challenge []byte) ([]byte, error) {
	if c.sawError {
		return nil, fmt.Errorf("XOAUTH2 失败：%s", strings.TrimSpace(string(challenge)))
	}
	c.sawError = true
	// 服务器若返回错误 JSON，空响应会让它给出最终的 NO，便于上层展示原因
	return []byte{}, nil
}

func imapOAuthEndpointsFor(provider, tenant string) (imapOAuthEndpoints, string, string, error) {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "gmail":
		return imapOAuthEndpoints{
			Authorize: "https://accounts.google.com/o/oauth2/v2/auth",
			Token:     "https://oauth2.googleapis.com/token",
			Scope:     "openid email profile https://mail.google.com/",
			Google:    true,
		}, gmailIMAPServer, gmailSMTPServer, nil
	case "microsoft", "outlook":
		tenant = strings.TrimSpace(tenant)
		if tenant == "" {
			tenant = "common"
		}
		base := "https://login.microsoftonline.com/" + url.PathEscape(tenant) + "/oauth2/v2.0"
		return imapOAuthEndpoints{
			Authorize: base + "/authorize",
			Token:     base + "/token",
			Scope:     "offline_access openid email https://outlook.office.com/IMAP.AccessAsUser.All https://outlook.office.com/SMTP.Send",
		}, microsoftIMAPServer, microsoftSMTPServer, nil
	default:
		return imapOAuthEndpoints{}, "", "", errors.New("网页授权目前支持 Gmail 与 Outlook / Microsoft 365")
	}
}

func performIMAPOAuth(ctx context.Context, clientID, clientSecret string, endpoints imapOAuthEndpoints, openURL func(string) error, httpClient *http.Client) (imapOAuthToken, error) {
	clientID = strings.TrimSpace(clientID)
	if clientID == "" {
		return imapOAuthToken{}, errors.New("请填写 OAuth 客户端 ID（公开客户端，无需 Client Secret）")
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	verifier, challenge, err := generatePKCEPair()
	if err != nil {
		return imapOAuthToken{}, fmt.Errorf("生成 PKCE 校验码失败：%w", err)
	}
	state, err := randomURLSafeToken(24)
	if err != nil {
		return imapOAuthToken{}, fmt.Errorf("生成 OAuth state 失败：%w", err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return imapOAuthToken{}, fmt.Errorf("启动本机 OAuth 回调监听失败：%w", err)
	}
	defer listener.Close()
	addr := listener.Addr().(*net.TCPAddr)
	// 监听回环地址，回调 URL 用 localhost，便于在 Google / Microsoft 的桌面应用里登记
	redirectURI := fmt.Sprintf("http://localhost:%d/oauth/callback", addr.Port)

	type callbackResult struct {
		code string
		err  error
	}
	ch := make(chan callbackResult, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("/oauth/callback", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		q := r.URL.Query()
		writeErrPage := func(status int, msg string) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(status)
			_, _ = fmt.Fprintf(w, `<!doctype html><html><body style="font-family:-apple-system,sans-serif;padding:40px"><h2>登录未完成</h2><p>%s</p></body></html>`, htmlEscape(msg))
		}
		fail := func(status int, msg string) {
			writeErrPage(status, msg)
			select {
			case ch <- callbackResult{err: errors.New(msg)}:
			default:
			}
		}
		// 非法或过期 state 仅拒绝当前请求，绝不中止正在等待合法回调的登录流程（防本机探测 DoS）
		gotState := q.Get("state")
		if subtle.ConstantTimeCompare([]byte(gotState), []byte(state)) != 1 {
			writeErrPage(http.StatusBadRequest, "OAuth state 校验失败，请返回授权页面继续登录")
			return
		}
		if errCode := q.Get("error"); errCode != "" {
			fail(http.StatusBadRequest, "授权失败："+errCode)
			return
		}
		code := q.Get("code")
		if code == "" {
			fail(http.StatusBadRequest, "未收到授权码")
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<!doctype html><html><body style="font-family:-apple-system,sans-serif;padding:48px;text-align:center"><h2>Aura Mail 授权成功</h2><p>你可以关闭此页面并返回 Aura Mail。</p></body></html>`))
		select {
		case ch <- callbackResult{code: code}:
		default:
		}
	})
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(listener) }()
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()

	params := url.Values{
		"client_id":             {clientID},
		"response_type":         {"code"},
		"redirect_uri":          {redirectURI},
		"scope":                 {endpoints.Scope},
		"state":                 {state},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
	}
	if endpoints.Google {
		params.Set("access_type", "offline")
		params.Set("prompt", "consent")
	} else {
		params.Set("prompt", "select_account")
		params.Set("response_mode", "query")
	}
	authURL := endpoints.Authorize + "?" + params.Encode()
	if openURL != nil {
		if err := openURL(authURL); err != nil {
			return imapOAuthToken{}, fmt.Errorf("打开系统浏览器失败：%w", err)
		}
	}
	waitCtx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	var code string
	select {
	case res := <-ch:
		if res.err != nil {
			return imapOAuthToken{}, res.err
		}
		code = res.code
	case <-waitCtx.Done():
		if ctx.Err() != nil {
			return imapOAuthToken{}, ctx.Err()
		}
		return imapOAuthToken{}, errors.New("等待浏览器完成登录超时，请重试")
	}
	form := url.Values{
		"client_id":     {clientID},
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {redirectURI},
		"code_verifier": {verifier},
	}
	if secret := strings.TrimSpace(clientSecret); secret != "" {
		form.Set("client_secret", secret)
	}
	return exchangeIMAPOAuthCode(waitCtx, httpClient, endpoints, form)
}

func refreshIMAPOAuthToken(ctx context.Context, tenant, clientID, clientSecret, refreshToken string) (access, refresh string, expiresIn int, err error) {
	provider := "microsoft"
	if tenant == gmailOAuthTenant {
		provider = "gmail"
	}
	endpoints, _, _, err := imapOAuthEndpointsFor(provider, tenant)
	if err != nil {
		return "", "", 0, err
	}
	form := url.Values{
		"client_id":     {strings.TrimSpace(clientID)},
		"grant_type":    {"refresh_token"},
		"refresh_token": {strings.TrimSpace(refreshToken)},
	}
	if secret := strings.TrimSpace(clientSecret); secret != "" {
		form.Set("client_secret", secret)
	}
	tok, err := exchangeIMAPOAuthCode(ctx, &http.Client{Timeout: 30 * time.Second}, endpoints, form)
	if err != nil {
		return "", "", 0, err
	}
	return tok.AccessToken, tok.RefreshToken, tok.ExpiresIn, nil
}

func exchangeIMAPOAuthCode(ctx context.Context, httpClient *http.Client, endpoints imapOAuthEndpoints, form url.Values) (imapOAuthToken, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoints.Token, strings.NewReader(form.Encode()))
	if err != nil {
		return imapOAuthToken{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := httpClient.Do(req)
	if err != nil {
		return imapOAuthToken{}, fmt.Errorf("请求令牌端点失败：%w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 128<<10))
	if err != nil {
		return imapOAuthToken{}, err
	}
	var parsed struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int    `json:"expires_in"`
		IDToken      string `json:"id_token"`
		Error        string `json:"error"`
		Description  string `json:"error_description"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return imapOAuthToken{}, fmt.Errorf("令牌响应无法解析（HTTP %d）", resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || parsed.AccessToken == "" {
		msg := strings.TrimSpace(parsed.Description)
		if msg == "" {
			msg = strings.TrimSpace(parsed.Error)
		}
		if msg == "" {
			msg = fmt.Sprintf("HTTP %d", resp.StatusCode)
		}
		return imapOAuthToken{}, fmt.Errorf("获取访问令牌失败：%s", msg)
	}
	email, name := identityFromIDToken(parsed.IDToken, form.Get("client_id"))
	if parsed.ExpiresIn <= 0 {
		parsed.ExpiresIn = 3600
	}
	return imapOAuthToken{
		AccessToken:  parsed.AccessToken,
		RefreshToken: parsed.RefreshToken,
		ExpiresIn:    parsed.ExpiresIn,
		Email:        email,
		Name:         name,
	}, nil
}

func identityFromIDToken(raw, expectedClientID string) (email, name string) {
	parts := strings.Split(raw, ".")
	if len(parts) < 2 {
		return "", ""
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", ""
	}
	var claims struct {
		Aud               string `json:"aud"`
		Email             string `json:"email"`
		PreferredUsername string `json:"preferred_username"`
		Name              string `json:"name"`
	}
	if json.Unmarshal(payload, &claims) != nil {
		return "", ""
	}
	if expectedClientID != "" && claims.Aud != "" && claims.Aud != expectedClientID {
		return "", ""
	}
	email = strings.TrimSpace(claims.Email)
	if email == "" {
		email = strings.TrimSpace(claims.PreferredUsername)
	}
	return email, strings.TrimSpace(claims.Name)
}

func isAllowedOAuthMailHost(providerGoogle bool, endpoint, kind string) error {
	host, _, _, err := parseMailServerEndpoint(endpoint, kind)
	if err != nil {
		return err
	}
	h := strings.ToLower(strings.TrimSpace(host))
	if providerGoogle {
		if h == "imap.gmail.com" || h == "smtp.gmail.com" ||
			strings.HasSuffix(h, ".gmail.com") || strings.HasSuffix(h, ".googlemail.com") {
			return nil
		}
		return fmt.Errorf("安全保护：Gmail 网页授权仅允许连接 Google 官方邮件服务器，已拒绝 %s", host)
	}
	if h == "outlook.office365.com" || h == "smtp.office365.com" || h == "smtp-mail.outlook.com" ||
		strings.HasSuffix(h, ".office365.com") || strings.HasSuffix(h, ".outlook.com") {
		return nil
	}
	return fmt.Errorf("安全保护：Outlook 网页授权仅允许连接 Microsoft 官方邮件服务器，已拒绝 %s", host)
}

// LoginIMAPOAuth 用浏览器完成 Gmail 或 Outlook 的 IMAP / SMTP 授权，两端都验证通过才创建账号。
func (s *MailService) LoginIMAPOAuth(ctx context.Context, input IMAPOAuthLoginInput) (Account, error) {
	store, err := s.ensureStore()
	if err != nil {
		return Account{}, err
	}
	endpoints, imapDefault, smtpDefault, err := imapOAuthEndpointsFor(input.Provider, input.TenantID)
	if err != nil {
		return Account{}, err
	}
	clientSecret := strings.TrimSpace(input.ClientSecret)
	if endpoints.Google && clientSecret == "" {
		return Account{}, errors.New("Gmail 需要填写 OAuth 客户端密钥。在 Google Cloud 凭据页，它和客户端 ID 显示在一起")
	}
	tok, err := performIMAPOAuth(ctx, input.ClientID, clientSecret, endpoints, mygo.Shell.OpenExternal, &http.Client{Timeout: 30 * time.Second})
	if err != nil {
		return Account{}, err
	}
	email := strings.TrimSpace(tok.Email)
	if email == "" {
		email = strings.TrimSpace(input.Email)
	}
	if !strings.Contains(email, "@") {
		return Account{}, errors.New("授权结果里没有邮箱地址，请在表单中填写邮箱后再试")
	}
	imapServer := strings.TrimSpace(input.IMAPServer)
	if imapServer == "" {
		imapServer = imapDefault
	}
	smtpServer := strings.TrimSpace(input.SMTPServer)
	if smtpServer == "" {
		smtpServer = smtpDefault
	}
	imapEndpoint, err := normalizeMailServerEndpoint(imapServer, "imap")
	if err != nil {
		return Account{}, err
	}
	if err := isAllowedOAuthMailHost(endpoints.Google, imapEndpoint, "imap"); err != nil {
		return Account{}, err
	}
	smtpEndpoint, err := normalizeMailServerEndpoint(smtpServer, "smtp")
	if err != nil {
		return Account{}, err
	}
	if err := isAllowedOAuthMailHost(endpoints.Google, smtpEndpoint, "smtp"); err != nil {
		return Account{}, err
	}
	accID := fmt.Sprintf("acc-imap-%d", time.Now().UnixMilli())
	auth := IMAPAuth{AccountID: accID, Endpoint: imapEndpoint, Username: email, AccessToken: tok.AccessToken}
	if _, err := s.getIMAPClient().ListFolders(ctx, auth); err != nil {
		s.getIMAPClient().DropSession(accID)
		return Account{}, err
	}
	if err := s.getSMTPClient().Verify(ctx, SMTPAuth{Endpoint: smtpEndpoint, Username: email, AccessToken: tok.AccessToken}); err != nil {
		s.getIMAPClient().DropSession(accID)
		return Account{}, err
	}
	tenant := strings.TrimSpace(input.TenantID)
	if endpoints.Google {
		tenant = gmailOAuthTenant
	} else if tenant == "" {
		tenant = "common"
	}
	if err := s.creds.SaveAccountSecret(accID, AccountSecret{
		AuthMode:     "oauth",
		AccessToken:  tok.AccessToken,
		RefreshToken: tok.RefreshToken,
		ExpiresAt:    time.Now().Add(time.Duration(tok.ExpiresIn) * time.Second).UnixMilli(),
		ClientID:     strings.TrimSpace(input.ClientID),
		ClientSecret: clientSecret,
		TenantID:     tenant,
		Username:     email,
	}); err != nil {
		s.getIMAPClient().DropSession(accID)
		return Account{}, err
	}
	label := strings.TrimSpace(input.Label)
	if label == "" {
		label = email
	}
	displayName := strings.TrimSpace(input.DisplayName)
	if displayName == "" {
		displayName = strings.TrimSpace(tok.Name)
	}
	if displayName == "" {
		displayName = label
	}
	windowDays := input.SyncWindowDays
	if windowDays <= 0 {
		windowDays = defaultSyncWindowDays
	}
	maxCacheMB := input.MaxBodyCacheMB
	if maxCacheMB <= 0 {
		maxCacheMB = defaultMaxBodyCacheMB
	}
	acc := Account{
		ID:             accID,
		Label:          label,
		Email:          email,
		DisplayName:    displayName,
		Provider:       ProviderIMAP,
		Endpoint:       imapEndpoint,
		SMTPEndpoint:   smtpEndpoint,
		TenantID:       tenant,
		ClientID:       strings.TrimSpace(input.ClientID),
		AuthMode:       "oauth",
		Username:       email,
		ColorDot:       "bg-amber-500",
		SyncWindowDays: windowDays,
		MaxBodyCacheMB: maxCacheMB,
		SyncStatus:     "idle",
		CreatedAt:      time.Now().UnixMilli(),
	}
	if err := store.UpsertAccount(acc); err != nil {
		_ = s.creds.DeleteAccountSecret(accID)
		s.getIMAPClient().DropSession(accID)
		return Account{}, err
	}
	_, _ = s.SyncAccount(ctx, accID)
	return store.GetAccount(accID)
}
