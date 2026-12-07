package applemusic

// 本文件实现 Apple Music 精确只读模式会话（设计 §3.1、§4、§5、§6）：
//   - 通过窄切缝 preciseSource 读取 UI 快照、后台亚秒时钟、本地缓存原图与 TTML 歌词；
//   - 三分类（UIStateIndeterminate / UIStateNoSong / UIStateHasItem）与有界退出；
//   - 抗静音原生状态、双档跳转暂停去抖（350ms/900ms + 活跃帧保活）、暂停切歌零假 playing、暂停中同行/跨行亚秒拖动即时刷位置；
//   - 慢音频缓冲（awaitingDur）原地升级零二次宣告，缓冲期留存直读/扫描 TTML 到时长到达即刻配词；
//   - 单飞异步原图封面读取与虚拟时钟退避重试（0.3s/1s/3s/7s/15s）；
//   - 优先经 ILyricsInfo 指针链 O(1) 直读静态 TTML（HasDirectLyrics 时全程零 ScanTTML），未知版本降级复用共用 ttmlTracker；
//   - 与现有 amSessionRUM / p.rumGate 衔接，支持精确 clock_mode、late_panel_opened 与 FlushRUM。

import (
	"reflect"
	"strings"
	"time"

	"Metabox-Nexus-PlayerCap/i18n"
	"Metabox-Nexus-PlayerCap/player"
	"Metabox-Nexus-PlayerCap/player/applemusic/lyric"
	"Metabox-Nexus-PlayerCap/player/applemusic/mem"
	"Metabox-Nexus-PlayerCap/player/krc"
	"Metabox-Nexus-PlayerCap/telemetry"
)

const (
	preciseInitGiveUp          = 2 * time.Second
	preciseIndeterminateGiveUp = 5 * time.Second
	preciseNoSongHold          = 200 * time.Millisecond
	preciseLoadingGrace        = 6 * time.Second
	directLyricsErrorGrace     = 1500 * time.Millisecond

	lyricsStateUnknown     uint32 = 0
	lyricsStateNoLyrics    uint32 = 1
	lyricsStateStatic      uint32 = 2
	lyricsStateTTML        uint32 = 3
	lyricsStateError       uint32 = 4
	lyricsStatePlaceholder uint32 = 5
)

var (
	preciseCoverRetrySteps = []time.Duration{
		300 * time.Millisecond,
		1 * time.Second,
		3 * time.Second,
		7 * time.Second,
		15 * time.Second,
	}
	preciseLyricLateSteps = []time.Duration{
		5 * time.Second,
		10 * time.Second,
		20 * time.Second,
		30 * time.Second,
		60 * time.Second,
	}
)

// preciseSource 是精确模式会话对跨进程采样器与本地原图读取的窄切缝（实现：*mem.PreciseReader）。
type preciseSource interface {
	Valid() bool
	Close()
	ReadUI(now time.Time) (mem.UISnapshot, error)
	ReadAgentClock(playing bool, uiPosSec, durSec, qpcSec float64) mem.AgentClockSample
	InvalidateTB()
	QPCSec() float64
	ScanTTML() ([]mem.TTMLDoc, error)
	ScanNowPlaying() ([]mem.NowPlaying, error)
	ReadArtwork(uri string) ([]byte, string, bool)
}

// openPrecise 是打开精确模式采样器的包级测试 seam，生产恒调 mem.OpenPrecise。
var openPrecise = func(r *mem.Reader) (preciseSource, error) {
	return mem.OpenPrecise(r)
}

type preciseCoverResult struct {
	seq      uint64
	uri      string
	rawHash  uint64
	album    string
	fallback bool
	ok       bool
	dataURI  string
	outcome  player.CoverOutcome
}

type propStoreCoverCand struct {
	hash  uint64
	raw   []byte
	mime  string
	album string
}

type bufferedBaselineDoc struct {
	text   string
	count  int
	seenAt time.Time
}

type preciseSession struct {
	p         *AppleMusicPlayer
	src       preciseSource
	now       func() time.Time
	offsetSec float32

	clk preciseClock
	rum *amSessionRUM

	// 三分类计时与非歌名状态去重/清屏重试
	indeterminateSince   time.Time
	indeterminateSent    bool
	noSongSince          time.Time
	noSongTransientSince time.Time
	noSongSent           bool
	placeholderSince     time.Time
	placeholderSent      bool
	pendingClearReason   string

	// 当前曲目状态
	announced      bool
	playing        bool
	canPos         bool
	awaitingDur    bool
	durSec         float64
	lastPos        float64
	queueID        uint64
	normName       string
	normSub        string
	name           string
	artist         string
	album          string
	announcedTitle string
	adamID         string
	curLyricKey    string
	songChangedAt  time.Time
	tracksBegun    int

	// 歌词与共用 ttmlTracker 归属状态
	hasLyricsInfo     bool
	knownNoLyrics     bool
	needLyrics        bool
	allLyricsSent     bool
	verdictSent       bool
	lyrics            []krc.Line
	pureHint          string
	docHash           uint64
	docOwnerKey       string
	lastLineIdx       int
	hadPositiveLine   bool
	lyricWaitSince    time.Time
	lyricScanSince    time.Time
	lyricScanAt       time.Time
	lyricLateTries    int
	bufferedBaseline  map[uint64]bufferedBaselineDoc // 首次实际全扫恰落于 awaitingDur 时的曲目私有有界暂存（上限 keptDocsMax）
	pendingDirectTTML string                         // awaitingDur 期间暂存的 ILyricsInfo 直读 TTML
	lyricsErrSince    time.Time                      // HasDirectLyrics 下 LyricsState==4 连续计时起点
	ttml              ttmlTracker

	// 单飞异步封面读取状态（轮询线程独占，经 coverCh 回收）
	coverCh         chan preciseCoverResult
	coverEnd        chan struct{}
	coverSeq        uint64
	coverFlySeq     uint64
	coverFly        bool
	coverPending    bool
	coverDone       bool
	coverRetryIdx   int
	coverNextTry    time.Time
	artworkURI      string
	artworkFallback bool
	coverURI        string
	coverHash       uint64
	coverAlbum      string
	// 会话级上一曲回退封面记录（跨清屏保留，不在 resetTrackState 清零，供 staleCover 判定）
	prevCover uint64
	prevAlbum string
}

func newPreciseSession(p *AppleMusicPlayer, src preciseSource, clock func() time.Time) *preciseSession {
	if clock == nil {
		clock = time.Now
	}
	return &preciseSession{
		p:           p,
		src:         src,
		now:         clock,
		offsetSec:   float32(p.offsetMs) / 1000,
		rum:         newAMSessionRUM(clock),
		lastLineIdx: -1,
		ttml:        newTTMLTracker(),
		coverCh:     make(chan preciseCoverResult, 1),
		coverEnd:    make(chan struct{}),
		coverDone:   true,
	}
}

// runPreciseSession 以精确只读模式驱动会话循环，直到进程退出或收到 Stop。
func (p *AppleMusicPlayer) runPreciseSession(src preciseSource, attachMs int64) {
	s := newPreciseSession(p, src, time.Now)
	rumSess := p.registerRUM(s.rum, s.now(), attachMs)
	s.rum = rumSess
	disconnectCause := "process_exited"
	defer func() {
		p.endSessionRUM(rumSess, disconnectCause)
	}()
	defer close(s.coverEnd)

	poll := EffectivePollInterval(p.pollMs)
	for {
		select {
		case <-p.StopCh:
			disconnectCause = "stopped"
			return
		default:
		}
		if !src.Valid() {
			return
		}
		s.tick()
		if p.sleepOrStop(poll) {
			disconnectCause = "stopped"
			return
		}
	}
}

func (s *preciseSession) tick() {
	now := s.now()
	s.drainCoverResult(now)

	snap, err := s.src.ReadUI(now)
	if err != nil || snap.Kind == mem.UIStateIndeterminate {
		s.onIndeterminate(now)
		return
	}

	switch snap.Kind {
	case mem.UIStateNoSong:
		s.onNoSong(snap, now)
	case mem.UIStateHasItem:
		s.onHasItem(snap, now)
	default:
		s.onIndeterminate(now)
	}
}

func (s *preciseSession) onIndeterminate(now time.Time) {
	s.noSongSince = time.Time{}
	s.noSongTransientSince = time.Time{}
	s.placeholderSince = time.Time{}

	if s.indeterminateSince.IsZero() {
		s.indeterminateSince = now
	}
	if s.announced {
		if now.Sub(s.indeterminateSince) >= preciseIndeterminateGiveUp {
			log.Warn("Precise UI snapshot indeterminate for %v; clearing the overlay for now", preciseIndeterminateGiveUp)
			s.resetTrackState(true)
			s.indeterminateSent = true
			s.noSongSent = false
			s.placeholderSent = false
			s.emitMetaUnavailableStatus()
			s.requestClear(player.ReasonMetadataUnavailable)
		}
		return
	}
	s.flushPendingClear()
	if !s.indeterminateSent && now.Sub(s.indeterminateSince) >= preciseInitGiveUp {
		s.indeterminateSent = true
		s.noSongSent = true
		s.emitNoSongStatus()
		s.requestClear(player.ReasonNoSong)
	}
}

func (s *preciseSession) onNoSong(snap mem.UISnapshot, now time.Time) {
	s.indeterminateSince = time.Time{}
	s.indeterminateSent = false
	s.placeholderSince = time.Time{}
	s.placeholderSent = false

	if !s.announced {
		if !s.noSongSent {
			s.noSongSent = true
			s.emitNoSongStatus()
			s.requestClear(player.ReasonNoSong)
			return
		}
		s.flushPendingClear()
		return
	}

	anyFlag := snap.CanPlay || snap.CanPause || snap.CanStop
	if s.noSongTransientSince.IsZero() {
		s.noSongTransientSince = now
	}
	if !anyFlag {
		if s.noSongSince.IsZero() {
			s.noSongSince = now
		}
		if now.Sub(s.noSongSince) >= preciseNoSongHold {
			s.resetTrackState(true)
			s.noSongSent = true
			s.emitNoSongStatus()
			s.requestClear(player.ReasonNoSong)
		}
		return
	}

	s.noSongSince = time.Time{}
	if now.Sub(s.noSongTransientSince) >= preciseLoadingGrace {
		s.resetTrackState(true)
		s.noSongSent = true
		s.emitNoSongStatus()
		s.requestClear(player.ReasonNoSong)
	}
}

func (s *preciseSession) onHasItem(snap mem.UISnapshot, now time.Time) {
	s.indeterminateSince = time.Time{}
	s.indeterminateSent = false
	s.noSongSince = time.Time{}
	s.noSongTransientSince = time.Time{}

	if snap.IsPlaceholder || strings.TrimSpace(snap.Name) == "" {
		if s.placeholderSince.IsZero() {
			s.placeholderSince = now
		}
		if !s.announced {
			s.flushPendingClear()
			if !s.placeholderSent && now.Sub(s.placeholderSince) >= preciseLoadingGrace {
				s.placeholderSent = true
				s.noSongSent = false
				s.emitMetaUnavailableStatus()
				s.requestClear(player.ReasonMetadataUnavailable)
			}
			return
		}
		// 换歌前为 playing 时最多维持 6s，超时撤销 playing 并清屏；换歌前为 paused 维持 paused。
		if s.playing && now.Sub(s.placeholderSince) >= preciseLoadingGrace {
			log.Warn("Precise placeholder item persisted for %v; clearing the overlay for now", preciseLoadingGrace)
			s.resetTrackState(true)
			s.placeholderSent = true
			s.noSongSent = false
			s.emitMetaUnavailableStatus()
			s.requestClear(player.ReasonMetadataUnavailable)
		}
		return
	}

	s.placeholderSince = time.Time{}
	s.placeholderSent = false
	s.noSongSent = false
	s.pendingClearReason = ""

	if s.isTrackChanged(snap) {
		s.announceTrack(snap, now)
		return
	}
	s.stepTrack(snap, now)
}

func isRadioStreamSnap(snap mem.UISnapshot) bool {
	return snap.IsRadio || (!snap.CanPlay && !snap.CanPause && snap.CanStop && !snap.CanBePositioned && snap.DurSec <= 0)
}

func buildPreciseLyricKey(adamID, name, artist string) string {
	if id := strings.TrimSpace(adamID); id != "" {
		return "adam:" + id
	}
	return metaKey(name, artist)
}

func (s *preciseSession) isTrackChanged(snap mem.UISnapshot) bool {
	if !s.announced {
		return true
	}
	if snap.PlayQueueItemID != s.queueID || strings.TrimSpace(snap.Name) != s.normName {
		return true
	}
	sub := strings.TrimSpace(snap.Subtitle)
	if s.normSub != "" && sub != "" && sub != s.normSub {
		return true
	}
	return false
}

func (s *preciseSession) recordPrevCover() {
	if s.coverHash == 0 {
		return
	}
	s.prevCover = s.coverHash
	prevAlb := s.album
	if prevAlb == "" {
		prevAlb = s.coverAlbum
	}
	s.prevAlbum = prevAlb
}

func (s *preciseSession) resetTrackState(settleRUM bool) {
	s.recordPrevCover()
	if settleRUM && s.announced {
		s.rum.emitPending()
	}
	s.rum.resetTrack(false)
	s.src.InvalidateTB()
	s.clk = preciseClock{}

	s.announced = false
	s.playing = false
	s.canPos = false
	s.awaitingDur = false
	s.durSec = 0
	s.lastPos = 0
	s.queueID = 0
	s.normName = ""
	s.normSub = ""
	s.name = ""
	s.artist = ""
	s.album = ""
	s.announcedTitle = ""
	s.adamID = ""
	s.curLyricKey = ""
	s.songChangedAt = time.Time{}

	s.hasLyricsInfo = false
	s.knownNoLyrics = false
	s.needLyrics = false
	s.allLyricsSent = false
	s.verdictSent = false
	s.lyrics = nil
	s.pureHint = ""
	s.docHash = 0
	s.docOwnerKey = ""
	s.lastLineIdx = -1
	s.hadPositiveLine = false
	s.lyricWaitSince = time.Time{}
	s.lyricScanSince = time.Time{}
	s.lyricScanAt = time.Time{}
	s.lyricLateTries = 0
	s.bufferedBaseline = nil
	s.pendingDirectTTML = ""
	s.lyricsErrSince = time.Time{}

	s.noSongSince = time.Time{}
	s.noSongTransientSince = time.Time{}

	s.coverSeq++
	s.artworkURI = ""
	s.artworkFallback = false
	s.coverURI = ""
	s.coverHash = 0
	s.coverAlbum = ""
	s.coverPending = false
	s.coverDone = true
	s.coverRetryIdx = 0
	s.coverNextTry = time.Time{}
}

func (s *preciseSession) announceTrack(snap mem.UISnapshot, now time.Time) {
	s.recordPrevCover()
	if s.announced {
		s.rum.emitPending()
	}
	s.rum.resetTrack(false)
	// 换歌或新曲目宣告前必须失效旧 TB，防止串用上一首的 CMTimebase 地址。
	s.src.InvalidateTB()

	s.tracksBegun++
	name, artist, album := extractPreciseMeta(snap)
	title := buildTitle(name, artist)
	canPos := snap.CanBePositioned && snap.DurSec > 0
	radio := !canPos && isRadioStreamSnap(snap)
	awaitingDur := !canPos && !radio
	durSec := 0.0
	if canPos {
		durSec = snap.DurSec
	}

	var sample mem.AgentClockSample
	if canPos {
		sample = s.src.ReadAgentClock(snap.IsPlaying, snap.UIPosSec, durSec, s.src.QPCSec())
	}
	initPos := s.clk.resetTrack(snap.IsPlaying, canPos, snap.UIPosSec, durSec, sample, now)
	s.updateRUMClockMode(canPos, sample)

	s.announced = true
	s.playing = s.clk.IsPlaying()
	s.canPos = canPos
	s.awaitingDur = awaitingDur
	s.durSec = durSec
	s.lastPos = initPos
	s.queueID = snap.PlayQueueItemID
	s.normName = strings.TrimSpace(snap.Name)
	s.normSub = strings.TrimSpace(snap.Subtitle)
	s.name = name
	s.artist = artist
	s.album = album
	s.announcedTitle = title
	s.adamID = strings.TrimSpace(snap.AdamID)
	s.curLyricKey = buildPreciseLyricKey(s.adamID, name, artist)
	s.songChangedAt = now

	s.hasLyricsInfo = snap.HasLyricsInfo
	s.knownNoLyrics = !snap.HasDirectLyrics && snap.HasMetricsIDs && snap.LyricID == ""
	s.needLyrics = (canPos || awaitingDur) && !s.knownNoLyrics
	s.allLyricsSent = false
	s.verdictSent = false
	s.lyrics = nil
	s.pureHint = ""
	s.docHash = 0
	s.docOwnerKey = ""
	s.lastLineIdx = -1
	s.hadPositiveLine = false
	s.lyricWaitSince = now
	s.lyricScanSince = now
	s.lyricScanAt = time.Time{}
	s.lyricLateTries = 0
	s.bufferedBaseline = nil
	s.pendingDirectTTML = ""
	s.lyricsErrSince = time.Time{}

	s.prepareCoverForTrack(snap.ArtworkURI, snap.ArtworkFallback, now)

	// HasDirectLyrics 时全程零堆扫：直读 ILyricsInfo；否则按既有共用 ttmlTracker 路径扫一次。
	if snap.HasDirectLyrics {
		if canPos || awaitingDur {
			switch {
			case directSnapHasTTML(snap):
				s.knownNoLyrics = false
				s.lyricsErrSince = time.Time{}
				if awaitingDur {
					s.pendingDirectTTML = snap.LyricsTTML
					s.needLyrics = true
				} else {
					s.applyDirectTTML(snap.LyricsTTML, now, false)
				}
			case canPos && !s.knownNoLyrics && directSnapImmediateNoLyrics(snap):
				s.knownNoLyrics = true
				s.needLyrics = false
			case canPos && !s.knownNoLyrics && snap.HasLyricsInfo && snap.LyricsState == lyricsStateError:
				s.lyricsErrSince = now
			}
		}
	} else if s.needLyrics && s.hasLyricsInfo {
		s.scanTTMLDocs(now, false)
		if s.needLyrics {
			s.scheduleLyricScan(now)
		}
	}

	log.Info("♪ Song: %s", s.announcedTitle)
	s.emitSongInfo()
	s.maybeStartCover(now)

	s.rum.onAnnounced(now, s.songChangedAt, s.docHash, s.lyrics, s.pureHint, !s.needLyrics)
	s.emitAllLyrics(initPos)
	s.allLyricsSent = true

	switch {
	case radio || s.knownNoLyrics || (s.canPos && !s.needLyrics && len(s.lyrics) == 0):
		s.emitVerdict(now, initPos)
	case len(s.lyrics) > 0:
		s.emitLyricLine(initPos)
	}

	s.emitPlayStatus()
	if s.canPos && s.playing && s.allLyricsSent {
		s.p.EmitPositionSample(now, float32(initPos), float32(s.durSec))
	}
	s.tryEmitTrackRecognized()
}

func (s *preciseSession) refreshLyricKey(snap mem.UISnapshot) bool {
	if id := strings.TrimSpace(snap.AdamID); s.adamID == "" && id != "" {
		s.adamID = id
	}
	newKey := buildPreciseLyricKey(s.adamID, s.name, s.artist)
	if newKey == s.curLyricKey {
		return false
	}
	oldKey := s.curLyricKey
	s.curLyricKey = newKey
	if !s.knownNoLyrics {
		s.ttml.migrateOwner(oldKey, newKey, s.songChangedAt)
		if s.docHash != 0 && s.docOwnerKey == oldKey {
			if s.ttml.docOwner[s.docHash] == newKey || s.ttml.migrateDocOwner(s.docHash, oldKey, newKey) {
				s.docOwnerKey = newKey
			}
		}
		return true
	}
	return false
}

func (s *preciseSession) upgradeDuration(snap mem.UISnapshot, now time.Time) {
	if !snap.HasDirectLyrics && !s.knownNoLyrics && snap.HasMetricsIDs && snap.LyricID == "" {
		if s.docHash != 0 {
			s.ttml.revokeAdopted(s.docHash, s.docOwnerKey)
		}
		s.knownNoLyrics = true
		s.needLyrics = false
		s.lyrics = nil
		s.docHash = 0
		s.docOwnerKey = ""
		s.pureHint = ""
		s.bufferedBaseline = nil
		s.pendingDirectTTML = ""
		s.lyricsErrSince = time.Time{}
	}
	s.refreshLyricKey(snap)

	wasPlaying := s.playing
	s.src.InvalidateTB()
	sample := s.src.ReadAgentClock(snap.IsPlaying, snap.UIPosSec, snap.DurSec, s.src.QPCSec())
	var pos float64
	if wasPlaying && !snap.IsPlaying {
		s.clk.resetTrack(true, true, snap.UIPosSec, snap.DurSec, sample, now)
		obs := s.clk.observe(false, true, snap.UIPosSec, snap.DurSec, sample, now)
		pos = obs.PosSec
	} else {
		pos = s.clk.resetTrack(snap.IsPlaying, true, snap.UIPosSec, snap.DurSec, sample, now)
	}
	s.canPos = true
	s.durSec = snap.DurSec
	s.awaitingDur = false
	s.lastPos = pos
	s.playing = s.clk.IsPlaying()
	s.updateRUMClockMode(true, sample)

	prevVerdictSent := s.verdictSent
	s.hasLyricsInfo = snap.HasLyricsInfo
	s.lastLineIdx = -1
	s.hadPositiveLine = false
	s.lyricWaitSince = now
	s.lyricScanSince = now
	s.lyricLateTries = 0
	s.lyricScanAt = time.Time{}

	if snap.HasDirectLyrics {
		pendingTTML := s.pendingDirectTTML
		s.pendingDirectTTML = ""

		directTTML := ""
		immediateNoLyrics := false
		switch {
		case directSnapHasTTML(snap):
			directTTML = snap.LyricsTTML
		case s.knownNoLyrics || directSnapImmediateNoLyrics(snap):
			immediateNoLyrics = true
		case pendingTTML != "":
			directTTML = pendingTTML
		}

		switch {
		case directTTML != "":
			s.applyDirectTTML(directTTML, now, false)
			s.emitAllLyrics(pos)
			s.allLyricsSent = true
			if len(s.lyrics) > 0 {
				s.emitLyricLine(pos)
				s.rum.onLyricsUpdated(now, s.docHash, s.lyrics, s.pureHint)
				if prevVerdictSent {
					s.rum.emitLatePanelLyricUpdate(now)
				}
			} else {
				s.rum.onLyricsUpdated(now, s.docHash, s.lyrics, s.pureHint)
				if s.pureHint != "" || !prevVerdictSent {
					s.emitVerdict(now, pos)
				}
				if prevVerdictSent && s.pureHint != "" {
					s.rum.emitLatePanelLyricUpdate(now)
				}
			}
		case immediateNoLyrics:
			s.knownNoLyrics = true
			s.needLyrics = false
			s.lyricsErrSince = time.Time{}
			s.emitAllLyrics(pos)
			s.allLyricsSent = true
			if !prevVerdictSent {
				s.emitVerdict(now, pos)
			}
		default:
			s.needLyrics = true
			if snap.HasLyricsInfo && snap.LyricsState == lyricsStateError {
				if s.lyricsErrSince.IsZero() {
					s.lyricsErrSince = now
				}
			} else {
				s.lyricsErrSince = time.Time{}
			}
			s.emitAllLyrics(pos)
			s.allLyricsSent = true
		}
	} else if s.knownNoLyrics {
		s.needLyrics = false
		s.emitAllLyrics(pos)
		s.allLyricsSent = true
		s.emitVerdict(now, pos)
	} else {
		s.needLyrics = true
		adopted := false
		if s.hasLyricsInfo {
			if s.tryAdoptFromKept(now, false) {
				adopted = true
			} else {
				s.scanTTMLDocs(now, false)
				adopted = !s.needLyrics
			}
		}
		if s.needLyrics && s.hasLyricsInfo {
			s.scheduleLyricScan(now)
		}
		s.emitAllLyrics(pos)
		s.allLyricsSent = true
		switch {
		case adopted && len(s.lyrics) == 0:
			s.rum.onLyricsUpdated(now, s.docHash, s.lyrics, s.pureHint)
			s.emitVerdict(now, pos)
			if prevVerdictSent {
				s.rum.emitLatePanelLyricUpdate(now)
			}
		case len(s.lyrics) > 0:
			s.emitLyricLine(pos)
			s.rum.onLyricsUpdated(now, s.docHash, s.lyrics, s.pureHint)
			if prevVerdictSent {
				s.rum.emitLatePanelLyricUpdate(now)
			}
		}
	}

	switch {
	case !wasPlaying && s.playing:
		log.Info("resumed @ %.2fs", pos)
		s.emitTime(player.EventPlaybackResume, pos)
		s.emitPlayStatus()
	case wasPlaying && !s.playing:
		log.Info("paused @ %.2fs", pos)
		s.emitTime(player.EventPlaybackPause, pos)
		s.emitPlayStatus()
	}

	if s.announced && s.canPos && s.playing && s.allLyricsSent {
		s.p.EmitPositionSample(now, float32(pos), float32(s.durSec))
	}
	s.tryEmitTrackRecognized()
}

func (s *preciseSession) stepTrack(snap mem.UISnapshot, now time.Time) {
	// 同一次宣告内异步补全 Subtitle 及 Name/Singer 经 SupplementField 守 R3-19；Title 恒沿用宣告时锁定值。
	if sub := strings.TrimSpace(snap.Subtitle); s.normSub == "" && sub != "" {
		s.normSub = sub
	}
	name, artist, album := extractPreciseMeta(snap)
	prevName, prevArtist := s.name, s.artist
	s.name = player.SupplementField(s.name, name)
	s.artist = player.SupplementField(s.artist, artist)
	if s.album == "" && album != "" {
		s.album = album
	}
	if s.name != prevName || s.artist != prevArtist {
		s.emitSongInfo()
	}

	if snap.ArtworkURI != "" && snap.ArtworkURI != s.artworkURI {
		s.prepareCoverForTrack(snap.ArtworkURI, false, now)
	} else if snap.ArtworkFallback && !s.artworkFallback && s.artworkURI == "" && s.coverDone && s.coverURI == "" {
		s.prepareCoverForTrack("", true, now)
	}
	s.maybeStartCover(now)

	// 慢音频缓冲（awaitingDur）或启发式广播电台随后获得 CanBePositioned && DurSec > 0：一律原地升级不二次宣告。
	if !s.canPos && snap.CanBePositioned && snap.DurSec > 0 {
		s.upgradeDuration(snap, now)
		return
	}

	var sample mem.AgentClockSample
	if s.canPos {
		sample = s.src.ReadAgentClock(snap.IsPlaying, snap.UIPosSec, s.durSec, s.src.QPCSec())
	}
	prevPos := s.lastPos
	obs := s.clk.observe(snap.IsPlaying, s.canPos, snap.UIPosSec, s.durSec, sample, now)
	if obs.DropTB {
		s.src.InvalidateTB()
	}
	s.updateRUMClockMode(s.canPos, sample)

	pos := obs.PosSec
	s.lastPos = pos
	s.playing = s.clk.IsPlaying()

	// 提前无词判决检查：先于时钟事件撤销此前暂配歌词，防止当拍继续推出旧行或暂停拖动重复发 index:-1。
	verdictEmittedThisTick := false
	if snap.HasDirectLyrics {
		if !directSnapHasTTML(snap) && s.canPos && !s.knownNoLyrics {
			shouldMarkNoLyrics := false
			switch {
			case directSnapImmediateNoLyrics(snap):
				shouldMarkNoLyrics = true
			case snap.HasLyricsInfo && snap.LyricsState == lyricsStateError:
				if !s.lyricsErrSince.IsZero() {
					if now.Before(s.lyricsErrSince) {
						s.lyricsErrSince = now
					}
					if now.Sub(s.lyricsErrSince) >= directLyricsErrorGrace {
						shouldMarkNoLyrics = true
					}
				}
			}
			if shouldMarkNoLyrics {
				verdictEmittedThisTick = s.markDirectNoLyrics(pos, now)
			}
		}
	} else if !s.knownNoLyrics && snap.HasMetricsIDs && snap.LyricID == "" {
		hadLyrics := len(s.lyrics) > 0 || s.docHash != 0 || s.pureHint != ""
		if s.docHash != 0 {
			s.ttml.revokeAdopted(s.docHash, s.docOwnerKey)
		}
		s.knownNoLyrics = true
		s.needLyrics = false
		s.lyrics = nil
		s.docHash = 0
		s.docOwnerKey = ""
		s.pureHint = ""
		s.lastLineIdx = -1
		s.hadPositiveLine = false
		s.lyricScanAt = time.Time{}
		s.bufferedBaseline = nil
		if hadLyrics {
			s.emitAllLyrics(pos)
			s.emitVerdict(now, pos)
			verdictEmittedThisTick = true
		} else if !s.verdictSent {
			s.emitVerdict(now, pos)
			verdictEmittedThisTick = true
		}
	}

	switch obs.Event {
	case pclkPause:
		log.Info("paused @ %.2fs", pos)
		s.emitTime(player.EventPlaybackPause, pos)
		s.emitPlayStatus()
		if obs.PauseMoved {
			s.emitPausedLyricRefresh(pos, verdictEmittedThisTick)
		}
	case pclkResume:
		log.Info("resumed @ %.2fs", pos)
		s.lastLineIdx = -1
		s.emitTime(player.EventPlaybackResume, pos)
		s.emitPlayStatus()
		if len(s.lyrics) > 0 && !s.emitLyricLine(pos) && s.hadPositiveLine {
			s.emitPreFirstLineClear(pos)
		}
	case pclkSeek:
		s.lastLineIdx = -1
		if pos < prevPos {
			log.Info("Seek-back detected: %.2fs → %.2fs", prevPos, pos)
		} else {
			log.Info("forward seek detected: %.2fs → %.2fs", prevPos, pos)
		}
		s.emitTime(player.EventPlaybackResume, pos)
		if len(s.lyrics) > 0 && !s.emitLyricLine(pos) {
			s.emitPreFirstLineClear(pos)
		}
	case pclkPausedSeek:
		// 暂停中拖动全程不发 EventPlaybackResume，无条件重置行号以刷新同行/跨行位置。
		s.emitPausedLyricRefresh(pos, verdictEmittedThisTick)
	case pclkNone:
		if s.playing {
			s.emitLyricLine(pos)
		}
	}

	if snap.HasDirectLyrics {
		s.hasLyricsInfo = snap.HasLyricsInfo
		s.refreshLyricKey(snap)
		if s.canPos || s.awaitingDur {
			switch {
			case directSnapHasTTML(snap):
				s.lyricsErrSince = time.Time{}
				if s.awaitingDur {
					s.knownNoLyrics = false
					s.pendingDirectTTML = snap.LyricsTTML
				} else {
					s.applyDirectTTML(snap.LyricsTTML, now, true)
				}
			case snap.HasLyricsInfo && snap.LyricsState == lyricsStateError:
				if s.canPos && !s.knownNoLyrics {
					if s.lyricsErrSince.IsZero() || now.Before(s.lyricsErrSince) {
						s.lyricsErrSince = now
					}
				} else if !s.canPos {
					s.lyricsErrSince = time.Time{}
				}
			default:
				s.lyricsErrSince = time.Time{}
			}
		}
	} else {
		panelOpened := !s.hasLyricsInfo && snap.HasLyricsInfo
		s.hasLyricsInfo = snap.HasLyricsInfo
		if panelOpened && s.needLyrics && !s.knownNoLyrics {
			s.lyricScanSince = now
			s.lyricLateTries = 0
			s.lyricScanAt = now
		}

		if keyMigrated := s.refreshLyricKey(snap); keyMigrated && s.canPos && s.needLyrics && !s.knownNoLyrics && s.hasLyricsInfo {
			s.tryAdoptFromKept(now, true)
		}

		// 仅在仍缺词且已开面板时按节奏扫描 ScanTTML；一旦配妥歌词立即停扫，绝不后台预探扫。
		if (s.canPos || s.awaitingDur) && s.hasLyricsInfo && !s.knownNoLyrics && s.needLyrics {
			if s.lyricScanAt.IsZero() || !now.Before(s.lyricScanAt) {
				s.scanTTMLDocs(now, true)
				if s.needLyrics {
					s.scheduleLyricScan(now)
				} else {
					s.lyricScanAt = time.Time{}
				}
			}
		}
	}

	if (s.canPos || s.awaitingDur) && s.needLyrics && !s.verdictSent && now.Sub(s.lyricWaitSince) >= lyricGrace {
		s.emitVerdict(now, pos)
	}

	if s.announced && s.canPos && s.playing && s.allLyricsSent {
		s.p.EmitPositionSample(now, float32(pos), float32(s.durSec))
	}
	s.tryEmitTrackRecognized()
}

// ── 封面异步读取与退避重试 ──

func (s *preciseSession) prepareCoverForTrack(artURI string, fallback bool, now time.Time) {
	s.coverSeq++
	s.artworkURI = artURI
	s.artworkFallback = fallback && artURI == ""
	s.coverURI = ""
	s.coverHash = 0
	s.coverAlbum = ""
	s.coverRetryIdx = 0
	if artURI != "" || s.artworkFallback {
		s.coverPending = true
		s.coverDone = false
		s.coverNextTry = now
	} else {
		s.coverPending = false
		s.coverDone = true
		s.coverNextTry = time.Time{}
	}
}

func (s *preciseSession) scheduleCoverRetry(now time.Time) {
	if s.coverRetryIdx < len(preciseCoverRetrySteps) {
		delay := preciseCoverRetrySteps[s.coverRetryIdx]
		s.coverRetryIdx++
		s.coverPending = true
		s.coverNextTry = now.Add(delay)
		return
	}
	s.coverDone = true
	s.coverPending = false
	s.coverNextTry = time.Time{}
	s.rum.onCoverOutcome(player.CoverOutcome{Action: player.CoverActionNone})
	s.tryEmitTrackRecognized()
}

func (s *preciseSession) isStaleFallbackCover(np mem.NowPlaying, h uint64, now time.Time) bool {
	curAlbum := s.album
	if curAlbum == "" {
		curAlbum = strings.TrimSpace(np.Album)
	}
	return s.prevCover != 0 && h == s.prevCover && curAlbum != s.prevAlbum && now.Sub(s.songChangedAt) < coverHold
}

func (s *preciseSession) maybeStartCover(now time.Time) {
	if s.coverFly || !s.coverPending {
		return
	}
	if !s.coverNextTry.IsZero() && now.Before(s.coverNextTry) {
		return
	}
	if s.artworkURI != "" {
		s.coverPending = false
		s.coverFly = true
		s.coverFlySeq = s.coverSeq
		go runPreciseCoverJob(s.src, coverDataURI, s.coverSeq, s.artworkURI, s.coverCh, s.coverEnd)
		return
	}
	if !s.artworkFallback {
		return
	}
	list, err := s.src.ScanNowPlaying()
	if err != nil {
		s.coverPending = false
		s.scheduleCoverRetry(now)
		return
	}
	type dedupCand struct {
		cand propStoreCoverCand
		full bool
	}
	var ordered []dedupCand
	idxByHash := make(map[uint64]int)
	for _, np := range list {
		if len(np.Cover) == 0 {
			continue
		}
		if strings.TrimSpace(np.Title) != s.name || strings.TrimSpace(np.Artist) != s.artist {
			continue
		}
		h := hashBytes(np.Cover)
		if s.isStaleFallbackCover(np, h, now) {
			continue
		}
		alb := strings.TrimSpace(np.Album)
		if idx, exists := idxByHash[h]; exists {
			if np.Full {
				ordered[idx].full = true
			}
			if ordered[idx].cand.album == "" && alb != "" {
				ordered[idx].cand.album = alb
			}
			continue
		}
		idxByHash[h] = len(ordered)
		ordered = append(ordered, dedupCand{
			cand: propStoreCoverCand{
				hash:  h,
				raw:   np.Cover,
				mime:  np.CoverMIME,
				album: alb,
			},
			full: np.Full,
		})
	}
	if len(ordered) == 0 {
		s.coverPending = false
		s.scheduleCoverRetry(now)
		return
	}
	cands := make([]propStoreCoverCand, 0, len(ordered))
	for _, item := range ordered {
		if item.full {
			cands = append(cands, item.cand)
		}
	}
	for _, item := range ordered {
		if !item.full {
			cands = append(cands, item.cand)
		}
	}
	s.coverPending = false
	s.coverFly = true
	s.coverFlySeq = s.coverSeq
	go runPrecisePropStoreCoverJob(coverDataURI, s.coverSeq, cands, s.coverCh, s.coverEnd)
}

func (s *preciseSession) drainCoverResult(now time.Time) {
	select {
	case r := <-s.coverCh:
		if !s.coverFly || r.seq != s.coverFlySeq {
			return
		}
		s.coverFly = false
		if !s.announced || r.seq != s.coverSeq || (!r.fallback && r.uri != s.artworkURI) || (r.fallback && !s.artworkFallback) {
			return
		}
		if r.ok {
			s.coverDone = true
			s.coverPending = false
			if r.fallback && r.dataURI != "" {
				s.coverHash = r.rawHash
				s.coverAlbum = s.album
				if s.coverAlbum == "" {
					s.coverAlbum = r.album
				}
			}
			s.rum.onCoverOutcome(r.outcome)
			if r.dataURI != "" && r.dataURI != s.coverURI {
				s.coverURI = r.dataURI
				s.emitSongInfo()
			}
			s.tryEmitTrackRecognized()
			return
		}
		s.scheduleCoverRetry(now)
	default:
	}
}

func normalizePreciseCover(norm func(string, []byte, string) string, raw []byte, mime string) (string, player.CoverOutcome) {
	if norm != nil && reflect.ValueOf(norm).Pointer() == reflect.ValueOf(defaultCoverDataURI).Pointer() {
		return player.CoverDataURIWithOutcome(PlayerName, raw, mime)
	}
	if norm != nil {
		dataURI := norm(PlayerName, raw, mime)
		if dataURI != "" {
			return dataURI, player.CoverOutcome{Action: player.CoverActionResized800}
		}
	}
	return "", player.CoverOutcome{}
}

func runPreciseCoverJob(src preciseSource, norm func(string, []byte, string) string, seq uint64, artURI string, out chan<- preciseCoverResult, end <-chan struct{}) {
	defer telemetry.Guard()
	res := preciseCoverResult{seq: seq, uri: artURI}
	if raw, mime, ok := src.ReadArtwork(artURI); ok && len(raw) > 0 {
		res.ok = true
		res.dataURI, res.outcome = normalizePreciseCover(norm, raw, mime)
	}
	select {
	case out <- res:
	case <-end:
	}
}

func runPrecisePropStoreCoverJob(norm func(string, []byte, string) string, seq uint64, cands []propStoreCoverCand, out chan<- preciseCoverResult, end <-chan struct{}) {
	defer telemetry.Guard()
	res := preciseCoverResult{seq: seq, fallback: true}
	for _, c := range cands {
		if len(c.raw) == 0 || mem.IsPlaceholderCover(c.raw) {
			continue
		}
		res.ok = true
		res.rawHash = c.hash
		res.album = c.album
		res.dataURI, res.outcome = normalizePreciseCover(norm, c.raw, c.mime)
		break
	}
	select {
	case out <- res:
	case <-end:
	}
}

// ── ILyricsInfo O(1) 静态歌词直读与共用 ttmlTracker 降级门控 ──

func isTTMLPrefix(s string) bool {
	s = strings.TrimLeft(s, " \t\r\n\uFEFF")
	return strings.HasPrefix(s, "<tt")
}

func directSnapHasTTML(snap mem.UISnapshot) bool {
	if !snap.HasLyricsInfo || snap.LyricsTTML == "" {
		return false
	}
	return snap.LyricsState == lyricsStateTTML ||
		(snap.LyricsState == lyricsStateStatic && isTTMLPrefix(snap.LyricsTTML))
}

func directSnapImmediateNoLyrics(snap mem.UISnapshot) bool {
	if !snap.HasLyricsInfo {
		return false
	}
	switch snap.LyricsState {
	case lyricsStateNoLyrics:
		return true
	case lyricsStateStatic:
		return !isTTMLPrefix(snap.LyricsTTML)
	case lyricsStateError:
		return snap.HasMetricsIDs && snap.LyricID == ""
	default:
		return false
	}
}

func (s *preciseSession) applyDirectTTML(rawTTML string, now time.Time, emitNow bool) bool {
	h := hashDoc(rawTTML)
	if h == s.docHash {
		s.lyricsErrSince = time.Time{}
		return false
	}
	lines := lyric.ParseTTML(rawTTML)
	s.knownNoLyrics = false
	s.lyricsErrSince = time.Time{}
	s.pendingDirectTTML = ""
	s.docOwnerKey = ""
	s.applyLyrics(lines, h, now, emitNow)
	return true
}

func (s *preciseSession) markDirectNoLyrics(pos float64, now time.Time) bool {
	hadLyrics := len(s.lyrics) > 0 || s.docHash != 0 || s.pureHint != ""
	s.knownNoLyrics = true
	s.needLyrics = false
	s.lyricsErrSince = time.Time{}
	s.pendingDirectTTML = ""
	s.lyrics = nil
	s.docHash = 0
	s.docOwnerKey = ""
	s.pureHint = ""
	s.lastLineIdx = -1
	s.hadPositiveLine = false
	s.lyricScanAt = time.Time{}
	s.bufferedBaseline = nil
	if hadLyrics {
		s.emitAllLyrics(pos)
		s.emitVerdict(now, pos)
		return true
	}
	if !s.verdictSent {
		s.emitVerdict(now, pos)
		return true
	}
	return false
}

func (s *preciseSession) scheduleLyricScan(now time.Time) {
	since := now.Sub(s.lyricScanSince)
	switch {
	case since < lyricRushFor:
		s.lyricScanAt = now.Add(lyricGapRush)
	case since < lyricGrace:
		s.lyricScanAt = now.Add(lyricGapFast)
	default:
		i := s.lyricLateTries
		if i >= len(preciseLyricLateSteps) {
			i = len(preciseLyricLateSteps) - 1
		}
		s.lyricLateTries++
		s.lyricScanAt = now.Add(preciseLyricLateSteps[i])
	}
}

func (s *preciseSession) candidatesWithBaseline(liveDocs []mem.TTMLDoc) []mem.TTMLDoc {
	cands := s.ttml.candidates(liveDocs, s.durSec)
	if len(s.bufferedBaseline) == 0 || !s.ttml.allowPreAttach(s.tracksBegun) {
		return cands
	}
	var seen map[uint64]struct{}
	if len(cands) > 0 {
		seen = make(map[uint64]struct{}, len(cands))
		for _, d := range cands {
			seen[hashDoc(d.Text)] = struct{}{}
		}
	}
	for h, b := range s.bufferedBaseline {
		if _, ok := seen[h]; ok {
			continue
		}
		if o, known := s.ttml.docOwner[h]; known && o != "" && o != preAttachOwner {
			continue
		}
		cands = append(cands, mem.TTMLDoc{Text: b.text, Count: b.count})
	}
	return cands
}

func (s *preciseSession) adoptPicked(lines []krc.Line, h uint64, now time.Time, emitNow bool) {
	s.ttml.recordAdopted(h, s.curLyricKey, s.durSec)
	if b, ok := s.bufferedBaseline[h]; ok {
		s.ttml.keepDoc(h, b.text, b.seenAt)
	}
	s.docOwnerKey = s.curLyricKey
	s.applyLyrics(lines, h, now, emitNow)
}

func (s *preciseSession) scanTTMLDocs(now time.Time, emitNow bool) {
	docs, err := s.src.ScanTTML()
	if err != nil {
		return
	}
	wasFirstScan := s.ttml.firstScanSeq == 0
	s.ttml.noteDocs(docs, s.curLyricKey, true, s.tracksBegun, now)
	if wasFirstScan && s.awaitingDur && len(docs) > 0 {
		if s.bufferedBaseline == nil {
			s.bufferedBaseline = make(map[uint64]bufferedBaselineDoc, min(len(docs), keptDocsMax))
		}
		for _, d := range docs {
			h := hashDoc(d.Text)
			if cur, ok := s.bufferedBaseline[h]; ok {
				if d.Count > cur.count {
					cur.count = d.Count
					s.bufferedBaseline[h] = cur
				}
				continue
			}
			if len(s.bufferedBaseline) >= keptDocsMax {
				continue
			}
			s.bufferedBaseline[h] = bufferedBaselineDoc{
				text:   d.Text,
				count:  d.Count,
				seenAt: now,
			}
		}
	}
	if !s.canPos || !s.needLyrics || s.knownNoLyrics {
		return
	}
	cands := s.candidatesWithBaseline(docs)
	lines, h, found := pickTTML(cands, s.durSec, s.ttml.docOwner, s.curLyricKey, s.ttml.allowPreAttach(s.tracksBegun))
	if !found {
		return
	}
	s.adoptPicked(lines, h, now, emitNow)
}

func (s *preciseSession) tryAdoptFromKept(now time.Time, emitNow bool) bool {
	if !s.canPos || !s.needLyrics || s.knownNoLyrics {
		return false
	}
	cands := s.candidatesWithBaseline(nil)
	if len(cands) == 0 {
		return false
	}
	lines, h, found := pickTTML(cands, s.durSec, s.ttml.docOwner, s.curLyricKey, s.ttml.allowPreAttach(s.tracksBegun))
	if !found {
		return false
	}
	s.adoptPicked(lines, h, now, emitNow)
	return true
}

func (s *preciseSession) applyLyrics(lines []krc.Line, h uint64, now time.Time, emitNow bool) {
	hadDisplayed := len(s.lyrics) > 0 || s.pureHint != ""
	applyDetailedOffset(lines, s.offsetSec)
	hint, pure := player.PureMusicHint(toLyricLines(lines, s.offsetSec), s.announcedTitle)
	if pure {
		s.pureHint = hint
		lines = nil
	} else {
		s.pureHint = ""
	}
	s.lyrics = lines
	s.docHash = h
	s.needLyrics = false
	s.bufferedBaseline = nil
	s.lastLineIdx = -1
	s.hadPositiveLine = false

	if !emitNow {
		return
	}
	latePanel := s.verdictSent
	s.emitAllLyrics(s.lastPos)
	switch {
	case len(s.lyrics) > 0:
		s.emitLyricLine(s.lastPos)
	case pure || !latePanel || hadDisplayed:
		s.emitVerdict(now, s.lastPos)
	}
	s.rum.onLyricsUpdated(now, s.docHash, s.lyrics, s.pureHint)
	if latePanel && (len(s.lyrics) > 0 || pure) {
		s.rum.emitLatePanelLyricUpdate(now)
	} else if !latePanel {
		s.tryEmitTrackRecognized()
	}
}

// ── 事件发射与状态同步 ──

func (s *preciseSession) emitNoSongStatus() {
	s.p.EmitStatusIfChanged(player.NoSongStatus(player.ReasonNoSong, i18n.T("Apple Music not playing")))
}

func (s *preciseSession) emitMetaUnavailableStatus() {
	s.p.EmitStatusIfChanged(player.ProcessStatus(true, true, appleMusicDetails(), player.Blocked{
		Reason: player.ReasonMetadataUnavailable,
		Detail: i18n.T("Cannot read the Apple Music track title"),
	}))
}

func (s *preciseSession) requestClear(reason string) {
	s.pendingClearReason = reason
	s.flushPendingClear()
}

func (s *preciseSession) flushPendingClear() {
	if s.pendingClearReason == "" {
		return
	}
	last, ok := s.p.LastStatus()
	if !ok || last.Reason != s.pendingClearReason {
		switch s.pendingClearReason {
		case player.ReasonNoSong:
			s.emitNoSongStatus()
		case player.ReasonMetadataUnavailable:
			s.emitMetaUnavailableStatus()
		}
		last, ok = s.p.LastStatus()
	}
	if ok && last.Reason == s.pendingClearReason {
		if s.p.TryEmit(player.EventClearSongData, nil) {
			s.pendingClearReason = ""
		}
	}
}

func (s *preciseSession) emitSongInfo() {
	s.p.Emit(player.EventSongInfoUpdate, &player.SongInfo{
		Name:        s.name,
		Singer:      s.artist,
		Title:       s.announcedTitle,
		CoverBase64: s.coverURI,
	})
}

func (s *preciseSession) emitAllLyrics(posSec float64) {
	p32 := float32(posSec)
	dur := float32(s.durSec)
	items := toLyricLines(s.lyrics, s.offsetSec)
	if len(s.lyrics) > 0 {
		log.Info("Lyrics loaded: %d lines; per-character: %s", len(s.lyrics), detailedFlag(s.lyrics))
	}
	s.p.Emit(player.EventAllLyrics, &player.AllLyricsData{
		Title:    s.announcedTitle,
		Duration: dur,
		Position: p32,
		Progress: player.ClampProgress(p32, dur),
		Lyrics:   items,
		Count:    len(items),
	})
}

func (s *preciseSession) emitVerdict(now time.Time, posSec float64) {
	s.verdictSent = true
	s.hadPositiveLine = false
	log.Info("Instrumental / no lyrics; word-by-word: %s", detailedFlag(s.lyrics))
	p32 := float32(posSec)
	s.p.Emit(player.EventLyricUpdate, &player.LyricUpdate{
		Index:     -1,
		Text:      s.pureHint,
		Timestamp: 0,
		Position:  p32,
		Progress:  player.ClampProgress(p32, float32(s.durSec)),
	})
	s.rum.onVerdict(now, s.docHash, s.lyrics, s.pureHint)
	s.tryEmitTrackRecognized()
}

func (s *preciseSession) emitPlayStatus() {
	status := "paused"
	if s.playing {
		status = "playing"
	}
	s.p.Emit(player.EventStatusUpdate, &player.StatusInfo{
		Status: status,
		Detail: s.announcedTitle,
	})
}

func (s *preciseSession) emitTime(evt string, posSec float64) {
	p32 := float32(posSec)
	s.p.Emit(evt, &player.PlaybackTimeInfo{
		Position: p32,
		Progress: player.ClampProgress(p32, float32(s.durSec)),
	})
}

func (s *preciseSession) emitLyricLine(posSec float64) bool {
	if !s.announced || len(s.lyrics) == 0 {
		return false
	}
	p32 := float32(posSec)
	idx, ok := nextLine(s.lyrics, player.LyricMatchTime(p32, s.offsetSec), s.lastLineIdx)
	if !ok {
		return false
	}
	s.lastLineIdx = idx
	if idx >= 0 {
		s.hadPositiveLine = true
	}
	line := s.lyrics[idx]
	s.p.Emit(player.EventLyricUpdate, player.BuildLyricUpdate(
		idx, line.Time, line.Text, line.SubText, "", line.Detailed,
		s.offsetSec, p32, float32(s.durSec),
	))
	return true
}

// emitPreFirstLineClear 在拖动或恢复播放落于首句歌词之前时发 index:-1 清旧行并刷新位置，
// 不置 verdictSent，保留 s.lyrics 供推进至首句后继续推词。
func (s *preciseSession) emitPreFirstLineClear(posSec float64) {
	s.hadPositiveLine = false
	p32 := float32(posSec)
	s.p.Emit(player.EventLyricUpdate, &player.LyricUpdate{
		Index:     -1,
		Text:      "",
		Timestamp: 0,
		Position:  p32,
		Progress:  player.ClampProgress(p32, float32(s.durSec)),
	})
}

// emitPausedLyricRefresh 在暂停确认吸收了拖动位移或暂停中拖动确认时刷新歌词行与位置，不发 EventPlaybackResume。
func (s *preciseSession) emitPausedLyricRefresh(pos float64, verdictEmittedThisTick bool) {
	s.lastLineIdx = -1
	if len(s.lyrics) > 0 {
		if !s.emitLyricLine(pos) {
			s.emitPreFirstLineClear(pos)
		}
	} else if s.verdictSent && !verdictEmittedThisTick {
		p32 := float32(pos)
		s.p.Emit(player.EventLyricUpdate, &player.LyricUpdate{
			Index:     -1,
			Text:      s.pureHint,
			Timestamp: 0,
			Position:  p32,
			Progress:  player.ClampProgress(p32, float32(s.durSec)),
		})
	}
}

func (s *preciseSession) updateRUMClockMode(canPos bool, sample mem.AgentClockSample) {
	if s.rum == nil {
		return
	}
	mode := "precise_uipos"
	switch {
	case !canPos:
		mode = "precise_radio"
	case sample.Kind == mem.AgentClockCMTimebase:
		mode = "precise_cmtimebase"
	case sample.Kind == mem.AgentClockAudioEngine:
		mode = "precise_audioengine"
	}
	s.rum.setClockMode(mode)
}

func (s *preciseSession) tryEmitTrackRecognized() {
	if !s.announced {
		return
	}
	if s.needLyrics && !s.verdictSent {
		return
	}
	// 若当前曲目有待获取封面且首次读取仍在飞，等待其落地后再结算；重试耗尽或无封面不阻塞。
	if (s.artworkURI != "" || s.artworkFallback) && !s.coverDone && s.coverFly && s.coverRetryIdx == 0 {
		return
	}
	s.rum.emitPending()
}

func extractPreciseMeta(snap mem.UISnapshot) (name, artist, album string) {
	name = strings.TrimSpace(snap.Name)
	if a := strings.TrimSpace(snap.Artist); a != "" {
		return name, a, strings.TrimSpace(snap.Album)
	}
	sub := strings.TrimSpace(snap.Subtitle)
	if sub == "" {
		return name, "", strings.TrimSpace(snap.Album)
	}
	if left, right, ok := strings.Cut(sub, " \u2014 "); ok {
		return name, strings.TrimSpace(left), strings.TrimSpace(right)
	}
	return name, sub, strings.TrimSpace(snap.Album)
}
