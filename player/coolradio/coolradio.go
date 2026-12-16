// Package coolradio 经 WebView2 的远程调试读 COOL Radio 页面的全局状态，只输出歌曲信息：与 COOL Radio 播放栏的
// 显示一致，有歌时为歌名、歌手，没有歌时为节目名或「精彩节目」、电台名；封面为播放栏此刻显示的那一张。不输出歌词、
// 时长与位置，对外表现同 Apple Music 的电台（#297，设计 doc/design/coolradio-297-design.md）。
package coolradio

import (
	"context"
	"errors"
	"sync"
	"time"

	"Metabox-Nexus-PlayerCap/config"
	"Metabox-Nexus-PlayerCap/i18n"
	"Metabox-Nexus-PlayerCap/logger"
	"Metabox-Nexus-PlayerCap/player"
	"Metabox-Nexus-PlayerCap/player/coolradio/cdp"
	"Metabox-Nexus-PlayerCap/player/coolradio/watchdog"
	"Metabox-Nexus-PlayerCap/player/launch"
	"Metabox-Nexus-PlayerCap/telemetry"
)

const PlayerName = "coolradio"

func init() { config.RegisterPlayer(PlayerName) }

var log = logger.New("COOL Radio")

type CoolRadioPlayer struct {
	player.BaseEmitter
	pollMs   int
	seen     bool // 本次服务期间是否曾见过 COOL Radio 在运行（仅 Start goroutine 读写）
	stopOnce sync.Once
	// shapeWarned：页面形状不符的 Warn 与上报本次服务运行只做一次（设计 4.5；仅 Start goroutine 读写）。
	shapeWarned bool
}

// New 创建播放器。没有歌词，不用 offset。
func New(pollMs int) *CoolRadioPlayer {
	return &CoolRadioPlayer{BaseEmitter: player.NewBaseEmitter(PlayerName), pollMs: pollMs}
}

func (p *CoolRadioPlayer) Stop() { p.stopOnce.Do(p.BaseEmitter.Stop) }

// EffectivePollInterval 是轮询间隔，低于 200 ms 抬到 200 ms：每拍一次页面内求值，要跟的变化以秒计（设计 4.4）。
func EffectivePollInterval(pollMs int) time.Duration {
	if pollMs < 200 {
		pollMs = 200
	}
	return time.Duration(pollMs) * time.Millisecond
}

func details() player.ProcessDetails {
	return player.ProcessDetails{
		NotRunning:   i18n.T("COOL Radio is not running"),
		Exited:       i18n.T("COOL Radio has exited"),
		Disconnected: i18n.T("COOL Radio connection lost; retrying"),
	}
}

// statusFor 把外层循环的错误映射为状态（设计 3.10）。只用作 EmitStatusIfChanged 的直接实参
// （waitingstatus_lint_test.go 规则 2）。
func statusFor(err error, seen bool) *player.StatusInfo {
	switch {
	case errors.Is(err, watchdog.ErrNotRunning):
		return player.ProcessStatus(false, seen, details(), player.Blocked{})
	case errors.As(err, new(*launch.PackagedError)):
		return player.ProcessStatus(true, true, details(), player.Blocked{
			Reason: player.ReasonVersionUnsupported,
			Detail: i18n.T("COOL Radio Microsoft Store version unsupported (requires the official installer version)"),
		})
	case errors.Is(err, launch.ErrExeUnknown):
		return player.ProcessStatus(true, true, details(), player.Blocked{
			Reason: player.ReasonNoAdmin,
			Detail: i18n.T("Cannot read the COOL Radio installation path (COOL Radio may be running as administrator)"),
		})
	case errors.Is(err, watchdog.ErrForeignDebugger):
		return player.ProcessStatus(true, true, details(), player.Blocked{
			Reason: player.ReasonCDPDisconnected,
			Detail: i18n.T("COOL Radio already has a debug port opened by another program; quit it from the tray and open it again"),
		})
	case errors.Is(err, watchdog.ErrRestartLimited):
		return player.ProcessStatus(true, true, details(), player.Blocked{
			Reason: player.ReasonCDPDisconnected,
			Detail: i18n.T("COOL Radio did not open its debug port after the restart; no automatic restart in this run"),
		})
	default:
		return player.ProcessStatus(true, true, details(), player.Blocked{})
	}
}

// errKind 是外层循环 Warn 去重用的分类键：同一类错误持续时只 Warn 一次。
func errKind(err error) string {
	switch {
	case errors.Is(err, watchdog.ErrNotRunning):
		return "not_running"
	case errors.As(err, new(*launch.PackagedError)):
		return "store"
	case errors.Is(err, launch.ErrExeUnknown):
		return "no_admin"
	case errors.Is(err, watchdog.ErrForeignDebugger):
		return "foreign_debugger"
	case errors.Is(err, watchdog.ErrRestartLimited):
		return "restart_limited"
	case errors.Is(err, watchdog.ErrAmbiguous):
		return "ambiguous"
	default:
		return "other"
	}
}

// 以下为离线测试 Start 用的包级 seam，生产恒指向真实实现。
var (
	ensureDebugMode = watchdog.EnsureDebugMode
	hostRunning     = watchdog.Running
	connectPage     = func(ctx context.Context) (pageSource, error) {
		c, err := cdp.Connect(ctx)
		if err != nil {
			return nil, err // 不把 nil 的 *cdp.Client 装进非 nil 的接口
		}
		return c, nil
	}
	// retryWait 是外层循环失败后重来的间隔（同网易云，设计 3.10）。
	retryWait = 2 * time.Second
)

func wait(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// Start 是外层循环：确保调试端口 → 连接页面 → 会话；会话结束先报状态、后清屏，失败 retryWait 后重来（设计 3.10）。
func (p *CoolRadioPlayer) Start() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		defer telemetry.Guard()
		select {
		case <-p.StopCh:
			cancel()
		case <-ctx.Done():
		}
	}()
	lastKind := ""
	for ctx.Err() == nil {
		ready, err := ensureDebugMode(ctx)
		if err == nil {
			p.seen = true
			var src pageSource
			if src, err = connectPage(ctx); err == nil {
				log.Info("CDP connected, monitoring COOL Radio")
				p.runSession(ctx, src, ready)
				_ = src.Close()
				p.InvalidateSongGen() // 作废在飞的封面回写，别让它在 clear_song_data 之后复活已清空的歌曲信息
				// 状态在前、清空在后：进程已退出报 process_exited，仍在运行（连接断开）报 cdp_disconnected。
				p.EmitStatusIfChanged(player.ProcessStatus(hostRunning(), true, details(), player.Blocked{}))
				p.Emit(player.EventClearSongData, nil)
				lastKind = ""
				if !wait(ctx, retryWait) {
					return
				}
				continue
			}
		}
		if ctx.Err() != nil {
			return
		}
		if !errors.Is(err, watchdog.ErrNotRunning) {
			p.seen = true
		}
		p.EmitStatusIfChanged(statusFor(err, p.seen))
		if kind := errKind(err); kind != lastKind {
			lastKind = kind
			p.warnUnavailable(err)
		}
		if !wait(ctx, retryWait) {
			return
		}
	}
}

// warnUnavailable 在外层循环的错误换了一类时打一条 Warn；COOL Radio 未运行不打。
func (p *CoolRadioPlayer) warnUnavailable(err error) {
	var packaged *launch.PackagedError
	switch {
	case errors.Is(err, watchdog.ErrNotRunning):
	case errors.As(err, &packaged):
		log.Warn("COOL Radio is the Microsoft Store version (%s) and cannot be restarted with the debug port; skipped COOL Radio capture", packaged.ExePath)
	case errors.Is(err, launch.ErrExeUnknown):
		log.Warn("Cannot read the installation path of COOL Radio; it was not restarted automatically. Run COOL Radio with the same privileges as this program")
	case errors.Is(err, watchdog.ErrForeignDebugger):
		log.Warn("COOL Radio already has a debug port opened by another program; it was not restarted. Quit it from the tray and open it again")
	default:
		log.Warn("COOL Radio capture unavailable: %v", err)
	}
}
