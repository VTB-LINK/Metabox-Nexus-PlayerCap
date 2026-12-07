package applemusic

// 本文件实现 Apple Music 精确只读模式的三档亚秒时钟与跳转/暂停微调状态机（设计 §5.1～§5.3）：
//   - 第一档 CMTimebase：连续亚毫秒时间线、播放中跳转当拍确认、三条失效解绑门禁（rate==0 超 600ms、
//     |t_tb-uiPos|>3.5s 超 1.0s、跨秒刷新相位连续 3 次越界 [-0.25s, +1.35s]）；
//   - 第二档 AudioEngine：设备采样率动态切换分段结算、暂停拆毁重建无拖动无缝续接、首次 UI 跨秒初相校准、
//     播放中本地文件拖动/循环 2 拍确认重锚、非 AudioEngine 拍强制清空旧帧锚点；
//   - 第三档 UIPos：跳变外推（上限 +1.5s）与常规播放单调防倒退守卫；
//   - 同曲 playing -> !playing 双档暂停去抖（原位暂停 350ms / 跳转位移或本地超额帧升档 900ms + 活跃帧 200ms 宽限保活至 5s 上限，冷启动/换歌 0ms 暂停）；
//   - 暂停中亚秒微调（冻结 TB >=0.05s 连续 2 拍稳定 / 无冻结 TB >=0.05s 稳定满 300ms）与未决拖动恢复。
//
// 纯逻辑、零外部副作用、零并发共享状态，所有时间均由调用方显式传入。

import (
	"math"
	"time"

	"Metabox-Nexus-PlayerCap/player/applemusic/mem"
)

const (
	preciseSeekJumpSec       = 2.0                    // 播放中跳转判定阈值（秒）
	preciseUIMaxExtrapSec    = 1.5                    // 第三档 UIPos 单次最大外推超前量（秒）
	preciseUIStepMinSec      = 0.2                    // 正常正向跨秒刷新最小步进（秒）
	preciseUIStepMaxSec      = 2.2                    // 正常正向跨秒刷新最大步进（秒）
	preciseTBRateZeroTimeout = 600 * time.Millisecond // 播放中 CMTimebase rate==0 解绑阈值（严格大于）
	preciseTBDriftThreshold  = 3.5                    // 播放中 |TBPosSec - uiPosSec| 大漂移阈值（秒）
	preciseTBDriftTimeout    = 1000 * time.Millisecond
	preciseTBPhaseMin        = -0.25 // 跨秒刷新 TBPosSec - uiPosSec 相位窗口下界（秒）
	preciseTBPhaseMax        = 1.35  // 跨秒刷新 TBPosSec - uiPosSec 相位窗口上界（秒）
	preciseTBPhaseBadMax     = 3     // 跨秒刷新连续越界触发解绑次数
	preciseAECalibThreshold  = 0.20  // AudioEngine 首次跨秒初相校准阈值（秒）
	preciseAEResumeWindow    = 500 * time.Millisecond
	precisePausedSeekMinSec  = 0.05                   // 暂停中拖动/未决拖动识别门槛（秒）
	precisePausedTBStableEps = 0.005                  // 暂停中冻结 TB 相邻两拍稳定容差（秒）
	precisePausedUIHold      = 300 * time.Millisecond // 无冻结 TB 时暂停拖动稳定时长
	precisePauseDebounce     = 350 * time.Millisecond // 原位暂停（!pauseMoved）去抖窗口
	preciseSeekPauseDebounce = 900 * time.Millisecond // 点击/拖动跳转（pauseMoved）基础去抖窗口
	preciseSeekAEBurstSec    = 0.20                   // 本地引擎跳转重充环形缓冲超额帧单次升档门槛（秒）
	preciseSeekAEAdvGrace    = 200 * time.Millisecond // pauseMoved 满 900ms 后的活跃帧保活宽限
	preciseSeekHoldMax       = 5 * time.Second        // pauseMoved 活跃帧保活硬上限（自 pauseEnteredAt 起算）
	precisePauseMoveEps      = 0.01                   // pausePending 期间滑块移动识别门槛（秒）
	preciseSeekMatchBackEps  = 0.05                   // 非 TB 2 拍跳转目标允许的微小负抖动（秒）
	preciseSeekMatchStepPad  = 1.2                    // 非 TB 2 拍跳转目标允许的正向跨秒余量（秒）
)

type preciseClockEvent uint8

const (
	pclkNone preciseClockEvent = iota
	pclkPause
	pclkResume
	pclkSeek
	pclkPausedSeek
)

func (e preciseClockEvent) String() string {
	switch e {
	case pclkNone:
		return "none"
	case pclkPause:
		return "pause"
	case pclkResume:
		return "resume"
	case pclkSeek:
		return "seek"
	case pclkPausedSeek:
		return "paused_seek"
	default:
		return "unknown"
	}
}

type preciseClockObs struct {
	Event      preciseClockEvent
	PosSec     float64
	DropTB     bool
	PauseMoved bool
}

type preciseClock struct {
	initialized  bool
	canPos       bool
	playing      bool
	durSec       float64
	estPos       float64
	lastObsPos   float64
	lastObsTime  time.Time
	lastPlayRate float64

	havePrevUI   bool
	prevUIPos    float64
	uiAnchorPos  float64
	uiAnchorTime time.Time
	uiWasCapped  bool

	lastTBAddr       uintptr
	tbRateZeroSince  time.Time
	tbDriftSince     time.Time
	tbPhaseBadCount  int
	tbDropHoldActive bool
	tbDropHoldUIPos  float64

	aeAnchorValid     bool
	lastAEAddr        uintptr
	anchorFrames      float64
	anchorSR          float64
	anchorPosSec      float64
	awaitUIStep       bool
	aeSyncUIPos       float64
	aeResumeUseFrozen bool
	aeResumeAt        time.Time
	prevAEAddr        uintptr
	prevAEFrames      float64
	prevAESR          float64
	prevAETime        time.Time

	playSeekActive bool
	playSeekTarget float64
	playSeekAt     time.Time

	frozenPosSec      float64
	frozenUIPos       float64
	frozenTBC0        float64
	hasFrozenTBC0     bool
	pausedSeeked      bool
	pausedTBCandValid bool
	pausedTBCandC0    float64
	pausedUICandValid bool
	pausedUICandPos   float64
	pausedUICandSince time.Time

	pausePending      bool
	pauseEnteredAt    time.Time
	pauseSince        time.Time
	lastPauseUIPos    float64
	pauseHoldPos      float64
	pauseMoved        bool
	pauseAudioAccSec  float64
	pauseWallAccSec   float64
	pauseAEAddr       uintptr
	pauseLastAEFrames float64
	pauseLastAEAdvAt  time.Time
}

func isFinite(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0)
}

func sanitizeDur(durSec float64) float64 {
	if !isFinite(durSec) || durSec <= 0 {
		return 0
	}
	return durSec
}

func clampPos(v, durSec float64) float64 {
	if !isFinite(v) || v < 0 {
		return 0
	}
	if isFinite(durSec) && durSec > 0 && v > durSec {
		return durSec
	}
	return v
}

func isSeekDeviation(rawPos, estPos, expectedPos float64) bool {
	lo := math.Min(estPos, expectedPos)
	hi := math.Max(estPos, expectedPos)
	return lo-rawPos >= preciseSeekJumpSec || rawPos-hi >= preciseSeekJumpSec
}

func isValidTBPlaying(s mem.AgentClockSample) bool {
	return s.Kind == mem.AgentClockCMTimebase &&
		isFinite(s.TBRate) && s.TBRate > 0 &&
		isFinite(s.TBPosSec)
}

func isValidTBFrozen(s mem.AgentClockSample) bool {
	return s.Kind == mem.AgentClockCMTimebase &&
		isFinite(s.TBRate) && s.TBRate == 0 &&
		isFinite(s.TBC0Sec)
}

func isValidAEPlaying(s mem.AgentClockSample) bool {
	return s.Kind == mem.AgentClockAudioEngine &&
		isFinite(s.AESampleRate) && s.AESampleRate > 0 &&
		isFinite(s.AEFrames) && s.AEFrames > 0
}

func isValidAEForBurst(s mem.AgentClockSample) bool {
	return s.Kind == mem.AgentClockAudioEngine &&
		s.AEAddr != 0 &&
		isFinite(s.AESampleRate) && s.AESampleRate > 0 &&
		isFinite(s.AEFrames) && s.AEFrames > 0
}

func isValidAEForAdv(s mem.AgentClockSample) bool {
	return s.Kind == mem.AgentClockAudioEngine &&
		s.AEAddr != 0 &&
		isFinite(s.AEFrames) && s.AEFrames > 0
}

func (c *preciseClock) clearPrevAE() {
	c.prevAEAddr = 0
	c.prevAEFrames = 0
	c.prevAESR = 0
	c.prevAETime = time.Time{}
}

func (c *preciseClock) recordPrevAE(sample mem.AgentClockSample, now time.Time) {
	if isValidAEForBurst(sample) {
		c.prevAEAddr = sample.AEAddr
		c.prevAEFrames = sample.AEFrames
		c.prevAESR = sample.AESampleRate
		c.prevAETime = now
		return
	}
	c.clearPrevAE()
}

// IsPlaying 返回经双档暂停去抖（350ms / 900ms + 活跃帧保活）后的对外播放态。
func (c *preciseClock) IsPlaying() bool {
	return c.playing
}

// resetTrack 在换歌或首曲初始化时重置整套时钟状态，返回夹在 [0, durSec] 的初始位置（不可定位流恒返回 0）。
func (c *preciseClock) resetTrack(playing, canPos bool, uiPosSec, durSec float64, sample mem.AgentClockSample, now time.Time) float64 {
	dur := sanitizeDur(durSec)
	if !canPos || dur <= 0 {
		*c = preciseClock{
			initialized: true,
			canPos:      false,
			playing:     playing,
		}
		return 0
	}

	uiPos := clampPos(uiPosSec, dur)
	*c = preciseClock{
		initialized:  true,
		canPos:       true,
		playing:      playing,
		durSec:       dur,
		lastObsTime:  now,
		havePrevUI:   true,
		prevUIPos:    uiPos,
		uiAnchorPos:  uiPos,
		uiAnchorTime: now,
		aeSyncUIPos:  uiPos,
	}
	c.recordPrevAE(sample, now)

	if playing {
		switch {
		case isValidTBPlaying(sample):
			c.lastTBAddr = sample.TBAddr
			if math.Abs(sample.TBPosSec-uiPos) > preciseTBDriftThreshold {
				c.tbDriftSince = now
			}
			c.estPos = clampPos(sample.TBPosSec, dur)
			c.setObsBaseline(c.estPos, now, sample.TBRate)
		case isValidTBFrozen(sample):
			c.lastTBAddr = sample.TBAddr
			c.tbRateZeroSince = now
			c.estPos = uiPos
			c.setObsBaseline(c.estPos, now, 0)
		case isValidAEPlaying(sample):
			c.aeAnchorValid = true
			c.lastAEAddr = sample.AEAddr
			c.anchorFrames = sample.AEFrames
			c.anchorSR = sample.AESampleRate
			c.anchorPosSec = uiPos
			c.awaitUIStep = true
			c.estPos = uiPos
			c.setObsBaseline(c.estPos, now, 1.0)
		default:
			c.estPos = uiPos
			c.setObsBaseline(c.estPos, now, 1.0)
		}
		return c.estPos
	}

	if isValidTBFrozen(sample) {
		c.lastTBAddr = sample.TBAddr
		c.frozenPosSec = clampPos(sample.TBC0Sec, dur)
		c.frozenTBC0 = sample.TBC0Sec
		c.hasFrozenTBC0 = true
	} else {
		c.frozenPosSec = uiPos
	}
	c.frozenUIPos = uiPos
	c.estPos = c.frozenPosSec
	c.setObsBaseline(c.estPos, now, 0)
	return c.estPos
}

// observe 推进一拍时钟观测，返回本拍事件、夹在 [0, durSec] 的精确位置及 CMTimebase 解绑信号。
func (c *preciseClock) observe(playing, canPos bool, uiPosSec, durSec float64, sample mem.AgentClockSample, now time.Time) preciseClockObs {
	if !c.initialized {
		pos := c.resetTrack(playing, canPos, uiPosSec, durSec, sample, now)
		return preciseClockObs{Event: pclkNone, PosSec: pos}
	}

	dur := sanitizeDur(durSec)
	if !canPos || dur <= 0 {
		wasPlaying := c.playing
		*c = preciseClock{
			initialized: true,
			canPos:      false,
			playing:     playing,
		}
		switch {
		case !wasPlaying && playing:
			return preciseClockObs{Event: pclkResume, PosSec: 0}
		case wasPlaying && !playing:
			return preciseClockObs{Event: pclkPause, PosSec: 0}
		default:
			return preciseClockObs{Event: pclkNone, PosSec: 0}
		}
	}

	if !c.canPos {
		wasPlaying := c.playing
		pos := c.resetTrack(playing, true, uiPosSec, dur, sample, now)
		switch {
		case !wasPlaying && playing:
			return preciseClockObs{Event: pclkResume, PosSec: pos}
		case wasPlaying && !playing:
			return preciseClockObs{Event: pclkPause, PosSec: pos}
		default:
			return preciseClockObs{Event: pclkNone, PosSec: pos}
		}
	}

	uiPos := clampPos(uiPosSec, dur)
	c.durSec = dur

	uiDelta := uiPos - c.prevUIPos
	uiStepped := uiDelta >= preciseUIStepMinSec && uiDelta <= preciseUIStepMaxSec
	prevUIPos := c.prevUIPos
	defer func() {
		c.prevUIPos = uiPos
		c.havePrevUI = true
	}()

	switch {
	case c.playing && !playing:
		return c.observePausePending(uiPos, prevUIPos, dur, sample, now)
	case !c.playing && !playing:
		return c.observePaused(uiPos, dur, sample, now)
	case !c.playing && playing:
		c.playing = true
		return c.enterResume(uiPos, dur, sample, now)
	default:
		if c.pausePending {
			c.resumeFromPausePending(uiPos, dur, now)
		}
		return c.observePlaying(uiPos, dur, uiStepped, sample, now)
	}
}

func (c *preciseClock) setObsBaseline(pos float64, now time.Time, rate float64) {
	c.lastObsPos = pos
	c.lastObsTime = now
	c.lastPlayRate = rate
	c.uiWasCapped = false
}

func (c *preciseClock) isPlaySeek(pos, expectedPos float64) bool {
	if c.uiWasCapped {
		return isSeekDeviation(pos, c.estPos, expectedPos)
	}
	return math.Abs(pos-expectedPos) >= preciseSeekJumpSec
}

func (c *preciseClock) clearTBTrack() {
	c.lastTBAddr = 0
	c.tbRateZeroSince = time.Time{}
	c.tbDriftSince = time.Time{}
	c.tbPhaseBadCount = 0
}

func (c *preciseClock) trackTBAddr(addr uintptr) {
	if addr == 0 {
		return
	}
	if c.lastTBAddr != 0 && c.lastTBAddr != addr {
		c.tbRateZeroSince = time.Time{}
		c.tbDriftSince = time.Time{}
		c.tbPhaseBadCount = 0
	}
	c.lastTBAddr = addr
}

func isNormalUICatchup(uiPos, prevPos, refPos float64) bool {
	delta := uiPos - prevPos
	return delta >= preciseUIStepMinSec &&
		delta < preciseSeekJumpSec &&
		uiPos >= refPos-preciseTBPhaseMax &&
		uiPos <= refPos+precisePausedSeekMinSec
}

func (c *preciseClock) clearPausePending() {
	c.pausePending = false
	c.pauseEnteredAt = time.Time{}
	c.pauseSince = time.Time{}
	c.lastPauseUIPos = 0
	c.pauseHoldPos = 0
	c.pauseMoved = false
	c.pauseAudioAccSec = 0
	c.pauseWallAccSec = 0
	c.pauseAEAddr = 0
	c.pauseLastAEFrames = 0
	c.pauseLastAEAdvAt = time.Time{}
}

func (c *preciseClock) resumeFromPausePending(uiPos, dur float64, now time.Time) {
	holdPos := clampPos(c.pauseHoldPos, dur)
	resumeMoved := math.Abs(uiPos-c.lastPauseUIPos) >= precisePauseMoveEps &&
		!isNormalUICatchup(uiPos, c.lastPauseUIPos, holdPos)
	moved := c.pauseMoved || resumeMoved
	c.clearPausePending()

	if !moved {
		c.frozenPosSec = holdPos
		c.frozenUIPos = uiPos
		c.aeResumeUseFrozen = true
		c.aeResumeAt = now
		c.aeSyncUIPos = uiPos
		c.estPos = holdPos
		return
	}
	c.aeResumeUseFrozen = false
	c.aeSyncUIPos = -1
}

func (c *preciseClock) observePausePending(uiPos, prevUIPos, dur float64, sample mem.AgentClockSample, now time.Time) preciseClockObs {
	c.clearTBTrack()
	c.tbDropHoldActive = false
	c.aeAnchorValid = false
	c.awaitUIStep = false
	c.aeResumeUseFrozen = false
	c.playSeekActive = false

	if !c.pausePending {
		c.pausePending = true
		c.pauseEnteredAt = now
		c.pauseSince = now
		c.lastPauseUIPos = uiPos
		c.pauseHoldPos = clampPos(c.estPos, dur)
		c.pauseAudioAccSec = 0
		c.pauseWallAccSec = 0
		c.pauseMoved = false
		c.pauseAEAddr = 0
		c.pauseLastAEFrames = 0
		c.pauseLastAEAdvAt = time.Time{}

		if isValidAEForAdv(sample) {
			c.pauseAEAddr = sample.AEAddr
			c.pauseLastAEFrames = sample.AEFrames
			if c.prevAEAddr == sample.AEAddr && sample.AEFrames > c.prevAEFrames {
				c.pauseLastAEAdvAt = now
			}
		}
		if isValidAEForBurst(sample) {
			if c.prevAEAddr == sample.AEAddr && sample.AEFrames >= c.prevAEFrames && c.prevAESR > 0 && !c.prevAETime.IsZero() {
				dt := now.Sub(c.prevAETime).Seconds()
				if dt < 0 {
					dt = 0
				}
				c.pauseAudioAccSec += (sample.AEFrames - c.prevAEFrames) / c.prevAESR
				c.pauseWallAccSec += dt
			}
			c.recordPrevAE(sample, now)
		} else {
			c.clearPrevAE()
		}

		uiMoved := c.havePrevUI && math.Abs(uiPos-prevUIPos) >= precisePauseMoveEps && !isNormalUICatchup(uiPos, prevUIPos, c.estPos)
		aeBurst := c.pauseAudioAccSec-c.pauseWallAccSec >= preciseSeekAEBurstSec
		c.pauseMoved = uiMoved || aeBurst
	} else {
		if isValidAEForBurst(sample) {
			if c.prevAEAddr == sample.AEAddr && sample.AEFrames >= c.prevAEFrames && c.prevAESR > 0 && !c.prevAETime.IsZero() {
				dt := now.Sub(c.prevAETime).Seconds()
				if dt < 0 {
					dt = 0
				}
				c.pauseAudioAccSec += (sample.AEFrames - c.prevAEFrames) / c.prevAESR
				c.pauseWallAccSec += dt
			} else {
				c.pauseAudioAccSec = 0
				c.pauseWallAccSec = 0
			}
			c.recordPrevAE(sample, now)
		} else {
			c.pauseAudioAccSec = 0
			c.pauseWallAccSec = 0
			c.clearPrevAE()
		}

		if math.Abs(uiPos-c.lastPauseUIPos) >= precisePauseMoveEps {
			if c.pauseMoved || !isNormalUICatchup(uiPos, c.lastPauseUIPos, c.pauseHoldPos) {
				c.pauseMoved = true
				c.pauseSince = now
			}
			c.lastPauseUIPos = uiPos
		}
		if now.Before(c.pauseSince) {
			c.pauseSince = now
		}
		if now.Before(c.pauseEnteredAt) {
			c.pauseEnteredAt = now
		}
		if !c.pauseMoved && (c.pauseAudioAccSec-c.pauseWallAccSec) >= preciseSeekAEBurstSec {
			c.pauseMoved = true
			c.pauseSince = now
		}

		if isValidAEForAdv(sample) {
			if c.pauseAEAddr == 0 || sample.AEAddr != c.pauseAEAddr || sample.AEFrames < c.pauseLastAEFrames {
				c.pauseAEAddr = sample.AEAddr
				c.pauseLastAEFrames = sample.AEFrames
				c.pauseLastAEAdvAt = time.Time{}
			} else if sample.AEFrames > c.pauseLastAEFrames {
				c.pauseLastAEFrames = sample.AEFrames
				c.pauseLastAEAdvAt = now
			}
		} else {
			c.pauseAEAddr = 0
			c.pauseLastAEFrames = 0
			c.pauseLastAEAdvAt = time.Time{}
		}
	}

	confirmPause := false
	if !c.pauseMoved {
		confirmPause = now.Sub(c.pauseSince) >= precisePauseDebounce
	} else if now.Sub(c.pauseEnteredAt) >= preciseSeekHoldMax {
		confirmPause = true
	} else if now.Sub(c.pauseSince) >= preciseSeekPauseDebounce {
		aeActiveHold := !c.pauseLastAEAdvAt.IsZero() &&
			!now.Before(c.pauseLastAEAdvAt) &&
			now.Sub(c.pauseLastAEAdvAt) <= preciseSeekAEAdvGrace
		confirmPause = !aeActiveHold
	}
	if confirmPause {
		holdPos := c.pauseHoldPos
		moved := c.pauseMoved
		c.clearPausePending()
		c.clearPrevAE()
		c.playing = false
		return c.enterPause(uiPos, dur, holdPos, moved, sample, now)
	}

	c.estPos = clampPos(c.pauseHoldPos, dur)
	c.uiAnchorPos = uiPos
	c.uiAnchorTime = now
	c.setObsBaseline(c.estPos, now, 0)
	return preciseClockObs{Event: pclkNone, PosSec: c.estPos}
}

func (c *preciseClock) enterPause(uiPos, dur, holdPos float64, moved bool, sample mem.AgentClockSample, now time.Time) preciseClockObs {
	c.clearTBTrack()
	c.clearPrevAE()
	c.tbDropHoldActive = false
	c.aeAnchorValid = false
	c.awaitUIStep = false
	c.aeResumeUseFrozen = false
	c.playSeekActive = false
	c.pausedTBCandValid = false
	c.pausedUICandValid = false

	if moved {
		c.frozenPosSec = uiPos
	} else {
		c.frozenPosSec = clampPos(holdPos, dur)
	}
	if isValidTBFrozen(sample) {
		c.lastTBAddr = sample.TBAddr
		c.frozenTBC0 = sample.TBC0Sec
		c.hasFrozenTBC0 = true
	} else {
		c.hasFrozenTBC0 = false
	}
	c.frozenUIPos = uiPos
	c.pausedSeeked = moved
	c.estPos = c.frozenPosSec
	c.uiAnchorPos = uiPos
	c.uiAnchorTime = now
	c.aeSyncUIPos = uiPos
	c.setObsBaseline(c.estPos, now, 0)
	return preciseClockObs{Event: pclkPause, PosSec: c.estPos, PauseMoved: moved}
}

func (c *preciseClock) observePaused(uiPos, dur float64, sample mem.AgentClockSample, now time.Time) preciseClockObs {
	c.clearPrevAE()
	c.tbDropHoldActive = false
	c.aeAnchorValid = false
	c.uiAnchorPos = uiPos
	c.uiAnchorTime = now
	c.aeSyncUIPos = uiPos
	c.estPos = clampPos(c.frozenPosSec, dur)
	defer func() { c.setObsBaseline(c.estPos, now, 0) }()

	if isValidTBFrozen(sample) {
		c.pausedUICandValid = false
		baseC0 := c.frozenTBC0
		if !c.hasFrozenTBC0 {
			baseC0 = c.frozenPosSec
		}
		if math.Abs(sample.TBC0Sec-baseC0) < precisePausedSeekMinSec {
			if !c.hasFrozenTBC0 {
				c.frozenTBC0 = sample.TBC0Sec
				c.hasFrozenTBC0 = true
			}
			c.pausedTBCandValid = false
			return preciseClockObs{Event: pclkNone, PosSec: c.estPos}
		}
		if c.pausedTBCandValid && math.Abs(sample.TBC0Sec-c.pausedTBCandC0) < precisePausedTBStableEps {
			c.frozenPosSec = clampPos(sample.TBC0Sec, dur)
			c.frozenTBC0 = sample.TBC0Sec
			c.hasFrozenTBC0 = true
			c.frozenUIPos = uiPos
			c.estPos = c.frozenPosSec
			c.pausedSeeked = true
			c.pausedTBCandValid = false
			return preciseClockObs{Event: pclkPausedSeek, PosSec: c.estPos}
		}
		c.pausedTBCandValid = true
		c.pausedTBCandC0 = sample.TBC0Sec
		return preciseClockObs{Event: pclkNone, PosSec: c.estPos}
	}

	c.pausedTBCandValid = false
	if math.Abs(uiPos-c.frozenUIPos) < precisePausedSeekMinSec {
		c.pausedUICandValid = false
		return preciseClockObs{Event: pclkNone, PosSec: c.estPos}
	}
	if !c.pausedUICandValid || math.Abs(uiPos-c.pausedUICandPos) >= precisePausedTBStableEps {
		c.pausedUICandValid = true
		c.pausedUICandPos = uiPos
		c.pausedUICandSince = now
		return preciseClockObs{Event: pclkNone, PosSec: c.estPos}
	}
	if now.Before(c.pausedUICandSince) {
		c.pausedUICandSince = now
	}
	if now.Sub(c.pausedUICandSince) >= precisePausedUIHold {
		c.frozenPosSec = clampPos(uiPos, dur)
		c.frozenUIPos = uiPos
		c.estPos = c.frozenPosSec
		c.pausedSeeked = true
		c.pausedUICandValid = false
		return preciseClockObs{Event: pclkPausedSeek, PosSec: c.estPos}
	}
	return preciseClockObs{Event: pclkNone, PosSec: c.estPos}
}

func (c *preciseClock) enterResume(uiPos, dur float64, sample mem.AgentClockSample, now time.Time) preciseClockObs {
	c.clearTBTrack()
	c.tbDropHoldActive = false
	c.playSeekActive = false
	c.pausedTBCandValid = false
	c.pausedUICandValid = false

	unconfirmedUISeek := math.Abs(uiPos-c.frozenUIPos) >= precisePausedSeekMinSec
	useFrozen := !c.pausedSeeked && !unconfirmedUISeek
	c.pausedSeeked = false
	c.aeResumeUseFrozen = false
	c.uiAnchorPos = uiPos
	c.uiAnchorTime = now
	c.aeSyncUIPos = uiPos

	switch {
	case isValidTBPlaying(sample):
		c.aeAnchorValid = false
		c.awaitUIStep = false
		c.trackTBAddr(sample.TBAddr)
		if math.Abs(sample.TBPosSec-uiPos) > preciseTBDriftThreshold {
			c.tbDriftSince = now
		}
		c.estPos = clampPos(sample.TBPosSec, dur)
		c.setObsBaseline(c.estPos, now, sample.TBRate)
	case isValidTBFrozen(sample):
		c.aeAnchorValid = false
		c.awaitUIStep = false
		c.trackTBAddr(sample.TBAddr)
		c.tbRateZeroSince = now
		switch {
		case c.hasFrozenTBC0 && math.Abs(sample.TBC0Sec-c.frozenTBC0) >= precisePausedSeekMinSec:
			c.estPos = clampPos(sample.TBC0Sec, dur)
		case unconfirmedUISeek:
			c.estPos = uiPos
		default:
			c.estPos = clampPos(c.frozenPosSec, dur)
		}
		c.setObsBaseline(c.estPos, now, 0)
	case isValidAEPlaying(sample):
		c.lastAEAddr = sample.AEAddr
		c.anchorFrames = sample.AEFrames
		c.anchorSR = sample.AESampleRate
		c.aeAnchorValid = true
		if useFrozen {
			c.anchorPosSec = clampPos(c.frozenPosSec, dur)
			c.awaitUIStep = false
		} else {
			c.anchorPosSec = uiPos
			c.awaitUIStep = true
		}
		c.estPos = clampPos(c.anchorPosSec, dur)
		c.setObsBaseline(c.estPos, now, 1.0)
	default:
		c.aeAnchorValid = false
		if unconfirmedUISeek {
			c.estPos = uiPos
			c.awaitUIStep = true
		} else {
			c.estPos = clampPos(c.frozenPosSec, dur)
			c.awaitUIStep = false
			if useFrozen {
				c.aeResumeUseFrozen = true
				c.aeResumeAt = now
			}
		}
		c.setObsBaseline(c.estPos, now, 1.0)
	}
	c.recordPrevAE(sample, now)
	return preciseClockObs{Event: pclkResume, PosSec: c.estPos}
}

func (c *preciseClock) dropTBToUI(uiPos, uiExtrap, dur float64, now time.Time) preciseClockObs {
	c.clearTBTrack()
	c.playSeekActive = false
	c.tbDropHoldActive = true
	c.tbDropHoldUIPos = uiPos
	c.aeSyncUIPos = uiPos
	obs := c.applyMonotonic(uiExtrap, dur)
	c.setObsBaseline(c.estPos, now, 1.0)
	obs.DropTB = true
	return obs
}

func (c *preciseClock) observePlaying(uiPos, dur float64, uiStepped bool, sample mem.AgentClockSample, now time.Time) preciseClockObs {
	defer c.recordPrevAE(sample, now)
	dtObs := 0.0
	if !c.lastObsTime.IsZero() {
		if d := now.Sub(c.lastObsTime).Seconds(); d > 0 {
			dtObs = d
		}
	}
	rate := c.lastPlayRate
	if !isFinite(rate) || rate < 0 {
		rate = 0
	}
	expectedPos := clampPos(c.lastObsPos+dtObs*rate, dur)

	if c.uiAnchorTime.IsZero() || uiPos != c.uiAnchorPos {
		c.uiAnchorPos = uiPos
		c.uiAnchorTime = now
	}
	dtUI := now.Sub(c.uiAnchorTime).Seconds()
	uiCapped := false
	if dtUI < 0 {
		dtUI = 0
	} else if dtUI >= preciseUIMaxExtrapSec {
		dtUI = preciseUIMaxExtrapSec
		uiCapped = true
	}
	uiExtrap := clampPos(c.uiAnchorPos+dtUI, dur)

	// 第一档：CMTimebase
	if isValidTBPlaying(sample) || isValidTBFrozen(sample) {
		c.aeAnchorValid = false
		c.awaitUIStep = false
		c.aeResumeUseFrozen = false
		c.trackTBAddr(sample.TBAddr)

		if sample.TBRate == 0 {
			c.tbDriftSince = time.Time{}
			c.tbPhaseBadCount = 0
			if c.tbRateZeroSince.IsZero() || now.Before(c.tbRateZeroSince) {
				c.tbRateZeroSince = now
			}
			if now.Sub(c.tbRateZeroSince) > preciseTBRateZeroTimeout {
				return c.dropTBToUI(uiPos, uiExtrap, dur, now)
			}
			c.tbDropHoldActive = false
			c.playSeekActive = false
			c.estPos = clampPos(c.estPos, dur)
			c.setObsBaseline(c.estPos, now, 0)
			return preciseClockObs{Event: pclkNone, PosSec: c.estPos}
		}

		c.tbRateZeroSince = time.Time{}
		if math.Abs(sample.TBPosSec-uiPos) > preciseTBDriftThreshold {
			if c.tbDriftSince.IsZero() || now.Before(c.tbDriftSince) {
				c.tbDriftSince = now
			}
			if now.Sub(c.tbDriftSince) > preciseTBDriftTimeout {
				return c.dropTBToUI(uiPos, uiExtrap, dur, now)
			}
		} else {
			c.tbDriftSince = time.Time{}
		}

		if uiStepped {
			phase := sample.TBPosSec - uiPos
			if phase < preciseTBPhaseMin || phase > preciseTBPhaseMax {
				c.tbPhaseBadCount++
				if c.tbPhaseBadCount >= preciseTBPhaseBadMax {
					return c.dropTBToUI(uiPos, uiExtrap, dur, now)
				}
			} else {
				c.tbPhaseBadCount = 0
			}
		}

		c.tbDropHoldActive = false
		c.playSeekActive = false
		c.aeSyncUIPos = uiPos
		rawPos := clampPos(sample.TBPosSec, dur)
		if c.isPlaySeek(rawPos, expectedPos) {
			c.estPos = rawPos
			c.setObsBaseline(c.estPos, now, sample.TBRate)
			return preciseClockObs{Event: pclkSeek, PosSec: c.estPos}
		}
		obs := c.applyMonotonic(rawPos, dur)
		c.setObsBaseline(c.estPos, now, sample.TBRate)
		return obs
	}

	c.clearTBTrack()

	inFrozenResumeWin := c.aeResumeUseFrozen && !c.aeAnchorValid && !c.playSeekActive &&
		!c.aeResumeAt.IsZero() && !now.Before(c.aeResumeAt) &&
		now.Sub(c.aeResumeAt) <= preciseAEResumeWindow
	frozenRef := math.Max(c.frozenPosSec, c.estPos)
	uiDeltaFromFrozen := uiPos - c.frozenUIPos
	frozenUIMatch := c.aeSyncUIPos-uiPos < precisePausedSeekMinSec &&
		(math.Abs(uiDeltaFromFrozen) < precisePausedSeekMinSec ||
			(uiDeltaFromFrozen >= preciseUIStepMinSec && uiDeltaFromFrozen < preciseSeekJumpSec &&
				uiPos <= frozenRef+precisePausedSeekMinSec))
	if inFrozenResumeWin {
		if frozenUIMatch {
			c.aeSyncUIPos = uiPos
		} else {
			c.aeResumeUseFrozen = false
		}
	}

	// 第二档：AudioEngine
	if isValidAEPlaying(sample) {
		c.tbDropHoldActive = false
		uiJump := c.isPlaySeek(uiPos, expectedPos) &&
			(c.playSeekActive || uiPos != c.aeSyncUIPos ||
				(c.aeAnchorValid && (sample.AEAddr != c.lastAEAddr || sample.AEFrames < c.anchorFrames)))
		if uiJump {
			if c.confirmPlaySeek(uiPos, now) {
				c.lastAEAddr = sample.AEAddr
				c.anchorFrames = sample.AEFrames
				c.anchorSR = sample.AESampleRate
				c.anchorPosSec = uiPos
				c.aeAnchorValid = true
				c.awaitUIStep = true
				c.aeResumeUseFrozen = false
				c.aeSyncUIPos = uiPos
				c.uiAnchorPos = uiPos
				c.uiAnchorTime = now
				c.estPos = uiPos
				c.setObsBaseline(c.estPos, now, 1.0)
				return preciseClockObs{Event: pclkSeek, PosSec: c.estPos}
			}
			if c.aeAnchorValid && sample.AEAddr == c.lastAEAddr && sample.AEFrames >= c.anchorFrames && sample.AESampleRate == c.anchorSR {
				tAE := c.anchorPosSec + (sample.AEFrames-c.anchorFrames)/c.anchorSR
				obs := c.applyMonotonic(clampPos(tAE, dur), dur)
				c.setObsBaseline(c.estPos, now, 1.0)
				return obs
			}
			c.estPos = clampPos(c.estPos, dur)
			return preciseClockObs{Event: pclkNone, PosSec: c.estPos}
		}

		anchoredNow := false
		if !c.aeAnchorValid || sample.AEAddr != c.lastAEAddr || sample.AEFrames < c.anchorFrames {
			canUseFrozen := inFrozenResumeWin && frozenUIMatch
			c.lastAEAddr = sample.AEAddr
			c.anchorFrames = sample.AEFrames
			c.anchorSR = sample.AESampleRate
			c.aeAnchorValid = true
			c.aeResumeUseFrozen = false
			if canUseFrozen {
				c.anchorPosSec = clampPos(math.Max(c.frozenPosSec, c.estPos), dur)
				c.awaitUIStep = false
			} else {
				c.anchorPosSec = uiPos
				c.awaitUIStep = true
			}
			anchoredNow = true
		} else if sample.AESampleRate != c.anchorSR {
			settled := c.anchorPosSec + (sample.AEFrames-c.anchorFrames)/c.anchorSR
			c.anchorPosSec = settled
			c.anchorFrames = sample.AEFrames
			c.anchorSR = sample.AESampleRate
		}

		tAE := c.anchorPosSec + (sample.AEFrames-c.anchorFrames)/c.anchorSR
		if !anchoredNow && c.awaitUIStep && uiStepped {
			if math.Abs(tAE-uiPos) > preciseAECalibThreshold {
				c.anchorFrames = sample.AEFrames
				c.anchorPosSec = uiPos
				c.anchorSR = sample.AESampleRate
				tAE = uiPos
			}
			c.awaitUIStep = false
		}

		rawPos := clampPos(tAE, dur)
		if math.Abs(uiPos-rawPos) < preciseSeekJumpSec {
			c.aeSyncUIPos = uiPos
		}
		if c.isPlaySeek(rawPos, expectedPos) {
			if c.confirmPlaySeek(rawPos, now) {
				c.estPos = rawPos
				c.setObsBaseline(c.estPos, now, 1.0)
				return preciseClockObs{Event: pclkSeek, PosSec: c.estPos}
			}
			c.estPos = clampPos(c.estPos, dur)
			return preciseClockObs{Event: pclkNone, PosSec: c.estPos}
		}
		c.playSeekActive = false
		obs := c.applyMonotonic(rawPos, dur)
		c.setObsBaseline(c.estPos, now, 1.0)
		return obs
	}

	// 第三档：UIPos 外推（任何非 AgentClockAudioEngine 采样拍强制清空旧 AE 帧锚点）
	c.aeAnchorValid = false
	if c.tbDropHoldActive {
		if uiPos == c.tbDropHoldUIPos {
			c.playSeekActive = false
			c.aeSyncUIPos = uiPos
			c.uiWasCapped = true
			return c.applyMonotonic(uiExtrap, dur)
		}
		c.tbDropHoldActive = false
	}
	return c.applyFallbackUI(uiPos, uiExtrap, expectedPos, dur, uiCapped, now)
}

func (c *preciseClock) confirmPlaySeek(target float64, now time.Time) bool {
	if c.playSeekActive {
		dt := now.Sub(c.playSeekAt).Seconds()
		if dt < 0 {
			dt = 0
		}
		d := target - c.playSeekTarget
		if d >= -preciseSeekMatchBackEps && d <= dt+preciseSeekMatchStepPad {
			c.playSeekActive = false
			return true
		}
	}
	c.playSeekActive = true
	c.playSeekTarget = target
	c.playSeekAt = now
	return false
}

func (c *preciseClock) applyFallbackUI(uiPos, rawPos, expectedPos, dur float64, uiCapped bool, now time.Time) preciseClockObs {
	if c.isPlaySeek(rawPos, expectedPos) && (c.playSeekActive || uiPos != c.aeSyncUIPos) {
		if c.confirmPlaySeek(rawPos, now) {
			c.estPos = rawPos
			c.aeSyncUIPos = uiPos
			c.aeAnchorValid = false
			c.aeResumeUseFrozen = false
			c.awaitUIStep = false
			c.setObsBaseline(c.estPos, now, 1.0)
			return preciseClockObs{Event: pclkSeek, PosSec: c.estPos}
		}
		c.estPos = clampPos(c.estPos, dur)
		return preciseClockObs{Event: pclkNone, PosSec: c.estPos}
	}
	c.playSeekActive = false
	c.aeSyncUIPos = uiPos
	obs := c.applyMonotonic(rawPos, dur)
	if !uiCapped {
		c.setObsBaseline(c.estPos, now, 1.0)
	} else {
		c.uiWasCapped = true
	}
	return obs
}

func (c *preciseClock) applyMonotonic(rawPos, dur float64) preciseClockObs {
	if rawPos > c.estPos {
		c.estPos = rawPos
	}
	c.estPos = clampPos(c.estPos, dur)
	return preciseClockObs{Event: pclkNone, PosSec: c.estPos}
}
