package watchdog

// 本文件是重启用例共用的假世界：一组假进程与对它们的假操作（设计 7.1）。不碰真进程、端口与系统环境。不含用例。

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"Metabox-Nexus-PlayerCap/player/coolradio/smtc"
	"Metabox-Nexus-PlayerCap/player/launch"
)

const (
	hostExe    = `C:\Users\u\AppData\Local\COOL Radio\cool-radio.exe`
	webviewExe = `C:\Program Files (x86)\Microsoft\EdgeWebView\Application\158.0.4370.61\msedgewebview2.exe`
	udd        = `C:\Users\u\AppData\Local\top.cooltv.radio\EBWebView`
)

// browserCmd 是 COOL Radio 的 WebView2 浏览器进程的命令行，extra 追加在末尾。
func browserCmd(extra ...string) string {
	return strings.Join(append([]string{`"` + webviewExe + `"`, "--embedded-browser-webview=1", "--webview-exe-name=cool-radio.exe",
		`--user-data-dir="` + udd + `"`, "--disable-features=HardwareMediaKeyHandling"}, extra...), " ")
}

// fp 是一个假进程。
type fp struct {
	pid, ppid     uint32
	name, exe     string
	cmd           string
	args          []string // 宿主的原参数
	created       uint64
	alive         bool
	noOpen        bool // 开不了句柄
	noCreated     bool // 读不到创建时间（PROCESS_QUERY_LIMITED_INFORMATION）
	noCmd         bool // 读不到命令行
	exitsWithHost bool // 宿主结束后，在等待里自行退出（浏览器进程收尾）
	survives      bool // TerminateProcess 不生效
	pendingExit   bool
}

func (p *fp) ident() Ident { return Ident{PID: p.pid, Created: p.created} }

type launchCall struct {
	exe, dir string
	args     []string
	env      []string
}

// world 是假世界。calls 按次序记下有副作用或要核对次序的操作。
type world struct {
	t        *testing.T
	procs    []*fp
	env      []string
	portDown bool
	occupied bool
	// listening 是本端口的监听表（进程号）；nil 时按默认：端口通（!portDown）且有带本端口参数的浏览器进程时为它一个。
	// 非 nil 时 DevTools 照常应答（应答的是表里的进程）。listenErr 为读表失败；onListen 在读表之前调用。
	listening  []uint32
	listenErr  error
	onListen   func(w *world)
	clock      time.Time
	calls      []string
	terminated []Ident
	launches   []launchCall
	launchErr  error
	direct     bool // 拉起时退回直接启动
	stripFlag  bool // 拉起的浏览器进程没带上本端口参数（环境变量没传到）
	handedOff  bool // 拉起的宿主把参数交给已有实例后退出（找不到令牌）
	onLaunch   func(w *world)
	onSnapshot map[int]func(w *world)    // 第 n 次快照之前
	onOpen     map[uint32]func(w *world) // 首次打开该 PID 的句柄之前
	snapshots  int
	handles    map[uintptr]*fp
	nextH      uintptr
	closed     int
	opened     int
	nextPID    uint32
	// SMTC 的替身：返回 smtcStatus / smtcErr，先睡 smtcDelay；读取在 readResume 起的 goroutine 里，计数经原子操作。
	smtcStatus smtc.Status
	smtcErr    error
	smtcDelay  time.Duration
	smtcCalls  atomic.Int32
	onSMTC     func() // 读取之时（替身的 goroutine 里）调用
}

func newWorld(t *testing.T) *world {
	return &world{t: t, clock: time.Date(2026, 12, 15, 20, 0, 0, 0, time.UTC), handles: map[uintptr]*fp{}, nextPID: 5000,
		env: []string{"PATH=C:\\Windows", "SystemRoot=C:\\Windows"}, smtcStatus: smtc.Paused}
}

func (w *world) add(p *fp) *fp {
	p.alive = true
	w.procs = append(w.procs, p)
	return p
}

func (w *world) find(pid uint32) *fp {
	for _, p := range w.procs {
		if p.alive && p.pid == pid {
			return p
		}
	}
	return nil
}

// cool 放一个常规打开的 COOL Radio：宿主 100（创建 1000）→ 浏览器 200（1100）→ 渲染 300（1200）→ 400（1300）。
// extra 追加在浏览器进程的命令行末尾。
func (w *world) cool(extra ...string) (host, browser *fp) {
	host = w.add(&fp{pid: 100, ppid: 4, name: "cool-radio.exe", exe: hostExe, args: []string{"--hidden"}, created: 1000})
	browser = w.add(&fp{pid: 200, ppid: 100, name: "msedgewebview2.exe", exe: webviewExe, cmd: browserCmd(extra...), created: 1100, exitsWithHost: true})
	w.add(&fp{pid: 300, ppid: 200, name: "msedgewebview2.exe", exe: webviewExe, cmd: `"` + webviewExe + `" --type=renderer --webview-exe-name=cool-radio.exe`, created: 1200, exitsWithHost: true})
	w.add(&fp{pid: 400, ppid: 300, name: "msedgewebview2.exe", exe: webviewExe, cmd: `"` + webviewExe + `" --type=utility`, created: 1300, exitsWithHost: true})
	return host, browser
}

func (w *world) hostAlive() *fp {
	for _, p := range w.procs {
		if p.alive && p.name == "cool-radio.exe" {
			return p
		}
	}
	return nil
}

// quit 让存活的宿主连同它的子进程退出（端口随浏览器进程一起释放）。
func (w *world) quit() {
	h := w.hostAlive()
	for _, p := range w.procs {
		if p.alive && (p == h || p.ppid == h.pid) {
			p.alive = false
		}
	}
}

func (w *world) manager() *manager {
	return &manager{ops: w.ops()}
}

func (w *world) ops() operations {
	return operations{
		snapshot: func() ([]proc, error) {
			w.snapshots++
			if f := w.onSnapshot[w.snapshots]; f != nil {
				f(w)
			}
			var out []proc
			for _, p := range w.procs {
				if p.alive {
					out = append(out, proc{PID: p.pid, PPID: p.ppid, Name: p.name})
				}
			}
			return out, nil
		},
		exePath: func(pid uint32) string {
			if p := w.find(pid); p != nil {
				return p.exe
			}
			return ""
		},
		created: func(pid uint32) (uint64, error) {
			p := w.find(pid)
			if p == nil {
				return 0, errors.New("no such process")
			}
			if p.noCreated {
				return 0, errors.New("access denied")
			}
			return p.created, nil
		},
		cmdline: func(pid uint32) (string, error) {
			p := w.find(pid)
			if p == nil || p.noCmd {
				return "", errors.New("cannot read command line")
			}
			return p.cmd, nil
		},
		hostArgs: func(pid uint32, exe string) ([]string, error) {
			p := w.find(pid)
			if p == nil || !strings.EqualFold(p.exe, exe) {
				return nil, ErrAmbiguous
			}
			return slices.Clone(p.args), nil
		},
		environ:  func() []string { return slices.Clone(w.env) },
		portUp:   func(context.Context) bool { return w.listening != nil || !w.portDown && w.flaggedBrowser() != nil },
		occupied: func(context.Context) bool { return w.occupied },
		listeners: func() ([]uint32, error) {
			if w.onListen != nil {
				w.onListen(w)
			}
			if w.listening != nil || w.listenErr != nil {
				return slices.Clone(w.listening), w.listenErr
			}
			if b := w.flaggedBrowser(); b != nil && !w.portDown {
				return []uint32{b.pid}, nil
			}
			return nil, nil
		},
		open: func(pid uint32) (handle, error) {
			w.calls = append(w.calls, fmt.Sprintf("open %d", pid))
			if f := w.onOpen[pid]; f != nil {
				delete(w.onOpen, pid)
				f(w)
			}
			p := w.find(pid)
			if p == nil || p.noOpen {
				return handle{}, errors.New("cannot open process")
			}
			w.nextH++
			w.handles[w.nextH] = p
			w.opened++
			return handle{h: w.nextH, pid: p.pid, ppid: p.ppid, created: p.created, exe: p.exe}, nil
		},
		terminate: func(hs []handle) error {
			for _, h := range hs {
				p := w.handles[h.h]
				w.calls = append(w.calls, fmt.Sprintf("terminate %d", h.pid))
				if p == nil {
					w.t.Errorf("在已关闭或不存在的句柄上结束进程 %d", h.pid)
					continue
				}
				if !p.alive || p.survives {
					continue
				}
				p.alive = false
				w.terminated = append(w.terminated, p.ident())
				if p.name == "cool-radio.exe" {
					for _, q := range w.procs {
						if q.alive && q.exitsWithHost {
							q.pendingExit = true
						}
					}
				}
			}
			return nil
		},
		waitExit: func(_ context.Context, hs []handle, d time.Duration) []handle {
			w.calls = append(w.calls, fmt.Sprintf("wait %v", d))
			var alive []handle
			for _, h := range hs {
				p := w.handles[h.h]
				if p != nil && p.alive && p.pendingExit {
					p.alive = false
				}
				if p != nil && p.alive {
					alive = append(alive, h)
				}
			}
			return alive
		},
		closeAll: func(hs []handle) {
			for _, h := range hs {
				if _, ok := w.handles[h.h]; ok {
					delete(w.handles, h.h)
					w.closed++
				}
			}
		},
		launch: func(exe string, args []string, dir string, env []string) (bool, launch.Spawned, error) {
			w.calls = append(w.calls, "launch")
			w.launches = append(w.launches, launchCall{exe: exe, dir: dir, args: slices.Clone(args), env: slices.Clone(env)})
			if w.launchErr != nil {
				return false, launch.Spawned{}, w.launchErr
			}
			return w.start(exe, args, env)
		},
		wait: func(ctx context.Context, d time.Duration) error {
			w.clock = w.clock.Add(d)
			return ctx.Err()
		},
		now: func() time.Time { return w.clock },
		readPlaybackStatus: func() (smtc.Status, error) {
			w.smtcCalls.Add(1)
			if w.onSMTC != nil {
				w.onSMTC()
			}
			time.Sleep(w.smtcDelay)
			return w.smtcStatus, w.smtcErr
		},
	}
}

// flaggedBrowser 返回带本端口参数的存活浏览器进程，没有为 nil。
func (w *world) flaggedBrowser() *fp {
	for _, p := range w.procs {
		if p.alive && p.name == "msedgewebview2.exe" && slices.Contains(strings.Fields(p.cmd), DebugFlag) {
			return p
		}
	}
	return nil
}

// start 模拟 DetachedEnv：经中转时中转 cmd（随即退出）拉起宿主，宿主拉起浏览器进程；浏览器进程的命令行按环境变量
// 带上参数（stripFlag 时不带）。handedOff 时宿主把参数交给已有实例后退出。
func (w *world) start(exe string, args []string, env []string) (bool, launch.Spawned, error) {
	t := uint64(w.clock.Sub(time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)) / time.Millisecond)
	relay := w.newPID()
	var extra []string
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok && strings.EqualFold(k, envArgs) && !w.stripFlag {
			extra = strings.Fields(v)
		}
	}
	parent := relay
	if w.direct {
		parent = 4
	}
	host := w.add(&fp{pid: w.newPID(), ppid: parent, name: "cool-radio.exe", exe: exe, args: slices.Clone(args), created: t + 1})
	if w.handedOff {
		host.alive = false
	} else {
		w.add(&fp{pid: w.newPID(), ppid: host.pid, name: "msedgewebview2.exe", exe: webviewExe, cmd: browserCmd(extra...), created: t + 2, exitsWithHost: true})
	}
	if w.onLaunch != nil {
		w.onLaunch(w)
	}
	if w.direct {
		return false, launch.Spawned{PID: host.pid, Created: host.created}, nil
	}
	return true, launch.Spawned{PID: relay, Created: t}, nil
}

func (w *world) newPID() uint32 {
	w.nextPID += 4
	return w.nextPID
}

// count 返回 calls 里以 prefix 开头的个数。
func (w *world) count(prefix string) int {
	n := 0
	for _, c := range w.calls {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

// checkClosed 断言打开过的句柄都已关闭。
func (w *world) checkClosed() {
	w.t.Helper()
	if len(w.handles) != 0 {
		w.t.Errorf("还有 %d 个句柄没关闭（打开 %d、关闭 %d）", len(w.handles), w.opened, w.closed)
	}
}
