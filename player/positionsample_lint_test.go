package player

// 本文件只测一件事：AST 门禁「每个播放器包都调用 EmitPositionSample」（issue #70）。
//
// # 为什么要门禁
//
// 位置采样靠各播放器在自己的轮询循环里发。漏接一家不报错、不 panic，测试也照样绿：那一家在没有
// 歌词行可推的时段（无歌词的歌、长间奏）不再有任何采样，服务端按墙钟外推的位置随时长累计偏差，
// 只在连接补发与 HTTP 快照里露出来。新接入的播放器最容易漏（AGENTS.md §5.1）。
//
// # 它守什么、不守什么
//
// 判据是「调用了 NewBaseEmitter 的包」——即播放器包——里有没有对 EmitPositionSample 的调用。
// 只查有没有调用；调用条件（播放中、本曲 all_lyrics 已发出）与传入位置的口径（不含 offset）查不了，
// 各播放器里只有 applemusic 有离线的会话测试，其余靠读代码与真机。
//
// 豁免表 sampleExempt 列出不发位置采样的播放器包：只输出歌曲信息、位置恒为 0 的，服务端没有位置可校准。
// 豁免的包不存在（改名、删掉）或调用了 EmitPositionSample，即报豁免过时。
//
// 只扫 player/ 目录：仓库根下可能挂着别的 worktree 的整份拷贝，它们的代码不归
// 本工作区管。

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// sampleExempt 是不调用 EmitPositionSample 的播放器包（目录相对 player/）→ 理由。
var sampleExempt = map[string]string{
	"coolradio": "只输出歌曲信息、位置恒为 0（#297）",
}

// TestPlayersEmitPositionSample 全部播放器包强制：调用 NewBaseEmitter 的包必须调用 EmitPositionSample，豁免表里的除外。
//
// 变异自证：删掉 player/kugou/kugou.go 里对 EmitPositionSample 的调用即红。
func TestPlayersEmitPositionSample(t *testing.T) {
	root, err := repoRoot()
	if err != nil {
		t.Fatalf("定位仓库根目录失败: %v", err)
	}
	missing, players, stale, err := playerPkgsMissingSample(filepath.Join(root, "player"), sampleExempt)
	if err != nil {
		t.Fatalf("扫描源码失败: %v", err)
	}
	if len(stale) > 0 {
		t.Errorf("以下豁免已过时（包不存在、不是播放器包，或已调用 EmitPositionSample），从 sampleExempt 删掉：\n  %s",
			strings.Join(stale, "\n  "))
	}
	// 零命中自检：一个播放器包都认不出来时，下面的断言恒真。现有七家。
	if players < 7 {
		t.Fatalf("只认出 %d 个调用 NewBaseEmitter 的包，应不少于 7 个——门禁的判据失效了", players)
	}
	if len(missing) > 0 {
		t.Errorf("以下播放器包没有调用 EmitPositionSample：\n  %s\n\n"+
			"没有歌词行在推的时段，服务端拿不到这一家的位置采样，连接补发与 HTTP 快照的位置会随时长累计偏差。\n"+
			"修法：在轮询循环里、歌词行匹配处调用它，条件与位置的口径见 BaseEmitter.EmitPositionSample 的注释。",
			strings.Join(missing, "\n  "))
	}
}

// TestPositionSampleLintCatchesKnownHoles 钉死门禁自身认得出目标形状（教训同 callback_lint_test.go：
// 抓不住目标形状的门禁比没有门禁更糟）。
//
// 变异自证（实测变红）：不查豁免的包是否存在（「豁免的包不存在」「豁免的包不是播放器包」转绿）；豁免的包调用了
// EmitPositionSample 不报（「豁免的包调用了」转绿）。
func TestPositionSampleLintCatchesKnownHoles(t *testing.T) {
	const newEmitter = `package p
import "Metabox-Nexus-PlayerCap/player"
type P struct{ player.BaseEmitter }
func New() *P { return &P{BaseEmitter: player.NewBaseEmitter("p")} }
`
	exempt := map[string]string{"q": "只输出歌曲信息"}
	cases := []struct {
		name       string
		files      map[string]string // 路径相对扫描根目录
		missing    bool
		stale      bool
		withExempt bool // 用豁免表 exempt 扫描；其余用例不带豁免表
	}{
		{"没有调用", map[string]string{"p/p.go": newEmitter}, true, false, false},
		{"只在测试文件里调用", map[string]string{"p/p.go": newEmitter, "p/p_test.go": `package p
func f(p *P) { p.EmitPositionSample(now, 1, 2) }`}, true, false, false},
		{"别名 import", map[string]string{"p/p.go": `package p
import base "Metabox-Nexus-PlayerCap/player"
var e = base.NewBaseEmitter("p")`}, true, false, false},
		{"同一文件里调用", map[string]string{"p/p.go": newEmitter + `func (p *P) loop() { p.EmitPositionSample(now, 1, 2) }`}, false, false, false},
		{"同包另一个文件里、经字段调用", map[string]string{"p/p.go": newEmitter, "p/session.go": `package p
func (s *session) tick() { s.p.EmitPositionSample(s.now(), 1, 2) }`}, false, false, false},
		{"不是播放器包", map[string]string{"util/util.go": `package util
func F() {}`}, false, false, false},
		{"豁免的包没有调用", map[string]string{"q/q.go": newEmitter}, false, false, true},
		{"豁免只管表里的包", map[string]string{"q/q.go": newEmitter, "p/p.go": newEmitter}, true, false, true},
		{"豁免的包调用了", map[string]string{"q/q.go": newEmitter + `func (p *P) loop() { p.EmitPositionSample(now, 1, 2) }`}, false, true, true},
		{"豁免的包不存在", map[string]string{"p/p.go": newEmitter + `func (p *P) loop() { p.EmitPositionSample(now, 1, 2) }`}, false, true, true},
		{"豁免的包不是播放器包", map[string]string{"q/q.go": `package q
func F() {}`}, false, true, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			for name, src := range c.files {
				p := filepath.Join(dir, filepath.FromSlash(name))
				if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			ex := exempt
			if !c.withExempt {
				ex = nil
			}
			missing, _, stale, err := playerPkgsMissingSample(dir, ex)
			if err != nil {
				t.Fatal(err)
			}
			if got := len(missing) > 0; got != c.missing {
				t.Errorf("判为漏接 = %v，期望 %v（%v）", got, c.missing, missing)
			}
			if got := len(stale) > 0; got != c.stale {
				t.Errorf("判为豁免过时 = %v，期望 %v（%v）", got, c.stale, stale)
			}
		})
	}
}

// playerPkgsMissingSample 扫 dir 下的非测试 .go 文件，按目录归包：返回调用了 NewBaseEmitter 却没有
// 调用 EmitPositionSample、又不在 exempt 里的目录（相对 dir，已排序），调用了 NewBaseEmitter 的目录总数，
// 以及过时的豁免（exempt 里不是播放器包或调用了 EmitPositionSample 的目录，已排序）。
func playerPkgsMissingSample(dir string, exempt map[string]string) (missing []string, players int, stale []string, err error) {
	type calls struct{ newEmitter, sample bool }
	pkgs := map[string]*calls{}
	fset := token.NewFileSet()

	err = filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, perr := parser.ParseFile(fset, path, nil, 0)
		if perr != nil {
			return nil // 解析不了的跳过，不是本门禁的职责
		}
		pkg := filepath.Dir(path)
		c := pkgs[pkg]
		if c == nil {
			c = &calls{}
			pkgs[pkg] = c
		}
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			switch calleeName(call.Fun) {
			case "NewBaseEmitter":
				c.newEmitter = true
			case "EmitPositionSample":
				c.sample = true
			}
			return true
		})
		return nil
	})
	for pkg, c := range pkgs {
		if !c.newEmitter {
			continue
		}
		players++
		rel, _ := filepath.Rel(dir, pkg)
		rel = filepath.ToSlash(rel)
		if _, ok := exempt[rel]; ok {
			if c.sample {
				stale = append(stale, rel)
			}
			continue
		}
		if !c.sample {
			missing = append(missing, rel)
		}
	}
	for rel := range exempt {
		if c := pkgs[filepath.Join(dir, filepath.FromSlash(rel))]; c == nil || !c.newEmitter {
			stale = append(stale, rel)
		}
	}
	sort.Strings(missing)
	sort.Strings(stale)
	return missing, players, stale, err
}

// calleeName 返回调用表达式里被调函数或方法的名字：f(...) 的 f，x.y.f(...) 的 f。
func calleeName(fun ast.Expr) string {
	switch f := fun.(type) {
	case *ast.Ident:
		return f.Name
	case *ast.SelectorExpr:
		return f.Sel.Name
	}
	return ""
}
