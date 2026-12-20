package main

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/egoist/mygo"
)

const (
	mcpLoopbackHost       = "127.0.0.1"
	mcpDefaultPort        = 41327
	mcpMinPort            = 1024
	mcpMaxPort            = 65535
	mcpConfigMetaKey      = "mcp_config_v1"
	mcpTokenKeychainKey   = "mcp:bearer-token"
	mcpTokenPrefix        = "aura_mcp_"
	mcpAuditMaxRows       = 500
	mcpAuditDefaultLimit  = 100
	mcpMaxAuditFieldRunes = 160
)

// MCPPermissions 控制 Local MCP Server 允许向本机 Agent 暴露的细粒度能力。
// 永久不包含任何发送、回复外发、删除、移动或目录变更权限（Draft-Only）。
type MCPPermissions struct {
	ReadEmails      bool `json:"readEmails"`
	ReadAttachments bool `json:"readAttachments"`
	CreateDrafts    bool `json:"createDrafts"`
	BlockSensitiveHR bool `json:"blockSensitiveHR"`
}

// MCPConfig 表示 Local MCP Server 的配置与派生运行状态，严禁包含明文 Bearer Token。
type MCPConfig struct {
	Enabled      bool           `json:"enabled"`
	Host         string         `json:"host"` // 恒定为 127.0.0.1（只读，后端强覆盖）
	Port         int            `json:"port"`
	PIIRedaction bool           `json:"piiRedaction"`
	Permissions  MCPPermissions `json:"permissions"`
	HasToken     bool           `json:"hasToken"`
	TokenHint    string         `json:"tokenHint,omitempty"`
	Running      bool           `json:"running"`
	ListenAddr   string         `json:"listenAddr,omitempty"`
	LastError    string         `json:"lastError,omitempty"`
}

// MCPAuditLog 记录每次 Local MCP Server 调用（含放行、拦截、鉴权失败与异常）。
// 严禁在日志中写入邮件正文或明文 Token。
type MCPAuditLog struct {
	ID            string `json:"id"`
	CreatedAt     int64  `json:"createdAt"`
	ClientName    string `json:"clientName"`
	Method        string `json:"method"`
	ToolName      string `json:"toolName,omitempty"`
	TargetSummary string `json:"targetSummary,omitempty"`
	Status        string `json:"status"` // allowed | blocked | error
	Reason        string `json:"reason,omitempty"`
	LatencyMs     int64  `json:"latencyMs"`
}

// persistedMCPConfig 仅存非密钥配置到 SQLite app_meta。
type persistedMCPConfig struct {
	Enabled      bool           `json:"enabled"`
	Port         int            `json:"port"`
	PIIRedaction bool           `json:"piiRedaction"`
	Permissions  MCPPermissions `json:"permissions"`
}

func defaultMCPConfig() MCPConfig {
	return MCPConfig{
		Enabled:      false,
		Host:         mcpLoopbackHost,
		Port:         mcpDefaultPort,
		PIIRedaction: true,
		Permissions: MCPPermissions{
			ReadEmails:       true,
			ReadAttachments:  false,
			CreateDrafts:     true,
			BlockSensitiveHR: true,
		},
	}
}

func normalizeMCPConfig(cfg MCPConfig) (MCPConfig, error) {
	if cfg.Port == 0 {
		cfg.Port = mcpDefaultPort
	}
	if cfg.Port < mcpMinPort || cfg.Port > mcpMaxPort {
		return MCPConfig{}, fmt.Errorf("监听端口必须在 %d–%d 之间", mcpMinPort, mcpMaxPort)
	}
	// 强制回环地址，杜绝任何配置篡改监听 0.0.0.0 或外网网卡
	cfg.Host = mcpLoopbackHost
	cfg.HasToken = false
	cfg.TokenHint = ""
	cfg.Running = false
	cfg.ListenAddr = ""
	cfg.LastError = ""
	return cfg, nil
}

func generateMCPToken() (string, error) {
	var buf [32]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", fmt.Errorf("生成 MCP 访问令牌失败：%w", err)
	}
	return mcpTokenPrefix + hex.EncodeToString(buf[:]), nil
}

func maskMCPToken(token string) string {
	trimmed := strings.TrimSpace(token)
	if trimmed == "" {
		return ""
	}
	if len(trimmed) <= 4 {
		return mcpTokenPrefix + "••••"
	}
	return mcpTokenPrefix + "••••" + trimmed[len(trimmed)-4:]
}

func (s *CredentialStore) LoadMCPToken() (string, error) {
	if s == nil {
		return "", errors.New("钥匙串存储未初始化")
	}
	tok, err := s.LoadRawSecret(mcpTokenKeychainKey)
	if err != nil {
		if errors.Is(err, mygo.ErrSecretNotFound) {
			return "", nil
		}
		return "", err
	}
	return strings.TrimSpace(tok), nil
}

func (s *CredentialStore) SaveMCPToken(token string) error {
	if s == nil {
		return errors.New("钥匙串存储未初始化")
	}
	return s.SaveRawSecret(mcpTokenKeychainKey, strings.TrimSpace(token))
}

func (s *MailStore) GetMCPConfig() (MCPConfig, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cfg := defaultMCPConfig()
	var raw string
	err := s.db.QueryRow(`SELECT value FROM app_meta WHERE key = ?`, mcpConfigMetaKey).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return cfg, nil
	}
	if err != nil {
		return cfg, err
	}
	if strings.TrimSpace(raw) == "" {
		return cfg, nil
	}
	// 预填默认值再反序列化，避免未来新增默认 true 的安全开关在旧配置中被置为 false
	saved := persistedMCPConfig{
		Enabled:      cfg.Enabled,
		Port:         cfg.Port,
		PIIRedaction: cfg.PIIRedaction,
		Permissions:  cfg.Permissions,
	}
	if err := json.Unmarshal([]byte(raw), &saved); err != nil {
		return cfg, fmt.Errorf("解析 MCP 配置失败：%w", err)
	}
	cfg.Enabled = saved.Enabled
	if saved.Port >= mcpMinPort && saved.Port <= mcpMaxPort {
		cfg.Port = saved.Port
	}
	cfg.PIIRedaction = saved.PIIRedaction
	cfg.Permissions = saved.Permissions
	cfg.Host = mcpLoopbackHost
	return cfg, nil
}

func (s *MailStore) SaveMCPConfig(cfg MCPConfig) (MCPConfig, error) {
	norm, err := normalizeMCPConfig(cfg)
	if err != nil {
		return MCPConfig{}, err
	}
	saved := persistedMCPConfig{
		Enabled:      norm.Enabled,
		Port:         norm.Port,
		PIIRedaction: norm.PIIRedaction,
		Permissions:  norm.Permissions,
	}
	raw, err := json.Marshal(saved)
	if err != nil {
		return MCPConfig{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.db.Exec(`INSERT OR REPLACE INTO app_meta (key, value) VALUES (?, ?)`, mcpConfigMetaKey, string(raw)); err != nil {
		return MCPConfig{}, err
	}
	return norm, nil
}

// SetAccountMCPAccessible 单独更新账号的 MCP 读取授权，避免被常规同步 Upsert 意外覆盖。
func (s *MailStore) SetAccountMCPAccessible(accountID string, accessible bool) (Account, error) {
	accID := strings.TrimSpace(accountID)
	if accID == "" {
		return Account{}, errors.New("账号 ID 不能为空")
	}
	s.mu.Lock()
	res, err := s.db.Exec(`UPDATE accounts SET mcp_accessible = ? WHERE id = ?`, boolToInt(accessible), accID)
	s.mu.Unlock()
	if err != nil {
		return Account{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return Account{}, errors.New("未找到指定账号")
	}
	return s.GetAccount(accID)
}

func sanitizeAuditText(s string, maxRunes int) string {
	if maxRunes <= 0 {
		maxRunes = mcpMaxAuditFieldRunes
	}
	var b strings.Builder
	b.Grow(len(s))
	count := 0
	for _, r := range s {
		if unicode.IsControl(r) {
			r = ' '
		}
		if count >= maxRunes {
			b.WriteRune('…')
			break
		}
		b.WriteRune(r)
		count++
	}
	return strings.TrimSpace(b.String())
}

func (s *MailStore) AppendMCPAuditLog(entry MCPAuditLog) error {
	if strings.TrimSpace(entry.ID) == "" {
		var rnd [6]byte
		_, _ = rand.Read(rnd[:])
		entry.ID = fmt.Sprintf("mcp-%d-%s", time.Now().UnixNano(), hex.EncodeToString(rnd[:]))
	}
	if entry.CreatedAt == 0 {
		entry.CreatedAt = time.Now().UnixMilli()
	}
	entry.ClientName = sanitizeAuditText(entry.ClientName, 64)
	entry.Method = sanitizeAuditText(entry.Method, 64)
	entry.ToolName = sanitizeAuditText(entry.ToolName, 64)
	entry.TargetSummary = sanitizeAuditText(redactPIIForMCP(entry.TargetSummary), mcpMaxAuditFieldRunes)
	entry.Reason = sanitizeAuditText(redactPIIForMCP(entry.Reason), 120)
	if entry.Status != "allowed" && entry.Status != "blocked" && entry.Status != "error" {
		entry.Status = "error"
	}
	if entry.LatencyMs < 0 {
		entry.LatencyMs = 0
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`
INSERT INTO mcp_audit_logs (id, created_at, client_name, method, tool_name, target_summary, status, reason, latency_ms)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		entry.ID, entry.CreatedAt, entry.ClientName, entry.Method, entry.ToolName,
		entry.TargetSummary, entry.Status, entry.Reason, entry.LatencyMs,
	)
	if err != nil {
		return err
	}
	// 自动滚动裁剪，仅保留最近 500 条记录
	_, _ = s.db.Exec(`
DELETE FROM mcp_audit_logs
WHERE id NOT IN (
	SELECT id FROM mcp_audit_logs ORDER BY created_at DESC, id DESC LIMIT ?
)`, mcpAuditMaxRows)
	return nil
}

func (s *MailStore) ListMCPAuditLogs(limit int) ([]MCPAuditLog, error) {
	if limit <= 0 {
		limit = mcpAuditDefaultLimit
	}
	if limit > mcpAuditMaxRows {
		limit = mcpAuditMaxRows
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(`
SELECT id, created_at, client_name, method, tool_name, target_summary, status, reason, latency_ms
FROM mcp_audit_logs
ORDER BY created_at DESC, id DESC
LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	logs := make([]MCPAuditLog, 0)
	for rows.Next() {
		var l MCPAuditLog
		if err := rows.Scan(
			&l.ID, &l.CreatedAt, &l.ClientName, &l.Method, &l.ToolName,
			&l.TargetSummary, &l.Status, &l.Reason, &l.LatencyMs,
		); err != nil {
			return nil, err
		}
		logs = append(logs, l)
	}
	return logs, rows.Err()
}

func (s *MailStore) ClearMCPAuditLogs() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`DELETE FROM mcp_audit_logs`)
	return err
}
