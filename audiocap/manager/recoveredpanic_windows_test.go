//go:build windows

package manager

// 本文件只测一件事：管理器里四处本地 recover 把 panic 交给遥测（issue #121），且原有语义不变——panic 止于本地、
// goroutine 照常收尾；没有 panic 的正常路径不上报。上报本身的开关、去重、不阻塞、不抛出由
// telemetry/recoveredpanic_test.go 守，这里把 reportRecovered 换成记录调用的桩。

import (
	"bytes"
	"io"
	"os"
	"os/exec"
	"sync"
	"testing"
	"time"

	"Metabox-Nexus-PlayerCap/audiocap/frame"
)

type recoveredCall struct {
	site string
	r    any
}

// fakeReportRecovered 把 reportRecovered 换成记录调用的桩，返回取记录快照的函数。
func fakeReportRecovered(t *testing.T) func() []recoveredCall {
	t.Helper()
	var mu sync.Mutex
	var calls []recoveredCall
	orig := reportRecovered
	reportRecovered = func(site string, r any) {
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, recoveredCall{site, r})
	}
	t.Cleanup(func() { reportRecovered = orig })
	return func() []recoveredCall {
		mu.Lock()
		defer mu.Unlock()
		return append([]recoveredCall(nil), calls...)
	}
}

// checkCalls 断言上报记录恰为 want（nil 表示一次都没有）。
func checkCalls(t *testing.T, got []recoveredCall, want *recoveredCall) {
	t.Helper()
	if want == nil {
		if len(got) != 0 {
			t.Fatalf("没有 panic 却上报了: %v", got)
		}
		return
	}
	if len(got) != 1 || got[0] != *want {
		t.Fatalf("上报记录 = %v，期望恰为一次 %v", got, *want)
	}
}

// runCatching 跑 fn，返回穿出来的 panic 值（nil 表示没有）。
func runCatching(fn func()) (escaped any) {
	defer func() { escaped = recover() }()
	fn()
	return nil
}

const injectedPanic = "测试注入的音频 panic"

// panicBroadcastSink 的 BroadcastAudioFrame 会 panic，其余同 idleSink。
type panicBroadcastSink struct{ idleSink }

func (panicBroadcastSink) BroadcastAudioFrame(string, []byte) { panic(injectedPanic) }

// TestDemuxRecoveredPanicReported 断言 demux 转发时 panic：上报一次（site audio-demux，值为原 panic 值）、不穿出、
// 照常 close(exited)（Run 据此回收并重启 helper）；正常解帧到 EOF 不上报。
//
// 变异自证（实测）：删掉 demux 里的上报调用，panic 一例红；上报之后改成重新抛出，panic 一例红；把上报挪到 recover
// 判断之外（每次退出都报），正常一例红。
func TestDemuxRecoveredPanicReported(t *testing.T) {
	stream := frame.Encode(nil, frame.Frame{Player: "kugou", Epoch: 1})
	for _, c := range []struct {
		name string
		sink AudioSink
		want *recoveredCall
	}{
		{"转发时 panic", panicBroadcastSink{idleSink{ch: make(chan []byte, 1)}}, &recoveredCall{"audio-demux", injectedPanic}},
		{"正常解帧到 EOF", idleSink{ch: make(chan []byte, 1)}, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			calls := fakeReportRecovered(t)
			m := New(c.sink, nil, nil, 25, "")
			hp := &helperProc{cmd: &exec.Cmd{}, exited: make(chan struct{})}

			if escaped := runCatching(func() { m.demux(hp, bytes.NewReader(stream)) }); escaped != nil {
				t.Fatalf("demux 的 panic 穿了出来: %v —— 会杀掉主进程", escaped)
			}
			if !isClosed(hp.exited) {
				t.Fatal("demux 返回后 exited 未关闭 —— Run 不会回收这个 helper")
			}
			checkCalls(t, calls(), c.want)
		})
	}
}

// rootPanicSink 的 HasRootSubscriber 会 panic，其余同 idleSink。
type rootPanicSink struct{ idleSink }

func (rootPanicSink) HasRootSubscriber() bool { panic(injectedPanic) }

// TestIdleKeepaliveRecoveredPanicReported 断言 idleKeepalive 在一拍里 panic：上报一次（site audio-idle-keepalive）、
// 不穿出、goroutine 结束；正常推帧直到 Stop 不上报。
//
// 变异自证（实测）：删掉 idleKeepalive 里的上报调用，panic 一例红；上报之后改成重新抛出，panic 一例红。
func TestIdleKeepaliveRecoveredPanicReported(t *testing.T) {
	for _, c := range []struct {
		name string
		sink AudioSink
		want *recoveredCall
	}{
		{"判定时 panic", rootPanicSink{idleSink{ch: make(chan []byte, 1)}}, &recoveredCall{"audio-idle-keepalive", injectedPanic}},
		{"正常推帧到 Stop", idleSink{ch: make(chan []byte, 1), root: true}, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			calls := fakeReportRecovered(t)
			m := New(c.sink, nil, nil, 25, "")
			t.Cleanup(m.Stop)
			done := make(chan any, 1)
			go func() { done <- runCatching(m.idleKeepalive) }()

			if c.want == nil {
				select {
				case <-c.sink.(idleSink).ch: // 至少推出一帧，证明跑过一拍
				case <-time.After(2 * time.Second):
					t.Fatal("2s 内未收到空闲帧")
				}
				m.Stop()
			}
			select {
			case escaped := <-done:
				if escaped != nil {
					t.Fatalf("idleKeepalive 的 panic 穿了出来: %v", escaped)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("2s 内 idleKeepalive 未返回")
			}
			checkCalls(t, calls(), c.want)
		})
	}
}

// panicWriter 的 Write 会 panic。
type panicWriter struct{}

func (panicWriter) Write([]byte) (int, error) { panic(injectedPanic) }

// TestStderrPumpRecoveredPanicReported 断言 helper stderr 读泵转发时 panic：上报一次（site audio-stderr-pump）、
// 不穿出；正常读到 EOF 不上报、字节原样转发。
//
// 变异自证（实测）：删掉 pumpHelperStderr 里的上报调用，panic 一例红；上报之后改成重新抛出，panic 一例红。
func TestStderrPumpRecoveredPanicReported(t *testing.T) {
	for _, c := range []struct {
		name string
		out  io.Writer
		want *recoveredCall
	}{
		{"转发时 panic", panicWriter{}, &recoveredCall{"audio-stderr-pump", injectedPanic}},
		{"正常读到 EOF", &bytes.Buffer{}, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			calls := fakeReportRecovered(t)
			r, w, err := os.Pipe()
			if err != nil {
				t.Fatalf("os.Pipe: %v", err)
			}
			if _, err := w.WriteString("helper line\n"); err != nil {
				t.Fatalf("写管道: %v", err)
			}
			w.Close()
			m := New(idleSink{}, nil, nil, 25, "")
			m.stderrOut = c.out

			if escaped := runCatching(func() { m.pumpHelperStderr(r, &tailBuffer{}, 1) }); escaped != nil {
				t.Fatalf("读泵的 panic 穿了出来: %v", escaped)
			}
			if b, ok := c.out.(*bytes.Buffer); ok && b.String() != "helper line\n" {
				t.Fatalf("转发内容 = %q，期望原样 %q", b.String(), "helper line\n")
			}
			checkCalls(t, calls(), c.want)
		})
	}
}

// TestReportLaterRecoveredPanicReported 断言延后上报的定时回调 panic：上报一次（site audio-telemetry-report）、
// 不穿出（穿出即测试进程崩溃）；正常交出事件不上报。
//
// 变异自证（实测）：删掉 reportLater 回调里的上报调用，panic 一例红；上报之后改成重新抛出，测试进程崩溃。
func TestReportLaterRecoveredPanicReported(t *testing.T) {
	for _, c := range []struct {
		name  string
		panic bool
		want  *recoveredCall
	}{
		{"交出事件时 panic", true, &recoveredCall{"audio-telemetry-report", injectedPanic}},
		{"正常交出事件", false, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			calls := fakeReportRecovered(t)
			delivered := make(chan TelemetryEvent, 1)
			m := New(idleSink{}, nil, nil, 25, "")
			m.reportDelay = 0
			m.report = func(ev TelemetryEvent) {
				delivered <- ev
				if c.panic {
					panic(injectedPanic)
				}
			}
			m.reportLater(func() TelemetryEvent { return CaptureGaveUpEvent("kugou", 1, "") })

			select {
			case <-delivered:
			case <-time.After(2 * time.Second):
				t.Fatal("2s 内定时回调未交出事件")
			}
			deadline := time.Now().Add(2 * time.Second)
			for c.want != nil && len(calls()) == 0 && time.Now().Before(deadline) {
				time.Sleep(10 * time.Millisecond)
			}
			time.Sleep(50 * time.Millisecond) // 正常一例：留出回调收尾的时间，再确认没有上报
			checkCalls(t, calls(), c.want)
		})
	}
}
