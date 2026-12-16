package coolradio

// 本文件测重启后的续播（设计 3.7.3，第 48～52 条）：会话一级，读数源与 watchdog 的续播接口都是假的，时钟由用例推进。
// 续播的进程条件（确认、令牌、复核）由 watchdog 包的 resume_test.go 测。
//
// 变异自证（go test -overlay 换入改过的 resume.go，实测变红的用例）：
//   - 每次连上都续播（不了结）：TestResumeClicksOnceWhenReady、TestResumeReplies（第 48 条）；
//   - 续播求值之前不复核：TestResumeClicksOnceWhenReady、TestResumeNotClicked（第 49 条）；
//   - 不等 radio 非空就点：TestResumeNotClicked/页面就绪而未选台（第 49 条）；
//   - 30 s 不作废：TestResumeNotClicked/页面一直未就绪（第 49 条）；
//   - 返回非 clicked 后重试、未生效后重试：TestResumeReplies、TestResumeVerify（第 50、51 条）；
//   - 续播脚本不带 userGesture：本文件 4 个用例（第 52 条，假读数源报错）；
//   - 续播脚本去掉前置检查：cdp 包的 TestScriptsAreDesignScripts（脚本须与设计 3.7.3 逐字相同）。

import (
	"context"
	"errors"
	"testing"
	"time"

	"Metabox-Nexus-PlayerCap/player/coolradio/cdp"
	"Metabox-Nexus-PlayerCap/player/coolradio/watchdog"
)

// fakeResume 顶替 watchdog 的续播接口：pending 为真且未了结时续播；recheck 为复核的结果。
type fakeResume struct {
	pending  bool
	portUpAt time.Time
	recheck  bool
	ended    bool
	checks   int
	clock    time.Time
}

var resumeReady = watchdog.Ready{Host: watchdog.Ident{PID: 5008, Created: 7}, Browser: watchdog.Ident{PID: 5012, Created: 8}}

func installResume(t *testing.T, f *fakeResume) {
	t.Helper()
	pendingResume = func(r watchdog.Ready) (time.Time, bool) {
		if r != resumeReady {
			t.Errorf("续播按 %+v 判定，期望连接之前见到的 %+v", r, resumeReady)
		}
		return f.portUpAt, f.pending && !f.ended
	}
	recheckForResume = func(_ context.Context, r watchdog.Ready) bool {
		f.checks++
		if r != resumeReady {
			t.Errorf("复核 %+v，期望 %+v", r, resumeReady)
		}
		if !f.recheck {
			f.ended = true
		}
		return f.recheck
	}
	endResume = func() { f.ended = true }
	now = func() time.Time { return f.clock }
}

// resumeSession 起一个续播的会话：端口通于 t0，时钟从 t0 起。
func resumeSession(t *testing.T, f *fakeResume, reply string) (*session, *fakeSource) {
	t.Helper()
	p, _ := newTestPlayer(t)
	f.portUpAt = time.Date(2026, 12, 15, 21, 0, 0, 0, time.UTC)
	f.clock = f.portUpAt
	installResume(t, f)
	src := &fakeSource{t: t, resumeReply: reply}
	s := newSession(p, context.Background())
	s.src = src
	s.startResume(resumeReady)
	return s, src
}

// step 让会话读一拍 raw，之后时钟前进 d。
func step(t *testing.T, s *session, src *fakeSource, f *fakeResume, raw string, d time.Duration) {
	t.Helper()
	src.set(raw, nil)
	if err := s.tick(); err != nil {
		t.Fatalf("tick: %v", err)
	}
	f.clock = f.clock.Add(d)
}

const notReadyReading = `{"v":1,"origin":"https://cooltv.top","ready":"loading","err":"unreachable"}`

func idleWith(t *testing.T, state string) string {
	return readingWith(t, restarted(t), func(m map[string]any) { m["state"] = state })
}

// 第 48 条：首拍页面未就绪、第二拍就绪 → 第二拍复核一次、恰一次续播求值（表达式与 3.7.3 逐字相同、带 userGesture）；
// 返回 clicked、下一拍 loading → Success 恰一次；之后 50 拍、会话结束重连之后都不再求值续播脚本。
func TestResumeClicksOnceWhenReady(t *testing.T) {
	logs := captureLog(t)
	f := &fakeResume{pending: true, recheck: true}
	s, src := resumeSession(t, f, "clicked")
	step(t, s, src, f, notReadyReading, time.Second)
	if src.resumes != 0 || f.checks != 0 {
		t.Fatalf("页面未就绪时就点了（%d 次）或复核了（%d 次）", src.resumes, f.checks)
	}
	step(t, s, src, f, restarted(t), 200*time.Millisecond)
	if src.resumes != 1 || f.checks != 1 || !f.ended {
		t.Fatalf("页面就绪：点 %d 次、复核 %d 次、了结 %v", src.resumes, f.checks, f.ended)
	}
	step(t, s, src, f, idleWith(t, "loading"), 200*time.Millisecond)
	if n := logs.count("Resumed COOL Radio playback"); n != 1 {
		t.Fatalf("Success %d 条", n)
	}
	for range 50 {
		step(t, s, src, f, idleWith(t, "playing"), 200*time.Millisecond)
	}
	// 会话结束、重连：新的会话不再续播。
	s2 := newSession(s.p, context.Background())
	s2.src = src
	s2.startResume(resumeReady)
	for range 5 {
		step(t, s2, src, f, restarted(t), 200*time.Millisecond)
	}
	if src.resumes != 1 || logs.count("Resumed COOL Radio playback") != 1 || logs.count("[!]") != 0 {
		t.Errorf("续播 %d 次、Success %d 条、Warn %d 条", src.resumes, logs.count("Resumed COOL Radio playback"), logs.count("[!]"))
	}
}

// 第 49 条：反例，均不求值续播脚本。
func TestResumeNotClicked(t *testing.T) {
	t.Run("未记续播", func(t *testing.T) {
		f := &fakeResume{pending: false, recheck: true}
		s, src := resumeSession(t, f, "clicked")
		for range 5 {
			step(t, s, src, f, restarted(t), time.Second)
		}
		if src.resumes != 0 || f.checks != 0 {
			t.Errorf("点了 %d 次、复核 %d 次", src.resumes, f.checks)
		}
	})
	t.Run("复核不过", func(t *testing.T) {
		f := &fakeResume{pending: true, recheck: false}
		s, src := resumeSession(t, f, "clicked")
		for range 5 {
			step(t, s, src, f, restarted(t), time.Second)
		}
		if src.resumes != 0 || f.checks != 1 {
			t.Errorf("点了 %d 次、复核 %d 次", src.resumes, f.checks)
		}
	})
	for name, raw := range map[string]func(t *testing.T) string{
		"页面一直未就绪": func(*testing.T) string { return notReadyReading },
		"页面就绪而未选台": func(t *testing.T) string {
			return readingWith(t, restarted(t), func(m map[string]any) { m["radio"] = nil })
		},
		"改版": func(t *testing.T) string {
			return readingWith(t, restarted(t), func(m map[string]any) { m["state"] = "buffering" })
		},
	} {
		t.Run(name, func(t *testing.T) {
			logs := captureLog(t)
			f := &fakeResume{pending: true, recheck: true}
			s, src := resumeSession(t, f, "clicked")
			for range 31 {
				step(t, s, src, f, raw(t), time.Second)
			}
			if src.resumes != 0 || !f.ended || logs.count("COOL Radio page was not ready; playback was not resumed") != 1 {
				t.Fatalf("30 s 未就绪：点 %d 次、了结 %v、Warn %d 条", src.resumes, f.ended, logs.count("playback was not resumed"))
			}
			// 之后就绪也不点。
			for range 3 {
				step(t, s, src, f, restarted(t), time.Second)
			}
			if src.resumes != 0 || logs.count("playback was not resumed") != 1 {
				t.Errorf("作废之后就绪：点 %d 次、Warn %d 条", src.resumes, logs.count("playback was not resumed"))
			}
		})
	}
	t.Run("端口通起 29 s 时就绪照常点", func(t *testing.T) {
		f := &fakeResume{pending: true, recheck: true}
		s, src := resumeSession(t, f, "clicked")
		for range 29 {
			step(t, s, src, f, notReadyReading, time.Second)
		}
		step(t, s, src, f, restarted(t), time.Second)
		if src.resumes != 1 {
			t.Errorf("29 s 时就绪：点 %d 次", src.resumes)
		}
	})
}

// 第 50 条：返回 state 只记 Detail、作废；radio、media、button、error 与求值异常 Warn 恰一次、作废；都不重试。
func TestResumeReplies(t *testing.T) {
	for _, reply := range []string{"state", "radio", "media", "button", "error", "exception"} {
		t.Run(reply, func(t *testing.T) {
			logs := captureLog(t)
			f := &fakeResume{pending: true, recheck: true}
			s, src := resumeSession(t, f, reply)
			if reply == "exception" {
				src.resumeErr = cdp.ErrEvalFailed
			}
			for range 20 {
				step(t, s, src, f, restarted(t), time.Second)
			}
			warns := logs.count("[!]")
			if src.resumes != 1 || !f.ended || (reply == "state") != (warns == 0) || warns > 1 {
				t.Errorf("点 %d 次、了结 %v、Warn %d 条", src.resumes, f.ended, warns)
			}
			if logs.count("Resumed COOL Radio playback") != 0 {
				t.Error("没点成也报了 Success")
			}
		})
	}
	t.Run("连接在点击时断开", func(t *testing.T) {
		f := &fakeResume{pending: true, recheck: true}
		s, src := resumeSession(t, f, "")
		src.resumeErr = errors.New("websocket: close 1006")
		src.set(restarted(t), nil)
		if err := s.tick(); err == nil {
			t.Fatal("连接断开没有结束会话")
		}
		if !f.ended {
			t.Error("点击失败之后续播没有了结，重连会再点")
		}
	})
}

// 第 51 条：clicked 之后 2 s 内一直 idle → Warn「恢复播放未生效」恰一次；变为 error 同；都不再求值续播脚本。
func TestResumeVerify(t *testing.T) {
	for _, after := range []string{"idle", "error", "paused"} {
		t.Run(after, func(t *testing.T) {
			logs := captureLog(t)
			f := &fakeResume{pending: true, recheck: true}
			s, src := resumeSession(t, f, "clicked")
			step(t, s, src, f, restarted(t), 500*time.Millisecond)
			for range 10 {
				step(t, s, src, f, idleWith(t, after), 500*time.Millisecond)
			}
			if n := logs.count("Resuming COOL Radio playback did not take effect"); n != 1 || src.resumes != 1 {
				t.Errorf("未生效的 Warn %d 条、点 %d 次", n, src.resumes)
			}
		})
	}
	t.Run("2 s 内先 idle 后 loading 算成功", func(t *testing.T) {
		logs := captureLog(t)
		f := &fakeResume{pending: true, recheck: true}
		s, src := resumeSession(t, f, "clicked")
		step(t, s, src, f, restarted(t), 500*time.Millisecond)
		step(t, s, src, f, idleWith(t, "idle"), 1000*time.Millisecond)
		step(t, s, src, f, idleWith(t, "loading"), 500*time.Millisecond)
		if logs.count("Resumed COOL Radio playback") != 1 || logs.count("[!]") != 0 {
			t.Errorf("Success %d 条、Warn %d 条", logs.count("Resumed COOL Radio playback"), logs.count("[!]"))
		}
	})
}
