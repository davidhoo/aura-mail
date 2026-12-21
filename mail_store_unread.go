// 本文件承载 MailStore 的事务内未读数口径与原子状态迁移（已读、归档、移动、软删除）。

package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// countsTowardFolderUnread 统一判定某封邮件是否计入所属文件夹未读数口径。
func countsTowardFolderUnread(isRead, localArchived bool, source string) bool {
	return !isRead && !localArchived && source != "remote-search"
}

// adjustFolderUnreadDeltaTx 在事务内按增量更新文件夹未读数（下限钳制为 0），严禁吞 SQL 错误。
func adjustFolderUnreadDeltaTx(tx *sql.Tx, folderID string, delta int) error {
	folderID = strings.TrimSpace(folderID)
	if folderID == "" || delta == 0 {
		return nil
	}
	_, err := tx.Exec(`UPDATE folders SET unread_count = MAX(0, unread_count + ?) WHERE id = ?`, delta, folderID)
	return err
}

func (s *MailStore) beginStructuralWrite(accountID string) func() {
	s.mu.Lock()
	if s.structuralWrites == nil {
		s.structuralWrites = make(map[string]int)
	}
	s.structuralWrites[accountID]++
	s.mu.Unlock()
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.structuralWrites[accountID]--
		if s.structuralWrites[accountID] == 0 {
			delete(s.structuralWrites, accountID)
		}
	}
}

func invalidateFolderCountObservation(tx *sql.Tx, sourceID, targetID string) error {
	_, err := tx.Exec(`UPDATE folders SET counts_observed_ns=MAX(counts_observed_ns,?) WHERE id IN (?,?)`, time.Now().UnixNano(), sourceID, targetID)
	return err
}

// ReadCommitResult 描述单封邮件已读状态原子提交后的真实结果。
type ReadCommitResult struct {
	Found             bool
	Changed           bool
	UnreadChanged     bool
	IntentVer         int64
	ReadStateRevision int64
	AccountID         string
	FolderID          string
	Delta             int
	IsRead            bool
	LocalArchived     bool
	Source            string
	Summary           MessageSummary
}

// SetMessageReadAtomic 同一事务内更新本地读态、角标及可重试的读态意图。
func (s *MailStore) SetMessageReadAtomic(messageID string, isRead bool) (ReadCommitResult, error) {
	return s.commitReadIntent(messageID, "", isRead, false, 0)
}

func (s *MailStore) commitReadIntent(messageID, expectedFolder string, isRead, allowRemote bool, nowMS int64) (ReadCommitResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return ReadCommitResult{}, err
	}
	defer tx.Rollback()
	cur, err := readMessageSummary(tx, messageID)
	if errors.Is(err, sql.ErrNoRows) {
		return ReadCommitResult{}, nil
	}
	if err != nil {
		return ReadCommitResult{}, err
	}
	if expectedFolder != "" && cur.FolderID != expectedFolder {
		return ReadCommitResult{}, errors.New("邮件已移出此文件夹，未更改读态")
	}
	var version int64
	var readOnly, paused, remoteAbsent bool
	if err := tx.QueryRow(`SELECT m.read_intent_ver, a.read_only_mode, a.paused, m.count_remote_absent FROM messages m JOIN accounts a ON a.id=m.account_id WHERE m.id=?`, messageID).Scan(&version, &readOnly, &paused, &remoteAbsent); err != nil {
		return ReadCommitResult{}, err
	}
	version++
	remote := allowRemote && !readOnly && !paused
	if _, err := tx.Exec(`UPDATE messages SET is_read=?, read_intent_ver=?, read_local_only=? WHERE id=?`, isRead, version, !remote, messageID); err != nil {
		return ReadCommitResult{}, err
	}
	result := ReadCommitResult{Found: true, Changed: cur.IsRead != isRead, IntentVer: version, AccountID: cur.AccountID, FolderID: cur.FolderID, IsRead: isRead, LocalArchived: cur.LocalArchived, Source: cur.Source, Summary: cur}
	if result.Changed && !remoteAbsent && !cur.LocalArchived && cur.Source != "remote-search" {
		result.Delta = 1
		if isRead {
			result.Delta = -1
		}
		if err := adjustFolderUnreadDeltaTx(tx, cur.FolderID, result.Delta); err != nil {
			return ReadCommitResult{}, err
		}
		result.UnreadChanged = true
	}
	if remote {
		var old string
		err := tx.QueryRow(`SELECT payload_json FROM pending_status_writes WHERE message_id=? AND field='read'`, messageID).Scan(&old)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return ReadCommitResult{}, err
		}
		payload := outboxBoolPayload{Value: isRead, BaseKnown: true, BaseValue: cur.IsRead, IntentVersion: version}
		if prev, err := decodeOutboxBoolPayload(old); err == nil && prev.BaseKnown {
			payload.BaseValue = prev.BaseValue
		}
		encoded, err := json.Marshal(payload)
		if err != nil {
			return ReadCommitResult{}, err
		}
		if _, err := tx.Exec(`INSERT INTO pending_status_writes(message_id,account_id,field,payload_json,revision,next_retry_at,updated_at)
		VALUES(?,?,'read',?,?,?,?) ON CONFLICT(message_id,field) DO UPDATE SET payload_json=excluded.payload_json,
		revision=MAX(pending_status_writes.revision+1,excluded.revision), attempts=0,next_retry_at=excluded.next_retry_at,last_error='',updated_at=excluded.updated_at`, messageID, cur.AccountID, string(encoded), version, nowMS, nowMS); err != nil {
			return ReadCommitResult{}, err
		}
	} else if _, err := tx.Exec(`DELETE FROM pending_status_writes WHERE message_id=? AND field='read'`, messageID); err != nil {
		return ReadCommitResult{}, err
	}
	if err := tx.QueryRow(`SELECT read_state_revision FROM messages WHERE id=?`, messageID).Scan(&result.ReadStateRevision); err != nil {
		return ReadCommitResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return ReadCommitResult{}, err
	}
	return result, nil
}

// completeReadIntent 确认实际远端写入，同时将出队与读态版本校验放在同一个事务。
func (s *MailStore) completeReadIntent(messageID string, isRead bool, intentVersion, revision, ackNS int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var current int64
	if err := tx.QueryRow(`SELECT read_intent_ver FROM messages WHERE id=?`, messageID).Scan(&current); errors.Is(err, sql.ErrNoRows) {
		return nil
	} else if err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE messages SET read_ack_ns=MAX(read_ack_ns,?) WHERE id=?`, ackNS, messageID); err != nil {
		return err
	}
	if current == intentVersion {
		if _, err := tx.Exec(`DELETE FROM pending_status_writes WHERE message_id=? AND field='read' AND revision=? AND COALESCE(json_extract(payload_json,'$.intentVersion'),0)=?`, messageID, revision, intentVersion); err != nil {
			return err
		}
	} else {
		// 服务器刚确认的是旧操作。新任务继承实际远端状态，但其意图和版本不变。
		if _, err := tx.Exec(`UPDATE pending_status_writes SET payload_json=json_set(payload_json,'$.baseKnown',json('true'),'$.baseValue',json(?)) WHERE message_id=? AND field='read' AND COALESCE(json_extract(payload_json,'$.intentVersion'),0)=?`, map[bool]string{true: "true", false: "false"}[isRead], messageID, current); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *MailStore) pendingReadIntent(messageID string, version int64) (outboxBoolPayload, int64, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var raw string
	var revision int64
	err := s.db.QueryRow(`SELECT p.payload_json,p.revision FROM pending_status_writes p JOIN messages m ON m.id=p.message_id
	JOIN accounts a ON a.id=p.account_id WHERE p.message_id=? AND p.field='read' AND m.read_intent_ver=? AND a.paused=0 AND a.read_only_mode=0`, messageID, version).Scan(&raw, &revision)
	if errors.Is(err, sql.ErrNoRows) {
		return outboxBoolPayload{}, 0, false, nil
	}
	if err != nil {
		return outboxBoolPayload{}, 0, false, err
	}
	p, err := decodeOutboxBoolPayload(raw)
	return p, revision, err == nil && p.IntentVersion == version, err
}

// GetReadIntentVersion 返回某封邮件当前的单调读态意图版本号。
func (s *MailStore) GetReadIntentVersion(messageID string) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	var curVer int64
	_ = s.db.QueryRow(`SELECT read_intent_ver FROM messages WHERE id = ?`, messageID).Scan(&curVer)
	return curVer
}

// IsReadIntentCurrent 判断某封邮件的读态意图版本是否仍为当前最新意图。
func (s *MailStore) IsReadIntentCurrent(messageID string, intentVer int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	var curVer int64
	if err := s.db.QueryRow(`SELECT read_intent_ver FROM messages WHERE id = ?`, messageID).Scan(&curVer); err != nil {
		return false
	}
	return curVer == intentVer
}

// folderRemoteUnreadState 表示统计观测中候选邮件的实际归属和读态。缺键表示证据未知。
type folderRemoteUnreadState uint8

const (
	folderRemoteAbsent folderRemoteUnreadState = iota + 1
	folderRemoteRead
	folderRemoteUnread
)

type folderUnreadCandidate struct {
	localID  string
	remoteID string
	archived bool
	isRead   bool
	override bool
}

func readFolderUnreadCandidates(q mailReader, accountID, folderID string) ([]folderUnreadCandidate, error) {
	rows, err := q.Query(`
SELECT m.id, m.remote_id, m.local_archived, m.is_read, m.read_local_only, m.read_intent_ver, COALESCE(p.payload_json, '')
FROM messages m
LEFT JOIN pending_status_writes p ON p.message_id = m.id AND p.account_id = m.account_id AND p.field = ?
WHERE m.account_id = ? AND m.folder_id = ? AND m.source != 'remote-search'
  AND (m.local_archived != 0 OR m.read_local_only != 0 OR p.message_id IS NOT NULL)`, outboxFieldRead, accountID, folderID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var candidates []folderUnreadCandidate
	for rows.Next() {
		var c folderUnreadCandidate
		var localOnly bool
		var ver int64
		var raw string
		if err := rows.Scan(&c.localID, &c.remoteID, &c.archived, &c.isRead, &localOnly, &ver, &raw); err != nil {
			return nil, err
		}
		c.override = localOnly
		if !localOnly && raw != "" {
			p, err := decodeOutboxBoolPayload(raw)
			if err != nil {
				return nil, errors.New("无法核验待写回的读态意图")
			}
			if p.IntentVersion == ver {
				c.override, c.isRead = true, p.Value
			}
		}
		if !c.archived && !c.override {
			continue
		}
		candidates = append(candidates, c)
	}
	return candidates, rows.Err()
}

func (s *MailStore) listFolderUnreadCandidates(accountID, folderID string) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	candidates, err := readFolderUnreadCandidates(s.db, accountID, folderID)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(candidates))
	for _, c := range candidates {
		ids = append(ids, c.remoteID)
	}
	return ids, nil
}

// CommitFolderUnreadObservation 仅提交有完整同轮证据的统计。在事务内重新读取当前修正项；
// 若期间发生读态确认、目录变更、更新的统计已提交或候选缺失证据，则保留现有统计及本地增量。
func (s *MailStore) CommitFolderUnreadObservation(accountID, folderID, expectedRemoteID string, unread, total int, startedNS int64, states map[string]folderRemoteUnreadState) (committed, changed bool, err error) {
	if accountID == "" || folderID == "" || expectedRemoteID == "" || unread < 0 || total < unread || startedNS <= 0 {
		return false, false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.structuralWrites[accountID] != 0 {
		return false, false, nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return false, false, err
	}
	defer tx.Rollback()

	var currentUnread, currentTotal int
	var remoteID string
	var observedNS int64
	var newerAck bool
	err = tx.QueryRow(`
SELECT f.unread_count, f.total_count, f.remote_id, f.counts_observed_ns,
       EXISTS (SELECT 1 FROM messages m WHERE m.account_id = f.account_id AND m.read_ack_ns >= ?)
FROM folders f WHERE f.id = ? AND f.account_id = ?`, startedNS, folderID, accountID).
		Scan(&currentUnread, &currentTotal, &remoteID, &observedNS, &newerAck)
	if errors.Is(err, sql.ErrNoRows) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	if remoteID != expectedRemoteID || observedNS >= startedNS || newerAck {
		return false, false, nil
	}
	candidates, err := readFolderUnreadCandidates(tx, accountID, folderID)
	if err != nil {
		return false, false, err
	}
	finalUnread, knownUnread, knownRead := unread, 0, 0
	for _, c := range candidates {
		switch states[c.remoteID] {
		case folderRemoteAbsent:
			// 已移走的邮件既不在服务器基准中，也不应被本地意图加回来。
		case folderRemoteRead:
			knownRead++
			if !c.archived && !c.isRead {
				finalUnread++
			}
		case folderRemoteUnread:
			knownUnread++
			if c.archived || c.isRead {
				finalUnread--
			}
		default:
			return false, false, nil
		}
	}
	if knownUnread > unread || knownRead > total-unread {
		return false, false, nil
	}
	// 更新页外归档缓存的远端读态；否则取消归档会根据旧 IsRead 再加一封。
	for _, c := range candidates {
		state := states[c.remoteID]
		if _, err := tx.Exec(`UPDATE messages SET count_remote_absent = ? WHERE id = ?`, state == folderRemoteAbsent, c.localID); err != nil {
			return false, false, err
		}
		if !c.archived || c.override || state == folderRemoteAbsent || c.isRead == (state == folderRemoteRead) {
			continue
		}
		if _, err := tx.Exec(`UPDATE messages SET is_read = ? WHERE id = ?`, state == folderRemoteRead, c.localID); err != nil {
			return false, false, err
		}
	}
	if _, err := tx.Exec(`
	UPDATE folders SET unread_count = ?, server_unread_count = ?, total_count = ?, counts_source = 'authoritative', counts_observed_ns = ?
WHERE id = ? AND account_id = ?`, finalUnread, unread, total, startedNS, folderID, accountID); err != nil {
		return false, false, err
	}
	if err := tx.Commit(); err != nil {
		return false, false, err
	}
	return true, finalUnread != currentUnread || total != currentTotal, nil
}

// ArchiveCommitResult 描述单封邮件本地归档状态原子提交后的真实结果。
type ArchiveCommitResult struct {
	Found         bool
	Changed       bool
	UnreadChanged bool
	FolderID      string
	Delta         int
	LocalArchived bool
}

// SetLocalArchivedAtomic 在同一 SQLite 事务内读取真实行状态、更新 local_archived 并原子维护文件夹未读数。
func (s *MailStore) SetLocalArchivedAtomic(messageID string, archived bool) (ArchiveCommitResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return ArchiveCommitResult{}, err
	}
	defer tx.Rollback()

	cur, err := readMessageSummary(tx, messageID)
	if errors.Is(err, sql.ErrNoRows) {
		return ArchiveCommitResult{Found: false}, nil
	}
	if err != nil {
		return ArchiveCommitResult{}, err
	}
	res := ArchiveCommitResult{
		Found:         true,
		FolderID:      cur.FolderID,
		LocalArchived: archived,
	}
	if cur.LocalArchived == archived {
		return res, tx.Commit()
	}
	if _, err := tx.Exec(`UPDATE messages SET local_archived = ? WHERE id = ?`, boolToInt(archived), messageID); err != nil {
		return ArchiveCommitResult{}, err
	}
	res.Changed = true
	var remoteAbsent bool
	if err := tx.QueryRow(`SELECT count_remote_absent FROM messages WHERE id=?`, messageID).Scan(&remoteAbsent); err != nil {
		return ArchiveCommitResult{}, err
	}
	if !remoteAbsent && !cur.IsRead && cur.Source != "remote-search" {
		if archived {
			res.Delta = -1
		} else {
			res.Delta = 1
		}
		if err := adjustFolderUnreadDeltaTx(tx, cur.FolderID, res.Delta); err != nil {
			return ArchiveCommitResult{}, err
		}
		res.UnreadChanged = true
	}
	if err := tx.Commit(); err != nil {
		return ArchiveCommitResult{}, err
	}
	return res, nil
}

// DeleteCommitResult 描述软删除本地提交后的真实结果。
type DeleteCommitResult struct {
	Found         bool
	SourceChanged bool
	TargetChanged bool
	SourceFolder  string
	TargetFolder  string
	UnreadChanged bool
}

// messageRemoteAbsentTx 读取本轮操作前该邮件是否已被源夹统计排除。
func messageRemoteAbsentTx(tx *sql.Tx, messageID string) (bool, error) {
	var absent bool
	err := tx.QueryRow(`SELECT count_remote_absent FROM messages WHERE id=?`, messageID).Scan(&absent)
	return absent, err
}

// DeleteMessageLocalAtomic 在同一事务内删除本地索引并按真实行状态原子扣减源文件夹与更新目标废纸篓未读数。
func (s *MailStore) DeleteMessageLocalAtomic(messageID, deletedFolderID string, addToDeleted bool) (DeleteCommitResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return DeleteCommitResult{}, err
	}
	defer tx.Rollback()

	cur, err := readMessageSummary(tx, messageID)
	if errors.Is(err, sql.ErrNoRows) {
		return DeleteCommitResult{Found: false}, nil
	}
	if err != nil {
		return DeleteCommitResult{}, err
	}
	remoteAbsent, err := messageRemoteAbsentTx(tx, messageID)
	if err != nil {
		return DeleteCommitResult{}, err
	}
	if err := invalidateFolderCountObservation(tx, cur.FolderID, deletedFolderID); err != nil {
		return DeleteCommitResult{}, err
	}
	if _, err := tx.Exec(`DELETE FROM messages_fts WHERE message_id = ?`, messageID); err != nil {
		return DeleteCommitResult{}, err
	}
	if _, err := tx.Exec(`DELETE FROM messages WHERE id = ?`, messageID); err != nil {
		return DeleteCommitResult{}, err
	}
	res := DeleteCommitResult{
		Found:        true,
		SourceFolder: cur.FolderID,
		TargetFolder: strings.TrimSpace(deletedFolderID),
	}
	if !remoteAbsent && countsTowardFolderUnread(cur.IsRead, cur.LocalArchived, cur.Source) {
		if err := adjustFolderUnreadDeltaTx(tx, cur.FolderID, -1); err != nil {
			return DeleteCommitResult{}, err
		}
		res.SourceChanged = true
		res.UnreadChanged = true
	}
	if addToDeleted && res.TargetFolder != "" && res.TargetFolder != cur.FolderID && !cur.IsRead && cur.Source != "remote-search" {
		if err := adjustFolderUnreadDeltaTx(tx, res.TargetFolder, 1); err != nil {
			return DeleteCommitResult{}, err
		}
		res.TargetChanged = true
		res.UnreadChanged = true
	}
	if err := tx.Commit(); err != nil {
		return DeleteCommitResult{}, err
	}
	return res, nil
}

// MoveCommitResult 描述单封邮件本地移动与未读增量原子提交结果。
type MoveCommitResult struct {
	Moved         bool
	PendingRebind bool // IMAP 拿不到新 UID 时仅移除源缓存，待目标夹下次同步补齐
	UnreadChanged bool
	SourceFolder  string
	TargetFolder  string
	SourceDelta   int
	TargetDelta   int
}

// MoveMessageLocalDualAtomic 在同一事务内按真实行状态完成移动（重置 local_archived=0）与两侧未读数维护。
// 若触发 UNIQUE(account_id, remote_id) 或其他 SQL 错误，整体回滚且不修改任何计数。
func (s *MailStore) MoveMessageLocalDualAtomic(messageID, targetFolderID, newRemoteID string, viaEAS bool, expected ...MessageSummary) (MoveCommitResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	newRemoteID = strings.TrimSpace(newRemoteID)
	tx, err := s.db.Begin()
	if err != nil {
		return MoveCommitResult{}, err
	}
	defer tx.Rollback()

	m, err := readMessageSummary(tx, messageID)
	if err != nil {
		return MoveCommitResult{}, err
	}
	if len(expected) > 0 && (m.FolderID != expected[0].FolderID || m.RemoteID != expected[0].RemoteID) {
		return MoveCommitResult{}, errors.New("源邮件身份已变化，请同步核对")
	}
	sourceFolder := m.FolderID
	if sourceFolder == targetFolderID {
		return MoveCommitResult{Moved: false, SourceFolder: sourceFolder, TargetFolder: targetFolderID}, tx.Commit()
	}
	var owner string
	if err := tx.QueryRow(`SELECT account_id FROM folders WHERE id = ?`, targetFolderID).Scan(&owner); err != nil {
		return MoveCommitResult{}, err
	}
	if owner != m.AccountID {
		return MoveCommitResult{}, errors.New("不能跨账号移动邮件")
	}

	remoteAbsent, err := messageRemoteAbsentTx(tx, messageID)
	if err != nil {
		return MoveCommitResult{}, err
	}
	if err := invalidateFolderCountObservation(tx, sourceFolder, targetFolderID); err != nil {
		return MoveCommitResult{}, err
	}
	origIsRead := m.IsRead
	origArchived := m.LocalArchived
	origSource := m.Source
	updatedRemote := m.RemoteID
	updatedEAS := ""

	// 往返移动会使在途探测失效，仅删除涉及指纹
	for _, fld := range []string{sourceFolder, targetFolderID} {
		probe := m
		probe.FolderID = fld
		if _, err := tx.Exec(`DELETE FROM eas_pending_mappings WHERE account_id=? AND folder_id=? AND fp_key=?`,
			m.AccountID, fld, easPendingFingerprintKey(probe)); err != nil {
			return MoveCommitResult{}, err
		}
	}
	if strings.HasPrefix(updatedRemote, "eas:") || (!strings.HasPrefix(updatedRemote, "imap:") && easMessageRemoteID(MessageSummary{RemoteID: updatedRemote}) != "") {
		probe := m
		probe.FolderID = targetFolderID
		updatedRemote = easPendingFingerprintKey(probe) + "#" + messageLocalID(m.AccountID, m.ID)
	}
	if viaEAS {
		updatedEAS = newRemoteID
		if newRemoteID != "" {
			var conflict bool
			if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM messages WHERE account_id=? AND folder_id=? AND eas_remote_id=? AND id!=?)`, m.AccountID, targetFolderID, newRemoteID, messageID).Scan(&conflict); err != nil {
				return MoveCommitResult{}, err
			}
			if conflict {
				return MoveCommitResult{}, errors.New("目标目录已存在相同 EAS 身份，请同步核对")
			}
		}
	} else if newRemoteID != "" {
		updatedRemote = newRemoteID
	}

	if _, err := tx.Exec(`UPDATE messages SET folder_id=?, remote_id=?, eas_remote_id=?, local_archived=0, count_remote_absent=0 WHERE id=?`,
		targetFolderID, updatedRemote, updatedEAS, messageID); err != nil {
		return MoveCommitResult{}, err
	}

	res := MoveCommitResult{
		Moved:        true,
		SourceFolder: sourceFolder,
		TargetFolder: targetFolderID,
	}
	if !origIsRead && origSource != "remote-search" {
		// 源夹仅扣仍计入统计的未归档邮件；目标夹按迁入后未归档的状态计数。
		if !origArchived && !remoteAbsent {
			if err := adjustFolderUnreadDeltaTx(tx, sourceFolder, -1); err != nil {
				return MoveCommitResult{}, err
			}
			res.SourceDelta = -1
			res.UnreadChanged = true
		}
		if err := adjustFolderUnreadDeltaTx(tx, targetFolderID, 1); err != nil {
			return MoveCommitResult{}, err
		}
		res.TargetDelta = 1
		res.UnreadChanged = true
	}
	if err := tx.Commit(); err != nil {
		return MoveCommitResult{}, err
	}
	return res, nil
}

// MoveAndRebindMessageLocalAtomic 在同一事务内处理 IMAP 移动重绑（含并发重复行合并与拿不到新 UID 待重绑）。
// - newRemoteID != ""：保留 local_archived，若并发同步已插入同 remote_id 的重复行则先按其真实状态扣减避免重复 +1；
// - newRemoteID == ""：仅移除本地源行并按已移出服务器更新未读口径（目标夹下次同步补齐后无归档标记）。
func (s *MailStore) MoveAndRebindMessageLocalAtomic(accountID, messageID, targetFolderID, newRemoteID string) (MoveCommitResult, error) {
	newRemoteID = strings.TrimSpace(newRemoteID)
	if accountID == "" || messageID == "" || targetFolderID == "" {
		return MoveCommitResult{}, errors.New("IMAP 移动参数不完整")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return MoveCommitResult{}, err
	}
	defer tx.Rollback()

	src, err := readMessageSummary(tx, messageID)
	if err != nil {
		return MoveCommitResult{}, err
	}
	if src.AccountID != accountID {
		return MoveCommitResult{}, errors.New("不能跨账号移动邮件")
	}
	if src.FolderID == targetFolderID {
		return MoveCommitResult{Moved: false, SourceFolder: src.FolderID, TargetFolder: targetFolderID}, tx.Commit()
	}
	var owner, targetCountsSource string
	if err := tx.QueryRow(`SELECT account_id, counts_source FROM folders WHERE id = ?`, targetFolderID).Scan(&owner, &targetCountsSource); err != nil {
		return MoveCommitResult{}, err
	}
	if owner != accountID {
		return MoveCommitResult{}, errors.New("不能跨账号移动邮件")
	}

	remoteAbsent, err := messageRemoteAbsentTx(tx, messageID)
	if err != nil {
		return MoveCommitResult{}, err
	}
	if err := invalidateFolderCountObservation(tx, src.FolderID, targetFolderID); err != nil {
		return MoveCommitResult{}, err
	}
	res := MoveCommitResult{
		Moved:        true,
		SourceFolder: src.FolderID,
		TargetFolder: targetFolderID,
	}

	if newRemoteID == "" {
		// 拿不到目标 UID：移出源缓存，待目标夹下次同步补回（目标夹将不带 local_archived 标记）
		if _, err := tx.Exec(`DELETE FROM messages_fts WHERE message_id = ?`, messageID); err != nil {
			return MoveCommitResult{}, err
		}
		if _, err := tx.Exec(`DELETE FROM messages WHERE id = ?`, messageID); err != nil {
			return MoveCommitResult{}, err
		}
		res.PendingRebind = true
		if !remoteAbsent && countsTowardFolderUnread(src.IsRead, src.LocalArchived, src.Source) {
			if err := adjustFolderUnreadDeltaTx(tx, src.FolderID, -1); err != nil {
				return MoveCommitResult{}, err
			}
			res.SourceDelta = -1
			res.UnreadChanged = true
		}
		if err := tx.Commit(); err != nil {
			return MoveCommitResult{}, err
		}
		return res, nil
	}

	// 检查并发同步是否已插入相同 (account_id, remote_id) 的副本，避免合并删除时重复 +1
	var dupID, dupFolderID, dupSource string
	var dupIsRead, dupArchived int
	dupErr := tx.QueryRow(`
SELECT id, folder_id, is_read, local_archived, source
FROM messages
WHERE account_id = ? AND remote_id = ? AND id != ?`, accountID, newRemoteID, messageID).
		Scan(&dupID, &dupFolderID, &dupIsRead, &dupArchived, &dupSource)
	if dupErr != nil && !errors.Is(dupErr, sql.ErrNoRows) {
		return MoveCommitResult{}, dupErr
	}
	dupTargetDelta := 0
	if dupErr == nil && dupID != "" {
		if _, err := tx.Exec(`DELETE FROM messages_fts WHERE message_id = ?`, dupID); err != nil {
			return MoveCommitResult{}, err
		}
		if _, err := tx.Exec(`DELETE FROM messages WHERE id = ?`, dupID); err != nil {
			return MoveCommitResult{}, err
		}
		if countsTowardFolderUnread(dupIsRead != 0, dupArchived != 0, dupSource) {
			if dupFolderID == targetFolderID {
				dupTargetDelta -= 1
			} else if err := adjustFolderUnreadDeltaTx(tx, dupFolderID, -1); err != nil {
				return MoveCommitResult{}, err
			} else {
				res.UnreadChanged = true
			}
		}
	}

	updRes, err := tx.Exec(`UPDATE messages SET folder_id = ?, remote_id = ?, count_remote_absent=0 WHERE id = ? AND folder_id = ?`,
		targetFolderID, newRemoteID, messageID, src.FolderID)
	if err != nil {
		return MoveCommitResult{}, err
	}
	if affected, aErr := updRes.RowsAffected(); aErr != nil {
		return MoveCommitResult{}, aErr
	} else if affected == 0 {
		return MoveCommitResult{Moved: false, SourceFolder: src.FolderID, TargetFolder: targetFolderID}, tx.Commit()
	}

	// 重绑保留归档状态；源夹与目标夹分别判断，不能因源夹已排除而漏计迁入。
	if countsTowardFolderUnread(src.IsRead, src.LocalArchived, src.Source) {
		if !remoteAbsent {
			if err := adjustFolderUnreadDeltaTx(tx, src.FolderID, -1); err != nil {
				return MoveCommitResult{}, err
			}
			res.SourceDelta = -1
			res.UnreadChanged = true
		}
		dupTargetDelta += 1
	}
	if dupTargetDelta != 0 && targetCountsSource != "authoritative" {
		if err := adjustFolderUnreadDeltaTx(tx, targetFolderID, dupTargetDelta); err != nil {
			return MoveCommitResult{}, err
		}
		res.TargetDelta = dupTargetDelta
		res.UnreadChanged = true
	}
	if err := tx.Commit(); err != nil {
		return MoveCommitResult{}, err
	}
	return res, nil
}
