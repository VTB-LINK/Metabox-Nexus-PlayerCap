package qqmusic

// 本文件只测 #220 后台取词、取封面的结果落地时的歌名、歌词、封面、RUM 与读取者的交接
// （doc/design/qqmusic-async-fetch-220-design.md §6.5、§6.6、§6.9、§6.10；§7.4 的 S17、S22～S27、S35～S40，与实施计划 Review Focus
// 第 3、5 条 RF3、RF5）。全部经 sessionreplay_test.go 的夹具驱动真 runSession。
//
// 除另注：拍长 100 ms，读数随墙钟每拍前进 100 ms，歌 A 的歌手为 S、时长 200 s，在线两行（linesA）。取封面耗时除另注外取 50 ms
// （同 asyncorder_test.go）。认领尝试取词失败时其取词耗时为 0、取封面 50 ms：两条结果都在 100 ms 那一拍落地，补取窗口自这一拍
// 开，100 ms 之后的第一拍（200 ms）发起第一次补取（同 asyncidentity_test.go 的 S12）。封面地址按专辑 mid 拼出（coverOf）。
//
// 会话的 coverGen 读不到：封面回写所用的代次从 RUM 的 pending.coverGen（rumAt）与 EmitForGen 是否拦下回写两面看。
//
// 变异自证在隔离副本里逐条注入、跑全包，结果记在各用例的注释里。注明「qqmusic.go 里」的写在 runSession 里，同报的源码门禁
// 一并记下（门禁自测因所改写的原文不在而报「自测失效」的不算同报）；V24～V27 写在 startCover 里（生产函数）。

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"Metabox-Nexus-PlayerCap/i18n"
	"Metabox-Nexus-PlayerCap/player"
)

// coverOf 是专辑 mid 的封面地址（夹具的取封面响应按它拼出）。
func coverOf(mid string) string { return buildCoverURL("T002", mid, 800) }

// infoEvents 返回全部 song_info_update。
func infoEvents(r *replay) []replayEvent {
	var out []replayEvent
	for _, e := range r.allEvents() {
		if _, ok := e.data.(*player.SongInfo); ok {
			out = append(out, e)
		}
	}
	return out
}

// infoOf 是 song_info_update 的载荷。
func infoOf(e replayEvent) *player.SongInfo { return e.data.(*player.SongInfo) }

// imgInfos 返回带图的 song_info_update。
func imgInfos(r *replay) []*player.SongInfo {
	var out []*player.SongInfo
	for _, e := range infoEvents(r) {
		if d := infoOf(e); d.CoverBase64 != "" {
			out = append(out, d)
		}
	}
	return out
}

// noImgInfos 返回不带图的 song_info_update（含认领拍的宣告与带地址而图为空串的）。
func noImgInfos(r *replay) []replayEvent {
	var out []replayEvent
	for _, e := range infoEvents(r) {
		if infoOf(e).CoverBase64 == "" {
			out = append(out, e)
		}
	}
	return out
}

// expectNoCoverWriteBack 核对没有一条 song_info_update 带地址 url。
func expectNoCoverWriteBack(t *testing.T, r *replay, url string) {
	t.Helper()
	for _, e := range infoEvents(r) {
		if infoOf(e).Cover == url {
			t.Errorf("%v %+v：不应有带 %s 的回写", e, infoOf(e), url)
		}
	}
}

// expectOneImg 核对带图的回写恰一条：地址 url，歌名、歌手、标题如所给。
func expectOneImg(t *testing.T, r *replay, url, name, singer, title string) {
	t.Helper()
	img := imgInfos(r)
	if len(img) != 1 || img[0].Cover != url || img[0].Name != name || img[0].Singer != singer || img[0].Title != title {
		t.Errorf("带图的回写 %+v，期望恰一条：%s、%s、%s、「%s」", img, url, name, singer, title)
	}
}

// dlsByStart 是各次封面图下载，按发起的先后排（夹具按返回的先后记下）。
func dlsByStart(r *replay) []replayDL {
	d := slices.Clone(r.downloadCalls())
	slices.SortStableFunc(d, func(a, b replayDL) int { return a.at - b.at })
	return d
}

// expectRUM 取 ms 处的 RUM 快照；取不到即失败。
func expectRUM(t *testing.T, r *replay, ms int) qqPendingTrack {
	t.Helper()
	p, ok := r.rum(ms)
	if !ok {
		t.Fatalf("%dms 处没有 RUM 快照", ms)
	}
	return p
}

// lyricsLines 返回 all_lyrics 的行（原文|翻译）。
func lyricsLines(e replayEvent) []string {
	var out []string
	for _, l := range e.data.(*player.AllLyricsData).Lyrics {
		out = append(out, l.Text+"|"+l.SubText)
	}
	return out
}

// failBackfill 是认领尝试取词失败（取封面地址 u1）、补取成功（地址 u2、歌词标签 tagName、tagSinger）的歌 A；补取的取词 1000 ms、
// 取封面 coverMs。按文件头的时序：认领尝试 100 ms 落地，补取 200 ms 发起、1200 ms 落地，封面结果在 1200 + coverMs 之后的第一拍。
func failBackfill(u1, u2, tagName, tagSinger string, coverMs int) map[string]replaySong {
	return map[string]replaySong{"A": idSong(
		replayTry{lrcErr: true, coverMs: 50, albumMid: u1},
		replayTry{lines: linesA, lrcName: tagName, lrcSinger: tagSinger, fetchMs: 1000, coverMs: coverMs, albumMid: u2},
	)}
}

var (
	outU1 = player.CoverOutcome{Action: player.CoverActionResized800, DurationMs: 11}
	outU2 = player.CoverOutcome{Action: player.CoverActionResized800, DurationMs: 22}
)

// TestAsyncReopenKeepsAttempt 是 S17（设计 §6.1「不去重」、§6.2「不作废」、§6.10 #245）：认领「百」（songid 100）的取词 1500 ms、
// 取封面 150 ms（封面结果 1700 ms 落地，避开读取者 X + 1 s 的复扫，见夹具的疑虑第 6 条）；读取者的关联表有 id 100 的两种写法（id 键 → 关联 B，stream12 → 关联 C），QQ 内存里本首的记录起初是表里没有的
// stream4 写法（读取者给出在线），在重开前一拍改为 id 键。三个子例各在尝试在飞时重开一次：
//   - R1：有标志，400 ms 那一拍读到载入值（由无到有）；
//   - R2：读数在 400 ms 回到开头，暂扣 400 ms，800 ms 放行按回跳补发；
//   - R3：有标志，300 ms 暂停（读数停在 300），600 ms 恢复（暂停在开头 1 秒以内）。
//
// 重开不作废尝试：取词请求恰一次、未取消，1500 ms 返回；结果照常落地，1700 ms 封面结果落地即起下载。读取者按新代次（1，1）再读一轮
// 当前歌曲记录：扫描在 0 ms 与重开的那一拍 X、其后 X + 1 s（本代次第 0、1 秒）；新代次认出的关联 B 照常应用，在 X 或下一拍发出、
// 早于原代次 1 s 的复扫，此后一直是 B（在线落地不重发）。反例：在线的两行一次也不显示（关联优先）。
//
// 变异自证（隔离副本实测）：
//   - qqmusic.go 里重开时作废在飞的尝试（补充，reopenSong 开头加 jobs.stop()）：三个子例的取词都在重开那一拍取消、不再落地，本例红；
//     assocwiring_test.go 的 TestRunSessionAssocWiring 与 TestRunSessionFetchWiring（W3）同报。
//   - 取词成功一律重发（V9）：在线落地时按显示的关联 B 重发一条，三个子例红；TestRunSessionAssocWiring 与 TestRunSessionFetchWiring
//     （W10）同报。
func TestAsyncReopenKeepsAttempt(t *testing.T) {
	needAsyncFetch(t)
	for _, c := range []struct {
		name string
		x    int // 重开的那一拍
		set  func(r *replay)
	}{
		{"R1 载入值由无到有", 400, func(r *replay) {
			playing, _ := flagged(r)
			r.stateAt = flags(0, playing, 400, int(r.spec.Loading[0]), 500, playing)
			r.run(0, 2000, 100, steady("百"))
		}},
		{"R2 暂扣放行按回跳补发", 800, func(r *replay) {
			r.run(0, 2000, 100, segs(seg{0, "百", 30000, true}, seg{400, "百", 0, true}))
		}},
		{"R3 暂停在开头 1 秒以内后恢复", 600, func(r *replay) {
			playing, paused := flagged(r)
			r.stateAt = flags(0, playing, 300, paused, 600, playing)
			r.run(0, 2000, 100, segs(seg{0, "百", 0, true}, seg{300, "百", 300, false}, seg{600, "百", 300, true}))
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := reopenEnv(reopenS4)
			r := newReplay(t, 0, map[string]replaySong{"百": {durMs: 200000, singer: "S", sid: 100, smid: "003M",
				tries: []replayTry{{lines: linesA, fetchMs: 1500, coverMs: 150, albumMid: "AM"}}}})
			r.reader = e
			c.set(r)
			r.at(c.x-100, func() { reopenRecord(e, idURL(100)) })
			snap := snapReader(r, e, 2000)

			if lrc := reqs(r, "lrc", ""); len(lrc) != 1 || lrc[0].at != 0 || lrc[0].end != 1500 || lrc[0].canceled {
				t.Errorf("取词请求 %+v，期望恰一次、0ms 发起、1500ms 返回、未取消", lrc)
			}
			if dls := r.downloadCalls(); len(dls) != 1 || dls[0].url != coverOf("AM") || dls[0].at != 1700 {
				t.Errorf("封面下载 %+v，期望 1700ms 封面结果落地即起一次", dls)
			}
			wantTimes(t, "扫描当前歌曲记录", snap.scans, ms(0, c.x, c.x+1000))
			shown := shownTexts(r)
			if len(shown) != 1 || !slices.Equal(shown[0], assocLines2) {
				t.Fatalf("发出的歌词 %q，期望只有关联 B 一份", shown)
			}
			b := lyricAlls(r)[0]
			if b.ms < c.x || b.ms > c.x+100 {
				t.Errorf("关联 B 在 %dms 发出，期望在重开的 %dms 或下一拍", b.ms, c.x)
			}
		})
	}
}

// TestAsyncOnlineAfterLocalNoResend 是 S22（设计 §6.5 第 4 步、§6.8 M 行）：「匹配名」有编号，关联表另有本地条目 F 且 QQ 开着它；
// 读取者的占用查询阻塞到 250 ms，300 ms 那一拍发出本地 F 的两行（与在线的不同）。在线取词 1000 ms 落地：显示的那份不变、非空、
// 时长不变，不重发；1100 ms 封面结果落地即起下载（结果照常落地）。全程 all_lyrics 恰两条：认领拍的空的与 F。
// 反例：1000 ms 那一拍没有 all_lyrics；在线的行一次也不显示。
//
// 变异自证（隔离副本实测）：qqmusic.go 里取词成功一律重发（V9，shouldShowLanded 的调用之后加 || true）：1000 ms 那一拍按显示的 F
// 重发一条，本例红；assocwiring_test.go 的 TestRunSessionAssocWiring 与 TestRunSessionFetchWiring（W10）同报，reopenreread_test.go 的 TestClaimTakesLocalResultWithIDs
// （取词返回之前给出）与 S17 同红；landdecision_test.go 的 P1 不涉及（改的是调用处）。
func TestAsyncOnlineAfterLocalNoResend(t *testing.T) {
	needAsyncFetch(t)
	e := widEnv(widItemF)
	var g gate
	e.beforeStart = g.arm
	e.rm.fn = func(paths []string) ([]uint32, error) {
		g.wait()
		return openBy([]string{widF}, testQQPID)(paths)
	}
	r := newReplay(t, 0, map[string]replaySong{widMatch: {durMs: 200000, singer: "S", sid: widID, smid: widMid,
		tries: []replayTry{{lines: linesA, fetchMs: 1000, coverMs: 50, albumMid: "AM"}}}})
	r.reader = e
	r.run(0, 2000, 100, steady(widMatch))
	r.at(250, g.release)

	var alls []replayEvent
	for _, ev := range r.allEvents() {
		if ev.typ == "all_lyrics" {
			alls = append(alls, ev)
		}
	}
	if len(alls) != 2 || alls[0].ms != 0 || lyricCount(alls[0]) != 0 || alls[1].ms != 300 || !slices.Equal(lyricsLines(alls[1]), widLines) {
		t.Fatalf("all_lyrics %v，期望恰两条：0ms 认领的空的、300ms 本地 F 的两行\n全部：%s", alls, r.shapeAll())
	}
	if lrc := reqs(r, "lrc", widMatch); len(lrc) != 1 || lrc[0].end != 1000 {
		t.Errorf("取词请求 %+v，期望恰一次、1000ms 返回", lrc)
	}
	if dls := r.downloadCalls(); len(dls) != 1 || dls[0].at != 1100 {
		t.Errorf("封面下载 %+v，期望 1100ms 封面结果落地即起一次", dls)
	}
}

// TestAsyncOnlinePureMusic 是 S23（设计 §6.5 第 4 步、§6.8「纯音乐」行、§6.10 #248）：编号就绪，在线取词 300 ms 返回 0 行。
//   - a 无本地条目（关联表只有别的歌的在线条目）：300 ms 落地那一拍 all_lyrics（count 0）加 lyric_update(index:-1)。
//   - b 关联表有本地条目 F、读取者的占用查询阻塞到 3 s（1 s 内不给结论）：300 ms 落地那一拍不发（未决）；1.0 s 到期的那一拍
//     （不晚于 1.0 s 加一拍）发 all_lyrics（count 0）与 index:-1，恰一次。
//
// 两例认领拍都只有空的 all_lyrics，不带 index:-1；index:-1 全程恰一条。
//
// 变异自证（隔离副本实测，补充）：qqmusic.go 里 showLyrics 对「没有结论而显示为空」不再返回（删去 undecided && len(currentLyrics) == 0
// 一支）：b 在 300 ms 那一拍多发一条空的 all_lyrics，本例红（a 绿）；TestRunSessionAssocWiring 同报，RF3 与
// TestAssoc248UndecidedDeadlineUnderLongPoll 的补取一例同红。pollSleep 恒返回 poll：本例绿（拍长 100 ms，1.0 s 本就是拍）。
func TestAsyncOnlinePureMusic(t *testing.T) {
	needAsyncFetch(t)
	for _, c := range []struct {
		name   string
		env    func() (*readerEnv, func())
		landAt string // 300 ms 那一拍的形状
		luAt   [2]int // index:-1 所在拍的范围
	}{
		{"a 无本地条目", func() (*readerEnv, func()) {
			return recordEnv(assocItem{song: midURL("003Other"), lyric: lyrOK}), nil
		}, "all lu-1", [2]int{300, 300}},
		{"b 有本地条目、1 s 内无结论", func() (*readerEnv, func()) {
			e := widEnv(widItemF)
			var g gate
			e.beforeStart = g.arm
			e.rm.fn = func([]string) ([]uint32, error) {
				g.wait()
				return nil, nil
			}
			return e, g.release
		}, "", [2]int{1000, 1100}},
	} {
		t.Run(c.name, func(t *testing.T) {
			e, release := c.env()
			r := newReplay(t, 0, map[string]replaySong{widMatch: {durMs: 200000, singer: "S", sid: widID, smid: widMid,
				tries: []replayTry{{lines: nil, fetchMs: 300, coverMs: 50}}}})
			r.reader = e
			r.run(0, 3500, 100, steady(widMatch))
			if release != nil {
				r.at(3000, release)
			}

			claim := expectTick(t, r, 0, "st:playing info all")
			if lyricCount(claim[2]) != 0 {
				t.Errorf("认领拍的 all_lyrics %d 行，期望 0", lyricCount(claim[2]))
			}
			var land []replayEvent
			for _, ev := range tickEvents(r, 300) {
				if ev.typ == "all_lyrics" || ev.typ == "lyric_update" {
					land = append(land, ev)
				}
			}
			if got := shapeOf(land); got != c.landAt {
				t.Errorf("300ms 落地那一拍 %q，期望 %q；全部：%s", got, c.landAt, r.shapeAll())
			}
			var lus []replayEvent
			for _, ev := range r.allEvents() {
				if ev.typ == "lyric_update" && ev.idx == -1 {
					lus = append(lus, ev)
				}
			}
			if len(lus) != 1 || lus[0].ms < c.luAt[0] || lus[0].ms > c.luAt[1] {
				t.Fatalf("index:-1 %v，期望恰一条、在 %d～%dms；全部：%s", lus, c.luAt[0], c.luAt[1], r.shapeAll())
			}
			if got := shapeAllOf(tickEvents(r, lus[0].ms)); !strings.HasPrefix(got, "all lu-1") {
				t.Errorf("index:-1 那一拍 %q，期望 all lu-1", got)
			}
		})
	}
}

// TestAsyncKeepFirstOffTagNames 是 S24（设计 §6.5 第 2 步、§6.8「开关关」行、§9 第 1 项；主会话核定计划 §6 第 3 条）：song-info-keep-first
// 关；内存 A、S，歌词标签「A (Live)」「T」；取词 300 ms、取封面 50 ms，封面图下载 100 ms 成功。300 ms 落地那一拍依次 song_info_update
// （A (Live)、T、「A - S」，不带封面）与两行的 all_lyrics；带图的回写恰一条、为 A (Live)、T、「A - S」；认领拍的宣告之外没有带 A、S
// 的 song_info_update。白盒：RUM 的 pending.coverGen 在 0 ms 认领拍之后为认领代次，300 ms 落地拍之后换成新推进的代次，汇总带的
// 正是这次下载的结果（只有当前代次的结果被 RUM 认）；带图的回写经 EmitForGen 送达，所用代次即新推进的那一个。
// 反例：标题不随歌词标签改写（仍为「A - S」）；认领拍不带封面。
//
// 变异自证（隔离副本实测）：
//   - qqmusic.go 里取词成功落地不推进下载代次（V11，删去 landFetch 的 coverGen = p.NewSongGen()）：对外事件不变，300 ms 之后的
//     pending.coverGen 仍为认领代次，本例红；backfillname_test.go 的 TestBackfillKeepsClaimedNames、rum_test.go 的
//     TestQQRUMBackfillCoverGenRejectsStaleOldCover（其中的源码扫描）与 TestRunSessionFetchWiring（W8）同报。
//   - 推进后不重新绑定（V21）、只在名字变化时推进（V22，写法同 backfillname_test.go：推进挪进 if send、绑定留在原处）：RUM 仍绑在
//     认领代次，本例红；同报同上。
func TestAsyncKeepFirstOffTagNames(t *testing.T) {
	needAsyncFetch(t)
	r := newReplay(t, 0, map[string]replaySong{"A": idSong(
		replayTry{lines: linesA, lrcName: "A (Live)", lrcSinger: "T", fetchMs: 300, coverMs: 50, albumMid: "AM"})})
	r.keepFirstOff = true
	out := player.CoverOutcome{Action: player.CoverActionResized800, DurationMs: 33}
	r.downloads = map[string]replayDownload{coverOf("AM"): {ms: 100, b64: "IMG", outcome: out}}
	r.run(0, 1000, 100, steady("A"))
	r.rumAt(0)
	r.rumAt(300)
	r.rumAt(700)

	land := tickEvents(r, 300)
	if s := shapeAllOf(land); !strings.HasPrefix(s, "info all") {
		t.Fatalf("300ms 那一拍 %q，期望以 info、all 开头；全部：%s", s, r.shapeAll())
	}
	if d := infoOf(land[0]); d.Name != "A (Live)" || d.Singer != "T" || d.Title != "A - S" || d.Cover != "" || d.CoverBase64 != "" {
		t.Errorf("落地补发的 song_info_update %+v，期望 A (Live)、T、「A - S」、不带封面", d)
	}
	if lyricCount(land[1]) != 2 {
		t.Errorf("落地的 all_lyrics %d 行，期望 2", lyricCount(land[1]))
	}
	expectOneImg(t, r, coverOf("AM"), "A (Live)", "T", "A - S")
	for i, e := range infoEvents(r) {
		if d := infoOf(e); i > 0 && d.Name == "A" && d.Singer == "S" {
			t.Errorf("%v %+v：认领拍之后不应有带内存写法 A、S 的 song_info_update", e, d)
		}
	}
	g0, g1, end := expectRUM(t, r, 0), expectRUM(t, r, 300), expectRUM(t, r, 700)
	if g0.coverGen == 0 || g1.coverGen == g0.coverGen {
		t.Errorf("pending.coverGen 认领拍之后 %d、落地拍之后 %d，期望落地时推进到新的代次", g0.coverGen, g1.coverGen)
	}
	if !end.emitted || end.coverGen != g1.coverGen || end.coverOut != out {
		t.Errorf("700ms 的 RUM %+v，期望已发汇总、代次为落地推进的 %d、带这次下载的结果 %+v", end, g1.coverGen, out)
	}
}

// TestAsyncBackfillSameNamesKeepsCover 是 S25（设计 §6.5 第 2 步与「与现状的差别」、§6.6 第 2 步、§6.8「补取成功、名字不变」行）：
// 认领尝试取词失败，封面 U1 下载 100 ms 成功（100 ms 起、约 200 ms 回写带图的一条，已上屏）；补取 200 ms 发起、1000 ms 成功、名字
// 不变（歌词标签为空即取发起时的内存值），封面结果地址仍为 U1。1200 ms 补取落地那一拍不发 song_info_update、发两行的 all_lyrics；
// 1300 ms 封面结果落地再下载一次 U1，其后恰一条带图的回写（同地址）。全程不带图的 song_info_update 只有认领拍的宣告一条：封面
// 不闪掉，也没有带地址而图为空串的。
//
// 变异自证（隔离副本实测）：
//   - qqmusic.go 里名字不变也补发（V10，if send 改为 if send || true）：1200 ms 那一拍多一条不带封面的 info，本例红；
//     backfillname_test.go 的 TestBackfillKeepsClaimedNames 与 TestRunSessionFetchWiring（W10）同报。
//   - startCover 下载成功时另发一条 cover_base64 为空串的（V26，生产函数）：两次下载各多一条 info+url，本例红；源码门禁不涉及，
//     coverfailemit_test.go 的 TestStartCoverSuccessNoEmptyEvent 与 S1、S37 同红。
func TestAsyncBackfillSameNamesKeepsCover(t *testing.T) {
	needAsyncFetch(t)
	r := newReplay(t, 0, failBackfill("U1", "U1", "", "", 50))
	r.downloads = map[string]replayDownload{coverOf("U1"): {ms: 100, b64: "IMG1", outcome: outU1}}
	r.run(0, 2000, 100, steady("A"))

	if got := startsOf(reqs(r, "lrc", "A")); !slices.Equal(got, []int{0, 200}) {
		t.Fatalf("取词在 %v，期望认领 0ms、补取 200ms", got)
	}
	land := tickEvents(r, 1200)
	for _, e := range land {
		if e.typ == "song_info_update" {
			t.Errorf("%v：补取落地、名字不变，不应补发 song_info_update", e)
		}
	}
	if alls := lyricAlls(r); len(alls) != 1 || alls[0].ms != 1200 || lyricCount(alls[0]) != 2 {
		t.Errorf("带行的 all_lyrics %v，期望 1200ms 恰一条两行", alls)
	}
	if dls := dlsByStart(r); len(dls) != 2 || dls[0].at != 100 || dls[1].at != 1300 || dls[0].url != coverOf("U1") || dls[1].url != coverOf("U1") {
		t.Errorf("封面下载 %+v，期望 U1 在 100ms、1300ms 各一次", dls)
	}
	var after []*player.SongInfo
	for _, e := range infoEvents(r) {
		if d := infoOf(e); d.CoverBase64 != "" && e.at > 1200 {
			after = append(after, d)
		}
	}
	if len(after) != 1 || after[0].Cover != coverOf("U1") || after[0].Name != "A" || after[0].Singer != "S" {
		t.Errorf("补取落地之后带图的回写 %+v，期望恰一条 U1（A、S）", after)
	}
	if n := len(imgInfos(r)); n != 2 {
		t.Errorf("带图的回写 %d 条，期望两条（认领尝试一次、补取一次）", n)
	}
	if no := noImgInfos(r); len(no) != 1 || no[0].ms != 0 {
		t.Errorf("不带图的 song_info_update %v，期望只有认领拍的宣告；全部：%s", no, r.shapeAll())
	}
}

// TestAsyncBackfillNewNamesRedownload 是 S26（设计 §6.5 第 2 步、§6.6、§6.8「补取成功、名字变了」行）：song-info-keep-first 关；
// 认领尝试取词失败，封面 U1 的下载 2000 ms（100 ms 起、2100 ms 返回，补取落地时仍在飞）；补取 1000 ms 成功，歌词标签「A (Live)」
// 「T」与内存的不同，封面结果地址 U2（下载 100 ms）。1200 ms 补取落地那一拍依次 song_info_update（A (Live)、T、「A - S」，不带封面）
// 与两行的 all_lyrics；1300 ms 起下载 U2，带图的回写恰一条、为 U2 与新名；U1 在 2100 ms 完成时代次已推进，不回写（全程没有带 U1
// 的 song_info_update）。
//
// 变异自证（隔离副本实测）：qqmusic.go 里取词成功落地不推进下载代次（V11）：U1 在 2100 ms 以认领代次照常回写（旧名 A、S），本例红；
// TestBackfillKeepsClaimedNames 与 TestRunSessionFetchWiring（W8）同报。只在名字变化时推进（V22）：本例名字变了，照常推进，本例绿（由 S36、S37 的名字不变一例守）；
// 推进后不重新绑定（V21）：对外事件不变，本例绿（由 S24、S36 守）。
func TestAsyncBackfillNewNamesRedownload(t *testing.T) {
	needAsyncFetch(t)
	r := newReplay(t, 0, failBackfill("U1", "U2", "A (Live)", "T", 50))
	r.keepFirstOff = true
	r.downloads = map[string]replayDownload{
		coverOf("U1"): {ms: 2000, b64: "IMG1", outcome: outU1},
		coverOf("U2"): {ms: 100, b64: "IMG2", outcome: outU2},
	}
	r.run(0, 2500, 100, steady("A"))

	dls := dlsByStart(r)
	if len(dls) != 2 || dls[0].url != coverOf("U1") || dls[0].at != 100 || dls[0].end != 2100 || dls[1].url != coverOf("U2") || dls[1].at != 1300 {
		t.Fatalf("封面下载 %+v，期望 U1 100～2100ms、U2 1300ms 起", dls)
	}
	land := tickEvents(r, 1200)
	if len(land) < 2 || land[0].typ != "song_info_update" || land[1].typ != "all_lyrics" {
		t.Fatalf("1200ms 那一拍 %q，期望以 info、all 开头；全部：%s", shapeAllOf(land), r.shapeAll())
	}
	if d := infoOf(land[0]); d.Name != "A (Live)" || d.Singer != "T" || d.Title != "A - S" || d.Cover != "" || d.CoverBase64 != "" {
		t.Errorf("补取落地的 song_info_update %+v，期望 A (Live)、T、「A - S」、不带封面", d)
	}
	if lyricCount(land[1]) != 2 {
		t.Errorf("补取落地的 all_lyrics %d 行，期望 2", lyricCount(land[1]))
	}
	expectNoCoverWriteBack(t, r, coverOf("U1"))
	expectOneImg(t, r, coverOf("U2"), "A (Live)", "T", "A - S")
}

// TestAsyncNoCoverURL 是 S27（设计 §6.6 第 2 步「没有即 bindCoverGen(…, false)」、§6.10 RUM）：封面结果地址为空、本首此前没有地址。
//   - a 认领尝试：取词 300 ms 成功、取封面 50 ms 地址为空。300 ms 歌词落定时 RUM 等封面结果（未发汇总），400 ms 封面结果落地即记为
//     无封面并发出汇总。
//   - b 认领尝试取词失败、地址为空（100 ms 落地）；补取 1000 ms 成功、地址仍空。1200 ms 补取落地推进代次、重新绑定，等补取的封面
//     结果；1300 ms 它落地即记为无封面并发出汇总。
//
// 两例下载桩 0 次；汇总时 pending.coverReady 为真、coverOut 为 none，不等任何下载。
//
// 变异自证（隔离副本实测）：qqmusic.go 里地址为空、此前无地址仍按「随后有下载」绑定（V14，bindCoverGen 的末参写死为 true）：
// 本例绿——随后的 startCover 对空地址当即以 none 结算 RUM（qqmusic.go 的 startCover 开头一支），汇总的时刻与内容都不变，在真会话上
// 是等价变异；backfillname_test.go 的 TestBackfillKeepsClaimedNames 与 TestRunSessionFetchWiring（W9）在源码上报出。
func TestAsyncNoCoverURL(t *testing.T) {
	needAsyncFetch(t)
	for _, c := range []struct {
		name           string
		tries          []replayTry
		settled, cover int // 歌词落定、封面结果落地的拍
	}{
		{"a 认领尝试", []replayTry{{lines: linesA, fetchMs: 300, coverMs: 50}}, 300, 400},
		{"b 认领失败、补取成功", []replayTry{{lrcErr: true, coverMs: 50}, {lines: linesA, fetchMs: 1000, coverMs: 50}}, 1200, 1300},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newReplay(t, 0, map[string]replaySong{"A": idSong(c.tries...)})
			r.run(0, 2000, 100, steady("A"))
			r.rumAt(c.settled)
			r.rumAt(c.cover)

			if dls := r.downloadCalls(); len(dls) != 0 {
				t.Errorf("封面下载 %+v，期望 0 次", dls)
			}
			before, after := expectRUM(t, r, c.settled), expectRUM(t, r, c.cover)
			if !before.lyricReady || before.emitted {
				t.Errorf("%dms 的 RUM %+v，期望歌词已落定、汇总等封面结果", c.settled, before)
			}
			if !after.emitted || !after.coverReady || after.coverOut.Action != player.CoverActionNone {
				t.Errorf("%dms 的 RUM %+v，期望封面结果落地即记为无封面（none）并发出汇总", c.cover, after)
			}
		})
	}
}

// TestAsyncRUMWaitsOnlineAndCover 是 S35（设计 §6.4 第 4 步、§6.10 RUM）：「匹配名」编号就绪，关联表有本地条目 F，读取者的占用查询
// 阻塞到 3 s（1 s 内不给结论）；在线取词 1500 ms 返回 20 行，取封面 200 ms（1700 ms 落地），封面图下载 100 ms。1.0 s 首轮本地认定
// 到期时在线结果还没落地，RUM 不落定（pending.lyricReady 为假）；1500 ms 落地之后为真、来源 online、20 行，汇总等封面（emitted
// 仍假，1700 ms 封面结果落地、下载在飞时也假）；1800 ms 下载完成后发出，coverOut 为这次下载的结果。
//
// 变异自证（隔离副本实测）：qqmusic.go 里编号就绪的认领拍也 refresh（V20，发起认领尝试之前加 lyricSt.refresh）：认领拍即按「在线
// 0 行」进未决，1.0 s 到期时 RUM 按在线、0 行落定，本例红；TestRunSessionAssocWiring（换歌分支的 refresh 只许在不发起尝试的
// 一支）与 TestRunSessionFetchWiring（W13）同报，RF3 与 TestAssoc248UndecidedDeadlineUnderLongPoll 的换歌一例同红。
func TestAsyncRUMWaitsOnlineAndCover(t *testing.T) {
	needAsyncFetch(t)
	twenty := make([]float32, 20)
	for i := range twenty {
		twenty[i] = float32(i)
	}
	e := widEnv(widItemF)
	var g gate
	e.beforeStart = g.arm
	e.rm.fn = func([]string) ([]uint32, error) {
		g.wait()
		return nil, nil
	}
	r := newReplay(t, 0, map[string]replaySong{widMatch: {durMs: 200000, singer: "S", sid: widID, smid: widMid,
		tries: []replayTry{{lines: linesAt(twenty...), fetchMs: 1500, coverMs: 200, albumMid: "AM"}}}})
	r.reader = e
	out := player.CoverOutcome{Action: player.CoverActionResized800, DurationMs: 44}
	r.downloads = map[string]replayDownload{coverOf("AM"): {ms: 100, b64: "IMG", outcome: out}}
	r.run(0, 3500, 100, steady(widMatch))
	r.at(3000, g.release)
	for _, at := range []int{1000, 1400, 1500, 1700, 1900} {
		r.rumAt(at)
	}

	for _, at := range []int{1000, 1400} {
		if p := expectRUM(t, r, at); p.lyricReady {
			t.Errorf("%dms 的 RUM %+v，在线结果落地之前不应落定", at, p)
		}
	}
	for _, at := range []int{1500, 1700} {
		if p := expectRUM(t, r, at); !p.lyricReady || p.lyricSource != "online" || p.lineCount != 20 || p.emitted {
			t.Errorf("%dms 的 RUM %+v，期望已按在线 20 行落定、汇总仍等封面", at, p)
		}
	}
	if dls := r.downloadCalls(); len(dls) != 1 || dls[0].at != 1700 {
		t.Errorf("封面下载 %+v，期望 1700ms 起一次", dls)
	}
	if p := expectRUM(t, r, 1900); !p.emitted || p.coverOut != out {
		t.Errorf("1900ms 的 RUM %+v，期望已发汇总、coverOut 为这次下载的结果 %+v", p, out)
	}
}

// TestAsyncRUMRebindsOnBackfill 是 S36（设计 §6.5 第 2 步、§6.10 RUM）：认领尝试取词失败，封面 U1 的下载 100 ms（200 ms 完成，
// 结果 O1，此时歌词未落定、汇总不发）；补取 1000 ms 成功（1200 ms 落地），封面结果地址 U2，下载 100 ms、结果 X（1300～1400 ms）。
// 名字不变（开关开、歌词标签为空）与名字变（开关关、标签不同）两例：1200 ms 落地拍之后 pending.coverGen 换成新推进的代次（不同于
// 100 ms 时的认领代次）、汇总未发；1500 ms 时汇总已发，带 X（U2 那次），不是 O1，代次仍为落地推进的那一个。
//
// 变异自证（隔离副本实测）：
//   - qqmusic.go 里推进下载代次后不重新绑定（V21，删去 landFetch 取词成功一支的 bindCoverGen）：1200 ms 之后 pending.coverGen 仍为
//     认领代次，两例红；backfillname_test.go 的 TestBackfillKeepsClaimedNames、rum_test.go 的
//     TestQQRUMBackfillCoverGenRejectsStaleOldCover（其中的源码扫描）与 TestRunSessionFetchWiring（W8）同报。
//   - 只在名字变化时推进（V22）：按 backfillname_test.go 的写法（推进挪进 if send、绑定留在原处）两例都红（名字变的一例推进在绑定
//     之后）；把推进与绑定一起挪进 if send，「名字不变」一例红、「名字变」一例绿。两种写法 TestBackfillKeepsClaimedNames 与
//     TestRunSessionFetchWiring（W8）都同报。
func TestAsyncRUMRebindsOnBackfill(t *testing.T) {
	needAsyncFetch(t)
	for _, c := range []struct {
		name               string
		keepFirstOff       bool
		tagName, tagSinger string
	}{
		{"名字不变", false, "", ""},
		{"名字变", true, "A (Live)", "T"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newReplay(t, 0, failBackfill("U1", "U2", c.tagName, c.tagSinger, 50))
			r.keepFirstOff = c.keepFirstOff
			r.downloads = map[string]replayDownload{
				coverOf("U1"): {ms: 100, b64: "IMG1", outcome: outU1},
				coverOf("U2"): {ms: 100, b64: "IMG2", outcome: outU2},
			}
			r.run(0, 2000, 100, steady("A"))
			r.rumAt(100)
			r.rumAt(1200)
			r.rumAt(1500)

			if dls := dlsByStart(r); len(dls) != 2 || dls[0].end != 200 || dls[1].at != 1300 {
				t.Fatalf("封面下载 %+v，期望 U1 100～200ms、U2 1300ms 起", dls)
			}
			claim, land, end := expectRUM(t, r, 100), expectRUM(t, r, 1200), expectRUM(t, r, 1500)
			if land.coverGen == claim.coverGen || land.emitted {
				t.Errorf("1200ms 的 RUM %+v（100ms 时代次 %d），期望落地推进代次并重新绑定、汇总未发", land, claim.coverGen)
			}
			if !end.emitted || end.coverOut != outU2 || end.coverGen != land.coverGen {
				t.Errorf("1500ms 的 RUM %+v，期望已发汇总、带 U2 的结果 %+v、代次 %d", end, outU2, land.coverGen)
			}
		})
	}
}

// TestAsyncOldDownloadInFlightIgnored 是 S37（设计 §6.5 第 2 步、§6.6 末段）：认领尝试取词失败，封面 U1 的下载挂住；补取 1000 ms
// 成功（1200 ms 落地）、名字不变，封面结果地址 U2（≠ U1），下载 100 ms。
//   - a：U1 在 1300 ms 返回，落在补取取词落地（1200 ms）与封面结果落地（取封面 200 ms，1400 ms）之间；U2 1400～1500 ms。
//   - b：U1 在 2100 ms 返回，晚于 U2 的下载完成（取封面 50 ms，U2 1300～1400 ms）。
//
// 两例 U1 都不回写、不结算 RUM：U1 返回之后、U2 完成之前汇总未发；U2 完成之后汇总已发、带 U2 的结果；带图的回写只有 U2 一条；
// 不带图的 song_info_update 只有认领拍的宣告（不补发）。b 另核 U1 返回之后汇总仍是 U2 的。
//
// 变异自证（隔离副本实测）：
//   - qqmusic.go 里取词成功落地不推进下载代次（V11）：U1 以认领代次回写，两例红；TestBackfillKeepsClaimedNames 与
//     TestRunSessionFetchWiring（W8）同报。
//   - 推进后不重新绑定（V21）：a 中 U1 在 1300 ms 以认领代次结算 RUM、汇总带 O1，红；b 中 U2 的封面结果落地处重新绑定，汇总照样
//     带 U2 的结果，绿。TestBackfillKeepsClaimedNames、TestQQRUMBackfillCoverGenRejectsStaleOldCover 与 TestRunSessionFetchWiring
//     （W8）同报。
//   - 只在名字变化时推进（V22，两种写法）：名字不变，同 V11，两例红；TestRunSessionFetchWiring（W8）同报。
//   - startCover 下载成功时另发一条 cover_base64 为空串的（V26）：两例红。
func TestAsyncOldDownloadInFlightIgnored(t *testing.T) {
	needAsyncFetch(t)
	for _, c := range []struct {
		name          string
		u1Ms, coverMs int
		u1End         int
		pending, done int // 汇总未发、已发的取样时刻
	}{
		{"a U1 在两次落地之间返回", 1200, 200, 1300, 1400, 1600},
		{"b U1 在 U2 下载完成之后返回", 2000, 50, 2100, 1300, 2200},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newReplay(t, 0, failBackfill("U1", "U2", "", "", c.coverMs))
			r.downloads = map[string]replayDownload{
				coverOf("U1"): {ms: c.u1Ms, b64: "IMG1", outcome: outU1},
				coverOf("U2"): {ms: 100, b64: "IMG2", outcome: outU2},
			}
			r.run(0, 2500, 100, steady("A"))
			r.rumAt(c.pending)
			r.rumAt(c.done)

			dls := dlsByStart(r)
			if len(dls) != 2 || dls[0].url != coverOf("U1") || dls[0].end != c.u1End || dls[1].url != coverOf("U2") {
				t.Fatalf("封面下载 %+v，期望 U1 100～%dms、随后 U2", dls, c.u1End)
			}
			expectNoCoverWriteBack(t, r, coverOf("U1"))
			expectOneImg(t, r, coverOf("U2"), "A", "S", "A - S")
			if no := noImgInfos(r); len(no) != 1 || no[0].ms != 0 {
				t.Errorf("不带图的 song_info_update %v，期望只有认领拍的宣告", no)
			}
			if p := expectRUM(t, r, c.pending); p.emitted {
				t.Errorf("%dms 的 RUM %+v，U2 的下载完成之前不应发汇总", c.pending, p)
			}
			if p := expectRUM(t, r, c.done); !p.emitted || p.coverOut != outU2 {
				t.Errorf("%dms 的 RUM %+v，期望已发汇总、带 U2 的结果 %+v", c.done, p, outU2)
			}
		})
	}
}

// TestAsyncEmptyCoverRedownloadsOld 是 S38（设计 §6.6 第 2 步「地址为空：本首已有地址即以它在当前代次重下」）：同 S37，U1 的下载
// 每次 1500 ms；补取的封面结果地址为空。认领代次的那次（100～1600 ms）在补取落地（1200 ms）时作废；1300 ms 封面结果落地即以 U1
// 在新代次重下（1300～2800 ms）。作废的那次 1600 ms 返回时不回写、不结算 RUM（1700 ms 时汇总未发）；重下的那次回写恰一条带图的
// U1（不早于 2800 ms），汇总随后发出、带它的结果。
//
// 变异自证（隔离副本实测）：qqmusic.go 里地址为空时不以已有地址重下（V23，删去 landFetch 封面一支的地址回退）：不再重下，1300 ms 即按
// 无封面发出汇总、全程没有带图的回写，本例红；TestBackfillKeepsClaimedNames 与 TestRunSessionFetchWiring（W9）同报。V11、V22 也使本例红（作废的那次以认领代次回写）。
func TestAsyncEmptyCoverRedownloadsOld(t *testing.T) {
	needAsyncFetch(t)
	r := newReplay(t, 0, failBackfill("U1", "", "", "", 50))
	r.downloads = map[string]replayDownload{coverOf("U1"): {ms: 1500, b64: "IMG1", outcome: outU1}}
	r.run(0, 3000, 100, steady("A"))
	r.rumAt(1700)
	r.rumAt(2900)

	dls := dlsByStart(r)
	if len(dls) != 2 || dls[0].at != 100 || dls[0].end != 1600 || dls[1].url != coverOf("U1") || dls[1].at != 1300 || dls[1].end != 2800 {
		t.Fatalf("封面下载 %+v，期望 U1 在 100～1600ms、1300～2800ms 各一次", dls)
	}
	var img []replayEvent
	for _, e := range infoEvents(r) {
		if infoOf(e).CoverBase64 != "" {
			img = append(img, e)
		}
	}
	if len(img) != 1 || infoOf(img[0]).Cover != coverOf("U1") || img[0].at < 2800 {
		t.Errorf("带图的回写 %v，期望恰一条 U1、不早于 2800ms（重下的那次）", img)
	}
	if p := expectRUM(t, r, 1700); p.emitted {
		t.Errorf("1700ms 的 RUM %+v，作废的那次返回之后不应发汇总", p)
	}
	if p := expectRUM(t, r, 2900); !p.emitted || p.coverOut != outU1 {
		t.Errorf("2900ms 的 RUM %+v，期望重下完成后发出汇总、带它的结果", p)
	}
}

// TestAsyncCoverDownloadFailureCarriesURL 是 S39（设计 §6.6 末段、§6.9、§9 第 4 项）：封面图下载失败（超时、超过 5 MB、非 200，下载
// 100 ms 后返回空图与失败结果）。认领尝试：取词 300 ms、封面结果 400 ms 落地；补取尝试：编号 100 ms 起可读，500 ms 发起补取、
// 800 ms 落地、900 ms 封面结果落地。每例恰一条 cover 为该次地址、cover_base64 为空串的 song_info_update，歌名、歌手、标题同下载成功时的
// 回写（内存写法、开关开）；没有带图的；下载桩恰一次（不重试）；RUM 的汇总记这次失败。
// 反例：失败那条不早于下载结束（不先发地址，§9 第 2 项）。
//
// 变异自证（隔离副本实测）：startCover 回到下载成功才发（V24，生产函数）：六例都没有这一条，本例红；coverfailemit_test.go 的
// TestStartCoverFailureCarriesURL 与 S40 的对照一例同红。失败那条不带地址（V25）：六例红，同上。源码门禁不涉及。
func TestAsyncCoverDownloadFailureCarriesURL(t *testing.T) {
	needAsyncFetch(t)
	for _, kind := range []struct {
		label, reason string
	}{{"超时", "http_err"}, {"超过5MB", "too_large"}, {"非200", "non_200"}} {
		for _, c := range []struct {
			name  string
			song  replaySong
			dlAt  int
			rumAt int
		}{
			{"认领尝试", idSong(replayTry{lines: linesA, fetchMs: 300, coverMs: 50, albumMid: "AM"}), 400, 600},
			{"补取尝试", replaySong{durMs: 200000, singer: "S", pending: true, idsAt: 100,
				tries: []replayTry{{lines: linesA, fetchMs: 300, coverMs: 50, albumMid: "AM"}}}, 900, 1100},
		} {
			t.Run(kind.label+"/"+c.name, func(t *testing.T) {
				r := newReplay(t, 0, map[string]replaySong{"A": c.song})
				fail := player.CoverOutcome{Action: player.CoverActionErr, FallbackReason: kind.reason, DurationMs: 100}
				r.downloads = map[string]replayDownload{coverOf("AM"): {ms: 100, b64: "", outcome: fail}}
				r.run(0, 1500, 100, steady("A"))
				r.rumAt(c.rumAt)

				if dls := r.downloadCalls(); len(dls) != 1 || dls[0].at != c.dlAt {
					t.Fatalf("封面下载 %+v，期望 %dms 起恰一次", dls, c.dlAt)
				}
				var urlOnly []replayEvent
				for _, e := range infoEvents(r) {
					if d := infoOf(e); d.Cover != "" {
						urlOnly = append(urlOnly, e)
					}
				}
				if len(urlOnly) != 1 {
					t.Fatalf("带地址的 song_info_update %v，期望恰一条；全部：%s", urlOnly, r.shapeAll())
				}
				want := player.SongInfo{Name: "A", Singer: "S", Title: "A - S", Cover: coverOf("AM")}
				if d := infoOf(urlOnly[0]); *d != want || urlOnly[0].at < c.dlAt+100 {
					t.Errorf("失败的回写 %+v（%v），期望 %+v、不早于下载结束 %dms", d, urlOnly[0], want, c.dlAt+100)
				}
				if p := expectRUM(t, r, c.rumAt); !p.emitted || p.coverOut != fail {
					t.Errorf("%dms 的 RUM %+v，期望汇总记下载失败 %+v", c.rumAt, p, fail)
				}
			})
		}
	}
}

// TestAsyncCoverFailureAfterGenAdvanced 是 S40（设计 §6.6 末段、§6.9「换歌或代次推进之后才失败的，经 EmitForGen 拦下」）：
//   - a 换歌之后：A 的封面 UA 下载 2000 ms 后失败（100～2100 ms）；1000 ms 认领 B（取词 0、取封面 50 ms，UB 下载 100 ms 成功）。
//     UA 的失败不发；B 照常：1000 ms 宣告三条，1100 ms 落地三行，带图的回写恰一条 UB（B、S、「B - S」）。
//   - b 代次推进之后：认领尝试取词失败，U1 下载 1500 ms 后失败（100～1600 ms）；补取 1200 ms 落地推进代次，U2 1300～1400 ms 成功。
//     U1 的失败不发；带图的回写恰一条 U2。
//   - 反例（对照）：同 a 但下载 500 ms 失败（600 ms 返回，换歌之前）：恰一条带 UA、空图的回写。
//
// 变异自证（隔离副本实测）：startCover 失败那条改用 Emit、不经 EmitForGen（V27，生产函数）：a「换歌之后返回」与 b 各多一条带地址、
// 空图的，本例红（对照一例绿）；coverfailemit_test.go 的 TestStartCoverFailureAfterGenAdvanced 同红。V24、V25：对照一例红。
func TestAsyncCoverFailureAfterGenAdvanced(t *testing.T) {
	needAsyncFetch(t)
	fail := player.CoverOutcome{Action: player.CoverActionErr, FallbackReason: "http_err", DurationMs: 9}
	t.Run("a 换歌之后", func(t *testing.T) {
		for _, c := range []struct {
			name     string
			failMs   int
			failures int
		}{{"换歌之后返回", 2000, 0}, {"对照：换歌之前返回", 500, 1}} {
			t.Run(c.name, func(t *testing.T) {
				r := newReplay(t, 0, map[string]replaySong{
					"A": idSong(replayTry{lines: linesA, coverMs: 50, albumMid: "UA"}),
					"B": idSong(replayTry{lines: linesB, coverMs: 50, albumMid: "UB"}),
				})
				r.downloads = map[string]replayDownload{
					coverOf("UA"): {ms: c.failMs, outcome: fail},
					coverOf("UB"): {ms: 100, b64: "IMGB", outcome: outU2},
				}
				r.run(0, 2500, 100, segs(seg{0, "A", 0, true}, seg{1000, "B", 0, true}))

				n := 0
				for _, e := range infoEvents(r) {
					if d := infoOf(e); d.Cover == coverOf("UA") {
						n++
						if d.CoverBase64 != "" || d.Name != "A" {
							t.Errorf("%+v：期望 A 的带地址、空图的一条", d)
						}
					}
				}
				if n != c.failures {
					t.Errorf("带 UA 的 song_info_update %d 条，期望 %d", n, c.failures)
				}
				expectTick(t, r, 1000, "st:playing info all")
				if alls := lyricAlls(r); len(alls) != 2 || alls[1].ms != 1100 || alls[1].song != "B" || lyricCount(alls[1]) != 3 {
					t.Errorf("带行的 all_lyrics %v，期望 B 在 1100ms 落地三行", alls)
				}
				expectOneImg(t, r, coverOf("UB"), "B", "S", "B - S")
			})
		}
	})
	t.Run("b 代次推进之后", func(t *testing.T) {
		r := newReplay(t, 0, failBackfill("U1", "U2", "", "", 50))
		r.downloads = map[string]replayDownload{
			coverOf("U1"): {ms: 1500, outcome: fail},
			coverOf("U2"): {ms: 100, b64: "IMG2", outcome: outU2},
		}
		r.run(0, 2000, 100, steady("A"))

		if dls := dlsByStart(r); len(dls) != 2 || dls[0].end != 1600 || dls[1].at != 1300 {
			t.Fatalf("封面下载 %+v，期望 U1 100～1600ms、U2 1300ms 起", dls)
		}
		expectNoCoverWriteBack(t, r, coverOf("U1"))
		expectOneImg(t, r, coverOf("U2"), "A", "S", "A - S")
		if alls := lyricAlls(r); len(alls) != 1 || alls[0].ms != 1200 {
			t.Errorf("带行的 all_lyrics %v，期望 1200ms 补取落地一条", alls)
		}
	})
}

// TestAsyncNoNoLyricsWhileInFlight 是 RF3（实施计划 Review Focus 第 3 条；设计 §6.4 第 4 步、§6.9「未返回期间」、§6.10 RUM）：「百」
// 编号就绪，关联表只有 id 100 的在线条目（没有本地条目），QQ 内存里的记录是表里没有的写法；读取者扫描记录阻塞到 150 ms，随即
// 给出「在线」，200 ms 那一拍取到（来源由无改为在线的 Info 打在这一拍）。在线取词 1500 ms 落地。200～1400 ms 不发 all_lyrics、
// 不发 lyric_update(index:-1)（在线原始行还空，没有结论）；RUM pending.lyricReady 在 1400 ms 为假，1500 ms 落地之后为真。
//
// 变异自证（隔离副本实测）：
//   - qqmusic.go 里换歌拍不置 lyricsPending（补充，删去换歌分支的 lyricsPending = true）：200 ms 读取者给出的「在线」按无歌词发出
//     all_lyrics 与 index:-1，本例红；assocwiring_test.go 的 TestRunSessionAssocWiring 与 TestRunSessionFetchWiring（W12）同报。
//   - 编号就绪的认领拍也 refresh（V20）：RUM 提前落定，本例红；TestRunSessionAssocWiring 与 TestRunSessionFetchWiring（W13）同报。
func TestAsyncNoNoLyricsWhileInFlight(t *testing.T) {
	needAsyncFetch(t)
	e := reopenEnv(reopenS4)
	var scan gate
	e.beforeStart = scan.arm
	e.mem.setHooks(func(uintptr) { scan.wait() }, nil)
	r := newReplay(t, 0, map[string]replaySong{"百": {durMs: 200000, singer: "S", sid: 100, smid: "003M",
		tries: []replayTry{{lines: linesA, fetchMs: 1500, coverMs: 50}}}})
	r.reader = e
	r.run(0, 2000, 100, steady("百"))
	r.at(150, scan.release)
	r.rumAt(1400)
	r.rumAt(1500)

	changed := fmt.Sprintf(i18n.T("Lyrics source changed to %s: %d lines"), srcOnline, 0)
	var at []int
	for _, l := range r.logLines() {
		if strings.Contains(l.line, changed) {
			at = append(at, l.ms)
		}
	}
	if !slices.Equal(at, []int{200}) {
		t.Fatalf("来源改为在线的 Info 在 %v，期望 200ms 恰一条（读取者的「在线」在这一拍取到）", at)
	}
	for _, ev := range r.allEvents() {
		if ev.ms >= 100 && ev.ms < 1500 && (ev.typ == "all_lyrics" || ev.typ == "lyric_update") {
			t.Errorf("%v：在线结果落地之前不应发歌词事件", ev)
		}
	}
	expectLanded(t, r, 1500, "百", 2)
	if p := expectRUM(t, r, 1400); p.lyricReady {
		t.Errorf("1400ms 的 RUM %+v，落地之前不应落定", p)
	}
	if p := expectRUM(t, r, 1500); !p.lyricReady || p.lineCount != 2 {
		t.Errorf("1500ms 的 RUM %+v，期望落地后按在线 2 行落定", p)
	}
}

// TestAsyncReaderAndOnlineSameTick 是 RF5（实施计划 Review Focus 第 5 条；设计 §6.3「先于读取者结果」、§6.5 第 3 步）：「百」的关联表
// 有 id 100 的条目（关联 A），读取者读关联歌词阻塞到 950 ms 才给出；在线取词 950 ms 返回。两者都在 1000 ms 那一拍之前到达：落地
// 处理里的 takeResult 已取走读取者的结果，1000 ms 那一拍恰一条 all_lyrics、内容为关联 A。全程带行的 all_lyrics 只有这一条，在线
// 的两行一次也不发。
//
// 变异自证（隔离副本实测，补充）：qqmusic.go 里 landFetch 不取读取者的结果（删去其中的 takeResult 一支）：1000 ms 那一拍先发在线
// 两行、drainAssoc 再发关联 A，本例红；TestRunSessionAssocWiring 同报。
func TestAsyncReaderAndOnlineSameTick(t *testing.T) {
	needAsyncFetch(t)
	e := recordEnv(assocItem{song: idURL(100), lyric: lyrOK})
	e.mem.play("百", idURL(100), "003M")
	var g gate
	e.beforeStart = g.arm
	e.fs.onRead = func(p string) {
		if p == lyrOK {
			g.wait()
		}
	}
	r := newReplay(t, 0, map[string]replaySong{"百": {durMs: 200000, singer: "S", sid: 100, smid: "003M",
		tries: []replayTry{{lines: linesA, fetchMs: 950, coverMs: 50}}}})
	r.reader = e
	r.run(0, 2000, 100, steady("百"))
	r.at(950, g.release)

	var alls []replayEvent
	for _, ev := range tickEvents(r, 1000) {
		if ev.typ == "all_lyrics" {
			alls = append(alls, ev)
		}
	}
	if len(alls) != 1 || !slices.Equal(lyricsLines(alls[0]), assocLines) {
		t.Fatalf("1000ms 那一拍的 all_lyrics %v，期望恰一条关联 A；全部：%s", alls, r.shapeAll())
	}
	if shown := shownTexts(r); len(shown) != 1 {
		t.Errorf("发出的歌词 %q，期望只有关联 A 一份", shown)
	}
}
