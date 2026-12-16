//go:build windows

package watchdog

// 本文件在真实系统上核对 process_windows.go 的读数，对象只有本测试进程自身与它自己开的回环监听：不启动、不结束任何
// 进程，不碰 COOL Radio 与 9225。
//
// 变异自证（go test -overlay 换入改过的 process_windows.go，实测变红）：句柄上不读父进程号：
// TestOpenProcessReadsIdentityOnHandle；监听表不按端口过滤：TestListenersOnLoopback。

import (
	"net"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// 句柄上读的父进程号、创建时间与映像路径（设计 3.3 第 1 步）：父进程号即 os.Getppid()，映像名即本测试程序。
func TestOpenProcessReadsIdentityOnHandle(t *testing.T) {
	h, err := openProcess(uint32(os.Getpid()))
	if err != nil {
		t.Fatalf("openProcess: %v", err)
	}
	defer closeAll([]handle{h})
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if h.ppid != uint32(os.Getppid()) || h.created == 0 || !sameName(h.exe, filepath.Base(self)) {
		t.Errorf("句柄上读得 父进程号 %d、创建时间 %d、映像 %q；期望父进程号 %d、映像名 %q", h.ppid, h.created, h.exe, os.Getppid(), filepath.Base(self))
	}
	if c, err := createdOf(uint32(os.Getpid())); err != nil || c != h.created {
		t.Errorf("另开句柄读的创建时间 %d（%v），与 %d 不同", c, err, h.created)
	}
}

// 端口的监听者（设计 3.5）：本进程在回环上监听的端口，监听表里恰为本进程；关闭之后不再有监听。
func TestListenersOnLoopback(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := uint32(ln.Addr().(*net.TCPAddr).Port)
	pids, err := listenersOn(port)
	if err != nil || !slices.Equal(pids, []uint32{uint32(os.Getpid())}) {
		t.Errorf("监听 %d 时读得 %v（%v），期望恰为本进程 %d", port, pids, err, os.Getpid())
	}
	ln.Close()
	if pids, err := listenersOn(port); err != nil || len(pids) != 0 {
		t.Errorf("关闭之后读得 %v（%v），期望没有监听", pids, err)
	}
}
