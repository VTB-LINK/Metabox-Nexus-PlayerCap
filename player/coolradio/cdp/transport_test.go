package cdp

// 本文件以本地的假调试端口测连接与求值（第 34 条）：/json/list 的上限与状态码，读数的表达式与参数，回复的上限，
// 求值超时关闭连接，异常与非字符串结果。不连本机任何真实的端口。
//
// 变异自证（go test -overlay 换入改过的 client.go，实测变红的用例）：续播脚本去掉前置检查：TestScriptsAreDesignScripts；
// 读数脚本加调用页面函数：
// TestScriptsAreDesignScripts、TestEvaluateRequestShape；参数加 awaitPromise：TestEvaluateRequestShape；
// 单条消息上限放到 1 MiB：TestEvaluateReplyLimit；/json/list 上限放宽：TestConnectListFailures；求值异常当连接错误：
// TestEvaluateResultKinds；取消时不关闭连接：TestEvaluateCancelClosesConnection。

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// designReadScript 是设计 4.3 的读数脚本原文。ReadExpression 须与它逐字相同。
const designReadScript = `(() => {
  const cut = (v, n) => (typeof v === 'string' ? v.slice(0, n) : null);
  const out = { v: 1, origin: cut(location.origin, 64), ready: cut(document.readyState, 16) };
  let st;
  try { st = State; } catch (e) { out.err = 'unreachable'; return JSON.stringify(out); }
  if (typeof st !== 'object' || st === null) { out.err = 'type'; return JSON.stringify(out); }
  const r = st.currentRadio, s = st.currentSong, md = st.lastMetadata;
  out.state = cut(st.currentState, 16);
  out.radio = r == null ? null : typeof r !== 'object' ? 'bad' : {
    id: typeof r.stationId === 'number' ? String(r.stationId) : cut(r.stationId, 128),
    name: cut(r.name, 256), vod: r.vod === true };
  out.song = s == null ? null : typeof s !== 'object' ? 'bad' : {
    title: cut(s.title, 512), artist: cut(s.artist, 512), programme: s.is_programme === true };
  out.md = !('lastMetadata' in st) ? 'missing' : md == null ? null : typeof md !== 'object' ? 'bad' : {
    title: cut(md.title, 512), artist: cut(md.artist, 512), art: cut(md.artwork, 4096),
    noSong: typeof md.noSong === 'boolean' ? md.noSong : null };
  try { out.ver = cut(window.CoolNative.version, 32); } catch (e) {}
  return JSON.stringify(out);
})()`

// designResumeScript 是设计 3.7.3 的续播脚本原文。ResumeExpression 须与它逐字相同。
const designResumeScript = `(() => {
  try {
    if (State.currentState !== 'idle') return 'state';
    if (!State.currentRadio || !Array.isArray(State.currentSources) || State.currentSources.length === 0) return 'radio';
    const m = Player.getMediaElement();
    if (!m || m.paused !== true) return 'media';
    const b = document.getElementById('play-pause-btn');
    if (!b) return 'button';
    b.click();
    return 'clicked';
  } catch (e) { return 'error'; }
})()`

// request 是假页面收到的一次求值。
type request struct {
	ID     uint64         `json:"id"`
	Method string         `json:"method"`
	Params map[string]any `json:"params"`
}

// fakePage 起一个假调试端口：/json/list 列出一个 COOL Radio 页面，WebSocket 上每收到一次求值就交给 reply 回复。
type fakePage struct {
	srv  *httptest.Server
	mu   sync.Mutex
	reqs []request
}

func newFakePage(t *testing.T, list func(w http.ResponseWriter, ws string), reply func(c *websocket.Conn, r request)) *fakePage {
	t.Helper()
	f := &fakePage{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws := "ws" + strings.TrimPrefix(f.srv.URL, "http") + "/devtools/page/P1"
		if r.URL.Path == "/json/list" {
			if list != nil {
				list(w, ws)
				return
			}
			_ = json.NewEncoder(w).Encode([]target{page("https://cooltv.top/", ws)})
			return
		}
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			var req request
			if err := conn.ReadJSON(&req); err != nil {
				return
			}
			f.mu.Lock()
			f.reqs = append(f.reqs, req)
			f.mu.Unlock()
			reply(conn, req)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakePage) endpoint() string { return f.srv.URL + "/json/list" }

func (f *fakePage) requests() []request {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]request(nil), f.reqs...)
}

func value(c *websocket.Conn, id uint64, v any) {
	_ = c.WriteJSON(map[string]any{"id": id, "result": map[string]any{"result": map[string]any{"type": "string", "value": v}}})
}

func TestScriptsAreDesignScripts(t *testing.T) {
	if ReadExpression != designReadScript {
		t.Fatalf("ReadExpression 与设计 4.3 的脚本不同：\n%s", ReadExpression)
	}
	if ResumeExpression != designResumeScript {
		t.Fatalf("ResumeExpression 与设计 3.7.3 的脚本不同：\n%s", ResumeExpression)
	}
	for _, banned := range []string{"Lyrics.", "EPG.", "listenerNowMs", "getCurrent", ".click(", "await", "fetch("} {
		if strings.Contains(ReadExpression, banned) {
			t.Errorf("读数脚本含 %q", banned)
		}
	}
}

// 第 34 条：读数的表达式与 4.3 逐字相同、参数只有 expression、returnByValue、silent；续播另带 userGesture。
// 回复之前的事件与别的 id 被跳过。
func TestEvaluateRequestShape(t *testing.T) {
	f := newFakePage(t, nil, func(c *websocket.Conn, r request) {
		_ = c.WriteJSON(map[string]any{"method": "Runtime.consoleAPICalled"})
		_ = c.WriteJSON(map[string]any{"id": r.ID + 100, "result": map[string]any{}})
		value(c, r.ID, "ok")
	})
	c, err := connect(context.Background(), f.endpoint(), connectTimeout)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if got, err := c.Evaluate(context.Background(), ReadExpression, false); err != nil || got != "ok" {
		t.Fatalf("Evaluate = (%q, %v)", got, err)
	}
	if got, err := c.Evaluate(context.Background(), "1", true); err != nil || got != "ok" {
		t.Fatalf("带 userGesture 的 Evaluate = (%q, %v)", got, err)
	}
	reqs := f.requests()
	if len(reqs) != 2 {
		t.Fatalf("收到 %d 次求值", len(reqs))
	}
	r := reqs[0]
	if r.Method != "Runtime.evaluate" || r.Params["expression"] != designReadScript {
		t.Errorf("读数请求 %s %q", r.Method, r.Params["expression"])
	}
	want := map[string]any{"expression": designReadScript, "returnByValue": true, "silent": true}
	if len(r.Params) != len(want) || r.Params["returnByValue"] != true || r.Params["silent"] != true {
		t.Errorf("读数的参数 %v，期望恰为 %v", r.Params, want)
	}
	for _, k := range []string{"awaitPromise", "userGesture", "includeCommandLineAPI"} {
		if _, ok := r.Params[k]; ok {
			t.Errorf("读数的参数带 %s", k)
		}
	}
	if g := reqs[1].Params; g["userGesture"] != true || g["returnByValue"] != true || g["silent"] != true || len(g) != 4 {
		t.Errorf("带 userGesture 的参数 %v", g)
	}
}

// 第 34 条：/json/list 超过 1 MiB、非 200、不是 JSON、没有 COOL Radio 页面 → 连接失败。
func TestConnectListFailures(t *testing.T) {
	cases := map[string]func(w http.ResponseWriter, ws string){
		"超过 1 MiB": func(w http.ResponseWriter, ws string) {
			pad := strings.Repeat(" ", maxList)
			_, _ = w.Write([]byte(`[{"type":"page","url":"https://cooltv.top/","webSocketDebuggerUrl":"` + ws + `"}]` + pad))
		},
		"非 200": func(w http.ResponseWriter, ws string) {
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode([]target{page("https://cooltv.top/", ws)})
		},
		"不是 JSON": func(w http.ResponseWriter, ws string) { _, _ = w.Write([]byte("<html>")) },
		"没有 COOL Radio 页面": func(w http.ResponseWriter, ws string) {
			_ = json.NewEncoder(w).Encode([]target{page("https://example.com/", ws)})
		},
	}
	for name, list := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFakePage(t, list, func(*websocket.Conn, request) {})
			if c, err := connect(context.Background(), f.endpoint(), connectTimeout); err == nil {
				c.Close()
				t.Fatal("连接成功了")
			}
		})
	}
	// 正好 1 MiB 的不算超限（边界）。
	f := newFakePage(t, func(w http.ResponseWriter, ws string) {
		body := `[{"type":"page","url":"https://cooltv.top/","webSocketDebuggerUrl":"` + ws + `"}]`
		_, _ = w.Write([]byte(body + strings.Repeat(" ", maxList-len(body))))
	}, func(*websocket.Conn, request) {})
	c, err := connect(context.Background(), f.endpoint(), connectTimeout)
	if err != nil {
		t.Fatalf("正好 1 MiB：%v", err)
	}
	c.Close()
}

// 第 34 条：回复超过 128 KiB → 读失败（不是 ErrEvalFailed，会话据此结束）；128 KiB 以内照常。
func TestEvaluateReplyLimit(t *testing.T) {
	for _, c := range []struct {
		size int
		ok   bool
	}{{maxMessage - 1024, true}, {maxMessage + 1, false}} {
		f := newFakePage(t, nil, func(conn *websocket.Conn, r request) { value(conn, r.ID, strings.Repeat("x", c.size)) })
		cl, err := connect(context.Background(), f.endpoint(), connectTimeout)
		if err != nil {
			t.Fatal(err)
		}
		_, err = cl.Evaluate(context.Background(), ReadExpression, false)
		if c.ok && err != nil {
			t.Errorf("%d 字节的回复：%v", c.size, err)
		}
		if !c.ok && (err == nil || errors.Is(err, ErrEvalFailed)) {
			t.Errorf("%d 字节的回复：%v，期望读失败", c.size, err)
		}
		cl.Close()
	}
}

// 第 34 条：求值超时 → 连接关闭，之后的求值立即失败，迟到的回复不会被当成下一次的结果。
func TestEvaluateTimeoutClosesConnection(t *testing.T) {
	release := make(chan struct{})
	f := newFakePage(t, nil, func(c *websocket.Conn, r request) {
		if r.ID == 1 {
			<-release
		}
		value(c, r.ID, "late")
	})
	defer close(release)
	c, err := connect(context.Background(), f.endpoint(), connectTimeout)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := c.Evaluate(ctx, ReadExpression, false); err == nil || errors.Is(err, ErrEvalFailed) {
		t.Fatalf("超时的求值返回 %v", err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("超时的求值 %v 才返回", d)
	}
	if got, err := c.Evaluate(context.Background(), ReadExpression, false); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("超时之后的求值 = (%q, %v)，期望连接已关闭", got, err)
	}
}

// 求值途中取消（停止服务）→ 立即返回并关闭连接，不等满 3 s 的上限。
func TestEvaluateCancelClosesConnection(t *testing.T) {
	release := make(chan struct{})
	f := newFakePage(t, nil, func(c *websocket.Conn, r request) { <-release })
	defer close(release)
	c, err := connect(context.Background(), f.endpoint(), connectTimeout)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	start := time.Now()
	if _, err := c.Evaluate(ctx, ReadExpression, false); err == nil {
		t.Fatal("取消的求值没有报错")
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("取消之后 %v 才返回", d)
	}
	if _, err := c.Evaluate(context.Background(), ReadExpression, false); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("取消之后的求值：%v，期望连接已关闭", err)
	}
}

// 求值抛异常、结果不是字符串 → ErrEvalFailed，连接照常可用；协议层的错误 → 不是 ErrEvalFailed（会话结束）。
func TestEvaluateResultKinds(t *testing.T) {
	f := newFakePage(t, nil, func(c *websocket.Conn, r request) {
		switch r.ID {
		case 1:
			_ = c.WriteJSON(map[string]any{"id": r.ID, "result": map[string]any{"result": map[string]any{"type": "object"},
				"exceptionDetails": map[string]any{"text": "Uncaught ReferenceError"}}})
		case 2:
			_ = c.WriteJSON(map[string]any{"id": r.ID, "result": map[string]any{"result": map[string]any{"type": "number", "value": 1}}})
		case 3:
			_ = c.WriteJSON(map[string]any{"id": r.ID, "result": map[string]any{"result": map[string]any{"type": "undefined"}}})
		case 4:
			value(c, r.ID, "fine")
		default:
			_ = c.WriteJSON(map[string]any{"id": r.ID, "error": map[string]any{"code": -32000, "message": "Execution context was destroyed."}})
		}
	})
	c, err := connect(context.Background(), f.endpoint(), connectTimeout)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	for i, want := range []error{ErrEvalFailed, ErrEvalFailed, ErrEvalFailed} {
		if _, err := c.Evaluate(context.Background(), ReadExpression, false); !errors.Is(err, want) {
			t.Errorf("第 %d 次：%v，期望 %v", i+1, err, want)
		}
	}
	if got, err := c.Evaluate(context.Background(), ReadExpression, false); err != nil || got != "fine" {
		t.Fatalf("异常之后连接应照常可用：(%q, %v)", got, err)
	}
	if _, err := c.Evaluate(context.Background(), ReadExpression, false); err == nil || errors.Is(err, ErrEvalFailed) {
		t.Errorf("协议层的错误：%v，期望不是 ErrEvalFailed 的错误", err)
	}
}
