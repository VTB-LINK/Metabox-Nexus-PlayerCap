package qqmusic

// 本文件只测取词结果落地时的两个判定纯函数（#220，设计 §6.5 第 2、4 步，§7.3 P1、P2）：shouldShowLanded（是否经 showLyrics
// 发出歌词）与 landedNames（落地后的歌名、歌手及是否补发 song_info_update）。

import (
	"testing"

	"Metabox-Nexus-PlayerCap/player"
)

// P1（设计 §6.5 第 4 步、§7.3）：全部 8 种组合。折算无变化且显示非空且时长不变 → 不发；任一条件成立 → 发。
// 反例：读取者已给出关联或本地歌词、在线结果指纹不变（S22）属第一行，不发；纯音乐的在线结果折算无变化，但当前显示为空，
// 仍要发（给出「没有歌词」的结论）。
// 变异自证（隔离副本实测）：shouldShowLanded 恒真（V9），第一例红；去掉 shownEmpty 一项，纯音乐一例红。
func TestShouldShowLanded(t *testing.T) {
	for _, tc := range []struct {
		name                           string
		changed, shownEmpty, durChange bool
		want                           bool
	}{
		{"折算无变化且显示非空且时长不变/不发", false, false, false, false},
		{"折算有变化/发", true, false, false, true},
		{"显示为空而结果也为空的纯音乐/发", false, true, false, true},
		{"时长变了/发", false, false, true, true},
		{"折算有变化且显示为空/发", true, true, false, true},
		{"折算有变化且时长变了/发", true, false, true, true},
		{"显示为空且时长变了/发", false, true, true, true},
		{"三者都成立/发", true, true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := shouldShowLanded(tc.changed, tc.shownEmpty, tc.durChange); got != tc.want {
				t.Fatalf("shouldShowLanded(%v, %v, %v) = %v，期望 %v", tc.changed, tc.shownEmpty, tc.durChange, got, tc.want)
			}
		})
	}
}

// P2（设计 §6.5 第 2 步、§7.3，#229）：歌名、歌手经 backfillNames 取舍，send 为取舍结果与上一次发出的（cur）不同。
// 开关开（默认）时只补宣告时为空的字段，关时以歌词标签为准；标签字段为空时取发起时记下的内存值。
// 反例：开关开、标签写法不同而内存非空，不补发（名字不变时不为它另发事件，songinfo-keep-first 设计 §4.4）；关、标签歌名为空而
// 歌手不同，歌名取内存值而不是空串。
// 变异自证（隔离副本实测）：send 恒真（V10），四个「不发」例红；send 只比歌名，「开/内存歌手为空标签有歌手」与反例红；不经
// backfillNames、以标签值直接经 SupplementField 取舍（标签为空不取内存值），「关/标签为空取内存值」与反例红。
func TestLandedNames(t *testing.T) {
	t.Cleanup(func() { player.SetSongInfoKeepFirst(true) })
	for _, tc := range []struct {
		name                                   string
		keepFirst                              bool
		curName, curSinger                     string
		memName, memSinger, lrcName, lrcSinger string
		wantName, wantSinger                   string
		wantSend                               bool
	}{
		{"开/内存非空标签不同/不发", true,
			"晴天", "周杰伦", "晴天", "周杰伦", "晴天 (Live)", "周杰伦",
			"晴天", "周杰伦", false},
		{"开/内存歌手为空标签有歌手/发", true,
			"A", "", "A", "", "A (Live)", "X",
			"A", "X", true},
		{"关/标签不同/发", false,
			"A", "S", "A", "S", "A (Live)", "X",
			"A (Live)", "X", true},
		{"关/标签与上次发出的相同/不发", false,
			"A", "S", "A", "S", "A", "S",
			"A", "S", false},
		{"开/标签为空取内存值/不发", true,
			"A", "S", "A", "S", "", "",
			"A", "S", false},
		{"关/标签为空取内存值/不发", false,
			"A", "S", "A", "S", "", "",
			"A", "S", false},
		{"反例/关/标签歌名为空而歌手不同/歌名取内存值", false,
			"A", "S", "A", "S", "", "X",
			"A", "X", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			player.SetSongInfoKeepFirst(tc.keepFirst)
			name, singer, send := landedNames(tc.curName, tc.curSinger, tc.memName, tc.memSinger, tc.lrcName, tc.lrcSinger)
			if name != tc.wantName || singer != tc.wantSinger || send != tc.wantSend {
				t.Fatalf("landedNames = (%q, %q, %v)，期望 (%q, %q, %v)", name, singer, send, tc.wantName, tc.wantSinger, tc.wantSend)
			}
		})
	}
}
