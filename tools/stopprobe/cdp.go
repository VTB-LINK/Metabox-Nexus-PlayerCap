//go:build windows

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"Metabox-Nexus-PlayerCap/player/wsdial"

	"github.com/gorilla/websocket"
)

// 本文件是 kugou 与 kuwo 共用的最小 CDP 客户端：取 /json、握手、发 Runtime.evaluate。spotify 与 cloudmusicv3 直接用
// 生产包的客户端，不经这里。

const maxCDPBytes = 1 << 20 // /json 响应体与单条 CDP 回复的上限

// cdpPage 是 /json 的一个目标。
type cdpPage struct {
	Type  string `json:"type"`
	Title string `json:"title"`
	URL   string `json:"url"`
	WS    string `json:"webSocketDebuggerUrl"`
}

// cdpPages 取 /json，整个过程不超过 5 s；不走代理。
func cdpPages(ctx context.Context, endpoint string) ([]cdpPage, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	hc := &http.Client{Transport: &http.Transport{Proxy: nil}}
	defer hc.CloseIdleConnections()
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxCDPBytes))
	if err != nil {
		return nil, err
	}
	var pages []cdpPage
	if err := json.Unmarshal(body, &pages); err != nil {
		return nil, fmt.Errorf("parse /json: %w", err)
	}
	return pages, nil
}

func cdpDial(ctx context.Context, ws string) (*websocket.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	conn, err := wsdial.Dial(ctx, ws)
	if err != nil {
		return nil, err
	}
	conn.SetReadLimit(maxCDPBytes)
	return conn, nil
}

// cdpEval 发一次 Runtime.evaluate（returnByValue；await 为真时 awaitPromise），返回结果的 value 原样。
//
// 请求按单个紧凑文本帧发出、不带结尾换行：酷我实测的 libcef 要求帧内 JSON 之后没有空白，否则解析失败并解引用空结果
// 而崩溃（player/kuwo/cdp/client.go evaluate 的注释）。gorilla 的 WriteJSON 会补一个换行，故不用它。
// ctx 结束或超过 timeout 即关闭连接，调用方随后丢弃该连接。
func cdpEval(ctx context.Context, conn *websocket.Conn, id int, expr string, await bool, timeout time.Duration) (json.RawMessage, error) {
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	params := map[string]any{"expression": expr, "returnByValue": true}
	if await {
		params["awaitPromise"] = true
	}
	req, err := json.Marshal(map[string]any{"id": id, "method": "Runtime.evaluate", "params": params})
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(timeout)
	conn.SetWriteDeadline(deadline)
	if err := conn.WriteMessage(websocket.TextMessage, req); err != nil {
		return nil, fmt.Errorf("write: %w", err)
	}
	conn.SetReadDeadline(deadline)
	for {
		_, frame, err := conn.ReadMessage()
		if err != nil {
			return nil, fmt.Errorf("read: %w", err)
		}
		var res struct {
			ID     int             `json:"id"`
			Error  json.RawMessage `json:"error"`
			Result struct {
				Result struct {
					Value json.RawMessage `json:"value"`
				} `json:"result"`
				ExceptionDetails json.RawMessage `json:"exceptionDetails"`
			} `json:"result"`
		}
		if json.Unmarshal(frame, &res) != nil || res.ID != id {
			continue // 事件或别的回复
		}
		if len(res.Error) > 0 {
			return nil, fmt.Errorf("CDP error: %s", res.Error)
		}
		if len(res.Result.ExceptionDetails) > 0 {
			return nil, fmt.Errorf("JS exception: %s", res.Result.ExceptionDetails)
		}
		return res.Result.Result.Value, nil
	}
}

// asString 把 value 解为字符串；不是字符串（含缺失）时 ok 为假。
func asString(v json.RawMessage) (s string, ok bool) {
	if len(v) == 0 {
		return "", false
	}
	return s, json.Unmarshal(v, &s) == nil
}

var errNoPage = errors.New("/json 没有可用页面")
