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

func TestDecideMenuBarFlyoutToggleAndCAS(t *testing.T) {
	if got := decideMenuBarFlyoutToggle(false, false); got != menuBarFlyoutCreate {
		t.Fatalf("首次无 flyout 时应创建并展示，实际=%s", got)
	}
	if got := decideMenuBarFlyoutToggle(true, true); got != menuBarFlyoutCreate {
		t.Fatalf("旧 Popover 已销毁时再次点击应重新创建并展示，实际=%s", got)
	}
	if got := decideMenuBarFlyoutToggle(true, false); got != menuBarFlyoutClose {
		t.Fatalf("当前有存活 Popover 时再次点击应关闭，实际=%s", got)
	}

	// 验证旧 Popover 的延迟 OnClosed CAS 不会误清新建实例的指针
	var slot atomic.Pointer[int]
	oldVal, newVal := 1, 2
	oldPtr, newPtr := &oldVal, &newVal
	slot.Store(oldPtr)
	// 新 Popover 替换槽位
	slot.Store(newPtr)
	// 旧 Popover 的延迟 OnClosed 触发 CAS
	if slot.CompareAndSwap(oldPtr, nil) {
		t.Fatal("旧实例延迟关闭不应清空新实例指针")
	}
	if slot.Load() != newPtr {
		t.Fatal("槽位仍应保留新实例指针")
	}
	// 新 Popover 正常关闭后应清空
	if !slot.CompareAndSwap(newPtr, nil) || slot.Load() != nil {
		t.Fatal("新实例正常关闭时应清空槽位")
	}
}
