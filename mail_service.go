package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"html"
	"image/png"
	"log"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/egoist/mygo"
	"github.com/emersion/go-imap/v2"
	"golang.org/x/image/tiff"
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
	mu                   sync.Mutex
	store                *MailStore
	creds                *CredentialStore
	graphClient          *GraphClient
	ewsClient            *EWSClient
	easClient            *EASClient
	imapClient           *IMAPClient
	smtpClient           *SMTPClient
	imapOnce             sync.Once
	imapBG               sync.WaitGroup // 发信后的后台善后（已发送副本、原邮件标记）
	imapBGCtx            context.Context
	imapBGCancel         context.CancelFunc
	imapSyncMu           sync.Mutex
	imapAccountMu        map[string]*sync.Mutex // 按账号串行化 IMAP 收件箱同步，防 IDLE 与轮询并发重入
	aiHTTPClient         *http.Client
	aiGuardMu            sync.Mutex
	aiGuardedClient      *http.Client
	aiBreakerMu          sync.Mutex // 保护下列熔断/退避状态（Issue #41）
	aiBreaker            *aiBreaker // 决策服务「邮件智能分类」熔断器
	aiBreakerKey         string     // aiBreaker 对应的「地址|模型」，配置变更后自动重建
	aiLLMBreaker         *aiBreaker // 阅读与写信助手的连接类失败退避（轻量）
	aiLLMKey             string     // aiLLMBreaker 对应的地址
	mailTranslationMu    sync.Mutex
	mailTranslations     map[string]MailTranslation // 本次运行的阅读译文，不落库、不写回服务器
	autoDecisionMu       sync.Mutex                 // 单飞：同一时间只允许一个自动分流任务
	aiDecisionSkipLogAt  time.Time                  // 最近一次输出「熔断跳过自动分流」日志的时间
	autoUnavailable      bool                       // 最近一次广播的 AI 可用性状态，状态不变不重复广播
	autoUnavailableScope string                     // 最近一次广播的不可用服务（decision / llm）
	transportMu          sync.RWMutex
	transportState       map[string]*ewsFallbackState
	easFolderSyncMu      sync.Mutex             // 串行化 EAS FolderSync 目录映射刷新，避免同期多次自愈重复拉取目录树
	easFolderOpMu        sync.Mutex             // 保护 easFolderOpLocks map
	easFolderOpLocks     map[string]*sync.Mutex // 按 (accountID, folderID) 串行化 EAS AirSync:Sync 读写，锁序：folderOpLock -> easFolderSyncMu
	pushMu               sync.RWMutex
	pushWorkers          map[string]*pushWorkerHandle
	bgStopCh                chan struct{}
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
	s.mu.Lock()
	if s.bgStopCh != nil {
		close(s.bgStopCh)
		s.bgStopCh = nil
		s.bgStarted = false
	}
	bgCancel := s.imapBGCancel
	s.imapBGCancel = nil
	s.imapBGCtx = nil
	s.mu.Unlock()
	if bgCancel != nil {
		bgCancel()
	}
	s.stopAllPushWorkers()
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
	s.bgStopCh = stopCh
	s.bgStarted = true
	s.mu.Unlock()

	// 为使用 EAS 通道的活跃账号启动秒级实时新邮件推送（Ping 长连接）
	go s.startEASPushSupervisor(stopCh)

	go func() {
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
					continue
				}
				if now.Sub(lastRun) < time.Duration(settings.AutoSyncMinutes)*time.Minute {
					continue
				}
				lastRun = now
				s.runBackgroundPollOnce(settings)
			}
		}
	}()
}

func (s *MailService) runBackgroundPollOnce(settings SyncSettings) {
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

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	var newlyArrived []MessageSummary
	healedAny := false
	for _, acc := range accounts {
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
	return store.UpdateAccountProfile(input.AccountID, label, displayName, input.Signature, input.ReadOnlyMode)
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

// ---- 显式写操作（发送、回复、安全软删除、同步已读） ----

// PickAttachments 打开 macOS 原生文件选择面板选取待发送邮件的本地附件。
func (s *MailService) PickAttachments(ctx context.Context) ([]OutgoingAttachment, error) {
	paths, err := mygo.Dialog.Open(mygo.OpenDialogOptions{
		Parent:   mygo.CallerWindow(ctx),
		Title:    "选择邮件附件",
		Multiple: true,
	})
	if err != nil {
		return nil, err
	}
	return s.InspectLocalFiles(paths)
}

// InspectLocalFiles 读取本地文件元信息并校验单文件与总大小上限。
func (s *MailService) InspectLocalFiles(paths []string) ([]OutgoingAttachment, error) {
	result := make([]OutgoingAttachment, 0, len(paths))
	for _, p := range paths {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		info, err := os.Stat(p)
		if err != nil {
			return nil, fmt.Errorf("无法读取文件 %s：%w", filepath.Base(p), err)
		}
		if info.IsDir() {
			return nil, fmt.Errorf("暂不支持直接附加文件夹：%s", info.Name())
		}
		if info.Size() > maxSingleAttachmentBytes {
			return nil, fmt.Errorf("附件「%s」超过单个 20 MB 上限", info.Name())
		}
		ct := mime.TypeByExtension(filepath.Ext(info.Name()))
		if ct == "" {
			ct = "application/octet-stream"
		}
		result = append(result, OutgoingAttachment{
			Path:        p,
			Name:        info.Name(),
			SizeBytes:   info.Size(),
			ContentType: ct,
		})
	}
	return result, nil
}

// SavePastedImage 将前端粘贴或插入的 Base64 图片安全落盘至本地缓存目录，用于撰写内联图预览与发信附件上传。
func (s *MailService) SavePastedImage(base64Data, mimeType string) (OutgoingAttachment, error) {
	store, err := s.ensureStore()
	if err != nil {
		return OutgoingAttachment{}, err
	}
	raw := strings.TrimSpace(base64Data)
	ct := strings.ToLower(strings.TrimSpace(mimeType))
	if strings.HasPrefix(raw, "data:") {
		if comma := strings.Index(raw, ","); comma > 0 {
			header := raw[5:comma]
			if semi := strings.Index(header, ";"); semi > 0 {
				if ct == "" {
					ct = strings.ToLower(strings.TrimSpace(header[:semi]))
				}
			}
			raw = raw[comma+1:]
		}
	}
	ext := ".png"
	switch ct {
	case "image/png", "":
		ct = "image/png"
		ext = ".png"
	case "image/jpeg", "image/jpg":
		ct = "image/jpeg"
		ext = ".jpg"
	case "image/gif":
		ext = ".gif"
	case "image/webp":
		ext = ".webp"
	default:
		return OutgoingAttachment{}, fmt.Errorf("不支持的图片格式：%s（仅支持 PNG/JPEG/GIF/WebP）", ct)
	}
	data, err := base64.StdEncoding.DecodeString(strings.TrimSpace(raw))
	if err != nil {
		return OutgoingAttachment{}, fmt.Errorf("解析粘贴图片数据失败：%w", err)
	}
	if len(data) == 0 {
		return OutgoingAttachment{}, errors.New("粘贴的图片内容为空")
	}
	if int64(len(data)) > maxPastedImageBytes {
		return OutgoingAttachment{}, errors.New("单张插入图片不能超过 10 MB")
	}

	pastedDir := filepath.Join(filepath.Dir(store.attachmentDir), "pasted_images")
	if err := os.MkdirAll(pastedDir, 0o700); err != nil {
		return OutgoingAttachment{}, fmt.Errorf("创建粘贴图片目录失败：%w", err)
	}
	name := fmt.Sprintf("screenshot-%d%s", time.Now().UnixNano(), ext)
	fullPath := filepath.Join(pastedDir, name)
	if err := os.WriteFile(fullPath, data, 0o600); err != nil {
		return OutgoingAttachment{}, fmt.Errorf("保存粘贴图片失败：%w", err)
	}
	return OutgoingAttachment{
		Path:        fullPath,
		Name:        name,
		SizeBytes:   int64(len(data)),
		ContentType: ct,
	}, nil
}

func loadOutgoingAttachmentsWithInline(paths []string, inlines []InlineAttachmentInput) ([]outgoingFilePayload, error) {
	if len(paths) == 0 && len(inlines) == 0 {
		return nil, nil
	}
	var total int64
	out := make([]outgoingFilePayload, 0, len(paths)+len(inlines))
	for _, p := range paths {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		info, err := os.Stat(p)
		if err != nil {
			return nil, fmt.Errorf("读取附件失败（%s）：%w", filepath.Base(p), err)
		}
		if info.IsDir() {
			return nil, fmt.Errorf("不能附加文件夹：%s", info.Name())
		}
		if info.Size() > maxSingleAttachmentBytes {
			return nil, fmt.Errorf("附件「%s」超过 20 MB 限制", info.Name())
		}
		total += info.Size()
		if total > maxTotalAttachmentBytes {
			return nil, errors.New("所有附件总大小超过 25 MB 限制")
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return nil, fmt.Errorf("读取附件内容失败（%s）：%w", info.Name(), err)
		}
		ct := mime.TypeByExtension(filepath.Ext(info.Name()))
		if ct == "" {
			ct = "application/octet-stream"
		}
		out = append(out, outgoingFilePayload{
			Name:        info.Name(),
			ContentType: ct,
			Data:        data,
		})
	}
	for _, inl := range inlines {
		p := strings.TrimSpace(inl.Path)
		cid := strings.TrimSpace(inl.ContentID)
		if p == "" || cid == "" {
			continue
		}
		info, err := os.Stat(p)
		if err != nil {
			return nil, fmt.Errorf("读取内联图片失败（%s）：%w", filepath.Base(p), err)
		}
		if info.IsDir() {
			continue
		}
		if info.Size() > maxPastedImageBytes {
			return nil, fmt.Errorf("内联图片「%s」超过 10 MB 限制", info.Name())
		}
		total += info.Size()
		if total > maxTotalAttachmentBytes {
			return nil, errors.New("附件与内联图片总大小超过 25 MB 限制")
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return nil, fmt.Errorf("读取内联图片内容失败（%s）：%w", info.Name(), err)
		}
		name := strings.TrimSpace(inl.Name)
		if name == "" {
			name = info.Name()
		}
		ct := strings.TrimSpace(inl.ContentType)
		if ct == "" {
			ct = mime.TypeByExtension(filepath.Ext(name))
		}
		if ct == "" {
			ct = "image/png"
		}
		out = append(out, outgoingFilePayload{
			Name:        name,
			ContentType: ct,
			Data:        data,
			IsInline:    true,
			ContentID:   cid,
		})
	}
	return out, nil
}

// resolveDraftAttachmentPayloads 按需取回续写服务器草稿时保留的附件字节。
// 仅当草稿中记录的附件（DraftAttachmentRef）尚未被前端新附件覆盖时才补入，保证续写发送不丢附件。
func (s *MailService) resolveDraftAttachmentPayloads(ctx context.Context, store *MailStore, draftID string, existing []outgoingFilePayload) ([]outgoingFilePayload, error) {
	id := strings.TrimSpace(draftID)
	if id == "" {
		return existing, nil
	}
	draft, err := store.GetLocalDraft(id)
	if err != nil || len(draft.Attachments) == 0 {
		return existing, nil
	}
	// 前端新添加的同名附件优先，避免重复
	present := make(map[string]struct{}, len(existing))
	for _, f := range existing {
		present[strings.ToLower(strings.TrimSpace(f.Name))] = struct{}{}
	}
	out := existing
	for _, ref := range draft.Attachments {
		name := strings.TrimSpace(ref.Name)
		if _, ok := present[strings.ToLower(name)]; ok {
			continue
		}
		// 明确检测到草稿附件引用缺失时，绝不能静默丢附件外发：返回错误中止发送，提醒用户重试
		if strings.TrimSpace(ref.MessageID) == "" || strings.TrimSpace(ref.RemoteID) == "" {
			return nil, fmt.Errorf("草稿附件「%s」缺少可用的服务器信息，无法取回附件，请先移除该附件后重试", name)
		}
		atts, lErr := store.ListAttachments(ref.MessageID)
		if lErr != nil {
			return nil, fmt.Errorf("读取草稿附件「%s」的本地记录失败：%w", name, lErr)
		}
		attID := ""
		for _, a := range atts {
			if strings.EqualFold(strings.TrimSpace(a.RemoteID), strings.TrimSpace(ref.RemoteID)) || strings.EqualFold(strings.TrimSpace(a.Name), name) {
				attID = a.ID
				break
			}
		}
		if attID == "" {
			return nil, fmt.Errorf("草稿附件「%s」在本地记录中不存在，无法取回附件，请先同步后重试", name)
		}
		downloaded, dErr := s.DownloadAttachment(ctx, attID)
		if dErr != nil || strings.TrimSpace(downloaded.LocalPath) == "" {
			return nil, fmt.Errorf("拉取草稿附件「%s」失败：%v，请检查网络后重试（为避免漏发附件，已中止发送）", name, dErr)
		}
		data, rErr := os.ReadFile(downloaded.LocalPath)
		if rErr != nil {
			return nil, fmt.Errorf("读取草稿附件「%s」失败：%w，请重试", name, rErr)
		}
		ct := strings.TrimSpace(downloaded.ContentType)
		if ct == "" {
			ct = strings.TrimSpace(ref.ContentType)
		}
		if ct == "" {
			ct = mime.TypeByExtension(filepath.Ext(name))
		}
		out = append(out, outgoingFilePayload{
			Name:        name,
			ContentType: ct,
			Data:        data,
		})
		present[strings.ToLower(name)] = struct{}{}
	}
	return out, nil
}

// SendMail 由用户在界面显式触发发送新邮件（支持 Markdown 渲染 HTML、内联截图、抄送、密送与附件），并自动保存副本到服务器「已发送邮件」。
func (s *MailService) SendMail(ctx context.Context, input SendMailInput) error {
	store, err := s.ensureStore()
	if err != nil {
		return err
	}
	acc, err := store.GetAccount(input.AccountID)
	if err != nil {
		return err
	}
	if acc.Paused {
		return errors.New("该账号当前已暂停使用，请在「设置 → 账号与发件人」恢复后再发信")
	}
	if acc.ReadOnlyMode {
		return errors.New("该账号当前开启了「只读保护模式」，请在「设置 → 账号与发件人」关闭只读保护后再发信")
	}
	attachments, err := loadOutgoingAttachmentsWithInline(input.AttachmentPaths, input.InlineAttachments)
	if err != nil {
		return err
	}
	attachments, err = s.resolveDraftAttachmentPayloads(ctx, store, input.DraftID, attachments)
	if err != nil {
		return err
	}
	secret, err := s.resolveValidSecret(ctx, acc)
	if err != nil {
		return err
	}
	switch acc.Provider {
	case ProviderExchangeGraph:
		err = s.graphClient.SendMessage(ctx, acc.Endpoint, secret.AccessToken, acc.DisplayName, acc.Email, input.To, input.Cc, input.Bcc, input.Subject, input.Body, input.BodyHTML, attachments)
	case ProviderExchangeEWS:
		_, err = s.runEWSDualWrite(ctx, acc,
			func(c context.Context) error {
				return s.ewsClient.SendMessage(c, acc.Endpoint, EWSAuthType(acc.AuthMode), secret.Username, secret.Password, acc.DisplayName, acc.Email, input.To, input.Cc, input.Bcc, input.Subject, input.Body, input.BodyHTML, attachments, input.Importance)
			},
			func(c context.Context) error {
				easSecret := s.ensureEASSecretReady(acc, secret)
				return s.getEASClient().SendMessage(c, easEndpointForAccount(acc), easSecret.Username, easSecret.Password, easSecret.DeviceID, easSecret.ProtocolVersion, easSecret.PolicyKey, acc.DisplayName, acc.Email, input.To, input.Cc, input.Bcc, input.Subject, input.Body, input.BodyHTML, attachments, s.makeEASPolicyUpdater(acc.ID, easSecret), input.Importance)
			},
		)
	case ProviderExchangeEAS:
		err = s.getEASClient().SendMessage(ctx, acc.Endpoint, secret.Username, secret.Password, secret.DeviceID, secret.ProtocolVersion, secret.PolicyKey, acc.DisplayName, acc.Email, input.To, input.Cc, input.Bcc, input.Subject, input.Body, input.BodyHTML, attachments, s.makeEASPolicyUpdater(acc.ID, secret), input.Importance)
	case ProviderIMAP:
		err = s.sendIMAPMail(ctx, acc, secret, input, attachments)
	default:
		err = fmt.Errorf("暂不支持的协议：%s", acc.Provider)
	}
	if err != nil {
		return err
	}
	s.cleanupDraftAfterSend(ctx, store, acc, secret, input.DraftID)
	return nil
}

// ReplyMail 由用户在界面显式触发回复或回复全部邮件（支持 HTML 正文、内联截图、密送与附件），保留原邮件会话线程。
func (s *MailService) ReplyMail(ctx context.Context, input ReplyMailInput) error {
	store, err := s.ensureStore()
	if err != nil {
		return err
	}
	summary, err := store.GetMessageSummary(input.MessageID)
	if err != nil {
		return fmt.Errorf("未找到待回复的原邮件：%w", err)
	}
	accountID := input.AccountID
	if accountID == "" {
		accountID = summary.AccountID
	}
	acc, err := store.GetAccount(accountID)
	if err != nil {
		return err
	}
	if acc.Paused {
		return errors.New("该账号当前已暂停使用，请在「设置 → 账号与发件人」恢复后再回复")
	}
	if acc.ReadOnlyMode {
		return errors.New("该账号当前开启了「只读保护模式」，请在「设置 → 账号与发件人」关闭只读保护后再回复")
	}
	attachments, err := loadOutgoingAttachmentsWithInline(input.AttachmentPaths, input.InlineAttachments)
	if err != nil {
		return err
	}
	attachments, err = s.resolveDraftAttachmentPayloads(ctx, store, input.DraftID, attachments)
	if err != nil {
		return err
	}
	secret, err := s.resolveValidSecret(ctx, acc)
	if err != nil {
		return err
	}
	switch acc.Provider {
	case ProviderExchangeGraph:
		err = s.graphClient.ReplyMessage(ctx, acc.Endpoint, secret.AccessToken, summary.RemoteID, input.ReplyAll, input.To, input.Cc, input.Bcc, input.Body, input.BodyHTML, attachments)
	case ProviderExchangeEWS:
		_, err = s.runEWSDualWrite(ctx, acc,
			func(c context.Context) error {
				if strings.HasPrefix(summary.RemoteID, "eas:") {
					return errEASOnlyTarget
				}
				return s.ewsClient.ReplyMessage(c, acc.Endpoint, EWSAuthType(acc.AuthMode), secret.Username, secret.Password, summary.RemoteID, input.ReplyAll, input.To, input.Cc, input.Bcc, input.Body, input.BodyHTML, attachments)
			},
			func(c context.Context) error {
				easSecret := s.ensureEASSecretReady(acc, secret)
				folder, easMsgID, resolveErr := s.resolveEASMessageTarget(c, store, acc, easSecret, summary)
				if resolveErr != nil {
					return resolveErr
				}
				replyTo, replyCc := buildEASReplyRecipients(acc.Email, summary, input.ReplyAll, input.To, input.Cc)
				replySubject := strings.TrimSpace(input.Subject)
				if replySubject == "" {
					replySubject = ensureSubjectPrefix(summary.Subject, "Re: ")
				}
				return s.getEASClient().ReplyMessage(c, easEndpointForAccount(acc), easSecret.Username, easSecret.Password, easSecret.DeviceID, easSecret.ProtocolVersion, easSecret.PolicyKey, easFolderRemoteID(folder), easMsgID, acc.DisplayName, acc.Email, replyTo, replyCc, input.Bcc, replySubject, input.Body, input.BodyHTML, attachments, s.makeEASPolicyUpdater(acc.ID, easSecret))
			},
		)
	case ProviderExchangeEAS:
		folder, fErr := store.GetFolder(summary.FolderID)
		if fErr != nil {
			err = fmt.Errorf("未找到原邮件所属目录：%w", fErr)
			break
		}
		replyTo, replyCc := buildEASReplyRecipients(acc.Email, summary, input.ReplyAll, input.To, input.Cc)
		replySubject := strings.TrimSpace(input.Subject)
		if replySubject == "" {
			replySubject = ensureSubjectPrefix(summary.Subject, "Re: ")
		}
		easMsgID := easMessageRemoteID(summary)
		if easMsgID == "" {
			err = errors.New("该邮件缺少外网通道索引，请先同步账号后重试")
			break
		}
		err = s.getEASClient().ReplyMessage(ctx, acc.Endpoint, secret.Username, secret.Password, secret.DeviceID, secret.ProtocolVersion, secret.PolicyKey, easFolderRemoteID(folder), easMsgID, acc.DisplayName, acc.Email, replyTo, replyCc, input.Bcc, replySubject, input.Body, input.BodyHTML, attachments, s.makeEASPolicyUpdater(acc.ID, secret))
	case ProviderIMAP:
		err = s.replyIMAPMail(ctx, store, acc, secret, summary, input, attachments)
	default:
		err = fmt.Errorf("暂不支持的协议：%s", acc.Provider)
	}
	if err != nil {
		return err
	}
	verb := "replied"
	if input.ReplyAll {
		verb = "replied_all"
	}
	_ = store.MarkMessageLastVerb(summary.ID, verb)
	s.cleanupDraftAfterSend(ctx, store, acc, secret, input.DraftID)
	return nil
}

// ForwardMail 由用户在界面显式触发转发邮件（原生保留原邮件正文与原附件，支持 HTML 转发说明、内联截图、新附件与密送）。
func (s *MailService) ForwardMail(ctx context.Context, input ForwardMailInput) error {
	store, err := s.ensureStore()
	if err != nil {
		return err
	}
	summary, err := store.GetMessageSummary(input.MessageID)
	if err != nil {
		return fmt.Errorf("未找到待转发的原邮件：%w", err)
	}
	accountID := input.AccountID
	if accountID == "" {
		accountID = summary.AccountID
	}
	acc, err := store.GetAccount(accountID)
	if err != nil {
		return err
	}
	if acc.Paused {
		return errors.New("该账号当前已暂停使用，请在「设置 → 账号与发件人」恢复后再转发")
	}
	if acc.ReadOnlyMode {
		return errors.New("该账号当前开启了「只读保护模式」，请在「设置 → 账号与发件人」关闭只读保护后再转发")
	}
	attachments, err := loadOutgoingAttachmentsWithInline(input.AttachmentPaths, input.InlineAttachments)
	if err != nil {
		return err
	}
	attachments, err = s.resolveDraftAttachmentPayloads(ctx, store, input.DraftID, attachments)
	if err != nil {
		return err
	}
	secret, err := s.resolveValidSecret(ctx, acc)
	if err != nil {
		return err
	}
	switch acc.Provider {
	case ProviderExchangeGraph:
		err = s.graphClient.ForwardMessage(ctx, acc.Endpoint, secret.AccessToken, summary.RemoteID, input.To, input.Cc, input.Bcc, input.Body, input.BodyHTML, attachments)
	case ProviderExchangeEWS:
		_, err = s.runEWSDualWrite(ctx, acc,
			func(c context.Context) error {
				if strings.HasPrefix(summary.RemoteID, "eas:") {
					return errEASOnlyTarget
				}
				return s.ewsClient.ForwardMessage(c, acc.Endpoint, EWSAuthType(acc.AuthMode), secret.Username, secret.Password, summary.RemoteID, input.To, input.Cc, input.Bcc, input.Body, input.BodyHTML, attachments)
			},
			func(c context.Context) error {
				easSecret := s.ensureEASSecretReady(acc, secret)
				folder, easMsgID, resolveErr := s.resolveEASMessageTarget(c, store, acc, easSecret, summary)
				if resolveErr != nil {
					return resolveErr
				}
				fwdSubject := ensureSubjectPrefix(summary.Subject, "Fwd: ")
				return s.getEASClient().ForwardMessage(c, easEndpointForAccount(acc), easSecret.Username, easSecret.Password, easSecret.DeviceID, easSecret.ProtocolVersion, easSecret.PolicyKey, easFolderRemoteID(folder), easMsgID, acc.DisplayName, acc.Email, input.To, input.Cc, input.Bcc, fwdSubject, input.Body, input.BodyHTML, attachments, s.makeEASPolicyUpdater(acc.ID, easSecret))
			},
		)
	case ProviderExchangeEAS:
		folder, fErr := store.GetFolder(summary.FolderID)
		if fErr != nil {
			err = fmt.Errorf("未找到原邮件所属目录：%w", fErr)
			break
		}
		fwdSubject := ensureSubjectPrefix(summary.Subject, "Fwd: ")
		easMsgID := easMessageRemoteID(summary)
		if easMsgID == "" {
			err = errors.New("该邮件缺少外网通道索引，请先同步账号后重试")
			break
		}
		err = s.getEASClient().ForwardMessage(ctx, acc.Endpoint, secret.Username, secret.Password, secret.DeviceID, secret.ProtocolVersion, secret.PolicyKey, easFolderRemoteID(folder), easMsgID, acc.DisplayName, acc.Email, input.To, input.Cc, input.Bcc, fwdSubject, input.Body, input.BodyHTML, attachments, s.makeEASPolicyUpdater(acc.ID, secret))
	case ProviderIMAP:
		err = s.forwardIMAPMail(ctx, store, acc, secret, summary, input, attachments)
	default:
		err = fmt.Errorf("暂不支持的协议：%s", acc.Provider)
	}
	if err != nil {
		return err
	}
	_ = store.MarkMessageLastVerb(summary.ID, "forwarded")
	s.cleanupDraftAfterSend(ctx, store, acc, secret, input.DraftID)
	return nil
}

// DeleteMessage 安全软删除：将服务器邮件移入「已删除邮件（废纸篓）」，绝不执行不可逆硬删除。
func (s *MailService) DeleteMessage(ctx context.Context, messageID string) error {
	store, err := s.ensureStore()
	if err != nil {
		return err
	}
	summary, err := store.GetMessageSummary(messageID)
	if err != nil {
		return err
	}
	acc, err := store.GetAccount(summary.AccountID)
	if err != nil {
		return err
	}
	if acc.Paused {
		return errors.New("该账号当前已暂停使用，请在「设置 → 账号与发件人」恢复后再删除")
	}
	if acc.ReadOnlyMode {
		return errors.New("该账号当前开启了「只读保护模式」，请在「设置 → 账号与登录」关闭只读保护后再删除")
	}
	secret, err := s.resolveValidSecret(ctx, acc)
	if err != nil {
		return err
	}
	switch acc.Provider {
	case ProviderExchangeGraph:
		err = s.graphClient.MoveToDeletedItems(ctx, acc.Endpoint, secret.AccessToken, summary.RemoteID)
	case ProviderExchangeEWS:
		_, err = s.runEWSDualWrite(ctx, acc,
			func(c context.Context) error {
				if strings.HasPrefix(summary.RemoteID, "eas:") {
					return errEASOnlyTarget
				}
				return s.ewsClient.MoveToDeletedItems(c, acc.Endpoint, EWSAuthType(acc.AuthMode), secret.Username, secret.Password, summary.RemoteID)
			},
			func(c context.Context) error {
				easSecret := s.ensureEASSecretReady(acc, secret)
				srcFolder, easMsgID, resolveErr := s.resolveEASMessageTarget(c, store, acc, easSecret, summary)
				if resolveErr != nil {
					return resolveErr
				}
				deletedEASID := s.findDeletedFolderRemoteID(store, acc.ID, true)
				if deletedEASID == "" {
					return errors.New("未找到服务器「已删除邮件」文件夹，请先同步目录后再删除")
				}
				srcEASID := easFolderRemoteID(srcFolder)
				if srcEASID == deletedEASID {
					return nil
				}
				_, mErr := s.getEASClient().MoveMessages(c, easEndpointForAccount(acc), easSecret.Username, easSecret.Password, easSecret.DeviceID, easSecret.ProtocolVersion, easSecret.PolicyKey, []struct{ SrcMsgID, SrcFldID string }{
					{SrcMsgID: easMsgID, SrcFldID: srcEASID},
				}, deletedEASID, s.makeEASPolicyUpdater(acc.ID, easSecret))
				return mErr
			},
		)
	case ProviderExchangeEAS:
		srcFolder, fErr := store.GetFolder(summary.FolderID)
		if fErr != nil {
			err = fmt.Errorf("未找到原邮件所属目录：%w", fErr)
			break
		}
		deletedRemoteID := s.findDeletedFolderRemoteID(store, acc.ID, true)
		if deletedRemoteID == "" {
			err = errors.New("未找到服务器「已删除邮件」文件夹，为防止不可逆删除已中止操作")
			break
		}
		easMsgID := easMessageRemoteID(summary)
		if easMsgID == "" {
			err = errors.New("该邮件缺少外网通道索引，为防止不可逆删除已中止操作，请先同步账号后重试")
			break
		}
		if srcEASID := easFolderRemoteID(srcFolder); srcEASID != deletedRemoteID {
			_, err = s.getEASClient().MoveMessages(ctx, acc.Endpoint, secret.Username, secret.Password, secret.DeviceID, secret.ProtocolVersion, secret.PolicyKey, []struct{ SrcMsgID, SrcFldID string }{
				{SrcMsgID: easMsgID, SrcFldID: srcEASID},
			}, deletedRemoteID, s.makeEASPolicyUpdater(acc.ID, secret))
		}
	case ProviderIMAP:
		err = s.deleteIMAPMessage(ctx, store, acc, secret, summary)
	default:
		err = fmt.Errorf("暂不支持的协议：%s", acc.Provider)
	}
	if err != nil {
		return err
	}
	if !summary.IsRead {
		store.AdjustFolderUnreadDelta(summary.FolderID, -1)
	}
	err = store.DeleteMessageLocal(messageID)
	s.RefreshDockBadge()
	return err
}

// SetMessageRead 更新本地已读/未读状态；当账号未锁定只读保护时同步至 Exchange 服务器，并联动未读计数。
func (s *MailService) SetMessageRead(ctx context.Context, messageID string, isRead bool) error {
	store, err := s.ensureStore()
	if err != nil {
		return err
	}
	prevSummary, prevErr := store.GetMessageSummary(messageID)
	if err := store.MarkLocalRead(messageID, isRead); err != nil {
		return err
	}
	if prevErr == nil && prevSummary.IsRead != isRead && !prevSummary.LocalArchived {
		// 已归档邮件不计入收件箱未读数（归档时已扣减），避免重复扣减
		if isRead {
			store.AdjustFolderUnreadDelta(prevSummary.FolderID, -1)
		} else {
			store.AdjustFolderUnreadDelta(prevSummary.FolderID, 1)
		}
		s.RefreshDockBadge()
	}
	if prevErr != nil {
		return nil
	}
	acc, err := store.GetAccount(prevSummary.AccountID)
	if err != nil {
		return err
	}
	if acc.ReadOnlyMode {
		return nil
	}
	secret, err := s.resolveValidSecret(ctx, acc)
	if err != nil {
		return fmt.Errorf("已更新本地状态，但同步至服务器失败：%w", err)
	}
	var syncErr error
	easWriteAttempted := false
	switch acc.Provider {
	case ProviderExchangeGraph:
		syncErr = s.graphClient.SetReadStatus(ctx, acc.Endpoint, secret.AccessToken, prevSummary.RemoteID, isRead)
	case ProviderExchangeEWS:
		_, syncErr = s.runEWSDualWrite(ctx, acc,
			func(c context.Context) error {
				if strings.HasPrefix(prevSummary.RemoteID, "eas:") {
					// 该邮件系外网 EAS 通道收取，EWS 无法处理（未发起任何写请求），交由调度改走 EAS
					return errEASOnlyTarget
				}
				return s.ewsClient.SetReadStatus(c, acc.Endpoint, EWSAuthType(acc.AuthMode), secret.Username, secret.Password, prevSummary.RemoteID, isRead)
			},
			func(c context.Context) error {
				easWriteAttempted = true
				easSecret := s.ensureEASSecretReady(acc, secret)
				folder, easMsgID, resolveErr := s.resolveEASMessageTarget(c, store, acc, easSecret, prevSummary)
				if resolveErr != nil {
					return resolveErr
				}
				_, wErr := s.easItemWriteWithSelfHealResult(c, store, acc, easSecret, folder, prevSummary, easMsgID, func(cc context.Context, fldID, syncKey, msgID string, updater func(string)) (string, error) {
					return s.getEASClient().SetReadStatus(cc, easEndpointForAccount(acc), easSecret.Username, easSecret.Password, easSecret.DeviceID, easSecret.ProtocolVersion, easSecret.PolicyKey, fldID, syncKey, msgID, isRead, updater)
				})
				return wErr
			},
		)
	case ProviderExchangeEAS:
		easWriteAttempted = true
		folder, fErr := store.GetFolder(prevSummary.FolderID)
		if fErr != nil {
			syncErr = fmt.Errorf("未找到邮件所属目录：%w", fErr)
			break
		}
		easMsgID := easMessageRemoteID(prevSummary)
		if easMsgID == "" {
			syncErr = errors.New("该邮件缺少服务器索引，请先同步账号后重试")
			break
		}
		_, syncErr = s.easItemWriteWithSelfHealResult(ctx, store, acc, secret, folder, prevSummary, easMsgID, func(cc context.Context, fldID, syncKey, msgID string, updater func(string)) (string, error) {
			return s.getEASClient().SetReadStatus(cc, acc.Endpoint, secret.Username, secret.Password, secret.DeviceID, secret.ProtocolVersion, secret.PolicyKey, fldID, syncKey, msgID, isRead, updater)
		})
	case ProviderIMAP:
		if acc.Paused {
			return nil
		}
		if isRead {
			syncErr = s.getIMAPClient().SetFlags(ctx, imapAuthFor(acc, secret), imapRefFor(prevSummary), []imap.Flag{imap.FlagSeen}, nil)
		} else {
			syncErr = s.getIMAPClient().SetFlags(ctx, imapAuthFor(acc, secret), imapRefFor(prevSummary), nil, []imap.Flag{imap.FlagSeen})
		}
	}
	// EAS 自愈重试/补齐 ServerId 时会刷新目录快照并 upsert 服务器旧状态（此时服务器尚未被本次回写修改），
	// 可能把本地刚设置的 is_read 覆盖回旧值；这里以用户本次操作为准重新落库，保证本地与最终服务器状态一致。
	_ = store.MarkLocalRead(messageID, isRead)
	if syncErr != nil {
		if easWriteAttempted {
			return withEASWriteHint(syncErr)
		}
		return fmt.Errorf("已更新本地状态，但同步至服务器失败：%w", syncErr)
	}
	return nil
}

// ---- 文件夹管理与邮件移动 / 批处理 ----

// CreateFolder 在账号根目录或指定父文件夹下创建新目录并同步到服务器。
func (s *MailService) CreateFolder(ctx context.Context, input CreateFolderInput) (Folder, error) {
	store, err := s.ensureStore()
	if err != nil {
		return Folder{}, err
	}
	acc, err := store.GetAccount(input.AccountID)
	if err != nil {
		return Folder{}, err
	}
	if acc.ReadOnlyMode {
		return Folder{}, errors.New("该账号已开启只读保护锁，无法在服务器创建文件夹")
	}
	secret, err := s.resolveValidSecret(ctx, acc)
	if err != nil {
		return Folder{}, err
	}

	parentRemoteID := ""
	parentEASRemoteID := ""
	if strings.TrimSpace(input.ParentFolderID) != "" {
		parent, err := store.GetFolder(input.ParentFolderID)
		if err != nil {
			return Folder{}, fmt.Errorf("未找到父文件夹：%w", err)
		}
		if parent.AccountID != acc.ID {
			return Folder{}, errors.New("父文件夹与目标账号不匹配")
		}
		parentRemoteID = parent.RemoteID
		parentEASRemoteID = easFolderRemoteID(parent)
		if syntheticEWSFolderRemoteID(parentRemoteID) || syntheticEWSFolderRemoteID(parentEASRemoteID) {
			if acc.Provider != ProviderExchangeEWS || !syntheticEWSFolderRemoteID(parent.RemoteID) {
				return Folder{}, errors.New("占位父文件夹不能作为父目录发送")
			}
			resolved, rErr := s.resolvePlaceholderParentRemoteID(ctx, acc, secret, parent)
			if rErr != nil {
				return Folder{}, rErr
			}
			parentRemoteID = resolved
			if err := store.noteResolvedFolderRemoteID(parent.ID, acc.ID, resolved); err != nil {
				return Folder{}, err
			}
		}
	}

	var created Folder
	viaEAS := false
	switch acc.Provider {
	case ProviderExchangeGraph:
		created, err = s.graphClient.CreateFolder(ctx, acc.Endpoint, secret.AccessToken, acc.ID, parentRemoteID, input.DisplayName)
	case ProviderExchangeEWS:
		viaEAS, err = s.runEWSDualWrite(ctx, acc,
			func(c context.Context) error {
				var cErr error
				created, cErr = s.ewsClient.CreateFolder(c, acc.Endpoint, EWSAuthType(acc.AuthMode), secret.Username, secret.Password, acc.ID, parentRemoteID, input.DisplayName)
				return cErr
			},
			func(c context.Context) error {
				if err := rejectSyntheticFolderParent(parentEASRemoteID); err != nil {
					return err
				}
				easSecret := s.ensureEASSecretReady(acc, secret)
				var cErr error
				created, cErr = s.getEASClient().CreateFolder(c, acc.ID, easEndpointForAccount(acc), easSecret.Username, easSecret.Password, easSecret.DeviceID, easSecret.ProtocolVersion, easSecret.PolicyKey, parentEASRemoteID, input.DisplayName, s.makeEASPolicyUpdater(acc.ID, easSecret))
				return cErr
			},
		)
	case ProviderExchangeEAS:
		if err := rejectSyntheticFolderParent(parentEASRemoteID); err != nil {
			return Folder{}, err
		}
		created, err = s.getEASClient().CreateFolder(ctx, acc.ID, acc.Endpoint, secret.Username, secret.Password, secret.DeviceID, secret.ProtocolVersion, secret.PolicyKey, parentEASRemoteID, input.DisplayName, s.makeEASPolicyUpdater(acc.ID, secret))
	case ProviderIMAP:
		var mailbox string
		mailbox, err = s.getIMAPClient().CreateFolder(ctx, imapAuthFor(acc, secret), parentRemoteID, input.DisplayName)
		if err == nil {
			created = Folder{
				ID:             folderLocalID(acc.ID, mailbox),
				AccountID:      acc.ID,
				RemoteID:       mailbox,
				ParentRemoteID: parentRemoteID,
				DisplayName:    strings.TrimSpace(input.DisplayName),
				FolderType:     "custom",
			}
		}
	default:
		err = fmt.Errorf("暂不支持的协议：%s", acc.Provider)
	}
	if err != nil {
		return Folder{}, err
	}
	if hasEASFallback(acc) {
		merged, mErr := store.UpsertFoldersDual(acc.ID, []Folder{created}, viaEAS)
		if mErr != nil {
			return Folder{}, mErr
		}
		if len(merged) > 0 {
			return merged[0], nil
		}
		return created, nil
	}
	if err := store.UpsertFolders([]Folder{created}); err != nil {
		return Folder{}, err
	}
	return created, nil
}

// RenameFolder 重命名自定义文件夹并同步至服务器（禁止重命名收件箱/已发送等系统默认目录）。
func (s *MailService) RenameFolder(ctx context.Context, input RenameFolderInput) (Folder, error) {
	store, err := s.ensureStore()
	if err != nil {
		return Folder{}, err
	}
	folder, err := store.GetFolder(input.FolderID)
	if err != nil {
		return Folder{}, err
	}
	if folder.FolderType != "custom" {
		return Folder{}, errors.New("系统默认文件夹不允许重命名")
	}
	acc, err := store.GetAccount(folder.AccountID)
	if err != nil {
		return Folder{}, err
	}
	if acc.ReadOnlyMode {
		return Folder{}, errors.New("该账号已开启只读保护锁，无法重命名文件夹")
	}
	secret, err := s.resolveValidSecret(ctx, acc)
	if err != nil {
		return Folder{}, err
	}
	switch acc.Provider {
	case ProviderExchangeGraph:
		err = s.graphClient.RenameFolder(ctx, acc.Endpoint, secret.AccessToken, folder.RemoteID, input.DisplayName)
	case ProviderExchangeEWS:
		_, err = s.runEWSDualWrite(ctx, acc,
			func(c context.Context) error {
				return s.ewsClient.RenameFolder(c, acc.Endpoint, EWSAuthType(acc.AuthMode), secret.Username, secret.Password, folder.RemoteID, input.DisplayName)
			},
			func(c context.Context) error {
				easSecret := s.ensureEASSecretReady(acc, secret)
				fldEASID := easFolderRemoteID(folder)
				parentEASID := ""
				if folder.ParentRemoteID != "" {
					if allFolders, lErr := store.ListFolders(acc.ID); lErr == nil {
						for _, f := range allFolders {
							if f.RemoteID == folder.ParentRemoteID {
								parentEASID = easFolderRemoteID(f)
								break
							}
						}
					}
				}
				return s.getEASClient().RenameFolder(c, easEndpointForAccount(acc), easSecret.Username, easSecret.Password, easSecret.DeviceID, easSecret.ProtocolVersion, easSecret.PolicyKey, fldEASID, parentEASID, input.DisplayName, s.makeEASPolicyUpdater(acc.ID, easSecret))
			},
		)
	case ProviderExchangeEAS:
		parentEASID := ""
		if folder.ParentRemoteID != "" {
			if allFolders, lErr := store.ListFolders(acc.ID); lErr == nil {
				for _, f := range allFolders {
					if f.RemoteID == folder.ParentRemoteID {
						parentEASID = easFolderRemoteID(f)
						break
					}
				}
			}
		}
		err = s.getEASClient().RenameFolder(ctx, acc.Endpoint, secret.Username, secret.Password, secret.DeviceID, secret.ProtocolVersion, secret.PolicyKey, easFolderRemoteID(folder), parentEASID, input.DisplayName, s.makeEASPolicyUpdater(acc.ID, secret))
	case ProviderIMAP:
		renamed, rErr := s.renameIMAPFolder(ctx, store, acc, secret, folder, input.DisplayName)
		if rErr != nil {
			return Folder{}, rErr
		}
		return renamed, nil
	default:
		err = fmt.Errorf("暂不支持的协议：%s", acc.Provider)
	}
	if err != nil {
		return Folder{}, err
	}
	if err := store.RenameFolderLocal(folder.ID, input.DisplayName); err != nil {
		return Folder{}, err
	}
	return store.GetFolder(folder.ID)
}

// DeleteFolder 安全删除自定义文件夹（严禁删除收件箱/已发送/草稿/垃圾邮件/已删除邮件等系统目录）。
func (s *MailService) DeleteFolder(ctx context.Context, input DeleteFolderInput) error {
	store, err := s.ensureStore()
	if err != nil {
		return err
	}
	folder, err := store.GetFolder(input.FolderID)
	if err != nil {
		return err
	}
	if folder.FolderType != "custom" {
		return errors.New("系统默认文件夹受保护，禁止删除")
	}
	acc, err := store.GetAccount(folder.AccountID)
	if err != nil {
		return err
	}
	if acc.ReadOnlyMode {
		return errors.New("该账号已开启只读保护锁，无法删除文件夹")
	}
	secret, err := s.resolveValidSecret(ctx, acc)
	if err != nil {
		return err
	}
	switch acc.Provider {
	case ProviderExchangeGraph:
		err = s.graphClient.DeleteFolder(ctx, acc.Endpoint, secret.AccessToken, folder.RemoteID)
	case ProviderExchangeEWS:
		_, err = s.runEWSDualWrite(ctx, acc,
			func(c context.Context) error {
				return s.ewsClient.DeleteFolder(c, acc.Endpoint, EWSAuthType(acc.AuthMode), secret.Username, secret.Password, folder.RemoteID)
			},
			func(c context.Context) error {
				easSecret := s.ensureEASSecretReady(acc, secret)
				deletedEASID := s.findDeletedFolderRemoteID(store, acc.ID, true)
				return s.getEASClient().DeleteFolder(c, easEndpointForAccount(acc), easSecret.Username, easSecret.Password, easSecret.DeviceID, easSecret.ProtocolVersion, easSecret.PolicyKey, easFolderRemoteID(folder), deletedEASID, folder.DisplayName, s.makeEASPolicyUpdater(acc.ID, easSecret))
			},
		)
	case ProviderExchangeEAS:
		deletedRemoteID := s.findDeletedFolderRemoteID(store, acc.ID, true)
		err = s.getEASClient().DeleteFolder(ctx, acc.Endpoint, secret.Username, secret.Password, secret.DeviceID, secret.ProtocolVersion, secret.PolicyKey, easFolderRemoteID(folder), deletedRemoteID, folder.DisplayName, s.makeEASPolicyUpdater(acc.ID, secret))
	case ProviderIMAP:
		return s.deleteIMAPFolder(ctx, store, acc, secret, folder)
	default:
		err = fmt.Errorf("暂不支持的协议：%s", acc.Provider)
	}
	if err != nil {
		return err
	}
	return store.DeleteFolderLocal(folder.ID)
}

// MoveMessages 将单封或批量邮件移动到同账号下的目标文件夹（支持拖拽归类与右键移动）。
func (s *MailService) MoveMessages(ctx context.Context, input MoveMessagesInput) (int, error) {
	if len(input.MessageIDs) == 0 {
		return 0, nil
	}
	store, err := s.ensureStore()
	if err != nil {
		return 0, err
	}
	targetFolder, err := store.GetFolder(input.TargetFolderID)
	if err != nil {
		return 0, fmt.Errorf("未找到目标文件夹：%w", err)
	}
	acc, err := store.GetAccount(targetFolder.AccountID)
	if err != nil {
		return 0, err
	}
	if acc.ReadOnlyMode {
		return 0, errors.New("该账号已开启只读保护锁，无法移动服务器邮件")
	}
	secret, err := s.resolveValidSecret(ctx, acc)
	if err != nil {
		return 0, err
	}

	// 仅筛选属于同一账号且当前不在目标文件夹的邮件
	var validMsgs []MessageSummary
	for _, mid := range input.MessageIDs {
		m, gErr := store.GetMessageSummary(mid)
		if gErr != nil {
			continue
		}
		if m.AccountID != targetFolder.AccountID {
			return 0, errors.New("仅支持在同一邮箱账号内的文件夹之间移动邮件")
		}
		if m.FolderID == targetFolder.ID {
			continue
		}
		validMsgs = append(validMsgs, m)
	}
	if len(validMsgs) == 0 {
		return 0, nil
	}

	switch acc.Provider {
	case ProviderExchangeEWS:
		if syntheticEWSFolderRemoteID(targetFolder.RemoteID) {
			return 0, errors.New("目标文件夹尚未取得服务器 FolderId，请先同步目录后再移动")
		}
		var idMap map[string]string
		// 记录 EAS 闭包中动态解析出的 ServerId（老内网邮件初始 EASRemoteID 可能为空，经 resolveEASMessageTarget 补齐）
		resolvedEASIDs := make(map[string]string, len(validMsgs))
		viaEAS, mErr := s.runEWSDualWrite(ctx, acc,
			func(c context.Context) error {
				remoteIDs := make([]string, 0, len(validMsgs))
				for _, m := range validMsgs {
					if strings.HasPrefix(m.RemoteID, "eas:") {
						return errEASOnlyTarget
					}
					remoteIDs = append(remoteIDs, m.RemoteID)
				}
				var eErr error
				idMap, eErr = s.ewsClient.MoveMessages(c, acc.Endpoint, EWSAuthType(acc.AuthMode), secret.Username, secret.Password, remoteIDs, targetFolder.RemoteID)
				return eErr
			},
			func(c context.Context) error {
				easSecret := s.ensureEASSecretReady(acc, secret)
				targetEASID := easFolderRemoteID(targetFolder)
				if targetEASID == "" {
					return errors.New("目标文件夹缺少外网 EAS 索引，请先点击同步后再移动")
				}
				items := make([]struct{ SrcMsgID, SrcFldID string }, 0, len(validMsgs))
				for _, m := range validMsgs {
					srcFld, easMsgID, resolveErr := s.resolveEASMessageTarget(c, store, acc, easSecret, m)
					if resolveErr != nil {
						return resolveErr
					}
					resolvedEASIDs[m.ID] = easMsgID
					items = append(items, struct{ SrcMsgID, SrcFldID string }{
						SrcMsgID: easMsgID,
						SrcFldID: easFolderRemoteID(srcFld),
					})
				}
				var eErr error
				idMap, eErr = s.getEASClient().MoveMessages(c, easEndpointForAccount(acc), easSecret.Username, easSecret.Password, easSecret.DeviceID, easSecret.ProtocolVersion, easSecret.PolicyKey, items, targetEASID, s.makeEASPolicyUpdater(acc.ID, easSecret))
				return eErr
			},
		)
		if mErr != nil {
			return 0, mErr
		}
		for _, m := range validMsgs {
			key := m.RemoteID
			if viaEAS {
				// 优先用本次动态解析出的 ServerId 查映射，否则老内网邮件（初始无 EASRemoteID）会丢失新 eas_remote_id
				key = resolvedEASIDs[m.ID]
				if key == "" {
					key = easMessageRemoteID(m)
				}
			}
			newRemote := idMap[key]
			_ = store.MoveMessageLocalDual(m.ID, targetFolder.ID, newRemote, viaEAS)
			if !m.IsRead {
				store.AdjustFolderUnreadDelta(m.FolderID, -1)
				store.AdjustFolderUnreadDelta(targetFolder.ID, 1)
			}
		}
	case ProviderExchangeGraph:
		for _, m := range validMsgs {
			newRemote, mErr := s.graphClient.MoveMessage(ctx, acc.Endpoint, secret.AccessToken, m.RemoteID, targetFolder.RemoteID)
			if mErr != nil {
				return 0, mErr
			}
			_ = store.MoveMessageLocal(m.ID, targetFolder.ID, newRemote)
			if !m.IsRead {
				store.AdjustFolderUnreadDelta(m.FolderID, -1)
				store.AdjustFolderUnreadDelta(targetFolder.ID, 1)
			}
		}
	case ProviderExchangeEAS:
		targetEASID := easFolderRemoteID(targetFolder)
		if targetEASID == "" {
			return 0, errors.New("目标文件夹缺少外网 EAS 索引，请先点击同步后再移动")
		}
		items := make([]struct{ SrcMsgID, SrcFldID string }, 0, len(validMsgs))
		for _, m := range validMsgs {
			srcFld, fErr := store.GetFolder(m.FolderID)
			if fErr != nil {
				return 0, fmt.Errorf("未找到邮件所属目录：%w", fErr)
			}
			srcEASID := easFolderRemoteID(srcFld)
			easID := easMessageRemoteID(m)
			if srcEASID == "" || easID == "" {
				return 0, errors.New("部分邮件缺少外网 EAS 索引，请先点击同步账号后再移动")
			}
			items = append(items, struct{ SrcMsgID, SrcFldID string }{
				SrcMsgID: easID,
				SrcFldID: srcEASID,
			})
		}
		if len(items) == 0 {
			return 0, errors.New("没有可移动的邮件")
		}
		idMap, mErr := s.getEASClient().MoveMessages(ctx, acc.Endpoint, secret.Username, secret.Password, secret.DeviceID, secret.ProtocolVersion, secret.PolicyKey, items, targetEASID, s.makeEASPolicyUpdater(acc.ID, secret))
		if mErr != nil {
			return 0, mErr
		}
		for _, m := range validMsgs {
			newRemote := idMap[easMessageRemoteID(m)]
			_ = store.MoveMessageLocalDual(m.ID, targetFolder.ID, newRemote, true)
			if !m.IsRead {
				store.AdjustFolderUnreadDelta(m.FolderID, -1)
				store.AdjustFolderUnreadDelta(targetFolder.ID, 1)
			}
		}
	case ProviderIMAP:
		for _, m := range validMsgs {
			if mErr := s.moveIMAPMessage(ctx, store, acc, secret, m, targetFolder); mErr != nil {
				return 0, mErr
			}
			if !m.IsRead {
				store.AdjustFolderUnreadDelta(m.FolderID, -1)
				store.AdjustFolderUnreadDelta(targetFolder.ID, 1)
			}
		}
	default:
		return 0, fmt.Errorf("暂不支持的协议：%s", acc.Provider)
	}

	s.RefreshDockBadge()
	return len(validMsgs), nil
}

// BatchSetRead 批量标记邮件为已读或未读。
func (s *MailService) BatchSetRead(ctx context.Context, input BatchReadInput) error {
	for _, id := range input.MessageIDs {
		if err := s.SetMessageRead(ctx, id, input.IsRead); err != nil {
			return err
		}
	}
	return nil
}

// BatchDeleteMessages 批量安全软删除（逐封移入服务器「已删除邮件」）。
func (s *MailService) BatchDeleteMessages(ctx context.Context, input BatchDeleteInput) error {
	for _, id := range input.MessageIDs {
		if err := s.DeleteMessage(ctx, id); err != nil {
			return err
		}
	}
	return nil
}

// alignFoldersToStoredIDs 把本次同步看到的目录改成数据库里同一 remote id 的实际 id。
func alignFoldersToStoredIDs(stored, incoming []Folder) []Folder {
	byRemote := make(map[string]string, len(stored))
	for _, folder := range stored {
		remoteID := strings.TrimSpace(folder.RemoteID)
		if remoteID == "" || folder.ID == "" {
			continue
		}
		byRemote[remoteID] = folder.ID
	}
	out := make([]Folder, len(incoming))
	copy(out, incoming)
	for i := range out {
		if id := byRemote[strings.TrimSpace(out[i].RemoteID)]; id != "" {
			out[i].ID = id
		}
	}
	return out
}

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
	if hasEASFallback(acc) {
		mergedFolders, mErr := store.UpsertFoldersDual(acc.ID, folders, viaEAS)
		if mErr != nil {
			return SyncResult{}, mErr
		}
		folders = mergedFolders
	} else {
		if err := store.UpsertFolders(folders); err != nil {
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
	syncedFolderIDs := make([]string, 0, 8)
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
			return SyncResult{}, persistErr
		}
		if pageErr != nil {
			if f.FolderType == "inbox" {
				_ = store.UpdateAccountSyncStatus(accountID, "error", pageErr.Error(), 0)
				emitSyncProgress(accountID, "error", pageErr.Error())
				return SyncResult{}, pageErr
			}
			continue
		}
		_ = pageViaEAS
		syncedFolderIDs = append(syncedFolderIDs, f.ID)
		syncedTotal += len(page.Messages)
		if f.FolderType == "inbox" && page.HasMore {
			hasMore = true
		}
	}

	if acc.Provider == ProviderExchangeEAS {
		store.RecalculateAccountFolderUnreadCounts(acc.ID)
	} else if viaEAS {
		for _, fid := range syncedFolderIDs {
			store.RecalculateFolderUnreadCount(fid)
		}
	}
	// 同步后自愈历史遗留的未读计数漂移（仅 EWS/EAS 且本地覆盖完整的文件夹；Graph/IMAP 以服务器统计为准）
	s.healExchangeAccountUnreadCounts(store, acc)

	now := time.Now().UnixMilli()
	_ = store.UpdateAccountSyncStatus(accountID, "idle", "", now)
	msg := fmt.Sprintf("已完成只读同步：更新 %d 个文件夹、%d 封近 %d 天邮件元数据", len(folders), syncedTotal, acc.SyncWindowDays)
	if viaEAS && acc.Provider == ProviderExchangeEWS {
		msg = fmt.Sprintf("已通过免 VPN 通道 (EAS) 同步：更新 %d 个文件夹、%d 封近 %d 天邮件", len(folders), syncedTotal, acc.SyncWindowDays)
	} else if acc.Provider == ProviderIMAP {
		msg = fmt.Sprintf("已完成同步：更新 %d 个文件夹、新增 %d 封邮件元数据", len(folders), syncedTotal)
	}
	emitSyncProgress(accountID, "done", msg)
	s.RefreshDockBadge()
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
	secret, err := s.resolveValidSecret(ctx, acc)
	if err != nil {
		return SyncResult{}, err
	}
	var persistErr error
	page, viaEAS, err := s.fetchFolderPageDualWithPersist(ctx, acc, secret, folder, "", 50, func(fetched RemoteMessagePage, fetchedViaEAS bool) error {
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
	if acc.Provider == ProviderExchangeEAS || viaEAS {
		store.RecalculateFolderUnreadCount(folder.ID)
	}
	s.healExchangeAccountUnreadCounts(store, acc, folder.ID)
	s.RefreshDockBadge()
	return SyncResult{
		AccountID:    accountID,
		FolderCount:  1,
		SyncedCount:  len(page.Messages),
		HasMoreOlder: page.HasMore,
		Message:      fmt.Sprintf("已刷新「%s」，拉取 %d 封元数据", folder.DisplayName, len(page.Messages)),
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
		if shouldUseDualMessageStore(acc, false) {
			if err := store.UpsertMessageSummariesDual(page.Messages, false); err != nil {
				return SyncResult{}, err
			}
		} else {
			if err := store.UpsertMessageSummaries(page.Messages); err != nil {
				return SyncResult{}, err
			}
		}
		nextStoredCursor := encodeFolderCursor(acc.Provider, false, page.NextCursor)
		_ = store.UpdateFolderCursor(folder.ID, nextStoredCursor, page.HasMore)
	}
	if acc.Provider == ProviderExchangeEAS || viaEAS {
		store.RecalculateFolderUnreadCount(folder.ID)
	}
	s.healExchangeAccountUnreadCounts(store, acc, folder.ID)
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
			fldEASID = easFolderRemoteID(latest)
			if fldEASID == "" {
				return RemoteMessagePage{}, errors.New("该文件夹尚未与外网免 VPN 目录对齐，请先同步账号")
			}
			page, fErr := s.getEASClient().FetchFolderMessages(
				ctx, acc.ID, folder.ID, fldEASID, easEndpointForAccount(acc),
				secret.Username, secret.Password, secret.DeviceID, secret.ProtocolVersion, secret.PolicyKey,
				windowDays, cursor, 50, s.makeEASPolicyUpdater(acc.ID, secret),
			)
			if fErr != nil {
				return RemoteMessagePage{}, fErr
			}
			current, cErr := store.GetFolder(folder.ID)
			if cErr != nil || current.AccountID != acc.ID || easFolderRemoteID(current) != fldEASID {
				return RemoteMessagePage{}, errors.New("同步期间目录映射已变化，请重试")
			}
			if nextSK := strings.TrimSpace(page.NextCursor); nextSK != "" && nextSK != "0" {
				_ = store.UpdateFolderEASSyncKey(folder.ID, fldEASID, nextSK)
				_ = store.SyncFolderEASCursorOnFullSync(folder.ID, fldEASID, windowDays, nextSK, page.HasMore)
			}
			if syncFromZero {
				_ = store.InvalidateFolderEASRemoteIDs(acc.ID, folder.ID)
			}
			if len(page.Messages) > 0 {
				_ = store.UpsertMessageSummariesDual(page.Messages, true)
			}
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

// ---- L2 正文按需拉取与 LRU 缓存 ----

func addressListHasEmail(list []EmailAddress) bool {
	for _, item := range list {
		if normalizeRecipientSMTPEmail(item.Email) != "" {
			return true
		}
	}
	return false
}

func cloneAddressesNormalized(list []EmailAddress) []EmailAddress {
	if len(list) == 0 {
		return []EmailAddress{}
	}
	out := make([]EmailAddress, 0, len(list))
	for _, item := range list {
		email := normalizeRecipientSMTPEmail(item.Email)
		name := strings.TrimSpace(item.Name)
		if name == "" && email == "" {
			continue
		}
		out = append(out, EmailAddress{Name: item.Name, Email: email})
	}
	return out
}

// mergeSiblingRecipientList 按目标条目逐项补空：保留目标全部原有条目与已解析邮箱，
// 仅在顺序、长度、唯一姓名一致且无邮箱冲突时填补缺邮箱条目；目标为空时才整体采纳已解析副本。
func mergeSiblingRecipientList(target, source []EmailAddress) []EmailAddress {
	if len(source) == 0 || !addressListHasEmail(source) {
		return target
	}
	if len(target) == 0 {
		return cloneAddressesNormalized(source)
	}
	if len(target) != len(source) {
		return target
	}
	counts := make(map[string]int, len(target))
	for i := range target {
		na := strings.TrimSpace(target[i].Name)
		nb := strings.TrimSpace(source[i].Name)
		if na == "" || nb == "" || !strings.EqualFold(na, nb) {
			return target
		}
		ea := normalizeRecipientSMTPEmail(target[i].Email)
		eb := normalizeRecipientSMTPEmail(source[i].Email)
		if ea != "" && eb != "" && !strings.EqualFold(ea, eb) {
			return target
		}
		counts[strings.ToLower(na)]++
	}
	out := append([]EmailAddress(nil), target...)
	for i := range out {
		ea := normalizeRecipientSMTPEmail(out[i].Email)
		eb := normalizeRecipientSMTPEmail(source[i].Email)
		key := strings.ToLower(strings.TrimSpace(out[i].Name))
		if ea == "" && eb != "" && counts[key] == 1 {
			out[i].Email = eb
		}
	}
	return out
}

// mergeUpsertedRecipientList 用于 L1 摘要覆盖写入时保护已有有效邮箱与纯占位条目（严守 #32：空 DisplayTo 不覆盖已回填地址）。
func mergeUpsertedRecipientList(existing, incoming []EmailAddress) []EmailAddress {
	if len(incoming) == 0 && len(existing) > 0 {
		return existing
	}
	if addressListHasEmail(existing) {
		if !addressListHasEmail(incoming) {
			return existing
		}
		if len(incoming) < len(existing) && missingRecipientEmail(existing, nil) {
			return mergeSiblingRecipientList(existing, incoming)
		}
		return adoptRemoteRecipientListChecked(existing, incoming, false)
	}
	return nonNilAddresses(incoming)
}

func adoptRemoteRecipientList(local, remote []EmailAddress) []EmailAddress {
	return adoptRemoteRecipientListChecked(local, remote, false)
}

// 同一封邮件再次补拉时，仅在顺序、长度与姓名均一致且不重名时保留已知有效地址；
// 当本次远端目录查找失败或已有未解析占位与有效地址混合时，绝不通过删除条目凑成完整列表。
func adoptRemoteRecipientListChecked(local, remote []EmailAddress, lookupFailed bool) []EmailAddress {
	if len(remote) == 0 || (!addressListHasEmail(remote) && addressListHasEmail(local)) {
		return local
	}
	if lookupFailed && len(local) > 0 && len(remote) != len(local) {
		return mergeSiblingRecipientList(local, remote)
	}
	if addressListHasEmail(local) && len(remote) < len(local) && missingRecipientEmail(local, nil) {
		return mergeSiblingRecipientList(local, remote)
	}
	out := append([]EmailAddress(nil), remote...)
	if !addressListHasEmail(local) || len(local) != len(out) {
		return out
	}
	counts := make(map[string]int, len(out))
	for i, item := range out {
		na := strings.TrimSpace(item.Name)
		nb := strings.TrimSpace(local[i].Name)
		if na != nb {
			if lookupFailed {
				return local
			}
			return out
		}
		ea := normalizeRecipientSMTPEmail(item.Email)
		eb := normalizeRecipientSMTPEmail(local[i].Email)
		if ea != "" && eb != "" && !strings.EqualFold(ea, eb) {
			if lookupFailed {
				return local
			}
			return out
		}
		counts[strings.ToLower(na)]++
	}
	for i, item := range out {
		na := strings.TrimSpace(item.Name)
		ea := normalizeRecipientSMTPEmail(item.Email)
		eb := normalizeRecipientSMTPEmail(local[i].Email)
		if ea == "" && na != "" && counts[strings.ToLower(na)] == 1 && eb != "" {
			out[i].Email = eb
		}
	}
	return out
}

func columnNeedsBackfill(list []EmailAddress) bool {
	return len(list) == 0 || missingRecipientEmail(list, nil)
}

func missingRecipientEmail(to, cc []EmailAddress) bool {
	for _, list := range [][]EmailAddress{to, cc} {
		for _, r := range list {
			if isExchangeDN(r.Email) || (strings.TrimSpace(r.Name) != "" && normalizeRecipientSMTPEmail(r.Email) == "") {
				return true
			}
		}
	}
	return false
}

const recipientFetchWarning = "收件人地址获取不完整"

func applyMessageRecipients(store *MailStore, summary *MessageSummary, remote RemoteBodyResult) ([]string, string) {
	finalTo, finalCc, finalChecked, syncedIDs, err := store.ApplyMessageRecipientsTx(
		summary.ID,
		remote.To,
		remote.Cc,
		remote.RecipientLookupFailed,
	)
	if err != nil {
		summary.To = adoptRemoteRecipientListChecked(summary.To, remote.To, remote.RecipientLookupFailed)
		summary.Cc = adoptRemoteRecipientListChecked(summary.Cc, remote.Cc, remote.RecipientLookupFailed)
		return nil, "收件人地址未能保存到本机"
	}
	summary.To = finalTo
	summary.Cc = finalCc
	if !finalChecked {
		return syncedIDs, recipientFetchWarning
	}
	return syncedIDs, ""
}

func (s *MailService) healCachedRecipients(ctx context.Context, store *MailStore, summary *MessageSummary) ([]string, string) {
	var siblingIDs []string
	if columnNeedsBackfill(summary.To) || columnNeedsBackfill(summary.Cc) {
		checkedRecently, ids, err := store.HealRecipientsFromSiblings(summary)
		if err == nil {
			siblingIDs = ids
			if !missingRecipientEmail(summary.To, summary.Cc) || checkedRecently {
				return siblingIDs, ""
			}
		}
	}
	if !missingRecipientEmail(summary.To, summary.Cc) {
		if len(siblingIDs) == 0 && (addressListHasEmail(summary.To) || addressListHasEmail(summary.Cc)) {
			siblingIDs = store.ConfirmedSiblingIDs(summary.ID)
		}
		return siblingIDs, ""
	}
	if store.recipientsRecentlyChecked(summary.ID) {
		if len(siblingIDs) == 0 && (addressListHasEmail(summary.To) || addressListHasEmail(summary.Cc)) {
			siblingIDs = store.ConfirmedSiblingIDs(summary.ID)
		}
		return siblingIDs, ""
	}
	failReconcile := func() ([]string, string) {
		if healthy, ids, err := store.ReconcileFailedRecipientHeal(summary); err == nil {
			if healthy {
				return ids, ""
			}
			return ids, recipientFetchWarning
		}
		return siblingIDs, recipientFetchWarning
	}
	acc, err := store.GetAccount(summary.AccountID)
	if err != nil || acc.Paused {
		return failReconcile()
	}
	healCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	secret, err := s.resolveValidSecret(healCtx, acc)
	if err != nil {
		return failReconcile()
	}
	remote, _, err := s.fetchRemoteMessage(healCtx, store, acc, secret, *summary, true)
	if err != nil {
		return failReconcile()
	}
	return applyMessageRecipients(store, summary, remote)
}

// GetMessageDetail 获取邮件完整详情：命中本地 L2 缓存则秒开，未命中则按需拉取正文与附件清单，并解析 cid: 内嵌图片与同主题会话脉络。
func (s *MailService) GetMessageDetail(ctx context.Context, messageID string) (MessageDetail, error) {
	store, err := s.ensureStore()
	if err != nil {
		return MessageDetail{}, err
	}
	summary, err := store.GetMessageSummary(messageID)
	if err != nil {
		return MessageDetail{}, err
	}
	if aiMeta, ok, aErr := store.GetMessageAIMeta(messageID); aErr == nil && ok {
		cp := aiMeta
		summary.AI = &cp
	}
	if bodyType, bodyHTML, bodyText, ok, err := store.GetCachedBodyChecked(messageID, summary); err == nil && ok {
		syncedIDs, warning := s.healCachedRecipients(ctx, store, &summary)
		atts, _ := store.ListAttachments(messageID)
		threadMsgs, _ := store.ListConversationMessages(summary.AccountID, summary.ConversationID, summary.ID)
		summary.BodyCached = true
		if bodyType == "html" && htmlHasUnresolvedInlineImages(bodyHTML) {
			bodyHTML = s.resolveInlineCIDImages(ctx, summary, bodyHTML, atts)
		}
		return MessageDetail{
			MessageSummary:    summary,
			RecipientWarning:  warning,
			SyncedSiblingIDs:  syncedIDs,
			BodyType:          bodyType,
			BodyHTML:          bodyHTML,
			BodyText:          bodyText,
			Attachments:       atts,
			Bcc:               store.GetCachedBodyBcc(messageID),
			ThreadMessages:    threadMsgs,
			FetchedFromRemote: false,
		}, nil
	}

	acc, err := store.GetAccount(summary.AccountID)
	if err != nil {
		return MessageDetail{}, err
	}
	secret, err := s.resolveValidSecret(ctx, acc)
	if err != nil {
		return MessageDetail{}, err
	}

	remote, viaEAS, err := s.fetchRemoteMessage(ctx, store, acc, secret, summary, false)
	if err != nil {
		return MessageDetail{}, err
	}
	if !viaEAS && checkFetchedBodyOwnership(summary, remote, false) == easOwnershipMismatch {
		return MessageDetail{}, errors.New("服务器返回的邮件正文/附件与本地摘要归属不一致，已拒绝写入缓存，请刷新同步后重试")
	}
	if err := store.saveFetchedBody(summary, remote, viaEAS, acc.MaxBodyCacheMB); err != nil {
		return MessageDetail{}, err
	}
	var syncedIDs []string
	warning := ""
	if len(remote.To) > 0 || len(remote.Cc) > 0 || acc.Provider == ProviderExchangeEWS || missingRecipientEmail(summary.To, summary.Cc) {
		syncedIDs, warning = applyMessageRecipients(store, &summary, remote)
	} else if addressListHasEmail(summary.To) || addressListHasEmail(summary.Cc) {
		syncedIDs = store.ConfirmedSiblingIDs(summary.ID)
	}
	if remote.IsAutomated {
		_ = store.SetMessageAutomated(summary.ID, true)
	}
	if len(remote.Attachments) > 0 {
		_ = store.UpsertAttachments(summary.ID, remote.Attachments)
	}
	atts, _ := store.ListAttachments(summary.ID)
	threadMsgs, _ := store.ListConversationMessages(summary.AccountID, summary.ConversationID, summary.ID)
	summary.BodyCached = true
	renderedHTML := remote.BodyHTML
	if remote.BodyType == "html" && htmlHasUnresolvedInlineImages(renderedHTML) {
		renderedHTML = s.resolveInlineCIDImages(ctx, summary, renderedHTML, atts)
	}
	return MessageDetail{
		MessageSummary:    summary,
		RecipientWarning:  warning,
		SyncedSiblingIDs:  syncedIDs,
		BodyType:          remote.BodyType,
		BodyHTML:          renderedHTML,
		BodyText:          remote.BodyText,
		Attachments:       atts,
		Bcc:               remote.Bcc,
		ThreadMessages:    threadMsgs,
		FetchedFromRemote: true,
	}, nil
}

func (s *MailService) fetchRemoteMessage(
	ctx context.Context,
	store *MailStore,
	acc Account,
	secret AccountSecret,
	summary MessageSummary,
	recipientsOnly bool,
) (RemoteBodyResult, bool, error) {
	var (
		viaEAS bool
		remote RemoteBodyResult
		err    error
	)
	switch acc.Provider {
	case ProviderExchangeGraph:
		remote, err = s.graphClient.FetchMessageBody(ctx, acc.Endpoint, summary.ID, summary.RemoteID, secret.AccessToken)
	case ProviderExchangeEWS:
		viaEAS, err = s.runEWSDual(ctx, acc,
			func(c context.Context) error {
				if strings.HasPrefix(summary.RemoteID, "eas:") {
					// 刚切回内网且该邮件是外网收的，先回退走 EAS 或提示同步
					return errors.New("dial tcp fallback")
				}
				var eErr error
				if recipientsOnly {
					remote, eErr = s.ewsClient.FetchMessageRecipients(c, acc.Endpoint, EWSAuthType(acc.AuthMode), secret.Username, secret.Password, summary.RemoteID)
				} else {
					remote, eErr = s.ewsClient.FetchMessageBody(c, acc.Endpoint, EWSAuthType(acc.AuthMode), secret.Username, secret.Password, summary.ID, summary.RemoteID)
				}
				return eErr
			},
			func(c context.Context) error {
				easSecret := s.ensureEASSecretReady(acc, secret)
				var eErr error
				remote, eErr = s.fetchEASMessageBodyWithSelfHeal(c, store, acc, easSecret, summary)
				return eErr
			},
		)
	case ProviderExchangeEAS:
		viaEAS = true
		remote, err = s.fetchEASMessageBodyWithSelfHeal(ctx, store, acc, secret, summary)
	case ProviderIMAP:
		remote, err = s.getIMAPClient().FetchMessageBody(ctx, imapAuthFor(acc, secret), summary.ID, imapRefFor(summary))
	default:
		err = fmt.Errorf("暂不支持的协议：%s", acc.Provider)
	}
	return remote, viaEAS, err
}

const missingInlineImageSVG = `<svg xmlns="http://www.w3.org/2000/svg" width="178" height="60" viewBox="0 0 178 60"><rect width="178" height="60" rx="8" fill="#f4f4f5"/><g fill="none" stroke="#a1a1aa" stroke-width="1.6" stroke-linejoin="round" transform="translate(16,18)"><rect x="0.8" y="3" width="22.4" height="18" rx="2"/><circle cx="8" cy="9" r="1.8" fill="#a1a1aa" stroke="none"/><path d="M1.5 17.5l5.2-4.4 3.6 2.8 2.8-2.2 7.4 5.2"/></g><text x="50" y="36" fill="#71717a" font-size="13" font-family="-apple-system,PingFang SC,sans-serif">图片未随邮件附带</text></svg>`

var (
	missingInlineImageSrc = "data:image/svg+xml;base64," + base64.StdEncoding.EncodeToString([]byte(missingInlineImageSVG))
	inlineImgTagPattern   = regexp.MustCompile(`(?i)<img\b[^>]*>`)
	inlineVMLImagePattern = regexp.MustCompile(`(?i)<v:imagedata\b[^>]*>`)
	inlineSrcAttrPattern  = regexp.MustCompile(`(?i)\bsrc\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s"'>]+))`)
	outlookCIDSpanPattern = regexp.MustCompile(`(?i)<span\b[^>]*\bid\s*=\s*["']cid:([^"']+)["'][^>]*>\s*&lt;\s*([^<&]+?)\s*&gt;\s*</span>`)
	cidImageAnchorPattern = regexp.MustCompile(`(?is)<a\b[^>]*\bhref\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s>]+))[^>]*>(.*?)</a>`)
	anchorTagStripPattern = regexp.MustCompile(`(?s)<[^>]*>`)
)

func htmlHasUnresolvedInlineImages(htmlBody string) bool {
	lower := strings.ToLower(htmlBody)
	return strings.Contains(lower, "cid:") || strings.Contains(lower, "file:")
}

// resolveInlineCIDImages 把正文里的 cid:、file:// 图片，以及指向图片附件的 cid 链接换成可显示的 data URI。
// TIFF 会转成 PNG。对不上附件字节的本地路径改为说明图片未随邮件附带。
func (s *MailService) resolveInlineCIDImages(ctx context.Context, _ MessageSummary, htmlBody string, atts []AttachmentMeta) string {
	if !htmlHasUnresolvedInlineImages(htmlBody) {
		return htmlBody
	}
	return applyInlineImageSources(htmlBody, s.inlineImageDataURIs(ctx, htmlBody, atts))
}

func (s *MailService) inlineImageDataURIs(ctx context.Context, htmlBody string, atts []AttachmentMeta) map[string]string {
	if len(atts) == 0 {
		return nil
	}
	lowerHTML := strings.ToLower(htmlBody)
	byKey := map[string]string{}
	clashes := map[string]struct{}{}
	for _, att := range atts {
		if att.SizeBytes > maxInlineImageBytes {
			continue
		}
		keys := inlineImageKeys(att)
		if !htmlReferencesAnyKey(lowerHTML, keys) {
			continue
		}
		data := s.readInlineAttachmentBytes(ctx, att)
		if len(data) == 0 {
			continue
		}
		ct := inlineImageContentType(att, data)
		displayCT, displayBytes := displayInlineImage(ct, data)
		if displayCT == "" || len(displayBytes) == 0 {
			continue
		}
		uri := "data:" + displayCT + ";base64," + base64.StdEncoding.EncodeToString(displayBytes)
		for _, key := range keys {
			addInlineImageKey(byKey, clashes, key, uri)
		}
	}
	return byKey
}

func (s *MailService) readInlineAttachmentBytes(ctx context.Context, att AttachmentMeta) []byte {
	if att.Downloaded && att.LocalPath != "" {
		if raw, err := os.ReadFile(att.LocalPath); err == nil && len(raw) > 0 {
			return raw
		}
	}
	if strings.TrimSpace(att.ID) == "" {
		return nil
	}
	downloaded, err := s.DownloadAttachment(ctx, att.ID)
	if err != nil || downloaded.LocalPath == "" {
		return nil
	}
	raw, err := os.ReadFile(downloaded.LocalPath)
	if err != nil {
		return nil
	}
	return raw
}

func inlineImageKeys(att AttachmentMeta) []string {
	var keys []string
	push := func(raw string) {
		raw = strings.TrimSpace(strings.Trim(raw, "<>"))
		if raw == "" {
			return
		}
		keys = append(keys, raw)
		if base := fileURLBase(raw); base != "" && !strings.EqualFold(base, raw) {
			keys = append(keys, base)
		}
		if i := strings.Index(raw, "@"); i > 0 {
			keys = append(keys, raw[:i])
		}
	}
	push(att.ContentID)
	push(att.Name)
	push(att.ContentLocation)
	return keys
}

func htmlReferencesAnyKey(lowerHTML string, keys []string) bool {
	for _, key := range keys {
		key = strings.ToLower(strings.TrimSpace(key))
		if len(key) >= 3 && strings.Contains(lowerHTML, key) {
			return true
		}
	}
	return false
}

func addInlineImageKey(dst map[string]string, clashes map[string]struct{}, key, uri string) {
	key = strings.ToLower(strings.TrimSpace(strings.Trim(key, "<>")))
	if len(key) < 3 || uri == "" {
		return
	}
	if _, clash := clashes[key]; clash {
		return
	}
	if prev, ok := dst[key]; ok && prev != uri {
		delete(dst, key)
		clashes[key] = struct{}{}
		return
	}
	dst[key] = uri
}

func inlineImageContentType(att AttachmentMeta, data []byte) string {
	ct := strings.TrimSpace(att.ContentType)
	if i := strings.Index(ct, ";"); i >= 0 {
		ct = strings.TrimSpace(ct[:i])
	}
	if strings.HasPrefix(strings.ToLower(ct), "image/") {
		return ct
	}
	if len(data) > 0 {
		detected := http.DetectContentType(data)
		if i := strings.Index(detected, ";"); i >= 0 {
			detected = detected[:i]
		}
		if strings.HasPrefix(detected, "image/") {
			return detected
		}
	}
	for _, name := range []string{att.Name, fileURLBase(att.ContentLocation)} {
		ext := strings.ToLower(filepath.Ext(name))
		if ext == "" || ext == ".tmp" {
			continue
		}
		if guessed := mime.TypeByExtension(ext); strings.HasPrefix(guessed, "image/") {
			return guessed
		}
	}
	return ""
}

// displayInlineImage 把网页视图无法绘制的 TIFF 转成 PNG，其余可显示的图片保持原格式。
func displayInlineImage(ct string, data []byte) (string, []byte) {
	if len(data) == 0 {
		return "", nil
	}
	norm := strings.ToLower(strings.TrimSpace(ct))
	if i := strings.Index(norm, ";"); i >= 0 {
		norm = strings.TrimSpace(norm[:i])
	}
	switch norm {
	case "image/jpeg", "image/jpg", "image/pjpeg":
		return "image/jpeg", data
	case "image/tiff", "image/x-tiff", "image/tif":
		pngBytes, err := tiffToPNG(data)
		if err != nil || len(pngBytes) == 0 {
			return "", nil
		}
		return "image/png", pngBytes
	default:
		if norm == "" {
			return "", nil
		}
		return norm, data
	}
}

func tiffToPNG(data []byte) ([]byte, error) {
	img, err := tiff.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func fileURLBase(raw string) string {
	s := strings.TrimSpace(html.UnescapeString(raw))
	s = strings.ReplaceAll(s, "\\", "/")
	if strings.Contains(strings.ToLower(s), "://") {
		if u, err := url.Parse(s); err == nil && u.Path != "" {
			if unesc, err2 := url.PathUnescape(u.Path); err2 == nil && unesc != "" {
				s = unesc
			} else {
				s = u.Path
			}
		}
	}
	s = strings.TrimRight(s, "/")
	if i := strings.LastIndex(s, "/"); i >= 0 && i < len(s)-1 {
		s = s[i+1:]
	}
	if unesc, err := url.PathUnescape(s); err == nil && unesc != "" {
		s = unesc
	}
	return s
}

func lookupInlineImage(src string, byKey map[string]string) (string, bool) {
	src = strings.TrimSpace(html.UnescapeString(src))
	if src == "" {
		return "", false
	}
	low := strings.ToLower(src)
	if cid, ok := inlineCIDToken(src); ok {
		if uri, ok := byKey[strings.ToLower(cid)]; ok {
			return uri, true
		}
		if at := strings.Index(cid, "@"); at > 0 {
			if uri, ok := byKey[strings.ToLower(cid[:at])]; ok {
				return uri, true
			}
		}
		return "", false
	}
	if strings.HasPrefix(low, "file:") {
		if uri, ok := byKey[low]; ok {
			return uri, true
		}
		if base := strings.ToLower(fileURLBase(src)); base != "" {
			if uri, ok := byKey[base]; ok {
				return uri, true
			}
		}
		return "", false
	}
	if !strings.ContainsAny(src, ":/\\") {
		if uri, ok := byKey[low]; ok {
			return uri, true
		}
	}
	return "", false
}

func applyInlineImageSources(htmlBody string, byKey map[string]string) string {
	out := inlineImgTagPattern.ReplaceAllStringFunc(htmlBody, func(tag string) string {
		return rewriteInlineSrc(tag, byKey, true)
	})
	out = inlineVMLImagePattern.ReplaceAllStringFunc(out, func(tag string) string {
		return rewriteInlineSrc(tag, byKey, false)
	})
	out = cidImageAnchorPattern.ReplaceAllStringFunc(out, func(anchor string) string {
		sub := cidImageAnchorPattern.FindStringSubmatch(anchor)
		if len(sub) < 5 {
			return anchor
		}
		href := sub[1]
		if href == "" {
			href = sub[2]
		}
		if href == "" {
			href = sub[3]
		}
		uri, ok := lookupInlineImage(href, byKey)
		if !ok {
			return anchor
		}
		alt := strings.TrimSpace(html.UnescapeString(anchorTagStripPattern.ReplaceAllString(sub[4], "")))
		if alt == "" {
			alt = "图片"
		}
		return `<img src="` + uri + `" alt="` + html.EscapeString(alt) + `" style="max-width:100%;height:auto;">`
	})
	out = outlookCIDSpanPattern.ReplaceAllStringFunc(out, func(span string) string {
		sub := outlookCIDSpanPattern.FindStringSubmatch(span)
		if len(sub) < 3 {
			return span
		}
		src := missingInlineImageSrc
		if uri, ok := lookupInlineImage("cid:"+sub[1], byKey); ok {
			src = uri
		}
		alt := strings.TrimSpace(sub[2])
		if alt == "" {
			alt = "图片未随邮件附带"
		}
		return `<img src="` + src + `" alt="` + html.EscapeString(alt) + `" style="max-width:100%;height:auto;">`
	})
	return out
}

func rewriteInlineSrc(tag string, byKey map[string]string, usePlaceholder bool) string {
	return inlineSrcAttrPattern.ReplaceAllStringFunc(tag, func(attr string) string {
		sub := inlineSrcAttrPattern.FindStringSubmatch(attr)
		if len(sub) < 4 {
			return attr
		}
		src, quote := srcFromAttrMatch(sub, attr)
		if uri, ok := lookupInlineImage(src, byKey); ok {
			return "src=" + quote + uri + quote
		}
		if usePlaceholder && isUnresolvedLocalImageSrc(src) {
			return "src=" + quote + missingInlineImageSrc + quote
		}
		return attr
	})
}

func srcFromAttrMatch(sub []string, attr string) (src, quote string) {
	switch {
	case sub[1] != "":
		return sub[1], `"`
	case sub[2] != "" || strings.Contains(attr, `='`):
		return sub[2], `'`
	default:
		return sub[3], `"`
	}
}

func isUnresolvedLocalImageSrc(src string) bool {
	s := strings.TrimSpace(html.UnescapeString(src))
	low := strings.ToLower(s)
	if strings.HasPrefix(low, "file:") {
		return true
	}
	_, ok := inlineCIDToken(s)
	return ok
}

// inlineCIDToken 识别标准 cid: 以及贴在主机名后的畸形写法（https://portal.example.comcid:xxx）。
// 不把 data URI 或普通路径里偶然出现的字符当成内联引用。
func inlineCIDToken(src string) (string, bool) {
	src = strings.TrimSpace(src)
	low := strings.ToLower(src)
	if strings.HasPrefix(low, "cid:") {
		return strings.Trim(src[4:], " <>\"'"), true
	}
	if strings.HasPrefix(low, "http://") || strings.HasPrefix(low, "https://") {
		rest := src
		if i := strings.Index(rest, "://"); i >= 0 {
			rest = rest[i+3:]
		}
		host := rest
		if i := strings.IndexAny(host, "/?#"); i >= 0 {
			host = host[:i]
		}
		hostLow := strings.ToLower(host)
		if i := strings.Index(hostLow, "cid:"); i >= 0 {
			return strings.Trim(host[i+4:], " <>\"'"), true
		}
	}
	return "", false
}

// ---- L3 附件按需下载与系统原生预览 ----

// DownloadAttachment 按需下载单个附件到本地缓存目录并返回更新后的元信息。
func (s *MailService) DownloadAttachment(ctx context.Context, attachmentID string) (AttachmentMeta, error) {
	store, err := s.ensureStore()
	if err != nil {
		return AttachmentMeta{}, err
	}
	att, err := store.GetAttachment(attachmentID)
	if err != nil {
		return AttachmentMeta{}, err
	}
	if att.Downloaded && att.LocalPath != "" {
		return att, nil
	}
	summary, err := store.GetMessageSummary(att.MessageID)
	if err != nil {
		return AttachmentMeta{}, err
	}
	acc, err := store.GetAccount(summary.AccountID)
	if err != nil {
		return AttachmentMeta{}, err
	}
	secret, err := s.resolveValidSecret(ctx, acc)
	if err != nil {
		return AttachmentMeta{}, err
	}

	var payload []byte
	switch acc.Provider {
	case ProviderExchangeGraph:
		payload, err = s.graphClient.DownloadAttachment(ctx, acc.Endpoint, summary.RemoteID, att.RemoteID, secret.AccessToken)
	case ProviderExchangeEWS:
		if hasEASFallback(acc) && isLikelyEASAttachmentID(att.RemoteID) {
			easSecret := s.ensureEASSecretReady(acc, secret)
			payload, err = s.getEASClient().DownloadAttachment(ctx, easEndpointForAccount(acc), easSecret.Username, easSecret.Password, easSecret.DeviceID, easSecret.ProtocolVersion, easSecret.PolicyKey, att.RemoteID, s.makeEASPolicyUpdater(acc.ID, easSecret))
		} else {
			_, err = s.runEWSDual(ctx, acc,
				func(c context.Context) error {
					var eErr error
					payload, eErr = s.ewsClient.DownloadAttachment(c, acc.Endpoint, EWSAuthType(acc.AuthMode), secret.Username, secret.Password, att.RemoteID)
					return eErr
				},
				func(c context.Context) error {
					easSecret := s.ensureEASSecretReady(acc, secret)
					fileRef := att.RemoteID
					// 若当前附件记录存的是内网 EWS AttachmentId，外网下自动通过带自愈能力的 EAS ItemOperations 刷新附件 FileReference
					if !isLikelyEASAttachmentID(fileRef) {
						if bodyRes, bErr := s.fetchEASMessageBodyWithSelfHeal(c, store, acc, easSecret, summary); bErr == nil && len(bodyRes.Attachments) > 0 {
							_ = store.UpsertAttachments(summary.ID, bodyRes.Attachments)
							targetName := strings.TrimSpace(att.Name)
							var nameMatches []AttachmentMeta
							var nonInline []AttachmentMeta
							for _, ra := range bodyRes.Attachments {
								if !ra.IsInline {
									nonInline = append(nonInline, ra)
								}
								if strings.EqualFold(strings.TrimSpace(ra.Name), targetName) {
									nameMatches = append(nameMatches, ra)
								}
							}
							if len(nameMatches) == 1 {
								fileRef = nameMatches[0].RemoteID
							} else if len(nameMatches) > 1 {
								// EAS EstimatedDataSize 往往与 EWS 精确字节数略有偏差，取大小最接近者
								best := nameMatches[0]
								bestDiff := absInt64(best.SizeBytes - att.SizeBytes)
								for _, cand := range nameMatches[1:] {
									if d := absInt64(cand.SizeBytes - att.SizeBytes); d < bestDiff {
										best = cand
										bestDiff = d
									}
								}
								fileRef = best.RemoteID
							} else if len(nonInline) == 1 && !att.IsInline {
								fileRef = nonInline[0].RemoteID
							}
						}
					}
					if !isLikelyEASAttachmentID(fileRef) {
						return errors.New("未能在免 VPN 通道定位该附件，请先刷新邮件正文或连内网下载")
					}
					var eErr error
					payload, eErr = s.getEASClient().DownloadAttachment(c, easEndpointForAccount(acc), easSecret.Username, easSecret.Password, easSecret.DeviceID, easSecret.ProtocolVersion, easSecret.PolicyKey, fileRef, s.makeEASPolicyUpdater(acc.ID, easSecret))
					return eErr
				},
			)
		}
	case ProviderExchangeEAS:
		payload, err = s.getEASClient().DownloadAttachment(ctx, acc.Endpoint, secret.Username, secret.Password, secret.DeviceID, secret.ProtocolVersion, secret.PolicyKey, att.RemoteID, s.makeEASPolicyUpdater(acc.ID, secret))
	case ProviderIMAP:
		payload, err = s.getIMAPClient().DownloadAttachment(ctx, imapAuthFor(acc, secret), imapRefFor(summary), att.RemoteID)
	default:
		err = fmt.Errorf("暂不支持的协议：%s", acc.Provider)
	}
	if err != nil {
		return AttachmentMeta{}, err
	}

	localPath, err := store.SaveAttachmentFile(acc.ID, summary.ID, att.ID, att.Name, payload)
	if err != nil {
		return AttachmentMeta{}, err
	}
	att.LocalPath = localPath
	att.Downloaded = true
	return att, nil
}

// OpenAttachment 按需下载附件并用 macOS 原生方式预览/打开。
func (s *MailService) OpenAttachment(ctx context.Context, attachmentID string) (AttachmentMeta, error) {
	att, err := s.DownloadAttachment(ctx, attachmentID)
	if err != nil {
		return AttachmentMeta{}, err
	}
	if err := mygo.Shell.PreviewItem(att.LocalPath); err != nil {
		_ = mygo.Shell.OpenPath(att.LocalPath)
	}
	return att, nil
}

// RevealAttachment 在访达中定位已下载的本地附件缓存文件。
func (s *MailService) RevealAttachment(ctx context.Context, attachmentID string) (AttachmentMeta, error) {
	att, err := s.DownloadAttachment(ctx, attachmentID)
	if err != nil {
		return AttachmentMeta{}, err
	}
	mygo.Shell.ShowItemInFolder(att.LocalPath)
	return att, nil
}

// SaveAttachmentAs 按需下载附件后通过系统原生保存对话框另存到用户选定位置；返回保存路径，用户取消时返回空字符串。
func (s *MailService) SaveAttachmentAs(ctx context.Context, attachmentID string) (string, error) {
	att, err := s.DownloadAttachment(ctx, attachmentID)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(att.LocalPath) == "" {
		return "", errors.New("附件尚未下载到本地缓存")
	}
	baseName := sanitizeFileName(strings.TrimSpace(att.Name))
	if baseName == "" || baseName == "attachment.bin" {
		baseName = "attachment.bin"
	}
	defaultPath := baseName
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		defaultPath = filepath.Join(home, "Downloads", baseName)
	}
	savePath, err := mygo.Dialog.Save(mygo.SaveDialogOptions{
		Parent:            mygo.CallerWindow(ctx),
		Title:             "附件另存为",
		DefaultPath:       defaultPath,
		CreateDirectories: true,
	})
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(savePath) == "" {
		return "", nil
	}
	data, err := os.ReadFile(att.LocalPath)
	if err != nil {
		return "", fmt.Errorf("读取附件缓存失败：%w", err)
	}
	if err := os.WriteFile(savePath, data, 0o600); err != nil {
		return "", fmt.Errorf("写入附件失败：%w", err)
	}
	return savePath, nil
}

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
		p, err := s.graphClient.FetchFolderMessages(ctx, acc.ID, folder.ID, folder.RemoteID, acc.Endpoint, secret.AccessToken, acc.SyncWindowDays, cursor, pageSize)
		if err == nil && onFetched != nil {
			err = onFetched(p, false)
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
				p, eErr = s.ewsClient.FetchFolderMessages(c, acc.ID, folder.ID, folder.RemoteID, acc.Endpoint, EWSAuthType(acc.AuthMode), secret.Username, secret.Password, acc.SyncWindowDays, cursor, pageSize)
				if eErr == nil && onFetched != nil {
					eErr = onFetched(p, false)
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
					fldEASID = easFolderRemoteID(latest)
					if fldEASID == "" {
						return errors.New("该文件夹尚未与外网免 VPN 目录对齐，请先同步账号")
					}
				}
				var eErr error
				p, eErr = s.getEASClient().FetchFolderMessages(c, acc.ID, folder.ID, fldEASID, easEndpointForAccount(acc), easSecret.Username, easSecret.Password, easSecret.DeviceID, easSecret.ProtocolVersion, easSecret.PolicyKey, acc.SyncWindowDays, cursor, pageSize, s.makeEASPolicyUpdater(acc.ID, easSecret))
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
					s.invalidateEASFolderMappingsOnFullSync(store, acc, folder, cursor)
					if onFetched != nil {
						eErr = onFetched(p, true)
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
			fldEASID = easFolderRemoteID(latest)
			if fldEASID == "" {
				return RemoteMessagePage{}, true, errors.New("该文件夹尚未与外网免 VPN 目录对齐，请先同步账号")
			}
		}
		p, err := s.getEASClient().FetchFolderMessages(ctx, acc.ID, folder.ID, fldEASID, acc.Endpoint, secret.Username, secret.Password, secret.DeviceID, secret.ProtocolVersion, secret.PolicyKey, acc.SyncWindowDays, cursor, pageSize, s.makeEASPolicyUpdater(acc.ID, secret))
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
			s.invalidateEASFolderMappingsOnFullSync(store, acc, folder, cursor)
			if onFetched != nil {
				err = onFetched(p, true)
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
	page, err := s.getEASClient().FetchFolderMessages(ctx, acc.ID, folder.ID, fldEASID, easEndpointForAccount(acc), easSecret.Username, easSecret.Password, easSecret.DeviceID, easSecret.ProtocolVersion, easSecret.PolicyKey, acc.SyncWindowDays, "", 50, s.makeEASPolicyUpdater(acc.ID, easSecret))
	if err != nil {
		return nil, "", err
	}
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
	s.restorePureEASMessageServerIDs(store, acc, folder, page.Messages, inserted, stored, pinnedRows)
	return page.Messages, nextSK, nil
}

// captureLocalReadOverEASTargets 在 EAS 目录重同步入库前，记录「服务器仍报未读、但本地已是已读且行带 EAS 身份」的目标：
// 这类行说明用户刚在本地标记已读而服务器尚未接受（例如回写被状态码 8 拒绝），重同步不得把它改回未读。
func (s *MailService) captureLocalReadOverEASTargets(store *MailStore, acc Account, folder Folder, page []MessageSummary) []string {
	if store == nil || len(page) == 0 {
		return nil
	}
	rows, err := store.ListMessages(MessageListQuery{AccountID: acc.ID, FolderID: folder.ID, View: "folder", Limit: 500})
	if err != nil {
		return nil
	}
	var keep []string
	for _, row := range rows {
		if !row.HasEASIdentity || !row.IsRead {
			continue
		}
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
		_ = store.MarkLocalRead(id, true)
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
