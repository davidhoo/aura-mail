// 本文件承载 MailStore 的结果扫描、收件人补全辅助、同事头像名片缓存及双层 AI 元数据持久化。

package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// ---- 辅助扫描函数 ----

type rowScanner interface {
	Scan(dest ...any) error
}

func scanAccount(r rowScanner) (Account, error) {
	var acc Account
	var provider string
	var readOnly, paused, mcpAccessible int
	if err := r.Scan(
		&acc.ID, &acc.Label, &acc.Email, &acc.DisplayName, &acc.Signature, &provider,
		&acc.Endpoint, &acc.EASFallbackEndpoint, &acc.SMTPEndpoint, &acc.TenantID, &acc.ClientID, &acc.AuthMode, &acc.Username,
		&acc.ColorDot, &acc.SyncWindowDays, &acc.MaxBodyCacheMB,
		&readOnly, &paused, &mcpAccessible, &acc.SyncStatus, &acc.LastSyncAt, &acc.LastSyncError, &acc.CreatedAt,
	); err != nil {
		return Account{}, err
	}
	acc.Provider = MailProviderType(provider)
	acc.ReadOnlyMode = readOnly != 0
	acc.Paused = paused != 0
	acc.MCPAccessible = mcpAccessible != 0
	return acc, nil
}

func scanMessageSummary(r rowScanner) (MessageSummary, error) {
	var m MessageSummary
	var toJSON, ccJSON, catsJSON, meetingJSON string
	var isRead, hasAtt, starred, archived, bodyCached, hasEASIdentity int
	if err := r.Scan(
		&m.ID, &m.AccountID, &m.FolderID, &m.RemoteID, &m.EASRemoteID, &m.ConversationID, &m.ConversationGUID, &m.InternetMessageID,
		&m.Subject, &m.SenderName, &m.SenderEmail, &toJSON, &ccJSON, &m.ReceivedAt,
		&m.BodyPreview, &isRead, &hasAtt, &starred, &m.FlagStatus, &m.Importance, &m.LastVerb, &catsJSON, &meetingJSON, &archived, &m.LocalSnoozedUntil, &bodyCached, &hasEASIdentity, &m.ReadStateRevision,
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

// storedAIConfigRecord 是持久化到 app_meta.ai_config_json 的内部包装结构体，
// 额外记录用户是否显式保存过决策模型配置（使用 *bool 区分旧版缺失字段与新版显式 false，不暴露给前端契约）。
type storedAIConfigRecord struct {
	AIConfig
	DecisionExplicit *bool `json:"decisionExplicit,omitempty"`
}

func inferDecisionExplicit(cfg AIConfig) bool {
	if strings.TrimSpace(cfg.DecisionProvider) != "" {
		return true
	}
	if ep := strings.TrimSpace(cfg.DecisionEndpoint); ep != "" && ep != defaultAIDecisionEndpoint {
		return true
	}
	if model := strings.TrimSpace(cfg.DecisionModel); model != "" && model != defaultAIDecisionModel {
		return true
	}
	return false
}

// GetAIConfigWithMeta 读取持久化 AI 配置，并返回是否存在显式保存记录以及决策配置是否由用户显式保存。
func (s *MailStore) GetAIConfigWithMeta() (AIConfig, bool, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec := storedAIConfigRecord{AIConfig: defaultAIConfig()}
	hasSaved := false
	decisionExplicit := false
	var raw string
	if err := s.db.QueryRow(`SELECT value FROM app_meta WHERE key = 'ai_config_json'`).Scan(&raw); err == nil && strings.TrimSpace(raw) != "" {
		_ = json.Unmarshal([]byte(raw), &rec)
		hasSaved = true
		if rec.DecisionExplicit != nil {
			decisionExplicit = *rec.DecisionExplicit
		} else {
			// 兼容历史记录：若旧版无 decisionExplicit 字段且已开启 AI 并关闭内网隔离，保守视为显式保留原默认本机地址，
			// 防止升级后因本机恰有 TYPESAFE_API_KEY 静默切换至公网服务
			decisionExplicit = inferDecisionExplicit(rec.AIConfig) || (rec.Enabled && !rec.IntranetOnly)
		}
	}
	return normalizeAIConfig(rec.AIConfig), hasSaved, decisionExplicit
}

func (s *MailStore) GetAIConfig() AIConfig {
	cfg, _, _ := s.GetAIConfigWithMeta()
	return cfg
}

// SaveAIConfigWithMeta 将配置与决策显式保存标记一并落盘，并清零全部只读派生字段。
func (s *MailStore) SaveAIConfigWithMeta(cfg AIConfig, decisionExplicit bool) (AIConfig, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	clean := normalizeAIConfig(cfg)
	clean.DecisionHasKey = false
	clean.LLMHasKey = false
	clean.DecisionConfigSource = ""
	clean.DecisionKeySource = ""
	clean.DecisionEnvVar = ""
	clean.DecisionEnvWarning = ""
	clean.DecisionPresets = nil
	explicit := decisionExplicit
	rec := storedAIConfigRecord{
		AIConfig:         clean,
		DecisionExplicit: &explicit,
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		return AIConfig{}, err
	}
	if _, err := s.db.Exec(`INSERT OR REPLACE INTO app_meta(key, value) VALUES('ai_config_json', ?)`, string(raw)); err != nil {
		return AIConfig{}, err
	}
	return clean, nil
}

func (s *MailStore) SaveAIConfig(cfg AIConfig) (AIConfig, error) {
	return s.SaveAIConfigWithMeta(cfg, inferDecisionExplicit(cfg))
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
