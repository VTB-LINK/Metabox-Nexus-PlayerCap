package assoc

// 本文件只测 CheckChainURL 对指针链读出网址的归属核对（#238 设计 §4.3）与 ChainURLMax 常量上限。

import (
	"strings"
	"testing"
)

func TestChainURLMaxAndVerdictsDistinct(t *testing.T) {
	if ChainURLMax != 128 {
		t.Fatalf("ChainURLMax = %d，want 128", ChainURLMax)
	}
	seen := map[ChainVerdict]string{}
	for _, v := range []struct {
		v    ChainVerdict
		name string
	}{
		{ChainOK, "ChainOK"},
		{ChainMismatch, "ChainMismatch"},
		{ChainPending, "ChainPending"},
		{ChainMalformed, "ChainMalformed"},
	} {
		if prev, dup := seen[v.v]; dup {
			t.Fatalf("%s 与 %s 取值相同（%d）", prev, v.name, v.v)
		}
		seen[v.v] = v.name
	}
}

// TestCheckChainURL 覆盖归属核对的四类结果：通过（id/mid 键）、核不上（编号不等及 mid 大小写不同）、核不了（缺对应编号）与格式不合。
func TestCheckChainURL(t *testing.T) {
	const (
		wantID  = uint32(268359544)
		wantMid = "000JptHs40Om4N"
	)
	cases := []struct {
		name    string
		u       string
		songID  uint32
		songMid string
		want    ChainVerdict
	}{
		// 通过：id 键等于 songID，mid 键等于 songMid，各合法 stream* 主机与 https 均接受。
		{"id 键匹配（streamundefined，双编号已知）", "http://streamundefined.qqmusic.qq.com/268359544.wma", wantID, wantMid, ChainOK},
		{"id 键匹配（streamundefined，仅知 songID）", "http://streamundefined.qqmusic.qq.com/268359544.wma", wantID, "", ChainOK},
		{"id 键匹配（stream4）", "http://stream4.qqmusic.qq.com/268359544.wma", wantID, "", ChainOK},
		{"id 键匹配（https stream12）", "https://stream12.qqmusic.qq.com/268359544.wma", wantID, wantMid, ChainOK},
		{"mid 键匹配（stream4，双编号已知）", "http://stream4.qqmusic.qq.com/000JptHs40Om4N.wma", wantID, wantMid, ChainOK},
		{"mid 键匹配（stream12，仅知 songMid）", "http://stream12.qqmusic.qq.com/000JptHs40Om4N.wma", 0, wantMid, ChainOK},
		{"mid 键匹配（https stream4）", "https://stream4.qqmusic.qq.com/000JptHs40Om4N.wma", wantID, wantMid, ChainOK},
		{"mid 键匹配（协议与主机名大写）", "HTTP://STREAM4.QQMUSIC.QQ.COM/000JptHs40Om4N.wma", 0, wantMid, ChainOK},

		// 核不上：对应编号已知但不等；mid 键区分大小写。
		{"id 键不等（双编号已知）", "http://streamundefined.qqmusic.qq.com/999999999.wma", wantID, wantMid, ChainMismatch},
		{"id 键不等（仅知 songID）", "http://streamundefined.qqmusic.qq.com/999999999.wma", wantID, "", ChainMismatch},
		{"id 键为 0 而 songID 非 0", "http://streamundefined.qqmusic.qq.com/0.wma", wantID, wantMid, ChainMismatch},
		{"mid 键内容不同（双编号已知）", "http://stream4.qqmusic.qq.com/000OtherMid001.wma", wantID, wantMid, ChainMismatch},
		{"mid 键内容不同（仅知 songMid）", "http://stream4.qqmusic.qq.com/000OtherMid001.wma", 0, wantMid, ChainMismatch},
		{"mid 键仅大小写不同（全小写）", "http://stream4.qqmusic.qq.com/000jpths40om4n.wma", wantID, wantMid, ChainMismatch},
		{"mid 键仅大小写不同（单字母）", "http://stream4.qqmusic.qq.com/000JptHs40Om4n.wma", 0, wantMid, ChainMismatch},

		// 核不了：对应编号未知（songID == 0 或 songMid == ""）。
		{"id 键但仅知 songMid", "http://streamundefined.qqmusic.qq.com/268359544.wma", 0, wantMid, ChainPending},
		{"id 键但双编号均未知", "http://streamundefined.qqmusic.qq.com/268359544.wma", 0, "", ChainPending},
		{"id 键为 0 且 songID 为 0（不得误判通过）", "http://streamundefined.qqmusic.qq.com/0.wma", 0, wantMid, ChainPending},
		{"mid 键但仅知 songID", "http://stream4.qqmusic.qq.com/000JptHs40Om4N.wma", wantID, "", ChainPending},
		{"mid 键但双编号均未知", "http://stream4.qqmusic.qq.com/000JptHs40Om4N.wma", 0, "", ChainPending},

		// 格式不合：ClassifySongURL 不归为 KindID 或 KindMid。
		{"本地盘符绝对路径", `E:\music\song.flac`, wantID, wantMid, ChainMalformed},
		{"本地 UNC 路径", `\\srv\share\song.flac`, wantID, wantMid, ChainMalformed},
		{"非 wma 后缀（.mp3）", "http://stream4.qqmusic.qq.com/000JptHs40Om4N.mp3", wantID, wantMid, ChainMalformed},
		{"带查询串 ?a=1", "http://stream4.qqmusic.qq.com/000JptHs40Om4N.wma?a=1", wantID, wantMid, ChainMalformed},
		{"带空查询串 ?", "http://stream4.qqmusic.qq.com/000JptHs40Om4N.wma?", wantID, wantMid, ChainMalformed},
		{"带片段 #frag", "http://stream4.qqmusic.qq.com/000JptHs40Om4N.wma#frag", wantID, wantMid, ChainMalformed},
		{"带空片段 #", "http://stream4.qqmusic.qq.com/000JptHs40Om4N.wma#", wantID, wantMid, ChainMalformed},
		{"带显式端口 :80", "http://stream4.qqmusic.qq.com:80/000JptHs40Om4N.wma", wantID, wantMid, ChainMalformed},
		{"带空端口 :", "http://stream4.qqmusic.qq.com:/000JptHs40Om4N.wma", wantID, wantMid, ChainMalformed},
		{"带用户信息 user@", "http://user@stream4.qqmusic.qq.com/000JptHs40Om4N.wma", wantID, wantMid, ChainMalformed},
		{"主机不以 stream 起头", "http://dl.qqmusic.qq.com/000JptHs40Om4N.wma", wantID, wantMid, ChainMalformed},
		{"多一级域名", "http://stream4.sub.qqmusic.qq.com/000JptHs40Om4N.wma", wantID, wantMid, ChainMalformed},
		{"文件名含 U+FFFD", "http://stream4.qqmusic.qq.com/000Jpt\uFFFD.wma", wantID, wantMid, ChainMalformed},
		{"纯数字超出 uint32", "http://streamundefined.qqmusic.qq.com/4294967296.wma", wantID, wantMid, ChainMalformed},
		{"空串", "", wantID, wantMid, ChainMalformed},
		{"带 .wma0=xxx& 尾部参数", "http://stream4.qqmusic.qq.com/000JptHs40Om4N.wma0=" + wantMid + "&", wantID, wantMid, ChainMalformed},
		{"空文件名", "http://stream4.qqmusic.qq.com/.wma", wantID, wantMid, ChainMalformed},
		{"含多余空白", " " + strings.TrimSpace("http://stream4.qqmusic.qq.com/000JptHs40Om4N.wma"), wantID, wantMid, ChainMalformed},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := CheckChainURL(c.u, c.songID, c.songMid); got != c.want {
				t.Errorf("CheckChainURL(%q, %d, %q) = %d，want %d", c.u, c.songID, c.songMid, got, c.want)
			}
		})
	}
}
