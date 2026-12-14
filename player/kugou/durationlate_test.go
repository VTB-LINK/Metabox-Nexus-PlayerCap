package kugou

// 本文件只测本首总时长的定档、宣告前取档位最高与宣告后只升档补发（#288，设计 doc/design/kugou-duration-late-288-design.md
// 4.1～4.4、第 5 节）：读数的时长分未知、整秒、精确三档；换歌一轮里取档位最高的（换歌拍为过渡态时它只作兜底），宣告带这一轮的
// 结果；宣告之后本首的播放或暂停读数档位更高即补上，照最近一次发出的形状经 TryEmit 补发 all_lyrics（无歌词结论紧跟同一提示原文
// 的 index:-1），暂停中随后补发同位置的 playback_pause；当前行入队之后才记行号。用例注释里的「第 N 条」即设计第 7 节的编号。
//
// 夹具同 midsessionnosong_test.go 的 runClear 与 stopzero_test.go、stopzeroswitch_test.go 的读数写法：read() 的时长按秒给、
// 写成毫秒；取词桩返回 threeLines（第 0、1、2 行在 0、4.22、275.63 s）。序列按会话读取的次数写：换歌那一轮读两次（换歌拍与取词
// 后的重读）。事件通道满与读取者在指定读取之前送来结果的用例经 runChoke（nosongclear_test.go 的 chokeSource，轮询间隔为 0，各拍
// 之间泡内时间不走）。
//
// 变异自证（经 go test -overlay 换入改过的 kugou.go，工作区不动；跑的是本包全部用例，所列即全部变红的用例，实测。数字为设计第 7 节
// 的编号，括号里是子例数；「补」是设计之外补的 TestDurLateResendHintAfterSwap）：
//   - 宣告前不取被采纳的重读：1、2、3 甲乙、32、33。设计预期 32、33 不红：下一拍补上的是 338.000，清空照常，红在本文件另断言的
//     all_lyrics 恰一条；
//   - 宣告前不取等待期读数（update 不调 offerDur）：5（2）、6、36（2）。设计未列 6：等待期的 277.968 取不到，宣告重读的 277.000；
//   - 等待期时钟遇时长无效的读数把时长清回 0：5 甲（乙的无效读数由重读读到，不经等待期时钟）；
//   - 宣告前取本轮最后一个有效读数（备选己）：6；
//   - 未确认的换歌拍时长也只按档位取代：3 乙；
//   - 宣告前过渡态读数也参与取代：7；
//   - 宣告前无效时长也取：5（2）、8；
//   - 交回本首的停止归零读数时只落锚、不写时长：36（2）；
//   - 去掉 4.3 第 1 条：3 丙、7、9～18（13 为 4、14 为 2）、补、20、24、27 的补读三例、29、30 甲、31、34；
//   - 宣告之后只补 0（备选乙）：3 丙、10、11；
//   - 宣告之后同档改值也取：3 丁、20、23（2）；
//   - 宣告之后降档也取：11、20、21、32、33；
//   - 不分整秒与精确：2、3 丙、10、11、27 的 parseDuration 表；
//   - 整秒判定写反：2、3 丙、6、10、11、20、21、27 的 parseDuration 表、32、33；
//   - 4.3 第 1 条不限播放或暂停读数：24；
//   - 4.3 第 1 条放在跳转检测之后：16、17、31。设计未列 16、17：拖动的 playback_resume 与暂停冻结的 playback_pause 按旧时长 0 算
//     progress；
//   - 补发经 Emit、不看入队结果：13 的余 0 槽两例、14 的余 1 槽。设计预期 13 的余 1 槽两例：有歌词时补发只有一条 all_lyrics，余 1 槽
//     时它入队，看不看结果一样；余 0 槽时它被丢而待发照清，此后不再补发；
//   - 补发后不复位 lastLineIdx：7、9、10、11、12、13（4）、17；
//   - matchCurrentLine 改回先记行号、再经 Emit 发：13 的余 1 槽两例；只改回先记行号、仍经 TryEmit（设计之外补）同；
//   - 暂停中不补 playback_pause：12、13 的暂停两例、17；
//   - 在走时也补 playback_pause：7、9、10、11、13 的在播两例、14（2）、15、16、34，另有 stopzero_test.go 的
//     TestStopZeroFinishedSameHash 的 277.000 子例、TestStopZeroReplaySameSong、TestStopZeroStartTransientAfterNoSong；
//   - 无歌词补发不带原提示：14（2）、补；
//   - 现有路径发出 all_lyrics 不清待发：18；
//   - 换歌不清待发：26；
//   - 清空不清待发：不红，是等价变异：清空之后到下一次换歌之间的各拍都在无歌分支里结束、走不到补发，此后读到歌必经换歌分支，
//     那里同样复位（设计预期 28）；
//   - 时长判定写成拒绝式：27 的 NaN、Inf、1e40 三例；换歌拍沿用现行解析：27 的 NaN、Inf、1e40、-5000 四例；
//   - 补发标题取本拍文件名：29。
// 设计之外补的三条：重读之后不把这一轮的时长写入会话（宣告带换歌拍的）：1、2、3 甲乙、4（2）、5（2）、6、32、33；升档只改时长、
// 不记待发：3 丙、7、9～17、补、20、24、27 的补读三例、29、34；播放中的出口不记提示原文：补。

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"Metabox-Nexus-PlayerCap/player"
	"Metabox-Nexus-PlayerCap/player/kugou/assoc"
	"Metabox-Nexus-PlayerCap/player/kugou/cdp"
	klyric "Metabox-Nexus-PlayerCap/player/kugou/lyric"
)

// threeLines 是取词桩默认返回的三行歌词（设计 7.1）。每次调用返回新切片（会话就地套 offset）。
func threeLines() []klyric.Line {
	return []klyric.Line{{Index: 0, Time: 0, Text: "一"}, {Index: 1, Time: 4.22, Text: "二"}, {Index: 2, Time: 275.63, Text: "三"}}
}

// durOpts 是没有读取者的会话用例的夹具选项：轮询 100 ms，取词桩返回 threeLines。
func durOpts() clearOpts {
	return clearOpts{pollMs: 100, fetch: func(*KuGouPlayer, string) ([]klyric.Line, error) { return threeLines(), nil }}
}

// fromC 给读数带上 origin_hash C（OriginHash 的类型不导出，只能以常量赋值）。
func fromC(r *cdp.PlayInfo) *cdp.PlayInfo {
	r.OriginHash = "C"
	return r
}

// withDur 把读数的时长字段换成原样的串 raw（第 27 条）。
func withDur(r *cdp.PlayInfo, raw string) *cdp.PlayInfo {
	r.Duration = raw
	return r
}

// durSummary 按先后把事件记成字符串：all_lyrics 记标题、duration、position、progress 与 count，lyric_update 记行号、原文与
// progress，playback_pause / playback_resume 记位置与 progress，status_update 同 clearSummary；歌曲信息与位置采样不记，其余记
// 事件名。
func durSummary(evts []player.Event) []string {
	var out []string
	for _, e := range evts {
		switch d := e.Data.(type) {
		case *player.AllLyricsData:
			out = append(out, fmt.Sprintf("all_lyrics:%s|%.3f@%.2f|%.4f|%d", d.Title, d.Duration, d.Position, d.Progress, d.Count))
		case *player.LyricUpdate:
			out = append(out, fmt.Sprintf("lyric_update#%d:%s|%.4f", d.Index, d.Text, d.Progress))
		case *player.PlaybackTimeInfo:
			if e.Type != player.EventPositionSample {
				out = append(out, fmt.Sprintf("%s@%.2f|%.4f", e.Type, d.Position, d.Progress))
			}
		case *player.StatusInfo:
			out = append(out, d.Status+"|"+d.Detail+"|"+d.Reason)
		case *player.SongInfo:
		default:
			out = append(out, e.Type)
		}
	}
	return out
}

// lyricsOf 是 hash 这首的 all_lyrics 摘要：时长 dur 秒、位置 pos 秒、n 行。
func lyricsOf(hash string, dur, pos float64, n int) string {
	d, p := float32(dur), float32(pos)
	return fmt.Sprintf("all_lyrics:%s|%.3f@%.2f|%.4f|%d", sessionTitle(hash), d, p, player.ClampProgress(p, d), n)
}

// lineOf 是第 i 行（原文 text）在位置 pos、时长 dur 时的 lyric_update 摘要。
func lineOf(i int, text string, pos, dur float64) string {
	return fmt.Sprintf("lyric_update#%d:%s|%.4f", i, text, player.ClampProgress(float32(pos), float32(dur)))
}

// timeOf 是 playback_pause / playback_resume 在位置 pos、时长 dur 时的摘要。
func timeOf(evt string, pos, dur float64) string {
	return fmt.Sprintf("%s@%.2f|%.4f", evt, float32(pos), player.ClampProgress(float32(pos), float32(dur)))
}

// only 只留以 prefixes 之一开头的条目。
func only(sum []string, prefixes ...string) []string {
	var out []string
	for _, s := range sum {
		for _, p := range prefixes {
			if strings.HasPrefix(s, p) {
				out = append(out, s)
				break
			}
		}
	}
	return out
}

// lyricsAndTimes 只留 all_lyrics、lyric_update、playback_pause 与 playback_resume。
func lyricsAndTimes(sum []string) []string {
	return only(sum, player.EventAllLyrics, player.EventLyricUpdate, player.EventPlaybackPause, player.EventPlaybackResume)
}

// lyricDurs 按先后返回各条 all_lyrics 的「标题|时长|行数」。
func lyricDurs(evts []player.Event) []string {
	var out []string
	for _, e := range evts {
		if d, ok := e.Data.(*player.AllLyricsData); ok {
			out = append(out, fmt.Sprintf("%s|%.3f|%d", d.Title, d.Duration, d.Count))
		}
	}
	return out
}

// durOf 是 lyricDurs 的一条：hash 这首、时长 dur 秒、n 行。
func durOf(hash string, dur float64, n int) string {
	return fmt.Sprintf("%s|%.3f|%d", sessionTitle(hash), float32(dur), n)
}

// chokeOpts 是 runChoke 的选项。
type chokeOpts struct {
	lines  func() []klyric.Line // 取词桩返回的歌词，nil 即 threeLines
	full   int                  // 第 full 次读取（下标从 0 起）之前把事件通道塞到只余 free 个空位；0 即不塞
	free   int
	swap   *assoc.Result // 非 nil 即带假读取者（不回结果），第 swapAt 次读取之前、取走事件之后由它送出
	swapAt int
}

// runChoke 以 reads 跑一次会话（轮询间隔为 0），返回其间发出的事件（不含塞通道的占位）。读数源是 chokeSource：每次读取之前先
// 取走已有的事件。有读取者时读取在 cdpProbe 的 goroutine 里，会话此时停在等读数的 select 上。
func runChoke(t *testing.T, o chokeOpts, reads ...*cdp.PlayInfo) []player.Event {
	t.Helper()
	origLyrics, origAPI := fetchLyrics, kugouAPIClient
	defer func() { fetchLyrics, kugouAPIClient = origLyrics, origAPI }()
	kugouAPIClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("{}")), Header: http.Header{}, Request: r}, nil
	})}
	lines := o.lines
	if lines == nil {
		lines = threeLines
	}
	fetchLyrics = func(string, int, string, string) ([]klyric.Line, error) { return lines(), nil }
	var evts []player.Event
	synctest.Test(t, func(*testing.T) {
		p := New(0, 0)
		var f *fakeLocal
		var start localLyricsStarter
		if o.swap != nil {
			f = newFakeLocal(nil)
			start = f.starter()
		}
		src := &chokeSource{reads: reads, before: func(step int) {
			evts = append(evts, drainAllNoFiller(p)...)
			switch {
			case o.full > 0 && step == o.full:
				for len(p.EventCh) < cap(p.EventCh)-o.free {
					p.EventCh <- player.Event{Type: kugouFiller}
				}
			case o.swap != nil && step == o.swapAt:
				f.send(*o.swap)
			}
		}}
		p.runSession(src, start)
		synctest.Wait()
		evts = append(evts, drainAllNoFiller(p)...)
	})
	return evts
}

// ── 7.2 宣告之前 ──

// 第 1 条：录制形状（banzou 17:40:13.823）：B（origin_hash 为 C）换歌拍 playing 0、时长 0 → 重读 playing 2.326、338.180 →
// playing 2.4、2.5、3.9 → playing 327.57（拖动）、327.67。all_lyrics 恰一条，带 338.180；回跳与歌词行的 progress 按它算。
func TestDurLateRecordedShape(t *testing.T) {
	sum := durSummary(runClear(t, durOpts(),
		fromC(read("B", "playing", 0, 0)), fromC(read("B", "playing", 2.326, 338.180)),
		fromC(read("B", "playing", 2.4, 338.180)), fromC(read("B", "playing", 2.5, 338.180)),
		fromC(read("B", "playing", 3.9, 338.180)),
		fromC(read("B", "playing", 327.57, 338.180)), fromC(read("B", "playing", 327.67, 338.180)),
	))
	checkSeq(t, "歌词与暂停恢复", lyricsAndTimes(sum), []string{
		lyricsOf("B", 338.180, 2.326, 3), lineOf(0, "一", 2.326, 338.180),
		timeOf(player.EventPlaybackResume, 327.57, 338.180), lineOf(2, "三", 327.57, 338.180),
	})
}

// 第 2 条：整秒改为精确（rec 18:17:46.291 的形状）：A 换歌拍 playing 0、277.000 → 重读 playing 0.1、277.968 → 5 拍。宣告即为
// 277.968，不补发。
func TestDurLateWholeToExactBeforeAnnounce(t *testing.T) {
	evts := runClear(t, durOpts(), seq(
		[]*cdp.PlayInfo{read("A", "playing", 0, 277.000), read("A", "playing", 0.1, 277.968)}, playingFrom("A", 0.2, 277.968, 5),
	)...)
	checkSeq(t, "all_lyrics", lyricDurs(evts), []string{durOf("A", 277.968, 3)})
}

// 第 3 条：换歌拍为过渡态、带别首的时长（构造）：A playing 100.0、100.0、100.1（时长 200）→ B 换歌拍 stopped、进度 100.2、
// 时长 200.000，随后：
//   - 甲：重读 B playing 0.1、338.180 → playing 0.2：B 宣告 338.180；
//   - 乙：重读 B playing 0.1、338.000 → playing 0.2：B 宣告 338.000（未确认的换歌拍时长被第一个确认读数取代，不论档位）；
//   - 丙：重读读不到（nil）→ B playing 0.2、338.180 ×5：宣告 200.000，补发一次 338.180；
//   - 丁：重读读不到 → B playing 0.2、338.000 ×5：宣告 200.000，不补发（同档，钉住设计第 10 节第 4 条）。
func TestDurLateTransientSwitchTick(t *testing.T) {
	head := []*cdp.PlayInfo{read("A", "playing", 100.0, 200), read("A", "playing", 100.0, 200), read("A", "playing", 100.1, 200),
		read("B", "stopped", 100.2, 200)}
	for _, c := range []struct {
		name string
		tail []*cdp.PlayInfo
		want []string
	}{
		{"甲", []*cdp.PlayInfo{read("B", "playing", 0.1, 338.180), read("B", "playing", 0.2, 338.180)},
			[]string{durOf("B", 338.180, 3)}},
		{"乙", []*cdp.PlayInfo{read("B", "playing", 0.1, 338.000), read("B", "playing", 0.2, 338.000)},
			[]string{durOf("B", 338.000, 3)}},
		{"丙", seq([]*cdp.PlayInfo{nil}, repeat(5, read("B", "playing", 0.2, 338.180))),
			[]string{durOf("B", 200, 3), durOf("B", 338.180, 3)}},
		{"丁", seq([]*cdp.PlayInfo{nil}, repeat(5, read("B", "playing", 0.2, 338.000))),
			[]string{durOf("B", 200, 3)}},
	} {
		t.Run(c.name, func(t *testing.T) {
			evts := runClear(t, durOpts(), seq(head, c.tail)...)
			checkSeq(t, "all_lyrics", lyricDurs(evts), append([]string{durOf("A", 200, 3)}, c.want...))
		})
	}
}

// 第 4 条：等待期读到时长（有读取者、本地不回结果、在线取词阻塞 3 s）：B 换歌拍 playing 0、时长 0 → 等待期 playing 自 0.1 起每拍
// 加 0.1、338.180。甲：取词完成后的重读读到 playing、338.180（或复用等待期的最新样本）；乙：重读读不到（nil ×2），以等待期时钟
// 作为本轮读数（#287 设计 2.4 第 3 条）。两例都宣告 338.180，不补发。
func TestDurLateFromWaitPeriod(t *testing.T) {
	t.Run("甲", func(t *testing.T) {
		evts := runClear(t, awaitOpts(), seq([]*cdp.PlayInfo{read("B", "playing", 0, 0)}, playingFrom("B", 0.1, 338.180, 45))...)
		checkSeq(t, "all_lyrics", lyricDurs(evts), []string{durOf("B", 338.180, 2)})
	})
	t.Run("乙", func(t *testing.T) {
		evts := runClear(t, swappedOpts(
			seq([]*cdp.PlayInfo{read("B", "playing", 0, 0)}, playingFrom("B", 0.1, 338.180, 3), repeat(40, nil)),
			seq(repeat(2, nil), playingFrom("B", 3.6, 338.180, 5)),
		))
		checkSeq(t, "all_lyrics", lyricDurs(evts), []string{durOf("B", 338.180, 2)})
	})
}

// 第 5 条：等待期有效、采纳的样本无效（设计审第 1 轮第 1 条）：B（origin_hash 为 C）换歌拍 playing 337.6、0 → 等待期 playing
// 337.7、338.181 → playing 337.8、0，采纳的读数为后者；之后停止归零读数 ×5。甲：取词完成时有在飞读取（第 3 次读取阻塞 3 s，
// 3.5 s 才返回），复用等待期的最新样本；乙：取词完成时没有在飞读取，重读读到同样的读数。宣告 338.181，随后当拍 waiting_song
// 与恰好一条 clear_song_data。
func TestDurLateWaitValidAdoptedInvalid(t *testing.T) {
	b := func(sec, dur float64) *cdp.PlayInfo { return fromC(read("B", "playing", sec, dur)) }
	check := func(t *testing.T, evts []player.Event) {
		t.Helper()
		checkSeq(t, "all_lyrics", lyricDurs(evts), []string{durOf("B", 338.181, 2)})
		checkFinished(t, clearSummary(evts), playingOf("B"))
	}
	t.Run("甲：复用等待期的最新样本", func(t *testing.T) {
		o := awaitOpts()
		o.src = &chokeSource{
			reads: seq([]*cdp.PlayInfo{b(337.6, 0), b(337.7, 338.181), b(337.8, 0)}, repeat(5, stopZero("B", 338.181))),
			before: func(step int) {
				if step == 2 {
					time.Sleep(3 * time.Second)
				}
			},
		}
		check(t, runClear(t, o))
	})
	t.Run("乙：重读读到同样的读数", func(t *testing.T) {
		check(t, runClear(t, swappedOpts(
			seq([]*cdp.PlayInfo{b(337.6, 0), b(337.7, 338.181)}, repeat(40, nil)),
			seq([]*cdp.PlayInfo{b(337.8, 0)}, repeat(5, stopZero("B", 338.181))),
		)))
	})
}

// 第 6 条：等待期为精确值、最终重读为整秒值：A 换歌拍 playing 0、0 → 等待期 playing 0.1、0.2（277.968）→ 取词完成，重读
// playing 0.0、277.000（取词期间重新起播）→ playing 0.1 起 5 拍（277.968）。降档不取代：宣告 277.968，不补发。
func TestDurLateExactNotDowngradedBeforeAnnounce(t *testing.T) {
	evts := runClear(t, swappedOpts(
		seq([]*cdp.PlayInfo{read("A", "playing", 0, 0), read("A", "playing", 0.1, 277.968), read("A", "playing", 0.2, 277.968)}, repeat(40, nil)),
		seq([]*cdp.PlayInfo{read("A", "playing", 0, 277.000)}, playingFrom("A", 0.1, 277.968, 5)),
	))
	checkSeq(t, "all_lyrics", lyricDurs(evts), []string{durOf("A", 277.968, 2)})
}

// 第 7 条（反例）：重读为过渡态：B 换歌拍 playing 0、时长 0 → 重读 stopped、进度 0、338.180（起播瞬态）→ playing 0.1、
// 338.180 → playing 0.2。过渡态读数不取：宣告 0，随后第 0 行；playing 0.1 那一拍补发 338.180，随后第 0 行。
func TestDurLateTransientRereadNotTaken(t *testing.T) {
	sum := durSummary(runClear(t, durOpts(),
		read("B", "playing", 0, 0), read("B", "stopped", 0, 338.180),
		read("B", "playing", 0.1, 338.180), read("B", "playing", 0.2, 338.180),
	))
	checkSeq(t, "歌词与暂停恢复", lyricsAndTimes(sum), []string{
		lyricsOf("B", 0, 0, 3), lineOf(0, "一", 0, 0),
		lyricsOf("B", 338.180, 0.1, 3), lineOf(0, "一", 0.1, 338.180),
	})
}

// 第 8 条（反例）：重读时长无效：A 换歌拍 playing 0、338.180 → 重读 playing 0.1、时长 0 → playing 0.2、338.180 ×3。宣告
// 338.180，不补发。
func TestDurLateInvalidRereadKept(t *testing.T) {
	evts := runClear(t, durOpts(), seq(
		[]*cdp.PlayInfo{read("A", "playing", 0, 338.180), read("A", "playing", 0.1, 0)}, repeat(3, read("A", "playing", 0.2, 338.180)),
	)...)
	checkSeq(t, "all_lyrics", lyricDurs(evts), []string{durOf("A", 338.180, 3)})
}

// ── 7.3 宣告之后 ──

// zeroAnnounced 是第 9、11 条的开头：B 换歌拍 playing 0、时长 0 → 重读 playing 0.1、0，宣告 0。
func zeroAnnounced() []*cdp.PlayInfo {
	return []*cdp.PlayInfo{read("B", "playing", 0, 0), read("B", "playing", 0.1, 0)}
}

// 第 9 条：重读也为 0、下一拍补上：→ playing 0.2、338.180 → playing 0.3 起 10 拍。宣告（0）与第 0 行；补发的 all_lyrics 标题、
// 行与 count 同第一条，position 0.2，progress 按 338.180 算，随后第 0 行；此后没有 all_lyrics，没有 playback_pause。
func TestDurLateZeroThenFilled(t *testing.T) {
	sum := durSummary(runClear(t, durOpts(), seq(zeroAnnounced(),
		[]*cdp.PlayInfo{read("B", "playing", 0.2, 338.180)}, playingFrom("B", 0.3, 338.180, 10))...))
	checkSeq(t, "歌词与暂停恢复", lyricsAndTimes(sum), []string{
		lyricsOf("B", 0, 0.1, 3), lineOf(0, "一", 0.1, 0),
		lyricsOf("B", 338.180, 0.2, 3), lineOf(0, "一", 0.2, 338.180),
	})
}

// 第 10 条：整秒宣告后升为精确：A 换歌拍 playing 0、277.000 → 重读 playing 0.1、277.000 → playing 0.2、277.968 → playing 0.3
// 起 5 拍。宣告 277.000 与第 0 行，补发 277.968 与第 0 行，此后没有 all_lyrics。
func TestDurLateWholeThenExact(t *testing.T) {
	sum := durSummary(runClear(t, durOpts(), seq(
		[]*cdp.PlayInfo{read("A", "playing", 0, 277.000), read("A", "playing", 0.1, 277.000), read("A", "playing", 0.2, 277.968)},
		playingFrom("A", 0.3, 277.968, 5))...))
	checkSeq(t, "歌词与暂停恢复", lyricsAndTimes(sum), []string{
		lyricsOf("A", 277.000, 0.1, 3), lineOf(0, "一", 0.1, 277.000),
		lyricsOf("A", 277.968, 0.2, 3), lineOf(0, "一", 0.2, 277.968),
	})
}

// 第 11 条：0 → 整秒 → 精确，补发两次：宣告 0 → playing 0.2、338.000 → 0.3、338.000 → 0.4、338.180 → 0.5、338.000 → 0.6、0 →
// 0.7、338.180。all_lyrics 依次 0、338.000、338.180，后两条各随一条第 0 行；0.5 起没有 all_lyrics。
func TestDurLateTwoUpgrades(t *testing.T) {
	sum := durSummary(runClear(t, durOpts(), seq(zeroAnnounced(), []*cdp.PlayInfo{
		read("B", "playing", 0.2, 338.000), read("B", "playing", 0.3, 338.000), read("B", "playing", 0.4, 338.180),
		read("B", "playing", 0.5, 338.000), read("B", "playing", 0.6, 0), read("B", "playing", 0.7, 338.180),
	})...))
	checkSeq(t, "歌词与暂停恢复", lyricsAndTimes(sum), []string{
		lyricsOf("B", 0, 0.1, 3), lineOf(0, "一", 0.1, 0),
		lyricsOf("B", 338.000, 0.2, 3), lineOf(0, "一", 0.2, 338.000),
		lyricsOf("B", 338.180, 0.4, 3), lineOf(0, "一", 0.4, 338.180),
	})
}

// 第 12 条：暂停中补上（会话第一首）：B 换歌拍 pasued 50、0 → 重读 pasued 50、0 → pasued 50、338.180 ×3。paused、all_lyrics
// （0，position 50）、第 1 行、all_lyrics（338.180，position 50）、playback_pause@50、第 1 行；此后没有事件，没有
// playback_resume 与 playing。
func TestDurLateFilledWhilePaused(t *testing.T) {
	sum := durSummary(runClear(t, durOpts(), seq(
		[]*cdp.PlayInfo{read("B", "pasued", 50, 0), read("B", "pasued", 50, 0)}, repeat(3, read("B", "pasued", 50, 338.180)),
	)...))
	checkSeq(t, "全部事件", sum, []string{
		pausedOf("B"), lyricsOf("B", 0, 50, 3), lineOf(1, "二", 50, 0),
		lyricsOf("B", 338.180, 50, 3), timeOf(player.EventPlaybackPause, 50, 338.180), lineOf(1, "二", 50, 338.180),
	})
}

// 第 13 条：补上那一拍事件通道满（有歌词；余 0 槽、余 1 槽，各分在播与暂停）：在播在 playing 10.0、10.1（0）之后读到
// playing 10.2、338.180，暂停在 pasued 10.0（0）之后读到 pasued 10.0、338.180，补上那一拍之前塞满通道，下一拍起不再塞。入队的
// 补发 all_lyrics 恰一条；暂停子例随后恰一条 playback_pause@10.0；随后恰一条第 1 行，最迟在补发入队的下一拍。余 1 槽时补发占掉
// 最后一个槽位，playback_pause 与当前行在下一拍入队；余 0 槽时补发在下一拍整组发出。
func TestDurLateResendQueueFull(t *testing.T) {
	playing := []*cdp.PlayInfo{read("A", "playing", 10.0, 0), read("A", "playing", 10.0, 0), read("A", "playing", 10.1, 0),
		read("A", "playing", 10.2, 338.180), read("A", "playing", 10.3, 338.180), read("A", "playing", 10.4, 338.180)}
	paused := []*cdp.PlayInfo{read("A", "pasued", 10.0, 0), read("A", "pasued", 10.0, 0),
		read("A", "pasued", 10.0, 338.180), read("A", "pasued", 10.0, 338.180), read("A", "pasued", 10.0, 338.180)}
	for _, c := range []struct {
		name  string
		reads []*cdp.PlayInfo
		full  int
		free  int
		want  []string
	}{
		{"在播余0槽", playing, 3, 0, []string{lyricsOf("A", 338.180, 10.3, 3), lineOf(1, "二", 10.3, 338.180)}},
		{"在播余1槽", playing, 3, 1, []string{lyricsOf("A", 338.180, 10.2, 3), lineOf(1, "二", 10.3, 338.180)}},
		{"暂停余0槽", paused, 2, 0, []string{lyricsOf("A", 338.180, 10, 3), timeOf(player.EventPlaybackPause, 10, 338.180), lineOf(1, "二", 10, 338.180)}},
		{"暂停余1槽", paused, 2, 1, []string{lyricsOf("A", 338.180, 10, 3), timeOf(player.EventPlaybackPause, 10, 338.180), lineOf(1, "二", 10, 338.180)}},
	} {
		t.Run(c.name, func(t *testing.T) {
			sum := lyricsAndTimes(durSummary(runChoke(t, chokeOpts{full: c.full, free: c.free}, c.reads...)))
			checkSeq(t, "宣告", sum[:2], []string{lyricsOf("A", 0, 10, 3), lineOf(1, "二", 10, 0)})
			checkSeq(t, "补发", sum[2:], c.want)
		})
	}
}

// 第 14 条：无歌词结论带提示：取词桩返回一行「纯音乐，请欣赏」。宣告 count 0 与带提示原文的 index:-1；补上后补发 count 0 与
// index:-1，提示原文相同。子例：补发那一拍余 1 槽（all_lyrics 入队、index:-1 被丢）：下一拍整组再发，index:-1 带提示入队，此后
// 不再补发。
func TestDurLateResendNoLyricsHint(t *testing.T) {
	const hint = "纯音乐，请欣赏"
	hintOnly := func() []klyric.Line { return []klyric.Line{{Index: 0, Time: 0, Text: hint}} }
	reads := []*cdp.PlayInfo{read("A", "playing", 10.0, 0), read("A", "playing", 10.0, 0), read("A", "playing", 10.1, 0),
		read("A", "playing", 10.2, 338.180), read("A", "playing", 10.3, 338.180), read("A", "playing", 10.4, 338.180)}
	announce := []string{lyricsOf("A", 0, 10, 0), lineOf(-1, hint, 10, 0)}
	t.Run("通道不满", func(t *testing.T) {
		sum := lyricsAndTimes(durSummary(runChoke(t, chokeOpts{lines: hintOnly}, reads...)))
		checkSeq(t, "歌词事件", sum, append(announce, lyricsOf("A", 338.180, 10.2, 0), lineOf(-1, hint, 10.2, 338.180)))
	})
	t.Run("补发那一拍余1槽", func(t *testing.T) {
		sum := lyricsAndTimes(durSummary(runChoke(t, chokeOpts{lines: hintOnly, full: 3, free: 1}, reads...)))
		checkSeq(t, "歌词事件", sum, append(announce,
			lyricsOf("A", 338.180, 10.2, 0), lyricsOf("A", 338.180, 10.3, 0), lineOf(-1, hint, 10.3, 338.180)))
	})
}

// 第 15 条：无歌词（取不到）：取词桩返回空。补发 count 0 与提示为空串的 index:-1。
func TestDurLateResendNoLyrics(t *testing.T) {
	o := durOpts()
	o.fetch = nil
	sum := durSummary(runClear(t, o, seq(zeroAnnounced(), repeat(3, read("B", "playing", 0.2, 338.180)))...))
	checkSeq(t, "歌词事件", lyricsAndTimes(sum), []string{
		lyricsOf("B", 0, 0.1, 0), lineOf(-1, "", 0.1, 0), lyricsOf("B", 338.180, 0.2, 0), lineOf(-1, "", 0.2, 338.180),
	})
}

// tenAnnounced 是第 16、17 条的开头：A 换歌拍 playing 10.0、时长 0 → 重读同 → playing 10.1（0）。
func tenAnnounced() []*cdp.PlayInfo {
	return []*cdp.PlayInfo{read("A", "playing", 10.0, 0), read("A", "playing", 10.0, 0), read("A", "playing", 10.1, 0)}
}

// 第 16 条：补上那一拍同时拖动：→ playing 200、338.180 → playing 200.1。playback_resume@200 恰一条（progress 按 338.180 算），
// 随后 all_lyrics（338.180，position 200），随后第 1 行。
func TestDurLateFilledWithSeek(t *testing.T) {
	sum := durSummary(runClear(t, durOpts(), seq(tenAnnounced(),
		[]*cdp.PlayInfo{read("A", "playing", 200, 338.180), read("A", "playing", 200.1, 338.180)})...))
	checkSeq(t, "歌词与暂停恢复", lyricsAndTimes(sum), []string{
		lyricsOf("A", 0, 10, 3), lineOf(1, "二", 10, 0),
		timeOf(player.EventPlaybackResume, 200, 338.180), lyricsOf("A", 338.180, 200, 3), lineOf(1, "二", 200, 338.180),
	})
}

// 第 17 条：补上那一拍读到暂停：→ pasued 10.2、338.180 ×4。playback_pause@10.2、paused、all_lyrics（338.180，10.2）、
// playback_pause@10.2、第 1 行；此后没有事件。
func TestDurLateFilledOnPause(t *testing.T) {
	sum := durSummary(runClear(t, durOpts(), seq(tenAnnounced(), repeat(4, read("A", "pasued", 10.2, 338.180)))...))
	checkSeq(t, "全部事件", sum, []string{
		playingOf("A"), lyricsOf("A", 0, 10, 3), lineOf(1, "二", 10, 0),
		timeOf(player.EventPlaybackPause, 10.2, 338.180), pausedOf("A"),
		lyricsOf("A", 338.180, 10.2, 3), timeOf(player.EventPlaybackPause, 10.2, 338.180), lineOf(1, "二", 10.2, 338.180),
	})
}

// 第 18 条：补上之后由播放中换词带出：有读取者；补上那一拍（playing 10.2、338.180）事件通道全满、补发没入队，下一拍读取之前
// 腾空通道、读取者送来不同的歌词。换词那条 all_lyrics 带 338.180，此后不另补发。换词结果在等读数的 select 里收下、还是在本拍
// 的排空里收下不确定（读数与结果同时就绪），两者都在补发之前，期望相同；位置因此不比。
func TestDurLateFilledThenSwapped(t *testing.T) {
	swap := found("A", lyricSet("本地"))
	evts := runChoke(t, chokeOpts{full: 3, swap: &swap, swapAt: 4}, read("A", "playing", 10.0, 0), read("A", "playing", 10.0, 0),
		read("A", "playing", 10.1, 0), read("A", "playing", 10.2, 338.180), read("A", "playing", 10.3, 338.180),
		read("A", "playing", 10.4, 338.180), read("A", "playing", 10.5, 338.180))
	checkSeq(t, "all_lyrics", lyricDurs(evts), []string{durOf("A", 0, 3), durOf("A", 338.180, 2)})
}

// 设计第 7 节之外补的一例（5.1「最近一次的提示原文」）：宣告带歌词之后，播放中读取者换成只有一行无歌词提示的歌词（宣告 0 之后
// 的第 3 次读取之前送出），下一拍补上时长：补发照最近一次发出的形状，count 0 并紧跟带这条提示原文的 index:-1，不是宣告时的空
// 提示。换词结果收下的时机与第 18 条相同不确定，位置因此不比。
func TestDurLateResendHintAfterSwap(t *testing.T) {
	const hint = "纯音乐，请欣赏"
	swap := found("A", []klyric.Line{{Index: 0, Time: 0, Text: hint}})
	evts := runChoke(t, chokeOpts{swap: &swap, swapAt: 3}, read("A", "playing", 10.0, 0), read("A", "playing", 10.0, 0),
		read("A", "playing", 10.1, 0), read("A", "playing", 10.2, 0), read("A", "playing", 10.3, 338.180), read("A", "playing", 10.4, 338.180))
	var got []string
	for _, e := range evts {
		switch d := e.Data.(type) {
		case *player.AllLyricsData:
			got = append(got, fmt.Sprintf("all_lyrics|%.3f|%d", d.Duration, d.Count))
		case *player.LyricUpdate:
			if d.Index < 0 {
				got = append(got, "index:-1:"+d.Text)
			}
		}
	}
	checkSeq(t, "all_lyrics 与 index:-1", got, []string{
		"all_lyrics|0.000|3", "all_lyrics|0.000|0", "index:-1:" + hint, "all_lyrics|338.180|0", "index:-1:" + hint,
	})
}

// ── 7.4 反例 ──

// 第 19 条：持续为 0：B 全程时长 0（换歌拍、重读与其后 20 拍，含一次拖动到 327.57）。all_lyrics 恰一条（0），不补发；各事件的
// progress 全为 0（现行，钉住设计第 10 节第 1 条）。
func TestDurLateStaysZero(t *testing.T) {
	evts := runClear(t, durOpts(), seq(zeroAnnounced(), playingFrom("B", 0.2, 0, 10), playingFrom("B", 327.57, 0, 10))...)
	checkSeq(t, "all_lyrics", lyricDurs(evts), []string{durOf("B", 0, 3)})
	resumes := 0
	for _, e := range evts {
		if e.Type == player.EventPlaybackResume {
			resumes++
		}
		if prog, ok := progressOf(e); ok && prog != 0 {
			t.Fatalf("%s 的 progress 为 %v，期望 0", e.Type, prog)
		}
	}
	if resumes != 1 {
		t.Fatalf("playback_resume %d 条，期望 1 条（拖动）", resumes)
	}
}

// progressOf 返回带 progress 的事件的 position 与 progress。
func progressOf(e player.Event) (float32, bool) {
	switch d := e.Data.(type) {
	case *player.AllLyricsData:
		return d.Progress, true
	case *player.LyricUpdate:
		return d.Progress, true
	case *player.PlaybackTimeInfo:
		return d.Progress, true
	}
	return 0, false
}

// positionOf 返回带 position 的事件的 position。
func positionOf(e player.Event) float32 {
	switch d := e.Data.(type) {
	case *player.AllLyricsData:
		return d.Position
	case *player.LyricUpdate:
		return d.Position
	case *player.PlaybackTimeInfo:
		return d.Position
	}
	return 0
}

// 第 20 条：精确之后的变化：轮询 1 s，宣告 0 → playing 1、338.180（补上）→ 时长依次 338.000 ×3（降档）、0 ×3、400.500 ×3
// （同档改值）、338.180 ×3 → 拖动到 300 → 2 拍。不再有 all_lyrics；补上之后各事件（lyric_update、playback_resume、位置采样）
// 的 progress 都按 338.180 算。
func TestDurLateNoChangeAfterExact(t *testing.T) {
	var reads []*cdp.PlayInfo
	reads = append(reads, read("B", "playing", 0, 0), read("B", "playing", 0, 0), read("B", "playing", 1, 338.180))
	for i, d := range []float64{338.000, 338.000, 338.000, 0, 0, 0, 400.500, 400.500, 400.500, 338.180, 338.180, 338.180} {
		reads = append(reads, read("B", "playing", float64(2+i), d))
	}
	reads = append(reads, read("B", "playing", 300, 338.000), read("B", "playing", 301, 400.500), read("B", "playing", 302, 0))
	o := durOpts()
	o.pollMs = 1000
	evts := runClear(t, o, reads...)
	checkSeq(t, "all_lyrics", lyricDurs(evts), []string{durOf("B", 0, 3), durOf("B", 338.180, 3)})
	seen, samples := 0, 0
	for _, e := range evts {
		if _, ok := e.Data.(*player.AllLyricsData); ok {
			seen++
		}
		prog, ok := progressOf(e)
		if seen < 2 || !ok {
			continue
		}
		if e.Type == player.EventPositionSample {
			samples++
		}
		if want := player.ClampProgress(positionOf(e), float32(338.180)); math.Abs(float64(prog-want)) > 1e-6 {
			t.Fatalf("%s position %v 的 progress 为 %v，期望 %v（按 338.180 算）", e.Type, positionOf(e), prog, want)
		}
	}
	if samples == 0 {
		t.Fatal("补上之后没有位置采样，用例没覆盖到它")
	}
}

// 第 21 条：精确之后同一 hash 重新起播的整秒值（accept rec 21:07:55.780）：A 宣告 277.968 → playing 120.0、120.1 → playing 0、
// 277.000 → playing 0.1、277.968。没有补发；恰一条 playback_resume@0（回跳）。
func TestDurLateRestartWholeNotTaken(t *testing.T) {
	sum := durSummary(runClear(t, durOpts(),
		read("A", "playing", 120.0, 277.968), read("A", "playing", 120.0, 277.968), read("A", "playing", 120.1, 277.968),
		read("A", "playing", 0, 277.000), read("A", "playing", 0.1, 277.968),
	))
	checkSeq(t, "all_lyrics 与暂停恢复", only(sum, player.EventAllLyrics, player.EventPlaybackResume, player.EventPlaybackPause),
		[]string{lyricsOf("A", 277.968, 120, 3), timeOf(player.EventPlaybackResume, 0, 277.968)})
}

// 第 22 条：真实整秒时长：A 宣告 200.000 → playing 起 20 拍 → playing 197.9、198.0 → 停止归零读数 ×3。all_lyrics 恰一条；当拍
// waiting_song 与清空。
func TestDurLateTrueWholeDuration(t *testing.T) {
	evts := runClear(t, durOpts(), seq(
		[]*cdp.PlayInfo{read("A", "playing", 195.9, 200), read("A", "playing", 195.9, 200)}, playingFrom("A", 196.0, 200, 19),
		[]*cdp.PlayInfo{read("A", "playing", 197.9, 200), read("A", "playing", 198.0, 200)}, repeat(3, stopZero("A", 200)),
	)...)
	checkSeq(t, "all_lyrics", lyricDurs(evts), []string{durOf("A", 200, 3)})
	checkFinished(t, clearSummary(evts), playingOf("A"))
}

// 第 23 条：同档改值不追：子例精确：A 宣告 380.656 → playing 380.682 ×3；子例整秒：A 宣告 338.000 → playing 337.000 ×3。都不补发。
func TestDurLateSameTierNotTaken(t *testing.T) {
	for _, c := range []struct {
		name          string
		announce, now float64
	}{
		{"精确", 380.656, 380.682},
		{"整秒", 338.000, 337.000},
	} {
		t.Run(c.name, func(t *testing.T) {
			evts := runClear(t, durOpts(), seq(repeat(2, read("A", "playing", 10.0, c.announce)), playingFrom("A", 10.1, c.now, 3))...)
			checkSeq(t, "all_lyrics", lyricDurs(evts), []string{durOf("A", c.announce, 3)})
		})
	}
}

// 第 24 条：停止与过渡态读数不补：宣告 0 → playing 100.1、100.2（0）→ stopped 100.3、100.4（进度非 0，338.180）→ 播放态为空串
// 100.5、100.6（338.180）→ playing 100.7、338.180。补发恰一条，在 playing 那一拍（position 100.7）。
func TestDurLateOnlyPlayOrPauseFills(t *testing.T) {
	blank := func(sec float64) *cdp.PlayInfo { return read("A", "", sec, 338.180) }
	sum := durSummary(runClear(t, durOpts(),
		read("A", "playing", 100.0, 0), read("A", "playing", 100.0, 0), read("A", "playing", 100.1, 0), read("A", "playing", 100.2, 0),
		read("A", "stopped", 100.3, 338.180), read("A", "stopped", 100.4, 338.180), blank(100.5), blank(100.6),
		read("A", "playing", 100.7, 338.180),
	))
	checkSeq(t, "all_lyrics", only(sum, player.EventAllLyrics), []string{lyricsOf("A", 0, 100, 3), lyricsOf("A", 338.180, 100.7, 3)})
}

// 第 25 条：下一首不补上一首：B 宣告 0 → C 换歌拍 playing 0、300 → 重读 C playing 0.1、300 → playing 0.2。没有 B 的第二条
// all_lyrics；C 的恰一条，300。
func TestDurLateNextSongNotFilled(t *testing.T) {
	evts := runClear(t, durOpts(), seq(zeroAnnounced(), []*cdp.PlayInfo{
		read("C", "playing", 0, 300), read("C", "playing", 0.1, 300), read("C", "playing", 0.2, 300),
	})...)
	checkSeq(t, "all_lyrics", lyricDurs(evts), []string{durOf("B", 0, 3), durOf("C", 300, 3)})
}

// 第 26 条：待发未清时换歌：B 宣告 0 → 补上那一拍通道全满（补发未入队）→ 下一拍 C 换歌拍、重读（300）→ C playing ×3。C 的
// all_lyrics 恰一条；没有 B 的第二条。
func TestDurLateSwitchDropsPending(t *testing.T) {
	evts := runChoke(t, chokeOpts{full: 3},
		read("B", "playing", 10.0, 0), read("B", "playing", 10.0, 0), read("B", "playing", 10.1, 0), read("B", "playing", 10.2, 338.180),
		read("C", "playing", 0, 300), read("C", "playing", 0.1, 300),
		read("C", "playing", 0.2, 300), read("C", "playing", 0.3, 300), read("C", "playing", 0.4, 300))
	checkSeq(t, "all_lyrics", lyricDurs(evts), []string{durOf("B", 0, 3), durOf("C", 300, 3)})
}

// 第 27 条：时长写法（表驱动）。parseDuration：NaN、无穷、超出 float32、负数、空串、解析不了与 0 都按 0、档位未知；整秒与精确按
// 毫秒值分档。会话：换歌拍与之后各拍都是这样的写法时按 0 宣告，all_lyrics 经 json.Marshal 无错，补读不补；宣告 0 之后读到有效的
// 写法即补发恰一条。
func TestDurLateDurationText(t *testing.T) {
	invalid := []string{"NaN", "Inf", "1e40", "-5000", "", "abc", "0"}
	for _, c := range []struct {
		raw  string
		sec  float32
		tier durTier
	}{
		{"NaN", 0, durUnknown}, {"Inf", 0, durUnknown}, {"1e40", 0, durUnknown}, {"-5000", 0, durUnknown},
		{"", 0, durUnknown}, {"abc", 0, durUnknown}, {"0", 0, durUnknown},
		{"338000", 338, durWhole}, {"200000", 200, durWhole},
		{"338180", float32(338180) / 1000, durExact}, {"338000.5", float32(338000.5) / 1000, durExact},
	} {
		if sec, tier := parseDuration(c.raw); sec != c.sec || tier != c.tier {
			t.Errorf("parseDuration(%q) = %v, %v，期望 %v, %v", c.raw, sec, tier, c.sec, c.tier)
		}
	}
	for _, raw := range invalid {
		t.Run("无效"+raw, func(t *testing.T) {
			evts := runClear(t, durOpts(),
				withDur(read("A", "playing", 10.0, 0), raw), withDur(read("A", "playing", 10.0, 0), raw),
				withDur(read("A", "playing", 10.1, 0), raw), withDur(read("A", "playing", 10.2, 0), raw),
			)
			checkSeq(t, "all_lyrics", lyricDurs(evts), []string{durOf("A", 0, 3)})
			for _, e := range evts {
				if _, err := json.Marshal(e.Data); err != nil {
					t.Fatalf("%s 编码失败：%v", e.Type, err)
				}
			}
		})
	}
	for _, c := range []struct {
		raw string
		sec float64
	}{
		{"338000", 338}, {"338180", 338.180}, {"338000.5", 338.0005},
	} {
		t.Run("补读"+c.raw, func(t *testing.T) {
			evts := runClear(t, durOpts(), seq(zeroAnnounced(), []*cdp.PlayInfo{
				withDur(read("B", "playing", 0.2, 0), c.raw), withDur(read("B", "playing", 0.3, 0), c.raw),
			})...)
			checkSeq(t, "all_lyrics", lyricDurs(evts), []string{durOf("B", 0, 3), durOf("B", c.sec, 3)})
		})
	}
}

// 第 28 条：清空之后重新起播：B 宣告 0 → 补上那一拍通道全满 → {"status":"0"} → B 换歌拍 playing 0、338.180 → 重读同。清空之后
// B 宣告一次（338.180），没有另一条 all_lyrics。
func TestDurLateClearDropsPending(t *testing.T) {
	evts := runChoke(t, chokeOpts{full: 3},
		read("B", "playing", 10.0, 0), read("B", "playing", 10.0, 0), read("B", "playing", 10.1, 0), read("B", "playing", 10.2, 338.180),
		noSong(), read("B", "playing", 0, 338.180), read("B", "playing", 0, 338.180), read("B", "playing", 0.1, 338.180))
	checkSeq(t, "all_lyrics", lyricDurs(evts), []string{durOf("B", 0, 3), durOf("B", 338.180, 3)})
	checkSeq(t, "状态与清空", statusAndClear(clearSummary(evts)), []string{playingOf("B"), waitingSong, player.EventClearSongData, playingOf("B")})
}

// 第 29 条：补发的标题为宣告时的（rec 18:34:06.455 同一 hash 文件名中途改变的形状）：B 宣告（文件名 X、时长 0）→ playing，文件名
// Y、338.180。补发的 all_lyrics 标题为 X。
func TestDurLateResendKeepsTitle(t *testing.T) {
	named := func(r *cdp.PlayInfo, file string) *cdp.PlayInfo {
		r.Filename = file
		return r
	}
	evts := runClear(t, durOpts(),
		named(read("B", "playing", 10.0, 0), "歌手 - X"), named(read("B", "playing", 10.0, 0), "歌手 - X"),
		named(read("B", "playing", 10.1, 338.180), "歌手 - Y"), named(read("B", "playing", 10.2, 338.180), "歌手 - Y"),
	)
	checkSeq(t, "all_lyrics", lyricDurs(evts), []string{"歌手 - X|0.000|3", "歌手 - X|338.180|3"})
}

// 第 30 条：补上前后的进度上限：宣告 0 → playing 10.1（0）→ 子例甲 playing 10.2、338.180（补上）→ playing 5000 → playing 10.4：
// 没有 playback_resume。子例乙（持续为 0，现行）：同上而时长全为 0：playback_resume@5000 与 @10.4 两条（钉住设计第 10 节第 1 条）。
func TestDurLateProgressBound(t *testing.T) {
	for _, c := range []struct {
		name string
		dur  float64
		want []string
	}{
		{"甲：补上之后", 338.180, nil},
		{"乙：持续为 0", 0, []string{timeOf(player.EventPlaybackResume, 5000, 0), timeOf(player.EventPlaybackResume, 10.4, 0)}},
	} {
		t.Run(c.name, func(t *testing.T) {
			sum := durSummary(runClear(t, durOpts(), seq(tenAnnounced(), []*cdp.PlayInfo{
				read("A", "playing", 10.2, c.dur), read("A", "playing", 5000, c.dur), read("A", "playing", 10.4, c.dur),
			})...))
			checkSeq(t, "暂停恢复", only(sum, player.EventPlaybackResume), c.want)
		})
	}
}

// 第 31 条：补上那一拍即按新时长判进度合法：宣告 0 → playing 10.1（0）→ playing 5000、338.180 → playing 10.3、338.180。没有
// playback_resume。
func TestDurLateFilledTickBound(t *testing.T) {
	sum := durSummary(runClear(t, durOpts(), seq(tenAnnounced(), []*cdp.PlayInfo{
		read("A", "playing", 5000, 338.180), read("A", "playing", 10.3, 338.180),
	})...))
	checkSeq(t, "暂停恢复", only(sum, player.EventPlaybackResume), nil)
}

// ── 7.5 与 #287 ──

// onlineAt 是 stopzero_test.go 的在线歌曲在 sec 秒、时长 dur 秒时的在播读数。
func onlineAt(sec, dur float64) *cdp.PlayInfo {
	r := read(onlineHash, "playing", sec, dur)
	r.OriginHash = onlineOrigin
	return r
}

// 第 32、33 条：换歌拍 0、重读有效，播完：在线歌曲换歌拍 playing 337.8、0 → 重读 playing 337.8、338.181 → playing 337.9、338.0 →
// 停止归零读数 ×5。同一 hash 与回落为 origin_hash 两例都当拍 waiting_song、随后恰好一条 clear_song_data，清空之后没有事件；回落
// 子例没有 origin_hash 那首的宣告（回落读数的文件名与播放时相同，宣告的话标题也相同，故以 all_lyrics 恰一条判）。
func TestDurLateFinishedAfterReread(t *testing.T) {
	for _, c := range []struct {
		name string
		end  *cdp.PlayInfo
	}{
		{"第 32 条：同一 hash", stopZero(onlineHash, onlineDur)},
		{"第 33 条：回落为 origin_hash", fallback()},
	} {
		t.Run(c.name, func(t *testing.T) {
			evts := runClear(t, durOpts(), seq(
				[]*cdp.PlayInfo{onlineAt(337.8, 0), onlineAt(337.8, onlineDur), onlineAt(337.9, 338.0)}, repeat(5, c.end))...)
			checkFinished(t, clearSummary(evts), playingOf(onlineHash))
			checkSeq(t, "all_lyrics", lyricDurs(evts), []string{durOf(onlineHash, onlineDur, 3)})
		})
	}
}

// 第 34 条：换歌拍与重读都为 0，播完前一拍补上：换歌拍 playing 337.6、0 → 重读 playing 337.6、0 → playing 337.9、338.181（补上）
// → 停止归零读数 ×5。状态与清空恰为 playing、waiting_song、clear_song_data；补发的 all_lyrics 恰一条，在 waiting_song 之前。
func TestDurLateFilledBeforeFinish(t *testing.T) {
	sum := clearSummary(runClear(t, durOpts(), seq(
		[]*cdp.PlayInfo{read("B", "playing", 337.6, 0), read("B", "playing", 337.6, 0), read("B", "playing", 337.9, 338.181)},
		repeat(5, stopZero("B", 338.181)))...))
	checkFinished(t, sum, playingOf("B"))
	checkSeq(t, "宣告、状态与清空", pick(sum, player.EventAllLyrics), []string{
		playingOf("B"), "all_lyrics:" + sessionTitle("B") + "@337.60", "all_lyrics:" + sessionTitle("B") + "@337.90",
		waitingSong, player.EventClearSongData,
	})
}

// 第 36 条：换歌一轮里播完、换歌拍为 0（写法同 #287 第 12 条）：在线歌曲换歌拍 playing 337.8、0 → 等待期 playing 337.9、338.181 →
// 停止归零读数 40 拍。子例：同一 hash；回落为 origin_hash。状态与清空恰为 playing、waiting_song、clear_song_data，三者都在取词
// 完成标记之前；不发 all_lyrics（回落子例即没有 origin_hash 那首的宣告）。第 35 条即 stopzero_test.go 的 TestStopZeroZeroDuration。
func TestDurLateFinishedDuringFetch(t *testing.T) {
	for _, c := range []struct {
		name string
		end  *cdp.PlayInfo
	}{
		{"同一 hash", stopZero(onlineHash, onlineDur)},
		{"回落为 origin_hash", fallback()},
	} {
		t.Run(c.name, func(t *testing.T) {
			sum := clearSummary(runClear(t, awaitOpts(), seq(
				[]*cdp.PlayInfo{onlineAt(337.8, 0), onlineAt(337.9, onlineDur)}, repeat(40, c.end))...))
			checkSeq(t, "状态、清空、取词完成与歌词", pick(sum, kugouFetchDone, player.EventAllLyrics),
				[]string{playingOf(onlineHash), waitingSong, player.EventClearSongData, kugouFetchDone})
		})
	}
}
