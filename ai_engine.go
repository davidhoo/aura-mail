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
	"os"
	"strings"
	"time"
)

const (
	defaultAIDecisionPresetID = "local"
	defaultAIDecisionEndpoint = "http://127.0.0.1:8000/v1/systemone"
	defaultAIDecisionModel    = "decision-model"
	defaultAILLMEndpoint      = "http://127.0.0.1:11434/v1/chat/completions"
	defaultAILLMModel         = "deepseek-chat"

	typesafeDecisionPresetID = "typesafe"
	typesafeDecisionEndpoint = "https://api.typesafe.ai/v1/systemone"
	typesafeDecisionModel    = "jev-latest"

	envAuraDecisionProvider = "AURA_DECISION_PROVIDER"
	envAuraDecisionEndpoint = "AURA_DECISION_ENDPOINT"
	envAuraDecisionModel    = "AURA_DECISION_MODEL"
	envAuraDecisionKey      = "AURA_DECISION_KEY"
	envAuraDecisionAPIKey   = "AURA_DECISION_API_KEY"
	envTypesafeAPIKey       = "TYPESAFE_API_KEY"

	keychainAIDecisionKey = "ai:decision-api-key"
	keychainAILLMKey      = "ai:llm-api-key"
)

// AIDecisionPreset 描述内置的 System One 决策模型供应商预设，供前端一键填入并便于后续扩展。
type AIDecisionPreset struct {
	ID       string `json:"id"`
	Label    string `json:"label"`
	Endpoint string `json:"endpoint"`
	Model    string `json:"model"`
	EnvVar   string `json:"envVar"`
	IsPublic bool   `json:"isPublic"`
	Hint     string `json:"hint"`
}

// aiDecisionPresets 为后端单一真源：当前仅内置 TypeSafe 官方与本机/内网服务，后续按需扩展切片即可。
var aiDecisionPresets = []AIDecisionPreset{
	{
		ID:       typesafeDecisionPresetID,
		Label:    "TypeSafe 官方",
		Endpoint: typesafeDecisionEndpoint,
		Model:    typesafeDecisionModel,
		EnvVar:   envTypesafeAPIKey,
		IsPublic: true,
		Hint:     "TypeSafe 官方 Jev 决策模型，需填写 API Key 或设置环境变量 TYPESAFE_API_KEY",
	},
	{
		ID:       defaultAIDecisionPresetID,
		Label:    "本机 / 内网服务",
		Endpoint: defaultAIDecisionEndpoint,
		Model:    defaultAIDecisionModel,
		EnvVar:   "",
		IsPublic: false,
		Hint:     "连接本机 OpenJev 或企业内网 /v1/systemone 网关，无需 API Key，数据不出本机/内网",
	},
}

func findDecisionPreset(id string) (AIDecisionPreset, bool) {
	target := strings.ToLower(strings.TrimSpace(id))
	if target == "" {
		return AIDecisionPreset{}, false
	}
	for _, p := range aiDecisionPresets {
		if p.ID == target {
			return p, true
		}
	}
	return AIDecisionPreset{}, false
}

func findDecisionPresetByEndpoint(endpoint string) (AIDecisionPreset, bool) {
	target := strings.TrimSpace(endpoint)
	if target == "" {
		return AIDecisionPreset{}, false
	}
	for _, p := range aiDecisionPresets {
		if strings.EqualFold(strings.TrimSpace(p.Endpoint), target) {
			return p, true
		}
	}
	return AIDecisionPreset{}, false
}

func cloneDecisionPresets() []AIDecisionPreset {
	out := make([]AIDecisionPreset, len(aiDecisionPresets))
	copy(out, aiDecisionPresets)
	return out
}

// AIConfig 保存双层 AI 模型（System 1 决策模型 + System 2 大模型）与隐私护栏配置，严禁包含明文 API Key。
type AIConfig struct {
	Enabled              bool               `json:"enabled"`
	DecisionProvider     string             `json:"decisionProvider,omitempty"`
	DecisionEndpoint     string             `json:"decisionEndpoint"`
	DecisionModel        string             `json:"decisionModel"`
	DecisionHasKey       bool               `json:"decisionHasKey"`
	DecisionConfigSource string             `json:"decisionConfigSource,omitempty"` // env | settings | default（只读派生，不落盘）
	DecisionKeySource    string             `json:"decisionKeySource,omitempty"`    // env | keychain | none（只读派生，不落盘）
	DecisionEnvVar       string             `json:"decisionEnvVar,omitempty"`       // 生效的密钥环境变量名（只读派生，不落盘）
	DecisionEnvWarning   string             `json:"decisionEnvWarning,omitempty"`   // 环境变量配置异常警示（只读派生，不落盘）
	DecisionPresets      []AIDecisionPreset `json:"decisionPresets,omitempty"`      // 预设清单（只读派生，不落盘）
	LLMEndpoint          string             `json:"llmEndpoint"`
	LLMModel             string             `json:"llmModel"`
	LLMHasKey            bool               `json:"llmHasKey"`
	IntranetOnly         bool               `json:"intranetOnly"`      // 纯内网硬隔离：开启时底层网络层拒绝非回环/非私网地址
	ReplyTone            string             `json:"replyTone"`         // concise | warm | formal
	FollowUpHours        int                `json:"followUpHours"`     // 跟进雷达超期小时数（默认 48）
	AutoAnalyzeOnSync    bool               `json:"autoAnalyzeOnSync"` // 新邮件同步后自动执行 System 1 毫秒级分流
}

// SaveAIConfigInput 用于从前端保存 AI 模型配置；非空 API Key 将加密写入 macOS 钥匙串。
type SaveAIConfigInput struct {
	Enabled           bool   `json:"enabled"`
	DecisionProvider  string `json:"decisionProvider,omitempty"`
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
		DecisionProvider:  "",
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
	cfg.DecisionProvider = strings.ToLower(strings.TrimSpace(cfg.DecisionProvider))
	if preset, ok := findDecisionPreset(cfg.DecisionProvider); ok {
		if strings.TrimSpace(cfg.DecisionEndpoint) == "" {
			cfg.DecisionEndpoint = preset.Endpoint
		}
		if strings.TrimSpace(cfg.DecisionModel) == "" {
			cfg.DecisionModel = preset.Model
		}
	}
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

type decisionEnvResolution struct {
	cfg          AIConfig
	configSource string // env | settings | default
	keySource    string // env | keychain | none
	envKey       string
	envVar       string
	envWarning   string
}

func hasExplicitAuraDecisionEnv() bool {
	return strings.TrimSpace(os.Getenv(envAuraDecisionProvider)) != "" ||
		strings.TrimSpace(os.Getenv(envAuraDecisionEndpoint)) != "" ||
		strings.TrimSpace(os.Getenv(envAuraDecisionModel)) != "" ||
		strings.TrimSpace(os.Getenv(envAuraDecisionKey)) != "" ||
		strings.TrimSpace(os.Getenv(envAuraDecisionAPIKey)) != ""
}

// resolveDecisionEnvConfig 合并已保存配置与环境变量预填值（最保守策略：绝不修改 Enabled 与 IntranetOnly）。
// 仅读取 AURA_DECISION_* 与 TYPESAFE_API_KEY，不读取未内置的第三方供应商变量。
func resolveDecisionEnvConfig(stored AIConfig, decisionExplicit, hasKeychainKey bool) decisionEnvResolution {
	base := normalizeAIConfig(stored)
	cfg := base
	res := decisionEnvResolution{
		cfg:          cfg,
		configSource: "default",
		keySource:    "none",
	}
	if decisionExplicit {
		res.configSource = "settings"
	}
	if hasKeychainKey {
		res.keySource = "keychain"
	}

	envProvider := strings.ToLower(strings.TrimSpace(os.Getenv(envAuraDecisionProvider)))
	envEndpoint := strings.TrimSpace(os.Getenv(envAuraDecisionEndpoint))
	envModel := strings.TrimSpace(os.Getenv(envAuraDecisionModel))
	envAuraKey := strings.TrimSpace(os.Getenv(envAuraDecisionKey))
	envAuraAPIKey := strings.TrimSpace(os.Getenv(envAuraDecisionAPIKey))
	nativeTypesafeKey := strings.TrimSpace(os.Getenv(envTypesafeAPIKey))

	explicitKey := envAuraKey
	explicitKeyVar := envAuraDecisionKey
	if explicitKey == "" && envAuraAPIKey != "" {
		explicitKey = envAuraAPIKey
		explicitKeyVar = envAuraDecisionAPIKey
	}

	hasExplicitAuraEnv := envProvider != "" || envEndpoint != "" || envModel != "" || explicitKey != ""
	if hasExplicitAuraEnv {
		res.configSource = "env"

		switch {
		case envProvider != "":
			cfg.DecisionProvider = envProvider
			if preset, ok := findDecisionPreset(envProvider); ok {
				// 仅在未显式保存决策配置或切换到不同预设时应用预设默认地址/模型，避免覆写用户代理地址
				if !decisionExplicit || envProvider != base.DecisionProvider {
					cfg.DecisionEndpoint = preset.Endpoint
					cfg.DecisionModel = preset.Model
				}
			} else if envEndpoint == "" {
				res.envWarning = fmt.Sprintf("环境变量 AURA_DECISION_PROVIDER=%q 未匹配内置预设（当前支持：typesafe、local），已保留当前接口地址；如需自定义请同时设置 AURA_DECISION_ENDPOINT", envProvider)
			}
		case envEndpoint != "":
			if preset, ok := findDecisionPresetByEndpoint(envEndpoint); ok {
				cfg.DecisionProvider = preset.ID
				if !decisionExplicit || preset.ID != base.DecisionProvider {
					cfg.DecisionModel = preset.Model
				}
			} else {
				cfg.DecisionProvider = ""
			}
		case explicitKey != "":
			// 仅在用户尚未显式配置非 TypeSafe 决策服务且无钥匙串 Key 时，才将单独的 AURA_DECISION_KEY 推断为 TypeSafe
			if (!decisionExplicit && !hasKeychainKey) || base.DecisionProvider == typesafeDecisionPresetID {
				cfg.DecisionProvider = typesafeDecisionPresetID
				if !decisionExplicit {
					cfg.DecisionEndpoint = typesafeDecisionEndpoint
					cfg.DecisionModel = typesafeDecisionModel
				}
			}
		default:
			// 仅设 AURA_DECISION_MODEL 时完整保留用户已保存的 provider 与 endpoint，仅在下面覆盖 model
		}

		if envEndpoint != "" {
			cfg.DecisionEndpoint = envEndpoint
		}
		if envModel != "" {
			cfg.DecisionModel = envModel
		}
		// 始终保持 Enabled 与 IntranetOnly 为用户显式保存/默认值
		cfg.Enabled = base.Enabled
		cfg.IntranetOnly = base.IntranetOnly

		if explicitKey != "" {
			res.envKey = explicitKey
			res.envVar = explicitKeyVar
			res.keySource = "env"
		} else if nativeTypesafeKey != "" && strings.EqualFold(strings.TrimSpace(cfg.DecisionEndpoint), typesafeDecisionEndpoint) {
			// 仅在目标地址确为 TypeSafe 官方端点时才自动携带原生 TYPESAFE_API_KEY，防凭据误发至自定义网关
			res.envKey = nativeTypesafeKey
			res.envVar = envTypesafeAPIKey
			res.keySource = "env"
		} else if (envProvider != "" && envProvider != base.DecisionProvider) ||
			(envEndpoint != "" && !strings.EqualFold(strings.TrimSpace(envEndpoint), strings.TrimSpace(base.DecisionEndpoint))) {
			// 环境变量切换为不同预设或不同端点且未提供新 Key 时，不复用旧服务保存在钥匙串中的 Key，避免凭据跨服务错发
			res.keySource = "none"
		}

		res.cfg = normalizeAIConfig(cfg)
		res.cfg.Enabled = base.Enabled
		res.cfg.IntranetOnly = base.IntranetOnly
		return res
	}

	// 未设置任何 AURA_DECISION_*，仅探测原生 TYPESAFE_API_KEY
	if nativeTypesafeKey != "" {
		if base.DecisionProvider == typesafeDecisionPresetID {
			// 用户已在设置页选择 TypeSafe：保留其地址/模型，仅在钥匙串无 Key 且指向官方端点时自动补上环境变量 Key
			if !hasKeychainKey && strings.EqualFold(strings.TrimSpace(base.DecisionEndpoint), typesafeDecisionEndpoint) {
				res.envKey = nativeTypesafeKey
				res.envVar = envTypesafeAPIKey
				res.keySource = "env"
			}
			return res
		}
		if decisionExplicit || hasKeychainKey {
			return res
		}
		if preset, ok := findDecisionPreset(typesafeDecisionPresetID); ok {
			cfg.DecisionProvider = preset.ID
			cfg.DecisionEndpoint = preset.Endpoint
			cfg.DecisionModel = preset.Model
			cfg.Enabled = base.Enabled
			cfg.IntranetOnly = base.IntranetOnly
			res.cfg = cfg
			res.configSource = "env"
			res.envKey = nativeTypesafeKey
			res.envVar = envTypesafeAPIKey
			res.keySource = "env"
		}
	}

	return res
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

func (s *MailService) callSystemOneWithKey(
	ctx context.Context,
	cfg AIConfig,
	apiKey string,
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
	if key := strings.TrimSpace(apiKey); key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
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

// resolveDecisionAIConfig 仅解析决策层合并配置，不读取无关的 keychainAILLMKey。
// 当 needKey 为 false 且无原生 TYPESAFE_API_KEY 冲突风险时，完全跳过钥匙串 IPC，适合热路径调用。
func (s *MailService) resolveDecisionAIConfig(needKey bool) (AIConfig, string, error) {
	store, err := s.ensureStore()
	if err != nil {
		cfg := defaultAIConfig()
		cfg.DecisionConfigSource = "default"
		cfg.DecisionKeySource = "none"
		cfg.DecisionPresets = cloneDecisionPresets()
		return cfg, "", err
	}
	stored, _, decisionExplicit := store.GetAIConfigWithMeta()

	needKeychain := needKey
	if !needKeychain && !decisionExplicit && !hasExplicitAuraDecisionEnv() && strings.TrimSpace(os.Getenv(envTypesafeAPIKey)) != "" {
		// 仅在无显式配置但存在原生 TYPESAFE_API_KEY 时确认钥匙串状态，避免误覆盖已有钥匙串密钥
		needKeychain = true
	}
	keychainDecisionKey := ""
	if needKeychain {
		keychainDecisionKey = s.loadAIAPIKey(keychainAIDecisionKey)
	}

	resolved := resolveDecisionEnvConfig(stored, decisionExplicit, keychainDecisionKey != "")
	effectiveKey := ""
	switch resolved.keySource {
	case "env":
		effectiveKey = resolved.envKey
	case "keychain":
		effectiveKey = keychainDecisionKey
	}

	cfg := resolved.cfg
	cfg.DecisionHasKey = effectiveKey != ""
	cfg.DecisionConfigSource = resolved.configSource
	cfg.DecisionKeySource = resolved.keySource
	cfg.DecisionEnvVar = resolved.envVar
	cfg.DecisionEnvWarning = resolved.envWarning
	cfg.DecisionPresets = cloneDecisionPresets()
	return cfg, effectiveKey, nil
}

// GetAIConfig 返回当前的双层 AI 模型配置与隐私护栏状态（不含明文 Key）。
func (s *MailService) GetAIConfig() (AIConfig, error) {
	cfg, _, err := s.resolveDecisionAIConfig(true)
	if err != nil {
		return cfg, err
	}
	cfg.LLMHasKey = s.loadAIAPIKey(keychainAILLMKey) != ""
	return cfg, nil
}

// SaveAIConfig 保存双层 AI 模型配置与安全护栏；API Key 加密写入 macOS 钥匙串，绝不落盘 SQLite。
// 环境变量预填态下仅保存用户显式变更的字段，不把环境变量的临时地址/模型/Key 污染写入 SQLite 或钥匙串。
// 注意：若 ClearDecisionKey 为 true 且当前仍符合原生 TYPESAFE_API_KEY 注入条件，清空钥匙串后会自动回落至环境变量 Key。
func (s *MailService) SaveAIConfig(input SaveAIConfigInput) (AIConfig, error) {
	store, err := s.ensureStore()
	if err != nil {
		return AIConfig{}, err
	}
	stored, _, storedExplicit := store.GetAIConfigWithMeta()
	keychainDecisionKey := s.loadAIAPIKey(keychainAIDecisionKey)
	envBefore := resolveDecisionEnvConfig(stored, storedExplicit, keychainDecisionKey != "")

	inputProvider := strings.ToLower(strings.TrimSpace(input.DecisionProvider))
	inputEndpoint := strings.TrimSpace(input.DecisionEndpoint)
	inputModel := strings.TrimSpace(input.DecisionModel)

	cfg := normalizeAIConfig(AIConfig{
		Enabled:           input.Enabled,
		DecisionProvider:  inputProvider,
		DecisionEndpoint:  inputEndpoint,
		DecisionModel:     inputModel,
		LLMEndpoint:       strings.TrimSpace(input.LLMEndpoint),
		LLMModel:          strings.TrimSpace(input.LLMModel),
		IntranetOnly:      input.IntranetOnly,
		ReplyTone:         strings.TrimSpace(input.ReplyTone),
		FollowUpHours:     input.FollowUpHours,
		AutoAnalyzeOnSync: input.AutoAnalyzeOnSync,
	})

	// 环境变量预填态下保存开关/LLM/偏好时，保留 SQLite 原有决策配置与显式标记，防止空库首次保存或临时 env 值污染持久化记录
	preservedEnv := envBefore.configSource == "env" &&
		inputProvider == envBefore.cfg.DecisionProvider &&
		cfg.DecisionEndpoint == envBefore.cfg.DecisionEndpoint &&
		cfg.DecisionModel == envBefore.cfg.DecisionModel &&
		strings.TrimSpace(input.DecisionAPIKey) == "" &&
		!input.ClearDecisionKey

	nextDecisionExplicit := storedExplicit
	if preservedEnv {
		cfg.DecisionProvider = stored.DecisionProvider
		cfg.DecisionEndpoint = stored.DecisionEndpoint
		cfg.DecisionModel = stored.DecisionModel
	} else if inputProvider != stored.DecisionProvider ||
		cfg.DecisionEndpoint != stored.DecisionEndpoint ||
		cfg.DecisionModel != stored.DecisionModel ||
		strings.TrimSpace(input.DecisionAPIKey) != "" ||
		input.ClearDecisionKey {
		nextDecisionExplicit = true
	}

	nextHasKeychainKey := keychainDecisionKey != ""
	if input.ClearDecisionKey {
		nextHasKeychainKey = false
	} else if strings.TrimSpace(input.DecisionAPIKey) != "" {
		nextHasKeychainKey = true
	}
	effectiveAfter := resolveDecisionEnvConfig(cfg, nextDecisionExplicit, nextHasKeychainKey).cfg
	if effectiveAfter.Enabled {
		if _, err := validateAIEndpointGuardrail(effectiveAfter.DecisionEndpoint, effectiveAfter.IntranetOnly); err != nil {
			return AIConfig{}, err
		}
		if _, err := validateAIEndpointGuardrail(effectiveAfter.LLMEndpoint, effectiveAfter.IntranetOnly); err != nil {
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
	savedStored, err := store.SaveAIConfigWithMeta(cfg, nextDecisionExplicit)
	if err != nil {
		return AIConfig{}, err
	}
	// 用户刚改过配置（地址/模型/开关）：清空熔断与退避状态，下一次同步/手动重试立即生效
	s.resetAIBreakers()
	s.emitAIUnavailableState()

	resolved := resolveDecisionEnvConfig(savedStored, nextDecisionExplicit, nextHasKeychainKey)
	out := resolved.cfg
	effectiveDecisionKey := ""
	switch resolved.keySource {
	case "env":
		effectiveDecisionKey = resolved.envKey
	case "keychain":
		effectiveDecisionKey = keychainDecisionKey
		if input.ClearDecisionKey {
			effectiveDecisionKey = ""
		} else if strings.TrimSpace(input.DecisionAPIKey) != "" {
			effectiveDecisionKey = strings.TrimSpace(input.DecisionAPIKey)
		}
	}
	out.DecisionHasKey = effectiveDecisionKey != ""
	out.DecisionConfigSource = resolved.configSource
	out.DecisionKeySource = resolved.keySource
	out.DecisionEnvVar = resolved.envVar
	out.DecisionEnvWarning = resolved.envWarning
	out.DecisionPresets = cloneDecisionPresets()
	if input.ClearLLMKey {
		out.LLMHasKey = false
	} else if strings.TrimSpace(input.LLMAPIKey) != "" {
		out.LLMHasKey = true
	} else {
		out.LLMHasKey = s.loadAIAPIKey(keychainAILLMKey) != ""
	}
	return out, nil
}

// TestAIConnection 分别测试 System 1 决策模型或 System 2 大模型的实时连通性与延迟。
func (s *MailService) TestAIConnection(ctx context.Context, target string) (AITestResult, error) {
	tCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	switch strings.ToLower(strings.TrimSpace(target)) {
	case "decision":
		cfg, decisionKey, err := s.resolveDecisionAIConfig(true)
		if err != nil {
			return AITestResult{}, err
		}
		_, latency, callErr := s.callSystemOneWithKey(
			tCtx,
			cfg,
			decisionKey,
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
		cfg, _, err := s.resolveDecisionAIConfig(false)
		if err != nil {
			return AITestResult{}, err
		}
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
