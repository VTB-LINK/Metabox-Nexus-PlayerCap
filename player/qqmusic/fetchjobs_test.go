package qqmusic

// 本文件只测取词与取封面的单飞异步尝试 fetchJobs（#220，设计 §6.1～§6.3、§7.2）：发起、作废与取结果（J1～J8），以及尝试
// goroutine 的形状门禁。请求经包级变量 fetchLRCFn、fetchCoverURLFn 换成桩，桩记下实参与收到的 ctx；时钟为 testing/synctest
// 泡内的假时钟，泡结束即证泡内的 goroutine 都已退出（有 goroutine 挂住时 synctest 报泡内死锁）。
// 变异在隔离副本里逐条注入、跑完即删，结果记在各用例的注释里。

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// fetchCall 是桩收到的一次请求。
type fetchCall struct {
	ctx    context.Context
	sid    uint32
	smid   string
	cookie string
	durMs  uint32
}

// fetchStub 记下取词、取封面两个桩收到的请求（桩在尝试 goroutine 里调用，记录加锁）。
type fetchStub struct {
	mu         sync.Mutex
	lrc, cover []fetchCall
}

func (s *fetchStub) calls() (lrc, cover []fetchCall) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.lrc), slices.Clone(s.cover)
}

var (
	jobLines      = []lyricLine{{Index: 0, Time: 1, Text: "第一行"}, {Index: 1, Time: 3, Text: "第二行"}}
	jobDetail     = songDetail{state: detailGot, songMid: "MidA"}
	errJob        = errors.New("取词失败")
	errJobTimeout = errors.New("请求超时")

	claimOrigin = fetchOrigin{sid: 100, smid: "MidA", name: "歌名", singer: "歌手", durMs: 200000}
	fillOrigin  = fetchOrigin{fill: true, sid: 0, smid: "MidB", name: "歌名", singer: "歌手", durMs: 180000, heapMid: true}
)

const jobCover = "https://y.gtimg.cn/music/photo_new/T002R800x800M000Album.jpg"

// stubFetch 把 fetchLRCFn、fetchCoverURLFn 换成桩，用例结束时还原。每次调用先记下，再按 lrc、cover 返回；为 nil 的一方立即
// 返回：取词为 jobLines，取封面为 jobCover 与 jobDetail。
func stubFetch(t *testing.T, lrc func(c fetchCall) ([]lyricLine, string, string, error), cover func(c fetchCall) (string, songDetail)) *fetchStub {
	t.Helper()
	s := &fetchStub{}
	origLRC, origCover := fetchLRCFn, fetchCoverURLFn
	t.Cleanup(func() { fetchLRCFn, fetchCoverURLFn = origLRC, origCover })
	fetchLRCFn = func(ctx context.Context, sid uint32, smid, cookie string, durMs uint32) ([]lyricLine, string, string, error) {
		c := fetchCall{ctx: ctx, sid: sid, smid: smid, cookie: cookie, durMs: durMs}
		s.mu.Lock()
		s.lrc = append(s.lrc, c)
		s.mu.Unlock()
		if lrc == nil {
			return jobLines, "", "", nil
		}
		return lrc(c)
	}
	fetchCoverURLFn = func(ctx context.Context, sid uint32, smid string) (string, songDetail) {
		c := fetchCall{ctx: ctx, sid: sid, smid: smid}
		s.mu.Lock()
		s.cover = append(s.cover, c)
		s.mu.Unlock()
		if cover == nil {
			return jobCover, jobDetail
		}
		return cover(c)
	}
	return s
}

// args 去掉 ctx，只留实参，供比较。
func args(cs []fetchCall) []fetchCall {
	out := slices.Clone(cs)
	for i := range out {
		out[i].ctx = nil
	}
	return out
}

func wantArgs(t *testing.T, what string, got, want []fetchCall) {
	t.Helper()
	if g := args(got); !reflect.DeepEqual(g, want) {
		t.Fatalf("%s的请求 %+v，应为 %+v", what, g, want)
	}
}

// wantNext 取一条，应为 want。
func wantNext(t *testing.T, j *fetchJobs, want fetchMsg) {
	t.Helper()
	if m, ok := j.next(); !ok || !reflect.DeepEqual(m, want) {
		t.Fatalf("next = %+v, %v；应为 %+v, true", m, ok, want)
	}
}

// wantNone 取一条，应取不到。
func wantNone(t *testing.T, j *fetchJobs, when string) {
	t.Helper()
	if m, ok := j.next(); ok {
		t.Fatalf("%s next 应为假，得 %+v", when, m)
	}
}

// fillStale 白盒把通道填满两条 seq 为 seq 的结果：模拟旧尝试在 Done 异步关闭时赢了 select 送进来的（设计 §3.3 Go）。
func fillStale(j *fetchJobs, seq uint64) {
	j.ch <- fetchMsg{seq: seq, lines: jobLines, lrcName: "旧"}
	j.ch <- fetchMsg{seq: seq, cover: true, last: true, lyricOK: true, coverURL: "旧封面"}
}

// J1（设计 §7.2）与 Review Focus 1：认领尝试，取词 100 ms 返回 2 行与标签名，取封面 200 ms 返回地址与已得详情。next 依次交出
// 取词结果与封面结果，seq 都等于发起后的 j.seq，末条之后不在飞；两个请求的实参照 fetchOrigin 与 cookie；末条之后尝试的 ctx
// 已释放（正常结束不留会话 ctx 的子节点）。
// 反例：取词返回之前与两条之间 next 为假；末条之前仍在飞。
// 变异自证（隔离副本实测）：去掉尝试 goroutine 的 defer cancel()，末条之后 ctx 未释放，本例红；next 改为阻塞接收（去掉 default），
// 取词返回之前的 next 等到取词结果才返回，本例红。
func TestFetchJobsDeliversBoth(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st := stubFetch(t, func(fetchCall) ([]lyricLine, string, string, error) {
			time.Sleep(100 * time.Millisecond)
			return jobLines, "标签歌名", "标签歌手", nil
		}, func(fetchCall) (string, songDetail) {
			time.Sleep(200 * time.Millisecond)
			return jobCover, jobDetail
		})
		j := newFetchJobs()
		j.start(context.Background(), claimOrigin, "ck")
		seq := j.seq
		if !j.inFlight() {
			t.Fatal("发起后应在飞")
		}
		synctest.Wait()
		wantNone(t, &j, "取词返回之前")

		time.Sleep(100 * time.Millisecond)
		synctest.Wait()
		wantNext(t, &j, fetchMsg{seq: seq, lines: jobLines, lrcName: "标签歌名", lrcSinger: "标签歌手"})
		if !j.inFlight() {
			t.Fatal("末条之前应仍在飞")
		}
		wantNone(t, &j, "两条之间")

		time.Sleep(200 * time.Millisecond)
		synctest.Wait()
		wantNext(t, &j, fetchMsg{seq: seq, cover: true, last: true, lyricOK: true, coverURL: jobCover, det: jobDetail})
		if j.inFlight() {
			t.Fatal("末条之后不应在飞")
		}

		synctest.Wait()
		lrc, cover := st.calls()
		wantArgs(t, "取词", lrc, []fetchCall{{sid: 100, smid: "MidA", cookie: "ck", durMs: 200000}})
		wantArgs(t, "取封面", cover, []fetchCall{{sid: 100, smid: "MidA"}})
		for _, c := range append(lrc, cover...) {
			if c.ctx.Err() == nil {
				t.Fatal("末条之后尝试的 ctx 应已释放")
			}
		}
	})
}

// lyricFailAttempt 发起一次取词 100 ms 后返回 errJob 的尝试（取封面 100 ms 后返回），500 ms 内每 100 ms 取尽一次结果。
func lyricFailAttempt(t *testing.T, o fetchOrigin) (msgs []fetchMsg, seq uint64, st *fetchStub) {
	t.Helper()
	st = stubFetch(t, func(fetchCall) ([]lyricLine, string, string, error) {
		time.Sleep(100 * time.Millisecond)
		return nil, "", "", errJob
	}, func(fetchCall) (string, songDetail) {
		time.Sleep(100 * time.Millisecond)
		return jobCover, jobDetail
	})
	j := newFetchJobs()
	j.start(context.Background(), o, "ck")
	seq = j.seq
	for range 5 {
		time.Sleep(100 * time.Millisecond)
		synctest.Wait()
		for m, ok := j.next(); ok; m, ok = j.next() {
			msgs = append(msgs, m)
		}
	}
	if j.inFlight() {
		t.Fatal("末条之后不应在飞")
	}
	return msgs, seq, st
}

// J2（设计 §6.1、§7.2）：补取尝试（v20.05，sid 置 0）取词失败，只得一条：取词结果即末条、带错误；不调取封面。
// 反例：同样的错误配认领尝试即调取封面，见 J3（两例共用 lyricFailAttempt）。
// 变异自证（隔离副本实测）：取封面的条件改为恒真，多一条封面结果，本例红；取词结果的 last 恒为假，末条之后仍在飞，本例红。
func TestFetchJobsFillLyricFailNoCover(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		msgs, seq, st := lyricFailAttempt(t, fillOrigin)
		if want := []fetchMsg{{seq: seq, last: true, err: errJob}}; !reflect.DeepEqual(msgs, want) {
			t.Fatalf("收到 %+v，应为 %+v", msgs, want)
		}
		lrc, cover := st.calls()
		wantArgs(t, "取词", lrc, []fetchCall{{sid: 0, smid: "MidB", cookie: "ck", durMs: 180000}})
		wantArgs(t, "取封面", cover, nil)
	})
}

// J3（设计 §6.1、§7.2）：认领尝试取词失败，照常取封面一次（同现状不看取词成败），得两条；封面结果带 lyricOK 为假。
// 反例：补取尝试同样的错误不取封面，见 J2。
// 变异自证（隔离副本实测）：取封面的条件改为只看取词成败（err == nil），不取封面、只得一条，本例红；封面结果的 lyricOK 恒为真，
// 本例红（两处变异 J8 同红）。
func TestFetchJobsClaimLyricFailStillCover(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		msgs, seq, st := lyricFailAttempt(t, claimOrigin)
		want := []fetchMsg{
			{seq: seq, err: errJob},
			{seq: seq, cover: true, last: true, coverURL: jobCover, det: jobDetail},
		}
		if !reflect.DeepEqual(msgs, want) {
			t.Fatalf("收到 %+v，应为 %+v", msgs, want)
		}
		lrc, cover := st.calls()
		wantArgs(t, "取词", lrc, []fetchCall{{sid: 100, smid: "MidA", cookie: "ck", durMs: 200000}})
		wantArgs(t, "取封面", cover, []fetchCall{{sid: 100, smid: "MidA"}})
	})
}

// J4（设计 §6.2、§7.2）：认领尝试的取词阻塞到 ctx 结束；stop 之后桩见到取消，next 为假、不在飞，不调取封面（取消之后不再取），
// 泡正常结束（goroutine 已退出；parent 为 context.Background()，不靠用例收尾的取消放行）。
// 变异自证（隔离副本实测）：stop 不调 cancel（V5），桩见不到取消，本例红；取词结果送不出之后不返回、照样取封面，取封面 1 次，
// 本例红（J7 两例同红）。
func TestFetchJobsStopCancelsInFlight(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st := stubFetch(t, func(c fetchCall) ([]lyricLine, string, string, error) {
			<-c.ctx.Done()
			return nil, "", "", c.ctx.Err()
		}, nil)
		j := newFetchJobs()
		j.start(context.Background(), claimOrigin, "ck")
		synctest.Wait()
		j.stop()
		synctest.Wait()

		lrc, cover := st.calls()
		if len(lrc) != 1 || lrc[0].ctx.Err() == nil {
			t.Fatalf("取词桩应恰调用一次并见到取消，调用 %d 次", len(lrc))
		}
		wantNone(t, &j, "作废之后")
		if j.inFlight() {
			t.Fatal("作废之后不应在飞")
		}
		wantArgs(t, "取封面", cover, nil)
	})
}

// J5（设计 §6.2、§3.3 Go、§7.2）：尝试 1 的取词不看 ctx、300 ms 后返回；stop 之后立即发起尝试 2（取词 100 ms）。白盒向通道写入
// 两条 seq 为尝试 1 的结果（模拟 Done 异步关闭时尝试 1 赢了 select）。next 丢弃它们，只依次交出尝试 2 的两条；300 ms 尝试 1 的
// 取词返回时 ctx 已取消，不再送出。
// 反例：末条之后再写入一条 seq 等于当前的结果，next 丢弃（已不在飞）。
// 变异自证（隔离副本实测）：next 不核 seq（V4），先交出尝试 1 的结果，本例红（J6 同红）；next 不核是否在飞，反例一条被交出，
// 本例红；stop 不调 cancel（V5），尝试 1 在 300 ms 送出两条，本例红。
func TestFetchJobsStaleAfterRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stubFetch(t, func(c fetchCall) ([]lyricLine, string, string, error) {
			if c.sid == 1 {
				time.Sleep(300 * time.Millisecond)
				return jobLines, "旧", "旧", nil
			}
			time.Sleep(100 * time.Millisecond)
			return jobLines[:1], "新", "新", nil
		}, nil)
		j := newFetchJobs()
		j.start(context.Background(), fetchOrigin{sid: 1}, "")
		seq1 := j.seq
		j.stop()
		j.start(context.Background(), fetchOrigin{sid: 2}, "")
		seq2 := j.seq
		fillStale(&j, seq1)

		time.Sleep(100 * time.Millisecond)
		synctest.Wait()
		wantNext(t, &j, fetchMsg{seq: seq2, lines: jobLines[:1], lrcName: "新", lrcSinger: "新"})
		synctest.Wait()
		wantNext(t, &j, fetchMsg{seq: seq2, cover: true, last: true, lyricOK: true, coverURL: jobCover, det: jobDetail})

		j.ch <- fetchMsg{seq: seq2, lines: jobLines}
		wantNone(t, &j, "末条之后")

		time.Sleep(200 * time.Millisecond)
		synctest.Wait()
		if n := len(j.ch); n != 0 {
			t.Fatalf("尝试 1 的取词在作废之后返回，通道里多了 %d 条，应不再送出", n)
		}
	})
}

// J6（设计 §6.2、§7.2）：连续 5 次 stop、start；旧尝试的取词桩被取消后 50 ms 照样返回成功（不看 ctx）。每次 stop 之前白盒把
// 通道填满两条上一次尝试的结果，stop 之后应取尽；最新一次发起之前再填满两条旧结果：最新尝试的取词 10 ms 返回、发送阻塞在
// select 上（取封面 0 次），next 丢弃旧结果后依次交出最新的两条；50 ms 旧桩返回后不再送出，泡结束时全部旧 goroutine 已退出。
// 变异自证（隔离副本实测）：stop 只取一条，第 2 次 stop 之后通道里剩一条，本例红；「送」整个改为裸 ch <- m（不看 ctx，V6），
// 旧尝试在 50 ms 送出两条，本例红；stop 不调 cancel（V5），旧尝试的 ctx 未取消，本例红。只把 select 改为裸发送而保留 ctx.Err()
// 的预检时本例不红：旧尝试都在取消之后才返回，预检即不送；该变异由 J7 的「取消时已阻塞在发送上」抓。
func TestFetchJobsRepeatedStopNoHang(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const latest = 5
		st := stubFetch(t, func(c fetchCall) ([]lyricLine, string, string, error) {
			if c.sid != latest {
				<-c.ctx.Done()
				time.Sleep(50 * time.Millisecond)
				return jobLines, "旧", "旧", nil
			}
			time.Sleep(10 * time.Millisecond)
			return jobLines[:1], "新", "新", nil
		}, nil)
		j := newFetchJobs()
		for k := uint32(1); k <= latest; k++ {
			if k > 1 {
				fillStale(&j, j.seq)
			}
			j.stop()
			if n := len(j.ch); n != 0 {
				t.Fatalf("第 %d 次 stop 之后通道里还有 %d 条，应取尽", k, n)
			}
			if k == latest {
				fillStale(&j, j.seq-1)
			}
			j.start(context.Background(), fetchOrigin{sid: k}, "")
		}
		seq := j.seq

		time.Sleep(10 * time.Millisecond)
		synctest.Wait()
		if _, cover := st.calls(); len(cover) != 0 || len(j.ch) != 2 {
			t.Fatalf("最新尝试的取词结果应阻塞在发送上：取封面 %d 次、通道 %d 条，应为 0 次、2 条", len(cover), len(j.ch))
		}
		wantNext(t, &j, fetchMsg{seq: seq, lines: jobLines[:1], lrcName: "新", lrcSinger: "新"})
		synctest.Wait()
		wantNext(t, &j, fetchMsg{seq: seq, cover: true, last: true, lyricOK: true, coverURL: jobCover, det: jobDetail})

		time.Sleep(50 * time.Millisecond)
		synctest.Wait()
		if n := len(j.ch); n != 0 {
			t.Fatalf("旧尝试在作废之后送出了 %d 条，应不再送出", n)
		}
		lrc, _ := st.calls()
		if len(lrc) != latest {
			t.Fatalf("取词 %d 次，应为 %d 次", len(lrc), latest)
		}
		for _, c := range lrc {
			if c.sid != latest && c.ctx.Err() == nil {
				t.Fatalf("尝试 %d 已作废，ctx 应已取消", c.sid)
			}
		}
	})
}

// J7（设计 §6.1「取消」、§7.2）：会话 ctx（parent）取消、无人再收，尝试 goroutine 不阻塞、退出，泡正常结束。通道先白盒填满
// 两条（会话不再取）。两例：取词在 parent 取消之后才返回（不看 ctx）；取词已返回、发送因通道满而阻塞时 parent 取消。两例都
// 不取封面、不再送出。
// 变异自证（隔离副本实测）：「送」整个改为裸 ch <- m（V6），两例都红（泡内死锁）；只把 select 改为裸发送、保留 ctx.Err() 的
// 预检，「取消时已阻塞在发送上」一例红（泡内死锁）；取词结果送不出之后不返回、照样取封面，两例都红。
func TestFetchJobsParentCancelExits(t *testing.T) {
	cases := []struct {
		name  string
		lrc   func(c fetchCall) ([]lyricLine, string, string, error)
		delay time.Duration // 发起之后多久取消 parent
	}{
		{"取消之后取词才返回", func(fetchCall) ([]lyricLine, string, string, error) {
			time.Sleep(100 * time.Millisecond)
			return jobLines, "", "", nil
		}, 50 * time.Millisecond},
		{"取消时已阻塞在发送上", nil, 50 * time.Millisecond},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				st := stubFetch(t, c.lrc, nil)
				parent, cancel := context.WithCancel(context.Background())
				j := newFetchJobs()
				fillStale(&j, 0)
				j.start(parent, claimOrigin, "")
				time.Sleep(c.delay)
				synctest.Wait()
				cancel()
				time.Sleep(time.Second)
				synctest.Wait()

				lrc, cover := st.calls()
				if len(lrc) != 1 || lrc[0].ctx.Err() == nil {
					t.Fatalf("取词应恰调用一次、其 ctx 已结束，调用 %d 次", len(lrc))
				}
				wantArgs(t, "取封面", cover, nil)
				if n := len(j.ch); n != 2 {
					t.Fatalf("通道 %d 条，应只有白盒填入的 2 条", n)
				}
			})
		})
	}
}

// J8（设计 §6.1「超时」、§7.2）：认领尝试的取词桩在假时钟上睡 10 s 后返回超时错误（同 httpClient 的 10 s）。1 s、5 s、9.9 s
// 各调 next：立即返回假、假时钟不前进（会话侧的取尽不阻塞）；10 s 得取词结果（带错误），随后照常取封面。
// 变异自证（隔离副本实测）：next 改为阻塞接收（去掉 default），1 s 那次 next 等到 10 s 才返回、交出取词结果，本例红。
func TestFetchJobsTimeoutKeepsNextNonBlocking(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st := stubFetch(t, func(fetchCall) ([]lyricLine, string, string, error) {
			time.Sleep(10 * time.Second)
			return nil, "", "", errJobTimeout
		}, nil)
		t0 := time.Now()
		j := newFetchJobs()
		j.start(context.Background(), claimOrigin, "ck")
		seq := j.seq
		for _, at := range []time.Duration{time.Second, 5 * time.Second, 9900 * time.Millisecond} {
			time.Sleep(time.Until(t0.Add(at)))
			synctest.Wait()
			before := time.Now()
			wantNone(t, &j, fmt.Sprint(at, " 时"))
			if d := time.Since(before); d != 0 {
				t.Fatalf("%v 时 next 阻塞了 %v（假时钟前进）", at, d)
			}
		}
		if _, cover := st.calls(); len(cover) != 0 {
			t.Fatalf("取词返回之前取封面 %d 次，应为 0", len(cover))
		}
		time.Sleep(time.Until(t0.Add(10 * time.Second)))
		synctest.Wait()
		wantNext(t, &j, fetchMsg{seq: seq, err: errJobTimeout})
		synctest.Wait()
		_, cover := st.calls()
		wantArgs(t, "取封面", cover, []fetchCall{{sid: 100, smid: "MidA"}})
		wantNext(t, &j, fetchMsg{seq: seq, cover: true, last: true, coverURL: jobCover, det: jobDetail})
	})
}

// ---------------------------------------------------------------- 尝试 goroutine 的形状门禁（设计 §6.1、§6.3、§7.5）

func readFetchJobsSource(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("fetchjobs.go")
	if err != nil {
		t.Fatalf("读 fetchjobs.go 失败: %v", err)
	}
	return string(b)
}

// sessionIdents 是会话状态与发事件的标识符：尝试 goroutine 不得引用（设计 §6.1「入参在轮询线程上备好」）。j 是 fetchJobs 自身：
// goroutine 只用发起时拷贝的 ch、seq（seq 由会话 goroutine 改写）。
var sessionIdents = []string{"mem", "p", "j", "assocKey", "lyricSt", "currentLyrics"}

// fetchJobsShapeProblems 检查 src（fetchjobs.go 的源码），返回发现的问题：
//   - (*fetchJobs).start 的形参恰为 (parent context.Context, o fetchOrigin, cookie string)；
//   - fetchOrigin 的字段类型只有 bool、uint64、uint32、string、time.Time（goroutine 拿的是值拷贝，不带指针）；
//   - start 里恰一个 go 语句，是函数字面量；其前两句依次为 defer telemetry.Guard()、defer cancel()；
//   - start 在 go 语句之前以 lrcFn, coverFn := fetchLRCFn, fetchCoverURLFn 取下请求入口；函数字面量里 lrcFn、coverFn 各恰调用
//     一次，不出现 fetchLRCFn、fetchCoverURLFn（测试替换点不在 goroutine 运行时读，前一用例的 goroutine 未退出时后一用例替换它们
//     不致竞争）；
//   - 函数字面量里每个向通道的发送都是某个 select 的 case，该 select 有 <-ctx.Done() 分支、没有 default；
//   - 函数字面量里不出现 sessionIdents（选择子的字段名不算）。
func fetchJobsShapeProblems(src string) []string {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "fetchjobs.go", src, 0)
	if err != nil {
		return []string{"解析失败: " + err.Error()}
	}
	var start *ast.FuncDecl
	var origin *ast.StructType
	for _, d := range f.Decls {
		switch d := d.(type) {
		case *ast.FuncDecl:
			if d.Recv != nil && d.Name.Name == "start" && types.ExprString(d.Recv.List[0].Type) == "*fetchJobs" {
				start = d
			}
		case *ast.GenDecl:
			for _, s := range d.Specs {
				if ts, ok := s.(*ast.TypeSpec); ok && ts.Name.Name == "fetchOrigin" {
					origin, _ = ts.Type.(*ast.StructType)
				}
			}
		}
	}
	if start == nil || origin == nil {
		return []string{"没找到 (*fetchJobs).start 或 fetchOrigin 结构体 —— 门禁失效"}
	}

	var probs []string
	bad := func(format string, a ...any) { probs = append(probs, fmt.Sprintf(format, a...)) }
	str := types.ExprString

	var params []string
	for _, fld := range start.Type.Params.List {
		for _, n := range fld.Names {
			params = append(params, n.Name+" "+str(fld.Type))
		}
	}
	if got, want := strings.Join(params, ", "), "parent context.Context, o fetchOrigin, cookie string"; got != want {
		bad("start 的形参应恰为 (%s)，实为 (%s)", want, got)
	}
	valueTypes := []string{"bool", "uint64", "uint32", "string", "time.Time"}
	for _, fld := range origin.Fields.List {
		if !slices.Contains(valueTypes, str(fld.Type)) {
			bad("fetchOrigin 的字段类型只许 %v，字段 %v 为 %s", valueTypes, fld.Names, str(fld.Type))
		}
	}

	var lits []*ast.FuncLit
	ast.Inspect(start.Body, func(n ast.Node) bool {
		if g, ok := n.(*ast.GoStmt); ok {
			if fl, ok := g.Call.Fun.(*ast.FuncLit); ok {
				lits = append(lits, fl)
			} else {
				bad("start 里的 go 语句应为函数字面量，实为 go %s", str(g.Call))
			}
		}
		return true
	})
	if len(lits) != 1 {
		bad("start 里应恰一个 go func 字面量，实为 %d 个", len(lits))
		return probs
	}
	body := lits[0].Body

	lead := func(i int) string {
		if i < len(body.List) {
			if d, ok := body.List[i].(*ast.DeferStmt); ok {
				return str(d.Call)
			}
		}
		return ""
	}
	if lead(0) != "telemetry.Guard()" || lead(1) != "cancel()" {
		bad("尝试 goroutine 的前两句应依次为 defer telemetry.Guard()、defer cancel()，实为 %q、%q", lead(0), lead(1))
	}

	taken := false
	for _, s := range start.Body.List {
		if _, ok := s.(*ast.GoStmt); ok {
			break
		}
		if a, ok := s.(*ast.AssignStmt); ok && a.Tok == token.DEFINE && len(a.Lhs) == 2 && len(a.Rhs) == 2 &&
			str(a.Lhs[0])+", "+str(a.Lhs[1]) == "lrcFn, coverFn" && str(a.Rhs[0])+", "+str(a.Rhs[1]) == "fetchLRCFn, fetchCoverURLFn" {
			taken = true
		}
	}
	if !taken {
		bad("start 应在 go 语句之前以 lrcFn, coverFn := fetchLRCFn, fetchCoverURLFn 取下请求入口")
	}
	for _, name := range []string{"lrcFn", "coverFn"} {
		n := 0
		ast.Inspect(body, func(x ast.Node) bool {
			if c, ok := x.(*ast.CallExpr); ok {
				if id, ok := c.Fun.(*ast.Ident); ok && id.Name == name {
					n++
				}
			}
			return true
		})
		if n != 1 {
			bad("尝试 goroutine 里 %s 应恰调用一次，实为 %d 次", name, n)
		}
	}
	ast.Inspect(body, func(x ast.Node) bool {
		if id, ok := x.(*ast.Ident); ok && (id.Name == "fetchLRCFn" || id.Name == "fetchCoverURLFn") {
			bad("尝试 goroutine 不得读包级变量 %s（%s）：须在 go 之前取值", id.Name, fset.Position(id.Pos()))
		}
		return true
	})

	guarded := map[*ast.SendStmt]bool{}
	ast.Inspect(body, func(x ast.Node) bool {
		sel, ok := x.(*ast.SelectStmt)
		if !ok {
			return true
		}
		done, def := false, false
		var sends []*ast.SendStmt
		for _, cl := range sel.Body.List {
			switch c := cl.(*ast.CommClause).Comm.(type) {
			case nil:
				def = true
			case *ast.SendStmt:
				sends = append(sends, c)
			case *ast.ExprStmt:
				done = done || str(c.X) == "<-ctx.Done()"
			}
		}
		for _, s := range sends {
			guarded[s] = done && !def
		}
		return true
	})
	sends := 0
	ast.Inspect(body, func(x ast.Node) bool {
		if s, ok := x.(*ast.SendStmt); ok {
			sends++
			if !guarded[s] {
				bad("尝试 goroutine 的发送 %s <- %s 应是 select 的 case，且该 select 有 <-ctx.Done() 分支、没有 default", str(s.Chan), str(s.Value))
			}
		}
		return true
	})
	if sends == 0 {
		bad("尝试 goroutine 里没找到向通道的发送 —— 门禁失效")
	}

	var visit func(n ast.Node) bool
	visit = func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.SelectorExpr:
			ast.Inspect(x.X, visit)
			return false
		case *ast.Ident:
			if slices.Contains(sessionIdents, x.Name) {
				bad("尝试 goroutine 不得引用 %s（%s）", x.Name, fset.Position(x.Pos()))
			}
		}
		return true
	}
	ast.Inspect(body, visit)
	return probs
}

// TestFetchJobsGoroutineShape 钉住尝试 goroutine 的形状（设计 §6.1、§6.3、§7.5）；门禁自身拦得住的改写见下一条。
// 变异自证（隔离副本实测）：start 加形参 mem *QQMusicMem、goroutine 里引用 mem（V16），J1～J8 照常绿，本例红（下一条自测因
// 改写依赖的原文变了而自报失效）；「送」的 select 改为裸发送（V6）、去掉 defer cancel()，本例也红。goroutine 里直接调
// fetchLRCFn、fetchCoverURLFn（终审之前的写法）：J1～J8 照常绿，本例红。
func TestFetchJobsGoroutineShape(t *testing.T) {
	if probs := fetchJobsShapeProblems(readFetchJobsSource(t)); len(probs) > 0 {
		t.Fatalf("尝试 goroutine 的形状不符：\n  %s", strings.Join(probs, "\n  "))
	}
}

// TestFetchJobsShapeCatchesKnownHoles 以改写过的源码确认 fetchJobsShapeProblems 拦得住各处变异：每种改写都要报出问题。
// 改写找不到原文时自报失效（源码变了，本条自测要跟着改）。改写只需能解析，不必能编译。
func TestFetchJobsShapeCatchesKnownHoles(t *testing.T) {
	src := readFetchJobsSource(t)
	const (
		selectSend = "\t\t\tselect {\n\t\t\tcase ch <- m:\n\t\t\t\treturn true\n\t\t\tcase <-ctx.Done():\n\t\t\t\treturn false\n\t\t\t}\n"
		doneCase   = "\t\t\tcase <-ctx.Done():\n\t\t\t\treturn false\n"
		guardLine  = "\t\tdefer telemetry.Guard()\n"
		cancelLine = "\t\tdefer cancel() // 正常结束也释放 ctx，免得会话 ctx 的子节点随歌数累积\n"
		lrcCall    = "lrcFn(ctx, o.sid, o.smid, cookie, o.durMs)"
		coverLine  = "\t\turl, det := coverFn(ctx, o.sid, o.smid)\n"
		fnsDecl    = "\tlrcFn, coverFn := fetchLRCFn, fetchCoverURLFn"
		params     = "o fetchOrigin, cookie string) {"
		originHead = "type fetchOrigin struct {\n"
		seqLine    = "\t\t\tm.seq = seq\n"
	)
	replace := func(old, new string) func(string) string {
		return func(s string) string { return strings.Replace(s, old, new, 1) }
	}
	cases := []struct {
		name    string
		mutate  func(string) string
		needles []string // 改写依赖的原文
	}{
		{"发送改为裸 ch <- m", replace(selectSend, "\t\t\tch <- m\n\t\t\treturn true\n"), []string{selectSend}},
		{"select 去掉 Done 分支", replace(doneCase, ""), []string{doneCase}},
		{"select 加 default", replace(doneCase, doneCase+"\t\t\tdefault:\n\t\t\t\treturn false\n"), []string{doneCase}},
		{"fetchOrigin 加 *QQMusicMem 字段", replace(originHead, originHead+"\tmem *QQMusicMem\n"), []string{originHead}},
		{"start 加形参 mem 且 goroutine 里引用", func(s string) string {
			s = strings.Replace(s, params, "o fetchOrigin, cookie string, mem *QQMusicMem) {", 1)
			return strings.Replace(s, lrcCall, "lrcFn(ctx, o.sid, mem.FindSongMid(), cookie, o.durMs)", 1)
		}, []string{params, lrcCall}},
		{"lrcFn 调两次", replace(coverLine, "\t\t_, _, _, _ = "+lrcCall+"\n"+coverLine), []string{coverLine, lrcCall}},
		{"goroutine 里直接调 fetchLRCFn", replace(lrcCall, "fetchLRCFn(ctx, o.sid, o.smid, cookie, o.durMs)"), []string{lrcCall}},
		{"取值挪进 goroutine", func(s string) string {
			s = strings.Replace(s, fnsDecl, "\t//", 1)
			return strings.Replace(s, cancelLine, cancelLine+"\t\tlrcFn, coverFn := fetchLRCFn, fetchCoverURLFn\n", 1)
		}, []string{fnsDecl, cancelLine}},
		{"去掉 defer cancel()", replace(cancelLine, ""), []string{cancelLine}},
		{"telemetry.Guard 不在首句", replace(guardLine+cancelLine, cancelLine+guardLine), []string{guardLine + cancelLine}},
		{"goroutine 读 j.seq", replace(seqLine, "\t\t\tm.seq = j.seq\n"), []string{seqLine}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			for _, n := range c.needles {
				if !strings.Contains(src, n) {
					t.Fatalf("fetchjobs.go 里找不到改写依赖的原文 %q —— 本条自测失效", n)
				}
			}
			mutated := c.mutate(src)
			if mutated == src {
				t.Fatal("改写没有生效 —— 本条自测失效")
			}
			real := 0 // 报出的形状问题，不算解析失败与门禁失效
			probs := fetchJobsShapeProblems(mutated)
			for _, p := range probs {
				if !strings.HasPrefix(p, "解析失败") && !strings.Contains(p, "门禁失效") {
					real++
				}
			}
			if real == 0 {
				t.Fatalf("门禁没有报出这处改写：%q", probs)
			}
		})
	}
}
