package main

import (
	"testing"

	"github.com/egoist/mygo"
)

func newContextMenuFixture() *mygo.Menu {
	return mygo.NewMenu([]*mygo.MenuItem{
		{ID: mygo.ContextMenuBack, Label: "Back"},
		{ID: mygo.ContextMenuForward, Label: "Forward"},
		{ID: mygo.ContextMenuReload, Label: "Reload"},
		{ID: mygo.ContextMenuStop, Label: "Stop"},
		{ID: mygo.ContextMenuInspect, Label: "Inspect Element"},
		mygo.Separator(),
		{ID: mygo.ContextMenuCut, Label: "Cut"},
		{ID: mygo.ContextMenuCopy, Label: "Copy"},
		{ID: mygo.ContextMenuPaste, Label: "Paste"},
		{ID: mygo.ContextMenuSelectAll, Label: "Select All"},
	})
}

func contextMenuIDs(m *mygo.Menu) []string {
	if m == nil {
		return nil
	}
	out := make([]string, 0, len(m.Items()))
	for _, it := range m.Items() {
		out = append(out, it.ID)
	}
	return out
}

func TestApplyNativeContextMenuPolicyNonEditableWithoutSelectionHidesMenu(t *testing.T) {
	e := &mygo.ContextMenuEvent{Menu: newContextMenuFixture()}
	applyNativeContextMenuPolicy(e)
	if !e.DefaultPrevented() {
		t.Fatalf("非编辑区且未选中文字时应隐藏 WebView 默认右键菜单")
	}
}

func TestApplyNativeContextMenuPolicyNonEditableWithSelectionKeepsOnlyCopy(t *testing.T) {
	e := &mygo.ContextMenuEvent{
		SelectionText: "被选中的正文",
		Menu:          newContextMenuFixture(),
	}
	applyNativeContextMenuPolicy(e)
	if e.DefaultPrevented() {
		t.Fatalf("非编辑区选中文字时不应阻止菜单（应保留复制项）")
	}
	ids := contextMenuIDs(e.Menu)
	if len(ids) != 1 || ids[0] != mygo.ContextMenuCopy {
		t.Fatalf("非编辑区选中文字时应仅保留原生复制项，实际：%v", ids)
	}
}

func TestApplyNativeContextMenuPolicyEditableKeepsNativeEditingMenu(t *testing.T) {
	e := &mygo.ContextMenuEvent{
		Editable: true,
		Menu:     newContextMenuFixture(),
	}
	applyNativeContextMenuPolicy(e)
	if e.DefaultPrevented() {
		t.Fatalf("编辑区不应阻止原生编辑菜单")
	}
	ids := contextMenuIDs(e.Menu)
	want := map[string]bool{
		mygo.ContextMenuCut:       true,
		mygo.ContextMenuCopy:      true,
		mygo.ContextMenuPaste:     true,
		mygo.ContextMenuSelectAll: true,
	}
	got := map[string]bool{}
	for _, id := range ids {
		if id == mygo.ContextMenuBack || id == mygo.ContextMenuForward || id == mygo.ContextMenuReload ||
			id == mygo.ContextMenuStop || id == mygo.ContextMenuInspect {
			t.Fatalf("编辑区应去掉浏览器导航/检查元素项，实际仍含 %q（%v）", id, ids)
		}
		got[id] = true
	}
	for id := range want {
		if !got[id] {
			t.Fatalf("编辑区应保留原生编辑项 %q，实际：%v", id, ids)
		}
	}
}

func TestApplyNativeContextMenuPolicySelectionWithoutCopyHidesMenu(t *testing.T) {
	e := &mygo.ContextMenuEvent{
		SelectionText: "被选中的正文",
		Menu: mygo.NewMenu([]*mygo.MenuItem{
			{ID: mygo.ContextMenuReload, Label: "Reload"},
		}),
	}
	applyNativeContextMenuPolicy(e)
	if !e.DefaultPrevented() {
		t.Fatalf("菜单中不存在复制项时应隐藏菜单而不是显示浏览器杂项")
	}
}

func TestApplyNativeContextMenuPolicyNilSafe(t *testing.T) {
	applyNativeContextMenuPolicy(nil)
	if off := installNativeContextMenuPolicy(nil); off == nil {
		t.Fatalf("installNativeContextMenuPolicy(nil) 应返回安全的 no-op 解绑函数")
	} else {
		off()
	}
}
