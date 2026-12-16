package main

import (
	"testing"

	"github.com/egoist/mygo"
)

func TestBuildAppMenuKeepsZoomRoles(t *testing.T) {
	menu := buildAppMenu()
	if menu == nil {
		t.Fatal("buildAppMenu() 不应返回 nil")
	}
	roles := map[mygo.MenuRole]bool{}
	for _, item := range menu.Items() {
		for _, sub := range item.Submenu {
			if sub.Role != "" {
				roles[sub.Role] = true
			}
		}
	}
	for _, want := range []mygo.MenuRole{mygo.RoleResetZoom, mygo.RoleZoomIn, mygo.RoleZoomOut} {
		if !roles[want] {
			t.Errorf("显示菜单缺少缩放角色 %q，无法重置页面缩放", want)
		}
	}
}

func TestBuildMainWindowOptionsDefaultsTo100PercentPageZoom(t *testing.T) {
	opts := buildMainWindowOptions()
	if opts.Page.ZoomFactor != 1 {
		t.Errorf("页面缩放默认应为 1（100%%），实际 %v", opts.Page.ZoomFactor)
	}
	if opts.Page.PinchZoom || opts.Page.ZoomControl {
		t.Errorf("不应默认开启手势/滚轮页面缩放（PinchZoom=%v, ZoomControl=%v）", opts.Page.PinchZoom, opts.Page.ZoomControl)
	}
	if opts.URL != "/" {
		t.Errorf("主窗口应加载应用根页面，实际 %q", opts.URL)
	}
}
