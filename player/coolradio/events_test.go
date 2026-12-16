package coolradio

// 本文件测显示项到对外事件的映射（设计 2.2、2.3），以显示项为输入：宣告的四件与封面补发、同一项不发、暂停与恢复、
// 封面跟随界面、在飞的封面下载被取代、清屏。由读数得出显示项的部分在 session_test.go。
// 用例注释里的「第 N 条」是设计第 7 节的编号。
//
// 变异自证（go test -overlay 换入改过的 session.go，实测变红的用例）：
//   - 封面变化当换项（换项判定加上封面不同）：TestCoverFollowsDisplay、TestInFlightCoverSuperseded；
//   - 封面只补不改（只在原封面为空时跟随）：同上两例；
//   - 换图不取新代次：TestInFlightCoverSuperseded；
//   - 封面回写不经 EmitForGen：TestInFlightCoverSuperseded、TestLateCoverAfterItemChangeDropped、TestClear；
//   - 清屏不作废代次：TestClear；
//   - playback_pause / playback_resume 带非 0 位置：TestPauseResumeSameItem；lyric_update 带非 0 位置：
//     TestAnnounceEventsAndCoverBackfill；暂停不发状态：TestPauseResumeSameItem；
//   - all_lyrics 的 lyrics 为 nil（序列化为 null）：TestAnnounceEventsAndCoverBackfill。

import (
	"context"
	"reflect"
	"testing"

	"Metabox-Nexus-PlayerCap/player"
)

var (
	songA = displayItem{key: "id:185\x00song\x00Olivia Rodrigo\x00stupid song", name: "stupid song", singer: "Olivia Rodrigo",
		title: "Olivia Rodrigo - stupid song", cover: "https://i.example/a.jpg", playing: true}
	songB = displayItem{key: "id:185\x00song\x00Lorde\x00royals", name: "Royals", singer: "Lorde",
		title: "Lorde - Royals", cover: "https://i.example/b.jpg", playing: true}
)

func newTestSession(t *testing.T) (*CoolRadioPlayer, *coverStub, *session) {
	t.Helper()
	p, cs := newTestPlayer(t)
	return p, cs, newSession(p, context.Background())
}

func with(it displayItem, f func(*displayItem)) displayItem {
	f(&it)
	return it
}

// 第 12 条（显示项一级）：宣告的四件按次序、字段全对；封面下载成功后补发一条带 base64 的歌曲信息，其余字段同宣告。
func TestAnnounceEventsAndCoverBackfill(t *testing.T) {
	p, cs, s := newTestSession(t)
	s.show(songA)
	evts := drain(p)
	if got, want := types(evts), []string{player.EventSongInfoUpdate, player.EventAllLyrics, player.EventLyricUpdate, player.EventStatusUpdate}; !reflect.DeepEqual(got, want) {
		t.Fatalf("宣告的事件 %v，期望 %v", got, want)
	}
	wantInfo := player.SongInfo{Name: songA.name, Singer: songA.singer, Title: songA.title, Cover: songA.cover}
	if got := *evts[0].Data.(*player.SongInfo); got != wantInfo {
		t.Errorf("song_info_update %+v，期望 %+v", got, wantInfo)
	}
	al := evts[1].Data.(*player.AllLyricsData)
	if al.Title != songA.title || al.Duration != 0 || al.Position != 0 || al.Progress != 0 || al.Count != 0 || al.Lyrics == nil || len(al.Lyrics) != 0 {
		t.Errorf("all_lyrics %+v", al)
	}
	if lu := *evts[2].Data.(*player.LyricUpdate); !reflect.DeepEqual(lu, player.LyricUpdate{Index: -1}) {
		t.Errorf("lyric_update %+v", lu)
	}
	if st := *evts[3].Data.(*player.StatusInfo); st != (player.StatusInfo{Status: "playing", Detail: songA.title}) {
		t.Errorf("status_update %+v", st)
	}
	if len(cs.jobs) != 1 {
		t.Fatalf("封面任务 %d 个，期望 1 个", len(cs.jobs))
	}
	if u := cs.run(t, 0, "B64A"); u != songA.cover {
		t.Errorf("下载了 %q，期望 %q", u, songA.cover)
	}
	evts = drain(p)
	wantInfo.CoverBase64 = "B64A"
	if len(evts) != 1 || evts[0].Type != player.EventSongInfoUpdate || *evts[0].Data.(*player.SongInfo) != wantInfo {
		t.Fatalf("补发 %+v，期望一条 %+v", evts, wantInfo)
	}
}

// 下载失败不补发；封面为空的不下载。
func TestCoverFailureAndEmptyCover(t *testing.T) {
	p, cs, s := newTestSession(t)
	s.show(songA)
	drain(p)
	cs.run(t, 0, "")
	if evts := drain(p); len(evts) != 0 {
		t.Errorf("下载失败仍补发了 %v", types(evts))
	}
	s.show(with(songB, func(i *displayItem) { i.cover = "" }))
	if len(cs.jobs) != 1 {
		t.Errorf("封面为空仍起了下载，任务 %d 个", len(cs.jobs))
	}
	if evts := drain(p); evts[0].Data.(*player.SongInfo).Cover != "" {
		t.Errorf("宣告的 cover %q", evts[0].Data.(*player.SongInfo).Cover)
	}
}

// 第 13 条（显示项一级）：同一项再 20 拍相同 → 没有事件、不重复下载；暂停的同。
func TestSameItemNoEvents(t *testing.T) {
	for _, it := range []displayItem{songA, with(songA, func(i *displayItem) { i.playing = false })} {
		p, cs, s := newTestSession(t)
		s.show(it)
		drain(p)
		for range 20 {
			s.show(it)
		}
		if evts := drain(p); len(evts) != 0 || len(cs.jobs) != 1 {
			t.Errorf("playing=%v：同一项 20 拍发了 %v，封面任务 %d 个", it.playing, types(evts), len(cs.jobs))
		}
	}
}

// 第 24 条（显示项一级）：首拍即暂停 → 宣告，状态 paused，没有 playback_pause。
func TestFirstShowPaused(t *testing.T) {
	p, _, s := newTestSession(t)
	s.show(with(songA, func(i *displayItem) { i.playing = false }))
	evts := drain(p)
	for _, e := range evts {
		if e.Type == player.EventPlaybackPause || e.Type == player.EventPlaybackResume {
			t.Fatalf("首拍发了 %s", e.Type)
		}
	}
	if st := *evts[len(evts)-1].Data.(*player.StatusInfo); st != (player.StatusInfo{Status: "paused", Detail: songA.title}) {
		t.Errorf("status_update %+v", st)
	}
}

// 暂停与恢复：显示项不变，只发 playback_pause / playback_resume（位置 0、进度 0）与状态，不重新宣告、不下载。
func TestPauseResumeSameItem(t *testing.T) {
	p, cs, s := newTestSession(t)
	s.show(songA)
	drain(p)
	s.show(with(songA, func(i *displayItem) { i.playing = false }))
	evts := drain(p)
	if got := types(evts); !reflect.DeepEqual(got, []string{player.EventPlaybackPause, player.EventStatusUpdate}) {
		t.Fatalf("暂停发了 %v", got)
	}
	if pt := *evts[0].Data.(*player.PlaybackTimeInfo); pt != (player.PlaybackTimeInfo{}) {
		t.Errorf("playback_pause %+v", pt)
	}
	if st := *evts[1].Data.(*player.StatusInfo); st != (player.StatusInfo{Status: "paused", Detail: songA.title}) {
		t.Errorf("暂停的状态 %+v", st)
	}
	s.show(songA)
	evts = drain(p)
	if got := types(evts); !reflect.DeepEqual(got, []string{player.EventPlaybackResume, player.EventStatusUpdate}) {
		t.Fatalf("恢复发了 %v", got)
	}
	if pt := *evts[0].Data.(*player.PlaybackTimeInfo); pt != (player.PlaybackTimeInfo{}) {
		t.Errorf("playback_resume %+v", pt)
	}
	if st := *evts[1].Data.(*player.StatusInfo); st != (player.StatusInfo{Status: "playing", Detail: songA.title}) {
		t.Errorf("恢复的状态 %+v", st)
	}
	if len(cs.jobs) != 1 {
		t.Errorf("暂停与恢复起了封面任务，共 %d 个", len(cs.jobs))
	}
}

// 第 18 条（显示项一级）：直接换到另一项 → 新一项的宣告，没有 clear_song_data。
func TestDirectSwitchAnnouncesWithoutClear(t *testing.T) {
	p, _, s := newTestSession(t)
	s.show(songA)
	drain(p)
	s.show(songB)
	evts := drain(p)
	if got, want := types(evts), []string{player.EventSongInfoUpdate, player.EventAllLyrics, player.EventLyricUpdate, player.EventStatusUpdate}; !reflect.DeepEqual(got, want) {
		t.Fatalf("换项发了 %v，期望 %v", got, want)
	}
	if evts[0].Data.(*player.SongInfo).Title != songB.title {
		t.Errorf("宣告的是 %q", evts[0].Data.(*player.SongInfo).Title)
	}
}

// 第 17 条（显示项一级）：同一项内封面改变 → 一条带新 cover、cover_base64 为空的歌曲信息（标题、歌名、歌手同宣告），
// 随后下载新地址；由有变空 → 一条 cover 为空的，不下载；由空变有 → 一条带新 cover 的并下载。都不重新宣告、不清屏。
func TestCoverFollowsDisplay(t *testing.T) {
	p, cs, s := newTestSession(t)
	s.show(songA)
	drain(p)
	step := func(cover string, wantJobs int) {
		t.Helper()
		s.show(with(songA, func(i *displayItem) { i.cover = cover }))
		evts := drain(p)
		want := player.SongInfo{Name: songA.name, Singer: songA.singer, Title: songA.title, Cover: cover}
		if len(evts) != 1 || evts[0].Type != player.EventSongInfoUpdate || *evts[0].Data.(*player.SongInfo) != want {
			t.Fatalf("封面换成 %q：发了 %+v，期望一条 %+v", cover, evts, want)
		}
		if len(cs.jobs) != wantJobs {
			t.Fatalf("封面换成 %q：封面任务 %d 个，期望 %d 个", cover, len(cs.jobs), wantJobs)
		}
	}
	step("https://i.example/logo.png", 2)
	if u := cs.run(t, 1, "B64L"); u != "https://i.example/logo.png" {
		t.Errorf("下载了 %q", u)
	}
	if evts := drain(p); len(evts) != 1 || evts[0].Data.(*player.SongInfo).CoverBase64 != "B64L" || evts[0].Data.(*player.SongInfo).Cover != "https://i.example/logo.png" {
		t.Errorf("新封面的补发 %+v", evts)
	}
	step("", 2)
	step(songA.cover, 3)
	// 地址不变的 20 拍：没有事件、不重复下载。
	for range 20 {
		s.show(songA)
	}
	if evts := drain(p); len(evts) != 0 || len(cs.jobs) != 3 {
		t.Errorf("地址不变仍发了 %v，封面任务 %d 个", types(evts), len(cs.jobs))
	}
}

// 第 25 条：在飞的下载被新地址取代。A 未返回时换成 B → 发 B 的歌曲信息、下载 B；A 随后返回 → 丢弃；B 返回 → 补发 B。
// B 先返回、A 后返回 → 只发 B 的。反例：A 在换图之前返回 → 照常补发 A。
func TestInFlightCoverSuperseded(t *testing.T) {
	b := "https://i.example/logo.png"
	withB := with(songA, func(i *displayItem) { i.cover = b })
	for _, order := range []string{"A 先返回", "B 先返回"} {
		t.Run(order, func(t *testing.T) {
			p, cs, s := newTestSession(t)
			s.show(songA)
			s.show(withB)
			drain(p)
			first, second := 0, 1
			if order == "B 先返回" {
				first, second = 1, 0
			}
			cs.run(t, first, "B64-"+[]string{"A", "B"}[first])
			cs.run(t, second, "B64-"+[]string{"A", "B"}[second])
			evts := drain(p)
			want := player.SongInfo{Name: songA.name, Singer: songA.singer, Title: songA.title, Cover: b, CoverBase64: "B64-B"}
			if len(evts) != 1 || *evts[0].Data.(*player.SongInfo) != want {
				t.Fatalf("补发 %+v，期望只有一条 %+v", evts, want)
			}
		})
	}
	t.Run("A 在换图之前返回", func(t *testing.T) {
		p, cs, s := newTestSession(t)
		s.show(songA)
		drain(p)
		cs.run(t, 0, "B64-A")
		if evts := drain(p); len(evts) != 1 || evts[0].Data.(*player.SongInfo).CoverBase64 != "B64-A" {
			t.Fatalf("A 的补发 %+v", evts)
		}
		s.show(withB)
		cs.run(t, 1, "B64-B")
		evts := drain(p)
		if len(evts) != 2 || evts[0].Data.(*player.SongInfo).Cover != b || evts[1].Data.(*player.SongInfo).CoverBase64 != "B64-B" {
			t.Fatalf("换图之后 %+v", evts)
		}
	})
}

// 第 26 条：A 的封面在换到另一项之后才返回 → 丢弃。
func TestLateCoverAfterItemChangeDropped(t *testing.T) {
	p, cs, s := newTestSession(t)
	s.show(songA)
	s.show(songB)
	drain(p)
	cs.run(t, 0, "B64-A")
	if evts := drain(p); len(evts) != 0 {
		t.Fatalf("上一项的封面补发了 %+v", evts)
	}
	cs.run(t, 1, "B64-B")
	if evts := drain(p); len(evts) != 1 || evts[0].Data.(*player.SongInfo).Title != songB.title {
		t.Fatalf("B 的补发 %+v", evts)
	}
}

// 清屏：已宣告的才发 clear_song_data，且作废在飞的封面；没有宣告过的不发。清屏之后同一项重新出现 → 再宣告一次。
func TestClear(t *testing.T) {
	p, cs, s := newTestSession(t)
	s.clear()
	if evts := drain(p); len(evts) != 0 {
		t.Fatalf("没有宣告过也清屏了 %v", types(evts))
	}
	s.show(songA)
	drain(p)
	s.clear()
	if got := types(drain(p)); !reflect.DeepEqual(got, []string{player.EventClearSongData}) {
		t.Fatalf("清屏发了 %v", got)
	}
	s.clear()
	if evts := drain(p); len(evts) != 0 {
		t.Fatalf("重复清屏发了 %v", types(evts))
	}
	cs.run(t, 0, "B64-A")
	if evts := drain(p); len(evts) != 0 {
		t.Fatalf("清屏之后封面补发了 %+v", evts)
	}
	s.show(songA)
	if got := types(drain(p)); len(got) != 4 || got[0] != player.EventSongInfoUpdate {
		t.Fatalf("清屏之后同一项再出现发了 %v，期望再宣告", got)
	}
}
