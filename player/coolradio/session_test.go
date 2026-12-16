package coolradio

// 本文件以读数驱动会话（设计 2.2～2.6、4.5，第 13～31、52 条）：撤歌与下一首、节目交界、封面跟随界面、括号段、
// 暂停与恢复、换台、未选台、页面未就绪、改版、断开。读数源是假的，记下每次求值的表达式与参数（第 52 条）。
//
// 变异自证（go test -overlay 换入改过的 session.go、classify.go 或 coolradio.go，实测变红的用例）：
//   - 撤歌按无显示项处理（节目项报 waiting_song 并清屏）：TestSongWithdrawnToProgramme 等 11 例（第 14 条）；
//   - 换项键不含电台：TestStationSwitch（第 22 条）；
//   - 换图按原始地址比较、不按还原后的：TestCoverFollowsReading（第 17 条，代理形式与直链交替的反例）；
//   - 封面直接用 md.art：TestAnnounceFromFixture、TestCoverFollowsReading（第 12、17 条）；
//   - 指纹相同时改用新歌名：TestBracketSuffixKeepsAnnouncedName（第 20 条）；指纹不去括号段：同一例；
//   - 未选台时先清屏后报状态：TestNoStationThenStation（第 23 条）；页面未就绪时同：TestPageNotReady（第 27 条）；
//     会话结束时先清屏后报状态：TestSessionEndStatusThenClear（第 29 条）；
//   - 改版的 Warn 不限一次：TestShapeChangedWarnsOnce（第 28 条）；ready 不看：TestPageNotReady；
//   - 读数求值带 userGesture：本文件全部 13 例（第 52 条，假读数源报错）；
//   - loading 当暂停：TestPauseResumeReading（第 21 条）；
//   - 进入没有显示项时只在本会话宣告过才清除（修正之前的写法）：TestNoItemClearsOncePerEntry 全部 7 个子例、
//     TestNoItemClearRetriesWhenQueueFull 两个子例，serverclear_test.go 两例（第 23 条）；
//   - 停在没有显示项时每拍都发清除：TestNoItemClearsOncePerEntry、TestNoItemClearRetriesWhenQueueFull、
//     TestNoStationThenStation；离开没有显示项时不重新待发：TestNoItemClearsOncePerEntry「每次进入各一次」、
//     TestNoStationThenStation；清除改用 Emit、不据入队结果重试：TestNoItemClearRetriesWhenQueueFull「仅余 1 槽」。
//   未能自证的一处：清除须在最近一次入队的状态为 no_song 之后才发。这道闸只在路由恰好于两次发送之间腾出空位时起作用，
//   假通道只在取数时收取，造不出这一时序，去掉它本文件各例仍绿（实测，同 sodamusic 的 nosong_test.go），靠读代码。

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"Metabox-Nexus-PlayerCap/i18n"
	"Metabox-Nexus-PlayerCap/player"
	"Metabox-Nexus-PlayerCap/player/coolradio/cdp"
	"Metabox-Nexus-PlayerCap/player/coolradio/watchdog"
)

// fakeSource 是假的页面：每次读数返回 next / nextErr，续播脚本返回 resumeReply / resumeErr。第 52 条：读数的表达式
// 须为 cdp.ReadExpression、不带 userGesture；续播脚本须为 cdp.ResumeExpression、带 userGesture，全程至多一次。
// 会话 goroutine 与用例 goroutine 都会碰它，读写经锁。
type fakeSource struct {
	t           *testing.T
	mu          sync.Mutex
	next        string
	nextErr     error
	reads       int
	closed      bool
	resumeReply string
	resumeErr   error
	resumes     int
}

func (f *fakeSource) Evaluate(_ context.Context, expression string, userGesture bool) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if expression == cdp.ResumeExpression && userGesture {
		if f.resumes++; f.resumes > 1 {
			f.t.Errorf("续播脚本求值了 %d 次", f.resumes)
		}
		return f.resumeReply, f.resumeErr
	}
	if expression != cdp.ReadExpression || userGesture {
		f.t.Errorf("求值了读数脚本之外的表达式或带了 userGesture（%v）：%.60q", userGesture, expression)
	}
	f.reads++
	return f.next, f.nextErr
}

func (f *fakeSource) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
	return nil
}

func (f *fakeSource) set(raw string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.next, f.nextErr = raw, err
}

func (f *fakeSource) isClosed() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.closed
}

func newReadingSession(t *testing.T) (*CoolRadioPlayer, *coverStub, *session, *fakeSource) {
	t.Helper()
	p, cs := newTestPlayer(t)
	src := &fakeSource{t: t}
	s := newSession(p, context.Background())
	s.src = src
	return p, cs, s, src
}

// feed 让会话读 n 拍同一条读数，返回这期间的事件。
func feed(t *testing.T, s *session, src *fakeSource, raw string, n int) []player.Event {
	t.Helper()
	src.set(raw, nil)
	for range n {
		if err := s.tick(); err != nil {
			t.Fatalf("tick: %v", err)
		}
	}
	return drain(s.p)
}

var announceTypes = []string{player.EventSongInfoUpdate, player.EventAllLyrics, player.EventLyricUpdate, player.EventStatusUpdate}

func announced(t *testing.T, evts []player.Event, title string) {
	t.Helper()
	if got := types(evts); !reflect.DeepEqual(got, announceTypes) {
		t.Fatalf("事件 %v，期望宣告 %v", got, announceTypes)
	}
	if got := evts[0].Data.(*player.SongInfo).Title; got != title {
		t.Fatalf("宣告的是 %q，期望 %q", got, title)
	}
}

func programme(t *testing.T, station, stationName, name, art string) string {
	t.Helper()
	return readingWith(t, playing(t), func(m map[string]any) {
		sub(m, "radio")["id"], sub(m, "radio")["name"] = station, stationName
		m["song"] = nil
		md := sub(m, "md")
		md["title"], md["artist"], md["art"], md["noSong"] = name, stationName, art, true
	})
}

func song(t *testing.T, station, artist, title, art string) string {
	t.Helper()
	return readingWith(t, playing(t), func(m map[string]any) {
		sub(m, "radio")["id"] = station
		sub(m, "song")["artist"], sub(m, "song")["title"] = artist, title
		md := sub(m, "md")
		md["title"], md["art"] = artist+" - "+title, art
	})
}

// 第 12 条（读数一级）：播放中夹具首拍宣告四件，封面为 md.art 还原出的直链；封面任务返回后补发 base64。
func TestAnnounceFromFixture(t *testing.T) {
	p, cs, s, src := newReadingSession(t)
	evts := feed(t, s, src, playing(t), 1)
	announced(t, evts, "Olivia Rodrigo - stupid song")
	want := player.SongInfo{Name: "stupid song", Singer: "Olivia Rodrigo", Title: "Olivia Rodrigo - stupid song", Cover: iheartArt}
	if got := *evts[0].Data.(*player.SongInfo); got != want {
		t.Errorf("song_info_update %+v", got)
	}
	if st := *evts[3].Data.(*player.StatusInfo); st != (player.StatusInfo{Status: "playing", Detail: want.Title}) {
		t.Errorf("status %+v", st)
	}
	if u := cs.run(t, 0, "B64"); u != iheartArt {
		t.Errorf("下载了 %q", u)
	}
	want.CoverBase64 = "B64"
	if evts := drain(p); len(evts) != 1 || *evts[0].Data.(*player.SongInfo) != want {
		t.Errorf("补发 %+v", evts)
	}
}

// 第 13 条：同一项 20 拍没有事件；节目项同。第 24 条：重启后夹具首拍即宣告，状态 paused，没有 playback_pause。
func TestSameReadingNoEvents(t *testing.T) {
	for _, name := range []string{"reading-playing.json", "reading-after-restart.json"} {
		t.Run(name, func(t *testing.T) {
			_, cs, s, src := newReadingSession(t)
			r := fixture(t, name)
			evts := feed(t, s, src, r, 1)
			if name == "reading-after-restart.json" {
				announced(t, evts, "KIIS 102.7 - 精彩节目")
				if st := *evts[3].Data.(*player.StatusInfo); st.Status != "paused" {
					t.Errorf("重启后首拍状态 %+v", st)
				}
			}
			if evts := feed(t, s, src, r, 20); len(evts) != 0 || len(cs.jobs) != 1 {
				t.Errorf("同一项 20 拍发了 %v，封面任务 %d 个", types(evts), len(cs.jobs))
			}
		})
	}
}

// 第 14 条：撤歌 → 节目项的宣告，状态与原来相同；没有 clear_song_data、没有 waiting_song；其后 10 拍没有事件。
// 第 15 条：下一首 → 歌曲项的宣告，没有 clear_song_data。
func TestSongWithdrawnToProgramme(t *testing.T) {
	_, _, s, src := newReadingSession(t)
	feed(t, s, src, playing(t), 1)
	prog := programme(t, "185", "KIIS 102.7", "精彩节目", logoArt)
	evts := feed(t, s, src, prog, 1)
	announced(t, evts, "KIIS 102.7 - 精彩节目")
	if st := *evts[3].Data.(*player.StatusInfo); st != (player.StatusInfo{Status: "playing", Detail: "KIIS 102.7 - 精彩节目"}) {
		t.Errorf("撤歌后的状态 %+v", st)
	}
	if info := *evts[0].Data.(*player.SongInfo); info.Name != "精彩节目" || info.Singer != "KIIS 102.7" || info.Cover != logoArt {
		t.Errorf("节目项 %+v", info)
	}
	if evts := feed(t, s, src, prog, 10); len(evts) != 0 {
		t.Errorf("节目项 10 拍发了 %v", types(evts))
	}
	evts = feed(t, s, src, song(t, "185", "Lorde", "Royals", "https://i.example/royals.jpg"), 1)
	announced(t, evts, "Lorde - Royals")
}

// 第 16 条：节目交界（名称改变）→ 宣告；名称相同、副标题不同 → 宣告。
func TestProgrammeBoundary(t *testing.T) {
	_, _, s, src := newReadingSession(t)
	feed(t, s, src, programme(t, "185", "KIIS 102.7", "早间节目", logoArt), 1)
	announced(t, feed(t, s, src, programme(t, "185", "KIIS 102.7", "午间节目", logoArt), 1), "KIIS 102.7 - 午间节目")
	r := readingWith(t, programme(t, "185", "KIIS 102.7", "午间节目", logoArt), func(m map[string]any) { sub(m, "md")["artist"] = "KIIS 102.7 HD2" })
	announced(t, feed(t, s, src, r, 1), "KIIS 102.7 HD2 - 午间节目")
}

// 第 17 条（读数一级）：封面跟随界面；同一地址的代理形式与直链形式交替（还原后相同）没有事件。
func TestCoverFollowsReading(t *testing.T) {
	const progCover = "https://i.example/programme.png"
	proxied := func(u string) string {
		return "/img_proxy?b64=" + strings.TrimRight(strings.NewReplacer("+", "-", "/", "_").Replace(stdBase64(u)), "=")
	}
	coverOnly := func(evts []player.Event, cover string) {
		t.Helper()
		if len(evts) != 1 || evts[0].Type != player.EventSongInfoUpdate {
			t.Fatalf("换图发了 %v，期望只有一条 song_info_update", types(evts))
		}
		if info := *evts[0].Data.(*player.SongInfo); info.Cover != cover || info.CoverBase64 != "" {
			t.Fatalf("换图的歌曲信息 %+v，期望 cover %q", info, cover)
		}
	}
	t.Run("节目项", func(t *testing.T) {
		_, cs, s, src := newReadingSession(t)
		feed(t, s, src, programme(t, "185", "KIIS 102.7", "早间节目", logoArt), 1)
		coverOnly(feed(t, s, src, programme(t, "185", "KIIS 102.7", "早间节目", proxied(progCover)), 1), progCover)
		if len(cs.jobs) != 2 || cs.run(t, 1, "B") != progCover {
			t.Fatalf("换图后没有下载新地址")
		}
		drain(s.p)
		coverOnly(feed(t, s, src, programme(t, "185", "KIIS 102.7", "早间节目", logoArt), 1), logoArt)
		if len(cs.jobs) != 3 {
			t.Fatalf("换回台标后封面任务 %d 个", len(cs.jobs))
		}
	})
	t.Run("歌曲项", func(t *testing.T) {
		_, cs, s, src := newReadingSession(t)
		feed(t, s, src, playing(t), 1)
		fallback := readingWith(t, playing(t), func(m map[string]any) { sub(m, "md")["art"] = logoArt })
		coverOnly(feed(t, s, src, fallback, 1), logoArt)
		coverOnly(feed(t, s, src, playing(t), 1), iheartArt)
		if len(cs.jobs) != 3 {
			t.Fatalf("封面任务 %d 个，期望 3 个", len(cs.jobs))
		}
	})
	t.Run("由空变有、由有变空", func(t *testing.T) {
		_, cs, s, src := newReadingSession(t)
		icon := readingWith(t, playing(t), func(m map[string]any) { sub(m, "md")["art"] = "/icon-192.png" })
		feed(t, s, src, icon, 1)
		coverOnly(feed(t, s, src, readingWith(t, playing(t), func(m map[string]any) { sub(m, "md")["art"] = logoArt }), 1), logoArt)
		coverOnly(feed(t, s, src, icon, 1), "")
		if len(cs.jobs) != 1 {
			t.Fatalf("封面任务 %d 个，期望 1 个（只有台标）", len(cs.jobs))
		}
	})
	t.Run("反例：代理形式与直链形式交替", func(t *testing.T) {
		_, cs, s, src := newReadingSession(t)
		feed(t, s, src, playing(t), 1)
		direct := readingWith(t, playing(t), func(m map[string]any) { sub(m, "md")["art"] = iheartArt })
		for range 5 {
			if evts := append(feed(t, s, src, direct, 1), feed(t, s, src, playing(t), 1)...); len(evts) != 0 {
				t.Fatalf("同一地址换了形式发了 %v", types(evts))
			}
		}
		if len(cs.jobs) != 1 {
			t.Fatalf("同一地址重复下载，封面任务 %d 个", len(cs.jobs))
		}
	})
}

// 第 19 条：撤下后同一首再出现 → 再宣告一次。第 18 条：直接换歌 → 新歌的宣告，没有清屏。
func TestSongReappearsAndDirectSwitch(t *testing.T) {
	_, _, s, src := newReadingSession(t)
	feed(t, s, src, playing(t), 1)
	feed(t, s, src, programme(t, "185", "KIIS 102.7", "精彩节目", logoArt), 1)
	announced(t, feed(t, s, src, playing(t), 1), "Olivia Rodrigo - stupid song")
	announced(t, feed(t, s, src, song(t, "185", "Lorde", "Royals", logoArt), 1), "Lorde - Royals")
}

// 第 20 条：同一歌手、指纹相同的歌名 → 没有事件；其后补发的歌曲信息 name 仍为宣告时的。
func TestBracketSuffixKeepsAnnouncedName(t *testing.T) {
	_, _, s, src := newReadingSession(t)
	feed(t, s, src, playing(t), 1)
	edit := readingWith(t, playing(t), func(m map[string]any) { sub(m, "song")["title"] = "stupid song (Radio Edit)" })
	if evts := feed(t, s, src, edit, 3); len(evts) != 0 {
		t.Fatalf("括号段发了 %v", types(evts))
	}
	editLogo := readingWith(t, edit, func(m map[string]any) { sub(m, "md")["art"] = logoArt })
	evts := feed(t, s, src, editLogo, 1)
	if len(evts) != 1 {
		t.Fatalf("换图发了 %v", types(evts))
	}
	if info := *evts[0].Data.(*player.SongInfo); info.Name != "stupid song" || info.Title != "Olivia Rodrigo - stupid song" {
		t.Errorf("补发的歌曲信息 %+v，期望保持宣告时的歌名", info)
	}
}

// 第 21 条：在播 → idle → playback_pause + paused；→ playing → playback_resume + playing；节目项同。
// 反例：playing 与 loading 往返没有事件。
func TestPauseResumeReading(t *testing.T) {
	for _, base := range []string{"reading-playing.json", "reading-after-restart.json"} {
		t.Run(base, func(t *testing.T) {
			_, _, s, src := newReadingSession(t)
			r := fixture(t, base)
			state := func(st string) string { return readingWith(t, r, func(m map[string]any) { m["state"] = st }) }
			feed(t, s, src, state("playing"), 1)
			for range 3 {
				if evts := append(feed(t, s, src, state("loading"), 1), feed(t, s, src, state("playing"), 1)...); len(evts) != 0 {
					t.Fatalf("playing 与 loading 往返发了 %v", types(evts))
				}
			}
			evts := feed(t, s, src, state("idle"), 1)
			if got := types(evts); !reflect.DeepEqual(got, []string{player.EventPlaybackPause, player.EventStatusUpdate}) || evts[1].Data.(*player.StatusInfo).Status != "paused" {
				t.Fatalf("暂停发了 %v", got)
			}
			if evts := feed(t, s, src, state("error"), 1); len(evts) != 0 {
				t.Fatalf("idle → error 发了 %v", types(evts))
			}
			evts = feed(t, s, src, state("loading"), 1)
			if got := types(evts); !reflect.DeepEqual(got, []string{player.EventPlaybackResume, player.EventStatusUpdate}) || evts[1].Data.(*player.StatusInfo).Status != "playing" {
				t.Fatalf("恢复发了 %v", got)
			}
		})
	}
}

// 第 22 条：换台，歌名、歌手相同 → 再宣告；节目项同。反例：台 id 相同、台名不同 → 不宣告。
func TestStationSwitch(t *testing.T) {
	_, _, s, src := newReadingSession(t)
	feed(t, s, src, song(t, "185", "Olivia Rodrigo", "stupid song", iheartArt), 1)
	announced(t, feed(t, s, src, song(t, "200", "Olivia Rodrigo", "stupid song", iheartArt), 1), "Olivia Rodrigo - stupid song")
	feed(t, s, src, programme(t, "185", "KIIS", "精彩节目", logoArt), 1)
	announced(t, feed(t, s, src, programme(t, "200", "KIIS", "精彩节目", logoArt), 1), "KIIS - 精彩节目")
	renamed := readingWith(t, programme(t, "200", "KIIS", "精彩节目", logoArt), func(m map[string]any) { sub(m, "radio")["name"] = "KIIS FM" })
	if evts := feed(t, s, src, renamed, 1); len(evts) != 0 {
		t.Errorf("台名改了而台 id 不变，发了 %v", types(evts))
	}
}

func statusOf(t *testing.T, e player.Event) player.StatusInfo {
	t.Helper()
	st, ok := e.Data.(*player.StatusInfo)
	if !ok {
		t.Fatalf("%s 不是状态", e.Type)
	}
	return *st
}

// 第 23 条：已宣告 → 未选台 → 同拍 waiting_song / no_song 在前、clear_song_data 在后；其后 10 拍没有事件；
// → 选台、出节目项 → 宣告。第 31 条：detail 经 i18n.T、reason 非空。
func TestNoStationThenStation(t *testing.T) {
	i18n.SetLanguage(i18n.Chinese)
	t.Cleanup(func() { i18n.SetLanguage(i18n.Chinese) })
	_, _, s, src := newReadingSession(t)
	feed(t, s, src, playing(t), 1)
	none := noStation(t)
	evts := feed(t, s, src, none, 1)
	if got := types(evts); !reflect.DeepEqual(got, []string{player.EventStatusUpdate, player.EventClearSongData}) {
		t.Fatalf("未选台发了 %v", got)
	}
	if st := statusOf(t, evts[0]); st != (player.StatusInfo{Status: "waiting_song", Reason: player.ReasonNoSong, Detail: "COOL Radio 未选择电台"}) {
		t.Errorf("未选台的状态 %+v", st)
	}
	if evts := feed(t, s, src, none, 10); len(evts) != 0 {
		t.Errorf("未选台 10 拍发了 %v", types(evts))
	}
	announced(t, feed(t, s, src, restarted(t), 1), "KIIS 102.7 - 精彩节目")
	// 选了台而没有可显示的一项（正常不出现）：同样 waiting_song，detail 不说未选台。
	odd := readingWith(t, restarted(t), func(m map[string]any) { sub(m, "md")["title"] = "" })
	evts = feed(t, s, src, odd, 1)
	if got := types(evts); !reflect.DeepEqual(got, []string{player.EventStatusUpdate, player.EventClearSongData}) {
		t.Fatalf("没有显示项发了 %v", got)
	}
	if st := statusOf(t, evts[0]); st.Status != "waiting_song" || st.Reason != player.ReasonNoSong || st.Detail != "COOL Radio 没有显示歌曲或节目" {
		t.Errorf("没有显示项的状态 %+v", st)
	}
}

// noStation 是未选台（只开聊天室）的读数。
func noStation(t *testing.T) string {
	t.Helper()
	return readingWith(t, playing(t), func(m map[string]any) {
		m["radio"], m["song"] = nil, nil
		m["md"] = map[string]any{"title": "COOL Radio", "artist": "欢迎加入聊天室", "art": "", "noSong": nil}
	})
}

const pageLoading = `{"v":1,"origin":"https://cooltv.top","ready":"loading","err":"unreachable"}`

// 第 23 条：进入「没有显示项」时，不论本会话宣告过没有，都在 waiting_song 之后提交一次 clear_song_data（设计 2.2）：
// 服务端只在真停播状态下收到的清除上清专属出口，断开与页面未就绪时收到的只清缓存（server.go 的 isTrueStop）。每次
// 进入恰一次，停在其中不再发；选了台而没有显示项与未选台之间换来换去不算再次进入。
func TestNoItemClearsOncePerEntry(t *testing.T) {
	old := reportOnce
	reportOnce = func(string, string, map[string]string, map[string]any) {}
	t.Cleanup(func() { reportOnce = old })
	statusThenClear := []string{player.EventStatusUpdate, player.EventClearSongData}
	odd := func() string {
		return readingWith(t, restarted(t), func(m map[string]any) { sub(m, "md")["title"] = "" })
	}
	shape := func() string { return readingWith(t, playing(t), func(m map[string]any) { m["state"] = "buffering" }) }
	for name, before := range map[string][]func() string{
		"新会话首拍":       nil,
		"新会话先页面未就绪":   {func() string { return pageLoading }},
		"新会话先改版":      {shape},
		"已宣告、页面未就绪之后": {func() string { return playing(t) }, func() string { return pageLoading }},
		"已宣告、改版之后":    {func() string { return playing(t) }, shape},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, s, src := newReadingSession(t)
			for _, r := range before {
				feed(t, s, src, r(), 2)
			}
			evts := feed(t, s, src, noStation(t), 1)
			if got := types(evts); !reflect.DeepEqual(got, statusThenClear) || statusOf(t, evts[0]).Status != "waiting_song" {
				t.Fatalf("进入没有显示项发了 %v，期望 waiting_song 在前、clear_song_data 在后", got)
			}
			if evts := feed(t, s, src, noStation(t), 10); len(evts) != 0 {
				t.Errorf("停在没有显示项 10 拍发了 %v", types(evts))
			}
			if got := types(feed(t, s, src, odd(), 3)); !reflect.DeepEqual(got, []string{player.EventStatusUpdate}) {
				t.Errorf("未选台 → 选了台而没有显示项发了 %v，期望只有状态", got)
			}
		})
	}
	t.Run("新会话首拍即选了台而没有显示项", func(t *testing.T) {
		_, _, s, src := newReadingSession(t)
		if got := types(feed(t, s, src, odd(), 3)); !reflect.DeepEqual(got, statusThenClear) {
			t.Fatalf("发了 %v", got)
		}
	})
	t.Run("每次进入各一次", func(t *testing.T) {
		_, _, s, src := newReadingSession(t)
		for i, other := range []string{restarted(t), pageLoading, shape(), playing(t), pageLoading} {
			if got := types(feed(t, s, src, noStation(t), 3)); !reflect.DeepEqual(got, statusThenClear) {
				t.Fatalf("第 %d 次进入发了 %v", i+1, got)
			}
			feed(t, s, src, other, 2)
		}
	})
}

// 第 23 条：通道满而丢弃的状态或清除在之后的拍里按「先状态、后清除」补齐，清除不早于状态，补齐之后不再发。
func TestNoItemClearRetriesWhenQueueFull(t *testing.T) {
	for _, free := range []int{0, 1} {
		t.Run(map[int]string{0: "通道全满", 1: "仅余 1 槽"}[free], func(t *testing.T) {
			p, _, s, src := newReadingSession(t)
			p.EventCh = make(chan player.Event, 2)
			for range 2 - free {
				p.EventCh <- player.Event{Type: "filler"}
			}
			src.set(noStation(t), nil)
			if err := s.tick(); err != nil {
				t.Fatal(err)
			}
			got := slices.DeleteFunc(types(drain(p)), func(e string) bool { return e == "filler" })
			want := []string{player.EventStatusUpdate}[:free]
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("首拍入队 %v，期望 %v", got, want)
			}
			evts := feed(t, s, src, noStation(t), 1)
			want = []string{player.EventStatusUpdate, player.EventClearSongData}[free:]
			if got := types(evts); !reflect.DeepEqual(got, want) {
				t.Fatalf("下一拍发了 %v，期望补齐 %v", got, want)
			}
			if evts := feed(t, s, src, noStation(t), 5); len(evts) != 0 {
				t.Errorf("补齐之后又发了 %v", types(evts))
			}
		})
	}
}

// 第 27 条：已宣告 → 页面未就绪 → standby / cdp_disconnected 在前、清屏在后；不 Warn；→ 恢复 → 再宣告。
func TestPageNotReady(t *testing.T) {
	logs := captureLog(t)
	_, _, s, src := newReadingSession(t)
	i18n.SetLanguage(i18n.Chinese)
	feed(t, s, src, playing(t), 1)
	loading := `{"v":1,"origin":"https://cooltv.top","ready":"loading","err":"unreachable"}`
	evts := feed(t, s, src, loading, 5)
	if got := types(evts); !reflect.DeepEqual(got, []string{player.EventStatusUpdate, player.EventClearSongData}) {
		t.Fatalf("页面未就绪发了 %v", got)
	}
	if st := statusOf(t, evts[0]); st != (player.StatusInfo{Status: "standby", Reason: player.ReasonCDPDisconnected, Detail: "COOL Radio 页面未就绪"}) {
		t.Errorf("页面未就绪的状态 %+v", st)
	}
	announced(t, feed(t, s, src, playing(t), 1), "Olivia Rodrigo - stupid song")
	if n := logs.count("[!]"); n != 0 {
		t.Errorf("页面未就绪打了 %d 条 Warn", n)
	}
	// 没宣告过就未就绪：只报状态、不清屏。
	_, _, s2, src2 := newReadingSession(t)
	if got := types(feed(t, s2, src2, loading, 1)); !reflect.DeepEqual(got, []string{player.EventStatusUpdate}) {
		t.Errorf("没宣告过的未就绪发了 %v", got)
	}
}

// 第 28 条：已宣告 → 改版 → standby / version_unsupported、清屏；Warn 与上报本次服务运行恰一次（连续 50 拍改版、
// 中间恢复一次再改版，仍恰一次）；→ 恢复 → 再宣告。
func TestShapeChangedWarnsOnce(t *testing.T) {
	logs := captureLog(t)
	reports := 0
	old := reportOnce
	reportOnce = func(key, _ string, tags map[string]string, extra map[string]any) {
		reports++
		if key != "coolradio.page_shape" || tags["coolradio.reason"] == "" || extra["ver"] != "0.5.3" || len(extra) != 1 {
			t.Errorf("上报 %s %v %v", key, tags, extra)
		}
	}
	t.Cleanup(func() { reportOnce = old })
	p, _, s, src := newReadingSession(t)
	feed(t, s, src, playing(t), 1)
	bad := readingWith(t, playing(t), func(m map[string]any) { m["state"] = "buffering" })
	evts := feed(t, s, src, bad, 50)
	if got := types(evts); !reflect.DeepEqual(got, []string{player.EventStatusUpdate, player.EventClearSongData}) {
		t.Fatalf("改版发了 %v", got)
	}
	if st := statusOf(t, evts[0]); st.Status != "standby" || st.Reason != player.ReasonVersionUnsupported || st.Detail != "The COOL Radio website has been updated; playback information cannot be read for now" {
		t.Errorf("改版的状态 %+v", st) // captureLog 设为英文：detail 是英文原文
	}
	announced(t, feed(t, s, src, playing(t), 1), "Olivia Rodrigo - stupid song")
	feed(t, s, src, bad, 50)
	// 同一服务运行里的下一个会话（重连之后）也不再 Warn。
	s2 := newSession(p, context.Background())
	s2.src = src
	feed(t, s2, src, bad, 3)
	if n := logs.count("[!]"); n != 1 || reports != 1 {
		t.Errorf("Warn %d 条、上报 %d 次，期望各一次：\n%s", n, reports, logs)
	}
	for _, line := range strings.Split(logs.String(), "\n") {
		if strings.Contains(line, "[!]") && (strings.Contains(line, "stupid") || strings.Contains(line, "Olivia") || strings.Contains(line, "buffering")) {
			t.Errorf("Warn 带了页面内容：%s", line)
		}
	}
}

// 第 29 条：求值返回错误（不是 ErrEvalFailed）→ 会话结束；进程仍在 → standby / cdp_disconnected，已退出 →
// waiting_process / process_exited；随后清屏；之后封面桩返回 → 丢弃。
func TestSessionEndStatusThenClear(t *testing.T) {
	for _, running := range []bool{true, false} {
		t.Run(map[bool]string{true: "进程仍在", false: "进程已退出"}[running], func(t *testing.T) {
			p, cs := newTestPlayer(t)
			src := &fakeSource{t: t, next: playing(t)}
			ready := make(chan struct{}, 1)
			ready <- struct{}{}
			oldEnsure, oldConnect, oldRunning, oldWait := ensureDebugMode, connectPage, hostRunning, retryWait
			ensureDebugMode = func(ctx context.Context) (watchdog.Ready, error) {
				select {
				case <-ready:
					return watchdog.Ready{}, nil
				case <-ctx.Done():
					return watchdog.Ready{}, ctx.Err()
				}
			}
			connectPage = func(context.Context) (pageSource, error) { return src, nil }
			hostRunning = func() bool { return running }
			retryWait = time.Millisecond
			t.Cleanup(func() {
				ensureDebugMode, connectPage, hostRunning, retryWait = oldEnsure, oldConnect, oldRunning, oldWait
			})
			done := make(chan struct{})
			go func() { p.Start(); close(done) }()
			var evts []player.Event
			deadline := time.After(5 * time.Second)
			for len(evts) < 4 {
				select {
				case e := <-p.EventCh:
					evts = append(evts, e)
				case <-deadline:
					t.Fatalf("5 s 内没有宣告：%v", types(evts))
				}
			}
			src.set(playing(t), errors.New("websocket: close 1006")) // 下一拍连接断开
			for evts[len(evts)-1].Type != player.EventClearSongData {
				select {
				case e := <-p.EventCh:
					evts = append(evts, e)
				case <-deadline:
					t.Fatalf("5 s 内会话没有结束：%v", types(evts))
				}
			}
			p.Stop()
			<-done
			tail := evts[len(evts)-2:]
			want := player.StatusInfo{Status: "standby", Reason: player.ReasonCDPDisconnected, Detail: details().Disconnected}
			if !running {
				want = player.StatusInfo{Status: "waiting_process", Reason: player.ReasonProcessExited, Detail: details().Exited}
			}
			if tail[0].Type != player.EventStatusUpdate || statusOf(t, tail[0]) != want {
				t.Fatalf("会话结束发了 %v（%+v），期望先 %+v 后清屏", types(tail), tail[0].Data, want)
			}
			if !src.isClosed() {
				t.Error("会话结束后没有关闭连接")
			}
			cs.run(t, 0, "B64")
			if evts := drain(p); len(evts) != 0 {
				t.Errorf("会话结束后封面补发了 %v", types(evts))
			}
		})
	}
}
