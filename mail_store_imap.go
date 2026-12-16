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
	// 先确认源记录存在，避免 oldRemoteID 已被其他回调改写时误删合法的 newRemoteID 记录
	var existingID string
	if err := tx.QueryRow(`SELECT id FROM messages WHERE account_id = ? AND remote_id = ?`, accountID, oldRemoteID).Scan(&existingID); err != nil {
		return nil
	}
	if _, err := tx.Exec(`DELETE FROM messages_fts WHERE message_id IN (SELECT id FROM messages WHERE account_id = ? AND remote_id = ? AND id != ?)`, accountID, newRemoteID, existingID); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM messages WHERE account_id = ? AND remote_id = ? AND id != ?`, accountID, newRemoteID, existingID); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE messages SET remote_id = ? WHERE id = ?`, newRemoteID, existingID); err != nil {
		return err
	}
	return tx.Commit()
}

// MoveAndRebindMessageLocal 按主键原子更新邮件所属文件夹与新的远端 ID（用于 IMAP 移动邮件），
// 避免先改 remote_id 再改 folder_id 两步写或 onRebind 改写旧 remote_id 导致的错乱。
func (s *MailStore) MoveAndRebindMessageLocal(accountID, messageID, targetFolderID, newRemoteID string) error {
	newRemoteID = strings.TrimSpace(newRemoteID)
	if accountID == "" || messageID == "" || targetFolderID == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if newRemoteID != "" {
		if _, err := tx.Exec(`DELETE FROM messages_fts WHERE message_id IN (SELECT id FROM messages WHERE account_id = ? AND remote_id = ? AND id != ?)`, accountID, newRemoteID, messageID); err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM messages WHERE account_id = ? AND remote_id = ? AND id != ?`, accountID, newRemoteID, messageID); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE messages SET folder_id = ?, remote_id = ? WHERE id = ?`, targetFolderID, newRemoteID, messageID); err != nil {
			return err
		}
	} else {
		if _, err := tx.Exec(`UPDATE messages SET folder_id = ? WHERE id = ?`, targetFolderID, messageID); err != nil {
			return err
		}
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

// RewriteIMAPMailbox 在邮件夹改名后，原子同步更新该邮件夹、其下级邮件夹的主键 ID / 路径以及邮件远端 ID，
// 保证 folders.id 与 (account_id, remote_id) 始终一致，后续重建同名文件夹不会触发主键冲突。
// 返回根文件夹更新后的本地 ID。
func (s *MailStore) RewriteIMAPMailbox(accountID, folderID, oldBox, newBox, delim, newDisplay string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback() }()

	type folderPatch struct {
		oldID      string
		newID      string
		oldRemote  string
		newRemote  string
		newParent  string
		newDisplay string
		isRoot     bool
	}
	rows, err := tx.Query(`SELECT id, remote_id, parent_remote_id, display_name FROM folders WHERE account_id = ?`, accountID)
	if err != nil {
		return "", err
	}
	var patches []folderPatch
	newRootID := folderID
	for rows.Next() {
		var id, remote, parent, display string
		if err := rows.Scan(&id, &remote, &parent, &display); err != nil {
			rows.Close()
			return "", err
		}
		if id == folderID {
			nid := folderLocalID(accountID, newBox)
			newRootID = nid
			patches = append(patches, folderPatch{
				oldID:      id,
				newID:      nid,
				oldRemote:  remote,
				newRemote:  newBox,
				newParent:  parent,
				newDisplay: newDisplay,
				isRoot:     true,
			})
			continue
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
			patches = append(patches, folderPatch{
				oldID:      id,
				newID:      folderLocalID(accountID, nextRemote),
				oldRemote:  remote,
				newRemote:  nextRemote,
				newParent:  nextParent,
				newDisplay: display,
			})
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return "", err
	}

	// 1) 为每个改名的文件夹迁移主键与目录行（先插入新 ID 行，再迁移 messages.folder_id，最后删旧 ID 行，满足外键约束）
	for _, p := range patches {
		if p.newID == p.oldID {
			if _, err := tx.Exec(`UPDATE folders SET remote_id = ?, parent_remote_id = ?, display_name = ? WHERE id = ?`,
				p.newRemote, p.newParent, p.newDisplay, p.oldID); err != nil {
				return "", err
			}
			continue
		}
		if _, err := tx.Exec(`
INSERT INTO folders (
	id, account_id, remote_id, eas_remote_id, parent_remote_id, display_name,
	folder_type, unread_count, total_count, child_folder_count, next_cursor, has_more
)
SELECT ?, account_id, ?, eas_remote_id, ?, ?, folder_type, unread_count, total_count, child_folder_count, next_cursor, has_more
FROM folders WHERE id = ?`,
			p.newID, p.newRemote, p.newParent, p.newDisplay, p.oldID); err != nil {
			return "", err
		}
		if _, err := tx.Exec(`UPDATE messages SET folder_id = ? WHERE folder_id = ?`, p.newID, p.oldID); err != nil {
			return "", err
		}
		if _, err := tx.Exec(`DELETE FROM folders WHERE id = ?`, p.oldID); err != nil {
			return "", err
		}
	}

	// 2) 仅重写受影响文件夹内邮件的 remote_id，避免扫描全账号无关文件夹
	for _, p := range patches {
		msgRows, err := tx.Query(`SELECT id, remote_id FROM messages WHERE folder_id = ?`, p.newID)
		if err != nil {
			return "", err
		}
		type msgPatch struct{ id, remote string }
		var msgPatches []msgPatch
		for msgRows.Next() {
			var id, remote string
			if err := msgRows.Scan(&id, &remote); err != nil {
				msgRows.Close()
				return "", err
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
			return "", err
		}
		for _, mp := range msgPatches {
			if _, err := tx.Exec(`UPDATE messages SET remote_id = ? WHERE id = ?`, mp.remote, mp.id); err != nil {
				return "", err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	return newRootID, nil
}
