package qqmusic

// 本文件只测 #220 改为后台取词、取封面之后一拍内与跨拍的事件次序，以及请求在飞期间的暂停与恢复判定
// （doc/design/qqmusic-async-fetch-220-design.md §6.3、§6.4、§6.8、§6.10；§7.4 的 S1、S2a～S2c、S3～S5、S29、S30、S32、
// S34，与实施计划 Review Focus 第 2 条 RF2）。全部经 sessionreplay_test.go 的夹具驱动真 runSession。
//
// 除另注：拍长 100 ms，读数随墙钟每拍前进 100 ms，song-info-keep-first 开；有播放状态标志的用 22.82 的条目（MinPause 为 0，
// 在播与暂停取其 Playing[0]、Paused[0]），无标志即零值条目。歌 A 的歌手为 S、时长 200 s、在线两行（0.5 s、3.0 s）。
// 桩的耗时 ms 在 ms 处之前 1 ns 交出（夹具文件头），结果落在不早于「发起 + 耗时」的第一拍。取封面的耗时除 S1、S29 外取 50 ms：
// 取词耗时为拍长整数倍时，耗时为 0 的取封面恰在拍格上交出，与那一拍的先后不确定。
//
// 变异自证在隔离副本里逐条注入、跑全包，结果记在各用例的注释里。V1、V3、V10、V13、V19 与两条补充变异写在 qqmusic.go 的
// runSession 里，V26 写在 startCover 里（生产函数）；同报的源码门禁一并记下。V1（认领尝试改回同步）与 V3（作废挪到发起之后）
// 下本文件各例全红。

import (
	"testing"

	"Metabox-Nexus-PlayerCap/player"
)

// orderSongs 是歌 A，认领尝试的取词耗时 fetchMs、取封面耗时 coverMs，封面地址按专辑 mid AM 拼出。
func orderSongs(fetchMs, coverMs int) map[string]replaySong {
	return map[string]replaySong{"A": {durMs: 200000, singer: "S",
		tries: []replayTry{{lines: linesAt(0.5, 3), fetchMs: fetchMs, coverMs: coverMs, albumMid: "AM"}}}}
}

// flagged 设 22.82 的播放状态条目，返回其在播值与暂停值。
func flagged(r *replay) (playing, paused int) {
	r.spec = knownVersions["22.82"].PlayState
	return int(r.spec.Playing[0]), int(r.spec.Paused[0])
}

// tickEvents 返回记在 ms 那一拍的全部事件（含其后、下一拍之前由 goroutine 发出的）。
func tickEvents(r *replay, ms int) []replayEvent {
	var out []replayEvent
	for _, e := range r.allEvents() {
		if e.ms == ms {
			out = append(out, e)
		}
	}
	return out
}

// expectTick 核对 ms 那一拍的事件形状（shapeAll 的写法，不含 position_sample）。
func expectTick(t *testing.T, r *replay, ms int, want string) []replayEvent {
	t.Helper()
	evs := tickEvents(r, ms)
	if got := shapeAllOf(evs); got != want {
		t.Fatalf("%dms 那一拍\n  得到 %q\n  期望 %q\n全部：%s\n明细：%v", ms, got, want, r.shapeAll(), r.allEvents())
	}
	return evs
}

// lyricCount 是 all_lyrics 的行数，其余事件为 -1。
func lyricCount(e replayEvent) int {
	if d, ok := e.data.(*player.AllLyricsData); ok {
		return d.Count
	}
	return -1
}

// landedAt 返回取词结果落地的那条 all_lyrics（第一条带行的）在 allEvents 里的下标。
func landedAt(t *testing.T, r *replay) int {
	t.Helper()
	for i, e := range r.allEvents() {
		if lyricCount(e) > 0 {
			return i
		}
	}
	t.Fatalf("没有带行的 all_lyrics：%s\n明细：%v", r.shapeAll(), r.allEvents())
	return -1
}

// expectNoPauseAfterLanding 核对取词结果落地的 all_lyrics 之后没有 playback_pause。
func expectNoPauseAfterLanding(t *testing.T, r *replay) {
	t.Helper()
	evs := r.allEvents()
	for _, e := range evs[landedAt(t, r)+1:] {
		if e.typ == "playback_pause" {
			t.Errorf("落地的 all_lyrics 之后有 %v；全部：%s", e, r.shapeAll())
		}
	}
}

// expectNoPauseResume 核对全程没有 playback_pause 与 playback_resume。
func expectNoPauseResume(t *testing.T, r *replay, what string) {
	t.Helper()
	if got := prFrom(r, 0); len(got) != 0 {
		t.Errorf("%s：有 %v，期望没有暂停与恢复；全部：%s", what, got, r.shapeAll())
	}
}

// TestAsyncClaimAnnouncesFirst 是 S1（设计 §6.4 第 5、6 步，§6.5 第 2 步，§6.6，§6.8 主表）：取词 300 ms、取封面 100 ms、
// 封面图下载 200 ms 成功。认领拍 0 依次 status_update(playing, 「A - S」)、song_info_update（A、S、「A - S」，cover 与
// cover_base64 都为空串）、count 0 的 all_lyrics，不带 index:-1；300 ms 那一拍落地两行；歌名不变（开关开、歌词标签为空即取
// 发起时的内存值），不补发不带图的 song_info_update；400 ms 封面结果落地起下载，600 ms 回写恰一条带图的。
// 反例：认领拍不带封面地址（现状认领拍即带）；带地址而 cover_base64 为空串的一条只在下载失败时才有（S39），成功时没有；
// 认领拍到落地之前没有行（currentLyrics 已清，S34）。
//
// 变异自证（隔离副本实测）：
//   - qqmusic.go 里 jobs.stop() 挪到发起认领尝试之后（V3）：认领尝试随即被作废，300 ms 那一拍没有 all_lyrics，本例红；
//     fetchwiring_test.go 的 TestRunSessionFetchWiring 以 W3 同报（T8b 复测）。
//   - landFetch 里名字不变也补发 song_info_update（V10，写作 if send || true）：300 ms 那一拍多一条 info，本例红；
//     backfillname_test.go 的 TestBackfillKeepsClaimedNames 与 TestRunSessionFetchWiring（W10）同报。
//   - startCover 下载成功时另发一条带地址、cover_base64 为空串的（V26，生产函数）：全程多一条 info+url，本例红；源码门禁不涉及，
//     coverfailemit_test.go 的 TestStartCoverSuccessNoEmptyEvent 与 backfillcover_test.go 的 TestBackfillCover 同红。
func TestAsyncClaimAnnouncesFirst(t *testing.T) {
	needAsyncFetch(t)
	r := newReplay(t, 0, orderSongs(300, 100))
	url := buildCoverURL("T002", "AM", 800)
	r.downloads = map[string]replayDownload{url: {ms: 200, b64: "B64A",
		outcome: player.CoverOutcome{Action: player.CoverActionResized800}}}
	r.run(0, 1000, 100, steady("A"))

	evs := expectTick(t, r, 0, "st:playing info all")
	for _, e := range evs {
		switch d := e.data.(type) {
		case *player.StatusInfo:
			if d.Detail != "A - S" {
				t.Errorf("认领拍的 status_update %+v，detail 应为「A - S」", d)
			}
		case *player.SongInfo:
			if d.Name != "A" || d.Singer != "S" || d.Title != "A - S" || d.Cover != "" || d.CoverBase64 != "" {
				t.Errorf("认领拍的 song_info_update %+v，应为 A、S、「A - S」，cover 与 cover_base64 都为空串", d)
			}
		case *player.AllLyricsData:
			if d.Count != 0 || len(d.Lyrics) != 0 {
				t.Errorf("认领拍的 all_lyrics %+v，应为 count 0", d)
			}
		}
	}
	if land := expectTick(t, r, 300, "all"); lyricCount(land[0]) != 2 {
		t.Errorf("300ms 落地的 all_lyrics %d 行，应为 2", lyricCount(land[0]))
	}
	if got, want := r.shapeAll(), "st:playing info all all lu0 info+img"; got != want {
		t.Fatalf("全程\n  得到 %q\n  期望 %q\n明细：%v", got, want, r.allEvents())
	}
	var img []replayEvent
	for _, e := range r.allEvents() {
		d, ok := e.data.(*player.SongInfo)
		if !ok {
			continue
		}
		if d.Cover != "" && d.CoverBase64 == "" {
			t.Errorf("%v：带地址而 cover_base64 为空串，下载成功时不应有", e)
		}
		if d.CoverBase64 != "" {
			img = append(img, e)
		}
	}
	if len(img) != 1 {
		t.Fatalf("带图的 song_info_update %d 条，应恰一条", len(img))
	}
	d := img[0].data.(*player.SongInfo)
	if d.Cover != url || d.CoverBase64 != "B64A" || d.Name != "A" || d.Singer != "S" || d.Title != "A - S" || img[0].at < 600 {
		t.Errorf("带图的回写 %+v（%v），应为 %s、B64A、A、S、「A - S」，不早于 600ms", d, img[0], url)
	}
}

// TestAsyncPauseResumeWhileFetchingFlag 是 S2a（设计 §6.10）：有标志，取词 3 s；0.5～1.5 s 标志为暂停、读数停在 500，
// 1.5 s 起在播、读数接着走。请求在飞时轮询照常：500 ms 那一拍 playback_pause(0.5) 与 status_update(paused)，1500 ms 那一拍
// playback_resume(0.5) 与 status_update(playing)；3000 ms 那一拍落地，位置为该拍的锚点插值（读数 2000，即 2.0），其后不补发
// playback_pause（已恢复）。对照（设计 §7.1 第 4 条）：FindCookie 在认领拍阻塞 3 s，模拟取词同步在轮询线程上，这对暂停与恢复
// 整对缺失。
//
// 变异自证（隔离副本实测）：qqmusic.go 里认领尝试改回同步（V1：发起之后在认领分支里阻塞到末条落地），500 ms 那一拍没有暂停，
// 本例红；assocwiring_test.go 的 TestRunSessionAssocWiring 与 TestRunSessionFetchWiring（W5）同报。
func TestAsyncPauseResumeWhileFetchingFlag(t *testing.T) {
	needAsyncFetch(t)
	at := segs(seg{0, "A", 0, true}, seg{500, "A", 500, false}, seg{1500, "A", 500, true})
	run := func(cookieMs int) *replay {
		r := newReplay(t, 0, orderSongs(3000, 50))
		playing, paused := flagged(r)
		r.stateAt = flags(0, playing, 500, paused, 1500, playing)
		r.cookieMs = cookieMs
		r.run(0, 3500, 100, at)
		return r
	}

	r := run(0)
	evs := expectTick(t, r, 500, "pause st:paused")
	expectAt(t, evs[0], "playback_pause", "A", 500, 0.5)
	evs = expectTick(t, r, 1500, "resume st:playing")
	expectAt(t, evs[0], "playback_resume", "A", 1500, 0.5)
	land := r.allEvents()[landedAt(t, r)]
	expectAt(t, land, "all_lyrics", "A", 3000, 2.0)
	expectNoPauseAfterLanding(t, r)
	expectPR(t, r, 0, pr{"pause", 500, 0.5}, pr{"resume", 1500, 0.5})

	expectNoPauseResume(t, run(3000), "对照：认领拍阻塞 3 s")
}

// TestAsyncPauseResumeWhileFetchingStall 是 S2b（设计 §6.10）：无标志，取词 5 s；读数到 500 ms 那一拍为 500，其后停住，3000 ms
// 那一拍起每拍前进 100（3000 ms 读 600）。停走严格超过 1 s 才判暂停：1500 ms 那一拍（停走 1.0 s）不发，1600 ms 那一拍（1.1 s）
// 发 playback_pause(0.5) 与 status_update(paused)；3000 ms 的 +100 是小步、记为待确认，不发恢复；3100 ms 再变（1 s 内）判恢复，
// 发 playback_resume(0.7) 与 status_update(playing)。5000 ms 那一拍落地（读数 2600），在恢复之后，其后不补发 playback_pause。
// 对照：FindCookie 在认领拍阻塞 5 s，整对缺失。
//
// 变异自证（隔离副本实测）：V1（同 S2a），1600 ms 那一拍没有暂停，本例红；TestRunSessionAssocWiring 与 TestRunSessionFetchWiring
// （W5）同报。
func TestAsyncPauseResumeWhileFetchingStall(t *testing.T) {
	needAsyncFetch(t)
	at := segs(seg{0, "A", 0, true}, seg{500, "A", 500, false}, seg{3000, "A", 600, true})
	run := func(cookieMs int) *replay {
		r := newReplay(t, 0, orderSongs(5000, 50))
		r.cookieMs = cookieMs
		r.run(0, 5500, 100, at)
		return r
	}

	r := run(0)
	expectTick(t, r, 1500, "")
	evs := expectTick(t, r, 1600, "pause st:paused")
	expectAt(t, evs[0], "playback_pause", "A", 1600, 0.5)
	expectTick(t, r, 3000, "")
	evs = expectTick(t, r, 3100, "resume st:playing")
	expectAt(t, evs[0], "playback_resume", "A", 3100, 0.7)
	land := r.allEvents()[landedAt(t, r)]
	expectAt(t, land, "all_lyrics", "A", 5000, 2.6)
	expectNoPauseAfterLanding(t, r)
	expectPR(t, r, 0, pr{"pause", 1600, 0.5}, pr{"resume", 3100, 0.7})

	expectNoPauseResume(t, run(5000), "对照：认领拍阻塞 5 s")
}

// TestAsyncShortStallNotJudged 是 S2c（设计 §6.10）：无标志，取词 3 s；读数在 500 ms 那一拍之后停住。停走不严格超过 1 s 时
// 现有门槛（pauseTimeout）判不出，异步之后照样不发 playback_pause、playback_resume；这是现有门槛的限制，与本设计无关。3000 ms
// 那一拍落地照常。两例反例：1500 ms 那一拍起再走（停走恰 1.0 s）；1500 ms 那一拍仍停、1600 ms 起再走（1500 ms 那一拍量到的
// 停走恰为 1000 ms）。对照：1600 ms 那一拍仍停、1700 ms 起再走，1600 ms 那一拍（1.1 s）判暂停、1800 ms 判恢复。
func TestAsyncShortStallNotJudged(t *testing.T) {
	needAsyncFetch(t)
	run := func(moveAt int) *replay {
		r := newReplay(t, 0, orderSongs(3000, 50))
		r.run(0, 3500, 100, segs(seg{0, "A", 0, true}, seg{500, "A", 500, false}, seg{moveAt, "A", 600, true}))
		return r
	}
	for _, moveAt := range []int{1500, 1600} {
		r := run(moveAt)
		expectNoPauseResume(t, r, "停走不超过 1 s")
		land := r.allEvents()[landedAt(t, r)]
		expectAt(t, land, "all_lyrics", "A", 3000, float32(600+3000-moveAt)/1000)
	}
	expectPR(t, run(1700), 0, pr{"pause", 1600, 0.5}, pr{"resume", 1800, 0.7}) // 1700 的 +100 待确认，1800 再变即恢复
}

// TestAsyncPausedWhenLanding 是 S3（设计 §6.5 第 4 步，§6.8 M 行）：有标志，取词 2 s；500 ms 起暂停、不再恢复，读数停在 500。
// 500 ms 那一拍 playback_pause(0.5)；2000 ms 那一拍落地，all_lyrics 紧跟一条同位置的 playback_pause，两者都为 0.5。全程
// playback_pause 恰 2 条。反例：落地不在暂停时补发（S2a、S32）。
//
// 变异自证（隔离副本实测，补充）：qqmusic.go 里 showLyrics 不补发 playback_pause（if isPaused 改为恒假），本例与 S4、S30 红；
// playstate_test.go 的 TestRunSessionPlayStateWiring 与 TestRunSessionAssocWiring 同报。
func TestAsyncPausedWhenLanding(t *testing.T) {
	needAsyncFetch(t)
	r := newReplay(t, 0, orderSongs(2000, 50))
	playing, paused := flagged(r)
	r.stateAt = flags(0, playing, 500, paused)
	r.run(0, 3000, 100, segs(seg{0, "A", 0, true}, seg{500, "A", 500, false}))
	evs := expectFrom(t, r, 0, "all pause all pause lu0")
	expectAt(t, evs[1], "playback_pause", "A", 500, 0.5)
	expectAt(t, evs[2], "all_lyrics", "A", 2000, 0.5)
	expectAt(t, evs[3], "playback_pause", "A", 2000, 0.5)
}

// TestAsyncPausedSeekWhileFetching 是 S4（设计 §6.10；#172 设计 §6.7 第 7 条）：有标志，500 ms 起暂停；1000 ms 那一拍读数跳到
// 60000、标志仍为暂停；取词 2 s。1000 ms 那一拍只补发落点的 playback_pause(60.0)，不发 playback_resume、不发 status_update；
// 2000 ms 那一拍落地，all_lyrics(60.0) 紧跟 playback_pause(60.0)。
//
// 变异自证（隔离副本实测，补充）：showLyrics 不补发（同 S3），2000 ms 那一拍少 playback_pause，本例红。
func TestAsyncPausedSeekWhileFetching(t *testing.T) {
	needAsyncFetch(t)
	r := newReplay(t, 0, orderSongs(2000, 50))
	playing, paused := flagged(r)
	r.stateAt = flags(0, playing, 500, paused)
	r.run(0, 3000, 100, segs(seg{0, "A", 0, true}, seg{500, "A", 500, false}, seg{1000, "A", 60000, false}))
	evs := expectTick(t, r, 1000, "pause")
	expectAt(t, evs[0], "playback_pause", "A", 1000, 60)
	evs = expectTick(t, r, 2000, "all pause lu1")
	expectAt(t, evs[0], "all_lyrics", "A", 2000, 60)
	expectAt(t, evs[1], "playback_pause", "A", 2000, 60)
	expectFrom(t, r, 0, "all pause pause all pause lu1")
}

// TestAsyncPlayingSeekWhileFetching 是 S5（设计 §6.10）：有标志、一直在播；1000 ms 那一拍读数跳到 60000（其后照走）；取词 2 s。
// 1000 ms 那一拍发 seek 的 playback_resume(60.0)；2000 ms 那一拍落地，位置为跳转之后的插值（读数 61000，在 [60.9, 61.1]）；
// 没有 playback_pause。
func TestAsyncPlayingSeekWhileFetching(t *testing.T) {
	needAsyncFetch(t)
	r := newReplay(t, 0, orderSongs(2000, 50))
	playing, _ := flagged(r)
	r.stateAt = flags(0, playing)
	r.run(0, 3000, 100, segs(seg{0, "A", 0, true}, seg{1000, "A", 60000, true}))
	evs := expectTick(t, r, 1000, "resume")
	expectAt(t, evs[0], "playback_resume", "A", 1000, 60)
	land := r.allEvents()[landedAt(t, r)]
	if land.ms != 2000 || land.pos < 60.9 || land.pos > 61.1 {
		t.Errorf("落地的 %v，应在 2000ms、位置在 [60.9, 61.1]", land)
	}
	expectFrom(t, r, 0, "all resume all lu1")
}

// TestAsyncResultSameTickAsClaim 是 S29（设计 §6.3，§7.1 第 2 条）：取词、取封面耗时都为 0。认领拍 0 依次 status_update、
// song_info_update、count 0 的 all_lyrics；结果在认领之后 1、2 ns 交出，下一拍（100 ms）落地，那一拍的第一条事件即
// all_lyrics（两行，位置 0.1）。结果恰在认领当拍送达在真会话上不可确定，本例改测「耗时为 0 即下一拍落地」；同一拍内落地
// 排在判定事件之后，由接线门禁（落地恰一处）守。
func TestAsyncResultSameTickAsClaim(t *testing.T) {
	needAsyncFetch(t)
	r := newReplay(t, 0, orderSongs(0, 0))
	r.run(0, 500, 100, steady("A"))
	claim := expectTick(t, r, 0, "st:playing info all")
	if n := lyricCount(claim[2]); n != 0 {
		t.Errorf("认领拍的 all_lyrics %d 行，应为 0", n)
	}
	next := tickEvents(r, 100)
	if len(next) == 0 || lyricCount(next[0]) != 2 {
		t.Fatalf("100ms 那一拍 %v，第一条应为两行的 all_lyrics", next)
	}
	expectAt(t, next[0], "all_lyrics", "A", 100, 0.1)
}

// TestAsyncLandingChannelFull 是 S30（设计 §6.5 第 4 步；#172 的暂停补发再试）：有标志，500 ms 起暂停（读数停在 500）；取词
// 1 s。900 ms 那一拍之后把事件通道填满，1050 ms 取走填充。1000 ms 那一拍落地：all_lyrics 经 Emit 丢弃（同现状）、随后的
// playback_pause 入队失败、行匹配的 lyric_update 也丢弃，这一拍没有事件记下；1100 ms 那一拍按原位置补发 playback_pause(0.5)
// 恰一次，不重发 all_lyrics。反例：通道不满时 1000 ms 那一拍即为 all、pause、lu0。
//
// 变异自证（隔离副本实测，补充）：qqmusic.go 里入队失败不再试（if repausePending && isPaused 改为恒假），1100 ms 那一拍没有
// playback_pause，本例红；TestRunSessionPlayStateWiring 与 TestRunSessionAssocWiring 同报，TestRunSessionFetchWiring 找不到再试的
// if 而以 W5 报「门禁失效」。showLyrics 不补发（同 S3），本例红。
func TestAsyncLandingChannelFull(t *testing.T) {
	needAsyncFetch(t)
	run := func(fill bool) *replay {
		r := newReplay(t, 0, orderSongs(1000, 50))
		playing, paused := flagged(r)
		r.stateAt = flags(0, playing, 500, paused)
		r.run(0, 2000, 100, segs(seg{0, "A", 0, true}, seg{500, "A", 500, false}))
		if fill {
			r.fillEventCh(900)
			r.unfillEventCh(1050)
		}
		return r
	}

	expectTick(t, run(false), 1000, "all pause lu0")

	r := run(true)
	expectTick(t, r, 1000, "")
	evs := expectFrom(t, r, 0, "all pause pause")
	expectAt(t, evs[1], "playback_pause", "A", 500, 0.5)
	expectAt(t, evs[2], "playback_pause", "A", 1100, 0.5)
	for _, e := range r.allEvents() {
		if lyricCount(e) > 0 {
			t.Errorf("%v：落地的 all_lyrics 已丢弃，不应重发", e)
		}
	}
}

// TestAsyncLandsOnResumeTick 是 S32（设计 §6.3）：有标志，0.5～2.0 s 暂停（读数停在 500）；取词 2 s，2000 ms 那一拍标志转为
// 在播。这一拍依次 playback_resume、status_update(playing)、all_lyrics（位置为锚点 0.5）；all_lyrics 之后没有 playback_pause。
// 反例：落地排在判定之前时，all_lyrics 按旧的暂停态先补发 playback_pause，再判恢复。
//
// 变异自证（隔离副本实测）：qqmusic.go 里落地点挪到暂停与恢复判定之前（V13），2000 ms 那一拍 all_lyrics 先于 playback_resume、
// 其后补发 playback_pause，本例红（行为用例全包只有本例红）；fetchwiring_test.go 的 TestRunSessionFetchWiring 以 W5 同报（T8b 复测）。
func TestAsyncLandsOnResumeTick(t *testing.T) {
	needAsyncFetch(t)
	r := newReplay(t, 0, orderSongs(2000, 50))
	playing, paused := flagged(r)
	r.stateAt = flags(0, playing, 500, paused, 2000, playing)
	r.run(0, 2500, 100, segs(seg{0, "A", 0, true}, seg{500, "A", 500, false}, seg{2000, "A", 500, true}))
	evs := expectTick(t, r, 2000, "resume st:playing all lu0")
	expectAt(t, evs[0], "playback_resume", "A", 2000, 0.5)
	expectAt(t, evs[2], "all_lyrics", "A", 2000, 0.5)
	expectNoPauseAfterLanding(t, r)
}

// TestAsyncNoStaleLineMatchAfterClaim 是 S34（设计 §6.4 第 2 步）：A 每秒一行共 10 行，0 ms 认领、下一拍落地；B（同样 10 行）
// 在 5000 ms 认领，取词 1 s。认领 B 时 currentLyrics 已清：5000～5900 ms 各拍没有 lyric_update（不按 A 的歌词、B 的进度发），
// B 的第一条 lyric_update 不早于 6000 ms 那一拍。对照：A 在 100～4000 ms 照常逐行发出。
//
// 变异自证（隔离副本实测）：qqmusic.go 里认领不清 currentLyrics（V19），5000 ms 那一拍按 A 的第 0 行发 lu0，本例红；源码门禁
// 无一同报（主会话裁定不另加门禁，W12 只查 lyricsPending = true），carriedover、switchzero、playstate L 组等回放用例同红。
func TestAsyncNoStaleLineMatchAfterClaim(t *testing.T) {
	needAsyncFetch(t)
	ten := linesAt(0, 1, 2, 3, 4, 5, 6, 7, 8, 9)
	r := newReplay(t, 0, map[string]replaySong{
		"A": {durMs: 200000, singer: "S", tries: []replayTry{{lines: ten, coverMs: 50}}},
		"B": {durMs: 200000, singer: "S", tries: []replayTry{{lines: ten, fetchMs: 1000, coverMs: 50}}},
	})
	r.run(0, 6500, 100, segs(seg{0, "A", 0, true}, seg{5000, "B", 0, true}))
	var aLines []int
	firstB := -1
	for _, e := range r.allEvents() {
		if e.typ != "lyric_update" {
			continue
		}
		if e.ms >= 5000 && e.ms <= 5900 {
			t.Errorf("%v：认领 B 到落地之间不应有 lyric_update", e)
		}
		if e.song == "A" {
			aLines = append(aLines, e.idx)
		}
		if e.song == "B" && firstB < 0 {
			firstB = e.ms
		}
	}
	if len(aLines) != 5 {
		t.Errorf("A 的 lyric_update 行号 %v，应为第 0～4 行", aLines)
	}
	if firstB < 6000 {
		t.Errorf("B 的第一条 lyric_update 在 %dms，应不早于 6000ms；全部：%s", firstB, r.shapeAll())
	}
}

// TestAsyncLandsNextTickUnderLongPoll 是 RF2（实施计划 Review Focus 第 2 条；设计 §6.3）：轮询 2000 ms，取词 300 ms。结果在
// 两拍之间送达，下一拍（2000 ms）才落地：那一拍的第一条事件是两行的 all_lyrics，位置为该拍的锚点插值（读数 2000，即 2.0）；
// 0～2000 ms 之间（不含两拍本身）没有任何事件，取封面与封面下载也不在两拍之间起。
func TestAsyncLandsNextTickUnderLongPoll(t *testing.T) {
	needAsyncFetch(t)
	r := newReplay(t, 0, orderSongs(300, 50))
	r.run(0, 4000, 2000, steady("A"))
	expectTick(t, r, 0, "st:playing info all")
	for _, e := range r.allEvents() {
		if e.at > 0 && e.at < 2000 {
			t.Errorf("%v：两拍之间不应有事件", e)
		}
	}
	next := tickEvents(r, 2000)
	if len(next) == 0 || lyricCount(next[0]) != 2 {
		t.Fatalf("2000ms 那一拍 %v，第一条应为两行的 all_lyrics", next)
	}
	expectAt(t, next[0], "all_lyrics", "A", 2000, 2.0)
	for _, d := range r.downloadCalls() {
		if d.at < 2000 {
			t.Errorf("封面下载 %+v 早于落地拍", d)
		}
	}
}
