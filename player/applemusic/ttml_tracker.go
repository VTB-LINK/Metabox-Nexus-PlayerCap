package applemusic

import (
	"hash/fnv"
	"math"
	"slices"
	"sort"
	"time"

	"Metabox-Nexus-PlayerCap/player/applemusic/lyric"
	"Metabox-Nexus-PlayerCap/player/applemusic/mem"
	"Metabox-Nexus-PlayerCap/player/krc"
)

const (
	// lyricDurSlack TTML 的 <body dur> 最多比位置结构/曲目时长长这么多秒才可能属于当前歌（实测长 0.03~3.77s）。
	// **只有上限，没有下限**：<body dur> 是歌词正文的长度，尾奏长的歌它比音频短得多（2026-10-08 真机：
	// 231.752 对 245、130.820 对 159；2026-12-06 真机：Ex's & Oh's）。
	lyricDurSlack = 6.0

	// keptDocsMax 留存歌词文档全文的份数上限（见 ttmlTracker.docKept），超出时丢掉最久没在全扫里见到的。
	// 一份 TTML 解码后几千到几万字节（Line 型的《晴天》夹具 8KB，逐字的 Word 型更大），按几万字节一份算
	// 48 份约一两兆。
	keptDocsMax = 48

	// keptDurTolerance 留存文档复核实测曲目时长（docDur）时的容差（秒）：兼容浮点时长与整数秒，
	// 同时隔离同名同歌手的异长版本（如 202s 录音室版 vs 300s 现场版）。
	keptDurTolerance = 0.5

	// preAttachOwner 是首次全扫时就在内存里的 TTML 在归属表里的主人：来历不明。曲目 key 不会是这个串。
	preAttachOwner = "\x00附加前"
)

// metaKey 是 TTML 归属表里的曲目标识：标题 + 歌手。不带时长与专辑——文档可能在加载中（时长未知）
// 就记到这首歌名下；同一首歌的单曲版与专辑版歌词文档逐字相同，也应通用。
func metaKey(title, artist string) string { return title + "\x00" + artist }

// keptDoc 是一份留存的歌词文档：全文，与最近一次在全扫里见到它的时刻（超出 keptDocsMax 时按它淘汰）。
type keptDoc struct {
	text   string
	seenAt time.Time
}

// ttmlTracker 维护会话级 TTML 歌词文档的归属、留存与同键异长隔离，由 legacy session 与 preciseSession 共用。
type ttmlTracker struct {
	docOwner     map[uint64]string    // TTML 全文哈希 → 归属键（"adam:<id>" 或 metaKey）；"" = 来历不明；preAttachOwner = 首次全扫基线
	docSeenAt    map[uint64]time.Time // 最近一次给它记归属的时刻（第一次见到或出现新副本）
	docAddrs     map[uint64][]uintptr // 上一次实际全扫时各文档的副本地址（那次没扫到的不在表里）
	docMissed    map[uint64]int       // 来历不明的文档连续几次全扫没见到
	docKept      map[uint64]keptDoc   // 记在具体歌名下的文档全文（上限 keptDocsMax）；归属仍以 docOwner 为准
	docDur       map[uint64]float64   // 文档最近一次被采用时的曲目时长（见 candidates）；没被采用过的不在表里
	lastDocs     map[uint64]keptDoc   // 上一次实际全扫活文档全文，供 recordAdopted 将已采纳的首扫文档留存入 docKept
	firstScanSeq int                  // 首次实际全扫时的曲目序号（0 = 尚未扫描过；首扫置 max(trackSeq, 1)）
}

func newTTMLTracker() ttmlTracker {
	return ttmlTracker{
		docOwner:  map[uint64]string{},
		docSeenAt: map[uint64]time.Time{},
		docMissed: map[uint64]int{},
		docKept:   map[uint64]keptDoc{},
		docDur:    map[uint64]float64{},
	}
}

// noteDocs 给 TTML 文档记归属：**一份文档出现新副本时正在播放的是哪首歌，它就是哪首歌的**。
// 新副本 = 这次全扫里它有上一次实际全扫没有的地址，含文档第一次出现、整份消失后重新出现。
//
// 两种情形不改记到当前曲目：
//   - 本会话首次实际全扫（firstScanSeq == 0）：只建基线，记 firstScanSeq = max(trackSeq, 1)，
//     内存存量一律标 preAttachOwner（仅当 allowPreAttach(trackSeq) 且时长落在严格窗口才采用）。
//   - 未识别出有效曲目（!haveTrack || key == ""）：第一次出现的记 ""，已有归属的不动。
//
// 记在具体歌名下的文档全文留存在 docKept（上限 keptDocsMax），离开内存后仍可用于慢缓冲原地升级与重播复用。
func (t *ttmlTracker) noteDocs(docs []mem.TTMLDoc, key string, haveTrack bool, trackSeq int, now time.Time) {
	if t.docOwner == nil {
		*t = newTTMLTracker()
	}
	firstScan := t.firstScanSeq == 0
	if firstScan {
		if trackSeq < 1 {
			t.firstScanSeq = 1
		} else {
			t.firstScanSeq = trackSeq
		}
	}
	addrs := make(map[uint64][]uintptr, len(docs))
	lastDocs := make(map[uint64]keptDoc, len(docs))
	for _, d := range docs {
		h := hashDoc(d.Text)
		addrs[h] = d.Addrs
		lastDocs[h] = keptDoc{text: d.Text, seenAt: now}
		delete(t.docMissed, h)
		prev, seenLast := t.docAddrs[h]
		_, known := t.docOwner[h]
		switch {
		case firstScan:
			t.docOwner[h], t.docSeenAt[h] = preAttachOwner, now
		case haveTrack && key != "" && (!seenLast || hasNewAddr(d.Addrs, prev)):
			if t.docOwner[h] != key {
				delete(t.docDur, h) // 改记到另一首歌名下：记着的时长是原先那首的
			}
			t.docOwner[h], t.docSeenAt[h] = key, now
		case !known:
			t.docOwner[h], t.docSeenAt[h] = "", now
		}
		if o := t.docOwner[h]; o != "" && o != preAttachOwner {
			t.docKept[h] = keptDoc{text: d.Text, seenAt: now}
		}
	}
	for len(t.docKept) > keptDocsMax {
		t.dropOldestKept()
	}
	t.docAddrs = addrs
	t.lastDocs = lastDocs
	for h, o := range t.docOwner {
		if _, seen := addrs[h]; seen || (o != preAttachOwner && o != "") {
			continue
		}
		if t.docMissed[h]++; t.docMissed[h] >= 2 {
			delete(t.docOwner, h)
			delete(t.docSeenAt, h)
			delete(t.docMissed, h)
		}
	}
}

// dropOldestKept 丢掉留存里最久没在全扫里见到的一份；同一次全扫见到的取哈希小的，结果确定。
// 它被采用时记下的时长（docDur）不删：这份文档日后在同一歌名下再被留存时，仍只配给那个时长。
func (t *ttmlTracker) dropOldestKept() {
	var oldest uint64
	found := false
	for h, k := range t.docKept {
		if o := t.docKept[oldest]; !found || k.seenAt.Before(o.seenAt) || (k.seenAt.Equal(o.seenAt) && h < oldest) {
			oldest, found = h, true
		}
	}
	delete(t.docKept, oldest)
}

// candidates 返回交给 pickTTML 的候选：本轮活文档，加上 docKept 中缺失且通过时长隔离核对的留存文档。
// 留存副本若已在 docDur 中记录过实测曲目时长且 |dur - durSec| >= 0.5s，跳过以隔离同名同歌手的异长版本；
// 尚未被采用过的留存文档（如加载/慢缓冲期仅扫到过）照旧并入；本轮活文档不经此核对。
func (t *ttmlTracker) candidates(docs []mem.TTMLDoc, durSec float64) []mem.TTMLDoc {
	out := slices.Clip(docs)
	var seen map[uint64]struct{}
	if len(docs) > 0 && len(t.docKept) > 0 {
		seen = make(map[uint64]struct{}, len(docs))
		for _, d := range docs {
			seen[hashDoc(d.Text)] = struct{}{}
		}
	}
	for h, k := range t.docKept {
		if _, ok := seen[h]; ok {
			continue
		}
		if dur, used := t.docDur[h]; used && math.Abs(dur-durSec) >= keptDurTolerance {
			continue
		}
		out = append(out, mem.TTMLDoc{Text: k.text})
	}
	return out
}

// migrateOwner 在同曲内标题纠正、异步补上 Subtitle 或晚到 AdamID 使归属键细化时，
// 将 since 之后记在 oldKey 名下的本曲新副本迁移至 newKey，不动更早属于其他曲目的记录。
func (t *ttmlTracker) migrateOwner(oldKey, newKey string, since time.Time) {
	if oldKey == "" || newKey == "" || oldKey == newKey {
		return
	}
	for h, k := range t.docOwner {
		if k == oldKey && !t.docSeenAt[h].Before(since) {
			t.docOwner[h] = newKey
		}
	}
}

// migrateDocOwner 将指定已采纳文档的归属从 oldKey 迁至 newKey（保留 docDur 与 docKept 不变）；
// 仅当该文档当前归属恰为 oldKey 时生效，用于重播采用历史 docKept 后晚到 AdamID/Subtitle 细化归属，
// 而不影响同 oldKey 下其他未被本次采纳的历史文档。
func (t *ttmlTracker) migrateDocOwner(hash uint64, oldKey, newKey string) bool {
	if hash == 0 || oldKey == "" || newKey == "" || oldKey == newKey || t.docOwner == nil {
		return false
	}
	if t.docOwner[hash] != oldKey {
		return false
	}
	t.docOwner[hash] = newKey
	return true
}

// keepDoc 按需将已采纳文档全文补录进 docKept（遵守 keptDocsMax 淘汰），
// 供首次全扫落于慢缓冲期且原活文档已被空扫覆写 lastDocs 后仍能保留供后续重播复用。
func (t *ttmlTracker) keepDoc(hash uint64, text string, seenAt time.Time) {
	if hash == 0 || text == "" {
		return
	}
	if t.docKept == nil {
		*t = newTTMLTracker()
	}
	if _, ok := t.docKept[hash]; ok {
		return
	}
	t.docKept[hash] = keptDoc{text: text, seenAt: seenAt}
	for len(t.docKept) > keptDocsMax {
		t.dropOldestKept()
	}
}

// recordAdopted 记录已采纳文档的归属键与实测曲目时长，并按需确保其留存在 docKept 中。
func (t *ttmlTracker) recordAdopted(hash uint64, key string, durSec float64) {
	if hash == 0 || key == "" {
		return
	}
	if t.docOwner == nil {
		*t = newTTMLTracker()
	}
	t.docOwner[hash] = key
	t.docDur[hash] = durSec
	if _, ok := t.docKept[hash]; !ok {
		if k, ok := t.lastDocs[hash]; ok {
			t.docKept[hash] = k
			for len(t.docKept) > keptDocsMax {
				t.dropOldestKept()
			}
		}
	}
}

// revokeAdopted 在在线曲目晚到 MetricsJSON 揭示空 lyric-id 时，撤销此前暂配文档对本曲的错误归属、
// 留存时长与 docKept 留存（将其归属置回 preAttachOwner 防后续曲目误认领静止残留），不误伤其他曲目记录。
func (t *ttmlTracker) revokeAdopted(hash uint64, key string) {
	if hash == 0 || key == "" || t.docOwner == nil {
		return
	}
	if t.docOwner[hash] != key {
		return
	}
	t.docOwner[hash] = preAttachOwner
	delete(t.docDur, hash)
	delete(t.docKept, hash)
	delete(t.docMissed, hash)
}

// allowPreAttach 报告当前曲目序号是否允许按严格时长窗口采纳首次全扫基线（preAttachOwner）文档：
// legacy 在 beginSong 前首扫（trackSeq=0 → firstScanSeq=1）后供第 1 首放行、第 2 首起拒绝；
// precise 在第 1 首关面板零扫、第 2 首首次开面板首扫（firstScanSeq=2）后供第 2 首放行、第 3 首起拒绝。
func (t *ttmlTracker) allowPreAttach(trackSeq int) bool {
	return t.firstScanSeq != 0 && trackSeq > 0 && trackSeq <= t.firstScanSeq
}

// hasNewAddr 报告 cur 里有没有 prev 没有的地址。
func hasNewAddr(cur, prev []uintptr) bool {
	for _, a := range cur {
		if !slices.Contains(prev, a) {
			return true
		}
	}
	return false
}

// pickTTML 从候选的 TTML（本轮全扫活文档加上留存文档，见 ttmlTracker.candidates）里挑属于当前歌的那份并解析。
// 先过两道与归属无关的筛：<body dur> 不比曲目时长长出 lyricDurSlack（只是上限，见该常量），最后
// 一行的起点不晚于音频结束。再看归属（owner，由 noteDocs 按文档最近一次出现新副本时的曲目记下）：
//
//   - 记在当前歌名下的（mine）：用（无下限，支持长尾奏歌曲）。
//   - 来历不明的（""）、首次全扫基线（preAttachOwner）：只有 <body dur> 落在
//     [时长, 时长+lyricDurSlack] 才用；preAttachOwner 还要求 allowPreAttach 为真。
//   - 记在别的歌名下的：不用。
//
// 都满足的里依次比：记在当前歌名下、时长落在严格窗口内、与时长的差、副本数、全文长度、哈希——结果确定。
func pickTTML(docs []mem.TTMLDoc, dur float64, owner map[uint64]string, key string, allowPreAttach bool) ([]krc.Line, uint64, bool) {
	type cand struct {
		lines  []krc.Line
		hash   uint64
		mine   bool
		strict bool
		off    float64
		count  int
		size   int
	}
	var cs []cand
	for _, d := range docs {
		docDur, ok := lyric.DocDuration(d.Text)
		if !ok {
			continue
		}
		diff := float64(docDur) - dur
		if !(diff <= lyricDurSlack) {
			continue
		}
		strict := diff >= 0
		h := hashDoc(d.Text)
		o, known := owner[h]
		mine := known && o == key
		switch {
		case mine:
		case !known, o == "":
			if !strict {
				continue
			}
		case o == preAttachOwner:
			if !strict || !allowPreAttach {
				continue
			}
		default:
			continue
		}
		lines := lyric.ParseTTML(d.Text)
		if len(lines) == 0 {
			continue // 实测偶见解析出 0 行的变体文档
		}
		if !(float64(lines[len(lines)-1].Time) <= dur+1) {
			continue
		}
		cs = append(cs, cand{lines: lines, hash: h, mine: mine, strict: strict, off: math.Abs(diff), count: d.Count, size: len(d.Text)})
	}
	if len(cs) == 0 {
		return nil, 0, false
	}
	sort.SliceStable(cs, func(i, j int) bool {
		a, b := cs[i], cs[j]
		if a.mine != b.mine {
			return a.mine
		}
		if a.strict != b.strict {
			return a.strict
		}
		if a.off != b.off {
			return a.off < b.off
		}
		if a.count != b.count {
			return a.count > b.count
		}
		if a.size != b.size {
			return a.size > b.size
		}
		return a.hash < b.hash
	})
	return cs[0].lines, cs[0].hash, true
}

func hashDoc(s string) uint64 {
	h := fnv.New64a()
	h.Write([]byte(s))
	return h.Sum64()
}
