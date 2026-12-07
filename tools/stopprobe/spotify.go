//go:build windows

package main

// spotify：用生产包 player/spotify/cdp 的 Connect 与 Client.Evaluate，连接方式与 PlayerCap 相同（9223，开 Runtime 与
// Network 两个域；Network 域只旁观页面自己的请求头，不改页面）。每拍一次 Runtime.evaluate：表达式为生产的 snapshotJS
// 原样（底栏歌名、歌手、封面、进度条时长与位置、播放图标态；照抄于下，由 view_test 与生产源码比对），同一次求值里另取
// 几项只读的存在性（#231 设计 11.4）：底栏组件、进度条 input 是否存在及其 max 原文、播放按钮是否存在。snapshotJS 把「进度条
// 不存在」与「max 为 0」都读成时长 0，这几项把两者分开；选择器与 snapshotJS 所用相同（同由 view_test 核对）。记录的是
// 快照解析后的全部字段（与页面回的 JSON 同名同值）另加 dom，不是原串。
// 前提：Spotify 已带 9223 调试端口运行（PlayerCap 的 watchdog 所开）。

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	spcdp "Metabox-Nexus-PlayerCap/player/spotify/cdp"
)

var spotifySpec = &spec{interval: 100 * time.Millisecond, open: openSpotify, view: spotifyView}

type spotifyReader struct{ c *spcdp.Client }

func openSpotify(ctx context.Context) (reader, string, error) {
	c, err := spcdp.Connect(ctx)
	if err != nil {
		return nil, "", err
	}
	return &spotifyReader{c: c}, "Spotify CDP 9223", nil
}

// spotifyReading 是一拍读数：snapshotJS 的结果另加同一次求值取的 dom。
type spotifyReading struct {
	spcdp.Snapshot
	DOM *spotifyDOM `json:"dom,omitempty"` // 求值出错、回复解析失败时缺
}

type spotifyDOM struct {
	Widget bool    `json:"widget"` // 底栏组件 now-playing-widget-v2
	Input  bool    `json:"input"`  // 进度条 playback-progressbar 里的 input
	Max    *string `json:"max"`    // 该 input 的 max 原文（不解析）；input 不存在时为 null
	Button bool    `json:"button"` // 播放按钮 control-button-playpause
}

// spotifyExpr 是每拍求值的表达式。存在性与快照在同一次同步求值里取，其间页面不会变。
func spotifyExpr() string {
	return "(function(){var s=JSON.parse(" + snapshotJS() + ");" +
		"var q=function(x){return document.querySelector(x)};" +
		"var i=q('[data-testid=\"playback-progressbar\"] input');" +
		"s.dom={widget:!!q('[data-testid=\"now-playing-widget-v2\"]'),input:!!i,max:i?i.max:null," +
		"button:!!q('[data-testid=\"control-button-playpause\"]')};" +
		"return JSON.stringify(s);})()"
}

func (r *spotifyReader) read(context.Context) (any, error) {
	out, err := r.c.Evaluate(spotifyExpr())
	if err != nil && r.c.IsClosed() {
		return nil, err
	}
	return parseSpotify(out, err), nil
}

// parseSpotify 把一次求值的结果解为读数。求值出错而会话还在（页面抛异常、回的不是串）与回复解析失败都照实记在 err；
// 快照自身失败（ok=false）连同 dom 照记。
func parseSpotify(out string, err error) spotifyReading {
	var rd spotifyReading
	if err == nil {
		if e := json.Unmarshal([]byte(out), &rd); e != nil {
			err = fmt.Errorf("回复解析失败: %w", e)
		}
	}
	if err != nil {
		e, _ := truncate(err.Error())
		return spotifyReading{Snapshot: spcdp.Snapshot{Err: e}}
	}
	rd.Err, _ = truncate(rd.Err)
	rd.Title, _ = truncate(rd.Title)
	rd.Cover, _ = truncate(rd.Cover)
	if d := rd.DOM; d != nil && d.Max != nil {
		m, _ := truncate(*d.Max)
		d.Max = &m
	}
	return rd
}

func (r *spotifyReader) close() { r.c.Close() }

// spotifyView：state 为播放图标态（playing / paused / unknown / missing，missing 即播放按钮不在），song 为「歌名 — 歌手」，
// 歌名为空即没有歌（生产代码再按时长与是否播放过区分「没有曲目」与「读不到歌名」，见 spotify.go classifyTrack；时长在
// 说明里）。带 dom 的读数在 state 后附上时长为 0 的来由，使「进度条不存在」与「max 为 0」分段：底栏组件不在附「无底栏」，
// 进度条 input 不在附「无进度条」，input 在而时长为 0 附 max 原文（如 max="0"、max=""）。
func spotifyView(raw json.RawMessage) view {
	var s spotifyReading
	if json.Unmarshal(raw, &s) != nil {
		return view{key: key{State: "<无法解析>"}}
	}
	if !s.OK {
		return view{key: key{State: "<快照失败>"}, Detail: s.Err}
	}
	song := ""
	if s.Title != "" {
		song = s.Title + " — " + strings.Join(s.Artists, ", ")
	}
	state := s.State
	// 存在性标记只在时长为 0 时附上：有时长的读数保持原有分段（底栏与进度条是两个选择器，底栏不在时仍可读到时长）。
	if d := s.DOM; d != nil && s.DurationMs == 0 {
		if !d.Widget {
			state += " 无底栏"
		}
		switch {
		case !d.Input:
			state += " 无进度条"
		case d.Max != nil:
			state += " max=" + strconv.Quote(*d.Max)
		}
	}
	return view{
		key:    key{State: state, Song: song, NoSong: s.Title == ""},
		Detail: fmt.Sprintf("duration=%.0fms position=%.0fms", s.DurationMs, s.PositionMs),
	}
}

// 以下照抄 player/spotify/cdp/client.go 的两个图标常量与 snapshotJS（TestSpotifySnapshotJSInSync 比对）。

const (
	iconPlayingPrefix = "M2.7 1a.7.7 0 0 0-.7.7v12.6"
	iconPausedPrefix  = "M3 1.713a.7.7 0 0 1 1.05-.607l10.89"
)

func snapshotJS() string {
	return "(function(){try{" +
		"var q=function(s){return document.querySelector(s)};" +
		"var w=q('[data-testid=\"now-playing-widget-v2\"]');" +
		"var bl=w?w.querySelector('[data-testid=\"now-playing-widget-v2-byline\"]'):null;" +
		"var ql=w?w.querySelector('[data-testid=\"context-item-info-quality\"]'):null;" +
		"var te=w?w.querySelector('[dir=\"auto\"]'):null;" +
		"var title=(te&&!(bl&&bl.contains(te))&&!(ql&&ql.contains(te)))?(te.textContent||'').trim():'';" +
		"var artists=[];if(bl){var an=bl.querySelectorAll('[dir=\"auto\"]');" +
		"for(var i=0;i<an.length;i++){var t=(an[i].textContent||'').trim();if(t)artists.push(t);}}" +
		"var img=w?w.querySelector('[data-testid=\"cover-art-image\"]'):null;" +
		"var cover=img?(img.currentSrc||img.src||''):'';" +
		"var inp=q('[data-testid=\"playback-progressbar\"] input');" +
		"var durationMs=inp?Number(inp.max):0;" +
		"var positionMs=inp?Number(inp.value):0;" +
		"var bar=q('[data-testid=\"progress-bar\"]');" +
		"if(bar){var st=bar.getAttribute('style')||'';" +
		"var m=st.match(/--progress-bar-transform:\\s*([0-9.]+)%/);" +
		"if(m&&durationMs>0){positionMs=parseFloat(m[1])*durationMs/100;}}" +
		"var state='missing';var btn=q('[data-testid=\"control-button-playpause\"]');" +
		"if(btn){state='unknown';var p=btn.querySelector('svg path');var d=p?(p.getAttribute('d')||''):'';" +
		"if(d.indexOf(" + strconv.Quote(iconPlayingPrefix) + ")===0){state='playing';}" +
		"else if(d.indexOf(" + strconv.Quote(iconPausedPrefix) + ")===0){state='paused';}}" +
		"return JSON.stringify({ok:true,err:'',title:title,artists:artists,cover:cover," +
		"durationMs:durationMs,positionMs:positionMs,state:state});" +
		"}catch(e){return JSON.stringify({ok:false,err:String((e&&e.message)||e)});}})()"
}
