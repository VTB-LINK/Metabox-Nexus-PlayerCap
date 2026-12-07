package kugou

// 本文件只测内存模式换歌时会话不推送上一首的歌词（#260，设计 doc/design/kugou-250-251-design.md §6.3 第 2 条、§7 第 7 条）：
// 经 assoc/memtestseam.go 接入真实内存读取者，酷狗换歌时 Overlay 已是新歌 B、歌词管理器仍停在上一首 A 一段时间再换为 B 的。
// B 宣告之后不得出现内容为 A 的 all_lyrics 与 A 的 lyric_update；B 的本地结果在换歌拍内到达即用、不在线取词，晚于 localWait
// 到达时抢占在飞的在线取词，在线先返回时先显示在线歌词、本地结果到达后换上。
//
// 变异自证（逐条注入，跑本包确认变红后还原，实测）：
//   - 去掉 assoc/reader.go 的屏障比对 → 四个子用例都红（换歌后 25ms 以 B 的标题发出歌A缓存一）；
//   - 屏障比对纳入 TaskID 相等、纳入 SearchDone，或 TaskID 判据改为不等即撤掉 → 复位后一例红；
//   - TaskID 判据含等于，或屏障不另记 TaskID（与 0 比较）→ 原样三例红。

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"Metabox-Nexus-PlayerCap/player"
	"Metabox-Nexus-PlayerCap/player/kugou/assoc"
	"Metabox-Nexus-PlayerCap/player/kugou/cdp"
	klyric "Metabox-Nexus-PlayerCap/player/kugou/lyric"
)

// timedEvent 是会话发出的一条事件与它相对会话开始的时刻（假时钟）。
type timedEvent struct {
	at time.Duration
	e  player.Event
}

// collectEvents 在泡内另起一个 goroutine 持续取走 p 的事件并记下时刻；返回的函数等泡内停下后停止收集、返回全部记录。
// switchunassocrecover_test.go 同用。
func collectEvents(p *KuGouPlayer, start time.Time) func() []timedEvent {
	var mu sync.Mutex
	var got []timedEvent
	done := make(chan struct{})
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		for {
			select {
			case e := <-p.EventCh:
				mu.Lock()
				got = append(got, timedEvent{at: time.Since(start), e: e})
				mu.Unlock()
			case <-done:
				return
			}
		}
	}()
	return func() []timedEvent {
		synctest.Wait()
		close(done)
		<-exited
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(got)
	}
}

// afterAnnounce 返回 title 这首歌宣告（标题为 title 的 status_update 或 all_lyrics，取先到者）及其后的全部事件。
func afterAnnounce(evts []timedEvent, title string) []timedEvent {
	for i, te := range evts {
		switch d := te.e.Data.(type) {
		case *player.StatusInfo:
			if d.Detail == title {
				return evts[i:]
			}
		case *player.AllLyricsData:
			if d.Title == title {
				return evts[i:]
			}
		}
	}
	return nil
}

// lyricTexts 返回一条 all_lyrics 各行的原文。
func lyricTexts(d *player.AllLyricsData) []string {
	var texts []string
	for _, l := range d.Lyrics {
		texts = append(texts, l.Text)
	}
	return texts
}

// wantNoLyricText 断言 evts 中没有含 prefix 开头一行的 all_lyrics，也没有原文以 prefix 开头的 lyric_update。
func wantNoLyricText(t *testing.T, evts []timedEvent, prefix string) {
	t.Helper()
	for _, te := range evts {
		switch d := te.e.Data.(type) {
		case *player.AllLyricsData:
			for _, s := range lyricTexts(d) {
				if strings.HasPrefix(s, prefix) {
					t.Fatalf("%v 时发出含 %s 的 all_lyrics（标题 %s）：%q", te.at, prefix, d.Title, lyricTexts(d))
				}
			}
		case *player.LyricUpdate:
			if strings.HasPrefix(d.Text, prefix) {
				t.Fatalf("%v 时发出 %s 的 lyric_update #%d", te.at, d.Text, d.Index)
			}
		}
	}
}

// firstLyricsWith 返回 evts 中第一条首行以 prefix 开头的 all_lyrics；没有即失败。
func firstLyricsWith(t *testing.T, evts []timedEvent, prefix string) timedEvent {
	t.Helper()
	for _, te := range evts {
		if d, ok := te.e.Data.(*player.AllLyricsData); ok && d.Count > 0 && strings.HasPrefix(d.Lyrics[0].Text, prefix) {
			return te
		}
	}
	t.Fatalf("没有首行以 %s 开头的 all_lyrics；事件 %q", prefix, lyricEventsTimed(evts))
	return timedEvent{}
}

// lyricEventsTimed 同 lyricEvents，各条前加时刻，供失败信息用。
func lyricEventsTimed(evts []timedEvent) []string {
	var got []string
	for _, te := range evts {
		for _, s := range lyricEvents([]player.Event{te.e}) {
			got = append(got, te.at.String()+" "+s)
		}
	}
	return got
}

// memSnapBox 是会话用例里真实内存读取者读到的酷狗内存状态，用例一侧与读取者一侧加锁读写。
type memSnapBox struct {
	mu   sync.Mutex
	snap assoc.MemTestSnapshot
}

func (b *memSnapBox) get() assoc.MemTestSnapshot {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.snap
}

func (b *memSnapBox) set(s assoc.MemTestSnapshot) {
	b.mu.Lock()
	b.snap = s
	b.mu.Unlock()
}

// onOverlay 返回把 s 的播放链（句柄与流式 hash）换成 o 的快照，歌词管理器各项不动：即「Overlay 已换、歌词管理器仍为上一首」。
func onOverlay(s, o assoc.MemTestSnapshot) assoc.MemTestSnapshot {
	s.SongID, s.ListIdx, s.ListPtr, s.IsMV, s.CurrentSongHash = o.SongID, o.ListIdx, o.ListPtr, o.IsMV, o.CurrentSongHash
	return s
}

// staleSwitchRun 是一次 A 换到 B 的会话的记录，时刻都相对会话开始。
type staleSwitchRun struct {
	events   []timedEvent
	switchAt time.Duration // 会话读到 B 的时刻
	lyricAt  time.Duration // 酷狗为 B 换 CLyric 的时刻
	fetches  int32         // 对 B 的在线取词次数
}

// runStaleSwitch 跑一次会话：A 为酷狗缓存歌词，第 1 秒读到 B；此时 Overlay 已是 B、歌词管理器仍为 A（reset 时为酷狗
// 换歌前复位之后的 A：TaskID 写 0、SearchDone 清零），hold 之后换为 B 的（B 关联了本地歌词文件）。fetchB 给出在线取词
// 对 B 的结果，在泡内调用。
func runStaleSwitch(t *testing.T, hold time.Duration, reset bool, fetchB func(ctx context.Context) ([]klyric.Line, error)) staleSwitchRun {
	t.Helper()
	stubEmptyCoverAPI(t)
	hashA := hex32Hash(0xaa, 51)
	hashB := hex32Hash(0xbb, 52)
	cachePathA := `C:\KuGouLyric\歌手 - 歌A-` + hashA + `-100001-00000000.lrc`
	const pathB = `D:\Lyrics\歌B.lrc`

	var run staleSwitchRun
	var fetches atomic.Int32
	var lyricAt atomic.Int64 // AfterFunc 的 goroutine 写
	stubFetchCtx(t, func(ctx context.Context, hash string, _ int, _, _ string) ([]klyric.Line, error) {
		if hash != hashB {
			return nil, nil
		}
		fetches.Add(1)
		return fetchB(ctx)
	})

	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		songA := assoc.MemTestSnapshot{
			SongID: 1, ListPtr: 0x10000, CurrentSongHash: hashA,
			ImplPtr: 0x70000, CLyricPtr: 0x20000, TaskID: 1, KrcID: 100001, SearchDone: true, LyricFilePath: cachePathA,
		}
		songB := assoc.MemTestSnapshot{
			SongID: 2, ListIdx: 1, ListPtr: 0x20000, CurrentSongHash: hashB,
			ImplPtr: 0x70000, CLyricPtr: 0x30000, TaskID: 2, SearchDone: true, LyricFilePath: pathB,
		}
		box := &memSnapBox{snap: songA}
		starter := func(ctx context.Context) localLyrics {
			r := assoc.StartMemoryForTest(ctx, assoc.MemTestConfig{
				Snapshot: box.get,
				ReadFile: func(path string) ([]byte, error) {
					switch path {
					case cachePathA:
						return []byte("[00:01.00]歌A缓存一\n[00:30.00]歌A缓存二\n"), nil
					case pathB:
						return []byte("[00:01.00]歌B本地一\n[00:30.00]歌B本地二\n"), nil
					}
					return nil, errors.New("not found")
				},
			})
			if r == nil {
				return nil
			}
			return r
		}

		p := New(0, 100)
		src := &hookPlayInfoSource{fn: func(int) (*cdp.PlayInfo, error) {
			el := time.Since(start)
			switch {
			case el >= 3*time.Second:
				return nil, errors.New("done")
			case run.switchAt == 0 && el < time.Second:
				return read(hashA, "playing", 1+el.Seconds(), 200), nil
			}
			if run.switchAt == 0 {
				run.switchAt = el
				gap := songA
				if reset {
					gap.TaskID, gap.SearchDone = 0, false
				}
				box.set(onOverlay(gap, songB))
				time.AfterFunc(hold, func() {
					box.set(songB)
					lyricAt.Store(int64(time.Since(start)))
				})
			}
			return read(hashB, "playing", 0.5+(el-run.switchAt).Seconds(), 200), nil
		}}

		stop := collectEvents(p, start)
		p.runSession(src, starter)
		run.events = stop()
		run.fetches = fetches.Load()
		run.lyricAt = time.Duration(lyricAt.Load())
	})
	return run
}

// 读取者的快速重读间隔与第二关稳定窗口（assoc 包的 memFastRetry、memSettleDelay，未导出）。
const (
	readerFastRetry   = 50 * time.Millisecond
	readerSettleDelay = 25 * time.Millisecond
)

func TestSessionSwitchDoesNotPushPreviousLyrics(t *testing.T) {
	titleB := sessionTitle(hex32Hash(0xbb, 52))
	onlineB := func(ctx context.Context) ([]klyric.Line, error) { return timedLyrics("歌B在线", 1.0), nil }

	// 复位后即 12-03 实测的形态：酷狗先复位歌词管理器（TaskID 写 0、SearchDone 清零），后换 CLyric。
	for _, reset := range []bool{false, true} {
		name := "歌词管理器晚100ms换_换歌拍内用本地歌词且不在线取词"
		if reset {
			name = "复位后的歌词管理器晚100ms换_换歌拍内用本地歌词且不在线取词"
		}
		t.Run(name, func(t *testing.T) {
			run := runStaleSwitch(t, 100*time.Millisecond, reset, onlineB)
			evB := afterAnnounce(run.events, titleB)
			if evB == nil {
				t.Fatalf("没有 B 的宣告；事件 %q", lyricEventsTimed(run.events))
			}
			wantNoLyricText(t, evB, "歌A")
			got := firstLyricsWith(t, evB, "歌B本地")
			if limit := run.lyricAt + readerFastRetry + readerSettleDelay + localFoundRereadBudget + 20*time.Millisecond; got.at > limit {
				t.Fatalf("B 的本地歌词 %v 发出，want 不晚于 %v（换 CLyric 于 %v）", got.at, limit, run.lyricAt)
			}
			if run.fetches != 0 {
				t.Fatalf("B 在线取词 %d 次，want 0", run.fetches)
			}
		})
	}

	t.Run("歌词管理器晚400ms换_本地结果抢占阻塞的在线取词", func(t *testing.T) {
		run := runStaleSwitch(t, 400*time.Millisecond, false, func(ctx context.Context) ([]klyric.Line, error) {
			select {
			case <-time.After(2 * time.Second):
				return timedLyrics("歌B在线", 1.0), nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		})
		evB := afterAnnounce(run.events, titleB)
		wantNoLyricText(t, evB, "歌A")
		wantNoLyricText(t, evB, "歌B在线")
		got := firstLyricsWith(t, evB, "歌B本地")
		if limit := run.lyricAt + readerFastRetry + readerSettleDelay + 20*time.Millisecond; got.at > limit {
			t.Fatalf("B 的本地歌词 %v 发出，want 不晚于 %v（换 CLyric 于 %v）", got.at, limit, run.lyricAt)
		}
		if run.fetches != 1 {
			t.Fatalf("B 在线取词 %d 次，want 换歌拍超时后 1 次", run.fetches)
		}
	})

	t.Run("歌词管理器晚400ms换_在线先返回时先显示在线歌词再换上本地歌词", func(t *testing.T) {
		run := runStaleSwitch(t, 400*time.Millisecond, false, func(ctx context.Context) ([]klyric.Line, error) {
			time.Sleep(50 * time.Millisecond)
			return timedLyrics("歌B在线", 1.0), nil
		})
		evB := afterAnnounce(run.events, titleB)
		wantNoLyricText(t, evB, "歌A")
		online := firstLyricsWith(t, evB, "歌B在线")
		local := firstLyricsWith(t, evB, "歌B本地")
		if online.at >= run.lyricAt || local.at < run.lyricAt {
			t.Fatalf("在线歌词 %v、本地歌词 %v，want 在线先于换 CLyric（%v）、本地在其后", online.at, local.at, run.lyricAt)
		}
	})
}
