package player

// 本文件测经代理那一跳没走通时的回落直连与调用方取消（#130 设计 §4.5、§4.6、§4.8，§5.4 及依赖回落的 #8、#10、#30、#51、
// #53、#56）：回落只在经代理那一跳「没拿到任何 HTTP 响应」或拿到 407、502、504 时发生，从初始 URL 强制直连再试一次，与第一趟
// 共用预算；调用方取消时整次调用不打日志。共同布置见 coverproxyfixture_test.go 的 newProxyFetch；目标未注明 scheme 的都是 https。

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// coverLogLines 返回日志的非空各行。
func coverLogLines(s string) []string {
	var out []string
	for _, l := range strings.Split(s, "\n") {
		if strings.TrimSpace(l) != "" {
			out = append(out, l)
		}
	}
	return out
}

// statusProxy 起一个对任何 CONNECT 都回 code 的假代理。
func statusProxy(t *testing.T, code int) *fakeProxy {
	return startFakeProxy(t, func(string) proxyAction { return proxyAction{status: code} })
}

// 经代理没拿到任何 HTTP 响应即回落直连（设计 §4.6 第一行，#31、#32、#33）：系统代理指向不在听的端口；CONNECT 回 403、407、502；
// CONNECT 回 200 后立即断开。
// 预期：都取到直连桩的图片，直连桩恰 1 次；日志恰一行含 retrying direct，分类依次为 proxy unreachable、
// proxy refused the tunnel (HTTP 403)（407、502 同形）、no response through the proxy；#31 预算 5 s，总耗时 < 1 s。
// 反例：回落不再经代理（#32、#33 P 恰 1 个 CONNECT）；回落后不打经代理交付的路线行。
//
// 变异自证（隔离副本实测）：传输错误不回落（V7），本例红（五例都返回空串、无回落行）。
func TestCoverProxyFallbackOnTransportFailure(t *testing.T) {
	for _, c := range []struct {
		name  string
		proxy func(t *testing.T) (server string, p *fakeProxy) // p 为 nil 即代理不在听
		class string
	}{
		{"#31 代理不在听", func(t *testing.T) (string, *fakeProxy) { return deadAddr(t), nil }, "proxy unreachable"},
		{"#32 CONNECT 403", func(t *testing.T) (string, *fakeProxy) { p := statusProxy(t, 403); return p.Addr, p }, "proxy refused the tunnel (HTTP 403)"},
		{"#32 CONNECT 407", func(t *testing.T) (string, *fakeProxy) { p := statusProxy(t, 407); return p.Addr, p }, "proxy refused the tunnel (HTTP 407)"},
		{"#32 CONNECT 502", func(t *testing.T) (string, *fakeProxy) { p := statusProxy(t, 502); return p.Addr, p }, "proxy refused the tunnel (HTTP 502)"},
		{"#33 CONNECT 200 后断开", func(t *testing.T) (string, *fakeProxy) {
			p := startFakeProxy(t, func(string) proxyAction { return proxyAction{okThenClose: true} })
			return p.Addr, p
		}, "no response through the proxy"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newProxyFetch(t)
			server, p := c.proxy(t)
			useSystemProxy(t, sysProxy(server))
			start := time.Now()
			got, _ := fetchCover("https://cdn.test/a.jpg")
			elapsed := time.Since(start)
			if !isCoverImage(got) {
				t.Fatalf("应取到直连桩的图片，got %q", short(got))
			}
			if n := f.direct.Load(); n != 1 {
				t.Errorf("直连桩 %d 次，应为 1", n)
			}
			logOut := f.log.String()
			want := "cover download via proxy http://" + server + " (system settings) failed: " + c.class + "; retrying direct: https://cdn.test/a.jpg"
			if strings.Count(logOut, "retrying direct") != 1 || !strings.Contains(logOut, want) {
				t.Errorf("日志应恰有一行回落行 %q，got %q", want, logOut)
			}
			if strings.Contains(logOut, "cover downloaded via proxy") {
				t.Errorf("回落后不应打经代理交付的路线行，got %q", logOut)
			}
			if p == nil {
				if elapsed >= time.Second {
					t.Errorf("代理不在听，总耗时 %v，应远小于预算（< 1 s）", elapsed)
				}
			} else if got := p.Connects(); !slices.Equal(got, []string{"cdn.test:443"}) {
				t.Errorf("P 收到 CONNECT %v，应恰为 [cdn.test:443]", got)
			}
		})
	}
}

// 隧道内拿到 407、502、504 即回落直连（设计 §4.6 第二行，#34）：P 把 cdn.test 接到目标，目标回这三种状态码。
// 预期：各自回落、取到直连桩的图片；目标恰收到 1 个请求；回落行分类为 got HTTP <code> through the proxy；日志不含现有的
// cover download failed: HTTP 一行（这一跳只打回落行）。
// 反例：同为非 200 的 404、403、500、503 不回落，见 TestCoverProxyNoFallbackOnTargetAnswer。
//
// 变异自证（隔离副本实测）：经代理的 407、502、504 照旧在单趟里记现有的非 200 行（§4.8），本例红（三例都多出该行）。
func TestCoverProxyFallbackOnProxyStatus(t *testing.T) {
	for _, code := range []int{407, 502, 504} {
		t.Run(strconv.Itoa(code), func(t *testing.T) {
			f := newProxyFetch(t)
			cdn, hits, _ := tlsTarget(t, f.ca.leaf(t, "cdn.test"), http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(code)
			}))
			p := startFakeProxy(t, tunnelScript(map[string]string{"cdn.test:443": cdn}))
			useSystemProxy(t, sysProxy(p.Addr))
			if got, _ := fetchCover("https://cdn.test/a.jpg"); !isCoverImage(got) {
				t.Fatalf("应取到直连桩的图片，got %q", short(got))
			}
			if n, h := f.direct.Load(), hits.Load(); n != 1 || h != 1 {
				t.Errorf("直连桩 %d 次、目标 %d 个请求，应为 1、1", n, h)
			}
			logOut := f.log.String()
			want := "failed: got HTTP " + strconv.Itoa(code) + " through the proxy; retrying direct: https://cdn.test/a.jpg"
			if strings.Count(logOut, "retrying direct") != 1 || !strings.Contains(logOut, want) {
				t.Errorf("日志应恰有一行含 %q，got %q", want, logOut)
			}
			if strings.Contains(logOut, "cover download failed: HTTP") {
				t.Errorf("经代理的 %d 不应再打现有的非 200 行，got %q", code, logOut)
			}
		})
	}
}

// 目标给了明确回答即不回落（设计 §4.6 第三、四行，#35、#36）：P 把 cdn.test 接到目标，目标回 404、403、500、503；回 200 但体
// 5 MB+1；回 200、Content-Length 大于实发。
// 预期：都返回空串、直连桩零调用、日志不含 retrying direct。四种非 200 的 FallbackReason 为 non_200，日志是现有的
// cover download failed: HTTP <code>: <url>；超限为 too_large，日志是现有的 cover larger than 一行。
// Content-Length 大于实发：net/http 按 Content-Length 读体，实发不足时读体报 unexpected EOF，单趟走不到 truncated 那一支
// （直连同样如此），实际是「拿到 200 之后读体出错」：FallbackReason 为 http_err，日志是分类行 failed while reading the response。
// 设计第 36 条写的 truncated 在标准库的传输上不可达，本例按实际断言，同属第四行「不回落」。
// 反例：同为非 200 的 407、502、504 回落，见 TestCoverProxyFallbackOnProxyStatus。
//
// 变异自证（隔离副本实测）：任何非 200 都回落（V6），本例红（#35 四例）。
func TestCoverProxyNoFallbackOnTargetAnswer(t *testing.T) {
	const target = "https://cdn.test/a.jpg"
	big := make([]byte, 5*1024*1024+1)
	for _, c := range []struct {
		name    string
		h       http.HandlerFunc
		reason  string
		logLine string
	}{
		{"#35 404", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(404) }, "non_200", "cover download failed: HTTP 404: " + target},
		{"#35 403", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(403) }, "non_200", "cover download failed: HTTP 403: " + target},
		{"#35 500", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(500) }, "non_200", "cover download failed: HTTP 500: " + target},
		{"#35 503", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(503) }, "non_200", "cover download failed: HTTP 503: " + target},
		{"#36 超过 5 MB", func(w http.ResponseWriter, _ *http.Request) { w.Write(big) }, "too_large", "cover larger than 5242880 bytes, sending the URL only: " + target},
		{"#36 Content-Length 大于实发", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "1000")
			w.Write([]byte("partial"))
		}, "http_err", "(system settings) failed: failed while reading the response: " + target},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newProxyFetch(t)
			cdn, _, _ := tlsTarget(t, f.ca.leaf(t, "cdn.test"), c.h)
			p := startFakeProxy(t, tunnelScript(map[string]string{"cdn.test:443": cdn}))
			useSystemProxy(t, sysProxy(p.Addr))
			got, out := fetchCover(target)
			if got != "" || out.FallbackReason != c.reason {
				t.Errorf("返回 %q、FallbackReason %q，应为空串、%s", short(got), out.FallbackReason, c.reason)
			}
			if n := f.direct.Load(); n != 0 {
				t.Errorf("直连桩 %d 次，应为 0（不回落）", n)
			}
			logOut := f.log.String()
			if !strings.Contains(logOut, c.logLine) || strings.Contains(logOut, "retrying direct") {
				t.Errorf("日志应含 %q、不含 retrying direct，got %q", c.logLine, logOut)
			}
		})
	}
}

// 循环重定向到默认策略的上限（10 次）即止、不回落（设计 §4.6 第三行）：此时 client.Do 连同最后一跳的响应（体已关）一起返回错误，
// 最后一跳拿到过响应，不属「没拿到任何 HTTP 响应」。
// 经代理：P 把 cdn.test 接到目标，目标对任何请求回 302 到 https://cdn.test/a 自身。预期返回空串、FallbackReason 为 non_200；
// 目标恰收到 10 个请求（首跳加 9 次跟随，第 10 次跟随被策略拒绝）；直连桩零调用；日志恰一行现有的 cover download failed: HTTP 302: <url>。
// 直连（未配代理）：直连桩对 cdn.test 回 302 到自身。经代理一趟、最后一跳直连：https://cdn.test/a 经 P 回 302 到
// http://img.test/b，直连桩对 img.test 回 302 到自身。这两例照旧：FallbackReason 为 http_err，日志恰一行直连现有的
// cover download failed: 一行（含 stopped after 10 redirects），直连桩依次 10、9 次。
// 反例：拿到过响应的重定向终止不归入 no response through the proxy、不回落；只看最后一跳，最后一跳直连时同直连。跳到明文后直连跳
// 拨号失败没拿到响应（TestCoverProxyRedirectToPlainKeepsDialCheck）不受影响。
//
// 变异自证（隔离副本实测）：单趟不看分派器记下的这一跳状态码、只交回错误，本例红（经代理一例回落、直连桩 1 次、取到图片）。
func TestCoverProxyRedirectLoopNoFallback(t *testing.T) {
	const target = "https://cdn.test/a"
	t.Run("经代理", func(t *testing.T) {
		f := newProxyFetch(t)
		cdn, hits, _ := tlsTarget(t, f.ca.leaf(t, "cdn.test"), http.RedirectHandler(target, http.StatusFound))
		p := startFakeProxy(t, tunnelScript(map[string]string{"cdn.test:443": cdn}))
		useSystemProxy(t, sysProxy(p.Addr))
		checkRedirectEnd(t, f, f.direct, target, "non_200", 0, "cover download failed: HTTP 302: "+target)
		if h := hits.Load(); h != 10 {
			t.Errorf("目标 %d 个请求，应为 10", h)
		}
	})
	t.Run("直连", func(t *testing.T) {
		f := newProxyFetch(t)
		n := useDirectStub(t, stubHosts(t, map[string]string{"cdn.test": target}))
		checkRedirectEnd(t, f, n, target, "http_err", 10, `cover download failed: Get "`+target+`": stopped after 10 redirects`)
	})
	t.Run("经代理一趟、最后一跳直连", func(t *testing.T) {
		f := newProxyFetch(t)
		cdn, _, _ := tlsTarget(t, f.ca.leaf(t, "cdn.test"), http.RedirectHandler("http://img.test/b", http.StatusFound))
		p := startFakeProxy(t, tunnelScript(map[string]string{"cdn.test:443": cdn}))
		useSystemProxy(t, sysProxy(p.Addr))
		n := useDirectStub(t, stubHosts(t, map[string]string{"img.test": "http://img.test/b"}))
		checkRedirectEnd(t, f, n, target, "http_err", 9, `cover download failed: Get "http://img.test/b": stopped after 10 redirects`)
	})
}

// checkRedirectEnd 取 target，断言返回空串、FallbackReason、直连桩次数与日志恰一行含 logLine、不含 retrying direct。
func checkRedirectEnd(t *testing.T, f *proxyFetch, n *atomic.Int32, target, reason string, direct int32, logLine string) {
	t.Helper()
	got, out := fetchCover(target)
	if got != "" || out.FallbackReason != reason {
		t.Errorf("返回 %q、FallbackReason %q，应为空串、%s", short(got), out.FallbackReason, reason)
	}
	if dn := n.Load(); dn != direct {
		t.Errorf("直连桩 %d 次，应为 %d", dn, direct)
	}
	if lines := coverLogLines(f.log.String()); len(lines) != 1 || !strings.Contains(lines[0], logLine) || strings.Contains(lines[0], "retrying direct") {
		t.Errorf("日志应恰一行含 %q、不含 retrying direct，got %q", logLine, lines)
	}
}

// Location 解析不了时同样按非 200 处理、不回落（设计 §4.6 第三行）：client.Do 关掉最后一跳的响应、只返回解析错误，分派器记下
// 每一跳收到的状态码，据此与没拿到响应区分。目标回 302、Location 为 /a%（非法转义）。
// 经代理：P 把 cdn.test 接到目标。预期返回空串、FallbackReason 为 non_200；目标恰收到 1 个请求；直连桩零调用；日志恰一行现有的
// cover download failed: HTTP 302: <url>，不含解析错误原文。
// 直连（未配代理）：直连桩对 cdn.test 回同样的 302。经代理一趟、最后一跳直连：https://cdn.test/a 经 P 回 302 到 http://img.test/b，
// 直连桩对 img.test 回同样的 302。这两例照旧：FallbackReason 为 http_err，日志恰一行直连现有的 cover download failed: 一行
// （含 failed to parse Location header），直连桩各 1 次。
// 反例：首跳经代理拿到 302、次跳经代理没拿到响应（P 对 img.test 回 403）照常回落：状态码按跳记，次跳开始即清除。
//
// 变异自证（隔离副本实测）：单趟只认与错误一起返回的响应、不看分派器记下的状态码，本例红（经代理一例回落、直连桩 1 次、取到图片；
// TestCoverProxyRedirectLoopNoFallback 照绿）。
// 变异自证（隔离副本实测）：分派器每跳开始不清除状态码，本例红（反例一例按 HTTP 302 记、不回落）。
func TestCoverProxyBadLocationNoFallback(t *testing.T) {
	const target = "https://cdn.test/a"
	const badLoc = "/a%"
	t.Run("经代理", func(t *testing.T) {
		f := newProxyFetch(t)
		cdn, hits, _ := tlsTarget(t, f.ca.leaf(t, "cdn.test"), http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Location", badLoc)
			w.WriteHeader(http.StatusFound)
		}))
		p := startFakeProxy(t, tunnelScript(map[string]string{"cdn.test:443": cdn}))
		useSystemProxy(t, sysProxy(p.Addr))
		checkRedirectEnd(t, f, f.direct, target, "non_200", 0, "cover download failed: HTTP 302: "+target)
		if h := hits.Load(); h != 1 {
			t.Errorf("目标 %d 个请求，应为 1", h)
		}
		if logOut := f.log.String(); strings.Contains(logOut, "Location") || strings.Contains(logOut, "escape") {
			t.Errorf("日志不应含解析错误原文，got %q", logOut)
		}
	})
	t.Run("直连", func(t *testing.T) {
		f := newProxyFetch(t)
		n := useDirectStub(t, stubHosts(t, map[string]string{"cdn.test": badLoc}))
		checkRedirectEnd(t, f, n, target, "http_err", 1, `cover download failed: Get "`+target+`": failed to parse Location header`)
	})
	t.Run("经代理一趟、最后一跳直连", func(t *testing.T) {
		f := newProxyFetch(t)
		cdn, _, _ := tlsTarget(t, f.ca.leaf(t, "cdn.test"), http.RedirectHandler("http://img.test/b", http.StatusFound))
		p := startFakeProxy(t, tunnelScript(map[string]string{"cdn.test:443": cdn}))
		useSystemProxy(t, sysProxy(p.Addr))
		n := useDirectStub(t, stubHosts(t, map[string]string{"img.test": badLoc}))
		checkRedirectEnd(t, f, n, target, "http_err", 1, `cover download failed: Get "http://img.test/b": failed to parse Location header`)
	})
	t.Run("反例：次跳经代理没拿到响应仍回落", func(t *testing.T) {
		f := newProxyFetch(t)
		cdn, _, _ := tlsTarget(t, f.ca.leaf(t, "cdn.test"), http.RedirectHandler("https://img.test/b", http.StatusFound))
		p := startFakeProxy(t, tunnelScript(map[string]string{"cdn.test:443": cdn}))
		useSystemProxy(t, sysProxy(p.Addr))
		if got, _ := fetchCover(target); !isCoverImage(got) {
			t.Fatalf("应回落取到直连桩的图片，got %q", short(got))
		}
		if n := f.direct.Load(); n != 1 {
			t.Errorf("直连桩 %d 次，应为 1", n)
		}
		if logOut, want := f.log.String(), "failed: proxy refused the tunnel (HTTP 403); retrying direct: "+target; !strings.Contains(logOut, want) {
			t.Errorf("日志应含 %q，got %q", want, logOut)
		}
	})
}

// 代理挂起时预算用尽、不回落（设计 §4.5 第二条、§4.6 末两行，#37）：P 接受连接、不回 CONNECT，预算 300 ms。
// 预期：250～700 ms 内返回空串；直连桩零调用；日志恰一行
// cover download via proxy http://<P> (system settings) failed: timed out: <url>，不含错误原文（deadline、Client.Timeout）。
// 反例：不另设代理时限，不为挂起的代理提前切到直连。
//
// 变异自证（隔离副本实测）：经代理那一跳的失败行代入下层错误原文（V27），本例红（日志带 context deadline exceeded）。
func TestCoverProxyHangUsesBudget(t *testing.T) {
	f := newProxyFetch(t)
	p := startFakeProxy(t, func(string) proxyAction { return proxyAction{hang: true} })
	useSystemProxy(t, sysProxy(p.Addr))
	start := time.Now()
	got, _ := FetchCoverBase64ContextWithOutcome(context.Background(), "Test", "https://cdn.test/a.jpg", 300*time.Millisecond)
	elapsed := time.Since(start)
	if got != "" || elapsed < 250*time.Millisecond || elapsed >= 700*time.Millisecond {
		t.Errorf("%v 后返回 %q，应在 250～700 ms 内返回空串", elapsed, short(got))
	}
	if n := f.direct.Load(); n != 0 {
		t.Errorf("直连桩 %d 次，应为 0", n)
	}
	lines := coverLogLines(f.log.String())
	want := "cover download via proxy http://" + p.Addr + " (system settings) failed: timed out: https://cdn.test/a.jpg"
	if len(lines) != 1 || !strings.Contains(lines[0], want) {
		t.Errorf("日志应恰一行 %q，got %q", want, lines)
	}
	for _, raw := range []string{"deadline", "Client.Timeout"} {
		if strings.Contains(f.log.String(), raw) {
			t.Errorf("日志不应含错误原文 %q，got %q", raw, lines)
		}
	}
}

// 两趟共用一份预算（设计 §4.5 第一条，#38）：P 在 400 ms 后对 CONNECT 回 403（回落），直连桩挂到期限，预算 500 ms。
// 预期：返回空串；总耗时 < 700 ms（两趟各给满额时约 900 ms）；直连桩 1 次。
//
// 变异自证（隔离副本实测）：两趟各给满额超时（V10，回落那一趟的请求改带调用方的 ctx），本例红（约 1.05 s 返回）。
func TestCoverProxySharedBudget(t *testing.T) {
	f := newProxyFetch(t)
	p := startFakeProxy(t, func(string) proxyAction { return proxyAction{delay: 400 * time.Millisecond, status: 403} })
	useSystemProxy(t, sysProxy(p.Addr))
	n := useDirectStub(t, stubHang)
	start := time.Now()
	got, _ := FetchCoverBase64ContextWithOutcome(context.Background(), "Test", "https://cdn.test/a.jpg", 500*time.Millisecond)
	elapsed := time.Since(start)
	if got != "" || elapsed >= 700*time.Millisecond {
		t.Errorf("%v 后返回 %q，应在 700 ms 内返回空串", elapsed, short(got))
	}
	if dn := n.Load(); dn != 1 {
		t.Errorf("直连桩 %d 次，应为 1", dn)
	}
	if logOut := f.log.String(); !strings.Contains(logOut, "retrying direct") {
		t.Errorf("日志应有回落行，got %q", logOut)
	}
}

// ctxBlockBody 第一次 Read 交出一段字节，之后发信号、阻塞到 ctx 结束（#43 读体期间取消）。
type ctxBlockBody struct {
	ctx    context.Context
	signal func()
	reads  int
}

func (b *ctxBlockBody) Read(p []byte) (int, error) {
	b.reads++
	if b.reads == 1 {
		return copy(p, "partial-image-bytes"), nil
	}
	b.signal()
	<-b.ctx.Done()
	return 0, b.ctx.Err()
}

func (b *ctxBlockBody) Close() error { return nil }

// 调用方取消时整次调用不打日志（设计 §4.5、§4.8 输出时机，#39、#40、#41、#43；同 coverfetch_test.go 的 cancel_before_headers、
// cancel_during_body_read）。
// #39：P 把 cdn.test 接到目标，目标收到请求后不回响应头，处理函数发信号后取消。
// #40：目标写出响应头与一段体并 Flush，100 ms 后发信号、挂住，收到信号即取消。经代理时测不到客户端何时进入读体（代理传输不设
// seam），以 Flush 之后等 100 ms 近似。
// #41：ProxyServer 为 gopher://127.0.0.1:1（看不懂，直连，暂存了「not understood」一行），直连桩被调用后挂住时取消。
// #43：代理不在听（立即回落，暂存了回落行）；a) 直连桩被调用后挂住时取消；b) 直连桩回 200 头与一段体，第二次 Read 时取消。
// 预期：每例取消后 500 ms 内返回空串与 CoverActionNone；日志整个为空；直连桩：#39、#40 零调用，#41、#43 恰 1 次。
// 反例：取消不触发回落（#39、#40）；回落之后的取消把回落行一并丢弃（#43）。
//
// 变异自证（隔离副本实测）：回落不看调用方取消（V8：去掉第一趟之后的取消复查，且单趟把经代理那一跳的取消当作代理错误交回），
// 本例红（#39 直连桩被调用；另 #40、#41 日志非空）。只去掉第一趟之后的复查，本例同样红（#39、#40、#41 打出暂存的行）；只调换
// 单趟里的判定次序，本例绿（第一趟之后的复查按 ctx 截住）。
// 变异自证（隔离副本实测）：发请求之前输出路线日志（V28），本例红（#39、#40，另 #43 两例）。
// 变异自证（隔离副本实测）：调用方取消后仍输出暂存的说明（V29），本例红（#41）。
// 变异自证（隔离副本实测）：回落之前先输出暂存区（V30），本例红（#43 两例）。
// 变异自证（隔离副本实测）：回落那一趟之后不复查调用方取消，本例红（#43 两例）。
func TestCoverProxyCancelSilences(t *testing.T) {
	check := func(t *testing.T, f *proxyFetch, uri string, out CoverOutcome, d time.Duration) {
		t.Helper()
		if uri != "" || out != (CoverOutcome{Action: CoverActionNone}) || d >= 500*time.Millisecond {
			t.Errorf("取消后 %v 返回 %q、%+v，应在 500 ms 内返回空串与 CoverActionNone", d, short(uri), out)
		}
		if logOut := f.log.String(); logOut != "" {
			t.Errorf("调用方取消，日志应为空，got %q", logOut)
		}
	}
	// target 起 cdn.test 目标（处理函数 h 在 release 关闭或请求结束时返回），P 把 cdn.test 接过去，系统代理指向 P。
	viaProxy := func(t *testing.T, f *proxyFetch, h func(w http.ResponseWriter, r *http.Request, release <-chan struct{})) {
		release := make(chan struct{})
		cdn, _, _ := tlsTarget(t, f.ca.leaf(t, "cdn.test"), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			h(w, r, release)
		}))
		t.Cleanup(func() { close(release) }) // 先于 tlsTarget 的 srv.Close 执行
		p := startFakeProxy(t, tunnelScript(map[string]string{"cdn.test:443": cdn}))
		useSystemProxy(t, sysProxy(p.Addr))
	}
	t.Run("#39 响应头之前", func(t *testing.T) {
		f := newProxyFetch(t)
		started, signal := signalOnce()
		viaProxy(t, f, func(_ http.ResponseWriter, r *http.Request, release <-chan struct{}) {
			signal()
			select {
			case <-r.Context().Done():
			case <-release:
			}
		})
		uri, out, d := fetchCancelAfter(t, "https://cdn.test/a.jpg", started)
		check(t, f, uri, out, d)
		if n := f.direct.Load(); n != 0 {
			t.Errorf("直连桩 %d 次，应为 0（取消不回落）", n)
		}
	})
	t.Run("#40 读体期间", func(t *testing.T) {
		f := newProxyFetch(t)
		started, signal := signalOnce()
		viaProxy(t, f, func(w http.ResponseWriter, r *http.Request, release <-chan struct{}) {
			w.Header().Set("Content-Type", "image/jpeg")
			w.WriteHeader(http.StatusOK)
			w.Write([]byte("partial-image-bytes"))
			w.(http.Flusher).Flush()
			time.AfterFunc(100*time.Millisecond, signal)
			select {
			case <-r.Context().Done():
			case <-release:
			}
		})
		uri, out, d := fetchCancelAfter(t, "https://cdn.test/a.jpg", started)
		check(t, f, uri, out, d)
		if n := f.direct.Load(); n != 0 {
			t.Errorf("直连桩 %d 次，应为 0（取消不回落）", n)
		}
	})
	t.Run("#41 看不懂的设置", func(t *testing.T) {
		f := newProxyFetch(t)
		useSystemProxy(t, sysProxy("gopher://127.0.0.1:1"))
		started, signal := signalOnce()
		n := useDirectStub(t, func(r *http.Request) (*http.Response, error) { signal(); return stubHang(r) })
		uri, out, d := fetchCancelAfter(t, "https://cdn.test/a.jpg", started)
		check(t, f, uri, out, d)
		if dn := n.Load(); dn != 1 {
			t.Errorf("直连桩 %d 次，应为 1", dn)
		}
	})
	for _, c := range []struct {
		name string
		stub func(signal func()) func(*http.Request) (*http.Response, error)
	}{
		{"#43a 回落后响应头之前", func(signal func()) func(*http.Request) (*http.Response, error) {
			return func(r *http.Request) (*http.Response, error) { signal(); return stubHang(r) }
		}},
		{"#43b 回落后读体期间", func(signal func()) func(*http.Request) (*http.Response, error) {
			return func(r *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK, Status: "200 OK", Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
					Header:  http.Header{"Content-Type": {"image/jpeg"}},
					Body:    &ctxBlockBody{ctx: r.Context(), signal: signal},
					Request: r,
				}, nil
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newProxyFetch(t)
			useSystemProxy(t, sysProxy(deadAddr(t)))
			started, signal := signalOnce()
			n := useDirectStub(t, c.stub(signal))
			uri, out, d := fetchCancelAfter(t, "https://cdn.test/a.jpg", started)
			check(t, f, uri, out, d)
			if dn := n.Load(); dn != 1 {
				t.Errorf("直连桩 %d 次，应恰为 1", dn)
			}
		})
	}
}

// 回落之后直连也失败（设计 §4.8 输出时机，#42）：代理不在听，直连桩返回错误 direct stub failed。
// 预期：返回空串；日志恰两行，依次是回落行（含 retrying direct）与直连现有的失败行（含 cover download failed: 与
// direct stub failed）。
// 反例：现有格式的行同进暂存区，不先于回落行输出。
//
// 变异自证（隔离副本实测）：现有格式的行不进暂存区、直接输出（V31），本例红（两行次序颠倒）。
func TestCoverProxyFallbackLogOrder(t *testing.T) {
	f := newProxyFetch(t)
	useSystemProxy(t, sysProxy(deadAddr(t)))
	useDirectStub(t, stubErr)
	if got, _ := fetchCover("https://cdn.test/a.jpg"); got != "" {
		t.Fatalf("应返回空串，got %q", short(got))
	}
	lines := coverLogLines(f.log.String())
	if len(lines) != 2 || !strings.Contains(lines[0], "retrying direct") ||
		!strings.Contains(lines[1], "cover download failed: ") || !strings.Contains(lines[1], "direct stub failed") {
		t.Errorf("日志应恰两行：回落行、直连的失败行，got %q", lines)
	}
}

// ProxyServer 按协议分项（设计 §4.1、§4.3，#8）：http=127.0.0.1:P1;https=127.0.0.1:P2，P2 对 CONNECT 回 403；
// https://cdn.test/a.jpg 与 http://cdn.test/a.jpg 各取一次。
// 预期：https 目标：P2 收到 CONNECT cdn.test:443，随后回落、直连桩 1 次、取到图片；明文目标：直连桩再 1 次、取到图片。
// 反例：P1 始终零连接（https 目标不取 http= 项，明文目标不经代理）；明文目标也不经 P2（P2 只有 https 那一个连接、没有明文请求）。
//
// 变异自证（隔离副本实测）：https 目标取了 http= 项（V17），本例红（P1 收到连接）。
// 变异自证（隔离副本实测）：明文 http 的一跳也按设置经代理（V18），本例红（明文目标经 P2）。
func TestCoverProxyPerSchemeEntries(t *testing.T) {
	f := newProxyFetch(t)
	p1 := startFakeProxy(t, tunnelScript(f.routes))
	p2 := statusProxy(t, 403)
	useSystemProxy(t, sysProxy("http="+p1.Addr+";https="+p2.Addr))
	if got, _ := fetchCover("https://cdn.test/a.jpg"); !isCoverImage(got) {
		t.Fatalf("https：应取到图片，got %q", short(got))
	}
	if got, n := p2.Connects(), f.direct.Load(); !slices.Equal(got, []string{"cdn.test:443"}) || n != 1 {
		t.Errorf("https：P2 收到 CONNECT %v、直连桩 %d 次，应为 [cdn.test:443]、1", got, n)
	}
	if got, _ := fetchCover("http://cdn.test/a.jpg"); !isCoverImage(got) {
		t.Fatalf("明文：应取到图片，got %q", short(got))
	}
	if n := f.direct.Load(); n != 2 {
		t.Errorf("明文：直连桩累计 %d 次，应为 2", n)
	}
	if n1, n2, plain := p1.Conns(), p2.Conns(), p2.Plain(); n1 != 0 || n2 != 1 || len(plain) != 0 {
		t.Errorf("P1 %d 个连接、P2 %d 个连接、P2 明文请求 %v，应为 0、1、[]", n1, n2, plain)
	}
}

// 只有 socks= 项时按 SOCKS5 连，失败即回落（设计 §4.3 末段，#10）：ProxyServer 为 socks=127.0.0.1:S，S 读到首字节即断开。
// 预期：S 的首字节是 0x05（SOCKS5 问候）；回落、直连桩 1 次、取到图片；回落行的代理写作 socks5://127.0.0.1:S，分类为
// no response through the proxy。
//
// 变异自证（隔离副本实测）：socks= 补成 http://（V16），本例红（S 首字节 0x43）。
func TestCoverProxySocksOnly(t *testing.T) {
	f := newProxyFetch(t)
	s := startFakeProxy(t, func(string) proxyAction { return proxyAction{closeNow: true} })
	useSystemProxy(t, sysProxy("socks="+s.Addr))
	if got, _ := fetchCover("https://cdn.test/a.jpg"); !isCoverImage(got) {
		t.Fatalf("应取到图片，got %q", short(got))
	}
	if got, n := s.FirstBytes(), f.direct.Load(); !slices.Equal(got, []byte{0x05}) || n != 1 {
		t.Errorf("S 首字节 %x、直连桩 %d 次，应为 05、1", got, n)
	}
	want := "cover download via proxy socks5://" + s.Addr + " (system settings) failed: no response through the proxy; retrying direct"
	if logOut := f.log.String(); !strings.Contains(logOut, want) {
		t.Errorf("日志应含 %q，got %q", want, logOut)
	}
}

// 回落后的直连重试强制直连（设计 §4.5、§4.6，#30）：P 对 CONNECT 回 502；直连桩对 https://cdn.test/a 回 302 到
// https://img.test/b（按设置本应经 P）、对 img.test 回图片。
// 预期：取到图片；直连桩 2 次（两跳都直连）；P 恰 1 个连接（只有第一趟的首跳）。
//
// 变异自证（隔离副本实测）：回落后的直连重试仍按设置选路（V21），本例红（首跳又经 P、回 502，返回空串）。
func TestCoverProxyFallbackForcesDirect(t *testing.T) {
	newProxyFetch(t)
	p := statusProxy(t, 502)
	useSystemProxy(t, sysProxy(p.Addr))
	n := useDirectStub(t, stubHosts(t, map[string]string{"cdn.test": "https://img.test/b"}))
	if got, _ := fetchCover("https://cdn.test/a"); !isCoverImage(got) {
		t.Fatalf("应取到图片，got %q", short(got))
	}
	if dn, pn := n.Load(), p.Conns(); dn != 2 || pn != 1 {
		t.Errorf("直连桩 %d 次、P %d 个连接，应为 2、1", dn, pn)
	}
}

// 代理侧解析被引到本机（设计 §4.7.3、§5.5，#51）：本机解析 rebind.test 得公网地址 203.0.113.12，P 把 CONNECT rebind.test:443
// 接到本地一个 TLS 服务，模拟代理侧解析到本机；它的处理函数回特征串 INTERNAL-ONLY。a) 证书由测试根签给 cdn.test；
// b) 证书由另一个不受信任的根签给 rebind.test。
// 预期：两例都证书校验失败：该服务零请求、至少 1 个 TCP 连接；回落（直连桩 1 次、取到图片）；回落行分类为
// no response through the proxy；日志不含 INTERNAL-ONLY。
//
// 变异自证（隔离副本实测）：代理传输关闭证书校验（V32），本例红（两例该服务都收到 1 个请求，不回落）。
func TestCoverProxyRebindCertFails(t *testing.T) {
	for _, c := range []struct {
		name string
		cert func(t *testing.T, f *proxyFetch) tls.Certificate
	}{
		{"a 测试根签给 cdn.test", func(t *testing.T, f *proxyFetch) tls.Certificate { return f.ca.leaf(t, "cdn.test") }},
		{"b 另一个根签给 rebind.test", func(t *testing.T, _ *proxyFetch) tls.Certificate { return newTestCA(t).leaf(t, "rebind.test") }},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newProxyFetch(t)
			addr, hits, conns := tlsTarget(t, c.cert(t, f), http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Write([]byte("INTERNAL-ONLY"))
			}))
			p := startFakeProxy(t, tunnelScript(map[string]string{"rebind.test:443": addr}))
			useSystemProxy(t, sysProxy(p.Addr))
			if got, _ := fetchCover("https://rebind.test/a.jpg"); !isCoverImage(got) {
				t.Fatalf("应回落取到直连桩的图片，got %q", short(got))
			}
			eventually(t, "该服务收到 TCP 连接", func() bool { return conns.Load() >= 1 })
			if h, n := hits.Load(), f.direct.Load(); h != 0 || n != 1 {
				t.Errorf("该服务 %d 个请求、直连桩 %d 次，应为 0、1", h, n)
			}
			logOut := f.log.String()
			if !strings.Contains(logOut, "failed: no response through the proxy; retrying direct") || strings.Contains(logOut, "INTERNAL-ONLY") {
				t.Errorf("日志应含 no response through the proxy 的回落行、不含 INTERNAL-ONLY，got %q", logOut)
			}
		})
	}
}

// 回落的直连保留拨号检查（设计 §4.7.1、§4.7.3，#53）：本机解析 seam 把 localhost 答为 203.0.113.14（模拟校验时答公网；回落的
// 直连由系统解析，得回环）；P 对 CONNECT 回 502；直连用生产客户端；127.0.0.1:L 上起 TLS 服务；目标 https://localhost:L/a.jpg。
// 预期：返回空串；L 零连接；P 恰收到 CONNECT localhost:L；日志恰两行，依次是回落行与直连现有的 cover download failed: 一行。
// 反例：回落不让直连免于拨号检查。
//
// 变异自证（隔离副本实测）：回落用的直连客户端不做拨号检查（V23），本例红（L 收到连接）。
func TestCoverFallbackKeepsDialCheck(t *testing.T) {
	f := newProxyFetchProdDirect(t)
	useResolver(t, map[string][]string{"localhost": {"203.0.113.14"}})
	lAddr, _, lConns := tlsTarget(t, f.ca.leaf(t, "localhost", "127.0.0.1"), coverImageHandler(t))
	_, lPort, _ := net.SplitHostPort(lAddr)
	p := statusProxy(t, 502)
	useSystemProxy(t, sysProxy(p.Addr))
	if got, _ := fetchCover("https://localhost:" + lPort + "/a.jpg"); got != "" {
		t.Fatalf("应返回空串，got %q", short(got))
	}
	if got := p.Connects(); !slices.Equal(got, []string{"localhost:" + lPort}) {
		t.Errorf("P 收到 CONNECT %v，应为 [localhost:%s]", got, lPort)
	}
	if n := lConns.Load(); n != 0 {
		t.Errorf("L 收到 %d 个连接，应为 0", n)
	}
	lines := coverLogLines(f.log.String())
	if len(lines) != 2 || !strings.Contains(lines[0], "failed: proxy refused the tunnel (HTTP 502); retrying direct") ||
		!strings.Contains(lines[1], "cover download failed: ") {
		t.Errorf("日志应恰两行：回落行、直连现有的失败行，got %q", lines)
	}
}

// 代理回的状态短语不进日志（设计 §4.8 凭据与原文，#56）：环境变量代理 http://u5er-x:s3cret-x@127.0.0.1:P，P 对 CONNECT 回
// HTTP/1.1 407 auth failed for u5er-x:s3cret-x；直连桩返回错误。
// 预期：整个日志不含 u5er-x、s3cret-x；回落行分类为 proxy refused the tunnel (HTTP 407)，代理写作 http://127.0.0.1:P；直连桩 1 次。
//
// 变异自证（隔离副本实测）：经代理那一跳的失败行代入下层错误原文（V27），本例红（回落行带出状态短语）。
func TestCoverProxyTunnelPhraseNotLogged(t *testing.T) {
	f := newProxyFetch(t)
	p := startFakeProxy(t, func(string) proxyAction {
		return proxyAction{status: 407, phrase: "auth failed for u5er-x:s3cret-x"}
	})
	useEnvProxy(t, envFixed(mustParseURL(t, "http://u5er-x:s3cret-x@"+p.Addr)))
	n := useDirectStub(t, stubErr)
	fetchCover("https://cdn.test/a.jpg")
	logOut := f.log.String()
	for _, cred := range []string{"u5er-x", "s3cret-x"} {
		if strings.Contains(logOut, cred) {
			t.Errorf("日志不应含 %q，got %q", cred, logOut)
		}
	}
	want := "cover download via proxy http://" + p.Addr + " (environment variables) failed: proxy refused the tunnel (HTTP 407); retrying direct"
	if !strings.Contains(logOut, want) {
		t.Errorf("日志应含 %q，got %q", want, logOut)
	}
	if dn := n.Load(); dn != 1 {
		t.Errorf("直连桩 %d 次，应为 1", dn)
	}
}
