package telemetry

// 本文件只测一件事：**并发的上报之间 scope 不串**。
//
// 全局 hub 的 scope 栈是各 goroutine 共享的。ReportOnce 若往栈上压临时 scope（级别、unexpected 标签、fingerprint），
// 它发送途中别的 goroutine 读栈顶——ReportRecovered 克隆 scope、另一个 ReportOnce 再压一层——就会读到它：
// 音频 panic 被改成 warning、钉上无关的 fingerprint 而错误分组；按 site 去重又让同一处之后的 panic 不再上报。

import (
	"sync"
	"testing"
	"time"

	"github.com/getsentry/sentry-go"
)

// reportOnceInFlight 换装一个拦截 client，在另一个 goroutine 里调 ReportOnce(key, ...)，等它停在 BeforeSend 里
// （即发送途中）再返回。只拦 ReportOnce 自己的事件（unexpected 标签为 key、没有 Exception）；其余事件直接转出，
// 不会因继承了这个标签而一并卡住。finish 放行并等 ReportOnce 返回，可重复调用；t 结束时也会调。
//
// 调用前须先 captureRecovered：由它设 DSN、清去重表，并在 t 结束时还原 client。
func reportOnceInFlight(t *testing.T, key string, tags map[string]string, extra map[string]any) (events <-chan *sentry.Event, finish func()) {
	t.Helper()

	ch := make(chan *sentry.Event, 16)
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	client, err := sentry.NewClient(sentry.ClientOptions{
		Dsn: probeDSN,
		BeforeSend: func(ev *sentry.Event, _ *sentry.EventHint) *sentry.Event {
			if ev.Tags["unexpected"] == key && len(ev.Exception) == 0 {
				select {
				case entered <- struct{}{}:
				default:
				}
				<-release
			}
			ch <- ev
			return nil
		},
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	sentry.CurrentHub().BindClient(client) // captureRecovered 的 Cleanup 负责还原

	done := make(chan struct{})
	go func() {
		defer close(done)
		ReportOnce(key, "in flight: "+key, tags, extra)
	}()
	var once sync.Once
	finish = func() {
		once.Do(func() { close(release) })
		<-done
	}
	t.Cleanup(finish)

	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("2s 内 ReportOnce 没有走到 BeforeSend：本例空转")
	}
	return ch, finish
}

// TestReportRecoveredNotTaintedByReportOnceInFlight 钉死 ReportOnce 发送途中、另一个 goroutine 上报的音频 panic
// 不沾它的字段：级别仍是 error、fingerprint 为空（按栈分组）、没有 unexpected 标签，且全局 scope 上的诊断标签
// （SetPlayerVersion 设的播放器版本）照常带上。
//
// 变异自证（实测）：ReportOnce 改回在全局 hub 上 sentry.WithScope 即红（级别、fingerprint、unexpected 标签三处）。
func TestReportRecoveredNotTaintedByReportOnceInFlight(t *testing.T) {
	captureRecovered(t, nil)
	// 先于 reportOnceInFlight 登记：Cleanup 后进先出，放行在途的 ReportOnce 之后才清全局 tag。
	t.Cleanup(func() {
		sentry.ConfigureScope(func(scope *sentry.Scope) { scope.RemoveTag("qqmusic.version") })
	})
	SetPlayerVersion("qqmusic", "22.41")

	const key = "test.inflight"
	events, _ := reportOnceInFlight(t, key, map[string]string{"inflight.tag": "x"}, map[string]any{"k": "v"})

	panicAndReport("test.interleave", func() { panic("x") })
	ev := recvEvent(t, events)

	if ev.Tags[recoveredTag] != "test.interleave" {
		t.Fatalf("收到的不是 ReportRecovered 的事件：tags=%v", ev.Tags)
	}
	if ev.Level != sentry.LevelError {
		t.Errorf("Level = %v，want error —— 沾上了在途 ReportOnce 的 warning", ev.Level)
	}
	if len(ev.Fingerprint) != 0 {
		t.Errorf("Fingerprint = %v，want 空 —— 钉上了无关的 fingerprint，音频 panic 会并进别的 issue", ev.Fingerprint)
	}
	for _, name := range []string{"unexpected", "inflight.tag"} {
		if v, ok := ev.Tags[name]; ok {
			t.Errorf("带上了在途 ReportOnce 的 tag %s=%q", name, v)
		}
	}
	if _, ok := ev.Contexts[key]; ok {
		t.Errorf("带上了在途 ReportOnce 的 context %q", key)
	}
	if got := ev.Tags["qqmusic.version"]; got != "22.41" {
		t.Errorf("tag qqmusic.version = %q，want \"22.41\" —— 全局 scope 上的诊断标签丢了", got)
	}
}

// TestReportOnceConcurrentFieldsDoNotCross 钉死两个 ReportOnce 交错时各自的级别、unexpected 标签、fingerprint、
// tag 与 context 互不串：前一个停在发送途中，后一个在另一个 goroutine 里完整报完，再放行前一个。
//
// 变异自证（实测）：ReportOnce 改回在全局 hub 上 sentry.WithScope 即红（后一个事件带上前一个的 tag 与 context）。
func TestReportOnceConcurrentFieldsDoNotCross(t *testing.T) {
	captureRecovered(t, nil)

	events, finish := reportOnceInFlight(t, "test.a", map[string]string{"a.tag": "a"}, map[string]any{"a": 1})
	ReportOnce("test.b", "b", map[string]string{"b.tag": "b"}, map[string]any{"b": 2})
	b := recvEvent(t, events)
	finish()
	a := recvEvent(t, events)

	check := func(ev *sentry.Event, own, ownTag, other, otherTag string) {
		t.Helper()
		if ev.Level != sentry.LevelWarning {
			t.Errorf("%s: Level = %v，want warning", own, ev.Level)
		}
		if got := ev.Tags["unexpected"]; got != own {
			t.Errorf("%s: tag unexpected = %q，want %q", own, got, own)
		}
		if len(ev.Fingerprint) != 1 || ev.Fingerprint[0] != own {
			t.Errorf("%s: Fingerprint = %v，want [%q]", own, ev.Fingerprint, own)
		}
		if _, ok := ev.Tags[ownTag]; !ok {
			t.Errorf("%s: 自己的 tag %s 丢了", own, ownTag)
		}
		if _, ok := ev.Contexts[own]; !ok {
			t.Errorf("%s: 自己的 context 丢了", own)
		}
		if v, ok := ev.Tags[otherTag]; ok {
			t.Errorf("%s: 带上了 %s 的 tag %s=%q", own, other, otherTag, v)
		}
		if _, ok := ev.Contexts[other]; ok {
			t.Errorf("%s: 带上了 %s 的 context", own, other)
		}
	}
	check(a, "test.a", "a.tag", "test.b", "b.tag")
	check(b, "test.b", "b.tag", "test.a", "a.tag")
}
