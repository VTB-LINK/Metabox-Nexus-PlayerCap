package coolradio

// 本文件测外层循环的状态（设计 3.10）：拉起与重启判定的各种错误映射为哪种非歌名状态，detail 经 i18n.T、reason 非空
// （第 31 条的 3.10 部分）；外层循环每轮只在状态变化时发出、不清屏，错误的 Warn 只在原因变化时打。
//
// 变异自证（go test -overlay 换入改过的 coolradio.go，实测变红的用例）：ErrForeignDebugger 落到默认分支：
// TestStatusForErrors；未运行不看 seen、一律报已退出：TestStatusForErrors、TestOuterLoopStatuses；
// 每轮都 Warn：TestOuterLoopStatuses。

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"Metabox-Nexus-PlayerCap/i18n"
	"Metabox-Nexus-PlayerCap/player"
	"Metabox-Nexus-PlayerCap/player/coolradio/watchdog"
	"Metabox-Nexus-PlayerCap/player/launch"
)

func TestStatusForErrors(t *testing.T) {
	i18n.SetLanguage(i18n.Chinese)
	t.Cleanup(func() { i18n.SetLanguage(i18n.Chinese) })
	cases := []struct {
		name         string
		err          error
		seen         bool
		status, why  string
		detailPrefix string // 中文 detail 的开头
	}{
		{"未运行、没见过", watchdog.ErrNotRunning, false, "waiting_process", player.ReasonProcessNotRunning, "COOL Radio 尚未运行"},
		{"未运行、见过", watchdog.ErrNotRunning, true, "waiting_process", player.ReasonProcessExited, "COOL Radio 已退出"},
		{"商店版", &launch.PackagedError{ExePath: `C:\Program Files\WindowsApps\x\cool-radio.exe`}, true, "standby", player.ReasonVersionUnsupported, "COOL Radio 微软商店版"},
		{"读不到路径", fmt.Errorf("%w: %w", launch.ErrExeUnknown, errors.New("access denied")), true, "standby", player.ReasonNoAdmin, "读不到 COOL Radio 的安装路径"},
		{"别人的调试端口", watchdog.ErrForeignDebugger, true, "standby", player.ReasonCDPDisconnected, "COOL Radio 已由其他程序开启调试端口，请从托盘退出后重新打开"},
		{"重启未确认", watchdog.ErrRestartLimited, true, "standby", player.ReasonCDPDisconnected, "COOL Radio 重启后未开启调试端口，本次运行不再自动重启"},
		{"端口未就绪", watchdog.ErrPortNotReady, true, "standby", player.ReasonCDPDisconnected, "COOL Radio 连接已断开"},
		{"歧义", watchdog.ErrAmbiguous, true, "standby", player.ReasonCDPDisconnected, "COOL Radio 连接已断开"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			st := statusFor(c.err, c.seen)
			if st.Status != c.status || st.Reason != c.why || !strings.HasPrefix(st.Detail, c.detailPrefix) {
				t.Errorf("statusFor = %+v，期望 %s / %s / %q…", *st, c.status, c.why, c.detailPrefix)
			}
		})
	}
	// 英文环境下 detail 是英文原文：经 i18n.T 而不是写死的中文。
	i18n.SetLanguage(i18n.English)
	if st := statusFor(watchdog.ErrForeignDebugger, true); strings.ContainsFunc(st.Detail, func(r rune) bool { return r > 0x2E80 }) {
		t.Errorf("英文环境下 detail 为 %q", st.Detail)
	}
}

// 外层循环：COOL Radio 未运行时每轮只发一次 waiting_process（内容不变不重发），不清屏；进程出现而端口未就绪时改报
// standby。Warn 只在原因变化时打一次。
func TestOuterLoopStatuses(t *testing.T) {
	p, _ := newTestPlayer(t)
	logs := captureLog(t)
	errs := make(chan error, 16)
	oldEnsure, oldWait := ensureDebugMode, retryWait
	ensureDebugMode = func(ctx context.Context) (watchdog.Ready, error) {
		select {
		case err := <-errs:
			return watchdog.Ready{}, err
		case <-ctx.Done():
			return watchdog.Ready{}, ctx.Err()
		}
	}
	retryWait = time.Millisecond
	t.Cleanup(func() { ensureDebugMode, retryWait = oldEnsure, oldWait })
	for range 5 {
		errs <- watchdog.ErrNotRunning
	}
	errs <- watchdog.ErrPortNotReady
	errs <- watchdog.ErrPortNotReady
	done := make(chan struct{})
	go func() { p.Start(); close(done) }()
	deadline := time.Now().Add(5 * time.Second)
	for len(errs) > 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond)
	p.Stop()
	<-done
	var got []string
	for _, e := range drain(p) {
		if e.Type == player.EventClearSongData {
			t.Fatal("外层循环在没有会话时清屏了")
		}
		st := e.Data.(*player.StatusInfo)
		got = append(got, st.Status+"/"+st.Reason)
	}
	want := []string{"waiting_process/" + player.ReasonProcessNotRunning, "standby/" + player.ReasonCDPDisconnected}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("状态序列 %v，期望 %v", got, want)
	}
	if n := logs.count("[!]"); n != 1 || logs.count("COOL Radio capture unavailable") != 1 {
		t.Errorf("Warn %d 条，期望端口未就绪的恰一条：\n%s", n, logs)
	}
}
