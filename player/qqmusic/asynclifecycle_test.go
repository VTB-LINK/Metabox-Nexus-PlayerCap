package qqmusic

// 本文件只测会话结束时在飞的取词与取封面尝试（#220，doc/design/qqmusic-async-fetch-220-design.md §6.1「取消」、§6.2；§7.4 的
// S15、S16）：经 Start 跑真 runSession，含外层的重连与 Stop。做法同 startstatus_test.go：connectQQMusic、qqProcessRunning 换成
// 桩，会话的内存读数经 QQMusicMem 的离线钩子给出，不起读取者（assocReaders 占位）；取词、取封面经 stubFetch 换成按 songid 区分
// 歌 A（100）、歌 B（200）的桩，封面图下载换成 realQQCoverOps 的桩。泡结束即证泡内的 goroutine 都已退出：在飞的尝试没有随会话
// 取消、一直挂着时，synctest 报泡内死锁。
//
// 轮询间隔 50 ms（New(0, 50)），读数随墙钟前进；时刻为泡内自首次连上起的假时钟。

import (
	"errors"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"Metabox-Nexus-PlayerCap/player"
)

const (
	lifeSidA, lifeSidB = 100, 200
	lifeCoverA         = "https://y.gtimg.cn/music/photo_new/T002R800x800M000LifeA.jpg"
	lifeCoverB         = "https://y.gtimg.cn/music/photo_new/T002R800x800M000LifeB.jpg"
)

var errLifeLyric = errors.New("取词失败")

// lifeCall 是桩收到的一次请求：所查 songid、发起与返回的时刻、返回时 ctx 是否已取消。
type lifeCall struct {
	sid      uint32
	at, end  time.Duration
	canceled bool
}

// lifeStub 记下取词请求与封面图下载（桩在尝试与下载的 goroutine 里调用，记录加锁）。t0 是泡内的起点。
type lifeStub struct {
	mu  sync.Mutex
	t0  time.Time
	lrc []lifeCall
	dl  []lifeCall // sid 为 0；at、end 为下载的起止
	url []string
}

func (s *lifeStub) since() time.Duration { return time.Since(s.t0) }

func (s *lifeStub) calls() (lrc, dl []lifeCall, url []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]lifeCall(nil), s.lrc...), append([]lifeCall(nil), s.dl...), append([]string(nil), s.url...)
}

// install 换上取词、取封面与封面图下载的桩，用例结束时还原。A 的取词按 blockA 为真即阻塞到 ctx 取消，否则失败；B 的取词返回
// 两行。取封面按 songid 给 lifeCoverA、lifeCoverB。取词与取封面都在发起之后 1 ns 交出（stubDelay(0)，见 sessionreplay_test.go
// 文件头「时间」），结果确定地在发起之后的下一拍落地。下载 lifeCoverA 耗时 dlA，lifeCoverB 立即完成。
func (s *lifeStub) install(t *testing.T, blockA bool, dlA time.Duration) {
	t.Helper()
	stubFetch(t, func(c fetchCall) ([]lyricLine, string, string, error) {
		call := lifeCall{sid: c.sid, at: s.since()}
		time.Sleep(stubDelay(0))
		var lines []lyricLine
		var err error
		switch {
		case c.sid == lifeSidB:
			lines = linesAt(0.5, 3)
		case blockA:
			<-c.ctx.Done()
			err = c.ctx.Err()
		default:
			err = errLifeLyric
		}
		call.end, call.canceled = s.since(), c.ctx.Err() != nil
		s.mu.Lock()
		s.lrc = append(s.lrc, call)
		s.mu.Unlock()
		return lines, "", "", err
	}, func(c fetchCall) (string, songDetail) {
		time.Sleep(stubDelay(0))
		if c.sid == lifeSidB {
			return lifeCoverB, songDetail{}
		}
		return lifeCoverA, songDetail{}
	})
	orig := realQQCoverOps
	t.Cleanup(func() { realQQCoverOps = orig })
	realQQCoverOps = qqCoverOps{downloadWithOutcome: func(u string) (string, player.CoverOutcome) {
		call := lifeCall{at: s.since()}
		img := "IMG_B"
		if u == lifeCoverA {
			time.Sleep(dlA)
			img = "IMG_A"
		}
		call.end = s.since()
		s.mu.Lock()
		s.dl, s.url = append(s.dl, call), append(s.url, u)
		s.mu.Unlock()
		return img, player.CoverOutcome{Action: player.CoverActionResized800}
	}}
}

// mem 是一首歌的会话：歌名 name、歌手 S、songid sid、时长 200 s，进度随墙钟前进；valid 为假即会话结束（CheckValid 失败）。
// FindCookie 换成空串的桩，不扫内存。
func (s *lifeStub) mem(name string, sid uint32, valid func() bool) *QQMusicMem {
	start := s.since()
	return &QQMusicMem{pid: 7001, version: "22.82",
		checkValidFn: valid,
		readMetaFn: func() (*SongMetadata, error) {
			return &SongMetadata{Name: name, Singer: "S", SongID: sid, DurationMs: 200000,
				ProgressMs: uint32((s.since() - start).Milliseconds())}, nil
		},
		findCookieFn: func() string { return "" },
	}
}

// TestRunSessionReconnectCancelsAttempt 是 S15（设计 §6.1「取消」、§6.10 #229「会话结束 InvalidateSongGen」）：0 ms 连上，
// 50 ms 那一拍认领 A（songid 100）并发起认领尝试；500 ms 起 CheckValid 失败而进程仍在运行，会话结束（Start 作废歌曲代次、
// 发 clear_song_data）；2 s 之后重连，认领 B（取词成功）。
//   - a 尝试在飞：A 的取词阻塞到 ctx 取消。会话结束即取消：请求恰一次、在会话结束的那一拍（500 ms）返回且已取消，A 不再取
//     封面；泡正常结束（旧尝试的 goroutine 已退出）。
//   - b 下载在飞：A 的取词失败、取封面给地址（都在发起之后 1 ns 交出），100 ms 那一拍封面结果落地即起下载，下载挂 3 s
//     （规定值，返回时 B 已认领）或 1 s（补充，返回在会话结束之后、重连之前，只有 InvalidateSongGen 拦得住它）。下载照常
//     返回，但全程没有带 A 的图的 song_info_update；会话结束之后没有 A 的 song_info_update。
//
// 两例：新会话只有 B 的事件（歌名、标题都是 B），B 的歌词在认领之后的下一拍落地两行；没有带行的 A 的 all_lyrics。
// 反例：A 的认领拍照常宣告（status_update、song_info_update、空的 all_lyrics），说明会话确实认领了 A。
//
// 变异自证（隔离副本实测，逐个测试函数跑）：
//   - fetchjobs.go 的 start 里尝试的 ctx 改由 context.Background() 派生（不随会话 ctx 取消）：a 的取词一直挂着，泡内死锁，本例与
//     S16 红；S2a、S2b、J7（TestFetchJobsParentCancelExits）与 TestReplayReleaseNotBlockedByFill 同红；源码门禁无一同报。
//   - qqmusic.go 里 runSession 去掉 defer cancel()：同上，本例与 S16 红；TestRunSessionFetchWiring（W2）与 TestRunSessionAssocWiring
//     同报。
//   - qqmusic.go 里 Start 不调 InvalidateSongGen：「b 下载在飞 1 s」红（A 的封面在会话结束之后、重连之前带图回写）；「3 s」一例绿：
//     A 的下载在 B 认领之后返回，B 认领时的 NewSongGen 同样拦得住。
//   - fetchjobs.go 的 stop 不调 cancel（V5）：本例与 S16 绿。会话结束走会话 ctx 的取消，不经 stop；V5 由 J4 与 S6～S9 守（设计
//     §7.6 原写「V5 → S15」不成立）。
func TestRunSessionReconnectCancelsAttempt(t *testing.T) {
	for _, c := range []struct {
		name   string
		blockA bool
		dlA    time.Duration
	}{
		{"a 取词在飞", true, 0},
		{"b 下载在飞 3 s", false, 3 * time.Second},
		{"b 下载在飞 1 s", false, time.Second},
	} {
		t.Run(c.name, func(t *testing.T) {
			st := &lifeStub{}
			st.install(t, c.blockA, c.dlA)
			r := runStartScript(t, startScript{
				until: 4 * time.Second,
				connect: func(now time.Duration) (*QQMusicMem, error) {
					if now == 0 {
						st.t0 = time.Now()
						return st.mem("A", lifeSidA, func() bool { return st.since() < 500*time.Millisecond }), nil
					}
					return st.mem("B", lifeSidB, func() bool { return true }), nil
				},
				running: func(time.Duration) bool { return true },
			})
			if len(r.connectAt) != 2 || r.connectAt[1] < 2*time.Second {
				t.Fatalf("连上的时刻 %v，期望 0 与会话结束 2 s 之后各一次", r.connectAt)
			}
			reconnect := r.connectAt[1]

			end := time.Duration(-1) // 会话结束：Start 发出的第一条 clear_song_data
			sawClaimA := false
			for _, te := range r.all {
				switch d := te.e.Data.(type) {
				case *player.SongInfo:
					if d.Name == "A" && te.at < reconnect && end < 0 {
						sawClaimA = true
					}
					if d.Name == "A" && d.CoverBase64 != "" {
						t.Errorf("%v 收到带 A 的图的 song_info_update %+v：会话结束之后的下载回写应被拦下", te.at, d)
					}
					if d.Name == "A" && end >= 0 {
						t.Errorf("%v 收到 A 的 song_info_update %+v：会话结束之后不应再有", te.at, d)
					}
				case *player.AllLyricsData:
					if d.Title == "A - S" && d.Count > 0 {
						t.Errorf("%v 收到 A 的带行 all_lyrics", te.at)
					}
				}
				if te.e.Type == player.EventClearSongData && end < 0 {
					end = te.at
				}
			}
			if !sawClaimA {
				t.Fatalf("没有 A 的认领宣告：%v", r.all)
			}
			if end < 500*time.Millisecond || end > 600*time.Millisecond {
				t.Fatalf("会话结束（第一条 clear_song_data）在 %v，期望 500～600 ms", end)
			}

			landedB := false
			for _, te := range r.all {
				if te.at < reconnect {
					continue
				}
				switch d := te.e.Data.(type) {
				case *player.SongInfo:
					if d.Name != "B" || d.Title != "B - S" {
						t.Errorf("新会话 %v 的 song_info_update %+v，期望只有 B", te.at, d)
					}
				case *player.AllLyricsData:
					if d.Title != "B - S" {
						t.Errorf("新会话 %v 的 all_lyrics 标题 %q，期望只有 B", te.at, d.Title)
					}
					landedB = landedB || d.Count == 2
				case *player.StatusInfo:
					if d.Status == "playing" && d.Detail != "B - S" {
						t.Errorf("新会话 %v 的 status_update %+v，期望只有 B", te.at, d)
					}
				}
			}
			if !landedB {
				t.Errorf("新会话没有 B 的两行 all_lyrics：%v", r.all)
			}

			lrc, dl, url := st.calls()
			var a []lifeCall
			for _, l := range lrc {
				if l.sid == lifeSidA {
					a = append(a, l)
				}
			}
			if c.blockA {
				if len(a) != 1 || a[0].at != 50*time.Millisecond || !a[0].canceled || a[0].end != 500*time.Millisecond {
					t.Errorf("A 的取词 %+v，期望恰一次：50 ms 发起、500 ms 会话结束时取消返回", a)
				}
				if len(url) != 1 || url[0] != lifeCoverB {
					t.Errorf("封面下载 %v，期望只有 B 的（A 的取词已取消，不取封面）", url)
				}
				return
			}
			iA := slices.Index(url, lifeCoverA) // 下载按返回的先后记下
			if len(url) != 2 || iA < 0 || !slices.Contains(url, lifeCoverB) {
				t.Fatalf("封面下载 %v，期望 A、B 各一次", url)
			}
			if dl[iA].at != 100*time.Millisecond || dl[iA].end != 100*time.Millisecond+c.dlA {
				t.Errorf("A 的封面下载 %+v，期望 100 ms 起、%v 返回（会话结束之后照常返回，回写被拦下）", dl[iA], 100*time.Millisecond+c.dlA)
			}
		})
	}
}

// TestRunSessionStopCancelsAttempt 是 S16（设计 §6.1「取消」）：连上后 50 ms 那一拍认领 A，认领尝试的取词阻塞到 ctx 取消；
// 500 ms 调 p.Stop()。Start 在一个轮询间隔（50 ms）之内返回；取词请求恰一次，在 Stop 那一刻返回且已取消；泡正常结束。
// 反例：Stop 之前请求一直在飞（500 ms 时尚未返回）。
//
// 变异自证（隔离副本实测）：尝试的 ctx 不由会话 ctx 派生、runSession 去掉 defer cancel()，本例红（泡内死锁），同 S15；V5 本例绿。
func TestRunSessionStopCancelsAttempt(t *testing.T) {
	st := &lifeStub{}
	st.install(t, true, 0)
	origConnect, origRunning := connectQQMusic, qqProcessRunning
	prevReaders := assocReaders.Swap(1)
	defer func() {
		connectQQMusic, qqProcessRunning = origConnect, origRunning
		assocReaders.Store(prevReaders)
	}()

	synctest.Test(t, func(t *testing.T) {
		st.t0 = time.Now()
		connectQQMusic = func() (*QQMusicMem, error) { return st.mem("A", lifeSidA, func() bool { return true }), nil }
		qqProcessRunning = func() bool { return true }
		p := New(0, 50)
		done := make(chan struct{})
		go func() { defer close(done); p.Start() }()

		time.Sleep(500 * time.Millisecond)
		synctest.Wait()
		if lrc, _, _ := st.calls(); len(lrc) != 0 {
			t.Fatalf("Stop 之前取词已返回 %+v，期望一直在飞", lrc)
		}
		stoppedAt := time.Now()
		p.Stop()
		<-done
		if elapsed := time.Since(stoppedAt); elapsed >= EffectivePollInterval(50) {
			t.Errorf("Stop() 之后 %v 才返回，期望在一个轮询间隔之内", elapsed)
		}
		synctest.Wait()
		lrc, _, _ := st.calls()
		if len(lrc) != 1 || lrc[0].sid != lifeSidA || lrc[0].at != 50*time.Millisecond || lrc[0].end != 500*time.Millisecond || !lrc[0].canceled {
			t.Errorf("取词请求 %+v，期望 A 恰一次：50 ms 发起、500 ms Stop 时取消返回", lrc)
		}
	})
}
