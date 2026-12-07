package qqmusic

// 本文件测同一首重开的每拍去重（设计 §6.8「重开」、#245 增补设计 §3.3）、认领拍编号就绪时读取者的本地文件结果与在线结果的先后
// （设计 §6.5 第 6 步），以及换歌认领时的改名证据（第 5 版，设计 §6.8「改名证据」）。全部经 sessionreplay_test.go 的夹具驱动真
// runSession：loadEdge、reopenGuard、excludeFor、switchHold、歌词状态机与读取者都是真的，读取者的依赖是 readerEnv 的桩。
//
// 会话的局部变量（assocKey、lyricSt、loadOpen）读不到：重开从「Same song reopened」两条 Detail 观察（每次写入重开恰打一条）；改名
// 证据从换歌认领时的「Song changed; … previous local file …」Detail 观察（上一首采纳过本地文件才打，带不成立的原因与窗口里的最长读数
// 间隔）；交给读取者的 excludeLocal 从读取者的结果观察（是否再认出 QQ 仍开着的上一首的本地文件）。
//
// #220 起取词与取封面在后台进行、取词之后不再重读，载入值只在每拍拍首读到，读数间隔只因内存扫描（FindCookie、FindSongMid）
// 拉长（doc/design/qqmusic-async-fetch-220-design.md §6.10「#245」「改名证据」、§6.11）。原先只为「取词之后的重读」而设的用例随
// 重读删去。

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"Metabox-Nexus-PlayerCap/i18n"
)

// reopenLog 是一次写入重开：所在的拍与信号是不是载入值（假即 R2、R3 的兜底）。
type reopenLog struct {
	ms        int
	byLoading bool
}

// reopenLogs 返回会话写入的各次重开（reopenSong 每次恰打一条 Detail）。
func reopenLogs(r *replay) []reopenLog {
	loading := i18n.T("Same song reopened (QQ Music entered loading)")
	fallback := i18n.T("Same song reopened (progress returned to the start)")
	out := []reopenLog{}
	for _, l := range r.logLines() {
		switch {
		case strings.Contains(l.line, loading):
			out = append(out, reopenLog{l.ms, true})
		case strings.Contains(l.line, fallback):
			out = append(out, reopenLog{l.ms, false})
		}
	}
	return out
}

// 每拍至多写入一次重开（#245 增补设计 §3.3；runSession 的 reopenedThisTick 与 reopenGuard.consumed）：有标志（22.82），「百」编号
// 就绪。拍首的 R1（载入值由无到有）与同一拍的 R2（暂扣放行按回跳补发）或 R3（暂停在开头 1 秒以内后恢复）都成立时只写一次，为 R1：
//   - R1 与 R2 同拍：读数自 30 s 走，400 ms 回到开头，暂扣 400 ms，800 ms 放行；800 ms 那一拍标志由在播变为载入。
//   - R1 与 R3 同拍：300 ms 暂停（读数停在 300），600 ms 标志由暂停变为载入、读数前进 600（一步不小于 500 即判恢复），锚点 900 落在
//     开头 1 秒以内。
//
// 反例（对照）：同样的读数，那一拍标志不是载入值（在播）时 R1 不成立，由 R2、R3 写入一次兜底的重开，证明这两条在那一拍确实成立。
//
// 变异自证（隔离副本实测）：两道守卫互为兜底。qqmusic.go 里 R2、R3 两支去掉 && !reopenedThisTick：本例绿（reopenG.consumed 拦下），
// assocwiring_test.go 的 TestRunSessionAssocWiring 报出；loadwindow.go 的 noteReopen 不置 consumed（生产函数）：本例绿
// （reopenedThisTick 拦下），reopenguard_test.go 多例红；两处同时改：「R1 与 R2 同拍」「R1 与 R3 同拍」各写两次而红，两个对照绿。
func TestReopenAtMostOncePerBeat(t *testing.T) {
	for _, c := range []struct {
		name string
		set  func(r *replay, playing, paused, loading int)
		want []reopenLog
	}{
		{"R1 与 R2 同拍", func(r *replay, playing, _, loading int) {
			r.stateAt = flags(0, playing, 800, loading, 900, playing)
			r.run(0, 1500, 100, segs(seg{0, "百", 30000, true}, seg{400, "百", 0, true}))
		}, []reopenLog{{800, true}}},
		{"对照：只有 R2", func(r *replay, playing, _, _ int) {
			r.stateAt = flags(0, playing)
			r.run(0, 1500, 100, segs(seg{0, "百", 30000, true}, seg{400, "百", 0, true}))
		}, []reopenLog{{800, false}}},
		{"R1 与 R3 同拍", func(r *replay, playing, paused, loading int) {
			r.stateAt = flags(0, playing, 300, paused, 600, loading, 700, playing)
			r.run(0, 1500, 100, segs(seg{0, "百", 0, true}, seg{300, "百", 300, false}, seg{600, "百", 900, true}))
		}, []reopenLog{{600, true}}},
		{"对照：只有 R3", func(r *replay, playing, paused, _ int) {
			r.stateAt = flags(0, playing, 300, paused, 600, playing)
			r.run(0, 1500, 100, segs(seg{0, "百", 0, true}, seg{300, "百", 300, false}, seg{600, "百", 900, true}))
		}, []reopenLog{{600, false}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newReplay(t, 0, map[string]replaySong{"百": {durMs: 200000, singer: "S", sid: 100,
				tries: []replayTry{{lines: linesA, coverMs: 50}}}})
			playing, paused := flagged(r)
			c.set(r, playing, paused, int(r.spec.Loading[0]))
			if got := reopenLogs(r); !slices.Equal(got, c.want) {
				t.Fatalf("写入的重开 %+v，期望 %+v", got, c.want)
			}
		})
	}
}

// 认领拍编号已知、关联表另有本地条目 F 且 QQ 开着它（设计 §6.5 第 6 步「显示的转移与事件」，第 5 版；#220 设计 §6.4 第 6 步、
// §6.8 T～M 行）：认领拍一律先发空的 all_lyrics（不带 index:-1）。读取者（真的，占用查询经 gate 阻塞到放行）的本地结果
//   - 先于在线结果（250 ms 放行，在线取词 1000 ms）：300 ms 发本地那一份，在线落地不重发，带行的只有这一条；
//   - 晚于在线结果（在线取词 300 ms，650 ms 放行）：300 ms 先发在线，700 ms 换成本地，两条。
//
// 两例都不读当前歌曲记录（第 0 秒的本地认定先于读记录）。
//
// 变异自证（隔离副本实测）：qqmusic.go 里取词成功一律重发（V9）：「取词返回之前给出」一例在线落地时重发本地那一份而红；
// TestRunSessionAssocWiring 同报。
func TestClaimTakesLocalResultWithIDs(t *testing.T) {
	online := []string{"L0|", "L1|"} // 夹具写出的在线两行
	for _, c := range []struct {
		name      string
		fetchMs   int
		releaseAt int
		want      [][]string
		at        []int
	}{
		{"取词返回之前给出", 1000, 250, [][]string{widLines}, []int{300}},
		{"取词返回之后给出", 300, 650, [][]string{online, widLines}, []int{300, 700}},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := reopenEnv(midURL("003M"))
			e.fs.put(testTablePath, tableDat(append(slices.Clone(reopenTables), widItemF)...))
			e.fs.put(widF, []byte("audio"))
			e.fs.put(widLyrF, []byte(widLRC))
			var g gate
			e.beforeStart = g.arm
			e.rm.fn = func(paths []string) ([]uint32, error) {
				g.wait()
				return openBy([]string{widF}, testQQPID)(paths)
			}
			r := newReplay(t, 0, map[string]replaySong{"百": {durMs: 200000, singer: "S", sid: 100, smid: "003M",
				tries: []replayTry{{lines: linesA, fetchMs: c.fetchMs, coverMs: 50}}}})
			r.reader = e
			r.run(0, 2000, 100, steady("百"))
			r.at(c.releaseAt, g.release)
			snap := snapReader(r, e, 2000)

			claim := expectTick(t, r, 0, "st:playing info all")
			if lyricCount(claim[2]) != 0 {
				t.Errorf("认领拍的 all_lyrics %d 行，期望 0", lyricCount(claim[2]))
			}
			var at []int
			for _, ev := range lyricAlls(r) {
				at = append(at, ev.ms)
			}
			if got := shownTexts(r); !slices.EqualFunc(got, c.want, slices.Equal) || !slices.Equal(at, c.at) {
				t.Fatalf("带行的 all_lyrics %q 在 %v，期望 %q 在 %v", got, at, c.want, c.at)
			}
			wantTimes(t, "扫描当前歌曲记录", snap.scans, nil)
		})
	}
}

// 换歌认领时的改名证据（设计 §6.5 第 5 步、§6.8「改名证据」、§7「会话」的「改名证据」），在真会话上走 11-24 的首次放（设计 §2.5）：
// 认领文件名 widStem（编号缺位）的那一拍读到载入值 2，读取者第 0 秒认出 QQ 开着的本地文件 X（widF）并采纳；此后歌名不变、读到在播值
// 3；第 15 拍歌名变为匹配名 widMatch（QQ 改名），这一拍读到 renameState；编号自下一拍起可读，补取取词成功。改名那次认领打一条
// Detail：证据成立即「保留上一首的本地文件作候选」，不成立即「排除」并带原因；都带窗口里相邻读数的最长间隔。excludeLocal 从读取者
// 观察：保留时读取者对 widMatch 再认出 X，最后显示的是 X 的歌词；排除时认不出、编号落位后为在线，最后显示在线的两行（编号补齐不改
// excludeLocal，#248）。各例：
//   - 现行版本表（22.82，G 为 0）：排除，原因为本版本没有载入采样门槛；与第 4 版逐事件相同。
//   - 注入 G = 100 ms 的同一序列：保留。
//   - 注入 G，改名那一拍读到 2：排除，见到载入值。
//   - 注入 G，其间有一拍整拍元数据读失败（350 ms）：排除，播放状态读不成；最长间隔 100 ms。
//   - 注入 G，轮询 500 ms：排除，轮询间隔不小于门槛；最长间隔 500 ms。
//   - 注入 G，补取拍的堆扫描阻塞 400 ms（第 5 版第 1 轮设计审的反例，#220 起读数间隔只因内存扫描拉长）：widStem 的补取在 500 ms
//     那一拍经 FindSongMid 扫堆阻塞 400 ms，其间真实换到乙（状态 3→2→3 都落在阻塞之中，读不到），下一拍 950 ms 首读即为乙：排除，
//     采样缺口，最长间隔 450 ms。
//   - 真实换歌（反例）：上一首为本地文件 X，换到在线歌曲 widMatch（编号就绪），换歌那一拍读到 2：排除，见到载入值；QQ 仍开着 X，
//     读取者不认定它，widMatch 显示在线的两行。
//
// 认领与补取的取词、取封面各 20 ms：轮询 50 ms 时取封面 50 ms 会恰在拍格上返回（夹具文件头「时间」），与那一拍的先后不确定。
//
// 变异自证（隔离副本实测）：claim 不看 sawGap，「补取拍的堆扫描阻塞 400 ms」红；claim 不比轮询间隔与门槛，「轮询 500 ms」红；
// excludeFor 反过来，七例都红；给 22.82 的 LoadingMinGap 填 100 ms，「现行版本表」红。四条都改在生产函数（loadwindow.go、mem.go），
// loadwindow_test.go 的 TestLoadEdgeClaim、TestExcludeFor、TestLoadEdgeClaimProductionZero 等各自同红。
func TestRenameEvidenceReplay(t *testing.T) {
	const (
		zeroGate = "no loading sample threshold for this QQ Music version"
		slowPoll = "poll interval not shorter than the loading sample threshold"
		edgeSeen = "loading state seen"
		unread   = "unreadable play state"
		gapSeen  = "sampling gap"
	)
	online := []string{"L0|", "L1|"}
	tries := []replayTry{{lines: linesA, fetchMs: 20, coverMs: 20}}
	newEnv := func() *readerEnv {
		e := widEnv(widItemF)
		e.rm.fn = openBy([]string{widF}, testQQPID)
		return e
	}
	// check 核对改名证据的 Detail 恰一条（reason 为空即保留）、最长间隔 gap，以及最后显示的歌词。
	check := func(t *testing.T, r *replay, reason string, gap time.Duration, last []string) {
		t.Helper()
		keep := i18n.T("Song changed; keeping the previous local file as a candidate (same playback renamed by QQ Music); longest gap between play-state reads %v")
		drop := i18n.T("Song changed; excluding the previous local file: %s; longest gap between play-state reads %v")
		want := fmt.Sprintf(keep, gap)
		if reason != "" {
			want = fmt.Sprintf(drop, i18n.T(reason), gap)
		}
		prefixes := []string{keep[:strings.Index(keep, "%")], drop[:strings.Index(drop, "%")]}
		var got []string
		for _, l := range r.logLines() {
			for _, p := range prefixes {
				if strings.Contains(l.line, p) {
					got = append(got, l.line)
				}
			}
		}
		if len(got) != 1 || !strings.Contains(got[0], want) {
			t.Fatalf("改名证据的 Detail %q，期望恰一条含 %q", got, want)
		}
		expectShownLast(t, r, last)
	}

	for _, c := range []struct {
		name   string
		spec   playStateSpec
		pollMs int
		state  int // 改名那一拍的播放状态
		miss   int // 整拍元数据读失败的拍，0 即没有
		reason string
		gap    time.Duration
	}{
		{"现行版本表（G 为 0）", knownVersions["22.82"].PlayState, 50, 3, 0, zeroGate, 50 * time.Millisecond},
		{"注入 G、有证据", spec100(), 50, 3, 0, "", 50 * time.Millisecond},
		{"注入 G、改名那一拍读到 2", spec100(), 50, 2, 0, edgeSeen, 50 * time.Millisecond},
		{"注入 G、其间有一拍整拍元数据读失败", spec100(), 50, 3, 350, unread, 100 * time.Millisecond},
		{"注入 G、轮询 500 ms", spec100(), 500, 3, 0, slowPoll, 500 * time.Millisecond},
	} {
		t.Run(c.name, func(t *testing.T) {
			rename := 15 * c.pollMs
			r := newReplay(t, 0, map[string]replaySong{
				widStem:  {durMs: 200000, singer: "歌手甲", pending: true},
				widMatch: {durMs: 200000, singer: "歌手甲", sid: widID, smid: widMid, pending: true, idsAt: rename + c.pollMs, tries: tries},
			})
			r.reader = newEnv()
			r.spec = c.spec
			r.stateAt = flags(0, 2, c.pollMs, 3, rename, c.state, rename+c.pollMs, 3)
			r.run(0, rename+3000, c.pollMs, segs(seg{0, widStem, 0, true}, seg{rename, widMatch, uint32(rename), true}))
			if c.miss > 0 {
				r.miss(c.miss)
			}
			last := online
			if c.reason == "" {
				last = widLines
			}
			check(t, r, c.reason, c.gap, last)
		})
	}

	t.Run("注入 G、补取拍的堆扫描阻塞 400 ms（第 5 版第 1 轮设计审）", func(t *testing.T) {
		r := newReplay(t, 0, map[string]replaySong{
			widStem: {durMs: 200000, singer: "歌手甲", pending: true},
			"乙":     {durMs: 200000, singer: "歌手乙", sid: 200, tries: tries},
		})
		r.reader = newEnv()
		r.spec = spec100()
		r.heapMid = true
		r.heap = func(at int, _ uint32) (string, int) {
			if at == 500 {
				return "", 400
			}
			return "", 0
		}
		r.stateAt = flags(0, 2, 50, 3, 600, 2, 800, 3)
		r.run(0, 2000, 50, segs(seg{0, widStem, 0, true}, seg{900, "乙", 0, true}))
		if got := startsOf(reqs(r, "lrc", "乙")); !slices.Equal(got, []int{950}) {
			t.Fatalf("乙的取词在 %v，期望 950ms 认领时一次（堆扫描阻塞之后的第一拍）", got)
		}
		check(t, r, gapSeen, 450*time.Millisecond, online)
	})

	t.Run("真实换歌（反例）", func(t *testing.T) {
		r := newReplay(t, 0, map[string]replaySong{
			widStem:  {durMs: 200000, singer: "歌手甲", pending: true},
			widMatch: {durMs: 200000, singer: "歌手甲", sid: widID, smid: widMid, tries: tries},
		})
		r.reader = newEnv()
		r.spec = spec100()
		r.stateAt = flags(0, 3, 450, 2, 500, 3)
		r.run(0, 1500, 50, segs(seg{0, widStem, 0, true}, seg{450, widMatch, 0, true}))
		check(t, r, edgeSeen, 50*time.Millisecond, online)
		for _, ev := range lyricAlls(r) {
			if ev.ms >= 450 && slices.Equal(lyricsLines(ev), widLines) {
				t.Errorf("%v：换到 widMatch 之后不应再显示 X 的歌词", ev)
			}
		}
	})
}
