package coolradio

// 本文件是本包各用例共用的夹具：收事件、封面下载的桩。不含用例。

import (
	"context"
	stdlog "log"
	"strings"
	"sync"
	"testing"
	"time"

	"Metabox-Nexus-PlayerCap/i18n"
	"Metabox-Nexus-PlayerCap/player"
	"Metabox-Nexus-PlayerCap/player/coolradio/watchdog"
)

// newTestPlayer 返回一个事件通道足够大的播放器，并换上封面任务的桩；用例结束时还原。
//
// 第 30 条：经 drain 取走的与用例结束时通道里剩下的全部事件里，不得有 position_sample，all_lyrics、lyric_update、
// playback_pause / playback_resume 的 position、progress 全为 0。用例结束时逐个核对。
func newTestPlayer(t *testing.T) (*CoolRadioPlayer, *coverStub) {
	t.Helper()
	p := New(0)
	p.EventCh = make(chan player.Event, 4096)
	cs := &coverStub{}
	oldFetch, oldSpawn := fetchCover, spawn
	fetchCover = cs.fetch
	spawn = cs.spawn
	// 续播的 watchdog 接口默认换成「不续播」，不碰包级的真实状态；续播用例另行换上 fakeResume。
	oldPending, oldRecheck, oldEnd, oldNow := pendingResume, recheckForResume, endResume, now
	pendingResume = func(watchdog.Ready) (time.Time, bool) { return time.Time{}, false }
	recheckForResume = func(context.Context, watchdog.Ready) bool { t.Error("没有续播却复核了"); return false }
	endResume = func() {}
	t.Cleanup(func() { pendingResume, recheckForResume, endResume, now = oldPending, oldRecheck, oldEnd, oldNow })
	seenMu.Lock()
	seen[p] = new([]player.Event)
	seenMu.Unlock()
	t.Cleanup(func() {
		fetchCover, spawn = oldFetch, oldSpawn
		drain(p)
		seenMu.Lock()
		all := *seen[p]
		delete(seen, p)
		seenMu.Unlock()
		checkNoPosition(t, all)
	})
	return p, cs
}

var (
	seenMu sync.Mutex
	seen   = map[*CoolRadioPlayer]*[]player.Event{} // 各用例播放器发出过的事件
)

// checkNoPosition 核对第 30 条。
func checkNoPosition(t *testing.T, evts []player.Event) {
	t.Helper()
	for _, e := range evts {
		switch d := e.Data.(type) {
		case *player.AllLyricsData:
			if d.Duration != 0 || d.Position != 0 || d.Progress != 0 || d.Count != 0 || len(d.Lyrics) != 0 {
				t.Errorf("all_lyrics 带了时长、位置或歌词：%+v", *d)
			}
		case *player.LyricUpdate:
			if d.Index != -1 || d.Position != 0 || d.Progress != 0 || d.Text != "" {
				t.Errorf("lyric_update 不是空的 -1：%+v", *d)
			}
		case *player.PlaybackTimeInfo:
			if d.Position != 0 || d.Progress != 0 {
				t.Errorf("%s 带了位置：%+v", e.Type, *d)
			}
		}
		if e.Type == player.EventPositionSample {
			t.Errorf("发了 position_sample")
		}
	}
}

// captureLog 把标准 log 的输出收进返回的缓冲区（不带时间戳），日志语言为英文；用例结束时还原。
// 输出可能来自封面任务等别的 goroutine，读写都经锁。
func captureLog(t *testing.T) *logBuf {
	t.Helper()
	b := &logBuf{}
	oldOut, oldFlags := stdlog.Writer(), stdlog.Flags()
	stdlog.SetOutput(b)
	stdlog.SetFlags(0)
	i18n.SetLanguage(i18n.English)
	t.Cleanup(func() {
		stdlog.SetOutput(oldOut)
		stdlog.SetFlags(oldFlags)
		i18n.SetLanguage(i18n.Chinese)
	})
	return b
}

type logBuf struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *logBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

// count 返回含 sub 的行数。
func (l *logBuf) count(sub string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, line := range strings.Split(l.b.String(), "\n") {
		if strings.Contains(line, sub) {
			n++
		}
	}
	return n
}

func (l *logBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// drain 取走通道里已有的全部事件，并记下供第 30 条核对。
func drain(p *CoolRadioPlayer) []player.Event {
	var out []player.Event
	for {
		select {
		case e := <-p.EventCh:
			out = append(out, e)
		default:
			seenMu.Lock()
			if s := seen[p]; s != nil {
				*s = append(*s, out...)
			}
			seenMu.Unlock()
			return out
		}
	}
}

// types 返回事件类型的序列。
func types(evts []player.Event) []string {
	out := make([]string, len(evts))
	for i, e := range evts {
		out[i] = e.Type
	}
	return out
}

// coverStub 顶替封面任务：spawn 只把任务排进队列、不运行，用例按序号在本 goroutine 里运行它，并指定下载的结果。
// 任务的先后与在飞的时长因此由用例决定。
type coverStub struct {
	jobs  []func()
	reply string   // 正在运行的任务下载得到的 base64
	urls  []string // 各任务下载的地址，按运行的先后
}

func (c *coverStub) spawn(f func()) { c.jobs = append(c.jobs, f) }

func (c *coverStub) fetch(_ context.Context, _ string, coverURL string, _ time.Duration) string {
	c.urls = append(c.urls, coverURL)
	return c.reply
}

// run 运行第 i 个封面任务，下载得到 b64（空串即下载失败），返回它下载的地址。
func (c *coverStub) run(t *testing.T, i int, b64 string) string {
	t.Helper()
	if i >= len(c.jobs) {
		t.Fatalf("只有 %d 个封面任务，要运行第 %d 个", len(c.jobs), i)
	}
	n := len(c.urls)
	c.reply = b64
	c.jobs[i]()
	if len(c.urls) != n+1 {
		t.Fatalf("第 %d 个封面任务下载了 %d 次", i, len(c.urls)-n)
	}
	return c.urls[n]
}
