package player

// 本文件只测封面代理设置的纯函数：ProxyServer 的解析、绕过列表的匹配、数字形主机名的判定，以及代理的规范地址与日志
// 写法（#130 设计 §4.3、§4.4、§4.7.2、§4.8）。

import (
	"net/url"
	"strings"
	"testing"
)

func mustParseURL(t *testing.T, s string) *url.URL {
	t.Helper()
	u, err := url.Parse(s)
	if err != nil {
		t.Fatalf("%q: %v", s, err)
	}
	return u
}

// parseProxyServer 按设计 §4.3 从 ProxyServer 原文选出 https 目标所用的代理：https= 优先，其次通用项，再次 socks=；
// 同一 scheme 取第一个；http=、ftp= 等项不用。出自设计 #14（无代理与看不懂的各种写法）、#15（分隔符与重复项）、
// #16（不带端口）与 Review Focus 第 5 条（带账号密码、IPv6）。
// 预期：无代理返回 (nil, true)；scheme 不认、端口不是数字、地址为空返回 (nil, false)；其余返回补全后的代理 URL。
// 反例：只有 http=、ftp= 时不选代理；https= 不论出现在通用项之前还是之后都优先；socks= 遇到通用项让位；
// https= 地址为空判为看不懂，不当作无代理；账号或密码含 = 的通用项照常可用，= 原样保留，不当作「scheme=地址」；
// 键是 http、https、ftp、socks 之一的项即使地址带含 = 的账号密码也按键处理；其余键的项等号后无 @ 的照旧忽略；
// 其余键的项等号后以 <scheme>:// 起头、带账号密码的同样忽略，不占通用项、不挡 socks=，与通用项的先后不影响结果。
//
// 变异自证（隔离副本实测）：任何 = 都当作「scheme=地址」的分隔（§4.3 第 2 条），本例红（通用项账号或密码含 = 的九行）。
// 变异自证（隔离副本实测）：等号前不是 http、https、ftp、socks 的项一律当通用地址（§4.3 第 3 条），本例红（"="、gopher= 等六行）。
// 变异自证（隔离副本实测）：不判别等号后的 <scheme>://，未知键的项带账号密码即当通用地址，本例红（gopher=http:// 四行）。
// 变异自证（隔离副本实测）：https= 的地址补成 https://（V15，单元层），本例红。
// 变异自证（隔离副本实测）：socks= 的地址补成 http://（V16，单元层），本例红。
// 变异自证（隔离副本实测）：https 目标取 http= 项（V17，单元层），本例红。
func TestParseProxyServer(t *testing.T) {
	const none = "nil"
	for _, c := range []struct {
		in, want string
		ok       bool
	}{
		// 无代理
		{"", none, true},
		{";;", none, true},
		{"=", none, true},
		{"http=", none, true},
		{"ftp=127.0.0.1:1", none, true},
		{"http=127.0.0.1:1", none, true},
		{"http=127.0.0.1:1;ftp=127.0.0.1:2", none, true},
		// 看不懂
		{"gopher://127.0.0.1:1", none, false},
		{"socks4://127.0.0.1:1", none, false},
		{"127.0.0.1:notaport", none, false},
		{"https=", none, false},
		// 补全与选项
		{"127.0.0.1:7890", "http://127.0.0.1:7890", true},
		{"127.0.0.1", "http://127.0.0.1", true},
		{"https=127.0.0.1:2", "http://127.0.0.1:2", true},
		{"HTTPS=127.0.0.1:2", "http://127.0.0.1:2", true},
		{"socks=127.0.0.1:3", "socks5://127.0.0.1:3", true},
		{"https=socks5://127.0.0.1:4", "socks5://127.0.0.1:4", true},
		{"socks5://127.0.0.1:4", "socks5://127.0.0.1:4", true},
		{"socks5h://127.0.0.1:4", "socks5h://127.0.0.1:4", true},
		{"https://127.0.0.1:5", "https://127.0.0.1:5", true},
		{"http=127.0.0.1:1;https=127.0.0.1:2", "http://127.0.0.1:2", true},
		{"https=127.0.0.1:2;http=127.0.0.1:1", "http://127.0.0.1:2", true},
		{"http=127.0.0.1:1 https=127.0.0.1:2", "http://127.0.0.1:2", true},
		{"http=127.0.0.1:1\thttps=127.0.0.1:2", "http://127.0.0.1:2", true},
		{"https=127.0.0.1:2;https=127.0.0.1:3", "http://127.0.0.1:2", true},
		{"127.0.0.1:6;https=127.0.0.1:2", "http://127.0.0.1:2", true},
		{"127.0.0.1:6;127.0.0.1:7", "http://127.0.0.1:6", true},
		{"socks=127.0.0.1:3;127.0.0.1:6", "http://127.0.0.1:6", true},
		{"[::1]:7890", "http://[::1]:7890", true},
		{"proxy.corp:8080", "http://proxy.corp:8080", true},
		{"user:secret@127.0.0.1:7890", "http://user:secret@127.0.0.1:7890", true},
		// 账号密码含 =：等号前不是 http、https、ftp、socks，等号后又有 @，整项是通用地址
		{"user:sec=ret@127.0.0.1:7890", "http://user:sec=ret@127.0.0.1:7890", true},
		{"us=er:secret@127.0.0.1:7890", "http://us=er:secret@127.0.0.1:7890", true},
		{"https=user:sec=ret@127.0.0.1:2", "http://user:sec=ret@127.0.0.1:2", true},
		{"https=127.0.0.1:2;user:a=b@127.0.0.1:6", "http://127.0.0.1:2", true},
		{"user:a=b@127.0.0.1:6;https=127.0.0.1:2", "http://127.0.0.1:2", true},
		{"http=127.0.0.1:1;user:a=b@127.0.0.1:6", "http://user:a=b@127.0.0.1:6", true},
		{"socks=127.0.0.1:3;user:a=b@127.0.0.1:6", "http://user:a=b@127.0.0.1:6", true},
		{"user:a=b@127.0.0.1:6;127.0.0.1:7", "http://user:a=b@127.0.0.1:6", true},
		{"HTTP=user:a=b@127.0.0.1:1", none, true},
		{"gopher=127.0.0.1:1", none, true},
		{"http://user:sec=ret@127.0.0.1:7890", "http://user:sec=ret@127.0.0.1:7890", true},
		{"socks5://us=er:p@127.0.0.1:4", "socks5://us=er:p@127.0.0.1:4", true},
		// 未知键的项右侧以 <scheme>:// 起头、带账号密码：照旧忽略，不占通用项
		{"gopher=http://user:secret@127.0.0.1:1", none, true},
		{"gopher=http://user:secret@127.0.0.1:1;127.0.0.1:7890", "http://127.0.0.1:7890", true},
		{"127.0.0.1:7890;gopher=http://user:secret@127.0.0.1:1", "http://127.0.0.1:7890", true},
		{"gopher=http://user:secret@127.0.0.1:1;socks=127.0.0.1:3", "socks5://127.0.0.1:3", true},
		{"gopher=http://u:p@127.0.0.1:1;user:a=b@127.0.0.1:6", "http://user:a=b@127.0.0.1:6", true},
		{"user:a=b@127.0.0.1:6;gopher=http://u:p@127.0.0.1:1", "http://user:a=b@127.0.0.1:6", true},
	} {
		u, ok := parseProxyServer(c.in)
		got := none
		if u != nil {
			got = u.String()
		}
		if got != c.want || ok != c.ok {
			t.Errorf("parseProxyServer(%q) = (%s, %v)，应为 (%s, %v)", c.in, got, ok, c.want, c.ok)
		}
	}
}

// proxyCanonicalAddr 给代理补默认端口（http 80、https 443、socks5 与 socks5h 1080），不含用户信息；代理传输的拨号
// 限制按它比对（设计 §4.7.2 第 2 条）。出自设计 #16 与 Review Focus 第 5 条。
// 反例：带端口的不改端口；IPv6 主机补端口后仍带方括号；账号密码不进地址。
func TestProxyCanonicalAddr(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"http://127.0.0.1", "127.0.0.1:80"},
		{"https://p.test", "p.test:443"},
		{"socks5://127.0.0.1", "127.0.0.1:1080"},
		{"socks5h://127.0.0.1", "127.0.0.1:1080"},
		{"http://127.0.0.1:7890", "127.0.0.1:7890"},
		{"http://[::1]", "[::1]:80"},
		{"http://user:secret@127.0.0.1:7890", "127.0.0.1:7890"},
	} {
		if got := proxyCanonicalAddr(mustParseURL(t, c.in)); got != c.want {
			t.Errorf("proxyCanonicalAddr(%q) = %q，应为 %q", c.in, got, c.want)
		}
	}
}

// proxyLogName 是日志里代理的写法 scheme://host:port（设计 §4.8）：端口补齐，用户名与密码都不出现。
// 出自设计 #54 的单元层与 Review Focus 第 5 条。反例：URL.String() 带密码，URL.Redacted() 保留用户名（设计 §2.4）。
//
// 变异自证（隔离副本实测）：proxyLogName 改用 u.Redacted()（V25，单元层），本例红。
func TestProxyLogName(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"http://user:secret@127.0.0.1:7890", "http://127.0.0.1:7890"},
		{"http://127.0.0.1", "http://127.0.0.1:80"},
		{"socks5://u@[::1]", "socks5://[::1]:1080"},
	} {
		got := proxyLogName(mustParseURL(t, c.in))
		if got != c.want {
			t.Errorf("proxyLogName(%q) = %q，应为 %q", c.in, got, c.want)
		}
		for _, bad := range []string{"user", "secret", "@"} {
			if strings.Contains(got, bad) {
				t.Errorf("proxyLogName(%q) = %q，不应含 %q", c.in, got, bad)
			}
		}
	}
}

// local24 是设计 §2.4 本机那一串 ProxyOverride（#24）。
const local24 = "localhost;127.*;192.168.*;10.*;172.16.*;172.17.*;172.18.*;172.19.*;172.20.*;172.21.*;172.22.*;" +
	"172.23.*;172.24.*;172.25.*;172.26.*;172.27.*;172.28.*;172.29.*;172.30.*;172.31.*;*.local;<local>"

// proxyBypassed 按设计 §4.4 判断不含端口的主机名是否命中 ProxyOverride：按 ; 与空白切分；<local> 只命中不含点、
// 又不是 IP 字面量的主机名；<-loopback> 与带 scheme 或端口的条目不命中；其余条目与主机名都转小写后按 path.Match 匹配，
// 模式非法按不命中。出自设计 #18～#24。
// 反例：<local> 不是「全部」（含点的主机名、IPv6 字面量都不命中）；精确条目不命中子域名；*.test 不命中 test 本身；
// 非法模式不 panic。
//
// 变异自证（隔离副本实测）：<local> 恒命中（V14，单元层），本例红。
// 变异自证（隔离副本实测）：条目与主机名都不转小写（§4.4），本例红。
func TestProxyBypassed(t *testing.T) {
	for _, c := range []struct {
		override, host string
		want           bool
	}{
		{"*.test", "cdn.test", true},
		{"*.TEST", "cdn.test", true},
		{"*.test", "CDN.Test", true},
		{"  ;*.test ; ", "cdn.test", true},
		{"<local>", "cdnhost", true},
		{"<LOCAL>", "cdnhost", true}, // 条目先转小写，<local> 同样不分大小写
		{"<local>", "localhost", true},
		{"*", "cdn.test", true},
		{local24, "192.168.1.1", true},
		{local24, "nas.local", true},

		{"*.example.com", "cdn.test", false},
		{"<local>", "cdn.test", false},
		{"<local>", "::1", false},
		{"<-loopback>", "localhost", false},
		{"[", "cdn.test", false},
		{"http://cdn.test", "cdn.test", false},
		{"cdn.test:80", "cdn.test", false},
		{local24, "cdn.test", false},
		{"cdn.test", "img.cdn.test", false},
		{"*.test", "test", false},
		{"", "cdn.test", false},
	} {
		if got := proxyBypassed(c.override, c.host); got != c.want {
			t.Errorf("proxyBypassed(%q, %q) = %v，应为 %v", c.override, c.host, got, c.want)
		}
	}
}

// numericLookingHost 判定「各段都像数字却不是标准 IP 字面量」的主机名（设计 §4.7.2 第 1 条，经代理时拒绝）：
// 段为十进制，或 0x、0X 开头的十六进制（可无数字）；去掉一个尾点再分段，空段即假。
// 反例：标准 IPv4、IPv6 与 IPv4 映射字面量为假（由 isBlockedCoverIP 处理）；含字母的主机名、0x 后跟非十六进制字符、
// 空主机名与空段为假。
//
// 变异自证（隔离副本实测）：分段前不去尾点（§4.7.2 第 1 条），127.0.0.1. 一例红。
// 变异自证（隔离副本实测）：只认十进制段（§4.7.2 第 1 条），0x7f.1 一例红。
func TestNumericLookingHost(t *testing.T) {
	for _, h := range []string{"2130706433", "0x7f.1", "0X7F.1", "127.1", "0x7F000001", "017700000001", "127.000.000.001", "127.0.0.1.", "0x"} {
		if !numericLookingHost(h) {
			t.Errorf("numericLookingHost(%q) 应为真", h)
		}
	}
	for _, h := range []string{"127.0.0.1", "::1", "::ffff:127.0.0.1", "cdn.test", "0xcdn.test", "123.test", "1.2.3.4.example", "a1", "", "127..1"} {
		if numericLookingHost(h) {
			t.Errorf("numericLookingHost(%q) 应为假", h)
		}
	}
}
