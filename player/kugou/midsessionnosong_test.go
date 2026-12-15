package kugou

// 本文件只测会话中途酷狗清空（读到明确无歌 {"status":"0"}）时的状态、清空与会话复位（#258，设计
// doc/design/kugou-no-song-258-design.md 第 2、3、5 节）：当拍报 waiting_song/no_song、随后恰好一条
// clear_song_data，同一首再出现按新歌宣告；无法判定的读数（nil、null、{}、status 缺失或未知）会话中途照旧不发
// 事件。用例注释里的「第 N 条」即设计第 5 节的编号。
//
// 夹具同 sessionstatus_test.go：scriptedSource 按脚本返回读数（读完即返回错误、会话随之结束），会话在
// testing/synctest 的泡里跑；要假读取者的用例用 fakelocal_test.go 的 fakeLocal。封面 API 兜底换成返回固定回复
// 的桩，泡内不联网。
//
// 变异自证（经 go test -overlay 换入改过的 kugou.go，工作区不动；跑的是本包全部用例，括号里即全部变红的用例，
// 用例名略去 TestMidSessionNoSong 前缀，实测）：
//   - 删去外层的会话中途清空分支：第 1～9 条（ClearsOnce、HeldOnce、SameSongReannounced、SameSongTransient、
//     WhilePaused、ClearRetriesWhenQueueFull 两子例、CoverCancelled 两子例、DuringOnlineFetch、OnReread 三子例）；
//   - 清空时不复位 lastHash：同上 9 个用例（状态与清空都以 lastHash 为空为条件，一并不发）；
//   - 清空时不把 noSongClear 置回 true：同上 9 个用例；
//   - 把 nil 当没有歌（classifyPlayInfo 对 nil 给明确无歌）：第 10、11、12、14 条（NilKeepsSong、
//     UndecidableKeepsSong/没有回复（nil）、TestClassifyPlayInfo/无法判定：没有回复（nil）、AwaitUndecidable/回复=），
//     另有 sessionstatus_test.go 的 TestNoSongMidSessionStaysSilent 两子例；
//   - 分类只看 hash 不看 status（hash 为空即明确无歌）：第 11、12、14 条（UndecidableKeepsSong 除 nil 外的 12 个子例、
//     TestClassifyPlayInfo 的无法判定除 nil 外的 12 例、AwaitUndecidable 的 {} 与 {"status":"1"} 两子例），另有
//     TestNoSongMidSessionStaysSilent/在播中途无歌；
//   - 清空时不调 coverCancel：第 7 条（CoverCancelled 两子例）；
//   - 等待取词期间忽略明确无歌（awaitOnlineOrLocal 只认换了 hash 的有歌读数）：第 8 条（DuringOnlineFetch）；
//   - 取词后的重读忽略明确无歌：第 9 条（OnReread 三子例）。

import (
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"Metabox-Nexus-PlayerCap/player"
	"Metabox-Nexus-PlayerCap/player/kugou/cdp"
	klyric "Metabox-Nexus-PlayerCap/player/kugou/lyric"
)

// noSong 是酷狗清空之后的回复 {"status":"0"}（设计第 1 节的实测）。
func noSong() *cdp.PlayInfo { return &cdp.PlayInfo{Status: "0"} }

// kugouFetchDone 是取词桩返回之前塞进事件通道的标记，用来看清空与取词完成的先后。
const kugouFetchDone = "fetch_done"

// clearOpts 是 runClear 的选项。
type clearOpts struct {
	pollMs  int
	fetch   func(p *KuGouPlayer, hash string) ([]klyric.Line, error) // nil 即取不到歌词；在泡内调用
	local   map[string][]reply                                       // 非 nil 即带假读取者（空表即读取者不回结果）
	apiBody string                                                   // 封面 API 兜底的回复，空为 {}
	cover   func(url string) string                                  // 非 nil 即替换封面下载；在泡内调用
	src     playInfoSource                                           // 非 nil 即以它作读数源、不用 reads（取词桩中途换读数，#287）
	queue   func(hash string) int64                                  // 假读取者的队列行时长（#291），须与 local 同用；nil 即没有
}

// runClear 以 reads 跑一次会话，返回其间发出的全部事件（含已取消的封面 goroutine 退出之前发出的）。
func runClear(t *testing.T, o clearOpts, reads ...*cdp.PlayInfo) []player.Event {
	t.Helper()
	origLyrics, origAPI, origCover := fetchLyrics, kugouAPIClient, fetchCoverBase64
	defer func() { fetchLyrics, kugouAPIClient, fetchCoverBase64 = origLyrics, origAPI, origCover }()
	body := o.apiBody
	if body == "" {
		body = "{}"
	}
	kugouAPIClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}, Request: r}, nil
	})}
	if o.cover != nil {
		fetchCoverBase64 = func(_, u string, _ time.Duration) string { return o.cover(u) }
	}
	var evts []player.Event
	synctest.Test(t, func(*testing.T) {
		p := New(0, o.pollMs)
		fetchLyrics = func(hash string, _ int, _, _ string) ([]klyric.Line, error) {
			if o.fetch == nil {
				return nil, nil
			}
			return o.fetch(p, hash)
		}
		var start localLyricsStarter
		if o.local != nil {
			f := newFakeLocal(o.local)
			f.queueDur = o.queue
			start = f.starter()
		}
		var src playInfoSource = &scriptedSource{reads: reads}
		if o.src != nil {
			src = o.src
		}
		p.runSession(src, start)
		// 取词桩不看 ctx：会话早于它结束时（变异下即如此）在泡内等它跑完，否则泡的主 goroutine 退出时仍有睡眠中的
		// goroutine，synctest 让整个测试进程 panic，其余用例的结果随之丢失。
		time.Sleep(time.Minute)
		synctest.Wait()
		evts = drainAll(p)
	})
	return evts
}

// clearSummary 按先后把事件记成字符串：status_update 记为「状态|detail|reason」（同 drainStatus），all_lyrics 记为
// 「all_lyrics:标题@位置」，song_info_update 记为「song_info_update:标题」、带封面的另加「+cover」，lyric_update 记为
// 「lyric_update#行号」，其余记事件名。
func clearSummary(evts []player.Event) []string {
	var out []string
	for _, e := range evts {
		switch d := e.Data.(type) {
		case *player.StatusInfo:
			out = append(out, d.Status+"|"+d.Detail+"|"+d.Reason)
		case *player.AllLyricsData:
			out = append(out, fmt.Sprintf("%s:%s@%.2f", e.Type, d.Title, d.Position))
		case *player.SongInfo:
			s := e.Type + ":" + d.Title
			if d.Cover != "" {
				s += "+cover"
			}
			out = append(out, s)
		case *player.LyricUpdate:
			out = append(out, e.Type+"#"+strconv.Itoa(d.Index))
		default:
			out = append(out, e.Type)
		}
	}
	return out
}

// pick 只留状态（含「|」的条目）、clear_song_data 与以 prefixes 之一开头的条目。
func pick(sum []string, prefixes ...string) []string {
	var out []string
	for _, s := range sum {
		if strings.Contains(s, "|") || s == player.EventClearSongData || slices.ContainsFunc(prefixes, func(p string) bool { return strings.HasPrefix(s, p) }) {
			out = append(out, s)
		}
	}
	return out
}

// statusAndClear 只留状态、清空与暂停恢复。
func statusAndClear(sum []string) []string {
	return pick(sum, player.EventPlaybackResume, player.EventPlaybackPause)
}

// afterClear 返回第一条 clear_song_data 之后的条目；没有清空时返回 nil。
func afterClear(sum []string) []string {
	if i := slices.Index(sum, player.EventClearSongData); i >= 0 {
		return sum[i+1:]
	}
	return nil
}

func checkSeq(t *testing.T, what string, got, want []string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("%s\n got  %q\n want %q", what, got, want)
	}
}

// twoLines 是两行歌词：第 0 行在 0 s，第 1 行在 sec 秒。每次调用返回新切片（会话就地套 offset）。
func twoLines(sec float32) []klyric.Line {
	return []klyric.Line{{Index: 0, Time: 0, Text: "一"}, {Index: 1, Time: sec, Text: "二"}}
}

// 第 1 条：A 播放中读到明确无歌，当拍报 waiting_song/no_song，随后恰好一条 clear_song_data；其后不再有 A 的
// lyric_update、位置采样或歌曲信息（清空之后再走 6 拍，第 1 行在 3 s、位置采样间隔 5 s，不清空即会发出）。
func TestMidSessionNoSongClearsOnce(t *testing.T) {
	sum := clearSummary(runClear(t, clearOpts{pollMs: 1000, fetch: func(*KuGouPlayer, string) ([]klyric.Line, error) { return twoLines(3), nil }},
		read("A", "playing", 0, 200), read("A", "playing", 0, 200),
		read("A", "playing", 1, 200),
		noSong(), noSong(), noSong(), noSong(), noSong(), noSong(), noSong(),
	))
	checkSeq(t, "状态与清空", statusAndClear(sum), []string{playingOf("A"), waitingSong, player.EventClearSongData})
	checkSeq(t, "清空之后的事件", afterClear(sum), nil)
}

// 第 2 条：明确无歌持续多拍，状态与清空各只发一次。
func TestMidSessionNoSongHeldOnce(t *testing.T) {
	sum := clearSummary(runClear(t, clearOpts{},
		song("A", "playing"), song("A", "playing"),
		noSong(), noSong(), noSong(), noSong(),
	))
	checkSeq(t, "状态与清空", statusAndClear(sum), []string{playingOf("A"), waitingSong, player.EventClearSongData})
}

// 第 3 条：清空之后同一首（同一 hash）再出现、在播：按新歌宣告（状态、歌词、歌曲信息），位置从读数起，不发回跳。
func TestMidSessionNoSongSameSongReannounced(t *testing.T) {
	sum := clearSummary(runClear(t, clearOpts{pollMs: 1000},
		read("A", "playing", 100, 200), read("A", "playing", 100, 200),
		noSong(),
		read("A", "playing", 42, 200), read("A", "playing", 42, 200),
		read("A", "playing", 43, 200),
	))
	got := pick(sum, player.EventAllLyrics, player.EventSongInfoUpdate, player.EventPlaybackResume)
	checkSeq(t, "宣告、状态与清空", got, []string{
		playingOf("A"), "all_lyrics:" + sessionTitle("A") + "@100.00", "song_info_update:" + sessionTitle("A"),
		waitingSong, player.EventClearSongData,
		playingOf("A"), "all_lyrics:" + sessionTitle("A") + "@42.00", "song_info_update:" + sessionTitle("A"),
	})
}

// 第 4 条：清空之后同一首再出现、播放态为过渡值（stopped）：按会话第一首报 paused，开始播放后照常发
// playback_resume 与 playing。
func TestMidSessionNoSongSameSongTransient(t *testing.T) {
	sum := clearSummary(runClear(t, clearOpts{},
		song("A", "playing"), song("A", "playing"),
		noSong(),
		song("A", "stopped"), song("A", "stopped"),
		song("A", "playing"),
	))
	checkSeq(t, "状态与清空", statusAndClear(sum), []string{
		playingOf("A"), waitingSong, player.EventClearSongData,
		pausedOf("A"), player.EventPlaybackResume, playingOf("A"),
	})
}

// 第 5 条：A 暂停中读到明确无歌，同样清空。
func TestMidSessionNoSongWhilePaused(t *testing.T) {
	sum := clearSummary(runClear(t, clearOpts{},
		song("A", "paused"), song("A", "paused"),
		noSong(), noSong(),
	))
	checkSeq(t, "状态与清空", statusAndClear(sum), []string{pausedOf("A"), waitingSong, player.EventClearSongData})
}

// 第 6 条：清空那一拍事件通道满。余 1 槽：waiting_song 入队、clear_song_data 丢弃，下一个无歌拍补发清空、状态不重复；
// 全满：两条都丢弃，下一拍按序补发。夹具同 nosongclear_test.go 的 chokeSource。
func TestMidSessionNoSongClearRetriesWhenQueueFull(t *testing.T) {
	orig := fetchLyrics
	fetchLyrics = func(string, int, string, string) ([]klyric.Line, error) { return nil, nil }
	defer func() { fetchLyrics = orig }()

	for _, tc := range []struct {
		name string
		free int
	}{
		{"通道仅余1槽", 1},
		{"通道全满0槽", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := New(0, 0)
			var collected []player.Event
			src := &chokeSource{
				reads: []*cdp.PlayInfo{song("A", "playing"), song("A", "playing"), noSong(), noSong(), noSong()},
				before: func(step int) {
					collected = append(collected, drainAllNoFiller(p)...)
					if step == 2 { // 第一次读到明确无歌之前塞满
						for len(p.EventCh) < cap(p.EventCh)-tc.free {
							p.EventCh <- player.Event{Type: kugouFiller}
						}
					}
				},
			}
			synctest.Test(t, func(*testing.T) { p.runSession(src, nil) })
			collected = append(collected, drainAllNoFiller(p)...)
			checkSeq(t, "补发序列", summarizeNoSongEvents(collected),
				[]string{"playing|", "waiting_song|" + player.ReasonNoSong, player.EventClearSongData})
		})
	}
}

// 第 7 条：上一首的封面仍在下载、或仍在等地址时被清空，清空之后不发出它的歌曲信息。下载中：下载桩 1.5 s 才返回，
// 清空在 1 s；等地址：读数不带封面地址，API 兜底（0.8 s）会给出地址，清空在 0.3 s。取消检查之后、入队之前的窄窗口
// 是设计第 3 节所述残余，不测。
func TestMidSessionNoSongCoverCancelled(t *testing.T) {
	t.Run("下载中", func(t *testing.T) {
		a := read("A", "playing", 0, 200)
		a.Cover = "https://imge.kugou.com/stdmusic/120/a.jpg"
		sum := clearSummary(runClear(t, clearOpts{pollMs: 1000, cover: func(string) string {
			time.Sleep(1500 * time.Millisecond)
			return "data:image/jpeg;base64,AAAA"
		}}, a, a, noSong(), noSong(), noSong()))
		checkSeq(t, "状态与清空", statusAndClear(sum), []string{playingOf("A"), waitingSong, player.EventClearSongData})
		checkSeq(t, "清空之后的事件", afterClear(sum), nil)
	})
	t.Run("等地址", func(t *testing.T) {
		reads := []*cdp.PlayInfo{read("A", "playing", 0, 200), read("A", "playing", 0, 200), read("A", "playing", 0.1, 200), read("A", "playing", 0.2, 200)}
		for range 10 { // 0.3 s 起，到 API 兜底（0.8 s）之后
			reads = append(reads, noSong())
		}
		sum := clearSummary(runClear(t, clearOpts{
			pollMs:  100,
			apiBody: `{"imgUrl":"https://singerimg.kugou.com/{size}/a.jpg"}`,
			cover:   func(string) string { return "data:image/jpeg;base64,AAAA" },
		}, reads...))
		checkSeq(t, "状态与清空", statusAndClear(sum), []string{playingOf("A"), waitingSong, player.EventClearSongData})
		checkSeq(t, "清空之后的事件", afterClear(sum), nil)
	})
}

// 第 8 条：换歌后在线取词阻塞期间（有读取者、本地未命中），等待期的轮询读到明确无歌：不等取词完成即发状态与清空；
// 取词随后完成（3.3 s，打标记）也不发布这首歌的歌词。
func TestMidSessionNoSongDuringOnlineFetch(t *testing.T) {
	sum := clearSummary(runClear(t, clearOpts{
		pollMs: 1000,
		local:  map[string][]reply{},
		fetch: func(p *KuGouPlayer, _ string) ([]klyric.Line, error) {
			time.Sleep(3 * time.Second)
			p.EventCh <- player.Event{Type: kugouFetchDone}
			return twoLines(5), nil
		},
	}, song("A", "playing"), noSong(), noSong(), noSong(), noSong()))
	checkSeq(t, "状态、清空、取词完成与歌词", pick(sum, kugouFetchDone, player.EventAllLyrics, player.EventLyricUpdate),
		[]string{playingOf("A"), waitingSong, player.EventClearSongData, kugouFetchDone})
}

// 第 9 条：取词之后的重读恰好读到明确无歌：不发布这首歌的歌词，当拍清空。重读的三条路径：没有读取者时同步重读；
// 有读取者、本地未命中时经 cdpProbe 重读；本地命中时在 localFoundRereadBudget 之内重读。只看状态、清空与歌词事件：
// 本地未命中时等读取者的 300 ms 里封面 goroutine 会先发出不带封面的歌曲信息。
func TestMidSessionNoSongOnReread(t *testing.T) {
	cases := []struct {
		name  string
		local map[string][]reply
	}{
		{"没有读取者", nil},
		{"本地未命中", map[string][]reply{}},
		{"本地命中", map[string][]reply{"A": {{0, found("A", lyricSet("本地"))}}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sum := clearSummary(runClear(t, clearOpts{local: c.local, fetch: func(*KuGouPlayer, string) ([]klyric.Line, error) { return twoLines(5), nil }},
				song("A", "playing"), noSong(), noSong()))
			checkSeq(t, "状态、清空与歌词", pick(sum, player.EventAllLyrics, player.EventLyricUpdate),
				[]string{playingOf("A"), waitingSong, player.EventClearSongData})
		})
	}
}

// 第 10 条（反例）：A 播放中读不到（nil）若干拍再读到 A：不发任何事件，A 的时钟与歌词照常（3 s 时按推算位置换到
// 第 1 行、不判跳转，不重新宣告）。
func TestMidSessionNoSongNilKeepsSong(t *testing.T) {
	sum := clearSummary(runClear(t, clearOpts{pollMs: 1000, fetch: func(*KuGouPlayer, string) ([]klyric.Line, error) { return twoLines(2.5), nil }},
		read("A", "playing", 0, 200), read("A", "playing", 0, 200),
		nil, nil,
		read("A", "playing", 3, 200),
	))
	checkSeq(t, "全部事件", sum, []string{
		playingOf("A"), "all_lyrics:" + sessionTitle("A") + "@0.00", "lyric_update#0", player.EventPositionSample,
		"song_info_update:" + sessionTitle("A"), "lyric_update#1",
	})
}

// 第 11 条（反例）：A 播放中读到无法判定的回复（各例见 undecidableReplies）若干拍再读到 A：不发任何事件。
func TestMidSessionNoSongUndecidableKeepsSong(t *testing.T) {
	for _, u := range undecidableReplies {
		t.Run(u.name, func(t *testing.T) {
			x := playInfoOf(u.raw)
			sum := clearSummary(runClear(t, clearOpts{},
				song("A", "playing"), song("A", "playing"), x, x, x, song("A", "playing")))
			checkSeq(t, "状态与清空", statusAndClear(sum), []string{playingOf("A")})
		})
	}
}

// 第 13 条（反例）：A 换到 B，B 的换歌拍与重读带过渡态 stopped、进度是 A 的：不发 waiting_song、不清空（现行为）。
func TestMidSessionNoSongTransitionNotCleared(t *testing.T) {
	sum := clearSummary(runClear(t, clearOpts{},
		read("A", "playing", 40, 200), read("A", "playing", 40, 200),
		read("B", "stopped", 40, 300), read("B", "stopped", 40, 300),
		read("B", "playing", 0.2, 300),
	))
	checkSeq(t, "状态与清空", statusAndClear(sum), []string{playingOf("A"), player.EventPlaybackResume, playingOf("B")})
}

// 第 14 条（反例）：换歌后等待在线取词期间（有读取者、本地未命中），轮询读到 nil 或无法判定的回复：照旧等待，不清空；
// 取词完成后照常发布歌词。
func TestMidSessionNoSongAwaitUndecidable(t *testing.T) {
	for _, raw := range []string{"", `{}`, `{"status":"1"}`} {
		t.Run("回复="+raw, func(t *testing.T) {
			x := playInfoOf(raw)
			sum := clearSummary(runClear(t, clearOpts{
				pollMs: 1000,
				local:  map[string][]reply{},
				fetch: func(*KuGouPlayer, string) ([]klyric.Line, error) {
					time.Sleep(2500 * time.Millisecond)
					return twoLines(5), nil
				},
			}, song("A", "playing"), x, x, song("A", "playing"), song("A", "playing")))
			checkSeq(t, "状态、清空与歌词", pick(sum, player.EventAllLyrics),
				[]string{playingOf("A"), "all_lyrics:" + sessionTitle("A") + "@0.00"})
		})
	}
}

// 第 15 条（反例）：连上即明确无歌（与 nil、{} 交替）：waiting_song 一次、清空一次（现行为，nosongclear_test.go 守
// nil 与 {} 两种读数，这里补明确无歌）。
func TestNoSongAtConnectExplicit(t *testing.T) {
	sum := clearSummary(runClear(t, clearOpts{}, noSong(), nil, noSong(), &cdp.PlayInfo{}))
	checkSeq(t, "全部事件", sum, []string{waitingSong, player.EventClearSongData})
}

// 第 16 条（反例）：A 播放中同一 hash 读到 stopped、不在结尾（推算位置为 0，#207 的情形）：不清空，也不告警；按 #231
// 设计 11.9 当作换歌过渡，再读到播放时不重发 playback_resume 与 playing（#207 的其余用例见 samehashstopped_test.go；
// 在结尾读到的按播完清空，见 stopzero_test.go，#287）。
func TestMidSessionSameHashStoppedNotCleared(t *testing.T) {
	got, logs := runStopped(t, 0, false,
		song("A", "playing"), song("A", "playing"),
		song("A", "stopped"), song("A", "stopped"),
		song("A", "playing"),
	)
	checkSeq(t, "状态与清空", got, []string{playingOf("A")})
	checkWarns(t, logs, "stopped", 0)
}
