package qqmusic

// 本文件只测取词与取封面的请求带 ctx（设计 §6.1）：fetchLRC、fetchLRCBySongMid、fetchCoverURL、fetchCoverURLBySongMid、
// fetchSongDetail 把调用方的 ctx 交给 HTTP 请求，ctx 取消即中止请求、不等满 httpClient 的超时；读响应体期间或读完之后取消，
// 结果一律作废、不写日志、不上报（设计 §6.2、§6.9、§11 第 7 条）；读响应体出错即返回失败；读取者兜底用的
// fetchSongMidByID 签名不变、内部不带调用方的 ctx。不联网：httpClient 换成假 Transport 或连本地测试服务器的客户端。

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// fetchCtxKey 是用例放进 ctx 的键：假 Transport 由 r.Context().Value(fetchCtxKey{}) 认出请求带的是哪个 ctx。
type fetchCtxKey struct{}

// fetchOutcome 是一路请求结果的摘要，可直接比较。
type fetchOutcome struct {
	lines int        // 取词的行数
	cover string     // 封面地址
	det   songDetail // 取封面交出的详情结果
	mid   string     // fetchSongDetail 响应里的歌曲 mid
	err   bool       // 取词与 fetchSongDetail 是否报错
}

const ctxTestMid = "000TestMid0001"

// fetchPaths 是带 ctx 的五路请求：fetchLRC 按 songid 与按 songmid（后者经 fetchLRCBySongMid）、fetchCoverURL 按 songid
// （经 fetchSongDetail）与按 songmid（经 fetchCoverURLBySongMid）、fetchSongDetail 直接调用。body 是假 Transport 回的
// 合法响应；run 另交出取词与 fetchSongDetail 的错误（取封面恒为 nil）；normal 是回 200 与该响应时的结果（同
// coverdetail_test.go 等现有断言），aborted 是 ctx 取消后的结果；logged 是正常路径是否写日志。
type fetchPath struct {
	name    string
	body    string
	run     func(ctx context.Context) (fetchOutcome, error)
	normal  fetchOutcome
	aborted fetchOutcome
	logged  bool
}

var fetchPaths = []fetchPath{
	{
		name: "fetchLRC 按 songid",
		body: `{"code":0,"req_0":{"code":0,"data":{"songID":100,"lyric":"[00:01.00]第一行","crypt":0}}}`,
		run: func(ctx context.Context) (fetchOutcome, error) {
			lines, _, _, err := fetchLRC(ctx, 100, "", "", 0)
			return fetchOutcome{lines: len(lines), err: err != nil}, err
		},
		normal:  fetchOutcome{lines: 1},
		aborted: fetchOutcome{err: true},
		logged:  true,
	},
	{
		name: "fetchLRC 按 songmid",
		body: `{"retcode":0,"lyric":"[00:01.00]第一行"}`,
		run: func(ctx context.Context) (fetchOutcome, error) {
			lines, _, _, err := fetchLRC(ctx, 100, ctxTestMid, "", 0)
			return fetchOutcome{lines: len(lines), err: err != nil}, err
		},
		normal:  fetchOutcome{lines: 1},
		aborted: fetchOutcome{err: true},
	},
	{
		name: "fetchCoverURL 按 songid",
		body: trackBody(0, `"id":100,"mid":"`+ctxTestMid+`",`+testAlbum),
		run: func(ctx context.Context) (fetchOutcome, error) {
			cover, d := fetchCoverURL(ctx, 100, "")
			return fetchOutcome{cover: cover, det: d}, nil
		},
		normal:  fetchOutcome{cover: buildCoverURL("T002", testAlbumMid, 800), det: songDetail{state: detailGot, songMid: ctxTestMid}},
		aborted: fetchOutcome{det: songDetail{state: detailFailed}},
		logged:  true,
	},
	{
		name: "fetchCoverURL 按 songmid",
		body: singleBody(0, `{"id":268000001,"mid":"`+ctxTestMid+`",`+testAlbum+`}`),
		run: func(ctx context.Context) (fetchOutcome, error) {
			cover, d := fetchCoverURL(ctx, 0, ctxTestMid)
			return fetchOutcome{cover: cover, det: d}, nil
		},
		normal:  fetchOutcome{cover: buildCoverURL("T002", testAlbumMid, 800), det: songDetail{state: detailGot, songID: 268000001}},
		aborted: fetchOutcome{det: songDetail{state: detailFailed}},
		logged:  true,
	},
	{
		name: "fetchSongDetail",
		body: trackBody(0, `"id":100,"mid":"`+ctxTestMid+`"`),
		run: func(ctx context.Context) (fetchOutcome, error) {
			d, err := fetchSongDetail(ctx, 100)
			out := fetchOutcome{err: err != nil}
			if d != nil {
				out.mid = d.Req0.Data.TrackInfo.Mid
			}
			return out, err
		},
		normal:  fetchOutcome{mid: ctxTestMid},
		aborted: fetchOutcome{err: true},
	},
}

// ctxAPI 把 httpClient 换成回 200 与 body 的假 Transport，用例结束时还原；返回每次请求 ctx 里 fetchCtxKey 的值。
func ctxAPI(t *testing.T, body string) *[]any {
	t.Helper()
	var vals []any
	orig := httpClient
	httpClient = &http.Client{Timeout: time.Second, Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		vals = append(vals, r.Context().Value(fetchCtxKey{}))
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}, Request: r}, nil
	})}
	t.Cleanup(func() { httpClient = orig })
	return &vals
}

// 设计 §6.1：五路请求各恰一次，请求带的是调用方的 ctx（各路放进不同的值，认得出是本路的）。
// 反例：fetchSongMidByID 签名不变、照常恰发一次请求，请求不带调用方的值（内部传 context.Background()，读取者不改）。
// 变异自证（隔离副本实测）：fetchLRCBySongMid、fetchLRC、fetchSongDetail 任一处改回 http.NewRequest，fetchCoverURLBySongMid
// 改回 httpClient.Get，或 fetchLRC、fetchCoverURL 转调时传 context.Background()（三处转调各试一次），经过该处的路请求 ctx 的值
// 为空，本例红（fetchSongDetail 一处同时红按 songid 取封面与直接调用两路）。
func TestFetchRequestsCarryContext(t *testing.T) {
	for _, p := range fetchPaths {
		t.Run(p.name, func(t *testing.T) {
			vals := ctxAPI(t, p.body)
			_, _ = p.run(context.WithValue(context.Background(), fetchCtxKey{}, p.name))
			if len(*vals) != 1 || (*vals)[0] != p.name {
				t.Fatalf("请求 ctx 的值 %v，应恰一次请求、值为 %q", *vals, p.name)
			}
		})
	}
	t.Run("fetchSongMidByID 不带调用方的 ctx", func(t *testing.T) {
		vals := ctxAPI(t, trackBody(0, `"id":268000001,"mid":"`+ctxTestMid+`"`))
		if mid, err := fetchSongMidByID(268000001); err != nil || mid != ctxTestMid {
			t.Fatalf("fetchSongMidByID = %q, %v；应为 %s", mid, err, ctxTestMid)
		}
		if len(*vals) != 1 || (*vals)[0] != nil {
			t.Fatalf("请求 ctx 的值 %v，应恰一次请求、值为空", *vals)
		}
	})
}

// 设计 §6.1：ctx 取消即中止连接与读响应，不等满 httpClient 的超时。Transport 阻塞到请求的 ctx 结束，httpClient 超时设 30 s；
// 五路都到了 Transport 再取消，量的是取消即中止，而不是请求没发出。期望取消后 2 s 内五路都返回：取词与 fetchSongDetail 报错，
// 取封面为空地址与已失败。
// 反例：ctx 不取消、Transport 立即回 200 与合法响应，五路结果照常。
// 变异自证（隔离副本实测）：与上一例相同的七处改动逐条注入，经过该处的路取消后仍阻塞在 Transport，2 s 内只返回
// 4 路（fetchSongDetail 一处为 3 路），本例红。
func TestFetchRequestsAbortOnCancel(t *testing.T) {
	t.Run("取消即中止", func(t *testing.T) {
		arrived := make(chan struct{}, len(fetchPaths))
		orig := httpClient
		httpClient = &http.Client{Timeout: 30 * time.Second, Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			arrived <- struct{}{}
			<-r.Context().Done()
			return nil, r.Context().Err()
		})}
		t.Cleanup(func() { httpClient = orig })

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		outs := make([]fetchOutcome, len(fetchPaths))
		done := make(chan int, len(fetchPaths))
		for i, p := range fetchPaths {
			go func() {
				outs[i], _ = p.run(ctx)
				done <- i
			}()
		}
		for n := range fetchPaths {
			select {
			case <-arrived:
			case <-time.After(2 * time.Second):
				t.Fatalf("2 s 内只有 %d 路请求到达 Transport，应为 %d", n, len(fetchPaths))
			}
		}
		cancel()
		deadline := time.After(2 * time.Second)
		for n := range fetchPaths {
			select {
			case i := <-done:
				if outs[i] != fetchPaths[i].aborted {
					t.Errorf("%s 取消后的结果 %+v，应为 %+v", fetchPaths[i].name, outs[i], fetchPaths[i].aborted)
				}
			case <-deadline:
				t.Fatalf("取消后 2 s 内只返回 %d 路，应为 %d 路", n, len(fetchPaths))
			}
		}
	})
	for _, p := range fetchPaths {
		t.Run("不取消/"+p.name, func(t *testing.T) {
			fakeAPI(t, 200, p.body, nil)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if out, _ := p.run(ctx); out != p.normal {
				t.Fatalf("结果 %+v，应为 %+v", out, p.normal)
			}
		})
	}
}

// bodyTail 是假响应体：先交出 body 全文，读到尾的那次 Read 调 tail，以其返回值为错误。
type bodyTail struct {
	r    *strings.Reader
	tail func() error
}

func (b *bodyTail) Read(p []byte) (int, error) {
	if b.r.Len() > 0 {
		return b.r.Read(p)
	}
	return 0, b.tail()
}

func (b *bodyTail) Close() error { return nil }

// tailAPI 把 httpClient 换成回 200 与 bodyTail 的假 Transport，用例结束时还原。
func tailAPI(t *testing.T, body string, tail func() error) {
	t.Helper()
	orig := httpClient
	httpClient = &http.Client{Timeout: time.Second, Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: &bodyTail{strings.NewReader(body), tail}, Header: http.Header{}, Request: r}, nil
	})}
	t.Cleanup(func() { httpClient = orig })
}

// countBody 包住真响应体，累计读满 left 字节时关闭 full。
type countBody struct {
	io.ReadCloser
	left int
	full chan struct{}
}

func (b *countBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if b.left > 0 {
		if b.left -= n; b.left <= 0 {
			close(b.full)
		}
	}
	return n, err
}

// hangAPI 把 httpClient 换成连本地测试服务器的客户端（请求的协议与主机改成服务器的，路径、查询串与请求体不变），用例结束时还原。
// 服务器回 200，写出 body 全文并刷出；hang 为真时随后挂起、不结束响应体，直到请求断开或用例结束。返回的通道在客户端读满 body
// 全文时关闭。
func hangAPI(t *testing.T, body string, hang bool) <-chan struct{} {
	t.Helper()
	stop := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, body)
		w.(http.Flusher).Flush()
		if hang {
			select {
			case <-r.Context().Done():
			case <-stop:
			}
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(stop) }) // 先于 srv.Close 执行：挂起的处理函数先返回，Close 才不阻塞
	full := make(chan struct{})
	host, tr := srv.Listener.Addr().String(), srv.Client().Transport
	orig := httpClient
	httpClient = &http.Client{Timeout: 30 * time.Second, Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		r = r.Clone(r.Context())
		r.URL.Scheme, r.URL.Host, r.Host = "http", host, ""
		resp, err := tr.RoundTrip(r)
		if err == nil {
			resp.Body = &countBody{ReadCloser: resp.Body, left: len(body), full: full}
		}
		return resp, err
	})}
	t.Cleanup(func() { httpClient = orig })
	return full
}

// wantAborted 断言一路请求作废或失败后的结果同 aborted；取词与 fetchSongDetail 返回的错误 errors.Is 为 want（取封面不交错误）。
func wantAborted(t *testing.T, p fetchPath, out fetchOutcome, err, want error) {
	t.Helper()
	if out != p.aborted || errors.Is(err, want) != p.aborted.err {
		t.Errorf("结果 %+v、错误 %v；应为 %+v，取词与 fetchSongDetail 的错误应为 %v", out, err, p.aborted, want)
	}
}

// wantNoLog 断言 logs 里没有本包写的日志。
func wantNoLog(t *testing.T, logs string) {
	t.Helper()
	if strings.Contains(logs, "[QQMusic]") {
		t.Errorf("作废的结果写了日志:\n%s", logs)
	}
}

// awaitRun 在 goroutine 里跑 run；full 关闭（客户端读满响应体全文）之后取消 ctx，返回 run 的结果。两处各等至多 2 s。
func awaitRun[T any](t *testing.T, full <-chan struct{}, run func(ctx context.Context) T) T {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan T, 1)
	go func() { done <- run(ctx) }()
	select {
	case <-full:
	case <-time.After(2 * time.Second):
		t.Fatal("2 s 内客户端没读满响应体全文")
	}
	cancel()
	select {
	case r := <-done:
		return r
	case <-time.After(2 * time.Second):
		t.Fatal("取消后 2 s 内没有返回")
	}
	panic("unreachable")
}

// fetchResult 是 fetchPath.run 的两个返回值。
type fetchResult struct {
	out fetchOutcome
	err error
}

// 设计 §6.2、§6.9、§11 第 7 条：读响应体期间取消（本地测试服务器写出完整 JSON 并刷出、随后挂起不结束响应体，客户端读满全文后
// 取消 ctx），结果同取消即中止：取词与 fetchSongDetail 返回取消错误，取封面为空地址与已失败；本包不写日志。
// 反例：旧写法丢弃 io.ReadAll 的错误，已读到的完整 JSON 照常解析，五路都交出正常结果，按 songid 取词与两路取封面写出日志。
// 对照：同一服务器正常结束响应体，五路结果同 normal、无错误，正常路径写日志的三路有日志、另两路没有（日志截得到）。
// 变异自证（隔离副本实测）：四处读响应体（fetchLRCBySongMid、fetchLRC、fetchCoverURLBySongMid、fetchSongDetail）任一处改回丢弃
// io.ReadAll 错误的旧写法，经过该处的路红（fetchSongDetail 一处同时红按 songid 取封面与直接调用两路）。本例取消时 io.ReadAll 报错、
// ctx 也已取消，readBody 的两道检查各自拦得住：只去掉其中一道不红，分别由下面两例负责。
func TestFetchDiscardsOnCancelDuringBody(t *testing.T) {
	for _, p := range fetchPaths {
		t.Run(p.name, func(t *testing.T) {
			logs := captureAssocLog(t)
			full := hangAPI(t, p.body, true)
			r := awaitRun(t, full, func(ctx context.Context) fetchResult {
				out, err := p.run(ctx)
				return fetchResult{out, err}
			})
			wantAborted(t, p, r.out, r.err, context.Canceled)
			wantNoLog(t, logs())
		})
	}
	for _, p := range fetchPaths {
		t.Run("对照/正常结束/"+p.name, func(t *testing.T) {
			logs := captureAssocLog(t)
			hangAPI(t, p.body, false)
			if out, err := p.run(context.Background()); out != p.normal || err != nil {
				t.Fatalf("结果 %+v、错误 %v，应为 %+v、无错误", out, err, p.normal)
			}
			if got := strings.Contains(logs(), "[QQMusic]"); got != p.logged {
				t.Fatalf("写日志 %v，应为 %v", got, p.logged)
			}
		})
	}
}

// 设计 §6.2、§6.9：读完响应体之后、解析之前取消（假响应体交出完整 JSON，读到尾的那次 Read 先取消 ctx、再返回 io.EOF，io.ReadAll
// 不报错），结果同上一例：取词与 fetchSongDetail 返回取消错误，取封面为空地址与已失败；本包不写日志。这一种只有解析前的 ctx
// 检查拦得住。
// 反例：旧写法不查 ctx，完整 JSON 照常解析，五路都交出正常结果，三路写出日志。
// 变异自证（隔离副本实测）：readBody 去掉 ctx.Err() 检查，五路都红；四处读响应体任一处改回旧写法，经过该处的路红。
func TestFetchDiscardsOnCancelAfterBody(t *testing.T) {
	for _, p := range fetchPaths {
		t.Run(p.name, func(t *testing.T) {
			logs := captureAssocLog(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			tailAPI(t, p.body, func() error {
				cancel()
				return io.EOF
			})
			out, err := p.run(ctx)
			wantAborted(t, p, out, err, context.Canceled)
			wantNoLog(t, logs())
		})
	}
}

// 未取消时读响应体出错（假响应体交出完整 JSON 后报连接被重置），即返回失败：取词与 fetchSongDetail 返回包着该错误的错误，取封面
// 为空地址与已失败。
// 反例：旧写法丢弃该错误，完整 JSON 照常解析，五路都交出正常结果。
// 变异自证（隔离副本实测）：readBody 去掉 io.ReadAll 的错误检查，五路都红；四处读响应体任一处改回旧写法，经过该处的路红。
func TestFetchFailsOnBodyReadError(t *testing.T) {
	errReset := errors.New("connection reset by peer")
	for _, p := range fetchPaths {
		t.Run(p.name, func(t *testing.T) {
			tailAPI(t, p.body, func() error { return errReset })
			out, err := p.run(context.Background())
			wantAborted(t, p, out, err, errReset)
		})
	}
}

// 设计 §6.9、§11 第 7 条：按 songid 取词、主歌词是解不开的密文时，作废的尝试不上报解密失败。读响应体期间取消（本地测试服务器挂起）
// 与读完之后、解析之前取消（假响应体）两例：返回取消错误，RUM 没有 qrc_decrypt_failed（main），本包不写日志。
// 对照：服务器正常结束响应体，返回解密失败的错误（不是取消错误），RUM 恰一条 qrc_decrypt_failed（main），写出「API response」日志
// （上报与日志截得到）。
// 反例：旧写法在两例取消下照常解析、写日志、上报 RUM 的 qrc_decrypt_failed 与 Sentry 的 qqmusic.lyric_decrypt_failed（后者测试里
// 未启用、截不到，与前者同在解密失败分支）。
// 变异自证（隔离副本实测）：fetchLRC 改回丢弃 io.ReadAll 错误的旧写法，两例取消都红；readBody 去掉 ctx.Err() 检查，「读完之后、
// 解析之前取消」一例红（读响应体期间取消那例仍由读取错误拦下）。
func TestFetchLRCCanceledNoDecryptReport(t *testing.T) {
	body := `{"code":0,"req_0":{"code":0,"data":{"songID":100,"lyric":"` + strings.Repeat("deadbeef", 16) + `","crypt":1}}}`
	run := func(ctx context.Context) error {
		_, _, _, err := fetchLRC(ctx, 100, "", "", 0)
		return err
	}
	reports := func(col *qqRUMCollector) int {
		_, evs := col.flushAndRead()
		n := 0
		for _, ev := range evs {
			if ev.Event == "player_compat_signal" && ev.Props["signal"] == "qrc_decrypt_failed" && ev.Props["detail_code"] == "main" {
				n++
			}
		}
		return n
	}
	wantQuiet := func(t *testing.T, col *qqRUMCollector, logs string, err error) {
		t.Helper()
		if !errors.Is(err, context.Canceled) {
			t.Errorf("错误 %v，应为取消错误", err)
		}
		if n := reports(col); n != 0 {
			t.Errorf("作废的尝试上报了 %d 条 qrc_decrypt_failed（main）", n)
		}
		wantNoLog(t, logs)
	}
	t.Run("读响应体期间取消", func(t *testing.T) {
		col := startQQRUMCollector(t)
		logs := captureAssocLog(t)
		err := awaitRun(t, hangAPI(t, body, true), run)
		wantQuiet(t, col, logs(), err)
	})
	t.Run("读完之后、解析之前取消", func(t *testing.T) {
		col := startQQRUMCollector(t)
		logs := captureAssocLog(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		tailAPI(t, body, func() error {
			cancel()
			return io.EOF
		})
		err := run(ctx)
		wantQuiet(t, col, logs(), err)
	})
	t.Run("对照/正常结束", func(t *testing.T) {
		col := startQQRUMCollector(t)
		logs := captureAssocLog(t)
		hangAPI(t, body, false)
		if err := run(context.Background()); err == nil || errors.Is(err, context.Canceled) {
			t.Errorf("错误 %v，应为解密失败的错误", err)
		}
		if n := reports(col); n != 1 {
			t.Errorf("qrc_decrypt_failed（main）%d 条，应为 1 条", n)
		}
		if n := countLog(logs(), "+", "songID=100 crypt=1"); n != 1 {
			t.Errorf("「API response」日志 %d 行，应为 1 行", n)
		}
	})
}
