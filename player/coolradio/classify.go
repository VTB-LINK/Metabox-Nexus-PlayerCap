package coolradio

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/url"
	"regexp"
	"strings"
	"unicode/utf8"
)

// verdictKind 是一拍读数的判定（设计 4.5、2.1）。
type verdictKind int

const (
	vNotReady verdictKind = iota + 1 // 页面未就绪：载入中、导航走了、还没提交过显示
	vShape                           // 改版：全局变量或字段的形状不符
	vNoItem                          // 无显示项：未选台，或页面没有可显示的一项
	vItem                            // 有显示项
)

type verdict struct {
	kind   verdictKind
	item   displayItem // vItem 时有效
	reason string      // vShape 时的原因分类，不含页面内容
	radio  bool        // 已选台（currentRadio 为对象）
	state  string      // currentState
	ver    string      // CoolNative.version，只写日志
}

// pageOrigin 是 COOL Radio 页面的来源。
const pageOrigin = "https://cooltv.top"

// pageStates 是 currentState 的已知取值；playing 与 loading 为在播（设计 2.1）。
var pageStates = map[string]bool{"playing": true, "loading": true, "idle": false, "paused": false, "error": false}

// rawReading 是读数脚本（cdp.ReadExpression）输出的 JSON。各字段先保留原文，按 4.5 逐项判形状。
type rawReading struct {
	V      json.RawMessage `json:"v"`
	Origin json.RawMessage `json:"origin"`
	Ready  json.RawMessage `json:"ready"`
	Err    json.RawMessage `json:"err"`
	State  json.RawMessage `json:"state"`
	Radio  json.RawMessage `json:"radio"`
	Song   json.RawMessage `json:"song"`
	MD     json.RawMessage `json:"md"`
	Ver    json.RawMessage `json:"ver"`
}

type rawRadio struct {
	ID   json.RawMessage `json:"id"`
	Name json.RawMessage `json:"name"`
	Vod  bool            `json:"vod"`
}

type rawSong struct {
	Title     json.RawMessage `json:"title"`
	Artist    json.RawMessage `json:"artist"`
	Programme bool            `json:"programme"`
}

type rawMeta struct {
	Title  json.RawMessage `json:"title"`
	Artist json.RawMessage `json:"artist"`
	Art    json.RawMessage `json:"art"`
	NoSong json.RawMessage `json:"noSong"`
}

// str 在 raw 是 JSON 字符串时返回它。
func str(raw json.RawMessage) (string, bool) {
	var s string
	if len(raw) == 0 || raw[0] != '"' || json.Unmarshal(raw, &s) != nil {
		return "", false
	}
	return s, true
}

func isNull(raw json.RawMessage) bool {
	return len(raw) == 0 || bytes.Equal(raw, []byte("null"))
}

func isObject(raw json.RawMessage) bool { return len(raw) > 0 && raw[0] == '{' }

// shape 把字段分成：缺省或 null、脚本标出的 "bad" / "missing"、对象、别的（同样视为形状不符）。
func shape(raw json.RawMessage) string {
	switch {
	case isNull(raw):
		return "null"
	case isObject(raw):
		return "object"
	}
	if s, ok := str(raw); ok && (s == "bad" || s == "missing") {
		return s
	}
	return "bad"
}

// classify 判定一拍读数（设计 4.5，先命中者为准）：页面未就绪 → 改版 → 按 2.1 定显示项。evalErr 为
// cdp.ErrEvalFailed（求值抛异常、结果不是字符串）时按改版处理。
func classify(raw string, evalErr error) verdict {
	if evalErr != nil {
		return verdict{kind: vShape, reason: "eval_exception"}
	}
	var r rawReading
	if json.Unmarshal([]byte(raw), &r) != nil {
		return verdict{kind: vShape, reason: "not_json"}
	}
	ver, _ := str(r.Ver)
	origin, _ := str(r.Origin)
	ready, _ := str(r.Ready)
	errSet := !isNull(r.Err)
	radioShape, songShape, mdShape := shape(r.Radio), shape(r.Song), shape(r.MD)

	// 1. 页面未就绪。
	if origin != pageOrigin || (errSet && ready != "complete") || (!errSet && radioShape == "object" && mdShape == "null") {
		return verdict{kind: vNotReady, ver: ver}
	}
	// 2. 改版。
	shapeErr := func(reason string) verdict { return verdict{kind: vShape, reason: reason, ver: ver} }
	if errSet {
		if e, _ := str(r.Err); e == "unreachable" || e == "type" {
			return shapeErr("state_" + e)
		}
		return shapeErr("state_err")
	}
	if !bytes.Equal(bytes.TrimSpace(r.V), []byte("1")) {
		return shapeErr("version")
	}
	state, _ := str(r.State)
	playing, known := pageStates[state]
	if !known {
		return shapeErr("state")
	}
	if radioShape == "bad" || radioShape == "missing" {
		return shapeErr("radio_type")
	}
	if songShape == "bad" || songShape == "missing" {
		return shapeErr("song_type")
	}
	if mdShape == "bad" {
		return shapeErr("md_type")
	}
	if mdShape == "missing" {
		return shapeErr("md_missing")
	}
	var radio rawRadio
	var song rawSong
	var md rawMeta
	if radioShape == "object" {
		if json.Unmarshal(r.Radio, &radio) != nil {
			return shapeErr("radio_type")
		}
		if _, ok := str(radio.Name); !ok {
			return shapeErr("radio_name")
		}
	}
	if songShape == "object" {
		if json.Unmarshal(r.Song, &song) != nil {
			return shapeErr("song_type")
		}
		if _, ok := str(song.Title); !ok {
			return shapeErr("song_title")
		}
	}
	var noSong bool
	if radioShape == "object" && mdShape == "object" {
		if json.Unmarshal(r.MD, &md) != nil || json.Unmarshal(md.NoSong, &noSong) != nil || isNull(md.NoSong) {
			return shapeErr("md_fields")
		}
		if _, ok := str(md.Title); !ok {
			return shapeErr("md_fields")
		}
	}

	// 3. 显示项。未选台时不看 md：只开聊天室时它没有 noSong。
	v := verdict{kind: vNoItem, radio: radioShape == "object", state: state, ver: ver}
	if !v.radio {
		return v
	}
	id, _ := str(radio.ID)
	name, _ := str(radio.Name)
	station := "name:" + name
	if id != "" {
		station = "id:" + id
	}
	art, _ := str(md.Art)
	cover := restoreCover(art)
	songTitle, _ := str(song.Title)
	switch {
	case !noSong && !radio.Vod && songShape == "object" && !song.Programme && strings.TrimSpace(songTitle) != "":
		artist, _ := str(song.Artist)
		it := newItem(strings.TrimSpace(songTitle), strings.TrimSpace(artist), cover, playing)
		it.key = station + "\x00song\x00" + it.singer + "\x00" + songFingerprint(it.name)
		v.kind, v.item = vItem, it
	case noSong:
		mdTitle, _ := str(md.Title)
		artist, _ := str(md.Artist)
		if strings.TrimSpace(mdTitle) == "" {
			return v
		}
		it := newItem(strings.TrimSpace(mdTitle), strings.TrimSpace(artist), cover, playing)
		it.key = station + "\x00programme\x00" + it.singer + "\x00" + it.name
		v.kind, v.item = vItem, it
	}
	return v
}

// newItem 拼出显示项的标题：歌手非空时「歌手 - 歌名」，否则即歌名，同 Apple Music（设计 2.3）。节目项的歌手位是
// 电台名，标题即「电台名 - 节目名」。
func newItem(name, singer, cover string, playing bool) displayItem {
	title := name
	if singer != "" {
		title = singer + " - " + name
	}
	return displayItem{name: name, singer: singer, title: title, cover: cover, playing: playing}
}

// bracketSegment 是歌名里的括号段：以 ( （ 【 [ 之一开头、) ） 】 ] 之一结尾、中间不含括号，同页面的 stableSongDisplay。
var bracketSegment = regexp.MustCompile(`[(（【\[][^(（【\[)）】\]]*[)）】\]]`)

// songFingerprint 是歌名的指纹（设计 2.4）：去掉括号段，合并连续空白，去首尾空白，转小写。指纹相同时页面保持
// 首次显示的歌名，本程序同样保持宣告时的。
func songFingerprint(name string) string {
	return strings.ToLower(strings.Join(strings.Fields(bracketSegment.ReplaceAllString(name, " ")), " "))
}

// restoreCover 把 lastMetadata.artwork 还原为原地址（设计 2.3）：/img_proxy 的 b64 参数按 base64url 解码、url 参数
// 取原值（相对地址，或 https://cooltv.top 下的），其余 http、https 的绝对地址原样，别的（站内默认图标、data:、
// 空串、解码失败）为空。还原结果须是 http 或 https 的绝对地址且有主机，否则为空。
func restoreCover(art string) string {
	if art == "" {
		return ""
	}
	u, err := url.Parse(art)
	if err != nil {
		return ""
	}
	out := ""
	switch {
	case u.Path == "/img_proxy" && u.User == nil && ((u.Scheme == "" && u.Host == "") || (u.Scheme == "https" && strings.EqualFold(u.Host, "cooltv.top"))):
		q := u.Query()
		switch {
		case q.Has("b64"):
			b, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(q.Get("b64"), "="))
			if err != nil || !utf8.Valid(b) {
				return ""
			}
			out = string(b)
		case q.Has("url"):
			out = q.Get("url")
		default:
			return ""
		}
	case u.Scheme == "http" || u.Scheme == "https":
		out = art
	default:
		return ""
	}
	o, err := url.Parse(out)
	if err != nil || (o.Scheme != "http" && o.Scheme != "https") || o.Hostname() == "" {
		return ""
	}
	return out
}
