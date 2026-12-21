package main

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"
)

// PushStatus 描述单个账号实时推送（EAS Ping）的当前运行状态，供设置页展示。
type PushStatus struct {
	AccountID    string `json:"accountId"`
	Mode         string `json:"mode"` // eas-push | poll | paused
	Active       bool   `json:"active"`
	HeartbeatSec int    `json:"heartbeatSec,omitempty"`
	LastEventAt  int64  `json:"lastEventAt,omitempty"`
	LastError    string `json:"lastError,omitempty"`
}

type pushWorkerHandle struct {
	cancel context.CancelFunc
	status PushStatus
}

// GetPushStatus 返回全部账号当前的实时推送 / 轮询状态。
func (s *MailService) GetPushStatus() (map[string]PushStatus, error) {
	store, err := s.ensureStore()
	if err != nil {
		return nil, err
	}
	accounts, err := store.ListAccounts()
	if err != nil {
		return nil, err
	}
	s.pushMu.RLock()
	defer s.pushMu.RUnlock()

	out := make(map[string]PushStatus, len(accounts))
	for _, acc := range accounts {
		if acc.Paused {
			out[acc.ID] = PushStatus{AccountID: acc.ID, Mode: "paused", Active: false}
			continue
		}
		if h, ok := s.pushWorkers[acc.ID]; ok && h != nil {
			out[acc.ID] = h.status
		} else {
			out[acc.ID] = PushStatus{AccountID: acc.ID, Mode: "poll", Active: false}
		}
	}
	return out, nil
}

func (s *MailService) setPushStatus(accountID string, update func(*PushStatus)) {
	s.pushMu.Lock()
	defer s.pushMu.Unlock()
	if h, ok := s.pushWorkers[accountID]; ok && h != nil {
		update(&h.status)
	}
}

func (s *MailService) stopAllPushWorkers() {
	s.pushMu.Lock()
	defer s.pushMu.Unlock()
	for id, h := range s.pushWorkers {
		if h != nil && h.cancel != nil {
			h.cancel()
		}
		delete(s.pushWorkers, id)
	}
}

// startEASPushSupervisor 周期性巡检账号列表，为使用 EAS 通道的活跃账号维护独立 Ping 长连接。
func (s *MailService) startEASPushSupervisor(stopCh <-chan struct{}) {
	reconcile := func() {
		store, err := s.ensureStore()
		if err != nil {
			return
		}
		// 自动同步关闭（AutoSyncMinutes=0）时不建立 EAS 推送长连接，避免后台仍发起 Ping
		if store.GetSyncSettings().AutoSyncMinutes <= 0 {
			s.pushMu.Lock()
			for id, h := range s.pushWorkers {
				if h != nil && h.cancel != nil {
					h.cancel()
				}
				delete(s.pushWorkers, id)
			}
			s.pushMu.Unlock()
			return
		}
		accounts, err := store.ListAccounts()
		if err != nil {
			return
		}
		want := make(map[string]Account)
		for _, acc := range accounts {
			if acc.Paused {
				continue
			}
			if acc.Provider == ProviderIMAP {
				want[acc.ID] = acc
				continue
			}
			// 纯 EAS 账号，或双通道 EWS 账号已配置免 VPN EAS 且当前处于外网 EAS 通道
			if acc.Provider == ProviderExchangeEAS {
				want[acc.ID] = acc
			} else if hasEASFallback(acc) {
				active, useEAS := s.getTransportState(acc.ID)
				if useEAS || active == "eas" {
					// 后台静默 TCP 探测内网 EWS 是否已恢复（如刚连上公司 VPN），恢复则自动无感切回内网 EWS
					if probeEWSReachable(acc.Endpoint) {
						s.markTransportActive(acc.ID, "ews", 0)
						_ = MailUpdated.Broadcast("transport-ews-restored")
						continue
					}
					want[acc.ID] = acc
				}
			}
		}

		s.pushMu.Lock()
		if s.pushWorkers == nil {
			s.pushWorkers = make(map[string]*pushWorkerHandle)
		}
		// 停止不再需要 EAS Push 的 worker
		for id, h := range s.pushWorkers {
			if _, ok := want[id]; !ok {
				if h != nil && h.cancel != nil {
					h.cancel()
				}
				delete(s.pushWorkers, id)
			}
		}
		// 为新出现的 EAS 账号拉起独立 Ping 循环
		for id, acc := range want {
			if _, exists := s.pushWorkers[id]; exists {
				continue
			}
			wCtx, cancel := context.WithCancel(context.Background())
			mode := "eas-push"
			if acc.Provider == ProviderIMAP {
				mode = "imap-idle"
			}
			s.pushWorkers[id] = &pushWorkerHandle{
				cancel: cancel,
				status: PushStatus{
					AccountID:    id,
					Mode:         mode,
					Active:       true,
					HeartbeatSec: 480,
				},
			}
			if acc.Provider == ProviderIMAP {
				go s.runIMAPIdleLoop(wCtx, acc.ID)
			} else {
				go s.runEASPushLoop(wCtx, acc.ID)
			}
		}
		s.pushMu.Unlock()
	}

	reconcile()
	ticker := time.NewTicker(20 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-stopCh:
			s.stopAllPushWorkers()
			return
		case <-ticker.C:
			reconcile()
		}
	}
}

func (s *MailService) runIMAPIdleLoop(ctx context.Context, accountID string) {
	backoff := 5 * time.Second
	const maxBackoff = 90 * time.Second
	for {
		if ctx.Err() != nil {
			return
		}
		store, err := s.ensureStore()
		if err != nil {
			return
		}
		acc, err := store.GetAccount(accountID)
		if err != nil || acc.Paused || acc.Provider != ProviderIMAP {
			return
		}
		folders, err := store.ListFolders(accountID)
		if err != nil || len(folders) == 0 {
			if !sleepWithContext(ctx, 15*time.Second) {
				return
			}
			continue
		}
		inbox, ok := imapFolderByType(folders, "inbox")
		if !ok || inbox.RemoteID == "" {
			if !sleepWithContext(ctx, 20*time.Second) {
				return
			}
			continue
		}
		secret, err := s.resolveValidSecret(ctx, acc)
		if err != nil {
			if !sleepWithContext(ctx, backoff) {
				return
			}
			continue
		}
		s.setPushStatus(accountID, func(st *PushStatus) {
			st.Mode = "imap-idle"
			st.Active = true
			st.LastError = ""
		})
		err = s.getIMAPClient().IdleMailbox(ctx, imapAuthFor(acc, secret), inbox.RemoteID, func() {
			s.syncIMAPInboxFromIdle(ctx, accountID)
		})
		if ctx.Err() != nil {
			return
		}
		if errors.Is(err, errIMAPIdleUnsupported) {
			s.setPushStatus(accountID, func(st *PushStatus) {
				st.Mode = "poll"
				st.Active = false
				st.LastError = ""
			})
			return
		}
		s.setPushStatus(accountID, func(st *PushStatus) {
			st.Active = false
			if err != nil {
				st.LastError = err.Error()
			}
		})
		if !sleepWithContext(ctx, backoff) {
			return
		}
		if backoff < maxBackoff {
			backoff *= 2
			if backoff > maxBackoff {
				backoff = maxBackoff
			}
		}
	}
}

func (s *MailService) runEASPushLoop(ctx context.Context, accountID string) {
	heartbeatSec := 480
	backoff := 5 * time.Second
	const maxBackoff = 90 * time.Second

	for {
		if ctx.Err() != nil {
			return
		}
		store, err := s.ensureStore()
		if err != nil {
			return
		}
		acc, err := store.GetAccount(accountID)
		if err != nil || acc.Paused {
			return
		}
		folders, err := store.ListFolders(accountID)
		if err != nil || len(folders) == 0 {
			if !sleepWithContext(ctx, 15*time.Second) {
				return
			}
			continue
		}
		var inbox Folder
		for _, f := range folders {
			if f.FolderType == "inbox" {
				inbox = f
				break
			}
		}
		inboxEASID := easFolderRemoteID(inbox)
		if inbox.ID == "" || inboxEASID == "" {
			if !sleepWithContext(ctx, 20*time.Second) {
				return
			}
			continue
		}

		secret, err := s.resolveValidSecret(ctx, acc)
		if err != nil {
			if !sleepWithContext(ctx, backoff) {
				return
			}
			continue
		}
		easSecret := s.ensureEASSecretReady(acc, secret)
		endpoint := easEndpointForAccount(acc)

		s.setPushStatus(accountID, func(st *PushStatus) {
			st.Mode = "eas-push"
			st.Active = true
			st.HeartbeatSec = heartbeatSec
			st.LastError = ""
		})

		res, err := s.getEASClient().Ping(
			ctx,
			endpoint,
			easSecret.Username,
			easSecret.Password,
			easSecret.DeviceID,
			easSecret.ProtocolVersion,
			easSecret.PolicyKey,
			[]string{inboxEASID},
			heartbeatSec,
			s.makeEASPolicyUpdater(accountID, easSecret),
		)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			s.setPushStatus(accountID, func(st *PushStatus) {
				st.Active = false
				st.LastError = err.Error()
			})
			if !sleepWithContext(ctx, backoff) {
				return
			}
			if backoff < maxBackoff {
				backoff *= 2
				if backoff > maxBackoff {
					backoff = maxBackoff
				}
			}
			continue
		}

		// 连接健康，重置退避时间
		backoff = 5 * time.Second
		s.setPushStatus(accountID, func(st *PushStatus) {
			st.Active = true
			st.LastEventAt = time.Now().UnixMilli()
			st.LastError = ""
		})

		switch res.Status {
		case "1", "":
			// 心跳到期无变更，立即续订
			continue
		case "5":
			// 服务器要求调整心跳区间
			if res.HeartbeatInterval >= 60 && res.HeartbeatInterval <= 1800 {
				heartbeatSec = res.HeartbeatInterval
				s.setPushStatus(accountID, func(st *PushStatus) {
					st.HeartbeatSec = heartbeatSec
				})
			}
			continue
		case "2":
			// 收到服务器实时新邮件变更推送：1 秒内执行收件箱增量拉取与通知！
			s.handleEASPushFolderChange(ctx, store, acc, easSecret, inbox)
		case "7":
			// 目录层级失效：静默刷新目录树
			if fList, fErr := s.getEASClient().ListFolders(ctx, acc.ID, endpoint, easSecret.Username, easSecret.Password, easSecret.DeviceID, easSecret.ProtocolVersion, easSecret.PolicyKey, s.makeEASPolicyUpdater(accountID, easSecret)); fErr == nil {
				if hasEASFallback(acc) {
					_, _ = store.UpsertFoldersDual(acc.ID, fList, true)
				} else {
					_ = store.upsertFolderDirectory(fList, nil, true)
				}
			}
		default:
			if !sleepWithContext(ctx, 15*time.Second) {
				return
			}
		}
	}
}

func (s *MailService) handleEASPushFolderChange(ctx context.Context, store *MailStore, acc Account, easSecret AccountSecret, inbox Folder) {
	syncCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()

	inboxEASID := easFolderRemoteID(inbox)
	var newlyArrived []MessageSummary
	ok := func() bool {
		unlock := s.lockEASFolderOp(acc.ID, inbox.ID)
		defer unlock()

		// 持锁后重读目录映射，避免 Ping 长挂起期间目录重映射后仍用旧 CollectionId 拉取并误清新目录映射
		latest, gErr := store.GetFolder(inbox.ID)
		if gErr != nil || latest.AccountID != acc.ID {
			return false
		}
		inbox = latest
		inboxEASID = easFolderRemoteID(inbox)
		if inboxEASID == "" {
			return false
		}

		startedNS := time.Now().UnixNano()
		page, err := s.getEASClient().FetchFolderMessages(
			syncCtx,
			acc.ID,
			inbox.ID,
			inboxEASID,
			easEndpointForAccount(acc),
			easSecret.Username,
			easSecret.Password,
			easSecret.DeviceID,
			easSecret.ProtocolVersion,
			easSecret.PolicyKey,
			acc.SyncWindowDays,
			"",
			25,
			s.makeEASPolicyUpdater(acc.ID, easSecret),
		)
		if err != nil {
			return false
		}
		stampReadObservation(page.Messages, startedNS)
		current, cErr := store.GetFolder(inbox.ID)
		if cErr != nil || current.AccountID != acc.ID || easFolderRemoteID(current) != inboxEASID {
			return false
		}
		if nextSK := strings.TrimSpace(page.NextCursor); nextSK != "" && nextSK != "0" {
			_ = store.UpdateFolderEASSyncKey(inbox.ID, inboxEASID, nextSK)
			_ = store.SyncFolderEASCursorOnFullSync(inbox.ID, inboxEASID, acc.SyncWindowDays, nextSK, page.HasMore)
		}
		// SyncKey 重置/重同步前记录「本地已读且带 EAS 身份」的目标，避免重同步把用户手动已读改回未读
		localRead := s.captureLocalReadOverEASTargets(store, acc, inbox, page.Messages)
		// SyncKey 重置/重同步后旧 ServerId 已失效，先清空目录映射再由响应按 Message-ID/内容指纹重绑定
		_ = store.InvalidateFolderEASRemoteIDs(acc.ID, inbox.ID)
		// 按稳定本地键和内容指纹识别新邮件，避免 EAS ServerId 复用造成重复通知。
		inserted, err := store.UpsertMessageSummariesDualTracked(page.Messages, true)
		if err != nil {
			return false
		}
		for _, m := range inserted {
			if !m.IsRead {
				newlyArrived = append(newlyArrived, m)
			}
		}
		s.restoreLocalReadOverEASTargets(store, localRead)
		s.restorePendingStatusWritesForFolder(store, acc.ID, inbox.ID)
		store.RecalculateFolderUnreadCount(inbox.ID)
		return true
	}()
	if !ok {
		return
	}

	_ = store.UpdateAccountSyncStatus(acc.ID, "idle", "", time.Now().UnixMilli())
	// 推送说明外网通道已恢复在线，释放目录锁后顺带安全补写待同步状态队列
	s.flushPendingStatusWrites(ctx, acc.ID)
	s.RefreshDockBadge()
	s.emitMailUpdated("eas-push")
	s.triggerAutoDecisionAsync(acc.ID)
	s.triggerAutoMenuBarOverviewAsync()
	s.notifyNewMessages(newlyArrived, true)
}

func sleepWithContext(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// ensurePushMuPlaceholder 确保 sync 包被使用（实际锁字段定义在 MailService）。
var _ sync.Locker = (*sync.Mutex)(nil)
