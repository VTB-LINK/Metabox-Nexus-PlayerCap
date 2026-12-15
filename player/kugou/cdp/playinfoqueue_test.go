package cdp

// 本文件只测带播放队列的读（#291，设计 doc/design/kugou-acappella-duration-291-design.md 4.6）：页面脚本的形状（源码门禁）与回复的
// 解析。用例注释里的「第 N 条」即设计第 7 节的编号；变异自证记在 player/kugou/acapdur_test.go 的文件头。

import (
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// 第 29 条：脚本形状。普通轮询的 jsGetPlayInfo 不带 need_playlist；带队列的脚本带 need_playlist: true，只取 playlist[index]
// （index 为数字、是整数且在界内），只抄四个字段并截到 64 个字符，回的只有另建的对象或空串，不回原始回复。
func TestPlayInfoQueueScript(t *testing.T) {
	if strings.Contains(jsGetPlayInfo, "need_playlist") {
		t.Error("普通轮询的脚本不应带 need_playlist")
	}
	js := jsGetPlayInfoQueue
	for _, want := range []string{
		"need_playlist: true",
		`if (k !== "playlist") out[k] = r[k];`,
		"Array.isArray(list)",
		`typeof i === "number" && Math.floor(i) === i && i >= 0 && i < list.length`,
		`["hash", "origin_hash", "mix_song_id", "duration"]`,
		"String(item[f]).slice(0, 64)",
	} {
		if !strings.Contains(js, want) {
			t.Errorf("带队列的脚本缺少 %q", want)
		}
	}
	if n := strings.Count(js, "list["); n != 1 {
		t.Errorf("带队列的脚本取了 %d 处 list[...]，want 只取 index 那一项", n)
	}
	if all, ok := strings.Count(js, "resolve("), strings.Count(js, `resolve("")`)+strings.Count(js, "resolve(JSON.stringify(out))"); all != ok {
		t.Errorf("带队列的脚本有 %d 处 resolve 不是空串或另建的对象，want 不回原始回复", all-ok)
	}
}

// 第 30 条：解析。本地测试 CDP 服务依次回带队列项与项数的回复、不带两者的回复：GetPlayInfoQueue 发出的表达式带 need_playlist，
// pcap_queue_entry、pcap_queue_n 解析到 QueueEntry、QueueLen；没有这两项时 QueueEntry 为 nil、QueueLen 为 0。GetPlayInfo 发出的
// 表达式不带 need_playlist。
func TestGetPlayInfoQueueParse(t *testing.T) {
	replies := []string{
		`{"status":"1","hash":"789fa2c9","origin_hash":"1718b06e","mix_song_id":"112601052","duration":"0","index":1,` +
			`"pcap_queue_n":18,"pcap_queue_entry":{"hash":"1718b06e","origin_hash":"1718b06e","mix_song_id":"112601052","duration":"310047"}}`,
		`{"status":"1","hash":"789fa2c9","duration":"0"}`,
		`{"status":"1","hash":"789fa2c9","duration":"0"}`,
	}
	exprs := make(chan string, len(replies))
	url := fakePage(t, func(conn *websocket.Conn) {
		for _, v := range replies {
			var req struct {
				ID     int `json:"id"`
				Params struct {
					Expression string `json:"expression"`
				} `json:"params"`
			}
			_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
			if conn.ReadJSON(&req) != nil {
				return
			}
			exprs <- req.Params.Expression
			_ = conn.WriteJSON(map[string]any{"id": req.ID, "result": map[string]any{"result": map[string]any{"type": "string", "value": v}}})
		}
	})
	c := dialClient(t, url)
	defer c.Close()

	info, err := c.GetPlayInfoQueue()
	if err != nil || info == nil {
		t.Fatalf("GetPlayInfoQueue = %+v, %v", info, err)
	}
	if e := <-exprs; !strings.Contains(e, "need_playlist: true") {
		t.Fatalf("带队列的读发出的表达式不带 need_playlist：%s", e)
	}
	want := QueueEntry{Hash: "1718b06e", OriginHash: "1718b06e", MixSongID: "112601052", Duration: "310047"}
	if info.QueueEntry == nil || *info.QueueEntry != want || info.QueueLen != 18 || info.Hash != "789fa2c9" || info.MixSongID != "112601052" {
		t.Fatalf("解析得 %+v（条目 %+v），want 条目 %+v、项数 18", info, info.QueueEntry, want)
	}

	info, err = c.GetPlayInfoQueue()
	if err != nil || info == nil || info.QueueEntry != nil || info.QueueLen != 0 || info.Hash != "789fa2c9" {
		t.Fatalf("回复没有队列：解析得 %+v, %v，want 条目为 nil、项数 0", info, err)
	}
	<-exprs

	if _, err := c.GetPlayInfo(); err != nil {
		t.Fatal(err)
	}
	if e := <-exprs; strings.Contains(e, "need_playlist") {
		t.Fatalf("普通读发出的表达式带了 need_playlist：%s", e)
	}
}
