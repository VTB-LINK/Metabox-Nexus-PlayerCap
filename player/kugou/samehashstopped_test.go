package kugou

// 本文件只测会话中途同一首（同一 hash）读到 play_status 为 stopped 时的处理（#207，设计
// doc/design/converge-player-behavior-231-design.md 11.9，计划 converge-player-behavior-231-plan-p2.md 4.7）：按换歌过渡
// 对待，不发 status_update 与 playback_pause/playback_resume，不告警，不上报 unknown_play_status，不记进 lastStatus；
// 时钟与跳转检测照现行。用例注释里的「用例 N」即计划 4.7 的编号。
//
// 读数的形状出自 #258 的两轮真机录制（酷狗 20.1.22.27795，#207 第 2 条评论）：本地文件单曲循环回到开头时，PlayerCap
// 的轮询读到一次同一 hash 的 stopped（不足 100 ms），随后即 playing、进度从 0 走。
//
// 夹具同 midsessionnosong_test.go 的 runClear：scriptedSource 按脚本返回读数（换歌那一轮读两次，读完即返回错误、会话
// 随之结束），会话在 testing/synctest 的泡里跑，轮询间隔为 pollMs 时泡内每拍推进这么久；日志经标准库 log 的输出截取。
// 上报一例不在泡里跑，经 rum_test.go 的本地收集端。
//
// 变异自证（经 go test -overlay 换入改过的 kugou.go，工作区不动；跑的是本包全部用例，括号里即全部变红的用例，本文件的
// 用例名略去 TestSameHashStopped 前缀，实测）：
//   - 整条规则去掉（条件改回 info.PlayStatus != lastStatus）：LoopToStart、EndOrInvalidProgress 两子例、WhilePaused、
//     ThenPaused、HeldFollowsReading、OnReread、ReconfirmedSeekKept、NotReported，另有 TestMidSessionSameHashStoppedNotCleared；
//   - stopped 仍记进 lastStatus（只去掉告警与上报）：LoopToStart、HeldFollowsReading、OnReread（回到 playing 时多出一条
//     playback_resume 与 playing）、EndOrInvalidProgress 两子例（多出 playing）、ReconfirmedSeekKept，另有
//     TestMidSessionSameHashStoppedNotCleared；
//   - stopped 仍告警：LoopToStart、EndOrInvalidProgress 两子例、WhilePaused、ThenPaused、HeldFollowsReading、OnReread
//     （告警条数），另有 TestMidSessionSameHashStoppedNotCleared；
//   - stopped 仍上报 unknown_play_status：NotReported（多出 len_1_8）；
//   - stopped 按暂停处理（并入 paused 一支）：LoopToStart、EndOrInvalidProgress 两子例、WhilePaused、ThenPaused、
//     HeldFollowsReading、OnReread（多出 playback_pause 与 paused）、RereadThenReconfirmed、ReconfirmedSeekKept，另有
//     TestMidSessionSameHashStoppedNotCleared、prevprogress_test.go 的 TestTransientPrevProgressSkipsSeek 四子例与
//     TestTransientFilterEndsOnConfirmation；
//   - stopped 置 isPlaying 为假（按暂停记、不发事件）：LoopToStart、EndOrInvalidProgress 两子例（缺 playback_resume）、
//     HeldFollowsReading（缺第 5 s 的位置采样）、RereadThenReconfirmed、ReconfirmedSeekKept，另有
//     TestTransientPrevProgressSkipsSeek 后两子例与 TestTransientFilterEndsOnConfirmation；
//   - stopped 的读数不进进度更新与跳转检测：LoopToStart（恢复晚一拍、位置为 1）、HeldFollowsReading（第 5 s 的位置采样
//     为 105）、ReconfirmedSeekKept，另有 TestTransientPrevProgressSkipsSeek 后两子例与 TestTransientFilterEndsOnConfirmation；
//   - 换歌分支不把 stopped 记进 lastStatus（把本规则用到换歌拍）：RuleSkipsSwitchTick/会话中途（缺 playback_resume 与
//     B 的 playing），另有 TestMidSessionNoSongTransitionNotCleared、TestSessionNilStarterUnchanged 两子例、
//     TestMidSessionTransientStaysSilent/上一首在播、prevprogress_test.go 的 PrevProgressAnnouncesZero/上一首在播、
//     ChainKeepsConfirmedBase、BaseFollowsConfirmation 三子例、OnlyTransientReadsCompared 两子例；
//   - 会话第一首的 stopped 不按 paused 报：RuleSkipsSwitchTick/会话第一首（缺 paused），另有
//     TestFirstSongNotPlayingReportsPaused/原始播放态=stopped、TestMidSessionTransientStaysSilent/第一首未播放、第二首的
//     过渡态、TestNoSongAtConnectReportsWaitingSongOnce/随后加载的歌未播放、TestNoSongMidSessionStaysSilent/第一首未播放后无歌、
//     TestReconnectedSessionStartsOver、TestMidSessionNoSongSameSongTransient；
//   - 未知取值一律按 stopped 静默：TestOtherUnknownPlayStatusStillWarns 两子例（缺恢复与 playing、告警条数）、NotReported
//     （缺 len_9_32），另有 rum_test.go 的 TestKugouRUMSessionTracksUpdatesAndPrivacy；
//   - 读到播放或暂停即确认改回只在状态变化分支里记（本规则首版的写法，代码审第 1 轮）：RereadThenReconfirmed（C 宣告在
//     100）、ReconfirmedSeekKept（缺 playback_resume(40)）；
//   - 去掉读到播放或暂停即确认、状态变化分支里也不记：上两例，另有 prevprogress_test.go 的 BaseFollowsConfirmation 前三子例；
//   - 把读到播放或暂停即确认挪到换歌检测之前：prevprogress_test.go 的 BaseFollowsConfirmation/重读确认。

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

// stoppedSummary 按先后记状态类事件与清空：status_update 记为「状态|detail|reason」（同 drainStatus），playback_pause /
// playback_resume 记为「事件名@位置」，clear_song_data 记事件名；withSamples 时 position_sample 同样记为「事件名@位置」。
// 其余事件不记。
func stoppedSummary(evts []player.Event, withSamples bool) []string {
	var out []string
	for _, e := range evts {
		if e.Type == player.EventClearSongData {
			out = append(out, e.Type)
		}
		switch d := e.Data.(type) {
		case *player.StatusInfo:
			out = append(out, d.Status+"|"+d.Detail+"|"+d.Reason)
		case *player.PlaybackTimeInfo:
			if e.Type != player.EventPositionSample || withSamples {
				out = append(out, posOf(e.Type, d.Position))
			}
		}
	}
	return out
}

func posOf(evt string, pos float32) string { return fmt.Sprintf("%s@%.2f", evt, pos) }

// runStopped 以 reads 跑一次会话，返回 stoppedSummary 与其间打出的日志。
func runStopped(t *testing.T, pollMs int, withSamples bool, reads ...*cdp.PlayInfo) ([]string, string) {
	t.Helper()
	var buf bytes.Buffer
	w := stdlog.Writer()
	stdlog.SetOutput(&buf)
	defer stdlog.SetOutput(w)
	evts := runClear(t, clearOpts{pollMs: pollMs}, reads...)
	return stoppedSummary(evts, withSamples), buf.String()
}

// checkWarns 断言 logs 里对未知取值 raw 的告警恰好 want 条。
func checkWarns(t *testing.T, logs, raw string, want int) {
	t.Helper()
	if got := strings.Count(logs, fmt.Sprintf(i18n.T("Unknown play_status value: %q"), raw)); got != want {
		t.Fatalf("%q 的未知取值告警 %d 条，应为 %d 条；日志：\n%s", raw, got, want, logs)
	}
}

// 用例 1：本地文件单曲循环回到开头。A 在播、进度走到 197 s，读到一次同一 hash 的 stopped（进度 0），随后 playing、进度
// 从 1 s 走：不发 status_update 与 playback_pause；回跳检测在 stopped 那一拍按读数发恰好一条 playback_resume（位置 0），
// 读到 playing 时不再发恢复与 playing；不告警。
func TestSameHashStoppedLoopToStart(t *testing.T) {
	got, logs := runStopped(t, 1000, false,
		read("A", "playing", 196, 200), read("A", "playing", 196, 200),
		read("A", "playing", 197, 200),
		read("A", "stopped", 0, 200),
		read("A", "playing", 1, 200),
		read("A", "playing", 2, 200),
	)
	checkSeq(t, "状态类事件", got, []string{playingOf("A"), posOf(player.EventPlaybackResume, 0)})
	checkWarns(t, logs, "stopped", 0)
}

// 用例 2：stopped 那一拍的进度是结尾（合法，与推算位置相差不到 3 s，不判跳转）或不合法（超出时长，不落锚），随后
// playing、进度 0.5 s：回跳检测在读到 playing 那一拍发恰好一条 playback_resume（位置为读数），不再发 playing；不告警。
func TestSameHashStoppedEndOrInvalidProgress(t *testing.T) {
	for _, c := range []struct {
		name string
		sec  float64
	}{
		{"进度为结尾", 200},
		{"进度不合法", 999},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, logs := runStopped(t, 1000, false,
				read("A", "playing", 196, 200), read("A", "playing", 196, 200),
				read("A", "playing", 197, 200),
				read("A", "stopped", c.sec, 200),
				read("A", "playing", 0.5, 200),
				read("A", "playing", 1.5, 200),
			)
			checkSeq(t, "状态类事件", got, []string{playingOf("A"), posOf(player.EventPlaybackResume, 0.5)})
			checkWarns(t, logs, "stopped", 0)
		})
	}
}

// 用例 3：A 暂停中读到 stopped，随后 playing：lastStatus 仍为 paused，读到 playing 照常发恰好一条恢复与一条 playing。
func TestSameHashStoppedWhilePaused(t *testing.T) {
	got, logs := runStopped(t, 1000, false,
		read("A", "paused", 50, 200), read("A", "paused", 50, 200),
		read("A", "stopped", 50, 200),
		read("A", "playing", 50, 200),
		read("A", "playing", 51, 200),
	)
	checkSeq(t, "状态类事件", got, []string{pausedOf("A"), posOf(player.EventPlaybackResume, 50), playingOf("A")})
	checkWarns(t, logs, "stopped", 0)
}

// 用例 4：A 在播读到 stopped（进度连续），随后 paused：lastStatus 仍为 playing，读到 paused 照常发恰好一条暂停与一条 paused。
func TestSameHashStoppedThenPaused(t *testing.T) {
	got, logs := runStopped(t, 1000, false,
		read("A", "playing", 10, 200), read("A", "playing", 10, 200),
		read("A", "playing", 11, 200),
		read("A", "stopped", 12, 200),
		read("A", "paused", 12, 200),
		read("A", "paused", 12, 200),
	)
	checkSeq(t, "状态类事件", got, []string{playingOf("A"), posOf(player.EventPlaybackPause, 12), pausedOf("A")})
	checkWarns(t, logs, "stopped", 0)
}

// 用例 5：stopped 持续 6 拍、进度停在 101 s，随后 playing 接着走：不发任何状态类事件，不告警；isPlaying 不变，时钟每拍
// 以读数落锚，位置跟随读数（第 5 s 的位置采样为 101，不是自由走出的 105）。状态停在 playing，即设计 11.9 所述的残余。
func TestSameHashStoppedHeldFollowsReading(t *testing.T) {
	reads := []*cdp.PlayInfo{read("A", "playing", 100, 200), read("A", "playing", 100, 200), read("A", "playing", 101, 200)}
	for range 6 {
		reads = append(reads, read("A", "stopped", 101, 200))
	}
	reads = append(reads, read("A", "playing", 101, 200), read("A", "playing", 102, 200))
	got, logs := runStopped(t, 1000, true, reads...)
	checkSeq(t, "状态类事件与位置采样", got, []string{
		playingOf("A"), posOf(player.EventPositionSample, 100), posOf(player.EventPositionSample, 101),
	})
	checkWarns(t, logs, "stopped", 0)
}

// 用例 6（反例）：换歌拍带新 hash 的 stopped 照 C3 的现行做法：会话中途不发状态、读到播放再发 playback_resume 与 playing；
// 会话第一首按 paused 报，开始播放后照常发。两者都不告警（换歌分支把 stopped 记进 lastStatus，之后的 stopped 不算变化）。
func TestSameHashStoppedRuleSkipsSwitchTick(t *testing.T) {
	t.Run("会话中途", func(t *testing.T) {
		got, logs := runStopped(t, 0, false,
			song("A", "playing"), song("A", "playing"),
			song("B", "stopped"), song("B", "stopped"),
			song("B", "stopped"),
			song("B", "playing"),
		)
		checkSeq(t, "状态类事件", got, []string{playingOf("A"), posOf(player.EventPlaybackResume, 0), playingOf("B")})
		checkWarns(t, logs, "stopped", 0)
	})
	t.Run("会话第一首", func(t *testing.T) {
		got, logs := runStopped(t, 0, false,
			song("A", "stopped"), song("A", "stopped"),
			song("A", "stopped"),
			song("A", "playing"),
		)
		checkSeq(t, "状态类事件", got, []string{pausedOf("A"), posOf(player.EventPlaybackResume, 0), playingOf("A")})
		checkWarns(t, logs, "stopped", 0)
	})
}

// 换歌那一轮取词后的重读读到 stopped（换歌拍读到的是 playing）：重读的 hash 与刚宣告的这一首相同，按同一首的 stopped
// 对待，不告警、不记进 lastStatus，随后读到 playing 不重发恢复与 playing。设计 11.9 未单列这种读数：规则 3 所指的是
// 换歌拍带来新 hash 的那个读数，这里按规则 1 处理。
func TestSameHashStoppedOnReread(t *testing.T) {
	got, logs := runStopped(t, 1000, false,
		read("A", "playing", 50, 200), read("A", "playing", 50, 200),
		read("B", "playing", 0, 300), read("B", "stopped", 0, 300),
		read("B", "playing", 1, 300),
		read("B", "playing", 2, 300),
	)
	checkSeq(t, "状态类事件", got, []string{playingOf("A"), playingOf("B")})
	checkWarns(t, logs, "stopped", 0)
}

// 重读撤销确认之后再读到播放即重新确认（代码审第 1 轮）。换歌拍读到 B 在播、重读读到 B stopped 且进度是 A 的 40 s：
// 判为上一首的读数，撤销 B 的确认（#195）。stopped 不记进 lastStatus，随后读到的 playing 与 lastStatus 相同、不进状态
// 变化分支，确认须另行补回；否则 C 换歌时基准仍是 A 的时钟，C 的过渡态读数带着 B 的 100 s 被当作 C 的起播位置。
// 用 prevprogress_test.go 的 runPositions（轮询间隔 0，泡内时间不走），只记带位置的对外事件。
//
// 变异自证：去掉读到播放或暂停即确认的那一句（确认只在状态变化分支里记）→ C 宣告在 100 而红；同时反例
// TestSameHashStoppedReconfirmedSeekKept 缺 resume(40) 而红。
func TestSameHashStoppedRereadThenReconfirmed(t *testing.T) {
	checkPositions(t, runPositions(t, 0,
		twice(read("A", "paused", 40, 300)),
		[]*cdp.PlayInfo{read("B", "playing", 0, 300), read("B", "stopped", 40, 300)},
		once(read("B", "playing", 100, 300)),
		once(read("B", "playing", 100, 300)),
		twice(read("C", "stopped", 100, 300)),
	), []posEvt{lyrics("A", 40), lyrics("B", 0), resumed(100), lyrics("C", 0)})
}

// 反例：同上撤销确认之后，B 读到播放而重新确认；此后 B 被拖到与 A 相同的进度 40 s、接口暂时报 stopped，过渡期已结束，
// 按真实的跳转发 playback_resume(40)，不当作上一首的进度过滤掉（同 prevprogress_test.go 的
// TestTransientFilterEndsOnConfirmation）。
func TestSameHashStoppedReconfirmedSeekKept(t *testing.T) {
	checkPositions(t, runPositions(t, 0,
		twice(read("A", "paused", 40, 300)),
		[]*cdp.PlayInfo{read("B", "playing", 0, 300), read("B", "stopped", 40, 300)},
		once(read("B", "playing", 1, 300)),
		once(read("B", "stopped", 40, 300)),
		once(read("B", "stopped", 40, 300)),
	), []posEvt{lyrics("A", 40), lyrics("B", 0), resumed(40)})
}

// 用例 7（反例）：其他未知取值（空串、buffering）仍告警，每次变化一次（连续两拍同一取值只一条），lastStatus 照旧记下，
// 回到 playing 照常发恢复与 playing。
func TestOtherUnknownPlayStatusStillWarns(t *testing.T) {
	for _, raw := range []string{"", "buffering"} {
		t.Run("播放态="+raw, func(t *testing.T) {
			got, logs := runStopped(t, 0, false,
				song("A", "playing"), song("A", "playing"),
				song("A", raw), song("A", raw),
				song("A", "playing"),
				song("A", raw),
				song("A", "playing"),
			)
			resume := posOf(player.EventPlaybackResume, 0)
			checkSeq(t, "状态类事件", got, []string{playingOf("A"), resume, playingOf("A"), resume, playingOf("A")})
			checkWarns(t, logs, raw, 2)
		})
	}
}

// 用例 1、7 的上报：同一首的 stopped 不上报 unknown_play_status，其他未知取值照报（detail_code 为脱敏后的长度档：stopped
// 为 len_1_8，buffering 为 len_9_32；同一档每次会话至多一条）。不在泡里跑：RUM 经本地 httptest 收集，同 rum_test.go。
// 读数不带封面地址，封面协程在会话结束时仍在等地址（预算 0.8 s），随会话结束被取消，不走到下载或 API 兜底。
func TestSameHashStoppedNotReported(t *testing.T) {
	col := startKugouRUMCollector(t)
	origLyrics, origRunning := fetchLyrics, isKuGouRunning
	t.Cleanup(func() { fetchLyrics, isKuGouRunning = origLyrics, origRunning })
	fetchLyrics = func(string, int, string, string) ([]klyric.Line, error) { return nil, nil }
	isKuGouRunning = func() bool { return true }

	New(0, 0).runSession(&scriptedSource{reads: []*cdp.PlayInfo{
		song("A", "playing"), song("A", "playing"),
		song("A", "stopped"), song("A", "playing"),
		song("A", "buffering"), song("A", "playing"),
	}}, nil)

	_, evs := col.flushAndRead()
	var codes []string
	for _, ev := range evs {
		if ev.Event == "player_compat_signal" && ev.Props["signal"] == "unknown_play_status" {
			code, _ := ev.Props["detail_code"].(string)
			codes = append(codes, code)
		}
	}
	checkSeq(t, "unknown_play_status 的 detail_code", codes, []string{"len_9_32"})
}
