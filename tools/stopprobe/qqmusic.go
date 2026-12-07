//go:build windows

package main

// qqmusic：直接用生产包 player/qqmusic 的 ConnectQQMusic（只读打开 QQMusic.exe、按 PE 版本资源选偏移表）与
// QQMusicMem.ReadAllMetadata（歌名、歌手、songID、songMid、进度、时长、播放状态字段原值），即 qqmusic.go 每拍做的
// 同一读取；不调 InjectSliderAOB / InjectProgressAOB。ReadAllMetadata 只交出解析后的结构，故记录该结构的全部字段。
//
// 读取核对：ReadAllMetadata 把读失败的歌名交成空歌名，与「没有歌」分不开（宽字符串读失败由 ReadWideString 报出、
// ReadAllMetadata 按空串处理；SSO 与 songID 经 ReadBytes、ReadUint32，不看 ReadProcessMemory 的返回值与实际读到的
// 字节数，读失败时交出全零缓冲）。本工具另开一个只读句柄（PROCESS_QUERY_INFORMATION | PROCESS_VM_READ，同 qqProcessAccess，
// 进程照 ConnectQQMusic 取第一个载入了 QQMusic.dll 的 QQMusic.exe），在每次 ReadAllMetadata 之后按同样的地址与长度
// 重读歌名、歌手（两个结构）与 songID（宽字符串经生产的 qqmusic.ReadWide 按页分段读），核对是否都读满，记为 read_ok。
// 两次读取相隔微秒级，不是同一次读取；songMid、进度、时长、播放状态的读取不在核对之内（播放状态 ReadAllMetadata 已自带
// play_state_ok）。
//
// 前提：QQ 音乐在运行，版本在 knownVersions 里；未收录的版本生产代码按距离借用偏移表（日志有告警），读到的歌名
// 可能是垃圾、播放状态字段不读（play_state_ok 恒为假）。

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"Metabox-Nexus-PlayerCap/player/qqmusic"
)

var qqmusicSpec = &spec{interval: 50 * time.Millisecond, open: openQQMusic, view: qqmusicView}

type qqmusicReader struct {
	m  *qqmusic.QQMusicMem
	ck *qqCheck // 读取核对；建不起来时为 nil，读数不带 read_ok
}

func openQQMusic(context.Context) (reader, string, error) {
	m, err := qqmusic.ConnectQQMusic()
	if err != nil {
		return nil, "", err
	}
	o := m.Offsets()
	desc := "QQ 音乐 " + m.Version()
	if o.PlayState.Off == 0 {
		desc += "；该版本未收录播放状态字段"
	}
	r := &qqmusicReader{m: m}
	lay := qqLayout{Struct1: o.Struct1, Struct2Ptr: o.Struct2Ptr, NameOff: o.NameOff, SingerOff: o.SingerOff,
		SongIDOff: o.SongIDOff, Wide: o.UseWideStrings}
	if r.ck, err = openQQCheck(lay); err != nil {
		desc += "；读取核对未建立（读数不带 read_ok）：" + err.Error()
	}
	return r, desc, nil
}

type qqmusicReading struct {
	Name        string `json:"name"`
	Singer      string `json:"singer"`
	SongID      uint32 `json:"song_id"`
	SongMid     string `json:"song_mid"`
	ProgressMs  uint32 `json:"progress_ms"`
	DurationMs  uint32 `json:"duration_ms"`
	PlayState   uint32 `json:"play_state"`
	PlayStateOK bool   `json:"play_state_ok"`
	ReadOK      *bool  `json:"read_ok,omitempty"`  // 核对的读取都读满；未核对时缺
	ReadErr     string `json:"read_err,omitempty"` // 第一处没读满的读取
}

func (r *qqmusicReader) read(context.Context) (any, error) {
	if !r.m.CheckValid() {
		return nil, errors.New("QQ 音乐进程已退出")
	}
	m, err := r.m.ReadAllMetadata()
	if err != nil {
		return nil, err
	}
	rd := qqmusicReading{SongID: m.SongID, SongMid: m.SongMid, ProgressMs: m.ProgressMs, DurationMs: m.DurationMs,
		PlayState: m.PlayState, PlayStateOK: m.PlayStateOK}
	rd.Name, _ = truncate(m.Name)
	rd.Singer, _ = truncate(m.Singer)
	rd.SongMid, _ = truncate(rd.SongMid)
	if r.ck != nil {
		rd.ReadErr = r.ck.check()
		ok := rd.ReadErr == ""
		rd.ReadOK = &ok
	}
	return rd, nil
}

func (r *qqmusicReader) close() {
	r.m.Close()
	if r.ck != nil {
		windows.CloseHandle(r.ck.h)
	}
}

// qqmusicView：state 为播放状态字段原值（未读成功为 ?）。song 为歌曲标识（见 qqSongKey），歌名、歌手在说明里。
// 没有歌按 qqmusic.go 的判据：歌名为空或以「QQ音乐」开头（窗口标题占位串）。核对出读取未读满时：歌名按判据为
// 没有歌的，分段为 <读失败>（分不清是读失败还是真没有歌）；读到了歌名的照常分段，另记标记。
func qqmusicView(raw json.RawMessage) view {
	var rd qqmusicReading
	if json.Unmarshal(raw, &rd) != nil {
		return view{key: key{State: "<无法解析>"}}
	}
	detail := fmt.Sprintf("name=%s singer=%s id=%d mid=%s progress=%d/%dms",
		rd.Name, rd.Singer, rd.SongID, rd.SongMid, rd.ProgressMs, rd.DurationMs)
	noSong := rd.Name == "" || strings.HasPrefix(rd.Name, "QQ音乐")
	mark := ""
	if rd.ReadOK != nil && !*rd.ReadOK {
		if noSong {
			return view{key: key{State: "<读失败>"}, Detail: rd.ReadErr + "  " + detail}
		}
		mark = "读取未读满：" + rd.ReadErr
	}
	st := "?"
	if rd.PlayStateOK {
		st = strconv.FormatUint(uint64(rd.PlayState), 10)
	}
	return view{key: key{State: st, Song: qqSongKey(rd), NoSong: noSong}, Detail: detail, Mark: mark}
}

// qqSongKey 是分段用的歌曲标识，取法同生产的取词键（player/qqmusic/qqmusic.go:448-452）：songMid 非空即用它（v20.05
// 结构体里的 songID 是伪值，只认 songMid）；否则 songID 在有效范围内（同 mem.go:1742）才用，ReadAllMetadata 返回的
// 是未经过滤的原始值（mem.go:1827）；都没有时用「歌名 — 歌手」，歌名、歌手都空时为空。同名不同曲因此分段。
func qqSongKey(rd qqmusicReading) string {
	switch {
	case rd.SongMid != "":
		return "mid:" + rd.SongMid
	case rd.SongID > 0 && rd.SongID < 0x3F000000:
		return "id:" + strconv.FormatUint(uint64(rd.SongID), 10)
	case rd.Name == "" && rd.Singer == "":
		return ""
	}
	return rd.Name + " — " + rd.Singer
}

// qqLayout 是读取核对用到的偏移，取自 Offsets()（其类型未导出，故逐项拷出）。
type qqLayout struct {
	Struct1, Struct2Ptr, NameOff, SingerOff, SongIDOff uintptr
	Wide                                               bool // UseWideStrings
}

type qqCheck struct {
	h    windows.Handle
	dll  uintptr // QQMusic.dll 基址
	lay  qqLayout
	read func(addr uintptr, n int) ([]byte, bool) // 读满 n 字节才算成功；用例替换
}

// check 按 ReadAllMetadata 的地址与长度重读歌名、歌手（结构 1 与结构 2）与 songID，返回第一处没读满的读取；
// 都读满为空串。各读取的条件照 ReadAllMetadata 与 ssoFromBuf（TestQQCheckInSync 核对生产源码仍是这几处读取）。
func (c *qqCheck) check() string {
	u32 := func(addr uintptr) (uint32, bool) {
		b, ok := c.read(addr, 4)
		if !ok {
			return 0, false
		}
		return binary.LittleEndian.Uint32(b), true
	}
	miss := func(what string, addr uintptr, n int) string {
		return fmt.Sprintf("%s %#x 读 %d 字节未读满", what, addr, n)
	}
	// wide 读 WCHAR* 指针及其所指（同 ReadWideString(ptr, 256)：按页分段读到结束符，至多 256 个码元；指针为 0 时不读）。
	wide := func(what string, addr uintptr) string {
		p, ok := u32(addr)
		if !ok {
			return miss(what+"指针", addr, 4)
		}
		if p != 0 {
			if _, ok := qqmusic.ReadWide(c.read, uintptr(p), 256); !ok {
				return fmt.Sprintf("%s %#x 读到结束符之前未读满", what, p)
			}
		}
		return ""
	}
	s1 := c.dll + c.lay.Struct1
	for _, f := range []struct {
		what string
		off  uintptr
	}{{"歌名", c.lay.NameOff}, {"歌手", c.lay.SingerOff}} {
		if c.lay.Wide {
			if e := wide(f.what, s1+f.off); e != "" {
				return e
			}
			continue
		}
		b, ok := c.read(s1+f.off, 24) // MSVC std::string 快照；堆串再按 ssoFromBuf 的条件读 length 字节
		if !ok {
			return miss(f.what, s1+f.off, 24)
		}
		n, capacity, p := binary.LittleEndian.Uint32(b[0x10:]), binary.LittleEndian.Uint32(b[0x14:]), binary.LittleEndian.Uint32(b)
		if capacity > 15 && n > 0 && n < 1000 && p > 0x10000 {
			if _, ok := c.read(uintptr(p), int(n)); !ok {
				return miss(f.what+"堆串", uintptr(p), int(n))
			}
		}
	}
	if _, ok := u32(s1 + c.lay.SongIDOff); !ok {
		return miss("songID", s1+c.lay.SongIDOff, 4)
	}
	if c.lay.Struct2Ptr == 0 {
		return ""
	}
	s2, ok := u32(c.dll + c.lay.Struct2Ptr)
	if !ok {
		return miss("结构 2 指针", c.dll+c.lay.Struct2Ptr, 4)
	}
	if s2 == 0 {
		return ""
	}
	if e := wide("结构 2 歌名", uintptr(s2)+0x64); e != "" {
		return e
	}
	return wide("结构 2 歌手", uintptr(s2)+0x68)
}

func (c *qqCheck) rpm(addr uintptr, n int) ([]byte, bool) {
	buf := make([]byte, n)
	var got uintptr
	err := windows.ReadProcessMemory(c.h, addr, &buf[0], uintptr(n), &got)
	return buf, err == nil && got == uintptr(n)
}

// openQQCheck 照 ConnectQQMusic 的取法另开只读句柄：按进程快照顺序取第一个载入了 QQMusic.dll 的 QQMusic.exe。
func openQQCheck(lay qqLayout) (*qqCheck, error) {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil, err
	}
	defer windows.CloseHandle(snap)
	pe := windows.ProcessEntry32{Size: uint32(unsafe.Sizeof(windows.ProcessEntry32{}))}
	for err = windows.Process32First(snap, &pe); err == nil; err = windows.Process32Next(snap, &pe) {
		if !strings.EqualFold(windows.UTF16ToString(pe.ExeFile[:]), "QQMusic.exe") {
			continue
		}
		h, oerr := windows.OpenProcess(windows.PROCESS_QUERY_INFORMATION|windows.PROCESS_VM_READ, false, pe.ProcessID)
		if oerr != nil {
			continue
		}
		if dll := qqDLLBase(h); dll != 0 {
			c := &qqCheck{h: h, dll: dll, lay: lay}
			c.read = c.rpm
			return c, nil
		}
		windows.CloseHandle(h)
	}
	return nil, errors.New("没有载入 QQMusic.dll 的 QQMusic.exe")
}

// qqDLLBase 同 probeQQMusicModules 取 QQMusic.dll 基址：模块至多列 1024 个，没有时为 0。
func qqDLLBase(h windows.Handle) uintptr {
	var mods [1024]windows.Handle
	var need uint32
	if windows.EnumProcessModulesEx(h, &mods[0], uint32(unsafe.Sizeof(mods)), &need, windows.LIST_MODULES_ALL) != nil {
		return 0
	}
	n := min(int(need/uint32(unsafe.Sizeof(mods[0]))), len(mods))
	var name [256]uint16
	for _, m := range mods[:n] {
		if windows.GetModuleBaseName(h, m, &name[0], uint32(len(name))) == nil && strings.EqualFold(windows.UTF16ToString(name[:]), "QQMusic.dll") {
			return uintptr(m)
		}
	}
	return 0
}
