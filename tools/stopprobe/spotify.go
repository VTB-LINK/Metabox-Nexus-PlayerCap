//go:build windows

package main

// spotify：直接用生产包 player/spotify/cdp 的 Connect 与 Client.Snapshot（同一 snapshotJS：底栏歌名、歌手、封面、
// 进度条时长与位置、播放图标态），连接方式与 PlayerCap 相同（9223，开 Runtime 与 Network 两个域；Network 域只旁观
// 页面自己的请求头，不改页面）。Snapshot 只交出解析后的结构，故记录的是该结构的全部字段（与页面回的 JSON 同名同值），
// 不是原串。
// 前提：Spotify 已带 9223 调试端口运行（PlayerCap 的 watchdog 所开）。

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	spcdp "Metabox-Nexus-PlayerCap/player/spotify/cdp"
)

var spotifySpec = &spec{interval: 200 * time.Millisecond, open: openSpotify, view: spotifyView}

type spotifyReader struct{ c *spcdp.Client }

func openSpotify(ctx context.Context) (reader, string, error) {
	c, err := spcdp.Connect(ctx)
	if err != nil {
		return nil, "", err
	}
	return &spotifyReader{c: c}, "Spotify CDP 9223", nil
}

func (r *spotifyReader) read(context.Context) (any, error) {
	snap, err := r.c.Snapshot()
	if err != nil {
		if r.c.IsClosed() {
			return nil, err
		}
		// 页面答了但不是可用快照（ok=false、空串、解析失败）：会话还在，照实记下
		e, _ := truncate(err.Error())
		return spcdp.Snapshot{Err: e}, nil
	}
	snap.Title, _ = truncate(snap.Title)
	snap.Cover, _ = truncate(snap.Cover)
	return snap, nil
}

func (r *spotifyReader) close() { r.c.Close() }

// spotifyView：state 为播放图标态（playing / paused / unknown / missing），song 为「歌名 — 歌手」，歌名为空即没有歌
// （生产代码再按时长与是否播放过区分「没有曲目」与「读不到歌名」，见 spotify.go classifyTrack；时长在说明里）。
func spotifyView(raw json.RawMessage) view {
	var s spcdp.Snapshot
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
	return view{
		key:    key{State: s.State, Song: song, NoSong: s.Title == ""},
		Detail: fmt.Sprintf("duration=%.0fms position=%.0fms", s.DurationMs, s.PositionMs),
	}
}
