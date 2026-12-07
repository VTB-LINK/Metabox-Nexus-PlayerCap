package qqmusic

// 本文件是 runSession 取词与取封面尝试的接线门禁（#220，doc/design/qqmusic-async-fetch-220-design.md §7.5；实施计划 T8 的
// W1～W13）：只扫 qqmusic.go 的源码，守会话级用例（asyncorder、asyncidentity、asynclanding、asynclifecycle_test.go）看不到或
// 不便看的结构约束——作废与发起的处数与先后、落地点的位置、landFetch 里各句的次序与条件。行为由会话级用例守，两者互补，
// 不替代读代码。

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"slices"
	"strings"
	"testing"
)

// fetchWiringProblems 按 W1～W13 检查 src（qqmusic.go 的源码）里 runSession 的尝试接线，返回发现的问题，每条以所违反的条目
// 编号开头（如「W3：」）：
//
//	W1  全函数不引用 fetchLRC、fetchCoverURL、fetchLRCFn、fetchCoverURLFn、rereadSameSong、runBackfillCover、pendingCover、
//	    backfillCoverGate（请求只在尝试 goroutine 里发，取词之后的重读与暂缓封面已删）。
//	W2  jobs := newFetchJobs() 恰一处、是函数体的直属语句，在 defer cancel() 与 startAssocReader 之后、轮询循环之前；jobs 与 ctx
//	    别处不再定义或赋值；每处 jobs.start 的首参为 ctx（尝试随会话 ctx 取消，设计 §6.1「取消」）。
//	W3  jobs.stop() 全函数恰一处，是换歌分支的直属语句，在分支里每个 continue（等进度、等 songMid）之后、本分支的 jobs.start
//	    之前（设计 §6.2「何时作废」）。
//	W4  jobs.start 恰两处：换歌分支直属的 if idsReady 的本体、补取块只列 backfillRetry 的子句；补取块条件的 && 各项含 !released
//	    与 !jobs.inFlight()。
//	W5  落地循环 for m, ok := jobs.next(); ok; m, ok = jobs.next() { landFetch(m, jobs.origin) } 恰一处、是轮询循环的直属语句，
//	    在 if held { continue }、判定（judgeTick）与 if repausePending && isPaused { … } 之后，if lastName != "" {
//	    drainAssoc(time.Now()) } 之前；jobs.next 与 landFetch 全函数别处不调用（设计 §6.3）。
//	W6  loadOpen.step 恰一处，在轮询循环里换歌分支之前的直属语句里（拍首）。
//	W7  backfill.arm 恰三处、各一：换歌分支 if idsReady 的 else 一支、if v.resume 里、landFetch 封面结果一支以 !o.fill &&
//	    !m.lyricOK 为条件的 if 里；landFetch 的取词结果部分没有（设计 §6.5「失败」）。
//	W8  landFetch 取词成功一支的前两句依次为 coverGen = p.NewSongGen()、rumSess.bindCoverGen(assocKey.gen, coverGen, true)；
//	    p.NewSongGen 全函数恰两处（换歌分支、此处）。
//	W9  landFetch 封面结果一支的直属语句依次有：applyDetail(assocKey, o.sid, o.smid, m.det) 的写入、if o.fill { exhaustDetail 的
//	    写入 }、noteDetail(o.sid, o.smid, m.det)、url := m.coverURL、地址回退（为空取 currentCoverURL，非空写入它）、
//	    rumSess.bindCoverGen(assocKey.gen, coverGen, url != "")、p.startCover(realQQCoverOps, coverGen, url, currentName,
//	    currentSinger, currentTitle)；p.startCover 全函数恰一处。
//	W10 landFetch 里 showLyrics 恰一处，在取词成功一支直属的 if shouldShowLanded(changed, len(currentLyrics) == 0, durChanged)
//	    里；song_info_update 只在直属的 if send 里发，send 取自 landedNames；不直接发 all_lyrics，不调 emitNoLyrics。
//	W11 landFetch 不引用 meta：内存歌名、歌手与时长只取发起时记下的 o（设计 §6.2）。
//	W12 换歌分支的直属语句含 lyricsPending = true（设计 §6.4 第 2 步）。认领拍清 currentLyrics（V19）按主会话裁定只由 S34 等
//	    行为用例守，本门禁不查。
//	W13 换歌分支里 lyricSt.refresh 恰一处，在 if idsReady 的 else 一支（设计 §6.4 第 4 步）。
func fetchWiringProblems(src string) []string {
	a, fail := findQQSessionAnchors(src)
	if fail != "" {
		return []string{fail}
	}
	str := types.ExprString
	run, sw, fill, land := a.run, a.sw, a.fill, a.land
	pos := func(n ast.Node) string { return fmt.Sprintf("qqmusic.go:%d", a.fset.Position(n.Pos()).Line) }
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
	isCall := func(s ast.Stmt, text string) bool {
		e, ok := s.(*ast.ExprStmt)
		return ok && str(e.X) == text
	}
	isAssign := func(s ast.Stmt, tok token.Token, lhs, rhs string) bool {
		as, ok := s.(*ast.AssignStmt)
		return ok && as.Tok == tok && len(as.Lhs) == 1 && len(as.Rhs) == 1 && str(as.Lhs[0]) == lhs && str(as.Rhs[0]) == rhs
	}
	ifCond := func(s ast.Stmt, cond string) *ast.IfStmt {
		if ifs, ok := s.(*ast.IfStmt); ok && ifs.Init == nil && str(ifs.Cond) == cond {
			return ifs
		}
		return nil
	}
	var conj func(e ast.Expr) []string
	conj = func(e ast.Expr) []string {
		switch x := e.(type) {
		case *ast.BinaryExpr:
			if x.Op == token.LAND {
				return append(conj(x.X), conj(x.Y)...)
			}
		case *ast.ParenExpr:
			return conj(x.X)
		}
		return []string{str(e)}
	}
	var probs []string
	add := func(w, format string, args ...any) { probs = append(probs, w+"："+fmt.Sprintf(format, args...)) }

	// 函数体的直属语句。
	ctxIdx, deferIdx, readerIdx, jobsIdx, loopIdx := -1, -1, -1, -1, -1
	var ctxStmt, jobsStmt *ast.AssignStmt
	var loop *ast.ForStmt
	for i, s := range run.Body.List {
		switch s := s.(type) {
		case *ast.AssignStmt:
			switch {
			case s.Tok == token.DEFINE && len(s.Lhs) == 2 && str(s.Lhs[0]) == "ctx" && ctxStmt == nil:
				ctxIdx, ctxStmt = i, s
			case isAssign(s, token.DEFINE, "jobs", "newFetchJobs()") && jobsStmt == nil:
				jobsIdx, jobsStmt = i, s
			case len(calls(s, "startAssocReader")) > 0:
				readerIdx = i
			}
		case *ast.DeferStmt:
			if str(s.Call) == "cancel()" {
				deferIdx = i
			}
		case *ast.ForStmt:
			if s.Init == nil && s.Cond == nil && s.Post == nil {
				loopIdx, loop = i, s
			}
		}
	}
	if loop == nil {
		return []string{"没找到 runSession 的轮询循环 —— 门禁失效"}
	}
	body := loop.Body.List
	idx := func(match func(ast.Stmt) bool) int {
		for i, s := range body {
			if match(s) {
				return i
			}
		}
		return -1
	}
	swIdx := idx(func(s ast.Stmt) bool { return s == ast.Stmt(sw) })
	var idsIf *ast.IfStmt
	for _, s := range sw.Body.List {
		if ifs := ifCond(s, "idsReady"); ifs != nil {
			idsIf = ifs
		}
	}
	inNoIDs := func(n ast.Node) bool { return idsIf != nil && idsIf.Else != nil && within(n, idsIf.Else) }
	starts := calls(run, "jobs.start")

	// W1
	forbidden := []string{"fetchLRC", "fetchCoverURL", "fetchLRCFn", "fetchCoverURLFn", "rereadSameSong", "runBackfillCover",
		"pendingCover", "backfillCoverGate"}
	ast.Inspect(run, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok && slices.Contains(forbidden, id.Name) {
			add("W1", "%s 引用了 %s：请求只在尝试 goroutine 里发，取词之后的重读与暂缓封面已删", pos(id), id.Name)
		}
		return true
	})

	// W2
	if n := len(calls(run, "newFetchJobs")); n != 1 {
		add("W2", "newFetchJobs() 应全函数恰一处，实得 %d 处", n)
	}
	switch {
	case jobsStmt == nil:
		add("W2", "没有函数体直属的 jobs := newFetchJobs()")
	case ctxIdx < 0 || deferIdx < 0 || readerIdx < 0 || !(ctxIdx < jobsIdx && deferIdx < jobsIdx && readerIdx < jobsIdx && jobsIdx < loopIdx):
		add("W2", "jobs := newFetchJobs() 应在 ctx 的定义、defer cancel() 与 startAssocReader 之后、轮询循环之前：ctx %d、defer %d、"+
			"读取者 %d、jobs %d、循环 %d", ctxIdx, deferIdx, readerIdx, jobsIdx, loopIdx)
	}
	ast.Inspect(run, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.AssignStmt:
			for _, l := range x.Lhs {
				if name := str(l); name == "jobs" && x != jobsStmt || name == "ctx" && x != ctxStmt {
					add("W2", "%s 另行定义或赋值了 %s：尝试只由开头建的 jobs 管、随会话的 ctx 取消", pos(x), name)
				}
			}
		case *ast.ValueSpec:
			for _, id := range x.Names {
				if id.Name == "jobs" || id.Name == "ctx" {
					add("W2", "%s 另行声明了 %s", pos(id), id.Name)
				}
			}
		}
		return true
	})
	for _, c := range starts {
		if len(c.Args) == 0 || str(c.Args[0]) != "ctx" {
			add("W2", "%s 的 jobs.start 首参应为会话的 ctx（会话结束即取消在飞的尝试）", pos(c))
		}
	}

	// W3
	stops := calls(run, "jobs.stop")
	if len(stops) != 1 {
		add("W3", "jobs.stop() 应全函数恰一处（作废只在换歌认领时），实得 %d 处", len(stops))
	}
	var stop ast.Stmt
	for _, s := range sw.Body.List {
		if isCall(s, "jobs.stop()") {
			stop = s
		}
	}
	if stop == nil {
		add("W3", "换歌分支里没有直属的 jobs.stop()：认领新歌不作废上一首在飞的尝试")
	} else {
		ast.Inspect(sw.Body, func(n ast.Node) bool {
			if b, ok := n.(*ast.BranchStmt); ok && b.Tok == token.CONTINUE && b.Pos() > stop.Pos() {
				add("W3", "jobs.stop() 应在换歌分支的每个 continue（等进度、等 songMid）之后，%s 的 continue 在它之后", pos(b))
			}
			return true
		})
		for _, c := range starts {
			if within(c, sw) && c.Pos() < stop.Pos() {
				add("W3", "jobs.stop() 应早于本分支发起认领尝试（%s）：否则刚发起的尝试随即被作废", pos(c))
			}
		}
	}

	// W4
	var retry *ast.CaseClause
	ast.Inspect(fill.Body, func(n ast.Node) bool {
		if cc, ok := n.(*ast.CaseClause); ok && len(cc.List) == 1 && str(cc.List[0]) == "backfillRetry" {
			retry = cc
		}
		return true
	})
	nClaim, nFill := 0, 0
	for _, c := range starts {
		switch {
		case idsIf != nil && within(c, idsIf.Body):
			nClaim++
		case retry != nil && within(c, retry):
			nFill++
		default:
			add("W4", "%s 的 jobs.start 不在换歌分支 if idsReady 的本体或补取块的 backfillRetry 子句里", pos(c))
		}
	}
	if len(starts) != 2 || nClaim != 1 || nFill != 1 {
		add("W4", "jobs.start 应恰两处（换歌分支编号就绪一支、补取块的 backfillRetry 子句各一），实得 %d 处（认领 %d、补取 %d）",
			len(starts), nClaim, nFill)
	}
	for _, want := range []string{"!released", "!jobs.inFlight()"} {
		if !slices.Contains(conj(fill.Cond), want) {
			add("W4", "补取块的条件应含 %s，实得 %s", want, str(fill.Cond))
		}
	}

	// W5
	isLandLoop := func(s ast.Stmt) bool {
		f, ok := s.(*ast.ForStmt)
		if !ok || f.Init == nil || f.Post == nil || f.Cond == nil || str(f.Cond) != "ok" || len(f.Body.List) != 1 {
			return false
		}
		next := func(s ast.Stmt, tok token.Token) bool {
			as, ok := s.(*ast.AssignStmt)
			return ok && as.Tok == tok && len(as.Lhs) == 2 && len(as.Rhs) == 1 && str(as.Lhs[0]) == "m" && str(as.Lhs[1]) == "ok" &&
				str(as.Rhs[0]) == "jobs.next()"
		}
		return next(f.Init, token.DEFINE) && next(f.Post, token.ASSIGN) && isCall(f.Body.List[0], "landFetch(m, jobs.origin)")
	}
	landIdx := idx(isLandLoop)
	heldIdx := idx(func(s ast.Stmt) bool {
		ifs := ifCond(s, "held")
		if ifs == nil || len(ifs.Body.List) != 1 {
			return false
		}
		b, ok := ifs.Body.List[0].(*ast.BranchStmt)
		return ok && b.Tok == token.CONTINUE
	})
	judgeIdx := idx(func(s ast.Stmt) bool { as, ok := s.(*ast.AssignStmt); return ok && len(calls(as, "judgeTick")) > 0 })
	retryIdx := idx(func(s ast.Stmt) bool { return ifCond(s, "repausePending && isPaused") != nil })
	drainIdx := idx(func(s ast.Stmt) bool {
		ifs := ifCond(s, `lastName != ""`)
		return ifs != nil && len(ifs.Body.List) == 1 && isCall(ifs.Body.List[0], "drainAssoc(time.Now())")
	})
	if n := len(calls(run, "jobs.next")); n != 2 {
		add("W5", "jobs.next 应只在落地循环的初始与后置语句里各调一次，全函数实得 %d 处", n)
	}
	if n := len(calls(run, "landFetch")); n != 1 {
		add("W5", "landFetch 应全函数只在落地循环里调一次，实得 %d 处", n)
	}
	switch {
	case landIdx < 0:
		add("W5", "轮询循环里没有直属的 for m, ok := jobs.next(); ok; m, ok = jobs.next() { landFetch(m, jobs.origin) }")
	case heldIdx < 0 || judgeIdx < 0 || retryIdx < 0 || drainIdx < 0:
		add("W5", "没找到 if held、判定、暂停补发的再试或读取者结果（%d、%d、%d、%d）—— 门禁失效", heldIdx, judgeIdx, retryIdx, drainIdx)
	case !(heldIdx < landIdx && judgeIdx < landIdx && retryIdx < landIdx && landIdx < drainIdx):
		add("W5", "落地循环应在 if held、判定与暂停补发的再试之后、读取者结果之前：if held %d、判定 %d、再试 %d、落地 %d、读取者 %d",
			heldIdx, judgeIdx, retryIdx, landIdx, drainIdx)
	}

	// W6
	switch steps := calls(run, "loadOpen.step"); {
	case len(steps) != 1:
		add("W6", "loadOpen.step 应全函数恰一处（拍首），实得 %d 处", len(steps))
	case swIdx < 0:
		add("W6", "换歌分支不是轮询循环的直属语句 —— 门禁失效")
	default:
		if k := idx(func(s ast.Stmt) bool { return within(steps[0], s) }); k < 0 || k > swIdx {
			add("W6", "loadOpen.step 应在拍首（轮询循环里换歌分支之前的直属语句），实在 %s", pos(steps[0]))
		}
	}

	// W7
	var resumeIf, landArmIf *ast.IfStmt
	for _, s := range body {
		if ifs := ifCond(s, "v.resume"); ifs != nil {
			resumeIf = ifs
		}
	}
	for _, s := range a.landCover.List {
		if ifs := ifCond(s, "!o.fill && !m.lyricOK"); ifs != nil {
			landArmIf = ifs
		}
	}
	arms := calls(run, "backfill.arm")
	nNoIDs, nResume, nLand := 0, 0, 0
	for _, c := range arms {
		switch {
		case inNoIDs(c):
			nNoIDs++
		case resumeIf != nil && within(c, resumeIf.Body):
			nResume++
		case landArmIf != nil && within(c, landArmIf.Body):
			nLand++
		case within(c, land) && !within(c, a.landCover):
			add("W7", "%s 在取词结果落地处开补取窗口：认领尝试在末条（封面结果）落地时才开", pos(c))
		default:
			add("W7", "%s 的 backfill.arm 不在三处之一（换歌分支编号缺位一支、if v.resume、封面结果一支的 if !o.fill && !m.lyricOK）", pos(c))
		}
	}
	if len(arms) != 3 || nNoIDs != 1 || nResume != 1 || nLand != 1 {
		add("W7", "backfill.arm 应恰三处、各一，实得 %d 处（编号缺位 %d、恢复 %d、封面结果 %d）", len(arms), nNoIDs, nResume, nLand)
	}

	// W8
	ok := a.landOK.List
	if len(ok) < 2 || !isCoverGenBump(ok[0]) || !isCall(ok[1], "rumSess.bindCoverGen(assocKey.gen, coverGen, true)") {
		add("W8", "取词成功一支的前两句应依次为 coverGen = p.NewSongGen()、rumSess.bindCoverGen(assocKey.gen, coverGen, true)")
	}
	nSw, nOK := 0, 0
	gens := calls(run, "p.NewSongGen")
	for _, c := range gens {
		switch {
		case within(c, sw):
			nSw++
		case len(ok) > 0 && within(c, ok[0]):
			nOK++
		}
	}
	if len(gens) != 2 || nSw != 1 || nOK != 1 {
		add("W8", "p.NewSongGen 应恰两处（换歌分支、取词成功一支的首句），实得 %d 处（换歌分支 %d、首句 %d）", len(gens), nSw, nOK)
	}

	// W9
	hasAssign := func(n ast.Node, lhs, rhs string) bool {
		found := false
		ast.Inspect(n, func(x ast.Node) bool {
			if s, ok := x.(ast.Stmt); ok && isAssign(s, token.ASSIGN, lhs, rhs) {
				found = true
			}
			return true
		})
		return found
	}
	coverSteps := []struct {
		name  string
		match func(ast.Stmt) bool
	}{
		{"applyDetail(assocKey, o.sid, o.smid, m.det) 的写入", func(s ast.Stmt) bool {
			ifs, ok := s.(*ast.IfStmt)
			if !ok || ifs.Init == nil || str(ifs.Cond) != "ok" {
				return false
			}
			c := calls(ifs.Init, "applyDetail")
			return len(c) == 1 && str(c[0]) == "applyDetail(assocKey, o.sid, o.smid, m.det)" && hasAssign(ifs.Body, "assocKey", "k")
		}},
		{"if o.fill { exhaustDetail 的写入 }", func(s ast.Stmt) bool {
			ifs := ifCond(s, "o.fill")
			return ifs != nil && len(calls(ifs.Body, "exhaustDetail")) == 1 && hasAssign(ifs.Body, "assocKey", "k")
		}},
		{"noteDetail(o.sid, o.smid, m.det)", func(s ast.Stmt) bool { return isCall(s, "noteDetail(o.sid, o.smid, m.det)") }},
		{"url := m.coverURL", func(s ast.Stmt) bool { return isAssign(s, token.DEFINE, "url", "m.coverURL") }},
		{"地址回退（if url == \"\" { url = currentCoverURL } else { currentCoverURL = url }）", isCoverURLFallbackIf},
		{`rumSess.bindCoverGen(assocKey.gen, coverGen, url != "")`, func(s ast.Stmt) bool {
			return isCall(s, `rumSess.bindCoverGen(assocKey.gen, coverGen, url != "")`)
		}},
		{"p.startCover(realQQCoverOps, coverGen, url, currentName, currentSinger, currentTitle)", func(s ast.Stmt) bool {
			return isCall(s, "p.startCover(realQQCoverOps, coverGen, url, currentName, currentSinger, currentTitle)")
		}},
	}
	from := 0
	for _, st := range coverSteps {
		k := slices.IndexFunc(a.landCover.List[from:], st.match)
		if k < 0 {
			add("W9", "封面结果一支在前一句之后没有直属的 %s", st.name)
			continue
		}
		from += k + 1
	}
	if n := len(calls(run, "p.startCover")); n != 1 {
		add("W9", "p.startCover 应全函数恰一处（封面结果落地），实得 %d 处", n)
	}

	// W10
	var showIf, sendIf *ast.IfStmt
	sendFromLanded := false
	for _, s := range ok {
		if ifs := ifCond(s, "shouldShowLanded(changed, len(currentLyrics) == 0, durChanged)"); ifs != nil {
			showIf = ifs
		}
		if ifs := ifCond(s, "send"); ifs != nil {
			sendIf = ifs
		}
		if as, isAs := s.(*ast.AssignStmt); isAs && as.Tok == token.DEFINE && len(as.Lhs) == 3 && str(as.Lhs[2]) == "send" &&
			len(as.Rhs) == 1 && len(calls(as.Rhs[0], "landedNames")) == 1 {
			sendFromLanded = true
		}
	}
	if shows := calls(land, "showLyrics"); len(shows) != 1 || showIf == nil || !within(shows[0], showIf.Body) {
		add("W10", "landFetch 应只在取词成功一支直属的 if shouldShowLanded(changed, len(currentLyrics) == 0, durChanged) 里调一次 "+
			"showLyrics，实得 %d 处", len(shows))
	}
	if !sendFromLanded {
		add("W10", "取词成功一支没有直属的 …, send := landedNames(…)")
	}
	for _, fun := range []string{"p.Emit", "p.TryEmit", "p.EmitForGen"} {
		for _, c := range calls(land, fun) {
			at := 0
			if fun == "p.EmitForGen" {
				at = 1
			}
			if len(c.Args) <= at {
				continue
			}
			switch str(c.Args[at]) {
			case "player.EventSongInfoUpdate":
				if sendIf == nil || !within(c, sendIf.Body) {
					add("W10", "%s 的 song_info_update 不在取词成功一支直属的 if send 里：取舍后名字不变不补发", pos(c))
				}
			case "player.EventAllLyrics":
				add("W10", "%s 在 landFetch 里直接发 all_lyrics：应经 showLyrics、按 shouldShowLanded 发", pos(c))
			}
		}
	}
	for _, c := range calls(land, "p.emitNoLyrics") {
		add("W10", "%s 在 landFetch 里直接调 emitNoLyrics：应经 showLyrics", pos(c))
	}

	// W11
	ast.Inspect(land.Body, func(n ast.Node) bool {
		if id, isID := n.(*ast.Ident); isID && id.Name == "meta" {
			add("W11", "%s 的 landFetch 引用了 meta：落地拍可能是歌名为空或占位串的拍，内存歌名、歌手与时长只取发起时记下的 o", pos(id))
		}
		return true
	})

	// W12
	if !slices.ContainsFunc(sw.Body.List, func(s ast.Stmt) bool { return isAssign(s, token.ASSIGN, "lyricsPending", "true") }) {
		add("W12", "换歌分支没有直属的 lyricsPending = true：取词结果落地才了结")
	}

	// W13
	nRefresh := 0
	for _, c := range calls(sw, "lyricSt.refresh") {
		if inNoIDs(c) {
			nRefresh++
		} else {
			add("W13", "%s 的 lyricSt.refresh 不在换歌分支编号缺位一支：编号就绪时在线原始行还空，按「在线 0 行」折算会让 RUM 把这首落定为在线、空", pos(c))
		}
	}
	if nRefresh != 1 {
		add("W13", "换歌分支编号缺位一支的 lyricSt.refresh 应恰一处，实得 %d 处", nRefresh)
	}
	return probs
}

// TestRunSessionFetchWiring 钉住 runSession 取词与取封面尝试的接线（W1～W13，见 fetchWiringProblems）。门禁自身的变异见下一条。
//
// 变异自证（隔离副本实测，设计 §7.6 的变异逐条写进 qqmusic.go，本例报出的条目）：
//   - V1 认领尝试改回同步（发起之后在认领分支里阻塞到末条落地）→ W5（jobs.next 与 landFetch 多一处）；同步调取词的写法 → W1（自测）。
//   - V2 认领不作废 → W3；V3 作废挪到发起之后 → W3；作废挪到换歌分支开头（等进度之前，S21 的补充）→ W3；重开时作废（S17 的补充）→ W3。
//   - V7 补取块不判在飞、V15 去掉 !released、V17 只在 backfillRetry 判在飞 → W4。
//   - V8 写进 if m.err != nil 的本体 → 找不到取词成功一支的锚点，报「门禁失效」（同样是红；assocwiring、backfillname 的门禁同此）；
//     写在 if m.err != nil 之前 → W7。
//   - V9、V10 → W10。V11、V21、V22（推进挪进 if send，绑定留在原处或一起挪入）→ W8。V14、V23 → W9。V20 → W13。
//   - V12、V13、落地挪到换歌分支之前（S20 的补充）、补取尝试改回同步（S14 的补充）→ W5；入队失败不再试（S30 的补充）→ W5 找不到
//     再试的 if，报「门禁失效」。
//   - V18 在调用处把 origin 的歌名、歌手、时长换成落地拍的 meta → W5；在 landFetch 里直接引用 meta 编译不过，只在自测里由 W11 报出。
//   - runSession 去掉 defer cancel() → W2。
//   - V19 认领拍不清 currentLyrics：不报（主会话裁定，由 S34 与回放用例守）。V5（fetchjobs.go）、V24～V27（startCover）不在本门禁
//     范围。
func TestRunSessionFetchWiring(t *testing.T) {
	if probs := fetchWiringProblems(readQQMusicSource(t)); len(probs) > 0 {
		t.Fatalf("runSession 的取词与取封面尝试接线不符：\n  %s", strings.Join(probs, "\n  "))
	}
}

// TestNoRereadOrDeferredCover 守 #220 删去的两个旧机制不回到包里（设计 §6.7、§6.10、§6.12）：包内非测试源码不再出现标识符
// rereadSameSong（取词之后重读元数据、按 #202 判能否采用）与 backfillCoverGate（#248 本地首轮认定未决时暂缓补取的取封面）。
// 取词与取封面改在尝试 goroutine 里之后，轮询线程不再被请求阻塞，两者都无从谈起。runSession 里不引用它们另由 W1 守；本条管包内
// 其余位置，如把它们留作辅助函数、类型再从别处调用。
//
// 变异自证（隔离副本实测）：qqmusic.go 放回 rereadSameSong 的函数声明，本例红；放回 backfillCoverGate 的类型声明，本例红。
func TestNoRereadOrDeferredCover(t *testing.T) {
	srcs := readQQMusicNonTestSources(t)
	if _, ok := srcs["qqmusic.go"]; !ok {
		t.Fatal("没找到 qqmusic.go —— 门禁失效")
	}
	fset := token.NewFileSet()
	for name, src := range srcs {
		f, err := parser.ParseFile(fset, name, src, 0)
		if err != nil {
			t.Fatalf("解析 %s 失败: %v", name, err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok && (id.Name == "rereadSameSong" || id.Name == "backfillCoverGate") {
				t.Errorf("%s 出现 %s：取词之后的重读与暂缓封面已随 #220 删去", fset.Position(id.Pos()), id.Name)
			}
			return true
		})
	}
}

// TestFetchWiringCatchesKnownHoles 以改写过的源码确认 fetchWiringProblems 拦得住各处接线变异：W1～W13 每条至少一种改写（即对应的
// 设计 §7.6 变异写进 qqmusic.go 的写法），每种改写都要报出它所属的那一条。改写找不到原文时自报失效（源码变了，本条自测要跟着
// 改）。改写只需能解析，不必能编译。
//
// 变异自证（隔离副本实测，改的是上面的 fetchWiringProblems）：W3 不查 continue，「作废挪到换歌分支开头」红；W5 不查落地循环的
// 次序，V12、V13、「挪到换歌分支之前」「挪到读取者结果之后」红；W8 不查前两句，V21 红；W10 不查 if send，V10 与「名字补发挪出
// if send」红；W2 不查 jobs.start 的首参，两条「改用 context.Background()」红。
func TestFetchWiringCatchesKnownHoles(t *testing.T) {
	src := readQQMusicSource(t)
	replace := func(old, new string) func(string) string {
		return func(s string) string { return strings.Replace(s, old, new, 1) }
	}
	// move 删掉 block，再把它插在 at 之前（after 为真时插在 at 之后）；找不到 at 时不改写。
	move := func(block, at string, after bool) func(string) string {
		return func(orig string) string {
			s := strings.Replace(orig, block, "", 1)
			if !strings.Contains(s, at) {
				return orig
			}
			if after {
				return strings.Replace(s, at, at+block, 1)
			}
			return strings.Replace(s, at, block+at, 1)
		}
	}
	both := func(fs ...func(string) string) func(string) string {
		return func(s string) string {
			for _, f := range fs {
				s = f(s)
			}
			return s
		}
	}
	// lineOf 是 src 里含 needle 的整行（含行尾换行）；找不到为 needle 本身（随后的「找不到原文」检查报失效）。
	lineOf := func(needle string) string {
		i := strings.Index(src, needle)
		if i < 0 {
			return needle
		}
		start := strings.LastIndex(src[:i], "\n") + 1
		end := i + strings.Index(src[i:], "\n") + 1
		return src[start:end]
	}
	const (
		jobsDecl     = "\tjobs := newFetchJobs()"
		readerLine   = "\treader, _ := startAssocReader("
		pollSleepIf  = "\t\tif p.sleepOrStop(lyricSt.pollSleep(pollInterval, time.Now())) {\n"
		swHead       = "\t\tif meta.Name != lastName && meta.Name != \"\" && !strings.HasPrefix(meta.Name, \"QQ音乐\") {\n"
		swTail       = "\t\t} else if meta.Name == lastName {\n"
		stopLine     = "\t\t\tjobs.stop()\n"
		pendingLine  = "\t\t\tlyricsPending = true\n"
		idsIfLine    = "\t\t\tif idsReady {\n"
		claimCookie  = "\t\t\t\tcookie := mem.FindCookie()\n\t\t\t\tjobs.start(ctx, fetchOrigin{sid:"
		claimEnd     = "durMs: meta.DurationMs, start: lyricStart}, cookie)\n"
		noIDsRefresh = "\t\t\t\tlyricSt.refresh(assocKey.hasIDs(), offsetSec)\n"
		fillCond     = "if lyricsPending && !released && !jobs.inFlight() && meta.Name == lastName"
		giveUpCase   = "\t\t\tcase backfillGiveUp:\n"
		retryCase    = "\t\t\tcase backfillRetry:\n"
		fillEnd      = "durMs: meta.DurationMs, heapMid: heapMid}, cookie)\n"
		reopenSubmit = "\t\treader.Submit(assocKey)\n\t\tif byLoading {\n"
		resumeArm    = "\t\t\t\tbackfill.arm(sampleTime)\n"
		landLoop     = "\t\tfor m, ok := jobs.next(); ok; m, ok = jobs.next() {\n\t\t\tlandFetch(m, jobs.origin)\n\t\t}\n"
		landFor      = "\t\tfor m, ok := jobs.next(); ok; m, ok = jobs.next() {\n"
		landCall     = "\t\t\tlandFetch(m, jobs.origin)\n"
		holdHead     = "\t\t// --- 换歌前进度归零的暂扣（#202）---"
		judgeHead    = "\t\t// --- 暂停与恢复判定（#172）---"
		reopenHead   = "\t\t// --- 同一首重开"
		clockHead    = "\t\t// --- 本地时钟插值 ---"
		lyricFailIf  = "\t\tif m.err != nil {\n\t\t\treturn // 取词失败"
		landArmCond  = "if !o.fill && !m.lyricOK {"
		landBump     = "\t\tcoverGen = p.NewSongGen()\n\t\trumSess.bindCoverGen(assocKey.gen, coverGen, true)\n"
		landBind     = "\t\trumSess.bindCoverGen(assocKey.gen, coverGen, true)\n"
		landGen      = "\t\tcoverGen = p.NewSongGen()\n"
		sendIf       = "\t\tif send {\n"
		sendEmit     = "\t\tif send {\n\t\t\tp.Emit(player.EventSongInfoUpdate, &player.SongInfo{Name: name, Singer: singer, Title: currentTitle})\n\t\t}\n"
		setRaw       = "\t\tlyricSt.setOnlineRaw(m.lines)\n"
		landed       = "landedNames(currentName, currentSinger, o.name, o.singer, m.lrcName, m.lrcSinger)"
		durLine      = "currentDurationSec = float32(o.durMs) / 1000.0"
		showIf       = "if shouldShowLanded(changed, len(currentLyrics) == 0, durChanged) {"
		showIfLine   = "\t\tif shouldShowLanded(changed, len(currentLyrics) == 0, durChanged) {\n"
		showCallEnd  = "\t\t\tshowLyrics(shown, float32(anchorProgressMs)/1000.0, anchorTime)\n\t\t}\n"
		applyIf      = "\t\t\tif k, ok := applyDetail(assocKey, o.sid, o.smid, m.det); ok {\n"
		exhaustIf    = "\t\t\tif o.fill {\n\t\t\t\tif k, ok := exhaustDetail(assocKey); ok {"
		noteLine     = "\t\t\tnoteDetail(o.sid, o.smid, m.det)\n"
		fallbackIf   = "\t\t\tif url == \"\" {\n\t\t\t\turl = currentCoverURL\n\t\t\t} else {\n\t\t\t\tcurrentCoverURL = url\n\t\t\t}\n"
		coverBind    = `rumSess.bindCoverGen(assocKey.gen, coverGen, url != "")`
		startCover   = "\t\t\tp.startCover(realQQCoverOps, coverGen, url, currentName, currentSinger, currentTitle)\n"
		syncLanding  = "\t\t\t\tfor jobs.inFlight() {\n\t\t\t\t\tif m, ok := jobs.next(); ok {\n\t\t\t\t\t\tlandFetch(m, jobs.origin)\n" +
			"\t\t\t\t\t} else {\n\t\t\t\t\t\ttime.Sleep(time.Millisecond)\n\t\t\t\t\t}\n\t\t\t\t}\n"
	)
	cases := []struct {
		w       string // 应报出的条目
		name    string
		mutate  func(string) string
		needles []string // 改写依赖的原文
	}{
		{"W1", "认领尝试改回同步取词（V1）", replace(claimEnd, claimEnd+"\t\t\t\tfetchLRCFn(ctx, meta.SongID, meta.SongMid, cookie, meta.DurationMs)\n"), []string{claimEnd}},
		{"W1", "换歌分支同步取封面", replace(claimEnd, claimEnd+"\t\t\t\tfetchCoverURL(ctx, meta.SongID, meta.SongMid)\n"), []string{claimEnd}},
		{"W1", "补取块放回取词之后的重读", replace(fillEnd, fillEnd+"\t\t\t\t\trereadSameSong(mem, lastMemProgress)\n"), []string{fillEnd}},
		{"W1", "换歌分支放回暂缓封面", replace(stopLine, stopLine+"\t\t\tpendingCover.reset()\n"), []string{stopLine}},
		{"W1", "每拍放回 runBackfillCover", replace(landLoop, landLoop+"\t\trunBackfillCover()\n"), []string{landLoop}},

		{"W2", "jobs 建在读取者之前", move(lineOf(jobsDecl), readerLine, false), []string{jobsDecl, readerLine}},
		{"W2", "jobs 每拍新建", replace(pollSleepIf, "\t\tjobs = newFetchJobs()\n"+pollSleepIf), []string{pollSleepIf}},
		{"W2", "认领尝试改用 context.Background()", replace("jobs.start(ctx, fetchOrigin{sid:", "jobs.start(context.Background(), fetchOrigin{sid:"),
			[]string{"jobs.start(ctx, fetchOrigin{sid:"}},
		{"W2", "补取尝试改用 context.Background()", replace("jobs.start(ctx, fetchOrigin{fill: true,", "jobs.start(context.Background(), fetchOrigin{fill: true,"),
			[]string{"jobs.start(ctx, fetchOrigin{fill: true,"}},
		{"W2", "换歌分支遮蔽 ctx", replace(claimCookie, "\t\t\t\tctx := context.Background()\n"+claimCookie), []string{claimCookie}},

		{"W3", "认领不作废（V2）", replace(stopLine, ""), []string{stopLine}},
		{"W3", "作废挪到发起认领尝试之后（V3）", move(stopLine, swTail, false), []string{stopLine, swTail}},
		{"W3", "作废挪到换歌分支开头（等进度之前）", move(stopLine, swHead, true), []string{stopLine, swHead}},
		{"W3", "补取窗口用尽即作废在飞的尝试（V17 的一种写法）", replace(giveUpCase, giveUpCase+"\t\t\t\tjobs.stop()\n"), []string{giveUpCase}},

		{"W4", "补取块不判在飞（V7）", replace(fillCond, strings.Replace(fillCond, "!jobs.inFlight() && ", "", 1)), []string{fillCond}},
		{"W4", "放行拍照常补取（V15）", replace(fillCond, strings.Replace(fillCond, "!released && ", "", 1)), []string{fillCond}},
		{"W4", "窗口到期截断在飞的尝试（V17：只在 backfillRetry 判在飞）", both(
			replace(fillCond, strings.Replace(fillCond, "!jobs.inFlight() && ", "", 1)),
			replace(retryCase, retryCase+"\t\t\t\tif jobs.inFlight() {\n\t\t\t\t\tbreak\n\t\t\t\t}\n")), []string{fillCond, retryCase}},
		{"W4", "重开时另发起一次", replace(reopenSubmit, "\t\treader.Submit(assocKey)\n\t\tjobs.start(ctx, jobs.origin, \"\")\n\t\tif byLoading {\n"),
			[]string{reopenSubmit}},

		{"W5", "落地挪到暂扣判定之前（V12）", move(landLoop, holdHead, false), []string{landLoop, holdHead}},
		{"W5", "落地挪到暂停与恢复判定之前（V13）", move(landLoop, judgeHead, false), []string{landLoop, judgeHead}},
		{"W5", "落地挪到换歌分支之前", move(landLoop, reopenHead, false), []string{landLoop, reopenHead}},
		{"W5", "落地挪到读取者结果之后", move(landLoop, clockHead, false), []string{landLoop, clockHead}},
		{"W5", "认领分支里阻塞到末条落地（V1 的另一种写法）", replace(claimEnd, claimEnd+syncLanding), []string{claimEnd}},
		{"W5", "补取块里阻塞到末条落地", replace(fillEnd, fillEnd+syncLanding), []string{fillEnd}},
		{"W5", "落地取落地拍的 meta（V18 的调用处写法）", replace(landCall,
			"\t\t\to := jobs.origin\n\t\t\to.name, o.singer, o.durMs = meta.Name, meta.Singer, meta.DurationMs\n\t\t\tlandFetch(m, o)\n"),
			[]string{landCall}},
		{"W5", "每拍只落地一条", replace(landFor, "\t\tif m, ok := jobs.next(); ok {\n"), []string{landFor}},

		{"W6", "补取块里多一次 loadOpen.step", replace(fillEnd, fillEnd+"\t\t\t\t\tloadOpen.step(mem.Offsets().PlayState, meta.PlayState, meta.PlayStateOK, time.Now())\n"),
			[]string{fillEnd}},

		// V8 写在 if m.err != nil { return } 之前：写进该 if 的本体时它不再只有 return，取词成功一支的锚点找不到，本门禁与
		// assocwiring、backfillname 的门禁都报「门禁失效」（同样是红，见 TestRunSessionFetchWiring 的变异自证记录）。
		{"W7", "取词失败落地即开窗（V8）", both(
			replace(lyricFailIf, "\t\tif m.err != nil && !o.fill {\n\t\t\tretryCount = 0\n\t\t\tbackfill.arm(time.Now())\n\t\t}\n"+lyricFailIf),
			replace(landArmCond, "if false {")), []string{lyricFailIf, landArmCond}},
		{"W7", "编号就绪的认领拍也开窗", replace(claimEnd, claimEnd+"\t\t\t\tbackfill.arm(time.Now())\n"), []string{claimEnd}},
		{"W7", "判恢复时不重开窗口", replace(resumeArm, "\t\t\t\t_ = sampleTime\n"), []string{resumeArm}},
		{"W7", "封面结果不看取词成败都开窗", replace(landArmCond, "if !o.fill {"), []string{landArmCond}},

		{"W8", "取词成功不推进下载代次（V11）", replace(landBump, landBind), []string{landBump}},
		{"W8", "推进后不重新绑定 RUM（V21）", replace(landBump, landGen), []string{landBump}},
		{"W8", "只在名字变化时推进（V22）", both(replace(landBump, landBind), replace(sendIf, sendIf+"\t\t\tcoverGen = p.NewSongGen()\n")),
			[]string{landBump, sendIf}},
		{"W8", "补取发起时另推进一次", replace(fillEnd, fillEnd+"\t\t\t\t\tcoverGen = p.NewSongGen()\n"), []string{fillEnd}},

		{"W9", "地址为空、此前无地址仍按随后有下载绑定（V14）", replace(coverBind, "rumSess.bindCoverGen(assocKey.gen, coverGen, true)"),
			[]string{coverBind}},
		{"W9", "地址为空不以已有地址重下（V23）", replace(fallbackIf, "\t\t\t_ = currentCoverURL\n"), []string{fallbackIf}},
		{"W9", "下载挪到详情交接之前", move(startCover, applyIf, false), []string{startCover, applyIf}},
		{"W9", "noteDetail 挪到详情写入之前", move(noteLine, applyIf, false), []string{noteLine, applyIf}},
		{"W9", "补取尝试不经 exhaustDetail", replace(exhaustIf, strings.Replace(exhaustIf, "if o.fill {", "if false {", 1)), []string{exhaustIf}},
		{"W9", "下载改用歌曲代次", replace("p.startCover(realQQCoverOps, coverGen,", "p.startCover(realQQCoverOps, assocKey.gen,"),
			[]string{"p.startCover(realQQCoverOps, coverGen,"}},
		{"W9", "取词成功一支另起一次下载", replace(setRaw, "\t\tp.startCover(realQQCoverOps, coverGen, currentCoverURL, currentName, currentSinger, currentTitle)\n"+setRaw),
			[]string{setRaw}},

		{"W10", "取词成功一律重发（V9）", replace(showIf, strings.Replace(showIf, " {", " || true {", 1)), []string{showIf}},
		{"W10", "名字不变也补发（V10）", replace(sendIf, "\t\tif send || true {\n"), []string{sendIf}},
		{"W10", "名字补发挪出 if send", replace(sendEmit,
			"\t\t_ = send\n\t\tp.Emit(player.EventSongInfoUpdate, &player.SongInfo{Name: name, Singer: singer, Title: currentTitle})\n"), []string{sendEmit}},
		{"W10", "showLyrics 挪出 shouldShowLanded", replace(showCallEnd, "\t\t}\n\t\tshowLyrics(shown, float32(anchorProgressMs)/1000.0, anchorTime)\n"),
			[]string{showCallEnd}},
		{"W10", "落地直接发 all_lyrics", replace(showIfLine, "\t\tp.Emit(player.EventAllLyrics, &player.AllLyricsData{Title: currentTitle})\n"+showIfLine),
			[]string{showIfLine}},
		{"W10", "落地直接调 emitNoLyrics", replace(showIfLine, "\t\tp.emitNoLyrics(currentTitle, currentDurationSec, 0, 0, lyricSt.hint())\n"+showIfLine),
			[]string{showIfLine}},

		{"W11", "名字取落地拍的 meta（V18）", replace(landed, strings.Replace(landed, "o.name, o.singer", "meta.Name, meta.Singer", 1)), []string{landed}},
		{"W11", "时长取落地拍的 meta", replace(durLine, "currentDurationSec = float32(meta.DurationMs) / 1000.0"), []string{durLine}},

		{"W12", "认领拍不置 lyricsPending", replace(pendingLine, ""), []string{pendingLine}},
		{"W12", "lyricsPending 只在编号就绪一支置真", move(pendingLine, claimCookie, false), []string{pendingLine, claimCookie}},

		{"W13", "编号就绪的认领拍也 refresh（V20）", replace(claimCookie, noIDsRefresh+claimCookie), []string{claimCookie}},
		{"W13", "refresh 挪到编号分流之前", move(noIDsRefresh, idsIfLine, false), []string{noIDsRefresh, idsIfLine}},
	}
	covered := map[string]bool{}
	for _, c := range cases {
		covered[c.w] = true
		t.Run(c.w+" "+c.name, func(t *testing.T) {
			for _, n := range c.needles {
				if !strings.Contains(src, n) {
					t.Fatalf("qqmusic.go 里找不到改写依赖的原文 %q —— 本条自测失效", n)
				}
			}
			mutated := c.mutate(src)
			if mutated == src {
				t.Fatalf("改写没有生效 —— 本条自测失效")
			}
			probs := fetchWiringProblems(mutated)
			if !slices.ContainsFunc(probs, func(p string) bool { return strings.HasPrefix(p, c.w+"：") }) {
				t.Fatalf("门禁没有以 %s 报出这处改写，实得：\n  %s", c.w, strings.Join(probs, "\n  "))
			}
		})
	}
	for i := 1; i <= 13; i++ {
		if w := fmt.Sprintf("W%d", i); !covered[w] {
			t.Errorf("%s 没有自测改写", w)
		}
	}
}
