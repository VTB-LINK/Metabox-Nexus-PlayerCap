package cdp

// 本文件只测一件事（issue #261）：Extract、Evaluate、EvaluateAsync 写请求或读回复失败时，会话标为已断并关闭底层连接。
// runSession 因 IsClosed() 退出后不调 Close，旧连接没有别的关闭点；此前只置标志，旧连接滞留到网易云退出或被回收。
// 反例：取数成功不关连接，连接可继续使用；Close 照常关闭；重复 Close 不出错。
//
// 网易云的调试端口换成本地的 WebSocket 服务端，按脚本收发帧。不碰网易云、不连 9222。读失败以一帧不是 JSON 的回复
// 构造（与 5 s 读超时走同一分支：ReadJSON 返回错误），写失败以已过期的写期限构造，都不等真实超时。
//
// 变异自证记在各用例的注释里（经 go test -overlay 换入变异后的 client.go，均实测变红）。

import (
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// fakePage 起一个本地 WebSocket 服务端，每条连接交给 serve 处理，返回 ws:// 地址。
func fakePage(t *testing.T, serve func(conn *websocket.Conn)) string {
	t.Helper()
	up := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		serve(conn)
	}))
	t.Cleanup(srv.Close)
	return "ws" + strings.TrimPrefix(srv.URL, "http")
}

// dialClient 连上 url，按 connect 的形状构造 Client。
func dialClient(t *testing.T, url string) *Client {
	t.Helper()
	conn, _, err := websocket.DefaultDialer.Dial(url, nil)
	if err != nil {
		t.Fatal(err)
	}
	return &Client{wsUrl: url, conn: conn, msgID: 1}
}

// readRequest 读客户端发来的一条请求，返回它的 id；2 s 内读不到即返回错误。
func readRequest(conn *websocket.Conn) (int, error) {
	var req struct {
		ID int `json:"id"`
	}
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	err := conn.ReadJSON(&req)
	return req.ID, err
}

// peerClosed 在 2 s 内等客户端关闭连接：返回 nil 表示看到了关闭，否则返回说明。
func peerClosed(conn *websocket.Conn) error {
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, _, err := conn.ReadMessage()
	var ne net.Error
	switch {
	case err == nil:
		return errors.New("客户端又发来一帧，连接未关")
	case errors.As(err, &ne) && ne.Timeout():
		return errors.New("2 s 内未见客户端关闭连接（读超时）")
	}
	return nil
}

// reply 回复第 id 条 Runtime.evaluate，value 为字符串 value。
func reply(conn *websocket.Conn, id int, value string) error {
	return conn.WriteJSON(map[string]interface{}{
		"id":     id,
		"result": map[string]interface{}{"result": map[string]interface{}{"type": "string", "value": value}},
	})
}

var callers = []struct {
	name string
	call func(c *Client) error
}{
	{"Extract", func(c *Client) error { _, err := c.Extract(); return err }},
	{"Evaluate", func(c *Client) error { _, err := c.Evaluate("1"); return err }},
	{"EvaluateAsync", func(c *Client) error { _, err := c.EvaluateAsync("1"); return err }},
}

// 读失败与写失败：调用返回错误、IsClosed 为真、服务端看到连接被关闭；之后 Close 两次不出错。
//
// 变异自证：三个方法的读、写失败分支改回只置 `c.closed = true`，六个子例因服务端读超时（连接未关）变红；错误路径
// 只置标志而 Close 改为不看标志、每次都关连接，六个子例同样变红（断言在调用 Close 之前）。
func TestIOErrorClosesConn(t *testing.T) {
	for _, m := range callers {
		t.Run(m.name+"：读回复失败", func(t *testing.T) {
			closed := make(chan error, 1)
			url := fakePage(t, func(conn *websocket.Conn) {
				if _, err := readRequest(conn); err != nil {
					closed <- err
					return
				}
				_ = conn.WriteMessage(websocket.TextMessage, []byte("not json"))
				closed <- peerClosed(conn)
			})
			c := dialClient(t, url)
			defer c.Close()

			if err := m.call(c); err == nil {
				t.Fatal("回复不是 JSON，应返回错误")
			}
			if !c.IsClosed() {
				t.Fatal("会话应标为已断")
			}
			if err := <-closed; err != nil {
				t.Fatalf("服务端应看到连接被关闭：%v", err)
			}
			c.Close()
			c.Close()
		})
		t.Run(m.name+"：写请求失败", func(t *testing.T) {
			closed := make(chan error, 1)
			url := fakePage(t, func(conn *websocket.Conn) { closed <- peerClosed(conn) })
			c := dialClient(t, url)
			defer c.Close()

			_ = c.conn.SetWriteDeadline(time.Now().Add(-time.Second)) // 写期限已过：WriteJSON 失败，连接本身仍开着
			if err := m.call(c); err == nil {
				t.Fatal("写期限已过，应返回错误")
			}
			if !c.IsClosed() {
				t.Fatal("会话应标为已断")
			}
			if err := <-closed; err != nil {
				t.Fatalf("服务端应看到连接被关闭：%v", err)
			}
			c.Close()
			c.Close()
		})
	}
}

// 反例：两次取数都成功，连接不关、可继续使用；随后 Close 关闭连接，再次 Close 不出错。
//
// 变异自证：Extract 开头加 `defer c.markClosed()`（成功也关），第一次取数后即判已断变红；Close 改为只置标志，
// 服务端读超时变红。
func TestHealthyConnClosesOnlyOnClose(t *testing.T) {
	data, _ := json.Marshal(map[string]interface{}{"playingState": 1, "domSongName": "鲜花"})
	afterClose := make(chan error, 1)
	url := fakePage(t, func(conn *websocket.Conn) {
		for i := 0; i < 2; i++ {
			id, err := readRequest(conn)
			if err != nil {
				afterClose <- err
				return
			}
			_ = reply(conn, id, string(data))
		}
		afterClose <- peerClosed(conn)
	})
	c := dialClient(t, url)

	for i := 0; i < 2; i++ {
		d, err := c.Extract()
		if err != nil || d == nil || d.DomSongName != "鲜花" {
			t.Fatalf("第 %d 次取数应成功，实为 data=%+v err=%v", i+1, d, err)
		}
		if c.IsClosed() {
			t.Fatalf("第 %d 次取数成功后会话不应断开", i+1)
		}
	}
	c.Close()
	if !c.IsClosed() {
		t.Fatal("Close 后会话应标为已断")
	}
	if err := <-afterClose; err != nil {
		t.Fatalf("服务端应看到连接被关闭：%v", err)
	}
	c.Close()
}
