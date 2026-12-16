package coolradio

import (
	"errors"
	"time"

	"Metabox-Nexus-PlayerCap/player/coolradio/cdp"
	"Metabox-Nexus-PlayerCap/player/coolradio/watchdog"
)

// 重启后续播（设计 3.7.3）：重启前在播、重启已确认、连上的是令牌所指的宿主时，页面就绪后替主播点一次播放。
// 这是对 COOL Radio 唯一的写操作，只在本程序自己重启了 COOL Radio 之后恢复重启前的播放状态；没有接口、命令行参数
// 或配置能触发它，不属于 #147 的反向控制。

const (
	// resumeReadyWait 是从端口通起等页面就绪的上限，过了即作废。
	resumeReadyWait = 30 * time.Second
	// resumeVerifyWait 是点击之后等页面进入 loading 或 playing 的上限。
	resumeVerifyWait = 2 * time.Second
)

// 续播用到的 watchdog 接口与时钟；离线测试替换它们。生产恒为下面的实现。
var (
	pendingResume    = watchdog.PendingResume
	recheckForResume = watchdog.RecheckForResume
	endResume        = watchdog.EndResume
	now              = time.Now
)

type resumeStage int

const (
	resumeNone      resumeStage = iota
	resumeWaiting               // 等页面就绪且已选台
	resumeVerifying             // 已点击，等页面进入 loading 或 playing
)

type resumeState struct {
	stage resumeStage
	until time.Time // 本阶段的期限
}

// startResume 在会话开始时按连接之前见到的实例定下是否续播。
func (s *session) startResume(ready watchdog.Ready) {
	s.ready = ready
	if portUpAt, ok := pendingResume(ready); ok {
		s.resume = resumeState{stage: resumeWaiting, until: portUpAt.Add(resumeReadyWait)}
	}
}

// resumeStep 在每拍判定之后推进续播；返回错误即连接已不可用、会话结束。
func (s *session) resumeStep(v verdict) error {
	t := now()
	switch s.resume.stage {
	case resumeWaiting:
		if !t.Before(s.resume.until) {
			s.resume.stage = resumeNone
			endResume()
			log.Warn("COOL Radio page was not ready; playback was not resumed")
			return nil
		}
		if (v.kind != vItem && v.kind != vNoItem) || !v.radio {
			return nil
		}
		s.resume.stage = resumeNone
		// 先复核：宿主仍为令牌所指、浏览器进程与连接之前见到的是同一个，连接就在它上面。
		if !recheckForResume(s.ctx, s.ready) {
			return nil
		}
		endResume() // 至多一次：求值之后无论返回什么都不再点，此后的会话重来、重连都不再点
		res, err := s.src.Evaluate(s.ctx, cdp.ResumeExpression, true)
		if err != nil && !errors.Is(err, cdp.ErrEvalFailed) {
			return err
		}
		if err != nil {
			res = "error"
		}
		switch res {
		case "clicked":
			s.resume = resumeState{stage: resumeVerifying, until: t.Add(resumeVerifyWait)}
		case "state":
			log.Detail("COOL Radio was already started; playback was not clicked")
		default:
			log.Warn("COOL Radio playback was not resumed (the page returned %.16q)", res)
		}
	case resumeVerifying:
		switch {
		case v.state == "playing" || v.state == "loading":
			s.resume.stage = resumeNone
			log.Success("Resumed COOL Radio playback")
		case v.state == "error" || !t.Before(s.resume.until):
			s.resume.stage = resumeNone
			log.Warn("Resuming COOL Radio playback did not take effect")
		}
	}
	return nil
}
