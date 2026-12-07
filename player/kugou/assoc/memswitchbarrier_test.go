package assoc

// 本文件只测内存读取者的换歌屏障（#260，设计 doc/design/kugou-250-251-design.md §6.3 第 2 条、§7 第 4 条）：酷狗换歌时
// 先把新歌 hash 写进 Overlay，随后复位歌词管理器的搜词状态（TaskID 写 0，SearchDone、NoLyricFound 清零），换 CLyric 晚到；
// 读取者以上一首最近一份过了第一关的快照作屏障，新 hash 下随 CLyric 对象走的 8 项与之完全相同、且 TaskID 不大于屏障值
// 即不发结果、按 memFastRetry 重读，自首次命中起满 memBarrierMax 退回现行做法；上一首为取消关联且 CLyric 为空时不设屏障。
// 正例是须拦住的情形；反例是不得拦、须在第二关 memSettleDelay 后按原节奏放行的情形。排障时的临时复现并入第一组正例。
//
// 变异自证（在 reader.go 中逐条注入，跑 player/kugou 与本包确认变红后还原，均实测）：
//   - 去掉屏障比对 → TestMemSwitchBarrierHolds 除「酷狗无词_复位后」外的全部子用例、membarrier_test.go 的「停顿100ms时
//     间隙快照与A相同被屏障拦住」、switchstalelyric_test.go 全部子用例与 switchunassocrecover_test.go「超时退回」两例红。
//     「酷狗无词_复位后」在任何变异下都不红：复位后为搜词中的空 CLyric，放不放行都不发结果，只作行为记录；
//   - 比对纳入 Handle，或纳入 CurrentSongHash → 同上（屏障永不成立）；
//   - 比对纳入 LyricOffsetMs 与 ManualOffsetMs → 「仅偏移不同仍拦住」红；
//   - 去掉 memBarrierMax 上限 → 「上限」「第一关不过时不计时」「8项相同而TaskID非0且小于屏障值仍拦住」与「超时退回」两例红；
//   - 没有屏障候选时清掉已有屏障 → 「快速连切_未读到B的快照即切C」两种形态红；
//   - 屏障候选只在过第二关后更新（即仍以 lastMemSnap 设屏障）→ 「A到B未稳即切C」两种形态红；
//   - 进程退出时不清屏障与屏障候选 → 「进程退出后同PID重开的第一首」红；进程退出与 PID 变更两处都不清 → 两个进程退出
//     反例都红。只去掉 PID 变更处的清除不红：confirm 只在 conf 为 nil 时调用，PID 变更只在进程退出之后才认出，届时屏障与
//     候选已清；只去掉虚表降级处的清除同样不红：降级后 memUnsupported 不复位，不再回内存模式。这两处清除是防御性的；
//   - 首次不同后不撤掉屏障 → 「屏障撤掉后状态回到屏障值」红；
//   - 只比 CLyricPtr → 「CLyricPtr复用而」路径、行向量、KrcID、AssocPath、FormatType 不同与「歌词管理器单例重建」六例，
//     membarrier_test.go 的 TestMemOwnershipAddressReuseAndCancelBranch、TestMemRevokePreservedAcrossOverwriteAndNewCLyricReadFail，
//     以及会话一侧以行向量制造失配的各例红；
//   - 计时自 SetHash 起算 → 「第一关不过时不计时」红；
//   - 比对纳入 TaskID 相等、或纳入 SearchDone → 「酷狗晚换CLyric」复位后四档、「复位分两拍到来」「停止后放另一首」、连切与
//     「A到B未稳即切C」的复位后形态、「右键菜单取消关联_CLyric有词_复位后」「纯音乐提示文件_复位后」与
//     switchstalelyric_test.go 的复位后一例红（纳入 TaskID 时另有「TaskID非0且小于屏障值」红）；
//   - 比对纳入 NoLyricFound → 「复位分两拍到来」红（构造的两个标志都置位；真实的无词状态复位后放不放行都不发结果）；
//   - 比对纳入 IsUserUnassociated → 「右键菜单取消关联_CLyric有词_复位后」红；
//   - TaskID 判据改为不等即撤掉 → 同「纳入 TaskID 相等」；
//   - TaskID 判据含等于 → 「酷狗晚换CLyric」原样四档、「仅偏移不同」、原样形态的上一首状态三例与连切、「上限」等，以及
//     membarrier_test.go「停顿100ms…被屏障拦住」、switchstalelyric_test.go 原样三例红；
//   - 屏障不另记 TaskID（与 0 比较）→ 同上，另有「8项相同而TaskID非0且小于屏障值仍拦住」红；
//   - 去掉 TaskID 判据 → 「CLyricPtr复用而TaskID大于屏障值」「两首都是空CLyric且地址复用_TaskID写入后放行」红；
//   - 去掉「取消关联且 CLyric 为空不设屏障」→ 「上一首取消关联且CLyric为空不设屏障」两种形态、「设计审c1反例」「复位清0x92之后
//     再切」，以及 switchunassocrecover_test.go 的「不设屏障」两例、「B本身持续取消关联」「本地无词文件」与
//     TestSessionUnassocReplayStaysEmpty 两例红；
//   - 条件去掉「CLyric 为空」（凡取消关联都不设）→ 「右键菜单取消关联_CLyric有词」两种形态与「超时退回」两例红；
//   - 条件只认 IsUserUnassociated、不认 AssocPath → 「复位清0x92之后再切」红。

import (
	"io/fs"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"Metabox-Nexus-PlayerCap/player/kugou/watchdog"
)

// timedResult 是读取者发出的一条结果与它相对 t0 的时刻（假时钟）。
type timedResult struct {
	at  time.Duration
	res Result
}

// collectResults 在泡内另起一个 goroutine 持续取走读取者的结果并记下时刻；返回的函数等泡内停下后停止收集、返回全部记录。
// 收集期间不得再用 latest 与 noResult。
func collectResults(r *Reader, t0 time.Time) func() []timedResult {
	var mu sync.Mutex
	var got []timedResult
	done := make(chan struct{})
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		for {
			select {
			case res := <-r.Results():
				mu.Lock()
				got = append(got, timedResult{at: time.Since(t0), res: res})
				mu.Unlock()
			case <-done:
				return
			}
		}
	}()
	return func() []timedResult {
		synctest.Wait()
		close(done)
		<-exited
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(got)
	}
}

// firstLine 返回结果首行的原文，没有行时为空串。
func firstLine(res Result) string {
	if len(res.Lines) == 0 {
		return ""
	}
	return res.Lines[0].Text
}

// wantNoneBefore 断言 hash 的结果在 before 之前一条也没有。
func wantNoneBefore(t *testing.T, got []timedResult, hash string, before time.Duration) {
	t.Helper()
	for _, g := range got {
		if g.res.Hash == hash && g.at < before {
			t.Fatalf("%v 时发出 %+v，want %v 之前没有 hash %s 的结果；全部记录 %+v", g.at, g.res, before, hash[:4], got)
		}
	}
}

// wantNoText 断言 hash 的结果中没有首行以 prefix 开头的。
func wantNoText(t *testing.T, got []timedResult, hash, prefix string) {
	t.Helper()
	for _, g := range got {
		if g.res.Hash == hash && prefix != "" && strings.HasPrefix(firstLine(g.res), prefix) {
			t.Fatalf("%v 时以 hash %s 发出上一首的内容 %+v；全部记录 %+v", g.at, hash[:4], g.res, got)
		}
	}
}

// firstOf 返回 hash 的第一条结果；没有即失败。
func firstOf(t *testing.T, got []timedResult, hash string) timedResult {
	t.Helper()
	for _, g := range got {
		if g.res.Hash == hash {
			return g
		}
	}
	t.Fatalf("没有 hash %s 的结果；全部记录 %+v", hash[:4], got)
	return timedResult{}
}

// onSong 返回把 s 的播放链换成第 id 首、流式 hash 为 hash 的快照，歌词管理器各项不动：即「Overlay 已换、
// 歌词管理器仍为上一首」。
func onSong(s memSnapshot, id uint32, hash string) memSnapshot {
	s.Handle, s.CurrentSongHash = testHandle(id), hash
	return s
}

// resetOf 返回 s 经酷狗换歌前复位之后的歌词管理器：TaskID 写 0，SearchDone、NoLyricFound 清零，其余不动
// （设计 §2.3「换歌复位」，12-03 实测）。
func resetOf(s memSnapshot) memSnapshot {
	s.TaskID, s.SearchDone, s.NoLyricFound = 0, false, false
	return s
}

// unassocEmptyOf 返回 s 处于右键菜单取消关联且 CLyric 为空的状态（取消关联重播，或无词时被右键取消关联）。
func unassocEmptyOf(s memSnapshot) memSnapshot {
	s.LyricFilePath, s.VecBegin, s.VecEnd, s.KrcID = "", 0, 0, 0
	s.IsUserUnassociated, s.AssocPath = true, "用户取消关联"
	return s
}

// lmForms 是上一首的歌词管理器在新 hash 下的两种形态：原样（复位之前），与换歌前复位之后。
var lmForms = []struct {
	name string
	of   func(memSnapshot) memSnapshot
}{
	{"原样", func(s memSnapshot) memSnapshot { return s }},
	{"复位后", resetOf},
}

// barrierFixture 是几组用例共用的三首歌：A 为 LyricDir 缓存（KrcID 非零），B、C 各有自己的歌词文件。歌词管理器
// 各项都取非零值（取消关联与无词两个标志除外），比对漏掉 8 项中任何一项都可能被某例看出。
type barrierFixture struct {
	hashA, hashB, hashC string
	songA, songB, songC memSnapshot
	f                   *fakeDeps
	src                 *stubMemSource
}

func newBarrierFixture() *barrierFixture {
	b := &barrierFixture{hashA: hex32("aa", 1), hashB: hex32("bb", 2), hashC: hex32("cc", 3)}
	pathA := okConfirmed.LyricDir + `\A - SongA-` + hex32("1a", 1) + `-111-00000000.lrc`
	pathB := `D:\Lyrics\B.lrc`
	pathC := `D:\Lyrics\C.lrc`
	b.songA = memSnapshot{
		Handle: testHandle(1), CurrentSongHash: b.hashA,
		ImplPtr: 0x70000, TaskID: 1, CLyricPtr: 0x10000, KrcID: 111, SearchDone: true,
		VecBegin: 0x80000, VecEnd: 0x80100, FormatType: 1, LyricFilePath: pathA,
	}
	b.songB = memSnapshot{
		Handle: testHandle(2), CurrentSongHash: b.hashB,
		ImplPtr: 0x70000, TaskID: 2, CLyricPtr: 0x20000, SearchDone: true,
		VecBegin: 0x90000, VecEnd: 0x90100, FormatType: 1, LyricFilePath: pathB,
	}
	b.songC = memSnapshot{
		Handle: testHandle(3), CurrentSongHash: b.hashC,
		ImplPtr: 0x70000, TaskID: 3, CLyricPtr: 0x30000, SearchDone: true,
		VecBegin: 0xA0000, VecEnd: 0xA0100, FormatType: 1, LyricFilePath: pathC,
	}
	b.src = &stubMemSource{pid: okConfirmed.PID, snap: b.songA, status: memStatusOK}
	b.f = &fakeDeps{
		openMemFn: func(uint32) (memSource, memOpenKind, string, error) { return b.src, memOpenOK, "fp-barrier", nil },
		readFn: func(_ time.Duration, path string) ([]byte, error) {
			switch path {
			case pathA:
				return []byte("[00:00.05]歌A第0行\n[00:03.00]歌A第1行\n"), nil
			case pathB:
				return []byte("[00:00.50]歌B第0行\n"), nil
			case pathC:
				return []byte("[00:00.50]歌C第0行\n"), nil
			case `D:\pure.lrc`:
				return []byte("[00:00.00]纯音乐，请欣赏\n"), nil
			case cachePath: // 降级到磁盘模式后的候选（fakeDeps 默认的 cacheCand）
				return []byte(testLRC), nil
			}
			return nil, fs.ErrNotExist
		},
	}
	return b
}

// barrierTimeoutLog 是屏障满 memBarrierMax 撤掉时打的 Detail。
const barrierTimeoutLog = "KuGou lyric manager still matches the previous song %dms after the song change; proceeding with its current state"

func TestMemSwitchBarrierHolds(t *testing.T) {
	// 原样即排障时的复现；复位后即 12-03 实测的形态（酷狗先复位、后换 CLyric；修订前比对 12 项，复位之后即与屏障失配）。
	t.Run("酷狗晚换CLyric时不以新hash发出上一首歌词", func(t *testing.T) {
		for _, fm := range lmForms {
			for _, lag := range []time.Duration{30 * time.Millisecond, 100 * time.Millisecond, 180 * time.Millisecond, 220 * time.Millisecond} {
				t.Run(fm.name+"_晚"+lag.String(), func(t *testing.T) {
					b := newBarrierFixture()
					runReader(t, b.f, func(t *testing.T, r *Reader) {
						r.SetHash(b.hashA)
						wantKind(t, latest(t, r), b.hashA, KindFound)

						t0 := time.Now()
						stop := collectResults(r, t0)
						b.src.set(onSong(fm.of(b.songA), 2, b.hashB), memStatusOK)
						r.SetHash(b.hashB)
						time.Sleep(lag)
						b.src.set(b.songB, memStatusOK)
						time.Sleep(600*time.Millisecond - lag)
						got := stop()

						wantNoText(t, got, b.hashB, "歌A")
						wantNoneBefore(t, got, b.hashB, lag)
						first := firstOf(t, got, b.hashB)
						if first.res.Kind != KindFound || firstLine(first.res) != "歌B第0行" || first.at > lag+memFastRetry+memSettleDelay+5*time.Millisecond {
							t.Fatalf("B 的第一条结果 %v %+v，want 不晚于 %v 的歌B第0行", first.at, first.res, lag+memFastRetry+memSettleDelay+5*time.Millisecond)
						}
					})
				})
			}
		}
	})

	t.Run("复位分两拍到来", func(t *testing.T) {
		b := newBarrierFixture()
		// 构造：A 的两个标志都置位，复位那一拍二者都清零，比对误纳入其中任一个都在这一拍失配。
		a := b.songA
		a.NoLyricFound = true
		b.src.set(a, memStatusOK)
		runReader(t, b.f, func(t *testing.T, r *Reader) {
			r.SetHash(b.hashA)
			wantKind(t, latest(t, r), b.hashA, KindFound)

			// 首拍 A 原样，50ms 后才复位，150ms 换为 B 的状态。
			stop := collectResults(r, time.Now())
			b.src.set(onSong(a, 2, b.hashB), memStatusOK)
			r.SetHash(b.hashB)
			time.Sleep(50 * time.Millisecond)
			b.src.set(onSong(resetOf(a), 2, b.hashB), memStatusOK)
			time.Sleep(100 * time.Millisecond)
			b.src.set(b.songB, memStatusOK)
			time.Sleep(300 * time.Millisecond)
			got := stop()

			wantNoText(t, got, b.hashB, "歌A")
			wantNoneBefore(t, got, b.hashB, 150*time.Millisecond)
			if first := firstOf(t, got, b.hashB); first.res.Kind != KindFound || firstLine(first.res) != "歌B第0行" {
				t.Fatalf("B 的第一条结果 %v %+v，want 歌B第0行", first.at, first.res)
			}
		})
	})

	t.Run("8项相同而TaskID非0且小于屏障值仍拦住", func(t *testing.T) {
		// 构造：TaskID 判据是单向的，且屏障记的是上一首的 TaskID（若与 0 比较，3 会被当作新歌已起搜词）。
		b := newBarrierFixture()
		a := b.songA
		a.TaskID = 5
		b.src.set(a, memStatusOK)
		runReader(t, b.f, func(t *testing.T, r *Reader) {
			r.SetHash(b.hashA)
			wantKind(t, latest(t, r), b.hashA, KindFound)

			gap := onSong(a, 2, b.hashB)
			gap.TaskID = 3
			stop := collectResults(r, time.Now())
			b.src.set(gap, memStatusOK)
			r.SetHash(b.hashB)
			time.Sleep(memBarrierMax + 200*time.Millisecond)
			got := stop()

			wantNoneBefore(t, got, b.hashB, memBarrierMax)
			if first := firstOf(t, got, b.hashB); first.at < memBarrierMax+memSettleDelay {
				t.Fatalf("B 的第一条结果 %v %+v，want 屏障满 %v 之后才放行", first.at, first.res, memBarrierMax)
			}
		})
	})

	t.Run("停止后放另一首", func(t *testing.T) {
		b := newBarrierFixture()
		runReader(t, b.f, func(t *testing.T, r *Reader) {
			r.SetHash(b.hashA)
			wantKind(t, latest(t, r), b.hashA, KindFound)

			// 停止（#258 清空）期间 Overlay 未激活、快照未就绪；酷狗停止时同样复位歌词管理器。2s 后放 B：Overlay 为 B、
			// 歌词管理器为复位后的 A，150ms 后换为 B 的状态。
			b.src.set(memSnapshot{}, memStatusNotReady)
			time.Sleep(2 * time.Second)
			stop := collectResults(r, time.Now())
			b.src.set(onSong(resetOf(b.songA), 2, b.hashB), memStatusOK)
			r.SetHash(b.hashB)
			time.Sleep(150 * time.Millisecond)
			b.src.set(b.songB, memStatusOK)
			time.Sleep(300 * time.Millisecond)
			got := stop()

			wantNoText(t, got, b.hashB, "歌A")
			wantNoneBefore(t, got, b.hashB, 150*time.Millisecond)
			if first := firstOf(t, got, b.hashB); first.res.Kind != KindFound || firstLine(first.res) != "歌B第0行" {
				t.Fatalf("B 的第一条结果 %v %+v，want 歌B第0行", first.at, first.res)
			}
		})
	})

	t.Run("仅偏移不同仍拦住", func(t *testing.T) {
		b := newBarrierFixture()
		runReader(t, b.f, func(t *testing.T, r *Reader) {
			r.SetHash(b.hashA)
			wantKind(t, latest(t, r), b.hashA, KindFound)

			// 上一首最后一次采样之后调过快慢：两项偏移都变了，歌词管理器其余各项不变。
			gap := onSong(b.songA, 2, b.hashB)
			gap.LyricOffsetMs, gap.ManualOffsetMs = 1500, -500
			stop := collectResults(r, time.Now())
			b.src.set(gap, memStatusOK)
			r.SetHash(b.hashB)
			time.Sleep(100 * time.Millisecond)
			b.src.set(b.songB, memStatusOK)
			time.Sleep(300 * time.Millisecond)
			got := stop()

			wantNoneBefore(t, got, b.hashB, 100*time.Millisecond)
			if first := firstOf(t, got, b.hashB); first.res.Kind != KindFound || firstLine(first.res) != "歌B第0行" {
				t.Fatalf("B 的第一条结果 %v %+v，want 歌B第0行", first.at, first.res)
			}
		})
	})

	// 上一首为取消关联、无词或纯音乐时，其状态在新 hash 下原样或复位之后（取消关联一例另把 IsUserUnassociated 一并清零，
	// 复位是否清它未核实）都不得以新 hash 发出。取消关联且 CLyric 为空的不设屏障，见反例。
	t.Run("上一首状态期间不发新hash的取消关联无词或提示语", func(t *testing.T) {
		cases := []struct {
			name  string
			prev  func(memSnapshot) memSnapshot
			wantA func(t *testing.T, res Result)
		}{
			// 播放中被右键取消关联：CLyric 与文件原样保留。
			{"右键菜单取消关联_CLyric有词", func(s memSnapshot) memSnapshot {
				s.IsUserUnassociated, s.AssocPath = true, "用户取消关联"
				return s
			}, func(t *testing.T, res Result) { wantKind(t, res, hex32("aa", 1), KindUnassociated) }},
			{"酷狗无词", func(s memSnapshot) memSnapshot {
				s.LyricFilePath, s.VecBegin, s.VecEnd, s.NoLyricFound = "", 0, 0, true
				return s
			}, func(t *testing.T, res Result) {
				if res.Kind != KindNone || !res.MemoryNoLyric {
					t.Fatalf("A 的结果 %+v，want KindNone 且 MemoryNoLyric", res)
				}
			}},
			{"纯音乐提示文件", func(s memSnapshot) memSnapshot {
				s.LyricFilePath, s.KrcID = `D:\pure.lrc`, 0
				return s
			}, func(t *testing.T, res Result) {
				if res.Kind != KindFound || firstLine(res) != "纯音乐，请欣赏" {
					t.Fatalf("A 的结果 %+v，want 只含提示语的 KindFound", res)
				}
			}},
		}
		for _, tc := range cases {
			for _, fm := range lmForms {
				t.Run(tc.name+"_"+fm.name, func(t *testing.T) {
					b := newBarrierFixture()
					a := tc.prev(b.songA)
					b.src.set(a, memStatusOK)
					runReader(t, b.f, func(t *testing.T, r *Reader) {
						r.SetHash(b.hashA)
						tc.wantA(t, latest(t, r))

						gap := fm.of(a)
						if fm.name == "复位后" {
							gap.IsUserUnassociated = false
						}
						stop := collectResults(r, time.Now())
						b.src.set(onSong(gap, 2, b.hashB), memStatusOK)
						r.SetHash(b.hashB)
						time.Sleep(100 * time.Millisecond)
						b.src.set(b.songB, memStatusOK)
						time.Sleep(300 * time.Millisecond)
						got := stop()

						wantNoneBefore(t, got, b.hashB, 100*time.Millisecond)
						if first := firstOf(t, got, b.hashB); first.res.Kind != KindFound || firstLine(first.res) != "歌B第0行" {
							t.Fatalf("B 的第一条结果 %v %+v，want 歌B第0行", first.at, first.res)
						}
					})
				})
			}
		}
	})

	for _, fm := range lmForms {
		t.Run("快速连切_未读到B的快照即切C_"+fm.name, func(t *testing.T) {
			b := newBarrierFixture()
			runReader(t, b.f, func(t *testing.T, r *Reader) {
				r.SetHash(b.hashA)
				wantKind(t, latest(t, r), b.hashA, KindFound)

				// 写入 B 时 Overlay 仍为 A：B 过不了第一关，没有屏障候选，已有屏障（A 的状态）保留。
				stop := collectResults(r, time.Now())
				b.src.set(fm.of(b.songA), memStatusOK)
				r.SetHash(b.hashB)
				time.Sleep(20 * time.Millisecond)
				b.src.set(onSong(fm.of(b.songA), 3, b.hashC), memStatusOK)
				r.SetHash(b.hashC)
				switched := 20 * time.Millisecond
				time.Sleep(100 * time.Millisecond)
				b.src.set(b.songC, memStatusOK)
				time.Sleep(300 * time.Millisecond)
				got := stop()

				wantNoneBefore(t, got, b.hashB, time.Hour)
				wantNoText(t, got, b.hashC, "歌A")
				wantNoneBefore(t, got, b.hashC, switched+100*time.Millisecond)
				if first := firstOf(t, got, b.hashC); first.res.Kind != KindFound || firstLine(first.res) != "歌C第0行" {
					t.Fatalf("C 的第一条结果 %v %+v，want 歌C第0行", first.at, first.res)
				}
			})
		})

		t.Run("快速连切_B被屏障拦下时切C_"+fm.name, func(t *testing.T) {
			b := newBarrierFixture()
			runReader(t, b.f, func(t *testing.T, r *Reader) {
				r.SetHash(b.hashA)
				wantKind(t, latest(t, r), b.hashA, KindFound)

				// B 期间歌词管理器始终为 A（原样或复位后）：屏障候选即这一形，复位后时其 TaskID 为 0。
				stop := collectResults(r, time.Now())
				b.src.set(onSong(fm.of(b.songA), 2, b.hashB), memStatusOK)
				r.SetHash(b.hashB)
				time.Sleep(200 * time.Millisecond)
				b.src.set(onSong(fm.of(b.songA), 3, b.hashC), memStatusOK)
				r.SetHash(b.hashC)
				time.Sleep(100 * time.Millisecond)
				b.src.set(b.songC, memStatusOK)
				time.Sleep(300 * time.Millisecond)
				got := stop()

				wantNoneBefore(t, got, b.hashB, time.Hour)
				wantNoText(t, got, b.hashC, "歌A")
				wantNoneBefore(t, got, b.hashC, 300*time.Millisecond)
				if first := firstOf(t, got, b.hashC); first.res.Kind != KindFound || firstLine(first.res) != "歌C第0行" {
					t.Fatalf("C 的第一条结果 %v %+v，want 歌C第0行", first.at, first.res)
				}
			})
		})

		t.Run("A到B未稳即切C_"+fm.name, func(t *testing.T) {
			b := newBarrierFixture()
			runReader(t, b.f, func(t *testing.T, r *Reader) {
				r.SetHash(b.hashA)
				wantKind(t, latest(t, r), b.hashA, KindFound)

				// B 首拍即为 B 的新状态：撤掉屏障、进入稳定窗口；10ms 后 Overlay 已切至 C，歌词管理器仍为 B（原样或复位后）。
				stop := collectResults(r, time.Now())
				b.src.set(b.songB, memStatusOK)
				r.SetHash(b.hashB)
				time.Sleep(10 * time.Millisecond)
				b.src.set(onSong(fm.of(b.songB), 3, b.hashC), memStatusOK)
				r.SetHash(b.hashC)
				time.Sleep(100 * time.Millisecond)
				b.src.set(b.songC, memStatusOK)
				switched := 110 * time.Millisecond
				time.Sleep(300 * time.Millisecond)
				got := stop()

				wantNoText(t, got, b.hashC, "歌B")
				wantNoneBefore(t, got, b.hashC, switched)
				first := firstOf(t, got, b.hashC)
				if first.res.Kind != KindFound || firstLine(first.res) != "歌C第0行" || first.at > switched+memFastRetry+memSettleDelay+5*time.Millisecond {
					t.Fatalf("C 的第一条结果 %v %+v，want 不晚于 %v 的歌C第0行", first.at, first.res, switched+memFastRetry+memSettleDelay+5*time.Millisecond)
				}
			})
		})
	}

	t.Run("上限_状态保持满memBarrierMax后退回现行做法", func(t *testing.T) {
		b := newBarrierFixture()
		var got []timedResult
		out := captureLog(t, func() {
			runReader(t, b.f, func(t *testing.T, r *Reader) {
				r.SetHash(b.hashA)
				wantKind(t, latest(t, r), b.hashA, KindFound)

				stop := collectResults(r, time.Now())
				b.src.set(onSong(b.songA, 2, b.hashB), memStatusOK)
				r.SetHash(b.hashB)
				time.Sleep(1500 * time.Millisecond)
				b.src.set(b.songB, memStatusOK)
				time.Sleep(400 * time.Millisecond)
				got = stop()
			})
		})

		wantNoneBefore(t, got, b.hashB, memBarrierMax)
		first := firstOf(t, got, b.hashB)
		if first.res.Kind != KindFound || firstLine(first.res) != "歌A第0行" ||
			first.at < memBarrierMax+memSettleDelay || first.at > memBarrierMax+memFastRetry+memSettleDelay {
			t.Fatalf("B 的第一条结果 %v %+v，want 屏障满 %v 后按现行做法发出歌A第0行", first.at, first.res, memBarrierMax)
		}
		var fixed *timedResult
		for i, g := range got {
			if g.res.Hash == b.hashB && firstLine(g.res) == "歌B第0行" {
				fixed = &got[i]
				break
			}
		}
		if fixed == nil || fixed.at > 1500*time.Millisecond+memPollEvery {
			t.Fatalf("换为 B 的 CLyric 后的更正 %+v，want 不晚于 %v；全部记录 %+v", fixed, 1500*time.Millisecond+memPollEvery, got)
		}
		if n := countLog(out, barrierTimeoutLog); n != 1 {
			t.Fatalf("屏障超时 Detail %d 条，want 1：\n%s", n, out)
		}
	})

	t.Run("第一关不过时不计时", func(t *testing.T) {
		b := newBarrierFixture()
		runReader(t, b.f, func(t *testing.T, r *Reader) {
			r.SetHash(b.hashA)
			wantKind(t, latest(t, r), b.hashA, KindFound)

			// 写入 B 之后 300ms 内 Overlay 仍为 A 的 hash，此后 Overlay 为 B、歌词管理器仍为 A。
			stop := collectResults(r, time.Now())
			r.SetHash(b.hashB)
			time.Sleep(300 * time.Millisecond)
			b.src.set(onSong(b.songA, 2, b.hashB), memStatusOK)
			time.Sleep(1200 * time.Millisecond)
			got := stop()

			wantNoneBefore(t, got, b.hashB, 300*time.Millisecond+memBarrierMax)
			first := firstOf(t, got, b.hashB)
			if first.at > 300*time.Millisecond+memFastRetry+memBarrierMax+memSettleDelay {
				t.Fatalf("B 的第一条结果 %v %+v，want 自第一关通过起满 %v 后放行", first.at, first.res, memBarrierMax)
			}
		})
	})
}

// wantSettleRelease 断言 hash 的第一条结果恰在第二关 memSettleDelay 时发出：之前没有，到时有一条。调用之前须已写入 hash。
func wantSettleRelease(t *testing.T, r *Reader, hash string, kind Kind, text string) {
	t.Helper()
	time.Sleep(memSettleDelay - time.Millisecond)
	noResult(t, r)
	time.Sleep(time.Millisecond)
	res := latest(t, r)
	wantKind(t, res, hash, kind)
	if text != "" && firstLine(res) != text {
		t.Fatalf("结果 %+v，want 首行 %s", res, text)
	}
}

func TestMemSwitchBarrierCounterexamples(t *testing.T) {
	t.Run("歌词管理器与上一首只差一项时按原节奏放行", func(t *testing.T) {
		cases := []struct {
			name   string
			change func(*memSnapshot)
			text   string
		}{
			// 加载同一份 .krc 的同名伴唱：只有 CLyricPtr 不同。
			{"只有CLyricPtr不同", func(s *memSnapshot) { s.CLyricPtr = 0x20000 }, "歌A第0行"},
			{"CLyricPtr复用而TaskID大于屏障值", func(s *memSnapshot) { s.TaskID = 2 }, "歌A第0行"},
			{"CLyricPtr复用而路径不同", func(s *memSnapshot) { s.LyricFilePath = `D:\Lyrics\B.lrc` }, "歌B第0行"},
			{"CLyricPtr复用而行向量不同", func(s *memSnapshot) { s.VecBegin, s.VecEnd = 0x90000, 0x90200 }, "歌A第0行"},
			{"CLyricPtr复用而KrcID不同", func(s *memSnapshot) { s.KrcID = 222 }, "歌A第0行"},
			{"CLyricPtr复用而AssocPath不同", func(s *memSnapshot) { s.AssocPath = `D:\Lyrics\A.lrc` }, "歌A第0行"},
			{"CLyricPtr复用而FormatType不同", func(s *memSnapshot) { s.FormatType = 2 }, "歌A第0行"},
			{"歌词管理器单例重建", func(s *memSnapshot) { s.ImplPtr = 0x71000 }, "歌A第0行"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				b := newBarrierFixture()
				runReader(t, b.f, func(t *testing.T, r *Reader) {
					r.SetHash(b.hashA)
					wantKind(t, latest(t, r), b.hashA, KindFound)
					next := onSong(b.songA, 2, b.hashB)
					tc.change(&next)
					b.src.set(next, memStatusOK)
					r.SetHash(b.hashB)
					wantSettleRelease(t, r, b.hashB, KindFound, tc.text)
				})
			})
		}
	})

	t.Run("两首都是空CLyric且地址复用_TaskID写入后放行", func(t *testing.T) {
		b := newBarrierFixture()
		// A 搜词完成、无词：空 CLyric（路径、KrcID 为空，行向量相同）。B 的 OnSongChanged 复用 A 的 CLyric 地址，8 项与 A
		// 全同；60ms 时 LocalCheckTask 写入大于屏障值的 TaskID，110ms 时 B 搜词完成、无词。
		a := b.songA
		a.LyricFilePath, a.VecBegin, a.VecEnd, a.KrcID = "", 0, 0, 0
		a.TaskID, a.NoLyricFound = 7, true
		b.src.set(a, memStatusOK)
		runReader(t, b.f, func(t *testing.T, r *Reader) {
			r.SetHash(b.hashA)
			if res := latest(t, r); res.Kind != KindNone || !res.MemoryNoLyric {
				t.Fatalf("A 的结果 %+v，want KindNone 且 MemoryNoLyric", res)
			}

			stop := collectResults(r, time.Now())
			b.src.set(onSong(resetOf(a), 2, b.hashB), memStatusOK)
			r.SetHash(b.hashB)
			time.Sleep(60 * time.Millisecond)
			searching := onSong(resetOf(a), 2, b.hashB)
			searching.TaskID = 8
			b.src.set(searching, memStatusOK)
			time.Sleep(50 * time.Millisecond)
			noLyric := searching
			noLyric.SearchDone, noLyric.NoLyricFound = true, true
			b.src.set(noLyric, memStatusOK)
			time.Sleep(400 * time.Millisecond)
			got := stop()

			first := firstOf(t, got, b.hashB)
			if limit := 110*time.Millisecond + memFastRetry + memSettleDelay + 5*time.Millisecond; first.res.Kind != KindNone || !first.res.MemoryNoLyric || first.at > limit {
				t.Fatalf("B 的第一条结果 %v %+v，want 不晚于 %v 的 KindNone 且 MemoryNoLyric（TaskID 写入后即撤掉屏障）", first.at, first.res, limit)
			}
		})
	})

	// 上一首取消关联且 CLyric 为空：不设屏障（设计 §6.3 第 2 条设计审 c1），新 hash 下的上一首状态（原样或复位后）在第二关
	// memSettleDelay 后以新 hash 发出 KindUnassociated，B 的状态到来后下一拍发出 B 的结果。
	for _, fm := range lmForms {
		t.Run("上一首取消关联且CLyric为空不设屏障_"+fm.name, func(t *testing.T) {
			b := newBarrierFixture()
			a := unassocEmptyOf(b.songA)
			b.src.set(a, memStatusOK)
			runReader(t, b.f, func(t *testing.T, r *Reader) {
				r.SetHash(b.hashA)
				wantKind(t, latest(t, r), b.hashA, KindUnassociated)
				b.src.set(onSong(fm.of(a), 2, b.hashB), memStatusOK)
				r.SetHash(b.hashB)
				wantSettleRelease(t, r, b.hashB, KindUnassociated, "")
				time.Sleep(100*time.Millisecond - memSettleDelay)
				b.src.set(b.songB, memStatusOK)
				time.Sleep(memPollEvery)
				res := latest(t, r)
				wantKind(t, res, b.hashB, KindFound)
				if firstLine(res) != "歌B第0行" {
					t.Fatalf("B 的状态到来后的结果 %+v，want 歌B第0行", res)
				}
			})
		})
	}

	// 设计审 c1 反例：A 为搜词完成后的空 CLyric、被右键取消关联；B 未及采到即切 C；C 为取消关联重播，复用 A 的 CLyric
	// 地址，8 项与 A 相同、TaskID 为复位的 0（走 CheckSongUnassoc 不写 TaskID）。设了屏障就会拦满 memBarrierMax。
	t.Run("设计审c1反例_取消关联重播复用上一首地址", func(t *testing.T) {
		b := newBarrierFixture()
		a := unassocEmptyOf(b.songA)
		a.TaskID = 7
		b.src.set(a, memStatusOK)
		runReader(t, b.f, func(t *testing.T, r *Reader) {
			r.SetHash(b.hashA)
			wantKind(t, latest(t, r), b.hashA, KindUnassociated)
			// 写入 B 时 Overlay 仍为 A：B 过不了第一关。
			r.SetHash(b.hashB)
			time.Sleep(20 * time.Millisecond)
			noResult(t, r)
			b.src.set(onSong(resetOf(a), 3, b.hashC), memStatusOK)
			r.SetHash(b.hashC)
			wantSettleRelease(t, r, b.hashC, KindUnassociated, "")
		})
	})

	// 复位若连 +0x92（IsUserUnassociated）一并清掉，取消关联仍由 AssocPath 带着：候选是这一形时同样不设屏障。
	t.Run("复位清0x92之后再切", func(t *testing.T) {
		b := newBarrierFixture()
		a := unassocEmptyOf(b.songA)
		a.TaskID = 7
		b.src.set(a, memStatusOK)
		runReader(t, b.f, func(t *testing.T, r *Reader) {
			r.SetHash(b.hashA)
			wantKind(t, latest(t, r), b.hashA, KindUnassociated)

			cleared := resetOf(a)
			cleared.IsUserUnassociated = false
			b.src.set(onSong(cleared, 2, b.hashB), memStatusOK)
			r.SetHash(b.hashB)
			time.Sleep(100 * time.Millisecond)
			wantKind(t, latest(t, r), b.hashB, KindUnassociated)

			b.src.set(onSong(resetOf(a), 3, b.hashC), memStatusOK)
			r.SetHash(b.hashC)
			wantSettleRelease(t, r, b.hashC, KindUnassociated, "")
		})
	})

	t.Run("会话第一首不设屏障", func(t *testing.T) {
		b := newBarrierFixture()
		runReader(t, b.f, func(t *testing.T, r *Reader) {
			r.SetHash(b.hashA)
			res := latest(t, r)
			wantKind(t, res, b.hashA, KindFound)
			if firstLine(res) != "歌A第0行" {
				t.Fatalf("第一首结果 %+v，want 歌A第0行", res)
			}
		})
	})

	// 进程退出后重开的第一首：新进程里的歌词管理器恰好与旧屏障的 8 项与 TaskID 完全相同，不得被拦。
	processGoneCase := func(t *testing.T, newPID uint32) {
		b := newBarrierFixture()
		var mu sync.Mutex
		pid := okConfirmed.PID
		src2 := &stubMemSource{pid: newPID, snap: onSong(b.songA, 2, b.hashB), status: memStatusOK}
		b.f.confirmFn = func(int) (watchdog.Confirmed, error) {
			mu.Lock()
			defer mu.Unlock()
			c := okConfirmed
			c.PID = pid
			return c, nil
		}
		b.f.openMemFn = func(p uint32) (memSource, memOpenKind, string, error) {
			mu.Lock()
			defer mu.Unlock()
			if b.src.isClosed() {
				return src2, memOpenOK, "fp-new", nil
			}
			return b.src, memOpenOK, "fp-old", nil
		}
		runReader(t, b.f, func(t *testing.T, r *Reader) {
			r.SetHash(b.hashA)
			wantKind(t, latest(t, r), b.hashA, KindFound)

			mu.Lock()
			pid = newPID
			mu.Unlock()
			b.src.set(memSnapshot{}, memStatusProcessGone)
			time.Sleep(memPollEvery)
			synctest.Wait()
			if !b.src.isClosed() {
				t.Fatal("进程退出后旧 memSource 未关闭")
			}
			r.SetHash(b.hashB)
			wantSettleRelease(t, r, b.hashB, KindFound, "歌A第0行")
		})
	}
	t.Run("进程退出后同PID重开的第一首", func(t *testing.T) { processGoneCase(t, okConfirmed.PID) })
	t.Run("进程退出后PID变更的第一首", func(t *testing.T) { processGoneCase(t, okConfirmed.PID+1) })

	t.Run("虚表降级后的磁盘模式照常发结果", func(t *testing.T) {
		b := newBarrierFixture()
		runReader(t, b.f, func(t *testing.T, r *Reader) {
			r.SetHash(b.hashA)
			wantKind(t, latest(t, r), b.hashA, KindFound)
			b.src.set(memSnapshot{}, memStatusBadVtable)
			time.Sleep(memPollEvery + 2*memFastRetry)
			res := latest(t, r)
			wantKind(t, res, b.hashA, KindFound)
			if !b.src.isClosed() || res.FromMemory {
				t.Fatalf("连续 3 次虚表失配后 closed=%v、结果 %+v，want 已降级为磁盘模式", b.src.isClosed(), res)
			}
			r.SetHash(b.hashB)
			res = latest(t, r)
			wantKind(t, res, b.hashB, KindFound)
			if res.FromMemory {
				t.Fatalf("降级后 B 的结果 %+v，want 磁盘模式的结果", res)
			}
		})
	})

	t.Run("A到B再切回A", func(t *testing.T) {
		b := newBarrierFixture()
		runReader(t, b.f, func(t *testing.T, r *Reader) {
			r.SetHash(b.hashA)
			wantKind(t, latest(t, r), b.hashA, KindFound)
			b.src.set(b.songB, memStatusOK)
			r.SetHash(b.hashB)
			wantSettleRelease(t, r, b.hashB, KindFound, "歌B第0行")
			// 切回 A，歌词管理器恰为 A 原先的状态：屏障是 B 的，不同即放行。
			b.src.set(b.songA, memStatusOK)
			r.SetHash(b.hashA)
			wantSettleRelease(t, r, b.hashA, KindFound, "歌A第0行")
		})
	})

	t.Run("屏障撤掉后状态回到屏障值", func(t *testing.T) {
		b := newBarrierFixture()
		runReader(t, b.f, func(t *testing.T, r *Reader) {
			r.SetHash(b.hashA)
			wantKind(t, latest(t, r), b.hashA, KindFound)

			// B 首拍与屏障不同，屏障撤掉；稳定窗口内状态回到 A 的 8 项与 TaskID，不再比对屏障，按第二关重新计稳定窗口。
			b.src.set(b.songB, memStatusOK)
			r.SetHash(b.hashB)
			time.Sleep(10 * time.Millisecond)
			b.src.set(onSong(b.songA, 2, b.hashB), memStatusOK)
			time.Sleep(2*memSettleDelay - 10*time.Millisecond - time.Millisecond)
			noResult(t, r)
			time.Sleep(time.Millisecond)
			res := latest(t, r)
			wantKind(t, res, b.hashB, KindFound)
			if firstLine(res) != "歌A第0行" {
				t.Fatalf("回到屏障值后的结果 %+v，want 歌A第0行", res)
			}

			// 播放中先换为 B 的状态，再回到屏障值：都按常规轮询跟随。
			b.src.set(b.songB, memStatusOK)
			time.Sleep(memPollEvery)
			if res := latest(t, r); firstLine(res) != "歌B第0行" {
				t.Fatalf("播放中换词结果 %+v，want 歌B第0行", res)
			}
			b.src.set(onSong(b.songA, 2, b.hashB), memStatusOK)
			time.Sleep(memPollEvery)
			if res := latest(t, r); firstLine(res) != "歌A第0行" {
				t.Fatalf("播放中回到屏障值的结果 %+v，want 歌A第0行", res)
			}
		})
	})

	t.Run("上一首从未过第一关且没有已有屏障", func(t *testing.T) {
		b := newBarrierFixture()
		b.src.set(memSnapshot{}, memStatusTorn)
		runReader(t, b.f, func(t *testing.T, r *Reader) {
			r.SetHash(b.hashA)
			time.Sleep(100 * time.Millisecond)
			noResult(t, r)
			b.src.set(b.songB, memStatusOK)
			r.SetHash(b.hashB)
			wantSettleRelease(t, r, b.hashB, KindFound, "歌B第0行")
		})
	})
}
