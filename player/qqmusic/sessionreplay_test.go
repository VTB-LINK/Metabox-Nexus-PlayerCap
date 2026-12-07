package qqmusic

// 本文件是会话级用例的夹具：在 testing/synctest 的泡里驱动真 runSession，供 issue #96、#171、#172、#202 的回放用例
// （nextline_test.go、carriedover_test.go、pausetail_test.go、switchzero_test.go、playstate_test.go）与 #220 的会话级用例使用。
// 换歌认领、等进度、暂扣、补取、暂停与恢复的判定、行匹配与位置采样都是 runSession 本身，不复述。
//
// 会话的外部访问一律换成桩，不读进程内存、不联网：
//   - 内存读数：QQMusicMem 的离线钩子 checkValidFn、readMetaFn、findCookieFn、findSongMidFn。读数由用例登记的时间线给出
//     （run、tick、miss），歌手、时长与编号取自 songs（时长可由 durAt 按时刻覆盖）；播放状态字段由 stateAt 给出，版本的条目由
//     spec 给出。
//   - 取词与取封面：httpClient 换成假 Transport，按请求所查的编号找到登记的歌，回在线接口格式的响应。歌词以 QRC 行
//     （[起始毫秒,0]正文）写出，经 fetchLRC 的解析回到会话：行的时刻取整到毫秒，正文为空的行写作「L<行号>」。
//   - 封面图下载：realQQCoverOps 换成按地址登记的桩（downloads）。
//   - 歌词关联的读取者：reader 为空时不起（assocReaders 占位，同 startstatus_test.go）；不为空时经 defaultAssocDeps 换成
//     readerEnv 的桩依赖，读取者本身是真的；readerEnv.beforeStart 在泡内、启动会话之前调用（同 runAssocReader）。
//   - 日志：标准库 log 换成记录器；判不可信（交叉核对触发）与未满去抖的暂停值从日志读出（badAt、flashes）。
//
// 用法：newReplay 之后设定各字段、登记读数与动作，再取结果（events、shape、find、calls……）。取结果时在一个新的泡里从头
// 跑一遍会话；登记有增加之后再取即重跑（会话是确定的，前段的结果不变）。
//
// 时间：泡内的假时钟。会话开始之后一个轮询间隔是第一拍，记为 0 ms；拍长即轮询间隔（poll，零值取第一段 run 的 step）。
// 读数的毫秒四舍五入。桩的耗时 ms 大于 0 时在 ms 处之前 1 ns 交出，等于 0 时在发起之后 1 ns 交出：同一假时刻里两个
// goroutine 的先后不确定，错开 1 ns，结果就确定地早于（或晚于）同一时刻的那一拍。#220 起取词与取封面在后台进行，其间会话
// 照常出拍；内存扫描的桩（cookieMs、heap）阻塞时会话不出拍，由会话自己体现，不必分段 run。
//
// 局限（真会话表达不了，见 doc/design/qqmusic-async-fetch-220-design.md §7.1）：会话的局部变量（lyricSt、assocKey、
// coverGen、jobs 等）读不到，只能从事件、请求、下载、日志、RUM 与读取者的桩观察；同一假时刻里两个 goroutine 的先后不确定，
// 「结果恰在同一拍送达」这类情形不可确定地复现。

import (
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	stdlog "log"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"Metabox-Nexus-PlayerCap/i18n"
	"Metabox-Nexus-PlayerCap/player"
)

// replaySong 是一首歌：读数里的歌手、时长与编号，以及在线接口对它的回应。标题为「歌名 - 歌手」。
type replaySong struct {
	durMs   uint32
	singer  string
	lyrics  []lyricLine // 在线取词返回的行；nil 即接口成功而歌词为空（纯音乐）
	pending bool        // 编号未落位：读数里的 SongID 为 0、SongMid 为空，自 idsAt 起才有（idsAt 为 0 即一直没有）
	idsAt   int
	sid     uint32 // 歌曲编号；0 即按歌名派生（非 0）
	smid    string // usesSongMid 时读数里的 songmid；空即按歌名派生
	// tries 是这首歌第 k 次取词（及其后的取封面）的回应，超出的用最后一个；为空即一律按下面的默认值。
	tries []replayTry
	// 默认的回应（tries 为空时）。
	lrcName, lrcSinger string
	lrcErr             bool
	fetchMs, coverMs   int
	albumMid           string // 封面地址按它拼出（buildCoverURL "T002"）；空即响应不带封面
}

// replayTry 是一次取词与其后取封面的回应。
type replayTry struct {
	lrcErr             bool        // 取词接口报错
	lines              []lyricLine // nil 即歌词为空（纯音乐）
	lrcName, lrcSinger string
	fetchMs, coverMs   int
	coverErr           bool // 取封面接口报错
	albumMid           string
}

// replayCall 是会话发出的一次请求。
type replayCall struct {
	kind     string // "lrc" 或 "cover"
	song     string
	sid      uint32
	smid     string
	cookie   string
	at, end  int  // 发起与返回的时刻（毫秒）
	canceled bool // 返回之前请求的 ctx 已取消
}

// replayDownload 是一个封面地址的下载桩：耗时 ms，b64 为空串即失败，outcome 交给 RUM。
type replayDownload struct {
	ms      int
	b64     string
	outcome player.CoverOutcome
}

// replayDL 是一次封面图下载。
type replayDL struct {
	url     string
	at, end int
}

type replayEvent struct {
	typ  string  // 事件类型，如 all_lyrics、lyric_update、playback_pause、playback_resume、status_update、song_info_update
	song string  // 发出时已认领的歌（按最近一条 status_update(playing) 的标题）
	idx  int     // lyric_update 的行号；其余事件为 -1
	pos  float32 // 事件的 position（秒），没有的为 0
	ms   int     // 发出它的那一拍（会话毫秒，即该拍读数的时刻）
	at   int     // 发出它的假时钟时刻（会话毫秒）：本拍做过阻塞的请求时晚于 ms
	data any     // 事件载荷
}

func (e replayEvent) String() string {
	if e.typ == "lyric_update" {
		return fmt.Sprintf("%s[%s] idx=%d @%.3f (%dms, at %dms)", e.typ, e.song, e.idx, e.pos, e.ms, e.at)
	}
	return fmt.Sprintf("%s[%s] @%.3f (%dms, at %dms)", e.typ, e.song, e.pos, e.ms, e.at)
}

// replayLog 是会话打的一行日志（含模块与图标的前缀，不含时间戳）。
type replayLog struct {
	ms, at int
	line   string
}

// replaySeg 是读数时间线的一段：[from, to] 内的拍按 at 读数；miss 为真即这一拍读失败。
type replaySeg struct {
	from, to int
	at       func(ms int) (string, uint32)
	miss     bool
}

type replayAction struct {
	ms int
	fn func()
}

type replay struct {
	t         *testing.T
	bt        *testing.T // 执行中的泡的 T：泡内的桩报错用它
	offsetSec float32
	songs     map[string]replaySong

	// 设定：第一次取结果之前。
	version      string        // QQ 版本号，默认 22.82（只用于日志与上报）
	spec         playStateSpec // 播放状态字段的条目（mem.Offsets().PlayState）；零值即未收录
	stateAt      func(ms int) (uint32, bool)
	durAt        func(ms int, name string) (uint32, bool)
	poll         time.Duration // 轮询间隔；零值取第一段 run 的 step
	usesSongMid  bool          // v20.05：按 songmid 取词、取封面
	heapMid      bool          // 编号缺位时补取经 FindSongMid 扫堆（SongMidFromHeap）
	heap         func(ms int, durMs uint32) (mid string, blockMs int)
	cookie       string
	cookieMs     int  // FindCookie 每次阻塞的时长
	keepFirstOff bool // song-info-keep-first 关
	reader       *readerEnv
	downloads    map[string]replayDownload

	segs    []replaySeg
	actions []replayAction
	n, ran  int // 登记次数与已执行到的登记次数

	// 执行中与执行结果。
	t0        time.Time
	p         *QQMusicPlayer
	mu        sync.Mutex
	tickMs    int
	tickStart bool // 只由会话 goroutine 读写
	curSong   string
	evs       []replayEvent
	reqs      []replayCall
	dls       []replayDL
	logs      []replayLog
	tries     map[string]int // 每首歌已收到的取词请求数
	rums      map[int]qqPendingTrack
	pauseCol  chan chan struct{}
}

// asyncFetchWired 为真即 runSession 已按 #220 改为异步取词、取封面（实施计划 T8 切换时置真）。按异步流程断言的用例以
// needAsyncFetch 开头，切换之前跳过。
const asyncFetchWired = true

func needAsyncFetch(t *testing.T) {
	t.Helper()
	if !asyncFetchWired {
		t.Skip("runSession 尚未切换到异步取词（#220 实施计划 T8）")
	}
}

func newReplay(t *testing.T, offsetSec float32, songs map[string]replaySong) *replay {
	return &replay{t: t, offsetSec: offsetSec, songs: songs}
}

// run 登记 [fromMs, toMs] 内的读数：歌名与进度由 at 给出。stepMs 是拍长，须与轮询间隔相同。
func (r *replay) run(fromMs, toMs, stepMs int, at func(ms int) (string, uint32)) {
	if r.poll == 0 {
		r.poll = msd(stepMs)
	}
	if msd(stepMs) != r.poll {
		r.t.Fatalf("run 的拍长 %dms 与轮询间隔 %v 不同：真会话的拍长即轮询间隔", stepMs, r.poll)
	}
	r.segs = append(r.segs, replaySeg{from: fromMs, to: toMs, at: at})
	r.n++
}

// tick 登记 ms 处的一个读数。前后没有登记的时段里会话的读数阻塞到下一个登记的时刻（这段时间不出拍）。
func (r *replay) tick(ms int, name string, progMs uint32) {
	r.segs = append(r.segs, replaySeg{from: ms, to: ms, at: func(int) (string, uint32) { return name, progMs }})
	r.n++
}

// miss 登记 ms 处读元数据失败的一拍。
func (r *replay) miss(ms int) {
	r.segs = append(r.segs, replaySeg{from: ms, to: ms, miss: true})
	r.n++
}

// at 登记 ms 处（该拍做完之后）在泡内执行的动作；动作可用 r.p，不得调用 t.Fatal。
func (r *replay) at(ms int, fn func()) {
	r.actions = append(r.actions, replayAction{ms: ms, fn: fn})
	r.n++
}

// fillEventCh 在 ms 处停下事件的收集并把事件通道填满；unfillEventCh 在 ms 处取走填充、恢复收集。其间入队的真实事件照常记下。
func (r *replay) fillEventCh(ms int) {
	r.at(ms, func() {
		ack := make(chan struct{})
		r.pauseCol <- ack
		<-ack
		for r.p.TryEmit("replay_filler", nil) {
		}
	})
}

func (r *replay) unfillEventCh(ms int) {
	r.at(ms, func() {
		for len(r.p.EventCh) > 0 {
			if e := <-r.p.EventCh; e.Type != "replay_filler" {
				r.record(e)
			}
		}
		r.pauseCol <- nil
	})
}

// rumAt 登记在 ms 处取一次会话 RUM 本首的待报状态，经 rum 读出。
func (r *replay) rumAt(ms int) {
	r.at(ms, func() {
		s, ok := r.p.rumGate.Current()
		if !ok || s == nil {
			return
		}
		s.mu.Lock()
		var cp qqPendingTrack
		if s.pending != nil {
			cp = *s.pending
		}
		s.mu.Unlock()
		r.mu.Lock()
		r.rums[ms] = cp
		r.mu.Unlock()
	})
}

func (r *replay) rum(ms int) (qqPendingTrack, bool) {
	r.exec()
	p, ok := r.rums[ms]
	return p, ok
}

// ---------------------------------------------------------------- 执行

func (r *replay) exec() {
	r.t.Helper()
	if r.ran == r.n && r.n > 0 {
		return
	}
	if len(r.segs) == 0 {
		r.t.Fatal("没有登记读数")
	}
	r.evs, r.reqs, r.dls, r.logs, r.curSong = nil, nil, nil, nil, ""
	r.tries, r.rums = map[string]int{}, map[int]qqPendingTrack{}
	synctest.Test(r.t, r.execIn)
	r.ran = r.n
}

func (r *replay) execIn(t *testing.T) {
	r.bt = t
	poll := r.poll
	p := New(0, int(poll/time.Millisecond))
	r.p = p
	r.pauseCol = make(chan chan struct{})

	origHTTP, origCover, origDeps := httpClient, realQQCoverOps, defaultAssocDeps
	httpClient = &http.Client{Timeout: origHTTP.Timeout, Transport: roundTripFunc(r.roundTrip)}
	realQQCoverOps = qqCoverOps{downloadWithOutcome: r.download}
	if r.reader != nil {
		env := r.reader
		defaultAssocDeps = func(_ uint32, _ string, rec *recordSource) assocDeps {
			rec.release()
			return env.deps()
		}
	} else {
		prev := assocReaders.Swap(1) // 不起读取者，同 startstatus_test.go
		defer assocReaders.Store(prev)
	}
	origOut, origFlags := stdlog.Writer(), stdlog.Flags()
	stdlog.SetOutput(replayLogWriter{r})
	stdlog.SetFlags(0)
	if r.keepFirstOff {
		player.SetSongInfoKeepFirst(false)
	}
	defer func() {
		httpClient, realQQCoverOps, defaultAssocDeps = origHTTP, origCover, origDeps
		stdlog.SetOutput(origOut)
		stdlog.SetFlags(origFlags)
		player.SetSongInfoKeepFirst(true)
	}()

	offs := dllOffsets{PlayState: r.spec, SongMidFromHeap: r.heapMid}
	if r.usesSongMid {
		offs.SongMidParamsOff = 1
	}
	ver := r.version
	if ver == "" {
		ver = "22.82"
	}
	mem := &QQMusicMem{pid: 4242, version: ver, offsets: offs,
		checkValidFn: func() bool { r.tickStart = true; return true }, // 每拍开头调一次：其后第一次读元数据是本拍的读数
		readMetaFn:   r.readMeta,
		findCookieFn: func() string {
			if r.cookieMs > 0 {
				time.Sleep(msd(r.cookieMs))
			}
			return r.cookie
		},
		findSongMidFn: func(durMs uint32) string {
			if r.heap == nil {
				return ""
			}
			mid, block := r.heap(r.nowMs(), durMs)
			time.Sleep(msd(block))
			return mid
		},
	}

	r.t0 = time.Now().Add(poll)
	if r.reader != nil {
		r.reader.setT0(r.t0)
		if r.reader.beforeStart != nil {
			r.reader.beforeStart() // 同 runAssocReader：在泡内、启动读取者之前（如 arm 一个 gate）
		}
	}
	quit := make(chan struct{})
	collected := make(chan struct{})
	go func() {
		defer close(collected)
		for {
			select {
			case e := <-p.EventCh:
				r.record(e)
			case ack := <-r.pauseCol:
				close(ack)
				<-r.pauseCol
			case <-quit:
				return
			}
		}
	}()
	done := make(chan struct{})
	go func() {
		defer close(done)
		p.runSession(mem, r.offsetSec)
	}()

	end := 0
	for _, s := range r.segs {
		end = max(end, s.to)
	}
	points := []int{end}
	for _, a := range r.actions {
		points = append(points, a.ms)
	}
	slices.Sort(points)
	for _, x := range slices.Compact(points) {
		// 推到 x 之后 0.4 ms：桩的 1 ns 错开会让拍晚于整毫秒几 ns，x 那一拍要先做完；0.4 ms 仍按 x 计（四舍五入）。
		time.Sleep(time.Until(r.t0.Add(msd(x) + 400*time.Microsecond)))
		synctest.Wait()
		for _, a := range r.actions {
			if a.ms == x {
				a.fn()
				synctest.Wait()
			}
		}
	}
	p.Stop()
	<-done
	synctest.Wait()
	close(quit)
	<-collected
}

// nowMs 是此刻的会话毫秒（四舍五入）。
func (r *replay) nowMs() int {
	return int((time.Since(r.t0) + 500*time.Microsecond).Milliseconds())
}

// readMeta 是 mem.ReadAllMetadata 的桩：此刻落在登记的读数里即按它读。拍首的读不在登记里即阻塞到下一个登记的时刻（这段时间
// 不出拍），之后没有登记即等到会话结束；拍内的重读（#220 切换之前取词之后的那一次）不在登记里即读失败。
// durAt 非 nil 且返回 ok 时以其返回值作这次读数的 DurationMs，对任何歌名生效（含空名与「QQ音乐」占位串）；返回 !ok 或为 nil
// 时取 songs 的 durMs（不在 songs 里的歌名为 0）。
func (r *replay) readMeta() (*SongMetadata, error) {
	ms := r.nowMs()
	start := r.tickStart
	r.tickStart = false
	seg, ok := r.segAt(ms)
	if !ok {
		if !start {
			return nil, errReplayMiss // 拍内的重读落在登记之外：按读失败，不采用
		}
		next, has := r.nextSeg(ms)
		if !has {
			<-r.p.StopCh
			return nil, errReplayMiss
		}
		time.Sleep(time.Until(r.t0.Add(msd(next.from))))
		ms, seg = next.from, next
	}
	if start {
		r.mu.Lock()
		r.tickMs = ms
		r.mu.Unlock()
	}
	if seg.miss {
		return nil, errReplayMiss
	}
	name, prog := seg.at(ms)
	m := &SongMetadata{Name: name, ProgressMs: prog}
	if r.stateAt != nil {
		m.PlayState, m.PlayStateOK = r.stateAt(ms)
	}
	if s, ok := r.songs[name]; ok && name != "" {
		m.Singer, m.DurationMs = s.singer, s.durMs
		if !s.pending || (s.idsAt > 0 && ms >= s.idsAt) {
			sid, smid := r.ids(name)
			m.SongID = sid
			if r.usesSongMid {
				m.SongMid = smid
			}
		}
	}
	if r.durAt != nil {
		if d, ok := r.durAt(ms, name); ok {
			m.DurationMs = d
		}
	}
	return m, nil
}

var errReplayMiss = errors.New("replay: metadata read failed")

func (r *replay) segAt(ms int) (replaySeg, bool) {
	for i := len(r.segs) - 1; i >= 0; i-- {
		if s := r.segs[i]; s.from <= ms && ms <= s.to {
			return s, true
		}
	}
	return replaySeg{}, false
}

func (r *replay) nextSeg(ms int) (replaySeg, bool) {
	var best replaySeg
	found := false
	for _, s := range r.segs {
		if s.from > ms && (!found || s.from < best.from) {
			best, found = s, true
		}
	}
	return best, found
}

// ids 是歌 name 的编号：登记的或按歌名派生的。
func (r *replay) ids(name string) (uint32, string) {
	s := r.songs[name]
	sid, smid := s.sid, s.smid
	if sid == 0 {
		h := fnv.New32a()
		h.Write([]byte(name))
		sid = h.Sum32()&0x7fffffff | 1
	}
	if smid == "" {
		smid = fmt.Sprintf("000%011X", sid)
	}
	return sid, smid
}

// stubDelay 是桩的耗时 ms 在假时钟上的实际时长，见文件头「时间」。
func stubDelay(ms int) time.Duration {
	if ms > 0 {
		return msd(ms) - time.Nanosecond
	}
	return time.Nanosecond
}

func (r *replay) record(e player.Event) {
	r.mu.Lock()
	defer r.mu.Unlock()
	ev := replayEvent{typ: e.Type, idx: -1, ms: r.tickMs, at: r.nowMs(), data: e.Data}
	switch d := e.Data.(type) {
	case *player.StatusInfo:
		if d.Status == "playing" {
			r.curSong = r.songOfTitle(d.Detail)
		}
	case *player.AllLyricsData:
		ev.pos = d.Position
	case *player.LyricUpdate:
		ev.idx, ev.pos = d.Index, d.Position
	case *player.PlaybackTimeInfo:
		ev.pos = d.Position
	}
	ev.song = r.curSong
	r.evs = append(r.evs, ev)
}

func (r *replay) songOfTitle(title string) string {
	for name, s := range r.songs {
		if name+" - "+s.singer == title {
			return name
		}
	}
	if i := strings.LastIndex(title, " - "); i >= 0 {
		return title[:i]
	}
	return title
}

type replayLogWriter struct{ r *replay }

func (w replayLogWriter) Write(b []byte) (int, error) {
	w.r.mu.Lock()
	w.r.logs = append(w.r.logs, replayLog{ms: w.r.tickMs, at: w.r.nowMs(), line: strings.TrimRight(string(b), "\n")})
	w.r.mu.Unlock()
	return len(b), nil
}

// ---------------------------------------------------------------- 在线接口与下载的桩

func (r *replay) song(sid uint32, smid string) (string, bool) {
	for name := range r.songs {
		if s, m := r.ids(name); (smid != "" && m == smid) || (smid == "" && s == sid) {
			return name, true
		}
	}
	return "", false
}

func (r *replay) try(name string, k int) replayTry {
	s := r.songs[name]
	if len(s.tries) == 0 {
		return replayTry{lrcErr: s.lrcErr, lines: s.lyrics, lrcName: s.lrcName, lrcSinger: s.lrcSinger,
			fetchMs: s.fetchMs, coverMs: s.coverMs, albumMid: s.albumMid}
	}
	return s.tries[min(k, len(s.tries)-1)]
}

func (r *replay) roundTrip(req *http.Request) (*http.Response, error) {
	call := replayCall{cookie: req.Header.Get("Cookie"), at: r.nowMs()}
	q := req.URL.Query()
	switch {
	case strings.Contains(req.URL.Path, "musicu.fcg"):
		var body struct {
			Req0 struct {
				Module string `json:"module"`
				Param  struct {
					SongID  uint32 `json:"songId"`
					SongID2 uint32 `json:"song_id"`
				} `json:"param"`
			} `json:"req_0"`
		}
		b, _ := io.ReadAll(req.Body)
		if err := json.Unmarshal(b, &body); err != nil {
			r.bt.Errorf("假 Transport 解不开请求：%v", err)
		}
		if strings.Contains(body.Req0.Module, "PlayLyricInfo") {
			call.kind, call.sid = "lrc", body.Req0.Param.SongID
		} else {
			call.kind, call.sid = "cover", body.Req0.Param.SongID2
		}
	case strings.Contains(req.URL.Path, "fcg_query_lyric_new"):
		call.kind, call.smid = "lrc", q.Get("songmid")
	case strings.Contains(req.URL.Path, "fcg_play_single_song"):
		call.kind, call.smid = "cover", q.Get("songmid")
	default:
		r.bt.Errorf("假 Transport 收到意外的请求：%s", req.URL)
		return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader("")), Header: http.Header{}, Request: req}, nil
	}
	name, known := r.song(call.sid, call.smid)
	call.song = name
	r.mu.Lock()
	k := r.tries[name]
	if call.kind == "lrc" {
		r.tries[name]++
	} else {
		k = max(k-1, 0)
	}
	r.mu.Unlock()
	tr := r.try(name, k)
	ms := tr.fetchMs
	if call.kind == "cover" {
		ms = tr.coverMs
	}
	var err error
	select {
	case <-time.After(stubDelay(ms)):
	case <-req.Context().Done():
		call.canceled, err = true, req.Context().Err()
	}
	call.end = r.nowMs()
	r.mu.Lock()
	r.reqs = append(r.reqs, call)
	r.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if !known {
		r.bt.Errorf("假 Transport 找不到所查的歌：%+v", call)
	}
	sid, smid := r.ids(name)
	var out string
	switch {
	case call.kind == "lrc" && call.smid == "":
		out = `{"code":0,"req_0":{"code":1}}`
		if !tr.lrcErr {
			out = jsonOf(map[string]any{"code": 0, "req_0": map[string]any{"code": 0,
				"data": map[string]any{"songID": sid, "lyric": qrcText(tr), "crypt": 0}}})
		}
	case call.kind == "lrc":
		out = `{"retcode":-1901}`
		if !tr.lrcErr {
			out = jsonOf(map[string]any{"retcode": 0, "lyric": qrcText(tr)})
		}
	default:
		code, track := 0, map[string]any{"id": sid, "mid": smid}
		if tr.coverErr {
			code = 1
		}
		if tr.albumMid != "" {
			track["album"] = map[string]any{"mid": tr.albumMid, "name": "专辑"}
		}
		if call.smid == "" {
			out = jsonOf(map[string]any{"code": 0, "req_0": map[string]any{"code": code, "data": map[string]any{"track_info": track}}})
		} else {
			out = jsonOf(map[string]any{"code": code, "data": []any{track}, "url": map[string]any{}})
		}
	}
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(out)), Header: http.Header{}, Request: req}, nil
}

func jsonOf(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// qrcText 把回应的行写成 QRC 行（[起始毫秒,0]正文），前面是歌词标签；没有行即空串（纯音乐）。
func qrcText(tr replayTry) string {
	if len(tr.lines) == 0 {
		return ""
	}
	var b strings.Builder
	if tr.lrcName != "" {
		fmt.Fprintf(&b, "[ti:%s]\n", tr.lrcName)
	}
	if tr.lrcSinger != "" {
		fmt.Fprintf(&b, "[ar:%s]\n", tr.lrcSinger)
	}
	for i, l := range tr.lines {
		text := l.Text
		if text == "" {
			text = fmt.Sprintf("L%d", i)
		}
		fmt.Fprintf(&b, "[%d,0]%s\n", int(l.Time*1000+0.5), text)
	}
	return b.String()
}

func (r *replay) download(url string) (string, player.CoverOutcome) {
	d, ok := r.downloads[url]
	if !ok {
		d = replayDownload{b64: "IMG:" + url, outcome: player.CoverOutcome{Action: player.CoverActionResized800}}
	}
	at := r.nowMs()
	time.Sleep(stubDelay(d.ms))
	r.mu.Lock()
	r.dls = append(r.dls, replayDL{url: url, at: at, end: r.nowMs()})
	r.mu.Unlock()
	return d.b64, d.outcome
}

// ---------------------------------------------------------------- 结果

// events 返回暂停、恢复与两种歌词事件（旧回放的四类），allEvents 返回全部事件（含 status_update、song_info_update、
// position_sample 等）。
func (r *replay) events() []replayEvent {
	var out []replayEvent
	for _, e := range r.allEvents() {
		switch e.typ {
		case "all_lyrics", "lyric_update", "playback_pause", "playback_resume":
			out = append(out, e)
		}
	}
	return out
}

func (r *replay) allEvents() []replayEvent {
	r.t.Helper()
	r.exec()
	return r.evs
}

func (r *replay) calls() []replayCall {
	r.exec()
	return r.reqs
}

func (r *replay) downloadCalls() []replayDL {
	r.exec()
	return r.dls
}

func (r *replay) logLines() []replayLog {
	r.exec()
	return r.logs
}

// logMatcher 把日志的格式串（i18n 的键）按当前语言写成正则，%d 取为捕获组，其余动词按任意非空白匹配。
func logMatcher(format string) *regexp.Regexp {
	q := regexp.QuoteMeta(i18n.T(format))
	q = strings.ReplaceAll(q, "%d", `(-?\d+)`)
	q = regexp.MustCompile(`%[+#0-9.]*[a-zA-Z]`).ReplaceAllString(q, `\S+`)
	return regexp.MustCompile(q)
}

var (
	tripLogs = []*regexp.Regexp{
		logMatcher("QQ Music reports playing (QQMusic.dll+0x%X is %d) but progress has not changed for %dms; play state no longer used for this connection, pausing on progress stall instead"),
		logMatcher("QQ Music reports paused (QQMusic.dll+0x%X is %d) but progress changed twice within %dms; play state no longer used for this connection, pausing on progress stall instead"),
	}
	flashLog = logMatcher("QQ Music play state held its paused value for at most %dms (debounce %dms); not judged as a pause")
)

// badAt 是判不可信（交叉核对触发）的那一拍，没有为 −1。
func (r *replay) badAt() int {
	for _, l := range r.logLines() {
		for _, re := range tripLogs {
			if re.MatchString(l.line) {
				return l.ms
			}
		}
	}
	return -1
}

// flashes 是报出的未满去抖的暂停值：（拍，持续时长上界 ms）。
func (r *replay) flashes() [][2]int {
	var out [][2]int
	for _, l := range r.logLines() {
		if m := flashLog.FindStringSubmatch(l.line); m != nil {
			var v int
			fmt.Sscan(m[1], &v)
			out = append(out, [2]int{l.ms, v})
		}
	}
	return out
}

// shape 把四类事件写成「类型:行号」的串，便于整段比对；行号只对 lyric_update 写出。shapeAll 另含 st:<状态>、info（不带封面）、
// info+url（带地址、图为空）、info+img（带图）。
func (r *replay) shape() string {
	return shapeOf(r.events())
}

func (r *replay) shapeAll() string {
	return shapeAllOf(r.allEvents())
}

// shapeAllOf 按 shapeAll 的写法写出一段事件。
func shapeAllOf(evs []replayEvent) string {
	var parts []string
	for _, e := range evs {
		switch d := e.data.(type) {
		case *player.StatusInfo:
			parts = append(parts, "st:"+d.Status)
		case *player.SongInfo:
			switch {
			case d.CoverBase64 != "":
				parts = append(parts, "info+img")
			case d.Cover != "":
				parts = append(parts, "info+url")
			default:
				parts = append(parts, "info")
			}
		default:
			if s := shapeOf([]replayEvent{e}); s != "" {
				parts = append(parts, s)
			}
		}
	}
	return strings.Join(parts, " ")
}

func shapeOf(evs []replayEvent) string {
	var parts []string
	for _, e := range evs {
		switch e.typ {
		case "lyric_update":
			parts = append(parts, fmt.Sprintf("lu%d", e.idx))
		case "all_lyrics":
			parts = append(parts, "all")
		case "playback_pause":
			parts = append(parts, "pause")
		case "playback_resume":
			parts = append(parts, "resume")
		}
	}
	return strings.Join(parts, " ")
}

// sameEvents 比较两段事件的类型、歌、行号、位置与拍（不比载荷）。
func sameEvents(a, b []replayEvent) bool {
	return slices.EqualFunc(a, b, func(x, y replayEvent) bool { return x.String() == y.String() })
}

func (r *replay) expectShape(t *testing.T, want string) {
	t.Helper()
	if got := r.shape(); got != want {
		t.Fatalf("事件序列\n  得到 %s\n  期望 %s\n明细：%v", got, want, r.events())
	}
}

// find 返回第 n 个（从 0 起）类型为 typ 的事件。
func (r *replay) find(t *testing.T, typ string, n int) replayEvent {
	t.Helper()
	for _, e := range r.allEvents() {
		if e.typ == typ {
			if n == 0 {
				return e
			}
			n--
		}
	}
	t.Fatalf("没有第 %d 个 %s；明细：%v", n, typ, r.events())
	return replayEvent{}
}

func linesAt(times ...float32) []lyricLine {
	out := make([]lyricLine, len(times))
	for i, ts := range times {
		out[i] = lyricLine{Index: i, Time: ts}
	}
	return out
}

func approx(a, b float32) bool {
	d := a - b
	return d < 0.0005 && d > -0.0005
}

// ---------------------------------------------------------------- 夹具自测
//
// 以下各例只核对夹具把真 runSession 接到了桩上（请求、行的往返、补取、songmid、事件通道填满、RUM），所断言的在 #220 切换
// 前后都成立。

func fixtureSongs() map[string]replaySong {
	return map[string]replaySong{"A": {durMs: 200000, singer: "S", lyrics: linesAt(0, 0.5, 1.2), lrcName: "A", lrcSinger: "S",
		albumMid: "AM1"}}
}

// steady 是自会话开始随时间前进的读数：第 ms 毫秒读到 name、进度 ms。
func steady(name string) func(ms int) (string, uint32) {
	return func(ms int) (string, uint32) { return name, uint32(ms) }
}

// TestReplayFixtureRequests：认领编号就绪的歌即按读数里的编号取词、取封面各一次，带 FindCookie 的结果；取到的行经 QRC 往返
// 时刻不变；封面地址按专辑 mid 拼出，下载的图随 song_info_update 回写，事件记在认领的歌名下。反例：cookie 为空时请求不带。
// 夹具自证（隔离副本实测）：假 Transport 不记 Cookie、qrcText 不写起始毫秒（一律 0）、下载桩不按地址取，本例各自红。
func TestReplayFixtureRequests(t *testing.T) {
	for _, cookie := range []string{"qm_keyst=ck", ""} {
		t.Run(fmt.Sprintf("cookie=%q", cookie), func(t *testing.T) {
			r := newReplay(t, 0, fixtureSongs())
			r.cookie = cookie
			r.run(0, 500, 100, steady("A"))
			sid, _ := r.ids("A")
			calls := r.calls()
			if len(calls) != 2 || calls[0].kind != "lrc" || calls[1].kind != "cover" {
				t.Fatalf("请求 %+v，应为取词、取封面各一次", calls)
			}
			for _, c := range calls {
				if c.song != "A" || c.sid != sid || c.smid != "" || c.at != 0 || c.canceled {
					t.Errorf("请求 %+v，应为认领拍按 A 的 songid %d 发出、未取消", c, sid)
				}
			}
			if calls[0].cookie != cookie {
				t.Errorf("取词请求的 Cookie %q，应为 FindCookie 的结果 %q", calls[0].cookie, cookie)
			}
			var lines []float32
			for _, e := range r.allEvents() {
				if d, ok := e.data.(*player.AllLyricsData); ok && d.Count > 0 {
					for _, l := range d.Lyrics {
						lines = append(lines, l.Timestamp)
					}
					if e.song != "A" {
						t.Errorf("歌词事件记在 %q 名下，应为 A", e.song)
					}
					break
				}
			}
			if !slices.Equal(lines, []float32{0, 0.5, 1.2}) {
				t.Errorf("all_lyrics 的行起点 %v，应为 [0 0.5 1.2]", lines)
			}
			url := buildCoverURL("T002", "AM1", 800)
			if dls := r.downloadCalls(); len(dls) != 1 || dls[0].url != url {
				t.Errorf("封面下载 %+v，应恰一次、地址 %s", dls, url)
			}
			img := 0
			for _, e := range r.allEvents() {
				if d, ok := e.data.(*player.SongInfo); ok && d.CoverBase64 == "IMG:"+url && d.Cover == url {
					img++
				}
			}
			if img != 1 {
				t.Errorf("带图的 song_info_update %d 条，应为 1；全部：%s", img, r.shapeAll())
			}
		})
	}
}

// TestReplayFixtureBackfill：编号未落位的歌按读数在 idsAt 起带上编号，补取按 500 ms 节流（认领拍 0 即首次重试）在 1000、1500
// 两拍取词；第一次失败不取封面、不发歌词，第二次成功之后取封面一次，歌词不早于 1500 那一拍发出。
func TestReplayFixtureBackfill(t *testing.T) {
	songs := map[string]replaySong{"P": {durMs: 200000, pending: true, idsAt: 600,
		tries: []replayTry{{lrcErr: true}, {lines: linesAt(0, 1)}}}}
	r := newReplay(t, 0, songs)
	r.run(0, 2000, 100, steady("P"))
	var lrc []int
	covers := 0
	for _, c := range r.calls() {
		switch c.kind {
		case "lrc":
			lrc = append(lrc, c.at)
		case "cover":
			covers++
			if c.at < 1500 {
				t.Errorf("取封面在 %dms，应在第二次取词（1500ms）之后", c.at)
			}
		}
	}
	if !slices.Equal(lrc, []int{1000, 1500}) || covers != 1 {
		t.Fatalf("取词在 %v、取封面 %d 次，应为 [1000 1500] 与 1 次", lrc, covers)
	}
	for _, e := range r.allEvents() {
		if d, ok := e.data.(*player.AllLyricsData); ok && d.Count > 0 && e.ms < 1500 {
			t.Errorf("%v：第二次取词之前不应有歌词", e)
		}
	}
	if r.find(t, "lyric_update", 0).ms < 1500 {
		t.Errorf("第一条 lyric_update 早于 1500ms：%v", r.events())
	}
}

// TestReplayFixtureSongMid：usesSongMid 时读数带 songmid，取词与取封面都按 songmid 请求（fcg 接口）。
func TestReplayFixtureSongMid(t *testing.T) {
	songs := fixtureSongs()
	a := songs["A"]
	a.smid = "000MidA0000001"
	songs["A"] = a
	r := newReplay(t, 0, songs)
	r.usesSongMid = true
	r.run(0, 300, 100, steady("A"))
	calls := r.calls()
	if len(calls) != 2 {
		t.Fatalf("请求 %+v，应为两次", calls)
	}
	for _, c := range calls {
		if c.smid != "000MidA0000001" || c.sid != 0 || c.song != "A" {
			t.Errorf("请求 %+v，应按 songmid 000MidA0000001 查 A", c)
		}
	}
	if r.find(t, "lyric_update", 0).idx != 0 {
		t.Errorf("没有按 songmid 取到的歌词：%v", r.events())
	}
}

// TestReplayFixtureFillEventCh：fillEventCh 与 unfillEventCh 之间事件通道满，会话发出的事件经 Emit 丢弃。A 每 100 ms 一行，
// 450 填满、650 取走：500、600 两拍的第 5、6 行丢弃，其余照常；反例：不填满时第 1～10 行齐全。#220 起取词结果在认领后一拍
// （100 ms）落地，第 0 行（0～100 ms）那时已过，行匹配自第 1 行起（doc/design/qqmusic-async-fetch-220-design.md §6.8）。
func TestReplayFixtureFillEventCh(t *testing.T) {
	ts := make([]float32, 11)
	for i := range ts {
		ts[i] = float32(i) / 10
	}
	songs := map[string]replaySong{"A": {durMs: 200000, lyrics: linesAt(ts...)}}
	idxs := func(fill bool) []int {
		r := newReplay(t, 0, songs)
		r.run(0, 1000, 100, steady("A"))
		if fill {
			r.fillEventCh(450)
			r.unfillEventCh(650)
		}
		var out []int
		for _, e := range r.events() {
			if e.typ == "lyric_update" {
				out = append(out, e.idx)
			}
		}
		return out
	}
	if got := idxs(false); !slices.Equal(got, []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}) {
		t.Fatalf("不填满：行 %v，应为 1～10", got)
	}
	if got := idxs(true); !slices.Equal(got, []int{1, 2, 3, 4, 7, 8, 9, 10}) {
		t.Fatalf("450～650 填满：行 %v，应缺第 5、6 行", got)
	}
}

// TestReplayFixtureRUM：rumAt 取到会话 RUM 本首的待报状态：300ms 时 A 的歌词已落定、在线 3 行。
func TestReplayFixtureRUM(t *testing.T) {
	r := newReplay(t, 0, fixtureSongs())
	r.run(0, 500, 100, steady("A"))
	r.rumAt(300)
	p, ok := r.rum(300)
	if !ok || !p.lyricReady || p.lineCount != 3 || p.lyricSource != "online" {
		t.Fatalf("300ms 的待报状态 %+v（取到 %v），应为歌词已落定、在线 3 行", p, ok)
	}
}

// TestReplayFixtureReaderGate：读取者的桩带 gate（beforeStart 里 arm，读配置时等放行）时，读取者阻塞到放行，放行的那一拍才
// 定位完毕、打出启用日志；会话结束时读取者已退出、计数归零。反例：不带 gate 时启用日志早于第一拍；放行改在 700ms，日志随之。
// 夹具自证（实测）：execIn 不调用 beforeStart（本例之前的写法），gate 未 arm，读取者在 nil 通道上永久阻塞，放行时 close(nil)
// panic 而红。
func TestReplayFixtureReaderGate(t *testing.T) {
	enabled := logMatcher("QQ Music lyric association enabled (lyric directory %s)")
	for _, release := range []int{0, 300, 700} { // 0 即不带 gate
		t.Run(fmt.Sprintf("release=%d", release), func(t *testing.T) {
			e := newReaderEnv()
			r := newReplay(t, 0, fixtureSongs())
			r.reader = e
			r.run(0, 1000, 100, steady("A"))
			var g gate
			if release > 0 {
				e.beforeStart = g.arm
				e.fs.onRead = func(p string) {
					if p == testConfigPath {
						g.wait()
					}
				}
				r.at(release, g.release)
			}
			var at []int
			for _, l := range r.logLines() {
				if enabled.MatchString(l.line) {
					at = append(at, l.at)
				}
			}
			if release == 0 && (len(at) != 1 || at[0] >= 0) {
				t.Errorf("不带 gate：启用日志在 %v，应恰一条、早于第一拍", at)
			}
			if release > 0 && !slices.Equal(at, []int{release}) {
				t.Errorf("启用日志在 %v，应恰一条、在放行的 %dms", at, release)
			}
			if n := assocReaders.Load(); n != 0 {
				t.Errorf("会话结束之后存活的读取者 %d 个，应为 0", n)
			}
		})
	}
}
