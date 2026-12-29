package player

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"Metabox-Nexus-PlayerCap/i18n"
	"Metabox-Nexus-PlayerCap/logger"
)

var coverLog = logger.New("Cover")

// DefaultCoverTimeout 是调用方不指定超时（timeout <= 0）时一次封面下载的上限，经代理与直连回落两趟共用（#305）。
const DefaultCoverTimeout = 5 * time.Second

// FetchCoverBase64 下载封面图片，经 CoverDataURI 规范化（长边 800）后返回 data URI。
// 等价于使用 context.Background() 调用 FetchCoverBase64Context。
func FetchCoverBase64(playerName string, coverURL string, timeout time.Duration) string {
	return FetchCoverBase64Context(context.Background(), playerName, coverURL, timeout)
}

// FetchCoverBase64WithOutcome 下载封面图片并规范化，同时返回不含 URL 的脱敏处理结果。
func FetchCoverBase64WithOutcome(playerName string, coverURL string, timeout time.Duration) (string, CoverOutcome) {
	return FetchCoverBase64ContextWithOutcome(context.Background(), playerName, coverURL, timeout)
}

// FetchCoverBase64Context 下载封面图片，经 CoverDataURI 规范化（长边 800）后返回 data URI。
// ctx 用于中止在途下载（为 nil 时按 context.Background() 处理）；playerName 用于日志前缀标识调用来源；
// timeout 是下载上限，<= 0 时取 DefaultCoverTimeout；超时或出错则返回空字符串（不阻塞主流程）。
//
// SSRF 加固（issue #12）：只接受 http/https scheme；直连时在拨号回调里对「实际要连的 IP」拒绝
// 回环/内网/链路本地/unspecified 地址。校验落在 DNS 解析之后、connect 之前，对每个候选 IP 逐一
// 检查，天然避开「先 LookupIP 再 Get」的 TOCTOU / DNS-rebinding 窗口。只有 https 的一跳可经代理
// （系统代理或环境变量代理，逐跳选路）；明文 http 的一跳一律直连、受上述检查。经代理的一跳在交给代理
// 之前另做目标校验（checkCoverProxyTarget），见 #130 设计 §4.7。下载出错一律返回空串（降级，沿用本函数
// 既有风格）；规范化失败时原字节照发（见 CoverDataURI）。
//
// 下载失败时记一条 Detail，写明原因（错误、HTTP 状态码、超限或不完整），返回值不变（#199）。经代理那一跳没走通、直连重试
// 一次时，其前另有一条回落行（#130 设计 §4.6）。
// 调用方经 ctx 主动取消（context.Canceled）时静默返回空串，不记 Detail 日志；超时与其他网络错误照常记 Detail（#168）。
func FetchCoverBase64Context(ctx context.Context, playerName string, coverURL string, timeout time.Duration) string {
	uri, _ := FetchCoverBase64ContextWithOutcome(ctx, playerName, coverURL, timeout)
	return uri
}

// FetchCoverBase64ContextWithOutcome 是封面下载与规范化的单一真源实现，额外返回脱敏 CoverOutcome 供 RUM 上报。
func FetchCoverBase64ContextWithOutcome(ctx context.Context, playerName string, coverURL string, timeout time.Duration) (string, CoverOutcome) {
	if ctx == nil {
		ctx = context.Background()
	}
	if coverURL == "" {
		return "", CoverOutcome{Action: CoverActionNone}
	}
	if ctx.Err() == context.Canceled {
		return "", CoverOutcome{Action: CoverActionNone}
	}
	start := time.Now()
	errOutcome := func(reason string) CoverOutcome {
		return CoverOutcome{
			Action:         CoverActionErr,
			FallbackReason: reason,
			DurationMs:     time.Since(start).Milliseconds(),
		}
	}

	// scheme 白名单：挡掉 file://、gopher:// 等可被利用的 scheme。
	u, err := url.Parse(coverURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		coverLog.Detail("[%s] cover URL is not http/https, skipping: %q", playerName, coverURL)
		return "", errOutcome("invalid_scheme")
	}

	// 期限供各趟共用（#130 设计 §4.5）；调用方不指定时取默认值（#305）。
	if timeout <= 0 {
		timeout = DefaultCoverTimeout
	}
	dctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var logs coverLogBuf
	// 设置快照每次下载读一次、不缓存（§4.2）。
	settings, err := readCoverProxySettings(u)
	if err != nil {
		logs.Detail("[%s] failed to read the system proxy setting; downloading cover direct: %v", playerName, err)
	}
	// 每次下载都是一个独立的客户端（独立的 Transport）：不回收的话，对端保活时空闲连接与它的两个 goroutine 会一直留着
	// （Transport 默认没有空闲超时，Body.Close 与 Client.Timeout 都不清理空闲连接）。配了代理时用分派器逐跳选路（§4.1），
	// 它的 CloseIdleConnections 关代理与直连两份传输；不设 Client.Timeout，期限由 dctx 管。
	var d *coverDispatch
	var client *http.Client
	if settings.configured() {
		d = newCoverDispatch(playerName, settings, timeout, &logs)
		client = &http.Client{Transport: d}
	} else {
		client = newCoverClient(timeout)
	}
	res := coverFetchPass(ctx, dctx, playerName, coverURL, client, d, &logs)
	// 不可删去或推迟：期限到后仍在后台进行的拨号、CONNECT 与 TLS 握手只靠它取消，之后才到的连接只靠它关掉（见 newCoverProxyTransport）。
	client.CloseIdleConnections()
	// 单趟记完日志后的连接清理期间调用方也可能取消，输出前再看一次（§4.5、§4.8）；期限到期不算取消，照常输出。经代理那一跳
	// 在本机解析期间被取消时，目标校验返回的是被拒的哨兵而非 context.Canceled，也由这里截住。
	if res.canceled || ctx.Err() == context.Canceled {
		return "", CoverOutcome{Action: CoverActionNone} // 暂存的日志整体丢弃（#168）
	}
	if d != nil && d.last.proxy != nil {
		via, src := proxyLogName(d.last.proxy), d.last.source
		switch {
		case res.reason == "":
			logs.Detail("[%s] cover downloaded via proxy %s (%s)", playerName, via, src)
		case res.proxyErr != nil || coverProxyFallbackStatus(res.status):
			f := coverHopFailure{
				status:     res.status,
				readFail:   res.readFail,
				timedOut:   errors.Is(dctx.Err(), context.DeadlineExceeded),
				dialFailed: d.sig.dialFailed.Load(),
				tunnelCode: int(d.sig.tunnelCode.Load()),
			}
			if !res.readFail {
				f.err = res.proxyErr
			}
			class, fallback := classifyCoverProxyFailure(f)
			if !fallback {
				logs.Detail("[%s] cover download via proxy %s (%s) failed: %v: %s", playerName, via, src, class, coverURL)
				break
			}
			// 回落：从初始 URL 强制直连再试一次，每一跳不选路、照做拨号检查，用剩余预算（§4.5、§4.6）。
			logs.Detail("[%s] cover download via proxy %s (%s) failed: %v; retrying direct: %s", playerName, via, src, class, coverURL)
			direct := newCoverClient(timeout)
			res = coverFetchPass(ctx, dctx, playerName, coverURL, direct, nil, &logs)
			// 不可删去或推迟：理由同第一趟之后那一处。
			direct.CloseIdleConnections()
			// 回落这一趟中途或清理期间被取消：回落行与此前暂存的各行一并丢弃（§4.8）。
			if res.canceled || ctx.Err() == context.Canceled {
				return "", CoverOutcome{Action: CoverActionNone}
			}
		}
	}
	logs.flush()
	if res.reason != "" {
		return "", errOutcome(res.reason)
	}
	// 规范化在输出日志之后进行，它的警告照旧直接输出，排在 cover fetched 之后（§4.5）。
	uri, out := coverDataURIWithOutcome(playerName, coverURL, res.body, res.mime)
	out.DurationMs = time.Since(start).Milliseconds()
	return uri, out
}

// coverLogBuf 是一次封面下载调用的日志暂存区（#130 设计 §4.8 输出时机）：各行按产生顺序记入，调用结束、确认未被调用方
// 取消后由 flush 一次输出，取消时整体丢弃。方法名用 Detail，i18n/catalogcoverage_test.go 按方法名收集格式串字面量，
// 暂存的各行照样受译表门禁。
type coverLogBuf struct{ lines []coverLogLine }

type coverLogLine struct {
	format string
	args   []any
}

// Detail 记入一行，参数同 coverLog.Detail。
func (b *coverLogBuf) Detail(format string, args ...any) {
	b.lines = append(b.lines, coverLogLine{format, args})
}

// flush 按记入顺序经 coverLog.Detail 输出各行。
func (b *coverLogBuf) flush() {
	for _, l := range b.lines {
		coverLog.Detail(l.format, l.args...)
	}
}

// coverPassResult 是「下载一趟」的结果（§4.5）。
type coverPassResult struct {
	body     []byte // 成功时的响应体
	mime     string
	reason   string // 失败时的 FallbackReason：http_err、non_200、too_large、truncated；成功为空
	canceled bool   // 调用方取消（#168）
	status   int    // 交付响应的状态码；没拿到响应为 0
	proxyErr error  // 经代理那一跳的请求或读体错误（未记入 logs，由外层按 §4.8 记分类行）
	readFail bool   // proxyErr 发生在拿到 200 之后
}

// coverFetchPass 用 client 下载一趟（§4.5）：请求带 dctx（各趟共用的期限），调用方取消的判定仍看调用方的 ctx（#168），
// 各行日志记入 logs、不直接输出。d 是 client 的分派器（未配代理时为 nil）：最后一跳经代理时，请求与读体的错误不记日志、
// 交回外层归类（错误原文可能带代理回的内容，§4.8），这一跳收到过响应、出错在处理重定向时的除外（超限或 Location 解析不了，
// 按非 200 记）；407、502、504 同样不记，交外层判回落（§4.6）。
func coverFetchPass(ctx, dctx context.Context, playerName, coverURL string, client *http.Client, d *coverDispatch, logs *coverLogBuf) (res coverPassResult) {
	req, err := http.NewRequestWithContext(dctx, http.MethodGet, coverURL, nil)
	if err != nil {
		logs.Detail("[%s] cover download failed: %v", playerName, err)
		return coverPassResult{reason: "http_err"}
	}
	// 带上通用的浏览器标识（同网易云的歌词请求）：酷狗歌手图的图床拒绝 Go 默认的 User-Agent，http 与 https 都回 403，
	// 换成浏览器标识或不带即 200（#194，2026-11-14 实测）。
	req.Header.Set("User-Agent", "Mozilla/5.0")
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() == context.Canceled && errors.Is(err, context.Canceled) {
			return coverPassResult{canceled: true}
		}
		if d != nil && d.last.proxy != nil {
			// 最后一跳经代理收到了响应、之后客户端处理重定向失败（超过上限时 Do 连同该响应一起返回错误，Location 解析不了时
			// 只返回错误）：代理交付了目标的响应，按其他非 200 处理、不回落（§4.6）。
			if code := d.lastStatus; code != 0 {
				logs.Detail("[%s] cover download failed: HTTP %d: %s", playerName, code, coverURL)
				return coverPassResult{reason: "non_200", status: code}
			}
			return coverPassResult{reason: "http_err", proxyErr: err}
		}
		logs.Detail("[%s] cover download failed: %v", playerName, err)
		return coverPassResult{reason: "http_err"}
	}
	defer resp.Body.Close()
	defer func() { res.status = resp.StatusCode }() // 拿到响应之后的各个返回都带上状态码

	if resp.StatusCode != http.StatusOK {
		if !(d != nil && d.last.proxy != nil && coverProxyFallbackStatus(resp.StatusCode)) {
			logs.Detail("[%s] cover download failed: HTTP %d: %s", playerName, resp.StatusCode, coverURL)
		}
		return coverPassResult{reason: "non_200"}
	}

	// 限制最大 5MB
	const maxSize = 5 * 1024 * 1024
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxSize+1))
	if err != nil {
		if ctx.Err() == context.Canceled && errors.Is(err, context.Canceled) {
			return coverPassResult{canceled: true}
		}
		if d != nil && d.last.proxy != nil {
			return coverPassResult{reason: "http_err", proxyErr: err, readFail: true}
		}
		logs.Detail("[%s] cover download failed while reading: %v: %s", playerName, err, coverURL)
		return coverPassResult{reason: "http_err"}
	}
	if ctx.Err() == context.Canceled {
		return coverPassResult{canceled: true}
	}
	if int64(len(body)) > maxSize {
		logs.Detail("[%s] cover larger than %d bytes, sending the URL only: %s", playerName, maxSize, coverURL)
		return coverPassResult{reason: "too_large"} // 超过上限，放弃 base64，让前端用 URL 加载
	}
	// 校验 Content-Length（如有）防止被 LimitReader 静默截断
	if cl := resp.Header.Get("Content-Length"); cl != "" {
		if expected, err := strconv.ParseInt(cl, 10, 64); err == nil && int64(len(body)) < expected {
			logs.Detail("[%s] cover download incomplete (%d of %d bytes): %s", playerName, len(body), expected, coverURL)
			return coverPassResult{reason: "truncated"} // 下载不完整
		}
	}

	// 根据 URL 后缀或 Content-Type 确定 MIME
	mimeType := "image/jpeg"
	if strings.HasSuffix(coverURL, ".png") {
		mimeType = "image/png"
	} else if ct := resp.Header.Get("Content-Type"); ct != "" && strings.HasPrefix(ct, "image/") {
		mimeType = ct
	}

	logs.Detail("[%s] cover fetched (%d bytes → base64)", playerName, len(body))
	return coverPassResult{body: body, mime: mimeType}
}

// newCoverClient 构造封面下载用的直连 HTTP 客户端；它的传输也是分派器直连跳的传输，它也是回落直连用的客户端（#130 设计
// §4.7.1）。做成包级变量只为测试能换成直连 httptest 回环服务的客户端（生产值的拨号检查拒绝回环地址），生产代码不改它。
var newCoverClient = func(timeout time.Duration) *http.Client {
	// 负值同 0、不设时限：原样交给 net.Dialer.Timeout 时拨号期限已过，走不到拨号检查即超时（§4.5）。
	timeout = max(timeout, 0)
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			// Control 在 DNS 解析之后、connect 之前对每个候选 IP 调一次：命中内网/非法地址即拒绝。
			DialContext: (&net.Dialer{
				Timeout: timeout,
				Control: func(_, address string, _ syscall.RawConn) error {
					host, _, err := net.SplitHostPort(address)
					if err != nil {
						return err
					}
					if ip := net.ParseIP(host); ip == nil || isBlockedCoverIP(ip) {
						return i18n.Errorf("cover download refused to connect to a private or invalid address: %s", address)
					}
					return nil
				},
			}).DialContext,
		},
	}
}

// coverEnvProxy、coverSystemProxy 是封面选路的两个 seam（#130 设计 §4.10）：环境变量路线与读系统代理。
// 生产值不改，只有测试替换。
var (
	coverEnvProxy    = envCoverProxy // func(u *url.URL) (proxy *url.URL, set bool, err error)
	coverSystemProxy = readSystemProxy
)

// errCoverEnvProxy：这一跳要用的代理环境变量看不懂。不带原值（原值可能含密码，§4.8）。
var errCoverEnvProxy = i18n.Sentinel("proxy environment variable not understood")

// envCoverProxy 是环境变量路线（§4.1）：HTTPS_PROXY、https_proxy、HTTP_PROXY、http_proxy 任一非空即 set；ALL_PROXY 不认。
// 这一跳要用的那个值（次序同标准库：https 目标取 HTTPS_PROXY、https_proxy，http 目标取 HTTP_PROXY、http_proxy）先按
// ProxyServer 的补全与校验检查，不过即返回 errCoverEnvProxy；通过的，代理与错误取 http.ProxyFromEnvironment（含
// NO_PROXY；它在进程内首次调用时读环境变量并缓存）。自己先校验，是因为 ProxyFromEnvironment 从不对写错的值报错：
// 解析不了的当作未设，其余原样当代理用，如 http://[bad 得到主机为 http: 的代理、socks4:// 原样返回（Go 1.26.1 实测）。
func envCoverProxy(u *url.URL) (*url.URL, bool, error) {
	if firstEnv("HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy") == "" {
		return nil, false, nil
	}
	raw := ""
	switch u.Scheme {
	case "https":
		raw = firstEnv("HTTPS_PROXY", "https_proxy")
	case "http":
		raw = firstEnv("HTTP_PROXY", "http_proxy")
	}
	if raw != "" {
		if _, ok := parseProxyAddr(raw, "http://"); !ok {
			return nil, true, errCoverEnvProxy
		}
	}
	p, err := http.ProxyFromEnvironment(&http.Request{URL: u})
	return p, true, err
}

// firstEnv 返回 names 中第一个非空的环境变量值，都为空返回空串。
func firstEnv(names ...string) string {
	for _, n := range names {
		if v := os.Getenv(n); v != "" {
			return v
		}
	}
	return ""
}

// readCoverProxySettings 读一份设置快照（§4.1、§4.2）：环境变量设了代理即只记这一点、不读注册表；否则读系统代理。
// 读注册表出错时返回零值与错误，调用方按未设代理处理。
func readCoverProxySettings(u *url.URL) (coverProxySettings, error) {
	if _, set, _ := coverEnvProxy(u); set {
		return coverProxySettings{envSet: true}, nil
	}
	sys, err := coverSystemProxy()
	if err != nil {
		return coverProxySettings{}, err
	}
	return coverProxySettings{sys: sys}, nil
}

// errCoverBlockedAddr：经代理那一跳的目标在交给代理之前被拒（#130 设计 §4.7.2 第 3 条），归「目标被拒」、不回落。
// 只用于代理路径；直连路径的拨号检查照旧（§4.7.1）。
var errCoverBlockedAddr = i18n.Sentinel("cover download refused to connect to a private or invalid address")

// errCoverProxyDialRefused：代理传输被要求拨本次代理以外的地址，不拨即返回（§4.7.2 第 2 条）。出在代理这一侧（如代理主机名
// 非 ASCII，标准库拨的是转成 punycode 的地址），归「代理连不上」（§4.8），与 errCoverBlockedAddr 分开，归类不看出错位置。
var errCoverProxyDialRefused = i18n.Sentinel("cover proxy transport refused to dial an address other than the proxy")

// coverLookupIPAddr、coverProxyRootCAs 是代理路径的两个 seam（§4.10）：本机解析、代理传输的根证书（nil 即系统根证书）。
// 生产值不改，只有测试替换。
var (
	coverLookupIPAddr = net.DefaultResolver.LookupIPAddr
	coverProxyRootCAs *x509.CertPool
)

// checkCoverProxyTarget 在把一跳交给代理之前校验目标主机（§4.7.2 第 1 条），拒绝时返回 errCoverBlockedAddr。
// IP 字面量按 isBlockedCoverIP；数字形主机名即拒（本机与代理可能解释不一致）；其余本机解析（受 ctx 期限约束），
// 出错或为空即拒，任一结果命中 isBlockedCoverIP 即拒。挡不住代理侧的另行解析，那一层由证书校验兜住（§4.7.3）。
func checkCoverProxyTarget(ctx context.Context, host string) error {
	if ip := net.ParseIP(host); ip != nil {
		if isBlockedCoverIP(ip) {
			return errCoverBlockedAddr
		}
		return nil
	}
	if numericLookingHost(host) {
		return errCoverBlockedAddr
	}
	addrs, err := coverLookupIPAddr(ctx, host)
	if err != nil || len(addrs) == 0 {
		return errCoverBlockedAddr
	}
	for _, a := range addrs {
		if isBlockedCoverIP(a.IP) {
			return errCoverBlockedAddr
		}
	}
	return nil
}

// coverHopSignals 记下经代理那一跳的失败信号（§4.8 失败分类）；在 Transport 的拨号 goroutine 里写，故用原子量。
type coverHopSignals struct {
	dialFailed atomic.Bool  // 拨代理失败
	tunnelCode atomic.Int32 // CONNECT 回非 200 时的状态码；0 为未记
}

// reset 清除已记的信号。
func (s *coverHopSignals) reset() {
	s.dialFailed.Store(false)
	s.tunnelCode.Store(0)
}

// newCoverProxyTransport 构造经 proxy 的传输（§4.7.2 第 2、4 条）。拨号只许拨 proxy 的规范地址：别的地址返回
// errCoverProxyDialRefused、不拨，守住「代理传输不直连目标」；代理地址本身不过 isBlockedCoverIP（通常就是 127.0.0.1）。
// 拨代理出错记 dialFailed，CONNECT 回非 200 记状态码。证书校验恒开、不设会话缓存，根证书只经 coverProxyRootCAs 换。
// 不另设拨号与握手时限（§4.5）：请求的期限只约束调用方的等待，后台的拨号、CONNECT 与 TLS 握手不受（标准库让拨号脱离请求的
// 取消，留给后续请求复用）。不泄漏靠每趟之后的 CloseIdleConnections（经 coverDispatch.CloseIdleConnections）：它取消已无
// 等待者的在途拨号，并关掉之后才到的连接。
func newCoverProxyTransport(proxy *url.URL, sig *coverHopSignals) *http.Transport {
	allowed := proxyCanonicalAddr(proxy)
	var d net.Dialer
	return &http.Transport{
		Proxy: http.ProxyURL(proxy),
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if addr != allowed {
				return nil, errCoverProxyDialRefused
			}
			c, err := d.DialContext(ctx, network, addr)
			if err != nil {
				sig.dialFailed.Store(true)
			}
			return c, err
		},
		OnProxyConnectResponse: func(_ context.Context, _ *url.URL, _ *http.Request, resp *http.Response) error {
			if resp.StatusCode != http.StatusOK {
				sig.tunnelCode.Store(int32(resp.StatusCode))
			}
			return nil
		},
		TLSClientConfig: &tls.Config{RootCAs: coverProxyRootCAs},
	}
}

// coverDispatch 是配了代理时下载用的 RoundTripper：每一跳按 coverHopRoute 选路（§4.1），经代理的交给代理传输，直连的交给
// 直连客户端的传输（拨号检查照旧，§4.7.1）。一次调用一个，http.Client 在 Do 所在的 goroutine 里逐跳串行调 RoundTrip，
// sig 之外的字段不需同步。
type coverDispatch struct {
	player     string
	settings   coverProxySettings
	direct     http.RoundTripper // newCoverClient(timeout).Transport；为 nil 时拒绝直连跳，不退回 http.DefaultTransport
	logs       *coverLogBuf
	proxyTr    *http.Transport // 首个经代理的一跳时按该跳的代理建；同一份快照里 https 跳选出的代理只有一个
	sig        coverHopSignals
	last       coverRoute // 最后一跳（出错或交付响应的那一跳）的路线
	lastStatus int        // 最后一跳经代理收到的响应状态码；直连跳或没收到为 0
	badLogged  bool
}

// errCoverNoDirectTransport：分派器没有直连传输（newCoverClient 返回的客户端未设 Transport），拒绝直连跳。
// http.DefaultTransport 不做拨号检查、跟随环境变量代理，不能拿来兜底（§4.7.1）。
var errCoverNoDirectTransport = i18n.Sentinel("cover download has no direct transport")

// newCoverDispatch 为一次调用建分派器：快照 s，直连跳用 newCoverClient(timeout) 的传输，选路时的说明记入 logs。
func newCoverDispatch(playerName string, s coverProxySettings, timeout time.Duration, logs *coverLogBuf) *coverDispatch {
	return &coverDispatch{player: playerName, settings: s, direct: newCoverClient(timeout).Transport, logs: logs}
}

// RoundTrip 给这一跳选路。经代理的一跳先校验目标（§4.7.2 第 1 条），不过即中止，代理收不到它；收到响应时记下状态码。
func (d *coverDispatch) RoundTrip(req *http.Request) (*http.Response, error) {
	var ep *url.URL
	var ee error
	if d.settings.envSet && req.URL.Scheme == "https" {
		ep, _, ee = coverEnvProxy(req.URL)
	}
	r := coverHopRoute(req.URL, d.settings, ep, ee)
	if r.bad && !d.badLogged {
		d.badLogged = true
		d.logs.Detail("[%s] proxy setting in %s not understood; downloading cover direct", d.player, r.source)
	}
	d.last = r
	d.lastStatus = 0
	d.sig.reset()
	if r.proxy == nil {
		if d.direct == nil {
			return nil, errCoverNoDirectTransport
		}
		return d.direct.RoundTrip(req)
	}
	if err := checkCoverProxyTarget(req.Context(), req.URL.Hostname()); err != nil {
		return nil, err
	}
	if d.proxyTr == nil {
		d.proxyTr = newCoverProxyTransport(r.proxy, &d.sig)
	}
	resp, err := d.proxyTr.RoundTrip(req)
	if err == nil {
		d.lastStatus = resp.StatusCode
	}
	return resp, err
}

// CloseIdleConnections 关代理传输与直连传输的空闲连接（§4.5）。
func (d *coverDispatch) CloseIdleConnections() {
	if d.proxyTr != nil {
		d.proxyTr.CloseIdleConnections()
	}
	if c, ok := d.direct.(interface{ CloseIdleConnections() }); ok {
		c.CloseIdleConnections()
	}
}

// coverHopFailure 是经代理那一跳失败时本方记下的信号（§4.8，不解析错误文本）。
type coverHopFailure struct {
	err        error // 请求错误；拿到响应时为 nil
	status     int   // 拿到的响应状态码；没拿到为 0
	readFail   bool  // 拿到 200 之后读体出错
	timedOut   bool  // 这次下载的期限已到
	dialFailed bool
	tunnelCode int
}

// coverProxyFallbackStatus 报告经代理那一跳拿到的状态码是否属于回落的 407、502、504（§4.6 第二行）。
func coverProxyFallbackStatus(code int) bool {
	return code == http.StatusProxyAuthRequired || code == http.StatusBadGateway || code == http.StatusGatewayTimeout
}

// classifyCoverProxyFailure 给出失败分类与是否回落（§4.6、§4.8）。分类只代入数值状态码，不带下层错误。调用方只在 err 非空、
// readFail 或 status 为 407、502、504 时调用。先看期限：本机解析到期时目标校验返回的也是被拒的哨兵，仍归超时。
func classifyCoverProxyFailure(f coverHopFailure) (class error, fallback bool) {
	switch {
	case f.timedOut:
		return i18n.Errorf("timed out"), false
	case errors.Is(f.err, errCoverBlockedAddr):
		return i18n.Errorf("refused to connect to a private or invalid address"), false
	case f.readFail:
		return i18n.Errorf("failed while reading the response"), false
	case coverProxyFallbackStatus(f.status):
		return i18n.Errorf("got HTTP %d through the proxy", f.status), true
	case f.dialFailed || errors.Is(f.err, errCoverProxyDialRefused):
		return i18n.Errorf("proxy unreachable"), true
	case f.tunnelCode != 0:
		return i18n.Errorf("proxy refused the tunnel (HTTP %d)", f.tunnelCode), true
	}
	return i18n.Errorf("no response through the proxy"), true
}

// CoverDataURI 把封面图片规范为长边 800 后编成 data URI（issue #101、#302），b 为空时返回空串。cover_base64 一律经它
// 生成。格式按文件头认 JPEG、PNG、webp（issue #299）。长边恰为 800 的原字节发出、MIME 按格式改正，透明照原样；其余
// 整图等比缩放到长边 800（保持原比例，不裁切、不留边），编码为 PNG、保留透明。处理不了的（读不出头、
// 格式不在白名单、单边超过 8192、CMYK、JPEG 扫描次数超限、估算内存超过 350 MB、解码或编码失败）原字节、原 mime
// 发出，并打一条警告；单边超过 3200 的在解码前打一条警告，每次规范化至多一条警告。在调用方的 goroutine 里同步执行：
// 本机缩放一张 1200² 的 JPEG 约 0.18 s、放大一张 120² 的约 0.38 s（PNG 编码占大头，BenchmarkNormalizeCover），8192² 的基线 JPEG
// 约 1.0～1.2 s（见 coverMemBudget）。
func CoverDataURI(playerName string, b []byte, mime string) string {
	uri, _ := CoverDataURIWithOutcome(playerName, b, mime)
	return uri
}

// CoverDataURIWithOutcome 同 CoverDataURI，另返回脱敏 CoverOutcome 供 RUM 上报。手里已有图片字节、没有封面地址的
// 调用方（applemusic）用它，警告里只有播放器名。
func CoverDataURIWithOutcome(playerName string, b []byte, mime string) (string, CoverOutcome) {
	return coverDataURIWithOutcome(playerName, "", b, mime)
}

// coverDataURIWithOutcome 是 CoverDataURI 的单一真源实现。coverURL 是下载封面的地址（没有的为空串），只用于在
// 警告末尾指明是哪一张。
func coverDataURIWithOutcome(playerName, coverURL string, b []byte, mime string) (string, CoverOutcome) {
	if len(b) == 0 {
		return "", CoverOutcome{Action: CoverActionNone}
	}
	at := ""
	if coverURL != "" {
		at = ": " + coverURL
	}
	start := time.Now()
	warned := false
	out, outMIME, w, h, reason, err := normalizeCoverWithReason(b, mime, func(w, h int) {
		warned = true
		to := coverFit(w, h)
		coverLog.Warn("[%s] cover is %dx%d, larger than %d on a side; decoding and resizing it to %dx%d%s", playerName, w, h, coverWarnSide, to.Dx(), to.Dy(), at)
	})
	durMs := time.Since(start).Milliseconds()
	outcome := CoverOutcome{DurationMs: durMs}
	switch {
	case err != nil:
		if warned { // 每次规范化至多一条 Warn：解码前已警告过的，随后的失败记 Detail
			coverLog.Detail("[%s] cover not normalized, sent as is: %v%s", playerName, err, at)
		} else {
			coverLog.Warn("[%s] cover not normalized, sent as is: %v%s", playerName, err, at)
		}
		outcome.Action = CoverActionFallbackRaw
		outcome.FallbackReason = reason
	case max(w, h) != coverSide: // 与 normalizeCoverWithReason 的放行条件一致
		to := coverFit(w, h)
		coverLog.Detail("[%s] cover resized %dx%d → %dx%d (%d → %d bytes, %v)", playerName, w, h, to.Dx(), to.Dy(), len(b), len(out), time.Since(start))
		outcome.Action = CoverActionResized800
	default:
		outcome.Action = CoverActionPassthrough800
	}
	return "data:" + outMIME + ";base64," + base64.StdEncoding.EncodeToString(out), outcome
}

// isBlockedCoverIP 判断目标 IP 是否属于封面下载 SSRF 防护必须拒绝的范围（issue #12、#268、#269）：
// 回环（127/8、::1）、私有网（RFC1918、IPv6 ULA）、链路本地（169.254/16、fe80::/10）、
// unspecified（0.0.0.0、::）、组播（224/4、ff00::/8）；以及 net 标准库判定之外的保留地址：
// CGNAT 100.64.0.0/10（RFC6598，运营商级 NAT，不属 IsPrivate 但同为内网面）、"本网络" 0.0.0.0/8（0.0.0.0 已由
// IsUnspecified 覆盖，此处补 0.x.x.x 其余）、IETF 协议分配 192.0.0.0/24、保留段 240.0.0.0/4（含受限广播
// 255.255.255.255）、已废弃的站点本地 fec0::/10。IPv6 里内嵌 IPv4 的写法（IPv4 映射地址经 To4 按 IPv4 判）：能可靠取出
// 内嵌 IPv4 的按内嵌地址判——NAT64 众所周知前缀 64:ff9b::/96（DNS64 网络里公网主机解析得的正是这一段）、IPv4 转换地址
// ::ffff:0:0:0/96、6to4 2002::/16、Teredo 2001::/32（服务器与客户端任一被拒即拒）、ISATAP 接口标识；IPv4 兼容地址 ::/96
// （RFC 4291 已废弃）与 NAT64 本地用途前缀 64:ff9b:1::/48（内嵌位置随运营方选的前缀长度而变，无从取出）整段拒绝。
// 命中即拒绝，防封面 URL 被用来探/打本机与内网服务。
func isBlockedCoverIP(ip net.IP) bool {
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsUnspecified() || ip.IsMulticast() {
		return true
	}
	if ip4 := ip.To4(); ip4 != nil {
		// 100.64.0.0/10：首字节 100、次字节高 2 位为 01（即 64–127）
		if ip4[0] == 100 && ip4[1] >= 64 && ip4[1] <= 127 {
			return true
		}
		// 0.0.0.0/8 "本网络"保留段
		if ip4[0] == 0 {
			return true
		}
		if [3]byte(ip4[:3]) == [3]byte{192, 0, 0} { // 192.0.0.0/24 IETF 协议分配（RFC 6890 §2.1）
			return true
		}
		if ip4[0] >= 240 { // 240.0.0.0/4 保留（RFC 1112 §4），含受限广播 255.255.255.255（RFC 919 §7）
			return true
		}
	} else if len(ip) == net.IPv6len {
		switch {
		case [12]byte(ip[:12]) == [12]byte{}: // ::/96 IPv4 兼容地址（RFC 4291 §2.5.5.1）
			return true
		case [12]byte(ip[:12]) == [12]byte{0, 0x64, 0xff, 0x9b}: // 64:ff9b::/96 NAT64（RFC 6052 §2.1），末 4 字节为 IPv4
			return isBlockedCoverIP(ip[12:])
		case [6]byte(ip[:6]) == [6]byte{0, 0x64, 0xff, 0x9b, 0, 1}: // 64:ff9b:1::/48 NAT64 本地用途（RFC 8215）
			return true
		case [12]byte(ip[:12]) == [12]byte{8: 0xff, 9: 0xff}: // ::ffff:0:0:0/96 IPv4 转换地址（RFC 2765 §2.1），末 4 字节为 IPv4
			return isBlockedCoverIP(ip[12:])
		case [4]byte(ip[:4]) == [4]byte{0x20, 0x01}: // 2001::/32 Teredo（RFC 4380 §4），第 4～7 字节为服务器 IPv4，末 4 字节为按位取反的客户端 IPv4
			return isBlockedCoverIP(ip[4:8]) || isBlockedCoverIP(net.IPv4(^ip[12], ^ip[13], ^ip[14], ^ip[15]))
		case ip[0] == 0xfe && ip[1]&0xc0 == 0xc0: // fec0::/10 站点本地（RFC 3879 已废弃）
			return true
		case [2]byte(ip[:2]) == [2]byte{0x20, 0x02} && isBlockedCoverIP(ip[2:6]): // 2002::/16 6to4（RFC 3056 §2），第 2～5 字节为 IPv4；内嵌公网地址时接着看接口标识
			return true
		}
		// ISATAP 接口标识（RFC 5214 §6.1）：第 8～11 字节为 000000ug、00、5e、fe，末 4 字节为 IPv4，可配任意前缀
		if ip[8]&^0x03 == 0 && ip[9] == 0 && ip[10] == 0x5e && ip[11] == 0xfe {
			return isBlockedCoverIP(ip[12:])
		}
	}
	return false
}
