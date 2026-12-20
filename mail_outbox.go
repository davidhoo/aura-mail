// 本文件承载离线/弱网幂等状态写回重试队列（Outbox）：
// 严格仅限 read / star / categories 三类幂等状态；严禁将发送、回复、转发、删除或移动邮件入队。

package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/emersion/go-imap/v2"
)

const (
	outboxFieldRead       = "read"
	outboxFieldStar       = "star"
	outboxFieldCategories = "categories"

	outboxMaxAttempts     = 12
	outboxFlushBatchLimit = 20
	outboxFlushTimeout    = 10 * time.Second
)

var (
	outboxURLQueryRe  = regexp.MustCompile(`(?i)((?:https?://[^\s?]+|(?:^|[\s"'<>=:(\[{])/[A-Za-z0-9._~/%-]+))\?[^\s"'<>]*`)
	outboxControlWSRe = regexp.MustCompile(`[\x00-\x1f\x7f]+`)
)

// PendingStatusWrite 表示 SQLite 中一条待同步到服务器的幂等状态修改记录。
type PendingStatusWrite struct {
	MessageID   string
	AccountID   string
	Field       string // read | star | categories
	PayloadJSON string
	Revision    int64
	Attempts    int
	NextRetryAt int64
	LastError   string
	UpdatedAt   int64
}

type outboxBoolPayload struct {
	Value     bool `json:"value"`
	BaseKnown bool `json:"baseKnown,omitempty"`
	BaseValue bool `json:"baseValue,omitempty"`
}

// outboxCategoriesPayload 额外记录待删除的历史标签集合，确保 IMAP 连续离线改分类时不会漏删旧标签。
type outboxCategoriesPayload struct {
	Categories []string `json:"categories"`
	Removed    []string `json:"removed,omitempty"`
}

func (s *MailService) outboxNow() time.Time {
	if s.outboxNowFn != nil {
		return s.outboxNowFn()
	}
	return time.Now()
}

// 锁序：bgPollMu -> outboxFlushLocks[accountID] -> statusWriteLocks[msg+field] -> easFolderOpLocks -> easFolderSyncMu / store.mu

func (s *MailService) tryLockOutboxFlush(accountID string) (func(), bool) {
	s.outboxFlushMu.Lock()
	if s.outboxFlushLocks == nil {
		s.outboxFlushLocks = make(map[string]*sync.Mutex)
	}
	mu := s.outboxFlushLocks[accountID]
	if mu == nil {
		mu = &sync.Mutex{}
		s.outboxFlushLocks[accountID] = mu
	}
	s.outboxFlushMu.Unlock()
	if !mu.TryLock() {
		return nil, false
	}
	return mu.Unlock, true
}

func (s *MailService) getStatusWriteLock(messageID, field string) *sync.Mutex {
	key := messageID + "\x00" + field
	s.statusWriteMu.Lock()
	if s.statusWriteLocks == nil {
		s.statusWriteLocks = make(map[string]*sync.Mutex)
	}
	mu := s.statusWriteLocks[key]
	if mu == nil {
		mu = &sync.Mutex{}
		s.statusWriteLocks[key] = mu
	}
	s.statusWriteMu.Unlock()
	return mu
}

func (s *MailService) lockStatusWrite(messageID, field string) func() {
	mu := s.getStatusWriteLock(messageID, field)
	mu.Lock()
	return mu.Unlock
}

func (s *MailService) tryLockStatusWrite(messageID, field string) (func(), bool) {
	mu := s.getStatusWriteLock(messageID, field)
	if !mu.TryLock() {
		return nil, false
	}
	return mu.Unlock, true
}

func outboxBackoffDuration(attempts int) time.Duration {
	switch {
	case attempts <= 1:
		return 30 * time.Second
	case attempts == 2:
		return 1 * time.Minute
	case attempts == 3:
		return 2 * time.Minute
	case attempts == 4:
		return 5 * time.Minute
	case attempts == 5:
		return 10 * time.Minute
	default:
		return 15 * time.Minute
	}
}

func encodeOutboxBool(val bool) string {
	b, _ := json.Marshal(outboxBoolPayload{Value: val})
	return string(b)
}

func encodeOutboxRead(val, baseVal bool) string {
	b, _ := json.Marshal(outboxBoolPayload{Value: val, BaseKnown: true, BaseValue: baseVal})
	return string(b)
}

func decodeOutboxBoolPayload(raw string) (outboxBoolPayload, error) {
	var p outboxBoolPayload
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		return outboxBoolPayload{}, err
	}
	return p, nil
}

func decodeOutboxBool(raw string) (bool, error) {
	p, err := decodeOutboxBoolPayload(raw)
	if err != nil {
		return false, err
	}
	return p.Value, nil
}

// mergeOutboxReadPayload 合并连续离线 read 变更时保留首次入队的基准状态 BaseValue，
// 使未读→已读→未读等往返切换在 SyncAccount 校准未读计数时精准抵消为 delta=0。
func mergeOutboxReadPayload(existingRaw, incomingRaw string) string {
	next, err := decodeOutboxBoolPayload(incomingRaw)
	if err != nil {
		return incomingRaw
	}
	old, err := decodeOutboxBoolPayload(existingRaw)
	if err != nil {
		return incomingRaw
	}
	if old.BaseKnown {
		next.BaseKnown = true
		next.BaseValue = old.BaseValue
	}
	b, _ := json.Marshal(next)
	return string(b)
}

func encodeOutboxCategories(clean, removed []string) string {
	if clean == nil {
		clean = []string{}
	}
	b, _ := json.Marshal(outboxCategoriesPayload{
		Categories: clean,
		Removed:    dedupeTrimmedStrings(removed),
	})
	return string(b)
}

func decodeOutboxCategories(raw string) (outboxCategoriesPayload, error) {
	var p outboxCategoriesPayload
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		return outboxCategoriesPayload{}, err
	}
	if p.Categories == nil {
		p.Categories = []string{}
	}
	return p, nil
}

func dedupeTrimmedStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		v := strings.TrimSpace(s)
		if v == "" {
			continue
		}
		key := strings.ToLower(v)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, v)
	}
	return out
}

func diffRemovedCategories(prev, next []string) []string {
	if len(prev) == 0 {
		return nil
	}
	// 使用小写键比较，防止 IMAP 大小写不敏感关键字在 CatA -> CatB -> cata 回滚时误删目标标签
	keep := make(map[string]struct{}, len(next))
	for _, n := range next {
		if v := strings.ToLower(strings.TrimSpace(n)); v != "" {
			keep[v] = struct{}{}
		}
	}
	var removed []string
	for _, old := range prev {
		v := strings.TrimSpace(old)
		if v == "" {
			continue
		}
		if _, ok := keep[strings.ToLower(v)]; !ok {
			removed = append(removed, v)
		}
	}
	return dedupeTrimmedStrings(removed)
}

// mergeOutboxCategoriesPayload 合并同一邮件连续离线修改分类的待删除集合（大小写无关去重）。
func mergeOutboxCategoriesPayload(existingRaw, incomingRaw string) string {
	next, err := decodeOutboxCategories(incomingRaw)
	if err != nil {
		return incomingRaw
	}
	old, err := decodeOutboxCategories(existingRaw)
	if err != nil {
		return encodeOutboxCategories(next.Categories, next.Removed)
	}
	keep := make(map[string]struct{}, len(next.Categories))
	for _, c := range next.Categories {
		if v := strings.ToLower(strings.TrimSpace(c)); v != "" {
			keep[v] = struct{}{}
		}
	}
	mergedRemoved := make([]string, 0, len(old.Removed)+len(old.Categories)+len(next.Removed))
	for _, list := range [][]string{old.Removed, old.Categories, next.Removed} {
		for _, item := range list {
			v := strings.TrimSpace(item)
			if v == "" {
				continue
			}
			if _, ok := keep[strings.ToLower(v)]; ok {
				continue
			}
			mergedRemoved = append(mergedRemoved, v)
		}
	}
	return encodeOutboxCategories(next.Categories, mergedRemoved)
}

// sanitizeOutboxError 脱敏 URL 查询参数（如 EAS User=/DeviceId=）并清理控制字符，防止敏感信息留存与日志注入。
func sanitizeOutboxError(err error) string {
	if err == nil {
		return ""
	}
	msg := strings.TrimSpace(err.Error())
	msg = outboxURLQueryRe.ReplaceAllString(msg, "$1?redacted")
	msg = outboxControlWSRe.ReplaceAllString(msg, " ")
	runes := []rune(msg)
	if len(runes) > 240 {
		return string(runes[:240]) + "…"
	}
	return msg
}

// withEASWriteHintQueued 在 EAS 写回失败且已入队时附加统一提示（保留既有「本地已更新」「暂未同步到服务器」子串）。
func withEASWriteHintQueued(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%w（本地已更新，暂未同步到服务器，联网后将自动重试）", err)
}

// withStatusWriteQueuedHint 在非 EAS 通道写回失败且已入队时附加统一提示。
func withStatusWriteQueuedHint(prefix string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s，暂未同步到服务器（联网后将自动重试）：%w", prefix, err)
}

// isRetryableStatusWriteError 区分可重试的弱网/临时服务端故障与不可重试的永久错误。
// context.Canceled 由消费端单独判断，不计为故障也不丢弃任务。
func isRetryableStatusWriteError(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var ewsErr *ewsRequestError
	if errors.As(err, &ewsErr) && ewsErr != nil {
		if ewsErr.HTTPStatus == 401 || ewsErr.HTTPStatus == 403 || ewsErr.HTTPStatus == 404 || strings.EqualFold(ewsErr.ResponseCode, "ErrorItemNotFound") {
			return false
		}
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	msg := strings.ToLower(strings.TrimSpace(err.Error()))
	// 使用精确状态码上下文匹配，避免误伤 trace/request ID 中恰好包含 401/403 的临时错误
	nonRetryableMarkers := []string{
		"http 401", "http 403", "http 404",
		"status 401", "status 403", "status 404",
		"（401）", "（403）", "（404）", "(401)", "(403)", "(404)",
		"401 unauthorized", "403 forbidden", "404 not found",
		"unauthorized", "forbidden",
		"认证失败", "凭据", "钥匙串", "token 已失效", "登录已过期",
		"暂不支持的协议", "非法字符", "不能包含空格", "invalid character",
		"必须是合法的 https", "erroritemnotfound",
	}
	for _, marker := range nonRetryableMarkers {
		if strings.Contains(msg, marker) {
			return false
		}
	}
	return true
}

// ---- SQLite pending_status_writes 持久化存取 ----

func accountWritableLocked(db *sql.DB, accountID string) bool {
	var readOnly, paused int
	if err := db.QueryRow(`SELECT read_only_mode, paused FROM accounts WHERE id = ?`, accountID).Scan(&readOnly, &paused); err != nil {
		return false
	}
	return readOnly == 0 && paused == 0
}

func (s *MailStore) UpsertPendingStatusWrite(accountID, messageID, field, payloadJSON, lastErr string, nextRetryAt int64) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !accountWritableLocked(s.db, accountID) {
		return 0, nil
	}
	nowMs := time.Now().UnixMilli()
	var oldRev int64
	var oldPayload string
	err := s.db.QueryRow(`SELECT revision, payload_json FROM pending_status_writes WHERE message_id = ? AND field = ?`, messageID, field).Scan(&oldRev, &oldPayload)
	if err == nil {
		finalPayload := payloadJSON
		if field == outboxFieldCategories {
			finalPayload = mergeOutboxCategoriesPayload(oldPayload, payloadJSON)
		} else if field == outboxFieldRead {
			finalPayload = mergeOutboxReadPayload(oldPayload, payloadJSON)
		}
		newRev := oldRev + 1
		_, uErr := s.db.Exec(
			`UPDATE pending_status_writes
			 SET account_id = ?, payload_json = ?, revision = ?, attempts = 0, next_retry_at = ?, last_error = ?, updated_at = ?
			 WHERE message_id = ? AND field = ?`,
			accountID, finalPayload, newRev, nextRetryAt, lastErr, nowMs, messageID, field,
		)
		return newRev, uErr
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	_, iErr := s.db.Exec(
		`INSERT INTO pending_status_writes(message_id, account_id, field, payload_json, revision, attempts, next_retry_at, last_error, updated_at)
		 VALUES(?, ?, ?, ?, 1, 0, ?, ?, ?)`,
		messageID, accountID, field, payloadJSON, nextRetryAt, lastErr, nowMs,
	)
	return 1, iErr
}

// UpdatePendingStatusWriteIfExists 仅在队列中原本已存在该 (message_id, field) 记录时升级 revision 并返回合并后的载荷；
// 正常在线路径（队列为空）0 次写盘。
func (s *MailStore) UpdatePendingStatusWriteIfExists(accountID, messageID, field, payloadJSON string, nextRetryAt int64) (int64, string, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !accountWritableLocked(s.db, accountID) {
		return 0, payloadJSON, false, nil
	}
	var oldRev int64
	var oldPayload string
	err := s.db.QueryRow(`SELECT revision, payload_json FROM pending_status_writes WHERE message_id = ? AND field = ?`, messageID, field).Scan(&oldRev, &oldPayload)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, payloadJSON, false, nil
	}
	if err != nil {
		return 0, payloadJSON, false, err
	}
	finalPayload := payloadJSON
	if field == outboxFieldCategories {
		finalPayload = mergeOutboxCategoriesPayload(oldPayload, payloadJSON)
	} else if field == outboxFieldRead {
		finalPayload = mergeOutboxReadPayload(oldPayload, payloadJSON)
	}
	newRev := oldRev + 1
	_, uErr := s.db.Exec(
		`UPDATE pending_status_writes
		 SET account_id = ?, payload_json = ?, revision = ?, attempts = 0, next_retry_at = ?, last_error = '', updated_at = ?
		 WHERE message_id = ? AND field = ?`,
		accountID, finalPayload, newRev, nextRetryAt, time.Now().UnixMilli(), messageID, field,
	)
	return newRev, finalPayload, uErr == nil, uErr
}

func (s *MailStore) GetPendingStatusWriteRevision(messageID, field string) (int64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var rev int64
	if err := s.db.QueryRow(`SELECT revision FROM pending_status_writes WHERE message_id = ? AND field = ?`, messageID, field).Scan(&rev); err != nil {
		return 0, false
	}
	return rev, true
}

func (s *MailStore) CompletePendingStatusWriteIfRevision(messageID, field string, expectedRev int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`DELETE FROM pending_status_writes WHERE message_id = ? AND field = ? AND revision = ?`, messageID, field, expectedRev)
	return err
}

func (s *MailStore) DeletePendingStatusWrite(messageID, field string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`DELETE FROM pending_status_writes WHERE message_id = ? AND field = ?`, messageID, field)
	return err
}

func (s *MailStore) MarkPendingStatusWriteFailed(messageID, field string, expectedRev int64, nextRetryAt int64, lastErr string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var attempts int
	err := s.db.QueryRow(
		`SELECT attempts FROM pending_status_writes WHERE message_id = ? AND field = ? AND revision = ?`,
		messageID, field, expectedRev,
	).Scan(&attempts)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	nextAttempts := attempts + 1
	if nextAttempts >= outboxMaxAttempts {
		_, dErr := s.db.Exec(`DELETE FROM pending_status_writes WHERE message_id = ? AND field = ? AND revision = ?`, messageID, field, expectedRev)
		return true, dErr
	}
	_, uErr := s.db.Exec(
		`UPDATE pending_status_writes SET attempts = ?, next_retry_at = ?, last_error = ?, updated_at = ?
		 WHERE message_id = ? AND field = ? AND revision = ?`,
		nextAttempts, nextRetryAt, lastErr, time.Now().UnixMilli(), messageID, field, expectedRev,
	)
	return false, uErr
}

func (s *MailStore) ClearAccountPendingStatusWrites(accountID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`DELETE FROM pending_status_writes WHERE account_id = ?`, accountID)
	return err
}

func (s *MailStore) HasDuePendingStatusWrites(nowMs int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	var exists int
	_ = s.db.QueryRow(
		`SELECT EXISTS(
				SELECT 1 FROM pending_status_writes p
				JOIN accounts a ON a.id = p.account_id
				WHERE a.paused = 0 AND a.read_only_mode = 0 AND p.next_retry_at <= ?
			)`,
		nowMs,
	).Scan(&exists)
	return exists != 0
}

func (s *MailStore) ListDuePendingStatusWrites(accountID string, nowMs int64, limit int) ([]PendingStatusWrite, error) {
	if limit <= 0 {
		limit = outboxFlushBatchLimit
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(
		`SELECT message_id, account_id, field, payload_json, revision, attempts, next_retry_at, last_error, updated_at
		 FROM pending_status_writes
		 WHERE account_id = ? AND next_retry_at <= ?
		 ORDER BY next_retry_at ASC, updated_at ASC
		 LIMIT ?`,
		accountID, nowMs, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanPendingStatusWrites(rows)
}

func (s *MailStore) ListPendingStatusWritesByFolder(accountID, folderID string) ([]PendingStatusWrite, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(
		`SELECT p.message_id, p.account_id, p.field, p.payload_json, p.revision, p.attempts, p.next_retry_at, p.last_error, p.updated_at
		 FROM pending_status_writes p
		 JOIN messages m ON m.id = p.message_id
		 WHERE p.account_id = ? AND m.folder_id = ?`,
		accountID, folderID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanPendingStatusWrites(rows)
}

func (s *MailStore) ListAllPendingStatusWrites(accountID string) ([]PendingStatusWrite, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(
		`SELECT message_id, account_id, field, payload_json, revision, attempts, next_retry_at, last_error, updated_at
		 FROM pending_status_writes
		 WHERE account_id = ?
		 ORDER BY updated_at ASC`,
		accountID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanPendingStatusWrites(rows)
}

// ListFolderEASLocalReadRows 查询某目录下全部带 EAS 身份且本地已读的邮件（无 500 条限制，含已归档邮件），
// 并完整加载 easSummaryMatchesFingerprint 所需的全部防冲突指纹列。
func (s *MailStore) ListFolderEASLocalReadRows(accountID, folderID string) ([]MessageSummary, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(
		`SELECT id, subject, sender_name, sender_email, to_json, cc_json, received_at, is_read, eas_remote_id,
		        conversation_id, conversation_guid, internet_message_id
		 FROM messages
		 WHERE account_id = ? AND folder_id = ? AND eas_remote_id != '' AND is_read = 1`,
		accountID, folderID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []MessageSummary
	for rows.Next() {
		var m MessageSummary
		var isRead int
		var easID, toJSON, ccJSON string
		if err := rows.Scan(
			&m.ID, &m.Subject, &m.SenderName, &m.SenderEmail, &toJSON, &ccJSON,
			&m.ReceivedAt, &isRead, &easID,
			&m.ConversationID, &m.ConversationGUID, &m.InternetMessageID,
		); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(toJSON), &m.To)
		_ = json.Unmarshal([]byte(ccJSON), &m.Cc)
		m.AccountID = accountID
		m.FolderID = folderID
		m.IsRead = isRead != 0
		m.HasEASIdentity = strings.TrimSpace(easID) != ""
		out = append(out, m)
	}
	return out, rows.Err()
}

func scanPendingStatusWrites(rows *sql.Rows) ([]PendingStatusWrite, error) {
	var out []PendingStatusWrite
	for rows.Next() {
		var p PendingStatusWrite
		if err := rows.Scan(&p.MessageID, &p.AccountID, &p.Field, &p.PayloadJSON, &p.Revision, &p.Attempts, &p.NextRetryAt, &p.LastError, &p.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// recordPendingStatusWriteOutcome 统一处理在线状态写回结果与重试入队。
func (s *MailService) recordPendingStatusWriteOutcome(
	store *MailStore,
	accountID, messageID, field, payloadJSON string,
	preRev int64,
	hasPre bool,
	preErr error,
	easAttempted bool,
	prefix string,
	syncErr error,
) error {
	if syncErr == nil {
		if hasPre {
			if err := store.CompletePendingStatusWriteIfRevision(messageID, field, preRev); err != nil {
				log.Printf("[outbox] 清理已完成状态失败 field=%s err=%q", field, sanitizeOutboxError(err))
			}
		} else if preErr != nil {
			// 前置查询异常时保守做一次无条件清理，避免残留旧任务反向覆写服务器
			if err := store.DeletePendingStatusWrite(messageID, field); err != nil {
				log.Printf("[outbox] 兜底清理状态失败 field=%s err=%q", field, sanitizeOutboxError(err))
			}
		}
		return nil
	}
	if errors.Is(syncErr, context.Canceled) {
		if easAttempted {
			return withEASWriteHint(syncErr)
		}
		return fmt.Errorf("%s，但同步至服务器失败：%w", prefix, syncErr)
	}
	if isRetryableStatusWriteError(syncErr) {
		// 首次失败将 next_retry_at 设为当前时刻，保证用户恢复网络后点同步或下一拍 30s 轮询可立即补写；
		// 仅在后续后台重试继续失败时才按指数退避（30s -> 1m -> 2m -> 5m -> 10m -> 15m）拉长间隔。
		cleanErr := sanitizeOutboxError(syncErr)
		if hasPre {
			if _, err := store.MarkPendingStatusWriteFailed(messageID, field, preRev, s.outboxNow().UnixMilli(), cleanErr); err != nil {
				log.Printf("[outbox] 记录状态写回失败次数异常 field=%s err=%q", field, sanitizeOutboxError(err))
			}
		} else {
			if _, err := store.UpsertPendingStatusWrite(accountID, messageID, field, payloadJSON, cleanErr, s.outboxNow().UnixMilli()); err != nil {
				log.Printf("[outbox] 入队状态写回异常 field=%s err=%q", field, sanitizeOutboxError(err))
			}
		}
		if easAttempted {
			return withEASWriteHintQueued(syncErr)
		}
		return withStatusWriteQueuedHint(prefix, syncErr)
	}
	if hasPre {
		_ = store.CompletePendingStatusWriteIfRevision(messageID, field, preRev)
	} else if preErr != nil {
		_ = store.DeletePendingStatusWrite(messageID, field)
	}
	if easAttempted {
		return withEASWriteHint(syncErr)
	}
	return fmt.Errorf("%s，但同步至服务器失败：%w", prefix, syncErr)
}

// ---- 同步入库保护 ----

// restorePendingStatusWritesForFolder 在远端元数据同步入库后，用细粒度锁与 revision 复核保护恢复本地待同步状态。
// 注意：本函数不修改 folders.unread_count，避免在未覆写目录计数的路径发生双重扣减或反向膨胀；
// 仅在服务器统计刚覆写目录计数处由 applyPendingReadDelta* 精确校准一次。
func (s *MailService) restorePendingStatusWritesForFolder(store *MailStore, accountID, folderID string) bool {
	if store == nil || strings.TrimSpace(accountID) == "" || strings.TrimSpace(folderID) == "" {
		return false
	}
	items, err := store.ListPendingStatusWritesByFolder(accountID, folderID)
	if err != nil || len(items) == 0 {
		return false
	}
	restoredRead := false
	for _, item := range items {
		unlockItem, locked := s.tryLockStatusWrite(item.MessageID, item.Field)
		if !locked {
			continue
		}
		curRev, exists := store.GetPendingStatusWriteRevision(item.MessageID, item.Field)
		if !exists || curRev != item.Revision {
			unlockItem()
			continue
		}
		switch item.Field {
		case outboxFieldRead:
			if wantRead, dErr := decodeOutboxBool(item.PayloadJSON); dErr == nil {
				cur, gErr := store.GetMessageSummary(item.MessageID)
				if gErr == nil && cur.IsRead != wantRead {
					_ = store.MarkLocalRead(item.MessageID, wantRead)
					restoredRead = true
				}
			}
		case outboxFieldStar:
			if v, err := decodeOutboxBool(item.PayloadJSON); err == nil {
				_ = store.SetLocalStarred(item.MessageID, v)
			}
		case outboxFieldCategories:
			if p, err := decodeOutboxCategories(item.PayloadJSON); err == nil {
				_, _ = store.UpdateMessageCategories(item.MessageID, p.Categories)
			}
		}
		unlockItem()
	}
	return restoredRead
}

// pendingReadUnreadDelta 计算单条待同步 read 项相对于服务器/入队前基准的未读计数差值。
// 往返切换（base == want）或多端已同步（serverSeen == want）均返回 0。
func pendingReadUnreadDelta(payload outboxBoolPayload, serverSeen map[string]bool, messageID string) int {
	if serverSeen != nil {
		if seen, ok := serverSeen[messageID]; ok {
			if seen == payload.Value {
				return 0
			}
			if payload.Value {
				return -1
			}
			return 1
		}
	}
	if payload.BaseKnown && payload.BaseValue == payload.Value {
		return 0
	}
	if payload.Value {
		return -1
	}
	return 1
}

// applyPendingReadDeltaToFolderUnreadCount 仅在服务器统计刚刚覆写了 folder.unread_count 时调用一次，
// 根据该目录下未归档的待同步 read 队列项校准差值（持细粒度锁复核 revision，优先使用 serverSeen 避免往返/多端漂移）。
func (s *MailService) applyPendingReadDeltaToFolderUnreadCount(store *MailStore, accountID, folderID string, serverSeen map[string]bool) {
	if store == nil || strings.TrimSpace(accountID) == "" || strings.TrimSpace(folderID) == "" {
		return
	}
	items, err := store.ListPendingStatusWritesByFolder(accountID, folderID)
	if err != nil || len(items) == 0 {
		return
	}
	delta := 0
	for _, item := range items {
		if item.Field != outboxFieldRead {
			continue
		}
		unlockItem, locked := s.tryLockStatusWrite(item.MessageID, item.Field)
		if !locked {
			continue
		}
		curRev, exists := store.GetPendingStatusWriteRevision(item.MessageID, item.Field)
		if !exists || curRev != item.Revision {
			unlockItem()
			continue
		}
		payload, dErr := decodeOutboxBoolPayload(item.PayloadJSON)
		if dErr == nil {
			if cur, gErr := store.GetMessageSummary(item.MessageID); gErr == nil && !cur.LocalArchived {
				delta += pendingReadUnreadDelta(payload, serverSeen, item.MessageID)
			}
		}
		unlockItem()
	}
	if delta != 0 {
		store.AdjustFolderUnreadDelta(folderID, delta)
	}
}

// applyPendingReadDeltaToAccountFolders 仅在 SyncAccount 的 UpsertFolders 刚以服务器统计覆写账号各目录未读数后调用一次。
func (s *MailService) applyPendingReadDeltaToAccountFolders(store *MailStore, accountID string) {
	if store == nil || strings.TrimSpace(accountID) == "" {
		return
	}
	items, err := store.ListAllPendingStatusWrites(accountID)
	if err != nil || len(items) == 0 {
		return
	}
	deltas := make(map[string]int)
	for _, item := range items {
		if item.Field != outboxFieldRead {
			continue
		}
		unlockItem, locked := s.tryLockStatusWrite(item.MessageID, item.Field)
		if !locked {
			continue
		}
		curRev, exists := store.GetPendingStatusWriteRevision(item.MessageID, item.Field)
		if !exists || curRev != item.Revision {
			unlockItem()
			continue
		}
		payload, dErr := decodeOutboxBoolPayload(item.PayloadJSON)
		if dErr == nil {
			if cur, gErr := store.GetMessageSummary(item.MessageID); gErr == nil && !cur.LocalArchived && cur.FolderID != "" {
				if d := pendingReadUnreadDelta(payload, nil, item.MessageID); d != 0 {
					deltas[cur.FolderID] += d
				}
			}
		}
		unlockItem()
	}
	for fid, delta := range deltas {
		if delta != 0 {
			store.AdjustFolderUnreadDelta(fid, delta)
		}
	}
}

// ---- 共享的底层远端状态写回函数 ----

func (s *MailService) syncMessageReadRemote(
	ctx context.Context,
	store *MailStore,
	acc Account,
	secret AccountSecret,
	summary MessageSummary,
	isRead bool,
) (bool, error) {
	easAttempted := false
	var syncErr error
	switch acc.Provider {
	case ProviderExchangeGraph:
		syncErr = s.graphClient.SetReadStatus(ctx, acc.Endpoint, secret.AccessToken, summary.RemoteID, isRead)
	case ProviderExchangeEWS:
		_, syncErr = s.runEWSDualWrite(ctx, acc,
			func(c context.Context) error {
				if strings.HasPrefix(summary.RemoteID, "eas:") {
					// 该邮件系外网 EAS 通道收取，EWS 无法处理（未发起任何写请求），交由调度改走 EAS
					return errEASOnlyTarget
				}
				return s.ewsClient.SetReadStatus(c, acc.Endpoint, EWSAuthType(acc.AuthMode), secret.Username, secret.Password, summary.RemoteID, isRead)
			},
			func(c context.Context) error {
				easAttempted = true
				easSecret := s.ensureEASSecretReady(acc, secret)
				folder, easMsgID, resolveErr := s.resolveEASMessageTarget(c, store, acc, easSecret, summary)
				if resolveErr != nil {
					return resolveErr
				}
				_, wErr := s.easItemWriteWithSelfHealResult(c, store, acc, easSecret, folder, summary, easMsgID, func(cc context.Context, fldID, syncKey, msgID string, updater func(string)) (string, error) {
					return s.getEASClient().SetReadStatus(cc, easEndpointForAccount(acc), easSecret.Username, easSecret.Password, easSecret.DeviceID, easSecret.ProtocolVersion, easSecret.PolicyKey, fldID, syncKey, msgID, isRead, updater)
				})
				return wErr
			},
		)
	case ProviderExchangeEAS:
		easAttempted = true
		folder, fErr := store.GetFolder(summary.FolderID)
		if fErr != nil {
			syncErr = fmt.Errorf("未找到邮件所属目录：%w", fErr)
			break
		}
		easMsgID := easMessageRemoteID(summary)
		if easMsgID == "" {
			syncErr = errors.New("该邮件缺少服务器索引，请先同步账号后重试")
			break
		}
		_, syncErr = s.easItemWriteWithSelfHealResult(ctx, store, acc, secret, folder, summary, easMsgID, func(cc context.Context, fldID, syncKey, msgID string, updater func(string)) (string, error) {
			return s.getEASClient().SetReadStatus(cc, acc.Endpoint, secret.Username, secret.Password, secret.DeviceID, secret.ProtocolVersion, secret.PolicyKey, fldID, syncKey, msgID, isRead, updater)
		})
	case ProviderIMAP:
		if isRead {
			syncErr = s.getIMAPClient().SetFlags(ctx, imapAuthFor(acc, secret), imapRefFor(summary), []imap.Flag{imap.FlagSeen}, nil)
		} else {
			syncErr = s.getIMAPClient().SetFlags(ctx, imapAuthFor(acc, secret), imapRefFor(summary), nil, []imap.Flag{imap.FlagSeen})
		}
	default:
		syncErr = fmt.Errorf("暂不支持的协议：%s", acc.Provider)
	}
	return easAttempted, syncErr
}

func (s *MailService) syncMessageStarRemote(
	ctx context.Context,
	store *MailStore,
	acc Account,
	secret AccountSecret,
	summary MessageSummary,
	starred bool,
) (bool, error) {
	easAttempted := false
	var syncErr error
	switch acc.Provider {
	case ProviderExchangeGraph:
		syncErr = s.graphClient.SetFlagStatus(ctx, acc.Endpoint, secret.AccessToken, summary.RemoteID, starred)
	case ProviderExchangeEWS:
		_, syncErr = s.runEWSDualWrite(ctx, acc,
			func(c context.Context) error {
				if strings.HasPrefix(summary.RemoteID, "eas:") {
					return errEASOnlyTarget
				}
				return s.ewsClient.SetFlagStatus(c, acc.Endpoint, EWSAuthType(acc.AuthMode), secret.Username, secret.Password, summary.RemoteID, starred)
			},
			func(c context.Context) error {
				easAttempted = true
				easSecret := s.ensureEASSecretReady(acc, secret)
				folder, easMsgID, resolveErr := s.resolveEASMessageTarget(c, store, acc, easSecret, summary)
				if resolveErr != nil {
					return resolveErr
				}
				_, wErr := s.easItemWriteWithSelfHealResult(c, store, acc, easSecret, folder, summary, easMsgID, func(cc context.Context, fldID, syncKey, msgID string, updater func(string)) (string, error) {
					return s.getEASClient().SetFlagStatus(cc, easEndpointForAccount(acc), easSecret.Username, easSecret.Password, easSecret.DeviceID, easSecret.ProtocolVersion, easSecret.PolicyKey, fldID, syncKey, msgID, starred, updater)
				})
				return wErr
			},
		)
	case ProviderExchangeEAS:
		easAttempted = true
		folder, fErr := store.GetFolder(summary.FolderID)
		if fErr != nil {
			syncErr = fmt.Errorf("未找到邮件所属目录：%w", fErr)
			break
		}
		easMsgID := easMessageRemoteID(summary)
		if easMsgID == "" {
			syncErr = errors.New("该邮件缺少外网通道索引，请先同步账号后重试")
			break
		}
		_, syncErr = s.easItemWriteWithSelfHealResult(ctx, store, acc, secret, folder, summary, easMsgID, func(cc context.Context, fldID, syncKey, msgID string, updater func(string)) (string, error) {
			return s.getEASClient().SetFlagStatus(cc, acc.Endpoint, secret.Username, secret.Password, secret.DeviceID, secret.ProtocolVersion, secret.PolicyKey, fldID, syncKey, msgID, starred, updater)
		})
	case ProviderIMAP:
		if starred {
			syncErr = s.getIMAPClient().SetFlags(ctx, imapAuthFor(acc, secret), imapRefFor(summary), []imap.Flag{imap.FlagFlagged}, nil)
		} else {
			syncErr = s.getIMAPClient().SetFlags(ctx, imapAuthFor(acc, secret), imapRefFor(summary), nil, []imap.Flag{imap.FlagFlagged})
		}
	default:
		syncErr = fmt.Errorf("暂不支持的协议：%s", acc.Provider)
	}
	return easAttempted, syncErr
}

func (s *MailService) syncMessageCategoriesRemote(
	ctx context.Context,
	store *MailStore,
	acc Account,
	secret AccountSecret,
	summary MessageSummary,
	removedCategories []string,
	clean []string,
) (bool, error) {
	easAttempted := false
	var syncErr error
	switch acc.Provider {
	case ProviderExchangeGraph:
		syncErr = s.graphClient.UpdateCategories(ctx, acc.Endpoint, secret.AccessToken, summary.RemoteID, clean)
	case ProviderExchangeEWS:
		_, syncErr = s.runEWSDualWrite(ctx, acc,
			func(c context.Context) error {
				if strings.HasPrefix(summary.RemoteID, "eas:") {
					return errEASOnlyTarget
				}
				return s.ewsClient.UpdateCategories(c, acc.Endpoint, EWSAuthType(acc.AuthMode), secret.Username, secret.Password, summary.RemoteID, clean)
			},
			func(c context.Context) error {
				easAttempted = true
				easSecret := s.ensureEASSecretReady(acc, secret)
				folder, easMsgID, resolveErr := s.resolveEASMessageTarget(c, store, acc, easSecret, summary)
				if resolveErr != nil {
					return resolveErr
				}
				return s.easItemWriteWithSelfHeal(c, store, acc, easSecret, folder, summary, easMsgID, func(cc context.Context, fldID, syncKey, msgID string, updater func(string)) (string, error) {
					return s.getEASClient().UpdateCategories(cc, easEndpointForAccount(acc), easSecret.Username, easSecret.Password, easSecret.DeviceID, easSecret.ProtocolVersion, easSecret.PolicyKey, fldID, syncKey, msgID, clean, updater)
				})
			},
		)
	case ProviderExchangeEAS:
		easAttempted = true
		folder, fErr := store.GetFolder(summary.FolderID)
		if fErr != nil {
			syncErr = fmt.Errorf("未找到邮件所属目录：%w", fErr)
			break
		}
		easMsgID := easMessageRemoteID(summary)
		if easMsgID == "" {
			syncErr = errors.New("该邮件缺少外网通道索引，请先同步账号后重试")
			break
		}
		syncErr = s.easItemWriteWithSelfHeal(ctx, store, acc, secret, folder, summary, easMsgID, func(cc context.Context, fldID, syncKey, msgID string, updater func(string)) (string, error) {
			return s.getEASClient().UpdateCategories(cc, acc.Endpoint, secret.Username, secret.Password, secret.DeviceID, secret.ProtocolVersion, secret.PolicyKey, fldID, syncKey, msgID, clean, updater)
		})
	case ProviderIMAP:
		keep := make(map[string]struct{}, len(clean))
		var add []imap.Flag
		for _, name := range clean {
			keep[strings.ToLower(strings.TrimSpace(name))] = struct{}{}
			if flag, fErr := imapCategoryFlag(name); fErr == nil {
				add = append(add, flag)
			}
		}
		var remove []imap.Flag
		for _, name := range removedCategories {
			if _, ok := keep[strings.ToLower(strings.TrimSpace(name))]; ok {
				continue
			}
			if flag, fErr := imapCategoryFlag(name); fErr == nil {
				remove = append(remove, flag)
			}
		}
		if len(add) > 0 || len(remove) > 0 {
			syncErr = s.getIMAPClient().SetFlags(ctx, imapAuthFor(acc, secret), imapRefFor(summary), add, remove)
		}
	default:
		syncErr = fmt.Errorf("暂不支持的协议：%s", acc.Provider)
	}
	return easAttempted, syncErr
}

// ---- Outbox 消费引擎 ----

// flushPendingStatusWrites 安全消费指定账号下到期的幂等状态写回任务（单飞、细粒度互斥、逐条复检只读/暂停）。
func (s *MailService) flushPendingStatusWrites(ctx context.Context, accountID string) int {
	if ctx == nil {
		ctx = context.Background()
	}
	unlock, ok := s.tryLockOutboxFlush(accountID)
	if !ok {
		return 0
	}
	defer unlock()

	store, err := s.ensureStore()
	if err != nil {
		return 0
	}
	acc, err := store.GetAccount(accountID)
	if err != nil || acc.Paused {
		return 0
	}
	if acc.ReadOnlyMode {
		_ = store.ClearAccountPendingStatusWrites(accountID)
		return 0
	}

	now := s.outboxNow()
	nowMs := now.UnixMilli()
	items, err := store.ListDuePendingStatusWrites(accountID, nowMs, outboxFlushBatchLimit)
	if err != nil || len(items) == 0 {
		return 0
	}

	fCtx, cancel := context.WithTimeout(ctx, outboxFlushTimeout)
	defer cancel()

	secret, secErr := s.resolveValidSecret(fCtx, acc)
	if secErr != nil {
		if errors.Is(secErr, context.Canceled) && (ctx.Err() != nil || fCtx.Err() != nil) {
			return 0
		}
		// 凭据获取失败也必须推进退避，避免 30s ticker 引发钥匙串弹窗或 OAuth 刷新风暴
		cleanErr := sanitizeOutboxError(secErr)
		for _, item := range items {
			nextRetryAt := s.outboxNow().Add(outboxBackoffDuration(item.Attempts + 1)).UnixMilli()
			dropped, _ := store.MarkPendingStatusWriteFailed(item.MessageID, item.Field, item.Revision, nextRetryAt, cleanErr)
			if dropped {
				log.Printf("[outbox] 凭据持续不可用，放弃状态写回 account=%s field=%s err=%q", accountID, item.Field, cleanErr)
			}
		}
		return 0
	}

	flushed := 0
	consecutiveTransportFailures := 0
	for _, item := range items {
		if ctx.Err() != nil || fCtx.Err() != nil {
			break
		}
		// 每条远端写回前复检账号状态，确保中途开启只读锁或暂停立即停止
		latestAcc, aErr := store.GetAccount(accountID)
		if aErr != nil || latestAcc.Paused {
			break
		}
		if latestAcc.ReadOnlyMode {
			_ = store.ClearAccountPendingStatusWrites(accountID)
			break
		}

		unlockItem, locked := s.tryLockStatusWrite(item.MessageID, item.Field)
		if !locked {
			continue
		}

		curRev, exists := store.GetPendingStatusWriteRevision(item.MessageID, item.Field)
		if !exists || curRev != item.Revision {
			unlockItem()
			continue
		}

		summary, gErr := store.GetMessageSummary(item.MessageID)
		if gErr != nil {
			if errors.Is(gErr, sql.ErrNoRows) {
				_ = store.CompletePendingStatusWriteIfRevision(item.MessageID, item.Field, item.Revision)
			}
			unlockItem()
			continue
		}

		var writeErr error
		switch item.Field {
		case outboxFieldRead:
			isRead, dErr := decodeOutboxBool(item.PayloadJSON)
			if dErr != nil {
				_ = store.CompletePendingStatusWriteIfRevision(item.MessageID, item.Field, item.Revision)
				unlockItem()
				continue
			}
			_, writeErr = s.syncMessageReadRemote(fCtx, store, latestAcc, secret, summary, isRead)
			if writeErr == nil {
				_ = store.MarkLocalRead(item.MessageID, isRead)
			}
		case outboxFieldStar:
			starred, dErr := decodeOutboxBool(item.PayloadJSON)
			if dErr != nil {
				_ = store.CompletePendingStatusWriteIfRevision(item.MessageID, item.Field, item.Revision)
				unlockItem()
				continue
			}
			_, writeErr = s.syncMessageStarRemote(fCtx, store, latestAcc, secret, summary, starred)
			if writeErr == nil {
				_ = store.SetLocalStarred(item.MessageID, starred)
			}
		case outboxFieldCategories:
			payload, dErr := decodeOutboxCategories(item.PayloadJSON)
			if dErr != nil {
				_ = store.CompletePendingStatusWriteIfRevision(item.MessageID, item.Field, item.Revision)
				unlockItem()
				continue
			}
			_, writeErr = s.syncMessageCategoriesRemote(fCtx, store, latestAcc, secret, summary, payload.Removed, payload.Categories)
			if writeErr == nil {
				_, _ = store.UpdateMessageCategories(item.MessageID, payload.Categories)
			}
		default:
			_ = store.CompletePendingStatusWriteIfRevision(item.MessageID, item.Field, item.Revision)
			unlockItem()
			continue
		}

		if writeErr == nil {
			if err := store.CompletePendingStatusWriteIfRevision(item.MessageID, item.Field, item.Revision); err != nil {
				log.Printf("[outbox] 清理已完成任务失败 account=%s field=%s err=%q", accountID, item.Field, sanitizeOutboxError(err))
			} else {
				flushed++
			}
			consecutiveTransportFailures = 0
			unlockItem()
			continue
		}

		if errors.Is(writeErr, context.Canceled) && (ctx.Err() != nil || fCtx.Err() != nil) {
			unlockItem()
			break
		}

		if !isRetryableStatusWriteError(writeErr) {
			log.Printf("[outbox] 丢弃不可重试状态写回 account=%s field=%s err=%q", accountID, item.Field, sanitizeOutboxError(writeErr))
			_ = store.CompletePendingStatusWriteIfRevision(item.MessageID, item.Field, item.Revision)
			unlockItem()
			continue
		}

		nextRetryAt := s.outboxNow().Add(outboxBackoffDuration(item.Attempts + 1)).UnixMilli()
		cleanErr := sanitizeOutboxError(writeErr)
		dropped, _ := store.MarkPendingStatusWriteFailed(item.MessageID, item.Field, item.Revision, nextRetryAt, cleanErr)
		if dropped {
			log.Printf("[outbox] 状态写回达到最大重试次数后放弃 account=%s field=%s err=%q", accountID, item.Field, cleanErr)
		}
		unlockItem()
		consecutiveTransportFailures++
		if consecutiveTransportFailures >= 2 {
			// 连续网络/服务端失败说明通道当前不可用，提前结束本轮避免逐条空等超时
			break
		}
	}

	if flushed > 0 {
		s.RefreshDockBadge()
	}
	return flushed
}

func (s *MailService) flushDuePendingStatusWritesSafe(ctx context.Context) {
	if ctx == nil || ctx.Err() != nil {
		return
	}
	store, err := s.ensureStore()
	if err != nil {
		return
	}
	if !store.HasDuePendingStatusWrites(s.outboxNow().UnixMilli()) {
		return
	}
	accounts, err := store.ListAccounts()
	if err != nil || len(accounts) == 0 {
		return
	}
	for _, acc := range accounts {
		if ctx.Err() != nil {
			return
		}
		if acc.Paused {
			continue
		}
		if acc.ReadOnlyMode {
			_ = store.ClearAccountPendingStatusWrites(acc.ID)
			continue
		}
		s.flushPendingStatusWrites(ctx, acc.ID)
	}
}
