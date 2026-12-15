package kugou

// 本文件只测会话中途本首的停止归零读数（#287，设计 doc/design/kugou-new-stop-287-design.md 2.1～2.3、2.5）：20.1.61 起
// 酷狗播完停下后不回 {"status":"0"}，而是持续回上一首的读数，status 为 "1"、play_status 为 "stopped"、progress 为 "0"
// （在线歌曲的 hash 回落为 origin_hash）。推算位置在结尾的当拍报 waiting_song 并清空，其后保持无歌；不在结尾的（起播
// 瞬态、暂停在中途、时长为 0、离结尾 3 s 以上、短音频离开头不超过 3 s）照 #207。换歌一轮里的见 stopzeroswitch_test.go；hash
// 换为同一 mix_song_id 的另一份与暂停中跳转（#296）见 dragend_test.go。
// 用例注释里的「第 N 条」即设计第 5 节的编号；第 26、27 条由现有用例守（TestMidSessionNoSongTransitionNotCleared，
// #258 第 10、11、14 条与 TestNoSongMidSessionStaysSilent），不另写。
//
// 夹具同 midsessionnosong_test.go 的 runClear：scriptedSource 按脚本返回读数，会话在 testing/synctest 的泡里跑，轮询
// 间隔为 pollMs 时泡内每拍推进这么久。读数取设计 1.2 的真实数值（录制与时刻写在用例注释里），轮询间隔取 100 ms，与
// 探针的读数间隔一致，另注明的除外。序列按会话读取的次数写：换歌那一轮读两次（取词后重读，没有读取者时与换歌拍同一
// 时刻），故录制里换歌拍的读数写两遍；录制里的过渡读数若恰为重读读到，照录制的先后写一遍。
//
// 变异自证（本文件与 stopzeroswitch_test.go 一并记。经 go test -overlay 换入改过的 kugou.go，工作区不动；跑的是本包全部
// 用例，所列即全部变红的用例，实测。数字为设计第 5 节的编号，括号里是子例数；「补」是设计之外补的
// TestStopZeroSeekToEndDuringFetch/重读才读到）：
//   - 删去 2.2（播完不改按明确无歌）：1（4）～16、22，31 的拖到结尾两例与开始播放，补。16 以第 1 条为前提，设计未列；
//   - 本首只认同一 hash、不认 origin_hash：2、8、9、13 的回落子例、25 的回落子例；
//   - 2.2 放到换歌检测之后（会话中途只认同一 hash，回落读数先进换歌检测）：2、8、9、13 的回落子例。8、9 以第 2 条为
//     前提，设计未列；
//   - 去掉「在结尾」的四个条件（只看形状）：10、16、17、18、21、23、24、28（3）、29（2）、30（2）、31 的暂停子例；现有的
//     TestMidSessionSameHashStoppedNotCleared、TestSameHashStoppedOnReread、TestSameHashStoppedRuleSkipsSwitchTick 两子例、
//     TestFirstSongNotPlayingReportsPaused/原始播放态=stopped、TestReconnectedSessionStartsOver、
//     TestMidSessionNoSongSameSongTransient、TestMidSessionTransientStaysSilent 两子例、
//     TestNoSongAtConnectReportsWaitingSongOnce/随后加载的歌未播放、TestNoSongMidSessionStaysSilent/第一首未播放后无歌、
//     TestSessionNilStarterUnchanged 两子例。设计未列的 10、RuleSkipsSwitchTick/会话中途与 SameSongTransient 起的五个现有
//     用例，换歌那一轮的重读都读到刚宣告这一首的停止归零读数，只看形状即在重读判为播完；
//   - 去掉推算位置的两条（保留在播与时长）：16、17、21、28（3）、29 的拖回子例、30 的播放子例；现有的
//     TestMidSessionSameHashStoppedNotCleared、TestSameHashStoppedOnReread；
//   - 只去掉离结尾一条：21、29 的拖回子例、30 的播放子例（起播瞬态各例由离开头一条挡住，不红）；
//   - 只去掉离开头一条：28（3）；
//   - 去掉在播条件：23 与 29、30、31 的暂停子例；
//   - 去掉时长大于 0：24；
//   - 门槛改为 0（推算位置须到时长）：1 的伴奏子例（推算 277.866）、2（338.125）、5（277.0）、11（3）、14（2）、15（198）、
//     22、补；以第 1 条伴奏子例或第 2 条为前提的 3、4（2）、6、7、8、9、10、16。设计未列 5、15。推算位置越过时长、按时长
//     封顶的 1 的其余子例、12、13 两子例与 31 不红；
//   - progress 按解析值等于 0 判：25 的空串、缺失、0.0 三例；
//   - 不看 status：25 的 status 三例；
//   - 不看 progress（同一首的 stopped 一律算，设计之外补）：19、25 的 progress 四例，另有 samehashstopped_test.go 的
//     TestSameHashStoppedEndOrInvalidProgress 两子例；
//   - 去掉 2.3（清空后不保持）：1（4）、2、3、4（2）、5、7、8、11（3）、12（2）、13（2）、14（2）、22、31 的拖到结尾两例与
//     开始播放、补。设计未列的 5、11、14、22 与补，清空之后都还有停止归零读数；
//   - 保持不限于停止归零读数（同一首的任何读数都保持）：6、7、8、15、16、12 的重新播放子例。设计未列 7、15：再次播放的
//     首个可判定读数与上一首同一 hash；
//   - {"status":"0"} 不解除保持：10；
//   - 无法判定的读数解除保持：3；
//   - {"status":"0"} 的清空也设保持：TestMidSessionNoSongSameSongTransient（#258 第 5 节第 4 条）；
//   - 在线取词等待期间不判播完（同一 hash 的停止归零读数照旧记为最新样本）：12（2）、13 的同一 hash 子例；
//   - 等待期时钟不随等待期的读数更新（去掉 clock.update）：13（2）、补、29（2）、31（4）。设计未列 29、31 的暂停子例：
//     这一写法连播放态也不更新；
//   - 等待期时钟只更新位置、不记播放态：29、30 的暂停子例；
//   - 遇进度不合法的读数整条不更新：30 的暂停子例；
//   - 遇进度不合法的读数，位置取读数的进度（按时长封顶）：30 的播放子例；
//   - 等待期出口交回本首的停止归零读数时不以等待期时钟落锚：13（2）；
//   - 取词后的重读交回时不以等待期时钟落锚（设计之外补）：补；
//   - 去掉取词后重读的交回（2.4 第 2 条）：11（3）、补；
//   - 重读读不到时不以等待期时钟作为本轮读数：31（4）；
//   - 重读读不到时只以等待期时钟落锚、不交出读数：31（4）；只在两者播放态一致时才落锚：31（4）。设计预期只红暂停与开始
//     播放两例：本轮的读数仍是换歌拍的，跳转检测拿换歌拍的进度与新落的锚比，判一次回跳、锚点回到换歌拍的进度，拖到结尾
//     两例也认不出播完（即设计 2.4 第 3 条「读数时刻与锚点时刻同为此刻」那一层理由）。落锚之外把本轮的进度与读数时刻也
//     换成推算位置与此刻、只不交出播放态：31 的暂停与开始播放两例，与设计预期相同；
//   - 重读读不到时进度与读数时刻取等待期最近读数本身的：31 的第二例；
//   - 重读读到本首的播放或暂停而进度不合法时，进度不改取等待期时钟的推算位置：32 的播放子例。第 32 条在其余各条实测之后
//     补，其余各条未对它复测；
//   - 清空时不置 noSongClear：1～16、22，31 的拖到结尾两例与开始播放，补，另有 midsessionnosong_test.go 的第 1～9 条；
//   - 清空时不取消封面：5，另有 TestMidSessionNoSongCoverCancelled 两子例；这一次另有 3、14 的 4 s 子例（清空与封面协程
//     首次发出不带封面的歌曲信息同在 0.2 s，先后不定）；
//   - 去掉回跳检测：19、20、21、24，另有 TestSameHashStoppedEndOrInvalidProgress 两子例、TestTransientFilterEndsOnConfirmation；
//   - 不在结尾的 Detail 日志每次都打（不记每首一次）：21。
// 以上为 #287 实施时所测。#296（设计 doc/design/kugou-drag-end-296-design.md 6.4）删去「在结尾」的「在播」一条，改订了第 23 条与
// stopzeroswitch_test.go 第 29～32 条的输入，第 25 条加了 mix_song_id 各行：「去掉在播条件」一条随之不再是变异，其余各条在改订
// 之后未逐条复测；#296 的变异记在 dragend_test.go 的文件头。

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"Metabox-Nexus-PlayerCap/i18n"
	"Metabox-Nexus-PlayerCap/player"
	"Metabox-Nexus-PlayerCap/player/kugou/cdp"
	klyric "Metabox-Nexus-PlayerCap/player/kugou/lyric"
)

// stopZero 是 hash 这一首的停止归零读数：status "1"、play_status "stopped"、progress "0"，时长 durSec 秒。
func stopZero(hash string, durSec float64) *cdp.PlayInfo { return read(hash, "stopped", 0, durSec) }

// 在线歌曲（rec 18:20:06.354）：播放时 hash 为 onlineHash、origin_hash 为 onlineOrigin，播完后读数的 hash 回落为
// onlineOrigin，文件名与时长不变。
const (
	onlineHash   = "30cca93c"
	onlineOrigin = "c4904d4e"
	onlineDur    = 338.181
)

// online 是在线歌曲播放时的读数。
func online(status string, sec float64) *cdp.PlayInfo {
	r := read(onlineHash, status, sec, onlineDur)
	r.OriginHash = onlineOrigin
	return r
}

// fallback 是在线歌曲播完之后的读数：hash 回落为 onlineOrigin（其 origin_hash 即自身，同 rec2），文件名不变。
func fallback() *cdp.PlayInfo {
	r := stopZero(onlineOrigin, onlineDur)
	r.OriginHash, r.Filename = onlineOrigin, sessionTitle(onlineHash)
	return r
}

// repeat 是 r 连续 n 拍。
func repeat(n int, r *cdp.PlayInfo) []*cdp.PlayInfo {
	out := make([]*cdp.PlayInfo, n)
	for i := range out {
		out[i] = r
	}
	return out
}

// seq 把若干段读数接成一个脚本。
func seq(parts ...[]*cdp.PlayInfo) []*cdp.PlayInfo { return slices.Concat(parts...) }

// finishAccomp 是第 1 条伴奏子例（rec 18:18:05.496，时长 277.968）播完的那一段：在播 277.666、277.766，随后第一个停止
// 归零读数，推算位置 277.866。
func finishAccomp() []*cdp.PlayInfo {
	return []*cdp.PlayInfo{
		read("A", "playing", 277.666, 277.968), read("A", "playing", 277.666, 277.968),
		read("A", "playing", 277.766, 277.968),
		stopZero("A", 277.968),
	}
}

// finishOnline 是第 2 条（rec 18:20:06.354）播完的那一段：在线歌曲在播 337.925、338.025，随后第一个回落读数。
func finishOnline() []*cdp.PlayInfo {
	return []*cdp.PlayInfo{online("playing", 337.925), online("playing", 337.925), online("playing", 338.025), fallback()}
}

var clearedTail = []string{waitingSong, player.EventClearSongData}

// checkFinished 断言状态与清空恰为 head 加上 waiting_song、clear_song_data，清空之后没有任何事件。
func checkFinished(t *testing.T, sum []string, head ...string) {
	t.Helper()
	checkSeq(t, "状态与清空", statusAndClear(sum), append(head, clearedTail...))
	checkSeq(t, "清空之后的事件", afterClear(sum), nil)
}

// 第 1 条：播完，同一 hash（表驱动，各取 1.2 的一次）。当拍 waiting_song、恰好一条 clear_song_data，清空之后再走 5 拍
// 停止归零读数，没有任何事件（playback_resume、lyric_update、位置采样、song_info_update 都没有）。
func TestStopZeroFinishedSameHash(t *testing.T) {
	for _, c := range []struct {
		name          string
		dur, a, b     float64
		announceDurMs float64 // 换歌拍读数的时长；0 即同 dur
	}{
		{"伴奏 rec 18:18:05.496", 277.968, 277.666, 277.766, 0},
		{"本地 rec 18:23:30.231", 174.219, 174.099, 174.199, 0},
		{"顺序播放放完 rec 18:29:04.446", 219.004, 218.846, 218.946, 0},
		{"伴奏、宣告读数的时长为 277.000（rec 18:17:46.291 的起播读数）", 277.968, 277.666, 277.766, 277.000},
	} {
		t.Run(c.name, func(t *testing.T) {
			announceDur := c.dur
			if c.announceDurMs > 0 {
				announceDur = c.announceDurMs
			}
			sum := clearSummary(runClear(t, clearOpts{pollMs: 100}, seq(
				[]*cdp.PlayInfo{read("A", "playing", c.a, announceDur), read("A", "playing", c.a, announceDur)},
				[]*cdp.PlayInfo{read("A", "playing", c.b, c.dur)},
				repeat(6, stopZero("A", c.dur)),
			)...))
			checkFinished(t, sum, playingOf("A"))
		})
	}
}

// 第 2 条：在线歌曲播完，hash 回落为 origin_hash（rec 18:20:06.354）：当拍清空，回落读数不当作换歌，不出现第二次
// all_lyrics（回落读数的文件名与播放时相同，宣告的话标题也相同）。
func TestStopZeroFinishedOriginFallback(t *testing.T) {
	sum := clearSummary(runClear(t, clearOpts{pollMs: 100}, seq(finishOnline(), repeat(5, fallback()))...))
	checkFinished(t, sum, playingOf(onlineHash))
	checkSeq(t, "宣告、状态与清空", pick(sum, player.EventAllLyrics), []string{
		playingOf(onlineHash), fmt.Sprintf("all_lyrics:%s@%.2f", sessionTitle(onlineHash), float32(337.925)), waitingSong, player.EventClearSongData,
	})
}

// 第 3 条：播完之后停止归零读数持续 20 拍，其间夹 nil、{} 各两拍：状态与清空各一次，其间不宣告。
func TestStopZeroHeldAfterFinish(t *testing.T) {
	sz := stopZero("A", 277.968)
	tail := seq(repeat(3, sz), []*cdp.PlayInfo{nil}, repeat(3, sz), []*cdp.PlayInfo{{}}, repeat(4, sz),
		[]*cdp.PlayInfo{nil}, repeat(4, sz), []*cdp.PlayInfo{{}}, repeat(6, sz))
	sum := clearSummary(runClear(t, clearOpts{pollMs: 100}, seq(finishAccomp(), tail)...))
	checkFinished(t, sum, playingOf("A"))
}

// 第 4 条：清空那一拍事件通道满（余 1 槽、全满，同 #258 第 5 节第 6 条的写法）：下一拍仍是停止归零读数，补发清空，
// 状态不重复。轮询间隔为 0（泡内时间不走），停止归零读数的推算位置即 277.766，同样在结尾。
func TestStopZeroClearRetriesWhenQueueFull(t *testing.T) {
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
				reads: seq(finishAccomp(), repeat(3, stopZero("A", 277.968))),
				before: func(step int) {
					collected = append(collected, drainAllNoFiller(p)...)
					if step == 3 { // 第一个停止归零读数之前塞满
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

// 第 5 条：播完时上一首的封面仍在下载（同 #258 第 5 节第 7 条「下载中」：下载桩 1.5 s 才返回），清空在 1 s：清空之后
// 不发出上一首的 song_info_update。轮询间隔 1000 ms，停止归零读数的推算位置 277.0。
func TestStopZeroCoverCancelled(t *testing.T) {
	a := read("A", "playing", 276.0, 277.968)
	a.Cover = "https://imge.kugou.com/stdmusic/120/a.jpg"
	sum := clearSummary(runClear(t, clearOpts{pollMs: 1000, cover: func(string) string {
		time.Sleep(1500 * time.Millisecond)
		return "data:image/jpeg;base64,AAAA"
	}}, seq([]*cdp.PlayInfo{a, a}, repeat(3, stopZero("A", 277.968)))...))
	checkFinished(t, sum, playingOf("A"))
}

// 第 6 条：播完之后再次双击同一首，没有 stopped（rec 18:17:46.291）：playing 0（时长 277.000）→ pasued 0 ×2（其一为
// 换歌那一轮的重读）→ playing 0 → playing 0.123。清空之后按新歌宣告一次（playing），随后暂停、恢复照常；waiting_song
// 与清空各只有一次。
func TestStopZeroReplaySameSong(t *testing.T) {
	sum := clearSummary(runClear(t, clearOpts{pollMs: 100}, seq(finishAccomp(), []*cdp.PlayInfo{
		read("A", "playing", 0, 277.000), read("A", "pasued", 0, 277.000), read("A", "pasued", 0, 277.000),
		read("A", "playing", 0, 277.968), read("A", "playing", 0.123, 277.968),
	})...))
	checkSeq(t, "状态与清空", statusAndClear(sum), []string{
		playingOf("A"), waitingSong, player.EventClearSongData,
		playingOf("A"), player.EventPlaybackPause, pausedOf("A"), player.EventPlaybackResume, playingOf("A"),
	})
}

// 第 7 条：播完之后再次播放，PlayerCap 没读到起播的 playing：停止归零读数 ×2 期间不宣告；读到 pasued 按会话第一首宣告
// 并报 paused，随后 playback_resume 与 playing。
func TestStopZeroReplayMissedPlaying(t *testing.T) {
	sum := clearSummary(runClear(t, clearOpts{pollMs: 100}, seq(finishAccomp(), repeat(2, stopZero("A", 277.968)), []*cdp.PlayInfo{
		read("A", "pasued", 0, 277.968), read("A", "playing", 0.1, 277.968), read("A", "playing", 0.2, 277.968),
	})...))
	checkSeq(t, "状态与清空", statusAndClear(sum), []string{
		playingOf("A"), waitingSong, player.EventClearSongData,
		pausedOf("A"), player.EventPlaybackResume, playingOf("A"),
	})
}

// 第 8 条：在线歌曲播完之后，起播读数为播放时的 hash（rec 18:40:20.085）：30cca93c 的停止归零读数属保持、不宣告；
// 读到 playing 宣告并报 playing。
func TestStopZeroReplayOnlineHash(t *testing.T) {
	sum := clearSummary(runClear(t, clearOpts{pollMs: 100}, seq(finishOnline(), []*cdp.PlayInfo{
		fallback(), fallback(), online("stopped", 0), online("playing", 0), online("playing", 0.1), online("playing", 0.2),
	})...))
	checkSeq(t, "状态与清空", statusAndClear(sum), []string{
		playingOf(onlineHash), waitingSong, player.EventClearSongData, playingOf(onlineHash),
	})
}

// 第 9 条：播完之后放另一首，起播 1 个新 hash 的停止归零读数（rec 18:22:22.962）：宣告 2a4c96f4 并报 paused，随后
// playback_resume 与 playing（同 #258 第 5 节第 4 条）。
func TestStopZeroReplayOtherSong(t *testing.T) {
	sum := clearSummary(runClear(t, clearOpts{pollMs: 100}, seq(finishOnline(), []*cdp.PlayInfo{
		stopZero("2a4c96f4", 174.219), read("2a4c96f4", "playing", 0, 174.219), read("2a4c96f4", "playing", 0.1, 174.219),
	})...))
	checkSeq(t, "状态与清空", statusAndClear(sum), []string{
		playingOf(onlineHash), waitingSong, player.EventClearSongData,
		pausedOf("2a4c96f4"), player.EventPlaybackResume, playingOf("2a4c96f4"),
	})
}

// 第 10 条：播完之后读到 {"status":"0"} 解除保持：其后同一首的停止归零读数按会话第一首宣告并报 paused（同 #258 第 5 节
// 第 4 条）。
func TestStopZeroNoSongReleasesHold(t *testing.T) {
	sum := clearSummary(runClear(t, clearOpts{pollMs: 100}, seq(finishAccomp(), []*cdp.PlayInfo{noSong()}, repeat(3, stopZero("A", 277.968)))...))
	checkSeq(t, "状态与清空", statusAndClear(sum), []string{playingOf("A"), waitingSong, player.EventClearSongData, pausedOf("A")})
}

// 第 14 条：短音频播完（构造，时长在 3～6 s 之间）：当拍 waiting_song 与清空。4 s 子例与第 28 条的 4 s 子例一起钉住
// 「离开头超过 3 s」的两侧。
func TestStopZeroShortAudioFinished(t *testing.T) {
	for _, c := range []struct {
		name      string
		dur, a, b float64
	}{
		{"时长 5 s，推算位置 4.9", 5, 4.7, 4.8},
		{"时长 4 s，推算位置 3.2", 4, 3.0, 3.1},
	} {
		t.Run(c.name, func(t *testing.T) {
			sum := clearSummary(runClear(t, clearOpts{pollMs: 100}, seq(
				repeat(2, read("A", "playing", c.a, c.dur)), []*cdp.PlayInfo{read("A", "playing", c.b, c.dur)},
				repeat(3, stopZero("A", c.dur)),
			)...))
			checkFinished(t, sum, playingOf("A"))
		})
	}
}

// 第 15 条：单曲循环若给出本首、在结尾的停止归零读数（未见的形状，钉住设计第 8 节第 2 条的后果）：清空一次，随后按新歌
// 宣告并报 playing。输入即 #207 的 TestSameHashStoppedLoopToStart 原来的（轮询 1000 ms，推算位置 198 s）：1.3 表明 20.1.22
// 上该读数的进度不是 0，那一例的期望是 #207 实施时的推测，移到这里改为按播完清空。
func TestStopZeroLoopShapeClears(t *testing.T) {
	sum := clearSummary(runClear(t, clearOpts{pollMs: 1000},
		read("A", "playing", 196, 200), read("A", "playing", 196, 200),
		read("A", "playing", 197, 200),
		stopZero("A", 200),
		read("A", "playing", 1, 200),
		read("A", "playing", 2, 200),
	))
	checkSeq(t, "状态与清空", statusAndClear(sum), []string{playingOf("A"), waitingSong, player.EventClearSongData, playingOf("A")})
}

// 第 16 条（反例）：起播瞬态，播完之后（rec 18:18:44.492）：playing 0 → 停止归零读数（换歌那一轮的重读读到）→ 停止归零
// 读数 ×2 → pasued 0 ×4 → playing 0.282 ×2。推算位置在 0.0～0.2 s：宣告一次（playing），之后只有暂停与恢复，没有第二次
// waiting_song 与清空。
func TestStopZeroStartTransientAfterFinish(t *testing.T) {
	sum := clearSummary(runClear(t, clearOpts{pollMs: 100}, seq(finishAccomp(),
		[]*cdp.PlayInfo{read("A", "playing", 0, 277.968)}, repeat(3, stopZero("A", 277.968)),
		repeat(4, read("A", "pasued", 0, 277.968)), repeat(2, read("A", "playing", 0.282, 277.968)),
	)...))
	checkSeq(t, "状态与清空", statusAndClear(sum), []string{
		playingOf("A"), waitingSong, player.EventClearSongData,
		playingOf("A"), player.EventPlaybackPause, pausedOf("A"), player.EventPlaybackResume, playingOf("A"),
	})
}

// 第 17 条（反例）：起播瞬态，{"status":"0"} 之后（20.1.22，run-banzou 17:35:54.286）：playing 0（时长 277.000）→ 停止
// 归零读数 ×2 → playing 0 → playing 0.2。连上时的 waiting_song 与清空之外，宣告之后没有 waiting_song 与清空。
func TestStopZeroStartTransientAfterNoSong(t *testing.T) {
	sum := clearSummary(runClear(t, clearOpts{pollMs: 100},
		noSong(),
		read("A", "playing", 0, 277.000), stopZero("A", 277.968), stopZero("A", 277.968),
		read("A", "playing", 0, 277.968), read("A", "playing", 0.2, 277.968),
	))
	checkSeq(t, "状态与清空", statusAndClear(sum), []string{waitingSong, player.EventClearSongData, playingOf("A")})
}

// 第 18 条（反例）：启动恢复，持续（rec2，1777 个读数、178.5 s）：会话第一首 c4904d4e（origin_hash 相同）的停止归零读数
// 30 拍，轮询 1000 ms：paused 一次，没有 waiting_song 与清空。
func TestStopZeroStartupRestore(t *testing.T) {
	r := stopZero(onlineOrigin, onlineDur)
	r.OriginHash = onlineOrigin
	sum := clearSummary(runClear(t, clearOpts{pollMs: 1000}, repeat(30, r)...))
	checkSeq(t, "状态与清空", statusAndClear(sum), []string{pausedOf(onlineOrigin)})
}

// 第 19 条（反例）：单曲循环，在线歌曲（rec 18:33:29.872）：playing 337.982、338.082 → stopped 338.141 → playing 0 →
// playing 0.2。进度不为 0，不是停止归零读数：恰好一条 playback_resume（位置 0），没有 waiting_song，状态不变。
func TestStopZeroLoopOnline(t *testing.T) {
	got, _ := runStopped(t, 100, false,
		online("playing", 337.982), online("playing", 337.982), online("playing", 338.082),
		online("stopped", 338.141), online("playing", 0), online("playing", 0.2),
	)
	checkSeq(t, "状态类事件", got, []string{playingOf(onlineHash), posOf(player.EventPlaybackResume, 0)})
}

// 第 20 条（反例）：单曲循环，本地歌曲（rec 18:31:20.066）：playing 174.0、174.1 → playing 0 → playing 0.256。期望同第 19 条。
func TestStopZeroLoopLocal(t *testing.T) {
	got, _ := runStopped(t, 100, false,
		read("A", "playing", 174.0, 174.219), read("A", "playing", 174.0, 174.219), read("A", "playing", 174.1, 174.219),
		read("A", "playing", 0, 174.219), read("A", "playing", 0.256, 174.219),
	)
	checkSeq(t, "状态类事件", got, []string{playingOf("A"), posOf(player.EventPlaybackResume, 0)})
}

// stopZeroDetail 是不在结尾的停止归零读数的 Detail 日志（每首一次）。
const stopZeroDetail = "Read stopped at progress 0 away from the end; treated as a transition (estimated position %.2fs, duration %.2fs, playing: %s)"

// 第 21 条（反例）：离结尾 3 s 以上读到停止归零读数（构造，代表中途重新双击同一首（未录）；拖到结尾已录，见 #296 设计 1.2，hash
// 换为另一份的见 dragend_test.go 的第 12 条）：playing 100.0、
// 100.1（时长 278）→ 停止归零读数 ×3 → playing 0。没有 waiting_song 与清空；同 #207 现行，恰好一条位置 0 的
// playback_resume；Detail 日志恰好一条，记推算位置 100.2、时长 278 与在播。
func TestStopZeroFarFromEnd(t *testing.T) {
	got, logs := runStopped(t, 100, false, seq(
		repeat(2, read("A", "playing", 100.0, 278)), []*cdp.PlayInfo{read("A", "playing", 100.1, 278)},
		repeat(3, stopZero("A", 278)), []*cdp.PlayInfo{read("A", "playing", 0, 278)},
	)...)
	checkSeq(t, "状态类事件", got, []string{playingOf("A"), posOf(player.EventPlaybackResume, 0)})
	want := fmt.Sprintf(i18n.T(stopZeroDetail), float32(100.2), float32(278), i18n.T("yes"))
	prefix, _, _ := strings.Cut(i18n.T(stopZeroDetail), "%")
	if n := strings.Count(logs, prefix); n != 1 || !strings.Contains(logs, want) {
		t.Fatalf("这一类 Detail 日志 %d 条，应恰为 1 条「%s」；日志：\n%s", n, want, logs)
	}
}

// 第 22 条：离结尾不到 3 s 但超过实测余量：playing 275.4、275.5（时长 278）→ 停止归零读数，推算位置 275.6：当拍清空。
// 与第 21 条一起钉住「离结尾不超过 3 s」的两侧。
func TestStopZeroNearEndBeyondMargin(t *testing.T) {
	sum := clearSummary(runClear(t, clearOpts{pollMs: 100}, seq(
		repeat(2, read("A", "playing", 275.4, 278)), []*cdp.PlayInfo{read("A", "playing", 275.5, 278)},
		repeat(3, stopZero("A", 278)),
	)...))
	checkFinished(t, sum, playingOf("A"))
}

// 第 23 条（反例，#296 改订）：暂停在中途读到停止归零读数（构造）：pasued 100.0（时长 277.968）×3 → 停止归零读数 ×2 → pasued
// 100.0 ×2 → playing 100.1。暂停读数的位置离结尾 3 s 以上，不算播完：没有 waiting_song 与清空，停止归零读数之后没有
// playback_pause，状态照 #207 现行。原输入的暂停位置在结尾（277.8），#296 设计 3.2 起按播完清空，移作 dragend_test.go 的第 22 条乙。
func TestStopZeroWhilePaused(t *testing.T) {
	sum := clearSummary(runClear(t, clearOpts{pollMs: 100}, seq(
		repeat(3, read("A", "pasued", 100.0, 277.968)), repeat(2, stopZero("A", 277.968)),
		repeat(2, read("A", "pasued", 100.0, 277.968)), []*cdp.PlayInfo{read("A", "playing", 100.1, 277.968)},
	)...))
	checkSeq(t, "状态与清空", statusAndClear(sum), []string{pausedOf("A"), player.EventPlaybackResume, playingOf("A")})
}

// 第 24 条（反例）：时长为 0（#288 的形状）：playing 10.0、10.1，时长 0 → 停止归零读数 ×2。没有 waiting_song 与清空（整首时长
// 为 0 时认不出，#288 只按读到的有效时长升档）；照 #207 现行，回跳检测发一条 playback_resume。
func TestStopZeroZeroDuration(t *testing.T) {
	sum := clearSummary(runClear(t, clearOpts{pollMs: 100}, seq(
		repeat(2, read("A", "playing", 10.0, 0)), []*cdp.PlayInfo{read("A", "playing", 10.1, 0)},
		repeat(2, stopZero("A", 0)),
	)...))
	checkSeq(t, "状态与清空", statusAndClear(sum), []string{playingOf("A"), player.EventPlaybackResume})
}

// 第 25 条：形状判据（纯函数，本首为 A、origin_hash 为 A0、mix_song_id 为 M）。读数由回复原文按 GetPlayInfo 的写法解析，连带
// 守住各字段的 json 标签。「#296」各行即 #296 设计第 6 节第 26 条：hash 换为同一 mix_song_id 的另一份算本首，为零的 mix_song_id
// 与 origin_hash 不比。
func TestStopZeroShape(t *testing.T) {
	const tail = `,"duration":"277968","filename":"歌手 - 歌A"}`
	const sz = `,"play_status":"stopped","progress":"0"` + tail // 停止归零读数的其余字段
	a := songKey{"A", "A0", "M"}
	cases := []struct {
		name string
		raw  string
		key  songKey
		want bool
	}{
		{"本首：hash 为本首的", `{"status":"1","hash":"A","play_status":"stopped","progress":"0"` + tail, a, true},
		{"本首：hash 回落为本首的 origin_hash", `{"status":"1","hash":"A0","origin_hash":"A0","play_status":"stopped","progress":"0"` + tail, a, true},
		{"hash 为别的歌", `{"status":"1","hash":"B","play_status":"stopped","progress":"0"` + tail, a, false},
		{"本首的 origin_hash 为空而 hash 为 A0", `{"status":"1","hash":"A0","play_status":"stopped","progress":"0"` + tail, songKey{"A", "", "M"}, false},
		{"读数 hash 为空、本首 hash 也为空", `{"status":"1","hash":"","play_status":"stopped","progress":"0"` + tail, songKey{}, false},
		{"play_status 为 pasued", `{"status":"1","hash":"A","play_status":"pasued","progress":"0"` + tail, a, false},
		{"play_status 为 playing", `{"status":"1","hash":"A","play_status":"playing","progress":"0"` + tail, a, false},
		{"play_status 为空串", `{"status":"1","hash":"A","play_status":"","progress":"0"` + tail, a, false},
		{"progress 为空串", `{"status":"1","hash":"A","play_status":"stopped","progress":""` + tail, a, false},
		{"progress 缺失", `{"status":"1","hash":"A","play_status":"stopped"` + tail, a, false},
		{"progress 为 0.0", `{"status":"1","hash":"A","play_status":"stopped","progress":"0.0"` + tail, a, false},
		{"progress 为结尾值", `{"status":"1","hash":"A","play_status":"stopped","progress":"3381406575"` + tail, a, false},
		{"status 为 0", `{"status":"0","hash":"A","play_status":"stopped","progress":"0"` + tail, a, false},
		{"status 为空串", `{"status":"","hash":"A","play_status":"stopped","progress":"0"` + tail, a, false},
		{"status 为 2", `{"status":"2","hash":"A","play_status":"stopped","progress":"0"` + tail, a, false},
		{"没有回复（nil）", "", a, false},
		{"#296 本首：hash 换为同一 mix_song_id 的另一份、origin_hash 为 32 个 0", `{"status":"1","hash":"B","origin_hash":"` + zero32 + `","mix_song_id":"M"` + sz, a, true},
		{"#296 本首：hash 换为另一份、读数没有 origin_hash", `{"status":"1","hash":"B","mix_song_id":"M"` + sz, a, true},
		{"#296 另一份的读数形状不对（play_status 为 pasued）", `{"status":"1","hash":"B","mix_song_id":"M","play_status":"pasued","progress":"0"` + tail, a, false},
		{"#296 另一份的读数形状不对（progress 不为 0）", `{"status":"1","hash":"B","mix_song_id":"M","play_status":"stopped","progress":"2835420680"` + tail, a, false},
		{"#296 本首的 mix_song_id 为空串、读数同值", `{"status":"1","hash":"B","mix_song_id":""` + sz, songKey{"A", "A0", ""}, false},
		{"#296 本首的 mix_song_id 为 0、读数同值", `{"status":"1","hash":"B","mix_song_id":"0"` + sz, songKey{"A", "A0", "0"}, false},
		{"#296 本首的 mix_song_id 为 000、读数同值", `{"status":"1","hash":"B","mix_song_id":"000"` + sz, songKey{"A", "A0", "000"}, false},
		{"#296 mix_song_id 不同", `{"status":"1","hash":"B","mix_song_id":"N"` + sz, a, false},
		{"#296 mix_song_id 只差前导 0（逐字比较）", `{"status":"1","hash":"B","mix_song_id":"0M"` + sz, a, false},
		{"#296 读数的 mix_song_id 为 JSON 数字（记为空串）", `{"status":"1","hash":"B","mix_song_id":28477133` + sz, songKey{"A", "A0", "28477133"}, false},
		{"#296 本首的 origin_hash 为 32 个 0、读数 hash 也为 32 个 0", `{"status":"1","hash":"` + zero32 + `"` + sz, songKey{"A", zero32, ""}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := stopZeroOf(playInfoOf(c.raw), c.key); got != c.want {
				t.Fatalf("stopZeroOf(%s, %+v) = %v，期望 %v", c.raw, c.key, got, c.want)
			}
		})
	}
}

// 第 28 条（反例）：短音频，推算位置离开头不超过 3 s（构造，表驱动）：没有 waiting_song 与清空。2 s 起播瞬态之后照常
// 暂停、恢复；2 s 播完认不出（钉住设计第 8 节第 9 条）；4 s 推算位置 2.9 与第 14 条的 4 s 子例一起钉住门槛的两侧。
func TestStopZeroShortAudioNearStart(t *testing.T) {
	for _, c := range []struct {
		name  string
		reads []*cdp.PlayInfo
		want  []string
	}{
		{"2 s 音频起播瞬态", seq(
			repeat(2, read("A", "playing", 0, 2)), []*cdp.PlayInfo{stopZero("A", 2), read("A", "pasued", 0, 2)},
			repeat(2, read("A", "playing", 0.282, 2)),
		), []string{playingOf("A"), player.EventPlaybackPause, pausedOf("A"), player.EventPlaybackResume, playingOf("A")}},
		{"2 s 音频播完，推算位置 1.9", seq(
			repeat(2, read("A", "playing", 1.7, 2)), []*cdp.PlayInfo{read("A", "playing", 1.8, 2)}, repeat(3, stopZero("A", 2)),
		), []string{playingOf("A")}},
		{"4 s 音频，推算位置 2.9", seq(
			repeat(2, read("A", "playing", 2.7, 4)), []*cdp.PlayInfo{read("A", "playing", 2.8, 4)}, repeat(3, stopZero("A", 4)),
		), []string{playingOf("A")}},
	} {
		t.Run(c.name, func(t *testing.T) {
			sum := clearSummary(runClear(t, clearOpts{pollMs: 100}, c.reads...))
			checkSeq(t, "状态与清空", statusAndClear(sum), c.want)
		})
	}
}
