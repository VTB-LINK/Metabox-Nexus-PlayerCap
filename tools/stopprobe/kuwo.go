//go:build windows

package main

// kuwo：两路。
//   - 网页桥：经 CDP 9224 Runtime.evaluate 执行 player/kuwo/cdp/client.go 的 snapshotExpression（取歌前后各一次
//     GetPlayStatus、中间一次 GetNowplaySong），三个原串整串记录。选页与版本核对照该文件的 selectTarget 与 connect：
//     只认 9.6.0.0 构建目录下 netsong 的本地页面，桥版本（versionExpression，同为只读）须为 9.6.0.0 且渠道后缀与
//     页面目录一致，否则同生产代码一样拒绝。请求按紧凑单帧发（见 cdpEval）。
//   - PlayerCore：player/kuwo/pos 的 OpenCore / CoreReader.Read（RID、位置、时长）与 OpenLag / LagReader.ReadOutput
//     （#135 的输出态），只读打开 kwmusic.exe 的 KwService 子进程。输出段开启按 pos/transient.go Apply 的分段判据
//     （设备为 DirectSound 或 WaveOut 且有效，相对上一个这样的读数设备变了、base 变了或 fed 回落）。
// 前提：酷我 9.6.0.0 已带 9224 调试端口运行；只有一个 kwmusic.exe。OpenLag 认不出构建时只记网页桥与 PlayerCore。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unsafe"

	"Metabox-Nexus-PlayerCap/player/kuwo/pos"

	"github.com/gorilla/websocket"
	"golang.org/x/sys/windows"
)

var kuwoSpec = &spec{interval: 50 * time.Millisecond, open: openKuwo, view: kuwoView}

// 以下两个表达式与两个正则与 player/kuwo/cdp/client.go 逐字相同（kuwo_test 比对）。
const (
	kuwoVersionExpr  = `JSON.stringify({status:window.external.callkwmusic('GetPlayStatus'),song:window.external.callkwmusic('GetNowplaySong'),version:window.external.callkwmusic('GetVer')})`
	kuwoSnapshotExpr = `JSON.stringify({before:window.external.callkwmusic('GetPlayStatus'),song:window.external.callkwmusic('GetNowplaySong'),after:window.external.callkwmusic('GetPlayStatus')})`
)

var (
	kuwoBridgeVersion = regexp.MustCompile(`^MUSIC_9\.6\.0\.0_([A-Za-z0-9]{1,16})$`)
	kuwoBuildDir      = regexp.MustCompile(`^9\.6\.0\.0_([a-z0-9]{1,16})$`)
)

const kuwoNetsongDir = "/bin/html/webdata/netsong/"

type kuwoReader struct {
	conn    *websocket.Conn
	id      int
	pid     int
	core    *pos.CoreReader
	coreErr string    // 最近一次打开 PlayerCore 的错误
	coreAt  time.Time // 下次重试打开 PlayerCore 的时刻
	lag     *pos.LagReader
	prevOut *pos.OutputState // 上一个有效且设备为 DirectSound / WaveOut 的输出态
}

func openKuwo(ctx context.Context) (reader, string, error) {
	pids, err := findPIDs("kwmusic.exe")
	if err != nil {
		return nil, "", err
	}
	if len(pids) != 1 {
		return nil, "", fmt.Errorf("kwmusic.exe 进程数为 %d，须恰为 1", len(pids))
	}
	pages, err := cdpPages(ctx, "http://127.0.0.1:9224/json")
	if err != nil {
		return nil, "", err
	}
	ws, build, err := kuwoTarget(pages)
	if err != nil {
		return nil, "", err
	}
	conn, err := cdpDial(ctx, ws)
	if err != nil {
		return nil, "", err
	}
	r := &kuwoReader{conn: conn, pid: int(pids[0])}
	r.id++
	v, err := cdpEval(ctx, conn, r.id, kuwoVersionExpr, false, 3*time.Second)
	var ver struct {
		Version string `json:"version"`
	}
	if err == nil {
		s, ok := asString(v)
		if !ok || json.Unmarshal([]byte(s), &ver) != nil {
			err = errors.New("桥版本回复不是预期的 JSON 串")
		}
	}
	if err != nil {
		conn.Close()
		return nil, "", fmt.Errorf("查桥版本: %w", err)
	}
	m := kuwoBridgeVersion.FindStringSubmatch(ver.Version)
	if m == nil || !strings.EqualFold(m[1], build) {
		conn.Close()
		return nil, "", fmt.Errorf("桥版本 %q 与页面目录后缀 %q 未经核实，同生产代码一样拒绝", ver.Version, build)
	}
	desc := fmt.Sprintf("桥版本 %s，pid %d", ver.Version, r.pid)
	if r.lag, err = pos.OpenLag(r.pid); err != nil {
		desc += "；输出态不可读（" + err.Error() + "），只记网页桥与 PlayerCore"
	}
	return r, desc, nil
}

// kuwoTarget 照 selectTarget 选页：页面为 file 协议、路径恰含一次 netsong 目录并以 .html 结尾、所在构建目录为
// 9.6.0.0_<后缀>，调试地址为 127.0.0.1:9224 的 /devtools/page/；有多个时优先 index.html。返回后缀（小写）。
func kuwoTarget(pages []cdpPage) (ws, build string, err error) {
	unsupported := false
	for _, t := range pages {
		u, err := url.Parse(t.URL)
		if err != nil || t.Type != "page" || u.Scheme != "file" || u.Host != "" || u.User != nil {
			continue
		}
		w, err := url.Parse(t.WS)
		if err != nil || w.Scheme != "ws" || w.Hostname() != "127.0.0.1" || w.Port() != "9224" || w.User != nil ||
			w.RawQuery != "" || w.Fragment != "" || !strings.HasPrefix(w.Path, "/devtools/page/") {
			continue
		}
		p := strings.Map(asciiLower, path.Clean(u.Path))
		n := strings.Count(p, kuwoNetsongDir)
		if n == 0 || !strings.HasSuffix(p, ".html") {
			continue
		}
		m := kuwoBuildDir.FindStringSubmatch(path.Base(p[:strings.Index(p, kuwoNetsongDir)]))
		if n != 1 || m == nil {
			unsupported = true
			continue
		}
		if ws == "" || strings.HasSuffix(p, "/index.html") {
			ws, build = w.String(), m[1]
		}
	}
	switch {
	case ws != "":
		return ws, build, nil
	case unsupported:
		return "", "", errors.New("酷我页面所在构建目录不是已核实的 9.6.0.0")
	}
	return "", "", errNoPage
}

func asciiLower(r rune) rune {
	if 'A' <= r && r <= 'Z' {
		return r + 'a' - 'A'
	}
	return r
}

// kuwoReading 是一拍读数。网页桥的三个原串整串记录；status、rid 是从 before 解出的 Status 与 SongId 原值。
type kuwoReading struct {
	Before    string   `json:"before"`
	Song      string   `json:"song"`
	After     string   `json:"after"`
	Trunc     bool     `json:"trunc,omitempty"`
	BridgeErr string   `json:"bridge_err,omitempty"` // 回复不是预期的 JSON 串
	Status    string   `json:"status"`
	RID       string   `json:"rid"`
	CoreRID   string   `json:"core_rid,omitempty"`
	CorePosMs int32    `json:"core_pos_ms,omitempty"`
	CoreDurMs int32    `json:"core_dur_ms,omitempty"`
	CoreErr   string   `json:"core_err,omitempty"`
	Out       *kuwoOut `json:"out,omitempty"` // 无 LagReader 时缺
	SegOpen   bool     `json:"seg_open,omitempty"`
}

type kuwoOut struct {
	Valid  bool   `json:"valid"`
	Device int    `json:"device"` // pos.DeviceKind：0 未知、1 DirectSound、2 WaveOut、3 WASAPI
	Base   uint32 `json:"base"`   // ms
	Bps    uint32 `json:"bps"`
	Fed    uint32 `json:"fed"` // bytes
}

func (r *kuwoReader) read(ctx context.Context) (any, error) {
	r.id++
	v, err := cdpEval(ctx, r.conn, r.id, kuwoSnapshotExpr, false, 3*time.Second)
	if err != nil {
		return nil, err
	}
	rd := kuwoReading{}
	if s, ok := asString(v); !ok {
		rd.BridgeErr = "回复不是字符串: " + string(v)
	} else {
		var raw struct{ Before, Song, After string }
		if err := json.Unmarshal([]byte(s), &raw); err != nil {
			rd.BridgeErr = "解析: " + err.Error()
		} else {
			var t1, t2, t3 bool
			rd.Before, t1 = truncate(raw.Before)
			rd.Song, t2 = truncate(raw.Song)
			rd.After, t3 = truncate(raw.After)
			rd.Trunc = t1 || t2 || t3
			if q, err := url.ParseQuery(raw.Before); err == nil {
				rd.Status, rd.RID = q.Get("Status"), q.Get("SongId")
			}
		}
	}
	if rd.BridgeErr != "" {
		rd.BridgeErr, _ = truncate(rd.BridgeErr)
	}
	r.readCore(&rd)
	if r.lag != nil {
		o := r.lag.ReadOutput()
		rd.Out = &kuwoOut{Valid: o.Valid, Device: int(o.Device), Base: o.Base, Bps: o.Bps, Fed: o.Fed}
		if o.Valid && (o.Device == pos.DeviceDirectSound || o.Device == pos.DeviceWaveOut) {
			p := r.prevOut
			rd.SegOpen = p == nil || o.Device != p.Device || o.Base != p.Base || o.Fed < p.Fed
			r.prevOut = &o
		}
	}
	return rd, nil
}

// readCore 读一次 PlayerCore；没打开时每 2 s 重试打开一次。读失败（换歌中、没有歌时的 ErrInvalidSample 等）照实记下。
func (r *kuwoReader) readCore(rd *kuwoReading) {
	if r.core == nil {
		if time.Now().Before(r.coreAt) {
			rd.CoreErr = "未打开: " + r.coreErr
			return
		}
		c, err := pos.OpenCore(r.pid)
		if err != nil {
			r.coreErr, r.coreAt = err.Error(), time.Now().Add(2*time.Second)
			rd.CoreErr = "未打开: " + r.coreErr
			return
		}
		r.core = c
	}
	s, err := r.core.Read("", false)
	if err != nil {
		rd.CoreErr = err.Error()
		return
	}
	rd.CoreRID, rd.CorePosMs, rd.CoreDurMs = s.RID, s.PositionMs, s.DurationMs
}

func (r *kuwoReader) close() {
	r.conn.Close()
	if r.core != nil {
		r.core.Close()
	}
	if r.lag != nil {
		r.lag.Close()
	}
}

// kuwoView：state 为 before 的 Status（before 为空串时 <空串>，与 after 不同时写作 前→后），song 为 SongId；
// 没有歌按 player/kuwo/kuwo.go 的判据：SongId 为空或 Status 为 3。
func kuwoView(raw json.RawMessage) view {
	var rd kuwoReading
	if json.Unmarshal(raw, &rd) != nil {
		return view{key: key{State: "<无法解析>"}}
	}
	if rd.BridgeErr != "" {
		return view{key: key{State: "<桥回复异常>"}, Detail: rd.BridgeErr}
	}
	var k key
	switch {
	case rd.Before == "":
		k.State = "<空串>"
	case rd.Status == "":
		k.State = "<无Status>"
	default:
		k = key{State: rd.Status, Song: rd.RID, NoSong: rd.RID == "" || rd.Status == "3"}
		if rd.After != rd.Before { // 取歌期间状态变了：after 原样附上
			after := rd.After
			if after == "" {
				after = "<空串>"
			}
			k.State += "→" + after
		}
	}
	d := "core "
	if rd.CoreErr != "" {
		d += "err=" + rd.CoreErr
	} else {
		d += fmt.Sprintf("rid=%s pos=%d/%dms", rd.CoreRID, rd.CorePosMs, rd.CoreDurMs)
	}
	if rd.RID == "" && rd.Song != "" {
		d += "  song=" + rd.Song
	}
	v := view{key: k, Detail: d}
	if rd.SegOpen && rd.Out != nil {
		v.Mark = "输出段开启 device=" + strconv.Itoa(rd.Out.Device) + fmt.Sprintf(" base=%dms fed=%d", rd.Out.Base, rd.Out.Fed)
	}
	return v
}

// findPIDs 列出可执行文件名为 exe（不区分大小写）的全部进程号。
func findPIDs(exe string) ([]uint32, error) {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil, err
	}
	defer windows.CloseHandle(snap)
	e := windows.ProcessEntry32{Size: uint32(unsafe.Sizeof(windows.ProcessEntry32{}))}
	var pids []uint32
	for err = windows.Process32First(snap, &e); err == nil; err = windows.Process32Next(snap, &e) {
		if strings.EqualFold(windows.UTF16ToString(e.ExeFile[:]), exe) {
			pids = append(pids, e.ProcessID)
		}
	}
	if err != windows.ERROR_NO_MORE_FILES {
		return nil, err
	}
	return pids, nil
}
