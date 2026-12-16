package coolradio

// 本文件测读数的判定（设计 2.1、2.3、2.4、4.5，第 1～11 条）：读数到显示项、页面未就绪与改版，封面的还原，
// 歌名的指纹。读数夹具 testdata/reading-*.json 由研究产物 round2 的 cdp-state-playing.json 与
// cdp-state-after-restart.json 按 4.3 的输出形状转写，只取所需字段；播放中的 md.art 是该读数里 lastMetadata.artwork
// 的原文（/img_proxy?b64= 形式），解码后与该读数的 song.art 逐字相同。
//
// 变异自证（go test -overlay 换入改过的 classify.go，实测变红的用例；会话一级同时变红的见 session_test.go）：
//   - 判歌不看 md.noSong：TestClassifyProgrammeFromMetadata、TestClassifyNoItem、TestClassifyItemKey（第 5、6 条）；
//   - 不看 programme、不看 vod：TestClassifyNoItem（第 6 条）；
//   - loading 当暂停：TestClassifyPlayingStates（第 3 条）；
//   - 节目项的名称取台名或 song.title：TestClassifyFixtures、TestClassifyEmptySinger、TestClassifyProgrammeFromMetadata
//     （第 2、4、5 条）；
//   - 封面直接用 md.art、不还原：TestClassifyFixtures、TestClassifySongCoverFromDisplay（第 1、9 条）；
//   - 歌曲项封面取 song.art（读数里补上该字段）：TestClassifyFixtures、TestClassifySongCoverFromDisplay（第 1、9 条）；
//   - 不校验还原结果的协议与主机：TestRestoreCover（第 10 条）；
//   - 指纹不去括号段：TestSongFingerprint、TestClassifyItemKey；不转小写：TestSongFingerprint（第 11 条）；
//   - song.title 非字符串当无显示项（不报改版）：TestClassifyShapeChanged（第 7 条）；
//   - ready 不看、unreachable 一律报改版：TestClassifyNotReady（第 8 条）；
//   - 换项键不含电台：TestClassifyItemKey。

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"Metabox-Nexus-PlayerCap/player/coolradio/cdp"
)

// iheartArt 是播放中读数里歌曲封面的直链（研究产物的 song.art）。
const iheartArt = "https://i.iheart.com/v3/url/aHR0cDovL2ltYWdlLmloZWFydC5jb20vaWhyLWluZ2VzdGlvbi1waXBlbGluZS1wcm9kdWN0aW9uLXVtZy8wMDg4MTA2MTExMDM2MV8yMDI2MDYxMjAxMTM0NTY1MC9hZWI0MmVmNTBhMDA1OTAxZDM5MDYyZjI1NTFkNmI0Ni5qcGc=?ops=fit(1000,1000)"

const logoArt = "https://cooltv.top/logo/kiis1027.png"

func fixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(b))
}

// readingWith 解开读数 base，交 f 修改后重新编码。
func readingWith(t *testing.T, base string, f func(m map[string]any)) string {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(base), &m); err != nil {
		t.Fatal(err)
	}
	f(m)
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func sub(m map[string]any, k string) map[string]any { return m[k].(map[string]any) }

func playing(t *testing.T) string   { return fixture(t, "reading-playing.json") }
func restarted(t *testing.T) string { return fixture(t, "reading-after-restart.json") }

// 第 1、2 条。
func TestClassifyFixtures(t *testing.T) {
	v := classify(playing(t), nil)
	want := displayItem{name: "stupid song", singer: "Olivia Rodrigo", title: "Olivia Rodrigo - stupid song", cover: iheartArt, playing: true}
	if v.kind != vItem || v.item.name != want.name || v.item.singer != want.singer || v.item.title != want.title || v.item.cover != want.cover || !v.item.playing {
		t.Errorf("播放中：%+v，期望歌曲项 %+v", v, want)
	}
	if v.ver != "0.5.3" || !v.radio || v.state != "playing" {
		t.Errorf("播放中：ver %q radio %v state %q", v.ver, v.radio, v.state)
	}
	v = classify(restarted(t), nil)
	want = displayItem{name: "精彩节目", singer: "KIIS 102.7", title: "KIIS 102.7 - 精彩节目", cover: logoArt}
	if v.kind != vItem || v.item.name != want.name || v.item.singer != want.singer || v.item.title != want.title || v.item.cover != want.cover || v.item.playing {
		t.Errorf("重启后：%+v，期望节目项·暂停 %+v", v, want)
	}
	if strings.Contains(v.item.key, "\x00song\x00") {
		t.Errorf("重启后的换项键 %q 是歌曲项", v.item.key)
	}
}

// 第 3 条：playing、loading 为在播；idle、error、paused 为暂停；歌曲项与节目项相同。
func TestClassifyPlayingStates(t *testing.T) {
	for _, base := range []string{playing(t), restarted(t)} {
		for state, want := range map[string]bool{"playing": true, "loading": true, "idle": false, "error": false, "paused": false} {
			r := readingWith(t, base, func(m map[string]any) { m["state"] = state })
			if v := classify(r, nil); v.kind != vItem || v.item.playing != want || v.state != state {
				t.Errorf("state %s：%+v，期望 playing=%v", state, v, want)
			}
		}
	}
}

// 第 4 条：歌手为空或不是字符串 → singer 空、title 即歌名；节目项的 md.artist 同。
func TestClassifyEmptySinger(t *testing.T) {
	for _, artist := range []any{"", "   ", nil, 7} {
		r := readingWith(t, playing(t), func(m map[string]any) { sub(m, "song")["artist"] = artist })
		if v := classify(r, nil); v.kind != vItem || v.item.singer != "" || v.item.title != "stupid song" {
			t.Errorf("歌手 %v：%+v", artist, v.item)
		}
		r = readingWith(t, restarted(t), func(m map[string]any) { sub(m, "md")["artist"] = artist })
		if v := classify(r, nil); v.kind != vItem || v.item.singer != "" || v.item.title != "精彩节目" {
			t.Errorf("节目项副标题 %v：%+v", artist, v.item)
		}
	}
}

// 第 5 条：节目项，字段均取自 md。
func TestClassifyProgrammeFromMetadata(t *testing.T) {
	asProgramme := func(m map[string]any) {
		md := sub(m, "md")
		md["title"], md["artist"], md["noSong"] = "  午间节目 ", " KIIS 102.7 ", true
	}
	cases := map[string]func(m map[string]any){
		"标为节目的歌": func(m map[string]any) { asProgramme(m); sub(m, "song")["programme"] = true },
		"点播台":    func(m map[string]any) { asProgramme(m); sub(m, "radio")["vod"] = true },
		"没有歌":    func(m map[string]any) { asProgramme(m); m["song"] = nil },
		"歌名为空":   func(m map[string]any) { asProgramme(m); sub(m, "song")["title"] = "" },
		"歌名为空白":  func(m map[string]any) { asProgramme(m); sub(m, "song")["title"] = "   " },
		// 换台后约 200 ms 内页面只提交台标与节目名，而 currentSong 已是完整的歌。
		"完整的歌而 md.noSong 为真": asProgramme,
	}
	for name, f := range cases {
		t.Run(name, func(t *testing.T) {
			v := classify(readingWith(t, playing(t), f), nil)
			if v.kind != vItem || v.item.name != "午间节目" || v.item.singer != "KIIS 102.7" || v.item.title != "KIIS 102.7 - 午间节目" {
				t.Errorf("%+v，期望节目项 KIIS 102.7 - 午间节目", v.item)
			}
			if strings.Contains(v.item.key, "\x00song\x00") {
				t.Errorf("换项键 %q 是歌曲项", v.item.key)
			}
		})
	}
}

// 第 6 条：反例，均为无显示项。
func TestClassifyNoItem(t *testing.T) {
	chat := map[string]any{"title": "COOL Radio", "artist": "欢迎加入聊天室", "art": "", "noSong": nil}
	cases := map[string]struct {
		f     func(m map[string]any)
		radio bool
	}{
		"未选台、聊天室占位":       {func(m map[string]any) { m["radio"], m["song"], m["md"] = nil, nil, chat }, false},
		"未选台而 song 非空":    {func(m map[string]any) { m["radio"], m["md"] = nil, chat }, false},
		"未选台而 md 为空":      {func(m map[string]any) { m["radio"], m["md"] = nil, nil }, false},
		"noSong 为假而没有歌":   {func(m map[string]any) { m["song"] = nil }, true},
		"noSong 为假而歌标为节目": {func(m map[string]any) { sub(m, "song")["programme"] = true }, true},
		"noSong 为假而是点播台":  {func(m map[string]any) { sub(m, "radio")["vod"] = true }, true},
		"noSong 为假而歌名为空":  {func(m map[string]any) { sub(m, "song")["title"] = " " }, true},
		"noSong 为真而名称为空":  {func(m map[string]any) { sub(m, "md")["noSong"], sub(m, "md")["title"] = true, "" }, true},
		"noSong 为真而名称为空白": {func(m map[string]any) { sub(m, "md")["noSong"], sub(m, "md")["title"] = true, "  " }, true},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			if v := classify(readingWith(t, playing(t), c.f), nil); v.kind != vNoItem || v.radio != c.radio {
				t.Errorf("%+v，期望无显示项、radio=%v", v, c.radio)
			}
		})
	}
}

// 第 7 条：反例，均为改版。
func TestClassifyShapeChanged(t *testing.T) {
	errOut := func(e string) string {
		return `{"v":1,"origin":"https://cooltv.top","ready":"complete","err":"` + e + `"}`
	}
	cases := map[string]string{
		"State 不可达":         errOut("unreachable"),
		"State 不是对象":        errOut("type"),
		"state 为 buffering": readingWith(t, playing(t), func(m map[string]any) { m["state"] = "buffering" }),
		"state 为空串":         readingWith(t, playing(t), func(m map[string]any) { m["state"] = "" }),
		"state 为 null":      readingWith(t, playing(t), func(m map[string]any) { m["state"] = nil }),
		"radio 为 bad":       readingWith(t, playing(t), func(m map[string]any) { m["radio"] = "bad" }),
		"radio.name 为 null": readingWith(t, playing(t), func(m map[string]any) { sub(m, "radio")["name"] = nil }),
		"song 为 bad":        readingWith(t, playing(t), func(m map[string]any) { m["song"] = "bad" }),
		"song 为 bad 而未选台":   readingWith(t, playing(t), func(m map[string]any) { m["song"], m["radio"] = "bad", nil }),
		"song.title 为 null": readingWith(t, playing(t), func(m map[string]any) { sub(m, "song")["title"] = nil }),
		"md 为 missing":      readingWith(t, playing(t), func(m map[string]any) { m["md"] = "missing" }),
		"md 为 missing 而未选台": readingWith(t, playing(t), func(m map[string]any) { m["md"], m["radio"] = "missing", nil }),
		"md 为 bad":          readingWith(t, playing(t), func(m map[string]any) { m["md"] = "bad" }),
		"md.title 为 null":   readingWith(t, playing(t), func(m map[string]any) { sub(m, "md")["title"] = nil }),
		"md.noSong 为 null":  readingWith(t, playing(t), func(m map[string]any) { sub(m, "md")["noSong"] = nil }),
		"v 为 2":             readingWith(t, playing(t), func(m map[string]any) { m["v"] = 2 }),
		"不是 JSON":           "undefined",
		"JSON 不是对象":         `["v",1]`,
	}
	for name, r := range cases {
		t.Run(name, func(t *testing.T) {
			if v := classify(r, nil); v.kind != vShape || v.reason == "" {
				t.Errorf("%+v，期望改版", v)
			}
		})
	}
	if v := classify("", cdp.ErrEvalFailed); v.kind != vShape {
		t.Errorf("求值抛异常：%+v，期望改版", v)
	}
	// 原因只是分类，不带页面里的文字。
	if v := classify(readingWith(t, playing(t), func(m map[string]any) { m["state"] = "Olivia Rodrigo" }), nil); strings.Contains(v.reason, "Olivia") {
		t.Errorf("改版原因带了页面内容：%q", v.reason)
	}
}

// 第 8 条：反例，均为页面未就绪。
func TestClassifyNotReady(t *testing.T) {
	errOut := func(origin, ready string) string {
		return `{"v":1,"origin":"` + origin + `","ready":"` + ready + `","err":"unreachable"}`
	}
	cases := map[string]string{
		"www 子域":                readingWith(t, playing(t), func(m map[string]any) { m["origin"] = "https://www.cooltv.top" }),
		"http":                  readingWith(t, playing(t), func(m map[string]any) { m["origin"] = "http://cooltv.top" }),
		"后缀扩展":                  readingWith(t, playing(t), func(m map[string]any) { m["origin"] = "https://cooltv.top.example.com" }),
		"错误页":                   readingWith(t, playing(t), func(m map[string]any) { m["origin"] = "chrome-error://chromewebdata" }),
		"origin 为 null":         readingWith(t, playing(t), func(m map[string]any) { m["origin"] = nil }),
		"错误页而 State 不可达":        errOut("chrome-error://chromewebdata", "complete"),
		"载入中 State 不可达":         errOut("https://cooltv.top", "loading"),
		"interactive State 不可达": errOut("https://cooltv.top", "interactive"),
		"radio 非空而 md 为空":       readingWith(t, playing(t), func(m map[string]any) { m["md"] = nil }),
	}
	for name, r := range cases {
		t.Run(name, func(t *testing.T) {
			if v := classify(r, nil); v.kind != vNotReady {
				t.Errorf("%+v，期望页面未就绪", v)
			}
		})
	}
}

// 第 9 条：歌曲项的封面同样取 md.art 的还原；读数里的 song.art（若有）不用。
func TestClassifySongCoverFromDisplay(t *testing.T) {
	cases := map[string]struct {
		art  any
		want string
	}{
		"台标（歌曲没有封面或取图失败后回退）": {logoArt, logoArt},
		"站内默认图标": {"/icon-192.png", ""},
		"空串":     {"", ""},
		"不是字符串":  {nil, ""},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			r := readingWith(t, playing(t), func(m map[string]any) {
				sub(m, "md")["art"] = c.art
				sub(m, "song")["art"] = iheartArt
			})
			if v := classify(r, nil); v.kind != vItem || v.item.cover != c.want {
				t.Errorf("cover %q，期望 %q", v.item.cover, c.want)
			}
		})
	}
}

// 第 10 条：封面的还原。
func TestRestoreCover(t *testing.T) {
	b64 := func(s string) string {
		return strings.TrimRight(strings.NewReplacer("+", "-", "/", "_").Replace(stdBase64(s)), "=")
	}
	md := sub(func() map[string]any {
		var m map[string]any
		_ = json.Unmarshal([]byte(playing(t)), &m)
		return m
	}(), "md")["art"].(string)
	// 「?」后的 b64 里含 - 与 _、去掉了补齐用的 =：这个地址编码后两者都出现。
	tricky := "https://a.example/x/??~~>>?q=1&w=ÿ"
	if enc := b64(tricky); !strings.ContainsAny(enc, "-_") || len(stdBase64(tricky))%4 != 0 || !strings.HasSuffix(stdBase64(tricky), "=") {
		t.Fatalf("夹具 %q 的编码 %q 不含 - 或 _，或无须补齐", tricky, enc)
	}
	ok := map[string]string{
		md:                              iheartArt,
		"http://a.example/x.jpg":        "http://a.example/x.jpg",
		"/img_proxy?b64=" + b64(tricky): tricky,
		"https://cooltv.top/img_proxy?b64=" + b64(tricky): tricky,
		"https://CoolTV.top/img_proxy?b64=" + b64(tricky): tricky,
		"/img_proxy?b64=" + b64(tricky) + "==":            tricky,
		"/img_proxy?url=https%3A%2F%2Fa.example%2Fx.jpg":  "https://a.example/x.jpg",
		logoArt: logoArt,
		"https://other.example/img_proxy?b64=" + b64(tricky): "https://other.example/img_proxy?b64=" + b64(tricky),
		"http://cooltv.top/img_proxy?b64=" + b64(tricky):     "http://cooltv.top/img_proxy?b64=" + b64(tricky),
	}
	for in, want := range ok {
		if got := restoreCover(in); got != want {
			t.Errorf("restoreCover(%q) = %q，期望 %q", in, got, want)
		}
	}
	bad := []string{
		"/icon-192.png",
		"data:image/png;base64,iVBORw0KGgo=",
		"javascript:alert(1)",
		"",
		"https://",
		"//a.example/x.jpg",
		"/img_proxy",
		"/img_proxy?b64=",
		"/img_proxy?b64=%%%",
		"/img_proxy?b64=" + b64("javascript:alert(1)"),
		"/img_proxy?b64=" + b64("/logo/x.png"),
		"/img_proxy?b64=" + b64("https://"),
		"/img_proxy?b64=" + strings.TrimRight(strings.NewReplacer("+", "-", "/", "_").Replace(stdBase64Bytes([]byte{0xff, 0xfe, 0x68, 0x74})), "="),
		"/img_proxy?url=javascript%3Aalert(1)",
		"/img_proxy/hosts?b64=" + b64("https://a.example/x.jpg"),
		"ftp://a.example/x.jpg",
	}
	for _, in := range bad {
		if got := restoreCover(in); got != "" {
			t.Errorf("restoreCover(%q) = %q，期望空", in, got)
		}
	}
}

// 第 11 条：歌名的指纹（与页面 stableSongDisplay 相同）。
func TestSongFingerprint(t *testing.T) {
	base := songFingerprint("stupid song")
	for _, same := range []string{"stupid song (Radio Edit)", "Stupid Song", "stupid  song【Live】", "stupid song（Clean）", "  stupid song [Explicit]  ", "stupid(x) song"} {
		if got := songFingerprint(same); got != base {
			t.Errorf("指纹 %q = %q，期望与 %q 相同（%q）", same, got, "stupid song", base)
		}
	}
	for _, diff := range []string{"stupid song 2", "stupid songs", "stupid (song", "stupid song)", "stupidsong"} {
		if got := songFingerprint(diff); got == base {
			t.Errorf("指纹 %q 与 %q 相同", diff, "stupid song")
		}
	}
}

// 换项键：电台、类别、内容任一不同即不同；指纹相同的歌名同键；歌手不同异键（第 11、22 条的判据部分）。
func TestClassifyItemKey(t *testing.T) {
	key := func(f func(m map[string]any)) string {
		return classify(readingWith(t, playing(t), f), nil).item.key
	}
	base := key(func(map[string]any) {})
	same := map[string]func(m map[string]any){
		"括号段":    func(m map[string]any) { sub(m, "song")["title"] = "stupid song (Radio Edit)" },
		"台名不同":   func(m map[string]any) { sub(m, "radio")["name"] = "KIIS FM" },
		"封面不同":   func(m map[string]any) { sub(m, "md")["art"] = logoArt },
		"暂停":     func(m map[string]any) { m["state"] = "idle" },
		"歌手首尾空白": func(m map[string]any) { sub(m, "song")["artist"] = " Olivia Rodrigo " },
	}
	for name, f := range same {
		if got := key(f); got != base {
			t.Errorf("%s：换项键 %q，期望与原来相同 %q", name, got, base)
		}
	}
	diff := map[string]func(m map[string]any){
		"换台":         func(m map[string]any) { sub(m, "radio")["id"] = "200" },
		"歌手不同":       func(m map[string]any) { sub(m, "song")["artist"] = "Olivia Rodrigo feat. X" },
		"歌手大小写不同":    func(m map[string]any) { sub(m, "song")["artist"] = "olivia rodrigo" },
		"歌名不同":       func(m map[string]any) { sub(m, "song")["title"] = "stupid song 2" },
		"变成节目项":      func(m map[string]any) { sub(m, "md")["noSong"] = true },
		"台 id 为空而台名": func(m map[string]any) { sub(m, "radio")["id"] = nil },
	}
	for name, f := range diff {
		if got := key(f); got == base {
			t.Errorf("%s：换项键没有变化", name)
		}
	}
	// 台 id 为空时取台名：台名相同同键，不同异键。
	noID := func(name string) string {
		return key(func(m map[string]any) { sub(m, "radio")["id"], sub(m, "radio")["name"] = nil, name })
	}
	if noID("A") != noID("A") || noID("A") == noID("B") {
		t.Error("台 id 为空时没有按台名区分电台")
	}
	// 台 id 与台名恰好同文时不相撞。
	if key(func(m map[string]any) { sub(m, "radio")["id"] = "KIIS" }) == noID("KIIS") {
		t.Error("台 id 与台名同文时换项键相撞")
	}
}

func stdBase64(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

func stdBase64Bytes(b []byte) string { return base64.StdEncoding.EncodeToString(b) }
