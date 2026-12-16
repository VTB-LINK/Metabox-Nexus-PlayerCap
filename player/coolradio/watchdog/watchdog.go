// Package watchdog 找出运行中的 COOL Radio，在它的 WebView2 浏览器进程没开调试端口时，只给拉起的进程设环境变量
// WEBVIEW2_ADDITIONAL_BROWSER_ARGUMENTS，重启它一次（#297，设计 doc/design/coolradio-297-design.md 第 3 节）。
//
// 结束只针对确认过归属的进程，按句柄操作，绝不按映像名结束 msedgewebview2.exe（那会结束本机所有 WebView2 程序）。
// 父子关系按创建时间校验：子进程不早于父进程创建，读不到即不算。重启出的实例只认本程序拉起的那个宿主（令牌）：
// 令牌所指的宿主带上端口、端口通之前，不再重启任何实例；令牌失效（拉起失败、找不到、被替换）的，本次服务运行
// 不再自动重启。不代为启动未运行的 COOL Radio，不改自启项与注册表，绝不 os.Setenv。
package watchdog

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"Metabox-Nexus-PlayerCap/i18n"
	"Metabox-Nexus-PlayerCap/logger"
	"Metabox-Nexus-PlayerCap/player/coolradio/smtc"
	"Metabox-Nexus-PlayerCap/player/launch"
	"Metabox-Nexus-PlayerCap/rum"
	"Metabox-Nexus-PlayerCap/telemetry"
)

const (
	// TargetProcessName 是 COOL Radio 的宿主进程（Tauri 壳）。
	TargetProcessName = "cool-radio.exe"
	// BrowserProcessName 是宿主之下的 WebView2 浏览器进程；出声的音频服务进程是它的子进程（设计第 5 节）。
	BrowserProcessName = "msedgewebview2.exe"
	// DebugPort 是本程序给 COOL Radio 开的调试端口：9222～9224、9229、12233 已由别的播放器占用（设计 3.2）。
	DebugPort = 9225
	// DebugFlag 是浏览器进程命令行里本端口的参数项。
	DebugFlag = "--remote-debugging-port=9225"
	// browserFlag 认出 COOL Radio 的 WebView2 浏览器进程（报告第 11 节）；比较不分大小写。
	browserFlag = "--webview-exe-name=cool-radio.exe"
	// envArgs 是 WebView2 加载器读的附加参数环境变量（设计 1.4）。
	envArgs = "WEBVIEW2_ADDITIONAL_BROWSER_ARGUMENTS"
)

// 重启的各段上限（设计 3.3、3.5）。
const (
	hostExitWait    = 8 * time.Second
	browserSelfExit = 5 * time.Second
	restExitWait    = 3 * time.Second
	portWait        = 25 * time.Second
	portPoll        = 250 * time.Millisecond
)

var (
	ErrNotRunning   = i18n.Sentinel("COOL Radio is not running")
	ErrPortNotReady = i18n.Sentinel("COOL Radio debug port is not ready yet")
	ErrAmbiguous    = i18n.Sentinel("COOL Radio process identity is ambiguous")
	// ErrForeignDebugger 表示 COOL Radio 已由别的程序带别的调试参数启动，或本程序自身的环境变量已带调试参数：不重启。
	ErrForeignDebugger = i18n.Sentinel("COOL Radio debug port was opened by another program")
	// ErrRestartLimited 表示上一次重启尚未确认（设计 3.5）：在此之前不再重启任何实例。
	ErrRestartLimited = i18n.Sentinel("The COOL Radio instance of an earlier automatic restart has not been confirmed to have opened its debug port; no automatic restart in this run")
)

var log = logger.New("COOL Radio] [Watchdog")

// Ident 是一个进程的身份：PID 与创建时间（FILETIME）。PID 会被复用，两者都相同才是同一个进程。
type Ident struct {
	PID     uint32
	Created uint64
}

// Ready 是调试端口就绪时见到的宿主与浏览器进程。
type Ready struct {
	Host, Browser Ident
}

// proc 是进程快照里的一条。
type proc struct {
	PID, PPID uint32
	Name      string
}

// handle 是以 PROCESS_TERMINATE | SYNCHRONIZE | PROCESS_QUERY_LIMITED_INFORMATION 打开的进程句柄，连同打开时在
// 同一句柄上读的父进程号、创建时间与映像路径。句柄开着时 PID 不会被复用：归属的判定、结束与等待都用它和这些读数，
// 不用快照里的父进程号。
type handle struct {
	h       uintptr
	pid     uint32
	ppid    uint32
	created uint64
	exe     string
}

func (h handle) ident() Ident { return Ident{PID: h.pid, Created: h.created} }

// operations 是重启判定与执行用到的系统操作，离线测试整体替换（设计 7.1）。
type operations struct {
	snapshot  func() ([]proc, error)
	exePath   func(pid uint32) string                        // 读不到为空，交 launch.Gate 拒绝
	created   func(pid uint32) (uint64, error)               // PROCESS_QUERY_LIMITED_INFORMATION + GetProcessTimes
	cmdline   func(pid uint32) (string, error)               // 原始命令行
	hostArgs  func(pid uint32, exe string) ([]string, error) // 宿主的原参数（不含程序路径）
	environ   func() []string
	portUp    func(context.Context) bool // 127.0.0.1:9225 的 DevTools 应答
	occupied  func(context.Context) bool // 127.0.0.1:9225 有程序在监听
	listeners func() ([]uint32, error)   // 在本端口上监听的 IPv4 TCP 套接字所属的进程号
	open      func(pid uint32) (handle, error)
	terminate func(hs []handle) error
	waitExit  func(ctx context.Context, hs []handle, d time.Duration) (alive []handle)
	closeAll  func(hs []handle)
	launch    func(exe string, args []string, dir string, env []string) (detached bool, spawned launch.Spawned, err error)
	wait      func(context.Context, time.Duration) error
	now       func() time.Time
	// readPlaybackStatus 读 SMTC 里 COOL Radio 会话的播放状态（设计 3.7.1），会阻塞；限时由 readResume 负责。
	readPlaybackStatus func() (smtc.Status, error)
}

type manager struct {
	mu  sync.Mutex
	ops operations
	// limited：重启开始即置真，令牌所指的宿主带上端口、端口通时清除（设计 3.5）。为真期间不再重启任何实例。
	limited bool
	// token 是本次重启拉起的宿主；tokenValid 为假即没有可认的宿主（尚未拉起、拉起失败、找不到、已被替换）。
	token      Ident
	tokenValid bool
	// 续播（设计 3.7）：resumeWanted 为本次重启前读得在播；resumeDone 为本次重启的续播已了结（点过、作废）。
	// portUpAt 是确认之时，续播从它起至多等页面就绪 30 s。
	resumeWanted bool
	resumeDone   bool
	portUpAt     time.Time
	// smtcBusy：上一次 SMTC 读取尚未返回（超时不等，读取的 goroutine 完成后才清）。smtcWarned：接口层面的失败
	// 本次服务运行只 Warn 一次。
	smtcBusy   atomic.Bool
	smtcWarned bool
}

var defaultManager = &manager{ops: defaultOps}

// EnsureDebugMode 在 COOL Radio 的调试端口就绪时返回所见的宿主与浏览器进程；没开时按设计 3.2 的表判定，需要时
// 重启一次。
func EnsureDebugMode(ctx context.Context) (Ready, error) { return defaultManager.ensure(ctx) }

// Running 报告 COOL Radio 的宿主进程是否在运行；快照失败按在运行处理（不误报已退出）。
func Running() bool {
	procs, err := defaultOps.snapshot()
	return err != nil || len(byName(procs, TargetProcessName)) > 0
}

func byName(procs []proc, name string) []proc {
	var out []proc
	for _, p := range procs {
		if strings.EqualFold(p.Name, name) {
			out = append(out, p)
		}
	}
	return out
}

// gateHosts 对每个宿主的映像路径过商店版门禁（R3-93）。
func gateHosts(ops operations, hosts []proc) error {
	for _, h := range hosts {
		if err := launch.Gate(ops.exePath(h.PID)); err != nil {
			return err
		}
	}
	return nil
}

// gatePlan 对计划里每一个进程的映像路径过商店版门禁（设计 3.3 第 2 步）。
func gatePlan(hs []handle) error {
	for _, h := range hs {
		if err := launch.Gate(h.exe); err != nil {
			return err
		}
	}
	return nil
}

// view 是一份快照上认出的宿主与浏览器进程（设计 3.1）。
type view struct {
	procs      []proc
	host       Ident
	hostExe    string
	browser    Ident
	browserCmd string
	hasBrowser bool
}

// scan 取快照、找宿主并过门禁：没有宿主 ErrNotRunning；门禁先于歧义；宿主多于一个 ErrAmbiguous。
func (m *manager) scan() ([]proc, proc, error) {
	procs, err := m.ops.snapshot()
	if err != nil {
		return nil, proc{}, err
	}
	hosts := byName(procs, TargetProcessName)
	if len(hosts) == 0 {
		return procs, proc{}, ErrNotRunning
	}
	if err := gateHosts(m.ops, hosts); err != nil {
		return procs, proc{}, err
	}
	if len(hosts) > 1 {
		return procs, proc{}, ErrAmbiguous
	}
	return procs, hosts[0], nil
}

// inspect 在宿主之下找浏览器进程：映像名 msedgewebview2.exe、是宿主的子进程（父进程号相同、创建时间不早于宿主）、
// 命令行含 --webview-exe-name=cool-radio.exe 而不含 --type=。符合的多于一个 ErrAmbiguous；没有时 hasBrowser 为假。
func (m *manager) inspect(procs []proc, host proc) (view, error) {
	v := view{procs: procs, hostExe: m.ops.exePath(host.PID)}
	created, err := m.ops.created(host.PID)
	if err != nil {
		if errors.Is(err, os.ErrPermission) {
			return v, fmt.Errorf("%w: %w", launch.ErrExeUnknown, err)
		}
		return v, err
	}
	v.host = Ident{PID: host.PID, Created: created}
	n := 0
	for _, p := range procs {
		if !strings.EqualFold(p.Name, BrowserProcessName) || p.PPID != host.PID {
			continue
		}
		c, err := m.ops.created(p.PID)
		if err != nil || c < created {
			continue
		}
		cmd, err := m.ops.cmdline(p.PID)
		if err != nil || !isBrowserCmd(cmd) {
			continue
		}
		n++
		v.browser, v.browserCmd, v.hasBrowser = Ident{PID: p.PID, Created: c}, cmd, true
	}
	if n > 1 {
		return v, ErrAmbiguous
	}
	return v, nil
}

// isBrowserCmd 报告命令行是不是 COOL Radio 的 WebView2 浏览器进程：按空白切开后有一项与 --webview-exe-name=cool-radio.exe
// 不分大小写相同，且不含 --type=（渲染、GPU 等子进程都带它）。
func isBrowserCmd(cmd string) bool {
	if strings.Contains(cmd, "--type=") {
		return false
	}
	return slices.ContainsFunc(strings.Fields(cmd), func(f string) bool { return strings.EqualFold(f, browserFlag) })
}

// debugArgs 分析浏览器进程命令行里的调试参数：ours 为带本端口参数项，otherPort 为另有别的 --remote-debugging-port=，
// foreign 为带本端口参数项之外的任何 --remote-debugging- 参数（含 92250 这类前缀相同的端口）。
func debugArgs(cmd string) (ours, otherPort, foreign bool) {
	for _, f := range strings.Fields(cmd) {
		switch {
		case f == DebugFlag:
			ours = true
		case strings.HasPrefix(f, "--remote-debugging-port="):
			otherPort, foreign = true, true
		case strings.HasPrefix(f, "--remote-debugging-"):
			foreign = true
		}
	}
	return ours, otherPort, foreign
}

// ensure 按设计 3.2 的表自上而下判定；门禁先于含「已就绪」在内的一切提前返回。
func (m *manager) ensure(ctx context.Context) (Ready, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return Ready{}, err
	}
	procs, host, err := m.scan()
	if err != nil {
		if errors.Is(err, ErrNotRunning) {
			m.checkToken(nil)
		}
		return Ready{}, err
	}
	// scan 已对全部宿主过门禁；这里对选定的宿主再过一次，使门禁在本函数里先于重启（storegate_lint_test.go）。
	if err := gateHosts(m.ops, []proc{host}); err != nil {
		return Ready{}, err
	}
	v, err := m.inspect(procs, host)
	m.checkToken(&v.host)
	if err != nil {
		return Ready{}, err
	}
	if !v.hasBrowser {
		return Ready{}, ErrPortNotReady
	}
	ours, otherPort, foreign := debugArgs(v.browserCmd)
	switch {
	case ours && !otherPort:
		if !m.portOwnedBy(ctx, v.browser) {
			return Ready{}, ErrPortNotReady
		}
		r := Ready{Host: v.host, Browser: v.browser}
		m.confirm(r)
		return r, nil
	case foreign:
		return Ready{}, ErrForeignDebugger
	case envHasDebug(m.ops.environ()):
		return Ready{}, ErrForeignDebugger
	case m.limited:
		return Ready{}, ErrRestartLimited
	case m.ops.occupied(ctx):
		return Ready{}, ErrPortNotReady
	}
	return m.restart(ctx, v)
}

// portOwnedBy 报告调试端口属于浏览器进程 b（设计 3.5）：DevTools 应答；本端口上的 IPv4 监听至少一个、全属于 b 的 PID；
// 读表之后 b 的创建时间未变，即读表之时持有该 PID 的就是 b。浏览器命令行带本端口参数不能证明它绑上了端口，别的
// 程序可能抢先监听。任一项读不到即不算。
func (m *manager) portOwnedBy(ctx context.Context, b Ident) bool {
	if !m.ops.portUp(ctx) {
		return false
	}
	pids, err := m.ops.listeners()
	if err != nil || len(pids) == 0 || slices.ContainsFunc(pids, func(pid uint32) bool { return pid != b.PID }) {
		return false
	}
	c, err := m.ops.created(b.PID)
	return err == nil && c == b.Created
}

// resumePending 报告本次重启的续播还没了结。
func (m *manager) resumePending() bool { return m.resumeWanted && !m.resumeDone }

// checkToken 在每次扫描后核对令牌（设计 3.5）：确认或续播尚未了结时，见到的宿主不是令牌所指（没有宿主，或 PID、
// 创建时间不同）即令牌失效：尚未确认的本次服务运行不再能确认，尚未续播的续播作废。确认与续播都了结之后不再核对。
// host 为 nil 表示没有宿主。
func (m *manager) checkToken(host *Ident) {
	if !m.tokenValid || !(m.limited || m.resumePending()) {
		return
	}
	if host != nil && *host == m.token {
		return
	}
	m.tokenValid = false
	if m.resumePending() {
		m.resumeDone = true
		log.Detail("COOL Radio playback will not be resumed: the instance started by the restart was replaced or has exited")
	}
	if m.limited {
		log.Warn("The COOL Radio instance started by the restart was replaced or has exited before its debug port was confirmed; no automatic restart in this run")
	}
}

// confirm 在令牌所指的宿主的浏览器带本端口参数、端口属于它时清除「未确认」，记下端口通的时刻。
func (m *manager) confirm(r Ready) {
	if m.limited && m.tokenValid && r.Host == m.token {
		m.limited = false
		m.portUpAt = m.ops.now()
		log.Success("COOL Radio restarted with the debug port on %d", DebugPort)
	}
}

// PendingResume 在会话连上的实例 r 应续播时返回端口通的时刻（设计 3.7.3 的条件）：本次重启前读得在播、续播尚未
// 了结、重启已确认、令牌有效且 r 的宿主即令牌所指。
func PendingResume(r Ready) (portUpAt time.Time, ok bool) { return defaultManager.pendingResume(r) }

func (m *manager) pendingResume(r Ready) (time.Time, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.resumePending() || m.limited || !m.tokenValid || r.Host != m.token {
		return time.Time{}, false
	}
	return m.portUpAt, true
}

// RecheckForResume 在点播放之前重新扫描一次（设计 3.7.3）：宿主仍为令牌所指、浏览器进程与连接之前见到的是同一个
// （PID 与创建时间都相同）、调试端口仍属于它才返回真；否则续播作废。
func RecheckForResume(ctx context.Context, r Ready) bool {
	return defaultManager.recheckForResume(ctx, r)
}

func (m *manager) recheckForResume(ctx context.Context, r Ready) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.resumePending() || m.limited || !m.tokenValid || r.Host != m.token || ctx.Err() != nil {
		return false
	}
	procs, host, err := m.scan()
	if err == nil {
		var v view
		if v, err = m.inspect(procs, host); err == nil && v.host == r.Host && v.hasBrowser && v.browser == r.Browser && m.portOwnedBy(ctx, r.Browser) {
			return true
		}
	}
	m.resumeDone = true
	log.Detail("COOL Radio playback will not be resumed: the instance changed before the page was ready")
	return false
}

// EndResume 了结本次重启的续播：点过之后无论结果如何都不再点（设计 3.7.3），作废同此。
func EndResume() { defaultManager.endResume() }

func (m *manager) endResume() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.resumeDone = true
}

// smtcLimit 是一次 SMTC 读取的上限（设计 3.7.2）。
const smtcLimit = 2 * time.Second

// readResume 读一次 SMTC，报告重启前 COOL Radio 是否在播（设计 3.7.1）：恰有一个会话且为 Playing 才是；没有会话、
// 多于一个、别的状态、错误与超时都不是。上一次读取尚未返回时不发起，按不是处理。接口层面的失败（含超时）本次
// 服务运行 Warn 一次。
func (m *manager) readResume(ctx context.Context) bool {
	if !m.smtcBusy.CompareAndSwap(false, true) {
		log.Detail("COOL Radio playback state not read: the previous SMTC read has not returned")
		return false
	}
	type result struct {
		st  smtc.Status
		err error
	}
	ch := make(chan result, 1)
	read := m.ops.readPlaybackStatus
	go func() {
		defer telemetry.Guard()
		defer m.smtcBusy.Store(false)
		st, err := read()
		ch <- result{st, err}
	}()
	timer := time.NewTimer(smtcLimit)
	defer timer.Stop()
	var r result
	select {
	case r = <-ch:
	case <-timer.C:
		r.err = i18n.Errorf("%w: timed out after %s", smtc.ErrInterface, smtcLimit)
	case <-ctx.Done():
		return false
	}
	switch {
	case r.err == nil:
		log.Detail("COOL Radio SMTC playback state: %s", r.st)
		return r.st == smtc.Playing
	case errors.Is(r.err, smtc.ErrInterface):
		if !m.smtcWarned {
			m.smtcWarned = true
			log.Warn("Cannot read the COOL Radio playback state from the system media controls; COOL Radio will not be resumed after restarts: %v", r.err)
		} else {
			log.Detail("COOL Radio SMTC read failed: %v", r.err)
		}
	default:
		log.Detail("COOL Radio SMTC read: %v", r.err)
	}
	return false
}

// envHasDebug 报告环境里的 WEBVIEW2_ADDITIONAL_BROWSER_ARGUMENTS（键不分大小写）是否已含 --remote-debugging-。
func envHasDebug(env []string) bool {
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok && strings.EqualFold(k, envArgs) && strings.Contains(v, "--remote-debugging-") {
			return true
		}
	}
	return false
}

// debugEnv 返回 env 的副本：已有 WEBVIEW2_ADDITIONAL_BROWSER_ARGUMENTS（键不分大小写，保留原来的写法）时在其值后
// 加一个空格和本端口参数，没有则新增；同名的键只留一个。其余不动（设计 3.4）。
func debugEnv(env []string) []string {
	out := make([]string, 0, len(env)+1)
	found := false
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || !strings.EqualFold(k, envArgs) {
			out = append(out, kv)
			continue
		}
		if found {
			continue
		}
		found = true
		if strings.TrimSpace(v) == "" {
			out = append(out, k+"="+DebugFlag)
		} else {
			out = append(out, k+"="+v+" "+DebugFlag)
		}
	}
	if !found {
		out = append(out, envArgs+"="+DebugFlag)
	}
	return out
}

// plan 是一次重启要结束的进程（设计 3.3 第 1 步）。
type plan struct {
	host, browser handle
	rest          []handle // 浏览器进程的子孙、遗留的浏览器进程及其子孙
	hostArgs      []string
}

func (pl plan) all() []handle { return append([]handle{pl.host, pl.browser}, pl.rest...) }

// makePlan 在 v 的快照上定计划：宿主与浏览器进程；以浏览器进程为根逐层向下的子孙；遗留的浏览器进程及其子孙。
// 每一个都开句柄，快照只用来找候选，父子关系用句柄上读的父进程号、创建时间与映像名判定。宿主或浏览器进程开不了
// 句柄、与 v 不符，放弃本次重启（两者在结束之前另经复核）；别的开不了句柄、读不到、对不上的，它与只经它才连上的
// 子孙都不进计划。返回错误时已开的句柄都已关闭。
func (m *manager) makePlan(v view) (plan, error) {
	var pl plan
	var opened []handle
	fail := func(err error) (plan, error) {
		m.ops.closeAll(opened)
		return plan{}, err
	}
	openExact := func(id Ident) (handle, error) {
		h, err := m.ops.open(id.PID)
		if err != nil {
			if errors.Is(err, os.ErrPermission) {
				return h, fmt.Errorf("%w: %w", launch.ErrExeUnknown, err)
			}
			return h, err
		}
		opened = append(opened, h)
		if h.created != id.Created {
			return h, ErrAmbiguous
		}
		return h, nil
	}
	var err error
	if pl.host, err = openExact(v.host); err != nil {
		return fail(err)
	}
	if !strings.EqualFold(filepath.Clean(pl.host.exe), filepath.Clean(v.hostExe)) {
		return fail(ErrAmbiguous)
	}
	if pl.browser, err = openExact(v.browser); err != nil {
		return fail(err)
	}
	if pl.hostArgs, err = m.ops.hostArgs(pl.host.pid, pl.host.exe); err != nil {
		return fail(err)
	}
	in := map[uint32]bool{pl.host.pid: true, pl.browser.pid: true}
	var descend func(parent handle)
	descend = func(parent handle) {
		for _, p := range v.procs {
			if p.PPID != parent.pid || in[p.PID] {
				continue
			}
			h, err := m.ops.open(p.PID)
			if err != nil {
				continue
			}
			// 快照之后、开句柄之前 PID 可能已被复用：归属只认句柄上的读数。
			if h.ppid != parent.pid || h.created < parent.created || !sameName(h.exe, p.Name) {
				m.ops.closeAll([]handle{h})
				continue
			}
			in[p.PID] = true
			opened = append(opened, h)
			pl.rest = append(pl.rest, h)
			descend(h)
		}
	}
	descend(pl.browser)
	if udd, ok := userDataDir(v.browserCmd); ok {
		for _, p := range v.procs {
			if in[p.PID] || !strings.EqualFold(p.Name, BrowserProcessName) {
				continue
			}
			h, ok := m.legacyBrowser(v, p, udd, pl.host.created)
			if !ok {
				continue
			}
			in[p.PID] = true
			opened = append(opened, h)
			pl.rest = append(pl.rest, h)
			descend(h)
		}
	}
	return pl, nil
}

// legacyBrowser 判定 p 是不是属于这个 COOL Radio 的遗留浏览器进程（其宿主已退出而它仍在），是则返回它的句柄：
// 命令行含 --webview-exe-name=cool-radio.exe、不含 --type=；--user-data-dir= 与当前浏览器进程的相同；句柄上读的映像名
// 为 msedgewebview2.exe、创建时间早于宿主；父进程已不在（句柄上读的父进程号不在快照里，或持有该号的进程创建时间晚于
// 它）。任一项读不到即不是。命令行在开句柄之前读：其间 PID 被复用的，复用者晚于宿主创建，同样不是。
func (m *manager) legacyBrowser(v view, p proc, udd string, hostCreated uint64) (handle, bool) {
	cmd, err := m.ops.cmdline(p.PID)
	if err != nil || !isBrowserCmd(cmd) {
		return handle{}, false
	}
	if d, ok := userDataDir(cmd); !ok || !strings.EqualFold(d, udd) {
		return handle{}, false
	}
	h, err := m.ops.open(p.PID)
	if err != nil {
		return handle{}, false
	}
	gone := true
	for _, q := range v.procs {
		if q.PID == h.ppid {
			c, err := m.ops.created(q.PID)
			gone = err == nil && c > h.created
		}
	}
	if h.created >= hostCreated || !gone || !sameName(h.exe, BrowserProcessName) {
		m.ops.closeAll([]handle{h})
		return handle{}, false
	}
	return h, true
}

// sameName 报告映像路径 exe 的文件名与快照里的映像名 name 不分大小写相同。
func sameName(exe, name string) bool {
	return strings.EqualFold(exe[strings.LastIndexAny(exe, `\/`)+1:], name)
}

// userDataDir 取命令行里 --user-data-dir= 的值并按路径规整（不分大小写的比较由调用方做）；没有或不止一个时 ok 为假。
// 值可带引号：--user-data-dir="C:\a b"，或整项带引号："--user-data-dir=C:\a b"。
func userDataDir(cmd string) (string, bool) {
	const key = "--user-data-dir="
	var vals []string
	for i := 0; ; {
		j := strings.Index(cmd[i:], key)
		if j < 0 {
			break
		}
		start := i + j
		i = start + len(key)
		if start > 0 && cmd[start-1] != ' ' && cmd[start-1] != '\t' && cmd[start-1] != '"' {
			continue // 不是一项的开头
		}
		rest := cmd[i:]
		var val string
		switch {
		case start > 0 && cmd[start-1] == '"':
			val, _, _ = strings.Cut(rest, `"`)
		case strings.HasPrefix(rest, `"`):
			val, _, _ = strings.Cut(rest[1:], `"`)
		default:
			val = rest
			if k := strings.IndexAny(rest, " \t"); k >= 0 {
				val = rest[:k]
			}
		}
		vals = append(vals, val)
	}
	if len(vals) != 1 || vals[0] == "" {
		return "", false
	}
	return strings.TrimRight(filepath.Clean(vals[0]), `\/`), true
}

// restart 按设计 3.3、3.4 重启 COOL Radio 一次；拉起之后端口通、确认了的，返回所见的宿主与浏览器进程。
func (m *manager) restart(ctx context.Context, v view) (Ready, error) {
	pl, err := m.makePlan(v)
	if err != nil {
		return Ready{}, err
	}
	defer func() { m.ops.closeAll(pl.all()) }()
	if err := gatePlan(pl.all()); err != nil {
		return Ready{}, err
	}
	// 结束之前重新扫描：宿主与浏览器进程的 PID、创建时间、命令行与计划不同即放弃（同酷我）。
	procs, host, err := m.scan()
	if err != nil {
		return Ready{}, err
	}
	fresh, err := m.inspect(procs, host)
	if err != nil {
		return Ready{}, err
	}
	if fresh.host != v.host || fresh.browser != v.browser || fresh.browserCmd != v.browserCmd || !fresh.hasBrowser {
		return Ready{}, ErrAmbiguous
	}
	if args, err := m.ops.hostArgs(pl.host.pid, pl.host.exe); err != nil || !slices.Equal(args, pl.hostArgs) {
		return Ready{}, ErrAmbiguous
	}
	if err := ctx.Err(); err != nil {
		return Ready{}, err
	}
	wanted := m.readResume(ctx)
	m.limited, m.tokenValid, m.token = true, false, Ident{}
	m.resumeWanted, m.resumeDone, m.portUpAt = wanted, false, time.Time{}
	started := m.ops.now()
	log.Warn("COOL Radio has no debug port; restarting it once with %s", DebugFlag)
	if wanted {
		log.Info("COOL Radio was playing before the restart; playback will resume after it has loaded")
	} else {
		log.Info("COOL Radio was not playing before the restart; it stays stopped after the restart")
	}

	// 先结束宿主；宿主没了，浏览器进程按自身流程收尾，给它写完本地存储的机会；再结束计划里仍在的进程。
	if err := m.ops.terminate([]handle{pl.host}); err != nil {
		return Ready{}, i18n.Errorf("coolradio: controlled restart failed: %w", err)
	}
	alive := m.ops.waitExit(ctx, []handle{pl.host}, hostExitWait)
	others := append([]handle{pl.browser}, pl.rest...)
	if survivors := m.ops.waitExit(ctx, others, browserSelfExit); len(survivors) > 0 {
		_ = m.ops.terminate(survivors)
		alive = append(alive, m.ops.waitExit(ctx, survivors, restExitWait)...)
	}
	if err := ctx.Err(); err != nil {
		return Ready{}, err
	}
	if len(alive) > 0 {
		// 不拉起则主播的 COOL Radio 被关掉、不再回来；拉起后若没带上参数，确认不通过，本次运行不再重启。
		log.Warn("%d COOL Radio processes did not exit; starting COOL Radio anyway", len(alive))
	}
	detached, spawned, err := m.ops.launch(pl.host.exe, pl.hostArgs, filepath.Dir(pl.host.exe), debugEnv(m.ops.environ()))
	if err != nil {
		return Ready{}, i18n.Errorf("coolradio: controlled restart failed: %w", err)
	}
	m.findToken(detached, spawned)
	return m.waitPort(ctx, started)
}

// findToken 认出本次拉起的宿主（设计 3.4）：经中转时为中转 cmd 的子进程（父进程号相同、创建时间不早于它）里恰有
// 一个的 cool-radio.exe；退回直接启动时即被拉起的进程。认不出的令牌失效。
func (m *manager) findToken(detached bool, sp launch.Spawned) {
	if sp.PID == 0 || sp.Created == 0 {
		return
	}
	if !detached {
		m.token, m.tokenValid = Ident{PID: sp.PID, Created: sp.Created}, true
		log.Detail("COOL Radio restart token: PID %d", sp.PID)
		return
	}
	procs, err := m.ops.snapshot()
	if err != nil {
		return
	}
	var found []Ident
	for _, p := range byName(procs, TargetProcessName) {
		if p.PPID != sp.PID {
			continue
		}
		if c, err := m.ops.created(p.PID); err == nil && c >= sp.Created {
			found = append(found, Ident{PID: p.PID, Created: c})
		}
	}
	if len(found) == 1 {
		m.token, m.tokenValid = found[0], true
		log.Detail("COOL Radio restart token: PID %d", found[0].PID)
	}
}

// waitPort 在拉起之后等端口至多 25 s，每 250 ms 看一次：令牌所指的宿主的浏览器进程带本端口参数、端口属于它即确认。
// 令牌失效或该浏览器进程没带上参数即不再等。等不到的，以后每一轮 ensure 仍会确认端口晚通的情形。
func (m *manager) waitPort(ctx context.Context, started time.Time) (Ready, error) {
	for deadline := started.Add(portWait); m.ops.now().Before(deadline); {
		if !m.tokenValid {
			return Ready{}, ErrRestartLimited
		}
		if procs, host, err := m.scan(); err != nil {
			if errors.Is(err, ErrNotRunning) {
				m.checkToken(nil)
			}
		} else if v, err := m.inspect(procs, host); err == nil {
			m.checkToken(&v.host)
			if m.tokenValid && v.hasBrowser {
				ours, otherPort, _ := debugArgs(v.browserCmd)
				if !ours || otherPort {
					return Ready{}, ErrRestartLimited
				}
				if m.portOwnedBy(ctx, v.browser) {
					r := Ready{Host: v.host, Browser: v.browser}
					m.confirm(r)
					emitRestart("ok", m.ops.now().Sub(started))
					return r, nil
				}
			}
		}
		if err := m.ops.wait(ctx, portPoll); err != nil {
			return Ready{}, err
		}
	}
	emitRestart("port_timeout", m.ops.now().Sub(started))
	return Ready{}, ErrPortNotReady
}

func emitRestart(outcome string, elapsed time.Duration) {
	props := rum.Props{"player": "coolradio", "kind": "controlled_restart", "outcome": outcome}
	if elapsed > 0 {
		props["elapsed_ms"] = elapsed.Milliseconds()
	}
	rum.Track(rum.CatPlayer, "player_intervention", props)
}
