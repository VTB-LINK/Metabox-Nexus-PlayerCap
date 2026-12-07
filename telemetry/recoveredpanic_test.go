package telemetry

// 本文件只测 ReportRecovered：音频子系统本地 recover 之后的上报（issue #121）。
//
// 它与 Guard 的差别只有一处：**上报之后不再抛出**。panic 照旧止于调用方的 recover，音频故障不拖垮主进程
// （AGENTS.md §1.2）。下面各例分别守：不重新抛出、遥测关闭不报、同一 site 只报一次、事件形状与隐私提示、
// 栈的最内层是 panic 现场、上报自身阻塞或出错都不回到调用方。

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/getsentry/sentry-go"
)

// captureRecovered 装一个拦截 client，返回接收已捕获事件的通道。ReportRecovered 在另一个 goroutine 里发送，
// 故经通道取。transport 为 nil 时事件在 BeforeSend 里转出后扣下（返回 nil），零出网零配额；非 nil 时放行给它。
func captureRecovered(t *testing.T, transport sentry.Transport) <-chan *sentry.Event {
	t.Helper()

	origDSN := dsn
	dsn = probeDSN
	t.Cleanup(func() { dsn = origDSN })

	// 与 ReportOnce 共用去重表：每例从干净的表开始。
	reportedMu.Lock()
	reported = map[string]bool{}
	reportedMu.Unlock()

	ch := make(chan *sentry.Event, 256)
	client, err := sentry.NewClient(sentry.ClientOptions{
		Dsn:              probeDSN,
		AttachStacktrace: true,
		Transport:        transport,
		BeforeSend: func(ev *sentry.Event, _ *sentry.EventHint) *sentry.Event {
			trimGuardFrame(ev)
			select {
			case ch <- ev:
			default:
			}
			if transport != nil {
				return ev
			}
			return nil
		},
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	hub := sentry.CurrentHub()
	prev := hub.Client()
	hub.BindClient(client)
	t.Cleanup(func() { hub.BindClient(prev) })
	return ch
}

// recvEvent 取一个事件，2 秒内没有即判失败。
func recvEvent(t *testing.T, ch <-chan *sentry.Event) *sentry.Event {
	t.Helper()
	select {
	case ev := <-ch:
		return ev
	case <-time.After(2 * time.Second):
		t.Fatal("2s 内没有收到上报事件")
		return nil
	}
}

// expectNoEvent 断言 wait 之内没有（更多）事件。
func expectNoEvent(t *testing.T, ch <-chan *sentry.Event, wait time.Duration, why string) {
	t.Helper()
	select {
	case ev := <-ch:
		t.Fatalf("%s，却收到了事件：tags=%v", why, ev.Tags)
	case <-time.After(wait):
	}
}

// panicAndReport 按音频代码的写法——defer 的闭包里 recover，再交给 ReportRecovered——跑 fn。
// 返回 nil 表示 panic 止于这里；非 nil 是穿出来的 panic 值。
func panicAndReport(site string, fn func()) (escaped any) {
	defer func() { escaped = recover() }()
	func() {
		defer func() {
			if r := recover(); r != nil {
				ReportRecovered(site, r)
			}
		}()
		fn()
	}()
	return nil
}

// TestReportRecoveredDoesNotRepanic 钉死上报之后 panic 不再抛出、且确实报了。这是它与 Guard 唯一的差别。
//
// 变异自证（实测）：在 ReportRecovered 起手那个 defer 的末尾抛回 r 即红。（直接在函数体末尾加 panic(r) 会被同一个
// defer 接住，不是有效变异。）
func TestReportRecoveredDoesNotRepanic(t *testing.T) {
	events := captureRecovered(t, nil)

	if escaped := panicAndReport("test.site", func() { panic(errors.New("boom")) }); escaped != nil {
		t.Fatalf("ReportRecovered 把 panic 抛了回去（%v）—— 音频 goroutine 的 panic 会因此杀掉主进程", escaped)
	}
	if ev := recvEvent(t, events); ev.Tags[recoveredTag] != "test.site" {
		t.Errorf("tag %s = %q，want \"test.site\"", recoveredTag, ev.Tags[recoveredTag])
	}
}

// TestReportRecoveredDisabledWhenNoDSN 未注入 DSN（遥测关闭）时什么都不报。
//
// 变异自证（实测）：删掉 ReportRecovered 开头的 `if !Enabled()` 即红。
func TestReportRecoveredDisabledWhenNoDSN(t *testing.T) {
	events := captureRecovered(t, nil)
	dsn = "" // captureRecovered 设过了，这里覆盖成禁用；其 Cleanup 负责还原

	if escaped := panicAndReport("test.site", func() { panic("x") }); escaped != nil {
		t.Fatalf("遥测关闭时 panic 穿了出来: %v", escaped)
	}
	expectNoEvent(t, events, 300*time.Millisecond, "遥测关闭时不该上报")
}

// TestReportRecoveredOncePerSite 钉死同一 site 每进程只报一次、不同 site 各报一次。
//
// 音频写 goroutine 每个连接一个，OBS 断线重连时同一处 panic 会反复发生；不去重就是刷屏（report.go 包注释）。
//
// 变异自证（实测）：删掉去重即红（先到的两个事件都是 site.a）；去重 key 不含 site 即红（site.b 被吞）。
func TestReportRecoveredOncePerSite(t *testing.T) {
	events := captureRecovered(t, nil)

	for i := 0; i < 100; i++ {
		panicAndReport("site.a", func() { panic("a") })
	}
	panicAndReport("site.b", func() { panic("b") })

	got := map[string]bool{}
	for i := 0; i < 2; i++ {
		got[recvEvent(t, events).Tags[recoveredTag]] = true
	}
	if !got["site.a"] || !got["site.b"] {
		t.Fatalf("两个 site 应各报一次，实得 %v", got)
	}
	expectNoEvent(t, events, 300*time.Millisecond, "同一 site 只该报一次")
}

// TestReportRecoveredEventShape 钉死事件形状：级别为 error（进程没死，区别于 Guard 的 fatal）、带 site 标签、
// 非 error 的 panic 值也有 Exception 与栈。
//
// 变异自证（实测）：级别改成 fatal 即红；删掉 site 标签即红；非 error 值不包装（err 留空）即红。
func TestReportRecoveredEventShape(t *testing.T) {
	events := captureRecovered(t, nil)

	panicAndReport("test.shape", func() { panic("裸字符串 panic") })
	ev := recvEvent(t, events)

	if ev.Level != sentry.LevelError {
		t.Errorf("Level = %v，want error —— 进程没死，不该与 Guard 的 fatal 混在一起", ev.Level)
	}
	if got := ev.Tags[recoveredTag]; got != "test.shape" {
		t.Errorf("tag %s = %q，want \"test.shape\" —— 少了它就分不出是哪个音频 goroutine 的 panic", recoveredTag, got)
	}
	if len(ev.Exception) == 0 {
		t.Fatal("事件里没有 Exception —— 没有 type/value/栈，等于没报")
	}
	last := ev.Exception[len(ev.Exception)-1]
	if !strings.Contains(last.Value, "裸字符串 panic") {
		t.Errorf("Exception.Value = %q，want 含 panic 值", last.Value)
	}
	if last.Stacktrace == nil || len(last.Stacktrace.Frames) == 0 {
		t.Error("事件里没有栈")
	}
}

// TestReportRecoveredPayloadCoveredByNotice 钉死上报内容不超出隐私提示：相比同一 client 上的普通事件，
// ReportRecovered 多出的每个 tag 与 context 都要在中英文隐私提示的登记表里，且关键词还在文案中。
// 其余内容（异常类型、值与栈）即「崩溃：调用栈」那一行，与 Guard 相同。
//
// 变异自证（实测）：给 ReportRecovered 加一个 tag 或 context 而不登记即红。
func TestReportRecoveredPayloadCoveredByNotice(t *testing.T) {
	events := captureRecovered(t, nil)

	sentry.CaptureMessage("baseline")
	base := recvEvent(t, events)
	panicAndReport("test.notice", func() { panic("x") })
	ev := recvEvent(t, events)

	check := func(kind, name string) {
		if _, exempt := noticeExempt[name]; exempt {
			return
		}
		zh, ok := noticeCoverage[name]
		en, okEN := noticeCoverageEN[name]
		if !ok || !okEN {
			t.Errorf("ReportRecovered 会上报 %s %q，但中英文隐私提示的登记表里没有它", kind, name)
			return
		}
		if !strings.Contains(privacyNotice, zh) || !strings.Contains(privacyNoticeEN, en) {
			t.Errorf("%s %q 对应的文案关键词 %q / %q 不在隐私提示里", kind, name, zh, en)
		}
	}
	for name := range ev.Tags {
		if _, inBase := base.Tags[name]; !inBase {
			check("tag", name)
		}
	}
	for name := range ev.Contexts {
		if _, inBase := base.Contexts[name]; !inBase {
			check("context", name)
		}
	}
}

// recoveredPanicSite 是下面端到端测试里真正的 panic 现场，栈的最内层应当指向它。
func recoveredPanicSite() {
	panic(errors.New("real panic for recovered stack check"))
}

// namedRecover 模拟 server/audio.go 的 audioRecover：具名函数被 defer 直接调用，自己 recover 再上报。
func namedRecover(site string) {
	if r := recover(); r != nil {
		ReportRecovered(site, r)
	}
}

// TestReportRecoveredInnermostFrameIsPanicSite 端到端：真的 panic 一次，确认栈的最内层是 panic 现场。
//
// 栈在调用方的 recover 函数里取，sentry 只滤掉它自己与 runtime 的帧，最内两帧便是 ReportRecovered 与那个
// recover 函数；不裁，每个音频 panic 的最内层都一样，有塌进同一个 issue 的风险（trimGuardFrame 同理）。
// 闭包与具名函数两种 recover 写法都要成立。
//
// 变异自证（实测）：删掉裁帧即红；只裁一帧即红（最内层是 recover 函数）。
func TestReportRecoveredInnermostFrameIsPanicSite(t *testing.T) {
	for _, c := range []struct {
		name string
		run  func()
	}{
		{"闭包 recover", func() { panicAndReport("test.frames.closure", recoveredPanicSite) }},
		{"具名函数 recover", func() {
			func() {
				defer namedRecover("test.frames.named")
				recoveredPanicSite()
			}()
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			events := captureRecovered(t, nil)
			c.run()
			ev := recvEvent(t, events)
			st := ev.Exception[len(ev.Exception)-1].Stacktrace
			if st == nil || len(st.Frames) == 0 {
				t.Fatal("事件里没有栈")
			}
			inner := st.Frames[len(st.Frames)-1]
			if inner.Function != "recoveredPanicSite" {
				t.Errorf("最内层帧 = %q（Module=%q），want \"recoveredPanicSite\"（真正的 panic 现场）", inner.Function, inner.Module)
			}
			for _, f := range st.Frames {
				if f.Function == "ReportRecovered" || f.Function == "namedRecover" {
					t.Errorf("栈里仍有上报路径的帧 %q", f.Function)
				}
			}
		})
	}
}

// blockingTransport 的 SendEvent 进入即通知 entered，然后一直阻塞到 release 关闭。
type blockingTransport struct {
	entered chan struct{}
	release chan struct{}
}

func (b *blockingTransport) Flush(time.Duration) bool              { return true }
func (b *blockingTransport) FlushWithContext(context.Context) bool { return true }
func (b *blockingTransport) Configure(sentry.ClientOptions)        {}
func (b *blockingTransport) Close()                                {}
func (b *blockingTransport) SendEvent(*sentry.Event) {
	select {
	case b.entered <- struct{}{}:
	default:
	}
	<-b.release
}

// TestReportRecoveredNeverBlocksCaller 钉死发送阻塞时调用方照常返回。真实传输在 Flush 期间会等缓冲锁，
// 序列化也在发送路径上；调用方是音频 goroutine 的 recover，demux 要在它之后才 close(exited)。
//
// 变异自证（实测）：把异步发送改成在调用方 goroutine 里直接 CaptureEvent 即红。
func TestReportRecoveredNeverBlocksCaller(t *testing.T) {
	tr := &blockingTransport{entered: make(chan struct{}, 1), release: make(chan struct{})}
	captureRecovered(t, tr)
	t.Cleanup(func() { close(tr.release) })

	returned := make(chan any, 1)
	go func() { returned <- panicAndReport("test.block", func() { panic("x") }) }()
	select {
	case escaped := <-returned:
		if escaped != nil {
			t.Fatalf("panic 穿了出来: %v", escaped)
		}
	case <-time.After(time.Second):
		t.Fatal("发送阻塞时 ReportRecovered 没有返回 —— 音频 goroutine 会卡在 recover 里")
	}
	select {
	case <-tr.entered: // 证明发送确实走到了阻塞处，上面的「返回了」不是因为根本没发
	case <-time.After(2 * time.Second):
		t.Fatal("2s 内没有走到传输层：本例空转")
	}
}

// panickyError 的 Error() 会 panic：sentry 组装事件时调用它，模拟上报路径上的同步故障。
type panickyError struct{}

func (panickyError) Error() string { panic("Error() 里的 panic") }

// TestReportRecoveredSwallowsOwnFailures 钉死上报自身出错不回到调用方：调用方已在 recover 之后，此时再抛就是
// 一次没人接的新 panic。三种：组装事件时 panic（同步段）、BeforeSend 里 panic（发送段，另一个 goroutine）、
// Init 失败而 hub 上没有 client。
//
// 变异自证（实测）：删掉同步段的 recover，「组装事件时 panic」红；删掉发送 goroutine 的 recover，「BeforeSend 里
// panic」使测试进程崩溃。
func TestReportRecoveredSwallowsOwnFailures(t *testing.T) {
	t.Run("组装事件时 panic", func(t *testing.T) {
		captureRecovered(t, nil)
		if escaped := panicAndReport("test.fail.build", func() { panic(panickyError{}) }); escaped != nil {
			t.Fatalf("上报路径上的 panic 穿了出来: %v", escaped)
		}
	})

	t.Run("BeforeSend 里 panic", func(t *testing.T) {
		captureRecovered(t, nil)
		entered := make(chan struct{}, 1)
		client, err := sentry.NewClient(sentry.ClientOptions{
			Dsn: probeDSN,
			BeforeSend: func(*sentry.Event, *sentry.EventHint) *sentry.Event {
				entered <- struct{}{}
				panic("BeforeSend 里的 panic")
			},
		})
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}
		sentry.CurrentHub().BindClient(client) // captureRecovered 的 Cleanup 负责还原

		if escaped := panicAndReport("test.fail.send", func() { panic("x") }); escaped != nil {
			t.Fatalf("panic 穿了出来: %v", escaped)
		}
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("2s 内没有走到 BeforeSend：本例空转")
		}
		time.Sleep(100 * time.Millisecond) // 给发送 goroutine 时间 panic；没接住则进程在此崩溃
	})

	t.Run("hub 上没有 client", func(t *testing.T) {
		captureRecovered(t, nil)
		sentry.CurrentHub().BindClient(nil)
		if escaped := panicAndReport("test.fail.noclient", func() { panic("x") }); escaped != nil {
			t.Fatalf("panic 穿了出来: %v", escaped)
		}
	})
}
