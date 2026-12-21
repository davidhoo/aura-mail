package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

const (
	defaultSyncWindowDays = 30
	defaultMaxBodyCacheMB = 200
	// bodyCacheVersion 标识当前正文缓存写入协议：写入前已做多候选唯一归属校验并记录邮件身份指纹。
	bodyCacheVersion = 4
)

// MailStore 封装本地 SQLite + FTS5 四层按需缓存数据库（L0 目录 / L1 滑动窗口元数据 / L2 正文 LRU 缓存 / L3 附件按需缓存）。
// 所有删除/清理方法仅作用于本地缓存，绝不触碰远程邮件服务器。
type MailStore struct {
	mu               sync.Mutex
	db               *sql.DB
	dbPath           string
	attachmentDir    string
	structuralWrites map[string]int // 账号内移动或软删除在途，统计不能在半提交状态落库。
}

func openMailStore(dataDir string) (*MailStore, error) {
	if strings.TrimSpace(dataDir) == "" {
		return nil, errors.New("本地数据目录不能为空")
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, fmt.Errorf("创建本地数据目录失败：%w", err)
	}
	attachmentDir := filepath.Join(dataDir, "attachments")
	if err := os.MkdirAll(attachmentDir, 0o700); err != nil {
		return nil, fmt.Errorf("创建附件缓存目录失败：%w", err)
	}
	dbPath := filepath.Join(dataDir, "aura_mail.db")
	db, err := sql.Open("sqlite", dbPath+"?_pragma=journal_mode(WAL)&_pragma=foreign_keys(ON)&_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, fmt.Errorf("打开本地数据库失败：%w", err)
	}
	db.SetMaxOpenConns(1)

	store := &MailStore{
		db:            db,
		dbPath:        dbPath,
		attachmentDir: attachmentDir,
	}
	if err := store.migrate(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return store, nil
}

func (s *MailStore) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

func (s *MailStore) migrate() error {
	schema := `
CREATE TABLE IF NOT EXISTS accounts (
	id TEXT PRIMARY KEY,
	label TEXT NOT NULL,
	email TEXT NOT NULL,
	display_name TEXT NOT NULL DEFAULT '',
	signature TEXT NOT NULL DEFAULT '',
	provider TEXT NOT NULL,
	endpoint TEXT NOT NULL,
	eas_fallback_endpoint TEXT NOT NULL DEFAULT '',
	smtp_endpoint TEXT NOT NULL DEFAULT '',
	tenant_id TEXT NOT NULL DEFAULT '',
	client_id TEXT NOT NULL DEFAULT '',
	auth_mode TEXT NOT NULL,
	username TEXT NOT NULL DEFAULT '',
	color_dot TEXT NOT NULL DEFAULT 'bg-blue-500',
	sync_window_days INTEGER NOT NULL DEFAULT 30,
	max_body_cache_mb INTEGER NOT NULL DEFAULT 200,
	read_only_mode INTEGER NOT NULL DEFAULT 1,
	paused INTEGER NOT NULL DEFAULT 0,
	mcp_accessible INTEGER NOT NULL DEFAULT 0,
	sync_status TEXT NOT NULL DEFAULT 'idle',
	last_sync_at INTEGER NOT NULL DEFAULT 0,
	last_sync_error TEXT NOT NULL DEFAULT '',
	created_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS folders (
	id TEXT PRIMARY KEY,
	account_id TEXT NOT NULL,
	remote_id TEXT NOT NULL,
	eas_remote_id TEXT NOT NULL DEFAULT '',
	eas_sync_key TEXT NOT NULL DEFAULT '',
	parent_remote_id TEXT NOT NULL DEFAULT '',
	display_name TEXT NOT NULL,
	folder_type TEXT NOT NULL DEFAULT 'custom',
	unread_count INTEGER NOT NULL DEFAULT 0,
	total_count INTEGER NOT NULL DEFAULT 0,
	child_folder_count INTEGER NOT NULL DEFAULT 0,
	next_cursor TEXT NOT NULL DEFAULT '',
	has_more INTEGER NOT NULL DEFAULT 0,
	UNIQUE(account_id, remote_id),
	FOREIGN KEY(account_id) REFERENCES accounts(id) ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS messages (
	id TEXT PRIMARY KEY,
	account_id TEXT NOT NULL,
	folder_id TEXT NOT NULL,
	remote_id TEXT NOT NULL,
	eas_remote_id TEXT NOT NULL DEFAULT '',
	conversation_id TEXT NOT NULL DEFAULT '',
	conversation_guid TEXT NOT NULL DEFAULT '',
	internet_message_id TEXT NOT NULL DEFAULT '',
	normalized_message_id TEXT NOT NULL DEFAULT '',
	subject TEXT NOT NULL DEFAULT '',
	sender_name TEXT NOT NULL DEFAULT '',
	sender_email TEXT NOT NULL DEFAULT '',
	to_json TEXT NOT NULL DEFAULT '[]',
	cc_json TEXT NOT NULL DEFAULT '[]',
	received_at INTEGER NOT NULL DEFAULT 0,
	body_preview TEXT NOT NULL DEFAULT '',
	is_read INTEGER NOT NULL DEFAULT 0,
	has_attachments INTEGER NOT NULL DEFAULT 0,
	local_starred INTEGER NOT NULL DEFAULT 0,
	flag_status TEXT NOT NULL DEFAULT '',
	importance TEXT NOT NULL DEFAULT 'normal',
	last_verb TEXT NOT NULL DEFAULT '',
	categories_json TEXT NOT NULL DEFAULT '[]',
	meeting_json TEXT NOT NULL DEFAULT '',
	local_archived INTEGER NOT NULL DEFAULT 0,
	local_snoozed_until TEXT NOT NULL DEFAULT '',
	body_cached INTEGER NOT NULL DEFAULT 0,
	is_automated INTEGER NOT NULL DEFAULT 0,
	source TEXT NOT NULL DEFAULT 'local',
	UNIQUE(account_id, remote_id),
	FOREIGN KEY(account_id) REFERENCES accounts(id) ON DELETE CASCADE,
	FOREIGN KEY(folder_id) REFERENCES folders(id) ON DELETE CASCADE
);

CREATE INDEX IF NOT EXISTS idx_messages_account_folder_time
	ON messages(account_id, folder_id, received_at DESC);
CREATE INDEX IF NOT EXISTS idx_messages_account_received
	ON messages(account_id, received_at DESC);
CREATE INDEX IF NOT EXISTS idx_messages_folder_id
	ON messages(folder_id);
CREATE INDEX IF NOT EXISTS idx_messages_received_at
	ON messages(received_at DESC);

CREATE TABLE IF NOT EXISTS message_bodies (
	message_id TEXT PRIMARY KEY,
	body_type TEXT NOT NULL DEFAULT 'text',
	body_html TEXT NOT NULL DEFAULT '',
	body_text TEXT NOT NULL DEFAULT '',
	bcc_json TEXT NOT NULL DEFAULT '[]',
	byte_size INTEGER NOT NULL DEFAULT 0,
	last_accessed_at INTEGER NOT NULL DEFAULT 0,
	cache_version INTEGER NOT NULL DEFAULT 0,
	origin_fingerprint TEXT NOT NULL DEFAULT '',
	recipients_checked_at INTEGER NOT NULL DEFAULT 0,
	FOREIGN KEY(message_id) REFERENCES messages(id) ON DELETE CASCADE
);

CREATE INDEX IF NOT EXISTS idx_message_bodies_lru
	ON message_bodies(last_accessed_at ASC);

CREATE TABLE IF NOT EXISTS attachments (
	id TEXT PRIMARY KEY,
	message_id TEXT NOT NULL,
	remote_id TEXT NOT NULL,
	name TEXT NOT NULL,
	content_type TEXT NOT NULL DEFAULT 'application/octet-stream',
	size_bytes INTEGER NOT NULL DEFAULT 0,
	is_inline INTEGER NOT NULL DEFAULT 0,
	content_id TEXT NOT NULL DEFAULT '',
	content_location TEXT NOT NULL DEFAULT '',
	local_path TEXT NOT NULL DEFAULT '',
	UNIQUE(message_id, remote_id),
	FOREIGN KEY(message_id) REFERENCES messages(id) ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS local_drafts (
	id TEXT PRIMARY KEY,
	account_id TEXT NOT NULL DEFAULT '',
	reply_to_message_id TEXT NOT NULL DEFAULT '',
	to_addr TEXT NOT NULL DEFAULT '',
	cc_addr TEXT NOT NULL DEFAULT '',
	bcc_addr TEXT NOT NULL DEFAULT '',
	subject TEXT NOT NULL DEFAULT '',
	body TEXT NOT NULL DEFAULT '',
	remote_id TEXT NOT NULL DEFAULT '',
	synced_to_server INTEGER NOT NULL DEFAULT 0,
	source TEXT NOT NULL DEFAULT 'user',
	source_agent TEXT NOT NULL DEFAULT '',
	updated_at INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS eas_pending_mappings (
	account_id TEXT NOT NULL,
	folder_id TEXT NOT NULL,
	fp_key TEXT NOT NULL,
	eas_remote_id TEXT NOT NULL,
	sync_generation INTEGER NOT NULL DEFAULT 1,
	updated_at INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY(account_id, folder_id, fp_key, eas_remote_id)
);

CREATE TABLE IF NOT EXISTS app_meta (
	key TEXT PRIMARY KEY,
	value TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS contact_profiles (
	email TEXT PRIMARY KEY,
	display_name TEXT NOT NULL DEFAULT '',
	title TEXT NOT NULL DEFAULT '',
	department TEXT NOT NULL DEFAULT '',
	company TEXT NOT NULL DEFAULT '',
	office TEXT NOT NULL DEFAULT '',
	phone TEXT NOT NULL DEFAULT '',
	mobile_phone TEXT NOT NULL DEFAULT '',
	avatar_data_url TEXT NOT NULL DEFAULT '',
	has_photo INTEGER NOT NULL DEFAULT 0,
	updated_at INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS category_presets (
	account_id TEXT NOT NULL,
	name TEXT NOT NULL,
	color TEXT NOT NULL DEFAULT 'blue',
	PRIMARY KEY(account_id, name)
);

CREATE TABLE IF NOT EXISTS message_ai_meta (
	message_id TEXT PRIMARY KEY,
	category TEXT NOT NULL DEFAULT '',
	intent_label TEXT NOT NULL DEFAULT '',
	priority TEXT NOT NULL DEFAULT 'medium',
	confidence INTEGER NOT NULL DEFAULT 0,
	reason TEXT NOT NULL DEFAULT '',
	sensitive_hr INTEGER NOT NULL DEFAULT 0,
	one_line_ask TEXT NOT NULL DEFAULT '',
	summary_points_json TEXT NOT NULL DEFAULT '[]',
	deadline TEXT NOT NULL DEFAULT '',
	extracted_action_json TEXT NOT NULL DEFAULT '',
	intent_replies_json TEXT NOT NULL DEFAULT '[]',
	decision_model TEXT NOT NULL DEFAULT '',
	summary_model TEXT NOT NULL DEFAULT '',
	decided_at INTEGER NOT NULL DEFAULT 0,
	summarized_at INTEGER NOT NULL DEFAULT 0,
	FOREIGN KEY(message_id) REFERENCES messages(id) ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS pending_status_writes (
	message_id TEXT NOT NULL,
	account_id TEXT NOT NULL,
	field TEXT NOT NULL,
	payload_json TEXT NOT NULL,
	revision INTEGER NOT NULL DEFAULT 1,
	attempts INTEGER NOT NULL DEFAULT 0,
	next_retry_at INTEGER NOT NULL DEFAULT 0,
	last_error TEXT NOT NULL DEFAULT '',
	updated_at INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY(message_id, field),
	FOREIGN KEY(account_id) REFERENCES accounts(id) ON DELETE CASCADE,
	FOREIGN KEY(message_id) REFERENCES messages(id) ON DELETE CASCADE
);

CREATE INDEX IF NOT EXISTS idx_pending_status_writes_due
	ON pending_status_writes(account_id, next_retry_at ASC, updated_at ASC);

CREATE TABLE IF NOT EXISTS mcp_audit_logs (
	id TEXT PRIMARY KEY,
	created_at INTEGER NOT NULL,
	client_name TEXT NOT NULL DEFAULT '',
	method TEXT NOT NULL DEFAULT '',
	tool_name TEXT NOT NULL DEFAULT '',
	target_summary TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL,
	reason TEXT NOT NULL DEFAULT '',
	latency_ms INTEGER NOT NULL DEFAULT 0
);

CREATE INDEX IF NOT EXISTS idx_mcp_audit_logs_created
	ON mcp_audit_logs(created_at DESC);

CREATE VIRTUAL TABLE IF NOT EXISTS messages_fts USING fts5(
	message_id UNINDEXED,
	account_id UNINDEXED,
	subject,
	sender_name,
	sender_email,
	body_preview,
	body_text
);
`
	if _, err := s.db.Exec(schema); err != nil {
		return fmt.Errorf("初始化本地数据库表结构失败：%w", err)
	}
	// 向后兼容已有 SQLite：补齐多级文件夹树、账号签名与草稿服务端同步所需列
	_, _ = s.db.Exec(`ALTER TABLE folders ADD COLUMN parent_remote_id TEXT NOT NULL DEFAULT ''`)
	_, _ = s.db.Exec(`ALTER TABLE local_drafts ADD COLUMN bcc_addr TEXT NOT NULL DEFAULT ''`)
	_, _ = s.db.Exec(`ALTER TABLE local_drafts ADD COLUMN attachments_json TEXT NOT NULL DEFAULT '[]'`)
	_, _ = s.db.Exec(`ALTER TABLE message_bodies ADD COLUMN recipients_checked_at INTEGER NOT NULL DEFAULT 0`)
	_, _ = s.db.Exec(`ALTER TABLE message_bodies ADD COLUMN bcc_json TEXT NOT NULL DEFAULT '[]'`)
	_, _ = s.db.Exec(`ALTER TABLE message_bodies ADD COLUMN cache_version INTEGER NOT NULL DEFAULT 0`)
	_, _ = s.db.Exec(`ALTER TABLE message_bodies ADD COLUMN origin_fingerprint TEXT NOT NULL DEFAULT ''`)
	_, _ = s.db.Exec(`ALTER TABLE local_drafts ADD COLUMN remote_id TEXT NOT NULL DEFAULT ''`)
	_, _ = s.db.Exec(`ALTER TABLE local_drafts ADD COLUMN synced_to_server INTEGER NOT NULL DEFAULT 0`)
	_, _ = s.db.Exec(`ALTER TABLE messages ADD COLUMN is_automated INTEGER NOT NULL DEFAULT 0`)
	_, _ = s.db.Exec(`ALTER TABLE folders ADD COLUMN child_folder_count INTEGER NOT NULL DEFAULT 0`)
	_, _ = s.db.Exec(`ALTER TABLE accounts ADD COLUMN signature TEXT NOT NULL DEFAULT ''`)
	_, _ = s.db.Exec(`ALTER TABLE accounts ADD COLUMN paused INTEGER NOT NULL DEFAULT 0`)
	_, _ = s.db.Exec(`ALTER TABLE accounts ADD COLUMN eas_fallback_endpoint TEXT NOT NULL DEFAULT ''`)
	_, _ = s.db.Exec(`ALTER TABLE accounts ADD COLUMN smtp_endpoint TEXT NOT NULL DEFAULT ''`)
	_, _ = s.db.Exec(`ALTER TABLE folders ADD COLUMN eas_remote_id TEXT NOT NULL DEFAULT ''`)
	_, _ = s.db.Exec(`ALTER TABLE folders ADD COLUMN eas_sync_key TEXT NOT NULL DEFAULT ''`)
	_, _ = s.db.Exec(`ALTER TABLE messages ADD COLUMN eas_remote_id TEXT NOT NULL DEFAULT ''`)
	_, _ = s.db.Exec(`ALTER TABLE messages ADD COLUMN conversation_guid TEXT NOT NULL DEFAULT ''`)
	if err := ensureTableColumn(s.db, "messages", "normalized_message_id", "TEXT NOT NULL DEFAULT ''"); err != nil {
		return err
	}
	if err := ensureTableColumn(s.db, "accounts", "mcp_accessible", "INTEGER NOT NULL DEFAULT 0"); err != nil {
		return err
	}
	if err := ensureTableColumn(s.db, "local_drafts", "source", "TEXT NOT NULL DEFAULT 'user'"); err != nil {
		return err
	}
	if err := ensureTableColumn(s.db, "local_drafts", "source_agent", "TEXT NOT NULL DEFAULT ''"); err != nil {
		return err
	}
	if err := ensureTableColumn(s.db, "eas_pending_mappings", "sync_generation", "INTEGER NOT NULL DEFAULT 1"); err != nil {
		return err
	}
	if err := ensureTableColumn(s.db, "messages", "read_state_revision", "INTEGER NOT NULL DEFAULT 0"); err != nil {
		return err
	}
	// 同一邮件重建后也不能重用读态版本；同步和本地写使用同一个 SQLite 修订号。
	if _, err := s.db.Exec(`
	INSERT OR IGNORE INTO app_meta(key,value) VALUES ('read_state_revision','0');
	CREATE TRIGGER IF NOT EXISTS messages_read_revision_insert AFTER INSERT ON messages BEGIN
		UPDATE app_meta SET value=CAST(value AS INTEGER)+1 WHERE key='read_state_revision';
		UPDATE messages SET read_state_revision=(SELECT value FROM app_meta WHERE key='read_state_revision') WHERE id=NEW.id;
	END;
	CREATE TRIGGER IF NOT EXISTS messages_read_revision_update AFTER UPDATE OF is_read ON messages WHEN NEW.is_read != OLD.is_read BEGIN
		UPDATE app_meta SET value=CAST(value AS INTEGER)+1 WHERE key='read_state_revision';
		UPDATE messages SET read_state_revision=(SELECT value FROM app_meta WHERE key='read_state_revision') WHERE id=NEW.id;
	END;`); err != nil {
		return err
	}
	if err := ensureTableColumn(s.db, "messages", "read_intent_ver", "INTEGER NOT NULL DEFAULT 0"); err != nil {
		return err
	}
	if err := ensureTableColumn(s.db, "messages", "count_remote_absent", "INTEGER NOT NULL DEFAULT 0"); err != nil {
		return err
	}
	if err := ensureTableColumn(s.db, "messages", "read_local_only", "INTEGER NOT NULL DEFAULT 0"); err != nil {
		return err
	}
	if err := ensureTableColumn(s.db, "messages", "read_ack_ns", "INTEGER NOT NULL DEFAULT 0"); err != nil {
		return err
	}
	if err := ensureTableColumn(s.db, "folders", "counts_observed_ns", "INTEGER NOT NULL DEFAULT 0"); err != nil {
		return err
	}
	if err := ensureTableColumn(s.db, "folders", "counts_source", "TEXT NOT NULL DEFAULT ''"); err != nil {
		return err
	}
	if err := ensureTableColumn(s.db, "folders", "server_unread_count", "INTEGER NOT NULL DEFAULT -1"); err != nil {
		return err
	}
	if _, err := s.db.Exec(`
DELETE FROM eas_pending_mappings
WHERE NOT EXISTS (SELECT 1 FROM folders f JOIN accounts a ON a.id = f.account_id
 WHERE f.id = eas_pending_mappings.folder_id AND f.account_id = eas_pending_mappings.account_id)`); err != nil {
		return fmt.Errorf("清理孤立待核验 EAS 映射失败：%w", err)
	}
	// 代次键含 NUL，按完整键比较，避免 SQLite 文本长度在分隔符处截断。
	if _, err := s.db.Exec(`DELETE FROM app_meta WHERE key GLOB 'eas_gen:*'
AND key NOT IN (SELECT 'eas_gen:' || f.account_id || char(0) || f.id FROM folders f JOIN accounts a ON a.id=f.account_id)`); err != nil {
		return fmt.Errorf("清理孤立 EAS 代次键失败：%w", err)
	}
	// 老库的候选可能早于目录计数器，下一次分配必须高于现存候选代次。
	if _, err := s.db.Exec(`INSERT INTO app_meta(key,value)
SELECT 'eas_gen:' || account_id || char(0) || folder_id, MAX(sync_generation)
FROM eas_pending_mappings GROUP BY account_id,folder_id
ON CONFLICT(key) DO UPDATE SET value=excluded.value WHERE CAST(app_meta.value AS INTEGER)<CAST(excluded.value AS INTEGER)`); err != nil {
		return fmt.Errorf("补齐 EAS 目录代次失败：%w", err)
	}
	_, _ = s.db.Exec(`ALTER TABLE messages ADD COLUMN source TEXT NOT NULL DEFAULT 'local'`)
	_, _ = s.db.Exec(`ALTER TABLE messages ADD COLUMN flag_status TEXT NOT NULL DEFAULT ''`)
	_, _ = s.db.Exec(`ALTER TABLE messages ADD COLUMN importance TEXT NOT NULL DEFAULT 'normal'`)
	_, _ = s.db.Exec(`ALTER TABLE messages ADD COLUMN last_verb TEXT NOT NULL DEFAULT ''`)
	_, _ = s.db.Exec(`ALTER TABLE messages ADD COLUMN categories_json TEXT NOT NULL DEFAULT '[]'`)
	_, _ = s.db.Exec(`ALTER TABLE messages ADD COLUMN meeting_json TEXT NOT NULL DEFAULT ''`)
	_, _ = s.db.Exec(`ALTER TABLE attachments ADD COLUMN content_location TEXT NOT NULL DEFAULT ''`)
	_, _ = s.db.Exec(`CREATE INDEX IF NOT EXISTS idx_messages_account_eas_remote ON messages(account_id, eas_remote_id)`)
	if _, err := s.db.Exec(`CREATE INDEX IF NOT EXISTS idx_messages_account_norm_mid ON messages(account_id, normalized_message_id)`); err != nil {
		return fmt.Errorf("创建 normalized_message_id 索引失败：%w", err)
	}
	_, _ = s.db.Exec(`CREATE INDEX IF NOT EXISTS idx_messages_account_conv_guid ON messages(account_id, conversation_guid, received_at)`)
	_, _ = s.db.Exec(`CREATE INDEX IF NOT EXISTS idx_messages_account_folder_eas_remote ON messages(account_id, folder_id, eas_remote_id)`)

	// 为历史已缓存邮件补齐 16 字节归一化 conversation_guid，确保后续 EWS/EAS 跨协议 0 重复对齐
	s.backfillConversationGUIDs()
	// 为历史邮件一次性回填规范化 normalized_message_id 索引列（处理含制表符/空白的 Message-ID）
	if err := s.backfillNormalizedMessageIDs(); err != nil {
		return err
	}
	// 清理双通道（EWS/EAS）历史交叉拉取导致的同邮件同文件名同大小重复附件记录
	s.dedupAttachments()
	// 修复历史因 EAS ServerId 复用/映射碰撞写错的正文与附件缓存（重新打开时自动失效并重取）
	if err := s.repairLegacyBodyCache(); err != nil {
		return err
	}
	// 冲突/重复的 EAS ServerId 映射：清空映射并按内容指纹重新匹配，同时失效受影响邮件的本地正文缓存
	if err := s.repairEASRemoteIDCollisions(); err != nil {
		return err
	}

	// 一次性迁移：从早期“全局强制只读阶段”过渡到“用户可控写操作阶段”，默认解锁已有账号以便手动测试，之后用户仍可在设置里随时单独上锁。
	var migrated string
	if err := s.db.QueryRow(`SELECT value FROM app_meta WHERE key = 'migration_v2_unlock_write'`).Scan(&migrated); errors.Is(err, sql.ErrNoRows) {
		_, _ = s.db.Exec(`UPDATE accounts SET read_only_mode = 0`)
		_, _ = s.db.Exec(`INSERT OR REPLACE INTO app_meta (key, value) VALUES ('migration_v2_unlock_write', '1')`)
	}
	return nil
}

// ---- 账号管理 ----

func (s *MailStore) UpsertAccount(acc Account) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if acc.SyncWindowDays <= 0 {
		acc.SyncWindowDays = defaultSyncWindowDays
	}
	if acc.MaxBodyCacheMB <= 0 {
		acc.MaxBodyCacheMB = defaultMaxBodyCacheMB
	}
	if acc.CreatedAt == 0 {
		acc.CreatedAt = time.Now().UnixMilli()
	}
	if acc.SyncStatus == "" {
		acc.SyncStatus = "idle"
	}
	if acc.ColorDot == "" {
		acc.ColorDot = "bg-blue-500"
	}
	_, err := s.db.Exec(`
INSERT INTO accounts (
	id, label, email, display_name, signature, provider, endpoint, eas_fallback_endpoint, smtp_endpoint, tenant_id, client_id,
	auth_mode, username, color_dot, sync_window_days, max_body_cache_mb,
	read_only_mode, paused, mcp_accessible, sync_status, last_sync_at, last_sync_error, created_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(id) DO UPDATE SET
	label = excluded.label,
	email = excluded.email,
	display_name = excluded.display_name,
	signature = excluded.signature,
	provider = excluded.provider,
	endpoint = excluded.endpoint,
	eas_fallback_endpoint = excluded.eas_fallback_endpoint,
	smtp_endpoint = excluded.smtp_endpoint,
	tenant_id = excluded.tenant_id,
	client_id = excluded.client_id,
	auth_mode = excluded.auth_mode,
	username = excluded.username,
	color_dot = excluded.color_dot,
	sync_window_days = excluded.sync_window_days,
	max_body_cache_mb = excluded.max_body_cache_mb,
	read_only_mode = excluded.read_only_mode,
	paused = excluded.paused,
	sync_status = excluded.sync_status,
	last_sync_at = excluded.last_sync_at,
	last_sync_error = excluded.last_sync_error
`,
		acc.ID, acc.Label, acc.Email, acc.DisplayName, acc.Signature, string(acc.Provider),
		acc.Endpoint, acc.EASFallbackEndpoint, acc.SMTPEndpoint, acc.TenantID, acc.ClientID, acc.AuthMode, acc.Username,
		acc.ColorDot, acc.SyncWindowDays, acc.MaxBodyCacheMB,
		boolToInt(acc.ReadOnlyMode), boolToInt(acc.Paused), boolToInt(acc.MCPAccessible), acc.SyncStatus, acc.LastSyncAt,
		acc.LastSyncError, acc.CreatedAt,
	)
	return err
}

func (s *MailStore) ListAccounts() ([]Account, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(`
SELECT id, label, email, display_name, signature, provider, endpoint, eas_fallback_endpoint, smtp_endpoint, tenant_id, client_id,
	auth_mode, username, color_dot, sync_window_days, max_body_cache_mb,
	read_only_mode, paused, mcp_accessible, sync_status, last_sync_at, last_sync_error, created_at
FROM accounts ORDER BY created_at ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	accounts := make([]Account, 0)
	for rows.Next() {
		acc, err := scanAccount(rows)
		if err != nil {
			return nil, err
		}
		accounts = append(accounts, acc)
	}
	return accounts, rows.Err()
}

func (s *MailStore) GetAccount(id string) (Account, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	row := s.db.QueryRow(`
SELECT id, label, email, display_name, signature, provider, endpoint, eas_fallback_endpoint, smtp_endpoint, tenant_id, client_id,
	auth_mode, username, color_dot, sync_window_days, max_body_cache_mb,
	read_only_mode, paused, mcp_accessible, sync_status, last_sync_at, last_sync_error, created_at
FROM accounts WHERE id = ?`, id)
	acc, err := scanAccount(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Account{}, fmt.Errorf("未找到账号 %s", id)
	}
	return acc, err
}

func (s *MailStore) UpdateAccountSyncStatus(id, status, errMsg string, syncedAt int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if syncedAt > 0 {
		_, err := s.db.Exec(`UPDATE accounts SET sync_status = ?, last_sync_error = ?, last_sync_at = ? WHERE id = ?`,
			status, errMsg, syncedAt, id)
		return err
	}
	_, err := s.db.Exec(`UPDATE accounts SET sync_status = ?, last_sync_error = ? WHERE id = ?`,
		status, errMsg, id)
	return err
}

func (s *MailStore) UpdateAccountSyncPolicy(accountID string, syncWindowDays, maxBodyCacheMB int) (Account, error) {
	if syncWindowDays < 1 {
		syncWindowDays = defaultSyncWindowDays
	}
	if maxBodyCacheMB < 10 {
		maxBodyCacheMB = 10
	}
	s.mu.Lock()
	_, err := s.db.Exec(`UPDATE accounts SET sync_window_days = ?, max_body_cache_mb = ? WHERE id = ?`,
		syncWindowDays, maxBodyCacheMB, accountID)
	s.mu.Unlock()
	if err != nil {
		return Account{}, err
	}
	_ = s.EnforceBodyCacheLRU(maxBodyCacheMB)
	return s.GetAccount(accountID)
}

func (s *MailStore) UpdateAccountProfile(accountID, label, displayName, signature string, readOnlyMode bool) (Account, error) {
	s.mu.Lock()
	_, err := s.db.Exec(`UPDATE accounts SET label = ?, display_name = ?, signature = ?, read_only_mode = ? WHERE id = ?`,
		strings.TrimSpace(label), strings.TrimSpace(displayName), signature, boolToInt(readOnlyMode), accountID)
	s.mu.Unlock()
	if err != nil {
		return Account{}, err
	}
	return s.GetAccount(accountID)
}

// SetAccountPaused 暂停或恢复指定邮箱账号（保留全部本地缓存与钥匙串凭据，随时可恢复）。
func (s *MailStore) SetAccountPaused(accountID string, paused bool) (Account, error) {
	s.mu.Lock()
	var err error
	if paused {
		_, err = s.db.Exec(`UPDATE accounts SET paused = 1, sync_status = 'idle', last_sync_error = '' WHERE id = ?`, accountID)
	} else {
		_, err = s.db.Exec(`UPDATE accounts SET paused = 0 WHERE id = ?`, accountID)
	}
	s.mu.Unlock()
	if err != nil {
		return Account{}, err
	}
	return s.GetAccount(accountID)
}

// UpdateAccountEASFallback 为 EWS 账号绑定或解绑外网免 VPN ActiveSync 备用地址。
func (s *MailStore) UpdateAccountEASFallback(accountID, easEndpoint string) (Account, error) {
	s.mu.Lock()
	_, err := s.db.Exec(`UPDATE accounts SET eas_fallback_endpoint = ? WHERE id = ?`, strings.TrimSpace(easEndpoint), accountID)
	s.mu.Unlock()
	if err != nil {
		return Account{}, err
	}
	return s.GetAccount(accountID)
}

// DeleteMessageLocal 仅从本地 SQLite 与索引移除某封已被服务端移入废纸篓的邮件记录。
func (s *MailStore) DeleteMessageLocal(messageID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.db.Exec(`DELETE FROM messages_fts WHERE message_id = ?`, messageID); err != nil {
		return err
	}
	_, err := s.db.Exec(`DELETE FROM messages WHERE id = ?`, messageID)
	return err
}

// DeleteDraftMessageByRemoteID 删除本地消息索引中指定账号某条服务器草稿的记录（发送后清理草稿索引，避免草稿残留）。
func (s *MailStore) DeleteDraftMessageByRemoteID(accountID, remoteID string) error {
	accID := strings.TrimSpace(accountID)
	rid := strings.TrimSpace(remoteID)
	if accID == "" || rid == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.db.Exec(`DELETE FROM messages_fts WHERE message_id IN (SELECT id FROM messages WHERE account_id = ? AND remote_id = ?)`, accID, rid); err != nil {
		return err
	}
	_, err := s.db.Exec(`DELETE FROM messages WHERE account_id = ? AND remote_id = ?`, accID, rid)
	return err
}

// MoveMessageLocal 更新本地邮件归属文件夹与新 remote_id，同时保留已缓存的正文、附件与本地标记。
func (s *MailStore) MoveMessageLocal(messageID, targetFolderID, newRemoteID string) error {
	return s.MoveMessageLocalDual(messageID, targetFolderID, newRemoteID, false)
}

// MoveMessageLocalDual 按当前通道安全更新本地邮件归属文件夹与对应协议远端 ID（走 EAS 时绝不覆盖已有 EWS remote_id）。
func (s *MailStore) MoveMessageLocalDual(messageID, targetFolderID, newRemoteID string, viaEAS bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	newRemoteID = strings.TrimSpace(newRemoteID)
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	m, err := readMessageSummary(tx, messageID)
	if err != nil {
		return err
	}
	source := m.FolderID
	if source != targetFolderID {
		var owner string
		if err := tx.QueryRow("SELECT account_id FROM folders WHERE id=?", targetFolderID).Scan(&owner); err != nil {
			return err
		}
		if owner != m.AccountID {
			return errors.New("不能跨账号移动邮件")
		}
		// 往返移动也会使在途探测失效。仅删除涉及的指纹，保留同目录其他组。
		for _, fld := range []string{source, targetFolderID} {
			m.FolderID = fld
			if _, err := tx.Exec(`DELETE FROM eas_pending_mappings WHERE account_id=? AND folder_id=? AND fp_key=?`, m.AccountID, fld, easPendingFingerprintKey(m)); err != nil {
				return err
			}
		}
		m.EASRemoteID = ""
		// 旧记录可能把源 ServerId 存在 remote_id，改用本地唯一键，禁止兼容分支回退到源目录。
		if strings.HasPrefix(m.RemoteID, "eas:") || (!strings.HasPrefix(m.RemoteID, "imap:") && easMessageRemoteID(MessageSummary{RemoteID: m.RemoteID}) != "") {
			m.RemoteID = easPendingFingerprintKey(m) + "#" + messageLocalID(m.AccountID, m.ID)
		}
	}
	if viaEAS {
		m.EASRemoteID = newRemoteID
		if newRemoteID != "" {
			if _, err := tx.Exec(`UPDATE messages SET eas_remote_id = ''
WHERE account_id = ? AND folder_id = ? AND eas_remote_id = ? AND id != ?`,
				m.AccountID, targetFolderID, newRemoteID, messageID); err != nil {
				return err
			}
		}
	} else if newRemoteID != "" {
		m.RemoteID = newRemoteID
	}
	if _, err := tx.Exec(`UPDATE messages SET folder_id=?,remote_id=?,eas_remote_id=?,local_archived=0 WHERE id=?`, targetFolderID, m.RemoteID, m.EASRemoteID, messageID); err != nil {
		return err
	}
	return tx.Commit()
}

// RenameFolderLocal 更新本地文件夹显示名称。
func (s *MailStore) RenameFolderLocal(folderID, newName string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`UPDATE folders SET display_name = ? WHERE id = ?`, strings.TrimSpace(newName), folderID)
	return err
}

// DeleteFolderLocal 删除本地文件夹及其下缓存记录（级联外键清理 messages，先清 FTS 与待核验表）。
func (s *MailStore) DeleteFolderLocal(folderID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var accID string
	_ = tx.QueryRow(`SELECT account_id FROM folders WHERE id = ?`, folderID).Scan(&accID)
	if _, err := tx.Exec(`DELETE FROM messages_fts WHERE message_id IN (SELECT id FROM messages WHERE folder_id = ?)`, folderID); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM eas_pending_mappings WHERE folder_id = ?`, folderID); err != nil {
		return err
	}
	if accID != "" {
		if _, err := tx.Exec(`DELETE FROM app_meta WHERE key = ?`, easFolderGenMetaKey(accID, folderID)); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`DELETE FROM folders WHERE id = ?`, folderID); err != nil {
		return err
	}
	return tx.Commit()
}

// AdjustFolderUnreadDelta 按增量调整本地文件夹未读计数（保证不小于 0）。
func (s *MailStore) AdjustFolderUnreadDelta(folderID string, delta int) {
	if folderID == "" || delta == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, _ = s.db.Exec(`UPDATE folders SET unread_count = MAX(0, unread_count + ?) WHERE id = ?`, delta, folderID)
}

// RecalculateFolderUnreadCount 仅在协议成功对账过该目录之后调用。来源判断和写入在同一 SQL 中执行，
// 避免双通道切换时把新写入的权威统计，或旧库来源未知的统计，覆盖为窗口值。
func (s *MailStore) RecalculateFolderUnreadCount(folderID string) bool {
	return s.updateWindowUnreadCount(folderID, false)
}

// HealFolderUnreadCountIfComplete 启动时只修已知的窗口估算。旧 EWS 目录即便缓存行数等于远端总数，
// 也不能证明是同一组邮件；必须等新的远端观测。保留已有总数。
func (s *MailStore) HealFolderUnreadCountIfComplete(folderID string) bool {
	return s.updateWindowUnreadCount(folderID, true)
}

func (s *MailStore) updateWindowUnreadCount(folderID string, heal bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.Exec(`
WITH local AS MATERIALIZED (
	SELECT COUNT(*) AS total,
	       COUNT(*) FILTER (WHERE local_archived = 0) AS visible,
	       COUNT(*) FILTER (WHERE local_archived = 0 AND is_read = 0) AS unread
	FROM messages WHERE folder_id = ? AND source != 'remote-search'
)
UPDATE folders AS f
SET unread_count = local.unread,
    total_count = CASE WHEN ? THEN f.total_count ELSE local.visible END,
    counts_source = 'window'
FROM local
WHERE f.id = ? AND f.server_unread_count < 0 AND f.counts_source != 'authoritative'
  AND EXISTS (SELECT 1 FROM accounts a WHERE a.id = f.account_id
              AND (a.provider = ? OR (a.provider = ? AND f.counts_source = 'window')))
  AND (NOT ? OR (f.counts_source = 'window' AND f.has_more = 0 AND local.total >= f.total_count))
  AND (f.unread_count != local.unread OR (NOT ? AND f.total_count != local.visible))`,
		folderID, heal, folderID, ProviderExchangeEAS, ProviderExchangeEWS, heal, heal)
	if err != nil {
		return false
	}
	n, err := res.RowsAffected()
	return err == nil && n > 0
}

// CountLocalFolderMessages 统计指定目录中正常同步下来的连续邮件数（不含零散远端历史搜索缓存）。
func (s *MailStore) CountLocalFolderMessages(folderID string) int {
	if strings.TrimSpace(folderID) == "" {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var cnt int
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE folder_id = ? AND source != 'remote-search'`, folderID).Scan(&cnt)
	return cnt
}

// GetInboxUnreadCount 统计所有未暂停账号主收件箱的当前未读邮件总数，用于驱动 macOS Dock 红点。
// 与前端 computeInboxUnreadBadge 保持完全一致口径：每条记录先钳制非负再汇总。
func (s *MailStore) GetInboxUnreadCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	var total int
	_ = s.db.QueryRow(`
SELECT COALESCE(SUM(MAX(0, f.unread_count)), 0)
FROM folders f
JOIN accounts a ON a.id = f.account_id
WHERE f.folder_type = 'inbox' AND a.paused = 0
`).Scan(&total)
	if total < 0 {
		return 0
	}
	return total
}

// ListConversationMessages 返回同一会话下的往来邮件列表（优先按归一化 16 字节 conversation_guid 匹配，
// 兼容 EWS/EAS 跨协议会话，自动过滤废纸篓副本并对「自己发给自己」同时落在收件箱与已发送的重复副本去重）。
func (s *MailStore) ListConversationMessages(accountID, conversationID string, preferredMessageID ...string) ([]MessageSummary, error) {
	if strings.TrimSpace(conversationID) == "" {
		return []MessageSummary{}, nil
	}
	prefID := ""
	if len(preferredMessageID) > 0 {
		prefID = strings.TrimSpace(preferredMessageID[0])
	}
	convGUID := extractConversationGUID(conversationID)
	s.mu.Lock()
	defer s.mu.Unlock()
	var (
		rows *sql.Rows
		err  error
	)
	if convGUID != "" {
		rows, err = s.db.Query(`
SELECT m.id, m.account_id, m.folder_id, m.remote_id, m.eas_remote_id, m.conversation_id, m.conversation_guid, m.internet_message_id,
	m.subject, m.sender_name, m.sender_email, m.to_json, m.cc_json, m.received_at,
	m.body_preview, m.is_read, m.has_attachments, m.local_starred, m.flag_status, m.importance, m.last_verb, m.categories_json, m.meeting_json, m.local_archived,
	m.local_snoozed_until, m.body_cached, f.folder_type
FROM messages m
JOIN folders f ON f.id = m.folder_id
WHERE m.account_id = ? AND (m.conversation_guid = ? OR m.conversation_id = ?)
ORDER BY m.received_at ASC
LIMIT 40`, accountID, convGUID, conversationID)
	} else {
		rows, err = s.db.Query(`
SELECT m.id, m.account_id, m.folder_id, m.remote_id, m.eas_remote_id, m.conversation_id, m.conversation_guid, m.internet_message_id,
	m.subject, m.sender_name, m.sender_email, m.to_json, m.cc_json, m.received_at,
	m.body_preview, m.is_read, m.has_attachments, m.local_starred, m.flag_status, m.importance, m.last_verb, m.categories_json, m.meeting_json, m.local_archived,
	m.local_snoozed_until, m.body_cached, f.folder_type
FROM messages m
JOIN folders f ON f.id = m.folder_id
WHERE m.account_id = ? AND m.conversation_id = ?
ORDER BY m.received_at ASC
LIMIT 40`, accountID, conversationID)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	type threadItem struct {
		msg        MessageSummary
		folderType string
	}
	raw := make([]threadItem, 0)
	for rows.Next() {
		var m MessageSummary
		var toJSON, ccJSON, catsJSON, meetingJSON, folderType string
		var isRead, hasAtt, starred, archived, bodyCached int
		if err := rows.Scan(
			&m.ID, &m.AccountID, &m.FolderID, &m.RemoteID, &m.EASRemoteID, &m.ConversationID, &m.ConversationGUID, &m.InternetMessageID,
			&m.Subject, &m.SenderName, &m.SenderEmail, &toJSON, &ccJSON, &m.ReceivedAt,
			&m.BodyPreview, &isRead, &hasAtt, &starred, &m.FlagStatus, &m.Importance, &m.LastVerb, &catsJSON, &meetingJSON, &archived, &m.LocalSnoozedUntil, &bodyCached, &folderType,
		); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(toJSON), &m.To)
		_ = json.Unmarshal([]byte(ccJSON), &m.Cc)
		_ = json.Unmarshal([]byte(catsJSON), &m.Categories)
		if strings.TrimSpace(meetingJSON) != "" {
			var mt MeetingInfo
			if json.Unmarshal([]byte(meetingJSON), &mt) == nil && mt.MessageType != "" {
				m.Meeting = &mt
			}
		}
		m.To = nonNilAddresses(m.To)
		m.IsRead = isRead != 0
		m.HasAttachments = hasAtt != 0
		m.LocalStarred = starred != 0
		m.LocalArchived = archived != 0
		m.BodyCached = bodyCached != 0
		m.Source = "local"
		// 过滤废纸篓/垃圾箱的副本（当前正在查看的邮件本身除外）
		if (folderType == "deleted" || folderType == "junk") && m.ID != prefID {
			continue
		}
		raw = append(raw, threadItem{msg: m, folderType: folderType})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// 优先级打分：当前查看邮件 > 收件箱 > 普通文件夹 > 已发送 > 其他；同级优先已缓存正文
	rankOf := func(it threadItem) int {
		score := 0
		if prefID != "" && it.msg.ID == prefID {
			score += 1000
		}
		switch it.folderType {
		case "inbox":
			score += 50
		case "sent":
			score += 10
		case "deleted", "junk":
			score += 1
		default:
			score += 30
		}
		if it.msg.BodyCached {
			score += 5
		}
		return score
	}

	isSameSelfCopy := func(a, b MessageSummary) bool {
		if a.InternetMessageID != "" && b.InternetMessageID != "" && strings.EqualFold(a.InternetMessageID, b.InternetMessageID) {
			return true
		}
		if strings.EqualFold(strings.TrimSpace(a.SenderEmail), strings.TrimSpace(b.SenderEmail)) &&
			strings.TrimSpace(a.Subject) == strings.TrimSpace(b.Subject) {
			diff := a.ReceivedAt - b.ReceivedAt
			if diff < 0 {
				diff = -diff
			}
			if diff <= 30_000 {
				return true
			}
		}
		return false
	}

	deduped := make([]threadItem, 0, len(raw))
	for _, it := range raw {
		merged := false
		for idx, existing := range deduped {
			if isSameSelfCopy(existing.msg, it.msg) {
				if rankOf(it) > rankOf(existing) {
					deduped[idx] = it
				}
				merged = true
				break
			}
		}
		if !merged {
			deduped = append(deduped, it)
		}
	}

	list := make([]MessageSummary, 0, len(deduped))
	for _, it := range deduped {
		list = append(list, it.msg)
	}
	return list, nil
}

// ListFolderRemoteIDs 返回指定文件夹已缓存的全部 remote_id 与 eas_remote_id 集合，用于后台轮询识别真正新到的邮件。
func (s *MailStore) ListFolderRemoteIDs(folderID string) (map[string]struct{}, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(`SELECT remote_id, eas_remote_id FROM messages WHERE folder_id = ?`, folderID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	set := make(map[string]struct{})
	for rows.Next() {
		var rid, easID string
		if err := rows.Scan(&rid, &easID); err == nil {
			if rid != "" {
				set[rid] = struct{}{}
			}
			if easID != "" {
				set[easID] = struct{}{}
			}
		}
	}
	return set, rows.Err()
}

// ListUnarchivedSystemTodos 从本地索引独立查询未归档的「系统待办」邮件（不依赖收件箱 80 封滑动窗口），
// 供「今日聚焦」保证系统待办在归档前持续保留，符合按需同步的产品方向。
func (s *MailStore) ListUnarchivedSystemTodos(accountID string, limit int) ([]MessageSummary, error) {
	if limit <= 0 || limit > 200 {
		limit = 60
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	conditions := []string{
		"m.source != 'remote-search'",
		"m.local_archived = 0",
		"m.local_snoozed_until = ''",
		"f.folder_type = 'inbox'",
		"meta.intent_label = '系统待办'",
	}
	var args []any
	if accountID != "" && accountID != "all" {
		conditions = append(conditions, "m.account_id = ?")
		args = append(args, accountID)
	} else {
		conditions = append(conditions, "a.paused = 0")
	}
	query := fmt.Sprintf(`
SELECT m.id, m.account_id, m.folder_id, m.remote_id, m.eas_remote_id, m.conversation_id, m.conversation_guid, m.internet_message_id,
	m.subject, m.sender_name, m.sender_email, m.to_json, m.cc_json, m.received_at,
	m.body_preview, m.is_read, m.has_attachments, m.local_starred, m.flag_status, m.importance, m.last_verb, m.categories_json, m.meeting_json, m.local_archived,
	m.local_snoozed_until, m.body_cached, (m.eas_remote_id != '') AS has_eas_identity, m.read_state_revision
FROM messages m
JOIN folders f ON f.id = m.folder_id
JOIN accounts a ON a.id = m.account_id
JOIN message_ai_meta meta ON meta.message_id = m.id
WHERE %s
ORDER BY m.received_at DESC
LIMIT ?`, strings.Join(conditions, " AND "))
	args = append(args, limit)

	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]MessageSummary, 0)
	for rows.Next() {
		m, err := scanMessageSummary(rows)
		if err != nil {
			return nil, err
		}
		m.Source = "local"
		result = append(result, m)
	}
	return result, rows.Err()
}

// GetSyncSettings 读取后台自动同步与通知偏好（默认每 3 分钟静默轮询 + 开启新邮件通知）。
func (s *MailStore) GetSyncSettings() SyncSettings {
	s.mu.Lock()
	defer s.mu.Unlock()
	settings := SyncSettings{
		AutoSyncMinutes:     3,
		EnableNotifications: true,
	}
	var raw string
	if err := s.db.QueryRow(`SELECT value FROM app_meta WHERE key = 'sync_settings'`).Scan(&raw); err == nil && raw != "" {
		_ = json.Unmarshal([]byte(raw), &settings)
	}
	return settings
}

// SaveSyncSettings 持久化后台自动同步与通知偏好。
func (s *MailStore) SaveSyncSettings(settings SyncSettings) (SyncSettings, error) {
	if settings.AutoSyncMinutes < 0 {
		settings.AutoSyncMinutes = 0
	}
	if settings.AutoSyncMinutes > 60 {
		settings.AutoSyncMinutes = 60
	}
	raw, err := json.Marshal(settings)
	if err != nil {
		return settings, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err = s.db.Exec(`INSERT OR REPLACE INTO app_meta (key, value) VALUES ('sync_settings', ?)`, string(raw))
	return settings, err
}

func normalizeMenuBarBadgeMode(mode string) string {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "unread":
		return "unread"
	case "none":
		return "none"
	default:
		return "action"
	}
}

func defaultMenuBarSettings() MenuBarSettings {
	return MenuBarSettings{
		Enabled:            true,
		BadgeMode:          "action",
		CloseToMenuBar:     true,
		AutoOverviewOnSync: true,
		OpenAtLogin:        false,
	}
}

// GetMenuBarSettings 读取 macOS 顶部菜单栏与后台常驻偏好。
func (s *MailStore) GetMenuBarSettings() MenuBarSettings {
	s.mu.Lock()
	defer s.mu.Unlock()
	settings := defaultMenuBarSettings()
	var raw string
	if err := s.db.QueryRow(`SELECT value FROM app_meta WHERE key = 'menubar_settings'`).Scan(&raw); err == nil && raw != "" {
		_ = json.Unmarshal([]byte(raw), &settings)
	}
	settings.BadgeMode = normalizeMenuBarBadgeMode(settings.BadgeMode)
	return settings
}

// SaveMenuBarSettings 持久化 macOS 顶部菜单栏与后台常驻偏好。
func (s *MailStore) SaveMenuBarSettings(settings MenuBarSettings) (MenuBarSettings, error) {
	settings.BadgeMode = normalizeMenuBarBadgeMode(settings.BadgeMode)
	raw, err := json.Marshal(settings)
	if err != nil {
		return settings, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err = s.db.Exec(`INSERT OR REPLACE INTO app_meta (key, value) VALUES ('menubar_settings', ?)`, string(raw))
	return settings, err
}

// GetCachedMenuBarOverview 读取最近一次缓存的菜单栏 AI 宏观概览。
func (s *MailStore) GetCachedMenuBarOverview() (MenuBarOverview, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var raw string
	if err := s.db.QueryRow(`SELECT value FROM app_meta WHERE key = 'menubar_overview_cache'`).Scan(&raw); err != nil || raw == "" {
		return MenuBarOverview{}, false
	}
	var ov MenuBarOverview
	if err := json.Unmarshal([]byte(raw), &ov); err != nil {
		return MenuBarOverview{}, false
	}
	return ov, true
}

// SaveCachedMenuBarOverview 持久化菜单栏 AI 宏观概览缓存，避免状态未变时重复调用大模型。
func (s *MailStore) SaveCachedMenuBarOverview(ov MenuBarOverview) error {
	raw, err := json.Marshal(ov)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err = s.db.Exec(`INSERT OR REPLACE INTO app_meta (key, value) VALUES ('menubar_overview_cache', ?)`, string(raw))
	return err
}

var proxyPlatformSuffixes = []string{
	"(jira)", "(confluence)", "(figma)", "(github)", "(gitlab)",
	"(notion)", "(linear)", "(slack)", "(lark)", "(feishu)",
	"(dingtalk)", "(trello)", "(asana)", "(google docs)", "(google drive)",
	"（飞书）", "（钉钉）", "（企微）", "（企业微信）",
}

// stripProxyPlatformSuffix 清洗收件人/抄送人展示名末尾被协作平台拼接的脏后缀（如 `张明 "(Figma)"` -> `张明`）。
func stripProxyPlatformSuffix(name string) string {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return ""
	}
	unquotedTail := strings.TrimRight(trimmed, ` "'”’`)
	lowerTail := strings.ToLower(unquotedTail)
	for _, suf := range proxyPlatformSuffixes {
		if strings.HasSuffix(lowerTail, suf) {
			cut := unquotedTail[:len(unquotedTail)-len(suf)]
			cleaned := strings.TrimRight(cut, ` "'“‘-_|`)
			if cleaned != "" {
				return strings.TrimSpace(cleaned)
			}
		}
	}
	return trimmed
}

// isProxyDisplayName 判断展示名是否属于第三方工具或业务系统的「代发通知」格式（如 "张三 via Figma"、"李四 (Jira)"）。
func isProxyDisplayName(name string) bool {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return false
	}
	lower := strings.ToLower(trimmed)
	for _, marker := range []string{
		" via ",
		" on behalf of ",
		" 代表 ",
		" 通过 ",
	} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	// 结尾括号附带常见协作/通知平台名（兼容被双引号包裹的形式，例如 "(Figma)"）
	unquotedTail := strings.ToLower(strings.TrimRight(trimmed, ` "'”’`))
	for _, suf := range proxyPlatformSuffixes {
		if strings.HasSuffix(unquotedTail, suf) {
			return true
		}
	}
	return false
}

// detectAutomatedByHeaders 仅基于高置信度协议级硬证据判断单封邮件是否属于程序自动/代发通知，刻意避免弱信号误伤真人。
func detectAutomatedByHeaders(headers map[string]string) bool {
	if len(headers) == 0 {
		return false
	}
	get := func(key string) string {
		return strings.TrimSpace(headers[strings.ToLower(key)])
	}

	// 1. RFC 3834：明确声明机器自动生成
	if autoSub := strings.ToLower(get("auto-submitted")); autoSub != "" && autoSub != "no" {
		return true
	}
	// 2. RFC 2369：带退订头的系统通知/订阅邮件
	if get("list-unsubscribe") != "" {
		return true
	}
	// 3. 批量/自动投递 Precedence 头
	switch strings.ToLower(get("precedence")) {
	case "bulk", "list", "auto_reply", "junk":
		return true
	}
	// 4. 明确的第三方事务邮件网关（ESP）与协作系统专用头
	for _, espHeader := range []string{
		"x-sg-eid",
		"x-sg-id",
		"x-ses-outgoing",
		"x-mailgun-sid",
		"x-pm-message-id",
		"x-github-sender",
		"x-jira-fingerprint",
	} {
		if get(espHeader) != "" {
			return true
		}
	}
	// 5. Return-Path / Envelope Sender 使用明确的 VERP 退信池地址（如 bounces+3302489-...@email.figma.com）
	for _, rpKey := range []string{"return-path", "x-envelope-sender"} {
		rp := strings.ToLower(strings.Trim(get(rpKey), "<> "))
		if strings.HasPrefix(rp, "bounces+") || strings.HasPrefix(rp, "bounce+") || strings.HasPrefix(rp, "bounce-") {
			return true
		}
	}
	// 6. Reply-To 指向明确不可回复或系统通知地址（如 Figma <support+notifications@figma.com>）
	if replyTo := get("reply-to"); replyTo != "" {
		addr := replyTo
		if lt := strings.LastIndex(replyTo, "<"); lt >= 0 {
			if gt := strings.Index(replyTo[lt:], ">"); gt > 1 {
				addr = strings.TrimSpace(replyTo[lt+1 : lt+gt])
			}
		}
		if strings.Contains(addr, "@") && isAutomatedOrNoReplyEmail(addr) {
			return true
		}
	}
	return false
}

// isAutomatedOrNoReplyEmail 判断邮箱地址是否属于单向系统通知、自动机器人或不可回复黑洞邮箱。
func isAutomatedOrNoReplyEmail(email string) bool {
	lower := strings.ToLower(strings.TrimSpace(email))
	at := strings.LastIndex(lower, "@")
	if at <= 0 || at >= len(lower)-1 {
		return true
	}
	localPart := lower[:at]
	domainPart := lower[at+1:]

	// 1. 明确的不可回复 / 系统退信 / 通知后缀
	noReplyTokens := []string{
		"noreply", "no-reply", "no_reply",
		"donotreply", "do-not-reply", "do_not_reply",
		"mailer-daemon", "postmaster",
		"autoreply", "auto-reply", "auto_reply",
		"+notifications", "+noreply", "+notify",
		"_notify", "-notify", "_notice", "-notice",
		"notifications", "notification",
	}
	for _, tok := range noReplyTokens {
		if strings.Contains(localPart, tok) {
			return true
		}
	}
	// 2. 精确词或分隔符命中的系统机器人/通知账号（避免误伤 robert 等真人英文名）
	exactAutoLocals := map[string]bool{
		"notify": true, "notice": true, "bot": true, "cibot": true,
		"robot": true, "bounce": true, "bounces": true, "daemon": true,
	}
	if exactAutoLocals[localPart] ||
		strings.HasSuffix(localPart, "_bot") ||
		strings.HasSuffix(localPart, "-bot") ||
		strings.HasPrefix(localPart, "bot_") ||
		strings.HasPrefix(localPart, "bot-") {
		return true
	}

	// 3. 常见单向自动通知子域名
	for _, sub := range []string{
		"emailnotify.", "accountprotection.", "customermail.",
		"notification.", "notifications.", "mailer.", "bounce.", "noreply.",
	} {
		if strings.HasPrefix(domainPart, sub) || strings.Contains(domainPart, "."+sub) {
			return true
		}
	}
	return false
}

// normalizeDistinctName 归一化展示名用于判断同一邮箱是否呈现「动态变化的业务代发展示名」。
func normalizeDistinctName(name, email string) string {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return ""
	}
	lowerEmail := strings.ToLower(strings.TrimSpace(email))
	lowerName := strings.ToLower(trimmed)
	if lowerName == lowerEmail {
		return ""
	}
	if at := strings.Index(lowerEmail, "@"); at > 0 && lowerName == lowerEmail[:at] {
		return ""
	}
	// 去除空白与常见标点，避免 "张明" 与 "张 明" 被误判为两个不同人
	replacer := strings.NewReplacer(" ", "", "\t", "", ".", "", "-", "", "_", "", "(", "", ")", "", "（", "", "）", "")
	return replacer.Replace(lowerName)
}

// hasDynamicMutatingNames 检查同一邮箱作为发件人时是否出现 2 个及以上互不包含的不同展示名（典型业务代发特征）。
func hasDynamicMutatingNames(names map[string]struct{}) bool {
	if len(names) < 2 {
		return false
	}
	list := make([]string, 0, len(names))
	for n := range names {
		list = append(list, n)
	}
	for i := 0; i < len(list); i++ {
		for j := i + 1; j < len(list); j++ {
			a, b := list[i], list[j]
			if !strings.Contains(a, b) && !strings.Contains(b, a) {
				return true
			}
		}
	}
	return false
}

// SearchLocalContacts 从本地已同步的往来邮件中聚合真实往来联系人并按互动频次排序。
// 自动过滤不可回复通知邮箱、带代发标记的发件人（如 "xxx via Figma"）以及固定地址但展示名动态变化的业务代发邮箱。
func (s *MailStore) SearchLocalContacts(accountID, query string, limit int) ([]ContactSuggestion, error) {
	q := strings.ToLower(strings.TrimSpace(query))
	if limit <= 0 || limit > 30 {
		limit = 12
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	var (
		rows *sql.Rows
		err  error
	)
	if accountID != "" && accountID != "all" {
		rows, err = s.db.Query(`
SELECT sender_name, sender_email, to_json, cc_json, is_automated
FROM messages
WHERE account_id = ?
ORDER BY received_at DESC
LIMIT 500`, accountID)
	} else {
		rows, err = s.db.Query(`
SELECT m.sender_name, m.sender_email, m.to_json, m.cc_json, m.is_automated
FROM messages m
JOIN accounts a ON a.id = m.account_id
WHERE a.paused = 0
ORDER BY m.received_at DESC
LIMIT 500`)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	type agg struct {
		name                    string
		email                   string
		count                   int
		asRecipientCount        int
		automatedSenderCount    int
		nonAutomatedSenderCount int
		hasProxyName            bool
		senderNames             map[string]struct{}
	}
	byEmail := make(map[string]*agg)
	addCandidate := func(name, email string, fromSender bool, isAutomatedMsg bool) {
		email = strings.TrimSpace(email)
		if email == "" || !strings.Contains(email, "@") {
			return
		}
		key := strings.ToLower(email)
		name = strings.TrimSpace(name)
		// 清洗 To/Cc 中被协作平台污染的后缀（例如 `张明 "(Figma)"` -> `张明`）
		displayName := name
		if !fromSender {
			displayName = stripProxyPlatformSuffix(name)
		}

		item, ok := byEmail[key]
		if !ok {
			initName := displayName
			if initName == "" || (fromSender && isProxyDisplayName(name)) {
				initName = email
			}
			item = &agg{
				name:        initName,
				email:       email,
				senderNames: make(map[string]struct{}),
			}
			byEmail[key] = item
		}
		item.count++
		if !fromSender {
			item.asRecipientCount++
		}
		if fromSender {
			if isAutomatedMsg {
				item.automatedSenderCount++
			} else {
				item.nonAutomatedSenderCount++
			}
			if isProxyDisplayName(name) {
				item.hasProxyName = true
			}
			if norm := normalizeDistinctName(name, email); norm != "" {
				item.senderNames[norm] = struct{}{}
			}
		}
		if (item.name == "" || item.name == item.email) && displayName != "" && !isProxyDisplayName(displayName) {
			item.name = displayName
		}
	}

	for rows.Next() {
		var senderName, senderEmail, toJSON, ccJSON string
		var isAutomated int
		if err := rows.Scan(&senderName, &senderEmail, &toJSON, &ccJSON, &isAutomated); err != nil {
			continue
		}
		addCandidate(senderName, senderEmail, true, isAutomated != 0)
		var toList, ccList []EmailAddress
		_ = json.Unmarshal([]byte(toJSON), &toList)
		_ = json.Unmarshal([]byte(ccJSON), &ccList)
		for _, r := range toList {
			addCandidate(r.Name, r.Email, false, false)
		}
		for _, r := range ccList {
			addCandidate(r.Name, r.Email, false, false)
		}
	}

	matches := make([]ContactSuggestion, 0, len(byEmail))
	for _, item := range byEmail {
		// 1. 过滤明确的单向不可回复 / 通知机器人邮箱
		if isAutomatedOrNoReplyEmail(item.email) {
			continue
		}
		// 2. 零误伤保护阀：仅针对从未被作为收件人/抄送人联系过的纯发件人应用代发与自动化判定
		if item.asRecipientCount == 0 {
			if item.hasProxyName || hasDynamicMutatingNames(item.senderNames) {
				continue
			}
			// 仅当该发件人的全部已检测邮件均为协议级自动/代发邮件，且无任何一封正常真人邮件时才过滤
			if item.automatedSenderCount > 0 && item.nonAutomatedSenderCount == 0 {
				continue
			}
		}
		if q != "" &&
			!strings.Contains(strings.ToLower(item.name), q) &&
			!strings.Contains(strings.ToLower(item.email), q) {
			continue
		}
		matches = append(matches, ContactSuggestion{
			Name:      item.name,
			Email:     item.email,
			Source:    "local",
			Frequency: item.count,
		})
	}

	// 按互动频次降序，其次按邮箱字典序稳定排序
	for i := 0; i < len(matches); i++ {
		for j := i + 1; j < len(matches); j++ {
			if matches[j].Frequency > matches[i].Frequency ||
				(matches[j].Frequency == matches[i].Frequency && matches[j].Email < matches[i].Email) {
				matches[i], matches[j] = matches[j], matches[i]
			}
		}
	}
	if len(matches) > limit {
		matches = matches[:limit]
	}
	return matches, nil
}

func (s *MailStore) DeleteAccountLocal(accountID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM messages_fts WHERE account_id = ?`, accountID); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM eas_pending_mappings WHERE account_id = ?`, accountID); err != nil {
		return err
	}
	genPrefix := "eas_gen:" + strings.TrimSpace(accountID) + "\x00"
	if _, err := tx.Exec(`DELETE FROM app_meta WHERE instr(CAST(key AS BLOB), CAST(? AS BLOB)) = 1`, genPrefix); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM accounts WHERE id = ?`, accountID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	_ = os.RemoveAll(filepath.Join(s.attachmentDir, sanitizePathSegment(accountID)))
	return nil
}
