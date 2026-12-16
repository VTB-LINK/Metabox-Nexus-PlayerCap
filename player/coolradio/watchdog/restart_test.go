package watchdog

// 本文件测重启的判定与执行（设计 3.1～3.5，第 35～45 条），全在假世界里（world_test.go）。
//
// 变异自证（go test -overlay 换入改过的 watchdog.go，实测变红的用例）：
//   - 门禁放到「已就绪」判定之后：TestEnsureDecisionTable、TestGateBeforeReady（第 35、36 条）；
//   - 参数按子串比对（本端口、--webview-exe-name）：TestArgumentMatching（第 37 条）；
//   - 按映像名结束 msedgewebview2.exe：TestRestartOrder、TestPlanComposition、TestPIDReuseAfterPlanIsSpared（第 38、39 条）；
//   - 父子关系只比父进程号、不比创建时间：TestArgumentMatching、TestPlanComposition（第 37、39 条）；
//   - 遗留的浏览器进程不比 --user-data-dir=、不看是否早于宿主创建：TestPlanComposition（第 39 条）；
//   - 开不了句柄的子孙仍往下找：TestPlanComposition（第 39 条）；
//   - 不等浏览器进程退出即结束它：TestRestartOrder、TestPIDReuseAfterPlanIsSpared；先结束浏览器进程、后结束宿主：
//     TestRestartOrder、TestPlanComposition（第 38 条）；
//   - 结束之前不复核：TestRecheckBeforeTerminate、TestRestartSequenceGuards（第 40 条）；
//   - os.Setenv 代替只给子进程设：TestLaunchParameters 等 6 例；覆盖而不是追加已有的值：TestLaunchParameters、
//     TestDebugEnv（第 41 条）；
//   - 别的调试参数也重启：TestEnsureDecisionTable、TestArgumentMatching（第 35 条）；
//   - 在拉起之后才置未确认：TestLaunchFailureAndSurvivors、TestRestartSequenceGuards（第 44、45 条）；
//   - 确认不认令牌（任一实例带参数即确认）、令牌只比 PID、经中转时不校验宿主与中转的创建时间、令牌不失效：
//     TestConfirmByToken（第 42 条）；
//   - Spotify 式一次服务运行只重启一次：TestRestartAgainAfterConfirm（第 43 条）；
//   - 子孙的归属用快照里的父进程号、不比映像名（修正之前的写法）：TestPlanComposition 的「打开之前 PID 被复用」5 个
//     反例；只不比句柄上的父进程号：其中父 810、父 4、400 被复用 3 例；只不比映像名：「只有映像名不符」；不比创建时间：
//     「孤儿进程……创建更早」「由浏览器新起的子进程取得」（第 39 条）。遗留的浏览器进程改用快照里的父进程号、不比句柄上
//     的映像名，都不红：开句柄之前 PID 被复用的，复用者晚于宿主创建，已由「早于宿主创建」一项排除；
//   - 端口通只看 DevTools 应答（修正之前的写法）：ensure 里如此，TestEnsureDecisionTable「监听的是别的进程」、
//     TestPortOwnedByBrowser 全部 7 个反例、TestConfirmByToken「重启之后别的进程抢先监听」红；只在拉起后等端口时如此，
//     后者红；不比读表之后的创建时间：「读表之时浏览器进程已退出」「PID 已被复用」；有一个监听属于浏览器即算：两个
//     「都在监听」（第 35、42 条）。

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"Metabox-Nexus-PlayerCap/player/coolradio/smtc"
	"Metabox-Nexus-PlayerCap/player/launch"
)

// 第 35 条：设计 3.2 的表逐行。只有最后一行读播放状态、结束与拉起。
func TestEnsureDecisionTable(t *testing.T) {
	cases := []struct {
		name   string
		setup  func(w *world, m *manager)
		check  func(error) bool
		ready  bool
		killed bool
	}{
		{"没有宿主", func(w *world, m *manager) {}, is(ErrNotRunning), false, false},
		{"门禁：WindowsApps 下", func(w *world, m *manager) {
			h, _ := w.cool()
			h.exe = `C:\Program Files\WindowsApps\Cool_1.0_x64__x\cool-radio.exe`
		}, isPackaged, false, false},
		{"门禁：读不到路径", func(w *world, m *manager) { h, _ := w.cool(); h.exe = "" }, is(launch.ErrExeUnknown), false, false},
		{"门禁：两个宿主而其一不过", func(w *world, m *manager) {
			w.cool()
			w.add(&fp{pid: 900, ppid: 4, name: "cool-radio.exe", exe: `D:\WindowsApps\x\cool-radio.exe`, created: 900})
		}, isPackaged, false, false},
		{"两个宿主", func(w *world, m *manager) {
			w.cool()
			w.add(&fp{pid: 900, ppid: 4, name: "COOL-RADIO.EXE", exe: hostExe, created: 900})
		}, is(ErrAmbiguous), false, false},
		{"符合的浏览器进程两个", func(w *world, m *manager) {
			w.cool()
			w.add(&fp{pid: 210, ppid: 100, name: "msedgewebview2.exe", exe: webviewExe, cmd: browserCmd(), created: 1110})
		}, is(ErrAmbiguous), false, false},
		{"找不到浏览器进程", func(w *world, m *manager) {
			w.add(&fp{pid: 100, ppid: 4, name: "cool-radio.exe", exe: hostExe, created: 1000})
		}, is(ErrPortNotReady), false, false},
		{"带本端口且端口通", func(w *world, m *manager) { w.cool(DebugFlag) }, isNil, true, false},
		{"带本端口而端口不通", func(w *world, m *manager) { w.cool(DebugFlag); w.portDown = true }, is(ErrPortNotReady), false, false},
		{"带本端口、端口应答而监听的是别的进程", func(w *world, m *manager) { w.cool(DebugFlag); w.listening = []uint32{9000} }, is(ErrPortNotReady), false, false},
		{"带别的端口 9230", func(w *world, m *manager) { w.cool("--remote-debugging-port=9230") }, is(ErrForeignDebugger), false, false},
		{"带 --remote-debugging-pipe", func(w *world, m *manager) { w.cool("--remote-debugging-pipe") }, is(ErrForeignDebugger), false, false},
		{"自身环境变量已含调试参数", func(w *world, m *manager) {
			w.cool()
			w.env = append(w.env, "webview2_additional_browser_arguments=--remote-debugging-port=9333")
		}, is(ErrForeignDebugger), false, false},
		{"未确认", func(w *world, m *manager) { w.cool(); m.limited = true }, is(ErrRestartLimited), false, false},
		{"9225 被占", func(w *world, m *manager) { w.cool(); w.occupied = true }, is(ErrPortNotReady), false, false},
		{"不带参数", func(w *world, m *manager) { w.cool() }, isNil, true, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := newWorld(t)
			m := w.manager()
			c.setup(w, m)
			r, err := m.ensure(context.Background())
			if !c.check(err) {
				t.Fatalf("ensure = %v", err)
			}
			if c.ready != (r != Ready{}) {
				t.Errorf("Ready = %+v，期望就绪 %v", r, c.ready)
			}
			if killed := w.count("terminate") > 0; killed != c.killed || (w.count("launch") > 0) != c.killed || (w.smtcCalls.Load() > 0) != c.killed {
				t.Errorf("结束 %d 次、拉起 %d 次、读播放状态 %d 次，期望三者都有 = %v", w.count("terminate"), w.count("launch"), w.smtcCalls.Load(), c.killed)
			}
			w.checkClosed()
		})
	}
}

func is(target error) func(error) bool { return func(err error) bool { return errors.Is(err, target) } }
func isNil(err error) bool             { return err == nil }
func isPackaged(err error) bool        { var pe *launch.PackagedError; return errors.As(err, &pe) }

// 带本端口且端口通：交出的是宿主与浏览器进程的 PID 与创建时间。
func TestEnsureReadyIdentities(t *testing.T) {
	w := newWorld(t)
	h, b := w.cool(DebugFlag)
	r, err := w.manager().ensure(context.Background())
	if err != nil || r.Host != h.ident() || r.Browser != b.ident() {
		t.Fatalf("ensure = (%+v, %v)", r, err)
	}
}

// 第 35 条：端口通须证明属于浏览器进程（设计 3.5）：本端口上的 IPv4 监听至少一个、全属于浏览器进程，读表之后浏览器
// 进程的创建时间不变，DevTools 应答。证明不了的都按端口未就绪，不就绪、不结束。
func TestPortOwnedByBrowser(t *testing.T) {
	for name, setup := range map[string]func(w *world, b *fp){
		"别的进程抢先监听":     func(w *world, b *fp) { w.listening = []uint32{9000} },
		"浏览器与别的进程都在监听": func(w *world, b *fp) { w.listening = []uint32{b.pid, 9000} },
		"别的进程与浏览器都在监听": func(w *world, b *fp) { w.listening = []uint32{9000, b.pid} },
		"监听表为空而端口应答":   func(w *world, b *fp) { w.listening = []uint32{} },
		"读不到监听表":       func(w *world, b *fp) { w.listenErr = errors.New("access denied") },
		"读表之时浏览器进程已退出（表里仍是它的进程号）": func(w *world, b *fp) {
			w.listening = []uint32{b.pid}
			w.onListen = func(*world) { b.alive = false }
		},
		"读表之时浏览器的 PID 已被复用": func(w *world, b *fp) {
			w.onListen = func(w *world) {
				if b.alive {
					b.alive = false
					w.add(&fp{pid: b.pid, ppid: b.ppid, name: b.name, exe: b.exe, cmd: b.cmd, created: b.created + 1})
				}
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			_, b := w.cool(DebugFlag)
			setup(w, b)
			if r, err := w.manager().ensure(context.Background()); !errors.Is(err, ErrPortNotReady) || r != (Ready{}) || w.count("terminate") > 0 {
				t.Errorf("ensure = (%+v, %v)，结束 %d 次；期望端口未就绪、不结束", r, err, w.count("terminate"))
			}
		})
	}
	t.Run("正例：只有浏览器进程在监听", func(t *testing.T) {
		w := newWorld(t)
		_, b := w.cool(DebugFlag)
		w.listening = []uint32{b.pid}
		if r, err := w.manager().ensure(context.Background()); err != nil || r.Browser != b.ident() {
			t.Errorf("ensure = (%+v, %v)", r, err)
		}
	})
}

// 第 36 条：门禁先于一切，浏览器进程带本端口且端口通、宿主在 WindowsApps 下 → 门禁的错误、不就绪。
func TestGateBeforeReady(t *testing.T) {
	w := newWorld(t)
	h, _ := w.cool(DebugFlag)
	h.exe = `C:\Program Files\WindowsApps\Cool_1.0_x64__x\cool-radio.exe`
	if r, err := w.manager().ensure(context.Background()); !isPackaged(err) || r != (Ready{}) {
		t.Fatalf("ensure = (%+v, %v)，期望门禁的错误", r, err)
	}
}

// 第 37 条：参数按项比对；浏览器进程按命令行、父进程与创建时间认。
func TestArgumentMatching(t *testing.T) {
	t.Run("92250 不算本端口", func(t *testing.T) {
		w := newWorld(t)
		w.cool("--remote-debugging-port=92250")
		if _, err := w.manager().ensure(context.Background()); !errors.Is(err, ErrForeignDebugger) {
			t.Errorf("ensure = %v", err)
		}
	})
	t.Run("本端口与别的端口同在", func(t *testing.T) {
		w := newWorld(t)
		w.cool(DebugFlag, "--remote-debugging-port=9230")
		if _, err := w.manager().ensure(context.Background()); !errors.Is(err, ErrForeignDebugger) {
			t.Errorf("ensure = %v", err)
		}
	})
	t.Run("webview-exe-name 不分大小写", func(t *testing.T) {
		w := newWorld(t)
		_, b := w.cool(DebugFlag)
		b.cmd = strings.Replace(b.cmd, "--webview-exe-name=cool-radio.exe", "--webview-exe-name=Cool-Radio.EXE", 1)
		if _, err := w.manager().ensure(context.Background()); err != nil {
			t.Errorf("ensure = %v", err)
		}
	})
	for name, mut := range map[string]func(b *fp){
		"带 --type=renderer": func(b *fp) { b.cmd += " --type=renderer" },
		"别的程序的 WebView2":    func(b *fp) { b.cmd = strings.Replace(b.cmd, "cool-radio.exe", "ms-teams.exe", 1) },
		"命令行读不到":            func(b *fp) { b.noCmd = true },
		"创建时间读不到":           func(b *fp) { b.noCreated = true },
		"子串而不是一项": func(b *fp) {
			b.cmd = strings.Replace(b.cmd, "--webview-exe-name=cool-radio.exe", "--webview-exe-name=cool-radio.exe.bak", 1)
		},
		"父进程不是宿主":        func(b *fp) { b.ppid = 4 },
		"父进程号为宿主而早于宿主创建": func(b *fp) { b.created = 900 },
	} {
		t.Run("不算浏览器进程："+name, func(t *testing.T) {
			w := newWorld(t)
			_, b := w.cool(DebugFlag)
			mut(b)
			if _, err := w.manager().ensure(context.Background()); !errors.Is(err, ErrPortNotReady) || w.count("terminate") > 0 {
				t.Errorf("ensure = %v，期望找不到浏览器进程、不结束", err)
			}
		})
	}
	t.Run("早于宿主的同名进程与真正的浏览器进程同在不判歧义", func(t *testing.T) {
		w := newWorld(t)
		_, b := w.cool(DebugFlag)
		w.add(&fp{pid: 700, ppid: 100, name: "msedgewebview2.exe", exe: webviewExe, cmd: b.cmd, created: 950})
		if r, err := w.manager().ensure(context.Background()); err != nil || r.Browser != b.ident() {
			t.Errorf("ensure = (%+v, %v)", r, err)
		}
	})
}

// 第 38 条：执行次序 结束宿主 → 等浏览器进程 → 结束仍在的 → 拉起；浏览器进程在等待内自行退出时不结束它。
func TestRestartOrder(t *testing.T) {
	t.Run("浏览器进程自行退出", func(t *testing.T) {
		w := newWorld(t)
		w.cool()
		if _, err := w.manager().ensure(context.Background()); err != nil {
			t.Fatal(err)
		}
		got := slices.DeleteFunc(slices.Clone(w.calls), func(c string) bool { return strings.HasPrefix(c, "open") })
		want := []string{"terminate 100", "wait 8s", "wait 5s", "launch"}
		if !slices.Equal(got, want) {
			t.Errorf("次序 %v，期望 %v", got, want)
		}
	})
	t.Run("浏览器进程不自行退出", func(t *testing.T) {
		w := newWorld(t)
		_, b := w.cool()
		b.exitsWithHost = false
		if _, err := w.manager().ensure(context.Background()); err != nil {
			t.Fatal(err)
		}
		got := slices.DeleteFunc(slices.Clone(w.calls), func(c string) bool { return strings.HasPrefix(c, "open") })
		want := []string{"terminate 100", "wait 8s", "wait 5s", "terminate 200", "wait 3s", "launch"}
		if !slices.Equal(got, want) {
			t.Errorf("次序 %v，期望 %v", got, want)
		}
	})
}

// 第 39 条：计划的构成（快照表驱动）。括号内为父进程号与创建时间。
func TestPlanComposition(t *testing.T) {
	base := func(w *world) {
		w.add(&fp{pid: 100, ppid: 4, name: "cool-radio.exe", exe: hostExe, created: 1000})
		w.add(&fp{pid: 200, ppid: 100, name: "msedgewebview2.exe", exe: webviewExe, cmd: browserCmd(), created: 1100})
		w.add(&fp{pid: 300, ppid: 200, name: "msedgewebview2.exe", exe: webviewExe, cmd: "--type=renderer", created: 1200})
		w.add(&fp{pid: 400, ppid: 300, name: "msedgewebview2.exe", exe: webviewExe, cmd: "--type=utility", created: 1300})
		// 别的程序的 WebView2（父进程 810 在、命令行不同），任何情形都不结束。
		w.add(&fp{pid: 810, ppid: 4, name: "ms-teams.exe", exe: `C:\Teams\ms-teams.exe`, created: 100})
		w.add(&fp{pid: 800, ppid: 810, name: "msedgewebview2.exe", exe: webviewExe, cmd: strings.Replace(browserCmd(), "cool-radio.exe", "ms-teams.exe", 1), created: 200})
		// 遗留的浏览器进程 500：父进程 50 已不在、早于宿主、命令行与 200 相同；其子进程 501。
		w.add(&fp{pid: 500, ppid: 50, name: "msedgewebview2.exe", exe: webviewExe, cmd: browserCmd(), created: 900})
		w.add(&fp{pid: 501, ppid: 500, name: "msedgewebview2.exe", exe: webviewExe, cmd: "--type=crashpad-handler", created: 950})
	}
	legacy := func(f func(p *fp)) func(w *world) {
		return func(w *world) { base(w); f(w.find(500)) }
	}
	// reuse：快照之后、打开 pid 的句柄之前，原进程退出，PID 换成 q。
	reuse := func(pid uint32, q fp) func(w *world) {
		return func(w *world) {
			base(w)
			w.onOpen = map[uint32]func(*world){pid: func(w *world) {
				w.find(pid).alive = false
				q.pid = pid
				w.add(&q)
			}}
		}
	}
	cases := []struct {
		name string
		f    func(w *world)
		want []uint32
	}{
		{"正例", base, []uint32{100, 200, 300, 400, 500, 501}},
		{"早于宿主、父进程号为宿主 PID 的按遗留的浏览器进程纳入", func(w *world) {
			base(w)
			w.add(&fp{pid: 700, ppid: 100, name: "msedgewebview2.exe", exe: webviewExe, cmd: browserCmd(), created: 950})
		}, []uint32{100, 200, 300, 400, 500, 501, 700}},
		{"孤儿进程的父进程号等于浏览器 PID 而创建更早", func(w *world) {
			base(w)
			w.add(&fp{pid: 600, ppid: 200, name: "other.exe", exe: `C:\other.exe`, created: 1050})
			w.add(&fp{pid: 601, ppid: 600, name: "other.exe", exe: `C:\other.exe`, created: 1060})
		}, []uint32{100, 200, 300, 400, 500, 501}},
		{"遗留的：user-data-dir 不同", legacy(func(p *fp) { p.cmd = strings.Replace(p.cmd, "EBWebView", "Other", 1) }), []uint32{100, 200, 300, 400}},
		{"遗留的：没有 user-data-dir", legacy(func(p *fp) { p.cmd = strings.Replace(p.cmd, `--user-data-dir="`+udd+`"`, "", 1) }), []uint32{100, 200, 300, 400}},
		{"当前浏览器进程没有 user-data-dir", func(w *world) {
			base(w)
			b := w.find(200)
			b.cmd = strings.Replace(b.cmd, `--user-data-dir="`+udd+`"`, "", 1)
		}, []uint32{100, 200, 300, 400}},
		{"遗留的：晚于宿主创建", legacy(func(p *fp) { p.created = 1050 }), []uint32{100, 200, 300, 400}},
		{"遗留的：父进程仍在且早于它创建", func(w *world) {
			base(w)
			w.add(&fp{pid: 50, ppid: 4, name: "other.exe", exe: `C:\other.exe`, created: 800})
		}, []uint32{100, 200, 300, 400}},
		{"遗留的：父进程的创建时间读不到", func(w *world) {
			base(w)
			w.add(&fp{pid: 50, ppid: 4, name: "other.exe", exe: `C:\other.exe`, created: 1000, noCreated: true})
		}, []uint32{100, 200, 300, 400}},
		{"遗留的：带 --type=", legacy(func(p *fp) { p.cmd += " --type=gpu-process" }), []uint32{100, 200, 300, 400}},
		{"遗留的：别的程序", legacy(func(p *fp) { p.cmd = strings.Replace(p.cmd, "cool-radio.exe", "ms-teams.exe", 1) }), []uint32{100, 200, 300, 400}},
		{"遗留的：开不了句柄", legacy(func(p *fp) { p.noOpen = true }), []uint32{100, 200, 300, 400}},
		{"遗留的：命令行读不到", legacy(func(p *fp) { p.noCmd = true }), []uint32{100, 200, 300, 400}},
		{"300 开不了句柄", func(w *world) { base(w); w.find(300).noOpen = true }, []uint32{100, 200, 500, 501}},
		// 快照里 300 的父进程是 200；打开 300 之前它退出、PID 被复用。归属按句柄上读的父进程号、创建时间与映像名判定，
		// 不符的与只经它才连上的 400 都不进计划。
		{"打开之前 PID 被复用：无关进程（父 4、更晚创建、别的映像名）",
			reuse(300, fp{ppid: 4, name: "editor.exe", exe: `C:\Tools\editor.exe`, created: 99999}), []uint32{100, 200, 500, 501}},
		{"打开之前 PID 被复用：别的程序的 msedgewebview2.exe（父 810）",
			reuse(300, fp{ppid: 810, name: "msedgewebview2.exe", exe: webviewExe, cmd: "--type=renderer --webview-exe-name=ms-teams.exe", created: 99999}), []uint32{100, 200, 500, 501}},
		{"打开之前 PID 被复用：只有父进程号不符（父 4）",
			reuse(300, fp{ppid: 4, name: "msedgewebview2.exe", exe: webviewExe, created: 99999}), []uint32{100, 200, 500, 501}},
		{"打开之前 PID 被复用：只有映像名不符（父 200、更晚创建）",
			reuse(300, fp{ppid: 200, name: "cmd.exe", exe: `C:\Windows\System32\cmd.exe`, created: 99999}), []uint32{100, 200, 500, 501}},
		{"打开之前 PID 由浏览器新起的子进程取得（父 200、更晚创建、同名）：纳入，早于它创建的 400 不纳入",
			reuse(300, fp{ppid: 200, name: "msedgewebview2.exe", exe: webviewExe, created: 99999}), []uint32{100, 200, 300, 500, 501}},
		{"打开之前 400 的 PID 被复用（父 4）",
			reuse(400, fp{ppid: 4, name: "msedgewebview2.exe", exe: webviewExe, created: 99999}), []uint32{100, 200, 300, 500, 501}},
		{"打开之前遗留的浏览器进程的 PID 被复用（命令行同 500）",
			reuse(500, fp{ppid: 4, name: "msedgewebview2.exe", exe: webviewExe, cmd: browserCmd(), created: 99999}), []uint32{100, 200, 300, 400}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := newWorld(t)
			c.f(w)
			for _, p := range w.procs {
				// 宿主之外都不自行退出、结束也不退出：计划里每一个都会被结束一次，便于读出计划。
				p.exitsWithHost, p.survives = false, p.name != "cool-radio.exe"
			}
			if _, err := w.manager().ensure(context.Background()); err != nil && !errors.Is(err, ErrRestartLimited) {
				t.Fatalf("ensure = %v", err)
			}
			var got []uint32
			for _, c := range w.calls {
				if pid, ok := strings.CutPrefix(c, "terminate "); ok {
					got = append(got, atoi(pid))
				}
			}
			slices.Sort(got)
			if !slices.Equal(got, c.want) {
				t.Errorf("结束了 %v，期望 %v", got, c.want)
			}
			w.checkClosed()
		})
	}
}

func atoi(s string) uint32 {
	var n uint32
	for _, c := range s {
		n = n*10 + uint32(c-'0')
	}
	return n
}

// 第 39 条：宿主或浏览器进程开不了句柄 → 放弃重启，不结束任何进程、不拉起。
func TestPlanAbortsWhenHostOrBrowserUnreadable(t *testing.T) {
	for _, pid := range []uint32{100, 200} {
		w := newWorld(t)
		w.cool()
		w.find(pid).noOpen = true
		if _, err := w.manager().ensure(context.Background()); err == nil {
			t.Errorf("%d 开不了句柄：ensure 没有报错", pid)
		}
		if w.count("terminate") > 0 || w.count("launch") > 0 {
			t.Errorf("%d 开不了句柄：%v", pid, w.calls)
		}
		w.checkClosed()
	}
}

// 第 39 条：定计划之后，快照里出现别的程序的 msedgewebview2.exe、PID 与计划里某个相同而创建时间不同 → 不结束它：
// 结束只在定计划时开的句柄上。渲染进程 300 在等宿主退出期间退出，PID 300 随即被别的程序取得。
func TestPIDReuseAfterPlanIsSpared(t *testing.T) {
	w := newWorld(t)
	w.cool()
	for _, p := range w.procs {
		p.exitsWithHost = false
		p.survives = p.pid != 300
	}
	var reused *fp
	m := w.manager()
	waitExit := m.ops.waitExit
	m.ops.waitExit = func(ctx context.Context, hs []handle, d time.Duration) []handle {
		if reused == nil && d == hostExitWait {
			w.find(300).alive = false
			reused = w.add(&fp{pid: 300, ppid: 4, name: "msedgewebview2.exe", exe: `C:\Teams\msedgewebview2.exe`, cmd: "--webview-exe-name=ms-teams.exe", created: 99999})
		}
		return waitExit(ctx, hs, d)
	}
	_, _ = m.ensure(context.Background())
	if !reused.alive || slices.Contains(w.calls, "terminate 300") {
		t.Errorf("结束了 PID 复用之后别的程序的进程：%v", w.calls)
	}
}

// 第 40 条：结束之前复核，两次扫描之间宿主换了（PID 或创建时间不同）→ ErrAmbiguous，不结束、不拉起。
func TestRecheckBeforeTerminate(t *testing.T) {
	for name, swap := range map[string]func(h *fp){
		"创建时间不同": func(h *fp) { h.created = 1001 },
		"PID 不同": func(h *fp) { h.pid = 104 },
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			h, _ := w.cool()
			w.onSnapshot = map[int]func(*world){2: func(*world) { swap(h) }}
			if _, err := w.manager().ensure(context.Background()); !errors.Is(err, ErrAmbiguous) {
				t.Fatalf("ensure = %v", err)
			}
			if w.count("terminate") > 0 || w.count("launch") > 0 {
				t.Errorf("复核不过仍动了：%v", w.calls)
			}
			w.checkClosed()
		})
	}
	t.Run("浏览器进程的命令行变了", func(t *testing.T) {
		w := newWorld(t)
		_, b := w.cool()
		w.onSnapshot = map[int]func(*world){2: func(*world) { b.cmd += " --foo" }}
		if _, err := w.manager().ensure(context.Background()); !errors.Is(err, ErrAmbiguous) || w.count("terminate") > 0 {
			t.Fatalf("ensure = %v，%v", err, w.calls)
		}
	})
	t.Run("宿主的参数变了", func(t *testing.T) {
		w := newWorld(t)
		h, _ := w.cool()
		w.onSnapshot = map[int]func(*world){2: func(*world) { h.args = nil }}
		if _, err := w.manager().ensure(context.Background()); !errors.Is(err, ErrAmbiguous) || w.count("terminate") > 0 {
			t.Fatalf("ensure = %v，%v", err, w.calls)
		}
	})
}

// 第 41 条：拉起参数。原参数原样带上、不增项；工作目录为 exe 所在目录；环境变量只交给子进程。
func TestLaunchParameters(t *testing.T) {
	for _, c := range []struct {
		name string
		env  []string
		want string
	}{
		{"原无", []string{"PATH=x"}, envArgs + "=" + DebugFlag},
		{"原为 --foo（键写作小写）", []string{"PATH=x", "webview2_additional_browser_arguments=--foo"}, "webview2_additional_browser_arguments=--foo " + DebugFlag},
		{"原为空", []string{"WEBVIEW2_ADDITIONAL_BROWSER_ARGUMENTS="}, envArgs + "=" + DebugFlag},
	} {
		t.Run(c.name, func(t *testing.T) {
			before, had := os.LookupEnv(envArgs)
			w := newWorld(t)
			w.cool()
			w.env = append(slices.Clone(c.env), "WEBVIEW2_USER_DATA_FOLDER=y")
			if _, err := w.manager().ensure(context.Background()); err != nil {
				t.Fatal(err)
			}
			l := w.launches[0]
			if l.exe != hostExe || !slices.Equal(l.args, []string{"--hidden"}) || l.dir != `C:\Users\u\AppData\Local\COOL Radio` {
				t.Errorf("拉起 %+v", l)
			}
			var keys []string
			for _, kv := range l.env {
				if k, _, _ := strings.Cut(kv, "="); strings.EqualFold(k, envArgs) {
					keys = append(keys, kv)
				}
			}
			if !slices.Equal(keys, []string{c.want}) {
				t.Errorf("环境变量 %v，期望恰为 %q", keys, c.want)
			}
			if !slices.Contains(l.env, "WEBVIEW2_USER_DATA_FOLDER=y") || !slices.Contains(l.env, "PATH=x") && c.name != "原为空" {
				t.Errorf("别的环境变量被动了：%v", l.env)
			}
			if after, has := os.LookupEnv(envArgs); after != before || has != had {
				t.Errorf("本进程的环境被改了：%q", after)
			}
		})
	}
}

// debugEnv 只留一个该键；值里已有别的参数的原样保留。
func TestDebugEnv(t *testing.T) {
	got := debugEnv([]string{"A=1", "WEBVIEW2_ADDITIONAL_BROWSER_ARGUMENTS=--a --b", "webview2_additional_browser_arguments=--c", "=C:=C:\\"})
	want := []string{"A=1", "WEBVIEW2_ADDITIONAL_BROWSER_ARGUMENTS=--a --b " + DebugFlag, "=C:=C:\\"}
	if !slices.Equal(got, want) {
		t.Errorf("debugEnv = %q，期望 %q", got, want)
	}
}

// restartOnce 放一个常规打开的 COOL Radio，ensure 重启它一次并确认。
func restartOnce(t *testing.T, w *world, m *manager) {
	t.Helper()
	for _, p := range w.procs {
		p.alive = false
	}
	w.cool()
	before := w.count("launch")
	if _, err := m.ensure(context.Background()); err != nil {
		t.Fatalf("重启一个常规打开的实例：%v", err)
	}
	if w.count("launch") != before+1 || m.limited {
		t.Fatalf("没有重启并确认：拉起 %d 次，limited=%v", w.count("launch")-before, m.limited)
	}
}

// 第 42 条：确认只认令牌所指的宿主。
func TestConfirmByToken(t *testing.T) {
	t.Run("令牌所指的宿主带参数、端口通 → 清除", func(t *testing.T) {
		w := newWorld(t)
		m := w.manager()
		restartOnce(t, w, m)
		if m.token != w.hostAlive().ident() || !m.tokenValid {
			t.Errorf("令牌 %+v，宿主 %+v", m.token, w.hostAlive().ident())
		}
	})
	t.Run("该宿主不带参数 → 不清除，之后任何不带参数的实例都 ErrRestartLimited", func(t *testing.T) {
		w := newWorld(t)
		w.stripFlag = true
		m := w.manager()
		w.cool()
		if _, err := m.ensure(context.Background()); !errors.Is(err, ErrRestartLimited) || !m.limited {
			t.Fatalf("ensure = %v，limited=%v", err, m.limited)
		}
		for range 3 {
			if _, err := m.ensure(context.Background()); !errors.Is(err, ErrRestartLimited) {
				t.Fatalf("之后的一轮：%v", err)
			}
		}
		w.hostAlive().alive = false
		w.cool()
		if _, err := m.ensure(context.Background()); !errors.Is(err, ErrRestartLimited) || w.count("launch") != 1 {
			t.Fatalf("常规重开：%v，拉起 %d 次", err, w.count("launch"))
		}
	})
	t.Run("端口在等待期之后才通 → 之后的一轮清除", func(t *testing.T) {
		w := newWorld(t)
		w.portDown = true
		m := w.manager()
		w.cool()
		if _, err := m.ensure(context.Background()); !errors.Is(err, ErrPortNotReady) || !m.limited {
			t.Fatalf("端口不通：%v，limited=%v", err, m.limited)
		}
		w.portDown = false
		if _, err := m.ensure(context.Background()); err != nil || m.limited {
			t.Fatalf("端口通了：%v，limited=%v", err, m.limited)
		}
	})
	// 反例，均不清除、令牌失效。
	t.Run("令牌所指的宿主在端口通之前退出，继承了环境变量的实例接替", func(t *testing.T) {
		w := newWorld(t)
		w.portDown = true
		m := w.manager()
		w.cool()
		_, _ = m.ensure(context.Background())
		w.quit()
		h := w.add(&fp{pid: 7000, ppid: 4, name: "cool-radio.exe", exe: hostExe, created: 99999999})
		w.add(&fp{pid: 7004, ppid: 7000, name: "msedgewebview2.exe", exe: webviewExe, cmd: browserCmd(DebugFlag), created: 99999999})
		w.portDown = false
		if r, err := m.ensure(context.Background()); err != nil || r.Host != h.ident() {
			t.Fatalf("接替的实例照常可读：(%+v, %v)", r, err)
		}
		if !m.limited || m.tokenValid {
			t.Errorf("接替的实例确认了重启：limited=%v tokenValid=%v", m.limited, m.tokenValid)
		}
	})
	t.Run("PID 与令牌相同而创建时间不同", func(t *testing.T) {
		w := newWorld(t)
		w.portDown = true
		m := w.manager()
		w.cool()
		_, _ = m.ensure(context.Background())
		h := w.hostAlive()
		h.alive = false
		w.add(&fp{pid: h.pid, ppid: h.ppid, name: "cool-radio.exe", exe: hostExe, created: h.created + 1})
		for _, p := range w.procs {
			if p.alive && p.ppid == h.pid && p.name == "msedgewebview2.exe" {
				p.created = h.created + 2
			}
		}
		w.portDown = false
		_, _ = m.ensure(context.Background())
		if !m.limited || m.tokenValid {
			t.Errorf("PID 复用的实例确认了重启：limited=%v tokenValid=%v", m.limited, m.tokenValid)
		}
	})
	t.Run("中转 cmd 之下找不到宿主（已交给别的实例）", func(t *testing.T) {
		w := newWorld(t)
		w.handedOff = true
		m := w.manager()
		w.cool()
		_, _ = m.ensure(context.Background())
		if !m.limited || m.tokenValid {
			t.Errorf("找不到宿主仍认了令牌：limited=%v tokenValid=%v", m.limited, m.tokenValid)
		}
	})
	t.Run("中转 PID 之下的 cool-radio.exe 早于中转创建", func(t *testing.T) {
		w := newWorld(t)
		w.handedOff = true
		w.onLaunch = func(w *world) {
			relay := w.nextPID - 4 // start 先取中转的 PID，再取宿主的
			w.add(&fp{pid: w.newPID(), ppid: relay, name: "cool-radio.exe", exe: hostExe, created: 10})
		}
		m := w.manager()
		w.cool()
		_, _ = m.ensure(context.Background())
		if m.tokenValid {
			t.Errorf("把 PID 复用之前留下的 cool-radio.exe 认作令牌：%+v", m.token)
		}
	})
	t.Run("9225 未被占用、重启之后别的进程抢先监听：拉起的浏览器带参数、端口应答 → 不确认、不续播", func(t *testing.T) {
		w := newWorld(t)
		w.smtcStatus = smtc.Playing
		w.onLaunch = func(w *world) { w.listening = []uint32{9000} }
		m := w.manager()
		w.cool()
		for i := range 3 {
			if r, err := m.ensure(context.Background()); !errors.Is(err, ErrPortNotReady) || r != (Ready{}) {
				t.Fatalf("第 %d 轮 ensure = (%+v, %v)，期望端口未就绪", i+1, r, err)
			}
		}
		h := w.hostAlive()
		if !m.limited || !m.tokenValid || m.token != h.ident() || w.count("launch") != 1 {
			t.Fatalf("limited=%v tokenValid=%v 令牌 %+v，拉起 %d 次", m.limited, m.tokenValid, m.token, w.count("launch"))
		}
		b := w.flaggedBrowser()
		if _, ok := m.pendingResume(Ready{Host: h.ident(), Browser: b.ident()}); ok {
			t.Error("端口属于别的进程也要续播")
		}
	})
	t.Run("退回直接启动时令牌即被拉起的进程", func(t *testing.T) {
		w := newWorld(t)
		w.direct = true
		m := w.manager()
		restartOnce(t, w, m)
	})
}

// 第 43 条：确认之后，主播以常规方式打开的新实例（不带参数）照常再重启一次；反复多次，每个新实例各一次。
func TestRestartAgainAfterConfirm(t *testing.T) {
	w := newWorld(t)
	m := w.manager()
	for i := range 4 {
		restartOnce(t, w, m)
		for range 3 {
			if _, err := m.ensure(context.Background()); err != nil {
				t.Fatalf("第 %d 次重启之后：%v", i+1, err)
			}
		}
	}
	if w.count("launch") != 4 {
		t.Errorf("拉起 %d 次，期望 4 次", w.count("launch"))
	}
}

// 第 44 条：拉起失败 → 保持未确认；结束后仍有进程未退出 → 照常拉起并 Warn 一次，保持未确认。
func TestLaunchFailureAndSurvivors(t *testing.T) {
	t.Run("拉起失败", func(t *testing.T) {
		w := newWorld(t)
		w.launchErr = errors.New("cmd.exe exited with code 1")
		m := w.manager()
		w.cool()
		if _, err := m.ensure(context.Background()); err == nil || !m.limited {
			t.Fatalf("ensure = %v，limited=%v", err, m.limited)
		}
		w.launchErr = nil
		w.cool()
		if _, err := m.ensure(context.Background()); !errors.Is(err, ErrRestartLimited) {
			t.Fatalf("之后的常规打开：%v", err)
		}
	})
	t.Run("结束后仍有进程未退出", func(t *testing.T) {
		w := newWorld(t)
		_, b := w.cool()
		b.exitsWithHost, b.survives = false, true
		w.stripFlag = true // 浏览器进程未退出，新实例沿用旧浏览器进程、没带上参数
		m := w.manager()
		if _, err := m.ensure(context.Background()); !errors.Is(err, ErrRestartLimited) || !m.limited {
			t.Fatalf("ensure = %v，limited=%v", err, m.limited)
		}
		if w.count("launch") != 1 {
			t.Errorf("拉起 %d 次，期望照常拉起一次", w.count("launch"))
		}
	})
}

// 第 45 条：调用次序 门禁 → 复核 → 结束宿主；未确认在结束之前置上（结束失败也保持）。
func TestRestartSequenceGuards(t *testing.T) {
	t.Run("复核在结束之前", func(t *testing.T) {
		w := newWorld(t)
		w.cool()
		m := w.manager()
		snapsAtTerminate := 0
		terminate := m.ops.terminate
		m.ops.terminate = func(hs []handle) error {
			if snapsAtTerminate == 0 {
				snapsAtTerminate = w.snapshots
			}
			if !m.limited {
				t.Error("结束宿主之前没有置未确认")
			}
			return terminate(hs)
		}
		if _, err := m.ensure(context.Background()); err != nil {
			t.Fatal(err)
		}
		if snapsAtTerminate < 2 {
			t.Errorf("结束之前只扫描了 %d 次，期望判定一次、复核一次", snapsAtTerminate)
		}
	})
	t.Run("计划里有进程过不了门禁", func(t *testing.T) {
		w := newWorld(t)
		w.cool()
		w.find(300).exe = `C:\Program Files\WindowsApps\x\msedgewebview2.exe`
		m := w.manager()
		if _, err := m.ensure(context.Background()); !isPackaged(err) || w.count("terminate") > 0 || m.limited {
			t.Fatalf("ensure = %v，%v，limited=%v", err, w.calls, m.limited)
		}
		w.checkClosed()
	})
	t.Run("结束宿主失败 → 保持未确认", func(t *testing.T) {
		w := newWorld(t)
		w.cool()
		m := w.manager()
		m.ops.terminate = func([]handle) error { return errors.New("access denied") }
		if _, err := m.ensure(context.Background()); err == nil || !m.limited || w.count("launch") > 0 {
			t.Fatalf("ensure = %v，limited=%v，%v", err, m.limited, w.calls)
		}
		if _, err := m.ensure(context.Background()); !errors.Is(err, ErrRestartLimited) {
			t.Fatalf("之后：%v", err)
		}
	})
}

// userDataDir 的几种写法。
func TestUserDataDir(t *testing.T) {
	for cmd, want := range map[string]string{
		`x --user-data-dir="C:\a b\EBWebView" --y`: `C:\a b\EBWebView`,
		`x "--user-data-dir=C:\a b\EBWebView" --y`: `C:\a b\EBWebView`,
		`x --user-data-dir=C:\a\EBWebView\ --y`:    `C:\a\EBWebView`,
		`x --user-data-dir=C:\a\..\b`:              `C:\b`,
	} {
		if got, ok := userDataDir(cmd); !ok || got != want {
			t.Errorf("userDataDir(%q) = (%q, %v)，期望 %q", cmd, got, ok, want)
		}
	}
	for _, cmd := range []string{`x`, `x --user-data-dir=`, `x --user-data-dir=a --user-data-dir=b`, `x --not-user-data-dir=a`} {
		if got, ok := userDataDir(cmd); ok {
			t.Errorf("userDataDir(%q) = %q，期望没有", cmd, got)
		}
	}
}
