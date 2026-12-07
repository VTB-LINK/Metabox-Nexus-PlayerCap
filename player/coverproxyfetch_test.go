package player

// 本文件只测封面下载的逐跳选路（#130 设计 §4.1～§4.5、§4.7、§4.8）：经 FetchCoverBase64* 端到端断言每一跳走代理还是直连、
// 经代理那一跳交出之前的目标校验、直连跳的拨号检查、路线行与失败分类行、日志不带凭据与原文。回落直连不在本文件（T6）。
// 共同布置见 coverproxyfixture_test.go 的 newProxyFetch；目标未注明 scheme 的都是 https。

import (
	"context"
	"encoding/base64"
	"errors"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// 路线的来源与优先级（设计 §4.1，#1、#2、#3、#5、#6、#7、#9、#13）：环境变量设了代理即只按环境变量，它对这一跳返回空即直连、
// 不再看系统代理；环境变量未设才看系统代理；https 目标不取 http= 项；ProxyEnable 为 0 即不走代理。A、B 两个假代理都把
// cdn.test:443 接到 cdn.test 目标。
// 预期：#2、#3、#5 经 A 一个 CONNECT、直连桩零调用、日志有路线行（来源依次为 environment variables、system settings、
// environment variables）；#1、#6、#7、#9、#13 直连桩一次、A 与 B 零连接、日志不含 proxy。都取到 800×800 图片。
// 反例：#5 系统代理 B 在而环境变量优先，B 零连接；#7 环境变量只对明文目标给出 A（只设了 HTTP_PROXY），https 目标照样直连、
// 不看系统代理 B。
//
// 变异自证（隔离副本实测）：系统代理优先于环境变量（V12），本例红（#5，另 #6、#7）。
// 变异自证（隔离副本实测）：环境变量已设但无代理时改看系统代理（V13），本例红（#6、#7）。
// 变异自证（隔离副本实测）：https 目标取了 http= 项（V17），本例红（#9）。
func TestCoverProxyRouteSources(t *testing.T) {
	type seams struct {
		env func(*url.URL) (*url.URL, bool, error) // nil：环境变量未设（TestMain 的桩）
		sys coverSysProxy
	}
	for _, c := range []struct {
		name  string
		seams func(a, b *fakeProxy) seams
		src   string // 经 A 时的来源词；空即应直连
	}{
		{"#1 都未设", func(a, b *fakeProxy) seams { return seams{} }, ""},
		{"#2 环境变量指向 A", func(a, b *fakeProxy) seams { return seams{env: envFixed(a.URL)} }, "environment variables"},
		{"#3 系统代理指向 A", func(a, b *fakeProxy) seams { return seams{sys: sysProxy(a.Addr)} }, "system settings"},
		{"#5 环境变量 A、系统代理 B", func(a, b *fakeProxy) seams {
			return seams{env: envFixed(a.URL), sys: sysProxy(b.Addr)}
		}, "environment variables"},
		{"#6 NO_PROXY 排除、系统代理 B", func(a, b *fakeProxy) seams { return seams{env: envFixed(nil), sys: sysProxy(b.Addr)} }, ""},
		{"#7 只设 HTTP_PROXY、系统代理 B", func(a, b *fakeProxy) seams {
			return seams{env: func(u *url.URL) (*url.URL, bool, error) {
				if u.Scheme == "http" {
					return a.URL, true, nil
				}
				return nil, true, nil
			}, sys: sysProxy(b.Addr)}
		}, ""},
		{"#9 系统代理只有 http= 项", func(a, b *fakeProxy) seams { return seams{sys: sysProxy("http=" + b.Addr)} }, ""},
		{"#13 ProxyEnable=0", func(a, b *fakeProxy) seams { return seams{sys: coverSysProxy{server: b.Addr}} }, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newProxyFetch(t)
			a, b := startFakeProxy(t, tunnelScript(f.routes)), startFakeProxy(t, tunnelScript(f.routes))
			s := c.seams(a, b)
			if s.env != nil {
				useEnvProxy(t, s.env)
			}
			useSystemProxy(t, s.sys)
			if got, _ := fetchCover("https://cdn.test/a.jpg"); !isCoverImage(got) {
				t.Fatalf("应取到 800×800 图片，got %q", short(got))
			}
			logOut := f.log.String()
			if c.src == "" {
				if n, an, bn := f.direct.Load(), a.Conns(), b.Conns(); n != 1 || an != 0 || bn != 0 {
					t.Errorf("直连桩 %d 次、A %d 个连接、B %d 个连接，应为 1、0、0", n, an, bn)
				}
				if strings.Contains(logOut, "proxy") {
					t.Errorf("直连时日志不应含 proxy，got %q", logOut)
				}
				return
			}
			if got := a.Connects(); !slices.Equal(got, []string{"cdn.test:443"}) {
				t.Errorf("A 收到 CONNECT %v，应为 [cdn.test:443]", got)
			}
			if n, bn := f.direct.Load(), b.Conns(); n != 0 || bn != 0 {
				t.Errorf("直连桩 %d 次、B %d 个连接，应为 0、0", n, bn)
			}
			if want := "cover downloaded via proxy http://" + a.Addr + " (" + c.src + ")"; !strings.Contains(logOut, want) {
				t.Errorf("日志应含 %q，got %q", want, logOut)
			}
		})
	}
}

// 明文 http 的一跳一律直连（设计 §4.1、§4.7.3，#4）：系统代理（通用写法）指向 A，或环境变量对任何 URL 都返回 A，
// 取 http://cdn.test/a.jpg 都不看这些设置。
// 预期：两次都直连桩一次、A 零连接、日志不含 proxy。
// 反例：同一份设置下 https 目标经 A（#2、#3），见 TestCoverProxyRouteSources。
//
// 变异自证（隔离副本实测）：明文 http 的一跳也按设置经代理（V18），本例红（两例）。
func TestCoverProxyPlainHTTPDirect(t *testing.T) {
	for _, c := range []struct {
		name string
		set  func(t *testing.T, a *fakeProxy)
	}{
		{"系统代理指向 A", func(t *testing.T, a *fakeProxy) { useSystemProxy(t, sysProxy(a.Addr)) }},
		{"环境变量对任何 URL 返回 A", func(t *testing.T, a *fakeProxy) { useEnvProxy(t, envFixed(a.URL)) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newProxyFetch(t)
			a := startFakeProxy(t, tunnelScript(f.routes))
			c.set(t, a)
			if got, _ := fetchCover("http://cdn.test/a.jpg"); !isCoverImage(got) {
				t.Fatalf("应取到图片，got %q", short(got))
			}
			if n, an := f.direct.Load(), a.Conns(); n != 1 || an != 0 {
				t.Errorf("直连桩 %d 次、A %d 个连接，应为 1、0", n, an)
			}
			if logOut := f.log.String(); strings.Contains(logOut, "proxy") {
				t.Errorf("日志不应含 proxy，got %q", logOut)
			}
		})
	}
}

// ProxyServer 的几种写法（设计 §4.3，#11、#12、#15）：https= 的地址补 http://，按 HTTP 代理用（首字节是明文 CONNECT 的 'C'，
// 不是 TLS 握手的 0x16）；带 socks5:// 的项按 SOCKS5 连（首字节 0x05）；空白与分号同为分隔符，https 目标取 https= 项，
// 同一 scheme 写两次取第一个。
// 预期：#11 P 首字节 'C'、取到图片；#12 两种写法 S 的首字节都是 0x05（S 读到首字节即断开，结果在 T6 起回落，此处不断言）；
// #15 P2 收到 CONNECT cdn.test:443、取到图片。
// 反例：#15 的 http= 项 P1 与第二个 https= 项 P3 零连接。
//
// 变异自证（隔离副本实测）：https= 补成 https://（V15），本例红（#11，另 #15 两例）。
func TestCoverProxyServerFormats(t *testing.T) {
	t.Run("#11 https= 补 http://", func(t *testing.T) {
		f := newProxyFetch(t)
		p := startFakeProxy(t, tunnelScript(f.routes))
		useSystemProxy(t, sysProxy("https="+p.Addr))
		if got, _ := fetchCover("https://cdn.test/a.jpg"); !isCoverImage(got) {
			t.Fatalf("应取到图片，got %q", short(got))
		}
		if got := p.FirstBytes(); !slices.Equal(got, []byte("C")) {
			t.Errorf("P 首字节 %q，应为 \"C\"（明文 CONNECT）", got)
		}
	})
	t.Run("#12 socks5:// 按 SOCKS5", func(t *testing.T) {
		newProxyFetch(t)
		s := startFakeProxy(t, func(string) proxyAction { return proxyAction{closeNow: true} })
		for _, server := range []string{"https=socks5://" + s.Addr, "socks5://" + s.Addr} {
			useSystemProxy(t, sysProxy(server))
			fetchCover("https://cdn.test/a.jpg")
		}
		if got := s.FirstBytes(); !slices.Equal(got, []byte{0x05, 0x05}) {
			t.Errorf("S 各连接首字节 %x，应为 0505（SOCKS5 问候）", got)
		}
	})
	for _, c := range []struct {
		name   string
		server func(p1, p2, p3 string) string
	}{
		{"#15 空白分隔、https 取 https= 项", func(p1, p2, _ string) string { return "http=" + p1 + " https=" + p2 }},
		{"#15 同一 scheme 两次取第一个", func(_, p2, p3 string) string { return "https=" + p2 + ";https=" + p3 }},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newProxyFetch(t)
			p1, p2, p3 := startFakeProxy(t, tunnelScript(f.routes)), startFakeProxy(t, tunnelScript(f.routes)), startFakeProxy(t, tunnelScript(f.routes))
			useSystemProxy(t, sysProxy(c.server(p1.Addr, p2.Addr, p3.Addr)))
			if got, _ := fetchCover("https://cdn.test/a.jpg"); !isCoverImage(got) {
				t.Fatalf("应取到图片，got %q", short(got))
			}
			if got := p2.Connects(); !slices.Equal(got, []string{"cdn.test:443"}) {
				t.Errorf("P2 收到 CONNECT %v，应为 [cdn.test:443]", got)
			}
			if n1, n3 := p1.Conns(), p3.Conns(); n1 != 0 || n3 != 0 {
				t.Errorf("P1 %d 个连接、P3 %d 个连接，应为 0、0", n1, n3)
			}
		})
	}
}

// ProxyServer 看不懂或选不出 https 代理时直连（设计 §4.3 第 5 条、§4.8，#14）：http 与 https 目标各一次。
// 预期：都取到图片、直连桩一次、不 panic；gopher://、socks4://、端口不是数字三种在 https 目标上日志恰有一行「not understood」；
// 日志除这一行与 cover fetched 外没有别的行，也不含原文（gopher、socks4、notaport）。
// 反例：""、";;"、"="、"http="、"ftp=127.0.0.1:1" 选不出 https 代理，直连、不打「not understood」；明文目标不解析
// ProxyServer，七种都不打。
//
// 变异自证（隔离副本实测）：明文 http 的一跳也按设置经代理（V18），本例红（gopher://、socks4://、notaport 的明文目标打出
// 「not understood」）。
func TestCoverProxyBadSettings(t *testing.T) {
	const notUnderstood = "proxy setting in system settings not understood; downloading cover direct"
	bad := map[string]bool{"gopher://127.0.0.1:1": true, "socks4://127.0.0.1:1": true, "127.0.0.1:notaport": true}
	for _, server := range []string{"", ";;", "=", "http=", "ftp=127.0.0.1:1", "gopher://127.0.0.1:1", "socks4://127.0.0.1:1", "127.0.0.1:notaport"} {
		for _, target := range []string{"http://cdn.test/a.jpg", "https://cdn.test/a.jpg"} {
			t.Run(server+" "+target, func(t *testing.T) {
				f := newProxyFetch(t)
				useSystemProxy(t, sysProxy(server))
				if got, _ := fetchCover(target); !isCoverImage(got) {
					t.Fatalf("应取到图片，got %q", short(got))
				}
				if n := f.direct.Load(); n != 1 {
					t.Errorf("直连桩 %d 次，应为 1", n)
				}
				logOut := f.log.String()
				want := 0
				if bad[server] && strings.HasPrefix(target, "https:") {
					want = 1
				}
				if n := strings.Count(logOut, notUnderstood); n != want {
					t.Errorf("「not understood」%d 行，应为 %d；日志 %q", n, want, logOut)
				}
				for _, raw := range []string{"gopher", "socks4", "notaport"} {
					if strings.Contains(logOut, raw) {
						t.Errorf("日志不应含原文 %q，got %q", raw, logOut)
					}
				}
				for _, line := range strings.Split(strings.TrimSpace(logOut), "\n") {
					if !strings.Contains(line, notUnderstood) && !strings.Contains(line, "cover fetched") {
						t.Errorf("多出一行 %q", line)
					}
				}
			})
		}
	}
}

// 读系统代理出错（打不开键、缺 ProxyEnable 之外的错误）按未设代理直连，打一条 Detail（设计 §4.2、§4.8；设计未编号，计划补）。
// 预期：取到图片、直连桩一次；日志恰一行「failed to read the system proxy setting; downloading cover direct: access denied」。
// 反例：这一行与其余各行同进暂存区，直连桩挂住时调用方取消，整个日志为空（#168）。
//
// 变异自证（隔离副本实测）：调用方取消时仍输出暂存区（V29 的形态；T4 时暂存区在取消路径上为空、测不出），本例红（调用方取消）。
func TestCoverProxyRegistryReadError(t *testing.T) {
	const want = "failed to read the system proxy setting; downloading cover direct: access denied"
	useSystemReadError := func(t *testing.T) {
		orig := coverSystemProxy
		coverSystemProxy = func() (coverSysProxy, error) { return coverSysProxy{}, errors.New("access denied") }
		t.Cleanup(func() { coverSystemProxy = orig })
	}
	t.Run("直连", func(t *testing.T) {
		f := newProxyFetch(t)
		useSystemReadError(t)
		if got, _ := fetchCover("https://cdn.test/a.jpg"); !isCoverImage(got) {
			t.Fatalf("应取到图片，got %q", short(got))
		}
		if n := f.direct.Load(); n != 1 {
			t.Errorf("直连桩 %d 次，应为 1", n)
		}
		if logOut := f.log.String(); strings.Count(logOut, want) != 1 {
			t.Errorf("日志应恰有一行含 %q，got %q", want, logOut)
		}
	})
	t.Run("调用方取消", func(t *testing.T) {
		f := newProxyFetch(t)
		useSystemReadError(t)
		started, signal := signalOnce()
		useDirectStub(t, func(r *http.Request) (*http.Response, error) { signal(); return stubHang(r) })
		uri, _, d := fetchCancelAfter(t, "https://cdn.test/a.jpg", started)
		if uri != "" || d >= 500*time.Millisecond {
			t.Errorf("取消后 %v 返回 %q，应在 500 ms 内返回空串", d, short(uri))
		}
		if logOut := f.log.String(); logOut != "" {
			t.Errorf("调用方取消，日志应为空，got %q", logOut)
		}
	})
}

// 系统代理每次下载读一次、不缓存（设计 §4.2，#17）：seam 依次返回关、指向 P、关，连下三次。
// 预期：依次直连、经 P、直连；seam 读了 3 次。
// 反例：中间一次的设置不影响前后两次（关着时 P 零 CONNECT）。
//
// 变异自证（隔离副本实测）：系统代理只读一次并缓存（V11），本例红。
func TestCoverProxyReadsSettingsEachCall(t *testing.T) {
	f := newProxyFetch(t)
	p := startFakeProxy(t, tunnelScript(f.routes))
	off := coverSysProxy{server: p.Addr}
	reads := useSystemProxy(t, off, sysProxy(p.Addr), off)
	for i, want := range []struct {
		direct   int32
		connects int
	}{{1, 0}, {1, 1}, {2, 1}} {
		if got, _ := fetchCover("https://cdn.test/a.jpg"); !isCoverImage(got) {
			t.Fatalf("第 %d 次应取到图片，got %q", i+1, short(got))
		}
		if n, c := f.direct.Load(), len(p.Connects()); n != want.direct || c != want.connects {
			t.Errorf("第 %d 次之后直连桩 %d 次、P %d 个 CONNECT，应为 %d、%d", i+1, n, c, want.direct, want.connects)
		}
	}
	if n := reads.Load(); n != 3 {
		t.Errorf("系统代理 seam 读了 %d 次，应为 3", n)
	}
}

// 绕过列表（设计 §4.4，#18～#24、Review Focus 第 4 条）：系统代理指向 P，命中 ProxyOverride 的一跳直连，按不含端口的主机名匹配；
// 不命中的经 P，CONNECT 带原端口。
// 预期：#18、#19（大写、空白与空项）、#22（<local> 与不含点的主机名）、RF4 第一例（*.test 与 cdn.test:8443）直连桩一次、
// P 零连接；#20、#21、#23、#24 与 RF4 第二例（空列表）P 收到 CONNECT（cdn.test:443；RF4 为 cdn.test:8443）、直连桩零调用。
// 都取到图片。
// 反例：<local> 不是「全部」（#21 cdn.test 含点，经代理）；非法模式、带 scheme 或端口的条目不命中、不 panic（#23）；本机那一串
// 列的是回环与内网，cdn.test 照样经代理（#24）。
//
// 变异自证（隔离副本实测）：忽略 ProxyOverride（V14），本例红（#18，另 #19、#22、RF4 第一例）。
// 变异自证（隔离副本实测）：<local> 当作全部命中（V14），本例红（#21，另 #24）。
func TestCoverProxyBypass(t *testing.T) {
	for _, c := range []struct {
		name, override, target string
		connect                string // 应收到的 CONNECT；空即应直连
	}{
		{"#18", "*.test", "https://cdn.test/a.jpg", ""},
		{"#19 大写", "*.TEST", "https://cdn.test/a.jpg", ""},
		{"#19 空白与空项", "  ;*.test ; ", "https://cdn.test/a.jpg", ""},
		{"#20", "*.example.com", "https://cdn.test/a.jpg", "cdn.test:443"},
		{"#21", "<local>", "https://cdn.test/a.jpg", "cdn.test:443"},
		{"#22", "<local>", "https://cdnhost/a.jpg", ""},
		{"#23 非法模式", "[", "https://cdn.test/a.jpg", "cdn.test:443"},
		{"#23 带 scheme", "http://cdn.test", "https://cdn.test/a.jpg", "cdn.test:443"},
		{"#23 带端口", "cdn.test:80", "https://cdn.test/a.jpg", "cdn.test:443"},
		{"#24 本机那一串", local24, "https://cdn.test/a.jpg", "cdn.test:443"},
		{"RF4 带端口的目标命中", "*.test", "https://cdn.test:8443/a.jpg", ""},
		{"RF4 带端口的目标不命中", "", "https://cdn.test:8443/a.jpg", "cdn.test:8443"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newProxyFetch(t)
			p := startFakeProxy(t, tunnelScript(f.routes))
			useSystemProxy(t, coverSysProxy{enable: true, server: p.Addr, override: c.override})
			if got, _ := fetchCover(c.target); !isCoverImage(got) {
				t.Fatalf("应取到图片，got %q", short(got))
			}
			if c.connect == "" {
				if n, pn := f.direct.Load(), p.Conns(); n != 1 || pn != 0 {
					t.Errorf("直连桩 %d 次、P %d 个连接，应为 1、0", n, pn)
				}
				return
			}
			if got := p.Connects(); !slices.Equal(got, []string{c.connect}) {
				t.Errorf("P 收到 CONNECT %v，应为 [%s]", got, c.connect)
			}
			if n := f.direct.Load(); n != 0 {
				t.Errorf("直连桩 %d 次，应为 0", n)
			}
		})
	}
}

// 重定向的每一跳在同一份设置上重新选路（设计 §4.1，#25～#28）。
// #25：环境变量对 https 给 B、对明文给 A；https://cdn.test/a 经 B 回 302 到 http://img.test/b。预期 B 恰 1 个 CONNECT、恰 1 个
// 连接，次跳走直连桩（明文不经代理，也不经首跳建好的代理传输），A 零连接。
// #26：同上设置；http://cdn.test/a 走直连桩、回 302 到 https://img.test/b。预期次跳 CONNECT img.test:443 到 B，A 零连接。
// #27：系统代理 P、ProxyOverride=*.bypass.test（环境变量路线另测一遍：对 img.bypass.test 已设、无代理，即 NO_PROXY）；
// https://cdn.test/a 经 P 回 302 到 https://img.bypass.test/b。预期 P 恰 1 个 CONNECT，次跳走直连桩。
// #28：同 #27 设置；https://img.bypass.test/a 走直连桩、回 302 到 https://cdn.test/b。预期次跳 CONNECT cdn.test:443 到 P。
// 都取到图片。
// 反例：首跳经代理不让后面各跳都经代理（#25、#27）；首跳直连不让整趟变成直连（#26、#28）。
//
// 变异自证（隔离副本实测）：路线按首跳定、重定向沿用（V19），本例红（#25、#26、#27、#28）。
// 变异自证（隔离副本实测）：首跳直连时整趟只用直连（V20），本例红（#26、#28）。
// 变异自证（隔离副本实测）：明文 http 的一跳也按设置经代理（V18），本例红（#25 次跳交给首跳建好的代理传输、B 多一个连接；#26）。
func TestCoverProxyRedirectRoutes(t *testing.T) {
	t.Run("#25 https 跳到 http", func(t *testing.T) {
		f := newProxyFetch(t)
		cdn, _, _ := tlsTarget(t, f.ca.leaf(t, "cdn.test"), http.RedirectHandler("http://img.test/b", http.StatusFound))
		a := startFakeProxy(t, tunnelScript(f.routes))
		b := startFakeProxy(t, tunnelScript(map[string]string{"cdn.test:443": cdn}))
		useEnvProxy(t, envByScheme(b.URL, a.URL))
		if got, _ := fetchCover("https://cdn.test/a"); !isCoverImage(got) {
			t.Fatalf("应取到图片，got %q", short(got))
		}
		if bc, bn, n, an := len(b.Connects()), b.Conns(), f.direct.Load(), a.Conns(); bc != 1 || bn != 1 || n != 1 || an != 0 {
			t.Errorf("B %d 个 CONNECT、%d 个连接，直连桩 %d 次、A %d 个连接，应为 1、1、1、0", bc, bn, n, an)
		}
	})
	t.Run("#26 http 跳到 https", func(t *testing.T) {
		f := newProxyFetch(t)
		a := startFakeProxy(t, tunnelScript(f.routes))
		b := startFakeProxy(t, tunnelScript(f.routes))
		useEnvProxy(t, envByScheme(b.URL, a.URL))
		n := useDirectStub(t, stubHosts(t, map[string]string{"cdn.test": "https://img.test/b"}))
		if got, _ := fetchCover("http://cdn.test/a"); !isCoverImage(got) {
			t.Fatalf("应取到图片，got %q", short(got))
		}
		if got := b.Connects(); !slices.Equal(got, []string{"img.test:443"}) {
			t.Errorf("B 收到 CONNECT %v，应为 [img.test:443]", got)
		}
		if dn, an := n.Load(), a.Conns(); dn != 1 || an != 0 {
			t.Errorf("直连桩 %d 次、A %d 个连接，应为 1、0", dn, an)
		}
	})
	routes := []struct {
		name string
		set  func(t *testing.T, p *fakeProxy)
	}{
		{"系统代理", func(t *testing.T, p *fakeProxy) {
			useSystemProxy(t, coverSysProxy{enable: true, server: p.Addr, override: "*.bypass.test"})
		}},
		{"环境变量", func(t *testing.T, p *fakeProxy) {
			useEnvProxy(t, func(u *url.URL) (*url.URL, bool, error) {
				if u.Hostname() == "img.bypass.test" {
					return nil, true, nil
				}
				return p.URL, true, nil
			})
		}},
	}
	for _, r := range routes {
		t.Run("#27 跳进绕过 "+r.name, func(t *testing.T) {
			f := newProxyFetch(t)
			cdn, _, _ := tlsTarget(t, f.ca.leaf(t, "cdn.test"), http.RedirectHandler("https://img.bypass.test/b", http.StatusFound))
			p := startFakeProxy(t, tunnelScript(map[string]string{"cdn.test:443": cdn}))
			r.set(t, p)
			if got, _ := fetchCover("https://cdn.test/a"); !isCoverImage(got) {
				t.Fatalf("应取到图片，got %q", short(got))
			}
			if pc, n := len(p.Connects()), f.direct.Load(); pc != 1 || n != 1 {
				t.Errorf("P %d 个 CONNECT、直连桩 %d 次，应为 1、1", pc, n)
			}
		})
		t.Run("#28 跳出绕过 "+r.name, func(t *testing.T) {
			f := newProxyFetch(t)
			p := startFakeProxy(t, tunnelScript(f.routes))
			r.set(t, p)
			n := useDirectStub(t, stubHosts(t, map[string]string{"img.bypass.test": "https://cdn.test/b"}))
			if got, _ := fetchCover("https://img.bypass.test/a"); !isCoverImage(got) {
				t.Fatalf("应取到图片，got %q", short(got))
			}
			if got := p.Connects(); !slices.Equal(got, []string{"cdn.test:443"}) {
				t.Errorf("P 收到 CONNECT %v，应为 [cdn.test:443]", got)
			}
			if dn := n.Load(); dn != 1 {
				t.Errorf("直连桩 %d 次，应为 1", dn)
			}
		})
	}
}

// envByScheme 是环境变量路线的桩：已设，https 目标返回 https、其余返回 plain。
func envByScheme(https, plain *url.URL) func(*url.URL) (*url.URL, bool, error) {
	return func(u *url.URL) (*url.URL, bool, error) {
		if u.Scheme == "https" {
			return https, true, nil
		}
		return plain, true, nil
	}
}

// https 跳到明文之后，明文那一跳回到直连路径、受拨号检查（设计 §4.7.3，#29）：直连用生产客户端，绕过列表为空；
// https://cdn.test/a 经 P 回 302 到真在听的 http://127.0.0.1:L/，另一例到 http://localhost:L/。
// 预期：返回空串；L 零连接；P 恰 1 个 CONNECT；日志有直连现有的「cover download failed:」一行，不含 retrying direct
// （出错的一跳是直连跳，不回落）。
// 反例：首跳经代理不让次跳免于拨号检查。
//
// 变异自证（隔离副本实测）：分派器的直连跳不经拨号检查（V22），本例红（两例都取到 L 的图片）。
func TestCoverProxyRedirectToPlainKeepsDialCheck(t *testing.T) {
	f := newProxyFetchProdDirect(t)
	lAddr, _, lConns := plainTarget(t, coverImageHandler(t))
	_, lPort, _ := net.SplitHostPort(lAddr)
	for _, loc := range []string{"http://" + lAddr + "/", "http://localhost:" + lPort + "/"} {
		t.Run(loc, func(t *testing.T) {
			f.log.Reset()
			cdn, _, _ := tlsTarget(t, f.ca.leaf(t, "cdn.test"), http.RedirectHandler(loc, http.StatusFound))
			p := startFakeProxy(t, tunnelScript(map[string]string{"cdn.test:443": cdn}))
			useSystemProxy(t, sysProxy(p.Addr))
			if got, _ := fetchCover("https://cdn.test/a"); got != "" {
				t.Fatalf("应返回空串，got %q", short(got))
			}
			if n := len(p.Connects()); n != 1 {
				t.Errorf("P %d 个 CONNECT，应为 1", n)
			}
			if logOut := f.log.String(); !strings.Contains(logOut, "cover download failed:") || strings.Contains(logOut, "retrying direct") {
				t.Errorf("日志应含 cover download failed:、不含 retrying direct，got %q", logOut)
			}
		})
	}
	if n := lConns.Load(); n != 0 {
		t.Errorf("L 收到 %d 个连接，应为 0", n)
	}
}

// 经代理的一跳交出之前校验目标（设计 §4.7.2 第 1 条，#44、#47）：IP 字面量按 isBlockedCoverIP；数字形主机名拒绝；其余本机解析，
// 失败或任一结果命中即拒绝。拒绝即不回落。
// 预期：§4.7.2 反例清单每一行（系统代理指向 P）与环境变量路线下抽的三行都返回空串、FallbackReason 为 http_err、日志含
// 「failed: refused to connect to a private or invalid address」；P 零连接、直连桩零调用。
// 反例：恰等于代理地址的目标（https://127.0.0.1:<P 端口>/）照样拒绝；数字形主机名本机解析得公网地址（useResolver 的默认表，
// 模拟本机与代理解释不一致）照样拒绝；URL 带用户信息时按真正的主机 127.0.0.1 判。
// #268：IPv4 兼容 ::127.0.0.1、NAT64 内嵌回环 64:ff9b::7f00:1、NAT64 本地用途前缀 64:ff9b:1::cb00:710a、本机解析得 NAT64 内嵌
// 169.254.169.254 的主机名、组播 224.0.0.1 与 ff02::1、受限广播 255.255.255.255 同样拒绝；反例是本机解析得 NAT64 内嵌公网地址
// 64:ff9b::cb00:710a（DNS64 网络里公网主机的样子）的 nat64.test，照常经 P 取到图片。
// #269：6to4 内嵌回环、Teredo 客户端字段取反后为回环、IPv4 转换地址内嵌回环、ISATAP 接口标识内嵌回环、站点本地 fec0::1、
// 192.0.0.1、240.0.0.1，以及本机解析得 6to4 内嵌 169.254.169.254 的主机名，同样拒绝。
//
// 变异自证（隔离副本实测）：#268 一例，分别去掉 isBlockedCoverIP 的 ::/96、64:ff9b::/96、64:ff9b:1::/48、组播、受限广播（#269
// 起由 240.0.0.0/4 一支覆盖）一支，对应目标红；64:ff9b::/96 整段拦、不取内嵌地址，nat64.test 红。
// 变异自证（隔离副本实测）：#269 一例，分别去掉 isBlockedCoverIP 的 6to4、Teredo、IPv4 转换地址、ISATAP、fec0::/10、192.0.0.0/24、
// 240.0.0.0/4 一支，对应目标红（去掉 6to4 时 sixtofour.test 一并红）；Teredo 客户端不取反或只判服务器，Teredo 目标红。
//
// 变异自证（隔离副本实测）：删掉交给代理之前的目标校验（V1），本例红。
// 变异自证（隔离副本实测）：本机解析失败当作通过（V3），本例红（nx.test）。
// 变异自证（隔离副本实测）：只校验解析结果的第一个地址（V4），本例红（mixed.test，两条路线）。
// 变异自证（隔离副本实测）：去掉数字形主机名判定（V5），本例红（2130706433、0x7f.1、127.1）。
// 变异自证（隔离副本实测）：经代理那一跳的请求错误照旧在单趟里记原始错误（§4.8），本例红（日志是原始错误、没有分类行）。
// 变异自证（隔离副本实测）：安全拒绝之后仍回落（V9），本例红（#44、#47 直连桩被调用）。
func TestCoverProxyRefusesPrivateTargets(t *testing.T) {
	check := func(t *testing.T, f *proxyFetch, target string) {
		t.Helper()
		f.log.Reset()
		got, out := fetchCover(target)
		if got != "" || out.FallbackReason != "http_err" {
			t.Errorf("%s：返回 %q、FallbackReason %q，应为空串、http_err", target, short(got), out.FallbackReason)
		}
		if logOut := f.log.String(); !strings.Contains(logOut, "failed: refused to connect to a private or invalid address") {
			t.Errorf("%s：日志应含目标被拒的分类行，got %q", target, logOut)
		}
	}
	t.Run("#44 系统代理", func(t *testing.T) {
		f := newProxyFetch(t)
		p := startFakeProxy(t, tunnelScript(f.routes))
		_, pPort, _ := net.SplitHostPort(p.Addr)
		useSystemProxy(t, sysProxy(p.Addr))
		for _, target := range []string{
			"https://127.0.0.1:8765/a.jpg", "https://127.0.0.1:" + pPort + "/a.jpg", "https://[::1]/", "https://[::ffff:127.0.0.1]/",
			"https://10.0.0.5/", "https://172.16.0.1/", "https://192.168.1.1/", "https://100.64.0.1/", "https://0.1.2.3/",
			"https://169.254.169.254/", "https://localhost/", "https://LOCALHOST./", "https://mixed.test/", "https://nx.test/",
			"https://2130706433/", "https://0x7f.1/", "https://127.1/", "https://cdn.test@127.0.0.1/",
		} {
			check(t, f, target)
		}
		if pn, n := p.Conns(), f.direct.Load(); pn != 0 || n != 0 {
			t.Errorf("P %d 个连接、直连桩 %d 次，应为 0、0", pn, n)
		}
	})
	t.Run("#47 环境变量", func(t *testing.T) {
		f := newProxyFetch(t)
		p := startFakeProxy(t, tunnelScript(f.routes))
		useEnvProxy(t, envFixed(p.URL))
		for _, target := range []string{"https://127.0.0.1:8765/a.jpg", "https://localhost/", "https://mixed.test/"} {
			check(t, f, target)
		}
		if pn, n := p.Conns(), f.direct.Load(); pn != 0 || n != 0 {
			t.Errorf("P %d 个连接、直连桩 %d 次，应为 0、0", pn, n)
		}
	})
	t.Run("#268 内嵌 IPv4、组播与受限广播", func(t *testing.T) {
		f := newProxyFetch(t)
		useResolver(t, map[string][]string{"nat64meta.test": {"64:ff9b::a9fe:a9fe"}, "nat64.test": {"64:ff9b::cb00:710a"}})
		nat64, _, _ := tlsTarget(t, f.ca.leaf(t, "nat64.test"), coverImageHandler(t))
		p := startFakeProxy(t, tunnelScript(map[string]string{"nat64.test:443": nat64}))
		useSystemProxy(t, sysProxy(p.Addr))
		for _, target := range []string{
			"https://[::127.0.0.1]/", "https://[64:ff9b::7f00:1]/", "https://[64:ff9b:1::cb00:710a]/", "https://nat64meta.test/",
			"https://224.0.0.1/", "https://[ff02::1]/", "https://255.255.255.255/",
		} {
			check(t, f, target)
		}
		if pn, n := p.Conns(), f.direct.Load(); pn != 0 || n != 0 {
			t.Errorf("P %d 个连接、直连桩 %d 次，应为 0、0", pn, n)
		}
		if got, _ := fetchCover("https://nat64.test/a.jpg"); !isCoverImage(got) {
			t.Errorf("nat64.test 应经 P 取到图片，got %q", short(got))
		}
		if got := p.Connects(); !slices.Equal(got, []string{"nat64.test:443"}) {
			t.Errorf("P 收到 CONNECT %v，应为 [nat64.test:443]", got)
		}
	})
	t.Run("#269 隧道内嵌 IPv4 与其他保留段", func(t *testing.T) {
		f := newProxyFetch(t)
		useResolver(t, map[string][]string{"sixtofour.test": {"2002:a9fe:a9fe::1"}})
		p := startFakeProxy(t, tunnelScript(f.routes))
		useSystemProxy(t, sysProxy(p.Addr))
		for _, target := range []string{
			"https://[2002:7f00:1::1]/", "https://[2001:0:4136:e378:8000:63bf:80ff:fffe]/", "https://[::ffff:0:7f00:1]/",
			"https://[2001:db8::5efe:7f00:1]/", "https://[fec0::1]/", "https://192.0.0.1/", "https://240.0.0.1/", "https://sixtofour.test/",
		} {
			check(t, f, target)
		}
		if pn, n := p.Conns(), f.direct.Load(); pn != 0 || n != 0 {
			t.Errorf("P %d 个连接、直连桩 %d 次，应为 0、0", pn, n)
		}
	})
}

// 重定向的每一跳都在交出之前校验（设计 §4.7.2 第 1 条，#45）：首跳 https://cdn.test/x 经 P 回 302 到 https://10.1.2.3/y，
// 另一例到解析为回环的 https://evil.test/y。
// 预期：返回空串；P 恰 1 个 CONNECT（次跳被拒，P 收不到）；直连桩零调用。
// 反例：首跳通过校验不让次跳免检。
//
// 变异自证（隔离副本实测）：删掉交给代理之前的目标校验（V1），本例红。
// 变异自证（隔离副本实测）：目标校验只做首跳（V2），本例红。
func TestCoverProxyRefusesPrivateRedirect(t *testing.T) {
	for _, loc := range []string{"https://10.1.2.3/y", "https://evil.test/y"} {
		t.Run(loc, func(t *testing.T) {
			f := newProxyFetch(t)
			cdn, _, _ := tlsTarget(t, f.ca.leaf(t, "cdn.test"), http.RedirectHandler(loc, http.StatusFound))
			p := startFakeProxy(t, tunnelScript(map[string]string{"cdn.test:443": cdn}))
			useSystemProxy(t, sysProxy(p.Addr))
			if got, _ := fetchCover("https://cdn.test/x"); got != "" {
				t.Fatalf("应返回空串，got %q", short(got))
			}
			if pc, n := len(p.Connects()), f.direct.Load(); pc != 1 || n != 0 {
				t.Errorf("P %d 个 CONNECT、直连桩 %d 次，应为 1、0", pc, n)
			}
		})
	}
}

// 跳到另一个公网主机照常跟随（设计 §4.7.2，#46）：首跳 https://cdn.test/x 经 P 回 302 到 https://img.test/y。
// 预期：P 收到 [cdn.test:443, img.test:443] 两个 CONNECT；取到图片。
// 反例：次跳校验不误拒公网目标。
func TestCoverProxyFollowsPublicRedirect(t *testing.T) {
	f := newProxyFetch(t)
	cdn, _, _ := tlsTarget(t, f.ca.leaf(t, "cdn.test"), http.RedirectHandler("https://img.test/y", http.StatusFound))
	p := startFakeProxy(t, tunnelScript(map[string]string{"cdn.test:443": cdn, "img.test:443": f.routes["img.test:443"]}))
	useSystemProxy(t, sysProxy(p.Addr))
	if got, _ := fetchCover("https://cdn.test/x"); !isCoverImage(got) {
		t.Fatalf("应取到图片，got %q", short(got))
	}
	if got := p.Connects(); !slices.Equal(got, []string{"cdn.test:443", "img.test:443"}) {
		t.Errorf("P 收到 CONNECT %v，应为 [cdn.test:443 img.test:443]", got)
	}
}

// 配了代理时分派器的直连跳保留拨号检查（设计 §4.7.1，#48）：直连用生产客户端，系统代理指向 P。绕过列表为空时取明文的
// http://127.0.0.1:L/、http://localhost:L/（L 真在听）与 http://10.0.0.5/；ProxyOverride=127.* 时取 https://127.0.0.1:L2/
// （绕过命中，L2 是真在听的 TLS 服务）。
// 预期：都返回空串；L、L2 零连接；P 零连接；日志不含 via proxy。
// 反例：配了代理不让直连跳免于拨号检查。
//
// 变异自证（隔离副本实测）：分派器的直连跳不经拨号检查（V22），本例红（L、L2 收到连接）。
func TestCoverDirectHopKeepsDialCheck(t *testing.T) {
	f := newProxyFetchProdDirect(t)
	p := startFakeProxy(t, tunnelScript(f.routes))
	lAddr, _, lConns := plainTarget(t, coverImageHandler(t))
	_, lPort, _ := net.SplitHostPort(lAddr)
	l2Addr, _, l2Conns := tlsTarget(t, f.ca.leaf(t, "127.0.0.1"), coverImageHandler(t))
	for _, c := range []struct{ target, override string }{
		{"http://" + lAddr + "/", ""},
		{"http://localhost:" + lPort + "/", ""},
		{"http://10.0.0.5/", ""},
		{"https://" + l2Addr + "/", "127.*"},
	} {
		t.Run(c.target, func(t *testing.T) {
			useSystemProxy(t, coverSysProxy{enable: true, server: p.Addr, override: c.override})
			if got, _ := fetchCover(c.target); got != "" {
				t.Errorf("应返回空串，got %q", short(got))
			}
		})
	}
	if ln, l2n, pn := lConns.Load(), l2Conns.Load(), p.Conns(); ln != 0 || l2n != 0 || pn != 0 {
		t.Errorf("L %d、L2 %d、P %d 个连接，应都为 0", ln, l2n, pn)
	}
	if logOut := f.log.String(); strings.Contains(logOut, "via proxy") {
		t.Errorf("日志不应含 via proxy，got %q", logOut)
	}
}

// 分派器的直连传输为空时拒绝直连跳，不退回 http.DefaultTransport（它不做拨号检查、跟随环境变量代理；设计 §4.10）：直连换成
// 不设 Transport 的客户端，配了系统代理，取真在听的明文 http://127.0.0.1:L/。生产的 newCoverClient 恒设 Transport，走不到这一支。
// 预期：返回空串；L 零连接。
// 反例：配了代理的直连跳不因直连传输缺失而免于拨号检查。
//
// 变异自证（隔离副本实测）：直连传输为空时退回 http.DefaultTransport，本例红（取到 L 的图片、L 1 个连接）。
func TestCoverDispatchNilDirectRefuses(t *testing.T) {
	captureCoverLog(t)
	useSystemProxy(t, sysProxy(deadAddr(t)))
	orig := newCoverClient
	newCoverClient = func(timeout time.Duration) *http.Client { return &http.Client{Timeout: timeout} }
	t.Cleanup(func() { newCoverClient = orig })
	lAddr, _, lConns := plainTarget(t, coverImageHandler(t))
	if got, _ := fetchCover("http://" + lAddr + "/"); got != "" {
		t.Errorf("应返回空串，got %q", short(got))
	}
	if n := lConns.Load(); n != 0 {
		t.Errorf("L 收到 %d 个连接，应为 0", n)
	}
}

// 持有匹配受信证书的内网 https 服务经代理（设计 §4.7.3、§6「持有匹配受信证书的内网服务」一行，#52）：本机解析 nas.test 得公网
// 地址 203.0.113.15，假代理把 CONNECT nas.test:443 接到本地一个测试根签给 nas.test 的 TLS 服务（模拟代理侧解析到内网），
// 它对 GET 回一张图片。这是项目负责人已接受的残余风险（2026-12-02「丙的风险接受」），本例如实记录现状，不设变异。
// 预期：该服务的处理函数恰收到 1 个 GET；返回该图片的 data URI；直连桩零调用（不回落）。
func TestCoverProxyTrustedInternalResidual(t *testing.T) {
	f := newProxyFetch(t)
	jpg := photoJPEG(t, 800, 800)
	nas, hits, _ := tlsTarget(t, f.ca.leaf(t, "nas.test"), http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		w.Write(jpg)
	}))
	p := startFakeProxy(t, tunnelScript(map[string]string{"nas.test:443": nas}))
	useSystemProxy(t, sysProxy(p.Addr))
	got, _ := fetchCover("https://nas.test/a.jpg")
	if want := "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(jpg); got != want {
		t.Errorf("应返回该图片的 data URI，got %q", short(got))
	}
	if h, n := hits.Load(), f.direct.Load(); h != 1 || n != 0 {
		t.Errorf("内网服务收到 %d 个 GET、直连桩 %d 次，应为 1、0", h, n)
	}
}

// 日志里的代理只写 scheme://host:port，不带账号密码（设计 §4.8，#54、Review Focus 第 5 条）：环境变量返回
// http://user:secret@<deadAddr>；另一例系统 ProxyServer 为 user:secret@<deadAddr>。代理不在听，那一跳失败。
// 预期：日志含 http://<deadAddr>，不含 user、secret。只断言日志：T6 起这里会回落直连。
// 反例：用 URL.String()（含密码）或 URL.Redacted()（保留用户名）都会漏出。
//
// 变异自证（隔离副本实测）：日志用 URL.Redacted()（V25），本例红；用 URL.String()（V25），本例红。
func TestCoverProxyLogHidesCredentials(t *testing.T) {
	for _, c := range []struct {
		name string
		set  func(t *testing.T, dead string)
	}{
		{"环境变量", func(t *testing.T, dead string) { useEnvProxy(t, envFixed(mustParseURL(t, "http://user:secret@"+dead))) }},
		{"系统代理", func(t *testing.T, dead string) { useSystemProxy(t, sysProxy("user:secret@"+dead)) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newProxyFetch(t)
			dead := deadAddr(t)
			c.set(t, dead)
			fetchCover("https://cdn.test/a.jpg")
			logOut := f.log.String()
			if !strings.Contains(logOut, "http://"+dead) {
				t.Errorf("日志应含 http://%s，got %q", dead, logOut)
			}
			for _, cred := range []string{"user", "secret"} {
				if strings.Contains(logOut, cred) {
					t.Errorf("日志不应含 %q，got %q", cred, logOut)
				}
			}
		})
	}
}

// 环境变量写错时直连，「not understood」一行不带错误原文（设计 §4.8，#55）：环境变量路线返回已设与错误
// invalid proxy "http://user:secret@x"，目标 https。
// 预期：取到图片（直连桩一次）；日志恰一行含「proxy setting in environment variables not understood」，不含 secret。
//
// 变异自证（隔离副本实测）：「not understood」一行带上错误文本（V26），本例红。
func TestCoverProxyBadEnvHidesError(t *testing.T) {
	f := newProxyFetch(t)
	useEnvProxy(t, func(*url.URL) (*url.URL, bool, error) {
		return nil, true, errors.New(`invalid proxy "http://user:secret@x"`)
	})
	if got, _ := fetchCover("https://cdn.test/a.jpg"); !isCoverImage(got) {
		t.Fatalf("应取到图片，got %q", short(got))
	}
	if n := f.direct.Load(); n != 1 {
		t.Errorf("直连桩 %d 次，应为 1", n)
	}
	logOut := f.log.String()
	if strings.Count(logOut, "proxy setting in environment variables not understood") != 1 || strings.Contains(logOut, "secret") {
		t.Errorf("日志应恰有一行「not understood」、不含 secret，got %q", logOut)
	}
}

// 代理传输的拨号限制拒绝归「代理连不上」，不归「目标被拒」（主会话核定，设计 §4.8 失败分类）：系统代理写成非 ASCII 主机名
// http://bücher.test:P，net/http 拨的是 punycode 地址，与规范地址对不上，代理传输不拨（errCoverProxyDialRefused）。
// 预期：P 零连接；日志的失败行分类为 proxy unreachable。只断言日志：T6 起这里会回落直连。
// 反例：日志不含 refused to connect to a private or invalid address（目标 cdn.test 本身通过了校验）。
//
// 变异自证（隔离副本实测）：拨号限制改回返回 errCoverBlockedAddr（主会话核定前的写法），本例红。
func TestCoverProxyDialRefusalIsProxyUnreachable(t *testing.T) {
	f := newProxyFetch(t)
	p := startFakeProxy(t, tunnelScript(f.routes))
	_, port, _ := net.SplitHostPort(p.Addr)
	useSystemProxy(t, sysProxy("http://bücher.test:"+port))
	fetchCover("https://cdn.test/a.jpg")
	logOut := f.log.String()
	if !strings.Contains(logOut, "failed: proxy unreachable") || strings.Contains(logOut, "refused to connect") {
		t.Errorf("日志应含 failed: proxy unreachable、不含 refused to connect，got %q", logOut)
	}
	if n := p.Conns(); n != 0 {
		t.Errorf("P 收到 %d 个连接，应为 0", n)
	}
}

// 经代理那一跳先看期限与取消，再归类（主会话核定，设计 §4.5、§4.8）：本机解析挂到期限时目标校验返回的是目标被拒的哨兵，
// 仍归 timed out；代理不回 CONNECT 到期同样归 timed out，不带错误原文；本机解析期间调用方取消，整次调用不打日志（#168）。
// 预期：两个到期例返回空串、FallbackReason 为 http_err、日志含「failed: timed out: https://cdn.test/a.jpg」，不含 refused 与
// deadline；P 在解析到期一例零连接；取消一例 500 ms 内返回空串与 CoverActionNone、日志为空。
// 反例：解析到期不记成目标被拒；取消不记成目标被拒。
//
// 变异自证（隔离副本实测）：归类先看目标被拒、后看期限，本例红（本机解析到期）。
// 变异自证（隔离副本实测）：外层不记期限已到（timedOut 恒假），本例红（两个到期例）。
// 变异自证（隔离副本实测）：输出前不复查调用方取消，本例红（本机解析期间取消）。
// 变异自证（隔离副本实测）：经代理那一跳的请求错误照旧在单趟里记原始错误（§4.8），本例红。
func TestCoverProxyTimeoutAndCancelBeforeClassify(t *testing.T) {
	hangResolver := func(t *testing.T, signal func()) {
		orig := coverLookupIPAddr
		coverLookupIPAddr = func(ctx context.Context, _ string) ([]net.IPAddr, error) {
			signal()
			<-ctx.Done()
			return nil, ctx.Err()
		}
		t.Cleanup(func() { coverLookupIPAddr = orig })
	}
	checkTimedOut := func(t *testing.T, f *proxyFetch, budget time.Duration) {
		t.Helper()
		got, out := FetchCoverBase64ContextWithOutcome(context.Background(), "Test", "https://cdn.test/a.jpg", budget)
		if got != "" || out.FallbackReason != "http_err" {
			t.Errorf("返回 %q、FallbackReason %q，应为空串、http_err", short(got), out.FallbackReason)
		}
		logOut := f.log.String()
		if !strings.Contains(logOut, "failed: timed out: https://cdn.test/a.jpg") || strings.Contains(logOut, "refused") || strings.Contains(logOut, "deadline") {
			t.Errorf("日志应含 failed: timed out、不含 refused 与 deadline，got %q", logOut)
		}
	}
	t.Run("本机解析到期", func(t *testing.T) {
		f := newProxyFetch(t)
		p := startFakeProxy(t, tunnelScript(f.routes))
		useSystemProxy(t, sysProxy(p.Addr))
		hangResolver(t, func() {})
		checkTimedOut(t, f, 200*time.Millisecond)
		if n := p.Conns(); n != 0 {
			t.Errorf("P 收到 %d 个连接，应为 0", n)
		}
	})
	t.Run("代理不回 CONNECT 到期", func(t *testing.T) {
		f := newProxyFetch(t)
		p := startFakeProxy(t, func(string) proxyAction { return proxyAction{hang: true} })
		useSystemProxy(t, sysProxy(p.Addr))
		checkTimedOut(t, f, 300*time.Millisecond)
	})
	t.Run("本机解析期间调用方取消", func(t *testing.T) {
		f := newProxyFetch(t)
		p := startFakeProxy(t, tunnelScript(f.routes))
		useSystemProxy(t, sysProxy(p.Addr))
		started, signal := signalOnce()
		hangResolver(t, signal)
		uri, out, d := fetchCancelAfter(t, "https://cdn.test/a.jpg", started)
		if uri != "" || out != (CoverOutcome{Action: CoverActionNone}) || d >= 500*time.Millisecond {
			t.Errorf("取消后 %v 返回 %q、%+v，应在 500 ms 内返回空串与 CoverActionNone", d, short(uri), out)
		}
		if logOut := f.log.String(); logOut != "" {
			t.Errorf("调用方取消，日志应为空，got %q", logOut)
		}
	})
}

// 经代理那一跳的失败分类与是否回落（设计 §4.6、§4.8）：先看期限，再看目标被拒、读体出错、代理状态码、拨代理失败（含拨号限制的
// 拒绝）、CONNECT 非 200，其余归「没拿到响应」。分类只代入数值状态码，不带下层错误原文。
// 预期：见表。
// 反例：期限到时即使另有拨代理失败、502 或目标被拒的哨兵也归 timed out；目标被拒即使另记了拨代理失败也不回落；拨号限制的
// 拒绝（errCoverProxyDialRefused）不归目标被拒；分类文本不含下层错误的任何部分。
//
// 变异自证（隔离副本实测）：归类先看目标被拒、后看期限，本例红（到期且目标被拒一行）。
func TestClassifyCoverProxyFailure(t *testing.T) {
	raw := errors.New("u5er-x:s3cret-x phrase from below")
	blocked := &url.Error{Op: "Get", URL: "https://127.0.0.1/", Err: errCoverBlockedAddr}
	dialRefused := &url.Error{Op: "Get", URL: "https://cdn.test/", Err: &net.OpError{Op: "proxyconnect", Net: "tcp", Err: errCoverProxyDialRefused}}
	for _, c := range []struct {
		name     string
		f        coverHopFailure
		want     string
		fallback bool
	}{
		{"到期", coverHopFailure{err: raw, timedOut: true}, "timed out", false},
		{"到期且拨代理失败", coverHopFailure{err: raw, timedOut: true, dialFailed: true}, "timed out", false},
		{"到期且 502", coverHopFailure{status: 502, timedOut: true}, "timed out", false},
		{"到期且目标被拒（本机解析到期）", coverHopFailure{err: blocked, timedOut: true}, "timed out", false},
		{"目标被拒", coverHopFailure{err: blocked}, "refused to connect to a private or invalid address", false},
		{"目标被拒且记了拨代理失败", coverHopFailure{err: blocked, dialFailed: true}, "refused to connect to a private or invalid address", false},
		{"读体出错", coverHopFailure{status: 200, readFail: true}, "failed while reading the response", false},
		{"407", coverHopFailure{status: 407}, "got HTTP 407 through the proxy", true},
		{"502", coverHopFailure{status: 502}, "got HTTP 502 through the proxy", true},
		{"504", coverHopFailure{status: 504}, "got HTTP 504 through the proxy", true},
		{"拨代理失败", coverHopFailure{err: raw, dialFailed: true}, "proxy unreachable", true},
		{"拨号限制拒绝", coverHopFailure{err: dialRefused}, "proxy unreachable", true},
		{"CONNECT 403", coverHopFailure{err: raw, tunnelCode: 403}, "proxy refused the tunnel (HTTP 403)", true},
		{"CONNECT 407", coverHopFailure{err: raw, tunnelCode: 407}, "proxy refused the tunnel (HTTP 407)", true},
		{"CONNECT 502", coverHopFailure{err: raw, tunnelCode: 502}, "proxy refused the tunnel (HTTP 502)", true},
		{"只有错误", coverHopFailure{err: raw}, "no response through the proxy", true},
	} {
		class, fallback := classifyCoverProxyFailure(c.f)
		if class == nil || class.Error() != c.want || fallback != c.fallback {
			t.Errorf("%s：得 (%v, %v)，应为 (%s, %v)", c.name, class, fallback, c.want, c.fallback)
			continue
		}
		if c.f.err != nil && strings.Contains(class.Error(), c.f.err.Error()) || strings.Contains(class.Error(), "s3cret") {
			t.Errorf("%s：分类 %q 带了下层错误原文", c.name, class)
		}
	}
}

// 调用返回后经代理的连接全部关闭（Review Focus 第 1 条，RF1）：每次调用新建代理传输，代理保活时连接不回收就逐次累积。
// P 把 cdn.test 接到目标（httptest 默认保活），连下 3 次。
// 预期：每次经 P 取到图片（P 共 3 个 CONNECT）；返回后 2 s 内 P 尚未关闭的连接降到 0。
//
// 变异自证（隔离副本实测）：分派器的 CloseIdleConnections 不关代理传输，本例红。
func TestCoverProxyClosesIdleConnections(t *testing.T) {
	f := newProxyFetch(t)
	p := startFakeProxy(t, tunnelScript(f.routes))
	useSystemProxy(t, sysProxy(p.Addr))
	for i := range 3 {
		if got, _ := fetchCover("https://cdn.test/a.jpg"); !isCoverImage(got) {
			t.Fatalf("第 %d 次应取到图片，got %q", i+1, short(got))
		}
	}
	if n := len(p.Connects()); n != 3 {
		t.Fatalf("P %d 个 CONNECT，应为 3（每次经代理）", n)
	}
	eventually(t, "P 尚未关闭的连接降到 0", func() bool { return p.Open() == 0 })
}

// 几家播放器同时取封面（Review Focus 第 2 条，RF2）：各次调用有自己的分派器与失败信号，互不串话。8 个 goroutine 并发，一半取
// https://cdn.test/a.jpg（经 P 取到图片），一半取 https://nx.test/a.jpg（本机解析不出，目标被拒）。
// 预期：前一半都取到图片、后一半都为空串；以 -race 跑无报告。
//
// 变异自证（隔离副本实测）：分派器状态改为包级共享，本例在 -race 下红（DATA RACE）。
func TestCoverProxyConcurrentCalls(t *testing.T) {
	f := newProxyFetch(t)
	p := startFakeProxy(t, tunnelScript(f.routes))
	useSystemProxy(t, sysProxy(p.Addr))
	results := make([]string, 8)
	var wg sync.WaitGroup
	for i := range results {
		wg.Add(1)
		go func() {
			defer wg.Done()
			host := "cdn.test"
			if i%2 == 1 {
				host = "nx.test"
			}
			results[i], _ = fetchCover("https://" + host + "/a.jpg")
		}()
	}
	wg.Wait()
	for i, got := range results {
		if i%2 == 0 && !isCoverImage(got) {
			t.Errorf("第 %d 个（cdn.test）应取到图片，got %q", i, short(got))
		}
		if i%2 == 1 && got != "" {
			t.Errorf("第 %d 个（nx.test）应为空串，got %q", i, short(got))
		}
	}
}
