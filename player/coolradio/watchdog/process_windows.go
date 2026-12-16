//go:build windows

package watchdog

import (
	"context"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unsafe"

	"Metabox-Nexus-PlayerCap/player/coolradio/smtc"
	"Metabox-Nexus-PlayerCap/player/launch"

	gnet "github.com/shirou/gopsutil/v3/net"
	"github.com/shirou/gopsutil/v3/process"
	"golang.org/x/sys/windows"
)

var defaultOps = operations{
	snapshot:  snapshot,
	exePath:   exePath,
	created:   createdOf,
	cmdline:   cmdlineOf,
	hostArgs:  hostArgsOf,
	environ:   os.Environ,
	portUp:    portUp,
	occupied:  portOccupied,
	listeners: func() ([]uint32, error) { return listenersOn(DebugPort) },
	open:      openProcess,
	terminate: terminate,
	waitExit:  waitExit,
	closeAll:  closeAll,
	launch:    startHost,
	wait:      waitContext,
	now:       time.Now,
	readPlaybackStatus: func() (smtc.Status, error) {
		return smtc.ReadPlaybackStatus(TargetProcessName) // 实测 AUMID 为 cool-radio.exe（设计 3.7.1）
	},
}

// snapshot 以 Toolhelp 快照列出全部进程；中途出错时返回错误，不返回半份列表。
func snapshot() ([]proc, error) {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil, err
	}
	defer windows.CloseHandle(snap)
	e := windows.ProcessEntry32{Size: uint32(unsafe.Sizeof(windows.ProcessEntry32{}))}
	var out []proc
	for err = windows.Process32First(snap, &e); err == nil; err = windows.Process32Next(snap, &e) {
		out = append(out, proc{PID: e.ProcessID, PPID: e.ParentProcessID, Name: windows.UTF16ToString(e.ExeFile[:])})
	}
	if err != windows.ERROR_NO_MORE_FILES {
		return nil, err
	}
	return out, nil
}

func exePath(pid uint32) string {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return ""
	}
	defer windows.CloseHandle(h)
	exe, _, err := identity(h)
	if err != nil {
		return ""
	}
	return exe
}

func createdOf(pid uint32) (uint64, error) {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return 0, err
	}
	defer windows.CloseHandle(h)
	return creationTime(h)
}

func creationTime(h windows.Handle) (uint64, error) {
	var created, exit, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(h, &created, &exit, &kernel, &user); err != nil {
		return 0, err
	}
	return uint64(created.HighDateTime)<<32 | uint64(created.LowDateTime), nil
}

// identity 在同一句柄上读映像路径与创建时间（同酷我）。
func identity(h windows.Handle) (string, uint64, error) {
	buf := make([]uint16, windows.MAX_LONG_PATH)
	size := uint32(len(buf))
	if err := windows.QueryFullProcessImageName(h, 0, &buf[0], &size); err != nil {
		return "", 0, err
	}
	created, err := creationTime(h)
	if err != nil {
		return "", 0, err
	}
	return windows.UTF16ToString(buf[:size]), created, nil
}

func cmdlineOf(pid uint32) (string, error) {
	p, err := process.NewProcess(int32(pid))
	if err != nil {
		return "", err
	}
	return p.Cmdline()
}

// hostArgsOf 以 CommandLineToArgvW 拆开宿主的命令行，返回程序路径之后的参数；程序路径与映像路径不符即 ErrAmbiguous。
func hostArgsOf(pid uint32, exe string) ([]string, error) {
	cmd, err := cmdlineOf(pid)
	if err != nil {
		return nil, err
	}
	argv, err := windows.DecomposeCommandLine(cmd)
	if err != nil || len(argv) == 0 || !strings.EqualFold(filepath.Clean(argv[0]), filepath.Clean(exe)) {
		return nil, ErrAmbiguous
	}
	return argv[1:], nil
}

// portUp 报告本端口能否取到 DevTools 的版本信息（同 Spotify 的 DebugPortUp）；不走代理。
func portUp(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://127.0.0.1:"+strconv.Itoa(DebugPort)+"/json/version", nil)
	if err != nil {
		return false
	}
	hc := &http.Client{Transport: &http.Transport{Proxy: nil}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	defer hc.CloseIdleConnections()
	resp, err := hc.Do(req)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

// portOccupied 报告本端口是否已有程序在监听（同酷我的 debugPortOccupied）。
func portOccupied(ctx context.Context) bool {
	d := net.Dialer{Timeout: 250 * time.Millisecond}
	c, err := d.DialContext(ctx, "tcp", "127.0.0.1:"+strconv.Itoa(DebugPort))
	if err != nil {
		return false
	}
	_ = c.Close()
	return true
}

// listenersOn 返回在 port 上监听的 IPv4 TCP 套接字所属的进程号（GetExtendedTcpTable，经 gopsutil）。只看 IPv4：本程序
// 连的是 127.0.0.1。gopsutil 读表失败时返回空表，按没有监听处理。
func listenersOn(port uint32) ([]uint32, error) {
	conns, err := gnet.Connections("tcp4")
	if err != nil {
		return nil, err
	}
	var pids []uint32
	for _, c := range conns {
		if c.Status == "LISTEN" && c.Laddr.Port == port {
			pids = append(pids, uint32(c.Pid))
		}
	}
	return pids, nil
}

// openProcess 以 PROCESS_TERMINATE | SYNCHRONIZE | PROCESS_QUERY_LIMITED_INFORMATION 开句柄，在同一句柄上读父进程号、
// 创建时间与映像路径（设计 3.3 第 1 步）。读不到即关闭句柄、返回错误。
func openProcess(pid uint32) (handle, error) {
	h, err := windows.OpenProcess(windows.PROCESS_TERMINATE|windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return handle{}, err
	}
	exe, created, err := identity(h)
	var pbi windows.PROCESS_BASIC_INFORMATION
	if err == nil {
		// InheritedFromUniqueProcessId 是创建者的进程号，进程存续期间不变。
		err = windows.NtQueryInformationProcess(h, windows.ProcessBasicInformation, unsafe.Pointer(&pbi), uint32(unsafe.Sizeof(pbi)), nil)
	}
	if err != nil {
		windows.CloseHandle(h)
		return handle{}, err
	}
	return handle{h: uintptr(h), pid: pid, ppid: uint32(pbi.InheritedFromUniqueProcessId), created: created, exe: exe}, nil
}

// terminate 在计划里的句柄上结束进程，返回第一个错误（已退出的不算错）。
func terminate(hs []handle) error {
	var first error
	for _, h := range hs {
		if err := windows.TerminateProcess(windows.Handle(h.h), 1); err != nil && first == nil {
			if ev, _ := windows.WaitForSingleObject(windows.Handle(h.h), 0); ev == windows.WAIT_OBJECT_0 {
				continue
			}
			first = err
		}
	}
	return first
}

// waitExit 在句柄上等进程退出，合计至多 d；返回到时仍未退出的。
func waitExit(ctx context.Context, hs []handle, d time.Duration) []handle {
	deadline := time.Now().Add(d)
	var alive []handle
	for _, h := range hs {
		for {
			ms := uint32(min(100*time.Millisecond, max(0, time.Until(deadline))) / time.Millisecond)
			ev, err := windows.WaitForSingleObject(windows.Handle(h.h), ms)
			if err == nil && ev == windows.WAIT_OBJECT_0 {
				break
			}
			if err != nil || ctx.Err() != nil || !time.Now().Before(deadline) {
				alive = append(alive, h)
				break
			}
		}
	}
	return alive
}

func closeAll(hs []handle) {
	for _, h := range hs {
		if h.h != 0 {
			windows.CloseHandle(windows.Handle(h.h))
		}
	}
}

var detachEnvFn = launch.DetachedEnv

// startHost 经 launch.DetachedEnv 拉起宿主，只给它设环境变量；不在 PlayerCap 的进程树里（#127）。
func startHost(exe string, args []string, dir string, env []string) (bool, launch.Spawned, error) {
	detached, spawned, err := detachEnvFn(exe, args, dir, env)
	if err == nil && !detached {
		log.Warn("%s was started directly (its path, arguments or working directory cannot be passed through cmd.exe unchanged); it stays in PlayerCap's process tree, so tools that end PlayerCap together with its child processes (such as OBS autostart plugins) will close it as well", TargetProcessName)
		emitRestart("detached_cmd_fallback", 0)
	}
	return detached, spawned, err
}

func waitContext(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
