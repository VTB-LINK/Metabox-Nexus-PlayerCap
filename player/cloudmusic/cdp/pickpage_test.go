package cdp

// 本文件测 pickPage 的选页（#285）：主窗口 app.html 存在时一律选它，不论桌面宠物窗口排在前还是后；没有主窗口时沿用原有的
// 子串规则。

import "testing"

// TestPickPage
//
// 变异自证（实测变红）：精确匹配恒不命中（「宠物窗口在前」「宠物窗口在后」「主窗口前有 core 页面」三例）；精确匹配
// 不核对 Type（「同 URL 的 iframe」一例）。
func TestPickPage(t *testing.T) {
	page := func(url string) DevToolsPage {
		return DevToolsPage{Type: "page", URL: url, WebSocketDebuggerUrl: "ws://127.0.0.1:9222/devtools/page/" + url}
	}
	// URL 取自 #285 用户现场的日志。
	pet := page("orpheus://orpheus/pub/subApp.html?route=pet-desktop&uuid=6HKYVP&main=RBXPTR&width=260&height=379&x=200&y=200&path=")
	app := page(mainPageURL)
	core := page("orpheus://orpheus/pub/core.html")
	appIframe := app
	appIframe.Type = "iframe"
	appIframe.WebSocketDebuggerUrl = "ws://iframe"

	cases := []struct {
		name  string
		pages []DevToolsPage
		want  DevToolsPage
	}{
		{"宠物窗口在前（#285 现场顺序）", []DevToolsPage{pet, app}, app},
		{"宠物窗口在后", []DevToolsPage{app, pet}, app},
		{"只有主窗口", []DevToolsPage{app}, app},
		{"主窗口前有 core 页面", []DevToolsPage{core, app}, app},
		{"同 URL 的 iframe 不算主窗口", []DevToolsPage{appIframe, core}, core},

		// 没有主窗口：沿用子串规则，行为同改动之前。
		{"无主窗口：含 core 的页面", []DevToolsPage{page("orpheus://orpheus/pub/a.html"), core, page("orpheus://orpheus/pub/b.html")}, core},
		{"无主窗口：都不含 core/main 时取最后一个", []DevToolsPage{page("orpheus://orpheus/pub/a.html"), page("orpheus://orpheus/pub/b.html")}, page("orpheus://orpheus/pub/b.html")},
		{"无主窗口：跳过 notrack=true", []DevToolsPage{page("orpheus://orpheus/pub/b.html"), page("orpheus://orpheus/pub/core.html?notrack=true")}, page("orpheus://orpheus/pub/b.html")},
		{"无 orpheus 页面：取第一个", []DevToolsPage{page("devtools://devtools/x"), page("chrome://y")}, page("devtools://devtools/x")},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ws, url := pickPage(c.pages)
			if url != c.want.URL || ws != c.want.WebSocketDebuggerUrl {
				t.Errorf("选中 %q（%q），期望 %q", url, ws, c.want.URL)
			}
		})
	}
}
