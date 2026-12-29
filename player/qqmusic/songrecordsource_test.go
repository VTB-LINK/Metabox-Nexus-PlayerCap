package qqmusic

// 本文件只测读记录的来源何时建立（#218 设计 §6.4 第 4 步「谁来读」「版本」，#238 设计 §4.1）：只在版本号精确匹配、且该版本
// 启用了扫描（SongRecord）或收录了当前歌曲网址指针链（SongURLChain）时由会话的进程句柄复制一个只读句柄；只读链不扫描的版本
// （21.81、22.52）另打一条只读链 Detail；既不扫描也不读链（20.05）、借用偏移表与复制失败都不建立来源，每会话打一条对应 Detail。
// 以本测试进程自己的伪句柄充当 QQ 的进程句柄，复制出的句柄读的是本进程的内存。

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"

	"Metabox-Nexus-PlayerCap/i18n"
)

// recordSourceProbe 是经复制的句柄读回来的内容；放在包级，地址不随栈增长而变。
var recordSourceProbe = []byte("song-record-source-probe")

const (
	unverifiedRecordLogFmt = "QQ Music %s: the current song record format is not verified; lyric associations of online songs are not followed this session"
	dupHandleFailedLogFmt  = "Cannot duplicate a read-only handle to QQ Music; lyric associations of online songs are not followed this session: %v"
	chainOnlyRecordLogFmt  = "QQ Music %s: following lyric associations of online songs via the song URL pointer chain only (memory scan not enabled for this version)"
)

// 22.82：得到来源，struct1 与 chain 为 QQMusic.dll 基址加该版本的偏移；复制出的句柄读得到本进程的内存、查得到区域，查用户地址
// 空间之外报 ERROR_INVALID_PARAMETER；close 关掉它，此后再读即句柄无效；0 条 Detail。
// 22.16（窄字符串）：同样得到来源，struct1、chain 与偏移表为该版本的，0 条 Detail。
// 22.52、21.81（只读链、不扫描）：得到来源，chain 非 0 且等于基址加 SongURLChain，SongRecord 为假，句柄可读且 close 后报
// ERROR_INVALID_HANDLE，恰打 1 条只读链 Detail。
// 20.05、借用偏移表（fallbackTo 非空）、读不到版本号、复制失败（22.82 与 22.52）：nil，各恰打 1 条对应 Detail（复制失败不打
// 只读链 Detail）。
func TestNewRecordSource(t *testing.T) {
	const base = 0x6000_0000
	self := uintptr(windows.CurrentProcess())
	t.Run("22.82", func(t *testing.T) {
		logs := captureAssocLog(t)
		offs := knownVersions["22.82"]
		rec := newRecordSource(&QQMusicMem{hProcess: self, qqmusicDllBase: base, version: "22.82", offsets: offs})
		if rec == nil {
			t.Fatalf("22.82 没有得到来源\n%s", logs())
		}
		if want := uintptr(base) + offs.Struct1; rec.struct1 != want || !reflect.DeepEqual(rec.offs, offs) {
			t.Fatalf("struct1 %#x，want %#x；偏移表须为 22.82 的", rec.struct1, want)
		}
		if want := uintptr(base) + offs.SongURLChain; offs.SongURLChain == 0 || rec.chain != want {
			t.Fatalf("chain %#x，want %#x（SongURLChain=%#x）", rec.chain, want, offs.SongURLChain)
		}
		secret := recordSourceProbe
		addr := uintptr(unsafe.Pointer(&secret[0]))
		got := make([]byte, len(secret))
		if n, err := rec.mem.read(addr, got); err != nil || n != len(secret) || string(got) != string(secret) {
			t.Fatalf("经复制的句柄读本进程：%d 字节 %q、%v，want %q", n, got, err, secret)
		}
		if r, err := rec.mem.query(addr); err != nil || addr < r.base || addr-r.base >= r.size || r.state != windows.MEM_COMMIT {
			t.Fatalf("查询 %#x：%+v（%v），want 含该地址的已提交区域", addr, r, err)
		}
		// 地址空间到头的约定：超出进程可访问的最高地址时 VirtualQueryEx 报 ERROR_INVALID_PARAMETER，scanRecord 只认它为到头。
		if _, err := rec.mem.query(1 << 47); !errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
			t.Fatalf("查询用户地址空间之外：%v，want ERROR_INVALID_PARAMETER", err)
		}
		rec.close()
		if _, err := rec.mem.read(addr, got); !errors.Is(err, windows.ERROR_INVALID_HANDLE) {
			t.Fatalf("close 之后再读：%v，want 句柄无效", err)
		}
		if n := countLog(logs(), "+", ""); n != 0 {
			t.Fatalf("22.82 打了 %d 条 Detail，want 0\n%s", n, logs())
		}
	})
	t.Run("22.16", func(t *testing.T) {
		logs := captureAssocLog(t)
		offs := knownVersions["22.16"]
		rec := newRecordSource(&QQMusicMem{hProcess: self, qqmusicDllBase: base, version: "22.16", offsets: offs})
		if rec == nil {
			t.Fatalf("22.16 没有得到来源\n%s", logs())
		}
		defer rec.close()
		if want := uintptr(base) + offs.Struct1; rec.struct1 != want || !reflect.DeepEqual(rec.offs, offs) {
			t.Fatalf("struct1 %#x，want %#x；偏移表须为 22.16 的", rec.struct1, want)
		}
		if want := uintptr(base) + offs.SongURLChain; offs.SongURLChain == 0 || rec.chain != want {
			t.Fatalf("chain %#x，want %#x（SongURLChain=%#x）", rec.chain, want, offs.SongURLChain)
		}
		if n := countLog(logs(), "+", ""); n != 0 {
			t.Fatalf("22.16 打了 %d 条 Detail，want 0\n%s", n, logs())
		}
	})
	for _, ver := range []string{"22.52", "21.81", "22.91"} {
		t.Run(ver, func(t *testing.T) {
			logs := captureAssocLog(t)
			offs := knownVersions[ver]
			rec := newRecordSource(&QQMusicMem{hProcess: self, qqmusicDllBase: base, version: ver, offsets: offs})
			if rec == nil {
				t.Fatalf("%s 没有得到来源\n%s", ver, logs())
			}
			if want := uintptr(base) + offs.Struct1; rec.struct1 != want || !reflect.DeepEqual(rec.offs, offs) {
				rec.close()
				t.Fatalf("struct1 %#x，want %#x；偏移表须为 %s 的", rec.struct1, want, ver)
			}
			if want := uintptr(base) + offs.SongURLChain; offs.SongURLChain == 0 || rec.chain != want {
				rec.close()
				t.Fatalf("chain %#x，want %#x（SongURLChain=%#x）", rec.chain, want, offs.SongURLChain)
			}
			if rec.offs.SongRecord {
				rec.close()
				t.Fatalf("%s 的 SongRecord 为真，want 假（只读链不扫描）", ver)
			}
			secret := recordSourceProbe
			addr := uintptr(unsafe.Pointer(&secret[0]))
			got := make([]byte, len(secret))
			if n, err := rec.mem.read(addr, got); err != nil || n != len(secret) || string(got) != string(secret) {
				rec.close()
				t.Fatalf("经复制的句柄读本进程：%d 字节 %q、%v，want %q", n, got, err, secret)
			}
			rec.close()
			if _, err := rec.mem.read(addr, got); !errors.Is(err, windows.ERROR_INVALID_HANDLE) {
				t.Fatalf("close 之后再读：%v，want 句柄无效", err)
			}
			out := logs()
			wantLog := fmt.Sprintf(i18n.T(chainOnlyRecordLogFmt), ver)
			if n := countLog(out, "+", ""); n != 1 {
				t.Fatalf("%s 打了 %d 条 Detail，want 1\n%s", ver, n, out)
			}
			if n := countLog(out, "+", wantLog); n != 1 {
				t.Fatalf("%s 未见只读链 Detail %q（命中 %d 次）\n%s", ver, wantLog, n, out)
			}
		})
	}
	dupErrPrefix := strings.SplitN(i18n.T(dupHandleFailedLogFmt), "%", 2)[0]
	for _, c := range []struct {
		name    string
		mem     *QQMusicMem
		wantLog string
	}{
		{"20.05", &QQMusicMem{hProcess: self, qqmusicDllBase: base, version: "20.05", offsets: knownVersions["20.05"]},
			fmt.Sprintf(i18n.T(unverifiedRecordLogFmt), "20.05")},
		{"借用偏移表", &QQMusicMem{hProcess: self, qqmusicDllBase: base, version: "22.83", fallbackTo: "22.82", offsets: knownVersions["22.82"]},
			fmt.Sprintf(i18n.T(unverifiedRecordLogFmt), "22.83")},
		{"读不到版本号", &QQMusicMem{hProcess: self, qqmusicDllBase: base, version: "unknown", fallbackTo: "22.82", offsets: knownVersions["22.82"]},
			fmt.Sprintf(i18n.T(unverifiedRecordLogFmt), "unknown")},
		{"复制失败(22.82)", &QQMusicMem{hProcess: 0, qqmusicDllBase: base, version: "22.82", offsets: knownVersions["22.82"]},
			dupErrPrefix},
		{"复制失败(22.52)", &QQMusicMem{hProcess: 0, qqmusicDllBase: base, version: "22.52", offsets: knownVersions["22.52"]},
			dupErrPrefix},
	} {
		t.Run(c.name, func(t *testing.T) {
			logs := captureAssocLog(t)
			if rec := newRecordSource(c.mem); rec != nil {
				rec.close()
				t.Fatal("得到了来源，want nil")
			}
			out := logs()
			if n := countLog(out, "+", ""); n != 1 {
				t.Fatalf("Detail %d 条，want 1\n%s", n, out)
			}
			if n := countLog(out, "+", c.wantLog); n != 1 {
				t.Fatalf("Detail 内容不符，want 含 %q（命中 %d 次）\n%s", c.wantLog, n, out)
			}
		})
	}
}

// TestKnownVersionsSongURLChain：逐版钉住 16 个版本的当前歌曲网址一跳指针链 RVA 与 20.05 为 0（#238 设计 §4.1），且表内无遗漏版本。
func TestKnownVersionsSongURLChain(t *testing.T) {
	want := map[string]uintptr{
		"22.93": 0xD749D0,
		"22.92": 0xD719C8,
		"22.91": 0xD719D0,
		"22.90": 0xD719D8,
		"22.82": 0xD3E050,
		"22.81": 0xD3E068,
		"22.76": 0xCF05B0,
		"22.71": 0xCEE5B0,
		"22.60": 0xCDEF38,
		"22.52": 0xCC9F40,
		"22.41": 0xCB14D8,
		"22.31": 0xCA3F60,
		"22.26": 0xC98E18,
		"22.22": 0xC94E08,
		"22.16": 0xC86B70,
		"21.81": 0xB74870,
		"20.05": 0,
	}
	var vers []string
	for v := range want {
		vers = append(vers, v)
	}
	slices.Sort(vers)
	for _, v := range vers {
		o, ok := knownVersions[v]
		if !ok {
			t.Errorf("knownVersions 缺少版本 %s", v)
			continue
		}
		if o.SongURLChain != want[v] {
			t.Errorf("%s：SongURLChain = %#x，want %#x", v, o.SongURLChain, want[v])
		}
	}
	for v := range knownVersions {
		if _, ok := want[v]; !ok {
			t.Errorf("knownVersions 多出未在测试中核对的版本 %s（SongURLChain=%#x）", v, knownVersions[v].SongURLChain)
		}
	}
}

// TestSongURLChainAddr：只在版本号精确匹配且本版本收录了链时返回基址加 SongURLChain；未收录（20.05）、按距离借用偏移表、
// 读不到版本号借用均返回 0。
func TestSongURLChainAddr(t *testing.T) {
	const base = uintptr(0x5EC50000)
	cases := []struct {
		name              string
		version, fallback string
		offsets           dllOffsets
		want              uintptr
	}{
		{"精确匹配（22.82）", "22.82", "", knownVersions["22.82"], base + 0xD3E050},
		{"精确匹配（22.52）", "22.52", "", knownVersions["22.52"], base + 0xCC9F40},
		{"精确匹配（21.81）", "21.81", "", knownVersions["21.81"], base + 0xB74870},
		{"未收录链（20.05）", "20.05", "", knownVersions["20.05"], 0},
		{"按距离借用偏移表（22.83 → 22.82）", "22.83", "22.82", knownVersions["22.82"], 0},
		{"按距离借用偏移表（22.53 → 22.52）", "22.53", "22.52", knownVersions["22.52"], 0},
		{"读不到版本号借用（unknown → 22.82）", "unknown", "22.82", knownVersions["22.82"], 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			m := &QQMusicMem{qqmusicDllBase: base, version: c.version, fallbackTo: c.fallback, offsets: c.offsets}
			if got := m.songURLChainAddr(); got != c.want {
				t.Errorf("songURLChainAddr = %#x，want %#x", got, c.want)
			}
		})
	}
}

// songRecordVersions 是读当前歌曲记录的版本：22.82、2026-11-23 核对过真值的九个版本与 2026-12-29 核对过的 22.90、22.92、22.93
// （设计 §6.4 第 4 步「版本」；22.26 随 #232 收录，22.90、22.92、22.93 随 #306 收录，依据见 knownVersions 对应条目的注释），已排序。
var songRecordVersions = []string{"22.16", "22.22", "22.26", "22.31", "22.41", "22.60", "22.71", "22.76", "22.81", "22.82", "22.90", "22.92", "22.93"}

// SongRecord 为真的恰为 songRecordVersions。反例逐个为假：20.05、22.52（没有做真值补测）、21.81（记录不随入口变，设计 §8）、
// 22.91（真值补测有一次记录与 QQ 所用的键不一致，见 knownVersions["22.91"] 的注释）。
// 变异自证（实测）：22.16 的 SongRecord 去掉而红；21.81 加上 SongRecord 而红；22.26 的 SongRecord 去掉而红。
func TestKnownVersionsSongRecord(t *testing.T) {
	var got []string
	for v, o := range knownVersions {
		if o.SongRecord {
			got = append(got, v)
		}
	}
	slices.Sort(got)
	if !slices.Equal(got, songRecordVersions) {
		t.Fatalf("SongRecord 为真的版本 %q，want %q", got, songRecordVersions)
	}
	for _, v := range []string{"20.05", "21.81", "22.52", "22.91"} {
		if o, ok := knownVersions[v]; !ok || o.SongRecord {
			t.Errorf("%s：在表里 %v、SongRecord %v，want 在表里且为假", v, ok, o.SongRecord)
		}
	}
}

// 读记录的版本里只有 22.16、22.22 是窄字符串（UseWideStrings 为假），走 readSongPrefix 的窄字符一支；这两个的歌名、歌手、
// 专辑是三个相邻的 24 字节 std::string（SingerOff = NameOff + 0x18，AlbumOff = NameOff + 0x30），钉住偏移表的布局。
// 变异自证（实测）：22.26 的 UseWideStrings 写成假而红（stateprobeversions_test.go 同时红）。
func TestKnownVersionsSongRecordModel(t *testing.T) {
	for _, v := range songRecordVersions {
		o := knownVersions[v]
		narrow := v == "22.16" || v == "22.22"
		if o.UseWideStrings == narrow {
			t.Errorf("%s：UseWideStrings %v，want %v", v, o.UseWideStrings, !narrow)
		}
		if narrow && (o.SingerOff != o.NameOff+0x18 || o.AlbumOff != o.NameOff+0x30) {
			t.Errorf("%s：NameOff %#x、SingerOff %#x、AlbumOff %#x，want 三个相邻的 24 字节 std::string", v, o.NameOff, o.SingerOff, o.AlbumOff)
		}
	}
}
