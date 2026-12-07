package applemusic

// 本文件离线验证 Apple Music 精确模式会话（preciseSession）与失配降级接线（设计 §4、§5、§6、§7.1）：
//   1. 抗静音与 UIPos 停更不误判暂停（#272）；
//   2. 暂停中切歌直接报 paused 零假 playing，随后恢复发单次 playback_resume（#272）；
//   3. 冷启动暂停态当拍宣告、UIStateNoSong 当拍清屏、持续 UIStateIndeterminate 满 2s 清屏；
//   4. 停播三标志全 0 满 200ms 先发 waiting_song/no_song 后发 clear_song_data，跨曲 1 拍瞬态过滤（#231）；
//   5. 已宣告 playing 后连续 UIStateIndeterminate 满 5s / 占位态满 6s 撤销 playing 并清屏，恢复后重宣告；
//   6. 暂停中同行内拖动（10.2s→12.2s）与跨行拖动（10.2s→9.7s）更新位置推 lyric_update 且无 playback_resume，
//      播放中 CMTimebase 拖动当拍发 playback_resume + 目标行，以及播放中回拖/暂停未满 300ms 拖回首句前恢复清旧行与去重边界（#235）；
//   7. 复用共用 ttmlTracker 归属核心并叠加三项增量门控（!HasLyricsInfo 零扫、在线空 lyric-id、adam-id 归属键）（#186）；
//   8. 本地无歌手音频当拍宣告、本地原图封面 0.3s 退避重试与切歌取消旧任务防串图（#186）；
//   9. openPrecise 失败回退 legacy 会话认歌推词，以及 preciseSession RUM 全链路与 FlushRUM 结算；
//  10. 可选 Artwork.Uri 模板失配时局部回退过滤占位图后的 PropStore 封面、退避重试、staleCover 拦截与正常模式零堆扫（#272）；
//  11. 本地文件跳转瞬态暂停 350ms 去抖、尾奏歌曲无下界、配词后停扫预取与 docKept 异长隔离、慢缓冲 awaitingDur 原地升级（#272/#186）。
//
// 变异自证（均已逐条注入实测变红，恢复后全绿）：
//   1. announceTrack 将 s.playing 改回恒为 true（暂停切歌起手发 playing）→ TestPreciseSessionSwitchSongWhilePausedStaysPaused 红（got [playing]）；
//   2. onIndeterminate 去掉 5s 撤销 playing 门禁 → TestPreciseSessionIndeterminateTimeoutExitsPlaying 红（两个 5s 子用例均 got []）；
//   3. announceTrack 去掉 s.hasLyricsInfo 门控仍调 ScanTTML → TestPreciseSessionLyricsGatesAndNoCrossTrackPollution 红（got 1 次扫描）；
//   4. runSession 在 openPrecise 返回 error 时直接 return（去掉回退 legacy 分支）→ TestRunSessionFallsBackToLegacyWhenOpenPreciseFails 红（got []）；
//   5. ttmlTracker.allowPreAttach 改回仅放行 trackSeq <= 1 → TestTTMLTrackerAllowPreAttachLegacyZeroAndPreciseDelayed 与 TestPreciseSessionDelayedFirstScanBaseline 红；
//   6. ttmlTracker.allowPreAttach 去掉 trackSeq <= firstScanSeq 限制 → TestPreciseSessionDelayedFirstScanBaseline 红（撤销后切到 C 与清屏重播均误认领 0x5200）；
//   7. ttmlTracker.revokeAdopted 撤销时不清理 docKept 或不置回 preAttachOwner → TestTTMLTrackerAllowPreAttachLegacyZeroAndPreciseDelayed 与 TestPreciseSessionDelayedFirstScanBaseline 红；
//   8. stepTrack 的 pclkSeek 分支去掉 emitPreFirstLineClear → TestPreciseSessionSeekAndResumeBeforeFirstLineClearsOldLine 红（播放中回拖子用例 got []）；
//   9. stepTrack 的 pclkResume 分支去掉 emitPreFirstLineClear → TestPreciseSessionSeekAndResumeBeforeFirstLineClearsOldLine 红（暂停未满 300ms 快拖恢复子用例 got []）；
//  10. stepTrack 的 pclkResume 分支去掉 && s.hadPositiveLine → TestPreciseSessionSeekAndResumeBeforeFirstLineClearsOldLine 红（已清行再恢复与首句前从未输出两子用例均多发 index:-1）；
//  11. emitPreFirstLineClear 去掉 s.hadPositiveLine = false → TestPreciseSessionSeekAndResumeBeforeFirstLineClearsOldLine 红（暂停拖回已清行后再恢复重复发 index:-1）；
//  12. runPrecisePropStoreCoverJob 去掉 !mem.IsPlaceholderCover(raw) → TestPreciseSessionArtworkFallbackPropStore 红（占位图子用例直接发出带图 song_info_update 且仅扫描 1 次）；
//  13. maybeStartCover 去掉 s.isStaleFallbackCover(np, h, now) 拦截 → TestPreciseSessionArtworkFallbackPropStore 红（跨歌异专辑旧图在 coverHold 内被误发）；
//  14. resetTrackState 去掉调用 recordPrevCover 记录 prevCover/prevAlbum → TestPreciseSessionArtworkFallbackPropStore 红（清屏后重播异专辑曲目残留旧图未被拦截）；
//  15. prepareCoverForTrack 忽略 fallback 无条件置 artworkFallback = (artURI == "") → TestPreciseSessionArtworkFallbackPropStore 红（正常模式无图曲误调 ScanNowPlaying）；
//  16. maybeStartCover 改回仅挑单份 best（不收集去重有序候选列表）→ TestPreciseSessionArtworkFallbackPropStore 红（同拍双副本先占位图后真图被占位图遮蔽）；
//  17. recordPrevCover 去掉 s.coverAlbum 兜底仅取 s.album → TestPreciseSessionArtworkFallbackPropStore 红（UISnapshot 无 Album 仅 PropStore 带 Album 时同专辑同图被误拦）；
//  18. mem.IsPlaceholderCover 去掉包围盒与 32×32 音符模板轮廓匹配（仅留灰度占比）→ TestPreciseSessionArtworkFallbackPropStore 红（极简灰黑方块封面被误杀拒发）；
//  19. pickTTML 对 mine 分支加回 diff >= 0（bodyDur >= DurSec）下界 → TestPreciseSessionOutroSongAndLongPlaybackPrefetch 红（尾奏歌曲 bodyDur=192 < DurSec=202 未采用歌词）；
//  20. stepTrack 恢复 !needLyrics 期间每 5s 预探扫 ScanTTML → TestPreciseSessionOutroSongAndLongPlaybackPrefetch 红（180s 内 ScanTTML 期望 2 次，got 38 次）；
//  21. isTrackChanged 去掉 awaitingDur 原地升级（按 canPos != s.canPos 改走重新 announceTrack）→ TestPreciseSessionSlowAudioBufferUpgradesInPlaceWithKeptLyrics 红（tracksBegun 期望 2 got 3，且 4 个升级子用例二次宣告 song_info_update）；
//  22. HasDirectLyrics=true 分支仍调 ScanTTML → TestPreciseSessionMidSongColdStartOutroDirectTTML、TestPreciseSessionDirectLyricsStateMatrixAndUpgrade 与 TestPreciseSessionSlowAudioBufferUpgradesInPlaceWithDirectLyrics 全部变红（got 1 次）；
//  23. directSnapImmediateNoLyrics 将 LyricsState=5 判为立即无词 → TestPreciseSessionDirectLyricsStateMatrixAndUpgrade/4/State5_NoLyricsPlaceholderTrack 变红（提前发 index:-1）。

import (
	"bytes"
	"errors"
	"image"
	"image/color"
	"image/png"
	"math"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"Metabox-Nexus-PlayerCap/player"
	"Metabox-Nexus-PlayerCap/player/applemusic/mem"
)

type fakeArtworkEntry struct {
	data []byte
	mime string
	ok   bool
}

type fakePreciseSource struct {
	mu                  sync.Mutex
	valid               bool
	closed              bool
	uiSnap              mem.UISnapshot
	uiErr               error
	clockSample         mem.AgentClockSample
	clockFn             func(playing bool, uiPosSec, durSec, qpcSec float64) mem.AgentClockSample
	qpcSec              float64
	ttmlDocs            []mem.TTMLDoc
	ttmlErr             error
	scanTTMLCalls       int
	nowPlayings         []mem.NowPlaying
	nowPlayingErr       error
	scanNowPlayingCalls int
	invalidateTBCalls   int
	artworks            map[string]fakeArtworkEntry
	readArtworkCalls    int
	// artHook 若非 nil，在 ReadArtwork 读出结果前调用（用于门控切歌并发场景）
	artHook func(uri string)
}

func newFakePreciseSource() *fakePreciseSource {
	return &fakePreciseSource{
		valid:    true,
		artworks: make(map[string]fakeArtworkEntry),
	}
}

func (f *fakePreciseSource) Valid() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.valid
}

func (f *fakePreciseSource) Close() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
}

func (f *fakePreciseSource) ReadUI(time.Time) (mem.UISnapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.uiSnap, f.uiErr
}

func (f *fakePreciseSource) ReadAgentClock(playing bool, uiPosSec, durSec, qpcSec float64) mem.AgentClockSample {
	f.mu.Lock()
	fn := f.clockFn
	sample := f.clockSample
	f.mu.Unlock()
	if fn != nil {
		return fn(playing, uiPosSec, durSec, qpcSec)
	}
	return sample
}

func (f *fakePreciseSource) InvalidateTB() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.invalidateTBCalls++
}

func (f *fakePreciseSource) QPCSec() float64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.qpcSec
}

func (f *fakePreciseSource) ScanTTML() ([]mem.TTMLDoc, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.scanTTMLCalls++
	if f.ttmlErr != nil {
		return nil, f.ttmlErr
	}
	return slices.Clone(f.ttmlDocs), nil
}

func (f *fakePreciseSource) ScanNowPlaying() ([]mem.NowPlaying, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.scanNowPlayingCalls++
	if f.nowPlayingErr != nil {
		return nil, f.nowPlayingErr
	}
	out := make([]mem.NowPlaying, len(f.nowPlayings))
	for i, np := range f.nowPlayings {
		np.Cover = slices.Clone(np.Cover)
		np.Sig = slices.Clone(np.Sig)
		out[i] = np
	}
	return out, nil
}

func (f *fakePreciseSource) ReadArtwork(uri string) ([]byte, string, bool) {
	f.mu.Lock()
	f.readArtworkCalls++
	hook := f.artHook
	f.mu.Unlock()
	if hook != nil {
		hook(uri)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	ent, ok := f.artworks[uri]
	if !ok || !ent.ok {
		return nil, "", false
	}
	return slices.Clone(ent.data), ent.mime, true
}

func (f *fakePreciseSource) setUI(snap mem.UISnapshot) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.uiSnap = snap
	f.uiErr = nil
}

func (f *fakePreciseSource) setUIErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.uiErr = err
}

func (f *fakePreciseSource) setClock(s mem.AgentClockSample) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.clockSample = s
}

func (f *fakePreciseSource) setDocs(docs ...mem.TTMLDoc) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ttmlDocs = slices.Clone(docs)
}

func (f *fakePreciseSource) setArtwork(uri string, data []byte, mime string, ok bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.artworks[uri] = fakeArtworkEntry{data: slices.Clone(data), mime: mime, ok: ok}
}

func (f *fakePreciseSource) getScanTTMLCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.scanTTMLCalls
}

func (f *fakePreciseSource) setNowPlayings(list ...mem.NowPlaying) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]mem.NowPlaying, len(list))
	for i, np := range list {
		np.Cover = slices.Clone(np.Cover)
		np.Sig = slices.Clone(np.Sig)
		out[i] = np
	}
	f.nowPlayings = out
	f.nowPlayingErr = nil
}

func (f *fakePreciseSource) getScanNowPlayingCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.scanNowPlayingCalls
}

func (f *fakePreciseSource) getInvalidateTBCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.invalidateTBCalls
}

type preciseHarness struct {
	t           *testing.T
	p           *AppleMusicPlayer
	src         *fakePreciseSource
	s           *preciseSession
	now         time.Time
	evs         []player.Event
	manualCover bool
}

func newPreciseHarness(t *testing.T) *preciseHarness {
	t.Helper()
	t0 := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	h := &preciseHarness{
		t:   t,
		p:   New(0, 50),
		src: newFakePreciseSource(),
		now: t0,
	}
	h.s = newPreciseSession(h.p, h.src, func() time.Time { return h.now })
	t.Cleanup(func() {
		close(h.s.coverEnd)
	})
	return h
}

func (h *preciseHarness) drain() {
	for {
		select {
		case e := <-h.p.Events():
			h.evs = append(h.evs, e)
		default:
			return
		}
	}
}

func (h *preciseHarness) settleCover() {
	if h.manualCover || !h.s.coverFly {
		return
	}
	select {
	case r := <-h.s.coverCh:
		h.s.coverCh <- r
	case <-time.After(5 * time.Second):
		h.t.Fatal("封面异步任务 5s 内未送回结果")
	}
}

func (h *preciseHarness) tickAt(at time.Time) {
	h.now = at
	h.s.tick()
	h.settleCover()
	h.drain()
}

func (h *preciseHarness) advance(d, dt time.Duration) {
	for end := h.now.Add(d); !h.now.After(end); h.now = h.now.Add(dt) {
		h.s.tick()
		h.settleCover()
		h.drain()
		if h.now.Equal(end) {
			break
		}
	}
}

func (h *preciseHarness) mark() int { return len(h.evs) }

func (h *preciseHarness) since(from int) []player.Event { return h.evs[from:] }

func statusInfos(evs []player.Event) []*player.StatusInfo {
	var out []*player.StatusInfo
	for _, e := range evs {
		if e.Type == player.EventStatusUpdate {
			if si, ok := e.Data.(*player.StatusInfo); ok {
				out = append(out, si)
			}
		}
	}
	return out
}

func lyricUpdates(evs []player.Event) []*player.LyricUpdate {
	var out []*player.LyricUpdate
	for _, e := range evs {
		if e.Type == player.EventLyricUpdate {
			if lu, ok := e.Data.(*player.LyricUpdate); ok {
				out = append(out, lu)
			}
		}
	}
	return out
}

func pauses(evs []player.Event) []*player.PlaybackTimeInfo {
	var out []*player.PlaybackTimeInfo
	for _, e := range evs {
		if e.Type == player.EventPlaybackPause {
			if pt, ok := e.Data.(*player.PlaybackTimeInfo); ok {
				out = append(out, pt)
			}
		}
	}
	return out
}

func playingSnap(qid uint64, name, artist string, pos, dur float64) mem.UISnapshot {
	return mem.UISnapshot{
		Kind:            mem.UIStateHasItem,
		IsPlaying:       true,
		CanPause:        true,
		CanStop:         true,
		PlayQueueItemID: qid,
		Name:            name,
		Artist:          artist,
		CanBePositioned: true,
		UIPosSec:        pos,
		DurSec:          dur,
		HasDirectLyrics: false,
	}
}

func pausedSnap(qid uint64, name, artist string, pos, dur float64) mem.UISnapshot {
	return mem.UISnapshot{
		Kind:            mem.UIStateHasItem,
		IsPlaying:       false,
		CanPlay:         true,
		CanStop:         true,
		PlayQueueItemID: qid,
		Name:            name,
		Artist:          artist,
		CanBePositioned: true,
		UIPosSec:        pos,
		DurSec:          dur,
		HasDirectLyrics: false,
	}
}

// TestPreciseSessionMuteAndStalledUIPosNoFalsePause 验证 #272：
// 放歌中静音且 UIPosSec 停更 4s，但 CanPause=1（IsPlaying=true）时零 playback_pause，状态恒 playing，
// 且周期发出 position_sample。
func TestPreciseSessionMuteAndStalledUIPosNoFalsePause(t *testing.T) {
	h := newPreciseHarness(t)
	h.src.setUI(playingSnap(101, "夜曲", "周杰伦", 10, 220))
	h.src.setClock(mem.AgentClockSample{Kind: mem.AgentClockNone})

	// 首拍宣告
	h.tickAt(h.now)
	if got := statuses(h.evs); !slices.Equal(got, []string{"playing"}) {
		t.Fatalf("首拍应报 playing，got %v", got)
	}

	// UIPosSec 卡在 10s 持续 4s（随后 5.5s 触发第二条 position_sample），CanPause 恒为 1
	from := h.mark()
	for i := 1; i <= 110; i++ {
		tNow := h.now.Add(50 * time.Millisecond)
		// 前 4s (80 拍) UIPosSec 恒 10s 停更；之后在第 4.5s 更新到 14s
		if i == 90 {
			h.src.setUI(playingSnap(101, "夜曲", "周杰伦", 14, 220))
		}
		h.tickAt(tNow)
	}

	seg := h.since(from)
	if n := count(seg, player.EventPlaybackPause); n != 0 {
		t.Fatalf("UIPos 停更 4s 且 CanPause=1 时不得发假 playback_pause，got %d", n)
	}
	for _, st := range statuses(seg) {
		if st != "playing" {
			t.Fatalf("播放期间状态应恒为 playing，却出现 %q", st)
		}
	}
	if n := count(h.evs, player.EventPositionSample); n < 2 {
		t.Fatalf("播放超过 5s 应周期发出 position_sample（至少 2 条），got %d", n)
	}
}

// TestPreciseSessionSwitchSongWhilePausedStaysPaused 验证 #272：
// 暂停中切歌直接宣告新歌并报 paused（零假 playing），随后 CanPause=1 恢复播放发单次 playback_resume + playing。
func TestPreciseSessionSwitchSongWhilePausedStaysPaused(t *testing.T) {
	h := newPreciseHarness(t)
	h.src.setUI(playingSnap(1, "第一首", "歌手A", 30, 200))
	h.tickAt(h.now)

	// 暂停第一首（同曲 playing -> paused 需满 precisePauseDebounce 才确认真暂停）
	h.src.setUI(pausedSnap(1, "第一首", "歌手A", 30, 200))
	h.tickAt(h.now.Add(50 * time.Millisecond))
	h.tickAt(h.now.Add(precisePauseDebounce))

	// 暂停中切到第二首（DurSec=210, UIPosSec=0, CanPlay=1, IsPlaying=false）
	invBefore := h.src.getInvalidateTBCalls()
	fromSwitch := h.mark()
	h.src.setUI(pausedSnap(2, "第二首", "歌手B", 0, 210))
	h.tickAt(h.now.Add(50 * time.Millisecond))
	h.tickAt(h.now.Add(50 * time.Millisecond))
	if h.src.getInvalidateTBCalls() <= invBefore {
		t.Fatalf("换歌宣告前必须调用 src.InvalidateTB() 防止串用旧曲 CMTimebase")
	}

	seg := h.since(fromSwitch)
	if si := songInfos(seg); len(si) != 1 || si[0].Name != "第二首" {
		t.Fatalf("暂停切歌应立即宣告第二首，got %+v", si)
	}
	if al := allLyrics(seg); len(al) != 1 || al[0].Duration != 210 || al[0].Position != 0 {
		t.Fatalf("暂停切歌应发新歌 all_lyrics(dur=210,pos=0)，got %+v", al)
	}
	if got := statuses(seg); !slices.Equal(got, []string{"paused"}) {
		t.Fatalf("暂停切歌只能报 paused（绝不得先报 playing），got %v", got)
	}
	if count(seg, player.EventPlaybackResume) != 0 {
		t.Fatalf("暂停切歌未点播放不得发 playback_resume")
	}

	// 用户点播放（CanPause=1, IsPlaying=true）
	fromResume := h.mark()
	h.src.setUI(playingSnap(2, "第二首", "歌手B", 0.1, 210))
	h.tickAt(h.now.Add(50 * time.Millisecond))

	resSeg := h.since(fromResume)
	if n := count(resSeg, player.EventPlaybackResume); n != 1 {
		t.Fatalf("恢复播放应发单次 playback_resume，got %d", n)
	}
	if got := statuses(resSeg); !slices.Equal(got, []string{"playing"}) {
		t.Fatalf("恢复播放应报 playing，got %v", got)
	}
}

// TestPreciseSessionColdStartPausedAndEmpty 验证冷启动三类首拍行为：
// 1) 冷启动暂停态当拍宣告并报 paused；
// 2) 冷启动 UIStateNoSong 当拍报 waiting_song/no_song + clear_song_data；
// 3) 冷启动持续 UIStateIndeterminate 满 2s 报 waiting_song/no_song + clear_song_data（满 2s 前不报）。
func TestPreciseSessionColdStartPausedAndEmpty(t *testing.T) {
	t.Run("冷启动暂停态当拍宣告报paused", func(t *testing.T) {
		h := newPreciseHarness(t)
		h.src.setUI(pausedSnap(11, "晴天", "周杰伦", 42, 269))
		h.tickAt(h.now)

		if si := songInfos(h.evs); len(si) != 1 || si[0].Title != "周杰伦 - 晴天" {
			t.Fatalf("冷启动暂停态应当拍宣告曲目，got %+v", si)
		}
		if got := statuses(h.evs); !slices.Equal(got, []string{"paused"}) {
			t.Fatalf("冷启动暂停态应当拍报 paused（不先闪 waiting_song 或 playing），got %v", got)
		}
		if count(h.evs, player.EventPositionSample) != 0 {
			t.Fatalf("暂停态不得发 position_sample")
		}
	})

	t.Run("冷启动UIStateNoSong当拍报waiting_song并清屏", func(t *testing.T) {
		h := newPreciseHarness(t)
		h.src.setUI(mem.UISnapshot{Kind: mem.UIStateNoSong})
		h.tickAt(h.now)
		h.tickAt(h.now.Add(100 * time.Millisecond)) // 不重复发

		sts := statusInfos(h.evs)
		if len(sts) != 1 || sts[0].Status != "waiting_song" || sts[0].Reason != player.ReasonNoSong {
			t.Fatalf("冷启动无歌应发单次 waiting_song/no_song，got %+v", sts)
		}
		if n := count(h.evs, player.EventClearSongData); n != 1 {
			t.Fatalf("冷启动无歌应紧跟单次 clear_song_data，got %d", n)
		}
		// 顺序：先状态后清屏
		if h.evs[0].Type != player.EventStatusUpdate || h.evs[1].Type != player.EventClearSongData {
			t.Fatalf("应严格先发 status_update 后发 clear_song_data，got %v, %v", h.evs[0].Type, h.evs[1].Type)
		}
	})

	t.Run("冷启动持续UIStateIndeterminate满2s报waiting_song并清屏", func(t *testing.T) {
		h := newPreciseHarness(t)
		h.src.setUI(mem.UISnapshot{Kind: mem.UIStateIndeterminate})
		t0 := h.now
		h.tickAt(t0)
		h.tickAt(t0.Add(1900 * time.Millisecond))
		if len(h.evs) != 0 {
			t.Fatalf("未满 2s 不应提前报无歌或清屏，got %d 条事件", len(h.evs))
		}
		h.tickAt(t0.Add(2000 * time.Millisecond))
		h.tickAt(t0.Add(2500 * time.Millisecond)) // 满 2s 后不重复发

		sts := statusInfos(h.evs)
		if len(sts) != 1 || sts[0].Status != "waiting_song" || sts[0].Reason != player.ReasonNoSong {
			t.Fatalf("满 2s 应发单次 waiting_song/no_song，got %+v", sts)
		}
		if n := count(h.evs, player.EventClearSongData); n != 1 {
			t.Fatalf("满 2s 应发单次 clear_song_data，got %d", n)
		}
		if h.evs[0].Type != player.EventStatusUpdate || h.evs[1].Type != player.EventClearSongData {
			t.Fatalf("应先发状态后发清屏，got %v, %v", h.evs[0].Type, h.evs[1].Type)
		}
	})

	t.Run("不可定位电台流当拍发index负1且零position_sample", func(t *testing.T) {
		h := newPreciseHarness(t)
		h.src.setUI(mem.UISnapshot{
			Kind:            mem.UIStateHasItem,
			IsPlaying:       true,
			CanStop:         true,
			PlayQueueItemID: 99,
			Name:            "Apple Music 1",
			Subtitle:        "Zane Lowe \u2014 Live Radio",
			IsRadio:         true,
			CanBePositioned: false,
			DurSec:          0,
		})
		t0 := h.now
		h.tickAt(t0)
		h.tickAt(t0.Add(6 * time.Second))

		if si := songInfos(h.evs); len(si) != 1 || si[0].Singer != "Zane Lowe" || si[0].Title != "Zane Lowe - Apple Music 1" {
			t.Fatalf("电台 Subtitle 按 em-dash 拆分歌手异常，got %+v", si)
		}
		if v := verdicts(h.evs); len(v) != 1 || v[0].Index != -1 || v[0].Position != 0 || v[0].Progress != 0 {
			t.Fatalf("电台流应当拍发 index:-1(pos=0,prog=0)，got %+v", v)
		}
		if n := count(h.evs, player.EventPositionSample); n != 0 {
			t.Fatalf("不可定位电台流绝不得发 position_sample，got %d", n)
		}
		if h.src.getScanTTMLCalls() != 0 {
			t.Fatalf("不可定位电台流不得调 ScanTTML")
		}
	})
}

// TestPreciseSessionStopAndTransientNullFiltered 验证 #231：
// 播完停下三标志全 0 满 200ms 先发 waiting_song/no_song 后发 clear_song_data；
// 跨曲 1 拍空指针瞬态不闪清屏；通道满时后续无歌拍补发 clear_song_data 且不重复发。
func TestPreciseSessionStopAndTransientNullFiltered(t *testing.T) {
	t.Run("跨曲1拍空指针瞬态不闪清屏", func(t *testing.T) {
		h := newPreciseHarness(t)
		h.src.setUI(playingSnap(1, "歌A", "歌手A", 199, 200))
		h.tickAt(h.now)

		from := h.mark()
		// 跨曲 1 拍（50ms）INowPlayingItem==0 三标志全 0，随后切入歌B
		h.src.setUI(mem.UISnapshot{Kind: mem.UIStateNoSong})
		h.tickAt(h.now.Add(50 * time.Millisecond))
		h.src.setUI(playingSnap(2, "歌B", "歌手B", 0, 180))
		h.tickAt(h.now.Add(50 * time.Millisecond))

		seg := h.since(from)
		if count(seg, player.EventClearSongData) != 0 {
			t.Fatalf("50ms 空指针瞬态不得闪发 clear_song_data")
		}
		for _, st := range statusInfos(seg) {
			if st.Status == "waiting_song" {
				t.Fatalf("50ms 空指针瞬态不得闪发 waiting_song")
			}
		}
		if si := songInfos(seg); len(si) != 1 || si[0].Name != "歌B" {
			t.Fatalf("瞬态后应正常宣告歌B，got %+v", si)
		}
	})

	t.Run("三标志全0满200ms确认停播先状态后清屏", func(t *testing.T) {
		h := newPreciseHarness(t)
		h.src.setUI(playingSnap(1, "歌A", "歌手A", 200, 200))
		h.tickAt(h.now)

		from := h.mark()
		tStop := h.now.Add(50 * time.Millisecond)
		h.src.setUI(mem.UISnapshot{Kind: mem.UIStateNoSong})
		h.tickAt(tStop)
		h.tickAt(tStop.Add(150 * time.Millisecond))
		if count(h.since(from), player.EventClearSongData) != 0 {
			t.Fatalf("未满 200ms 不应清屏")
		}
		h.tickAt(tStop.Add(200 * time.Millisecond))
		h.tickAt(tStop.Add(300 * time.Millisecond)) // 不重复发

		seg := h.since(from)
		if len(seg) != 2 || seg[0].Type != player.EventStatusUpdate || seg[1].Type != player.EventClearSongData {
			t.Fatalf("满 200ms 应依次发 [status_update, clear_song_data]，got %+v", seg)
		}
		st := seg[0].Data.(*player.StatusInfo)
		if st.Status != "waiting_song" || st.Reason != player.ReasonNoSong {
			t.Fatalf("停播状态应为 waiting_song/no_song，got %+v", st)
		}
	})

	t.Run("通道满时后续无歌拍补发clear_song_data且不重复", func(t *testing.T) {
		h := newPreciseHarness(t)
		h.src.setUI(playingSnap(1, "歌A", "歌手A", 200, 200))
		h.tickAt(h.now)

		// 填满 EventCh 只留 1 槽：让 status_update 入队而 clear_song_data 丢弃
		for len(h.p.EventCh) < cap(h.p.EventCh)-1 {
			h.p.EventCh <- player.Event{Type: "filler"}
		}
		tStop := h.now.Add(50 * time.Millisecond)
		h.src.setUI(mem.UISnapshot{Kind: mem.UIStateNoSong})
		h.now = tStop
		h.s.tick()
		h.now = tStop.Add(200 * time.Millisecond)
		h.s.tick()

		// 腾空通道，此时应已收到 waiting_song 但还没收到 clear_song_data
		var batch1 []player.Event
		for len(h.p.EventCh) > 0 {
			e := <-h.p.EventCh
			if e.Type != "filler" {
				batch1 = append(batch1, e)
			}
		}
		if len(batch1) != 1 || batch1[0].Type != player.EventStatusUpdate {
			t.Fatalf("首拍余 1 槽时应先发 status_update 并延后 clear_song_data，got %+v", batch1)
		}

		// 后续两拍无歌：只补发一次 clear_song_data，不重发 status_update
		h.tickAt(tStop.Add(250 * time.Millisecond))
		h.tickAt(tStop.Add(300 * time.Millisecond))
		if count(h.evs, player.EventClearSongData) != 1 {
			t.Fatalf("后续无歌拍应补发恰好 1 次 clear_song_data，got %d", count(h.evs, player.EventClearSongData))
		}
	})
}

// TestPreciseSessionIndeterminateTimeoutExitsPlaying 验证 Review Focus：
// 已宣告 playing 后连续 UIStateIndeterminate（含 ReadUI error）满 5s 必须撤销 playing，
// 先发 standby/metadata_unavailable 再发 clear_song_data，恢复后重新宣告；
// 占位态持续满 6s 同理撤销 playing 并清屏，换歌前 paused 时占位态保持 paused。
func TestPreciseSessionIndeterminateTimeoutExitsPlaying(t *testing.T) {
	t.Run("UIStateIndeterminate满5s撤销playing并恢复重宣告", func(t *testing.T) {
		h := newPreciseHarness(t)
		h.src.setUI(playingSnap(10, "稻香", "周杰伦", 15, 223))
		h.tickAt(h.now)
		if got := statuses(h.evs); !slices.Equal(got, []string{"playing"}) {
			t.Fatalf("前置：应报 playing，got %v", got)
		}

		from := h.mark()
		tFail := h.now.Add(50 * time.Millisecond)
		h.src.setUI(mem.UISnapshot{Kind: mem.UIStateIndeterminate})
		h.tickAt(tFail)
		h.tickAt(tFail.Add(4900 * time.Millisecond))
		if len(h.since(from)) != 0 {
			t.Fatalf("未满 5s 短暂抖动不应发状态或清屏，got %+v", h.since(from))
		}

		// 满 5s：必须撤销 playing，先发 standby/metadata_unavailable 后发 clear_song_data
		h.tickAt(tFail.Add(5000 * time.Millisecond))
		// 再过 3s 仍持续 Indeterminate，不得被 initGiveUp 覆盖成 waiting_song，也不得重复清屏
		h.tickAt(tFail.Add(8000 * time.Millisecond))

		seg := h.since(from)
		if len(seg) != 2 || seg[0].Type != player.EventStatusUpdate || seg[1].Type != player.EventClearSongData {
			t.Fatalf("满 5s 应仅发 [standby/metadata_unavailable, clear_song_data]，got %+v", seg)
		}
		st := seg[0].Data.(*player.StatusInfo)
		if st.Status != "standby" || st.Reason != player.ReasonMetadataUnavailable {
			t.Fatalf("期望 standby/metadata_unavailable，got %+v", st)
		}

		// 恢复有效快照后作为新曲目重新宣告
		fromRec := h.mark()
		h.src.setUI(playingSnap(10, "稻香", "周杰伦", 24, 223))
		h.tickAt(tFail.Add(8100 * time.Millisecond))
		recSeg := h.since(fromRec)
		if si := songInfos(recSeg); len(si) != 1 || si[0].Name != "稻香" {
			t.Fatalf("恢复后应重新宣告曲目，got %+v", si)
		}
		if got := statuses(recSeg); !slices.Equal(got, []string{"playing"}) {
			t.Fatalf("恢复后应重新报 playing，got %v", got)
		}
	})

	t.Run("ReadUI返回error同样计入5s退出playing", func(t *testing.T) {
		h := newPreciseHarness(t)
		h.src.setUI(playingSnap(11, "七里香", "周杰伦", 10, 299))
		h.tickAt(h.now)

		from := h.mark()
		tErr := h.now.Add(50 * time.Millisecond)
		h.src.setUIErr(errors.New("rpm failed"))
		h.tickAt(tErr)
		h.tickAt(tErr.Add(5000 * time.Millisecond))

		seg := h.since(from)
		if len(seg) != 2 || seg[0].Type != player.EventStatusUpdate || seg[1].Type != player.EventClearSongData {
			t.Fatalf("ReadUI 连续失败满 5s 应撤销 playing 并清屏，got %+v", seg)
		}
		st := seg[0].Data.(*player.StatusInfo)
		if st.Status != "standby" || st.Reason != player.ReasonMetadataUnavailable {
			t.Fatalf("期望 standby/metadata_unavailable，got %+v", st)
		}
	})

	t.Run("占位态满6s退出playing且不宣告占位标题", func(t *testing.T) {
		h := newPreciseHarness(t)
		h.src.setUI(playingSnap(12, "花海", "周杰伦", 20, 264))
		h.tickAt(h.now)

		from := h.mark()
		tPlace := h.now.Add(50 * time.Millisecond)
		h.src.setUI(mem.UISnapshot{
			Kind:          mem.UIStateHasItem,
			IsPlaying:     true,
			CanPause:      true,
			Name:          "正在连接…",
			IsPlaceholder: true,
		})
		h.tickAt(tPlace)
		h.tickAt(tPlace.Add(5900 * time.Millisecond))
		if len(h.since(from)) != 0 {
			t.Fatalf("占位态未满 6s 应维持原状态且不宣告占位标题，got %+v", h.since(from))
		}
		h.tickAt(tPlace.Add(6000 * time.Millisecond))

		seg := h.since(from)
		if count(seg, player.EventSongInfoUpdate) != 0 {
			t.Fatalf("绝不得宣告占位标题")
		}
		if len(seg) != 2 || seg[0].Type != player.EventStatusUpdate || seg[1].Type != player.EventClearSongData {
			t.Fatalf("占位态满 6s 应撤销 playing 并清屏，got %+v", seg)
		}
		st := seg[0].Data.(*player.StatusInfo)
		if st.Status != "standby" || st.Reason != player.ReasonMetadataUnavailable {
			t.Fatalf("期望 standby/metadata_unavailable，got %+v", st)
		}
	})
}

// TestPreciseSessionPausedSeekWithinSameLineUpdatesPosition 验证 Review Focus：
// 1) 暂停中在同一歌词行区间（10~15s）内从 10.2s 拖到 12.2s：必须无条件重推带 position=12.2 的 lyric_update，且无 playback_resume；
// 2) 暂停中跨行回拖（10.2s→9.7s）：推出上一行（行 1）且无 playback_resume；
// 3) 播放中 CMTimebase 拖动：当拍发单次 playback_resume + 目标行 lyric_update。
func TestPreciseSessionPausedSeekWithinSameLineUpdatesPosition(t *testing.T) {
	h := newPreciseHarness(t)
	// 行0: 2s, 行1: 6s, 行2: 10s (覆盖 10~15s), 行3: 15s, 行4: 50s
	doc := docAt(ttmlAt(200.5, 2, 6, 10, 15, 50), 0x3000)
	h.src.setDocs(doc)

	snap := playingSnap(20, "同线拖动测试", "歌手", 10, 200)
	snap.HasLyricsInfo = true
	h.src.setUI(snap)
	h.src.setClock(mem.AgentClockSample{
		Kind:     mem.AgentClockCMTimebase,
		TBAddr:   0x9000,
		TBRate:   1.0,
		TBPosSec: 10.2,
		TBC0Sec:  10.2,
	})
	h.tickAt(h.now)
	if idxs := lineIdxs(h.evs); !slices.Equal(idxs, []int{2}) {
		t.Fatalf("前置：10.2s 应推第 2 行，got %v", idxs)
	}

	// 进入暂停（冻结在 10.2s，需满 precisePauseDebounce 确认真暂停）
	pSnap := pausedSnap(20, "同线拖动测试", "歌手", 10, 200)
	pSnap.HasLyricsInfo = true
	h.src.setUI(pSnap)
	h.src.setClock(mem.AgentClockSample{
		Kind:    mem.AgentClockCMTimebase,
		TBAddr:  0x9000,
		TBRate:  0,
		TBC0Sec: 10.2,
	})
	h.tickAt(h.now.Add(50 * time.Millisecond))
	h.tickAt(h.now.Add(precisePauseDebounce))

	// 1) 暂停中同一歌词行（10~15s）内从 10.2s 拖到 12.2s（连续 2 拍稳定确认 pclkPausedSeek）
	fromSame := h.mark()
	pSnap.UIPosSec = 12
	h.src.setUI(pSnap)
	h.src.setClock(mem.AgentClockSample{
		Kind:    mem.AgentClockCMTimebase,
		TBAddr:  0x9000,
		TBRate:  0,
		TBC0Sec: 12.2,
	})
	h.tickAt(h.now.Add(50 * time.Millisecond))
	h.tickAt(h.now.Add(50 * time.Millisecond))

	sameSeg := h.since(fromSame)
	if count(sameSeg, player.EventPlaybackResume) != 0 {
		t.Fatalf("暂停中拖动全程不得发 playback_resume")
	}
	lus := lyricUpdates(sameSeg)
	if len(lus) != 1 || lus[0].Index != 2 || math.Abs(float64(lus[0].Position)-12.2) > 0.01 {
		t.Fatalf("同一歌词行内暂停拖动必须重推带新位置(12.2)的目标行 2，got %+v", lus)
	}

	// 2) 暂停中跨行亚秒回拖 12.2s → 9.7s（落入第 1 行 6~10s）
	fromCross := h.mark()
	pSnap.UIPosSec = 9
	h.src.setUI(pSnap)
	h.src.setClock(mem.AgentClockSample{
		Kind:    mem.AgentClockCMTimebase,
		TBAddr:  0x9000,
		TBRate:  0,
		TBC0Sec: 9.7,
	})
	h.tickAt(h.now.Add(50 * time.Millisecond))
	h.tickAt(h.now.Add(50 * time.Millisecond))

	crossSeg := h.since(fromCross)
	if count(crossSeg, player.EventPlaybackResume) != 0 {
		t.Fatalf("暂停中跨行回拖全程不得发 playback_resume")
	}
	lusCross := lyricUpdates(crossSeg)
	if len(lusCross) != 1 || lusCross[0].Index != 1 || math.Abs(float64(lusCross[0].Position)-9.7) > 0.01 {
		t.Fatalf("暂停中跨行回拖应推第 1 行且 position=9.7，got %+v", lusCross)
	}

	// 3) 恢复播放并播放中 CMTimebase 拖动到 51.0s（落入第 4 行）
	snap.UIPosSec = 9
	h.src.setUI(snap)
	h.src.setClock(mem.AgentClockSample{
		Kind:     mem.AgentClockCMTimebase,
		TBAddr:   0x9000,
		TBRate:   1.0,
		TBPosSec: 9.75,
		TBC0Sec:  9.75,
	})
	h.tickAt(h.now.Add(50 * time.Millisecond))

	fromPlaySeek := h.mark()
	snap.UIPosSec = 51
	h.src.setUI(snap)
	h.src.setClock(mem.AgentClockSample{
		Kind:     mem.AgentClockCMTimebase,
		TBAddr:   0x9000,
		TBRate:   1.0,
		TBPosSec: 51.0,
		TBC0Sec:  51.0,
	})
	h.tickAt(h.now.Add(50 * time.Millisecond))

	seekSeg := h.since(fromPlaySeek)
	res := resumes(seekSeg)
	if len(res) != 1 || math.Abs(float64(res[0].Position)-51.0) > 0.01 {
		t.Fatalf("播放中 CMTimebase 拖动应当拍发单次 playback_resume(51.0)，got %+v", res)
	}
	if idxs := lineIdxs(seekSeg); !slices.Equal(idxs, []int{4}) {
		t.Fatalf("播放中拖动应当拍推出目标行 4，got %v", idxs)
	}

	// 4) DropTB 触发立即调用 InvalidateTB（播放中 TB rate==0 超 600ms）
	invBefore := h.src.getInvalidateTBCalls()
	h.src.setClock(mem.AgentClockSample{
		Kind:    mem.AgentClockCMTimebase,
		TBAddr:  0x9000,
		TBRate:  0,
		TBC0Sec: 51.0,
	})
	tDrop := h.now.Add(50 * time.Millisecond)
	h.tickAt(tDrop)
	h.tickAt(tDrop.Add(700 * time.Millisecond))
	if h.src.getInvalidateTBCalls() <= invBefore {
		t.Fatalf("obs.DropTB 为 true 时必须立即调用 src.InvalidateTB()")
	}
}

// TestPreciseSessionPausedSeekBeforeFirstLineClearsAndResumes 回归 #235：
// 暂停中拖回首句歌词之前（c0=0s）必须发带新位置/进度的 index:-1 清行且无 playback_resume，
// 且不得误标记 verdictSent，恢复播放走到首句时正常推出第 0 行。
func TestPreciseSessionPausedSeekBeforeFirstLineClearsAndResumes(t *testing.T) {
	h := newPreciseHarness(t)
	h.src.setDocs(docAt(ttmlAt(200.5, 2, 6, 10), 0x3100))

	snap := playingSnap(21, "拖回首句前测试", "歌手", 10, 200)
	snap.HasLyricsInfo = true
	h.src.setUI(snap)
	h.src.setClock(mem.AgentClockSample{
		Kind:     mem.AgentClockCMTimebase,
		TBAddr:   0x9010,
		TBRate:   1.0,
		TBPosSec: 10.2,
		TBC0Sec:  10.2,
	})
	h.tickAt(h.now)
	if idxs := lineIdxs(h.evs); !slices.Equal(idxs, []int{2}) {
		t.Fatalf("前置：10.2s 应推第 2 行，got %v", idxs)
	}

	// 进入暂停（冻结于 10.2s，需满 precisePauseDebounce 确认真暂停）
	pSnap := pausedSnap(21, "拖回首句前测试", "歌手", 10, 200)
	pSnap.HasLyricsInfo = true
	h.src.setUI(pSnap)
	h.src.setClock(mem.AgentClockSample{
		Kind:    mem.AgentClockCMTimebase,
		TBAddr:  0x9010,
		TBRate:  0,
		TBC0Sec: 10.2,
	})
	h.tickAt(h.now.Add(50 * time.Millisecond))
	h.tickAt(h.now.Add(precisePauseDebounce))

	// 暂停中将冻结 CMTimebase c0 改到 0s（早于首句 2s），连续 2 拍稳定确认 pclkPausedSeek
	fromSeek := h.mark()
	pSnap.UIPosSec = 0
	h.src.setUI(pSnap)
	h.src.setClock(mem.AgentClockSample{
		Kind:    mem.AgentClockCMTimebase,
		TBAddr:  0x9010,
		TBRate:  0,
		TBC0Sec: 0,
	})
	h.tickAt(h.now.Add(50 * time.Millisecond))
	h.tickAt(h.now.Add(50 * time.Millisecond))

	seekSeg := h.since(fromSeek)
	if count(seekSeg, player.EventPlaybackResume) != 0 {
		t.Fatalf("暂停拖回首句前不得发 playback_resume")
	}
	lus := lyricUpdates(seekSeg)
	if len(lus) != 1 || lus[0].Index != -1 || lus[0].Text != "" || lus[0].Position != 0 || lus[0].Progress != 0 {
		t.Fatalf("暂停拖回首句前应发单条 index:-1/text:\"\"/pos:0/prog:0 清行，got %+v", lus)
	}
	if h.s.verdictSent {
		t.Fatalf("暂停拖回首句前不得设置 verdictSent")
	}

	// 恢复播放并推进到 2.5s，必须正常推出第 0 行歌词
	fromResume := h.mark()
	snap.UIPosSec = 0
	h.src.setUI(snap)
	h.src.setClock(mem.AgentClockSample{
		Kind:     mem.AgentClockCMTimebase,
		TBAddr:   0x9010,
		TBRate:   1.0,
		TBPosSec: 0.1,
		TBC0Sec:  0.1,
	})
	h.tickAt(h.now.Add(50 * time.Millisecond))

	snap.UIPosSec = 2
	h.src.setUI(snap)
	h.src.setClock(mem.AgentClockSample{
		Kind:     mem.AgentClockCMTimebase,
		TBAddr:   0x9010,
		TBRate:   1.0,
		TBPosSec: 2.5,
		TBC0Sec:  2.5,
	})
	h.tickAt(h.now.Add(50 * time.Millisecond))

	if idxs := lineIdxs(h.since(fromResume)); !slices.Equal(idxs, []int{0}) {
		t.Fatalf("恢复播放推进到 2.5s 应正常推出第 0 行歌词，got %v", idxs)
	}
}

// TestPreciseSessionSeekAndResumeBeforeFirstLineClearsOldLine 回归 #235：
// 1) 播放中回拖到首句之前必须发单条 playback_resume + 单条 index:-1/text:"" 清旧行并保留已加载歌词；
// 2) 暂停后未满 300ms 快速拖回首句前并恢复播放，恢复拍必须发单条 playback_resume + 单条 index:-1/text:"" 清旧行；
// 3) 暂停拖回首句前已由 pclkPausedSeek 清行后再恢复，以及首句前从未输出非负歌词行时暂停再恢复，均不得重复或误发 index:-1。
func TestPreciseSessionSeekAndResumeBeforeFirstLineClearsOldLine(t *testing.T) {
	t.Run("播放中回拖到首句之前清旧行并保留歌词", func(t *testing.T) {
		h := newPreciseHarness(t)
		h.src.setDocs(docAt(ttmlAt(200.5, 10, 30), 0x3200))

		snap := playingSnap(22, "播放回拖首句前", "歌手", 35, 200)
		snap.HasLyricsInfo = true
		h.src.setUI(snap)
		h.src.setClock(mem.AgentClockSample{
			Kind:     mem.AgentClockCMTimebase,
			TBAddr:   0x9030,
			TBRate:   1.0,
			TBPosSec: 35.0,
			TBC0Sec:  35.0,
		})
		h.tickAt(h.now)
		if idxs := lineIdxs(h.evs); !slices.Equal(idxs, []int{1}) {
			t.Fatalf("前置：35s 应已输出第 1 行，got %v", idxs)
		}

		// 保持播放态，有效 CMTimebase 位置跳回 1s（早于首句 10s）
		fromSeek := h.mark()
		snap.UIPosSec = 1
		h.src.setUI(snap)
		h.src.setClock(mem.AgentClockSample{
			Kind:     mem.AgentClockCMTimebase,
			TBAddr:   0x9030,
			TBRate:   1.0,
			TBPosSec: 1.0,
			TBC0Sec:  1.0,
		})
		h.tickAt(h.now.Add(50 * time.Millisecond))

		seekSeg := h.since(fromSeek)
		res := resumes(seekSeg)
		if len(res) != 1 || math.Abs(float64(res[0].Position)-1.0) > 0.01 {
			t.Fatalf("播放中回拖到首句前应当拍发单条 playback_resume(≈1s)，got %+v", res)
		}
		lus := lyricUpdates(seekSeg)
		wantProg := player.ClampProgress(1.0, 200)
		if len(lus) != 1 || lus[0].Index != -1 || lus[0].Text != "" ||
			math.Abs(float64(lus[0].Position)-1.0) > 0.01 || math.Abs(float64(lus[0].Progress-wantProg)) > 0.001 {
			t.Fatalf("播放中回拖到首句前应当拍发单条 index:-1/text:\"\"/pos≈1s 清旧行，got %+v", lus)
		}
		if len(h.s.lyrics) != 2 {
			t.Fatalf("播放中回拖到首句前必须保留 s.lyrics，got len=%d", len(h.s.lyrics))
		}
		if h.s.verdictSent {
			t.Fatalf("播放中回拖到首句前不得设置 verdictSent")
		}
		if al := allLyrics(seekSeg); len(al) != 0 {
			t.Fatalf("播放中回拖到首句前不得重发或清空 EventAllLyrics，got %+v", al)
		}

		// 自然推进到 10.5s，应正常推出第 0 行
		fromFwd := h.mark()
		snap.UIPosSec = 10
		h.src.setUI(snap)
		h.src.setClock(mem.AgentClockSample{
			Kind:     mem.AgentClockCMTimebase,
			TBAddr:   0x9030,
			TBRate:   1.0,
			TBPosSec: 10.5,
			TBC0Sec:  10.5,
		})
		h.tickAt(h.now.Add(9500 * time.Millisecond))

		fwdSeg := h.since(fromFwd)
		if len(resumes(fwdSeg)) != 0 {
			t.Fatalf("自然推进至 10.5s 不应触发额外 playback_resume，got %+v", resumes(fwdSeg))
		}
		if idxs := lineIdxs(fwdSeg); !slices.Equal(idxs, []int{0}) {
			t.Fatalf("推进到 10.5s 应正常推出第 0 行，got %v", idxs)
		}
	})

	t.Run("暂停未满300ms快拖到首句前并恢复播放清旧行", func(t *testing.T) {
		h := newPreciseHarness(t)
		h.src.setDocs(docAt(ttmlAt(200.5, 10, 30), 0x3210))

		snap := playingSnap(23, "暂停快拖恢复首句前", "歌手", 35, 200)
		snap.HasLyricsInfo = true
		h.src.setUI(snap)
		h.src.setClock(mem.AgentClockSample{Kind: mem.AgentClockNone})
		h.tickAt(h.now)
		if idxs := lineIdxs(h.evs); !slices.Equal(idxs, []int{1}) {
			t.Fatalf("前置：35s 应已输出第 1 行，got %v", idxs)
		}

		// 进入暂停（需满 precisePauseDebounce 确认真暂停）
		pSnap := pausedSnap(23, "暂停快拖恢复首句前", "歌手", 35, 200)
		pSnap.HasLyricsInfo = true
		h.src.setUI(pSnap)
		h.tickAt(h.now.Add(50 * time.Millisecond))
		h.tickAt(h.now.Add(precisePauseDebounce))

		// 暂停中改 UIPosSec 到 1s（首拍仅起算 300ms 稳定窗，尚不发清行）
		fromDrag := h.mark()
		pSnap.UIPosSec = 1
		h.src.setUI(pSnap)
		h.tickAt(h.now.Add(50 * time.Millisecond))
		if lus := lyricUpdates(h.since(fromDrag)); len(lus) != 0 {
			t.Fatalf("暂停拖动未满 300ms 不应提前发 lyric_update，got %+v", lus)
		}

		// 间隔仅 100ms（< 300ms）即在 1s 恢复播放
		fromResume := h.mark()
		snap.UIPosSec = 1
		h.src.setUI(snap)
		h.tickAt(h.now.Add(100 * time.Millisecond))

		resSeg := h.since(fromResume)
		res := resumes(resSeg)
		if len(res) != 1 || math.Abs(float64(res[0].Position)-1.0) > 0.01 {
			t.Fatalf("恢复拍应发单条 playback_resume(≈1s)，got %+v", res)
		}
		lus := lyricUpdates(resSeg)
		wantProg := player.ClampProgress(1.0, 200)
		if len(lus) != 1 || lus[0].Index != -1 || lus[0].Text != "" ||
			math.Abs(float64(lus[0].Position)-1.0) > 0.01 || math.Abs(float64(lus[0].Progress-wantProg)) > 0.001 {
			t.Fatalf("暂停未满 300ms 拖回首句前并恢复播放，恢复拍应发单条 index:-1/text:\"\"/pos≈1s 清旧行，got %+v", lus)
		}
		if len(h.s.lyrics) != 2 || h.s.verdictSent || len(allLyrics(resSeg)) != 0 {
			t.Fatalf("恢复拍清旧行应保留歌词且不置 verdictSent/不重发 all_lyrics：len=%d verdict=%v al=%d",
				len(h.s.lyrics), h.s.verdictSent, len(allLyrics(resSeg)))
		}

		// 推进到 10.5s，应正常推出第 0 行
		fromFwd := h.mark()
		for sec := 2; sec <= 10; sec++ {
			snap.UIPosSec = float64(sec)
			h.src.setUI(snap)
			h.tickAt(h.now.Add(1 * time.Second))
		}
		h.tickAt(h.now.Add(500 * time.Millisecond))
		fwdSeg := h.since(fromFwd)
		if idxs := lineIdxs(fwdSeg); !slices.Equal(idxs, []int{0}) {
			t.Fatalf("推进到 10.5s 应正常推出第 0 行，got %v", idxs)
		}
		if vs := verdicts(fwdSeg); len(vs) != 0 {
			t.Fatalf("正常推进期间不应再发 index:-1，got %+v", vs)
		}
	})

	t.Run("暂停拖回首句前已清行后恢复播放不重复发index负1", func(t *testing.T) {
		h := newPreciseHarness(t)
		h.src.setDocs(docAt(ttmlAt(200.5, 10, 30), 0x3220))

		snap := playingSnap(24, "暂停拖回已清行不重发", "歌手", 35, 200)
		snap.HasLyricsInfo = true
		h.src.setUI(snap)
		h.src.setClock(mem.AgentClockSample{Kind: mem.AgentClockNone})
		h.tickAt(h.now)
		if idxs := lineIdxs(h.evs); !slices.Equal(idxs, []int{1}) {
			t.Fatalf("前置：35s 应已输出第 1 行，got %v", idxs)
		}

		// 暂停并拖回 1s，保持 >= 300ms 使 pclkPausedSeek 已发出 index:-1
		pSnap := pausedSnap(24, "暂停拖回已清行不重发", "歌手", 35, 200)
		pSnap.HasLyricsInfo = true
		h.src.setUI(pSnap)
		h.tickAt(h.now.Add(50 * time.Millisecond))
		h.tickAt(h.now.Add(precisePauseDebounce))

		fromPausedSeek := h.mark()
		pSnap.UIPosSec = 1
		h.src.setUI(pSnap)
		h.tickAt(h.now.Add(50 * time.Millisecond))
		h.tickAt(h.now.Add(300 * time.Millisecond))

		psSeg := h.since(fromPausedSeek)
		if count(psSeg, player.EventPlaybackResume) != 0 {
			t.Fatalf("暂停拖动阶段不得发 playback_resume")
		}
		psLUs := lyricUpdates(psSeg)
		if len(psLUs) != 1 || psLUs[0].Index != -1 || psLUs[0].Text != "" || math.Abs(float64(psLUs[0].Position)-1.0) > 0.01 {
			t.Fatalf("前置：暂停拖回 1s 满 300ms 应已发单条 index:-1，got %+v", psLUs)
		}

		// 随后在 1s 恢复播放：不得重复发出 index:-1
		fromResume := h.mark()
		snap.UIPosSec = 1
		h.src.setUI(snap)
		h.tickAt(h.now.Add(50 * time.Millisecond))

		resSeg := h.since(fromResume)
		if res := resumes(resSeg); len(res) != 1 || math.Abs(float64(res[0].Position)-1.0) > 0.01 {
			t.Fatalf("恢复播放应发单条 playback_resume(≈1s)，got %+v", res)
		}
		if lus := lyricUpdates(resSeg); len(lus) != 0 {
			t.Fatalf("暂停拖动阶段已发过清行后恢复播放不得重复发 index:-1，got %+v", lus)
		}
	})

	t.Run("首句前从未输出歌词行时暂停再恢复不发多余index负1", func(t *testing.T) {
		h := newPreciseHarness(t)
		h.src.setDocs(docAt(ttmlAt(200.5, 10, 30), 0x3230))

		// 从 2s（首句 10s 之前）开始播放，从未输出任何非负歌词行
		snap := playingSnap(25, "首句前暂停恢复不误发", "歌手", 2, 200)
		snap.HasLyricsInfo = true
		h.src.setUI(snap)
		h.src.setClock(mem.AgentClockSample{Kind: mem.AgentClockNone})
		h.tickAt(h.now)
		if al := allLyrics(h.evs); len(al) != 1 || al[0].Count != 2 {
			t.Fatalf("前置：应已加载 2 行歌词，got %+v", al)
		}
		if lus := lyricUpdates(h.evs); len(lus) != 0 {
			t.Fatalf("前置：首句前起播不应发出任何 lyric_update，got %+v", lus)
		}

		// 推进到 3s，暂停再恢复
		snap.UIPosSec = 3
		h.src.setUI(snap)
		h.tickAt(h.now.Add(1 * time.Second))

		pSnap := pausedSnap(25, "首句前暂停恢复不误发", "歌手", 3, 200)
		pSnap.HasLyricsInfo = true
		h.src.setUI(pSnap)
		h.tickAt(h.now.Add(50 * time.Millisecond))
		h.tickAt(h.now.Add(precisePauseDebounce))

		fromResume := h.mark()
		snap.UIPosSec = 3
		h.src.setUI(snap)
		h.tickAt(h.now.Add(50 * time.Millisecond))

		resSeg := h.since(fromResume)
		if res := resumes(resSeg); len(res) != 1 || math.Abs(float64(res[0].Position)-3.0) > 0.01 {
			t.Fatalf("恢复播放应发单条 playback_resume(≈3s)，got %+v", res)
		}
		if lus := lyricUpdates(resSeg); len(lus) != 0 {
			t.Fatalf("首句前从未输出非负歌词行时恢复播放不得发多余 index:-1，got %+v", lus)
		}
	})
}

// TestPreciseSessionLyricsGatesAndNoCrossTrackPollution 验证 #186 五大防串词门控与 stagedPreload 隔离。
func TestPreciseSessionLyricsGatesAndNoCrossTrackPollution(t *testing.T) {
	t.Run("1_关面板零扫描中途打开立即补扫", func(t *testing.T) {
		h := newPreciseHarness(t)
		doc := docAt(ttmlAt(200.5, 2, 10, 25), 0x4000)
		h.src.setDocs(doc)

		snap := playingSnap(31, "关面板测试", "歌手", 1, 200)
		snap.HasLyricsInfo = false
		h.src.setUI(snap)

		// 运行 20s，期间 HasLyricsInfo=false → 零次 ScanTTML，且 15s 后发 index:-1
		t0 := h.now
		h.tickAt(t0)
		h.tickAt(t0.Add(15 * time.Second))
		h.tickAt(t0.Add(19 * time.Second))
		if n := h.src.getScanTTMLCalls(); n != 0 {
			t.Fatalf("!HasLyricsInfo 时严禁调用 ScanTTML，got %d 次", n)
		}
		if v := verdicts(h.evs); len(v) != 1 || v[0].Index != -1 {
			t.Fatalf("满 15s 应发一次 index:-1 无词判决，got %+v", v)
		}

		// 20s 时打开面板（HasLyricsInfo=true）→ 当拍立即补扫发 all_lyrics
		fromOpen := h.mark()
		snap.HasLyricsInfo = true
		snap.UIPosSec = 20
		h.src.setUI(snap)
		h.tickAt(t0.Add(20 * time.Second))

		if h.src.getScanTTMLCalls() == 0 {
			t.Fatalf("HasLyricsInfo 翻 true 后应立即调用 ScanTTML")
		}
		al := allLyrics(h.since(fromOpen))
		if len(al) != 1 || al[0].Count != 3 {
			t.Fatalf("中途开面板应立即补发 3 行 all_lyrics，got %+v", al)
		}
	})

	t.Run("2_在线纯音乐空lyric_id零扫描忽略预取", func(t *testing.T) {
		h := newPreciseHarness(t)
		// 即使内存里放了时长完全匹配的新副本也不得扫描和采纳
		h.src.setDocs(docAt(ttmlAt(200.5, 1, 5), 0x4100))

		snap := playingSnap(32, "在线纯音乐", "钢琴家", 0, 200)
		snap.HasLyricsInfo = true
		snap.HasMetricsIDs = true
		snap.AdamID = "123456"
		snap.LyricID = ""
		h.src.setUI(snap)

		h.tickAt(h.now)
		h.tickAt(h.now.Add(2 * time.Second))

		if n := h.src.getScanTTMLCalls(); n != 0 {
			t.Fatalf("在线曲目 HasMetricsIDs=true 且 LyricID==\"\" 时不得调 ScanTTML，got %d", n)
		}
		if v := verdicts(h.evs); len(v) != 1 {
			t.Fatalf("在线确认无歌词应当拍发一次 index:-1，got %+v", v)
		}
		for _, al := range allLyrics(h.evs) {
			if al.Count != 0 {
				t.Fatalf("在线无歌词曲目不得采纳预取歌词，got count=%d", al.Count)
			}
		}
	})

	t.Run("3_首曲附加240s纯音乐拒绝180s_preAttach旧文档", func(t *testing.T) {
		h := newPreciseHarness(t)
		h.src.setDocs(docAt(ttmlAt(180.5, 1, 5), 0x4200))

		snap := playingSnap(33, "240秒纯音乐", "乐队", 1, 240)
		snap.HasLyricsInfo = true
		h.src.setUI(snap)

		t0 := h.now
		h.tickAt(t0)
		h.tickAt(t0.Add(1 * time.Second))
		h.tickAt(t0.Add(15 * time.Second))

		for _, al := range allLyrics(h.evs) {
			if al.Count != 0 {
				t.Fatalf("240s 曲目绝不得采用 180s preAttach 旧文档，got count=%d", al.Count)
			}
		}
		if len(verdicts(h.evs)) != 1 {
			t.Fatalf("满 15s 应报无歌词")
		}
	})

	t.Run("4_会话内无词曲目拒绝超上限新副本与已归属旧曲残留", func(t *testing.T) {
		h := newPreciseHarness(t)
		// 先播曲目 A 完成首扫建立基线并认领 200.5s 文档
		docA := docAt(ttmlAt(200.5, 1, 5), 0x4300)
		h.src.setDocs(docA)
		snapA := playingSnap(34, "曲目A", "歌手A", 1, 200)
		snapA.HasLyricsInfo = true
		h.src.setUI(snapA)
		h.tickAt(h.now)

		// 切到 200s 无词曲目 B，内存含 A 的已归属旧副本（同地址 0x4300）及超上限新副本（250.5s > 200+6s）
		fromB := h.mark()
		snapB := playingSnap(35, "200秒无词B", "歌手B", 1, 200)
		snapB.HasLyricsInfo = true
		h.src.setUI(snapB)
		h.src.setDocs(docA, docAt(ttmlAt(250.5, 1, 5), 0x4400))
		tB := h.now.Add(1 * time.Second)
		h.tickAt(tB)
		h.tickAt(tB.Add(500 * time.Millisecond))
		h.tickAt(tB.Add(15 * time.Second))

		for _, al := range allLyrics(h.since(fromB)) {
			if al.Count != 0 {
				t.Fatalf("200s 无词曲目不得采纳已归属旧曲残留或超上限新副本，got count=%d", al.Count)
			}
		}
		if len(verdicts(h.since(fromB))) != 1 {
			t.Fatalf("满 lyricGrace 应发单次 index:-1")
		}
	})

	t.Run("5_A已配词后停扫_期间B预取入内存_切B首扫即命中配词", func(t *testing.T) {
		h := newPreciseHarness(t)
		docA := docAt(ttmlAt(200.5, 1, 5, 10), 0x5000)
		docB := docAt(ttmlAt(180.5, 2, 8), 0x5100)
		h.src.setDocs(docA)

		snapA := playingSnap(40, "曲目A", "歌手A", 1, 200)
		snapA.HasLyricsInfo = true
		h.src.setUI(snapA)
		t0 := h.now
		h.tickAt(t0)

		if al := allLyrics(h.evs); len(al) != 1 || al[0].Count != 3 {
			t.Fatalf("前置：曲目 A 应当拍配上 3 行歌词，got %+v", al)
		}

		// A 已配词后立即停扫，t0+2s 出现 B 的预取副本，推进到 t0+12s（期间不重发 all_lyrics）
		fromAWait := h.mark()
		h.src.setDocs(docA, docB)
		for dt := 1 * time.Second; dt <= 10*time.Second; dt += time.Second {
			snapA.UIPosSec = 1 + dt.Seconds()
			h.src.setUI(snapA)
			h.tickAt(t0.Add(2*time.Second + dt))
		}
		if al := allLyrics(h.since(fromAWait)); len(al) != 0 {
			t.Fatalf("曲目 A 已配词期间出现 B 预取不得重发 all_lyrics，got %d 条", len(al))
		}

		// t0+12s 切到 B：B 首扫看到 !seenLast 的 docB 立即归属 B 并配出 2 行歌词
		fromB := h.mark()
		snapB := playingSnap(41, "曲目B", "歌手B", 0, 180)
		snapB.HasLyricsInfo = true
		h.src.setUI(snapB)
		h.tickAt(t0.Add(12*time.Second + 100*time.Millisecond))

		alB := allLyrics(h.since(fromB))
		if len(alB) != 1 || alB[0].Count != 2 {
			t.Fatalf("切到 B 后应正常采用 2 行 B 歌词，got %+v", alB)
		}
	})
}

// TestPreciseSessionLateEmptyLyricIDRevokesAdoptedLyrics 回归 #186：
// 首拍 HasLyricsInfo=true 但 HasMetricsIDs=false 导致残留同长 TTML 被采纳，
// 下一拍同曲目到达 HasMetricsIDs=true, LyricID="" 时必须立刻撤销旧歌词：
// 不再推出旧歌词行，补发空 all_lyrics(Count==0) 与当前位置的 index:-1(Text=="")。
func TestPreciseSessionLateEmptyLyricIDRevokesAdoptedLyrics(t *testing.T) {
	h := newPreciseHarness(t)
	h.src.setDocs(docAt(ttmlAt(200.5, 2, 6, 10), 0x5200))

	snap := playingSnap(45, "迟到无词标记曲", "钢琴家", 2, 200)
	snap.HasLyricsInfo = true
	snap.HasMetricsIDs = false
	h.src.setUI(snap)
	h.src.setClock(mem.AgentClockSample{
		Kind:     mem.AgentClockCMTimebase,
		TBAddr:   0x9020,
		TBRate:   1.0,
		TBPosSec: 2.5,
		TBC0Sec:  2.5,
	})
	h.tickAt(h.now)
	if al := allLyrics(h.evs); len(al) != 1 || al[0].Count != 3 {
		t.Fatalf("前置：首拍未读到 MetricsIDs 时残留同长 TTML 应已被采纳，got %+v", al)
	}
	if idxs := lineIdxs(h.evs); !slices.Equal(idxs, []int{0}) {
		t.Fatalf("前置：首拍 2.5s 应已推第 0 行，got %v", idxs)
	}

	// 下一拍同一曲目推进到 6.5s（原应命中第 1 行），同时 MetricsJSON 就绪确认 LyricID==""
	fromRevoke := h.mark()
	scansBefore := h.src.getScanTTMLCalls()
	snap.HasMetricsIDs = true
	snap.AdamID = "987654"
	snap.LyricID = ""
	snap.UIPosSec = 6
	h.src.setUI(snap)
	h.src.setClock(mem.AgentClockSample{
		Kind:     mem.AgentClockCMTimebase,
		TBAddr:   0x9020,
		TBRate:   1.0,
		TBPosSec: 6.5,
		TBC0Sec:  6.5,
	})
	h.tickAt(h.now.Add(50 * time.Millisecond))

	// 再推进到 10.5s，确认后续拍同样不再推任何旧行也不再扫描
	snap.UIPosSec = 10
	h.src.setUI(snap)
	h.src.setClock(mem.AgentClockSample{
		Kind:     mem.AgentClockCMTimebase,
		TBAddr:   0x9020,
		TBRate:   1.0,
		TBPosSec: 10.5,
		TBC0Sec:  10.5,
	})
	h.tickAt(h.now.Add(50 * time.Millisecond))

	seg := h.since(fromRevoke)
	if idxs := lineIdxs(seg); len(idxs) != 0 {
		t.Fatalf("确认无词当拍及后续拍绝不得再推出旧歌词行，got %v", idxs)
	}
	al := allLyrics(seg)
	if len(al) != 1 || al[0].Count != 0 {
		t.Fatalf("撤销已采纳歌词应补发单条空 all_lyrics(Count==0)，got %+v", al)
	}
	vs := verdicts(seg)
	wantProg := player.ClampProgress(6.5, 200)
	if len(vs) != 1 || vs[0].Index != -1 || vs[0].Text != "" ||
		math.Abs(float64(vs[0].Position)-6.5) > 0.01 || math.Abs(float64(vs[0].Progress-wantProg)) > 0.001 {
		t.Fatalf("撤销已采纳歌词应发单条当前位置(6.5)的 index:-1(Text==\"\")，got %+v", vs)
	}
	if h.src.getScanTTMLCalls() != scansBefore {
		t.Fatalf("确认无词后不得再调用 ScanTTML，got +%d 次", h.src.getScanTTMLCalls()-scansBefore)
	}
}

// TestPreciseSessionDelayedFirstScanBaseline 回归 #186（延迟首次扫描归属基线）：
// 验证因关面板或在线空 lyric-id 导致首次 ScanTTML 推迟到第 2 首及之后曲目时，
// 触发首次扫描的当首曲目可按严格窗口采纳唯一 preAttachOwner 候选，
// 换歌或清屏重播使 tracksBegun 递增后永久锁死该基线文档，且迟到空 lyric-id 撤销归属后不泄露给后续曲目或重播同曲。
func TestPreciseSessionDelayedFirstScanBaseline(t *testing.T) {
	t.Run("路径甲_延迟开面板触发首次扫描当首采纳且切C不串词", func(t *testing.T) {
		h := newPreciseHarness(t)
		docB := docAt(ttmlAt(200.5, 2, 6, 10), 0x5200)
		h.src.setDocs(docB)

		// 曲目 A、B 依次播放且均关闭歌词面板：期间 ScanTTML 调用必须恒为 0
		t0 := h.now
		snapA := playingSnap(70, "关面板曲A", "歌手A", 1, 200)
		snapA.HasLyricsInfo = false
		h.src.setUI(snapA)
		h.tickAt(t0)
		h.tickAt(t0.Add(1 * time.Second))

		snapB := playingSnap(71, "关面板曲B", "歌手B", 2, 200)
		snapB.HasLyricsInfo = false
		h.src.setUI(snapB)
		h.tickAt(t0.Add(2 * time.Second))
		h.tickAt(t0.Add(3 * time.Second))

		if n := h.src.getScanTTMLCalls(); n != 0 {
			t.Fatalf("A、B 关面板期间严禁调用 ScanTTML，got %d 次", n)
		}

		// 曲目 B 中途打开歌词面板（首次实际 ScanTTML 发生在 tracksBegun==2）：当拍立即补发非空 all_lyrics 并推出首行
		fromOpen := h.mark()
		snapB.HasLyricsInfo = true
		snapB.UIPosSec = 3
		h.src.setUI(snapB)
		h.tickAt(t0.Add(4 * time.Second))

		if h.src.getScanTTMLCalls() != 1 {
			t.Fatalf("B 打开面板当拍应执行首次 ScanTTML，got %d 次", h.src.getScanTTMLCalls())
		}
		openSeg := h.since(fromOpen)
		alB := allLyrics(openSeg)
		if len(alB) != 1 || alB[0].Count != 3 {
			t.Fatalf("B 打开面板当拍应立即补发 3 行 all_lyrics，got %+v", alB)
		}
		if idxs := lineIdxs(openSeg); !slices.Equal(idxs, []int{0}) {
			t.Fatalf("B 打开面板当拍（pos=3s）应立即推出首行 0，got %v", idxs)
		}

		// 切到同长无词曲目 C，ScanTTML 持续返回固定地址 0x5200：推进超过 lyricGrace 绝不泄露给 C
		fromC := h.mark()
		scansBeforeC := h.src.getScanTTMLCalls()
		snapC := playingSnap(72, "无词曲C", "歌手C", 1, 200)
		snapC.HasLyricsInfo = true
		h.src.setUI(snapC)

		tC := t0.Add(5 * time.Second)
		h.tickAt(tC)
		h.tickAt(tC.Add(500 * time.Millisecond))
		h.tickAt(tC.Add(2 * time.Second))
		h.tickAt(tC.Add(5 * time.Second))
		h.tickAt(tC.Add(15 * time.Second))
		h.tickAt(tC.Add(16 * time.Second))

		if h.src.getScanTTMLCalls() <= scansBeforeC {
			t.Fatalf("C 开面板期间应正常执行 ScanTTML 校验基线隔离")
		}
		segC := h.since(fromC)
		alC := allLyrics(segC)
		if len(alC) != 1 || alC[0].Count != 0 {
			t.Fatalf("C 应保持空 all_lyrics，不得采纳 0x5200，got %+v", alC)
		}
		if idxs := lineIdxs(segC); len(idxs) != 0 {
			t.Fatalf("C 不得推出任何误配歌词行，got %v", idxs)
		}
		if vs := verdicts(segC); len(vs) != 1 || vs[0].Index != -1 {
			t.Fatalf("C 满 lyricGrace 后应发单次 index:-1，got %+v", vs)
		}
	})

	t.Run("路径乙_首曲在线空lyric_id零扫描_第二首触发首扫当拍配词且切C不串词", func(t *testing.T) {
		h := newPreciseHarness(t)
		docB := docAt(ttmlAt(200.5, 2, 6, 10), 0x5200)
		h.src.setDocs(docB)

		// 首曲 A 为在线纯音乐（HasMetricsIDs=true, LyricID=""）：严格零扫描
		t0 := h.now
		snapA := playingSnap(80, "在线纯音乐A", "钢琴家", 1, 200)
		snapA.HasLyricsInfo = true
		snapA.HasMetricsIDs = true
		snapA.AdamID = "1001"
		snapA.LyricID = ""
		h.src.setUI(snapA)
		h.tickAt(t0)
		h.tickAt(t0.Add(1 * time.Second))

		if n := h.src.getScanTTMLCalls(); n != 0 {
			t.Fatalf("首曲 A 在线空 lyric-id 期间严禁调用 ScanTTML，got %d 次", n)
		}
		if vs := verdicts(h.evs); len(vs) != 1 || vs[0].Index != -1 {
			t.Fatalf("首曲 A 确认无词应当拍发 index:-1，got %+v", vs)
		}

		// 切到第二首有词曲目 B（首次实际 ScanTTML 发生在 tracksBegun==2）：宣告拍即拿到非空 all_lyrics
		fromB := h.mark()
		snapB := playingSnap(81, "有词曲B", "歌手B", 2, 200)
		snapB.HasLyricsInfo = true
		h.src.setUI(snapB)
		h.tickAt(t0.Add(2 * time.Second))

		if h.src.getScanTTMLCalls() != 1 {
			t.Fatalf("B 宣告拍应执行首次 ScanTTML，got %d 次", h.src.getScanTTMLCalls())
		}
		segB := h.since(fromB)
		alB := allLyrics(segB)
		if len(alB) != 1 || alB[0].Count != 3 {
			t.Fatalf("B 宣告拍应立即拿到 3 行 all_lyrics，got %+v", alB)
		}
		if idxs := lineIdxs(segB); !slices.Equal(idxs, []int{0}) {
			t.Fatalf("B 宣告拍（pos=2s）应推出首行 0，got %v", idxs)
		}

		// 切到同长无词曲目 C，仍返回固定地址 0x5200：推进超过 lyricGrace 绝不串词
		fromC := h.mark()
		snapC := playingSnap(82, "无词曲C", "歌手C", 1, 200)
		snapC.HasLyricsInfo = true
		h.src.setUI(snapC)

		tC := t0.Add(3 * time.Second)
		h.tickAt(tC)
		h.tickAt(tC.Add(500 * time.Millisecond))
		h.tickAt(tC.Add(2 * time.Second))
		h.tickAt(tC.Add(15 * time.Second))
		h.tickAt(tC.Add(16 * time.Second))

		segC := h.since(fromC)
		alC := allLyrics(segC)
		if len(alC) != 1 || alC[0].Count != 0 {
			t.Fatalf("C 应保持空 all_lyrics，不得串词，got %+v", alC)
		}
		if idxs := lineIdxs(segC); len(idxs) != 0 {
			t.Fatalf("C 不得推出任何误配歌词行，got %v", idxs)
		}
		if vs := verdicts(segC); len(vs) != 1 || vs[0].Index != -1 {
			t.Fatalf("C 满 lyricGrace 后应发单次 index:-1，got %+v", vs)
		}
	})

	t.Run("边界_首扫采纳后迟到空lyric_id撤销_切C与清屏重播同曲均不认领", func(t *testing.T) {
		h := newPreciseHarness(t)
		doc := docAt(ttmlAt(200.5, 2, 6, 10), 0x5200)
		h.src.setDocs(doc)

		// 首曲 A 关面板使首次扫描推迟到曲目 B（tracksBegun==2）
		t0 := h.now
		snapA := playingSnap(90, "前置关面板A", "歌手A", 1, 200)
		snapA.HasLyricsInfo = false
		h.src.setUI(snapA)
		h.tickAt(t0)

		// 曲目 B 触发首次扫描并因 HasMetricsIDs=false 暂时采纳 0x5200
		fromB := h.mark()
		snapB := playingSnap(91, "迟到撤销曲B", "钢琴家", 2, 200)
		snapB.HasLyricsInfo = true
		snapB.HasMetricsIDs = false
		h.src.setUI(snapB)
		h.tickAt(t0.Add(1 * time.Second))
		if al := allLyrics(h.since(fromB)); len(al) != 1 || al[0].Count != 3 {
			t.Fatalf("前置：B 触发首次扫描应先采纳 0x5200，got %+v", al)
		}

		// B 收到迟到空 lyric-id 撤销已采纳归属
		fromRevoke := h.mark()
		snapBRevoke := snapB
		snapBRevoke.HasMetricsIDs = true
		snapBRevoke.AdamID = "2002"
		snapBRevoke.LyricID = ""
		snapBRevoke.UIPosSec = 4
		h.src.setUI(snapBRevoke)
		h.tickAt(t0.Add(2 * time.Second))
		if al := allLyrics(h.since(fromRevoke)); len(al) != 1 || al[0].Count != 0 {
			t.Fatalf("前置：迟到空 lyric-id 应补发空 all_lyrics，got %+v", al)
		}
		if owner := h.s.ttml.docOwner[hashDoc(doc.Text)]; owner != preAttachOwner {
			t.Fatalf("撤回后文档归属应置为 preAttachOwner，got %q", owner)
		}

		// 1) 切到同长曲目 C（仍返回 0x5200）：绝不认领被撤销文档
		fromC := h.mark()
		snapC := playingSnap(92, "同长无词曲C", "歌手C", 1, 200)
		snapC.HasLyricsInfo = true
		h.src.setUI(snapC)
		tC := t0.Add(3 * time.Second)
		h.tickAt(tC)
		h.tickAt(tC.Add(500 * time.Millisecond))
		h.tickAt(tC.Add(15 * time.Second))
		h.tickAt(tC.Add(16 * time.Second))

		segC := h.since(fromC)
		if al := allLyrics(segC); len(al) != 1 || al[0].Count != 0 {
			t.Fatalf("切到 C 后绝不得认领被撤销的 0x5200，got %+v", al)
		}
		if vs := verdicts(segC); len(vs) != 1 || vs[0].Index != -1 {
			t.Fatalf("C 满 lyricGrace 应报 index:-1，got %+v", vs)
		}

		// 2) 停播清屏后重播同一曲目 B（同一 instKey、HasMetricsIDs=false、仍返回 0x5200）：tracksBegun 递增后绝不认领
		tStop := tC.Add(17 * time.Second)
		h.src.setUI(mem.UISnapshot{Kind: mem.UIStateNoSong})
		h.tickAt(tStop)
		h.tickAt(tStop.Add(250 * time.Millisecond))

		fromReplay := h.mark()
		h.src.setUI(snapB)
		tReplay := tStop.Add(500 * time.Millisecond)
		h.tickAt(tReplay)
		h.tickAt(tReplay.Add(500 * time.Millisecond))
		h.tickAt(tReplay.Add(15 * time.Second))
		h.tickAt(tReplay.Add(16 * time.Second))

		segReplay := h.since(fromReplay)
		if al := allLyrics(segReplay); len(al) != 1 || al[0].Count != 0 {
			t.Fatalf("清屏重播同一曲目 B 绝不得认领被撤销的 0x5200，got %+v", al)
		}
		if vs := verdicts(segReplay); len(vs) != 1 || vs[0].Index != -1 {
			t.Fatalf("清屏重播 B 满 lyricGrace 应报 index:-1，got %+v", vs)
		}
	})

	t.Run("边界_非首扫新地址采纳后迟到空lyric_id撤销_清屏重播同曲不误认领", func(t *testing.T) {
		h := newPreciseHarness(t)
		docA := docAt(ttmlAt(180.5, 1, 5), 0x5100)
		docB := docAt(ttmlAt(200.5, 2, 6, 10), 0x5200)
		h.src.setDocs(docA)

		// 曲目 A 完成首次扫描建立基线
		t0 := h.now
		snapA := playingSnap(95, "基线曲A", "歌手A", 1, 180)
		snapA.HasLyricsInfo = true
		h.src.setUI(snapA)
		h.tickAt(t0)

		// 曲目 B 在非首扫中通过新地址 0x5200（st.freshForInst = B.instKey）暂时采纳文档
		fromB := h.mark()
		h.src.setDocs(docA, docB)
		snapB := playingSnap(96, "非首扫撤销曲B", "钢琴家", 2, 200)
		snapB.HasLyricsInfo = true
		snapB.HasMetricsIDs = false
		h.src.setUI(snapB)
		h.tickAt(t0.Add(1 * time.Second))
		if al := allLyrics(h.since(fromB)); len(al) != 1 || al[0].Count != 3 {
			t.Fatalf("前置：B 应通过新地址暂采纳 0x5200，got %+v", al)
		}

		// B 收到迟到空 lyric-id 撤销归属（必须同步清 st.freshForInst 且将 st.owner 置为 preAttachOwner）
		snapBRevoke := snapB
		snapBRevoke.HasMetricsIDs = true
		snapBRevoke.AdamID = "2003"
		snapBRevoke.LyricID = ""
		snapBRevoke.UIPosSec = 4
		h.src.setUI(snapBRevoke)
		h.tickAt(t0.Add(2 * time.Second))

		// 停播清屏（满 200ms）后重播同一曲目 B（同一 instKey、HasMetricsIDs=false、仍返回 0x5200）
		tStop := t0.Add(3 * time.Second)
		h.src.setUI(mem.UISnapshot{Kind: mem.UIStateNoSong})
		h.tickAt(tStop)
		h.tickAt(tStop.Add(250 * time.Millisecond))

		fromReplay := h.mark()
		h.src.setUI(snapB)
		tReplay := tStop.Add(500 * time.Millisecond)
		h.tickAt(tReplay)
		h.tickAt(tReplay.Add(500 * time.Millisecond))
		h.tickAt(tReplay.Add(15 * time.Second))
		h.tickAt(tReplay.Add(16 * time.Second))

		segReplay := h.since(fromReplay)
		if al := allLyrics(segReplay); len(al) != 1 || al[0].Count != 0 {
			t.Fatalf("非首扫撤销后清屏重播同一曲目 B 不得因残留 freshForInst 误认领 0x5200，got %+v", al)
		}
		if vs := verdicts(segReplay); len(vs) != 1 || vs[0].Index != -1 {
			t.Fatalf("清屏重播 B 满 lyricGrace 应报 index:-1，got %+v", vs)
		}
	})
}

// TestPreciseSessionLocalFileEmptyArtistAndCoverRetry 验证：
// 1) 无歌手本地音频（Name="09 LAST STARDUST", Subtitle="", Artist="", IsPlaceholder=0）当拍宣告；
// 2) 封面首次未落盘先发空封面，0.3s 落盘后异步补发 CoverBase64 data URI 且 Cover==""；
// 3) 切歌时正在进行的旧封面任务落地后被丢弃不串图，新歌正确补发自己的封面。
func TestPreciseSessionLocalFileEmptyArtistAndCoverRetry(t *testing.T) {
	t.Run("无歌手本地文件当拍宣告与封面0.3s退避重试补发", func(t *testing.T) {
		h := newPreciseHarness(t)
		const artURI = "amp-artwork-id://0.dbid/11111111-2222-3333-4444-555555555555_sk1"
		jpg := makeTestJPEG(t, 120, 120)

		snap := mem.UISnapshot{
			Kind:            mem.UIStateHasItem,
			IsPlaying:       true,
			CanPause:        true,
			CanStop:         true,
			PlayQueueItemID: 50,
			Name:            "09 LAST STARDUST",
			Subtitle:        "",
			Artist:          "",
			IsPlaceholder:   false,
			CanBePositioned: true,
			UIPosSec:        0,
			DurSec:          260,
			ArtworkURI:      artURI,
		}
		h.src.setUI(snap)
		// 首次未落盘
		h.src.setArtwork(artURI, nil, "", false)

		t0 := h.now
		h.tickAt(t0) // 宣告（空封面）并起第 1 次封面读取（失败返回 ok=false，待下一拍 poll 消化）
		si := songInfos(h.evs)
		if len(si) != 1 || si[0].Title != "09 LAST STARDUST" || si[0].Singer != "" || si[0].Cover != "" || si[0].CoverBase64 != "" {
			t.Fatalf("无歌手本地文件应当拍以 Title=\"09 LAST STARDUST\" 空封面宣告，got %+v", si)
		}

		// 下一拍消化首次失败并排入 0.3s 退避
		h.tickAt(t0.Add(50 * time.Millisecond))
		// 缓存文件在 0.3s 处落盘
		h.src.setArtwork(artURI, jpg, "image/jpeg", true)
		// 未到 0.3s（t0+50ms+250ms = t0+300ms）尚不重读
		h.tickAt(t0.Add(300 * time.Millisecond))
		if len(songInfos(h.evs)) != 1 {
			t.Fatalf("未满 0.3s 退避不应提前重试补发")
		}
		// 满 0.3s（t0+350ms）发起重试，下一拍落地补发
		h.tickAt(t0.Add(350 * time.Millisecond))
		h.tickAt(t0.Add(400 * time.Millisecond))

		si = songInfos(h.evs)
		if len(si) != 2 {
			t.Fatalf("0.3s 落盘后应补发一条带封面的 song_info_update，got %d 条", len(si))
		}
		if si[1].Title != "09 LAST STARDUST" || si[1].Cover != "" || !strings.HasPrefix(si[1].CoverBase64, "data:image/") {
			t.Fatalf("补发封面属性异常：title=%q cover=%q base64_prefix=%q", si[1].Title, si[1].Cover, si[1].CoverBase64[:min(24, len(si[1].CoverBase64))])
		}
	})

	t.Run("切歌取消旧封面任务不串图", func(t *testing.T) {
		h := newPreciseHarness(t)
		h.manualCover = true
		const uriA = "amp-artwork-id://1.dbid/aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa_sk1"
		const uriB = "amp-artwork-id://1.dbid/bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb_sk1"
		jpgA := makeTestJPEG(t, 100, 100)
		jpgB := makeTestJPEG(t, 140, 140)
		h.src.setArtwork(uriA, jpgA, "image/jpeg", true)
		h.src.setArtwork(uriB, jpgB, "image/jpeg", true)

		origNorm := coverDataURI
		coverDataURI = func(_ string, b []byte, _ string) string {
			if len(b) == len(jpgA) {
				return "uri:coverA"
			}
			return "uri:coverB"
		}
		t.Cleanup(func() { coverDataURI = origNorm })

		inA := make(chan struct{})
		releaseA := make(chan struct{})
		h.src.artHook = func(uri string) {
			if uri == uriA {
				close(inA)
				<-releaseA
			}
		}

		snapA := playingSnap(60, "歌A", "歌手A", 0, 200)
		snapA.ArtworkURI = uriA
		h.src.setUI(snapA)
		h.tickAt(h.now)
		<-inA

		// 歌 A 封面任务仍在飞时切到歌 B
		snapB := playingSnap(61, "歌B", "歌手B", 0, 210)
		snapB.ArtworkURI = uriB
		h.src.setUI(snapB)
		h.tickAt(h.now.Add(50 * time.Millisecond))

		// 放行歌 A 旧任务，等其写入 coverCh 后推进 tick：旧结果应被丢弃，紧接着发起歌 B 封面并落地
		close(releaseA)
		select {
		case r := <-h.s.coverCh:
			h.s.coverCh <- r
		case <-time.After(5 * time.Second):
			t.Fatal("歌 A 封面任务未返回")
		}
		h.manualCover = false
		h.tickAt(h.now.Add(50 * time.Millisecond)) // 丢弃 A，起 B
		h.tickAt(h.now.Add(50 * time.Millisecond)) // B 落地

		si := songInfos(h.evs)
		if len(si) != 3 {
			t.Fatalf("应依次发出 [A(空), B(空), B(图B)] 共 3 条，got %d 条: %+v", len(si), si)
		}
		if si[0].CoverBase64 != "" || si[1].CoverBase64 != "" || si[2].Name != "歌B" || si[2].CoverBase64 != "uri:coverB" {
			t.Fatalf("切歌封面串图或漏发：got %+v", si)
		}
	})
}

type fakeLegacySource struct {
	mu    sync.Mutex
	fm    *fakeMem
	valid bool
}

func (f *fakeLegacySource) Valid() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.valid
}

func (f *fakeLegacySource) ReadTwin(addr uintptr) (mem.Twin, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.fm.ReadTwin(addr)
}

func (f *fakeLegacySource) ReadBytes(addr uintptr, n int) ([]byte, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.fm.ReadBytes(addr, n)
}

func (f *fakeLegacySource) Scan(wantTwins bool, during func()) mem.Snapshot {
	f.mu.Lock()
	snap := f.fm.Scan(wantTwins, nil)
	f.mu.Unlock()
	if during != nil {
		during()
	}
	return snap
}

func (f *fakeLegacySource) setTwin(addr uintptr, tw mem.Twin) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fm.twins[addr] = tw
}

func (f *fakeLegacySource) setValid(v bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.valid = v
}

// TestRunSessionFallsBackToLegacyWhenOpenPreciseFails 验证：
//  1. openPrecise 返回 error 时，runSession 自动回退既有 legacy session 完整认歌推词；
//  2. preciseSession 完整接入 RUM（attached / track_recognized 含精确 clock_mode / late_panel_opened / detached）
//     与 FlushRUM() 并发安全幂等结算。
func TestRunSessionFallsBackToLegacyWhenOpenPreciseFails(t *testing.T) {
	t.Run("openPrecise失败回退legacy认歌推词", func(t *testing.T) {
		origOpen := openPrecise
		origWrap := wrapLegacyReader
		t.Cleanup(func() {
			openPrecise = origOpen
			wrapLegacyReader = origWrap
		})

		openPrecise = func(*mem.Reader) (preciseSource, error) {
			return nil, errors.New("layout mismatch")
		}

		synctest.Test(t, func(t *testing.T) {
			fm := &fakeMem{
				twins: map[uintptr]mem.Twin{realTwin: {Dur: 200, Pos: 1}},
				songs: np("降级老引擎歌"),
				docs:  []mem.TTMLDoc{docAt(ttmlAt(200.5, 1, 2, 3), 0x7000)},
			}
			ls := &fakeLegacySource{fm: fm, valid: true}
			wrapLegacyReader = func(*mem.Reader) legacySource { return ls }

			p := New(0, 50)
			done := make(chan struct{})
			go func() {
				defer close(done)
				p.runSession(&mem.Reader{}, 10)
			}()

			// 在 synctest 虚拟时钟下每秒推进位置 1 格，让 legacy session 判活 twin 并宣告认歌推词
			var evs []player.Event
			drain := func() {
				for {
					select {
					case e := <-p.Events():
						evs = append(evs, e)
					default:
						return
					}
				}
			}

			for sec := 1; sec <= 5; sec++ {
				ls.setTwin(realTwin, mem.Twin{Dur: 200, Pos: float64(sec)})
				time.Sleep(1 * time.Second)
				synctest.Wait()
				drain()
			}
			ls.setValid(false)
			time.Sleep(100 * time.Millisecond)
			<-done
			drain()

			si := songInfos(evs)
			if len(si) == 0 || si[0].Name != "降级老引擎歌" {
				t.Fatalf("openPrecise 失败后应自动回退 legacy session 宣告曲目，got %+v", si)
			}
			if al := allLyrics(evs); len(al) == 0 || al[0].Count != 3 {
				t.Fatalf("回退 legacy session 应正常推送 3 行歌词，got %+v", al)
			}
			if !slices.Contains(statuses(evs), "playing") {
				t.Fatalf("回退 legacy session 应报 playing，got %v", statuses(evs))
			}
		})
	})

	t.Run("preciseSession_RUM全链路与FlushRUM结算", func(t *testing.T) {
		col := startAMRUMCollector(t)
		before := player.TracksRecognizedTotal()

		h := newPreciseHarness(t)
		h.s.rum = h.p.registerRUM(h.s.rum, h.now, 18)

		// 曲目 1：CMTimebase 时钟 + 有歌词 + 原图封面
		const uri1 = "amp-artwork-id://1.dbid/12345678-1234-1234-1234-123456789abc_sk1"
		h.src.setArtwork(uri1, makeTestJPEG(t, 200, 200), "image/jpeg", true)
		h.src.setDocs(docAt(ttmlAt(200.5, 1, 5), 0x8000))
		s1 := playingSnap(100, "RUM曲1", "歌手1", 1, 200)
		s1.HasLyricsInfo = true
		s1.ArtworkURI = uri1
		h.src.setUI(s1)
		h.src.setClock(mem.AgentClockSample{
			Kind:     mem.AgentClockCMTimebase,
			TBAddr:   0x9100,
			TBRate:   1.0,
			TBPosSec: 1.2,
			TBC0Sec:  1.2,
		})
		t0 := h.now
		h.tickAt(t0)
		h.tickAt(t0.Add(50 * time.Millisecond)) // 封面落地并结算曲目 1

		// 曲目 2：初始关面板（无歌词）→ 15s 判无词 → 20s 晚开面板救回（触发 late_panel_opened）
		s2 := playingSnap(101, "RUM曲2", "歌手2", 0, 180)
		s2.HasLyricsInfo = false
		h.src.setUI(s2)
		h.src.setClock(mem.AgentClockSample{Kind: mem.AgentClockNone})
		h.tickAt(t0.Add(1 * time.Second))
		h.tickAt(t0.Add(16 * time.Second)) // 15s 判无词并结算曲目 2

		s2.HasLyricsInfo = true
		s2.UIPosSec = 20
		h.src.setUI(s2)
		h.src.setDocs(docAt(ttmlAt(180.5, 1, 5), 0x8100))
		h.tickAt(t0.Add(21 * time.Second)) // 晚开面板救回

		// 曲目 3：刚宣告尚在 15s 宽限期内，调用 FlushRUM() 冲刷结算待报曲目 + detached
		s3 := playingSnap(102, "RUM曲3", "歌手3", 0, 190)
		s3.HasLyricsInfo = false
		h.src.setUI(s3)
		h.tickAt(t0.Add(22 * time.Second))

		h.p.FlushRUM()
		// 后续会话退出 endSessionRUM 不得重复结算
		h.p.endSessionRUM(h.s.rum, "process_exited")

		if delta := player.TracksRecognizedTotal() - before; delta != 3 {
			t.Fatalf("应共结算 3 首曲目，实得增量 %d", delta)
		}

		_, evs := col.flushAndRead()
		var attached, detached map[string]any
		var tracks []map[string]any
		var lateCnt int
		for _, ev := range evs {
			if ev.Props["player"] != PlayerName {
				continue
			}
			switch ev.Event {
			case "player_session":
				if ev.Props["action"] == "attached" {
					attached = ev.Props
				} else if ev.Props["action"] == "detached" {
					detached = ev.Props
				}
			case "track_recognized":
				tracks = append(tracks, ev.Props)
			case "track_lyric_updated":
				if ev.Props["reason"] == "late_panel_opened" {
					lateCnt++
				}
			}
		}
		if attached == nil || detached == nil || detached["tracks_played"] != float64(3) || detached["disconnect_cause"] != "stopped" {
			t.Fatalf("player_session 异常：attached=%#v detached=%#v", attached, detached)
		}
		if len(tracks) != 3 {
			t.Fatalf("期望 3 条 track_recognized，实得 %d", len(tracks))
		}
		if tracks[0]["clock_mode"] != "precise_cmtimebase" || tracks[0]["lyric_source"] != "memory_ttml" || tracks[0]["cover_action"] != player.CoverActionResized800 {
			t.Errorf("曲目 1 track_recognized 异常：%#v", tracks[0])
		}
		if tracks[1]["clock_mode"] != "precise_uipos" || tracks[1]["lyric_source"] != "none" {
			t.Errorf("曲目 2 track_recognized 异常：%#v", tracks[1])
		}
		if lateCnt != 1 {
			t.Errorf("期望 1 条 late_panel_opened，实得 %d", lateCnt)
		}
	})
}

func makePlaceholderCoverPNG(t *testing.T, size int) []byte {
	t.Helper()
	noteTmpl := [32]uint32{
		0x0000003f, 0x00000fff, 0x0003ffff, 0x003fffff,
		0x007fffff, 0x007fffff, 0x007fffff, 0x007fffff,
		0x007fff03, 0x007fc003, 0x00700003, 0x00700003,
		0x00700003, 0x00700003, 0x00700003, 0x00700003,
		0x00700003, 0x00700003, 0x00700003, 0x00700003,
		0x0070000f, 0x007000ff, 0x007003ff, 0x007007ff,
		0x0ff00fff, 0x3ff00fff, 0xfff007fe, 0xfff003fc,
		0xffe000e0, 0xffe00000, 0x7fc00000, 0x3f000000,
	}
	img := image.NewNRGBA(image.Rect(0, 0, size, size))
	bg := color.NRGBA{R: 12, G: 12, B: 12, A: 255}
	note := color.NRGBA{R: 58, G: 58, B: 58, A: 255}
	for y := 0; y < size; y++ {
		for x := 0; x < size; x++ {
			img.SetNRGBA(x, y, bg)
		}
	}
	bw := max(1, int(float64(size)*0.26))
	bh := max(1, int(float64(size)*0.33))
	x0 := (size - bw) / 2
	y0 := (size - bh) / 2
	for y := y0; y < y0+bh; y++ {
		ty := min(31, (y-y0)*32/bh)
		row := noteTmpl[ty]
		for x := x0; x < x0+bw; x++ {
			tx := min(31, (x-x0)*32/bw)
			if row&(uint32(1)<<(31-tx)) != 0 {
				img.SetNRGBA(x, y, note)
			}
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	if !mem.IsPlaceholderCover(buf.Bytes()) {
		t.Fatalf("测试夹具必须满足 mem.IsPlaceholderCover == true")
	}
	return buf.Bytes()
}

// TestPreciseSessionArtworkFallbackPropStore 验证 Finding 3（#272）：
// 当可选增强 Artwork.Uri 模板失配（ArtworkFallback=true）时，精确会话维持精确播放态与亚秒时钟，
// 仅局部回退扫描 PropStore 封面并经后台 IsPlaceholderCover 滤除占位图，支持退避补发与 staleCover 拦截。
func TestPreciseSessionArtworkFallbackPropStore(t *testing.T) {
	placeholder := makePlaceholderCoverPNG(t, 200)
	realCover1 := makeTestJPEG(t, 120, 120)
	realCover2 := makeTestJPEG(t, 160, 160)

	t.Run("占位图滤除不阻断状态与亚秒时钟_0.3s后真封面异步补发并结算RUM", func(t *testing.T) {
		col := startAMRUMCollector(t)
		h := newPreciseHarness(t)
		h.s.rum = h.p.registerRUM(h.s.rum, h.now, 12)

		snap := playingSnap(201, "晚风", "陈婧霏", 1.0, 200)
		snap.Album = "晚风集"
		snap.ArtworkFallback = true
		h.src.setUI(snap)
		h.src.setClock(mem.AgentClockSample{
			Kind:     mem.AgentClockCMTimebase,
			TBAddr:   0x9200,
			TBRate:   1.0,
			TBPosSec: 1.2,
			TBC0Sec:  1.2,
		})
		// 首次 PropStore 仅含占位图，验证滤除后不发带图事件且精确状态/亚秒时钟不受阻
		h.src.setNowPlayings(
			mem.NowPlaying{Title: "晚风", Artist: "陈婧霏", Album: "晚风集", Full: true, Cover: placeholder, CoverMIME: "image/png"},
		)

		t0 := h.now
		h.tickAt(t0)
		if si := songInfos(h.evs); len(si) != 1 || si[0].CoverBase64 != "" {
			t.Fatalf("宣告拍应先发空封面 song_info_update，got %+v", si)
		}
		if got := statuses(h.evs); !slices.Equal(got, []string{"playing"}) {
			t.Fatalf("宣告拍应报 playing，got %v", got)
		}

		// t0+50ms：消化首次占位图过滤结果，排入 0.3s 退避，绝不发占位图；精确亚秒时钟照常推进
		h.src.setClock(mem.AgentClockSample{
			Kind:     mem.AgentClockCMTimebase,
			TBAddr:   0x9200,
			TBRate:   1.0,
			TBPosSec: 1.25,
			TBC0Sec:  1.25,
		})
		h.tickAt(t0.Add(50 * time.Millisecond))
		if si := songInfos(h.evs); len(si) != 1 {
			t.Fatalf("占位图不得触发带图 song_info_update，got %d 条: %+v", len(si), si)
		}
		if math.Abs(h.s.lastPos-1.25) > 1e-6 {
			t.Fatalf("亚秒 CMTimebase 时钟应正常推进至 1.25s，got %.3f", h.s.lastPos)
		}

		// PropStore 换上非占位真封面；未满 0.3s 退避不重扫
		h.src.setNowPlayings(mem.NowPlaying{
			Title: "晚风", Artist: "陈婧霏", Album: "晚风集", Full: true,
			Cover: realCover1, CoverMIME: "image/jpeg",
		})
		h.tickAt(t0.Add(300 * time.Millisecond))
		if len(songInfos(h.evs)) != 1 {
			t.Fatalf("未满 0.3s 退避不应提前重扫补发")
		}

		// 满 0.3s（t0+350ms）发起重试，t0+400ms 异步落地补发 cover_base64
		h.tickAt(t0.Add(350 * time.Millisecond))
		h.tickAt(t0.Add(400 * time.Millisecond))
		si := songInfos(h.evs)
		if len(si) != 2 {
			t.Fatalf("0.3s 换成真封面后应异步补发带图 song_info_update，got %d 条", len(si))
		}
		if si[1].Cover != "" || !strings.HasPrefix(si[1].CoverBase64, "data:image/") {
			t.Fatalf("补发封面格式异常: cover=%q prefix=%q", si[1].Cover, si[1].CoverBase64[:min(24, len(si[1].CoverBase64))])
		}

		// 满 lyricGrace 结算 RUM，验证 clock_mode 与 cover_action
		h.src.setClock(mem.AgentClockSample{
			Kind:     mem.AgentClockCMTimebase,
			TBAddr:   0x9200,
			TBRate:   1.0,
			TBPosSec: 17.2,
			TBC0Sec:  17.2,
		})
		h.tickAt(t0.Add(16 * time.Second))
		h.p.endSessionRUM(h.s.rum, "process_exited")
		_, evs := col.flushAndRead()
		var trackProps map[string]any
		for _, ev := range evs {
			if ev.Event == "track_recognized" && ev.Props["player"] == PlayerName {
				trackProps = ev.Props
			}
		}
		if trackProps == nil {
			t.Fatalf("期望结算 1 条 track_recognized RUM 事件")
		}
		if trackProps["clock_mode"] != "precise_cmtimebase" || trackProps["cover_action"] != player.CoverActionResized800 {
			t.Fatalf("RUM track_recognized 字段异常: %#v", trackProps)
		}
	})

	t.Run("重试耗尽仍只有占位图绝不发出并结算CoverActionNone", func(t *testing.T) {
		col := startAMRUMCollector(t)
		h := newPreciseHarness(t)
		h.s.rum = h.p.registerRUM(h.s.rum, h.now, 12)

		snap := playingSnap(202, "占位曲", "歌手P", 0, 200)
		snap.Album = "占位专辑"
		snap.ArtworkFallback = true
		h.src.setUI(snap)
		h.src.setNowPlayings(mem.NowPlaying{
			Title: "占位曲", Artist: "歌手P", Album: "占位专辑", Full: true,
			Cover: placeholder, CoverMIME: "image/png",
		})

		// 走完初始 + 5 档退避（0.3s / 1s / 3s / 7s / 15s）并额外多跑若干拍验证耗尽后不再扫描
		cur := h.now
		h.tickAt(cur) // 初始尝试
		cur = cur.Add(50 * time.Millisecond)
		h.tickAt(cur) // 消化失败，排入 +0.3s
		for _, step := range preciseCoverRetrySteps {
			cur = cur.Add(step)
			h.tickAt(cur) // 触发本档重试
			cur = cur.Add(50 * time.Millisecond)
			h.tickAt(cur) // 消化失败，排入下一档或耗尽
		}
		callsAfterExhaust := h.src.getScanNowPlayingCalls()
		if callsAfterExhaust != 1+len(preciseCoverRetrySteps) {
			t.Fatalf("应共扫描 %d 次（初始+5档退避），got %d", 1+len(preciseCoverRetrySteps), callsAfterExhaust)
		}
		if !h.s.coverDone || h.s.coverPending {
			t.Fatalf("重试耗尽后应置 coverDone=true 且 coverPending=false，got done=%v pending=%v", h.s.coverDone, h.s.coverPending)
		}

		// 耗尽后继续推进 30s，不应再扫描也不应发出任何带图 song_info_update
		h.tickAt(cur.Add(15 * time.Second))
		h.tickAt(cur.Add(30 * time.Second))
		if h.src.getScanNowPlayingCalls() != callsAfterExhaust {
			t.Fatalf("重试耗尽后不得继续调用 ScanNowPlaying，got %d > %d", h.src.getScanNowPlayingCalls(), callsAfterExhaust)
		}
		si := songInfos(h.evs)
		if len(si) != 1 || si[0].CoverBase64 != "" {
			t.Fatalf("重试耗尽仍为占位图时绝不得发出带图 song_info_update，got %+v", si)
		}

		h.p.endSessionRUM(h.s.rum, "process_exited")
		_, evs := col.flushAndRead()
		var trackProps map[string]any
		for _, ev := range evs {
			if ev.Event == "track_recognized" && ev.Props["player"] == PlayerName {
				trackProps = ev.Props
			}
		}
		if trackProps == nil || trackProps["cover_action"] != player.CoverActionNone {
			t.Fatalf("重试耗尽应结算 cover_action=none，got %#v", trackProps)
		}
	})

	t.Run("跨歌异专辑staleCover拦截换新图补发_同专辑同图直收", func(t *testing.T) {
		h := newPreciseHarness(t)
		t0 := h.now

		// 1. 曲目 A（专辑 A）拿到 realCover1
		snapA := playingSnap(301, "曲A", "歌手A", 0, 200)
		snapA.Album = "专辑A"
		snapA.ArtworkFallback = true
		h.src.setUI(snapA)
		h.src.setNowPlayings(mem.NowPlaying{
			Title: "曲A", Artist: "歌手A", Album: "专辑A", Full: true,
			Cover: realCover1, CoverMIME: "image/jpeg",
		})
		h.tickAt(t0)
		h.tickAt(t0.Add(50 * time.Millisecond))
		siA := songInfos(h.evs)
		if len(siA) != 2 || siA[1].CoverBase64 == "" {
			t.Fatalf("前置：曲 A 应落地封面 realCover1，got %+v", siA)
		}
		coverAURI := siA[1].CoverBase64

		// 2. 切到异专辑曲目 B（专辑 B），PropStore 仍残留上一首 realCover1
		fromB := h.mark()
		tB := t0.Add(1 * time.Second)
		snapB := playingSnap(302, "曲B", "歌手B", 0, 210)
		snapB.Album = "专辑B"
		snapB.ArtworkFallback = true
		h.src.setUI(snapB)
		h.src.setNowPlayings(mem.NowPlaying{
			Title: "曲B", Artist: "歌手B", Album: "专辑B", Full: true,
			Cover: realCover1, CoverMIME: "image/jpeg",
		})
		h.tickAt(tB)                             // 宣告空图；扫描看到 staleCover 被拒，排入 +0.3s
		h.tickAt(tB.Add(300 * time.Millisecond)) // 0.3s 处仍在 coverHold(2.5s) 内，继续被拒，排入 +1s
		if siB := songInfos(h.since(fromB)); len(siB) != 1 || siB[0].CoverBase64 != "" {
			t.Fatalf("coverHold 内异专辑旧图应被拒收不发出，got %+v", siB)
		}

		// 在 coverHold 内 PropStore 换成真新图 realCover2 → 满 +1s 退避（tB+1.3s）即采纳并补发
		h.src.setNowPlayings(mem.NowPlaying{
			Title: "曲B", Artist: "歌手B", Album: "专辑B", Full: true,
			Cover: realCover2, CoverMIME: "image/jpeg",
		})
		h.tickAt(tB.Add(1300 * time.Millisecond))
		h.tickAt(tB.Add(1350 * time.Millisecond))
		siB := songInfos(h.since(fromB))
		if len(siB) != 2 || siB[1].CoverBase64 == "" || siB[1].CoverBase64 == coverAURI {
			t.Fatalf("换新图后应异步补发曲 B 自己的封面（且不同于曲 A），got len=%d sameAsA=%v", len(siB), len(siB) >= 2 && siB[1].CoverBase64 == coverAURI)
		}
		coverBURI := siB[1].CoverBase64

		// 3. 切到同专辑曲目 C（同专辑 B），PropStore 带同一张 realCover2 → 不受 coverHold 拦截直接接受
		fromC := h.mark()
		tC := tB.Add(2 * time.Second)
		snapC := playingSnap(303, "曲C", "歌手B", 0, 190)
		snapC.Album = "专辑B"
		snapC.ArtworkFallback = true
		h.src.setUI(snapC)
		h.src.setNowPlayings(mem.NowPlaying{
			Title: "曲C", Artist: "歌手B", Album: "专辑B", Full: true,
			Cover: realCover2, CoverMIME: "image/jpeg",
		})
		h.tickAt(tC)
		h.tickAt(tC.Add(50 * time.Millisecond))
		siC := songInfos(h.since(fromC))
		if len(siC) != 2 || siC[1].CoverBase64 != coverBURI {
			t.Fatalf("同专辑同图应在首轮直接接受并补发，got %+v", siC)
		}

		// 4. 独立会话首曲拿图后经停播清屏（resetTrackState）再播异专辑曲目，旧图在 coverHold 内仍应被拦
		h2 := newPreciseHarness(t)
		t1 := h2.now
		snap1 := playingSnap(304, "清屏前曲", "歌手1", 0, 200)
		snap1.Album = "专辑1"
		snap1.ArtworkFallback = true
		h2.src.setUI(snap1)
		h2.src.setNowPlayings(mem.NowPlaying{
			Title: "清屏前曲", Artist: "歌手1", Album: "专辑1", Full: true,
			Cover: realCover1, CoverMIME: "image/jpeg",
		})
		h2.tickAt(t1)
		h2.tickAt(t1.Add(50 * time.Millisecond))

		tStop := t1.Add(1 * time.Second)
		h2.src.setUI(mem.UISnapshot{Kind: mem.UIStateNoSong})
		h2.tickAt(tStop)
		h2.tickAt(tStop.Add(250 * time.Millisecond))

		fromD := h2.mark()
		tD := tStop.Add(500 * time.Millisecond)
		snapD := playingSnap(305, "清屏后曲", "歌手D", 0, 200)
		snapD.Album = "专辑D"
		snapD.ArtworkFallback = true
		h2.src.setUI(snapD)
		h2.src.setNowPlayings(mem.NowPlaying{
			Title: "清屏后曲", Artist: "歌手D", Album: "专辑D", Full: true,
			Cover: realCover1, CoverMIME: "image/jpeg",
		})
		h2.tickAt(tD)
		h2.tickAt(tD.Add(300 * time.Millisecond))
		if siD := songInfos(h2.since(fromD)); len(siD) != 1 || siD[0].CoverBase64 != "" {
			t.Fatalf("清屏后重播异专辑曲 D 残留上一首旧图应在 coverHold 内被拒，got %+v", siD)
		}
	})

	t.Run("正常模式ArtworkFallback为false时零调用ScanNowPlaying", func(t *testing.T) {
		h := newPreciseHarness(t)
		t0 := h.now

		// 情况 A：正常模式且 ArtworkURI == ""（无封面曲目）
		snapNoArt := playingSnap(401, "无图曲", "歌手N", 0, 200)
		snapNoArt.ArtworkFallback = false
		snapNoArt.ArtworkURI = ""
		h.src.setUI(snapNoArt)
		h.src.setNowPlayings(mem.NowPlaying{
			Title: "无图曲", Artist: "歌手N", Full: true,
			Cover: realCover1, CoverMIME: "image/jpeg",
		})
		h.tickAt(t0)
		h.tickAt(t0.Add(500 * time.Millisecond))
		h.tickAt(t0.Add(5 * time.Second))
		if n := h.src.getScanNowPlayingCalls(); n != 0 {
			t.Fatalf("ArtworkFallback=false 且 ArtworkURI=\"\" 时严禁调用 ScanNowPlaying，got %d", n)
		}

		// 情况 B：正常模式且 ArtworkURI != ""（走本地缓存原图路径）
		const uri = "amp-artwork-id://1.dbid/22222222-3333-4444-5555-666666666666_sk1"
		h.src.setArtwork(uri, realCover1, "image/jpeg", true)
		snapWithArt := playingSnap(402, "原图曲", "歌手N", 0, 200)
		snapWithArt.ArtworkFallback = false
		snapWithArt.ArtworkURI = uri
		h.src.setUI(snapWithArt)
		h.tickAt(t0.Add(6 * time.Second))
		h.tickAt(t0.Add(6050 * time.Millisecond))
		if n := h.src.getScanNowPlayingCalls(); n != 0 {
			t.Fatalf("ArtworkFallback=false 且有 ArtworkURI 时严禁调用 ScanNowPlaying，got %d", n)
		}
	})

	t.Run("同拍多副本并存跳过占位图直接命中真图且Full优先", func(t *testing.T) {
		origNorm := coverDataURI
		coverDataURI = func(_ string, b []byte, _ string) string {
			switch len(b) {
			case len(realCover1):
				return "uri:real1"
			case len(realCover2):
				return "uri:real2"
			default:
				return "uri:other"
			}
		}
		t.Cleanup(func() { coverDataURI = origNorm })

		// 1. 两份同曲 Full=true（先占位图、后真图）→ 首次直接跳过占位图补发后一份真图，无需退避
		h1 := newPreciseHarness(t)
		snap1 := playingSnap(501, "双副本曲", "歌手M", 0, 200)
		snap1.Album = "专辑M"
		snap1.ArtworkFallback = true
		h1.src.setUI(snap1)
		h1.src.setNowPlayings(
			mem.NowPlaying{Title: "双副本曲", Artist: "歌手M", Album: "专辑M", Full: true, Cover: placeholder, CoverMIME: "image/png"},
			mem.NowPlaying{Title: "双副本曲", Artist: "歌手M", Album: "专辑M", Full: true, Cover: realCover1, CoverMIME: "image/jpeg"},
		)
		h1.tickAt(h1.now)
		h1.tickAt(h1.now.Add(50 * time.Millisecond))
		si1 := songInfos(h1.evs)
		if len(si1) != 2 || si1[1].CoverBase64 != "uri:real1" {
			t.Fatalf("两份 Full=true（先占位图后真图）应在首轮直接跳过占位图补发真图，got %+v", si1)
		}
		if n := h1.src.getScanNowPlayingCalls(); n != 1 {
			t.Fatalf("首轮即命中真图不应触发额外退避扫描，got %d 次", n)
		}

		// 2. Full=true 占位图 + Full=false 真图并存 → 跳过 Full 占位图后命中非 Full 真图
		h2 := newPreciseHarness(t)
		snap2 := playingSnap(502, "混副本曲", "歌手M", 0, 200)
		snap2.Album = "专辑M"
		snap2.ArtworkFallback = true
		h2.src.setUI(snap2)
		h2.src.setNowPlayings(
			mem.NowPlaying{Title: "混副本曲", Artist: "歌手M", Album: "专辑M", Full: true, Cover: placeholder, CoverMIME: "image/png"},
			mem.NowPlaying{Title: "混副本曲", Artist: "歌手M", Album: "专辑M", Full: false, Cover: realCover2, CoverMIME: "image/jpeg"},
		)
		h2.tickAt(h2.now)
		h2.tickAt(h2.now.Add(50 * time.Millisecond))
		si2 := songInfos(h2.evs)
		if len(si2) != 2 || si2[1].CoverBase64 != "uri:real2" {
			t.Fatalf("Full=true 占位图 + Full=false 真图并存应跳过占位图补发真图，got %+v", si2)
		}
		if n := h2.src.getScanNowPlayingCalls(); n != 1 {
			t.Fatalf("首轮即命中非 Full 真图不应触发额外退避扫描，got %d 次", n)
		}

		// 3. Full=false 真图（在前）+ Full=true 真图（在后）并存 → Full 优先组在前，采用 Full 真图
		h3 := newPreciseHarness(t)
		snap3 := playingSnap(503, "优先Full曲", "歌手M", 0, 200)
		snap3.Album = "专辑M"
		snap3.ArtworkFallback = true
		h3.src.setUI(snap3)
		h3.src.setNowPlayings(
			mem.NowPlaying{Title: "优先Full曲", Artist: "歌手M", Album: "专辑M", Full: false, Cover: realCover1, CoverMIME: "image/jpeg"},
			mem.NowPlaying{Title: "优先Full曲", Artist: "歌手M", Album: "专辑M", Full: true, Cover: realCover2, CoverMIME: "image/jpeg"},
		)
		h3.tickAt(h3.now)
		h3.tickAt(h3.now.Add(50 * time.Millisecond))
		si3 := songInfos(h3.evs)
		if len(si3) != 2 || si3[1].CoverBase64 != "uri:real2" {
			t.Fatalf("多份真图并存时应优先采用 Full=true 副本，got %+v", si3)
		}
	})

	t.Run("UISnapshot无Album仅PropStore带Album时prevAlbum对称生效", func(t *testing.T) {
		h := newPreciseHarness(t)
		t0 := h.now

		// 曲 1：UISnapshot.Album 与 Subtitle 均为空，仅 PropStore 提供专辑 "仅存储专辑A"
		snap1 := playingSnap(601, "无UI专辑曲1", "歌手S", 0, 200)
		snap1.Album = ""
		snap1.Subtitle = ""
		snap1.ArtworkFallback = true
		h.src.setUI(snap1)
		h.src.setNowPlayings(mem.NowPlaying{
			Title: "无UI专辑曲1", Artist: "歌手S", Album: "仅存储专辑A", Full: true,
			Cover: realCover1, CoverMIME: "image/jpeg",
		})
		h.tickAt(t0)
		h.tickAt(t0.Add(50 * time.Millisecond))
		si1 := songInfos(h.evs)
		if len(si1) != 2 || si1[1].CoverBase64 == "" {
			t.Fatalf("前置：曲 1 应落地封面，got %+v", si1)
		}
		cover1URI := si1[1].CoverBase64

		// 曲 2：同样无 UI Album，PropStore 同专辑 "仅存储专辑A" + 同图 → coverHold 内应直接放行
		from2 := h.mark()
		t2 := t0.Add(500 * time.Millisecond)
		snap2 := playingSnap(602, "无UI专辑曲2", "歌手S", 0, 200)
		snap2.Album = ""
		snap2.Subtitle = ""
		snap2.ArtworkFallback = true
		h.src.setUI(snap2)
		h.src.setNowPlayings(mem.NowPlaying{
			Title: "无UI专辑曲2", Artist: "歌手S", Album: "仅存储专辑A", Full: true,
			Cover: realCover1, CoverMIME: "image/jpeg",
		})
		h.tickAt(t2)
		h.tickAt(t2.Add(50 * time.Millisecond))
		if si2 := songInfos(h.since(from2)); len(si2) != 2 || si2[1].CoverBase64 != cover1URI {
			t.Fatalf("仅 PropStore 同专辑同图应在 coverHold 内直接放行，got %+v", si2)
		}

		// 曲 3：同样无 UI Album，PropStore 异专辑 "仅存储专辑B" + 残留同图 → coverHold 内应被拦
		from3 := h.mark()
		t3 := t2.Add(500 * time.Millisecond)
		snap3 := playingSnap(603, "无UI专辑曲3", "歌手S", 0, 200)
		snap3.Album = ""
		snap3.Subtitle = ""
		snap3.ArtworkFallback = true
		h.src.setUI(snap3)
		h.src.setNowPlayings(mem.NowPlaying{
			Title: "无UI专辑曲3", Artist: "歌手S", Album: "仅存储专辑B", Full: true,
			Cover: realCover1, CoverMIME: "image/jpeg",
		})
		h.tickAt(t3)
		h.tickAt(t3.Add(300 * time.Millisecond))
		if si3 := songInfos(h.since(from3)); len(si3) != 1 || si3[0].CoverBase64 != "" {
			t.Fatalf("仅 PropStore 异专辑残留旧图应在 coverHold 内被拒收，got %+v", si3)
		}
	})

	t.Run("极简灰黑方块封面不被误判为占位图当拍异步补发", func(t *testing.T) {
		img := image.NewNRGBA(image.Rect(0, 0, 256, 256))
		bg := color.NRGBA{R: 12, G: 12, B: 12, A: 255}
		fg := color.NRGBA{R: 58, G: 58, B: 58, A: 255}
		for y := 0; y < 256; y++ {
			for x := 0; x < 256; x++ {
				if x >= 112 && x < 144 && y >= 112 && y < 144 {
					img.SetNRGBA(x, y, fg)
				} else {
					img.SetNRGBA(x, y, bg)
				}
			}
		}
		var buf bytes.Buffer
		if err := png.Encode(&buf, img); err != nil {
			t.Fatalf("png.Encode: %v", err)
		}
		minimalDarkCover := buf.Bytes()

		h := newPreciseHarness(t)
		snap := playingSnap(701, "极简方块专辑曲", "极简艺人", 0, 200)
		snap.Album = "Minimal Dark"
		snap.ArtworkFallback = true
		h.src.setUI(snap)
		h.src.setNowPlayings(mem.NowPlaying{
			Title: "极简方块专辑曲", Artist: "极简艺人", Album: "Minimal Dark", Full: true,
			Cover: minimalDarkCover, CoverMIME: "image/png",
		})
		h.tickAt(h.now)
		h.tickAt(h.now.Add(50 * time.Millisecond))

		si := songInfos(h.evs)
		if len(si) != 2 || !strings.HasPrefix(si[1].CoverBase64, "data:image/") {
			t.Fatalf("极简灰黑方块封面不应被占位图过滤器误杀，应当拍异步补发 cover_base64，got %+v", si)
		}
		if n := h.src.getScanNowPlayingCalls(); n != 1 {
			t.Fatalf("首轮放行极简封面不应触发重试扫描，got %d 次", n)
		}
	})
}

// TestTTMLTrackerAllowPreAttachLegacyZeroAndPreciseDelayed 单元测试共用 ttmlTracker：
//  1. legacy 入口：beginSong 前（trackSeq=0）首次全扫置 firstScanSeq=1，第 1 首（trackSeq=1）放行、第 2 首（trackSeq=2）起拒绝；
//  2. precise 入口：第 1 首关面板零扫、第 2 首（trackSeq=2）首次开面板全扫置 firstScanSeq=2，第 2 首放行、第 3 首（trackSeq=3）起拒绝；
//  3. candidates 按 |docDur - durSec| < 0.5s 隔离同键异长版本；migrateOwner 与 revokeAdopted 精准维护归属且不误伤其他曲目。
func TestTTMLTrackerAllowPreAttachLegacyZeroAndPreciseDelayed(t *testing.T) {
	t0 := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

	t.Run("legacy入口_trackSeq为0首扫供第1首放行第2首拒绝", func(t *testing.T) {
		tr := newTTMLTracker()
		if tr.allowPreAttach(0) || tr.allowPreAttach(1) {
			t.Fatalf("未执行过首次扫描前 allowPreAttach 应恒为 false")
		}
		doc := docAt(ttmlAt(200.5, 2, 6), 0x6000)
		tr.noteDocs([]mem.TTMLDoc{doc}, "", false, 0, t0)
		if tr.firstScanSeq != 1 {
			t.Fatalf("legacy 首扫（trackSeq=0）应置 firstScanSeq=1，got %d", tr.firstScanSeq)
		}
		if tr.allowPreAttach(0) {
			t.Fatalf("trackSeq=0 不得放行 allowPreAttach")
		}
		if !tr.allowPreAttach(1) {
			t.Fatalf("第 1 首（trackSeq=1）应放行 allowPreAttach")
		}
		if tr.allowPreAttach(2) {
			t.Fatalf("第 2 首（trackSeq=2）起必须拒绝 allowPreAttach")
		}
		if o := tr.docOwner[hashDoc(doc.Text)]; o != preAttachOwner {
			t.Fatalf("首扫存量文档归属应为 preAttachOwner，got %q", o)
		}
	})

	t.Run("precise入口_第1首关面板零扫第2首首扫放行第3首拒绝", func(t *testing.T) {
		tr := newTTMLTracker()
		doc := docAt(ttmlAt(210.4, 3, 9), 0x6100)
		// 第 1 首未扫，第 2 首首次开面板调用 noteDocs(trackSeq=2)
		tr.noteDocs([]mem.TTMLDoc{doc}, "adam:200", true, 2, t0)
		if tr.firstScanSeq != 2 {
			t.Fatalf("precise 第 2 首首扫应置 firstScanSeq=2，got %d", tr.firstScanSeq)
		}
		if !tr.allowPreAttach(2) {
			t.Fatalf("触发首扫的第 2 首（trackSeq=2）应放行 allowPreAttach")
		}
		if tr.allowPreAttach(3) {
			t.Fatalf("第 3 首（trackSeq=3）起必须拒绝 allowPreAttach")
		}
	})

	t.Run("candidates时长隔离与migrateOwner_revokeAdopted互不误伤", func(t *testing.T) {
		tr := newTTMLTracker()
		tr.noteDocs(nil, "", false, 1, t0)

		docShort := docAt(ttmlAt(192.0, 2, 6, 10), 0x6200)
		docOther := docAt(ttmlAt(240.0, 4, 8), 0x6300)
		tr.noteDocs([]mem.TTMLDoc{docShort}, metaKey("同名曲", ""), true, 2, t0.Add(time.Second))
		tr.noteDocs([]mem.TTMLDoc{docOther}, "adam:other", true, 3, t0.Add(2*time.Second))

		// 迁移本曲归属到细化后的 adam 键，不得影响其他曲目
		tr.migrateOwner(metaKey("同名曲", ""), "adam:short", t0.Add(time.Second))
		if tr.docOwner[hashDoc(docShort.Text)] != "adam:short" {
			t.Fatalf("本曲新副本应迁移至 adam:short，got %q", tr.docOwner[hashDoc(docShort.Text)])
		}
		if tr.docOwner[hashDoc(docOther.Text)] != "adam:other" {
			t.Fatalf("migrateOwner 不得误改其他曲目归属，got %q", tr.docOwner[hashDoc(docOther.Text)])
		}

		// 记录实测时长 202.2s：202.0s 兼容放行（差 0.2s < 0.5s），300.0s 现场版被隔离跳过
		hShort := hashDoc(docShort.Text)
		tr.recordAdopted(hShort, "adam:short", 202.2)
		if cands := tr.candidates(nil, 202.0); len(cands) != 2 {
			t.Fatalf("202.0s 应包含差值 < 0.5s 的留存文档（共 2 份），got %d", len(cands))
		}
		candsLong := tr.candidates(nil, 300.0)
		for _, c := range candsLong {
			if hashDoc(c.Text) == hShort {
				t.Fatalf("300.0s 现场版不得并入 docDur=202.2s 的短版留存文档")
			}
		}

		// revokeAdopted 使用错误 key 不得误删其他曲目，使用正确 key 精准撤回 owner/dur/kept
		tr.revokeAdopted(hashDoc(docOther.Text), "adam:short")
		if tr.docOwner[hashDoc(docOther.Text)] != "adam:other" {
			t.Fatalf("revokeAdopted 传入不匹配 key 不得误删其他曲目")
		}
		tr.revokeAdopted(hShort, "adam:short")
		if tr.docOwner[hShort] != preAttachOwner {
			t.Fatalf("revokeAdopted 后归属应重置为 preAttachOwner，got %q", tr.docOwner[hShort])
		}
		if _, hasDur := tr.docDur[hShort]; hasDur {
			t.Fatalf("revokeAdopted 后应删除 docDur 记录")
		}
		if _, hasKept := tr.docKept[hShort]; hasKept {
			t.Fatalf("revokeAdopted 后应删除 docKept 留存")
		}
	})
}

// TestPreciseSessionLocalFileSeekPauseDebounced 验证本地音频点击/拖动跳转瞬态暂停去抖（#272）：
//  1. 播放本地文件期间 IsPlaying=false 短暂闪落 150ms 并跳转进度：对外维持 playing、零 playback_pause、
//     零 status_update paused，恢复确认跳转后仅发单条 EventPlaybackResume + 目标行 lyric_update；
//  2. 真暂停持续满 350ms（无滑块位移）：正常发单次 EventPlaybackPause + status_update paused，且暂停态停止发 position_sample。
func TestPreciseSessionLocalFileSeekPauseDebounced(t *testing.T) {
	h := newPreciseHarness(t)
	// 行0: 10s, 行1: 45s, 行2: 65s
	h.src.setDocs(docAt(ttmlAt(200.5, 10, 45, 65), 0x6400))

	t0 := h.now
	snap := playingSnap(701, "20221201-黎-堕", "", 46, 200)
	snap.HasLyricsInfo = true
	h.src.setUI(snap)
	h.src.setClock(mem.AgentClockSample{
		Kind:         mem.AgentClockAudioEngine,
		AEAddr:       0xAA01,
		AESampleRate: 48000,
		AEFrames:     48000,
	})
	h.tickAt(t0)
	if idxs := lineIdxs(h.evs); !slices.Equal(idxs, []int{1}) {
		t.Fatalf("前置：46s 应已推第 1 行，got %v", idxs)
	}

	// 1) 点击跳转进度条到 67s：AudioEngine 拆毁重建导致 IsPlaying 短暂闪落为 false 共 150ms，随后恢复播放
	fromSeek := h.mark()
	pSnap := pausedSnap(701, "20221201-黎-堕", "", 46, 200)
	pSnap.HasLyricsInfo = true
	h.src.setUI(pSnap)
	h.src.setClock(mem.AgentClockSample{Kind: mem.AgentClockNone})
	h.tickAt(t0.Add(50 * time.Millisecond))
	h.tickAt(t0.Add(150 * time.Millisecond))

	// 150ms 内 s.playing 必须仍为 true，零暂停事件、零 paused 状态
	if !h.s.playing {
		t.Fatalf("150ms 瞬态 !IsPlaying 期间对外 s.playing 必须维持 true")
	}
	if n := count(h.since(fromSeek), player.EventPlaybackPause); n != 0 {
		t.Fatalf("150ms 瞬态不得发 EventPlaybackPause，got %d", n)
	}
	if got := statuses(h.since(fromSeek)); len(got) != 0 {
		t.Fatalf("150ms 瞬态不得发任何 status_update，got %v", got)
	}

	// 150ms 后恢复播放于 67s（AudioEngine 非 TB 2 拍确认跳转）
	snap.UIPosSec = 67
	h.src.setUI(snap)
	h.src.setClock(mem.AgentClockSample{
		Kind:         mem.AgentClockAudioEngine,
		AEAddr:       0xAA02,
		AESampleRate: 48000,
		AEFrames:     2400,
	})
	h.tickAt(t0.Add(200 * time.Millisecond))
	h.src.setClock(mem.AgentClockSample{
		Kind:         mem.AgentClockAudioEngine,
		AEAddr:       0xAA02,
		AESampleRate: 48000,
		AEFrames:     4800,
	})
	h.tickAt(t0.Add(250 * time.Millisecond))

	seekSeg := h.since(fromSeek)
	if n := count(seekSeg, player.EventPlaybackPause); n != 0 {
		t.Fatalf("本地跳转瞬态恢复后全程不得发 EventPlaybackPause，got %d", n)
	}
	for _, st := range statuses(seekSeg) {
		if st == "paused" {
			t.Fatalf("本地跳转瞬态恢复后全程不得报 paused，got %v", statuses(seekSeg))
		}
	}
	if res := resumes(seekSeg); len(res) != 1 || math.Abs(float64(res[0].Position)-67.0) > 0.2 {
		t.Fatalf("本地跳转确认后应发单条 EventPlaybackResume(≈67s)，got %+v", res)
	}
	if idxs := lineIdxs(seekSeg); !slices.Equal(idxs, []int{2}) {
		t.Fatalf("跳转至 67s 应推出目标第 2 行，got %v", idxs)
	}

	// 2) 真暂停：IsPlaying=false 无滑块位移持续满 350ms → 发单次 playback_pause + status_update paused
	fromPause := h.mark()
	tPause := t0.Add(1 * time.Second)
	pSnap.UIPosSec = 67
	h.src.setUI(pSnap)
	h.src.setClock(mem.AgentClockSample{Kind: mem.AgentClockNone})
	h.tickAt(tPause)
	h.tickAt(tPause.Add(300 * time.Millisecond))
	if n := count(h.since(fromPause), player.EventPlaybackPause); n != 0 {
		t.Fatalf("真暂停未满 350ms 不应提前发 EventPlaybackPause")
	}
	h.tickAt(tPause.Add(precisePauseDebounce))

	pauseSeg := h.since(fromPause)
	if n := count(pauseSeg, player.EventPlaybackPause); n != 1 {
		t.Fatalf("真暂停满 350ms 应发单次 EventPlaybackPause，got %d", n)
	}
	if got := statuses(pauseSeg); !slices.Equal(got, []string{"paused"}) {
		t.Fatalf("真暂停满 350ms 应报 paused，got %v", got)
	}
	if lus := lyricUpdates(pauseSeg); len(lus) != 0 {
		t.Fatalf("无拖动正常暂停不得额外发 lyric_update，got %+v", lus)
	}
	if h.s.playing {
		t.Fatalf("真暂停确认后 s.playing 应为 false")
	}

	// 暂停态推进 10s 不得再发 position_sample
	fromPausedIdle := h.mark()
	h.tickAt(tPause.Add(10 * time.Second))
	if n := count(h.since(fromPausedIdle), player.EventPositionSample); n != 0 {
		t.Fatalf("真暂停期间不得发 position_sample，got %d", n)
	}
}

// TestPreciseSessionOutroSongAndLongPlaybackPrefetch 验证 Review Focus #1（尾奏歌曲 + 停扫预取 + docKept 重播隔离）：
//  1. 带器乐尾奏歌曲 DurSec=202s、当前曲目新副本 <body dur>=192s（短于音频 10s）当拍采用歌词不卡无词；
//  2. 曲目 A 配词后立即停扫 ScanTTML（A 稳态播放 180s 期间 ScanTTML 零额外调用），A 起播 7s 后台预取的
//     曲目 B 副本在 180s 后切到 B 时首扫即命中并配出歌词（无 15s 预取过期死限）；
//  3. 重播此前已播曲目（PlayQueueItemID 改变、内存中无新副本）直接从 docKept 配出歌词，
//     而同名同歌手的 300s 现场版不会被 docDur=202s 的短版 docKept 误配。
func TestPreciseSessionOutroSongAndLongPlaybackPrefetch(t *testing.T) {
	h := newPreciseHarness(t)
	t0 := h.now

	// 前置曲目 0：完成会话首扫基线，确保曲目 A 的 192s 尾奏副本作为当前曲目新副本（mine）处理
	snap0 := playingSnap(800, "基线曲0", "歌手0", 0, 150)
	snap0.HasLyricsInfo = true
	h.src.setDocs(docAt(ttmlAt(150.4, 2, 8), 0x7000))
	h.src.setUI(snap0)
	h.tickAt(t0)

	// 1) 尾奏歌曲 A：DurSec=202s，当前曲目新副本 <body dur>=192.0s（比音频短 10s）
	fromA := h.mark()
	docA := docAt(ttmlAt(192.0, 5, 60, 188), 0x7100)
	h.src.setDocs(docA)
	snapA := playingSnap(801, "Ex's & Oh's", "Elle King", 6, 202)
	snapA.HasLyricsInfo = true
	h.src.setUI(snapA)
	tA := t0.Add(2 * time.Second)
	h.tickAt(tA)

	segA := h.since(fromA)
	if al := allLyrics(segA); len(al) != 1 || al[0].Count != 3 || al[0].Duration != 202 {
		t.Fatalf("尾奏歌曲（bodyDur=192 < DurSec=202）应当拍采用 3 行歌词，got %+v", al)
	}
	if idxs := lineIdxs(segA); !slices.Equal(idxs, []int{0}) {
		t.Fatalf("尾奏歌曲宣告拍（pos=6s）应立即推出第 0 行，got %v", idxs)
	}
	if vs := verdicts(segA); len(vs) != 0 {
		t.Fatalf("尾奏歌曲已配词不得发 index:-1，got %+v", vs)
	}

	// 2) 曲目 A 配词后必须停扫 ScanTTML；第 7s 后台预取曲目 B 副本，稳态播放 180s 期间 ScanTTML 零额外调用
	scansAfterA := h.src.getScanTTMLCalls()
	docB := docAt(ttmlAt(184.0, 3, 20, 180), 0x7200)
	for sec := 1; sec <= 180; sec++ {
		if sec == 7 {
			h.src.setDocs(docA, docB)
		}
		snapA.UIPosSec = float64(6 + sec)
		h.src.setUI(snapA)
		h.tickAt(tA.Add(time.Duration(sec) * time.Second))
	}
	if got := h.src.getScanTTMLCalls(); got != scansAfterA {
		t.Fatalf("曲目 A 配妥歌词后 180s 内必须停扫 ScanTTML（期望 %d 次），got %d 次", scansAfterA, got)
	}

	// 180s 后切到曲目 B（DurSec=195s，docB 仍在 0x7200 且 <body dur>=184s 带尾奏）→ 首扫即作为 !seenLast 新副本命中
	fromB := h.mark()
	snapB := playingSnap(802, "下一首B", "歌手B", 4, 195)
	snapB.HasLyricsInfo = true
	h.src.setUI(snapB)
	tB := tA.Add(181 * time.Second)
	h.tickAt(tB)

	segB := h.since(fromB)
	if al := allLyrics(segB); len(al) != 1 || al[0].Count != 3 || al[0].Duration != 195 {
		t.Fatalf("播放 180s 后切到 B，第 7s 预取的 B 副本应首扫即命中 3 行歌词，got %+v", al)
	}
	if idxs := lineIdxs(segB); !slices.Equal(idxs, []int{0}) {
		t.Fatalf("切到 B 当拍（pos=4s）应立即推出第 0 行，got %v", idxs)
	}

	// 3) 内存中所有 TTML 已回收清空：重播曲目 A（新 PlayQueueItemID=803）直接从 docKept 配词
	h.src.setDocs()
	fromReplayA := h.mark()
	snapReplayA := playingSnap(803, "Ex's & Oh's", "Elle King", 6, 202)
	snapReplayA.HasLyricsInfo = true
	h.src.setUI(snapReplayA)
	tReplay := tB.Add(5 * time.Second)
	h.tickAt(tReplay)

	segReplay := h.since(fromReplayA)
	if al := allLyrics(segReplay); len(al) != 1 || al[0].Count != 3 || al[0].Duration != 202 {
		t.Fatalf("内存无新副本重播曲目 A 时应直接从 docKept 配出 3 行歌词，got %+v", al)
	}

	// 4) 同名同歌手的 300s 现场版（新 PlayQueueItemID=804，内存仍空）：不得误配 docDur=202s 的短版 docKept
	fromLive := h.mark()
	snapLive := playingSnap(804, "Ex's & Oh's", "Elle King", 6, 300)
	snapLive.HasLyricsInfo = true
	h.src.setUI(snapLive)
	tLive := tReplay.Add(5 * time.Second)
	h.tickAt(tLive)
	h.tickAt(tLive.Add(15 * time.Second))

	segLive := h.since(fromLive)
	for _, al := range allLyrics(segLive) {
		if al.Count != 0 {
			t.Fatalf("同名同歌手 300s 现场版不得误配 docDur=202s 的短版 docKept，got count=%d", al.Count)
		}
	}
	if vs := verdicts(segLive); len(vs) != 1 || vs[0].Index != -1 {
		t.Fatalf("300s 现场版无自身文档时满 15s 应报 index:-1，got %+v", vs)
	}
}

// TestPreciseSessionSlowAudioBufferUpgradesInPlaceWithKeptLyrics 验证 Review Focus #2（慢音频缓冲原地升级 + 重开面板快扫）：
//  1. 初始 DurSec=0, CanBePositioned=false, CanPause=1, HasLyricsInfo=true（awaitingDur）：第 0s 不发 index:-1；
//     第 1s 内存出现 TTML 入 docKept 后第 2s 回收消失；第 8s CanBePositioned=true, DurSec=215 到达时，
//     原地升级不二次宣告（EventSongInfoUpdate 仅 1 次、tracksBegun 不递增），当拍从 docKept 配出 215s 歌词并推当前行；
//  2. 关面板（!HasLyricsInfo）零调用 ScanTTML 且保留 docAddrs/docKept，重开面板（false->true）立即重置 400ms 快扫恢复出词；
//  3. awaitingDur 满 15s 保底发 index:-1 后仍可原地升级恢复出词；
//  4. awaitingDur 期间晚到空 lyric-id，升级正时长时仅发带真实 Duration 的空 all_lyrics + index:-1 且零扫描；
//  5. 启发式广播电台随后变为 CanBePositioned && DurSec > 0 同样原地升级不二次宣告；
//  6. 同曲异步补全 Subtitle / 晚到 AdamID 触发 migrateOwner 与 docKept 复查当拍出词且不二次宣告。
func TestPreciseSessionSlowAudioBufferUpgradesInPlaceWithKeptLyrics(t *testing.T) {
	t.Run("慢缓冲原地升级不二次宣告且当拍用docKept出词", func(t *testing.T) {
		h := newPreciseHarness(t)
		t0 := h.now

		// 先播一首完成首扫基线
		snapPrev := playingSnap(900, "上一首", "歌手0", 0, 180)
		snapPrev.HasLyricsInfo = true
		h.src.setDocs(docAt(ttmlAt(180.5, 2, 8), 0x8000))
		h.src.setUI(snapPrev)
		h.tickAt(t0)

		// 切入慢音频缓冲曲目：DurSec=0, CanBePositioned=false, CanPause=1, HasLyricsInfo=true
		fromTrack := h.mark()
		tracksBefore := h.s.tracksBegun
		h.src.setDocs()
		bufSnap := mem.UISnapshot{
			Kind:            mem.UIStateHasItem,
			IsPlaying:       true,
			CanPause:        true,
			CanStop:         true,
			PlayQueueItemID: 901,
			Name:            "Close To Me",
			Subtitle:        "Ellie Goulding, Diplo & Swae Lee \u2014 Single",
			CanBePositioned: false,
			UIPosSec:        0,
			DurSec:          0,
			HasLyricsInfo:   true,
		}
		h.src.setUI(bufSnap)
		tBuf := t0.Add(2 * time.Second)
		h.tickAt(tBuf)

		if h.s.tracksBegun != tracksBefore+1 {
			t.Fatalf("切入缓冲曲目应递增 tracksBegun 至 %d，got %d", tracksBefore+1, h.s.tracksBegun)
		}
		if si := songInfos(h.since(fromTrack)); len(si) != 1 || si[0].Name != "Close To Me" {
			t.Fatalf("缓冲宣告拍应发单次 song_info_update，got %+v", si)
		}
		if vs := verdicts(h.since(fromTrack)); len(vs) != 0 {
			t.Fatalf("awaitingDur 第 0 秒绝不得发 index:-1，got %+v", vs)
		}
		if al := allLyrics(h.since(fromTrack)); len(al) != 1 || al[0].Duration != 0 || al[0].Count != 0 {
			t.Fatalf("缓冲宣告拍应先发单条 duration=0 的空 all_lyrics，got %+v", al)
		}

		// 第 1 秒内存一闪而过出现当前曲目 TTML（210s < 215s 尾奏），第 2 秒被回收消失
		docBuf := docAt(ttmlAt(210.0, 2, 10, 30), 0x8100)
		h.src.setDocs(docBuf)
		h.tickAt(tBuf.Add(1 * time.Second))
		h.src.setDocs()
		h.tickAt(tBuf.Add(2 * time.Second))

		// 第 8 秒音频头就绪：CanBePositioned=true, DurSec=215, UIPosSec=3
		fromUpgrade := h.mark()
		readySnap := bufSnap
		readySnap.CanBePositioned = true
		readySnap.DurSec = 215
		readySnap.UIPosSec = 3
		h.src.setUI(readySnap)
		h.src.setClock(mem.AgentClockSample{
			Kind:     mem.AgentClockCMTimebase,
			TBAddr:   0x9500,
			TBRate:   1.0,
			TBPosSec: 3.2,
			TBC0Sec:  3.2,
		})
		h.tickAt(tBuf.Add(8 * time.Second))

		if h.s.tracksBegun != tracksBefore+1 {
			t.Fatalf("慢缓冲原地升级不得递增 tracksBegun（期望 %d），got %d", tracksBefore+1, h.s.tracksBegun)
		}
		if si := songInfos(h.since(fromTrack)); len(si) != 1 {
			t.Fatalf("慢缓冲原地升级不得二次宣告（EventSongInfoUpdate 必须仍为 1 条），got %d 条", len(si))
		}
		upSeg := h.since(fromUpgrade)
		alUp := allLyrics(upSeg)
		if len(alUp) != 1 || alUp[0].Duration != 215 || alUp[0].Count != 3 {
			t.Fatalf("升级当拍应一次发出带 Duration=215 与 3 行歌词的 EventAllLyrics，got %+v", alUp)
		}
		if idxs := lineIdxs(upSeg); !slices.Equal(idxs, []int{0}) {
			t.Fatalf("升级当拍（pos=3.2s）应推出当前第 0 行 lyric_update，got %v", idxs)
		}
		if vs := verdicts(h.since(fromTrack)); len(vs) != 0 {
			t.Fatalf("慢缓冲 8s 内升级并出词全程不得发 index:-1，got %+v", vs)
		}
		if count(upSeg, player.EventPositionSample) != 1 {
			t.Fatalf("升级后 canPos && playing && allLyricsSent 应发出 position_sample")
		}
	})

	t.Run("关面板零扫描保留基线_重开面板立即重置400ms快扫出词", func(t *testing.T) {
		h := newPreciseHarness(t)
		t0 := h.now

		// 首曲配词建立基线
		docA := docAt(ttmlAt(180.5, 2, 6), 0x8200)
		h.src.setDocs(docA)
		snapA := playingSnap(910, "基线曲", "歌手A", 1, 180)
		snapA.HasLyricsInfo = true
		h.src.setUI(snapA)
		h.tickAt(t0)

		// 切到曲目 B（初始开面板但尚无歌词），推进到 16s 进入长退避档（已发 index:-1）
		snapB := playingSnap(911, "重开面板曲", "歌手B", 1, 200)
		snapB.HasLyricsInfo = true
		h.src.setUI(snapB)
		tB := t0.Add(1 * time.Second)
		h.tickAt(tB)
		h.tickAt(tB.Add(16 * time.Second))
		if len(verdicts(h.evs)) != 1 {
			t.Fatalf("前置：曲目 B 满 15s 应已发保底 index:-1")
		}

		// 关闭歌词面板（true -> false）：10s 内零调用 ScanTTML，且 docAddrs 不被清空（docA 仍在）
		snapB.HasLyricsInfo = false
		h.src.setUI(snapB)
		scansClosed := h.src.getScanTTMLCalls()
		h.tickAt(tB.Add(17 * time.Second))
		h.tickAt(tB.Add(22 * time.Second))
		h.tickAt(tB.Add(27 * time.Second))
		if got := h.src.getScanTTMLCalls(); got != scansClosed {
			t.Fatalf("关面板期间严禁调用 ScanTTML，got +%d 次", got-scansClosed)
		}
		if _, ok := h.s.ttml.docAddrs[hashDoc(docA.Text)]; !ok {
			t.Fatalf("关面板不得清空既有 docAddrs")
		}

		// tB+28s 重开歌词面板（false -> true）：当拍立即扫一次（歌词尚未到，仅 docA 残留不得误认），
		// 并在 400ms 后（而非 5s 长退避）二次快扫拿到新到歌词
		fromReopen := h.mark()
		snapB.HasLyricsInfo = true
		snapB.UIPosSec = 28
		h.src.setUI(snapB)
		tReopen := tB.Add(28 * time.Second)
		h.tickAt(tReopen)
		if h.src.getScanTTMLCalls() != scansClosed+1 {
			t.Fatalf("重开面板当拍应立即执行一次 ScanTTML，got +%d 次", h.src.getScanTTMLCalls()-scansClosed)
		}
		if al := allLyrics(h.since(fromReopen)); len(al) != 0 {
			t.Fatalf("残留旧曲 docA 不得因关开面板被误认，got %+v", al)
		}

		// 300ms 后曲目 B 的 TTML 到达，400ms 处快扫必须立刻命中（不能退避到 5s）
		h.src.setDocs(docA, docAt(ttmlAt(195.0, 5, 20, 40), 0x8300))
		h.tickAt(tReopen.Add(lyricGapRush))
		alReopen := allLyrics(h.since(fromReopen))
		if len(alReopen) != 1 || alReopen[0].Count != 3 {
			t.Fatalf("重开面板应重置为 400ms 快扫并在 400ms 处命中 3 行歌词，got %+v", alReopen)
		}
		if idxs := lineIdxs(h.since(fromReopen)); !slices.Equal(idxs, []int{1}) {
			t.Fatalf("重开面板配词后（pos=28s）应立即推出第 1 行，got %v", idxs)
		}
	})

	t.Run("awaitingDur满15s保底发index负1后升级仍恢复出词", func(t *testing.T) {
		h := newPreciseHarness(t)
		t0 := h.now

		// 建立首扫基线
		snap0 := playingSnap(920, "基线", "歌手0", 0, 180)
		snap0.HasLyricsInfo = true
		h.src.setUI(snap0)
		h.tickAt(t0)

		from := h.mark()
		bufSnap := mem.UISnapshot{
			Kind:            mem.UIStateHasItem,
			IsPlaying:       true,
			CanPause:        true,
			CanStop:         true,
			PlayQueueItemID: 921,
			Name:            "超慢缓冲曲",
			Artist:          "歌手S",
			CanBePositioned: false,
			DurSec:          0,
			HasLyricsInfo:   true,
		}
		h.src.setUI(bufSnap)
		tBuf := t0.Add(time.Second)
		h.tickAt(tBuf)
		h.tickAt(tBuf.Add(15 * time.Second))
		if vs := verdicts(h.since(from)); len(vs) != 1 || vs[0].Index != -1 {
			t.Fatalf("awaitingDur 满 15s 应发 1 次保底 index:-1，got %+v", vs)
		}

		// 第 18s 拿到正时长与歌词：原地升级恢复出词
		fromUp := h.mark()
		h.src.setDocs(docAt(ttmlAt(210.0, 2, 10, 30), 0x8400))
		bufSnap.CanBePositioned = true
		bufSnap.DurSec = 220
		bufSnap.UIPosSec = 12
		h.src.setUI(bufSnap)
		h.tickAt(tBuf.Add(18 * time.Second))

		if len(songInfos(h.since(from))) != 1 {
			t.Fatalf("超慢缓冲升级不得二次宣告 song_info_update")
		}
		al := allLyrics(h.since(fromUp))
		if len(al) != 1 || al[0].Duration != 220 || al[0].Count != 3 {
			t.Fatalf("保底 index:-1 后原地升级拿到歌词应发出带 Duration=220 的 3 行 all_lyrics，got %+v", al)
		}
		if idxs := lineIdxs(h.since(fromUp)); !slices.Equal(idxs, []int{1}) {
			t.Fatalf("恢复出词（pos=12s）应推出第 1 行，got %v", idxs)
		}
	})

	t.Run("awaitingDur期间晚到空lyric_id_升级仅发带真实Duration空all_lyrics和index负1", func(t *testing.T) {
		h := newPreciseHarness(t)
		t0 := h.now

		bufSnap := mem.UISnapshot{
			Kind:            mem.UIStateHasItem,
			IsPlaying:       true,
			CanPause:        true,
			CanStop:         true,
			PlayQueueItemID: 930,
			Name:            "慢缓冲纯音乐",
			Artist:          "钢琴家",
			CanBePositioned: false,
			DurSec:          0,
			HasLyricsInfo:   true,
		}
		h.src.setUI(bufSnap)
		h.tickAt(t0)

		// 第 2 秒晚到 MetricsJSON 揭示空 lyric-id，同时内存有同长文档也不得扫和采纳
		h.src.setDocs(docAt(ttmlAt(215.5, 2, 8), 0x8500))
		bufSnap.HasMetricsIDs = true
		bufSnap.AdamID = "55555"
		bufSnap.LyricID = ""
		h.src.setUI(bufSnap)
		h.tickAt(t0.Add(2 * time.Second))
		scansAtRevoke := h.src.getScanTTMLCalls()

		// 第 6 秒正时长 215s 到达：原地升级，零额外 ScanTTML，发带 Duration=215 的空 all_lyrics + index:-1
		fromUp := h.mark()
		bufSnap.CanBePositioned = true
		bufSnap.DurSec = 215
		bufSnap.UIPosSec = 5
		h.src.setUI(bufSnap)
		h.tickAt(t0.Add(6 * time.Second))

		if h.src.getScanTTMLCalls() != scansAtRevoke {
			t.Fatalf("已确认空 lyric-id 升级时严禁调 ScanTTML，got +%d", h.src.getScanTTMLCalls()-scansAtRevoke)
		}
		if len(songInfos(h.evs)) != 1 {
			t.Fatalf("升级不得二次宣告 song_info_update")
		}
		upSeg := h.since(fromUp)
		al := allLyrics(upSeg)
		if len(al) != 1 || al[0].Duration != 215 || al[0].Count != 0 {
			t.Fatalf("空 lyric-id 升级应发单条 Duration=215 的空 all_lyrics，got %+v", al)
		}
		vs := verdicts(upSeg)
		if len(vs) != 1 || vs[0].Index != -1 || math.Abs(float64(vs[0].Position)-5.0) > 0.1 {
			t.Fatalf("空 lyric-id 升级应发带真实位置(5s)的 index:-1，got %+v", vs)
		}
	})

	t.Run("启发式广播电台随后出现正时长原地升级不二次宣告", func(t *testing.T) {
		h := newPreciseHarness(t)
		t0 := h.now

		// 先播一首建基线
		snap0 := playingSnap(940, "基线", "歌手0", 0, 180)
		snap0.HasLyricsInfo = true
		h.src.setUI(snap0)
		h.tickAt(t0)

		from := h.mark()
		tracksBefore := h.s.tracksBegun
		// 启发式广播电台形态：!CanPlay && !CanPause && CanStop && !CanBePositioned && DurSec<=0
		radioSnap := mem.UISnapshot{
			Kind:            mem.UIStateHasItem,
			IsPlaying:       true,
			CanPlay:         false,
			CanPause:        false,
			CanStop:         true,
			PlayQueueItemID: 941,
			Name:            "疑似电台缓冲曲",
			Artist:          "歌手R",
			IsRadio:         false,
			CanBePositioned: false,
			DurSec:          0,
			HasLyricsInfo:   true,
		}
		h.src.setUI(radioSnap)
		tR := t0.Add(time.Second)
		h.tickAt(tR)
		if vs := verdicts(h.since(from)); len(vs) != 1 {
			t.Fatalf("启发式电台宣告拍应发 index:-1，got %+v", vs)
		}

		// 3s 后突然获得 CanBePositioned=true, DurSec=205 和歌词：原地升级不二次宣告
		fromUp := h.mark()
		h.src.setDocs(docAt(ttmlAt(200.0, 2, 10), 0x8600))
		radioSnap.CanPause = true
		radioSnap.CanBePositioned = true
		radioSnap.DurSec = 205
		radioSnap.UIPosSec = 4
		h.src.setUI(radioSnap)
		h.tickAt(tR.Add(3 * time.Second))

		if h.s.tracksBegun != tracksBefore+1 {
			t.Fatalf("启发式电台原地升级不得递增 tracksBegun")
		}
		if len(songInfos(h.since(from))) != 1 {
			t.Fatalf("启发式电台原地升级不得二次宣告 song_info_update")
		}
		al := allLyrics(h.since(fromUp))
		if len(al) != 1 || al[0].Duration != 205 || al[0].Count != 2 {
			t.Fatalf("启发式电台原地升级后应发出带 Duration=205 的 2 行 all_lyrics，got %+v", al)
		}
	})

	t.Run("同曲异步补全Subtitle与晚到AdamID迁移归属并复查docKept", func(t *testing.T) {
		h := newPreciseHarness(t)
		t0 := h.now

		// 1) 先以完整 AdamID 播过一首曲目，使歌词存入 "adam:777888" 名下的 docKept，再切走并清空内存
		docTarget := docAt(ttmlAt(196.0, 3, 12, 30), 0x8700)
		snapSeed := playingSnap(950, "基线", "歌手0", 0, 150)
		snapSeed.HasLyricsInfo = true
		h.src.setUI(snapSeed)
		h.tickAt(t0)

		h.src.setDocs(docTarget)
		snapX := playingSnap(951, "细化曲", "歌手X", 1, 200)
		snapX.HasLyricsInfo = true
		snapX.HasMetricsIDs = true
		snapX.AdamID = "777888"
		snapX.LyricID = "L777"
		h.src.setUI(snapX)
		h.tickAt(t0.Add(1 * time.Second))

		// 切走并清空内存 TTML
		h.src.setDocs()
		snapMid := playingSnap(952, "过场曲", "歌手M", 0, 160)
		snapMid.HasLyricsInfo = false
		h.src.setUI(snapMid)
		h.tickAt(t0.Add(2 * time.Second))

		// 2) 重播"细化曲"：首拍 Subtitle="" 且 AdamID=""，暂未命中 "adam:777888" 的 docKept
		fromReplay := h.mark()
		tracksBefore := h.s.tracksBegun
		snapEarly := playingSnap(953, "细化曲", "", 5, 200)
		snapEarly.Subtitle = ""
		snapEarly.HasLyricsInfo = true
		h.src.setUI(snapEarly)
		h.tickAt(t0.Add(3 * time.Second))
		if al := allLyrics(h.since(fromReplay)); len(al) != 1 || al[0].Count != 0 {
			t.Fatalf("前置：首拍缺少 AdamID 时尚未命中 adam:777888 留存，got %+v", al)
		}

		// 第 2 拍异步补全 Subtitle（不二次宣告，按 R3-19 补发 Singer 但锁定 Title）
		snapSub := snapEarly
		snapSub.Subtitle = "歌手X \u2014 专辑X"
		h.src.setUI(snapSub)
		h.tickAt(t0.Add(3*time.Second + 50*time.Millisecond))
		if h.s.tracksBegun != tracksBefore+1 {
			t.Fatalf("异步补全 Subtitle 不得触发换歌递增 tracksBegun")
		}
		sis := songInfos(h.since(fromReplay))
		if len(sis) != 2 || sis[1].Singer != "歌手X" || sis[1].Title != sis[0].Title {
			t.Fatalf("异步补全 Subtitle 应补发 Singer 且 Title 维持宣告锁定值（R3-19），got %+v", sis)
		}

		// 第 3 拍晚到 AdamID="777888"：归属迁移并当拍复查 docKept 零额外 ScanTTML 配出 3 行歌词
		scansBeforeAdam := h.src.getScanTTMLCalls()
		fromAdam := h.mark()
		snapAdam := snapSub
		snapAdam.HasMetricsIDs = true
		snapAdam.AdamID = "777888"
		snapAdam.LyricID = "L777"
		h.src.setUI(snapAdam)
		h.tickAt(t0.Add(3*time.Second + 100*time.Millisecond))

		if h.src.getScanTTMLCalls() != scansBeforeAdam {
			t.Fatalf("晚到 AdamID 复查 docKept 命中时不应触发额外 ScanTTML，got +%d", h.src.getScanTTMLCalls()-scansBeforeAdam)
		}
		alAdam := allLyrics(h.since(fromAdam))
		if len(alAdam) != 1 || alAdam[0].Count != 3 {
			t.Fatalf("晚到 AdamID 后应复查 docKept 当拍补发 3 行歌词，got %+v", alAdam)
		}
		if idxs := lineIdxs(h.since(fromAdam)); !slices.Equal(idxs, []int{0}) {
			t.Fatalf("复查 docKept 配词后（pos=5s）应推出第 0 行，got %v", idxs)
		}
	})

	t.Run("首扫落于慢缓冲期_回收清空后原地升级仍命中且重播可复用docKept", func(t *testing.T) {
		// 不预播基线曲：会话首次实际 ScanTTML 直接落在 awaitingDur 慢缓冲曲目上
		h := newPreciseHarness(t)
		t0 := h.now

		docMatch := docAt(ttmlAt(215.5, 2, 10, 30), 0x8800)
		docStale := docAt(ttmlAt(180.0, 1, 5, 20), 0x8810)
		h.src.setDocs(docMatch, docStale)

		bufSnap := mem.UISnapshot{
			Kind:            mem.UIStateHasItem,
			IsPlaying:       true,
			CanPause:        true,
			CanStop:         true,
			PlayQueueItemID: 960,
			Name:            "冷启动慢缓冲曲",
			Artist:          "歌手F",
			CanBePositioned: false,
			UIPosSec:        0,
			DurSec:          0,
			HasLyricsInfo:   true,
		}
		h.src.setUI(bufSnap)
		h.tickAt(t0) // 首扫发生在此：firstScanSeq=1，docMatch/docStale 均标 preAttachOwner，不入 docKept

		if len(songInfos(h.evs)) != 1 {
			t.Fatalf("前置：缓冲宣告拍应发 1 条 song_info_update，got %d", len(songInfos(h.evs)))
		}
		if vs := verdicts(h.evs); len(vs) != 0 {
			t.Fatalf("前置：awaitingDur 第 0 秒不得发 index:-1，got %+v", vs)
		}

		// t=1s 与 t=2s 清空活文档并多拍推进，覆写 lastDocs 且触发 docMissed >= 2 清理 docOwner
		h.src.setDocs()
		h.tickAt(t0.Add(1 * time.Second))
		h.tickAt(t0.Add(2 * time.Second))
		h.tickAt(t0.Add(4 * time.Second))

		// t=8s 同曲原地升级为 CanBePositioned=true, DurSec=215, UIPosSec=3
		fromUp := h.mark()
		readySnap := bufSnap
		readySnap.CanBePositioned = true
		readySnap.DurSec = 215
		readySnap.UIPosSec = 3
		h.src.setUI(readySnap)
		h.src.setClock(mem.AgentClockSample{
			Kind:     mem.AgentClockCMTimebase,
			TBAddr:   0x9600,
			TBRate:   1.0,
			TBPosSec: 3.1,
			TBC0Sec:  3.1,
		})
		h.tickAt(t0.Add(8 * time.Second))

		if len(songInfos(h.evs)) != 1 {
			t.Fatalf("冷启动慢缓冲原地升级不得二次宣告 song_info_update，got %d 条", len(songInfos(h.evs)))
		}
		upSeg := h.since(fromUp)
		alUp := allLyrics(upSeg)
		if len(alUp) != 1 || alUp[0].Duration != 215 || alUp[0].Count != 3 {
			t.Fatalf("首扫落在慢缓冲期且活文档已回收，升级当拍仍应发出 Duration=215 的 3 行 all_lyrics，got %+v", alUp)
		}
		if idxs := lineIdxs(upSeg); !slices.Equal(idxs, []int{0}) {
			t.Fatalf("升级当拍（pos=3.1s）应推出当前第 0 行，got %v", idxs)
		}

		// 切到曲目 B，再重播曲目 A（全程无活文档）：仍能从 docKept 命中歌词
		snapB := playingSnap(961, "过场曲B", "歌手B", 0, 160)
		snapB.HasLyricsInfo = false
		h.src.setUI(snapB)
		h.tickAt(t0.Add(10 * time.Second))

		fromReplay := h.mark()
		replayA := playingSnap(962, "冷启动慢缓冲曲", "歌手F", 11, 215)
		replayA.HasLyricsInfo = true
		h.src.setUI(replayA)
		h.src.setClock(mem.AgentClockSample{Kind: mem.AgentClockNone})
		h.tickAt(t0.Add(12 * time.Second))

		alReplay := allLyrics(h.since(fromReplay))
		if len(alReplay) != 1 || alReplay[0].Duration != 215 || alReplay[0].Count != 3 {
			t.Fatalf("首扫慢缓冲采纳的文档应补录进 docKept，切 B 后无活文档重播 A 仍应命中 3 行歌词，got %+v", alReplay)
		}
	})

	t.Run("首扫落于慢缓冲期_仅有异长旧残留升级纯音乐仍受严格窗口拦截", func(t *testing.T) {
		h := newPreciseHarness(t)
		t0 := h.now

		// 首扫仅有 180s 附加前残留
		h.src.setDocs(docAt(ttmlAt(180.0, 2, 8, 20), 0x8820))
		bufSnap := mem.UISnapshot{
			Kind:            mem.UIStateHasItem,
			IsPlaying:       true,
			CanPause:        true,
			CanStop:         true,
			PlayQueueItemID: 965,
			Name:            "冷启动240s纯音乐",
			Artist:          "乐队",
			CanBePositioned: false,
			DurSec:          0,
			HasLyricsInfo:   true,
		}
		h.src.setUI(bufSnap)
		h.tickAt(t0)

		// 活文档回收且多拍空扫触发 docMissed >= 2
		h.src.setDocs()
		h.tickAt(t0.Add(1 * time.Second))
		h.tickAt(t0.Add(2 * time.Second))
		h.tickAt(t0.Add(4 * time.Second))

		// t=8s 升级为 240s：180s 暂存基线不满足严格窗口 [240, 246]，必须拒收并在满 15s 后发 index:-1
		fromUp := h.mark()
		bufSnap.CanBePositioned = true
		bufSnap.DurSec = 240
		bufSnap.UIPosSec = 5
		h.src.setUI(bufSnap)
		h.tickAt(t0.Add(8 * time.Second))
		h.tickAt(t0.Add(23 * time.Second))

		upSeg := h.since(fromUp)
		for _, al := range allLyrics(upSeg) {
			if al.Count != 0 {
				t.Fatalf("240s 纯音乐升级时绝不得误配 180s 暂存首扫残留，got count=%d", al.Count)
			}
		}
		if vs := verdicts(upSeg); len(vs) != 1 || vs[0].Index != -1 {
			t.Fatalf("240s 纯音乐满 15s 应发单次 index:-1，got %+v", vs)
		}

		// 切到恰好 180s 的第 2 首曲目（无活文档）：首曲 bufferedBaseline 须已清空且 allowPreAttach(2)==false，绝不跨曲泄漏
		fromB := h.mark()
		snapB := playingSnap(966, "第二首180s无词", "歌手B", 1, 180)
		snapB.HasLyricsInfo = true
		h.src.setUI(snapB)
		tB := t0.Add(25 * time.Second)
		h.tickAt(tB)
		h.tickAt(tB.Add(15 * time.Second))
		for _, al := range allLyrics(h.since(fromB)) {
			if al.Count != 0 {
				t.Fatalf("换歌后首曲 bufferedBaseline 必须清空且绝不得跨曲泄漏给第 2 首 180s 曲目，got count=%d", al.Count)
			}
		}
	})

	t.Run("首扫落于慢缓冲期_升级时关面板保留暂存_同曲重开面板命中并入docKept", func(t *testing.T) {
		h := newPreciseHarness(t)
		t0 := h.now

		// 第 1 首关面板零扫，使首次实际 ScanTTML 推迟到第 2 首慢缓冲曲目（firstScanSeq=2）
		snap1 := playingSnap(967, "前置关面板曲1", "歌手1", 0, 150)
		snap1.HasLyricsInfo = false
		h.src.setUI(snap1)
		h.tickAt(t0)

		doc2 := docAt(ttmlAt(215.5, 2, 10, 30), 0x8830)
		h.src.setDocs(doc2)
		bufSnap := mem.UISnapshot{
			Kind:            mem.UIStateHasItem,
			IsPlaying:       true,
			CanPause:        true,
			CanStop:         true,
			PlayQueueItemID: 968,
			Name:            "延迟首扫慢缓冲曲2",
			Artist:          "歌手2",
			CanBePositioned: false,
			DurSec:          0,
			HasLyricsInfo:   true,
		}
		h.src.setUI(bufSnap)
		h.tickAt(t0.Add(1 * time.Second))

		// 活文档被回收且空扫 2 次，随后用户在升级前临时关闭面板
		h.src.setDocs()
		h.tickAt(t0.Add(2 * time.Second))
		h.tickAt(t0.Add(3 * time.Second))

		bufSnap.HasLyricsInfo = false
		bufSnap.CanBePositioned = true
		bufSnap.DurSec = 215
		bufSnap.UIPosSec = 4
		h.src.setUI(bufSnap)
		h.tickAt(t0.Add(6 * time.Second)) // 升级时面板关闭，暂不配词但保留 bufferedBaseline

		// 同曲重开面板（仍无活文档）：应命中 bufferedBaseline 并补录进 docKept
		fromReopen := h.mark()
		bufSnap.HasLyricsInfo = true
		bufSnap.UIPosSec = 11
		h.src.setUI(bufSnap)
		h.tickAt(t0.Add(8 * time.Second))

		al := allLyrics(h.since(fromReopen))
		if len(al) != 1 || al[0].Duration != 215 || al[0].Count != 3 {
			t.Fatalf("升级时关面板后同曲重开面板应从 bufferedBaseline 命中 3 行歌词，got %+v", al)
		}
		if _, ok := h.s.ttml.docKept[hashDoc(doc2.Text)]; !ok {
			t.Fatalf("从 bufferedBaseline 采纳后必须补录进 ttml.docKept")
		}
		if h.s.bufferedBaseline != nil {
			t.Fatalf("采纳成功后应立即清空 bufferedBaseline")
		}
	})
}

// TestPreciseSessionLateAdamIDMigratesAdoptedKeptDoc 回归 Codex P2（272:adopted_owner_migration）：
// 重播通过 metaKey 采纳早前留存的 docKept 后，同一曲目晚到 AdamID 时必须迁移该已采纳文档的归属
// 并更新 docOwnerKey，使后续携带 AdamID 且无活文档重播时仍可直接命中 docKept；
// 同时同 oldKey 下早于 songChangedAt 且未被本次采纳的其他历史文档绝不得被误迁。
func TestPreciseSessionLateAdamIDMigratesAdoptedKeptDoc(t *testing.T) {
	h := newPreciseHarness(t)
	t0 := h.now

	// 曲目 0 建立首扫基线
	snap0 := playingSnap(970, "基线曲0", "歌手0", 0, 150)
	snap0.HasLyricsInfo = true
	h.src.setDocs(docAt(ttmlAt(150.4, 2, 8), 0x8900))
	h.src.setUI(snap0)
	h.tickAt(t0)

	// 先以同一 metaKey("重播迁键曲", "歌手M") 播过 300s 现场版（AdamID=""），使其历史文档留在 oldKey 下
	docLong := docAt(ttmlAt(298.0, 5, 100, 290), 0x8910)
	hLong := hashDoc(docLong.Text)
	h.src.setDocs(docLong)
	snapLong := playingSnap(971, "重播迁键曲", "歌手M", 6, 300)
	snapLong.HasLyricsInfo = true
	h.src.setUI(snapLong)
	h.tickAt(t0.Add(1 * time.Second))

	// 再以同一 metaKey("重播迁键曲", "歌手M") 播 200s 录音室版 A（AdamID=""），采纳并留存 docShort
	docShort := docAt(ttmlAt(196.0, 2, 10, 30), 0x8920)
	hShort := hashDoc(docShort.Text)
	h.src.setDocs(docShort)
	snapA := playingSnap(972, "重播迁键曲", "歌手M", 3, 200)
	snapA.HasLyricsInfo = true
	h.src.setUI(snapA)
	h.tickAt(t0.Add(2 * time.Second))

	oldKey := metaKey("重播迁键曲", "歌手M")
	if h.s.ttml.docOwner[hShort] != oldKey || h.s.ttml.docOwner[hLong] != oldKey {
		t.Fatalf("前置：短版与长版历史文档均应先归属 %q，got short=%q long=%q",
			oldKey, h.s.ttml.docOwner[hShort], h.s.ttml.docOwner[hLong])
	}

	// 切到 B 并清空内存所有活文档
	h.src.setDocs()
	snapB := playingSnap(973, "过场曲B", "歌手B", 0, 180)
	snapB.HasLyricsInfo = false
	h.src.setUI(snapB)
	h.tickAt(t0.Add(5 * time.Second))

	// 再次重播 A（初始 AdamID=""，无活文档）：通过 metaKey 从 docKept 采纳 docShort
	fromReplay1 := h.mark()
	snapA2 := playingSnap(974, "重播迁键曲", "歌手M", 4, 200)
	snapA2.HasLyricsInfo = true
	h.src.setUI(snapA2)
	h.tickAt(t0.Add(10 * time.Second))

	if al := allLyrics(h.since(fromReplay1)); len(al) != 1 || al[0].Count != 3 || h.s.docHash != hShort {
		t.Fatalf("前置：首次无 AdamID 重播 A 应从 docKept 采纳 docShort(3行)，got al=%+v docHash=%x", al, h.s.docHash)
	}

	// 下一拍同曲晚到 AdamID="123" 与非空 LyricID="L123"：必须精准迁移已采纳的 hShort，且不误迁未采纳的 hLong
	snapA2Adam := snapA2
	snapA2Adam.HasMetricsIDs = true
	snapA2Adam.AdamID = "123"
	snapA2Adam.LyricID = "L123"
	h.src.setUI(snapA2Adam)
	h.tickAt(t0.Add(10*time.Second + 50*time.Millisecond))

	if got := h.s.ttml.docOwner[hShort]; got != "adam:123" {
		t.Fatalf("晚到 AdamID 后已采纳的 docShort 归属应迁至 \"adam:123\"，got %q", got)
	}
	if h.s.docOwnerKey != "adam:123" {
		t.Fatalf("晚到 AdamID 后 s.docOwnerKey 应同步更新为 \"adam:123\"，got %q", h.s.docOwnerKey)
	}
	if got := h.s.ttml.docOwner[hLong]; got != oldKey {
		t.Fatalf("同 oldKey 下早于 songChangedAt 且未被本次采纳的历史文档 hLong 不得被误迁，got %q want %q", got, oldKey)
	}

	// 再切 B，最后携 AdamID="123" 且全程无活文档重播 A：直接从 docKept 命中发出 3 行歌词
	snapB2 := playingSnap(975, "过场曲B2", "歌手B", 0, 180)
	snapB2.HasLyricsInfo = false
	h.src.setUI(snapB2)
	h.tickAt(t0.Add(12 * time.Second))

	fromReplay2 := h.mark()
	snapA3 := playingSnap(976, "重播迁键曲", "歌手M", 12, 200)
	snapA3.HasLyricsInfo = true
	snapA3.HasMetricsIDs = true
	snapA3.AdamID = "123"
	snapA3.LyricID = "L123"
	h.src.setUI(snapA3)
	h.tickAt(t0.Add(15 * time.Second))

	alFinal := allLyrics(h.since(fromReplay2))
	if len(alFinal) != 1 || alFinal[0].Count != 3 || alFinal[0].Duration != 200 {
		t.Fatalf("携带 AdamID=\"123\" 无活文档重播 A 应直接从 docKept 命中 3 行歌词，got %+v", alFinal)
	}
	if idxs := lineIdxs(h.since(fromReplay2)); !slices.Equal(idxs, []int{1}) {
		t.Fatalf("重播 A 命中后（pos=12s）应推出第 1 行，got %v", idxs)
	}
}

// TestPreciseSessionPauseDebounceDragRefreshesLyric 回归高风险终审发现 1（#272/#235）：
// pausePending 去抖期间拖动进度条并静止满 900ms（跳转档）确认真暂停时，确认暂停拍必须在发出
// EventPlaybackPause 与 status_update paused 后刷新目标位置歌词行（或拖至首句前清屏），
// 且全程零 EventPlaybackResume。
func TestPreciseSessionPauseDebounceDragRefreshesLyric(t *testing.T) {
	t.Run("去抖期间拖至后行静止满900ms确认暂停刷新目标行且零playback_resume", func(t *testing.T) {
		h := newPreciseHarness(t)
		// 歌词时间点：行0=10s, 行1=45s, 行2=65s
		h.src.setDocs(docAt(ttmlAt(200.5, 10, 45, 65), 0x6500))

		t0 := h.now
		snap := playingSnap(981, "去抖拖动暂停刷词", "歌手D", 46, 200)
		snap.HasLyricsInfo = true
		h.src.setUI(snap)
		h.src.setClock(mem.AgentClockSample{Kind: mem.AgentClockNone})
		h.tickAt(t0)
		if idxs := lineIdxs(h.evs); !slices.Equal(idxs, []int{1}) {
			t.Fatalf("前置：46s 应已显示第 1 行，got %v", idxs)
		}

		from := h.mark()
		pSnap := pausedSnap(981, "去抖拖动暂停刷词", "歌手D", 46, 200)
		pSnap.HasLyricsInfo = true
		h.src.setUI(pSnap)
		h.tickAt(t0.Add(50 * time.Millisecond))

		// t=150ms 保持暂停拖至 67s（升档跳转 900ms 计时，需满 1050ms 才确认）
		pSnap.UIPosSec = 67
		h.src.setUI(pSnap)
		h.tickAt(t0.Add(150 * time.Millisecond))
		h.tickAt(t0.Add(1049 * time.Millisecond))
		if n := count(h.since(from), player.EventPlaybackPause); n != 0 || !h.s.playing {
			t.Fatalf("位移后未满 900ms 不应提前确认暂停，got pause=%d playing=%v", n, h.s.playing)
		}

		// t=1050ms 满 900ms 确认暂停
		fromConfirm := h.mark()
		h.tickAt(t0.Add(1050 * time.Millisecond))

		confirmSeg := h.since(fromConfirm)
		ps := pauses(confirmSeg)
		if len(ps) != 1 || math.Abs(float64(ps[0].Position)-67.0) > 0.01 {
			t.Fatalf("确认暂停拍应发出 1 次 EventPlaybackPause(@67)，got %+v", ps)
		}
		if got := statuses(confirmSeg); !slices.Equal(got, []string{"paused"}) {
			t.Fatalf("确认暂停拍应报 paused，got %v", got)
		}
		lus := lyricUpdates(confirmSeg)
		if len(lus) != 1 || lus[0].Index != 2 || math.Abs(float64(lus[0].Position)-67.0) > 0.01 {
			t.Fatalf("确认暂停拍应刷新至第 2 行 lyric_update(@67)，got %+v", lus)
		}
		if count(confirmSeg, player.EventPlaybackResume) != 0 {
			t.Fatalf("确认暂停拍严禁发出 EventPlaybackResume")
		}
		if h.s.playing {
			t.Fatalf("确认暂停后 s.playing 应为 false")
		}

		// 随后持续暂停在 67s：不重复暂停、不重复刷词、零 playback_resume
		h.tickAt(t0.Add(1100 * time.Millisecond))
		h.tickAt(t0.Add(1500 * time.Millisecond))
		fullSeg := h.since(from)
		if len(pauses(fullSeg)) != 1 {
			t.Fatalf("全程应仅发 1 次 EventPlaybackPause，got %d", len(pauses(fullSeg)))
		}
		if len(lyricUpdates(fullSeg)) != 1 {
			t.Fatalf("全程应仅刷 1 次 lyric_update，got %+v", lyricUpdates(fullSeg))
		}
		if count(fullSeg, player.EventPlaybackResume) != 0 {
			t.Fatalf("全程严禁发出 EventPlaybackResume")
		}
	})

	t.Run("去抖期间拖至首句前静止满900ms确认暂停清屏且零playback_resume", func(t *testing.T) {
		h := newPreciseHarness(t)
		h.src.setDocs(docAt(ttmlAt(200.5, 10, 45, 65), 0x6510))

		t0 := h.now
		snap := playingSnap(982, "去抖拖首句前暂停", "歌手D", 46, 200)
		snap.HasLyricsInfo = true
		h.src.setUI(snap)
		h.src.setClock(mem.AgentClockSample{Kind: mem.AgentClockNone})
		h.tickAt(t0)
		if idxs := lineIdxs(h.evs); !slices.Equal(idxs, []int{1}) {
			t.Fatalf("前置：46s 应已显示第 1 行，got %v", idxs)
		}

		from := h.mark()
		pSnap := pausedSnap(982, "去抖拖首句前暂停", "歌手D", 46, 200)
		pSnap.HasLyricsInfo = true
		h.src.setUI(pSnap)
		h.tickAt(t0.Add(50 * time.Millisecond))

		// t=150ms 保持暂停拖至首句前 3s
		pSnap.UIPosSec = 3
		h.src.setUI(pSnap)
		h.tickAt(t0.Add(150 * time.Millisecond))

		// t=1050ms 满 900ms 确认暂停
		fromConfirm := h.mark()
		h.tickAt(t0.Add(1050 * time.Millisecond))

		confirmSeg := h.since(fromConfirm)
		ps := pauses(confirmSeg)
		if len(ps) != 1 || math.Abs(float64(ps[0].Position)-3.0) > 0.01 {
			t.Fatalf("确认暂停拍应发出 1 次 EventPlaybackPause(@3)，got %+v", ps)
		}
		if got := statuses(confirmSeg); !slices.Equal(got, []string{"paused"}) {
			t.Fatalf("确认暂停拍应报 paused，got %v", got)
		}
		lus := lyricUpdates(confirmSeg)
		wantProg := player.ClampProgress(3.0, 200)
		if len(lus) != 1 || lus[0].Index != -1 || lus[0].Text != "" ||
			math.Abs(float64(lus[0].Position)-3.0) > 0.01 || math.Abs(float64(lus[0].Progress-wantProg)) > 0.001 {
			t.Fatalf("确认暂停拍应发 index:-1/text:\"\"/pos=3 清屏，got %+v", lus)
		}
		if h.s.verdictSent || len(h.s.lyrics) != 3 {
			t.Fatalf("首句前清屏不得置 verdictSent 且须保留歌词：verdict=%v len=%d", h.s.verdictSent, len(h.s.lyrics))
		}

		// 随后持续暂停在 3s：只发一次暂停且零 EventPlaybackResume
		h.tickAt(t0.Add(1100 * time.Millisecond))
		h.tickAt(t0.Add(1500 * time.Millisecond))
		fullSeg := h.since(from)
		if len(pauses(fullSeg)) != 1 {
			t.Fatalf("全程应仅发 1 次 EventPlaybackPause，got %d", len(pauses(fullSeg)))
		}
		if len(lyricUpdates(fullSeg)) != 1 {
			t.Fatalf("全程应仅发 1 次清屏 lyric_update，got %+v", lyricUpdates(fullSeg))
		}
		if count(fullSeg, player.EventPlaybackResume) != 0 {
			t.Fatalf("全程严禁发出 EventPlaybackResume")
		}
	})
}

// TestPreciseSessionUpgradeDurationRespectsPauseDebounce 回归高风险终审发现 2（#272）：
// 已对外处于播放态（wasPlaying==true）的 awaitingDur 缓冲曲原地升级至 CanBePositioned && DurSec > 0 时，
// 若升级拍恰巧闪落 IsPlaying=false，必须沿同曲 350ms pausePending 去抖而不是 0ms 立即假暂停。
func TestPreciseSessionUpgradeDurationRespectsPauseDebounce(t *testing.T) {
	t.Run("播放中缓冲升级拍闪落IsPlaying=false后50ms恢复零假暂停与零多余恢复", func(t *testing.T) {
		h := newPreciseHarness(t)
		t0 := h.now

		bufSnap := mem.UISnapshot{
			Kind:            mem.UIStateHasItem,
			IsPlaying:       true,
			CanPause:        true,
			CanStop:         true,
			PlayQueueItemID: 990,
			Name:            "升级去抖闪落曲",
			Artist:          "歌手U",
			CanBePositioned: false,
			UIPosSec:        0,
			DurSec:          0,
			HasLyricsInfo:   true,
		}
		h.src.setUI(bufSnap)
		h.src.setClock(mem.AgentClockSample{Kind: mem.AgentClockNone})
		h.tickAt(t0)

		if len(songInfos(h.evs)) != 1 || !h.s.playing || !h.s.awaitingDur {
			t.Fatalf("前置：缓冲宣告应发 1 次 song_info 且 playing=true awaitingDur=true，got si=%d playing=%v awaiting=%v",
				len(songInfos(h.evs)), h.s.playing, h.s.awaitingDur)
		}

		// 升级拍：同曲变为 CanBePositioned=true, DurSec=215，但 IsPlaying 闪落为 false
		fromUpgrade := h.mark()
		tUp := t0.Add(1 * time.Second)
		upSnap := bufSnap
		upSnap.CanBePositioned = true
		upSnap.DurSec = 215
		upSnap.UIPosSec = 2
		upSnap.IsPlaying = false
		upSnap.CanPlay = true
		upSnap.CanPause = false
		h.src.setUI(upSnap)
		h.tickAt(tUp)

		// 50ms 后恢复 IsPlaying=true, DurSec=215
		recSnap := upSnap
		recSnap.IsPlaying = true
		recSnap.CanPause = true
		recSnap.CanPlay = false
		h.src.setUI(recSnap)
		h.tickAt(tUp.Add(50 * time.Millisecond))
		h.tickAt(tUp.Add(100 * time.Millisecond))

		seg := h.since(fromUpgrade)
		if count(seg, player.EventSongInfoUpdate) != 0 || len(songInfos(h.evs)) != 1 {
			t.Fatalf("原地升级不得二次宣告 EventSongInfoUpdate，got seg=%d total=%d",
				count(seg, player.EventSongInfoUpdate), len(songInfos(h.evs)))
		}
		al := allLyrics(seg)
		if len(al) != 1 || al[0].Duration != 215 {
			t.Fatalf("原地升级应正常发出带 Duration=215 的 EventAllLyrics，got %+v", al)
		}
		if n := count(seg, player.EventPlaybackPause); n != 0 {
			t.Fatalf("升级拍闪落 50ms 恢复全程不得发 EventPlaybackPause，got %d", n)
		}
		if n := count(seg, player.EventPlaybackResume); n != 0 {
			t.Fatalf("升级拍闪落 50ms 恢复全程不得发多余 EventPlaybackResume，got %d", n)
		}
		for _, st := range statuses(seg) {
			if st == "paused" {
				t.Fatalf("升级拍闪落 50ms 恢复全程不得报 paused 状态，got %v", statuses(seg))
			}
		}
		if !h.s.playing {
			t.Fatalf("恢复后 s.playing 应保持 true")
		}
	})

	t.Run("播放中缓冲升级拍IsPlaying=false持续静止满350ms发出单次暂停", func(t *testing.T) {
		h := newPreciseHarness(t)
		t0 := h.now

		bufSnap := mem.UISnapshot{
			Kind:            mem.UIStateHasItem,
			IsPlaying:       true,
			CanPause:        true,
			CanStop:         true,
			PlayQueueItemID: 991,
			Name:            "升级去抖真暂停曲",
			Artist:          "歌手U",
			CanBePositioned: false,
			UIPosSec:        0,
			DurSec:          0,
			HasLyricsInfo:   true,
		}
		h.src.setUI(bufSnap)
		h.src.setClock(mem.AgentClockSample{Kind: mem.AgentClockNone})
		h.tickAt(t0)

		fromUpgrade := h.mark()
		tUp := t0.Add(1 * time.Second)
		upSnap := bufSnap
		upSnap.CanBePositioned = true
		upSnap.DurSec = 215
		upSnap.UIPosSec = 2
		upSnap.IsPlaying = false
		upSnap.CanPlay = true
		upSnap.CanPause = false
		h.src.setUI(upSnap)
		h.tickAt(tUp)
		h.tickAt(tUp.Add(300 * time.Millisecond))

		if n := count(h.since(fromUpgrade), player.EventPlaybackPause); n != 0 || !h.s.playing {
			t.Fatalf("升级拍后静止未满 350ms 不应提前发暂停，got pause=%d playing=%v", n, h.s.playing)
		}

		// 满 350ms 确认真暂停，随后继续暂停不重复发
		h.tickAt(tUp.Add(precisePauseDebounce))
		h.tickAt(tUp.Add(400 * time.Millisecond))

		seg := h.since(fromUpgrade)
		if count(seg, player.EventSongInfoUpdate) != 0 {
			t.Fatalf("原地升级不得二次宣告 EventSongInfoUpdate")
		}
		al := allLyrics(seg)
		if len(al) != 1 || al[0].Duration != 215 {
			t.Fatalf("原地升级应发出带 Duration=215 的 EventAllLyrics，got %+v", al)
		}
		ps := pauses(seg)
		if len(ps) != 1 || math.Abs(float64(ps[0].Position)-2.0) > 0.01 {
			t.Fatalf("满 350ms 应发出单次 EventPlaybackPause(@2)，got %+v", ps)
		}
		if got := statuses(seg); !slices.Equal(got, []string{"paused"}) {
			t.Fatalf("满 350ms 应报单次 paused，got %v", got)
		}
		if count(seg, player.EventPlaybackResume) != 0 {
			t.Fatalf("真暂停分支不得发 EventPlaybackResume")
		}
		if h.s.playing {
			t.Fatalf("满 350ms 确认暂停后 s.playing 应为 false")
		}
	})

	t.Run("暂停中缓冲升级保持paused或恢复时发单次resume", func(t *testing.T) {
		// 1) 原为 paused，升级拍仍 paused：保持 paused，零 pause/resume
		h1 := newPreciseHarness(t)
		t0 := h1.now
		bufPaused := mem.UISnapshot{
			Kind:            mem.UIStateHasItem,
			IsPlaying:       false,
			CanPlay:         true,
			CanStop:         true,
			PlayQueueItemID: 992,
			Name:            "暂停缓冲曲A",
			Artist:          "歌手P",
			CanBePositioned: false,
			DurSec:          0,
		}
		h1.src.setUI(bufPaused)
		h1.tickAt(t0)
		if h1.s.playing {
			t.Fatalf("前置：暂停缓冲曲应为 paused")
		}
		fromUp1 := h1.mark()
		bufPaused.CanBePositioned = true
		bufPaused.DurSec = 215
		bufPaused.UIPosSec = 0
		h1.src.setUI(bufPaused)
		h1.tickAt(t0.Add(500 * time.Millisecond))
		seg1 := h1.since(fromUp1)
		if h1.s.playing || count(seg1, player.EventPlaybackPause) != 0 || count(seg1, player.EventPlaybackResume) != 0 || len(statuses(seg1)) != 0 {
			t.Fatalf("暂停缓冲升级仍暂停应保持 paused 且零事件，got playing=%v seg=%+v", h1.s.playing, seg1)
		}

		// 2) 原为 paused，升级拍恢复播放：发单次 EventPlaybackResume + playing
		h2 := newPreciseHarness(t)
		t2 := h2.now
		bufPaused2 := mem.UISnapshot{
			Kind:            mem.UIStateHasItem,
			IsPlaying:       false,
			CanPlay:         true,
			CanStop:         true,
			PlayQueueItemID: 993,
			Name:            "暂停缓冲曲B",
			Artist:          "歌手P",
			CanBePositioned: false,
			DurSec:          0,
		}
		h2.src.setUI(bufPaused2)
		h2.tickAt(t2)
		fromUp2 := h2.mark()
		bufPaused2.CanBePositioned = true
		bufPaused2.DurSec = 215
		bufPaused2.UIPosSec = 1
		bufPaused2.IsPlaying = true
		bufPaused2.CanPause = true
		bufPaused2.CanPlay = false
		h2.src.setUI(bufPaused2)
		h2.tickAt(t2.Add(500 * time.Millisecond))
		seg2 := h2.since(fromUp2)
		if !h2.s.playing || count(seg2, player.EventPlaybackPause) != 0 || count(seg2, player.EventPlaybackResume) != 1 || !slices.Equal(statuses(seg2), []string{"playing"}) {
			t.Fatalf("暂停缓冲升级恢复播放应发单次 resume + playing，got playing=%v pause=%d resume=%d st=%v",
				h2.s.playing, count(seg2, player.EventPlaybackPause), count(seg2, player.EventPlaybackResume), statuses(seg2))
		}
	})
}

// TestPreciseSessionMidSongColdStartOutroDirectTTML 验证 ILyricsInfo O(1) 直读根治中途冷启动长尾奏无词：
// 播放已到 60.0s、DurSec=240s、直读 TTML <body dur>=205s（比音频短 35s）、HasDirectLyrics=true, HasLyricsInfo=true, LyricsState=3：
// 首拍宣告即发出带完整歌词的 EventAllLyrics 与 60.0s 对应行 lyric_update，零 index:-1，且全程 ScanTTML 调用次数严格为 0。
func TestPreciseSessionMidSongColdStartOutroDirectTTML(t *testing.T) {
	h := newPreciseHarness(t)
	rawTTML := ttmlAt(205.0, 10, 55, 120)

	snap := playingSnap(1001, "长尾奏冷启动曲", "歌手O", 60, 240)
	snap.HasDirectLyrics = true
	snap.HasLyricsInfo = true
	snap.LyricsState = 3
	snap.LyricsSource = 3
	snap.LyricsTTML = rawTTML
	h.src.setUI(snap)
	h.src.setClock(mem.AgentClockSample{
		Kind:     mem.AgentClockCMTimebase,
		TBAddr:   0xA800,
		TBRate:   1.0,
		TBPosSec: 60.0,
		TBC0Sec:  60.0,
	})

	h.tickAt(h.now)
	h.tickAt(h.now.Add(50 * time.Millisecond))

	if n := h.src.getScanTTMLCalls(); n != 0 {
		t.Fatalf("HasDirectLyrics=true 时全程严禁调用 ScanTTML，got %d 次", n)
	}
	al := allLyrics(h.evs)
	if len(al) != 1 || al[0].Duration != 240 || al[0].Count != 3 {
		t.Fatalf("首拍宣告应直接发出完整 3 行 EventAllLyrics(Duration=240)，got %+v", al)
	}
	if idxs := lineIdxs(h.evs); !slices.Equal(idxs, []int{1}) {
		t.Fatalf("首拍宣告（pos=60.0s，行时间 10/55/120）应立即推出第 1 行，got %v", idxs)
	}
	if vs := verdicts(h.evs); len(vs) != 0 {
		t.Fatalf("直读命中歌词绝不得发 index:-1，got %+v", vs)
	}
}

// TestPreciseSessionDirectLyricsStateMatrixAndUpgrade 验证 HasDirectLyrics=true 全枚举状态机与升级路径：
//  1. 未开面板 15s 发单次无词，第 20s 开面板 State=3 立即经 latePanel 升级出词；
//  2. State=1 及非 <tt 的 State=2 连续 20 拍严格只发 1 次无词且堆有预取不串词，第 21 拍变 State=3 仍升级出词，
//     且已配词后若退回 State=1 必须同步清 s.docHash=0，再恢复相同内容 State=3 时仍能重新升级出词；
//  3. 在线纯音乐 State=4（无 MetricsIDs）1.0s 未发、满 1.5s 发 1 次后连续 10 拍零重复、第 3.0s 变 State=3 升级出词；
//     中途离开 State=4 必须清零 lyricsErrSince 重计 1.5s；带空 LyricID 时当拍立即判无词；
//  4. State=5 / 0 及 State=3 瞬态空串持续 2.0s 不误发无词、变 State=3 非空当拍出词。
func TestPreciseSessionDirectLyricsStateMatrixAndUpgrade(t *testing.T) {
	t.Run("1_未开面板15s发无词第20s开面板State3升级且零ScanTTML", func(t *testing.T) {
		col := startAMRUMCollector(t)
		h := newPreciseHarness(t)
		h.s.rum = h.p.registerRUM(h.s.rum, h.now, 10)
		// 堆上放置同长预取，验证全程零扫描
		h.src.setDocs(docAt(ttmlAt(200.5, 2, 10, 25), 0xB100))

		t0 := h.now
		snap := playingSnap(1010, "直读未开面板曲", "歌手1", 1, 200)
		snap.HasDirectLyrics = true
		snap.HasLyricsInfo = false
		h.src.setUI(snap)

		h.tickAt(t0)
		h.tickAt(t0.Add(14 * time.Second))
		if vs := verdicts(h.evs); len(vs) != 0 {
			t.Fatalf("未满 15s 不应发无词判决，got %+v", vs)
		}
		h.tickAt(t0.Add(15 * time.Second))
		h.tickAt(t0.Add(19 * time.Second))
		if vs := verdicts(h.evs); len(vs) != 1 || vs[0].Index != -1 {
			t.Fatalf("满 15s 应发恰好 1 次 index:-1，got %+v", vs)
		}
		if n := h.src.getScanTTMLCalls(); n != 0 {
			t.Fatalf("HasDirectLyrics=true 未开面板期间不得调 ScanTTML，got %d", n)
		}

		// 第 20s 开面板变 State=3：当拍升级补发完整 all_lyrics + 当前行 + RUM late_panel_opened
		fromOpen := h.mark()
		snap.HasLyricsInfo = true
		snap.LyricsState = 3
		snap.LyricsSource = 3
		snap.LyricsTTML = ttmlAt(190.0, 2, 15, 30)
		snap.UIPosSec = 20
		h.src.setUI(snap)
		h.tickAt(t0.Add(20 * time.Second))

		openSeg := h.since(fromOpen)
		if al := allLyrics(openSeg); len(al) != 1 || al[0].Count != 3 || al[0].Duration != 200 {
			t.Fatalf("第 20s 开面板应立即补发 3 行 all_lyrics，got %+v", al)
		}
		if idxs := lineIdxs(openSeg); !slices.Equal(idxs, []int{1}) {
			t.Fatalf("第 20s 升级应推出第 1 行，got %v", idxs)
		}
		if n := h.src.getScanTTMLCalls(); n != 0 {
			t.Fatalf("直读升级全程严禁调用 ScanTTML，got %d", n)
		}

		h.p.endSessionRUM(h.s.rum, "process_exited")
		_, rumEvs := col.flushAndRead()
		lateCnt := 0
		for _, ev := range rumEvs {
			if ev.Event == "track_lyric_updated" && ev.Props["reason"] == "late_panel_opened" {
				lateCnt++
			}
		}
		if lateCnt != 1 {
			t.Fatalf("预期上报 1 次 RUM late_panel_opened，got %d", lateCnt)
		}
	})

	t.Run("2_State1与非TTML的State2连续20拍只发1次无词不串预取_第21拍State3升级且清docHash可二次恢复", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			state uint32
			text  string
		}{
			{"State1_NoLyrics", 1, ""},
			{"State2_非TTML纯文本", 2, "第一行静态纯文本歌词\n第二行静态纯文本歌词"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				h := newPreciseHarness(t)
				// 堆上放同长预取，验证绝不扫描串词
				h.src.setDocs(docAt(ttmlAt(200.5, 2, 10, 30), 0xB200))

				t0 := h.now
				snap := playingSnap(1020, "本地无轴词曲", "歌手2", 11, 200)
				snap.HasDirectLyrics = true
				snap.HasLyricsInfo = true
				snap.LyricsState = tc.state
				snap.LyricsTTML = tc.text
				h.src.setUI(snap)

				// 连续 20 拍：严格只发 1 次无词判决，零重复 lyric_update，零 ScanTTML
				for i := 0; i < 20; i++ {
					h.tickAt(t0.Add(time.Duration(i*50) * time.Millisecond))
				}
				if n := h.src.getScanTTMLCalls(); n != 0 {
					t.Fatalf("%s 严禁调 ScanTTML，got %d", tc.name, n)
				}
				for _, al := range allLyrics(h.evs) {
					if al.Count != 0 {
						t.Fatalf("%s 不得串用堆上预取歌词，got count=%d", tc.name, al.Count)
					}
				}
				if vs := verdicts(h.evs); len(vs) != 1 || vs[0].Index != -1 {
					t.Fatalf("%s 连续 20 拍必须严格只发 1 次 index:-1，got %d 次: %+v", tc.name, len(vs), vs)
				}

				// 第 21 拍变为 State=3 非空 TTML：解除 knownNoLyrics 升级出词
				fromUp := h.mark()
				rawTTML := ttmlAt(195.0, 2, 10, 30)
				snap.LyricsState = 3
				snap.LyricsTTML = rawTTML
				snap.UIPosSec = 12
				h.src.setUI(snap)
				h.tickAt(t0.Add(20 * 50 * time.Millisecond))

				upSeg := h.since(fromUp)
				if al := allLyrics(upSeg); len(al) != 1 || al[0].Count != 3 {
					t.Fatalf("%s 第 21 拍变 State=3 应升级发出 3 行 all_lyrics，got %+v", tc.name, al)
				}
				if idxs := lineIdxs(upSeg); !slices.Equal(idxs, []int{1}) {
					t.Fatalf("%s 第 21 拍升级（pos=12s）应推出第 1 行，got %v", tc.name, idxs)
				}

				// 若后续退回无词态（清旧词并清 docHash=0），再恢复完全相同内容的 State=3 TTML 仍须能重新升级推词
				fromRevoke := h.mark()
				snap.LyricsState = tc.state
				snap.LyricsTTML = tc.text
				snap.UIPosSec = 12
				h.src.setUI(snap)
				h.tickAt(t0.Add(21 * 50 * time.Millisecond))
				h.tickAt(t0.Add(22 * 50 * time.Millisecond))
				revSeg := h.since(fromRevoke)
				if al := allLyrics(revSeg); len(al) != 1 || al[0].Count != 0 {
					t.Fatalf("%s 撤销已配歌词应发 1 次空 all_lyrics，got %+v", tc.name, al)
				}
				if vs := verdicts(revSeg); len(vs) != 1 || vs[0].Index != -1 {
					t.Fatalf("%s 撤销已配歌词应发 1 次 index:-1，got %+v", tc.name, vs)
				}
				if h.s.docHash != 0 {
					t.Fatalf("%s 撤销已配歌词必须同步清零 s.docHash，got %x", tc.name, h.s.docHash)
				}

				fromReUp := h.mark()
				snap.LyricsState = 3
				snap.LyricsTTML = rawTTML
				snap.UIPosSec = 12
				h.src.setUI(snap)
				h.tickAt(t0.Add(23 * 50 * time.Millisecond))
				reUpSeg := h.since(fromReUp)
				if al := allLyrics(reUpSeg); len(al) != 1 || al[0].Count != 3 {
					t.Fatalf("%s 撤销后再次恢复相同内容 State=3 TTML 必须重新升级推出 3 行歌词，got %+v", tc.name, al)
				}
				if idxs := lineIdxs(reUpSeg); !slices.Equal(idxs, []int{1}) {
					t.Fatalf("%s 重新升级（pos≈12s）应推出第 1 行，got %v", tc.name, idxs)
				}
				if n := h.src.getScanTTMLCalls(); n != 0 {
					t.Fatalf("%s 全程严禁调 ScanTTML，got %d", tc.name, n)
				}
			})
		}

		// 补充：State=2 但内容去 BOM/前导空白后以 <tt 开头，按直读 TTML 正常出词
		t.Run("State2_BOM与前导空白TTML直读出词", func(t *testing.T) {
			h := newPreciseHarness(t)
			snap := playingSnap(1025, "State2带TTML曲", "歌手2", 12, 200)
			snap.HasDirectLyrics = true
			snap.HasLyricsInfo = true
			snap.LyricsState = 2
			snap.LyricsTTML = "\uFEFF  \n" + ttmlAt(195.0, 2, 10, 30)
			h.src.setUI(snap)
			h.tickAt(h.now)
			if al := allLyrics(h.evs); len(al) != 1 || al[0].Count != 3 {
				t.Fatalf("State=2 且带 <tt 前缀应直读发出 3 行 all_lyrics，got %+v", al)
			}
			if idxs := lineIdxs(h.evs); !slices.Equal(idxs, []int{1}) {
				t.Fatalf("State=2 带 <tt 前缀（pos=12s）应推出第 1 行，got %v", idxs)
			}
			if n := h.src.getScanTTMLCalls(); n != 0 {
				t.Fatalf("严禁调 ScanTTML，got %d", n)
			}
		})
	})

	t.Run("3_在线纯音乐State4满1.5s发1次后10拍零重复_第3s变State3升级_离开重计与空LyricID立即判无词", func(t *testing.T) {
		// 3a. 无 MetricsIDs 的 State=4：1.0s 未发、1.5s 发 1 次、后续 10 拍零重复、3.0s 变 State=3 升级出词
		h := newPreciseHarness(t)
		h.src.setDocs(docAt(ttmlAt(200.5, 2, 10, 30), 0xB300))

		t0 := h.now
		snap := playingSnap(1030, "在线纯音乐S4", "钢琴家", 10, 200)
		snap.HasDirectLyrics = true
		snap.HasLyricsInfo = true
		snap.LyricsState = 4
		h.src.setUI(snap)

		h.tickAt(t0)
		h.tickAt(t0.Add(500 * time.Millisecond))
		snap.UIPosSec = 11
		h.src.setUI(snap)
		h.tickAt(t0.Add(1000 * time.Millisecond))
		h.tickAt(t0.Add(1450 * time.Millisecond))
		if vs := verdicts(h.evs); len(vs) != 0 {
			t.Fatalf("State=4 满 1.0s/1.45s（<1.5s）不应提前发无词，got %+v", vs)
		}

		// 满 1.5s 发 1 次，之后连续 10 拍零重复
		h.tickAt(t0.Add(1500 * time.Millisecond))
		for i := 1; i <= 10; i++ {
			if i == 10 {
				snap.UIPosSec = 12
				h.src.setUI(snap)
			}
			h.tickAt(t0.Add(1500*time.Millisecond + time.Duration(i*50)*time.Millisecond))
		}
		if vs := verdicts(h.evs); len(vs) != 1 || vs[0].Index != -1 {
			t.Fatalf("State=4 满 1.5s 后连续 10 拍必须严格只发 1 次 index:-1，got %d 次: %+v", len(vs), vs)
		}

		// 第 3.0s 恢复为 State=3：升级出词
		fromUp := h.mark()
		snap.LyricsState = 3
		snap.LyricsTTML = ttmlAt(195.0, 2, 10, 30)
		snap.UIPosSec = 13
		h.src.setUI(snap)
		h.tickAt(t0.Add(3000 * time.Millisecond))
		upSeg := h.since(fromUp)
		if al := allLyrics(upSeg); len(al) != 1 || al[0].Count != 3 {
			t.Fatalf("State=4 判无词后第 3.0s 恢复 State=3 应升级发出 3 行 all_lyrics，got %+v", al)
		}
		if idxs := lineIdxs(upSeg); !slices.Equal(idxs, []int{1}) {
			t.Fatalf("恢复 State=3（pos=13s）应推出第 1 行，got %v", idxs)
		}
		if n := h.src.getScanTTMLCalls(); n != 0 {
			t.Fatalf("State=4 全程严禁调 ScanTTML，got %d", n)
		}

		// 3b. 中途离开 State=4 必须清零 lyricsErrSince 重新计时 1.5s
		h2 := newPreciseHarness(t)
		t2 := h2.now
		snap2 := playingSnap(1031, "State4抖动曲", "歌手", 2, 200)
		snap2.HasDirectLyrics = true
		snap2.HasLyricsInfo = true
		snap2.LyricsState = 4
		h2.src.setUI(snap2)
		h2.tickAt(t2)
		h2.tickAt(t2.Add(800 * time.Millisecond))
		// 900ms 切到 State=0 清零计时
		snap2.LyricsState = 0
		h2.src.setUI(snap2)
		h2.tickAt(t2.Add(900 * time.Millisecond))
		// 1000ms 重入 State=4：2000ms（距首次 2.0s 但距重入仅 1.0s）不得判无词，2500ms 才判
		snap2.LyricsState = 4
		h2.src.setUI(snap2)
		h2.tickAt(t2.Add(1000 * time.Millisecond))
		h2.tickAt(t2.Add(2000 * time.Millisecond))
		if vs := verdicts(h2.evs); len(vs) != 0 {
			t.Fatalf("离开 State=4 后必须清零 lyricsErrSince，重入仅 1.0s 不应判无词，got %+v", vs)
		}
		h2.tickAt(t2.Add(2500 * time.Millisecond))
		if vs := verdicts(h2.evs); len(vs) != 1 || vs[0].Index != -1 {
			t.Fatalf("重入 State=4 满 1.5s（2500ms）应发恰好 1 次 index:-1，got %+v", vs)
		}

		// 3c. State=4 且同时 HasMetricsIDs && LyricID==""：宣告拍与后续拍均当拍立即判无词不等 1.5s，且后续拍零重复
		h3 := newPreciseHarness(t)
		t3 := h3.now
		snap3 := playingSnap(1032, "State4带空LyricID", "钢琴家", 2, 200)
		snap3.HasDirectLyrics = true
		snap3.HasLyricsInfo = true
		snap3.LyricsState = 4
		snap3.HasMetricsIDs = true
		snap3.AdamID = "123456"
		snap3.LyricID = ""
		h3.src.setUI(snap3)
		h3.tickAt(t3)
		h3.tickAt(t3.Add(50 * time.Millisecond))
		h3.tickAt(t3.Add(2000 * time.Millisecond))
		if vs := verdicts(h3.evs); len(vs) != 1 || vs[0].Index != -1 {
			t.Fatalf("State=4 且 HasMetricsIDs && LyricID==\"\" 宣告拍应当拍立即发 1 次 index:-1 且后续零重复，got %+v", vs)
		}

		// stepTrack 中从 State=0 切入 State=4 且带空 LyricID：当拍立即发 1 次，不等 1.5s，后续拍不重复
		h3b := newPreciseHarness(t)
		t3b := h3b.now
		snap3b := playingSnap(1035, "State4后续带空LyricID", "钢琴家", 2, 200)
		snap3b.HasDirectLyrics = true
		snap3b.HasLyricsInfo = true
		snap3b.LyricsState = 0
		h3b.src.setUI(snap3b)
		h3b.tickAt(t3b)
		if vs := verdicts(h3b.evs); len(vs) != 0 {
			t.Fatalf("前置：State=0 不应发无词，got %+v", vs)
		}
		snap3b.LyricsState = 4
		snap3b.HasMetricsIDs = true
		snap3b.AdamID = "123457"
		snap3b.LyricID = ""
		h3b.src.setUI(snap3b)
		h3b.tickAt(t3b.Add(50 * time.Millisecond))
		if vs := verdicts(h3b.evs); len(vs) != 1 || vs[0].Index != -1 {
			t.Fatalf("stepTrack 切入 State=4 且 HasMetricsIDs && LyricID==\"\" 应当拍立即发 1 次 index:-1，got %+v", vs)
		}
		for i := 1; i <= 5; i++ {
			h3b.tickAt(t3b.Add(time.Duration(50+i*50) * time.Millisecond))
		}
		if vs := verdicts(h3b.evs); len(vs) != 1 {
			t.Fatalf("State=4 立即判决后后续拍不得重复发 index:-1，got %d 次", len(vs))
		}

		// 3d. 换歌必须清零 lyricsErrSince，不得跨曲沿用上一首的错误计时
		h4 := newPreciseHarness(t)
		t4 := h4.now
		sA := playingSnap(1033, "错误曲A", "歌手A", 2, 200)
		sA.HasDirectLyrics = true
		sA.HasLyricsInfo = true
		sA.LyricsState = 4
		h4.src.setUI(sA)
		h4.tickAt(t4)
		h4.tickAt(t4.Add(1200 * time.Millisecond)) // 已累计 1.2s
		fromB := h4.mark()
		sB := playingSnap(1034, "错误曲B", "歌手B", 2, 200)
		sB.HasDirectLyrics = true
		sB.HasLyricsInfo = true
		sB.LyricsState = 4
		h4.src.setUI(sB)
		h4.tickAt(t4.Add(1300 * time.Millisecond)) // 切到 B 重新起算 1.5s
		h4.tickAt(t4.Add(2000 * time.Millisecond)) // B 仅过 0.7s，不应误发无词
		if vs := verdicts(h4.since(fromB)); len(vs) != 0 {
			t.Fatalf("换歌必须清零 lyricsErrSince，新曲仅过 0.7s 不得误发无词，got %+v", vs)
		}
		h4.tickAt(t4.Add(2800 * time.Millisecond)) // B 满 1.5s 发 1 次
		if vs := verdicts(h4.since(fromB)); len(vs) != 1 || vs[0].Index != -1 {
			t.Fatalf("新曲 B 满 1.5s 应发 1 次 index:-1，got %+v", vs)
		}
	})

	t.Run("4_State5和State0及State3空串持续2.0s不误发无词_变State3非空当拍出词", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			state uint32
		}{
			{"State5_NoLyricsPlaceholderTrack", 5},
			{"State0_Unknown", 0},
			{"State3_异步空TTML瞬态", 3},
		} {
			t.Run(tc.name, func(t *testing.T) {
				h := newPreciseHarness(t)
				t0 := h.now
				snap := playingSnap(1040, "直读待定曲", "歌手4", 10, 200)
				snap.HasDirectLyrics = true
				snap.HasLyricsInfo = true
				snap.LyricsState = tc.state
				snap.LyricsTTML = ""
				h.src.setUI(snap)

				for ms := 0; ms <= 2000; ms += 100 {
					snap.UIPosSec = 10 + float64(ms/1000)
					h.src.setUI(snap)
					h.tickAt(t0.Add(time.Duration(ms) * time.Millisecond))
				}
				if vs := verdicts(h.evs); len(vs) != 0 {
					t.Fatalf("%s 持续 2.0s 绝不得误发 index:-1，got %+v", tc.name, vs)
				}
				if n := h.src.getScanTTMLCalls(); n != 0 {
					t.Fatalf("%s 严禁调 ScanTTML，got %d", tc.name, n)
				}

				// 变为 State=3 非空 TTML 当拍立即出词
				fromReady := h.mark()
				snap.LyricsState = 3
				snap.LyricsTTML = ttmlAt(190.0, 2, 10, 30)
				snap.UIPosSec = 12
				h.src.setUI(snap)
				h.tickAt(t0.Add(2100 * time.Millisecond))

				readySeg := h.since(fromReady)
				if al := allLyrics(readySeg); len(al) != 1 || al[0].Count != 3 {
					t.Fatalf("%s 变为 State=3 非空当拍应立即发出 3 行 all_lyrics，got %+v", tc.name, al)
				}
				if idxs := lineIdxs(readySeg); !slices.Equal(idxs, []int{1}) {
					t.Fatalf("%s 变为 State=3 非空（pos=12.1s）当拍应推出第 1 行，got %v", tc.name, idxs)
				}
				if n := h.src.getScanTTMLCalls(); n != 0 {
					t.Fatalf("%s 全程严禁调 ScanTTML，got %d", tc.name, n)
				}
			})
		}

		// 回归 p3_t9_r1 发现 2：HasDirectLyrics=true 下 State=0 与 State=5（宣告拍及后续拍）即使携带 HasMetricsIDs=true, LyricID=""，
		// 满 15s（lyricGrace）前绝不得提前判无词，仅在满 15s 时保底发 1 次 index:-1。
		for _, tc := range []struct {
			name  string
			state uint32
		}{
			{"State0_带空LyricID宣告与后续拍待定", 0},
			{"State5_带空LyricID宣告与后续拍待定", 5},
		} {
			t.Run(tc.name, func(t *testing.T) {
				// 路径 A：宣告拍即携带 HasMetricsIDs=true, LyricID=""
				hA := newPreciseHarness(t)
				tA := hA.now
				snapA := playingSnap(1041, "待定空LyricID曲A", "歌手4", 5, 200)
				snapA.HasDirectLyrics = true
				snapA.HasLyricsInfo = true
				snapA.LyricsState = tc.state
				snapA.HasMetricsIDs = true
				snapA.AdamID = "654321"
				snapA.LyricID = ""
				hA.src.setUI(snapA)

				hA.tickAt(tA)
				hA.tickAt(tA.Add(2 * time.Second))
				hA.tickAt(tA.Add(14 * time.Second))
				if vs := verdicts(hA.evs); len(vs) != 0 {
					t.Fatalf("%s（宣告拍携带）满 15s 前绝不得提前发 index:-1，got %+v", tc.name, vs)
				}
				hA.tickAt(tA.Add(15 * time.Second))
				if vs := verdicts(hA.evs); len(vs) != 1 || vs[0].Index != -1 {
					t.Fatalf("%s（宣告拍携带）满 15s 应保底发 1 次 index:-1，got %+v", tc.name, vs)
				}

				// 路径 B：后续 stepTrack 拍才携带 HasMetricsIDs=true, LyricID=""
				hB := newPreciseHarness(t)
				tB := hB.now
				snapB := playingSnap(1042, "待定空LyricID曲B", "歌手4", 5, 200)
				snapB.HasDirectLyrics = true
				snapB.HasLyricsInfo = true
				snapB.LyricsState = tc.state
				hB.src.setUI(snapB)
				hB.tickAt(tB)
				snapB.HasMetricsIDs = true
				snapB.AdamID = "654322"
				snapB.LyricID = ""
				hB.src.setUI(snapB)
				hB.tickAt(tB.Add(1 * time.Second))
				hB.tickAt(tB.Add(14 * time.Second))
				if vs := verdicts(hB.evs); len(vs) != 0 {
					t.Fatalf("%s（后续拍携带）满 15s 前绝不得提前发 index:-1，got %+v", tc.name, vs)
				}
				hB.tickAt(tB.Add(15 * time.Second))
				if vs := verdicts(hB.evs); len(vs) != 1 || vs[0].Index != -1 {
					t.Fatalf("%s（后续拍携带）满 15s 应保底发 1 次 index:-1，got %+v", tc.name, vs)
				}
			})
		}
	})

	// 回归 p3_final_astra_r1：同曲曾判无词（verdictSent=true）、随后升级恢复正文或 pureHint 后，
	// 若直读收到解析为零行的空 TTML（<tt><body/></tt>），必须发空 all_lyrics 与单次 index:-1/Text:"" 清屏，
	// 后续重复相同空 TTML 被 docHash 去重不再补发；而此前未显示过歌词/pureHint 时仍不重复发 index:-1。
	t.Run("5_历史verdictSent后升级有词或pureHint再替换为空TTML必清屏且零重复", func(t *testing.T) {
		const emptyTTML = `<tt><body/></tt>`
		const pureHintText = "此歌曲为没有填词的纯音乐，请您欣赏"
		const pureHintTTML = `<tt><body><div><p begin="0.0" end="5.0">` + pureHintText + `</p></div></body></tt>`

		// 路径 A：State=1 -> State=3 正文 -> State=3 空 TTML（清屏一次）-> 重复空 TTML（零重复）
		hA := newPreciseHarness(t)
		tA := hA.now
		snapA := playingSnap(1045, "空TTML清屏曲A", "歌手5", 10, 200)
		snapA.HasDirectLyrics = true
		snapA.HasLyricsInfo = true
		snapA.LyricsState = 1
		hA.src.setUI(snapA)
		hA.tickAt(tA)
		if vs := verdicts(hA.evs); len(vs) != 1 || vs[0].Index != -1 || vs[0].Text != "" {
			t.Fatalf("路径A第1拍 State=1 应发单次 index:-1/Text:\"\"，got %+v", vs)
		}

		fromShowA := hA.mark()
		snapA.LyricsState = 3
		snapA.LyricsTTML = ttmlAt(195.0, 2, 8, 30)
		hA.src.setUI(snapA)
		hA.tickAt(tA.Add(50 * time.Millisecond))
		showSegA := hA.since(fromShowA)
		if al := allLyrics(showSegA); len(al) != 1 || al[0].Count != 3 {
			t.Fatalf("路径A第2拍 State=3 应发 3 行 all_lyrics，got %+v", al)
		}
		if idxs := lineIdxs(showSegA); !slices.Equal(idxs, []int{1}) {
			t.Fatalf("路径A第2拍（pos≈10s）应推出第 1 行正文，got %v", idxs)
		}

		fromClearA := hA.mark()
		snapA.LyricsTTML = emptyTTML
		hA.src.setUI(snapA)
		hA.tickAt(tA.Add(100 * time.Millisecond))
		clearSegA := hA.since(fromClearA)
		if al := allLyrics(clearSegA); len(al) != 1 || al[0].Count != 0 {
			t.Fatalf("路径A第3拍空 TTML 应发 1 条空 all_lyrics，got %+v", al)
		}
		if lus := lyricUpdates(clearSegA); len(lus) != 1 || lus[0].Index != -1 || lus[0].Text != "" {
			t.Fatalf("路径A第3拍空 TTML 必须发恰好 1 次 index:-1/Text:\"\" 清屏，got %+v", lus)
		}

		fromDupA := hA.mark()
		hA.tickAt(tA.Add(150 * time.Millisecond))
		dupSegA := hA.since(fromDupA)
		if len(allLyrics(dupSegA)) != 0 || len(lyricUpdates(dupSegA)) != 0 {
			t.Fatalf("路径A第4拍重复相同空 TTML 应被 docHash 去重零补发，got al=%d lu=%d",
				len(allLyrics(dupSegA)), len(lyricUpdates(dupSegA)))
		}

		// 路径 B：State=1 -> State=3 pureHint -> State=3 空 TTML（清除旧提示语一次）-> 重复空 TTML（零重复）
		hB := newPreciseHarness(t)
		tB := hB.now
		snapB := playingSnap(1046, "空TTML清屏曲B", "歌手5", 10, 200)
		snapB.HasDirectLyrics = true
		snapB.HasLyricsInfo = true
		snapB.LyricsState = 1
		hB.src.setUI(snapB)
		hB.tickAt(tB)

		fromHintB := hB.mark()
		snapB.LyricsState = 3
		snapB.LyricsTTML = pureHintTTML
		hB.src.setUI(snapB)
		hB.tickAt(tB.Add(50 * time.Millisecond))
		if lus := lyricUpdates(hB.since(fromHintB)); len(lus) != 1 || lus[0].Index != -1 || lus[0].Text != pureHintText {
			t.Fatalf("路径B第2拍应发出带 pureHint 的 index:-1，got %+v", lus)
		}

		fromClearB := hB.mark()
		snapB.LyricsTTML = emptyTTML
		hB.src.setUI(snapB)
		hB.tickAt(tB.Add(100 * time.Millisecond))
		clearSegB := hB.since(fromClearB)
		if al := allLyrics(clearSegB); len(al) != 1 || al[0].Count != 0 {
			t.Fatalf("路径B第3拍空 TTML 应发 1 条空 all_lyrics，got %+v", al)
		}
		if lus := lyricUpdates(clearSegB); len(lus) != 1 || lus[0].Index != -1 || lus[0].Text != "" {
			t.Fatalf("路径B第3拍空 TTML 必须发恰好 1 次 index:-1/Text:\"\" 清除旧 pureHint，got %+v", lus)
		}

		fromDupB := hB.mark()
		hB.tickAt(tB.Add(150 * time.Millisecond))
		dupSegB := hB.since(fromDupB)
		if len(allLyrics(dupSegB)) != 0 || len(lyricUpdates(dupSegB)) != 0 {
			t.Fatalf("路径B第4拍重复相同空 TTML 应零重复清屏，got al=%d lu=%d",
				len(allLyrics(dupSegB)), len(lyricUpdates(dupSegB)))
		}

		// 路径 C：此前未显示过歌词或 pureHint 且已发 verdictSent -> 收到空 TTML 不重复发 index:-1
		hC := newPreciseHarness(t)
		tC := hC.now
		snapC := playingSnap(1047, "空TTML不重发曲C", "歌手5", 10, 200)
		snapC.HasDirectLyrics = true
		snapC.HasLyricsInfo = true
		snapC.LyricsState = 1
		hC.src.setUI(snapC)
		hC.tickAt(tC)

		fromEmptyC := hC.mark()
		snapC.LyricsState = 3
		snapC.LyricsTTML = emptyTTML
		hC.src.setUI(snapC)
		hC.tickAt(tC.Add(50 * time.Millisecond))
		if lus := lyricUpdates(hC.since(fromEmptyC)); len(lus) != 0 {
			t.Fatalf("路径C此前未显示歌词/pureHint 且已发 verdictSent，收到空 TTML 不应重复发 index:-1，got %+v", lus)
		}
	})
}

// TestPreciseSessionSlowAudioBufferUpgradesInPlaceWithDirectLyrics 验证慢音频缓冲期（awaitingDur）与直读 TTML 协同：
// 第 1s 读到 State=3 暂存 pendingDirectTTML 不在缓冲期偷跑歌词，第 3s 关面板指针清空不丢暂存，
// 第 7s DurSec=215 到达原地升级零二次宣告并立即用 pendingDirectTTML 推出带真实 Duration 的完整歌词与当前行，全程零 ScanTTML。
func TestPreciseSessionSlowAudioBufferUpgradesInPlaceWithDirectLyrics(t *testing.T) {
	h := newPreciseHarness(t)
	t0 := h.now
	rawTTML := ttmlAt(205.0, 2, 10, 30)

	bufSnap := mem.UISnapshot{
		Kind:            mem.UIStateHasItem,
		IsPlaying:       true,
		CanPause:        true,
		CanStop:         true,
		PlayQueueItemID: 1050,
		Name:            "直读慢缓冲曲",
		Artist:          "歌手B",
		CanBePositioned: false,
		UIPosSec:        0,
		DurSec:          0,
		HasDirectLyrics: true,
		HasLyricsInfo:   true,
		LyricsState:     0,
	}
	h.src.setUI(bufSnap)
	h.tickAt(t0)

	tracksAfterAnnounce := h.s.tracksBegun
	if si := songInfos(h.evs); len(si) != 1 || si[0].Name != "直读慢缓冲曲" {
		t.Fatalf("第 0s 应宣告单次 song_info_update，got %+v", si)
	}
	if al := allLyrics(h.evs); len(al) != 1 || al[0].Duration != 0 || al[0].Count != 0 {
		t.Fatalf("第 0s 应先发空 all_lyrics(dur=0)，got %+v", al)
	}
	if vs := verdicts(h.evs); len(vs) != 0 {
		t.Fatalf("第 0s awaitingDur 不得发 index:-1，got %+v", vs)
	}

	// 第 1s 读到 State=3 TTML：仅暂存 pendingDirectTTML，绝不在缓冲期偷跑歌词
	fromWait := h.mark()
	bufSnap.LyricsState = 3
	bufSnap.LyricsSource = 3
	bufSnap.LyricsTTML = rawTTML
	h.src.setUI(bufSnap)
	h.tickAt(t0.Add(1 * time.Second))

	// 第 3s 用户关闭面板导致 LyricsInfo 指针清空：不得丢失 pendingDirectTTML
	bufSnap.HasLyricsInfo = false
	bufSnap.LyricsState = 0
	bufSnap.LyricsTTML = ""
	h.src.setUI(bufSnap)
	h.tickAt(t0.Add(3 * time.Second))

	waitSeg := h.since(fromWait)
	if len(allLyrics(waitSeg)) != 0 || len(lyricUpdates(waitSeg)) != 0 {
		t.Fatalf("awaitingDur 缓冲期绝不得偷跑 all_lyrics 或 lyric_update，got al=%d lu=%d",
			len(allLyrics(waitSeg)), len(lyricUpdates(waitSeg)))
	}

	// 第 7s DurSec=215 到达（即使面板仍关着）：原地升级零二次宣告，立即用 pendingDirectTTML 推出完整歌词与当前行
	fromUp := h.mark()
	readySnap := bufSnap
	readySnap.CanBePositioned = true
	readySnap.DurSec = 215
	readySnap.UIPosSec = 12
	h.src.setUI(readySnap)
	h.src.setClock(mem.AgentClockSample{
		Kind:     mem.AgentClockCMTimebase,
		TBAddr:   0xB500,
		TBRate:   1.0,
		TBPosSec: 12.2,
		TBC0Sec:  12.2,
	})
	h.tickAt(t0.Add(7 * time.Second))

	if h.s.tracksBegun != tracksAfterAnnounce {
		t.Fatalf("慢缓冲原地升级不得递增 tracksBegun（want %d, got %d）", tracksAfterAnnounce, h.s.tracksBegun)
	}
	if si := songInfos(h.evs); len(si) != 1 {
		t.Fatalf("慢缓冲原地升级严禁二次宣告 song_info_update，got %d 条", len(si))
	}
	upSeg := h.since(fromUp)
	if al := allLyrics(upSeg); len(al) != 1 || al[0].Duration != 215 || al[0].Count != 3 {
		t.Fatalf("升级当拍应立即用 pendingDirectTTML 发出 Duration=215 的 3 行 all_lyrics，got %+v", al)
	}
	if idxs := lineIdxs(upSeg); !slices.Equal(idxs, []int{1}) {
		t.Fatalf("升级当拍（pos=12.2s）应推出当前第 1 行，got %v", idxs)
	}
	if vs := verdicts(h.evs); len(vs) != 0 {
		t.Fatalf("慢缓冲 7s 内升级出词全程不得发 index:-1，got %+v", vs)
	}
	if n := h.src.getScanTTMLCalls(); n != 0 {
		t.Fatalf("HasDirectLyrics=true 慢缓冲升级全程严禁调 ScanTTML，got %d", n)
	}
	if count(upSeg, player.EventPositionSample) != 1 {
		t.Fatalf("升级后 canPos && playing && allLyricsSent 应发出 position_sample")
	}

	// 换歌清空 pendingDirectTTML：缓冲曲 A 暂存 TTML 后未等升级就切到曲 B，曲 B 升级不得误用曲 A 的暂存 TTML
	h2 := newPreciseHarness(t)
	t2 := h2.now
	bufA := mem.UISnapshot{
		Kind:            mem.UIStateHasItem,
		IsPlaying:       true,
		CanPause:        true,
		CanStop:         true,
		PlayQueueItemID: 1051,
		Name:            "未升级缓冲曲A",
		Artist:          "歌手A",
		CanBePositioned: false,
		DurSec:          0,
		HasDirectLyrics: true,
		HasLyricsInfo:   true,
		LyricsState:     3,
		LyricsTTML:      rawTTML,
	}
	h2.src.setUI(bufA)
	h2.tickAt(t2)
	if h2.s.pendingDirectTTML == "" {
		t.Fatalf("前置：缓冲曲 A 应已暂存 pendingDirectTTML")
	}

	// 切到缓冲曲 B（无词），随后曲 B 升级到 DurSec=215：绝不得串用 A 的 pendingDirectTTML
	fromB := h2.mark()
	bufB := mem.UISnapshot{
		Kind:            mem.UIStateHasItem,
		IsPlaying:       true,
		CanPause:        true,
		CanStop:         true,
		PlayQueueItemID: 1052,
		Name:            "无词缓冲曲B",
		Artist:          "歌手B",
		CanBePositioned: false,
		DurSec:          0,
		HasDirectLyrics: true,
		HasLyricsInfo:   false,
	}
	h2.src.setUI(bufB)
	h2.tickAt(t2.Add(1 * time.Second))
	if h2.s.pendingDirectTTML != "" {
		t.Fatalf("换歌宣告曲 B 时必须清空 pendingDirectTTML")
	}
	bufB.CanBePositioned = true
	bufB.DurSec = 215
	bufB.UIPosSec = 2
	h2.src.setUI(bufB)
	h2.tickAt(t2.Add(3 * time.Second))
	for _, al := range allLyrics(h2.since(fromB)) {
		if al.Count != 0 {
			t.Fatalf("换歌清空 pendingDirectTTML 后，曲 B 升级绝不得串用曲 A 歌词，got count=%d", al.Count)
		}
	}

	// 回归 p3_t9_r1 发现 3：awaitingDur 期暂存 State=3 TTML 后，若升级拍本身已是明确无词
	// （State=1 或非 <tt 的 State=2），升级拍必须丢弃暂存歌词，仅发空 all_lyrics 与单次 index:-1，绝不误发暂存歌词。
	for _, tc := range []struct {
		name  string
		state uint32
		text  string
	}{
		{"升级拍为State1_NoLyrics", 1, ""},
		{"升级拍为非TTML的State2", 2, "无时间轴静态纯文本"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h3 := newPreciseHarness(t)
			t3 := h3.now
			bufS := mem.UISnapshot{
				Kind:            mem.UIStateHasItem,
				IsPlaying:       true,
				CanPause:        true,
				CanStop:         true,
				PlayQueueItemID: 1053,
				Name:            "升级无词覆盖暂存曲",
				Artist:          "歌手C",
				CanBePositioned: false,
				DurSec:          0,
				HasDirectLyrics: true,
				HasLyricsInfo:   true,
				LyricsState:     3,
				LyricsTTML:      rawTTML,
			}
			h3.src.setUI(bufS)
			h3.tickAt(t3)
			if h3.s.pendingDirectTTML == "" {
				t.Fatalf("前置：awaitingDur 拍应已暂存 pendingDirectTTML")
			}

			// 升级拍变为 CanBePositioned=true, DurSec=215 且当前拍明确无词
			fromUp3 := h3.mark()
			upS := bufS
			upS.CanBePositioned = true
			upS.DurSec = 215
			upS.UIPosSec = 12
			upS.LyricsState = tc.state
			upS.LyricsTTML = tc.text
			h3.src.setUI(upS)
			h3.tickAt(t3.Add(2 * time.Second))
			// 后续再跑两拍确认零重复 verdict
			h3.tickAt(t3.Add(2050 * time.Millisecond))
			h3.tickAt(t3.Add(2100 * time.Millisecond))

			seg3 := h3.since(fromUp3)
			al3 := allLyrics(seg3)
			if len(al3) != 1 || al3[0].Duration != 215 || al3[0].Count != 0 {
				t.Fatalf("%s 升级拍应仅发单条 Duration=215 的空 all_lyrics，got %+v", tc.name, al3)
			}
			if idxs := lineIdxs(seg3); len(idxs) != 0 {
				t.Fatalf("%s 升级拍明确无词绝不得误发暂存歌词行，got %v", tc.name, idxs)
			}
			if vs := verdicts(seg3); len(vs) != 1 || vs[0].Index != -1 {
				t.Fatalf("%s 升级拍应发恰好 1 次 index:-1，got %+v", tc.name, vs)
			}
			if h3.s.pendingDirectTTML != "" {
				t.Fatalf("%s 升级拍后应已清空 pendingDirectTTML", tc.name)
			}
			if n := h3.src.getScanTTMLCalls(); n != 0 {
				t.Fatalf("%s 严禁调 ScanTTML，got %d", tc.name, n)
			}
		})
	}
}
