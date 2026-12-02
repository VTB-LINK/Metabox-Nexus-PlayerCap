//go:build windows

package main

// -check-switch：#260 换歌区间核对，判据见 doc/design/kugou-250-251-design.md §9 第 5 条。只读 JSONL（也读旧版
// kugoustopprobe 的录制，其读数在 k 里），与 -summary 同一行长上限。
//
//   - 区间：以 PlayerCap 的 WS 宣告划分。第一条带新 title 的 song_info_update 或 all_lyrics（取先到者）起一个区间，
//     到下一个区间起点止；lyric_update 不带 title，按到达先后归入区间。录制开始后的第一段只作比对基准。
//   - 关联：区间起点前后各 switchWindow 内须恰有一次歌曲标识（酷狗为 hash）变为另一非空值的读数，以它确认换歌并
//     取得新标识；没有或两次以上的区间标「无法判定」，不计入通过样本。
//   - 同名换歌：标识变化之前最近一个读数之后的第一条宣告为其起点。该宣告不是换 title 的区间起点，且变化前的标识属于
//     所在区间（所在区间为基准段，或上一次标识变化的起点不早于所在区间起点，或变化前的标识即所在区间关联到的标识）
//     的，按同名换歌另起区间，与其他区间一样按窗口关联；变化落在基准段或其他区间起点的窗口内照样另起。否则（如所在
//     区间迟到的换 title 读数、宣告之后超过窗口才读到的变化）不另起区间，不在任何区间起点窗口内的单列。已由换 title
//     的区间关联的变化也不另起（如换 title 之前旧歌重发了宣告，其后读到的新标识已属该区间）。
//   - 内容：有指纹比 SHA-256 与行数；没有指纹的（旧录制）比 count 与原文前缀中两边都完整的各行 text（至少 1 行），
//     只作候选证据。count 为 0 时比其后 index -1 的 lyric_update 的提示（非空）：有提示指纹比其 SHA-256 与字节数，
//     否则比落盘的提示原文；count 为 0 且无提示的空歌词不参与比对。没有指纹且前缀中没有一行完整 text 的，该条与
//     所在区间标「无法判定」。
//   - 错推：区间内任一条 all_lyrics 的内容与此前某个 title 不同的区间中出现过的内容相同。登记为某区间的内容只取
//     未记为错推的，否则 A -> B -> A 切回时 B 区间里错推的 A 歌词会被当作 B 的。同一区间内连续且内容相同的多条只记
//     一次，持续到区间内下一条内容不同的 all_lyrics（或区间终点）；下一条若也是错推，另记一次。title 不同而内容
//     相同的全部列入待核对，不自动剔除。
//   - 上一首的 lyric_update：index >= 0，落在本区间第一条 all_lyrics 之前，或其前最近一条 all_lyrics 已记为错推。
//   - 时延：自关联到的标识变化读数到区间内首条非空且不是错推的 all_lyrics；歌词早于读数时为负。

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// switchWindow 是区间起点与标识变化读数关联的窗口（毫秒，起点前后各一个）。
const switchWindow = 500

type switchReport struct {
	withFP, lyricsN int      // 内容按指纹确定的 all_lyrics 条数、all_lyrics 总条数
	base            *span    // 录制开始后的第一段，只作比对基准
	spans           []*span  // 换歌区间
	orphans         []record // 未对应 WS 宣告、不另起区间的标识变化读数
}

// span 是一个区间：自 start（下标 startIdx）到下一个区间起点（下标 endIdx，不含）。
type span struct {
	no               int // 0 为基准段，换歌区间自 1 起
	start            record
	startIdx, endIdx int
	title            string
	sameTitle        bool     // 同名换歌（以标识变化定起点）
	song             *record  // 关联到的标识变化读数；关联不上为 nil
	undecided        []string // 无法判定的原因；空为可判定
	runs             []wrongRun
	stale            []record // 上一首的 lyric_update
	latency          *int64   // 自 song 到首条非空且不是错推的 all_lyrics，毫秒
	notes            []string // 逐条列出的 all_lyrics 与上一首的 lyric_update
}

// wrongRun 是区间内连续的一段错推。
type wrongRun struct {
	first     record
	c         content // 错推的内容
	from      *span   // 内容来自哪个区间
	dur       int64   // 毫秒
	hint      bool    // 错推的内容是纯音乐提示
	beforeSIU bool    // 早于本区间的 song_info_update
	corrected bool    // 区间内其后有不是错推的 all_lyrics 结束本段
	next      bool    // 区间内其后转为内容不同的另一段错推
	note      int     // 首条在 notes 中的下标
}

// content 是一条 all_lyrics 的内容。
type content struct {
	fp    string   // 指纹：SHA-256 与行数，纯音乐为其后提示的 SHA-256 与字节数；没有指纹为空
	count int      // 行数
	lines []string // 原文前缀中完整的各行 text
	hint  string   // count 为 0 时其后 index -1 的 lyric_update 的 text（落盘的，可能已截断）
	bad   string   // 无法判定的原因
}

func (c content) empty() bool { return c.bad == "" && c.count == 0 && c.hint == "" }

func sameContent(a, b content) bool {
	switch {
	case a.bad != "" || b.bad != "" || a.empty() || b.empty() || a.count != b.count:
		return false
	case a.fp != "" && b.fp != "":
		return a.fp == b.fp
	case a.count == 0:
		return a.hint == b.hint
	}
	n := min(len(a.lines), len(b.lines))
	return n > 0 && slices.Equal(a.lines[:n], b.lines[:n])
}

// prefixLines 从 all_lyrics 原文（可能已截断）取 count 与完整的各行 text：逐个读 lyrics 中行对象的顶层键，index 与
// text 都已完整读到即取该行的 text，其后的字段（逐字词、翻译、音译）被截断也不影响；逐字词里的 text 不取。ok 为假：
// 原文中找不到 count 或 lyrics。JSON 字符串值里的引号必经转义，按字面找键不会落进字符串值。
func prefixLines(raw string) (count int, lines []string, ok bool) {
	i := strings.Index(raw, `"lyrics":[`)
	if i < 0 {
		return 0, nil, false
	}
	j := strings.LastIndex(raw[:i], `"count":`)
	if j < 0 {
		return 0, nil, false
	}
	d := raw[j+len(`"count":`) : i]
	if k := strings.IndexFunc(d, func(r rune) bool { return r < '0' || r > '9' }); k >= 0 {
		d = d[:k]
	}
	count, err := strconv.Atoi(d)
	if err != nil {
		return 0, nil, false
	}
	dec := json.NewDecoder(strings.NewReader(raw[i+len(`"lyrics":`):]))
	if _, err := dec.Token(); err != nil {
		return count, nil, true
	}
	for dec.More() {
		if t, err := dec.Token(); err != nil || t != json.Delim('{') {
			break
		}
		var text *string
		index, err := false, error(nil)
		for err == nil && dec.More() {
			var k json.Token
			if k, err = dec.Token(); err != nil {
				break
			}
			switch k {
			case "index":
				var n int
				err = dec.Decode(&n)
				index = err == nil
			case "text":
				var s string
				if err = dec.Decode(&s); err == nil {
					text = &s
				}
			default:
				var v json.RawMessage
				err = dec.Decode(&v)
			}
		}
		if !index || text == nil { // 截断落在本行的 index 或 text 读完之前即止
			break
		}
		lines = append(lines, *text)
		if err != nil {
			break
		}
		if _, err := dec.Token(); err != nil { // 行对象的 }
			break
		}
	}
	return count, lines, true
}

// contentOf 取 recs[i]（all_lyrics）的内容；count 为 0 时提示取其后第一条 lyric_update（早于下一条 all_lyrics），
// 它的 index 为 -1 才算。count 为 0 时 all_lyrics 自身的指纹（早先的录制记为空串的指纹）不作内容。
func contentOf(recs []record, i int) content {
	e := recs[i].E
	n, lines, ok := prefixLines(e.Raw)
	c := content{lines: lines}
	switch {
	case e.LyricsSHA256 != "" && e.LyricsLines > 0:
		c.fp, c.count = e.LyricsSHA256+"/"+strconv.Itoa(e.LyricsLines), e.LyricsLines
	case !ok:
		c.bad = "原文中找不到 count 与 lyrics"
		return c
	case n > 0 && len(lines) == 0:
		c.bad = "无指纹且原文前缀中没有一行完整的 text"
		return c
	default:
		c.count = n
	}
	if c.count > 0 {
		return c
	}
	for _, r := range recs[i+1:] { // 跳过读数与其他事件，遇到下一条 all_lyrics 或第一条 lyric_update 即止
		switch {
		case r.E == nil:
			continue
		case r.E.Type == "all_lyrics":
		case r.E.Type != "lyric_update":
			continue
		case r.E.Index == nil || *r.E.Index != -1:
		case r.E.HintSHA256 != "":
			c.fp, c.hint = r.E.HintSHA256+"/"+strconv.Itoa(r.E.HintBytes), r.E.Text
		case slices.Contains(r.E.Trunc, "text"):
			c.bad = fmt.Sprintf("纯音乐提示超过 %d 字节被截断", maxRawBytes)
		default:
			c.hint = r.E.Text
		}
		break
	}
	return c
}

// songOf 取一条读数的歌曲标识：旧版 kugoustopprobe 的读数在 k 里，取其 hash（读取出错时为空，同其 parseReading）；
// 其余按该家的 view。
func songOf(r record) string {
	if len(r.K) > 0 {
		var k struct {
			Hash string `json:"hash"`
		}
		if json.Unmarshal(r.K, &k) != nil {
			return ""
		}
		return k.Hash
	}
	return viewOf(specs[r.Src], r).Song
}

// announced 返回宣告（song_info_update 或 all_lyrics）的 title；不是宣告时为空串。
func announced(r record) string {
	if r.E != nil && (r.E.Type == "song_info_update" || r.E.Type == "all_lyrics") {
		return r.E.Title
	}
	return ""
}

func checkSwitches(recs []record) *switchReport {
	rep := &switchReport{}
	type change struct {
		idx, prev int    // 变化读数与其前最近一个读数的下标
		old       string // 变化前的标识
	}
	var changes []change
	last, prev := "", -1
	for i, r := range recs {
		if !isReading(r) {
			continue
		}
		if s := songOf(r); s != "" {
			if last != "" && s != last {
				changes = append(changes, change{i, prev, last})
			}
			last = s
		}
		prev = i
	}
	within := func(idx int) []change {
		var out []change
		for _, c := range changes {
			if d := recs[c.idx].Mono - recs[idx].Mono; -switchWindow <= d && d <= switchWindow {
				out = append(out, c)
			}
		}
		return out
	}

	var spans []*span
	for i, r := range recs {
		if t := announced(r); t != "" && (len(spans) == 0 || t != spans[len(spans)-1].title) {
			spans = append(spans, &span{startIdx: i, title: t})
		}
	}
	if len(spans) == 0 {
		return rep
	}
	consumed := map[int]bool{}
	for _, s := range spans {
		for _, c := range within(s.startIdx) {
			consumed[c.idx] = true
		}
	}
	associate := func(s *span) {
		switch cs := within(s.startIdx); len(cs) {
		case 1:
			s.song = &recs[cs[0].idx]
		case 0:
			s.undecided = append(s.undecided, fmt.Sprintf("起点前后 %d ms 内没有歌曲标识变化", switchWindow))
		default:
			s.undecided = append(s.undecided, fmt.Sprintf("起点前后 %d ms 内歌曲标识变化 %d 次", switchWindow, len(cs)))
		}
	}
	claimed := map[*record]bool{} // 已由换 title 的区间关联的标识变化读数
	for _, s := range spans[1:] {
		associate(s)
		if s.song != nil {
			claimed[s.song] = true
		}
	}
	lastJ := -1 // 上一次变化的起点
	for _, c := range changes {
		j := slices.IndexFunc(recs[c.prev+1:], func(r record) bool { return announced(r) != "" })
		k := 0
		if j >= 0 {
			j += c.prev + 1
			k = sort.Search(len(spans), func(k int) bool { return spans[k].startIdx > j }) - 1
		}
		// 变化前的标识属于所在区间：所在区间为基准段，或上一次变化的起点不早于所在区间起点，或它即所在区间关联到的标识
		owned := k == 0 || lastJ >= spans[k].startIdx || spans[k].song != nil && songOf(*spans[k].song) == c.old
		lastJ = j
		// 已由换 title 的区间关联的变化不另起：其起点可能是换 title 之前旧歌重发的宣告，另起即把一次换歌计两次
		if j < 0 || spans[k].startIdx == j || !owned || claimed[&recs[c.idx]] {
			if !consumed[c.idx] { // 在某个区间起点的窗口内的，已由该区间关联
				rep.orphans = append(rep.orphans, recs[c.idx])
			}
			continue
		}
		s := &span{startIdx: j, title: spans[k].title, sameTitle: true}
		associate(s)
		spans = slices.Insert(spans, k+1, s)
	}
	for k, s := range spans {
		s.no, s.start, s.endIdx = k, recs[s.startIdx], len(recs)
		if k+1 < len(spans) {
			s.endIdx = spans[k+1].startIdx
		}
	}
	rep.base, rep.spans = spans[0], spans[1:]

	type seenContent struct {
		title string
		c     content
		from  *span
	}
	var seen []seenContent
	for _, s := range spans {
		sawSIU, haveLyrics, lastWrong := false, false, false
		var run *wrongRun
		closeRun := func(at int64, corrected bool) {
			if run == nil {
				return
			}
			run.dur, run.corrected = at-run.first.Mono, corrected
			tail := "，至区间终点未更正"
			switch {
			case corrected:
				tail = "，区间内已更正"
			case run.next:
				tail = "，其后转为另一错推"
			}
			if run.beforeSIU {
				tail = "，早于 song_info_update" + tail
			}
			s.notes[run.note] += fmt.Sprintf("，持续 %d ms%s", run.dur, tail)
			s.runs = append(s.runs, *run)
			run = nil
		}
		for i := s.startIdx; i < s.endIdx; i++ {
			r := recs[i]
			if r.E == nil {
				continue
			}
			switch r.E.Type {
			case "song_info_update":
				sawSIU = true
			case "lyric_update":
				if s.no > 0 && r.E.Index != nil && *r.E.Index >= 0 && (!haveLyrics || lastWrong) {
					s.stale = append(s.stale, r)
					s.notes = append(s.notes, fmt.Sprintf("%s  lyric_update #%d  上一首", clock(r.T), *r.E.Index))
				}
			case "all_lyrics":
				rep.lyricsN++
				haveLyrics = true
				c := contentOf(recs, i)
				if c.fp != "" {
					rep.withFP++
				}
				var from *span
				for _, v := range seen {
					if v.title != s.title && sameContent(v.c, c) {
						from = v.from
						break
					}
				}
				note := clock(r.T) + "  all_lyrics " + describe(c)
				if from != nil {
					note += fmt.Sprintf("  错推：内容同 #%d «%s»", from.no, from.title)
					if run != nil && !sameContent(run.c, c) {
						run.next = true
						closeRun(r.Mono, false)
					}
					if run == nil {
						run = &wrongRun{first: r, c: c, from: from, hint: c.count == 0, beforeSIU: !sawSIU, note: len(s.notes)}
					}
				} else {
					closeRun(r.Mono, true)
					switch reason := "all_lyrics " + c.bad; {
					case c.bad != "":
						if !slices.Contains(s.undecided, reason) {
							s.undecided = append(s.undecided, reason)
						}
					case !c.empty():
						seen = append(seen, seenContent{s.title, c, s})
						if s.latency == nil && s.song != nil {
							d := r.Mono - s.song.Mono
							s.latency = &d
						}
					}
				}
				lastWrong = from != nil
				s.notes = append(s.notes, note)
			}
		}
		end := recs[len(recs)-1].Mono
		if s.endIdx < len(recs) {
			end = recs[s.endIdx].Mono
		}
		closeRun(end, false)
	}
	return rep
}

func describe(c content) string {
	switch {
	case c.bad != "":
		return "无法判定（" + c.bad + "）"
	case c.count > 0:
		return strconv.Itoa(c.count) + " 行"
	case c.hint != "":
		return "0 行，提示「" + c.hint + "」"
	}
	return "0 行，无提示"
}

// p95 取最近秩的第 95 百分位：升序第 ceil(0.95n) 个。v 非空。
func p95(v []int64) int64 {
	s := slices.Sorted(slices.Values(v))
	return s[(len(s)*95+99)/100-1]
}

func runCheckSwitch(path, logPath, match string, out io.Writer) error {
	if (logPath == "") != (match == "") {
		return errors.New("-barrier-log 与 -barrier-match 须同时给出")
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	recs, err := readRecords(f)
	if err != nil {
		return err
	}
	barrier := "屏障超时 Detail：未给 PlayerCap 日志（-barrier-log），未计"
	if logPath != "" {
		n, hits, err := countLines(logPath, match)
		if err != nil {
			return err
		}
		barrier = fmt.Sprintf("屏障超时 Detail %d 条（%s 共 %d 行中含「%s」的行）", hits, logPath, n, match)
	}
	writeCheck(out, checkSwitches(recs), barrier)
	return nil
}

// countLines 数文件的行数与其中含 match 的行数，行长上限同 JSONL。
func countLines(path, match string) (n, hits int, err error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, 0, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), maxLineBytes)
	for sc.Scan() {
		n++
		if strings.Contains(sc.Text(), match) {
			hits++
		}
	}
	return n, hits, sc.Err()
}

func writeCheck(w io.Writer, rep *switchReport, barrier string) {
	if rep.withFP == rep.lyricsN {
		fmt.Fprintf(w, "内容按歌词指纹（SHA-256 与行数）比对；all_lyrics %d 条\n", rep.lyricsN)
	} else {
		fmt.Fprintf(w, "内容按原文前缀比对（all_lyrics %d 条，带指纹 %d 条）：不带指纹的结论只作候选证据\n", rep.lyricsN, rep.withFP)
	}
	if rep.base == nil {
		fmt.Fprintln(w, "没有带 title 的 song_info_update 或 all_lyrics")
		fmt.Fprintln(w, barrier)
		return
	}
	for _, s := range append([]*span{rep.base}, rep.spans...) {
		head := fmt.Sprintf("#%d  %s  «%s»", s.no, clock(s.start.T), s.title)
		if s.no == 0 {
			head += "  基准段，只作比对"
		}
		if s.sameTitle {
			head += "  同名换歌"
		}
		if s.song != nil {
			head += fmt.Sprintf("  新标识 %s 读到于起点 %+d ms", songShort(songOf(*s.song)), s.song.Mono-s.start.Mono)
		}
		if len(s.undecided) > 0 {
			head += "  无法判定：" + strings.Join(s.undecided, "；")
		}
		fmt.Fprintln(w, head)
		for _, n := range s.notes {
			fmt.Fprintln(w, "      "+n)
		}
		if s.latency != nil {
			fmt.Fprintf(w, "      首条歌词时延 %d ms\n", *s.latency)
		}
	}
	if len(rep.orphans) > 0 {
		fmt.Fprintf(w, "未对应 WS 宣告的歌曲标识变化 %d 次（不另起区间）：\n", len(rep.orphans))
		for _, r := range rep.orphans {
			fmt.Fprintf(w, "      %s  %s\n", clock(r.T), songShort(songOf(r)))
		}
	}

	var ok, runs, runSpans, hints, before, stale, staleSpans, xRuns, xStale int
	var lats []int64
	var todo []string
	for _, s := range rep.spans {
		for _, r := range s.runs {
			state := fmt.Sprintf("持续 %d ms，区间内已更正", r.dur)
			switch {
			case r.next:
				state = fmt.Sprintf("持续 %d ms，其后转为另一错推", r.dur)
			case !r.corrected:
				state = fmt.Sprintf("至区间终点 %d ms 未更正", r.dur)
			}
			if len(s.undecided) > 0 {
				state += "（该区间无法判定，不计入）"
			}
			todo = append(todo, fmt.Sprintf("  #%d  %s  «%s»  内容同 #%d «%s»，%s", s.no, clock(r.first.T), s.title, r.from.no, r.from.title, state))
		}
		if len(s.undecided) > 0 {
			xRuns, xStale = xRuns+len(s.runs), xStale+len(s.stale)
			continue
		}
		ok++
		runs, stale = runs+len(s.runs), stale+len(s.stale)
		if len(s.runs) > 0 {
			runSpans++
		}
		if len(s.stale) > 0 {
			staleSpans++
		}
		for _, r := range s.runs {
			if r.hint {
				hints++
			}
			if r.beforeSIU {
				before++
			}
		}
		if s.latency != nil {
			lats = append(lats, *s.latency)
		}
	}
	n := len(rep.spans)
	pct := 0.0
	if n > 0 {
		pct = 100 * float64(n-ok) / float64(n)
	}
	fmt.Fprintln(w, "汇总")
	fmt.Fprintf(w, "  换歌 %d 次：可判定 %d，无法判定 %d（%.1f%%）\n", n, ok, n-ok, pct)
	fmt.Fprintf(w, "  错推 %d 次（涉及 %d 次换歌；其中纯音乐提示 %d 次，早于 song_info_update %d 次）\n", runs, runSpans, hints, before)
	fmt.Fprintf(w, "  上一首的 lyric_update %d 条（涉及 %d 次换歌）\n", stale, staleSpans)
	if len(lats) > 0 {
		fmt.Fprintf(w, "  首条歌词时延 P95 %d ms（%d 次，自读到新标识起；未区分在线与本地、缓存歌词）\n", p95(lats), len(lats))
	} else {
		fmt.Fprintln(w, "  首条歌词时延：没有可计的换歌")
	}
	if xRuns+xStale > 0 {
		fmt.Fprintf(w, "  无法判定的区间中另见错推 %d 次、上一首的 lyric_update %d 条（不计入）\n", xRuns, xStale)
	}
	fmt.Fprintln(w, "  "+barrier)
	if len(todo) > 0 {
		fmt.Fprintln(w, "待核对（title 不同而内容相同；剔除须按酷狗当时显示的歌词截图或 PlayerCap 日志的取词结果逐条核对，并写明依据）：")
		for _, t := range todo {
			fmt.Fprintln(w, t)
		}
	}
}
