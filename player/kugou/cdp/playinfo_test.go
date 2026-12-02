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
