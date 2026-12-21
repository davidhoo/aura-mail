// 本文件承载 MailStore 的 L1 滑动窗口元数据、EAS 映射代次与待核表管理。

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
	"strconv"
	"strings"
	"time"
)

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

func stampReadObservation(messages []MessageSummary, startedNS int64) {
	for i := range messages {
		messages[i].readSampleNS = startedNS
	}
}

// 远端搜索是索引提示，不是对已有邮件读态的权威观测。
func mergeObservedReadTx(tx *sql.Tx, id string, incoming MessageSummary) (bool, error) {
	if id == "" {
		return incoming.IsRead, nil
	}
	var current, localOnly bool
	var version, ack int64
	var pending string
	err := tx.QueryRow(`SELECT m.is_read,m.read_local_only,m.read_intent_ver,m.read_ack_ns,COALESCE(p.payload_json,'')
	FROM messages m LEFT JOIN pending_status_writes p ON p.message_id=m.id AND p.field='read' WHERE m.id=?`, id).Scan(&current, &localOnly, &version, &ack, &pending)
	if errors.Is(err, sql.ErrNoRows) {
		return incoming.IsRead, nil
	}
	if err != nil {
		return false, err
	}
	if localOnly || incoming.Source == "remote-search" || (incoming.readSampleNS > 0 && ack >= incoming.readSampleNS) {
		return current, nil
	}
	if p, err := decodeOutboxBoolPayload(pending); err == nil && p.IntentVersion == version {
		return p.Value, nil
	}
	return incoming.IsRead, nil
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
	count_remote_absent = CASE WHEN excluded.source = 'remote-search' THEN messages.count_remote_absent ELSE 0 END,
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
		read, err := mergeObservedReadTx(tx, targetID, m)
		if err != nil {
			return err
		}
		if _, err := stmt.Exec(
			m.ID, m.AccountID, m.FolderID, m.RemoteID, m.EASRemoteID, m.ConversationID, convGUID, storedMID, normMID,
			m.Subject, m.SenderName, m.SenderEmail, string(toJSON), string(ccJSON), m.ReceivedAt,
			m.BodyPreview, boolToInt(read), boolToInt(m.HasAttachments),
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
				read, readErr := mergeObservedReadTx(tx, existingID, m)
				if readErr != nil {
					return inserted, nil, readErr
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
WHERE id = ?`, easID, convGUID, normalizedMID, storedMID, normalizedMID, normalizedMID, string(rawMergedTo), string(rawMergedCc), m.BodyPreview, m.BodyPreview, boolToInt(read), boolToInt(m.LocalStarred),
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
			read, readErr := mergeObservedReadTx(tx, targetID, m)
			if readErr != nil {
				return inserted, nil, readErr
			}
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
	count_remote_absent = CASE WHEN excluded.source = 'remote-search' THEN messages.count_remote_absent ELSE 0 END,
	local_starred = CASE WHEN excluded.local_starred = 1 THEN 1 ELSE messages.local_starred END,
	flag_status = CASE WHEN excluded.flag_status != '' THEN excluded.flag_status ELSE messages.flag_status END,
	importance = CASE WHEN excluded.importance != 'normal' THEN excluded.importance ELSE messages.importance END,
	last_verb = CASE WHEN excluded.last_verb != '' THEN excluded.last_verb ELSE messages.last_verb END,
	categories_json = CASE WHEN excluded.categories_json != '[]' THEN excluded.categories_json ELSE messages.categories_json END,
	meeting_json = CASE WHEN excluded.meeting_json != '' THEN excluded.meeting_json ELSE messages.meeting_json END,
	source = CASE WHEN messages.source = 'local' OR excluded.source = 'local' THEN 'local' ELSE excluded.source END
`, newID, m.AccountID, m.FolderID, newRemote, easID, m.ConversationID, convGUID, storedMID, normalizedMID,
				m.Subject, m.SenderName, m.SenderEmail, string(rawMergedTo), string(rawMergedCc), m.ReceivedAt,
				m.BodyPreview, boolToInt(read), boolToInt(m.HasAttachments),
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
				read, readErr := mergeObservedReadTx(tx, existingID, m)
				if readErr != nil {
					return inserted, nil, readErr
				}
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
					m.BodyPreview, m.BodyPreview, boolToInt(read), boolToInt(m.HasAttachments),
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
	m.local_snoozed_until, m.body_cached, (m.eas_remote_id != '') AS has_eas_identity, m.read_state_revision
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
	local_snoozed_until, body_cached, (eas_remote_id != '') AS has_eas_identity, read_state_revision, source
FROM messages WHERE id = ?`, messageID)
	var m MessageSummary
	var toJSON, ccJSON, catsJSON, meetingJSON, source string
	var isRead, hasAtt, starred, archived, bodyCached, hasEASIdentity int
	if err := row.Scan(
		&m.ID, &m.AccountID, &m.FolderID, &m.RemoteID, &m.EASRemoteID, &m.ConversationID, &m.ConversationGUID, &m.InternetMessageID,
		&m.Subject, &m.SenderName, &m.SenderEmail, &toJSON, &ccJSON, &m.ReceivedAt,
		&m.BodyPreview, &isRead, &hasAtt, &starred, &m.FlagStatus, &m.Importance, &m.LastVerb, &catsJSON, &meetingJSON, &archived, &m.LocalSnoozedUntil, &bodyCached, &hasEASIdentity, &m.ReadStateRevision, &source,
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
	if strings.TrimSpace(source) == "" {
		source = "local"
	}
	m.Source = source
	return m, nil
}
