package lyric

// 本文件测 Fetch 对非 200 答复带出的状态码（StatusError）与 IsNotFound 的判定，以及它发出的请求头。
// 经替换 http.DefaultTransport 拦下请求或改投本地 httptest 服务，不联网；本文件的用例不并行。

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"Metabox-Nexus-PlayerCap/i18n"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// stubTransport 让本测试里的 Fetch 都由 f 答复；测试结束还原。
func stubTransport(t *testing.T, f roundTripFunc) {
	t.Helper()
	orig := http.DefaultTransport
	http.DefaultTransport = f
	t.Cleanup(func() { http.DefaultTransport = orig })
}

func reply(status int, body string) roundTripFunc {
	return func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}, Request: r}, nil
	}
}

// 非 200 一律返回 StatusError（状态码可由 errors.As 取出），文案与此前逐字相同；只有 404 是 IsNotFound。
// 变异自证（均实测）：Fetch 改回普通错误 → 各个非 200 例红；IsNotFound 不看状态码 → 各个非 404 例与 TestIsNotFound 的 401、0 红；
// IsNotFound 改成类型断言 → TestIsNotFound 的「wrapped 404」红。
func TestFetchStatusError(t *testing.T) {
	i18n.SetLanguage(i18n.English)
	t.Cleanup(func() { i18n.SetLanguage(i18n.Chinese) })

	for _, status := range []int{404, 401, 403, 400, 500, 502} {
		stubTransport(t, reply(status, ""))
		resp, err := Fetch("4DVJ7B6zpk0gOt0P5ahN1P", "Bearer x", "", "", "", time.Second)
		var se *StatusError
		if resp != nil || !errors.As(err, &se) || se.Status != status {
			t.Errorf("HTTP %d: got (%v, %v), want a StatusError with that status", status, resp, err)
			continue
		}
		if want := fmt.Sprintf("lyrics endpoint returned HTTP %d", status); err.Error() != want {
			t.Errorf("HTTP %d: message %q, want %q (unchanged)", status, err.Error(), want)
		}
		if IsNotFound(err) != (status == http.StatusNotFound) {
			t.Errorf("HTTP %d: IsNotFound = %v", status, IsNotFound(err))
		}
	}

	// 200：照常解析，没有错误。
	stubTransport(t, reply(200, `{"lyrics":{"syncType":"LINE_SYNCED","lines":[]}}`))
	if resp, err := Fetch("id", "Bearer x", "", "", "", time.Second); err != nil || resp == nil || SyncType(resp) != "LINE_SYNCED" {
		t.Errorf("HTTP 200: got (%v, %v)", resp, err)
	}

	// 网络错误、没有 token：不是 StatusError。
	stubTransport(t, func(*http.Request) (*http.Response, error) { return nil, errors.New("connection reset") })
	if _, err := Fetch("id", "Bearer x", "", "", "", time.Second); err == nil || IsNotFound(err) || errors.As(err, new(*StatusError)) {
		t.Errorf("network error: got %v, want a plain error", err)
	}
	if _, err := Fetch("id", "", "", "", "", time.Second); err == nil || errors.As(err, new(*StatusError)) {
		t.Errorf("no token: got %v, want a plain error", err)
	}
}

// Fetch 实际发出的请求头（#264）：页面的 UA 原样带上，没给 UA 时发出的是 Go 默认的 UA（Spotify 边缘回 403 的那个）；
// app-platform 给了用给的、没给用 DefaultAppPlatform（缺这个头服务端回 400）；spotify-app-version 只在给了时发；
// Authorization、Accept、路径与查询串不变。请求经真的 http.Transport 改投本地 httptest 服务，Go 默认 UA 由它照线上的样子补上。
// 变异自证（均实测）：去掉 app-platform 兜底（空值照发，或改回空值不发）→「app-platform 没抓到」「只有 UA」「没给 UA」红；
// 恒用兜底值 →「三项都抓到」「version 没抓到」红；不设 User-Agent → 带 UA 的四例红；恒发 spotify-app-version →
// 「version 没抓到」「只有 UA」「没给 UA」红。
func TestFetchRequestHeaders(t *testing.T) {
	const pageUA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/134.0.6998.178 Safari/537.36 Spotify/1.3.12.2781"
	reqs := make(chan *http.Request, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqs <- r.Clone(context.Background())
		fmt.Fprint(w, `{"lyrics":{"syncType":"LINE_SYNCED","lines":[]}}`)
	}))
	t.Cleanup(srv.Close)
	rt := &http.Transport{}
	t.Cleanup(rt.CloseIdleConnections)
	stubTransport(t, func(r *http.Request) (*http.Response, error) {
		r2 := r.Clone(r.Context())
		r2.URL.Scheme, r2.URL.Host, r2.Host = "http", srv.Listener.Addr().String(), ""
		return rt.RoundTrip(r2)
	})

	cases := []struct {
		name                              string
		platform, version, ua             string
		wantPlatform, wantVersion, wantUA string // wantUA 为空 = 期望 Go 默认的 UA
	}{
		{"三项都抓到", "Win32_x86_64", "1.3.12.2781", pageUA, "Win32_x86_64", "1.3.12.2781", pageUA},
		{"app-platform 没抓到：用兜底值", "", "1.3.12.2781", pageUA, DefaultAppPlatform, "1.3.12.2781", pageUA},
		{"version 没抓到：不发", "Win32_x86_64", "", pageUA, "Win32_x86_64", "", pageUA},
		{"只有 UA", "", "", pageUA, DefaultAppPlatform, "", pageUA},
		{"没给 UA：发出的是 Go 默认的 UA", "", "", "", DefaultAppPlatform, "", ""},
	}
	for _, tc := range cases {
		if _, err := Fetch("4DVJ7B6zpk0gOt0P5ahN1P", "Bearer x", tc.platform, tc.version, tc.ua, 5*time.Second); err != nil {
			t.Errorf("%s：Fetch 失败：%v", tc.name, err)
			continue
		}
		r := <-reqs
		h := r.Header
		if r.URL.Path != "/color-lyrics/v2/track/4DVJ7B6zpk0gOt0P5ahN1P" || r.URL.RawQuery != "format=json&vocalRemoval=false&market=from_token" {
			t.Errorf("%s：请求地址 %s?%s 变了", tc.name, r.URL.Path, r.URL.RawQuery)
		}
		if h.Get("Authorization") != "Bearer x" || h.Get("Accept") != "application/json" {
			t.Errorf("%s：Authorization=%q Accept=%q", tc.name, h.Get("Authorization"), h.Get("Accept"))
		}
		if got := h.Values("App-Platform"); len(got) != 1 || got[0] != tc.wantPlatform {
			t.Errorf("%s：app-platform=%q，期望恰一个 %q", tc.name, got, tc.wantPlatform)
		}
		if got, ok := h["Spotify-App-Version"]; (tc.wantVersion == "") == ok || (ok && (len(got) != 1 || got[0] != tc.wantVersion)) {
			t.Errorf("%s：spotify-app-version=%q（有=%v），期望 %q", tc.name, got, ok, tc.wantVersion)
		}
		ua := h.Get("User-Agent")
		if tc.wantUA == "" {
			if !strings.HasPrefix(ua, "Go-http-client/") {
				t.Errorf("%s：User-Agent=%q，期望 Go 默认的 UA", tc.name, ua)
			}
		} else if ua != tc.wantUA {
			t.Errorf("%s：User-Agent=%q，期望页面的 UA", tc.name, ua)
		}
	}
}

// IsNotFound 只认 StatusError 的状态码：包了一层照样认，文案里写着 404 的普通错误不认。
func TestIsNotFound(t *testing.T) {
	nf := &StatusError{Status: 404, Err: errors.New("x")}
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"404", nf, true},
		{"wrapped 404", fmt.Errorf("layer: %w", nf), true},
		{"401", &StatusError{Status: 401, Err: errors.New("x")}, false},
		{"0", &StatusError{Status: 0, Err: errors.New("x")}, false},
		{"plain error saying 404", errors.New("lyrics endpoint returned HTTP 404"), false},
	}
	for _, c := range cases {
		if got := IsNotFound(c.err); got != c.want {
			t.Errorf("%s: IsNotFound = %v, want %v", c.name, got, c.want)
		}
	}
}
