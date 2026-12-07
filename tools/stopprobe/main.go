//go:build windows

// Command stopprobe 为 issue #231 第二批取证：按固定间隔只读读取一家播放器的播放状态（与该家生产代码每拍做的同一读取），
// 同时订阅本机 PlayerCap 的 /<播放器>/ws，两路按到达时刻写进同一个 JSONL，用来区分「换歌过渡」与「真的没有歌」：
// 换歌与停播时各字段取什么值、持续多久，以及 PlayerCap 当时发了什么。
//
// 用法：
//
//	stopprobe -player <kugou|kuwo|spotify|cloudmusicv3|qqmusic|applemusic> [-interval <间隔>]
//	          [-max-duration 40m] [-max-lines 50000] [-out <文件>] [-pc-addr 127.0.0.1:8765]
//	stopprobe -summary <文件>
//	stopprobe -check-switch <文件> [-barrier-log <PlayerCap 日志> -barrier-match <日志原文子串>]
//
// 各家读什么、复用生产代码的哪一段、需要什么前提，见同目录下各家的源文件头；-check-switch 的判据见 switchcheck.go。
//
// 只读：不启动、不关闭、不操作播放器。kugou、kuwo 的 CDP 只发 Runtime.evaluate（表达式与生产代码相同）；spotify 用
// 生产包的连接，Runtime.evaluate 的表达式为生产的 snapshotJS 另加几项只读的存在性；cloudmusicv3 直接用生产包的连接与
// 取数函数，发的命令与 PlayerCap 相同；qqmusic、applemusic 的进程内存只申请 PROCESS_QUERY_INFORMATION | PROCESS_VM_READ。
// PlayerCap 只做 WS 订阅（服务端忽略客户端发来的消息）。
//
// 上限：总时长（-max-duration，不超过 2 h）、总行数（-max-lines，不超过 100 万），到即退出；每个原始串与 PlayerCap
// 事件里抽出的每个字符串字段落盘不超过 maxRawBytes 字节（超出截断并标记），一条读数序列化后不超过 maxRecordBytes 字节
// （超出只记长度），JSONL 每行不超过 maxLineBytes 字节（超出只记长度，-summary、-check-switch 按同一上限读）；all_lyrics
// 另在截断之前记下歌词指纹（event.LyricsSHA256、LyricsLines），index -1 的 lyric_update 记下提示指纹（HintSHA256、
// HintBytes）；CDP 回复与 /json 不超过 1 MiB。Ctrl+C 正常收尾。
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/gorilla/websocket"
)

const (
	// maxRawBytes 是单个原始串（播放器回复、PlayerCap 事件原文、出错文本）落盘的上限，超过截断并标记。
	maxRawBytes = 4096
	// maxRecordBytes 是一条读数序列化后的上限；超过则只记长度（各家已按字段截断，正常到不了）。
	maxRecordBytes = 64 << 10
	// maxLineBytes 是 JSONL 一行（不含换行）的上限：录制写入时不到它，-summary 的读缓冲按它开，写得出的一定读得回。
	maxLineBytes = 4 << 20

	tsLayout = "2006-01-02T15:04:05.000Z07:00"
)

// spec 是一家播放器的读取方式。
type spec struct {
	interval time.Duration // 默认读数间隔
	// open 建立读取（连 CDP 或打开进程）；desc 写入 meta。失败由调用方每 2 s 重试。
	open func(ctx context.Context) (r reader, desc string, err error)
	// view 把落盘的读数解释为分段键与说明；离线汇总与在线打印共用，结果只取决于读数本身。
	view func(raw json.RawMessage) view
}

// reader 是一次已建立的读取。read 返回的 v 照实落盘（读数内的出错记在 v 里）；err 非 nil 表示连接已不可用，
// 调用方关闭后重开。read 与 close 只在同一个 goroutine 里调用。
type reader interface {
	read(ctx context.Context) (v any, err error)
	close()
}

// key 是分段键：连续读数的 key 相同即为一段。
type key struct {
	State  string // 该家播放态的原值；出错、空回复等由各家写成尖括号包住的标签
	Song   string // 歌曲标识（hash、RID、歌名等），没有时为空
	NoSong bool   // 按该家生产代码的判据，这一拍「没有歌」
}

// view 是一条读数在控制台与汇总里的样子。
type view struct {
	key
	Detail string // 简短说明，不参与分段
	Mark   string // 只属于这一拍的标记（如酷我的输出段开启），空串为无；控制台与汇总里单列一行
}

var specs = map[string]*spec{
	"kugou":        kugouSpec,
	"kuwo":         kuwoSpec,
	"spotify":      spotifySpec,
	"cloudmusicv3": cloudmusicSpec,
	"qqmusic":      qqmusicSpec,
	"applemusic":   applemusicSpec,
}

func playerNames() string {
	var names []string
	for n := range specs {
		names = append(names, n)
	}
	sort.Strings(names)
	return strings.Join(names, "|")
}

// record 是 JSONL 的一行。src 为播放器名时带 r（读数）、lat_ms，读取失败另带 err；src=playercap 带 e；
// src=meta 带 msg（连接状态变化）。一行超过 maxLineBytes 时只留 src、t、mono_ms 与 oversize。
type record struct {
	Src      string          `json:"src"`
	T        string          `json:"t"`       // 本机时间，毫秒精度 RFC3339
	Mono     int64           `json:"mono_ms"` // 自启动起的单调时钟毫秒，两路共用同一原点；读数取回复到达时
	R        json.RawMessage `json:"r,omitempty"`
	Lat      int64           `json:"lat_ms,omitempty"` // 读数耗时
	Err      string          `json:"err,omitempty"`    // 连接已不可用（随后重连）
	E        *event          `json:"e,omitempty"`
	Msg      string          `json:"msg,omitempty"`
	Oversize int             `json:"oversize,omitempty"` // 原行序列化后的字节数
	K        json.RawMessage `json:"k,omitempty"`        // 旧版 kugoustopprobe（#258）的读数，只供 -check-switch 读，本工具不写
}

func main() {
	name := flag.String("player", "", "播放器："+playerNames())
	interval := flag.Duration("interval", 0, "读数间隔，不小于 20ms；0 取该家默认")
	maxDur := flag.Duration("max-duration", 40*time.Minute, "总时长上限（不超过 2h），到即退出")
	maxLines := flag.Int("max-lines", 50000, "JSONL 总行数上限（两路合计，不超过 1000000），到即退出")
	out := flag.String("out", "", "输出 JSONL；默认当前目录下 stopprobe-<播放器>-<启动时间>.jsonl")
	pcAddr := flag.String("pc-addr", "127.0.0.1:8765", "PlayerCap 地址；空串不连")
	summary := flag.String("summary", "", "只读给定 JSONL 并打印分段汇总")
	checkSwitch := flag.String("check-switch", "", "只读给定 JSONL（含旧版 kugoustopprobe 的录制）并按换歌区间核对歌词（#260）")
	barrierLog := flag.String("barrier-log", "", "与 -check-switch 同用：PlayerCap 日志，按 -barrier-match 计屏障超时 Detail 的行数")
	barrierMatch := flag.String("barrier-match", "", "与 -barrier-log 同用：屏障超时 Detail 日志在日志文件中的原文子串")
	flag.Parse()

	if *checkSwitch != "" {
		if err := runCheckSwitch(*checkSwitch, *barrierLog, *barrierMatch, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "核对失败:", err)
			os.Exit(1)
		}
		return
	}
	if *summary != "" {
		if err := runSummary(*summary, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "汇总失败:", err)
			os.Exit(1)
		}
		return
	}
	sp := specs[*name]
	if sp == nil {
		fmt.Fprintf(os.Stderr, "-player 须为 %s\n", playerNames())
		os.Exit(2)
	}
	if *interval == 0 {
		*interval = sp.interval
	}
	if *interval < 20*time.Millisecond || *maxDur <= 0 || *maxDur > 2*time.Hour || *maxLines <= 0 || *maxLines > 1000000 {
		fmt.Fprintln(os.Stderr, "-interval 不小于 20ms；-max-duration 须在 (0, 2h]；-max-lines 须在 [1, 1000000]")
		os.Exit(2)
	}

	origin := time.Now()
	path := *out
	if path == "" {
		path = "stopprobe-" + *name + "-" + origin.Format("20060102-150405") + ".jsonl"
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		fmt.Fprintln(os.Stderr, "建文件失败（不覆盖已有文件）:", err)
		os.Exit(1)
	}
	defer f.Close()

	ctx, stopSig := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopSig()
	ctx, cancelT := context.WithTimeoutCause(ctx, *maxDur, errors.New("到达时长上限"))
	defer cancelT()
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	w := &writer{out: f, max: *maxLines, origin: origin, full: cancel}
	fmt.Printf("输出 %s\n上限：时长 %v，行数 %d，单个原始串 %d 字节；%s 间隔 %v。Ctrl+C 结束。\n",
		path, *maxDur, *maxLines, maxRawBytes, *name, *interval)

	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); readLoop(ctx, *name, sp, *interval, w) }()
	if *pcAddr != "" {
		wg.Add(1)
		go func() { defer wg.Done(); pcLoop(ctx, *pcAddr, "/"+*name+"/ws", w) }()
	} else {
		fmt.Println("未连 PlayerCap（-pc-addr 为空）")
	}
	<-ctx.Done()
	wg.Wait()
	fmt.Printf("结束（%v），共 %d 行 → %s\n汇总：stopprobe -summary \"%s\"\n", context.Cause(ctx), w.lines(), path, path)
}

// writer 串行化两路的落盘并计行数；到行数上限即取消 ctx。
type writer struct {
	mu     sync.Mutex
	out    io.Writer
	n, max int
	origin time.Time
	full   context.CancelCauseFunc
}

func (w *writer) emit(r record) record {
	w.mu.Lock()
	defer w.mu.Unlock()
	now := time.Now()
	r.T, r.Mono = now.Format(tsLayout), now.Sub(w.origin).Milliseconds()
	if w.n >= w.max {
		return r
	}
	if _, err := w.out.Write(append(encodeLine(r), '\n')); err != nil {
		w.full(fmt.Errorf("写入失败: %w", err))
		return r
	}
	if w.n++; w.n >= w.max {
		w.full(fmt.Errorf("到达行数上限 %d", w.max))
	}
	return r
}

func (w *writer) lines() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.n
}

func (w *writer) meta(msg string) {
	r := w.emit(record{Src: "meta", Msg: msg})
	fmt.Printf("%s  %s\n", clock(r.T), msg)
}

// ── 播放器读数 ──

func readLoop(ctx context.Context, name string, sp *spec, interval time.Duration, w *writer) {
	var rd reader
	defer func() {
		if rd != nil {
			rd.close()
		}
	}()
	lastOpenErr := ""
	var prev *view
	for ctx.Err() == nil {
		if rd == nil {
			r, desc, err := sp.open(ctx)
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				if s := err.Error(); s != lastOpenErr {
					lastOpenErr = s
					w.meta(name + " 连不上（每 2 s 重试）：" + s)
				}
				sleepCtx(ctx, 2*time.Second)
				continue
			}
			rd, lastOpenErr = r, ""
			w.meta("已连上 " + name + "：" + desc)
		}

		start := time.Now()
		v, err := rd.read(ctx)
		if ctx.Err() != nil { // 收尾时连接被关掉产生的读错误不算读数
			return
		}
		rec := record{Src: name, Lat: time.Since(start).Milliseconds()}
		if v != nil {
			rec.R = marshalBounded(v)
		}
		if err != nil {
			rec.Err, _ = truncate(err.Error())
			rd.close()
			rd = nil
		}
		rec = w.emit(rec)
		cur := viewOf(sp, rec)
		if prev == nil || cur.key != prev.key {
			fmt.Printf("%s  %s\n", clock(rec.T), keyLine(cur))
		}
		if cur.Mark != "" {
			fmt.Printf("%s  ※ %s\n", clock(rec.T), cur.Mark)
		}
		prev = &cur
		sleepCtx(ctx, interval-time.Since(start))
	}
}

// viewOf 解释一条读数记录：连接出错的一律为 <连接出错>，其余交给该家的 view。
func viewOf(sp *spec, r record) view {
	if r.Err != "" {
		return view{key: key{State: "<连接出错>"}, Detail: r.Err}
	}
	return sp.view(r.R)
}

func keyLine(v view) string {
	s := "state=" + v.State + "  song=" + songShort(v.Song)
	if v.NoSong {
		s += "  [没有歌]"
	}
	if v.Detail != "" {
		s += "  " + v.Detail
	}
	return s
}

// encodeLine 把一条记录序列化为 JSONL 的一行（不含换行）；不短于 maxLineBytes 时换成只记长度的一行。
func encodeLine(r record) []byte {
	b, _ := json.Marshal(r) // 各字段都是字符串、数字或已校验的 RawMessage，不会出错
	if len(b) >= maxLineBytes {
		b, _ = json.Marshal(record{Src: r.Src, T: r.T, Mono: r.Mono, Oversize: len(b)})
	}
	return b
}

func marshalBounded(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		b, _ = json.Marshal(map[string]string{"marshal_err": err.Error()})
	}
	if len(b) > maxRecordBytes {
		b, _ = json.Marshal(map[string]int{"oversize": len(b)})
	}
	return b
}

// truncate 把 s 截到 maxRawBytes 字节以内（不切开 UTF-8 字符），返回是否截断。
func truncate(s string) (string, bool) {
	if len(s) <= maxRawBytes {
		return s, false
	}
	return strings.ToValidUTF8(s[:maxRawBytes], ""), true
}

func songShort(s string) string {
	if s == "" {
		return "(空)"
	}
	if utf8.RuneCountInString(s) > 24 {
		return string([]rune(s)[:24]) + "…"
	}
	return s
}

// ── PlayerCap 事件流 ──

// event 是 PlayerCap 推来的一条事件：关键字段在落盘前从全文抽出，原文与抽出的每个字符串字段各按 maxRawBytes 截断。
type event struct {
	Type     string   `json:"type"`
	Status   string   `json:"status,omitempty"`
	Detail   string   `json:"detail,omitempty"`
	Reason   string   `json:"reason,omitempty"`
	Index    *int     `json:"index,omitempty"`
	Text     string   `json:"text,omitempty"`
	Position *float64 `json:"position,omitempty"`
	Title    string   `json:"title,omitempty"`
	Trunc    []string `json:"trunc,omitempty"` // 被截断的字段名（不含 raw）
	Raw      string   `json:"raw"`
	RawLen   int      `json:"raw_len"`
	RawTrunc bool     `json:"raw_trunc,omitempty"`
	// all_lyrics 的歌词指纹，在截断之前按全文算：各行 text（不取逐字词）依次以换行连接后的 SHA-256（十六进制）与行数。
	// 纯音乐（count 为 0）不带：其规范化文本为其后 index -1 的提示，指纹记在该条 lyric_update 的 HintSHA256 上。
	LyricsSHA256 string `json:"lyrics_sha256,omitempty"`
	LyricsLines  int    `json:"lyrics_lines,omitempty"`
	// index -1 的 lyric_update 的提示指纹，在截断之前按全文 text 算：SHA-256（十六进制）与字节数；-check-switch 把它
	// 作为其前 count 为 0 的 all_lyrics 的内容。
	HintSHA256 string `json:"hint_sha256,omitempty"`
	HintBytes  int    `json:"hint_bytes,omitempty"`
}

func pcLoop(ctx context.Context, addr, path string, w *writer) {
	url := "ws://" + addr + path
	d := websocket.Dialer{HandshakeTimeout: 3 * time.Second}
	hdr := http.Header{"User-Agent": {"stopprobe"}}
	warned := false
	for ctx.Err() == nil {
		conn, _, err := d.DialContext(ctx, url, hdr)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			if !warned {
				warned = true
				w.meta(fmt.Sprintf("PlayerCap 未在运行（%s 连不上：%v），先跳过对照，每 5 s 重试", url, err))
			}
			sleepCtx(ctx, 5*time.Second)
			continue
		}
		warned = false
		w.meta("已连上 PlayerCap " + url)
		conn.SetReadLimit(16 << 20) // all_lyrics 与带 cover_base64 的 song_info_update 可达数百 KB
		stop := context.AfterFunc(ctx, func() { conn.Close() })
		for {
			mt, data, err := conn.ReadMessage()
			if err != nil {
				break
			}
			if mt == websocket.TextMessage {
				w.emit(record{Src: "playercap", E: parseEvent(data)})
			}
		}
		stop()
		conn.Close()
		if ctx.Err() == nil {
			w.meta("PlayerCap 连接断开，5 s 后重连")
			sleepCtx(ctx, 5*time.Second)
		}
	}
}

func parseEvent(data []byte) *event {
	e := &event{RawLen: len(data)}
	e.Raw, e.RawTrunc = truncate(string(data))
	var msg struct {
		Type string          `json:"type"`
		Data json.RawMessage `json:"data"`
	}
	if json.Unmarshal(data, &msg) != nil {
		return e
	}
	type fields struct {
		Status   string   `json:"status"`
		Detail   string   `json:"detail"`
		Reason   string   `json:"reason"`
		Index    *int     `json:"index"`
		Text     string   `json:"text"`
		Position *float64 `json:"position"`
		Title    string   `json:"title"`
	}
	var d fields
	if json.Unmarshal(msg.Data, &d) != nil { // all_lyrics 等 data 形状不同时只留 type 与原文
		d = fields{}
	}
	e.Index, e.Position = d.Index, d.Position
	for _, f := range []struct {
		name string
		dst  *string
		src  string
	}{{"type", &e.Type, msg.Type}, {"status", &e.Status, d.Status}, {"detail", &e.Detail, d.Detail},
		{"reason", &e.Reason, d.Reason}, {"text", &e.Text, d.Text}, {"title", &e.Title, d.Title}} {
		var cut bool
		if *f.dst, cut = truncate(f.src); cut {
			e.Trunc = append(e.Trunc, f.name)
		}
	}
	var al struct {
		Lyrics []struct {
			Text string `json:"text"`
		} `json:"lyrics"`
	}
	if msg.Type == "all_lyrics" && json.Unmarshal(msg.Data, &al) == nil && len(al.Lyrics) > 0 {
		texts := make([]string, len(al.Lyrics))
		for i, l := range al.Lyrics {
			texts[i] = l.Text
		}
		sum := sha256.Sum256([]byte(strings.Join(texts, "\n")))
		e.LyricsSHA256, e.LyricsLines = hex.EncodeToString(sum[:]), len(texts)
	}
	if msg.Type == "lyric_update" && d.Index != nil && *d.Index == -1 {
		sum := sha256.Sum256([]byte(d.Text))
		e.HintSHA256, e.HintBytes = hex.EncodeToString(sum[:]), len(d.Text)
	}
	return e
}

func eventLine(r record) string {
	if r.Oversize > 0 {
		return fmt.Sprintf("[%s] 该行 %d 字节，超过上限只记长度", r.Src, r.Oversize)
	}
	if r.Src == "meta" || r.E == nil {
		return "[meta] " + r.Msg
	}
	e := r.E
	pos := ""
	if e.Position != nil {
		pos = fmt.Sprintf(" @%.2f", *e.Position)
	}
	switch e.Type {
	case "status_update":
		s := "[PC] status_update " + e.Status
		if e.Reason != "" {
			s += " (" + e.Reason + ")"
		}
		return s + " «" + e.Detail + "»"
	case "song_info_update":
		return "[PC] song_info_update «" + e.Title + "»"
	case "lyric_update":
		idx := "?"
		if e.Index != nil {
			idx = strconv.Itoa(*e.Index)
		}
		text := []rune(e.Text)
		if len(text) > 20 {
			text = text[:20]
		}
		return fmt.Sprintf("[PC] lyric_update #%s 「%s」%s", idx, string(text), pos)
	case "playback_pause", "playback_resume":
		return "[PC] " + e.Type + pos
	}
	return fmt.Sprintf("[PC] %s (%d bytes)", e.Type, e.RawLen)
}

func sleepCtx(ctx context.Context, d time.Duration) {
	if d <= 0 {
		return
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

// clock 取 RFC3339 时刻的 时:分:秒.毫秒 部分。
func clock(ts string) string {
	if t, err := time.Parse(tsLayout, ts); err == nil {
		return t.Format("15:04:05.000")
	}
	return ts
}
