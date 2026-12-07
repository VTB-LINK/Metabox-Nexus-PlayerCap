package player

import (
	"net"
	"net/url"
	"path"
	"strings"
	"unicode"

	"Metabox-Nexus-PlayerCap/i18n"
)

// proxyFields 按 ; 与空白切分 ProxyServer、ProxyOverride 的原文，空项不计（设计 §4.3 第 1 条、§4.4）。
func proxyFields(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool { return r == ';' || unicode.IsSpace(r) })
}

// proxyServerKeys 是 ProxyServer 里「scheme=地址」项按协议选代理的键（§3.1，WinINet 与 Chromium 认的四个）。
var proxyServerKeys = map[string]bool{"http": true, "https": true, "ftp": true, "socks": true}

// parseProxyServer 解析 ProxyServer 原文，返回 https 目标所用的代理（§4.3）。
// (nil, true)：无代理（直连，不打日志）；(nil, false)：设置看不懂（直连，打「not understood」）；(u, true)：经 u。
func parseProxyServer(server string) (*url.URL, bool) {
	byScheme := map[string]string{} // 「scheme=地址」项，同一 scheme 取第一个
	generic := ""                   // 第一个通用项
	for _, f := range proxyFields(server) {
		scheme, addr, ok := strings.Cut(f, "=")
		scheme = strings.ToLower(scheme)
		// 账号密码可含 =：等号前不是 WinINet 按协议选代理的键、等号后有 @ 又不以 <scheme>:// 起头的，= 在账号密码里，
		// 整项是通用地址；其余未知键的项照旧忽略，不占通用项。
		if ok && (proxyServerKeys[scheme] || !strings.Contains(addr, "@") || schemePrefixed(addr)) {
			if _, seen := byScheme[scheme]; !seen {
				byScheme[scheme] = addr
			}
		} else if generic == "" {
			generic = f
		}
	}
	// http= 等其余项不用：明文 http 的一跳不经代理（§4.1）。
	addr, prefix := "", "http://"
	if a, ok := byScheme["https"]; ok {
		addr = a
	} else if generic != "" {
		addr = generic
	} else if a, ok := byScheme["socks"]; ok {
		addr, prefix = a, "socks5://" // Go 标准库不支持 SOCKS4，按 SOCKS5（§4.3 末段）
	} else {
		return nil, true
	}
	return parseProxyAddr(addr, prefix)
}

// schemePrefixed 报告 s 是否以 <scheme>:// 起头，<scheme> 非空且只含字母、数字、+、-、.（因而不含 @ 与 :）。
func schemePrefixed(s string) bool {
	i := strings.Index(s, "://")
	return i > 0 && strings.TrimLeft(strings.ToLower(s[:i]), "abcdefghijklmnopqrstuvwxyz0123456789+-.") == ""
}

// parseProxyAddr 补全并校验一个代理地址（§4.3 第 4、5 条）：不含 :// 的补 prefix；解析失败、主机为空、scheme 不在
// http、https、socks5、socks5h 之内返回 (nil, false)。ProxyServer 与代理环境变量共用。
func parseProxyAddr(addr, prefix string) (*url.URL, bool) {
	if !strings.Contains(addr, "://") {
		addr = prefix + addr
	}
	u, err := url.Parse(addr)
	if err != nil || u.Hostname() == "" {
		return nil, false
	}
	switch u.Scheme {
	case "http", "https", "socks5", "socks5h":
		return u, true
	}
	return nil, false
}

// proxyBypassed 报告不含端口的 host 是否命中 ProxyOverride（§4.4）。
func proxyBypassed(override, host string) bool {
	host = strings.ToLower(host)
	for _, e := range proxyFields(override) {
		e = strings.ToLower(e)
		switch {
		case e == "<local>":
			if !strings.Contains(host, ".") && net.ParseIP(host) == nil {
				return true
			}
		case e == "<-loopback>", strings.Contains(e, ":"):
			// Chromium 的扩展，以及带 scheme 前缀或端口的条目，一律不命中。
		default:
			if ok, _ := path.Match(e, host); ok { // 模式非法时返回错误，按不命中
				return true
			}
		}
	}
	return false
}

// numericLookingHost 报告 host 是否各段都像数字（十进制，或 0x、0X 开头的十六进制，可无数字）
// 却不是 net.ParseIP 认得的标准 IP 字面量（§4.7.2 第 1 条）。去掉一个尾点再分段，空段即假。
func numericLookingHost(host string) bool {
	if net.ParseIP(host) != nil {
		return false
	}
	for _, seg := range strings.Split(strings.TrimSuffix(host, "."), ".") {
		digits := "0123456789"
		if strings.HasPrefix(seg, "0x") || strings.HasPrefix(seg, "0X") {
			seg, digits = seg[2:], "0123456789abcdefABCDEF"
		} else if seg == "" {
			return false
		}
		if strings.TrimLeft(seg, digits) != "" {
			return false
		}
	}
	return true
}

// proxyCanonicalAddr 返回代理的规范地址：host:port，缺端口按 scheme 补 http 80、https 443、socks5 与 socks5h 1080。
// 补法同 net/http 拨代理时的规范地址（其余 scheme 不补），代理传输的拨号限制按它比对（§4.7.2 第 2 条）。
func proxyCanonicalAddr(u *url.URL) string {
	port := u.Port()
	if port == "" {
		switch u.Scheme {
		case "http":
			port = "80"
		case "https":
			port = "443"
		case "socks5", "socks5h":
			port = "1080"
		}
	}
	return net.JoinHostPort(u.Hostname(), port)
}

// proxyLogName 返回日志里代理的写法 scheme://host:port，端口照 proxyCanonicalAddr 补齐，不含用户信息（§4.8）。
func proxyLogName(u *url.URL) string {
	return u.Scheme + "://" + proxyCanonicalAddr(u)
}

// coverSysProxy 是注册表 Internet Settings 下的三个值（§4.2）。
type coverSysProxy struct {
	enable           bool   // ProxyEnable 非 0
	server, override string // ProxyServer、ProxyOverride 原文
}

// coverProxySettings 是一次下载开始时读的设置快照（§4.1、§4.2），这次下载的每一跳都在它上面选路。
type coverProxySettings struct {
	envSet bool          // 四个代理环境变量任一非空
	sys    coverSysProxy // envSet 为假时读到的系统代理
}

// configured 报告快照里是否配了代理：配了才需要逐跳选路。
func (s coverProxySettings) configured() bool {
	return s.envSet || (s.sys.enable && s.sys.server != "")
}

// coverRoute 是一跳的路线。
type coverRoute struct {
	proxy  *url.URL // nil 即直连
	source string   // i18n.T("environment variables") 或 i18n.T("system settings")；未配代理为空
	bad    bool     // 设置看不懂：直连，按 source 打「not understood」一行
}

// coverHopRoute 决定一跳的路线（§4.1、§4.3、§4.4）。envProxy、envErr 是环境变量路线对这一跳的结果，
// 调用方只在 s.envSet 且 u 为 https 时取得，否则传 nil。
func coverHopRoute(u *url.URL, s coverProxySettings, envProxy *url.URL, envErr error) coverRoute {
	if u.Scheme != "https" {
		return coverRoute{} // 明文 http 与其余 scheme 一律直连（§4.7.3）
	}
	if s.envSet {
		src := i18n.T("environment variables")
		if envErr != nil {
			return coverRoute{source: src, bad: true}
		}
		return coverRoute{proxy: envProxy, source: src} // envProxy 为 nil：NO_PROXY 排除或只设了 HTTP_PROXY，直连、不看系统代理
	}
	if !s.configured() {
		return coverRoute{}
	}
	src := i18n.T("system settings")
	p, ok := parseProxyServer(s.sys.server)
	if !ok {
		return coverRoute{source: src, bad: true}
	}
	if p == nil || proxyBypassed(s.sys.override, u.Hostname()) {
		return coverRoute{source: src}
	}
	return coverRoute{proxy: p, source: src}
}
