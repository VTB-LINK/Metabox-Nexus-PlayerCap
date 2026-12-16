package watchdog

// 本文件测重启前读 SMTC 与续播的条件（设计 3.3 第 4 步、3.7，第 45、46 条与第 49 条的进程部分）。
//
// 变异自证（go test -overlay 换入改过的 watchdog.go，实测变红的用例）：
//   - 结束宿主之后才读播放状态：TestReadBeforeTerminate；在置未确认之后才读：同一例；
//   - Changing 也当在播、读取出错或超时当在播：TestPlaybackStatusDecides；
//   - 不限时（等满替身的 3 s）：TestSMTCTimeout；上一次读取未返回时照常发起：TestSMTCTimeout；
//   - 接口层面的失败每次都 Warn：TestSMTCInterfaceWarnOnce；
//   - 续播不看重启是否确认、不认令牌：TestPendingResumeConditions；
//   - 续播求值之前不复核宿主与浏览器进程：TestRecheckForResume；
//   - 令牌失效时续播不作废：TestPendingResumeConditions；
//   - 复核不看调试端口是否仍属于浏览器进程：TestRecheckForResume 的「端口改由别的进程监听」「别的进程也在监听本端口」
//     「读不到监听表」。

import (
	"context"
	"errors"
	stdlog "log"
	"strings"
	"sync"
	"testing"
	"time"

	"Metabox-Nexus-PlayerCap/i18n"
	"Metabox-Nexus-PlayerCap/player/coolradio/smtc"
)

type logBuf struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *logBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuf) count(sub string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Count(l.b.String(), sub)
}

func captureLog(t *testing.T) *logBuf {
	t.Helper()
	b := &logBuf{}
	oldOut, oldFlags := stdlog.Writer(), stdlog.Flags()
	stdlog.SetOutput(b)
	stdlog.SetFlags(0)
	i18n.SetLanguage(i18n.English)
	t.Cleanup(func() {
		stdlog.SetOutput(oldOut)
		stdlog.SetFlags(oldFlags)
		i18n.SetLanguage(i18n.Chinese)
	})
	return b
}

// 第 45 条：调用次序 门禁 → 复核 → 读播放状态 → 结束宿主；读在置未确认之前完成。门禁或复核不过时不读。
func TestReadBeforeTerminate(t *testing.T) {
	w := newWorld(t)
	w.cool()
	m := w.manager()
	var at string
	w.onSMTC = func() {
		at = strings.Join(w.calls, ",") + "|snapshots=" + string(rune('0'+w.snapshots))
		if m.limited {
			t.Error("读播放状态时已置未确认")
		}
	}
	if _, err := m.ensure(context.Background()); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(at, "terminate") || !strings.HasSuffix(at, "|snapshots=2") {
		t.Errorf("读播放状态时的进度 %q，期望复核（第 2 次扫描）之后、结束之前", at)
	}
	for name, setup := range map[string]func(w *world){
		"计划里有进程过不了门禁": func(w *world) { w.find(300).exe = `C:\Program Files\WindowsApps\x\msedgewebview2.exe` },
		"复核不过":        func(w *world) { h := w.find(100); w.onSnapshot = map[int]func(*world){2: func(*world) { h.created++ }} },
		"宿主开不了句柄":     func(w *world) { w.find(100).noOpen = true },
	} {
		w := newWorld(t)
		w.cool()
		setup(w)
		_, _ = w.manager().ensure(context.Background())
		if n := w.smtcCalls.Load(); n != 0 {
			t.Errorf("%s：读了 %d 次播放状态", name, n)
		}
	}
}

// 第 46 条：Playing 才记续播；其余状态、没有会话、两个会话、错误都不记。第 35 条：判定表里只有重启的一行读状态。
func TestPlaybackStatusDecides(t *testing.T) {
	cases := []struct {
		st   smtc.Status
		err  error
		want bool
	}{
		{smtc.Playing, nil, true},
		{smtc.Paused, nil, false},
		{smtc.Stopped, nil, false},
		{smtc.Changing, nil, false},
		{smtc.Opened, nil, false},
		{smtc.Closed, nil, false},
		{smtc.Playing, smtc.ErrNoSession, false},
		{smtc.Playing, smtc.ErrMultipleSessions, false},
		{smtc.Playing, errors.Join(smtc.ErrInterface, errors.New("HRESULT 0x80070005")), false},
		{smtc.Playing, errors.New("unexpected"), false},
	}
	for _, c := range cases {
		w := newWorld(t)
		w.cool()
		w.smtcStatus, w.smtcErr = c.st, c.err
		m := w.manager()
		if _, err := m.ensure(context.Background()); err != nil {
			t.Fatal(err)
		}
		if m.resumeWanted != c.want || w.smtcCalls.Load() != 1 {
			t.Errorf("%v / %v：记续播 %v（读 %d 次），期望 %v", c.st, c.err, m.resumeWanted, w.smtcCalls.Load(), c.want)
		}
	}
	// 不重启的判定都不读。
	for _, setup := range []func(w *world){
		func(w *world) { w.cool(DebugFlag) },
		func(w *world) { w.cool("--remote-debugging-port=9230") },
		func(w *world) { w.cool(); w.occupied = true },
	} {
		w := newWorld(t)
		setup(w)
		_, _ = w.manager().ensure(context.Background())
		if n := w.smtcCalls.Load(); n != 0 {
			t.Errorf("不重启也读了 %d 次播放状态", n)
		}
	}
}

// 第 46 条：替身 3 s 才返回 → 按超时不记，重启照常进行，读取占用不超过 2 s 加 100 ms；上一次读取仍未返回时再次
// 重启 → 不发起读取、不记。
func TestSMTCTimeout(t *testing.T) {
	w := newWorld(t)
	w.cool()
	w.smtcStatus, w.smtcDelay = smtc.Playing, 3*time.Second
	m := w.manager()
	start := time.Now()
	if _, err := m.ensure(context.Background()); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > smtcLimit+100*time.Millisecond {
		t.Errorf("重启用了 %v，读取超过 2 s 加 100 ms", d)
	}
	if m.resumeWanted || w.count("launch") != 1 {
		t.Errorf("超时：记续播 %v，拉起 %d 次", m.resumeWanted, w.count("launch"))
	}
	// 确认之后常规重开，上一次读取仍在替身里睡着。
	restartAgain := func() {
		for _, p := range w.procs {
			p.alive = false
		}
		w.cool()
		if _, err := m.ensure(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	restartAgain()
	if n := w.smtcCalls.Load(); n != 1 || m.resumeWanted {
		t.Errorf("上一次读取未返回时又读了：%d 次，记续播 %v", n, m.resumeWanted)
	}
	// 上一次读取返回之后，下一次重启照常读。
	deadline := time.Now().Add(5 * time.Second)
	for m.smtcBusy.Load() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	w.smtcDelay = 0
	restartAgain()
	if n := w.smtcCalls.Load(); n != 2 || !m.resumeWanted {
		t.Errorf("读取返回之后：读 %d 次，记续播 %v", n, m.resumeWanted)
	}
}

// 第 46 条：接口层面的错误连续 3 次 → Warn 恰一次；没有会话不 Warn。
func TestSMTCInterfaceWarnOnce(t *testing.T) {
	logs := captureLog(t)
	w := newWorld(t)
	w.smtcErr = errors.Join(smtc.ErrInterface, errors.New("RoInitialize: HRESULT 0x80010106"))
	m := w.manager()
	for range 3 {
		for _, p := range w.procs {
			p.alive = false
		}
		w.cool()
		if _, err := m.ensure(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if n := logs.count("Cannot read the COOL Radio playback state"); n != 1 {
		t.Errorf("接口失败的 Warn %d 条，期望 1 条", n)
	}
	w2 := newWorld(t)
	w2.cool()
	w2.smtcErr = smtc.ErrNoSession
	_, _ = w2.manager().ensure(context.Background())
	if n := logs.count("Cannot read the COOL Radio playback state"); n != 1 {
		t.Errorf("没有会话也 Warn 了")
	}
}

// restartPlaying 让常规打开的 COOL Radio 在播（SMTC 为 Playing）时重启一次并确认，返回就绪的实例。
func restartPlaying(t *testing.T, w *world, m *manager) Ready {
	t.Helper()
	w.smtcStatus = smtc.Playing
	w.cool()
	r, err := m.ensure(context.Background())
	if err != nil || m.limited {
		t.Fatalf("重启：%v，limited=%v", err, m.limited)
	}
	return r
}

// 第 49 条的进程部分：续播的条件。
func TestPendingResumeConditions(t *testing.T) {
	t.Run("正例", func(t *testing.T) {
		w := newWorld(t)
		m := w.manager()
		r := restartPlaying(t, w, m)
		at, ok := m.pendingResume(r)
		if !ok || !at.Equal(w.clock) {
			t.Fatalf("pendingResume = (%v, %v)，期望端口通于 %v", at, ok, w.clock)
		}
		m.endResume()
		if _, ok := m.pendingResume(r); ok {
			t.Error("了结之后仍要续播")
		}
		if _, err := m.ensure(context.Background()); err != nil {
			t.Fatal(err)
		}
		if _, ok := m.pendingResume(r); ok {
			t.Error("了结之后重连仍要续播")
		}
	})
	t.Run("重启前未在播", func(t *testing.T) {
		w := newWorld(t)
		m := w.manager()
		w.cool()
		r, _ := m.ensure(context.Background())
		if _, ok := m.pendingResume(r); ok {
			t.Error("没记续播也要续播")
		}
	})
	t.Run("已记而重启未确认", func(t *testing.T) {
		w := newWorld(t)
		w.portDown = true
		m := w.manager()
		w.smtcStatus = smtc.Playing
		w.cool()
		_, _ = m.ensure(context.Background())
		h := w.hostAlive()
		var b *fp
		for _, p := range w.procs {
			if p.alive && p.ppid == h.pid {
				b = p
			}
		}
		if _, ok := m.pendingResume(Ready{Host: h.ident(), Browser: b.ident()}); ok {
			t.Error("未确认也要续播")
		}
	})
	t.Run("会话连上的宿主不是令牌所指", func(t *testing.T) {
		w := newWorld(t)
		m := w.manager()
		r := restartPlaying(t, w, m)
		other := r
		other.Host.Created++
		if _, ok := m.pendingResume(other); ok {
			t.Error("别的宿主也续播")
		}
	})
	for _, confirmed := range []bool{true, false} {
		name := map[bool]string{true: "确认之后", false: "确认之前"}[confirmed]
		t.Run("页面未就绪期间令牌所指的宿主退出、继承调试环境的实例接替（"+name+"）", func(t *testing.T) {
			w := newWorld(t)
			w.portDown = !confirmed
			m := w.manager()
			w.smtcStatus = smtc.Playing
			w.cool()
			_, _ = m.ensure(context.Background())
			w.quit()
			h := w.add(&fp{pid: 7000, ppid: 4, name: "cool-radio.exe", exe: hostExe, created: 99999999})
			b := w.add(&fp{pid: 7004, ppid: 7000, name: "msedgewebview2.exe", exe: webviewExe, cmd: browserCmd(DebugFlag), created: 99999999})
			w.portDown = false
			r, err := m.ensure(context.Background())
			if err != nil || r.Host != h.ident() || r.Browser != b.ident() {
				t.Fatalf("接替的实例：(%+v, %v)", r, err)
			}
			if _, ok := m.pendingResume(r); ok {
				t.Error("接替的实例要续播")
			}
			if !m.resumeDone {
				t.Error("令牌失效而续播没有作废")
			}
			if m.limited != !confirmed {
				t.Errorf("limited = %v，期望 %v", m.limited, !confirmed)
			}
		})
	}
}

// 第 49 条：点播放之前的复核。宿主与浏览器进程都没变 → 真；浏览器进程的 PID 或创建时间不同、宿主换了 → 假且作废。
func TestRecheckForResume(t *testing.T) {
	t.Run("没变", func(t *testing.T) {
		w := newWorld(t)
		m := w.manager()
		r := restartPlaying(t, w, m)
		if !m.recheckForResume(context.Background(), r) {
			t.Fatal("没变也复核不过")
		}
		if _, ok := m.pendingResume(r); !ok {
			t.Error("复核本身了结了续播")
		}
	})
	for name, change := range map[string]func(w *world, r Ready){
		"浏览器进程创建时间不同": func(w *world, r Ready) { w.find(r.Browser.PID).created++ },
		"浏览器进程换了": func(w *world, r Ready) {
			b := w.find(r.Browser.PID)
			b.alive = false
			w.add(&fp{pid: b.pid + 100, ppid: b.ppid, name: b.name, exe: b.exe, cmd: b.cmd, created: b.created + 5})
		},
		"宿主退出": func(w *world, r Ready) { w.find(r.Host.PID).alive = false },
		// 进程都没变，调试端口改由别的进程监听：连接未必在这个浏览器上（设计 3.7.3）。
		"端口改由别的进程监听":  func(w *world, r Ready) { w.listening = []uint32{9000} },
		"别的进程也在监听本端口": func(w *world, r Ready) { w.listening = []uint32{r.Browser.PID, 9000} },
		"读不到监听表":      func(w *world, r Ready) { w.listenErr = errors.New("access denied") },
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			m := w.manager()
			r := restartPlaying(t, w, m)
			change(w, r)
			if m.recheckForResume(context.Background(), r) {
				t.Fatal("变了仍复核通过")
			}
			if _, ok := m.pendingResume(r); ok {
				t.Error("复核不过而续播没有作废")
			}
		})
	}
	t.Run("没记续播不扫描", func(t *testing.T) {
		w := newWorld(t)
		m := w.manager()
		w.cool()
		r, _ := m.ensure(context.Background())
		n := w.snapshots
		if m.recheckForResume(context.Background(), r) || w.snapshots != n {
			t.Error("没记续播也复核了")
		}
	})
}
