package qqmusic

// 本文件只测 startCover 下载封面图之后的回写（#220，设计 §6.6 末段、§6.9、§9 第 4 项）：下载失败时经 EmitForGen 发恰一条带地址、
// cover_base64 为空串的 song_info_update，成功时只发带图的一条，代次推进之后失败不发。url 为空时不起任务的用例在
// backfillcover_test.go。下载经 qqCoverOps 换成桩，startCover 返回的 done 通道关闭即任务收尾。

import (
	"testing"

	"Metabox-Nexus-PlayerCap/player"
)

const (
	coverFailURL    = "https://example.com/qq_cover_b.jpg"
	coverFailName   = "晴天"
	coverFailSinger = "周杰伦"
	coverFailTitle  = "晴天 - 周杰伦"
)

// 设计 S39、§9 第 4 项：下载失败（超时、超过 5 MB、非 200 三种 CoverActionErr）时恰发一条 song_info_update：Cover 为传入地址、
// CoverBase64 为空串，Name、Singer、Title 为传入值（同下载成功时的回写）；下载桩恰调一次（不重试）；经 startSessionRUM 登记的
// 会话 RUM 的 pending.coverOut 为该 outcome（RUM 照现状记失败）。
// 反例：现状（b64 非空才发）下载失败不发任何事件，只认 cover 地址的前端整首没有地址。
// 变异自证（隔离副本实测）：startCover 回到 b64 非空才发（V24），三例都 0 条，本例红（TestStartCoverFailureAfterGenAdvanced 的
// 对照、TestClaimNewSongInvalidatesPreviousCover 的正例同红）；失败那条 Cover 写空串（V25），本例红（后者正例同红）。
func TestStartCoverFailureCarriesURL(t *testing.T) {
	for _, tc := range []struct {
		label, reason string
	}{
		{"超时", "http_err"},
		{"超过5MB", "too_large"},
		{"非200", "non_200"},
	} {
		t.Run(tc.label, func(t *testing.T) {
			p := New(0, 50)
			sess := p.startSessionRUM("22.82", "", 10)
			sess.beginTrack(1, "native_state", "song_id")
			gen := p.NewSongGen()
			sess.bindCoverGen(1, gen, true)

			out := player.CoverOutcome{Action: player.CoverActionErr, FallbackReason: tc.reason, DurationMs: 42}
			calls := 0
			var gotURL string
			ops := qqCoverOps{downloadWithOutcome: func(u string) (string, player.CoverOutcome) {
				calls++
				gotURL = u
				return "", out
			}}
			<-p.startCover(ops, gen, coverFailURL, coverFailName, coverFailSinger, coverFailTitle)

			if calls != 1 || gotURL != coverFailURL {
				t.Fatalf("下载桩应以 %q 恰调 1 次（不重试），实得 %d 次、末次 %q", coverFailURL, calls, gotURL)
			}
			want := player.SongInfo{Name: coverFailName, Singer: coverFailSinger, Title: coverFailTitle, Cover: coverFailURL, CoverBase64: ""}
			got := drainSongInfoEvents(t, p)
			if len(got) != 1 || *got[0] != want {
				t.Fatalf("下载失败应恰发 1 条 %+v，实得 %d 条: %+v", want, len(got), got)
			}
			sess.mu.Lock()
			coverOut := sess.pending.coverOut
			sess.mu.Unlock()
			if coverOut != out {
				t.Fatalf("会话 RUM 的 pending.coverOut 应为 %+v，实得 %+v", out, coverOut)
			}
		})
	}
}

// 设计 S1、S25 的封面部分、§6.6 末段：下载成功时恰发一条，带 CoverBase64；没有 CoverBase64 为空串的那一条。
// 反例：失败回写的判据写反或写成恒真，成功时多出一条空图的回写，前端先显示图、随即被空图那条整体替换掉。
// 变异自证（隔离副本实测）：成功时在带图的那条之后另发一条 cover_base64 为空串的（V26），本例红（TestBackfillCover 开、关两例
// 同红）。
func TestStartCoverSuccessNoEmptyEvent(t *testing.T) {
	p := New(0, 50)
	gen := p.NewSongGen()
	const b64 = "data:image/jpeg;base64,OK"
	ops := qqCoverOps{downloadWithOutcome: func(string) (string, player.CoverOutcome) {
		return b64, player.CoverOutcome{Action: player.CoverActionResized800, DurationMs: 7}
	}}
	<-p.startCover(ops, gen, coverFailURL, coverFailName, coverFailSinger, coverFailTitle)

	want := player.SongInfo{Name: coverFailName, Singer: coverFailSinger, Title: coverFailTitle, Cover: coverFailURL, CoverBase64: b64}
	got := drainSongInfoEvents(t, p)
	for i, info := range got {
		if info.CoverBase64 == "" {
			t.Fatalf("下载成功时第 %d 条 cover_base64 为空串: %+v", i, info)
		}
	}
	if len(got) != 1 || *got[0] != want {
		t.Fatalf("下载成功应恰发 1 条 %+v，实得 %d 条: %+v", want, len(got), got)
	}
}

// 设计 S40、§6.9：下载阻塞期间代次推进（换歌，或补取取词成功落地），随后下载失败：不发任何事件（经 EmitForGen 以下载开始时的
// 代次拦下）。对照：同一流程不推进代次即发一条带地址的，证明本例观测得到失败回写。
// 变异自证（隔离副本实测）：失败那条改用 Emit、不经 EmitForGen（V27），「推进代次之后失败不发」一例红；回到 b64 非空才发（V24），
// 对照一例红。
func TestStartCoverFailureAfterGenAdvanced(t *testing.T) {
	for _, tc := range []struct {
		label   string
		advance bool
		want    int
	}{
		{"推进代次之后失败不发", true, 0},
		{"对照/不推进代次即发一条", false, 1},
	} {
		t.Run(tc.label, func(t *testing.T) {
			p := New(0, 50)
			gen := p.NewSongGen()
			started := make(chan struct{})
			release := make(chan struct{})
			ops := qqCoverOps{downloadWithOutcome: func(string) (string, player.CoverOutcome) {
				close(started)
				<-release
				return "", player.CoverOutcome{Action: player.CoverActionErr, FallbackReason: "http_err", DurationMs: 5000}
			}}
			done := p.startCover(ops, gen, coverFailURL, coverFailName, coverFailSinger, coverFailTitle)
			<-started
			if tc.advance {
				p.NewSongGen()
			}
			close(release)
			<-done

			if got := drainSongInfoEvents(t, p); len(got) != tc.want {
				t.Fatalf("应发 %d 条 song_info_update，实得 %d 条: %+v", tc.want, len(got), got)
			}
		})
	}
}
