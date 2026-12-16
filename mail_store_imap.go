package main

import (
	"encoding/json"
	"strings"
)

// imapLocalRef 是本地已缓存的一封 IMAP 邮件的对账信息。
type imapLocalRef struct {
	ID                string
	RemoteID          string
	InternetMessageID string
	Source            string
	IsRead            bool
	Starred           bool
	Categories        []string
}

// ListIMAPFolderRefs 列出邮件夹内全部本地邮件的对账信息（含服务器搜索带回的零散历史邮件）。
func (s *MailStore) ListIMAPFolderRefs(folderID string) ([]imapLocalRef, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(`SELECT id, remote_id, internet_message_id, source, is_read, local_starred, categories_json FROM messages WHERE folder_id = ?`, folderID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []imapLocalRef
	for rows.Next() {
		var ref imapLocalRef
		var isRead, starred int
		var catsJSON string
		if err := rows.Scan(&ref.ID, &ref.RemoteID, &ref.InternetMessageID, &ref.Source, &isRead, &starred, &catsJSON); err != nil {
			return nil, err
		}
		ref.IsRead = isRead != 0
		ref.Starred = starred != 0
		_ = json.Unmarshal([]byte(catsJSON), &ref.Categories)
		out = append(out, ref)
	}
	return out, rows.Err()
}

// RebindMessageRemoteID 把一封本地邮件改绑到新的远端 ID（IMAP UIDVALIDITY 变化后 UID 重排），
// 保留本地行 ID 及其名下的正文缓存、附件、星标、归档与 AI 决策。
// 若新远端 ID 已被另一行占用（同一封邮件被重复拉取），删除那条尚无本地状态的重复行。
func (s *MailStore) RebindMessageRemoteID(accountID, oldRemoteID, newRemoteID string) error {
	oldRemoteID = strings.TrimSpace(oldRemoteID)
	newRemoteID = strings.TrimSpace(newRemoteID)
	if accountID == "" || oldRemoteID == "" || newRemoteID == "" || oldRemoteID == newRemoteID {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM messages_fts WHERE message_id IN (SELECT id FROM messages WHERE account_id = ? AND remote_id = ?)`, accountID, newRemoteID); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM messages WHERE account_id = ? AND remote_id = ?`, accountID, newRemoteID); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE messages SET remote_id = ? WHERE account_id = ? AND remote_id = ?`, newRemoteID, accountID, oldRemoteID); err != nil {
		return err
	}
	return tx.Commit()
}

// ApplyRemoteFlags 把服务器上的已读 / 星标状态对齐到本地。
// clearStar 为 false 时只补星标、不清除（只读保护模式下本地星标不会回写服务器，不能被服务器状态冲掉）。
func (s *MailStore) ApplyRemoteFlags(messageID string, isRead, flagged, clearStar bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if flagged {
		_, err := s.db.Exec(`UPDATE messages SET is_read = ?, local_starred = 1, flag_status = 'flagged' WHERE id = ?`, boolToInt(isRead), messageID)
		return err
	}
	if clearStar {
		_, err := s.db.Exec(`UPDATE messages SET is_read = ?, local_starred = 0, flag_status = CASE WHEN flag_status = 'flagged' THEN '' ELSE flag_status END WHERE id = ?`, boolToInt(isRead), messageID)
		return err
	}
	_, err := s.db.Exec(`UPDATE messages SET is_read = ? WHERE id = ?`, boolToInt(isRead), messageID)
	return err
}

// SetFolderCounts 直接写入服务器给出的邮件夹未读数与总数。
func (s *MailStore) SetFolderCounts(folderID string, unread, total int) {
	if strings.TrimSpace(folderID) == "" {
		return
	}
	if unread < 0 {
		unread = 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, _ = s.db.Exec(`UPDATE folders SET unread_count = ?, total_count = ? WHERE id = ?`, unread, total, folderID)
}

// RewriteIMAPMailbox 在邮件夹改名后，改写该邮件夹、其下级邮件夹以及邮件远端 ID 中的邮箱名。
func (s *MailStore) RewriteIMAPMailbox(accountID, folderID, oldBox, newBox, delim, newDisplay string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`UPDATE folders SET remote_id = ?, display_name = ? WHERE id = ?`, newBox, newDisplay, folderID); err != nil {
		return err
	}
	rows, err := tx.Query(`SELECT id, remote_id, parent_remote_id FROM folders WHERE account_id = ? AND id != ?`, accountID, folderID)
	if err != nil {
		return err
	}
	type folderPatch struct {
		id, remote, parent string
	}
	var folderPatches []folderPatch
	for rows.Next() {
		var id, remote, parent string
		if err := rows.Scan(&id, &remote, &parent); err != nil {
			rows.Close()
			return err
		}
		nextRemote, remoteOK := renameMailboxPath(remote, oldBox, newBox, delim)
		nextParent, parentOK := renameMailboxPath(parent, oldBox, newBox, delim)
		if remoteOK || parentOK {
			if !remoteOK {
				nextRemote = remote
			}
			if !parentOK {
				nextParent = parent
			}
			folderPatches = append(folderPatches, folderPatch{id, nextRemote, nextParent})
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, patch := range folderPatches {
		if _, err := tx.Exec(`UPDATE folders SET remote_id = ?, parent_remote_id = ? WHERE id = ?`, patch.remote, patch.parent, patch.id); err != nil {
			return err
		}
	}
	msgRows, err := tx.Query(`SELECT id, remote_id FROM messages WHERE account_id = ?`, accountID)
	if err != nil {
		return err
	}
	type msgPatch struct{ id, remote string }
	var msgPatches []msgPatch
	for msgRows.Next() {
		var id, remote string
		if err := msgRows.Scan(&id, &remote); err != nil {
			msgRows.Close()
			return err
		}
		validity, uid, mailbox, ok := parseIMAPRemoteID(remote)
		if !ok {
			continue
		}
		renamed, changed := renameMailboxPath(mailbox, oldBox, newBox, delim)
		if changed {
			msgPatches = append(msgPatches, msgPatch{id, imapRemoteID(validity, uid, renamed)})
		}
	}
	msgRows.Close()
	if err := msgRows.Err(); err != nil {
		return err
	}
	for _, patch := range msgPatches {
		if _, err := tx.Exec(`UPDATE messages SET remote_id = ? WHERE id = ?`, patch.remote, patch.id); err != nil {
			return err
		}
	}
	return tx.Commit()
}
