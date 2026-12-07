//go:build windows

package main

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

const testT = "2026-12-01T10:00:00.000+08:00"

// line 构造一行 JSONL：r 非 nil 时为 src 的读数，err 非空时为连接出错的读数。
func line(t *testing.T, src string, mono int64, r any, err string) string {
	t.Helper()
	rec := record{Src: src, T: testT, Mono: mono, Err: err}
	if r != nil {
		rec.R = marshalBounded(r)
	}
	b, e := json.Marshal(rec)
	if e != nil {
		t.Fatal(e)
	}
	return string(b)
}

// kg 构造一条酷狗读数；status、hash 都为空时为空回复。
func kg(t *testing.T, mono int64, playStatus, hash string) string {
	t.Helper()
	raw := ""
	switch {
	case playStatus == "0": // 酷狗清空时的回复
		raw = `{"status":"0"}`
	case playStatus != "" || hash != "":
		raw = fmt.Sprintf(`{"status":"1","play_status":%q,"hash":%q,"progress":"0","duration":"200000"}`, playStatus, hash)
	}
	return line(t, "kugou", mono, parseKugou(raw), "")
}

func pc(mono int64, data string) string {
	return fmt.Sprintf(`{"src":"playercap","t":%q,"mono_ms":%d,"e":%s}`, testT, mono, data)
}

func segsOf(t *testing.T, lines ...string) []segment {
	t.Helper()
	recs, err := readRecords(strings.NewReader(strings.Join(lines, "\n")))
	if err != nil {
		t.Fatal(err)
	}
	return segments(recs)
}

// check 比对分段：每段写作 state/song/rel/读数[/无歌]。
func check(t *testing.T, segs []segment, want ...string) {
	t.Helper()
	var got []string
	for _, s := range segs {
		g := fmt.Sprintf("%s/%s/%s/%d", s.State, s.Song, s.rel, s.n)
		if s.NoSong {
			g += "/无歌"
		}
		got = append(got, g)
	}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("分段\n got %v\nwant %v", got, want)
	}
}

// 没有歌夹在两段之间：前后同一首时后段标「同前」，没有歌一段自成一段且标无歌；持续按到下一段首个读数计。
func TestSegmentsNoSongBetween(t *testing.T) {
	segs := segsOf(t,
		kg(t, 0, "playing", "AAAA"), kg(t, 100, "playing", "AAAA"),
		kg(t, 200, "0", ""), kg(t, 300, "0", ""), kg(t, 400, "0", ""),
		kg(t, 500, "playing", "AAAA"),
	)
	check(t, segs, "playing/AAAA/首/2", `""//空/3/无歌`, "playing/AAAA/同前/1")
	if d := segs[1].endMono - segs[1].first.Mono; d != 300 {
		t.Fatalf("没有歌一段持续 %d ms，期望 300", d)
	}
	if d := segs[2].endMono - segs[2].first.Mono; d != 0 {
		t.Fatalf("末段持续 %d ms，期望 0（只有一个读数）", d)
	}
}

// 换歌：标识变了即分段并标「新」；没有歌之后换到另一首同样标「新」。
func TestSegmentsSongChange(t *testing.T) {
	segs := segsOf(t,
		kg(t, 0, "playing", "AAAA"), kg(t, 100, "playing", "BBBB"),
		kg(t, 200, "0", ""), kg(t, 300, "playing", "CCCC"), kg(t, 400, "paused", "CCCC"),
	)
	check(t, segs, "playing/AAAA/首/1", "playing/BBBB/新/1", `""//空/1/无歌`, "playing/CCCC/新/1", "paused/CCCC/同前/1")
}

// 空回复自成一段且不算没有歌（无法判定）；之后回到同一首按「同前」标注（相对此前最近的非空标识，而不是紧邻的空段）。
func TestSegmentsEmptyReading(t *testing.T) {
	segs := segsOf(t,
		kg(t, 0, "playing", "AAAA"), kg(t, 100, "", ""), kg(t, 200, "", ""), kg(t, 300, "playing", "AAAA"),
	)
	check(t, segs, "playing/AAAA/首/1", "<空>//空/2", "playing/AAAA/同前/1")
}

// 连接出错的读数单独成段（不论有无读数体），与空回复、解析失败的读数各自区分。
func TestSegmentsErrorReading(t *testing.T) {
	segs := segsOf(t,
		kg(t, 0, "playing", "AAAA"),
		line(t, "kugou", 100, nil, "read: i/o timeout"),
		line(t, "kugou", 200, nil, "read: i/o timeout"),
		line(t, "kugou", 300, parseKugou("{bad"), ""),
		kg(t, 400, "", ""),
	)
	check(t, segs, "playing/AAAA/首/1", "<连接出错>//空/2", "<解析失败>//空/1", "<空>//空/1")
	if segs[1].Detail != "read: i/o timeout" {
		t.Fatalf("出错段的说明应为出错文本：%q", segs[1].Detail)
	}
}

// 不同播放器、meta 与 PlayerCap 事件都不进分段；src 未知的行忽略。
func TestSegmentsIgnoreNonReadings(t *testing.T) {
	segs := segsOf(t,
		`{"src":"meta","t":"`+testT+`","mono_ms":0,"msg":"已连上"}`,
		pc(10, `{"type":"status_update","status":"playing","raw":"","raw_len":10}`),
		`{"src":"wesing","t":"`+testT+`","mono_ms":20,"r":{"x":1}}`,
		kg(t, 30, "playing", "AAAA"),
	)
	check(t, segs, "playing/AAAA/首/1")
}

// 事件按到达时刻归入所在的段；首个读数之前的事件单列；读数的标记（酷我输出段开启）列在所在段内；歌词只列前 20 字。
func TestSummaryEventPlacement(t *testing.T) {
	long := "一二三四五六七八九十一二三四五六七八九十超出部分"
	kw := func(mono int64, status, rid string, segOpen bool) string {
		rd := kuwoReading{Before: "Status=" + status + "&SongId=" + rid, After: "Status=" + status + "&SongId=" + rid,
			Status: status, RID: rid, SegOpen: segOpen, Out: &kuwoOut{Valid: true, Device: 1, Base: 0, Fed: 100}}
		return line(t, "kuwo", mono, rd, "")
	}
	recs, err := readRecords(strings.NewReader(strings.Join([]string{
		pc(-50, `{"type":"status_update","status":"playing","detail":"a - b","raw":"","raw_len":60}`),
		kw(0, "1", "MUSIC_1", false),
		pc(50, `{"type":"lyric_update","index":41,"text":"`+long+`","position":198.05,"raw":"","raw_len":300}`),
		kw(100, "1", "", false),
		pc(150, `{"type":"status_update","status":"waiting_song","reason":"no_song","detail":"x","raw":"","raw_len":80}`),
		kw(200, "1", "MUSIC_2", true),
		`{"src":"meta","t":"` + testT + `","mono_ms":250,"msg":"PlayerCap 连接断开，5 s 后重连"}`,
	}, "\n")))
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	writeSummary(&b, recs)
	out := b.String()
	order := []string{
		"（首个读数之前）", "status_update playing «a - b»",
		"#1 ", "song=MUSIC_1(首)", "lyric_update #41 「一二三四五六七八九十一二三四五六七八九十」 @198.05",
		"#2 ", "[没有歌]", "status_update waiting_song (no_song)",
		"#3 ", "song=MUSIC_2(新)", "※ 输出段开启 device=1 base=0ms fed=100", "[meta] PlayerCap 连接断开",
	}
	pos := 0
	for _, s := range order {
		i := strings.Index(out[pos:], s)
		if i < 0 {
			t.Fatalf("输出缺少或顺序不符：%q\n%s", s, out)
		}
		pos += i + len(s)
	}
	if strings.Contains(out, "超出部分") {
		t.Fatalf("歌词未截到 20 字：\n%s", out)
	}
}

// QQ 音乐同名不同曲：歌名相同而 songID 与歌手不同，分两段且第二段标「新」；songID 为 0 时回退到 songMid、再到
// 「歌名 — 歌手」，同一首前后回退到同一标识的标「同前」。
//
// 变异自证（2026-12-01）：qqmusicView 的分段键改回只用歌名时本用例与 TestQQMusicView 变红，还原后转绿。
func TestSegmentsQQSameName(t *testing.T) {
	qq := func(mono int64, id uint32, mid, singer string) string {
		return line(t, "qqmusic", mono, qqmusicReading{Name: "晴天", Singer: singer, SongID: id, SongMid: mid, PlayState: 3, PlayStateOK: true}, "")
	}
	segs := segsOf(t,
		qq(0, 1, "", "周杰伦"), qq(50, 1, "", "周杰伦"), qq(100, 2, "", "林俊杰"),
		qq(150, 0, "000S48Kb1DJdkJ", "林俊杰"), qq(200, 0, "", "林俊杰"), qq(250, 0, "", "林俊杰"), qq(300, 0, "", "周杰伦"),
	)
	check(t, segs, "3/id:1/首/2", "3/id:2/新/1", "3/mid:000S48Kb1DJdkJ/新/1", "3/晴天 — 林俊杰/新/2", "3/晴天 — 周杰伦/新/1")
}

// QQ 音乐无效或伪 songID：ReadAllMetadata 返回原始 songID（player/qqmusic/mem.go:1827），超出有效范围的不作标识、
// 回退到「歌名 — 歌手」，不同的歌因此分段；带 songMid 时以 songMid 为准、不看 songID（v20.05，同
// player/qqmusic/qqmusic.go:448-452）。
//
// 变异自证（2026-12-01）：qqSongKey 不核对 songID 范围时前两条并成一段、变红；改回 songID 优先于 songMid 时后两条
// 并成一段、变红；还原后转绿。
func TestSegmentsQQInvalidSongID(t *testing.T) {
	qq := func(mono int64, name string, id uint32, mid string) string {
		return line(t, "qqmusic", mono, qqmusicReading{Name: name, Singer: "周杰伦", SongID: id, SongMid: mid, PlayState: 3, PlayStateOK: true}, "")
	}
	segs := segsOf(t,
		qq(0, "晴天", 0x3F000001, ""), qq(50, "七里香", 0x3F000001, ""),
		qq(100, "晴天", 7, "mid-a"), qq(150, "七里香", 7, "mid-b"),
	)
	check(t, segs, "3/晴天 — 周杰伦/首/1", "3/七里香 — 周杰伦/新/1", "3/mid:mid-a/新/1", "3/mid:mid-b/新/1")
}

// Spotify 换歌中的没有歌一段按时长为 0 的来由再分：进度条不存在、max 为 "0"、max 为空串各成一段，-summary 逐段列出。
//
// 变异自证（2026-12-02）：spotifyView 不看 dom、或不分「无进度条」与 max 原文时三段并成一段；附 max 不看时长是否为 0
// 时有歌两段多出 max；本用例都变红，还原后转绿。
func TestSegmentsSpotifyDuration0(t *testing.T) {
	sp := func(mono int64, title, dom string) string {
		dur := "0"
		if title != "" {
			dur = "215000"
		}
		out := `{"ok":true,"err":"","title":"` + title + `","artists":["A"],"durationMs":` + dur + `,"state":"paused","dom":` + dom + `}`
		return line(t, "spotify", mono, parseSpotify(out, nil), "")
	}
	const (
		full    = `{"widget":true,"input":true,"max":"215000","button":true}`
		noInput = `{"widget":true,"input":false,"max":null,"button":true}`
	)
	lines := []string{
		sp(0, "T1", full),
		sp(100, "", noInput), sp(200, "", noInput),
		sp(300, "", `{"widget":true,"input":true,"max":"0","button":true}`),
		sp(400, "", `{"widget":true,"input":true,"max":"","button":true}`),
		sp(500, "T2", full),
	}
	check(t, segsOf(t, lines...), "paused/T1 — A/首/1", "paused 无进度条//空/2/无歌", `paused max="0"//空/1/无歌`, `paused max=""//空/1/无歌`, "paused/T2 — A/新/1")
	recs, err := readRecords(strings.NewReader(strings.Join(lines, "\n")))
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	writeSummary(&b, recs)
	for _, s := range []string{"state=paused 无进度条  song=(空)(空)  [没有歌]", `state=paused max="0"  song=(空)(空)  [没有歌]`, `state=paused max=""  song=(空)(空)  [没有歌]`} {
		if !strings.Contains(b.String(), s) {
			t.Errorf("汇总缺 %q：\n%s", s, b.String())
		}
	}
}

// 同毫秒的记录按落盘先后归段：事件写在新段首个读数之前的，归上一段；首个读数之前同毫秒的事件归「首个读数之前」。
//
// 变异自证（2026-12-01）：段间的 flush 改回按毫秒比较（列到下一段首个读数的 mono_ms 之前）时第一处断言变红（事件
// 跑到 #2 之后）；首个读数之前的 flush 改回按毫秒比较时第二处断言变红；还原后转绿。
func TestSummarySameMillisecond(t *testing.T) {
	summarize := func(lines ...string) string {
		t.Helper()
		recs, err := readRecords(strings.NewReader(strings.Join(lines, "\n")))
		if err != nil {
			t.Fatal(err)
		}
		var b strings.Builder
		writeSummary(&b, recs)
		return b.String()
	}
	inOrder := func(out string, want ...string) {
		t.Helper()
		pos := 0
		for _, s := range want {
			i := strings.Index(out[pos:], s)
			if i < 0 {
				t.Fatalf("输出缺少或顺序不符：%q\n%s", s, out)
			}
			pos += i + len(s)
		}
	}
	ev := `{"type":"status_update","status":"waiting_song","detail":"d","raw":"","raw_len":1}`
	out := summarize(kg(t, 0, "playing", "AAAA"), pc(100, ev), kg(t, 100, "playing", "BBBB"))
	inOrder(out, "#1 ", "song=AAAA", "status_update waiting_song", "#2 ", "song=BBBB")
	out = summarize(pc(0, ev), kg(t, 0, "playing", "AAAA"))
	inOrder(out, "（首个读数之前）", "status_update waiting_song", "#1 ")
	// 事件在同毫秒读数之后落盘的，仍归新段
	out = summarize(kg(t, 0, "playing", "AAAA"), kg(t, 100, "playing", "BBBB"), pc(100, ev))
	inOrder(out, "#1 ", "#2 ", "status_update waiting_song")
	if strings.Contains(out, "首个读数之前") {
		t.Fatalf("首个读数之前没有记录，不应列出该节：\n%s", out)
	}
}

// PlayerCap 事件里超长的字符串字段逐个截断并标记，落盘的一行 -summary 读得回；原文长度照实记。
//
// 变异自证（2026-12-01）：parseEvent 不截断抽出的字段时，该行超过 maxLineBytes 被换成只记长度的一行，读回的记录
// 没有事件、本用例变红；还原后转绿。
func TestEventFieldBounds(t *testing.T) {
	text := strings.Repeat("词", (5<<20)/3)
	data, err := json.Marshal(map[string]any{"type": "lyric_update", "data": map[string]any{"index": 3, "text": text, "detail": strings.Repeat("x", maxRawBytes+1)}})
	if err != nil {
		t.Fatal(err)
	}
	var buf strings.Builder
	w := &writer{out: &buf, max: 10, origin: time.Now(), full: func(error) {}}
	w.emit(record{Src: "playercap", E: parseEvent(data)})
	recs, err := readRecords(strings.NewReader(buf.String()))
	if err != nil {
		t.Fatalf("-summary 读不回：%v", err)
	}
	if len(recs) != 1 || recs[0].E == nil {
		t.Fatalf("应读回一条事件：%+v", recs)
	}
	e := recs[0].E
	if len(e.Text) > maxRawBytes || !strings.HasPrefix(text, e.Text) || len(e.Detail) != maxRawBytes ||
		!slices.Equal(e.Trunc, []string{"detail", "text"}) || !e.RawTrunc || e.RawLen != len(data) || e.Index == nil || *e.Index != 3 {
		t.Fatalf("字段未按上限截断或未标记：text=%d detail=%d trunc=%v raw_trunc=%v raw_len=%d", len(e.Text), len(e.Detail), e.Trunc, e.RawTrunc, e.RawLen)
	}
	if n := strings.Index(buf.String(), "\n"); n >= maxLineBytes || n < 0 {
		t.Fatalf("一行 %d 字节", n)
	}
	var b strings.Builder
	writeSummary(&b, recs)
	if !strings.Contains(b.String(), "lyric_update #3 「词词") {
		t.Fatalf("汇报里缺这条事件：\n%s", b.String())
	}
}

// 一行恰为 maxLineBytes-1 字节时原样写出且 -summary 读得回；再长 1 字节即换成只记长度的一行，同样读得回。
//
// 变异自证（2026-12-01）：encodeLine 不做行长上限时，超限一行 -summary 报 token too long、本用例变红；readRecords
// 的读缓冲上限改为 maxLineBytes-1 时恰好一行读不回、本用例变红；还原后转绿。
func TestLineBudget(t *testing.T) {
	r := record{Src: "meta", T: testT, Mono: 1, Msg: "a"}
	r.Msg = strings.Repeat("a", 1+maxLineBytes-1-len(encodeLine(r)))
	line := encodeLine(r)
	if len(line) != maxLineBytes-1 {
		t.Fatalf("构造的行 %d 字节，期望 %d", len(line), maxLineBytes-1)
	}
	recs, err := readRecords(strings.NewReader(string(line) + "\n"))
	if err != nil || len(recs) != 1 || recs[0].Msg != r.Msg {
		t.Fatalf("恰在上限内的一行应原样读回：err=%v", err)
	}
	r.Msg += "a"
	line = encodeLine(r)
	recs, err = readRecords(strings.NewReader(string(line) + "\n"))
	if err != nil || len(recs) != 1 || recs[0].Oversize != maxLineBytes || recs[0].Msg != "" || recs[0].Mono != 1 {
		t.Fatalf("超限一行应只记长度：err=%v %.80s", err, line)
	}
	if l := eventLine(recs[0]); !strings.Contains(l, "超过上限只记长度") {
		t.Fatalf("汇报里应标出超限：%q", l)
	}
}

// 读数体超过 maxRecordBytes 只记长度；原始串按 maxRawBytes 截断且不切开 UTF-8 字符。
func TestBounds(t *testing.T) {
	big := marshalBounded(map[string]string{"x": strings.Repeat("a", maxRecordBytes)})
	if !strings.HasPrefix(string(big), `{"oversize":`) {
		t.Fatalf("超限读数应只记长度：%.40s", big)
	}
	s, trunc := truncate(strings.Repeat("歌", maxRawBytes))
	if !trunc || len(s) > maxRawBytes || !strings.HasSuffix(s, "歌") {
		t.Fatalf("截断：trunc=%v len=%d", trunc, len(s))
	}
	if s, trunc := truncate("短"); trunc || s != "短" {
		t.Fatalf("未超限不应截断")
	}
}
