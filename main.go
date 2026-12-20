package main

import (
	"log"
	"net/url"
	"strings"
	"sync/atomic"

	"github.com/egoist/mygo"
)

// MenuAction 用于将 macOS 原生菜单栏的动作通知前端，避免菜单与 WebView 快捷键冲突。
var MenuAction = mygo.NewEvent[string]("menu:action")

func emitMenuAction(win *mygo.Window, action string) {
	if win != nil {
		_ = MenuAction.Emit(win, action)
		return
	}
	_ = MenuAction.Broadcast(action)
}

func buildAppMenu() *mygo.Menu {
	return mygo.NewMenu([]*mygo.MenuItem{
		{
			Label: "Aura Mail",
			Submenu: []*mygo.MenuItem{
				{Role: mygo.RoleAbout},
				{
					ID:    "app-check-updates",
					Label: "检查更新…",
					Click: func(_ *mygo.MenuItem, win *mygo.Window) {
						emitMenuAction(win, "check-updates")
					},
				},
				mygo.Separator(),
				{
					ID:          "app-settings",
					Label:       "设置…",
					Accelerator: "CmdOrCtrl+,",
					Click: func(_ *mygo.MenuItem, win *mygo.Window) {
						emitMenuAction(win, "open-settings")
					},
				},
				mygo.Separator(),
				{Role: mygo.RoleServices},
				mygo.Separator(),
				{Role: mygo.RoleHide},
				{Role: mygo.RoleHideOthers},
				{Role: mygo.RoleUnhide},
				mygo.Separator(),
				{Role: mygo.RoleQuit},
			},
		},
		{
			Label: "文件",
			Submenu: []*mygo.MenuItem{
				{
					ID:          "file-compose",
					Label:       "撰写新邮件",
					Accelerator: "CmdOrCtrl+N",
					Click: func(_ *mygo.MenuItem, win *mygo.Window) {
						emitMenuAction(win, "compose")
					},
				},
				{
					ID:          "file-sync",
					Label:       "同步邮件",
					Accelerator: "CmdOrCtrl+Shift+R",
					Click: func(_ *mygo.MenuItem, win *mygo.Window) {
						emitMenuAction(win, "sync")
					},
				},
				mygo.Separator(),
				{Role: mygo.RoleClose},
			},
		},
		{Role: mygo.RoleEditMenu},
		{
			Label: "显示",
			Submenu: []*mygo.MenuItem{
				{
					ID:          "view-search",
					Label:       "搜索邮件",
					Accelerator: "CmdOrCtrl+K",
					Click: func(_ *mygo.MenuItem, win *mygo.Window) {
						emitMenuAction(win, "search")
					},
				},
				mygo.Separator(),
				{Role: mygo.RoleResetZoom},
				{Role: mygo.RoleZoomIn},
				{Role: mygo.RoleZoomOut},
				mygo.Separator(),
				{Role: mygo.RoleToggleFullScreen},
				mygo.Separator(),
				{Role: mygo.RoleToggleDevTools},
			},
		},
		{Role: mygo.RoleWindowMenu},
	})
}

func buildMainWindowOptions() mygo.WindowOptions {
	return mygo.WindowOptions{
		Title:                "Aura Mail",
		Width:                1380,
		Height:               880,
		MinWidth:             960,
		MinHeight:            640,
		TitleBarStyle:        mygo.TitleBarHiddenInset,
		TrafficLightPosition: &mygo.Point{X: 16, Y: 16},
		TitleBarHeight:       46,
		BackgroundColor:      "#f1f4f9",
		StateKey:             "main-window",
		// 页面缩放默认固定 100%，且不开放手势/滚轮缩放，避免残留非整数缩放导致 1x 屏文字发虚
		Page: mygo.PageOptions{
			ZoomFactor:  1,
			PinchZoom:   false,
			ZoomControl: false,
		},
		URL: "/",
	}
}

func main() {
	mygo.App.SetName("Aura Mail")

	mailService := newMailService()
	defer func() { _ = mailService.Close() }()

	mygo.Bind(&WorkspaceStore{})
	mygo.Bind(&ExchangeService{client: defaultExchangeHTTPClient()})
	mygo.Bind(mailService)
	mygo.Bind(newUpdaterService())

	var mainWin atomic.Pointer[mygo.Window]
	var quitting atomic.Bool
	bringMainWindowToFront := func() {
		win := mainWin.Load()
		if win == nil || win.IsDestroyed() {
			return
		}
		if win.IsMinimized() {
			win.Restore()
		}
		mygo.App.Show()
		win.Show()
		win.Focus()
	}
	menuBar := newMenuBarController(mailService, &mainWin, bringMainWindowToFront)

	mygo.App.OnBeforeQuit(func(_ *mygo.QuitEvent) {
		quitting.Store(true)
	})
	mygo.App.OnQuitCanceled(func() {
		quitting.Store(false)
	})
	mygo.App.OnQuit(func() {
		menuBar.destroy()
	})
	mygo.App.OnActivate(func(hasVisibleWindows bool) {
		if !hasVisibleWindows {
			bringMainWindowToFront()
		}
	})
	mygo.App.OnNotificationClick(func(id string) {
		bringMainWindowToFront()
		messageID, ok := parseNotificationClickMessageID(id)
		if !ok {
			return
		}
		if mailService.notificationClicks.record(messageID) {
			if win := mainWin.Load(); win != nil && !win.IsDestroyed() {
				_ = NotificationClick.Emit(win, messageID)
			}
		}
	})

	mygo.App.WhenReady(func() {
		mygo.App.SetMenu(buildAppMenu())

		win := mygo.NewWindow(buildMainWindowOptions())
		mainWin.Store(win)
		win.OnClose(func(e *mygo.CloseEvent) {
			settings, err := mailService.GetMenuBarSettings()
			if err != nil {
				settings = defaultMenuBarSettings()
			}
			switch decideMainWindowCloseAction(quitting.Load(), settings) {
			case mainWindowCloseHide:
				e.PreventDefault()
				win.Hide()
			case mainWindowCloseQuit:
				// 交由标准退出流程（OnBeforeQuit -> 关闭窗口 -> OnQuit -> 退出进程），
				// 既彻底退出不留无法唤回的进程，又防止退出被取消时窗口已被提前销毁。
				e.PreventDefault()
				mygo.App.Quit()
			}
		})

		// 屏幕页面默认右键菜单：编辑区保留原生编辑项，非编辑区去掉浏览器式的返回/重新加载/检查元素
		installNativeContextMenuPolicy(win.Page())

		// 拦截邮件正文沙箱 iframe 中点击的 http/https 外部链接，交由 macOS 默认浏览器安全打开
		win.Page().SetWindowOpenHandler(func(req mygo.WindowOpenRequest) *mygo.WindowOptions {
			if parsed, err := url.Parse(strings.TrimSpace(req.URL)); err == nil &&
				(parsed.Scheme == "https" || parsed.Scheme == "http") {
				_ = mygo.Shell.OpenExternal(parsed.String())
			}
			return nil
		})

		mailService.EnableDesktopIntegration()
		menuBar.init()
		mailService.StartBackgroundSync()
		mailService.StartLocalMCPOnStartup()
	})

	if err := mygo.App.Run(); err != nil {
		log.Fatal(err)
	}
}
