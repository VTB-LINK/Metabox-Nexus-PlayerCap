package cdp

import (
	"encoding/json"
	"testing"
)

// TestPlayInfoStatusTolerant 钉死 status 的类型异常不让整条回复解析失败（#258）。GetPlayInfo 以 json.Unmarshal
// 解析回复，失败即返回错误，会话随之断开并清空缓存。只保留字符串取值，其余类型记为空串，由 kugou 包的
// classifyPlayInfo 按 hash 归为无法判定或有歌。
//
// 变异自证（实测）：把 Status 的类型改回 string，数字、布尔、对象、数组各例即红（解析报错）。
func TestPlayInfoStatusTolerant(t *testing.T) {
	cases := []struct {
		raw              string
		wantStatus, hash string
	}{
		{`{"status":"0"}`, "0", ""},
		{`{"status":"1","hash":"abc"}`, "1", "abc"},
		{`{"status":0}`, "", ""},
		{`{"status":2}`, "", ""},
		{`{"status":1,"hash":"abc"}`, "", "abc"},
		{`{"status":null}`, "", ""},
		{`{"status":true}`, "", ""},
		{`{"status":{}}`, "", ""},
		{`{"status":["0"]}`, "", ""},
		{`{}`, "", ""},
	}
	for _, c := range cases {
		var info PlayInfo
		if err := json.Unmarshal([]byte(c.raw), &info); err != nil {
			t.Errorf("%s：解析报错 %v；status 的类型异常不应让整条回复失败", c.raw, err)
			continue
		}
		if string(info.Status) != c.wantStatus || info.Hash != c.hash {
			t.Errorf("%s：status=%q hash=%q，期望 status=%q hash=%q", c.raw, info.Status, info.Hash, c.wantStatus, c.hash)
		}
	}
}

// TestPlayInfoOriginHash 钉死 origin_hash 的解析（#287）：在线歌曲播完停下后读数的 hash 回落为播放时读数里的这一项，
// kugou 包据它认出回落读数是本首。会话用例直接构造读数、不经解析，守不住 json 标签。读数取 20.1.71 在线歌曲播放时的形状。
//
// 变异自证（实测）：把 OriginHash 的 json 标签改为 "originHash"，本例红。
func TestPlayInfoOriginHash(t *testing.T) {
	raw := `{"status":"1","hash":"30cca93c","origin_hash":"c4904d4e","play_status":"playing","progress":"3379250000","duration":"338181"}`
	var info PlayInfo
	if err := json.Unmarshal([]byte(raw), &info); err != nil {
		t.Fatalf("解析报错 %v", err)
	}
	if info.Hash != "30cca93c" || info.OriginHash != "c4904d4e" || info.Progress != "3379250000" {
		t.Fatalf("hash=%q origin_hash=%q progress=%q，期望 30cca93c、c4904d4e、3379250000", info.Hash, info.OriginHash, info.Progress)
	}
}

// TestPlayInfoMixSongIDTolerant 钉死 mix_song_id 的解析与类型异常（#296 设计 3.1、第 6 节第 26 条）：kugou 包据它认出停下后
// 换为另一份的读数是本首，它参与判播完；类型异常若让整条回复解析失败，会话随之断开并清屏。字符串照取，非字符串取值记为空串，
// 其余字段照常解析。实测各版本的 mix_song_id 全为字符串（设计 1.4）。
//
// 变异自证（实测）：把 MixSongID 的类型改回 string，数字、布尔、null 以外的非字符串各例即红（解析报错）；json 标签改为
// "mixSongId"，字符串一例即红。
func TestPlayInfoMixSongIDTolerant(t *testing.T) {
	for _, c := range []struct{ mixJSON, want string }{
		{`"28477133"`, "28477133"},
		{`"0"`, "0"},
		{`""`, ""},
		{`28477133`, ""},
		{`0`, ""},
		{`true`, ""},
		{`null`, ""},
		{`{}`, ""},
		{`["28477133"]`, ""},
	} {
		raw := `{"status":"1","hash":"22215d9a","origin_hash":"00000000000000000000000000000000","mix_song_id":` + c.mixJSON +
			`,"filename":"歌手 - 歌曲","play_status":"stopped","progress":"0","duration":"283585"}`
		var info PlayInfo
		if err := json.Unmarshal([]byte(raw), &info); err != nil {
			t.Errorf("mix_song_id=%s：解析报错 %v；它的类型异常不应让整条回复失败", c.mixJSON, err)
			continue
		}
		if string(info.MixSongID) != c.want || info.Hash != "22215d9a" || info.PlayStatus != "stopped" || info.Progress != "0" {
			t.Errorf("mix_song_id=%s：mix_song_id=%q hash=%q play_status=%q progress=%q，期望 mix_song_id=%q 且其余字段照常",
				c.mixJSON, info.MixSongID, info.Hash, info.PlayStatus, info.Progress, c.want)
		}
	}
}

// TestPlayInfoOriginHashTolerant 钉死 origin_hash 的类型异常不让整条回复解析失败（#287）：解析失败即断开会话并清屏，
// 而 origin_hash 只用于认出播完后回落的读数。非字符串取值记为空串，其余字段照常解析。
//
// 变异自证（实测）：把 OriginHash 的类型改回 string，数字、布尔、对象、数组各例即红（解析报错）。
func TestPlayInfoOriginHashTolerant(t *testing.T) {
	for _, c := range []struct{ originJSON, want string }{
		{`"c4904d4e"`, "c4904d4e"},
		{`""`, ""},
		{`0`, ""},
		{`12345`, ""},
		{`true`, ""},
		{`null`, ""},
		{`{}`, ""},
		{`["c4904d4e"]`, ""},
	} {
		raw := `{"status":"1","hash":"A","origin_hash":` + c.originJSON + `,"filename":"歌手 - 歌曲","play_status":"playing","progress":"100000000","duration":"278000"}`
		var info PlayInfo
		if err := json.Unmarshal([]byte(raw), &info); err != nil {
			t.Errorf("origin_hash=%s：解析报错 %v；它的类型异常不应让整条回复失败", c.originJSON, err)
			continue
		}
		if string(info.OriginHash) != c.want || info.Hash != "A" || info.PlayStatus != "playing" || info.Progress != "100000000" {
			t.Errorf("origin_hash=%s：origin_hash=%q hash=%q play_status=%q progress=%q，期望 origin_hash=%q 且其余字段照常",
				c.originJSON, info.OriginHash, info.Hash, info.PlayStatus, info.Progress, c.want)
		}
	}
}
