package kugou

// 本文件测误收上一首取消关联状态之后的恢复（#260，设计 doc/design/kugou-250-251-design.md §6.4.2 第 4 条、§6.4.4 KindNone
// 第 3、5 步、§7 第 7 条）：换歌屏障拦不住时新歌 B 先收到上一首 A 的取消关联状态；酷狗随后为 B 建了搜词中的空 CLyric 或判定
// 无词时，读取者发出 KindNone{MemoryNoLyric: true}，会话据此解除取消，按与撤销分支相同的条件（不合 localNone）在线取词，
// 且只在解除的这一次。经 assoc/memtestseam.go 接入真实内存读取者。
//
// 上一首取消关联且 CLyric 为空时读取者不设屏障（设计 §6.3 第 2 条设计审 c1），TestSessionUnassocReplayStaysEmpty 测这一条在
// 会话一侧的效果：取消关联重播的歌全程无词、不在线取词。
//
// 变异自证（逐条注入，跑 player/kugou 与 player/kugou/assoc 确认变红后还原，均实测）：
//   - assoc/reader.go 第 4 条（搜词中）不加「本首上次发出的是 KindUnassociated」→ 四例「搜词中的空CLyric」与以它为
//     真实状态的两个反例（PlayedAt 落盘重发、解除之后取到歌词）红；
//   - 会话解除仍只认 HasMemoryLyric → 8 例与上述两个反例全红；
//   - 解除后不启动在线取词 → 8 例与上述两个反例全红；
//   - 在线取词不限于解除的这一次（凡 MemoryNoLyric 且不合 localNone 即取）→ 「未经取消关联的歌换歌拍取词为空之后不再取词」红；
//   - 不判 localNone → 「本地无词文件解除取消但不在线取词」红；
//   - 去掉 assoc/reader.go 的屏障比对 → 「超时退回」两例红（gap 25ms 即放行，换歌拍不再超时取词）；
//   - 读取者对取消关联且 CLyric 为空的上一首照设屏障 → 「不设屏障」两例、「B本身持续取消关联」「本地无词文件」与
//     TestSessionUnassocReplayStaysEmpty 两例红（拦满 1s，其间换歌拍超时在线取词）；凡取消关联都不设屏障 → 「超时退回」两例红；
//   - assoc/memtestseam.go 不转接 VecBegin、VecEnd → 「屏障失配」两例红。

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"Metabox-Nexus-PlayerCap/player"
	"Metabox-Nexus-PlayerCap/player/kugou/assoc"
	"Metabox-Nexus-PlayerCap/player/kugou/cdp"
	klyric "Metabox-Nexus-PlayerCap/player/kugou/lyric"
)

var (
	recoverHashA = hex32Hash(0xaa, 61)
	recoverHashB = hex32Hash(0xbb, 62)
)

const (
	recoverPathB = `D:\Lyrics\歌B.lrc`
	unassocText  = "用户取消关联"
)

var recoverCacheA = `C:\KuGouLyric\歌手 - 歌A-` + recoverHashA + `-100001-00000000.lrc`

// 场景用到的酷狗内存状态。B 的各状态都带 B 的播放链；A 的带 A 的。
var (
	recoverFoundA = assoc.MemTestSnapshot{
		SongID: 1, ListPtr: 0x10000, CurrentSongHash: recoverHashA,
		ImplPtr: 0x70000, CLyricPtr: 0x20000, TaskID: 1, KrcID: 100001, SearchDone: true, LyricFilePath: recoverCacheA,
	}
	// recoverUnassocA 是取消关联且 CLyric 为空的 A（取消关联重播，或无词时被右键取消关联）：换歌时不设屏障。
	recoverUnassocA = assoc.MemTestSnapshot{
		SongID: 1, ListPtr: 0x10000, CurrentSongHash: recoverHashA,
		ImplPtr: 0x70000, CLyricPtr: 0x20000, TaskID: 1, IsUserUnassociated: true, AssocPath: unassocText,
	}
	// recoverUnassocLyricA 是播放中被右键取消关联、CLyric 有词的 A（CLyric 与文件原样保留）：换歌时照设屏障。
	recoverUnassocLyricA = assoc.MemTestSnapshot{
		SongID: 1, ListPtr: 0x10000, CurrentSongHash: recoverHashA,
		ImplPtr: 0x70000, CLyricPtr: 0x20000, TaskID: 1, KrcID: 100001, SearchDone: true, LyricFilePath: recoverCacheA,
		IsUserUnassociated: true, AssocPath: unassocText,
	}
	// recoverSearchB 是 OnSongChanged(B) 落地后搜词中的空 CLyric。
	recoverSearchB = assoc.MemTestSnapshot{
		SongID: 2, ListIdx: 1, ListPtr: 0x20000, CurrentSongHash: recoverHashB,
		ImplPtr: 0x70000, CLyricPtr: 0x30000, TaskID: 2,
	}
)

// recoverNoLyricB 是 B 搜词完成、酷狗判定无词。
func recoverNoLyricB() assoc.MemTestSnapshot {
	s := recoverSearchB
	s.SearchDone, s.NoLyricFound = true, true
	return s
}

// recoverScene 是一次 A 换到 B 的会话：第 1 秒读到 B，此时 Overlay 已是 B、歌词管理器为 gap（只取其歌词管理器各项），
// hold 之后换为 b（「真实状态到来」），later 为其后的变化。
type recoverScene struct {
	a, gap, b assoc.MemTestSnapshot
	hold      time.Duration
	later     []sceneStep
	fetchB    []klyric.Line // 在线取词对 B 的返回
	queue     bool          // 接入队列表：A 一行开播即有；B 一行在读到 B 之后 bRowAfter 落盘（0 即读到 B 时已有）
	bRowAfter time.Duration
	bPath     string        // B 的队列行的路径
	tail      time.Duration // 真实状态到来之后会话再跑多久
}

type sceneStep struct {
	after time.Duration // 相对真实状态到来的时刻
	snap  assoc.MemTestSnapshot
}

// recoverRun 是一次场景的记录，时刻都相对会话开始。
type recoverRun struct {
	events   []timedEvent
	switchAt time.Duration
	realAt   time.Duration
	fetchAt  []time.Duration // 对 B 的各次在线取词时刻
	sawBRow  bool            // 读取者读到过 B 落盘的队列行
}

func (r recoverRun) fetchesFrom(from time.Duration) int {
	n := 0
	for _, at := range r.fetchAt {
		if at >= from {
			n++
		}
	}
	return n
}

func runRecoverScene(t *testing.T, sc recoverScene) recoverRun {
	t.Helper()
	stubEmptyCoverAPI(t)
	var mu sync.Mutex
	var run recoverRun
	var start time.Time
	stubFetchCtx(t, func(_ context.Context, hash string, _ int, _, _ string) ([]klyric.Line, error) {
		if hash != recoverHashB {
			return nil, nil
		}
		mu.Lock()
		run.fetchAt = append(run.fetchAt, time.Since(start))
		mu.Unlock()
		return sc.fetchB, nil
	})

	synctest.Test(t, func(t *testing.T) {
		start = time.Now()
		box := &memSnapBox{snap: sc.a}
		rows := map[string]assoc.MemTestPlayingRow{}
		dbMtime := int64(3000)
		if sc.queue {
			rows[recoverHashA] = assoc.MemTestPlayingRow{PlayedAt: fileTime(start), Path: "歌手 - 歌A.mp3"}
		}
		cfg := assoc.MemTestConfig{
			Snapshot: box.get,
			ReadFile: func(path string) ([]byte, error) {
				switch path {
				case recoverCacheA:
					return []byte("[00:01.00]歌A缓存一\n[00:30.00]歌A缓存二\n"), nil
				case recoverPathB:
					return []byte("[00:01.00]歌B本地一\n[00:30.00]歌B本地二\n"), nil
				}
				return nil, errors.New("not found")
			},
		}
		if sc.queue {
			cfg.PlayingRow = func(hash string) (assoc.MemTestPlayingRow, error) {
				mu.Lock()
				defer mu.Unlock()
				row := rows[hash]
				if hash == recoverHashB && row.PlayedAt > 0 {
					run.sawBRow = true
				}
				return row, nil
			}
			cfg.StatDB = func() (int64, time.Time, error) {
				mu.Lock()
				defer mu.Unlock()
				return 1 << 20, time.Unix(dbMtime, 0), nil
			}
		}
		starter := func(ctx context.Context) localLyrics {
			r := assoc.StartMemoryForTest(ctx, cfg)
			if r == nil {
				return nil
			}
			return r
		}
		landB := func() {
			mu.Lock()
			rows[recoverHashB] = assoc.MemTestPlayingRow{PlayedAt: fileTime(time.Now()), Path: sc.bPath}
			dbMtime++
			mu.Unlock()
		}

		p := New(0, 100)
		var switchAt time.Duration // 只在 GetPlayInfo 里读写，各次调用不并发
		src := &hookPlayInfoSource{fn: func(int) (*cdp.PlayInfo, error) {
			el := time.Since(start)
			if switchAt == 0 && el < time.Second {
				return read(recoverHashA, "playing", 1+el.Seconds(), 200), nil
			}
			if switchAt == 0 {
				switchAt = el
				mu.Lock()
				run.switchAt = el
				mu.Unlock()
				box.set(onOverlay(sc.gap, sc.b))
				if sc.queue {
					if sc.bRowAfter == 0 {
						landB()
					} else {
						time.AfterFunc(sc.bRowAfter, landB)
					}
				}
				time.AfterFunc(sc.hold, func() {
					box.set(sc.b)
					mu.Lock()
					run.realAt = time.Since(start)
					mu.Unlock()
					for _, st := range sc.later {
						time.AfterFunc(st.after, func() { box.set(st.snap) })
					}
				})
			}
			if el >= switchAt+sc.hold+sc.tail {
				return nil, errors.New("done")
			}
			return read(recoverHashB, "playing", 0.5+(el-switchAt).Seconds(), 200), nil
		}}

		stop := collectEvents(p, start)
		p.runSession(src, starter)
		evts := stop()
		mu.Lock()
		run.events = evts
		mu.Unlock()
	})
	mu.Lock()
	defer mu.Unlock()
	return run
}

// bEvents 返回 B 宣告之后的事件；没有 B 的宣告即失败。
func bEvents(t *testing.T, run recoverRun) []timedEvent {
	t.Helper()
	evB := afterAnnounce(run.events, sessionTitle(recoverHashB))
	if evB == nil {
		t.Fatalf("没有 B 的宣告；事件 %q", lyricEventsTimed(run.events))
	}
	return evB
}

// wantCancelledBefore 断言 before 之前 B 最后一条 all_lyrics 为 count: 0、最后一条 lyric_update 为 index: -1，且发出过。
func wantCancelledBefore(t *testing.T, evB []timedEvent, before time.Duration) {
	t.Helper()
	var lastAll *player.AllLyricsData
	var lastUpd *player.LyricUpdate
	for _, te := range evB {
		if te.at >= before {
			break
		}
		switch d := te.e.Data.(type) {
		case *player.AllLyricsData:
			lastAll = d
		case *player.LyricUpdate:
			lastUpd = d
		}
	}
	if lastAll == nil || lastAll.Count != 0 || lastUpd == nil || lastUpd.Index != -1 {
		t.Fatalf("%v 之前 B 最后的 all_lyrics %+v、lyric_update %+v，want 取消状态（count: 0、index: -1）；事件 %q",
			before, lastAll, lastUpd, lyricEventsTimed(evB))
	}
}

// firstLyricsAfter 返回 at 不早于 from、首行以 prefix 开头的第一条 all_lyrics；没有即失败。
func firstLyricsAfter(t *testing.T, evts []timedEvent, prefix string, from time.Duration) timedEvent {
	t.Helper()
	var rest []timedEvent
	for _, te := range evts {
		if te.at >= from {
			rest = append(rest, te)
		}
	}
	return firstLyricsWith(t, rest, prefix)
}

// wantNoLyrics 断言 evts 中没有 count 大于 0 的 all_lyrics。
func wantNoLyrics(t *testing.T, evts []timedEvent) {
	t.Helper()
	for _, te := range evts {
		if d, ok := te.e.Data.(*player.AllLyricsData); ok && d.Count > 0 {
			t.Fatalf("%v 时发出歌词 %q，want 保持无词；事件 %q", te.at, lyricTexts(d), lyricEventsTimed(evts))
		}
	}
}

func TestSessionRecoversAfterStaleUnassociation(t *testing.T) {
	onlineB := timedLyrics("歌B在线", 1.0)
	// unassocReloaded 是 A 最后一次采样之后行向量重载（屏障比对的 8 项之一改变）的取消关联状态：与屏障失配。
	unassocReloaded := recoverUnassocLyricA
	unassocReloaded.VecBegin, unassocReloaded.VecEnd = 0x50000, 0x50100
	// unassocAfterFound 是 A 最后一次采样时有词、其后才取消关联的状态。
	unassocAfterFound := recoverFoundA
	unassocAfterFound.LyricFilePath, unassocAfterFound.IsUserUnassociated, unassocAfterFound.AssocPath = "", true, unassocText

	entries := []struct {
		name        string
		a, gap      assoc.MemTestSnapshot
		hold        time.Duration
		fetchBefore int // 真实状态到来之前对 B 的在线取词次数
	}{
		{"屏障失配", recoverUnassocLyricA, unassocReloaded, 300 * time.Millisecond, 0},
		// 屏障满 1s 撤掉；其间会话换歌拍 localWait 超时，已先在线取词一次。
		{"超时退回", recoverUnassocLyricA, recoverUnassocLyricA, time.Second + 300*time.Millisecond, 1},
		{"上一首最后一次采样之后才取消关联", recoverFoundA, unassocAfterFound, 300 * time.Millisecond, 0},
		// 上一首取消关联且 CLyric 为空，不设屏障：第二关 25ms 后即以 B 的 hash 发出 A 的取消状态（设计审 c1）。
		{"不设屏障", recoverUnassocA, recoverUnassocA, 300 * time.Millisecond, 0},
	}
	states := []struct {
		name string
		b    assoc.MemTestSnapshot
	}{
		{"搜词中的空CLyric", recoverSearchB},
		{"空CLyric且NoLyricFound", recoverNoLyricB()},
	}
	for _, en := range entries {
		for _, st := range states {
			t.Run(en.name+"_"+st.name, func(t *testing.T) {
				run := runRecoverScene(t, recoverScene{
					a: en.a, gap: en.gap, hold: en.hold, b: st.b,
					fetchB: onlineB, tail: 800 * time.Millisecond,
				})
				evB := bEvents(t, run)
				wantCancelledBefore(t, evB, run.realAt)
				if got := len(run.fetchAt) - run.fetchesFrom(run.realAt); got != en.fetchBefore {
					t.Fatalf("真实状态到来之前对 B 在线取词 %d 次，want %d（各次 %v）", got, en.fetchBefore, run.fetchAt)
				}
				if got := run.fetchesFrom(run.realAt); got != 1 {
					t.Fatalf("解除取消之后对 B 在线取词 %d 次，want 1（各次 %v，真实状态 %v）", got, run.fetchAt, run.realAt)
				}
				got := firstLyricsAfter(t, evB, "歌B在线", run.realAt)
				if limit := run.realAt + 200*time.Millisecond + 50*time.Millisecond; got.at > limit {
					t.Fatalf("B 的在线歌词 %v 发出，want 不晚于 %v（真实状态 %v）", got.at, limit, run.realAt)
				}
			})
		}
	}
}

func TestSessionStaleUnassociationCounterexamples(t *testing.T) {
	onlineB := timedLyrics("歌B在线", 1.0)
	// 以下各例的 A 都是取消关联且 CLyric 为空，不设屏障：gap 取 A 原样，第二关 25ms 后即以 B 的 hash 发出 A 的取消状态。

	t.Run("B本身持续取消关联时保持无词且不在线取词", func(t *testing.T) {
		unassocB := recoverSearchB
		unassocB.IsUserUnassociated, unassocB.AssocPath, unassocB.TaskID = true, unassocText, 1
		run := runRecoverScene(t, recoverScene{
			a: recoverUnassocA, gap: recoverUnassocA, hold: 300 * time.Millisecond, b: unassocB,
			fetchB: onlineB, tail: 800 * time.Millisecond,
		})
		wantNoLyrics(t, bEvents(t, run))
		if len(run.fetchAt) != 0 {
			t.Fatalf("对 B 在线取词 %v，want 0 次", run.fetchAt)
		}
	})

	t.Run("解除并在线取词之后PlayedAt落盘重发不重复取词", func(t *testing.T) {
		run := runRecoverScene(t, recoverScene{
			a: recoverUnassocA, gap: recoverUnassocA, hold: 300 * time.Millisecond, b: recoverSearchB,
			fetchB: onlineB, queue: true, bRowAfter: 800 * time.Millisecond, bPath: "歌手 - 歌B.mp3",
			tail: 3500 * time.Millisecond,
		})
		if !run.sawBRow {
			t.Fatal("前置条件未达成：读取者没有读到 B 落盘的队列行")
		}
		firstLyricsAfter(t, bEvents(t, run), "歌B在线", run.realAt)
		if len(run.fetchAt) != 1 {
			t.Fatalf("对 B 在线取词 %v，want 解除时 1 次", run.fetchAt)
		}
	})

	t.Run("未经取消关联的歌换歌拍取词为空之后不再取词", func(t *testing.T) {
		run := runRecoverScene(t, recoverScene{
			a: recoverFoundA, gap: recoverSearchB, hold: 500 * time.Millisecond, b: recoverNoLyricB(),
			fetchB: nil, queue: true, bRowAfter: 800 * time.Millisecond, bPath: "歌手 - 歌B.mp3",
			tail: 3500 * time.Millisecond,
		})
		if !run.sawBRow {
			t.Fatal("前置条件未达成：读取者没有读到 B 落盘的队列行")
		}
		wantNoLyrics(t, bEvents(t, run))
		if len(run.fetchAt) != 1 || run.fetchAt[0] >= run.realAt {
			t.Fatalf("对 B 在线取词 %v，want 只有换歌拍超时后的 1 次（真实状态 %v）", run.fetchAt, run.realAt)
		}
	})

	t.Run("本地无词文件解除取消但不在线取词", func(t *testing.T) {
		run := runRecoverScene(t, recoverScene{
			a: recoverUnassocA, gap: recoverUnassocA, hold: 300 * time.Millisecond, b: recoverSearchB,
			fetchB: onlineB, queue: true, bPath: `D:\Music\歌B.mp3`, tail: 800 * time.Millisecond,
		})
		if !run.sawBRow {
			t.Fatal("前置条件未达成：读取者没有读到 B 的队列行")
		}
		wantNoLyrics(t, bEvents(t, run))
		if len(run.fetchAt) != 0 {
			t.Fatalf("对 B 在线取词 %v，want 0 次（本地文件酷狗确实无词）", run.fetchAt)
		}
	})

	t.Run("解除之后酷狗取到歌词即换上", func(t *testing.T) {
		foundB := recoverSearchB
		foundB.SearchDone, foundB.LyricFilePath = true, recoverPathB
		run := runRecoverScene(t, recoverScene{
			a: recoverUnassocA, gap: recoverUnassocA, hold: 300 * time.Millisecond, b: recoverSearchB,
			later:  []sceneStep{{after: 600 * time.Millisecond, snap: foundB}},
			fetchB: onlineB, tail: 1200 * time.Millisecond,
		})
		evB := bEvents(t, run)
		online := firstLyricsAfter(t, evB, "歌B在线", run.realAt)
		local := firstLyricsAfter(t, evB, "歌B本地", run.realAt)
		if local.at <= online.at {
			t.Fatalf("酷狗歌词 %v、在线歌词 %v，want 先在线、后换上酷狗歌词", local.at, online.at)
		}
		for _, te := range evB {
			if d, ok := te.e.Data.(*player.AllLyricsData); ok && te.at > local.at {
				t.Fatalf("换上酷狗歌词之后又发出 %q（%v）", lyricTexts(d), te.at)
			}
		}
	})
}

var recoverHashC = hex32Hash(0xcc, 63)

// runUnassocReplay 跑设计审 c1 反例的会话：A 为在线歌曲、搜词完成后的空 CLyric 并已右键取消关联；第 1 秒 CDP 报 B，
// 其间 Overlay 仍为 A（读取者采不到 B）；再过 200ms CDP 报 C。C 为取消关联重播，复用 A 的 CLyric 地址，8 项与 A 相同、
// TaskID 为 0：Overlay 换为 C 时歌词管理器先为 first，firstHold 之后为 C 的状态。在线取词对 C 在 50ms 后返回非空歌词。
// 返回 C 宣告之后的事件与对 C 的在线取词次数。
func runUnassocReplay(t *testing.T, first assoc.MemTestSnapshot, firstHold time.Duration) ([]timedEvent, int) {
	t.Helper()
	stubEmptyCoverAPI(t)
	var mu sync.Mutex
	fetchC := 0
	stubFetchCtx(t, func(_ context.Context, hash string, _ int, _, _ string) ([]klyric.Line, error) {
		if hash != recoverHashC {
			return nil, nil
		}
		mu.Lock()
		fetchC++
		mu.Unlock()
		time.Sleep(50 * time.Millisecond)
		return timedLyrics("歌C在线", 1.0), nil
	})
	chainC := assoc.MemTestSnapshot{SongID: 3, ListIdx: 2, ListPtr: 0x30000, CurrentSongHash: recoverHashC}

	var evts []timedEvent
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		box := &memSnapBox{snap: replayA()}
		starter := func(ctx context.Context) localLyrics {
			r := assoc.StartMemoryForTest(ctx, assoc.MemTestConfig{
				Snapshot: box.get,
				ReadFile: func(string) ([]byte, error) { return nil, errors.New("not found") },
			})
			if r == nil {
				return nil
			}
			return r
		}
		p := New(0, 100)
		var cAt time.Duration // 只在 GetPlayInfo 里读写，各次调用不并发
		src := &hookPlayInfoSource{fn: func(int) (*cdp.PlayInfo, error) {
			el := time.Since(start)
			switch {
			case el < time.Second:
				return read(recoverHashA, "playing", 1+el.Seconds(), 200), nil
			case el < 1200*time.Millisecond:
				return read(recoverHashB, "playing", 0.5, 200), nil
			}
			if cAt == 0 {
				cAt = el
				box.set(onOverlay(first, chainC))
				time.AfterFunc(firstHold, func() { box.set(onOverlay(replayC(), chainC)) })
			}
			if el >= cAt+2*time.Second {
				return nil, errors.New("done")
			}
			return read(recoverHashC, "playing", 0.5+(el-cAt).Seconds(), 200), nil
		}}
		stop := collectEvents(p, start)
		p.runSession(src, starter)
		evts = stop()
	})
	evC := afterAnnounce(evts, sessionTitle(recoverHashC))
	if evC == nil {
		t.Fatalf("没有 C 的宣告；事件 %q", lyricEventsTimed(evts))
	}
	mu.Lock()
	defer mu.Unlock()
	return evC, fetchC
}

// replayA 是 A：在线歌曲，搜词完成后的空 CLyric（TaskID 7、SearchDone），已右键取消关联。
func replayA() assoc.MemTestSnapshot {
	s := recoverUnassocA
	s.TaskID, s.SearchDone = 7, true
	return s
}

// replayC 是 C 的取消关联重播状态：复用 A 的 CLyric 地址，8 项与 A 相同，TaskID 为复位的 0、SearchDone 为假。
func replayC() assoc.MemTestSnapshot {
	s := replayA()
	s.TaskID, s.SearchDone = 0, false
	return s
}

func TestSessionUnassocReplayStaysEmpty(t *testing.T) {
	// 复位后的 A：TaskID 写 0、两个标志清零，IsUserUnassociated 也取清零（复位是否清它未核实，取不利的一种），
	// AssocPath 仍为「用户取消关联」。
	resetA := replayC()
	resetA.IsUserUnassociated = false
	cases := []struct {
		name  string
		first assoc.MemTestSnapshot
		hold  time.Duration
	}{
		{"C的状态", replayC(), 0},
		{"复位后的A停留200ms", resetA, 200 * time.Millisecond},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			evC, fetchC := runUnassocReplay(t, tc.first, tc.hold)
			var within []timedEvent
			for _, te := range evC {
				if te.at < evC[0].at+1500*time.Millisecond {
					within = append(within, te)
				}
			}
			wantNoLyrics(t, within)
			if fetchC != 0 {
				t.Fatalf("对 C 在线取词 %d 次，want 0（取消关联的歌重播保持无词、不在线取词）", fetchC)
			}
		})
	}
}
