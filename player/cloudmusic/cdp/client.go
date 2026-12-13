package cdp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"Metabox-Nexus-PlayerCap/i18n"
	"Metabox-Nexus-PlayerCap/logger"
	"Metabox-Nexus-PlayerCap/player"
	"Metabox-Nexus-PlayerCap/player/wsdial"

	"github.com/gorilla/websocket"
)

var log = logger.New("CloudMusic] [CDP") // 渲染为 [CloudMusic] [CDP]

// DevToolsPage represents a page returned by the /json endpoint
type DevToolsPage struct {
	ID                   string `json:"id"`
	Title                string `json:"title"`
	Type                 string `json:"type"`
	URL                  string `json:"url"`
	WebSocketDebuggerUrl string `json:"webSocketDebuggerUrl"`
}

// ForceFetchLyricsInRedux sends a one-off Redux dispatch to fetch lyrics.
// Uses {force: true} payload, matching what NetEase's own cover-click triggers.
func (c *Client) ForceFetchLyricsInRedux() error {
	js := `(async () => {
		try {
			const root = document.querySelector('#root');
			if (!root) return 'err: no root';
			let fiber = null;
			for (let k of Object.getOwnPropertyNames(root)) {
				if (k.startsWith('__reactContainer')) {
					fiber = root[k]; break;
				}
			}
			if (!fiber) return 'err: no react';
			let store = null;
			function walk(node, depth) {
				if (!node || depth > 80 || store) return;
				if (node.memoizedProps && node.memoizedProps.store && typeof node.memoizedProps.store.getState === 'function') {
					store = node.memoizedProps.store;
					return;
				}
				walk(node.child, depth + 1);
				if (!store) walk(node.sibling, depth + 1);
			}
			walk(fiber, 0);
			if (store) {
				store.dispatch({type: 'async:lyric/fetchLyric', payload: {force: true}});
				return 'ok';
			}
			return 'err: no store';
		} catch(e) { return 'err:' + e.message; }
	})()`

	res, err := c.EvaluateAsync(js)
	if err != nil {
		return err
	}
	if strings.HasPrefix(res, "err:") {
		// 必须走 %s：res 是页面 evaluate 回来的字符串，内容我们控制不了。
		// 直接 fmt.Errorf(res) 会把它当格式串解析 —— 里面有个 % 就吐 %!d(MISSING) 之类的垃圾，
		// 把真正的错误原因盖掉。go 1.24+ 的 vet 会报 non-constant format string。
		return fmt.Errorf("%s", res)
	}
	return nil
}

// Client manages the CDP connection
type Client struct {
	wsUrl  string
	conn   *websocket.Conn
	msgID  int
	mu     sync.Mutex
	closed bool
}

// Result represents the CDP RPC response
type Result struct {
	ID     int `json:"id"`
	Result struct {
		Result struct {
			Type  string      `json:"type"`
			Value interface{} `json:"value"`
		} `json:"result"`
		ExceptionDetails interface{} `json:"exceptionDetails,omitempty"`
	} `json:"result"`
}

type ExtractionData struct {
	PlayingState      int              `json:"playingState"`
	CurPlaying        *CurPlayingObj   `json:"curPlaying"`
	CurrentProgress   float32          `json:"currentProgress"`
	CurrentLyricIndex int              `json:"currentLyricIndex"`
	Lyrics            []ExtractedLyric `json:"lyrics"`
	DomTimeSec        int              `json:"domTimeSec"`
	DomSongName       string           `json:"domSongName"`
	DomArtist         string           `json:"domArtist"`
	DomCoverUrl       string           `json:"domCoverUrl"`
}

type CurPlayingObj struct {
	ID    string `json:"id"`
	Track struct {
		Name  string `json:"name"`
		Album struct {
			PicUrl string `json:"picUrl"`
		} `json:"album"`
		Artists []struct {
			Name string `json:"name"`
		} `json:"artists"`
		Duration int `json:"duration"` // ms
	} `json:"track"`
}

type ExtractedLyric struct {
	Index        int                      `json:"index"`
	Time         float32                  `json:"time"`
	Text         string                   `json:"text"`
	SubText      string                   `json:"subText"`
	RomaText     string                   `json:"romaText"`
	TextDetailed player.LyricTextDetailed `json:"textDetailed"`
	// RomaTextDetailed 是 RomaText 的逐字时间轴（lyric.FillRomaDetailed 的结果）；Redux 提取的行没有，为零值。
	RomaTextDetailed player.LyricTextDetailed `json:"romaTextDetailed"`
}

const jsPayload = `(() => {
	try {
		const root = document.querySelector('#root');
		if (!root) return 'null: no root';

		let fiber = null;
		const ownKeys = Object.getOwnPropertyNames(root);
		for (let i = 0; i < ownKeys.length; i++) {
			if (ownKeys[i].startsWith('__reactContainer')) {
				fiber = root[ownKeys[i]];
				break;
			}
		}
		if (!fiber) return 'null: no react container';
		
		let result = {
			playingState: 0,
			curPlaying: null,
			currentProgress: 0,
			currentLyricIndex: -1,
			lyrics: [],
			domTimeSec: -1,
			domSongName: '',
			domArtist: '',
			domCoverUrl: ''
		};
		
		// Read time from DOM
		try {
			let th = document.querySelector('.curtime-thumb');
			if (th) {
				let parts = (th.innerText || th.textContent).split('/');
				if (parts.length > 0) {
					let timeParts = parts[0].trim().split(':');
					if (timeParts.length === 2) {
						result.domTimeSec = parseInt(timeParts[0]) * 60 + parseInt(timeParts[1]);
					}
				}
			}
		} catch(e) {}

		// Read song name, artist, cover from bottom bar DOM
		try {
			let bar = document.querySelector('.default-bar-wrapper');
			if (bar) {
				let titleEl = bar.querySelector('.main-title');
				if (titleEl) {
					let t = titleEl.querySelector('.title');
					result.domSongName = (t || titleEl).textContent.trim();
				}
				let authorEl = bar.querySelector('.author');
				if (authorEl) result.domArtist = authorEl.textContent.trim();
				let coverImg = bar.querySelector('.miniVinylWrapper img');
				if (coverImg && coverImg.src) {
					let u = coverImg.src;
					let idx = u.indexOf('thumbnail=');
					if (idx > -1) {
						let end = u.indexOf('&', idx);
						u = u.substring(0, idx) + 'thumbnail=300y300' + (end > -1 ? u.substring(end) : '');
					}
					result.domCoverUrl = u;
				}
			}
		} catch(e) {}
		
		// Walk fiber tree with DFS (ORIGINAL STABLE pattern - stop at first store)
		let storeFound = false;
		function walk(node, depth) {
			if (!node || depth > 80 || storeFound) return;
			if (node.memoizedProps && node.memoizedProps.store && typeof node.memoizedProps.store.getState === 'function') {
				try {
					const st = node.memoizedProps.store.getState();
					if (st['playing']) {
						const playing = st['playing'];
						
						result.playingState = playing.playingState;
						result.curPlaying = playing.curPlaying;
						result.currentLyricIndex = playing.playingLyricLineNumber !== undefined ? playing.playingLyricLineNumber : -1;
						
						// async:lyric is optional (only exists when lyrics page is open)
						const lyricInfo = st['async:lyric'];
						if (lyricInfo && lyricInfo.lyricLines && Array.isArray(lyricInfo.lyricLines)) {
							lyricInfo.lyricLines.forEach((l, idx) => {
								result.lyrics.push({
									index: idx,
									time: l.time,
									text: l.lyric,
									subText: ''
								});
							});
						}
						storeFound = true;
						return;
					}
				} catch(e) {}
			}
			walk(node.child, depth + 1);
			if (!storeFound) walk(node.sibling, depth + 1);
		}
		walk(fiber, 0);

		if (!storeFound) {
			return 'null: store not found (depth 80)';
		}

		if (result.currentLyricIndex >= 0 && result.currentLyricIndex < result.lyrics.length) {
			result.currentProgress = result.lyrics[result.currentLyricIndex].time;
		}

		return JSON.stringify(result);
	} catch(e) {
		return 'Exception: ' + e.message;
	}
})()`

// connectTimeout 是一次 Connect（取 /json、读完响应体、WebSocket 握手）的上限。调用方 Start 跑在网易云的轮询 goroutine
// 上：9222 端口接受连接而不完成响应时，没有上限它就永久停在这里，进程检查与停止都不再执行。
const connectTimeout = 5 * time.Second

// maxJSONBytes 是 /json 响应体的读取上限。实际只有几个页面的条目，远小于此。
const maxJSONBytes = 1 << 20

// Connect fetches the debugger URL and connects WebSocket
//
// ctx 取消（调用方停止）即中止；此外整个过程不超过 connectTimeout。
func Connect(ctx context.Context) (*Client, error) {
	return connect(ctx, "http://127.0.0.1:9222", connectTimeout)
}

// connect 是 Connect 的实体：base 为 http://主机:端口，timeout 为整个过程的上限。测试经它连本地的测试服务。
func connect(ctx context.Context, base string, timeout time.Duration) (*Client, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// 请求、读响应体与 WebSocket 握手都随 ctx 中止（握手见 wsdial）。
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/json", nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxJSONBytes))
	if err != nil {
		return nil, err
	}

	var pages []DevToolsPage
	if err := json.Unmarshal(body, &pages); err != nil {
		return nil, err
	}

	log.Info("available pages:")
	for _, p := range pages {
		log.Detail("- type: %s, URL: %s", p.Type, p.URL)
	}

	if len(pages) == 0 {
		return nil, i18n.Errorf("no DevTools page found")
	}
	wsUrl, matchUrl := pickPage(pages)

	conn, err := wsdial.Dial(ctx, wsUrl)
	if err != nil {
		return nil, err
	}

	log.Info("target page: %s", matchUrl)

	return &Client{
		wsUrl: wsUrl,
		conn:  conn,
		msgID: 1,
	}, nil
}

// mainPageURL 是网易云主窗口的页面，取数所读的 Redux store（含 playing）在这个页面里。effect 的 targetPageURL 同此。
const mainPageURL = "orpheus://orpheus/pub/app.html"

// pickPage 从 /json 的页面列表（非空）中选出取数的目标页面，返回其 WebSocket 地址与 URL。
//
// 主窗口按 URL 精确匹配优先，没有主窗口时才用其后的子串规则。子串规则会选错：桌面宠物窗口的 URL
// （subApp.html?route=pet-desktop&…&main=…）查询参数含 "main"，选中后其 store 里没有 playing，取数一直报
// store not found，且该页面存续期间连接不断、不会重新选页（#285）。
func pickPage(pages []DevToolsPage) (wsUrl, matchUrl string) {
	for _, p := range pages {
		if p.Type == "page" && p.URL == mainPageURL {
			return p.WebSocketDebuggerUrl, p.URL
		}
	}

	// Try to find the core UI. "orpheus://orpheus/pub/core.html" or similar.
	// For now, we will prefer pages that are likely the main shell.
	for _, p := range pages {
		// NetEase main shell is typically the one with the core/app structure.
		// Avoid connecting to iframes when possible.
		if strings.HasPrefix(p.URL, "orpheus://") && p.Type == "page" && !strings.Contains(p.URL, "notrack=true") {
			wsUrl = p.WebSocketDebuggerUrl
			matchUrl = p.URL
			// Let's not immediately break, maybe we can find one with 'core'
			if strings.Contains(p.URL, "core") || strings.Contains(p.URL, "main") {
				break
			}
		}
	}

	if wsUrl == "" {
		for _, p := range pages {
			if strings.HasPrefix(p.URL, "orpheus://") {
				wsUrl = p.WebSocketDebuggerUrl
				matchUrl = p.URL
				break
			}
		}
	}
	if wsUrl == "" {
		wsUrl = pages[0].WebSocketDebuggerUrl
		matchUrl = pages[0].URL
	}
	return wsUrl, matchUrl
}

// Evaluate runs JS and parses our custom JSON payload
func (c *Client) Extract() (*ExtractionData, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	id := c.msgID
	c.msgID++

	req := map[string]interface{}{
		"id":     id,
		"method": "Runtime.evaluate",
		"params": map[string]interface{}{
			"expression":    jsPayload,
			"returnByValue": true,
		},
	}

	if err := c.conn.WriteJSON(req); err != nil {
		c.markClosed()
		return nil, err
	}

	c.conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	for {
		var res Result
		if err := c.conn.ReadJSON(&res); err != nil {
			c.markClosed()
			return nil, err
		}

		if res.ID == id {
			if res.Result.ExceptionDetails != nil {
				return nil, i18n.Errorf("JS Exception: %v", res.Result.ExceptionDetails)
			}

			valStr, ok := res.Result.Result.Value.(string)
			if !ok || valStr == "" || valStr == "null" {
				return nil, i18n.Errorf("extraction returned null or invalid. Got: %v", res.Result.Result.Value)
			}

			var data ExtractionData
			if err := json.Unmarshal([]byte(valStr), &data); err != nil {
				return nil, i18n.Errorf("json parse error: %v, raw string: %s", err, valStr)
			}
			return &data, nil
		}
	}
}

// markClosed 置已断标志并关闭底层连接（幂等）。读写失败的路径须经它，不得只置标志：runSession 因 IsClosed() 退出后
// 不调 Close，只置标志的连接没有别的关闭点，滞留到网易云退出或被回收（issue #261）。
func (c *Client) markClosed() {
	if !c.closed {
		c.conn.Close()
		c.closed = true
	}
}

func (c *Client) Close() {
	c.markClosed()
}

func (c *Client) IsClosed() bool {
	return c.closed
}

// Evaluate runs a synchronous JS expression and returns the string result
func (c *Client) Evaluate(expression string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	id := c.msgID
	c.msgID++

	req := map[string]interface{}{
		"id":     id,
		"method": "Runtime.evaluate",
		"params": map[string]interface{}{
			"expression":    expression,
			"returnByValue": true,
		},
	}

	if err := c.conn.WriteJSON(req); err != nil {
		c.markClosed()
		return "", err
	}

	c.conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	for {
		var res Result
		if err := c.conn.ReadJSON(&res); err != nil {
			c.markClosed()
			return "", err
		}
		if res.ID == id {
			if res.Result.ExceptionDetails != nil {
				return "", i18n.Errorf("JS Exception: %v", res.Result.ExceptionDetails)
			}
			valStr, ok := res.Result.Result.Value.(string)
			if !ok {
				return "", i18n.Errorf("unexpected return type: %v", res.Result.Result.Value)
			}
			return valStr, nil
		}
	}
}

// EvaluateAsync runs async JS (e.g. fetch) and returns the string result
func (c *Client) EvaluateAsync(expression string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	id := c.msgID
	c.msgID++

	req := map[string]interface{}{
		"id":     id,
		"method": "Runtime.evaluate",
		"params": map[string]interface{}{
			"expression":    expression,
			"returnByValue": true,
			"awaitPromise":  true,
		},
	}

	if err := c.conn.WriteJSON(req); err != nil {
		c.markClosed()
		return "", err
	}

	c.conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	for {
		var res Result
		if err := c.conn.ReadJSON(&res); err != nil {
			c.markClosed()
			return "", err
		}

		if res.ID == id {
			if res.Result.ExceptionDetails != nil {
				return "", i18n.Errorf("JS Exception: %v", res.Result.ExceptionDetails)
			}

			valStr, ok := res.Result.Result.Value.(string)
			if !ok {
				return "", i18n.Errorf("unexpected return type: %v", res.Result.Result.Value)
			}
			return valStr, nil
		}
	}
}

// SearchSongViaCDP uses the app's own fetch to search for a song and return ID
func (c *Client) SearchSongViaCDP(songName string, artist string) (string, error) {
	query := songName
	if artist != "" {
		query = songName + " " + artist
	}
	// Escape for JS string
	query = strings.ReplaceAll(query, `\`, `\\`)
	query = strings.ReplaceAll(query, `'`, `\'`)

	js := fmt.Sprintf(`(async () => {
		try {
			const r = await fetch('https://music.163.com/api/search/get?s=' + encodeURIComponent('%s') + '&type=1&limit=5');
			const d = await r.json();
			if (d.result && d.result.songs && d.result.songs.length > 0) {
				const target = '%s';
				for (let s of d.result.songs) {
					if (s.name === target) return String(s.id);
				}
				return String(d.result.songs[0].id);
			}
			return '';
		} catch(e) { return 'err:' + e.message; }
	})()`, query, strings.ReplaceAll(songName, `'`, `\'`))

	result, err := c.EvaluateAsync(js)
	if err != nil {
		return "", err
	}
	if result == "" || strings.HasPrefix(result, "err:") {
		return "", i18n.Errorf("search failed: %s", result)
	}
	return result, nil
}

// LyricFetchResult holds the result of a lyrics fetch via CDP
type LyricFetchResult struct {
	PureMusic bool
	NoLyric   bool
	Lrc       string
	Tlyric    string
	Romalrc   string
	Yrc       string
}

// FetchLyricsViaCDP uses the app's own fetch to get lyrics by song ID
func (c *Client) FetchLyricsViaCDP(songID string) (*LyricFetchResult, error) {
	js := fmt.Sprintf(`(async () => {
		try {
			const r = await fetch('https://music.163.com/api/song/lyric/v1?id=%s&cp=false&tv=0&lv=0&rv=0&kv=0&yv=0&ytv=0&yrv=0');
			const d = await r.json();
			if (d.pureMusic) return '[PURE_MUSIC]';
			if (d.nolyric) return '[NO_LYRIC]';
			if (d.lrc && d.lrc.lyric) return JSON.stringify({lrc: d.lrc.lyric, tlyric: (d.tlyric && d.tlyric.lyric) || '', romalrc: (d.romalrc && d.romalrc.lyric) || '', yrc: (d.yrc && d.yrc.lyric) || ''});
			return '';
		} catch(e) { return 'err:' + e.message; }
	})()`, songID)

	result, err := c.EvaluateAsync(js)
	if err != nil {
		return nil, err
	}
	if strings.HasPrefix(result, "err:") {
		return nil, i18n.Errorf("lyrics fetch failed: %s", result)
	}
	if result == "" {
		return nil, i18n.Errorf("lyrics fetch failed: empty result")
	}
	if result == "[PURE_MUSIC]" {
		return &LyricFetchResult{PureMusic: true}, nil
	}
	if result == "[NO_LYRIC]" {
		return &LyricFetchResult{NoLyric: true}, nil
	}
	var parsed struct {
		Lrc     string `json:"lrc"`
		Tlyric  string `json:"tlyric"`
		Romalrc string `json:"romalrc"`
		Yrc     string `json:"yrc"`
	}
	if err := json.Unmarshal([]byte(result), &parsed); err != nil {
		return nil, i18n.Errorf("lyrics JSON parse error: %v", err)
	}
	return &LyricFetchResult{Lrc: parsed.Lrc, Tlyric: parsed.Tlyric, Romalrc: parsed.Romalrc, Yrc: parsed.Yrc}, nil
}

// FetchCoverViaCDP uses the app's own fetch to get album cover URL by song ID.
// 返回 picUrl 原样，尺寸参数由调用方经 normalizeNeteaseCoverURL 统一补。
func (c *Client) FetchCoverViaCDP(songID string) (string, error) {
	js := fmt.Sprintf(`(async () => {
		try {
			const r = await fetch('https://music.163.com/api/song/detail/?ids=[%s]&id=%s');
			const d = await r.json();
			if (d.songs && d.songs.length > 0 && d.songs[0].album && d.songs[0].album.picUrl) {
				return d.songs[0].album.picUrl;
			}
			return '';
		} catch(e) { return 'err:' + e.message; }
	})()`, songID, songID)

	result, err := c.EvaluateAsync(js)
	if err != nil {
		return "", err
	}
	if result == "" || strings.HasPrefix(result, "err:") {
		return "", i18n.Errorf("cover fetch failed: %s", result)
	}
	return result, nil
}

// ExtractTlyricLines reads tlyricLines from Redux store via a separate CDP evaluate.
// Returns a map of millisecond timestamp -> translated lyric text.
func (c *Client) ExtractTlyricLines() map[int]string {
	js := `(() => {
		try {
			const root = document.querySelector('#root');
			if (!root) return '';
			let fiber = null;
			for (let k of Object.getOwnPropertyNames(root)) {
				if (k.startsWith('__reactContainer')) { fiber = root[k]; break; }
			}
			if (!fiber) return '';
			let store = null;
			function walk(node, depth) {
				if (!node || depth > 80 || store) return;
				if (node.memoizedProps && node.memoizedProps.store && typeof node.memoizedProps.store.getState === 'function') {
					store = node.memoizedProps.store; return;
				}
				walk(node.child, depth + 1);
				if (!store) walk(node.sibling, depth + 1);
			}
			walk(fiber, 0);
			if (!store) return '';
			const st = store.getState();
			const li = st['async:lyric'];
			if (!li || !li.tlyricLines || !Array.isArray(li.tlyricLines) || li.tlyricLines.length === 0) return '';
			let r = [];
			li.tlyricLines.forEach(tl => { if (tl.lyric) r.push({t: Math.round(tl.time * 1000), l: tl.lyric}); });
			return r.length > 0 ? JSON.stringify(r) : '';
		} catch(e) { return ''; }
	})()`

	result, err := c.Evaluate(js)
	if err != nil || result == "" {
		return nil
	}
	var items []struct {
		T int    `json:"t"`
		L string `json:"l"`
	}
	if err := json.Unmarshal([]byte(result), &items); err != nil {
		return nil
	}
	tmap := make(map[int]string, len(items))
	for _, item := range items {
		tmap[item.T] = item.L
	}
	return tmap
}
