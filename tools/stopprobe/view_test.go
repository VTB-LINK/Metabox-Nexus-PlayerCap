//go:build windows

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"Metabox-Nexus-PlayerCap/player/applemusic/mem"
)

type viewCase struct {
	name string
	raw  string // 落盘的读数 JSON
	want key
}

func runViews(t *testing.T, f func(json.RawMessage) view, cases []viewCase) {
	t.Helper()
	for _, c := range cases {
		if got := f(json.RawMessage(c.raw)).key; got != c.want {
			t.Errorf("%s：\n got %+v\nwant %+v", c.name, got, c.want)
		}
	}
}

// 原始回复 → 读数：宽松取值，空回复、非 JSON、非对象各自区分。
func TestParseKugou(t *testing.T) {
	for _, c := range []struct {
		name, raw                    string
		status, play, hash, parseErr string
	}{
		{"有歌", `{"status":"1","play_status":"playing","hash":"AB","progress":"5","duration":"9"}`, "1", "playing", "AB", ""},
		{"清空", `{"status":"0"}`, "0", "", "", ""},
		{"status 为数字", `{"status":0}`, "0", "", "", ""},
		{"status 为 null 按空串", `{"status":null,"hash":"AB"}`, "", "", "AB", ""},
		{"空对象", `{}`, "", "", "", ""},
		{"空回复", ``, "", "", "", ""},
		{"非 JSON", `{bad`, "", "", "", "x"},
		{"JSON 数组", `[1]`, "", "", "", "x"},
		{"JSON null", `null`, "", "", "", ""},
	} {
		rd := parseKugou(c.raw)
		if rd.Raw != c.raw || rd.RawLen != len(c.raw) {
			t.Errorf("%s：原串未整串记录 %q", c.name, rd.Raw)
		}
		if rd.Status != c.status || rd.PlayStatus != c.play || rd.Hash != c.hash || (rd.ParseErr != "") != (c.parseErr != "") {
			t.Errorf("%s：got status=%q play=%q hash=%q parseErr=%q", c.name, rd.Status, rd.PlayStatus, rd.Hash, rd.ParseErr)
		}
	}
}

func kugouRaw(t *testing.T, raw string) string {
	b, err := json.Marshal(parseKugou(raw))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestKugouView(t *testing.T) {
	runViews(t, kugouView, []viewCase{
		{"有歌在播", kugouRaw(t, `{"status":"1","play_status":"playing","hash":"AB"}`), key{State: "playing", Song: "AB"}},
		{"同一 hash 的 stopped 不算没有歌", kugouRaw(t, `{"status":"1","play_status":"stopped","hash":"AB"}`), key{State: "stopped", Song: "AB"}},
		{"清空", kugouRaw(t, `{"status":"0"}`), key{State: `""`, NoSong: true}},
		{"status 0 而带 hash 仍算有歌", kugouRaw(t, `{"status":"0","hash":"AB"}`), key{State: `""`, Song: "AB"}},
		{"status 为数字 0", kugouRaw(t, `{"status":0}`), key{State: `""`, NoSong: true}},
		{"status 1 而 hash 为空：无法判定，不算没有歌", kugouRaw(t, `{"status":"1","play_status":"stopped"}`), key{State: "stopped"}},
		{"空对象不算没有歌", kugouRaw(t, `{}`), key{State: `""`}},
		{"空回复", kugouRaw(t, ``), key{State: "<空>"}},
		{"非 JSON", kugouRaw(t, `{bad`), key{State: "<解析失败>"}},
		{"读数体本身坏了", `"x"`, key{State: "<无法解析>"}},
	})
}

func TestKuwoView(t *testing.T) {
	kw := func(before, song, after string) string {
		rd := kuwoReading{Before: before, Song: song, After: after}
		if before != "" {
			q := strings.NewReplacer("Status=", "", "&SongId=", "\x00").Replace(before)
			parts := strings.SplitN(q, "\x00", 2)
			rd.Status = parts[0]
			if len(parts) == 2 {
				rd.RID = parts[1]
			}
		}
		b, _ := json.Marshal(rd)
		return string(b)
	}
	runViews(t, kuwoView, []viewCase{
		{"在播", kw("Status=1&SongId=MUSIC_9", "song=x", "Status=1&SongId=MUSIC_9"), key{State: "1", Song: "MUSIC_9"}},
		{"暂停", kw("Status=2&SongId=MUSIC_9", "song=x", "Status=2&SongId=MUSIC_9"), key{State: "2", Song: "MUSIC_9"}},
		{"Status 3 即没有歌（RID 仍在）", kw("Status=3&SongId=MUSIC_9", "", "Status=3&SongId=MUSIC_9"), key{State: "3", Song: "MUSIC_9", NoSong: true}},
		{"RID 为空即没有歌", kw("Status=1&SongId=", "", "Status=1&SongId="), key{State: "1", NoSong: true}},
		{"换歌时 GetPlayStatus 回空串：不算没有歌", kw("", "song=new", ""), key{State: "<空串>"}},
		{"before 为空、after 有值", kw("", "song=new", "Status=1&SongId=MUSIC_2"), key{State: "<空串>"}},
		{"取歌期间状态变了", kw("Status=1&SongId=MUSIC_1", "song=x", "Status=1&SongId=MUSIC_2"), key{State: "1→Status=1&SongId=MUSIC_2", Song: "MUSIC_1"}},
		{"after 回空串", kw("Status=1&SongId=MUSIC_1", "song=x", ""), key{State: "1→<空串>", Song: "MUSIC_1"}},
		{"before 没有 Status 字段", `{"before":"foo=1","song":"","after":"foo=1"}`, key{State: "<无Status>"}},
		{"桥回复异常", `{"bridge_err":"回复不是字符串: 1"}`, key{State: "<桥回复异常>"}},
	})
	mark := kuwoView(json.RawMessage(`{"before":"Status=1&SongId=MUSIC_1","status":"1","rid":"MUSIC_1","seg_open":true,"out":{"valid":true,"device":2,"base":1500,"fed":0}}`)).Mark
	if mark != "输出段开启 device=2 base=1500ms fed=0" {
		t.Errorf("输出段开启标记：%q", mark)
	}
	if m := kuwoView(json.RawMessage(`{"before":"Status=1&SongId=MUSIC_1","status":"1","rid":"MUSIC_1"}`)).Mark; m != "" {
		t.Errorf("未开启输出段不应有标记：%q", m)
	}
}

func TestKuwoTarget(t *testing.T) {
	page := func(dir, file, ws string) cdpPage {
		return cdpPage{Type: "page", URL: "file:///C:/Program%20Files%20(x86)/kuwo/kuwomusic/" + dir + "/bin/html/webdata/netsong/" + file, WS: ws}
	}
	const ws = "ws://127.0.0.1:9224/devtools/page/12"
	cases := []struct {
		name      string
		pages     []cdpPage
		wantBuild string // 空串表示应出错
	}{
		{"W1 index", []cdpPage{page("9.6.0.0_W1", "index.html", ws)}, "w1"},
		{"优先 index.html", []cdpPage{page("9.6.0.0_UG1", "other.html", "ws://127.0.0.1:9224/devtools/page/1"), page("9.6.0.0_W1", "index.html", ws)}, "w1"},
		{"其他构建目录", []cdpPage{page("9.5.0.0_W1", "index.html", ws)}, ""},
		{"不是 html", []cdpPage{page("9.6.0.0_W1", "index.js", ws)}, ""},
		{"调试地址不是回环", []cdpPage{page("9.6.0.0_W1", "index.html", "ws://example.com:9224/devtools/page/12")}, ""},
		{"调试端口不对", []cdpPage{page("9.6.0.0_W1", "index.html", "ws://127.0.0.1:9223/devtools/page/12")}, ""},
		{"不是 page", []cdpPage{{Type: "iframe", URL: page("9.6.0.0_W1", "index.html", ws).URL, WS: ws}}, ""},
		{"http 页面", []cdpPage{{Type: "page", URL: "http://127.0.0.1/bin/html/webdata/netsong/index.html", WS: ws}}, ""},
		{"没有页面", nil, ""},
	}
	for _, c := range cases {
		got, build, err := kuwoTarget(c.pages)
		if c.wantBuild == "" {
			if err == nil {
				t.Errorf("%s：应出错，得 %q", c.name, got)
			}
			continue
		}
		if err != nil || build != c.wantBuild || got != ws {
			t.Errorf("%s：got ws=%q build=%q err=%v", c.name, got, build, err)
		}
	}
}

// 时长为 0 的来由附在 state 后：进度条 input 不在、input 在而 max 为 "0" 或空串各成一段；不带 dom 的读数（早于该字段的
// 录制）照旧。
//
// 变异自证（2026-12-02）：spotifyView 不看 dom 时、不分「无进度条」与 max 原文（两者都附同一标签）时，时长为 0 的
// 8 例与「进度条不存在与 max 为 0 应分段」一处变红；附 max 不看时长是否为 0 时两个「不附」例变红；各连同
// TestSegmentsSpotifyDuration0 变红，还原后转绿。
func TestSpotifyView(t *testing.T) {
	sp := func(title, state string, dur float64, dom string) string {
		s := fmt.Sprintf(`{"ok":true,"title":%q,"artists":["A"],"durationMs":%v,"state":%q`, title, dur, state)
		if dom != "" {
			s += `,"dom":` + dom
		}
		return s + "}"
	}
	const (
		full    = `{"widget":true,"input":true,"max":"215000","button":true}`
		noInput = `{"widget":true,"input":false,"max":null,"button":true}`
		max0    = `{"widget":true,"input":true,"max":"0","button":true}`
	)
	runViews(t, spotifyView, []viewCase{
		{"在播", `{"ok":true,"title":"T","artists":["A","B"],"durationMs":1000,"positionMs":5,"state":"playing"}`, key{State: "playing", Song: "T — A, B"}},
		{"歌名为空即没有歌，不论时长", `{"ok":true,"title":"","artists":["A"],"durationMs":1000,"state":"paused"}`, key{State: "paused", NoSong: true}},
		{"按钮未挂载", `{"ok":true,"title":"","durationMs":0,"state":"missing"}`, key{State: "missing", NoSong: true}},
		{"图标不认识", `{"ok":true,"title":"T","state":"unknown"}`, key{State: "unknown", Song: "T — "}},
		{"快照失败", `{"ok":false,"err":"snapshot unsuccessful: x"}`, key{State: "<快照失败>"}},
		{"坏读数", `[]`, key{State: "<无法解析>"}},
		{"各项都在、时长非零：不附", sp("T", "playing", 215000, full), key{State: "playing", Song: "T — A"}},
		{"歌名为空而时长非零：不附", sp("", "playing", 215000, full), key{State: "playing", NoSong: true}},
		{"底栏不在而时长非零：不附", sp("", "playing", 215000, `{"widget":false,"input":true,"max":"215000","button":true}`), key{State: "playing", NoSong: true}},
		{"底栏在而进度条不在", sp("", "paused", 0, noInput), key{State: "paused 无进度条", NoSong: true}},
		{"进度条在而 max 为 \"0\"", sp("", "paused", 0, max0), key{State: `paused max="0"`, NoSong: true}},
		{"max 为空串", sp("", "paused", 0, `{"widget":true,"input":true,"max":"","button":true}`), key{State: `paused max=""`, NoSong: true}},
		{"max 认不出（页面 Number 得 NaN、序列化为 null）", `{"ok":true,"title":"","durationMs":null,"state":"paused","dom":{"widget":true,"input":true,"max":"abc","button":true}}`, key{State: `paused max="abc"`, NoSong: true}},
		{"播放按钮不在", sp("", "missing", 0, `{"widget":true,"input":true,"max":"0","button":false}`), key{State: `missing max="0"`, NoSong: true}},
		{"底栏不在而进度条在", sp("", "paused", 0, `{"widget":false,"input":true,"max":"0","button":true}`), key{State: `paused 无底栏 max="0"`, NoSong: true}},
		{"三项都不在", sp("", "missing", 0, `{"widget":false,"input":false,"max":null,"button":false}`), key{State: "missing 无底栏 无进度条", NoSong: true}},
		{"歌名在而进度条不在", sp("T", "playing", 0, noInput), key{State: "playing 无进度条", Song: "T — A"}},
		{"不带 dom 的旧读数照旧", sp("", "paused", 0, ""), key{State: "paused", NoSong: true}},
		{"快照失败而带 dom", `{"ok":false,"err":"x","dom":` + noInput + `}`, key{State: "<快照失败>"}},
	})
	a, b := spotifyView(json.RawMessage(sp("", "paused", 0, noInput))), spotifyView(json.RawMessage(sp("", "paused", 0, max0)))
	if a.key == b.key || a.Detail != b.Detail {
		t.Errorf("进度条不存在与 max 为 0 应分段、时长说明相同：%+v / %+v", a, b)
	}
}

// 一拍求值的回复 → 读数 → JSONL 一行：dom 四项照记，max 原文不解析；快照自身失败连同 dom 照记；求值出错、空回复、
// 不是 JSON 的记在 err、没有 dom。
//
// 变异自证（2026-12-02）：parseSpotify 解析失败时不记 err（返回零值）时「空回复」「不是 JSON」两例变红；不截断 max
// 时「max 超长」一例变红；还原后转绿。
func TestParseSpotify(t *testing.T) {
	snap := `"ok":true,"err":"","title":"","artists":[],"cover":"","durationMs":0,"positionMs":0,"state":"paused"`
	long := strings.Repeat("9", maxRawBytes+1)
	for _, c := range []struct {
		name, out string
		err       error
		want      string // JSONL 一行里应有的片段
		wantErr   string // 空串为应无 err
	}{
		{"各项都在", `{"ok":true,"err":"","title":"T","artists":["A"],"cover":"c","durationMs":215000,"positionMs":5,"state":"playing","dom":{"widget":true,"input":true,"max":"215000","button":true}}`, nil,
			`"title":"T","artists":["A"],"cover":"c","durationMs":215000,"positionMs":5,"state":"playing","dom":{"widget":true,"input":true,"max":"215000","button":true}`, ""},
		{"底栏在而进度条不在", `{` + snap + `,"dom":{"widget":true,"input":false,"max":null,"button":true}}`, nil, `"dom":{"widget":true,"input":false,"max":null,"button":true}`, ""},
		{"max 为 \"0\"", `{` + snap + `,"dom":{"widget":true,"input":true,"max":"0","button":true}}`, nil, `"dom":{"widget":true,"input":true,"max":"0","button":true}`, ""},
		{"max 为空串", `{` + snap + `,"dom":{"widget":true,"input":true,"max":"","button":true}}`, nil, `"dom":{"widget":true,"input":true,"max":"","button":true}`, ""},
		{"max 带空白原样", `{` + snap + `,"dom":{"widget":true,"input":true,"max":" 0 ","button":true}}`, nil, `"max":" 0 "`, ""},
		{"播放按钮不在", `{` + snap + `,"dom":{"widget":true,"input":true,"max":"0","button":false}}`, nil, `"button":false}`, ""},
		{"max 超长截断", `{` + snap + `,"dom":{"widget":true,"input":true,"max":"` + long + `","button":true}}`, nil, `"max":"` + long[:maxRawBytes] + `"`, ""},
		{"快照失败照记 dom", `{"ok":false,"err":"boom","dom":{"widget":false,"input":false,"max":null,"button":false}}`, nil, `"ok":false,"err":"boom"`, "boom"},
		{"求值出错", "", errors.New("evaluation exception: x"), `"ok":false`, "evaluation exception: x"},
		{"空回复", "", nil, `"ok":false`, "回复解析失败"},
		{"不是 JSON", "x", nil, `"ok":false`, "回复解析失败"},
	} {
		rd := parseSpotify(c.out, c.err)
		ln := string(encodeLine(record{Src: "spotify", T: testT, R: marshalBounded(rd)}))
		if !strings.Contains(ln, c.want) {
			t.Errorf("%s：一行里缺 %.120s\n%.400s", c.name, c.want, ln)
		}
		if (c.wantErr == "") != (rd.Err == "") || !strings.Contains(rd.Err, c.wantErr) {
			t.Errorf("%s：err=%q，期望含 %q", c.name, rd.Err, c.wantErr)
		}
		if hasDOM := strings.Contains(ln, `"dom":`); hasDOM != strings.Contains(c.out, `"dom":`) {
			t.Errorf("%s：dom 有无不符\n%s", c.name, ln)
		}
	}
}

func TestCloudmusicView(t *testing.T) {
	runViews(t, cloudmusicView, []viewCase{
		{"在播", `{"playing_state":2,"cur_playing":{"id":"42","name":"N","artists":["A"]},"dom_song_name":"N"}`, key{State: "2", Song: "42"}},
		{"curPlaying 为 null 即没有歌", `{"playing_state":1,"dom_song_name":"N"}`, key{State: "1", NoSong: true}},
		{"DOM 歌名为空取 Redux 的", `{"playing_state":2,"cur_playing":{"id":"42","name":"N"}}`, key{State: "2", Song: "42"}},
		{"两处歌名都空即没有歌", `{"playing_state":2,"cur_playing":{"id":"42","name":""}}`, key{State: "2", Song: "42", NoSong: true}},
		{"Redux 歌名空而 DOM 有", `{"playing_state":2,"cur_playing":{"id":"","name":""},"dom_song_name":"N"}`, key{State: "2"}},
		{"取数失败", `{"err":"extraction returned null or invalid. Got: null: store not found (depth 80)"}`, key{State: "<取数失败>"}},
	})
}

// 歌曲标识：有效 songID 优先，其次 songMid，都没有时用「歌名 — 歌手」；读取核对未读满且按判据没有歌的为 <读失败>。
//
// 变异自证（2026-12-01）：qqmusicView 不看 read_ok 时「读失败不算没有歌」两例与末尾的标记检查变红；分段键改回只用
// 歌名时 9 例变红；还原后转绿。
func TestQQMusicView(t *testing.T) {
	runViews(t, qqmusicView, []viewCase{
		{"在播", `{"name":"晴天","singer":"周杰伦","song_id":7,"play_state":3,"play_state_ok":true}`, key{State: "3", Song: "id:7"}},
		{"有 songMid 即用它，不看 songID（v20.05 伪值）", `{"name":"晴天","song_id":7,"song_mid":"000S48Kb1DJdkJ","play_state":3,"play_state_ok":true}`, key{State: "3", Song: "mid:000S48Kb1DJdkJ"}},
		{"songID 为 0 用 songMid", `{"name":"晴天","song_id":0,"song_mid":"000S48Kb1DJdkJ","play_state":3,"play_state_ok":true}`, key{State: "3", Song: "mid:000S48Kb1DJdkJ"}},
		{"songID 超出有效范围不作标识", `{"name":"晴天","singer":"周杰伦","song_id":1056964609,"play_state":3,"play_state_ok":true}`, key{State: "3", Song: "晴天 — 周杰伦"}},
		{"songID 恰为上界不作标识", `{"name":"晴天","singer":"周杰伦","song_id":1056964608,"play_state":3,"play_state_ok":true}`, key{State: "3", Song: "晴天 — 周杰伦"}},
		{"songID 为上界减一照用", `{"name":"晴天","singer":"周杰伦","song_id":1056964607,"play_state":3,"play_state_ok":true}`, key{State: "3", Song: "id:1056964607"}},
		{"都没有用歌名加歌手", `{"name":"晴天","singer":"周杰伦","play_state":3,"play_state_ok":true}`, key{State: "3", Song: "晴天 — 周杰伦"}},
		{"状态字段未读", `{"name":"晴天","play_state":0,"play_state_ok":false}`, key{State: "?", Song: "晴天 — "}},
		{"状态值 0 读成功", `{"name":"晴天","play_state":0,"play_state_ok":true}`, key{State: "0", Song: "晴天 — "}},
		{"空歌名即没有歌", `{"name":"","play_state":4,"play_state_ok":true}`, key{State: "4", NoSong: true}},
		{"占位串即没有歌", `{"name":"QQ音乐 听我想听","play_state":2,"play_state_ok":true}`, key{State: "2", Song: "QQ音乐 听我想听 — ", NoSong: true}},
		{"歌名里含 QQ音乐 但不以它开头", `{"name":"我的QQ音乐","play_state":3,"play_state_ok":true}`, key{State: "3", Song: "我的QQ音乐 — "}},
		{"读失败不算没有歌：空歌名", `{"name":"","play_state":4,"play_state_ok":true,"read_ok":false,"read_err":"歌名 0x1 读 512 字节未读满"}`, key{State: "<读失败>"}},
		{"读失败不算没有歌：占位串", `{"name":"QQ音乐","play_state":4,"play_state_ok":true,"read_ok":false,"read_err":"x"}`, key{State: "<读失败>"}},
		{"读到歌名的照常分段", `{"name":"晴天","song_id":7,"play_state":3,"play_state_ok":true,"read_ok":false,"read_err":"歌手 0x2 读 512 字节未读满"}`, key{State: "3", Song: "id:7"}},
		{"核对读满的空歌名仍是没有歌", `{"name":"","play_state":4,"play_state_ok":true,"read_ok":true}`, key{State: "4", NoSong: true}},
		{"坏读数", `1`, key{State: "<无法解析>"}},
	})
	v := qqmusicView(json.RawMessage(`{"name":"晴天","song_id":7,"read_ok":false,"read_err":"歌手 0x2 读 512 字节未读满"}`))
	if v.Mark != "读取未读满：歌手 0x2 读 512 字节未读满" || !strings.Contains(v.Detail, "name=晴天") {
		t.Errorf("读到歌名而核对未读满：mark=%q detail=%q", v.Mark, v.Detail)
	}
}

func TestApplemusicView(t *testing.T) {
	runViews(t, applemusicView, []viewCase{
		{"未定位、没有存储", `{"dur":0,"pos":0}`, key{State: "<未定位>", NoSong: true}},
		{"未定位、有存储", `{"dur":0,"pos":0,"store":{"title":"T","artist":"A","album":""}}`, key{State: "<未定位>", Song: "T — A"}},
		{"加载中", `{"twin":"0x10","twin_ok":true,"dur":0,"pos":0,"store":{"title":"正在连接…","artist":"","album":""}}`, key{State: "加载中", Song: "正在连接… — "}},
		{"有时长", `{"twin":"0x10","twin_ok":true,"dur":200,"pos":3,"store":{"title":"T","artist":"A","album":"B"}}`, key{State: "有时长", Song: "T — A"}},
		{"位置读失败", `{"twin":"0x10","dur":0,"pos":0}`, key{State: "<读失败>", NoSong: true}},
	})
	v := applemusicView(json.RawMessage(`{"twin":"0x10","twin_ok":true,"dur":0,"found":true,"store_changed":true,"scan":{"ms":120,"stores":[{"title":"T","artist":"A","album":"","copies":2,"full":1,"fresh":1}],"pick":{"title":"T","artist":"A","album":"","addr":"0x200","full":true,"moved":true}}}`))
	for _, s := range []string{"认定位置结构 0x10", "代表存储变了", "全扫 120ms：T — A ×2(完整1 封面0 新1)；选出 T — A 0x200（复读已变，未采用）"} {
		if !strings.Contains(v.Mark, s) {
			t.Errorf("标记缺 %q：%q", s, v.Mark)
		}
	}
	if m := applemusicView(json.RawMessage(`{"twin":"0x10","twin_ok":true,"dur":200}`)).Mark; m != "" {
		t.Errorf("无事发生不应有标记：%q", m)
	}
}

// 换歌时新歌的完整副本是新的、上一首带封面的完整副本还在：取新的（pickNowPlaying 第 1 项）；都不新时带封面的优先；
// 前面各项都相同时取当前曲目（第 6 项），不是当前曲目才落到字典序。
//
// 变异自证（2026-12-01）：去掉本工具 pickNowPlaying 里「是否与当前曲目相同」一项（即此前简化掉的一项），「当前曲目
// 优先」一段与 TestPickNowPlayingInSync 变红，还原后转绿。
func TestPickNowPlaying(t *testing.T) {
	old := mem.NowPlaying{Title: "Old", Artist: "A", Full: true, Cover: []byte{1}, Addr: 0x100}
	neu := mem.NowPlaying{Title: "New", Artist: "B", Full: true, Addr: 0x200}
	prev := map[uintptr]string{old.Addr: chainID(old)}
	if np, ok := pickNowPlaying([]mem.NowPlaying{old, neu}, prev, songState{}); !ok || np.Title != "New" {
		t.Fatalf("应取新歌，得 %q", np.Title)
	}
	prev[neu.Addr] = chainID(neu)
	if np, _ := pickNowPlaying([]mem.NowPlaying{old, neu}, prev, songState{}); np.Title != "Old" {
		t.Fatalf("都不新时带封面的完整副本优先，得 %q", np.Title)
	}
	// 就地改写：地址相同而内容变了，算新的
	rewritten := neu
	rewritten.Addr = old.Addr
	if np, _ := pickNowPlaying([]mem.NowPlaying{rewritten}, map[uintptr]string{old.Addr: chainID(old)}, songState{}); np.Title != "New" {
		t.Fatalf("就地改写应取改写后的，得 %q", np.Title)
	}
	if _, ok := pickNowPlaying(nil, nil, songState{}); ok {
		t.Fatal("没有存储时不应选出")
	}
	// 当前曲目优先：两份各项都相同（都不完整、都是上一首期间就在的、各一票）
	x := mem.NowPlaying{Title: "X", Artist: "A", Addr: 0x300}
	y := mem.NowPlaying{Title: "Y", Artist: "A", Addr: 0x400}
	both := map[uintptr]string{x.Addr: chainID(x), y.Addr: chainID(y)}
	if np, _ := pickNowPlaying([]mem.NowPlaying{x, y}, both, songState{}); np.Title != "X" {
		t.Fatalf("没有当前曲目时按字典序，得 %q", np.Title)
	}
	if np, _ := pickNowPlaying([]mem.NowPlaying{x, y}, both, songState{title: "Y", artist: "A", resolved: true}); np.Title != "Y" {
		t.Fatalf("当前曲目优先：应取 Y，得 %q", np.Title)
	}
	if np, _ := pickNowPlaying([]mem.NowPlaying{x, y}, both, songState{title: "Y", artist: "A"}); np.Title != "X" {
		t.Fatalf("当前曲目未定时不算，得 %q", np.Title)
	}
}

// 逐份列出：完整、封面、与上一首期间存储链的关系（同址同内容 / 就地改写 / 新地址）；同一条存储的副本超过上限只列前
// amMaxCopies 份，副本数照实计。
//
// 变异自证（2026-12-01）：amStores 不逐份列出时本用例与 TestAmSongChangeRescan 变红；amCopyOf 不区分就地改写时
// 本用例变红；还原后转绿。
func TestAmStores(t *testing.T) {
	old := mem.NowPlaying{Title: "T", Artist: "A", Full: true, Cover: []byte{1}, Addr: 0x100}
	rewritten := mem.NowPlaying{Title: "T", Artist: "A", Addr: 0x200}
	neu := mem.NowPlaying{Title: "T", Artist: "A", Addr: 0x300}
	prev := map[uintptr]string{old.Addr: chainID(old), rewritten.Addr: "别的内容"}
	st, more := amStores([]mem.NowPlaying{old, rewritten, neu}, prev)
	if more != 0 || len(st) != 1 {
		t.Fatalf("应归并为一条：%+v more=%d", st, more)
	}
	want := []amCopy{{Addr: "0x100", Full: true, Cover: true, Prev: amPrevSame}, {Addr: "0x200", Prev: amPrevRewritten}, {Addr: "0x300"}}
	if s := st[0]; s.Copies != 3 || s.Full != 1 || s.Cover != 1 || s.Fresh != 2 || !slices.Equal(s.List, want) {
		t.Fatalf("逐份记录不符：%+v", s)
	}
	var many []mem.NowPlaying
	for i := range amMaxCopies + 3 {
		many = append(many, mem.NowPlaying{Title: "T", Addr: uintptr(0x1000 + i)})
	}
	if st, _ := amStores(many, nil); st[0].Copies != amMaxCopies+3 || len(st[0].List) != amMaxCopies {
		t.Fatalf("副本列表应封顶：copies=%d list=%d", st[0].Copies, len(st[0].List))
	}
}

// 候选判活：连着前进 2 格且相隔约 1 s 才认；跳格、回退、时长变了从头计。
func TestAmCandObserve(t *testing.T) {
	base := mustTime(t, "10:00:00.000")
	c := &amCand{dur: 200, lastPos: 10, lastRead: base}
	at := func(s string) time.Time { return mustTime(t, s) }
	if c.observe(mem.Twin{Dur: 200, Pos: 11}, at("10:00:01.000")) {
		t.Fatal("前进 1 格不应判活")
	}
	if !c.observe(mem.Twin{Dur: 200, Pos: 12}, at("10:00:02.000")) {
		t.Fatal("相隔 1 s 连着前进 2 格应判活")
	}
	c = &amCand{dur: 200, lastPos: 10, lastRead: base}
	c.observe(mem.Twin{Dur: 200, Pos: 11}, at("10:00:01.000"))
	if c.observe(mem.Twin{Dur: 200, Pos: 12}, at("10:00:01.200")) {
		t.Fatal("两格相隔 0.2 s 不应判活")
	}
	c = &amCand{dur: 200, lastPos: 10, lastRead: base}
	c.observe(mem.Twin{Dur: 200, Pos: 11}, at("10:00:01.000"))
	if c.observe(mem.Twin{Dur: 200, Pos: 30}, at("10:00:02.000")) {
		t.Fatal("一下跳多格不应判活")
	}
	c = &amCand{dur: 200, lastPos: 10, lastRead: base}
	c.observe(mem.Twin{Dur: 200, Pos: 11}, at("10:00:01.000"))
	if c.observe(mem.Twin{Dur: 100, Pos: 12}, at("10:00:02.000")) {
		t.Fatal("时长变了应从头计")
	}
}

func mustTime(t *testing.T, s string) time.Time {
	t.Helper()
	v, err := time.Parse("15:04:05.000", s)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// ── 与生产代码的同步核对 ──

// prodString 取生产源码里名为 name 的包级 const 字符串，或 var name = regexp.MustCompile(字面量) 的字面量。
func prodString(t *testing.T, rel, name string) string {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), filepath.Join("..", "..", rel), nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range f.Decls {
		g, ok := d.(*ast.GenDecl)
		if !ok {
			continue
		}
		for _, sp := range g.Specs {
			vs, ok := sp.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for i, n := range vs.Names {
				if n.Name != name || i >= len(vs.Values) {
					continue
				}
				e := vs.Values[i]
				if call, ok := e.(*ast.CallExpr); ok && len(call.Args) == 1 {
					e = call.Args[0]
				}
				lit, ok := e.(*ast.BasicLit)
				if !ok {
					t.Fatalf("%s 的 %s 不是字符串字面量 —— 核对失效", rel, name)
				}
				s, err := strconv.Unquote(lit.Value)
				if err != nil {
					t.Fatal(err)
				}
				return s
			}
		}
	}
	t.Fatalf("%s 里没找到 %s —— 核对失效", rel, name)
	return ""
}

func TestKuwoExpressionsInSync(t *testing.T) {
	const rel = "player/kuwo/cdp/client.go"
	for name, mine := range map[string]string{
		"versionExpression":    kuwoVersionExpr,
		"snapshotExpression":   kuwoSnapshotExpr,
		"bridgeVersionPattern": kuwoBridgeVersion.String(),
		"buildDirPattern":      kuwoBuildDir.String(),
	} {
		if prod := prodString(t, rel, name); prod != mine {
			t.Errorf("%s 与 %s 不同步：\n生产 %s\n本工具 %s", name, rel, prod, mine)
		}
	}
	if kuwoNetsongDir != prodString(t, rel, "netsongDir") {
		t.Errorf("netsongDir 与 %s 不同步", rel)
	}
}

func TestKugouJSInSync(t *testing.T) {
	prod := prodString(t, "player/kugou/cdp/client.go", "jsGetPlayInfo")
	const from = `var jname = "kgtmp_gpi_" + Date.now();`
	const to = `var jname = "stopprobe_gpi_" + Date.now() + "_" + Math.floor(Math.random() * 1e9);`
	if !strings.Contains(prod, from) {
		t.Fatalf("生产 jsGetPlayInfo 的回调名一行变了，核对须跟着改：\n%s", prod)
	}
	if strings.Replace(prod, from, to, 1) != kugouJS {
		t.Errorf("kugouJS 与生产 jsGetPlayInfo 除回调名外不一致：\n生产 %s\n本工具 %s", prod, kugouJS)
	}
}

// funcSource 取 path 里名为 name 的顶层函数或方法的源码原文（自 func 起到右花括号，不含文档注释）。
func funcSource(t *testing.T, path, name string) string {
	t.Helper()
	src, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, path, src, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range f.Decls {
		if fn, ok := d.(*ast.FuncDecl); ok && fn.Name.Name == name {
			return string(src[fset.Position(fn.Pos()).Offset:fset.Position(fn.End()).Offset])
		}
	}
	t.Fatalf("%s 里没找到 %s —— 核对失效", path, name)
	return ""
}

// 变异自证（2026-12-01）：删去本工具 pickNowPlaying 里「是否与当前曲目相同」一段比较，本用例报 pickNowPlaying
// 不一致，还原后转绿。
func TestPickNowPlayingInSync(t *testing.T) {
	prod := filepath.Join("..", "..", "player", "applemusic", "applemusic.go")
	for _, name := range []string{"pickNowPlaying", "betterRep", "chainID"} {
		if p, mine := funcSource(t, prod, name), funcSource(t, "applemusic.go", name); p != mine {
			t.Errorf("%s 与生产不是逐字相同：\n生产 %s\n本工具 %s", name, p, mine)
		}
	}
}

// 照抄的 snapshotJS 与两个图标常量与生产逐字相同；每拍的表达式内嵌 snapshotJS 原样，存在性所用的三个选择器各在
// snapshotJS 里出现一次、在存在性部分出现一次。
//
// 变异自证（2026-12-02）：本工具 snapshotJS 改动一字时第一处变红；iconPausedPrefix 改动一字时第二处变红；存在性部分的
// 进度条选择器改为 '[data-testid="progress-bar"] input' 时末一处变红；还原后转绿。
func TestSpotifySnapshotJSInSync(t *testing.T) {
	const rel = "player/spotify/cdp/client.go"
	if p, mine := funcSource(t, filepath.Join("..", "..", rel), "snapshotJS"), funcSource(t, "spotify.go", "snapshotJS"); p != mine {
		t.Errorf("snapshotJS 与生产不是逐字相同：\n生产 %s\n本工具 %s", p, mine)
	}
	for name, mine := range map[string]string{"iconPlayingPrefix": iconPlayingPrefix, "iconPausedPrefix": iconPausedPrefix} {
		if prod := prodString(t, rel, name); prod != mine {
			t.Errorf("%s 与 %s 不同步：\n生产 %s\n本工具 %s", name, rel, prod, mine)
		}
	}
	expr := spotifyExpr()
	if !strings.Contains(expr, "JSON.parse("+snapshotJS()+")") {
		t.Errorf("表达式未内嵌 snapshotJS 原样：%s", expr)
	}
	for _, sel := range []string{`'[data-testid="now-playing-widget-v2"]'`, `'[data-testid="playback-progressbar"] input'`, `'[data-testid="control-button-playpause"]'`} {
		if n := strings.Count(expr, sel); n != 2 {
			t.Errorf("选择器 %s 在表达式里出现 %d 次，期望 2（snapshotJS 与存在性各一次）", sel, n)
		}
	}
}

// qqCheck.check 照抄的是 ReadAllMetadata 与 ssoFromBuf 里这几处读取；生产改了它们，本用例提醒跟着改。
//
// 变异自证（2026-12-03）：生产结构 1 的歌手改读 128 个码元、readFull 的读满判据改为 r != 0 || got > 0 时各报一处，还原后转绿。
func TestQQCheckInSync(t *testing.T) {
	prod := filepath.Join("..", "..", "player", "qqmusic", "mem.go")
	for name, wants := range map[string][]string{
		"ReadAllMetadata": {
			"buf := m.ReadBytes(addr, 24)",
			"namePtr := m.ReadUint32(struct1 + m.offsets.NameOff)",
			"name1, _ = m.ReadWideString(uintptr(namePtr), 256)",
			"singerPtr := m.ReadUint32(struct1 + m.offsets.SingerOff)",
			"singer1, _ = m.ReadWideString(uintptr(singerPtr), 256)",
			"name1 = extractSSO(struct1 + m.offsets.NameOff)",
			"singer1 = extractSSO(struct1 + m.offsets.SingerOff)",
			"songId = m.ReadUint32(struct1 + m.offsets.SongIDOff)",
			"struct2 := uintptr(m.ReadUint32(m.qqmusicDllBase + m.offsets.Struct2Ptr))",
			"namePtr := m.ReadUint32(struct2 + 0x64)",
			"name2, _ = m.ReadWideString(uintptr(namePtr), 256)",
			"singerPtr := m.ReadUint32(struct2 + 0x68)",
			"singer2, _ = m.ReadWideString(uintptr(singerPtr), 256)",
		},
		"ssoFromBuf": {
			"if capacity > 15 {",
			"if length > 0 && length < 1000 {",
			"if ptr := binary.LittleEndian.Uint32(buf[0x00:0x04]); ptr > 0x10000 {",
			"readHeap(ptr, length)",
		},
		"ReadWideString": {"return ReadWide(m.readFull, addr, maxLen)"},
		"readFull":       {"return buf, r != 0 && got == uintptr(n)"},
	} {
		src := funcSource(t, prod, name)
		for _, w := range wants {
			if !strings.Contains(src, w) {
				t.Errorf("生产 %s 里没有 %q：读取核对须跟着改", name, w)
			}
		}
	}
}
