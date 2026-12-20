package main

import (
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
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
	mu            sync.Mutex
	db            *sql.DB
	dbPath        string
	attachmentDir string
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
	if err := ensureTableColumn(s.db, "eas_pending_mappings", "sync_generation", "INTEGER NOT NULL DEFAULT 1"); err != nil {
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
	read_only_mode, paused, sync_status, last_sync_at, last_sync_error, created_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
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
		boolToInt(acc.ReadOnlyMode), boolToInt(acc.Paused), acc.SyncStatus, acc.LastSyncAt,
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
	read_only_mode, paused, sync_status, last_sync_at, last_sync_error, created_at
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
	read_only_mode, paused, sync_status, last_sync_at, last_sync_error, created_at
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

// RecalculateFolderUnreadCount 按本地已同步邮件重新计算单个文件夹的未读与总数（用于不返回未读数的 EAS 协议）。
func (s *MailStore) RecalculateFolderUnreadCount(folderID string) {
	if strings.TrimSpace(folderID) == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, _ = s.db.Exec(`
UPDATE folders
SET
	unread_count = (SELECT COUNT(*) FROM messages m WHERE m.folder_id = folders.id AND m.is_read = 0 AND m.local_archived = 0 AND m.source != 'remote-search'),
	total_count = (SELECT COUNT(*) FROM messages m WHERE m.folder_id = folders.id AND m.local_archived = 0 AND m.source != 'remote-search')
WHERE id = ?`, folderID)
}

// RecalculateAccountFolderUnreadCounts 按本地已同步邮件重新计算指定账号下所有文件夹的未读与总数。
func (s *MailStore) RecalculateAccountFolderUnreadCounts(accountID string) {
	if strings.TrimSpace(accountID) == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, _ = s.db.Exec(`
UPDATE folders
SET
	unread_count = (SELECT COUNT(*) FROM messages m WHERE m.folder_id = folders.id AND m.is_read = 0 AND m.local_archived = 0 AND m.source != 'remote-search'),
	total_count = (SELECT COUNT(*) FROM messages m WHERE m.folder_id = folders.id AND m.local_archived = 0 AND m.source != 'remote-search')
WHERE account_id = ?`, accountID)
}

// HealFolderUnreadCountIfComplete 在本地已同步邮件覆盖整个文件夹时，按本地实际未读修正 folders.unread_count，
// 用于修复旧版本遗留的未读计数漂移（例如双通道 EAS→EWS 归并时被重复累加的残留）。
// 只有当本地邮件总数（含本地已归档，排除零散远端搜索缓存）不少于 folders.total_count 时才修正，
// 避免本地仅同步窗口子集时（如 Graph/EWS 只拉了最近部分邮件）把服务器权威未读数改小。
// 只修正 unread_count，不改动 total_count；返回是否实际发生了修正。
func (s *MailStore) HealFolderUnreadCountIfComplete(folderID string) bool {
	folderID = strings.TrimSpace(folderID)
	if folderID == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	var totalCount, unreadCount int
	if err := s.db.QueryRow(`SELECT total_count, unread_count FROM folders WHERE id = ?`, folderID).Scan(&totalCount, &unreadCount); err != nil {
		return false
	}
	var localTotal, localUnread int
	if err := s.db.QueryRow(`
SELECT COUNT(*), COALESCE(SUM(CASE WHEN is_read = 0 AND local_archived = 0 THEN 1 ELSE 0 END), 0)
FROM messages
WHERE folder_id = ? AND source != 'remote-search'`, folderID).Scan(&localTotal, &localUnread); err != nil {
		return false
	}
	// 本地仅覆盖窗口子集：本地未读可能少于服务器未读，不做本地重算
	if localTotal < totalCount {
		return false
	}
	if localUnread == unreadCount {
		return false
	}
	if _, err := s.db.Exec(`UPDATE folders SET unread_count = ? WHERE id = ?`, localUnread, folderID); err != nil {
		return false
	}
	return true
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
func (s *MailStore) GetInboxUnreadCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	var total int
	_ = s.db.QueryRow(`
SELECT COALESCE(SUM(f.unread_count), 0)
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
	m.local_snoozed_until, m.body_cached, (m.eas_remote_id != '') AS has_eas_identity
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

// ---- L0 文件夹管理 ----

func (s *MailStore) UpsertFolders(folders []Folder) error {
	return s.UpsertFoldersKeepingPlaceholders(folders, nil)
}

// UpsertFoldersKeepingPlaceholders 与 UpsertFolders 相同，但 keepPlaceholderIDs 里的占位夹即使还没有邮件也先保留。
// 同一次搜索会先解析目录、再写入邮件；待写入邮件仍引用占位夹时不能把它删掉。
func (s *MailStore) UpsertFoldersKeepingPlaceholders(folders []Folder, keepPlaceholderIDs map[string]struct{}) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	stmt, err := tx.Prepare(`
INSERT INTO folders (id, account_id, remote_id, parent_remote_id, display_name, folder_type, unread_count, total_count, child_folder_count, next_cursor, has_more)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(account_id, remote_id) DO UPDATE SET
	parent_remote_id = excluded.parent_remote_id,
	display_name = excluded.display_name,
	folder_type = excluded.folder_type,
	unread_count = excluded.unread_count,
	total_count = excluded.total_count,
	child_folder_count = excluded.child_folder_count
`)
	if err != nil {
		return err
	}
	defer stmt.Close()

	for _, f := range folders {
		if _, err := stmt.Exec(
			f.ID, f.AccountID, f.RemoteID, f.ParentRemoteID, f.DisplayName, f.FolderType,
			f.UnreadCount, f.TotalCount, f.ChildFolderCount, f.NextCursor, boolToInt(f.HasMore),
		); err != nil {
			return err
		}
	}
	if err := absorbSearchPlaceholderFolders(tx, folders, keepPlaceholderIDs); err != nil {
		return err
	}
	return tx.Commit()
}

// noteResolvedFolderRemoteID 把占位父夹的 remote id 换成已解析的真实 FolderId，本地 id 保持不变。
// 已有别的行占用该 remote id 时不改，避免唯一约束冲突。
func (s *MailStore) noteResolvedFolderRemoteID(folderID, accountID, remoteID string) error {
	folderID = strings.TrimSpace(folderID)
	accountID = strings.TrimSpace(accountID)
	remoteID = strings.TrimSpace(remoteID)
	if folderID == "" || accountID == "" || !ewsRemoteFolderIDSendable(remoteID) {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var owner string
	err := s.db.QueryRow(`SELECT id FROM folders WHERE account_id = ? AND remote_id = ?`, accountID, remoteID).Scan(&owner)
	if err == nil && owner != "" && owner != folderID {
		return nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	_, err = s.db.Exec(`UPDATE folders SET remote_id = ? WHERE id = ? AND account_id = ?`, remoteID, folderID, accountID)
	return err
}

// absorbSearchPlaceholderFolders 在真实已发送或归档夹入库后，把检索占位夹里的邮件并入该夹并删除占位夹。
// 只处理 local-search: 与 distinguished: 前缀，避免和 EAS 目录或真实 FolderId 并列保留两份。
// keepPlaceholderIDs 中的占位夹仍被本批待写入邮件引用，只合并已落库邮件，不删除文件夹。
func absorbSearchPlaceholderFolders(tx *sql.Tx, incoming []Folder, keepPlaceholderIDs map[string]struct{}) error {
	type pair struct {
		accountID  string
		folderType string
	}
	done := make(map[pair]struct{}, len(incoming))
	for _, folder := range incoming {
		if folder.FolderType != "sent" && folder.FolderType != "archive" {
			continue
		}
		if !ewsRemoteFolderIDSendable(folder.RemoteID) {
			continue
		}
		key := pair{accountID: folder.AccountID, folderType: folder.FolderType}
		if _, ok := done[key]; ok {
			continue
		}
		done[key] = struct{}{}
		var keepID string
		if err := tx.QueryRow(
			`SELECT id FROM folders WHERE account_id = ? AND remote_id = ?`,
			folder.AccountID, folder.RemoteID,
		).Scan(&keepID); err != nil || strings.TrimSpace(keepID) == "" {
			continue
		}
		rows, err := tx.Query(`
SELECT id FROM folders
WHERE account_id = ? AND folder_type = ? AND id != ?
  AND (remote_id LIKE 'local-search:%' OR remote_id LIKE 'distinguished:%')`,
			folder.AccountID, folder.FolderType, keepID)
		if err != nil {
			return err
		}
		var placeholderIDs []string
		for rows.Next() {
			var id string
			if scanErr := rows.Scan(&id); scanErr != nil {
				rows.Close()
				return scanErr
			}
			if id != "" && id != keepID {
				placeholderIDs = append(placeholderIDs, id)
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
		for _, placeholderID := range placeholderIDs {
			if _, err := tx.Exec(`UPDATE messages SET folder_id = ? WHERE folder_id = ?`, keepID, placeholderID); err != nil {
				return err
			}
			if _, keep := keepPlaceholderIDs[placeholderID]; keep {
				continue
			}
			if _, err := tx.Exec(`DELETE FROM folders WHERE id = ?`, placeholderID); err != nil {
				return err
			}
		}
	}
	return nil
}

// PruneStaleEmptyFolders 清理本次同步已过滤掉且本地无任何缓存邮件的旧杂项目录（例如 EWS 非邮件系统文件夹）。
func (s *MailStore) PruneStaleEmptyFolders(accountID string, keepRemoteIDs []string) error {
	if len(keepRemoteIDs) == 0 {
		return nil
	}
	keepSet := make(map[string]struct{}, len(keepRemoteIDs))
	for _, id := range keepRemoteIDs {
		keepSet[id] = struct{}{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	rows, err := s.db.Query(`
SELECT f.id, f.remote_id
FROM folders f
WHERE f.account_id = ?
  AND NOT EXISTS (SELECT 1 FROM messages m WHERE m.folder_id = f.id)
`, accountID)
	if err != nil {
		return err
	}
	var toDelete []string
	for rows.Next() {
		var id, remoteID string
		if err := rows.Scan(&id, &remoteID); err == nil {
			if _, ok := keepSet[remoteID]; !ok {
				toDelete = append(toDelete, id)
			}
		}
	}
	rows.Close()
	for _, id := range toDelete {
		_, _ = s.db.Exec(`DELETE FROM folders WHERE id = ?`, id)
	}
	return nil
}

func (s *MailStore) UpdateFolderCursor(folderID, nextCursor string, hasMore bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if strings.TrimSpace(nextCursor) != "" {
		_, err := s.db.Exec(`UPDATE folders SET next_cursor = ?, has_more = ? WHERE id = ?`,
			nextCursor, boolToInt(hasMore), folderID)
		return err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE folders SET next_cursor = ?, has_more = ? WHERE id = ?`,
		nextCursor, boolToInt(hasMore), folderID); err != nil {
		return err
	}
	var accID string
	_ = tx.QueryRow(`SELECT account_id FROM folders WHERE id = ?`, folderID).Scan(&accID)
	if _, err := tx.Exec(`DELETE FROM eas_pending_mappings WHERE folder_id = ?`, folderID); err != nil {
		return err
	}
	if accID != "" {
		if _, err := nextEASFolderGenerationTx(tx, accID, folderID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// UpdateFolderEASSyncKey 持久化目录最近一次已完成 EAS Sync 的有效 SyncKey；
// 写入非空 SyncKey 时必须提供 expectedEASRemoteID，避免并发重映射把旧目录 SyncKey 写到新目录上；
// 同时兼容老库 eas_remote_id 为空但 remote_id 为 "eas:<id>" 的记录。
func (s *MailStore) UpdateFolderEASSyncKey(folderID, expectedEASRemoteID, syncKey string) error {
	folderID = strings.TrimSpace(folderID)
	expectedEASRemoteID = strings.TrimSpace(expectedEASRemoteID)
	syncKey = strings.TrimSpace(syncKey)
	if folderID == "" || syncKey == "0" {
		return nil
	}
	if syncKey != "" && expectedEASRemoteID == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if expectedEASRemoteID != "" {
		_, err := s.db.Exec(`
UPDATE folders
SET eas_sync_key = ?
WHERE id = ? AND (eas_remote_id = ? OR (eas_remote_id = '' AND (remote_id = ? OR remote_id = 'eas:' || ?)))`,
			syncKey, folderID, expectedEASRemoteID, expectedEASRemoteID, expectedEASRemoteID)
		return err
	}
	_, err := s.db.Exec(`UPDATE folders SET eas_sync_key = '' WHERE id = ?`, folderID)
	return err
}

// AdvanceFolderEASCursor 在 EAS 状态回写成功后，同步推进仍指向 prevSyncKey 的翻页游标，
// 避免后续 LoadOlderMessages 拿已过期的 SyncKey 触发 Status=3。
func (s *MailStore) AdvanceFolderEASCursor(folderID, prevSyncKey, nextSyncKey string) error {
	folderID = strings.TrimSpace(folderID)
	prevSyncKey = strings.TrimSpace(prevSyncKey)
	nextSyncKey = strings.TrimSpace(nextSyncKey)
	if folderID == "" || prevSyncKey == "" || prevSyncKey == "0" || nextSyncKey == "" || nextSyncKey == "0" || prevSyncKey == nextSyncKey {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var current string
	if err := s.db.QueryRow(`SELECT next_cursor FROM folders WHERE id = ?`, folderID).Scan(&current); err != nil {
		return err
	}
	sk, winDays, hasWin, ok := parseEASCursorKey(current)
	if !ok || sk != prevSyncKey {
		return nil
	}
	updated := "eas:" + nextSyncKey
	if hasWin {
		updated = fmt.Sprintf("eas:w%d:%s", winDays, nextSyncKey)
	}
	_, err := s.db.Exec(`UPDATE folders SET next_cursor = ? WHERE id = ? AND next_cursor = ?`, updated, folderID, current)
	return err
}

// ClearFolderEASCursorIfMatching 仅清理仍指向指定失效 SyncKey 的 eas: 翻页游标，
// 不影响 EWS 游标，也不触发 UpdateFolderCursor 清空 eas_pending_mappings 的副作用。
func (s *MailStore) ClearFolderEASCursorIfMatching(folderID, staleSyncKey string) error {
	folderID = strings.TrimSpace(folderID)
	staleSyncKey = strings.TrimSpace(staleSyncKey)
	if folderID == "" || staleSyncKey == "" || staleSyncKey == "0" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var current string
	if err := s.db.QueryRow(`SELECT next_cursor FROM folders WHERE id = ?`, folderID).Scan(&current); err != nil {
		return err
	}
	sk, _, _, ok := parseEASCursorKey(current)
	if !ok || sk != staleSyncKey {
		return nil
	}
	_, err := s.db.Exec(`UPDATE folders SET next_cursor = '', has_more = 0 WHERE id = ? AND next_cursor = ?`, folderID, current)
	return err
}

// SyncFolderEASCursorOnFullSync 在 SyncKey=0 全量重同步成功后，仅在目录映射匹配且
// 当前 next_cursor 为空或 eas: 前缀时同步更新为最新首页游标，绝不覆盖 ews: 或其他协议游标。
func (s *MailStore) SyncFolderEASCursorOnFullSync(folderID, expectedEASRemoteID string, windowDays int, nextSyncKey string, hasMore bool) error {
	folderID = strings.TrimSpace(folderID)
	expectedEASRemoteID = strings.TrimSpace(expectedEASRemoteID)
	nextSyncKey = strings.TrimSpace(nextSyncKey)
	if folderID == "" || expectedEASRemoteID == "" || nextSyncKey == "" || nextSyncKey == "0" {
		return nil
	}
	if windowDays < 0 {
		windowDays = 0
	}
	cursor := fmt.Sprintf("eas:w%d:%s", windowDays, nextSyncKey)
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`
UPDATE folders
SET next_cursor = ?, has_more = ?
WHERE id = ?
  AND (eas_remote_id = ? OR (eas_remote_id = '' AND (remote_id = ? OR remote_id = 'eas:' || ?)))
  AND (next_cursor = '' OR next_cursor LIKE 'eas:%')`,
		cursor, boolToInt(hasMore), folderID, expectedEASRemoteID, expectedEASRemoteID, expectedEASRemoteID)
	return err
}

func (s *MailStore) ListFolders(accountID string) ([]Folder, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var (
		rows *sql.Rows
		err  error
	)
	if accountID == "" || accountID == "all" {
		rows, err = s.db.Query(`
SELECT id, account_id, remote_id, eas_remote_id, eas_sync_key, parent_remote_id, display_name, folder_type, unread_count, total_count, child_folder_count, next_cursor, has_more
FROM folders
ORDER BY
	CASE folder_type
		WHEN 'inbox' THEN 1
		WHEN 'sent' THEN 2
		WHEN 'drafts' THEN 3
		WHEN 'archive' THEN 4
		WHEN 'junk' THEN 5
		WHEN 'deleted' THEN 6
		ELSE 7
	END, display_name ASC`)
	} else {
		rows, err = s.db.Query(`
SELECT id, account_id, remote_id, eas_remote_id, eas_sync_key, parent_remote_id, display_name, folder_type, unread_count, total_count, child_folder_count, next_cursor, has_more
FROM folders
WHERE account_id = ?
ORDER BY
	CASE folder_type
		WHEN 'inbox' THEN 1
		WHEN 'sent' THEN 2
		WHEN 'drafts' THEN 3
		WHEN 'archive' THEN 4
		WHEN 'junk' THEN 5
		WHEN 'deleted' THEN 6
		ELSE 7
	END, display_name ASC`, accountID)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	folders := make([]Folder, 0)
	for rows.Next() {
		var f Folder
		var hasMore int
		if err := rows.Scan(
			&f.ID, &f.AccountID, &f.RemoteID, &f.EASRemoteID, &f.EASSyncKey, &f.ParentRemoteID, &f.DisplayName, &f.FolderType,
			&f.UnreadCount, &f.TotalCount, &f.ChildFolderCount, &f.NextCursor, &hasMore,
		); err != nil {
			return nil, err
		}
		f.HasMore = hasMore != 0
		folders = append(folders, f)
	}
	return folders, rows.Err()
}

func (s *MailStore) GetFolder(folderID string) (Folder, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.getFolderLocked(folderID)
}

func (s *MailStore) getFolderLocked(folderID string) (Folder, error) {
	var f Folder
	var hasMore int
	err := s.db.QueryRow(`
SELECT id, account_id, remote_id, eas_remote_id, eas_sync_key, parent_remote_id, display_name, folder_type, unread_count, total_count, child_folder_count, next_cursor, has_more
FROM folders WHERE id = ?`, folderID).Scan(
		&f.ID, &f.AccountID, &f.RemoteID, &f.EASRemoteID, &f.EASSyncKey, &f.ParentRemoteID, &f.DisplayName, &f.FolderType,
		&f.UnreadCount, &f.TotalCount, &f.ChildFolderCount, &f.NextCursor, &hasMore,
	)
	if err != nil {
		return Folder{}, err
	}
	f.HasMore = hasMore != 0
	return f, nil
}

// buildFolderPathKeys 为一组同账号目录计算跨协议规范化路径键（标准目录按 folder_type，自定义目录按层级完整路径）。
func buildFolderPathKeys(folders []Folder, useEASParent bool) map[string]string {
	byRemote := make(map[string]Folder, len(folders))
	for _, f := range folders {
		k := f.RemoteID
		if useEASParent && f.EASRemoteID != "" {
			k = f.EASRemoteID
		}
		if k != "" {
			byRemote[k] = f
		}
		if f.RemoteID != "" {
			byRemote[f.RemoteID] = f
		}
	}
	memo := make(map[string]string, len(folders))
	var resolve func(f Folder, depth int) string
	resolve = func(f Folder, depth int) string {
		if depth > 16 {
			return strings.ToLower(strings.TrimSpace(f.DisplayName))
		}
		if v, ok := memo[f.ID]; ok {
			return v
		}
		var key string
		switch f.FolderType {
		case "inbox", "sent", "drafts", "archive", "junk", "deleted":
			key = "type:" + f.FolderType
		default:
			name := strings.ToLower(strings.TrimSpace(f.DisplayName))
			if f.ParentRemoteID != "" {
				if parent, ok := byRemote[f.ParentRemoteID]; ok && parent.ID != f.ID {
					key = resolve(parent, depth+1) + "/" + name
				} else {
					key = "root/" + name
				}
			} else {
				key = "root/" + name
			}
		}
		memo[f.ID] = key
		return key
	}
	for _, f := range folders {
		resolve(f, 0)
	}
	return memo
}

// UpsertFoldersDual 双通道目录对齐：无论本次走 EWS 还是 EAS，均按特殊类型与完整层级路径合并到同一套本地文件夹记录，绝不产生重复目录。
func (s *MailStore) UpsertFoldersDual(accountID string, incoming []Folder, viaEAS bool) ([]Folder, error) {
	if len(incoming) == 0 {
		return []Folder{}, nil
	}
	existingList, err := s.ListFolders(accountID)
	if err != nil {
		return nil, err
	}

	existingByRemote := make(map[string]Folder, len(existingList))
	existingByEAS := make(map[string]Folder, len(existingList))
	existingByPath := make(map[string]Folder, len(existingList))
	existingPaths := buildFolderPathKeys(existingList, false)
	for _, ef := range existingList {
		if ef.RemoteID != "" {
			existingByRemote[ef.RemoteID] = ef
		}
		if ef.EASRemoteID != "" {
			existingByEAS[ef.EASRemoteID] = ef
		}
		if pk := existingPaths[ef.ID]; pk != "" {
			existingByPath[pk] = ef
		}
	}

	incomingPaths := buildFolderPathKeys(incoming, false)
	// 先建映射表，用于给新插入子目录回填正确的父级 remote_id（兼容混合 EWS/EAS 父节点）
	easToLocalRemote := make(map[string]string, len(incoming))
	for _, ef := range existingList {
		if ef.EASRemoteID != "" {
			easToLocalRemote[ef.EASRemoteID] = ef.RemoteID
		}
	}
	for _, inc := range incoming {
		if !viaEAS {
			continue
		}
		easID := inc.EASRemoteID
		if easID == "" {
			easID = inc.RemoteID
		}
		if ef, ok := existingByEAS[easID]; ok {
			easToLocalRemote[easID] = ef.RemoteID
		} else if ef, ok := existingByPath[incomingPaths[inc.ID]]; ok {
			easToLocalRemote[easID] = ef.RemoteID
		} else {
			easToLocalRemote[easID] = "eas:" + easID
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	merged := make([]Folder, 0, len(incoming))
	for _, inc := range incoming {
		pk := incomingPaths[inc.ID]
		if viaEAS {
			easID := inc.EASRemoteID
			if easID == "" {
				easID = inc.RemoteID
			}
			var matched Folder
			var found bool
			if ef, ok := existingByEAS[easID]; ok {
				matched, found = ef, true
			} else if ef, ok := existingByPath[pk]; ok {
				matched, found = ef, true
			}
			if found {
				if matched.EASRemoteID != easID {
					_, err := tx.Exec(`
UPDATE folders
SET eas_remote_id = ?,
	eas_sync_key = '',
	next_cursor = CASE WHEN next_cursor LIKE 'eas:%' THEN '' ELSE next_cursor END,
	has_more = CASE WHEN next_cursor LIKE 'eas:%' THEN 0 ELSE has_more END,
	display_name = ?
WHERE id = ?`,
						easID, inc.DisplayName, matched.ID)
					if err != nil {
						return nil, err
					}
					matched.EASSyncKey = ""
					if strings.HasPrefix(matched.NextCursor, "eas:") {
						matched.NextCursor = ""
						matched.HasMore = false
					}
				} else {
					_, err := tx.Exec(`UPDATE folders SET eas_remote_id = ?, display_name = ? WHERE id = ?`,
						easID, inc.DisplayName, matched.ID)
					if err != nil {
						return nil, err
					}
				}
				matched.EASRemoteID = easID
				matched.DisplayName = inc.DisplayName
				merged = append(merged, matched)
				continue
			}
			parentRemote := ""
			if inc.ParentRemoteID != "" {
				if mapped, ok := easToLocalRemote[inc.ParentRemoteID]; ok {
					parentRemote = mapped
				} else {
					parentRemote = "eas:" + inc.ParentRemoteID
				}
			}
			newRemote := "eas:" + easID
			newID := folderLocalID(accountID, newRemote)
			_, err := tx.Exec(`
INSERT INTO folders (id, account_id, remote_id, eas_remote_id, eas_sync_key, parent_remote_id, display_name, folder_type, unread_count, total_count, child_folder_count, next_cursor, has_more)
VALUES (?, ?, ?, ?, '', ?, ?, ?, ?, ?, ?, '', 0)
ON CONFLICT(account_id, remote_id) DO UPDATE SET
	eas_remote_id = excluded.eas_remote_id,
	eas_sync_key = CASE WHEN folders.eas_remote_id != excluded.eas_remote_id THEN '' ELSE folders.eas_sync_key END,
	next_cursor = CASE WHEN folders.eas_remote_id != excluded.eas_remote_id AND folders.next_cursor LIKE 'eas:%' THEN '' ELSE folders.next_cursor END,
	has_more = CASE WHEN folders.eas_remote_id != excluded.eas_remote_id AND folders.next_cursor LIKE 'eas:%' THEN 0 ELSE folders.has_more END,
	parent_remote_id = excluded.parent_remote_id,
	display_name = excluded.display_name,
	folder_type = excluded.folder_type
`, newID, accountID, newRemote, easID, parentRemote, inc.DisplayName, inc.FolderType, inc.UnreadCount, inc.TotalCount, inc.ChildFolderCount)
			if err != nil {
				return nil, err
			}
			merged = append(merged, Folder{
				ID:               newID,
				AccountID:        accountID,
				RemoteID:         newRemote,
				EASRemoteID:      easID,
				ParentRemoteID:   parentRemote,
				DisplayName:      inc.DisplayName,
				FolderType:       inc.FolderType,
				UnreadCount:      inc.UnreadCount,
				TotalCount:       inc.TotalCount,
				ChildFolderCount: inc.ChildFolderCount,
			})
		} else {
			// EWS 同步：若命中已有 EWS 目录或外网 EAS 先创建的同路径目录，则无缝合并并保留 eas_remote_id
			var matched Folder
			var found bool
			if ef, ok := existingByRemote[inc.RemoteID]; ok {
				matched, found = ef, true
			} else if ef, ok := existingByPath[pk]; ok && strings.HasPrefix(ef.RemoteID, "eas:") {
				matched, found = ef, true
			}
			if found {
				_, err := tx.Exec(`
UPDATE folders
SET remote_id = ?, parent_remote_id = ?, display_name = ?, folder_type = ?,
	unread_count = ?, total_count = ?, child_folder_count = ?
WHERE id = ?`,
					inc.RemoteID, inc.ParentRemoteID, inc.DisplayName, inc.FolderType,
					inc.UnreadCount, inc.TotalCount, inc.ChildFolderCount, matched.ID)
				if err != nil {
					return nil, err
				}
				matched.RemoteID = inc.RemoteID
				matched.ParentRemoteID = inc.ParentRemoteID
				matched.DisplayName = inc.DisplayName
				matched.FolderType = inc.FolderType
				matched.UnreadCount = inc.UnreadCount
				matched.TotalCount = inc.TotalCount
				matched.ChildFolderCount = inc.ChildFolderCount
				merged = append(merged, matched)
				continue
			}
			_, err := tx.Exec(`
INSERT INTO folders (id, account_id, remote_id, eas_remote_id, parent_remote_id, display_name, folder_type, unread_count, total_count, child_folder_count, next_cursor, has_more)
VALUES (?, ?, ?, '', ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(account_id, remote_id) DO UPDATE SET
	parent_remote_id = excluded.parent_remote_id,
	display_name = excluded.display_name,
	folder_type = excluded.folder_type,
	unread_count = excluded.unread_count,
	total_count = excluded.total_count,
	child_folder_count = excluded.child_folder_count
`, inc.ID, inc.AccountID, inc.RemoteID, inc.ParentRemoteID, inc.DisplayName, inc.FolderType,
				inc.UnreadCount, inc.TotalCount, inc.ChildFolderCount, inc.NextCursor, boolToInt(inc.HasMore))
			if err != nil {
				return nil, err
			}
			merged = append(merged, inc)
		}
	}
	if !viaEAS {
		if err := absorbSearchPlaceholderFolders(tx, incoming, nil); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return merged, nil
}

// ---- L1 滑动窗口元数据管理 ----

// extractConversationGUID 将 EWS Base64 或 EAS 16 字节 Hex ConversationId 统一归一化为 32 位小写十六进制 GUID。
func extractConversationGUID(convID string) string {
	s := strings.TrimSpace(convID)
	if s == "" {
		return ""
	}
	if len(s) == 32 {
		if b, err := hex.DecodeString(s); err == nil && len(b) == 16 {
			return strings.ToLower(s)
		}
	}
	if raw, err := base64.StdEncoding.DecodeString(s); err == nil && len(raw) >= 16 {
		return hex.EncodeToString(raw[len(raw)-16:])
	}
	return ""
}

func (s *MailStore) backfillConversationGUIDs() {
	rows, err := s.db.Query(`SELECT id, conversation_id, conversation_guid FROM messages WHERE conversation_id != ''`)
	if err != nil {
		return
	}
	type pair struct{ id, guid string }
	var updates []pair
	for rows.Next() {
		var id, cid, curGUID string
		if err := rows.Scan(&id, &cid, &curGUID); err == nil {
			if g := extractConversationGUID(cid); g != "" && g != curGUID {
				updates = append(updates, pair{id: id, guid: g})
			}
		}
	}
	rows.Close()
	if len(updates) == 0 {
		return
	}
	tx, err := s.db.Begin()
	if err != nil {
		return
	}
	stmt, err := tx.Prepare(`UPDATE messages SET conversation_guid = ? WHERE id = ?`)
	if err != nil {
		_ = tx.Rollback()
		return
	}
	for _, u := range updates {
		_, _ = stmt.Exec(u.guid, u.id)
	}
	_ = stmt.Close()
	_ = tx.Commit()
}

func (s *MailStore) backfillNormalizedMessageIDs() error {
	var done string
	err := s.db.QueryRow(`SELECT value FROM app_meta WHERE key = 'norm_mid_backfill_v1'`).Scan(&done)
	if err == nil && done == "1" {
		return nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("检查 normalized_message_id 回填状态失败：%w", err)
	}
	rows, err := s.db.Query(`SELECT id, internet_message_id, normalized_message_id FROM messages WHERE internet_message_id != ''`)
	if err != nil {
		return fmt.Errorf("查询待回填 Message-ID 失败：%w", err)
	}
	type pair struct{ id, mid string }
	var updates []pair
	for rows.Next() {
		var id, rawMID, curNorm string
		if sErr := rows.Scan(&id, &rawMID, &curNorm); sErr != nil {
			_ = rows.Close()
			return fmt.Errorf("读取待回填 Message-ID 失败：%w", sErr)
		}
		if norm := normalizeMessageID(rawMID); norm != curNorm {
			updates = append(updates, pair{id: id, mid: norm})
		}
	}
	if rErr := rows.Err(); rErr != nil {
		_ = rows.Close()
		return fmt.Errorf("遍历待回填 Message-ID 失败：%w", rErr)
	}
	if cErr := rows.Close(); cErr != nil {
		return fmt.Errorf("关闭待回填 Message-ID 游标失败：%w", cErr)
	}
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("开启 normalized_message_id 回填事务失败：%w", err)
	}
	defer tx.Rollback()
	if len(updates) > 0 {
		stmt, err := tx.Prepare(`UPDATE messages SET normalized_message_id = ? WHERE id = ?`)
		if err != nil {
			return fmt.Errorf("准备 normalized_message_id 回填语句失败：%w", err)
		}
		for _, u := range updates {
			if _, err := stmt.Exec(u.mid, u.id); err != nil {
				_ = stmt.Close()
				return fmt.Errorf("回填邮件 %s normalized_message_id 失败：%w", u.id, err)
			}
		}
		if err := stmt.Close(); err != nil {
			return fmt.Errorf("关闭 normalized_message_id 回填语句失败：%w", err)
		}
	}
	if _, err := tx.Exec(`INSERT OR REPLACE INTO app_meta (key, value) VALUES ('norm_mid_backfill_v1', '1')`); err != nil {
		return fmt.Errorf("写入 normalized_message_id 回填标记失败：%w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("提交 normalized_message_id 回填事务失败：%w", err)
	}
	return nil
}

func ensureTableColumn(db *sql.DB, table, column, columnDef string) error {
	rows, err := db.Query(fmt.Sprintf(`PRAGMA table_info(%s)`, table))
	if err != nil {
		return fmt.Errorf("检查表 %s 列结构失败：%w", table, err)
	}
	var exists bool
	for rows.Next() {
		var cid, notNull, pk int
		var name, colType string
		var dflt sql.NullString
		if sErr := rows.Scan(&cid, &name, &colType, &notNull, &dflt, &pk); sErr != nil {
			_ = rows.Close()
			return fmt.Errorf("读取表 %s 列 %s 结构失败：%w", table, column, sErr)
		}
		if strings.EqualFold(name, column) {
			exists = true
		}
	}
	if rErr := rows.Err(); rErr != nil {
		_ = rows.Close()
		return fmt.Errorf("遍历表 %s 列结构失败：%w", table, rErr)
	}
	if cErr := rows.Close(); cErr != nil {
		return fmt.Errorf("关闭表 %s 列检查游标失败：%w", table, cErr)
	}
	if exists {
		return nil
	}
	if _, err := db.Exec(fmt.Sprintf(`ALTER TABLE %s ADD COLUMN %s %s`, table, column, columnDef)); err != nil {
		return fmt.Errorf("为表 %s 添加列 %s 失败：%w", table, column, err)
	}
	return nil
}

// easStableRemoteKey 基于目录与不可变内容指纹生成稳定本地键，彻底免疫 EAS SyncKey=0 重拉时 ServerId (如 17:1 -> 17:2) 顺延移位。
func easStableRemoteKey(folderID, convGUID, internetMessageID string, receivedAt int64, senderEmail, subject string) string {
	raw := fmt.Sprintf("%s|%s|%s|%d|%s|%s",
		strings.TrimSpace(folderID),
		strings.ToLower(strings.TrimSpace(convGUID)),
		normalizeMessageID(internetMessageID),
		receivedAt/1000,
		strings.ToLower(strings.TrimSpace(senderEmail)),
		strings.TrimSpace(subject),
	)
	sum := sha256.Sum256([]byte(raw))
	return "eas:" + hex.EncodeToString(sum[:12])
}

// messageBodyFingerprintFromFields 计算邮件内容身份指纹（不含目录，移动邮件不影响归属），用于校验已缓存正文仍属于同一封邮件。
func messageBodyFingerprintFromFields(convGUID, convID string, receivedAt int64, senderEmail, subject string) string {
	raw := fmt.Sprintf("%s|%d|%s|%s",
		effectiveConversationGUID(convGUID, convID),
		receivedAt/1000,
		strings.ToLower(strings.TrimSpace(senderEmail)),
		strings.TrimSpace(subject),
	)
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:12])
}

func messageBodyFingerprint(m MessageSummary) string {
	return messageBodyFingerprintFromFields(m.ConversationGUID, m.ConversationID, m.ReceivedAt, m.SenderEmail, m.Subject)
}

// repairLegacyBodyCache 一次性修复历史版本写入的 EAS 正文缓存：
// EAS 通道正文、EAS ServerId 存在碰撞的邮件、以及摘要预览明显对不上的旧缓存一律失效并清空附件，
// 下次打开邮件时按需重新拉取并在写入前完成归属校验；其余非风险缓存仅升级版本号。
func (s *MailStore) repairLegacyBodyCache() error {
	type easKey struct{ accountID, folderID, easID string }
	type msgRef struct {
		accountID string
		folderID  string
		easID     string
	}
	refs := map[string]msgRef{}
	counts := map[easKey]int{}
	rows, err := s.db.Query(`SELECT id, account_id, folder_id, eas_remote_id FROM messages WHERE eas_remote_id != ''`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id string
		var r msgRef
		if err := rows.Scan(&id, &r.accountID, &r.folderID, &r.easID); err != nil {
			rows.Close()
			return err
		}
		refs[id] = r
		counts[easKey{r.accountID, r.folderID, r.easID}]++
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()

	type legacyBody struct {
		messageID   string
		accountID   string
		folderID    string
		remoteID    string
		easID       string
		subject     string
		senderName  string
		senderEmail string
		bodyPreview string
		convGUID    string
		convID      string
		normMID     string
		receivedAt  int64
		cacheVer    int
		provider    string
		easFallback string
		bodyHTML    string
		bodyText    string
		purge       bool
		fingerprint string
	}
	var legacy []legacyBody
	brows, err := s.db.Query(`
SELECT b.message_id, m.account_id, m.folder_id, m.remote_id, m.eas_remote_id,
	m.subject, m.sender_name, m.sender_email, m.body_preview, m.conversation_guid, m.conversation_id, m.normalized_message_id, m.received_at,
	b.cache_version, a.provider, a.eas_fallback_endpoint, b.body_html, b.body_text
FROM message_bodies b
JOIN messages m ON m.id = b.message_id
JOIN accounts a ON a.id = m.account_id
WHERE b.cache_version < ?`, bodyCacheVersion)
	if err != nil {
		return err
	}
	for brows.Next() {
		var b legacyBody
		if err := brows.Scan(
			&b.messageID, &b.accountID, &b.folderID, &b.remoteID, &b.easID,
			&b.subject, &b.senderName, &b.senderEmail, &b.bodyPreview, &b.convGUID, &b.convID, &b.normMID, &b.receivedAt,
			&b.cacheVer, &b.provider, &b.easFallback, &b.bodyHTML, &b.bodyText,
		); err != nil {
			brows.Close()
			return err
		}
		easNative := b.provider == string(ProviderExchangeEAS) || strings.HasPrefix(strings.TrimSpace(b.remoteID), "eas:")
		collided := false
		if r, ok := refs[b.messageID]; ok && r.easID != "" {
			collided = counts[easKey{r.accountID, r.folderID, r.easID}] > 1
		}
		previewMismatch := strings.TrimSpace(b.easFallback) != "" &&
			strings.TrimSpace(b.easID) != "" &&
			strings.TrimSpace(b.bodyPreview) != "" &&
			!textContainsBodyPreview(b.bodyText, b.bodyHTML, b.bodyPreview)
		if b.cacheVer < 2 {
			b.purge = easNative || collided || previewMismatch
		} else {
			b.purge = collided || previewMismatch
		}
		b.fingerprint = messageBodyFingerprintFromFields(b.convGUID, b.convID, b.receivedAt, b.senderEmail, b.subject)
		b.bodyHTML, b.bodyText = "", ""
		legacy = append(legacy, b)
	}
	if err := brows.Err(); err != nil {
		brows.Close()
		return err
	}
	brows.Close()
	if len(legacy) == 0 {
		return nil
	}
	// 关闭行集释放唯一连接后再查同目录候选。版本 2 和 3 都可能已缓存弱匹配正文。
	for i := range legacy {
		b := &legacy[i]
		if b.purge || (b.provider != string(ProviderExchangeEAS) && b.provider != string(ProviderExchangeEWS) && b.easID == "" && !strings.HasPrefix(b.remoteID, "eas:")) {
			continue
		}
		m := MessageSummary{
			ID: b.messageID, AccountID: b.accountID, FolderID: b.folderID,
			ReceivedAt: b.receivedAt, Subject: b.subject, SenderEmail: b.senderEmail,
			InternetMessageID: b.normMID, ConversationGUID: b.convGUID, ConversationID: b.convID,
		}
		ambiguous, _, err := checkBodyCandidates(s.db, m, nil)
		if err != nil {
			return fmt.Errorf("检查旧正文归属失败：%w", err)
		}
		b.purge = ambiguous
	}

	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var purgeDirs []string
	for _, b := range legacy {
		if !b.purge {
			if _, err := tx.Exec(`UPDATE message_bodies SET cache_version = ?, origin_fingerprint = ? WHERE message_id = ?`,
				bodyCacheVersion, b.fingerprint, b.messageID); err != nil {
				return err
			}
			continue
		}
		if _, err := tx.Exec(`DELETE FROM message_bodies WHERE message_id = ?`, b.messageID); err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM attachments WHERE message_id = ?`, b.messageID); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE messages SET body_cached = 0 WHERE id = ?`, b.messageID); err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM messages_fts WHERE message_id = ?`, b.messageID); err != nil {
			return err
		}
		if _, err := tx.Exec(`
INSERT INTO messages_fts (message_id, account_id, subject, sender_name, sender_email, body_preview, body_text)
VALUES (?, ?, ?, ?, ?, ?, '')`, b.messageID, b.accountID, b.subject, b.senderName, b.senderEmail, b.bodyPreview); err != nil {
			return err
		}
		purgeDirs = append(purgeDirs, filepath.Join(s.attachmentDir, sanitizePathSegment(b.accountID), sanitizePathSegment(b.messageID)))
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	for _, dir := range purgeDirs {
		_ = os.RemoveAll(dir)
	}
	return nil
}

func easFolderGenMetaKey(accountID, folderID string) string {
	return "eas_gen:" + strings.TrimSpace(accountID) + "\x00" + strings.TrimSpace(folderID)
}

func nextEASFolderGenerationTx(tx *sql.Tx, accountID, folderID string) (int64, error) {
	key := easFolderGenMetaKey(accountID, folderID)
	var raw string
	var cur int64
	err := tx.QueryRow(`SELECT value FROM app_meta WHERE key = ?`, key).Scan(&raw)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	if err == nil {
		cur, _ = strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	}
	next := cur + 1
	if _, err := tx.Exec(`INSERT OR REPLACE INTO app_meta (key, value) VALUES (?, ?)`, key, strconv.FormatInt(next, 10)); err != nil {
		return 0, err
	}
	return next, nil
}

// InvalidateFolderEASRemoteIDs 在 EAS SyncKey 重置/重新全量同步时作废该账号目录内所有 ServerId 映射，
// 同时清理该目录待核验表旧候选并递增目录代次，防止跨重置周期复用失效编号或晚到探测覆盖新状态。
func (s *MailStore) InvalidateFolderEASRemoteIDs(accountID, folderID string) error {
	accountID = strings.TrimSpace(accountID)
	folderID = strings.TrimSpace(folderID)
	if accountID == "" || folderID == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE messages SET eas_remote_id = '' WHERE account_id = ? AND folder_id = ? AND eas_remote_id != ''`, accountID, folderID); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM eas_pending_mappings WHERE account_id = ? AND folder_id = ?`, accountID, folderID); err != nil {
		return err
	}
	if _, err := nextEASFolderGenerationTx(tx, accountID, folderID); err != nil {
		return err
	}
	return tx.Commit()
}

// repairEASRemoteIDCollisions 按 Thunderbird Repair Folder 思路处理历史遗留的 EAS ServerId 冲突：
// 检测同账号同目录内被多条邮件共用的 eas_remote_id → 清空冲突映射 → 失效受影响邮件的正文与附件缓存并入 FTS 去正文。
// 下次打开或同步时再凭服务器元数据按 Message-ID/内容指纹重匹配，而不是继续沿用碰撞映射。
func (s *MailStore) repairEASRemoteIDCollisions() error {
	type easKey struct{ accountID, folderID, easID string }
	rows, err := s.db.Query(`
SELECT account_id, folder_id, eas_remote_id
FROM messages
WHERE eas_remote_id != ''
GROUP BY account_id, folder_id, eas_remote_id
HAVING COUNT(*) > 1`)
	if err != nil {
		return err
	}
	dups := map[easKey]bool{}
	for rows.Next() {
		var k easKey
		if err := rows.Scan(&k.accountID, &k.folderID, &k.easID); err != nil {
			rows.Close()
			return err
		}
		dups[k] = true
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	if len(dups) == 0 {
		return nil
	}

	type affectedMsg struct {
		id          string
		accountID   string
		subject     string
		senderName  string
		senderEmail string
		bodyPreview string
	}
	var affected []affectedMsg
	mrows, err := s.db.Query(`
SELECT id, account_id, folder_id, eas_remote_id, subject, sender_name, sender_email, body_preview
FROM messages
WHERE eas_remote_id != ''`)
	if err != nil {
		return err
	}
	for mrows.Next() {
		var m affectedMsg
		var folderID, easID string
		if err := mrows.Scan(&m.id, &m.accountID, &folderID, &easID, &m.subject, &m.senderName, &m.senderEmail, &m.bodyPreview); err != nil {
			mrows.Close()
			return err
		}
		if dups[easKey{m.accountID, folderID, easID}] {
			affected = append(affected, m)
		}
	}
	if err := mrows.Err(); err != nil {
		mrows.Close()
		return err
	}
	mrows.Close()
	if len(affected) == 0 {
		return nil
	}

	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	purgeDirs := make([]string, 0, len(affected))
	for _, m := range affected {
		if _, err := tx.Exec(`UPDATE messages SET eas_remote_id = '', body_cached = 0 WHERE id = ?`, m.id); err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM message_bodies WHERE message_id = ?`, m.id); err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM attachments WHERE message_id = ?`, m.id); err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM messages_fts WHERE message_id = ?`, m.id); err != nil {
			return err
		}
		if _, err := tx.Exec(`
INSERT INTO messages_fts (message_id, account_id, subject, sender_name, sender_email, body_preview, body_text)
VALUES (?, ?, ?, ?, ?, ?, '')`, m.id, m.accountID, m.subject, m.senderName, m.senderEmail, m.bodyPreview); err != nil {
			return err
		}
		purgeDirs = append(purgeDirs, filepath.Join(s.attachmentDir, sanitizePathSegment(m.accountID), sanitizePathSegment(m.id)))
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	for _, dir := range purgeDirs {
		_ = os.RemoveAll(dir)
	}
	return nil
}

// 在同一把锁下读取消息、目录与未决映射。返回空编号时只能继续核验，不能直接操作。
func (s *MailStore) currentEASTarget(accountID string, requested MessageSummary) (Folder, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := readMessageSummary(s.db, requested.ID)
	if err != nil {
		return Folder{}, "", err
	}
	if m.AccountID != accountID || requested.AccountID != "" && requested.AccountID != m.AccountID || requested.FolderID != "" && m.FolderID != requested.FolderID {
		return Folder{}, "", errors.New("邮件所属账号或目录已变化，请刷新后重试")
	}
	f, err := s.getFolderLocked(m.FolderID)
	if err != nil {
		return Folder{}, "", err
	}
	if f.AccountID != m.AccountID {
		return Folder{}, "", errors.New("目录不属于目标账号")
	}
	sid := easMessageRemoteID(m)
	if sid == "" {
		return f, "", nil
	}
	var blocked bool
	err = s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM eas_pending_mappings WHERE account_id=?1 AND folder_id=?2 AND fp_key=?3)
 OR EXISTS(SELECT 1 FROM messages WHERE account_id=?1 AND folder_id=?2 AND eas_remote_id=?4 AND id!=?5)`, m.AccountID, m.FolderID, easPendingFingerprintKey(m), sid, m.ID).Scan(&blocked)
	if err != nil {
		return Folder{}, "", err
	}
	if blocked {
		return f, "", nil
	}
	return f, sid, nil
}

// HasConflictingEASRemoteID 判断同账号同目录下是否存在其他邮件占用了相同的 eas_remote_id。
func (s *MailStore) HasConflictingEASRemoteID(accountID, folderID, easID, excludeMessageID string) bool {
	easID = strings.TrimSpace(easID)
	if easID == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var count int
	if err := s.db.QueryRow(`
SELECT COUNT(*) FROM messages
WHERE account_id = ? AND folder_id = ? AND eas_remote_id = ? AND id != ?`,
		accountID, folderID, easID, excludeMessageID).Scan(&count); err != nil {
		return false
	}
	return count > 0
}

// ClearMessageEASRemoteID 仅在本地映射仍等于失效/冲突的 expectedEASID 时清空，避免覆盖并发写入的新映射。
func (s *MailStore) ClearMessageEASRemoteID(messageID, expectedEASID string) error {
	expectedEASID = strings.TrimSpace(expectedEASID)
	if expectedEASID == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`UPDATE messages SET eas_remote_id = '' WHERE id = ? AND eas_remote_id = ?`, messageID, expectedEASID)
	return err
}

type pendingEASCandidate struct {
	AccountID      string
	FolderID       string
	FPKey          string
	EASRemoteID    string
	SyncGeneration int64
}

func easPendingFingerprintKey(summary MessageSummary) string {
	convGUID := summary.ConversationGUID
	if convGUID == "" {
		convGUID = extractConversationGUID(summary.ConversationID)
	}
	return easStableRemoteKey(summary.FolderID, convGUID, summary.InternetMessageID, summary.ReceivedAt, summary.SenderEmail, summary.Subject)
}

// GetPendingEASRemoteIDs 返回多候选缺 To 歧义期间保留在待核验表里的带代次候选 ServerId 列表。
func (s *MailStore) GetPendingEASRemoteIDs(accountID, folderID string, summary MessageSummary) []pendingEASCandidate {
	accountID = strings.TrimSpace(accountID)
	folderID = strings.TrimSpace(folderID)
	if accountID == "" || folderID == "" {
		return nil
	}
	fpKey := easPendingFingerprintKey(summary)
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(`
SELECT account_id, folder_id, fp_key, eas_remote_id, sync_generation
FROM eas_pending_mappings
WHERE account_id = ? AND folder_id = ? AND fp_key = ?
ORDER BY eas_remote_id`,
		accountID, folderID, fpKey)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var cands []pendingEASCandidate
	for rows.Next() {
		var c pendingEASCandidate
		if sErr := rows.Scan(&c.AccountID, &c.FolderID, &c.FPKey, &c.EASRemoteID, &c.SyncGeneration); sErr == nil && strings.TrimSpace(c.EASRemoteID) != "" {
			c.EASRemoteID = strings.TrimSpace(c.EASRemoteID)
			cands = append(cands, c)
		}
	}
	return cands
}

// HasPendingMappingsForMessage 判断当前邮件所属指纹在本地待核验表中是否仍有未决候选。
func (s *MailStore) HasPendingMappingsForMessage(summary MessageSummary) bool {
	accID := strings.TrimSpace(summary.AccountID)
	fldID := strings.TrimSpace(summary.FolderID)
	if accID == "" || fldID == "" {
		return false
	}
	fpKey := easPendingFingerprintKey(summary)
	s.mu.Lock()
	defer s.mu.Unlock()
	var count int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM eas_pending_mappings WHERE account_id = ? AND folder_id = ? AND fp_key = ?`,
		accID, fldID, fpKey).Scan(&count); err != nil {
		return false
	}
	return count > 0
}

// ConfirmPendingEASRemoteID 在通过详情补拉或独立身份核验确认 ServerId 真正属于 messageID 后，
// 原子校验代次、原目录与未绑定状态后提交，防止晚到的并发探测覆盖新绑定或跨目录误写。
func (s *MailStore) ConfirmPendingEASRemoteID(messageID string, cand pendingEASCandidate) error {
	messageID = strings.TrimSpace(messageID)
	cand.AccountID = strings.TrimSpace(cand.AccountID)
	cand.FolderID = strings.TrimSpace(cand.FolderID)
	cand.FPKey = strings.TrimSpace(cand.FPKey)
	cand.EASRemoteID = strings.TrimSpace(cand.EASRemoteID)
	if messageID == "" || cand.AccountID == "" || cand.FolderID == "" || cand.FPKey == "" || cand.EASRemoteID == "" || cand.SyncGeneration <= 0 {
		return errors.New("待核验候选参数不完整")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	// 目录计数器只分配代次。有效代次属于当前指纹组，其他组刷新不应使它失效。
	current, err := readMessageSummary(tx, messageID)
	if err != nil {
		return err
	}
	if current.AccountID != cand.AccountID || current.FolderID != cand.FolderID || easPendingFingerprintKey(current) != cand.FPKey {
		return errors.New("待核验邮件的目录或指纹已变化")
	}
	var generation int64
	if err := tx.QueryRow(`SELECT COALESCE(MAX(sync_generation),0) FROM eas_pending_mappings
 WHERE account_id=? AND folder_id=? AND fp_key=?`, cand.AccountID, cand.FolderID, cand.FPKey).Scan(&generation); err != nil {
		return err
	}
	if generation != cand.SyncGeneration {
		return errors.New("待核验指纹组代次已变化")
	}
	delRes, err := tx.Exec(`
DELETE FROM eas_pending_mappings
WHERE account_id = ? AND folder_id = ? AND fp_key = ? AND eas_remote_id = ? AND sync_generation = ?`,
		cand.AccountID, cand.FolderID, cand.FPKey, cand.EASRemoteID, cand.SyncGeneration)
	if err != nil {
		return err
	}
	if deleted, dErr := delRes.RowsAffected(); dErr != nil || deleted != 1 {
		return errors.New("待核验候选已失效或已被并发刷新替换")
	}

	var occupied int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM messages WHERE account_id = ? AND folder_id = ? AND eas_remote_id = ? AND id != ?`,
		cand.AccountID, cand.FolderID, cand.EASRemoteID, messageID).Scan(&occupied); err != nil {
		return err
	}
	if occupied > 0 {
		return errors.New("该 EAS ServerId 已被同目录另一封邮件占用")
	}
	updRes, err := tx.Exec(`
UPDATE messages SET eas_remote_id = ?
WHERE id = ? AND account_id = ? AND folder_id = ? AND eas_remote_id = ''`,
		cand.EASRemoteID, messageID, cand.AccountID, cand.FolderID)
	if err != nil {
		return err
	}
	if updated, uErr := updRes.RowsAffected(); uErr != nil || updated != 1 {
		return errors.New("目标邮件已移动或已绑定新映射，放弃回写过期候选")
	}
	return tx.Commit()
}

// 查询候选时不按协议、本地编号或会话筛掉同弱指纹记录。只有正文响应提供的证据能排除它们。
// 同号与时间范围分别查索引，避免对目录内所有记录做时间差运算。迁移没有原响应，传 nil。
func checkBodyCandidates(q mailReader, m MessageSummary, res *RemoteBodyResult) (ambiguous, unexcluded bool, err error) {
	mid := normalizeMessageID(m.InternetMessageID)
	var pending bool
	if err := q.QueryRow(`SELECT EXISTS(SELECT 1 FROM eas_pending_mappings WHERE account_id=? AND folder_id=? AND fp_key=?)`,
		m.AccountID, m.FolderID, easPendingFingerprintKey(m)).Scan(&pending); err != nil {
		return false, false, err
	}
	if pending && res == nil {
		return true, true, nil
	}
	rows, err := q.Query(`SELECT normalized_message_id, sender_email, subject, to_json, cc_json, body_preview
FROM messages WHERE id != ?1 AND id IN (
 SELECT id FROM messages WHERE account_id=?2 AND folder_id=?3 AND received_at BETWEEN ?4 AND ?5
 UNION ALL
 SELECT id FROM messages WHERE account_id=?2 AND folder_id=?3 AND ?6!='' AND normalized_message_id=?6
)`, m.ID, m.AccountID, m.FolderID, m.ReceivedAt-5000, m.ReceivedAt+5000, mid)
	if err != nil {
		return false, false, err
	}
	defer rows.Close()
	ambiguous = pending
	for rows.Next() {
		var otherMID, sender, subject, toJSON, ccJSON, preview string
		if err := rows.Scan(&otherMID, &sender, &subject, &toJSON, &ccJSON, &preview); err != nil {
			return false, false, err
		}
		if mid == "" || otherMID != mid {
			if !strings.EqualFold(strings.TrimSpace(m.SenderEmail), strings.TrimSpace(sender)) || !strings.EqualFold(strings.TrimSpace(m.Subject), strings.TrimSpace(subject)) {
				continue
			}
		}
		ambiguous = true
		if res == nil {
			return true, true, nil
		}
		if remoteMID := normalizeMessageID(res.InternetMessageID); remoteMID != "" && otherMID != "" && remoteMID != otherMID {
			continue
		}
		var to, cc []EmailAddress
		if (json.Unmarshal([]byte(toJSON), &to) == nil && excludesByAddress(m.To, res.To, to)) ||
			(json.Unmarshal([]byte(ccJSON), &cc) == nil && excludesByAddress(m.Cc, res.Cc, cc)) {
			continue
		}
		if len([]rune(normalizeComparableText(strings.TrimRight(strings.TrimSpace(preview), ".。…")))) >= 8 && textContainsBodyPreview(res.BodyText, res.BodyHTML, m.BodyPreview) && !textContainsBodyPreview(res.BodyText, res.BodyHTML, preview) {
			continue
		}
		return true, true, nil
	}
	return ambiguous, false, rows.Err()
}

// 展示名、顺序和列表长度均不能证明邮箱互斥。响应中须有目标邮箱，且另一封完整的地址列与响应没有交集。
func sharesRecipientAddress(a, b []EmailAddress) bool {
	if len(a) == 0 || len(b) == 0 {
		return false
	}
	addresses := make(map[string]struct{}, len(a))
	for _, x := range a {
		if addr := normalizeRecipientSMTPEmail(x.Email); addr != "" {
			addresses[strings.ToLower(addr)] = struct{}{}
		}
	}
	for _, y := range b {
		if _, ok := addresses[strings.ToLower(normalizeRecipientSMTPEmail(y.Email))]; ok {
			return true
		}
	}
	return false
}

func excludesByAddress(target, response, other []EmailAddress) bool {
	if len(other) == 0 || !sharesRecipientAddress(target, response) {
		return false
	}
	for _, addr := range other {
		if normalizeRecipientSMTPEmail(addr.Email) == "" {
			return false
		}
	}
	return !sharesRecipientAddress(other, response)
}

func (s *MailStore) HasAmbiguousFingerprintSibling(accountID, folderID string, summary MessageSummary) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	summary.AccountID, summary.FolderID = accountID, folderID
	ambiguous, _, err := checkBodyCandidates(s.db, summary, nil)
	return err != nil || ambiguous
}

// BindMessageEASRemoteID 为本地原本没有 EAS 身份的行补写重定位后的 ServerId；
// 只在该行尚未绑定映射时写入，绝不覆盖其他流程刚确认的更权威映射。
func (s *MailStore) BindMessageEASRemoteID(messageID, newEASID string) error {
	messageID = strings.TrimSpace(messageID)
	newEASID = strings.TrimSpace(newEASID)
	if messageID == "" || newEASID == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`UPDATE messages SET eas_remote_id = ? WHERE id = ? AND eas_remote_id = ''`, newEASID, messageID)
	return err
}

// FolderHasPureEWSMessages 判断目录下是否已有「非 eas: 指纹」的内网 EWS 行（由它承载 EWS 身份与缓存归属）。
func (s *MailStore) FolderHasPureEWSMessages(accountID, folderID string) bool {
	accountID = strings.TrimSpace(accountID)
	folderID = strings.TrimSpace(folderID)
	if accountID == "" || folderID == "" {
		return false
	}
	var count int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE account_id = ? AND folder_id = ? AND remote_id NOT LIKE 'eas:%'`,
		accountID, folderID).Scan(&count); err != nil {
		return false
	}
	return count > 0
}

// FolderHasFingerprintMessages 判断目录下是否仍有 remote_id 为 eas: 指纹的纯 EAS 邮件。
func (s *MailStore) FolderHasFingerprintMessages(accountID, folderID string) bool {
	accountID = strings.TrimSpace(accountID)
	folderID = strings.TrimSpace(folderID)
	if accountID == "" || folderID == "" {
		return false
	}
	var count int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE account_id = ? AND folder_id = ? AND remote_id LIKE 'eas:%'`,
		accountID, folderID).Scan(&count); err != nil {
		return false
	}
	return count > 0
}

// BindPureEASRemoteID 把目录重同步后的 ServerId 安全绑定回尚未绑定且无冲突的纯 EAS 行（remote_id 为 eas: 指纹）。
// 若存在多候选歧义或收件人/主题/时间冲突则拒绝绑定；当 transferFromID 非空且属于可安全迁回的占位行时，
// 仅在目标仍为未绑定唯一纯 EAS 行时原子迁移映射，绝不允许从另一封纯 EAS 邮件夺走 ServerId。
func (s *MailStore) BindPureEASRemoteID(accountID, folderID string, cand MessageSummary, newEASID string, transferFromID ...string) error {
	accountID = strings.TrimSpace(accountID)
	folderID = strings.TrimSpace(folderID)
	newEASID = strings.TrimSpace(newEASID)
	if accountID == "" || folderID == "" || newEASID == "" {
		return nil
	}
	allowedHolder := ""
	if len(transferFromID) > 0 {
		allowedHolder = strings.TrimSpace(transferFromID[0])
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var occupiedOther int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM messages WHERE account_id = ? AND folder_id = ? AND eas_remote_id = ? AND id != ?`,
		accountID, folderID, newEASID, allowedHolder).Scan(&occupiedOther); err != nil {
		return err
	}
	if occupiedOther > 0 {
		return nil
	}

	var matchedIDs []string
	if mid := normalizeMessageID(cand.InternetMessageID); mid != "" {
		rows, qErr := tx.Query(`
SELECT id, conversation_guid, received_at, sender_email, subject, to_json, cc_json FROM messages
WHERE account_id = ? AND folder_id = ? AND remote_id LIKE 'eas:%'
	AND normalized_message_id = ? AND eas_remote_id = ''`, accountID, folderID, mid)
		if qErr != nil {
			return qErr
		}
		for rows.Next() {
			var id, rowGUID, rowSender, rowSubject, toRaw, ccRaw string
			var rowReceived int64
			if sErr := rows.Scan(&id, &rowGUID, &rowReceived, &rowSender, &rowSubject, &toRaw, &ccRaw); sErr != nil {
				continue
			}
			var rowTo, rowCc []EmailAddress
			_ = json.Unmarshal([]byte(toRaw), &rowTo)
			_ = json.Unmarshal([]byte(ccRaw), &rowCc)
			candRow := MessageSummary{
				FolderID: folderID, ConversationGUID: rowGUID, InternetMessageID: cand.InternetMessageID,
				ReceivedAt: rowReceived, SenderEmail: rowSender, Subject: rowSubject, To: rowTo, Cc: rowCc,
			}
			if easSummaryMatchesFingerprint(cand, candRow) {
				matchedIDs = append(matchedIDs, id)
			}
		}
		if rErr := rows.Err(); rErr != nil {
			_ = rows.Close()
			return rErr
		}
		_ = rows.Close()
	} else {
		rows, qErr := tx.Query(`
SELECT id, internet_message_id, conversation_guid, received_at, sender_email, subject, to_json, cc_json FROM messages
WHERE account_id = ? AND folder_id = ? AND remote_id LIKE 'eas:%' AND eas_remote_id = ''`, accountID, folderID)
		if qErr != nil {
			return qErr
		}
		for rows.Next() {
			var id, rowMID, rowGUID, rowSender, rowSubject, toRaw, ccRaw string
			var rowReceived int64
			if sErr := rows.Scan(&id, &rowMID, &rowGUID, &rowReceived, &rowSender, &rowSubject, &toRaw, &ccRaw); sErr != nil {
				continue
			}
			var rowTo, rowCc []EmailAddress
			_ = json.Unmarshal([]byte(toRaw), &rowTo)
			_ = json.Unmarshal([]byte(ccRaw), &rowCc)
			candRow := MessageSummary{
				FolderID: folderID, InternetMessageID: rowMID, ConversationGUID: rowGUID,
				ReceivedAt: rowReceived, SenderEmail: rowSender, Subject: rowSubject, To: rowTo, Cc: rowCc,
			}
			if easSummaryMatchesFingerprint(cand, candRow) {
				matchedIDs = append(matchedIDs, id)
			}
		}
		if rErr := rows.Err(); rErr != nil {
			_ = rows.Close()
			return rErr
		}
		_ = rows.Close()
	}
	if len(matchedIDs) != 1 {
		return nil
	}
	if allowedHolder != "" && allowedHolder != matchedIDs[0] {
		var res sql.Result
		res, err = tx.Exec(`UPDATE messages SET eas_remote_id = '' WHERE id = ? AND eas_remote_id = ?`, allowedHolder, newEASID)
		if err != nil {
			return err
		}
		if affected, _ := res.RowsAffected(); affected == 0 {
			// 目标映射已不在预期临时行上，放弃覆盖
			return nil
		}
	}
	updRes, err := tx.Exec(`UPDATE messages SET eas_remote_id = ? WHERE id = ? AND remote_id LIKE 'eas:%' AND eas_remote_id = ''`, newEASID, matchedIDs[0])
	if err != nil {
		return err
	}
	if affected, _ := updRes.RowsAffected(); affected != 1 {
		return nil
	}
	return tx.Commit()
}

func (s *MailStore) UpsertMessageSummaries(messages []MessageSummary) error {
	if len(messages) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	// 纯 EWS 的 FindItem 只有 DisplayTo，邮箱是空串。已回填的 to/cc 含有效邮箱时，不用空地址覆盖；发件人邮箱不走这层保护。
	// 已有邮件的 folder_id 不被空值清掉。搜索路径另外禁止把非空文件夹改写成收件箱。
	existingByAccRemote, err := preloadExistingByAccountRemoteTx(tx, messages)
	if err != nil {
		return err
	}

	stmt, err := tx.Prepare(`
INSERT INTO messages (
	id, account_id, folder_id, remote_id, eas_remote_id, conversation_id, conversation_guid, internet_message_id, normalized_message_id,
	subject, sender_name, sender_email, to_json, cc_json, received_at,
	body_preview, is_read, has_attachments, local_starred, flag_status, importance, last_verb, categories_json, meeting_json,
	local_archived, local_snoozed_until, body_cached, source
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(account_id, remote_id) DO UPDATE SET
	folder_id = CASE WHEN excluded.folder_id != '' THEN excluded.folder_id ELSE messages.folder_id END,
	eas_remote_id = CASE WHEN excluded.eas_remote_id != '' THEN excluded.eas_remote_id ELSE messages.eas_remote_id END,
	conversation_id = excluded.conversation_id,
	conversation_guid = CASE WHEN excluded.conversation_guid != '' THEN excluded.conversation_guid ELSE messages.conversation_guid END,
	internet_message_id = CASE WHEN excluded.normalized_message_id != '' THEN excluded.internet_message_id ELSE messages.internet_message_id END,
	normalized_message_id = CASE WHEN excluded.normalized_message_id != '' THEN excluded.normalized_message_id ELSE messages.normalized_message_id END,
	subject = excluded.subject,
	sender_name = excluded.sender_name,
	sender_email = excluded.sender_email,
	to_json = excluded.to_json,
	cc_json = excluded.cc_json,
	received_at = excluded.received_at,
	body_preview = excluded.body_preview,
	is_read = excluded.is_read,
	has_attachments = excluded.has_attachments,
	local_starred = CASE WHEN excluded.local_starred = 1 THEN 1 ELSE messages.local_starred END,
	flag_status = CASE WHEN excluded.flag_status != '' THEN excluded.flag_status ELSE messages.flag_status END,
	importance = CASE WHEN excluded.importance != '' THEN excluded.importance ELSE messages.importance END,
	last_verb = CASE WHEN excluded.last_verb != '' THEN excluded.last_verb ELSE messages.last_verb END,
	categories_json = CASE WHEN excluded.categories_json != '[]' THEN excluded.categories_json ELSE messages.categories_json END,
	meeting_json = CASE WHEN excluded.meeting_json != '' THEN excluded.meeting_json ELSE messages.meeting_json END,
	source = CASE WHEN messages.source = 'local' OR excluded.source = 'local' THEN 'local' ELSE excluded.source END
`)
	if err != nil {
		return err
	}
	defer stmt.Close()

	reconcileIDs := make([]string, 0, len(messages))
	ftsEntries := make([]ftsMessageEntry, 0, len(messages))
	for _, m := range messages {
		finalTo := nonNilAddresses(m.To)
		finalCc := nonNilAddresses(m.Cc)
		targetID := m.ID
		key := m.AccountID + "\x00" + m.RemoteID
		if ex, ok := existingByAccRemote[key]; ok {
			if strings.TrimSpace(ex.id) != "" {
				targetID = ex.id
			}
			finalTo = mergeUpsertedRecipientList(ex.to, finalTo)
			finalCc = mergeUpsertedRecipientList(ex.cc, finalCc)
			existingByAccRemote[key] = existingRecipientSnapshot{id: targetID, to: finalTo, cc: finalCc}
		} else {
			existingByAccRemote[key] = existingRecipientSnapshot{id: targetID, to: finalTo, cc: finalCc}
		}
		toJSON, _ := json.Marshal(finalTo)
		ccJSON, _ := json.Marshal(finalCc)
		catsJSON, _ := json.Marshal(nonNilStrings(m.Categories))
		meetingJSON := marshalMeetingInfo(m.Meeting)
		imp := normalizeImportance(m.Importance)
		flagSt := normalizeFlagStatus(m.FlagStatus, m.LocalStarred)
		convGUID := m.ConversationGUID
		if convGUID == "" {
			convGUID = extractConversationGUID(m.ConversationID)
		}
		normMID := normalizeMessageID(m.InternetMessageID)
		storedMID := ""
		if normMID != "" {
			storedMID = m.InternetMessageID
		}
		src := strings.TrimSpace(m.Source)
		if src == "" {
			src = "local"
		}
		if _, err := stmt.Exec(
			m.ID, m.AccountID, m.FolderID, m.RemoteID, m.EASRemoteID, m.ConversationID, convGUID, storedMID, normMID,
			m.Subject, m.SenderName, m.SenderEmail, string(toJSON), string(ccJSON), m.ReceivedAt,
			m.BodyPreview, boolToInt(m.IsRead), boolToInt(m.HasAttachments),
			boolToInt(m.LocalStarred), flagSt, imp, strings.TrimSpace(m.LastVerb), string(catsJSON), meetingJSON,
			boolToInt(m.LocalArchived), m.LocalSnoozedUntil,
			boolToInt(m.BodyCached), src,
		); err != nil {
			return err
		}
		ftsEntries = append(ftsEntries, newFTSEntry(targetID, m))
		reconcileIDs = append(reconcileIDs, targetID)
	}
	if err := refreshMessagesFTSTx(tx, ftsEntries); err != nil {
		return err
	}
	if err := reconcileUpsertedSiblingsTx(tx, reconcileIDs); err != nil {
		return err
	}
	return tx.Commit()
}

// UpsertMessageSummariesDual 双通道邮件无重复合并：按协议 ID + 16 字节 ConversationGUID + 秒级时间 + 发件人双向精准去重，保留已有 L2/L3 缓存。
func (s *MailStore) UpsertMessageSummariesDual(messages []MessageSummary, viaEAS bool) error {
	_, _, err := s.upsertMessageSummariesDual(messages, viaEAS)
	return err
}

// UpsertMessageSummariesDualTracked 与 UpsertMessageSummariesDual 合并规则完全一致，但额外返回本次真正新插入（非合并更新）的邮件摘要，
// 供后台轮询/实时推送精确识别真正新到的邮件，避免双通道切换（EAS 收取后 EWS 再同步导致 remote_id 变化）时重复计未读或重复通知。
func (s *MailStore) UpsertMessageSummariesDualTracked(messages []MessageSummary, viaEAS bool) ([]MessageSummary, error) {
	inserted, _, err := s.upsertMessageSummariesDual(messages, viaEAS)
	return inserted, err
}

// UpsertMessageSummariesDualIdentities 入库并返回与入参等长的实际身份。
// ID 是本次真正写下或合并到的本地 id；该条没有写入成功时 ID 为空。remote id 可能已换成稳定键或已有行，不能再拿入参里的 EWS LongId 反查。
func (s *MailStore) UpsertMessageSummariesDualIdentities(messages []MessageSummary, viaEAS bool) ([]MessageSummary, error) {
	_, stored, err := s.upsertMessageSummariesDual(messages, viaEAS)
	return stored, err
}

func (s *MailStore) upsertMessageSummariesDual(messages []MessageSummary, viaEAS bool) ([]MessageSummary, []MessageSummary, error) {
	return s.upsertMessageSummariesDualWithHints(messages, viaEAS, nil)
}

func (s *MailStore) upsertMessageSummariesDualWithHints(messages []MessageSummary, viaEAS bool, prevEASByID map[string]string) ([]MessageSummary, []MessageSummary, error) {
	inserted := make([]MessageSummary, 0)
	stored := make([]MessageSummary, len(messages))
	if len(messages) == 0 {
		return inserted, stored, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.Begin()
	if err != nil {
		return inserted, nil, err
	}
	defer tx.Rollback()

	// EAS ServerId 可在服务端复用；同一目录下只允许最新确认的邮件持有该映射，其余冲突映射立即清空，避免后续取正文/回写命中错项。
	clearEASConflicts := func(accountID, folderID, easID, keepMessageID string) error {
		easID = strings.TrimSpace(easID)
		if easID == "" {
			return nil
		}
		_, err := tx.Exec(`
UPDATE messages SET eas_remote_id = ''
WHERE account_id = ? AND folder_id = ? AND eas_remote_id = ? AND id != ?`,
			accountID, folderID, easID, keepMessageID)
		return err
	}

	// 同批次内强制一对一认领本地行，防止多条无强标识邮件重刷时相互抢占同一行或覆写既有 ServerId。
	claimedIDs := make(map[string]bool, len(messages))

	type fpCandidate struct {
		id          string
		remoteID    string
		easRemoteID string
		hasRecip    bool
	}
	findMatchByFingerprint := func(accID, folderID, convGUID, normalizedMID string, receivedAt int64, senderEmail, subject string, incomingTo, incomingCc []EmailAddress, easID string, onlyEASPrefix bool) (string, []fpCandidate) {
		prefixFilter := ""
		if onlyEASPrefix {
			prefixFilter = " AND remote_id LIKE 'eas:%'"
		}
		scanMatch := func(query string, args ...any) (matchedID string, ambiguous []fpCandidate) {
			rows, err := tx.Query(query, args...)
			if err != nil {
				return "", nil
			}
			defer rows.Close()
			var cands []fpCandidate
			trimmedSubj := strings.TrimSpace(subject)
			for rows.Next() {
				var id, remoteID, rowEAS, rowNormMID, rowConvGUID, rowSubject, toRaw, ccRaw string
				if sErr := rows.Scan(&id, &remoteID, &rowEAS, &rowNormMID, &rowConvGUID, &rowSubject, &toRaw, &ccRaw); sErr != nil {
					continue
				}
				if claimedIDs[id] {
					continue
				}
				if normalizedMID != "" && rowNormMID != "" && rowNormMID != normalizedMID {
					continue
				}
				if convGUID != "" && rowConvGUID != "" && rowConvGUID != convGUID {
					continue
				}
				if trimmedSubj != "" && strings.TrimSpace(rowSubject) != "" && !strings.EqualFold(trimmedSubj, strings.TrimSpace(rowSubject)) {
					continue
				}
				var rowTo, rowCc []EmailAddress
				_ = json.Unmarshal([]byte(toRaw), &rowTo)
				_ = json.Unmarshal([]byte(ccRaw), &rowCc)
				if recipientListsConflict(rowTo, incomingTo) || recipientListsConflict(rowCc, incomingCc) {
					continue
				}
				cands = append(cands, fpCandidate{
					id:          id,
					remoteID:    remoteID,
					easRemoteID: strings.TrimSpace(rowEAS),
					hasRecip:    len(rowTo) > 0 || len(rowCc) > 0,
				})
			}
			if len(cands) == 0 {
				return "", nil
			}
			if len(cands) == 1 {
				return cands[0].id, nil
			}
			// 恢复完整摘要时优先过滤掉无收件人的历史空占位行，避免空行拖累成歧义继续增行
			if len(incomingTo) > 0 || len(incomingCc) > 0 {
				var withRecip []fpCandidate
				for _, c := range cands {
					if c.hasRecip {
						withRecip = append(withRecip, c)
					}
				}
				if len(withRecip) == 1 {
					return withRecip[0].id, nil
				}
				if len(withRecip) > 0 {
					cands = withRecip
				}
			}
			// 若目录内仅存在唯一纯 EAS 指纹行且其余同指纹行均为无独立收件人差异的 EWS 共存行，
			// 允许继续绑定该唯一纯 EAS 行；一旦存在多条纯 EAS 候选或无法仅凭收件人消除歧义，则保持未绑定并交由上层核验。
			if len(cands) > 1 && len(incomingTo) == 0 && len(incomingCc) == 0 {
				var easCands []fpCandidate
				for _, c := range cands {
					if strings.HasPrefix(c.remoteID, "eas:") {
						easCands = append(easCands, c)
					}
				}
				if len(easCands) == 1 && !easCands[0].hasRecip {
					return easCands[0].id, nil
				}
			}
			return "", cands
		}
		if convGUID != "" {
			q := `SELECT id, remote_id, eas_remote_id, normalized_message_id, conversation_guid, subject, to_json, cc_json FROM messages WHERE account_id = ? AND folder_id = ? AND conversation_guid = ? AND ABS(received_at - ?) <= 5000 AND lower(sender_email) = lower(?)` + prefixFilter + ` ORDER BY CASE WHEN remote_id LIKE 'eas:%' THEN 0 ELSE 1 END, length(remote_id), id`
			if id, amb := scanMatch(q, accID, folderID, convGUID, receivedAt, senderEmail); id != "" {
				return id, nil
			} else if len(amb) > 0 {
				return "", amb
			}
		}
		q2 := `SELECT id, remote_id, eas_remote_id, normalized_message_id, conversation_guid, subject, to_json, cc_json FROM messages WHERE account_id = ? AND folder_id = ? AND ABS(received_at - ?) <= 3000 AND lower(sender_email) = lower(?) AND subject = ?` + prefixFilter + ` ORDER BY CASE WHEN remote_id LIKE 'eas:%' THEN 0 ELSE 1 END, length(remote_id), id`
		if id, amb := scanMatch(q2, accID, folderID, receivedAt, senderEmail, subject); id != "" {
			return id, nil
		} else if len(amb) > 0 {
			return "", amb
		}
		return "", nil
	}

	// RFC 5322 Message-ID 规范化（去尖括号与首尾空白）后作为跨协议首选匹配键；
	// 同批次出现重复 Message-ID 时视为不可靠，退回内容指纹，避免弱键硬并。
	midCounts := make(map[string]int, len(messages))
	for _, m := range messages {
		if mid := normalizeMessageID(m.InternetMessageID); mid != "" {
			midCounts[mid]++
		}
	}
	findMatchByMessageID := func(accID, folderID, convGUID, rawMID, senderEmail, subject string, receivedAt int64, incomingTo, incomingCc []EmailAddress, incomingViaEAS bool) (matchedID string, rejectedByConflict bool) {
		mid := normalizeMessageID(rawMID)
		if mid == "" {
			return "", false
		}
		rows, err := tx.Query(`
SELECT id, remote_id, conversation_guid, received_at, sender_email, subject, to_json, cc_json FROM messages
WHERE account_id = ? AND folder_id = ?
	AND normalized_message_id = ?`, accID, folderID, mid)
		if err != nil {
			return "", false
		}
		defer rows.Close()
		type candidateRow struct {
			id, remoteID, convGUID string
			receivedAt             int64
			senderEmail, subject   string
			toRaw, ccRaw           string
		}
		var rowsFound []candidateRow
		for rows.Next() {
			var c candidateRow
			if err := rows.Scan(&c.id, &c.remoteID, &c.convGUID, &c.receivedAt, &c.senderEmail, &c.subject, &c.toRaw, &c.ccRaw); err != nil {
				return "", false
			}
			if claimedIDs[c.id] {
				continue
			}
			rowsFound = append(rowsFound, c)
		}
		if len(rowsFound) != 1 {
			return "", false
		}
		cand := rowsFound[0]
		if convGUID != "" && cand.convGUID != "" && convGUID != cand.convGUID {
			return "", true
		}
		trimmedInSender := strings.TrimSpace(senderEmail)
		trimmedRowSender := strings.TrimSpace(cand.senderEmail)
		if trimmedInSender != "" && trimmedRowSender != "" && !strings.EqualFold(trimmedInSender, trimmedRowSender) {
			return "", true
		}
		sameProtocol := incomingViaEAS == strings.HasPrefix(cand.remoteID, "eas:")
		if sameProtocol {
			trimmedInSubj := strings.TrimSpace(subject)
			trimmedRowSubj := strings.TrimSpace(cand.subject)
			if trimmedInSubj != "" && trimmedRowSubj != "" && !strings.EqualFold(trimmedInSubj, trimmedRowSubj) {
				return "", true
			}
			if receivedAt > 0 && cand.receivedAt > 0 && absInt64(receivedAt-cand.receivedAt) > 5000 {
				return "", true
			}
		} else if receivedAt > 0 && cand.receivedAt > 0 && absInt64(receivedAt-cand.receivedAt) > 10*60*1000 {
			// 跨协议升级严格限定在 <= 10 分钟容差内，超过 10 分钟直接视为不同邮件，禁止把旧正文与新邮件合并
			return "", true
		}
		var rowTo, rowCc []EmailAddress
		_ = json.Unmarshal([]byte(cand.toRaw), &rowTo)
		_ = json.Unmarshal([]byte(cand.ccRaw), &rowCc)
		if recipientListsConflict(rowTo, incomingTo) || recipientListsConflict(rowCc, incomingCc) {
			return "", true
		}
		return cand.id, false
	}

	rememberStored := func(i int, id string) {
		id = strings.TrimSpace(id)
		if id == "" || i < 0 || i >= len(stored) {
			return
		}
		claimedIDs[id] = true
		var folderID, remoteID string
		if err := tx.QueryRow(`SELECT folder_id, remote_id FROM messages WHERE id = ?`, id).Scan(&folderID, &remoteID); err != nil {
			return
		}
		stored[i] = MessageSummary{
			ID:        id,
			AccountID: messages[i].AccountID,
			FolderID:  folderID,
			RemoteID:  remoteID,
		}
	}

	// 先匹配携带唯一 Message-ID 或收件人列表的摘要以完成一对一占坑，再匹配缺 To 摘要，避免缺 To 条目误抢另一封邮件的位置。
	orderedIndices := make([]int, 0, len(messages))
	deferredIndices := make([]int, 0)
	for i, m := range messages {
		mid := normalizeMessageID(m.InternetMessageID)
		if (mid != "" && midCounts[mid] == 1) || len(m.To) > 0 || len(m.Cc) > 0 {
			orderedIndices = append(orderedIndices, i)
		} else {
			deferredIndices = append(deferredIndices, i)
		}
	}
	orderedIndices = append(orderedIndices, deferredIndices...)

	// 本批次内收集按指纹遇到多候选歧义且缺收件人的待核验 ServerId，按 (acc, fld, fpKey) 整体替换保存，
	// 绝不盲猜绑定到既有行（防止换号/错绑），也不新增持久化空行。
	type pendingKey struct{ acc, fld, fp string }
	touchedFP := make(map[pendingKey]bool)
	pendingToSave := make(map[pendingKey][]string)

	ftsEntries := make([]ftsMessageEntry, 0, len(messages))
	for _, i := range orderedIndices {
		m := messages[i]
		toJSON, _ := json.Marshal(nonNilAddresses(m.To))
		ccJSON, _ := json.Marshal(nonNilAddresses(m.Cc))
		catsJSON, _ := json.Marshal(nonNilStrings(m.Categories))
		meetingJSON := marshalMeetingInfo(m.Meeting)
		imp := normalizeImportance(m.Importance)
		flagSt := normalizeFlagStatus(m.FlagStatus, m.LocalStarred)
		lastVerb := strings.TrimSpace(m.LastVerb)
		convGUID := m.ConversationGUID
		if convGUID == "" {
			convGUID = extractConversationGUID(m.ConversationID)
		}
		src := strings.TrimSpace(m.Source)
		if src == "" {
			src = "local"
		}
		normalizedMID := normalizeMessageID(m.InternetMessageID)
		reliableMID := normalizedMID != "" && midCounts[normalizedMID] == 1

		storedMID := ""
		if normalizedMID != "" {
			storedMID = m.InternetMessageID
		}

		if viaEAS {
			easID := strings.TrimSpace(m.EASRemoteID)
			if easID == "" {
				easID = strings.TrimSpace(m.RemoteID)
			}
			fpKey := easStableRemoteKey(m.FolderID, convGUID, storedMID, m.ReceivedAt, m.SenderEmail, m.Subject)
			pk := pendingKey{acc: m.AccountID, fld: m.FolderID, fp: fpKey}
			touchedFP[pk] = true

			var existingID string
			var midRejected bool
			var ambiguousCands []fpCandidate
			if reliableMID {
				existingID, midRejected = findMatchByMessageID(m.AccountID, m.FolderID, convGUID, normalizedMID, m.SenderEmail, m.Subject, m.ReceivedAt, m.To, m.Cc, true)
			}
			// 绝不单独用易变的 eas_remote_id (如 17:1) 匹配，强制在同 folder_id 下按内容指纹匹配；若 Message-ID 已判冲突则拒绝退回。
			if existingID == "" && !midRejected {
				existingID, ambiguousCands = findMatchByFingerprint(m.AccountID, m.FolderID, convGUID, normalizedMID, m.ReceivedAt, m.SenderEmail, m.Subject, m.To, m.Cc, easID, false)
			}
			// 仅当入参本身没有可区分收件人且本地存在 >= 2 个未认领候选时：
			// 严禁拿 prevEASByID 或候选顺序直接猜测绑定，而是清空歧义候选的 eas_remote_id 并记为待核验候选，保留原缓存与原行数。
			if existingID == "" && !midRejected && len(ambiguousCands) > 0 {
				for _, c := range ambiguousCands {
					if c.easRemoteID != "" {
						if _, err := tx.Exec(`UPDATE messages SET eas_remote_id = '' WHERE id = ? AND eas_remote_id != ''`, c.id); err != nil {
							return inserted, nil, err
						}
					}
				}
				if easID != "" {
					pendingToSave[pk] = append(pendingToSave[pk], easID)
				}
				continue
			}
			fpAmbiguous := false
			if existingID != "" {
				if err := clearEASConflicts(m.AccountID, m.FolderID, easID, existingID); err != nil {
					return inserted, nil, err
				}
				mergedTo, mergedCc := mergeExistingRecipientJSONTx(tx, existingID, m.To, m.Cc)
				rawMergedTo, _ := json.Marshal(mergedTo)
				rawMergedCc, _ := json.Marshal(mergedCc)
				if _, err := tx.Exec(`
UPDATE messages
SET eas_remote_id = ?,
	conversation_guid = CASE WHEN conversation_guid = '' THEN ? ELSE conversation_guid END,
	internet_message_id = CASE WHEN ? != '' THEN ? ELSE internet_message_id END,
	normalized_message_id = CASE WHEN ? != '' THEN ? ELSE normalized_message_id END,
	to_json = ?,
	cc_json = ?,
	body_preview = CASE WHEN body_preview = '' AND ? != '' THEN ? ELSE body_preview END,
	is_read = ?,
	local_starred = CASE WHEN ? = 1 THEN 1 ELSE local_starred END,
	flag_status = CASE WHEN ? != '' THEN ? ELSE flag_status END,
	importance = CASE WHEN ? != 'normal' THEN ? ELSE importance END,
	last_verb = CASE WHEN ? != '' THEN ? ELSE last_verb END,
	categories_json = CASE WHEN ? != '[]' THEN ? ELSE categories_json END,
	meeting_json = CASE WHEN ? != '' THEN ? ELSE meeting_json END,
	source = CASE WHEN source = 'local' OR ? = 'local' THEN 'local' ELSE source END
WHERE id = ?`, easID, convGUID, normalizedMID, storedMID, normalizedMID, normalizedMID, string(rawMergedTo), string(rawMergedCc), m.BodyPreview, m.BodyPreview, boolToInt(m.IsRead), boolToInt(m.LocalStarred),
					flagSt, flagSt, imp, imp, lastVerb, lastVerb, string(catsJSON), string(catsJSON), meetingJSON, meetingJSON, src, existingID); err != nil {
					return inserted, nil, err
				}
				rememberStored(i, existingID)
				continue
			}
			baseRemote := easStableRemoteKey(m.FolderID, convGUID, storedMID, m.ReceivedAt, m.SenderEmail, m.Subject)
			newRemote := baseRemote
			var conflictID string
			for suffix := 0; ; suffix++ {
				candRemote := baseRemote
				if suffix > 0 {
					candRemote = fmt.Sprintf("%s#%d", baseRemote, suffix)
				}
				var rowID, rowNormMID, rowConvGUID, rowSender, rowSubject, rowToRaw, rowCcRaw string
				var rowReceivedAt int64
				qErr := tx.QueryRow(`SELECT id, normalized_message_id, conversation_guid, received_at, sender_email, subject, to_json, cc_json FROM messages WHERE account_id = ? AND remote_id = ? LIMIT 1`,
					m.AccountID, candRemote).Scan(&rowID, &rowNormMID, &rowConvGUID, &rowReceivedAt, &rowSender, &rowSubject, &rowToRaw, &rowCcRaw)
				if errors.Is(qErr, sql.ErrNoRows) {
					newRemote = candRemote
					conflictID = ""
					break
				}
				if qErr != nil {
					return inserted, nil, qErr
				}
				if claimedIDs[rowID] || fpAmbiguous || midRejected {
					continue
				}
				var rowTo, rowCc []EmailAddress
				_ = json.Unmarshal([]byte(rowToRaw), &rowTo)
				_ = json.Unmarshal([]byte(rowCcRaw), &rowCc)
				midConflict := normalizedMID != "" && rowNormMID != "" && normalizedMID != rowNormMID
				guidConflict := convGUID != "" && rowConvGUID != "" && convGUID != rowConvGUID
				inSender := strings.TrimSpace(m.SenderEmail)
				exSender := strings.TrimSpace(rowSender)
				senderConflict := inSender != "" && exSender != "" && !strings.EqualFold(inSender, exSender)
				subjectConflict := strings.TrimSpace(m.Subject) != "" && strings.TrimSpace(rowSubject) != "" && !strings.EqualFold(strings.TrimSpace(m.Subject), strings.TrimSpace(rowSubject))
				timeConflict := m.ReceivedAt > 0 && rowReceivedAt > 0 && absInt64(m.ReceivedAt-rowReceivedAt) > 5000
				recipConflict := recipientListsConflict(rowTo, m.To) || recipientListsConflict(rowCc, m.Cc)
				omittedRecipConflict := len(m.To) == 0 && len(m.Cc) == 0 && (len(rowTo) > 0 || len(rowCc) > 0)
				if !midConflict && !guidConflict && !senderConflict && !subjectConflict && !timeConflict && !recipConflict && !omittedRecipConflict {
					newRemote = candRemote
					conflictID = rowID
					break
				}
			}
			newID := messageLocalID(m.AccountID, newRemote)
			targetID := newID
			mergedTo := nonNilAddresses(m.To)
			mergedCc := nonNilAddresses(m.Cc)
			if conflictID != "" {
				targetID = conflictID
				mergedTo, mergedCc = mergeExistingRecipientJSONTx(tx, conflictID, mergedTo, mergedCc)
			}
			rawMergedTo, _ := json.Marshal(mergedTo)
			rawMergedCc, _ := json.Marshal(mergedCc)
			if err := clearEASConflicts(m.AccountID, m.FolderID, easID, targetID); err != nil {
				return inserted, nil, err
			}
			if _, err := tx.Exec(`
INSERT INTO messages (
	id, account_id, folder_id, remote_id, eas_remote_id, conversation_id, conversation_guid, internet_message_id, normalized_message_id,
	subject, sender_name, sender_email, to_json, cc_json, received_at,
	body_preview, is_read, has_attachments, local_starred, flag_status, importance, last_verb, categories_json, meeting_json,
	local_archived, local_snoozed_until, body_cached, source
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(account_id, remote_id) DO UPDATE SET
	eas_remote_id = excluded.eas_remote_id,
	conversation_guid = CASE WHEN messages.conversation_guid = '' THEN excluded.conversation_guid ELSE messages.conversation_guid END,
	internet_message_id = CASE WHEN excluded.normalized_message_id != '' THEN excluded.internet_message_id ELSE messages.internet_message_id END,
	normalized_message_id = CASE WHEN excluded.normalized_message_id != '' THEN excluded.normalized_message_id ELSE messages.normalized_message_id END,
	to_json = excluded.to_json,
	cc_json = excluded.cc_json,
	body_preview = CASE WHEN excluded.body_preview != '' THEN excluded.body_preview ELSE messages.body_preview END,
	is_read = excluded.is_read,
	local_starred = CASE WHEN excluded.local_starred = 1 THEN 1 ELSE messages.local_starred END,
	flag_status = CASE WHEN excluded.flag_status != '' THEN excluded.flag_status ELSE messages.flag_status END,
	importance = CASE WHEN excluded.importance != 'normal' THEN excluded.importance ELSE messages.importance END,
	last_verb = CASE WHEN excluded.last_verb != '' THEN excluded.last_verb ELSE messages.last_verb END,
	categories_json = CASE WHEN excluded.categories_json != '[]' THEN excluded.categories_json ELSE messages.categories_json END,
	meeting_json = CASE WHEN excluded.meeting_json != '' THEN excluded.meeting_json ELSE messages.meeting_json END,
	source = CASE WHEN messages.source = 'local' OR excluded.source = 'local' THEN 'local' ELSE excluded.source END
`, newID, m.AccountID, m.FolderID, newRemote, easID, m.ConversationID, convGUID, storedMID, normalizedMID,
				m.Subject, m.SenderName, m.SenderEmail, string(rawMergedTo), string(rawMergedCc), m.ReceivedAt,
				m.BodyPreview, boolToInt(m.IsRead), boolToInt(m.HasAttachments),
				boolToInt(m.LocalStarred), flagSt, imp, lastVerb, string(catsJSON), meetingJSON,
				boolToInt(m.LocalArchived), m.LocalSnoozedUntil, boolToInt(m.BodyCached), src); err != nil {
				return inserted, nil, err
			}
			ftsEntries = append(ftsEntries, newFTSEntry(targetID, m))
			rememberStored(i, targetID)
			if conflictID == "" {
				inserted = append(inserted, MessageSummary{
					ID:          targetID,
					AccountID:   m.AccountID,
					FolderID:    m.FolderID,
					RemoteID:    newRemote,
					EASRemoteID: easID,
					Subject:     m.Subject,
					SenderName:  m.SenderName,
					SenderEmail: m.SenderEmail,
					ReceivedAt:  m.ReceivedAt,
					IsRead:      m.IsRead,
				})
			}
		} else {
			// EWS 同步：先查同 remote_id；未命中再按规范化 RFC 5322 Message-ID 匹配（同协议校验标题与时间窗口），最后按同指纹升级外网 EAS 先收下的记录
			var existingID string
			var midRejected bool
			_ = tx.QueryRow(`SELECT id FROM messages WHERE account_id = ? AND remote_id = ? LIMIT 1`, m.AccountID, m.RemoteID).Scan(&existingID)
			if existingID == "" && reliableMID {
				existingID, midRejected = findMatchByMessageID(m.AccountID, m.FolderID, convGUID, normalizedMID, m.SenderEmail, m.Subject, m.ReceivedAt, m.To, m.Cc, false)
			}
			if existingID == "" && !midRejected {
				var ambCands []fpCandidate
				existingID, ambCands = findMatchByFingerprint(m.AccountID, m.FolderID, convGUID, normalizedMID, m.ReceivedAt, m.SenderEmail, m.Subject, m.To, m.Cc, "", true)
				if existingID == "" && len(ambCands) == 1 {
					existingID = ambCands[0].id
				}
			}
			if existingID != "" {
				mergedTo, mergedCc := mergeExistingRecipientJSONTx(tx, existingID, m.To, m.Cc)
				rawMergedTo, _ := json.Marshal(mergedTo)
				rawMergedCc, _ := json.Marshal(mergedCc)
				if _, err := tx.Exec(`
UPDATE messages
SET remote_id = ?,
	folder_id = CASE WHEN ? != '' THEN ? ELSE folder_id END,
	conversation_id = ?,
	conversation_guid = CASE WHEN ? != '' THEN ? ELSE conversation_guid END,
	internet_message_id = CASE WHEN ? != '' THEN ? ELSE internet_message_id END,
	normalized_message_id = CASE WHEN ? != '' THEN ? ELSE normalized_message_id END,
	subject = ?,
	sender_name = ?,
	sender_email = ?,
	to_json = ?,
	cc_json = ?,
	body_preview = CASE WHEN ? != '' THEN ? ELSE body_preview END,
	is_read = ?,
	has_attachments = ?,
	local_starred = CASE WHEN ? = 1 THEN 1 ELSE local_starred END,
	flag_status = CASE WHEN ? != '' THEN ? ELSE flag_status END,
	importance = ?,
	last_verb = CASE WHEN ? != '' THEN ? ELSE last_verb END,
	categories_json = ?,
	meeting_json = CASE WHEN ? != '' THEN ? ELSE meeting_json END,
	source = CASE WHEN source = 'local' OR ? = 'local' THEN 'local' ELSE source END
WHERE id = ?`,
					m.RemoteID, m.FolderID, m.FolderID, m.ConversationID, convGUID, convGUID,
					normalizedMID, storedMID, normalizedMID, normalizedMID,
					m.Subject, m.SenderName, m.SenderEmail, string(rawMergedTo), string(rawMergedCc),
					m.BodyPreview, m.BodyPreview, boolToInt(m.IsRead), boolToInt(m.HasAttachments),
					boolToInt(m.LocalStarred), flagSt, flagSt, imp, lastVerb, lastVerb, string(catsJSON), meetingJSON, meetingJSON, src, existingID); err != nil {
					return inserted, nil, err
				}
				ftsEntries = append(ftsEntries, newFTSEntry(existingID, m))
				rememberStored(i, existingID)
				continue
			}
			if _, err := tx.Exec(`
INSERT INTO messages (
	id, account_id, folder_id, remote_id, eas_remote_id, conversation_id, conversation_guid, internet_message_id, normalized_message_id,
	subject, sender_name, sender_email, to_json, cc_json, received_at,
	body_preview, is_read, has_attachments, local_starred, flag_status, importance, last_verb, categories_json, meeting_json,
	local_archived, local_snoozed_until, body_cached, source
) VALUES (?, ?, ?, ?, '', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
`, m.ID, m.AccountID, m.FolderID, m.RemoteID, m.ConversationID, convGUID, storedMID, normalizedMID,
				m.Subject, m.SenderName, m.SenderEmail, string(toJSON), string(ccJSON), m.ReceivedAt,
				m.BodyPreview, boolToInt(m.IsRead), boolToInt(m.HasAttachments),
				boolToInt(m.LocalStarred), flagSt, imp, lastVerb, string(catsJSON), meetingJSON,
				boolToInt(m.LocalArchived), m.LocalSnoozedUntil, boolToInt(m.BodyCached), src); err != nil {
				return inserted, nil, err
			}
			ftsEntries = append(ftsEntries, newFTSEntry(m.ID, m))
			rememberStored(i, m.ID)
			inserted = append(inserted, m)
		}
	}
	if viaEAS {
		nowMS := time.Now().UnixMilli()
		genByFolder := make(map[string]int64)
		for pk := range touchedFP {
			if _, err := tx.Exec(`DELETE FROM eas_pending_mappings WHERE account_id = ? AND folder_id = ? AND fp_key = ?`, pk.acc, pk.fld, pk.fp); err != nil {
				return inserted, nil, err
			}
			pendingList := pendingToSave[pk]
			if len(pendingList) == 0 {
				continue
			}
			fldKey := pk.acc + "\x00" + pk.fld
			gen, ok := genByFolder[fldKey]
			if !ok {
				var gErr error
				gen, gErr = nextEASFolderGenerationTx(tx, pk.acc, pk.fld)
				if gErr != nil {
					return inserted, nil, gErr
				}
				genByFolder[fldKey] = gen
			}
			for _, easID := range pendingList {
				if _, err := tx.Exec(`INSERT OR REPLACE INTO eas_pending_mappings (account_id, folder_id, fp_key, eas_remote_id, sync_generation, updated_at) VALUES (?, ?, ?, ?, ?, ?)`,
					pk.acc, pk.fld, pk.fp, easID, gen, nowMS); err != nil {
					return inserted, nil, err
				}
			}
		}
	}
	if err := refreshMessagesFTSTx(tx, ftsEntries); err != nil {
		return inserted, nil, err
	}
	reconcileIDs := make([]string, 0, len(stored))
	for i := range stored {
		if stored[i].ID != "" {
			reconcileIDs = append(reconcileIDs, stored[i].ID)
		}
	}
	if err := reconcileUpsertedSiblingsTx(tx, reconcileIDs); err != nil {
		return inserted, nil, err
	}
	if err := tx.Commit(); err != nil {
		return inserted, nil, err
	}
	return inserted, stored, nil
}

func (s *MailStore) ListMessages(q MessageListQuery) ([]MessageSummary, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	limit := q.Limit
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	offset := q.Offset
	if offset < 0 {
		offset = 0
	}

	// 正常收件箱/文件夹视图始终排除零散远端历史搜索缓存（source = 'remote-search'），保证历史时间线连续不断层
	conditions := []string{"m.source != 'remote-search'"}
	var args []any

	if q.AccountID != "" && q.AccountID != "all" {
		conditions = append(conditions, "m.account_id = ?")
		args = append(args, q.AccountID)
	} else {
		conditions = append(conditions, "a.paused = 0")
	}

	switch q.View {
	case "folder":
		if q.FolderID != "" {
			conditions = append(conditions, "m.folder_id = ?")
			args = append(args, q.FolderID)
		}
		conditions = append(conditions, "m.local_archived = 0")
	case "unread":
		conditions = append(conditions, "m.is_read = 0 AND m.local_archived = 0")
	case "starred":
		conditions = append(conditions, "m.local_starred = 1")
	case "snoozed":
		conditions = append(conditions, "m.local_snoozed_until != '' AND m.local_archived = 0")
	case "archived":
		conditions = append(conditions, "m.local_archived = 1")
	default: // inbox 聚合视图：只看收件箱类文件夹里未本地归档/未延后的邮件
		conditions = append(conditions, "f.folder_type = 'inbox' AND m.local_archived = 0 AND m.local_snoozed_until = ''")
	}

	whereClause := ""
	if len(conditions) > 0 {
		whereClause = "WHERE " + strings.Join(conditions, " AND ")
	}

	query := fmt.Sprintf(`
SELECT m.id, m.account_id, m.folder_id, m.remote_id, m.eas_remote_id, m.conversation_id, m.conversation_guid, m.internet_message_id,
	m.subject, m.sender_name, m.sender_email, m.to_json, m.cc_json, m.received_at,
	m.body_preview, m.is_read, m.has_attachments, m.local_starred, m.flag_status, m.importance, m.last_verb, m.categories_json, m.meeting_json, m.local_archived,
	m.local_snoozed_until, m.body_cached, (m.eas_remote_id != '') AS has_eas_identity
FROM messages m
JOIN folders f ON f.id = m.folder_id
JOIN accounts a ON a.id = m.account_id
%s
ORDER BY m.received_at DESC
LIMIT ? OFFSET ?`, whereClause)
	args = append(args, limit, offset)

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

// messageIdentityByRemote 返回同账号同 remote id 已落库的本地 id 与文件夹。
// ON CONFLICT(account_id, remote_id) 会保留旧 id，搜索结果必须用这条实际 id。
func (s *MailStore) messageIdentityByRemote(accountID, remoteID string) (messageID, folderID string, ok bool) {
	accountID = strings.TrimSpace(accountID)
	remoteID = strings.TrimSpace(remoteID)
	if accountID == "" || remoteID == "" {
		return "", "", false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	err := s.db.QueryRow(
		`SELECT id, folder_id FROM messages WHERE account_id = ? AND remote_id = ? LIMIT 1`,
		accountID, remoteID,
	).Scan(&messageID, &folderID)
	if err != nil || strings.TrimSpace(messageID) == "" {
		return "", "", false
	}
	return messageID, folderID, true
}

// messageFolderID 按远端 id 或本地 id 读取已入库邮件的文件夹。folder_id 为空视为未找到。
func (s *MailStore) messageFolderID(accountID, remoteID, messageID string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var folderID string
	if strings.TrimSpace(accountID) != "" && strings.TrimSpace(remoteID) != "" {
		err := s.db.QueryRow(
			`SELECT folder_id FROM messages WHERE account_id = ? AND remote_id = ? LIMIT 1`,
			accountID, remoteID,
		).Scan(&folderID)
		if err == nil && strings.TrimSpace(folderID) != "" {
			return folderID, true
		}
	}
	if strings.TrimSpace(messageID) == "" {
		return "", false
	}
	err := s.db.QueryRow(`SELECT folder_id FROM messages WHERE id = ?`, messageID).Scan(&folderID)
	if err != nil || strings.TrimSpace(folderID) == "" {
		return "", false
	}
	return folderID, true
}

func (s *MailStore) GetMessageSummary(messageID string) (MessageSummary, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return readMessageSummary(s.db, messageID)
}

type mailReader interface {
	QueryRow(string, ...any) *sql.Row
	Query(string, ...any) (*sql.Rows, error)
}

func readMessageSummary(q mailReader, messageID string) (MessageSummary, error) {
	row := q.QueryRow(`
SELECT id, account_id, folder_id, remote_id, eas_remote_id, conversation_id, conversation_guid, internet_message_id,
	subject, sender_name, sender_email, to_json, cc_json, received_at,
	body_preview, is_read, has_attachments, local_starred, flag_status, importance, last_verb, categories_json, meeting_json, local_archived,
	local_snoozed_until, body_cached, (eas_remote_id != '') AS has_eas_identity
FROM messages WHERE id = ?`, messageID)
	m, err := scanMessageSummary(row)
	if err != nil {
		return MessageSummary{}, err
	}
	m.Source = "local"
	return m, nil
}

// ---- 本地轻量状态操作（严禁向服务器发删改请求） ----

func (s *MailStore) ToggleLocalStar(messageID string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var current int
	if err := s.db.QueryRow(`SELECT local_starred FROM messages WHERE id = ?`, messageID).Scan(&current); err != nil {
		return false, err
	}
	next := 1
	if current != 0 {
		next = 0
	}
	_, err := s.db.Exec(`UPDATE messages SET local_starred = ? WHERE id = ?`, next, messageID)
	return next != 0, err
}

// SetLocalStarred 直接设置本地星标状态（用于远端回写后纠正自愈刷新快照可能覆盖的本地星标）。
func (s *MailStore) SetLocalStarred(messageID string, starred bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`UPDATE messages SET local_starred = ? WHERE id = ?`, boolToInt(starred), messageID)
	return err
}

func (s *MailStore) SetLocalArchived(messageID string, archived bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`UPDATE messages SET local_archived = ? WHERE id = ?`, boolToInt(archived), messageID)
	return err
}

func (s *MailStore) SetLocalSnoozed(messageID string, until string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`UPDATE messages SET local_snoozed_until = ? WHERE id = ?`, until, messageID)
	return err
}

func (s *MailStore) MarkLocalRead(messageID string, isRead bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`UPDATE messages SET is_read = ? WHERE id = ?`, boolToInt(isRead), messageID)
	return err
}

// SetMessageAutomated 记录 L2 协议头检测到的程序自动/代发邮件标记（仅本地元数据）。
func (s *MailStore) SetMessageAutomated(messageID string, isAutomated bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`UPDATE messages SET is_automated = ? WHERE id = ?`, boolToInt(isAutomated), messageID)
	return err
}

// ---- L2 正文按需缓存 + LRU 自动淘汰 ----

func (s *MailStore) GetCachedBody(messageID string) (bodyType, bodyHTML, bodyText string, ok bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	err = s.db.QueryRow(`SELECT body_type, body_html, body_text FROM message_bodies WHERE message_id = ?`, messageID).
		Scan(&bodyType, &bodyHTML, &bodyText)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", "", false, nil
	}
	if err != nil {
		return "", "", "", false, err
	}
	_, _ = s.db.Exec(`UPDATE message_bodies SET last_accessed_at = ? WHERE message_id = ?`, time.Now().UnixMilli(), messageID)
	return bodyType, bodyHTML, bodyText, true, nil
}

// GetCachedBodyChecked 在读取 L2 正文缓存时校验缓存版本与邮件身份指纹；
// 命中历史未验证版本或邮件身份已变化的脏缓存时自动失效（连同附件与 FTS 正文），交由上层重新按需拉取并校验归属。
func (s *MailStore) GetCachedBodyChecked(messageID string, summary MessageSummary) (bodyType, bodyHTML, bodyText string, ok bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var version int
	var origin string
	err = s.db.QueryRow(`SELECT body_type, body_html, body_text, cache_version, origin_fingerprint FROM message_bodies WHERE message_id = ?`, messageID).
		Scan(&bodyType, &bodyHTML, &bodyText, &version, &origin)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", "", false, nil
	}
	if err != nil {
		return "", "", "", false, err
	}
	expected := messageBodyFingerprint(summary)
	if version < bodyCacheVersion || (origin != "" && expected != "" && origin != expected) {
		tx, tErr := s.db.Begin()
		if tErr != nil {
			return "", "", "", false, tErr
		}
		defer tx.Rollback()
		if _, e := tx.Exec(`DELETE FROM message_bodies WHERE message_id = ?`, messageID); e != nil {
			return "", "", "", false, e
		}
		if _, e := tx.Exec(`DELETE FROM attachments WHERE message_id = ?`, messageID); e != nil {
			return "", "", "", false, e
		}
		if _, e := tx.Exec(`UPDATE messages SET body_cached = 0 WHERE id = ?`, messageID); e != nil {
			return "", "", "", false, e
		}
		var accID, subject, senderName, senderEmail, preview string
		if qErr := tx.QueryRow(`SELECT account_id, subject, sender_name, sender_email, body_preview FROM messages WHERE id = ?`, messageID).
			Scan(&accID, &subject, &senderName, &senderEmail, &preview); qErr == nil {
			_, _ = tx.Exec(`DELETE FROM messages_fts WHERE message_id = ?`, messageID)
			_, _ = tx.Exec(`INSERT INTO messages_fts (message_id, account_id, subject, sender_name, sender_email, body_preview, body_text) VALUES (?, ?, ?, ?, ?, ?, '')`,
				messageID, accID, subject, senderName, senderEmail, preview)
		}
		if cErr := tx.Commit(); cErr != nil {
			return "", "", "", false, cErr
		}
		return "", "", "", false, nil
	}
	_, _ = s.db.Exec(`UPDATE message_bodies SET last_accessed_at = ? WHERE message_id = ?`, time.Now().UnixMilli(), messageID)
	return bodyType, bodyHTML, bodyText, true, nil
}

// GetCachedBodyBcc 读取缓存正文时一并返回该邮件的密送人（用于服务器草稿续写保留密送）。
func (s *MailStore) GetCachedBodyBcc(messageID string) []EmailAddress {
	s.mu.Lock()
	defer s.mu.Unlock()
	var raw string
	if err := s.db.QueryRow(`SELECT bcc_json FROM message_bodies WHERE message_id = ?`, messageID).Scan(&raw); err != nil || strings.TrimSpace(raw) == "" || raw == "[]" {
		return nil
	}
	var out []EmailAddress
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil
	}
	return out
}

func (s *MailStore) SaveCachedBody(messageID, bodyType, bodyHTML, bodyText string, maxCacheMB int) error {
	return s.SaveCachedBodyWithBcc(messageID, bodyType, bodyHTML, bodyText, nil, maxCacheMB)
}

// SaveCachedBodyWithBcc 在缓存正文时一并持久化密送人。
func (s *MailStore) SaveCachedBodyWithBcc(messageID, bodyType, bodyHTML, bodyText string, bcc []EmailAddress, maxCacheMB int) error {
	return s.saveFetchedBody(MessageSummary{ID: messageID}, RemoteBodyResult{BodyType: bodyType, BodyHTML: bodyHTML, BodyText: bodyText, Bcc: bcc}, false, maxCacheMB)
}

func (s *MailStore) saveFetchedBody(summary MessageSummary, remote RemoteBodyResult, viaEAS bool, maxCacheMB int) error {
	messageID, bodyType, bodyHTML, bodyText, bcc := summary.ID, remote.BodyType, remote.BodyHTML, remote.BodyText, remote.Bcc
	s.mu.Lock()
	now := time.Now().UnixMilli()
	byteSize := int64(len(bodyHTML) + len(bodyText))

	tx, err := s.db.Begin()
	if err != nil {
		s.mu.Unlock()
		return err
	}
	latest, err := readMessageSummary(tx, messageID)
	if err != nil {
		tx.Rollback()
		s.mu.Unlock()
		return err
	}
	// 在正文写事务中重新验证，避免网络返回与写入之间新增候选或发生移动。
	if viaEAS {
		status, ambiguous := checkEASResponse(tx, latest, remote, false)
		if latest.AccountID != summary.AccountID || latest.FolderID != summary.FolderID || status == easOwnershipMismatch || (ambiguous && status != easOwnershipMatched) {
			tx.Rollback()
			s.mu.Unlock()
			return errEASFetchedBodyUnverified
		}
	}
	fingerprint := messageBodyFingerprint(latest)
	accID, subject, senderName, senderEmail, preview := latest.AccountID, latest.Subject, latest.SenderName, latest.SenderEmail, latest.BodyPreview
	if _, err := tx.Exec(`
INSERT INTO message_bodies (message_id, body_type, body_html, body_text, bcc_json, byte_size, last_accessed_at, cache_version, origin_fingerprint)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(message_id) DO UPDATE SET
	body_type = excluded.body_type,
	body_html = excluded.body_html,
	body_text = excluded.body_text,
	bcc_json = CASE WHEN excluded.bcc_json != '[]' THEN excluded.bcc_json ELSE message_bodies.bcc_json END,
	byte_size = excluded.byte_size,
	last_accessed_at = excluded.last_accessed_at,
	cache_version = excluded.cache_version,
	origin_fingerprint = excluded.origin_fingerprint
`, messageID, bodyType, bodyHTML, bodyText, bccJSON(bcc), byteSize, now, bodyCacheVersion, fingerprint); err != nil {
		_ = tx.Rollback()
		s.mu.Unlock()
		return err
	}
	if _, err := tx.Exec(`UPDATE messages SET body_cached = 1 WHERE id = ?`, messageID); err != nil {
		_ = tx.Rollback()
		s.mu.Unlock()
		return err
	}
	// 更新 FTS5 让已缓存正文的邮件可被本地全文检索命中
	if accID != "" {
		_, _ = tx.Exec(`DELETE FROM messages_fts WHERE message_id = ?`, messageID)
		_, _ = tx.Exec(`INSERT INTO messages_fts (message_id, account_id, subject, sender_name, sender_email, body_preview, body_text) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			messageID, accID, subject, senderName, senderEmail, preview, bodyText)
	}
	if err := tx.Commit(); err != nil {
		s.mu.Unlock()
		return err
	}
	s.mu.Unlock()

	if maxCacheMB <= 0 {
		maxCacheMB = defaultMaxBodyCacheMB
	}
	return s.EnforceBodyCacheLRU(maxCacheMB)
}

// EnforceBodyCacheLRU 按最近最少使用顺序淘汰超限的本地正文副本，绝不影响元数据与远程服务器。
func (s *MailStore) EnforceBodyCacheLRU(maxCacheMB int) error {
	if maxCacheMB <= 0 {
		maxCacheMB = defaultMaxBodyCacheMB
	}
	return s.enforceBodyCacheBytes(int64(maxCacheMB) * 1024 * 1024)
}

func (s *MailStore) enforceBodyCacheBytes(maxBytes int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	var totalBytes int64
	if err := s.db.QueryRow(`SELECT COALESCE(SUM(byte_size), 0) FROM message_bodies`).Scan(&totalBytes); err != nil {
		return err
	}
	if totalBytes <= maxBytes {
		return nil
	}

	rows, err := s.db.Query(`SELECT message_id, byte_size FROM message_bodies ORDER BY last_accessed_at ASC`)
	if err != nil {
		return err
	}
	type candidate struct {
		id   string
		size int64
	}
	var toEvict []string
	var candidates []candidate
	for rows.Next() {
		var c candidate
		if err := rows.Scan(&c.id, &c.size); err != nil {
			rows.Close()
			return err
		}
		candidates = append(candidates, c)
	}
	rows.Close()

	// 至少保留最新访问的 1 封正文，避免单封大邮件刚拉取就被立刻淘汰
	for i, c := range candidates {
		if totalBytes <= maxBytes || i == len(candidates)-1 {
			break
		}
		toEvict = append(toEvict, c.id)
		totalBytes -= c.size
	}
	if len(toEvict) == 0 {
		return nil
	}

	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, id := range toEvict {
		if _, err := tx.Exec(`DELETE FROM message_bodies WHERE message_id = ?`, id); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE messages SET body_cached = 0 WHERE id = ?`, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ---- L3 附件元信息与按需本地路径 ----

func (s *MailStore) dedupAttachments() {
	rows, err := s.db.Query(`
SELECT id, message_id, name, content_type, size_bytes, is_inline, local_path
FROM attachments
ORDER BY message_id ASC,
	CASE WHEN local_path != '' THEN 0 ELSE 1 END ASC,
	CASE WHEN content_type != '' THEN 0 ELSE 1 END ASC,
	id ASC`)
	if err != nil {
		return
	}
	type attKey struct {
		msgID    string
		name     string
		size     int64
		isInline int
	}
	seen := make(map[attKey]struct{})
	var toDelete []string
	for rows.Next() {
		var id, msgID, name, ct, localPath string
		var size int64
		var isInline int
		if err := rows.Scan(&id, &msgID, &name, &ct, &size, &isInline, &localPath); err != nil {
			continue
		}
		normName := strings.ToLower(strings.TrimSpace(name))
		if normName == "" {
			continue
		}
		k := attKey{msgID: msgID, name: normName, size: size, isInline: isInline}
		if _, exists := seen[k]; exists {
			toDelete = append(toDelete, id)
		} else {
			seen[k] = struct{}{}
		}
	}
	rows.Close()
	if len(toDelete) == 0 {
		return
	}
	tx, err := s.db.Begin()
	if err != nil {
		return
	}
	for _, id := range toDelete {
		_, _ = tx.Exec(`DELETE FROM attachments WHERE id = ?`, id)
	}
	_ = tx.Commit()
}

func (s *MailStore) UpsertAttachments(messageID string, items []AttachmentMeta) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	// 先读取该邮件已有附件，防止 EWS AttachmentId 与 EAS FileReference 交叉拉取产生双份重复附件
	type existingAtt struct {
		id       string
		remoteID string
		name     string
		size     int64
		isInline int
	}
	var existing []existingAtt
	if rows, qErr := tx.Query(`SELECT id, remote_id, name, size_bytes, is_inline FROM attachments WHERE message_id = ?`, messageID); qErr == nil {
		for rows.Next() {
			var e existingAtt
			if err := rows.Scan(&e.id, &e.remoteID, &e.name, &e.size, &e.isInline); err == nil {
				existing = append(existing, e)
			}
		}
		rows.Close()
	}

	stmt, err := tx.Prepare(`
INSERT INTO attachments (id, message_id, remote_id, name, content_type, size_bytes, is_inline, content_id, content_location, local_path)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(message_id, remote_id) DO UPDATE SET
	name = excluded.name,
	content_type = CASE WHEN excluded.content_type != '' THEN excluded.content_type ELSE attachments.content_type END,
	size_bytes = excluded.size_bytes,
	is_inline = excluded.is_inline,
	content_id = CASE WHEN excluded.content_id != '' THEN excluded.content_id ELSE attachments.content_id END,
	content_location = CASE WHEN excluded.content_location != '' THEN excluded.content_location ELSE attachments.content_location END
`)
	if err != nil {
		return err
	}
	defer stmt.Close()

	usedExisting := make(map[string]bool)
	for _, a := range items {
		normName := strings.ToLower(strings.TrimSpace(a.Name))
		inInt := boolToInt(a.IsInline)
		var matchedID string
		for _, e := range existing {
			if usedExisting[e.id] {
				continue
			}
			if e.remoteID == a.RemoteID || (normName != "" && strings.ToLower(strings.TrimSpace(e.name)) == normName && e.size == a.SizeBytes && e.isInline == inInt) {
				matchedID = e.id
				usedExisting[e.id] = true
				break
			}
		}
		if matchedID != "" {
			if _, err := tx.Exec(`
UPDATE attachments
SET remote_id = ?,
	name = ?,
	content_type = CASE WHEN ? != '' THEN ? ELSE content_type END,
	size_bytes = ?,
	is_inline = ?,
	content_id = CASE WHEN ? != '' THEN ? ELSE content_id END,
	content_location = CASE WHEN ? != '' THEN ? ELSE content_location END
WHERE id = ?`, a.RemoteID, a.Name, a.ContentType, a.ContentType, a.SizeBytes, inInt, a.ContentID, a.ContentID, a.ContentLocation, a.ContentLocation, matchedID); err != nil {
				return err
			}
			continue
		}
		if _, err := stmt.Exec(
			a.ID, messageID, a.RemoteID, a.Name, a.ContentType,
			a.SizeBytes, inInt, a.ContentID, a.ContentLocation, a.LocalPath,
		); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *MailStore) ListAttachments(messageID string) ([]AttachmentMeta, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(`
SELECT id, message_id, remote_id, name, content_type, size_bytes, is_inline, content_id, content_location, local_path
FROM attachments WHERE message_id = ? ORDER BY is_inline ASC, name ASC`, messageID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	result := make([]AttachmentMeta, 0)
	for rows.Next() {
		var a AttachmentMeta
		var isInline int
		if err := rows.Scan(
			&a.ID, &a.MessageID, &a.RemoteID, &a.Name, &a.ContentType,
			&a.SizeBytes, &isInline, &a.ContentID, &a.ContentLocation, &a.LocalPath,
		); err != nil {
			return nil, err
		}
		a.IsInline = isInline != 0
		if a.LocalPath != "" {
			if _, statErr := os.Stat(a.LocalPath); statErr == nil {
				a.Downloaded = true
			} else {
				a.LocalPath = ""
			}
		}
		result = append(result, a)
	}
	return result, rows.Err()
}

func (s *MailStore) GetAttachment(attachmentID string) (AttachmentMeta, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var a AttachmentMeta
	var isInline int
	err := s.db.QueryRow(`
SELECT id, message_id, remote_id, name, content_type, size_bytes, is_inline, content_id, content_location, local_path
FROM attachments WHERE id = ?`, attachmentID).Scan(
		&a.ID, &a.MessageID, &a.RemoteID, &a.Name, &a.ContentType,
		&a.SizeBytes, &isInline, &a.ContentID, &a.ContentLocation, &a.LocalPath,
	)
	if err != nil {
		return AttachmentMeta{}, err
	}
	a.IsInline = isInline != 0
	if a.LocalPath != "" {
		if _, statErr := os.Stat(a.LocalPath); statErr == nil {
			a.Downloaded = true
		} else {
			a.LocalPath = ""
		}
	}
	return a, nil
}

func (s *MailStore) SaveAttachmentFile(accountID, messageID, attachmentID, fileName string, data []byte) (string, error) {
	dir := filepath.Join(s.attachmentDir, sanitizePathSegment(accountID), sanitizePathSegment(messageID))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	safeName := sanitizeFileName(fileName)
	target := filepath.Join(dir, safeName)
	if err := os.WriteFile(target, data, 0o600); err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`UPDATE attachments SET local_path = ? WHERE id = ?`, target, attachmentID)
	return target, err
}

// ---- 本地搜索 ----

// emailLikeSearchQuery 判断查询词是不是邮箱或邮箱前缀。这类词按地址边界匹配，避免 li@ 命中 ali@。
func emailLikeSearchQuery(q string) bool {
	if strings.ContainsAny(q, " \t\r\n") {
		return false
	}
	return strings.IndexByte(q, '@') > 0
}

func escapeLikePattern(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r == '\\' || r == '%' || r == '_' {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}

// localSearchPredicate 构造主题、参与人与正文的匹配条件。
// 普通关键词仍做子串匹配，并覆盖收件人、抄送和已缓存的密送。
// 邮箱查询改为地址边界：字段开头，或引号、尖括号、空白和分隔符之后，避免短前缀误命中。
func localSearchPredicate(query string) (string, []any) {
	cols := []string{
		"m.subject",
		"m.sender_name",
		"m.sender_email",
		"m.to_json",
		"m.cc_json",
		"COALESCE(b.bcc_json, '')",
		"m.body_preview",
		"COALESCE(b.body_text, '')",
	}
	var parts []string
	var args []any
	if emailLikeSearchQuery(query) {
		escaped := escapeLikePattern(query)
		patterns := []string{
			escaped + "%",
			"%\"" + escaped + "%",
			"%<" + escaped + "%",
			"% " + escaped + "%",
			"%," + escaped + "%",
			"%;" + escaped + "%",
			"%(" + escaped + "%",
			"%:" + escaped + "%",
			"%\n" + escaped + "%",
			"%\t" + escaped + "%",
		}
		for _, col := range cols {
			for _, pattern := range patterns {
				parts = append(parts, col+" LIKE ? ESCAPE '\\'")
				args = append(args, pattern)
			}
		}
		return strings.Join(parts, " OR "), args
	}
	like := "%" + query + "%"
	for _, col := range cols {
		parts = append(parts, col+" LIKE ?")
		args = append(args, like)
	}
	return strings.Join(parts, " OR "), args
}

func (s *MailStore) SearchLocal(accountID, query string, limit int) ([]MessageSummary, error) {
	q := strings.TrimSpace(query)
	if q == "" {
		return []MessageSummary{}, nil
	}
	if limit <= 0 || limit > 100 {
		limit = 30
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	predicate, matchArgs := localSearchPredicate(q)
	var (
		rows *sql.Rows
		err  error
	)

	// LIKE 覆盖主题、发件人、收件人、抄送、密送、预览和正文，保证中文短词与只出现在参与人里的邮件都能命中
	const searchColumns = `
SELECT DISTINCT m.id, m.account_id, m.folder_id, m.remote_id, m.eas_remote_id, m.conversation_id, m.conversation_guid, m.internet_message_id,
	m.subject, m.sender_name, m.sender_email, m.to_json, m.cc_json, m.received_at,
	m.body_preview, m.is_read, m.has_attachments, m.local_starred, m.flag_status, m.importance, m.last_verb, m.categories_json, m.meeting_json, m.local_archived,
	m.local_snoozed_until, m.body_cached, (m.eas_remote_id != '') AS has_eas_identity
FROM messages m`
	if accountID != "" && accountID != "all" {
		args := make([]any, 0, 2+len(matchArgs))
		args = append(args, accountID)
		args = append(args, matchArgs...)
		args = append(args, limit)
		rows, err = s.db.Query(searchColumns+`
LEFT JOIN message_bodies b ON b.message_id = m.id
WHERE m.account_id = ?
	AND (`+predicate+`)
ORDER BY m.received_at DESC
LIMIT ?`, args...)
	} else {
		args := make([]any, 0, 1+len(matchArgs))
		args = append(args, matchArgs...)
		args = append(args, limit)
		rows, err = s.db.Query(searchColumns+`
JOIN accounts a ON a.id = m.account_id
LEFT JOIN message_bodies b ON b.message_id = m.id
WHERE a.paused = 0
	AND (`+predicate+`)
ORDER BY m.received_at DESC
LIMIT ?`, args...)
	}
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

// ---- 缓存统计与一键清理（仅清理本地副本，绝不碰服务器） ----

func (s *MailStore) GetCacheStats() (CacheStats, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	stats := CacheStats{
		DefaultSyncWindowDays: defaultSyncWindowDays,
		DefaultMaxBodyCacheMB: defaultMaxBodyCacheMB,
	}
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM accounts`).Scan(&stats.AccountCount)
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM folders`).Scan(&stats.FolderCount)
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM messages`).Scan(&stats.MetadataCount)
	_ = s.db.QueryRow(`SELECT COUNT(*), COALESCE(SUM(byte_size), 0) FROM message_bodies`).
		Scan(&stats.BodyCachedCount, &stats.BodyCacheBytes)

	rows, err := s.db.Query(`SELECT local_path FROM attachments WHERE local_path != ''`)
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var p string
			if err := rows.Scan(&p); err == nil && p != "" {
				if info, statErr := os.Stat(p); statErr == nil && !info.IsDir() {
					stats.AttachmentCachedCount++
					stats.AttachmentCacheBytes += info.Size()
				}
			}
		}
	}
	return stats, nil
}

func (s *MailStore) ClearBodyCache() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM message_bodies`); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE messages SET body_cached = 0`); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *MailStore) ClearAttachmentCache() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.db.Exec(`UPDATE attachments SET local_path = ''`); err != nil {
		return err
	}
	_ = os.RemoveAll(s.attachmentDir)
	return os.MkdirAll(s.attachmentDir, 0o700)
}

// ---- 本地草稿管理 ----

func (s *MailStore) ListDrafts() ([]LocalDraft, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(`
SELECT id, account_id, reply_to_message_id, to_addr, cc_addr, bcc_addr, subject, body, remote_id, synced_to_server, updated_at, attachments_json
FROM local_drafts ORDER BY updated_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	drafts := make([]LocalDraft, 0)
	for rows.Next() {
		var d LocalDraft
		var synced int
		var attachmentsRaw string
		if err := rows.Scan(&d.ID, &d.AccountID, &d.ReplyToMessageID, &d.To, &d.Cc, &d.Bcc, &d.Subject, &d.Body, &d.RemoteID, &synced, &d.UpdatedAt, &attachmentsRaw); err != nil {
			return nil, err
		}
		d.SyncedToServer = synced != 0
		if strings.TrimSpace(attachmentsRaw) != "" && attachmentsRaw != "[]" {
			var atts []DraftAttachmentRef
			if json.Unmarshal([]byte(attachmentsRaw), &atts) == nil && len(atts) > 0 {
				d.Attachments = atts
			}
		}
		drafts = append(drafts, d)
	}
	return drafts, rows.Err()
}

func (s *MailStore) GetLocalDraft(draftID string) (LocalDraft, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var d LocalDraft
	var synced int
	var attachmentsRaw string
	err := s.db.QueryRow(`
SELECT id, account_id, reply_to_message_id, to_addr, cc_addr, bcc_addr, subject, body, remote_id, synced_to_server, updated_at, attachments_json
FROM local_drafts WHERE id = ?`, draftID).Scan(
		&d.ID, &d.AccountID, &d.ReplyToMessageID, &d.To, &d.Cc, &d.Bcc, &d.Subject, &d.Body, &d.RemoteID, &synced, &d.UpdatedAt, &attachmentsRaw,
	)
	if err != nil {
		return LocalDraft{}, err
	}
	d.SyncedToServer = synced != 0
	if strings.TrimSpace(attachmentsRaw) != "" && attachmentsRaw != "[]" {
		var atts []DraftAttachmentRef
		if json.Unmarshal([]byte(attachmentsRaw), &atts) == nil && len(atts) > 0 {
			d.Attachments = atts
		}
	}
	return d, nil
}

func (s *MailStore) SaveDraft(d LocalDraft) (LocalDraft, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if strings.TrimSpace(d.ID) == "" {
		d.ID = fmt.Sprintf("draft-%d", time.Now().UnixNano())
	} else if strings.TrimSpace(d.RemoteID) == "" {
		// 若本地已有对应的远端草稿 ID，自动保存本地内容时保留其关联 RemoteID
		var existingRemoteID string
		if err := s.db.QueryRow(`SELECT remote_id FROM local_drafts WHERE id = ?`, d.ID).Scan(&existingRemoteID); err == nil && existingRemoteID != "" {
			d.RemoteID = existingRemoteID
		}
	}
	d.UpdatedAt = time.Now().UnixMilli()
	attachmentsRaw := "[]"
	if len(d.Attachments) > 0 {
		if raw, mErr := json.Marshal(d.Attachments); mErr == nil {
			attachmentsRaw = string(raw)
		}
	}
	// 当本次保存未携带附件引用时，保留已有草稿的附件引用，避免自动保存静默丢弃服务器草稿的附件。
	_, err := s.db.Exec(`
INSERT INTO local_drafts (id, account_id, reply_to_message_id, to_addr, cc_addr, bcc_addr, subject, body, remote_id, synced_to_server, updated_at, attachments_json)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(id) DO UPDATE SET
	account_id = excluded.account_id,
	reply_to_message_id = excluded.reply_to_message_id,
	to_addr = excluded.to_addr,
	cc_addr = excluded.cc_addr,
	bcc_addr = excluded.bcc_addr,
	subject = excluded.subject,
	body = excluded.body,
	remote_id = excluded.remote_id,
	synced_to_server = excluded.synced_to_server,
	updated_at = excluded.updated_at,
	attachments_json = CASE WHEN excluded.attachments_json != '[]' THEN excluded.attachments_json ELSE local_drafts.attachments_json END
`, d.ID, d.AccountID, d.ReplyToMessageID, d.To, d.Cc, d.Bcc, d.Subject, d.Body, d.RemoteID, boolToInt(d.SyncedToServer), d.UpdatedAt, attachmentsRaw)
	return d, err
}

func (s *MailStore) DeleteLocalDraft(draftID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`DELETE FROM local_drafts WHERE id = ?`, draftID)
	return err
}

// ---- 辅助扫描函数 ----

type rowScanner interface {
	Scan(dest ...any) error
}

func scanAccount(r rowScanner) (Account, error) {
	var acc Account
	var provider string
	var readOnly, paused int
	if err := r.Scan(
		&acc.ID, &acc.Label, &acc.Email, &acc.DisplayName, &acc.Signature, &provider,
		&acc.Endpoint, &acc.EASFallbackEndpoint, &acc.SMTPEndpoint, &acc.TenantID, &acc.ClientID, &acc.AuthMode, &acc.Username,
		&acc.ColorDot, &acc.SyncWindowDays, &acc.MaxBodyCacheMB,
		&readOnly, &paused, &acc.SyncStatus, &acc.LastSyncAt, &acc.LastSyncError, &acc.CreatedAt,
	); err != nil {
		return Account{}, err
	}
	acc.Provider = MailProviderType(provider)
	acc.ReadOnlyMode = readOnly != 0
	acc.Paused = paused != 0
	return acc, nil
}

func scanMessageSummary(r rowScanner) (MessageSummary, error) {
	var m MessageSummary
	var toJSON, ccJSON, catsJSON, meetingJSON string
	var isRead, hasAtt, starred, archived, bodyCached, hasEASIdentity int
	if err := r.Scan(
		&m.ID, &m.AccountID, &m.FolderID, &m.RemoteID, &m.EASRemoteID, &m.ConversationID, &m.ConversationGUID, &m.InternetMessageID,
		&m.Subject, &m.SenderName, &m.SenderEmail, &toJSON, &ccJSON, &m.ReceivedAt,
		&m.BodyPreview, &isRead, &hasAtt, &starred, &m.FlagStatus, &m.Importance, &m.LastVerb, &catsJSON, &meetingJSON, &archived, &m.LocalSnoozedUntil, &bodyCached, &hasEASIdentity,
	); err != nil {
		return MessageSummary{}, err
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
	m.HasEASIdentity = hasEASIdentity != 0
	return m, nil
}

func marshalMeetingInfo(mt *MeetingInfo) string {
	if mt == nil || strings.TrimSpace(mt.MessageType) == "" {
		return ""
	}
	raw, err := json.Marshal(mt)
	if err != nil {
		return ""
	}
	return string(raw)
}

// UpdateMessageMeetingResponse 更新本地缓存中会议邀请邮件的用户回应状态（accepted | tentative | declined）。
func (s *MailStore) UpdateMessageMeetingResponse(messageID, userResponse string) (*MeetingInfo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var raw string
	if err := s.db.QueryRow(`SELECT meeting_json FROM messages WHERE id = ?`, messageID).Scan(&raw); err != nil {
		return nil, err
	}
	mt := MeetingInfo{MessageType: "request"}
	if strings.TrimSpace(raw) != "" {
		_ = json.Unmarshal([]byte(raw), &mt)
	}
	mt.UserResponse = userResponse
	encoded := marshalMeetingInfo(&mt)
	if _, err := s.db.Exec(`UPDATE messages SET meeting_json = ? WHERE id = ?`, encoded, messageID); err != nil {
		return nil, err
	}
	return &mt, nil
}

func nonNilStrings(list []string) []string {
	if len(list) == 0 {
		return []string{}
	}
	out := make([]string, 0, len(list))
	seen := make(map[string]struct{}, len(list))
	for _, item := range list {
		s := strings.TrimSpace(item)
		if s == "" {
			continue
		}
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}

func normalizeImportance(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "high", "2":
		return "high"
	case "low", "0":
		return "low"
	default:
		return "normal"
	}
}

func normalizeFlagStatus(raw string, starred bool) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "flagged", "2":
		return "flagged"
	case "complete", "1":
		return "complete"
	default:
		if starred {
			return "flagged"
		}
		return ""
	}
}

// UpdateMessageCategories 更新单封邮件本地缓存的分类标签列表。
func (s *MailStore) UpdateMessageCategories(messageID string, categories []string) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	clean := nonNilStrings(categories)
	raw, _ := json.Marshal(clean)
	if _, err := s.db.Exec(`UPDATE messages SET categories_json = ? WHERE id = ?`, string(raw), messageID); err != nil {
		return nil, err
	}
	return clean, nil
}

// MarkMessageLastVerb 记录本地刚刚执行的回复/转发动作，无需等下次同步即可在列表展示图标。
func (s *MailStore) MarkMessageLastVerb(messageID, verb string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`UPDATE messages SET last_verb = ? WHERE id = ?`, strings.TrimSpace(verb), messageID)
	return err
}

// 只对已成功查询过的缺失地址限频；旧缓存和临时失败下次打开仍可补拉。
func (s *MailStore) recipientsRecentlyChecked(messageID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	var checked int64
	err := s.db.QueryRow(`SELECT recipients_checked_at FROM message_bodies WHERE message_id = ?`, messageID).Scan(&checked)
	return err == nil && checked > time.Now().Add(-24*time.Hour).UnixMilli()
}

type ftsMessageEntry struct {
	id          string
	accountID   string
	subject     string
	senderName  string
	senderEmail string
	bodyPreview string
}

func newFTSEntry(id string, m MessageSummary) ftsMessageEntry {
	return ftsMessageEntry{
		id:          id,
		accountID:   m.AccountID,
		subject:     m.Subject,
		senderName:  m.SenderName,
		senderEmail: m.SenderEmail,
		bodyPreview: m.BodyPreview,
	}
}

// refreshMessagesFTSTx 将逐条 FTS 删除合并为按批 IN 删除，避免 UNINDEXED 的 message_id 在每条更新时触发全虚拟表扫描。
func refreshMessagesFTSTx(tx *sql.Tx, entries []ftsMessageEntry) error {
	if len(entries) == 0 {
		return nil
	}
	unique := make([]ftsMessageEntry, 0, len(entries))
	idxByID := make(map[string]int, len(entries))
	for _, entry := range entries {
		if strings.TrimSpace(entry.id) == "" {
			continue
		}
		if pos, exists := idxByID[entry.id]; exists {
			unique[pos] = entry
			continue
		}
		idxByID[entry.id] = len(unique)
		unique = append(unique, entry)
	}
	if len(unique) == 0 {
		return nil
	}

	const chunkSize = 400
	for start := 0; start < len(unique); start += chunkSize {
		end := start + chunkSize
		if end > len(unique) {
			end = len(unique)
		}
		chunk := unique[start:end]
		placeholders := strings.Repeat("?,", len(chunk))
		placeholders = placeholders[:len(placeholders)-1]
		args := make([]any, len(chunk))
		for i, entry := range chunk {
			args[i] = entry.id
		}
		if _, err := tx.Exec(`DELETE FROM messages_fts WHERE message_id IN (`+placeholders+`)`, args...); err != nil {
			return err
		}
	}

	insFTS, err := tx.Prepare(`
INSERT INTO messages_fts (message_id, account_id, subject, sender_name, sender_email, body_preview, body_text)
VALUES (?, ?, ?, ?, ?, ?, COALESCE((SELECT body_text FROM message_bodies WHERE message_id = ?), ''))
`)
	if err != nil {
		return err
	}
	defer insFTS.Close()

	for _, entry := range unique {
		if _, err := insFTS.Exec(entry.id, entry.accountID, entry.subject, entry.senderName, entry.senderEmail, entry.bodyPreview, entry.id); err != nil {
			return err
		}
	}
	return nil
}

type existingRecipientSnapshot struct {
	id string
	to []EmailAddress
	cc []EmailAddress
}

func preloadExistingByAccountRemoteTx(tx *sql.Tx, messages []MessageSummary) (map[string]existingRecipientSnapshot, error) {
	res := make(map[string]existingRecipientSnapshot, len(messages))
	byAcc := make(map[string][]string)
	seen := make(map[string]struct{}, len(messages))
	for _, m := range messages {
		if strings.TrimSpace(m.AccountID) == "" || strings.TrimSpace(m.RemoteID) == "" {
			continue
		}
		k := m.AccountID + "\x00" + m.RemoteID
		if _, ok := seen[k]; ok {
			continue
		}
		seen[k] = struct{}{}
		byAcc[m.AccountID] = append(byAcc[m.AccountID], m.RemoteID)
	}
	const chunkSize = 400
	for accID, rids := range byAcc {
		for start := 0; start < len(rids); start += chunkSize {
			end := start + chunkSize
			if end > len(rids) {
				end = len(rids)
			}
			chunk := rids[start:end]
			placeholders := strings.Repeat("?,", len(chunk))
			placeholders = placeholders[:len(placeholders)-1]
			args := make([]any, 0, 1+len(chunk))
			args = append(args, accID)
			for _, rid := range chunk {
				args = append(args, rid)
			}
			rows, err := tx.Query(`SELECT id, remote_id, to_json, cc_json FROM messages WHERE account_id = ? AND remote_id IN (`+placeholders+`)`, args...)
			if err != nil {
				return nil, err
			}
			for rows.Next() {
				var id, rid, toRaw, ccRaw string
				if sErr := rows.Scan(&id, &rid, &toRaw, &ccRaw); sErr != nil {
					rows.Close()
					return nil, sErr
				}
				var exTo, exCc []EmailAddress
				_ = json.Unmarshal([]byte(toRaw), &exTo)
				_ = json.Unmarshal([]byte(ccRaw), &exCc)
				res[accID+"\x00"+rid] = existingRecipientSnapshot{
					id: id,
					to: nonNilAddresses(exTo),
					cc: nonNilAddresses(exCc),
				}
			}
			rErr := rows.Err()
			rows.Close()
			if rErr != nil {
				return nil, rErr
			}
		}
	}
	return res, nil
}

func mergeExistingRecipientJSONTx(tx *sql.Tx, messageID string, incomingTo, incomingCc []EmailAddress) ([]EmailAddress, []EmailAddress) {
	finalTo := nonNilAddresses(incomingTo)
	finalCc := nonNilAddresses(incomingCc)
	var exToRaw, exCcRaw string
	if err := tx.QueryRow(`SELECT to_json, cc_json FROM messages WHERE id = ?`, messageID).Scan(&exToRaw, &exCcRaw); err == nil {
		var exTo, exCc []EmailAddress
		_ = json.Unmarshal([]byte(exToRaw), &exTo)
		_ = json.Unmarshal([]byte(exCcRaw), &exCc)
		finalTo = mergeUpsertedRecipientList(exTo, finalTo)
		finalCc = mergeUpsertedRecipientList(exCc, finalCc)
	}
	return finalTo, finalCc
}

// UpdateMessageRecipients 原子写入收件人、抄送和查询时间，写入失败时下次打开仍能重试。
// 同时把已解析的收件人/抄送同步到同账号下其他文件夹的可靠同封邮件副本，避免跨目录副本各自退回 DisplayTo 或重复告警。
func (s *MailStore) UpdateMessageRecipients(messageID string, to, cc []EmailAddress, checked bool) error {
	_, err := s.UpdateMessageRecipientsWithSiblings(messageID, to, cc, checked)
	return err
}

// UpdateMessageRecipientsWithSiblings 原子写入收件人、抄送与查询时间，并返回本次确认同步的跨文件夹副本 ID 列表。
func (s *MailStore) UpdateMessageRecipientsWithSiblings(messageID string, to, cc []EmailAddress, checked bool) ([]string, error) {
	_, _, _, syncedIDs, err := s.ApplyMessageRecipientsTx(messageID, to, cc, !checked)
	return syncedIDs, err
}

// ApplyMessageRecipientsTx 在同一写事务内重读最新行状态并合并远端补拉结果，防止并发慢失败覆盖并发成功结果。
func (s *MailStore) ApplyMessageRecipientsTx(messageID string, remoteTo, remoteCc []EmailAddress, lookupFailed bool) (finalTo, finalCc []EmailAddress, finalChecked bool, syncedIDs []string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return nil, nil, false, nil, err
	}
	defer tx.Rollback()

	row, found, err := loadRecipientCopyRowTx(tx, messageID)
	if err != nil {
		return nil, nil, false, nil, err
	}
	latestTo := []EmailAddress{}
	latestCc := []EmailAddress{}
	var latestCheckedAt int64
	if found {
		latestTo = row.summary.To
		latestCc = row.summary.Cc
		latestCheckedAt = row.checkedAt
	}

	finalTo = adoptRemoteRecipientListChecked(latestTo, remoteTo, lookupFailed)
	finalCc = adoptRemoteRecipientListChecked(latestCc, remoteCc, lookupFailed)

	if found && (columnNeedsBackfill(finalTo) || columnNeedsBackfill(finalCc)) {
		probe := row.summary
		probe.To = finalTo
		probe.Cc = finalCc
		if sibTo, sibCc, _, _, _, _, sErr := backfillFromSiblingsWithIDsTx(tx, probe, 0); sErr == nil {
			finalTo = sibTo
			finalCc = sibCc
		}
	}

	recentCutoff := time.Now().Add(-24 * time.Hour).UnixMilli()
	allResolved := (len(finalTo) > 0 || len(finalCc) > 0) && !missingRecipientEmail(finalTo, finalCc)
	var newCheckedAt int64
	switch {
	case !lookupFailed:
		finalChecked = true
		newCheckedAt = time.Now().UnixMilli()
	case allResolved:
		finalChecked = true
		if latestCheckedAt > recentCutoff {
			newCheckedAt = latestCheckedAt
		} else {
			newCheckedAt = time.Now().UnixMilli()
		}
	case latestCheckedAt > recentCutoff:
		// 并发请求已成功完成过检查：绝不允许慢失败把有效时间戳清零或覆盖成临时失败。
		finalChecked = true
		newCheckedAt = latestCheckedAt
	default:
		finalChecked = false
		newCheckedAt = -1
	}

	rawTo, _ := json.Marshal(nonNilAddresses(finalTo))
	rawCc, _ := json.Marshal(nonNilAddresses(finalCc))
	if _, err := tx.Exec(`UPDATE messages SET to_json = ?, cc_json = ? WHERE id = ?`,
		string(rawTo), string(rawCc), messageID); err != nil {
		return nil, nil, false, nil, err
	}
	if _, err := tx.Exec(`UPDATE message_bodies SET recipients_checked_at = ? WHERE message_id = ?`, newCheckedAt, messageID); err != nil {
		return nil, nil, false, nil, err
	}
	if found {
		updatedSource := row.summary
		updatedSource.To = finalTo
		updatedSource.Cc = finalCc
		var propagateCheckedAt int64
		if newCheckedAt > 0 {
			propagateCheckedAt = newCheckedAt
		}
		var pErr error
		syncedIDs, pErr = propagateRecipientsToSiblingsTx(tx, updatedSource, finalTo, finalCc, propagateCheckedAt)
		if pErr != nil {
			return nil, nil, false, nil, pErr
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, false, nil, err
	}
	return finalTo, finalCc, finalChecked, syncedIDs, nil
}

// ReconcileFailedRecipientHeal 在缓存自愈远端请求失败时，重读最新数据库状态以防止并发竞态掩盖已成功的补拉，
// 并为仍未解决的记录写入 -1 标记，确保后续显式重试不被其他副本的冷却时间拦截。
func (s *MailStore) ReconcileFailedRecipientHeal(summary *MessageSummary) (alreadyHealthy bool, siblingIDs []string, err error) {
	if summary == nil {
		return false, nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return false, nil, err
	}
	defer tx.Rollback()

	row, found, err := loadRecipientCopyRowTx(tx, summary.ID)
	if err != nil || !found {
		return false, nil, err
	}
	finalTo := row.summary.To
	finalCc := row.summary.Cc
	if columnNeedsBackfill(finalTo) || columnNeedsBackfill(finalCc) {
		if sibTo, sibCc, _, _, _, ids, sErr := backfillFromSiblingsWithIDsTx(tx, row.summary, 0); sErr == nil {
			finalTo = sibTo
			finalCc = sibCc
			siblingIDs = ids
		}
	} else if addressListHasEmail(finalTo) || addressListHasEmail(finalCc) {
		if siblings, conflict, sErr := findVerifiedSiblingsTx(tx, row.summary); sErr == nil && !conflict {
			for _, sib := range siblings {
				siblingIDs = append(siblingIDs, sib.summary.ID)
			}
		}
	}
	if !sameRecipientSlice(finalTo, row.summary.To) || !sameRecipientSlice(finalCc, row.summary.Cc) {
		rawTo, _ := json.Marshal(nonNilAddresses(finalTo))
		rawCc, _ := json.Marshal(nonNilAddresses(finalCc))
		if _, err := tx.Exec(`UPDATE messages SET to_json = ?, cc_json = ? WHERE id = ?`,
			string(rawTo), string(rawCc), row.summary.ID); err != nil {
			return false, nil, err
		}
	}

	recentCutoff := time.Now().Add(-24 * time.Hour).UnixMilli()
	allResolved := (len(finalTo) > 0 || len(finalCc) > 0) && !missingRecipientEmail(finalTo, finalCc)
	alreadyHealthy = allResolved || row.checkedAt > recentCutoff
	if !alreadyHealthy {
		if _, err := tx.Exec(`UPDATE message_bodies SET recipients_checked_at = -1 WHERE message_id = ? AND recipients_checked_at <= ?`, row.summary.ID, recentCutoff); err != nil {
			return false, nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, nil, err
	}
	summary.To = finalTo
	summary.Cc = finalCc
	return alreadyHealthy, siblingIDs, nil
}

// ConfirmedSiblingIDs 返回经严格校验无冲突的同账号跨文件夹同封邮件副本 ID 列表。
func (s *MailStore) ConfirmedSiblingIDs(messageID string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return nil
	}
	defer tx.Rollback()
	row, found, err := loadRecipientCopyRowTx(tx, messageID)
	if err != nil || !found {
		return nil
	}
	siblings, conflict, err := findVerifiedSiblingsTx(tx, row.summary)
	if err != nil || conflict || len(siblings) == 0 {
		return nil
	}
	ids := make([]string, 0, len(siblings))
	for _, sib := range siblings {
		ids = append(ids, sib.summary.ID)
	}
	return ids
}

// MergeRecipientsFromSiblings 只读地用同账号其他文件夹的可靠已解析副本逐项补全当前摘要（不写库，也不掩盖本次查询失败）。
func (s *MailStore) MergeRecipientsFromSiblings(summary MessageSummary) (mergedTo, mergedCc []EmailAddress, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return nil, nil, false
	}
	defer tx.Rollback()
	if row, found, qErr := loadRecipientCopyRowTx(tx, summary.ID); qErr == nil && found {
		if summary.FolderID == "" {
			summary.FolderID = row.summary.FolderID
		}
		if summary.InternetMessageID == "" {
			summary.InternetMessageID = row.summary.InternetMessageID
		}
		if summary.ConversationID == "" {
			summary.ConversationID = row.summary.ConversationID
		}
		if summary.ConversationGUID == "" {
			summary.ConversationGUID = row.summary.ConversationGUID
		}
		if summary.Subject == "" {
			summary.Subject = row.summary.Subject
		}
		if summary.SenderEmail == "" {
			summary.SenderEmail = row.summary.SenderEmail
		}
		if summary.ReceivedAt == 0 {
			summary.ReceivedAt = row.summary.ReceivedAt
		}
	}
	mergedTo, mergedCc, _, recipChanged, _, _, err := backfillFromSiblingsWithIDsTx(tx, summary, 0)
	if err != nil || !recipChanged {
		return nil, nil, false
	}
	return mergedTo, mergedCc, true
}

// HealRecipientsFromSiblings 在本地缓存命中但缺邮箱或单列为空时，优先复用同账号其他文件夹可靠副本的收件人与确定性冷却状态并落库。
func (s *MailStore) HealRecipientsFromSiblings(summary *MessageSummary) (checkedRecently bool, siblingIDs []string, err error) {
	if summary == nil {
		return false, nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return false, nil, err
	}
	defer tx.Rollback()
	row, found, err := loadRecipientCopyRowTx(tx, summary.ID)
	if err != nil || !found {
		return false, nil, err
	}
	target := row.summary
	mergedTo, mergedCc, newCheckedAt, recipChanged, checkedChanged, verifiedIDs, err := backfillFromSiblingsWithIDsTx(tx, target, row.checkedAt)
	if err != nil {
		return false, nil, err
	}
	if recipChanged {
		rawTo, _ := json.Marshal(nonNilAddresses(mergedTo))
		rawCc, _ := json.Marshal(nonNilAddresses(mergedCc))
		if _, err := tx.Exec(`UPDATE messages SET to_json = ?, cc_json = ? WHERE id = ?`,
			string(rawTo), string(rawCc), target.ID); err != nil {
			return false, nil, err
		}
	}
	if checkedChanged {
		if _, err := tx.Exec(`UPDATE message_bodies SET recipients_checked_at = CASE WHEN recipients_checked_at < ? THEN ? ELSE recipients_checked_at END WHERE message_id = ?`,
			newCheckedAt, newCheckedAt, target.ID); err != nil {
			return false, nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, nil, err
	}
	summary.To = mergedTo
	summary.Cc = mergedCc
	effectiveCheckedAt := row.checkedAt
	if newCheckedAt > effectiveCheckedAt {
		effectiveCheckedAt = newCheckedAt
	}
	return effectiveCheckedAt > time.Now().Add(-24*time.Hour).UnixMilli(), verifiedIDs, nil
}

type recipientCopyRow struct {
	summary   MessageSummary
	checkedAt int64
}

func scanRecipientCopyRow(s rowScanner) (recipientCopyRow, error) {
	var row recipientCopyRow
	var toJSON, ccJSON string
	var bodyCached int
	if err := s.Scan(
		&row.summary.ID, &row.summary.AccountID, &row.summary.FolderID, &row.summary.InternetMessageID, &row.summary.ConversationID, &row.summary.ConversationGUID,
		&row.summary.Subject, &row.summary.SenderEmail, &toJSON, &ccJSON, &row.summary.ReceivedAt, &bodyCached, &row.checkedAt,
	); err != nil {
		return recipientCopyRow{}, err
	}
	_ = json.Unmarshal([]byte(toJSON), &row.summary.To)
	_ = json.Unmarshal([]byte(ccJSON), &row.summary.Cc)
	row.summary.To = nonNilAddresses(row.summary.To)
	row.summary.Cc = nonNilAddresses(row.summary.Cc)
	row.summary.BodyCached = bodyCached != 0
	return row, nil
}

func loadRecipientCopyRowTx(tx *sql.Tx, messageID string) (recipientCopyRow, bool, error) {
	row, err := scanRecipientCopyRow(tx.QueryRow(`
SELECT m.id, m.account_id, m.folder_id, m.internet_message_id, m.conversation_id, m.conversation_guid,
	m.subject, m.sender_email, m.to_json, m.cc_json, m.received_at, m.body_cached,
	COALESCE(b.recipients_checked_at, 0)
FROM messages m
LEFT JOIN message_bodies b ON b.message_id = m.id
WHERE m.id = ?`, messageID))
	if errors.Is(err, sql.ErrNoRows) {
		return recipientCopyRow{}, false, nil
	}
	if err != nil {
		return recipientCopyRow{}, false, err
	}
	return row, true, nil
}

func messageCopyConvKey(m MessageSummary) string {
	if guid := effectiveConversationGUID(m.ConversationGUID, m.ConversationID); guid != "" {
		return guid
	}
	return strings.TrimSpace(m.ConversationID)
}

func sameMessageCopy(a, b MessageSummary) bool {
	if strings.TrimSpace(a.AccountID) == "" || a.AccountID != b.AccountID {
		return false
	}
	if strings.TrimSpace(a.FolderID) == "" || strings.TrimSpace(b.FolderID) == "" || a.FolderID == b.FolderID {
		return false
	}
	midA := normalizeMessageID(a.InternetMessageID)
	midB := normalizeMessageID(b.InternetMessageID)
	if midA == "" || midB == "" || midA != midB {
		return false
	}
	subjA := strings.TrimSpace(a.Subject)
	subjB := strings.TrimSpace(b.Subject)
	if subjA == "" || subjB == "" || !strings.EqualFold(subjA, subjB) {
		return false
	}
	senderA := strings.ToLower(strings.TrimSpace(a.SenderEmail))
	senderB := strings.ToLower(strings.TrimSpace(b.SenderEmail))
	if senderA == "" || senderB == "" || senderA != senderB {
		return false
	}
	if a.ReceivedAt <= 0 || b.ReceivedAt <= 0 || absInt64(a.ReceivedAt-b.ReceivedAt) > 5000 {
		return false
	}
	convA := messageCopyConvKey(a)
	convB := messageCopyConvKey(b)
	if convA == "" || convB == "" || convA != convB {
		return false
	}
	return true
}

// recipientListsConflict 区分「完全缺列（为空）」与「存在不同名单（含仅显示名不同或长度不同）」；
// 只要两端都非空且条目数或对应姓名/有效邮箱存在矛盾，即判定冲突。
func recipientListsConflict(a, b []EmailAddress) bool {
	if len(a) == 0 || len(b) == 0 {
		return false
	}
	if len(a) != len(b) {
		return true
	}
	for i := range a {
		na := strings.TrimSpace(a[i].Name)
		nb := strings.TrimSpace(b[i].Name)
		if na != "" && nb != "" && !strings.EqualFold(na, nb) {
			return true
		}
		ea := normalizeRecipientSMTPEmail(a[i].Email)
		eb := normalizeRecipientSMTPEmail(b[i].Email)
		if ea != "" && eb != "" && !strings.EqualFold(ea, eb) {
			return true
		}
	}
	return false
}

func verifySiblingRowsAgainstTarget(target MessageSummary, candidates []recipientCopyRow) bool {
	seenFolders := map[string]struct{}{
		target.FolderID: {},
	}
	for _, cand := range candidates {
		if !sameMessageCopy(target, cand.summary) {
			return false
		}
		if _, dupFolder := seenFolders[cand.summary.FolderID]; dupFolder {
			return false
		}
		seenFolders[cand.summary.FolderID] = struct{}{}
		if recipientListsConflict(target.To, cand.summary.To) || recipientListsConflict(target.Cc, cand.summary.Cc) {
			return false
		}
	}
	for i := 0; i < len(candidates); i++ {
		for j := i + 1; j < len(candidates); j++ {
			if !sameMessageCopy(candidates[i].summary, candidates[j].summary) {
				return false
			}
			if recipientListsConflict(candidates[i].summary.To, candidates[j].summary.To) ||
				recipientListsConflict(candidates[i].summary.Cc, candidates[j].summary.Cc) {
				return false
			}
		}
	}
	return true
}

// findVerifiedSiblingsTx 仅在同账号下存在唯一、无元数据和收件人冲突的不同文件夹同封邮件副本时返回候选集；
// 任意证据缺失、同文件夹重号、时间/会话/发件人/主题/收件人冲突或候选之间两两不一致一律判定为 conflict=true 并拒绝跨副本同步。
func findVerifiedSiblingsTx(tx *sql.Tx, target MessageSummary) (siblings []recipientCopyRow, conflict bool, err error) {
	normMID := normalizeMessageID(target.InternetMessageID)
	if strings.TrimSpace(target.AccountID) == "" ||
		strings.TrimSpace(target.ID) == "" ||
		strings.TrimSpace(target.FolderID) == "" ||
		normMID == "" ||
		strings.TrimSpace(target.Subject) == "" ||
		strings.TrimSpace(target.SenderEmail) == "" ||
		target.ReceivedAt <= 0 ||
		messageCopyConvKey(target) == "" {
		return nil, false, nil
	}

	rows, err := tx.Query(`
SELECT m.id, m.account_id, m.folder_id, m.internet_message_id, m.conversation_id, m.conversation_guid,
	m.subject, m.sender_email, m.to_json, m.cc_json, m.received_at, m.body_cached,
	COALESCE(b.recipients_checked_at, 0)
FROM messages m
LEFT JOIN message_bodies b ON b.message_id = m.id
WHERE m.account_id = ? AND m.normalized_message_id = ? AND m.id != ?`,
		target.AccountID, normMID, target.ID)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()

	candidates := make([]recipientCopyRow, 0)
	for rows.Next() {
		row, sErr := scanRecipientCopyRow(rows)
		if sErr != nil {
			return nil, false, sErr
		}
		candidates = append(candidates, row)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	if len(candidates) == 0 {
		return nil, false, nil
	}
	if !verifySiblingRowsAgainstTarget(target, candidates) {
		return nil, true, nil
	}

	sort.SliceStable(candidates, func(i, j int) bool {
		if candidates[i].checkedAt != candidates[j].checkedAt {
			return candidates[i].checkedAt > candidates[j].checkedAt
		}
		if candidates[i].summary.BodyCached != candidates[j].summary.BodyCached {
			return candidates[i].summary.BodyCached
		}
		return candidates[i].summary.ID < candidates[j].summary.ID
	})
	return candidates, false, nil
}

func sameRecipientSlice(a, b []EmailAddress) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Name != b[i].Name || a[i].Email != b[i].Email {
			return false
		}
	}
	return true
}

func sameRecipientNamesAndMissing(target, checkedSib []EmailAddress) bool {
	if len(target) != len(checkedSib) {
		return false
	}
	for i := range target {
		na := strings.TrimSpace(target[i].Name)
		nb := strings.TrimSpace(checkedSib[i].Name)
		if !strings.EqualFold(na, nb) {
			return false
		}
		ea := normalizeRecipientSMTPEmail(target[i].Email)
		eb := normalizeRecipientSMTPEmail(checkedSib[i].Email)
		if (ea == "") != (eb == "") {
			return false
		}
	}
	return true
}

func backfillFromSiblingsWithIDsTx(tx *sql.Tx, target MessageSummary, targetCheckedAt int64) (mergedTo, mergedCc []EmailAddress, newCheckedAt int64, recipChanged, checkedChanged bool, siblingIDs []string, err error) {
	siblings, conflict, err := findVerifiedSiblingsTx(tx, target)
	if err != nil {
		return target.To, target.Cc, targetCheckedAt, false, false, nil, err
	}
	mergedTo = nonNilAddresses(target.To)
	mergedCc = nonNilAddresses(target.Cc)
	newCheckedAt = targetCheckedAt
	if conflict || len(siblings) == 0 {
		return mergedTo, mergedCc, newCheckedAt, false, false, nil, nil
	}

	siblingIDs = make([]string, 0, len(siblings))
	for _, sib := range siblings {
		siblingIDs = append(siblingIDs, sib.summary.ID)
		mergedTo = mergeSiblingRecipientList(mergedTo, sib.summary.To)
		mergedCc = mergeSiblingRecipientList(mergedCc, sib.summary.Cc)
	}
	recipChanged = !sameRecipientSlice(mergedTo, nonNilAddresses(target.To)) || !sameRecipientSlice(mergedCc, nonNilAddresses(target.Cc))

	recentCutoff := time.Now().Add(-24 * time.Hour).UnixMilli()
	var maxCompleteCheckedAt, maxExactCheckedAt int64
	for _, sib := range siblings {
		if sib.checkedAt <= recentCutoff {
			continue
		}
		if addressListHasEmail(sib.summary.To) || addressListHasEmail(sib.summary.Cc) || !missingRecipientEmail(sib.summary.To, sib.summary.Cc) {
			if sib.checkedAt > maxCompleteCheckedAt {
				maxCompleteCheckedAt = sib.checkedAt
			}
		}
		if sameRecipientNamesAndMissing(mergedTo, sib.summary.To) &&
			sameRecipientNamesAndMissing(mergedCc, sib.summary.Cc) &&
			(addressListHasEmail(sib.summary.To) || addressListHasEmail(sib.summary.Cc) || !missingRecipientEmail(sib.summary.To, sib.summary.Cc)) {
			if sib.checkedAt > maxExactCheckedAt {
				maxExactCheckedAt = sib.checkedAt
			}
		}
	}

	if !missingRecipientEmail(mergedTo, mergedCc) && (addressListHasEmail(mergedTo) || addressListHasEmail(mergedCc)) {
		if newCheckedAt <= recentCutoff {
			if maxCompleteCheckedAt > 0 {
				newCheckedAt = maxCompleteCheckedAt
			} else {
				newCheckedAt = time.Now().UnixMilli()
			}
		}
	} else if targetCheckedAt >= 0 && maxExactCheckedAt > newCheckedAt {
		// 仅当本记录未处于临时失败待重试状态（checkedAt >= 0）时，才沿用副本对同一未解析列表的近期确定结论。
		newCheckedAt = maxExactCheckedAt
	}
	checkedChanged = newCheckedAt > targetCheckedAt
	return mergedTo, mergedCc, newCheckedAt, recipChanged, checkedChanged, siblingIDs, nil
}

func propagateRecipientsToSiblingsTx(tx *sql.Tx, source MessageSummary, to, cc []EmailAddress, checkedAt int64) ([]string, error) {
	if !addressListHasEmail(to) && !addressListHasEmail(cc) && checkedAt <= 0 {
		return nil, nil
	}
	siblings, conflict, err := findVerifiedSiblingsTx(tx, source)
	if err != nil || conflict || len(siblings) == 0 {
		return nil, err
	}
	syncedIDs := make([]string, 0, len(siblings))
	for _, sib := range siblings {
		sibTo := mergeSiblingRecipientList(sib.summary.To, to)
		sibCc := mergeSiblingRecipientList(sib.summary.Cc, cc)
		if !sameRecipientSlice(sibTo, sib.summary.To) || !sameRecipientSlice(sibCc, sib.summary.Cc) {
			rawTo, _ := json.Marshal(nonNilAddresses(sibTo))
			rawCc, _ := json.Marshal(nonNilAddresses(sibCc))
			if _, err := tx.Exec(`UPDATE messages SET to_json = ?, cc_json = ? WHERE id = ?`,
				string(rawTo), string(rawCc), sib.summary.ID); err != nil {
				return nil, err
			}
		}
		syncedIDs = append(syncedIDs, sib.summary.ID)
		if checkedAt > 0 {
			allResolved := !missingRecipientEmail(sibTo, sibCc) && (addressListHasEmail(sibTo) || addressListHasEmail(sibCc))
			exactSameChecked := sib.checkedAt >= 0 && sameRecipientNamesAndMissing(sibTo, to) && sameRecipientNamesAndMissing(sibCc, cc) && (addressListHasEmail(sibTo) || addressListHasEmail(sibCc))
			if allResolved || exactSameChecked {
				if _, err := tx.Exec(`UPDATE message_bodies SET recipients_checked_at = CASE WHEN recipients_checked_at < ? THEN ? ELSE recipients_checked_at END WHERE message_id = ?`,
					checkedAt, checkedAt, sib.summary.ID); err != nil {
					return nil, err
				}
			}
		}
	}
	return syncedIDs, nil
}

func verifySiblingGroup(group []recipientCopyRow) bool {
	if len(group) < 2 {
		return false
	}
	seenFolders := make(map[string]struct{}, len(group))
	for i := 0; i < len(group); i++ {
		s := group[i].summary
		if strings.TrimSpace(s.AccountID) == "" ||
			strings.TrimSpace(s.ID) == "" ||
			strings.TrimSpace(s.FolderID) == "" ||
			normalizeMessageID(s.InternetMessageID) == "" ||
			strings.TrimSpace(s.Subject) == "" ||
			strings.TrimSpace(s.SenderEmail) == "" ||
			s.ReceivedAt <= 0 ||
			messageCopyConvKey(s) == "" {
			return false
		}
		if _, dup := seenFolders[s.FolderID]; dup {
			return false
		}
		seenFolders[s.FolderID] = struct{}{}
		for j := i + 1; j < len(group); j++ {
			if !sameMessageCopy(group[i].summary, group[j].summary) {
				return false
			}
			if recipientListsConflict(group[i].summary.To, group[j].summary.To) ||
				recipientListsConflict(group[i].summary.Cc, group[j].summary.Cc) {
				return false
			}
		}
	}
	return true
}

// reconcileUpsertedSiblingsTx 批量归组查询并双向同步同一批次涉及的跨文件夹同封邮件副本，避免逐行反复扫表。
func reconcileUpsertedSiblingsTx(tx *sql.Tx, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	uniqueIDs := make([]string, 0, len(ids))
	seenID := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if _, ok := seenID[id]; ok {
			continue
		}
		seenID[id] = struct{}{}
		uniqueIDs = append(uniqueIDs, id)
	}
	if len(uniqueIDs) == 0 {
		return nil
	}

	const chunkSize = 400
	midsByAccount := make(map[string][]string)
	seenAccMID := make(map[string]struct{})
	for start := 0; start < len(uniqueIDs); start += chunkSize {
		end := start + chunkSize
		if end > len(uniqueIDs) {
			end = len(uniqueIDs)
		}
		chunk := uniqueIDs[start:end]
		placeholders := strings.Repeat("?,", len(chunk))
		placeholders = placeholders[:len(placeholders)-1]
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		rows, err := tx.Query(`SELECT account_id, normalized_message_id FROM messages WHERE id IN (`+placeholders+`) AND normalized_message_id != ''`, args...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var accID, normMID string
			if sErr := rows.Scan(&accID, &normMID); sErr != nil {
				rows.Close()
				return sErr
			}
			k := accID + "\x00" + normMID
			if _, ok := seenAccMID[k]; !ok {
				seenAccMID[k] = struct{}{}
				midsByAccount[accID] = append(midsByAccount[accID], normMID)
			}
		}
		rErr := rows.Err()
		rows.Close()
		if rErr != nil {
			return rErr
		}
	}
	if len(midsByAccount) == 0 {
		return nil
	}

	recentCutoff := time.Now().Add(-24 * time.Hour).UnixMilli()
	for accID, mids := range midsByAccount {
		for start := 0; start < len(mids); start += chunkSize {
			end := start + chunkSize
			if end > len(mids) {
				end = len(mids)
			}
			chunk := mids[start:end]
			placeholders := strings.Repeat("?,", len(chunk))
			placeholders = placeholders[:len(placeholders)-1]
			args := make([]any, 0, 1+len(chunk))
			args = append(args, accID)
			for _, mid := range chunk {
				args = append(args, mid)
			}
			rows, err := tx.Query(`
SELECT m.id, m.account_id, m.folder_id, m.internet_message_id, m.conversation_id, m.conversation_guid,
	m.subject, m.sender_email, m.to_json, m.cc_json, m.received_at, m.body_cached,
	COALESCE(b.recipients_checked_at, 0)
FROM messages m
LEFT JOIN message_bodies b ON b.message_id = m.id
WHERE m.account_id = ? AND m.normalized_message_id IN (`+placeholders+`)`, args...)
			if err != nil {
				return err
			}
			groups := make(map[string][]recipientCopyRow)
			for rows.Next() {
				row, sErr := scanRecipientCopyRow(rows)
				if sErr != nil {
					rows.Close()
					return sErr
				}
				k := normalizeMessageID(row.summary.InternetMessageID)
				if k != "" {
					groups[k] = append(groups[k], row)
				}
			}
			rErr := rows.Err()
			rows.Close()
			if rErr != nil {
				return rErr
			}

			for _, group := range groups {
				if len(group) < 2 || !verifySiblingGroup(group) {
					continue
				}
				sort.SliceStable(group, func(i, j int) bool {
					if group[i].checkedAt != group[j].checkedAt {
						return group[i].checkedAt > group[j].checkedAt
					}
					if group[i].summary.BodyCached != group[j].summary.BodyCached {
						return group[i].summary.BodyCached
					}
					return group[i].summary.ID < group[j].summary.ID
				})
				var maxCompleteCheckedAt int64
				for _, r := range group {
					if r.checkedAt > recentCutoff && (addressListHasEmail(r.summary.To) || addressListHasEmail(r.summary.Cc) || !missingRecipientEmail(r.summary.To, r.summary.Cc)) {
						if r.checkedAt > maxCompleteCheckedAt {
							maxCompleteCheckedAt = r.checkedAt
						}
					}
				}
				for idx := range group {
					cur := group[idx]
					mergedTo := nonNilAddresses(cur.summary.To)
					mergedCc := nonNilAddresses(cur.summary.Cc)
					for j := range group {
						if idx == j {
							continue
						}
						mergedTo = mergeSiblingRecipientList(mergedTo, group[j].summary.To)
						mergedCc = mergeSiblingRecipientList(mergedCc, group[j].summary.Cc)
					}
					if !sameRecipientSlice(mergedTo, cur.summary.To) || !sameRecipientSlice(mergedCc, cur.summary.Cc) {
						rawTo, _ := json.Marshal(nonNilAddresses(mergedTo))
						rawCc, _ := json.Marshal(nonNilAddresses(mergedCc))
						if _, err := tx.Exec(`UPDATE messages SET to_json = ?, cc_json = ? WHERE id = ?`,
							string(rawTo), string(rawCc), cur.summary.ID); err != nil {
							return err
						}
					}
					if maxCompleteCheckedAt > cur.checkedAt && !missingRecipientEmail(mergedTo, mergedCc) && (addressListHasEmail(mergedTo) || addressListHasEmail(mergedCc)) {
						if _, err := tx.Exec(`UPDATE message_bodies SET recipients_checked_at = CASE WHEN recipients_checked_at < ? THEN ? ELSE recipients_checked_at END WHERE message_id = ?`,
							maxCompleteCheckedAt, maxCompleteCheckedAt, cur.summary.ID); err != nil {
							return err
						}
					}
				}
			}
		}
	}
	return nil
}

// UpsertCategoryPresets 保存从 EWS CategoryList 同步的账号级分类颜色调色板。
func (s *MailStore) UpsertCategoryPresets(accountID string, presets []CategoryPreset) error {
	if strings.TrimSpace(accountID) == "" || len(presets) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	stmt, err := tx.Prepare(`INSERT OR REPLACE INTO category_presets(account_id, name, color) VALUES(?, ?, ?)`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, p := range presets {
		name := strings.TrimSpace(p.Name)
		if name == "" {
			continue
		}
		color := strings.TrimSpace(p.Color)
		if color == "" {
			color = "blue"
		}
		if _, err := stmt.Exec(accountID, name, color); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ListCategoryPresets 返回账号级预设分类颜色表（合并 EWS CategoryList 与本地已使用分类名）。
func (s *MailStore) ListCategoryPresets(accountID string) ([]CategoryPreset, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]CategoryPreset, 0)
	seen := make(map[string]struct{})

	var (
		rows *sql.Rows
		err  error
	)
	if accountID != "" && accountID != "all" {
		rows, err = s.db.Query(`SELECT name, color FROM category_presets WHERE account_id = ? ORDER BY name ASC`, accountID)
	} else {
		rows, err = s.db.Query(`SELECT DISTINCT name, color FROM category_presets ORDER BY name ASC`)
	}
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var p CategoryPreset
			if scanErr := rows.Scan(&p.Name, &p.Color); scanErr == nil && p.Name != "" {
				seen[p.Name] = struct{}{}
				out = append(out, p)
			}
		}
	}

	// 补入本地已出现过但尚未入预设表的分类名
	var msgRows *sql.Rows
	if accountID != "" && accountID != "all" {
		msgRows, err = s.db.Query(`SELECT DISTINCT categories_json FROM messages WHERE account_id = ? AND categories_json != '[]' AND categories_json != '' LIMIT 200`, accountID)
	} else {
		msgRows, err = s.db.Query(`SELECT DISTINCT categories_json FROM messages WHERE categories_json != '[]' AND categories_json != '' LIMIT 200`)
	}
	if err == nil {
		defer msgRows.Close()
		for msgRows.Next() {
			var raw string
			if msgRows.Scan(&raw) == nil {
				var names []string
				if json.Unmarshal([]byte(raw), &names) == nil {
					for _, n := range names {
						n = strings.TrimSpace(n)
						if n == "" {
							continue
						}
						if _, ok := seen[n]; !ok {
							seen[n] = struct{}{}
							out = append(out, CategoryPreset{Name: n, Color: inferCategoryColor(n)})
						}
					}
				}
			}
		}
	}
	return out, nil
}

func inferCategoryColor(name string) string {
	lower := strings.ToLower(name)
	switch {
	case strings.Contains(lower, "红") || strings.Contains(lower, "red") || strings.Contains(lower, "紧急"):
		return "red"
	case strings.Contains(lower, "橙") || strings.Contains(lower, "orange"):
		return "orange"
	case strings.Contains(lower, "黄") || strings.Contains(lower, "yellow") || strings.Contains(lower, "amber"):
		return "amber"
	case strings.Contains(lower, "绿") || strings.Contains(lower, "green") || strings.Contains(lower, "完成"):
		return "green"
	case strings.Contains(lower, "青") || strings.Contains(lower, "teal"):
		return "teal"
	case strings.Contains(lower, "蓝") || strings.Contains(lower, "blue"):
		return "blue"
	case strings.Contains(lower, "紫") || strings.Contains(lower, "purple"):
		return "purple"
	case strings.Contains(lower, "粉") || strings.Contains(lower, "pink"):
		return "pink"
	default:
		palette := []string{"blue", "purple", "teal", "amber", "pink", "green", "orange"}
		sum := 0
		for _, r := range name {
			sum += int(r)
		}
		return palette[sum%len(palette)]
	}
}

func boolToInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

func nonNilAddresses(list []EmailAddress) []EmailAddress {
	if list == nil {
		return []EmailAddress{}
	}
	return list
}

// bccJSON 将密送人列表序列化为 JSON 文本（空列表统一输出 "[]"，便于 SQL CASE 判断是否覆盖）。
func bccJSON(list []EmailAddress) string {
	if len(list) == 0 {
		return "[]"
	}
	raw, err := json.Marshal(nonNilAddresses(list))
	if err != nil {
		return "[]"
	}
	return string(raw)
}

func sanitizePathSegment(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return "default"
	}
	replacer := strings.NewReplacer("/", "_", "\\", "_", "..", "_", ":", "_", " ", "_")
	return replacer.Replace(s)
}

func sanitizeFileName(name string) string {
	base := filepath.Base(strings.TrimSpace(name))
	if base == "" || base == "." || base == ".." || base == "/" {
		return "attachment.bin"
	}
	replacer := strings.NewReplacer("/", "_", "\\", "_", ":", "_")
	return replacer.Replace(base)
}

// ---- 同事头像与组织名片缓存 ----

func (s *MailStore) GetContactProfiles(emails []string) (map[string]ContactProfile, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	out := make(map[string]ContactProfile)
	if len(emails) == 0 {
		return out, nil
	}
	normalized := make([]string, 0, len(emails))
	seen := make(map[string]struct{}, len(emails))
	for _, e := range emails {
		k := strings.ToLower(strings.TrimSpace(e))
		if k == "" || !strings.Contains(k, "@") {
			continue
		}
		if _, ok := seen[k]; ok {
			continue
		}
		seen[k] = struct{}{}
		normalized = append(normalized, k)
	}
	if len(normalized) == 0 {
		return out, nil
	}

	placeholders := make([]string, len(normalized))
	args := make([]any, len(normalized))
	for i, k := range normalized {
		placeholders[i] = "?"
		args[i] = k
	}
	rows, err := s.db.Query(
		`SELECT email, display_name, title, department, company, office, phone, mobile_phone, avatar_data_url, has_photo, updated_at
FROM contact_profiles WHERE email IN (`+strings.Join(placeholders, ",")+`)`,
		args...,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var p ContactProfile
		var hasPhoto int
		if err := rows.Scan(
			&p.Email, &p.DisplayName, &p.Title, &p.Department, &p.Company,
			&p.Office, &p.Phone, &p.MobilePhone, &p.AvatarDataURL, &hasPhoto, &p.UpdatedAt,
		); err != nil {
			continue
		}
		p.HasPhoto = hasPhoto != 0
		out[strings.ToLower(p.Email)] = p
	}
	return out, nil
}

func (s *MailStore) UpsertContactProfile(p ContactProfile) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	emailKey := strings.ToLower(strings.TrimSpace(p.Email))
	if emailKey == "" || !strings.Contains(emailKey, "@") {
		return nil
	}
	if p.UpdatedAt == 0 {
		p.UpdatedAt = time.Now().UnixMilli()
	}
	_, err := s.db.Exec(
		`INSERT INTO contact_profiles(email, display_name, title, department, company, office, phone, mobile_phone, avatar_data_url, has_photo, updated_at)
VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(email) DO UPDATE SET
	display_name = CASE WHEN excluded.display_name != '' THEN excluded.display_name ELSE contact_profiles.display_name END,
	title = CASE WHEN excluded.title != '' THEN excluded.title ELSE contact_profiles.title END,
	department = CASE WHEN excluded.department != '' THEN excluded.department ELSE contact_profiles.department END,
	company = CASE WHEN excluded.company != '' THEN excluded.company ELSE contact_profiles.company END,
	office = CASE WHEN excluded.office != '' THEN excluded.office ELSE contact_profiles.office END,
	phone = CASE WHEN excluded.phone != '' THEN excluded.phone ELSE contact_profiles.phone END,
	mobile_phone = CASE WHEN excluded.mobile_phone != '' THEN excluded.mobile_phone ELSE contact_profiles.mobile_phone END,
	avatar_data_url = CASE WHEN excluded.has_photo = 1 THEN excluded.avatar_data_url ELSE contact_profiles.avatar_data_url END,
	has_photo = CASE WHEN excluded.has_photo = 1 THEN 1 ELSE contact_profiles.has_photo END,
	updated_at = excluded.updated_at`,
		emailKey, strings.TrimSpace(p.DisplayName), strings.TrimSpace(p.Title),
		strings.TrimSpace(p.Department), strings.TrimSpace(p.Company), strings.TrimSpace(p.Office),
		strings.TrimSpace(p.Phone), strings.TrimSpace(p.MobilePhone),
		p.AvatarDataURL, boolToInt(p.HasPhoto && p.AvatarDataURL != ""), p.UpdatedAt,
	)
	return err
}

// ---- 双层 AI 配置与邮件 AI 元数据持久化 ----

func (s *MailStore) GetAIConfig() AIConfig {
	s.mu.Lock()
	defer s.mu.Unlock()
	cfg := defaultAIConfig()
	var raw string
	if err := s.db.QueryRow(`SELECT value FROM app_meta WHERE key = 'ai_config_json'`).Scan(&raw); err == nil && strings.TrimSpace(raw) != "" {
		_ = json.Unmarshal([]byte(raw), &cfg)
	}
	return normalizeAIConfig(cfg)
}

func (s *MailStore) SaveAIConfig(cfg AIConfig) (AIConfig, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	clean := normalizeAIConfig(cfg)
	clean.DecisionHasKey = false
	clean.LLMHasKey = false
	raw, err := json.Marshal(clean)
	if err != nil {
		return AIConfig{}, err
	}
	if _, err := s.db.Exec(`INSERT OR REPLACE INTO app_meta(key, value) VALUES('ai_config_json', ?)`, string(raw)); err != nil {
		return AIConfig{}, err
	}
	return clean, nil
}

func (s *MailStore) UpsertMessageAIMeta(meta MessageAIMeta) error {
	if strings.TrimSpace(meta.MessageID) == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	pointsJSON, _ := json.Marshal(nonNilStrings(meta.SummaryPoints))
	actionJSON := ""
	if meta.ExtractedAction != nil && strings.TrimSpace(meta.ExtractedAction.Label) != "" {
		if b, err := json.Marshal(meta.ExtractedAction); err == nil {
			actionJSON = string(b)
		}
	}
	replies := meta.IntentReplies
	if replies == nil {
		replies = []AIIntentReply{}
	}
	repliesJSON, _ := json.Marshal(replies)
	_, err := s.db.Exec(`
INSERT INTO message_ai_meta (
	message_id, category, intent_label, priority, confidence, reason, sensitive_hr,
	one_line_ask, summary_points_json, deadline, extracted_action_json, intent_replies_json,
	decision_model, summary_model, decided_at, summarized_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(message_id) DO UPDATE SET
	category = CASE WHEN excluded.category != '' THEN excluded.category ELSE message_ai_meta.category END,
	intent_label = CASE WHEN excluded.intent_label != '' THEN excluded.intent_label ELSE message_ai_meta.intent_label END,
	priority = CASE WHEN excluded.priority != '' THEN excluded.priority ELSE message_ai_meta.priority END,
	confidence = CASE WHEN excluded.decided_at > 0 THEN excluded.confidence ELSE message_ai_meta.confidence END,
	reason = CASE WHEN excluded.reason != '' THEN excluded.reason ELSE message_ai_meta.reason END,
	sensitive_hr = CASE WHEN excluded.decided_at > 0 THEN excluded.sensitive_hr ELSE message_ai_meta.sensitive_hr END,
	one_line_ask = CASE WHEN excluded.one_line_ask != '' THEN excluded.one_line_ask ELSE message_ai_meta.one_line_ask END,
	summary_points_json = CASE WHEN excluded.summarized_at > 0 THEN excluded.summary_points_json ELSE message_ai_meta.summary_points_json END,
	deadline = CASE WHEN excluded.deadline != '' THEN excluded.deadline ELSE message_ai_meta.deadline END,
	extracted_action_json = CASE WHEN excluded.summarized_at > 0 THEN excluded.extracted_action_json ELSE message_ai_meta.extracted_action_json END,
	intent_replies_json = CASE WHEN excluded.summarized_at > 0 THEN excluded.intent_replies_json ELSE message_ai_meta.intent_replies_json END,
	decision_model = CASE WHEN excluded.decision_model != '' THEN excluded.decision_model ELSE message_ai_meta.decision_model END,
	summary_model = CASE WHEN excluded.summary_model != '' THEN excluded.summary_model ELSE message_ai_meta.summary_model END,
	decided_at = CASE WHEN excluded.decided_at > 0 THEN excluded.decided_at ELSE message_ai_meta.decided_at END,
	summarized_at = CASE WHEN excluded.summarized_at > 0 THEN excluded.summarized_at ELSE message_ai_meta.summarized_at END
`, meta.MessageID, meta.Category, meta.IntentLabel, meta.Priority, meta.Confidence, meta.Reason, boolToInt(meta.SensitiveHR),
		meta.OneLineAsk, string(pointsJSON), meta.Deadline, actionJSON, string(repliesJSON),
		meta.DecisionModel, meta.SummaryModel, meta.DecidedAt, meta.SummarizedAt)
	return err
}

func scanMessageAIMeta(r rowScanner) (MessageAIMeta, error) {
	var m MessageAIMeta
	var sensitive int
	var pointsJSON, actionJSON, repliesJSON string
	if err := r.Scan(
		&m.MessageID, &m.Category, &m.IntentLabel, &m.Priority, &m.Confidence, &m.Reason, &sensitive,
		&m.OneLineAsk, &pointsJSON, &m.Deadline, &actionJSON, &repliesJSON,
		&m.DecisionModel, &m.SummaryModel, &m.DecidedAt, &m.SummarizedAt,
	); err != nil {
		return MessageAIMeta{}, err
	}
	m.SensitiveHR = sensitive != 0
	_ = json.Unmarshal([]byte(pointsJSON), &m.SummaryPoints)
	if strings.TrimSpace(actionJSON) != "" {
		var act AIExtractedAction
		if json.Unmarshal([]byte(actionJSON), &act) == nil && act.Label != "" {
			m.ExtractedAction = &act
		}
	}
	_ = json.Unmarshal([]byte(repliesJSON), &m.IntentReplies)
	return m, nil
}

func (s *MailStore) GetMessageAIMeta(messageID string) (MessageAIMeta, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	row := s.db.QueryRow(`
SELECT message_id, category, intent_label, priority, confidence, reason, sensitive_hr,
	one_line_ask, summary_points_json, deadline, extracted_action_json, intent_replies_json,
	decision_model, summary_model, decided_at, summarized_at
FROM message_ai_meta WHERE message_id = ?`, messageID)
	meta, err := scanMessageAIMeta(row)
	if errors.Is(err, sql.ErrNoRows) {
		return MessageAIMeta{}, false, nil
	}
	if err != nil {
		return MessageAIMeta{}, false, err
	}
	return meta, true, nil
}

func (s *MailStore) GetMessageAIMetaMap(messageIDs []string) (map[string]MessageAIMeta, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]MessageAIMeta)
	if len(messageIDs) == 0 {
		return out, nil
	}
	placeholders := make([]string, len(messageIDs))
	args := make([]any, len(messageIDs))
	for i, id := range messageIDs {
		placeholders[i] = "?"
		args[i] = id
	}
	rows, err := s.db.Query(
		`SELECT message_id, category, intent_label, priority, confidence, reason, sensitive_hr,
	one_line_ask, summary_points_json, deadline, extracted_action_json, intent_replies_json,
	decision_model, summary_model, decided_at, summarized_at
FROM message_ai_meta WHERE message_id IN (`+strings.Join(placeholders, ",")+`)`,
		args...,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		if m, err := scanMessageAIMeta(rows); err == nil {
			out[m.MessageID] = m
		}
	}
	return out, nil
}
