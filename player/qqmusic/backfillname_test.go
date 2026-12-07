package qqmusic

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"strings"
	"testing"
)

type qqSessionAnchors struct {
	fset      *token.FileSet
	run       *ast.FuncDecl
	show      *ast.FuncLit
	land      *ast.FuncLit   // landFetch：取词与取封面的结果落地（#220 设计 §6.5、§6.6）
	landOK    *ast.BlockStmt // landFetch 的取词成功一支
	landCover *ast.BlockStmt // landFetch 的封面结果一支
	sw        *ast.IfStmt
	fill      *ast.IfStmt
}

// landBranches 返回 landFetch 的封面结果一支（直属的 if m.cover { … } 的体）与取词成功一支（直属的 if m.err != nil { return }
// 之后的各条直属语句，合成一个块）；找不到的为 nil。
func landBranches(land *ast.FuncLit) (cover, ok *ast.BlockStmt) {
	if land == nil {
		return nil, nil
	}
	for i, s := range land.Body.List {
		ifs, isIf := s.(*ast.IfStmt)
		if !isIf || ifs.Init != nil || ifs.Else != nil {
			continue
		}
		switch types.ExprString(ifs.Cond) {
		case "m.cover":
			cover = ifs.Body
		case "m.err != nil":
			if len(ifs.Body.List) != 1 {
				continue
			}
			if r, isRet := ifs.Body.List[0].(*ast.ReturnStmt); isRet && len(r.Results) == 0 {
				rest := land.Body.List[i+1:]
				lbrace := ifs.End()
				if len(rest) > 0 {
					lbrace = rest[0].Pos()
				}
				ok = &ast.BlockStmt{Lbrace: lbrace, List: rest}
			}
		}
	}
	return cover, ok
}

func findQQSessionAnchors(src string) (*qqSessionAnchors, string) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "qqmusic.go", src, 0)
	if err != nil {
		return nil, "解析失败: " + err.Error()
	}
	str := types.ExprString
	var run *ast.FuncDecl
	for _, d := range f.Decls {
		if fd, ok := d.(*ast.FuncDecl); ok && fd.Recv != nil && fd.Name.Name == "runSession" {
			run = fd
		}
	}
	if run == nil {
		return nil, "没找到 runSession —— 门禁失效"
	}
	var show, land *ast.FuncLit
	var sw, fill *ast.IfStmt
	for _, s := range run.Body.List {
		switch s := s.(type) {
		case *ast.AssignStmt:
			if len(s.Lhs) == 1 && len(s.Rhs) == 1 {
				if fl, ok := s.Rhs[0].(*ast.FuncLit); ok {
					switch str(s.Lhs[0]) {
					case "showLyrics":
						show = fl
					case "landFetch":
						land = fl
					}
				}
			}
		case *ast.ForStmt:
			for _, st := range s.Body.List {
				ifs, ok := st.(*ast.IfStmt)
				switch {
				case !ok:
				case sw == nil && strings.HasPrefix(str(ifs.Cond), "meta.Name != lastName"):
					sw = ifs
				case fill == nil && strings.Contains(str(ifs.Cond), "lyricsPending"):
					fill = ifs
				}
			}
		}
	}
	if show == nil || land == nil || sw == nil || fill == nil {
		return nil, "没找到 showLyrics、landFetch、换歌分支或补取块 —— 门禁失效"
	}
	landCover, landOK := landBranches(land)
	if landCover == nil || landOK == nil {
		return nil, "没找到 landFetch 的封面结果一支或取词成功一支 —— 门禁失效"
	}
	return &qqSessionAnchors{
		fset:      fset,
		run:       run,
		show:      show,
		land:      land,
		landOK:    landOK,
		landCover: landCover,
		sw:        sw,
		fill:      fill,
	}, ""
}

// isLandedNamesAssign 判断语句是否为落地处唯一允许的歌名/歌手更新写法：currentName, currentSinger = name, singer（name、singer
// 是 landedNames 的结果）。
func isLandedNamesAssign(a *ast.AssignStmt) bool {
	str := types.ExprString
	return a.Tok == token.ASSIGN && len(a.Lhs) == 2 && len(a.Rhs) == 2 &&
		str(a.Lhs[0]) == "currentName" && str(a.Lhs[1]) == "currentSinger" && str(a.Rhs[0]) == "name" && str(a.Rhs[1]) == "singer"
}

// isCoverURLFallbackIf 认封面结果的地址回退：if url == "" { url = currentCoverURL } else { currentCoverURL = url }。
func isCoverURLFallbackIf(s ast.Stmt) bool {
	str := types.ExprString
	ifs, ok := s.(*ast.IfStmt)
	if !ok || ifs.Init != nil || str(ifs.Cond) != `url == ""` || len(ifs.Body.List) != 1 {
		return false
	}
	els, ok := ifs.Else.(*ast.BlockStmt)
	if !ok || len(els.List) != 1 {
		return false
	}
	a, ok := ifs.Body.List[0].(*ast.AssignStmt)
	b, okB := els.List[0].(*ast.AssignStmt)
	return ok && okB && a.Tok == token.ASSIGN && len(a.Lhs) == 1 && len(a.Rhs) == 1 && str(a.Lhs[0]) == "url" && str(a.Rhs[0]) == "currentCoverURL" &&
		b.Tok == token.ASSIGN && len(b.Lhs) == 1 && len(b.Rhs) == 1 && str(b.Lhs[0]) == "currentCoverURL" && str(b.Rhs[0]) == "url"
}

// isCoverGenBump 认推进下载代次的写法：coverGen = p.NewSongGen()（写 runSession 顶层的 coverGen，不以 := 遮蔽）。
func isCoverGenBump(s ast.Stmt) bool {
	a, ok := s.(*ast.AssignStmt)
	return ok && a.Tok == token.ASSIGN && len(a.Lhs) == 1 && len(a.Rhs) == 1 &&
		types.ExprString(a.Lhs[0]) == "coverGen" && types.ExprString(a.Rhs[0]) == "p.NewSongGen()"
}

func songInfoFieldValues(c *ast.CallExpr) (map[string]string, bool) {
	str := types.ExprString
	if len(c.Args) != 2 {
		return nil, false
	}
	u, ok := c.Args[1].(*ast.UnaryExpr)
	if !ok || u.Op != token.AND {
		return nil, false
	}
	cl, ok := u.X.(*ast.CompositeLit)
	if !ok || str(cl.Type) != "player.SongInfo" {
		return nil, false
	}
	fields := map[string]string{}
	for _, el := range cl.Elts {
		if kv, ok := el.(*ast.KeyValueExpr); ok {
			fields[str(kv.Key)] = str(kv.Value)
		}
	}
	return fields, true
}

// backfillNameProblems 检查 src（qqmusic.go 的源码）里 runSession 换歌分支与取词、取封面结果落地（landFetch）的 #229 约束（Q-G），
// 按 #220（设计 §6.4～§6.6）的异步流程：
//   - 全函数：p.NewSongGen 恰两处（换歌分支、landFetch 取词成功一支），p.startCover 恰一处（封面结果落地），没有以 := 声明的
//     coverGen（遮蔽顶层的下载代次），不直接调用 player.FetchCoverBase64；
//   - 换歌分支：有 currentName, currentSinger = meta.Name, meta.Singer；直属的 currentCoverURL = "" 与直属的
//     coverGen = p.NewSongGen()（恰一处，其后不改写 coverGen）都早于首条宣告事件；不起封面下载；
//   - landFetch 取词成功一支：前两句依次为 coverGen = p.NewSongGen()、rumSess.bindCoverGen(assocKey.gen, coverGen, true)（取词成功
//     一律推进下载代次并重新绑定 RUM）；直属的 name, singer, send := landedNames(currentName, currentSinger, o.name, o.singer,
//     m.lrcName, m.lrcSinger) 恰一处（内存值取发起时记下的）；其后直属的 currentName, currentSinger = name, singer；song_info_update
//     恰一处，在其后的 if send { … } 里，字段恰为 Name: name, Singer: singer, Title: currentTitle（标题恒为认领时的、不带封面）；
//   - landFetch 封面结果一支：依次 url := m.coverURL、if url == "" { url = currentCoverURL } else { currentCoverURL = url }、
//     rumSess.bindCoverGen(assocKey.gen, coverGen, url != "")、p.startCover(realQQCoverOps, coverGen, url, currentName,
//     currentSinger, currentTitle)。
func backfillNameProblems(src string) []string {
	a, fail := findQQSessionAnchors(src)
	if fail != "" {
		return []string{fail}
	}
	str := types.ExprString
	within := func(n, b ast.Node) bool { return n.Pos() >= b.Pos() && n.End() <= b.End() }
	calls := func(n ast.Node, fun string) []*ast.CallExpr {
		var out []*ast.CallExpr
		ast.Inspect(n, func(x ast.Node) bool {
			if c, ok := x.(*ast.CallExpr); ok && str(c.Fun) == fun {
				out = append(out, c)
			}
			return true
		})
		return out
	}
	exprStmt := func(s ast.Stmt) string {
		if es, ok := s.(*ast.ExprStmt); ok {
			return str(es.X)
		}
		return ""
	}
	var probs []string
	bad := func(format string, args ...any) { probs = append(probs, fmt.Sprintf(format, args...)) }

	// ---- 1. 全函数 ----
	if n := len(calls(a.run.Body, "p.NewSongGen")); n != 2 {
		bad("runSession 里 p.NewSongGen 应恰两处（换歌分支、landFetch 取词成功一支），实得 %d", n)
	}
	if n := len(calls(a.run.Body, "p.startCover")); n != 1 {
		bad("runSession 里 p.startCover 应恰一处（封面结果落地，#220 设计 §6.6），实得 %d", n)
	}
	if len(calls(a.run.Body, "player.FetchCoverBase64")) != 0 {
		bad("runSession 不应直接调用 player.FetchCoverBase64，应统一经 p.startCover")
	}
	ast.Inspect(a.run.Body, func(x ast.Node) bool {
		if as, ok := x.(*ast.AssignStmt); ok && as.Tok == token.DEFINE {
			for _, l := range as.Lhs {
				if str(l) == "coverGen" {
					bad("runSession 里不应以 := 声明 coverGen（第 %d 行）：遮蔽顶层的下载代次，封面结果落地时用到的会是旧代次",
						a.fset.Position(as.Pos()).Line)
				}
			}
		}
		return true
	})

	// ---- 2. 换歌分支 ----
	var claimGen *ast.AssignStmt
	claimGens, claimClearAt := 0, token.NoPos
	for _, st := range a.sw.Body.List {
		if isCoverGenBump(st) {
			claimGens++
			claimGen = st.(*ast.AssignStmt)
		}
		if as, ok := st.(*ast.AssignStmt); ok && as.Tok == token.ASSIGN && len(as.Lhs) == 1 && len(as.Rhs) == 1 &&
			str(as.Lhs[0]) == "currentCoverURL" && str(as.Rhs[0]) == `""` {
			claimClearAt = as.Pos()
		}
	}
	hasClaimNames := false
	claimFirstEmit := token.NoPos
	ast.Inspect(a.sw.Body, func(x ast.Node) bool {
		switch x := x.(type) {
		case *ast.AssignStmt:
			if x.Tok == token.ASSIGN && len(x.Lhs) == 2 && len(x.Rhs) == 2 &&
				str(x.Lhs[0]) == "currentName" && str(x.Lhs[1]) == "currentSinger" &&
				str(x.Rhs[0]) == "meta.Name" && str(x.Rhs[1]) == "meta.Singer" {
				hasClaimNames = true
			}
			for _, l := range x.Lhs {
				if str(l) == "coverGen" && x != claimGen {
					bad("换歌分支在 coverGen = p.NewSongGen() 之外不得改写 coverGen（第 %d 行）", a.fset.Position(x.Pos()).Line)
				}
			}
		case *ast.CallExpr:
			if f := str(x.Fun); (f == "p.Emit" || f == "p.emitNoLyrics") && (claimFirstEmit == token.NoPos || x.Pos() < claimFirstEmit) {
				claimFirstEmit = x.Pos()
			}
		}
		return true
	})
	if !hasClaimNames {
		bad("换歌分支缺少 currentName, currentSinger = meta.Name, meta.Singer")
	}
	if claimClearAt == token.NoPos || claimFirstEmit == token.NoPos || claimClearAt >= claimFirstEmit {
		bad(`换歌分支应在首条宣告事件之前直属地 currentCoverURL = ""（上一首的地址不留作本首的回退，#220 设计 §6.4 第 5 步）`)
	}
	if claimGens != 1 || len(calls(a.sw.Body, "p.NewSongGen")) != 1 {
		bad("换歌分支应恰有一处直属的 coverGen = p.NewSongGen()，实得直属 %d / 总计 %d", claimGens, len(calls(a.sw.Body, "p.NewSongGen")))
	} else if claimFirstEmit == token.NoPos || claimGen.Pos() >= claimFirstEmit {
		bad("换歌分支的 coverGen = p.NewSongGen() 应严格早于首条宣告事件（p.Emit / p.emitNoLyrics，#229）")
	}
	if len(calls(a.sw.Body, "p.startCover")) != 0 {
		bad("换歌分支不应起封面下载（下载只在封面结果落地时起，#220 设计 §6.6）")
	}

	// ---- 3. landFetch 取词成功一支 ----
	ok := a.landOK.List
	if len(ok) < 2 || !isCoverGenBump(ok[0]) || exprStmt(ok[1]) != "rumSess.bindCoverGen(assocKey.gen, coverGen, true)" {
		bad("landFetch 取词成功一支的前两句应依次为 coverGen = p.NewSongGen()、rumSess.bindCoverGen(assocKey.gen, coverGen, true)" +
			"（取词成功一律推进下载代次并重新绑定 RUM，作废在飞的首次下载，#220 设计 §6.5 第 2 步）")
	}
	const landNames = "landedNames(currentName, currentSinger, o.name, o.singer, m.lrcName, m.lrcSinger)"
	namesN, namesAt, assignAt := 0, token.NoPos, token.NoPos
	var sendIf *ast.IfStmt
	for _, st := range ok {
		switch st := st.(type) {
		case *ast.AssignStmt:
			if st.Tok == token.DEFINE && len(st.Lhs) == 3 && len(st.Rhs) == 1 &&
				str(st.Lhs[0])+", "+str(st.Lhs[1])+", "+str(st.Lhs[2]) == "name, singer, send" && str(st.Rhs[0]) == landNames {
				namesN++
				namesAt = st.Pos()
			}
			if isLandedNamesAssign(st) {
				assignAt = st.Pos()
			}
		case *ast.IfStmt:
			if st.Init == nil && st.Else == nil && str(st.Cond) == "send" {
				sendIf = st
			}
		}
	}
	if namesN != 1 || len(calls(a.run.Body, "landedNames")) != 1 {
		bad("landFetch 取词成功一支应恰有一处直属的 name, singer, send := %s（经 song-info-keep-first 取舍，内存值取发起时记下的，#220 设计 §6.2）", landNames)
	}
	if assignAt == token.NoPos || assignAt < namesAt {
		bad("landFetch 取词成功一支应在 landedNames 之后直属地 currentName, currentSinger = name, singer")
	}
	var infos []*ast.CallExpr
	for _, c := range calls(a.landOK, "p.Emit") {
		if len(c.Args) == 2 && str(c.Args[0]) == "player.EventSongInfoUpdate" {
			infos = append(infos, c)
		}
	}
	if len(infos) != 1 || sendIf == nil || !within(infos[0], sendIf) || infos[0].Pos() < assignAt {
		bad("landFetch 取词成功一支应恰有一处 song_info_update，在 currentName, currentSinger = name, singer 之后的 if send { … } 里" +
			"（取舍后不变不补发，#220 设计 §6.5 第 2 步）")
	} else if fields, okF := songInfoFieldValues(infos[0]); !okF || len(fields) != 3 ||
		fields["Name"] != "name" || fields["Singer"] != "singer" || fields["Title"] != "currentTitle" {
		bad("落地补发的 SongInfo 应恰为 Name: name, Singer: singer, Title: currentTitle（标题恒为认领时的、不带封面），实得 %v", fields)
	}

	// ---- 4. landFetch 封面结果一支 ----
	const coverBind, coverStart = `rumSess.bindCoverGen(assocKey.gen, coverGen, url != "")`,
		"p.startCover(realQQCoverOps, coverGen, url, currentName, currentSinger, currentTitle)"
	urlAt, fallbackAt, bindAt, startAt := -1, -1, -1, -1
	for i, st := range a.landCover.List {
		if as, isAs := st.(*ast.AssignStmt); isAs && as.Tok == token.DEFINE && len(as.Lhs) == 1 && len(as.Rhs) == 1 &&
			str(as.Lhs[0]) == "url" && str(as.Rhs[0]) == "m.coverURL" {
			urlAt = i
		}
		if isCoverURLFallbackIf(st) {
			fallbackAt = i
		}
		switch exprStmt(st) {
		case coverBind:
			bindAt = i
		case coverStart:
			startAt = i
		}
	}
	if !(urlAt >= 0 && urlAt < fallbackAt && fallbackAt < bindAt && bindAt < startAt) {
		bad(`landFetch 封面结果一支应依次为 url := m.coverURL、if url == "" { url = currentCoverURL } else { currentCoverURL = url }、%s、%s`+
			"（地址为空时以本首已有的地址在当前代次重下，#220 设计 §6.6 第 2 步；实得 %d、%d、%d、%d）", coverBind, coverStart, urlAt, fallbackAt, bindAt, startAt)
	}
	return probs
}

// claimedNameProblems 把同一条规则扩到落地处之外：取词结果落地与播放中换词都经 showLyrics 发歌词，它发出的 all_lyrics 与无歌词时的
// 标题须取 currentTitle；currentTitle 只在换歌分支里赋值；currentName 与 currentSinger 只允许在换歌分支里赋值，或在 landFetch 的
// 取词成功一支经唯一允许的 currentName, currentSinger = name, singer 语句赋值；song_info_update 只在换歌分支与 landFetch 的取词
// 成功一支里发（封面回写统一经独立方法 startCover 的 EmitForGen）。找不到锚点时自报失效。
func claimedNameProblems(src string) []string {
	a, fail := findQQSessionAnchors(src)
	if fail != "" {
		return []string{fail}
	}
	str := types.ExprString
	within := func(n ast.Node, b ast.Node) bool { return n.Pos() >= b.Pos() && n.End() <= b.End() }
	var probs []string
	ast.Inspect(a.run.Body, func(x ast.Node) bool {
		switch x := x.(type) {
		case *ast.AssignStmt:
			for _, l := range x.Lhs {
				switch str(l) {
				case "currentTitle":
					if !within(x, a.sw.Body) {
						probs = append(probs, "换歌分支之外给 currentTitle 赋值")
					}
				case "currentName", "currentSinger":
					if !within(x, a.sw.Body) && !(within(x, a.landOK) && isLandedNamesAssign(x)) {
						probs = append(probs, "换歌分支与落地的 currentName, currentSinger = name, singer 之外给 "+str(l)+" 赋值")
					}
				}
			}
		case *ast.CallExpr:
			for _, arg := range x.Args {
				if str(arg) == "player.EventSongInfoUpdate" && !within(x, a.sw.Body) && !within(x, a.landOK) {
					probs = append(probs, "换歌分支与 landFetch 取词成功一支之外发了 song_info_update")
				}
			}
		}
		return true
	})
	emits := 0
	ast.Inspect(a.show.Body, func(x ast.Node) bool {
		c, ok := x.(*ast.CallExpr)
		if !ok {
			return true
		}
		switch {
		case str(c.Fun) == "p.emitNoLyrics" && len(c.Args) > 0:
			emits++
			if str(c.Args[0]) != "currentTitle" {
				probs = append(probs, "showLyrics 无歌词一支的标题应取 currentTitle，实得 "+str(c.Args[0]))
			}
		case str(c.Fun) == "p.Emit" && len(c.Args) == 2 && str(c.Args[0]) == "player.EventAllLyrics":
			emits++
			title := ""
			if u, ok := c.Args[1].(*ast.UnaryExpr); ok {
				if cl, ok := u.X.(*ast.CompositeLit); ok {
					for _, el := range cl.Elts {
						if kv, ok := el.(*ast.KeyValueExpr); ok && str(kv.Key) == "Title" {
							title = str(kv.Value)
						}
					}
				}
			}
			if title != "currentTitle" {
				probs = append(probs, "showLyrics 发 all_lyrics 的标题应取 currentTitle，实得 "+title)
			}
		}
		return true
	})
	if emits == 0 {
		probs = append(probs, "showLyrics 里没找到发歌词的调用 —— 门禁失效")
	}
	return probs
}

// TestBackfillKeepsClaimedNames 守住 runSession 换歌分支与取词、取封面结果落地（landFetch）的 #229 接线形状及落地处之外的
// 标题/名称不变式（Q-G），按 #220 的异步流程。
//
// #220 之前的变异记录（补取块给 currentTitle 赋值、补取块歌名直取 lrcName、删去 backfillNames 调用、NewSongGen 挪回
// runBackfillCover 的 fetchCoverURL 之后、runBackfillCover 删去封面地址回退、认领分支删去 currentCoverURL = coverURL、认领分支
// NewSongGen 挪回 p.Emit 之后，均隔离副本实测本例红）以补取块与 runBackfillCover 为锚，随 #220 改为落地处理而不再适用；
// 对应的约束改在 landFetch 上守，见下两条自测。
func TestBackfillKeepsClaimedNames(t *testing.T) {
	src := readQQMusicSource(t)
	if probs := backfillNameProblems(src); len(probs) > 0 {
		t.Fatalf("换歌分支或取词结果落地的 #229 歌名/歌手/封面代次接线不符：\n  %s", strings.Join(probs, "\n  "))
	}
	if probs := claimedNameProblems(src); len(probs) > 0 {
		t.Fatalf("落地处之外发出的歌名、歌手或标题没有沿用认领时的：\n  %s", strings.Join(probs, "\n  "))
	}
}

func hasRealProblem(probs []string) bool {
	for _, p := range probs {
		if !strings.Contains(p, "门禁失效") && !strings.HasPrefix(p, "解析失败") {
			return true
		}
	}
	return false
}

// TestBackfillNameCatchesKnownHoles 以改写过的源码确认门禁拦得住 #229 各类缺陷变体（含 #220 设计 §7.6 的 V10、V11、V14、
// V21、V22、V23 在源码上的写法）。改写找不到原文时自报失效。
func TestBackfillNameCatchesKnownHoles(t *testing.T) {
	src := readQQMusicSource(t)
	const (
		landNamesLine = "\t\tname, singer, send := landedNames(currentName, currentSinger, o.name, o.singer, m.lrcName, m.lrcSinger)\n"
		landSendIf    = "\t\tif send {\n"
		landEmit      = "p.Emit(player.EventSongInfoUpdate, &player.SongInfo{Name: name, Singer: singer, Title: currentTitle})"
		landBump      = "\n\t\tcoverGen = p.NewSongGen()\n"
		landBind      = "\t\trumSess.bindCoverGen(assocKey.gen, coverGen, true)\n"
		coverFallback = "\t\t\tif url == \"\" {\n\t\t\t\turl = currentCoverURL\n\t\t\t} else {\n\t\t\t\tcurrentCoverURL = url\n\t\t\t}\n"
		coverBind     = "rumSess.bindCoverGen(assocKey.gen, coverGen, url != \"\")"
		coverStart    = "p.startCover(realQQCoverOps, coverGen, url, currentName, currentSinger, currentTitle)"
		claimNames    = "\t\t\tcurrentName, currentSinger = meta.Name, meta.Singer\n"
		claimClearURL = "\t\t\tcurrentCoverURL = \"\"\n"
		claimGenLine  = "\t\t\tcoverGen = p.NewSongGen()\n"
		claimStatus   = "\t\t\tp.Emit(player.EventStatusUpdate, &player.StatusInfo{Status: \"playing\", Detail: title})\n"
	)
	replace := func(old, new string) func(string) string {
		return func(s string) string { return strings.Replace(s, old, new, 1) }
	}
	cases := []struct {
		name, needle string
		mutate       func(string) string
	}{
		{"落地歌名直接取歌词标签", landNamesLine, replace(landNamesLine, "\t\tname, singer, send := m.lrcName, m.lrcSinger, true\n")},
		{"落地不经 landedNames、直接沿用认领值", landNamesLine, replace(landNamesLine, "\t\tname, singer, send := currentName, currentSinger, false\n")},
		{"落地的内存回退取落地拍的读数（V18 的写法）", landNamesLine,
			replace(landNamesLine, strings.Replace(landNamesLine, "o.name, o.singer", "meta.Name, meta.Singer", 1))},
		{"补发的标题按歌词标签重拼", landEmit, replace(landEmit, strings.Replace(landEmit, "Title: currentTitle", "Title: m.lrcName + \" - \" + m.lrcSinger", 1))},
		{"补发带上封面地址", landEmit, replace(landEmit, strings.Replace(landEmit, "Title: currentTitle", "Title: currentTitle, Cover: currentCoverURL", 1))},
		{"名字不变也补发 song_info_update（V10）", landSendIf, replace(landSendIf, "\t\tif true {\n")},
		{"取词成功不推进下载代次（V11）", landBump, replace(landBump, "\n")},
		{"推进下载代次后不重新绑定 RUM（V21）", landBind, replace(landBind, "")},
		{"只在名字变化时推进下载代次（V22）", landBump, func(s string) string {
			s = strings.Replace(s, landBump, "\n", 1)
			return strings.Replace(s, landSendIf, landSendIf+"\t\t\tcoverGen = p.NewSongGen()\n", 1)
		}},
		{"落地以 := 遮蔽 coverGen", landBump, replace(landBump, "\n\t\tcoverGen := p.NewSongGen()\n")},
		{"删去封面地址回退（V23）", coverFallback, replace(coverFallback, "\t\t\tif url != \"\" {\n\t\t\t\tcurrentCoverURL = url\n\t\t\t}\n")},
		{"地址为空、此前无地址时仍按随后有下载绑定 RUM（V14）", coverBind, replace(coverBind, "rumSess.bindCoverGen(assocKey.gen, coverGen, true)")},
		{"startCover 用了错误的代次", coverStart, replace(coverStart, strings.Replace(coverStart, "coverGen, url", "0, url", 1))},
		{"startCover 用了发起时的内存歌名", coverStart, replace(coverStart, strings.Replace(coverStart, "currentName, currentSinger", "o.name, o.singer", 1))},
		{"换歌分支删去 currentCoverURL = \"\"", claimClearURL, replace(claimClearURL, "")},
		{"换歌分支删去 currentName, currentSinger = meta.Name, meta.Singer", claimNames, replace(claimNames, "")},
		{"换歌分支 NewSongGen 挪到首条宣告之后", claimGenLine, func(s string) string {
			s = strings.Replace(s, claimGenLine, "", 1)
			return strings.Replace(s, claimStatus, claimStatus+claimGenLine, 1)
		}},
		{"换歌分支 NewSongGen 之后改写代次变量", claimGenLine, replace(claimGenLine, claimGenLine+"\t\t\tcoverGen = 0\n")},
		{"换歌分支以 := 遮蔽 coverGen", claimGenLine, replace(claimGenLine, "\t\t\tcoverGen := p.NewSongGen()\n")},
		{"换歌分支起封面下载", claimGenLine, replace(claimGenLine, claimGenLine+"\t\t\tp.startCover(realQQCoverOps, coverGen, \"\", currentName, currentSinger, title)\n")},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if !strings.Contains(src, c.needle) {
				t.Fatalf("qqmusic.go 里找不到改写依赖的原文 %q —— 本条自测失效", c.needle)
			}
			mutated := c.mutate(src)
			if mutated == src {
				t.Fatalf("改写没有生效 —— 本条自测失效")
			}
			if !hasRealProblem(backfillNameProblems(mutated)) {
				t.Fatalf("门禁没有拦下这处改写（返回：%v）", backfillNameProblems(mutated))
			}
		})
	}
}

// TestClaimedNameCatchesKnownHoles 以改写过的源码确认 claimedNameProblems 拦得住落地处之外改写或另发歌名、歌手与标题，
// 且在 landFetch 取词成功一支内仅放行 currentName, currentSinger = name, singer、仍严禁给 currentTitle 赋值或绕过 landedNames 赋值。
// 改写找不到原文时自报失效。
func TestClaimedNameCatchesKnownHoles(t *testing.T) {
	src := readQQMusicSource(t)
	const (
		showTitle  = "Title: currentTitle, Duration: currentDurationSec, Position: pos"
		showNone   = "p.emitNoLyrics(currentTitle, currentDurationSec, pos, prog, lyricSt.hint())"
		showReset  = "\t\tcurrentLyrics = lines\n\t\tlastLineIdx = -1\n"
		tickShow   = "\t\t\tshowLyrics(lines, float32(anchorProgressMs)/1000.0, anchorTime)\n"
		landAssign = "\t\tcurrentName, currentSinger = name, singer\n"
		coverStart = "\t\t\tp.startCover(realQQCoverOps, coverGen, url, currentName, currentSinger, currentTitle)\n"
	)
	cases := []struct {
		name, needle string
		mutate       func(string) string
	}{
		{"showLyrics 的 all_lyrics 标题另取", showTitle, func(s string) string {
			return strings.Replace(s, showTitle, "Title: lyricSt.title, Duration: currentDurationSec, Position: pos", 1)
		}},
		{"showLyrics 无歌词一支的标题另取", showNone, func(s string) string {
			return strings.Replace(s, showNone, "p.emitNoLyrics(lyricSt.title, currentDurationSec, pos, prog, lyricSt.hint())", 1)
		}},
		{"showLyrics 改写 currentTitle", showReset, func(s string) string {
			return strings.Replace(s, showReset, showReset+"\t\tcurrentTitle = lyricSt.title\n", 1)
		}},
		{"播放中换词改写 currentName", tickShow, func(s string) string {
			return strings.Replace(s, tickShow, tickShow+"\t\t\tcurrentName, currentSinger = lyricSt.name, lyricSt.singer\n", 1)
		}},
		{"播放中换词另发 song_info_update", tickShow, func(s string) string {
			return strings.Replace(s, tickShow, tickShow+"\t\t\tp.Emit(player.EventSongInfoUpdate, &player.SongInfo{Title: currentTitle})\n", 1)
		}},
		{"落地改写 currentTitle", landAssign, func(s string) string {
			return strings.Replace(s, landAssign, landAssign+"\t\tcurrentTitle = name\n", 1)
		}},
		{"落地绕过 landedNames 直接给 currentName 赋值", landAssign, func(s string) string {
			return strings.Replace(s, landAssign, "\t\tcurrentName, currentSinger = m.lrcName, m.lrcSinger\n", 1)
		}},
		{"封面结果一支另发 song_info_update", coverStart, func(s string) string {
			return strings.Replace(s, coverStart, coverStart+"\t\t\tp.Emit(player.EventSongInfoUpdate, &player.SongInfo{Title: currentTitle, Cover: url})\n", 1)
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if !strings.Contains(src, c.needle) {
				t.Fatalf("qqmusic.go 里找不到改写依赖的原文 %q —— 本条自测失效", c.needle)
			}
			mutated := c.mutate(src)
			if mutated == src {
				t.Fatalf("改写没有生效 —— 本条自测失效")
			}
			if !hasRealProblem(claimedNameProblems(mutated)) {
				t.Fatalf("门禁没有拦下这处改写（返回：%v）", claimedNameProblems(mutated))
			}
		})
	}
}
