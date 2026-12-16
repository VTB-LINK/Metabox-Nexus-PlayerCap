package cdp

// 本文件测目标页的选择（设计 4.1，第 32、33 条）。
//
// 变异自证（go test -overlay 换入改过的 client.go，实测变红的用例）：不查页面的主机（任意主机都选）、取不到时
// 退回第一个 page：TestSelectTarget、TestConnectListFailures；不查 webSocketDebuggerUrl 的端口、不优先路径为 /
// 的：TestSelectTarget。

import (
	"errors"
	"testing"
)

const endpoint = "http://127.0.0.1:9225/json/list"

func page(u, ws string) target { return target{Type: "page", URL: u, WebSocketDebuggerURL: ws} }

const goodWS = "ws://127.0.0.1:9225/devtools/page/AB12"

func TestSelectTarget(t *testing.T) {
	sw := target{Type: "service_worker", URL: "https://cooltv.top/sw.js", WebSocketDebuggerURL: "ws://127.0.0.1:9225/devtools/page/SW"}
	ok := []struct {
		name    string
		targets []target
		want    string
	}{
		// 第 32 条
		{"service_worker 在前、页面在后", []target{sw, page("https://cooltv.top/", goodWS)}, goodWS},
		{"带查询串的页面", []target{page("https://cooltv.top/?a=1", goodWS)}, goodWS},
		{"主机大写", []target{page("https://CoolTV.Top/", goodWS)}, goodWS},
		{"两个符合时取路径为 / 的", []target{
			page("https://cooltv.top/chat", "ws://127.0.0.1:9225/devtools/page/C1"),
			page("https://cooltv.top/", "ws://127.0.0.1:9225/devtools/page/R1"),
			page("https://cooltv.top/", "ws://127.0.0.1:9225/devtools/page/R2"),
		}, "ws://127.0.0.1:9225/devtools/page/R1"},
		{"都不是 / 时取第一个", []target{
			page("https://cooltv.top/a", "ws://127.0.0.1:9225/devtools/page/A"),
			page("https://cooltv.top/b", "ws://127.0.0.1:9225/devtools/page/B"),
		}, "ws://127.0.0.1:9225/devtools/page/A"},
		{"不符合的在前", []target{page("https://www.cooltv.top/", "ws://127.0.0.1:9225/devtools/page/W"), page("https://cooltv.top/", goodWS)}, goodWS},
	}
	for _, c := range ok {
		t.Run(c.name, func(t *testing.T) {
			got, err := selectTarget(c.targets, endpoint)
			if err != nil || got != c.want {
				t.Errorf("selectTarget = (%q, %v)，期望 %q", got, err, c.want)
			}
		})
	}
	// 第 33 条：只有这些时连接失败，不退回任意 page。
	bad := []struct {
		name string
		t    target
	}{
		{"主机是 cooltv.top 的后缀扩展", page("https://cooltv.top.example.com/", goodWS)},
		{"子域名", page("https://www.cooltv.top/", goodWS)},
		{"http", page("http://cooltv.top/", goodWS)},
		{"带用户信息", page("https://u@cooltv.top/", goodWS)},
		{"带端口", page("https://cooltv.top:8443/", goodWS)},
		{"about:blank", page("about:blank", goodWS)},
		{"路径里含 cooltv.top", page("https://example.com/cooltv.top/", goodWS)},
		{"service_worker", target{Type: "service_worker", URL: "https://cooltv.top/sw.js", WebSocketDebuggerURL: goodWS}},
		{"ws 主机为 localhost", page("https://cooltv.top/", "ws://localhost:9225/devtools/page/AB12")},
		{"ws 主机为别的地址", page("https://cooltv.top/", "ws://192.168.1.2:9225/devtools/page/AB12")},
		{"ws 端口不是 9225", page("https://cooltv.top/", "ws://127.0.0.1:9226/devtools/page/AB12")},
		{"ws 路径不以 /devtools/page/ 开头", page("https://cooltv.top/", "ws://127.0.0.1:9225/devtools/browser/AB12")},
		{"ws 路径只有前缀", page("https://cooltv.top/", "ws://127.0.0.1:9225/devtools/page/")},
		{"ws 带查询串", page("https://cooltv.top/", "ws://127.0.0.1:9225/devtools/page/AB12?x=1")},
		{"ws 带片段", page("https://cooltv.top/", "ws://127.0.0.1:9225/devtools/page/AB12#x")},
		{"ws 是 wss", page("https://cooltv.top/", "wss://127.0.0.1:9225/devtools/page/AB12")},
		{"ws 带用户信息", page("https://cooltv.top/", "ws://u@127.0.0.1:9225/devtools/page/AB12")},
	}
	for _, c := range bad {
		t.Run("反例："+c.name, func(t *testing.T) {
			if got, err := selectTarget([]target{c.t}, endpoint); !errors.Is(err, ErrUnavailable) {
				t.Errorf("selectTarget = (%q, %v)，期望 ErrUnavailable", got, err)
			}
			// 与别的页面同在时也不退回别的页面。
			other := page("https://example.com/", "ws://127.0.0.1:9225/devtools/page/OTHER")
			if got, err := selectTarget([]target{other, c.t}, endpoint); !errors.Is(err, ErrUnavailable) {
				t.Errorf("与别的页面同在：selectTarget = (%q, %v)，期望 ErrUnavailable", got, err)
			}
		})
	}
	if _, err := selectTarget(nil, endpoint); !errors.Is(err, ErrUnavailable) {
		t.Errorf("没有目标：%v", err)
	}
}
