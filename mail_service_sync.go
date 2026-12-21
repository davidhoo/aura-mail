// 本文件承载 MailService 的 L0/L1 目录与元数据同步、双通道容灾及 EAS 写回自愈辅助逻辑。

package main

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ---- L0 目录 & L1 滑动窗口元数据同步 ----

// ListFolders 返回指定账号（或全部账号）的文件夹列表。
func (s *MailService) ListFolders(accountID string) ([]Folder, error) {
	store, err := s.ensureStore()
	if err != nil {
		return nil, err
	}
	return store.ListFolders(accountID)
}

// SyncAccount 执行单账号 L0 文件夹与 L1 收件箱滑动窗口只读同步（不下载正文与附件）。
func (s *MailService) SyncAccount(ctx context.Context, accountID string) (SyncResult, error) {
	store, err := s.ensureStore()
	if err != nil {
		return SyncResult{}, err
	}
	acc, err := store.GetAccount(accountID)
	if err != nil {
		return SyncResult{}, err
	}
	if acc.Paused {
		return SyncResult{}, fmt.Errorf("账号「%s」已暂停使用，请先在设置中恢复", acc.Label)
	}

	_ = store.UpdateAccountSyncStatus(accountID, "syncing", "", 0)
	emitSyncProgress(accountID, "folders", "正在同步文件夹目录…")

	secret, err := s.resolveValidSecret(ctx, acc)
	if err != nil {
		_ = store.UpdateAccountSyncStatus(accountID, "error", err.Error(), 0)
		emitSyncProgress(accountID, "error", err.Error())
		return SyncResult{}, err
	}

	directoryStartedNS := time.Now().UnixNano()
	var folders []Folder
	viaEAS := false
	switch acc.Provider {
	case ProviderExchangeGraph:
		folders, err = s.graphClient.ListFolders(ctx, acc.ID, acc.Endpoint, secret.AccessToken)
	case ProviderExchangeEWS:
		viaEAS, err = s.runEWSDual(ctx, acc,
			func(c context.Context) error {
				var eErr error
				folders, eErr = s.ewsClient.ListFolders(c, acc.ID, acc.Endpoint, EWSAuthType(acc.AuthMode), secret.Username, secret.Password)
				return eErr
			},
			func(c context.Context) error {
				easSecret := s.ensureEASSecretReady(acc, secret)
				var eErr error
				folders, eErr = s.getEASClient().ListFolders(c, acc.ID, easEndpointForAccount(acc), easSecret.Username, easSecret.Password, easSecret.DeviceID, easSecret.ProtocolVersion, easSecret.PolicyKey, s.makeEASPolicyUpdater(acc.ID, easSecret))
				return eErr
			},
		)
	case ProviderExchangeEAS:
		viaEAS = true
		folders, err = s.getEASClient().ListFolders(ctx, acc.ID, acc.Endpoint, secret.Username, secret.Password, secret.DeviceID, secret.ProtocolVersion, secret.PolicyKey, s.makeEASPolicyUpdater(acc.ID, secret))
	case ProviderIMAP:
		folders, err = s.getIMAPClient().ListFolders(ctx, imapAuthFor(acc, secret))
	default:
		err = fmt.Errorf("暂不支持的协议类型：%s", acc.Provider)
	}
	if err != nil {
		_ = store.UpdateAccountSyncStatus(accountID, "error", err.Error(), 0)
		emitSyncProgress(accountID, "error", err.Error())
		return SyncResult{}, err
	}
	listedCounts := make(map[string]remoteFolderCounts, len(folders))
	for _, f := range folders {
		listedCounts[f.RemoteID] = remoteFolderCounts{f.UnreadCount, f.TotalCount}
	}
	if hasEASFallback(acc) {
		mergedFolders, mErr := store.UpsertFoldersDual(acc.ID, folders, viaEAS)
		if mErr != nil {
			return SyncResult{}, mErr
		}
		folders = mergedFolders
	} else {
		if err := store.upsertFolderDirectory(folders, nil, true); err != nil {
			return SyncResult{}, err
		}
	}
	// 占位夹解析成真实 remote id 后，本地 id 保持不变。冲突更新也不会改 id。
	// 后续拉信必须用库里的 id，不能用 ListFolders 按 remote id 重新推导的 id，否则非空页会外键失败。
	storedFolders, sErr := store.ListFolders(acc.ID)
	if sErr != nil {
		return SyncResult{}, sErr
	}
	folders = alignFoldersToStoredIDs(storedFolders, folders)

	// 内网 EWS 通道顺带同步 Outlook/OWA 主分类颜色列表（CategoryList），失败静默忽略不阻断收信
	if acc.Provider == ProviderExchangeEWS && !viaEAS {
		catCtx, catCancel := context.WithTimeout(ctx, 4*time.Second)
		if presets, cErr := s.ewsClient.FetchCategoryList(catCtx, acc.Endpoint, EWSAuthType(acc.AuthMode), secret.Username, secret.Password); cErr == nil && len(presets) > 0 {
			_ = store.UpsertCategoryPresets(acc.ID, presets)
		}
		catCancel()
	}
	if !viaEAS {
		keepRemoteIDs := make([]string, 0, len(folders))
		for _, f := range folders {
			keepRemoteIDs = append(keepRemoteIDs, f.RemoteID)
		}
		_ = store.PruneStaleEmptyFolders(acc.ID, keepRemoteIDs)
	}

	// 优先仅同步收件箱（以及已发送）的滑动时间窗元数据；
	// 对于 EAS 通道（FolderSync 本身不返回未读数），额外轻量同步收件箱直接子文件夹元数据，以在侧边栏展示未读角标。
	syncedTotal := 0
	hasMore := false
	if viaEAS && acc.Provider == ProviderExchangeEWS {
		emitSyncProgress(accountID, "messages", fmt.Sprintf("内网 EWS 不可达，已自动切换免 VPN (EAS) 拉取最近 %d 天元数据…", acc.SyncWindowDays))
	} else if acc.Provider == ProviderIMAP {
		emitSyncProgress(accountID, "messages", "正在按需拉取各邮件夹最新一页邮件元数据…")
	} else {
		emitSyncProgress(accountID, "messages", fmt.Sprintf("正在按需拉取最近 %d 天邮件元数据…", acc.SyncWindowDays))
	}

	inboxRemoteID := ""
	for _, f := range folders {
		if f.FolderType == "inbox" {
			inboxRemoteID = f.RemoteID
			break
		}
	}

	easChildSynced := 0
	pages := make(map[string]RemoteMessagePage, 4)
	pageAttempts := make(map[string]bool, 4)
	easPages := make(map[string]bool, 4)
	reconcileCounts := func() bool {
		incomplete := false
		for _, f := range folders {
			page := pages[f.ID]
			if easPages[f.ID] {
				store.RecalculateFolderUnreadCount(f.ID)
			}
			if viaEAS {
				continue
			}
			if acc.Provider == ProviderIMAP && pageAttempts[f.ID] {
				// 首页统计即使没有新摘要也已独立提交；没有同轮凭据时不能退回较旧的 LIST 值。
				incomplete = incomplete || !page.CountsCommitted
				continue
			}
			listed, ok := listedCounts[f.RemoteID]
			if !ok {
				incomplete = true
				continue
			}
			committed, _ := s.reconcileRemoteUnread(ctx, store, acc, secret, f, &listed, directoryStartedNS)
			incomplete = incomplete || !committed
		}
		return incomplete
	}
	for _, f := range folders {
		isPrimary := f.FolderType == "inbox" || f.FolderType == "sent" || f.FolderType == "drafts"
		isEASInboxChild := viaEAS &&
			inboxRemoteID != "" &&
			f.ParentRemoteID == inboxRemoteID &&
			easChildSynced < 15
		if !isPrimary && !isEASInboxChild {
			continue
		}
		if isEASInboxChild {
			easChildSynced++
		}
		pageAttempts[f.ID] = true
		var persistErr error
		page, pageViaEAS, pageErr := s.fetchFolderPageDualWithPersist(ctx, acc, secret, f, "", 50, func(fetched RemoteMessagePage, fetchedViaEAS bool) error {
			if shouldUseDualMessageStore(acc, fetchedViaEAS) {
				if err := store.UpsertMessageSummariesDual(fetched.Messages, fetchedViaEAS); err != nil {
					persistErr = err
					return err
				}
			} else {
				if err := store.UpsertMessageSummaries(fetched.Messages); err != nil {
					persistErr = err
					return err
				}
			}
			if fetchedViaEAS {
				_ = store.SyncFolderEASCursorOnFullSync(f.ID, easFolderRemoteID(f), acc.SyncWindowDays, fetched.NextCursor, fetched.HasMore)
			} else {
				s.saveFirstPageCursor(store, acc.Provider, f, fetched.NextCursor, fetched.HasMore, false)
			}
			return nil
		})
		if persistErr != nil {
			reconcileCounts()
			s.RefreshDockBadge()
			s.emitMailUpdated("sync")
			return SyncResult{}, persistErr
		}
		if pageErr != nil {
			if f.FolderType == "inbox" {
				reconcileCounts()
				_ = store.UpdateAccountSyncStatus(accountID, "error", pageErr.Error(), 0)
				emitSyncProgress(accountID, "error", pageErr.Error())
				s.RefreshDockBadge()
				s.emitMailUpdated("sync")
				return SyncResult{}, pageErr
			}
			continue
		}
		pages[f.ID], easPages[f.ID] = page, pageViaEAS
		syncedTotal += len(page.Messages)
		if f.FolderType == "inbox" && page.HasMore {
			hasMore = true
		}
	}

	countsIncomplete := reconcileCounts()

	now := time.Now().UnixMilli()
	_ = store.UpdateAccountSyncStatus(accountID, "idle", "", now)
	// 同步完成后自动安全补写该账号下到期的幂等状态写回队列（已读/星标/分类）
	s.flushPendingStatusWrites(ctx, accountID)
	msg := fmt.Sprintf("已完成只读同步：更新 %d 个文件夹、%d 封近 %d 天邮件元数据", len(folders), syncedTotal, acc.SyncWindowDays)
	if viaEAS && acc.Provider == ProviderExchangeEWS {
		msg = fmt.Sprintf("已通过免 VPN 通道 (EAS) 同步：更新 %d 个文件夹、%d 封近 %d 天邮件", len(folders), syncedTotal, acc.SyncWindowDays)
	} else if acc.Provider == ProviderIMAP {
		msg = fmt.Sprintf("已完成同步：更新 %d 个文件夹、新增 %d 封邮件元数据", len(folders), syncedTotal)
	}
	if countsIncomplete {
		msg += folderUnreadUnverifiedNote
	}
	emitSyncProgress(accountID, "done", msg)
	s.RefreshDockBadge()
	s.emitMailUpdated("sync")
	s.triggerAutoDecisionAsync(accountID)
	return SyncResult{
		AccountID:    accountID,
		FolderCount:  len(folders),
		SyncedCount:  syncedTotal,
		HasMoreOlder: hasMore,
		Message:      msg,
	}, nil
}

// SyncFolder 只读刷新单个文件夹的滑动窗口元数据。
func (s *MailService) SyncFolder(ctx context.Context, accountID, folderID string) (SyncResult, error) {
	store, err := s.ensureStore()
	if err != nil {
		return SyncResult{}, err
	}
	acc, err := store.GetAccount(accountID)
	if err != nil {
		return SyncResult{}, err
	}
	if acc.Paused {
		return SyncResult{}, fmt.Errorf("账号「%s」已暂停使用，请先在设置中恢复", acc.Label)
	}
	folder, err := store.GetFolder(folderID)
	if err != nil {
		return SyncResult{}, err
	}
	if folder.AccountID != acc.ID {
		return SyncResult{}, errors.New("文件夹不属于此账号")
	}
	secret, err := s.resolveValidSecret(ctx, acc)
	if err != nil {
		return SyncResult{}, err
	}
	var persistErr error
	page, pageViaEAS, err := s.fetchFolderPageDualWithPersist(ctx, acc, secret, folder, "", 50, func(fetched RemoteMessagePage, fetchedViaEAS bool) error {
		if shouldUseDualMessageStore(acc, fetchedViaEAS) {
			if uErr := store.UpsertMessageSummariesDual(fetched.Messages, fetchedViaEAS); uErr != nil {
				persistErr = uErr
				return uErr
			}
		} else {
			if uErr := store.UpsertMessageSummaries(fetched.Messages); uErr != nil {
				persistErr = uErr
				return uErr
			}
		}
		if fetchedViaEAS {
			_ = store.SyncFolderEASCursorOnFullSync(folder.ID, easFolderRemoteID(folder), acc.SyncWindowDays, fetched.NextCursor, fetched.HasMore)
		} else {
			s.saveFirstPageCursor(store, acc.Provider, folder, fetched.NextCursor, fetched.HasMore, false)
		}
		return nil
	})
	if persistErr != nil {
		return SyncResult{}, persistErr
	}
	if err != nil {
		return SyncResult{}, err
	}
	countsVerified, _ := s.reconcileFetchedFolderUnread(ctx, store, acc, secret, folder, page, pageViaEAS)
	message := fmt.Sprintf("已刷新「%s」，拉取 %d 封元数据", folder.DisplayName, len(page.Messages))
	if !countsVerified {
		message += folderUnreadUnverifiedNote
	}
	// 文件夹刷新完成后顺带补写该账号到期的幂等状态写回队列
	s.flushPendingStatusWrites(ctx, acc.ID)
	s.RefreshDockBadge()
	s.emitMailUpdated("sync")
	return SyncResult{
		AccountID:    accountID,
		FolderCount:  1,
		SyncedCount:  len(page.Messages),
		HasMoreOlder: page.HasMore,
		Message:      message,
	}, nil
}

// LoadOlderMessages 按需向服务器翻页加载更早批次的邮件元数据（解决大邮箱不强迫一次拉全量的问题）。
func (s *MailService) LoadOlderMessages(ctx context.Context, accountID, folderID string) (SyncResult, error) {
	store, err := s.ensureStore()
	if err != nil {
		return SyncResult{}, err
	}
	acc, err := store.GetAccount(accountID)
	if err != nil {
		return SyncResult{}, err
	}
	if acc.Paused {
		return SyncResult{}, fmt.Errorf("账号「%s」已暂停使用，请先在设置中恢复", acc.Label)
	}
	folder, err := store.GetFolder(folderID)
	if err != nil {
		return SyncResult{}, err
	}
	secret, err := s.resolveValidSecret(ctx, acc)
	if err != nil {
		return SyncResult{}, err
	}

	// 加载更早邮件时放宽滑动时间窗（windowDays=0），按协议隔离游标格式确保跨 EWS/EAS 切换后仍能连贯翻页
	localCount := store.CountLocalFolderMessages(folder.ID)
	startedNS := time.Now().UnixNano()
	var page RemoteMessagePage
	viaEAS := false
	switch acc.Provider {
	case ProviderExchangeGraph:
		cursor := folder.NextCursor
		windowDays := acc.SyncWindowDays
		if cursor == "" {
			windowDays = 0
		}
		page, err = s.graphClient.FetchFolderMessages(ctx, acc.ID, folder.ID, folder.RemoteID, acc.Endpoint, secret.AccessToken, windowDays, cursor, 50)
	case ProviderExchangeEWS:
		viaEAS, err = s.runEWSDual(ctx, acc,
			func(c context.Context) error {
				if strings.HasPrefix(folder.RemoteID, "eas:") || syntheticEWSFolderRemoteID(folder.RemoteID) {
					return errors.New("该文件夹尚未与内网 EWS 目录对齐，请先全量同步账号")
				}
				offset := localCount
				if curOff, ok := parseEWSCursorOffset(folder.NextCursor); ok && curOff > offset {
					offset = curOff
				}
				var eErr error
				page, eErr = s.ewsClient.FetchFolderMessages(c, acc.ID, folder.ID, folder.RemoteID, acc.Endpoint, EWSAuthType(acc.AuthMode), secret.Username, secret.Password, 0, strconv.Itoa(offset), 50)
				return eErr
			},
			func(c context.Context) error {
				easSecret := s.ensureEASSecretReady(acc, secret)
				fldEASID := easFolderRemoteID(folder)
				if fldEASID == "" {
					return errors.New("该文件夹尚未与外网免 VPN 目录对齐，请先点击同步")
				}
				var eErr error
				page, eErr = s.fetchEASOlderBatch(c, store, acc, easSecret, folder, fldEASID)
				return eErr
			},
		)
	case ProviderExchangeEAS:
		fldEASID := easFolderRemoteID(folder)
		if fldEASID == "" {
			return SyncResult{}, errors.New("该文件夹尚未与外网免 VPN 目录对齐，请先点击同步")
		}
		viaEAS = true
		page, err = s.fetchEASOlderBatch(ctx, store, acc, secret, folder, fldEASID)
	case ProviderIMAP:
		page, err = s.syncIMAPFolderPage(ctx, store, acc, secret, folder, imapOldestLocalUID(store, folder.ID), 50)
	default:
		return SyncResult{}, fmt.Errorf("暂不支持的协议：%s", acc.Provider)
	}
	if err != nil {
		return SyncResult{}, err
	}
	if !viaEAS {
		if acc.Provider != ProviderIMAP {
			stampReadObservation(page.Messages, startedNS)
		}
		if shouldUseDualMessageStore(acc, false) {
			if err := store.UpsertMessageSummariesDual(page.Messages, false); err != nil {
				return SyncResult{}, err
			}
		} else {
			if err := store.UpsertMessageSummaries(page.Messages); err != nil {
				return SyncResult{}, err
			}
		}
		s.restorePendingStatusWritesForFolder(store, acc.ID, folder.ID)
		nextStoredCursor := encodeFolderCursor(acc.Provider, false, page.NextCursor)
		_ = store.UpdateFolderCursor(folder.ID, nextStoredCursor, page.HasMore)
	}
	if viaEAS {
		store.RecalculateFolderUnreadCount(folder.ID)
	}
	s.RefreshDockBadge()
	s.emitMailUpdated("sync")
	addedCount := store.CountLocalFolderMessages(folder.ID) - localCount
	if addedCount < 0 {
		addedCount = 0
	}
	msg := fmt.Sprintf("已按需加载更早的 %d 封邮件元数据", addedCount)
	if addedCount == 0 && len(page.Messages) > 0 {
		msg = fmt.Sprintf("已刷新更早批次（%d 封均已在本地）", len(page.Messages))
	}
	return SyncResult{
		AccountID:    accountID,
		FolderCount:  1,
		SyncedCount:  addedCount,
		HasMoreOlder: page.HasMore,
		Message:      msg,
	}, nil
}

func encodeFolderCursor(provider MailProviderType, viaEAS bool, raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if viaEAS || provider == ProviderExchangeEAS {
		return "eas:" + strings.TrimPrefix(raw, "eas:")
	}
	if provider == ProviderExchangeEWS {
		return "ews:" + strings.TrimPrefix(raw, "ews:")
	}
	return raw
}

func parseEWSCursorOffset(cursor string) (int, bool) {
	c := strings.TrimSpace(cursor)
	if c == "" {
		return 0, false
	}
	if strings.HasPrefix(c, "eas:") {
		return 0, false
	}
	if strings.HasPrefix(c, "ews:") {
		n, err := strconv.Atoi(strings.TrimPrefix(c, "ews:"))
		return n, err == nil && n >= 0
	}
	// 兼容旧版无前缀 EWS 数字偏移量（排除 8 位以上的 EAS SyncKey）
	if n, err := strconv.Atoi(c); err == nil && n >= 0 && n < 100000 {
		return n, true
	}
	return 0, false
}

func parseEASCursorKey(cursor string) (syncKey string, windowDays int, hasWindow bool, ok bool) {
	c := strings.TrimSpace(cursor)
	if !strings.HasPrefix(c, "eas:") {
		return "", 0, false, false
	}
	rest := strings.TrimSpace(strings.TrimPrefix(c, "eas:"))
	if rest == "" {
		return "", 0, false, false
	}
	// 兼容新格式 eas:w0:<syncKey> 或 eas:w30:<syncKey>
	if strings.HasPrefix(rest, "w") {
		if idx := strings.Index(rest, ":"); idx > 1 {
			if w, err := strconv.Atoi(rest[1:idx]); err == nil && w >= 0 {
				k := strings.TrimSpace(rest[idx+1:])
				if k != "" && k != "0" {
					return k, w, true, true
				}
				return "", 0, false, false
			}
		}
	}
	if rest == "0" {
		return "", 0, false, false
	}
	return rest, 0, false, true
}

// saveFirstPageCursor 刷新首页时保存协议隔离游标，若原 EWS 游标已翻至更深页则不倒退覆盖。
func (s *MailService) saveFirstPageCursor(store *MailStore, provider MailProviderType, folder Folder, rawNext string, hasMore bool, viaEAS bool) {
	encoded := encodeFolderCursor(provider, viaEAS, rawNext)
	if !viaEAS && provider == ProviderExchangeEWS {
		if oldOff, ok := parseEWSCursorOffset(folder.NextCursor); ok {
			if newOff, ok2 := parseEWSCursorOffset(encoded); ok2 && oldOff > newOff {
				return
			}
		}
	}
	_ = store.UpdateFolderCursor(folder.ID, encoded, hasMore)
}

// fetchEASOlderBatch 在外网 EAS 通道下连续翻页，确保每次点击「加载更早邮件」都能跨越已有邮件拉回新一批历史邮件。
func (s *MailService) fetchEASOlderBatch(
	ctx context.Context,
	store *MailStore,
	acc Account,
	secret AccountSecret,
	folder Folder,
	fldEASID string,
) (RemoteMessagePage, error) {
	cursor := ""
	windowDays := 0 // 放宽至全部历史，突破 30 天时间窗限制
	if easKey, savedWin, hasWin, ok := parseEASCursorKey(folder.NextCursor); ok && folder.HasMore {
		cursor = easKey
		if hasWin {
			windowDays = savedWin
		} else {
			windowDays = acc.SyncWindowDays
		}
	}

	knownLocalBefore := store.CountLocalFolderMessages(folder.ID)
	var combined []MessageSummary
	var lastPage RemoteMessagePage

	// 最多跨越 8 页（每页 50 封），一旦发现超出当前本地已有历史的新邮件即立刻停止返回，兼顾连贯性与响应速度
	for step := 0; step < 8; step++ {
		trimmedCur := strings.TrimSpace(cursor)
		syncFromZero := trimmedCur == "" || trimmedCur == "0"
		p, err := func() (RemoteMessagePage, error) {
			unlock := s.lockEASFolderOp(acc.ID, folder.ID)
			defer unlock()
			// 持锁后重读目录映射，避免等待期间目录重映射后仍用旧 CollectionId 拉取
			latest, gErr := store.GetFolder(folder.ID)
			if gErr != nil || latest.AccountID != acc.ID {
				return RemoteMessagePage{}, errors.New("同步期间目录已变化，请重试")
			}
			folder = latest
			fldEASID = easFolderRemoteID(latest)
			if fldEASID == "" {
				return RemoteMessagePage{}, errors.New("该文件夹尚未与外网免 VPN 目录对齐，请先同步账号")
			}
			startedNS := time.Now().UnixNano()
			page, fErr := s.getEASClient().FetchFolderMessages(
				ctx, acc.ID, folder.ID, fldEASID, easEndpointForAccount(acc),
				secret.Username, secret.Password, secret.DeviceID, secret.ProtocolVersion, secret.PolicyKey,
				windowDays, cursor, 50, s.makeEASPolicyUpdater(acc.ID, secret),
			)
			if fErr != nil {
				return RemoteMessagePage{}, fErr
			}
			stampReadObservation(page.Messages, startedNS)
			current, cErr := store.GetFolder(folder.ID)
			if cErr != nil || current.AccountID != acc.ID || easFolderRemoteID(current) != fldEASID {
				return RemoteMessagePage{}, errors.New("同步期间目录映射已变化，请重试")
			}
			if nextSK := strings.TrimSpace(page.NextCursor); nextSK != "" && nextSK != "0" {
				_ = store.UpdateFolderEASSyncKey(folder.ID, fldEASID, nextSK)
				_ = store.SyncFolderEASCursorOnFullSync(folder.ID, fldEASID, windowDays, nextSK, page.HasMore)
			}
			// 必须在作废旧 EAS 映射前捕获「本地已读且带 EAS 身份」的目标，否则清空后无法命中
			var localRead []string
			if syncFromZero {
				localRead = s.captureLocalReadOverEASTargets(store, acc, folder, page.Messages)
				_ = store.InvalidateFolderEASRemoteIDs(acc.ID, folder.ID)
			}
			if err := store.UpsertMessageSummariesDual(page.Messages, true); err != nil {
				return RemoteMessagePage{}, err
			}
			s.restoreLocalReadOverEASTargets(store, localRead)
			s.restorePendingStatusWritesForFolder(store, acc.ID, folder.ID)
			return page, nil
		}()
		if err != nil {
			if step == 0 && cursor != "" {
				if isEASInvalidSyncKeyError(err) {
					_ = store.UpdateFolderEASSyncKey(folder.ID, fldEASID, "")
					_ = store.ClearFolderEASCursorIfMatching(folder.ID, cursor)
				}
				// 旧 SyncKey 失效（Status 3 等）时自动重置为全历史从头翻页
				cursor = ""
				windowDays = 0
				continue
			}
			if len(combined) > 0 {
				break
			}
			return RemoteMessagePage{}, err
		}
		lastPage = p
		combined = append(combined, p.Messages...)
		if store.CountLocalFolderMessages(folder.ID) > knownLocalBefore {
			break
		}
		nextCur := strings.TrimSpace(p.NextCursor)
		if !p.HasMore || nextCur == "" || nextCur == "0" {
			// 若刚才还在 30 天时间窗内且已经翻到底，自动切到全历史（windowDays=0）再尝试一次
			if windowDays > 0 {
				windowDays = 0
				cursor = ""
				continue
			}
			break
		}
		cursor = nextCur
	}
	lastPage.Messages = combined
	if lastCur := strings.TrimSpace(lastPage.NextCursor); lastCur != "" && lastCur != "0" {
		lastPage.NextCursor = fmt.Sprintf("w%d:%s", windowDays, lastCur)
	} else {
		lastPage.NextCursor = ""
	}
	return lastPage, nil
}

// ListMessages 从本地 SQLite 毫秒级读取邮件列表并附带双层 AI 决策元数据。
func (s *MailService) ListMessages(query MessageListQuery) ([]MessageSummary, error) {
	store, err := s.ensureStore()
	if err != nil {
		return nil, err
	}
	list, err := store.ListMessages(query)
	if err != nil {
		return nil, err
	}
	return s.attachAIMetaToSummaries(store, list), nil
}

// ---- 内部辅助 ----

func (s *MailService) resolveValidSecret(ctx context.Context, acc Account) (AccountSecret, error) {
	secret, err := s.creds.LoadAccountSecret(acc.ID)
	if err != nil {
		return AccountSecret{}, err
	}
	// 如果是 OAuth 登录且 Token 临近过期（5 分钟内），使用 Refresh Token 静默续期
	if acc.Provider == ProviderExchangeGraph && secret.AuthMode == "oauth" && secret.RefreshToken != "" {
		if secret.ExpiresAt > 0 && time.Now().Add(5*time.Minute).UnixMilli() >= secret.ExpiresAt {
			refreshed, rErr := s.graphClient.RefreshAccessToken(ctx, acc.TenantID, acc.ClientID, secret.RefreshToken)
			if rErr == nil {
				secret.AccessToken = refreshed.AccessToken
				if refreshed.RefreshToken != "" {
					secret.RefreshToken = refreshed.RefreshToken
				}
				secret.ExpiresAt = time.Now().Add(time.Duration(refreshed.ExpiresIn) * time.Second).UnixMilli()
				_ = s.creds.SaveAccountSecret(acc.ID, secret)
			}
		}
	}
	if acc.Provider == ProviderIMAP && secret.AuthMode == "oauth" && secret.RefreshToken != "" {
		if secret.ExpiresAt > 0 && time.Now().Add(5*time.Minute).UnixMilli() >= secret.ExpiresAt {
			access, refresh, expiresIn, rErr := refreshIMAPOAuthToken(ctx, acc.TenantID, acc.ClientID, secret.ClientSecret, secret.RefreshToken)
			if rErr == nil && access != "" {
				secret.AccessToken = access
				if refresh != "" {
					secret.RefreshToken = refresh
				}
				secret.ExpiresAt = time.Now().Add(time.Duration(expiresIn) * time.Second).UnixMilli()
				_ = s.creds.SaveAccountSecret(acc.ID, secret)
				s.getIMAPClient().DropSession(acc.ID)
			}
		}
	}
	return secret, nil
}

func (s *MailService) fetchFolderPageDual(ctx context.Context, acc Account, secret AccountSecret, folder Folder, cursor string, pageSize int) (RemoteMessagePage, bool, error) {
	return s.fetchFolderPageDualWithPersist(ctx, acc, secret, folder, cursor, pageSize, nil)
}

// fetchFolderPageDualWithPersist 拉取单页元数据；对于 EAS 通道，在同一个 lockEASFolderOp 临界区内完成
// 拉取、落库 eas_sync_key、作废旧映射与可选 onFetched 入库/游标回调，避免释放锁后出现空窗态与游标回退。
func (s *MailService) fetchFolderPageDualWithPersist(
	ctx context.Context,
	acc Account,
	secret AccountSecret,
	folder Folder,
	cursor string,
	pageSize int,
	onFetched func(page RemoteMessagePage, viaEAS bool) error,
) (RemoteMessagePage, bool, error) {
	switch acc.Provider {
	case ProviderExchangeGraph:
		startedNS := time.Now().UnixNano()
		p, err := s.graphClient.FetchFolderMessages(ctx, acc.ID, folder.ID, folder.RemoteID, acc.Endpoint, secret.AccessToken, acc.SyncWindowDays, cursor, pageSize)
		stampReadObservation(p.Messages, startedNS)
		if err == nil && onFetched != nil {
			err = onFetched(p, false)
		}
		if err == nil {
			if store, _ := s.ensureStore(); store != nil {
				s.restorePendingStatusWritesForFolder(store, acc.ID, folder.ID)
			}
		}
		return p, false, err
	case ProviderExchangeEWS:
		var p RemoteMessagePage
		viaEAS, err := s.runEWSDual(ctx, acc,
			func(c context.Context) error {
				if strings.HasPrefix(folder.RemoteID, "eas:") || syntheticEWSFolderRemoteID(folder.RemoteID) {
					return errors.New("该文件夹尚未与内网 EWS 目录对齐，请先全量同步账号")
				}
				var eErr error
				startedNS := time.Now().UnixNano()
				p, eErr = s.ewsClient.FetchFolderMessages(c, acc.ID, folder.ID, folder.RemoteID, acc.Endpoint, EWSAuthType(acc.AuthMode), secret.Username, secret.Password, acc.SyncWindowDays, cursor, pageSize)
				stampReadObservation(p.Messages, startedNS)
				if eErr == nil && onFetched != nil {
					eErr = onFetched(p, false)
				}
				if eErr == nil {
					if store, _ := s.ensureStore(); store != nil {
						s.restorePendingStatusWritesForFolder(store, acc.ID, folder.ID)
					}
				}
				return eErr
			},
			func(c context.Context) error {
				easSecret := s.ensureEASSecretReady(acc, secret)
				fldEASID := easFolderRemoteID(folder)
				if fldEASID == "" {
					return errors.New("该文件夹尚未与外网免 VPN 目录对齐，请先同步账号")
				}
				unlock := s.lockEASFolderOp(acc.ID, folder.ID)
				defer unlock()
				store, _ := s.ensureStore()
				if store != nil {
					latest, gErr := store.GetFolder(folder.ID)
					if gErr != nil || latest.AccountID != acc.ID {
						return errors.New("同步期间目录已变化，请重试")
					}
					folder = latest
					fldEASID = easFolderRemoteID(latest)
					if fldEASID == "" {
						return errors.New("该文件夹尚未与外网免 VPN 目录对齐，请先同步账号")
					}
				}
				var eErr error
				startedNS := time.Now().UnixNano()
				p, eErr = s.getEASClient().FetchFolderMessages(c, acc.ID, folder.ID, fldEASID, easEndpointForAccount(acc), easSecret.Username, easSecret.Password, easSecret.DeviceID, easSecret.ProtocolVersion, easSecret.PolicyKey, acc.SyncWindowDays, cursor, pageSize, s.makeEASPolicyUpdater(acc.ID, easSecret))
				stampReadObservation(p.Messages, startedNS)
				if eErr == nil {
					if store != nil {
						current, cErr := store.GetFolder(folder.ID)
						if cErr != nil || current.AccountID != acc.ID || easFolderRemoteID(current) != fldEASID {
							return errors.New("同步期间目录映射已变化，请重试")
						}
						if nextSK := strings.TrimSpace(p.NextCursor); nextSK != "" && nextSK != "0" {
							_ = store.UpdateFolderEASSyncKey(folder.ID, fldEASID, nextSK)
						}
					}
					// 仅在 SyncKey=0 全量重同步时，在清空旧 EAS 映射前捕获「本地已读且带 EAS 身份」的目标
					var localRead []string
					if trimmed := strings.TrimSpace(cursor); trimmed == "" || trimmed == "0" {
						localRead = s.captureLocalReadOverEASTargets(store, acc, folder, p.Messages)
					}
					s.invalidateEASFolderMappingsOnFullSync(store, acc, folder, cursor)
					if onFetched != nil {
						eErr = onFetched(p, true)
					}
					if eErr == nil && store != nil {
						s.restoreLocalReadOverEASTargets(store, localRead)
						s.restorePendingStatusWritesForFolder(store, acc.ID, folder.ID)
					}
				}
				return eErr
			},
		)
		return p, viaEAS, err
	case ProviderExchangeEAS:
		fldEASID := easFolderRemoteID(folder)
		if fldEASID == "" {
			return RemoteMessagePage{}, true, errors.New("该文件夹尚未与外网免 VPN 目录对齐，请先同步账号")
		}
		unlock := s.lockEASFolderOp(acc.ID, folder.ID)
		defer unlock()
		store, _ := s.ensureStore()
		if store != nil {
			latest, gErr := store.GetFolder(folder.ID)
			if gErr != nil || latest.AccountID != acc.ID {
				return RemoteMessagePage{}, true, errors.New("同步期间目录已变化，请重试")
			}
			folder = latest
			fldEASID = easFolderRemoteID(latest)
			if fldEASID == "" {
				return RemoteMessagePage{}, true, errors.New("该文件夹尚未与外网免 VPN 目录对齐，请先同步账号")
			}
		}
		startedNS := time.Now().UnixNano()
		p, err := s.getEASClient().FetchFolderMessages(ctx, acc.ID, folder.ID, fldEASID, acc.Endpoint, secret.Username, secret.Password, secret.DeviceID, secret.ProtocolVersion, secret.PolicyKey, acc.SyncWindowDays, cursor, pageSize, s.makeEASPolicyUpdater(acc.ID, secret))
		stampReadObservation(p.Messages, startedNS)
		if err == nil {
			if store != nil {
				current, cErr := store.GetFolder(folder.ID)
				if cErr != nil || current.AccountID != acc.ID || easFolderRemoteID(current) != fldEASID {
					return RemoteMessagePage{}, true, errors.New("同步期间目录映射已变化，请重试")
				}
				if nextSK := strings.TrimSpace(p.NextCursor); nextSK != "" && nextSK != "0" {
					_ = store.UpdateFolderEASSyncKey(folder.ID, fldEASID, nextSK)
				}
			}
			// 仅在 SyncKey=0 全量重同步时，在清空旧 EAS 映射前捕获「本地已读且带 EAS 身份」的目标
			var localRead []string
			if trimmed := strings.TrimSpace(cursor); trimmed == "" || trimmed == "0" {
				localRead = s.captureLocalReadOverEASTargets(store, acc, folder, p.Messages)
			}
			s.invalidateEASFolderMappingsOnFullSync(store, acc, folder, cursor)
			if onFetched != nil {
				err = onFetched(p, true)
			}
			if err == nil && store != nil {
				s.restoreLocalReadOverEASTargets(store, localRead)
				s.restorePendingStatusWritesForFolder(store, acc.ID, folder.ID)
			}
		}
		return p, true, err
	case ProviderIMAP:
		store, sErr := s.ensureStore()
		if sErr != nil {
			return RemoteMessagePage{}, false, sErr
		}
		p, err := s.syncIMAPFolderPage(ctx, store, acc, secret, folder, 0, pageSize)
		if err == nil && onFetched != nil {
			err = onFetched(p, false)
		}
		if err == nil {
			s.restorePendingStatusWritesForFolder(store, acc.ID, folder.ID)
		}
		return p, false, err
	default:
		return RemoteMessagePage{}, false, fmt.Errorf("暂不支持的协议：%s", acc.Provider)
	}
}

// invalidateEASFolderMappingsOnFullSync 在 EAS SyncKey=0 全量重同步成功后作废该目录旧 ServerId 映射，
// 由紧随其后的 UpsertMessageSummariesDual 按 Message-ID/内容指纹把响应中的邮件重新绑定到新 ServerId。
func (s *MailService) invalidateEASFolderMappingsOnFullSync(store *MailStore, acc Account, folder Folder, cursor string) {
	if trimmed := strings.TrimSpace(cursor); trimmed != "" && trimmed != "0" {
		return
	}
	if store == nil {
		var err error
		store, err = s.ensureStore()
		if err != nil || store == nil {
			return
		}
	}
	_ = store.InvalidateFolderEASRemoteIDs(acc.ID, folder.ID)
}

// pinPureEASMessageServerIDs 在目录重同步前记录纯 EAS 指纹行的身份（含完整摘要供严格比对）与当前 ServerId（供缺 To 场景 1-to-1 配对）。
func (s *MailService) pinPureEASMessageServerIDs(store *MailStore, acc Account, folder Folder) (map[string]MessageSummary, map[string]string) {
	if store == nil || !store.FolderHasFingerprintMessages(acc.ID, folder.ID) {
		return nil, nil
	}
	hasEWS := store.FolderHasPureEWSMessages(acc.ID, folder.ID)
	rows, err := store.ListMessages(MessageListQuery{AccountID: acc.ID, FolderID: folder.ID, View: "folder", Limit: 500})
	if err != nil {
		return nil, nil
	}
	pinnedRows := make(map[string]MessageSummary, len(rows))
	prevEASByID := make(map[string]string, len(rows))
	for _, m := range rows {
		if !strings.HasPrefix(strings.TrimSpace(m.RemoteID), "eas:") {
			continue
		}
		if sid := easMessageRemoteID(m); sid != "" {
			prevEASByID[m.ID] = sid
			if hasEWS {
				pinnedRows[m.ID] = m
			}
		}
	}
	if !hasEWS {
		return nil, prevEASByID
	}
	return pinnedRows, prevEASByID
}

// restorePureEASMessageServerIDs 在目录重同步后按严格指纹（含主题、<=5000ms 时间与收件人不冲突校验）
// 把纯 EAS 邮件的 ServerId 重新绑定回未绑定且唯一确认的既有纯 EAS 行，严禁从其他纯 EAS 邮件夺走 ServerId 或绕过跨天拒并结果。
func (s *MailService) restorePureEASMessageServerIDs(store *MailStore, acc Account, folder Folder, refreshed, inserted, stored []MessageSummary, pinnedRows map[string]MessageSummary) {
	if store == nil || len(pinnedRows) == 0 {
		return
	}
	newlyInserted := make(map[string]bool, len(inserted))
	for _, ins := range inserted {
		if ins.ID != "" {
			newlyInserted[ins.ID] = true
		}
	}
	for i, cand := range refreshed {
		sid := strings.TrimSpace(cand.RemoteID)
		if sid == "" {
			continue
		}
		storedID := ""
		storedRemote := ""
		if i < len(stored) {
			storedID = strings.TrimSpace(stored[i].ID)
			storedRemote = strings.TrimSpace(stored[i].RemoteID)
		}
		if storedID != "" {
			if _, isPinned := pinnedRows[storedID]; isPinned {
				// 本次入库已精准落到原先记录的纯 EAS 行上
				continue
			}
		}
		// 仅允许从本次入库落在非纯 EAS 行（如共存 EWS 行）或本轮新建临时占号行上的映射迁回；
		// 绝不允许从其他已存在的独立纯 EAS 行夺走映射！
		if storedID != "" && strings.HasPrefix(storedRemote, "eas:") && !newlyInserted[storedID] {
			continue
		}
		var matchingPinned []MessageSummary
		for _, pRow := range pinnedRows {
			if easSummaryMatchesFingerprint(cand, pRow) {
				matchingPinned = append(matchingPinned, pRow)
			}
		}
		if len(matchingPinned) != 1 {
			continue
		}
		_ = store.BindPureEASRemoteID(acc.ID, folder.ID, cand, sid, storedID)
	}
}

// lockEASFolderOp 按 (accountID, folderID) 串行化 EAS AirSync:Sync 读写，避免并发 SyncKey 踩踏。
// 锁序铁律：严格单向 folderOpLock -> easFolderSyncMu，绝不在持有 easFolderSyncMu 时请求本锁。
func (s *MailService) lockEASFolderOp(accountID, folderID string) func() {
	key := accountID + "\x00" + folderID
	s.easFolderOpMu.Lock()
	if s.easFolderOpLocks == nil {
		s.easFolderOpLocks = make(map[string]*sync.Mutex)
	}
	mu, ok := s.easFolderOpLocks[key]
	if !ok {
		mu = &sync.Mutex{}
		s.easFolderOpLocks[key] = mu
	}
	s.easFolderOpMu.Unlock()
	mu.Lock()
	return mu.Unlock
}

// syncEASFolderFirstPage 轻量刷新单个目录的 EAS 首页快照（SyncKey=0 重同步），并按 Message-ID/内容指纹合并回本地映射。
func (s *MailService) syncEASFolderFirstPage(
	ctx context.Context,
	store *MailStore,
	acc Account,
	easSecret AccountSecret,
	folder Folder,
	fldEASID string,
) ([]MessageSummary, error) {
	unlock := s.lockEASFolderOp(acc.ID, folder.ID)
	defer unlock()
	msgs, _, err := s.syncEASFolderFirstPageLocked(ctx, store, acc, easSecret, folder, fldEASID)
	return msgs, err
}

// syncEASFolderFirstPageLocked 同 syncEASFolderFirstPage，要求调用方已持有 lockEASFolderOp(acc.ID, folder.ID)；
// 返回本次拉取的摘要列表及可用于后续状态回写的最新有效 SyncKey（同步落库 eas_sync_key）。
func (s *MailService) syncEASFolderFirstPageLocked(
	ctx context.Context,
	store *MailStore,
	acc Account,
	easSecret AccountSecret,
	folder Folder,
	fldEASID string,
) ([]MessageSummary, string, error) {
	pinnedRows, prevEASByID := s.pinPureEASMessageServerIDs(store, acc, folder)
	startedNS := time.Now().UnixNano()
	page, err := s.getEASClient().FetchFolderMessages(ctx, acc.ID, folder.ID, fldEASID, easEndpointForAccount(acc), easSecret.Username, easSecret.Password, easSecret.DeviceID, easSecret.ProtocolVersion, easSecret.PolicyKey, acc.SyncWindowDays, "", 50, s.makeEASPolicyUpdater(acc.ID, easSecret))
	if err != nil {
		return nil, "", err
	}
	stampReadObservation(page.Messages, startedNS)
	current, err := store.GetFolder(folder.ID)
	if err != nil || current.AccountID != acc.ID || easFolderRemoteID(current) != fldEASID {
		return nil, "", errors.New("同步期间目录映射已变化")
	}
	nextSK := strings.TrimSpace(page.NextCursor)
	if nextSK != "" && nextSK != "0" {
		_ = store.UpdateFolderEASSyncKey(folder.ID, fldEASID, nextSK)
		_ = store.SyncFolderEASCursorOnFullSync(folder.ID, fldEASID, acc.SyncWindowDays, nextSK, page.HasMore)
	}
	// 记录「本地已读且带 EAS 身份」的行：重同步会清空并重绑 eas_remote_id，必须在清空前读取
	localRead := s.captureLocalReadOverEASTargets(store, acc, folder, page.Messages)
	// 本次请求从 SyncKey=0 开始，旧同步状态下的 ServerId 全部失效，必须先清空再由响应重映射
	if err := store.InvalidateFolderEASRemoteIDs(acc.ID, folder.ID); err != nil {
		return nil, nextSK, err
	}
	var inserted, stored []MessageSummary
	if len(page.Messages) > 0 {
		// 服务器仍报未读、但本地刚被用户标记已读且带 EAS 身份的行，重同步后按用户操作为准保留
		var uErr error
		inserted, stored, uErr = store.upsertMessageSummariesDualWithHints(page.Messages, true, prevEASByID)
		if uErr != nil {
			return page.Messages, nextSK, uErr
		}
	}
	s.restoreLocalReadOverEASTargets(store, localRead)
	// restorePendingStatusWritesForFolder 仅恢复本地行状态且不调整 unread_count；
	// 此处不强行 RecalculateFolderUnreadCount，避免自愈刷新目录快照时误改非全量目录的未读计数。
	s.restorePendingStatusWritesForFolder(store, acc.ID, folder.ID)
	s.restorePureEASMessageServerIDs(store, acc, folder, page.Messages, inserted, stored, pinnedRows)
	return page.Messages, nextSK, nil
}

// captureLocalReadOverEASTargets 在 EAS 目录重同步入库前，记录「服务器仍报未读、但本地已是已读且行带 EAS 身份」的目标：
// 这类行说明用户刚在本地标记已读而服务器尚未接受（例如回写被状态码 8 拒绝），重同步不得把它改回未读。
func (s *MailService) captureLocalReadOverEASTargets(store *MailStore, acc Account, folder Folder, page []MessageSummary) []string {
	if store == nil || len(page) == 0 {
		return nil
	}
	rows, err := store.ListFolderEASLocalReadRows(acc.ID, folder.ID)
	if err != nil {
		return nil
	}
	var keep []string
	for _, row := range rows {
		for _, cand := range page {
			if cand.IsRead || !easSummaryMatchesFingerprint(cand, row) {
				continue
			}
			keep = append(keep, row.ID)
			break
		}
	}
	return keep
}

// restoreLocalReadOverEASTargets 在目录重同步入库后，以用户本地已读为准覆盖服务器旧未读状态。
func (s *MailService) restoreLocalReadOverEASTargets(store *MailStore, ids []string) {
	for _, id := range ids {
		store.restoreLegacyRead(id)
	}
}

// resolveEASMessageTarget 在外网 EAS 通道操作一封邮件时，始终从数据库重读最新行状态并核对目录/代次/待核表：
// 绝不信任调用方传入的刷新前旧摘要，一旦行已移动、映射清空或处于多候选待核态则先刷新并在仍未核定时拒绝返回操作目标。
func (s *MailService) resolveEASMessageTarget(
	ctx context.Context,
	store *MailStore,
	acc Account,
	easSecret AccountSecret,
	summary MessageSummary,
) (Folder, string, error) {
	folder, easID, err := store.currentEASTarget(acc.ID, summary)
	if err != nil {
		return Folder{}, "", err
	}
	summary.FolderID = folder.ID
	if easFolderRemoteID(folder) == "" {
		if list, err := s.getEASClient().ListFolders(ctx, acc.ID, easEndpointForAccount(acc), easSecret.Username, easSecret.Password, easSecret.DeviceID, easSecret.ProtocolVersion, easSecret.PolicyKey, s.makeEASPolicyUpdater(acc.ID, easSecret)); err == nil {
			if _, err := store.UpsertFoldersDual(acc.ID, list, true); err != nil {
				return Folder{}, "", err
			}
		}
		folder, easID, err = store.currentEASTarget(acc.ID, summary)
		if err != nil {
			return Folder{}, "", err
		}
	}
	if easFolderRemoteID(folder) == "" {
		return Folder{}, "", errors.New("该文件夹暂未同步至免 VPN 通道，请先点击同步")
	}
	if easID != "" {
		return folder, easID, nil
	}
	// 即使同步失败也要重读，不能拼接等待前的目录和等待后的编号。
	syncFolderID := easFolderRemoteID(folder)
	_, syncErr := s.syncEASFolderFirstPage(ctx, store, acc, easSecret, folder, syncFolderID)
	folder, easID, err = store.currentEASTarget(acc.ID, summary)
	if err != nil {
		return Folder{}, "", err
	}
	if easFolderRemoteID(folder) != syncFolderID {
		return Folder{}, "", errors.New("同步期间目录映射已变化，请重试")
	}
	if syncErr == nil && easID != "" {
		return folder, easID, nil
	}
	return folder, "", errors.New("该邮件的免 VPN 通道编号尚未确认，请同步完整收件人后重试")
}

// easWriteReport 记录一次 EAS 状态回写的结果：healed 表示已实际尝试过状态码 6/8 自愈（目录映射/ServerId 重定位）。
type easWriteReport struct {
	healed bool
}

// easItemWriteWithSelfHeal 通过外网 EAS 通道回写单封邮件的幂等状态（已读/星标/分类标签等），
// 失败时做完全部自愈尝试并返回错误，绝不把失败当成功。只用于幂等状态回写，不用于发信/回复等有重复投递风险的操作。
func (s *MailService) easItemWriteWithSelfHeal(
	ctx context.Context,
	store *MailStore,
	acc Account,
	easSecret AccountSecret,
	folder Folder,
	summary MessageSummary,
	easMsgID string,
	write func(c context.Context, folderRemoteID, syncKey, itemRemoteID string, onPolicyUpdated func(string)) (string, error),
) error {
	_, err := s.easItemWriteWithSelfHealResult(ctx, store, acc, easSecret, folder, summary, easMsgID, write)
	return err
}

// easItemWriteWithSelfHealResult 同 easItemWriteWithSelfHeal，并额外返回自愈是否已尝试，便于上层给出准确提示。
// 每次回写复用目录持久化的有效 eas_sync_key（严禁发 SyncKey=0 清空服务端 IdMapping），并在成功后推进落库。
// 当本地尚无有效 SyncKey 或命中状态码 3/6/8/12 时的自愈顺序：
//  1. 必要时按 FolderSync 刷新目录映射（CollectionId 变化后直接用新 CollectionId 重建 SyncState）；
//  2. 按 SyncKey=0 重同步该目录以建立有效 SyncState（freshSK），直接复用 freshSK 并用本次响应按内容指纹重定位 ServerId 后重试。
//
// 两条合法路径都定位不到该邮件时，保留原始状态码错误如实上报：AirSync Sync/Change 只接受真实 CollectionId +
// 有效 SyncKey + 目录内 ServerId，Search 换来的 LongId 不能用于 Sync 回写，绝不为此发起协议上必然失败的请求。
func (s *MailService) easItemWriteWithSelfHealResult(
	ctx context.Context,
	store *MailStore,
	acc Account,
	easSecret AccountSecret,
	folder Folder,
	summary MessageSummary,
	easMsgID string,
	write func(c context.Context, folderRemoteID, syncKey, itemRemoteID string, onPolicyUpdated func(string)) (string, error),
) (easWriteReport, error) {
	unlock := s.lockEASFolderOp(acc.ID, folder.ID)
	defer unlock()

	updater := s.makeEASPolicyUpdater(acc.ID, easSecret)
	// 在目录锁内重新校验最新目录、代次、待核表与 ServerId，杜绝锁外旧 ServerId 混配并发推进的新 SyncKey
	curFolder, curEASID, tErr := store.currentEASTarget(acc.ID, summary)
	if tErr != nil {
		return easWriteReport{}, tErr
	}
	if curFolder.ID != folder.ID {
		return easWriteReport{}, errors.New("邮件所属目录已变化，请刷新后重试")
	}
	folder = curFolder
	fldEASID := easFolderRemoteID(folder)
	if fldEASID == "" {
		return easWriteReport{}, errors.New("EAS 目录映射缺失，请先同步账号后重试")
	}
	syncKey := strings.TrimSpace(folder.EASSyncKey)
	if syncKey == "0" {
		syncKey = ""
	}
	// 兼容老库升级平滑迁移：若 eas_sync_key 尚为空，则尝试复用已存的 EAS 翻页游标中的 SyncKey
	if syncKey == "" {
		if k, _, _, ok := parseEASCursorKey(folder.NextCursor); ok && k != "" && k != "0" {
			syncKey = k
		}
	}
	if curEASID != "" {
		easMsgID = curEASID
	}
	commitSyncKey := func(usedSK, nextSK string) {
		nextSK = strings.TrimSpace(nextSK)
		if nextSK == "" || nextSK == "0" {
			return
		}
		_ = store.UpdateFolderEASSyncKey(folder.ID, fldEASID, nextSK)
		_ = store.AdvanceFolderEASCursor(folder.ID, usedSK, nextSK)
	}
	resolveRelocatedID := func(pageMsgs []MessageSummary) string {
		newEASID := matchEASRefreshedSummary(pageMsgs, summary)
		if newEASID == "" {
			return ""
		}
		// 无论重同步前 curEASID 是否为空，阶段 2 刷新后都必须重新核验冲突与待核表，防串写
		if store.HasConflictingEASRemoteID(acc.ID, folder.ID, newEASID, summary.ID) || len(store.GetPendingEASRemoteIDs(acc.ID, folder.ID, summary)) > 0 {
			return ""
		}
		if strings.TrimSpace(summary.EASRemoteID) == "" {
			_ = store.BindMessageEASRemoteID(summary.ID, newEASID)
		}
		return newEASID
	}

	// 本地尚无有效目录 SyncKey 或当前映射已被并发重同步清空/处于待核冲突态：
	// 先执行一次完整建链同步（0 -> sk_init -> 内容拉取 -> freshSK），并按内容指纹重定位 ServerId 后再直接复用 freshSK 回写。
	bootstrapped := false
	if syncKey == "" || curEASID == "" {
		bootstrapped = true
		report := easWriteReport{healed: true}
		pageMsgs, freshSK, pErr := s.syncEASFolderFirstPageLocked(ctx, store, acc, easSecret, folder, fldEASID)
		if pErr != nil && (isEASStaleServerIDError(pErr) || isEASFolderHierarchyChangedError(pErr)) {
			if refreshedFolder, ok := s.refreshEASFolderMapping(ctx, store, acc, easSecret, folder); ok {
				if newFldID := easFolderRemoteID(refreshedFolder); newFldID != "" && (newFldID != fldEASID || isEASFolderHierarchyChangedError(pErr)) {
					folder, fldEASID = refreshedFolder, newFldID
					pageMsgs, freshSK, pErr = s.syncEASFolderFirstPageLocked(ctx, store, acc, easSecret, folder, fldEASID)
				}
			}
		}
		if pErr != nil {
			return report, pErr
		}
		if freshSK == "" || freshSK == "0" {
			return report, errors.New("无法建立有效的 EAS 目录同步状态")
		}
		syncKey = freshSK
		newEASID := resolveRelocatedID(pageMsgs)
		if newEASID == "" {
			return report, &easWriteStatusError{Status: "8"}
		}
		easMsgID = newEASID
	}

	nextSK, wErr := write(ctx, fldEASID, syncKey, easMsgID, updater)
	if wErr == nil {
		commitSyncKey(syncKey, nextSK)
		if bootstrapped {
			return easWriteReport{healed: true}, nil
		}
		return easWriteReport{}, nil
	}
	if !isEASStaleServerIDError(wErr) && !isEASInvalidSyncKeyError(wErr) && !isEASFolderHierarchyChangedError(wErr) {
		return easWriteReport{}, wErr
	}
	if isEASInvalidSyncKeyError(wErr) {
		_ = store.UpdateFolderEASSyncKey(folder.ID, fldEASID, "")
		_ = store.ClearFolderEASCursorIfMatching(folder.ID, syncKey)
	}
	// 刚完成建链与指纹重定位后仍报状态码 3/6/8（且非目录结构变更 12）时，不再重复发第二轮 SyncKey=0
	if bootstrapped && !isEASFolderHierarchyChangedError(wErr) {
		return easWriteReport{healed: true}, wErr
	}

	report := easWriteReport{healed: true}
	lastErr := wErr
	// 阶段 1：目录映射可能已过期（Status 6/8/12），先用 FolderSync 刷新 CollectionId；
	// 刷新后不拿旧目录的 SyncKey 去试新目录，直接进入阶段 2 重建有效 SyncState。
	if isEASStaleServerIDError(wErr) || isEASFolderHierarchyChangedError(wErr) {
		if refreshedFolder, ok := s.refreshEASFolderMapping(ctx, store, acc, easSecret, folder); ok {
			if newFldID := easFolderRemoteID(refreshedFolder); newFldID != "" && newFldID != fldEASID {
				folder, fldEASID = refreshedFolder, newFldID
			}
		}
	}
	// 阶段 2：重建有效目录 SyncState（保留 freshSK），按内容指纹重定位 ServerId 后直接携 freshSK 重试一次
	if pageMsgs, freshSK, pErr := s.syncEASFolderFirstPageLocked(ctx, store, acc, easSecret, folder, fldEASID); pErr == nil && freshSK != "" && freshSK != "0" && len(pageMsgs) > 0 {
		// 只看本次重同步的响应：本地映射可能已被并发清理，不能依赖入库后再读
		if newEASID := resolveRelocatedID(pageMsgs); newEASID != "" {
			if rNextSK, rErr := write(ctx, fldEASID, freshSK, newEASID, updater); rErr == nil {
				commitSyncKey(freshSK, rNextSK)
				return report, nil
			} else {
				lastErr = rErr
			}
		}
	}
	return report, lastErr
}

// refreshEASFolderMapping 按 FolderSync 刷新该账号目录映射，返回刷新后该目录的本地记录。
// 加锁串行化，避免同期多次自愈重复拉取目录树。
func (s *MailService) refreshEASFolderMapping(ctx context.Context, store *MailStore, acc Account, easSecret AccountSecret, folder Folder) (Folder, bool) {
	s.easFolderSyncMu.Lock()
	defer s.easFolderSyncMu.Unlock()
	fList, err := s.getEASClient().ListFolders(ctx, acc.ID, easEndpointForAccount(acc), easSecret.Username, easSecret.Password, easSecret.DeviceID, easSecret.ProtocolVersion, easSecret.PolicyKey, s.makeEASPolicyUpdater(acc.ID, easSecret))
	if err != nil {
		return Folder{}, false
	}
	if _, uErr := store.UpsertFoldersDual(acc.ID, fList, true); uErr != nil {
		return Folder{}, false
	}
	refreshed, gErr := store.GetFolder(folder.ID)
	if gErr != nil {
		return Folder{}, false
	}
	return refreshed, true
}

// matchEASRefreshedSummary 在目录重同步的响应里按内容指纹定位本地邮件（不信任可能已顺延/复用的 ServerId），
// 返回匹配到的 ServerId；多个候选同时命中时视为无法确认归属，返回空串，避免把状态写到别的邮件上。
func matchEASRefreshedSummary(refreshed []MessageSummary, target MessageSummary) string {
	var hit string
	for _, cand := range refreshed {
		sid := strings.TrimSpace(cand.RemoteID)
		if sid == "" || !easSummaryMatchesFingerprint(cand, target) {
			continue
		}
		if hit != "" && hit != sid {
			return ""
		}
		hit = sid
	}
	return hit
}

var (
	errEASFetchedBodyMismatch   = errors.New("EAS 返回的邮件内容与本地摘要不一致，已拒绝写入正文/附件缓存")
	errEASFetchedBodyUnverified = errors.New("无法确认 EAS 返回邮件与本地摘要的归属关系")
)

// findEASServerIDByFreshSync 刷新目录首页快照后直接按原本地 ID 读取事务确认后的唯一 ServerId，
// 绝不再拿宽松指纹在响应里猜首个匹配。若仍未绑定或存在映射冲突则视为无法确认，避免串信写入缓存。
func (s *MailService) findEASServerIDByFreshSync(
	ctx context.Context,
	store *MailStore,
	acc Account,
	easSecret AccountSecret,
	folder Folder,
	summary MessageSummary,
) (string, bool, error) {
	if _, err := s.syncEASFolderFirstPage(ctx, store, acc, easSecret, folder, easFolderRemoteID(folder)); err != nil {
		return "", false, err
	}
	current, sid, err := store.currentEASTarget(acc.ID, summary)
	if err != nil {
		return "", false, err
	}
	if current.ID != folder.ID || easFolderRemoteID(current) != easFolderRemoteID(folder) {
		return "", false, errors.New("同步期间目录已变化")
	}
	return sid, sid != "", nil
}

// verifyEASBodyForTarget 统一用于直接拉取、待核验探测、Search LongId 与落缓存前校验：
// 当同目录存在歧义兄弟（包括同指纹多封或待核验候选）时，绝不能仅凭弱字段（主题/发件人/时间/共享 Cc）放行 Matched，
// 必须同时证明正匹配目标且可排除所有其他歧义兄弟。
func verifyEASBodyForTarget(store *MailStore, summary MessageSummary, res RemoteBodyResult, trustedBySearch bool) (verified bool, mismatch bool) {
	store.mu.Lock()
	defer store.mu.Unlock()
	status, _ := checkEASResponse(store.db, summary, res, trustedBySearch)
	return status == easOwnershipMatched, status == easOwnershipMismatch
}

func checkEASResponse(q mailReader, summary MessageSummary, res RemoteBodyResult, trustedBySearch bool) (easOwnershipStatus, bool) {
	status := checkFetchedBodyOwnership(summary, res, trustedBySearch)
	if status == easOwnershipMismatch {
		return status, false
	}
	ambiguous, unexcluded, err := checkBodyCandidates(q, summary, &res)
	if err != nil {
		return easOwnershipMismatch, true
	}
	if !ambiguous {
		return status, false
	}
	if unexcluded || !hasDistinctiveEASProof(summary, res) {
		return easOwnershipUnknown, true
	}
	return easOwnershipMatched, true
}

// fetchEASBodyDirect 按 ServerId 拉取正文并在返回前校验内容归属；
// 多候选歧义存在时必须通过强证据（排除全部歧义兄弟）才允许直接返回，否则必须刷新核验并禁止无证明放行。
func (s *MailService) fetchEASBodyDirect(
	ctx context.Context,
	store *MailStore,
	acc Account,
	easSecret AccountSecret,
	folder Folder,
	easID string,
	summary MessageSummary,
	allowConfirm bool,
) (RemoteBodyResult, error) {
	endpoint := easEndpointForAccount(acc)
	updater := s.makeEASPolicyUpdater(acc.ID, easSecret)
	res, err := s.getEASClient().FetchMessageBody(ctx, endpoint, easSecret.Username, easSecret.Password, easSecret.DeviceID, easSecret.ProtocolVersion, easSecret.PolicyKey, easFolderRemoteID(folder), summary.ID, easID, updater)
	if err != nil {
		return RemoteBodyResult{}, err
	}
	verified, mismatch := verifyEASBodyForTarget(store, summary, res, false)
	if mismatch {
		return RemoteBodyResult{}, errEASFetchedBodyMismatch
	}
	if verified {
		return res, nil
	}
	ambiguous := store.HasAmbiguousFingerprintSibling(summary.AccountID, summary.FolderID, summary)
	if !allowConfirm {
		if ambiguous || store.HasConflictingEASRemoteID(summary.AccountID, summary.FolderID, easID, summary.ID) {
			return RemoteBodyResult{}, errEASFetchedBodyUnverified
		}
		if refreshed, gErr := store.GetMessageSummary(summary.ID); gErr != nil || easMessageRemoteID(refreshed) == "" || easMessageRemoteID(refreshed) != strings.TrimSpace(easID) {
			return RemoteBodyResult{}, errEASFetchedBodyUnverified
		}
		return res, nil
	}
	freshID, found, cErr := s.findEASServerIDByFreshSync(ctx, store, acc, easSecret, folder, summary)
	if cErr != nil {
		return RemoteBodyResult{}, fmt.Errorf("%w：%v", errEASFetchedBodyUnverified, cErr)
	}
	if found {
		updatedSummary := summary
		if ref, gErr := store.GetMessageSummary(summary.ID); gErr == nil {
			updatedSummary = ref
		}
		if freshID == strings.TrimSpace(easID) {
			if okAfter, _ := verifyEASBodyForTarget(store, updatedSummary, res, false); okAfter {
				return res, nil
			}
			if !store.HasAmbiguousFingerprintSibling(updatedSummary.AccountID, updatedSummary.FolderID, updatedSummary) {
				return res, nil
			}
			return RemoteBodyResult{}, errEASFetchedBodyUnverified
		}
		// 当前 ServerId 已变化且原本地 ID 已重新获得确定绑定，改用新 ServerId 重取并再次校验归属
		return s.fetchEASBodyDirect(ctx, store, acc, easSecret, folder, freshID, updatedSummary, false)
	}
	return RemoteBodyResult{}, errEASFetchedBodyUnverified
}

func hasDistinctiveEASProof(summary MessageSummary, res RemoteBodyResult) bool {
	sumMID := normalizeMessageID(summary.InternetMessageID)
	resMID := normalizeMessageID(res.InternetMessageID)
	if sumMID != "" && resMID != "" && sumMID == resMID {
		return true
	}
	if sharesRecipientAddress(summary.To, res.To) || sharesRecipientAddress(summary.Cc, res.Cc) {
		return true
	}
	return strings.TrimSpace(summary.BodyPreview) != "" && textContainsBodyPreview(res.BodyText, res.BodyHTML, summary.BodyPreview)
}

func (s *MailService) probePendingEASBody(
	ctx context.Context,
	store *MailStore,
	acc Account,
	easSecret AccountSecret,
	folder Folder,
	summary MessageSummary,
) (RemoteBodyResult, bool) {
	pendingCands := store.GetPendingEASRemoteIDs(summary.AccountID, summary.FolderID, summary)
	if len(pendingCands) == 0 {
		return RemoteBodyResult{}, false
	}
	endpoint := easEndpointForAccount(acc)
	updater := s.makeEASPolicyUpdater(acc.ID, easSecret)
	fldRemote := easFolderRemoteID(folder)
	for _, cand := range pendingCands {
		res, err := s.getEASClient().FetchMessageBody(ctx, endpoint, easSecret.Username, easSecret.Password, easSecret.DeviceID, easSecret.ProtocolVersion, easSecret.PolicyKey, fldRemote, summary.ID, cand.EASRemoteID, updater)
		if err != nil {
			continue
		}
		if verified, _ := verifyEASBodyForTarget(store, summary, res, false); verified {
			if cErr := store.ConfirmPendingEASRemoteID(summary.ID, cand); cErr == nil {
				return res, true
			}
			// 并发重刷或移动导致候选失效：回滚事务、放弃确认并重读最新状态后退出本次旧候选探测
			_, _ = store.GetMessageSummary(summary.ID)
			return RemoteBodyResult{}, false
		}
	}
	return RemoteBodyResult{}, false
}

// fetchEASMessageBodyWithSelfHeal 拉取 EAS 正文：写缓存前校验返回内容归属，
// 命中状态码 6/8（过期 ServerId）、内容归属不符或映射冲突时自动刷新目录映射、核验待确认候选或通过 Search LongId 自愈重试，绝不把错项正文挂到本地邮件。
func (s *MailService) fetchEASMessageBodyWithSelfHeal(
	ctx context.Context,
	store *MailStore,
	acc Account,
	easSecret AccountSecret,
	summary MessageSummary,
) (RemoteBodyResult, error) {
	folder, easMsgID, resolveErr := s.resolveEASMessageTarget(ctx, store, acc, easSecret, summary)
	if resolveErr == nil {
		res, err := s.fetchEASBodyDirect(ctx, store, acc, easSecret, folder, easMsgID, summary, true)
		if err == nil {
			return res, nil
		}
		staleStatus := strings.Contains(err.Error(), "状态码 6") || strings.Contains(err.Error(), "状态码 8")
		ownershipErr := errors.Is(err, errEASFetchedBodyMismatch) || errors.Is(err, errEASFetchedBodyUnverified)
		if !staleStatus && !ownershipErr {
			return RemoteBodyResult{}, err
		}
		lastErr := err
		if ownershipErr {
			_ = store.ClearMessageEASRemoteID(summary.ID, easMsgID)
		}
		// 状态码 6/8 或归属不符：刷新该目录映射后按新 ServerId 重试，若存在多候选缺 To 歧义则通过详情核验候选集
		if msgs, pErr := s.syncEASFolderFirstPage(ctx, store, acc, easSecret, folder, easFolderRemoteID(folder)); pErr == nil && len(msgs) > 0 {
			if refreshed, gErr := store.GetMessageSummary(summary.ID); gErr == nil && refreshed.AccountID == acc.ID && refreshed.FolderID == folder.ID {
				if newEASID := easMessageRemoteID(refreshed); newEASID != "" && newEASID != easMsgID {
					if res2, err2 := s.fetchEASBodyDirect(ctx, store, acc, easSecret, folder, newEASID, refreshed, false); err2 == nil {
						return res2, nil
					} else {
						if errors.Is(err2, errEASFetchedBodyMismatch) || errors.Is(err2, errEASFetchedBodyUnverified) {
							_ = store.ClearMessageEASRemoteID(summary.ID, newEASID)
						}
						lastErr = err2
					}
				} else if resProbe, ok := s.probePendingEASBody(ctx, store, acc, easSecret, folder, refreshed); ok {
					return resProbe, nil
				}
			}
		}
		// 仍未定位（例如超出 30 天时间窗的历史邮件）：通过 Search(Mailbox) 换取持久 LongId 再拉正文并校验归属
		if res3, ok := s.tryFetchEASBodyViaSearchLongID(ctx, store, acc, easSecret, summary); ok {
			return res3, nil
		}
		return RemoteBodyResult{}, lastErr
	}
	if folder.ID != "" {
		if resProbe, ok := s.probePendingEASBody(ctx, store, acc, easSecret, folder, summary); ok {
			return resProbe, nil
		}
	}
	// 初始解析未找到可用 eas_remote_id（缺失或冲突）时也尝试 Search LongId 兜底
	if res3, ok := s.tryFetchEASBodyViaSearchLongID(ctx, store, acc, easSecret, summary); ok {
		return res3, nil
	}
	return RemoteBodyResult{}, resolveErr
}

func (s *MailService) tryFetchEASBodyViaSearchLongID(
	ctx context.Context,
	store *MailStore,
	acc Account,
	easSecret AccountSecret,
	summary MessageSummary,
) (RemoteBodyResult, bool) {
	q := strings.TrimSpace(summary.Subject)
	if q == "" {
		return RemoteBodyResult{}, false
	}
	endpoint := easEndpointForAccount(acc)
	updater := s.makeEASPolicyUpdater(acc.ID, easSecret)
	hits, err := s.getEASClient().SearchMessages(ctx, acc.ID, summary.FolderID, endpoint, easSecret.Username, easSecret.Password, easSecret.DeviceID, easSecret.ProtocolVersion, easSecret.PolicyKey, q, 10, updater)
	if err != nil || len(hits) == 0 {
		return RemoteBodyResult{}, false
	}
	wantGUID := summary.ConversationGUID
	if wantGUID == "" {
		wantGUID = extractConversationGUID(summary.ConversationID)
	}
	for _, h := range hits {
		candMID := normalizeMessageID(h.InternetMessageID)
		sumMID := normalizeMessageID(summary.InternetMessageID)
		if candMID != "" && sumMID != "" && candMID != sumMID {
			continue // 双方都有 RFC 5322 Message-ID 且不一致，直接排除
		}
		hGUID := extractConversationGUID(h.ConversationID)
		diff := h.ReceivedAt - summary.ReceivedAt
		if diff < 0 {
			diff = -diff
		}
		matched := easSummaryMatchesFingerprint(h, summary) ||
			((sumMID == "" || candMID == "") &&
				((wantGUID != "" && hGUID == wantGUID && diff <= 5000) ||
					(diff <= 3000 && strings.EqualFold(h.SenderEmail, summary.SenderEmail) && strings.TrimSpace(h.Subject) == q)))
		if !matched || strings.TrimSpace(h.RemoteID) == "" {
			continue
		}
		// LongId 模式传空 folderRemoteID
		if res, bErr := s.getEASClient().FetchMessageBody(ctx, endpoint, easSecret.Username, easSecret.Password, easSecret.DeviceID, easSecret.ProtocolVersion, easSecret.PolicyKey, "", summary.ID, h.RemoteID, updater); bErr == nil {
			if verified, _ := verifyEASBodyForTarget(store, summary, res, true); !verified {
				continue
			}
			return res, true
		}
	}
	return RemoteBodyResult{}, false
}

func ensureSubjectPrefix(subject, prefix string) string {
	s := strings.TrimSpace(subject)
	p := strings.TrimSpace(prefix)
	if s == "" {
		return p
	}
	if strings.HasPrefix(strings.ToLower(s), strings.ToLower(p)) {
		return s
	}
	return prefix + s
}

func buildEASReplyRecipients(selfEmail string, summary MessageSummary, replyAll bool, explicitTo, explicitCc []string) ([]string, []string) {
	to := append([]string(nil), explicitTo...)
	cc := append([]string(nil), explicitCc...)
	if len(to) == 0 && strings.TrimSpace(summary.SenderEmail) != "" {
		to = append(to, strings.TrimSpace(summary.SenderEmail))
	}
	if replyAll && len(explicitTo) == 0 && len(explicitCc) == 0 {
		seen := make(map[string]struct{}, len(to)+4)
		if self := strings.ToLower(strings.TrimSpace(selfEmail)); self != "" {
			seen[self] = struct{}{}
		}
		for _, addr := range to {
			seen[strings.ToLower(strings.TrimSpace(addr))] = struct{}{}
		}
		for _, r := range summary.To {
			e := strings.TrimSpace(r.Email)
			if e == "" {
				continue
			}
			k := strings.ToLower(e)
			if _, ok := seen[k]; !ok {
				seen[k] = struct{}{}
				cc = append(cc, e)
			}
		}
		for _, r := range summary.Cc {
			e := strings.TrimSpace(r.Email)
			if e == "" {
				continue
			}
			k := strings.ToLower(e)
			if _, ok := seen[k]; !ok {
				seen[k] = struct{}{}
				cc = append(cc, e)
			}
		}
	}
	return to, cc
}

func (s *MailService) findDeletedFolderID(store *MailStore, accountID string) string {
	folders, err := store.ListFolders(accountID)
	if err != nil {
		return ""
	}
	for _, f := range folders {
		if f.FolderType == "deleted" {
			return f.ID
		}
	}
	return ""
}

func (s *MailService) findDeletedFolderRemoteID(store *MailStore, accountID string, useEASField bool) string {
	folders, err := store.ListFolders(accountID)
	if err != nil {
		return ""
	}
	for _, f := range folders {
		if f.FolderType == "deleted" {
			if useEASField {
				return easFolderRemoteID(f)
			}
			return f.RemoteID
		}
	}
	return ""
}
