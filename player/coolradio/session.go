package coolradio

import (
	"context"
	"errors"
	"time"

	"Metabox-Nexus-PlayerCap/i18n"
	"Metabox-Nexus-PlayerCap/player"
	"Metabox-Nexus-PlayerCap/player/coolradio/cdp"
	"Metabox-Nexus-PlayerCap/player/coolradio/watchdog"
	"Metabox-Nexus-PlayerCap/telemetry"
)

// coverBudget 是一次封面下载的上限。曲目封面多为 Apple 图床原图（如 3000×3000），经代理时默认的 5 s 常下不完（#305）；
// 电台不出歌词，封面晚到无碍。
const coverBudget = 20 * time.Second

// fetchCover 与 spawn 是封面任务的 seam：离线测试替换它们，以决定下载的结果与任务的先后；reportOnce 供离线测试计数。
// 生产恒为下面的实现。
var (
	reportOnce = telemetry.ReportOnce
	fetchCover = player.FetchCoverBase64Context
	spawn      = func(f func()) {
		go func() {
			defer telemetry.Guard()
			f()
		}()
	}
)

// displayItem 是 COOL Radio 播放栏此刻显示的一项：歌曲项或节目项（设计 2.1）。
type displayItem struct {
	key     string // 换项键：电台 + 类别 + 内容（设计 2.4）
	name    string
	singer  string
	title   string
	cover   string // 还原后的封面原地址，可为空（设计 2.3）
	playing bool
}

// pageSource 是一次连接上的页面（cdp.Client）。Evaluate 求值抛异常或结果不是字符串时返回 cdp.ErrEvalFailed，
// 连接照常可用；返回别的错误即连接已不可用。
type pageSource interface {
	Evaluate(ctx context.Context, expression string, userGesture bool) (string, error)
	Close() error
}

// session 是一次连接内对外发出的状态。只由会话的轮询 goroutine 读写。
type session struct {
	p   *CoolRadioPlayer
	ctx context.Context
	src pageSource
	cur *displayItem // 已宣告、未清屏的一项；nil 即没有
	gen uint64       // cur 的封面代次：宣告与每次换图各取一次
	// noItemClear：本次进入「没有显示项」的 clear_song_data 尚未入队。会话开始与每个别的判定的拍置真，入队即置假。
	noItemClear bool
	verLogged   bool
	ready       watchdog.Ready // 连接之前 EnsureDebugMode 就绪时见到的宿主与浏览器进程
	resume      resumeState
}

func newSession(p *CoolRadioPlayer, ctx context.Context) *session {
	return &session{p: p, ctx: ctx, noItemClear: true}
}

// runSession 在一次连接上每拍读一次页面，直到连接断开、读数超时或 ctx 取消（设计 4.3、4.4）。
func (p *CoolRadioPlayer) runSession(ctx context.Context, src pageSource, ready watchdog.Ready) {
	s := newSession(p, ctx)
	s.src = src
	s.startResume(ready)
	for {
		if err := s.tick(); err != nil {
			if ctx.Err() == nil {
				log.Info("COOL Radio page connection ended: %v", err)
			}
			return
		}
		if !wait(ctx, EffectivePollInterval(p.pollMs)) {
			return
		}
	}
}

// tick 读一次页面并按判定发事件（设计 2.2、4.5）；返回错误即会话结束。页面未就绪、改版与无显示项都不结束会话：
// 网站修复或页面载入完成后下一拍即恢复，按新的一项宣告。
func (s *session) tick() error {
	raw, err := s.src.Evaluate(s.ctx, cdp.ReadExpression, false)
	if err != nil && !errors.Is(err, cdp.ErrEvalFailed) {
		return err
	}
	v := classify(raw, err)
	if v.ver != "" && !s.verLogged {
		s.verLogged = true
		log.Detail("COOL Radio shell version: %s", v.ver)
	}
	switch v.kind {
	case vNotReady:
		s.p.EmitStatusIfChanged(player.ProcessStatus(true, true, details(), player.Blocked{
			Reason: player.ReasonCDPDisconnected, Detail: i18n.T("COOL Radio page is not ready"),
		}))
		s.clear()
	case vShape:
		s.p.warnShape(v)
		s.p.EmitStatusIfChanged(player.ProcessStatus(true, true, details(), player.Blocked{
			Reason: player.ReasonVersionUnsupported, Detail: i18n.T("The COOL Radio website has been updated; playback information cannot be read for now"),
		}))
		s.clear()
	case vNoItem:
		if v.radio {
			s.p.EmitStatusIfChanged(player.NoSongStatus(player.ReasonNoSong, i18n.T("COOL Radio is not showing a song or programme")))
		} else {
			s.p.EmitStatusIfChanged(player.NoSongStatus(player.ReasonNoSong, i18n.T("No station is selected in COOL Radio")))
		}
		s.clearNoItem()
	case vItem:
		s.show(v.item)
	}
	if v.kind != vNoItem {
		s.noItemClear = true
	}
	return s.resumeStep(v)
}

// warnShape 在页面形状不符时 Warn 并上报，本次服务运行各一次（设计 4.5）：只带原因分类与壳程序版本，不带歌名等内容。
func (p *CoolRadioPlayer) warnShape(v verdict) {
	if p.shapeWarned {
		return
	}
	p.shapeWarned = true
	log.Warn("The COOL Radio page does not have the expected shape (%s); playback information cannot be read until the website or this program is updated", v.reason)
	reportOnce("coolradio.page_shape", "COOL Radio 页面形状不符", map[string]string{"coolradio.reason": v.reason}, map[string]any{"ver": v.ver})
}

// show 按本拍的显示项发事件（设计 2.2）：新的一项宣告；同一项封面改变只更新封面；在播与暂停之间切换发
// playback_resume / playback_pause。
func (s *session) show(it displayItem) {
	if s.cur == nil || s.cur.key != it.key {
		s.announce(it)
		return
	}
	cur := s.cur
	if it.cover != cur.cover {
		// 同一项内换图（设计 2.3）：取新代次，旧地址在飞的下载回写在 EmitForGen 处被丢弃。title、name、singer 保持宣告时的。
		cur.cover = it.cover
		s.gen = s.p.NewSongGen()
		s.emitCover()
	}
	if it.playing != cur.playing {
		cur.playing = it.playing
		evt := player.EventPlaybackPause
		if it.playing {
			evt = player.EventPlaybackResume
		}
		s.p.Emit(evt, &player.PlaybackTimeInfo{Position: 0, Progress: 0})
		s.emitPlayStatus()
	}
}

// announce 宣告新的一项：song_info_update（只带封面地址）→ all_lyrics（空）→ lyric_update（-1）→ status_update，
// 同 Apple Music 电台（设计 2.2）；随后下载封面、补发 base64。时长、位置恒为 0，不发 position_sample。
func (s *session) announce(it displayItem) {
	s.gen = s.p.NewSongGen()
	s.cur = &it
	log.Info("♪ Song: %s", it.title)
	s.emitCover()
	s.p.Emit(player.EventAllLyrics, &player.AllLyricsData{
		Title:  it.title,
		Lyrics: []player.LyricLine{},
	})
	s.p.Emit(player.EventLyricUpdate, &player.LyricUpdate{Index: -1, Position: 0, Progress: 0})
	s.emitPlayStatus()
}

// emitCover 发一条带当前封面地址、不带 base64 的歌曲信息，地址非空的随即下载，成功后以当前代次补发 base64。
func (s *session) emitCover() {
	info := player.SongInfo{Name: s.cur.name, Singer: s.cur.singer, Title: s.cur.title, Cover: s.cur.cover}
	first := info // 发出去的载荷与补发的各是一份，补发不改已入队的那条
	s.p.Emit(player.EventSongInfoUpdate, &first)
	if info.Cover == "" {
		return
	}
	ctx, p, gen := s.ctx, s.p, s.gen
	spawn(func() {
		b64 := fetchCover(ctx, "COOL Radio", info.Cover, coverBudget)
		if b64 == "" {
			return
		}
		info.CoverBase64 = b64
		p.EmitForGen(gen, player.EventSongInfoUpdate, &info)
	})
}

func (s *session) emitPlayStatus() {
	status := "paused"
	if s.cur.playing {
		status = "playing"
	}
	s.p.Emit(player.EventStatusUpdate, &player.StatusInfo{Status: status, Detail: s.cur.title})
}

// clear 在已宣告时清屏，并作废在飞的封面回写；没有宣告过的什么都不发。调用方先报状态。
func (s *session) clear() {
	if s.drop() {
		s.p.Emit(player.EventClearSongData, nil)
	}
}

// clearNoItem 在进入「没有显示项」时丢下已宣告的一项，并提交一次 clear_song_data（设计 2.2）。服务端只在 waiting_song
// 之后收到的清除上清专属出口的画面，断开与页面未就绪时收到的只清缓存（server.go 的 isTrueStop），故不论本会话宣告过
// 没有都要发，且排在最近一次入队的状态为 no_song 之后；通道满而没入队的，下一拍重试（同 kugou、qqmusic）。
func (s *session) clearNoItem() {
	s.drop()
	if last, ok := s.p.LastStatus(); s.noItemClear && ok && last.Reason == player.ReasonNoSong {
		s.noItemClear = !s.p.TryEmit(player.EventClearSongData, nil)
	}
}

// drop 丢下已宣告的一项并作废在飞的封面回写，报告原先有没有。
func (s *session) drop() bool {
	if s.cur == nil {
		return false
	}
	s.cur = nil
	s.p.InvalidateSongGen()
	return true
}
