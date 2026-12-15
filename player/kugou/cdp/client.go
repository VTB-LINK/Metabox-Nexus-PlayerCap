package cdp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"Metabox-Nexus-PlayerCap/i18n"
	"Metabox-Nexus-PlayerCap/logger"
	"Metabox-Nexus-PlayerCap/player/wsdial"

	"github.com/gorilla/websocket"
)

var log = logger.New("KuGou] [CDP") // 渲染为 [KuGou] [CDP]

const cdpPort = 12233

// DevToolsPage represents one entry from /json
type DevToolsPage struct {
	ID                   string `json:"id"`
	Title                string `json:"title"`
	Type                 string `json:"type"`
	URL                  string `json:"url"`
	WebSocketDebuggerUrl string `json:"webSocketDebuggerUrl"`
}

// PlayInfo holds the result of KgSuperCall.getPlayInfo (SuperCall 864)
type PlayInfo struct {
	// Status 是回复的 status：有当前歌曲时为 "1"；酷狗 20.1.22 清空（播完停止、清空列表）时回复只有 {"status":"0"}
	// （2026-12-01 真机实测，#258）；20.1.61 起播完停下时仍为 "1"，带上一首的 hash、play_status 为 "stopped"、
	// progress 为 "0"（2026-12-13 真机实测，#287）。判读见 kugou 包的 classifyPlayInfo 与 stopZeroOf。类型异常不报错，
	// 见 looseString。
	Status     looseString `json:"status"`
	Filename   string      `json:"filename"`    // "Artist - Title"
	PlayStatus string      `json:"play_status"` // "playing" | "paused" | "stopped"
	Progress   string      `json:"progress"`    // 100 ns as string
	Duration   string      `json:"duration"`    // ms as string
	Cover      string      `json:"cover"`       // cover image URL
	Hash       string      `json:"hash"`        // song hash for lyrics API
	// OriginHash 是在线歌曲的原始 hash：20.1.61 起在线歌曲播完停下时，读数的 hash 回落为播放时读数里的这一项（#287），
	// 或换为同一 mix_song_id 的另一份（#296）。类型异常不报错，见 looseString。
	OriginHash looseString `json:"origin_hash"`
	AlbumID    string      `json:"album_id"`
	// MixSongID 是同一首歌各份（原唱、伴唱、各码率）共用的编号，参与核对队列条目（#291）与判播完（#296）。类型异常不报错，
	// 见 looseString。
	MixSongID looseString `json:"mix_song_id"`
	// QueueEntry 与 QueueLen 只在带播放队列的读（GetPlayInfoQueue，#291）里有：页面内从回复的 playlist 摘出 index 那一项与
	// 项数，整个队列不经 CDP。回复没有队列（不认 need_playlist 的版本，如酷狗 20.1.22）或 index 不在界内时 QueueEntry 为 nil。
	QueueEntry *QueueEntry `json:"pcap_queue_entry"`
	QueueLen   int         `json:"pcap_queue_n"`
}

// QueueEntry 是播放队列里 index 那一项的四个字段，页面内各转成字符串、截到 64 个字符（#291 设计 4.6）。
type QueueEntry struct {
	Hash       string `json:"hash"`
	OriginHash string `json:"origin_hash"`
	MixSongID  string `json:"mix_song_id"`
	Duration   string `json:"duration"` // ms as string
}

// looseString 解析时只接受 JSON 字符串，数字、null、对象等其他类型记为空串而不报错。status、origin_hash 与 mix_song_id 只是
// 判读的旁证：它们的类型异常若让整条回复解析失败，GetPlayInfo 返回错误，会话随之断开并清空缓存（#258、#287、#296）。
type looseString string

// UnmarshalJSON 实现 json.Unmarshaler。
func (s *looseString) UnmarshalJSON(b []byte) error {
	var v string
	if json.Unmarshal(b, &v) != nil {
		v = ""
	}
	*s = looseString(v)
	return nil
}

// cdpResult mirrors the CDP Runtime.evaluate response
type cdpResult struct {
	ID     int `json:"id"`
	Result struct {
		Result struct {
			Type  string      `json:"type"`
			Value interface{} `json:"value"`
		} `json:"result"`
		ExceptionDetails interface{} `json:"exceptionDetails,omitempty"`
	} `json:"result"`
}

// Client manages a CDP WebSocket connection to KuGou's desktop-popup page
type Client struct {
	wsUrl  string
	conn   *websocket.Conn
	msgID  int
	mu     sync.Mutex
	closed bool
	// queueLogged：本连接已为带播放队列的读打过 Detail（每会话一条，#291 设计第 8 节）。
	queueLogged atomic.Bool
}

// connectTimeout 是一次 Connect（取 /json、读完响应体、WebSocket 握手）的上限。调用方 waitForCDP 跑在 kugou 的轮询
// goroutine 上：端口接受连接而不完成响应时，没有上限它就永久停在这里，进程检查、90 s 期限与停止都不再执行。
const connectTimeout = 5 * time.Second

// maxJSONBytes 是 /json 响应体的读取上限。实际只有几个页面的条目，远小于此。
const maxJSONBytes = 1 << 20

// Connect fetches /json from port 12233, finds the desktop-popup page, and connects.
//
// ctx 取消（调用方停止、或它的等待期限到了）即中止；此外整个过程不超过 connectTimeout。
func Connect(ctx context.Context) (*Client, error) {
	return connect(ctx, fmt.Sprintf("http://127.0.0.1:%d", cdpPort), connectTimeout)
}

// connect 是 Connect 的实体：base 为 http://主机:端口，timeout 为整个过程的上限。测试经它连本地的测试服务。
func connect(ctx context.Context, base string, timeout time.Duration) (*Client, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// 请求、读响应体与 WebSocket 握手都随 ctx 中止（握手见 wsdial）。
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/json", nil)
	if err != nil {
		return nil, i18n.Errorf("GET /json: %w", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, i18n.Errorf("GET /json: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxJSONBytes))
	if err != nil {
		return nil, i18n.Errorf("read /json body: %w", err)
	}

	var pages []DevToolsPage
	if err := json.Unmarshal(body, &pages); err != nil {
		return nil, i18n.Errorf("parse /json: %w", err)
	}
	if len(pages) == 0 {
		return nil, i18n.Errorf("no DevTools pages found on port %d", cdpPort)
	}

	// Prefer desktop-popup page (has KgSuperCall), otherwise fall back to first page
	wsUrl := ""
	for _, p := range pages {
		if strings.Contains(p.URL, "desktop-popup") || strings.Contains(p.Title, "desktop") {
			wsUrl = p.WebSocketDebuggerUrl
			log.Info("Connecting to page: %s (%s)", p.Title, p.URL)
			break
		}
	}
	if wsUrl == "" {
		wsUrl = pages[0].WebSocketDebuggerUrl
		log.Info("Using first page: %s (%s)", pages[0].Title, pages[0].URL)
	}

	conn, err := wsdial.Dial(ctx, wsUrl)
	if err != nil {
		return nil, i18n.Errorf("WebSocket dial: %w", err)
	}

	c := &Client{wsUrl: wsUrl, conn: conn, msgID: 1}

	// Enable Runtime domain
	if err := c.sendNoReply(map[string]interface{}{
		"id":     0,
		"method": "Runtime.enable",
	}); err != nil {
		conn.Close()
		return nil, err
	}
	time.Sleep(200 * time.Millisecond)

	return c, nil
}

func (c *Client) sendNoReply(msg interface{}) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.conn.WriteJSON(msg)
}

// GetPlayInfo calls KgSuperCall.getPlayInfo (SuperCall 864) and returns the result.
// Uses a Promise wrapper so the async callback resolves before returning.
const jsGetPlayInfo = `
new Promise(function(resolve) {
    var jname = "kgtmp_gpi_" + Date.now();
    window[jname] = function(data) {
        window[jname] = null;
        resolve(typeof data === "string" ? data : JSON.stringify(data));
    };
    try {
        external.SuperCall(864, JSON.stringify({callback: jname}));
    } catch(e) {
        resolve("");
    }
    setTimeout(function() { resolve(""); }, 3000);
})
`

// jsGetPlayInfoQueue 同 jsGetPlayInfo，另请酷狗带上播放队列（need_playlist，20.1.61 认；不认它的版本如 20.1.22，回复里没有队列，同普通
// 读数）。回复的 playlist 不交回：另建对象复制其余顶层字段，playlist 为数组时加 pcap_queue_n（项数），index 为界内的整数时加
// pcap_queue_entry（该项的 hash、origin_hash、mix_song_id、duration，各转成字符串、截到 64 个字符）。队列随长度增长（实测约
// 400 字节一项），交回的不随它增长。任一步出错回空串，按读不到处理（#291 设计 4.6）。
const jsGetPlayInfoQueue = `
new Promise(function(resolve) {
    var jname = "kgtmp_gpq_" + Date.now();
    window[jname] = function(data) {
        window[jname] = null;
        try {
            var r = typeof data === "string" ? JSON.parse(data) : data;
            var out = {};
            Object.keys(r).forEach(function(k) {
                if (k !== "playlist") out[k] = r[k];
            });
            var list = r.playlist;
            if (Array.isArray(list)) {
                out.pcap_queue_n = list.length;
                var i = r.index;
                if (typeof i === "number" && Math.floor(i) === i && i >= 0 && i < list.length) {
                    var item = list[i], entry = {};
                    ["hash", "origin_hash", "mix_song_id", "duration"].forEach(function(f) {
                        entry[f] = String(item[f]).slice(0, 64);
                    });
                    out.pcap_queue_entry = entry;
                }
            }
            resolve(JSON.stringify(out));
        } catch(e) {
            resolve("");
        }
    };
    try {
        external.SuperCall(864, JSON.stringify({need_playlist: true, callback: jname}));
    } catch(e) {
        resolve("");
    }
    setTimeout(function() { resolve(""); }, 3000);
})
`

// GetPlayInfo retrieves the current play state from KuGou.
// JS 侧没有回复（3 s 未回调、SuperCall 抛异常）时返回 nil, nil：读不到，不等于没有歌（#258）。
func (c *Client) GetPlayInfo() (*PlayInfo, error) {
	return c.playInfo(jsGetPlayInfo)
}

// GetPlayInfoQueue 同 GetPlayInfo，另带回播放队列里 index 那一项与项数（QueueEntry、QueueLen，#291 设计 4.6）。本连接第一次
// 调用打一条 Detail，记项数与耗时。
func (c *Client) GetPlayInfoQueue() (*PlayInfo, error) {
	start := time.Now()
	info, err := c.playInfo(jsGetPlayInfoQueue)
	if err == nil && !c.queueLogged.Swap(true) {
		if ms := time.Since(start).Milliseconds(); info != nil && info.QueueLen > 0 {
			log.Detail("Read play info with the play queue: %d items, %d ms", info.QueueLen, ms)
		} else {
			log.Detail("Read play info with the play queue: no play queue in the reply, %d ms", ms)
		}
	}
	return info, err
}

// playInfo 以脚本 expr 取一次播放信息并解析，GetPlayInfo 与 GetPlayInfoQueue 共用。
func (c *Client) playInfo(expr string) (*PlayInfo, error) {
	raw, err := c.evaluateAsync(expr, 5*time.Second)
	if err != nil {
		return nil, err
	}
	if raw == "" {
		return nil, nil
	}

	var info PlayInfo
	if err := json.Unmarshal([]byte(raw), &info); err != nil {
		return nil, i18n.Errorf("parse PlayInfo: %w (raw: %s)", err, raw)
	}
	return &info, nil
}

// evaluateAsync executes a JS expression that returns a Promise and waits for it to resolve.
func (c *Client) evaluateAsync(expr string, timeout time.Duration) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.closed {
		return "", i18n.Errorf("connection closed")
	}

	id := c.msgID
	c.msgID++

	req := map[string]interface{}{
		"id":     id,
		"method": "Runtime.evaluate",
		"params": map[string]interface{}{
			"expression":    expr,
			"returnByValue": true,
			"awaitPromise":  true,
		},
	}

	if err := c.conn.WriteJSON(req); err != nil {
		c.markClosed()
		return "", i18n.Errorf("write: %w", err)
	}

	c.conn.SetReadDeadline(time.Now().Add(timeout + 500*time.Millisecond))
	for {
		var res cdpResult
		if err := c.conn.ReadJSON(&res); err != nil {
			c.markClosed()
			return "", i18n.Errorf("read: %w", err)
		}
		if res.ID != id {
			continue
		}
		if res.Result.ExceptionDetails != nil {
			return "", i18n.Errorf("JS exception: %v", res.Result.ExceptionDetails)
		}
		valStr, ok := res.Result.Result.Value.(string)
		if !ok {
			return "", nil
		}
		return valStr, nil
	}
}

// markClosed 置已断标志并关闭底层连接（幂等）。调用方须已持有 c.mu。读写失败的路径须经它，不得只置标志：Close 见已断
// 即跳过，只置标志的连接在 runSession 退出后关不掉，滞留到酷狗退出或被回收（issue #261）。
func (c *Client) markClosed() {
	if !c.closed {
		c.conn.Close()
		c.closed = true
	}
}

// Close closes the WebSocket connection.
func (c *Client) Close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.markClosed()
}

// IsClosed returns whether the connection is closed.
func (c *Client) IsClosed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}
