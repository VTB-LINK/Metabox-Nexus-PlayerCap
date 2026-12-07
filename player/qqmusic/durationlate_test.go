package qqmusic

// 本文件是 #277（本首总时长晚到时补上，doc/design/qqmusic-duration-277-design.md）的会话级用例：读数的时长由回放夹具的
// durAt 按时刻覆盖。除另注：拍长 100 ms，读数随墙钟每拍前进 100 ms，歌手 S；编号就绪的歌取词、取封面都即刻返回，结果在认领后
// 一拍（100 ms）落地；随歌词发出的位置即该拍的读数。

import (
	"fmt"
	"reflect"
	"slices"
	"testing"

	"Metabox-Nexus-PlayerCap/player"
)

// allLyricsOf 返回认领 song 之后发出的 all_lyrics 事件，依发出先后。
func allLyricsOf(r *replay, song string) []replayEvent {
	var out []replayEvent
	for _, e := range r.allEvents() {
		if e.typ == "all_lyrics" && e.song == song {
			out = append(out, e)
		}
	}
	return out
}

// dlAlls 返回全部 all_lyrics，依发出先后（不论记在哪首名下：通道满时认领拍的 status_update 被丢，其后的事件仍记在上一首名下）。
func dlAlls(r *replay) []replayEvent {
	var out []replayEvent
	for _, e := range r.allEvents() {
		if e.typ == "all_lyrics" {
			out = append(out, e)
		}
	}
	return out
}

// dlSteps 给出歌 name 的时长读数：dlSteps(name, t₁, v₁, t₂, v₂, …) 即自 tᵢ 毫秒起（含）读到 vᵢ 毫秒；t₁ 之前与别的歌名不覆盖
// （取 songs 的 durMs）。
func dlSteps(name string, kv ...int) func(int, string) (uint32, bool) {
	return func(ms int, n string) (uint32, bool) {
		v := -1
		for i := 0; i+1 < len(kv); i += 2 {
			if kv[i] <= ms {
				v = kv[i+1]
			}
		}
		if n != name || v < 0 {
			return 0, false
		}
		return uint32(v), true
	}
}

// dlSong 是编号就绪、换歌时时长读到 0 的一首（QQ 自身下载的本地文件：取词在认领拍发起，落地带回 0）：取词即刻返回 lines
// （nil 即纯音乐、没有提示）。
func dlSong(lines []lyricLine) replaySong { return replaySong{singer: "S", lyrics: lines} }

// dlHint 是 QQ 的纯音乐提示（一行）：取词返回它即带提示的无歌词结论。
var dlHint = []lyricLine{{Text: qqPureHintText}}

// dlLocalF 给 r 接上有本地关联 F 的读取者（同 asynclanding_test.go 的 S22）：占用查询阻塞到 250 ms，300 ms 那一拍发出 F 的两行。
func dlLocalF(r *replay) {
	e := widEnv(widItemF)
	var g gate
	e.beforeStart = g.arm
	e.rm.fn = func(paths []string) ([]uint32, error) {
		g.wait()
		return openBy([]string{widF}, testQQPID)(paths)
	}
	r.reader = e
	r.at(250, g.release)
}

// progressOf 是事件载荷里的进度；载荷不带进度的为假。
func progressOf(e replayEvent) (float32, bool) {
	switch d := e.data.(type) {
	case *player.AllLyricsData:
		return d.Progress, true
	case *player.LyricUpdate:
		return d.Progress, true
	case *player.PlaybackTimeInfo:
		return d.Progress, true
	}
	return 0, false
}

// dlExpectAll 核对一条 all_lyrics：在 ms 那一拍、标题 title、count 行、时长 dur、位置 pos（为负不查），进度按 dur 由位置算出。
func dlExpectAll(t *testing.T, e replayEvent, ms int, title string, count int, dur, pos float32) {
	t.Helper()
	d, ok := e.data.(*player.AllLyricsData)
	if !ok {
		t.Errorf("%v 不是 all_lyrics", e)
		return
	}
	if e.ms != ms || d.Title != title || d.Count != count || !approx(d.Duration, dur) || (pos >= 0 && !approx(d.Position, pos)) ||
		!approx(d.Progress, player.ClampProgress(d.Position, dur)) {
		t.Errorf("all_lyrics 在 %dms：「%s」、%d 行、时长 %v、位置 %v、进度 %v；期望 %dms、「%s」、%d 行、时长 %v、位置 %v、进度按该时长",
			e.ms, d.Title, d.Count, d.Duration, d.Position, d.Progress, ms, title, count, dur, pos)
	}
}

// dlExpectProgress 核对不早于 ms 那一拍的 typs 各类事件：每类至少一条，进度都按时长 dur 由位置算出。
func dlExpectProgress(t *testing.T, r *replay, ms int, dur float32, typs ...string) {
	t.Helper()
	seen := map[string]int{}
	for _, e := range r.allEvents() {
		if e.ms < ms || !slices.Contains(typs, e.typ) {
			continue
		}
		seen[e.typ]++
		if p, ok := progressOf(e); !ok || !approx(p, player.ClampProgress(e.pos, dur)) {
			t.Errorf("%v 的进度 %v，期望按时长 %v 算出 %v", e, p, dur, player.ClampProgress(e.pos, dur))
		}
	}
	for _, typ := range typs {
		if seen[typ] == 0 {
			t.Errorf("%dms 起没有 %s，无从核对进度；全部：%s", ms, typ, r.shapeAll())
		}
	}
}

// dlTick 返回 ms 那一拍的四类事件（all_lyrics、lyric_update、playback_pause、playback_resume）。
func dlTick(r *replay, ms int) []replayEvent {
	var out []replayEvent
	for _, e := range r.events() {
		if e.ms == ms {
			out = append(out, e)
		}
	}
	return out
}

// dlNoLyricsUpdates 返回 index:-1 的 lyric_update。
func dlNoLyricsUpdates(r *replay) []replayEvent {
	var out []replayEvent
	for _, e := range r.allEvents() {
		if e.typ == "lyric_update" && e.idx == -1 {
			out = append(out, e)
		}
	}
	return out
}

// TestDurLateLandingAdoptsWhenZero（设计 §4.2）：认领拍读到时长 0，编号 600 ms 才落位，1000 ms 那一拍发起补取时读数为
// 180 s。落地的 all_lyrics 带 180 s：本首时长仍为 0，采用发起时记下的时长。现行亦如此，回归用例。
func TestDurLateLandingAdoptsWhenZero(t *testing.T) {
	needAsyncFetch(t)
	r := newReplay(t, 0, map[string]replaySong{"P": {durMs: 0, pending: true, idsAt: 600, lyrics: linesAt(0, 1)}})
	r.durAt = func(ms int, name string) (uint32, bool) {
		if name == "P" && ms >= 1000 {
			return 180000, true
		}
		return 0, false
	}
	r.run(0, 2000, 100, steady("P"))

	if got := startsOf(reqs(r, "lrc", "")); !slices.Equal(got, []int{1000}) {
		t.Fatalf("取词在 %v，期望只在 1000ms 发起补取", got)
	}
	all := allLyricsOf(r, "P")
	if len(all) != 2 {
		t.Fatalf("P 的 all_lyrics %d 条，期望 2 条（认领拍的空的与落地的）；全部：%s", len(all), r.shapeAll())
	}
	if d := all[0].data.(*player.AllLyricsData); all[0].ms != 0 || d.Duration != 0 || d.Count != 0 {
		t.Errorf("认领拍的 all_lyrics %v：时长 %v、%d 行，期望 0ms、时长 0、0 行", all[0], d.Duration, d.Count)
	}
	if d := all[1].data.(*player.AllLyricsData); all[1].ms != 1100 || d.Duration != 180 || d.Count != 2 {
		t.Errorf("落地的 all_lyrics %v：时长 %v、%d 行，期望 1100ms、时长 180、2 行", all[1], d.Duration, d.Count)
	}
}

// TestDurLateLandingKeepsKnownNonzero（设计 §4.2、§5「认领拍读到非 0 时长，落地带回另一个非 0 值：不改写」）：认领拍读到
// 200 s，编号 600 ms 才落位；补取发起之前（500 ms 起）读数改为 201 s，1000 ms 发起的补取记下 201 s。落地的 all_lyrics 仍带
// 200 s，本首只有认领拍与落地两条 all_lyrics。
func TestDurLateLandingKeepsKnownNonzero(t *testing.T) {
	needAsyncFetch(t)
	r := newReplay(t, 0, map[string]replaySong{"P": {durMs: 200000, pending: true, idsAt: 600, lyrics: linesAt(0, 1)}})
	r.durAt = func(ms int, name string) (uint32, bool) {
		if name == "P" && ms >= 500 {
			return 201000, true
		}
		return 0, false
	}
	r.run(0, 2000, 100, steady("P"))

	if got := startsOf(reqs(r, "lrc", "")); !slices.Equal(got, []int{1000}) {
		t.Fatalf("取词在 %v，期望只在 1000ms 发起补取", got)
	}
	all := allLyricsOf(r, "P")
	if len(all) != 2 {
		t.Fatalf("P 的 all_lyrics %d 条，期望 2 条（认领拍的空的与落地的）；全部：%s", len(all), r.shapeAll())
	}
	if d := all[0].data.(*player.AllLyricsData); all[0].ms != 0 || d.Duration != 200 || d.Count != 0 {
		t.Errorf("认领拍的 all_lyrics %v：时长 %v、%d 行，期望 0ms、时长 200、0 行", all[0], d.Duration, d.Count)
	}
	if d := all[1].data.(*player.AllLyricsData); all[1].ms != 1100 || d.Duration != 200 || d.Count != 2 {
		t.Errorf("落地的 all_lyrics %v：时长 %v、%d 行，期望 1100ms、时长 200、2 行", all[1], d.Duration, d.Count)
	}
}

// TestDurLateLandingZeroKeepsKnown（设计 §4.2、§5「已有非 0 时长后读数变回 0：不改、不发」）：认领拍读到 200 s、编号就绪，
// 认领拍即发起取词；此后各拍读数为 0。落地（100 ms）的 all_lyrics 带 200 s，本首只有认领拍与落地两条 all_lyrics。
func TestDurLateLandingZeroKeepsKnown(t *testing.T) {
	needAsyncFetch(t)
	r := newReplay(t, 0, map[string]replaySong{"A": {durMs: 200000, lyrics: linesAt(0, 1)}})
	r.durAt = func(ms int, name string) (uint32, bool) {
		if name == "A" && ms > 0 {
			return 0, true
		}
		return 0, false
	}
	r.run(0, 1000, 100, steady("A"))

	if got := startsOf(reqs(r, "lrc", "")); !slices.Equal(got, []int{0}) {
		t.Fatalf("取词在 %v，期望只在认领拍 0ms 发起", got)
	}
	all := allLyricsOf(r, "A")
	if len(all) != 2 {
		t.Fatalf("A 的 all_lyrics %d 条，期望 2 条（认领拍的空的与落地的）；全部：%s", len(all), r.shapeAll())
	}
	if d := all[1].data.(*player.AllLyricsData); all[1].ms != 100 || d.Duration != 200 || d.Count != 2 {
		t.Errorf("落地的 all_lyrics %v：时长 %v、%d 行，期望 100ms、时长 200、2 行", all[1], d.Duration, d.Count)
	}
}

// TestDurLateNoFillOnPlaceholderTick（设计 §5 第 1 条，S33）：L 认领拍与落地都带时长 0；300、400 ms 两拍的歌名为空、为「QQ音乐」或
// 「QQ音乐 听我想听」，读到 180 s：不补、不发。500 ms 歌名回到 L、读到 179 s：补读并补发，时长取 179 s（不是占位拍的 180 s）。
// 反例：补读不比歌名（只看 lastName != ""）时 300 ms 即按 180 s 补发。
func TestDurLateNoFillOnPlaceholderTick(t *testing.T) {
	needAsyncFetch(t)
	for _, ph := range []string{"", "QQ音乐", "QQ音乐 听我想听"} {
		t.Run(fmt.Sprintf("%q", ph), func(t *testing.T) {
			r := newReplay(t, 0, map[string]replaySong{"L": dlSong(linesAt(0, 1))})
			r.durAt = func(ms int, name string) (uint32, bool) {
				switch {
				case name == ph:
					return 180000, true
				case name == "L" && ms >= 500:
					return 179000, true
				}
				return 0, false
			}
			r.run(0, 1500, 100, func(ms int) (string, uint32) {
				if ms >= 300 && ms < 500 {
					return ph, uint32(ms)
				}
				return "L", uint32(ms)
			})

			all := dlAlls(r)
			if len(all) != 3 {
				t.Fatalf("all_lyrics %v，期望 3 条（认领、落地、500ms 补发）；全部：%s", all, r.shapeAll())
			}
			dlExpectAll(t, all[0], 0, "L - S", 0, 0, 0)
			dlExpectAll(t, all[1], 100, "L - S", 2, 0, 0.1)
			dlExpectAll(t, all[2], 500, "L - S", 2, 179, 0.5)
		})
	}
}

// TestDurLateNoFillOnTransitionTick（设计 §5 第 2 条）：A 在 0 ms 认领（时长 0），3000 ms 起歌名换成 B 而读数仍接着 A 走（等进度
// 换过来，不认领），B 的各拍读到 180 s；等窗 2 s 用尽，5000 ms 认领 B。等待期间不按 B 的读数给 A 补时长、不发 all_lyrics；A 的
// all_lyrics 都带 0，B 的认领拍与落地带 180 s。
func TestDurLateNoFillOnTransitionTick(t *testing.T) {
	needAsyncFetch(t)
	r := newReplay(t, 0, map[string]replaySong{"A": dlSong(linesAt(0, 1)), "B": dlSong(linesAt(0, 1))})
	r.durAt = dlSteps("B", 0, 180000)
	r.run(0, 6000, 100, segs(seg{0, "A", 0, true}, seg{3000, "B", 3000, true}))

	all := dlAlls(r)
	if len(all) != 4 {
		t.Fatalf("all_lyrics %v，期望 4 条（A 的认领与落地、B 的认领与落地）；全部：%s", all, r.shapeAll())
	}
	dlExpectAll(t, all[0], 0, "A - S", 0, 0, 0)
	dlExpectAll(t, all[1], 100, "A - S", 2, 0, 0.1)
	dlExpectAll(t, all[2], 5000, "B - S", 0, 180, 5)
	dlExpectAll(t, all[3], 5100, "B - S", 2, 180, 5.1)
}

// TestDurLateNoFillBeforeClaim（设计 §5 第 3 条）：会话开头歌名一直为空（0～900 ms）或为「QQ音乐」（1000 ms 起），从未认领，各拍读到
// 180 s：不补、不发歌词事件。反例：歌名为空的拍与 lastName（空）相等，补读的条件少了 lastName != "" 即在此补上并补发。
func TestDurLateNoFillBeforeClaim(t *testing.T) {
	needAsyncFetch(t)
	r := newReplay(t, 0, map[string]replaySong{})
	r.durAt = func(int, string) (uint32, bool) { return 180000, true }
	r.run(0, 2000, 100, func(ms int) (string, uint32) {
		if ms < 1000 {
			return "", uint32(ms)
		}
		return "QQ音乐", uint32(ms)
	})

	evs := r.allEvents()
	if len(evs) == 0 {
		t.Fatal("没有任何事件：会话没有跑起来（应有无歌的 status_update 与 clear_song_data）")
	}
	for _, e := range evs {
		if e.typ == "all_lyrics" || e.typ == "lyric_update" {
			t.Errorf("%v：从未认领，不应发歌词事件", e)
		}
	}
}

// TestDurLateNoChaseAfterKnown（设计 §5 第 4 条、§2 非目标第 1 条）：L 在 500 ms 补上 180 s 并补发；1000 ms 起读数变 181 s、1500 ms
// 起变回 0：不改、不发。此后 lyric_update 与 position_sample（5000 ms）的进度都按 180 s 算。
func TestDurLateNoChaseAfterKnown(t *testing.T) {
	needAsyncFetch(t)
	r := newReplay(t, 0, map[string]replaySong{"L": dlSong(linesAt(0, 1, 2, 3, 4))})
	r.durAt = dlSteps("L", 500, 180000, 1000, 181000, 1500, 0)
	r.run(0, 5500, 100, steady("L"))

	all := dlAlls(r)
	if len(all) != 3 {
		t.Fatalf("all_lyrics %v，期望 3 条（认领、落地、500ms 补发）；全部：%s", all, r.shapeAll())
	}
	dlExpectAll(t, all[1], 100, "L - S", 5, 0, 0.1)
	dlExpectAll(t, all[2], 500, "L - S", 5, 180, 0.5)
	dlExpectProgress(t, r, 500, 180, "lyric_update", "position_sample")
}

// TestDurLateLandingZeroAfterFill（设计 §5 第 5 条）：编号就绪的「匹配名」认领拍读到时长 0，认领尝试的取词 1000 ms 才返回（发起时
// o.durMs 为 0）；读取者 300 ms 发出本地关联 F 的两行（时长 0），500 ms 读到 180 s 即补读并照 F 补发。1000 ms 结果落地：显示的
// 那份不变、非空，时长不变回 0，不因时长多发。全程 all_lyrics 恰三条：认领拍的空的、300 ms 的 F、500 ms 补发的 F（180 s）。
func TestDurLateLandingZeroAfterFill(t *testing.T) {
	needAsyncFetch(t)
	r := newReplay(t, 0, map[string]replaySong{widMatch: {singer: "S", sid: widID, smid: widMid,
		tries: []replayTry{{lines: linesA, fetchMs: 1000, coverMs: 50, albumMid: "AM"}}}})
	dlLocalF(r)
	r.durAt = dlSteps(widMatch, 500, 180000)
	r.run(0, 2000, 100, steady(widMatch))

	if lrc := reqs(r, "lrc", ""); len(lrc) != 1 || lrc[0].at != 0 || lrc[0].end != 1000 {
		t.Fatalf("取词请求 %+v，期望恰一次、0ms 发起、1000ms 返回", lrc)
	}
	title := widMatch + " - S"
	all := dlAlls(r)
	if len(all) != 3 {
		t.Fatalf("all_lyrics %v，期望 3 条（认领、300ms 的 F、500ms 补发的 F）；全部：%s", all, r.shapeAll())
	}
	dlExpectAll(t, all[0], 0, title, 0, 0, 0)
	dlExpectAll(t, all[1], 300, title, 2, 0, 0.3)
	dlExpectAll(t, all[2], 500, title, 2, 180, 0.5)
	for _, e := range all[1:] {
		if got := lyricsLines(e); !slices.Equal(got, widLines) {
			t.Errorf("%v 的行 %q，期望 F 的 %q", e, got, widLines)
		}
	}
	dlExpectProgress(t, r, 500, 180, "lyric_update")
}

// TestDurLateLandingNonzeroAfterFill（设计 §5 第 6 条）：300 ms（或 400 ms）补上 180 s，编号 600 ms 才落位，1000 ms 发起补取时读数为
// 181 s（800 ms 起），1100 ms 落地。时长仍为 180 s：
//   - 歌词有变化（在线的歌，此前显示为空、无结论）：落地照常发，带 180 s；本首 all_lyrics 恰两条。
//   - 歌词不变（本地关联 F 300 ms 已显示，400 ms 补读即照 F 补发）：落地不因时长差异重发，本首 all_lyrics 恰三条、1000 ms 起没有。
func TestDurLateLandingNonzeroAfterFill(t *testing.T) {
	needAsyncFetch(t)
	t.Run("歌词有变化", func(t *testing.T) {
		r := newReplay(t, 0, map[string]replaySong{"P": {singer: "S", pending: true, idsAt: 600, lyrics: linesAt(0, 1)}})
		r.durAt = dlSteps("P", 300, 180000, 800, 181000)
		r.run(0, 2000, 100, steady("P"))

		if got := startsOf(reqs(r, "lrc", "")); !slices.Equal(got, []int{1000}) {
			t.Fatalf("取词在 %v，期望只在 1000ms 发起补取", got)
		}
		all := dlAlls(r)
		if len(all) != 2 {
			t.Fatalf("all_lyrics %v，期望 2 条（认领、落地）；全部：%s", all, r.shapeAll())
		}
		dlExpectAll(t, all[0], 0, "P - S", 0, 0, 0)
		dlExpectAll(t, all[1], 1100, "P - S", 2, 180, 1.1)
	})
	t.Run("歌词不变", func(t *testing.T) {
		r := newReplay(t, 0, map[string]replaySong{widMatch: {singer: "S", sid: widID, smid: widMid, pending: true, idsAt: 600,
			tries: []replayTry{{lines: linesA}}}})
		dlLocalF(r)
		r.durAt = dlSteps(widMatch, 400, 180000, 800, 181000)
		r.run(0, 2000, 100, steady(widMatch))

		if got := startsOf(reqs(r, "lrc", "")); !slices.Equal(got, []int{1000}) {
			t.Fatalf("取词在 %v，期望只在 1000ms 发起补取", got)
		}
		title := widMatch + " - S"
		all := dlAlls(r)
		if len(all) != 3 {
			t.Fatalf("all_lyrics %v，期望 3 条（认领、300ms 的 F、400ms 补发的 F）；全部：%s", all, r.shapeAll())
		}
		dlExpectAll(t, all[1], 300, title, 2, 0, 0.3)
		dlExpectAll(t, all[2], 400, title, 2, 180, 0.4)
		if got := lyricsLines(all[2]); !slices.Equal(got, widLines) {
			t.Errorf("补发的行 %q，期望 F 的 %q", got, widLines)
		}
	})
}

// TestDurLateTryEmitFailRetries（设计 §5 第 8 条）：L 在 500 ms 补读到 180 s，此时事件通道已满（450 ms 填满），补发入队失败；550 ms
// 空出一格，750 ms 通道恢复。
//   - 有歌词：600 ms 那一拍向前拖到 30 s，拍内先发的 playback_resume 占了空出的一格，进度已按 180 s 算（30/180），随后的补发仍入队
//     失败；800 ms 那一拍补发恰一次（180 s、位置 30.2），随后重新宣告当前行，lyric_update 的进度按 180 s。
//   - 带提示的纯音乐结论：600 ms 那一拍补发的一对只有 all_lyrics 占到空出的一格、index:-1 入队失败，待发不清；800 ms 整组再发，
//     450 ms 起记下的依次为 600 ms 的 all_lyrics、800 ms 的 all_lyrics 与带提示的 index:-1（都按 180 s），服务端最后收到的仍是
//     all_lyrics 紧跟 index:-1。
//
// 夹具所限：同一拍里补发先于行匹配，通道满时其后的 lyric_update 一并丢弃，无从记下；改以拍内先于补发的 playback_resume 看失败
// 期间的进度。
func TestDurLateTryEmitFailRetries(t *testing.T) {
	needAsyncFetch(t)
	t.Run("有歌词", func(t *testing.T) {
		r := newReplay(t, 0, map[string]replaySong{"L": dlSong(linesAt(0, 1))})
		r.durAt = dlSteps("L", 500, 180000)
		r.run(0, 1500, 100, segs(seg{0, "L", 0, true}, seg{600, "L", 30000, true}))
		r.fillEventCh(450)
		r.at(550, func() { <-r.p.EventCh })
		r.unfillEventCh(750)

		all := dlAlls(r)
		if len(all) != 3 {
			t.Fatalf("all_lyrics %v，期望 3 条（认领、落地、800ms 补发）；全部：%s", all, r.shapeAll())
		}
		dlExpectAll(t, all[2], 800, "L - S", 2, 180, 30.2)
		var resumes []replayEvent
		for _, e := range r.allEvents() {
			if e.typ == "playback_resume" {
				resumes = append(resumes, e)
			}
		}
		if len(resumes) != 1 || !approx(resumes[0].pos, 30) {
			t.Fatalf("playback_resume %v，期望恰一条、位置 30", resumes)
		}
		if p, _ := progressOf(resumes[0]); !approx(p, 30.0/180) {
			t.Errorf("补发失败期间的 playback_resume 进度 %v，期望按 180 s 算出 %v", p, float32(30.0/180))
		}
		if got := shapeOf(dlTick(r, 800)); got != "all lu1" {
			t.Errorf("800ms 那一拍 %q，期望 all lu1（补发之后重新宣告当前行）", got)
		}
		dlExpectProgress(t, r, 800, 180, "lyric_update")
	})
	t.Run("带提示的纯音乐结论", func(t *testing.T) {
		r := newReplay(t, 0, map[string]replaySong{"L": dlSong(dlHint)})
		r.durAt = dlSteps("L", 500, 180000)
		r.run(0, 1500, 100, steady("L"))
		r.fillEventCh(450)
		r.at(550, func() { <-r.p.EventCh })
		r.unfillEventCh(750)

		var after []replayEvent
		for _, e := range r.events() {
			if e.at >= 450 {
				after = append(after, e)
			}
		}
		if got := shapeOf(after); got != "all all lu-1" {
			t.Fatalf("450ms 起记下的歌词事件 %q，期望 all all lu-1；明细：%v", got, after)
		}
		dlExpectAll(t, after[0], after[0].ms, "L - S", 0, 180, 0.6)
		dlExpectAll(t, after[1], 800, "L - S", 0, 180, 0.8)
		if d := after[2].data.(*player.LyricUpdate); after[2].ms != 800 || d.Text != qqPureHintText || !approx(d.Progress, 0.8/180) {
			t.Errorf("%v：提示 %q、进度 %v，期望 800ms、%q、%v", after[2], d.Text, d.Progress, qqPureHintText, float32(0.8/180))
		}
	})
}

// TestDurLatePausedResendRepauses（设计 §5 第 9 条）：L 在 300 ms 按标志暂停（读数停在 300），600 ms 读到 180 s：该拍依次为补发的
// all_lyrics（180 s、位置 0.3）、在同一位置补发的 playback_pause（进度按 180 s）与重新宣告当前行的 lyric_update。
func TestDurLatePausedResendRepauses(t *testing.T) {
	needAsyncFetch(t)
	r := newReplay(t, 0, map[string]replaySong{"L": dlSong(linesAt(0, 1))})
	playing, paused := flagged(r)
	r.stateAt = flags(0, playing, 300, paused)
	r.durAt = dlSteps("L", 600, 180000)
	r.run(0, 1200, 100, segs(seg{0, "L", 0, true}, seg{300, "L", 300, false}))

	evs := dlTick(r, 600)
	if got := shapeOf(evs); got != "all pause lu0" {
		t.Fatalf("600ms 那一拍 %q，期望 all pause lu0；全部：%s", got, r.shapeAll())
	}
	dlExpectAll(t, evs[0], 600, "L - S", 2, 180, 0.3)
	if p, _ := progressOf(evs[1]); !approx(evs[1].pos, 0.3) || !approx(p, 0.3/180) {
		t.Errorf("补发之后的 playback_pause %v、进度 %v，期望位置 0.3、进度 %v", evs[1], p, float32(0.3/180))
	}
	if got := shapeOf(dlTick(r, 300)); got != "pause" {
		t.Errorf("300ms 那一拍 %q，期望 pause", got)
	}
}

// TestDurLatePausedPartialResendRepauses（设计 §4.1、§5 第 8、9 条的组合）：带提示的纯音乐结论 L 在 300 ms 按标志暂停（读数停在 300）；
// 450 ms 事件通道填满，550 ms 空出一格，600 ms 读到 180 s：补发的一对只有 all_lyrics 入队，index:-1 与随后补发的 playback_pause
// 入队失败，暂停补发登记为待再试、待发不清。650 ms 再空出一格：700 ms 那一拍先再试 playback_pause 占到这一格，补发的 all_lyrics
// 入队失败、什么也不改。750 ms 通道恢复，800 ms 整组补发成功，其后补发 playback_pause。450 ms 起记下的依次为
// all pause all lu-1 pause：每条入队的 all_lyrics 之后都有同一位置（0.3）的 playback_pause，进度按 180 s。
// 反例：all_lyrics 入队而 index:-1 失败时不补发也不登记暂停，700 ms 那一格被再发的 all_lyrics 占去，暂停画面在整组补发成功之前
// 随 all_lyrics 往前插值。
func TestDurLatePausedPartialResendRepauses(t *testing.T) {
	needAsyncFetch(t)
	r := newReplay(t, 0, map[string]replaySong{"L": dlSong(dlHint)})
	playing, paused := flagged(r)
	r.stateAt = flags(0, playing, 300, paused)
	r.durAt = dlSteps("L", 600, 180000)
	r.run(0, 1200, 100, segs(seg{0, "L", 0, true}, seg{300, "L", 300, false}))
	r.fillEventCh(450)
	r.at(550, func() { <-r.p.EventCh })
	r.at(650, func() { <-r.p.EventCh })
	r.unfillEventCh(750)

	var after []replayEvent
	for _, e := range r.events() {
		if e.at >= 450 {
			after = append(after, e)
		}
	}
	if got := shapeOf(after); got != "all pause all lu-1 pause" {
		t.Fatalf("450ms 起记下的事件 %q，期望 all pause all lu-1 pause；明细：%v", got, after)
	}
	dlExpectAll(t, after[0], after[0].ms, "L - S", 0, 180, 0.3)
	dlExpectAll(t, after[2], 800, "L - S", 0, 180, 0.3)
	if d := after[3].data.(*player.LyricUpdate); after[3].ms != 800 || d.Text != qqPureHintText {
		t.Errorf("%v：提示 %q，期望 800ms、%q", after[3], d.Text, qqPureHintText)
	}
	for _, e := range []replayEvent{after[1], after[4]} {
		if p, _ := progressOf(e); !approx(e.pos, 0.3) || !approx(p, 0.3/180) {
			t.Errorf("%v 的进度 %v，期望位置 0.3、进度 %v", e, p, float32(0.3/180))
		}
	}
	if after[4].ms != 800 {
		t.Errorf("整组补发之后的 playback_pause 在 %dms，期望 800ms", after[4].ms)
	}
}

// TestDurLateResendSameShape（设计 §5 第 10 条）：补发与本首最近一次发出的 all_lyrics 同形，只有时长、位置、进度不同。
//   - 有歌词：100 ms 落地两行（时长 0），500 ms 补发同样两行、标题与行数相同，随后重新宣告当前行。
//   - 带提示的纯音乐结论：100 ms 落地 count 0 的 all_lyrics 与带提示的 index:-1，500 ms 补发同样一对，index:-1 带同一提示、
//     位置与进度同补发的 all_lyrics。
func TestDurLateResendSameShape(t *testing.T) {
	needAsyncFetch(t)
	for _, c := range []struct {
		name  string
		lines []lyricLine
		count int
		shape string
	}{
		{"有歌词", linesAt(0, 1), 2, "all lu0"},
		{"带提示的纯音乐结论", dlHint, 0, "all lu-1"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newReplay(t, 0, map[string]replaySong{"L": dlSong(c.lines)})
			r.durAt = dlSteps("L", 500, 180000)
			r.run(0, 1000, 100, steady("L"))

			all := dlAlls(r)
			if len(all) != 3 {
				t.Fatalf("all_lyrics %v，期望 3 条（认领、落地、500ms 补发）；全部：%s", all, r.shapeAll())
			}
			dlExpectAll(t, all[1], 100, "L - S", c.count, 0, 0.1)
			dlExpectAll(t, all[2], 500, "L - S", c.count, 180, 0.5)
			if l, re := all[1].data.(*player.AllLyricsData), all[2].data.(*player.AllLyricsData); !reflect.DeepEqual(l.Lyrics, re.Lyrics) {
				t.Errorf("补发的行 %+v，期望与落地的 %+v 相同", re.Lyrics, l.Lyrics)
			}
			for _, ms := range []int{100, 500} {
				if got := shapeOf(dlTick(r, ms)); got != c.shape {
					t.Errorf("%dms 那一拍 %q，期望 %q", ms, got, c.shape)
				}
			}
			lus := dlNoLyricsUpdates(r)
			if c.count > 0 {
				if len(lus) != 0 {
					t.Errorf("index:-1 %v，有歌词时期望没有", lus)
				}
				return
			}
			if len(lus) != 2 || lus[0].ms != 100 || lus[1].ms != 500 {
				t.Fatalf("index:-1 %v，期望 100ms、500ms 各一条", lus)
			}
			for _, e := range lus {
				if d := e.data.(*player.LyricUpdate); d.Text != qqPureHintText {
					t.Errorf("%v 的提示 %q，期望 %q", e, d.Text, qqPureHintText)
				}
			}
			if d := lus[1].data.(*player.LyricUpdate); !approx(d.Position, 0.5) || !approx(d.Progress, 0.5/180) {
				t.Errorf("补发的 index:-1 位置 %v、进度 %v，期望 0.5、%v", d.Position, d.Progress, float32(0.5/180))
			}
		})
	}
}

// TestDurLateWaitingSilentThenLanding（设计 §5 第 11 条）：显示为空且无结论时补读到 180 s，不发事件；随后经 showLyrics 发出的
// all_lyrics 带上 180 s，此后不再补发。
//   - 取词落地：P 的编号 600 ms 才落位，300 ms 补读，1000 ms 发起补取、1100 ms 落地。本首 all_lyrics 恰两条。
//   - 关联结果：「匹配名」编号就绪、在线取词 1000 ms 才返回，200 ms 补读，300 ms 读取者发出 F；1000 ms 在线落地不重发。本首
//     all_lyrics 恰两条。
//   - 首轮本地认定未完（#248）：「匹配名」的关联表有本地条目 F，读取者 1 s 内不给结论；在线取词 300 ms 返回 0 行（取词已了结，
//     lyricsPending 为假），500 ms 补读时仍在等首轮认定：不补发；1.0 s 到期那一拍（不晚于 1.1 s）发出的无歌词结论带 180 s。本首
//     all_lyrics 恰两条，index:-1 恰一条。
func TestDurLateWaitingSilentThenLanding(t *testing.T) {
	needAsyncFetch(t)
	t.Run("取词落地", func(t *testing.T) {
		r := newReplay(t, 0, map[string]replaySong{"P": {singer: "S", pending: true, idsAt: 600, lyrics: linesAt(0, 1)}})
		r.durAt = dlSteps("P", 300, 180000)
		r.run(0, 2000, 100, steady("P"))

		all := dlAlls(r)
		if len(all) != 2 {
			t.Fatalf("all_lyrics %v，期望 2 条（认领、1100ms 落地）；全部：%s", all, r.shapeAll())
		}
		dlExpectAll(t, all[0], 0, "P - S", 0, 0, 0)
		dlExpectAll(t, all[1], 1100, "P - S", 2, 180, 1.1)
	})
	t.Run("关联结果", func(t *testing.T) {
		r := newReplay(t, 0, map[string]replaySong{widMatch: {singer: "S", sid: widID, smid: widMid,
			tries: []replayTry{{lines: linesA, fetchMs: 1000, coverMs: 50, albumMid: "AM"}}}})
		dlLocalF(r)
		r.durAt = dlSteps(widMatch, 200, 180000)
		r.run(0, 2000, 100, steady(widMatch))

		title := widMatch + " - S"
		all := dlAlls(r)
		if len(all) != 2 {
			t.Fatalf("all_lyrics %v，期望 2 条（认领、300ms 的 F）；全部：%s", all, r.shapeAll())
		}
		dlExpectAll(t, all[0], 0, title, 0, 0, 0)
		dlExpectAll(t, all[1], 300, title, 2, 180, 0.3)
	})
	t.Run("首轮本地认定未完", func(t *testing.T) {
		e := widEnv(widItemF)
		var g gate
		e.beforeStart = g.arm
		e.rm.fn = func([]string) ([]uint32, error) {
			g.wait()
			return nil, nil
		}
		r := newReplay(t, 0, map[string]replaySong{widMatch: {singer: "S", sid: widID, smid: widMid,
			tries: []replayTry{{lines: nil, fetchMs: 300, coverMs: 50}}}})
		r.reader = e
		r.durAt = dlSteps(widMatch, 500, 180000)
		r.run(0, 3500, 100, steady(widMatch))
		r.at(3000, g.release)

		title := widMatch + " - S"
		all := dlAlls(r)
		if len(all) != 2 {
			t.Fatalf("all_lyrics %v，期望 2 条（认领、到期的无歌词结论）；全部：%s", all, r.shapeAll())
		}
		dlExpectAll(t, all[0], 0, title, 0, 0, 0)
		if at := all[1].ms; at < 1000 || at > 1100 {
			t.Errorf("无歌词结论在 %dms，期望 1000～1100ms", at)
		}
		dlExpectAll(t, all[1], all[1].ms, title, 0, 180, float32(all[1].ms)/1000)
		if lus := dlNoLyricsUpdates(r); len(lus) != 1 || lus[0].ms != all[1].ms {
			t.Errorf("index:-1 %v，期望恰一条、与无歌词结论同拍", lus)
		}
		dlExpectProgress(t, r, all[1].ms, 180, "lyric_update")
	})
}

// TestDurLateExternalGiveUpResendOnce（设计 §5 第 12 条）：外部本地文件 X 无编号、无关联，500 ms 补读到 180 s（补取窗口内，等结论，
// 不发）；窗口用尽放弃的那一拍补发一次空的 all_lyrics（count 0、180 s），不带 index:-1，此后不再发。
func TestDurLateExternalGiveUpResendOnce(t *testing.T) {
	needAsyncFetch(t)
	r := newReplay(t, 0, map[string]replaySong{"X": {singer: "S", pending: true}})
	r.durAt = dlSteps("X", 500, 180000)
	r.run(0, 10000, 100, steady("X"))

	giveUp := backfillTimeouts(r)
	if len(giveUp) != 1 {
		t.Fatalf("补取超时在 %v，期望恰一次", giveUp)
	}
	all := dlAlls(r)
	if len(all) != 2 {
		t.Fatalf("all_lyrics %v，期望 2 条（认领、%dms 放弃时补发）；全部：%s", all, giveUp[0], r.shapeAll())
	}
	dlExpectAll(t, all[0], 0, "X - S", 0, 0, 0)
	dlExpectAll(t, all[1], giveUp[0], "X - S", 0, 180, float32(giveUp[0])/1000)
	if lus := dlNoLyricsUpdates(r); len(lus) != 0 {
		t.Errorf("index:-1 %v，期望没有（宣告与补发都是没有结论的空 all_lyrics）", lus)
	}
}

// TestDurLatePausedHoldNoResend（设计 §5 第 13 条、#227）：P 的编号要恢复播放之后（10500 ms）才落位；300 ms 按标志暂停，500 ms 补读到
// 180 s；补取窗口在暂停中用尽而保持（不放弃），显示为空且无结论：不补发。10000 ms 恢复、重开窗口，10600 ms 发起补取、10700 ms
// 落地，all_lyrics 带 180 s。本首 all_lyrics 恰两条。反例：等结论只看在线来源（lyricsUndecided）时 500 ms 即补发。
func TestDurLatePausedHoldNoResend(t *testing.T) {
	needAsyncFetch(t)
	r := newReplay(t, 0, map[string]replaySong{"P": {singer: "S", pending: true, idsAt: 10500, lyrics: linesAt(0, 1)}})
	playing, paused := flagged(r)
	r.stateAt = flags(0, playing, 300, paused, 10000, playing)
	r.durAt = dlSteps("P", 500, 180000)
	r.run(0, 12000, 100, segs(seg{0, "P", 0, true}, seg{300, "P", 300, false}, seg{10000, "P", 300, true}))

	if got := backfillTimeouts(r); len(got) != 0 {
		t.Errorf("补取超时在 %v，期望没有（暂停中保持）", got)
	}
	if got := startsOf(reqs(r, "lrc", "")); !slices.Equal(got, []int{10600}) {
		t.Fatalf("取词在 %v，期望只在 10600ms 发起补取", got)
	}
	all := dlAlls(r)
	if len(all) != 2 {
		t.Fatalf("all_lyrics %v，期望 2 条（认领、10700ms 落地）；全部：%s", all, r.shapeAll())
	}
	dlExpectAll(t, all[0], 0, "P - S", 0, 0, 0)
	dlExpectAll(t, all[1], 10700, "P - S", 2, 180, 1)
}

// TestDurLateOnlineSequenceUnchanged（设计 §5 第 14 条）：在线的歌 O 认领拍读到时长 0，500 ms 读到 180 s，编号 700 ms 才落位（此前来源
// 为无）：500～1000 ms 不补发；1000 ms 发起补取、1100 ms 落地，all_lyrics 只在认领与落地各一条，落地那条带 180 s。事件序列与现行
// 相同。
func TestDurLateOnlineSequenceUnchanged(t *testing.T) {
	needAsyncFetch(t)
	r := newReplay(t, 0, map[string]replaySong{"O": {singer: "S", pending: true, idsAt: 700, lyrics: linesAt(0, 1)}})
	r.durAt = dlSteps("O", 500, 180000)
	r.run(0, 2000, 100, steady("O"))

	if got := startsOf(reqs(r, "lrc", "")); !slices.Equal(got, []int{1000}) {
		t.Fatalf("取词在 %v，期望只在 1000ms 发起补取", got)
	}
	r.expectShape(t, "all all lu1")
	all := dlAlls(r)
	dlExpectAll(t, all[0], 0, "O - S", 0, 0, 0)
	dlExpectAll(t, all[1], 1100, "O - S", 2, 180, 1.1)
}

// TestDurLateIDsFirstBackfillInFlight（设计 §5 第 15 条）：P 的编号 300 ms 落位，500 ms 发起补取（读数 0，o.durMs 为 0）、取词 400 ms；
// 600 ms 读到 180 s 时补取在飞：不补发；900 ms 落地，all_lyrics 带 180 s。本首 all_lyrics 恰两条。
func TestDurLateIDsFirstBackfillInFlight(t *testing.T) {
	needAsyncFetch(t)
	r := newReplay(t, 0, map[string]replaySong{"P": {singer: "S", pending: true, idsAt: 300,
		tries: []replayTry{{lines: linesAt(0, 1), fetchMs: 400}}}})
	r.durAt = dlSteps("P", 600, 180000)
	r.run(0, 1500, 100, steady("P"))

	if lrc := reqs(r, "lrc", ""); len(lrc) != 1 || lrc[0].at != 500 || lrc[0].end != 900 {
		t.Fatalf("取词请求 %+v，期望恰一次、500ms 发起、900ms 返回", lrc)
	}
	all := dlAlls(r)
	if len(all) != 2 {
		t.Fatalf("all_lyrics %v，期望 2 条（认领、900ms 落地）；全部：%s", all, r.shapeAll())
	}
	dlExpectAll(t, all[1], 900, "P - S", 2, 180, 0.9)
}

// TestDurLateClaimReadyInFlight（设计 §5 第 16 条）：L 编号在认领拍即就绪，认领尝试的取词 500 ms 才返回；200 ms 读到 180 s 时认领
// 尝试在飞（lyricsPending 为真）：不补发；500 ms 落地经 showLyrics 发出，带 180 s。本首 all_lyrics 恰两条。
func TestDurLateClaimReadyInFlight(t *testing.T) {
	needAsyncFetch(t)
	r := newReplay(t, 0, map[string]replaySong{"L": {singer: "S", tries: []replayTry{{lines: linesAt(0, 1), fetchMs: 500}}}})
	r.durAt = dlSteps("L", 200, 180000)
	r.run(0, 1000, 100, steady("L"))

	if got := startsOf(reqs(r, "lrc", "")); !slices.Equal(got, []int{0}) {
		t.Fatalf("取词在 %v，期望只在认领拍 0ms 发起", got)
	}
	all := dlAlls(r)
	if len(all) != 2 {
		t.Fatalf("all_lyrics %v，期望 2 条（认领、500ms 落地）；全部：%s", all, r.shapeAll())
	}
	dlExpectAll(t, all[0], 0, "L - S", 0, 0, 0)
	dlExpectAll(t, all[1], 500, "L - S", 2, 180, 0.5)
}

// TestDurLatePureMusicCoverInFlight（设计 §5 第 17 条）：L 编号在认领拍即就绪，取词即刻返回带提示的纯音乐结论，100 ms 发出（时长 0）；
// 取封面 3000 ms。500 ms 读到 180 s 时封面请求仍在飞：当拍补发空的 all_lyrics（180 s）与原提示的 index:-1，不等封面结果（不早于
// 3000 ms 落地、起下载）。
func TestDurLatePureMusicCoverInFlight(t *testing.T) {
	needAsyncFetch(t)
	r := newReplay(t, 0, map[string]replaySong{"L": {singer: "S", tries: []replayTry{{lines: dlHint, coverMs: 3000, albumMid: "AM"}}}})
	r.durAt = dlSteps("L", 500, 180000)
	r.run(0, 4000, 100, steady("L"))

	// 封面结果恰在 3000 ms 返回，与该拍同一假时刻，落地在 3000 或 3100 ms（夹具文件头「时间」）。
	if dls := r.downloadCalls(); len(dls) != 1 || dls[0].at < 3000 {
		t.Fatalf("封面下载 %+v，期望封面结果落地（不早于 3000ms）即起一次", dls)
	}
	all := dlAlls(r)
	if len(all) != 3 {
		t.Fatalf("all_lyrics %v，期望 3 条（认领、100ms 结论、500ms 补发）；全部：%s", all, r.shapeAll())
	}
	dlExpectAll(t, all[1], 100, "L - S", 0, 0, 0.1)
	dlExpectAll(t, all[2], 500, "L - S", 0, 180, 0.5)
	if got := shapeOf(dlTick(r, 500)); got != "all lu-1" {
		t.Errorf("500ms 那一拍 %q，期望 all lu-1", got)
	}
	lus := dlNoLyricsUpdates(r)
	if len(lus) != 2 || lus[1].ms != 500 || lus[1].data.(*player.LyricUpdate).Text != qqPureHintText {
		t.Errorf("index:-1 %v，期望 100ms、500ms 各一条，补发的带提示 %q", lus, qqPureHintText)
	}
}

// TestDurLateReopenKeeps（Review Focus 第 1 条）：L 在 500 ms 补上 180 s 并补发；3000 ms 读数回到开头（暂扣 400 ms，3400 ms 放行按回跳
// 补发并按同一首重开，#245 R2），3000 ms 起读数变 0、3600 ms 起读到 181 s：时长保持 180 s，不因重开补发 all_lyrics；放行拍的
// playback_resume 与其后的 lyric_update 进度按 180 s 算。
func TestDurLateReopenKeeps(t *testing.T) {
	needAsyncFetch(t)
	r := newReplay(t, 0, map[string]replaySong{"L": dlSong(linesAt(0, 1, 2))})
	r.durAt = dlSteps("L", 500, 180000, 3000, 0, 3600, 181000)
	r.run(0, 5000, 100, segs(seg{0, "L", 0, true}, seg{3000, "L", 0, true}))

	reopened := logMatcher("Same song reopened (progress returned to the start)")
	var at []int
	for _, l := range r.logLines() {
		if reopened.MatchString(l.line) {
			at = append(at, l.ms)
		}
	}
	if !slices.Equal(at, []int{3400}) {
		t.Fatalf("同一首重开在 %v，期望 3400ms 恰一次", at)
	}
	all := dlAlls(r)
	if len(all) != 3 {
		t.Fatalf("all_lyrics %v，期望 3 条（认领、落地、500ms 补发），重开不补发；全部：%s", all, r.shapeAll())
	}
	dlExpectAll(t, all[2], 500, "L - S", 3, 180, 0.5)
	if got := shapeOf(dlTick(r, 3400)); got != "resume lu0" {
		t.Errorf("3400ms 那一拍 %q，期望 resume lu0", got)
	}
	dlExpectProgress(t, r, 3400, 180, "playback_resume", "lyric_update")
}

// TestDurLateNextSongFillsAgain（Review Focus 第 2 条）：L1 在 500 ms 补上 180 s 并补发；2000 ms 换到 L2（认领拍读到 0），2600 ms 读到
// 240 s：L2 的时长、待发与最近一次显示都按新歌重置，同样补读并补发一次（240 s、标题为 L2 的）。
//   - 两首都有歌词：L2 的补发在 2600 ms，照 L2 落地的两行。
//   - L1 是带提示的纯音乐结论、L2 是外部本地文件（无编号）：L2 的补发在补取窗口用尽那一拍，照 L2 认领拍的宣告发空的
//     all_lyrics，不带 L1 的 index:-1 与提示。
func TestDurLateNextSongFillsAgain(t *testing.T) {
	needAsyncFetch(t)
	durs := func(ms int, name string) (uint32, bool) {
		switch {
		case name == "L1" && ms >= 500:
			return 180000, true
		case name == "L2" && ms >= 2600:
			return 240000, true
		}
		return 0, false
	}
	t.Run("两首都有歌词", func(t *testing.T) {
		r := newReplay(t, 0, map[string]replaySong{"L1": dlSong(linesAt(0, 1)), "L2": dlSong(linesAt(0, 1))})
		r.durAt = durs
		r.run(0, 3500, 100, segs(seg{0, "L1", 0, true}, seg{2000, "L2", 0, true}))

		all := dlAlls(r)
		if len(all) != 6 {
			t.Fatalf("all_lyrics %v，期望 6 条（两首各认领、落地、补发）；全部：%s", all, r.shapeAll())
		}
		dlExpectAll(t, all[2], 500, "L1 - S", 2, 180, 0.5)
		dlExpectAll(t, all[3], 2000, "L2 - S", 0, 0, 0)
		dlExpectAll(t, all[4], 2100, "L2 - S", 2, 0, 0.1)
		dlExpectAll(t, all[5], 2600, "L2 - S", 2, 240, 0.6)
		dlExpectProgress(t, r, 2600, 240, "lyric_update")
	})
	t.Run("上一首为纯音乐结论、下一首为外部本地文件", func(t *testing.T) {
		r := newReplay(t, 0, map[string]replaySong{"L1": dlSong(dlHint), "L2": {singer: "S", pending: true}})
		r.durAt = durs
		r.run(0, 11000, 100, segs(seg{0, "L1", 0, true}, seg{2000, "L2", 0, true}))

		giveUp := backfillTimeouts(r)
		if len(giveUp) != 1 || giveUp[0] < 10000 {
			t.Fatalf("补取超时在 %v，期望 L2 认领 8 s 之后恰一次", giveUp)
		}
		all := dlAlls(r)
		if len(all) != 5 {
			t.Fatalf("all_lyrics %v，期望 5 条（L1 的认领、结论、补发，L2 的认领、补发）；全部：%s", all, r.shapeAll())
		}
		dlExpectAll(t, all[2], 500, "L1 - S", 0, 180, 0.5)
		dlExpectAll(t, all[3], 2000, "L2 - S", 0, 0, 0)
		dlExpectAll(t, all[4], giveUp[0], "L2 - S", 0, 240, float32(giveUp[0]-2000)/1000)
		var at []int
		for _, e := range dlNoLyricsUpdates(r) {
			at = append(at, e.ms)
		}
		if !slices.Equal(at, []int{100, 500}) {
			t.Errorf("index:-1 在 %v，期望只有 L1 的 100ms、500ms 两条", at)
		}
	})
}

// TestDurLatePendingDroppedOnSwitch（Review Focus 第 3 条）：L1 是带提示的纯音乐结论，500 ms 补读到 180 s 时事件通道已满（450 ms 填满），
// 补发一直入队失败；700 ms 换到外部本地文件 L2（无编号，认领拍的事件同样丢弃），750 ms 通道恢复。此后不得以 L1 的内容或标题补发：
// 450 ms 起没有 all_lyrics，也没有 index:-1；L2 的补取窗口用尽（时长一直为 0）也不补发。
func TestDurLatePendingDroppedOnSwitch(t *testing.T) {
	needAsyncFetch(t)
	r := newReplay(t, 0, map[string]replaySong{"L1": dlSong(dlHint), "L2": {singer: "S", pending: true}})
	r.durAt = dlSteps("L1", 500, 180000)
	r.run(0, 9500, 100, segs(seg{0, "L1", 0, true}, seg{700, "L2", 0, true}))
	r.fillEventCh(450)
	r.unfillEventCh(750)

	if got := backfillTimeouts(r); len(got) != 1 || got[0] < 8700 {
		t.Fatalf("补取超时在 %v，期望 L2 认领 8 s 之后恰一次", got)
	}
	for _, e := range r.allEvents() {
		if e.at < 450 {
			continue
		}
		switch {
		case e.typ == "all_lyrics":
			d := e.data.(*player.AllLyricsData)
			t.Errorf("%v：「%s」、时长 %v，450ms 起不应再发 all_lyrics", e, d.Title, d.Duration)
		case e.typ == "lyric_update" && e.idx == -1:
			t.Errorf("%v：450ms 起不应再发 index:-1", e)
		}
	}
}

// TestDurLateSameTickAsSeek（Review Focus 第 4 条，R3-14）：L 在 300 ms 按标志暂停（读数停在 300），1000 ms 暂停中拖到 60 s，同一拍
// 读到 180 s。
//   - QQ 仍报暂停：该拍依次为暂停中跳转在落点补发的 pause、补发的 all_lyrics（180 s、位置 60）、随后在落点补发的 pause（进度按
//     180 s）、重新宣告当前行的 lyric_update；不发 playback_resume。
//   - QQ 同拍起播：该拍依次为判恢复的 resume（恰一条）、补发的 all_lyrics、lyric_update；补发之后不补 pause。
func TestDurLateSameTickAsSeek(t *testing.T) {
	needAsyncFetch(t)
	for _, c := range []struct {
		name   string
		resume bool
		shape  string
	}{
		{"QQ 仍报暂停", false, "pause all pause lu1"},
		{"QQ 同拍起播", true, "resume all lu1"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newReplay(t, 0, map[string]replaySong{"L": dlSong(linesAt(0, 30))})
			playing, paused := flagged(r)
			if c.resume {
				r.stateAt = flags(0, playing, 300, paused, 1000, playing)
			} else {
				r.stateAt = flags(0, playing, 300, paused)
			}
			r.durAt = dlSteps("L", 1000, 180000)
			r.run(0, 1500, 100, segs(seg{0, "L", 0, true}, seg{300, "L", 300, false}, seg{1000, "L", 60000, c.resume}))

			evs := dlTick(r, 1000)
			if got := shapeOf(evs); got != c.shape {
				t.Fatalf("1000ms 那一拍 %q，期望 %q；全部：%s", got, c.shape, r.shapeAll())
			}
			for _, e := range evs {
				if e.typ != "all_lyrics" && !approx(e.pos, 60) {
					t.Errorf("%v 的位置 %v，期望落点 60", e, e.pos)
				}
			}
			dlExpectAll(t, evs[1], 1000, "L - S", 2, 180, 60)
			if !c.resume {
				if p, _ := progressOf(evs[2]); !approx(p, 60.0/180) {
					t.Errorf("补发之后的 pause 进度 %v，期望按 180 s 算出 %v", p, float32(60.0/180))
				}
			}
			n := 0
			for _, e := range r.events() {
				if e.typ == "playback_resume" {
					n++
				}
			}
			if want := map[bool]int{false: 0, true: 1}[c.resume]; n != want {
				t.Errorf("playback_resume %d 条，期望 %d 条", n, want)
			}
		})
	}
}

// TestDurLateResendKeepsAnnouncedTitle（Review Focus 第 5 条，R3-19）：T 认领时内存歌手为空，宣告标题「T - 」；100 ms 落地按歌词标签
// 补正歌手为 S2（song_info_update 的标题仍为「T - 」）；500 ms 补发的 all_lyrics 标题仍为宣告时的「T - 」。
func TestDurLateResendKeepsAnnouncedTitle(t *testing.T) {
	needAsyncFetch(t)
	r := newReplay(t, 0, map[string]replaySong{"T": {lyrics: linesAt(0, 1), lrcName: "T", lrcSinger: "S2"}})
	r.durAt = dlSteps("T", 500, 180000)
	r.run(0, 1000, 100, steady("T"))

	supplemented := false
	for _, e := range infoEvents(r) {
		if d := infoOf(e); e.ms == 100 && d.Name == "T" && d.Singer == "S2" && d.Title == "T - " {
			supplemented = true
		}
	}
	if !supplemented {
		t.Fatalf("100ms 没有补正歌手的 song_info_update（T、S2、「T - 」）；全部：%s", r.shapeAll())
	}
	all := dlAlls(r)
	if len(all) != 3 {
		t.Fatalf("all_lyrics %v，期望 3 条（认领、落地、500ms 补发）；全部：%s", all, r.shapeAll())
	}
	dlExpectAll(t, all[1], 100, "T - ", 2, 0, 0.1)
	dlExpectAll(t, all[2], 500, "T - ", 2, 180, 0.5)
}
