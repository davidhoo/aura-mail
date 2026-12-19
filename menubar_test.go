package main

import (
	"sync"
	"sync/atomic"
	"testing"
)

func TestComputeMenuBarBadgeTitle(t *testing.T) {
	tests := []struct {
		name        string
		settings    MenuBarSettings
		aiEnabled   bool
		actionCount int
		unreadCount int
		want        string
	}{
		{
			name:        "菜单栏禁用时不显示数字",
			settings:    MenuBarSettings{Enabled: false, BadgeMode: "action"},
			aiEnabled:   true,
			actionCount: 5,
			unreadCount: 10,
			want:        "",
		},
		{
			name:        "none 模式不显示数字",
			settings:    MenuBarSettings{Enabled: true, BadgeMode: "none"},
			aiEnabled:   true,
			actionCount: 5,
			unreadCount: 10,
			want:        "",
		},
		{
			name:        "action 模式 AI 启用时显示待你行动数",
			settings:    MenuBarSettings{Enabled: true, BadgeMode: "action"},
			aiEnabled:   true,
			actionCount: 3,
			unreadCount: 18,
			want:        "3",
		},
		{
			name:        "action 模式 AI 关闭时回退收件箱未读数",
			settings:    MenuBarSettings{Enabled: true, BadgeMode: "action"},
			aiEnabled:   false,
			actionCount: 0,
			unreadCount: 12,
			want:        "12",
		},
		{
			name:        "unread 模式始终显示未读数",
			settings:    MenuBarSettings{Enabled: true, BadgeMode: "unread"},
			aiEnabled:   true,
			actionCount: 2,
			unreadCount: 9,
			want:        "9",
		},
		{
			name:        "数量为 0 不显示",
			settings:    MenuBarSettings{Enabled: true, BadgeMode: "action"},
			aiEnabled:   true,
			actionCount: 0,
			unreadCount: 5,
			want:        "",
		},
		{
			name:        "超过 99 显示 99+",
			settings:    MenuBarSettings{Enabled: true, BadgeMode: "unread"},
			aiEnabled:   true,
			actionCount: 1,
			unreadCount: 150,
			want:        "99+",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := computeMenuBarBadgeTitle(tc.settings, tc.aiEnabled, tc.actionCount, tc.unreadCount)
			if got != tc.want {
				t.Fatalf("computeMenuBarBadgeTitle() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestShouldHideOnMainWindowClose(t *testing.T) {
	if got := decideMainWindowCloseAction(true, MenuBarSettings{Enabled: true, CloseToMenuBar: true}); got != mainWindowCloseAllow {
		t.Fatalf("退出流程中应放行关闭，实际=%s", got)
	}
	if got := decideMainWindowCloseAction(false, MenuBarSettings{Enabled: false, CloseToMenuBar: true}); got != mainWindowCloseQuit {
		t.Fatalf("菜单栏关闭时应触发标准退出，避免留下无法唤回的进程，实际=%s", got)
	}
	if got := decideMainWindowCloseAction(false, MenuBarSettings{Enabled: true, CloseToMenuBar: false}); got != mainWindowCloseQuit {
		t.Fatalf("用户关闭常驻菜单栏选项后应触发标准退出，实际=%s", got)
	}
	if got := decideMainWindowCloseAction(false, MenuBarSettings{Enabled: true, CloseToMenuBar: true}); got != mainWindowCloseHide {
		t.Fatalf("默认开启菜单栏常驻且非退出时，应拦截关闭并隐藏到菜单栏，实际=%s", got)
	}
	if !shouldHideOnMainWindowClose(false, MenuBarSettings{Enabled: true, CloseToMenuBar: true}) {
		t.Fatal("shouldHideOnMainWindowClose 封装结果不一致")
	}
	if shouldHideOnMainWindowClose(false, MenuBarSettings{Enabled: false, CloseToMenuBar: true}) {
		t.Fatal("菜单栏禁用时 shouldHideOnMainWindowClose 应返回 false")
	}
}

func TestDrainRefreshLoopCoalescesAndReruns(t *testing.T) {
	var closed atomic.Bool
	var mu sync.Mutex
	var pending atomic.Bool
	var runs atomic.Int32
	entered := make(chan struct{}, 1)
	release := make(chan struct{})

	pending.Store(true)
	done := make(chan bool, 1)
	go func() {
		done <- drainRefreshLoop(&closed, &mu, &pending, func() {
			if runs.Add(1) == 1 {
				entered <- struct{}{}
				<-release
			}
		})
	}()

	<-entered
	// 刷新执行期间再次置脏标记，并验证并发调用方不会丢弃而是交由当前执行者补跑
	pending.Store(true)
	if retry := drainRefreshLoop(&closed, &mu, &pending, func() {
		runs.Add(1)
	}); retry {
		t.Fatal("持锁期间新调用方应立即返回 false 并交由持锁者补跑")
	}
	close(release)
	if retry := <-done; retry {
		t.Fatal("补跑完成后不应残留待重试标记")
	}
	if got := runs.Load(); got != 2 {
		t.Fatalf("期望首次执行 + 补跑共 2 次，实际=%d", got)
	}
}

func TestMenuBarSettingsPersistence(t *testing.T) {
	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开测试数据库失败：%v", err)
	}
	defer store.Close()

	def := store.GetMenuBarSettings()
	if !def.Enabled || def.BadgeMode != "action" || !def.CloseToMenuBar || !def.AutoOverviewOnSync {
		t.Fatalf("默认菜单栏设置不符合预期：%+v", def)
	}

	saved, err := store.SaveMenuBarSettings(MenuBarSettings{
		Enabled:            true,
		BadgeMode:          "invalid-mode",
		CloseToMenuBar:     false,
		AutoOverviewOnSync: false,
	})
	if err != nil {
		t.Fatalf("保存菜单栏设置失败：%v", err)
	}
	if saved.BadgeMode != "action" {
		t.Fatalf("非法 badgeMode 应规范化为 action，实际=%q", saved.BadgeMode)
	}

	loaded := store.GetMenuBarSettings()
	if loaded.CloseToMenuBar || loaded.AutoOverviewOnSync || loaded.BadgeMode != "action" {
		t.Fatalf("重新读取的菜单栏设置与保存不一致：%+v", loaded)
	}
}

func TestMainWindowCommandBridge(t *testing.T) {
	var bridge mainWindowCommandBridge

	if bridge.record(MainWindowCommandPayload{Action: "  "}) {
		t.Fatal("空 action 应被忽略")
	}
	if bridge.record(MainWindowCommandPayload{Action: "reply-message", MessageID: "m-1"}) {
		t.Fatal("前端未就绪前应暂存并返回 false")
	}
	pending := bridge.markReady()
	if pending == nil || pending.Action != "reply-message" || pending.MessageID != "m-1" {
		t.Fatalf("markReady 应取出暂存指令，实际=%+v", pending)
	}
	if second := bridge.markReady(); second != nil {
		t.Fatalf("取出后应清空暂存，实际=%+v", second)
	}
	if !bridge.record(MainWindowCommandPayload{Action: "focus-today"}) {
		t.Fatal("前端就绪后 record 应返回 true 以立即推送")
	}
}

type fakeMenuBarFlyout struct {
	destroyed   bool
	visible     bool
	showSucceed bool
	showCalls   int
	closeCalls  int
	destroyCall int
	onClosed    func()
	autoClose   bool
}

func (f *fakeMenuBarFlyout) IsDestroyed() bool { return f.destroyed }
func (f *fakeMenuBarFlyout) IsVisible() bool   { return f.visible }
func (f *fakeMenuBarFlyout) Show() {
	f.showCalls++
	if f.showSucceed {
		f.visible = true
	}
}
func (f *fakeMenuBarFlyout) Close() {
	f.closeCalls++
	f.visible = false
	f.destroyed = true
	if f.autoClose && f.onClosed != nil {
		f.onClosed()
	}
}
func (f *fakeMenuBarFlyout) Destroy() {
	f.destroyCall++
	f.visible = false
	f.destroyed = true
}
func (f *fakeMenuBarFlyout) EmitUpdated(string) {}

func TestDecideMenuBarFlyoutToggleAndControllerLifecycle(t *testing.T) {
	if got := decideMenuBarFlyoutToggle(false, false); got != menuBarFlyoutCreate {
		t.Fatalf("首次无 flyout 时应创建并展示，实际=%s", got)
	}
	if got := decideMenuBarFlyoutToggle(true, true); got != menuBarFlyoutCreate {
		t.Fatalf("旧 Popover 已销毁时再次点击应重新创建并展示，实际=%s", got)
	}
	if got := decideMenuBarFlyoutToggle(true, false); got != menuBarFlyoutClose {
		t.Fatalf("当前有存活 Popover 时再次点击应关闭，实际=%s", got)
	}

	var created []*fakeMenuBarFlyout
	nextShowSucceed := true
	nextAutoClose := false

	ctrl := newMenuBarController(nil, nil, nil)
	ctrl.newFlyoutFn = func(onClosed func()) menuBarFlyout {
		fl := &fakeMenuBarFlyout{
			showSucceed: nextShowSucceed,
			onClosed:    onClosed,
			autoClose:   nextAutoClose,
		}
		created = append(created, fl)
		return fl
	}

	// 1. 首次点击：创建并展示
	ctrl.toggleFlyout()
	if len(created) != 1 || created[0].showCalls != 1 || !created[0].visible {
		t.Fatalf("首次 toggleFlyout 应创建并显示，实际 created=%d", len(created))
	}

	// 2. 展开态再点：关闭当前实例（模拟异步 onClosed）
	ctrl.toggleFlyout()
	if created[0].closeCalls != 1 {
		t.Fatalf("展开态 toggleFlyout 应调用 Close，实际=%d", created[0].closeCalls)
	}

	// 3. 旧实例已销毁（即使延迟 onClosed 尚未到达）：再次点击应立即重建新实例
	ctrl.toggleFlyout()
	if len(created) != 2 || created[1].showCalls != 1 || !created[1].visible {
		t.Fatalf("旧实例销毁后再次点击应重建新实例，实际 created=%d", len(created))
	}

	// 4. 旧实例延迟 onClosed 回调绝不能误清当前新实例句柄
	created[0].onClosed()
	if ctrl.flyout.Load() == nil || ctrl.flyout.Load().f != created[1] {
		t.Fatal("旧实例延迟 onClosed 不应清空当前新实例句柄")
	}

	// 5. hideFlyout 正常关闭当前存活实例；已销毁后再调用为空操作
	nextAutoClose = true
	created[1].autoClose = true
	ctrl.hideFlyout()
	if created[1].closeCalls != 1 || ctrl.flyout.Load() != nil {
		t.Fatalf("hideFlyout 应关闭当前实例并由 onClosed 清零，close=%d slot=%v", created[1].closeCalls, ctrl.flyout.Load())
	}
	ctrl.hideFlyout() // 安全空操作

	// 6. 锚点不可见（Show 后 IsVisible()==false）：立即回滚销毁且不残留孤儿实例
	nextShowSucceed = false
	ctrl.toggleFlyout()
	if len(created) != 3 || created[2].closeCalls != 1 || ctrl.flyout.Load() != nil {
		t.Fatalf("不可见孤儿实例应立即回滚清理，created=%d close=%d slot=%v", len(created), created[2].closeCalls, ctrl.flyout.Load())
	}

	// 7. 恢复可见后一次点击即可创建成功，destroy() 后不再允许重建
	nextShowSucceed = true
	ctrl.toggleFlyout()
	if len(created) != 4 || !created[3].visible {
		t.Fatalf("回滚后下次点击应能一次打开，created=%d", len(created))
	}
	ctrl.destroy()
	if created[3].destroyCall != 1 || ctrl.flyout.Load() != nil {
		t.Fatalf("destroy 应销毁存活实例并清槽位，destroyCall=%d", created[3].destroyCall)
	}
	ctrl.toggleFlyout()
	if len(created) != 4 {
		t.Fatalf("destroy 后不应再创建新 flyout，实际 created=%d", len(created))
	}
}
