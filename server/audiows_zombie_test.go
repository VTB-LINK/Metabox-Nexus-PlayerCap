package server

// 本文件只测一个失败模式：音频 WS 写 goroutine 的 panic 被 audioRecover 恢复后，订阅者仍在册。
// 读循环永久阻塞（overlay 从不发消息），订阅留在 hub，持续维持捕获，直到客户端断开。正反两向都钉住：
// panic 后必须注销，写成功不得注销（防「每帧写完就关连接」的假修复）。
// 顺带钉住 audioRecover 的上报（issue #121）：panic 时恰报一次，写成功不报。

import (
	"net"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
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

// panicConn 在 armed 置位后的任何 Write 上 panic。握手响应在置位前写出，不受影响。
type panicConn struct {
	net.Conn
	armed *atomic.Bool
}

func (c panicConn) Write(p []byte) (int, error) {
	if c.armed.Load() {
		panic("测试注入的写 panic")
	}
	return c.Conn.Write(p)
}

// panicListener 把每个接入连接包成 panicConn。Upgrade 经 Hijack 取回的正是它。
type panicListener struct {
	net.Listener
	armed *atomic.Bool
}

func (l panicListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return panicConn{c, l.armed}, nil
}

// TestAudioWSWriterPanicUnregistersSubscriber 钉死：写 goroutine panic 被恢复后必须关连接，
// 使读循环返回、走既有清理路径注销订阅；且恰上报一次（site 为 audioRecover 的 label，值为原 panic 值）。
// 变异自证：删掉写 goroutine 的 defer conn.Close() 即挂；删掉 audioRecover 里的上报调用即红（实测）；
// 上报之后改成重新抛出，测试进程崩溃（实测）。
func TestAudioWSWriterPanicUnregistersSubscriber(t *testing.T) {
	calls := fakeReportRecovered(t)
	s := NewServer([]string{"kugou"})
	var armed atomic.Bool
	srv := httptest.NewUnstartedServer(s.handleAudioWS("kugou"))
	srv.Listener = panicListener{srv.Listener, &armed}
	srv.Start()
	t.Cleanup(srv.Close)

	c, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatalf("WS 拨号失败: %v", err)
	}
	t.Cleanup(func() { c.Close() })
	waitFor(t, 3*time.Second, s.audioHub.AnySubscribers, "订阅者未登记")

	armed.Store(true)
	s.audioHub.BroadcastAudioFrame("kugou", []byte("frame"))

	waitFor(t, 5*time.Second, func() bool { return !s.audioHub.AnySubscribers() },
		"写 goroutine panic 被恢复后订阅者仍在册——连接未关、读循环永久阻塞、订阅持续维持捕获")

	// 上报在 defer conn.Close() 之前，订阅注销时已经发生。
	want := recoveredCall{"audio-ws-writer", "测试注入的写 panic"}
	if got := calls(); len(got) != 1 || got[0] != want {
		t.Fatalf("上报记录 = %v，期望恰为一次 %v", got, want)
	}
}

// TestAudioWSHealthyFrameKeepsSubscriber 钉死反方向：写入成功不得关连接、不得注销订阅，也不得上报。
// 变异自证：把 audioRecover 的上报挪到 recover 判断之外即红（实测）。
func TestAudioWSHealthyFrameKeepsSubscriber(t *testing.T) {
	calls := fakeReportRecovered(t)
	s := NewServer([]string{"kugou"})
	srv := httptest.NewServer(s.handleAudioWS("kugou"))
	t.Cleanup(srv.Close)

	c, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatalf("WS 拨号失败: %v", err)
	}
	t.Cleanup(func() { c.Close() })
	waitFor(t, 3*time.Second, s.audioHub.AnySubscribers, "订阅者未登记")

	s.audioHub.BroadcastAudioFrame("kugou", []byte("frame"))

	// 读到它——证明帧确实送达，而不是靠「没断开」蒙混过关
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	typ, got, err := c.ReadMessage()
	if err != nil {
		t.Fatalf("读取帧失败（连接被错误地关闭了？）: %v", err)
	}
	if typ != websocket.BinaryMessage || string(got) != "frame" {
		t.Fatalf("收到 type=%d payload=%q, 期望二进制 %q", typ, got, "frame")
	}

	// 送达后订阅者必须仍在册
	time.Sleep(200 * time.Millisecond)
	if !s.audioHub.AnySubscribers() {
		t.Fatal("正常写入后订阅者被注销了——修复过度，正常客户端会被踢下线")
	}

	// 客户端断开、写 goroutine 正常退出后再看：没有 panic 就不该上报。
	c.Close()
	waitFor(t, 5*time.Second, func() bool { return !s.audioHub.AnySubscribers() }, "客户端断开后订阅者未注销")
	time.Sleep(200 * time.Millisecond) // 注销先于关通道，写 goroutine 的 defer 随后才跑
	if got := calls(); len(got) != 0 {
		t.Fatalf("没有 panic 却上报了: %v", got)
	}
}
