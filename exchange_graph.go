package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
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
)

const (
	defaultGraphEndpoint = "https://graph.microsoft.com/v1.0"
	defaultEntraTenant   = "common"
	// 支持收发邮件、回复、已读同步与安全软删除（移入已删除邮件），仍需人工显式确认触发。
	graphMailScopes = "openid profile email offline_access User.Read Mail.ReadWrite Mail.Send"
)

// GraphOAuthTokenResult 表示 OAuth 2.0 授权或刷新返回的令牌。
type GraphOAuthTokenResult struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int64  `json:"expires_in"`
	Scope        string `json:"scope"`
	TokenType    string `json:"token_type"`
}

// GraphProfile 是 Graph 身份资料。
type GraphProfile struct {
	DisplayName string
	Email       string
}

// RemoteMessagePage 表示一页元数据与翻页游标（用于「加载更早邮件」）。
type RemoteMessagePage struct {
	Messages        []MessageSummary
	NextCursor      string
	HasMore         bool
	CountsCommitted bool // 协议已提交同轮权威统计，与本页是否新增摘要无关。
}

// RemoteBodyResult 表示按需拉取的邮件正文、完整收件人/抄送人地址与附件元信息（不含附件字节流）。
type RemoteBodyResult struct {
	BodyType    string // html | text
	BodyHTML    string
	BodyText    string
	To          []EmailAddress
	Cc          []EmailAddress
	Bcc         []EmailAddress
	Attachments []AttachmentMeta
	IsAutomated bool
	// 正文可用，但目录地址解析未完成。
	RecipientLookupFailed bool
	// 以下字段仅 EAS ItemOperations 响应携带，用于写缓存前校验正文确实属于本地这封邮件。
	InternetMessageID string
	Subject           string
	SenderName        string
	SenderEmail       string
	ReceivedAt        int64
	ConversationID    string
}

// GraphClient 封装 Microsoft Graph 只读邮件同步与 OAuth 2.0 PKCE 认证。
// 安全约束：本客户端仅发起 GET 只读请求（OAuth 换取令牌的 POST 除外），永不调用 DELETE / PATCH / 发送接口。
type GraphClient struct {
	httpClient *http.Client
	openURL    func(string) error
	authBase   string // 允许单测覆盖，默认 https://login.microsoftonline.com
}

func newGraphClient(client *http.Client) *GraphClient {
	if client == nil {
		client = defaultExchangeHTTPClient()
	}
	return &GraphClient{
		httpClient: client,
		openURL:    mygo.Shell.OpenExternal,
		authBase:   "https://login.microsoftonline.com",
	}
}

// NormalizeGraphBaseURL 校验并归一化 Graph Endpoint（强制 HTTPS）。
func normalizeGraphBaseURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		trimmed = defaultGraphEndpoint
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" {
		return "", errors.New("Microsoft Graph Endpoint 必须是合法的 HTTPS 地址")
	}
	path := strings.TrimRight(parsed.Path, "/")
	if !strings.HasSuffix(path, "/v1.0") {
		path += "/v1.0"
	}
	parsed.Path = path
	parsed.RawQuery = ""
	parsed.Fragment = ""
	return parsed.String(), nil
}

// LoginWithPKCE 拉起系统默认浏览器完成 Microsoft OAuth 2.0 PKCE 只读登录，并自动监听本机回环回调。
func (c *GraphClient) LoginWithPKCE(ctx context.Context, tenantID, clientID string) (GraphOAuthTokenResult, error) {
	clientID = strings.TrimSpace(clientID)
	if clientID == "" {
		return GraphOAuthTokenResult{}, errors.New("请填写 Microsoft Entra 应用 Client ID（公开客户端，无需 Client Secret）")
	}
	tenantID = strings.TrimSpace(tenantID)
	if tenantID == "" {
		tenantID = defaultEntraTenant
	}

	verifier, challenge, err := generatePKCEPair()
	if err != nil {
		return GraphOAuthTokenResult{}, fmt.Errorf("生成 PKCE 校验码失败：%w", err)
	}
	state, err := randomURLSafeToken(24)
	if err != nil {
		return GraphOAuthTokenResult{}, fmt.Errorf("生成 OAuth state 失败：%w", err)
	}

	// 仅绑定 127.0.0.1 本机回环随机端口，接收浏览器 OAuth 回调
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return GraphOAuthTokenResult{}, fmt.Errorf("启动本机 OAuth 回调监听失败：%w", err)
	}
	defer listener.Close()

	addr := listener.Addr().(*net.TCPAddr)
	redirectURI := fmt.Sprintf("http://localhost:%d/oauth/callback", addr.Port)

	type callbackResult struct {
		code string
		err  error
	}
	ch := make(chan callbackResult, 1)

	mux := http.NewServeMux()
	mux.HandleFunc("/oauth/callback", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if errCode := q.Get("error"); errCode != "" {
			desc := q.Get("error_description")
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprintf(w, `<!doctype html><html><body style="font-family:-apple-system,sans-serif;padding:40px;color:#18181b"><h2>登录未完成</h2><p>%s: %s</p><p>你可以关闭此页面并返回 Aura Mail。</p></body></html>`, htmlEscape(errCode), htmlEscape(desc))
			select {
			case ch <- callbackResult{err: fmt.Errorf("Microsoft 授权失败：%s (%s)", errCode, desc)}:
			default:
			}
			return
		}
		if q.Get("state") != state {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte("Invalid OAuth state"))
			select {
			case ch <- callbackResult{err: errors.New("OAuth state 校验失败，已中止登录")}:
			default:
			}
			return
		}
		code := q.Get("code")
		if code == "" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte("Missing authorization code"))
			select {
			case ch <- callbackResult{err: errors.New("未收到授权码 code")}:
			default:
			}
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<!doctype html><html><body style="font-family:-apple-system,sans-serif;padding:48px;text-align:center;color:#18181b;background:#f5f7fb"><div style="max-width:420px;margin:0 auto;background:#fff;padding:28px;border-radius:18px;box-shadow:0 12px 30px rgba(15,23,42,0.08)"><h2 style="margin:0 0 8px">Aura Mail 授权成功</h2><p style="color:#52525b;font-size:14px;line-height:1.6">凭据将安全保存在 macOS 钥匙串。你可以关闭此标签页并返回 Aura Mail。</p></div></body></html>`))
		select {
		case ch <- callbackResult{code: code}:
		default:
		}
	})

	srv := &http.Server{Handler: mux}
	go func() {
		_ = srv.Serve(listener)
	}()
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()

	authParams := url.Values{
		"client_id":             {clientID},
		"response_type":         {"code"},
		"redirect_uri":          {redirectURI},
		"response_mode":         {"query"},
		"scope":                 {graphMailScopes},
		"state":                 {state},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"prompt":                {"select_account"},
	}
	authURL := fmt.Sprintf("%s/%s/oauth2/v2.0/authorize?%s", strings.TrimRight(c.authBase, "/"), url.PathEscape(tenantID), authParams.Encode())

	if c.openURL != nil {
		if err := c.openURL(authURL); err != nil {
			return GraphOAuthTokenResult{}, fmt.Errorf("打开系统浏览器失败：%w", err)
		}
	}

	waitCtx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()

	var code string
	select {
	case res := <-ch:
		if res.err != nil {
			return GraphOAuthTokenResult{}, res.err
		}
		code = res.code
	case <-waitCtx.Done():
		return GraphOAuthTokenResult{}, errors.New("等待浏览器完成登录超时，请重试")
	}

	return c.exchangeToken(ctx, tenantID, url.Values{
		"client_id":     {clientID},
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {redirectURI},
		"code_verifier": {verifier},
		"scope":         {graphMailScopes},
	})
}

// RefreshAccessToken 使用 Refresh Token 无感续期令牌。
func (c *GraphClient) RefreshAccessToken(ctx context.Context, tenantID, clientID, refreshToken string) (GraphOAuthTokenResult, error) {
	if strings.TrimSpace(refreshToken) == "" {
		return GraphOAuthTokenResult{}, errors.New("Refresh Token 为空，请重新登录")
	}
	if strings.TrimSpace(tenantID) == "" {
		tenantID = defaultEntraTenant
	}
	return c.exchangeToken(ctx, tenantID, url.Values{
		"client_id":     {strings.TrimSpace(clientID)},
		"grant_type":    {"refresh_token"},
		"refresh_token": {strings.TrimSpace(refreshToken)},
		"scope":         {graphMailScopes},
	})
}

func (c *GraphClient) exchangeToken(ctx context.Context, tenantID string, form url.Values) (GraphOAuthTokenResult, error) {
	tokenURL := fmt.Sprintf("%s/%s/oauth2/v2.0/token", strings.TrimRight(c.authBase, "/"), url.PathEscape(tenantID))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return GraphOAuthTokenResult{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return GraphOAuthTokenResult{}, fmt.Errorf("请求 Microsoft 令牌端点失败：%w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 128<<10))
	if err != nil {
		return GraphOAuthTokenResult{}, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var errResp struct {
			Error            string `json:"error"`
			ErrorDescription string `json:"error_description"`
		}
		_ = json.Unmarshal(body, &errResp)
		if errResp.ErrorDescription != "" {
			return GraphOAuthTokenResult{}, fmt.Errorf("Microsoft OAuth 令牌获取失败：%s", errResp.ErrorDescription)
		}
		return GraphOAuthTokenResult{}, fmt.Errorf("Microsoft OAuth 返回 HTTP %d", resp.StatusCode)
	}

	var token GraphOAuthTokenResult
	if err := json.Unmarshal(body, &token); err != nil {
		return GraphOAuthTokenResult{}, fmt.Errorf("解析 OAuth 令牌失败：%w", err)
	}
	if token.AccessToken == "" {
		return GraphOAuthTokenResult{}, errors.New("Microsoft OAuth 未返回有效的 Access Token")
	}
	return token, nil
}

// VerifyProfile 只读获取当前登录用户资料。
func (c *GraphClient) VerifyProfile(ctx context.Context, baseEndpoint, mailbox, accessToken string) (GraphProfile, error) {
	base, err := normalizeGraphBaseURL(baseEndpoint)
	if err != nil {
		return GraphProfile{}, err
	}
	resource := "/me"
	if strings.TrimSpace(mailbox) != "" {
		resource = "/users/" + url.PathEscape(strings.TrimSpace(mailbox))
	}
	endpoint := base + resource + "?$select=displayName,mail,userPrincipalName"

	var raw struct {
		DisplayName       string `json:"displayName"`
		Mail              string `json:"mail"`
		UserPrincipalName string `json:"userPrincipalName"`
	}
	if err := c.getJSON(ctx, endpoint, accessToken, nil, &raw); err != nil {
		return GraphProfile{}, err
	}
	email := strings.TrimSpace(raw.Mail)
	if email == "" {
		email = strings.TrimSpace(raw.UserPrincipalName)
	}
	if email == "" {
		email = strings.TrimSpace(mailbox)
	}
	return GraphProfile{
		DisplayName: strings.TrimSpace(raw.DisplayName),
		Email:       email,
	}, nil
}

// ListFolders L0：递归只读拉取账号邮件文件夹及全部子文件夹（如收件箱下的子收件箱）。
func (c *GraphClient) ListFolders(ctx context.Context, accountID, baseEndpoint, accessToken string) ([]Folder, error) {
	base, err := normalizeGraphBaseURL(baseEndpoint)
	if err != nil {
		return nil, err
	}

	const (
		maxDepth   = 5
		maxFolders = 300
	)

	type graphFolderItem struct {
		ID               string `json:"id"`
		ParentFolderID   string `json:"parentFolderId"`
		DisplayName      string `json:"displayName"`
		UnreadItemCount  *int   `json:"unreadItemCount"`
		TotalItemCount   *int   `json:"totalItemCount"`
		ChildFolderCount int    `json:"childFolderCount"`
	}

	fetchLevel := func(levelURL string) ([]graphFolderItem, error) {
		var items []graphFolderItem
		next := levelURL
		for next != "" && len(items) < maxFolders {
			var raw struct {
				NextLink string            `json:"@odata.nextLink"`
				Value    []graphFolderItem `json:"value"`
			}
			if err := c.getJSON(ctx, next, accessToken, nil, &raw); err != nil {
				return nil, err
			}
			items = append(items, raw.Value...)
			next = raw.NextLink
		}
		return items, nil
	}

	rootURL := base + "/me/mailFolders?$top=100&$select=id,parentFolderId,displayName,unreadItemCount,totalItemCount,childFolderCount"
	topItems, err := fetchLevel(rootURL)
	if err != nil {
		return nil, err
	}

	// 优先通过 Graph well-known 节点确认真实主收件箱 ID，避免仅凭名称包含「收件箱」把自定义目录误判为主收件箱
	wellKnownInboxID := ""
	var wk struct {
		ID string `json:"id"`
	}
	if gErr := c.doJSON(ctx, http.MethodGet, fmt.Sprintf("%s/me/mailFolders/inbox?$select=id", base), accessToken, nil, &wk); gErr == nil {
		wellKnownInboxID = strings.TrimSpace(wk.ID)
	}

	folders := make([]Folder, 0, len(topItems))
	type queueItem struct {
		remoteID string
		depth    int
	}
	var queue []queueItem

	for _, f := range topItems {
		folderType := classifyFolderName(f.DisplayName)
		if wellKnownInboxID != "" {
			if f.ID == wellKnownInboxID {
				folderType = "inbox"
			} else if folderType == "inbox" {
				folderType = "custom"
			}
		}
		folders = append(folders, Folder{
			ID:               folderLocalID(accountID, f.ID),
			AccountID:        accountID,
			RemoteID:         f.ID,
			ParentRemoteID:   f.ParentFolderID,
			DisplayName:      f.DisplayName,
			FolderType:       folderType,
			UnreadCount:      optionalRemoteCount(f.UnreadItemCount),
			TotalCount:       optionalRemoteCount(f.TotalItemCount),
			ChildFolderCount: f.ChildFolderCount,
		})
		if f.ChildFolderCount > 0 {
			queue = append(queue, queueItem{remoteID: f.ID, depth: 1})
		}
	}

	for len(queue) > 0 && len(folders) < maxFolders {
		cur := queue[0]
		queue = queue[1:]
		if cur.depth > maxDepth {
			continue
		}
		childURL := fmt.Sprintf("%s/me/mailFolders/%s/childFolders?$top=100&$select=id,parentFolderId,displayName,unreadItemCount,totalItemCount,childFolderCount", base, url.PathEscape(cur.remoteID))
		children, err := fetchLevel(childURL)
		if err != nil {
			continue
		}
		for _, ch := range children {
			if len(folders) >= maxFolders {
				break
			}
			parentID := ch.ParentFolderID
			if parentID == "" {
				parentID = cur.remoteID
			}
			folders = append(folders, Folder{
				ID:               folderLocalID(accountID, ch.ID),
				AccountID:        accountID,
				RemoteID:         ch.ID,
				ParentRemoteID:   parentID,
				DisplayName:      ch.DisplayName,
				FolderType:       "custom",
				UnreadCount:      optionalRemoteCount(ch.UnreadItemCount),
				TotalCount:       optionalRemoteCount(ch.TotalItemCount),
				ChildFolderCount: ch.ChildFolderCount,
			})
			if ch.ChildFolderCount > 0 && cur.depth < maxDepth {
				queue = append(queue, queueItem{remoteID: ch.ID, depth: cur.depth + 1})
			}
		}
	}

	return normalizeFolderHierarchyTypes(folders), nil
}

func (c *GraphClient) readFolderCounts(ctx context.Context, endpoint, token, folder string) (remoteFolderCounts, error) {
	base, err := normalizeGraphBaseURL(endpoint)
	if err != nil {
		return remoteFolderCounts{}, err
	}
	var raw struct {
		ID     string `json:"id"`
		Unread *int   `json:"unreadItemCount"`
		Total  *int   `json:"totalItemCount"`
	}
	err = c.getJSON(ctx, base+"/me/mailFolders/"+url.PathEscape(folder)+"?$select=id,unreadItemCount,totalItemCount", token, nil, &raw)
	if err != nil {
		return remoteFolderCounts{}, err
	}
	if raw.ID != folder || raw.Unread == nil || raw.Total == nil {
		return remoteFolderCounts{}, errors.New("Graph 文件夹统计响应不完整")
	}
	return remoteFolderCounts{*raw.Unread, *raw.Total}, nil
}

// readFolderUnreadCandidates 只批查需要本地修正的候选，不扫描完整邮件夹。
func (c *GraphClient) readFolderUnreadCandidates(ctx context.Context, endpoint, token, folder string, ids []string) (map[string]folderRemoteUnreadState, error) {
	base, err := normalizeGraphBaseURL(endpoint)
	if err != nil {
		return nil, err
	}
	out := make(map[string]folderRemoteUnreadState, len(ids))
	for start := 0; start < len(ids); start += 20 {
		batch := ids[start:min(start+20, len(ids))]
		requests := make([]map[string]string, 0, len(batch))
		requested := make(map[string]string, len(batch))
		for i, id := range batch {
			key := fmt.Sprint(i + 1)
			requested[key] = id
			requests = append(requests, map[string]string{"id": key, "method": "GET", "url": "/me/messages/" + url.PathEscape(id) + "?$select=id,isRead,parentFolderId"})
		}
		var raw struct {
			Responses []struct {
				ID     string `json:"id"`
				Status int    `json:"status"`
				Body   struct {
					ID     string `json:"id"`
					Parent string `json:"parentFolderId"`
					Read   *bool  `json:"isRead"`
					Error  struct {
						Code string `json:"code"`
					} `json:"error"`
				} `json:"body"`
			} `json:"responses"`
		}
		if err := c.doJSON(ctx, http.MethodPost, base+"/$batch", token, map[string]any{"requests": requests}, &raw); err != nil {
			return nil, err
		}
		if len(raw.Responses) != len(batch) {
			return nil, errors.New("Graph 批量读态响应不完整")
		}
		for _, res := range raw.Responses {
			id, ok := requested[res.ID]
			if !ok {
				return nil, errors.New("Graph 批量读态响应无法对应请求")
			}
			delete(requested, res.ID)
			switch {
			case res.Status == http.StatusNotFound && strings.EqualFold(res.Body.Error.Code, "ErrorItemNotFound"):
				out[id] = folderRemoteAbsent
			case res.Status == http.StatusOK && res.Body.ID == id && res.Body.Parent != "" && res.Body.Read != nil:
				out[id] = remoteUnreadState(folder, res.Body.Parent, *res.Body.Read)
			default:
				return nil, errors.New("Graph 无法核验候选邮件读态")
			}
		}
	}
	return out, nil
}

// FetchFolderMessages L1：按滑动时间窗或游标分页拉取邮件头与 200 字预览摘要（不拉正文和附件）。
func (c *GraphClient) FetchFolderMessages(
	ctx context.Context,
	accountID, folderID, folderRemoteID, baseEndpoint, accessToken string,
	windowDays int,
	cursor string,
	pageSize int,
) (RemoteMessagePage, error) {
	if pageSize <= 0 || pageSize > 100 {
		pageSize = 50
	}
	var endpoint string
	if strings.TrimSpace(cursor) != "" {
		// 校验翻页游标仍是同源 HTTPS 地址
		if !strings.HasPrefix(cursor, "https://") {
			return RemoteMessagePage{}, errors.New("非法的翻页游标地址")
		}
		endpoint = cursor
	} else {
		base, err := normalizeGraphBaseURL(baseEndpoint)
		if err != nil {
			return RemoteMessagePage{}, err
		}
		params := url.Values{
			"$select":  {"id,conversationId,internetMessageId,subject,from,toRecipients,ccRecipients,receivedDateTime,isRead,hasAttachments,bodyPreview,flag,importance,categories"},
			"$orderby": {"receivedDateTime desc"},
			"$top":     {fmt.Sprintf("%d", pageSize)},
		}
		if windowDays > 0 {
			cutoff := time.Now().UTC().AddDate(0, 0, -windowDays).Format(time.RFC3339)
			params.Set("$filter", fmt.Sprintf("receivedDateTime ge %s", cutoff))
		}
		endpoint = fmt.Sprintf("%s/me/mailFolders/%s/messages?%s", base, url.PathEscape(folderRemoteID), params.Encode())
	}

	return c.fetchMessagesFromURL(ctx, accountID, folderID, endpoint, accessToken, nil)
}

// FetchMessageBody L2：按需拉取单封邮件完整正文 + L3 附件元信息（刻意排除 contentBytes，避免预下载大附件）。
func (c *GraphClient) FetchMessageBody(ctx context.Context, baseEndpoint, messageID, remoteID, accessToken string) (RemoteBodyResult, error) {
	base, err := normalizeGraphBaseURL(baseEndpoint)
	if err != nil {
		return RemoteBodyResult{}, err
	}
	msgURL := fmt.Sprintf("%s/me/messages/%s?$select=id,body,hasAttachments,internetMessageHeaders,internetMessageId,subject,from,receivedDateTime,conversationId,toRecipients,ccRecipients,bccRecipients", base, url.PathEscape(remoteID))

	var rawMsg struct {
		ID                string         `json:"id"`
		InternetMessageID string         `json:"internetMessageId"`
		Subject           string         `json:"subject"`
		From              graphRecipient `json:"from"`
		ReceivedDateTime  string         `json:"receivedDateTime"`
		ConversationID    string         `json:"conversationId"`
		Body              struct {
			ContentType string `json:"contentType"`
			Content     string `json:"content"`
		} `json:"body"`
		HasAttachments         bool             `json:"hasAttachments"`
		ToRecipients           []graphRecipient `json:"toRecipients"`
		CcRecipients           []graphRecipient `json:"ccRecipients"`
		BccRecipients          []graphRecipient `json:"bccRecipients"`
		InternetMessageHeaders []struct {
			Name  string `json:"name"`
			Value string `json:"value"`
		} `json:"internetMessageHeaders"`
	}
	if err := c.getJSON(ctx, msgURL, accessToken, nil, &rawMsg); err != nil {
		return RemoteBodyResult{}, err
	}

	headerMap := make(map[string]string, len(rawMsg.InternetMessageHeaders))
	for _, h := range rawMsg.InternetMessageHeaders {
		k := strings.ToLower(strings.TrimSpace(h.Name))
		if k != "" && headerMap[k] == "" {
			headerMap[k] = h.Value
		}
	}

	res := RemoteBodyResult{
		To:                convertGraphRecipients(rawMsg.ToRecipients),
		Cc:                convertGraphRecipients(rawMsg.CcRecipients),
		Bcc:               convertGraphRecipients(rawMsg.BccRecipients),
		Attachments:       []AttachmentMeta{},
		IsAutomated:       detectAutomatedByHeaders(headerMap),
		InternetMessageID: strings.TrimSpace(rawMsg.InternetMessageID),
		Subject:           strings.TrimSpace(rawMsg.Subject),
		SenderName:        strings.TrimSpace(rawMsg.From.EmailAddress.Name),
		SenderEmail:       strings.TrimSpace(rawMsg.From.EmailAddress.Address),
		ReceivedAt:        parseRFC3339Millis(rawMsg.ReceivedDateTime),
		ConversationID:    strings.TrimSpace(rawMsg.ConversationID),
	}
	if strings.EqualFold(rawMsg.Body.ContentType, "html") {
		res.BodyType = "html"
		res.BodyHTML = rawMsg.Body.Content
		res.BodyText = stripHTMLToPlainText(rawMsg.Body.Content)
	} else {
		res.BodyType = "text"
		res.BodyText = rawMsg.Body.Content
	}

	if rawMsg.HasAttachments {
		attURL := fmt.Sprintf("%s/me/messages/%s/attachments?$select=id,name,contentType,size,isInline,contentId,contentLocation", base, url.PathEscape(remoteID))
		var rawAtts struct {
			Value []struct {
				ID              string `json:"id"`
				Name            string `json:"name"`
				ContentType     string `json:"contentType"`
				Size            int64  `json:"size"`
				IsInline        bool   `json:"isInline"`
				ContentID       string `json:"contentId"`
				ContentLocation string `json:"contentLocation"`
			} `json:"value"`
		}
		if err := c.getJSON(ctx, attURL, accessToken, nil, &rawAtts); err == nil {
			for _, a := range rawAtts.Value {
				res.Attachments = append(res.Attachments, AttachmentMeta{
					ID:              attachmentLocalID(messageID, a.ID),
					MessageID:       messageID,
					RemoteID:        a.ID,
					Name:            a.Name,
					ContentType:     a.ContentType,
					SizeBytes:       a.Size,
					IsInline:        a.IsInline,
					ContentID:       a.ContentID,
					ContentLocation: a.ContentLocation,
				})
			}
		}
	}

	return res, nil
}

// DownloadAttachment L3：仅在用户点击预览/下载时按需下载单个附件二进制内容。
func (c *GraphClient) DownloadAttachment(ctx context.Context, baseEndpoint, messageRemoteID, attachmentRemoteID, accessToken string) ([]byte, error) {
	base, err := normalizeGraphBaseURL(baseEndpoint)
	if err != nil {
		return nil, err
	}
	endpoint := fmt.Sprintf("%s/me/messages/%s/attachments/%s", base, url.PathEscape(messageRemoteID), url.PathEscape(attachmentRemoteID))
	var raw struct {
		ContentBytes string `json:"contentBytes"`
	}
	if err := c.getJSON(ctx, endpoint, accessToken, nil, &raw); err != nil {
		return nil, err
	}
	if raw.ContentBytes == "" {
		return nil, errors.New("该附件没有可下载的文件内容（可能为嵌套邮件项）")
	}
	return base64.StdEncoding.DecodeString(raw.ContentBytes)
}

// SearchMessages 利用 Exchange / Microsoft Graph 服务端全量索引搜索超出本地时间窗的历史邮件。
func (c *GraphClient) SearchMessages(ctx context.Context, accountID, defaultFolderID, baseEndpoint, accessToken, query string, limit int) ([]MessageSummary, error) {
	q := strings.TrimSpace(query)
	if q == "" {
		return []MessageSummary{}, nil
	}
	if limit <= 0 || limit > 50 {
		limit = 25
	}
	base, err := normalizeGraphBaseURL(baseEndpoint)
	if err != nil {
		return nil, err
	}
	escaped := strings.ReplaceAll(q, `"`, `\"`)
	params := url.Values{
		"$search": {fmt.Sprintf(`"%s"`, escaped)},
		"$select": {"id,parentFolderId,conversationId,internetMessageId,subject,from,toRecipients,ccRecipients,receivedDateTime,isRead,hasAttachments,bodyPreview"},
		"$top":    {fmt.Sprintf("%d", limit)},
	}
	endpoint := base + "/me/messages?" + params.Encode()
	headers := map[string]string{
		"ConsistencyLevel": "eventual",
	}
	page, err := c.fetchMessagesFromURL(ctx, accountID, defaultFolderID, endpoint, accessToken, headers)
	if err != nil {
		return nil, err
	}
	for i := range page.Messages {
		page.Messages[i].Source = "remote-search"
	}
	return page.Messages, nil
}

type graphRecipient struct {
	EmailAddress struct {
		Name    string `json:"name"`
		Address string `json:"address"`
	} `json:"emailAddress"`
}

func (c *GraphClient) fetchMessagesFromURL(
	ctx context.Context,
	accountID, fallbackFolderID, endpoint, accessToken string,
	extraHeaders map[string]string,
) (RemoteMessagePage, error) {
	var raw struct {
		NextLink string `json:"@odata.nextLink"`
		Value    []struct {
			ID                string           `json:"id"`
			ParentFolderID    string           `json:"parentFolderId"`
			ConversationID    string           `json:"conversationId"`
			InternetMessageID string           `json:"internetMessageId"`
			Subject           string           `json:"subject"`
			BodyPreview       string           `json:"bodyPreview"`
			ReceivedDateTime  string           `json:"receivedDateTime"`
			IsRead            bool             `json:"isRead"`
			HasAttachments    bool             `json:"hasAttachments"`
			Importance        string           `json:"importance"`
			Categories        []string         `json:"categories"`
			From              graphRecipient   `json:"from"`
			ToRecipients      []graphRecipient `json:"toRecipients"`
			CcRecipients      []graphRecipient `json:"ccRecipients"`
			Flag              struct {
				FlagStatus string `json:"flagStatus"`
			} `json:"flag"`
		} `json:"value"`
	}
	if err := c.getJSON(ctx, endpoint, accessToken, extraHeaders, &raw); err != nil {
		return RemoteMessagePage{}, err
	}

	messages := make([]MessageSummary, 0, len(raw.Value))
	for _, item := range raw.Value {
		folderID := fallbackFolderID
		if folderID == "" && item.ParentFolderID != "" {
			folderID = folderLocalID(accountID, item.ParentFolderID)
		}
		receivedMs := parseRFC3339Millis(item.ReceivedDateTime)
		senderName := strings.TrimSpace(item.From.EmailAddress.Name)
		senderEmail := strings.TrimSpace(item.From.EmailAddress.Address)
		if senderName == "" {
			senderName = senderEmail
		}
		if senderName == "" {
			senderName = "未知发件人"
		}
		subject := strings.TrimSpace(item.Subject)
		if subject == "" {
			subject = "（无主题）"
		}
		flagSt := ""
		if strings.EqualFold(item.Flag.FlagStatus, "flagged") {
			flagSt = "flagged"
		} else if strings.EqualFold(item.Flag.FlagStatus, "complete") {
			flagSt = "complete"
		}
		messages = append(messages, MessageSummary{
			ID:                messageLocalID(accountID, item.ID),
			AccountID:         accountID,
			FolderID:          folderID,
			RemoteID:          item.ID,
			ConversationID:    item.ConversationID,
			InternetMessageID: item.InternetMessageID,
			Subject:           subject,
			SenderName:        senderName,
			SenderEmail:       senderEmail,
			To:                convertGraphRecipients(item.ToRecipients),
			Cc:                convertGraphRecipients(item.CcRecipients),
			ReceivedAt:        receivedMs,
			BodyPreview:       strings.TrimSpace(item.BodyPreview),
			IsRead:            item.IsRead,
			HasAttachments:    item.HasAttachments,
			LocalStarred:      flagSt == "flagged",
			FlagStatus:        flagSt,
			Importance:        normalizeImportance(item.Importance),
			Categories:        nonNilStrings(item.Categories),
			Source:            "local",
		})
	}

	return RemoteMessagePage{
		Messages:   messages,
		NextCursor: raw.NextLink,
		HasMore:    raw.NextLink != "",
	}, nil
}

// outgoingFilePayload 保存发信时从本地磁盘读取的附件字节（支持普通附件与 cid 内联图片）。
type outgoingFilePayload struct {
	Name        string
	ContentType string
	Data        []byte
	IsInline    bool
	ContentID   string
}

func buildGraphFileAttachments(files []outgoingFilePayload) []map[string]any {
	list := make([]map[string]any, 0, len(files))
	for _, f := range files {
		ct := f.ContentType
		if ct == "" {
			ct = "application/octet-stream"
		}
		item := map[string]any{
			"@odata.type":  "#microsoft.graph.fileAttachment",
			"name":         f.Name,
			"contentType":  ct,
			"contentBytes": base64.StdEncoding.EncodeToString(f.Data),
		}
		if f.IsInline {
			item["isInline"] = true
		}
		if strings.TrimSpace(f.ContentID) != "" {
			item["contentId"] = strings.TrimSpace(f.ContentID)
		}
		list = append(list, item)
	}
	return list
}

// prependHTMLToDraftBody 将用户撰写的 HTML 回复/转发内容安全拼接到服务器草稿原有引用正文的顶部。
func prependHTMLToDraftBody(userHTML, existingHTML string) string {
	trimmedUser := strings.TrimSpace(userHTML)
	if trimmedUser == "" {
		return existingHTML
	}
	if strings.TrimSpace(existingHTML) == "" {
		return trimmedUser
	}
	lower := strings.ToLower(existingHTML)
	if idx := strings.Index(lower, "<body"); idx >= 0 {
		if closeIdx := strings.Index(lower[idx:], ">"); closeIdx >= 0 {
			insertAt := idx + closeIdx + 1
			return existingHTML[:insertAt] + trimmedUser + "<br/>" + existingHTML[insertAt:]
		}
	}
	return trimmedUser + "<br/>" + existingHTML
}

// SendMessage 通过 Microsoft Graph POST /me/sendMail 发送新邮件（支持 HTML 正文、内联图片、抄送、密送与附件）并保存副本至已发送邮件。
func (c *GraphClient) SendMessage(ctx context.Context, baseEndpoint, accessToken, fromName, fromEmail string, to, cc, bcc []string, subject, body, bodyHTML string, attachments []outgoingFilePayload) error {
	base, err := normalizeGraphBaseURL(baseEndpoint)
	if err != nil {
		return err
	}
	toRecipients := buildGraphRecipients(to)
	if len(toRecipients) == 0 {
		return errors.New("至少需要填写一个有效的收件人邮箱")
	}
	bodyObj := map[string]string{
		"contentType": "Text",
		"content":     body,
	}
	if strings.TrimSpace(bodyHTML) != "" {
		bodyObj = map[string]string{
			"contentType": "HTML",
			"content":     bodyHTML,
		}
	}
	msg := map[string]any{
		"subject":      subject,
		"body":         bodyObj,
		"toRecipients": toRecipients,
	}
	if ccRecipients := buildGraphRecipients(cc); len(ccRecipients) > 0 {
		msg["ccRecipients"] = ccRecipients
	}
	if bccRecipients := buildGraphRecipients(bcc); len(bccRecipients) > 0 {
		msg["bccRecipients"] = bccRecipients
	}
	if len(attachments) > 0 {
		msg["attachments"] = buildGraphFileAttachments(attachments)
	}
	if strings.TrimSpace(fromEmail) != "" && strings.TrimSpace(fromName) != "" {
		msg["from"] = map[string]any{
			"emailAddress": map[string]string{
				"name":    strings.TrimSpace(fromName),
				"address": strings.TrimSpace(fromEmail),
			},
		}
	}
	payload := map[string]any{
		"message":         msg,
		"saveToSentItems": true,
	}
	return c.doJSON(ctx, http.MethodPost, base+"/me/sendMail", accessToken, payload, nil)
}

// ReplyMessage 通过 Microsoft Graph 回复或回复全部邮件（支持 HTML 正文、内联图片、密送与附件，自动保留会话线程）。
func (c *GraphClient) ReplyMessage(ctx context.Context, baseEndpoint, accessToken, remoteID string, replyAll bool, to, cc, bcc []string, body, bodyHTML string, attachments []outgoingFilePayload) error {
	base, err := normalizeGraphBaseURL(baseEndpoint)
	if err != nil {
		return err
	}
	// 当包含渲染后的 HTML 正文或内联图片时，走 createReply/createReplyAll 草稿流以完整保留 HTML 格式与原邮件引用上下文
	if strings.TrimSpace(bodyHTML) != "" {
		createAction := "createReply"
		if replyAll {
			createAction = "createReplyAll"
		}
		createURL := fmt.Sprintf("%s/me/messages/%s/%s", base, url.PathEscape(remoteID), createAction)
		var draft struct {
			ID   string `json:"id"`
			Body struct {
				ContentType string `json:"contentType"`
				Content     string `json:"content"`
			} `json:"body"`
		}
		if err := c.doJSON(ctx, http.MethodPost, createURL, accessToken, map[string]any{}, &draft); err != nil {
			return err
		}
		if draft.ID == "" {
			return errors.New("Graph 未返回回复草稿 ID")
		}
		patchMsg := map[string]any{
			"body": map[string]string{
				"contentType": "HTML",
				"content":     prependHTMLToDraftBody(bodyHTML, draft.Body.Content),
			},
		}
		if toRecipients := buildGraphRecipients(to); len(toRecipients) > 0 {
			patchMsg["toRecipients"] = toRecipients
		}
		if ccRecipients := buildGraphRecipients(cc); len(ccRecipients) > 0 {
			patchMsg["ccRecipients"] = ccRecipients
		}
		if bccRecipients := buildGraphRecipients(bcc); len(bccRecipients) > 0 {
			patchMsg["bccRecipients"] = bccRecipients
		}
		draftURL := fmt.Sprintf("%s/me/messages/%s", base, url.PathEscape(draft.ID))
		if err := c.doJSON(ctx, http.MethodPatch, draftURL, accessToken, patchMsg, nil); err != nil {
			return err
		}
		for _, att := range buildGraphFileAttachments(attachments) {
			if err := c.doJSON(ctx, http.MethodPost, draftURL+"/attachments", accessToken, att, nil); err != nil {
				return err
			}
		}
		return c.doJSON(ctx, http.MethodPost, draftURL+"/send", accessToken, nil, nil)
	}

	action := "reply"
	if replyAll {
		action = "replyAll"
	}
	endpoint := fmt.Sprintf("%s/me/messages/%s/%s", base, url.PathEscape(remoteID), action)
	payload := map[string]any{
		"comment": body,
	}
	msgPatch := map[string]any{}
	if toRecipients := buildGraphRecipients(to); len(toRecipients) > 0 {
		msgPatch["toRecipients"] = toRecipients
	}
	if ccRecipients := buildGraphRecipients(cc); len(ccRecipients) > 0 {
		msgPatch["ccRecipients"] = ccRecipients
	}
	if bccRecipients := buildGraphRecipients(bcc); len(bccRecipients) > 0 {
		msgPatch["bccRecipients"] = bccRecipients
	}
	if len(attachments) > 0 {
		msgPatch["attachments"] = buildGraphFileAttachments(attachments)
	}
	if len(msgPatch) > 0 {
		payload["message"] = msgPatch
	}
	return c.doJSON(ctx, http.MethodPost, endpoint, accessToken, payload, nil)
}

// ForwardMessage 通过 Microsoft Graph 转发邮件（保留原邮件正文与原附件，支持 HTML 转发说明、内联图片、密送与新附件）。
func (c *GraphClient) ForwardMessage(ctx context.Context, baseEndpoint, accessToken, remoteID string, to, cc, bcc []string, body, bodyHTML string, attachments []outgoingFilePayload) error {
	base, err := normalizeGraphBaseURL(baseEndpoint)
	if err != nil {
		return err
	}
	toRecipients := buildGraphRecipients(to)
	if len(toRecipients) == 0 {
		return errors.New("转发邮件至少需要填写一个收件人邮箱")
	}

	// 纯文本且无额外附件时直接一步调用 /forward
	if strings.TrimSpace(bodyHTML) == "" && len(attachments) == 0 {
		endpoint := fmt.Sprintf("%s/me/messages/%s/forward", base, url.PathEscape(remoteID))
		msgPatch := map[string]any{
			"toRecipients": toRecipients,
		}
		if ccRecipients := buildGraphRecipients(cc); len(ccRecipients) > 0 {
			msgPatch["ccRecipients"] = ccRecipients
		}
		if bccRecipients := buildGraphRecipients(bcc); len(bccRecipients) > 0 {
			msgPatch["bccRecipients"] = bccRecipients
		}
		return c.doJSON(ctx, http.MethodPost, endpoint, accessToken, map[string]any{
			"comment": body,
			"message": msgPatch,
		}, nil)
	}

	// 有 HTML 正文或新增附件时：createForward 创建草稿（保留原附件）-> 合并 HTML 正文/收件人 -> 上传新附件 -> send
	createURL := fmt.Sprintf("%s/me/messages/%s/createForward", base, url.PathEscape(remoteID))
	createPayload := map[string]any{}
	if strings.TrimSpace(bodyHTML) == "" && strings.TrimSpace(body) != "" {
		createPayload["comment"] = body
	}
	var draft struct {
		ID   string `json:"id"`
		Body struct {
			ContentType string `json:"contentType"`
			Content     string `json:"content"`
		} `json:"body"`
	}
	if err := c.doJSON(ctx, http.MethodPost, createURL, accessToken, createPayload, &draft); err != nil {
		return err
	}
	if draft.ID == "" {
		return errors.New("Graph 未返回转发草稿 ID")
	}

	patchMsg := map[string]any{
		"toRecipients": toRecipients,
	}
	if strings.TrimSpace(bodyHTML) != "" {
		patchMsg["body"] = map[string]string{
			"contentType": "HTML",
			"content":     prependHTMLToDraftBody(bodyHTML, draft.Body.Content),
		}
	}
	if ccRecipients := buildGraphRecipients(cc); len(ccRecipients) > 0 {
		patchMsg["ccRecipients"] = ccRecipients
	}
	if bccRecipients := buildGraphRecipients(bcc); len(bccRecipients) > 0 {
		patchMsg["bccRecipients"] = bccRecipients
	}
	draftURL := fmt.Sprintf("%s/me/messages/%s", base, url.PathEscape(draft.ID))
	if err := c.doJSON(ctx, http.MethodPatch, draftURL, accessToken, patchMsg, nil); err != nil {
		return err
	}

	for _, att := range buildGraphFileAttachments(attachments) {
		if err := c.doJSON(ctx, http.MethodPost, draftURL+"/attachments", accessToken, att, nil); err != nil {
			return err
		}
	}
	return c.doJSON(ctx, http.MethodPost, draftURL+"/send", accessToken, nil, nil)
}

// SaveDraft 在 Microsoft Graph「草稿」文件夹创建或更新草稿，返回远端草稿 ID（绝不发送）。
func (c *GraphClient) SaveDraft(ctx context.Context, baseEndpoint, accessToken, existingRemoteID string, to, cc, bcc []string, subject, bodyText, bodyHTML string) (string, error) {
	base, err := normalizeGraphBaseURL(baseEndpoint)
	if err != nil {
		return "", err
	}
	bodyObj := map[string]string{
		"contentType": "Text",
		"content":     bodyText,
	}
	if strings.TrimSpace(bodyHTML) != "" {
		bodyObj = map[string]string{
			"contentType": "HTML",
			"content":     bodyHTML,
		}
	}
	payload := map[string]any{
		"subject":       subject,
		"body":          bodyObj,
		"toRecipients":  buildGraphRecipients(to),
		"ccRecipients":  buildGraphRecipients(cc),
		"bccRecipients": buildGraphRecipients(bcc),
	}

	if rid := strings.TrimSpace(existingRemoteID); rid != "" {
		var updated struct {
			ID string `json:"id"`
		}
		endpoint := fmt.Sprintf("%s/me/messages/%s", base, url.PathEscape(rid))
		if err := c.doJSON(ctx, http.MethodPatch, endpoint, accessToken, payload, &updated); err == nil {
			if updated.ID != "" {
				return updated.ID, nil
			}
			return rid, nil
		}
		// 若远端草稿已被网页端删掉或发走，自动回退为新建草稿
	}

	var created struct {
		ID string `json:"id"`
	}
	if err := c.doJSON(ctx, http.MethodPost, base+"/me/messages", accessToken, payload, &created); err != nil {
		return "", err
	}
	if created.ID == "" {
		return "", errors.New("Graph 未返回服务端草稿 ID")
	}
	return created.ID, nil
}

// DeleteDraft 安全软删除服务端草稿（移入已删除邮件，绝不执行不可逆硬删除）。
func (c *GraphClient) DeleteDraft(ctx context.Context, baseEndpoint, accessToken, remoteID string) error {
	if strings.TrimSpace(remoteID) == "" {
		return nil
	}
	return c.MoveToDeletedItems(ctx, baseEndpoint, accessToken, remoteID)
}

func (c *GraphClient) wellKnownFolderID(ctx context.Context, endpoint, token, name string) (string, error) {
	base, err := normalizeGraphBaseURL(endpoint)
	if err != nil {
		return "", err
	}
	var result struct {
		ID string `json:"id"`
	}
	if err := c.doJSON(ctx, http.MethodGet, base+"/me/mailFolders/"+url.PathEscape(name)+"?$select=id", token, nil, &result); err != nil {
		return "", err
	}
	if strings.TrimSpace(result.ID) == "" {
		return "", errors.New("服务器未返回系统邮件夹标识")
	}
	return result.ID, nil
}

// MoveToDeletedItems 安全软删除：将邮件移入服务器「已删除邮件」文件夹，绝不永久销毁。
func (c *GraphClient) MoveToDeletedItems(ctx context.Context, baseEndpoint, accessToken, remoteID string) error {
	base, err := normalizeGraphBaseURL(baseEndpoint)
	if err != nil {
		return err
	}
	endpoint := fmt.Sprintf("%s/me/messages/%s/move", base, url.PathEscape(remoteID))
	return c.doJSON(ctx, http.MethodPost, endpoint, accessToken, map[string]string{
		"destinationId": "deleteditems",
	}, nil)
}

// SetReadStatus 将已读/未读状态同步到服务器。
func (c *GraphClient) SetReadStatus(ctx context.Context, baseEndpoint, accessToken, remoteID string, isRead bool) error {
	base, err := normalizeGraphBaseURL(baseEndpoint)
	if err != nil {
		return err
	}
	endpoint := fmt.Sprintf("%s/me/messages/%s", base, url.PathEscape(remoteID))
	return c.doJSON(ctx, http.MethodPatch, endpoint, accessToken, map[string]bool{
		"isRead": isRead,
	}, nil)
}

// SetFlagStatus 将星标/旗标状态同步到 Microsoft Graph。
func (c *GraphClient) SetFlagStatus(ctx context.Context, baseEndpoint, accessToken, remoteID string, flagged bool) error {
	base, err := normalizeGraphBaseURL(baseEndpoint)
	if err != nil {
		return err
	}
	status := "notFlagged"
	if flagged {
		status = "flagged"
	}
	endpoint := fmt.Sprintf("%s/me/messages/%s", base, url.PathEscape(remoteID))
	return c.doJSON(ctx, http.MethodPatch, endpoint, accessToken, map[string]any{
		"flag": map[string]string{"flagStatus": status},
	}, nil)
}

// UpdateCategories 将邮件分类标签同步到 Microsoft Graph。
func (c *GraphClient) UpdateCategories(ctx context.Context, baseEndpoint, accessToken, remoteID string, categories []string) error {
	base, err := normalizeGraphBaseURL(baseEndpoint)
	if err != nil {
		return err
	}
	endpoint := fmt.Sprintf("%s/me/messages/%s", base, url.PathEscape(remoteID))
	return c.doJSON(ctx, http.MethodPatch, endpoint, accessToken, map[string]any{
		"categories": nonNilStrings(categories),
	}, nil)
}

// SearchPeople 尝试通过 Microsoft Graph /me/people 检索联系人（若缺少 People.Read 权限则静默降级）。
func (c *GraphClient) SearchPeople(ctx context.Context, baseEndpoint, accessToken, query string) ([]ContactSuggestion, error) {
	q := strings.TrimSpace(query)
	if len([]rune(q)) < 2 {
		return []ContactSuggestion{}, nil
	}
	base, err := normalizeGraphBaseURL(baseEndpoint)
	if err != nil {
		return nil, err
	}
	escaped := strings.ReplaceAll(q, `"`, `\"`)
	params := url.Values{
		"$search": {fmt.Sprintf(`"%s"`, escaped)},
		"$top":    {"10"},
		"$select": {"displayName,scoredEmailAddresses"},
	}
	var raw struct {
		Value []struct {
			DisplayName          string `json:"displayName"`
			ScoredEmailAddresses []struct {
				Address string `json:"address"`
			} `json:"scoredEmailAddresses"`
		} `json:"value"`
	}
	if err := c.getJSON(ctx, base+"/me/people?"+params.Encode(), accessToken, nil, &raw); err != nil {
		return nil, err
	}
	res := make([]ContactSuggestion, 0, len(raw.Value))
	for _, p := range raw.Value {
		if len(p.ScoredEmailAddresses) == 0 {
			continue
		}
		email := strings.TrimSpace(p.ScoredEmailAddresses[0].Address)
		if email == "" || !strings.Contains(email, "@") {
			continue
		}
		name := strings.TrimSpace(p.DisplayName)
		if name == "" {
			name = email
		}
		res = append(res, ContactSuggestion{
			Name:   name,
			Email:  email,
			Source: "directory",
		})
	}
	return res, nil
}

// GetUserPhoto 通过 Microsoft Graph 拉取指定用户头像（404 表示无头像，静默返回空）。
func (c *GraphClient) GetUserPhoto(ctx context.Context, baseEndpoint, accessToken, email string) (string, bool, error) {
	target := strings.TrimSpace(email)
	if target == "" || !strings.Contains(target, "@") {
		return "", false, nil
	}
	base, err := normalizeGraphBaseURL(baseEndpoint)
	if err != nil {
		return "", false, err
	}
	endpoint := fmt.Sprintf("%s/users/%s/photo/$value", base, url.PathEscape(target))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", false, err
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(accessToken))
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusForbidden {
		return "", false, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", false, nil
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	if err != nil {
		return "", false, nil
	}
	dataURL := encodeAvatarDataURL(raw)
	if dataURL == "" {
		return "", false, nil
	}
	return dataURL, true, nil
}

// CreateFolder 在根目录或指定父目录下创建文件夹。
func (c *GraphClient) CreateFolder(ctx context.Context, baseEndpoint, accessToken, accountID, parentRemoteID, displayName string) (Folder, error) {
	displayName = strings.TrimSpace(displayName)
	if displayName == "" {
		return Folder{}, errors.New("文件夹名称不能为空")
	}
	base, err := normalizeGraphBaseURL(baseEndpoint)
	if err != nil {
		return Folder{}, err
	}
	endpoint := base + "/me/mailFolders"
	if strings.TrimSpace(parentRemoteID) != "" {
		endpoint = fmt.Sprintf("%s/me/mailFolders/%s/childFolders", base, url.PathEscape(strings.TrimSpace(parentRemoteID)))
	}
	var out struct {
		ID             string `json:"id"`
		ParentFolderID string `json:"parentFolderId"`
		DisplayName    string `json:"displayName"`
	}
	if err := c.doJSON(ctx, http.MethodPost, endpoint, accessToken, map[string]string{
		"displayName": displayName,
	}, &out); err != nil {
		return Folder{}, err
	}
	parentID := out.ParentFolderID
	if parentID == "" {
		parentID = strings.TrimSpace(parentRemoteID)
	}
	return Folder{
		ID:             folderLocalID(accountID, out.ID),
		AccountID:      accountID,
		RemoteID:       out.ID,
		ParentRemoteID: parentID,
		DisplayName:    out.DisplayName,
		FolderType:     "custom",
	}, nil
}

// RenameFolder 重命名文件夹。
func (c *GraphClient) RenameFolder(ctx context.Context, baseEndpoint, accessToken, folderRemoteID, newName string) error {
	newName = strings.TrimSpace(newName)
	if newName == "" {
		return errors.New("新文件夹名称不能为空")
	}
	base, err := normalizeGraphBaseURL(baseEndpoint)
	if err != nil {
		return err
	}
	endpoint := fmt.Sprintf("%s/me/mailFolders/%s", base, url.PathEscape(folderRemoteID))
	return c.doJSON(ctx, http.MethodPatch, endpoint, accessToken, map[string]string{
		"displayName": newName,
	}, nil)
}

// DeleteFolder 删除自定义文件夹。
func (c *GraphClient) DeleteFolder(ctx context.Context, baseEndpoint, accessToken, folderRemoteID string) error {
	base, err := normalizeGraphBaseURL(baseEndpoint)
	if err != nil {
		return err
	}
	endpoint := fmt.Sprintf("%s/me/mailFolders/%s", base, url.PathEscape(folderRemoteID))
	return c.doJSON(ctx, http.MethodDelete, endpoint, accessToken, nil, nil)
}

// MoveMessage 将邮件移至指定目标文件夹，返回移动后的新远端 ID。
func (c *GraphClient) MoveMessage(ctx context.Context, baseEndpoint, accessToken, remoteID, targetFolderRemoteID string) (string, error) {
	base, err := normalizeGraphBaseURL(baseEndpoint)
	if err != nil {
		return "", err
	}
	endpoint := fmt.Sprintf("%s/me/messages/%s/move", base, url.PathEscape(remoteID))
	var out struct {
		ID string `json:"id"`
	}
	if err := c.doJSON(ctx, http.MethodPost, endpoint, accessToken, map[string]string{
		"destinationId": targetFolderRemoteID,
	}, &out); err != nil {
		return "", err
	}
	if strings.TrimSpace(out.ID) == "" {
		return "", errors.New("Graph 未返回目标邮件标识，请同步核对")
	}
	return out.ID, nil
}

func (c *GraphClient) doJSON(ctx context.Context, method, endpoint, accessToken string, payload any, out any) error {
	if strings.TrimSpace(accessToken) == "" {
		return errors.New("Access Token 为空，请先完成登录")
	}
	var bodyReader io.Reader
	if payload != nil {
		encoded, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		bodyReader = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bodyReader)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(accessToken))
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("请求 Microsoft Graph 失败：%w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return fmt.Errorf("读取 Microsoft Graph 响应失败：%w", err)
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return fmt.Errorf("Microsoft Graph 权限不足或令牌失效（HTTP %d），请确认已授予 Mail.ReadWrite 与 Mail.Send 权限", resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var errBody struct {
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		_ = json.Unmarshal(body, &errBody)
		if errBody.Error.Message != "" {
			return fmt.Errorf("Microsoft Graph 返回 HTTP %d (%s): %s", resp.StatusCode, errBody.Error.Code, errBody.Error.Message)
		}
		return fmt.Errorf("Microsoft Graph 返回 HTTP %d", resp.StatusCode)
	}
	if out != nil && len(body) > 0 {
		if err := json.Unmarshal(body, out); err != nil {
			return fmt.Errorf("解析 Microsoft Graph JSON 失败：%w", err)
		}
	}
	return nil
}

func buildGraphRecipients(addresses []string) []map[string]any {
	list := make([]map[string]any, 0, len(addresses))
	for _, raw := range addresses {
		addr := strings.TrimSpace(raw)
		if addr == "" {
			continue
		}
		list = append(list, map[string]any{
			"emailAddress": map[string]string{"address": addr},
		})
	}
	return list
}

func (c *GraphClient) getJSON(ctx context.Context, endpoint, accessToken string, extraHeaders map[string]string, out any) error {
	if strings.TrimSpace(accessToken) == "" {
		return errors.New("Access Token 为空，请先完成登录")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(accessToken))
	for k, v := range extraHeaders {
		req.Header.Set(k, v)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("请求 Microsoft Graph 失败：%w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 20<<20))
	if err != nil {
		return fmt.Errorf("读取 Microsoft Graph 响应失败：%w", err)
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return errors.New("Microsoft Graph 鉴权失效（HTTP 401），Token 已过期或缺少 Mail.Read 权限")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var errBody struct {
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		_ = json.Unmarshal(body, &errBody)
		if errBody.Error.Message != "" {
			return fmt.Errorf("Microsoft Graph 返回 HTTP %d (%s): %s", resp.StatusCode, errBody.Error.Code, errBody.Error.Message)
		}
		return fmt.Errorf("Microsoft Graph 返回 HTTP %d", resp.StatusCode)
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("解析 Microsoft Graph JSON 失败：%w", err)
	}
	return nil
}

func convertGraphRecipients(list []graphRecipient) []EmailAddress {
	res := make([]EmailAddress, 0, len(list))
	for _, r := range list {
		addr := strings.TrimSpace(r.EmailAddress.Address)
		name := strings.TrimSpace(r.EmailAddress.Name)
		if addr == "" && name == "" {
			continue
		}
		if name == "" {
			name = addr
		}
		res = append(res, EmailAddress{Name: name, Email: addr})
	}
	return res
}

func generatePKCEPair() (verifier, challenge string, err error) {
	verifier, err = randomURLSafeToken(48)
	if err != nil {
		return "", "", err
	}
	sum := sha256.Sum256([]byte(verifier))
	challenge = base64.RawURLEncoding.EncodeToString(sum[:])
	return verifier, challenge, nil
}

func randomURLSafeToken(byteLen int) (string, error) {
	buf := make([]byte, byteLen)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func parseRFC3339Millis(raw string) int64 {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t.UnixMilli()
	}
	if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return t.UnixMilli()
	}
	return 0
}

func htmlEscape(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;").Replace(s)
}

func classifyFolderName(name string) string {
	n := strings.ToLower(strings.TrimSpace(name))
	switch {
	case n == "inbox" || strings.Contains(n, "收件箱"):
		return "inbox"
	case n == "sent items" || n == "sentitems" || strings.Contains(n, "已发送"):
		return "sent"
	case n == "drafts" || strings.Contains(n, "草稿"):
		return "drafts"
	case n == "archive" || strings.Contains(n, "归档"):
		return "archive"
	case n == "junk email" || n == "junk" || strings.Contains(n, "垃圾邮件"):
		return "junk"
	case n == "deleted items" || n == "deleteditems" || strings.Contains(n, "已删除"):
		return "deleted"
	default:
		return "custom"
	}
}

func folderLocalID(accountID, remoteID string) string {
	sum := sha256.Sum256([]byte(accountID + ":folder:" + remoteID))
	return "fld_" + base64.RawURLEncoding.EncodeToString(sum[:12])
}

func messageLocalID(accountID, remoteID string) string {
	sum := sha256.Sum256([]byte(accountID + ":msg:" + remoteID))
	return "msg_" + base64.RawURLEncoding.EncodeToString(sum[:14])
}

func attachmentLocalID(messageID, remoteID string) string {
	sum := sha256.Sum256([]byte(messageID + ":att:" + remoteID))
	return "att_" + base64.RawURLEncoding.EncodeToString(sum[:12])
}

// stripHTMLToPlainText 将 HTML 正文轻量转换为用于本地搜索和纯文本预览的文本。
func stripHTMLToPlainText(raw string) string {
	var b strings.Builder
	inTag := false
	inStyleOrScript := false
	lower := strings.ToLower(raw)
	for i := 0; i < len(raw); i++ {
		if !inTag && raw[i] == '<' {
			inTag = true
			if strings.HasPrefix(lower[i:], "<style") || strings.HasPrefix(lower[i:], "<script") {
				inStyleOrScript = true
			} else if strings.HasPrefix(lower[i:], "</style") || strings.HasPrefix(lower[i:], "</script") {
				inStyleOrScript = false
			} else if strings.HasPrefix(lower[i:], "<br") || strings.HasPrefix(lower[i:], "</p") || strings.HasPrefix(lower[i:], "</div") || strings.HasPrefix(lower[i:], "</tr") {
				b.WriteByte('\n')
			}
			continue
		}
		if inTag {
			if raw[i] == '>' {
				inTag = false
			}
			continue
		}
		if !inStyleOrScript {
			b.WriteByte(raw[i])
		}
	}
	text := strings.NewReplacer(
		"&nbsp;", " ",
		"&amp;", "&",
		"&lt;", "<",
		"&gt;", ">",
		"&quot;", `"`,
		"&#39;", "'",
	).Replace(b.String())
	lines := strings.Split(text, "\n")
	cleaned := make([]string, 0, len(lines))
	for _, line := range lines {
		t := strings.TrimSpace(line)
		if t != "" {
			cleaned = append(cleaned, t)
		}
	}
	return strings.Join(cleaned, "\n")
}

// normalizeComparableText 把正文/摘要归一化为可比较的小写单空格文本，用于跨 HTML/纯文本的归属校验。
func normalizeComparableText(raw string) string {
	plain := strings.ToLower(stripHTMLToPlainText(raw))
	return strings.Join(strings.Fields(plain), " ")
}

// textContainsBodyPreview 判断正文是否包含本地 L1 摘要预览，作为 EAS 响应缺省身份字段时的兜底归属证据。
func textContainsBodyPreview(bodyText, bodyHTML, preview string) bool {
	p := normalizeComparableText(strings.TrimRight(strings.TrimSpace(preview), ".。…"))
	if len([]rune(p)) < 8 {
		return false
	}
	body := normalizeComparableText(bodyText)
	if body == "" {
		body = normalizeComparableText(bodyHTML)
	}
	return body != "" && strings.Contains(body, p)
}
