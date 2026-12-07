package qqmusic

// 本文件只测 #220 后台取词、取封面的尝试的身份与作废、补取窗口与在飞尝试的关系、不落地的拍
// （doc/design/qqmusic-async-fetch-220-design.md §6.1～§6.3、§6.5～§6.7、§6.10；§7.4 的 S6～S14、S18～S21、S28、S31、S33、S41、S42，
// 与实施计划 Review Focus 第 4 条 RF4）。全部经 sessionreplay_test.go 的夹具驱动真 runSession。
//
// 除另注：拍长 100 ms，读数随墙钟每拍前进 100 ms，歌手为 S、时长 200 s。各首的在线行数不同（A 两行、B 三行、C 四行），
// 落地的是哪一首按行数认。取封面耗时除另注外取 50 ms（同 asyncorder_test.go）。已作废的尝试仍送出过期结果在真会话上
// 观察不到，只由 fetchjobs_test.go 的 J5 守（设计 §7.1 第 3 条；V4 即 next 不核 seq 同理）；这里核对的是取消与不落地。
//
// 变异自证在隔离副本里逐条注入、跑全包，结果记在各用例的注释里。注明「qqmusic.go 里」的写在 runSession 里，同报的源码门禁
// 一并记下（门禁自测因所改写的原文不在而报「自测失效」的不算同报）；V5 写在 fetchjobs.go 的 stop 里（生产函数）。

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"Metabox-Nexus-PlayerCap/player"
)

var (
	linesA = linesAt(0.5, 3)
	linesB = linesAt(1, 2, 4)
	linesC = linesAt(1, 2, 4, 5)
)

// idSong 是编号就绪的一首：歌手 S、时长 200 s，第 k 次取词按 tries[k] 回应。
func idSong(tries ...replayTry) replaySong {
	return replaySong{durMs: 200000, singer: "S", tries: tries}
}

// reqs 返回种类为 kind 的请求；kind、song 为空即不限。
func reqs(r *replay, kind, song string) []replayCall {
	var out []replayCall
	for _, c := range r.calls() {
		if (kind == "" || c.kind == kind) && (song == "" || c.song == song) {
			out = append(out, c)
		}
	}
	return out
}

// startsOf 是各请求的发起时刻。
func startsOf(cs []replayCall) []int {
	out := []int{}
	for _, c := range cs {
		out = append(out, c.at)
	}
	return out
}

// lyricAlls 返回带行的 all_lyrics。
func lyricAlls(r *replay) []replayEvent {
	var out []replayEvent
	for _, e := range r.allEvents() {
		if lyricCount(e) > 0 {
			out = append(out, e)
		}
	}
	return out
}

// expectLanded 核对带行的 all_lyrics 恰有一条：在 ms 那一拍、记在 song 名下、n 行。
func expectLanded(t *testing.T, r *replay, ms int, song string, n int) {
	t.Helper()
	got := lyricAlls(r)
	if len(got) != 1 || got[0].ms != ms || got[0].song != song || lyricCount(got[0]) != n {
		t.Fatalf("带行的 all_lyrics %v，期望恰一条：%dms、%s 的 %d 行\n全部：%s", got, ms, song, n, r.shapeAll())
	}
}

// downloadURLs 是各次封面图下载的地址。
func downloadURLs(r *replay) []string {
	out := []string{}
	for _, d := range r.downloadCalls() {
		out = append(out, d.url)
	}
	return out
}

// readerSnap 是读取者桩的记录（时刻以会话的 0 ms 为起点）：两种兜底请求与扫描当前歌曲记录的时刻，读 A、B 两份关联歌词文件
// 的时刻。
type readerSnap struct {
	byID, byMid, scans, readsA, readsB []time.Duration
}

// snapReader 登记在 ms 那一拍之后于泡内取 e 的记录（桩的读数要在泡内等读取者停下）。须在第一次取结果之前登记：重跑时桩的
// 记录会累积。
func snapReader(r *replay, e *readerEnv, ms int) *readerSnap {
	s := &readerSnap{}
	r.at(ms, func() {
		s.byID, s.byMid, s.scans = e.byID.callTimes(), e.byMid.callTimes(), e.mem.scanTimes()
		s.readsA, s.readsB = e.fs.readsOf(lyrOK), e.fs.readsOf(lyrB)
	})
	return s
}

// backfillTimeouts 返回补取超时的 Warn 所在的拍。
func backfillTimeouts(r *replay) []int {
	re := logMatcher("Lyric backfill timed out (%v); continuing without lyrics (local file playback?)")
	out := []int{}
	for _, l := range r.logLines() {
		if re.MatchString(l.line) {
			out = append(out, l.ms)
		}
	}
	return out
}

// TestAsyncLateResultAfterSwitchDropped 是 S6（设计 §6.2、§6.8「请求期间换歌」）：A 的取词 1000 ms；500 ms 那一拍认领 B
// （取词 2000 ms）。认领 B 即取消 A 的取词：请求在 500 ms 返回、标为已取消，A 不再取封面；500 ms 起没有 A 的
// song_info_update，也没有带行的 all_lyrics，直到 B 在 2500 ms 那一拍落地三行（A 的结果本应在 1000 ms 送达）。B 的认领拍照常
// 宣告三条，封面只下载 B 的。
//
// 变异自证（隔离副本实测）：
//   - qqmusic.go 里认领不调 jobs.stop()（V2）：A 的取词照常在 1000 ms 返回、随后取封面，本例红；fetchwiring_test.go 的
//     TestRunSessionFetchWiring 以 W3 同报。S7、S8、S9 与 TestDetailHandoffGenIsolation 同红。
//   - fetchjobs.go 的 stop 不调 cancel（V5，生产函数）：同上，本例红；fetchjobs_test.go 的 TestFetchJobsStopCancelsInFlight（J4）
//     同红。
func TestAsyncLateResultAfterSwitchDropped(t *testing.T) {
	needAsyncFetch(t)
	r := newReplay(t, 0, map[string]replaySong{
		"A": idSong(replayTry{lines: linesA, fetchMs: 1000, coverMs: 50, albumMid: "AMA"}),
		"B": idSong(replayTry{lines: linesB, fetchMs: 2000, coverMs: 50, albumMid: "AMB"}),
	})
	r.run(0, 3000, 100, segs(seg{0, "A", 0, true}, seg{500, "B", 0, true}))

	if a := reqs(r, "lrc", "A"); len(a) != 1 || a[0].at != 0 || a[0].end != 500 || !a[0].canceled {
		t.Errorf("A 的取词请求 %+v，期望恰一次、0ms 发起、500ms 认领 B 时取消", a)
	}
	if a := reqs(r, "cover", "A"); len(a) != 0 {
		t.Errorf("A 的取封面请求 %+v，取词已取消，不应再取", a)
	}
	expectTick(t, r, 500, "st:playing info all")
	for _, e := range r.allEvents() {
		if d, ok := e.data.(*player.SongInfo); ok && e.ms >= 500 && d.Name == "A" {
			t.Errorf("%v：认领 B 之后不应有 A 的 song_info_update", e)
		}
	}
	expectLanded(t, r, 2500, "B", 3)
	if got, want := downloadURLs(r), []string{buildCoverURL("T002", "AMB", 800)}; !slices.Equal(got, want) {
		t.Errorf("封面下载 %v，期望只有 B 的 %v", got, want)
	}
}

// TestAsyncLateCoverAfterSwitchDropped 是 S7（设计 §6.2、§6.6）：A 的取词 200 ms 落地、取封面 2000 ms（有封面地址、详情为
// 已得）；1000 ms 那一拍认领 B（取词 200 ms、取封面 50 ms）。A 的取封面在 1000 ms 取消；A 的封面地址不下载，没有带 A 地址的
// 回写。B 照常：1200 ms 落地三行，1300 ms 起下载 B 的封面，回写一条带图的 song_info_update（B、S、「B - S」）。
// 反例：A 的取词照常落地（两行，200 ms），作废只截在飞的那一半。
//
// 变异自证（隔离副本实测）：V2、V5（同 S6）：A 的取封面不再取消、照常在 2200 ms 返回，本例红。
func TestAsyncLateCoverAfterSwitchDropped(t *testing.T) {
	needAsyncFetch(t)
	r := newReplay(t, 0, map[string]replaySong{
		"A": idSong(replayTry{lines: linesA, fetchMs: 200, coverMs: 2000, albumMid: "AMA"}),
		"B": idSong(replayTry{lines: linesB, fetchMs: 200, coverMs: 50, albumMid: "AMB"}),
	})
	r.run(0, 2500, 100, segs(seg{0, "A", 0, true}, seg{1000, "B", 0, true}))

	if c := reqs(r, "cover", "A"); len(c) != 1 || c[0].at != 200 || c[0].end != 1000 || !c[0].canceled {
		t.Errorf("A 的取封面请求 %+v，期望恰一次、200ms 发起、1000ms 认领 B 时取消", c)
	}
	alls := lyricAlls(r)
	if len(alls) != 2 || alls[0].ms != 200 || lyricCount(alls[0]) != 2 || alls[1].ms != 1200 || alls[1].song != "B" || lyricCount(alls[1]) != 3 {
		t.Fatalf("带行的 all_lyrics %v，期望 A 两行在 200ms、B 三行在 1200ms", alls)
	}
	urlB := buildCoverURL("T002", "AMB", 800)
	if dls := r.downloadCalls(); len(dls) != 1 || dls[0].url != urlB || dls[0].at != 1300 {
		t.Errorf("封面下载 %+v，期望只有 B 的 %s、1300ms 起", dls, urlB)
	}
	var img []*player.SongInfo
	for _, e := range r.allEvents() {
		if d, ok := e.data.(*player.SongInfo); ok && d.Cover != "" {
			img = append(img, d)
		}
	}
	if len(img) != 1 || img[0].Cover != urlB || img[0].Name != "B" || img[0].Title != "B - S" || img[0].CoverBase64 == "" {
		t.Errorf("带地址的 song_info_update %+v，期望恰一条 B 的带图回写", img)
	}
}

// TestAsyncRapidSwitchCancels 是 S8（设计 §6.1 单飞、§6.2）：A、B、C 依次在 0、300、600 ms 认领，取词各 1000 ms。取词请求恰
// 三次，A、B 的在下一次认领时取消（恰两次），C 的不取消；任一请求发起时，其余未取消而仍在飞的请求为零。只有 C 在 1600 ms
// 落地四行；A、B 各只有认领拍的宣告三条（status_update、song_info_update、空的 all_lyrics）。
//
// 变异自证（隔离副本实测）：V2、V5（同 S6）：A、B 不再取消，B、C 发起时前一首的取词仍在飞，本例红。
func TestAsyncRapidSwitchCancels(t *testing.T) {
	needAsyncFetch(t)
	r := newReplay(t, 0, map[string]replaySong{
		"A": idSong(replayTry{lines: linesA, fetchMs: 1000, coverMs: 50}),
		"B": idSong(replayTry{lines: linesB, fetchMs: 1000, coverMs: 50}),
		"C": idSong(replayTry{lines: linesC, fetchMs: 1000, coverMs: 50}),
	})
	r.run(0, 2500, 100, segs(seg{0, "A", 0, true}, seg{300, "B", 0, true}, seg{600, "C", 0, true}))

	lrc := reqs(r, "lrc", "")
	want := []string{"A@0-300 canceled", "B@300-600 canceled", "C@600-1600"}
	var got []string
	for _, c := range lrc {
		s := fmt.Sprintf("%s@%d-%d", c.song, c.at, c.end)
		if c.canceled {
			s += " canceled"
		}
		got = append(got, s)
	}
	if !slices.Equal(got, want) {
		t.Errorf("取词请求 %v，期望 %v", got, want)
	}
	all := r.calls()
	for _, c := range all {
		for _, d := range all {
			if d != c && d.at <= c.at && c.at < d.end && !d.canceled {
				t.Errorf("%+v 发起时 %+v 仍在飞、未取消", c, d)
			}
		}
	}
	expectLanded(t, r, 1600, "C", 4)
	for _, song := range []string{"A", "B"} {
		var evs []replayEvent
		for _, e := range r.allEvents() {
			if e.song == song {
				evs = append(evs, e)
			}
		}
		if s := shapeAllOf(evs); s != "st:playing info all" {
			t.Errorf("%s 名下的事件 %q，期望只有宣告三条", song, s)
		}
	}
}

// TestAsyncABAStaleDropped 是 S9（设计 §6.1「不去重」、§6.2）：A₁ 取词 1500 ms；500 ms 认领 B；1000 ms 再认领 A（第二次取词
// 1000 ms）。取词请求三次（A、B、A），前两次在下一次认领时取消；A₂ 在 2000 ms 那一拍落地两行，此前没有带行的 all_lyrics
// （A₁ 的结果本应在 1500 ms 送达，与 A₂ 同歌同行数）。
//
// 变异自证（隔离副本实测）：V2、V5（同 S6）：A₁、B 不再取消（A₁ 照常在 1500 ms 返回，结果按代次丢弃），本例红。
func TestAsyncABAStaleDropped(t *testing.T) {
	needAsyncFetch(t)
	r := newReplay(t, 0, map[string]replaySong{
		"A": idSong(replayTry{lines: linesA, fetchMs: 1500, coverMs: 50}, replayTry{lines: linesA, fetchMs: 1000, coverMs: 50}),
		"B": idSong(replayTry{lines: linesB, fetchMs: 2000, coverMs: 50}),
	})
	r.run(0, 2500, 100, segs(seg{0, "A", 0, true}, seg{500, "B", 0, true}, seg{1000, "A", 0, true}))

	lrc := reqs(r, "lrc", "")
	if len(lrc) != 3 || lrc[0].song != "A" || !lrc[0].canceled || lrc[1].song != "B" || !lrc[1].canceled ||
		lrc[2].song != "A" || lrc[2].at != 1000 || lrc[2].canceled {
		t.Errorf("取词请求 %+v，期望 A、B 两次取消，1000ms 再取 A、不取消", lrc)
	}
	expectLanded(t, r, 2000, "A", 2)
}

// TestAsyncBackfillSkipsWhileInFlight 是 S10（设计 §6.1 单飞、§6.7）：认领编号未落位的 P，认领拍的补取块按节流记下一次重试
// （没有编号，不发起）；编号 100 ms 起可读。第一次补取在 500 ms 发起，取词 1200 ms 后失败；1000、1500 ms 节流到期而尝试在飞，
// 不发起；1700 ms 那一拍的补取块在落地之前，仍在飞，也不发起；1800 ms 发起第二次（成功）。取词请求依次在 500、1800 ms，1800 ms
// 之前恰一次；失败的那次不取封面；第二次的结果在 1900 ms 落地。
//
// 变异自证（隔离副本实测）：qqmusic.go 里补取块不判在飞（V7，删去 !jobs.inFlight()）：1000 ms 在飞时照样发起第二次，本例红；
// TestRunSessionFetchWiring 以 W4 同报。
func TestAsyncBackfillSkipsWhileInFlight(t *testing.T) {
	needAsyncFetch(t)
	r := newReplay(t, 0, map[string]replaySong{"P": {durMs: 200000, singer: "S", pending: true, idsAt: 100,
		tries: []replayTry{{lrcErr: true, fetchMs: 1200}, {lines: linesA, coverMs: 50}}}})
	r.run(0, 2500, 100, steady("P"))

	lrc := reqs(r, "lrc", "P")
	if got := startsOf(lrc); !slices.Equal(got, []int{500, 1800}) {
		t.Fatalf("补取的取词在 %v，期望 [500 1800]", got)
	}
	if lrc[0].end != 1700 {
		t.Errorf("第一次补取在 %dms 返回，期望 1700ms", lrc[0].end)
	}
	if c := reqs(r, "cover", "P"); len(c) != 1 || c[0].at < 1800 {
		t.Errorf("取封面 %+v，期望只在第二次（成功）之后一次", c)
	}
	expectLanded(t, r, 1900, "P", 2)
}

// TestAsyncClaimLyricTimeout 是 S11（设计 §6.1「超时」、§6.5「失败」、§6.10）：有标志；认领尝试的取词 10 s 后返回错误，取封面
// 100 ms；2～4 s 暂停（读数停在 2000）。请求在飞期间 2000 ms 那一拍照常 playback_pause(2.0)、4000 ms 那一拍 playback_resume(2.0)；
// 10000 ms 取词失败落地不发事件，10100 ms 封面结果落地才开补取窗口（这一拍的补取块在落地之前）；10200 ms 发起第一次补取
// （200 ms 成功），10400 ms 那一拍发出带行的 all_lyrics。反例：4000 ms 判恢复时补取未了结而重开窗口，但尝试在飞，10100 ms
// 之前不发起补取；全程没有补取超时的 Warn。
//
// 变异自证（隔离副本实测）：V7（同 S10）：编号就绪的认领拍不开窗，补取块在尝试在飞时照进，窗口为零值即放弃，此后不再补取，
// 本例红。
func TestAsyncClaimLyricTimeout(t *testing.T) {
	needAsyncFetch(t)
	r := newReplay(t, 0, map[string]replaySong{
		"A": idSong(replayTry{lrcErr: true, fetchMs: 10000, coverMs: 100}, replayTry{lines: linesA, fetchMs: 200, coverMs: 50}),
	})
	playing, paused := flagged(r)
	r.stateAt = flags(0, playing, 2000, paused, 4000, playing)
	r.run(0, 11000, 100, segs(seg{0, "A", 0, true}, seg{2000, "A", 2000, false}, seg{4000, "A", 2000, true}))

	expectPR(t, r, 0, pr{"pause", 2000, 2.0}, pr{"resume", 4000, 2.0})
	if got := startsOf(reqs(r, "lrc", "A")); !slices.Equal(got, []int{0, 10200}) {
		t.Errorf("取词在 %v，期望认领 0ms、补取 10200ms", got)
	}
	expectLanded(t, r, 10400, "A", 2)
	if w := backfillTimeouts(r); len(w) != 0 {
		t.Errorf("补取超时的 Warn 在 %v，期望没有", w)
	}
}

// TestAsyncWindowFromLastMessage 是 S12（设计 §6.5「失败」、§6.6 第 3 步）：认领尝试的取词 200 ms 失败，取封面挂到 10 s（9800 ms，
// 地址为空）。补取窗口自末条（封面结果，10000 ms）落地起开：10000 ms 之前不发起补取，首次补取在 10100 ms（100 ms 成功），
// 10200 ms 落地两行；其间 lyricsPending 一直为真、不放弃（没有补取超时的 Warn）。反例：窗口若自取词失败（200 ms）开，8.2 s
// 截止，封面结果落地后的第一拍即放弃。
//
// 变异自证（隔离副本实测）：qqmusic.go 里取词失败落地即开窗（V8，landFetch 的取词失败一支对认领尝试调 backfill.arm、封面
// 一支不再开）：10100 ms 即放弃、不再补取，本例红；assocwiring_test.go 的 TestRunSessionAssocWiring、backfillname_test.go 的
// TestBackfillKeepsClaimedNames 与 TestRunSessionFetchWiring 同报（这一写法让 if m.err != nil 的本体不再只有 return，三者都找不到
// landFetch 的锚点，报「门禁失效」）；开窗写在 if m.err != nil 之前（同样只对认领尝试）时本例同红，TestRunSessionFetchWiring 以 W7 报出。
func TestAsyncWindowFromLastMessage(t *testing.T) {
	needAsyncFetch(t)
	r := newReplay(t, 0, map[string]replaySong{
		"A": idSong(replayTry{lrcErr: true, fetchMs: 200, coverMs: 9800}, replayTry{lines: linesA, fetchMs: 100, coverMs: 50}),
	})
	r.run(0, 11000, 100, steady("A"))

	if got := startsOf(reqs(r, "lrc", "A")); !slices.Equal(got, []int{0, 10100}) {
		t.Errorf("取词在 %v，期望认领 0ms、补取 10100ms", got)
	}
	if c := reqs(r, "cover", "A"); len(c) == 0 || c[0].at != 200 || c[0].end != 10000 {
		t.Errorf("认领尝试的取封面 %+v，期望 200ms 发起、10000ms 返回", c)
	}
	expectLanded(t, r, 10200, "A", 2)
	if w := backfillTimeouts(r); len(w) != 0 {
		t.Errorf("补取超时的 Warn 在 %v，期望没有", w)
	}
}

// TestAsyncWindowNotTruncatingInFlight 是 S13（设计 §6.1「单飞」、§6.7）：认领编号未落位的「百」（0 ms 开窗，截止 8.0 s）；编号
// 7.6 s 起可读，补取在 8.0 s 那一拍（窗口末端，含端点）发起，取词 500 ms。读取者用 fillEnv（关联表只有 MidA 的条目，兜底按
// songid 100 查得 MidA）。8.1～8.4 s 尝试在飞，补取块整块跳过：不放弃（没有补取超时的 Warn）、不经 exhaustDetail 写已失败
// （读取者不兜底）。
//   - 成功：8.5 s 落地两行，之后也不放弃、读取者不兜底（封面结果在 8.6 s 写入已得 MidA）。
//   - 失败：8.5 s 落地不发事件；8.6 s 那一拍放弃（Warn 恰一条）并经 exhaustDetail 写入已失败，读取者随即兜底一次。
//
// 变异自证（隔离副本实测）：qqmusic.go 里窗口到期即放弃在飞的尝试（V17，补取块的进入条件去掉 !jobs.inFlight()、仅在 backfillRetry
// 一支判在飞）：8.1 s 即放弃（Warn）、读取者 8.1 s 兜底，本例两个子例都红；TestRunSessionFetchWiring 以 W4 同报。
func TestAsyncWindowNotTruncatingInFlight(t *testing.T) {
	needAsyncFetch(t)
	for _, c := range []struct {
		name     string
		try      replayTry
		warns    []int
		fallback []int // 读取者按 songid 的兜底请求
	}{
		{"成功", replayTry{lines: linesA, fetchMs: 500, coverMs: 50}, []int{}, nil},
		{"失败", replayTry{lrcErr: true, fetchMs: 500}, []int{8600}, []int{8600}},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := fillEnv()
			e.byID.set(100, "MidA")
			r := newReplay(t, 0, map[string]replaySong{"百": {durMs: 200000, singer: "S", pending: true, idsAt: 7600,
				sid: 100, smid: "MidA", tries: []replayTry{c.try}}})
			r.reader = e
			r.run(0, 9500, 100, steady("百"))
			snap := snapReader(r, e, 9500)

			if got := startsOf(reqs(r, "lrc", "百")); !slices.Equal(got, []int{8000}) {
				t.Fatalf("补取的取词在 %v，期望只在 8000ms", got)
			}
			if got := backfillTimeouts(r); !slices.Equal(got, c.warns) {
				t.Errorf("补取超时的 Warn 在 %v，期望 %v", got, c.warns)
			}
			wantTimes(t, "读取者按 songid 的兜底请求", snap.byID, ms(c.fallback...))
			alls := lyricAlls(r)
			if c.fallback == nil && (len(alls) == 0 || alls[0].ms != 8500 || lyricCount(alls[0]) != 2) {
				t.Errorf("带行的 all_lyrics %v，期望第一条为 8500ms 落地的两行", alls)
			}
			if c.fallback != nil && len(alls) != 0 && alls[0].ms < 8600 {
				t.Errorf("带行的 all_lyrics %v，补取失败期望放弃之前没有", alls)
			}
		})
	}
}

// TestAsyncBackfillAfterIDsLand 是 S14（设计 §6.7、§6.10）：有标志；P 的编号 2000 ms 落位，补取取词 300 ms 成功、取封面 100 ms；
// 2100 ms 起暂停（读数停在 2100）。2000 ms 那一拍发起补取；2100 ms 那一拍照常 playback_pause(2.1)、status_update(paused)；
// 2300 ms 落地，all_lyrics(2.1) 紧跟同位置的 playback_pause，再按位置发第 0 行；2400 ms 封面结果落地即起下载。反例：
// 编号落位之前（0、500、1000、1500 ms 的重试）不发请求。
//
// 变异自证（隔离副本实测，补充）：qqmusic.go 里补取尝试改回同步（发起之后在补取块里阻塞到末条落地）：2100 ms 那一拍没有暂停，
// 本例红；TestRunSessionAssocWiring 与 TestRunSessionFetchWiring（W5）同报。
func TestAsyncBackfillAfterIDsLand(t *testing.T) {
	needAsyncFetch(t)
	r := newReplay(t, 0, map[string]replaySong{"P": {durMs: 200000, singer: "S", pending: true, idsAt: 2000,
		tries: []replayTry{{lines: linesA, fetchMs: 300, coverMs: 100, albumMid: "AMP"}}}})
	playing, paused := flagged(r)
	r.stateAt = flags(0, playing, 2100, paused)
	r.run(0, 3000, 100, segs(seg{0, "P", 0, true}, seg{2100, "P", 2100, false}))

	if got := startsOf(reqs(r, "lrc", "P")); !slices.Equal(got, []int{2000}) {
		t.Errorf("取词在 %v，期望只在 2000ms", got)
	}
	evs := expectTick(t, r, 2100, "pause st:paused")
	expectAt(t, evs[0], "playback_pause", "P", 2100, 2.1)
	evs = expectTick(t, r, 2300, "all pause lu0")
	expectAt(t, evs[0], "all_lyrics", "P", 2300, 2.1)
	expectAt(t, evs[1], "playback_pause", "P", 2300, 2.1)
	if dls := r.downloadCalls(); len(dls) != 1 || dls[0].at != 2400 || dls[0].url != buildCoverURL("T002", "AMP", 800) {
		t.Errorf("封面下载 %+v，期望 2400ms 起一次", dls)
	}
}

// abSongs 是 S18～S21 的歌：A 取词 1000 ms，B 取词 200 ms，取封面都为 50 ms、带地址。
func abSongs() map[string]replaySong {
	return map[string]replaySong{
		"A": idSong(replayTry{lines: linesA, fetchMs: 1000, coverMs: 50, albumMid: "AMA"}),
		"B": idSong(replayTry{lines: linesB, fetchMs: 200, coverMs: 50, albumMid: "AMB"}),
	}
}

// TestAsyncHeldTicksDoNotLand 是 S18（设计 §6.3「不落地的拍」、§6.10 #202；主会话核定 §6 第 2 条）：A 在 60 s 处认领，取词
// 1000 ms；900 ms 那一拍读数跳到 300（此后停在 300）进入暂扣，不换歌。结果在 1000、1050 ms 送达，暂扣的 900～1200 ms 各拍
// 没有事件；放行拍（暂扣起点加 400 ms，1300 ms）依次 playback_resume(0.3)（按回跳补发）与两行的 all_lyrics(0.3)，A 的封面
// 在这一拍起下载（下载桩耗时为 0，带图的回写随即记在这一拍）。
//
// 变异自证（隔离副本实测）：qqmusic.go 里落地点挪到暂扣判定之前（V12）：暂扣中的 1000 ms 那一拍即落地，本例红；
// TestRunSessionFetchWiring 以 W5 同报。
func TestAsyncHeldTicksDoNotLand(t *testing.T) {
	needAsyncFetch(t)
	r := newReplay(t, 0, abSongs())
	r.run(0, 1500, 100, segs(seg{0, "A", 60000, true}, seg{900, "A", 300, false}))

	for ms := 900; ms <= 1200; ms += 100 {
		expectTick(t, r, ms, "")
	}
	evs := expectTick(t, r, 1300, "resume all info+img") // 封面图下载桩耗时为 0，回写也记在这一拍

	expectAt(t, evs[0], "playback_resume", "A", 1300, 0.3)
	expectAt(t, evs[1], "all_lyrics", "A", 1300, 0.3)
	expectLanded(t, r, 1300, "A", 2)
	if dls := r.downloadCalls(); len(dls) != 1 || dls[0].at != 1300 {
		t.Errorf("封面下载 %+v，期望放行拍 1300ms 起一次", dls)
	}
}

// TestAsyncSwitchDuringHoldDrops 是 S19（设计 §6.2「何时作废」、§6.10 #202）：同 S18，A 的结果在暂扣中（1000、1050 ms）送达，
// 1100 ms 那一拍在暂扣中认领 B（读数归零）。认领即作废 A 的尝试、清掉通道里 A 的两条结果：A 全程没有带行的 all_lyrics，A 的
// 封面不下载；B 照常，1300 ms 落地三行，下载 B 的封面。A 的两个请求都已返回，不算取消。
//
// 变异自证（隔离副本实测）：V12（同 S18）：A 在暂扣中的 1000 ms 那一拍落地，本例红。
func TestAsyncSwitchDuringHoldDrops(t *testing.T) {
	needAsyncFetch(t)
	r := newReplay(t, 0, abSongs())
	r.run(0, 1800, 100, segs(seg{0, "A", 60000, true}, seg{900, "A", 300, false}, seg{1100, "B", 0, true}))

	for _, c := range reqs(r, "", "A") {
		if c.canceled {
			t.Errorf("A 的请求 %+v 已在暂扣中返回，不应标为取消", c)
		}
	}
	if n := len(reqs(r, "cover", "A")); n != 1 {
		t.Errorf("A 的取封面 %d 次，期望 1 次（结果送达而不落地）", n)
	}
	expectTick(t, r, 1100, "st:playing info all")
	expectLanded(t, r, 1300, "B", 3)
	if got, want := downloadURLs(r), []string{buildCoverURL("T002", "AMB", 800)}; !slices.Equal(got, want) {
		t.Errorf("封面下载 %v，期望只有 B 的 %v", got, want)
	}
}

// TestAsyncProgressWaitThenSwitchDrops 是 S20（设计 §6.3「不落地的拍」、§6.2；#96）：A 在 10 s 处认领、取词 1000 ms；800 ms
// 那一拍歌名变 B 而读数仍接着 A 走（10800，进度没换过来），等进度；1200 ms 读数归零，认领 B。等进度的 800～1100 ms 各拍没有
// 事件，A 在 1000、1050 ms 送达的结果不落地；认领 B 时被丢弃：A 全程没有带行的 all_lyrics、封面不下载；B 照常在 1400 ms 落地
// 三行。
//
// 变异自证（隔离副本实测，补充）：qqmusic.go 里落地点挪到换歌分支之前（读到元数据、记下 sampleTime 之后即落地）：等进度中的
// 1000 ms 那一拍 A 即落地，本例红；TestRunSessionFetchWiring 以 W5 同报。
func TestAsyncProgressWaitThenSwitchDrops(t *testing.T) {
	needAsyncFetch(t)
	r := newReplay(t, 0, abSongs())
	r.run(0, 2000, 100, segs(seg{0, "A", 10000, true}, seg{800, "B", 10800, true}, seg{1200, "B", 0, true}))

	for ms := 800; ms <= 1100; ms += 100 {
		expectTick(t, r, ms, "")
	}
	expectTick(t, r, 1200, "st:playing info all")
	expectLanded(t, r, 1400, "B", 3)
	if got, want := downloadURLs(r), []string{buildCoverURL("T002", "AMB", 800)}; !slices.Equal(got, want) {
		t.Errorf("封面下载 %v，期望只有 B 的 %v", got, want)
	}
}

// TestAsyncProgressWaitBackToClaimedLands 是 S21（设计 §6.2「不作废」、§6.3）：A 在 10 s 处认领、取词 1000 ms；600 ms 那一拍
// 歌名变 B（读数接着走，等进度），900 ms 回到 A。等待作废而尝试不作废：A 在 1000 ms 那一拍照常落地两行，封面照常下载；取词
// 恰一次、没有取消；B 全程没有认领。
//
// 变异自证（隔离副本实测，补充）：qqmusic.go 里作废挪到换歌分支开头（等进度之前，歌名一变即作废）：A 的取词在 600 ms 取消、
// 全程不落地，本例红；TestRunSessionFetchWiring 以 W3 同报。
func TestAsyncProgressWaitBackToClaimedLands(t *testing.T) {
	needAsyncFetch(t)
	r := newReplay(t, 0, abSongs())
	r.run(0, 1500, 100, segs(seg{0, "A", 10000, true}, seg{600, "B", 10600, true}, seg{900, "A", 10900, true}))

	if lrc := reqs(r, "lrc", ""); len(lrc) != 1 || lrc[0].song != "A" || lrc[0].canceled {
		t.Errorf("取词请求 %+v，期望只有 A 的一次、不取消", lrc)
	}
	expectLanded(t, r, 1000, "A", 2)
	if got, want := downloadURLs(r), []string{buildCoverURL("T002", "AMA", 800)}; !slices.Equal(got, want) {
		t.Errorf("封面下载 %v，期望 A 的 %v", got, want)
	}
	for _, e := range r.allEvents() {
		if e.song == "B" {
			t.Errorf("%v：B 没有认领", e)
		}
	}
}

// midWaitSongs 是 S41、S42 的歌（v20.05，按 songmid 取词）：A 的 songid 100、songmid 003A，在线两行（linesA），取词 fetchMs；
// B 的 songmid 自 idsAt 起才读得到（idsAt 为 0 即一直读不到），在线三行（linesB），取词 300 ms。取封面都为 50 ms。
func midWaitSongs(fetchMs, idsAt int) map[string]replaySong {
	return map[string]replaySong{
		"A": {durMs: 200000, singer: "S", sid: 100, smid: "003A", tries: []replayTry{{lines: linesA, fetchMs: fetchMs, coverMs: 50}}},
		"B": {durMs: 180000, singer: "S", pending: true, idsAt: idsAt, smid: "003B", tries: []replayTry{{lines: linesB, fetchMs: 300, coverMs: 50}}},
	}
}

// midWaitEnv 是 S41、S42 的读取者：关联表有 A 的 mid 键条目，QQ 内存里 A 的记录是同一写法，A 认领后即给出关联歌词
// （assocLines，1.0 s、3.0 s 两行）；B 没有条目。
func midWaitEnv() *readerEnv {
	e := recordEnv(assocItem{song: midURL("003A"), lyric: lyrOK})
	e.mem.play("A", midURL("003A"), "003A")
	return e
}

// lyricUpdates 是各条 lyric_update 的「歌:行号@拍」。
func lyricUpdates(r *replay) []string {
	out := []string{}
	for _, e := range r.allEvents() {
		if e.typ == "lyric_update" {
			out = append(out, fmt.Sprintf("%s:%d@%d", e.song, e.idx, e.ms))
		}
	}
	return out
}

// TestAsyncSongMidWaitBackToClaimedKeepsLyrics 是 S41（设计 §6.3「不落地的拍」；终审修复）：v20.05，A 在 0 ms 认领（读数自 0 起
// 随墙钟走），读取者随即给出关联歌词，显示关联的两行；500 ms 那一拍歌名变 B 而 B 的 songmid 读不到，等 songMid（B 的读数自 0
// 起，不算进度没换过来）；800 ms 歌名回到 A（读数 800，接着走）。A 的在线结果分三种时序：
//   - 落地在等待之前（取词 300 ms，300 ms 那一拍落地）；
//   - 在等待中送达（取词 700 ms），等待拍不落地，切回的 800 ms 那一拍落地；
//   - 在切回之后送达（取词 1200 ms），1200 ms 那一拍落地。
//
// 三例一样：等 songMid 的拍不清 A 的歌词与显示状态（等待拍不做行匹配，500～700 ms 没有事件），切回之后 A 的关联歌词照常按行
// 推进（1000 ms 第 0 行、3000 ms 第 1 行）；在线结果落地时指纹不变、显示非空，不重发。全程 all_lyrics 恰两条（认领拍的空的与
// 关联的两行），没有 index:-1；A 的取词恰一次、未取消，B 全程没有认领。
//
// 变异自证（隔离副本实测）：qqmusic.go 里恢复等 songMid 开始时清 currentLyrics 与 lastLineIdx（终审之前的写法）：三例红——「落地在
// 等待之前」切回之后不再有 lyric_update；另两例落地时按空的 currentLyrics 发出空的 all_lyrics 与 index:-1，之后不再有歌词。源码门禁
// 无一同报。
func TestAsyncSongMidWaitBackToClaimedKeepsLyrics(t *testing.T) {
	needAsyncFetch(t)
	for _, c := range []struct {
		name    string
		fetchMs int
	}{
		{"落地在等待之前", 300},
		{"在等待中送达", 700},
		{"在切回之后送达", 1200},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newReplay(t, 0, midWaitSongs(c.fetchMs, 0))
			r.reader = midWaitEnv()
			r.usesSongMid = true
			r.run(0, 3500, 100, segs(seg{0, "A", 0, true}, seg{500, "B", 0, true}, seg{800, "A", 800, true}))

			for ms := 500; ms <= 700; ms += 100 {
				expectTick(t, r, ms, "")
			}
			var alls []replayEvent
			for _, e := range r.allEvents() {
				if e.typ == "all_lyrics" {
					alls = append(alls, e)
				}
			}
			if len(alls) != 2 || alls[0].ms != 0 || lyricCount(alls[0]) != 0 || !slices.Equal(lyricsLines(alls[1]), assocLines) {
				t.Errorf("all_lyrics %v，期望恰两条：0ms 认领的空的、关联的两行\n全部：%s", alls, r.shapeAll())
			}
			if got, want := lyricUpdates(r), []string{"A:0@1000", "A:1@3000"}; !slices.Equal(got, want) {
				t.Errorf("lyric_update %v，期望 %v（切回之后关联歌词照常推进，没有 index:-1）", got, want)
			}
			if lrc := reqs(r, "lrc", ""); len(lrc) != 1 || lrc[0].song != "A" || lrc[0].canceled {
				t.Errorf("取词请求 %+v，期望只有 A 的一次、不取消", lrc)
			}
			for _, e := range r.allEvents() {
				if e.song == "B" {
					t.Errorf("%v：B 没有认领", e)
				}
			}
		})
	}
}

// TestAsyncSongMidWaitThenClaimClears 是 S42（S41 的对照；设计 §6.4 第 2 步）：同 S41 的 A（取词 1200 ms，B 认领时仍在飞）；500 ms
// 那一拍歌名变 B（读数自 900 起走，不算进度没换过来），B 的 songmid 自 700 ms 起读得到。500、600 ms 等 songMid、没有事件；700 ms
// 认领 B：宣告三条（空的 all_lyrics），A 的取词取消；700～900 ms 不按 A 的关联歌词、B 的进度发 lyric_update（B 的读数 1100 起已过
// A 第 0 行的 1.0 s）；B 的在线三行在 1000 ms 落地，同拍宣告第 0 行。
//
// 变异自证（隔离副本实测）：qqmusic.go 里认领分支不清 currentLyrics（删去「lyricsPending = true」之后的 currentLyrics = nil）：700 ms
// 那一拍即按 A 的关联歌词发 lu0，本例红；S34（TestAsyncNoStaleLineMatchAfterClaim）与 #96、#202 的回放用例多例同红，源码门禁无一
// 同报。恢复等 songMid 开始时的清空（S41 的变异）：本例绿。
func TestAsyncSongMidWaitThenClaimClears(t *testing.T) {
	needAsyncFetch(t)
	r := newReplay(t, 0, midWaitSongs(1200, 700))
	r.reader = midWaitEnv()
	r.usesSongMid = true
	r.run(0, 1500, 100, segs(seg{0, "A", 0, true}, seg{500, "B", 900, true}))

	expectTick(t, r, 500, "")
	expectTick(t, r, 600, "")
	evs := expectTick(t, r, 700, "st:playing info all")
	if lyricCount(evs[2]) != 0 {
		t.Errorf("认领 B 的 all_lyrics 有 %d 行，期望为空", lyricCount(evs[2]))
	}
	if lrc := reqs(r, "lrc", "A"); len(lrc) != 1 || !lrc[0].canceled || lrc[0].end != 700 {
		t.Errorf("A 的取词请求 %+v，期望一次、700ms 认领 B 时取消", lrc)
	}
	if shown := shownTexts(r); len(shown) != 2 || !slices.Equal(shown[0], assocLines) {
		t.Errorf("发出的歌词 %q，期望先是 A 的关联、后是 B 的在线", shown)
	}
	alls := lyricAlls(r)
	if len(alls) != 2 || alls[1].ms != 1000 || alls[1].song != "B" || lyricCount(alls[1]) != 3 {
		t.Errorf("带行的 all_lyrics %v，期望第二条为 1000ms B 的三行", alls)
	}
	if got := lyricUpdates(r); len(got) == 0 || got[0] != "B:0@1000" {
		t.Errorf("lyric_update %v，期望第一条为 1000ms B 的第 0 行（认领 B 之后不按 A 的歌词发）", got)
	}
}

// TestAsyncMetaReadFailTicksDoNotLand 是 S28（设计 §6.3「不落地的拍」）：A 取词 1000 ms，结果在 1000、1050 ms 送达；1000、1100 ms
// 两拍读元数据失败。这两拍没有事件；1200 ms 那一拍落地两行、起下载。
//
// 变异自证（隔离副本实测，补充）：qqmusic.go 里读元数据失败的一支也落地（continue 之前取尽结果）：1000 ms 那一拍即落地，本例红；
// TestRunSessionAssocWiring 同报。
func TestAsyncMetaReadFailTicksDoNotLand(t *testing.T) {
	needAsyncFetch(t)
	r := newReplay(t, 0, map[string]replaySong{"A": idSong(replayTry{lines: linesA, fetchMs: 1000, coverMs: 50, albumMid: "AMA"})})
	r.run(0, 2000, 100, steady("A"))
	r.miss(1000)
	r.miss(1100)

	expectTick(t, r, 1000, "")
	expectTick(t, r, 1100, "")
	expectLanded(t, r, 1200, "A", 2)
	if dls := r.downloadCalls(); len(dls) != 1 || dls[0].at != 1200 {
		t.Errorf("封面下载 %+v，期望 1200ms 起一次", dls)
	}
}

// fetchArgs 把尝试所用的请求入口 fetchLRCFn、fetchCoverURLFn 换成记录实参的包装（照样发出请求），用例结束时还原。cover 非 nil 时
// 封面结果的详情改为它的返回值。返回读取记录的函数，每条为「lrc(sid,smid)」或「cover(sid,smid)」。
func fetchArgs(t *testing.T, cover func(sid uint32, smid string) (songDetail, bool)) func() []string {
	t.Helper()
	var mu sync.Mutex
	var got []string
	origL, origC := fetchLRCFn, fetchCoverURLFn
	fetchLRCFn = func(ctx context.Context, sid uint32, smid, cookie string, durMs uint32) ([]lyricLine, string, string, error) {
		mu.Lock()
		got = append(got, fmt.Sprintf("lrc(%d,%s)", sid, smid))
		mu.Unlock()
		return origL(ctx, sid, smid, cookie, durMs)
	}
	fetchCoverURLFn = func(ctx context.Context, sid uint32, smid string) (string, songDetail) {
		mu.Lock()
		got = append(got, fmt.Sprintf("cover(%d,%s)", sid, smid))
		mu.Unlock()
		url, det := origC(ctx, sid, smid)
		if cover != nil {
			if d, ok := cover(sid, smid); ok {
				det = d
			}
		}
		return url, det
	}
	t.Cleanup(func() { fetchLRCFn, fetchCoverURLFn = origL, origC })
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(got)
	}
}

// TestAsyncSongMidVersionQueries 是 S31（设计 §6.1、§6.6 第 1 步；同改动前的同步请求）：v20.05（按 songmid 取词、取封面）。A 的
// 读数为 SongID 12345、SongMid MidA，认领尝试的取词与取封面实参都为 (12345, MidA)。1000 ms 换到 P：读数的 songmid 一直为空，
// 等 songMid 500 ms 后于 1500 ms 认领（编号缺位），当拍补取块扫堆得 MidB，补取尝试的实参为 (0, MidB)（结构体 songid 是伪值，
// 置 0）。P 的封面结果按所查编号 (0, MidB) 写入：响应核验得 songid，与 assocKey 的 songmid 对上即写已得，读取者不兜底。
// 反例：封面详情核验不过时写不上已得，补取成功之后经 exhaustDetail 记为已失败，读取者按 MidB 兜底一次（在封面结果落地的
// 1600 ms）。实参经包装 fetchLRCFn、fetchCoverURLFn 记下（夹具的请求记录只看得到 songmid）。
//
// 变异自证（隔离副本实测）：
//   - qqmusic.go 里认领尝试的 sid 改用置 0 之后的局部 sid（补充）：实参成了 (0, MidA)，两个子例红；源码门禁无一同报。
//   - qqmusic.go 里封面结果落地不写详情结果（删去 landFetch 里 applyDetail 的写入）：「核验得 songid」一例补取之后经
//     exhaustDetail 记为已失败、读取者 1.6 s 兜底，本例红；TestRunSessionAssocWiring 同报。
func TestAsyncSongMidVersionQueries(t *testing.T) {
	needAsyncFetch(t)
	for _, c := range []struct {
		name     string
		cover    func(sid uint32, smid string) (songDetail, bool)
		fallback []int
	}{
		{"核验得 songid", nil, nil},
		{"核验不过", func(_ uint32, smid string) (songDetail, bool) { return failedSeen, smid == "MidB" }, []int{1600}},
	} {
		t.Run(c.name, func(t *testing.T) {
			args := fetchArgs(t, c.cover)
			e := fillEnv()
			r := newReplay(t, 0, map[string]replaySong{
				"A": {durMs: 200000, singer: "S", sid: 12345, smid: "MidA",
					tries: []replayTry{{lines: linesA, coverMs: 50}}},
				"P": {durMs: 180000, singer: "S", pending: true, smid: "MidB",
					tries: []replayTry{{lines: linesB, coverMs: 50}}},
			})
			r.reader = e
			r.usesSongMid, r.heapMid = true, true
			r.heap = func(_ int, durMs uint32) (string, int) {
				if durMs == 180000 {
					return "MidB", 0
				}
				return "", 0
			}
			r.run(0, 2500, 100, segs(seg{0, "A", 0, true}, seg{1000, "P", 0, true}))
			snap := snapReader(r, e, 2500)

			r.calls()
			want := []string{"lrc(12345,MidA)", "cover(12345,MidA)", "lrc(0,MidB)", "cover(0,MidB)"}
			if got := args(); !slices.Equal(got, want) {
				t.Errorf("请求实参 %v，期望 %v", got, want)
			}
			if got := startsOf(reqs(r, "lrc", "")); !slices.Equal(got, []int{0, 1500}) {
				t.Errorf("取词在 %v，期望认领 A 0ms、补取 P 1500ms", got)
			}
			wantTimes(t, "读取者按 songmid 的兜底请求", snap.byMid, ms(c.fallback...))
			wantTimes(t, "读取者按 songid 的兜底请求", snap.byID, nil)
		})
	}
}

// TestAsyncLandOnPlaceholderTickUsesOrigin 是 S33（设计 §6.2「发起时记下的输入」）：song-info-keep-first 关；认领 A（歌手 S、时长
// 200 s），取词 300 ms，歌词标签歌名为空、歌手 TagS；300 ms 那一拍读到窗口占位串「QQ音乐」（歌手空、时长 0），结果在这一拍
// 落地。补发的 song_info_update 为 (A, TagS, 「A - S」)：歌名回退到发起时记下的内存歌名，不是占位串；落地的 all_lyrics 时长
// 为 200（发起时的），全程 all_lyrics 恰两条（认领拍的空的与落地的），没有因时长多发的。
//
// 变异自证（隔离副本实测）：qqmusic.go 里落地取落地拍的读数（V18，landFetch(m, jobs.origin) 之前把 origin 的歌名、歌手、时长
// 换成本拍的 meta）：补发的歌名成了「QQ音乐」、all_lyrics 的时长为 0，本例红；TestRunSessionFetchWiring 以 W5 同报（改的是落地
// 循环的调用处；在 landFetch 里直接引用 meta 的写法编译不过，只在门禁自测里由 W11 报出）。
func TestAsyncLandOnPlaceholderTickUsesOrigin(t *testing.T) {
	needAsyncFetch(t)
	r := newReplay(t, 0, map[string]replaySong{
		"A": idSong(replayTry{lines: linesA, lrcSinger: "TagS", fetchMs: 300, coverMs: 50}),
	})
	r.keepFirstOff = true
	r.run(0, 1000, 100, segs(seg{0, "A", 0, true}, seg{300, "QQ音乐", 300, true}, seg{400, "A", 400, true}))

	evs := tickEvents(r, 300)
	if s := shapeAllOf(evs); !strings.HasPrefix(s, "info all") {
		t.Fatalf("300ms 那一拍 %q，期望以 info、all 开头；全部：%s", s, r.shapeAll())
	}
	if d := evs[0].data.(*player.SongInfo); d.Name != "A" || d.Singer != "TagS" || d.Title != "A - S" || d.Cover != "" {
		t.Errorf("落地补发的 song_info_update %+v，期望 A、TagS、「A - S」", d)
	}
	if d := evs[1].data.(*player.AllLyricsData); d.Duration != 200 || d.Count != 2 {
		t.Errorf("落地的 all_lyrics 时长 %v、%d 行，期望 200、2 行", d.Duration, d.Count)
	}
	n := 0
	for _, e := range r.allEvents() {
		if e.typ == "all_lyrics" {
			n++
		}
	}
	if n != 2 {
		t.Errorf("all_lyrics %d 条，期望 2 条；全部：%s", n, r.shapeAll())
	}
}

// TestAsyncResumeWhileClaimInFlight 是 RF4（实施计划 Review Focus 第 4 条；设计 §6.7、§6.10 #227）：有标志；认领尝试的取词 3000 ms
// 失败、取封面 100 ms（3100 ms 落地）；1～2 s 暂停（读数停在 1000）。2000 ms 判恢复时补取未了结而重开窗口，但尝试在飞：
// 2000～3100 ms 不发起补取、不放弃；3100 ms 封面结果落地才开窗（这一拍的补取块在落地之前）；其后补取每次失败，按 500 ms 节流
// 在 3200、3700、4200、4700 ms 发起。
//
// 变异自证（隔离副本实测）：V7（同 S10）：编号就绪的认领拍不开窗，补取块在尝试在飞时照进，0 ms 即放弃（Warn）、此后不再补取，
// 本例红。
func TestAsyncResumeWhileClaimInFlight(t *testing.T) {
	needAsyncFetch(t)
	r := newReplay(t, 0, map[string]replaySong{
		"A": idSong(replayTry{lrcErr: true, fetchMs: 3000, coverMs: 100}, replayTry{lrcErr: true}),
	})
	playing, paused := flagged(r)
	r.stateAt = flags(0, playing, 1000, paused, 2000, playing)
	r.run(0, 5000, 100, segs(seg{0, "A", 0, true}, seg{1000, "A", 1000, false}, seg{2000, "A", 1000, true}))

	expectPR(t, r, 0, pr{"pause", 1000, 1.0}, pr{"resume", 2000, 1.0})
	if got := startsOf(reqs(r, "lrc", "A")); !slices.Equal(got, []int{0, 3200, 3700, 4200, 4700}) {
		t.Errorf("取词在 %v，期望认领 0ms，补取 3200、3700、4200、4700ms", got)
	}
	if w := backfillTimeouts(r); len(w) != 0 {
		t.Errorf("补取超时的 Warn 在 %v，期望没有", w)
	}
}
