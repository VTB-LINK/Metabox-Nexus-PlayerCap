package qqmusic

// 本文件只测读取者先经一跳指针链认当前歌曲记录的行为（#238 设计 §4.4、§4.5、§5）：
// 链核对通过即按链网址选条目、不扫描、不发 scan_perf_sample；链未通过时在启用扫描的版本上当次退回前缀扫描，
// 在只读链版本（21.81、22.52）上不扫描、保持此前结论；读链结果按代次记录（中止不记、代次变化清空），用于核不了后的
// 第三种补读、Detail 额度与日程用完的 qqmusic.song_record_unresolved 上报；只读链版本同样触发编号兜底请求。
// QQ 内存与其余依赖全为桩（fakeMem，时间走 testing/synctest）。

import (
	"context"
	"encoding/binary"
	"fmt"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf16"

	"Metabox-Nexus-PlayerCap/i18n"
	"Metabox-Nexus-PlayerCap/player/qqmusic/assoc"
	"Metabox-Nexus-PlayerCap/rum"
)

const (
	chainFoundFmt  = "Identified the current QQ Music song record via pointer chain: %s"
	chainFailedFmt = "Cannot identify the current QQ Music song record via pointer chain: %s"
	rescanSwapFmt  = "A rescan changed the current QQ Music song record from %s to %s"
)

// chainNoNULBytes 构造满 assoc.ChainURLMax（128）个 UTF-16LE 码元且不含 NUL 的字节切片，用于测试上限内无 NUL 的读串失败。
func chainNoNULBytes(prefix string) []byte {
	runes := []rune(prefix)
	for len(runes) < assoc.ChainURLMax {
		runes = append(runes, 'a')
	}
	u16 := utf16.Encode(runes[:assoc.ChainURLMax])
	b := make([]byte, 0, 2*len(u16))
	for _, c := range u16 {
		b = binary.LittleEndian.AppendUint16(b, c)
	}
	return b
}

// 12-03 反例（设计 §5）：两条记录并存、链为 mid 键、两个编号已知 → 选 mid 键条目，扫描 0 次；
// 反例对照：未开链时同夹具走扫描并按 id 键优先选 id 键条目。
func TestAssocChain1203MidOverID(t *testing.T) {
	items := []assocItem{
		{song: midURL("003A"), lyric: lyrOK, byUser: true},
		{song: idURL(100), lyric: lyrB, byUser: true},
	}
	key := songKey{gen: 1, songID: 100, songMid: "003A", name: "百"}

	t.Run("链为 mid 键压过并存的 id 键记录", func(t *testing.T) {
		logs := captureAssocLog(t)
		reports := stubAssocReports(t)
		e := recordEnv(items...)
		e.mem.play("百", idURL(100), "003A")
		e.mem.putRecord(fakeAlbum, fakeSinger, "百", midURL("003A"), "003A")
		e.mem.setChainURL(midURL("003A"))
		runAssocReader(t, e, func(t *testing.T, r *assocReader) {
			r.Submit(key)
			wantDesired(t, latestResult(t, r), 1, srcAssoc, 0, false, "", assocLines...)
			sleepUntil(e, time.Minute)
			noAssocResult(t, r)
			wantTimes(t, "扫描", e.mem.scanTimes(), nil)
			wantTimes(t, "读链", e.mem.chainReadTimes(), secs(0, 1, 2, 4, 8))
			wantTimes(t, "读 mid 歌词", e.fs.readsOf(lyrOK), secs(0))
			wantTimes(t, "读 id 歌词", e.fs.readsOf(lyrB), nil)
		})
		if got := reports(); len(got) != 0 {
			t.Fatalf("链认出不应上报，实得 %+v", got)
		}
		wantLog := fmt.Sprintf(i18n.T(chainFoundFmt), midURL("003A"))
		if n := countLog(logs(), "+", wantLog); n != 5 {
			t.Fatalf("链认出 Detail %d 条，want 5（日程 5 次各一条、不计每首 4 条额度）\n%s", n, logs())
		}
	})

	t.Run("对照：未开链仍按 id 键优先", func(t *testing.T) {
		e := recordEnv(items...)
		e.mem.play("百", idURL(100), "003A")
		e.mem.putRecord(fakeAlbum, fakeSinger, "百", midURL("003A"), "003A")
		runAssocReader(t, e, func(t *testing.T, r *assocReader) {
			r.Submit(key)
			wantDesired(t, latestResult(t, r), 1, srcAssoc, 0, false, "", assocLines2...)
			sleepUntil(e, time.Minute)
			wantTimes(t, "扫描", e.mem.scanTimes(), secs(0, 1, 2, 4, 8))
			if n := e.mem.chainReads(); n != 0 {
				t.Fatalf("未开链读链 %d 次，want 0", n)
			}
		})
	})
}

// 21.81 a2 情形（设计 §5）：内存里只有 mid 键记录、链为 id 键 → 选 id 键条目，扫描 0 次。
func TestAssocChain2181IDOverMidOnlyRecord(t *testing.T) {
	e := recordEnv(
		assocItem{song: midURL("003A"), lyric: lyrOK, byUser: true},
		assocItem{song: idURL(100), lyric: lyrB, byUser: true},
	)
	e.mem.play("百", midURL("003A"), "003A")
	e.mem.setChainURL(idURL(100))
	runAssocReader(t, e, func(t *testing.T, r *assocReader) {
		r.Submit(songKey{gen: 1, songID: 100, songMid: "003A", name: "百"})
		wantDesired(t, latestResult(t, r), 1, srcAssoc, 0, false, "", assocLines2...)
		sleepUntil(e, time.Minute)
		noAssocResult(t, r)
		wantTimes(t, "扫描", e.mem.scanTimes(), nil)
		wantTimes(t, "读链", e.mem.chainReadTimes(), secs(0, 1, 2, 4, 8))
		wantTimes(t, "读 mid 歌词", e.fs.readsOf(lyrOK), nil)
		wantTimes(t, "读 id 歌词", e.fs.readsOf(lyrB), secs(0))
	})
}

// #246 半截 id 键记录（设计 §5）：id 键记录半截截取不合、mid 键记录完整、链为 id 键 → 选 id 键条目，扫描 0 次。
// 反例：未开链时扫描忽略半截 id 键记录而选 mid 键条目。
func TestAssocChain246TruncatedIDRecord(t *testing.T) {
	items := []assocItem{
		{song: midURL("003A"), lyric: lyrOK, byUser: true},
		{song: idURL(100), lyric: lyrB, byUser: true},
	}
	key := songKey{gen: 1, songID: 100, songMid: "003A", name: "百"}
	setup := func(withChain bool) *readerEnv {
		e := recordEnv(items...)
		e.mem.setPlaying(fakeAlbum, fakeSinger, "百")
		// 半截 id 键记录（缺 0=...& 尾部，ParseRecordTail 判为截取不合）
		e.mem.putRawRecord([]byte(fakeAlbum + fakeSinger + "百" + idURL(100)))
		// 完整的 mid 键记录
		e.mem.putRecord(fakeAlbum, fakeSinger, "百", midURL("003A"), "003A")
		if withChain {
			e.mem.setChainURL(idURL(100))
		}
		return e
	}

	t.Run("开链选 id 键条目", func(t *testing.T) {
		e := setup(true)
		runAssocReader(t, e, func(t *testing.T, r *assocReader) {
			r.Submit(key)
			wantDesired(t, latestResult(t, r), 1, srcAssoc, 0, false, "", assocLines2...)
			sleepUntil(e, time.Minute)
			wantTimes(t, "扫描", e.mem.scanTimes(), nil)
			wantTimes(t, "读链", e.mem.chainReadTimes(), secs(0, 1, 2, 4, 8))
			wantTimes(t, "读 mid 歌词", e.fs.readsOf(lyrOK), nil)
		})
	})

	t.Run("对照：未开链扫出 mid 键条目", func(t *testing.T) {
		e := setup(false)
		runAssocReader(t, e, func(t *testing.T, r *assocReader) {
			r.Submit(key)
			wantDesired(t, latestResult(t, r), 1, srcAssoc, 0, false, "", assocLines...)
			wantTimes(t, "扫描", e.mem.scanTimes(), secs(0))
		})
	})
}

// 链核对通过但关联表里只有另一键条目（设计 §5）：在线、偏移 0，不读另一键的歌词，扫描 0 次，日程用完不上报。
func TestAssocChainNoMatchingEntryStaysOnline(t *testing.T) {
	reports := stubAssocReports(t)
	e := recordEnv(assocItem{song: idURL(100), lyric: lyrB, byUser: true, offset: 500})
	e.mem.play("百", idURL(100), "003A")
	e.mem.setChainURL(midURL("003A"))
	runAssocReader(t, e, func(t *testing.T, r *assocReader) {
		r.Submit(songKey{gen: 1, songID: 100, songMid: "003A", name: "百"})
		wantDesired(t, latestResult(t, r), 1, srcOnline, 0, false, "")
		sleepUntil(e, time.Minute)
		noAssocResult(t, r)
		wantTimes(t, "扫描", e.mem.scanTimes(), nil)
		wantTimes(t, "读链", e.mem.chainReadTimes(), secs(0, 1, 2, 4, 8))
		wantTimes(t, "读另一键歌词", e.fs.readsOf(lyrB), nil)
	})
	if got := reports(); len(got) != 0 {
		t.Fatalf("链已核对通过（只是表里无对应键条目），不应上报 unresolved，实得 %+v", got)
	}
}

// 链读不出（指针为 0、链根不可读、悬空目标指针、串无 NUL，设计 §5）：当次退回扫描，结论同现行；未通过原因经 once 每首一条。
func TestAssocChainUnreadableFallsBackToScan(t *testing.T) {
	items := []assocItem{
		{song: midURL("003A"), lyric: lyrOK, byUser: true},
		{song: idURL(100), lyric: lyrB, byUser: true},
	}
	key := songKey{gen: 1, songID: 100, songMid: "003A", name: "百"}
	for _, c := range []struct {
		name   string
		config func(m *fakeMem)
		reason string
	}{
		{"指针为 0", func(m *fakeMem) { m.setChainZero() }, chainPtrZero.reason()},
		{"链根不可读", func(m *fakeMem) { m.setChainUnreadable() }, chainPtrErr.reason()},
		{"目标指针悬空", func(m *fakeMem) { m.setChainDangling() }, chainStrErr.reason()},
		{"串无 NUL", func(m *fakeMem) { m.setChainRaw(chainNoNULBytes(midURL("003A"))) }, chainStrErr.reason()},
	} {
		t.Run(c.name, func(t *testing.T) {
			logs := captureAssocLog(t)
			e := recordEnv(items...)
			e.mem.play("百", idURL(100), "003A")
			c.config(e.mem)
			runAssocReader(t, e, func(t *testing.T, r *assocReader) {
				r.Submit(key)
				wantDesired(t, latestResult(t, r), 1, srcAssoc, 0, false, "", assocLines2...)
				sleepUntil(e, time.Minute)
				noAssocResult(t, r)
				wantTimes(t, "读链", e.mem.chainReadTimes(), secs(0, 1, 2, 4, 8))
				wantTimes(t, "扫描", e.mem.scanTimes(), secs(0, 1, 2, 4, 8))
			})
			wantFail := fmt.Sprintf(i18n.T(chainFailedFmt), i18n.T(c.reason))
			if n := countLog(logs(), "+", wantFail); n != 1 {
				t.Fatalf("链未通过 Detail（%s）%d 条，want 1\n%s", wantFail, n, logs())
			}
		})
	}
}

// 换歌后链仍是上一首旧值（设计 §5）：第 0 秒核不上退回扫描认出 id 键；第 1 秒链改为本首 mid 键，改换为链网址，「复扫改换」Detail 1 条。
func TestAssocChainStalePrevSongThenUpdates(t *testing.T) {
	logs := captureAssocLog(t)
	e := recordEnv(
		assocItem{song: midURL("003A"), lyric: lyrOK, byUser: true},
		assocItem{song: idURL(100), lyric: lyrB, byUser: true},
	)
	e.mem.play("百", idURL(100), "003A")
	e.mem.setChainURL(idURL(999)) // 上一首旧值
	runAssocReader(t, e, func(t *testing.T, r *assocReader) {
		r.Submit(songKey{gen: 1, songID: 100, songMid: "003A", name: "百"})
		wantDesired(t, latestResult(t, r), 1, srcAssoc, 0, false, "", assocLines2...)
		sleepUntil(e, 500*time.Millisecond)
		e.mem.setChainURL(midURL("003A"))
		sleepUntil(e, time.Second)
		wantDesired(t, latestResult(t, r), 1, srcAssoc, 0, false, "", assocLines...)
		sleepUntil(e, time.Minute)
		noAssocResult(t, r)
		wantTimes(t, "扫描", e.mem.scanTimes(), secs(0))
		wantTimes(t, "读链", e.mem.chainReadTimes(), secs(0, 1, 2, 4, 8))
	})
	wantSwap := fmt.Sprintf(i18n.T(rescanSwapFmt), idURL(100), midURL("003A"))
	if n := countLog(logs(), "+", wantSwap); n != 1 {
		t.Fatalf("复扫改换 Detail %d 条，want 1\n%s", n, logs())
	}
	wantMismatch := fmt.Sprintf(i18n.T(chainFailedFmt), i18n.T(chainMismatch.reason()))
	if n := countLog(logs(), "+", wantMismatch); n != 1 {
		t.Fatalf("核不上 Detail %d 条，want 1\n%s", n, logs())
	}
}

// 核不了的补读与两个反例（设计 §5）：
//   - 只知 songID、链为 mid 键 → 第 0 秒扫描，第 0.5 秒交来匹配 songMid 触发补读并通过（计入 6 次上限、不占日程）。
//   - 反例 1：交来不匹配 songMid → 补读得核不上，退回扫描照现行。
//   - 反例 2：最近一次读链不是核不了（如指针为 0）时补上编号不另补读。
func TestAssocChainPendingRereadsOnIDFill(t *testing.T) {
	items := []assocItem{
		{song: idURL(100), lyric: lyrB, offset: 300},
		{song: midURL("MidA"), lyric: lyrOK, byUser: true},
	}
	baseKey := songKey{gen: 1, songID: 100, name: "百"}

	t.Run("补上匹配 songMid 触发补读并通过", func(t *testing.T) {
		stubAssocReports(t)
		e := recordEnv(items...)
		e.mem.setPlaying(fakeAlbum, fakeSinger, "百") // 内存无记录，确保扫描为 RecordNotFound，补读确由 lastChain==chainPending 触发
		e.mem.setChainURL(midURL("MidA"))
		runAssocReader(t, e, func(t *testing.T, r *assocReader) {
			r.Submit(baseKey)
			wantDesired(t, latestResult(t, r), 1, srcOnline, 0, false, "")
			sleepUntil(e, 500*time.Millisecond)
			noAssocResult(t, r)
			r.Submit(withDetail(baseKey, gotMidA))
			wantDesired(t, latestResult(t, r), 1, srcAssoc, 0, false, "", assocLines...)
			sleepUntil(e, time.Minute)
			noAssocResult(t, r)
			wantTimes(t, "读链", e.mem.chainReadTimes(), secs(0, 0.5, 1, 2, 4, 8))
			wantTimes(t, "扫描", e.mem.scanTimes(), secs(0))
		})
	})

	t.Run("反例：交来不匹配 songMid 补读核不上", func(t *testing.T) {
		logs := captureAssocLog(t)
		stubAssocReports(t)
		e := recordEnv(items...)
		e.mem.play("百", midURL("MidA"), "MidA")
		e.mem.setChainURL(midURL("MidA"))
		runAssocReader(t, e, func(t *testing.T, r *assocReader) {
			r.Submit(baseKey)
			wantDesired(t, latestResult(t, r), 1, srcOnline, 0, false, "")
			sleepUntil(e, 500*time.Millisecond)
			r.Submit(withDetail(baseKey, songDetail{state: detailGot, songMid: "MidX"}))
			wantDesired(t, latestResult(t, r), 1, srcOnline, 0, false, "")
			sleepUntil(e, time.Minute)
			noAssocResult(t, r)
			wantTimes(t, "读链", e.mem.chainReadTimes(), secs(0, 0.5, 1, 2, 4, 8))
			wantTimes(t, "扫描", e.mem.scanTimes(), secs(0, 0.5, 1, 2, 4, 8))
			wantTimes(t, "读 MidA 歌词", e.fs.readsOf(lyrOK), nil)
		})
		wantMismatch := fmt.Sprintf(i18n.T(chainFailedFmt), i18n.T(chainMismatch.reason()))
		if n := countLog(logs(), "+", wantMismatch); n != 1 {
			t.Fatalf("不匹配 songMid 补读后核不上 Detail %d 条，want 1\n%s", n, logs())
		}
	})

	t.Run("反例：lastChain 为指针为 0 时补编号不另补读", func(t *testing.T) {
		stubAssocReports(t)
		e := recordEnv(items...)
		e.mem.setPlaying(fakeAlbum, fakeSinger, "百") // 扫描得 RecordNotFound，非 RecordPending
		e.mem.setChainZero()
		runAssocReader(t, e, func(t *testing.T, r *assocReader) {
			r.Submit(baseKey)
			wantDesired(t, latestResult(t, r), 1, srcOnline, 0, false, "")
			sleepUntil(e, 500*time.Millisecond)
			r.Submit(withDetail(baseKey, gotMidA))
			wantDesired(t, latestResult(t, r), 1, srcOnline, 0, false, "")
			sleepUntil(e, time.Minute)
			wantTimes(t, "读链", e.mem.chainReadTimes(), secs(0, 1, 2, 4, 8))
			wantTimes(t, "扫描", e.mem.scanTimes(), secs(0, 1, 2, 4, 8))
		})
	})

	for _, c := range []struct {
		name         string
		singer, song string
	}{
		{"核不了后读前缀失败仍记 lastChain 并触发补读", "", "百"},
		{"核不了后歌名不符仍记 lastChain 并触发补读", fakeSinger, "别的歌"},
	} {
		t.Run(c.name, func(t *testing.T) {
			stubAssocReports(t)
			e := recordEnv(items...)
			e.mem.setPlaying(fakeAlbum, c.singer, c.song)
			e.mem.setChainURL(midURL("MidA"))
			runAssocReader(t, e, func(t *testing.T, r *assocReader) {
				r.Submit(baseKey)
				wantDesired(t, latestResult(t, r), 1, srcOnline, 0, false, "")
				sleepUntil(e, 500*time.Millisecond)
				noAssocResult(t, r)
				r.Submit(withDetail(baseKey, gotMidA))
				wantDesired(t, latestResult(t, r), 1, srcAssoc, 0, false, "", assocLines...)
				sleepUntil(e, time.Minute)
				wantTimes(t, "读链", e.mem.chainReadTimes(), secs(0, 0.5, 1, 2, 4, 8))
				wantTimes(t, "扫描", e.mem.scanTimes(), nil)
			})
		})
	}
}

// 第 9 秒日程用完后补上编号（设计 §5）：仍触发第 6 次补读并经链认出；不重复上报 unresolved。
func TestAssocChainPendingRereadsAfterScheduleExhausted(t *testing.T) {
	reports := stubAssocReports(t)
	e := recordEnv(
		assocItem{song: idURL(100), lyric: lyrB, offset: 300},
		assocItem{song: midURL("MidA"), lyric: lyrOK, byUser: true},
	)
	e.mem.setPlaying(fakeAlbum, fakeSinger, "百") // 扫描为 RecordNotFound，排除扫描 RecordPending 触发补读
	e.mem.setChainURL(midURL("MidA"))
	key := songKey{gen: 1, songID: 100, name: "百"}
	runAssocReader(t, e, func(t *testing.T, r *assocReader) {
		r.Submit(key)
		wantDesired(t, latestResult(t, r), 1, srcOnline, 0, false, "")
		sleepUntil(e, 9*time.Second)
		noAssocResult(t, r)
		wantTimes(t, "日程用完时读链", e.mem.chainReadTimes(), secs(0, 1, 2, 4, 8))
		wantTimes(t, "日程用完时扫描", e.mem.scanTimes(), secs(0, 1, 2, 4, 8))

		r.Submit(withDetail(key, gotMidA))
		wantDesired(t, latestResult(t, r), 1, srcAssoc, 0, false, "", assocLines...)
		sleepUntil(e, time.Minute)
		noAssocResult(t, r)
		wantTimes(t, "补读后读链", e.mem.chainReadTimes(), secs(0, 1, 2, 4, 8, 9))
		wantTimes(t, "补读后扫描", e.mem.scanTimes(), secs(0, 1, 2, 4, 8))
	})
	got := reports()
	if len(got) != 1 || got[0].key != "qqmusic.song_record_unresolved" || got[0].extra["chain"] != chainPending.reportCode() {
		t.Fatalf("上报 %+v，want 日程用完上报 1 次且 extra[chain]=%q", got, chainPending.reportCode())
	}
}

// 链认出后变为读不出/核不上/核不了，退回扫描得找不到/不完整/待换算/前缀读不出（设计 §5）：保持链结论，不发新结果，不上报。
func TestAssocChainFoundKeepsOnTransientFallbackScan(t *testing.T) {
	items := []assocItem{
		{song: idURL(100), lyric: lyrOK, byUser: true},
		{song: midURL("003Other"), lyric: lyrB, byUser: true},
	}
	for _, c := range []struct {
		name           string
		change, revert func(e *readerEnv)
		scans          []time.Duration
	}{
		{
			"链指针为 0 + 扫描找不到",
			func(e *readerEnv) { e.mem.setChainZero(); e.mem.clearRecords() },
			func(e *readerEnv) { e.mem.setChainURL(idURL(100)) },
			secs(1, 2),
		},
		{
			"链根不可读 + 扫描不完整",
			func(e *readerEnv) {
				e.mem.setChainUnreadable()
				e.mem.setHooks(nil, func(addr uintptr, _ int) int {
					if addr == fakeRecordBase {
						return 0
					}
					return -1
				})
			},
			func(e *readerEnv) { e.mem.setHooks(nil, nil); e.mem.setChainURL(idURL(100)) },
			secs(1, 2),
		},
		{
			"链核不了 + 扫描待换算",
			func(e *readerEnv) {
				e.mem.setChainURL(midURL("003Other"))
				e.mem.clearRecords()
				e.mem.putRecord(fakeAlbum, fakeSinger, "百", midURL("003Other"), "003Other")
			},
			func(e *readerEnv) { e.mem.setChainURL(idURL(100)) },
			secs(1, 2),
		},
		{
			"链核不上 + 扫描读不出前缀",
			func(e *readerEnv) {
				e.mem.setChainURL(idURL(999))
				e.mem.setPlaying(fakeAlbum, "", "百")
			},
			func(e *readerEnv) {
				e.mem.setPlaying(fakeAlbum, fakeSinger, "百")
				e.mem.setChainURL(idURL(100))
			},
			nil,
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			reports := stubAssocReports(t)
			e := recordEnv(items...)
			e.mem.setPlaying(fakeAlbum, fakeSinger, "百")
			e.mem.setChainURL(idURL(100))
			runAssocReader(t, e, func(t *testing.T, r *assocReader) {
				r.Submit(songKey{gen: 1, songID: 100, name: "百"})
				wantDesired(t, latestResult(t, r), 1, srcAssoc, 0, false, "", assocLines...)
				sleepUntil(e, 500*time.Millisecond)
				c.change(e)
				for _, at := range secs(1, 2) {
					sleepUntil(e, at)
					noAssocResult(t, r)
				}
				sleepUntil(e, 3500*time.Millisecond)
				c.revert(e)
				sleepUntil(e, time.Minute)
				noAssocResult(t, r)
				wantTimes(t, "扫描", e.mem.scanTimes(), c.scans)
				wantTimes(t, "读链", e.mem.chainReadTimes(), secs(0, 1, 2, 4, 8))
				wantTimes(t, "读 A", e.fs.readsOf(lyrOK), secs(0))
				wantTimes(t, "读 B", e.fs.readsOf(lyrB), nil)
			})
			if got := reports(); len(got) != 0 {
				t.Fatalf("本代次保持链结论，不应上报，实得 %+v", got)
			}
		})
	}
}

// 链认出后被退回扫描改换、随后链恢复再改回（设计 §5）：
// 第 0 秒链认出 mid 键（0 扫）；第 0.5 秒链置 0 且内存仅 id 键记录 → 第 1 秒扫 1 次改推 id 键（改换 Detail 1 条）；
// 第 1.5 秒链恢复 mid 键 → 第 2 秒读链改回 mid 键（仍共 1 扫，改换 Detail 共 2 条）。
func TestAssocChainFoundOverriddenByScanThenRestored(t *testing.T) {
	logs := captureAssocLog(t)
	reports := stubAssocReports(t)
	e := recordEnv(
		assocItem{song: midURL("003A"), lyric: lyrOK, byUser: true},
		assocItem{song: idURL(100), lyric: lyrB, byUser: true},
	)
	e.mem.play("百", idURL(100), "003A")
	e.mem.setChainURL(midURL("003A"))
	runAssocReader(t, e, func(t *testing.T, r *assocReader) {
		r.Submit(songKey{gen: 1, songID: 100, songMid: "003A", name: "百"})
		wantDesired(t, latestResult(t, r), 1, srcAssoc, 0, false, "", assocLines...)
		wantTimes(t, "第 0 秒扫描", e.mem.scanTimes(), nil)

		sleepUntil(e, 500*time.Millisecond)
		e.mem.setChainZero()
		sleepUntil(e, time.Second)
		wantDesired(t, latestResult(t, r), 1, srcAssoc, 0, false, "", assocLines2...)
		wantTimes(t, "第 1 秒扫描", e.mem.scanTimes(), secs(1))

		sleepUntil(e, 1500*time.Millisecond)
		e.mem.setChainURL(midURL("003A"))
		sleepUntil(e, 2*time.Second)
		wantDesired(t, latestResult(t, r), 1, srcAssoc, 0, false, "", assocLines...)

		sleepUntil(e, time.Minute)
		noAssocResult(t, r)
		wantTimes(t, "全程扫描", e.mem.scanTimes(), secs(1))
		wantTimes(t, "全程读链", e.mem.chainReadTimes(), secs(0, 1, 2, 4, 8))
	})
	swap1 := fmt.Sprintf(i18n.T(rescanSwapFmt), midURL("003A"), idURL(100))
	swap2 := fmt.Sprintf(i18n.T(rescanSwapFmt), idURL(100), midURL("003A"))
	if n := countLog(logs(), "+", swap1); n != 1 {
		t.Fatalf("改换为 id 键的 Detail %d 条，want 1\n%s", n, logs())
	}
	if n := countLog(logs(), "+", swap2); n != 1 {
		t.Fatalf("恢复为 mid 键的 Detail %d 条，want 1\n%s", n, logs())
	}
	if got := reports(); len(got) != 0 {
		t.Fatalf("日程结束为认出，不应上报，实得 %+v", got)
	}
}

// 链认出后链置 0、扫描判不唯一（两种 id 键网址）→ 作废回在线偏移 0；下次链恢复即改回（设计 §5）。
func TestAssocChainFoundVoidedByAmbiguousScanThenRestored(t *testing.T) {
	logs := captureAssocLog(t)
	reports := stubAssocReports(t)
	const altIDURL = "http://stream4.qqmusic.qq.com/100.wma"
	e := recordEnv(
		assocItem{song: midURL("003A"), lyric: lyrOK, byUser: true},
		assocItem{song: idURL(100), lyric: lyrB, byUser: true},
	)
	e.mem.play("百", idURL(100), "003A")
	e.mem.putRecord(fakeAlbum, fakeSinger, "百", altIDURL, "003A")
	e.mem.setChainURL(midURL("003A"))
	runAssocReader(t, e, func(t *testing.T, r *assocReader) {
		r.Submit(songKey{gen: 1, songID: 100, songMid: "003A", name: "百"})
		wantDesired(t, latestResult(t, r), 1, srcAssoc, 0, false, "", assocLines...)

		sleepUntil(e, 500*time.Millisecond)
		e.mem.setChainZero()
		sleepUntil(e, time.Second)
		wantDesired(t, latestResult(t, r), 1, srcOnline, 0, false, "")

		sleepUntil(e, 1500*time.Millisecond)
		e.mem.setChainURL(midURL("003A"))
		sleepUntil(e, 2*time.Second)
		wantDesired(t, latestResult(t, r), 1, srcAssoc, 0, false, "", assocLines...)

		sleepUntil(e, time.Minute)
		noAssocResult(t, r)
		wantTimes(t, "扫描", e.mem.scanTimes(), secs(1))
		wantTimes(t, "读链", e.mem.chainReadTimes(), secs(0, 1, 2, 4, 8))
	})
	wantVoid := fmt.Sprintf(i18n.T(rescanSwapFmt), midURL("003A"), i18n.T(assoc.RecordAmbiguous.String()))
	if n := countLog(logs(), "+", wantVoid); n != 1 {
		t.Fatalf("复扫作废 Detail %d 条，want 1\n%s", n, logs())
	}
	if got := reports(); len(got) != 0 {
		t.Fatalf("日程结束为认出，不应上报，实得 %+v", got)
	}
}

// 只读链版本（22.52）链认出之后链读不出（设计 §5）：扫描 0 次，保持链结论，不发新结果、不上报。
func TestAssocChainOnlyVersionKeepsFoundOnFailure(t *testing.T) {
	for _, c := range []struct {
		name string
		fail func(m *fakeMem)
	}{
		{"链根不可读", func(m *fakeMem) { m.setChainUnreadable() }},
		{"指针为 0", func(m *fakeMem) { m.setChainZero() }},
	} {
		t.Run(c.name, func(t *testing.T) {
			reports := stubAssocReports(t)
			e := recordEnv(assocItem{song: midURL("003A"), lyric: lyrOK, byUser: true})
			e.qqVersion = "22.52.0.0"
			e.mem.useVersion("22.52")
			e.mem.setChainURL(midURL("003A"))
			runAssocReader(t, e, func(t *testing.T, r *assocReader) {
				r.Submit(songKey{gen: 1, songID: 100, songMid: "003A", name: "百"})
				wantDesired(t, latestResult(t, r), 1, srcAssoc, 0, false, "", assocLines...)
				sleepUntil(e, 500*time.Millisecond)
				c.fail(e.mem)
				sleepUntil(e, time.Minute)
				noAssocResult(t, r)
				wantTimes(t, "扫描", e.mem.scanTimes(), nil)
				wantTimes(t, "读链", e.mem.chainReadTimes(), secs(0, 1, 2, 4, 8))
			})
			if got := reports(); len(got) != 0 {
				t.Fatalf("只读链版本保持链结论不应上报，实得 %+v", got)
			}
		})
	}
}

// 链认出 U1 后改为同首合格 U2（设计 §5）：改换为 U2、「复扫改换」Detail 1 条、扫描 0 次。
func TestAssocChainSwitchesBetweenTwoValidURLs(t *testing.T) {
	logs := captureAssocLog(t)
	e := recordEnv(
		assocItem{song: midURL("003A"), lyric: lyrOK, byUser: true},
		assocItem{song: idURL(100), lyric: lyrB, byUser: true},
	)
	e.mem.setChainURL(midURL("003A"))
	runAssocReader(t, e, func(t *testing.T, r *assocReader) {
		r.Submit(songKey{gen: 1, songID: 100, songMid: "003A", name: "百"})
		wantDesired(t, latestResult(t, r), 1, srcAssoc, 0, false, "", assocLines...)
		sleepUntil(e, 500*time.Millisecond)
		e.mem.setChainURL(idURL(100))
		sleepUntil(e, time.Second)
		wantDesired(t, latestResult(t, r), 1, srcAssoc, 0, false, "", assocLines2...)
		sleepUntil(e, time.Minute)
		noAssocResult(t, r)
		wantTimes(t, "扫描", e.mem.scanTimes(), nil)
		wantTimes(t, "读链", e.mem.chainReadTimes(), secs(0, 1, 2, 4, 8))
	})
	wantSwap := fmt.Sprintf(i18n.T(rescanSwapFmt), midURL("003A"), idURL(100))
	if n := countLog(logs(), "+", wantSwap); n != 1 {
		t.Fatalf("改换 Detail %d 条，want 1\n%s", n, logs())
	}
}

// 只读链版本 21.81 与 22.52（设计 §5）：
//   - 链通过即关联且 0 扫、不上报；
//   - 链不通过 0 扫、在线偏移 0、日程用完上报 qqmusic.song_record_unresolved 带对应 extra["chain"]；
//   - 另核未开链版本扫不到记录日程用完上报时 extra["chain"] == "none"。
func TestAssocChainOnlyVersions(t *testing.T) {
	items := []assocItem{
		{song: midURL("003A"), lyric: lyrOK, byUser: true},
		{song: idURL(100), lyric: lyrB, byUser: true},
	}
	key := songKey{gen: 1, songID: 100, songMid: "003A", name: "百"}

	for _, ver := range []string{"21.81", "22.52"} {
		t.Run(ver+"/链通过", func(t *testing.T) {
			reports := stubAssocReports(t)
			e := recordEnv(items...)
			e.qqVersion = ver + ".0.0"
			e.mem.useVersion(ver)
			e.mem.setChainURL(midURL("003A"))
			runAssocReader(t, e, func(t *testing.T, r *assocReader) {
				r.Submit(key)
				wantDesired(t, latestResult(t, r), 1, srcAssoc, 0, false, "", assocLines...)
				sleepUntil(e, time.Minute)
				noAssocResult(t, r)
				wantTimes(t, "扫描", e.mem.scanTimes(), nil)
				wantTimes(t, "读链", e.mem.chainReadTimes(), secs(0, 1, 2, 4, 8))
			})
			if got := reports(); len(got) != 0 {
				t.Fatalf("%s 链通过不应上报，实得 %+v", ver, got)
			}
		})

		for _, fc := range []struct {
			name     string
			config   func(m *fakeMem)
			wantCode string
		}{
			{"指针为0", func(m *fakeMem) { m.setChainZero() }, chainPtrZero.reportCode()},
			{"链根不可读", func(m *fakeMem) { m.setChainUnreadable() }, chainPtrErr.reportCode()},
			{"串读不出", func(m *fakeMem) { m.setChainDangling() }, chainStrErr.reportCode()},
			{"格式不合", func(m *fakeMem) { m.setChainURL("http://example.com/bad.mp3") }, chainMalformed.reportCode()},
			{"核不上", func(m *fakeMem) { m.setChainURL(idURL(999)) }, chainMismatch.reportCode()},
		} {
			t.Run(ver+"/链不通过/"+fc.name, func(t *testing.T) {
				reports := stubAssocReports(t)
				e := recordEnv(items...)
				e.qqVersion = ver + ".0.0"
				e.mem.useVersion(ver)
				e.mem.play("百", idURL(100), "003A") // 即使内存有记录也不得扫描
				fc.config(e.mem)
				runAssocReader(t, e, func(t *testing.T, r *assocReader) {
					r.Submit(key)
					wantDesired(t, latestResult(t, r), 1, srcOnline, 0, false, "")
					sleepUntil(e, time.Minute)
					noAssocResult(t, r)
					wantTimes(t, "扫描", e.mem.scanTimes(), nil)
					wantTimes(t, "读链", e.mem.chainReadTimes(), secs(0, 1, 2, 4, 8))
					wantTimes(t, "读歌词", e.fs.readsOf(lyrB), nil)
				})
				got := reports()
				if len(got) != 1 || got[0].key != "qqmusic.song_record_unresolved" ||
					got[0].tags["qqmusic.version"] != ver+".0.0" ||
					got[0].extra["verdict"] != assoc.RecordNone.String() ||
					got[0].extra["chain"] != fc.wantCode {
					t.Fatalf("%s/%s 上报 %+v，want unresolved 且 verdict=%q chain=%q",
						ver, fc.name, got, assoc.RecordNone.String(), fc.wantCode)
				}
			})
		}
	}

	t.Run("未开链上报 chain=none", func(t *testing.T) {
		reports := stubAssocReports(t)
		e := recordEnv(assocItem{song: idURL(100), lyric: lyrOK, byUser: true})
		e.mem.setPlaying(fakeAlbum, fakeSinger, "百")
		runAssocReader(t, e, func(t *testing.T, r *assocReader) {
			r.Submit(songKey{gen: 1, songID: 100, name: "百"})
			wantDesired(t, latestResult(t, r), 1, srcOnline, 0, false, "")
			sleepUntil(e, time.Minute)
			wantTimes(t, "扫描", e.mem.scanTimes(), secs(0, 1, 2, 4, 8))
			if n := e.mem.chainReads(); n != 0 {
				t.Fatalf("未开链读链 %d 次，want 0", n)
			}
		})
		got := reports()
		if len(got) != 1 || got[0].key != "qqmusic.song_record_unresolved" || got[0].extra["chain"] != chainNone.reportCode() {
			t.Fatalf("未开链上报 %+v，want extra[chain]=%q", got, chainNone.reportCode())
		}
	})
}

// 链认出后会话交来不同 songID（设计 §5）：作废并按新编号补读链。
func TestAssocChainActiveIDReplacedVoidsAndRereads(t *testing.T) {
	items := []assocItem{
		{song: idURL(100), lyric: lyrOK, byUser: true},
		{song: idURL(200), lyric: lyrB, byUser: true},
	}
	baseKey := songKey{gen: 1, songMid: "MidA", name: "百", detail: failedDetail}

	t.Run("新编号补读链认出新条目", func(t *testing.T) {
		stubAssocReports(t)
		e := recordEnv(items...)
		e.byMid.set("MidA", 100)
		e.mem.setChainURL(idURL(100))
		runAssocReader(t, e, func(t *testing.T, r *assocReader) {
			r.Submit(baseKey)
			wantDesired(t, latestResult(t, r), 1, srcAssoc, 0, false, "", assocLines...)
			sleepUntil(e, 9*time.Second)
			noAssocResult(t, r)
			wantTimes(t, "前 5 次读链", e.mem.chainReadTimes(), secs(0, 1, 2, 4, 8))

			e.mem.setChainURL(idURL(200))
			r.Submit(withDetail(baseKey, songDetail{state: detailGot, songID: 200}))
			wantDesired(t, latestResult(t, r), 1, srcAssoc, 0, false, "", assocLines2...)
			sleepUntil(e, time.Minute)
			noAssocResult(t, r)
			wantTimes(t, "补读后读链", e.mem.chainReadTimes(), secs(0, 1, 2, 4, 8, 9))
			wantTimes(t, "扫描", e.mem.scanTimes(), nil)
		})
	})

	t.Run("链仍为旧 id 时作废并退回在线", func(t *testing.T) {
		stubAssocReports(t)
		e := recordEnv(items...)
		e.mem.useVersion("22.52")
		e.byMid.set("MidA", 100)
		e.mem.setChainURL(idURL(100))
		runAssocReader(t, e, func(t *testing.T, r *assocReader) {
			r.Submit(baseKey)
			wantDesired(t, latestResult(t, r), 1, srcAssoc, 0, false, "", assocLines...)
			sleepUntil(e, 9*time.Second)
			noAssocResult(t, r)

			r.Submit(withDetail(baseKey, songDetail{state: detailGot, songID: 200}))
			wantDesired(t, latestResult(t, r), 1, srcOnline, 0, false, "")
			sleepUntil(e, time.Minute)
			noAssocResult(t, r)
			wantTimes(t, "读链", e.mem.chainReadTimes(), secs(0, 1, 2, 4, 8, 9))
			wantTimes(t, "扫描", e.mem.scanTimes(), nil)
		})
	})

	t.Run("作废旧结论时同步清空 lastChain", func(t *testing.T) {
		m := &fakeMem{}
		m.useVersion("22.52")
		t0 := time.Unix(1_700_000_000, 0)
		w := &assocWorker{
			ctx: context.Background(),
			d:   assocDeps{record: m.source(), now: func() time.Time { return t0 }},
			cur: songKey{gen: 1, songID: 200, songMid: "MidA", name: "百"}, hasSong: true,
			rec: recordState{
				base:      t0,
				step:      len(localAttemptAt),
				reads:     recordReadsMax,
				conc:      assoc.RecordConclusion{Verdict: assoc.RecordFound, URL: idURL(100)},
				lastChain: chainFound,
			},
		}
		w.idsUpdated(100, "MidA", t0.Add(9*time.Second))
		if w.rec.conc.Verdict != assoc.RecordNone || w.rec.lastChain != chainNone {
			t.Fatalf("替换在用 songID 后 conc=%+v lastChain=%v，want 清零", w.rec.conc, w.rec.lastChain)
		}
	})
}

// 代次变化清空读链状态（设计 §5）：换歌与重开都新起一轮先读链；上一代次末尾为 chainPending 不使新代次补编号时误补读。
func TestAssocChainGenerationReset(t *testing.T) {
	items := []assocItem{
		{song: idURL(100), lyric: lyrOK, byUser: true},
		{song: midURL("MidA"), lyric: lyrB, byUser: true},
		{song: idURL(200), lyric: lyrB, byUser: true},
	}

	t.Run("换歌与重开重起一轮读链且不沿用上一代次 chainPending", func(t *testing.T) {
		stubAssocReports(t)
		e := recordEnv(items...)
		e.mem.useVersion("22.52")
		e.mem.setChainURL(midURL("MidA")) // 只知 songID=100 时为 chainPending
		runAssocReader(t, e, func(t *testing.T, r *assocReader) {
			// gen 1：第 0 秒读链得 chainPending
			r.Submit(songKey{gen: 1, songID: 100, name: "百"})
			wantDesired(t, latestResult(t, r), 1, srcOnline, 0, false, "")
			wantTimes(t, "gen1 读链", e.mem.chainReadTimes(), secs(0))

			// 第 0.5 秒重开（reopen 1）：链改为指针为 0，新代次重读链得 chainPtrZero；第 0.8 秒补 songMid 不因旧代次 chainPending 误补读
			sleepUntil(e, 500*time.Millisecond)
			e.mem.setChainZero()
			kReopen := songKey{gen: 1, reopen: 1, songID: 100, name: "百"}
			r.Submit(kReopen)
			if got := latestResult(t, r); got.reopen != 1 {
				t.Fatalf("重开结果 reopen %d，want 1", got.reopen)
			} else {
				wantDesired(t, got, 1, srcOnline, 0, false, "")
			}
			sleepUntil(e, 800*time.Millisecond)
			r.Submit(withDetail(kReopen, gotMidA))
			wantDesired(t, latestResult(t, r), 1, srcOnline, 0, false, "")
			// 0.8s 不应有补读
			wantTimes(t, "reopen 补编号后读链", e.mem.chainReadTimes(), secs(0, 0.5))

			// 第 1.2 秒换歌（gen 2）：先让链为 idURL(200)，应立刻新起一轮经链认出
			sleepUntil(e, 1200*time.Millisecond)
			e.mem.setChainURL(idURL(200))
			r.Submit(songKey{gen: 2, songID: 200, name: "二百"})
			wantDesired(t, latestResult(t, r), 2, srcAssoc, 0, false, "", assocLines2...)
			sleepUntil(e, time.Minute)
			wantTimes(t, "扫描", e.mem.scanTimes(), nil)
			wantTimes(t, "全程读链", e.mem.chainReadTimes(), secs(0, 0.5, 1.2, 2.2, 3.2, 5.2, 9.2))
		})
	})

	for _, c := range []struct {
		name string
		next songKey
	}{
		{"换歌清空 lastChain", songKey{gen: 2, songID: 100, songMid: "MidA", name: "二百"}},
		{"重开清空 lastChain", songKey{gen: 1, reopen: 1, songID: 100, songMid: "MidA", name: "百"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			m := &fakeMem{}
			m.useVersion("22.52")
			t0 := time.Unix(1_700_000_000, 0)
			w := &assocWorker{
				r:   &assocReader{results: make(chan assocResult, 1)},
				ctx: context.Background(),
				d:   assocDeps{record: m.source(), now: func() time.Time { return t0 }},
				cur: songKey{gen: 1, songID: 100, name: "百"}, hasSong: true, // tableOK=false 使 evaluate 不读链，直检 onSong 清零
				rec: recordState{base: t0, step: 1, reads: 1, lastChain: chainPending},
			}
			w.onSong(c.next)
			if w.rec.lastChain != chainNone || !w.rec.rereadAt.IsZero() {
				t.Fatalf("%s：lastChain=%v rereadAt=%v，want chainNone 与零值", c.name, w.rec.lastChain, w.rec.rereadAt)
			}
		})
	}
}

// 本地文件已认定时不读链（设计 §5）：chainReads() == 0、扫描 0 次；对照：本地文件未被 QQ 打开时照常读链认出在线关联。
func TestAssocChainSkippedWhenLocalIdentified(t *testing.T) {
	t.Run("本地文件已认定不读链", func(t *testing.T) {
		e := widEnv(widItemA, widItemF)
		e.mem.setChainURL(midURL(widMid))
		e.rm.fn = openBy([]string{widF}, testQQPID)
		runAssocReader(t, e, func(t *testing.T, r *assocReader) {
			r.Submit(songKey{gen: 1, songID: widID, songMid: widMid, name: widMatch})
			wantDesired(t, latestResult(t, r), 1, srcLocal, -1000, false, widF, widLines...)
			sleepUntil(e, 30*time.Second)
			noAssocResult(t, r)
			if n := e.mem.chainReads(); n != 0 {
				t.Fatalf("本地文件已认定时读链 %d 次，want 0", n)
			}
			wantTimes(t, "扫描", e.mem.scanTimes(), nil)
		})
	})

	t.Run("对照：本地文件未打开时照常读链", func(t *testing.T) {
		e := widEnv(widItemA, widItemF)
		e.mem.setChainURL(midURL(widMid))
		runAssocReader(t, e, func(t *testing.T, r *assocReader) {
			r.Submit(songKey{gen: 1, songID: widID, songMid: widMid, name: widMatch})
			wantDesired(t, latestResult(t, r), 1, srcAssoc, 300, false, "", assocLines...)
			if n := e.mem.chainReads(); n != 1 {
				t.Fatalf("本地文件未打开时读链 %d 次，want 1", n)
			}
			wantTimes(t, "扫描", e.mem.scanTimes(), nil)
		})
	})
}

// 链通过不发 scan_perf_sample（qq_song_record），退回扫描照发，只读链版本链不通过也不发（设计 §5）。
func TestAssocChainDoesNotEmitScanPerfSample(t *testing.T) {
	countScanPerf := func(evs []qqRUMEvent) int {
		n := 0
		for _, ev := range evs {
			if ev.Event == "scan_perf_sample" && ev.Props["scan_kind"] == "qq_song_record" {
				n++
			}
		}
		return n
	}

	t.Run("链通过不发 scan_perf_sample", func(t *testing.T) {
		col := startQQRUMCollector(t)
		t.Cleanup(func() { rum.Shutdown(2 * time.Second) })
		e := recordEnv(assocItem{song: midURL("003A"), lyric: lyrOK, byUser: true})
		e.mem.play("百", midURL("003A"), "003A")
		e.mem.setChainURL(midURL("003A"))
		runAssocReader(t, e, func(t *testing.T, r *assocReader) {
			r.Submit(songKey{gen: 1, songID: 100, songMid: "003A", name: "百"})
			wantDesired(t, latestResult(t, r), 1, srcAssoc, 0, false, "", assocLines...)
			sleepUntil(e, time.Minute)
			wantTimes(t, "扫描", e.mem.scanTimes(), nil)
			wantTimes(t, "读链", e.mem.chainReadTimes(), secs(0, 1, 2, 4, 8))
		})
		_, evs := col.flushAndRead()
		if n := countScanPerf(evs); n != 0 {
			t.Fatalf("链通过发了 %d 条 qq_song_record scan_perf_sample，want 0", n)
		}
	})

	t.Run("链未通过退回扫描照发 scan_perf_sample", func(t *testing.T) {
		col := startQQRUMCollector(t)
		t.Cleanup(func() { rum.Shutdown(2 * time.Second) })
		e := recordEnv(assocItem{song: idURL(100), lyric: lyrOK, byUser: true})
		e.mem.play("百", idURL(100), "003A")
		e.mem.setChainZero()
		runAssocReader(t, e, func(t *testing.T, r *assocReader) {
			r.Submit(songKey{gen: 1, songID: 100, songMid: "003A", name: "百"})
			wantDesired(t, latestResult(t, r), 1, srcAssoc, 0, false, "", assocLines...)
			wantTimes(t, "扫描", e.mem.scanTimes(), secs(0))
		})
		_, evs := col.flushAndRead()
		if n := countScanPerf(evs); n != 1 {
			t.Fatalf("退回扫描 1 次，发了 %d 条 qq_song_record scan_perf_sample，want 1", n)
		}
	})

	t.Run("只读链版本链不通过不发 scan_perf_sample", func(t *testing.T) {
		col := startQQRUMCollector(t)
		t.Cleanup(func() { rum.Shutdown(2 * time.Second) })
		stubAssocReports(t)
		e := recordEnv(assocItem{song: idURL(100), lyric: lyrOK, byUser: true})
		e.mem.useVersion("22.52")
		e.mem.setChainZero()
		runAssocReader(t, e, func(t *testing.T, r *assocReader) {
			r.Submit(songKey{gen: 1, songID: 100, name: "百"})
			wantDesired(t, latestResult(t, r), 1, srcOnline, 0, false, "")
			sleepUntil(e, time.Minute)
			wantTimes(t, "扫描", e.mem.scanTimes(), nil)
			wantTimes(t, "读链", e.mem.chainReadTimes(), secs(0, 1, 2, 4, 8))
		})
		_, evs := col.flushAndRead()
		if n := countScanPerf(evs); n != 0 {
			t.Fatalf("只读链版本不扫描，发了 %d 条 qq_song_record scan_perf_sample，want 0", n)
		}
	})
}

// Review Focus 1：读链得核不了（chainPending）后退回扫描，而该次扫描因换歌或会话取消中止（readRecord 返回 ok == false）：
// 中止的那一次作废、不计次数、不读末块、不发旧代次结果，且不得写入 recordState.lastChain（设计 §4.4）。
func TestAssocChainAbortedScanDoesNotRecordLastChain(t *testing.T) {
	setup := func() (*readerEnv, *gate, func() []uintptr) {
		e := recordEnv(
			assocItem{song: idURL(100), lyric: lyrOK, byUser: true},
			assocItem{song: idURL(200), lyric: lyrB, byUser: true},
		)
		e.mem.play("百", idURL(100), "MidA")
		e.mem.setChainURL(midURL("MidA")) // 只知 songID=100 时读链得 chainPending，退回扫描
		g := &gate{}
		var mu sync.Mutex
		var addrs []uintptr
		e.mem.onRead = func(addr uintptr) {
			mu.Lock()
			addrs = append(addrs, addr)
			mu.Unlock()
			if addr == fakeRecordBase {
				g.wait()
			}
		}
		return e, g, func() []uintptr {
			synctest.Wait()
			mu.Lock()
			defer mu.Unlock()
			return slices.Clone(addrs)
		}
	}

	t.Run("换歌中止退回扫描", func(t *testing.T) {
		e, g, reads := setup()
		e.beforeStart = g.arm
		runAssocReader(t, e, func(t *testing.T, r *assocReader) {
			defer g.release()
			r.Submit(songKey{gen: 1, songID: 100, name: "百"})
			synctest.Wait()
			// 第 0 秒读链得 chainPending 后退回扫描并阻塞在 fakeRecordBase；此时换歌并让新歌直接由链认出
			e.mem.setChainURL(idURL(200))
			r.Submit(songKey{gen: 2, songID: 200, name: "二百"})
			g.release()
			wantDesired(t, latestResult(t, r), 2, srcAssoc, 0, false, "", assocLines2...)
			noAssocResult(t, r)
			if got := reads(); !slices.Equal(got, []uintptr{fakeRecordBase}) {
				t.Fatalf("读了 %#x，want 只读到记录区那一块、不读末块", got)
			}
			wantTimes(t, "读链", e.mem.chainReadTimes(), secs(0, 0))
			wantTimes(t, "扫描", e.mem.scanTimes(), secs(0))
		})
	})

	t.Run("会话取消中止退回扫描", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			e, g, reads := setup()
			g.arm()
			defer g.release()
			e.setT0(time.Now())
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			r, ok := startAssocReader(ctx, e.deps())
			if !ok {
				t.Fatal("startAssocReader 返回假")
			}
			synctest.Wait()
			r.Submit(songKey{gen: 1, songID: 100, name: "百"})
			synctest.Wait()
			cancel()
			g.release()
			synctest.Wait()
			noAssocResult(t, r)
			if got := reads(); !slices.Equal(got, []uintptr{fakeRecordBase}) {
				t.Fatalf("读了 %#x，want 只读到记录区那一块", got)
			}
			if n := e.mem.chainReads(); n != 1 {
				t.Fatalf("读链 %d 次，want 1", n)
			}
			if n := e.mem.closeCount(); n != 1 {
				t.Fatalf("句柄关闭 %d 次，want 1", n)
			}
		})
	})

	// 白盒直检：已完成一次读链得 chainPtrZero 后，下一次读链得 chainPending 并退回扫描、在扫描中途因取消或新写入中止：
	// readRecord 返回 ok == false，lastChain 保持 chainPtrZero（绝不写成 chainPending），reads 与 step 不变，且后续补编号不因中止那次误排补读。
	for _, abortBy := range []string{"新写入中止", "取消中止"} {
		t.Run("白盒/"+abortBy+"不写lastChain", func(t *testing.T) {
			stubAssocReports(t)
			m := &fakeMem{}
			m.setPlaying(fakeAlbum, fakeSinger, "百")
			m.setChainZero()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			r := &assocReader{wake: make(chan struct{}, 1), results: make(chan assocResult, 1)}
			t0 := time.Unix(1_700_000_000, 0)
			w := &assocWorker{
				r:   r,
				ctx: ctx,
				d:   assocDeps{record: m.source(), now: func() time.Time { return t0 }},
				cur: songKey{gen: 1, songID: 100, name: "百"}, hasSong: true, tableOK: true,
				rec: recordState{base: t0},
			}
			// 第 0 次正常完成：lastChain = chainPtrZero，reads = 1，step = 1
			if _, ok := w.readRecord(t0); !ok {
				t.Fatal("第 0 次 readRecord 不应中止")
			}
			if w.rec.lastChain != chainPtrZero || w.rec.reads != 1 || w.rec.step != 1 {
				t.Fatalf("第 0 次后 lastChain=%v reads=%d step=%d，want chainPtrZero / 1 / 1",
					w.rec.lastChain, w.rec.reads, w.rec.step)
			}
			// 改链为 mid 键（只知 songID 时得 chainPending），在扫描读到记录区时触发中止
			m.setChainURL(midURL("MidA"))
			m.setHooks(func(addr uintptr) {
				if addr != fakeRecordBase {
					return
				}
				if abortBy == "取消中止" {
					cancel()
				} else {
					r.Submit(songKey{gen: 1, songID: 100, name: "百", detail: gotMidA})
				}
			}, nil)
			t1 := t0.Add(time.Second)
			changed, ok := w.readRecord(t1)
			if changed || ok {
				t.Fatalf("%s：readRecord 返回 (%v, %v)，want (false, false)", abortBy, changed, ok)
			}
			if w.rec.lastChain != chainPtrZero {
				t.Fatalf("%s：lastChain 被改写为 %v，want 保持 chainPtrZero", abortBy, w.rec.lastChain)
			}
			if w.rec.reads != 1 || w.rec.step != 1 {
				t.Fatalf("%s：reads=%d step=%d，want 保持 1 / 1", abortBy, w.rec.reads, w.rec.step)
			}
			// 若中止那次错写了 chainPending，补上 songMid 后 idsUpdated 会误设 rereadAt
			w.cur.detail = gotMidA
			w.idsUpdated(100, "", t1)
			if !w.rec.rereadAt.IsZero() {
				t.Fatalf("%s：补上 songMid 后误排补读 rereadAt=%v，want 零值", abortBy, w.rec.rereadAt)
			}
		})
	}
}

// Review Focus 2：首读只知 songID、链为 mid 键（chainPending），退回扫描按 id 键优先认出了 id 键记录（Verdict == RecordFound），
// 随后补上 songMid：虽已是 RecordFound 而非 RecordPending，仍须因 lastChain == chainPending 排一次补读，读链通过后改换为
// mid 键歌词并打「复扫改换」Detail。
func TestAssocChainPendingFoundByScanThenSwitchesOnFill(t *testing.T) {
	logs := captureAssocLog(t)
	reports := stubAssocReports(t)
	e := recordEnv(
		assocItem{song: midURL("MidA"), lyric: lyrOK, byUser: true},
		assocItem{song: idURL(100), lyric: lyrB, byUser: true},
	)
	e.mem.play("百", midURL("MidA"), "MidA")
	e.mem.putRecord(fakeAlbum, fakeSinger, "百", idURL(100), "MidA")
	e.mem.setChainURL(midURL("MidA"))
	k := songKey{gen: 1, songID: 100, name: "百"}

	runAssocReader(t, e, func(t *testing.T, r *assocReader) {
		// 第 0 秒：读链 chainPending → 退回扫描按 id 键优先认出 idURL(100)（RecordFound）→ lyrB
		r.Submit(k)
		wantDesired(t, latestResult(t, r), 1, srcAssoc, 0, false, "", assocLines2...)
		wantTimes(t, "第 0 秒扫描", e.mem.scanTimes(), secs(0))
		wantTimes(t, "第 0 秒读链", e.mem.chainReadTimes(), secs(0))

		// 第 0.5 秒：补上 songMid → 虽已是 RecordFound，因 lastChain == chainPending 触发补读，读链改换为 midURL("MidA") → lyrOK
		sleepUntil(e, 500*time.Millisecond)
		noAssocResult(t, r)
		r.Submit(withDetail(k, gotMidA))
		wantDesired(t, latestResult(t, r), 1, srcAssoc, 0, false, "", assocLines...)

		sleepUntil(e, time.Minute)
		noAssocResult(t, r)
		wantTimes(t, "全程扫描", e.mem.scanTimes(), secs(0))
		wantTimes(t, "全程读链", e.mem.chainReadTimes(), secs(0, 0.5, 1, 2, 4, 8))
	})
	wantSwap := fmt.Sprintf(i18n.T(rescanSwapFmt), idURL(100), midURL("MidA"))
	if n := countLog(logs(), "+", wantSwap); n != 1 {
		t.Fatalf("补读后改换 Detail %d 条，want 1\n%s", n, logs())
	}
	if got := reports(); len(got) != 0 {
		t.Fatalf("已认出不应上报，实得 %+v", got)
	}
}

// Review Focus 3：单首多原因读链未通过与每首 4 条 Detail 额度（maxAssocDetails）：
//   - 同一未通过原因每首只打一条；
//   - 5 种不同未通过原因只打前 4 条、第 5 条受额度抑制；
//   - 额度用满后，链认出 Detail 与「复扫改换」Detail 不计额度，照常打出；
//   - 读链两条格式串与 6 种失败原因在中文环境下各有译文且互不相同。
func TestAssocChainDetailQuotaAndFoundExempt(t *testing.T) {
	items := []assocItem{
		{song: idURL(100), lyric: lyrB, byUser: true},
		{song: midURL("MidA"), lyric: lyrOK, byUser: true},
	}

	t.Run("同原因去重与第 5 种原因受额度抑制", func(t *testing.T) {
		logs := captureAssocLog(t)
		stubAssocReports(t)
		e := recordEnv(items...)
		e.mem.useVersion("22.52") // 只读链，确保额度全由读链未通过消耗
		e.mem.setChainZero()
		runAssocReader(t, e, func(t *testing.T, r *assocReader) {
			// gen 1：第 0、1、2、4、8 秒依次 5 种不同原因，前 4 种用满额度，第 5 种（mismatch）应被抑制
			r.Submit(songKey{gen: 1, songID: 100, songMid: "MidA", name: "百"})
			wantDesired(t, latestResult(t, r), 1, srcOnline, 0, false, "")
			sleepUntil(e, 500*time.Millisecond)
			e.mem.setChainUnreadable()
			sleepUntil(e, 1500*time.Millisecond)
			e.mem.setChainDangling()
			sleepUntil(e, 3500*time.Millisecond)
			e.mem.setChainURL("http://example.com/bad.mp3")
			sleepUntil(e, 7500*time.Millisecond)
			e.mem.setChainURL(idURL(999))
			sleepUntil(e, 10*time.Second)

			// gen 2：同一原因（null pointer）连续 5 次只打 1 条
			e.mem.setChainZero()
			r.Submit(songKey{gen: 2, songID: 100, songMid: "MidA", name: "二百"})
			wantDesired(t, latestResult(t, r), 2, srcOnline, 0, false, "")
			sleepUntil(e, 30*time.Second)
		})
		out := logs()
		for _, c := range []struct {
			st   chainStatus
			want int
		}{
			{chainPtrZero, 2}, // gen 1 1 条 + gen 2 1 条（gen 2 的 5 次去重为 1 条）
			{chainPtrErr, 1},
			{chainStrErr, 1},
			{chainMalformed, 1},
			{chainMismatch, 0}, // 第 5 种原因，gen 1 额度已满被抑制
		} {
			msg := fmt.Sprintf(i18n.T(chainFailedFmt), i18n.T(c.st.reason()))
			if n := countLog(out, "+", msg); n != c.want {
				t.Fatalf("原因 %s（%s）Detail %d 条，want %d\n%s", c.st.reportCode(), msg, n, c.want, out)
			}
		}
	})

	t.Run("额度用满后链认出与复扫改换照打", func(t *testing.T) {
		logs := captureAssocLog(t)
		stubAssocReports(t)
		e := recordEnv(items...)
		e.mem.useVersion("22.52")
		e.mem.setChainZero()
		k := songKey{gen: 1, songID: 100, name: "百"}
		runAssocReader(t, e, func(t *testing.T, r *assocReader) {
			// 第 0、1、2、4 秒 4 种不同原因用满每首 4 条 Detail 额度（第 4 秒为 chainPending）
			r.Submit(k)
			wantDesired(t, latestResult(t, r), 1, srcOnline, 0, false, "")
			sleepUntil(e, 500*time.Millisecond)
			e.mem.setChainUnreadable()
			sleepUntil(e, 1500*time.Millisecond)
			e.mem.setChainDangling()
			sleepUntil(e, 3500*time.Millisecond)
			e.mem.setChainURL(midURL("MidA")) // 只知 songID，第 4 秒得 chainPending（第 4 条，用满额度）
			sleepUntil(e, 4500*time.Millisecond)

			// 额度已满：补上 songMid 触发补读（4.5s）→ 链认出 midURL("MidA")（认出 Detail 不计额度，照打）
			r.Submit(withDetail(k, gotMidA))
			wantDesired(t, latestResult(t, r), 1, srcAssoc, 0, false, "", assocLines...)

			// 链改为同首另一合格网址 idURL(100) → 第 8 秒读链认出并改换（链认出与复扫改换均照打）
			sleepUntil(e, 6*time.Second)
			e.mem.setChainURL(idURL(100))
			sleepUntil(e, 8*time.Second)
			wantDesired(t, latestResult(t, r), 1, srcAssoc, 0, false, "", assocLines2...)
			sleepUntil(e, time.Minute)
		})
		out := logs()
		for _, st := range []chainStatus{chainPtrZero, chainPtrErr, chainStrErr, chainPending} {
			msg := fmt.Sprintf(i18n.T(chainFailedFmt), i18n.T(st.reason()))
			if n := countLog(out, "+", msg); n != 1 {
				t.Fatalf("用满额度前的 %s Detail %d 条，want 1\n%s", st.reportCode(), n, out)
			}
		}
		if n := countLog(out, "+", fmt.Sprintf(i18n.T(chainFoundFmt), midURL("MidA"))); n != 1 {
			t.Fatalf("额度满后链认出 midURL Detail %d 条，want 1\n%s", n, out)
		}
		if n := countLog(out, "+", fmt.Sprintf(i18n.T(chainFoundFmt), idURL(100))); n != 1 {
			t.Fatalf("额度满后链认出 idURL Detail %d 条，want 1\n%s", n, out)
		}
		if n := countLog(out, "+", fmt.Sprintf(i18n.T(rescanSwapFmt), midURL("MidA"), idURL(100))); n != 1 {
			t.Fatalf("额度满后复扫改换 Detail %d 条，want 1\n%s", n, out)
		}
	})

	t.Run("读链日志与 6 种失败原因中文译文完整", func(t *testing.T) {
		orig := i18n.Language()
		t.Cleanup(func() { i18n.SetLanguage(orig) })
		i18n.SetLanguage(i18n.Chinese)
		for _, fmtStr := range []string{chainFoundFmt, chainFailedFmt} {
			if zh := i18n.T(fmtStr); zh == fmtStr {
				t.Errorf("格式串 %q 缺少中文译文", fmtStr)
			}
		}
		seen := map[string]bool{}
		for _, st := range []chainStatus{chainPtrErr, chainPtrZero, chainStrErr, chainMalformed, chainMismatch, chainPending} {
			en := st.reason()
			zh := i18n.T(en)
			if en == "" || zh == en || seen[zh] {
				t.Errorf("读链原因 %d（%q）译作 %q：须有且互不相同的中文译文", st, en, zh)
			}
			seen[zh] = true
		}
	})
}

// Review Focus 4：只读链版本（21.81、22.52）在会话详情 detailFailed 且仅知一个编号时触发读取者兜底请求另一个编号，
// 补回后触发第三种补读并经链认出关联歌词（设计 §4.5 第 8 条）。
func TestAssocChainOnlyFallbackCompletesIDAndResolves(t *testing.T) {
	items := []assocItem{
		{song: idURL(100), lyric: lyrB, byUser: true},
		{song: midURL("MidA"), lyric: lyrOK, byUser: true},
	}

	for _, ver := range []string{"21.81", "22.52"} {
		t.Run(ver+"/仅知 songID 兜底补回 songMid 后补读认出", func(t *testing.T) {
			stubAssocReports(t)
			e := recordEnv(items...)
			e.qqVersion = ver + ".0.0"
			e.mem.useVersion(ver)
			e.mem.setChainURL(midURL("MidA"))
			runAssocReader(t, e, func(t *testing.T, r *assocReader) {
				r.Submit(songKey{gen: 1, songID: 100, name: "百", detail: failedDetail})
				wantDesired(t, latestResult(t, r), 1, srcOnline, 0, false, "")
				// 第 0、2 秒兜底失败，第 0、1、2、4 秒读链均 chainPending
				sleepUntil(e, 5*time.Second)
				noAssocResult(t, r)
				// 设好桩使第 6 秒（非日程时刻）兜底成功，补回 songMid 触发第三种补读并经链认出
				e.byID.set(100, "MidA")
				sleepUntil(e, 6*time.Second)
				wantDesired(t, latestResult(t, r), 1, srcAssoc, 0, false, "", assocLines...)
				sleepUntil(e, time.Minute)
				noAssocResult(t, r)
				wantTimes(t, "按 songID 兜底请求", e.byID.callTimes(), secs(0, 2, 6))
				wantTimes(t, "读链", e.mem.chainReadTimes(), secs(0, 1, 2, 4, 6, 8))
				wantTimes(t, "扫描", e.mem.scanTimes(), nil)
			})
		})

		t.Run(ver+"/仅知 songMid 兜底补回 songID 后补读认出", func(t *testing.T) {
			stubAssocReports(t)
			e := recordEnv(items...)
			e.qqVersion = ver + ".0.0"
			e.mem.useVersion(ver)
			e.mem.setChainURL(idURL(100))
			runAssocReader(t, e, func(t *testing.T, r *assocReader) {
				r.Submit(songKey{gen: 1, songMid: "MidA", name: "百", detail: failedDetail})
				wantDesired(t, latestResult(t, r), 1, srcOnline, 0, false, "")
				sleepUntil(e, 5*time.Second)
				noAssocResult(t, r)
				e.byMid.set("MidA", 100)
				sleepUntil(e, 6*time.Second)
				wantDesired(t, latestResult(t, r), 1, srcAssoc, 0, false, "", assocLines2...)
				sleepUntil(e, time.Minute)
				noAssocResult(t, r)
				wantTimes(t, "按 songMid 兜底请求", e.byMid.callTimes(), secs(0, 2, 6))
				wantTimes(t, "读链", e.mem.chainReadTimes(), secs(0, 1, 2, 4, 6, 8))
				wantTimes(t, "扫描", e.mem.scanTimes(), nil)
			})
		})
	}
}
