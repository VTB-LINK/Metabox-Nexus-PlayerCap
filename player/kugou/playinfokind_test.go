package kugou

// 本文件只测 classifyPlayInfo —— 一次 GetPlayInfo 读数分为有歌、明确无歌、无法判定三类（#258，设计
// doc/design/kugou-no-song-258-design.md 第 2 节第 1 条、第 5 节第 12 条）。读数由回复的原文按 GetPlayInfo 的
// 同一写法解析得到（空串即 nil），连带守住 PlayInfo 解析 status 字段。
//
// 变异自证（经 go test -overlay 换入改过的源文件，工作区不动，实测）：分类只看 hash、不看 status（hash 为空即明确
// 无歌），「无法判定」除 nil 外的 12 例红；nil 给明确无歌，「无法判定：没有回复（nil）」红；PlayInfo 的 status 字段把
// json 标签改为 "state"，「明确无歌」两例红（会话用例直接构造读数，不经解析，不红）。

import (
	"encoding/json"
	"testing"

	"Metabox-Nexus-PlayerCap/player/kugou/cdp"
)

// playInfoOf 按 cdp.Client.GetPlayInfo 的写法把回复原文解析为读数：空串（JS 侧没有回复）为 nil。
func playInfoOf(raw string) *cdp.PlayInfo {
	if raw == "" {
		return nil
	}
	var info cdp.PlayInfo
	if err := json.Unmarshal([]byte(raw), &info); err != nil {
		panic(err)
	}
	return &info
}

// undecidableReplies 是会话中途不得当作没有歌的回复（设计第 5 节第 11 条），名字是用例名。
var undecidableReplies = []struct{ name, raw string }{
	{"没有回复（nil）", ""},
	{"null", `null`},
	{"空对象", `{}`},
	{"status 为 1 而没有 hash", `{"status":"1"}`},
	{"status 为 1、在播、有时长而没有 hash", `{"status":"1","play_status":"playing","duration":"200000"}`},
	{"status 为 1、已停止而没有 hash", `{"status":"1","play_status":"stopped","progress":"0"}`},
	{"status 为未知值 2", `{"status":"2"}`},
	{"status 为未知值 -1", `{"status":"-1"}`},
	{"status 为 00", `{"status":"00"}`},
	{"status 带空白", `{"status":" 0"}`},
	{"status 为空串", `{"status":""}`},
	{"缺 status、已停止", `{"play_status":"stopped"}`},
	{"缺 status、hash 为空串", `{"hash":"","filename":"歌手 - 歌"}`},
}

func TestClassifyPlayInfo(t *testing.T) {
	type tc struct {
		name string
		raw  string
		want playInfoKind
	}
	cases := []tc{
		{"明确无歌：只有 status 0（实测的清空回复）", `{"status":"0"}`, playInfoNoSong},
		{"明确无歌：status 0、hash 为空串，带其余字段", `{"status":"0","hash":"","play_status":"stopped","progress":"0"}`, playInfoNoSong},
		{"有歌：status 1 带 hash", `{"status":"1","hash":"ABC","play_status":"playing"}`, playInfoSong},
		{"有歌：status 0 而带 hash", `{"status":"0","hash":"ABC"}`, playInfoSong},
		{"有歌：缺 status 而带 hash", `{"hash":"ABC"}`, playInfoSong},
		{"有歌：status 为未知值而带 hash", `{"status":"2","hash":"ABC","play_status":"stopped"}`, playInfoSong},
	}
	for _, u := range undecidableReplies {
		cases = append(cases, tc{"无法判定：" + u.name, u.raw, playInfoUnknown})
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := classifyPlayInfo(playInfoOf(c.raw)); got != c.want {
				t.Fatalf("classifyPlayInfo(%s) = %d，期望 %d", c.raw, got, c.want)
			}
		})
	}
}
