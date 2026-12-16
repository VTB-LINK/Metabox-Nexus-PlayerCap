//go:build windows

package manager

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"github.com/shirou/gopsutil/v3/process"
	"golang.org/x/sys/windows"

	"Metabox-Nexus-PlayerCap/audiocap/frame"
	"Metabox-Nexus-PlayerCap/audiocap/procscan"
	"Metabox-Nexus-PlayerCap/i18n"
	"Metabox-Nexus-PlayerCap/logger"
	"Metabox-Nexus-PlayerCap/telemetry"
)

var managerLog = logger.New("AudioCap] [Manager") // 渲染为 [AudioCap] [Manager]

// QPC：空闲帧 TSMillis 必须与 helper 真帧同为系统级 QPC（开机起毫秒、系统级计数器 manager 与
// helper 读到的互相可比），否则 active→idle 切换时时间基倒退，违反 §4 / frame.Frame 的 TSMillis 契约。
// x/sys/windows 未封装 QueryPerformance*，照本仓库 helper/wasapi 的 NewLazySystemDLL 范式取 kernel32。
var (
	qpcKernel32 = windows.NewLazySystemDLL("kernel32.dll")
	procQPC     = qpcKernel32.NewProc("QueryPerformanceCounter")
	procQPFreq  = qpcKernel32.NewProc("QueryPerformanceFrequency")
)

// osVersion 读系统真实版本：RtlGetNtVersionNumbers 不受兼容性 shim 影响（见 telemetry/sysinfo.go）。
// 做成变量供测试注入。
var osVersion = windows.RtlGetNtVersionNumbers

// readQPC 读一次 QueryPerformanceCounter（系统级计数器，与 helper.readQPC 同源）。
func readQPC() int64 {
	var c int64
	procQPC.Call(uintptr(unsafe.Pointer(&c)))
	runtime.KeepAlive(&c)
	return c
}

const (
	// reconcileInterval 是门控重算的秒级保守节拍（不亚秒）。切歌的即时性靠 Wake 唤醒，不靠缩短它。
	reconcileInterval = 1500 * time.Millisecond

	// helperFlag 是 helper 子命令标志（与 main.go 入口、孤儿识别同一真源）。
	helperFlag = "--audio-capture-helper"

	// 退避与看门狗常量（backoffBase / backoffCap / quickFailWindow / maxQuickFails / hangThreshold）
	// 在 gating.go，与纯判定同处。

	// idleKeepaliveInterval 是 idleKeepalive 推空闲帧的节拍，对齐静音期 keepalive 的 ~100ms：有订阅而
	// 无捕获时，root 与 per-player 订阅者照样每拍收到一帧，据 N=0 即知当前无捕获（无需订阅 /ws），走带器
	// 也按真实时间排空。推送条件见 idleKeepalive。
	idleKeepaliveInterval = 100 * time.Millisecond

	// teardownEOFGrace 是 teardownHelper 关 stdin 后等待 helper 自行排空最终 capture_summary 并退出的上限；
	// 超时则立即关 Job / Process.Kill 兜底强杀。
	teardownEOFGrace = 150 * time.Millisecond
)

// helperProc 是一个在跑的 helper 子进程控制柄。
type helperProc struct {
	cmd *exec.Cmd
	// stdin 必须被 Manager 持有引用：exec 的 StdinPipe 返回的 *os.File 带 finalizer，一旦无引用被 GC
	// 回收就会提前 Close 写端 → helper 误收 stdin EOF 而早退（实测踩过的坑）。存进本结构体即保活。
	stdin    io.WriteCloser
	job      windows.Handle // KILL_ON_JOB_CLOSE 的 job；0=未建成或未赋入（拆除退回 Process.Kill，主进程异常退出时仅剩 stdin EOF 防孤儿）
	jobOK    bool           // spawn 阶段是否成功赋入 Job Object（不随 killHelperForRestart 置零 job 句柄而丢失）
	gen      uint64         // 单调 helper 代际编号，用于隔离不同 helper 独立 stderr 泵的迟到 RUM 诊断行
	waitDone atomic.Bool    // 仅在 demux 正常完成 hp.cmd.Wait() 后置位；panic 本地恢复时保持 false，供 teardownHelper 兜底强杀
	exited   chan struct{}  // 解复用 goroutine 在 stdout 收尾 + cmd.Wait 后 close
	start    time.Time      // spawn 时刻，用于快速失败判定
	// watchdogKill 为真表示本进程由看门狗判假死而杀：超时各路已逐播放器记账，reapHelper 不再计 helper
	// 快速失败、不退避。仅 Run 访问。
	watchdogKill bool
	// stderrTail 是本 helper stderr 的有界尾部，由读泵写入、上报时取快照；nil 表示未接管 stderr（测试构造）。
	stderrTail *tailBuffer

	// mu 保护 exit 与 killMarkedAt。exit 由 demux 在 cmd.Wait 返回后、close(exited) 之前写入；killMarkedAt 是
	// manager 首次主动终止本进程（killHelperForRestart、teardownHelper）的调用时刻（墙钟），从未终止为零。
	// 二者交给 classifyExit 判定是否为自行退出。
	mu           sync.Mutex
	exit         exitInfo
	killMarkedAt time.Time
}

// markKilled 记下 manager 首次主动终止本 helper 的时刻。已记过的不覆盖：先被看门狗杀、后被拆除时，判定用最早的
// 那次下手，否则死在两次下手之间的进程会被当成自行退出。
func (hp *helperProc) markKilled() {
	hp.mu.Lock()
	defer hp.mu.Unlock()
	if hp.killMarkedAt.IsZero() {
		hp.killMarkedAt = time.Now().Round(0) // 只留墙钟，与 exit.at 同一时钟域
	}
}

// recordExit 在 cmd.Wait 返回后记下退出信息（demux 调用）。
func (hp *helperProc) recordExit() {
	e := exitInfoOf(hp.cmd.ProcessState, time.Now().Round(0))
	hp.mu.Lock()
	hp.exit = e
	hp.mu.Unlock()
}

// exitInfoOf 从 ProcessState 取退出信息：at 取进程真实的退出时刻（GetProcessTimes 的 ExitTime，经 SysUsage
// 取得），取不到时退回 observed。ps 为 nil（Wait 没拿到进程状态）时 known 为假。
func exitInfoOf(ps *os.ProcessState, observed time.Time) exitInfo {
	if ps == nil {
		return exitInfo{}
	}
	e := exitInfo{known: true, code: uint32(ps.ExitCode()), at: observed}
	if ru, ok := ps.SysUsage().(*syscall.Rusage); ok && ru.ExitTime != (syscall.Filetime{}) {
		e.at = time.Unix(0, ru.ExitTime.Nanoseconds())
	}
	return e
}

// Manager 监管唯一的音频 helper 子进程：门控计算、下发差异控制、退避重启、假死看门狗、stdout 解复用。
//
// 并发边界：helper / dispatched / dispatchedAt / captureFails / backoff / quickFails / givenUp /
// respawnAfter 全部只由 Run goroutine 单线程访问（reconcile 与看门狗都在 Run 上跑），无需锁。跨
// goroutine 共享的只有 lastFrame（解复用 goroutine 写、Run 的看门狗读写）与 lastForward（解复用
// goroutine 写、idleKeepalive 读），均由 mu 保护；demux 与 idleKeepalive 也在 mu 内向 sink 广播，使同一
// 播放器的真帧与空闲帧严格串行。遥测相关的 lastExit / lastTail 同样只由 Run 访问；report / reportDelay /
// stderrOut 构造后只读；shutdown 是原子标志，任意 goroutine 可置位。
type Manager struct {
	sink         AudioSink
	status       func(name string) string       // 主服务 GetPlayerStatus：返回 "playing"/"paused"/"idle"/...
	normResolver func(player string) NormParams // 据 config 解析某家本轮归一化参数（下发 capture 时逐家查）
	frameRate    int                            // 出帧帧率（帧每秒），全局值，随每条 capture 下发
	exe          string                         // 本 exe 路径（spawn helper 与识别孤儿用）

	wakeCh   chan struct{} // 带缓冲=1：切歌唤醒立即重算门控（消切换空窗）
	stopCh   chan struct{}
	stopOnce sync.Once

	helper       *helperProc
	dispatched   map[string]uint32         // 已下发 capture 的 player→pid，做差异控制
	dispatchedAt map[string]time.Time      // 已下发 player→本次下发时刻，与 dispatched 同步增删；看门狗据此区分基线与真帧
	captureFails map[string]captureFailure // 逐播放器捕获失败记账；跨 helper 重启保留，PID 变化时清除
	backoff      time.Duration
	quickFails   int
	givenUp      bool
	respawnAfter time.Time // 退避窗口：此刻之前不重启 helper

	mu        sync.Mutex
	lastFrame map[string]time.Time // 每 player 最后收帧时刻（看门狗判假死）；下发 capture 时置为下发时刻作基线，reap / teardown 时重建
	// lastForward 是每 player 最近一次转发真帧的时刻（idleKeepalive 判无捕获）。只由 demux 写，不含下发
	// 基线，reap / teardown 时不清空。
	lastForward map[string]time.Time

	// 遥测（issue #120）。report 接收延后触发的事件，nil 时不上报（测试里直接构造的 Manager），New 设为
	// reportToSentry；reportDelay 是延后时长；stderrOut 是 helper stderr 的转发目标，nil 为 os.Stderr。
	report      func(TelemetryEvent)
	reportDelay time.Duration
	stderrOut   io.Writer
	// shutdown 由 BeginShutdown 或 Stop 置位，延后的上报触发时见到即丢弃。
	shutdown atomic.Bool
	// lastExit、lastTail 是最近一个结算过的 helper 的退出信息与 stderr 尾部，helper_gave_up 用。
	lastExit  exitInfo
	lastTail  *tailBuffer
	lastJobOK bool

	// RUM 会话统计与孤儿清扫计数（所有 rum.Track / Props 封装在 rum.go 中）。
	helperGen    uint64 // 仅 Run 访问，每次 spawnHelper 单调递增
	rum          rumTracker
	orphansSwept atomic.Int64

	// 无锁播放态查询（供 demux 热路径读取，绝不调用可能获取服务端锁的 status）：
	// playingFast 为调用方注入的无锁查询（如 server.IsPlayerPlaying）；
	// reconcilePlaying 为 reconcile 发布的不可变播放态快照，作为未注入时的无锁回退。
	playingFast      atomic.Pointer[func(string) bool]
	reconcilePlaying atomic.Pointer[map[string]bool]
}

// New 构造管理器。sink 为帧接收/门控能力（server 的 *audioHub），status 为主服务播放状态查询
// （GetPlayerStatus），normResolver 据 config 逐家解析归一化参数（下发 capture 时查），frameRate 为
// 出帧帧率（帧每秒，调用方已钳制到合法范围），exe 为本进程 exe 路径（os.Executable()，用于 spawn
// helper 与识别孤儿）。
func New(sink AudioSink, status func(name string) string, normResolver func(player string) NormParams, frameRate int, exe string) *Manager {
	return &Manager{
		sink:         sink,
		status:       status,
		normResolver: normResolver,
		frameRate:    frameRate,
		exe:          exe,
		wakeCh:       make(chan struct{}, 1),
		stopCh:       make(chan struct{}),
		dispatched:   map[string]uint32{},
		dispatchedAt: map[string]time.Time{},
		captureFails: map[string]captureFailure{},
		lastFrame:    map[string]time.Time{},
		lastForward:  map[string]time.Time{},
		report:       reportToSentry,
		reportDelay:  telemetryReportDelay,
	}
}

// reportRecovered 上报本包四处本地 recover 接住的 panic、不再抛出（issue #121，见 telemetry.ReportRecovered）；
// 测试换成桩。
var reportRecovered = telemetry.ReportRecovered

// reportToSentry 是 Manager.report 的默认实现。
func reportToSentry(ev TelemetryEvent) {
	telemetry.ReportOnce(ev.Key, ev.Message, ev.Tags, ev.Extra)
}

// Wake 非阻塞唤醒：向缓冲=1 的 wakeCh 投一个信号（已满则丢弃，多次唤醒合并成一次重算）。
// 由 SetActivePlayer 钩子在 r.mu 主线上调用（Task 11 接线），故必须非阻塞、绝不 panic。
func (m *Manager) Wake() {
	select {
	case m.wakeCh <- struct{}{}:
	default:
	}
}

// Stop 请求 Run 退出（幂等）。Run 收到即拆除 helper 并返回。同 BeginShutdown，此后触发的延后上报一律丢弃。
func (m *Manager) Stop() {
	m.shutdown.Store(true)
	m.stopOnce.Do(func() { close(m.stopCh) })
}

// BeginShutdown 标记主服务开始关停（幂等，只置原子标志，任意 goroutine 可调）：此后触发的延后上报一律丢弃。
// main.go 的信号处理在最开头调用——Ctrl+C、关闭控制台窗口等会把 helper 与主服务一并结束，那不是 helper 自身的
// 故障。信号处理不调 Stop（见 main.go），故另设此入口。
func (m *Manager) BeginShutdown() {
	m.shutdown.Store(true)
	m.rum.onHelperEnd(0, time.Now(), false)
}

// OrphansSwept 返回启动期孤儿清扫已终止的残留 helper 进程数。
func (m *Manager) OrphansSwept() int {
	return int(m.orphansSwept.Load())
}

// SetPlayingQuery 注入无锁播放态查询回调（如 server.IsPlayerPlaying），供音频 demux 热路径使用；
// 传入 nil 时清除已注入查询并回退到 reconcile 发布的不可变播放态快照。
func (m *Manager) SetPlayingQuery(fn func(player string) bool) {
	if fn == nil {
		m.playingFast.Store(nil)
		return
	}
	m.playingFast.Store(&fn)
}

// isPlayerPlayingNoLock 无锁判定指定播放器当前是否处于 playing 状态，专供 demux 热路径调用：
// 优先使用外部注入的 playingFast，未注入时回退读取 reconcilePlaying 不可变快照，绝不调用 m.status。
func (m *Manager) isPlayerPlayingNoLock(player string) bool {
	if fnPtr := m.playingFast.Load(); fnPtr != nil && *fnPtr != nil {
		return (*fnPtr)(player)
	}
	if snap := m.reconcilePlaying.Load(); snap != nil {
		return (*snap)[player]
	}
	return false
}

// Run 阻塞跑管理循环：秒级 ticker 或 Wake 或 helper 退出通知，先到即 reconcile；stopCh 关则拆
// helper 退出。起手做一次启动孤儿清扫。
//
// 系统不支持进程级 loopback（processLoopbackSupported）时打一行日志，此后不 reconcile、不启动 helper，
// 只等 stopCh：激活必然失败，看门狗会把它当作假死反复重启（issue #206）。idleKeepalive 照常运行，订阅者
// 照样持续收到空闲帧。
//
// 起手 defer teardownHelper：panic 展开时同样拆除 helper，不让捕获残留到主进程退出；stop 路径
// 已拆除时它是空操作。不调 Stop：Run 被恢复后 idleKeepalive 仍按契约推空闲帧。此 defer
// 不 recover，panic 由调用方（main.go 的 localRecover）恢复、记日志并上报。
func (m *Manager) Run() {
	defer m.teardownHelper()
	m.sweepOrphans()

	go m.idleKeepalive() // 无捕获时的空闲帧流（独立 goroutine，本地 recover，随 stopCh 退出）

	if major, minor, build := osVersion(); !processLoopbackSupported(major, build) {
		managerLog.Warn("Audio waveform is unavailable: capturing a single program's audio requires Windows 10 version 2004 (build %d) or later, and this system is %d.%d.%d. Upgrade Windows to use it", processLoopbackMinBuild, major, minor, build)
		<-m.stopCh
		return
	}

	ticker := time.NewTicker(reconcileInterval)
	defer ticker.Stop()

	for {
		select {
		case <-m.stopCh:
			m.teardownHelper()
			return
		case <-m.wakeCh:
		case <-ticker.C:
		case <-m.helperExitedCh():
			// helper 自行退出（崩溃/被杀）→ 唤醒立即进 reconcile 走 reap，不等下一 tick。
		}
		m.reconcile()
	}
}

// idleKeepalive 每 idleKeepaliveInterval 推一轮空闲帧（N=0，epoch、flags、rms、peak 均为 0，TSMillis 为
// 系统 QPC 毫秒），使 /audio-ws 与 /<player>/audio-ws 的订阅者在连接期间持续有帧：有捕获时为真帧或静音帧，
// 无捕获时每拍一帧空闲帧；捕获停止到首个空闲帧之间最多约 noCaptureAfter + idleKeepaliveInterval（约 400ms）无帧：
//
//	player=""：root 有订阅且无活跃播放器，只命中 root 订阅；
//	player=<名>：该播放器 HasSubscribers 为真（per-player 订阅，或 root 订阅且它是活跃播放器），且
//	           noCaptureAfter 内没有转发过它的真帧（进程未运行、捕获启动中、退避或已放弃），判定见 idlePlayers。
//
// 不触发任何 WASAPI 捕获（贵的捕获仍只按 desiredCaptures 跑）。独立 goroutine：只调线程安全的 sink 方法、
// 在 mu 内判定并广播按播放器的空闲帧、读 stopCh，不碰 Run-only 状态；本地 recover、绝不挂 Guard（§1）。
func (m *Manager) idleKeepalive() {
	defer func() {
		if r := recover(); r != nil {
			managerLog.Warn("[idle-keepalive] panic recovered locally: %v", r)
			reportRecovered("audio-idle-keepalive", r)
		}
	}()
	ticker := time.NewTicker(idleKeepaliveInterval)
	defer ticker.Stop()

	// QPC 频率开机后恒定，起手采一次。空闲帧 TSMillis 与 helper 真帧同用系统 QPC 与 frame.QPCMillis，
	// 二者时间基一致。
	var qpcFreq int64
	procQPFreq.Call(uintptr(unsafe.Pointer(&qpcFreq)))
	runtime.KeepAlive(&qpcFreq)
	// 空闲帧：rms=0、flags=0、epoch=0、无 bins；TSMillis 用系统 QPC（与真帧同基），让走带器按真实时间推进。
	idle := func(player string) []byte {
		return frame.Encode(nil, frame.Frame{Player: player, TSMillis: frame.QPCMillis(readQPC(), qpcFreq)})
	}

	for {
		select {
		case <-m.stopCh:
			return
		case <-ticker.C:
			if m.sink.HasRootSubscriber() && m.sink.ActivePlayer() == "" {
				m.sink.BroadcastAudioFrame("", idle(""))
			}
			// 判定与广播同在 mu 内：demux 也须先取 mu 才能写 lastForward 并转发真帧，故某播放器的空闲帧
			// 不会排在它恢复后的首个真帧之后。锁序 m.mu → hub 锁；hub 不回调 Manager，无反向锁序。
			// defer 解锁：广播 panic 时不把 mu 留在锁定态，否则 demux 永久阻塞。
			func() {
				m.mu.Lock()
				defer m.mu.Unlock()
				for _, p := range idlePlayers(procscan.Players, m.sink.HasSubscribers, m.lastForward, time.Now(), noCaptureAfter) {
					m.sink.BroadcastAudioFrame(p, idle(p))
				}
			}()
		}
	}
}

// helperExitedCh 返回当前 helper 的 exited 通道；无 helper 时返回 nil（在 select 中永久阻塞）。
// 只由 Run goroutine 读 m.helper，安全。
func (m *Manager) helperExitedCh() <-chan struct{} {
	if m.helper == nil {
		return nil
	}
	return m.helper.exited
}

// reconcile 是一轮门控 + 监管的全部动作，全程在 Run goroutine 上。
func (m *Manager) reconcile() {
	// 1. 回收已退出的 helper（崩溃/被看门狗杀），按退出原因记账退避（看门狗所杀的不退避）。
	if m.helper != nil && isClosed(m.helper.exited) {
		m.reapHelper()
	}

	// 2. 无任何订阅 → 拆 helper、直接返回（按需节能：无人看则不扫、不抓、helper 不留）。
	if !m.sink.AnySubscribers() {
		m.teardownHelper()
		return
	}

	// 3. 进程快照 + 门控计算。
	snap, err := procscan.Snapshot()
	if err != nil {
		managerLog.Warn("Process snapshot failed: %v", err)
		return
	}
	hasRoot := m.sink.HasRootSubscriber()
	curSnap := m.reconcilePlaying.Load()
	var curPlaying map[string]bool
	if curSnap != nil {
		curPlaying = *curSnap
	}
	var nextPlaying map[string]bool
	changed := false
	for i, p := range procscan.Players {
		isPlaying := m.status != nil && m.status(p) == "playing"
		if isPlaying != curPlaying[p] {
			if !changed {
				changed = true
				nextPlaying = make(map[string]bool, len(procscan.Players))
				for _, prev := range procscan.Players[:i] {
					if curPlaying[prev] {
						nextPlaying[prev] = true
					}
				}
			}
		}
		if changed && isPlaying {
			nextPlaying[p] = true
		}
	}
	playing := curPlaying
	if changed {
		m.reconcilePlaying.Store(&nextPlaying)
		playing = nextPlaying
	}
	desired := desiredCaptures(procscan.Players, hasRoot, playing, m.sink.HasSubscribers)

	// 4. desired → want = map[player]pid：键始终是播放器名，仅在此把播放器名映射到进程名族去
	//    RootPID 求捕获的根（coolradio 按父子关系，其余为主进程）、AliveAny 复核（防 PID 复用 TOCTOU）。
	want := map[string]uint32{}
	for player := range desired {
		procs := procscan.PlayerProcesses(player)
		pid, ok := procscan.RootPID(player, snap)
		if !ok || !procscan.AliveAny(pid, procs...) {
			continue // 进程刚退出 / PID 已复用 → 本轮不抓，下轮再看
		}
		want[player] = pid
	}
	// 单路捕获失败的播放器：退避期内或已放弃的不下发；播放器已重启（PID 变化）的清账放行。
	filterWant(want, m.captureFails, time.Now())

	// 5. 没什么可抓且无 helper：空转（不为「有订阅但没在播」白起一个 helper 进程）。
	if len(want) == 0 && m.helper == nil {
		return
	}
	// 本会话已放弃（累计快速失败）：波形降级，不再 spawn。
	if m.givenUp {
		return
	}
	// 6. 确保 helper 在跑（退避窗口内不 spawn）。
	if m.helper == nil {
		if time.Now().Before(m.respawnAfter) {
			return
		}
		if err := m.spawnHelper(); err != nil {
			managerLog.Warn("Failed to start helper: %v", err)
			m.noteSpawnFailure(err)
			return
		}
	}

	// 7. 下发差异控制（新增/PID 变更 → capture；不再需要 → stop）。
	m.applyControls(want)

	// 8. 假死看门狗。
	m.checkWatchdog(want)
}

// applyControls 把 want 与已下发集合做 diff，向 helper 下发增量控制命令。
func (m *Manager) applyControls(want map[string]uint32) {
	for player, pid := range want {
		if old, ok := m.dispatched[player]; ok {
			if old == pid {
				continue // 已在捕获且 PID 未变
			}
			m.sendControl("stop " + player) // PID 变了（播放器重启）：先停旧
			m.rum.onCaptureStop(player, time.Now(), m.helper != nil)
		}
		np := m.normResolver(player)
		sid := m.rum.allocSessionID()
		if m.sendControl(fmt.Sprintf("capture %d %s %s %d %d %d %d", pid, player, bit(np.Enabled), np.Target, np.MaxGain, m.frameRate, sid)) {
			now := time.Now()
			m.dispatched[player] = pid
			m.dispatchedAt[player] = now
			m.mu.Lock()
			m.lastFrame[player] = now // 下发即置基线，给 WASAPI 激活 + 首帧留看门狗宽限
			m.mu.Unlock()
			var helperGen uint64
			var jobOK bool
			if m.helper != nil {
				helperGen = m.helper.gen
				jobOK = m.helper.jobOK
			}
			m.rum.onCaptureStart(helperGen, sid, player, now, jobOK, np.Enabled)
		} else {
			delete(m.dispatched, player)
			delete(m.dispatchedAt, player)
		}
	}
	for player := range m.dispatched {
		if _, ok := want[player]; !ok {
			m.stopCapture(player)
		}
	}
}

// stopCapture 向 helper 下发 stop，并清除该 player 的逐下发状态（dispatched、dispatchedAt、
// lastFrame）。仅 Run 调用。这组状态另有几处同步点，新增逐下发状态须逐一照改：applyControls 的
// capture 成功分支（三者写入）与失败分支（删 dispatched、dispatchedAt）；spawnHelper 重建
// dispatched、dispatchedAt；reapHelper、teardownHelper 将二者置 nil 并重建 lastFrame。
func (m *Manager) stopCapture(player string) {
	m.sendControl("stop " + player)
	delete(m.dispatched, player)
	delete(m.dispatchedAt, player)
	m.mu.Lock()
	delete(m.lastFrame, player)
	m.mu.Unlock()
	m.rum.onCaptureStop(player, time.Now(), m.helper != nil)
}

// bit 把布尔转为控制命令里的 "1"/"0" 位。
func bit(b bool) string {
	if b {
		return "1"
	}
	return "0"
}

// sendControl 向 helper stdin 写一行控制命令。写失败（helper 已退出）返回 false——退出会经 exited
// 通道被下一轮 reconcile 的 reap 处理，这里只如实回报本次是否送达。
func (m *Manager) sendControl(line string) bool {
	if m.helper == nil {
		return false
	}
	if _, err := io.WriteString(m.helper.stdin, line+"\n"); err != nil {
		managerLog.Warn("Failed to send control (helper may have exited): %v", err)
		return false
	}
	return true
}

// checkWatchdog 是帧活性看门狗：在 mu 内快照 want 中各 player 的 lastFrame，锁外经 judgeWatchdog
// 判定（与播放状态无关）。先清除已跑稳 player 的失败记账；再对持续 hangThreshold 无帧的 player
// 逐个记失败：helper 仍有其他路出真帧时只停这几路、helper 不动；否则判 helper 假死，kill 重启。
func (m *Manager) checkWatchdog(want map[string]uint32) {
	now := time.Now()
	rows := make([]frameSnap, 0, len(want))
	m.mu.Lock()
	for player := range want {
		last, ok := m.lastFrame[player]
		rows = append(rows, frameSnap{player: player, last: last, has: ok, dispatchedAt: m.dispatchedAt[player]})
	}
	m.mu.Unlock()

	for _, r := range rows {
		if _, ok := m.captureFails[r.player]; ok && captureStable(r.dispatchedAt, r.last) {
			delete(m.captureFails, r.player)
		}
	}

	stale, killHelper := judgeWatchdog(rows, now)
	for _, player := range stale {
		m.noteCaptureFailure(player, want[player], now) // 按本次下发时刻记账，须先于下方 stopCapture 删除 dispatchedAt
		if !killHelper {
			// helper 仍在出帧：只停这一路（helper 的 active 表须先 stop 才能重新 capture），helper 不动。
			m.stopCapture(player)
		}
	}
	if killHelper {
		managerLog.Warn("%d capture(s) produced no frames for %v, and no other capture has produced a frame since this dispatch; treating the helper as hung, killing and restarting it", len(stale), hangThreshold)
		m.helper.watchdogKill = true
		m.killHelperForRestart()
	}
}

// noteCaptureFailure 按本次下发时刻给 player 记一次捕获失败（pid 为其当前 PID）并打日志；放弃时延后上报
// capture_gave_up，附当前 helper 的 stderr 尾部（激活失败的 HRESULT 在其中）。仅 Run 调用。
func (m *Manager) noteCaptureFailure(player string, pid uint32, now time.Time) {
	f := recordCaptureFailure(m.captureFails[player], now, m.dispatchedAt[player], pid)
	m.captureFails[player] = f
	if f.givenUp {
		managerLog.Warn("Capture for player %q failed %d times in a row; giving up its waveform until its process restarts. Other players are unaffected", player, f.count)
		var tail *tailBuffer
		if m.helper != nil {
			tail = m.helper.stderrTail
		}
		failures := f.count
		m.reportLater(func() TelemetryEvent { return CaptureGaveUpEvent(player, failures, tail.Snapshot()) })
		if !m.shutdown.Load() {
			m.rum.emitGaveUp(player, 0, false, failures, m.helper != nil && m.helper.jobOK)
		}
		return
	}
	managerLog.Warn("Player %q produced no frames for %v; recording capture failure #%d, retrying in %v", player, hangThreshold, f.count, f.retryAt.Sub(now))
}

// spawnHelper 拉起 helper 子进程、建 Job Object 并赋入、起 stdout 解复用与 stderr 读泵两个 goroutine。
func (m *Manager) spawnHelper() error {
	cmd := exec.Command(m.exe, helperFlag)
	// helper 的诊断走 stderr（§0.5）：经自建管道由读泵转发到控制台，同时留尾部供上报。cmd.Stderr 是
	// *os.File，os/exec 把句柄直接交给子进程、不起拷贝 goroutine，cmd.Wait 既不等读泵、也不关读端。
	// 先于 StdinPipe / StdoutPipe 建：它失败时没有别的管道要回收；其后两步失败时由这里关掉它。
	stderrR, stderrW, err := os.Pipe()
	if err != nil {
		return err
	}
	cmd.Stderr = stderrW
	stdin, err := cmd.StdinPipe()
	if err != nil {
		stderrR.Close()
		stderrW.Close()
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		stderrR.Close()
		stderrW.Close()
		return err
	}
	if err := cmd.Start(); err != nil {
		stderrR.Close()
		stderrW.Close()
		return err
	}
	stderrW.Close() // 写端只留在子进程里：子进程退出后读泵读完剩余字节即见 EOF

	// Job Object：KILL_ON_JOB_CLOSE，父死 → 子随内核回收。best-effort——建/赋失败不致命，只记日志、
	// helper 照跑。赋入失败时 helper 不在 Job 内、关句柄杀不掉它，故关闭 job 并保持 0，令
	// killHelperForRestart / teardownHelper / reapHelper 退回 Process.Kill。
	var job windows.Handle
	if j, jerr := createKillOnCloseJob(); jerr != nil {
		managerLog.Warn("Failed to create Job Object (orphan protection falls back to stdin EOF + Process.Kill): %v", jerr)
	} else {
		var aerr error
		h, herr := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(cmd.Process.Pid))
		if herr != nil {
			aerr = i18n.Errorf("failed to open the helper process handle: %w", herr)
		} else {
			if err := assignToJob(j, h); err != nil {
				aerr = i18n.Errorf("assignToJob failed: %w", err)
			}
			windows.CloseHandle(h)
		}
		if aerr != nil {
			windows.CloseHandle(j)
			managerLog.Warn("Helper not assigned to the Job Object (orphan protection falls back to stdin EOF + Process.Kill): %v", aerr)
		} else {
			job = j
		}
	}

	m.helperGen++
	hp := &helperProc{cmd: cmd, stdin: stdin, job: job, jobOK: job != 0, gen: m.helperGen, exited: make(chan struct{}), start: time.Now(), stderrTail: &tailBuffer{}}
	m.helper = hp
	m.dispatched = map[string]uint32{}
	m.dispatchedAt = map[string]time.Time{}

	go m.pumpHelperStderr(stderrR, hp.stderrTail, hp.gen)
	go m.demux(hp, stdout)

	managerLog.Info("Audio capture helper started (pid=%d)", cmd.Process.Pid)
	return nil
}

// demux 是 stdout 解复用 goroutine：增量解帧 → 记最后收帧与转发时刻 → 重编码为自包含帧交 hub 扇出。
// 本地 recover 绝不挂 telemetry.Guard（§1：音频子系统 panic 隔离，不拖垮主线）；helper 输出当
// 不可信数据（坏帧由 Decoder 按 magic 重对齐自跳过）。读到 EOF/错误后 cmd.Wait 回收、close(exited)。
func (m *Manager) demux(hp *helperProc, stdout io.Reader) {
	defer close(hp.exited)
	defer func() {
		if r := recover(); r != nil {
			managerLog.Warn("[demux] panic recovered locally: %v", r)
			reportRecovered("audio-demux", r)
		}
	}()

	var dec frame.Decoder
	buf := make([]byte, 32*1024)
	for {
		n, err := stdout.Read(buf)
		if n > 0 {
			dec.Push(buf[:n])
			for {
				f, ok, derr := dec.Next()
				if derr != nil {
					managerLog.Detail("Dropped bad frame: %v", derr) // Decoder 已跳过，继续
					continue
				}
				if !ok {
					break // 需要更多字节
				}
				// 解码拿 player 路由、再编码成自包含帧转发（与真 /audio-ws「一帧一消息」一致）。
				// 每帧新分配：Encode 返回的切片会被 hub 存入多个订阅通道，不能复用缓冲。
				payload := frame.Encode(nil, f)
				// 转发与记时刻同在 mu 内：idleKeepalive 也在 mu 内判定并广播空闲帧，二者对同一播放器的发送
				// 严格串行，空闲帧不会排在恢复后的真帧之后。时刻取广播返回之后：广播本身若拖延超过
				// noCaptureAfter，取广播前的时刻会让 idleKeepalive 随即补一帧空闲帧。锁序 m.mu → hub 锁，与
				// idleKeepalive 一致。defer 解锁：广播 panic 时不把 mu 留在锁定态。
				var frameNow time.Time
				func() {
					m.mu.Lock()
					defer m.mu.Unlock()
					m.sink.BroadcastAudioFrame(f.Player, payload)
					frameNow = time.Now()
					m.lastFrame[f.Player] = frameNow
					m.lastForward[f.Player] = frameNow
				}()
				m.rum.onFrame(f.Player, f.Flags, frameNow, m.isPlayerPlayingNoLock)
			}
		}
		if err != nil {
			if err != io.EOF {
				managerLog.Detail("Reading helper stdout ended: %v", err)
			}
			break
		}
	}
	// EOF 后再 Wait（os/exec 契约），回收僵尸，并记下退出信息供结算。Wait 不等 stderr 读泵（见 spawnHelper），
	// close(exited) 的时机与改动前相同；这里也不得加任何等读泵的步骤：等待会计进 reapHelper / teardownHelper 的
	// 存活时长，并让等待期间的看门狗对已退出的进程追加失败。
	hp.cmd.Wait()
	hp.waitDone.Store(true)
	hp.recordExit()
}

// pumpHelperStderr 是 helper stderr 的读泵 goroutine（每个 helper 一个）：经 pumpStderr 读到 EOF，每块先写入
// tail、再同步写 m.stderrOut（nil 为 os.Stderr），然后关闭读端。监管路径（demux、reapHelper、teardownHelper、
// 看门狗）都不等它；控制台卡住时它卡在写出这一步，直到控制台恢复或主进程退出。本地 recover，绝不挂 Guard（§1）。
func (m *Manager) pumpHelperStderr(r *os.File, tail *tailBuffer, gen uint64) {
	defer r.Close()
	defer func() {
		if rec := recover(); rec != nil {
			managerLog.Warn("[stderr-pump] panic recovered locally: %v", rec)
			reportRecovered("audio-stderr-pump", rec)
		}
	}()
	out := m.stderrOut
	if out == nil {
		out = os.Stderr
	}
	pumpStderrWithHook(r, tail, out, func(line string) {
		m.rum.handleDiagLineForHelper(gen, line)
	})
}

// reapHelper 回收 exited 已 close 的 helper，记账退避 / 快速失败放弃；看门狗所杀的不计快速失败、
// 不退避。记账之后经 settleExit 结算，放弃时另延后上报 helper_gave_up。仅 Run 调用。
//
// exited 关闭不等于进程已退出：demux panic 被本地恢复时同样 close(exited)，进程可能仍在跑。故回收
// 前先确保终止：关 stdin；job 非 0 时关 job 句柄（KILL_ON_JOB_CLOSE 强杀），否则 Process.Kill，
// 进程已退出时的错误忽略。stdin、cmd、cmd.Process 为 nil 时跳过对应步骤。
func (m *Manager) reapHelper() {
	hp := m.helper
	m.helper = nil
	m.dispatched = nil
	m.dispatchedAt = nil
	if hp.stdin != nil {
		hp.stdin.Close()
	}
	if hp.job != 0 {
		windows.CloseHandle(hp.job)
	} else if hp.cmd != nil && hp.cmd.Process != nil {
		hp.cmd.Process.Kill()
	}
	m.mu.Lock()
	m.lastFrame = map[string]time.Time{}
	m.mu.Unlock()
	m.rum.onHelperEnd(hp.gen, time.Now(), false)

	if time.Since(hp.start) >= quickFailWindow {
		m.quickFails = 0 // 稳定跑过一段 → 重置快速失败计数
		m.backoff = 0    // 同时复位退避：跑稳过的 helper 偶发孤立崩溃从 base 重新退避，不被历史棘轮钉死（仅 Run 访问，无需锁）
	} else if !hp.watchdogKill {
		m.quickFails++
	}
	m.settleExit(hp)
	if hp.watchdogKill {
		// 看门狗所杀：只有超时各路已逐播放器记账，其重试由各自 retryAt 经 filterWant 控制；同被杀但未超时
		// 的路不记账，在本轮 reconcile 随新 helper 立即恢复。不计 helper 快速失败、不抬退避、不推迟 respawnAfter。
		managerLog.Warn("Helper terminated by the watchdog (alive for %v); no backoff, may restart immediately", time.Since(hp.start).Round(time.Millisecond))
		return
	}
	if m.quickFails >= maxQuickFails {
		m.givenUp = true
		managerLog.Warn("Helper has failed fast %d times (spawn failure or exit within %v of starting; watchdog restarts and on-demand teardowns not counted); giving up audio capture for this session (waveform degraded) until the main service restarts", m.quickFails, quickFailWindow)
		m.reportGaveUp(causeQuickExit, nil)
		return
	}
	m.bumpBackoff()
	m.respawnAfter = time.Now().Add(m.backoff)
	managerLog.Warn("Helper exited (alive for %v); restarting in %v", time.Since(hp.start).Round(time.Millisecond), m.backoff)
}

// noteSpawnFailure 处理 spawn 本身失败（exec 起不来，err 为其错误）：同样计快速失败并退避，放弃时延后上报。
func (m *Manager) noteSpawnFailure(err error) {
	m.quickFails++
	if m.quickFails >= maxQuickFails {
		m.givenUp = true
		managerLog.Warn("Helper has failed fast %d times (spawn failure or exit within %v of starting; watchdog restarts and on-demand teardowns not counted); giving up audio capture for this session (waveform degraded) until the main service restarts", m.quickFails, quickFailWindow)
		m.reportGaveUp(causeSpawnFailure, err)
		return
	}
	m.bumpBackoff()
	m.respawnAfter = time.Now().Add(m.backoff)
}

// settleExit 结算一个已退出、已从 m.helper 摘下的 helper：记下它的退出信息与 stderr 尾部（helper_gave_up 用）；
// classifyExit 判为自行退出时延后上报 helper_exited_abnormally。reapHelper 与 teardownHelper 共用，各在自己的
// 快速失败记账之后调用；只安排上报，不阻塞、不改监管状态。仅 Run 调用。
func (m *Manager) settleExit(hp *helperProc) {
	hp.mu.Lock()
	e, killedAt := hp.exit, hp.killMarkedAt
	hp.mu.Unlock()
	m.lastExit, m.lastTail, m.lastJobOK = e, hp.stderrTail, hp.jobOK
	if !classifyExit(e, killedAt) {
		return
	}
	alive, quickFails, tail := e.at.Sub(hp.start), m.quickFails, hp.stderrTail
	if alive < 0 {
		alive = 0 // 退出时刻与 hp.start 都按时钟步进取值，刚启动即崩溃时前者可能略早于后者
	}
	m.reportLater(func() TelemetryEvent { return HelperExitedEvent(e.code, alive, quickFails, tail.Snapshot()) })
	if !m.shutdown.Load() {
		m.rum.emitHelperAbnormalExit(e.code, quickFails, hp.jobOK)
	}
}

// reportGaveUp 在 givenUp 由假转真处延后上报 helper_gave_up：cause 为触发放弃的那次快速失败的来源，spawnErr 为
// spawn 失败的错误（quick_exit 时为 nil），附最近一个结算过的 helper 的退出码与 stderr 尾部。仅 Run 调用。
func (m *Manager) reportGaveUp(cause string, spawnErr error) {
	quickFails, last, tail := m.quickFails, m.lastExit, m.lastTail
	m.reportLater(func() TelemetryEvent {
		return HelperGaveUpEvent(cause, quickFails, last.code, last.known, spawnErr, tail.Snapshot())
	})
	if !m.shutdown.Load() {
		m.rum.emitGaveUp("", last.code, last.known, quickFails, m.lastJobOK)
	}
}

// reportLater 在 reportDelay 之后把 build 构造的事件交给 report，不占 Run goroutine。触发时若主服务已开始关停
// （BeginShutdown / Stop）则丢弃：随主服务一起被结束的 helper 不报（设计 §3.2.2）。build 在触发时才调用，
// stderr 尾部取那时的快照。report 为 nil 时不上报。回调本地 recover，绝不挂 Guard（§1）。
func (m *Manager) reportLater(build func() TelemetryEvent) {
	if m.report == nil {
		return
	}
	time.AfterFunc(m.reportDelay, func() {
		defer func() {
			if r := recover(); r != nil {
				managerLog.Warn("[telemetry-report] panic recovered locally: %v", r)
				reportRecovered("audio-telemetry-report", r)
			}
		}()
		if m.shutdown.Load() {
			return
		}
		m.report(build())
	})
}

// bumpBackoff 指数退避、封顶 backoffCap。
func (m *Manager) bumpBackoff() {
	if m.backoff == 0 {
		m.backoff = backoffBase
	} else {
		m.backoff *= 2
		if m.backoff > backoffCap {
			m.backoff = backoffCap
		}
	}
}

// killHelperForRestart 杀掉假死 helper，不阻塞 Run：记下下手时刻（markKilled），关 stdin + 关 Job（KILL_ON_JOB_CLOSE
// 强杀）→ 进程死 → stdout EOF → demux close(exited) → 下一轮 reconcile 的 reapHelper 回收，同轮即可重启（不退避）。
func (m *Manager) killHelperForRestart() {
	if m.helper == nil {
		return
	}
	m.helper.markKilled()
	m.helper.stdin.Close()
	if m.helper.job != 0 {
		windows.CloseHandle(m.helper.job)
		m.helper.job = 0 // 置 0，避免 reapHelper 二次关闭
	} else {
		m.helper.cmd.Process.Kill() // 无 Job（未建成或未赋入）时退回 Process.Kill
	}
}

// teardownHelper 优雅拆除 helper（无订阅 / stopCh / Run panic 展开）：关 stdin 触发其 stdin-EOF 自杀
// （Task 6 已验），关 Job 兜底强杀，等解复用 goroutine 收尾；存活满 quickFailWindow 的 helper 同样
// 清零快速失败计数与退避，随后经 settleExit 结算（拆除之前已自行退出的照常上报）。无 helper 时为空操作。
// 仅 Run 调用，可阻塞（非高频），但不等 stderr 读泵。
func (m *Manager) teardownHelper() {
	if m.helper == nil {
		return
	}
	hp := m.helper
	m.helper = nil
	m.dispatched = nil
	m.dispatchedAt = nil

	hp.markKilled()
	if hp.stdin != nil {
		hp.stdin.Close()
	}
	// 先短等 helper 响应 stdin EOF 排空最终 capture_summary 后自行退出；超时再关 Job / Process.Kill 强杀。
	// 若 exited 已关闭但 demux 未走到 cmd.Wait()（如 panic 本地恢复），无 Job 时同样必须 Process.Kill() 兜底强杀残留进程。
	if !waitExitedTimeout(hp.exited, teardownEOFGrace) {
		if hp.job != 0 {
			windows.CloseHandle(hp.job)
		} else if hp.cmd != nil && hp.cmd.Process != nil {
			hp.cmd.Process.Kill() // 无 Job（未建成或未赋入）兜底强杀，防 helper 卡死令下方 <-hp.exited 永久阻塞 Run
		}
		<-hp.exited // demux 在 stdout 收尾 + cmd.Wait 后 close
	} else if hp.job != 0 {
		windows.CloseHandle(hp.job) // helper 已自行退出或 demux 提前恢复：关闭 Job 既还句柄又兜底杀残留
	} else if !hp.waitDone.Load() && hp.cmd != nil && hp.cmd.Process != nil {
		hp.cmd.Process.Kill() // 无 Job 且 demux 未走到 cmd.Wait()：强杀残留 helper 进程
	}
	if time.Since(hp.start) >= quickFailWindow {
		m.quickFails = 0 // 与 reapHelper 的稳定分支一致，计数不跨订阅会话累积
		m.backoff = 0
	}
	m.settleExit(hp)

	m.mu.Lock()
	m.lastFrame = map[string]time.Time{}
	m.mu.Unlock()
	m.rum.onHelperEnd(hp.gen, time.Now(), !m.shutdown.Load())
}

// sweepOrphans 启动孤儿清扫（best-effort）。Job Object + stdin-EOF 自杀已覆盖「父死→子亡」的
// 常规场景；本清扫只兜底「上次主服务在赋 Job 前就崩」的窄窗残留 helper。
//
// 识别：同名于本 exe（helper 是同一 exe 的 --audio-capture-helper 子命令，进程名与主服务相同，
// Toolhelp 快照只给名区分不开）且命令行含 helperFlag、且 PID≠自身，且父进程已不在。用已在依赖的
// gopsutil 取命令行（不为它引 WMI 等重依赖）。同机可以有换 -addr 启动的另一个实例，它的 helper 父进程
// 仍在，不得清杀（issue #300）。
func (m *Manager) sweepOrphans() {
	self := os.Getpid()
	exeName := filepath.Base(m.exe)
	procs, err := process.Processes()
	if err != nil {
		return
	}
	for _, p := range procs {
		if int(p.Pid) == self {
			continue
		}
		name, err := p.Name()
		if err != nil || !strings.EqualFold(name, exeName) {
			continue
		}
		cmdline, err := p.Cmdline()
		if err != nil || !strings.Contains(cmdline, helperFlag) || !orphaned(p) {
			continue
		}
		managerLog.Warn("Cleaning up leftover orphaned audio helper process pid=%d", p.Pid)
		if err := p.Kill(); err == nil {
			m.orphansSwept.Add(1)
		}
	}
}

// newProcess 即 process.NewProcess，测试替换它以模拟父进程查询失败。
var newProcess = process.NewProcess

// orphaned 报告 p 的父进程是否确已不在：PPID 对应的进程已退出，或该 PID 已被复用（复用者必晚于 p 创建）。任一项
// 查询失败都无法确认，返回 false：宁可留下遗留 helper，也不结束另一实例正在用的。
func orphaned(p *process.Process) bool {
	ppid, err := p.Ppid()
	if err != nil {
		return false
	}
	parent, err := newProcess(ppid)
	if errors.Is(err, process.ErrorProcessNotRunning) {
		return true
	}
	if err != nil {
		return false
	}
	pct, perr := parent.CreateTime()
	ct, err := p.CreateTime()
	return perr == nil && err == nil && pct > ct
}

// isClosed 非阻塞判定一个 struct{} 通道是否已关闭。
func isClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}
