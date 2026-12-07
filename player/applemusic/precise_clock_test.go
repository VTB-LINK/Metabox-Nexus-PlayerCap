package applemusic

// 本文件只测 preciseClock：Apple Music 精确只读模式的三档亚秒时钟与跳转/暂停微调状态机（设计 §5.1～§5.3）。

import (
	"math"
	"testing"

	"Metabox-Nexus-PlayerCap/player/applemusic/mem"
)

func pclkNear(a, b, tol float64) bool {
	return math.Abs(a-b) <= tol
}

// 流媒体 CMTimebase 50ms 步进连续亚毫秒推进、暂停满 350ms 冻结于 pauseHoldPos（以冻结 c0 为拖动基准）、恢复无缝续接并发 pclkResume；
// 同时覆盖进入暂停瞬间 rate 尚未归零时保持进入暂停时刻的 frozenPosSec，待首次 rate==0 且差 < 0.05s 补录 frozenTBC0 不误报拖动。
func TestPreciseClockCMTimebaseContinuousAndFreeze(t *testing.T) {
	var c preciseClock
	tb := func(rate, c0, pos float64) mem.AgentClockSample {
		return mem.AgentClockSample{
			Kind:     mem.AgentClockCMTimebase,
			TBAddr:   0x1000,
			TBRate:   rate,
			TBC0Sec:  c0,
			TBPosSec: pos,
		}
	}

	initPos := c.resetTrack(true, true, 0, 240, tb(1.0, 0.05, 0.05), atMs(0))
	if !pclkNear(initPos, 0.05, 1e-6) {
		t.Fatalf("resetTrack initPos=%.6f, want 0.05", initPos)
	}

	// 50ms 步进连续推进至 10.20s
	for step := 1; step <= 203; step++ {
		ms := step * 50
		pos := 0.05 + float64(ms)/1000.0
		ui := math.Floor(pos)
		obs := c.observe(true, true, ui, 240, tb(1.0, 0.05, pos), atMs(ms))
		if obs.Event != pclkNone || obs.DropTB {
			t.Fatalf("%dms：连续播放不应有事件或 DropTB，got %+v", ms, obs)
		}
		if !pclkNear(obs.PosSec, pos, 1e-6) {
			t.Fatalf("%dms：PosSec=%.6f, want %.6f", ms, obs.PosSec, pos)
		}
	}

	// 进入暂停且 rate 已归零，先经 350ms 去抖窗口，满 350ms 后按设计 §4.2 无位移取 pauseHoldPos=10.20，
	// 同时将冻结 TB 的 c0=10.237 记为后续暂停拖动检测基准（不覆盖 10.20）。
	obs := c.observe(false, true, 10, 240, tb(0, 10.237, 10.237), atMs(10200))
	if obs.Event != pclkNone || obs.DropTB || !c.IsPlaying() || !pclkNear(obs.PosSec, 10.20, 1e-6) {
		t.Fatalf("暂停去抖起拍 got %+v playing=%v, want pclkNone @10.20 playing=true", obs, c.IsPlaying())
	}
	obs = c.observe(false, true, 10, 240, tb(0, 10.237, 10.237), atMs(10550))
	if obs.Event != pclkPause || obs.DropTB || c.IsPlaying() || !pclkNear(obs.PosSec, 10.20, 1e-6) {
		t.Fatalf("满 350ms 暂停确认拍 got %+v playing=%v, want pclkPause @10.20 playing=false", obs, c.IsPlaying())
	}

	// 暂停维持多拍：相同 c0=10.237 下位置稳定冻结于 10.20
	for _, ms := range []int{10600, 10850, 11350} {
		obs = c.observe(false, true, 10, 240, tb(0, 10.237, 10.237), atMs(ms))
		if obs.Event != pclkNone || obs.DropTB || !pclkNear(obs.PosSec, 10.20, 1e-6) {
			t.Fatalf("暂停维持 %dms：got %+v, want pclkNone @10.20", ms, obs)
		}
	}

	// 恢复播放：无缝续接并发 pclkResume
	obs = c.observe(true, true, 10, 240, tb(1.0, 10.237, 10.242), atMs(11400))
	if obs.Event != pclkResume || obs.DropTB || !c.IsPlaying() || !pclkNear(obs.PosSec, 10.242, 1e-6) {
		t.Fatalf("恢复拍 got %+v playing=%v, want pclkResume @10.242", obs, c.IsPlaying())
	}

	// 暂停确认拍 rate 尚未归零 -> 保持进入暂停前的 pauseHoldPos；次拍 rate==0 且差 < 0.05s 补录 frozenTBC0 不误触发 pclkPausedSeek
	obs = c.observe(true, true, 10, 240, tb(1.0, 10.237, 10.292), atMs(11450))
	if obs.Event != pclkNone || !pclkNear(obs.PosSec, 10.292, 1e-6) {
		t.Fatalf("续播拍 got %+v, want pclkNone @10.292", obs)
	}
	obs = c.observe(false, true, 10, 240, tb(1.0, 10.237, 10.310), atMs(11500))
	if obs.Event != pclkNone || !c.IsPlaying() || !pclkNear(obs.PosSec, 10.292, 1e-6) {
		t.Fatalf("rate 未归零去抖起拍应保持 10.292，got %+v playing=%v", obs, c.IsPlaying())
	}
	obs = c.observe(false, true, 10, 240, tb(1.0, 10.237, 10.310), atMs(11850))
	if obs.Event != pclkPause || c.IsPlaying() || !pclkNear(obs.PosSec, 10.292, 1e-6) {
		t.Fatalf("rate 未归零暂停确认拍应保持进入前位置 10.292，got %+v playing=%v", obs, c.IsPlaying())
	}
	for _, ms := range []int{11900, 11950, 12000} {
		obs = c.observe(false, true, 10, 240, tb(0, 10.310, 10.310), atMs(ms))
		if obs.Event != pclkNone || !pclkNear(obs.PosSec, 10.292, 1e-6) {
			t.Fatalf("首次 rate==0 差 <0.05s 应补录基准不误报拖动，%dms got %+v", ms, obs)
		}
	}
}

// 播放中 CMTimebase 跳变 >= 2.0s（前跳、回跳、单曲循环回 0）当拍立即返回 pclkSeek；
// 暂停恢复与跳变同拍发生时严格守 R3-14，仅返回单一 pclkResume（携带新精确位置）；
// 同时验证 NaN/Inf/负值/超 durSec 的数值卫生夹持。
func TestPreciseClockCMTimebaseImmediateSeekAndLoop(t *testing.T) {
	var c preciseClock
	tb := func(rate, pos float64) mem.AgentClockSample {
		return mem.AgentClockSample{
			Kind:     mem.AgentClockCMTimebase,
			TBAddr:   0x1000,
			TBRate:   rate,
			TBC0Sec:  pos,
			TBPosSec: pos,
		}
	}

	c.resetTrack(true, true, 10, 240, tb(1.0, 10.50), atMs(0))

	// 播放中前跳：10.50 -> 85.25，当拍立即确认 pclkSeek
	obs := c.observe(true, true, 10, 240, tb(1.0, 85.25), atMs(50))
	if obs.Event != pclkSeek || obs.DropTB || !pclkNear(obs.PosSec, 85.25, 1e-6) {
		t.Fatalf("前跳应立即返回 pclkSeek @85.25，got %+v", obs)
	}
	// UI 跟进后正常推进不重复报 seek
	obs = c.observe(true, true, 85, 240, tb(1.0, 85.30), atMs(100))
	if obs.Event != pclkNone || !pclkNear(obs.PosSec, 85.30, 1e-6) {
		t.Fatalf("前跳后常规推进 got %+v, want pclkNone @85.30", obs)
	}

	// 播放中回跳：85.30 -> 20.12，当拍立即确认 pclkSeek
	obs = c.observe(true, true, 85, 240, tb(1.0, 20.12), atMs(150))
	if obs.Event != pclkSeek || obs.DropTB || !pclkNear(obs.PosSec, 20.12, 1e-6) {
		t.Fatalf("回跳应立即返回 pclkSeek @20.12，got %+v", obs)
	}

	// 单曲循环回 0：239.80 -> 0.03，当拍立即确认 pclkSeek
	c.resetTrack(true, true, 239, 240, tb(1.0, 239.80), atMs(1000))
	obs = c.observe(true, true, 239, 240, tb(1.0, 0.03), atMs(1050))
	if obs.Event != pclkSeek || obs.DropTB || !pclkNear(obs.PosSec, 0.03, 1e-6) {
		t.Fatalf("单曲循环回 0 应立即返回 pclkSeek @0.03，got %+v", obs)
	}

	// 守 R3-14：暂停与恢复同拍发生跳变（10.2 -> 120.5），本拍只返回一个 pclkResume 携带新位置，下一拍不补发 pclkSeek
	c.resetTrack(false, true, 10, 240, tb(0, 10.20), atMs(2000))
	obs = c.observe(true, true, 120, 240, tb(1.0, 120.50), atMs(2050))
	if obs.Event != pclkResume || obs.DropTB || !pclkNear(obs.PosSec, 120.50, 1e-6) {
		t.Fatalf("恢复与跳变同拍必须仅发 pclkResume @120.50，got %+v", obs)
	}
	obs = c.observe(true, true, 120, 240, tb(1.0, 120.55), atMs(2100))
	if obs.Event != pclkNone || !pclkNear(obs.PosSec, 120.55, 1e-6) {
		t.Fatalf("恢复同拍跳变后的下一拍不应补发 seek，got %+v", obs)
	}

	// 数值卫生：超 durSec 夹至 durSec，负值夹至 0，NaN/Inf 不污染位置
	obs = c.observe(true, true, 240, 240, tb(1.0, 241.5), atMs(2150))
	if obs.PosSec != 240 {
		t.Fatalf("超出 durSec 应夹在 240，got %.6f", obs.PosSec)
	}
	c.resetTrack(true, true, -3.0, 240, tb(1.0, -0.5), atMs(3000))
	obs = c.observe(true, true, math.NaN(), 240, mem.AgentClockSample{
		Kind:     mem.AgentClockCMTimebase,
		TBAddr:   0x1000,
		TBRate:   math.Inf(1),
		TBPosSec: math.NaN(),
	}, atMs(3050))
	if math.IsNaN(obs.PosSec) || math.IsInf(obs.PosSec, 0) || obs.PosSec < 0 || obs.PosSec > 240 {
		t.Fatalf("异常 NaN/Inf 样本不得污染输出位置，got %+v", obs)
	}
}

// 覆盖 AgentClockAmbiguousTB、CMTimebase 三条解绑条件与常规播放单调防倒退守卫：
//   - AgentClockAmbiguousTB 保持 UIPos 外推（封顶 +1.5s），不锁错、不误触发 DropTB；
//   - 跨秒刷新相位核验：连续 3 次在 [-0.25s, +1.35s] 外立即置 DropTB=true 并平滑退回 UIPos（不倒退）；
//     中途命中正常窗口须清零计数；
//   - 播放中 rate==0 持续 <=600ms 不 drop、>600ms 置 DropTB=true 平滑回落 UIPos 不倒退；
//   - 播放中 |t_tb - uiPosSec| > 3.5s 持续 <=1.0s 不 drop、>1.0s 置 DropTB=true 且当拍不倒退；
//   - 源切换（UIPos 10.8s -> CMTimebase 10.4s）单调守卫原地保持不倒退。
//
// 变异自证：
//   - 去掉常规播放单调防倒退守卫（rawPos < estPos 直接覆盖 estPos），本用例的「源切换不倒退」与
//     「TB 超前 +1.5s 连续 3 次越界 DropTB 回落不倒退」两处断言均变红。
func TestPreciseClockCMTimebaseAmbiguousAndPhaseDriftDrop(t *testing.T) {
	t.Run("歧义TB保持UIPos外推且上限1.5s不误触发DropTB", func(t *testing.T) {
		var c preciseClock
		amb := mem.AgentClockSample{Kind: mem.AgentClockAmbiguousTB}
		initPos := c.resetTrack(true, true, 10, 240, amb, atMs(0))
		if !pclkNear(initPos, 10.0, 1e-6) {
			t.Fatalf("initPos=%.3f, want 10.0", initPos)
		}
		obs := c.observe(true, true, 10, 240, amb, atMs(800))
		if obs.Event != pclkNone || obs.DropTB || !pclkNear(obs.PosSec, 10.8, 1e-6) {
			t.Fatalf("800ms 外推 got %+v, want 10.8 且 DropTB=false", obs)
		}
		// UIPos 停住超过 1.5s：外推封顶 uiAnchorPos + 1.5s
		obs = c.observe(true, true, 10, 240, amb, atMs(2500))
		if obs.Event != pclkNone || obs.DropTB || !pclkNear(obs.PosSec, 11.5, 1e-6) {
			t.Fatalf("2500ms 外推应封顶 11.5，got %+v", obs)
		}
	})

	t.Run("跨秒刷新相位偏移负1.1s连续3次触发DropTB且中途正常会清零", func(t *testing.T) {
		var c preciseClock
		tb := func(pos float64) mem.AgentClockSample {
			return mem.AgentClockSample{
				Kind:     mem.AgentClockCMTimebase,
				TBAddr:   0x2000,
				TBRate:   1.0,
				TBC0Sec:  pos,
				TBPosSec: pos,
			}
		}
		c.resetTrack(true, true, 10, 240, tb(8.9), atMs(0))

		// 前 2 次越界（t_tb - ui = -1.1 < -0.25）不 drop
		for i, ui := range []float64{11, 12} {
			obs := c.observe(true, true, ui, 240, tb(ui-1.1), atMs((i+1)*1000))
			if obs.DropTB {
				t.Fatalf("第 %d 次越界不应提前 DropTB，got %+v", i+1, obs)
			}
		}
		// 第 3 次落在 [-0.25, +1.35] 内：计数清零
		obs := c.observe(true, true, 13, 240, tb(13.2), atMs(3000))
		if obs.DropTB {
			t.Fatalf("落在正常窗口内不应 DropTB，got %+v", obs)
		}
		// 重新连续越界 2 次仍不 drop，第 3 次立即 DropTB 且不倒退（平滑跟进至 UIPos 16.0）
		for i, ui := range []float64{14, 15} {
			obs = c.observe(true, true, ui, 240, tb(ui-1.1), atMs((4+i)*1000))
			if obs.DropTB {
				t.Fatalf("清零后第 %d 次越界不应提前 DropTB，got %+v", i+1, obs)
			}
		}
		// 正常 50ms 轮询推进到 15.95s 对应 tb=14.85s，随后 16.00s 跨秒触发第 3 次越界
		obs = c.observe(true, true, 15, 240, tb(14.85), atMs(5950))
		if obs.DropTB {
			t.Fatalf("非跨秒拍不应提前 DropTB，got %+v", obs)
		}
		prevPos := obs.PosSec
		obs = c.observe(true, true, 16, 240, tb(14.9), atMs(6000))
		if !obs.DropTB {
			t.Fatalf("连续 3 次跨秒越界必须置 DropTB=true，got %+v", obs)
		}
		if obs.PosSec < prevPos || !pclkNear(obs.PosSec, 16.0, 1e-6) {
			t.Fatalf("DropTB 后应平滑退回 UIPos=16.0 且不倒退（prev=%.3f），got %+v", prevPos, obs)
		}
	})

	t.Run("TB超前1.5s连续3次越界DropTB回落UIPos不倒退", func(t *testing.T) {
		var c preciseClock
		tb := func(pos float64) mem.AgentClockSample {
			return mem.AgentClockSample{
				Kind:     mem.AgentClockCMTimebase,
				TBAddr:   0x2100,
				TBRate:   1.0,
				TBC0Sec:  pos,
				TBPosSec: pos,
			}
		}
		c.resetTrack(true, true, 10, 240, tb(11.5), atMs(0))
		c.observe(true, true, 11, 240, tb(12.5), atMs(1000))
		obs2 := c.observe(true, true, 12, 240, tb(13.5), atMs(2000))
		if obs2.DropTB {
			t.Fatalf("第 2 次越界不应提前 DropTB")
		}
		// 第 3 次跨秒 ui=13, tb=14.5（差 +1.5 > +1.35）触发 DropTB；回落到 UIPos=13.0 < prevPos=13.5，须保持 13.5 不倒退
		obs3 := c.observe(true, true, 13, 240, tb(14.5), atMs(3000))
		if !obs3.DropTB {
			t.Fatalf("连续 3 次超前越界必须触发 DropTB，got %+v", obs3)
		}
		if obs3.PosSec < obs2.PosSec-1e-6 {
			t.Fatalf("DropTB 回落不得倒退：prev=%.3f, got=%.3f", obs2.PosSec, obs3.PosSec)
		}
		if !pclkNear(obs3.PosSec, 13.5, 1e-6) {
			t.Fatalf("DropTB 回落时 UIPos=13.0 低于 estPos=13.5，应原地保持 13.5，got %.3f", obs3.PosSec)
		}
	})

	t.Run("播放中rate等于0超过600ms触发DropTB且不倒退", func(t *testing.T) {
		var c preciseClock
		tb := func(rate, pos float64) mem.AgentClockSample {
			return mem.AgentClockSample{
				Kind:     mem.AgentClockCMTimebase,
				TBAddr:   0x2200,
				TBRate:   rate,
				TBC0Sec:  pos,
				TBPosSec: pos,
			}
		}
		c.resetTrack(true, true, 20, 240, tb(1.0, 20.4), atMs(0))
		// 50ms 起 rate==0：满 600ms（650ms 时刻）仍不 drop，651ms/700ms 超 600ms 才 drop
		for _, ms := range []int{50, 300, 650} {
			obs := c.observe(true, true, 20, 240, tb(0, 20.4), atMs(ms))
			if obs.DropTB {
				t.Fatalf("%dms（持续 %dms <= 600ms）不应 DropTB，got %+v", ms, ms-50, obs)
			}
			if obs.PosSec < 20.4-1e-6 {
				t.Fatalf("%dms 不得倒退，got %.3f", ms, obs.PosSec)
			}
		}
		obs := c.observe(true, true, 21, 240, tb(0, 20.4), atMs(700))
		if !obs.DropTB {
			t.Fatalf("rate==0 持续 650ms > 600ms 必须置 DropTB=true，got %+v", obs)
		}
		if obs.PosSec < 20.4-1e-6 || !pclkNear(obs.PosSec, 21.0, 1e-6) {
			t.Fatalf("DropTB 后应平滑退回 UIPos=21.0 且不倒退，got %+v", obs)
		}
	})

	t.Run("播放中TB大漂移超3.5s持续超1.0s触发DropTB且当拍不倒退", func(t *testing.T) {
		var c preciseClock
		tb := func(pos float64) mem.AgentClockSample {
			return mem.AgentClockSample{
				Kind:     mem.AgentClockCMTimebase,
				TBAddr:   0x2300,
				TBRate:   1.0,
				TBC0Sec:  pos,
				TBPosSec: pos,
			}
		}
		// 初始 TB 比 UI 快 4.0s（14.0 vs 10.0）
		c.resetTrack(true, true, 10, 240, tb(14.0), atMs(0))
		// 500ms 与 1000ms（持续 <= 1.0s）不 drop
		obs := c.observe(true, true, 10, 240, tb(14.5), atMs(500))
		if obs.DropTB {
			t.Fatalf("500ms 不应提前 DropTB，got %+v", obs)
		}
		obs = c.observe(true, true, 11, 240, tb(15.0), atMs(1000))
		if obs.DropTB {
			t.Fatalf("1000ms（未超过 1.0s）不应提前 DropTB，got %+v", obs)
		}
		prevPos := obs.PosSec
		// 1050ms（持续 1.05s > 1.0s）：置 DropTB=true，回落 UIPos 当拍不倒退
		obs = c.observe(true, true, 11, 240, tb(15.05), atMs(1050))
		if !obs.DropTB {
			t.Fatalf("大漂移超 3.5s 持续 1.05s 必须置 DropTB=true，got %+v", obs)
		}
		if obs.PosSec < prevPos-1e-6 {
			t.Fatalf("DropTB 当拍不得倒退：prev=%.3f, got=%.3f", prevPos, obs.PosSec)
		}
	})

	t.Run("源切换UIPos切入CMTimebase微退原地保持不倒退", func(t *testing.T) {
		var c preciseClock
		none := mem.AgentClockSample{Kind: mem.AgentClockNone}
		c.resetTrack(true, true, 10, 240, none, atMs(0))
		obs := c.observe(true, true, 10, 240, none, atMs(800))
		if !pclkNear(obs.PosSec, 10.8, 1e-6) {
			t.Fatalf("UIPos 外推 got %.3f, want 10.8", obs.PosSec)
		}
		// 切入 CMTimebase，其读数 10.4 比已发出的 10.8 略小（0.4s < 2.0s）：原地保持 10.8 不倒退
		obs = c.observe(true, true, 10, 240, mem.AgentClockSample{
			Kind:     mem.AgentClockCMTimebase,
			TBAddr:   0x2400,
			TBRate:   1.0,
			TBC0Sec:  10.4,
			TBPosSec: 10.4,
		}, atMs(850))
		if obs.Event != pclkNone || obs.DropTB || !pclkNear(obs.PosSec, 10.8, 1e-6) {
			t.Fatalf("源切换微退必须保持 10.8 不倒退，got %+v", obs)
		}
		// 真实时间追过 10.8 后继续正常前进
		obs = c.observe(true, true, 11, 240, mem.AgentClockSample{
			Kind:     mem.AgentClockCMTimebase,
			TBAddr:   0x2400,
			TBRate:   1.0,
			TBC0Sec:  10.4,
			TBPosSec: 10.95,
		}, atMs(1400))
		if obs.Event != pclkNone || !pclkNear(obs.PosSec, 10.95, 1e-6) {
			t.Fatalf("追上后应正常前进至 10.95，got %+v", obs)
		}
	})
}

// 本地文件 AudioEngine 48kHz 连续推进，以及在 100.0s 处 aeAddr 不变、frames 连续递增而设备采样率
// 48000 -> 96000 动态切换时先用旧采样率分段结算已完成帧区间、零跳变后按 96000 推进。
//
// 变异自证（已实测）：
//   - 设备改率不结算旧区间（仅更新 anchorSR 为 96000 而直接用新 sr 算全段）：100.05s 处 t_ae 折半为 50.025s，
//     与当前 estPos=100.0s 差 >= 2.0s 触发 2 拍挂起停在 100.0s，断言 want 100.05 变红。
func TestPreciseClockAudioEngine48kAndDynamicRateChange(t *testing.T) {
	var c preciseClock
	ae := func(sr, frames float64) mem.AgentClockSample {
		return mem.AgentClockSample{
			Kind:         mem.AgentClockAudioEngine,
			AEAddr:       0x3000,
			AESampleRate: sr,
			AEFrames:     frames,
		}
	}

	initPos := c.resetTrack(true, true, 0, 300, ae(48000, 4800), atMs(0))
	if !pclkNear(initPos, 0.0, 1e-6) {
		t.Fatalf("initPos=%.3f, want 0.0", initPos)
	}

	// 在 1.0s 处跨秒消除 awaitUIStep（偏差 0.0 <= 0.20s，验证也结束 awaitUIStep）
	obs := c.observe(true, true, 1, 300, ae(48000, 4800+48000), atMs(1000))
	if obs.Event != pclkNone || !pclkNear(obs.PosSec, 1.0, 1e-6) {
		t.Fatalf("1.0s 处 got %+v, want pclkNone @1.0", obs)
	}
	if c.awaitUIStep {
		t.Fatalf("偏差 <= 0.20s 的首次跨秒刷新也应结束 awaitUIStep")
	}

	// 推进至 100.0s（自锚点起累计 4,800,000 帧）
	for sec := 2; sec <= 100; sec++ {
		frames := 4800 + float64(sec)*48000
		obs = c.observe(true, true, float64(sec), 300, ae(48000, frames), atMs(sec*1000))
		if obs.Event != pclkNone || !pclkNear(obs.PosSec, float64(sec), 1e-6) {
			t.Fatalf("%ds 处 got %+v, want %.1f", sec, obs, float64(sec))
		}
	}

	// 在 100.05s 处同 aeAddr、frames 连续递增 2400 帧（旧 48k 下恰好 +0.05s），采样率切换至 96000
	switchFrames := 4800 + 100.0*48000 + 2400
	obs = c.observe(true, true, 100, 300, ae(96000, switchFrames), atMs(100050))
	if obs.Event != pclkNone || !pclkNear(obs.PosSec, 100.05, 1e-6) {
		t.Fatalf("设备采样率 48k->96k 切换边界应无跳变结算至 100.05，got %+v", obs)
	}

	// 后续每 96000 帧推进 1.0s（4800 帧推进 0.05s）
	obs = c.observe(true, true, 100, 300, ae(96000, switchFrames+4800), atMs(100100))
	if obs.Event != pclkNone || !pclkNear(obs.PosSec, 100.10, 1e-6) {
		t.Fatalf("切至 96k 后 +4800 帧应为 100.10，got %+v", obs)
	}
	obs = c.observe(true, true, 101, 300, ae(96000, switchFrames+96000), atMs(101050))
	if obs.Event != pclkNone || !pclkNear(obs.PosSec, 101.05, 1e-6) {
		t.Fatalf("切至 96k 后 +96000 帧应为 101.05，got %+v", obs)
	}
}

// 本地文件 AudioEngine 暂停拆毁重建、无拖动无缝续接 frozenPosSec、首次 uiPos 跨秒步进初相校准，
// 以及播放中本地文件拖动 2 拍确认重锚、单曲循环 frames 回退重锚、与播放中 UIPos 停更 3s 不误判回跳。
func TestPreciseClockAudioEnginePauseTeardownAndResume(t *testing.T) {
	ae := func(addr uintptr, sr, frames float64) mem.AgentClockSample {
		return mem.AgentClockSample{
			Kind:         mem.AgentClockAudioEngine,
			AEAddr:       addr,
			AESampleRate: sr,
			AEFrames:     frames,
		}
	}

	t.Run("暂停拆毁frames归零与新aeAddr重建无缝续接frozenPosSec", func(t *testing.T) {
		var c preciseClock
		c.resetTrack(true, true, 42, 240, ae(0x4000, 48000, 10000), atMs(0))
		// 推进 0.35s 至 42.35s
		obs := c.observe(true, true, 42, 240, ae(0x4000, 48000, 10000+16800), atMs(350))
		if !pclkNear(obs.PosSec, 42.35, 1e-6) {
			t.Fatalf("暂停前 got %.3f, want 42.35", obs.PosSec)
		}
		// 暂停：底层拆毁 frames=0，静止满 350ms 后确认真暂停
		obs = c.observe(false, true, 42, 240, ae(0x4000, 48000, 0), atMs(400))
		if obs.Event != pclkNone || !c.IsPlaying() || !pclkNear(obs.PosSec, 42.35, 1e-6) {
			t.Fatalf("暂停去抖起拍 got %+v playing=%v, want pclkNone @42.35", obs, c.IsPlaying())
		}
		obs = c.observe(false, true, 42, 240, ae(0x4000, 48000, 0), atMs(750))
		if obs.Event != pclkPause || c.IsPlaying() || !pclkNear(obs.PosSec, 42.35, 1e-6) {
			t.Fatalf("满 350ms 暂停确认拍 got %+v playing=%v, want pclkPause @42.35", obs, c.IsPlaying())
		}
		// 暂停持续期间冻结于 42.35
		obs = c.observe(false, true, 42, 240, mem.AgentClockSample{Kind: mem.AgentClockNone}, atMs(1400))
		if obs.Event != pclkNone || !pclkNear(obs.PosSec, 42.35, 1e-6) {
			t.Fatalf("暂停维持 got %+v, want pclkNone @42.35", obs)
		}
		// 恢复播放：重建新 aeAddr=0x5000，初始 frames=2400，无缝续接 42.35 且不设 awaitUIStep
		obs = c.observe(true, true, 42, 240, ae(0x5000, 48000, 2400), atMs(1450))
		if obs.Event != pclkResume || !pclkNear(obs.PosSec, 42.35, 1e-6) {
			t.Fatalf("无拖动恢复应无缝续接 42.35，got %+v", obs)
		}
		if c.awaitUIStep {
			t.Fatalf("无拖动恢复续接 frozenPosSec 时不应置 awaitUIStep=true")
		}
		// 后续 +2400 帧推进 0.05s 至 42.40
		obs = c.observe(true, true, 42, 240, ae(0x5000, 48000, 4800), atMs(1500))
		if obs.Event != pclkNone || !pclkNear(obs.PosSec, 42.40, 1e-6) {
			t.Fatalf("续接后推进 got %+v, want 42.40", obs)
		}
	})

	t.Run("暂停恢复拍AEFrames尚未出帧次拍重建仍无缝续接frozenPosSec", func(t *testing.T) {
		var c preciseClock
		c.resetTrack(true, true, 42, 240, ae(0x4050, 48000, 10000), atMs(0))
		c.observe(true, true, 42, 240, ae(0x4050, 48000, 10000+16800), atMs(350))
		c.observe(false, true, 42, 240, ae(0x4050, 48000, 0), atMs(400))
		obs := c.observe(false, true, 42, 240, ae(0x4050, 48000, 0), atMs(750))
		if obs.Event != pclkPause || c.IsPlaying() {
			t.Fatalf("前置满 350ms 暂停确认失败，got %+v playing=%v", obs, c.IsPlaying())
		}
		// 恢复拍 AEFrames 仍为 0
		obs = c.observe(true, true, 42, 240, ae(0x5050, 48000, 0), atMs(1400))
		if obs.Event != pclkResume || !pclkNear(obs.PosSec, 42.35, 1e-6) {
			t.Fatalf("恢复拍 got %+v, want pclkResume @42.35", obs)
		}
		// 50ms 后 AE 首帧就绪：无缝续接 42.35 且不置 awaitUIStep
		obs = c.observe(true, true, 42, 240, ae(0x5050, 48000, 2400), atMs(1450))
		if obs.Event != pclkNone || !pclkNear(obs.PosSec, 42.35, 1e-6) || c.awaitUIStep {
			t.Fatalf("次拍 AE 首帧应无缝续接 42.35 且 awaitUIStep=false，got %+v await=%v", obs, c.awaitUIStep)
		}
		obs = c.observe(true, true, 42, 240, ae(0x5050, 48000, 4800), atMs(1500))
		if obs.Event != pclkNone || !pclkNear(obs.PosSec, 42.40, 1e-6) {
			t.Fatalf("次拍续接后推进 got %+v, want 42.40", obs)
		}
	})

	t.Run("首次uiPos跨秒步进初相校准超过0.20s重锚", func(t *testing.T) {
		var c preciseClock
		// 中途以 uiPos=10 锚定（实际真实进度在 10.65s），awaitUIStep=true
		c.resetTrack(true, true, 10, 240, ae(0x4100, 48000, 10000), atMs(0))
		if !c.awaitUIStep {
			t.Fatalf("开播以 uiPos 锚定时应置 awaitUIStep=true")
		}
		// 经过 0.35s 后 uiPos 跨秒到 11.0，而 t_ae = 10.35（|10.35 - 11.0| = 0.65 > 0.20）-> 重锚至 11.0
		obs := c.observe(true, true, 11, 240, ae(0x4100, 48000, 10000+16800), atMs(350))
		if obs.Event != pclkNone || !pclkNear(obs.PosSec, 11.0, 1e-6) {
			t.Fatalf("初相校准应将位置跟进至 11.0，got %+v", obs)
		}
		if c.awaitUIStep {
			t.Fatalf("初相校准后应清除 awaitUIStep")
		}
		// 后续基于新锚点 11.0 精确推进
		obs = c.observe(true, true, 11, 240, ae(0x4100, 48000, 10000+16800+24000), atMs(850))
		if obs.Event != pclkNone || !pclkNear(obs.PosSec, 11.5, 1e-6) {
			t.Fatalf("校准后推进 got %+v, want 11.5", obs)
		}
	})

	t.Run("播放中本地文件拖动2拍确认重锚与闪现拦截", func(t *testing.T) {
		var c preciseClock
		c.resetTrack(true, true, 12, 240, ae(0x4200, 48000, 50000), atMs(0))
		// 先推进到 12.10s
		c.observe(true, true, 12, 240, ae(0x4200, 48000, 54800), atMs(100))

		// 1 拍闪现 80.0 后弹回 12.0：不误报 seek
		obs := c.observe(true, true, 80, 240, ae(0x4200, 48000, 57200), atMs(150))
		if obs.Event != pclkNone {
			t.Fatalf("拖动第 1 拍不应立即报 seek，got %+v", obs)
		}
		obs = c.observe(true, true, 12, 240, ae(0x4200, 48000, 59600), atMs(200))
		if obs.Event != pclkNone || !pclkNear(obs.PosSec, 12.20, 1e-6) {
			t.Fatalf("闪现弹回后应留在原时间线 12.20，got %+v", obs)
		}

		// 真正拖动到 80.0（aeAddr 不变、frames 照常累加）：连续 2 拍一致后确认 pclkSeek 并重锚
		obs = c.observe(true, true, 80, 240, ae(0x4200, 48000, 62000), atMs(250))
		if obs.Event != pclkNone {
			t.Fatalf("真正拖动第 1 拍等待确认，got %+v", obs)
		}
		obs = c.observe(true, true, 80, 240, ae(0x4200, 48000, 64400), atMs(300))
		if obs.Event != pclkSeek || !pclkNear(obs.PosSec, 80.0, 1e-6) {
			t.Fatalf("连续 2 拍一致应确认 pclkSeek @80.0，got %+v", obs)
		}
		if !c.awaitUIStep {
			t.Fatalf("本地文件拖动重锚后应开启 awaitUIStep=true")
		}
		// 后续在 80.0 锚点上继续按帧推进
		obs = c.observe(true, true, 80, 240, ae(0x4200, 48000, 66800), atMs(350))
		if obs.Event != pclkNone || !pclkNear(obs.PosSec, 80.05, 1e-6) {
			t.Fatalf("重锚后推进 got %+v, want 80.05", obs)
		}
	})

	t.Run("播放中本地文件单曲循环frames回退2拍确认pclkSeek与重锚", func(t *testing.T) {
		var c preciseClock
		c.resetTrack(true, true, 180, 181, ae(0x4300, 48000, 8640000), atMs(0))
		c.observe(true, true, 180, 181, ae(0x4300, 48000, 8642400), atMs(50))
		// 单曲循环回到 0：frames 回退且 uiPos=0
		obs := c.observe(true, true, 0, 181, ae(0x4300, 48000, 2400), atMs(100))
		if obs.Event != pclkNone {
			t.Fatalf("第 1 拍回退应等待确认，got %+v", obs)
		}
		obs = c.observe(true, true, 0, 181, ae(0x4300, 48000, 4800), atMs(150))
		if obs.Event != pclkSeek || !pclkNear(obs.PosSec, 0.0, 1e-6) {
			t.Fatalf("单曲循环第 2 拍应确认 pclkSeek @0.0，got %+v", obs)
		}
		obs = c.observe(true, true, 0, 181, ae(0x4300, 48000, 7200), atMs(200))
		if obs.Event != pclkNone || !pclkNear(obs.PosSec, 0.05, 1e-6) {
			t.Fatalf("循环重锚后推进 got %+v, want 0.05", obs)
		}
	})

	t.Run("播放中UIPos停更3秒不误触发本地文件回跳seek", func(t *testing.T) {
		var c preciseClock
		c.resetTrack(true, true, 10, 240, ae(0x4400, 48000, 10000), atMs(0))
		// UIPos 卡在 10 不动长达 3s，AudioEngine 正常推进至 13.0s
		for step := 1; step <= 60; step++ {
			ms := step * 50
			frames := 10000 + float64(step)*2400
			obs := c.observe(true, true, 10, 240, ae(0x4400, 48000, frames), atMs(ms))
			if obs.Event != pclkNone {
				t.Fatalf("%dms：UIPos 停更不应误报事件，got %+v", ms, obs)
			}
			want := 10.0 + float64(ms)/1000.0
			if !pclkNear(obs.PosSec, want, 1e-6) {
				t.Fatalf("%dms：PosSec=%.3f, want %.3f", ms, obs.PosSec, want)
			}
		}
	})
}

// 暂停中亚秒微调拖动与未决拖动恢复（Review Focus）：
//   - 冻结 CMTimebase：10.2s -> 9.7s（幅度 0.5s < 1.0s）连续 2 拍稳定触发 pclkPausedSeek；
//   - 无冻结 TB（UIPos/本地文件）：200ms 闪现弹回不误触发、稳定满 300ms（含 0.5s 亚秒幅度）触发 pclkPausedSeek；
//   - 未决拖动恢复：暂停中从 10s 拖到 11s 仅过 100ms（未满 300ms）即恢复播放，必须采用新 uiPosSec=11s 发出
//     pclkResume 且对 AudioEngine 置 awaitUIStep=true，不得沿用旧 frozenPosSec=10.2s。
//
// 变异自证：
//   - 暂停拖动门槛改回 1.0s：本用例「冻结 CMTimebase 10.2s->9.7s 亚秒微调」与「UIPos 10.0->10.5 稳定 300ms」
//     均无法触发 pclkPausedSeek 而变红；
//   - 恢复播放忽略未决拖动（直接沿用旧 frozenPosSec）：本用例「未满 300ms（100ms）即恢复播放」子用例中恢复拍
//     返回旧值 10.2 而非 11.0 且 awaitUIStep=false，变红。
func TestPreciseClockPausedSubSecondSeekAndUnconfirmedResume(t *testing.T) {
	t.Run("冻结CMTimebase亚秒回拖10.2到9.7连续2拍稳定触发pclkPausedSeek", func(t *testing.T) {
		var c preciseClock
		tb0 := func(c0 float64) mem.AgentClockSample {
			return mem.AgentClockSample{
				Kind:     mem.AgentClockCMTimebase,
				TBAddr:   0x5000,
				TBRate:   0,
				TBC0Sec:  c0,
				TBPosSec: c0,
			}
		}
		c.resetTrack(false, true, 10, 240, tb0(10.20), atMs(0))

		// 小于 0.05s 的微小抖动不触发
		obs := c.observe(false, true, 10, 240, tb0(10.23), atMs(50))
		if obs.Event != pclkNone || !pclkNear(obs.PosSec, 10.20, 1e-6) {
			t.Fatalf("<0.05s 抖动不应触发拖动，got %+v", obs)
		}

		// 拖动滑过过程中（相邻两拍差 >= 0.005s）不提前触发
		obs = c.observe(false, true, 9, 240, tb0(9.90), atMs(100))
		if obs.Event != pclkNone || !pclkNear(obs.PosSec, 10.20, 1e-6) {
			t.Fatalf("第 1 拍变动应等待稳定，got %+v", obs)
		}
		obs = c.observe(false, true, 9, 240, tb0(9.70), atMs(150))
		if obs.Event != pclkNone || !pclkNear(obs.PosSec, 10.20, 1e-6) {
			t.Fatalf("仍在移动（差 0.20s >= 0.005s）应继续等待稳定，got %+v", obs)
		}

		// 次拍稳定在 9.702（与 9.70 差 0.002 < 0.005）-> 触发 pclkPausedSeek
		obs = c.observe(false, true, 9, 240, tb0(9.702), atMs(200))
		if obs.Event != pclkPausedSeek || !pclkNear(obs.PosSec, 9.702, 1e-6) {
			t.Fatalf("连续 2 拍稳定应触发 pclkPausedSeek @9.702，got %+v", obs)
		}
		// 后续停在 9.702 不重复触发
		obs = c.observe(false, true, 9, 240, tb0(9.702), atMs(250))
		if obs.Event != pclkNone || !pclkNear(obs.PosSec, 9.702, 1e-6) {
			t.Fatalf("确认后保持不动不应重复触发，got %+v", obs)
		}
	})

	t.Run("UIPos暂停拖动200ms闪现弹回不误触发且稳定满300ms亚秒触发", func(t *testing.T) {
		var c preciseClock
		none := mem.AgentClockSample{Kind: mem.AgentClockNone}
		// 先在 10.2s 发起暂停并满 350ms 确认（frozenPosSec=10.2, frozenUIPos=10.0）
		c.resetTrack(true, true, 10, 240, none, atMs(0))
		c.observe(true, true, 10, 240, none, atMs(200))
		c.observe(false, true, 10, 240, none, atMs(250))
		obs := c.observe(false, true, 10, 240, none, atMs(600))
		if obs.Event != pclkPause || !pclkNear(obs.PosSec, 10.2, 1e-6) {
			t.Fatalf("前置暂停 got %+v, want pclkPause @10.2", obs)
		}

		// 闪现 11.0 持续 200ms 后弹回 10.0：不误触发，位置留在 10.2
		for _, ms := range []int{650, 700, 750, 800, 850} {
			obs = c.observe(false, true, 11.0, 240, none, atMs(ms))
			if obs.Event != pclkNone || !pclkNear(obs.PosSec, 10.2, 1e-6) {
				t.Fatalf("闪现期间 %dms 不应触发，got %+v", ms, obs)
			}
		}
		obs = c.observe(false, true, 10.0, 240, none, atMs(900))
		if obs.Event != pclkNone || !pclkNear(obs.PosSec, 10.2, 1e-6) {
			t.Fatalf("弹回原位不应触发，got %+v", obs)
		}

		// 拖到 10.5（幅度 0.5s < 1.0s）：299ms 不触发，满 300ms 触发 pclkPausedSeek
		obs = c.observe(false, true, 10.5, 240, none, atMs(950))
		if obs.Event != pclkNone {
			t.Fatalf("起始拍不应触发，got %+v", obs)
		}
		obs = c.observe(false, true, 10.5, 240, none, atMs(1249))
		if obs.Event != pclkNone || !pclkNear(obs.PosSec, 10.2, 1e-6) {
			t.Fatalf("持续 299ms 不应触发，got %+v", obs)
		}
		obs = c.observe(false, true, 10.5, 240, none, atMs(1250))
		if obs.Event != pclkPausedSeek || !pclkNear(obs.PosSec, 10.5, 1e-6) {
			t.Fatalf("稳定满 300ms 应触发 pclkPausedSeek @10.5，got %+v", obs)
		}
	})

	t.Run("未决拖动仅100ms即恢复播放采用新uiPosSec并开启awaitUIStep", func(t *testing.T) {
		var c preciseClock
		ae := func(addr uintptr, frames float64) mem.AgentClockSample {
			return mem.AgentClockSample{
				Kind:         mem.AgentClockAudioEngine,
				AEAddr:       addr,
				AESampleRate: 48000,
				AEFrames:     frames,
			}
		}
		// 本地文件播放至 10.20s（uiPos=10.0），随后静止满 350ms 确认真暂停
		c.resetTrack(true, true, 10, 240, ae(0x6000, 10000), atMs(0))
		c.observe(true, true, 10, 240, ae(0x6000, 10000+9600), atMs(200))
		c.observe(false, true, 10, 240, ae(0x6000, 0), atMs(250))
		obs := c.observe(false, true, 10, 240, ae(0x6000, 0), atMs(600))
		if obs.Event != pclkPause || !pclkNear(obs.PosSec, 10.20, 1e-6) {
			t.Fatalf("前置暂停 got %+v, want pclkPause @10.20", obs)
		}

		// 暂停中拖到 11.0，持续仅 100ms（未满 300ms，不触发 pclkPausedSeek）
		for _, ms := range []int{650, 700} {
			obs = c.observe(false, true, 11.0, 240, ae(0x6000, 0), atMs(ms))
			if obs.Event != pclkNone || !pclkNear(obs.PosSec, 10.20, 1e-6) {
				t.Fatalf("未满 300ms（%dms）应保持 10.20，got %+v", ms, obs)
			}
		}

		// 750ms（刚满 100ms）用户立即点击恢复播放，AudioEngine 重建启动
		obs = c.observe(true, true, 11.0, 240, ae(0x6100, 4800), atMs(750))
		if obs.Event != pclkResume || !pclkNear(obs.PosSec, 11.0, 1e-6) {
			t.Fatalf("未决拖动恢复必须采用新 uiPosSec=11.0 发出 pclkResume，got %+v", obs)
		}
		if !c.awaitUIStep {
			t.Fatalf("未决拖动恢复重锚 AudioEngine 后必须置 awaitUIStep=true")
		}

		// 经过 0.40s（t_ae = 11.40s）后首次 uiPos 跨秒步进至 12.0s（差 0.60s > 0.20s）：完成初相校准至 12.0s
		obs = c.observe(true, true, 12.0, 240, ae(0x6100, 4800+19200), atMs(1150))
		if obs.Event != pclkNone || !pclkNear(obs.PosSec, 12.0, 1e-6) {
			t.Fatalf("未决拖动恢复后的首次跨秒刷新应校准至 12.0，got %+v", obs)
		}
		if c.awaitUIStep {
			t.Fatalf("校准完成后应清除 awaitUIStep")
		}
	})

	t.Run("未决拖动恢复拍AE未就绪次拍重建仍采用新uiPosSec并开启awaitUIStep", func(t *testing.T) {
		var c preciseClock
		ae := func(addr uintptr, frames float64) mem.AgentClockSample {
			return mem.AgentClockSample{
				Kind:         mem.AgentClockAudioEngine,
				AEAddr:       addr,
				AESampleRate: 48000,
				AEFrames:     frames,
			}
		}
		c.resetTrack(true, true, 10, 240, ae(0x6200, 10000), atMs(0))
		c.observe(true, true, 10, 240, ae(0x6200, 10000+9600), atMs(200))
		c.observe(false, true, 10, 240, ae(0x6200, 0), atMs(250))
		obs := c.observe(false, true, 10, 240, ae(0x6200, 0), atMs(600))
		if obs.Event != pclkPause {
			t.Fatalf("前置暂停确认失败，got %+v", obs)
		}
		c.observe(false, true, 11.0, 240, ae(0x6200, 0), atMs(650))
		// 100ms 恢复拍尚无 AudioEngine 帧
		obs = c.observe(true, true, 11.0, 240, mem.AgentClockSample{Kind: mem.AgentClockNone}, atMs(750))
		if obs.Event != pclkResume || !pclkNear(obs.PosSec, 11.0, 1e-6) || !c.awaitUIStep {
			t.Fatalf("恢复拍应采用新 uiPosSec=11.0 并置 awaitUIStep=true，got %+v await=%v", obs, c.awaitUIStep)
		}
		// 50ms 后 AudioEngine 首帧就绪：不得退回 10.20，仍以 11.0 重锚并保持 awaitUIStep=true
		obs = c.observe(true, true, 11.0, 240, ae(0x6300, 2400), atMs(800))
		if obs.Event != pclkNone || !pclkNear(obs.PosSec, 11.0, 1e-6) || !c.awaitUIStep {
			t.Fatalf("次拍 AE 就绪应以 11.0 重锚且保持 awaitUIStep=true，got %+v await=%v", obs, c.awaitUIStep)
		}
	})
}

// 不可定位流（!canPos || durSec <= 0）：位置恒为 0，不绑定 TB/AE，绝不返回 pclkSeek/pclkPausedSeek/DropTB，
// 仅在 playing 状态翻转时返回 pclkPause/pclkResume（位置仍为 0）。
func TestPreciseClockUnpositionableRadio(t *testing.T) {
	cases := []struct {
		name   string
		canPos bool
		durSec float64
	}{
		{"canPos为false", false, 200},
		{"durSec为0", true, 0},
		{"durSec为负", true, -10},
		{"两者皆不可定位", false, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var c preciseClock
			tbBad := mem.AgentClockSample{
				Kind:     mem.AgentClockCMTimebase,
				TBAddr:   0x7000,
				TBRate:   0,
				TBC0Sec:  50,
				TBPosSec: 50,
			}
			if got := c.resetTrack(true, tc.canPos, 15, tc.durSec, tbBad, atMs(0)); got != 0 {
				t.Fatalf("resetTrack got %.3f, want 0", got)
			}
			// 喂入长时间 rate==0 与大幅位置变化：绝不触发 DropTB 或 pclkSeek
			for _, ms := range []int{50, 500, 1200, 2500} {
				obs := c.observe(true, tc.canPos, float64(ms)/100.0, tc.durSec, tbBad, atMs(ms))
				if obs.Event != pclkNone || obs.PosSec != 0 || obs.DropTB {
					t.Fatalf("%dms 不可定位流 got %+v, want {pclkNone 0 false}", ms, obs)
				}
			}
			// 状态翻转 playing -> paused：返回 pclkPause，位置仍为 0
			obs := c.observe(false, tc.canPos, 99, tc.durSec, tbBad, atMs(3000))
			if obs.Event != pclkPause || obs.PosSec != 0 || obs.DropTB {
				t.Fatalf("不可定位流暂停 got %+v, want {pclkPause 0 false}", obs)
			}
			// 暂停期间位置大幅变化持续超 300ms：绝不报 pclkPausedSeek
			for _, ms := range []int{3100, 3500} {
				obs = c.observe(false, tc.canPos, 150, tc.durSec, tbBad, atMs(ms))
				if obs.Event != pclkNone || obs.PosSec != 0 || obs.DropTB {
					t.Fatalf("不可定位流暂停拖动 %dms got %+v, want {pclkNone 0 false}", ms, obs)
				}
			}
			// 状态翻转 paused -> playing：返回 pclkResume，位置仍为 0
			obs = c.observe(true, tc.canPos, 180, tc.durSec, mem.AgentClockSample{
				Kind:         mem.AgentClockAudioEngine,
				AEAddr:       0x8000,
				AESampleRate: 48000,
				AEFrames:     96000,
			}, atMs(3600))
			if obs.Event != pclkResume || obs.PosSec != 0 || obs.DropTB {
				t.Fatalf("不可定位流恢复 got %+v, want {pclkResume 0 false}", obs)
			}
		})
	}
}

// 回归 F1：AudioEngine 短暂读失败期间 UI 档确认真实跳转（12 -> 80）或出现非 AudioEngine 拍时必须作废旧 AE 锚点，
// 防止同一 AEAddr 恢复读取后错套旧帧锚点；无跳转瞬断恢复经单调守卫重锚不倒退。
func TestPreciseClockFallbackUISeekInvalidatesStaleAEAnchor(t *testing.T) {
	ae := func(frames float64) mem.AgentClockSample {
		return mem.AgentClockSample{
			Kind:         mem.AgentClockAudioEngine,
			AEAddr:       0x9000,
			AESampleRate: 48000,
			AEFrames:     frames,
		}
	}
	none := mem.AgentClockSample{Kind: mem.AgentClockNone}

	t.Run("UI档确认跳转后同AEAddr恢复不再回跳旧时间线", func(t *testing.T) {
		var c preciseClock
		c.resetTrack(true, true, 12, 240, ae(10000), atMs(0))

		// 50ms、100ms 两拍 AE 暂不可读，UI 档确认跳转到 80
		obs := c.observe(true, true, 80, 240, none, atMs(50))
		if obs.Event != pclkNone {
			t.Fatalf("50ms 第 1 拍应挂起确认，got %+v", obs)
		}
		obs = c.observe(true, true, 80, 240, none, atMs(100))
		if obs.Event != pclkSeek || !pclkNear(obs.PosSec, 80.05, 1e-6) {
			t.Fatalf("100ms 第 2 拍应确认 pclkSeek @80.05，got %+v", obs)
		}

		// 150ms、200ms、250ms 恢复同一 AEAddr 连续帧：不得回跳至 12.x，须在 ~80 平滑推进
		obs = c.observe(true, true, 80, 240, ae(17200), atMs(150))
		if obs.Event != pclkNone || obs.PosSec < 80.0 {
			t.Fatalf("150ms AE 恢复首拍不得回跳旧时间线，got %+v", obs)
		}
		obs = c.observe(true, true, 80, 240, ae(19600), atMs(200))
		if obs.Event != pclkNone || !pclkNear(obs.PosSec, 80.05, 1e-6) {
			t.Fatalf("200ms AE 恢复次拍不得触发回跳 seek，got %+v", obs)
		}
		obs = c.observe(true, true, 80, 240, ae(22000), atMs(250))
		if obs.Event != pclkNone || !pclkNear(obs.PosSec, 80.10, 1e-6) {
			t.Fatalf("250ms AE 应在 80.x 锚点平滑推进至 80.10，got %+v", obs)
		}
	})

	t.Run("无跳转短暂AE读取失败清空旧锚点恢复重锚不倒退", func(t *testing.T) {
		var c preciseClock
		c.resetTrack(true, true, 12, 240, ae(10000), atMs(0))
		c.observe(true, true, 12, 240, ae(12400), atMs(50)) // 12.05
		// 100ms 瞬断（AgentClockNone）：强制清 aeAnchorValid，UI 外推至 12.10
		obs := c.observe(true, true, 12, 240, none, atMs(100))
		if obs.Event != pclkNone || c.aeAnchorValid || !pclkNear(obs.PosSec, 12.10, 1e-6) {
			t.Fatalf("100ms 瞬断应清 aeAnchorValid 并平滑外推至 12.10，got %+v valid=%v", obs, c.aeAnchorValid)
		}
		// 150ms 同一 AEAddr 恢复：重锚于新帧 17200 且经单调守卫保持 12.10 不倒退、无假 seek，追上后正常推进
		obs = c.observe(true, true, 12, 240, ae(17200), atMs(150))
		if obs.Event != pclkNone || !pclkNear(obs.PosSec, 12.10, 1e-6) || !c.awaitUIStep {
			t.Fatalf("瞬断恢复应重锚且单调保持 12.10，got %+v await=%v", obs, c.awaitUIStep)
		}
		obs = c.observe(true, true, 12, 240, ae(17200+9600), atMs(350))
		if obs.Event != pclkNone || !pclkNear(obs.PosSec, 12.20, 1e-6) {
			t.Fatalf("重锚追上后应按新帧顺滑推进至 12.20，got %+v", obs)
		}
	})
}

// 回归 F2：UI 停更导致 TB 大漂移解绑（DropTB）后，后续滞后 UI 拍不得触发向后 seek 倒退；
// 解绑后若 UI 发生变化（恢复刷新或坏 TB 跑飞后 UI 继续推进），则能正常衔接或通过 2 拍确认纠偏。
func TestPreciseClockTBDropHoldPreventsBacktrackAndRecoversOnUIChange(t *testing.T) {
	tb := func(pos float64) mem.AgentClockSample {
		return mem.AgentClockSample{
			Kind:     mem.AgentClockCMTimebase,
			TBAddr:   0x9100,
			TBRate:   1.0,
			TBC0Sec:  pos,
			TBPosSec: pos,
		}
	}
	none := mem.AgentClockSample{Kind: mem.AgentClockNone}

	t.Run("UI停更触发DropTB后连续停更UI拍不倒退且恢复刷新后平滑衔接", func(t *testing.T) {
		var c preciseClock
		c.resetTrack(true, true, 10, 240, tb(10.0), atMs(0))

		droppedAt := -1
		var dropPos float64
		for ms := 50; ms <= 5000; ms += 50 {
			pos := 10.0 + float64(ms)/1000.0
			obs := c.observe(true, true, 10, 240, tb(pos), atMs(ms))
			if obs.DropTB {
				droppedAt = ms
				dropPos = obs.PosSec
				if obs.Event != pclkNone || dropPos < 14.5 {
					t.Fatalf("%dms DropTB 当拍应保持不倒退且无 seek，got %+v", ms, obs)
				}
				break
			}
		}
		if droppedAt < 0 {
			t.Fatalf("预期在 ~4600ms 触发大漂移 DropTB，但未触发")
		}

		// DropTB 之后连续多拍传入 AgentClockNone 且 UI 恒为 10：绝不发 pclkSeek、绝不倒退回 11.5
		for _, off := range []int{50, 100, 150, 200} {
			ms := droppedAt + off
			obs := c.observe(true, true, 10, 240, none, atMs(ms))
			if obs.Event != pclkNone || obs.DropTB {
				t.Fatalf("%dms DropTB 后停更 UI 不应触发 seek 或 DropTB，got %+v", ms, obs)
			}
			if obs.PosSec < dropPos-1e-6 {
				t.Fatalf("%dms DropTB 后位置不得倒退：dropPos=%.3f, got=%.3f", ms, dropPos, obs.PosSec)
			}
		}

		// UI 恢复刷新到 15.0：解除 hold 并平滑跟进至 15.0
		obs := c.observe(true, true, 15.0, 240, none, atMs(droppedAt+250))
		if obs.Event != pclkNone || !pclkNear(obs.PosSec, 15.0, 1e-6) {
			t.Fatalf("UI 恢复刷新至 15.0 应平滑衔接，got %+v", obs)
		}
	})

	t.Run("DropTB后UI继续停更2s再刷至正常进度无缝衔接无假seek", func(t *testing.T) {
		var c preciseClock
		c.resetTrack(true, true, 10, 240, tb(10.0), atMs(0))

		droppedAt := -1
		var dropPos float64
		for ms := 50; ms <= 5000; ms += 50 {
			obs := c.observe(true, true, 10, 240, tb(10.0+float64(ms)/1000.0), atMs(ms))
			if obs.DropTB {
				droppedAt = ms
				dropPos = obs.PosSec
				break
			}
		}
		if droppedAt < 0 {
			t.Fatalf("预期触发大漂移 DropTB，但未触发")
		}
		// 解绑后继续停更 2s（每 500ms 拍一次）
		for _, off := range []int{500, 1000, 1500, 1950} {
			obs := c.observe(true, true, 10, 240, none, atMs(droppedAt+off))
			if obs.Event != pclkNone || !pclkNear(obs.PosSec, dropPos, 1e-6) {
				t.Fatalf("+%dms 停更保持应为 pclkNone @%.2f，got %+v", off, dropPos, obs)
			}
		}
		// 2000ms 时 UI 恢复到真实进度 dropPos+2.0：扣除停更 2s 的正常播放推进，立即 pclkNone 衔接
		wantPos := dropPos + 2.0
		obs := c.observe(true, true, wantPos, 240, none, atMs(droppedAt+2000))
		if obs.Event != pclkNone || !pclkNear(obs.PosSec, wantPos, 1e-6) {
			t.Fatalf("停更 2s 后恢复至 %.2f 应无缝 pclkNone 衔接，got %+v", wantPos, obs)
		}
	})

	t.Run("坏TB跑飞解绑后UI持续更新可通过2拍确认纠偏回真实时间线", func(t *testing.T) {
		var c preciseClock
		// 坏 TB 跑在 UI 前 10s（20.0 vs 10.0）
		c.resetTrack(true, true, 10, 240, tb(20.0), atMs(0))
		c.observe(true, true, 10, 240, tb(20.5), atMs(500))
		c.observe(true, true, 11, 240, tb(21.0), atMs(1000))
		obs := c.observe(true, true, 11, 240, tb(21.05), atMs(1050))
		if !obs.DropTB || obs.Event != pclkNone || !pclkNear(obs.PosSec, 21.0, 1e-6) {
			t.Fatalf("1050ms 坏 TB 应触发 DropTB 且当拍保持 21.0，got %+v", obs)
		}
		// UI 尚未变化时仍受 hold 保护不倒退
		obs = c.observe(true, true, 11, 240, none, atMs(1100))
		if obs.Event != pclkNone || !pclkNear(obs.PosSec, 21.0, 1e-6) {
			t.Fatalf("1100ms UI 未变化应继续保持 21.0，got %+v", obs)
		}
		// 2000ms UI 正常前进至 12.0：解除 hold，第 1 拍挂起纠偏、第 2 拍确认 pclkSeek 回到 ~12.05
		obs = c.observe(true, true, 12, 240, none, atMs(2000))
		if obs.Event != pclkNone {
			t.Fatalf("2000ms UI 变化后第 1 拍应挂起纠偏，got %+v", obs)
		}
		obs = c.observe(true, true, 12, 240, none, atMs(2050))
		if obs.Event != pclkSeek || !pclkNear(obs.PosSec, 12.05, 1e-6) {
			t.Fatalf("2050ms UI 持续更新后第 2 拍应纠偏回 12.05，got %+v", obs)
		}
	})
}

// 回归 F3：播放中跳转判定必须扣除相邻两拍经过的正常播放推进（expectedPos = estPos + dtObs*rate）。
// 覆盖 2000ms 合法最大轮询间隔（TB / AE / UI 三档）、2.5s 偶发调度阻塞与真实前跳/回跳。
func TestPreciseClockSeekAccountsForElapsedPlayback(t *testing.T) {
	tb := func(rate, pos float64) mem.AgentClockSample {
		return mem.AgentClockSample{
			Kind:     mem.AgentClockCMTimebase,
			TBAddr:   0x9200,
			TBRate:   rate,
			TBC0Sec:  pos,
			TBPosSec: pos,
		}
	}
	ae := func(frames float64) mem.AgentClockSample {
		return mem.AgentClockSample{
			Kind:         mem.AgentClockAudioEngine,
			AEAddr:       0x9300,
			AESampleRate: 48000,
			AEFrames:     frames,
		}
	}
	none := mem.AgentClockSample{Kind: mem.AgentClockNone}

	t.Run("2000ms轮询CMTimebase平滑推进与真实前跳回跳", func(t *testing.T) {
		var c preciseClock
		c.resetTrack(true, true, 10, 240, tb(1.0, 10.0), atMs(0))

		obs := c.observe(true, true, 12, 240, tb(1.0, 12.0), atMs(2000))
		if obs.Event != pclkNone || !pclkNear(obs.PosSec, 12.0, 1e-6) {
			t.Fatalf("2000ms 常规推进不应误报 seek，got %+v", obs)
		}
		obs = c.observe(true, true, 14, 240, tb(1.0, 14.0), atMs(4000))
		if obs.Event != pclkNone || !pclkNear(obs.PosSec, 14.0, 1e-6) {
			t.Fatalf("4000ms 常规推进不应误报 seek，got %+v", obs)
		}
		// 偶发 2.5s 调度卡顿后正常到达 16.5：不误报 seek
		obs = c.observe(true, true, 16, 240, tb(1.0, 16.5), atMs(6500))
		if obs.Event != pclkNone || !pclkNear(obs.PosSec, 16.5, 1e-6) {
			t.Fatalf("2.5s 调度阻塞后正常到达 16.5 不应误报 seek，got %+v", obs)
		}
		// 2000ms 期间真实前跳 +5s（预期 18.5，实到 23.5）-> 准确报 pclkSeek
		obs = c.observe(true, true, 23, 240, tb(1.0, 23.5), atMs(8500))
		if obs.Event != pclkSeek || !pclkNear(obs.PosSec, 23.5, 1e-6) {
			t.Fatalf("真实前跳 +5s 应报 pclkSeek @23.5，got %+v", obs)
		}
		// 2000ms 期间真实回跳（预期 25.5，实到 5.0）-> 准确报 pclkSeek
		obs = c.observe(true, true, 5, 240, tb(1.0, 5.0), atMs(10500))
		if obs.Event != pclkSeek || !pclkNear(obs.PosSec, 5.0, 1e-6) {
			t.Fatalf("真实回跳至 5.0 应报 pclkSeek @5.0，got %+v", obs)
		}
	})

	t.Run("2000ms轮询AudioEngine平滑推进与真实跳变", func(t *testing.T) {
		var c preciseClock
		c.resetTrack(true, true, 10, 240, ae(10000), atMs(0))

		obs := c.observe(true, true, 12, 240, ae(10000+96000), atMs(2000))
		if obs.Event != pclkNone || !pclkNear(obs.PosSec, 12.0, 1e-6) {
			t.Fatalf("2000ms AE 常规推进不应误报 seek，got %+v", obs)
		}
		obs = c.observe(true, true, 14, 240, ae(10000+192000), atMs(4000))
		if obs.Event != pclkNone || !pclkNear(obs.PosSec, 14.0, 1e-6) {
			t.Fatalf("4000ms AE 常规推进不应误报 seek，got %+v", obs)
		}
		// 偶发 2.5s 卡顿正常走到 16.5
		obs = c.observe(true, true, 16, 240, ae(10000+312000), atMs(6500))
		if obs.Event != pclkNone || !pclkNear(obs.PosSec, 16.5, 1e-6) {
			t.Fatalf("2.5s 卡顿 AE 常规推进不应误报 seek，got %+v", obs)
		}
		// 真实前跳（预期 18.5，拖到 50.0 -> 52.0）：2 拍确认 pclkSeek
		obs = c.observe(true, true, 50, 240, ae(10000+408000), atMs(8500))
		if obs.Event != pclkNone {
			t.Fatalf("AE 拖动第 1 拍应等待确认，got %+v", obs)
		}
		obs = c.observe(true, true, 52, 240, ae(10000+504000), atMs(10500))
		if obs.Event != pclkSeek || !pclkNear(obs.PosSec, 52.0, 1e-6) {
			t.Fatalf("AE 拖动第 2 拍应确认 pclkSeek @52.0，got %+v", obs)
		}
	})

	t.Run("2000ms轮询UIPos档平滑推进与真实前跳回跳", func(t *testing.T) {
		var c preciseClock
		c.resetTrack(true, true, 10, 240, none, atMs(0))

		obs := c.observe(true, true, 12, 240, none, atMs(2000))
		if obs.Event != pclkNone || !pclkNear(obs.PosSec, 12.0, 1e-6) {
			t.Fatalf("2000ms UI 档常规推进不应误报 seek，got %+v", obs)
		}
		obs = c.observe(true, true, 14, 240, none, atMs(4000))
		if obs.Event != pclkNone || !pclkNear(obs.PosSec, 14.0, 1e-6) {
			t.Fatalf("4000ms UI 档常规推进不应误报 seek，got %+v", obs)
		}
		// 2.5s 调度阻塞后正常到达 16.5
		obs = c.observe(true, true, 16.5, 240, none, atMs(6500))
		if obs.Event != pclkNone || !pclkNear(obs.PosSec, 16.5, 1e-6) {
			t.Fatalf("2.5s 阻塞 UI 档常规推进不应误报 seek，got %+v", obs)
		}
		// 真实前跳（预期 18.5，实到 24 -> 26）：2 拍确认 pclkSeek
		obs = c.observe(true, true, 24, 240, none, atMs(8500))
		if obs.Event != pclkNone {
			t.Fatalf("UI 档前跳第 1 拍应挂起，got %+v", obs)
		}
		obs = c.observe(true, true, 26, 240, none, atMs(10500))
		if obs.Event != pclkSeek || !pclkNear(obs.PosSec, 26.0, 1e-6) {
			t.Fatalf("UI 档前跳第 2 拍应确认 pclkSeek @26.0，got %+v", obs)
		}
		// 真实回跳（预期 28，实到 5 -> 7）：2 拍确认 pclkSeek
		obs = c.observe(true, true, 5, 240, none, atMs(12500))
		if obs.Event != pclkNone {
			t.Fatalf("UI 档回跳第 1 拍应挂起，got %+v", obs)
		}
		obs = c.observe(true, true, 7, 240, none, atMs(14500))
		if obs.Event != pclkSeek || !pclkNear(obs.PosSec, 7.0, 1e-6) {
			t.Fatalf("UI 档回跳第 2 拍应确认 pclkSeek @7.0，got %+v", obs)
		}
	})
}

// 回归 F4：第三档 UIPos 外推封顶（uiAnchorPos + 1.5s）且 UI 持续停更时，
// 长轮询（2000ms）或调度卡顿（4000ms）下不得误报 pclkSeek；封顶停更后若用户真实拖动改变 uiPos，
// 仍须通过 2 拍确认正常触发 pclkSeek。
func TestPreciseClockUIFallbackCappedStallNoFalseSeek(t *testing.T) {
	none := mem.AgentClockSample{Kind: mem.AgentClockNone}

	t.Run("2000ms轮询UI持续停更外推封顶不误报seek且拖动后正常触发", func(t *testing.T) {
		var c preciseClock
		c.resetTrack(true, true, 10, 240, none, atMs(0))

		for _, ms := range []int{2000, 4000, 6000, 8000} {
			obs := c.observe(true, true, 10, 240, none, atMs(ms))
			if obs.Event != pclkNone || obs.DropTB || !pclkNear(obs.PosSec, 11.5, 1e-6) {
				t.Fatalf("%dms 停更封顶应保持 pclkNone @11.5，got %+v", ms, obs)
			}
		}

		// 封顶停更后用户前拖到 80：2 拍确认 pclkSeek
		obs := c.observe(true, true, 80, 240, none, atMs(8050))
		if obs.Event != pclkNone {
			t.Fatalf("8050ms 前拖第 1 拍应挂起，got %+v", obs)
		}
		obs = c.observe(true, true, 80, 240, none, atMs(8100))
		if obs.Event != pclkSeek || !pclkNear(obs.PosSec, 80.05, 1e-6) {
			t.Fatalf("8100ms 前拖第 2 拍应确认 pclkSeek @80.05，got %+v", obs)
		}

		// 再次停更封顶后用户回拖到 2：2 拍确认 pclkSeek
		c.resetTrack(true, true, 10, 240, none, atMs(10000))
		for _, ms := range []int{12000, 14000, 16000, 18000} {
			obs = c.observe(true, true, 10, 240, none, atMs(ms))
			if obs.Event != pclkNone || !pclkNear(obs.PosSec, 11.5, 1e-6) {
				t.Fatalf("%dms 停更封顶应保持 pclkNone @11.5，got %+v", ms, obs)
			}
		}
		obs = c.observe(true, true, 2, 240, none, atMs(18050))
		if obs.Event != pclkNone {
			t.Fatalf("18050ms 回拖第 1 拍应挂起，got %+v", obs)
		}
		obs = c.observe(true, true, 2, 240, none, atMs(18100))
		if obs.Event != pclkSeek || !pclkNear(obs.PosSec, 2.05, 1e-6) {
			t.Fatalf("18100ms 回拖第 2 拍应确认 pclkSeek @2.05，got %+v", obs)
		}
	})

	t.Run("调度卡顿直接跨4000ms且UI仍停更在10保持封顶不误报seek", func(t *testing.T) {
		var c preciseClock
		c.resetTrack(true, true, 10, 240, none, atMs(0))

		for _, ms := range []int{4000, 4050} {
			obs := c.observe(true, true, 10, 240, none, atMs(ms))
			if obs.Event != pclkNone || obs.DropTB || !pclkNear(obs.PosSec, 11.5, 1e-6) {
				t.Fatalf("%dms 调度卡顿停更应保持 pclkNone @11.5，got %+v", ms, obs)
			}
		}
	})

	// 回归 F5：封顶停更后 UI 恢复正常推进（按物理时间线走到了 14 / 16），不得因封顶清零推进率而误挂起或误报 seek。
	t.Run("2000ms轮询封顶后UI正常恢复更新立即衔接不误报seek", func(t *testing.T) {
		var c preciseClock
		c.resetTrack(true, true, 10, 240, none, atMs(0))

		obs := c.observe(true, true, 10, 240, none, atMs(2000))
		if obs.Event != pclkNone || !pclkNear(obs.PosSec, 11.5, 1e-6) {
			t.Fatalf("2000ms 停更封顶应得 pclkNone @11.5，got %+v", obs)
		}
		obs = c.observe(true, true, 14, 240, none, atMs(4000))
		if obs.Event != pclkNone || !pclkNear(obs.PosSec, 14.0, 1e-6) {
			t.Fatalf("4000ms UI 正常恢复至 14 应立即返回 pclkNone @14.0，got %+v", obs)
		}
		obs = c.observe(true, true, 16, 240, none, atMs(6000))
		if obs.Event != pclkNone || !pclkNear(obs.PosSec, 16.0, 1e-6) {
			t.Fatalf("6000ms UI 正常推进至 16 应立即返回 pclkNone @16.0，got %+v", obs)
		}
	})

	t.Run("先推进1s再封顶后UI正常恢复更新不误报seek", func(t *testing.T) {
		var c preciseClock
		c.resetTrack(true, true, 10, 240, none, atMs(0))

		obs := c.observe(true, true, 10, 240, none, atMs(1000))
		if obs.Event != pclkNone || !pclkNear(obs.PosSec, 11.0, 1e-6) {
			t.Fatalf("1000ms 未封顶外推应得 11.0，got %+v", obs)
		}
		obs = c.observe(true, true, 10, 240, none, atMs(2000))
		if obs.Event != pclkNone || !pclkNear(obs.PosSec, 11.5, 1e-6) {
			t.Fatalf("2000ms 封顶应得 11.5，got %+v", obs)
		}
		obs = c.observe(true, true, 14, 240, none, atMs(4000))
		if obs.Event != pclkNone || !pclkNear(obs.PosSec, 14.0, 1e-6) {
			t.Fatalf("4000ms UI 正常恢复至 14 应立即返回 pclkNone @14.0，got %+v", obs)
		}
	})

	// 回归 F6：封顶停更期间若实际为网络缓冲停滞，恢复后 UI 仅从 10 进到 11（< estPos=11.5 但差 < 2.0s），
	// 必须保持 pclkNone@11.5 不倒退、不误报 seek，并重锚基线待真实进度追上；真回拖/真前拖仍触发 pclkSeek。
	t.Run("封顶缓冲停滞后小幅恢复至11不倒退不误报seek且追上后顺滑推进", func(t *testing.T) {
		var c preciseClock
		c.resetTrack(true, true, 10, 240, none, atMs(0))

		for _, ms := range []int{2000, 4000} {
			obs := c.observe(true, true, 10, 240, none, atMs(ms))
			if obs.Event != pclkNone || !pclkNear(obs.PosSec, 11.5, 1e-6) {
				t.Fatalf("%dms 停更封顶应得 pclkNone @11.5，got %+v", ms, obs)
			}
		}

		// 6000ms 缓冲恢复 UI=11，6050ms UI=11（rawPos=11.05）：不得倒退或误报 seek
		obs := c.observe(true, true, 11, 240, none, atMs(6000))
		if obs.Event != pclkNone || !pclkNear(obs.PosSec, 11.5, 1e-6) {
			t.Fatalf("6000ms 缓冲恢复至 11 应保持 pclkNone @11.5 不倒退，got %+v", obs)
		}
		obs = c.observe(true, true, 11, 240, none, atMs(6050))
		if obs.Event != pclkNone || !pclkNear(obs.PosSec, 11.5, 1e-6) {
			t.Fatalf("6050ms 缓冲恢复次拍应保持 pclkNone @11.5 不误报 seek，got %+v", obs)
		}

		// 6600ms 外推至 11.6 追过 11.5 后顺滑前进
		obs = c.observe(true, true, 11, 240, none, atMs(6600))
		if obs.Event != pclkNone || !pclkNear(obs.PosSec, 11.6, 1e-6) {
			t.Fatalf("6600ms 追上后应顺滑推进至 11.6，got %+v", obs)
		}

		// 封顶缓冲期间用户真回拖至 2.0 仍准确 2 拍确认 pclkSeek
		c.resetTrack(true, true, 10, 240, none, atMs(10000))
		c.observe(true, true, 10, 240, none, atMs(12000))
		c.observe(true, true, 10, 240, none, atMs(14000))
		obs = c.observe(true, true, 2, 240, none, atMs(16000))
		if obs.Event != pclkNone {
			t.Fatalf("16000ms 真回拖第 1 拍应挂起，got %+v", obs)
		}
		obs = c.observe(true, true, 2, 240, none, atMs(16050))
		if obs.Event != pclkSeek || !pclkNear(obs.PosSec, 2.05, 1e-6) {
			t.Fatalf("16050ms 真回拖第 2 拍应确认 pclkSeek @2.05，got %+v", obs)
		}

		// 封顶缓冲期间用户真前拖至 80.0 仍准确 2 拍确认 pclkSeek
		c.resetTrack(true, true, 10, 240, none, atMs(20000))
		c.observe(true, true, 10, 240, none, atMs(22000))
		c.observe(true, true, 10, 240, none, atMs(24000))
		obs = c.observe(true, true, 80, 240, none, atMs(26000))
		if obs.Event != pclkNone {
			t.Fatalf("26000ms 真前拖第 1 拍应挂起，got %+v", obs)
		}
		obs = c.observe(true, true, 80, 240, none, atMs(26050))
		if obs.Event != pclkSeek || !pclkNear(obs.PosSec, 80.05, 1e-6) {
			t.Fatalf("26050ms 真前拖第 2 拍应确认 pclkSeek @80.05，got %+v", obs)
		}
	})
}

// 回归 F7：常规未封顶场景（AudioEngine / 未封顶 UIPos / CMTimebase）在 2000ms 轮询下回拖 3 秒，
// 不得被宽区间放宽吞掉，必须准确确认 pclkSeek 并重锚推进。
func TestPreciseClockAudioEngineLongPollBackwardSeek(t *testing.T) {
	ae := func(frames float64) mem.AgentClockSample {
		return mem.AgentClockSample{
			Kind:         mem.AgentClockAudioEngine,
			AEAddr:       0x9400,
			AESampleRate: 48000,
			AEFrames:     frames,
		}
	}
	none := mem.AgentClockSample{Kind: mem.AgentClockNone}

	t.Run("AudioEngine 2000ms轮询回拖3秒2拍确认pclkSeek并重锚", func(t *testing.T) {
		var c preciseClock
		c.resetTrack(true, true, 10, 240, ae(10000), atMs(0))

		// 2000ms 正常推进并完成初相校准（estPos=12）
		obs := c.observe(true, true, 12, 240, ae(106000), atMs(2000))
		if obs.Event != pclkNone || !pclkNear(obs.PosSec, 12.0, 1e-6) {
			t.Fatalf("2000ms 常规推进 got %+v, want pclkNone @12.0", obs)
		}

		// 4000ms 用户回拖 3 秒（预期 14，ui=11）：第 1 拍挂起
		obs = c.observe(true, true, 11, 240, ae(202000), atMs(4000))
		if obs.Event != pclkNone {
			t.Fatalf("4000ms 回拖第 1 拍应挂起确认，got %+v", obs)
		}

		// 6000ms 回拖后正常走到 13（预期 16，ui=13）：第 2 拍必须确认 pclkSeek @13.0 并重锚
		obs = c.observe(true, true, 13, 240, ae(298000), atMs(6000))
		if obs.Event != pclkSeek || !pclkNear(obs.PosSec, 13.0, 1e-6) {
			t.Fatalf("6000ms 回拖第 2 拍必须确认 pclkSeek @13.0，got %+v", obs)
		}

		// 8000ms 按新锚点推进至 15.0
		obs = c.observe(true, true, 15, 240, ae(394000), atMs(8000))
		if obs.Event != pclkNone || !pclkNear(obs.PosSec, 15.0, 1e-6) {
			t.Fatalf("8000ms 重锚后应正常推进至 15.0，got %+v", obs)
		}
	})

	t.Run("未封顶UI档2000ms轮询回拖3秒2拍确认pclkSeek", func(t *testing.T) {
		var c preciseClock
		c.resetTrack(true, true, 10, 240, none, atMs(0))

		obs := c.observe(true, true, 12, 240, none, atMs(2000))
		if obs.Event != pclkNone || !pclkNear(obs.PosSec, 12.0, 1e-6) {
			t.Fatalf("2000ms UI 常规推进 got %+v, want pclkNone @12.0", obs)
		}
		obs = c.observe(true, true, 11, 240, none, atMs(4000))
		if obs.Event != pclkNone {
			t.Fatalf("4000ms UI 回拖第 1 拍应挂起，got %+v", obs)
		}
		obs = c.observe(true, true, 13, 240, none, atMs(6000))
		if obs.Event != pclkSeek || !pclkNear(obs.PosSec, 13.0, 1e-6) {
			t.Fatalf("6000ms UI 回拖第 2 拍必须确认 pclkSeek @13.0，got %+v", obs)
		}
		obs = c.observe(true, true, 15, 240, none, atMs(8000))
		if obs.Event != pclkNone || !pclkNear(obs.PosSec, 15.0, 1e-6) {
			t.Fatalf("8000ms UI 续播应推进至 15.0，got %+v", obs)
		}
	})
}

// 回归 F8：UI 封顶停更（uiWasCapped=true）后切回高精度源（CMTimebase / AudioEngine）时，
// 若新源仅在缓冲停滞后小幅落后于封顶值（< 2.0s），须保持单调守卫不倒退、不误报 seek；
// 若切回高精度源同时发生了真实大幅跳转（>= 2.0s 超出区间），仍须触发 pclkSeek。
func TestPreciseClockCappedUISwitchToHighPrecisionMonotonic(t *testing.T) {
	none := mem.AgentClockSample{Kind: mem.AgentClockNone}
	tb := func(pos float64) mem.AgentClockSample {
		return mem.AgentClockSample{
			Kind:     mem.AgentClockCMTimebase,
			TBAddr:   0x9500,
			TBRate:   1.0,
			TBC0Sec:  pos,
			TBPosSec: pos,
		}
	}
	ae := func(frames float64) mem.AgentClockSample {
		return mem.AgentClockSample{
			Kind:         mem.AgentClockAudioEngine,
			AEAddr:       0x9600,
			AESampleRate: 48000,
			AEFrames:     frames,
		}
	}

	t.Run("UI封顶后切回CMTimebase小幅缓冲恢复不倒退且追上推进", func(t *testing.T) {
		var c preciseClock
		c.resetTrack(true, true, 10, 240, none, atMs(0))

		obs := c.observe(true, true, 10, 240, none, atMs(2000))
		if obs.Event != pclkNone || !pclkNear(obs.PosSec, 11.5, 1e-6) {
			t.Fatalf("2000ms 封顶 got %+v, want pclkNone @11.5", obs)
		}

		// 4000ms 恢复有效 TB=11, UI=11：须走单调守卫保持 11.5，不得误报 pclkSeek@11
		obs = c.observe(true, true, 11, 240, tb(11.0), atMs(4000))
		if obs.Event != pclkNone || !pclkNear(obs.PosSec, 11.5, 1e-6) {
			t.Fatalf("4000ms 切回 TB=11 应保持 pclkNone @11.5 不倒退，got %+v", obs)
		}

		// 4600ms TB 追过 11.5 到达 11.6：顺滑推进
		obs = c.observe(true, true, 11, 240, tb(11.6), atMs(4600))
		if obs.Event != pclkNone || !pclkNear(obs.PosSec, 11.6, 1e-6) {
			t.Fatalf("4600ms TB 追上后应推进至 11.6，got %+v", obs)
		}
	})

	t.Run("UI封顶后切回AudioEngine小幅缓冲恢复不倒退且追上推进", func(t *testing.T) {
		var c preciseClock
		c.resetTrack(true, true, 10, 240, none, atMs(0))

		obs := c.observe(true, true, 10, 240, none, atMs(2000))
		if obs.Event != pclkNone || !pclkNear(obs.PosSec, 11.5, 1e-6) {
			t.Fatalf("2000ms 封顶 got %+v, want pclkNone @11.5", obs)
		}

		// 4000ms 恢复 AudioEngine、UI=11：锚定在 11.0 并保持单调 11.5，不误挂起/报 seek
		obs = c.observe(true, true, 11, 240, ae(10000), atMs(4000))
		if obs.Event != pclkNone || !pclkNear(obs.PosSec, 11.5, 1e-6) {
			t.Fatalf("4000ms 切回 AE @UI=11 应保持 pclkNone @11.5，got %+v", obs)
		}

		// 4050ms AE 推进至 11.05：不得触发回跳 seek
		obs = c.observe(true, true, 11, 240, ae(10000+2400), atMs(4050))
		if obs.Event != pclkNone || !pclkNear(obs.PosSec, 11.5, 1e-6) {
			t.Fatalf("4050ms AE 次拍不得触发回跳 seek，got %+v", obs)
		}

		// 4600ms AE 推进 +28800 帧（+0.60s）至 11.60 追上推进
		obs = c.observe(true, true, 11, 240, ae(10000+28800), atMs(4600))
		if obs.Event != pclkNone || !pclkNear(obs.PosSec, 11.6, 1e-6) {
			t.Fatalf("4600ms AE 追上后应推进至 11.6，got %+v", obs)
		}
	})

	t.Run("UI封顶后切回CMTimebase发生真实大幅跳转仍当拍触发pclkSeek", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			target float64
		}{
			{"前跳至80", 80.0},
			{"回跳至2", 2.0},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var c preciseClock
				c.resetTrack(true, true, 10, 240, none, atMs(0))
				c.observe(true, true, 10, 240, none, atMs(2000))
				obs := c.observe(true, true, tc.target, 240, tb(tc.target), atMs(4000))
				if obs.Event != pclkSeek || !pclkNear(obs.PosSec, tc.target, 1e-6) {
					t.Fatalf("%s 应立即触发 pclkSeek @%.1f，got %+v", tc.name, tc.target, obs)
				}
			})
		}
	})
}

// 本地文件跳转瞬态暂停去抖（设计 §4.2）：
//   - 播放中 playing=false 持续 200ms 后恢复 playing=true 并跳转（46.31s -> 67.42s）：零 pclkPause、
//     c.IsPlaying() 恒为 true、仅发出一次 pclkSeek；
//   - 持续按住滑块移动 1.0s（每 100ms uiPosSec 移动 >= 0.01s）后松手恢复：零 pclkPause、c.IsPlaying() 恒为 true；
//   - 真实暂停静止满 350ms：产生一次 pclkPause 且 c.IsPlaying() == false（无位移取 pauseHoldPos，有位移取稳定 uiPosSec）；
//   - 冷启动与换歌 resetTrack(false, ...) 仍 0ms 直接 c.IsPlaying() == false。
//
// 变异自证（已实测）：
//   - 去掉 preciseClock 中 350ms pausePending 去抖（首拍 !playing 直接 enterPause）：
//     本用例全部 4 个子用例在首次 !playing 拍即返回 pclkPause 且 IsPlaying()==false 而变红。
func TestPreciseClockLocalSeekTransientPauseDebounced(t *testing.T) {
	ae := func(addr uintptr, frames float64) mem.AgentClockSample {
		return mem.AgentClockSample{
			Kind:         mem.AgentClockAudioEngine,
			AEAddr:       addr,
			AESampleRate: 48000,
			AEFrames:     frames,
		}
	}
	none := mem.AgentClockSample{Kind: mem.AgentClockNone}

	t.Run("本地文件跳转200ms瞬态暂停零pclkPause仅发单次pclkSeek", func(t *testing.T) {
		var c preciseClock
		c.resetTrack(true, true, 46, 240, ae(0xA000, 10000), atMs(0))
		obs := c.observe(true, true, 46, 240, ae(0xA000, 10000+14880), atMs(310))
		if !pclkNear(obs.PosSec, 46.31, 1e-6) || !c.IsPlaying() {
			t.Fatalf("前置播放应到 46.31 且 IsPlaying=true，got %+v playing=%v", obs, c.IsPlaying())
		}

		pauseCount := 0
		seekCount := 0
		var seekPos float64

		// 350ms..500ms（持续 200ms < 350ms）：底层 AudioEngine 拆毁，CanPause=0
		for _, ms := range []int{350, 400, 450, 500} {
			obs = c.observe(false, true, 46, 240, ae(0xA000, 0), atMs(ms))
			if obs.Event == pclkPause {
				pauseCount++
			}
			if obs.Event != pclkNone || !c.IsPlaying() || !pclkNear(obs.PosSec, 46.31, 1e-6) {
				t.Fatalf("%dms 瞬态暂停去抖期内应维持 playing 且冻结于 46.31，got %+v playing=%v", ms, obs, c.IsPlaying())
			}
		}

		// 550ms（200ms 后）恢复播放并跳转到 67.42s，AudioEngine 重建启动
		for i, ms := range []int{550, 600, 650} {
			obs = c.observe(true, true, 67.42, 240, ae(0xA100, float64((i+1)*2400)), atMs(ms))
			if !c.IsPlaying() {
				t.Fatalf("%dms 恢复后 IsPlaying 必须恒为 true", ms)
			}
			if obs.Event == pclkPause {
				pauseCount++
			}
			if obs.Event == pclkSeek {
				seekCount++
				seekPos = obs.PosSec
			}
		}
		if pauseCount != 0 {
			t.Fatalf("200ms 瞬态暂停恢复全程不得产生 pclkPause，got %d", pauseCount)
		}
		if seekCount != 1 || !pclkNear(seekPos, 67.42, 1e-6) {
			t.Fatalf("恢复跳转应仅发出 1 次 pclkSeek @67.42，got count=%d pos=%.3f", seekCount, seekPos)
		}
		if !pclkNear(obs.PosSec, 67.47, 1e-6) {
			t.Fatalf("跳转重锚后应按新帧推进至 67.47，got %.3f", obs.PosSec)
		}
	})

	t.Run("持续按住滑块移动1.0s松手恢复全程零pclkPause", func(t *testing.T) {
		var c preciseClock
		c.resetTrack(true, true, 46, 240, ae(0xA200, 10000), atMs(0))
		obs := c.observe(true, true, 46, 240, ae(0xA200, 10000+14880), atMs(310))
		if !pclkNear(obs.PosSec, 46.31, 1e-6) {
			t.Fatalf("前置播放 got %.3f, want 46.31", obs.PosSec)
		}

		// 350ms 进入 pausePending，随后每 100ms 移动滑块 >= 0.01s 持续 1.0s 至 1350ms
		obs = c.observe(false, true, 46.00, 240, none, atMs(350))
		if obs.Event != pclkNone || !c.IsPlaying() || !pclkNear(obs.PosSec, 46.31, 1e-6) {
			t.Fatalf("350ms 进入去抖应维持 playing @46.31，got %+v playing=%v", obs, c.IsPlaying())
		}
		for step := 1; step <= 10; step++ {
			ms := 350 + step*100
			// 前 9 步每次小幅移动 0.05s (>=0.01s) 刷新去抖计时，最后一步拖到 67.42s
			ui := 46.00 + float64(step)*0.05
			if step == 10 {
				ui = 67.42
			}
			obs = c.observe(false, true, ui, 240, none, atMs(ms))
			if obs.Event != pclkNone || !c.IsPlaying() || !pclkNear(obs.PosSec, 46.31, 1e-6) {
				t.Fatalf("%dms 持续拖动中（ui=%.2f）不得发 pclkPause，got %+v playing=%v", ms, ui, obs, c.IsPlaying())
			}
		}

		// 1400ms 松手恢复播放并跟进到 67.42s
		seekCount := 0
		for i, ms := range []int{1400, 1450} {
			obs = c.observe(true, true, 67.42, 240, ae(0xA300, float64((i+1)*2400)), atMs(ms))
			if obs.Event == pclkPause || !c.IsPlaying() {
				t.Fatalf("%dms 松手恢复不得产生 pclkPause，got %+v playing=%v", ms, obs, c.IsPlaying())
			}
			if obs.Event == pclkSeek {
				seekCount++
			}
		}
		if seekCount != 1 || !pclkNear(obs.PosSec, 67.42, 1e-6) {
			t.Fatalf("持续拖动 1.0s 松手恢复应确认单次 pclkSeek @67.42，got count=%d pos=%.3f", seekCount, obs.PosSec)
		}
	})

	t.Run("真实暂停静止满350ms触发单次pclkPause且区分是否拖动位移", func(t *testing.T) {
		// 1. 无滑块位移：满 350ms 确认真暂停，取按下时刻 pauseHoldPos=46.31
		var c preciseClock
		c.resetTrack(true, true, 46, 240, ae(0xA400, 10000), atMs(0))
		c.observe(true, true, 46, 240, ae(0xA400, 10000+14880), atMs(310))

		for _, ms := range []int{350, 500, 699} {
			obs := c.observe(false, true, 46, 240, none, atMs(ms))
			if obs.Event != pclkNone || !c.IsPlaying() || !pclkNear(obs.PosSec, 46.31, 1e-6) {
				t.Fatalf("未满 350ms（%dms）应维持 playing @46.31，got %+v playing=%v", ms, obs, c.IsPlaying())
			}
		}
		obs := c.observe(false, true, 46, 240, none, atMs(700))
		if obs.Event != pclkPause || obs.PauseMoved || c.IsPlaying() || !pclkNear(obs.PosSec, 46.31, 1e-6) {
			t.Fatalf("静止满 350ms（700ms）应发出 pclkPause @46.31 且 PauseMoved=false、IsPlaying=false，got %+v playing=%v", obs, c.IsPlaying())
		}
		// 后续继续暂停不重复发 pclkPause
		obs = c.observe(false, true, 46, 240, none, atMs(750))
		if obs.Event != pclkNone || c.IsPlaying() || !pclkNear(obs.PosSec, 46.31, 1e-6) {
			t.Fatalf("确认暂停后次拍不应重复 pclkPause，got %+v playing=%v", obs, c.IsPlaying())
		}

		// 2. 去抖期间发生滑块位移（46 -> 67.42）随后静止满 900ms（跳转档）：确认真暂停取当前稳定 uiPosSec=67.42
		var c2 preciseClock
		c2.resetTrack(true, true, 46, 240, ae(0xA500, 10000), atMs(0))
		c2.observe(true, true, 46, 240, ae(0xA500, 10000+14880), atMs(310))
		c2.observe(false, true, 46, 240, none, atMs(350))
		c2.observe(false, true, 67.42, 240, none, atMs(450)) // 刷新 pauseSince=450, pauseMoved=true
		obs = c2.observe(false, true, 67.42, 240, none, atMs(1349))
		if obs.Event != pclkNone || !c2.IsPlaying() {
			t.Fatalf("位移后静止 899ms 不应提前暂停，got %+v playing=%v", obs, c2.IsPlaying())
		}
		obs = c2.observe(false, true, 67.42, 240, none, atMs(1350))
		if obs.Event != pclkPause || !obs.PauseMoved || c2.IsPlaying() || !pclkNear(obs.PosSec, 67.42, 1e-6) {
			t.Fatalf("位移后静止满 900ms 应发出 pclkPause @67.42 且 PauseMoved=true、IsPlaying=false，got %+v playing=%v", obs, c2.IsPlaying())
		}

		// 3. 冷启动/换歌 resetTrack(false, ...) 仍 0ms 直接 IsPlaying==false
		var c3 preciseClock
		c3.resetTrack(false, true, 12, 240, none, atMs(0))
		if c3.IsPlaying() {
			t.Fatalf("冷启动/换歌暂停 resetTrack(false) 应 0ms 直接 IsPlaying=false")
		}
	})

	t.Run("CMTimebase短暂停200ms恢复伴随跳转当拍pclkSeek零pclkPause", func(t *testing.T) {
		var c preciseClock
		tb := func(rate, pos float64) mem.AgentClockSample {
			return mem.AgentClockSample{
				Kind:     mem.AgentClockCMTimebase,
				TBAddr:   0xA600,
				TBRate:   rate,
				TBC0Sec:  pos,
				TBPosSec: pos,
			}
		}
		c.resetTrack(true, true, 46, 240, tb(1.0, 46.31), atMs(0))
		for _, ms := range []int{50, 100, 150, 200} {
			obs := c.observe(false, true, 46, 240, tb(0, 46.31), atMs(ms))
			if obs.Event != pclkNone || !c.IsPlaying() || !pclkNear(obs.PosSec, 46.31, 1e-6) {
				t.Fatalf("%dms TB 瞬态暂停应保持 playing @46.31，got %+v playing=%v", ms, obs, c.IsPlaying())
			}
		}
		obs := c.observe(true, true, 67, 240, tb(1.0, 67.42), atMs(250))
		if obs.Event != pclkSeek || !c.IsPlaying() || !pclkNear(obs.PosSec, 67.42, 1e-6) {
			t.Fatalf("TB 瞬态暂停恢复跳转应立即发出 pclkSeek @67.42，got %+v playing=%v", obs, c.IsPlaying())
		}
	})
}

// 本地文件无缝切歌时 AudioEngine+0x228 单调累计不归零，resetTrack 必须显式重锚并按新增帧数从 0s 精确推进。
func TestPreciseClockAudioEngineSeamlessTrackSwitchMonotonicFrames(t *testing.T) {
	ae := func(frames float64) mem.AgentClockSample {
		return mem.AgentClockSample{
			Kind:         mem.AgentClockAudioEngine,
			AEAddr:       0xB000,
			AESampleRate: 48000,
			AEFrames:     frames,
		}
	}

	var c preciseClock
	// 歌曲 A 播放到 200.0s（AEFrames = 9_600_000）
	c.resetTrack(true, true, 0, 200, ae(0), atMs(0))
	obs := c.observe(true, true, 1, 200, ae(48_000), atMs(1000))
	if obs.Event != pclkNone || !pclkNear(obs.PosSec, 1.0, 1e-6) {
		t.Fatalf("歌曲 A 1s got %+v, want 1.0", obs)
	}
	obs = c.observe(true, true, 200, 200, ae(9_600_000), atMs(200_000))
	if obs.Event != pclkNone || !pclkNear(obs.PosSec, 200.0, 1e-6) {
		t.Fatalf("歌曲 A 200s got %+v, want 200.0", obs)
	}

	// 无缝切歌到歌曲 B：同 AEAddr，AEFrames 不归零继续递增（9_602_400）
	initPos := c.resetTrack(true, true, 0, 180, ae(9_602_400), atMs(200_050))
	if !pclkNear(initPos, 0.0, 1e-6) || !c.IsPlaying() {
		t.Fatalf("歌曲 B resetTrack 应从 0s 起步，got initPos=%.3f playing=%v", initPos, c.IsPlaying())
	}

	// 按新增帧数推进：+2400 -> 0.05s，+48000 -> 1.00s，+96000 -> 2.00s
	obs = c.observe(true, true, 0, 180, ae(9_604_800), atMs(200_100))
	if obs.Event != pclkNone || !pclkNear(obs.PosSec, 0.05, 1e-6) {
		t.Fatalf("歌曲 B +2400 帧应为 0.05s，got %+v", obs)
	}
	obs = c.observe(true, true, 1, 180, ae(9_650_400), atMs(201_050))
	if obs.Event != pclkNone || !pclkNear(obs.PosSec, 1.0, 1e-6) {
		t.Fatalf("歌曲 B +48000 帧应为 1.00s，got %+v", obs)
	}
	obs = c.observe(true, true, 2, 180, ae(9_698_400), atMs(202_050))
	if obs.Event != pclkNone || !pclkNear(obs.PosSec, 2.0, 1e-6) {
		t.Fatalf("歌曲 B +96000 帧应为 2.00s，got %+v", obs)
	}

	// 若无缝切歌当拍尚未拿到 AE 样本（AgentClockNone），次拍才拿到延续帧数 9_700_800，同样不得串用旧锚点
	initPos2 := c.resetTrack(true, true, 0, 180, mem.AgentClockSample{Kind: mem.AgentClockNone}, atMs(300_000))
	if !pclkNear(initPos2, 0.0, 1e-6) {
		t.Fatalf("歌曲 C resetTrack(none) 应为 0.0，got %.3f", initPos2)
	}
	obs = c.observe(true, true, 0, 180, ae(9_700_800), atMs(300_050))
	if obs.Event != pclkNone || !pclkNear(obs.PosSec, 0.0, 1e-6) {
		t.Fatalf("歌曲 C 首帧到达应重锚在 0.0s，got %+v", obs)
	}
	obs = c.observe(true, true, 0, 180, ae(9_703_200), atMs(300_100))
	if obs.Event != pclkNone || !pclkNear(obs.PosSec, 0.05, 1e-6) {
		t.Fatalf("歌曲 C 次拍应按新增帧推进至 0.05s，got %+v", obs)
	}
}

// AMPLibraryAgent.exe 重启断连出现数拍 AgentClockNone 时，必须强制清空 aeAnchorValid；
// 重连后即便巧合命中同 AEAddr 且 AEFrames >= 旧 anchorFrames，亦必须重新锚定而非套用旧锚点。
//
// 变异自证（已实测）：
//   - 去掉 observePlaying 进入非 AudioEngine（AgentClockNone）第三档时清空 aeAnchorValid：
//     本用例在 2050/2500/3000ms 空窗拍均检出 aeAnchorValid==true，且 3050ms 重连拍错套旧锚点
//     （awaitUIStep=false 并挂起 18.33s 假 seek），本用例与 TestPreciseClockFallbackUISeekInvalidatesStaleAEAnchor 均变红。
func TestPreciseClockAgentDisconnectClearsAEAnchor(t *testing.T) {
	ae := func(frames float64) mem.AgentClockSample {
		return mem.AgentClockSample{
			Kind:         mem.AgentClockAudioEngine,
			AEAddr:       0xC000,
			AESampleRate: 48000,
			AEFrames:     frames,
		}
	}
	none := mem.AgentClockSample{Kind: mem.AgentClockNone}

	var c preciseClock
	c.resetTrack(true, true, 10, 240, ae(100_000), atMs(0))
	obs := c.observe(true, true, 11, 240, ae(148_000), atMs(1000))
	if obs.Event != pclkNone || !pclkNear(obs.PosSec, 11.0, 1e-6) {
		t.Fatalf("1000ms got %+v, want 11.0", obs)
	}
	obs = c.observe(true, true, 12, 240, ae(196_000), atMs(2000))
	if obs.Event != pclkNone || !pclkNear(obs.PosSec, 12.0, 1e-6) {
		t.Fatalf("2000ms got %+v, want 12.0", obs)
	}

	// AMPLibraryAgent.exe 退出重连空窗：数拍 AgentClockNone，必须强制清 aeAnchorValid
	for _, tc := range []struct {
		ms int
		ui float64
	}{
		{2050, 12},
		{2500, 12},
		{3000, 13},
	} {
		obs = c.observe(true, true, tc.ui, 240, none, atMs(tc.ms))
		if obs.Event != pclkNone {
			t.Fatalf("%dms 断连空窗不应产生事件，got %+v", tc.ms, obs)
		}
		if c.aeAnchorValid {
			t.Errorf("%dms 非 AgentClockAudioEngine 拍必须强制置 aeAnchorValid=false", tc.ms)
		}
	}
	if !pclkNear(obs.PosSec, 13.0, 1e-6) {
		t.Fatalf("3000ms 空窗期 UIPos 推进至 13.0，got %.3f", obs.PosSec)
	}

	// 重连：巧合复用同 AEAddr=0xC000 且 AEFrames=500_000 (>= 旧 anchorFrames=100_000)；
	// 若错套旧锚点会算出 10.0 + (500000-100000)/48000 = 18.333s 并在两拍内误发 pclkSeek！
	obs = c.observe(true, true, 13, 240, ae(500_000), atMs(3050))
	if obs.Event != pclkNone || !pclkNear(obs.PosSec, 13.0, 1e-6) || !c.awaitUIStep {
		t.Fatalf("重连首拍应以新帧重锚在 13.0 并置 awaitUIStep=true，got %+v await=%v", obs, c.awaitUIStep)
	}
	obs = c.observe(true, true, 13, 240, ae(502_400), atMs(3100))
	if obs.Event != pclkNone || !pclkNear(obs.PosSec, 13.05, 1e-6) {
		t.Fatalf("重连次拍应按新锚点推进至 13.05 且不误发 seek，got %+v", obs)
	}
	obs = c.observe(true, true, 14, 240, ae(524_000), atMs(3550))
	if obs.Event != pclkNone || !pclkNear(obs.PosSec, 14.0, 1e-6) || c.awaitUIStep {
		t.Fatalf("重连后首次跨秒偏差 >0.20s 应精确校准至 14.0 并清除 awaitUIStep，got %+v await=%v", obs, c.awaitUIStep)
	}
}

// 回归 p2_t5_r1 发现 1（272-pause-resume-anchor）：
// 无拖动的短暂暂停（< 350ms）恢复播放必须复用冻结续接机制保留 pauseHoldPos 亚秒锚点，
// 覆盖 UI 停更超 2s（防重锚回退与误报 pclkSeek）、AE 恢复同拍就位/迟到 1 拍就位、以及 46.31 无 310ms 停滞。
func TestPreciseClockPausePendingNoDragResumePreservesSubSecondAnchor(t *testing.T) {
	ae := func(addr uintptr, frames float64) mem.AgentClockSample {
		return mem.AgentClockSample{
			Kind:         mem.AgentClockAudioEngine,
			AEAddr:       addr,
			AESampleRate: 48000,
			AEFrames:     frames,
		}
	}
	none := mem.AgentClockSample{Kind: mem.AgentClockNone}

	t.Run("UI停更超2s短暂暂停100ms恢复同拍重建AE无假seek且从13.0推进", func(t *testing.T) {
		var c preciseClock
		c.resetTrack(true, true, 10, 240, ae(0xD000, 10_000), atMs(0))
		// UI 停更在 10，AE 正常推进 3.0s 至 13.0s
		obs := c.observe(true, true, 10, 240, ae(0xD000, 10_000+144_000), atMs(3000))
		if obs.Event != pclkNone || !pclkNear(obs.PosSec, 13.0, 1e-6) {
			t.Fatalf("3000ms 前置推进 got %+v, want 13.0", obs)
		}

		// 短暂 100ms !playing（3050ms..3100ms），同 uiPos=10
		for _, ms := range []int{3050, 3100} {
			obs = c.observe(false, true, 10, 240, ae(0xD000, 0), atMs(ms))
			if obs.Event != pclkNone || !c.IsPlaying() || !pclkNear(obs.PosSec, 13.0, 1e-6) {
				t.Fatalf("%dms 短暂暂停应冻结在 13.0 且 IsPlaying=true，got %+v playing=%v", ms, obs, c.IsPlaying())
			}
		}

		// 3150ms 同 uiPos=10 恢复播放，同拍重建新 AE(0xD100, frames=2400)
		obs = c.observe(true, true, 10, 240, ae(0xD100, 2400), atMs(3150))
		if obs.Event != pclkNone || !c.IsPlaying() || !pclkNear(obs.PosSec, 13.0, 1e-6) || c.awaitUIStep {
			t.Fatalf("3150ms 无拖动恢复应从 13.0 无缝续接且 awaitUIStep=false，got %+v playing=%v await=%v", obs, c.IsPlaying(), c.awaitUIStep)
		}

		// 次拍 3200ms、3250ms：不得误报 pclkSeek@10，必须按新增帧精确推进至 13.05、13.10
		obs = c.observe(true, true, 10, 240, ae(0xD100, 4800), atMs(3200))
		if obs.Event != pclkNone || !pclkNear(obs.PosSec, 13.05, 1e-6) {
			t.Fatalf("3200ms 应推进至 13.05 且零假 seek，got %+v", obs)
		}
		obs = c.observe(true, true, 10, 240, ae(0xD100, 7200), atMs(3250))
		if obs.Event != pclkNone || !pclkNear(obs.PosSec, 13.10, 1e-6) {
			t.Fatalf("3250ms 应推进至 13.10 且零假 seek，got %+v", obs)
		}
	})

	t.Run("UI停更超2s短暂暂停100ms恢复AE迟到1拍就位仍从13.0无缝续接", func(t *testing.T) {
		var c preciseClock
		c.resetTrack(true, true, 10, 240, ae(0xD200, 10_000), atMs(0))
		c.observe(true, true, 10, 240, ae(0xD200, 10_000+144_000), atMs(3000))
		c.observe(false, true, 10, 240, none, atMs(3050))
		c.observe(false, true, 10, 240, none, atMs(3100))

		// 3150ms 恢复拍尚无 AE 样本（AgentClockNone）
		obs := c.observe(true, true, 10, 240, none, atMs(3150))
		if obs.Event != pclkNone || !c.IsPlaying() || !pclkNear(obs.PosSec, 13.0, 1e-6) {
			t.Fatalf("3150ms 恢复拍（无 AE）应维持 13.0 且无事件，got %+v playing=%v", obs, c.IsPlaying())
		}
		// 3200ms 迟到 1 拍 AE 重建就位：应复用冻结锚点 13.0 且 awaitUIStep=false
		obs = c.observe(true, true, 10, 240, ae(0xD300, 2400), atMs(3200))
		if obs.Event != pclkNone || !pclkNear(obs.PosSec, 13.0, 1e-6) || c.awaitUIStep {
			t.Fatalf("3200ms 迟到 AE 应续接 13.0 且 awaitUIStep=false，got %+v await=%v", obs, c.awaitUIStep)
		}
		// 3250ms +2400 帧精确推进至 13.05，零假 seek
		obs = c.observe(true, true, 10, 240, ae(0xD300, 4800), atMs(3250))
		if obs.Event != pclkNone || !pclkNear(obs.PosSec, 13.05, 1e-6) {
			t.Fatalf("3250ms 迟到续接后应推进至 13.05，got %+v", obs)
		}
	})

	t.Run("冻结于46.31无拖动恢复次拍直接推进无310ms停滞", func(t *testing.T) {
		var c preciseClock
		c.resetTrack(true, true, 46, 240, ae(0xD400, 10_000), atMs(0))
		obs := c.observe(true, true, 46, 240, ae(0xD400, 10_000+14_880), atMs(310))
		if !pclkNear(obs.PosSec, 46.31, 1e-6) {
			t.Fatalf("前置推进 got %.3f, want 46.31", obs.PosSec)
		}
		c.observe(false, true, 46, 240, ae(0xD400, 0), atMs(350))
		c.observe(false, true, 46, 240, none, atMs(400))

		// 450ms 同 uiPos=46 恢复并重建 AE
		obs = c.observe(true, true, 46, 240, ae(0xD500, 2400), atMs(450))
		if obs.Event != pclkNone || !c.IsPlaying() || !pclkNear(obs.PosSec, 46.31, 1e-6) || c.awaitUIStep {
			t.Fatalf("450ms 无拖动恢复应续接 46.31 且 awaitUIStep=false，got %+v await=%v", obs, c.awaitUIStep)
		}
		// 500ms (+2400 帧 = +0.05s) 必须直接推进至 46.36，不得停滞等待追过 310ms
		obs = c.observe(true, true, 46, 240, ae(0xD500, 4800), atMs(500))
		if obs.Event != pclkNone || !pclkNear(obs.PosSec, 46.36, 1e-6) {
			t.Fatalf("500ms 次拍应直接推进至 46.36（无 310ms 停滞），got %+v", obs)
		}
	})

	t.Run("迟到AE窗口内次拍AE到达同时UI跨秒10到11从13.0重锚零pclkSeek", func(t *testing.T) {
		var c preciseClock
		c.resetTrack(true, true, 10, 240, ae(0xD600, 10_000), atMs(0))
		c.observe(true, true, 10, 240, ae(0xD600, 10_000+144_000), atMs(3000)) // estPos=13.0, uiPos=10
		c.observe(false, true, 10, 240, none, atMs(3050))
		c.observe(false, true, 10, 240, none, atMs(3100))

		// 3150ms 恢复拍尚无 AE（uiPos=10）
		obs := c.observe(true, true, 10, 240, none, atMs(3150))
		if obs.Event != pclkNone || !c.IsPlaying() || !pclkNear(obs.PosSec, 13.0, 1e-6) {
			t.Fatalf("3150ms 恢复拍 got %+v playing=%v, want pclkNone @13.0", obs, c.IsPlaying())
		}
		// 3200ms 迟到 AE 到达，同时 uiPos 正常跨秒 10 -> 11：必须命中冻结续接从 13.0 重锚，零 seek
		obs = c.observe(true, true, 11, 240, ae(0xD700, 2400), atMs(3200))
		if obs.Event != pclkNone || !pclkNear(obs.PosSec, 13.0, 1e-6) || c.awaitUIStep {
			t.Fatalf("3200ms 迟到 AE 同拍 UI 跨秒 10->11 应从 13.0 重锚且 awaitUIStep=false，got %+v await=%v", obs, c.awaitUIStep)
		}
		// 3250ms 按新增帧推进至 13.05，绝不误报 pclkSeek @11
		obs = c.observe(true, true, 11, 240, ae(0xD700, 4800), atMs(3250))
		if obs.Event != pclkNone || !pclkNear(obs.PosSec, 13.05, 1e-6) {
			t.Fatalf("3250ms 应推进至 13.05 且零假 seek，got %+v", obs)
		}
	})

	t.Run("AE迟到两拍且中间拍UI跨秒10到11仍从13.0重锚零pclkSeek", func(t *testing.T) {
		var c preciseClock
		c.resetTrack(true, true, 10, 240, ae(0xD800, 10_000), atMs(0))
		c.observe(true, true, 10, 240, ae(0xD800, 10_000+144_000), atMs(3000)) // estPos=13.0, uiPos=10
		c.observe(false, true, 10, 240, none, atMs(3050))
		c.observe(false, true, 10, 240, none, atMs(3100))

		// 3150ms 恢复拍 AgentClockNone (uiPos=10)
		obs := c.observe(true, true, 10, 240, none, atMs(3150))
		if obs.Event != pclkNone || !pclkNear(obs.PosSec, 13.0, 1e-6) {
			t.Fatalf("3150ms got %+v, want pclkNone @13.0", obs)
		}
		// 3200ms 仍无 AE 但 UI 跨秒 10 -> 11：同步冻结基线且单调维持 13.0，不挂起 seek
		obs = c.observe(true, true, 11, 240, none, atMs(3200))
		if obs.Event != pclkNone || !pclkNear(obs.PosSec, 13.0, 1e-6) {
			t.Fatalf("3200ms 中间拍 UI 跨秒应保持 pclkNone @13.0，got %+v", obs)
		}
		// 3250ms 迟到 AE 到达：命中冻结续接从 13.0 重锚
		obs = c.observe(true, true, 11, 240, ae(0xD900, 2400), atMs(3250))
		if obs.Event != pclkNone || !pclkNear(obs.PosSec, 13.0, 1e-6) || c.awaitUIStep {
			t.Fatalf("3250ms 迟到 2 拍 AE 应从 13.0 重锚且 awaitUIStep=false，got %+v await=%v", obs, c.awaitUIStep)
		}
		obs = c.observe(true, true, 11, 240, ae(0xD900, 4800), atMs(3300))
		if obs.Event != pclkNone || !pclkNear(obs.PosSec, 13.05, 1e-6) {
			t.Fatalf("3300ms 应推进至 13.05，got %+v", obs)
		}
	})

	t.Run("冻结11.4迟到AE同拍UI正常追赶10到11保留11.4亚秒位置", func(t *testing.T) {
		var c preciseClock
		c.resetTrack(true, true, 10, 240, ae(0xDA00, 10_000), atMs(0))
		c.observe(true, true, 10, 240, ae(0xDA00, 10_000+67_200), atMs(1400)) // estPos=11.4, uiPos=10
		c.observe(false, true, 10, 240, none, atMs(1450))
		c.observe(false, true, 10, 240, none, atMs(1500))

		// 1550ms 恢复拍无 AE，1600ms 迟到 AE 到达且 UI 追赶 10 -> 11
		c.observe(true, true, 10, 240, none, atMs(1550))
		obs := c.observe(true, true, 11, 240, ae(0xDB00, 2400), atMs(1600))
		if obs.Event != pclkNone || !pclkNear(obs.PosSec, 11.4, 1e-6) || c.awaitUIStep {
			t.Fatalf("1600ms 应保留 11.4 亚秒位置且 awaitUIStep=false，got %+v await=%v", obs, c.awaitUIStep)
		}
		obs = c.observe(true, true, 11, 240, ae(0xDB00, 4800), atMs(1650))
		if obs.Event != pclkNone || !pclkNear(obs.PosSec, 11.45, 1e-6) {
			t.Fatalf("1650ms 应推进至 11.45（无 0.4s 停滞），got %+v", obs)
		}
	})

	t.Run("迟到AE窗口内真实回拖10到5与大前跳10到67仍正常报pclkSeek", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			target float64
		}{
			{"真实回拖10到5", 5.0},
			{"大前跳10到67", 67.0},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var c preciseClock
				c.resetTrack(true, true, 10, 240, ae(0xDC00, 10_000), atMs(0))
				c.observe(true, true, 10, 240, ae(0xDC00, 10_000+144_000), atMs(3000)) // estPos=13.0, uiPos=10
				c.observe(false, true, 10, 240, none, atMs(3050))
				c.observe(false, true, 10, 240, none, atMs(3100))
				// 3150ms 恢复拍尚无 AE
				c.observe(true, true, 10, 240, none, atMs(3150))

				// 3200ms、3250ms 发生真实跳转（uiStepped=false），2 拍确认 pclkSeek
				obs := c.observe(true, true, tc.target, 240, ae(0xDD00, 2400), atMs(3200))
				if obs.Event != pclkNone {
					t.Fatalf("3200ms 跳转第 1 拍应挂起确认，got %+v", obs)
				}
				obs = c.observe(true, true, tc.target, 240, ae(0xDD00, 4800), atMs(3250))
				if obs.Event != pclkSeek || !pclkNear(obs.PosSec, tc.target, 1e-6) {
					t.Fatalf("3250ms 跳转第 2 拍应确认 pclkSeek @%.1f，got %+v", tc.target, obs)
				}
			})
		}
	})

	// 回归 p2_t5_r3（272-delayed-ae-catchup-swallows-seek）：
	// 迟到 AE 冻结续接窗口内，单拍 +2.0s（10 -> 12）与分拍累计 +2.0s（10 -> 11 -> 12）
	// 均已达到跳转阈值，严禁被当作正常追赶吸收，必须正常触发 pclkSeek @12。
	t.Run("迟到AE窗口内单拍2.0s拖动10到12不被吞掉正常报pclkSeek", func(t *testing.T) {
		var c preciseClock
		c.resetTrack(true, true, 10, 240, ae(0xDE00, 10_000), atMs(0))
		c.observe(true, true, 10, 240, ae(0xDE00, 10_000+240_000), atMs(5000)) // estPos=15.0, uiPos=10
		c.observe(false, true, 10, 240, none, atMs(5050))
		c.observe(false, true, 10, 240, none, atMs(5100))

		// 5150ms 恢复拍尚无 AE（uiPos=10）
		obs := c.observe(true, true, 10, 240, none, atMs(5150))
		if obs.Event != pclkNone || !pclkNear(obs.PosSec, 15.0, 1e-6) {
			t.Fatalf("5150ms 恢复拍 got %+v, want pclkNone @15.0", obs)
		}
		// 5200ms 迟到 AE 到达且同拍拖动至 ui=12（delta=2.0 >= preciseSeekJumpSec）：第 1 拍挂起
		obs = c.observe(true, true, 12, 240, ae(0xDF00, 2400), atMs(5200))
		if obs.Event != pclkNone {
			t.Fatalf("5200ms 拖动至 12 第 1 拍应挂起确认，got %+v", obs)
		}
		// 5250ms 第 2 拍必须确认 pclkSeek @12.0 并置 awaitUIStep=true
		obs = c.observe(true, true, 12, 240, ae(0xDF00, 4800), atMs(5250))
		if obs.Event != pclkSeek || !pclkNear(obs.PosSec, 12.0, 1e-6) || !c.awaitUIStep {
			t.Fatalf("5250ms 必须确认 pclkSeek @12.0 且 awaitUIStep=true，got %+v await=%v", obs, c.awaitUIStep)
		}
	})

	t.Run("迟到AE窗口内分拍累计2.0s拖动10到11再到12不被吞掉正常报pclkSeek", func(t *testing.T) {
		var c preciseClock
		c.resetTrack(true, true, 10, 240, ae(0xDF10, 10_000), atMs(0))
		c.observe(true, true, 10, 240, ae(0xDF10, 10_000+240_000), atMs(5000)) // estPos=15.0, uiPos=10
		c.observe(false, true, 10, 240, none, atMs(5050))
		c.observe(false, true, 10, 240, none, atMs(5100))

		// 5150ms 恢复拍无 AE（frozenUIPos=10）
		c.observe(true, true, 10, 240, none, atMs(5150))
		// 5200ms 仍无 AE，UI 变为 11（单步 +1.0，frozenUIPos 必须保持 10）
		obs := c.observe(true, true, 11, 240, none, atMs(5200))
		if obs.Event != pclkNone || !pclkNear(obs.PosSec, 15.0, 1e-6) {
			t.Fatalf("5200ms got %+v, want pclkNone @15.0", obs)
		}
		// 5250ms 迟到 AE 到达且 UI 再进到 12（相对 frozenUIPos=10 累计 2.0 >= 2.0）：第 1 拍挂起
		obs = c.observe(true, true, 12, 240, ae(0xDF20, 2400), atMs(5250))
		if obs.Event != pclkNone {
			t.Fatalf("5250ms 分拍累计 2.0s 第 1 拍应挂起确认，got %+v", obs)
		}
		// 5300ms 第 2 拍必须确认 pclkSeek @12.0 并置 awaitUIStep=true
		obs = c.observe(true, true, 12, 240, ae(0xDF20, 4800), atMs(5300))
		if obs.Event != pclkSeek || !pclkNear(obs.PosSec, 12.0, 1e-6) || !c.awaitUIStep {
			t.Fatalf("5300ms 必须确认 pclkSeek @12.0 且 awaitUIStep=true，got %+v await=%v", obs, c.awaitUIStep)
		}
	})

	// 回归 p2_t5_r4（272-delayed-ae-reverse-seek）：
	// 迟到 AE 冻结续接窗口内，追赶后反向回拖（10 -> 11 -> 10）不得被重新匹配吞掉，
	// 且窗内一旦拖离（10 -> 9 -> 10）即不可逆撤销冻结续接资格，次拍回到 10 不得复活。
	t.Run("迟到AE窗口内追赶后反向回拖10到11再回10不被吞掉正常报pclkSeek", func(t *testing.T) {
		var c preciseClock
		c.resetTrack(true, true, 10, 240, ae(0xDF30, 10_000), atMs(0))
		c.observe(true, true, 10, 240, ae(0xDF30, 10_000+240_000), atMs(5000)) // estPos=15.0, uiPos=10
		c.observe(false, true, 10, 240, none, atMs(5050))
		c.observe(false, true, 10, 240, none, atMs(5100))

		// 5150ms 恢复拍无 AE（frozenUIPos=10, aeSyncUIPos=10）
		c.observe(true, true, 10, 240, none, atMs(5150))
		// 5200ms 仍无 AE，UI 追赶至 11（aeSyncUIPos 推进至 11）
		obs := c.observe(true, true, 11, 240, none, atMs(5200))
		if obs.Event != pclkNone || !pclkNear(obs.PosSec, 15.0, 1e-6) {
			t.Fatalf("5200ms got %+v, want pclkNone @15.0", obs)
		}
		// 5250ms 用户回拖至 10 且同拍迟到 AE 到达：因 11->10 反向，不得重新匹配冻结续接，第 1 拍挂起 seek
		obs = c.observe(true, true, 10, 240, ae(0xDF40, 2400), atMs(5250))
		if obs.Event != pclkNone {
			t.Fatalf("5250ms 反向回拖至 10 第 1 拍应挂起确认，got %+v", obs)
		}
		// 5300ms 第 2 拍必须确认 pclkSeek @10.0 并置 awaitUIStep=true
		obs = c.observe(true, true, 10, 240, ae(0xDF40, 4800), atMs(5300))
		if obs.Event != pclkSeek || !pclkNear(obs.PosSec, 10.0, 1e-6) || !c.awaitUIStep {
			t.Fatalf("5300ms 必须确认 pclkSeek @10.0 且 awaitUIStep=true，got %+v await=%v", obs, c.awaitUIStep)
		}
	})

	t.Run("迟到AE窗口内拖离10到9再回到10不可逆撤销冻结续接不复活", func(t *testing.T) {
		var c preciseClock
		c.resetTrack(true, true, 10, 240, ae(0xDF50, 10_000), atMs(0))
		c.observe(true, true, 10, 240, ae(0xDF50, 10_000+19_200), atMs(400)) // estPos=10.4, uiPos=10
		c.observe(false, true, 10, 240, none, atMs(450))
		c.observe(false, true, 10, 240, none, atMs(500))

		// 550ms 恢复拍无 AE（frozenPosSec=10.4, frozenUIPos=10, aeResumeUseFrozen=true）
		c.observe(true, true, 10, 240, none, atMs(550))
		// 600ms 窗内拖离至 9（幅度 1.45s < 2.0s 不挂起 playSeekActive，但必须不可逆撤销 aeResumeUseFrozen）
		obs := c.observe(true, true, 9, 240, none, atMs(600))
		if obs.Event != pclkNone || c.aeResumeUseFrozen {
			t.Fatalf("600ms 窗内拖离至 9 必须立即撤销 aeResumeUseFrozen，got %+v useFrozen=%v", obs, c.aeResumeUseFrozen)
		}
		// 650ms 回到 ui=10 且迟到 AE 到达：不得复活冻结续接，应按 ui=10 重锚并置 awaitUIStep=true
		obs = c.observe(true, true, 10, 240, ae(0xDF60, 2400), atMs(650))
		if obs.Event != pclkNone || !c.awaitUIStep {
			t.Fatalf("650ms 拖离再回 10 不得复活冻结续接，须置 awaitUIStep=true，got %+v await=%v", obs, c.awaitUIStep)
		}
		// 700ms +2400 帧对应 tAE=10.05（尚未追过单调水位 10.4），不应按旧冻结 10.4 错推至 10.45
		obs = c.observe(true, true, 10, 240, ae(0xDF60, 4800), atMs(700))
		if obs.Event != pclkNone || !pclkNear(obs.PosSec, 10.4, 1e-6) {
			t.Fatalf("700ms 以 ui=10 重锚后应单调停在 10.4 而非复活跳至 10.45，got %+v", obs)
		}
	})
}

// 回归 p2_t5_r1 发现 2（272-first-pause-movement）：
// 首次 !playing 拍同拍携带小幅拖动（前拖、回拖、拖到 0s）必须正确置 pauseMoved=true，
// 满 900ms（跳转档）确认暂停输出新位置且后续恢复走新位置并开启 awaitUIStep；
// 正常 1Hz UI 追赶（estPos=11.4, prevUIPos=10 -> uiPos=11）不误判为拖动，仍在 350ms 确认并保留亚秒 11.4。
func TestPreciseClockFirstPauseTickSmallDragDetection(t *testing.T) {
	ae := func(addr uintptr, frames float64) mem.AgentClockSample {
		return mem.AgentClockSample{
			Kind:         mem.AgentClockAudioEngine,
			AEAddr:       addr,
			AESampleRate: 48000,
			AEFrames:     frames,
		}
	}
	none := mem.AgentClockSample{Kind: mem.AgentClockNone}

	t.Run("首拍前拖10到11满900ms确认暂停于11且恢复走11开启awaitUIStep", func(t *testing.T) {
		var c preciseClock
		c.resetTrack(true, true, 10, 240, ae(0xE000, 10_000), atMs(0))
		c.observe(true, true, 10, 240, ae(0xE000, 10_000+9_600), atMs(200)) // estPos=10.2, prevUIPos=10

		// 首拍 !playing 同时前拖至 uiPos=11（高于 estPos=10.2）
		obs := c.observe(false, true, 11, 240, none, atMs(250))
		if obs.Event != pclkNone || !c.IsPlaying() {
			t.Fatalf("250ms 首拍应进入去抖，got %+v playing=%v", obs, c.IsPlaying())
		}
		// 未满 900ms（1149ms）不提前暂停
		obs = c.observe(false, true, 11, 240, none, atMs(1149))
		if obs.Event != pclkNone || !c.IsPlaying() {
			t.Fatalf("1149ms（899ms）首拍前拖不应提前确认暂停，got %+v playing=%v", obs, c.IsPlaying())
		}
		// 静止满 900ms（1150ms）确认真暂停：必须输出 11.0（而非旧 10.2）
		obs = c.observe(false, true, 11, 240, none, atMs(1150))
		if obs.Event != pclkPause || !obs.PauseMoved || c.IsPlaying() || !pclkNear(obs.PosSec, 11.0, 1e-6) {
			t.Fatalf("1150ms 首拍前拖确认暂停应输出 11.0 且 PauseMoved=true，got %+v playing=%v", obs, c.IsPlaying())
		}
		// 后续以 uiPos=11 恢复播放：走 11.0 且开启 awaitUIStep=true
		obs = c.observe(true, true, 11, 240, ae(0xE100, 2400), atMs(1200))
		if obs.Event != pclkResume || !pclkNear(obs.PosSec, 11.0, 1e-6) || !c.awaitUIStep {
			t.Fatalf("1200ms 恢复应采用 11.0 并置 awaitUIStep=true，got %+v await=%v", obs, c.awaitUIStep)
		}
	})

	t.Run("首拍回拖10到9满900ms确认暂停于9且恢复走9开启awaitUIStep", func(t *testing.T) {
		var c preciseClock
		c.resetTrack(true, true, 10, 240, ae(0xE200, 10_000), atMs(0))
		c.observe(true, true, 10, 240, ae(0xE200, 10_000+9_600), atMs(200)) // estPos=10.2, prevUIPos=10

		c.observe(false, true, 9, 240, none, atMs(250))
		obs := c.observe(false, true, 9, 240, none, atMs(1150))
		if obs.Event != pclkPause || c.IsPlaying() || !pclkNear(obs.PosSec, 9.0, 1e-6) {
			t.Fatalf("1150ms 首拍回拖确认暂停应输出 9.0，got %+v playing=%v", obs, c.IsPlaying())
		}
		obs = c.observe(true, true, 9, 240, ae(0xE300, 2400), atMs(1200))
		if obs.Event != pclkResume || !pclkNear(obs.PosSec, 9.0, 1e-6) || !c.awaitUIStep {
			t.Fatalf("1200ms 恢复应采用 9.0 并置 awaitUIStep=true，got %+v await=%v", obs, c.awaitUIStep)
		}
	})

	t.Run("首拍拖到0s满900ms确认暂停于0且恢复走0开启awaitUIStep", func(t *testing.T) {
		var c preciseClock
		c.resetTrack(true, true, 1, 240, ae(0xE400, 10_000), atMs(0))
		c.observe(true, true, 1, 240, ae(0xE400, 10_000+9_600), atMs(200)) // estPos=1.2, prevUIPos=1

		c.observe(false, true, 0, 240, none, atMs(250))
		obs := c.observe(false, true, 0, 240, none, atMs(1150))
		if obs.Event != pclkPause || c.IsPlaying() || !pclkNear(obs.PosSec, 0.0, 1e-6) {
			t.Fatalf("1150ms 首拍拖回 0s 确认暂停应输出 0.0，got %+v playing=%v", obs, c.IsPlaying())
		}
		obs = c.observe(true, true, 0, 240, ae(0xE500, 2400), atMs(1200))
		if obs.Event != pclkResume || !pclkNear(obs.PosSec, 0.0, 1e-6) || !c.awaitUIStep {
			t.Fatalf("1200ms 恢复应采用 0.0 并置 awaitUIStep=true，got %+v await=%v", obs, c.awaitUIStep)
		}
	})

	t.Run("正常1Hz追赶estPos=11.4且uiPos=10到11不误判拖动保留亚秒11.4", func(t *testing.T) {
		var c preciseClock
		c.resetTrack(true, true, 10, 240, ae(0xE600, 10_000), atMs(0))
		obs := c.observe(true, true, 10, 240, ae(0xE600, 10_000+67_200), atMs(1400)) // estPos=11.4, prevUIPos=10
		if !pclkNear(obs.PosSec, 11.4, 1e-6) {
			t.Fatalf("前置推进 got %.3f, want 11.4", obs.PosSec)
		}

		// 首拍 !playing 恰逢 1Hz UI 从 10 追赶刷新至 11（<= estPos=11.4）
		c.observe(false, true, 11, 240, none, atMs(1450))
		obs = c.observe(false, true, 11, 240, none, atMs(1800))
		if obs.Event != pclkPause || obs.PauseMoved || c.IsPlaying() || !pclkNear(obs.PosSec, 11.4, 1e-6) {
			t.Fatalf("1800ms 正常 1Hz 追赶不应误判拖动，应保留亚秒 11.4 且 PauseMoved=false，got %+v playing=%v", obs, c.IsPlaying())
		}
		// 后续同 uiPos=11 恢复播放：无缝续接 11.4 且 awaitUIStep=false
		obs = c.observe(true, true, 11, 240, ae(0xE700, 2400), atMs(1850))
		if obs.Event != pclkResume || !pclkNear(obs.PosSec, 11.4, 1e-6) || c.awaitUIStep {
			t.Fatalf("1850ms 恢复应无缝续接 11.4 且 awaitUIStep=false，got %+v await=%v", obs, c.awaitUIStep)
		}
	})

	// 回归 p2_t5_r2 问题 1（272-stale-ui-catchup-hides-seek）：
	// UI 停更在 10s、AE 推进至 15s 时，用户拖至 12s（或 11.5s）不得被误判为正常 1Hz 追赶。
	t.Run("UI停更在10且AE推进至15首拍拖至12与11.5满900ms确认暂停于新位置", func(t *testing.T) {
		for _, target := range []float64{12.0, 11.5} {
			var c preciseClock
			c.resetTrack(true, true, 10, 240, ae(0xE800, 10_000), atMs(0))
			obs := c.observe(true, true, 10, 240, ae(0xE800, 10_000+240_000), atMs(5000)) // estPos=15.0, prevUIPos=10
			if !pclkNear(obs.PosSec, 15.0, 1e-6) {
				t.Fatalf("前置推进 got %.3f, want 15.0", obs.PosSec)
			}

			c.observe(false, true, target, 240, none, atMs(5050))
			obs = c.observe(false, true, target, 240, none, atMs(5950))
			if obs.Event != pclkPause || c.IsPlaying() || !pclkNear(obs.PosSec, target, 1e-6) {
				t.Fatalf("target=%.1f 满 900ms 必须确认暂停于 %.1f（不得误判为正常追赶输出 15.0），got %+v playing=%v", target, target, obs, c.IsPlaying())
			}
		}
	})

	t.Run("UI停更在10且AE推进至15短暂100ms暂停恢复拍拖至12触发pclkSeek", func(t *testing.T) {
		var c preciseClock
		c.resetTrack(true, true, 10, 240, ae(0xE900, 10_000), atMs(0))
		c.observe(true, true, 10, 240, ae(0xE900, 10_000+240_000), atMs(5000)) // estPos=15.0, uiPos=10
		c.observe(false, true, 10, 240, none, atMs(5050))
		c.observe(false, true, 10, 240, none, atMs(5100))

		// 5150ms 恢复拍携带 uiPos=12（相对 holdPos=15 差 3s >= 2s，且落后 15 超过 1.35s 相位窗）
		obs := c.observe(true, true, 12, 240, ae(0xEA00, 2400), atMs(5150))
		if obs.Event != pclkNone || !c.IsPlaying() {
			t.Fatalf("5150ms 恢复跳转第 1 拍应挂起确认且 IsPlaying=true，got %+v playing=%v", obs, c.IsPlaying())
		}
		obs = c.observe(true, true, 12, 240, ae(0xEA00, 4800), atMs(5200))
		if obs.Event != pclkSeek || !pclkNear(obs.PosSec, 12.0, 1e-6) || !c.awaitUIStep {
			t.Fatalf("5200ms 恢复跳转第 2 拍必须确认 pclkSeek @12.0 并置 awaitUIStep=true，got %+v await=%v", obs, c.awaitUIStep)
		}
	})
}

// 回归 p2_t5_r1 发现 3（272-frozen-tb-pause-position）：
// enterPause 必须严格按「有位移取 uiPos、无位移取 pauseHoldPos」选择冻结位置，
// 冻结 CMTimebase 的 c0 仅作后续暂停中拖动检测基准（frozenTBC0），绝不覆盖冻结位置。
func TestPreciseClockFrozenTBRespectsDebouncePausePosition(t *testing.T) {
	tb := func(rate, c0, pos float64) mem.AgentClockSample {
		return mem.AgentClockSample{
			Kind:     mem.AgentClockCMTimebase,
			TBAddr:   0xF000,
			TBRate:   rate,
			TBC0Sec:  c0,
			TBPosSec: pos,
		}
	}

	t.Run("冻结TB滞留旧c0=46.31而去抖期滑块移至67.42满900ms输出67.42且后续维持67.42", func(t *testing.T) {
		var c preciseClock
		c.resetTrack(true, true, 46, 240, tb(1.0, 46.31, 46.31), atMs(0))

		// 进入去抖后滑块移至 67.42，而冻结 TB 仍滞留旧 c0=46.31
		c.observe(false, true, 46, 240, tb(0, 46.31, 46.31), atMs(50))
		c.observe(false, true, 67.42, 240, tb(0, 46.31, 46.31), atMs(150))
		obs := c.observe(false, true, 67.42, 240, tb(0, 46.31, 46.31), atMs(1049))
		if obs.Event != pclkNone || !c.IsPlaying() {
			t.Fatalf("1049ms（位移后 899ms）不应提前确认暂停，got %+v playing=%v", obs, c.IsPlaying())
		}
		obs = c.observe(false, true, 67.42, 240, tb(0, 46.31, 46.31), atMs(1050))
		if obs.Event != pclkPause || !obs.PauseMoved || c.IsPlaying() || !pclkNear(obs.PosSec, 67.42, 1e-6) {
			t.Fatalf("1050ms 滑块移至 67.42 满 900ms 必须确认暂停于 67.42 且 PauseMoved=true（不被旧 c0=46.31 覆盖），got %+v playing=%v", obs, c.IsPlaying())
		}

		// 后续暂停拍继续收到相同旧 c0=46.31：必须维持 67.42 不倒退、不误报 pclkPausedSeek
		for _, ms := range []int{1100, 1150, 1200} {
			obs = c.observe(false, true, 67.42, 240, tb(0, 46.31, 46.31), atMs(ms))
			if obs.Event != pclkNone || !pclkNear(obs.PosSec, 67.42, 1e-6) {
				t.Fatalf("%dms 相同旧 c0 应维持 67.42，got %+v", ms, obs)
			}
		}

		// 若暂停中 TB c0 随后真正更新至 70.50 并连续 2 拍稳定，仍正常触发 pclkPausedSeek @70.50
		obs = c.observe(false, true, 70, 240, tb(0, 70.50, 70.50), atMs(1250))
		if obs.Event != pclkNone || !pclkNear(obs.PosSec, 67.42, 1e-6) {
			t.Fatalf("1250ms 新 c0 首拍应等待稳定，got %+v", obs)
		}
		obs = c.observe(false, true, 70, 240, tb(0, 70.50, 70.50), atMs(1300))
		if obs.Event != pclkPausedSeek || !pclkNear(obs.PosSec, 70.50, 1e-6) {
			t.Fatalf("1300ms 新 c0 连续 2 拍稳定应触发 pclkPausedSeek @70.50，got %+v", obs)
		}
	})

	t.Run("无位移冻结TB的c0不覆盖按下时刻pauseHoldPos", func(t *testing.T) {
		var c preciseClock
		c.resetTrack(true, true, 10, 240, tb(1.0, 10.20, 10.20), atMs(0))

		// 无滑块位移，但冻结 TB 的 c0 漂移到 10.237
		c.observe(false, true, 10, 240, tb(0, 10.237, 10.237), atMs(50))
		obs := c.observe(false, true, 10, 240, tb(0, 10.237, 10.237), atMs(400))
		if obs.Event != pclkPause || obs.PauseMoved || c.IsPlaying() || !pclkNear(obs.PosSec, 10.20, 1e-6) {
			t.Fatalf("400ms 无位移确认暂停必须输出 pauseHoldPos=10.20 且 PauseMoved=false（不被 c0=10.237 覆盖），got %+v", obs)
		}
		obs = c.observe(false, true, 10, 240, tb(0, 10.237, 10.237), atMs(450))
		if obs.Event != pclkNone || !pclkNear(obs.PosSec, 10.20, 1e-6) {
			t.Fatalf("450ms 相同 c0=10.237 应维持 10.20 不误报拖动，got %+v", obs)
		}
	})
}

// 本地文件点击跳转（515ms / 微幅追赶窗突增升档含改率）、拖动松手尾段（650ms）与按住悬停活跃帧保活（设计 §4.2）：
//  1. 大跨度单击 515ms（第 2 拍跳 500ms）→ 零 pclkPause，恢复确认单次 pclkSeek；
//  2. 微幅单击落入追赶窗（30.0 → 30.7，estPos=30.8）但首拍 AEFrames 含正常 2400 + 重填 18432 且同拍 48k→96k 改率
//     → 按区间起始率 48k 结算超额 0.384s >= 0.20s 单次升档 pauseMoved=true，持续 510ms 恢复零 pclkPause；
//  3. 拖动松手尾段 650ms → 900ms 跳转档吸收，零 pclkPause；
//  4. 按住悬停 1.8s（AEFrames 推进）零假暂停；单次突增升档后 1.0x 推进超 5s 满 5s 硬上限必发 pclkPause；
//     先拖后真暂停排空 950ms 后帧停滞在非零值满 200ms 宽限即发 pclkPause（绝不用 AEFrames==0 判真暂停）。
//
// 变异自证（已实测）：
//   - 将 pauseMoved 确认窗口退回 350ms → 本用例「拖动松手尾段650ms零假暂停仅发单次pclkSeek」在 1100ms 提前发出 pclkPause 变红。
func TestPreciseClockLocalClick510msAndHoverHoldDebounced(t *testing.T) {
	ae := func(addr uintptr, sr, frames float64) mem.AgentClockSample {
		return mem.AgentClockSample{
			Kind:         mem.AgentClockAudioEngine,
			AEAddr:       addr,
			AESampleRate: sr,
			AEFrames:     frames,
		}
	}
	none := mem.AgentClockSample{Kind: mem.AgentClockNone}

	t.Run("大跨度单击515ms且第2拍跳500ms零假暂停仅发单次pclkSeek", func(t *testing.T) {
		var c preciseClock
		c.resetTrack(true, true, 20, 240, ae(0xF100, 48000, 100_000), atMs(0))
		obs := c.observe(true, true, 20, 240, ae(0xF100, 48000, 109_600), atMs(200))
		if !pclkNear(obs.PosSec, 20.20, 1e-6) {
			t.Fatalf("前置播放 got %.3f, want 20.20", obs.PosSec)
		}

		// 250ms 进入 !playing，首拍 UIPos 仍为 20；300ms 第 2 拍跳至 85.0，持续到 750ms（总 515ms，距跳变 465ms）
		frames := 109_600.0
		obs = c.observe(false, true, 20, 240, ae(0xF100, 48000, frames+2400), atMs(250))
		frames += 2400
		if obs.Event != pclkNone || !c.IsPlaying() {
			t.Fatalf("250ms 首拍不应暂停，got %+v playing=%v", obs, c.IsPlaying())
		}
		for ms := 300; ms <= 750; ms += 50 {
			frames += 2400
			obs = c.observe(false, true, 85.0, 240, ae(0xF100, 48000, frames), atMs(ms))
			if obs.Event != pclkNone || !c.IsPlaying() {
				t.Fatalf("%dms 单击跳转 515ms 窗口内不得发 pclkPause，got %+v playing=%v", ms, obs, c.IsPlaying())
			}
		}

		// 765ms（515ms 后）恢复 playing=true 并经 2 拍确认单次 pclkSeek @85.0
		seekCount := 0
		var seekPos float64
		for _, ms := range []int{765, 815} {
			frames += 2400
			obs = c.observe(true, true, 85.0, 240, ae(0xF100, 48000, frames), atMs(ms))
			if !c.IsPlaying() || obs.Event == pclkPause {
				t.Fatalf("%dms 恢复拍不得产生暂停，got %+v playing=%v", ms, obs, c.IsPlaying())
			}
			if obs.Event == pclkSeek {
				seekCount++
				seekPos = obs.PosSec
			}
		}
		if seekCount != 1 || !pclkNear(seekPos, 85.0, 1e-6) {
			t.Fatalf("515ms 单击恢复应确认单次 pclkSeek @85.0，got count=%d pos=%.3f", seekCount, seekPos)
		}
	})

	t.Run("微幅单击落追赶窗且首拍重填超额帧同拍48k切96k升档零假暂停", func(t *testing.T) {
		var c preciseClock
		c.resetTrack(true, true, 30, 240, ae(0xF200, 48000, 100_000), atMs(0))
		// 正常播放至 30.80s（uiPos 仍为 30.0，prevAESR=48000）
		obs := c.observe(true, true, 30, 240, ae(0xF200, 48000, 138_400), atMs(800))
		if !pclkNear(obs.PosSec, 30.80, 1e-6) {
			t.Fatalf("前置播放 got %.3f, want 30.80", obs.PosSec)
		}

		// 850ms 微幅单击至 30.7（落在 [30.0+0.2, 30.8+0.05] 追赶窗内），
		// 同时 AEFrames 推进正常 2400 + 环形缓冲重填 18432 = +20832 帧，且同拍设备采样率 48k -> 96k：
		// 按起始率 48k 结算 dAudio = 20832/48000 = 0.434s，净超额 0.384s >= 0.20s 升档 900ms
		frames := 138_400.0 + 2400 + 18432
		obs = c.observe(false, true, 30.7, 240, ae(0xF200, 96000, frames), atMs(850))
		if obs.Event != pclkNone || !c.IsPlaying() {
			t.Fatalf("850ms 首拍不应暂停，got %+v playing=%v", obs, c.IsPlaying())
		}
		// 后续在 96k 下以 1.0x（每 50ms +4800 帧）维持 !playing 至 1350ms（持续 500ms > 350ms）
		for ms := 900; ms <= 1350; ms += 50 {
			frames += 4800
			obs = c.observe(false, true, 30.7, 240, ae(0xF200, 96000, frames), atMs(ms))
			if obs.Event != pclkNone || !c.IsPlaying() {
				t.Fatalf("%dms 微幅单击 510ms 内必须由超额帧升档保活不得假暂停，got %+v playing=%v", ms, obs, c.IsPlaying())
			}
		}
		// 1360ms（510ms 后）恢复播放：零假暂停
		frames += 960
		obs = c.observe(true, true, 30.7, 240, ae(0xF200, 96000, frames), atMs(1360))
		if obs.Event == pclkPause || !c.IsPlaying() {
			t.Fatalf("1360ms 恢复播放全程不得假暂停，got %+v playing=%v", obs, c.IsPlaying())
		}
	})

	t.Run("拖动松手尾段650ms零假暂停仅发单次pclkSeek", func(t *testing.T) {
		var c preciseClock
		c.resetTrack(true, true, 20, 240, ae(0xF300, 48000, 50_000), atMs(0))
		c.observe(true, true, 20, 240, ae(0xF300, 48000, 59_600), atMs(200))

		// 250ms..750ms 持续拖动至 110.0s
		c.observe(false, true, 20.0, 240, none, atMs(250))
		for step := 1; step <= 5; step++ {
			ui := 20.0 + float64(step)*18.0
			obs := c.observe(false, true, ui, 240, none, atMs(250+step*100))
			if obs.Event != pclkNone || !c.IsPlaying() {
				t.Fatalf("拖动中不应暂停，got %+v playing=%v", obs, c.IsPlaying())
			}
		}
		// 松手尾段：uiPos 静止在 110.0 持续 650ms（750ms -> 1400ms，无 AE 推进）仍落于 900ms 基础档内
		for ms := 800; ms <= 1400; ms += 50 {
			obs := c.observe(false, true, 110.0, 240, none, atMs(ms))
			if obs.Event != pclkNone || !c.IsPlaying() {
				t.Fatalf("%dms 拖动松手尾段 650ms 不得误判暂停，got %+v playing=%v", ms, obs, c.IsPlaying())
			}
		}
		// 1450ms、1500ms 恢复播放并确认单次 pclkSeek @110.0
		seekCount := 0
		for _, ms := range []int{1450, 1500} {
			obs := c.observe(true, true, 110.0, 240, ae(0xF300, 48000, 90_000+float64(ms-1400)*48), atMs(ms))
			if obs.Event == pclkPause || !c.IsPlaying() {
				t.Fatalf("%dms 恢复拍不得暂停，got %+v playing=%v", ms, obs, c.IsPlaying())
			}
			if obs.Event == pclkSeek {
				seekCount++
			}
		}
		if seekCount != 1 {
			t.Fatalf("拖动松手尾段 650ms 恢复应仅发 1 次 pclkSeek，got %d", seekCount)
		}
	})

	t.Run("按住悬停1.8s保活_突增后1.0x推满5s必暂停_先拖后停滞200ms必暂停", func(t *testing.T) {
		// 4a. 按住滑块悬停 1.8s（AEFrames 持续推进）：全程零假暂停
		var c1 preciseClock
		c1.resetTrack(true, true, 30, 240, ae(0xF400, 48000, 100_000), atMs(0))
		c1.observe(true, true, 30, 240, ae(0xF400, 48000, 109_600), atMs(200))
		frames := 109_600.0
		// 250ms 拖到 90.0 后按住悬停 1.8s 至 2050ms，每 50ms 帧推进 +2400
		for ms := 250; ms <= 2050; ms += 50 {
			frames += 2400
			obs := c1.observe(false, true, 90.0, 240, ae(0xF400, 48000, frames), atMs(ms))
			if obs.Event != pclkNone || !c1.IsPlaying() {
				t.Fatalf("悬停 1.8s 期间 %dms 不得假暂停，got %+v playing=%v", ms, obs, c1.IsPlaying())
			}
		}
		frames += 2400
		obs := c1.observe(true, true, 90.0, 240, ae(0xF400, 48000, frames), atMs(2100))
		if obs.Event == pclkPause || !c1.IsPlaying() {
			t.Fatalf("悬停 1.8s 松手恢复不得产生暂停，got %+v playing=%v", obs, c1.IsPlaying())
		}

		// 4b. 一次突增升档后 UIPos 不动、IsPlaying=false 且 AEFrames 按 1.0x 持续推进超 5s：
		// 因 !pauseMoved 限制绝不重复重置 pauseSince，满 5s 硬上限必确认发出 pclkPause
		var c2 preciseClock
		c2.resetTrack(true, true, 30, 240, ae(0xF410, 48000, 100_000), atMs(0))
		c2.observe(true, true, 30, 240, ae(0xF410, 48000, 109_600), atMs(200))
		// 250ms 进入 !playing 并首拍突增 +20832 帧升档 pauseMoved=true
		f2 := 109_600.0 + 20832
		obs = c2.observe(false, true, 30.0, 240, ae(0xF410, 48000, f2), atMs(250))
		if obs.Event != pclkNone || !c2.IsPlaying() {
			t.Fatalf("突增升档首拍不应暂停，got %+v playing=%v", obs, c2.IsPlaying())
		}
		// 300ms..5200ms（自 250ms 起满 4950ms < 5000ms）持续 1.0x 推进保持保活
		for ms := 300; ms <= 5200; ms += 50 {
			f2 += 2400
			obs = c2.observe(false, true, 30.0, 240, ae(0xF410, 48000, f2), atMs(ms))
			if obs.Event != pclkNone || !c2.IsPlaying() {
				t.Fatalf("未满 5s 硬上限（%dms）应继续活跃帧保活，got %+v playing=%v", ms, obs, c2.IsPlaying())
			}
		}
		// 5250ms（自 250ms 起满 5.0s 硬上限）：即使 AEFrames 仍在 1.0x 推进也必确认发出 pclkPause
		f2 += 2400
		obs = c2.observe(false, true, 30.0, 240, ae(0xF410, 48000, f2), atMs(5250))
		if obs.Event != pclkPause || c2.IsPlaying() {
			t.Fatalf("满 5s 硬上限（5250ms）必确认发出 pclkPause，got %+v playing=%v", obs, c2.IsPlaying())
		}

		// 4c. 先拖后真暂停：95.0s 静止、同 AEAddr 排空 950ms 后帧停滞在非零值，超 200ms 宽限（~1.15s~1.20s）必发 pclkPause
		var c3 preciseClock
		c3.resetTrack(true, true, 30, 240, ae(0xF420, 48000, 100_000), atMs(0))
		c3.observe(true, true, 30, 240, ae(0xF420, 48000, 109_600), atMs(200))
		f3 := 109_600.0
		// 250ms 拖到 95.0 并开始排空 950ms 至 1200ms
		for ms := 250; ms <= 1200; ms += 50 {
			f3 += 2400
			obs = c3.observe(false, true, 95.0, 240, ae(0xF420, 48000, f3), atMs(ms))
			if obs.Event != pclkNone || !c3.IsPlaying() {
				t.Fatalf("排空期 %dms 应保活不暂停，got %+v playing=%v", ms, obs, c3.IsPlaying())
			}
		}
		// 1200ms 起帧停滞在非零值 f3（绝不归零）：1250..1400ms（<=200ms 宽限）仍保活，1401ms/1450ms（~1.15s~1.20s）必发 pclkPause
		for _, ms := range []int{1250, 1300, 1350, 1400} {
			obs = c3.observe(false, true, 95.0, 240, ae(0xF420, 48000, f3), atMs(ms))
			if obs.Event != pclkNone || !c3.IsPlaying() {
				t.Fatalf("帧停滞 <=200ms 宽限内（%dms）应继续保活，got %+v playing=%v", ms, obs, c3.IsPlaying())
			}
		}
		obs = c3.observe(false, true, 95.0, 240, ae(0xF420, 48000, f3), atMs(1401))
		if obs.Event != pclkPause || !obs.PauseMoved || c3.IsPlaying() || !pclkNear(obs.PosSec, 95.0, 1e-6) {
			t.Fatalf("排空 950ms 后停滞超 200ms（1401ms，总 1151ms）必确认发 pclkPause @95.0（不得要求 AEFrames==0），got %+v playing=%v", obs, c3.IsPlaying())
		}

		// 4d. 回归 p3_t9_r1 发现 1：持续拖动滑块每 100ms 改变 UIPos 刷新 pauseSince 且同址 AEFrames 持续推进，
		// 满 5s 硬上限（pauseEnteredAt + 5000ms）当拍必须无条件确认发出 pclkPause，不得被 900ms 门控遮蔽。
		var c4 preciseClock
		c4.resetTrack(true, true, 30, 240, ae(0xF430, 48000, 100_000), atMs(0))
		c4.observe(true, true, 30, 240, ae(0xF430, 48000, 109_600), atMs(200))
		f4 := 109_600.0
		// 250ms 进入 pausePending 并拖到 40.0，随后每 100ms 移动 +1.0s 持续至 5150ms（距 250ms 为 4900ms < 5000ms）
		for step := 0; step <= 49; step++ {
			ms := 250 + step*100
			f4 += 4800
			ui := 40.0 + float64(step)
			obs = c4.observe(false, true, ui, 240, ae(0xF430, 48000, f4), atMs(ms))
			if obs.Event != pclkNone || !c4.IsPlaying() {
				t.Fatalf("持续拖动未满 5s（%dms）不应提前暂停，got %+v playing=%v", ms, obs, c4.IsPlaying())
			}
		}
		// 5250ms（距 pauseEnteredAt=250ms 恰好满 5.0s）即使本拍 UIPos 继续变化（89 -> 90）且 AEFrames 仍在推进，必确认 pclkPause
		f4 += 4800
		obs = c4.observe(false, true, 90.0, 240, ae(0xF430, 48000, f4), atMs(5250))
		if obs.Event != pclkPause || !obs.PauseMoved || c4.IsPlaying() || !pclkNear(obs.PosSec, 90.0, 1e-6) {
			t.Fatalf("持续拖动满 5s 硬上限（5250ms）必须无条件确认发 pclkPause @90.0，got %+v playing=%v", obs, c4.IsPlaying())
		}
	})
}

// 原位真暂停响应守卫（设计 §4.2）：
//  1. 本地真暂停原位不动 + AEFrames 按 1.0x 排空且含同址 48k→96k / 96k→48k 改率，仍在 350ms 准时发 pclkPause；
//  2. 在线歌真暂停第 2 拍迟到正常 1Hz UIPos 追赶（68.77 → 69.58），不误升档到 900ms，仍在 350ms 准时发 pclkPause。
//
// 变异自证（已实测）：
//   - 将 !pauseMoved 误拉长到 900ms → 本用例两个子用例在 350ms 处均返回 pclkNone 且 playing=true 而变红。
func TestPreciseClockLocalTruePauseDrainingFramesStillPausesAt350ms(t *testing.T) {
	ae := func(addr uintptr, sr, frames float64) mem.AgentClockSample {
		return mem.AgentClockSample{
			Kind:         mem.AgentClockAudioEngine,
			AEAddr:       addr,
			AESampleRate: sr,
			AEFrames:     frames,
		}
	}
	tb := func(rate, c0, pos float64) mem.AgentClockSample {
		return mem.AgentClockSample{
			Kind:     mem.AgentClockCMTimebase,
			TBAddr:   0xF500,
			TBRate:   rate,
			TBC0Sec:  c0,
			TBPosSec: pos,
		}
	}

	t.Run("本地真暂停原位不动1.0x排空含48k与96k双向改率仍在350ms准时暂停", func(t *testing.T) {
		var c preciseClock
		c.resetTrack(true, true, 40, 240, ae(0xF510, 48000, 100_000), atMs(0))
		obs := c.observe(true, true, 40, 240, ae(0xF510, 48000, 109_600), atMs(200))
		if !pclkNear(obs.PosSec, 40.20, 1e-6) {
			t.Fatalf("前置播放 got %.3f, want 40.20", obs.PosSec)
		}

		// 250ms 进入真暂停（UIPos 恒 40 不动），排空期间每 50ms 严格按当前段起始采样率推进 1.0x 帧并多次 48k<->96k 改率
		frames := 109_600.0
		steps := []struct {
			ms     int
			prevSR float64
			nextSR float64
		}{
			{250, 48000, 96000}, // 旧 48k 推进 50ms (+2400)，切换至 96k
			{300, 96000, 96000}, // 96k 推进 50ms (+4800)
			{350, 96000, 48000}, // 旧 96k 推进 50ms (+4800)，切换回 48k
			{400, 48000, 48000}, // 48k 推进 50ms (+2400)
			{450, 48000, 96000}, // 旧 48k 推进 50ms (+2400)，再切至 96k
			{500, 96000, 48000}, // 旧 96k 推进 50ms (+4800)，再切回 48k
			{550, 48000, 48000}, // 满 300ms (<350ms) 仍不暂停
		}
		for _, st := range steps {
			frames += st.prevSR * 0.05
			obs = c.observe(false, true, 40, 240, ae(0xF510, st.nextSR, frames), atMs(st.ms))
			if obs.Event != pclkNone || !c.IsPlaying() {
				t.Fatalf("未满 350ms（%dms）不应提前暂停，got %+v playing=%v", st.ms, obs, c.IsPlaying())
			}
		}

		// 600ms（满 350ms）准时发出 pclkPause @40.20 且 PauseMoved=false
		frames += 48000 * 0.05
		obs = c.observe(false, true, 40, 240, ae(0xF510, 48000, frames), atMs(600))
		if obs.Event != pclkPause || obs.PauseMoved || c.IsPlaying() || !pclkNear(obs.PosSec, 40.20, 1e-6) {
			t.Fatalf("本地真暂停 1.0x 排空含双向改率满 350ms（600ms）必须准时发 pclkPause @40.20 且 PauseMoved=false，got %+v playing=%v", obs, c.IsPlaying())
		}
	})

	t.Run("在线歌真暂停第2拍迟到正常1Hz追赶68.77到69.58仍在350ms准时暂停", func(t *testing.T) {
		var c preciseClock
		c.resetTrack(true, true, 68.77, 240, tb(1.0, 69.55, 69.55), atMs(0))
		obs := c.observe(true, true, 68.77, 240, tb(1.0, 69.55, 69.60), atMs(50))
		if !pclkNear(obs.PosSec, 69.60, 1e-6) {
			t.Fatalf("前置播放 got %.3f, want 69.60", obs.PosSec)
		}

		// 100ms 进入 !playing，首拍 UIPos 仍停在 68.77
		obs = c.observe(false, true, 68.77, 240, tb(0, 69.60, 69.60), atMs(100))
		if obs.Event != pclkNone || !c.IsPlaying() {
			t.Fatalf("100ms 首拍不应提前暂停，got %+v playing=%v", obs, c.IsPlaying())
		}
		// 150ms 第 2 拍迟到正常 1Hz UIPos 追赶至 69.58（<= pauseHoldPos=69.60）：不得误升档为 pauseMoved 或重置 pauseSince
		obs = c.observe(false, true, 69.58, 240, tb(0, 69.60, 69.60), atMs(150))
		if obs.Event != pclkNone || !c.IsPlaying() {
			t.Fatalf("150ms 未满 350ms 不应暂停，got %+v playing=%v", obs, c.IsPlaying())
		}
		obs = c.observe(false, true, 69.58, 240, tb(0, 69.60, 69.60), atMs(449))
		if obs.Event != pclkNone || !c.IsPlaying() {
			t.Fatalf("449ms（349ms）不应提前暂停，got %+v playing=%v", obs, c.IsPlaying())
		}
		// 450ms（自 100ms 满 350ms）必须准时确认暂停于 69.60 且 PauseMoved=false
		obs = c.observe(false, true, 69.58, 240, tb(0, 69.60, 69.60), atMs(450))
		if obs.Event != pclkPause || obs.PauseMoved || c.IsPlaying() || !pclkNear(obs.PosSec, 69.60, 1e-6) {
			t.Fatalf("在线真暂停第 2 拍迟到追赶满 350ms（450ms）必须准时发 pclkPause @69.60 且 PauseMoved=false，got %+v playing=%v", obs, c.IsPlaying())
		}
	})
}
