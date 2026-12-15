package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// ExchangeConnectionConfig 是一次性连接测试配置。
// AccessToken 只在内存中传输，不写入 WorkspaceStore。
type ExchangeConnectionConfig struct {
	Endpoint    string `json:"endpoint"`
	Mailbox     string `json:"mailbox"`
	AccessToken string `json:"accessToken"`
}

// ExchangeConnectionResult 是 Exchange Graph 连接测试的最小结果。
type ExchangeConnectionResult struct {
	Provider    string `json:"provider"`
	Server      string `json:"server"`
	Mailbox     string `json:"mailbox"`
	DisplayName string `json:"displayName"`
	Message     string `json:"message"`
}

// ExchangeService 负责 Microsoft Graph 的只读连接测试。
// 后续阶段会在同一服务上增加增量收件箱同步与草稿写入。
type ExchangeService struct {
	client *http.Client
}

// TestConnection 使用 Bearer Token 调用 Graph /me 或 /users/{mailbox}。
// 它只读取身份资料，不发送邮件、不写入草稿，也不保存 token。
func (s *ExchangeService) TestConnection(ctx context.Context, config ExchangeConnectionConfig) (ExchangeConnectionResult, error) {
	if strings.TrimSpace(config.AccessToken) == "" {
		return ExchangeConnectionResult{}, errors.New("Exchange Access Token 不能为空")
	}
	endpoint, err := graphProfileURL(config.Endpoint, config.Mailbox)
	if err != nil {
		return ExchangeConnectionResult{}, err
	}

	client := s.client
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return ExchangeConnectionResult{}, fmt.Errorf("创建 Exchange 请求失败：%w", err)
	}
	request.Header.Set("Accept", "application/json")
	request.Header.Set("Authorization", "Bearer "+strings.TrimSpace(config.AccessToken))

	response, err := client.Do(request)
	if err != nil {
		return ExchangeConnectionResult{}, fmt.Errorf("连接 Exchange 失败：%w", err)
	}
	defer response.Body.Close()

	body, err := io.ReadAll(io.LimitReader(response.Body, 64<<10))
	if err != nil {
		return ExchangeConnectionResult{}, fmt.Errorf("读取 Exchange 响应失败：%w", err)
	}
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		return ExchangeConnectionResult{}, fmt.Errorf("Exchange 返回 HTTP %d，请检查租户权限与 token", response.StatusCode)
	}

	var profile struct {
		DisplayName       string `json:"displayName"`
		Mail              string `json:"mail"`
		UserPrincipalName string `json:"userPrincipalName"`
	}
	if err := json.Unmarshal(body, &profile); err != nil {
		return ExchangeConnectionResult{}, fmt.Errorf("解析 Exchange 身份响应失败：%w", err)
	}
	mailbox := profile.Mail
	if mailbox == "" {
		mailbox = profile.UserPrincipalName
	}
	if mailbox == "" {
		mailbox = config.Mailbox
	}
	return ExchangeConnectionResult{
		Provider:    "Microsoft Graph",
		Server:      endpoint,
		Mailbox:     mailbox,
		DisplayName: profile.DisplayName,
		Message:     "Exchange 连接成功，已完成只读身份验证",
	}, nil
}

func graphProfileURL(rawEndpoint, mailbox string) (string, error) {
	parsed, err := url.Parse(strings.TrimSpace(rawEndpoint))
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" {
		return "", errors.New("Exchange Endpoint 必须是 HTTPS 地址")
	}
	path := strings.TrimRight(parsed.Path, "/")
	if !strings.HasSuffix(path, "/v1.0") {
		path += "/v1.0"
	}
	resource := "/me"
	if strings.TrimSpace(mailbox) != "" {
		resource = "/users/" + url.PathEscape(strings.TrimSpace(mailbox))
	}
	parsed.Path = path + resource
	parsed.RawQuery = ""
	parsed.Fragment = ""
	return parsed.String(), nil
}

func defaultExchangeHTTPClient() *http.Client {
	return &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12},
		},
	}
}
