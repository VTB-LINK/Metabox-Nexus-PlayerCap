package qqmusic

// 本文件测会话怎样随当前歌曲把详情结果交给读取者（设计 §6.4 第 2 步「交接」、§6.8「换歌拍」「补取块」、§7「编号补全的交接」
// 「请求计数」；#220 起详情结果随封面结果落地写入，doc/design/qqmusic-async-fetch-220-design.md §6.6 第 1 步）。全部经
// sessionreplay_test.go 的夹具驱动真 runSession：backfillWindow、applyDetail、exhaustDetail 与读取者都是真的，读取者的依赖是
// readerEnv 的桩（fillEnv 等），取词、取封面经夹具的假 Transport，时钟是 synctest 的假时钟，时刻以会话的 0 ms（第一拍）为起点。
//
// 会话的 assocKey 读不到，写入从读取者的桩观察：写入已失败而只有一个编号即兜底请求（byID、byMid），写入已得或兜底得到另一个
// 编号即开始扫描当前歌曲记录（mem.scanTimes，本代次按第 0、1、2、4、8 秒的日程），认出关联即读那份歌词（fs.readsOf），给出的
// 歌词经会话以 all_lyrics 发出。同一首重开用 #245 的 R2：读数回到开头附近、暂扣 400 ms 期满放行即重开（放行拍为回跳的那一拍
// 加 400 ms）。补取块的重试拍自认领拍起每 500 ms 一次（认领拍的补取块即首次）；尝试在飞时补取块整块跳过，在飞的结果在其后
// 一拍落地。
//
// 变异自证在隔离副本里逐条注入、跑全包，结果记在各用例的注释里；注明「qqmusic.go 里」的写在 runSession 里，同报的源码门禁
// 一并记下。

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"Metabox-Nexus-PlayerCap/i18n"
	"Metabox-Nexus-PlayerCap/player"
)

func ms(ns ...int) []time.Duration {
	out := []time.Duration{}
	for _, n := range ns {
		out = append(out, time.Duration(n)*time.Millisecond)
	}
	return out
}

// detailSong 是「百」：songid 100，封面接口按 songid 查得的 mid 为 MidA（夹具的响应带读数的编号）。pending 时编号自 idsAt 起
// 才可读。
func detailSong(pending bool, idsAt int, tries ...replayTry) replaySong {
	return replaySong{durMs: 200000, singer: "S", pending: pending, idsAt: idsAt, sid: 100, smid: "MidA", tries: tries}
}

// shownTexts 返回各条带行的 all_lyrics 的行（原文|翻译），按发出的次序。
func shownTexts(r *replay) [][]string {
	var out [][]string
	for _, e := range r.allEvents() {
		if d, ok := e.data.(*player.AllLyricsData); ok && d.Count > 0 {
			var lines []string
			for _, l := range d.Lyrics {
				lines = append(lines, l.Text+"|"+l.SubText)
			}
			out = append(out, lines)
		}
	}
	return out
}

// expectShownLast 核对最后一条带行的 all_lyrics 是 want。
func expectShownLast(t *testing.T, r *replay, want []string) {
	t.Helper()
	shown := shownTexts(r)
	if len(shown) == 0 || !slices.Equal(shown[len(shown)-1], want) {
		t.Fatalf("发出的歌词 %q，期望最后一份为 %q", shown, want)
	}
}

// expectNeverShown 核对没有一条 all_lyrics 带 want 的行。
func expectNeverShown(t *testing.T, r *replay, want []string) {
	t.Helper()
	for _, s := range shownTexts(r) {
		if slices.Equal(s, want) {
			t.Fatalf("发出了 %q，期望没有", want)
		}
	}
}

// reopenAt 返回自 0 ms 随墙钟前进、at 那一拍读数回到 0 再接着走的读数：暂扣 400 ms 期满后的放行拍（at + 400）按 R2 重开同一首。
func reopenAt(name string, at int) func(int) (string, uint32) {
	return segs(seg{0, name, 0, true}, seg{at, name, 0, true})
}

// 设计 §7「编号补全的交接」第 2 轮设计审的反例：0 秒认领编号缺位的歌；1 秒起读到 songid=100，此后每次取词都失败；5 秒判暂停
// （窗口 8 秒到期之前）。读取者的兜底按 songid 100 得 MidA，关联表与内存记录都指向 MidA。补取只在取词成功之后请求封面，所以
// 窗口到期时详情结果仍为尚无：8.0 秒那次补取（窗口末端）在飞，8.1 秒落地，8.2 秒那一拍进入保持，记为已失败、写入恰一次，读取者
// 随即兜底一次、认出 MidA、给出关联歌词；此后保持的各拍不再写，推进到 30 秒，封面请求 0 次、读取者请求 1 次，关联歌词只在
// 8.2 秒读过一次。30 秒判恢复：补取重设窗口，30.1 秒发起、取词成功，30.2 秒封面结果落地、核验通过即改为已得写入，读取者不再
// 请求、随这次写入重读一次关联歌词，显示仍为关联歌词。取词在 1.0～8.0 秒每 500 ms 一次（15 次），30.1 秒一次。
//
// 变异自证（隔离副本实测）：
//   - qqmusic.go 里保持一支不写（删去 backfillHold 的 exhaustDetail）：读取者不兜底、不认出，本例红；assocwiring_test.go 的
//     TestRunSessionAssocWiring 同报。
//   - exhaustDetail 对已失败也返回真（保持的每拍都写入）：读取者每收到一次写入都重新求结果、读一次关联歌词（onSong →
//     evaluate → loadLyrics），30 秒时读关联歌词的时刻多出 8.3 秒起的每一拍而红（-count=20 次次红）；扫描次数不作判据，重复
//     写入不重排扫描日程，是否多扫取决于写入是否恰好打断到期的扫描。sessiondetail_test.go 的 TestExhaustDetail 同红。
func TestDetailHandoffHoldWhilePaused(t *testing.T) {
	needAsyncFetch(t)
	e := fillEnv()
	e.byID.set(100, "MidA")
	tries := make([]replayTry, 15, 16)
	for i := range tries {
		tries[i] = replayTry{lrcErr: true}
	}
	tries = append(tries, replayTry{lines: linesA, coverMs: 50})
	r := newReplay(t, 0, map[string]replaySong{"百": detailSong(true, 1000, tries...)})
	r.reader = e
	playing, paused := flagged(r)
	r.stateAt = flags(0, playing, 5000, paused, 30000, playing)
	r.run(0, 60000, 100, segs(seg{0, "百", 0, true}, seg{5000, "百", 5000, false}, seg{30000, "百", 5000, true}))
	at30 := snapReader(r, e, 29900)
	end := snapReader(r, e, 60000)

	lrc := startsOf(reqs(r, "lrc", "百"))
	var want []int
	for at := 1000; at <= 8000; at += 500 {
		want = append(want, at)
	}
	if !slices.Equal(lrc, append(want, 30100)) {
		t.Errorf("取词在 %v，期望 1.0～8.0 秒每 500 ms 一次、30.1 秒一次", lrc)
	}
	if c := reqs(r, "cover", "百"); len(c) != 1 || c[0].at < 30100 {
		t.Errorf("封面请求 %+v，期望 30 秒之前 0 次、恢复后 1 次", c)
	}
	wantTimes(t, "30 秒时读取者按 songid 的兜底请求", at30.byID, ms(8200))
	wantTimes(t, "读取者按 songid 的兜底请求", end.byID, ms(8200))
	wantTimes(t, "读取者按 songmid 的兜底请求", end.byMid, nil)
	wantTimes(t, "30 秒时读关联歌词", at30.readsA, ms(8200))
	wantTimes(t, "读关联歌词", end.readsA, ms(8200, 30200))
	wantTimes(t, "扫描", end.scans, ms(8200, 9200, 10200, 12200, 16200))
	expectShownLast(t, r, assocLines)
}

// 窗口在编号落位之前用尽（暂停中保持）：8.1 秒那一拍编号缺位的 assocKey 记为已失败（读取者没有编号可查，不请求）；20 秒恢复后
// 编号落位，补取块补齐编号（同一首，gen 与 reopen 不变，#248；设计 §6.4 第 2 步）时把详情结果清为尚无写入。20.1 秒这次取词失败、
// 没有封面请求，读取者等着、不请求；20.6 秒取词成功，20.7 秒封面结果落地、核验通过即为已得，读取者开始扫描、认出 MidA。读取者
// 一次也不请求。
//
// 变异自证（隔离副本实测）：qqmusic.go 里补取块编号由缺到有时不清详情结果（沿用已失败）：读取者在 20.1 秒按 songid 100 兜底而红；
// assocwiring_test.go 的 TestRunSessionAssocWiring 同报。
func TestDetailHandoffExhaustedBeforeIDs(t *testing.T) {
	needAsyncFetch(t)
	e := fillEnv()
	e.byID.set(100, "MidA")
	r := newReplay(t, 0, map[string]replaySong{"百": detailSong(true, 20000,
		replayTry{lrcErr: true}, replayTry{lines: linesA, coverMs: 50})})
	r.reader = e
	playing, paused := flagged(r)
	r.stateAt = flags(0, playing, 5000, paused, 20000, playing)
	r.run(0, 40000, 100, segs(seg{0, "百", 0, true}, seg{5000, "百", 5000, false}, seg{20000, "百", 5000, true}))
	at20 := snapReader(r, e, 20300)
	end := snapReader(r, e, 40000)

	if got := startsOf(reqs(r, "lrc", "百")); !slices.Equal(got, []int{20100, 20600}) {
		t.Errorf("取词在 %v，期望 20.1、20.6 秒", got)
	}
	if n := len(reqs(r, "cover", "百")); n != 1 {
		t.Errorf("封面请求 %d 次，期望 1 次", n)
	}
	wantTimes(t, "20.3 秒时读取者按 songid 的兜底请求", at20.byID, nil)
	wantTimes(t, "读取者按 songid 的兜底请求", end.byID, nil)
	wantTimes(t, "扫描", end.scans, ms(20700, 21700, 22700, 24700, 28700))
	expectShownLast(t, r, assocLines)
}

// 补取换了所查编号（终审第 4 版第 2 条，Codex 的反例）：0 秒认领两编号都缺的歌；1 秒起 FindSongMid 得 MidA（1.0 秒那次补取补齐
// 编号、assocKey 只有 songmid，gen 不变），取词失败，1.5 秒再失败；2 秒起 songid 100 落位（songid 已知即不再扫堆，所查为
// (100, "")），2.0 秒那次取词成功，2.1 秒封面结果落地。关联表只有 id=100 的条目，内存里本首的记录为 id 键网址、参数 0 为 MidA。
//   - 封面核验得 MidA：与 assocKey 的 songmid 相同，衔接为已得、songid 100。读取者据此有了候选，2.1 秒起扫描、认出 id 键网址，
//     给出关联歌词，一次也不请求；第 15 秒读数回到开头、15.4 秒重开，详情结果保留、重扫一轮，照旧给出关联歌词。
//   - 封面核验得 MidB：衔接不上，不写已得；补取已结束而详情结果仍为尚无，记为已失败并写入，读取者以 assocKey 的 MidA 兜底
//     （按 songmid 查得 songid 100）后认出；重开不再请求。
//
// 变异自证（隔离副本实测）：
//   - applyDetail 不衔接（所查编号不同即不写）：「核验得 MidA」一例写不上已得，补取之后经 exhaustDetail 记为已失败，读取者另发了
//     兜底请求而红；sessiondetail_test.go 的 TestApplyDetailBridge 同红。
//   - applyDetail 不比所查编号（按所给的详情直接写）：「核验得 MidA」一例写入的是 songmid 而缺 songid，读取者没有候选、不扫描；
//     「核验得 MidB」一例写入已得 MidB、不再兜底，两例都红；TestApplyDetail、TestApplyDetailBridge 同红。
//   - qqmusic.go 里补取的封面结果之后不经 exhaustDetail：「核验得 MidB」一例的详情结果停在尚无、读取者不兜底而红；
//     assocwiring_test.go 的 TestRunSessionAssocWiring 同报。
func TestDetailHandoffBackfillSwitchesIDs(t *testing.T) {
	needAsyncFetch(t)
	for _, c := range []struct {
		name  string
		mid   string // 封面核验所得的 mid
		byMid []int  // 读取者按 songmid 的兜底请求
	}{
		{"核验得 MidA", "MidA", nil},
		{"核验得 MidB", "MidB", []int{2100}},
	} {
		t.Run(c.name, func(t *testing.T) {
			fetchArgs(t, func(sid uint32, smid string) (songDetail, bool) {
				if sid == 100 && smid == "" {
					return songDetail{state: detailGot, songMid: c.mid}, true
				}
				return failedDetail, true
			})
			e := recordEnv(assocItem{song: idURL(100), lyric: lyrOK})
			e.mem.play("百", idURL(100), "MidA")
			e.byMid.set("MidA", 100)
			r := newReplay(t, 0, map[string]replaySong{"百": detailSong(true, 2000,
				replayTry{lrcErr: true}, replayTry{lrcErr: true}, replayTry{lines: linesA, coverMs: 50})})
			r.reader = e
			r.heapMid = true
			r.heap = func(at int, _ uint32) (string, int) {
				if at >= 1000 {
					return "MidA", 0
				}
				return "", 0
			}
			r.run(0, 30000, 100, reopenAt("百", 15000))
			at15 := snapReader(r, e, 14900)
			end := snapReader(r, e, 30000)

			if got := startsOf(reqs(r, "lrc", "百")); !slices.Equal(got, []int{1000, 1500, 2000}) {
				t.Errorf("取词在 %v，期望 1.0、1.5、2.0 秒", got)
			}
			var queried []string
			for _, q := range reqs(r, "lrc", "百") {
				queried = append(queried, fmt.Sprintf("(%d,%s)", q.sid, q.smid))
			}
			if want := []string{"(0,MidA)", "(0,MidA)", "(100,)"}; !slices.Equal(queried, want) {
				t.Errorf("取词所查 %v，期望 %v", queried, want)
			}
			if n := len(reqs(r, "cover", "百")); n != 1 {
				t.Errorf("封面请求 %d 次，期望 1 次", n)
			}
			wantTimes(t, "读取者按 songmid 的兜底请求", at15.byMid, ms(c.byMid...))
			wantTimes(t, "读取者按 songid 的兜底请求", at15.byID, nil)
			wantTimes(t, "扫描", at15.scans, ms(2100, 3100, 4100, 6100, 10100))
			wantTimes(t, "重开之后的扫描", end.scans, ms(2100, 3100, 4100, 6100, 10100, 15400, 16400, 17400, 19400, 23400))
			wantTimes(t, "重开之后读取者按 songmid 的兜底请求", end.byMid, ms(c.byMid...))
			expectShownLast(t, r, assocLines)
		})
	}
}

// 请求计数（设计 §7）：换歌拍编号就绪，认领尝试取词成功、封面结果在 0.1 秒那一拍落地：封面请求失败 → 已失败，读取者兜底一次并
// 认出；封面核验通过 → 已得，读取者一次也不请求，同一 gen 的详情查询只有会话的那一次。两例第 10 秒读数回到开头、10.4 秒重开
// 同一首：详情结果保留，读取者重扫一轮、不增加请求，会话也不重查。
//
// 变异自证（隔离副本实测）：qqmusic.go 里封面结果落地不写详情结果（删去 landFetch 里 applyDetail 那一句）：读取者不兜底、不扫描，
// 两例红；TestRunSessionAssocWiring 同报。
func TestDetailHandoffCoverFailedFallback(t *testing.T) {
	needAsyncFetch(t)
	for _, c := range []struct {
		name  string
		cover songDetail
		fills []int
	}{
		{"封面请求失败", failedDetail, []int{100}},
		{"封面核验通过", gotMidA, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			fetchArgs(t, func(uint32, string) (songDetail, bool) { return c.cover, true })
			e := fillEnv()
			e.byID.set(100, "MidA")
			r := newReplay(t, 0, map[string]replaySong{"百": detailSong(false, 0, replayTry{lines: linesA, coverMs: 50})})
			r.reader = e
			r.run(0, 60000, 100, reopenAt("百", 10000))
			end := snapReader(r, e, 60000)

			if n := len(reqs(r, "lrc", "百")); n != 1 {
				t.Errorf("取词 %d 次，期望 1 次", n)
			}
			if n := len(reqs(r, "cover", "百")); n != 1 {
				t.Errorf("封面请求 %d 次，期望 1 次", n)
			}
			wantTimes(t, "读取者按 songid 的兜底请求", end.byID, ms(c.fills...))
			wantTimes(t, "读取者按 songmid 的兜底请求", end.byMid, nil)
			wantTimes(t, "扫描", end.scans, ms(100, 1100, 2100, 4100, 8100, 10400, 11400, 12400, 14400, 18400))
			expectShownLast(t, r, assocLines)
		})
	}
}

// 错误编号的会话一侧（设计 §7「错误编号与后缀误命中」）：songid=100，内存里有 A（Album/Singer/Title，MidA）与 B（DeluxeAlbum/
// Singer/Title，MidB），关联表有本首的 id 键条目、A 与 B 的 mid 键条目。封面接口给出另一首（id=200、mid=MidB）、不带 id、或不带 id
// 而 mid 为本首的：经 detailFromTrack 核验不过，0.1 秒封面结果落地时记为已失败（带 seen），会话一侧打一条「核验不过」的 Detail，
// 不选中 B；读取者兜底请求得到同一份响应，同样不用、照退避重发（0.1、2.1、6.1、14.1、30.1 秒）。40 秒内显示的一直是在线歌词，
// A、B 的歌词都不读。
// 变异自证（隔离副本实测）：detailFromTrack 不核对 id（只看 code 与 mid 的形式），三例的详情结果都成了已得（MidB、MidB、MidA），
// 读取者选中 B、B、A 并读那份歌词而红；detailverify_test.go 的 TestDetailFromTrack 等同红。
func TestDetailHandoffWrongCover(t *testing.T) {
	needAsyncFetch(t)
	for _, c := range []struct {
		name string
		id   string // track_info 的 id 原文，空即缺省
		mid  string
	}{
		{"id 是另一首的", "200", "MidB"},
		{"缺 id", "", "MidB"},
		{"缺 id、mid 为本首的", "", "MidA"},
	} {
		t.Run(c.name, func(t *testing.T) {
			stubAssocReports(t)
			track := func(queried uint32) songDetail { return detailFromTrack(queried, 0, json.RawMessage(c.id), c.mid) }
			fetchArgs(t, func(sid uint32, _ string) (songDetail, bool) { return track(sid), true })
			e := recordEnv(
				assocItem{song: idURL(100), lyric: lyrOK, offset: 700},
				assocItem{song: midURL("MidA"), lyric: lyrOK},
				assocItem{song: midURL("MidB"), lyric: lyrB, byUser: true},
			)
			e.mem.setPlaying("Album", "Singer", "Title")
			e.mem.putRecord("Album", "Singer", "Title", midURL("MidA"), "MidA")
			e.mem.putRecord("DeluxeAlbum", "Singer", "Title", midURL("MidB"), "MidB")
			// 读取者的兜底（fetchSongMidByID）对同一份响应同样核验，不是已得即报错。
			e.byID.setFn(func(id uint32) (string, error) {
				d := track(id)
				if d.state != detailGot {
					return "", i18n.Errorf("song detail for songid %d did not confirm the songid (%s)", id, d.seen)
				}
				return d.songMid, nil
			})
			r := newReplay(t, 0, map[string]replaySong{"Title": {durMs: 200000, singer: "Singer", sid: 100,
				tries: []replayTry{{lines: linesA, coverMs: 50}}}})
			r.reader = e
			r.run(0, 40000, 100, steady("Title"))
			end := snapReader(r, e, 40000)

			if n := len(reqs(r, "cover", "Title")); n != 1 {
				t.Errorf("封面请求 %d 次，期望 1 次", n)
			}
			wantTimes(t, "读 B 的歌词", end.readsB, nil)
			wantTimes(t, "读 A 的歌词", end.readsA, nil)
			expectNeverShown(t, r, assocLines)
			expectNeverShown(t, r, assocLines2)
			wantTimes(t, "读取者按 songid 的兜底请求", end.byID, ms(100, 2100, 6100, 14100, 30100))
			d := track(100)
			note := fmt.Sprintf(i18n.T("QQ Music song detail did not confirm the queried ID %s (response: %s)"), "100", d.seen)
			var notes []int
			for _, l := range r.logLines() {
				if strings.Contains(l.line, note) {
					notes = append(notes, l.ms)
				}
			}
			if d.state != detailFailed || d.seen == "" || !slices.Equal(notes, []int{100}) {
				t.Errorf("「核验不过」的 Detail 在 %v，期望恰一条、在 100ms（详情 %+v）\n期望的文字：%s", notes, d, note)
			}
		})
	}
}

// 代次隔离（设计 §7「编号补全的交接」；#220 设计 §6.2）：甲（songid 100）认领，第 5 秒换歌到乙（songid 200，gen 2，尚无），乙的
// 封面已得 MidB，只写到 gen 2，读取者 gen 2 认出乙、给出乙的歌词；读取者一次也不请求。
//   - 甲的封面已落地：0.1 秒已得 MidA，读取者认出甲、给出甲的歌词；甲的歌词只在 0.1 秒读过，乙的在 5.1 秒。
//   - 甲的封面在换歌时仍在飞（取封面 6 秒）：认领乙即取消，甲的详情结果始终没有写入，既不进 gen 1、也不进 gen 2。甲的歌词一次
//     也不读。
//
// #220 之前的复述在换歌的同一拍里以上一首的编号写入、由 applyDetail 按所查编号拦下；真会话里上一首迟到的封面结果先被作废拦下
// （S7，asyncidentity_test.go），到不了 applyDetail，按所查编号拦下的那一道由 sessiondetail_test.go 的 TestApplyDetail 守。
//
// 变异自证（隔离副本实测）：qqmusic.go 里认领不调 jobs.stop()（V2）、fetchjobs.go 的 stop 不调 cancel（V5）：「甲的封面在换歌时仍在
// 飞」一例甲的封面请求不再取消而红。applyDetail 不比所查编号：本例不红（见上）。
func TestDetailHandoffGenIsolation(t *testing.T) {
	needAsyncFetch(t)
	for _, c := range []struct {
		name    string
		coverMs int // 甲的取封面耗时
		readsA  []int
	}{
		{"甲的封面已落地", 50, []int{100}},
		{"甲的封面在换歌时仍在飞", 6000, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := recordEnv(assocItem{song: midURL("MidA"), lyric: lyrOK}, assocItem{song: midURL("MidB"), lyric: lyrB})
			e.mem.play("甲", midURL("MidA"), "MidA")
			r := newReplay(t, 0, map[string]replaySong{
				"甲": {durMs: 200000, singer: "S", sid: 100, smid: "MidA", tries: []replayTry{{lines: linesA, coverMs: c.coverMs}}},
				"乙": {durMs: 200000, singer: "S", sid: 200, smid: "MidB", tries: []replayTry{{lines: linesB, coverMs: 50}}},
			})
			r.reader = e
			r.run(0, 60000, 100, segs(seg{0, "甲", 0, true}, seg{5000, "乙", 0, true}))
			r.at(4900, func() { e.mem.play("乙", midURL("MidB"), "MidB") })
			end := snapReader(r, e, 60000)

			if c.coverMs > 5000 {
				if cv := reqs(r, "cover", "甲"); len(cv) != 1 || !cv[0].canceled || cv[0].end != 5000 {
					t.Errorf("甲的封面请求 %+v，期望 5 秒换歌时取消", cv)
				}
				expectNeverShown(t, r, assocLines)
			} else {
				var at5 []string
				for _, ev := range r.allEvents() {
					if d, ok := ev.data.(*player.AllLyricsData); ok && d.Count > 0 && ev.ms < 5000 && d.Lyrics[0].Text == "关联第一行" {
						at5 = append(at5, ev.String())
					}
				}
				if len(at5) == 0 {
					t.Errorf("5 秒之前没有发出甲的关联歌词；全部：%q", shownTexts(r))
				}
			}
			wantTimes(t, "读甲的歌词", end.readsA, ms(c.readsA...))
			wantTimes(t, "读乙的歌词", end.readsB, ms(5100))
			wantTimes(t, "读取者按 songid 的兜底请求", end.byID, nil)
			wantTimes(t, "读取者按 songmid 的兜底请求", end.byMid, nil)
			expectShownLast(t, r, assocLines2)
		})
	}
}
