package coolradio

// 本文件经真实的 server.Server 消费本播放器发出的事件，核对进入「没有显示项」时专属出口的画面被清除
// （设计 2.2，第 23 条）：服务端只在 waiting_song 之后收到的 clear_song_data 上向专属出口推清除，断开与页面未就绪时
// 收到的只清缓存、保留画面（server/server.go 的 isTrueStop）。订阅 /coolradio/song_info-SSE，不配无活跃自动隐藏
// （同 coolradio-idle-hide: 0）。服务只监听回环上的临时端口；读数源、进程与调试端口都是假的。
//
// 变异自证（go test -overlay 换入改过的 session.go，实测变红）：进入没有显示项时只在本会话宣告过才清除（cur 为 nil
// 即不发，即修正之前的写法），本文件两例都红；其余变异见 session_test.go 的文件头。

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"Metabox-Nexus-PlayerCap/player/coolradio/watchdog"
	"Metabox-Nexus-PlayerCap/server"
)

// songSSE 起真实的服务，订阅 /coolradio/song_info-SSE，把 p 发出的事件按路由的次序交给服务（先更新缓存、再通知
// 订阅者，同 server 包 stopclear_test.go 的回放；专属出口不经路由判定），返回订阅收到的每条事件。转发在用例结束时停下：
// 路由的 Run 不会返回，它的巡检会在之后的用例里打日志。
func songSSE(t *testing.T, p *CoolRadioPlayer) <-chan server.WSEvent {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	srv := server.NewServer([]string{PlayerName})
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		for {
			select {
			case e := <-p.EventCh:
				srv.UpdatePlayerState(e)
				srv.NotifySubscribers(e, false)
			case <-stop:
				return
			}
		}
	}()
	t.Cleanup(func() { close(stop); <-stopped })
	ready := make(chan struct{})
	go func() { _ = srv.Start(addr, ready) }()
	select {
	case <-ready:
	case <-time.After(3 * time.Second):
		t.Fatal("服务 3 s 内没有起来")
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+"/"+PlayerName+"/song_info-SSE", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := (&http.Client{Transport: &http.Transport{Proxy: nil}}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	ch := make(chan server.WSEvent, 64)
	go func() {
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			var e server.WSEvent
			if d, ok := strings.CutPrefix(sc.Text(), "data: "); ok && json.Unmarshal([]byte(d), &e) == nil {
				ch <- e
			}
		}
	}()
	return ch
}

// isClear 报告 e 是 song_info-SSE 上的清除（空的 song_info_update）。
func isClear(e server.WSEvent) bool {
	m, ok := e.Data.(map[string]any)
	return e.Type == "song_info_update" && ok && len(m) == 0
}

// nextSong 等订阅收到下一条 song_info_update，至多 5 s。
func nextSong(t *testing.T, ch <-chan server.WSEvent, what string) server.WSEvent {
	t.Helper()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case e := <-ch:
			if e.Type == "song_info_update" {
				return e
			}
		case <-timeout:
			t.Fatalf("5 s 内订阅没有收到%s", what)
		}
	}
}

// 断线重连之后首拍即没有显示项（radio 为空的有效读数）：断开时服务端只清缓存，专属出口仍显示上一首；新会话的
// waiting_song 之后的清除使订阅者收到清除。
func TestReconnectNoItemClearsDedicatedOutlet(t *testing.T) {
	p, _ := newTestPlayer(t)
	sse := songSSE(t, p)
	first := &fakeSource{t: t, next: playing(t)}
	second := &fakeSource{t: t, next: noStation(t)}
	sources := make(chan pageSource, 2)
	sources <- first
	sources <- second
	oldEnsure, oldConnect, oldRunning, oldWait := ensureDebugMode, connectPage, hostRunning, retryWait
	ensureDebugMode = func(context.Context) (watchdog.Ready, error) { return watchdog.Ready{}, nil }
	connectPage = func(ctx context.Context) (pageSource, error) {
		select {
		case src := <-sources:
			return src, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	hostRunning = func() bool { return true }
	retryWait = time.Millisecond
	t.Cleanup(func() {
		ensureDebugMode, connectPage, hostRunning, retryWait = oldEnsure, oldConnect, oldRunning, oldWait
	})
	done := make(chan struct{})
	go func() { p.Start(); close(done) }()
	t.Cleanup(func() { p.Stop(); <-done })

	if e := nextSong(t, sse, "宣告"); isClear(e) {
		t.Fatalf("宣告之前收到清除：%+v", e)
	}
	first.set(playing(t), errors.New("websocket: close 1006"))
	if e := nextSong(t, sse, "重连之后的清除"); !isClear(e) {
		t.Fatalf("重连之后收到的不是清除：%+v", e)
	}
	if !first.isClosed() {
		t.Error("第一次连接没有关闭")
	}
}

// 同一会话：已宣告 → 页面未就绪（standby 之后的清除只清缓存）→ 没有显示项：订阅者收到清除。
func TestNotReadyThenNoItemClearsDedicatedOutlet(t *testing.T) {
	p, _, s, src := newReadingSession(t)
	sse := songSSE(t, p)
	step := func(raw string) {
		t.Helper()
		src.set(raw, nil)
		if err := s.tick(); err != nil {
			t.Fatal(err)
		}
	}
	step(playing(t))
	if e := nextSong(t, sse, "宣告"); isClear(e) {
		t.Fatalf("宣告之前收到清除：%+v", e)
	}
	step(pageLoading)
	step(noStation(t))
	if e := nextSong(t, sse, "没有显示项之后的清除"); !isClear(e) {
		t.Fatalf("收到的不是清除：%+v", e)
	}
}
