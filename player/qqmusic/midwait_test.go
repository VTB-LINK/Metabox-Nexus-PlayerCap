package qqmusic

// 本文件测 midWaitGate：v20.05 换歌时等 songMid 就绪的**有界**等待窗；并经 sessionreplay_test.go 的会话夹具（真 runSession）
// 回放等 songMid 途中切回已认领的歌（#267）。
//
// 两个方向都要钉住，缺一个就退化成一个 bug 换另一个 bug：
//   - 等窗内必须继续等 → 否则 songMid 只是慢一拍就被当成没有，退回「上一首歌词滚在新歌上」；
//   - 等窗尽了必须停 → 否则 songMid 持久为空时（本地文件播放，两条提取路径都不成立）
//     这首歌一个事件都不发，overlay 整首停在上一首——同一个症状换了个触发源。

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"Metabox-Nexus-PlayerCap/player"
)

func TestMidWaitGateWaitsThenGivesUp(t *testing.T) {
	var g midWaitGate
	t0 := time.Now()
	const window = 500 * time.Millisecond

	// 第一次见到这首歌：开窗，且应继续等
	started, keepWaiting := g.wait("歌A", t0, window)
	if !started {
		t.Error("第一次等某首歌应报 started（开了新窗）")
	}
	if !keepWaiting {
		t.Error("刚开窗就该继续等")
	}

	// 窗内再问：不是新开始，但仍该等
	started, keepWaiting = g.wait("歌A", t0.Add(100*time.Millisecond), window)
	if started {
		t.Error("同一首歌的后续轮询不应再报 started（窗不重开）")
	}
	if !keepWaiting {
		t.Error("等窗内（100ms < 500ms）应继续等")
	}

	// 窗尽：必须停止等待，让调用方认账并发标题
	if _, keepWaiting = g.wait("歌A", t0.Add(600*time.Millisecond), window); keepWaiting {
		t.Error("等窗用尽后必须停止等待——songMid 可能持久为空（本地文件），无界等会让整首歌不发任何事件")
	}
}

func TestMidWaitGateRestartsForNewSong(t *testing.T) {
	var g midWaitGate
	t0 := time.Now()
	const window = 500 * time.Millisecond

	g.wait("歌A", t0, window)
	// 歌 A 的窗已尽
	if _, keep := g.wait("歌A", t0.Add(600*time.Millisecond), window); keep {
		t.Fatal("前置条件：歌A 的窗应已尽")
	}

	// 换到歌 B：必须重新开窗，不能继承歌 A 已经过期的 deadline
	started, keepWaiting := g.wait("歌B", t0.Add(600*time.Millisecond), window)
	if !started {
		t.Error("换新歌应重新开窗并报 started")
	}
	if !keepWaiting {
		t.Error("新歌刚开窗就该继续等——继承了上一首的过期 deadline 会让新歌一次都不等")
	}
}

func TestMidWaitGateResetReopensWindow(t *testing.T) {
	var g midWaitGate
	t0 := time.Now()
	const window = 500 * time.Millisecond

	g.wait("歌A", t0, window)
	g.reset() // songMid 就绪（或已放弃），认领了这首歌

	// 同名歌再次进入（例如单曲循环重播）应重新开窗
	if started, _ := g.wait("歌A", t0.Add(10*time.Second), window); !started {
		t.Error("reset 后同一首歌再次等待应重新开窗")
	}
}

// songMidWarns 是「等 songMid 等满仍未就绪」那条 Warn 所在的拍。
func songMidWarns(r *replay) []int {
	re := logMatcher("songMid still not ready after waiting %v; continuing without lyrics (local file playback?)")
	out := []int{}
	for _, l := range r.logLines() {
		if re.MatchString(l.line) {
			out = append(out, l.ms)
		}
	}
	return out
}

// claimsOf 是各次认领（status_update playing）的「歌@拍」。
func claimsOf(r *replay) []string {
	out := []string{}
	for _, e := range r.allEvents() {
		if d, ok := e.data.(*player.StatusInfo); ok && d.Status == "playing" {
			out = append(out, fmt.Sprintf("%s@%d", e.song, e.ms))
		}
	}
	return out
}

// lrcStarts 是各次取词请求的「歌@发起时刻」。
func lrcStarts(r *replay) []string {
	out := []string{}
	for _, c := range reqs(r, "lrc", "") {
		out = append(out, fmt.Sprintf("%s@%d", c.song, c.at))
	}
	return out
}

// TestReplaySongMidWaitBackToClaimed 回放 v20.05 等 songMid 途中切回已认领的歌（#267）。拍长 100 ms；A 在 0 ms 认领（songmid
// 就绪，取词 300 ms），B、C 的 songmid 自 idsAt 起才读得到（0 即一直读不到）；换歌后读数自 0 起走，不算进度没换过来。
// 等窗 midWaitWindow 为 500 ms。
//
// 正例：500 ms 换到 B 开窗（截止 1000 ms），700 ms 切回 A，这次等待作废；再切到 B 时重新开窗，开窗那一拍与窗内各拍不认领、
// 没有事件；songmid 在窗内读到即带编号认领、当拍发起取词，读不到即等满一窗认领、打一条 Warn：
//   - 期满之后（1500 ms）再切到 B、songmid 自 1700 ms 起读得到：1700 ms 认领，没有 Warn，B 的取词在 1700 ms 发起；
//   - 期满之后再切到 B、songmid 一直读不到：2000 ms 认领，Warn 恰一条、在 2000 ms；
//   - 期满之前（800 ms）再切到 B、songmid 一直读不到：1300 ms 认领，Warn 恰一条、在 1300 ms。
//
// 反例：
//   - 不切回：500 ms 换到 B 之后一直是 B，1000 ms 认领（等满一窗）：已认领的歌的各拍都清登记，不改变等窗；
//   - 切回 A 之后（1500 ms）换到不同名的 C：闸门按歌名重新开窗，2000 ms 认领 C；
//   - 等待中读到 QQ 的窗口占位串（600、700 ms，不是切回已认领的歌）：等窗不重开，800 ms 回到 B 仍在 1000 ms 认领。
//
// 变异自证（实测）：qqmusic.go 里切回已认领的歌时不清 midWait（删去 else if meta.Name == lastName 一支的 midWait.reset()，即
// #267 修正之前的写法）：三条正例红——两例「期满之后」在 1500 ms 那一拍不带编号认领 B 并打 Warn（songmid 在新窗内读到的那例，
// B 的取词改由补取在 2000 ms 发起），「期满之前」在 1000 ms 认领 B 并打 Warn（只等了 200 ms）；三条反例绿。这一支改成不论歌名、
// 凡未进换歌分支的拍都清（else 一支）：「等待中读到占位串」红（800 ms 重新开窗，1300 ms 才认领），其余绿。
func TestReplaySongMidWaitBackToClaimed(t *testing.T) {
	needAsyncFetch(t)
	cases := []struct {
		name   string
		idsAt  int // B 的 songmid 自何时读得到
		segs   []seg
		quiet  []int // 没有事件的拍
		claims []string
		warns  []int
		lrc    []string
	}{
		{"期满之后再切到同名歌、songmid 在新窗内读到", 1700,
			[]seg{{0, "A", 0, true}, {500, "B", 0, true}, {700, "A", 700, true}, {1500, "B", 0, true}},
			[]int{500, 600, 1500, 1600}, []string{"A@0", "B@1700"}, []int{}, []string{"A@0", "B@1700"}},
		{"期满之后再切到同名歌、songmid 一直读不到", 0,
			[]seg{{0, "A", 0, true}, {500, "B", 0, true}, {700, "A", 700, true}, {1500, "B", 0, true}},
			[]int{500, 600, 1500, 1600, 1700, 1800, 1900}, []string{"A@0", "B@2000"}, []int{2000}, []string{"A@0"}},
		{"期满之前再切到同名歌", 0,
			[]seg{{0, "A", 0, true}, {500, "B", 0, true}, {700, "A", 700, true}, {800, "B", 0, true}},
			[]int{500, 600, 800, 900, 1000, 1100, 1200}, []string{"A@0", "B@1300"}, []int{1300}, []string{"A@0"}},
		{"反例：不切回，等满一窗", 0,
			[]seg{{0, "A", 0, true}, {500, "B", 0, true}},
			[]int{500, 600, 700, 800, 900}, []string{"A@0", "B@1000"}, []int{1000}, []string{"A@0"}},
		{"反例：切回之后换到不同名的歌", 0,
			[]seg{{0, "A", 0, true}, {500, "B", 0, true}, {700, "A", 700, true}, {1500, "C", 0, true}},
			[]int{500, 600, 1500, 1600, 1700, 1800, 1900}, []string{"A@0", "C@2000"}, []int{2000}, []string{"A@0"}},
		{"反例：等待中读到占位串，等窗不重开", 0,
			[]seg{{0, "A", 0, true}, {500, "B", 0, true}, {600, "QQ音乐 听我想听", 100, true}, {800, "B", 300, true}},
			[]int{500, 800, 900}, []string{"A@0", "B@1000"}, []int{1000}, []string{"A@0"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			songs := midWaitSongs(300, c.idsAt)
			songs["C"] = replaySong{durMs: 190000, singer: "S", pending: true, smid: "003C", tries: []replayTry{{lines: linesC, fetchMs: 300, coverMs: 50}}}
			r := newReplay(t, 0, songs)
			r.usesSongMid = true
			r.run(0, 2500, 100, segs(c.segs...))

			for _, ms := range c.quiet {
				expectTick(t, r, ms, "")
			}
			if got := claimsOf(r); !slices.Equal(got, c.claims) {
				t.Errorf("认领 %v，期望 %v\n全部：%s", got, c.claims, r.shapeAll())
			}
			if got := songMidWarns(r); !slices.Equal(got, c.warns) {
				t.Errorf("等 songMid 的 Warn 在 %v，期望 %v", got, c.warns)
			}
			if got := lrcStarts(r); !slices.Equal(got, c.lrc) {
				t.Errorf("取词请求 %v，期望 %v", got, c.lrc)
			}
		})
	}
}
