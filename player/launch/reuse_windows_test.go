package launch

// 本文件只测两件事（Codex 审查提出，issue #127）：
//   - 中转 cmd.exe 的进程句柄被持有，它的 PID 不会被复用：播放器记着的父进程 ID 就是这个 PID，被 PlayerCap 之后
//     启动的子进程复用并存活到 OBS 退出时，Autostarter 会沿 PlayerCap → 该子进程 → 播放器递归结束播放器；
//   - dir 为空时按本进程实际的当前目录判断能否经 cmd 转交：cmd 不接受 UNC 的当前目录，会改用 Windows 目录。

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// snapshotChildren 返回当前进程快照中全部 ParentProcessID 等于 ppid 的条目，与生产 hasLiveChild 判据一致。
func snapshotChildren(ppid uint32) []windows.ProcessEntry32 {
	var out []windows.ProcessEntry32
	for _, e := range snapshot() {
		if e.ParentProcessID == ppid {
			out = append(out, e)
		}
	}
	return out
}

// childless 起一个没有子进程、会活一阵的进程（测试二进制扮演 hang 角色），返回它的 PID；用例结束时结束它。
// holdRelay 的旧句柄判定看「有没有存活的子进程」，用本测试进程自己的 PID 会因为它可能有别的子进程而不稳定。
// 不加 CREATE_NO_WINDOW 以免给 hang 额外派生 conhost.exe；若新进程 PID 撞上外部已退出父进程遗留的存活孤儿
// PPID，则先保活占位再重试，防止下一次启动立刻复用同一个撞车 PID。
func childless(t *testing.T) int {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	var collided []*exec.Cmd
	defer func() {
		for _, c := range collided {
			c.Process.Kill()
			c.Wait()
		}
	}()
	const maxAttempts = 10
	for attempt := range maxAttempts {
		c := exec.Command(self)
		c.Env = append(os.Environ(), envRole+"=hang", envReport+"="+filepath.Join(dir, fmt.Sprintf("hang-%d.json", attempt)))
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		if len(snapshotChildren(uint32(c.Process.Pid))) == 0 {
			t.Cleanup(func() { c.Process.Kill(); c.Wait() })
			return c.Process.Pid
		}
		collided = append(collided, c)
	}
	t.Fatalf("连续 %d 次启动 hang 进程均撞上已有孤儿 PPID", maxAttempts)
	return 0
}

// hasForeignOrphanChild 报告中转进程 relay 在快照中是否存在前任同 PID 进程遗留的外部存活孤儿
// （跳过本次拉起的假播放器 playerPID 与本次中转派生的 conhost.exe）。
func hasForeignOrphanChild(relay, playerPID uint32, relayCreated int64) bool {
	for _, e := range snapshotChildren(relay) {
		if e.ProcessID == playerPID {
			continue
		}
		ch, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, e.ProcessID)
		if err == nil {
			ct := creationTime(ch)
			windows.CloseHandle(ch)
			if ct > 0 && relayCreated > 0 && ct < relayCreated {
				return true
			}
			continue
		}
		if errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
			continue
		}
		if !strings.EqualFold(windows.UTF16ToString(e.ExeFile[:]), "conhost.exe") {
			return true
		}
	}
	return false
}

// waitNoSnapshotChildren 有界轮询快照直至不再有 ParentProcessID == ppid 的进程。
// Detached 启动的 cmd.exe 带 CREATE_NO_WINDOW，其隐藏 conhost.exe 在高负载下可能晚于假播放器退出，
// 需等它从快照消失后再调 holdRelay 验证旧句柄关闭。
func waitNoSnapshotChildren(t *testing.T, ppid uint32, limit time.Duration) {
	t.Helper()
	deadline := time.Now().Add(limit)
	var kids []windows.ProcessEntry32
	for {
		kids = snapshotChildren(ppid)
		if len(kids) == 0 {
			return
		}
		if !time.Now().Before(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	desc := make([]string, 0, len(kids))
	for _, e := range kids {
		desc = append(desc, fmt.Sprintf("%s(%d)", windows.UTF16ToString(e.ExeFile[:]), e.ProcessID))
	}
	t.Fatalf("%v 内中转进程 %d 在快照中仍有残留子进程：%s", limit, ppid, strings.Join(desc, ", "))
}

// heldPIDs 返回某播放器路径下持有的全部句柄所指进程的 PID。
func heldPIDs(exe string) (pids []uint32) {
	heldMu.Lock()
	defer heldMu.Unlock()
	for _, h := range held[strings.ToLower(exe)] {
		if id, err := windows.GetProcessId(h); err == nil {
			pids = append(pids, id)
		}
	}
	return pids
}

func containsPID(pids []uint32, pid uint32) bool {
	for _, p := range pids {
		if p == pid {
			return true
		}
	}
	return false
}

// TestDetachedHoldsRelayHandle
//
// 防的缺陷与变异（实测变红）：Detached 不调用 holdRelay（中转 cmd 的进程对象随 cmd.Wait 释放，PID 可被复用）——
// 持有列表里没有播放器的父进程，按该 PID 也打不开进程。
func TestDetachedHoldsRelayHandle(t *testing.T) {
	tmp := t.TempDir()
	player := fakePlayer(t, filepath.Join(tmp, "player", "player.exe"))
	rep := filepath.Join(tmp, "player.json")
	t.Setenv(envRole, "player") // cmd.exe 与 start 把环境变量原样传给假播放器
	t.Setenv(envReport, rep)
	t.Setenv(envLinger, lingerCap.String())

	detached, err := Detached(player, []string{"--remote-debugging-port=9222"}, "")
	if err != nil || !detached {
		t.Fatalf("Detached = (%v, %v)，期望 (true, nil)", detached, err)
	}
	r := waitReport(t, rep, 30*time.Second)
	own(t, r.PID, player)
	relay := uint32(r.PPID)

	if !containsPID(heldPIDs(player), relay) {
		t.Errorf("播放器的父进程（中转 cmd，PID %d）的句柄不在持有列表里，它的 PID 可被复用", relay)
	}

	// 中转进程早已退出；只要有句柄在，进程对象就还在，按 PID 仍能打开。
	h, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, relay)
	if err != nil {
		t.Fatalf("按 PID %d 打不开中转进程：它的进程对象已被释放，PID 可被复用：%v", relay, err)
	}
	defer windows.CloseHandle(h)
	if !exited(h, 0) {
		t.Errorf("中转进程 %d 还没有退出", relay)
	}
}

// TestHoldRelayKeepsHandleOfLivePlayer（Codex 第三轮提出）
//
// 防的缺陷与变异（实测变红）：同一播放器再次拉起时无条件换掉旧句柄——上一个实例若还活着（例如网易云的
// taskkill 失败而 EnsureDebugMode 照常往下拉起），它记着的中转 PID 又可被复用；永远不关闭旧句柄——重启不成功的
// 播放器会让句柄无限累积。播放器还活着时旧句柄必须保留，播放器退出之后再拉起时必须关闭。
//
// 加固说明（issue #280）：生产 hasLiveChild 按 R3-92 只按 ParentProcessID 保守判定，因此用例避开中转 PID
// 恰好撞上系统外部孤儿 PPID 的情形，并在假播放器退出后等待中转 cmd.exe 派生的隐藏 conhost.exe 退出快照。
func TestHoldRelayKeepsHandleOfLivePlayer(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv(envRole, "player")
	t.Setenv(envLinger, lingerCap.String())

	var (
		player    string
		ph        windows.Handle
		relay     uint32
		abandoned []string
	)
	defer func() {
		if len(abandoned) == 0 {
			return
		}
		heldMu.Lock()
		defer heldMu.Unlock()
		for _, oldExe := range abandoned {
			key := strings.ToLower(oldExe)
			for _, h := range held[key] {
				windows.CloseHandle(h)
			}
			delete(held, key)
		}
	}()

	const maxAttempts = 5
	for attempt := range maxAttempts {
		cand := fakePlayer(t, filepath.Join(tmp, fmt.Sprintf("player-%d", attempt), "player.exe"))
		rep := filepath.Join(tmp, fmt.Sprintf("player-%d.json", attempt))
		t.Setenv(envReport, rep)
		if detached, err := Detached(cand, nil, ""); err != nil || !detached {
			t.Fatalf("Detached = (%v, %v)，期望 (true, nil)", detached, err)
		}
		r := waitReport(t, rep, 30*time.Second)
		candPH := own(t, r.PID, cand)
		candRelay := uint32(r.PPID)
		var relayCreated int64
		if rh, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, candRelay); err == nil {
			relayCreated = creationTime(rh)
			windows.CloseHandle(rh)
		}
		if hasForeignOrphanChild(candRelay, uint32(r.PID), relayCreated) {
			windows.TerminateProcess(candPH, 1)
			exited(candPH, 5*time.Second)
			abandoned = append(abandoned, cand)
			continue
		}
		player, ph, relay = cand, candPH, candRelay
		break
	}
	if player == "" {
		t.Fatalf("连续 %d 次拉起假播放器，中转 PID 均撞上外部孤儿 PPID", maxAttempts)
	}

	second := childless(t)
	holdRelay(player, second) // 同一播放器再次拉起，而上一个实例还活着
	got := heldPIDs(player)
	if !containsPID(got, relay) || !containsPID(got, uint32(second)) {
		t.Fatalf("上一个实例还活着，旧中转（%d）与新中转（%d）的句柄都应在，得到 %v", relay, second, got)
	}

	windows.TerminateProcess(ph, 1)
	if !exited(ph, 5*time.Second) {
		t.Fatal("假播放器没有退出")
	}
	waitNoSnapshotChildren(t, relay, 5*time.Second)

	third := childless(t)
	holdRelay(player, third) // 播放器已退出后再次拉起
	if got := heldPIDs(player); len(got) != 1 || got[0] != uint32(third) {
		t.Errorf("播放器已退出，旧句柄应全部关闭、只剩最新的 %d（旧中转 %d，次中转 %d），得到 %v", third, relay, second, got)
	}
}

// TestHoldRelayPerPlayer（Codex 第二轮提出）
//
// 防的缺陷与变异（实测变红）：句柄不按播放器分槽（一个全局槽或全局上限）——播放器 A 反复重启会换掉仍在运行的
// 播放器 B 的句柄，B 的中转 PID 又可被复用；路径大小写不同被当成两个播放器。只比较持有的句柄值的集合，不依赖
// 内部的键格式。
func TestHoldRelayPerPlayer(t *testing.T) {
	const a, b = `C:\Apps\A\player.exe`, `C:\Apps\B\player.exe`
	pid := childless(t)
	snap := func() map[windows.Handle]bool {
		heldMu.Lock()
		defer heldMu.Unlock()
		m := map[windows.Handle]bool{}
		for _, hs := range held {
			for _, h := range hs {
				m[h] = true
			}
		}
		return m
	}
	added := func(after, before map[windows.Handle]bool) (r []windows.Handle) {
		for h := range after {
			if !before[h] {
				r = append(r, h)
			}
		}
		return r
	}
	base := snap()
	holdRelay(a, pid)
	afterA := snap()
	holdRelay(b, pid)
	afterB := snap()
	ha, hb := added(afterA, base), added(afterB, afterA)
	if len(ha) != 1 || len(hb) != 1 || !afterB[ha[0]] {
		t.Fatalf("A、B 应各占一个槽、互不替换，得到 A 新增 %d 个、B 新增 %d 个，A 的句柄保留=%v", len(ha), len(hb), len(ha) == 1 && afterB[ha[0]])
	}

	holdRelay(a, pid) // 播放器 A 再次拉起
	afterA2 := snap()
	if !afterA2[hb[0]] {
		t.Errorf("播放器 A 再次拉起时，播放器 B 的句柄被换掉了")
	}
	if afterA2[ha[0]] || len(added(afterA2, afterB)) != 1 {
		t.Errorf("A 再次拉起后应以一个新句柄换掉自己的旧句柄")
	}

	holdRelay(strings.ToUpper(a), pid) // 大小写不同的同一路径是同一个播放器
	afterA3 := snap()
	if !afterA3[hb[0]] || len(added(afterA3, afterA2)) != 1 || len(added(afterA2, afterA3)) != 1 {
		t.Errorf("路径大小写不同应是同一个播放器：A 的句柄应被换成一个新的，B 的不动")
	}
}

// TestHoldRelayReleasesReplaced
//
// 防的缺陷与变异（实测变红）：换掉旧句柄时不关闭它（重启不成功的播放器会让 Detached 反复被调用，句柄无限累积）。
// 同一播放器反复拉起 50 次，本进程的句柄数不得随之增长。
func TestHoldRelayReleasesReplaced(t *testing.T) {
	const exe = `C:\Apps\Leak\player.exe`
	pid := childless(t)
	holdRelay(exe, pid) // 先占好这个槽
	before := handleCount(t)
	for range 50 {
		holdRelay(exe, pid)
	}
	if grew := handleCount(t) - before; grew > 3 {
		t.Errorf("同一播放器拉起 50 次，句柄数增长了 %d：被换掉的旧句柄没有关闭", grew)
	}
}

func handleCount(t *testing.T) int {
	t.Helper()
	var n uint32
	r, _, err := procGetProcessHandleCount.Call(uintptr(windows.CurrentProcess()), uintptr(unsafe.Pointer(&n)))
	if r == 0 {
		t.Fatalf("GetProcessHandleCount: %v", err)
	}
	return int(n)
}

var procGetProcessHandleCount = windows.NewLazySystemDLL("kernel32.dll").NewProc("GetProcessHandleCount")

// TestInheritedUNCWorkingDirectoryFallsBack
//
// 防的缺陷与变异（实测变红）：command 只按传入的 dir 判断、不看继承的当前目录——网易云与 Spotify 都传空 dir，
// 本进程的当前目录是 UNC 时仍经 cmd 中转，播放器的工作目录变成 C:\Windows 却不打退路 Warn。
func TestInheritedUNCWorkingDirectoryFallsBack(t *testing.T) {
	const exe = `C:\Apps\player.exe`
	for _, c := range []struct {
		name      string
		wd        string
		wdErr     error
		dir       string
		wantShell bool
	}{
		{"空 dir、当前目录是 UNC → 退路", `\\server\share\PlayerCap`, nil, "", false},
		{"空 dir、当前目录是斜杠写法的 UNC → 退路", `//server/share/PlayerCap`, nil, "", false},
		{"空 dir、当前目录是本地目录 → 中转", `C:\PlayerCap`, nil, "", true},
		{"给了本地 dir、当前目录是 UNC → 中转（cmd 的当前目录取 dir）", `\\server\share\PlayerCap`, nil, `C:\Apps`, true},
		{"给了 UNC dir、当前目录是本地目录 → 退路", `C:\PlayerCap`, nil, `\\server\share\Apps`, false},
		{"取不到当前目录 → 按可转交处理", "", errors.New("no cwd"), "", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			old := getwd
			getwd = func() (string, error) { return c.wd, c.wdErr }
			t.Cleanup(func() { getwd = old })

			cmd, viaShell := command(context.Background(), exe, nil, c.dir)
			if viaShell != c.wantShell {
				t.Errorf("viaShell = %v，期望 %v", viaShell, c.wantShell)
			}
			if cmd.Dir != c.dir {
				t.Errorf("cmd.Dir = %q，期望原样的 %q（退路也不得把继承的目录写进 Dir）", cmd.Dir, c.dir)
			}
		})
	}
}
