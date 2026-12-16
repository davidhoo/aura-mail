package main

import (
	"strings"

	"github.com/egoist/mygo"
)

// webViewChromeMenuIDs 是 WebView 自带右键菜单中与桌面邮件客户端无关的导航/开发者项。
var webViewChromeMenuIDs = []string{
	mygo.ContextMenuBack,
	mygo.ContextMenuForward,
	mygo.ContextMenuReload,
	mygo.ContextMenuStop,
	mygo.ContextMenuInspect,
}

// applyNativeContextMenuPolicy 对 MyGo WebView 的默认右键菜单做统一收敛：
//   - 输入框 / textarea / contenteditable：保留系统原生编辑菜单（复制、粘贴、剪切、撤销、全选等），只剔除
//     返回 / 前进 / 重新加载 / 停止 / 检查元素这类浏览器导航与开发项；
//   - 非可编辑区域：默认的「返回 / 重新加载 / 检查元素」等菜单项对桌面邮件客户端没有意义，直接不弹出；
//     若恰好选中了文字，只保留 WebView 原生「复制」一项（沿用其原生复制行为，不改变剪贴板语义）。
//
// 页面组件自己通过 onContextMenu + preventDefault 实现的菜单不会进入该回调
// （MyGo 在页面取消 contextmenu 事件时不触发 OnContextMenu），因此互不影响。
func applyNativeContextMenuPolicy(e *mygo.ContextMenuEvent) {
	if e == nil {
		return
	}
	if e.Editable {
		if e.Menu != nil {
			e.Menu.Remove(webViewChromeMenuIDs...)
		}
		return
	}
	// 非可编辑区域：没有选中文字时不显示任何默认菜单
	if strings.TrimSpace(e.SelectionText) == "" || e.Menu == nil {
		e.PreventDefault()
		return
	}
	copyItem := e.Menu.ItemByID(mygo.ContextMenuCopy)
	if copyItem == nil {
		e.PreventDefault()
		return
	}
	// 仅保留原生复制项：丢弃翻译 / 分享 / 搜索 / 返回 / 重新加载等其余项。
	// copyItem 未设自定义 Click，因此仍执行 WebView 的原生复制行为。
	e.Menu = mygo.NewMenu([]*mygo.MenuItem{copyItem})
}

// installNativeContextMenuPolicy 为主窗口或打印预览窗口的页面安装统一的原生右键菜单策略；返回解绑函数。
func installNativeContextMenuPolicy(page *mygo.Page) func() {
	if page == nil {
		return func() {}
	}
	return page.OnContextMenu(applyNativeContextMenuPolicy)
}
