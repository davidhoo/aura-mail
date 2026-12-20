package main

import (
	"context"
	_ "embed"
	"log"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/egoist/mygo"
)

//go:embed resources/menubar-template.png
var menubarTemplateIconPNG []byte

// MenuBarUpdated 在菜单栏快照或概览变化时通知面板前端刷新。
var MenuBarUpdated = mygo.NewEvent[string]("menubar:updated")

// MainWindowCommand 由菜单栏面板向主窗口派发唤醒与导航指令。
var MainWindowCommand = mygo.NewEvent[MainWindowCommandPayload]("app:command")

// mainWindowCommandBridge 协调主窗口前端就绪与菜单栏唤醒指令：
// 主窗口挂载并订阅事件前先暂存最新指令，就绪后由前端调用 MainWindowCommandReady 取走。
type mainWindowCommandBridge struct {
	mu      sync.Mutex
	ready   bool
	pending *MainWindowCommandPayload
}

// record 记录一条主窗口指令；前端已就绪时返回 true，由调用方立即通过事件推送。
func (b *mainWindowCommandBridge) record(cmd MainWindowCommandPayload) bool {
	cmd.Action = strings.TrimSpace(cmd.Action)
	cmd.MessageID = strings.TrimSpace(cmd.MessageID)
	if cmd.Action == "" {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.ready {
		return true
	}
	cp := cmd
	b.pending = &cp
	return false
}

// markReady 标记主窗口前端已订阅命令事件，并取出此前暂存的指令。
func (b *mainWindowCommandBridge) markReady() *MainWindowCommandPayload {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.ready = true
	pending := b.pending
	b.pending = nil
	return pending
}

// MainWindowCommandReady 由主窗口前端挂载完成后调用，取出暂存的菜单栏唤醒指令。
func (s *MailService) MainWindowCommandReady() *MainWindowCommandPayload {
	return s.mainWindowCommands.markReady()
}

// computeMenuBarBadgeTitle 计算 macOS 顶部菜单栏图标旁显示的数字文本。
// - 菜单栏禁用或 badgeMode == "none" 时返回空字符串；
// - badgeMode == "action" 且 AI 启用时显示待你行动数，AI 未启用时回退为收件箱未读数；
// - badgeMode == "unread" 时显示收件箱未读数；
// - 数值 <= 0 不显示，> 99 显示 "99+"。
func computeMenuBarBadgeTitle(settings MenuBarSettings, aiEnabled bool, actionCount, unreadCount int) string {
	if !settings.Enabled {
		return ""
	}
	var count int
	switch normalizeMenuBarBadgeMode(settings.BadgeMode) {
	case "none":
		return ""
	case "unread":
		count = unreadCount
	default: // "action"
		if aiEnabled {
			count = actionCount
		} else {
			count = unreadCount
		}
	}
	if count <= 0 {
		return ""
	}
	if count > 99 {
		return "99+"
	}
	return strconv.Itoa(count)
}

// mainWindowCloseAction 表示点击主窗口关闭按钮时的三态处置动作。
type mainWindowCloseAction string

const (
	mainWindowCloseAllow mainWindowCloseAction = "allow" // 已进入退出流程，直接放行销毁窗口
	mainWindowCloseHide  mainWindowCloseAction = "hide"  // 隐藏主窗口并常驻菜单栏继续后台同步
	mainWindowCloseQuit  mainWindowCloseAction = "quit"  // 触发标准退出序列，避免留下无法唤回的僵尸进程
)

// decideMainWindowCloseAction 根据退出态与菜单栏常驻设置决定主窗口关闭动作。
func decideMainWindowCloseAction(quitting bool, settings MenuBarSettings) mainWindowCloseAction {
	if quitting {
		return mainWindowCloseAllow
	}
	if settings.Enabled && settings.CloseToMenuBar {
		return mainWindowCloseHide
	}
	return mainWindowCloseQuit
}

// shouldHideOnMainWindowClose 判断点击主窗口关闭按钮时是否改为隐藏常驻菜单栏。
func shouldHideOnMainWindowClose(quitting bool, settings MenuBarSettings) bool {
	return decideMainWindowCloseAction(quitting, settings) == mainWindowCloseHide
}

// menuBarFlyoutAction 描述点击顶部菜单栏图标时针对当前 Popover 的动作。
type menuBarFlyoutAction string

const (
	menuBarFlyoutCreate menuBarFlyoutAction = "create" // 当前无存活 Popover，按需创建并展示
	menuBarFlyoutClose  menuBarFlyoutAction = "close"  // 当前有存活 Popover，关闭并等待 OnClosed 清引用
)

// decideMenuBarFlyoutToggle 根据当前 flyout 引用与销毁状态决定点击图标后的行为。
// macOS transient NSPopover 在收起时会通过 popoverDidClose 销毁实例，因此必须按需重建。
func decideMenuBarFlyoutToggle(hasFlyout, destroyed bool) menuBarFlyoutAction {
	if !hasFlyout || destroyed {
		return menuBarFlyoutCreate
	}
	return menuBarFlyoutClose
}

// menuBarFlyout 抽象 Popover 窗口的最小生命周期接口，便于单元测试验证真实控制器状态机。
type menuBarFlyout interface {
	IsDestroyed() bool
	IsVisible() bool
	Show()
	Close()
	Destroy()
	EmitUpdated(reason string)
}

type flyoutHandle struct {
	f menuBarFlyout
}

type mygoMenuBarFlyout struct {
	w *mygo.Window
}

func (m mygoMenuBarFlyout) IsDestroyed() bool         { return m.w.IsDestroyed() }
func (m mygoMenuBarFlyout) IsVisible() bool           { return m.w.IsVisible() }
func (m mygoMenuBarFlyout) Show()                     { m.w.Show() }
func (m mygoMenuBarFlyout) Close()                    { m.w.Close() }
func (m mygoMenuBarFlyout) Destroy()                  { m.w.Destroy() }
func (m mygoMenuBarFlyout) EmitUpdated(reason string) { _ = MenuBarUpdated.Emit(m.w, reason) }

// menuBarController 管理 macOS 顶部菜单栏图标（Tray）、原生 Popover（Flyout）与右键快捷菜单。
type menuBarController struct {
	mailService    *MailService
	mainWin        *atomic.Pointer[mygo.Window]
	bringFront     func()
	tray           *mygo.Tray
	flyout         atomic.Pointer[flyoutHandle]
	newFlyoutFn    func(onClosed func()) menuBarFlyout
	ctxMenu        *mygo.Menu
	refreshMu      sync.Mutex
	refreshPending atomic.Bool
	closed         atomic.Bool
}

func newMenuBarController(mailService *MailService, mainWin *atomic.Pointer[mygo.Window], bringFront func()) *menuBarController {
	return &menuBarController{
		mailService: mailService,
		mainWin:     mainWin,
		bringFront:  bringFront,
	}
}

func (c *menuBarController) init() {
	settings, err := c.mailService.GetMenuBarSettings()
	if err != nil {
		settings = defaultMenuBarSettings()
	}

	tray, err := mygo.NewTray(mygo.TrayOptions{
		ID:              "aura-mail-menubar",
		Icon:            menubarTemplateIconPNG,
		IconIsTemplate:  true,
		MonospacedTitle: true,
		ToolTip:         "Aura Mail · AI 邮件概览",
	})
	if err != nil {
		log.Printf("menubar: 创建顶部菜单栏图标失败: %v", err)
		return
	}
	c.tray = tray
	tray.SetVisible(settings.Enabled)

	c.ctxMenu = mygo.NewMenu([]*mygo.MenuItem{
		{
			ID:    "mb-open-main",
			Label: "打开 Aura Mail",
			Click: func(_ *mygo.MenuItem, _ *mygo.Window) {
				c.openMainWindow("focus-today", "")
			},
		},
		{
			ID:    "mb-compose",
			Label: "撰写新邮件",
			Click: func(_ *mygo.MenuItem, _ *mygo.Window) {
				c.openMainWindow("compose", "")
			},
		},
		{
			ID:    "mb-sync",
			Label: "立即同步",
			Click: func(_ *mygo.MenuItem, _ *mygo.Window) {
				go func() {
					c.mailService.TriggerBackgroundSyncNow()
				}()
			},
		},
		{
			ID:    "mb-settings",
			Label: "设置…",
			Click: func(_ *mygo.MenuItem, _ *mygo.Window) {
				c.openMainWindow("open-settings", "")
			},
		},
		mygo.Separator(),
		{
			ID:    "mb-quit",
			Label: "退出 Aura Mail",
			Click: func(_ *mygo.MenuItem, _ *mygo.Window) {
				mygo.App.Quit()
			},
		},
	})

	// 左键点击切换 Popover 显隐；右键点击临时挂载原生菜单弹出后立即卸载，保证左键行为不被菜单抢占。
	tray.OnClick(func() {
		c.toggleFlyout()
	})
	tray.OnRightClick(func() {
		c.hideFlyout()
		if c.closed.Load() || c.tray == nil || c.ctxMenu == nil {
			return
		}
		c.tray.SetMenu(c.ctxMenu)
		defer c.tray.SetMenu(nil)
		c.tray.PopUpMenu()
	})

	c.mailService.setMenuBarHooks(
		func() { c.refreshAsync() },
		func(action, messageID string) { c.openMainWindow(action, messageID) },
		func() { c.hideFlyout() },
	)

	c.refreshAsync()
}

func (c *menuBarController) createMyGoFlyout(onClosed func()) menuBarFlyout {
	if c.tray == nil {
		return nil
	}
	// 先以 Hidden: true 创建并完成策略与 OnClosed 注册，再统一 Show()；
	// Popover 模式下圆角与毛玻璃由 macOS NSPopover 原生接管。
	fl := mygo.NewFlyout(mygo.FlyoutOptions{
		Tray:      c.tray,
		Placement: mygo.PlacementBottom,
		Popover:   true,
		Focusable: true,
		Hidden:    true,
		Width:     400,
		Height:    540,
		URL:       "/?surface=menubar",
		Page: mygo.PageOptions{
			ZoomFactor:  1,
			PinchZoom:   false,
			ZoomControl: false,
		},
	})
	installNativeContextMenuPolicy(fl.Page())
	fl.Page().SetWindowOpenHandler(func(req mygo.WindowOpenRequest) *mygo.WindowOptions {
		if parsed, parseErr := url.Parse(strings.TrimSpace(req.URL)); parseErr == nil &&
			(parsed.Scheme == "https" || parsed.Scheme == "http") {
			_ = mygo.Shell.OpenExternal(parsed.String())
		}
		return nil
	})
	fl.OnClosed(onClosed)
	return mygoMenuBarFlyout{w: fl}
}

func (c *menuBarController) openFlyout() {
	if c.closed.Load() {
		return
	}
	factory := c.newFlyoutFn
	if factory == nil {
		if c.tray == nil {
			return
		}
		factory = c.createMyGoFlyout
	}

	// 遵循 MyGo 官方 NSPopover 生命周期：收起即销毁，回调仅 CAS 清理当前句柄，避免误清新实例。
	handle := &flyoutHandle{}
	f := factory(func() {
		c.flyout.CompareAndSwap(handle, nil)
	})
	if f == nil {
		return
	}
	handle.f = f
	c.flyout.Store(handle)
	f.Show()
	// 若锚点不可见导致 showPopover 静默返回，立即回滚销毁，避免残留不可见孤儿实例吞掉下一次点击。
	if !f.IsVisible() {
		f.Close()
		c.flyout.CompareAndSwap(handle, nil)
	}
}

func (c *menuBarController) toggleFlyout() {
	if c.closed.Load() {
		return
	}
	h := c.flyout.Load()
	has := h != nil && h.f != nil
	if decideMenuBarFlyoutToggle(has, has && h.f.IsDestroyed()) == menuBarFlyoutClose {
		h.f.Close()
		return
	}
	c.flyout.CompareAndSwap(h, nil)
	c.openFlyout()
}

func (c *menuBarController) hideFlyout() {
	h := c.flyout.Load()
	if h == nil || h.f == nil || h.f.IsDestroyed() {
		return
	}
	h.f.Close()
}

func (c *menuBarController) openMainWindow(action, messageID string) {
	c.hideFlyout()
	if c.bringFront != nil {
		c.bringFront()
	}
	cmd := MainWindowCommandPayload{
		Action:    strings.TrimSpace(action),
		MessageID: strings.TrimSpace(messageID),
	}
	if cmd.Action == "" {
		return
	}
	if c.mailService.mainWindowCommands.record(cmd) {
		if win := c.mainWin.Load(); win != nil && !win.IsDestroyed() {
			_ = MainWindowCommand.Emit(win, cmd)
		}
	}
}

// drainRefreshLoop 串行执行菜单栏刷新，并在运行期间若收到新的脏标记则自动补跑，避免并发刷新被丢弃。
func drainRefreshLoop(closed *atomic.Bool, mu *sync.Mutex, pending *atomic.Bool, run func()) bool {
	if closed.Load() || !mu.TryLock() {
		return false
	}
	defer mu.Unlock()
	for !closed.Load() && pending.Swap(false) {
		run()
	}
	return !closed.Load() && pending.Load()
}

func (c *menuBarController) refreshAsync() {
	if c.closed.Load() || c.tray == nil {
		return
	}
	c.refreshPending.Store(true)
	go func() {
		needRetry := drainRefreshLoop(&c.closed, &c.refreshMu, &c.refreshPending, func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			settings, err := c.mailService.GetMenuBarSettings()
			if err != nil {
				settings = defaultMenuBarSettings()
			}
			store, sErr := c.mailService.ensureStore()
			if sErr != nil {
				return
			}
			unread := store.GetInboxUnreadCount()
			aiEnabled := c.mailService.currentAIConfig().Enabled
			actionCount := 0
			if aiEnabled {
				if briefing, bErr := c.mailService.GetTodayBriefing(ctx, "all"); bErr == nil {
					actionCount = len(briefing.ActionMessages)
				}
			}

			if c.closed.Load() {
				return
			}
			title := computeMenuBarBadgeTitle(settings, aiEnabled, actionCount, unread)
			c.tray.SetVisible(settings.Enabled)
			c.tray.SetTitle(title)
			if h := c.flyout.Load(); h != nil && h.f != nil && !h.f.IsDestroyed() && h.f.IsVisible() {
				h.f.EmitUpdated("tray-refresh")
			}
		})
		if needRetry {
			c.refreshAsync()
		}
	}()
}

func (c *menuBarController) destroy() {
	c.closed.Store(true)
	if c.mailService != nil {
		c.mailService.setMenuBarHooks(nil, nil, nil)
	}
	if h := c.flyout.Swap(nil); h != nil && h.f != nil && !h.f.IsDestroyed() {
		h.f.Destroy()
	}
	if c.tray != nil {
		c.tray.Destroy()
	}
}
