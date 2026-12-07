package qqmusic

// 本文件钉死 issue #116：取词成功但零行歌词（纯音乐）时，换歌那次与歌曲 ID 晚到的补取那次发出的事件
// 必须一致——空的 all_lyrics 加 index:-1 的 lyric_update。补取路径原先只发前者，只认 index:-1 的
// 前端在补取路径下收不到「没歌词」。分两层守：发出的内容守在 emitNoLyrics 上，调用点由源码扫描守住（#220 之后两条路径
// 都在取词结果落地处经 showLyrics 发出，调用点只剩一处）。

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"strings"
	"testing"

	"Metabox-Nexus-PlayerCap/player"
)

// TestEmitNoLyrics 钉死两条事件的内容、顺序、位置口径与提示语透传（#116、#231）。
//
// 顺序是承重的：服务端收到 all_lyrics 时会清掉缓存的 lyric_update（server.go 的 UpdatePlayerState），
// index:-1 必须排在它之后才留得住，中途连入的客户端才拿得到。
//
// 变异自证：调换两条的发送顺序、把 Lyrics 换成 nil、删掉 lyric_update 里的 Progress、
// 把 Index 改成 0、忽略 hint 传空串，各自变红。
func TestEmitNoLyrics(t *testing.T) {
	cases := []struct {
		name string
		hint string
	}{
		{"无提示语时 Text 为空串", ""},
		{"有平台提示语时 Text 原样保留", "此歌曲为没有填词的纯音乐，请您欣赏"},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := New(0, 500)
			p.emitNoLyrics("某歌 - 某人", 215.5, 12.25, 0.0568, c.hint)

			var got []player.Event
			for len(p.EventCh) > 0 {
				got = append(got, <-p.EventCh)
			}
			if len(got) != 2 {
				t.Fatalf("应发出 2 条事件，实得 %d 条: %+v", len(got), got)
			}
			if got[0].Type != player.EventAllLyrics || got[1].Type != player.EventLyricUpdate {
				t.Fatalf("顺序应为 all_lyrics → lyric_update，实得 %s → %s", got[0].Type, got[1].Type)
			}

			all, ok := got[0].Data.(*player.AllLyricsData)
			if !ok {
				t.Fatalf("all_lyrics 的 Data 类型不对: %T", got[0].Data)
			}
			if all.Title != "某歌 - 某人" || all.Duration != 215.5 || all.Position != 12.25 || all.Progress != 0.0568 || all.Count != 0 {
				t.Errorf("all_lyrics 内容不对: %+v", all)
			}
			if all.Lyrics == nil || len(all.Lyrics) != 0 {
				t.Errorf("all_lyrics.Lyrics 应为显式空 slice，实得 %#v", all.Lyrics)
			}
			b, err := json.Marshal(all)
			if err != nil {
				t.Fatalf("all_lyrics 序列化失败: %v", err)
			}
			if !strings.Contains(string(b), `"lyrics":[]`) || strings.Contains(string(b), `"lyrics":null`) {
				t.Errorf("all_lyrics 应序列化出 \"lyrics\":[]，实得 %s", b)
			}

			lu, ok := got[1].Data.(*player.LyricUpdate)
			if !ok {
				t.Fatalf("lyric_update 的 Data 类型不对: %T", got[1].Data)
			}
			if lu.Index != -1 || lu.Text != c.hint || lu.SubText != "" || lu.Timestamp != 0 {
				t.Errorf("lyric_update 应为 index:-1、Text=%q 且其余文本全空，实得 %+v", c.hint, lu)
			}
			if lu.Position != all.Position || lu.Progress != all.Progress {
				t.Errorf("lyric_update 的 position/progress 应与 all_lyrics 同值（%v/%v），实得 %v/%v",
					all.Position, all.Progress, lu.Position, lu.Progress)
			}
		})
	}
}

// TestRunSessionEmitsNoLyricsAtBothZeroLineSites 守住 runSession 里「取词成功但零行」经 emitNoLyrics 发出 index:-1。#220 之后
// 换歌时与歌曲 ID 晚到的补取都在取词结果落地处经 showLyrics 发出，emitNoLyrics 在 runSession 里除 showLyrics 一处外，只有时长
// 补发（resendDuration，#277）照最近一次发出的无歌词结论重发的一处；换歌分支只发空的 all_lyrics（没有结论，不带 index:-1）。
// 少了 showLyrics 那一处，零行就只发 all_lyrics 而漏了 index:-1。
//
// 门禁只认调用次数与所在的闭包，不替代读代码；行为由会话级用例（纯音乐、durationlate_test.go 的时长补发）守。
//
// 变异自证：把 showLyrics 的 p.emitNoLyrics(...) 改回只发 all_lyrics 的字面量即红（调用数 1、showLyrics 里 0）；换歌分支另发
// emitNoLyrics 即红（调用数 3）。
func TestRunSessionEmitsNoLyricsAtBothZeroLineSites(t *testing.T) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "qqmusic.go", nil, 0)
	if err != nil {
		t.Fatalf("解析 qqmusic.go 失败: %v", err)
	}
	calls, inShow := -1, 0
	for _, d := range f.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "runSession" {
			continue
		}
		calls = 0
		var show ast.Node
		for _, s := range fn.Body.List {
			if as, ok := s.(*ast.AssignStmt); ok && len(as.Lhs) == 1 && len(as.Rhs) == 1 && types.ExprString(as.Lhs[0]) == "showLyrics" {
				show = as.Rhs[0]
			}
		}
		ast.Inspect(fn, func(n ast.Node) bool {
			if c, ok := n.(*ast.CallExpr); ok {
				if sel, ok := c.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "emitNoLyrics" {
					calls++
					if show != nil && c.Pos() >= show.Pos() && c.End() <= show.End() {
						inShow++
					}
				}
			}
			return true
		})
	}
	if calls < 0 {
		t.Fatal("没找到 runSession —— 本门禁的判据失效了")
	}
	if calls != 2 || inShow != 1 {
		t.Errorf("runSession 里应恰有 2 处 emitNoLyrics 调用：showLyrics 里 1 处（取词结果落地与读取者结果共用）、时长补发 1 处（#277），"+
			"实得 %d 处（showLyrics 里 %d 处）", calls, inShow)
	}
}
