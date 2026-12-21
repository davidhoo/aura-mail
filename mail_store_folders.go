// 本文件承载 MailStore 的 L0 文件夹持久化与双通道目录映射管理。

package main

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// ---- L0 文件夹管理 ----

func (s *MailStore) UpsertFolders(folders []Folder) error {
	return s.UpsertFoldersKeepingPlaceholders(folders, nil)
}

// UpsertFoldersKeepingPlaceholders 与 UpsertFolders 相同，但 keepPlaceholderIDs 里的占位夹即使还没有邮件也先保留。
// 同一次搜索会先解析目录、再写入邮件；待写入邮件仍引用占位夹时不能把它删掉。
func (s *MailStore) UpsertFoldersKeepingPlaceholders(folders []Folder, keepPlaceholderIDs map[string]struct{}) error {
	return s.upsertFolderDirectory(folders, keepPlaceholderIDs, false)
}

// upsertFolderDirectory 只更新目录结构，统计由观测事务单独合成。
func (s *MailStore) upsertFolderDirectory(folders []Folder, keepPlaceholderIDs map[string]struct{}, metadataOnly bool) error {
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
	unread_count = CASE WHEN ? THEN folders.unread_count ELSE excluded.unread_count END,
	total_count = CASE WHEN ? THEN folders.total_count ELSE excluded.total_count END,
	child_folder_count = excluded.child_folder_count
`)
	if err != nil {
		return err
	}
	defer stmt.Close()

	for _, f := range folders {
		if metadataOnly {
			f.UnreadCount, f.TotalCount = 0, 0
		}
		if _, err := stmt.Exec(
			f.ID, f.AccountID, f.RemoteID, f.ParentRemoteID, f.DisplayName, f.FolderType,
			f.UnreadCount, f.TotalCount, f.ChildFolderCount, f.NextCursor, boolToInt(f.HasMore), metadataOnly, metadataOnly,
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
				_, err := tx.Exec(`
UPDATE folders
SET eas_remote_id = ?,
	eas_sync_key = CASE WHEN eas_remote_id != ? THEN '' ELSE eas_sync_key END,
	next_cursor = CASE WHEN eas_remote_id != ? AND next_cursor LIKE 'eas:%' THEN '' ELSE next_cursor END,
	has_more = CASE WHEN eas_remote_id != ? AND next_cursor LIKE 'eas:%' THEN 0 ELSE has_more END,
	display_name = ?
WHERE id = ?`,
					easID, easID, easID, easID, inc.DisplayName, matched.ID)
				if err != nil {
					return nil, err
				}
				if matched.EASRemoteID != easID {
					matched.EASSyncKey = ""
					if strings.HasPrefix(matched.NextCursor, "eas:") {
						matched.NextCursor = ""
						matched.HasMore = false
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
INSERT INTO folders (id, account_id, remote_id, eas_remote_id, eas_sync_key, parent_remote_id, display_name, folder_type, unread_count, server_unread_count, total_count, child_folder_count, counts_source, next_cursor, has_more)
VALUES (?, ?, ?, ?, '', ?, ?, ?, ?, -1, ?, ?, 'window', '', 0)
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
	child_folder_count = ?
WHERE id = ?`,
					inc.RemoteID, inc.ParentRemoteID, inc.DisplayName, inc.FolderType,
					inc.ChildFolderCount, matched.ID)
				if err != nil {
					return nil, err
				}
				matched.RemoteID = inc.RemoteID
				matched.ParentRemoteID = inc.ParentRemoteID
				matched.DisplayName = inc.DisplayName
				matched.FolderType = inc.FolderType
				matched.ChildFolderCount = inc.ChildFolderCount
				merged = append(merged, matched)
				continue
			}
			_, err := tx.Exec(`
INSERT INTO folders (id, account_id, remote_id, eas_remote_id, parent_remote_id, display_name, folder_type, unread_count, server_unread_count, total_count, child_folder_count, counts_source, next_cursor, has_more)
VALUES (?, ?, ?, '', ?, ?, ?, 0, -1, 0, ?, '', ?, ?)
ON CONFLICT(account_id, remote_id) DO UPDATE SET
	parent_remote_id = excluded.parent_remote_id,
	display_name = excluded.display_name,
	folder_type = excluded.folder_type,
	child_folder_count = excluded.child_folder_count
`, inc.ID, inc.AccountID, inc.RemoteID, inc.ParentRemoteID, inc.DisplayName, inc.FolderType,
				inc.ChildFolderCount, inc.NextCursor, boolToInt(inc.HasMore))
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
