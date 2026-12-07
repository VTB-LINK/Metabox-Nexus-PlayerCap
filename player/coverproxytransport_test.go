package player

// 本文件只测封面经代理下载的两块底层（#130 设计 §4.7.2）：交给代理之前的目标校验 checkCoverProxyTarget，与代理传输
// newCoverProxyTransport（拨号只许拨代理地址、记下失败信号、始终校验证书）。尚未接入下载，端到端的用例在 T5、T6。

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"net/http"
	"slices"
	"testing"
	"time"
)

// proxyTestClient 是经 tr 发请求的客户端，期限 5 s，只防用例挂死。
func proxyTestClient(tr *http.Transport) *http.Client {
	return &http.Client{Transport: tr, Timeout: 5 * time.Second}
}

// okHandler 回 200 与固定的体。
var okHandler = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("ok")) })

// tunnelScript 把 CONNECT 目标按 m 接到本地监听，m 里没有的回 403。
func tunnelScript(m map[string]string) func(string) proxyAction {
	return func(target string) proxyAction {
		if a, ok := m[target]; ok {
			return proxyAction{tunnel: a}
		}
		return proxyAction{status: http.StatusForbidden}
	}
}

// 交给代理之前校验目标主机（设计 §4.7.2 第 1 条，#44 的单元层）：IP 字面量按 isBlockedCoverIP；数字形主机名拒绝；其余本机
// 解析，失败或为空即拒、任一结果命中即拒。拒绝一律返回 errCoverBlockedAddr（第 3 条）。默认解析表见 useResolver。
// 预期：回环、内网、CGNAT、本网络、链路本地的 IP 字面量（含 IPv6 回环与 IPv4 映射回环）拒绝；解析得回环的主机名（含大写、
// 尾点）拒绝；解析出公网与内网各一个地址的拒绝；解析不出的、解析结果为空的拒绝；数字形主机名即使本机解析得公网地址也拒绝；
// 空主机名拒绝。
// 反例：解析得公网地址的主机名、公网 IPv4 与 IPv6 字面量放行；IP 字面量不经解析（203.0.113.10 不在解析表里照样放行）。
// 另：解析挂起时受调用方 ctx 的期限约束，到期即拒绝。
//
// 变异自证（隔离副本实测）：本机解析失败当作通过（V3，单元层），本例红（nx.test、空主机名、解析到期三处）。
// 变异自证（隔离副本实测）：只校验解析结果的第一个地址（V4，单元层），本例红（mixed.test）。
// 变异自证（隔离副本实测）：去掉数字形主机名判定（V5，单元层），本例红（2130706433、0x7f.1、127.1）。
// 变异自证（隔离副本实测）：解析结果为空当作通过（§4.7.2 第 1 条），本例红（empty.test）。
// 变异自证（隔离副本实测）：IP 字面量不查 isBlockedCoverIP（§4.7.2 第 1 条），本例红（九个内网字面量）。
// 变异自证（隔离副本实测）：解析改用 context.Background()、不受期限约束（§4.7.2 第 1 条），本例红（2 s 才返回且放行）。
func TestCheckCoverProxyTarget(t *testing.T) {
	useResolver(t, map[string][]string{"empty.test": {}})
	ctx := context.Background()
	for _, host := range []string{
		"127.0.0.1", "::1", "::ffff:127.0.0.1", "10.0.0.5", "172.16.0.1", "192.168.1.1", "100.64.0.1", "0.1.2.3",
		"169.254.169.254", "localhost", "LOCALHOST.", "evil.test", "mixed.test", "nx.test", "empty.test",
		"2130706433", "0x7f.1", "127.1", "",
	} {
		if err := checkCoverProxyTarget(ctx, host); !errors.Is(err, errCoverBlockedAddr) {
			t.Errorf("checkCoverProxyTarget(%q) = %v，应拒绝（errCoverBlockedAddr）", host, err)
		}
	}
	for _, host := range []string{"cdn.test", "img.test", "203.0.113.10", "2001:db8::1"} {
		if err := checkCoverProxyTarget(ctx, host); err != nil {
			t.Errorf("checkCoverProxyTarget(%q) = %v，应放行", host, err)
		}
	}

	orig := coverLookupIPAddr
	t.Cleanup(func() { coverLookupIPAddr = orig })
	coverLookupIPAddr = func(ctx context.Context, _ string) ([]net.IPAddr, error) {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(2 * time.Second): // 不受期限约束时的兜底，免得用例挂死
			return []net.IPAddr{{IP: net.ParseIP("203.0.113.10")}}, nil
		}
	}
	dctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := checkCoverProxyTarget(dctx, "cdn.test")
	if d := time.Since(start); d >= 300*time.Millisecond {
		t.Errorf("解析挂起、期限 100 ms：%v 才返回，应在 300 ms 内", d)
	}
	if !errors.Is(err, errCoverBlockedAddr) {
		t.Errorf("解析到期：checkCoverProxyTarget = %v，应拒绝（errCoverBlockedAddr）", err)
	}
}

// 代理传输的拨号只许拨本次代理的规范地址（设计 §4.7.2 第 2 条，#49、Review Focus 第 3 条）：别的地址一律返回
// errCoverProxyDialRefused、不建连，也不记作拨代理失败。它与目标被拒的 errCoverBlockedAddr 是两个哨兵（主会话核定：
// 前者归「代理连不上」、后者归「目标被拒」，归类不依赖出错位置）。
// 预期：代理 http://127.0.0.1:P 的传输拨另一个在听的 127.0.0.1:L 与公网 203.0.113.10:443 都被拒，L 收不到连接；拨 P 成功。
// 反例：代理写成主机名（http://localhost:P）时按规范地址字符串比对，照常放行、经它取到 https 目标（不因先解析再比对而误拒）；
// socks5、socks5h、https 三种代理照常拨到代理（首字节分别是 SOCKS5 问候 0x05、TLS 握手 0x16），不被当作非代理地址；
// 拨号限制的拒绝不是 errCoverBlockedAddr。
// 另（T1 留下的方向）：代理主机名为非 ASCII 时，net/http 拨的是转成 punycode 的地址（transport.go 的 canonicalAddr），
// 与本方不转换的规范地址对不上，拨号被拒（errCoverProxyDialRefused，不记拨代理失败），代理收不到连接。
//
// 变异自证（隔离副本实测）：去掉拨号函数的地址限制（V24），本例红（两个非代理地址拨通、L 收到连接，非 ASCII 一例未被拒）。
// 变异自证（隔离副本实测）：拒绝拨非代理地址时也记作拨代理失败（§4.8 失败分类），本例红（主用例与非 ASCII 一例）。
// 变异自证（隔离副本实测）：拨号限制改回返回 errCoverBlockedAddr（主会话核定前的写法），本例红（主用例与非 ASCII 一例）。
func TestCoverProxyTransportDialsOnlyProxy(t *testing.T) {
	p := startFakeProxy(t, func(string) proxyAction { return proxyAction{} })
	lAddr, _, lConns := plainTarget(t, okHandler)
	var sig coverHopSignals
	tr := newCoverProxyTransport(p.URL, &sig)
	t.Cleanup(tr.CloseIdleConnections)
	for _, addr := range []string{lAddr, "203.0.113.10:443"} {
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		c, err := tr.DialContext(ctx, "tcp", addr)
		cancel()
		if c != nil {
			c.Close()
		}
		if !errors.Is(err, errCoverProxyDialRefused) || errors.Is(err, errCoverBlockedAddr) {
			t.Errorf("拨非代理地址 %s：err = %v，应为 errCoverProxyDialRefused（不是 errCoverBlockedAddr）", addr, err)
		}
	}
	if sig.dialFailed.Load() {
		t.Error("拒绝拨非代理地址不应记作拨代理失败")
	}
	time.Sleep(50 * time.Millisecond) // 给 L 的接受循环一点时间，若真被拨了能记上
	if n := lConns.Load(); n != 0 {
		t.Errorf("非代理地址 L 收到 %d 个连接，应为 0", n)
	}
	c, err := tr.DialContext(context.Background(), "tcp", p.Addr)
	if err != nil {
		t.Fatalf("拨代理地址 %s 应成功：%v", p.Addr, err)
	}
	c.Close()
	eventually(t, "假代理收到 1 个连接", func() bool { return p.Conns() == 1 })

	t.Run("主机名形代理", func(t *testing.T) {
		ca := newTestCA(t)
		useRootCAs(t, ca.pool())
		tAddr, hits, _ := tlsTarget(t, ca.leaf(t, "cdn.test"), okHandler)
		hp := startFakeProxy(t, tunnelScript(map[string]string{"cdn.test:443": tAddr}))
		_, port, _ := net.SplitHostPort(hp.Addr)
		var hsig coverHopSignals
		htr := newCoverProxyTransport(mustParseURL(t, "http://localhost:"+port), &hsig)
		t.Cleanup(htr.CloseIdleConnections)
		resp, err := proxyTestClient(htr).Get("https://cdn.test/a.jpg")
		if err != nil {
			t.Fatalf("经主机名形代理 localhost:%s 应取到目标：%v", port, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || hits.Load() != 1 || !slices.Equal(hp.Connects(), []string{"cdn.test:443"}) {
			t.Errorf("状态码 %d、目标 hits %d、CONNECT %v，应为 200、1、[cdn.test:443]", resp.StatusCode, hits.Load(), hp.Connects())
		}
	})

	t.Run("socks5、socks5h、https 代理照常拨到代理", func(t *testing.T) {
		sp := startFakeProxy(t, func(string) proxyAction { return proxyAction{closeNow: true} })
		for _, scheme := range []string{"socks5", "socks5h", "https"} {
			var ssig coverHopSignals
			str := newCoverProxyTransport(mustParseURL(t, scheme+"://"+sp.Addr), &ssig)
			_, err := proxyTestClient(str).Get("https://cdn.test/a.jpg")
			str.CloseIdleConnections()
			if err == nil || errors.Is(err, errCoverProxyDialRefused) || ssig.dialFailed.Load() {
				t.Errorf("%s 代理：err = %v、dialFailed = %v，应拨通代理后因代理断开而出错，不是拒绝拨号", scheme, err, ssig.dialFailed.Load())
			}
		}
		if got, want := sp.FirstBytes(), []byte{0x05, 0x05, 0x16}; !slices.Equal(got, want) {
			t.Errorf("各连接首字节 %x，应为 %x", got, want)
		}
	})

	t.Run("非 ASCII 主机名的代理被拒", func(t *testing.T) {
		np := startFakeProxy(t, func(string) proxyAction { return proxyAction{} })
		_, port, _ := net.SplitHostPort(np.Addr)
		var nsig coverHopSignals
		ntr := newCoverProxyTransport(mustParseURL(t, "http://bücher.test:"+port), &nsig)
		t.Cleanup(ntr.CloseIdleConnections)
		_, err := proxyTestClient(ntr).Get("https://cdn.test/a.jpg")
		if !errors.Is(err, errCoverProxyDialRefused) || errors.Is(err, errCoverBlockedAddr) || nsig.dialFailed.Load() || nsig.tunnelCode.Load() != 0 {
			t.Errorf("err = %v、dialFailed = %v、tunnelCode = %d，应为 errCoverProxyDialRefused（不是 errCoverBlockedAddr）、false、0", err, nsig.dialFailed.Load(), nsig.tunnelCode.Load())
		}
		if n := np.Conns(); n != 0 {
			t.Errorf("假代理收到 %d 个连接，应为 0", n)
		}
	})
}

// 代理传输经 CONNECT 隧道与目标做 TLS，始终校验证书（设计 §4.7.2 第 4 条，#51 的单元层）：根证书只经 seam 换。
// 预期：根证书 seam 为测试根时取到目标（200），目标处理函数收到 1 个请求，代理收到 CONNECT cdn.test:443、首字节为 'C'
// （明文 CONNECT，不是 TLS 握手）；传输的 InsecureSkipVerify 为假、ClientSessionCache 为 nil。
// 反例：seam 为 nil（系统根证书）时同一目标证书校验失败，隧道建成但目标处理函数收不到请求。
//
// 变异自证（隔离副本实测）：代理传输设 InsecureSkipVerify: true（V32，单元层），本例红（白盒一行与系统根一例）。
// 变异自证（隔离副本实测）：代理传输设 ClientSessionCache（§4.7.2 第 4 条），本例红（白盒一行）。
func TestCoverProxyTransportTunnelsTLS(t *testing.T) {
	ca := newTestCA(t)
	tAddr, hits, _ := tlsTarget(t, ca.leaf(t, "cdn.test"), okHandler)
	p := startFakeProxy(t, tunnelScript(map[string]string{"cdn.test:443": tAddr}))

	useRootCAs(t, ca.pool())
	var sig coverHopSignals
	tr := newCoverProxyTransport(p.URL, &sig)
	t.Cleanup(tr.CloseIdleConnections)
	if c := tr.TLSClientConfig; c == nil {
		t.Fatal("TLSClientConfig 为 nil")
	} else if c.InsecureSkipVerify || c.ClientSessionCache != nil {
		t.Errorf("InsecureSkipVerify = %v、ClientSessionCache = %v，应为 false、nil", c.InsecureSkipVerify, c.ClientSessionCache)
	}
	resp, err := proxyTestClient(tr).Get("https://cdn.test/a.jpg")
	if err != nil {
		t.Fatalf("测试根：应取到目标：%v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || hits.Load() != 1 {
		t.Errorf("测试根：状态码 %d、目标 hits %d，应为 200、1", resp.StatusCode, hits.Load())
	}
	if got := p.Connects(); !slices.Equal(got, []string{"cdn.test:443"}) {
		t.Errorf("CONNECT %v，应为 [cdn.test:443]", got)
	}
	if got := p.FirstBytes(); !slices.Equal(got, []byte("C")) {
		t.Errorf("首字节 %q，应为 \"C\"（明文 CONNECT）", got)
	}

	useRootCAs(t, nil)
	str := newCoverProxyTransport(p.URL, &sig)
	t.Cleanup(str.CloseIdleConnections)
	_, err = proxyTestClient(str).Get("https://cdn.test/a.jpg")
	var verr *tls.CertificateVerificationError
	var uerr x509.UnknownAuthorityError
	if !errors.As(err, &verr) && !errors.As(err, &uerr) {
		t.Errorf("系统根：err = %v，应为证书校验失败", err)
	}
	if n := hits.Load(); n != 1 {
		t.Errorf("系统根：目标 hits 增至 %d，证书校验失败时目标处理函数不应收到请求", n)
	}
	if n := len(p.Connects()); n != 2 {
		t.Errorf("系统根：CONNECT 共 %d 个，应为 2（隧道照常建成）", n)
	}
}

// 代理传输记下失败分类所需的信号（设计 §4.8 失败分类、§4.6 第一行）：拨不通代理记 dialFailed；CONNECT 回非 200 记状态码。
// 预期：代理指向不在听的端口 → 出错、dialFailed 真、tunnelCode 0；CONNECT 回 403 → tunnelCode 403、dialFailed 假。
// 反例：CONNECT 回 200 后断开（#33）→ 出错但两者皆零（200 不记、拨号成功不记）；reset() 后两者皆零。
//
// 变异自证（隔离副本实测）：拨代理失败不记 dialFailed（§4.8 失败分类），本例红（代理不在听一行）。
// 变异自证（隔离副本实测）：CONNECT 回非 200 不记状态码（§4.8 失败分类），本例红（403 一行）。
func TestCoverProxyTransportSignals(t *testing.T) {
	get := func(t *testing.T, proxy string) *coverHopSignals {
		t.Helper()
		sig := &coverHopSignals{}
		tr := newCoverProxyTransport(mustParseURL(t, proxy), sig)
		defer tr.CloseIdleConnections()
		if _, err := proxyTestClient(tr).Get("https://cdn.test/a.jpg"); err == nil {
			t.Errorf("经 %s：应出错", proxy)
		}
		return sig
	}

	if sig := get(t, "http://"+deadAddr(t)); !sig.dialFailed.Load() || sig.tunnelCode.Load() != 0 {
		t.Errorf("代理不在听：dialFailed = %v、tunnelCode = %d，应为 true、0", sig.dialFailed.Load(), sig.tunnelCode.Load())
	}
	p403 := startFakeProxy(t, func(string) proxyAction { return proxyAction{status: http.StatusForbidden} })
	if sig := get(t, p403.URL.String()); sig.dialFailed.Load() || sig.tunnelCode.Load() != http.StatusForbidden {
		t.Errorf("CONNECT 回 403：dialFailed = %v、tunnelCode = %d，应为 false、403", sig.dialFailed.Load(), sig.tunnelCode.Load())
	}
	pok := startFakeProxy(t, func(string) proxyAction { return proxyAction{okThenClose: true} })
	if sig := get(t, pok.URL.String()); sig.dialFailed.Load() || sig.tunnelCode.Load() != 0 {
		t.Errorf("CONNECT 回 200 后断开：dialFailed = %v、tunnelCode = %d，应为 false、0", sig.dialFailed.Load(), sig.tunnelCode.Load())
	}

	var sig coverHopSignals
	sig.dialFailed.Store(true)
	sig.tunnelCode.Store(http.StatusProxyAuthRequired)
	sig.reset()
	if sig.dialFailed.Load() || sig.tunnelCode.Load() != 0 {
		t.Errorf("reset 之后 dialFailed = %v、tunnelCode = %d，应为 false、0", sig.dialFailed.Load(), sig.tunnelCode.Load())
	}
}
