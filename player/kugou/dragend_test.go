package kugou

// 本文件只测 #296（设计 doc/design/kugou-drag-end-296-design.md 3.1～3.3、第 6 节）：本首的停止归零读数增认同一 mix_song_id
// 的另一份（客户机上在线歌曲停下后 hash 换为另一份、origin_hash 为 32 个 0），播完保持记三项；「在结尾」去掉「在播」，暂停中
// 取暂停读数的位置；暂停中读到本首的暂停读数即落锚，跳过 3 s 在新位置补发 playback_pause（不发 status_update），入队失败逐拍
// 重试。用例注释里的「第 N 条」即设计第 6 节的编号；第 11 条即 stopzero_test.go 的第 21 条（TestStopZeroFarFromEnd，输入与期望
// 不变），第 22 条乙即改订前 stopzero_test.go 第 23 条的输入，第 26 条在 stopzero_test.go 的 TestStopZeroShape 与
// cdp/playinfo_test.go 的 TestPlayInfoMixSongIDTolerant。
//
// 夹具同 stopzero_test.go：midsessionnosong_test.go 的 runClear 与 samehashstopped_test.go 的 runStopped；取词等待期的写法同
// stopzeroswitch_test.go，事件通道满的写法同 durationlate_test.go 的 runChoke。读数取设计 1.2 的客户录制（下称 C）与 rec2 的
// 真实数值，行号写在用例注释里，裁成短序列；轮询间隔 100 ms，与探针的读数间隔一致。序列按会话读取的次数写：换歌那一轮读两次
// （换歌拍与取词后的重读）。
//
// 「补」是设计第 6 节之外补的：TestDragEndLocalReadyAtOtherCopyStopZero；第 8 条的同一 hash 子例、第 9 条的同一行内子例、第 27 条
// 的待发期间又一次暂停中跳转子例同属此类。
//
// 变异自证（经 go test -overlay 换入改过的 kugou.go，工作区不动；跑的是 player/kugou/... 全部用例，所列即全部变红的用例，实测。
// 数字为设计第 6 节的编号，括号里是子例；stopzero_test.go、stopzeroswitch_test.go 的用例写作「旧第 N 条」，即 #287 设计 5.2 的编号）：
//   - 本首不认 mix_song_id（stopZeroOf 只认 hash 与 origin_hash）：1（2）、2、3（3）、6、7（2）、8 另一份、补、12、17、26 的两行
//     本首行。设计未列 12（另一份认不出，Detail 日志少一条）、17（不清空）；
//   - 只在会话每拍判播完处不认（等待期、重读、交回落锚与保持照认）：同上，26 除外；换歌拍不取 mix_song_id：同上；
//   - mix_song_id 不看非零（为空、全 0 也比）：19（3）、26 的四行（含「本首 origin_hash 为 32 个 0」一行：两边 mix_song_id 同为
//     空串），另有旧第 9 条（TestStopZeroReplayOtherSong：上一首与新歌的 mix_song_id 同为空串）。设计未列旧第 9 条；
//   - 播完保持不记 mix_song_id：1（2）、2、3（3）、6、7（2）、8 另一份、补。设计未列 7、8、补，三者清空之后都还有另一份的停止
//     归零读数；
//   - 去掉 origin_hash 一条：4、26 的回落行，旧第 2、8、9 条、旧第 13 条的回落子例，另有 durationlate_test.go 的
//     TestDurLateFinishedAfterReread/第 33 条、TestDurLateFinishedDuringFetch/回落；
//   - origin_hash 仍按非空串判（32 个 0 也比）：26 的「读数 hash 也为 32 个 0」一行；
//   - endedAt 仍要求在播（会话与等待期时钟两处）：3（3）、4、5、8（2）、10、22 乙，另有旧第 32 条的暂停在结尾子例。设计未列
//     旧第 32 条（改订后即暂停在结尾之后放完）；只有等待期时钟仍要求在播：8 的同一 hash（另一份的 hash 不同，在等待期本就作为
//     换了 hash 交回，下一轮由会话判出，故补了同一 hash 子例）；
//   - 暂停读数不落锚（去掉暂停一支，只在状态变化那一拍落）：3（3）、4、5、9（2）、10、20、21、22 甲、25、27 的重试与待发期间
//     两子例，另有旧第 31 条的取词期间暂停子例。设计未列 22 甲、27、旧第 31 条，三者都以暂停中跳转的补发为断言之一；只补发、不
//     落锚：同上；
//   - 暂停中只在相差超过 3 s 时落锚：10；
//   - 暂停中跳转不发 playback_pause：3（3）、4、5、9（2）、20、21、22 甲、25、27 的重试与待发期间两子例、旧第 31 条的取词期间
//     暂停子例。设计未列 4、5、22 甲、27、旧第 31 条；
//   - 暂停中跳转也发 status_update：同上，27 只红待发期间一例（重试子例那一拍通道满，status_update 同样丢弃）；
//   - 暂停中跳转门槛改为 0：10；
//   - 暂停中的停止、过渡态读数也落锚（暂停一支不看播放态）：15（2）、20、23、24、25，旧第 23 条（改订后）、旧第 32 条的暂停在中途
//     子例，另有 TestMidSessionNoSongTransitionNotCleared、prevprogress_test.go 的 TestTransient 七个用例、
//     TestSameHashStoppedRereadThenReconfirmed。设计只列 20 与旧第 23 条；
//   - 暂停读数进度不合法时冻结取读数的进度（按时长封顶）：23；
//   - 去掉 #195 的过滤（过渡态读数的进度一律落锚）：24，另有 prevprogress_test.go 的 TestTransient 十一个用例、
//     TestSameHashStoppedRereadThenReconfirmed、TestSameHashStoppedReconfirmedSeekKept；
//   - 暂停中跳转以 Emit 发出（入队失败即丢、不置待发）：27 的重试；入队成功也不清待发：27 的待发期间；待发的重试不看是否在走：
//     27 的恢复播放；换歌不清待发：27 的换歌；暂停中跳转不置行号为未定：9 的同一行内；
//   - 等待期交回落锚处不认 mix_song_id：8 另一份；取词后的重读不认：7 的重读；借来的时长不认（borrowFrom）：补；
//   - cdp.PlayInfo.MixSongID 仍为 string（只跑 cdp 包；本包的 acap 经 UnmarshalJSON 赋值，本包随之编译不过）：
//     cdp/playinfo_test.go 的 TestPlayInfoMixSongIDTolerant；
//   - isProgressValid 不拒非有限值（去掉 NaN、无穷大一条）：23 补的 NaN 子例（Inf 子例不红：+Inf 超出时长上限、-Inf 小于 0，
//     本就不合法）。
// 不红的四条，均为等价变异：
//   - 清空时不复位 lastMix：清空之后读到歌必经换歌拍重取（设计 6.5 已预期）；
//   - 清空时不清待发：清空之后没有本首，各拍在重试之前即进无歌分支，读到歌必经换歌拍的复位；
//   - 在线取词等待期不认 mix_song_id（awaitOnlineOrLocal 只收 hash 与 origin_hash）：另一份的 hash 不同，本就作为换了 hash 当拍
//     交回，交回处（上面「等待期交回落锚处」一条所守）以等待期时钟落锚，下一轮会话以同一时钟判出播完，事件相同；
//   - 暂停一支不看 isPlaying：读到暂停的拍，状态变化检测（在其之前）或换歌拍已按本拍读数把 isPlaying 置假。

import (
	"bytes"
	"fmt"
	stdlog "log"
	"strings"
	"testing"

	"Metabox-Nexus-PlayerCap/i18n"
	"Metabox-Nexus-PlayerCap/player"
	"Metabox-Nexus-PlayerCap/player/kugou/cdp"
	klyric "Metabox-Nexus-PlayerCap/player/kugou/lyric"
)

// C 的两首歌（设计 1.2）：播放时为 320k 的一份，停下后持续回 128k 那一份的停止归零读数；两份的 origin_hash 都为 32 个 0，
// mix_song_id、文件名与时长相同。
const (
	akinaPlay, akinaStop, akinaMix = "1d249e2f", "22215d9a", "28477133" // 中森明菜 - トワイライト~夕暮れ便り
	kokiaPlay, kokiaStop, kokiaMix = "f43d0b28", "e0606ca4", "89349560" // KOKIA - Nostalgia
	akinaDur, kokiaDur             = 283.585, 278.700
)

// cust 是 C 里 hash 这一份的读数：origin_hash 为 32 个 0，mix_song_id 为 mix，文件名取播放时那一份 play 的。
func cust(play, hash, mix, status string, sec, durSec float64) *cdp.PlayInfo {
	r := acap(hash, zero32, mix, status, sec, durSec)
	r.Filename = sessionTitle(play)
	return r
}

// akina 是中森明菜这首播放时那一份的读数；akinaEnd 是停下后另一份的停止归零读数。kokia、kokiaEnd 同理。
func akina(status string, sec float64) *cdp.PlayInfo {
	return cust(akinaPlay, akinaPlay, akinaMix, status, sec, akinaDur)
}
func akinaEnd() *cdp.PlayInfo { return cust(akinaPlay, akinaStop, akinaMix, "stopped", 0, akinaDur) }
func kokia(status string, sec float64) *cdp.PlayInfo {
	return cust(kokiaPlay, kokiaPlay, kokiaMix, status, sec, kokiaDur)
}
func kokiaEnd() *cdp.PlayInfo { return cust(kokiaPlay, kokiaStop, kokiaMix, "stopped", 0, kokiaDur) }

// mixed 是构造的 hash 这首（origin_hash 为空、mix_song_id 为 mix）的读数，其余同 read。
func mixed(hash, mix, status string, sec, durSec float64) *cdp.PlayInfo {
	return acap(hash, "", mix, status, sec, durSec)
}

// runLogged 以 reads 跑一次 runClear，返回全部事件与其间打出的日志（截取同 runStopped）。
func runLogged(t *testing.T, o clearOpts, reads ...*cdp.PlayInfo) ([]player.Event, string) {
	t.Helper()
	var buf bytes.Buffer
	w := stdlog.Writer()
	stdlog.SetOutput(&buf)
	defer stdlog.SetOutput(w)
	evts := runClear(t, o, reads...)
	return evts, buf.String()
}

// checkDetails 断言不在结尾的停止归零读数的 Detail 日志（stopZeroDetail）恰为 want 这几条，按先后。
func checkDetails(t *testing.T, logs string, want ...string) {
	t.Helper()
	prefix, _, _ := strings.Cut(i18n.T(stopZeroDetail), "%")
	if n := strings.Count(logs, prefix); n != len(want) {
		t.Fatalf("这一类 Detail 日志 %d 条，应为 %d 条 %q；日志：\n%s", n, len(want), want, logs)
	}
	rest := logs
	for _, w := range want {
		i := strings.Index(rest, w)
		if i < 0 {
			t.Fatalf("缺少（或先后不对）Detail 日志「%s」；日志：\n%s", w, logs)
		}
		rest = rest[i+len(w):]
	}
}

// detailOf 是推算位置 pos、时长 dur、在播与否的那一条 Detail 日志。
func detailOf(pos, dur float32, playing bool) string {
	p := i18n.T("no")
	if playing {
		p = i18n.T("yes")
	}
	return fmt.Sprintf(i18n.T(stopZeroDetail), pos, dur, p)
}

const (
	pauseEvt  = player.EventPlaybackPause
	resumeEvt = player.EventPlaybackResume
)

// ── 6.2 正例 ──

// 第 1 条：自然播完，hash 换为同 mix_song_id 的另一份、origin_hash 为 32 个 0（表驱动，C 第 1、6 次）。当拍 waiting_song 与恰好
// 一条 clear_song_data，清空之后再走 4 拍另一份的停止归零读数，没有任何事件；all_lyrics 只有播放时那一份的一条，不宣告另一份。
func TestDragEndFinishedOtherCopy(t *testing.T) {
	for _, c := range []struct {
		name    string
		a, b, c float64 // 换歌拍（换歌拍与重读两次读数）与其后两拍的进度
	}{
		{"甲 C L190～L194", 283.342, 283.441, 283.542},
		{"乙 C L1713～L1716", 283.245, 283.348, 283.446},
	} {
		t.Run(c.name, func(t *testing.T) {
			sum := clearSummary(runClear(t, clearOpts{pollMs: 100}, seq(
				repeat(2, akina("playing", c.a)), []*cdp.PlayInfo{akina("playing", c.b), akina("playing", c.c)},
				repeat(5, akinaEnd()),
			)...))
			checkFinished(t, sum, playingOf(akinaPlay))
			checkSeq(t, "宣告、状态与清空", pick(sum, player.EventAllLyrics), []string{
				playingOf(akinaPlay), fmt.Sprintf("all_lyrics:%s@%.2f", sessionTitle(akinaPlay), float32(c.a)), waitingSong, player.EventClearSongData,
			})
		})
	}
}

// 第 2 条：播放中拖到结尾，读到结尾进度（C L1787～L1793，结尾进度取 PlayerCap 读到的 283.58，L1791）：playing 1.327 ×2、1.425、
// 1.528、1.528 → playing 283.580 → 另一份的停止归零读数 ×5。前跳发 playback_resume（283.58），下一拍清空。
func TestDragEndSeekToEndWhilePlaying(t *testing.T) {
	got, _ := runStopped(t, 100, false, seq(
		repeat(2, akina("playing", 1.327)),
		[]*cdp.PlayInfo{akina("playing", 1.425), akina("playing", 1.528), akina("playing", 1.528), akina("playing", 283.580)},
		repeat(5, akinaEnd()),
	)...)
	checkSeq(t, "状态类事件", got, []string{playingOf(akinaPlay), posOf(resumeEvt, 283.580), waitingSong, player.EventClearSongData})
}

// 第 3 条：暂停中拖到结尾再点播放（表驱动，C 第 4、3、8 次）。拖动期间每跳过 3 s 补发一条新位置的 playback_pause，不伴
// status_update；点播放后首个读数即另一份的停止归零读数，按暂停读数落下的锚点在结尾，当拍清空。
func TestDragEndPausedSeekToEndThenPlay(t *testing.T) {
	for _, c := range []struct {
		name  string
		reads []*cdp.PlayInfo
		want  []string
	}{
		{"甲 C L1250～L1289", seq(
			repeat(2, akina("playing", 1.107)), once(akina("playing", 1.211)),
			repeat(3, akina("pasued", 1.312)), repeat(3, akina("pasued", 277.110)), repeat(3, akina("pasued", 283.580)),
			repeat(5, akinaEnd()),
		), []string{
			playingOf(akinaPlay), posOf(pauseEvt, 1.312), pausedOf(akinaPlay), posOf(pauseEvt, 277.110), posOf(pauseEvt, 283.580),
			waitingSong, player.EventClearSongData,
		}},
		{"乙 C L747～L779（暂停读数的进度等于时长）", seq(
			repeat(2, kokia("playing", 270.193)), repeat(3, kokia("pasued", 270.245)), repeat(3, kokia("pasued", 278.700)),
			repeat(5, kokiaEnd()),
		), []string{
			playingOf(kokiaPlay), posOf(pauseEvt, 270.245), pausedOf(kokiaPlay), posOf(pauseEvt, 278.700),
			waitingSong, player.EventClearSongData,
		}},
		{"丙 C L1931～L1964", seq(
			repeat(2, akina("playing", 229.142)), repeat(3, akina("pasued", 229.240)), repeat(3, akina("pasued", 283.580)),
			repeat(5, akinaEnd()),
		), []string{
			playingOf(akinaPlay), posOf(pauseEvt, 229.240), pausedOf(akinaPlay), posOf(pauseEvt, 283.580),
			waitingSong, player.EventClearSongData,
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, _ := runStopped(t, 100, false, c.reads...)
			checkSeq(t, "状态类事件", got, c.want)
		})
	}
}

// 第 4 条：同上，origin_hash 非零（我方形状，hash 回落为 origin_hash）：online playing 100.0 ×2 → pasued 100.1 ×2 → pasued 338.1
// ×2 → 回落读数 ×3。只依赖 3.2、3.3，不依赖 mix_song_id。
func TestDragEndPausedSeekToEndOriginFallback(t *testing.T) {
	got, _ := runStopped(t, 100, false, seq(
		repeat(2, online("playing", 100.0)), repeat(2, online("pasued", 100.1)), repeat(2, online("pasued", 338.1)),
		repeat(3, fallback()),
	)...)
	checkSeq(t, "状态类事件", got, []string{
		playingOf(onlineHash), posOf(pauseEvt, 100.1), pausedOf(onlineHash), posOf(pauseEvt, 338.1), waitingSong, player.EventClearSongData,
	})
}

// 第 5 条：同上，同一 hash（伴奏、本地文件的形状）：A（时长 277.968）playing 100.0 ×2 → pasued 100.1 ×2 → pasued 277.9 ×2 →
// 停止归零读数 ×3。
func TestDragEndPausedSeekToEndSameHash(t *testing.T) {
	got, _ := runStopped(t, 100, false, seq(
		repeat(2, read("A", "playing", 100.0, 277.968)), repeat(2, read("A", "pasued", 100.1, 277.968)),
		repeat(2, read("A", "pasued", 277.9, 277.968)), repeat(3, stopZero("A", 277.968)),
	)...)
	checkSeq(t, "状态类事件", got, []string{
		playingOf("A"), posOf(pauseEvt, 100.1), pausedOf("A"), posOf(pauseEvt, 277.9), waitingSong, player.EventClearSongData,
	})
}

// 第 6 条：播完保持按 mix_song_id：第 1 条甲之后另一份的停止归零读数共 20 拍，其间夹 nil、{} 各两拍 → 播放时那一份的停止归零读数
// （C L67 的起播瞬态）→ playing 0 ×2 → playing 0.1。waiting_song 与清空各一次，其间不宣告；播放时那一份的停止归零读数属保持；
// 读到 playing 按会话第一首宣告一次并报 playing。
func TestDragEndHeldByMix(t *testing.T) {
	e := akinaEnd()
	hold := seq(repeat(4, e), []*cdp.PlayInfo{nil}, repeat(4, e), []*cdp.PlayInfo{{}}, repeat(4, e),
		[]*cdp.PlayInfo{nil}, repeat(4, e), []*cdp.PlayInfo{{}}, repeat(4, e))
	sum := clearSummary(runClear(t, clearOpts{pollMs: 100}, seq(
		repeat(2, akina("playing", 283.342)), []*cdp.PlayInfo{akina("playing", 283.441), akina("playing", 283.542)},
		hold,
		[]*cdp.PlayInfo{akina("stopped", 0), akina("playing", 0), akina("playing", 0), akina("playing", 0.1)},
	)...))
	checkSeq(t, "宣告、状态与清空", pick(sum, player.EventAllLyrics, player.EventPlaybackPause, player.EventPlaybackResume), []string{
		playingOf(akinaPlay), fmt.Sprintf("all_lyrics:%s@%.2f", sessionTitle(akinaPlay), float32(283.342)), waitingSong, player.EventClearSongData,
		playingOf(akinaPlay), fmt.Sprintf("all_lyrics:%s@%.2f", sessionTitle(akinaPlay), float32(0)),
	})
}

// 第 7 条：换歌一轮里按 mix_song_id 认出播完。
//   - 等待期（有读取者、本地不回结果、在线取词阻塞 3 s，同 stopzeroswitch_test.go 第 12 条）：换歌拍 playing 282.0 → 等待期
//     另一份的停止归零读数 40 拍。状态与清空恰为 playing、waiting_song、clear_song_data，都在取词完成标记之前；不发播放时那一份
//     的 all_lyrics，不宣告另一份。
//   - 取词后的重读（没有读取者）：换歌拍 playing 282.0 → 重读另一份的停止归零读数 → 停止归零读数 ×3。不发播放时那一份的
//     all_lyrics 与 lyric_update；下一拍 waiting_song 与清空。
func TestDragEndOtherCopyInSwitchRound(t *testing.T) {
	t.Run("等待期", func(t *testing.T) {
		sum := clearSummary(runClear(t, awaitOpts(), seq(once(akina("playing", 282.0)), repeat(40, akinaEnd()))...))
		checkSeq(t, "状态、清空、取词完成与宣告", pick(sum, kugouFetchDone, player.EventAllLyrics),
			[]string{playingOf(akinaPlay), waitingSong, player.EventClearSongData, kugouFetchDone})
	})
	t.Run("取词后的重读", func(t *testing.T) {
		sum := clearSummary(runClear(t, clearOpts{pollMs: 100}, seq(once(akina("playing", 282.0)), repeat(4, akinaEnd()))...))
		checkSeq(t, "状态、清空与歌词", pick(sum, player.EventAllLyrics, player.EventLyricUpdate),
			[]string{playingOf(akinaPlay), waitingSong, player.EventClearSongData})
	})
}

// 第 8 条：换歌一轮里暂停中拖到结尾再播完（等待期，写法同第 7 条）：换歌拍 playing 100.0 → 等待期 pasued 100.1 ×2 → pasued
// 拖到处 ×3 → 停止归零读数 40 拍。等待期时钟冻结在拖到处、不在播，读到停止归零读数即判播完：状态与清空恰为 playing、
// waiting_song、clear_song_data，都在取词完成标记之前（等待期的暂停随本轮交回而不发）。
//   - 另一份：C 的中森明菜，拖到 283.580，停止归零读数为另一份的。
//   - 同一 hash（设计之外补）：A（时长 277.968）拖到 277.9，停止归零读数为 A 的。另一份的 hash 不同，在等待期本就作为换了 hash
//     交回、下一轮由会话判出播完；同一 hash 的只有等待期时钟一处判得出，守 3.2「waitClock.ended 不看播放态」。
func TestDragEndPausedSeekToEndDuringFetch(t *testing.T) {
	for _, c := range []struct {
		name, hash string
		reads      []*cdp.PlayInfo
	}{
		{"另一份", akinaPlay, seq(
			once(akina("playing", 100.0)), repeat(2, akina("pasued", 100.1)), repeat(3, akina("pasued", 283.580)), repeat(40, akinaEnd()),
		)},
		{"同一 hash", "A", seq(
			once(read("A", "playing", 100.0, 277.968)), repeat(2, read("A", "pasued", 100.1, 277.968)),
			repeat(3, read("A", "pasued", 277.9, 277.968)), repeat(40, stopZero("A", 277.968)),
		)},
	} {
		t.Run(c.name, func(t *testing.T) {
			sum := clearSummary(runClear(t, awaitOpts(), c.reads...))
			checkSeq(t, "状态、清空、暂停恢复、取词完成与宣告", pick(sum, kugouFetchDone, player.EventAllLyrics, player.EventPlaybackPause, player.EventPlaybackResume),
				[]string{playingOf(c.hash), waitingSong, player.EventClearSongData, kugouFetchDone})
		})
	}
}

// 借来的时长与另一份的首个停止归零读数同拍就绪（设计之外补，守设计第 2 节第 1 项；写法同 acapdur_test.go 第 31、32 条）：有读取者；
// B（origin_hash 为 C、mix_song_id 为 M）换歌拍 playing 309.6、时长 0 → 重读同 → playing 309.7 至 309.9（本地库一直没有值）→
// 另一份 X（mix_song_id 为 M、origin_hash 为 32 个 0）的停止归零读数，本地库这一次读取起给出 {B, 310047} → 同 ×4。另一份的停止归零
// 读数同样在判播完之前采用本地库的值：当拍 waiting_song 与恰一条 clear_song_data；没有 X 的宣告（all_lyrics 恰一条）。
func TestDragEndLocalReadyAtOtherCopyStopZero(t *testing.T) {
	x := acap("X", zero32, "M", "stopped", 0, 0)
	x.Filename = sessionTitle("B")
	src := &queueSource{reads: seq(toEnd(), repeat(5, x))}
	evts := runQueue(t, readerOpts(dbRows(src, dbRow{5, "B", 310047})), src)
	checkFinished(t, clearSummary(evts), playingOf("B"))
	checkSeq(t, "all_lyrics", lyricDurs(evts), []string{durOf("B", 0, 3)})
}

// 第 9 条：暂停中跳转的事件。A（时长 283.585）playing 100.0 ×2 → pasued 100.1 ×2 → pasued 跳转处 ×2 → playing 跳转处 +0.1 →
// +0.2。暂停那一拍 playback_pause 与 paused；跳转那一拍只补发一条新位置的 playback_pause，不发 status_update，紧跟新位置所在行
// 的 lyric_update（position 为跳转处）；开始播放照现行发 playback_resume 与 playing。取词桩返回两行（第 1 行在 120 s）。
//   - 跨行：跳到 150.0，当前行由第 0 行换到第 1 行。
//   - 同一行内：跳到 110.0，当前行仍是第 0 行，行号置为未定之后按新位置重发一次。
func TestDragEndPausedSeekEvents(t *testing.T) {
	lyr := func(*KuGouPlayer, string) ([]klyric.Line, error) { return twoLines(120), nil }
	for _, c := range []struct {
		name string
		to   float64
		line string // 跳转之后的当前行
	}{
		{"跨行", 150.0, lineOf(1, "二", 150.0, 283.585)},
		{"同一行内", 110.0, lineOf(0, "一", 110.0, 283.585)},
	} {
		t.Run(c.name, func(t *testing.T) {
			evts := runClear(t, clearOpts{pollMs: 100, fetch: lyr}, seq(
				repeat(2, read("A", "playing", 100.0, 283.585)), repeat(2, read("A", "pasued", 100.1, 283.585)),
				repeat(2, read("A", "pasued", c.to, 283.585)),
				[]*cdp.PlayInfo{read("A", "playing", c.to+0.1, 283.585), read("A", "playing", c.to+0.2, 283.585)},
			)...)
			checkSeq(t, "状态类事件", stoppedSummary(evts, false), []string{
				playingOf("A"), posOf(pauseEvt, 100.1), pausedOf("A"), posOf(pauseEvt, float32(c.to)), posOf(resumeEvt, float32(c.to+0.1)), playingOf("A"),
			})
			checkSeq(t, "歌词与暂停恢复", lyricsAndTimes(durSummary(evts)), []string{
				lyricsOf("A", 283.585, 100.0, 2), lineOf(0, "一", 100.0, 283.585),
				timeOf(pauseEvt, 100.1, 283.585), timeOf(pauseEvt, c.to, 283.585), c.line, timeOf(resumeEvt, c.to+0.1, 283.585),
			})
		})
	}
}

// 第 10 条：暂停中小幅拖动只落锚：A（时长 283.585）playing 278.9 ×2 → pasued 279.0 ×2（离结尾 4.585 s）→ pasued 281.0 ×2（相差
// 2 s，离结尾 2.585 s）→ 停止归零读数 ×3。281.0 那一拍不补发；锚点随之落到 281.0，停止归零读数当拍清空。
func TestDragEndPausedSmallSeekOnlyAnchors(t *testing.T) {
	got, _ := runStopped(t, 100, false, seq(
		repeat(2, read("A", "playing", 278.9, 283.585)), repeat(2, read("A", "pasued", 279.0, 283.585)),
		repeat(2, read("A", "pasued", 281.0, 283.585)), repeat(3, stopZero("A", 283.585)),
	)...)
	checkSeq(t, "状态类事件", got, []string{playingOf("A"), posOf(pauseEvt, 279.0), pausedOf("A"), waitingSong, player.EventClearSongData})
}

// 第 27 条：暂停中跳转补发入队失败后重试（设计 3.3 第 3 条）。写法同 durationlate_test.go 的 runChoke：轮询间隔为 0，每次读取之前
// 先取走已有的事件；第 4 次读取之前把事件通道塞满，这一拍的补发与重试都入队失败，下一次读取之前通道随取走而放开。A（时长
// 283.585）playing 100.0 ×2 → pasued 100.1 ×2 → 通道满 → pasued 150.0 → 之后各例不同。
//   - 重试：pasued 150.0 ×2 → playing 150.1。通道放开后的首拍补出恰一条 playback_pause（150.0），之后不再补发；playing 150.1 那拍
//     照现行发 playback_resume 与 playing。
//   - 通道满期间即恢复播放：playing 150.1 → 150.2。待发取消，不补发暂停。
//   - 通道满期间换歌：B（时长 200）pasued 0 ×2 → pasued 0。待发取消，B 宣告（paused）之后不补发暂停。B 取暂停：换成在播的话，
//     不取消的待发也因在播而作罢，看不出取消。
//   - 待发期间又一次暂停中跳转（设计之外补，守 3.3 第 3 条「成功即清待发」）：pasued 200.0 ×2 → playing 200.1。通道放开后的首拍
//     以新位置补发恰一条 playback_pause（200.0），不再补 150.0 的，也不重复。
func TestDragEndPausedSeekRetry(t *testing.T) {
	head := seq(repeat(2, read("A", "playing", 100.0, 283.585)), repeat(2, read("A", "pasued", 100.1, 283.585)),
		once(read("A", "pasued", 150.0, 283.585)))
	for _, c := range []struct {
		name string
		tail []*cdp.PlayInfo
		want []string
	}{
		{"重试", seq(repeat(2, read("A", "pasued", 150.0, 283.585)), once(read("A", "playing", 150.1, 283.585))), []string{
			playingOf("A"), timeOf(pauseEvt, 100.1, 283.585), pausedOf("A"), timeOf(pauseEvt, 150.0, 283.585),
			timeOf(resumeEvt, 150.1, 283.585), playingOf("A"),
		}},
		{"通道满期间即恢复播放", seq(once(read("A", "playing", 150.1, 283.585)), once(read("A", "playing", 150.2, 283.585))), []string{
			playingOf("A"), timeOf(pauseEvt, 100.1, 283.585), pausedOf("A"), timeOf(resumeEvt, 150.1, 283.585), playingOf("A"),
		}},
		{"通道满期间换歌", seq(repeat(2, read("B", "pasued", 0, 200)), once(read("B", "pasued", 0, 200))), []string{
			playingOf("A"), timeOf(pauseEvt, 100.1, 283.585), pausedOf("A"), pausedOf("B"),
		}},
		{"待发期间又一次暂停中跳转", seq(repeat(2, read("A", "pasued", 200.0, 283.585)), once(read("A", "playing", 200.1, 283.585))), []string{
			playingOf("A"), timeOf(pauseEvt, 100.1, 283.585), pausedOf("A"), timeOf(pauseEvt, 200.0, 283.585),
			timeOf(resumeEvt, 200.1, 283.585), playingOf("A"),
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			sum := durSummary(runChoke(t, chokeOpts{full: 4}, seq(head, c.tail)...))
			checkSeq(t, "状态与暂停恢复", only(sum, player.EventPlaybackPause, player.EventPlaybackResume, "playing|", "paused|"), c.want)
		})
	}
}

// ── 6.3 反例 ──

// 第 12 条：播放中快速拖到结尾、读不到结尾进度（C L615～L619，设计 3.5，负责人定甲）：playing 271.593 ×2、271.693、271.789 →
// 另一份的停止归零读数 ×5。认出是本首，但推算位置 271.889 不在结尾：打一条 Detail，按换歌宣告另一份、不发状态，与现行相同；
// 宣告之后另一份自己的停止归零读数（推算位置 0、不在播）再打一条。没有 waiting_song 与清空。
func TestDragEndFastSeekMissed(t *testing.T) {
	evts, logs := runLogged(t, clearOpts{pollMs: 100}, seq(
		repeat(2, akina("playing", 271.593)), []*cdp.PlayInfo{akina("playing", 271.693), akina("playing", 271.789)},
		repeat(5, akinaEnd()),
	)...)
	sum := clearSummary(evts)
	checkSeq(t, "宣告、状态与清空", pick(sum, player.EventAllLyrics, player.EventPlaybackPause, player.EventPlaybackResume), []string{
		playingOf(akinaPlay), fmt.Sprintf("all_lyrics:%s@%.2f", sessionTitle(akinaPlay), float32(271.593)),
		fmt.Sprintf("all_lyrics:%s@%.2f", sessionTitle(akinaPlay), float32(0)),
	})
	checkDetails(t, logs, detailOf(271.889, akinaDur, true), detailOf(0, akinaDur, false))
}

// 第 13 条：开播 3 s 内拖到底（C L1550～L1553）：playing 1.578 ×2、1.681、1.732 → 另一份的停止归零读数 ×5。推算位置 1.832，离
// 结尾、离开头都不满足：没有 waiting_song 与清空，按换歌宣告另一份。
func TestDragEndFastSeekNearStart(t *testing.T) {
	sum := clearSummary(runClear(t, clearOpts{pollMs: 100}, seq(
		repeat(2, akina("playing", 1.578)), []*cdp.PlayInfo{akina("playing", 1.681), akina("playing", 1.732)},
		repeat(5, akinaEnd()),
	)...))
	checkSeq(t, "宣告、状态与清空", pick(sum, player.EventAllLyrics, player.EventPlaybackPause, player.EventPlaybackResume), []string{
		playingOf(akinaPlay), fmt.Sprintf("all_lyrics:%s@%.2f", sessionTitle(akinaPlay), float32(1.578)),
		fmt.Sprintf("all_lyrics:%s@%.2f", sessionTitle(akinaPlay), float32(0)),
	})
}

// 第 14 条：启动恢复，随后起播瞬态的 hash 为另一份（C L7～L71）：会话第一首 22215d9a 的停止归零读数 30 拍 → 1d249e2f 的停止归零
// 读数（换歌拍）→ playing 0（重读）→ playing 0.094 → 0.195。按 mix_song_id 认出 1d249e2f 的停止归零读数是本首，推算位置 0，
// 不在结尾，照旧按换歌宣告：paused、playback_resume、playing，没有 waiting_song 与清空。
func TestDragEndStartupRestoreOtherCopy(t *testing.T) {
	sum := clearSummary(runClear(t, clearOpts{pollMs: 100}, seq(
		repeat(30, akinaEnd()),
		[]*cdp.PlayInfo{akina("stopped", 0), akina("playing", 0), akina("playing", 0.094), akina("playing", 0.195)},
	)...))
	checkSeq(t, "状态与清空", statusAndClear(sum), []string{pausedOf(akinaPlay), player.EventPlaybackResume, playingOf(akinaPlay)})
}

// 第 15 条：伴唱开着起播，原唱读出一次停止归零读数（rec2 L1479～L1488，20.1.61）：上一首 38c20f99 playing 5.849 ×2 → 原唱
// ffb70fce stopped 5.950（origin_hash 4b18660d、mix_song_id 32044729、时长 296.672）→ 伴唱 fb1db961 playing 0（重读，hash 不同、
// 不采纳）→ fb1db961 playing 0（换歌拍；origin_hash、mix_song_id 同原唱）→ 重读 playing 0 → ffb70fce 的停止归零读数 → fb1db961
// playing 0 ×2 → 0.034 → 0.081。ffb70fce 按 mix_song_id 认作本首，推算位置约 0.1 s，不在结尾。两子例都没有 waiting_song 与清空：
//   - 甲 照录制，伴唱时长为 0（3.2 第 1 条不成立）；
//   - 乙 伴唱时长改为 296.672（构造，代表时长已借到；由 3.2 第 2 条挡住）。
func TestDragEndAccompOriginalStopZero(t *testing.T) {
	prev := func(sec float64) *cdp.PlayInfo {
		return acap("38c20f99", "14cbd7de", "28232616", "playing", sec, 376.000)
	}
	orig := func(sec float64) *cdp.PlayInfo {
		return acap("ffb70fce", "4b18660d", "32044729", "stopped", sec, 296.672)
	}
	for _, c := range []struct {
		name string
		dur  float64
	}{
		{"甲 伴唱时长为 0", 0},
		{"乙 伴唱时长 296.672", 296.672},
	} {
		t.Run(c.name, func(t *testing.T) {
			acc := func(sec float64) *cdp.PlayInfo {
				return acap("fb1db961", "4b18660d", "32044729", "playing", sec, c.dur)
			}
			sum := clearSummary(runClear(t, clearOpts{pollMs: 100}, seq(
				repeat(2, prev(5.849)), []*cdp.PlayInfo{orig(5.950), acc(0), acc(0), acc(0), orig(0), acc(0), acc(0), acc(0.034), acc(0.081)},
			)...))
			checkSeq(t, "状态与清空", statusAndClear(sum), []string{playingOf("38c20f99"), playingOf("fb1db961"), playingOf("fb1db961")})
		})
	}
}

// 第 16 条：中途切到同 mix_song_id 的另一份，起播先给停止归零读数（构造，未录）：A（mix_song_id M，时长 283.585）playing 100.0
// ×2、100.1 → A2（M）的停止归零读数 → A2 playing 100.2 ×2 → 100.3。推算位置 100.2，不在结尾：没有 waiting_song 与清空，宣告 A2，
// 同现行。
func TestDragEndMidSongOtherCopy(t *testing.T) {
	got, _ := runStopped(t, 100, false, seq(
		repeat(2, mixed("A", "M", "playing", 100.0, 283.585)), once(mixed("A", "M", "playing", 100.1, 283.585)),
		once(mixed("A2", "M", "stopped", 0, 283.585)),
		repeat(2, mixed("A2", "M", "playing", 100.2, 283.585)), once(mixed("A2", "M", "playing", 100.3, 283.585)),
	)...)
	checkSeq(t, "状态类事件", got, []string{playingOf("A"), posOf(resumeEvt, 100.2), playingOf("A2")})
}

// 第 17 条：结尾处切到同 mix_song_id 的另一份（构造，未录）：A playing 283.3 ×2、283.4 → A2 的停止归零读数 → A2 playing 0 ×2 → 0.1。
// 这是记录已知风险现状的用例，不是需求（设计第 10 节第 3 条，已接受的风险）：这一读数与播完在当拍逐字段相同，不加时间上的等待
// 就分不出，现状是清屏一次、随即按会话第一首宣告 A2。行为若被改变，本例变红，应回到设计第 10 节第 3 条重新评估。
func TestDragEndSwitchToOtherCopyAtEnd(t *testing.T) {
	sum := clearSummary(runClear(t, clearOpts{pollMs: 100}, seq(
		repeat(2, mixed("A", "M", "playing", 283.3, 283.585)), once(mixed("A", "M", "playing", 283.4, 283.585)),
		once(mixed("A2", "M", "stopped", 0, 283.585)),
		repeat(2, mixed("A2", "M", "playing", 0, 283.585)), once(mixed("A2", "M", "playing", 0.1, 283.585)),
	)...))
	checkSeq(t, "状态与清空", statusAndClear(sum), []string{playingOf("A"), waitingSong, player.EventClearSongData, playingOf("A2")})
}

// 第 18 条：队列里同一首出现两次，顺序播放从前一项放到后一项，后一项起播没有停止归零读数：没有 waiting_song 与清空。
//   - 甲 同一 hash：A playing 283.3 ×2、283.4 → A playing 0 → 0.1 → 0.2：恰一条 playback_resume（0）。
//   - 乙 另一份：A playing 283.3 ×2、283.4 → A2（同一 mix_song_id）playing 0 ×2 → 0.1：按换歌宣告 A2。
func TestDragEndSameSongTwiceInQueue(t *testing.T) {
	head := seq(repeat(2, mixed("A", "M", "playing", 283.3, 283.585)), once(mixed("A", "M", "playing", 283.4, 283.585)))
	t.Run("甲 同一 hash", func(t *testing.T) {
		got, _ := runStopped(t, 100, false, seq(head, []*cdp.PlayInfo{
			mixed("A", "M", "playing", 0, 283.585), mixed("A", "M", "playing", 0.1, 283.585), mixed("A", "M", "playing", 0.2, 283.585),
		})...)
		checkSeq(t, "状态类事件", got, []string{playingOf("A"), posOf(resumeEvt, 0)})
	})
	t.Run("乙 另一份", func(t *testing.T) {
		got, _ := runStopped(t, 100, false, seq(head, repeat(2, mixed("A2", "M", "playing", 0, 283.585)),
			once(mixed("A2", "M", "playing", 0.1, 283.585)))...)
		checkSeq(t, "状态类事件", got, []string{playingOf("A"), playingOf("A2")})
	})
}

// 第 19 条：本地文件，mix_song_id 为零（表驱动，"0" 即 #291 设计 4.3 实测本地文件的取值；空串、"00" 同属为零）：本地 L（origin_hash
// 为空）playing 174.0 ×2、174.1（时长 174.219）→ 本地 N（同样的 mix_song_id）的停止归零读数 ×3。为零的 mix_song_id 不比，N 不算
// 本首：没有 waiting_song 与清空；宣告 N，不发状态。
func TestDragEndLocalZeroMix(t *testing.T) {
	for _, mix := range []string{"0", "", "00"} {
		t.Run(fmt.Sprintf("mix_song_id=%q", mix), func(t *testing.T) {
			sum := clearSummary(runClear(t, clearOpts{pollMs: 100}, seq(
				repeat(2, mixed("L", mix, "playing", 174.0, 174.219)), once(mixed("L", mix, "playing", 174.1, 174.219)),
				repeat(3, mixed("N", mix, "stopped", 0, 174.219)),
			)...))
			checkSeq(t, "宣告、状态与清空", pick(sum, player.EventAllLyrics, player.EventPlaybackPause, player.EventPlaybackResume), []string{
				playingOf("L"), fmt.Sprintf("all_lyrics:%s@%.2f", sessionTitle("L"), float32(174.0)),
				fmt.Sprintf("all_lyrics:%s@%.2f", sessionTitle("N"), float32(0)),
			})
		})
	}
}

// 第 20 条：暂停中拖回中途之后读到停止归零读数：A（时长 283.585）playing 280.0 ×2 → pasued 280.1 ×2 → pasued 283.580 ×2 → pasued
// 150.0 ×2 → 停止归零读数 ×2 → pasued 150.0 ×2 → playing 150.1。锚点随暂停读数回到 150.0，停止归零读数不在结尾、也不移动锚点：
// 没有 waiting_song 与清空，停止归零读数之后没有 playback_pause。
func TestDragEndPausedSeekBackThenStopZero(t *testing.T) {
	got, _ := runStopped(t, 100, false, seq(
		repeat(2, read("A", "playing", 280.0, 283.585)), repeat(2, read("A", "pasued", 280.1, 283.585)),
		repeat(2, read("A", "pasued", 283.580, 283.585)), repeat(2, read("A", "pasued", 150.0, 283.585)),
		repeat(2, stopZero("A", 283.585)), repeat(2, read("A", "pasued", 150.0, 283.585)), once(read("A", "playing", 150.1, 283.585)),
	)...)
	checkSeq(t, "状态类事件", got, []string{
		playingOf("A"), posOf(pauseEvt, 280.1), pausedOf("A"), posOf(pauseEvt, 283.580), posOf(pauseEvt, 150.0),
		posOf(resumeEvt, 150.1), playingOf("A"),
	})
}

// 第 21 条：暂停在结尾、不点播放：A playing 1.211 ×2 → pasued 1.312 ×2 → pasued 283.580 ×50（5 s）。只补发一条结尾位置的
// playback_pause，状态保持 paused，此后没有状态、暂停恢复与清空。
func TestDragEndPausedAtEndNoPlay(t *testing.T) {
	got, _ := runStopped(t, 100, false, seq(
		repeat(2, read("A", "playing", 1.211, 283.585)), repeat(2, read("A", "pasued", 1.312, 283.585)),
		repeat(50, read("A", "pasued", 283.580, 283.585)),
	)...)
	checkSeq(t, "状态类事件", got, []string{playingOf("A"), posOf(pauseEvt, 1.312), pausedOf("A"), posOf(pauseEvt, 283.580)})
}

// 第 22 条：暂停在结尾重新双击同一首。
//   - 甲 读到起播的 playing 0：A playing 280.0 ×2 → pasued 280.1 → pasued 283.580 ×2 → playing 0 → 停止归零读数 ×2 → pasued 0 ×2 →
//     playing 0.282 ×2。锚点落 0，停止归零读数不在结尾：没有 waiting_song 与清空，其余照现行。
//   - 乙 没读到起播的 playing 0（改订前 stopzero_test.go 第 23 条的输入）：A（时长 277.968）pasued 277.8 ×3 → 停止归零读数 ×2 →
//     pasued 0 → playing 0。与「点播放、当场放完」在这一拍逐字段相同，清屏一次、随即按会话第一首宣告（设计第 10 节第 2 条）。
func TestDragEndRestartAtEndWhilePaused(t *testing.T) {
	t.Run("甲 读到起播的 playing 0", func(t *testing.T) {
		got, _ := runStopped(t, 100, false, seq(
			repeat(2, read("A", "playing", 280.0, 283.585)), once(read("A", "pasued", 280.1, 283.585)),
			repeat(2, read("A", "pasued", 283.580, 283.585)), once(read("A", "playing", 0, 283.585)),
			repeat(2, stopZero("A", 283.585)), repeat(2, read("A", "pasued", 0, 283.585)), repeat(2, read("A", "playing", 0.282, 283.585)),
		)...)
		checkSeq(t, "状态类事件", got, []string{
			playingOf("A"), posOf(pauseEvt, 280.1), pausedOf("A"), posOf(pauseEvt, 283.580), posOf(resumeEvt, 0), playingOf("A"),
			posOf(pauseEvt, 0), pausedOf("A"), posOf(resumeEvt, 0.282), playingOf("A"),
		})
	})
	t.Run("乙 没读到起播的 playing 0", func(t *testing.T) {
		sum := clearSummary(runClear(t, clearOpts{pollMs: 100}, seq(
			repeat(3, read("A", "pasued", 277.8, 277.968)), repeat(2, stopZero("A", 277.968)),
			[]*cdp.PlayInfo{read("A", "pasued", 0, 277.968), read("A", "playing", 0, 277.968)},
		)...))
		checkSeq(t, "状态与清空", statusAndClear(sum), []string{
			pausedOf("A"), waitingSong, player.EventClearSongData, pausedOf("A"), player.EventPlaybackResume, playingOf("A"),
		})
	})
}

// 第 23 条：暂停读数进度不合法：A（时长 283.585）playing 270.0 ×2、270.1 → pasued 999 ×20 → 停止归零读数 ×3。冻结位置照现行取
// 推算位置（270.2），进度不合法的暂停读数不落锚：没有 waiting_song 与清空。
func TestDragEndPausedInvalidProgress(t *testing.T) {
	got, _ := runStopped(t, 100, false, seq(
		repeat(2, read("A", "playing", 270.0, 283.585)), once(read("A", "playing", 270.1, 283.585)),
		repeat(20, read("A", "pasued", 999, 283.585)), repeat(3, stopZero("A", 283.585)),
	)...)
	checkSeq(t, "状态类事件", got, []string{playingOf("A"), posOf(pauseEvt, 270.2), pausedOf("A")})
}

// 第 23 条补：暂停读数的进度为 NaN 或无穷大（strconv.ParseFloat 接受 "NaN"、"Inf"）：A（时长 283.585）playing 100.0 ×2 → pasued
// 100.1 ×2 → pasued 283.580 ×2 → pasued 非有限值 ×3 → 停止归零读数 ×3。非有限值不合法、不落锚，锚点留在结尾：照常补发两条
// playback_pause，随后 waiting_song 与清空。isProgressValid 放行非有限值时锚点变为 NaN，推算位置的比较都不成立，不清空。
func TestDragEndPausedNonFiniteProgress(t *testing.T) {
	for _, raw := range []string{"NaN", "Inf", "+Inf", "-Inf"} {
		t.Run(raw, func(t *testing.T) {
			bad := read("A", "pasued", 0, 283.585)
			bad.Progress = raw
			got, _ := runStopped(t, 100, false, seq(
				repeat(2, read("A", "playing", 100.0, 283.585)), repeat(2, read("A", "pasued", 100.1, 283.585)),
				repeat(2, read("A", "pasued", 283.580, 283.585)), repeat(3, bad), repeat(3, stopZero("A", 283.585)),
			)...)
			checkSeq(t, "状态类事件", got, []string{
				playingOf("A"), posOf(pauseEvt, 100.1), pausedOf("A"), posOf(pauseEvt, 283.580), waitingSong, player.EventClearSongData,
			})
		})
	}
}

// 第 24 条：换歌过渡读数带上一首的进度、恰在新歌结尾 3 s 以内，紧接新歌的停止归零读数：A（时长 283.0）playing 280.0 ×2、280.1 →
// B（时长 281.5）stopped 280.2 ×2 → B 的停止归零读数 → B playing 0 → 0.1。#195 认出上一首的进度、锚点取 0，B 的停止归零读数
// 不在结尾：没有 waiting_song 与清空；宣告 B，随后 playback_resume 与 playing。「在播」一条删去之后，这一情形只由 #195 挡住。
func TestDragEndPrevProgressInSwitch(t *testing.T) {
	sum := clearSummary(runClear(t, clearOpts{pollMs: 100}, seq(
		repeat(2, read("A", "playing", 280.0, 283.0)), once(read("A", "playing", 280.1, 283.0)),
		repeat(2, read("B", "stopped", 280.2, 281.5)), once(stopZero("B", 281.5)),
		[]*cdp.PlayInfo{read("B", "playing", 0, 281.5), read("B", "playing", 0.1, 281.5)},
	)...))
	checkSeq(t, "状态与清空", statusAndClear(sum), []string{playingOf("A"), player.EventPlaybackResume, playingOf("B")})
}

// 第 25 条：时长为 0 的暂停形状：A 时长 0，playing 10.0 ×2 → pasued 10.1 ×2 → pasued 283.580 ×2 → 停止归零读数 ×2。暂停中跳转
// 照常补发，播完因时长未知认不出（3.2 第 1 条）：没有 waiting_song 与清空。
func TestDragEndPausedZeroDuration(t *testing.T) {
	got, _ := runStopped(t, 100, false, seq(
		repeat(2, read("A", "playing", 10.0, 0)), repeat(2, read("A", "pasued", 10.1, 0)),
		repeat(2, read("A", "pasued", 283.580, 0)), repeat(2, stopZero("A", 0)),
	)...)
	checkSeq(t, "状态类事件", got, []string{playingOf("A"), posOf(pauseEvt, 10.1), pausedOf("A"), posOf(pauseEvt, 283.580)})
}
