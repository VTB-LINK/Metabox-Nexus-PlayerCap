//go:build windows

package main

// applemusic：用生产包 player/applemusic/mem 的 Attach（只读打开 AppleMusic.exe）、Reader.Scan（全扫取「正在播放」存储
// 与位置结构候选）、ReadTwin（位置结构：时长、位置）、ReadBytes（盯住存储）。哪份存储算当前歌、哪个候选是位置结构由
// applemusic.go 的 session 决定，那部分未导出，这里照抄其判据并略作简化：
//   - 位置结构：候选每 300 ms 复读，按 cand.observe 判活（连着前进 2 格、相邻两格相隔 0.5～2.5 s），先见到存储才认；
//     认定后每拍读，连续读不出 900 ms 即作废、重新收候选。不做「停住后换到别的在走的结构」。
//   - 代表存储：pickNowPlaying、betterRep、chainID 逐字照抄（TestPickNowPlayingInSync 核对）；其「当前曲目」入参
//     只取 songState 的标题、歌手、专辑与是否已定，按 beginSong 清空、按 applyMeta 采用（歌手为空的标题稳住
//     1.5 s 才采用），不做 applyMeta 的其余部分。「上一首期间就在的」存储链按时长由 0 变正或变值时轮换。每拍按
//     Sig 盯住代表存储，读不出或字节变了即尽快全扫（间隔同 storeFlapQuiet 的退避）。加载中（时长为 0）另每 1 s
//     全扫一次，以记下加载过程中存储的标题。
//   - 换歌后为当前歌全扫：取 beginSong 与 scheduleSongScan 的 needTitle、needConfirm 两项——换歌即排一次，换歌后
//     1.5 s 核对一次；还没取到本首的存储（没有存储、选出的是上一首期间就在的副本、或歌手为空还没稳住）时按
//     titleSteps 退避重扫，走完一遍即停。生产对「上一首期间就在的副本」照样采用，靠此后为配歌词的全扫继续找；
//     本工具不配歌词，故把它也算作没取到。
// 全扫只读 PRIVATE+RW 区（mem.Scan 的口径），两次全扫至少隔 300 ms；未定位位置结构时收候选的全扫每 3 s 一次。
// 记录的是存储的解析结果（标题、歌手、专辑；每份副本的地址、是否完整、是否带封面、与上一首期间存储链的关系；
// pickNowPlaying 选出的那份），不是原始字节。
// 前提：Apple Music 在运行且与本工具同一权限；位置结构要在播放中才能认出（暂停时只记存储）。

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"Metabox-Nexus-PlayerCap/player/applemusic/mem"
)

var applemusicSpec = &spec{interval: 100 * time.Millisecond, open: openApplemusic, view: applemusicView}

const (
	amWatchEvery  = 300 * time.Millisecond  // 同 applemusic.go watchInterval
	amTwinFailFor = 900 * time.Millisecond  // 同 twinFailFor
	amMinScanGap  = 300 * time.Millisecond  // 同 minScanGap
	amFlapQuiet   = 10 * time.Second        // 同 storeFlapQuiet
	amMaxDirtyGap = 5 * time.Second         // 同 maybeScan 的退避封顶
	amLiveMinGap  = 500 * time.Millisecond  // 同 liveMinGap
	amLiveMaxGap  = 2500 * time.Millisecond // 同 liveMaxGap
	amLiveSteps   = 2                       // 同 liveSteps
	amConfirmAt   = 1500 * time.Millisecond // 同 confirmAt
	amEmptyHold   = 1500 * time.Millisecond // 同 emptyArtistHold
	amTwinScanGap = 3 * time.Second
	amLoadScanGap = time.Second
	amMaxStores   = 16 // 一次全扫记录的存储（去重后）上限
	amMaxCopies   = 16 // 每条存储逐份列出的副本上限
)

// amTitleSteps 同 titleSteps：换歌后还没取到本首存储时的重扫间隔。本工具走完一遍即停，生产停在末档一直扫。
var amTitleSteps = []time.Duration{500 * time.Millisecond, time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 15 * time.Second, 30 * time.Second, 60 * time.Second}

// amMem 是本工具对 *mem.Reader 的全部需求（用例注入假实现）。
type amMem interface {
	Valid() bool
	Close()
	ReadTwin(addr uintptr) (mem.Twin, bool)
	ReadBytes(addr uintptr, n int) ([]byte, bool)
	Scan(wantTwins bool, during func()) mem.Snapshot
}

// songState 只取 applemusic.go songState 里 pickNowPlaying 用到的几项，字段名相同，好让 pickNowPlaying 逐字照抄。
type songState struct {
	title, artist, album string
	resolved             bool
}

type amReader struct {
	r          amMem
	now        func() time.Time
	twin       uintptr
	failAt     time.Time
	loading    bool
	songDur    float64
	cands      map[uintptr]*amCand
	watchAt    time.Time
	store      mem.NowPlaying     // 代表存储，Sig 为 nil 即没有；不留封面字节
	prev, cur  map[uintptr]string // 上一首期间、本首期间见过的存储链（地址 → chainID）
	song       songState          // 当前曲目（pickNowPlaying 的入参）：换歌时清空，歌就绪时按 adopt 采用选出的存储
	emptyTitle string             // 正在等它稳住的「歌手为空」标题
	emptySince time.Time
	songAt     time.Time // 最近一次换歌的时刻
	songScanAt time.Time // 下一次为当前歌全扫的时刻；零值 = 不需要
	songTries  int       // 本首已按 amTitleSteps 重扫的次数
	dirty      bool
	dirtyGap   time.Duration
	dirtyAt    time.Time
	scanEnd    time.Time
	twinScanAt time.Time
}

func openApplemusic(context.Context) (reader, string, error) {
	r, err := mem.Attach()
	if err != nil {
		return nil, "", err
	}
	return newAMReader(r), fmt.Sprintf("AppleMusic.exe pid %d", r.PID()), nil
}

func newAMReader(r amMem) *amReader {
	return &amReader{r: r, now: time.Now, dirtyGap: amMinScanGap, cur: map[uintptr]string{}}
}

func (a *amReader) close() { a.r.Close() }

type amReading struct {
	Twin         string   `json:"twin,omitempty"` // 位置结构地址；未定位时缺
	TwinOK       bool     `json:"twin_ok,omitempty"`
	Dur          float64  `json:"dur"`                     // s
	Pos          float64  `json:"pos"`                     // s
	Found        bool     `json:"found,omitempty"`         // 这一拍认定了位置结构
	Lost         bool     `json:"lost,omitempty"`          // 这一拍作废了位置结构
	StoreChanged bool     `json:"store_changed,omitempty"` // 盯住的代表存储读不出或字节变了
	Scan         *amScan  `json:"scan,omitempty"`          // 这一拍做了全扫
	Cands        int      `json:"cands,omitempty"`         // 观察中的位置候选数
	Store        *amStore `json:"store,omitempty"`         // 代表存储；没有时缺
}

type amScan struct {
	Ms     int64     `json:"ms"`
	Twins  int       `json:"twins,omitempty"` // 收到的候选数（只在收候选时）
	Stores []amStore `json:"stores"`          // 按标题、歌手、专辑去重
	More   int       `json:"more,omitempty"`  // 超出 amMaxStores 未列的条数
	Pick   *amPicked `json:"pick,omitempty"`  // pickNowPlaying 选出的那份；没有存储时缺
}

type amStore struct {
	Title  string   `json:"title"`
	Artist string   `json:"artist"`
	Album  string   `json:"album"`
	Copies int      `json:"copies,omitempty"`
	Full   int      `json:"full,omitempty"`  // 完整副本数
	Cover  int      `json:"cover,omitempty"` // 带封面的副本数
	Fresh  int      `json:"fresh,omitempty"` // 不是上一首期间就在的副本数
	List   []amCopy `json:"list,omitempty"`  // 逐份，至多 amMaxCopies 份（总数见 copies）
}

// amCopy 是一份存储副本。
type amCopy struct {
	Addr  string `json:"addr"`
	Full  bool   `json:"full,omitempty"`
	Cover bool   `json:"cover,omitempty"`
	// Prev 是该地址与上一首期间存储链的关系：same 为地址与内容（chainID）都相同，即上一首期间就在的；rewritten 为
	// 地址相同、内容变了（就地改写，pickNowPlaying 算新的）；缺为新地址。
	Prev string `json:"prev,omitempty"`
}

const amPrevSame, amPrevRewritten = "same", "rewritten"

type amPicked struct {
	Title  string `json:"title"`
	Artist string `json:"artist"`
	Album  string `json:"album"`
	amCopy
	Moved bool `json:"moved,omitempty"` // 选出后复读字节已变（正在换歌），这次不采用，下一轮重扫
}

func amCopyOf(np mem.NowPlaying, prev map[uintptr]string) amCopy {
	c := amCopy{Addr: fmt.Sprintf("%#x", np.Addr), Full: np.Full, Cover: np.Cover != nil}
	if id, ok := prev[np.Addr]; ok {
		c.Prev = amPrevRewritten
		if id == chainID(np) {
			c.Prev = amPrevSame
		}
	}
	return c
}

func (a *amReader) songReady() bool { return a.twin != 0 && !a.loading && a.songDur > 0 }

func (a *amReader) read(context.Context) (any, error) {
	if !a.r.Valid() {
		return nil, errors.New("AppleMusic.exe 已退出")
	}
	now := a.now()
	var rd amReading
	a.readTwin(now, &rd)
	if now.Sub(a.watchAt) >= amWatchEvery {
		a.watchAt = now
		a.watchCands(now, &rd)
	}
	if a.store.Sig != nil && !a.dirty {
		if b, ok := a.r.ReadBytes(a.store.Addr, len(a.store.Sig)); !ok || !bytes.Equal(b, a.store.Sig) {
			a.dirty, rd.StoreChanged = true, true
		}
	}
	switch {
	case a.scanEnd.IsZero(): // 首次：存储与候选同一次拿到
		a.scan(true, false, &rd)
	case a.dirty && now.Sub(a.scanEnd) >= a.dirtyGap:
		a.scan(a.twin == 0, true, &rd)
	case a.songReady() && !a.songScanAt.IsZero() && !now.Before(a.songScanAt) && now.Sub(a.scanEnd) >= amMinScanGap:
		a.scan(false, false, &rd) // 为当前歌全扫（同 maybeScan 的 wantSong）
	case a.twin == 0 && !now.Before(a.twinScanAt) && now.Sub(a.scanEnd) >= amMinScanGap:
		a.scan(true, false, &rd)
	case a.loading && now.Sub(a.scanEnd) >= amLoadScanGap:
		a.scan(false, false, &rd)
	}
	rd.Cands = len(a.cands)
	if a.store.Sig != nil {
		rd.Store = &amStore{Title: a.store.Title, Artist: a.store.Artist, Album: a.store.Album}
	}
	return rd, nil
}

func (a *amReader) readTwin(now time.Time, rd *amReading) {
	if a.twin == 0 {
		return
	}
	rd.Twin = fmt.Sprintf("%#x", a.twin)
	t, ok := a.r.ReadTwin(a.twin)
	if ok {
		rd.TwinOK, rd.Dur, rd.Pos, a.failAt = true, t.Dur, t.Pos, time.Time{}
		switch {
		case t.Dur == 0:
			a.loading = true
		case a.loading || t.Dur != a.songDur: // 同 onTwin 进 beginSong 的条件：换歌
			// 同 beginSong：轮换「上一首期间」的存储链、清当前曲目、立即排一次全扫。不排的话，旧存储原样残留时
			// 盯梢看不出变化，记录会一直停在上一首。
			a.loading, a.songDur = false, t.Dur
			a.prev, a.cur = a.cur, map[uintptr]string{}
			a.song, a.emptyTitle = songState{}, ""
			a.songAt, a.songScanAt, a.songTries = now, now, 0
		}
		return
	}
	if a.failAt.IsZero() {
		a.failAt = now
	} else if now.Sub(a.failAt) >= amTwinFailFor {
		a.twin, a.failAt, a.loading, a.twinScanAt = 0, time.Time{}, false, time.Time{}
		rd.Lost = true
	}
}

func (a *amReader) watchCands(now time.Time, rd *amReading) {
	if a.twin != 0 || len(a.cands) == 0 {
		return
	}
	var live []uintptr
	for addr, c := range a.cands {
		t, ok := a.r.ReadTwin(addr)
		if !ok {
			delete(a.cands, addr)
			continue
		}
		if c.observe(t, now) {
			live = append(live, addr)
		}
	}
	if len(live) == 0 || a.store.Sig == nil { // 先见到存储才认（同 watchCandidates）
		return
	}
	sort.Slice(live, func(i, j int) bool { return live[i] < live[j] })
	a.twin, a.cands, a.failAt = live[0], nil, time.Time{}
	rd.Found, rd.Twin = true, fmt.Sprintf("%#x", a.twin)
}

func (a *amReader) scan(twins, byDirty bool, rd *amReading) {
	start := a.now()
	snap := a.r.Scan(twins, nil)
	end := a.now()
	a.scanEnd, a.dirty = end, false
	sc := &amScan{Ms: end.Sub(start).Milliseconds()}
	rd.Scan = sc
	if byDirty { // 存储一直在变时别跟着连扫：间隔翻倍，封顶 5 s；安静 10 s 后复原（同 maybeScan）
		if end.Sub(a.dirtyAt) > amFlapQuiet {
			a.dirtyGap = amMinScanGap
		} else if a.dirtyGap *= 2; a.dirtyGap > amMaxDirtyGap {
			a.dirtyGap = amMaxDirtyGap
		}
		a.dirtyAt = end
	}
	if twins {
		sc.Twins = len(snap.Twins)
		a.twinScanAt = end.Add(amTwinScanGap)
		if a.twin == 0 {
			a.setCands(snap.Twins, end)
		}
	}
	for _, s := range snap.Songs {
		a.cur[s.Addr] = chainID(s)
	}
	sc.Stores, sc.More = amStores(snap.Songs, a.prev)
	np, ok := pickNowPlaying(snap.Songs, a.prev, a.song)
	retry := true // 还没取到本首的存储
	if ok {
		c := amCopyOf(np, a.prev)
		sc.Pick = &amPicked{amCopy: c}
		sc.Pick.Title, _ = truncate(np.Title)
		sc.Pick.Artist, _ = truncate(np.Artist)
		sc.Pick.Album, _ = truncate(np.Album)
		if b, rok := a.r.ReadBytes(np.Addr, len(np.Sig)); !rok || !bytes.Equal(b, np.Sig) {
			// 刚扫完它就变了：正在换歌，下一轮重扫（同 applySnapshot）；当前歌的全扫照原排期，不重排
			sc.Pick.Moved, a.dirty = true, true
			return
		}
		if a.songReady() {
			retry = !a.adopt(np, end) || c.Prev == amPrevSame
		}
		np.Cover = nil
		a.store = np
	} else {
		a.store = mem.NowPlaying{}
	}
	if a.songReady() {
		a.scheduleSongScan(end, retry)
	}
}

// adopt 同 applyMeta 对当前曲目的效果：歌手为空的标题稳住 amEmptyHold 才采用。返回是否采用。
func (a *amReader) adopt(np mem.NowPlaying, now time.Time) bool {
	if np.Artist == "" {
		if a.emptyTitle != np.Title {
			a.emptyTitle, a.emptySince = np.Title, now
		}
		if now.Sub(a.emptySince) < amEmptyHold {
			return false
		}
	} else {
		a.emptyTitle = ""
	}
	a.song = songState{title: np.Title, artist: np.Artist, album: np.Album, resolved: true}
	return true
}

// scheduleSongScan 排下一次为当前歌的全扫，取 scheduleSongScan 的 needTitle、needConfirm 两项：retry 时按
// amTitleSteps 退避，走完一遍即停；换歌后 amConfirmAt 再核对一次。
func (a *amReader) scheduleSongScan(now time.Time, retry bool) {
	var next time.Time
	if retry && a.songTries < len(amTitleSteps) {
		next = now.Add(amTitleSteps[a.songTries])
		a.songTries++
	}
	if c := a.songAt.Add(amConfirmAt); now.Sub(a.songAt) < amConfirmAt-300*time.Millisecond && (next.IsZero() || c.Before(next)) {
		next = c
	}
	a.songScanAt = next
}

// setCands 把这次扫到的候选并进观察表（同 setCandidates：已在观察的留着，远多于这次扫到的就重来）。
func (a *amReader) setCands(addrs []uintptr, now time.Time) {
	next := make(map[uintptr]*amCand, len(addrs))
	if len(a.cands) <= 2*len(addrs)+64 {
		for addr, c := range a.cands {
			next[addr] = c
		}
	}
	for _, addr := range addrs {
		if _, ok := next[addr]; ok {
			continue
		}
		if t, ok := a.r.ReadTwin(addr); ok && t.Dur > 0 {
			next[addr] = &amCand{dur: t.Dur, lastPos: t.Pos, lastRead: now}
		}
	}
	a.cands = next
}

// amCand 与 observe 照抄 applemusic.go 的 cand。
type amCand struct {
	dur      float64
	lastPos  float64
	steps    int
	lastStep time.Time
	lastRead time.Time
}

func (c *amCand) observe(t mem.Twin, now time.Time) bool {
	sinceRead := now.Sub(c.lastRead).Seconds()
	c.lastRead = now
	switch {
	case t.Dur != c.dur, t.Pos < c.lastPos, t.Pos != math.Trunc(t.Pos):
		*c = amCand{dur: t.Dur, lastPos: t.Pos, lastRead: now}
	case t.Pos > c.lastPos:
		gap := now.Sub(c.lastStep)
		switch {
		case t.Pos-c.lastPos > math.Floor(sinceRead)+1:
			c.steps = 0
		case c.steps > 0 && gap >= amLiveMinGap && gap <= amLiveMaxGap:
			c.steps++
		default:
			c.steps = 1
		}
		c.lastPos, c.lastStep = t.Pos, now
	}
	return c.dur > 0 && c.steps >= amLiveSteps
}

// 以下 chainID、pickNowPlaying、betterRep 逐字照抄 player/applemusic/applemusic.go（TestPickNowPlayingInSync 核对），
// 改动须两边同步。

// chainID 是一份存储的内容标识，配合地址判断「这还是上一首时就在的那份吗」。
func chainID(np mem.NowPlaying) string {
	return fmt.Sprintf("%s\x00%s\x00%s\x00%t\x00%d", np.Title, np.Artist, np.Album, np.Full, len(np.Cover))
}

// pickNowPlaying 从一次全扫的全部「正在播放」存储里挑当前歌，并返回代表它的那一份（盯梢与取封面用）。
// 按 (标题, 歌手, 专辑) 归并后依次比：
//
//  1. 不是上一首期间就在的完整副本（带媒体类别段，Full）数——换歌时新歌的完整副本在新地址重建，或把
//     原地址就地改写成新歌（内容标识变了，同样算新的）；上一首的若还没释放（地址与内容都没变，prev
//     里有它）不该压过新的；
//  2. 带封面的完整副本数——不带封面的完整副本会残留（见下）；
//  3. 完整副本数；
//  4. 歌手非空（加载占位的歌手是空的）；
//  5. 不是上一首期间就在的副本数、总票数；
//  6. 是否与当前曲目相同（保持稳定）、字典序。
//
// 结果确定，不随 map 迭代序变化（审查 P2：旧实现平票取任一，同一份内存可能先后选出不同标题）。
//
// 完整副本排在票数前面是真机逼出来的（2026-10-08）：内存里残留着早先播过的歌的 2 份非完整副本，
// 当前歌只有 1 份完整副本，按票数挑三次换歌三次宣告错。当晚 20 余次换歌里，所见任一时刻完整副本都只有
// 一份、且就是当前歌；上一首的完整副本在换歌后约 0.1s 内被释放，或丢了链头、退化成一份非完整副本。
//
// 2026-10-09 真机（逐秒采样全部存储，10 分钟、7 次换歌）见到了反例，「完整副本只有一份、就是当前歌」
// 不成立。完整副本分两种：
//
//   - 带封面的（地址都落在页边界）：全部采样里都是当前歌名。换歌时旧地址常被就地改写成新歌名——封面
//     要换的，这一份暂时还带着上一首的图、约 1s 内释放，同时另建一份带新封面的。
//   - 不带封面的：会残留。一份《crossing field》的留了 2 分 40 秒，其间当前歌依次换成《过火》《crossing
//     field》《信仰》。
//
// 于是《过火》播放中，内存里是「过火（完整、带封面）+ crossing field（完整、不带封面）」两份。服务恰在
// 这时重启：确认位置结构之前的全扫 prev 为空、两份都算新的，确认之后它们又都成了「上一首期间就在的」
// （那几次全扫已见过），两种情形下都是各一份完整副本、各一票，落到字典序，宣告成 crossing field。连续
// 运行时同一首从头再放、加载超时清屏后重新宣告，两份同样都是「上一首期间就在的」。带封面那一档为此而加。
//
// 它不排在第一位：换歌的头一瞬间可能只有新歌的不带封面副本是新的，而上一首带封面的还没被改写，这时
// 该取新的。
func pickNowPlaying(songs []mem.NowPlaying, prev map[uintptr]string, cur songState) (mem.NowPlaying, bool) {
	type tally struct {
		rep                                      mem.NowPlaying
		votes, full, fullCover, fresh, freshFull int
	}
	idx := map[[3]string]int{}
	var ts []tally
	for _, np := range songs {
		k := [3]string{np.Title, np.Artist, np.Album}
		i, ok := idx[k]
		if !ok {
			i = len(ts)
			idx[k] = i
			ts = append(ts, tally{rep: np})
		}
		t := &ts[i]
		t.votes++
		isFresh := prev[np.Addr] != chainID(np)
		if isFresh {
			t.fresh++
		}
		if np.Full {
			t.full++
			if isFresh {
				t.freshFull++
			}
			if np.Cover != nil {
				t.fullCover++
			}
		}
		// 代表：完整的优先，带封面的优先，再取地址小的。
		if betterRep(np, t.rep) {
			t.rep = np
		}
	}
	if len(ts) == 0 {
		return mem.NowPlaying{}, false
	}
	isCur := func(t tally) bool {
		return cur.resolved && t.rep.Title == cur.title && t.rep.Artist == cur.artist && t.rep.Album == cur.album
	}
	sort.SliceStable(ts, func(i, j int) bool {
		a, b := ts[i], ts[j]
		if a.freshFull != b.freshFull {
			return a.freshFull > b.freshFull
		}
		if a.fullCover != b.fullCover {
			return a.fullCover > b.fullCover
		}
		if a.full != b.full {
			return a.full > b.full
		}
		if ae, be := a.rep.Artist != "", b.rep.Artist != ""; ae != be {
			return ae
		}
		if a.fresh != b.fresh {
			return a.fresh > b.fresh
		}
		if a.votes != b.votes {
			return a.votes > b.votes
		}
		if isCur(a) != isCur(b) {
			return isCur(a)
		}
		if a.rep.Title != b.rep.Title {
			return a.rep.Title < b.rep.Title
		}
		if a.rep.Artist != b.rep.Artist {
			return a.rep.Artist < b.rep.Artist
		}
		return a.rep.Album < b.rep.Album
	})
	return ts[0].rep, true
}

func betterRep(a, b mem.NowPlaying) bool {
	if a.Full != b.Full {
		return a.Full
	}
	if ac, bc := a.Cover != nil, b.Cover != nil; ac != bc {
		return ac
	}
	return a.Addr < b.Addr
}

// amStores 按 (标题, 歌手, 专辑) 归并（顺序为首次出现的顺序），计副本数并逐份列出。
func amStores(songs []mem.NowPlaying, prev map[uintptr]string) ([]amStore, int) {
	idx := map[[3]string]int{}
	all := []amStore{}
	for _, np := range songs {
		k := [3]string{np.Title, np.Artist, np.Album}
		i, ok := idx[k]
		if !ok {
			i = len(all)
			idx[k] = i
			all = append(all, amStore{Title: np.Title, Artist: np.Artist, Album: np.Album})
		}
		st, c := &all[i], amCopyOf(np, prev)
		st.Copies++
		if c.Prev != amPrevSame {
			st.Fresh++
		}
		if c.Full {
			st.Full++
		}
		if c.Cover {
			st.Cover++
		}
		if len(st.List) < amMaxCopies {
			st.List = append(st.List, c)
		}
	}
	more := 0
	if len(all) > amMaxStores {
		all, more = all[:amMaxStores], len(all)-amMaxStores
	}
	for i := range all {
		all[i].Title, _ = truncate(all[i].Title)
		all[i].Artist, _ = truncate(all[i].Artist)
		all[i].Album, _ = truncate(all[i].Album)
	}
	return all, more
}

// applemusicView：state 为位置结构的状态（<未定位>、<读失败>、加载中 = 时长为 0、有时长），song 为代表存储的
// 「标题 — 歌手」，没有存储即没有歌。时长与位置在说明里，全扫到的存储另列标记。
func applemusicView(raw json.RawMessage) view {
	var rd amReading
	if json.Unmarshal(raw, &rd) != nil {
		return view{key: key{State: "<无法解析>"}}
	}
	var k key
	switch {
	case rd.Twin == "":
		k.State = "<未定位>"
	case !rd.TwinOK:
		k.State = "<读失败>"
	case rd.Dur == 0:
		k.State = "加载中"
	default:
		k.State = "有时长"
	}
	if rd.Store != nil {
		k.Song = rd.Store.Title + " — " + rd.Store.Artist
	} else {
		k.NoSong = true
	}
	v := view{key: k, Detail: fmt.Sprintf("dur=%.0fs pos=%.0fs cands=%d", rd.Dur, rd.Pos, rd.Cands)}
	var marks []string
	if rd.Found {
		marks = append(marks, "认定位置结构 "+rd.Twin)
	}
	if rd.Lost {
		marks = append(marks, "位置结构作废")
	}
	if rd.StoreChanged {
		marks = append(marks, "代表存储变了")
	}
	if sc := rd.Scan; sc != nil {
		m := fmt.Sprintf("全扫 %dms：%s", sc.Ms, storesLine(sc))
		if p := sc.Pick; p != nil {
			m += "；选出 " + p.Title + " — " + p.Artist + " " + p.Addr
			if p.Moved {
				m += "（复读已变，未采用）"
			}
		}
		marks = append(marks, m)
	}
	v.Mark = strings.Join(marks, "；")
	return v
}

func storesLine(sc *amScan) string {
	if len(sc.Stores) == 0 {
		return "无存储"
	}
	s := ""
	for i, st := range sc.Stores {
		if i > 0 {
			s += "；"
		}
		s += fmt.Sprintf("%s — %s ×%d(完整%d 封面%d 新%d)", st.Title, st.Artist, st.Copies, st.Full, st.Cover, st.Fresh)
	}
	if sc.More > 0 {
		s += fmt.Sprintf("；另 %d 条", sc.More)
	}
	return s
}
