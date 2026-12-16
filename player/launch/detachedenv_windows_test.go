package launch

// 本文件只测 DetachedEnv（#297，设计 3.4 与 7.8 第 54 条）：给定的环境变量只交给被拉起的进程，本进程的环境不变；
// 经 cmd.exe 中转与退回直接启动都如此；返回的是它直接创建的那个进程的身份。被拉起的是本包的假播放器（测试二进制的
// GUI 副本），用例结束时经核对过映像的句柄结束它。
//
// 变异自证（go test -overlay 换入改过的 launch_windows.go，实测变红的用例）：
//   - 以 os.Setenv 代替只给子进程设：TestDetachedEnvOnlyChild（本进程环境改变）；
//   - 中转时不设 exec.Cmd.Env：TestDetachedEnvOnlyChild/经中转；直接启动时不设：TestDetachedEnvOnlyChild/直接启动；
//   - 不返回中转 cmd 的身份：TestDetachedEnvSpawned/经中转；不返回直接启动的进程的身份：TestDetachedEnvSpawned/直接启动；
//   - 去掉入口的 Gate：TestDetachedEnvGate。

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// playerEnv 把假播放器的角色、报告与存活时长设进本进程的环境（用例结束时还原），返回含这几项的环境副本。
// 角色同时设在本进程里：DetachedEnv 若没把 env 交给被拉起的进程（变异或缺陷），假播放器仍按角色写报告、退出，
// 而不是在没有角色时把整个测试包当作普通测试运行、再一层层拉起新的假播放器。
//
// 本文件的用例在包里最先拉起假播放器：全量测试并行时，新写出的假播放器首次启动实测超过 waitLimit（10 s）两次，
// 这里把等中转 cmd 退出的上限放宽到 60 s，用例结束时还原。
func playerEnv(t *testing.T, rep string) []string {
	t.Helper()
	old := waitLimit
	waitLimit = 60 * time.Second
	t.Cleanup(func() { waitLimit = old })
	t.Setenv(envRole, "player")
	t.Setenv(envReport, rep)
	t.Setenv(envLinger, "30s")
	return os.Environ()
}

// startEnv 以 DetachedEnv 拉起假播放器 exe，给它 probe 作为 envProbe 的值，返回拉起的结果与假播放器的报告。
func startEnv(t *testing.T, exe, probe string) (bool, Spawned, report) {
	t.Helper()
	rep := filepath.Join(t.TempDir(), "player.json")
	env := append(playerEnv(t, rep), envProbe+"="+probe)
	detached, sp, err := DetachedEnv(exe, nil, "", env)
	if err != nil {
		t.Fatalf("DetachedEnv: %v", err)
	}
	r := waitReport(t, rep, 30*time.Second)
	own(t, r.PID, exe)
	return detached, sp, r
}

// 第 54 条：经中转与退回直接启动（路径含 %），假播放器都收到给定的变量；本进程的环境不变。Detached 拉起的收不到。
func TestDetachedEnvOnlyChild(t *testing.T) {
	if os.Getenv(envProbe) != "" {
		t.Skipf("本进程的环境里已有 %s", envProbe)
	}
	for _, c := range []struct {
		name     string
		dir      string
		detached bool
	}{{"经中转", "player", true}, {"直接启动", "pl%ay%er", false}} {
		t.Run(c.name, func(t *testing.T) {
			exe := fakePlayer(t, filepath.Join(t.TempDir(), c.dir, "player.exe"))
			detached, _, r := startEnv(t, exe, "--remote-debugging-port=9225")
			if detached != c.detached {
				t.Errorf("detached = %v，期望 %v", detached, c.detached)
			}
			if r.Env != "--remote-debugging-port=9225" {
				t.Errorf("假播放器收到 %s=%q", envProbe, r.Env)
			}
			if v, ok := os.LookupEnv(envProbe); ok {
				t.Errorf("本进程的环境被改了：%s=%q", envProbe, v)
			}
		})
	}
	t.Run("Detached 不带给定的变量", func(t *testing.T) {
		exe := fakePlayer(t, filepath.Join(t.TempDir(), "player", "player.exe"))
		rep := filepath.Join(t.TempDir(), "player.json")
		playerEnv(t, rep)
		if detached, err := Detached(exe, nil, ""); err != nil || !detached {
			t.Fatalf("Detached = (%v, %v)", detached, err)
		}
		r := waitReport(t, rep, 30*time.Second)
		own(t, r.PID, exe)
		if r.Env != "" {
			t.Errorf("Detached 拉起的假播放器收到 %s=%q", envProbe, r.Env)
		}
	})
}

// 第 54 条：返回的 PID 与创建时间。经中转时为中转 cmd 的：返回之时假播放器已在快照里，且是它的子进程（父进程号
// 相同、创建时间不早于它）；直接启动时为假播放器本身的。
func TestDetachedEnvSpawned(t *testing.T) {
	t.Run("经中转", func(t *testing.T) {
		exe := fakePlayer(t, filepath.Join(t.TempDir(), "player", "player.exe"))
		rep := filepath.Join(t.TempDir(), "player.json")
		detached, sp, err := DetachedEnv(exe, nil, "", playerEnv(t, rep))
		if err != nil || !detached {
			t.Fatalf("DetachedEnv = (%v, %+v, %v)", detached, sp, err)
		}
		// 返回之时（不等报告）假播放器已在快照里，父进程号为中转 cmd。
		var child *windows.ProcessEntry32
		for _, e := range snapshot() {
			if e.ParentProcessID == sp.PID && windows.UTF16ToString(e.ExeFile[:]) == "player.exe" {
				e := e
				child = &e
			}
		}
		if child == nil {
			t.Fatalf("DetachedEnv 返回之时快照里没有父进程号为 %d 的假播放器", sp.PID)
		}
		h := own(t, int(child.ProcessID), exe)
		if c := fileTime(h); sp.Created == 0 || c < sp.Created {
			t.Errorf("假播放器创建于 %d，中转 cmd 创建于 %d", c, sp.Created)
		}
		if r := waitReport(t, rep, 30*time.Second); r.PID != int(child.ProcessID) || r.PPID != int(sp.PID) {
			t.Errorf("报告 PID %d、父进程 %d；快照 PID %d、中转 %d", r.PID, r.PPID, child.ProcessID, sp.PID)
		}
	})
	t.Run("直接启动", func(t *testing.T) {
		exe := fakePlayer(t, filepath.Join(t.TempDir(), "pl%ay%er", "player.exe"))
		detached, sp, r := startEnv(t, exe, "x")
		if detached {
			t.Fatal("路径含 % 时应退回直接启动")
		}
		h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(r.PID))
		if err != nil {
			t.Fatal(err)
		}
		defer windows.CloseHandle(h)
		if sp.PID != uint32(r.PID) || sp.Created == 0 || fileTime(h) != sp.Created {
			t.Errorf("Spawned %+v，假播放器 PID %d 创建于 %d", sp, r.PID, fileTime(h))
		}
	})
}

// 入口先过 Gate：WindowsApps 下、空路径 → Gate 的错误，不调用 cmd.exe。
func TestDetachedEnvGate(t *testing.T) {
	store := fakePlayer(t, filepath.Join(t.TempDir(), "WindowsApps", "Pkg_1.0.0.0_x64__abc", "player.exe"))
	for _, exe := range []string{store, ""} {
		rep := fakeShell(t, "marker")
		detached, sp, err := DetachedEnv(exe, nil, "", append(os.Environ(), envProbe+"=x"))
		var pe *PackagedError
		if detached || sp != (Spawned{}) || !(errors.As(err, &pe) || errors.Is(err, ErrExeUnknown)) {
			t.Errorf("DetachedEnv(%q) = (%v, %+v, %v)，期望 Gate 的错误", exe, detached, sp, err)
		}
		if _, err := os.Stat(rep); err == nil {
			t.Errorf("DetachedEnv(%q)：门禁不过，却调用了 cmd.exe", exe)
		}
	}
}

// fileTime 返回 h 所指进程的创建时间（FILETIME），与 Spawned.Created 同一口径；读不到为 0。
func fileTime(h windows.Handle) uint64 {
	var c, e, k, u windows.Filetime
	if windows.GetProcessTimes(h, &c, &e, &k, &u) != nil {
		return 0
	}
	return uint64(c.HighDateTime)<<32 | uint64(c.LowDateTime)
}
