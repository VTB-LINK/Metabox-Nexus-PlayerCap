package player

// 本文件只测封面下载的选路与读设置：逐跳选路 coverHopRoute、每次下载的设置快照 readCoverProxySettings 与环境变量路线
// envCoverProxy（#130 设计 §4.1、§4.2）。不起监听、不发请求；端到端的路线由 T5 的用例覆盖。

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// coverHopRoute 按设计 §4.1 决定一跳的路线：明文 http 与其余 scheme 一律直连；https 先看环境变量（设了即只按它，
// 它说不走代理即直连、不再看系统代理，它出错即直连并标为看不懂），再看系统代理（§4.3 解析、§4.4 绕过）。
// 出自设计 #2～#7、#9、#13、#14、#18、#21、#55 的单元层与 Review Focus 第 4 条（带端口的 https 目标按不含端口的主机名
// 匹配绕过列表）。
// 预期：每行给出这一跳的代理（nil 即直连）、来源词与是否看不懂。
// 反例：明文目标即使环境变量路线给了代理、系统代理也开着，仍直连且无来源；环境变量路线不看 ProxyOverride，也不因出错
// 改看系统代理；系统代理只有 http= 项时 https 目标直连但不算看不懂；ProxyEnable 为假或 ProxyServer 为空都算未配；
// <local> 不命中含点的主机名；带端口的目标不命中绕过时照常经代理。
//
// 变异自证（隔离副本实测）：系统代理先于环境变量（V12，单元层），本例红（#5 等五行）。
// 变异自证（隔离副本实测）：环境变量已设但无代理时改看系统代理（V13，单元层），本例红（#6、#7 一行）。
// 变异自证（隔离副本实测）：环境变量出错不标看不懂（#55），本例红。
// 变异自证（隔离副本实测）：明文 http 的一跳也按设置选路（V18，单元层），本例红（#4 三行与 #14 明文一行）。
// 变异自证（隔离副本实测）：绕过列表按带端口的 u.Host 匹配（Review Focus 第 4 条），本例红（RF4 命中一行）。
// 变异自证（隔离副本实测）：忽略 ProxyOverride（V14，单元层），本例红（#18 与 RF4 命中两行）。
func TestCoverHopRoute(t *testing.T) {
	const (
		env  = "environment variables"
		sys  = "system settings"
		none = "nil"
	)
	envA := mustParseURL(t, "http://127.0.0.1:1")
	sysB := coverSysProxy{enable: true, server: "127.0.0.1:7890"}
	sysBVia := func(override string) coverSysProxy {
		return coverSysProxy{enable: true, server: "127.0.0.1:7890", override: override}
	}
	errEnv := errors.New("invalid proxy address")
	for _, c := range []struct {
		name     string
		target   string
		s        coverProxySettings
		envProxy *url.URL
		envErr   error
		want     string
		source   string
		bad      bool
	}{
		// 明文 http 与其余 scheme（#4、§4.7.3）
		{"#4 明文目标、系统代理", "http://cdn.test/a.jpg", coverProxySettings{sys: sysB}, nil, nil, none, "", false},
		{"#4 明文目标、环境变量给了代理", "http://cdn.test/a.jpg", coverProxySettings{envSet: true, sys: sysB}, envA, nil, none, "", false},
		{"#4 明文目标、环境变量出错", "http://cdn.test/a.jpg", coverProxySettings{envSet: true}, nil, errEnv, none, "", false},
		{"#14 明文目标、ProxyServer 看不懂", "http://cdn.test/a.jpg", coverProxySettings{sys: coverSysProxy{enable: true, server: "gopher://127.0.0.1:1"}}, nil, nil, none, "", false},
		{"ftp 目标", "ftp://cdn.test/a", coverProxySettings{envSet: true, sys: sysB}, envA, nil, none, "", false},
		// 环境变量路线（#2、#5、#6、#7、#55）
		{"#2 环境变量", "https://cdn.test/a.jpg", coverProxySettings{envSet: true}, envA, nil, "http://127.0.0.1:1", env, false},
		{"#5 环境变量优先于系统代理", "https://cdn.test/a.jpg", coverProxySettings{envSet: true, sys: sysB}, envA, nil, "http://127.0.0.1:1", env, false},
		{"#6、#7 环境变量已设但无代理，不看系统代理", "https://cdn.test/a.jpg", coverProxySettings{envSet: true, sys: sysB}, nil, nil, none, env, false},
		{"#55 环境变量出错，直连且不看系统代理", "https://cdn.test/a.jpg", coverProxySettings{envSet: true, sys: sysB}, nil, errEnv, none, env, true},
		{"环境变量路线不看 ProxyOverride", "https://cdn.test/a.jpg", coverProxySettings{envSet: true, sys: sysBVia("*.test")}, envA, nil, "http://127.0.0.1:1", env, false},
		// 系统代理（#3、#9、#13、#14）
		{"#3 系统代理", "https://cdn.test/a.jpg", coverProxySettings{sys: sysB}, nil, nil, "http://127.0.0.1:7890", sys, false},
		{"未配任何代理", "https://cdn.test/a.jpg", coverProxySettings{}, nil, nil, none, "", false},
		{"#13 ProxyEnable 为假", "https://cdn.test/a.jpg", coverProxySettings{sys: coverSysProxy{server: "127.0.0.1:7890"}}, nil, nil, none, "", false},
		{"ProxyServer 为空", "https://cdn.test/a.jpg", coverProxySettings{sys: coverSysProxy{enable: true}}, nil, nil, none, "", false},
		{"#9 只有 http= 项", "https://cdn.test/a.jpg", coverProxySettings{sys: coverSysProxy{enable: true, server: "http=127.0.0.1:1"}}, nil, nil, none, sys, false},
		{"#14 https 目标、ProxyServer 看不懂", "https://cdn.test/a.jpg", coverProxySettings{sys: coverSysProxy{enable: true, server: "gopher://127.0.0.1:1"}}, nil, nil, none, sys, true},
		// 绕过列表（#18、#21、Review Focus 第 4 条）
		{"#18 命中绕过", "https://cdn.test/a.jpg", coverProxySettings{sys: sysBVia("*.test")}, nil, nil, none, sys, false},
		{"#21 <local> 不命中含点的主机名", "https://cdn.test/a.jpg", coverProxySettings{sys: sysBVia("<local>")}, nil, nil, "http://127.0.0.1:7890", sys, false},
		{"RF4 带端口的目标按主机名命中绕过", "https://cdn.test:8443/a.jpg", coverProxySettings{sys: sysBVia("*.test")}, nil, nil, none, sys, false},
		{"RF4 带端口的目标不命中绕过即经代理", "https://cdn.test:8443/a.jpg", coverProxySettings{sys: sysBVia("*.example.com")}, nil, nil, "http://127.0.0.1:7890", sys, false},
	} {
		r := coverHopRoute(mustParseURL(t, c.target), c.s, c.envProxy, c.envErr)
		got := none
		if r.proxy != nil {
			got = r.proxy.String()
		}
		if got != c.want || r.source != c.source || r.bad != c.bad {
			t.Errorf("%s：coverHopRoute(%s) = (%s, %q, bad=%v)，应为 (%s, %q, bad=%v)", c.name, c.target, got, r.source, r.bad, c.want, c.source, c.bad)
		}
	}
}

// 系统代理的通用项带账号密码、账号或密码含 = 时（设计 §4.3 第 2 条、Review Focus 第 5 条），https 目标照常经这个代理，
// 来源为系统设置、不算看不懂；日志写法（proxyLogName）不含账号密码。
// 反例：= 不被当作「scheme=地址」的分隔，代理不被静默弃用成直连；与 http= 项混写时通用项照常生效；未知键的项右侧
// 以 <scheme>:// 起头、带账号密码时照旧忽略，不遮蔽其后的通用项、不判为看不懂。
//
// 变异自证（隔离副本实测）：任何 = 都当作「scheme=地址」的分隔（§4.3 第 2 条），本例红（三行）。
// 变异自证（隔离副本实测）：不判别等号后的 <scheme>://，未知键的项带账号密码即当通用地址，本例红（gopher 一行）。
func TestCoverHopRouteProxyServerCredentialsWithEquals(t *testing.T) {
	for _, c := range []struct{ server, want string }{
		{"user:sec=ret@127.0.0.1:7890", "http://user:sec=ret@127.0.0.1:7890"},
		{"us=er:secret@127.0.0.1:7890", "http://us=er:secret@127.0.0.1:7890"},
		{"http=127.0.0.1:1;user:sec=ret@127.0.0.1:7890", "http://user:sec=ret@127.0.0.1:7890"},
		{"gopher=http://user:secret@127.0.0.1:1;127.0.0.1:7890", "http://127.0.0.1:7890"},
	} {
		s := coverProxySettings{sys: coverSysProxy{enable: true, server: c.server}}
		r := coverHopRoute(mustParseURL(t, "https://cdn.test/a.jpg"), s, nil, nil)
		if r.proxy == nil || r.proxy.String() != c.want || r.source != "system settings" || r.bad {
			t.Errorf("ProxyServer %q：coverHopRoute = (%v, %q, bad=%v)，应为 (%s, %q, bad=false)", c.server, r.proxy, r.source, r.bad, c.want, "system settings")
			continue
		}
		if got := proxyLogName(r.proxy); got != "http://127.0.0.1:7890" {
			t.Errorf("ProxyServer %q：proxyLogName = %q，应为 %q", c.server, got, "http://127.0.0.1:7890")
		}
	}
}

// readCoverProxySettings 每次下载读一份设置快照（设计 §4.1、§4.2）：环境变量设了代理即只记这一点、不读注册表；否则读系统
// 代理，原样带出；读注册表出错时返回零值与该错误（由调用方打 Detail、按未设代理处理）。
// 出自设计 #5～#7（设了环境变量即不看系统代理）、#17 的单元层（每次调用都读）与 §4.2。
// 反例：环境变量出错仍算「设了」、不读注册表，错误不由本函数返回；系统代理 seam 连同错误返回的值不带出。
//
// 变异自证（隔离副本实测）：环境变量已设时仍读注册表（§4.1），本例红。
// 变异自证（隔离副本实测）：读注册表出错仍带出读到的值（§4.2），本例红。
// 变异自证（隔离副本实测）：系统代理只读一次并缓存（V11，单元层），本例红。
func TestReadCoverProxySettings(t *testing.T) {
	u := mustParseURL(t, "https://cdn.test/a.jpg")
	sysB := coverSysProxy{enable: true, server: "127.0.0.1:7890", override: "*.test"}
	errReg := errors.New("registry read failed")
	stub := func(t *testing.T, envSet bool, envErr error, s coverSysProxy, sErr error) *int {
		t.Helper()
		origEnv, origSys := coverEnvProxy, coverSystemProxy
		t.Cleanup(func() { coverEnvProxy, coverSystemProxy = origEnv, origSys })
		calls := 0
		coverEnvProxy = func(*url.URL) (*url.URL, bool, error) {
			if envSet && envErr == nil {
				return mustParseURL(t, "http://127.0.0.1:1"), true, nil
			}
			return nil, envSet, envErr
		}
		coverSystemProxy = func() (coverSysProxy, error) { calls++; return s, sErr }
		return &calls
	}
	check := func(t *testing.T, calls *int, wantCalls int, want coverProxySettings, wantErr error) {
		t.Helper()
		got, err := readCoverProxySettings(u)
		if got != want || !errors.Is(err, wantErr) { // wantErr 为 nil 时 errors.Is 只认 err 为 nil
			t.Errorf("readCoverProxySettings = (%+v, %v)，应为 (%+v, %v)", got, err, want, wantErr)
		}
		if *calls != wantCalls {
			t.Errorf("系统代理 seam 调了 %d 次，应为 %d 次", *calls, wantCalls)
		}
	}

	t.Run("环境变量已设", func(t *testing.T) {
		calls := stub(t, true, nil, sysB, nil)
		check(t, calls, 0, coverProxySettings{envSet: true}, nil)
	})
	t.Run("环境变量出错也算已设", func(t *testing.T) {
		calls := stub(t, true, errors.New("invalid proxy address"), sysB, nil)
		check(t, calls, 0, coverProxySettings{envSet: true}, nil)
	})
	t.Run("读系统代理", func(t *testing.T) {
		calls := stub(t, false, nil, sysB, nil)
		check(t, calls, 1, coverProxySettings{sys: sysB}, nil)
		if s, _ := readCoverProxySettings(u); !s.configured() {
			t.Error("系统代理已开且有地址，configured() 应为真")
		}
		if *calls != 2 {
			t.Errorf("连读两次，系统代理 seam 调了 %d 次，应为 2 次（每次读、不缓存）", *calls)
		}
	})
	t.Run("读注册表出错", func(t *testing.T) {
		calls := stub(t, false, nil, sysB, errReg)
		check(t, calls, 1, coverProxySettings{}, errReg)
		if s, _ := readCoverProxySettings(u); s.configured() {
			t.Error("读注册表出错，configured() 应为假")
		}
	})
}

// coverProxyEnvNames 是与封面选路有关的环境变量，大小写两种都列（Linux 上是不同的变量）。
var coverProxyEnvNames = []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "NO_PROXY", "no_proxy", "ALL_PROXY", "all_proxy"}

// clearCoverProxyEnv 把 coverProxyEnvNames 都置空，用例结束时由 t.Setenv 还原。
func clearCoverProxyEnv(t *testing.T) {
	t.Helper()
	for _, n := range coverProxyEnvNames {
		t.Setenv(n, "")
	}
}

// envCoverProxy：HTTPS_PROXY、https_proxy、HTTP_PROXY、http_proxy 任一非空即「设了」（设计 §4.1）。
// Windows 的环境变量名不分大小写，大小写两个名字是同一个变量，逐个设也照样成立。
// 不断言返回的代理：ProxyFromEnvironment 在进程内首次调用时读环境变量并缓存，此后改环境变量不影响它（本包的出货代码
// 只经 envCoverProxy 调它，其余用例经 TestMain 换上的桩）；返回的代理由 TestEnvCoverProxyUsesStdlibResult 在子进程里断言。
// 反例：四个都为空时为未设，且不返回代理与错误；只设 NO_PROXY 或 ALL_PROXY 不算设了（ALL_PROXY 不认，§4.1）。
//
// 变异自证（隔离副本实测）：ALL_PROXY 也算设了（§4.1），本例红。
func TestEnvCoverProxySet(t *testing.T) {
	u := mustParseURL(t, "https://cdn.test/a.jpg")
	clearCoverProxyEnv(t)
	if p, set, err := envCoverProxy(u); set || p != nil || err != nil {
		t.Errorf("四个变量都为空：envCoverProxy = (%v, %v, %v)，应为 (nil, false, nil)", p, set, err)
	}
	for _, n := range []string{"NO_PROXY", "ALL_PROXY"} {
		clearCoverProxyEnv(t)
		t.Setenv(n, "*")
		if _, set, _ := envCoverProxy(u); set {
			t.Errorf("只设了 %s：envCoverProxy 的 set 应为假", n)
		}
	}
	for _, n := range coverProxyEnvNames[:4] {
		clearCoverProxyEnv(t)
		t.Setenv(n, "http://127.0.0.1:7890")
		if _, set, _ := envCoverProxy(u); !set {
			t.Errorf("只设了 %s：envCoverProxy 的 set 应为真", n)
		}
	}
}

// 这一跳要用的代理环境变量看不懂时，envCoverProxy 返回「设了、无代理、errCoverEnvProxy」，由 coverHopRoute 判为看不懂
// （直连、打 #55 那一行、不看系统代理）。要用的那个值按标准库的次序取：https 目标取 HTTPS_PROXY、https_proxy 中第一个
// 非空的，http 目标取 HTTP_PROXY、http_proxy 中第一个非空的；校验同 ProxyServer 的第 4、5 步（§4.3：不含 :// 的补
// http://，解析失败、主机为空、scheme 不在 http、https、socks5、socks5h 之内即看不懂）。出自设计 #55、§4.1 与主会话
// 2026-12-02 的核定。
// 为什么要自己校验（Go 1.26.1 实测，一次性试验程序，未入库）：http.ProxyFromEnvironment 从不对写错的值报错，解析不了的
// 当作未设（127.0.0.1:notaport、开头带空格的得 nil），其余照原样当代理用——http://[bad 与 http:// 得到主机为 http: 的
// 代理，socks4://、ftp://、gopher://、mailto:x 原样返回。
// 反例：https 目标只设了写错的 HTTP_PROXY 不报错（这个值不用于 https 目标，#7）；错误不带原值。
//
// 变异自证（隔离副本实测）：去掉 envCoverProxy 里的这道校验，本例红。
// 变异自证（隔离副本实测）：校验取四个变量中第一个非空的、不分目标 scheme，本例红（https 目标只设 HTTP_PROXY 一行）。
func TestEnvCoverProxyNotUnderstood(t *testing.T) {
	https := mustParseURL(t, "https://cdn.test/a.jpg")
	for _, v := range []string{
		"http://[bad", "http://", "://x", "socks4://127.0.0.1:1", "ftp://127.0.0.1:1", "gopher://127.0.0.1:1",
		"mailto:x", "127.0.0.1:notaport", " http://127.0.0.1:1", "http://user:secret@[bad",
	} {
		clearCoverProxyEnv(t)
		t.Setenv("HTTPS_PROXY", v)
		p, set, err := envCoverProxy(https)
		if p != nil || !set || !errors.Is(err, errCoverEnvProxy) {
			t.Errorf("HTTPS_PROXY=%q：envCoverProxy = (%v, %v, %v)，应为 (nil, true, errCoverEnvProxy)", v, p, set, err)
		}
		if err != nil && strings.Contains(err.Error(), v) {
			t.Errorf("HTTPS_PROXY=%q：错误文本 %q 不应含原值", v, err)
		}
	}

	clearCoverProxyEnv(t)
	t.Setenv("HTTP_PROXY", "socks4://127.0.0.1:1")
	if p, set, err := envCoverProxy(mustParseURL(t, "http://cdn.test/a.jpg")); p != nil || !set || !errors.Is(err, errCoverEnvProxy) {
		t.Errorf("http 目标、HTTP_PROXY 看不懂：envCoverProxy = (%v, %v, %v)，应为 (nil, true, errCoverEnvProxy)", p, set, err)
	}
	// 这一行交给 ProxyFromEnvironment，返回的代理是进程内缓存的值，不断言。
	if _, set, err := envCoverProxy(https); !set || err != nil {
		t.Errorf("https 目标、只设了看不懂的 HTTP_PROXY：envCoverProxy 的 (set, err) = (%v, %v)，应为 (true, nil)", set, err)
	}
}

// coverEnvProxyHelperEnv 设为 1 时，TestEnvCoverProxyHelperProcess 作为子进程运行。
const coverEnvProxyHelperEnv = "PLAYERCAP_ENVPROXY_HELPER"

// TestEnvCoverProxyHelperProcess 不是独立用例：仅在 coverEnvProxyHelperEnv=1 时作为子进程运行，按子进程的环境变量对
// https://cdn.test/a.jpg 调一次 envCoverProxy 并打印结果。未设该变量时直接返回。
func TestEnvCoverProxyHelperProcess(t *testing.T) {
	if os.Getenv(coverEnvProxyHelperEnv) != "1" {
		return
	}
	p, set, err := envCoverProxy(mustParseURL(t, "https://cdn.test/a.jpg"))
	got := "nil"
	if p != nil {
		got = p.String()
	}
	fmt.Printf("ENVPROXY %s %v %v\n", got, set, err)
}

// 校验通过的值照旧交 http.ProxyFromEnvironment，返回它的结果（含 NO_PROXY）。ProxyFromEnvironment 在进程内缓存首次
// 读到的环境变量，所以每个值起一个子进程（本测试二进制，只跑 TestEnvCoverProxyHelperProcess）。按标准库行为如实断言：
// 只写主机与端口、不带 scheme 的值，标准库补 http://（与 ProxyServer 的补法相同，§4.3 第 4 条）。出自设计 #2、#6 与主会话
// 2026-12-02 的核定。
// 反例：带账号密码的值照常可用（返回的代理含账号密码，日志由 proxyLogName 去掉，§4.8）；NO_PROXY 命中时无代理、无错误。
//
// 变异自证（隔离副本实测）：校验时不给不含 :// 的值补 http://（§4.3 第 4 条），本例红（不带 scheme 的三行）。
func TestEnvCoverProxyUsesStdlibResult(t *testing.T) {
	for _, c := range []struct{ httpsProxy, noProxy, want string }{
		{"127.0.0.1:7890", "", "http://127.0.0.1:7890 true <nil>"},
		{"proxy.corp:8080", "", "http://proxy.corp:8080 true <nil>"},
		{"proxy.corp", "", "http://proxy.corp true <nil>"},
		{"HTTP://127.0.0.1:1", "", "http://127.0.0.1:1 true <nil>"},
		{"https://127.0.0.1:1", "", "https://127.0.0.1:1 true <nil>"},
		{"socks5://127.0.0.1:1", "", "socks5://127.0.0.1:1 true <nil>"},
		{"socks5h://127.0.0.1:1", "", "socks5h://127.0.0.1:1 true <nil>"},
		{"http://user:secret@127.0.0.1:7890", "", "http://user:secret@127.0.0.1:7890 true <nil>"},
		{"http://127.0.0.1:7890", "cdn.test", "nil true <nil>"},
	} {
		cmd := exec.Command(os.Args[0], "-test.run=^TestEnvCoverProxyHelperProcess$")
		cmd.Env = os.Environ()
		for _, n := range coverProxyEnvNames { // 后写的覆盖先写的（Windows 上不分大小写），屏蔽跑测试那台机器的设置
			cmd.Env = append(cmd.Env, n+"=")
		}
		cmd.Env = append(cmd.Env, coverEnvProxyHelperEnv+"=1", "HTTPS_PROXY="+c.httpsProxy, "NO_PROXY="+c.noProxy)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("HTTPS_PROXY=%q：子进程出错：%v\n%s", c.httpsProxy, err, out)
		}
		got := ""
		for _, line := range strings.Split(string(out), "\n") {
			if rest, ok := strings.CutPrefix(strings.TrimSpace(line), "ENVPROXY "); ok {
				got = rest
			}
		}
		if got != c.want {
			t.Errorf("HTTPS_PROXY=%q NO_PROXY=%q：子进程得 %q，应为 %q", c.httpsProxy, c.noProxy, got, c.want)
		}
	}
}
