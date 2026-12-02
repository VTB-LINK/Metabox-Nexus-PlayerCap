//go:build windows

package main

// kugou：经 CDP 12233 调 SuperCall 864（getPlayInfo），与 player/kugou/cdp/client.go 的 GetPlayInfo 每拍做的同一调用；
// 选页规则同该文件的 connect（URL 含 desktop-popup 或标题含 desktop，否则第一页）。回复原串整串记录。
// 前提：酷狗已带 12233 调试端口运行（PlayerCap 的 watchdog 补丁所开）；本工具不打补丁、不重启酷狗。

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/gorilla/websocket"
)

var kugouSpec = &spec{interval: 100 * time.Millisecond, open: openKugou, view: kugouView}

// kugouJS 与 player/kugou/cdp/client.go 的 jsGetPlayInfo 只差回调名一行（kugou_test 比对）：PlayerCap 的回调名是
// "kgtmp_gpi_<毫秒>"，两边同一毫秒调用会撞名（doc/design/kugou-double-announce-design.md §7.1），这里换前缀并加随机后缀。
const kugouJS = `
new Promise(function(resolve) {
    var jname = "stopprobe_gpi_" + Date.now() + "_" + Math.floor(Math.random() * 1e9);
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

type kugouReader struct {
	conn *websocket.Conn
	id   int
}

func openKugou(ctx context.Context) (reader, string, error) {
	pages, err := cdpPages(ctx, "http://127.0.0.1:12233/json")
	if err != nil {
		return nil, "", err
	}
	if len(pages) == 0 {
		return nil, "", errNoPage
	}
	page := pages[0]
	for _, p := range pages {
		if strings.Contains(p.URL, "desktop-popup") || strings.Contains(p.Title, "desktop") {
			page = p
			break
		}
	}
	conn, err := cdpDial(ctx, page.WS)
	if err != nil {
		return nil, "", err
	}
	return &kugouReader{conn: conn}, page.Title + " (" + page.URL + ")", nil
}

func (r *kugouReader) read(ctx context.Context) (any, error) {
	r.id++
	v, err := cdpEval(ctx, r.conn, r.id, kugouJS, true, 5500*time.Millisecond)
	if err != nil {
		return nil, err
	}
	s, _ := asString(v) // 与 evaluateAsync 同口径：值不是字符串时按空串
	return parseKugou(s), nil
}

func (r *kugouReader) close() { r.conn.Close() }

// kugouReading 是一次 864 读数。raw 为空串：JS 侧回了空串、SuperCall 抛错或 3 s 超时（看 lat_ms 区分超时），
// PlayerCap 此时得 nil。
type kugouReading struct {
	Raw        string `json:"raw"`
	RawLen     int    `json:"raw_len"`
	RawTrunc   bool   `json:"raw_trunc,omitempty"`
	Status     string `json:"status"` // 回复的 status：有当前歌曲时 "1"，酷狗清空时回复只有 {"status":"0"}（#258 实测）
	PlayStatus string `json:"play_status"`
	Hash       string `json:"hash"`
	Filename   string `json:"filename"`
	Progress   string `json:"progress"` // 原值（#258 实测为 100 ns 单位）
	Duration   string `json:"duration"` // 原值，毫秒
	ParseErr   string `json:"parse_err,omitempty"`
}

func parseKugou(raw string) kugouReading {
	rd := kugouReading{RawLen: len(raw)}
	rd.Raw, rd.RawTrunc = truncate(raw)
	if raw == "" {
		return rd
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		rd.ParseErr, _ = truncate(err.Error())
		return rd
	}
	// 字段取值宽松：是字符串取其值，是数字等其它 JSON 值取原文，缺失为空串
	get := func(k string) string {
		var s string
		if json.Unmarshal(m[k], &s) == nil {
			return s
		}
		return string(m[k])
	}
	rd.Status, rd.PlayStatus, rd.Hash, rd.Filename, rd.Progress, rd.Duration =
		get("status"), get("play_status"), get("hash"), get("filename"), get("progress"), get("duration")
	rd.Filename, _ = truncate(rd.Filename)
	return rd
}

// kugouView：state 为 play_status（空回复 <空>、解析失败 <解析失败>、字段为空写作 ""），song 为 hash；
// 没有歌按 #258 的判据：status 为 "0" 且 hash 为空。
func kugouView(raw json.RawMessage) view {
	var rd kugouReading
	if json.Unmarshal(raw, &rd) != nil {
		return view{key: key{State: "<无法解析>"}}
	}
	switch {
	case rd.RawLen == 0:
		return view{key: key{State: "<空>"}}
	case rd.ParseErr != "":
		return view{key: key{State: "<解析失败>"}, Detail: rd.ParseErr}
	}
	st := rd.PlayStatus
	if st == "" {
		st = `""`
	}
	return view{
		key:    key{State: st, Song: rd.Hash, NoSong: rd.Status == "0" && rd.Hash == ""},
		Detail: "status=" + rd.Status + " progress=" + rd.Progress + " duration=" + rd.Duration + " " + rd.Filename,
	}
}
