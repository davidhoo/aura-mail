package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/egoist/mygo"
)

const (
	maxSingleAttachmentBytes = 20 << 20 // 20 MB
	maxTotalAttachmentBytes  = 25 << 20 // 25 MB
	maxInlineImageBytes      = 3 << 20  // 3 MB 邮件收件阅读内嵌图片自动加载上限
	maxPastedImageBytes      = 10 << 20 // 10 MB 粘贴或插入撰写截图上限
)

// SyncProgress 向前端广播同步进度事件。
var SyncProgress = mygo.NewEvent[SyncProgressEvent]("mail:sync-progress")

// MailUpdated 在后台静默轮询发现新邮件时通知前端无感刷新。
var MailUpdated = mygo.NewEvent[string]("mail:updated")

// MailService 是暴露给前端的统一邮件核心引擎（四层按需缓存 + 钥匙串凭据隔离 + 软删除保护）。
type MailService struct {
	mu                      sync.Mutex
	store                   *MailStore
	creds                   *CredentialStore
	graphClient             *GraphClient
	ewsClient               *EWSClient
	easClient               *EASClient
	imapClient              *IMAPClient
	smtpClient              *SMTPClient
	imapOnce                sync.Once
	imapBG                  sync.WaitGroup // 发信后的后台善后（已发送副本、原邮件标记）
	imapBGCtx               context.Context
	imapBGCancel            context.CancelFunc
	imapSyncMu              sync.Mutex
	imapAccountMu           map[string]*sync.Mutex // 按账号串行化 IMAP 收件箱同步，防 IDLE 与轮询并发重入
	aiHTTPClient            *http.Client
	aiGuardMu               sync.Mutex
	aiGuardedClient         *http.Client
	aiBreakerMu             sync.Mutex // 保护下列熔断/退避状态（Issue #41）
	aiBreaker               *aiBreaker // 决策服务「邮件智能分类」熔断器
	aiBreakerKey            string     // aiBreaker 对应的「地址|模型」，配置变更后自动重建
	aiLLMBreaker            *aiBreaker // 阅读与写信助手的连接类失败退避（轻量）
	aiLLMKey                string     // aiLLMBreaker 对应的地址
	mailTranslationMu       sync.Mutex
	mailTranslations        map[string]MailTranslation // 本次运行的阅读译文，不落库、不写回服务器
	autoDecisionMu          sync.Mutex                 // 单飞：同一时间只允许一个自动分流任务
	aiDecisionSkipLogAt     time.Time                  // 最近一次输出「熔断跳过自动分流」日志的时间
	autoUnavailable         bool                       // 最近一次广播的 AI 可用性状态，状态不变不重复广播
	autoUnavailableScope    string                     // 最近一次广播的不可用服务（decision / llm）
	transportMu             sync.RWMutex
	transportState          map[string]*ewsFallbackState
	easFolderSyncMu         sync.Mutex             // 串行化 EAS FolderSync 目录映射刷新，避免同期多次自愈重复拉取目录树
	easFolderOpMu           sync.Mutex             // 保护 easFolderOpLocks map
	easFolderOpLocks        map[string]*sync.Mutex // 按 (accountID, folderID) 串行化 EAS AirSync:Sync 读写，锁序：folderOpLock -> easFolderSyncMu
	outboxFlushMu           sync.Mutex             // 保护 outboxFlushLocks map
	outboxFlushLocks        map[string]*sync.Mutex // 按 accountID 串行化状态写回重试队列消费（最外层锁）
	statusWriteMu           sync.Mutex             // 保护 statusWriteLocks map
	statusWriteLocks        map[string]*sync.Mutex // 按 (messageID, field) 串行化单邮件单字段写回
	outboxNowFn             func() time.Time       // 可选时间源（默认 time.Now），便于单测确定性验证退避
	pushMu                  sync.RWMutex
	pushWorkers             map[string]*pushWorkerHandle
	bgStopCh                chan struct{}
	bgCancel                context.CancelFunc
	bgWG                    sync.WaitGroup
	bgStarted               bool
	bgPollMu                sync.Mutex // 串行化后台轮询与手动立即同步，避免重复计数
	desktopReady            atomic.Bool
	notificationClicks      notificationClickBridge
	mainWindowCommands      mainWindowCommandBridge
	menuBarHookMu           sync.RWMutex
	menuBarSyncHook         func()
	menuBarOpenMainHook     func(action, messageID string)
	menuBarHideHook         func()
	menuBarOverviewMu       sync.Mutex // 统一串行化手动与自动 AI 概览刷新，避免后写覆盖先写
	menuBarOverviewAutoMu   sync.Mutex
	menuBarOverviewLastAuto time.Time
	menuBarBadParseFP       string    // 最近一次返回非法 JSON 的指纹（短时负缓存防重复消耗 Token）
	menuBarBadParseUntil    time.Time // 非法 JSON 负缓存到期时间
	menuBarNowFn            func() time.Time
	mcpInitOnce             sync.Once
	mcpRuntime              *mcpServerRuntime
}

func newMailService() *MailService {
	return &MailService{
		creds:       newKeychainCredentialStore(),
		graphClient: newGraphClient(defaultExchangeHTTPClient()),
		ewsClient:   newEWSClient(nil),
		easClient:   newEASClient(defaultExchangeHTTPClient()),
		imapClient:  newIMAPClient(),
		smtpClient:  newSMTPClient(),
	}
}

// EnableDesktopIntegration 在桌面主循环就绪后启用 macOS Dock 未读红点与系统通知联动。
func (s *MailService) EnableDesktopIntegration() {
	s.desktopReady.Store(true)
	// 启动时先对旧库中历史遗留的未读计数漂移做一次自愈，再刷新 Dock 红点
	s.healStoredUnreadCountsOnStartup()
	s.RefreshDockBadge()
}

// NotificationClickReady 由主窗口前端在挂载并订阅通知点击事件后调用，返回启动期间暂存的待打开邮件 ID。
func (s *MailService) NotificationClickReady() string {
	return s.notificationClicks.markReady()
}

// LocateMessage 按邮件 ID 查找本地摘要与所在文件夹，供点击新邮件通知后定位并打开目标邮件。
func (s *MailService) LocateMessage(messageID string) (MessageLocation, error) {
	messageID = strings.TrimSpace(messageID)
	if messageID == "" {
		return MessageLocation{}, errors.New("该邮件可能已被删除或移出本地缓存")
	}
	store, err := s.ensureStore()
	if err != nil {
		return MessageLocation{}, err
	}
	summary, err := store.GetMessageSummary(messageID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return MessageLocation{}, errors.New("该邮件可能已被删除或移出本地缓存")
		}
		return MessageLocation{}, err
	}
	folder, err := store.GetFolder(summary.FolderID)
	if err != nil {
		folder = Folder{ID: summary.FolderID, AccountID: summary.AccountID}
	}
	return MessageLocation{Message: summary, Folder: folder}, nil
}

func formatDockBadgeLabel(unread int) string {
	if unread <= 0 {
		return ""
	}
	if unread > 999 {
		return "999+"
	}
	return strconv.Itoa(unread)
}

// RefreshDockBadge 按所有活跃账号收件箱未读数实时刷新 macOS Dock 图标红点，并联动更新顶部菜单栏徽标。
func (s *MailService) RefreshDockBadge() {
	if !s.desktopReady.Load() {
		return
	}
	store, err := s.ensureStore()
	if err != nil {
		return
	}
	label := formatDockBadgeLabel(store.GetInboxUnreadCount())
	mygo.App.Dock.SetBadge(label)
	s.notifyMenuBarSync()
}

// setMenuBarHooks 由桌面宿主（menubar.go）在应用就绪后注入菜单栏控制回调。
func (s *MailService) setMenuBarHooks(syncFn func(), openMainFn func(action, messageID string), hideFn func()) {
	s.menuBarHookMu.Lock()
	s.menuBarSyncHook = syncFn
	s.menuBarOpenMainHook = openMainFn
	s.menuBarHideHook = hideFn
	s.menuBarHookMu.Unlock()
}

func (s *MailService) notifyMenuBarSync() {
	s.menuBarHookMu.RLock()
	fn := s.menuBarSyncHook
	s.menuBarHookMu.RUnlock()
	if fn != nil {
		fn()
	}
}

// GetMenuBarSettings 返回 macOS 顶部菜单栏与后台常驻偏好。
func (s *MailService) GetMenuBarSettings() (MenuBarSettings, error) {
	store, err := s.ensureStore()
	if err != nil {
		return MenuBarSettings{}, err
	}
	settings := store.GetMenuBarSettings()
	if s.desktopReady.Load() {
		settings.OpenAtLogin = mygo.App.OpenAtLogin()
	}
	return settings, nil
}

// UpdateMenuBarSettings 更新 macOS 顶部菜单栏与后台常驻偏好，并立即刷新状态栏图标与徽标。
func (s *MailService) UpdateMenuBarSettings(settings MenuBarSettings) (MenuBarSettings, error) {
	store, err := s.ensureStore()
	if err != nil {
		return MenuBarSettings{}, err
	}
	saved, err := store.SaveMenuBarSettings(settings)
	if err != nil {
		return MenuBarSettings{}, err
	}
	if s.desktopReady.Load() {
		if loginErr := mygo.App.SetOpenAtLogin(saved.OpenAtLogin); loginErr != nil {
			// 未打包开发态下系统登录项可能不可用，记录但不阻断其余菜单栏设置生效
			log.Printf("menubar: 同步开机自启设置失败（已保留其余偏好）: %v", loginErr)
		}
		saved.OpenAtLogin = mygo.App.OpenAtLogin()
	}
	s.notifyMenuBarSync()
	return saved, nil
}

// OpenMainWindowFromMenuBar 供菜单栏面板隐藏 Popover、唤醒主窗口并派发目标动作。
func (s *MailService) OpenMainWindowFromMenuBar(action, messageID string) {
	s.menuBarHookMu.RLock()
	fn := s.menuBarOpenMainHook
	s.menuBarHookMu.RUnlock()
	if fn != nil {
		fn(strings.TrimSpace(action), strings.TrimSpace(messageID))
	}
}

// TriggerBackgroundSyncNow 立即执行一轮轻量增量同步并刷新菜单栏状态与角标。
func (s *MailService) TriggerBackgroundSyncNow() {
	store, err := s.ensureStore()
	if err != nil {
		return
	}
	s.runBackgroundPollOnce(store.GetSyncSettings())
	s.notifyMenuBarSync()
	_ = MenuBarUpdated.Broadcast("manual-sync")
}

// HideMenuBarPanel 供菜单栏面板在按 Esc 等场景下收起 Popover。
func (s *MailService) HideMenuBarPanel() {
	s.menuBarHookMu.RLock()
	fn := s.menuBarHideHook
	s.menuBarHookMu.RUnlock()
	if fn != nil {
		fn()
	}
}

// notifyNewMessages 统一发出新邮件系统通知并触发 Dock 红点更新与轻跳提示。
func (s *MailService) notifyNewMessages(newlyArrived []MessageSummary, isPush bool) {
	s.RefreshDockBadge()
	if len(newlyArrived) == 0 || !s.desktopReady.Load() {
		return
	}
	store, err := s.ensureStore()
	if err != nil {
		return
	}
	if !store.GetSyncSettings().EnableNotifications {
		return
	}
	var title, body string
	if len(newlyArrived) == 1 {
		title = strings.TrimSpace(newlyArrived[0].SenderName)
		if title == "" {
			title = newlyArrived[0].SenderEmail
		}
		body = newlyArrived[0].Subject
	} else {
		title = fmt.Sprintf("收到 %d 封新邮件", len(newlyArrived))
		body = fmt.Sprintf("%s：%s", newlyArrived[0].SenderName, newlyArrived[0].Subject)
	}
	subtitle := "Aura Mail"
	if isPush {
		subtitle = "Aura Mail · 实时推送"
	}
	n := mygo.NewNotification(mygo.NotificationOptions{
		ID:       "mail-new-" + newlyArrived[0].ID,
		Title:    title,
		Subtitle: subtitle,
		Body:     body,
		Group:    "aura-mail-inbox",
	})
	_ = n.Show()
	// 新邮件到达时轻跳一次 Dock 图标提醒（非强制持续跳动）
	mygo.App.Dock.Bounce(false)
}

func (s *MailService) getEASClient() *EASClient {
	if s.easClient == nil {
		s.easClient = newEASClient(defaultExchangeHTTPClient())
	}
	return s.easClient
}

func (s *MailService) makeEASPolicyUpdater(accountID string, secret AccountSecret) func(string) {
	return func(newPolicyKey string) {
		if strings.TrimSpace(newPolicyKey) == "" || newPolicyKey == secret.PolicyKey {
			return
		}
		secret.PolicyKey = newPolicyKey
		_ = s.creds.SaveAccountSecret(accountID, secret)
	}
}

func (s *MailService) ensureStore() (*MailStore, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.store != nil {
		return s.store, nil
	}
	dir, err := mygo.App.Path(mygo.PathUserData)
	if err != nil {
		return nil, fmt.Errorf("获取应用数据目录失败：%w", err)
	}
	store, err := openMailStore(dir)
	if err != nil {
		return nil, err
	}
	s.mergeDuplicateEASAccountsOnce(store)
	s.store = store
	return s.store, nil
}

func (s *MailService) Close() error {
	s.stopMCPServer()
	s.mu.Lock()
	var pollCancel context.CancelFunc
	if s.bgStopCh != nil {
		close(s.bgStopCh)
		s.bgStopCh = nil
		s.bgStarted = false
	}
	if s.bgCancel != nil {
		pollCancel = s.bgCancel
		s.bgCancel = nil
	}
	bgCancel := s.imapBGCancel
	s.imapBGCancel = nil
	s.imapBGCtx = nil
	s.mu.Unlock()
	if pollCancel != nil {
		pollCancel()
	}
	if bgCancel != nil {
		bgCancel()
	}
	s.stopAllPushWorkers()
	s.bgWG.Wait()
	s.imapBG.Wait()
	if s.imapClient != nil {
		s.imapClient.CloseAll()
	}
	s.mu.Lock()
	store := s.store
	s.store = nil
	s.mu.Unlock()
	if store == nil {
		return nil
	}
	return store.Close()
}

// healExchangeAccountUnreadCounts 对 Exchange EWS/EAS 账号（含双通道）按本地实际未读自愈文件夹计数漂移：
// 仅当本地已同步邮件覆盖完整文件夹时修正（见 MailStore.HealFolderUnreadCountIfComplete），本地只覆盖窗口子集时不改动。
// Graph / IMAP 的未读总数来自服务器权威统计（Graph 本地通常只是同步窗口子集，IMAP 直接采用 STATUS 未读数），
// 不做本地重算，避免把服务器未读数改小。folderIDs 为空表示该账号全部文件夹。返回是否发生了修正。
func (s *MailService) healExchangeAccountUnreadCounts(store *MailStore, acc Account, folderIDs ...string) bool {
	if acc.Provider != ProviderExchangeEWS && acc.Provider != ProviderExchangeEAS {
		return false
	}
	healed := false
	if len(folderIDs) > 0 {
		for _, fid := range folderIDs {
			if store.HealFolderUnreadCountIfComplete(fid) {
				healed = true
			}
		}
		return healed
	}
	folders, err := store.ListFolders(acc.ID)
	if err != nil {
		return false
	}
	for _, f := range folders {
		if store.HealFolderUnreadCountIfComplete(f.ID) {
			healed = true
		}
	}
	return healed
}

// healStoredUnreadCountsOnStartup 启动时对本地已覆盖完整的 Exchange EWS/EAS 账号文件夹做一次未读计数自愈，
// 修复旧版本遗留的 folders.unread_count 漂移；发生修正时通知前端刷新。
func (s *MailService) healStoredUnreadCountsOnStartup() {
	store, err := s.ensureStore()
	if err != nil {
		return
	}
	accounts, err := store.ListAccounts()
	if err != nil {
		return
	}
	healed := false
	for _, acc := range accounts {
		if acc.Paused {
			continue
		}
		if s.healExchangeAccountUnreadCounts(store, acc) {
			healed = true
		}
	}
	if healed {
		s.RefreshDockBadge()
		_ = MailUpdated.Broadcast("unread-heal")
	}
}

// StartBackgroundSync 启动轻量后台定时增量同步（受 SyncSettings.AutoSyncMinutes 控制）。
func (s *MailService) StartBackgroundSync() {
	s.mu.Lock()
	if s.bgStarted {
		s.mu.Unlock()
		return
	}
	stopCh := make(chan struct{})
	bgCtx, bgCancel := context.WithCancel(context.Background())
	s.bgStopCh = stopCh
	s.bgCancel = bgCancel
	s.bgStarted = true
	s.mu.Unlock()

	// 为使用 EAS 通道的活跃账号启动秒级实时新邮件推送（Ping 长连接）
	go s.startEASPushSupervisor(stopCh)

	s.bgWG.Add(1)
	go func() {
		defer s.bgWG.Done()
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		lastRun := time.Now()

		for {
			select {
			case <-stopCh:
				return
			case now := <-ticker.C:
				store, err := s.ensureStore()
				if err != nil {
					continue
				}
				settings := store.GetSyncSettings()
				if settings.AutoSyncMinutes <= 0 {
					// 即使关闭了自动轮询，仍轻量检查是否有到期的本地状态写回重试任务
					s.flushDuePendingStatusWritesSafe(bgCtx)
					continue
				}
				if now.Sub(lastRun) < time.Duration(settings.AutoSyncMinutes)*time.Minute {
					s.flushDuePendingStatusWritesSafe(bgCtx)
					continue
				}
				lastRun = now
				s.runBackgroundPollOnceWithContext(bgCtx, settings)
			}
		}
	}()
}

func (s *MailService) runBackgroundPollOnce(settings SyncSettings) {
	s.runBackgroundPollOnceWithContext(context.Background(), settings)
}

func (s *MailService) runBackgroundPollOnceWithContext(parentCtx context.Context, settings SyncSettings) {
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	if !s.bgPollMu.TryLock() {
		return
	}
	defer s.bgPollMu.Unlock()
	store, err := s.ensureStore()
	if err != nil {
		return
	}
	accounts, err := store.ListAccounts()
	if err != nil || len(accounts) == 0 {
		return
	}

	ctx, cancel := context.WithTimeout(parentCtx, 45*time.Second)
	defer cancel()

	var newlyArrived []MessageSummary
	healedAny := false
	for _, acc := range accounts {
		if ctx.Err() != nil {
			break
		}
		if acc.Paused {
			continue
		}
		folders, fErr := store.ListFolders(acc.ID)
		if fErr != nil || len(folders) == 0 {
			continue
		}
		var inbox Folder
		for _, f := range folders {
			if f.FolderType == "inbox" {
				inbox = f
				break
			}
		}
		if inbox.ID == "" {
			continue
		}
		secret, sErr := s.resolveValidSecret(ctx, acc)
		if sErr != nil {
			continue
		}
		_, _, pErr := s.fetchFolderPageDualWithPersist(ctx, acc, secret, inbox, "", 25, func(fetched RemoteMessagePage, fetchedViaEAS bool) error {
			if len(fetched.Messages) > 0 {
				accNewCount := 0
				if shouldUseDualMessageStore(acc, fetchedViaEAS) {
					// 双通道账号必须按合并入库结果判断真正新到的邮件：外网 EAS 收取的邮件在 EWS 再同步时 remote_id 会由 eas: 指纹升级为 EWS ItemId，
					// 按旧 remote_id 预判会把已存在邮件误当新邮件，导致未读数重复累加（2→4）与重复通知。
					inserted, uErr := store.UpsertMessageSummariesDualTracked(fetched.Messages, fetchedViaEAS)
					if uErr == nil {
						for _, m := range inserted {
							if !m.IsRead {
								newlyArrived = append(newlyArrived, m)
								accNewCount++
							}
						}
					}
				} else {
					knownIDs, _ := store.ListFolderRemoteIDs(inbox.ID)
					for _, m := range fetched.Messages {
						checkID := m.RemoteID
						if fetchedViaEAS && m.EASRemoteID != "" {
							checkID = m.EASRemoteID
						}
						if _, exists := knownIDs[checkID]; !exists && !m.IsRead {
							newlyArrived = append(newlyArrived, m)
							accNewCount++
						}
					}
					_ = store.UpsertMessageSummaries(fetched.Messages)
				}
				if acc.Provider == ProviderExchangeEAS || fetchedViaEAS {
					store.RecalculateFolderUnreadCount(inbox.ID)
				} else if accNewCount > 0 && acc.Provider != ProviderIMAP {
					// IMAP 的未读数已在同步对账时按服务器统计直接写入，不再叠加增量
					store.AdjustFolderUnreadDelta(inbox.ID, accNewCount)
				}
			}
			if acc.Provider == ProviderExchangeEAS || fetchedViaEAS {
				_ = store.SyncFolderEASCursorOnFullSync(inbox.ID, easFolderRemoteID(inbox), acc.SyncWindowDays, fetched.NextCursor, fetched.HasMore)
			}
			return nil
		})
		if pErr != nil {
			continue
		}
		// 轮询后自愈历史遗留的未读计数漂移（仅 EWS/EAS 且本地覆盖完整时生效）；收件箱返回空时也执行，避免空文件夹残留脏计数无法修复
		if s.healExchangeAccountUnreadCounts(store, acc, inbox.ID) {
			healedAny = true
		}
		_ = store.UpdateAccountSyncStatus(acc.ID, "idle", "", time.Now().UnixMilli())
		// 仅在轮询剩余超时预算充足时顺带补写，避免挤占后续账号轮询并误计超时失败
		if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) >= 2*time.Second {
			s.flushPendingStatusWrites(ctx, acc.ID)
		}
	}

	if parentCtx.Err() != nil {
		return
	}
	if len(newlyArrived) > 0 {
		_ = MailUpdated.Broadcast("background-sync")
		s.notifyNewMessages(newlyArrived, false)
		// 后台轮询取得新邮件后同样触发 AI 自动分流（受 AutoAnalyzeOnSync 开关控制）
		seenAcc := make(map[string]struct{}, len(newlyArrived))
		for _, m := range newlyArrived {
			if _, ok := seenAcc[m.AccountID]; ok {
				continue
			}
			seenAcc[m.AccountID] = struct{}{}
			s.triggerAutoDecisionAsync(m.AccountID)
		}
		s.triggerAutoMenuBarOverviewAsync()
	} else {
		if healedAny {
			// 本轮无新邮件但自愈修正了历史未读数：通知前端刷新侧边栏角标
			_ = MailUpdated.Broadcast("unread-heal")
		}
		s.RefreshDockBadge()
	}
}

// GetSyncSettings 返回当前的后台自动轮询与新邮件系统通知配置。
func (s *MailService) GetSyncSettings() (SyncSettings, error) {
	store, err := s.ensureStore()
	if err != nil {
		return SyncSettings{}, err
	}
	return store.GetSyncSettings(), nil
}

// UpdateSyncSettings 更新后台自动轮询间隔与新邮件通知开关。
func (s *MailService) UpdateSyncSettings(settings SyncSettings) (SyncSettings, error) {
	store, err := s.ensureStore()
	if err != nil {
		return SyncSettings{}, err
	}
	return store.SaveSyncSettings(settings)
}

// SuggestContacts 合并本地往来联系人与公司 Exchange/Graph 通讯录，提供收件人自动补全。
func (s *MailService) SuggestContacts(ctx context.Context, accountID, query string) ([]ContactSuggestion, error) {
	store, err := s.ensureStore()
	if err != nil {
		return nil, err
	}
	localList, err := store.SearchLocalContacts(accountID, query, 10)
	if err != nil {
		localList = []ContactSuggestion{}
	}

	seen := make(map[string]struct{}, len(localList))
	result := make([]ContactSuggestion, 0, 16)
	for _, c := range localList {
		seen[strings.ToLower(c.Email)] = struct{}{}
		result = append(result, c)
	}

	// 输入至少 2 个字符时尝试查询服务器公司通讯录（带短超时，绝不阻塞输入体验）
	q := strings.TrimSpace(query)
	if len([]rune(q)) >= 2 && accountID != "" && accountID != "all" {
		if acc, aErr := store.GetAccount(accountID); aErr == nil && !acc.Paused {
			if secret, sErr := s.resolveValidSecret(ctx, acc); sErr == nil {
				dirCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
				defer cancel()
				var remoteList []ContactSuggestion
				switch acc.Provider {
				case ProviderExchangeEWS:
					_, _ = s.runEWSDual(dirCtx, acc,
						func(c context.Context) error {
							var rErr error
							remoteList, rErr = s.ewsClient.ResolveNames(c, acc.Endpoint, EWSAuthType(acc.AuthMode), secret.Username, secret.Password, q)
							return rErr
						},
						func(c context.Context) error {
							easSecret := s.ensureEASSecretReady(acc, secret)
							var rErr error
							remoteList, rErr = s.getEASClient().SearchGAL(c, easEndpointForAccount(acc), easSecret.Username, easSecret.Password, easSecret.DeviceID, easSecret.ProtocolVersion, easSecret.PolicyKey, q, s.makeEASPolicyUpdater(acc.ID, easSecret))
							return rErr
						},
					)
				case ProviderExchangeGraph:
					remoteList, _ = s.graphClient.SearchPeople(dirCtx, acc.Endpoint, secret.AccessToken, q)
				case ProviderExchangeEAS:
					remoteList, _ = s.getEASClient().SearchGAL(dirCtx, acc.Endpoint, secret.Username, secret.Password, secret.DeviceID, secret.ProtocolVersion, secret.PolicyKey, q, s.makeEASPolicyUpdater(acc.ID, secret))
				}
				for _, c := range remoteList {
					key := strings.ToLower(c.Email)
					if _, exists := seen[key]; !exists {
						seen[key] = struct{}{}
						result = append(result, c)
					}
				}
			}
		}
	}
	if len(result) > 12 {
		result = result[:12]
	}
	return result, nil
}

// isLikelySystemNoReplyEmail 判断是否属于自动通知/无名片系统号，避免无谓消耗公司 GAL 查询。
func isLikelySystemNoReplyEmail(email string) bool {
	lower := strings.ToLower(strings.TrimSpace(email))
	local := strings.SplitN(lower, "@", 2)[0]
	for _, kw := range []string{"noreply", "no-reply", "donotreply", "do-not-reply", "mailer-daemon", "postmaster", "bounce", "notification", "alert", "robot"} {
		if strings.Contains(local, kw) {
			return true
		}
	}
	return false
}

// ResolveContactProfiles 批量解析同事真实头像与组织名片（优先读本地 SQLite 缓存，未命中则按双通道按需懒拉取并写回正/负缓存）。
func (s *MailService) ResolveContactProfiles(ctx context.Context, accountID string, emails []string) (map[string]ContactProfile, error) {
	store, err := s.ensureStore()
	if err != nil {
		return map[string]ContactProfile{}, err
	}
	if len(emails) == 0 {
		return map[string]ContactProfile{}, nil
	}

	normalized := make([]string, 0, len(emails))
	seen := make(map[string]struct{}, len(emails))
	for _, raw := range emails {
		e := strings.ToLower(strings.TrimSpace(raw))
		if e == "" || !strings.Contains(e, "@") {
			continue
		}
		if _, ok := seen[e]; ok {
			continue
		}
		seen[e] = struct{}{}
		normalized = append(normalized, e)
		if len(normalized) >= 40 {
			break
		}
	}
	if len(normalized) == 0 {
		return map[string]ContactProfile{}, nil
	}

	cached, err := store.GetContactProfiles(normalized)
	if err != nil {
		cached = make(map[string]ContactProfile)
	}

	const (
		positiveCacheTTL = 14 * 24 * time.Hour
		negativeCacheTTL = 3 * 24 * time.Hour
		maxRemotePerCall = 8
	)
	nowMs := time.Now().UnixMilli()

	var toFetch []string
	for _, e := range normalized {
		if p, ok := cached[e]; ok {
			ttl := negativeCacheTTL
			if p.HasPhoto || p.Title != "" || p.Department != "" || p.Company != "" {
				ttl = positiveCacheTTL
			}
			if nowMs-p.UpdatedAt < ttl.Milliseconds() {
				continue
			}
		}
		if isLikelySystemNoReplyEmail(e) {
			neg := ContactProfile{Email: e, UpdatedAt: nowMs}
			_ = store.UpsertContactProfile(neg)
			cached[e] = neg
			continue
		}
		toFetch = append(toFetch, e)
		if len(toFetch) >= maxRemotePerCall {
			break
		}
	}

	if len(toFetch) == 0 {
		return cached, nil
	}

	// 定位用于查通讯录的活跃账号（优先用调用方指定账号，否则取第一个未暂停账号）
	var acc Account
	if accountID != "" && accountID != "all" {
		if a, aErr := store.GetAccount(accountID); aErr == nil && !a.Paused {
			acc = a
		}
	}
	if acc.ID == "" {
		if list, lErr := store.ListAccounts(); lErr == nil {
			for _, a := range list {
				if !a.Paused {
					acc = a
					break
				}
			}
		}
	}
	if acc.ID == "" {
		return cached, nil
	}
	secret, sErr := s.resolveValidSecret(ctx, acc)
	if sErr != nil {
		return cached, nil
	}

	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, 3)

	for _, targetEmail := range toFetch {
		wg.Add(1)
		go func(emailAddr string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			qCtx, cancel := context.WithTimeout(ctx, 6*time.Second)
			defer cancel()

			var (
				prof  ContactProfile
				found bool
				qErr  error
			)
			switch acc.Provider {
			case ProviderExchangeEWS:
				_, qErr = s.runEWSDual(qCtx, acc,
					func(c context.Context) error {
						var rErr error
						prof, found, rErr = s.ewsClient.LookupContactProfile(c, acc.Endpoint, EWSAuthType(acc.AuthMode), secret.Username, secret.Password, emailAddr)
						return rErr
					},
					func(c context.Context) error {
						easSecret := s.ensureEASSecretReady(acc, secret)
						var rErr error
						prof, found, rErr = s.getEASClient().LookupGALProfile(c, easEndpointForAccount(acc), easSecret.Username, easSecret.Password, easSecret.DeviceID, easSecret.ProtocolVersion, easSecret.PolicyKey, emailAddr, s.makeEASPolicyUpdater(acc.ID, easSecret))
						return rErr
					},
				)
			case ProviderExchangeEAS:
				prof, found, qErr = s.getEASClient().LookupGALProfile(qCtx, acc.Endpoint, secret.Username, secret.Password, secret.DeviceID, secret.ProtocolVersion, secret.PolicyKey, emailAddr, s.makeEASPolicyUpdater(acc.ID, secret))
			case ProviderExchangeGraph:
				if dataURL, ok, gErr := s.graphClient.GetUserPhoto(qCtx, acc.Endpoint, secret.AccessToken, emailAddr); gErr == nil && ok {
					prof = ContactProfile{
						Email:         emailAddr,
						AvatarDataURL: dataURL,
						HasPhoto:      true,
						UpdatedAt:     time.Now().UnixMilli(),
					}
					found = true
				} else {
					qErr = gErr
				}
			}

			if qErr != nil {
				// 网络瞬断不写负缓存，下次再试
				return
			}
			if !found {
				prof = ContactProfile{Email: emailAddr, UpdatedAt: time.Now().UnixMilli()}
			} else {
				prof.Email = emailAddr
				if prof.UpdatedAt == 0 {
					prof.UpdatedAt = time.Now().UnixMilli()
				}
			}
			_ = store.UpsertContactProfile(prof)
			mu.Lock()
			cached[emailAddr] = prof
			mu.Unlock()
		}(targetEmail)
	}
	wg.Wait()
	return cached, nil
}

func emitSyncProgress(accountID, stage, msg string) {
	_ = SyncProgress.Broadcast(SyncProgressEvent{
		AccountID: accountID,
		Stage:     stage,
		Message:   msg,
	})
}

// ---- 账号接入与管理 ----

// ListAccounts 返回本地已接入的所有邮箱账号（不含任何敏感凭据，并附带双通道实时路由状态）。
func (s *MailService) ListAccounts() ([]Account, error) {
	store, err := s.ensureStore()
	if err != nil {
		return nil, err
	}
	list, err := store.ListAccounts()
	if err != nil {
		return nil, err
	}
	for i := range list {
		list[i] = s.decorateAccountTransport(list[i])
	}
	return list, nil
}

// LoginExchangeGraphOAuth 启动浏览器 OAuth 2.0 PKCE 最小只读登录（兼容个人 Outlook.com 与 M365）。
func (s *MailService) LoginExchangeGraphOAuth(ctx context.Context, input GraphOAuthLoginInput) (Account, error) {
	store, err := s.ensureStore()
	if err != nil {
		return Account{}, err
	}
	endpoint, err := normalizeGraphBaseURL(input.Endpoint)
	if err != nil {
		return Account{}, err
	}
	tenantID := strings.TrimSpace(input.TenantID)
	if tenantID == "" {
		tenantID = defaultEntraTenant
	}
	clientID := strings.TrimSpace(input.ClientID)
	if clientID == "" {
		return Account{}, errors.New("请先填写 Microsoft Entra 应用 Client ID")
	}

	tokenRes, err := s.graphClient.LoginWithPKCE(ctx, tenantID, clientID)
	if err != nil {
		return Account{}, err
	}
	profile, err := s.graphClient.VerifyProfile(ctx, endpoint, "", tokenRes.AccessToken)
	if err != nil {
		return Account{}, err
	}

	accID := fmt.Sprintf("acc-graph-%d", time.Now().UnixMilli())
	displayName := strings.TrimSpace(input.DisplayName)
	if displayName == "" {
		displayName = profile.DisplayName
	}
	label := strings.TrimSpace(input.Label)
	if label == "" {
		if displayName != "" {
			label = displayName
		} else {
			label = profile.Email
		}
	}
	windowDays := input.SyncWindowDays
	if windowDays <= 0 {
		windowDays = defaultSyncWindowDays
	}
	maxCacheMB := input.MaxBodyCacheMB
	if maxCacheMB <= 0 {
		maxCacheMB = defaultMaxBodyCacheMB
	}

	expiresAt := time.Now().Add(time.Duration(tokenRes.ExpiresIn) * time.Second).UnixMilli()
	if err := s.creds.SaveAccountSecret(accID, AccountSecret{
		AuthMode:     "oauth",
		AccessToken:  tokenRes.AccessToken,
		RefreshToken: tokenRes.RefreshToken,
		ExpiresAt:    expiresAt,
		ClientID:     clientID,
		TenantID:     tenantID,
	}); err != nil {
		return Account{}, err
	}

	acc := Account{
		ID:             accID,
		Label:          label,
		Email:          profile.Email,
		DisplayName:    displayName,
		Provider:       ProviderExchangeGraph,
		Endpoint:       endpoint,
		TenantID:       tenantID,
		ClientID:       clientID,
		AuthMode:       "oauth",
		ColorDot:       "bg-blue-500",
		SyncWindowDays: windowDays,
		MaxBodyCacheMB: maxCacheMB,
		ReadOnlyMode:   false,
		SyncStatus:     "idle",
		CreatedAt:      time.Now().UnixMilli(),
	}
	if err := store.UpsertAccount(acc); err != nil {
		_ = s.creds.DeleteAccountSecret(accID)
		return Account{}, err
	}
	_, _ = s.SyncAccount(ctx, accID)
	return store.GetAccount(accID)
}

// ConnectExchangeGraphToken 使用临时 Bearer Access Token 快速接入 Microsoft Graph（只读验证并同步，Token 仅存系统钥匙串）。
func (s *MailService) ConnectExchangeGraphToken(ctx context.Context, input GraphTokenConnectInput) (Account, error) {
	store, err := s.ensureStore()
	if err != nil {
		return Account{}, err
	}
	if strings.TrimSpace(input.AccessToken) == "" {
		return Account{}, errors.New("Access Token 不能为空")
	}
	endpoint, err := normalizeGraphBaseURL(input.Endpoint)
	if err != nil {
		return Account{}, err
	}

	profile, err := s.graphClient.VerifyProfile(ctx, endpoint, input.Mailbox, input.AccessToken)
	if err != nil {
		return Account{}, err
	}

	accID := fmt.Sprintf("acc-graph-%d", time.Now().UnixMilli())
	displayName := strings.TrimSpace(input.DisplayName)
	if displayName == "" {
		displayName = profile.DisplayName
	}
	label := strings.TrimSpace(input.Label)
	if label == "" {
		if displayName != "" {
			label = displayName
		} else {
			label = profile.Email
		}
	}
	windowDays := input.SyncWindowDays
	if windowDays <= 0 {
		windowDays = defaultSyncWindowDays
	}
	maxCacheMB := input.MaxBodyCacheMB
	if maxCacheMB <= 0 {
		maxCacheMB = defaultMaxBodyCacheMB
	}

	if err := s.creds.SaveAccountSecret(accID, AccountSecret{
		AuthMode:    "token",
		AccessToken: strings.TrimSpace(input.AccessToken),
	}); err != nil {
		return Account{}, err
	}

	acc := Account{
		ID:             accID,
		Label:          label,
		Email:          profile.Email,
		DisplayName:    displayName,
		Provider:       ProviderExchangeGraph,
		Endpoint:       endpoint,
		AuthMode:       "token",
		ColorDot:       "bg-sky-500",
		SyncWindowDays: windowDays,
		MaxBodyCacheMB: maxCacheMB,
		ReadOnlyMode:   false,
		SyncStatus:     "idle",
		CreatedAt:      time.Now().UnixMilli(),
	}
	if err := store.UpsertAccount(acc); err != nil {
		_ = s.creds.DeleteAccountSecret(accID)
		return Account{}, err
	}
	_, _ = s.SyncAccount(ctx, accID)
	return store.GetAccount(accID)
}

// ConnectExchangeEWS 接入公司自建 Exchange Server（EWS 只读验证，凭据安全存入 macOS 钥匙串）。
func (s *MailService) ConnectExchangeEWS(ctx context.Context, input EWSConnectInput) (Account, error) {
	store, err := s.ensureStore()
	if err != nil {
		return Account{}, err
	}
	endpoint, err := normalizeEWSEndpoint(input.Endpoint)
	if err != nil {
		return Account{}, err
	}
	authType := input.AuthType
	if authType == "" {
		authType = EWSAuthNTLM
	}
	username := strings.TrimSpace(input.Username)
	if username == "" {
		username = strings.TrimSpace(input.Email)
	}
	if _, err := s.ewsClient.VerifyConnection(ctx, endpoint, authType, username, input.Password); err != nil {
		return Account{}, err
	}

	accID := fmt.Sprintf("acc-ews-%d", time.Now().UnixMilli())
	email := strings.TrimSpace(input.Email)
	if email == "" {
		email = username
	}
	label := strings.TrimSpace(input.Label)
	if label == "" {
		label = email
	}
	displayName := strings.TrimSpace(input.DisplayName)
	if displayName == "" {
		displayName = label
	}
	windowDays := input.SyncWindowDays
	if windowDays <= 0 {
		windowDays = defaultSyncWindowDays
	}
	maxCacheMB := input.MaxBodyCacheMB
	if maxCacheMB <= 0 {
		maxCacheMB = defaultMaxBodyCacheMB
	}

	if err := s.creds.SaveAccountSecret(accID, AccountSecret{
		AuthMode: string(authType),
		Username: username,
		Password: input.Password,
	}); err != nil {
		return Account{}, err
	}

	acc := Account{
		ID:             accID,
		Label:          label,
		Email:          email,
		DisplayName:    displayName,
		Provider:       ProviderExchangeEWS,
		Endpoint:       endpoint,
		AuthMode:       string(authType),
		Username:       username,
		ColorDot:       "bg-indigo-500",
		SyncWindowDays: windowDays,
		MaxBodyCacheMB: maxCacheMB,
		ReadOnlyMode:   false,
		SyncStatus:     "idle",
		CreatedAt:      time.Now().UnixMilli(),
	}
	if err := store.UpsertAccount(acc); err != nil {
		_ = s.creds.DeleteAccountSecret(accID)
		return Account{}, err
	}
	_, _ = s.SyncAccount(ctx, accID)
	return store.GetAccount(accID)
}

// ConnectExchangeEAS 通过公网 Exchange ActiveSync (EAS) 免 VPN 接入公司邮箱（模拟 iPadOS Mail，默认开启只读保护锁）。
func (s *MailService) ConnectExchangeEAS(ctx context.Context, input EASConnectInput) (Account, error) {
	store, err := s.ensureStore()
	if err != nil {
		return Account{}, err
	}
	endpoint, err := normalizeEASEndpoint(input.Endpoint)
	if err != nil {
		return Account{}, err
	}
	username := strings.TrimSpace(input.Username)
	if username == "" {
		username = strings.TrimSpace(input.Email)
	}
	if username == "" || input.Password == "" {
		return Account{}, errors.New("用户名和密码不能为空")
	}

	prov, err := s.getEASClient().DiscoverAndProvision(ctx, endpoint, username, input.Password, "")
	if err != nil {
		return Account{}, err
	}

	accID := fmt.Sprintf("acc-eas-%d", time.Now().UnixMilli())
	email := strings.TrimSpace(input.Email)
	if email == "" {
		email = username
	}
	label := strings.TrimSpace(input.Label)
	if label == "" {
		label = "公司 Exchange (ActiveSync)"
	}
	displayName := strings.TrimSpace(input.DisplayName)
	if displayName == "" {
		displayName = label
	}
	windowDays := input.SyncWindowDays
	if windowDays <= 0 {
		windowDays = defaultSyncWindowDays
	}
	maxCacheMB := input.MaxBodyCacheMB
	if maxCacheMB <= 0 {
		maxCacheMB = defaultMaxBodyCacheMB
	}

	if err := s.creds.SaveAccountSecret(accID, AccountSecret{
		AuthMode:        "eas-basic",
		Username:        username,
		Password:        input.Password,
		DeviceID:        prov.DeviceID,
		PolicyKey:       prov.PolicyKey,
		ProtocolVersion: prov.ProtocolVersion,
	}); err != nil {
		return Account{}, err
	}

	syncStatus := "idle"
	lastErr := ""
	if prov.Quarantined {
		lastErr = prov.Message
	}

	acc := Account{
		ID:             accID,
		Label:          label,
		Email:          email,
		DisplayName:    displayName,
		Provider:       ProviderExchangeEAS,
		Endpoint:       endpoint,
		AuthMode:       "eas-basic",
		Username:       username,
		ColorDot:       "bg-teal-500",
		SyncWindowDays: windowDays,
		MaxBodyCacheMB: maxCacheMB,
		ReadOnlyMode:   true, // 第一阶段默认只读保护，确保免 VPN 实测绝对安全
		SyncStatus:     syncStatus,
		LastSyncError:  lastErr,
		CreatedAt:      time.Now().UnixMilli(),
	}
	if err := store.UpsertAccount(acc); err != nil {
		_ = s.creds.DeleteAccountSecret(accID)
		return Account{}, err
	}
	if !prov.Quarantined {
		if _, syncErr := s.SyncAccount(ctx, accID); syncErr != nil {
			// 若首次同步命中设备隔离等待确认邮件，保持账号状态为温和待同步（idle）而非错误红点
			if strings.Contains(syncErr.Error(), "激活邮件") || strings.Contains(syncErr.Error(), "403") || strings.Contains(syncErr.Error(), "449") {
				_ = store.UpdateAccountSyncStatus(accID, "idle", "已提交 iPad 设备接入申请，请先前往邮箱确认「移动设备激活邮件」，确认后再点「同步」即可收信", 0)
			}
		}
	}
	return store.GetAccount(accID)
}

// RemoveAccount 仅移除本机账号记录、本地缓存与钥匙串凭据，绝不触碰服务器。
func (s *MailService) RemoveAccount(accountID string) error {
	store, err := s.ensureStore()
	if err != nil {
		return err
	}
	_ = s.creds.DeleteAccountSecret(accountID)
	s.getIMAPClient().DropSession(accountID)
	err = store.DeleteAccountLocal(accountID)
	s.RefreshDockBadge()
	return err
}

// UpdateSyncPolicy 调整账号的滑动同步时间窗与本地正文 LRU 缓存上限。
func (s *MailService) UpdateSyncPolicy(input UpdateSyncPolicyInput) (Account, error) {
	store, err := s.ensureStore()
	if err != nil {
		return Account{}, err
	}
	return store.UpdateAccountSyncPolicy(input.AccountID, input.SyncWindowDays, input.MaxBodyCacheMB)
}

// UpdateAccountProfile 修改账号别名、发件人展示姓名、邮件签名以及是否锁定只读保护模式。
func (s *MailService) UpdateAccountProfile(input UpdateAccountProfileInput) (Account, error) {
	store, err := s.ensureStore()
	if err != nil {
		return Account{}, err
	}
	acc, err := store.GetAccount(input.AccountID)
	if err != nil {
		return Account{}, err
	}
	label := strings.TrimSpace(input.Label)
	if label == "" {
		label = acc.Label
	}
	displayName := strings.TrimSpace(input.DisplayName)
	updated, err := store.UpdateAccountProfile(input.AccountID, label, displayName, input.Signature, input.ReadOnlyMode)
	if err == nil && input.ReadOnlyMode {
		// 开启只读保护锁时立即清空该账号尚未写回的待同步队列，严守只读承诺
		_ = store.ClearAccountPendingStatusWrites(input.AccountID)
	}
	return updated, err
}

// SetAccountPaused 暂停或恢复指定账号的使用（暂停后停止一切同步、排除出聚合视图并拦截写操作，同时完整保留本地缓存与钥匙串凭据）。
func (s *MailService) SetAccountPaused(accountID string, paused bool) (Account, error) {
	store, err := s.ensureStore()
	if err != nil {
		return Account{}, err
	}
	acc, err := store.SetAccountPaused(accountID, paused)
	if err == nil {
		if paused {
			s.getIMAPClient().DropSession(accountID)
		}
		s.RefreshDockBadge()
	}
	return acc, err
}

// UpdateAccountCredential 在不删号的情况下更新账号存储在 macOS 钥匙串中的 Token 或密码并验证连通性。
func (s *MailService) UpdateAccountCredential(ctx context.Context, input UpdateAccountCredentialInput) (Account, error) {
	store, err := s.ensureStore()
	if err != nil {
		return Account{}, err
	}
	acc, err := store.GetAccount(input.AccountID)
	if err != nil {
		return Account{}, err
	}
	secret, _ := s.creds.LoadAccountSecret(acc.ID)

	switch acc.Provider {
	case ProviderExchangeGraph:
		token := strings.TrimSpace(input.AccessToken)
		if token == "" {
			return Account{}, errors.New("新的 Access Token 不能为空")
		}
		if _, err := s.graphClient.VerifyProfile(ctx, acc.Endpoint, "", token); err != nil {
			return Account{}, err
		}
		secret.AuthMode = "token"
		secret.AccessToken = token
	case ProviderExchangeEWS:
		if input.Password == "" {
			return Account{}, errors.New("新密码或 Token 不能为空")
		}
		username := acc.Username
		if username == "" {
			username = acc.Email
		}
		if _, err := s.ewsClient.VerifyConnection(ctx, acc.Endpoint, EWSAuthType(acc.AuthMode), username, input.Password); err != nil {
			return Account{}, err
		}
		secret.AuthMode = acc.AuthMode
		secret.Username = username
		secret.Password = input.Password
	case ProviderExchangeEAS:
		if input.Password == "" {
			return Account{}, errors.New("新密码不能为空")
		}
		username := acc.Username
		if username == "" {
			username = acc.Email
		}
		ver, err := s.getEASClient().Options(ctx, acc.Endpoint, username, input.Password)
		if err != nil {
			return Account{}, err
		}
		secret.AuthMode = "eas-basic"
		secret.Username = username
		secret.Password = input.Password
		if secret.DeviceID == "" {
			secret.DeviceID = generateEASDeviceID()
		}
		secret.ProtocolVersion = ver
	case ProviderIMAP:
		if acc.AuthMode == "oauth" || secret.AuthMode == "oauth" {
			return Account{}, errors.New("该 IMAP 账号使用网页授权（OAuth），访问令牌会自动续期；如需重新授权请移除账号后重新登录")
		}
		if input.Password == "" {
			return Account{}, errors.New("新密码或授权码不能为空")
		}
		username := acc.Username
		if username == "" {
			username = acc.Email
		}
		// 收信与发信共用同一套凭据，两端都验证通过才落盘，避免出现「能收不能发」的半可用状态
		if err := s.getIMAPClient().Verify(ctx, IMAPAuth{AccountID: acc.ID, Endpoint: acc.Endpoint, Username: username, Password: input.Password}); err != nil {
			return Account{}, err
		}
		if err := s.getSMTPClient().Verify(ctx, SMTPAuth{Endpoint: acc.SMTPEndpoint, Username: username, Password: input.Password}); err != nil {
			return Account{}, err
		}
		s.getIMAPClient().DropSession(acc.ID)
		secret.AuthMode = "password"
		secret.Username = username
		secret.Password = input.Password
		secret.AccessToken = ""
		secret.RefreshToken = ""
		secret.ClientSecret = ""
		secret.ExpiresAt = 0
	default:
		return Account{}, fmt.Errorf("不支持的协议：%s", acc.Provider)
	}

	if err := s.creds.SaveAccountSecret(acc.ID, secret); err != nil {
		return Account{}, err
	}
	_ = store.UpdateAccountSyncStatus(acc.ID, "idle", "", 0)
	return store.GetAccount(acc.ID)
}
