package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	defaultAIDecisionEndpoint = "http://127.0.0.1:8000/v1/systemone"
	defaultAIDecisionModel    = "decision-model"
	defaultAILLMEndpoint      = "http://127.0.0.1:11434/v1/chat/completions"
	defaultAILLMModel         = "deepseek-chat"

	keychainAIDecisionKey = "ai:decision-api-key"
	keychainAILLMKey      = "ai:llm-api-key"
)

// AIConfig 保存双层 AI 模型（System 1 决策模型 + System 2 大模型）与隐私护栏配置，严禁包含明文 API Key。
type AIConfig struct {
	Enabled           bool   `json:"enabled"`
	DecisionEndpoint  string `json:"decisionEndpoint"`
	DecisionModel     string `json:"decisionModel"`
	DecisionHasKey    bool   `json:"decisionHasKey"`
	LLMEndpoint       string `json:"llmEndpoint"`
	LLMModel          string `json:"llmModel"`
	LLMHasKey         bool   `json:"llmHasKey"`
	IntranetOnly      bool   `json:"intranetOnly"`      // 纯内网硬隔离：开启时底层网络层拒绝非回环/非私网地址
	ReplyTone         string `json:"replyTone"`         // concise | warm | formal
	FollowUpHours     int    `json:"followUpHours"`     // 跟进雷达超期小时数（默认 48）
	AutoAnalyzeOnSync bool   `json:"autoAnalyzeOnSync"` // 新邮件同步后自动执行 System 1 毫秒级分流
}

// SaveAIConfigInput 用于从前端保存 AI 模型配置；非空 API Key 将加密写入 macOS 钥匙串。
type SaveAIConfigInput struct {
	Enabled           bool   `json:"enabled"`
	DecisionEndpoint  string `json:"decisionEndpoint"`
	DecisionModel     string `json:"decisionModel"`
	DecisionAPIKey    string `json:"decisionApiKey,omitempty"`
	ClearDecisionKey  bool   `json:"clearDecisionKey,omitempty"`
	LLMEndpoint       string `json:"llmEndpoint"`
	LLMModel          string `json:"llmModel"`
	LLMAPIKey         string `json:"llmApiKey,omitempty"`
	ClearLLMKey       bool   `json:"clearLlmKey,omitempty"`
	IntranetOnly      bool   `json:"intranetOnly"`
	ReplyTone         string `json:"replyTone"`
	FollowUpHours     int    `json:"followUpHours"`
	AutoAnalyzeOnSync bool   `json:"autoAnalyzeOnSync"`
}

// AITestResult 返回单次模型连通性探测的结果与真实毫秒耗时。
type AITestResult struct {
	OK        bool   `json:"ok"`
	Target    string `json:"target"` // decision | llm
	Model     string `json:"model"`
	LatencyMs int64  `json:"latencyMs"`
	Message   string `json:"message"`
}

// AIExtractedAction 表示从邮件正文提取出的建议日程或待办事项。
type AIExtractedAction struct {
	Type   string `json:"type"` // calendar | task
	Label  string `json:"label"`
	Detail string `json:"detail"`
}

// AIIntentReply 表示由 System 2 大模型生成的快捷意图回复草稿（仅填充草稿，严禁自动发信）。
type AIIntentReply struct {
	ID        string `json:"id"`
	Label     string `json:"label"`
	Tone      string `json:"tone"` // approve | clarify | defer | followup
	DraftBody string `json:"draftBody"`
}

// MessageAIMeta 保存单封邮件在本地 SQLite 中持久化的双层 AI 推理结果。
type MessageAIMeta struct {
	MessageID       string             `json:"messageId"`
	Category        string             `json:"category,omitempty"`    // action | waiting | cc | system
	IntentLabel     string             `json:"intentLabel,omitempty"` // 需拍板 | 待答复 | 会议确认 | 仅抄送 | 系统通知 | 跟进中
	Priority        string             `json:"priority,omitempty"`    // high | medium | low
	Confidence      int                `json:"confidence,omitempty"`  // 0~100 校准置信度
	Reason          string             `json:"reason,omitempty"`
	SensitiveHR     bool               `json:"sensitiveHr,omitempty"`
	OneLineAsk      string             `json:"oneLineAsk,omitempty"`
	SummaryPoints   []string           `json:"summaryPoints,omitempty"`
	Deadline        string             `json:"deadline,omitempty"`
	ExtractedAction *AIExtractedAction `json:"extractedAction,omitempty"`
	IntentReplies   []AIIntentReply    `json:"intentReplies,omitempty"`
	DecisionModel   string             `json:"decisionModel,omitempty"`
	SummaryModel    string             `json:"summaryModel,omitempty"`
	DecidedAt       int64              `json:"decidedAt,omitempty"`
	SummarizedAt    int64              `json:"summarizedAt,omitempty"`
}

func defaultAIConfig() AIConfig {
	return AIConfig{
		Enabled:           false,
		DecisionEndpoint:  defaultAIDecisionEndpoint,
		DecisionModel:     defaultAIDecisionModel,
		LLMEndpoint:       defaultAILLMEndpoint,
		LLMModel:          defaultAILLMModel,
		IntranetOnly:      true,
		ReplyTone:         "concise",
		FollowUpHours:     48,
		AutoAnalyzeOnSync: true,
	}
}

func normalizeAIConfig(cfg AIConfig) AIConfig {
	def := defaultAIConfig()
	if strings.TrimSpace(cfg.DecisionEndpoint) == "" {
		cfg.DecisionEndpoint = def.DecisionEndpoint
	}
	if strings.TrimSpace(cfg.DecisionModel) == "" {
		cfg.DecisionModel = def.DecisionModel
	}
	if strings.TrimSpace(cfg.LLMEndpoint) == "" {
		cfg.LLMEndpoint = def.LLMEndpoint
	}
	if strings.TrimSpace(cfg.LLMModel) == "" {
		cfg.LLMModel = def.LLMModel
	}
	switch strings.TrimSpace(cfg.ReplyTone) {
	case "concise", "warm", "formal":
	default:
		cfg.ReplyTone = def.ReplyTone
	}
	if cfg.FollowUpHours <= 0 || cfg.FollowUpHours > 720 {
		cfg.FollowUpHours = def.FollowUpHours
	}
	return cfg
}

// isIntranetIP 判断 IP 是否属于本机回环或私有网段（含 IPv4/IPv6 私有、链路本地）。
func isIntranetIP(ip net.IP) bool {
	if ip == nil {
		return false
	}
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast()
}

// resolveIntranetIPs 在纯内网隔离模式下解析并校验主机：返回经校验可拨号的 IP 列表。
// 本机回环 / 私网 IP 直接返回该 IP；域名只解析一次，且要求每个解析结果都落在私网/回环网段，
// 防止 .internal/.local 等后缀被用于指向公网。后续拨号必须直接使用本函数返回的 IP，
// 不再二次解析，避免 DNS Rebinding TOCTOU。
func resolveIntranetIPs(host string) ([]net.IP, error) {
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "localhost" {
		// localhost 优先回环 IPv4/IPv6（顺序由拨号时逐个尝试保证兼容仅监听 127.0.0.1 的服务）
		return []net.IP{net.ParseIP("127.0.0.1"), net.IPv6loopback}, nil
	}
	if ip := net.ParseIP(h); ip != nil {
		if isIntranetIP(ip) {
			return []net.IP{ip}, nil
		}
		return nil, fmt.Errorf("已开启「仅限本机与内网」，已拦截外部 IP 地址（%s）。如需连接公网 AI 服务，请前往「设置 → AI 助手」关闭该开关", host)
	}
	// 域名只解析一次；解析失败或任一结果落在公网均拦截
	ips, err := net.LookupIP(h)
	if err != nil || len(ips) == 0 {
		return nil, fmt.Errorf("已开启「仅限本机与内网」，无法解析内网地址（%s）。请检查地址拼写，或前往「设置 → AI 助手」关闭仅限内网开关", host)
	}
	allowed := make([]net.IP, 0, len(ips))
	for _, ip := range ips {
		if !isIntranetIP(ip) {
			return nil, fmt.Errorf("已开启「仅限本机与内网」，已拦截公网域名（%s）。如需连接公网 AI 服务，请前往「设置 → AI 助手」关闭该开关", host)
		}
		allowed = append(allowed, ip)
	}
	return allowed, nil
}

// resolveIntranetHost 校验主机名在纯内网隔离模式下是否允许访问（供不拨号的 URL/重定向校验使用）。
func resolveIntranetHost(host string) error {
	_, err := resolveIntranetIPs(host)
	return err
}

// validateAIEndpointGuardrail 在纯内网隔离模式开启时，强制拦截所有非本机回环/非私有网段的模型请求。
func validateAIEndpointGuardrail(rawEndpoint string, intranetOnly bool) (*url.URL, error) {
	ep := strings.TrimSpace(rawEndpoint)
	if ep == "" {
		return nil, errors.New("模型服务地址不能为空")
	}
	u, err := url.Parse(ep)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("模型服务地址格式无效：%s", ep)
	}
	if !intranetOnly {
		return u, nil
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if err := resolveIntranetHost(host); err != nil {
		return nil, err
	}
	return u, nil
}

// newAIHTTPGuardClient 为纯内网隔离模式构建带连接层校验的 HTTP 客户端：
// 每次实际拨号前解析并校验目标 IP 为私网/回环（单次解析，直接拨返回的 IP），并禁止重定向到外部地址，
// 防止经 302 绕过隔离。应复用而非每次调用新建，避免连接池泄漏。
func newAIHTTPGuardClient(base *http.Client, timeout time.Duration) *http.Client {
	dialer := &net.Dialer{
		Timeout:   10 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				host = addr
				port = ""
			}
			ips, rErr := resolveIntranetIPs(host)
			if rErr != nil {
				return nil, rErr
			}
			var lastErr error
			// 逐个尝试校验过的 IP，兼容仅监听 127.0.0.1 或仅监听 ::1 的本地服务（如 localhost 解析顺序差异）
			for _, ip := range ips {
				target := ip.String()
				if port != "" {
					target = net.JoinHostPort(target, port)
				}
				conn, dErr := dialer.DialContext(ctx, network, target)
				if dErr == nil {
					return conn, nil
				}
				lastErr = dErr
				if ctx.Err() != nil {
					break
				}
			}
			if lastErr == nil {
				lastErr = fmt.Errorf("纯内网隔离模式无法解析主机：%s", host)
			}
			return nil, lastErr
		},
		Proxy:                 nil, // 纯内网模式不走系统代理，避免经代理访问外部地址
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          20,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
	client := &http.Client{Timeout: timeout, Transport: transport}
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return errors.New("重定向次数过多")
		}
		if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
			return fmt.Errorf("纯内网隔离模式已拦截非 HTTP 重定向：%s", req.URL.Scheme)
		}
		return resolveIntranetHost(req.URL.Hostname())
	}
	return client
}

// ---- TypeSafe System One 与 OpenAI Chat Completions 底层协议客户端 ----

type systemOneQuestion struct {
	Type         string            `json:"type"` // noul | choice | score
	Instructions string            `json:"instructions"`
	Criteria     map[string]string `json:"criteria,omitempty"`
}

type systemOneAnswer struct {
	Type          string             `json:"type"`
	Noul          *float64           `json:"noul,omitempty"`
	Choice        string             `json:"choice,omitempty"`
	Confidence    float64            `json:"confidence,omitempty"`
	Probabilities map[string]float64 `json:"probabilities,omitempty"`
}

type systemOneResponse struct {
	Answers   map[string]systemOneAnswer `json:"answers"`
	LatencyMs float64                    `json:"latency_ms"`
	Model     string                     `json:"model"`
	Error     *struct {
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

// getAIHTTPClient 返回 AI 模型请求使用的 HTTP 客户端。
// intranetOnly 开启时使用带连接层与重定向校验的受保护客户端，并缓存复用（避免每次调用新建 Transport 泄漏连接池）。
func (s *MailService) getAIHTTPClient(intranetOnly bool) *http.Client {
	if s.aiHTTPClient != nil {
		if intranetOnly {
			return s.getAIGuardedClient()
		}
		return s.aiHTTPClient
	}
	if intranetOnly {
		return s.getAIGuardedClient()
	}
	return &http.Client{Timeout: 45 * time.Second}
}

// getAIGuardedClient 惰性构建并缓存受保护的隔离客户端，供所有纯内网模式请求复用。
func (s *MailService) getAIGuardedClient() *http.Client {
	s.aiGuardMu.Lock()
	defer s.aiGuardMu.Unlock()
	if s.aiGuardedClient != nil {
		return s.aiGuardedClient
	}
	if s.aiHTTPClient != nil {
		s.aiGuardedClient = guardExistingAIClient(s.aiHTTPClient)
	} else {
		s.aiGuardedClient = newAIHTTPGuardClient(nil, 45*time.Second)
	}
	return s.aiGuardedClient
}

// guardExistingAIClient 为已注入的客户端（如单测 mock server）附加连接层与重定向隔离校验，
// 同时尽量保留其原有 Transport（如自定义 TLS 配置），仅替换拨号与重定向校验。
func guardExistingAIClient(base *http.Client) *http.Client {
	guarded := newAIHTTPGuardClient(nil, base.Timeout)
	if base.Timeout <= 0 {
		guarded.Timeout = 45 * time.Second
	}
	if base.Transport != nil {
		if baseTLS, ok := base.Transport.(*http.Transport); ok && baseTLS.TLSClientConfig != nil {
			if gt, ok := guarded.Transport.(*http.Transport); ok {
				gt.TLSClientConfig = baseTLS.TLSClientConfig.Clone()
			}
		}
	}
	return guarded
}

func (s *MailService) loadAIAPIKey(key string) string {
	if s.creds == nil || s.creds.backend == nil {
		return ""
	}
	raw, err := s.creds.backend.Get(key)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

func (s *MailService) saveAIAPIKey(key, val string) error {
	if s.creds == nil || s.creds.backend == nil {
		return nil
	}
	v := strings.TrimSpace(val)
	if v == "" {
		return s.creds.backend.Delete(key)
	}
	return s.creds.backend.Set(key, []byte(v))
}

func (s *MailService) callSystemOne(
	ctx context.Context,
	cfg AIConfig,
	state any,
	questions map[string]systemOneQuestion,
) (systemOneResponse, int64, error) {
	if _, err := validateAIEndpointGuardrail(cfg.DecisionEndpoint, cfg.IntranetOnly); err != nil {
		return systemOneResponse{}, 0, err
	}
	payload := map[string]any{
		"model":     strings.TrimSpace(cfg.DecisionModel),
		"state":     state,
		"questions": questions,
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return systemOneResponse{}, 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSpace(cfg.DecisionEndpoint), bytes.NewReader(bodyBytes))
	if err != nil {
		return systemOneResponse{}, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	if apiKey := s.loadAIAPIKey(keychainAIDecisionKey); apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}

	start := time.Now()
	resp, err := s.getAIHTTPClient(cfg.IntranetOnly).Do(req)
	latency := time.Since(start).Milliseconds()
	if err != nil {
		return systemOneResponse{}, latency, &aiTransportError{msg: "无法连接「邮件智能分类」服务，请检查「设置 → AI 助手」中的服务地址或本机服务是否已启动", wrap: err}
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return systemOneResponse{}, latency, &aiTransportError{msg: "读取「邮件智能分类」服务响应失败", wrap: err}
	}
	var parsed systemOneResponse
	_ = json.Unmarshal(raw, &parsed)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return systemOneResponse{}, latency, newAIServiceError(AIModelDecision, resp.StatusCode, parsed.Error)
	}
	if len(parsed.Answers) == 0 {
		return systemOneResponse{}, latency, errors.New("「邮件智能分类」服务未返回有效分类结果，请确认接口地址正确")
	}
	return parsed, latency, nil
}

func (s *MailService) callChatCompletions(
	ctx context.Context,
	cfg AIConfig,
	systemPrompt, userPrompt string,
	jsonMode bool,
	maxTokens int,
) (string, string, int64, error) {
	return s.callChatCompletionsWithImages(ctx, cfg, systemPrompt, userPrompt, nil, jsonMode, maxTokens)
}

func (s *MailService) callChatCompletionsWithImages(
	ctx context.Context,
	cfg AIConfig,
	systemPrompt, userPrompt string,
	imageDataURLs []string,
	jsonMode bool,
	maxTokens int,
) (string, string, int64, error) {
	if _, err := validateAIEndpointGuardrail(cfg.LLMEndpoint, cfg.IntranetOnly); err != nil {
		return "", "", 0, err
	}
	if maxTokens <= 0 {
		maxTokens = 1024
	}
	msgs := make([]map[string]any, 0, 2)
	if strings.TrimSpace(systemPrompt) != "" {
		msgs = append(msgs, map[string]any{"role": "system", "content": systemPrompt})
	}
	if len(imageDataURLs) > 0 {
		parts := make([]map[string]any, 0, 1+len(imageDataURLs))
		parts = append(parts, map[string]any{"type": "text", "text": userPrompt})
		for _, imgURL := range imageDataURLs {
			parts = append(parts, map[string]any{
				"type":      "image_url",
				"image_url": map[string]string{"url": imgURL},
			})
		}
		msgs = append(msgs, map[string]any{"role": "user", "content": parts})
	} else {
		msgs = append(msgs, map[string]any{"role": "user", "content": userPrompt})
	}

	payload := map[string]any{
		"model":       strings.TrimSpace(cfg.LLMModel),
		"messages":    msgs,
		"temperature": 0.2,
		"max_tokens":  maxTokens,
	}
	if jsonMode {
		payload["response_format"] = map[string]string{"type": "json_object"}
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return "", "", 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSpace(cfg.LLMEndpoint), bytes.NewReader(bodyBytes))
	if err != nil {
		return "", "", 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	if apiKey := s.loadAIAPIKey(keychainAILLMKey); apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}

	start := time.Now()
	resp, err := s.getAIHTTPClient(cfg.IntranetOnly).Do(req)
	latency := time.Since(start).Milliseconds()
	if err != nil {
		return "", "", latency, &aiTransportError{msg: "无法连接「阅读与写信助手」服务，请检查「设置 → AI 助手」中的接口地址或本机服务是否已启动", wrap: err}
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return "", "", latency, &aiTransportError{msg: "读取「阅读与写信助手」服务响应失败", wrap: err}
	}
	var parsed struct {
		Model   string `json:"model"`
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error,omitempty"`
	}
	_ = json.Unmarshal(raw, &parsed)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// 若所选模型不支持多模态图片输入（常见 HTTP 400），自动降级为纯文本重试一次
		if len(imageDataURLs) > 0 && resp.StatusCode == http.StatusBadRequest {
			return s.callChatCompletionsWithImages(ctx, cfg, systemPrompt, userPrompt, nil, jsonMode, maxTokens)
		}
		return "", "", latency, newAIServiceError(AIModelLLM, resp.StatusCode, parsed.Error)
	}
	if len(parsed.Choices) == 0 {
		return "", parsed.Model, latency, errors.New("「阅读与写信助手」未返回有效内容，请检查模型名称是否正确")
	}
	return strings.TrimSpace(parsed.Choices[0].Message.Content), parsed.Model, latency, nil
}

// ---- 对前端暴露的 AI 配置与连通测试 IPC ----

// GetAIConfig 返回当前的双层 AI 模型配置与隐私护栏状态（不含明文 Key）。
func (s *MailService) GetAIConfig() (AIConfig, error) {
	store, err := s.ensureStore()
	if err != nil {
		return defaultAIConfig(), err
	}
	cfg := store.GetAIConfig()
	cfg.DecisionHasKey = s.loadAIAPIKey(keychainAIDecisionKey) != ""
	cfg.LLMHasKey = s.loadAIAPIKey(keychainAILLMKey) != ""
	return cfg, nil
}

// SaveAIConfig 保存双层 AI 模型配置与安全护栏；API Key 加密写入 macOS 钥匙串，绝不落盘 SQLite。
func (s *MailService) SaveAIConfig(input SaveAIConfigInput) (AIConfig, error) {
	store, err := s.ensureStore()
	if err != nil {
		return AIConfig{}, err
	}
	cfg := normalizeAIConfig(AIConfig{
		Enabled:           input.Enabled,
		DecisionEndpoint:  strings.TrimSpace(input.DecisionEndpoint),
		DecisionModel:     strings.TrimSpace(input.DecisionModel),
		LLMEndpoint:       strings.TrimSpace(input.LLMEndpoint),
		LLMModel:          strings.TrimSpace(input.LLMModel),
		IntranetOnly:      input.IntranetOnly,
		ReplyTone:         strings.TrimSpace(input.ReplyTone),
		FollowUpHours:     input.FollowUpHours,
		AutoAnalyzeOnSync: input.AutoAnalyzeOnSync,
	})
	if cfg.Enabled {
		if _, err := validateAIEndpointGuardrail(cfg.DecisionEndpoint, cfg.IntranetOnly); err != nil {
			return AIConfig{}, err
		}
		if _, err := validateAIEndpointGuardrail(cfg.LLMEndpoint, cfg.IntranetOnly); err != nil {
			return AIConfig{}, err
		}
	}
	if input.ClearDecisionKey {
		_ = s.saveAIAPIKey(keychainAIDecisionKey, "")
	} else if strings.TrimSpace(input.DecisionAPIKey) != "" {
		if err := s.saveAIAPIKey(keychainAIDecisionKey, input.DecisionAPIKey); err != nil {
			return AIConfig{}, fmt.Errorf("保存「邮件智能分类」API Key 至系统钥匙串失败：%w", err)
		}
	}
	if input.ClearLLMKey {
		_ = s.saveAIAPIKey(keychainAILLMKey, "")
	} else if strings.TrimSpace(input.LLMAPIKey) != "" {
		if err := s.saveAIAPIKey(keychainAILLMKey, input.LLMAPIKey); err != nil {
			return AIConfig{}, fmt.Errorf("保存「阅读与写信助手」API Key 至系统钥匙串失败：%w", err)
		}
	}
	saved, err := store.SaveAIConfig(cfg)
	if err != nil {
		return AIConfig{}, err
	}
	// 用户刚改过配置（地址/模型/开关）：清空熔断与退避状态，下一次同步/手动重试立即生效
	s.resetAIBreakers()
	s.emitAIUnavailableState()
	saved.DecisionHasKey = s.loadAIAPIKey(keychainAIDecisionKey) != ""
	saved.LLMHasKey = s.loadAIAPIKey(keychainAILLMKey) != ""
	return saved, nil
}

// TestAIConnection 分别测试 System 1 决策模型或 System 2 大模型的实时连通性与延迟。
func (s *MailService) TestAIConnection(ctx context.Context, target string) (AITestResult, error) {
	cfg, err := s.GetAIConfig()
	if err != nil {
		return AITestResult{}, err
	}
	tCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	switch strings.ToLower(strings.TrimSpace(target)) {
	case "decision":
		_, latency, callErr := s.callSystemOne(
			tCtx,
			cfg,
			map[string]any{
				"subject": "请确认周五上线排期",
				"body":    "你好，测试已全部通过，请确认周五 18:00 是否按计划发布。",
			},
			map[string]systemOneQuestion{
				"needs_action": {
					Type:         "noul",
					Instructions: "Does this email ask the recipient to make a decision or reply?",
				},
			},
		)
		if callErr != nil {
			return AITestResult{OK: false, Target: "decision", Model: cfg.DecisionModel, LatencyMs: latency, Message: callErr.Error()}, nil
		}
		// 手动「测试连接」成功即证明服务已恢复：立即清除决策熔断状态并通知前端收起提示
		s.decisionBreaker(cfg).RecordSuccess()
		s.emitAIUnavailableState()
		return AITestResult{
			OK:        true,
			Target:    "decision",
			Model:     cfg.DecisionModel,
			LatencyMs: latency,
			Message:   fmt.Sprintf("「邮件智能分类」连接成功（耗时 %dms，可自动整理今日聚焦）", latency),
		}, nil

	case "llm":
		reply, model, latency, callErr := s.callChatCompletions(
			tCtx,
			cfg,
			"你是 Aura Mail 内置助手，请用不超过 12 个字的简体中文回答。",
			"请回复：连接成功",
			false,
			32,
		)
		if callErr != nil {
			return AITestResult{OK: false, Target: "llm", Model: cfg.LLMModel, LatencyMs: latency, Message: callErr.Error()}, nil
		}
		// 大模型测试成功同样立即清除退避状态
		s.llmBreaker(cfg).RecordSuccess()
		s.emitAIUnavailableState()
		if model == "" {
			model = cfg.LLMModel
		}
		return AITestResult{
			OK:        true,
			Target:    "llm",
			Model:     model,
			LatencyMs: latency,
			Message:   fmt.Sprintf("「阅读与写信助手」连接成功（回复「%s」，耗时 %dms）", reply, latency),
		}, nil
	default:
		return AITestResult{}, fmt.Errorf("未知的测试目标：%s", target)
	}
}

// ---- 模型服务错误分类（供熔断/退避与中性提示复用）----

// AIModelKind 区分两类模型服务：邮件智能分类（System 1）与阅读与写信助手（System 2）。
type AIModelKind string

const (
	AIModelDecision AIModelKind = "decision"
	AIModelLLM      AIModelKind = "llm"
)

// aiModelLabel 返回带中文书名号的模型服务名，用于拼装提示文案。
func aiModelLabel(kind AIModelKind) string {
	if kind == AIModelLLM {
		return "阅读与写信助手"
	}
	return "邮件智能分类"
}

// newAIServiceError 把非 2xx 响应转换为结构化错误；是否为瞬时故障（计入熔断）由 isDecisionServiceUnavailable 判断。
func newAIServiceError(kind AIModelKind, status int, svcErr *struct {
	Message string `json:"message"`
}) error {
	detail := ""
	if svcErr != nil {
		detail = strings.TrimSpace(svcErr.Message)
	}
	if len([]rune(detail)) > 200 {
		detail = string([]rune(detail)[:200]) + "…"
	}
	if detail != "" && (status == http.StatusUnauthorized || status == http.StatusForbidden || status == http.StatusNotFound) {
		detail += "（请检查模型名称或 API Key）"
	}
	return &aiServiceError{status: status, kind: kind, detail: detail}
}
