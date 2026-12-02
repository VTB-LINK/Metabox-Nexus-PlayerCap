//go:build windows

package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
)

// segment 是连续的同键读数（key 三项都不变）。
type segment struct {
	view
	rel         string // Song 相对此前最近一个非空 Song：首 / 同前 / 新；Song 为空时为 空
	first, last record
	firstIdx    int // 首个读数在稳定排序后的记录里的下标：事件按它归段，同毫秒的以落盘先后为准
	firstDetail string
	n           int
	endMono     int64 // 下一段首个读数的时刻；末段为本段末个读数（只用于算持续）
}

func runSummary(path string, out io.Writer) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	recs, err := readRecords(f)
	if err != nil {
		return err
	}
	writeSummary(out, recs)
	return nil
}

func readRecords(r io.Reader) ([]record, error) {
	var recs []record
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64<<10), maxLineBytes)
	for ln := 1; sc.Scan(); ln++ {
		if strings.TrimSpace(sc.Text()) == "" {
			continue
		}
		var rec record
		if err := json.Unmarshal(sc.Bytes(), &rec); err != nil {
			return nil, fmt.Errorf("第 %d 行: %w", ln, err)
		}
		recs = append(recs, rec)
	}
	sort.SliceStable(recs, func(i, j int) bool { return recs[i].Mono < recs[j].Mono })
	return recs, sc.Err()
}

// isReading 报告 r 是不是一条播放器读数（src 为已知播放器名）。
func isReading(r record) bool { return specs[r.Src] != nil }

func segments(recs []record) []segment {
	var segs []segment
	lastSong := ""
	for i, r := range recs {
		if !isReading(r) {
			continue
		}
		v := viewOf(specs[r.Src], r)
		if n := len(segs); n > 0 && segs[n-1].key == v.key {
			segs[n-1].n++
			segs[n-1].last = r
			segs[n-1].Detail = v.Detail
			continue
		}
		rel := "空"
		switch s := v.Song; {
		case s == "":
		case lastSong == "":
			rel = "首"
		case s == lastSong:
			rel = "同前"
		default:
			rel = "新"
		}
		if v.Song != "" {
			lastSong = v.Song
		}
		if n := len(segs); n > 0 {
			segs[n-1].endMono = r.Mono
		}
		segs = append(segs, segment{view: v, rel: rel, first: r, last: r, firstIdx: i, firstDetail: v.Detail, n: 1})
	}
	if n := len(segs); n > 0 {
		segs[n-1].endMono = segs[n-1].last.Mono
	}
	return segs
}

func writeSummary(w io.Writer, recs []record) {
	segs := segments(recs)
	next := 0 // 下一个待列出的记录
	// flush 列出下标早于 until 的事件、meta 与读数标记。
	flush := func(until int) {
		for ; next < until; next++ {
			r := recs[next]
			switch {
			case !isReading(r):
				fmt.Fprintf(w, "      %s  %s\n", clock(r.T), eventLine(r))
			default:
				if m := viewOf(specs[r.Src], r).Mark; m != "" {
					fmt.Fprintf(w, "      %s  ※ %s\n", clock(r.T), m)
				}
			}
		}
	}
	fmt.Fprintf(w, "读数 %d 段（持续按到下一段首个读数计；song 标注相对此前最近的非空 song）\n", len(segs))
	if len(segs) > 0 && segs[0].firstIdx > 0 {
		fmt.Fprintln(w, "（首个读数之前）")
		flush(segs[0].firstIdx)
	}
	for i, s := range segs {
		nosong := ""
		if s.NoSong {
			nosong = "  [没有歌]"
		}
		detail := s.firstDetail
		if s.Detail != s.firstDetail {
			detail += "  →  " + s.Detail
		}
		fmt.Fprintf(w, "#%d  %s → %s  持续 %d ms  读数 %d  state=%s  song=%s(%s)%s  %s\n",
			i+1, clock(s.first.T), clock(s.last.T), s.endMono-s.first.Mono, s.n, s.State, songShort(s.Song), s.rel, nosong, detail)
		if i+1 < len(segs) {
			flush(segs[i+1].firstIdx)
		} else {
			flush(len(recs))
		}
	}
	if len(segs) == 0 {
		flush(len(recs))
	}
}
