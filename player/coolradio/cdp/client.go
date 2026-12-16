// Package cdp 经 WebView2 的远程调试连 COOL Radio 的页面，在页面内求值（#297，设计 4.1～4.3）。不开任何调试域，
// 不导航页面；读数脚本只读属性，续播的一次点击另见 coolradio 包。
package cdp

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"

	"Metabox-Nexus-PlayerCap/i18n"
	"Metabox-Nexus-PlayerCap/player/wsdial"

	"github.com/gorilla/websocket"
)

// DebugPort 是本程序给 COOL Radio 开的调试端口（设计 3.2）。
const DebugPort = 9225

const (
	// maxList 是 /json/list 响应体的上限。
	maxList = 1 << 20
	// maxMessage 是单条 CDP 消息的上限：读数脚本的输出各字段已截断，合计按最坏转义约 47 KB（设计 4.2）。
	maxMessage = 128 << 10
	// connectTimeout 是一次 Connect（取 /json/list、读完响应体、WebSocket 握手）的上限，同四家 CDP 客户端。
	connectTimeout = 5 * time.Second
	// callTimeout 是一次求值的上限，超时即关闭连接。
	callTimeout = 3 * time.Second
)

// pageOrigin 是 COOL Radio 页面的来源：目标页只认它。
const pageOrigin = "https://cooltv.top"

var (
	// ErrUnavailable 表示调试端口没有可用的 COOL Radio 页面，或连接已断开、回复不合协议。
	ErrUnavailable = i18n.Sentinel("COOL Radio CDP is not ready, or no COOL Radio page is available")
	// ErrEvalFailed 表示求值抛出异常，或返回值不是字符串：页面形状不符，连接照常可用。
	ErrEvalFailed = i18n.Sentinel("COOL Radio page evaluation threw an exception or returned an unexpected value")
)

type target struct {
	Type                 string `json:"type"`
	URL                  string `json:"url"`
	WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
}

// Client 串行发求值请求，不另起读取的 goroutine。取消或超时的调用关闭连接，迟到的回复不会被当成下一次的结果。
type Client struct {
	conn      *websocket.Conn
	gate      chan struct{}
	closed    chan struct{}
	closeOnce sync.Once
	id        uint64
}

// Connect 连 127.0.0.1:9225 上的 COOL Radio 页面。
func Connect(ctx context.Context) (*Client, error) {
	return connect(ctx, "http://127.0.0.1:"+strconv.Itoa(DebugPort)+"/json/list", connectTimeout)
}

func connect(ctx context.Context, endpoint string, timeout time.Duration) (*Client, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	hc := &http.Client{Transport: &http.Transport{Proxy: nil}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	defer hc.CloseIdleConnections()
	resp, err := hc.Do(req)
	if err != nil {
		return nil, i18n.Errorf("coolradio: CDP request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, ErrUnavailable
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxList+1))
	if err != nil {
		if ctx.Err() != nil {
			return nil, i18n.Errorf("coolradio: CDP request failed: %w", err)
		}
		return nil, ErrUnavailable
	}
	if len(body) > maxList {
		return nil, ErrUnavailable
	}
	var targets []target
	if json.Unmarshal(body, &targets) != nil {
		return nil, ErrUnavailable
	}
	ws, err := selectTarget(targets, endpoint)
	if err != nil {
		return nil, err
	}
	// selectTarget 已限定目标为 127.0.0.1，环境变量里的代理不作用于回环地址。
	conn, err := wsdial.Dial(ctx, ws)
	if err != nil {
		return nil, i18n.Errorf("coolradio: CDP connection failed: %w", err)
	}
	conn.SetReadLimit(maxMessage)
	return &Client{conn: conn, gate: make(chan struct{}, 1), closed: make(chan struct{})}, nil
}

// selectTarget 从 /json/list 里选 COOL Radio 的页面（设计 4.1）：type 为 page、url 为 https://cooltv.top 下的页面
// （主机逐字、不带端口与用户信息），webSocketDebuggerUrl 为 ws://127.0.0.1:<同端口>/devtools/page/…（不带查询串
// 与片段）。多个符合时取路径为 / 的，否则取第一个。没有符合的即失败，不退回任意页面：别的页面读不到 State，连上它
// 只会把「找不到 COOL Radio 的页面」报成「页面未就绪」。
func selectTarget(targets []target, endpoint string) (string, error) {
	e, err := url.Parse(endpoint)
	if err != nil || e.Scheme != "http" || e.Hostname() != "127.0.0.1" || e.User != nil {
		return "", ErrUnavailable
	}
	selected, root := "", false
	for _, t := range targets {
		if t.Type != "page" {
			continue
		}
		u, err := url.Parse(t.URL)
		if err != nil || u.Scheme+"://"+asciiLower(u.Host) != pageOrigin || u.User != nil {
			continue
		}
		w, err := url.Parse(t.WebSocketDebuggerURL)
		if err != nil || w.Scheme != "ws" || w.Hostname() != "127.0.0.1" || w.Port() != e.Port() || w.User != nil ||
			w.RawQuery != "" || w.ForceQuery || w.Fragment != "" || len(w.Path) <= len("/devtools/page/") || w.Path[:len("/devtools/page/")] != "/devtools/page/" {
			continue
		}
		isRoot := u.Path == "/" || u.Path == ""
		if selected == "" || (isRoot && !root) {
			selected, root = w.String(), isRoot
		}
	}
	if selected == "" {
		return "", ErrUnavailable
	}
	return selected, nil
}

// asciiLower 只折叠 ASCII 字母：strings.ToLower 会把 U+212A KELVIN SIGN 折成 k。
func asciiLower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if 'A' <= c && c <= 'Z' {
			b[i] = c + 'a' - 'A'
		}
	}
	return string(b)
}

func (c *Client) Close() error {
	var err error
	c.closeOnce.Do(func() { close(c.closed); err = c.conn.Close() })
	return err
}

// Evaluate 在页面内求值 expression，返回其字符串结果。参数为 returnByValue、silent，userGesture 为真时另带
// userGesture（续播的点击，设计 3.7.3）；不带 awaitPromise、includeCommandLineAPI。求值抛异常或结果不是字符串时
// 返回 ErrEvalFailed，连接照常可用；连接断开、超时（至多 3 s，超时即关闭连接）或回复不合协议时返回别的错误，
// 调用方据此结束会话。
func (c *Client) Evaluate(ctx context.Context, expression string, userGesture bool) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	select {
	case c.gate <- struct{}{}:
	case <-ctx.Done():
		return "", ctx.Err()
	case <-c.closed:
		return "", ErrUnavailable
	}
	defer func() { <-c.gate }()
	select {
	case <-c.closed:
		return "", ErrUnavailable
	default:
	}
	deadline, _ := ctx.Deadline()
	if err := c.conn.SetWriteDeadline(deadline); err != nil {
		return "", err
	}
	if err := c.conn.SetReadDeadline(deadline); err != nil {
		return "", err
	}
	// AfterFunc 只关闭连接；Close 可重入，能安全地打断 ReadMessage。
	stop := context.AfterFunc(ctx, func() { _ = c.Close() })
	defer stop()
	c.id++
	params := map[string]any{"expression": expression, "returnByValue": true, "silent": true}
	if userGesture {
		params["userGesture"] = true
	}
	request, err := json.Marshal(map[string]any{"id": c.id, "method": "Runtime.evaluate", "params": params})
	if err != nil {
		return "", err
	}
	if err := c.conn.WriteMessage(websocket.TextMessage, request); err != nil {
		c.Close()
		return "", i18n.Errorf("coolradio: CDP request failed: %w", err)
	}
	for {
		_, frame, err := c.conn.ReadMessage()
		if err != nil {
			c.Close()
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			return "", i18n.Errorf("coolradio: CDP response failed: %w", err)
		}
		var envelope struct {
			ID     uint64          `json:"id"`
			Error  json.RawMessage `json:"error"`
			Result struct {
				ExceptionDetails json.RawMessage `json:"exceptionDetails"`
				Result           struct {
					Value json.RawMessage `json:"value"`
				} `json:"result"`
			} `json:"result"`
		}
		if json.Unmarshal(frame, &envelope) != nil {
			c.Close()
			return "", ErrUnavailable
		}
		if envelope.ID != c.id {
			continue // 不开调试域，正常没有事件；有也跳过
		}
		// 协议层的错误（如导航中执行上下文被销毁）不是页面形状的问题：结束会话、重连。
		if len(envelope.Error) > 0 {
			return "", ErrUnavailable
		}
		if len(envelope.Result.ExceptionDetails) > 0 {
			return "", ErrEvalFailed
		}
		var value string
		if json.Unmarshal(envelope.Result.Result.Value, &value) != nil {
			return "", ErrEvalFailed
		}
		return value, nil
	}
}

// ReadExpression 是每拍的读数脚本（设计 4.3）：只读属性，不调用页面的任何函数，不写任何值；各字段截断。
// 输出的 JSON 由 coolradio 包按设计 4.5、2.1 判定。改它须同步设计 4.3 与 cdp 包的用例。
const ReadExpression = `(() => {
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

// ResumeExpression 是重启后续播的一次点击（设计 3.7.3），以 userGesture 求值：前置检查与点击在同一次求值里，页面
// 单线程执行，检查与点击之间状态不会变，不会把正在播的点成暂停。返回 state、radio、media、button、clicked、error
// 之一。这是对 COOL Radio 唯一的写操作；改它须同步设计 3.7.3 与 cdp 包的用例。
const ResumeExpression = `(() => {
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
