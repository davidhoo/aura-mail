// 本文件承载 MailStore 的本地轻量状态、L2 正文 LRU 缓存、L3 附件元信息、本地搜索与本地草稿。

package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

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
	m.local_snoozed_until, m.body_cached, (m.eas_remote_id != '') AS has_eas_identity, m.read_state_revision, m.source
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

	return s.scanSearchRows(rows)
}

// SearchLocalForMCP 是专供 Local MCP Server 使用的受控本地检索：
// 1. 排除 b.bcc_json，消除密送人关键词枚举侧信道；
// 2. 在 SQL 层强制限定 a.mcp_accessible = 1，防止未授权账号邮件挤压候选导致饥饿；
// 3. 无论是否指定 accountID，统一包含本地已缓存的暂停账号（与 list_accounts / get_today_briefing 口径一致）。
func (s *MailStore) SearchLocalForMCP(accountID, query string, limit int) ([]MessageSummary, error) {
	q := strings.TrimSpace(query)
	if q == "" {
		return []MessageSummary{}, nil
	}
	if limit <= 0 {
		limit = 60
	}
	if limit > 200 {
		limit = 200
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	cols := []string{
		"m.subject",
		"m.sender_name",
		"m.sender_email",
		"m.to_json",
		"m.cc_json",
		"m.body_preview",
		"COALESCE(b.body_text, '')",
	}
	var parts []string
	var matchArgs []any
	if emailLikeSearchQuery(q) {
		escaped := escapeLikePattern(q)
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
				matchArgs = append(matchArgs, pattern)
			}
		}
	} else {
		like := "%" + q + "%"
		for _, col := range cols {
			parts = append(parts, col+" LIKE ?")
			matchArgs = append(matchArgs, like)
		}
	}
	predicate := strings.Join(parts, " OR ")

	const searchColumns = `
SELECT DISTINCT m.id, m.account_id, m.folder_id, m.remote_id, m.eas_remote_id, m.conversation_id, m.conversation_guid, m.internet_message_id,
	m.subject, m.sender_name, m.sender_email, m.to_json, m.cc_json, m.received_at,
	m.body_preview, m.is_read, m.has_attachments, m.local_starred, m.flag_status, m.importance, m.last_verb, m.categories_json, m.meeting_json, m.local_archived,
	m.local_snoozed_until, m.body_cached, (m.eas_remote_id != '') AS has_eas_identity, m.read_state_revision, m.source
FROM messages m
JOIN accounts a ON a.id = m.account_id
LEFT JOIN message_bodies b ON b.message_id = m.id
WHERE a.mcp_accessible = 1`

	var (
		rows *sql.Rows
		err  error
	)
	accID := strings.TrimSpace(accountID)
	if accID != "" && accID != "all" {
		args := make([]any, 0, 2+len(matchArgs))
		args = append(args, accID)
		args = append(args, matchArgs...)
		args = append(args, limit)
		rows, err = s.db.Query(searchColumns+`
	AND m.account_id = ?
	AND (`+predicate+`)
ORDER BY m.received_at DESC
LIMIT ?`, args...)
	} else {
		args := make([]any, 0, 1+len(matchArgs))
		args = append(args, matchArgs...)
		args = append(args, limit)
		rows, err = s.db.Query(searchColumns+`
	AND (`+predicate+`)
ORDER BY m.received_at DESC
LIMIT ?`, args...)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return s.scanSearchRows(rows)
}

func (s *MailStore) scanSearchRows(rows *sql.Rows) ([]MessageSummary, error) {
	result := make([]MessageSummary, 0)
	for rows.Next() {
		var m MessageSummary
		var toJSON, ccJSON, catsJSON, meetingJSON, source string
		var isRead, hasAtt, starred, archived, bodyCached, hasEASIdentity int
		if err := rows.Scan(
			&m.ID, &m.AccountID, &m.FolderID, &m.RemoteID, &m.EASRemoteID, &m.ConversationID, &m.ConversationGUID, &m.InternetMessageID,
			&m.Subject, &m.SenderName, &m.SenderEmail, &toJSON, &ccJSON, &m.ReceivedAt,
			&m.BodyPreview, &isRead, &hasAtt, &starred, &m.FlagStatus, &m.Importance, &m.LastVerb, &catsJSON, &meetingJSON, &archived, &m.LocalSnoozedUntil, &bodyCached, &hasEASIdentity, &m.ReadStateRevision, &source,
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
		m.HasEASIdentity = hasEASIdentity != 0
		if strings.TrimSpace(source) == "" {
			source = "local"
		}
		m.Source = source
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
SELECT id, account_id, reply_to_message_id, to_addr, cc_addr, bcc_addr, subject, body, remote_id, synced_to_server, source, source_agent, updated_at, attachments_json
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
		if err := rows.Scan(&d.ID, &d.AccountID, &d.ReplyToMessageID, &d.To, &d.Cc, &d.Bcc, &d.Subject, &d.Body, &d.RemoteID, &synced, &d.Source, &d.SourceAgent, &d.UpdatedAt, &attachmentsRaw); err != nil {
			return nil, err
		}
		d.SyncedToServer = synced != 0
		if strings.TrimSpace(d.Source) == "" {
			d.Source = "user"
		}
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
SELECT id, account_id, reply_to_message_id, to_addr, cc_addr, bcc_addr, subject, body, remote_id, synced_to_server, source, source_agent, updated_at, attachments_json
FROM local_drafts WHERE id = ?`, draftID).Scan(
		&d.ID, &d.AccountID, &d.ReplyToMessageID, &d.To, &d.Cc, &d.Bcc, &d.Subject, &d.Body, &d.RemoteID, &synced, &d.Source, &d.SourceAgent, &d.UpdatedAt, &attachmentsRaw,
	)
	if err != nil {
		return LocalDraft{}, err
	}
	d.SyncedToServer = synced != 0
	if strings.TrimSpace(d.Source) == "" {
		d.Source = "user"
	}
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
	d.Source = strings.TrimSpace(d.Source)
	d.SourceAgent = strings.TrimSpace(d.SourceAgent)
	insertSource := d.Source
	if insertSource == "" {
		insertSource = "user"
	}
	d.UpdatedAt = time.Now().UnixMilli()
	attachmentsRaw := "[]"
	if len(d.Attachments) > 0 {
		if raw, mErr := json.Marshal(d.Attachments); mErr == nil {
			attachmentsRaw = string(raw)
		}
	}
	// 当本次保存未携带附件引用或来源信息时，保留已有记录对应字段，避免自动保存静默覆盖。
	_, err := s.db.Exec(`
INSERT INTO local_drafts (id, account_id, reply_to_message_id, to_addr, cc_addr, bcc_addr, subject, body, remote_id, synced_to_server, source, source_agent, updated_at, attachments_json)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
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
	source = CASE WHEN ? != '' THEN ? ELSE local_drafts.source END,
	source_agent = CASE WHEN ? != '' THEN ? ELSE local_drafts.source_agent END,
	updated_at = excluded.updated_at,
	attachments_json = CASE WHEN excluded.attachments_json != '[]' THEN excluded.attachments_json ELSE local_drafts.attachments_json END
`, d.ID, d.AccountID, d.ReplyToMessageID, d.To, d.Cc, d.Bcc, d.Subject, d.Body, d.RemoteID, boolToInt(d.SyncedToServer), insertSource, d.SourceAgent, d.UpdatedAt, attachmentsRaw, d.Source, d.Source, d.Source, d.SourceAgent)
	if err == nil && d.Source == "" {
		var savedSource, savedAgent string
		if qErr := s.db.QueryRow(`SELECT source, source_agent FROM local_drafts WHERE id = ?`, d.ID).Scan(&savedSource, &savedAgent); qErr == nil {
			d.Source = savedSource
			d.SourceAgent = savedAgent
		} else {
			d.Source = insertSource
		}
	}
	return d, err
}

func (s *MailStore) DeleteLocalDraft(draftID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`DELETE FROM local_drafts WHERE id = ?`, draftID)
	return err
}
