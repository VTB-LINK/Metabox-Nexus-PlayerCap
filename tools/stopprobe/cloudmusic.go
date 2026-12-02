//go:build windows

package main

// cloudmusicv3：直接用生产包 player/cloudmusic/cdp 的 Connect 与 Client.Extract（同一 jsPayload：Redux 的 playing
// 状态与 DOM 底栏），连接方式与 PlayerCap 相同（9222，选页规则同 connect）。Extract 只交出解析后的结构，故记录的是该
// 结构的全部字段（歌词只记行数），不是原串；curPlaying 为 null 时记为缺。
// 前提：网易云 v3 已带 9222 调试端口运行（PlayerCap 的 watchdog 以调试模式重启所开）；本工具不重启网易云。

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	cmcdp "Metabox-Nexus-PlayerCap/player/cloudmusic/cdp"
)

var cloudmusicSpec = &spec{interval: 100 * time.Millisecond, open: openCloudmusic, view: cloudmusicView}

type cloudmusicReader struct{ c *cmcdp.Client }

func openCloudmusic(ctx context.Context) (reader, string, error) {
	c, err := cmcdp.Connect(ctx)
	if err != nil {
		return nil, "", err
	}
	return &cloudmusicReader{c: c}, "网易云 CDP 9222", nil
}

type cloudmusicReading struct {
	Err               string          `json:"err,omitempty"` // Extract 出错而连接仍在（如页面回 'null: store not found'）
	PlayingState      int             `json:"playing_state"`
	CurPlaying        *cloudmusicSong `json:"cur_playing,omitempty"`
	CurrentProgress   float32         `json:"current_progress"`
	CurrentLyricIndex int             `json:"current_lyric_index"`
	Lyrics            int             `json:"lyrics"` // 歌词行数
	DomTimeSec        int             `json:"dom_time_sec"`
	DomSongName       string          `json:"dom_song_name"`
	DomArtist         string          `json:"dom_artist"`
	DomCoverURL       string          `json:"dom_cover_url"`
}

type cloudmusicSong struct {
	ID         string   `json:"id"`
	Name       string   `json:"name"`
	Artists    []string `json:"artists"`
	DurationMs int      `json:"duration_ms"`
	PicURL     string   `json:"pic_url"`
}

func (r *cloudmusicReader) read(context.Context) (any, error) {
	d, err := r.c.Extract()
	if err != nil {
		if r.c.IsClosed() {
			return nil, err
		}
		e, _ := truncate(err.Error())
		return cloudmusicReading{Err: e}, nil
	}
	rd := cloudmusicReading{
		PlayingState: d.PlayingState, CurrentProgress: d.CurrentProgress, CurrentLyricIndex: d.CurrentLyricIndex,
		Lyrics: len(d.Lyrics), DomTimeSec: d.DomTimeSec,
	}
	rd.DomSongName, _ = truncate(d.DomSongName)
	rd.DomArtist, _ = truncate(d.DomArtist)
	rd.DomCoverURL, _ = truncate(d.DomCoverUrl)
	if cp := d.CurPlaying; cp != nil {
		s := &cloudmusicSong{ID: cp.ID, DurationMs: cp.Track.Duration}
		s.Name, _ = truncate(cp.Track.Name)
		s.PicURL, _ = truncate(cp.Track.Album.PicUrl)
		for _, a := range cp.Track.Artists {
			n, _ := truncate(a.Name)
			s.Artists = append(s.Artists, n)
		}
		rd.CurPlaying = s
	}
	return rd, nil
}

func (r *cloudmusicReader) close() { r.c.Close() }

// cloudmusicView：state 为 PlayingState，song 为 curPlaying.id；没有歌按 cloudmusic.go snapshotHasSong 的判据：
// curPlaying 为 null，或歌名（DOM 底栏的，为空取 Redux 的）为空。
func cloudmusicView(raw json.RawMessage) view {
	var rd cloudmusicReading
	if json.Unmarshal(raw, &rd) != nil {
		return view{key: key{State: "<无法解析>"}}
	}
	if rd.Err != "" {
		return view{key: key{State: "<取数失败>"}, Detail: rd.Err}
	}
	k := key{State: strconv.Itoa(rd.PlayingState), NoSong: true}
	d := "dom=" + rd.DomSongName + " / " + rd.DomArtist + " t=" + strconv.Itoa(rd.DomTimeSec) + "s"
	if cp := rd.CurPlaying; cp != nil {
		name := rd.DomSongName
		if name == "" {
			name = cp.Name
		}
		k.Song, k.NoSong = cp.ID, name == ""
		d = "redux=" + cp.Name + " / " + strings.Join(cp.Artists, ", ") + " dur=" + strconv.Itoa(cp.DurationMs) + "ms  " + d
	} else {
		d = "curPlaying=null  " + d
	}
	return view{key: k, Detail: d}
}
