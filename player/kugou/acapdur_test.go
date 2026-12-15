package kugou

// 本文件只测本首读不到时长时借用播放队列里这首的时长（#291，设计 doc/design/kugou-acappella-duration-291-design.md 4.2～4.6、
// 第 5 节）：借来的值来自 864 带 need_playlist 的回复所带的队列条目（核对 hash、origin_hash、mix_song_id）与本地库的队列行；
// 五级取代（借来的低于本首的，未确认的兜底值被任何确认值取代）；带队列的读每首至多一次、只在要借时带；借来的值在判播完之前
// 采用。用例注释里的「第 N 条」即设计第 7 节的编号；第 26 条即 stopzero_test.go 的 TestStopZeroZeroDuration（输入与期望不变），
// 第 27、28 条在 assoc/queuedur_test.go，第 29、30 条在 cdp/playinfoqueue_test.go。
//
// 夹具同 durationlate_test.go 的 runClear 与读数写法，读数源换成 queueSource（设计 7.1）：普通读去掉读数所带的队列条目，带
// 队列的读原样返回，按次序记下每次是不是带队列的读。序列按会话读取的次数写（从 0 起）：换歌那一轮读两次（换歌拍与取词后的
// 重读）；有读取者、在线取词阻塞的用例另有等待期的读取。假读取者的队列行时长按已发起的读取次数给出（dbRows）。
//
// 变异自证（经 go test -overlay 换入改过的源文件，工作区不动；跑的是 player/kugou/... 全部用例，所列即全部变红的用例，实测。数字为
// 设计第 7 节的编号，括号里是子例数；「补」「补二」是设计之外补的 TestAcapGuessAfterAnnounce、TestAcapSameTickRoundTrip）：
//   - 条目不核对，playlist[index] 即用：1 的戊己庚辛子丑、15（2）、16 乙、34。设计未列 16 乙、34：上一首的条目与核对不上的条目
//     随之采用；
//   - 去掉 origin 的非零判断：1 辛；
//   - 去掉 mix 的非零判断：1 己、庚、子、丑。设计未列子、丑：两例两边的 mix 都为空串；
//   - 借来的与本首的不分，只按精度：2、4、5、7（2）、9、10、18、19、补；
//   - 备选丙（精度在前、同精度本首优先）：2、10、18、19。设计未列 18：借来的 292.937 高于本首的 292.000；
//   - 借来的值不被本首的值取代（备选丁）：2、4、7 乙、9、10、18；
//   - 条目只认播放或暂停的回复（初稿）：16 甲、丙、33、35；
//   - 条目先记候选、本首读到播放或暂停才采用（备选辛）：16 甲、丙、33、35；
//   - 不计次（条件仍在）：15（2）、16 乙、17（2）、34；
//   - 不看条件，每拍都带队列：3、4、5、6（2）、7（2）、8、15（2）、16（3）、17（2）、19、20、34、补。各例都断言带队列的读的序号；
//   - 换歌不复位「已带过」：17 的换歌子例；
//   - 清空不复位「已带过」：不红，是等价变异：清空之后读到歌必经换歌分支的复位；
//   - 重读不带队列，只在宣告之后带：3、4、7（2）、8、9～12、15 甲、16（3）、17（2）、20～23、25 甲、35。设计未列的各例都以重读那一次
//     带队列为前提；
//   - 等待期的探针不带队列（备选壬）：6（2）、15 乙、34；
//   - 等待期与会话分开计次：15 乙；
//   - 本地库的值不核对 hash：28（3）。hash 的核对在读取者的 QueueDuration 里（会话按 hash 取用），设计预期的 14 甲、丙用的是自带
//     同样核对的假读取者，守的是会话拿本首的 hash 去取；
//   - 本地库的值为 0 也用：12、14 乙的兜底值子例、18、补。设计预期的 14 乙（当前为未知）看不出：用了的 0 与未知的 0 秒数相同、不补发，
//     故补了兜底值子例；12、18 红在借来的「0 s 整秒」占住了 1 级，其后借来的整秒不再取代；
//   - 宣告之前不取本地库（重读处与等待期）：8、34；
//   - 秒数不变也记待发（一拍末按记录而不按秒数比）：11、补二；
//   - 借来的值取代时即按秒数记待发，不等本拍本首的值：补二；
//   - 未确认的兜底值不被借来的取代：2、7 甲、补；
//   - 借来的整秒不能升为借来的精确：2、12、18；
//   - 借来值的取代放在跳转检测之后：25 乙、31、32、33；
//   - 会话每拍的借来值放回 #288 的升档处（#287 判播完与换歌检测之后）：31、32、33；
//   - 会话每拍的采用只认 hash 等于本首的读数（不认回落为 origin_hash 的停止归零读数）：32；
//   - 等待期先判 clock.ended、后采用借来值：34；
//   - 重读处先判播完、后采用借来值：35；
//   - 普通轮询脚本带 need_playlist：29、30；
//   - playingRow 不取时长列：27；
//   - 读取者暂时失败时清掉已记的值：28 的磁盘模式。
// 设计之外补的六条：内存模式过期代次也记：28 的过期代次；内存模式只在 P 属于这一次播放时记：28 的内存模式两例；磁盘模式不记：28 的
// 磁盘模式；宣告之后本首的值也取代兜底值（4.2 第 1 条全用于本首的值）：durationlate_test.go 第 3 条丁；宣告之后不记兜底值：补；
// 条目核对的 hash 一项不判非零：1 丑。
// 另：durationlate_test.go 的 TestDurLateFinishedAfterReread、TestDurLateFilledBeforeFinish 偶发红（清空之后多一条歌曲信息，实测
// 约千分之一到千分之二），本改动之前同样如此：清空与封面协程首次发出不带封面的歌曲信息同在 0.2 s，先后不定（同 stopzero_test.go
// 文件头所记的封面一条）。

import (
	"errors"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"Metabox-Nexus-PlayerCap/player"
	"Metabox-Nexus-PlayerCap/player/kugou/assoc"
	"Metabox-Nexus-PlayerCap/player/kugou/cdp"
	klyric "Metabox-Nexus-PlayerCap/player/kugou/lyric"
)

// zero32 是 32 个 0 的 hash（origin_hash 为它的歌，如 The Beginning）。
const zero32 = "00000000000000000000000000000000"

// queueSource 是带队列的读数源（设计 7.1）：两种读都取下一条脚本读数，普通读去掉读数所带的队列条目再返回（普通 864 回复不带
// 队列），带队列的读原样返回；按次序记下每次是不是带队列的读。before 非 nil 时在第 step 次读取（从 0 起）之前、锁外调用。读取
// 可能在 cdpProbe 的 goroutine 里，故加锁。读完即返回错误，会话随之结束。
type queueSource struct {
	mu     sync.Mutex
	reads  []*cdp.PlayInfo
	queued []bool
	before func(step int)
}

func (s *queueSource) read(queue bool) (*cdp.PlayInfo, error) {
	s.mu.Lock()
	step := len(s.queued)
	s.queued = append(s.queued, queue)
	s.mu.Unlock()
	if s.before != nil {
		s.before(step)
	}
	if step >= len(s.reads) {
		return nil, errors.New("script exhausted")
	}
	r := s.reads[step]
	if r != nil && !queue {
		c := *r
		c.QueueEntry, c.QueueLen = nil, 0
		r = &c
	}
	return r, nil
}

func (s *queueSource) GetPlayInfo() (*cdp.PlayInfo, error)      { return s.read(false) }
func (s *queueSource) GetPlayInfoQueue() (*cdp.PlayInfo, error) { return s.read(true) }
func (s *queueSource) IsClosed() bool                           { return false }

// count 是已发起的读取次数。
func (s *queueSource) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.queued)
}

// queuedAt 返回各次带队列的读的序号（从 0 起）。
func (s *queueSource) queuedAt() []int {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []int
	for i, q := range s.queued {
		if q {
			out = append(out, i)
		}
	}
	return out
}

// dbRow 是假读取者自第 from 次读取（从 0 起）发起之后记下的队列行 {hash, 时长 ms}。
type dbRow struct {
	from int
	hash string
	ms   int64
}

// dbRows 是假读取者的 QueueDuration：取已发起的读取次数超过 from 的最后一项，hash 相符才给出它的时长（同 assoc.Reader 只留
// 最近一次读到的）。
func dbRows(src *queueSource, rows ...dbRow) func(string) int64 {
	return func(h string) int64 {
		n := src.count()
		var cur *dbRow
		for i := range rows {
			if n > rows[i].from {
				cur = &rows[i]
			}
		}
		if cur == nil || cur.hash != h {
			return 0
		}
		return cur.ms
	}
}

// runQueue 以 src 作读数源跑一次 runClear。
func runQueue(t *testing.T, o clearOpts, src *queueSource) []player.Event {
	t.Helper()
	o.src = src
	return runClear(t, o)
}

// setOrigin 把读数的 origin_hash 设为 origin（OriginHash 的类型不导出，经它的 UnmarshalJSON 赋值）。
func setOrigin(r *cdp.PlayInfo, origin string) *cdp.PlayInfo {
	_ = r.OriginHash.UnmarshalJSON([]byte(strconv.Quote(origin)))
	return r
}

// acap 是 hash 这首（origin_hash 为 origin、mix_song_id 为 mix）的读数，其余同 read。MixSongID 的类型同样不导出，经它的
// UnmarshalJSON 赋值。
func acap(hash, origin, mix, status string, sec, durSec float64) *cdp.PlayInfo {
	r := setOrigin(read(hash, status, sec, durSec), origin)
	_ = r.MixSongID.UnmarshalJSON([]byte(strconv.Quote(mix)))
	return r
}

// withEntry 返回带上播放队列条目（hash、origin、mix、时长原文 dur）的 r 的副本，队列 18 项（同 1.2 的实测）。
func withEntry(r *cdp.PlayInfo, hash, origin, mix, dur string) *cdp.PlayInfo {
	c := *r
	c.QueueEntry = &cdp.QueueEntry{Hash: hash, OriginHash: origin, MixSongID: mix, Duration: dur}
	c.QueueLen = 18
	return &c
}

// b 是伴唱 B（origin_hash 为原唱 C、mix_song_id 为 M）的读数；bEntry 是带上原唱条目（C、C、M，时长 dur）的 b。
func b(status string, sec, durSec float64) *cdp.PlayInfo {
	return acap("B", "C", "M", status, sec, durSec)
}

func bEntry(status string, sec, durSec float64, dur string) *cdp.PlayInfo {
	return withEntry(b(status, sec, durSec), "C", "C", "M", dur)
}

// bStopZero 是 B 的停止归零读数；bFallback 是播完后 hash 回落为 C 的读数（文件名不变）。
func bStopZero() *cdp.PlayInfo { return b("stopped", 0, 0) }

func bFallback() *cdp.PlayInfo {
	r := acap("C", "C", "M", "stopped", 0, 0)
	r.Filename = sessionTitle("B")
	return r
}

// bFrom 是 B 从 sec 起每拍加 0.1 s 的在播读数，共 n 拍。
func bFrom(sec, durSec float64, n int) []*cdp.PlayInfo {
	out := make([]*cdp.PlayInfo, n)
	for i := range out {
		out[i] = b("playing", sec+0.1*float64(i), durSec)
	}
	return out
}

// readerOpts 是有读取者（本地不回结果）、取词桩立即返回 threeLines 的夹具选项，队列行时长为 queue。
func readerOpts(queue func(string) int64) clearOpts {
	o := durOpts()
	o.local = map[string][]reply{}
	o.queue = queue
	return o
}

// checkQueued 断言各次带队列的读的序号。
func checkQueued(t *testing.T, src *queueSource, want ...int) {
	t.Helper()
	if got := src.queuedAt(); !slices.Equal(got, want) {
		t.Fatalf("带队列的读在第 %v 次读取，want %v", got, want)
	}
}

// ── 7.2 核对与定级 ──

// 第 1 条：条目核对（queueEntryDur）。正例取核对上的那一条、按 parseDuration 定档；反例都不用（档位未知）。
func TestAcapQueueEntryCheck(t *testing.T) {
	type side struct{ hash, origin, mix string }
	for _, c := range []struct {
		name        string
		read, entry side
		dur         string
		noEntry     bool
		sec         float32
		tier        durTier
	}{
		{name: "甲：我的未来不是梦（条目即原唱）", read: side{"789fa2c9", "1718b06e", "112601052"},
			entry: side{"1718b06e", "1718b06e", "112601052"}, dur: "310047", sec: float32(310047) / 1000, tier: durExact},
		{name: "乙：The Beginning（origin 为 32 个 0，按 mix）", read: side{"d243fe3b", zero32, "27544420"},
			entry: side{"0ffeebf4", zero32, "27544420"}, dur: "292780", sec: float32(292780) / 1000, tier: durExact},
		{name: "丙：条目 hash 等于读数 hash", read: side{"aa32fcbb", "bf8252be", "32108552"},
			entry: side{"aa32fcbb", "x", "y"}, dur: "280111", sec: float32(280111) / 1000, tier: durExact},
		{name: "丁：整秒", read: side{"789fa2c9", "1718b06e", "112601052"},
			entry: side{"1718b06e", "1718b06e", "112601052"}, dur: "227000", sec: 227, tier: durWhole},
		{name: "戊（反例）：两边 origin 都为 32 个 0、mix 不同", read: side{"17da13c9", zero32, "27544420"},
			entry: side{"5c6b7a10", zero32, "1100236"}, dur: "200000"},
		{name: "己（反例）：两边 mix 都为 0、hash 不同", read: side{"d1e2f3a4", "", "0"},
			entry: side{"a1b2c3d4", "", "0"}, dur: "200000"},
		{name: "庚（反例）：两边 mix 都为空串", read: side{"d1e2f3a4", "", ""},
			entry: side{"a1b2c3d4", "", ""}, dur: "200000"},
		{name: "辛（反例）：读数 origin 与条目 hash 都为 32 个 0", read: side{"d1e2f3a4", zero32, "1"},
			entry: side{zero32, zero32, "2"}, dur: "200000"},
		{name: "壬（反例）：没有条目", read: side{"789fa2c9", "1718b06e", "112601052"}, noEntry: true},
		{name: "子（反例）：hash 只差大小写", read: side{"AA32FCBB", "", ""},
			entry: side{"aa32fcbb", "", ""}, dur: "280111"},
		// 设计之外补：读数的 hash 一项同样不比空与全 0（全 0 是换歌过渡态的播放 hash，见 assoc 的 collect）。
		{name: "丑（反例）：读数与条目的 hash 都为 32 个 0", read: side{zero32, "", ""},
			entry: side{zero32, "", ""}, dur: "280111"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := acap(c.read.hash, c.read.origin, c.read.mix, "playing", 1, 0)
			if !c.noEntry {
				r = withEntry(r, c.entry.hash, c.entry.origin, c.entry.mix, c.dur)
			}
			got := queueEntryDur(r)
			want := songDur{}
			if c.tier != durUnknown {
				want = songDur{sec: c.sec, tier: c.tier, borrowed: true}
			}
			if got != want {
				t.Fatalf("queueEntryDur = %+v，want %+v", got, want)
			}
		})
	}
	// 癸（反例）：核对上而时长无效。
	for _, dur := range []string{"0", "", "NaN", "Inf", "1e40", "-5000", "abc"} {
		t.Run("癸（反例）：时长 "+strconv.Quote(dur), func(t *testing.T) {
			r := withEntry(acap("789fa2c9", "1718b06e", "112601052", "playing", 1, 0), "1718b06e", "1718b06e", "112601052", dur)
			if got := queueEntryDur(r); got.tier != durUnknown {
				t.Fatalf("queueEntryDur = %+v，want 档位未知", got)
			}
		})
	}
}

// 第 2 条：取代（表驱动）。五级两两组合，候选有效且级别高于当前才取代；当前为未确认的兜底值时本首的与借来的有效候选都取代；
// 取代之后为已确认；借来的 310.000 被本首的 310.000 取代、借来的 310.047 被本首的 310.047 取代，秒数不变（不记待发由会话按
// 一拍的最终秒数定，见第 11 条与 TestAcapSameTickRoundTrip）。
func TestAcapOffer(t *testing.T) {
	levels := []songDur{
		{},
		{sec: 310, tier: durWhole, borrowed: true},
		{sec: float32(310047) / 1000, tier: durExact, borrowed: true},
		{sec: 310, tier: durWhole},
		{sec: float32(310047) / 1000, tier: durExact},
	}
	for i, d := range levels {
		if d.level() != i {
			t.Fatalf("%+v 的级别为 %d，want %d", d, d.level(), i)
		}
	}
	for i, cur := range levels {
		for j, c := range levels {
			d := cur
			taken := d.offer(c)
			wantTaken := j > i
			if taken != wantTaken {
				t.Errorf("当前 %d 级、候选 %d 级：取代 %v，want %v", i, j, taken, wantTaken)
			}
			if want := map[bool]songDur{true: c, false: cur}[wantTaken]; d != want {
				t.Errorf("当前 %d 级、候选 %d 级：取代之后为 %+v，want %+v", i, j, d, want)
			}
		}
	}
	for _, pair := range [][2]int{{1, 3}, {2, 4}} {
		d := levels[pair[0]]
		if !d.offer(levels[pair[1]]) || d.sec != levels[pair[0]].sec {
			t.Errorf("借来的 %d 级被同秒数的本首 %d 级取代：取代之后为 %+v，want 取代、秒数不变", pair[0], pair[1], d)
		}
	}
	// 未确认的兜底值：取自过渡态换歌拍的别首时长（各级都可能，取本首精确 338.180 与本首整秒 200.000 两例）。
	for _, g := range []songDur{{sec: 338.18, tier: durExact, guess: true}, {sec: 200, tier: durWhole, guess: true}, {guess: true}} {
		for j, c := range levels {
			d := g
			if taken, wantTaken := d.offer(c), j > 0; taken != wantTaken {
				t.Errorf("兜底值 %+v、候选 %d 级：取代 %v，want %v", g, j, taken, wantTaken)
			}
			if j > 0 && d != c {
				t.Errorf("兜底值 %+v 被候选 %d 级取代之后为 %+v，want %+v（已确认）", g, j, d, c)
			}
		}
	}
}

// ── 7.3 宣告之前 ──

// zeroWithEntry 是第 3、20 条的读数：B 换歌拍 playing 0、0 → 重读 playing 0.1、0，带条目 C、310047 → playing 0.2 起 n 拍、0。
func zeroWithEntry(n int) []*cdp.PlayInfo {
	return seq([]*cdp.PlayInfo{b("playing", 0, 0), bEntry("playing", 0.1, 0, "310047")}, bFrom(0.2, 0, n))
}

// 第 3 条：新版伴唱整首为 0（我的未来不是梦）。all_lyrics 恰一条，310.047，progress 按它算；带队列的读恰一次，是重读；其后
// lyric_update 的 progress 都不为 0。现行：0。
func TestAcapZeroBorrowed(t *testing.T) {
	src := &queueSource{reads: zeroWithEntry(5)}
	evts := runQueue(t, durOpts(), src)
	checkSeq(t, "歌词与暂停恢复", lyricsAndTimes(durSummary(evts)), []string{lyricsOf("B", 310.047, 0.1, 3), lineOf(0, "一", 0.1, 310.047)})
	checkQueued(t, src, 1)
	for _, e := range evts {
		if u, ok := e.Data.(*player.LyricUpdate); ok && u.Progress == 0 {
			t.Fatalf("lyric_update#%d 的 progress 为 0", u.Index)
		}
	}
}

// 第 4 条：重读已有本首精确值（大海形状）：换歌拍 0 → 重读 playing 0.1、280.111，带条目 280058。宣告 280.111，不借；带队列的
// 读恰一次；此后不补发。
func TestAcapRereadOwnExact(t *testing.T) {
	src := &queueSource{reads: seq([]*cdp.PlayInfo{b("playing", 0, 0), bEntry("playing", 0.1, 280.111, "280058")}, bFrom(0.2, 280.111, 5))}
	evts := runQueue(t, durOpts(), src)
	checkSeq(t, "all_lyrics", lyricDurs(evts), []string{durOf("B", 280.111, 3)})
	checkQueued(t, src, 1)
}

// 第 5 条（反例）：换歌拍已有本首的值：A 换歌拍 277.000 → 重读 277.968 → 20 拍。宣告 277.968；带队列的读 0 次。
func TestAcapOwnAtSwitchNoQueue(t *testing.T) {
	src := &queueSource{reads: seq([]*cdp.PlayInfo{read("A", "playing", 0, 277.000), read("A", "playing", 0.1, 277.968)}, playingFrom("A", 0.2, 277.968, 20))}
	evts := runQueue(t, durOpts(), src)
	checkSeq(t, "all_lyrics", lyricDurs(evts), []string{durOf("A", 277.968, 3)})
	checkQueued(t, src)
}

// 第 6 条：等待期带队列、复用其样本（设计审第 1 轮第 2 条）：有读取者、本地不回结果、在线取词阻塞 3 s（3.3 s 完成）；B 换歌拍
// playing 0、0 → 等待期第一个探针（0.4 s，带队列）playing 0.1、0，带条目 C、310047 → 其后的探针 playing、0。取词完成时有在飞的
// 探针，复用它的样本、不重读。宣告 310.047，不补发；带队列的读恰一次，是等待期第一个探针。
//   - 第二个探针在飞：第 2 次读取阻塞 3 s（3.5 s 返回），复用的是它的样本（不带条目）；
//   - 第一个探针在飞：第 1 次读取阻塞 3 s（3.4 s 返回），复用的即带条目的那个。
func TestAcapWaitPeriodQueued(t *testing.T) {
	for _, c := range []struct {
		name  string
		block int
	}{{"第二个探针在飞", 2}, {"第一个探针在飞", 1}} {
		t.Run(c.name, func(t *testing.T) {
			src := &queueSource{
				reads: seq([]*cdp.PlayInfo{b("playing", 0, 0), bEntry("playing", 0.1, 0, "310047")}, bFrom(0.2, 0, 40)),
				before: func(step int) {
					if step == c.block {
						time.Sleep(3 * time.Second)
					}
				},
			}
			evts := runQueue(t, awaitOpts(), src)
			checkSeq(t, "all_lyrics", lyricDurs(evts), []string{durOf("B", 310.047, 2)})
			checkQueued(t, src, 1)
		})
	}
}

// guessHead 是换歌拍为过渡态、带别首时长的开头（同 #288 第 3 条）：A playing 100.0、100.0、100.1（时长 200）→ B 换歌拍 stopped、
// 进度 100.2、200.000（第 3 次读取）。
func guessHead() []*cdp.PlayInfo {
	return []*cdp.PlayInfo{read("A", "playing", 100.0, 200), read("A", "playing", 100.0, 200), read("A", "playing", 100.1, 200),
		b("stopped", 100.2, 200)}
}

// 第 7 条：换歌拍为过渡态、带别的时长（guessHead）→ 甲：重读 playing 0.1、0，条目 310047：宣告 310.047（借来的取代未确认的兜底
// 值）；乙：重读 playing 0.1、338.180，条目 310047：宣告 338.180。两例的重读都带队列（换歌一轮的时长是兜底值）。
func TestAcapTransientSwitchGuess(t *testing.T) {
	head := guessHead()
	for _, c := range []struct {
		name   string
		reread *cdp.PlayInfo
		want   float64
	}{
		{"甲", bEntry("playing", 0.1, 0, "310047"), 310.047},
		{"乙", bEntry("playing", 0.1, 338.180, "310047"), 338.180},
	} {
		t.Run(c.name, func(t *testing.T) {
			src := &queueSource{reads: seq(head, []*cdp.PlayInfo{c.reread}, bFrom(0.2, 0, 3))}
			evts := runQueue(t, durOpts(), src)
			checkSeq(t, "all_lyrics", lyricDurs(evts), []string{durOf("A", 200, 3), durOf("B", c.want, 3)})
			checkQueued(t, src, 4)
		})
	}
}

// 第 8 条：宣告之前本地库已有 P（20.1.22 形状）：有读取者；带队列的那一次（重读）回复没有队列；取词完成之前假读取者已给出
// {B, 310047}。宣告 310.047。
func TestAcapLocalBeforeAnnounce(t *testing.T) {
	src := &queueSource{reads: seq([]*cdp.PlayInfo{b("playing", 0, 0), b("playing", 0.1, 0)}, bFrom(0.2, 0, 5))}
	evts := runQueue(t, readerOpts(dbRows(src, dbRow{0, "B", 310047})), src)
	checkSeq(t, "all_lyrics", lyricDurs(evts), []string{durOf("B", 310.047, 3)})
	checkQueued(t, src, 1)
}

// ── 7.4 宣告之后 ──

// 第 9 条：本首精确取代借来的：宣告借来的 280.058 → playing 0.4、280.111 → 280.111 ×5。补发恰一次，280.111；随后当前行。
func TestAcapOwnExactReplacesBorrowed(t *testing.T) {
	src := &queueSource{reads: seq([]*cdp.PlayInfo{b("playing", 0, 0), bEntry("playing", 0.1, 0, "280058"), b("playing", 0.4, 280.111)},
		bFrom(0.5, 280.111, 5))}
	sum := durSummary(runQueue(t, durOpts(), src))
	checkSeq(t, "歌词与暂停恢复", lyricsAndTimes(sum), []string{
		lyricsOf("B", 280.058, 0.1, 3), lineOf(0, "一", 0.1, 280.058),
		lyricsOf("B", 280.111, 0.4, 3), lineOf(0, "一", 0.4, 280.111),
	})
}

// 第 10 条：本首整秒取代借来的精确（4.2 末段）：宣告借来的 376.137 → playing 376.000 ×5。补发恰一次，376.000。
func TestAcapOwnWholeReplacesBorrowedExact(t *testing.T) {
	src := &queueSource{reads: seq([]*cdp.PlayInfo{b("playing", 0, 0), bEntry("playing", 0.1, 0, "376137")}, bFrom(0.2, 376.000, 5))}
	evts := runQueue(t, durOpts(), src)
	checkSeq(t, "all_lyrics", lyricDurs(evts), []string{durOf("B", 376.137, 3), durOf("B", 376.000, 3)})
}

// 第 11 条：秒数不变不补发：有读取者；宣告借来的 310.047 → playing 310.047（本首）×3 → 本地库 {B, 310047} ×3。没有补发。
func TestAcapSameSecondsNoResend(t *testing.T) {
	src := &queueSource{reads: seq([]*cdp.PlayInfo{b("playing", 0, 0), bEntry("playing", 0.1, 0, "310047")}, bFrom(0.2, 310.047, 6))}
	evts := runQueue(t, readerOpts(dbRows(src, dbRow{5, "B", 310047})), src)
	checkSeq(t, "all_lyrics", lyricDurs(evts), []string{durOf("B", 310.047, 3)})
}

// 第 12 条：借来的整秒升为借来的精确：有读取者；条目 292000，宣告 292.000 → 本地库 {B, 292937} ×3 → 本地库改回 {B, 292000}
// ×3。补发恰一次，292.937。
func TestAcapBorrowedWholeToExact(t *testing.T) {
	src := &queueSource{reads: seq([]*cdp.PlayInfo{b("playing", 0, 0), bEntry("playing", 0.1, 0, "292000")}, bFrom(0.2, 0, 6))}
	evts := runQueue(t, readerOpts(dbRows(src, dbRow{2, "B", 292937}, dbRow{5, "B", 292000})), src)
	checkSeq(t, "all_lyrics", lyricDurs(evts), []string{durOf("B", 292.000, 3), durOf("B", 292.937, 3)})
}

// 第 13 条：20.1.22 形状：有读取者；带队列的那一次（重读）回复没有队列；本地库在宣告之后第 4 拍（第 5 次读取，进度 0.5）才给出
// {B, 310047}。宣告 0；那一拍补发 310.047，position 为此刻的推算位置；此前 progress 为 0。子例暂停（会话第一首）：补发之后紧跟
// 同位置的 playback_pause，没有 status_update。
func TestAcapLocalAfterAnnounce(t *testing.T) {
	t.Run("在播", func(t *testing.T) {
		src := &queueSource{reads: bFrom(0, 0, 9)}
		src.reads[1] = b("playing", 0, 0)
		sum := durSummary(runQueue(t, readerOpts(dbRows(src, dbRow{5, "B", 310047})), src))
		checkSeq(t, "歌词与暂停恢复", lyricsAndTimes(sum), []string{
			lyricsOf("B", 0, 0, 3), lineOf(0, "一", 0, 0),
			lyricsOf("B", 310.047, 0.5, 3), lineOf(0, "一", 0.5, 310.047),
		})
	})
	t.Run("暂停", func(t *testing.T) {
		src := &queueSource{reads: repeat(9, b("pasued", 50, 0))}
		sum := durSummary(runQueue(t, readerOpts(dbRows(src, dbRow{5, "B", 310047})), src))
		checkSeq(t, "全部事件", sum, []string{
			pausedOf("B"), lyricsOf("B", 0, 50, 3), lineOf(1, "二", 50, 0),
			lyricsOf("B", 310.047, 50, 3), timeOf(player.EventPlaybackPause, 50, 310.047), lineOf(1, "二", 50, 310.047),
		})
	})
}

// 第 14 条（反例）：本地库的值：甲 {D, 310047}（别的 hash）；乙 {B, 0}；丙 B 换到 D 之后才给出 {B, 310047}。都不用、不补发。
func TestAcapLocalCounterexamples(t *testing.T) {
	t.Run("甲：别的 hash", func(t *testing.T) {
		src := &queueSource{reads: seq([]*cdp.PlayInfo{b("playing", 0, 0), b("playing", 0.1, 0)}, bFrom(0.2, 0, 5))}
		evts := runQueue(t, readerOpts(dbRows(src, dbRow{0, "D", 310047})), src)
		checkSeq(t, "all_lyrics", lyricDurs(evts), []string{durOf("B", 0, 3)})
	})
	t.Run("乙：时长为 0", func(t *testing.T) {
		src := &queueSource{reads: seq([]*cdp.PlayInfo{b("playing", 0, 0), b("playing", 0.1, 0)}, bFrom(0.2, 0, 5))}
		evts := runQueue(t, readerOpts(dbRows(src, dbRow{0, "B", 0})), src)
		checkSeq(t, "all_lyrics", lyricDurs(evts), []string{durOf("B", 0, 3)})
	})
	// 设计之外补的子例：当前为兜底值时 0 才看得出用没用（宣告 0 与宣告未知的 0 无从区分）。换歌拍为过渡态、带别首的 200.000，
	// 重读 playing、0：兜底值不被时长 0 取代，宣告 200.000。
	t.Run("乙：时长为 0、当前为兜底值", func(t *testing.T) {
		src := &queueSource{reads: seq(guessHead(), []*cdp.PlayInfo{b("playing", 0.1, 0)}, bFrom(0.2, 0, 3))}
		evts := runQueue(t, readerOpts(dbRows(src, dbRow{0, "B", 0})), src)
		checkSeq(t, "all_lyrics", lyricDurs(evts), []string{durOf("A", 200, 3), durOf("B", 200, 3)})
	})
	t.Run("丙：换到 D 之后才给出 B 的", func(t *testing.T) {
		src := &queueSource{reads: seq([]*cdp.PlayInfo{b("playing", 0, 0), b("playing", 0.1, 0)}, bFrom(0.2, 0, 2),
			[]*cdp.PlayInfo{read("D", "playing", 0, 0), read("D", "playing", 0.1, 0)}, playingFrom("D", 0.2, 0, 5))}
		evts := runQueue(t, readerOpts(dbRows(src, dbRow{4, "B", 310047})), src)
		checkSeq(t, "all_lyrics", lyricDurs(evts), []string{durOf("B", 0, 3), durOf("D", 0, 3)})
	})
}

// outside 是队列外播放的读数：B 的 origin_hash 为 32 个 0、mix_song_id 为 M；条目为 X、32 个 0、N、200000（别的歌）。
func outside(status string, sec float64, entry bool) *cdp.PlayInfo {
	r := acap("B", zero32, "M", status, sec, 0)
	if entry {
		r = withEntry(r, "X", zero32, "N", "200000")
	}
	return r
}

// 第 15 条（反例）：队列外播放，条目核对不上。甲：没有读取者，重读带队列；乙：有读取者、本地不回结果、在线取词阻塞 3.05 s
// （3.35 s 完成，在两次轮询之间），等待期第一个探针（第 1 次读取）带队列，取词完成时没有在飞的探针、照常重读，重读不再带。两例都
// 宣告 0；其后 30 拍内没有补发；带队列的读恰一次。
func TestAcapOutsideQueue(t *testing.T) {
	t.Run("甲：没有读取者", func(t *testing.T) {
		reads := []*cdp.PlayInfo{outside("playing", 0, false), outside("playing", 0.1, true)}
		for i := range 30 {
			reads = append(reads, outside("playing", 0.2+0.1*float64(i), false))
		}
		src := &queueSource{reads: reads}
		evts := runQueue(t, durOpts(), src)
		checkSeq(t, "all_lyrics", lyricDurs(evts), []string{durOf("B", 0, 3)})
		checkQueued(t, src, 1)
	})
	t.Run("乙：等待期带队列", func(t *testing.T) {
		reads := []*cdp.PlayInfo{outside("playing", 0, false), outside("playing", 0.1, true)}
		for i := range 70 {
			reads = append(reads, outside("playing", 0.2+0.1*float64(i), false))
		}
		src := &queueSource{reads: reads}
		o := awaitOpts()
		o.fetch = func(*KuGouPlayer, string) ([]klyric.Line, error) {
			time.Sleep(3050 * time.Millisecond)
			return threeLines(), nil
		}
		evts := runQueue(t, o, src)
		checkSeq(t, "all_lyrics", lyricDurs(evts), []string{durOf("B", 0, 3)})
		checkQueued(t, src, 1)
	})
}

// 第 16 条：带队列的读读到过渡态（设计审第 1 轮第 1 条）。
//   - 甲：B 换歌拍 playing 0、0 → 重读（带队列）stopped、进度 0.1、0，带条目 C、310047 → playing 0.2 起 10 拍、0。宣告 310.047；
//     此后不再带队列；没有补发。
//   - 乙（反例）：同甲，而条目为上一首的（hash、origin、mix 都对不上，index 未跟上）：宣告 0，此后不再带队列，没有补发。
//   - 丙：会话第一首、启动恢复：换歌拍、重读（带队列）与其后 10 拍都是 B 的停止归零读数，重读带条目 C、310047。paused、宣告
//     310.047 与当前行，此后没有事件（推算位置在开头，不判播完）。
func TestAcapQueuedTransient(t *testing.T) {
	for _, c := range []struct {
		name   string
		reread *cdp.PlayInfo
		want   float64
	}{
		{"甲", bEntry("stopped", 0.1, 0, "310047"), 310.047},
		{"乙", withEntry(b("stopped", 0.1, 0), "P", "Q", "R", "250000"), 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			src := &queueSource{reads: seq([]*cdp.PlayInfo{b("playing", 0, 0), c.reread}, bFrom(0.2, 0, 10))}
			evts := runQueue(t, durOpts(), src)
			checkSeq(t, "all_lyrics", lyricDurs(evts), []string{durOf("B", c.want, 3)})
			checkQueued(t, src, 1)
		})
	}
	t.Run("丙：启动恢复", func(t *testing.T) {
		src := &queueSource{reads: seq([]*cdp.PlayInfo{bStopZero(), withEntry(bStopZero(), "C", "C", "M", "310047")}, repeat(10, bStopZero()))}
		sum := durSummary(runQueue(t, durOpts(), src))
		checkSeq(t, "全部事件", sum, []string{pausedOf("B"), lyricsOf("B", 310.047, 0, 3), lineOf(0, "一", 0, 310.047)})
		checkQueued(t, src, 1)
	})
}

// 第 17 条：每首一次与复位：B（整首 0、条目核对不上）→ D（同）：各恰一次。B → {"status":"0"} → B：清空之后再恰一次。
func TestAcapQueueOncePerSong(t *testing.T) {
	miss := func(r *cdp.PlayInfo) *cdp.PlayInfo { return withEntry(r, "P", "Q", "R", "250000") }
	t.Run("换歌", func(t *testing.T) {
		src := &queueSource{reads: seq([]*cdp.PlayInfo{b("playing", 0, 0), miss(b("playing", 0.1, 0))}, bFrom(0.2, 0, 2),
			[]*cdp.PlayInfo{read("D", "playing", 0, 0), miss(read("D", "playing", 0.1, 0))}, playingFrom("D", 0.2, 0, 2))}
		runQueue(t, durOpts(), src)
		checkQueued(t, src, 1, 5)
	})
	t.Run("清空", func(t *testing.T) {
		src := &queueSource{reads: seq([]*cdp.PlayInfo{b("playing", 0, 0), miss(b("playing", 0.1, 0))}, bFrom(0.2, 0, 2),
			[]*cdp.PlayInfo{noSong(), b("playing", 0, 0), miss(b("playing", 0.1, 0))}, bFrom(0.2, 0, 2))}
		runQueue(t, durOpts(), src)
		checkQueued(t, src, 1, 6)
	})
}

// 第 18 条：补发上限：有读取者；带队列的那一次回复没有队列，宣告 0 → 本地库 292000 → 本地库 292937 → 本首 292.000 → 本首
// 292.937 → 各值重复 3 拍。补发恰四次，依次 292.000、292.937、292.000、292.937。
func TestAcapResendLimit(t *testing.T) {
	src := &queueSource{reads: seq([]*cdp.PlayInfo{b("playing", 0, 0), b("playing", 0.1, 0)}, bFrom(0.2, 0, 6),
		bFrom(0.8, 292.000, 3), bFrom(1.1, 292.937, 3))}
	evts := runQueue(t, readerOpts(dbRows(src, dbRow{2, "B", 292000}, dbRow{5, "B", 292937})), src)
	checkSeq(t, "all_lyrics", lyricDurs(evts), []string{
		durOf("B", 0, 3), durOf("B", 292.000, 3), durOf("B", 292.937, 3), durOf("B", 292.000, 3), durOf("B", 292.937, 3),
	})
}

// 第 19 条（反例，备选丙）：本首有效之后不借：宣告本首的 277.000（换歌拍与重读都是整秒）→ 本地库 {A, 277968} ×5。没有补发；
// 带队列的读 0 次。
func TestAcapOwnWholeNotBorrowed(t *testing.T) {
	src := &queueSource{reads: seq([]*cdp.PlayInfo{read("A", "playing", 0, 277.000), read("A", "playing", 0.1, 277.000)}, playingFrom("A", 0.2, 277.000, 5))}
	evts := runQueue(t, readerOpts(dbRows(src, dbRow{2, "A", 277968})), src)
	checkSeq(t, "all_lyrics", lyricDurs(evts), []string{durOf("A", 277.000, 3)})
	checkQueued(t, src)
}

// 设计之外补的一例（4.4 第 1 条「宣告之后看会话的」）：兜底值带到了宣告之后。guessHead，B 的换歌拍读取者即回取消关联（不重读），
// 宣告 200.000（兜底值）→ 宣告之后第一拍（第 4 次读取）带队列，playing 0.2、0，带条目 C、310047 → 3 拍。借来的值取代兜底值，补发
// 310.047。宣告之后本首的值仍照 #288 只按级别取代（durationlate_test.go 第 3 条丁：兜底的 200.000 不被同级的 338.000 取代）。
func TestAcapGuessAfterAnnounce(t *testing.T) {
	src := &queueSource{reads: seq(guessHead(), []*cdp.PlayInfo{bEntry("playing", 0.2, 0, "310047")}, bFrom(0.3, 0, 3))}
	o := readerOpts(nil)
	o.local = map[string][]reply{"B": {{0, assoc.Result{Hash: "B", Kind: assoc.KindUnassociated}}}}
	evts := runQueue(t, o, src)
	checkSeq(t, "all_lyrics", lyricDurs(evts), []string{durOf("A", 200, 3), durOf("B", 200, 0), durOf("B", 310.047, 0)})
	checkQueued(t, src, 4)
}

// 设计之外补的一例（代码审第 1 轮）：同一拍里借来的值取代兜底值、本首的值又把秒数换回原值，不补发。同上，但 B 的换歌拍带的是
// 本首的 280.111（过渡态，兜底值）→ 宣告 280.111 → 宣告之后第一拍带队列，playing 0.2、280.111，带条目 280058 → 3 拍。借来的
// 280.058 先取代兜底值，本首的 280.111 随即取代它，本拍最终秒数与宣告的相同：B 的 all_lyrics 恰一条。
func TestAcapSameTickRoundTrip(t *testing.T) {
	head := guessHead()
	head[3] = b("stopped", 100.2, 280.111)
	src := &queueSource{reads: seq(head, []*cdp.PlayInfo{bEntry("playing", 0.2, 280.111, "280058")}, bFrom(0.3, 280.111, 3))}
	o := readerOpts(nil)
	o.local = map[string][]reply{"B": {{0, assoc.Result{Hash: "B", Kind: assoc.KindUnassociated}}}}
	evts := runQueue(t, o, src)
	checkSeq(t, "all_lyrics", lyricDurs(evts), []string{durOf("A", 200, 3), durOf("B", 280.111, 0)})
	checkQueued(t, src, 4)
}

// 第 20 条：借到精确值之后不再带队列：第 3 条之后 30 拍。带队列的读仍恰一次。
func TestAcapNoQueueAfterBorrowedExact(t *testing.T) {
	src := &queueSource{reads: zeroWithEntry(35)}
	evts := runQueue(t, durOpts(), src)
	checkSeq(t, "all_lyrics", lyricDurs(evts), []string{durOf("B", 310.047, 3)})
	checkQueued(t, src, 1)
}

// ── 7.5 与 #287 ──

// announced 是第 21～25 条的开头：B 换歌拍 playing sec、0 → 重读 playing sec、0，带条目 C、dur → 宣告借来的 dur。
func announced(sec float64, dur string) []*cdp.PlayInfo {
	return []*cdp.PlayInfo{b("playing", sec, 0), bEntry("playing", sec, 0, dur)}
}

// 第 21 条：借来值、播完（我的未来不是梦）：宣告借来的 310.047 → playing 至 309.9 → 停止归零读数（hash 回落为 C）×5。当拍
// waiting_song 与恰一条 clear_song_data；没有 C 的宣告。现行：不清空，按换歌宣告 C。
func TestAcapBorrowedFinished(t *testing.T) {
	src := &queueSource{reads: seq(announced(309.6, "310047"), bFrom(309.7, 0, 3), repeat(5, bFallback()))}
	evts := runQueue(t, durOpts(), src)
	checkFinished(t, clearSummary(evts), playingOf("B"))
	checkSeq(t, "all_lyrics", lyricDurs(evts), []string{durOf("B", 310.047, 3)})
}

// 第 22 条：借来值比实长长 79 ms：借来 292.545，playing 至 292.4 → 停止归零读数。清空。
func TestAcapBorrowedLongerFinished(t *testing.T) {
	src := &queueSource{reads: seq(announced(292.2, "292545"), bFrom(292.3, 0, 2), repeat(5, bStopZero()))}
	checkFinished(t, clearSummary(runQueue(t, durOpts(), src)), playingOf("B"))
}

// 第 23 条：借来值比实长短 53 ms：借来 280.058，playing 280.0、280.08、280.11 → 停止归零读数。没有 playback_resume；清空。
func TestAcapBorrowedShorterFinished(t *testing.T) {
	src := &queueSource{reads: seq(announced(279.9, "280058"),
		[]*cdp.PlayInfo{b("playing", 280.0, 0), b("playing", 280.08, 0), b("playing", 280.11, 0)}, repeat(5, bStopZero()))}
	checkFinished(t, clearSummary(runQueue(t, durOpts(), src)), playingOf("B"))
}

// 第 24 条（反例）：中途的停止归零读数：借来 310.047，playing 150.0 → 停止归零读数 ×2 → playing 150.3。不清空，照 #207。
func TestAcapBorrowedMidStopZero(t *testing.T) {
	src := &queueSource{reads: seq(announced(149.9, "310047"), []*cdp.PlayInfo{b("playing", 150.0, 0)}, repeat(2, bStopZero()),
		bFrom(150.3, 0, 3))}
	checkSeq(t, "状态与清空", pick(clearSummary(runQueue(t, durOpts(), src))), []string{playingOf("B")})
}

// 第 25 条：进度上限。甲：借来 310.047 → playing 10.1 → 5000 → 10.3：没有 playback_resume。乙：有读取者，宣告 0（带队列的那
// 一次回复没有队列）→ playing 10.1 → playing 5000，同一拍本地库给出 {B, 310047} → playing 10.3：没有 playback_resume。现行
// （时长 0）：两条。
func TestAcapBorrowedProgressBound(t *testing.T) {
	tail := []*cdp.PlayInfo{b("playing", 10.1, 0), b("playing", 5000, 0), b("playing", 10.3, 0)}
	t.Run("甲：条目", func(t *testing.T) {
		src := &queueSource{reads: seq(announced(10.0, "310047"), tail)}
		checkSeq(t, "暂停恢复", only(durSummary(runQueue(t, durOpts(), src)), player.EventPlaybackResume), nil)
	})
	t.Run("乙：本地库与 5000 同拍", func(t *testing.T) {
		src := &queueSource{reads: seq([]*cdp.PlayInfo{b("playing", 10.0, 0), b("playing", 10.0, 0)}, tail)}
		evts := runQueue(t, readerOpts(dbRows(src, dbRow{3, "B", 310047})), src)
		checkSeq(t, "暂停恢复", only(durSummary(evts), player.EventPlaybackResume), nil)
	})
}

// toEnd 是第 31、32 条的开头：有读取者；B 换歌拍 playing 309.6、0 → 重读（带队列，回复没有队列）同 → playing 309.7 至 309.9、0
// （第 2～4 次读取，本地库一直没有值）。
func toEnd() []*cdp.PlayInfo {
	return seq([]*cdp.PlayInfo{b("playing", 309.6, 0), b("playing", 309.6, 0)}, bFrom(309.7, 0, 3))
}

// 第 31、32 条：本地库的值与首个停止归零读数（第 5 次读取）同拍就绪：同一 hash 与 hash 回落为 C 两例都当拍 waiting_song 与恰一条
// clear_song_data；没有 playback_resume；回落子例没有 C 的宣告（all_lyrics 恰一条）。
func TestAcapLocalReadyAtStopZero(t *testing.T) {
	for _, c := range []struct {
		name string
		end  *cdp.PlayInfo
	}{
		{"第 31 条：同一 hash", bStopZero()},
		{"第 32 条：hash 回落为 origin_hash", bFallback()},
	} {
		t.Run(c.name, func(t *testing.T) {
			src := &queueSource{reads: seq(toEnd(), repeat(5, c.end))}
			evts := runQueue(t, readerOpts(dbRows(src, dbRow{5, "B", 310047})), src)
			checkFinished(t, clearSummary(evts), playingOf("B"))
			checkSeq(t, "all_lyrics", lyricDurs(evts), []string{durOf("B", 0, 3)})
		})
	}
}

// 第 33 条：条目随首个停止归零读数到来：有读取者；B 换歌拍 playing 309.7、0，换歌拍时读取者即回取消关联（不重读），宣告 0 →
// 宣告之后第一拍（带队列）为停止归零读数，带条目 C、310047 → 停止归零读数 ×4。当拍 waiting_song 与清空；没有 playback_resume。
func TestAcapEntryAtStopZero(t *testing.T) {
	src := &queueSource{reads: seq([]*cdp.PlayInfo{b("playing", 309.7, 0), withEntry(bStopZero(), "C", "C", "M", "310047")}, repeat(4, bStopZero()))}
	o := readerOpts(nil)
	o.local = map[string][]reply{"B": {{0, assoc.Result{Hash: "B", Kind: assoc.KindUnassociated}}}}
	checkFinished(t, clearSummary(runQueue(t, o, src)), playingOf("B"))
	checkQueued(t, src, 1)
}

// 第 34 条：等待期：有读取者、本地不回结果、在线取词阻塞 3 s；B 换歌拍 playing 309.6、0 → 等待期 playing 309.7、0（等待期第一个
// 探针带队列，条目核对不上）→ 停止归零读数（hash 为 B），假读取者在这一次读取（第 2 次）时给出 {B, 310047} → 其后读不到（nil）。
// 在取词完成标记之前 waiting_song 与清空；没有 B 的 all_lyrics。其后写 nil 而不写停止归零读数：后者的话，借来值晚一拍采用时
// 下一个停止归零读数照样判出播完、只晚 0.1 s，「当拍」看不出。
func TestAcapLocalReadyAtStopZeroDuringFetch(t *testing.T) {
	src := &queueSource{reads: seq([]*cdp.PlayInfo{b("playing", 309.6, 0), withEntry(b("playing", 309.7, 0), "P", "Q", "R", "250000"),
		bStopZero()}, repeat(40, nil))}
	o := awaitOpts()
	o.queue = dbRows(src, dbRow{2, "B", 310047})
	sum := clearSummary(runQueue(t, o, src))
	checkSeq(t, "状态、清空、取词完成与歌词", pick(sum, kugouFetchDone, player.EventAllLyrics),
		[]string{playingOf("B"), waitingSong, player.EventClearSongData, kugouFetchDone})
	checkQueued(t, src, 1)
}

// 第 35 条：取词后的重读：没有读取者；B 换歌拍 playing 309.8、0 → 重读（带队列）为停止归零读数，带条目 C、310047 → 停止归零读数
// ×4。不发 B 的 all_lyrics；下一拍 waiting_song 与清空。
func TestAcapEntryAtStopZeroOnReread(t *testing.T) {
	src := &queueSource{reads: seq([]*cdp.PlayInfo{b("playing", 309.8, 0), withEntry(bStopZero(), "C", "C", "M", "310047")}, repeat(4, bStopZero()))}
	evts := runQueue(t, durOpts(), src)
	checkFinished(t, clearSummary(evts), playingOf("B"))
	checkSeq(t, "all_lyrics", lyricDurs(evts), nil)
}
