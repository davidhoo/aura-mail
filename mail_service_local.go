// 本文件承载 MailService 的双轨搜索、本地轻量状态整理、本地草稿及缓存统计清理逻辑。

package main

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/egoist/mygo"
	"github.com/emersion/go-imap/v2"
)

// ---- 双轨搜索（本地 SQLite + Exchange 服务端历史全量检索） ----

// ewsContactSearchFolders 让 EWS 远端检索覆盖收件箱、已发送，以及已经同步到本地的归档夹。
// FindItem 使用 Shallow。没有本地 id 的夹保持空 id，不借用收件箱。
func ewsContactSearchFolders(folders []Folder, inboxFolderID string) []EWSSearchFolder {
	folderID := func(kind string) string {
		for _, folder := range folders {
			if folder.FolderType == kind && folder.ID != "" {
				return folder.ID
			}
		}
		return ""
	}
	inboxID := folderID("inbox")
	if inboxID == "" {
		inboxID = inboxFolderID
	}
	scopes := []EWSSearchFolder{
		{DistinguishedID: "inbox", FolderID: inboxID, Traversal: "Shallow"},
		{DistinguishedID: "sentitems", FolderID: folderID("sent"), Traversal: "Shallow"},
	}
	if archiveID := folderID("archive"); archiveID != "" {
		scopes = append(scopes, EWSSearchFolder{
			DistinguishedID: "archive",
			FolderID:        archiveID,
			Traversal:       "Shallow",
			Optional:        true,
		})
	}
	return scopes
}

// ewsSearchFolderSpec 把 EWS 检索范围映射到本地文件夹类型。只处理已发送和归档，不把它们当成收件箱。
func ewsSearchFolderSpec(distinguishedID string) (folderType, displayName string, ok bool) {
	switch strings.ToLower(strings.TrimSpace(distinguishedID)) {
	case "sentitems":
		return "sent", "已发送", true
	case "archive":
		return "archive", "归档", true
	default:
		return "", "", false
	}
}

// syntheticEWSFolderRemoteID 是本地检索占位夹，不能放进 EWS FolderId。
func syntheticEWSFolderRemoteID(remoteID string) bool {
	lower := strings.ToLower(strings.TrimSpace(remoteID))
	return strings.HasPrefix(lower, "local-search:") || strings.HasPrefix(lower, "distinguished:")
}

func localSearchFolderRemoteID(folderType string) string {
	return "local-search:" + strings.TrimSpace(folderType)
}

func rejectSyntheticFolderParent(remoteID string) error {
	if syntheticEWSFolderRemoteID(remoteID) {
		return errors.New("拒绝把占位文件夹当作父目录发送")
	}
	return nil
}

func distinguishedIDForFolderType(folderType string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(folderType)) {
	case "sent", "sentitems":
		return "sentitems", true
	case "archive":
		return "archive", true
	case "inbox":
		return "inbox", true
	case "drafts":
		return "drafts", true
	case "junk", "junkemail":
		return "junkemail", true
	case "deleted", "trash", "deleteditems":
		return "deleteditems", true
	default:
		return "", false
	}
}

// distinguishedIDForPlaceholder 把占位 remote id 映射成该文件夹类型的 DistinguishedFolderId。
func distinguishedIDForPlaceholder(folder Folder) (string, bool) {
	remote := strings.TrimSpace(folder.RemoteID)
	lower := strings.ToLower(remote)
	switch {
	case strings.HasPrefix(lower, "distinguished:"):
		id := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(lower, "distinguished:")))
		if id == "" {
			return "", false
		}
		return id, true
	case strings.HasPrefix(lower, "local-search:"):
		if id, ok := distinguishedIDForFolderType(folder.FolderType); ok {
			return id, true
		}
		return distinguishedIDForFolderType(strings.TrimPrefix(lower, "local-search:"))
	default:
		return "", false
	}
}

// resolvePlaceholderParentRemoteID 用 GetFolder 把占位父夹解析成真实 FolderId。解析不到时不创建文件夹。
func (s *MailService) resolvePlaceholderParentRemoteID(ctx context.Context, acc Account, secret AccountSecret, parent Folder) (string, error) {
	distinguishedID, ok := distinguishedIDForPlaceholder(parent)
	if !ok || s.ewsClient == nil || strings.TrimSpace(acc.Endpoint) == "" {
		return "", errors.New("占位父文件夹无法解析为真实目录，已拒绝创建")
	}
	username := strings.TrimSpace(secret.Username)
	if username == "" {
		username = strings.TrimSpace(acc.Username)
	}
	folder, err := s.ewsClient.GetDistinguishedFolder(ctx, acc.Endpoint, EWSAuthType(acc.AuthMode), username, secret.Password, distinguishedID)
	if err != nil || !ewsRemoteFolderIDSendable(folder.RemoteID) {
		return "", errors.New("占位父文件夹无法解析为真实目录，已拒绝创建")
	}
	return strings.TrimSpace(folder.RemoteID), nil
}

// ewsRemoteFolderIDSendable 判断 remote id 是否可以放进 ParentFolderIds 或 MoveItem 的 FolderId。
func ewsRemoteFolderIDSendable(remoteID string) bool {
	remoteID = strings.TrimSpace(remoteID)
	if remoteID == "" || syntheticEWSFolderRemoteID(remoteID) {
		return false
	}
	return !strings.HasPrefix(strings.ToLower(remoteID), "eas:")
}

// findEWSSearchFolder 找已有的真实目录；只有占位夹时不把它当成可发给 EWS 的 FolderId。
func findEWSSearchFolder(folders []Folder, folderType, inboxFolderID string) (reuseID, syntheticID string) {
	for _, folder := range folders {
		if folder.FolderType != folderType || folder.ID == "" || folder.ID == inboxFolderID {
			continue
		}
		if syntheticEWSFolderRemoteID(folder.RemoteID) || strings.TrimSpace(folder.RemoteID) == "" {
			if syntheticID == "" {
				syntheticID = folder.ID
			}
			continue
		}
		return folder.ID, syntheticID
	}
	return "", syntheticID
}

func remoteOwnedByInbox(folders []Folder, remoteID, inboxFolderID string) bool {
	remoteID = strings.TrimSpace(remoteID)
	if remoteID == "" {
		return false
	}
	for _, folder := range folders {
		if folder.RemoteID == remoteID && (folder.ID == inboxFolderID || folder.FolderType == "inbox") {
			return true
		}
	}
	return false
}

// ensureEWSSearchFolder 为没有本地 id 的已发送或归档命中找到自己的文件夹。
// 优先用 GetFolder DistinguishedFolderId 的真实 FolderId 复用或建立目录。
// 真实 id 拿不到时只建本地占位夹，remote id 不会被当成 EWS FolderId 发送，也不会写成收件箱。
func ensureEWSSearchFolder(ctx context.Context, store *MailStore, client *EWSClient, acc Account, secret AccountSecret, folders *[]Folder, distinguishedID, inboxFolderID string, keepPlaceholderIDs map[string]struct{}) string {
	folderType, displayName, ok := ewsSearchFolderSpec(distinguishedID)
	if !ok || store == nil || folders == nil {
		return ""
	}
	refresh := func() {
		if listed, err := store.ListFolders(acc.ID); err == nil {
			*folders = listed
		}
	}
	if reuseID, _ := findEWSSearchFolder(*folders, folderType, inboxFolderID); reuseID != "" {
		return reuseID
	}
	refresh()
	if reuseID, _ := findEWSSearchFolder(*folders, folderType, inboxFolderID); reuseID != "" {
		return reuseID
	}

	realRemote := ""
	resolvedName := displayName
	if client != nil && strings.TrimSpace(acc.Endpoint) != "" {
		username := strings.TrimSpace(secret.Username)
		if username == "" {
			username = strings.TrimSpace(acc.Username)
		}
		if folder, err := client.GetDistinguishedFolder(ctx, acc.Endpoint, EWSAuthType(acc.AuthMode), username, secret.Password, distinguishedID); err == nil {
			candidate := strings.TrimSpace(folder.RemoteID)
			localID := folderLocalID(acc.ID, candidate)
			if ewsRemoteFolderIDSendable(candidate) && localID != "" && localID != inboxFolderID && !remoteOwnedByInbox(*folders, candidate, inboxFolderID) {
				realRemote = candidate
				if name := strings.TrimSpace(folder.DisplayName); name != "" {
					resolvedName = name
				}
			}
		}
	}
	remoteID := realRemote
	if remoteID == "" {
		if _, syntheticID := findEWSSearchFolder(*folders, folderType, inboxFolderID); syntheticID != "" {
			return syntheticID
		}
		remoteID = localSearchFolderRemoteID(folderType)
	}
	created := Folder{
		ID:          folderLocalID(acc.ID, remoteID),
		AccountID:   acc.ID,
		RemoteID:    remoteID,
		DisplayName: resolvedName,
		FolderType:  folderType,
	}
	if created.ID == "" || created.ID == inboxFolderID || created.FolderType == "" || created.FolderType == "inbox" {
		return ""
	}
	if !ewsRemoteFolderIDSendable(created.RemoteID) && !syntheticEWSFolderRemoteID(created.RemoteID) {
		return ""
	}
	if err := store.UpsertFoldersKeepingPlaceholders([]Folder{created}, keepPlaceholderIDs); err != nil {
		return ""
	}
	refresh()
	for _, folder := range *folders {
		if folder.RemoteID == remoteID && folder.FolderType == folderType && folder.ID != "" && folder.ID != inboxFolderID {
			return folder.ID
		}
	}
	reuseID, syntheticID := findEWSSearchFolder(*folders, folderType, inboxFolderID)
	if ewsRemoteFolderIDSendable(remoteID) && reuseID != "" {
		return reuseID
	}
	if syntheticID != "" {
		return syntheticID
	}
	return ""
}

// preserveSearchFolderID 保留已在非空文件夹里的邮件。搜索入库不能把 folder_id 写成空，也不能改成收件箱。
func preserveSearchFolderID(store *MailStore, item MessageSummary, inboxFolderID string) string {
	incoming := strings.TrimSpace(item.FolderID)
	if store == nil {
		return incoming
	}
	existing, ok := store.messageFolderID(item.AccountID, item.RemoteID, item.ID)
	if !ok || strings.TrimSpace(existing) == "" {
		return incoming
	}
	if incoming == "" || (inboxFolderID != "" && incoming == inboxFolderID && existing != inboxFolderID) {
		return existing
	}
	return incoming
}

// SearchMessages 先在本地 SQLite 中秒级匹配，可选并发调用 Exchange 服务端全文检索覆盖多年历史邮件。
func (s *MailService) SearchMessages(ctx context.Context, req SearchRequest) (SearchResult, error) {
	store, err := s.ensureStore()
	if err != nil {
		return SearchResult{}, err
	}
	q := strings.TrimSpace(req.Query)
	if q == "" {
		return SearchResult{Query: q, LocalMatches: []MessageSummary{}, RemoteMatches: []MessageSummary{}}, nil
	}
	limit := req.Limit
	if limit <= 0 || limit > 50 {
		limit = 25
	}

	localMatches, err := store.SearchLocal(req.AccountID, q, limit)
	if err != nil {
		return SearchResult{}, err
	}
	res := SearchResult{
		Query:         q,
		LocalMatches:  localMatches,
		RemoteMatches: []MessageSummary{},
	}
	if !req.IncludeRemote {
		return res, nil
	}

	accounts, err := store.ListAccounts()
	if err != nil {
		return res, nil
	}
	localSeen := make(map[string]struct{}, len(localMatches))
	for _, m := range localMatches {
		localSeen[m.ID] = struct{}{}
	}

	var remoteErrs []string
	for _, acc := range accounts {
		if acc.Paused {
			continue
		}
		if req.AccountID != "" && req.AccountID != "all" && acc.ID != req.AccountID {
			continue
		}
		secret, secErr := s.resolveValidSecret(ctx, acc)
		if secErr != nil {
			remoteErrs = append(remoteErrs, fmt.Sprintf("%s: %s", acc.Label, secErr.Error()))
			continue
		}
		folders, _ := store.ListFolders(acc.ID)
		inboxFolderID := ""
		for _, f := range folders {
			if f.FolderType == "inbox" {
				inboxFolderID = f.ID
				break
			}
		}
		if inboxFolderID == "" && len(folders) > 0 {
			inboxFolderID = folders[0].ID
		}

		var remoteList []MessageSummary
		var rErr error
		viaEAS := false
		switch acc.Provider {
		case ProviderExchangeGraph:
			remoteList, rErr = s.graphClient.SearchMessages(ctx, acc.ID, inboxFolderID, acc.Endpoint, secret.AccessToken, q, limit)
		case ProviderExchangeEWS:
			viaEAS, rErr = s.runEWSDual(ctx, acc,
				func(c context.Context) error {
					var eErr error
					remoteList, eErr = s.ewsClient.SearchMessages(c, acc.ID, acc.Endpoint, EWSAuthType(acc.AuthMode), secret.Username, secret.Password, q, limit, ewsContactSearchFolders(folders, inboxFolderID))
					return eErr
				},
				func(c context.Context) error {
					easSecret := s.ensureEASSecretReady(acc, secret)
					var eErr error
					remoteList, eErr = s.getEASClient().SearchMessages(c, acc.ID, inboxFolderID, easEndpointForAccount(acc), easSecret.Username, easSecret.Password, easSecret.DeviceID, easSecret.ProtocolVersion, easSecret.PolicyKey, q, limit, s.makeEASPolicyUpdater(acc.ID, easSecret))
					return eErr
				},
			)
		case ProviderExchangeEAS:
			viaEAS = true
			remoteList, rErr = s.getEASClient().SearchMessages(ctx, acc.ID, inboxFolderID, acc.Endpoint, secret.Username, secret.Password, secret.DeviceID, secret.ProtocolVersion, secret.PolicyKey, q, limit, s.makeEASPolicyUpdater(acc.ID, secret))
		case ProviderIMAP:
			remoteList, rErr = s.searchIMAPRemote(ctx, acc, secret, folders, q, limit)
		}
		res.RemoteSearched = true
		if rErr != nil {
			remoteErrs = append(remoteErrs, fmt.Sprintf("%s: %s", acc.Label, rErr.Error()))
			continue
		}

		// 将历史检索命中的轻量元数据记入本地表，这样用户点击后可直接走 GetMessageDetail 按需拉取正文。
		// 同一个 DistinguishedFolderId 在这一批里只解析一次，避免后一封 GetFolder 成功时删掉前一封还没写入的占位夹。
		// 入库后再按库里实际写下的 id 返回。EAS 回退会换成稳定键或已有行，不能再用原来的 EWS LongId 反查。
		prepared := make([]MessageSummary, 0, len(remoteList))
		var persistable []MessageSummary
		persistableIdx := make([]int, 0, len(remoteList))
		resolvedDistinguished := map[string]string{}
		pendingFolderIDs := map[string]struct{}{}
		for _, item := range remoteList {
			item.Source = "remote-search"
			// EAS Search 是整箱检索。没有 CollectionId 时文件夹为空，不能回落到收件箱。
			// 其他协议的空文件夹仍回落到收件箱。EWS 已发送或归档没有本地 id 时解析自己的文件夹。
			if item.FolderID == "" && !viaEAS && acc.Provider != ProviderExchangeEWS {
				item.FolderID = inboxFolderID
			}
			if item.FolderID == "" && !viaEAS && acc.Provider == ProviderExchangeEWS {
				key := strings.ToLower(strings.TrimSpace(item.searchDistinguishedFolder))
				if folderID, seen := resolvedDistinguished[key]; seen {
					if folderID != "" {
						item.FolderID = folderID
					}
				} else {
					resolved := ensureEWSSearchFolder(ctx, store, s.ewsClient, acc, secret, &folders, item.searchDistinguishedFolder, inboxFolderID, pendingFolderIDs)
					resolvedDistinguished[key] = resolved
					if resolved != "" {
						item.FolderID = resolved
					}
				}
			}
			if viaEAS && hasEASFallback(acc) {
				// EAS Search 的 folderID 是 folderLocalID(accID, CollectionId)，映射到已对齐的本地 folderID。
				// 对不上已有目录时留空：不写入收件箱，也不用未落库的 id 让这一批外键失败。
				mapped := ""
				for _, f := range folders {
					if f.EASRemoteID != "" && folderLocalID(acc.ID, f.EASRemoteID) == item.FolderID && f.ID != "" {
						mapped = f.ID
						break
					}
				}
				if mapped != "" {
					item.FolderID = mapped
				} else if strings.TrimSpace(item.FolderID) != "" {
					known := false
					for _, f := range folders {
						if f.ID == item.FolderID {
							known = true
							break
						}
					}
					if !known {
						item.FolderID = ""
					}
				}
			}
			item.FolderID = preserveSearchFolderID(store, item, inboxFolderID)
			if strings.TrimSpace(item.FolderID) != "" {
				pendingFolderIDs[item.FolderID] = struct{}{}
			}
			prepared = append(prepared, item)
			if item.FolderID != "" {
				persistable = append(persistable, item)
				persistableIdx = append(persistableIdx, len(prepared)-1)
			}
		}
		var stored []MessageSummary
		var upsertErr error
		if len(persistable) > 0 {
			if shouldUseDualMessageStore(acc, viaEAS) {
				stored, upsertErr = store.UpsertMessageSummariesDualIdentities(persistable, viaEAS)
			} else {
				upsertErr = store.UpsertMessageSummaries(persistable)
			}
		}
		returned := make(map[string]struct{}, len(prepared))
		persisted := applyStoredSearchIdentities(store, prepared, persistableIdx, stored, upsertErr)
		for i, item := range prepared {
			if !persisted[i] || item.ID == "" {
				continue
			}
			if _, exists := localSeen[item.ID]; exists {
				continue
			}
			if _, exists := returned[item.ID]; exists {
				continue
			}
			returned[item.ID] = struct{}{}
			res.RemoteMatches = append(res.RemoteMatches, item)
		}
	}
	if len(remoteErrs) > 0 {
		res.RemoteError = strings.Join(remoteErrs, "；")
	}
	return res, nil
}

// applyStoredSearchIdentities 用入库函数实际写下的 id 替换推导 id。
// 入库失败或库里没有这封邮件时清空推导 id，调用方不得把它放进搜索结果。
func applyStoredSearchIdentities(store *MailStore, prepared []MessageSummary, persistableIdx []int, stored []MessageSummary, upsertErr error) []bool {
	persisted := make([]bool, len(prepared))
	if upsertErr == nil {
		for j, row := range stored {
			if j >= len(persistableIdx) || strings.TrimSpace(row.ID) == "" {
				continue
			}
			idx := persistableIdx[j]
			prepared[idx].ID = row.ID
			if strings.TrimSpace(row.FolderID) != "" {
				prepared[idx].FolderID = row.FolderID
			}
			persisted[idx] = true
		}
	}
	for i := range prepared {
		if persisted[i] {
			continue
		}
		if store != nil {
			if actualID, folderID, ok := store.messageIdentityByRemote(prepared[i].AccountID, prepared[i].RemoteID); ok {
				prepared[i].ID = actualID
				if strings.TrimSpace(folderID) != "" {
					prepared[i].FolderID = folderID
				}
				persisted[i] = true
				continue
			}
		}
		prepared[i].ID = ""
	}
	return persisted
}

// ---- 本地轻量状态整理与本地草稿（绝不修改或删除服务器邮件） ----

// ToggleLocalStar 切换星标状态；当账号未开启只读保护锁时同步回写至 Exchange 服务器 Flag。
// 本地星标始终以用户本次操作为准；服务器同步失败时返回错误并提示「本地已更新，暂未同步到服务器」，绝不静默成功。
func (s *MailService) ToggleLocalStar(ctx context.Context, messageID string) (bool, error) {
	store, err := s.ensureStore()
	if err != nil {
		return false, err
	}
	next, err := store.ToggleLocalStar(messageID)
	if err != nil {
		return false, err
	}
	summary, sErr := store.GetMessageSummary(messageID)
	if sErr != nil {
		return next, nil
	}
	acc, aErr := store.GetAccount(summary.AccountID)
	if aErr != nil || acc.ReadOnlyMode || acc.Paused {
		return next, nil
	}
	secret, secErr := s.resolveValidSecret(ctx, acc)
	if secErr != nil {
		return next, fmt.Errorf("已更新本地星标，但同步至服务器失败：%w", secErr)
	}
	var syncErr error
	easWriteAttempted := false
	switch acc.Provider {
	case ProviderExchangeGraph:
		syncErr = s.graphClient.SetFlagStatus(ctx, acc.Endpoint, secret.AccessToken, summary.RemoteID, next)
	case ProviderExchangeEWS:
		_, syncErr = s.runEWSDualWrite(ctx, acc,
			func(c context.Context) error {
				if strings.HasPrefix(summary.RemoteID, "eas:") {
					return errEASOnlyTarget
				}
				return s.ewsClient.SetFlagStatus(c, acc.Endpoint, EWSAuthType(acc.AuthMode), secret.Username, secret.Password, summary.RemoteID, next)
			},
			func(c context.Context) error {
				easWriteAttempted = true
				easSecret := s.ensureEASSecretReady(acc, secret)
				folder, easMsgID, resolveErr := s.resolveEASMessageTarget(c, store, acc, easSecret, summary)
				if resolveErr != nil {
					return resolveErr
				}
				_, wErr := s.easItemWriteWithSelfHealResult(c, store, acc, easSecret, folder, summary, easMsgID, func(cc context.Context, fldID, syncKey, msgID string, updater func(string)) (string, error) {
					return s.getEASClient().SetFlagStatus(cc, easEndpointForAccount(acc), easSecret.Username, easSecret.Password, easSecret.DeviceID, easSecret.ProtocolVersion, easSecret.PolicyKey, fldID, syncKey, msgID, next, updater)
				})
				return wErr
			},
		)
	case ProviderExchangeEAS:
		easWriteAttempted = true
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
			return s.getEASClient().SetFlagStatus(cc, acc.Endpoint, secret.Username, secret.Password, secret.DeviceID, secret.ProtocolVersion, secret.PolicyKey, fldID, syncKey, msgID, next, updater)
		})
	case ProviderIMAP:
		if next {
			syncErr = s.getIMAPClient().SetFlags(ctx, imapAuthFor(acc, secret), imapRefFor(summary), []imap.Flag{imap.FlagFlagged}, nil)
		} else {
			syncErr = s.getIMAPClient().SetFlags(ctx, imapAuthFor(acc, secret), imapRefFor(summary), nil, []imap.Flag{imap.FlagFlagged})
		}
	}
	// EAS 自愈刷新目录快照可能用服务器旧状态覆盖本地 local_starred，这里以用户本次操作为准重新落库
	_ = store.SetLocalStarred(messageID, next)
	if syncErr != nil {
		if easWriteAttempted {
			return next, withEASWriteHint(syncErr)
		}
		return next, fmt.Errorf("已更新本地星标，但同步至服务器失败：%w", syncErr)
	}
	return next, nil
}

// UpdateMessageCategories 更新单封邮件的颜色分类标签，并在未锁定只读保护时同步回写至 Exchange 服务器。
func (s *MailService) UpdateMessageCategories(ctx context.Context, messageID string, categories []string) ([]string, error) {
	store, err := s.ensureStore()
	if err != nil {
		return nil, err
	}
	summary, err := store.GetMessageSummary(messageID)
	if err != nil {
		return nil, err
	}
	acc, err := store.GetAccount(summary.AccountID)
	if err != nil {
		return nil, err
	}
	if acc.Provider == ProviderIMAP {
		for _, name := range categories {
			if _, flagErr := imapCategoryFlag(name); flagErr != nil {
				return nil, flagErr
			}
		}
	}
	clean, err := store.UpdateMessageCategories(messageID, categories)
	if err != nil {
		return nil, err
	}
	if acc.ReadOnlyMode || acc.Paused {
		return clean, nil
	}
	secret, sErr := s.resolveValidSecret(ctx, acc)
	if sErr != nil {
		return clean, nil
	}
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
		keep := map[string]bool{}
		var add []imap.Flag
		for _, name := range clean {
			keep[name] = true
			if flag, fErr := imapCategoryFlag(name); fErr == nil {
				add = append(add, flag)
			}
		}
		var remove []imap.Flag
		for _, name := range summary.Categories {
			if keep[name] {
				continue
			}
			if flag, fErr := imapCategoryFlag(name); fErr == nil {
				remove = append(remove, flag)
			}
		}
		if len(add) > 0 || len(remove) > 0 {
			syncErr = s.getIMAPClient().SetFlags(ctx, imapAuthFor(acc, secret), imapRefFor(summary), add, remove)
		}
	}
	// EAS 自愈刷新目录快照可能用服务器旧状态覆盖本地分类，这里以用户本次修改为准重新落库
	_, _ = store.UpdateMessageCategories(messageID, clean)
	if syncErr != nil {
		return clean, fmt.Errorf("已更新本地标签，但同步至服务器失败：%w", syncErr)
	}
	return clean, nil
}

// ListCategoryPresets 返回从服务器 CategoryList 同步及本地已使用的分类颜色列表。
func (s *MailService) ListCategoryPresets(accountID string) ([]CategoryPreset, error) {
	store, err := s.ensureStore()
	if err != nil {
		return nil, err
	}
	return store.ListCategoryPresets(accountID)
}

// RespondToMeeting 对会议邀请邮件执行接受、暂定或谢绝（同步至 Exchange 日历并发送回执）。
func (s *MailService) RespondToMeeting(ctx context.Context, input RespondMeetingInput) (MeetingInfo, error) {
	store, err := s.ensureStore()
	if err != nil {
		return MeetingInfo{}, err
	}
	summary, err := store.GetMessageSummary(input.MessageID)
	if err != nil {
		return MeetingInfo{}, fmt.Errorf("未找到该会议邀请邮件：%w", err)
	}
	acc, err := store.GetAccount(summary.AccountID)
	if err != nil {
		return MeetingInfo{}, err
	}
	if acc.Paused {
		return MeetingInfo{}, errors.New("该账号当前已暂停使用，请先恢复账号后再回应会议邀请")
	}
	if acc.ReadOnlyMode {
		return MeetingInfo{}, errors.New("该账号当前开启了「只读保护模式」，请先关闭只读保护后再回应会议邀请")
	}
	normResp := ""
	switch strings.ToLower(strings.TrimSpace(input.Response)) {
	case "accept", "accepted":
		normResp = "accepted"
	case "tentative":
		normResp = "tentative"
	case "decline", "declined":
		normResp = "declined"
	default:
		return MeetingInfo{}, fmt.Errorf("不支持的会议回应类型：%s", input.Response)
	}

	secret, err := s.resolveValidSecret(ctx, acc)
	if err != nil {
		return MeetingInfo{}, err
	}

	callEASRespond := func(c context.Context, easSecret AccountSecret, folder Folder, easMsgID string) error {
		ep := easEndpointForAccount(acc)
		fldID := easFolderRemoteID(folder)
		updater := s.makeEASPolicyUpdater(acc.ID, easSecret)
		err := s.getEASClient().RespondMeeting(c, ep, easSecret.Username, easSecret.Password, easSecret.DeviceID, easSecret.ProtocolVersion, easSecret.PolicyKey, fldID, easMsgID, normResp, updater)
		if err != nil && (strings.Contains(err.Error(), "状态码 6") || strings.Contains(err.Error(), "状态码 8")) {
			// 按 SyncKey=0 重同步作废旧 ServerId 映射并按内容指纹重映射后再重试一次
			if pageMsgs, pErr := s.syncEASFolderFirstPage(c, store, acc, easSecret, folder, fldID); pErr == nil && len(pageMsgs) > 0 {
				if refreshed, gErr := store.GetMessageSummary(summary.ID); gErr == nil {
					if newEASID := easMessageRemoteID(refreshed); newEASID != "" {
						return s.getEASClient().RespondMeeting(c, ep, easSecret.Username, easSecret.Password, easSecret.DeviceID, easSecret.ProtocolVersion, easSecret.PolicyKey, fldID, newEASID, normResp, updater)
					}
				}
			}
		}
		return err
	}

	switch acc.Provider {
	case ProviderExchangeEWS:
		_, err = s.runEWSDualWrite(ctx, acc,
			func(c context.Context) error {
				if strings.HasPrefix(summary.RemoteID, "eas:") {
					return errEASOnlyTarget
				}
				return s.ewsClient.RespondMeeting(c, acc.Endpoint, EWSAuthType(acc.AuthMode), secret.Username, secret.Password, summary.RemoteID, normResp, input.Comment)
			},
			func(c context.Context) error {
				easSecret := s.ensureEASSecretReady(acc, secret)
				folder, easMsgID, resolveErr := s.resolveEASMessageTarget(c, store, acc, easSecret, summary)
				if resolveErr != nil {
					return resolveErr
				}
				return callEASRespond(c, easSecret, folder, easMsgID)
			},
		)
	case ProviderExchangeEAS:
		folder, fErr := store.GetFolder(summary.FolderID)
		if fErr != nil {
			return MeetingInfo{}, fmt.Errorf("未找到会议邮件所属目录：%w", fErr)
		}
		easMsgID := easMessageRemoteID(summary)
		if easMsgID == "" {
			return MeetingInfo{}, errors.New("该会议邀请缺少外网通道索引，请先同步账号后重试")
		}
		err = callEASRespond(ctx, secret, folder, easMsgID)
	case ProviderIMAP:
		err = s.respondIMAPMeeting(ctx, acc, secret, summary, normResp, input.Comment)
	default:
		return MeetingInfo{}, errors.New("当前账号协议暂不支持直接回应会议邀请")
	}
	if err != nil {
		return MeetingInfo{}, err
	}
	updated, err := store.UpdateMessageMeetingResponse(summary.ID, normResp)
	if err != nil || updated == nil {
		return MeetingInfo{MessageType: "request", UserResponse: normResp}, nil
	}
	return *updated, nil
}

func (s *MailService) SetLocalArchived(messageID string, archived bool) error {
	store, err := s.ensureStore()
	if err != nil {
		return err
	}
	prev, prevErr := store.GetMessageSummary(messageID)
	if err := store.SetLocalArchived(messageID, archived); err != nil {
		return err
	}
	if prevErr == nil && !prev.IsRead && prev.LocalArchived != archived {
		if archived {
			store.AdjustFolderUnreadDelta(prev.FolderID, -1)
		} else {
			store.AdjustFolderUnreadDelta(prev.FolderID, 1)
		}
		if s.desktopReady.Load() {
			s.RefreshDockBadge()
		} else {
			s.notifyMenuBarSync()
		}
	} else {
		s.notifyMenuBarSync()
	}
	_ = MailUpdated.Broadcast("local-triage")
	return nil
}

// BatchSetLocalArchived 批量更新多封邮件的本地归档状态，并合并为一次角标刷新与事件广播，避免 N 次重算风暴。
func (s *MailService) BatchSetLocalArchived(messageIDs []string, archived bool) error {
	store, err := s.ensureStore()
	if err != nil {
		return err
	}
	seen := make(map[string]struct{}, len(messageIDs))
	unreadDeltas := make(map[string]int)
	changed := false
	for _, rawID := range messageIDs {
		id := strings.TrimSpace(rawID)
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		prev, prevErr := store.GetMessageSummary(id)
		if err := store.SetLocalArchived(id, archived); err != nil {
			return err
		}
		changed = true
		if prevErr == nil && !prev.IsRead && prev.LocalArchived != archived {
			if archived {
				unreadDeltas[prev.FolderID]--
			} else {
				unreadDeltas[prev.FolderID]++
			}
		}
	}
	if !changed {
		return nil
	}
	for folderID, delta := range unreadDeltas {
		if delta != 0 {
			store.AdjustFolderUnreadDelta(folderID, delta)
		}
	}
	if len(unreadDeltas) > 0 && s.desktopReady.Load() {
		s.RefreshDockBadge()
	} else {
		s.notifyMenuBarSync()
	}
	_ = MailUpdated.Broadcast("local-triage")
	return nil
}

func (s *MailService) SetLocalSnoozed(messageID string, until string) error {
	store, err := s.ensureStore()
	if err != nil {
		return err
	}
	if err := store.SetLocalSnoozed(messageID, until); err != nil {
		return err
	}
	s.notifyMenuBarSync()
	_ = MailUpdated.Broadcast("local-triage")
	return nil
}

func (s *MailService) MarkLocalRead(messageID string, isRead bool) error {
	store, err := s.ensureStore()
	if err != nil {
		return err
	}
	return store.MarkLocalRead(messageID, isRead)
}

func splitEmailAddresses(raw string) []string {
	raw = strings.NewReplacer("；", ",", ";", ",", "，", ",", "\n", ",").Replace(raw)
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		item := strings.TrimSpace(p)
		if item == "" {
			continue
		}
		// 支持 "张三 <zhang@corp.com>" 格式
		if lt := strings.LastIndex(item, "<"); lt >= 0 {
			if gt := strings.Index(item[lt:], ">"); gt > 1 {
				item = strings.TrimSpace(item[lt+1 : lt+gt])
			}
		}
		if strings.Contains(item, "@") {
			out = append(out, item)
		}
	}
	return out
}

func (s *MailService) cleanupDraftAfterSend(ctx context.Context, store *MailStore, acc Account, secret AccountSecret, draftID string) {
	id := strings.TrimSpace(draftID)
	if id == "" {
		return
	}
	var remoteID string
	if existing, err := store.GetLocalDraft(id); err == nil {
		remoteID = strings.TrimSpace(existing.RemoteID)
		if remoteID != "" && !acc.ReadOnlyMode {
			switch acc.Provider {
			case ProviderExchangeGraph:
				_ = s.graphClient.DeleteDraft(ctx, acc.Endpoint, secret.AccessToken, remoteID)
			case ProviderExchangeEWS:
				_ = s.ewsClient.DeleteDraft(ctx, acc.Endpoint, EWSAuthType(acc.AuthMode), secret.Username, secret.Password, remoteID)
			case ProviderIMAP:
				s.removeIMAPServerDraft(ctx, acc, secret, remoteID)
			}
		}
	}
	_ = store.DeleteLocalDraft(id)
	// 同步清理本地服务器草稿索引中的对应记录，避免已发送的草稿重新出现在草稿箱列表
	if remoteID != "" {
		_ = store.DeleteDraftMessageByRemoteID(acc.ID, remoteID)
	}
}

func (s *MailService) ListDrafts() ([]LocalDraft, error) {
	store, err := s.ensureStore()
	if err != nil {
		return nil, err
	}
	return store.ListDrafts()
}

func (s *MailService) SaveDraft(draft LocalDraft) (LocalDraft, error) {
	store, err := s.ensureStore()
	if err != nil {
		return LocalDraft{}, err
	}
	return store.SaveDraft(draft)
}

// SyncDraftToServer 先保存草稿到本地 SQLite，再同步至 Exchange/Outlook 服务器「草稿」文件夹（绝不外发）。
func (s *MailService) SyncDraftToServer(ctx context.Context, draft LocalDraft, bodyHTML string) (LocalDraft, error) {
	store, err := s.ensureStore()
	if err != nil {
		return LocalDraft{}, err
	}
	saved, err := store.SaveDraft(draft)
	if err != nil {
		return LocalDraft{}, err
	}
	acc, err := store.GetAccount(saved.AccountID)
	if err != nil {
		return saved, fmt.Errorf("未找到草稿对应账号：%w", err)
	}
	if acc.Paused {
		return saved, errors.New("该账号当前已暂停使用，草稿已保存在本地但未同步至服务器")
	}
	if acc.ReadOnlyMode {
		return saved, errors.New("该账号当前开启了「只读保护模式」，草稿已保存在本地但未同步至服务器")
	}
	secret, err := s.resolveValidSecret(ctx, acc)
	if err != nil {
		return saved, err
	}

	toList := splitEmailAddresses(saved.To)
	ccList := splitEmailAddresses(saved.Cc)
	bccList := splitEmailAddresses(saved.Bcc)

	var remoteID string
	switch acc.Provider {
	case ProviderExchangeGraph:
		remoteID, err = s.graphClient.SaveDraft(ctx, acc.Endpoint, secret.AccessToken, saved.RemoteID, toList, ccList, bccList, saved.Subject, saved.Body, bodyHTML)
	case ProviderExchangeEWS:
		_, useEAS := s.getTransportState(acc.ID)
		if useEAS && hasEASFallback(acc) {
			return saved, errors.New("已保存至本地草稿；当前处于外网免 VPN (EAS) 通道，Exchange ActiveSync 协议限制不支持直接写入服务器草稿箱，切回公司内网后可一键同步")
		}
		ewsCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
		remoteID, err = s.ewsClient.SaveDraft(ewsCtx, acc.Endpoint, EWSAuthType(acc.AuthMode), secret.Username, secret.Password, saved.RemoteID, toList, ccList, bccList, saved.Subject, saved.Body, bodyHTML)
		cancel()
		if err != nil && hasEASFallback(acc) && isNetworkUnreachableError(err) {
			return saved, errors.New("已保存至本地草稿；当前内网 EWS 不可达，切回公司内网后可一键同步到服务器草稿箱")
		}
	case ProviderExchangeEAS:
		return saved, errors.New("已保存至本地草稿；Exchange ActiveSync (EAS) 协议不支持向服务器草稿箱写入，你可以直接在本机继续编辑并发送")
	case ProviderIMAP:
		remoteID, err = s.syncIMAPDraft(ctx, store, acc, secret, saved, bodyHTML)
	default:
		err = fmt.Errorf("暂不支持的协议：%s", acc.Provider)
	}
	if err != nil {
		return saved, err
	}
	saved.RemoteID = remoteID
	saved.SyncedToServer = true
	return store.SaveDraft(saved)
}

// ListServerDrafts 返回已同步到本地索引的服务器「草稿箱（drafts）」邮件列表，用于与本地草稿合并展示并支持直接续写。
func (s *MailService) ListServerDrafts(accountID string) ([]MessageSummary, error) {
	store, err := s.ensureStore()
	if err != nil {
		return nil, err
	}
	accounts, err := store.ListAccounts()
	if err != nil {
		return nil, err
	}
	result := make([]MessageSummary, 0)
	for _, acc := range accounts {
		if acc.Paused {
			continue
		}
		if accountID != "" && accountID != "all" && acc.ID != accountID {
			continue
		}
		folders, fErr := store.ListFolders(acc.ID)
		if fErr != nil {
			continue
		}
		for _, f := range folders {
			if f.FolderType != "drafts" {
				continue
			}
			msgs, mErr := store.ListMessages(MessageListQuery{
				AccountID: acc.ID,
				FolderID:  f.ID,
				View:      "folder",
				Limit:     50,
			})
			if mErr == nil {
				result = append(result, msgs...)
			}
		}
	}
	return result, nil
}

// OpenServerDraft 将服务器「草稿箱」中的一封远端草稿拉取正文并转换为可编辑的 LocalDraft，支持在撰写窗口直接续写并原地回写服务器。
func (s *MailService) OpenServerDraft(ctx context.Context, messageID string) (LocalDraft, error) {
	store, err := s.ensureStore()
	if err != nil {
		return LocalDraft{}, err
	}
	detail, err := s.GetMessageDetail(ctx, messageID)
	if err != nil {
		return LocalDraft{}, fmt.Errorf("读取服务器草稿内容失败：%w", err)
	}
	formatAddrList := func(list []EmailAddress) string {
		parts := make([]string, 0, len(list))
		for _, r := range list {
			email := strings.TrimSpace(r.Email)
			name := strings.TrimSpace(r.Name)
			if email != "" && name != "" && !strings.EqualFold(name, email) {
				parts = append(parts, fmt.Sprintf("%s <%s>", name, email))
			} else if email != "" {
				parts = append(parts, email)
			} else if name != "" {
				parts = append(parts, name)
			}
		}
		return strings.Join(parts, ", ")
	}
	bodyText := strings.TrimSpace(detail.BodyText)
	if bodyText == "" && strings.TrimSpace(detail.BodyHTML) != "" {
		bodyText = stripHTMLToPlainText(detail.BodyHTML)
	}
	if bodyText == "" {
		bodyText = strings.TrimSpace(detail.BodyPreview)
	}
	subj := detail.Subject
	if subj == "（无主题）" {
		subj = ""
	}
	// 如果本地已有对应同一 remoteId 的草稿，直接复用其 ID 避免重复条目
	draftID := ""
	if existingList, lErr := store.ListDrafts(); lErr == nil {
		for _, ex := range existingList {
			if ex.AccountID == detail.AccountID && ex.RemoteID != "" && ex.RemoteID == detail.RemoteID {
				draftID = ex.ID
				break
			}
		}
	}
	draft := LocalDraft{
		ID:             draftID,
		AccountID:      detail.AccountID,
		To:             formatAddrList(detail.To),
		Cc:             formatAddrList(detail.Cc),
		Bcc:            formatAddrList(detail.Bcc),
		Subject:        subj,
		Body:           bodyText,
		RemoteID:       detail.RemoteID,
		SyncedToServer: !strings.HasPrefix(detail.RemoteID, "eas:"),
		UpdatedAt:      time.Now().UnixMilli(),
	}
	// 保留原服务器草稿的附件引用（字节按需拉取），避免续写时丢失附件。
	for _, att := range detail.Attachments {
		if strings.TrimSpace(att.RemoteID) == "" && strings.TrimSpace(att.ID) == "" {
			continue
		}
		draft.Attachments = append(draft.Attachments, DraftAttachmentRef{
			Name:        att.Name,
			ContentType: att.ContentType,
			SizeBytes:   att.SizeBytes,
			MessageID:   detail.ID,
			RemoteID:    att.RemoteID,
		})
	}
	return store.SaveDraft(draft)
}

func (s *MailService) DeleteLocalDraft(ctx context.Context, draftID string) error {
	store, err := s.ensureStore()
	if err != nil {
		return err
	}
	if existing, gErr := store.GetLocalDraft(draftID); gErr == nil && strings.TrimSpace(existing.RemoteID) != "" {
		if acc, aErr := store.GetAccount(existing.AccountID); aErr == nil && !acc.ReadOnlyMode {
			if secret, secErr := s.resolveValidSecret(ctx, acc); secErr == nil {
				switch acc.Provider {
				case ProviderExchangeGraph:
					_ = s.graphClient.DeleteDraft(ctx, acc.Endpoint, secret.AccessToken, existing.RemoteID)
				case ProviderExchangeEWS:
					_ = s.ewsClient.DeleteDraft(ctx, acc.Endpoint, EWSAuthType(acc.AuthMode), secret.Username, secret.Password, existing.RemoteID)
				case ProviderIMAP:
					s.removeIMAPServerDraft(ctx, acc, secret, existing.RemoteID)
					_ = store.DeleteDraftMessageByRemoteID(acc.ID, existing.RemoteID)
				}
			}
		}
	}
	return store.DeleteLocalDraft(draftID)
}

// ---- 缓存统计与本地清理 ----

func (s *MailService) GetCacheStats() (CacheStats, error) {
	store, err := s.ensureStore()
	if err != nil {
		return CacheStats{}, err
	}
	return store.GetCacheStats()
}

func (s *MailService) ClearBodyCache() (CacheStats, error) {
	store, err := s.ensureStore()
	if err != nil {
		return CacheStats{}, err
	}
	if err := store.ClearBodyCache(); err != nil {
		return CacheStats{}, err
	}
	return store.GetCacheStats()
}

func (s *MailService) ClearAttachmentCache() (CacheStats, error) {
	store, err := s.ensureStore()
	if err != nil {
		return CacheStats{}, err
	}
	if err := store.ClearAttachmentCache(); err != nil {
		return CacheStats{}, err
	}
	return store.GetCacheStats()
}

// OpenExternalURL 使用系统默认浏览器打开安全的 HTTP/HTTPS 链接（例如 Graph Explorer 或 Entra 应用配置指引）。
func (s *MailService) OpenExternalURL(rawURL string) error {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || (parsed.Scheme != "https" && parsed.Scheme != "http") {
		return errors.New("仅允许打开安全的 HTTP/HTTPS 链接")
	}
	return mygo.Shell.OpenExternal(parsed.String())
}

// PrintMailHTML 打开独立邮件打印预览窗并调用 macOS 原生打印面板（WKWebView 不响应前端 window.print()）。
func (s *MailService) PrintMailHTML(ctx context.Context, title, htmlContent string) error {
	if strings.TrimSpace(htmlContent) == "" {
		return errors.New("待打印的邮件内容为空")
	}
	winTitle := strings.TrimSpace(title)
	if winTitle == "" {
		winTitle = "打印邮件"
	} else {
		winTitle = "打印预览 — " + winTitle
	}
	printWin := mygo.NewWindow(mygo.WindowOptions{
		Title:  winTitle,
		Width:  860,
		Height: 760,
	})
	page := printWin.Page()
	if page == nil {
		printWin.Close()
		return errors.New("初始化打印预览窗口失败")
	}
	installNativeContextMenuPolicy(page)
	var once sync.Once
	page.OnDidFinishLoad(func() {
		once.Do(func() {
			// 等待字体与内嵌图片排版稳定后唤起原生打印对话框
			go func() {
				time.Sleep(150 * time.Millisecond)
				page.Print()
			}()
		})
	})
	page.LoadHTML(htmlContent, "")
	return nil
}

// ExportMailPDF 通过 macOS 原生保存对话框与离屏 WKWebView PrintToPDF 导出高清 A4 PDF（中文可复制可搜索）。
func (s *MailService) ExportMailPDF(ctx context.Context, suggestedName, htmlContent string) (string, error) {
	if strings.TrimSpace(htmlContent) == "" {
		return "", errors.New("待导出的邮件内容为空")
	}
	baseName := sanitizeFileName(strings.TrimSpace(suggestedName))
	if baseName == "" || baseName == "attachment.bin" {
		baseName = "mail"
	}
	if !strings.HasSuffix(strings.ToLower(baseName), ".pdf") {
		baseName += ".pdf"
	}
	defaultPath := baseName
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		defaultPath = filepath.Join(home, "Downloads", baseName)
	}

	savePath, err := mygo.Dialog.Save(mygo.SaveDialogOptions{
		Parent:            mygo.CallerWindow(ctx),
		Title:             "将邮件导出为 PDF",
		DefaultPath:       defaultPath,
		CreateDirectories: true,
		Filters: []mygo.FileFilter{
			{Name: "PDF 文档", Extensions: []string{"pdf"}},
		},
	})
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(savePath) == "" {
		return "", nil
	}
	if !strings.HasSuffix(strings.ToLower(savePath), ".pdf") {
		savePath += ".pdf"
	}

	hiddenWin := mygo.NewWindow(mygo.WindowOptions{
		Title:  "导出 PDF",
		Width:  860,
		Height: 1120,
		Hidden: true,
	})
	defer hiddenWin.Close()

	page := hiddenWin.Page()
	if page == nil {
		return "", errors.New("初始化离屏 PDF 渲染窗口失败")
	}
	loadedCh := make(chan struct{}, 1)
	var once sync.Once
	page.OnDidFinishLoad(func() {
		once.Do(func() {
			loadedCh <- struct{}{}
		})
	})
	page.LoadHTML(htmlContent, "")

	select {
	case <-loadedCh:
		time.Sleep(120 * time.Millisecond)
	case <-time.After(15 * time.Second):
		return "", errors.New("渲染邮件内容超时，请重试")
	case <-ctx.Done():
		return "", ctx.Err()
	}

	pdfBytes, err := page.PrintToPDF(mygo.PDFOptions{
		PageSize:   mygo.PageA4,
		Background: true,
	})
	if err != nil {
		return "", fmt.Errorf("生成 PDF 失败：%w", err)
	}
	if err := os.WriteFile(savePath, pdfBytes, 0o600); err != nil {
		return "", fmt.Errorf("写入 PDF 文件失败：%w", err)
	}
	return savePath, nil
}
