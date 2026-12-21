package main

import (
	"context"
	"time"
)

const folderUnreadUnverifiedNote = "；部分未读统计尚未对账，保留上次统计"

type remoteFolderCounts struct{ unread, total int }

// optionalRemoteCount 将缺失的协议统计与真实的零封明确区分。
func optionalRemoteCount(count *int) int {
	if count == nil {
		return -1
	}
	return *count
}

func remoteUnreadState(expected, actual string, isRead bool) folderRemoteUnreadState {
	if actual != expected {
		return folderRemoteAbsent
	}
	if isRead {
		return folderRemoteRead
	}
	return folderRemoteUnread
}

// reconcileFetchedFolderUnread 按实际协议处理成功落库的目录，不按邮件页是否为空判断统计是否可用。
func (s *MailService) reconcileFetchedFolderUnread(ctx context.Context, store *MailStore, acc Account, cred AccountSecret, folder Folder, page RemoteMessagePage, viaEAS bool) (verified, changed bool) {
	if viaEAS {
		return true, store.RecalculateFolderUnreadCount(folder.ID)
	}
	if acc.Provider == ProviderIMAP {
		// IMAP 首页在协议锁内完成统计提交和变更通知。
		return page.CountsCommitted, false
	}
	return s.reconcileRemoteUnread(ctx, store, acc, cred, folder, nil, 0)
}

// reconcileRemoteUnread 仅在不需要任何修正时接受目录统计。否则读取新统计、批量核验修正项，
// 然后再读一次统计；中途远端计数变动、网络失败或本地观察过期时均不改写。
// Graph/EWS 无快照令牌，前后数值相同不能识别完全抵消的远端并发变更。
func (s *MailService) reconcileRemoteUnread(ctx context.Context, store *MailStore, acc Account, cred AccountSecret, folder Folder, listed *remoteFolderCounts, listedStartedNS int64) (verified, changed bool) {
	ids, err := store.listFolderUnreadCandidates(acc.ID, folder.ID)
	if err != nil {
		return false, false
	}
	commit := func(counts remoteFolderCounts, startedNS int64, states map[string]folderRemoteUnreadState) (bool, bool) {
		committed, changed, err := store.CommitFolderUnreadObservation(acc.ID, folder.ID, folder.RemoteID, counts.unread, counts.total, startedNS, states)
		return err == nil && committed, err == nil && changed
	}
	if len(ids) == 0 && listed != nil && listed.unread >= 0 && listed.total >= listed.unread {
		return commit(*listed, listedStartedNS, nil)
	}
	var getCounts func(context.Context) (remoteFolderCounts, error)
	var getStates func(context.Context) (map[string]folderRemoteUnreadState, error)
	switch acc.Provider {
	case ProviderExchangeGraph:
		getCounts = func(ctx context.Context) (remoteFolderCounts, error) {
			return s.graphClient.readFolderCounts(ctx, acc.Endpoint, cred.AccessToken, folder.RemoteID)
		}
		getStates = func(ctx context.Context) (map[string]folderRemoteUnreadState, error) {
			return s.graphClient.readFolderUnreadCandidates(ctx, acc.Endpoint, cred.AccessToken, folder.RemoteID, ids)
		}
	case ProviderExchangeEWS:
		if !ewsRemoteFolderIDSendable(folder.RemoteID) {
			return false, false
		}
		auth := EWSAuthType(acc.AuthMode)
		getCounts = func(ctx context.Context) (remoteFolderCounts, error) {
			return s.ewsClient.readFolderCounts(ctx, acc.Endpoint, auth, cred.Username, cred.Password, folder.RemoteID)
		}
		getStates = func(ctx context.Context) (map[string]folderRemoteUnreadState, error) {
			return s.ewsClient.readFolderUnreadCandidates(ctx, acc.Endpoint, auth, cred.Username, cred.Password, folder.RemoteID, ids)
		}
	case ProviderIMAP:
		page, err := s.syncIMAPFolderPage(ctx, store, acc, cred, folder, 0, 1)
		if err != nil {
			return false, false
		}
		if err := store.UpsertMessageSummaries(page.Messages); err != nil {
			return false, false
		}
		return page.CountsCommitted, page.CountsCommitted
	default:
		return false, false
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	startedNS := time.Now().UnixNano()
	before, err := getCounts(ctx)
	if err != nil {
		return false, false
	}
	if len(ids) == 0 {
		return commit(before, startedNS, nil)
	}
	states, err := getStates(ctx)
	if err != nil {
		return false, false
	}
	after, err := getCounts(ctx)
	if err != nil || before != after {
		return false, false
	}
	return commit(before, startedNS, states)
}

// restoreLegacyRead 只照顾无版本的旧 EAS 缓存，不用旧快照覆盖用户已提交的正式读态。
func (s *MailStore) restoreLegacyRead(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, _ = s.db.Exec(`UPDATE messages SET is_read = 1 WHERE id = ? AND read_intent_ver = 0 AND read_ack_ns = 0`, id)
}
