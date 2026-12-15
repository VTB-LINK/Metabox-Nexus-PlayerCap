package kugou

// 本文件只测换歌一轮里读到的本首停止归零读数与等待期时钟（#287，设计 doc/design/kugou-new-stop-287-design.md 2.4）：
// 取词后的重读读到播完；在线取词等待期间读到播完当拍结束等待；等待期时钟随本首的播放、暂停读数更新，代替停在换歌拍的
// 锚点与播放态判播完；取词后的重读读不到时以等待期时钟作为本轮读数。用例注释里的「第 N 条」即设计第 5 节的编号，会话
// 中途的各条见 stopzero_test.go。
//
// 夹具同 midsessionnosong_test.go 的 runClear 与 stopzero_test.go 的读数写法。取词等待期间的用例（第 12、13、29～32
// 条）照 TestMidSessionNoSongDuringOnlineFetch 的写法：有读取者、本地不回结果，取词桩阻塞 3 s 后打取词完成标记。换歌拍在
// 0 s，本地等待 300 ms，在线等待自 0.4 s 起每 100 ms 轮询一次，取词在 3.3 s 完成；等待期的读数按轮询次数写，取词完成之前
// 的轮询次数够用。第 31、32 条的取词桩阻塞 3.05 s（3.35 s 返回，在两次轮询之间，取词完成时没有在飞读取），返回之前把读数
// 源换成第二段读数，第二段的首个读数即取词后的重读读到的。
//
// 变异自证：本文件与 stopzero_test.go 一并记在那个文件的文件头里（实测）。

import (
	"errors"
	"sync"
	"testing"
	"time"

	"Metabox-Nexus-PlayerCap/player"
	"Metabox-Nexus-PlayerCap/player/kugou/cdp"
	klyric "Metabox-Nexus-PlayerCap/player/kugou/lyric"
)

// blockingFetch 是阻塞 d 之后打取词完成标记、返回两行歌词的取词桩（在泡内调用，睡眠走假时钟）。
func blockingFetch(d time.Duration) func(p *KuGouPlayer, _ string) ([]klyric.Line, error) {
	return func(p *KuGouPlayer, _ string) ([]klyric.Line, error) {
		time.Sleep(d)
		p.EventCh <- player.Event{Type: kugouFetchDone}
		return twoLines(5), nil
	}
}

// awaitOpts 是在线取词等待期间的用例的夹具选项：有读取者、本地不回结果，取词桩阻塞 3 s，轮询 100 ms。
func awaitOpts() clearOpts {
	return clearOpts{pollMs: 100, local: map[string][]reply{}, fetch: blockingFetch(3 * time.Second)}
}

// playingFrom 是 hash 这首从 sec 起每拍加 0.1 s 的在播读数，共 n 拍。
func playingFrom(hash string, sec, durSec float64, n int) []*cdp.PlayInfo {
	out := make([]*cdp.PlayInfo, n)
	for i := range out {
		out[i] = read(hash, "playing", sec+0.1*float64(i), durSec)
	}
	return out
}

// 第 11 条：换歌一轮的重读读到播完：会话第一首 playing 276.9（时长 277.968）→ 重读读到停止归零读数 → 停止归零读数。
// 三条重读路径（同 #258 第 5 节第 9 条）：没有读取者时取词同步进行、期间不读，播完只能在重读认出；有读取者、本地未命中时
// 经 cdpProbe 重读；本地命中时在 localFoundRereadBudget 之内重读。当拍 waiting_song 与清空，不发本首的 all_lyrics 与
// lyric_update。
func TestStopZeroOnReread(t *testing.T) {
	for _, c := range []struct {
		name  string
		local map[string][]reply
	}{
		{"没有读取者", nil},
		{"本地未命中", map[string][]reply{}},
		{"本地命中", map[string][]reply{"A": {{0, found("A", lyricSet("本地"))}}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			sum := clearSummary(runClear(t, clearOpts{pollMs: 100, local: c.local, fetch: func(*KuGouPlayer, string) ([]klyric.Line, error) { return twoLines(5), nil }},
				read("A", "playing", 276.9, 277.968), stopZero("A", 277.968), stopZero("A", 277.968)))
			checkSeq(t, "状态、清空与歌词", pick(sum, player.EventAllLyrics, player.EventLyricUpdate),
				[]string{playingOf("A"), waitingSong, player.EventClearSongData})
		})
	}
}

// 第 12 条：在线取词等待期间播完。会话第一首 A 换歌拍 playing 277.8（时长 277.968），等待期首个读数（0.4 s）时推算位置已到
// 结尾。
//   - 持续：等待期停止归零读数 40 拍：状态与清空恰为 playing、waiting_song、clear_song_data，都在取词完成标记之前；不发
//     本首的 all_lyrics 与 lyric_update。
//   - 随后重新播放：停止归零读数 ×5 → playing 0（时长 277.000）→ playing 自 0.1 起：状态与清空恰为 playing、
//     waiting_song、clear_song_data、playing（重新播放按会话第一首宣告）。不在等待期判的话，后续样本覆盖了播完样本，漏掉清空。
func TestStopZeroDuringOnlineFetch(t *testing.T) {
	t.Run("持续", func(t *testing.T) {
		sum := clearSummary(runClear(t, awaitOpts(), seq(
			[]*cdp.PlayInfo{read("A", "playing", 277.8, 277.968)}, repeat(40, stopZero("A", 277.968)),
		)...))
		checkSeq(t, "状态、清空、取词完成与歌词", pick(sum, kugouFetchDone, player.EventAllLyrics, player.EventLyricUpdate),
			[]string{playingOf("A"), waitingSong, player.EventClearSongData, kugouFetchDone})
	})
	t.Run("随后重新播放", func(t *testing.T) {
		sum := clearSummary(runClear(t, awaitOpts(), seq(
			[]*cdp.PlayInfo{read("A", "playing", 277.8, 277.968)}, repeat(5, stopZero("A", 277.968)),
			[]*cdp.PlayInfo{read("A", "playing", 0, 277.000)}, playingFrom("A", 0.1, 277.968, 40),
		)...))
		checkSeq(t, "状态与清空", pick(sum), []string{playingOf("A"), waitingSong, player.EventClearSongData, playingOf("A")})
	})
}

// 第 13 条：取词期间拖到结尾后播完：换歌拍 playing 0，等待期先读到结尾附近的播放，再读到停止归零读数 40 拍。状态与清空
// 恰为 playing、waiting_song、clear_song_data，都在取词完成标记之前；不发本首的 all_lyrics，歌曲信息只有换歌后的那一条
// （回落子例不出现 c4904d4e 的宣告）。按换歌拍的时钟，首个停止归零读数（0.6 s）的推算位置约 0.6 s，不在结尾。
func TestStopZeroSeekToEndDuringFetch(t *testing.T) {
	for _, c := range []struct {
		name  string
		hash  string
		reads []*cdp.PlayInfo
	}{
		{"同一 hash", "A", seq(
			[]*cdp.PlayInfo{read("A", "playing", 0, 277.968), read("A", "playing", 277.8, 277.968), read("A", "playing", 277.9, 277.968)},
			repeat(40, stopZero("A", 277.968)),
		)},
		{"hash 回落", onlineHash, seq(
			[]*cdp.PlayInfo{online("playing", 0), online("playing", 338.0), online("playing", 338.1)},
			repeat(40, fallback()),
		)},
	} {
		t.Run(c.name, func(t *testing.T) {
			sum := clearSummary(runClear(t, awaitOpts(), c.reads...))
			checkSeq(t, "状态、清空、取词完成与宣告", pick(sum, kugouFetchDone, player.EventAllLyrics, player.EventSongInfoUpdate),
				[]string{playingOf(c.hash), "song_info_update:" + sessionTitle(c.hash), waitingSong, player.EventClearSongData, kugouFetchDone})
		})
	}
	// 设计第 5 节之外补的一例：等待期读到结尾附近的播放之后，到取词完成都没有再读到可判定的读数，取词后的重读才读到停止
	// 归零读数（写法同第 31 条）。重读按等待期时钟判为播完，交回前以它落锚，下一轮当拍清空，清空在取词完成标记之后；按换歌
	// 拍的时钟，下一轮的推算位置约 3.4 s，不在结尾。
	t.Run("重读才读到", func(t *testing.T) {
		sum := runSwapped(t, seq([]*cdp.PlayInfo{read("A", "playing", 0, 277.968), read("A", "playing", 275.0, 277.968)}, repeat(40, nil)),
			repeat(40, stopZero("A", 277.968)))
		checkSeq(t, "状态、清空与取词完成", pick(sum, kugouFetchDone, player.EventAllLyrics),
			[]string{playingOf("A"), kugouFetchDone, waitingSong, player.EventClearSongData})
	})
}

// 第 29 条（反例）：换歌一轮里的停止归零读数，按等待期时钟不在结尾：没有 waiting_song 与清空。
//   - 取词期间拖回：换歌拍 playing 276.0 → 等待期 playing 10.0、10.1 → 停止归零读数 ×3 → playing 自 0.1 起 40 拍。按换歌拍的
//     时钟，停止归零读数的推算位置已到结尾。
//   - 取词期间暂停：换歌拍 playing 274.6 → 等待期 pasued 274.7 ×3 → 停止归零读数 ×3 → pasued 0 ×40。冻结位置离结尾 3.268 s；
//     按换歌拍的时钟，停止归零读数（0.7 s）时约 275.3 s，已到结尾；暂停照常在取词完成那一轮发出。#296 改订：原输入冻结在
//     277.1（结尾 3 s 以内），#296 设计 3.2 起按播完清空。
func TestStopZeroWaitClockNotAtEnd(t *testing.T) {
	for _, c := range []struct {
		name  string
		reads []*cdp.PlayInfo
		want  []string
	}{
		{"取词期间拖回", seq(
			[]*cdp.PlayInfo{read("A", "playing", 276.0, 277.968), read("A", "playing", 10.0, 277.968), read("A", "playing", 10.1, 277.968)},
			repeat(3, stopZero("A", 277.968)), playingFrom("A", 0.1, 277.968, 40),
		), []string{playingOf("A")}},
		{"取词期间暂停", seq(
			[]*cdp.PlayInfo{read("A", "playing", 274.6, 277.968)}, repeat(3, read("A", "pasued", 274.7, 277.968)),
			repeat(3, stopZero("A", 277.968)), repeat(40, read("A", "pasued", 0, 277.968)),
		), []string{playingOf("A"), player.EventPlaybackPause, pausedOf("A")}},
	} {
		t.Run(c.name, func(t *testing.T) {
			sum := clearSummary(runClear(t, awaitOpts(), c.reads...))
			checkSeq(t, "状态与清空", statusAndClear(sum), c.want)
		})
	}
}

// 第 30 条（反例）：等待期里进度不合法的播放、暂停读数。
//   - 暂停读数进度不合法：换歌拍 playing 0（时长 277.968）→ 等待期 playing 273.5（0.4 s）→ pasued 999 ×20 → 停止归零读数
//     （2.5 s）→ pasued 273.6 ×40。等待期时钟在首个 pasued 999 处按推算冻结于 273.6（离结尾 4.37 s），停止归零读数时不在
//     结尾：没有 waiting_song 与清空；状态恰为 playing、paused，paused 在取词完成那一轮。整条忽略进度不合法的读数的话，时钟
//     仍在播，停止归零读数时约 275.6 s；位置取读数的进度（按时长封顶）的话为 277.968：两者都在结尾，提前结束等待并误清屏。
//     #296 改订：原输入冻结于 277.9（结尾 3 s 以内），#296 设计 3.2 起按播完清空。
//   - 播放读数进度不合法（取词期间暂停，以进度不合法的读数恢复，随后在中途重新双击同一首）：换歌拍 playing 100.0 → 等待期
//     pasued 100.2 ×3 → playing 999 ×3 → 停止归零读数 ×3 → playing 自 0.1 起 40 拍。时钟从 100.2 起走，停止归零读数时约
//     100.5：没有 waiting_song 与清空。位置取读数的进度（按时长封顶）的话，推算位置在结尾。
func TestStopZeroWaitClockInvalidProgress(t *testing.T) {
	t.Run("暂停读数进度不合法", func(t *testing.T) {
		sum := clearSummary(runClear(t, awaitOpts(), seq(
			[]*cdp.PlayInfo{read("A", "playing", 0, 277.968), read("A", "playing", 273.5, 277.968)},
			repeat(20, read("A", "pasued", 999, 277.968)), []*cdp.PlayInfo{stopZero("A", 277.968)},
			repeat(40, read("A", "pasued", 273.6, 277.968)),
		)...))
		checkSeq(t, "状态、清空、暂停与取词完成", pick(sum, kugouFetchDone, player.EventPlaybackPause, player.EventPlaybackResume),
			[]string{playingOf("A"), kugouFetchDone, player.EventPlaybackPause, pausedOf("A")})
	})
	t.Run("播放读数进度不合法", func(t *testing.T) {
		sum := clearSummary(runClear(t, awaitOpts(), seq(
			[]*cdp.PlayInfo{read("A", "playing", 100.0, 277.968)}, repeat(3, read("A", "pasued", 100.2, 277.968)),
			repeat(3, read("A", "playing", 999, 277.968)), repeat(3, stopZero("A", 277.968)), playingFrom("A", 0.1, 277.968, 40),
		)...))
		checkSeq(t, "状态与清空", pick(sum), []string{playingOf("A")})
	})
}

// switchSource 按脚本返回读数，读完即返回错误；swap 换成另一段脚本（第 31 条的取词桩在返回之前调用，与会话的读取经锁
// 互斥）。
type switchSource struct {
	mu    sync.Mutex
	reads []*cdp.PlayInfo
}

func (s *switchSource) GetPlayInfo() (*cdp.PlayInfo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.reads) == 0 {
		return nil, errors.New("script exhausted")
	}
	r := s.reads[0]
	s.reads = s.reads[1:]
	return r, nil
}

func (s *switchSource) IsClosed() bool { return false }

func (s *switchSource) GetPlayInfoQueue() (*cdp.PlayInfo, error) { return s.GetPlayInfo() }

func (s *switchSource) swap(reads []*cdp.PlayInfo) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reads = reads
}

// swappedOpts 是第 31 条写法的夹具选项：first 是换歌拍与等待期的读数，取词桩阻塞 3.05 s，打取词完成标记、把读数源换成
// second 之后返回。
func swappedOpts(first, second []*cdp.PlayInfo) clearOpts {
	src := &switchSource{reads: first}
	o := awaitOpts()
	o.src = src
	o.fetch = func(p *KuGouPlayer, _ string) ([]klyric.Line, error) {
		time.Sleep(3050 * time.Millisecond)
		p.EventCh <- player.Event{Type: kugouFetchDone}
		src.swap(second)
		return twoLines(5), nil
	}
	return o
}

// runSwapped 以 swappedOpts 跑第 31 条的一例。
func runSwapped(t *testing.T, first, second []*cdp.PlayInfo) []string {
	t.Helper()
	return clearSummary(runClear(t, swappedOpts(first, second)))
}

// 第 31 条：取词后的重读读不到（取词完成时没有在飞读取，走不交回等待期读数的出口；重读读到 nil），以等待期时钟作为本轮的
// 读数。等待期之后的 nil 写 40 拍，取词完成之前只用到其中一部分。
//   - 拖到结尾后播完：换歌拍 playing 0（时长 277.968）→ 等待期 playing 275.0 → nil ‖ nil ×2 → 停止归零读数 40 拍：状态与
//     清空恰为 playing、waiting_song、clear_song_data，清空在取词完成标记之后。
//   - 同上，等待期最近的播放读数进度不合法：等待期 playing 275.0 → playing 999 → nil，第二段同上：期望同上。
//   - 取词期间暂停：换歌拍 playing 272.0 → 等待期 pasued 272.2 → nil ‖ nil ×2 → 停止归零读数 ×3 → pasued 0 ×40：冻结于 272.2
//     （离结尾 5.768 s），没有 waiting_song 与清空；状态恰为 playing、paused，paused 在取词完成那一轮，随后的 pasued 0 与冻结
//     位置相差超过 3 s，按暂停中跳转补发一条 playback_pause（#296 设计 3.3）。按换歌拍的播放态推算，停止归零读数（3.55 s）时约
//     275.55 s，已到结尾。#296 改订：原输入冻结于 276.2（结尾 3 s 以内），#296 设计 3.2 起按播完清空。
//   - 取词期间开始播放：会话第一首换歌拍 pasued 0 → 等待期 playing 275.0 → nil ‖ 同第一例：状态与清空恰为 paused、
//     playing、waiting_song、clear_song_data。按换歌拍的播放态，停止归零读数时不在播。
//
// 前两例按换歌拍的时钟，停止归零读数（3.55 s）时推算位置约 3.5 s，不在结尾。
func TestStopZeroRereadMissedUsesWaitClock(t *testing.T) {
	nils := repeat(40, nil)
	ended := seq(repeat(2, nil), repeat(40, stopZero("A", 277.968)))
	t.Run("拖到结尾后播完", func(t *testing.T) {
		sum := runSwapped(t, seq([]*cdp.PlayInfo{read("A", "playing", 0, 277.968), read("A", "playing", 275.0, 277.968)}, nils), ended)
		checkSeq(t, "状态、清空与取词完成", pick(sum, kugouFetchDone),
			[]string{playingOf("A"), kugouFetchDone, waitingSong, player.EventClearSongData})
	})
	t.Run("等待期最近的播放读数进度不合法", func(t *testing.T) {
		sum := runSwapped(t, seq([]*cdp.PlayInfo{
			read("A", "playing", 0, 277.968), read("A", "playing", 275.0, 277.968), read("A", "playing", 999, 277.968),
		}, nils), ended)
		checkSeq(t, "状态、清空与取词完成", pick(sum, kugouFetchDone),
			[]string{playingOf("A"), kugouFetchDone, waitingSong, player.EventClearSongData})
	})
	t.Run("取词期间暂停", func(t *testing.T) {
		sum := runSwapped(t, seq([]*cdp.PlayInfo{read("A", "playing", 272.0, 277.968), read("A", "pasued", 272.2, 277.968)}, nils),
			seq(repeat(2, nil), repeat(3, stopZero("A", 277.968)), repeat(40, read("A", "pasued", 0, 277.968))))
		checkSeq(t, "状态、清空、暂停与取词完成", pick(sum, kugouFetchDone, player.EventPlaybackPause, player.EventPlaybackResume),
			[]string{playingOf("A"), kugouFetchDone, player.EventPlaybackPause, pausedOf("A"), player.EventPlaybackPause})
	})
	t.Run("取词期间开始播放", func(t *testing.T) {
		sum := runSwapped(t, seq([]*cdp.PlayInfo{read("A", "pasued", 0, 277.968), read("A", "playing", 275.0, 277.968)}, nils), ended)
		checkSeq(t, "状态与清空", pick(sum), []string{pausedOf("A"), playingOf("A"), waitingSong, player.EventClearSongData})
	})
}

// 第 32 条：取词后的重读读到本首的播放或暂停读数、但进度不合法（写法同第 31 条，重读读到的即第二段的首个读数）：播放态取该
// 读数的，进度取等待期时钟推算到读数时刻的位置。
//   - 播放：换歌拍 playing 0（时长 277.968）→ 等待期 playing 275.0 → nil ‖ playing 999 → 停止归零读数 40 拍：状态与清空恰为
//     playing、waiting_song、clear_song_data，清空在取词完成标记之后。等待期时钟推算到重读（3.35 s）约 277.95，下一拍的
//     停止归零读数在结尾。
//   - 暂停在结尾：同上，重读读到 pasued 999：冻结于等待期时钟推算到重读的位置（约 277.95），即暂停在结尾之后放完，下一拍的
//     停止归零读数按播完清空。状态与清空恰为 playing、paused、waiting_song、clear_song_data，paused 在取词完成那一轮。#296 改订：
//     原为「暂停之后不在播，不算播完」的对照，#296 设计 3.2 起「在结尾」不看播放态。
//   - 暂停在中途（对照）：等待期 playing 270.0，重读读到 pasued 999：冻结于约 272.95（离结尾约 5 s），没有 waiting_song 与清空；
//     状态恰为 playing、paused，paused 在取词完成那一轮。
//
// 变异自证（实测，跑本包全部用例）：采纳重读读数时进度不合法不改取等待期时钟的推算位置，只有播放子例变红：锚点停在换歌拍，
// 停止归零读数（3.45 s）时推算位置 3.45 s、判为不在结尾，随即在跳转检测处落锚到 0，此后持续漏判（#296 改订之前实测，暂停在
// 结尾与暂停在中途两例未对它复测）。
func TestStopZeroRereadInvalidProgressUsesWaitClock(t *testing.T) {
	first := seq([]*cdp.PlayInfo{read("A", "playing", 0, 277.968), read("A", "playing", 275.0, 277.968)}, repeat(40, nil))
	t.Run("播放", func(t *testing.T) {
		sum := runSwapped(t, first, seq([]*cdp.PlayInfo{read("A", "playing", 999, 277.968)}, repeat(40, stopZero("A", 277.968))))
		checkSeq(t, "状态、清空与取词完成", pick(sum, kugouFetchDone),
			[]string{playingOf("A"), kugouFetchDone, waitingSong, player.EventClearSongData})
	})
	t.Run("暂停在结尾", func(t *testing.T) {
		sum := runSwapped(t, first, seq([]*cdp.PlayInfo{read("A", "pasued", 999, 277.968)}, repeat(40, stopZero("A", 277.968))))
		checkSeq(t, "状态、清空、暂停与取词完成", pick(sum, kugouFetchDone, player.EventPlaybackPause, player.EventPlaybackResume),
			[]string{playingOf("A"), kugouFetchDone, player.EventPlaybackPause, pausedOf("A"), waitingSong, player.EventClearSongData})
	})
	t.Run("暂停在中途", func(t *testing.T) {
		mid := seq([]*cdp.PlayInfo{read("A", "playing", 0, 277.968), read("A", "playing", 270.0, 277.968)}, repeat(40, nil))
		sum := runSwapped(t, mid, seq([]*cdp.PlayInfo{read("A", "pasued", 999, 277.968)}, repeat(40, stopZero("A", 277.968))))
		checkSeq(t, "状态、清空、暂停与取词完成", pick(sum, kugouFetchDone, player.EventPlaybackPause, player.EventPlaybackResume),
			[]string{playingOf("A"), kugouFetchDone, player.EventPlaybackPause, pausedOf("A")})
	})
}
