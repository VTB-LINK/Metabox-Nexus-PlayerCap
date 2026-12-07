package player

// 本文件是封面经代理下载（#130）各用例共用的夹具：测试根证书、TLS 与明文假目标、假代理、各 seam 的替换、直连桩与
// 日志捕获（#130 设计 §5 开头）。全部监听在 127.0.0.1，不联网，不读写本机代理设置与系统证书存储。seam 与 log 输出是包级
// 的，用到这些夹具的用例不用 t.Parallel。

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// testCA 是测试现场签发的根证书（ECDSA P-256），只在本进程内存里，经 useRootCAs 交给代理传输。
type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
}

func newTestKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// newTestCA 现场签发一个根证书，有效期覆盖本次测试。
func newTestCA(t *testing.T) *testCA {
	t.Helper()
	key := newTestKey(t)
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "PlayerCap cover proxy test root"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return &testCA{cert: cert, key: key}
}

// pool 返回只含这个根的证书池。
func (ca *testCA) pool() *x509.CertPool {
	p := x509.NewCertPool()
	p.AddCert(ca.cert)
	return p
}

// leaf 用这个根签发一张服务端证书：hosts 里的 IP 字面量记为 IP 地址，其余记为 DNS 名。
func (ca *testCA) leaf(t *testing.T, hosts ...string) tls.Certificate {
	t.Helper()
	key := newTestKey(t)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	for _, h := range hosts {
		if ip := net.ParseIP(h); ip != nil {
			tmpl.IPAddresses = append(tmpl.IPAddresses, ip)
		} else {
			tmpl.DNSNames = append(tmpl.DNSNames, h)
		}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// tlsTarget 在 127.0.0.1 上起一个用 cert 的 TLS 服务：hits 计进入 h 的请求，conns 计接受的 TCP 连接（含 TLS 握手失败的）。
func tlsTarget(t *testing.T, cert tls.Certificate, h http.Handler) (addr string, hits, conns *atomic.Int32) {
	t.Helper()
	srv := httptest.NewUnstartedServer(nil)
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	hits, conns = countTarget(srv, h)
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv.Listener.Addr().String(), hits, conns
}

// plainTarget 在 127.0.0.1 上起一个明文 HTTP 服务，hits、conns 同 tlsTarget。
func plainTarget(t *testing.T, h http.Handler) (addr string, hits, conns *atomic.Int32) {
	t.Helper()
	srv := httptest.NewUnstartedServer(nil)
	hits, conns = countTarget(srv, h)
	srv.Start()
	t.Cleanup(srv.Close)
	return srv.Listener.Addr().String(), hits, conns
}

// countTarget 给未启动的 srv 装上计数的处理函数与连接钩子。服务端自己的错误日志（如 TLS 握手失败）丢弃：
// 它默认写进 log 包，会混进 captureCoverLog 捕获的封面日志。
func countTarget(srv *httptest.Server, h http.Handler) (hits, conns *atomic.Int32) {
	hits, conns = new(atomic.Int32), new(atomic.Int32)
	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		h.ServeHTTP(w, r)
	})
	srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			conns.Add(1)
		}
	}
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	return hits, conns
}

// proxyAction 是假代理对一个连接的应答：先等 delay，再按 closeNow、hang、okThenClose、tunnel、status 的次序取第一个设了的，
// 都未设时回 502。
type proxyAction struct {
	tunnel      string        // 非空：回 200 并把隧道接到这个地址（bufio 里已读入的字节先转发）；拨不通回 502
	status      int           // 非 0：回这个状态码
	phrase      string        // 状态短语；空则用标准短语
	delay       time.Duration // 应答前等待
	okThenClose bool          // 回 200 后立即断开（#33）
	hang        bool          // 不应答，直到连接关闭（#37）
	closeNow    bool          // 读到首字节即断开（#10、#12 的 SOCKS 监听）
}

// fakeProxy 是监听在 127.0.0.1 上的假 HTTP 代理。
type fakeProxy struct {
	URL  *url.URL // http://127.0.0.1:端口
	Addr string   // 127.0.0.1:端口

	mu         sync.Mutex
	connects   []string
	plain      []string
	firstBytes []byte
	conns      int
	live       map[net.Conn]struct{}
}

// startFakeProxy 起原始 TCP 监听：每个连接先记首字节，closeNow 即断；否则读一个请求，CONNECT 按 script(目标) 应答，
// 其余请求记入 Plain 并回 502。closeNow 在读请求之前判定，故 script 每个连接先以空目标调用一次、读到 CONNECT 后再以
// 目标（host:port）调用一次，须是目标的纯函数。用例结束时关闭监听与所有连接，等各连接的处理返回。
func startFakeProxy(t *testing.T, script func(target string) proxyAction) *fakeProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &fakeProxy{Addr: ln.Addr().String(), live: map[net.Conn]struct{}{}}
	p.URL = &url.URL{Scheme: "http", Host: p.Addr}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			p.mu.Lock()
			select {
			case <-stop: // 清理已开始、已关过的连接表里没有它
				p.mu.Unlock()
				c.Close()
				continue
			default:
			}
			p.conns++
			p.live[c] = struct{}{}
			p.mu.Unlock()
			wg.Add(1)
			go func() {
				defer wg.Done()
				p.serve(c, script, stop)
				c.Close()
				p.mu.Lock()
				delete(p.live, c)
				p.mu.Unlock()
			}()
		}
	}()
	t.Cleanup(func() {
		close(stop)
		ln.Close()
		p.mu.Lock()
		for c := range p.live {
			c.Close()
		}
		p.mu.Unlock()
		wg.Wait()
	})
	return p
}

func (p *fakeProxy) serve(c net.Conn, script func(string) proxyAction, stop <-chan struct{}) {
	var first [1]byte
	if _, err := io.ReadFull(c, first[:]); err != nil {
		return
	}
	p.mu.Lock()
	p.firstBytes = append(p.firstBytes, first[0])
	p.mu.Unlock()
	if script("").closeNow {
		return
	}
	br := bufio.NewReader(io.MultiReader(bytes.NewReader(first[:]), c))
	req, err := http.ReadRequest(br)
	if err != nil {
		return
	}
	if req.Method != http.MethodConnect {
		p.mu.Lock()
		p.plain = append(p.plain, req.Method+" "+req.RequestURI+" "+req.Proto)
		p.mu.Unlock()
		writeProxyStatus(c, http.StatusBadGateway, "")
		return
	}
	p.mu.Lock()
	p.connects = append(p.connects, req.RequestURI)
	p.mu.Unlock()
	a := script(req.RequestURI)
	if a.delay > 0 {
		select {
		case <-time.After(a.delay):
		case <-stop:
			return
		}
	}
	switch {
	case a.closeNow:
	case a.hang:
		io.Copy(io.Discard, br) // 读到连接关闭
	case a.okThenClose:
		io.WriteString(c, "HTTP/1.1 200 Connection established\r\n\r\n")
	case a.tunnel != "":
		tc, err := net.Dial("tcp", a.tunnel)
		if err != nil {
			writeProxyStatus(c, http.StatusBadGateway, "")
			return
		}
		io.WriteString(c, "HTTP/1.1 200 Connection established\r\n\r\n")
		relayTunnel(c, br, tc)
	case a.status != 0:
		writeProxyStatus(c, a.status, a.phrase)
	default:
		writeProxyStatus(c, http.StatusBadGateway, "")
	}
}

// relayTunnel 双向转发到任一方关闭，然后关闭两边。br 里已读入的客户端字节先于其后的字节转发。
func relayTunnel(c net.Conn, br *bufio.Reader, tc net.Conn) {
	done := make(chan struct{})
	go func() {
		io.Copy(c, tc)
		c.Close()
		close(done)
	}()
	io.Copy(tc, br)
	tc.Close()
	c.Close()
	<-done
}

func writeProxyStatus(c net.Conn, code int, phrase string) {
	if phrase == "" {
		phrase = http.StatusText(code)
	}
	fmt.Fprintf(c, "HTTP/1.1 %d %s\r\nContent-Length: 0\r\n\r\n", code, phrase)
}

// Connects 返回按序收到的 CONNECT 目标（host:port）。
func (p *fakeProxy) Connects() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.connects...)
}

// Plain 返回收到的非 CONNECT 请求行。
func (p *fakeProxy) Plain() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.plain...)
}

// FirstBytes 返回每个连接的首字节，按读到的先后。
func (p *fakeProxy) FirstBytes() []byte {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]byte(nil), p.firstBytes...)
}

// Conns 返回接受的连接数。
func (p *fakeProxy) Conns() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.conns
}

// Open 返回尚未关闭的客户端连接数。
func (p *fakeProxy) Open() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.live)
}

// deadAddr 取一个随即关闭监听的 127.0.0.1 端口：拨它被拒绝。
func deadAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	return addr
}

// eventually 每 10 ms 查一次 cond，2 s 内不成立即失败。用于等假代理、假目标在另一个 goroutine 里记下的计数。
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("2 s 内未成立：%s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// useEnvProxy 把环境变量路线的 seam 换成 f，用例结束还原。
func useEnvProxy(t *testing.T, f func(*url.URL) (*url.URL, bool, error)) {
	t.Helper()
	orig := coverEnvProxy
	coverEnvProxy = f
	t.Cleanup(func() { coverEnvProxy = orig })
}

// useSystemProxy 把读系统代理的 seam 换成依次返回 seq 各项、末项重复（seq 为空则返回未设代理），返回读取次数。
func useSystemProxy(t *testing.T, seq ...coverSysProxy) *atomic.Int32 {
	t.Helper()
	n := new(atomic.Int32)
	orig := coverSystemProxy
	coverSystemProxy = func() (coverSysProxy, error) {
		i := int(n.Add(1)) - 1
		if len(seq) == 0 {
			return coverSysProxy{}, nil
		}
		return seq[min(i, len(seq)-1)], nil
	}
	t.Cleanup(func() { coverSystemProxy = orig })
	return n
}

// defaultCoverHosts 是 useResolver 的默认解析表（#130 设计 §5 开头）。数字形主机名答公网地址，模拟本机与代理解释不一致：
// 只有数字形判定能挡住它们。
var defaultCoverHosts = map[string][]string{
	"cdn.test":        {"203.0.113.10"},
	"img.test":        {"203.0.113.11"},
	"rebind.test":     {"203.0.113.12"},
	"img.bypass.test": {"203.0.113.13"},
	"nas.test":        {"203.0.113.15"},
	"evil.test":       {"127.0.0.1"},
	"localhost":       {"127.0.0.1"},
	"mixed.test":      {"203.0.113.10", "10.0.0.1"},
	"2130706433":      {"203.0.113.20"},
	"0x7f.1":          {"203.0.113.20"},
	"127.1":           {"203.0.113.20"},
}

// resolverKey 是解析表的键：转小写、去一个尾点。
func resolverKey(host string) string { return strings.TrimSuffix(strings.ToLower(host), ".") }

// useResolver 把本机解析的 seam 换成查表：默认表并入 extra（同键以 extra 为准，值可为空切片以模拟空结果），
// 表里没有的返回 no such host。用例结束还原。
func useResolver(t *testing.T, extra map[string][]string) {
	t.Helper()
	table := map[string][]net.IPAddr{}
	for _, m := range []map[string][]string{defaultCoverHosts, extra} {
		for h, ips := range m {
			addrs := []net.IPAddr{}
			for _, s := range ips {
				ip := net.ParseIP(s)
				if ip == nil {
					t.Fatalf("useResolver：%q 不是 IP", s)
				}
				addrs = append(addrs, net.IPAddr{IP: ip})
			}
			table[resolverKey(h)] = addrs
		}
	}
	orig := coverLookupIPAddr
	coverLookupIPAddr = func(_ context.Context, host string) ([]net.IPAddr, error) {
		if a, ok := table[resolverKey(host)]; ok {
			return a, nil
		}
		return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
	}
	t.Cleanup(func() { coverLookupIPAddr = orig })
}

// useRootCAs 把代理传输的根证书 seam 换成 pool（nil 即系统根证书），用例结束还原。须在构造代理传输之前调用。
func useRootCAs(t *testing.T, pool *x509.CertPool) {
	t.Helper()
	orig := coverProxyRootCAs
	coverProxyRootCAs = pool
	t.Cleanup(func() { coverProxyRootCAs = orig })
}

// useDirectStub 替换 newCoverClient：返回 &http.Client{Timeout: timeout, Transport: 记数的 h}（Timeout 照生产设，
// 否则请求不带期限时 stubHang 挂死用例）；返回 h 被调用的次数。
func useDirectStub(t *testing.T, h func(*http.Request) (*http.Response, error)) *atomic.Int32 {
	t.Helper()
	n := new(atomic.Int32)
	orig := newCoverClient
	newCoverClient = func(timeout time.Duration) *http.Client {
		return &http.Client{Timeout: timeout, Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			n.Add(1)
			return h(r)
		})}
	}
	t.Cleanup(func() { newCoverClient = orig })
	return n
}

// stubImage 回 200 与一张 800² JPEG（photoJPEG）。
func stubImage(t *testing.T) func(*http.Request) (*http.Response, error) {
	jpg := photoJPEG(t, 800, 800)
	return func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK, Status: "200 OK", Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
			Header:        http.Header{"Content-Type": {"image/jpeg"}},
			Body:          io.NopCloser(bytes.NewReader(jpg)),
			ContentLength: int64(len(jpg)),
			Request:       r,
		}, nil
	}
}

// stubRedirect 回 302 到 loc。
func stubRedirect(loc string) func(*http.Request) (*http.Response, error) {
	return func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusFound, Status: "302 Found", Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
			Header:  http.Header{"Location": {loc}},
			Body:    http.NoBody,
			Request: r,
		}, nil
	}
}

// stubHang 阻塞到 r.Context() 结束。
func stubHang(r *http.Request) (*http.Response, error) {
	<-r.Context().Done()
	return nil, r.Context().Err()
}

// stubErr 返回固定错误。
func stubErr(*http.Request) (*http.Response, error) { return nil, errors.New("direct stub failed") }

// captureCoverLog 把 log 包的输出接到一个缓冲区，用例结束还原（写法同 coverfetch_test.go 的 log.SetOutput）。
func captureCoverLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(old) })
	return &buf
}

// proxyFetch 是经 FetchCoverBase64* 端到端测选路的共同布置（#130 计划 T5 Step 1）：测试根交给代理传输、默认解析表、
// cdn.test 与 img.test 两个 TLS 目标回 800² JPEG、捕获封面日志。
type proxyFetch struct {
	ca     *testCA
	routes map[string]string // CONNECT 目标 → 本地 TLS 目标，交给 tunnelScript：cdn.test:443、cdn.test:8443、img.test:443
	direct *atomic.Int32     // 直连桩的调用次数；newProxyFetchProdDirect 为 nil
	log    *bytes.Buffer
}

// newProxyFetchProdDirect 布置 proxyFetch，直连用生产客户端（拨号检查照旧）。
func newProxyFetchProdDirect(t *testing.T) *proxyFetch {
	t.Helper()
	ca := newTestCA(t)
	useRootCAs(t, ca.pool())
	useResolver(t, nil)
	f := &proxyFetch{ca: ca, routes: map[string]string{}, log: captureCoverLog(t)}
	for _, h := range []string{"cdn.test", "img.test"} {
		addr, _, _ := tlsTarget(t, ca.leaf(t, h), coverImageHandler(t))
		f.routes[h+":443"] = addr
	}
	f.routes["cdn.test:8443"] = f.routes["cdn.test:443"]
	return f
}

// newProxyFetch 布置 proxyFetch，直连换成回图片的桩。
func newProxyFetch(t *testing.T) *proxyFetch {
	t.Helper()
	f := newProxyFetchProdDirect(t)
	f.direct = useDirectStub(t, stubImage(t))
	return f
}

// coverImageHandler 回 200、image/jpeg 与一张 800² JPEG（与 stubImage 同一张）。
func coverImageHandler(t *testing.T) http.Handler {
	jpg := photoJPEG(t, 800, 800)
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		w.Write(jpg)
	})
}

// sysProxy 是 ProxyEnable=1、ProxyServer 为 server、绕过列表为空的系统代理。
func sysProxy(server string) coverSysProxy { return coverSysProxy{enable: true, server: server} }

// envFixed 是环境变量路线的桩：已设，对任何 URL 返回 p（nil 即 NO_PROXY 排除或只设了 HTTP_PROXY）。
func envFixed(p *url.URL) func(*url.URL) (*url.URL, bool, error) {
	return func(*url.URL) (*url.URL, bool, error) { return p, true, nil }
}

// stubHosts 是直连桩：主机在 redirects 里的回 302 到对应地址，其余回 stubImage 的图片。
func stubHosts(t *testing.T, redirects map[string]string) func(*http.Request) (*http.Response, error) {
	img := stubImage(t)
	return func(r *http.Request) (*http.Response, error) {
		if loc, ok := redirects[r.URL.Hostname()]; ok {
			return stubRedirect(loc)(r)
		}
		return img(r)
	}
}

// fetchCover 以播放器名 Test、预算 5 s 取 coverURL。
func fetchCover(coverURL string) (string, CoverOutcome) {
	return FetchCoverBase64ContextWithOutcome(context.Background(), "Test", coverURL, 5*time.Second)
}

// isCoverImage 报告 s 是否是 800² JPEG 的 data URI（直连桩与 coverImageHandler 的图片原字节放行）。
func isCoverImage(s string) bool { return strings.HasPrefix(s, "data:image/jpeg;base64,") }

// short 截取 s 的前 40 字节，供失败信息使用。
func short(s string) string { return s[:min(len(s), 40)] }

// fetchCancelAfter 在另一个 goroutine 里取 coverURL（预算 5 s），started 关闭后取消调用方的 ctx；返回结果与从取消到返回的
// 耗时。2 s 内 started 未关闭即失败。
func fetchCancelAfter(t *testing.T, coverURL string, started <-chan struct{}) (string, CoverOutcome, time.Duration) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type result struct {
		uri string
		out CoverOutcome
	}
	done := make(chan result, 1)
	go func() {
		uri, out := FetchCoverBase64ContextWithOutcome(ctx, "Test", coverURL, 5*time.Second)
		done <- result{uri, out}
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("2 s 内下载未走到预定的取消点")
	}
	canceled := time.Now()
	cancel()
	r := <-done
	return r.uri, r.out, time.Since(canceled)
}

// signalOnce 返回一个 chan 与一个只在首次调用时关闭它的函数。
func signalOnce() (chan struct{}, func()) {
	ch := make(chan struct{})
	var once sync.Once
	return ch, func() { once.Do(func() { close(ch) }) }
}
