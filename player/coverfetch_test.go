package player

// 本文件只测共享下载路径 FetchCoverBase64 / FetchCoverBase64Context：下载之后接上了规范化（设计 §9 第 21 条，AST 门禁管不到这一处，
// 门禁允许整个 cover.go 拼 data URI）、它的 SSRF 拨号检查（第 22 条，此前没有任何用例），以及 context 取消与超时日志区分（#168）。
//
// 变异自证（均实测，逐条记在各用例注释里）。

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"Metabox-Nexus-PlayerCap/i18n"
)

// coverServer 起一个回环 HTTP 服务：路径 → (Content-Type, 响应体)；hits 记收到的请求数。
func coverServer(t *testing.T, files map[string][2]string) (*httptest.Server, *atomic.Int32) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		f, ok := files[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", f[0])
		w.Write([]byte(f[1]))
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

// 经 FetchCoverBase64 下载的封面被规范化：640² 放大到 800² 的 PNG；800² 原字节放行；800² PNG 按格式标 image/png；
// 非图片字节原样、MIME 沿用 Content-Type；超过 5MB 的不发 base64。
//
// 变异自证：FetchCoverBase64 末尾改回直接 base64 的旧写法，640² 那一步即红；规范化原样退回时把 MIME 写死成
// image/jpeg，「非图片字节」那一步红。
func TestFetchCoverBase64Normalizes(t *testing.T) {
	orig := newCoverClient
	newCoverClient = func(timeout time.Duration) *http.Client { return &http.Client{Timeout: timeout} }
	t.Cleanup(func() { newCoverClient = orig })

	jpg640, jpg800, png800 := photoJPEG(t, 640, 640), photoJPEG(t, 800, 800), photoPNG(t, 800, 800)
	srv, _ := coverServer(t, map[string][2]string{
		"/640.jpg":  {"image/jpeg", string(jpg640)},
		"/800.jpg":  {"image/jpeg", string(jpg800)},
		"/800.png":  {"image/jpeg", string(png800)},
		"/fake.jpg": {"image/jpg", "不是图片"},
		"/big.jpg":  {"image/jpeg", strings.Repeat("x", 5<<20+1)},
	})
	fetch := func(path string) (mime string, raw []byte) {
		t.Helper()
		got := FetchCoverBase64("Test", srv.URL+path, 5*time.Second)
		mime, b64, ok := strings.Cut(strings.TrimPrefix(got, "data:"), ";base64,")
		if !ok {
			t.Fatalf("%s: 应返回 data URI，got %q", path, got[:min(len(got), 40)])
		}
		raw, err := base64.StdEncoding.DecodeString(b64)
		if err != nil {
			t.Fatal(err)
		}
		return mime, raw
	}

	if mime, raw := fetch("/640.jpg"); mime != "image/png" {
		t.Fatalf("640²: MIME 应为 image/png，got %q", mime)
	} else if _, w, h := decodeSize(t, raw); w != 800 || h != 800 {
		t.Fatalf("640² 应放大到 800×800，got %dx%d", w, h)
	}
	if mime, raw := fetch("/800.jpg"); mime != "image/jpeg" || string(raw) != string(jpg800) {
		t.Fatalf("800² JPEG 应原字节放行，got %q %d 字节", mime, len(raw))
	}
	if mime, raw := fetch("/800.png"); mime != "image/png" || string(raw) != string(png800) {
		t.Fatalf("800² PNG 应原字节放行并标 image/png，got %q %d 字节", mime, len(raw))
	}
	if mime, raw := fetch("/fake.jpg"); mime != "image/jpg" || string(raw) != "不是图片" {
		t.Fatalf("非图片字节应原样、MIME 沿用 Content-Type，got %q %q", mime, raw)
	}
	if got := FetchCoverBase64("Test", srv.URL+"/big.jpg", 5*time.Second); got != "" {
		t.Fatalf("超过 5MB 应返回空串，got %d 字节", len(got))
	}
}

// 下载失败时记一条带原因的 Detail（#199）：非 200 写状态码与 URL，超过 5MB 写上限与 URL；返回值仍为空串。
//
// 变异自证：删掉非 200 那一支的日志，「HTTP 404」一步红；删掉超限那一支的日志，「larger than」一步红。
func TestFetchCoverBase64LogsFailureReason(t *testing.T) {
	orig := newCoverClient
	newCoverClient = func(timeout time.Duration) *http.Client { return &http.Client{Timeout: timeout} }
	t.Cleanup(func() { newCoverClient = orig })
	var buf bytes.Buffer
	oldOut := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(oldOut) })

	srv, _ := coverServer(t, map[string][2]string{"/big.jpg": {"image/jpeg", strings.Repeat("x", 5<<20+1)}})
	for _, c := range []struct{ path, want string }{
		{"/missing.jpg", "HTTP 404: " + srv.URL + "/missing.jpg"},
		{"/big.jpg", "larger than 5242880 bytes, sending the URL only: " + srv.URL + "/big.jpg"},
	} {
		buf.Reset()
		if got := FetchCoverBase64("Test", srv.URL+c.path, 5*time.Second); got != "" {
			t.Fatalf("%s: 应返回空串，got %d 字节", c.path, len(got))
		}
		if !strings.Contains(buf.String(), c.want) {
			t.Fatalf("%s: 日志应含 %q，got %q", c.path, c.want, buf.String())
		}
	}
}

// 下载带浏览器标识的 User-Agent（#194）：酷狗歌手图的图床拒绝 Go 默认的 User-Agent（http、https 都回 403）。
// 服务端照此行为：User-Agent 以 Go-http-client 开头即 403。
//
// 变异自证：删掉 FetchCoverBase64 里设置 User-Agent 的一行，请求带 Go 默认的 User-Agent，得 403、返回空串而红。
func TestFetchCoverBase64SendsBrowserUserAgent(t *testing.T) {
	orig := newCoverClient
	newCoverClient = func(timeout time.Duration) *http.Client { return &http.Client{Timeout: timeout} }
	t.Cleanup(func() { newCoverClient = orig })

	jpg := photoJPEG(t, 800, 800)
	var gotUA atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotUA.Store(r.UserAgent())
		if strings.HasPrefix(r.UserAgent(), "Go-http-client") {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "image/jpeg")
		w.Write(jpg)
	}))
	t.Cleanup(srv.Close)

	if got := FetchCoverBase64("Test", srv.URL+"/singer.jpg", 5*time.Second); !strings.HasPrefix(got, "data:image/jpeg;base64,") {
		t.Fatalf("应带浏览器标识取到图片，got %q，服务端收到的 User-Agent %q", got[:min(len(got), 40)], gotUA.Load())
	}
	if ua, _ := gotUA.Load().(string); ua != "Mozilla/5.0" {
		t.Fatalf("User-Agent 应为 Mozilla/5.0，got %q", ua)
	}
}

// 未替换的生产客户端（newCoverClient 的默认值）连监听在 127.0.0.1 的服务：拨号检查拒绝，返回空串，服务端
// 收不到请求。非 http(s) 的 URL 不发请求。
//
// 变异自证：删掉生产客户端 Dialer 的 Control，或让 isBlockedCoverIP 恒返回 false，服务端收到请求、返回非空
// 而红。
func TestFetchCoverBase64RefusesLoopback(t *testing.T) {
	srv, hits := coverServer(t, map[string][2]string{"/800.jpg": {"image/jpeg", string(photoJPEG(t, 800, 800))}})
	for _, u := range []string{srv.URL + "/800.jpg", strings.Replace(srv.URL, "127.0.0.1", "localhost", 1) + "/800.jpg", "file:///C:/Windows/win.ini"} {
		if got := FetchCoverBase64("Test", u, 2*time.Second); got != "" {
			t.Fatalf("%s: 应拒绝并返回空串，got %d 字节", u, len(got))
		}
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("服务端不应收到请求，got %d 次", n)
	}
}

// isBlockedCoverIP 的分类：回环、RFC1918、链路本地、unspecified、CGNAT、0.0.0.0/8、IPv6 回环 / ULA / 链路本地
// 拦；公网地址与各段的紧邻边界不拦。
//
// 变异自证：CGNAT 的次字节上界改成 `<= 128`，100.128.0.0 红；下界改成 `>= 63`，100.63.255.255 红；去掉
// 0.0.0.0/8 那一支，0.1.2.3 红。
func TestIsBlockedCoverIP(t *testing.T) {
	blocked := []string{"127.0.0.1", "127.255.255.254", "::1", "::ffff:127.0.0.1", "10.0.0.1", "172.16.0.1", "172.31.255.255",
		"192.168.1.1", "169.254.1.1", "fe80::1", "0.0.0.0", "::", "100.64.0.0", "100.127.255.255", "0.1.2.3", "fc00::1", "fd12::1"}
	allowed := []string{"8.8.8.8", "1.1.1.1", "100.63.255.255", "100.128.0.0", "172.15.255.255", "172.32.0.1", "192.169.0.1",
		"169.255.0.1", "11.0.0.1", "2001:4860:4860::8888"}
	for _, s := range blocked {
		if !isBlockedCoverIP(net.ParseIP(s)) {
			t.Errorf("%s 应拦", s)
		}
	}
	for _, s := range allowed {
		if isBlockedCoverIP(net.ParseIP(s)) {
			t.Errorf("%s 不应拦", s)
		}
	}
}

// isBlockedCoverIP 对 IPv6 内嵌 IPv4、组播与受限广播的分类（#268）：IPv4 兼容地址 ::/96 整段拦（内嵌公网地址也拦）；NAT64 众所
// 周知前缀 64:ff9b::/96 按内嵌的 IPv4 判（内嵌回环、内网、链路本地、CGNAT、本网络、组播、受限广播拦）；NAT64 本地用途前缀
// 64:ff9b:1::/48 整段拦（内嵌公网地址也拦）；组播 224.0.0.0/4、ff00::/8 与受限广播 255.255.255.255 拦，含 IPv4 映射写法。
// 反例：NAT64 众所周知前缀内嵌公网地址（DNS64 网络里公网主机解析得的样子）放行；各前缀紧邻的 ::1:7f00:1、64:ff9b::1:7f00:1、
// 64:ff9b:2::808:808 放行；组播下界之外的 223.255.255.255、末字节为 255 的公网地址 203.0.113.255、公网 IPv6、IPv4 映射的公网
// 地址放行。
//
// 变异自证（隔离副本实测）：去掉 ::/96 一支，::127.0.0.1、::10.0.0.1、::8.8.8.8 红；::/96 只比前 10 字节，::1:7f00:1 红。
// 变异自证（隔离副本实测）：去掉 64:ff9b::/96 一支，内嵌内网的七个地址红；该段整段拦、不取内嵌地址，64:ff9b::808:808、
// 64:ff9b::cb00:710a 红；该段只比前 10 字节，64:ff9b::1:7f00:1 红。
// 变异自证（隔离副本实测）：去掉 64:ff9b:1::/48 一支，该段三个地址红；放宽到 64:ff9b::/32，64:ff9b::1:7f00:1、
// 64:ff9b:2::808:808 红。
// 变异自证（隔离副本实测）：去掉组播判定，224.0.0.1、239.255.255.255、::ffff:224.0.0.1、ff02::1、ff0e::1、64:ff9b::e000:1 红。
// 变异自证（隔离副本实测）：#269 起受限广播由 240.0.0.0/4 一支覆盖。去掉该支，255.255.255.255、::ffff:255.255.255.255、
// 64:ff9b::ffff:ffff 红；该支改为末字节为 255 即拦，223.255.255.255、203.0.113.255 红。
func TestIsBlockedCoverIPEmbeddedAndMulticast(t *testing.T) {
	blocked := []string{
		"::127.0.0.1", "::10.0.0.1", "::8.8.8.8",
		"64:ff9b::7f00:1", "64:ff9b::a00:1", "64:ff9b::a9fe:a9fe", "64:ff9b::6440:1", "64:ff9b::", "64:ff9b::e000:1", "64:ff9b::ffff:ffff",
		"64:ff9b:1::7f00:1", "64:ff9b:1::808:808", "64:ff9b:1:ffff:ffff:ffff:ffff:ffff",
		"224.0.0.1", "239.255.255.255", "::ffff:224.0.0.1", "ff02::1", "ff0e::1",
		"255.255.255.255", "::ffff:255.255.255.255",
	}
	allowed := []string{
		"64:ff9b::808:808", "64:ff9b::cb00:710a", "::1:7f00:1", "64:ff9b::1:7f00:1", "64:ff9b:2::808:808",
		"223.255.255.255", "203.0.113.255", "2606:4700:4700::1111", "::ffff:8.8.8.8",
	}
	for _, s := range blocked {
		if !isBlockedCoverIP(net.ParseIP(s)) {
			t.Errorf("%s 应拦", s)
		}
	}
	for _, s := range allowed {
		if isBlockedCoverIP(net.ParseIP(s)) {
			t.Errorf("%s 不应拦", s)
		}
	}
}

// isBlockedCoverIP 对隧道内嵌 IPv4 与其他保留段的分类（#269）：6to4 2002::/16 按第 2～5 字节判，内嵌公网地址时再看接口标识；
// Teredo 2001::/32 按第 4～7 字节的服务器与末 4 字节取反后的客户端判，任一被拦即拦；IPv4 转换地址 ::ffff:0:0:0/96 与 ISATAP
// 接口标识（任意前缀，u 位为 0 或 1）按末 4 字节判；站点本地 fec0::/10、192.0.0.0/24、240.0.0.0/4 整段拦。IPv4 地址另以 To4
// 得的 4 字节表示再判一次。
// 反例：各类内嵌公网地址放行；Teredo 客户端字段未取反即为 127.0.0.1 的（取反后是公网 128.255.255.254）放行；6to4 内嵌回环
// 只出现在末 4 字节的放行；各前缀之外紧邻的 2003:7f00:1::1、2001:1:7f00:1::、::fffe:0:7f00:1、::ffff:1:7f00:1、
// ::1:ffff:0:7f00:1，u、g 位之外置位或 5efe 写错的接口标识，fe00::/9 的 fe7f:ffff::1、191.255.255.255、192.0.1.0 放行。
//
// 变异自证（隔离副本实测）：去掉 6to4 一支，该段内嵌被拦地址的七例红；整段拦、不取内嵌地址，三例内嵌公网红；内嵌地址改取第
// 3～6 字节，2002:c0a8:101::1、2002:6440:1::1、2002:cb00:710a::1 红；改取末 4 字节，2002:7f00:1::808:808 与三例内嵌公网红；
// 前缀只比首字节，2003:7f00:1::1、2001:1:7f00:1:: 红；内嵌公网时直接放行、不看接口标识，2002:808:808::5efe:c0a8:101 红。
// 变异自证（隔离副本实测）：去掉 Teredo 一支，该段五例红；客户端不取反，…:80ff:fffe 红，取反前后对照的 …:f7f7:f7f7、…:7f00:1
// 红；只判客户端或服务器改取第 8～11 字节，服务器内嵌回环、内网的两例红；只判服务器，客户端内嵌回环、内网的两例红；整段拦，
// 两例放行红；前缀只比前 3 字节，2001:1:7f00:1:: 红。
// 变异自证（隔离副本实测）：去掉 IPv4 转换地址一支，三例红；整段拦，::ffff:0:808:808 红；只比第 8～11 字节，::1:ffff:0:7f00:1
// 红；只比前 10 字节，::ffff:1:7f00:1 红。
// 变异自证（隔离副本实测）：去掉 ISATAP 判定，四例红；接口标识是 ISATAP 即拦，两例内嵌公网红；第 8 字节只认 0，
// 2001:db8::200:5efe:a00:1 红；不看第 8、第 9 字节或不看 fe，对应的 …::400:5efe:7f00:1、…::1:5efe:7f00:1、…::5eff:7f00:1 红。
// 变异自证（隔离副本实测）：去掉 fec0::/10 一支，三例红；放宽到 fe00::/8，fe7f:ffff::1 红；收窄到 fec0::/12，feff:ffff::1 红。
// 变异自证（隔离副本实测）：去掉 192.0.0.0/24 一支，六例红（IPv4 写法两种表示均红）；放宽到 192.0.0.0/16，192.0.1.0 与
// ::ffff:192.0.1.0 红。
// 变异自证（隔离副本实测）：去掉 240.0.0.0/4 一支，该段四例与 2002:f000:1::1 红；收窄为首字节 255，内嵌或直接为 240.0.0.1 的
// 四例红；改为末字节为 255 即拦，191.255.255.255 红。
func TestIsBlockedCoverIPTunnelAndReserved(t *testing.T) {
	blocked := []string{
		"2002:7f00:1::", "2002:a00:1::1", "2002:c0a8:101::1", "2002:a9fe:a9fe::1", "2002:6440:1::1", "2002:f000:1::1", "2002:7f00:1::808:808",
		"2001:0:4136:e378:8000:63bf:80ff:fffe", "2001:0:4136:e378:8000:63bf:f5ff:fffe", "2001:0:7f00:1::1",
		"2001:0:7f00:1:8000:63bf:f7f7:f7f7", "2001:0:a00:1:8000:63bf:f7f7:f7f7",
		"::ffff:0:7f00:1", "::ffff:0:a00:1", "::ffff:0:a9fe:a9fe",
		"2001:db8::5efe:7f00:1", "2001:db8::200:5efe:a00:1", "2606:4700::5efe:c0a8:101", "2002:808:808::5efe:c0a8:101",
		"fec0::1", "fec0::808:808", "feff:ffff::1",
		"192.0.0.0", "192.0.0.1", "192.0.0.170", "192.0.0.255", "::ffff:192.0.0.8", "64:ff9b::c000:1",
		"240.0.0.1", "255.255.255.254", "::ffff:240.0.0.1", "64:ff9b::f000:1",
	}
	allowed := []string{
		"2002:808:808::1", "2002:cb00:710a::1", "2002:808:808::7f00:1", "2003:7f00:1::1",
		"2001:0:4136:e378:8000:63bf:f7f7:f7f7", "2001:0:4136:e378:8000:63bf:7f00:1", "2001:1:7f00:1::",
		"::ffff:0:808:808", "::fffe:0:7f00:1", "::ffff:1:7f00:1", "::1:ffff:0:7f00:1",
		"2001:db8::5efe:808:808", "2001:db8::200:5efe:cb00:710a", "2001:db8::400:5efe:7f00:1", "2001:db8::5eff:7f00:1", "2001:db8::1:5efe:7f00:1",
		"fe7f:ffff::1", "191.255.255.255", "192.0.1.0", "::ffff:192.0.1.0",
	}
	for _, s := range blocked {
		ip := net.ParseIP(s)
		if ip == nil {
			t.Fatalf("%s 不是合法的 IP", s)
		}
		for _, v := range []net.IP{ip, ip.To4()} {
			if v != nil && !isBlockedCoverIP(v) {
				t.Errorf("%s（%d 字节）应拦", s, len(v))
			}
		}
	}
	for _, s := range allowed {
		ip := net.ParseIP(s)
		if ip == nil {
			t.Fatalf("%s 不是合法的 IP", s)
		}
		for _, v := range []net.IP{ip, ip.To4()} {
			if v != nil && isBlockedCoverIP(v) {
				t.Errorf("%s（%d 字节）不应拦", s, len(v))
			}
		}
	}
}

// 直连路径（未替换的生产客户端）对 IPv6 内嵌 IPv4、组播与受限广播的地址同样在拨号检查被拒（#268），#269 的隧道内嵌 IPv4
// 与其他保留段亦然。这些地址在本机起不了服务，故以日志里是拨号检查的拒绝文案（不是连接错误）为判据。
// 预期：都返回空串，日志含「cover download refused to connect to a private or invalid address: <地址>」。
//
// 变异自证（隔离副本实测）：分别去掉 ::/96、64:ff9b::/96、64:ff9b:1::/48、组播、受限广播（#269 起由 240.0.0.0/4 一支覆盖）
// 一支，对应地址红（日志是连接错误）。
// 变异自证（隔离副本实测）：分别去掉 6to4、Teredo、IPv4 转换地址、ISATAP、fec0::/10、192.0.0.0/24、240.0.0.0/4 一支，对应地址红；
// Teredo 客户端不取反或只判服务器，2001:0:4136:e378:8000:63bf:80ff:fffe 红。
func TestFetchCoverBase64RefusesEmbeddedAndMulticast(t *testing.T) {
	logs := captureCoverLog(t)
	for _, h := range []string{"::127.0.0.1", "64:ff9b::7f00:1", "64:ff9b:1::cb00:710a", "224.0.0.1", "ff02::1", "255.255.255.255",
		"2002:7f00:1::1", "2001:0:4136:e378:8000:63bf:80ff:fffe", "::ffff:0:7f00:1", "2001:db8::5efe:7f00:1", "fec0::1", "192.0.0.1", "240.0.0.1"} {
		logs.Reset()
		u := "http://" + net.JoinHostPort(h, "80") + "/a.jpg"
		if got := FetchCoverBase64("Test", u, 2*time.Second); got != "" {
			t.Errorf("%s：应拒绝并返回空串，got %d 字节", u, len(got))
		}
		want := i18n.Errorf("cover download refused to connect to a private or invalid address: %s", net.JoinHostPort(net.ParseIP(h).String(), "80")).Error()
		if !strings.Contains(logs.String(), want) {
			t.Errorf("%s：日志应含拨号检查的拒绝 %q，got %q", u, want, logs.String())
		}
	}
}

// 下载完成后，这次下载的空闲连接要被回收：封面客户端每次新建一个 Transport，Transport 默认没有空闲超时，对端保活时
// 连接（与它的两个 goroutine）会一直留着。服务端用 ConnState 数仍然打开的连接，FetchCoverBase64 返回后应降到 0。
//
// 变异自证：去掉 FetchCoverBase64 里的 `defer client.CloseIdleConnections()`，连接数停在 1，等满 2 秒后红。
// 变异自证（隔离副本实测）：#130 抽出单趟下载后，去掉一趟之后的 client.CloseIdleConnections()，本例红。
func TestFetchCoverBase64ClosesIdleConnections(t *testing.T) {
	orig := newCoverClient
	newCoverClient = func(timeout time.Duration) *http.Client {
		return &http.Client{Timeout: timeout, Transport: &http.Transport{}} // 与生产同形：每次一个新 Transport，保活开着
	}
	t.Cleanup(func() { newCoverClient = orig })

	var open atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		w.Write(photoJPEG(t, 800, 800))
	}))
	srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		switch s {
		case http.StateNew:
			open.Add(1)
		case http.StateClosed, http.StateHijacked:
			open.Add(-1)
		}
	}
	srv.Start()
	t.Cleanup(srv.Close)

	for i := 0; i < 3; i++ {
		if got := FetchCoverBase64("Test", srv.URL+"/a.jpg", 5*time.Second); !strings.HasPrefix(got, "data:image/jpeg;base64,") {
			t.Fatalf("第 %d 次下载应返回 data URI", i+1)
		}
	}
	deadline := time.Now().Add(2 * time.Second)
	for open.Load() != 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if n := open.Load(); n != 0 {
		t.Fatalf("3 次下载之后服务端仍有 %d 条打开的连接，空闲连接没有回收", n)
	}
}

// FetchCoverBase64Context 响应取消（issue #168）：响应头返回前取消、响应体读取期间取消都能立即中止且不打 Detail 日志；
// 调用前已取消时不发请求、不打日志；传入 nil context 时降级为 context.Background() 正常下载。
//
// 变异自证：FetchCoverBase64Context 中 http.NewRequestWithContext 改回 http.NewRequest，
// cancel_before_headers 与 cancel_during_body_read 均等满 5s 超出 500ms 阈值而红；分别去掉
// client.Do 与 io.ReadAll 错误分支的取消静默判断，对应子用例因打出 cover download failed 日志而红。
// #130 抽出单趟下载（coverFetchPass）后在隔离副本复测，以上三条照旧红。另：取消时仍输出日志暂存区，本例绿——
// 取消路径上暂存区为空、不可观测，由 #130 设计第 41 条守（V29）。
func TestFetchCoverBase64ContextCancelsInFlight(t *testing.T) {
	orig := newCoverClient
	newCoverClient = func(timeout time.Duration) *http.Client { return &http.Client{Timeout: timeout} }
	t.Cleanup(func() { newCoverClient = orig })

	var buf bytes.Buffer
	oldOut := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(oldOut) })

	t.Run("cancel_before_headers", func(t *testing.T) {
		buf.Reset()
		started := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			once.Do(func() { close(started) })
			select {
			case <-r.Context().Done():
			case <-release:
			}
		}))
		t.Cleanup(srv.Close)
		t.Cleanup(func() { close(release) })

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		type outcome struct {
			got string
			dur time.Duration
		}
		done := make(chan outcome, 1)
		start := time.Now()
		go func() {
			got := FetchCoverBase64Context(ctx, "Kuwo", srv.URL+"/a.jpg", 5*time.Second)
			done <- outcome{got: got, dur: time.Since(start)}
		}()

		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("服务端未收到请求")
		}
		cancel()

		res := <-done
		if res.got != "" {
			t.Fatalf("取消后应返回空串，got %d 字节", len(res.got))
		}
		if res.dur >= 500*time.Millisecond {
			t.Fatalf("取消响应过慢: %v，期望 < 500ms", res.dur)
		}
		if logOut := buf.String(); strings.Contains(logOut, "cover download failed") || logOut != "" {
			t.Fatalf("主动取消不应记 coverLog 日志，got %q", logOut)
		}
	})

	t.Run("cancel_during_body_read", func(t *testing.T) {
		buf.Reset()
		bodyReading := make(chan struct{})
		release := make(chan struct{})

		tr := &http.Transport{}
		t.Cleanup(tr.CloseIdleConnections)
		prevClient := newCoverClient
		newCoverClient = func(timeout time.Duration) *http.Client {
			return &http.Client{
				Timeout: timeout,
				Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					resp, err := tr.RoundTrip(req)
					if err == nil {
						resp.Body = &readNotifyBody{ReadCloser: resp.Body, notify: bodyReading}
					}
					return resp, err
				}),
			}
		}
		t.Cleanup(func() { newCoverClient = prevClient })

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "image/jpeg")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("partial-image-bytes"))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			select {
			case <-r.Context().Done():
			case <-release:
			}
		}))
		t.Cleanup(srv.Close)
		t.Cleanup(func() { close(release) })

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		type outcome struct {
			got string
			dur time.Duration
		}
		done := make(chan outcome, 1)
		start := time.Now()
		go func() {
			got := FetchCoverBase64Context(ctx, "Kuwo", srv.URL+"/a.jpg", 5*time.Second)
			done <- outcome{got: got, dur: time.Since(start)}
		}()

		select {
		case <-bodyReading:
		case <-time.After(2 * time.Second):
			t.Fatal("客户端未进入响应体读取阶段")
		}
		cancel()

		res := <-done
		if res.got != "" {
			t.Fatalf("读取期间取消应返回空串，got %d 字节", len(res.got))
		}
		if res.dur >= 500*time.Millisecond {
			t.Fatalf("读取期间取消响应过慢: %v，期望 < 500ms", res.dur)
		}
		if logOut := buf.String(); strings.Contains(logOut, "cover download failed") || strings.Contains(logOut, "cover fetched") || logOut != "" {
			t.Fatalf("读取期间主动取消不应记日志，got %q", logOut)
		}
	})

	t.Run("already_canceled_before_call", func(t *testing.T) {
		buf.Reset()
		srv, hits := coverServer(t, map[string][2]string{
			"/a.jpg": {"image/jpeg", string(photoJPEG(t, 800, 800))},
		})
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		if got := FetchCoverBase64Context(ctx, "Kuwo", srv.URL+"/a.jpg", 5*time.Second); got != "" {
			t.Fatalf("调用前已取消应返回空串，got %d 字节", len(got))
		}
		if n := hits.Load(); n != 0 {
			t.Fatalf("调用前已取消不应发请求，got %d 次", n)
		}
		if logOut := buf.String(); logOut != "" {
			t.Fatalf("调用前已取消不应记日志，got %q", logOut)
		}
	})

	t.Run("nil_context_falls_back_to_background", func(t *testing.T) {
		buf.Reset()
		srv, hits := coverServer(t, map[string][2]string{
			"/a.jpg": {"image/jpeg", string(photoJPEG(t, 800, 800))},
		})

		got := FetchCoverBase64Context(nil, "Kuwo", srv.URL+"/a.jpg", 5*time.Second)
		if !strings.HasPrefix(got, "data:image/jpeg;base64,") {
			t.Fatalf("nil context 应降级为 Background 正常下载，got %q", got[:min(len(got), 40)])
		}
		if n := hits.Load(); n != 1 {
			t.Fatalf("期望 1 次请求，got %d 次", n)
		}
	})
}

// FetchCoverBase64Context 超时仍照常记 Detail 日志，与主动取消（context.Canceled）精确区分：
// 无论是 HTTP 客户端 timeout 还是调用方 context deadline 到期，都返回空串并记 cover download failed。
//
// 变异自证：把 client.Do 错误分支的取消静默条件放宽为 ctx.Err() != nil（一并静默超时），
// context_deadline 子用例因日志为空而红；#130 抽出单趟下载后在隔离副本复测，照旧红。另：请求改用调用方的 ctx
// 而非各趟共用的期限，两例仍绿（Client.Timeout 兜住），此变异由 #130 设计第 38 条守。
func TestFetchCoverBase64ContextTimeoutLogsDetail(t *testing.T) {
	orig := newCoverClient
	newCoverClient = func(timeout time.Duration) *http.Client { return &http.Client{Timeout: timeout} }
	t.Cleanup(func() { newCoverClient = orig })

	var buf bytes.Buffer
	oldOut := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(oldOut) })

	blockingServer := func(t *testing.T) *httptest.Server {
		t.Helper()
		release := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-release:
			}
		}))
		t.Cleanup(srv.Close)
		t.Cleanup(func() { close(release) })
		return srv
	}

	t.Run("client_timeout", func(t *testing.T) {
		buf.Reset()
		srv := blockingServer(t)

		if got := FetchCoverBase64Context(context.Background(), "Kuwo", srv.URL+"/a.jpg", 50*time.Millisecond); got != "" {
			t.Fatalf("客户端超时应返回空串，got %d 字节", len(got))
		}
		if logOut := buf.String(); !strings.Contains(logOut, "cover download failed") || !strings.Contains(logOut, "[Cover] [+]") {
			t.Fatalf("客户端超时应记 Detail 日志含 cover download failed，got %q", logOut)
		}
	})

	t.Run("context_deadline", func(t *testing.T) {
		buf.Reset()
		srv := blockingServer(t)

		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()

		if got := FetchCoverBase64Context(ctx, "Kuwo", srv.URL+"/a.jpg", 5*time.Second); got != "" {
			t.Fatalf("context 超时应返回空串，got %d 字节", len(got))
		}
		if logOut := buf.String(); !strings.Contains(logOut, "cover download failed") || !strings.Contains(logOut, "[Cover] [+]") {
			t.Fatalf("context 超时应记 Detail 日志含 cover download failed，got %q", logOut)
		}
	})
}

// 一次调用的日志先进暂存区、调用结束才输出（#130 设计 §4.5、§4.8 输出时机）；规范化在输出之后进行，它的警告照旧
// 直接输出，排在 cover fetched 之后，与重构前的顺序相同。服务回非图片字节，规范化必打 cover not normalized 警告；
// 该警告随界面语言翻译，故按警告的图标前缀「[Cover] [!]」认（封面下载路径上只有这一条 Warn）。此例在重构前即通过，
// 守的是重构。
//
// 变异自证（隔离副本实测）：规范化挪到暂存区输出之前，本例红；暂存区不输出（漏掉 flush），本例与
// TestFetchCoverBase64LogsFailureReason、TestFetchCoverBase64ContextTimeoutLogsDetail 红。
func TestFetchCoverBase64FlushesBeforeNormalize(t *testing.T) {
	orig := newCoverClient
	newCoverClient = func(timeout time.Duration) *http.Client { return &http.Client{Timeout: timeout} }
	t.Cleanup(func() { newCoverClient = orig })
	buf := captureCoverLog(t)

	srv, _ := coverServer(t, map[string][2]string{"/fake.jpg": {"image/jpeg", "不是图片"}})
	want := "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString([]byte("不是图片"))
	if got := FetchCoverBase64("Test", srv.URL+"/fake.jpg", 5*time.Second); got != want {
		t.Fatalf("非图片字节应原样发出，got %q", got[:min(len(got), 40)])
	}
	logOut := buf.String()
	fetched, warn := strings.Index(logOut, "cover fetched"), strings.Index(logOut, "[Cover] [!]")
	if fetched < 0 || warn < 0 || fetched > warn {
		t.Fatalf("cover fetched 应在规范化警告之前，got %q", logOut)
	}
}

// 经下载得到的超大封面（单边超过 3200），解码前那条警告以封面地址结尾（issue #299）；原样退回的那条同样带地址。
//
// 变异自证：FetchCoverBase64 交给规范化时不带地址（传空串），红；不调用解码前的回调、警告不带地址，同样红。
func TestFetchCoverBase64WarnsWithURL(t *testing.T) {
	orig := newCoverClient
	newCoverClient = func(timeout time.Duration) *http.Client { return &http.Client{Timeout: timeout} }
	t.Cleanup(func() { newCoverClient = orig })
	srv, _ := coverServer(t, map[string][2]string{
		"/wide.jpg": {"image/jpeg", string(photoJPEG(t, 3201, 10))},
		"/huge.jpg": {"image/jpeg", string(photoJPEG(t, 8193, 10))},
	})
	for _, path := range []string{"/wide.jpg", "/huge.jpg"} {
		buf := captureCoverLog(t)
		if got := FetchCoverBase64("Test", srv.URL+path, 5*time.Second); !strings.HasPrefix(got, "data:image/") {
			t.Fatalf("%s: 应返回 data URI，got %q", path, got[:min(len(got), 40)])
		}
		warns := logLines(buf.String(), "[Cover] [!]")
		if len(warns) != 1 || !strings.HasSuffix(warns[0], ": "+srv.URL+path) {
			t.Fatalf("%s: 应有一条以地址结尾的警告，got %q", path, warns)
		}
	}
}

// timeout <= 0 时取 DefaultCoverTimeout（#305）：两趟共用的期限与交给客户端的时限都是默认值，图片照常取到。
// 反例：正值原样采用，不被默认值顶替。
//
// 变异自证（实测）：删去 timeout <= 0 取默认值那一句，0 与 -1 两例红（客户端时限与期限都是传入的非正值）；默认值对正值也
// 生效，3 s 一例红（得 5 s）。
func TestFetchCoverBase64NonPositiveTimeoutUsesDefault(t *testing.T) {
	img := stubImage(t)
	for _, c := range []struct{ in, want time.Duration }{
		{0, DefaultCoverTimeout},
		{-1, DefaultCoverTimeout},
		{3 * time.Second, 3 * time.Second},
	} {
		var clientTimeout, left time.Duration
		var hasDeadline bool
		orig := newCoverClient
		newCoverClient = func(timeout time.Duration) *http.Client {
			clientTimeout = timeout
			return &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				var d time.Time
				d, hasDeadline = r.Context().Deadline()
				left = time.Until(d)
				return img(r)
			})}
		}
		got := FetchCoverBase64("Test", "http://cover.example/a.jpg", c.in)
		newCoverClient = orig
		if !strings.HasPrefix(got, "data:image/jpeg;base64,") {
			t.Fatalf("timeout %v：应取到图片，got %q", c.in, got[:min(len(got), 40)])
		}
		if clientTimeout != c.want || !hasDeadline || left <= c.want-time.Second || left > c.want {
			t.Errorf("timeout %v：客户端时限 %v、有期限 %v、剩余 %v，应都按 %v", c.in, clientTimeout, hasDeadline, left, c.want)
		}
	}
}

// 生产 newCoverClient 的拨号时限同 timeout 的含义：<= 0 不设时限，正值照常限住拨号（#130 设计 §4.5；主会话核定不改为立即
// 到期）。负值原样交给 net.Dialer.Timeout 时拨号期限已过，走不到拨号检查即报超时，代理没走通后的直连回落随之立即失败；上一例
// 换掉了整个生产客户端，测不到这一层。
// a) timeout 为 -1、0、5 s，拨 deadAddr：都走到拨号检查、被拒（错误是拨号检查的文案，不是超时）。
// b) net.DefaultResolver 换成查询挂到期限的 Go 解析器（不联网），timeout 100 ms、调用方期限 3 s，拨要解析的主机名：1 s 内以
// 超时返回。
// 反例：-1 与 0 不立即超时；正值不因规范化失效。
//
// 变异自证（隔离副本实测）：去掉负值规范化，本例红（a 的 -1 立即超时、未到拨号检查）；规范化写成正值也置 0，本例红（b 挂满 3 s）。
func TestNewCoverClientDialTimeout(t *testing.T) {
	dial := func(timeout time.Duration) func(context.Context, string, string) (net.Conn, error) {
		return newCoverClient(timeout).Transport.(*http.Transport).DialContext
	}
	addr := deadAddr(t)
	want := i18n.Errorf("cover download refused to connect to a private or invalid address: %s", addr).Error()
	for _, timeout := range []time.Duration{-1, 0, 5 * time.Second} {
		if _, err := dial(timeout)(context.Background(), "tcp", addr); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("timeout %v：应走到拨号检查被拒，got %v", timeout, err)
		}
	}

	orig := net.DefaultResolver
	net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	t.Cleanup(func() { net.DefaultResolver = orig })
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	start := time.Now()
	_, err := dial(100*time.Millisecond)(ctx, "tcp", "cdn.test:443")
	var ne net.Error
	if d := time.Since(start); !errors.As(err, &ne) || !ne.Timeout() || d >= time.Second {
		t.Errorf("timeout 100ms：%v 后返回 %v，应在 1 s 内以超时返回", d, err)
	}
}

// 单趟已记完日志、在清理阶段（单趟 defer 的 resp.Body.Close 与其后的 CloseIdleConnections）调用方才取消：暂存的日志
// 整体丢弃，返回调用方取消的结果（#130 设计 §4.5、§4.8 输出时机）。同一时机调用方期限到期不算取消，日志照旧输出（#168）。
// 取消与到期都在响应体关闭时发生（关闭时调 cancel，或等到期限到），时机确定。
//
// 变异自证（隔离副本实测）：去掉输出前对调用方取消的复查，canceled 子例红；复查放宽为 ctx.Err() != nil（一并静默
// 到期），deadline_exceeded 子例红。
func TestFetchCoverBase64CanceledDuringCleanup(t *testing.T) {
	buf := captureCoverLog(t)
	// stubOnClose 回 stubImage 的图片，响应体关闭时调 onClose。
	stubOnClose := func(onClose func()) func(*http.Request) (*http.Response, error) {
		img := stubImage(t)
		return func(r *http.Request) (*http.Response, error) {
			resp, err := img(r)
			resp.Body = closeHookBody{ReadCloser: resp.Body, onClose: onClose}
			return resp, err
		}
	}

	t.Run("canceled", func(t *testing.T) {
		buf.Reset()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		useDirectStub(t, stubOnClose(cancel))

		uri, out := FetchCoverBase64ContextWithOutcome(ctx, "Test", "http://cover.example/a.jpg", 5*time.Second)
		if uri != "" || out != (CoverOutcome{Action: CoverActionNone}) {
			t.Fatalf("清理阶段取消应返回空串与 CoverActionNone，got %d 字节、%+v", len(uri), out)
		}
		if logOut := buf.String(); logOut != "" {
			t.Fatalf("清理阶段取消不应记日志，got %q", logOut)
		}
	})

	t.Run("deadline_exceeded", func(t *testing.T) {
		buf.Reset()
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		useDirectStub(t, stubOnClose(func() { <-ctx.Done() }))

		uri := FetchCoverBase64Context(ctx, "Test", "http://cover.example/a.jpg", 5*time.Second)
		if !strings.HasPrefix(uri, "data:image/jpeg;base64,") {
			t.Fatalf("清理阶段到期应照常返回图片，got %q", uri[:min(len(uri), 40)])
		}
		if logOut := buf.String(); !strings.Contains(logOut, "cover fetched") {
			t.Fatalf("清理阶段到期应照常输出日志，got %q", logOut)
		}
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// closeHookBody 在 Close 时先调 onClose，再关底层响应体。
type closeHookBody struct {
	io.ReadCloser
	onClose func()
}

func (b closeHookBody) Close() error {
	b.onClose()
	return b.ReadCloser.Close()
}

// readNotifyBody 在首次从底层响应体读到字节后发信号，确保调用方已从 client.Do 返回并进入 io.ReadAll。
type readNotifyBody struct {
	io.ReadCloser
	once   sync.Once
	notify chan struct{}
}

func (b *readNotifyBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 {
		b.once.Do(func() { close(b.notify) })
	}
	return n, err
}
