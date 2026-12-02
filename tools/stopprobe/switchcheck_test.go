//go:build windows

package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// evLine 把一条事件写成 src=playercap 的一行 JSONL。
func evLine(t *testing.T, mono int64, e *event) string {
	t.Helper()
	b, err := json.Marshal(record{Src: "playercap", T: testT, Mono: mono, E: e})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// ev 把一条 PlayerCap 消息经 parseEvent（与录制同一路径）写成一行 JSONL。
func ev(t *testing.T, mono int64, typ string, data any) string {
	t.Helper()
	b, err := json.Marshal(map[string]any{"type": typ, "player": "kugou", "data": data})
	if err != nil {
		t.Fatal(err)
	}
	return evLine(t, mono, parseEvent(b))
}

func siu(t *testing.T, mono int64, title string) string {
	t.Helper()
	return ev(t, mono, "song_info_update", map[string]any{"title": title})
}

func lu(t *testing.T, mono int64, index int, text string) string {
	t.Helper()
	return ev(t, mono, "lyric_update", map[string]any{"index": index, "text": text})
}

// alLine、alData 按 PlayerCap 的字段顺序（title 在前、lyrics 在后，行对象以 index 开头）构造 all_lyrics。
type alLine struct {
	Index    int     `json:"index"`
	Time     float64 `json:"timestamp"`
	Text     string  `json:"text"`
	SubText  string  `json:"sub_text"`
	Detailed struct {
		Words []map[string]string `json:"words"`
	} `json:"text_detailed"`
}

type alData struct {
	Title    string   `json:"title"`
	Duration float64  `json:"duration"`
	Position float64  `json:"position"`
	Count    int      `json:"count"`
	Lyrics   []alLine `json:"lyrics"`
}

// alMsg 构造 all_lyrics 消息；每行带一个逐字词，其 text 与行不同（核对只取行的 text）。
func alMsg(t *testing.T, title string, lines ...string) []byte {
	t.Helper()
	return alMsgWords(t, title, -1, lines...)
}

// alMsgWords 同 alMsg，但第 long 行带 400 个逐字词（序列化后超过 maxRawBytes），原文截断落在该行的逐字词里。
func alMsgWords(t *testing.T, title string, long int, lines ...string) []byte {
	t.Helper()
	d := alData{Title: title, Duration: 200, Count: len(lines), Lyrics: []alLine{}}
	for i, s := range lines {
		l := alLine{Index: i, Time: float64(i), Text: s}
		l.Detailed.Words = []map[string]string{{"text": "逐字"}}
		for i == long && len(l.Detailed.Words) < 400 {
			l.Detailed.Words = append(l.Detailed.Words, map[string]string{"text": "逐字"})
		}
		d.Lyrics = append(d.Lyrics, l)
	}
	b, err := json.Marshal(map[string]any{"type": "all_lyrics", "player": "kugou", "data": d})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// lyr 构造一条 all_lyrics；fp 为假时去掉指纹，模拟无指纹的旧录制。
func lyr(t *testing.T, mono int64, fp bool, title string, lines ...string) string {
	t.Helper()
	return lyrMsg(t, mono, fp, alMsg(t, title, lines...))
}

func lyrMsg(t *testing.T, mono int64, fp bool, msg []byte) string {
	t.Helper()
	e := parseEvent(msg)
	if !fp {
		e.LyricsSHA256, e.LyricsLines = "", 0
	}
	return evLine(t, mono, e)
}

// luHint 构造一条 index -1 的 lyric_update；fp 为假时去掉提示指纹，模拟无指纹的旧录制。
func luHint(t *testing.T, mono int64, fp bool, text string) string {
	t.Helper()
	b, err := json.Marshal(map[string]any{"type": "lyric_update", "player": "kugou", "data": map[string]any{"index": -1, "text": text}})
	if err != nil {
		t.Fatal(err)
	}
	e := parseEvent(b)
	if !fp {
		e.HintSHA256, e.HintBytes = "", 0
	}
	return evLine(t, mono, e)
}

// kgOld 构造旧版 kugoustopprobe（#258）的一条读数：读数在 k 里。
func kgOld(mono int64, hash, err string) string {
	return fmt.Sprintf(`{"src":"kugou","t":%q,"mono_ms":%d,"k":{"raw":"x","raw_len":1,"status":"playing","hash":%q,"err":%q}}`,
		testT, mono, hash, err)
}

func checkOf(t *testing.T, lines ...string) *switchReport {
	t.Helper()
	recs, err := readRecords(strings.NewReader(strings.Join(lines, "\n")))
	if err != nil {
		t.Fatal(err)
	}
	return checkSwitches(recs)
}

// runsOf 把各区间的错推写作「title:首条时刻/持续/来源区间号」，以空格连接；没有错推的区间写作「title:-」。
func runsOf(rep *switchReport) string {
	var out []string
	for _, s := range rep.spans {
		if len(s.runs) == 0 {
			out = append(out, s.title+":-")
		}
		for _, r := range s.runs {
			out = append(out, fmt.Sprintf("%s:%d/%d/#%d", s.title, r.first.Mono, r.dur, r.from.no))
		}
	}
	return strings.Join(out, " ")
}

func wantRuns(t *testing.T, rep *switchReport, want string) {
	t.Helper()
	if got := runsOf(rep); got != want {
		t.Fatalf("错推\n got %s\nwant %s", got, want)
	}
}

// 记录端：all_lyrics 的指纹在截断之前按各行 text（不取逐字词）以换行连接算 SHA-256，行数照记；首行超过 maxRawBytes、
// 原文被截断时照样算全文；纯音乐（count 为 0）的 all_lyrics 不带指纹，其后 index -1 的 lyric_update 在截断之前按全文
// 提示记 SHA-256 与字节数（空提示为空串的指纹、0 字节）；index >= 0 的 lyric_update 与其他事件不带指纹，原有字段与
// 截断不变。
//
// 变异自证（2026-12-01）：指纹改为对截断后的原文前缀计算时本用例变红；行之间改为直接拼接（不加换行）时变红；提示指纹
// 改为对截断后的 text 计算时变红；count 为 0 时仍记空串的指纹时变红；还原后转绿。
func TestParseEventLyricsFingerprint(t *testing.T) {
	sum := func(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }
	long := strings.Repeat("长", 2000)
	e := parseEvent(alMsg(t, "A", long, "第二行"))
	if e.LyricsSHA256 != sum(long+"\n第二行") || e.LyricsLines != 2 {
		t.Fatalf("指纹应按全文各行算：sha=%s lines=%d", e.LyricsSHA256, e.LyricsLines)
	}
	if !e.RawTrunc || len(e.Raw) > maxRawBytes || e.Type != "all_lyrics" || e.Title != "A" {
		t.Fatalf("原有字段与截断应不变：raw_trunc=%v raw=%d type=%s title=%s", e.RawTrunc, len(e.Raw), e.Type, e.Title)
	}
	if e := parseEvent(alMsg(t, "A", "a", "b")); e.LyricsSHA256 == parseEvent(alMsg(t, "A", "ab")).LyricsSHA256 {
		t.Fatal("行之间须以换行分隔：a/b 与 ab 的指纹不应相同")
	}
	if e := parseEvent(alMsg(t, "纯音乐")); e.LyricsSHA256 != "" || e.LyricsLines != 0 {
		t.Fatalf("count 为 0 时 all_lyrics 不应带指纹：%+v", e)
	}
	longHint := strings.Repeat("提", 2000)
	var hint struct{ E event }
	if json.Unmarshal([]byte(luHint(t, 5, true, longHint)), &hint) != nil || hint.E.HintSHA256 != sum(longHint) ||
		hint.E.HintBytes != len(longHint) || len(hint.E.Text) > maxRawBytes || hint.E.LyricsSHA256 != "" {
		t.Fatalf("提示指纹应按截断之前的全文算、text 照常截断：sha=%s bytes=%d text=%d trunc=%v",
			hint.E.HintSHA256, hint.E.HintBytes, len(hint.E.Text), hint.E.Trunc)
	}
	if e := parseEvent([]byte(`{"type":"lyric_update","data":{"index":-1,"text":""}}`)); e.HintSHA256 != sum("") || e.HintBytes != 0 {
		t.Fatalf("空提示应为空串的指纹、0 字节：%+v", e)
	}
	b, _ := json.Marshal(map[string]any{"type": "lyric_update", "data": map[string]any{"index": 0, "text": "a"}})
	if e := parseEvent(b); e.LyricsSHA256 != "" || e.LyricsLines != 0 || e.HintSHA256 != "" || e.HintBytes != 0 {
		t.Fatalf("index >= 0 的 lyric_update 不应带指纹：%+v", e)
	}
	// 录成一行再读回，指纹字段不丢
	recs, err := readRecords(strings.NewReader(lyr(t, 5, true, "A", "a")))
	if err != nil || len(recs) != 1 || recs[0].E.LyricsSHA256 != sum("a") || recs[0].E.LyricsLines != 1 {
		t.Fatalf("读回的指纹不符：err=%v %+v", err, recs)
	}
}

// 在线正确结果之后被旧本地歌词覆盖：区间内依次为 B（在线）、A（旧本地歌词）、B，第二条记错推，持续到第三条；首条
// 即正确，只查第一条会漏掉。时延自读到新标识起算到首条非空且不是错推的 all_lyrics。
//
// 变异自证（2026-12-01）：核对只看区间内第一条 all_lyrics 时本用例变红（错推为 0）；还原后转绿。
func TestCheckStaleAfterOnline(t *testing.T) {
	rep := checkOf(t,
		kg(t, 0, "playing", "HA"), siu(t, 10, "A"), lyr(t, 20, true, "A", "a1", "a2"),
		kg(t, 1000, "playing", "HB"), siu(t, 1010, "B"), lyr(t, 1050, true, "B", "b1", "b2"),
		kg(t, 1100, "playing", "HB"), lyr(t, 1200, true, "B", "a1", "a2"), lyr(t, 1400, true, "B", "b1", "b2"),
	)
	wantRuns(t, rep, "B:1200/200/#0")
	s := rep.spans[0]
	if len(s.undecided) != 0 || s.song == nil || s.song.Mono != 1000 || s.latency == nil || *s.latency != 50 ||
		!s.runs[0].corrected || s.runs[0].beforeSIU || s.runs[0].hint || len(s.stale) != 0 {
		t.Fatalf("区间不符：%+v run=%+v", s, s.runs[0])
	}
}

// 错推早于 song_info_update：区间自带新 title 的 all_lyrics 起；同一区间内连续两条错推只记一次，持续到内容不同的一条。
// 时延不取错推的那几条。
//
// 变异自证（2026-12-01）：区间起点只认 song_info_update 时，首条错推归入上一首的区间、本用例变红；连续的错推不合并
// （每条各记一次）时变红；还原后转绿。
func TestCheckWrongBeforeSongInfo(t *testing.T) {
	rep := checkOf(t,
		kg(t, 0, "playing", "HA"), siu(t, 10, "A"), lyr(t, 20, true, "A", "a1"),
		lyr(t, 1000, true, "B", "a1"), lyr(t, 1030, true, "B", "a1"),
		kg(t, 1050, "playing", "HB"), siu(t, 1060, "B"), lyr(t, 1190, true, "B", "b1"),
	)
	wantRuns(t, rep, "B:1000/190/#0")
	s := rep.spans[0]
	if s.start.Mono != 1000 || !s.runs[0].beforeSIU || s.latency == nil || *s.latency != 140 {
		t.Fatalf("区间不符：start=%d run=%+v latency=%v", s.start.Mono, s.runs[0], s.latency)
	}
}

// 错推早于首个新标识读数：宣告先到、读数晚 300 ms（窗口内）仍关联到新歌，区间按 WS 宣告划入新歌；时延可为负
// （歌词早于读数）。读数晚 600 ms（超出窗口）的区间标无法判定，晚到的那次变化不另起同名区间（旧标识不属于所在区间）。
//
// 变异自证（2026-12-01）：关联窗口只看起点之前（读数须早于宣告）时第一例变红；同名判定不核对变化前的标识是否属于所在
// 区间、照样另起同名区间时两例都变红（各多出一个区间）；还原后转绿。
func TestCheckWrongBeforeHashReading(t *testing.T) {
	rep := checkOf(t,
		kg(t, 0, "playing", "HA"), siu(t, 10, "A"), lyr(t, 20, true, "A", "a1"),
		lyr(t, 1000, true, "B", "a1"), siu(t, 1010, "B"), kg(t, 1100, "playing", "HA"),
		lyr(t, 1200, true, "B", "b1"), kg(t, 1300, "playing", "HB"),
	)
	wantRuns(t, rep, "B:1000/200/#0")
	if s := rep.spans[0]; len(s.undecided) != 0 || s.song == nil || s.song.Mono != 1300 || s.latency == nil || *s.latency != -100 {
		t.Fatalf("应关联到 1300 的读数：%+v", s)
	}

	rep = checkOf(t,
		kg(t, 0, "playing", "HA"), siu(t, 10, "A"), lyr(t, 20, true, "A", "a1"),
		lyr(t, 1000, true, "B", "a1"), siu(t, 1010, "B"), kg(t, 1500, "playing", "HA"),
		kg(t, 1600, "playing", "HB"), lyr(t, 1700, true, "B", "b1"),
	)
	if len(rep.spans) != 1 || len(rep.spans[0].undecided) != 1 || !strings.Contains(rep.spans[0].undecided[0], "没有") ||
		len(rep.orphans) != 1 || rep.orphans[0].Mono != 1600 {
		t.Fatalf("读数晚于窗口应标无法判定、变化单列：spans=%d %+v orphans=%v", len(rep.spans), rep.spans[0].undecided, rep.orphans)
	}
}

// 只差纯音乐提示：上一首为纯音乐（count 0，其后 index -1 提示「纯音乐，请欣赏」），新歌无词；新歌区间先推带提示的
// 空歌词记错推，随后的无提示空歌词不计、结束错推。反例：上一首与新歌都是无提示的空歌词不计；count 0 之后紧随的是
// index >= 0 的 lyric_update 时不取它作提示。
//
// 变异自证（2026-12-01）：count 0 时不取其后 index -1 的提示（一律当空歌词）时本用例变红；空歌词也参与比对时反例
// 变红；提示改为取其后任意 lyric_update 的 text 时反例变红；还原后转绿。
func TestCheckPureMusicHint(t *testing.T) {
	hint := "纯音乐，请欣赏"
	rep := checkOf(t,
		kg(t, 0, "playing", "HA"), siu(t, 10, "A"), lyr(t, 20, true, "A"), lu(t, 20, -1, hint),
		kg(t, 1000, "playing", "HB"), lyr(t, 1000, true, "B"), lu(t, 1000, -1, hint),
		siu(t, 1050, "B"), lyr(t, 1150, true, "B"), lu(t, 1150, -1, ""),
		// 反例：上一首（B）为无提示空歌词，C 先推空歌词、再推 index >= 0 前的空歌词，都不计
		kg(t, 2000, "playing", "HC"), siu(t, 2010, "C"), lyr(t, 2020, true, "C"), lu(t, 2020, -1, ""),
		lyr(t, 2100, true, "C"), lu(t, 2110, 0, hint),
	)
	wantRuns(t, rep, "B:1000/150/#0 C:-")
	if r := rep.spans[0].runs[0]; !r.hint || !r.corrected || rep.spans[0].latency != nil {
		t.Fatalf("应记为纯音乐提示且已更正、无时延：%+v latency=%v", r, rep.spans[0].latency)
	}

	// 早先的录制在 count 为 0 的 all_lyrics 上记了空串的指纹、提示不带指纹：不以该指纹作内容，仍比提示原文，提示不同的不计。
	// 变异自证（2026-12-01）：count 为 0 时也取 all_lyrics 自身的指纹作内容时本段变红；还原后转绿。
	early := func(mono int64, title string) string {
		e := parseEvent(alMsg(t, title))
		h := sha256.Sum256(nil)
		e.LyricsSHA256 = hex.EncodeToString(h[:])
		return evLine(t, mono, e)
	}
	rep = checkOf(t,
		kg(t, 0, "playing", "HA"), siu(t, 10, "A"), early(20, "A"), luHint(t, 20, false, hint),
		kg(t, 1000, "playing", "HB"), siu(t, 1010, "B"), early(1100, "B"), luHint(t, 1100, false, "此歌曲为没有填词的纯音乐，请您欣赏"),
	)
	wantRuns(t, rep, "B:-")
}

// A -> B -> A 切回：第三段内容与第一段同 title，不计，即使 B 区间曾错推 A 的内容（错推的内容不记为 B 的歌词）。
// 同名伴唱：title 不变而标识变化，以变化定起点（变化之前最近一个读数之后的第一条宣告），沿用同一份歌词不计；
// 单曲循环与重发同名宣告（标识不变）不另起区间。基准段里的同名换歌同样另起区间（基准段没有关联到的标识）。
//
// 变异自证（2026-12-01）：错推的内容也登记为该区间 title 的歌词时第三段变红；比对不看 title（与此前任一区间相同即
// 记错推）时第三、四段变红；同名区间起点改为变化读数之后的第一条宣告时起点断言变红；基准段也要求上一次变化的起点
// 不早于其起点时第二例变红；还原后转绿。
func TestCheckSwitchBackAndSameTitle(t *testing.T) {
	rep := checkOf(t,
		kg(t, 0, "playing", "HA"), siu(t, 10, "A"), lyr(t, 20, true, "A", "a1", "a2"),
		kg(t, 1000, "playing", "HB"), lyr(t, 1000, true, "B", "a1", "a2"), siu(t, 1010, "B"), lyr(t, 1150, true, "B", "b1"),
		kg(t, 2000, "playing", "HA"), siu(t, 2010, "A"), lyr(t, 2020, true, "A", "a1", "a2"),
		kg(t, 2900, "playing", "HA"), siu(t, 2950, "A"), kg(t, 3000, "playing", "HA2"), lyr(t, 3020, true, "A", "a1", "a2"),
		kg(t, 4000, "playing", "HA2"), siu(t, 4010, "A"), lyr(t, 4020, true, "A", "a1", "a2"),
	)
	wantRuns(t, rep, "B:1000/150/#0 A:- A:-")
	s := rep.spans[2]
	if !s.sameTitle || s.start.Mono != 2950 || s.song == nil || s.song.Mono != 3000 || len(s.undecided) != 0 || len(rep.orphans) != 0 {
		t.Fatalf("同名区间不符：%+v orphans=%v", s, rep.orphans)
	}

	rep = checkOf(t,
		kg(t, 0, "playing", "HA"), siu(t, 10, "A"), lyr(t, 20, true, "A", "a1"),
		kg(t, 900, "playing", "HA"), kg(t, 1000, "playing", "HA2"), siu(t, 1010, "A"), lyr(t, 1020, true, "A", "a1"),
	)
	wantRuns(t, rep, "A:-")
	if s := rep.spans[0]; !s.sameTitle || s.start.Mono != 1010 || len(rep.orphans) != 0 {
		t.Fatalf("基准段里的同名换歌应另起区间：%+v orphans=%v", s, rep.orphans)
	}
}

// 同名换歌落在其他区间起点的窗口内照样另起区间：录制开始后 200 ms 切同名伴唱（基准段起点的窗口内），得一个起点 210、
// 关联 200 读数的同名区间；换 title 后 300 ms 再切同名伴唱（该区间起点的窗口内），也另起同名区间，两个区间的窗口内
// 各有两次标识变化，按判据都标无法判定。反例：换 title 之后迟到、窗口内的读数（变化前的标识还是上一首的）不另起
// 同名区间（TestCheckWrongBeforeHashReading 第一例）。
//
// 变异自证（2026-12-01）：恢复为落在任一区间起点窗口内的变化一律不另起同名区间时两例都变红（分别少一个区间）；同名
// 判定去掉「上一次标识变化的起点不早于所在区间起点」、只认所在区间关联到的标识时第二例变红（该区间无法判定、没有
// 关联到的标识）；还原后转绿。
func TestCheckSameTitleNearOtherSpan(t *testing.T) {
	rep := checkOf(t,
		kg(t, 0, "playing", "HA"), siu(t, 10, "A"), lyr(t, 20, true, "A", "a1"),
		kg(t, 100, "playing", "HA"), kg(t, 200, "playing", "HA2"), siu(t, 210, "A"), lyr(t, 220, true, "A", "a1"),
	)
	wantRuns(t, rep, "A:-")
	if s := rep.spans[0]; !s.sameTitle || s.start.Mono != 210 || s.song == nil || s.song.Mono != 200 || len(s.undecided) != 0 || len(rep.orphans) != 0 {
		t.Fatalf("基准段窗口内的同名换歌应另起区间：%+v orphans=%v", s, rep.orphans)
	}

	rep = checkOf(t,
		kg(t, 0, "playing", "HA"), siu(t, 10, "A"), lyr(t, 20, true, "A", "a1"),
		kg(t, 900, "playing", "HA"), kg(t, 990, "playing", "HB"), siu(t, 1000, "B"), lyr(t, 1010, true, "B", "b1"),
		kg(t, 1200, "playing", "HB"), kg(t, 1300, "playing", "HB2"), siu(t, 1310, "B"), lyr(t, 1320, true, "B", "b1"),
	)
	wantRuns(t, rep, "B:- B:-")
	if s := rep.spans[1]; !s.sameTitle || s.start.Mono != 1310 || len(rep.orphans) != 0 {
		t.Fatalf("换 title 区间窗口内的同名换歌应另起区间：%+v orphans=%v", s, rep.orphans)
	}
	for _, s := range rep.spans {
		if len(s.undecided) != 1 || !strings.Contains(s.undecided[0], "2 次") {
			t.Fatalf("窗口内两次变化应标无法判定：%+v", s)
		}
	}
}

// 换 title 之前旧歌重发宣告：A 在 950 重发 all_lyrics，1000 读到 HB，1010 起 B 区间；唯一的标识变化已由 B 区间关联，
// 不再以 950 的重发为起点另起 A 的同名区间，只计一次换歌。反例：真实的同名换歌紧邻其后的换 title（其间同样有旧歌重发）
// 时两者都计、各自关联；两者相距不足窗口、各自窗口内有两次变化时两者也都计，都标无法判定。
//
// 变异自证（2026-12-01）：同名判定不排除已由换 title 的区间关联的变化时第一、二例变红（各多出一个 A 的同名区间）；
// 改为所在区间之后紧接着换 title 的区间即不另起时第二例变红（少了 1010 的同名区间）；改为变化落在任一换 title 区间
// 起点的窗口内即不另起时第三例变红（少了 1010 的同名区间）；还原后转绿。
func TestCheckResendBeforeSwitch(t *testing.T) {
	rep := checkOf(t,
		kg(t, 0, "playing", "HA"), siu(t, 10, "A"), lyr(t, 20, true, "A", "a1"),
		kg(t, 900, "playing", "HA"), lyr(t, 950, true, "A", "a1"),
		kg(t, 1000, "playing", "HB"), siu(t, 1010, "B"), lyr(t, 1020, true, "B", "b1"),
	)
	wantRuns(t, rep, "B:-")
	if s := rep.spans[0]; s.sameTitle || s.start.Mono != 1010 || s.song == nil || s.song.Mono != 1000 || len(s.undecided) != 0 || len(rep.orphans) != 0 {
		t.Fatalf("应只有 B 一个区间：%+v orphans=%v", s, rep.orphans)
	}

	rep = checkOf(t,
		kg(t, 0, "playing", "HA"), siu(t, 10, "A"), lyr(t, 20, true, "A", "a1"),
		kg(t, 900, "playing", "HA"), kg(t, 1000, "playing", "HA2"), siu(t, 1010, "A"), lyr(t, 1020, true, "A", "a1"),
		kg(t, 1600, "playing", "HA2"), lyr(t, 1650, true, "A", "a1"),
		kg(t, 1700, "playing", "HB"), siu(t, 1710, "B"), lyr(t, 1720, true, "B", "b1"),
	)
	wantRuns(t, rep, "A:- B:-")
	for i, want := range []struct {
		same        bool
		start, song int64
	}{{true, 1010, 1000}, {false, 1710, 1700}} {
		if s := rep.spans[i]; s.sameTitle != want.same || s.start.Mono != want.start || s.song == nil || s.song.Mono != want.song || len(s.undecided) != 0 {
			t.Fatalf("第 %d 个区间不符：%+v", i+1, s)
		}
	}
	if len(rep.orphans) != 0 {
		t.Fatalf("不应有单列的变化：%v", rep.orphans)
	}

	rep = checkOf(t,
		kg(t, 0, "playing", "HA"), siu(t, 10, "A"), lyr(t, 20, true, "A", "a1"),
		kg(t, 900, "playing", "HA"), kg(t, 1000, "playing", "HA2"), siu(t, 1010, "A"), lyr(t, 1020, true, "A", "a1"),
		kg(t, 1200, "playing", "HA2"), kg(t, 1300, "playing", "HB"), siu(t, 1310, "B"), lyr(t, 1320, true, "B", "b1"),
	)
	wantRuns(t, rep, "A:- B:-")
	if s := rep.spans[0]; !s.sameTitle || s.start.Mono != 1010 || rep.spans[1].start.Mono != 1310 || len(rep.orphans) != 0 {
		t.Fatalf("相距不足窗口的同名与换 title 都应计：%+v orphans=%v", s, rep.orphans)
	}
	for _, s := range rep.spans {
		if len(s.undecided) != 1 || !strings.Contains(s.undecided[0], "2 次") {
			t.Fatalf("窗口内两次变化应标无法判定：%+v", s)
		}
	}
}

// 首行超过 maxRawBytes 的歌词：有指纹时照样检出错推；无指纹时原文前缀里没有一行完整 text，该条与所在区间标无法判定。
//
// 变异自证（2026-12-01）：删去「无指纹且前缀中没有一行完整 text」的判定（不标无法判定）时第二例变红；有指纹时也
// 要求前缀中有完整行时第一例变红；还原后转绿。
func TestCheckLongFirstLine(t *testing.T) {
	long := strings.Repeat("长", 2000)
	song := func(fp bool) *switchReport {
		return checkOf(t,
			kg(t, 0, "playing", "HA"), siu(t, 10, "A"), lyr(t, 20, fp, "A", long, "a2"),
			kg(t, 1000, "playing", "HB"), lyr(t, 1000, fp, "B", long, "a2"), siu(t, 1010, "B"), lyr(t, 1150, fp, "B", "b1"),
		)
	}
	rep := song(true)
	wantRuns(t, rep, "B:1000/150/#0")
	if len(rep.spans[0].undecided) != 0 {
		t.Fatalf("有指纹时应可判定：%v", rep.spans[0].undecided)
	}
	rep = song(false)
	wantRuns(t, rep, "B:-")
	if u := rep.spans[0].undecided; len(u) != 1 || !strings.Contains(u[0], "没有一行完整") {
		t.Fatalf("无指纹时应标无法判定：%v", u)
	}
}

// 无指纹的旧录制，原文截断落在某行的逐字词里而该行的 text 已完整：取到该行的 text。首行如此时照样可判定、检出错推；
// 第二行如此而两份歌词的第二行不同（第一行相同、count 相同）时比到第二行，不误记错推。
//
// 变异自证（2026-12-01）：prefixLines 改回按整个行对象解码（行对象读不完整即止）时构造自检与两例都变红（第一例该区间
// 标无法判定，第二例只比第一行而误记错推）；还原后转绿。
func TestCheckPrefixTextBeforeWords(t *testing.T) {
	if n, lines, ok := prefixLines(parseEvent(alMsgWords(t, "B", 1, "同1", "乙", "b3")).Raw); !ok || n != 3 || !slices.Equal(lines, []string{"同1", "乙"}) {
		t.Fatalf("应取到截断所在行的 text：count=%d lines=%q", n, lines)
	}
	rep := checkOf(t,
		kg(t, 0, "playing", "HA"), siu(t, 10, "A"), lyrMsg(t, 20, false, alMsgWords(t, "A", 0, "a1", "a2")),
		kg(t, 1000, "playing", "HB"), siu(t, 1010, "B"), lyrMsg(t, 1100, false, alMsgWords(t, "B", 0, "a1", "a2")),
		lyr(t, 1250, false, "B", "b1"),
	)
	wantRuns(t, rep, "B:1100/150/#0")
	if u := rep.spans[0].undecided; len(u) != 0 {
		t.Fatalf("首行 text 完整时应可判定：%v", u)
	}
	rep = checkOf(t,
		kg(t, 0, "playing", "HA"), siu(t, 10, "A"), lyrMsg(t, 20, false, alMsgWords(t, "A", 1, "同1", "甲", "a3")),
		kg(t, 1000, "playing", "HB"), siu(t, 1010, "B"), lyrMsg(t, 1100, false, alMsgWords(t, "B", 1, "同1", "乙", "b3")),
	)
	wantRuns(t, rep, "B:-")
}

// 纯音乐提示超过 maxRawBytes：录制端在截断之前为 index -1 的提示记下 SHA-256 与字节数，核对端以它作 count 为 0 的
// all_lyrics 的内容，照样检出错推；两份提示前 maxRawBytes 字节相同而后文不同时不误记。无提示指纹（旧录制）时提示已截断，
// 该条与所在区间标无法判定。
//
// 变异自证（2026-12-01）：contentOf 不用提示指纹（只比落盘的提示原文）时第一例变红（标无法判定、无错推）；录制端改为
// 对截断后的 text 算提示指纹时第二例变红（误记错推）；还原后转绿。
func TestCheckLongPureMusicHint(t *testing.T) {
	long := strings.Repeat("提", 2000)
	song := func(fp bool, hint string) *switchReport {
		return checkOf(t,
			kg(t, 0, "playing", "HA"), siu(t, 10, "A"), lyr(t, 20, fp, "A"), luHint(t, 20, fp, long+"1"),
			kg(t, 1000, "playing", "HB"), siu(t, 1010, "B"), lyr(t, 1100, fp, "B"), luHint(t, 1100, fp, hint),
			lyr(t, 1250, fp, "B", "b1"),
		)
	}
	rep := song(true, long+"1")
	wantRuns(t, rep, "B:1100/150/#0")
	if s := rep.spans[0]; len(s.undecided) != 0 || !s.runs[0].hint || rep.withFP != rep.lyricsN {
		t.Fatalf("有提示指纹时应可判定并按纯音乐提示记错推：%+v withFP=%d lyrics=%d", s, rep.withFP, rep.lyricsN)
	}
	wantRuns(t, song(true, long+"2"), "B:-")
	rep = song(false, long+"1")
	wantRuns(t, rep, "B:-")
	if u := rep.spans[0].undecided; len(u) != 1 || !strings.Contains(u[0], "被截断") {
		t.Fatalf("无提示指纹时应标无法判定：%v", u)
	}
}

// 区间内先后错推两种历史内容：A、C 区间的歌词 a1、c1 先后在 B 区间推出，再推正确的 b1。a1 持续到 c1、c1 持续到 b1，
// 各记一次，各列入待核对。反例：连续两条内容相同的错推只记一次（TestCheckWrongBeforeSongInfo）。
//
// 变异自证（2026-12-01）：已有错推时不比内容、照旧沿用该段时本用例变红（只得一段、来源 #0、持续 200 ms）；还原后转绿。
func TestCheckWrongRunContentChange(t *testing.T) {
	rep := checkOf(t,
		kg(t, 0, "playing", "HA"), siu(t, 10, "A"), lyr(t, 20, true, "A", "a1"),
		kg(t, 1000, "playing", "HC"), siu(t, 1010, "C"), lyr(t, 1020, true, "C", "c1"),
		kg(t, 2900, "playing", "HC"), kg(t, 2990, "playing", "HB"), siu(t, 2995, "B"),
		lyr(t, 3000, true, "B", "a1"), lyr(t, 3100, true, "B", "c1"), lyr(t, 3200, true, "B", "b1"),
	)
	wantRuns(t, rep, "C:- B:3000/100/#0 B:3100/100/#1")
	if r := rep.spans[1].runs; r[0].corrected || !r[0].next || !r[1].corrected || r[1].next {
		t.Fatalf("前一段应转为另一错推、后一段应已更正：%+v", r)
	}
	var b strings.Builder
	writeCheck(&b, rep, "")
	out := b.String()
	for _, want := range []string{
		"错推 2 次（涉及 1 次换歌",
		"内容同 #0 «A»，持续 100 ms，其后转为另一错推",
		"内容同 #1 «C»，持续 100 ms，区间内已更正",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("输出缺少 %q", want)
		}
	}
	if t.Failed() {
		t.Log(out)
	}
}

// 两份歌词前缀相同而后文不同：有指纹时不误记；无指纹时原文前缀里完整的各行都相同、count 相同，记为错推（候选证据）。
// 反例：无指纹而 count 不同的不记。
//
// 变异自证（2026-12-01）：有指纹时仍按前缀比对时第一例变红；前缀比对不看 count 时反例变红；还原后转绿。
func TestCheckSamePrefix(t *testing.T) {
	common := strings.Repeat("同", 300)
	a := []string{common + "1", common + "2", common + "3", common + "4", "上一首结尾"}
	b := []string{common + "1", common + "2", common + "3", common + "4", "新歌结尾"}
	// 构造自检：前缀里至少一行完整，第 5 行不完整
	if n, lines, ok := prefixLines(parseEvent(alMsg(t, "B", b...)).Raw); !ok || n != 5 || len(lines) == 0 || len(lines) >= 5 {
		t.Fatalf("构造不符：count=%d 完整行 %d", n, len(lines))
	}
	song := func(fp bool, newLines ...string) *switchReport {
		return checkOf(t,
			kg(t, 0, "playing", "HA"), siu(t, 10, "A"), lyr(t, 20, fp, "A", a...),
			kg(t, 1000, "playing", "HB"), siu(t, 1010, "B"), lyr(t, 1100, fp, "B", newLines...),
		)
	}
	wantRuns(t, song(true, b...), "B:-")
	wantRuns(t, song(false, b...), "B:1100/0/#0")
	wantRuns(t, song(false, append(b, "多一行")...), "B:-")
}

// 关联不上：起点前后 500 ms 内没有标识变化，或有两次以上，区间标无法判定、不计入通过样本；录制开始后的第一段只作
// 基准，不算换歌。
//
// 变异自证（2026-12-01）：窗口内两次以上变化时取其一照常关联时第二例变红；第一段也计为换歌时区间数断言变红；还原后转绿。
func TestCheckUnassociated(t *testing.T) {
	rep := checkOf(t,
		kg(t, 0, "playing", "HA"), siu(t, 10, "A"), lyr(t, 20, true, "A", "a1"),
		siu(t, 1000, "B"), lyr(t, 1010, true, "B", "a1"),
	)
	if len(rep.spans) != 1 || rep.base == nil || rep.base.title != "A" || len(rep.spans[0].undecided) != 1 || !strings.Contains(rep.spans[0].undecided[0], "没有") {
		t.Fatalf("没有变化应标无法判定：%+v", rep.spans)
	}
	rep = checkOf(t,
		kg(t, 0, "playing", "HA"), siu(t, 10, "A"), lyr(t, 20, true, "A", "a1"),
		kg(t, 900, "playing", "HB"), siu(t, 1000, "C"), kg(t, 1100, "playing", "HC"), lyr(t, 1110, true, "C", "c1"),
	)
	if len(rep.spans) != 1 || len(rep.spans[0].undecided) != 1 || !strings.Contains(rep.spans[0].undecided[0], "2 次") || rep.spans[0].song != nil {
		t.Fatalf("两次变化应标无法判定：%+v", rep.spans[0])
	}
}

// 上一首的 lyric_update：index >= 0 且落在本区间第一条 all_lyrics 之前，或其前最近一条 all_lyrics 是错推，各记一次。
// 反例：正确歌词之后的、index -1 的、落在上一区间（宣告之前）的都不计。
//
// 变异自证（2026-12-01）：只认第一条 all_lyrics 之前的时本用例变红（少记错推之后的一条）；不排除 index -1 时变红；
// 还原后转绿。
func TestCheckStaleLyricUpdate(t *testing.T) {
	rep := checkOf(t,
		kg(t, 0, "playing", "HA"), siu(t, 10, "A"), lyr(t, 20, true, "A", "a1"), lu(t, 30, 0, "a1"),
		kg(t, 990, "playing", "HB"), lu(t, 995, 0, "a1"),
		siu(t, 1000, "B"), lu(t, 1015, -1, ""), lu(t, 1020, 0, "a1"),
		lyr(t, 1100, true, "B", "a1"), lu(t, 1110, 0, "a1"),
		lyr(t, 1300, true, "B", "b1"), lu(t, 1310, 0, "b1"), lu(t, 1320, -1, ""),
	)
	var got []int64
	for _, r := range rep.spans[0].stale {
		got = append(got, r.Mono)
	}
	if fmt.Sprint(got) != "[1020 1110]" {
		t.Fatalf("上一首的 lyric_update 应为 1020、1110：%v", got)
	}
}

// 旧版 kugoustopprobe（#258）的录制：读数在 k 里、事件不带指纹；照样按 k 的 hash 关联（读取出错的读数 hash 为空，
// 不算标识，同 kugoustopprobe 的 parseReading）；全部 all_lyrics 不带指纹时按前缀比对。
//
// 变异自证（2026-12-01）：songOf 不读 k 时本用例变红（区间关联不上）；还原后转绿。
func TestCheckOldFormat(t *testing.T) {
	rep := checkOf(t,
		kgOld(0, "HA", ""), siu(t, 10, "A"), lyr(t, 20, false, "A", "a1"),
		kgOld(900, "", "read: i/o timeout"), kgOld(1000, "HB", ""),
		lyr(t, 1010, false, "B", "a1"), siu(t, 1020, "B"), lyr(t, 1200, false, "B", "b1"),
	)
	wantRuns(t, rep, "B:1010/190/#0")
	if s := rep.spans[0]; len(s.undecided) != 0 || s.song == nil || s.song.Mono != 1000 || rep.withFP != 0 || rep.lyricsN != 3 {
		t.Fatalf("旧格式不符：%+v withFP=%d lyrics=%d", s, rep.withFP, rep.lyricsN)
	}
}

// P95 取最近秩：20 个值时取第 19 小。
//
// 变异自证（2026-12-01）：改为取第 ceil(0.95n)+1 小（不超过最大值）时变红；还原后转绿。
func TestP95(t *testing.T) {
	var v []int64
	for i := int64(20); i >= 1; i-- {
		v = append(v, i)
	}
	if got := p95(v); got != 19 {
		t.Fatalf("P95 得 %d，期望 19", got)
	}
	if got := p95([]int64{-5}); got != -5 {
		t.Fatalf("一个值时 P95 得 %d", got)
	}
}

// -check-switch 的输出：逐区间列出，汇总给出可判定数、无法判定的数量与占比、错推（含纯音乐提示、早于 song_info_update）、
// 上一首的 lyric_update、时延 P95 与屏障超时 Detail 条数；错推列入待核对清单，不自动剔除。
//
// 变异自证（2026-12-01）：汇总不排除无法判定的区间时变红；屏障日志不按子串计数（计全部行）时变红；还原后转绿。
func TestRunCheckSwitch(t *testing.T) {
	dir := t.TempDir()
	jsonl := filepath.Join(dir, "rec.jsonl")
	lines := []string{
		kg(t, 0, "playing", "HA"), siu(t, 10, "A"), lyr(t, 20, true, "A", "a1"),
		kg(t, 1000, "playing", "HB"), lyr(t, 1000, true, "B", "a1"), lu(t, 1005, 0, "a1"), siu(t, 1010, "B"), lyr(t, 1150, true, "B", "b1"),
		siu(t, 2000, "C"), lyr(t, 2010, true, "C", "b1"), // 无法判定（没有标识变化）且内容同 B
		kg(t, 3000, "playing", "HD"), siu(t, 3010, "D"), lyr(t, 3100, true, "D", "d1"),
	}
	if err := os.WriteFile(jsonl, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(dir, "pc.log")
	if err := os.WriteFile(log, []byte("a\nbarrier timeout x\nb\nbarrier timeout y\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	if err := runCheckSwitch(jsonl, log, "barrier timeout", &b); err != nil {
		t.Fatal(err)
	}
	out := b.String()
	for _, want := range []string{
		"内容按歌词指纹",
		"换歌 3 次：可判定 2，无法判定 1（33.3%）",
		"错推 1 次（涉及 1 次换歌；其中纯音乐提示 0 次，早于 song_info_update 1 次）",
		"上一首的 lyric_update 1 条（涉及 1 次换歌）",
		"首条歌词时延 P95 150 ms（2 次，",
		"无法判定的区间中另见错推 1 次、上一首的 lyric_update 0 条（不计入）",
		"屏障超时 Detail 2 条",
		"待核对",
		"#1 ", "内容同 #0 «A»",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("输出缺少 %q", want)
		}
	}
	if t.Failed() {
		t.Log(out)
	}
	b.Reset()
	if err := runCheckSwitch(jsonl, "", "", &b); err != nil || !strings.Contains(b.String(), "屏障超时 Detail：未给 PlayerCap 日志") {
		t.Fatalf("未给日志时应注明：%v\n%s", err, b.String())
	}
}
