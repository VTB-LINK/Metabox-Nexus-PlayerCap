package qqmusic

// 本文件守 runSession 接入歌词关联（#218，设计 §6.8）的接线形状。会话级行为由 sessionreplay_test.go 的夹具在真 runSession 上
// 跑（#220 起），歌词状态机的逻辑由 lyricstate*_test.go 覆盖，取结果的 takeResult 由 assoctakeresult_test.go 覆盖；这里以源码
// 扫描查接线，只查形状，不替代读代码。末尾的用例以改写过的源码自证扫描拦得住各处变异。

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"strings"
	"testing"
)

// recordReaders 是直接读 QQ 内存里当前歌曲记录的函数（songrecord.go 与读取者，设计 §6.4 第 4 步）：只在读取者 goroutine 里
// 调用，runSession 全函数都不得直接调用（会话只经 newRecordSource 复制只读句柄交给读取者）。
var recordReaders = []string{"scanRecord", "readSongPrefix", "readNarrowField", "readURLChain", "procMemSource", "scanCurrentRecord", "readRecord",
	"VirtualQueryEx", "ReadProcessMemory"}

// fillQueries 是读取者补全编号的兜底查询（设计 §6.4 第 2 步「兜底」）：只在读取者 goroutine 里调用，runSession 全函数都不得直接
// 调用（会话只交出封面请求带回的详情结果）。
var fillQueries = []string{"fetchSongMidByID", "fetchSongIDByMid"}

// assocForbidden 是轮询线程上取结果、换词的路径里不得调用的函数：联网、读文件、扫内存、读当前歌曲记录、编号兜底查询与 Restart
// Manager 查询（设计 §6.10）。
var assocForbidden = append(append([]string{"fetchLRC", "fetchCoverURL", "fetchLRCFn", "fetchCoverURLFn", "runBackfillCover", "startCover", "readShared",
	"FindSongMid", "FindCookie", "ReadAllMetadata", "Holders", "FetchCoverBase64"}, recordReaders...), fillQueries...)

// assocWiringProblems 检查 src（qqmusic.go 的源码）里歌词关联的接线，返回发现的问题：
//   - 会话开始以可取消的 context 启动读取者，defer cancel() 紧跟在建 context 之后、启动之前，所有退出路径都取消；
//   - runSession 里没有阻塞的接收：每个 select 都带 default，<- 只出现在 select 的 case 上；结果通道只经 takeResult 取，
//     takeResult 是一个带 default 的 select，不循环；
//   - 轮询休眠：sleepOrStop 使用 time.NewTimer 并在 <-p.StopCh 分支调用 t.Stop()（不用 time.After）；轮询循环顶部经
//     if p.sleepOrStop(lyricSt.pollSleep(pollInterval, time.Now())) { return } 等待，runSession 内不直接调 time.Sleep（#248）；
//   - 换歌分支：直属语句依次为 prevLocal := lyricSt.localPath()（上一首采纳的本地文件）、以本拍的 loadUsable 求改名证据
//     renamed := loadOpen.claim(loadUsable, mem.Offsets().PlayState, pollInterval)、logRenameEvidence(prevLocal, renamed)、
//     assocKey = songKey{…}（gen 加一，excludeLocal 只经 excludeFor(prevLocal, renamed) 交出）、
//     lyricSt.reset(assocKey.gen, reader.LocalCheckPossible(), sampleTime.Add(localDecideWindow))，
//     loadOpen.claim、lyricSt.localPath 与 lyricSt.reset 在 runSession 里各恰一处；次序为 取上一首的本地路径 → reset → Submit →
//     发起认领尝试（jobs.start）；分支内不取词、不取封面、不存在线原始行、不取读取者结果（#220 设计 §6.4）；lyricSt.setTitle 全函数
//     恰一处，是换歌分支的直属语句，在 reset 之后、编号分流之前；lyricSt.refresh 在换歌分支里恰一处、在编号缺位（不发起认领尝试）
//     的一支，登记「无」已给出；只发一条空的 all_lyrics、不调 emitNoLyrics；发歌词之前置 isPaused = false 与 lastLineIdx = -1
//     （换歌时不在暂停中，不必再冻结）；runSession 里不再有 pendingCover；
//   - 改名证据的窗口与载入段的记录（#218 第 5 版，设计 §6.8「改名证据」）：loadOpen 只由 runSession 函数体直属的
//     loadOpen := newLoadEdge(pollInterval) 建出一次，在 pollInterval := EffectivePollInterval(p.pollMs) 之后、轮询循环之前，
//     别处不给它赋值，没有 loadEdge{…} 复合字面量与类型为 loadEdge 的 var；轮询循环体里紧跟 meta, err := mem.ReadAllMetadata()
//     的 if err != nil 依次为 loadOpen.missed()、if lastName != "" && lyricSt.undecided() { drainAssoc(time.Now()) } 与 continue
//     三句（#248：读失败跳过尾部时仍解除未决态），loadOpen.missed 全函数恰一处；loadOpen.step 恰一处（拍首），传 sampleTime；
//   - 补取块：编号由缺到有时保持 gen 与 reopen 不变、不调用 lyricSt.reset，原地更新 assocKey.songID, assocKey.songMid = sid, smid、
//     清零 assocKey.detail = songDetail{} 并在发起补取尝试（jobs.start）之前 reader.Submit(assocKey)（#248）；放弃时的超时日志在
//     来源为本地文件时走 log.Detail；
//   - 取词结果落地（landFetch，#220 设计 §6.5）：取词成功一支依次 setOnlineTitle → setOnlineRaw → refresh → takeResult 及
//     else if lyricSt.expireWait(time.Now(), …)，显示的那份不变时 if !changed { shown = currentLyrics }，以
//     shouldShowLanded(changed, len(currentLyrics) == 0, durChanged) 为条件经 showLyrics 按锚点发出；lyricsPending 的赋值为
//     换歌分支直属的置真一处，case backfillGiveUp 与 landFetch 取词成功一支各置假一处；
//   - 详情结果的交接（设计 §6.4 第 2 步「交接」）：runSession 里不调用 fetchLRC、fetchCoverURL；详情结果只在 landFetch 的封面
//     结果一支交接，依次 if k, ok := applyDetail(assocKey, o.sid, o.smid, m.det); ok { assocKey = k; reader.Submit(assocKey) }、
//     if o.fill { 以 exhaustDetail(assocKey) 为条件的同形 if }（补取尝试所查编号衔接不上时不滞留尚无）、
//     noteDetail(o.sid, o.smid, m.det)；补取的 case backfillGiveUp 与 case backfillHold 各有 exhaustDetail 的同形 if；补取块
//     编号由缺到有时 assocKey.detail 清为尚无；reader.Submit 恰 7 处（换歌分支、补取块编号由缺到有、reopenSong，加详情结果的
//     四处写入）；runSession 全函数不调用 fillQueries；
//   - drainAssoc 与每拍：showLyrics 之后、轮询循环之前定义 drainAssoc := func(now time.Time)，内部经 takeResult 取一条，!changed 时
//     经 lyricSt.expireWait(now, assocKey.hasIDs(), offsetSec) 检查首轮本地认定是否满 localDecideWindow（#248），共享该闭包唯一一处
//     showLyrics 以锚点发出；每拍在暂停检测（if v.pause，#172）之后、行匹配之前，已认领时调用 drainAssoc(time.Now())；
//   - showLyrics：先以 4 参 lyricsUndecided(lines, lyricsPending, lyricSt.source(), lyricSt.undecided()) 判没有结论，显示本就为
//     空即返回；再 lastLineIdx = -1，位置取 LivePosition(…, !isPaused, …)，行为空且有结论走 emitNoLyrics，否则 all_lyrics；
//     之后已判暂停时在同一位置 pos 补发 playback_pause，入队与否记进 repausePending；
//   - 补发暂停：emitFrozenPause 用 TryEmit；入队失败时暂停检测之后每拍按 repausePos 再试；每处 isPaused = false 之后紧跟
//     repausePending = false；repausePending、repausePos 另只在暂停中跳转的补发处（#222）与时长补发 resendDuration（#277）里赋值；
//   - 发 all_lyrics 的只有换歌分支（一处）、showLyrics（两处）与时长补发 resendDuration（两处，#277），showLyrics 只在 landFetch
//     与 drainAssoc 各调一次；takeResult 只在 landFetch 与 drainAssoc 里各调一次；
//   - takeResult、showLyrics、drainAssoc 与每拍的那一块不调用 assocForbidden 里的函数，runSession 全函数不调用 recordReaders 里的函数；
//   - 同一首重开（设计 §6.8「重开」、#245 增补设计 §3.3）：reopenG 在 runSession 顶层、reopenSong 之前以 var reopenG reopenGuard
//     声明一次且循环体内不遮蔽；reopen 加一只在 reopenSong(byLoading bool, progressMs uint32) 闭包里，闭包依次
//     reopenG.noteReopen(progressMs)、assocKey.reopen++、lyricSt.reopened(assocKey.reopen)、reader.Submit(assocKey)，不 reset、
//     不碰 assocKey.gen；reopenSong 恰四处调用（拍首 R1、拍首 pendingFallback 兑现、变化分支 R2、暂停恢复 R3），每拍由循环体顶层的
//     reopenedThisTick := false 保证至多写入一次（恰 5 处赋值）；loadUsable 恰赋值一次；R1 以
//     reopenG.shouldReopenByLoading(loadUsable, edge, meta.Name, lastName, assocKey.hasIDs()) && !reopenedThisTick 判定（先调
//     shouldReopenByLoading 防止短路漏掉边沿观测），以 sampleTime 调 loadOpen.step；拍首紧跟 else if !reopenedThisTick &&
//     reopenG.shouldReopenByFallback(false, meta.Name, lastName, assocKey.hasIDs()) 兑现占位串挂起兜底；R2 在变化分支
//     if seekDetected 里，移除 !loadUsable 封锁，经 reopenG.shouldReopenByFallback(released && meta.ProgressMs < lastMemProgress,
//     meta.Name, lastName, assocKey.hasIDs()) && !reopenedThisTick 判定；R3 在 if v.resume 里，经
//     reopenG.shouldReopenByFallback(anchorProgressMs < switchStartBandMs, meta.Name, lastName, assocKey.hasIDs()) &&
//     !reopenedThisTick 判定；reopenG.reset() 全函数恰一处、在换歌分支里；reopenG.onPause() 全函数恰一处且在 if v.pause 体里
//     （不在 v.pausedSeek 或 hold.step）；reopenG.stepProgress(meta.ProgressMs, held, loadOpen.loading) 全函数恰一处且在循环体顶层、
//     暂停与恢复判定块之后；loadEdge.step 与 judgeTick 都经 classify 分类；换歌分支新建的 songKey 不带 reopen。
func assocWiringProblems(src string) []string {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "qqmusic.go", src, 0)
	if err != nil {
		return []string{"解析失败: " + err.Error()}
	}
	var run, take, frozen, sleepFn, loadStep, judgeFn *ast.FuncDecl
	hasDeadByLoading := false
	for _, d := range f.Decls {
		if fd, ok := d.(*ast.FuncDecl); ok {
			switch {
			case fd.Recv != nil && fd.Name.Name == "runSession":
				run = fd
			case fd.Recv != nil && fd.Name.Name == "emitFrozenPause":
				frozen = fd
			case fd.Recv != nil && fd.Name.Name == "sleepOrStop":
				sleepFn = fd
			case fd.Recv != nil && fd.Name.Name == "step" && types.ExprString(fd.Recv.List[0].Type) == "*loadEdge":
				loadStep = fd
			case fd.Recv == nil && fd.Name.Name == "takeResult":
				take = fd
			case fd.Recv == nil && fd.Name.Name == "judgeTick":
				judgeFn = fd
			case fd.Recv == nil && fd.Name.Name == "reopenByLoading":
				hasDeadByLoading = true
			}
		}
	}
	if run == nil || take == nil {
		return []string{"没找到 runSession 或 takeResult —— 门禁失效"}
	}

	var probs []string
	bad := func(format string, a ...any) { probs = append(probs, fmt.Sprintf(format, a...)) }
	if hasDeadByLoading {
		bad("qqmusic.go 不应残留旧函数 reopenByLoading（#245 已由 reopenGuard.shouldReopenByLoading 取代）")
	}
	str := types.ExprString
	// named 返回 n 里（含函数字面量）调用 name 的调用，按源码次序。name 带点（如 lyricSt.reset）时连接收者一起比，
	// 否则只比名字、不论接收者。
	named := func(n ast.Node, name string) []*ast.CallExpr {
		var out []*ast.CallExpr
		ast.Inspect(n, func(x ast.Node) bool {
			if c, ok := x.(*ast.CallExpr); ok {
				switch fun := c.Fun.(type) {
				case *ast.SelectorExpr:
					if fun.Sel.Name == name || str(fun) == name {
						out = append(out, c)
					}
				case *ast.Ident:
					if fun.Name == name {
						out = append(out, c)
					}
				}
			}
			return true
		})
		return out
	}
	first := func(n ast.Node, name string) token.Pos {
		if cs := named(n, name); len(cs) > 0 {
			return cs[0].Pos()
		}
		return token.NoPos
	}
	// ordered 报告 n 里各调用的首次出现都存在且按 names 的次序。
	ordered := func(n ast.Node, names ...string) bool {
		prev := token.NoPos
		for _, name := range names {
			p := first(n, name)
			if p == token.NoPos || p < prev {
				return false
			}
			prev = p
		}
		return true
	}
	// assigns 返回 n 里形如 lhs = rhs（单值，= 或 :=）的语句。
	assigns := func(n ast.Node, lhs, rhs string) []*ast.AssignStmt {
		var out []*ast.AssignStmt
		ast.Inspect(n, func(x ast.Node) bool {
			if a, ok := x.(*ast.AssignStmt); ok && len(a.Lhs) == 1 && len(a.Rhs) == 1 && str(a.Lhs[0]) == lhs &&
				(rhs == "" || str(a.Rhs[0]) == rhs) {
				out = append(out, a)
			}
			return true
		})
		return out
	}
	// field 返回 e（T{…} 或 &T{…}）里键为 key 的值；没有为空。
	field := func(e ast.Expr, key string) string {
		if u, ok := e.(*ast.UnaryExpr); ok {
			e = u.X
		}
		if cl, ok := e.(*ast.CompositeLit); ok {
			for _, el := range cl.Elts {
				if kv, ok := el.(*ast.KeyValueExpr); ok && str(kv.Key) == key {
					return str(kv.Value)
				}
			}
		}
		return ""
	}
	// stmt 把单个表达式语句、自增自减或单值赋值写成源码形式；其余为空。
	stmt := func(s ast.Stmt) string {
		switch s := s.(type) {
		case *ast.ExprStmt:
			return str(s.X)
		case *ast.IncDecStmt:
			return str(s.X) + s.Tok.String()
		case *ast.AssignStmt:
			if len(s.Lhs) == 1 && len(s.Rhs) == 1 {
				return str(s.Lhs[0]) + " " + s.Tok.String() + " " + str(s.Rhs[0])
			}
		}
		return ""
	}
	// ifWithCond 返回 n 里条件为 cond 的第一个 if。
	ifWithCond := func(n ast.Node, cond string) *ast.IfStmt {
		var out *ast.IfStmt
		ast.Inspect(n, func(x ast.Node) bool {
			if s, ok := x.(*ast.IfStmt); ok && out == nil && str(s.Cond) == cond {
				out = s
			}
			return out == nil
		})
		return out
	}
	// lyricEmits 返回 n 里发歌词的调用：emitNoLyrics 与 Emit(player.EventAllLyrics, …)、TryEmit(player.EventAllLyrics, …)（时长补发
	// 据入队结果清待发，#277）。
	lyricEmits := func(n ast.Node) []*ast.CallExpr {
		out := named(n, "emitNoLyrics")
		for _, c := range append(named(n, "Emit"), named(n, "TryEmit")...) {
			if len(c.Args) > 0 && str(c.Args[0]) == "player.EventAllLyrics" {
				out = append(out, c)
			}
		}
		return out
	}
	noForbidden := func(where string, n ast.Node) {
		for _, name := range assocForbidden {
			if len(named(n, name)) > 0 {
				bad("%s里调用了 %s（轮询线程上取结果、换词不得联网、读文件或查 Restart Manager）", where, name)
			}
		}
	}
	// within 报告 n 是否在 b 的范围里。
	within := func(n, b ast.Node) bool { return n.Pos() >= b.Pos() && n.End() <= b.End() }

	// ---- 会话开始：启动读取者与取消 ----
	body := run.Body.List
	loopIdx, ctxIdx, showIdx, drainFnIdx := -1, -1, -1, -1
	var show, drainFn, land *ast.FuncLit
	for i, s := range body {
		switch s := s.(type) {
		case *ast.ForStmt:
			if s.Cond == nil {
				loopIdx = i
			}
		case *ast.AssignStmt:
			if len(s.Rhs) == 1 && len(s.Lhs) == 2 && str(s.Lhs[0]) == "ctx" && str(s.Lhs[1]) == "cancel" &&
				strings.HasPrefix(str(s.Rhs[0]), "context.WithCancel(") {
				ctxIdx = i
			}
			if fl, ok := s.Rhs[0].(*ast.FuncLit); ok && len(s.Lhs) == 1 {
				switch str(s.Lhs[0]) {
				case "showLyrics":
					showIdx, show = i, fl
				case "drainAssoc":
					drainFnIdx, drainFn = i, fl
				case "landFetch":
					land = fl
				}
			}
		}
	}
	if loopIdx < 0 || show == nil || land == nil || drainFn == nil {
		return append(probs, "没找到 runSession 的轮询循环、showLyrics、drainAssoc 或 landFetch —— 门禁失效")
	}
	landCover, landOK := landBranches(land)
	if landCover == nil || landOK == nil {
		return append(probs, "没找到 landFetch 的封面结果一支（if m.cover { … }）或取词成功一支（if m.err != nil { return } 之后） —— 门禁失效")
	}
	loop := body[loopIdx].(*ast.ForStmt)
	// ---- sleepOrStop 与轮询顶部休眠（#248）----
	if sleepFn == nil {
		bad("没找到 (*QQMusicPlayer).sleepOrStop —— 门禁失效")
	} else {
		if len(named(sleepFn, "time.After")) > 0 {
			bad("sleepOrStop 不得使用 time.After（Stop 打断时 timer 残留），须用 time.NewTimer 并在 <-p.StopCh 支调用 t.Stop()")
		}
		if len(named(sleepFn, "time.NewTimer")) != 1 {
			bad("sleepOrStop 应恰调用一次 time.NewTimer，实得 %d", len(named(sleepFn, "time.NewTimer")))
		}
		stopCalledInStopCase := false
		ast.Inspect(sleepFn, func(x ast.Node) bool {
			if cc, ok := x.(*ast.CommClause); ok {
				if es, ok := cc.Comm.(*ast.ExprStmt); ok && str(es.X) == "<-p.StopCh" {
					stopCalledInStopCase = len(named(cc, "Stop")) >= 1
				}
			}
			return true
		})
		if !stopCalledInStopCase {
			bad("sleepOrStop 的 case <-p.StopCh 分支应调用 t.Stop() 释放定时器")
		}
	}
	const pollSleepCond = "p.sleepOrStop(lyricSt.pollSleep(pollInterval, time.Now()))"
	sleepIdx, readMetaIdx := -1, -1
	for i, s := range loop.Body.List {
		switch s := s.(type) {
		case *ast.IfStmt:
			if s.Init == nil && s.Else == nil && str(s.Cond) == pollSleepCond && len(s.Body.List) == 1 {
				if ret, ok := s.Body.List[0].(*ast.ReturnStmt); ok && len(ret.Results) == 0 {
					sleepIdx = i
				}
			}
		case *ast.AssignStmt:
			if len(s.Lhs) == 2 && len(s.Rhs) == 1 && str(s.Lhs[0])+", "+str(s.Lhs[1]) == "meta, err" && str(s.Rhs[0]) == "mem.ReadAllMetadata()" {
				readMetaIdx = i
			}
		}
	}
	if sleepIdx < 0 || readMetaIdx < 0 || !(sleepIdx < readMetaIdx) || len(named(run, "time.Sleep")) != 0 || len(named(run, "lyricSt.pollSleep")) != 1 {
		bad("轮询循环顶部（ReadAllMetadata 之前）应经 if %s { return } 等待，且 runSession 内不直接调用 time.Sleep（实得 sleepIdx=%d、readMetaIdx=%d、time.Sleep=%d、pollSleep=%d）",
			pollSleepCond, sleepIdx, readMetaIdx, len(named(run, "time.Sleep")), len(named(run, "lyricSt.pollSleep")))
	}
	switch {
	case ctxIdx < 0 || ctxIdx+2 >= loopIdx:
		bad("会话开始应先 ctx, cancel := context.WithCancel(…)，再 defer cancel()、启动读取者，都在轮询循环之前")
	default:
		if d, ok := body[ctxIdx+1].(*ast.DeferStmt); !ok || str(d.Call) != "cancel()" {
			bad("defer cancel() 应紧跟在建 context 之后")
		}
		if a, ok := body[ctxIdx+2].(*ast.AssignStmt); !ok || len(a.Rhs) != 1 ||
			str(a.Rhs[0]) != "startAssocReader(ctx, defaultAssocDeps(mem.pid, mem.Version(), newRecordSource(mem)))" {
			bad("defer cancel() 之后应紧跟 startAssocReader(ctx, defaultAssocDeps(mem.pid, mem.Version(), newRecordSource(mem)))")
		}
	}
	if n := len(named(f, "startAssocReader")); n != 1 {
		bad("qqmusic.go 里 startAssocReader 应恰调一次，实得 %d", n)
	}

	// ---- runSession 里没有阻塞的接收 ----
	caseRecv := map[*ast.UnaryExpr]bool{}
	ast.Inspect(run, func(x ast.Node) bool {
		s, ok := x.(*ast.SelectStmt)
		if !ok {
			return true
		}
		hasDefault := false
		for _, c := range s.Body.List {
			cc := c.(*ast.CommClause)
			switch comm := cc.Comm.(type) {
			case nil:
				hasDefault = true
			case *ast.ExprStmt:
				if u, ok := comm.X.(*ast.UnaryExpr); ok {
					caseRecv[u] = true
				}
			case *ast.AssignStmt:
				if u, ok := comm.Rhs[0].(*ast.UnaryExpr); ok {
					caseRecv[u] = true
				}
			}
		}
		if !hasDefault {
			bad("runSession 里有不带 default 的 select（%s）：轮询线程不得阻塞", fset.Position(s.Pos()))
		}
		return true
	})
	ast.Inspect(run, func(x ast.Node) bool {
		if u, ok := x.(*ast.UnaryExpr); ok && u.Op == token.ARROW && !caseRecv[u] {
			bad("runSession 里有不在 select 的 case 上的接收 %s：轮询线程不得阻塞", str(u))
		}
		return true
	})
	takes := named(run, "takeResult")
	if len(takes) != 2 || len(named(run, "Results")) != 2 || len(named(land, "takeResult")) != 1 || len(named(drainFn, "takeResult")) != 1 {
		bad("结果通道应只经 takeResult 取，取词结果落地（landFetch）与每拍（drainAssoc）各一次；实得 takeResult %d 处、Results %d 处",
			len(takes), len(named(run, "Results")))
	}
	for _, c := range takes {
		if len(c.Args) != 4 || str(c.Args[0]) != "&lyricSt" || str(c.Args[1]) != "reader.Results()" ||
			str(c.Args[2]) != "assocKey.hasIDs()" || str(c.Args[3]) != "offsetSec" {
			bad("takeResult 的实参应为 (&lyricSt, reader.Results(), assocKey.hasIDs(), offsetSec)，实得 %s", str(c))
		}
	}

	// ---- takeResult：一个带 default 的 select，不循环 ----
	var sel []*ast.SelectStmt
	ast.Inspect(take, func(x ast.Node) bool {
		switch x := x.(type) {
		case *ast.SelectStmt:
			sel = append(sel, x)
		case *ast.ForStmt, *ast.RangeStmt:
			bad("takeResult 里不得有循环：每次至多取一条")
		}
		return true
	})
	if len(sel) != 1 {
		bad("takeResult 里应恰有一个 select，实得 %d", len(sel))
	} else {
		recv, dflt := false, false
		for _, c := range sel[0].Body.List {
			cc := c.(*ast.CommClause)
			if cc.Comm == nil {
				dflt = true
				continue
			}
			if a, ok := cc.Comm.(*ast.AssignStmt); ok && str(a.Rhs[0]) == "<-results" {
				recv = true
				if len(named(cc, "st.apply")) != 1 {
					bad("takeResult 收到结果后应交给 apply 一次")
				}
			}
		}
		if !recv || !dflt {
			bad("takeResult 的 select 应为 case res := <-results 与 default 两支（收到 %v，default %v）", recv, dflt)
		}
	}
	noForbidden("takeResult ", take)

	// ---- 换歌分支 ----
	var sw, fill, tick, readErrIf *ast.IfStmt
	if readMetaIdx >= 0 && readMetaIdx+1 < len(loop.Body.List) {
		if ifs, ok := loop.Body.List[readMetaIdx+1].(*ast.IfStmt); ok && str(ifs.Cond) == "err != nil" {
			readErrIf = ifs
		}
	}
	pauseIdx, progIdx, tickIdx := -1, -1, -1
	for i, s := range loop.Body.List {
		switch s := s.(type) {
		case *ast.IfStmt:
			cond := str(s.Cond)
			switch {
			case sw == nil && len(named(s, "progressCarriedOver")) > 0:
				sw = s
			case fill == nil && strings.Contains(cond, "lyricsPending"):
				fill = s
			case cond == "v.pause":
				pauseIdx = i
			case s != readErrIf && len(named(s, "drainAssoc")) > 0:
				tick, tickIdx = s, i
			}
		case *ast.AssignStmt:
			if len(s.Lhs) == 1 && str(s.Lhs[0]) == "progressSec" {
				progIdx = i
			}
		}
	}
	if sw == nil || fill == nil || tick == nil || pauseIdx < 0 || progIdx < 0 {
		return append(probs, "没找到换歌分支、补取块、每拍取结果的那一块、暂停检测或 progressSec —— 门禁失效")
	}
	for _, name := range []string{"lyricSt.reset", "jobs.start"} {
		if n := len(named(sw, name)); n != 1 {
			bad("换歌分支里 %s 应恰调一次，实得 %d", name, n)
		}
	}
	// 取词与取封面在尝试的 goroutine 里，在线原始行与读取者结果在落地点应用（#220 设计 §6.4）。
	for _, name := range []string{"fetchLRC", "fetchCoverURL", "fetchLRCFn", "fetchCoverURLFn", "lyricSt.setOnlineRaw", "takeResult", "lyricSt.expireWait"} {
		if n := len(named(sw, name)); n != 0 {
			bad("换歌分支里不应调用 %s（取词、取封面与结果的应用都不在认领拍，#220 设计 §6.4），实得 %d 处", name, n)
		}
	}
	if n := len(named(sw, "reader.Submit")); n != 1 {
		bad("换歌分支里 reader.Submit 应恰一处（写入当前歌曲；详情结果随封面结果落地写入），实得 %d", n)
	}
	if !ordered(sw, "lyricSt.localPath", "lyricSt.reset", "reader.Submit", "jobs.start") {
		bad("换歌分支的次序应为 取上一首的本地路径 → reset → Submit → 发起认领尝试（jobs.start）")
	}
	// 编号分流：换歌分支直属的、含 jobs.start 的 if。refresh 只在不发起认领尝试（编号缺位）的一支：编号就绪时调它会在在线原始行
	// 还空时按「在线 0 行」折算，读取者可能认出本地条目时即进 #248 的未决态（#220 设计 §6.4 第 4 步）。
	var split *ast.IfStmt
	for _, s := range sw.Body.List {
		if ifs, ok := s.(*ast.IfStmt); ok && len(named(ifs, "jobs.start")) > 0 {
			split = ifs
		}
	}
	noIDs := false
	if split != nil && len(named(sw, "lyricSt.refresh")) == 1 {
		ast.Inspect(split, func(x ast.Node) bool {
			if b, ok := x.(*ast.BlockStmt); ok && len(named(b, "jobs.start")) == 0 {
				for _, st := range b.List {
					noIDs = noIDs || stmt(st) == "lyricSt.refresh(assocKey.hasIDs(), offsetSec)"
				}
			}
			return true
		})
	}
	if !noIDs {
		bad("换歌分支里 lyricSt.refresh(assocKey.hasIDs(), offsetSec) 应恰一处、在编号分流里不发起认领尝试（编号缺位）的一支，登记「无」已给出，" +
			"免得读取者随后的「无」多发 index:-1；编号就绪时不调（#220 设计 §6.4 第 4 步）")
	}
	setTitlesAll, setTitlesSw := named(run, "lyricSt.setTitle"), named(sw, "lyricSt.setTitle")
	titleDirect := false
	for _, s := range sw.Body.List {
		titleDirect = titleDirect || stmt(s) == `lyricSt.setTitle(meta.Name + " - " + meta.Singer)`
	}
	if len(setTitlesAll) != 1 || len(setTitlesSw) != 1 || !titleDirect || split == nil ||
		setTitlesSw[0].Pos() < first(sw, "lyricSt.reset") || setTitlesSw[0].Pos() > split.Pos() {
		bad("runSession 里 lyricSt.setTitle 应恰一处：换歌分支的直属语句 lyricSt.setTitle(meta.Name + \" - \" + meta.Singer)，在 reset 之后、"+
			"编号分流之前（#231 B4，补取与落地沿用认领标题），实得全函数 %d 处、换歌分支 %d 处", len(setTitlesAll), len(setTitlesSw))
	}
	keyOK := false
	for _, a := range assigns(sw, "assocKey", "") {
		if cl, ok := a.Rhs[0].(*ast.CompositeLit); ok && str(cl.Type) == "songKey" {
			keyOK = field(cl, "gen") == "assocKey.gen + 1" && field(cl, "excludeLocal") == "excludeFor(prevLocal, renamed)" &&
				(field(cl, "reopen") == "" || field(cl, "reopen") == "0")
		}
	}
	if !keyOK {
		bad("换歌分支应写 assocKey = songKey{gen: assocKey.gen + 1, …, excludeLocal: excludeFor(prevLocal, renamed), …}，不带 reopen（gen 加一时 reopen 归零）")
	}
	excludes := 0 // runSession 里名为 excludeLocal 的标识符：只许是上面那个字面量的键
	ast.Inspect(run, func(x ast.Node) bool {
		if id, ok := x.(*ast.Ident); ok && id.Name == "excludeLocal" {
			excludes++
		}
		return true
	})
	if excludes != 1 {
		bad("runSession 里 excludeLocal 应只出现在换歌分支的 songKey 字面量里（只经 excludeFor 交出，补取块与重开不改它），实得 %d 处", excludes)
	}
	// 改名证据（#218 第 5 版，设计 §6.8「改名证据」）与首轮本地认定未决窗（#248）：换歌分支的直属语句依次取上一首的
	// 本地文件、求证据、打 Detail、写入、reset（带 LocalCheckPossible 与 sampleTime.Add(localDecideWindow)）。
	const (
		claimStmt = "renamed := loadOpen.claim(loadUsable, mem.Offsets().PlayState, pollInterval)"
		resetStmt = "lyricSt.reset(assocKey.gen, reader.LocalCheckPossible(), sampleTime.Add(localDecideWindow))"
	)
	claimSeq := []string{"prevLocal := lyricSt.localPath()", claimStmt, "logRenameEvidence(prevLocal, renamed)", "assocKey = songKey{",
		resetStmt}
	claimOK := false
	for i := 0; i+len(claimSeq) <= len(sw.Body.List); i++ {
		ok := true
		for j, want := range claimSeq {
			got := stmt(sw.Body.List[i+j])
			ok = ok && (got == want || strings.HasSuffix(want, "{") && strings.HasPrefix(got, want))
		}
		claimOK = claimOK || ok
	}
	if !claimOK || len(named(run, "loadOpen.claim")) != 1 || len(named(sw, "loadOpen.claim")) != 1 ||
		len(named(run, "lyricSt.localPath")) != 1 || len(named(sw, "lyricSt.localPath")) != 1 ||
		len(named(run, "lyricSt.reset")) != 1 {
		bad("换歌分支的直属语句应依次为 prevLocal := lyricSt.localPath()、%s、logRenameEvidence(prevLocal, renamed)、"+
			"assocKey = songKey{…}、%s；loadOpen.claim、lyricSt.localPath 与 lyricSt.reset 在 runSession 里各恰一处、"+
			"都在换歌分支（实得 claim %d 处、localPath %d 处、reset %d 处）",
			claimStmt, resetStmt, len(named(run, "loadOpen.claim")), len(named(run, "lyricSt.localPath")), len(named(run, "lyricSt.reset")))
	}
	// 取封面不再阻塞，暂缓封面（#248 的 backfillCoverGate）随之不用（#220 设计 §6.7）。
	pendingRefs := 0
	ast.Inspect(run, func(x ast.Node) bool {
		if id, ok := x.(*ast.Ident); ok && id.Name == "pendingCover" {
			pendingRefs++
		}
		return true
	})
	if pendingRefs > 0 {
		bad("runSession 里不应再有 pendingCover（取封面不再阻塞，#220 设计 §6.7），实得 %d 处", pendingRefs)
	}
	// 宣告先行：换歌分支只发一条「没有结论」的空 all_lyrics（不带 index:-1），歌词随取词结果落地经 showLyrics 发出（#220 设计 §6.4 第 6 步）。
	if emits := lyricEmits(sw); len(emits) != 1 || len(named(sw, "emitNoLyrics")) != 0 || len(emits[0].Args) != 2 ||
		field(emits[0].Args[1], "Count") != "0" || field(emits[0].Args[1], "Lyrics") != "[]player.LyricLine{}" {
		bad("换歌分支只应发一条空的 all_lyrics（Count: 0、Lyrics: []player.LyricLine{}），不调 emitNoLyrics（#220 设计 §6.4 第 6 步），实得 %d 处发歌词",
			len(emits))
	} else {
		for _, want := range []string{"isPaused = false", "lastLineIdx = -1"} { // 换歌分支的直属语句，不算等 songMid 时那一处
			found := false
			for _, s := range sw.Body.List {
				if a, ok := s.(*ast.AssignStmt); ok && len(a.Lhs) == 1 && str(a.Lhs[0])+" = "+str(a.Rhs[0]) == want {
					found = found || a.Pos() < emits[0].Pos()
				}
			}
			if !found {
				bad("换歌分支发歌词之前应先 %s", want)
			}
		}
	}

	// ---- 补取块（#248：同首补齐编号保持 gen 与 reopen 不变、不调用 lyricSt.reset）----
	if up := ifWithCond(fill, "!assocKey.hasIDs()"); up == nil {
		bad("补取块里应有 if !assocKey.hasIDs()：同首补齐在线编号并写入")
	} else {
		idsPos, clearPos := token.NoPos, token.NoPos
		touchedGen, touchedReopen := false, false
		ast.Inspect(up, func(x ast.Node) bool {
			switch s := x.(type) {
			case *ast.IncDecStmt:
				switch str(s.X) {
				case "assocKey.gen":
					touchedGen = true
				case "assocKey.reopen":
					touchedReopen = true
				}
			case *ast.AssignStmt:
				if stmt(s) == "assocKey.detail = songDetail{}" {
					clearPos = s.Pos()
				}
				if len(s.Lhs) == 2 && len(s.Rhs) == 2 &&
					str(s.Lhs[0])+", "+str(s.Lhs[1]) == "assocKey.songID, assocKey.songMid" &&
					str(s.Rhs[0])+", "+str(s.Rhs[1]) == "sid, smid" {
					idsPos = s.Pos()
				}
				for _, l := range s.Lhs {
					switch str(l) {
					case "assocKey.gen":
						touchedGen = true
					case "assocKey.reopen":
						touchedReopen = true
					}
				}
			}
			return true
		})
		subPos := first(up, "reader.Submit")
		if touchedGen || touchedReopen || len(named(up, "lyricSt.reset")) > 0 {
			bad("补取块的 if !assocKey.hasIDs() 不得改 assocKey.gen、assocKey.reopen 或调用 lyricSt.reset（#248：同首补齐编号保留本地认定）")
		}
		if idsPos == token.NoPos || subPos == token.NoPos || idsPos > subPos {
			bad("补取块的 if !assocKey.hasIDs() 里应在 reader.Submit 之前原地更新 assocKey.songID, assocKey.songMid = sid, smid")
		}
		if clearPos == token.NoPos || subPos == token.NoPos || clearPos > subPos {
			bad("补取块的 if !assocKey.hasIDs() 里应在 reader.Submit 之前清零 assocKey.detail = songDetail{}" +
				"（编号由缺到有时详情结果为尚无，不沿用窗口用尽时记下的已失败）")
		}
		if start := first(fill, "jobs.start"); len(named(up, "reader.Submit")) != 1 || start == token.NoPos || up.End() > start {
			bad("补取块的 if !assocKey.hasIDs() 里应恰调一次 reader.Submit(assocKey)，且整个块在发起补取尝试（jobs.start）之前")
		}
	}
	// ---- 取词结果落地（landFetch，#220 设计 §6.5）----
	if !ordered(landOK, "lyricSt.setOnlineTitle", "lyricSt.setOnlineRaw", "lyricSt.refresh", "takeResult", "lyricSt.expireWait", "showLyrics") {
		bad("landFetch 取词成功一支应依次 setOnlineTitle → setOnlineRaw → refresh → takeResult → lyricSt.expireWait → showLyrics")
	} else {
		onlineTitlesAll, onlineTitlesLand := named(run, "lyricSt.setOnlineTitle"), named(landOK, "lyricSt.setOnlineTitle")
		if len(onlineTitlesAll) != 1 || len(onlineTitlesLand) != 1 ||
			len(onlineTitlesLand[0].Args) != 1 || str(onlineTitlesLand[0].Args[0]) != `readName + " - " + readSinger` {
			bad("landFetch 取词成功一支应在 setOnlineRaw 之前恰调一次 lyricSt.setOnlineTitle(readName + \" - \" + readSinger)（#229、#231 B4），实得全函数 %d 处、落地 %d 处",
				len(onlineTitlesAll), len(onlineTitlesLand))
		}
		// 显示的那份不变、显示非空且时长不变时不重发（#244）：showLyrics 只在 if shouldShowLanded(…) 里，位置取锚点插值。
		const showCond, showCall = "shouldShowLanded(changed, len(currentLyrics) == 0, durChanged)",
			"showLyrics(shown, float32(anchorProgressMs) / 1000.0, anchorTime)"
		var showIf *ast.IfStmt
		for _, s := range landOK.List {
			if ifs, ok := s.(*ast.IfStmt); ok && ifs.Init == nil && ifs.Else == nil && str(ifs.Cond) == showCond {
				showIf = ifs
			}
		}
		shows := named(landOK, "showLyrics")
		keep := ifWithCond(landOK, "!changed")
		if showIf == nil || len(shows) != 1 || !within(shows[0], showIf) || str(shows[0]) != showCall ||
			keep == nil || len(keep.Body.List) != 1 || stmt(keep.Body.List[0]) != "shown = currentLyrics" || keep.Pos() > showIf.Pos() {
			bad("landFetch 取词成功一支应先 if !changed { shown = currentLyrics }，再在直属的 if %s 里 %s（#220 设计 §6.5 第 4 步）", showCond, showCall)
		}
		// #248：takeResult 之后紧跟 else if lyricSt.expireWait(time.Now(), assocKey.hasIDs(), offsetSec)，以墙钟判截止。
		fillExpireOK := false
		for _, s := range landOK.List {
			ifs, ok := s.(*ast.IfStmt)
			if !ok || ifs.Init == nil || str(ifs.Cond) != "ok" || len(named(ifs.Init, "takeResult")) != 1 {
				continue
			}
			elif, ok := ifs.Else.(*ast.IfStmt)
			if !ok || elif.Init == nil || elif.Else != nil || str(elif.Cond) != "ok" || len(elif.Body.List) != 1 {
				continue
			}
			as, ok := elif.Body.List[0].(*ast.AssignStmt)
			assignOK := ok && len(as.Lhs) == 2 && len(as.Rhs) == 2 &&
				str(as.Lhs[0])+", "+str(as.Lhs[1]) == "shown, changed" &&
				str(as.Rhs[0])+", "+str(as.Rhs[1]) == "l, true"
			ec := named(elif.Init, "lyricSt.expireWait")
			if assignOK && len(ec) == 1 && len(ec[0].Args) == 3 &&
				str(ec[0].Args[0]) == "time.Now()" && str(ec[0].Args[1]) == "assocKey.hasIDs()" && str(ec[0].Args[2]) == "offsetSec" {
				fillExpireOK = true
			}
		}
		if !fillExpireOK || len(named(landOK, "lyricSt.expireWait")) != 1 {
			bad("landFetch 取词成功一支中 takeResult 之后应紧跟 else if l, ok := lyricSt.expireWait(time.Now(), assocKey.hasIDs(), offsetSec); ok { shown, changed = l, true }（#248）")
		}
	}
	var giveUp *ast.CaseClause // 补取窗口用尽而放弃的子句（#227）
	ast.Inspect(fill, func(x ast.Node) bool {
		if cc, ok := x.(*ast.CaseClause); ok && len(cc.List) == 1 && str(cc.List[0]) == "backfillGiveUp" {
			giveUp = cc
		}
		return true
	})
	pendingAssigns := func(n ast.Node) int { return len(assigns(n, "lyricsPending", "")) }
	direct := func(list []ast.Stmt, val string) int {
		n := 0
		for _, st := range list {
			if a, ok := st.(*ast.AssignStmt); ok && len(a.Lhs) == 1 && str(a.Lhs[0]) == "lyricsPending" && str(a.Rhs[0]) == val {
				n++
			}
		}
		return n
	}
	// 换歌分支一律置真（取词结果落地才了结，#220 设计 §6.4 第 2 步），补取放弃与取词成功落地置假。
	switch {
	case giveUp == nil:
		bad("补取块里没找到 case backfillGiveUp")
	case pendingAssigns(run) != 3 || pendingAssigns(sw) != 1 || direct(sw.Body.List, "true") != 1 || pendingAssigns(fill) != 1 ||
		direct(giveUp.Body, "false") != 1 || pendingAssigns(land) != 1 || direct(landOK.List, "false") != 1:
		bad("lyricsPending 的赋值应为：换歌分支直属的 lyricsPending = true，case backfillGiveUp 与 landFetch 取词成功一支各直属一处 lyricsPending = false，" +
			"别处不赋值（#220 设计 §6.4 第 2 步、§6.5 第 1 步）")
	default:
		local := ifWithCond(giveUp, "lyricSt.source() == srcLocal")
		timeout := func(n ast.Node, level string) bool {
			for _, c := range named(n, level) {
				if len(c.Args) > 0 && strings.HasPrefix(str(c.Args[0]), `"Lyric backfill timed out`) {
					return true
				}
			}
			return false
		}
		if local == nil || !timeout(local.Body, "Detail") || local.Else == nil || !timeout(local.Else, "Warn") {
			bad("补取超时应在来源为本地文件时走 log.Detail，否则 log.Warn")
		}
	}

	// ---- 详情结果的交接（设计 §6.4 第 2 步「交接」、§6.8「换歌拍」「补取块」）----
	// handoff 报告 s 是否为 if k, ok := <call>; ok { assocKey = k; reader.Submit(assocKey) }，没有 else。
	handoff := func(s ast.Stmt, call string) bool {
		ifs, ok := s.(*ast.IfStmt)
		if !ok || ifs.Else != nil || str(ifs.Cond) != "ok" || len(ifs.Body.List) != 2 ||
			stmt(ifs.Body.List[0]) != "assocKey = k" || stmt(ifs.Body.List[1]) != "reader.Submit(assocKey)" {
			return false
		}
		a, ok := ifs.Init.(*ast.AssignStmt)
		return ok && a.Tok == token.DEFINE && len(a.Lhs) == 2 && len(a.Rhs) == 1 &&
			str(a.Lhs[0]) == "k" && str(a.Lhs[1]) == "ok" && str(a.Rhs[0]) == call
	}
	// 取词与取封面在尝试的 goroutine 里（#220 设计 §6.1），runSession 里不直接请求，也不为补全编号另加请求。
	for _, name := range []string{"fetchLRC", "fetchCoverURL", "fetchLRCFn", "fetchCoverURLFn"} {
		if n := len(named(run, name)); n != 0 {
			bad("runSession 里不应调用 %s（取词与取封面在尝试的 goroutine 里，#220 设计 §6.1），实得 %d 处", name, n)
		}
	}
	// 详情结果只在封面结果落地时交接：所查编号取发起时记下的；补取尝试每拍重读编号，所查编号可以与 assocKey 的不同而衔接不上，
	// 另经 exhaustDetail 记为已失败，详情结果不滞留尚无。
	const landApply = "applyDetail(assocKey, o.sid, o.smid, m.det)"
	applyAt, fillAt, noteAt := -1, -1, -1
	for i, s := range landCover.List {
		switch {
		case handoff(s, landApply):
			applyAt = i
		case stmt(s) == "noteDetail(o.sid, o.smid, m.det)":
			noteAt = i
		}
		if ifs, ok := s.(*ast.IfStmt); ok && ifs.Init == nil && ifs.Else == nil && str(ifs.Cond) == "o.fill" &&
			len(ifs.Body.List) == 1 && handoff(ifs.Body.List[0], "exhaustDetail(assocKey)") {
			fillAt = i
		}
	}
	if !(applyAt >= 0 && applyAt < fillAt && fillAt < noteAt) || len(named(run, "applyDetail")) != 1 || len(named(run, "noteDetail")) != 1 {
		bad("landFetch 封面结果一支应依次为 if k, ok := %s; ok { assocKey = k; reader.Submit(assocKey) }、"+
			"if o.fill { if k, ok := exhaustDetail(assocKey); ok { assocKey = k; reader.Submit(assocKey) } }、noteDetail(o.sid, o.smid, m.det)，"+
			"applyDetail 与 noteDetail 在 runSession 里只此一处（实得 %d、%d、%d）", landApply, applyAt, fillAt, noteAt)
	}
	var hold *ast.CaseClause // 补取窗口用尽而暂停中保持的子句（#227）
	ast.Inspect(fill, func(x ast.Node) bool {
		if cc, ok := x.(*ast.CaseClause); ok && len(cc.List) == 1 && str(cc.List[0]) == "backfillHold" {
			hold = cc
		}
		return true
	})
	for _, c := range []struct {
		name string
		cc   *ast.CaseClause
	}{{"backfillGiveUp", giveUp}, {"backfillHold", hold}} {
		found := false
		if c.cc != nil {
			for _, s := range c.cc.Body {
				found = found || handoff(s, "exhaustDetail(assocKey)")
			}
		}
		if !found {
			bad("补取块的 case %s 里应有 if k, ok := exhaustDetail(assocKey); ok { assocKey = k; reader.Submit(assocKey) }（窗口用尽时尚无记为已失败）", c.name)
		}
	}
	if n := len(named(run, "reader.Submit")); n != 7 {
		bad("reader.Submit 应恰 7 处：换歌分支、补取块编号由缺到有、reopenSong，加详情结果的四处写入（封面结果落地、补取尝试的封面结果之后仍为尚无、"+
			"补取放弃与保持），实得 %d", n)
	}

	// ---- drainAssoc 与每拍（#248）----
	if drainFn == nil || !(showIdx < drainFnIdx && drainFnIdx < loopIdx) {
		bad("runSession 应在 showLyrics 之后、轮询循环之前定义 drainAssoc := func(now time.Time)（#248）")
	} else {
		sigOK := len(drainFn.Type.Params.List) == 1 && len(drainFn.Type.Params.List[0].Names) == 1 &&
			drainFn.Type.Params.List[0].Names[0].Name == "now" && str(drainFn.Type.Params.List[0].Type) == "time.Time"
		if !sigOK {
			bad("drainAssoc 的签名应为 func(now time.Time)")
		}
		if cs := named(drainFn, "showLyrics"); len(cs) != 1 || len(cs[0].Args) != 3 ||
			str(cs[0].Args[1]) != "float32(anchorProgressMs) / 1000.0" || str(cs[0].Args[2]) != "anchorTime" {
			bad("drainAssoc 应以锚点经 showLyrics(lines, float32(anchorProgressMs) / 1000.0, anchorTime) 发出")
		}
		expireCalls := named(drainFn, "lyricSt.expireWait")
		notChangedIf := ifWithCond(drainFn, "!changed")
		expireOK := len(named(drainFn, "takeResult")) == 1 && len(expireCalls) == 1 && notChangedIf != nil &&
			len(named(notChangedIf, "lyricSt.expireWait")) == 1 &&
			len(expireCalls[0].Args) == 3 && str(expireCalls[0].Args[0]) == "now" &&
			str(expireCalls[0].Args[1]) == "assocKey.hasIDs()" && str(expireCalls[0].Args[2]) == "offsetSec" &&
			ordered(drainFn, "takeResult", "lyricSt.expireWait", "showLyrics")
		if !expireOK {
			bad("drainAssoc 里应在 takeResult 之后、if !changed 里恰调一次 lyricSt.expireWait(now, assocKey.hasIDs(), offsetSec)，" +
				"与 takeResult 共享该闭包唯一一处 showLyrics 调用")
		}
		noForbidden("drainAssoc ", drainFn)
	}
	if n := len(named(run, "lyricSt.expireWait")); n != 2 {
		bad("runSession 里 lyricSt.expireWait 应恰 2 处（landFetch 取词成功一支、drainAssoc 各一），实得 %d", n)
	}
	if n := len(named(run, "drainAssoc")); n != 2 {
		bad("runSession 里 drainAssoc 应恰 2 处调用（ReadAllMetadata 失败拍未决态与每拍尾部各一），实得 %d", n)
	}
	if !(pauseIdx < tickIdx && tickIdx < progIdx) {
		bad("每拍取结果应在暂停检测之后、行匹配之前（暂停检测 %d、取结果 %d、progressSec %d）", pauseIdx, tickIdx, progIdx)
	}
	if str(tick.Cond) != `lastName != ""` {
		bad(`每拍取结果的条件应为 lastName != ""（认领之前不取），实得 %s`, str(tick.Cond))
	}
	if tick.Else != nil || len(tick.Body.List) != 1 || stmt(tick.Body.List[0]) != "drainAssoc(time.Now())" {
		bad(`每拍尾部 if lastName != "" 体应恰为 drainAssoc(time.Now())`)
	}
	noForbidden("每拍取结果的那一块", tick)

	// ---- 补发暂停：入队失败时每拍再试，恢复与换歌时清掉 ----
	retryIdx := -1
	for i, s := range loop.Body.List {
		if s, ok := s.(*ast.IfStmt); ok && str(s.Cond) == "repausePending && isPaused" &&
			len(s.Body.List) == 1 && stmt(s.Body.List[0]) == "repausePending = !p.emitFrozenPause(repausePos, currentDurationSec)" {
			retryIdx = i
		}
	}
	if !(pauseIdx < retryIdx && retryIdx < progIdx) {
		bad("暂停检测之后、行匹配之前应有 if repausePending && isPaused { repausePending = !p.emitFrozenPause(repausePos, currentDurationSec) }")
	}
	clears, unpaired := 0, 0
	ast.Inspect(run, func(x ast.Node) bool {
		if b, ok := x.(*ast.BlockStmt); ok {
			for i, s := range b.List {
				if stmt(s) == "isPaused = false" {
					clears++
					if i+1 >= len(b.List) || stmt(b.List[i+1]) != "repausePending = false" {
						unpaired++
					}
				}
			}
		}
		return true
	})
	// 第 5 轮（#222）另有暂停中跳转的补发（if v.pausedSeek），repausePending、repausePos 各多一处赋值，其形状由
	// playstate_test.go 的接线门禁 m 守；#277 的时长补发（resendDuration）照 showLyrics 在同一位置补发，两者再各多一处。
	if clears < 2 || unpaired > 0 || len(assigns(run, "repausePending", "")) != clears+4 || len(assigns(run, "repausePos", "")) != 3 {
		bad("每处 isPaused = false（换歌、恢复）之后应紧跟 repausePending = false；repausePending 只在这些地方与四处补发（showLyrics、"+
			"时长补发、暂停中跳转、再试）时赋值，repausePos 只在 showLyrics、时长补发与暂停中跳转里赋值（%d 处 isPaused = false，%d 处没有紧跟）",
			clears, unpaired)
	}
	if frozen == nil {
		bad("没找到 emitFrozenPause")
	} else {
		tries := named(frozen, "TryEmit")
		if len(tries) != 1 || len(named(frozen, "Emit")) != 0 || len(tries[0].Args) != 2 ||
			str(tries[0].Args[0]) != "player.EventPlaybackPause" || field(tries[0].Args[1], "Position") != "posSec" {
			bad("emitFrozenPause 应以 TryEmit 在 posSec 发 playback_pause 并返回是否入队（Emit 满了静默丢弃）")
		}
	}

	// ---- showLyrics ----
	if showIdx > loopIdx {
		bad("showLyrics 应在轮询循环之前定义")
	}
	const repauseCall = "repausePending = !p.emitFrozenPause(repausePos, currentDurationSec)"
	const showUndecidedStmt = "undecided := lyricsUndecided(lines, lyricsPending, lyricSt.source(), lyricSt.undecided())"
	undecidedIdx, earlyIdx, resetIdx, posIdx, emitIdx, freezeIdx := -1, -1, -1, -1, -1, -1
	for i, s := range show.Body.List {
		switch s := s.(type) {
		case *ast.AssignStmt:
			if stmt(s) == showUndecidedStmt {
				undecidedIdx = i
			}
			if stmt(s) == "lastLineIdx = -1" {
				resetIdx = i
			}
			if c, ok := s.Rhs[0].(*ast.CallExpr); ok && len(s.Lhs) == 1 && str(s.Lhs[0]) == "pos" &&
				str(c.Fun) == "player.LivePosition" && len(c.Args) == 5 && str(c.Args[3]) == "!isPaused" {
				posIdx = i
			}
		case *ast.IfStmt:
			switch {
			case str(s.Cond) == "undecided && len(currentLyrics) == 0" && len(s.Body.List) == 1:
				if _, ok := s.Body.List[0].(*ast.ReturnStmt); ok {
					earlyIdx = i
				}
			case str(s.Cond) == "isPaused" && len(s.Body.List) == 2 &&
				stmt(s.Body.List[0]) == "repausePos = pos" && stmt(s.Body.List[1]) == repauseCall:
				freezeIdx = i
			case len(lyricEmits(s)) == 2:
				emitIdx = i
				if str(s.Cond) != "len(lines) == 0 && !undecided" || len(named(s.Body, "emitNoLyrics")) != 1 {
					bad("showLyrics 应在 len(lines) == 0 && !undecided 时走 emitNoLyrics，否则发 all_lyrics（没有结论时不发 index:-1）")
				}
			}
		}
	}
	switch {
	case emitIdx < 0:
		bad("showLyrics 里应有一个 if：行为空走 emitNoLyrics，否则发 all_lyrics")
	case resetIdx < 0 || resetIdx > emitIdx:
		bad("showLyrics 发歌词之前应先 lastLineIdx = -1")
	case undecidedIdx < 0 || earlyIdx < undecidedIdx || resetIdx < earlyIdx:
		bad("showLyrics 开头应先 " + showUndecidedStmt + "，" +
			"再 if undecided && len(currentLyrics) == 0 { return }（显示本就为空时什么也不发），都在改动状态之前")
	case posIdx < 0 || posIdx > emitIdx:
		bad("showLyrics 发歌词之前应以 pos := player.LivePosition(…, !isPaused, …) 取位置")
	case freezeIdx < emitIdx:
		bad("showLyrics 发歌词之后应有 if isPaused { repausePos = pos; " + repauseCall + " }（与 all_lyrics 同一位置，歌词与无歌词两支都要）")
	}
	if emitIdx >= 0 {
		for _, c := range lyricEmits(show.Body.List[emitIdx]) {
			at := ""
			switch {
			case len(c.Args) == 5: // emitNoLyrics(title, durationSec, positionSec, progress, hint)
				at = str(c.Args[2])
				if str(c.Args[4]) != "lyricSt.hint()" {
					bad("showLyrics 无歌词一支的 emitNoLyrics 第 5 参应为 lyricSt.hint()（#231 B4），实得 %s", str(c))
				}
			case len(c.Args) == 2: // Emit(player.EventAllLyrics, &player.AllLyricsData{…})
				at = field(c.Args[1], "Position")
			}
			if at != "pos" {
				bad("showLyrics 发歌词的位置应取 pos，实得 %s", str(c))
			}
		}
	}
	noForbidden("showLyrics ", show)

	// ---- 发歌词的地方 ----
	if n := len(lyricEmits(run)); n != 5 {
		bad("runSession 里发歌词的应只有换歌分支（1 处）、showLyrics（2 处）与时长补发 resendDuration（2 处，#277），实得 %d 处", n)
	}
	if n := len(named(run, "showLyrics")); n != 2 || len(named(land, "showLyrics")) != 1 || len(named(drainFn, "showLyrics")) != 1 {
		bad("showLyrics 应只在 landFetch 与 drainAssoc 各调一次，实得 %d 次", n)
	}

	// ---- 读当前歌曲记录只在读取者里 ----
	for _, name := range recordReaders {
		if len(named(run, name)) > 0 {
			bad("runSession 里调用了 %s：读当前歌曲记录只在读取者里，会话只复制只读句柄交给它", name)
		}
	}
	for _, name := range fillQueries {
		if len(named(run, name)) > 0 {
			bad("runSession 里调用了 %s：编号兜底只在读取者里，会话只交出封面请求带回的详情结果", name)
		}
	}

	// ---- 同一首重开（设计 §6.8「重开」、#245 增补设计 §3.3）----
	const (
		usableStmt       = "loadUsable := mem.Offsets().PlayState.loadingUsable(judge.bad, pollInterval)"
		edgeStmt         = "edge := loadOpen.step(mem.Offsets().PlayState, meta.PlayState, meta.PlayStateOK, sampleTime)"
		loadCond         = "reopenG.shouldReopenByLoading(loadUsable, edge, meta.Name, lastName, assocKey.hasIDs()) && !reopenedThisTick"
		fallbackCond     = "!reopenedThisTick && reopenG.shouldReopenByFallback(false, meta.Name, lastName, assocKey.hasIDs())"
		holdCond         = "reopenG.shouldReopenByFallback(released && meta.ProgressMs < lastMemProgress, meta.Name, lastName, assocKey.hasIDs()) && !reopenedThisTick"
		resumeReopenCond = "reopenG.shouldReopenByFallback(anchorProgressMs < switchStartBandMs, meta.Name, lastName, assocKey.hasIDs()) && !reopenedThisTick"
		stepProgressStmt = "reopenG.stepProgress(meta.ProgressMs, held, loadOpen.loading)"
	)
	var reopenFn *ast.FuncLit
	reopenGIdx, reopenFnIdx := -1, -1
	for i, s := range body {
		switch s := s.(type) {
		case *ast.DeclStmt:
			if gd, ok := s.Decl.(*ast.GenDecl); ok && gd.Tok == token.VAR {
				for _, sp := range gd.Specs {
					vs := sp.(*ast.ValueSpec)
					if len(vs.Names) == 1 && vs.Names[0].Name == "reopenG" && vs.Type != nil && str(vs.Type) == "reopenGuard" {
						reopenGIdx = i
					}
				}
			}
		case *ast.AssignStmt:
			if len(s.Lhs) == 1 && len(s.Rhs) == 1 && str(s.Lhs[0]) == "reopenSong" {
				if fl, ok := s.Rhs[0].(*ast.FuncLit); ok && i < loopIdx {
					reopenFn, reopenFnIdx = fl, i
				}
			}
		}
	}
	if reopenGIdx < 0 || !(reopenGIdx < reopenFnIdx && reopenFnIdx < loopIdx) {
		bad("runSession 顶层应在 reopenSong 之前、轮询循环之前声明 var reopenG reopenGuard（#245）")
	}
	reopenGShadowed := false
	ast.Inspect(loop.Body, func(x ast.Node) bool {
		switch x := x.(type) {
		case *ast.ValueSpec:
			for _, n := range x.Names {
				if n.Name == "reopenG" {
					reopenGShadowed = true
				}
			}
		case *ast.AssignStmt:
			if x.Tok == token.DEFINE {
				for _, l := range x.Lhs {
					if str(l) == "reopenG" {
						reopenGShadowed = true
					}
				}
			}
		}
		return true
	})
	if reopenGShadowed {
		bad("轮询循环体里不得另声明 reopenG（否则遮蔽跨拍重开守卫）")
	}
	if reopenFn == nil {
		bad("轮询循环之前应定义 reopenSong := func(byLoading bool, progressMs uint32) { … }")
	} else {
		var got []string
		for _, s := range reopenFn.Body.List[:min(4, len(reopenFn.Body.List))] {
			got = append(got, stmt(s))
		}
		gen := false
		ast.Inspect(reopenFn, func(x ast.Node) bool {
			if se, ok := x.(*ast.SelectorExpr); ok && str(se) == "assocKey.gen" {
				gen = true
			}
			return true
		})
		if strings.Join(got, "; ") != "reopenG.noteReopen(progressMs); assocKey.reopen++; lyricSt.reopened(assocKey.reopen); reader.Submit(assocKey)" ||
			len(named(reopenFn, "reset")) > 0 || gen {
			bad("reopenSong 应依次 reopenG.noteReopen(progressMs)、assocKey.reopen++、lyricSt.reopened(assocKey.reopen)、reader.Submit(assocKey)，"+
				"不 reset、不碰 assocKey.gen（重开只换代次），实得开头 %q", got)
		}
	}
	reopenIncs := 0
	ast.Inspect(run, func(x ast.Node) bool {
		if s, ok := x.(*ast.IncDecStmt); ok && str(s.X) == "assocKey.reopen" {
			reopenIncs++
		}
		return true
	})
	if reopenIncs != 1 || len(named(run, "lyricSt.reopened")) != 1 || len(named(run, "reopenG.noteReopen")) != 1 {
		bad("reopenG.noteReopen、assocKey.reopen 的改动与 lyricSt.reopened 应只在 reopenSong 里各一处（实得 noteReopen %d 处、reopen 自增 %d 处、reopened %d 处）",
			len(named(run, "reopenG.noteReopen")), reopenIncs, len(named(run, "lyricSt.reopened")))
	}
	if n := len(assigns(run, "loadUsable", "")); n != 1 {
		bad("loadUsable 应恰赋值一次（每拍开头一次），实得 %d 处", n)
	}
	// 计数：拍首读数 step 一次、是唯一的 R1 载入支（loadOpen.step 与 reopenG.shouldReopenByLoading 都恰一处；取词之后的两处重读随
	// #220 删去），加上拍首 pendingFallback 兑现、变化分支 R2 与暂停恢复 R3（reopenG.shouldReopenByFallback 恰三处），reopenSong 恰四处。
	if n, m, fb := len(named(run, "loadOpen.step")), len(named(run, "reopenG.shouldReopenByLoading")), len(named(run, "reopenG.shouldReopenByFallback")); n != 1 || m != 1 || fb != 3 {
		bad("loadOpen.step、reopenG.shouldReopenByLoading 应各恰调一次（拍首 R1），reopenG.shouldReopenByFallback 恰三次（拍首兑现+R2+R3），实得 %d、%d、%d", n, m, fb)
	}
	// 每拍至多写入一次：reopenedThisTick 在循环体里以 := false 声明一次，只在四处写入时置真，别处不赋值。
	if n := len(assigns(run, "reopenedThisTick", "")); n != 5 || len(assigns(run, "reopenedThisTick", "true")) != 4 {
		bad("reopenedThisTick 应只有循环体里的一处 := false 与四处写入时的 = true，实得 %d 处赋值（= true %d 处）",
			n, len(assigns(run, "reopenedThisTick", "true")))
	}
	// headLoadSite 认拍首 R1 + 占位串挂起兜底兑现：if edgeStmt; loadCond { reopenedThisTick = true; reopenSong(true, meta.ProgressMs) }
	// 紧跟 else if fallbackCond { reopenedThisTick = true; reopenSong(false, meta.ProgressMs) }，没有更深 else。
	headLoadSite := func(s ast.Stmt) bool {
		ifs, ok := s.(*ast.IfStmt)
		if !ok || ifs.Init == nil || stmt(ifs.Init) != edgeStmt || str(ifs.Cond) != loadCond ||
			len(ifs.Body.List) != 2 || stmt(ifs.Body.List[0]) != "reopenedThisTick = true" || stmt(ifs.Body.List[1]) != "reopenSong(true, meta.ProgressMs)" {
			return false
		}
		elif, ok := ifs.Else.(*ast.IfStmt)
		return ok && elif.Init == nil && str(elif.Cond) == fallbackCond && elif.Else == nil &&
			len(elif.Body.List) == 2 && stmt(elif.Body.List[0]) == "reopenedThisTick = true" && stmt(elif.Body.List[1]) == "reopenSong(false, meta.ProgressMs)"
	}
	sampleIdx, usableIdx, onceIdx, loadIdx, swIdx, stepIdx := -1, -1, -1, -1, -1, -1
	resumeIdx, pausedSeekIdx, stepProgIdx := -1, -1, -1
	var change, resumeIf, pauseIf *ast.IfStmt
	for i, s := range loop.Body.List {
		switch s := s.(type) {
		case *ast.AssignStmt:
			switch stmt(s) {
			case "sampleTime := time.Now()":
				sampleIdx = i
			case usableStmt:
				usableIdx = i
			case "reopenedThisTick := false":
				onceIdx = i
			}
			if len(named(s, "hold.step")) > 0 {
				stepIdx = i
			}
		case *ast.ExprStmt:
			if stmt(s) == stepProgressStmt {
				stepProgIdx = i
			}
		case *ast.IfStmt:
			switch {
			case s == sw:
				swIdx = i
			case headLoadSite(s):
				loadIdx = i
			case str(s.Cond) == "meta.ProgressMs != lastMemProgress":
				change = s
			case str(s.Cond) == "v.resume":
				resumeIf, resumeIdx = s, i
			case str(s.Cond) == "v.pause":
				pauseIf = s
			case str(s.Cond) == "v.pausedSeek":
				pausedSeekIdx = i
			}
		}
	}
	switch {
	case usableIdx < 0:
		bad("轮询循环体里应有直属的 %s（每拍开头一次）", usableStmt)
	case onceIdx < 0:
		bad("轮询循环体里应有直属的 reopenedThisTick := false（每拍至多写入一次重开）")
	case loadIdx < 0:
		bad("轮询循环体里应有直属的 if %s; %s { reopenedThisTick = true; reopenSong(true, meta.ProgressMs) } else if %s { reopenedThisTick = true; reopenSong(false, meta.ProgressMs) }（拍首 R1 与占位串兜底兑现）",
			edgeStmt, loadCond, fallbackCond)
	case !(sampleIdx >= 0 && sampleIdx < usableIdx && sampleIdx < onceIdx && usableIdx < loadIdx && onceIdx < loadIdx &&
		loadIdx < swIdx && loadIdx < stepIdx):
		bad("载入支应在 sampleTime 之后、换歌检测与 hold.step 之前（sampleTime %d、loadUsable %d、reopenedThisTick %d、载入支 %d、换歌 %d、hold.step %d）",
			sampleIdx, usableIdx, onceIdx, loadIdx, swIdx, stepIdx)
	}
	holdOK := false
	if change != nil {
		if seek := ifWithCond(change, "seekDetected"); seek != nil {
			if h := ifWithCond(seek, holdCond); h != nil && h.Else == nil && len(h.Body.List) == 2 &&
				stmt(h.Body.List[0]) == "reopenedThisTick = true" && stmt(h.Body.List[1]) == "reopenSong(false, meta.ProgressMs)" {
				holdOK = true
			}
		}
	}
	if !holdOK {
		bad("变化分支的 if seekDetected 里应有 if %s { reopenedThisTick = true; reopenSong(false, meta.ProgressMs) }（#245 R2：移除 !loadUsable，经 shouldReopenByFallback 核对歌名并去重）", holdCond)
	}
	resumeReopenOK := false
	if resumeIf != nil {
		if r := ifWithCond(resumeIf.Body, resumeReopenCond); r != nil && r.Else == nil && len(r.Body.List) == 2 &&
			stmt(r.Body.List[0]) == "reopenedThisTick = true" && stmt(r.Body.List[1]) == "reopenSong(false, anchorProgressMs)" {
			resumeReopenOK = true
		}
	}
	if !resumeReopenOK {
		bad("if v.resume 体里应有 if %s { reopenedThisTick = true; reopenSong(false, anchorProgressMs) }（#245 R3：经 shouldReopenByFallback 核对歌名并在占位串拍挂起）", resumeReopenCond)
	}
	if n := len(named(run, "reopenSong")); n != 4 {
		bad("reopenSong 应恰四处调用（拍首 R1、拍首 pendingFallback 兑现、变化分支 R2、暂停恢复 R3），实得 %d", n)
	}
	if swResets, allResets := named(sw, "reopenG.reset"), named(run, "reopenG.reset"); len(swResets) != 1 || len(allResets) != 1 {
		bad("reopenG.reset() 应全函数恰一处，位于换歌分支（实得换歌 %d 处、全函数 %d 处）", len(swResets), len(allResets))
	}
	if pauseIf == nil || len(named(pauseIf.Body, "reopenG.onPause")) != 1 || len(named(run, "reopenG.onPause")) != 1 {
		bad("reopenG.onPause() 应全函数恰一处且在 if v.pause 体里（绝不在 v.pausedSeek 或 hold.step 处调用；实得全函数 %d 处）",
			len(named(run, "reopenG.onPause")))
	}
	if len(named(run, "reopenG.stepProgress")) != 1 || stepProgIdx < 0 ||
		!(resumeIdx >= 0 && pauseIdx >= 0 && pausedSeekIdx >= 0 &&
			resumeIdx < stepProgIdx && pauseIdx < stepProgIdx && pausedSeekIdx < stepProgIdx && stepProgIdx < progIdx) {
		bad("轮询循环体顶层在暂停与恢复判定块（v.resume/v.pause/v.pausedSeek）之后、行匹配之前应恰有一处 %s（实得全函数 %d 处，索引 %d）",
			stepProgressStmt, len(named(run, "reopenG.stepProgress")), stepProgIdx)
	}
	for _, fd := range []*ast.FuncDecl{loadStep, judgeFn} {
		if fd == nil || len(named(fd.Body, "classify")) == 0 {
			bad("loadEdge.step 与 judgeTick 都应经 classify 判取值（同一分类函数），没找到其一或其中没有 .classify(")
			break
		}
	}

	// ---- 改名证据的窗口与载入段的记录（#218 第 5 版，设计 §6.8「改名证据」）----
	// loadOpen 只由函数体直属的一处 newLoadEdge 建出（窗口与载入段的状态只此一份，claim 与 step 出自同一个实例）。
	const newEdgeStmt = "loadOpen := newLoadEdge(pollInterval)"
	pollIdx, newIdx, newDirect := -1, -1, 0
	for i, s := range body {
		switch stmt(s) {
		case "pollInterval := EffectivePollInterval(p.pollMs)":
			pollIdx = i
		case newEdgeStmt:
			newIdx, newDirect = i, newDirect+1
		}
	}
	if newDirect != 1 || !(pollIdx >= 0 && pollIdx < newIdx && newIdx < loopIdx) {
		bad("runSession 的直属语句里应恰有一处 %s，在 pollInterval := EffectivePollInterval(p.pollMs) 之后、轮询循环之前", newEdgeStmt)
	}
	edgeLits, edgeVars := 0, 0
	ast.Inspect(run, func(x ast.Node) bool {
		switch x := x.(type) {
		case *ast.CompositeLit:
			if x.Type != nil && str(x.Type) == "loadEdge" {
				edgeLits++
			}
		case *ast.ValueSpec:
			if x.Type != nil && strings.TrimPrefix(str(x.Type), "*") == "loadEdge" {
				edgeVars++
			}
		}
		return true
	})
	if n, m := len(assigns(run, "loadOpen", "")), len(named(run, "newLoadEdge")); n != 1 || m != 1 || edgeLits > 0 || edgeVars > 0 {
		bad("loadEdge 应只经 %s 建出一次：loadOpen 的赋值 %d 处、newLoadEdge %d 次、loadEdge{…} %d 处、类型为 loadEdge 的 var %d 处",
			newEdgeStmt, n, m, edgeLits, edgeVars)
	}
	// 每拍开头整拍元数据读失败而 continue 的分支补记一次读不成（它不调用 step），
	// 且在已认领并处于首轮本地认定未决态时经 drainAssoc(time.Now()) 解除未决，避免连续读失败跳过尾部导致突破 1s 硬上界（#248）。
	missedOK := false
	for i, s := range loop.Body.List[:max(len(loop.Body.List)-1, 0)] {
		a, ok := s.(*ast.AssignStmt)
		if !ok || len(a.Lhs) != 2 || len(a.Rhs) != 1 || str(a.Lhs[0])+", "+str(a.Lhs[1]) != "meta, err" || str(a.Rhs[0]) != "mem.ReadAllMetadata()" {
			continue
		}
		if ifs, ok := loop.Body.List[i+1].(*ast.IfStmt); ok && ifs.Init == nil && ifs.Else == nil && str(ifs.Cond) == "err != nil" &&
			len(ifs.Body.List) == 3 && stmt(ifs.Body.List[0]) == "loadOpen.missed()" {
			mid, okMid := ifs.Body.List[1].(*ast.IfStmt)
			midOK := okMid && mid.Init == nil && mid.Else == nil &&
				str(mid.Cond) == `lastName != "" && lyricSt.undecided()` &&
				len(mid.Body.List) == 1 && stmt(mid.Body.List[0]) == "drainAssoc(time.Now())"
			br, okBr := ifs.Body.List[2].(*ast.BranchStmt)
			missedOK = midOK && okBr && br.Tok == token.CONTINUE && br.Label == nil
		}
	}
	if !missedOK || len(named(run, "loadOpen.missed")) != 1 {
		bad(`轮询循环体里紧跟 meta, err := mem.ReadAllMetadata() 的 if err != nil 应依次为 loadOpen.missed()、if lastName != "" && lyricSt.undecided() { drainAssoc(time.Now()) } 与 continue 三句，` +
			"loadOpen.missed 全函数恰一处")
	}
	return probs
}

// TestRunSessionAssocWiring 钉住 runSession 接入歌词关联的接线形状（见 assocWiringProblems）。门禁自身的变异见下一条。
//
// 变基到 #172 之后写进 qqmusic.go 的变异（均实测，在仓库外的副本里）：emitFrozenPause 改用 Emit 并恒报入队（另有
// frozenpause_test.go 红）、去掉入队失败的再试、再试挪到暂停与恢复判定之前、换歌或判恢复时不清待补发，各自只有本例
// （与依赖同一处原文的自测）红；暂停中补发本身的去掉、挪动与改写同时由 playstate_test.go 的接线门禁 d、g 拦下。
//
// 同一首重开（#218 第 3 版）写进 qqmusic.go 的变异（均实测，在仓库外的副本里）：补取块不把 reopen 归零、暂扣支不看
// loadUsable、reopenSong 以 reset 代替 reopened、reopenSong 不写入读取者，各自只有本例（与依赖同一处原文的自测）红；
// reopenByLoading 不比歌名、不看已认领，本例与 reopensignal_test.go 都红。
//
// 终审 F1、F2（取词之后的重读里的载入值）写进 qqmusic.go 的变异（均实测，在仓库外的副本里）：补取重读处漏调 loadOpen.step、
// 补取重读的载入支去掉本拍一次的约束或去掉 loadUsable、暂扣支去掉本拍一次的约束（F1）；换歌重读处漏调 step、只 step 不写、
// 去掉 loadUsable、去掉 reopenedThisTick（F2），各自只有本例（与依赖同一处原文的自测）红；两轮修复之前的 qqmusic.go 配本门禁
// 都红。行为由 reopenreread_test.go 的复述守。
//
// 详情结果的交接（#218 第 4 版 Task 17）写进 qqmusic.go 的变异（均实测，在仓库外的副本里）：去掉换歌分支或补取块的写入、换歌分支的
// 写入挪到 fetchCoverURL 之前、两处 applyDetail 的所查编号换成 assocKey 自己的、两处去掉 if 每次都写入、漏掉 case backfillHold 或
// case backfillGiveUp 的写入、backfillHold 里不经 exhaustDetail 直接写已失败、补取块为补全另加一次 fetchCoverURL、每拍取结果时调用
// fetchSongMidByID、补取块编号由缺到有时不清详情结果，各自只有本例（与依赖同一处原文的自测）红；TestRunSessionPlayStateWiring、
// 回放与补取窗口的用例全绿。行为由 detailhandoff_test.go 守（#220 起在真 runSession 上跑；其中漏掉 backfillHold 的写入、编号由缺
// 到有时不清详情结果两条在 #220 之后的副本里实测，detailhandoff_test.go 同红）。
//
// 补取换了所查编号（#218 第 4 版终审第 2 条）写进 qqmusic.go 的变异（实测，在仓库外的副本里）：漏掉补取成功之后的 exhaustDetail，
// 本例（与依赖同一处原文的自测）红；行为由 detailhandoff_test.go 的 TestDetailHandoffBackfillSwitchesIDs 守。
//
// 改名证据（#218 第 5 版）写进 qqmusic.go 的变异（均实测，在仓库外的副本里）：claim 的 loadUsable 换成 true 或 pollInterval 换成 0、
// excludeLocal 写成 lyricSt.localPath() 或空串、去掉 logRenameEvidence、元数据读失败的分支去掉 missed 或把它挪到 continue 之后、
// 另建一个 loadEdge 实例求证据、三处 step 各自改传 time.Now()、loadOpen 改回 var loadOpen loadEdge、补取块编号由缺到有时清掉
// excludeLocal、换歌分支调两次 claim，各自只有本例（与依赖同一处原文的自测）红。行为由 reopenreread_test.go 的
// TestRenameEvidenceReplay 复述守。
//
// 暂停中跳转（#222）写进 qqmusic.go 的变异（实测，在仓库外的副本里）：删去 if v.pausedSeek 块、块里改用 p.Emit 直接发
// playback_pause，本例的赋值计数红（playstate_test.go 的接线门禁 m 同红）。
//
// 本地匹配开播不闪无歌词（#248）写进 qqmusic.go 的变异（均实测，在隔离临时副本里）：补取块放回 assocKey.gen++、补取块放回
// lyricSt.reset、每拍删掉 lyricSt.expireWait、换歌分支零行不查 lyricsUndecided、补取块无条件立即调 runBackfillCover、换歌漏清
// pendingCover.reset()、排空块漏查 lyricSt.undecided()、backfillCoverGate.take 删掉 pc.gen != curGen、轮询顶部改回
// time.Sleep(pollInterval)、ReadAllMetadata 失败分支去掉未决 drainAssoc、换歌分支去掉 else if expireWait、换歌/补取/每拍尾部
// 任一处 expireWait 或 drainAssoc 改回传 sampleTime 而非 time.Now()，本例各自红；其余 #248 接线变异由 TestAssocWiringCatchesKnownHoles 逐项自证。
//
// 同一首重开统一跨拍守卫（#245）写进 qqmusic.go 的变异（均实测，在隔离临时副本里）：R2 放回 !loadUsable、R2/R3 绕过
// shouldReopenByFallback 不查歌名、去掉拍首 else if 挂起兑现、if v.pausedSeek 中调 reopenG.onPause()、reopenSong 漏
// reopenG.noteReopen(progressMs)、漏 R3、漏 stepProgress、换歌漏 reopenG.reset()，本例各自红；其余 #245 接线变异由
// TestAssocWiringCatchesKnownHoles 逐项自证。
//
// 以上记录中以取词之后的重读（终审 F1、F2）、暂缓封面（#248 的 pendingCover 与 runBackfillCover）与换歌分支里的取词、取封面为
// 前提的各条，随 #220（换歌拍与补取块改为异步取词、取封面）删去这些代码而不再适用；详情交接、在线原始行与读取者结果的应用改在
// landFetch 里守。同一首重开（#218 第 3 版）一段里的「补取块不把 reopen 归零」「暂扣支不看 loadUsable」两条已反转：现行写法
// 正是这两种——补取块编号由缺到有时 gen 与 reopen 不变（#248），暂扣支（R2）经 shouldReopenByFallback 判定、不看 loadUsable
// （#245）；它们不再是变异。反过来的写法（补取块放回 assocKey.reopen = 0、R2 放回 !loadUsable）由
// TestAssocWiringCatchesKnownHoles 的同名改写自证，后一条另见上文 #245 一段。
func TestRunSessionAssocWiring(t *testing.T) {
	if probs := assocWiringProblems(readQQMusicSource(t)); len(probs) > 0 {
		t.Fatalf("runSession 的歌词关联接线不符：\n  %s", strings.Join(probs, "\n  "))
	}
}

// TestAssocWiringCatchesKnownHoles 以改写过的源码确认 assocWiringProblems 拦得住各处接线变异：每种改写都要报出问题。
// 改写找不到原文时自报失效（源码变了，本条自测要跟着改）。改写只需能解析，不必能编译。
//
// #220 之后：以取词之后的重读、暂缓封面（pendingCover、runBackfillCover）与换歌分支里的取词、取封面为锚的改写随代码删去；
// 换歌分支、取词结果落地（landFetch）与详情交接的约束改锚到新的写法。
func TestAssocWiringCatchesKnownHoles(t *testing.T) {
	src := readQQMusicSource(t)
	replace := func(old, new string) func(string) string {
		return func(s string) string { return strings.Replace(s, old, new, 1) }
	}
	// replaceAfter 把 at 之后第一处 old 换成 new；找不到 at 时不改写。
	replaceAfter := func(at, old, new string) func(string) string {
		return func(s string) string {
			i := strings.Index(s, at)
			if i < 0 {
				return s
			}
			return s[:i] + strings.Replace(s[i:], old, new, 1)
		}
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
	const (
		takeDefault   = "\tdefault:\n\t}\n\treturn lines, changed\n"
		claimSubmit   = "\t\t\treader.Submit(assocKey)\n\t\t\tlyricStart := time.Now()\n"
		claimStart    = "\t\t\t\tjobs.start(ctx, fetchOrigin{sid: meta.SongID, smid: meta.SongMid, name: meta.Name, singer: meta.Singer,\n\t\t\t\t\tdurMs: meta.DurationMs, start: lyricStart}, cookie)\n"
		claimKey      = "\t\t\tassocKey = songKey{gen: assocKey.gen + 1, songID: sid, songMid: meta.SongMid, name: meta.Name, excludeLocal: excludeFor(prevLocal, renamed)}\n"
		claimNoIDs    = "\t\t\t\tlyricSt.refresh(assocKey.hasIDs(), offsetSec)\n"
		claimTitle    = "\t\t\tlyricSt.setTitle(meta.Name + \" - \" + meta.Singer)\n"
		claimEmptyAll = "\t\t\t\tLyrics:   []player.LyricLine{}, Count: 0,\n"
		claimPending  = "\t\t\tlyricsPending = true\n"
		fillSubmit    = "\t\t\t\t\t\treader.Submit(assocKey)\n"
		fillStart     = "\t\t\t\t\tcookie := mem.FindCookie()\n\t\t\t\t\tjobs.start(ctx, fetchOrigin{fill: true,"
		fillStartEnd  = "durMs: meta.DurationMs, heapMid: heapMid}, cookie)\n"
		landShowIf    = "\t\tif shouldShowLanded(changed, len(currentLyrics) == 0, durChanged) {\n"
		landKeep      = "\t\tif !changed {\n\t\t\tshown = currentLyrics\n\t\t}\n"
		landShow      = "\t\t\tshowLyrics(shown, float32(anchorProgressMs)/1000.0, anchorTime)\n"
		landAdopt     = "\t\t\tshown, changed = l, true\n"
		landExpire    = " else if l, ok := lyricSt.expireWait(time.Now(), assocKey.hasIDs(), offsetSec); ok {\n\t\t\tshown, changed = l, true\n\t\t}"
		landSetTitle  = "\t\tlyricSt.setOnlineTitle(readName + \" - \" + readSinger)\n"
		landSetRaw    = "\t\tlyricSt.setOnlineRaw(m.lines)\n"
		landApply     = "applyDetail(assocKey, o.sid, o.smid, m.det)"
		landHandoff   = "\t\t\tif k, ok := " + landApply + "; ok {\n\t\t\t\tassocKey = k\n\t\t\t\treader.Submit(assocKey)\n\t\t\t}\n"
		landExhaust   = "\t\t\tif o.fill {\n\t\t\t\tif k, ok := exhaustDetail(assocKey); ok {\n\t\t\t\t\tassocKey = k\n\t\t\t\t\treader.Submit(assocKey)\n\t\t\t\t}\n\t\t\t}\n"
		landNote      = "\t\t\tnoteDetail(o.sid, o.smid, m.det)\n"
		drainTake     = "\t\tlines, changed := takeResult(&lyricSt, reader.Results(), assocKey.hasIDs(), offsetSec)\n"
		drainExpire   = "\t\tif !changed {\n\t\t\tlines, changed = lyricSt.expireWait(now, assocKey.hasIDs(), offsetSec)\n\t\t}\n"
		drainShow     = "\t\t\tshowLyrics(lines, float32(anchorProgressMs)/1000.0, anchorTime)\n"
		tickBlock     = "\t\tif lastName != \"\" {\n\t\t\tdrainAssoc(time.Now())\n\t\t}\n"
		pollSleepIf   = "\t\tif p.sleepOrStop(lyricSt.pollSleep(pollInterval, time.Now())) {\n\t\t\treturn\n\t\t}\n"
		sleepStopBody = "\tt := time.NewTimer(d)\n\tselect {\n\tcase <-p.StopCh:\n\t\tt.Stop()\n\t\treturn true\n\tcase <-t.C:\n\t\treturn false\n\t}\n"
		errDrainIf    = "\t\t\tif lastName != \"\" && lyricSt.undecided() {\n\t\t\t\tdrainAssoc(time.Now())\n\t\t\t}\n"
		pauseHead     = "\t\t// --- 暂停与恢复判定（#172）---"
		// showFreeze、showRecord、showLyricsEnd 在其后的时长补发 resendDuration 里另有同样的原文（#277）；改写只替换第一处，即 showLyrics 的。
		showReset     = "\t\tcurrentLyrics = lines\n\t\tlastLineIdx = -1\n"
		showPos       = "pos := player.LivePosition(baseSec, at, time.Now(), !isPaused, currentDurationSec)"
		showFreeze    = "\t\tif isPaused {\n\t\t\trepausePos = pos\n\t\t\trepausePending = !p.emitFrozenPause(repausePos, currentDurationSec)\n\t\t}\n"
		showRecord    = "\t\t\trepausePending = !p.emitFrozenPause(repausePos, currentDurationSec)\n\t\t}\n\t}\n"
		showLyricsEnd = "\t\t\t\tCount: len(items), Lyrics: items,\n\t\t\t})\n"
		showNoLyrics  = "p.emitNoLyrics(currentTitle, currentDurationSec, pos, prog, lyricSt.hint())"
		showEarly     = "\t\tif undecided && len(currentLyrics) == 0 {\n\t\t\treturn\n\t\t}\n"
		showNoLyrIf   = "if len(lines) == 0 && !undecided {"
		showUndecided = "lyricsUndecided(lines, lyricsPending, lyricSt.source(), lyricSt.undecided())"
		retryBlock    = "\t\tif repausePending && isPaused {\n\t\t\trepausePending = !p.emitFrozenPause(repausePos, currentDurationSec)\n\t\t}\n"
		frozenTry     = "return p.TryEmit(player.EventPlaybackPause,"
		claimClear    = "\t\t\tisPaused = false\n\t\t\trepausePending = false\n\t\t\tjudge.resume.reset()\n"
		resumeClear   = "\t\t\tisPaused = false\n\t\t\trepausePending = false\n\t\t\tanchorTime = sampleTime\n"
		timeoutDetail = `log.Detail("Lyric backfill timed out`
		deferCancel   = "\tdefer cancel()\n"
		fillUp        = "\t\t\t\t\tif !assocKey.hasIDs() {\n"
		fillIDs       = "\t\t\t\t\t\tassocKey.songID, assocKey.songMid = sid, smid\n"
		claimLine     = "\t\t\tlastName = meta.Name\n\t\t\tlastLineIdx = -1\n"
		// 同一首重开（#218 设计 §6.8「重开」、#245 增补设计 §3.3）
		usableLine     = "\t\tloadUsable := mem.Offsets().PlayState.loadingUsable(judge.bad, pollInterval)\n"
		onceLine       = "\t\treopenedThisTick := false\n"
		loadStepCall   = "loadOpen.step(mem.Offsets().PlayState, meta.PlayState, meta.PlayStateOK, sampleTime)"
		loadCondText   = "reopenG.shouldReopenByLoading(loadUsable, edge, meta.Name, lastName, assocKey.hasIDs()) && !reopenedThisTick"
		fallbackCondTx = "!reopenedThisTick && reopenG.shouldReopenByFallback(false, meta.Name, lastName, assocKey.hasIDs())"
		loadHead       = "\t\tif edge := " + loadStepCall + "; " + loadCondText + " {\n"
		fallbackElse   = " else if " + fallbackCondTx + " {\n\t\t\treopenedThisTick = true\n\t\t\treopenSong(false, meta.ProgressMs)\n\t\t}"
		loadIf         = loadHead + "\t\t\treopenedThisTick = true\n\t\t\treopenSong(true, meta.ProgressMs)\n\t\t}" + fallbackElse + "\n"
		heldBlock      = "\t\tif held {\n\t\t\tcontinue\n\t\t}\n"
		holdHead       = "\t\t// --- 换歌前进度归零的暂扣（#202）---"
		holdIf         = "\t\t\t\tif reopenG.shouldReopenByFallback(released && meta.ProgressMs < lastMemProgress, meta.Name, lastName, assocKey.hasIDs()) && !reopenedThisTick {\n\t\t\t\t\treopenedThisTick = true\n\t\t\t\t\treopenSong(false, meta.ProgressMs)\n\t\t\t\t}\n"
		resumeReopenIf = "\t\t\tif reopenG.shouldReopenByFallback(anchorProgressMs < switchStartBandMs, meta.Name, lastName, assocKey.hasIDs()) && !reopenedThisTick {\n\t\t\t\treopenedThisTick = true\n\t\t\t\treopenSong(false, anchorProgressMs)\n\t\t\t}\n"
		seekIf         = "\t\t\tif seekDetected {\n"
		changeHead     = "\t\t// --- 快速计时器锚点更新 + seek 检测 ---"
		reopenNoteLine = "\t\treopenG.noteReopen(progressMs)\n"
		reopenInc      = "\t\tassocKey.reopen++\n"
		reopenedLine   = "\t\tlyricSt.reopened(assocKey.reopen)\n"
		reopenSubmit   = "\t\treader.Submit(assocKey)\n\t\tif byLoading {\n"
		reopenDecl     = "\tvar reopenG reopenGuard // 同一首重开的统一跨拍守卫（#245），协调 R1/R2/R3 触发与去重\n"
		claimGuardRst  = "\t\t\treopenG.reset()\n"
		pauseGuardRst  = "\t\t\treopenG.onPause()\n"
		pausedSeekBody = "\t\t\trepausePos = float32(anchorProgressMs) / 1000.0\n"
		stepProgLine   = "\t\treopenG.stepProgress(meta.ProgressMs, held, loadOpen.loading)\n"
		pollLine       = "\tpollInterval := EffectivePollInterval(p.pollMs)\n"
		stepClassify   = "loading := rawOK && spec.classify(raw) == stateLoading"
		judgeClassify  = "v.st = in.spec.classify(in.raw)"
		// 详情结果的交接（#218 第 4 版，设计 §6.4 第 2 步「交接」）
		exhaustIf  = "\t\t\t\tif k, ok := exhaustDetail(assocKey); ok {\n\t\t\t\t\tassocKey = k\n\t\t\t\t\treader.Submit(assocKey)\n\t\t\t\t}\n"
		giveUpCase = "\t\t\tcase backfillGiveUp:\n"
		holdCase   = "\t\t\tcase backfillHold:\n"
		fillClear  = "\t\t\t\t\t\tassocKey.detail = songDetail{}\n"
		// 改名证据与载入段的记录（#218 第 5 版，设计 §6.8「改名证据」）
		prevLine    = "\t\t\tprevLocal := lyricSt.localPath()\n"
		claimEvLine = "\t\t\trenamed := loadOpen.claim(loadUsable, mem.Offsets().PlayState, pollInterval)\n"
		logEvLine   = "\t\t\tlogRenameEvidence(prevLocal, renamed)\n"
		resetLine   = "\t\t\tlyricSt.reset(assocKey.gen, reader.LocalCheckPossible(), sampleTime.Add(localDecideWindow))\n"
		excludeExpr = "excludeLocal: excludeFor(prevLocal, renamed)"
		missedLine  = "\t\t\tloadOpen.missed() // 这一拍没有读到播放状态：改名证据不成立（设计 §6.8「改名证据」）\n"
		newEdgeLine = "\tloadOpen := newLoadEdge(pollInterval)"
	)
	nowStep := func(block string) string { return strings.Replace(block, ", sampleTime)", ", time.Now())", 1) }
	cases := []struct {
		name   string
		mutate func(string) string
		needle string // 改写依赖的原文
	}{
		{"去掉 defer cancel()", replace(deferCancel, ""), deferCancel},
		{"每拍接收改成不带 default（takeResult 去掉 default）", replace(takeDefault, "\t}\n\treturn lines, changed\n"), takeDefault},
		{"takeResult 循环取完", func(s string) string {
			s = strings.Replace(s, "\tselect {\n\tcase res := <-results:", "\tfor len(results) > 0 {\n\tselect {\n\tcase res := <-results:", 1)
			return strings.Replace(s, takeDefault, "\tdefault:\n\t}\n\t}\n\treturn lines, changed\n", 1)
		}, takeDefault},
		{"每拍改为直接接收结果通道", replace(drainTake, "\t\tres := <-reader.Results()\n\t\tlines, changed := lyricSt.apply(res, assocKey.hasIDs(), offsetSec)\n"), drainTake},
		{"每拍的实参不看编号", replace(drainTake, strings.Replace(drainTake, "assocKey.hasIDs()", "true", 1)), drainTake},
		{"每拍在认领之前也取", replace(tickBlock, strings.Replace(tickBlock, `lastName != ""`, "true", 1)), tickBlock},
		{"每拍取结果挪到暂停检测之前", move(tickBlock, pauseHead, false), tickBlock},
		{"每拍换词时取封面", replace(drainShow, drainShow+"\t\t\t_, _ = fetchCoverURL(ctx, assocKey.songID, assocKey.songMid)\n"), drainShow},
		{"每拍换词时结束补取", replace(drainShow, drainShow+"\t\t\tlyricsPending = lyricSt.source() != srcLocal\n"), drainShow},
		// 换歌分支（#220 设计 §6.4）
		{"换歌分支 Submit 挪到发起认领尝试之后", func(s string) string {
			s = strings.Replace(s, claimSubmit, "\t\t\tlyricStart := time.Now()\n", 1)
			return strings.Replace(s, claimStart, claimStart+"\t\t\t\treader.Submit(assocKey)\n", 1)
		}, claimSubmit},
		{"换歌分支 gen 不加一", replace("gen: assocKey.gen + 1,", "gen: assocKey.gen,"), "gen: assocKey.gen + 1,"},
		{"换歌分支 prevLocal 挪到 reset 之后", move(prevLine, resetLine, true), prevLine},
		{"换歌分支在认领拍同步取词", replace(claimStart, "\t\t\t\t_, _, _, _ = fetchLRC(ctx, meta.SongID, meta.SongMid, cookie, meta.DurationMs)\n"+claimStart), claimStart},
		{"换歌分支在认领拍交接详情", replace(claimStart, claimStart+
			"\t\t\t\tif k, ok := applyDetail(assocKey, meta.SongID, meta.SongMid, songDetail{}); ok {\n\t\t\t\t\tassocKey = k\n\t\t\t\t\treader.Submit(assocKey)\n\t\t\t\t}\n"), claimStart},
		{"换歌分支存在线原始行", replace(claimTitle, claimTitle+"\t\t\tlyricSt.setOnlineRaw(nil)\n"), claimTitle},
		{"换歌分支取读取者结果", replace(claimTitle, claimTitle+"\t\t\t_, _ = takeResult(&lyricSt, reader.Results(), assocKey.hasIDs(), offsetSec)\n"), claimTitle},
		{"换歌分支编号缺位时不登记「无」", replace(claimNoIDs, ""), claimNoIDs},
		{"换歌分支编号就绪也登记（V20 的写法）", replace(claimStart, "\t\t\t\tlyricSt.refresh(assocKey.hasIDs(), offsetSec)\n"+claimStart), claimStart},
		{"换歌分支 refresh 挪到编号分流之前", func(s string) string {
			s = strings.Replace(s, claimNoIDs, "", 1)
			return strings.Replace(s, claimTitle, claimTitle+"\t\t\tlyricSt.refresh(assocKey.hasIDs(), offsetSec)\n", 1)
		}, claimNoIDs},
		{"换歌分支漏 lyricSt.setTitle", replace(claimTitle, ""), claimTitle},
		{"换歌分支 setTitle 挪进编号就绪一支", func(s string) string {
			s = strings.Replace(s, claimTitle, "", 1)
			return strings.Replace(s, claimStart, "\t\t\t\tlyricSt.setTitle(meta.Name + \" - \" + meta.Singer)\n"+claimStart, 1)
		}, claimTitle},
		{"换歌分支 setTitle 挪到 reset 之前", move(claimTitle, resetLine, false), claimTitle},
		{"换歌分支另发 emitNoLyrics", replace(claimStart, claimStart+"\t\t\t\tp.emitNoLyrics(title, currentDurationSec, playTimeSec, progress, lyricSt.hint())\n"), claimStart},
		{"换歌分支宣告的 all_lyrics 带上歌词", replace(claimEmptyAll, "\t\t\t\tLyrics:   toLyricLines(currentLyrics, offsetSec), Count: len(currentLyrics),\n"), claimEmptyAll},
		{"换歌分支放回 pendingCover.reset()", replace(claimGuardRst, "\t\t\tpendingCover.reset()\n"+claimGuardRst), claimGuardRst},
		{"换歌分支 lyricsPending 改回先置假", replace(claimPending, "\t\t\tlyricsPending = false\n"), claimPending},
		// 补取块
		{"补取块 Submit 挪到发起补取尝试之后", func(s string) string {
			s = strings.Replace(s, fillSubmit, "", 1)
			return strings.Replace(s, fillStartEnd, fillStartEnd+"\t\t\t\t\treader.Submit(assocKey)\n", 1)
		}, fillSubmit},
		{"补取超时一律 Warn", replace(timeoutDetail, `log.Warn("Lyric backfill timed out`), timeoutDetail},
		{"补取块每次重试都原地提交", replace(fillUp, "\t\t\t\t\tif true {\n"), fillUp},
		// 取词结果落地（#220 设计 §6.5）
		{"落地只在有变化时发", replace(landShowIf, "\t\tif changed {\n"), landShowIf},
		{"落地一律重发（V9 的写法）", replace(landShowIf, "\t\tif true {\n"), landShowIf},
		{"落地无变化时不以当前显示重发", replace(landKeep, ""), landKeep},
		{"落地绕过 showLyrics 直接发", replace(landShow, "\t\t\tp.emitNoLyrics(currentTitle, currentDurationSec, 0, 0, \"\")\n"), landShow},
		{"落地按本拍读数而非锚点发出", replace(landShow, "\t\t\tshowLyrics(shown, float32(lastMemProgress)/1000.0, time.Now())\n"), landShow},
		{"落地采纳关联即另置 lyricsPending", replace(landAdopt, landAdopt+"\t\t\tlyricsPending = false\n"), landAdopt},
		{"落地漏存在线原始行", replace(landSetRaw, ""), landSetRaw},
		{"落地 if 去掉 else if expireWait", replace(landExpire, ""), landExpire},
		{"落地 expireWait 改传 sampleTime 而非 time.Now()", replace(landExpire, strings.Replace(landExpire, "time.Now()", "sampleTime", 1)), landExpire},
		{"落地漏调 lyricSt.setOnlineTitle", replace(landSetTitle, ""), landSetTitle},
		{"落地 setOnlineTitle 挪到 setOnlineRaw 之后", move(landSetTitle, landSetRaw, true), landSetTitle},
		{"落地 setOnlineTitle 误传冻结标题 currentTitle", replace(landSetTitle, "\t\tlyricSt.setOnlineTitle(currentTitle)\n"), landSetTitle},
		// showLyrics 与暂停中补发
		{"showLyrics 删掉 lastLineIdx = -1", replace(showReset, "\t\tcurrentLyrics = lines\n"), showReset},
		{"showLyrics 位置不看暂停", replace(showPos, strings.Replace(showPos, "!isPaused", "true", 1)), showPos},
		{"showLyrics 不再冻结", replace(showFreeze, ""), showFreeze},
		{"showLyrics 只在有歌词一支冻结", move(showFreeze, showLyricsEnd, true), showFreeze},
		{"showLyrics 冻结在锚点而非 all_lyrics 的位置", replace("\t\t\trepausePos = pos\n", "\t\t\trepausePos = float32(anchorProgressMs) / 1000.0\n"), "\t\t\trepausePos = pos\n"},
		{"showLyrics 补发入队失败不记", replace(showRecord, "\t\t\tp.emitFrozenPause(repausePos, currentDurationSec)\n\t\t}\n\t}\n"), showRecord},
		{"emitFrozenPause 改用会静默丢弃的 Emit", replace(frozenTry, "p.Emit(player.EventPlaybackPause,"), frozenTry},
		{"入队失败不再试", replace(retryBlock, ""), retryBlock},
		{"再试不看是否仍在暂停", replace(retryBlock, strings.Replace(retryBlock, "repausePending && isPaused", "repausePending", 1)), retryBlock},
		{"再试改用锚点位置", replace(retryBlock, strings.Replace(retryBlock, "emitFrozenPause(repausePos,", "emitFrozenPause(float32(anchorProgressMs)/1000.0,", 1)), retryBlock},
		{"再试挪到暂停检测之前", move(retryBlock, pauseHead, false), retryBlock},
		{"换歌时不清待补发", replace(claimClear, "\t\t\tisPaused = false\n\t\t\tjudge.resume.reset()\n"), claimClear},
		{"恢复时不清待补发", replace(resumeClear, "\t\t\tisPaused = false\n\t\t\tanchorTime = sampleTime\n"), resumeClear},
		{"未有结论时显示为空也发", replace(showEarly, ""), showEarly},
		{"未有结论时也发 index:-1", replace(showNoLyrIf, "if len(lines) == 0 {"), showNoLyrIf},
		{"未有结论不看补取", replace(showUndecided, "lyricsUndecided(lines, false, lyricSt.source(), lyricSt.undecided())"), showUndecided},
		{"showLyrics 无歌词一支的位置不取 pos", replace(showNoLyrics, strings.Replace(showNoLyrics, "pos, prog", "0, prog", 1)), showNoLyrics},
		{"showLyrics 里取封面", replace(showReset, showReset+"\t\t_, _ = fetchCoverURL(ctx, assocKey.songID, assocKey.songMid)\n"), showReset},
		{"takeResult 不经 apply", replace("st.apply(res, songHasIDs, offsetSec)", "st.refresh(songHasIDs, offsetSec)"), "st.apply(res, songHasIDs, offsetSec)"},
		{"换歌分支不重置行号", replace(claimLine, "\t\t\tlastName = meta.Name\n"), claimLine},
		// 读当前歌曲记录只在读取者里
		{"runSession 直接扫当前歌曲记录", replace(pollLine, "\t_, _, _ = scanRecord(memSource{}, nil, recordScanLimits, nil)\n"+pollLine), pollLine},
		{"runSession 直接读 Struct1 的前缀", replace(pollLine, "\t_, _, _, _ = readSongPrefix(memSource{}, 0, mem.Offsets())\n"+pollLine), pollLine},
		{"runSession 直接读当前歌曲网址指针链", replace(pollLine, "\t_, _ = readURLChain(memSource{}, 0)\n"+pollLine), pollLine},
		// 同一首重开：R1 载入支（拍首）
		{"载入那处挪到 hold.step 之后", move(loadIf, heldBlock, true), loadIf},
		{"载入那处挪到换歌检测之后、暂扣之前", move(loadIf, holdHead, false), loadIf},
		{"载入支去掉歌名相等（实参）", replace("edge, meta.Name, lastName,", "edge, lastName, lastName,"), "edge, meta.Name, lastName,"},
		{"载入支去掉编号已知（实参）", replace(loadIf, strings.Replace(loadIf, "assocKey.hasIDs()", "true", 1)), loadIf},
		{"载入支去掉 loadUsable", replace(loadIf, strings.Replace(loadIf, "shouldReopenByLoading(loadUsable,", "shouldReopenByLoading(true,", 1)), loadIf},
		{"载入支短路跳查 shouldReopenByLoading（拍首）", replace(loadIf, strings.Replace(loadIf, loadCondText, "!reopenedThisTick && reopenG.shouldReopenByLoading(loadUsable, edge, meta.Name, lastName, assocKey.hasIDs())", 1)), loadIf},
		{"载入支自写取值而不经 step", replace(loadHead, strings.Replace(loadHead, loadStepCall, "meta.PlayStateOK && meta.PlayState == 2", 1)), loadHead},
		{"载入支的条件里自写取值", replace(loadHead, strings.Replace(loadHead, "shouldReopenByLoading(loadUsable, edge,", "shouldReopenByLoading(loadUsable, meta.PlayState == 2,", 1)), loadHead},
		{"loadOpen.step 只在载入信号可用时调用", replace(loadIf, "\t\tif loadUsable {\n"+loadIf+"\t\t}\n"), loadIf},
		{"换歌分支放回取词之后重读的载入支", replace(claimStart, claimStart+
			"\t\t\t\tif edge := "+loadStepCall+"; "+loadCondText+" {\n\t\t\t\t\treopenedThisTick = true\n\t\t\t\t\treopenSong(true, meta.ProgressMs)\n\t\t\t\t}\n"), claimStart},
		// 同一首重开：每拍至多写入一次
		{"去掉本拍一次的约束（拍首载入支）", replace(loadIf, strings.Replace(loadIf, " && !reopenedThisTick", "", 1)), loadIf},
		{"去掉 reopenedThisTick（声明、条件与置真全删）", func(s string) string {
			s = strings.Replace(s, onceLine, "", 1)
			s = strings.ReplaceAll(s, " && !reopenedThisTick", "")
			s = strings.ReplaceAll(s, "!reopenedThisTick && ", "")
			for _, ind := range []string{"\t\t\t", "\t\t\t\t", "\t\t\t\t\t", "\t\t\t\t\t\t", "\t\t\t\t\t\t\t"} {
				s = strings.ReplaceAll(s, ind+"reopenedThisTick = true\n", "")
			}
			return s
		}, onceLine},
		{"去掉本拍一次的约束（R2 暂扣支）", replace(holdIf, strings.Replace(holdIf, " && !reopenedThisTick", "", 1)), holdIf},
		{"去掉本拍一次的约束（R3 恢复支）", replace(resumeReopenIf, strings.Replace(resumeReopenIf, " && !reopenedThisTick", "", 1)), resumeReopenIf},
		{"去掉拍首占位串挂起兜底兑现（else if）", replace(fallbackElse, ""), fallbackElse},
		{"拍首占位串挂起兜底漏 !reopenedThisTick", replace(fallbackElse, strings.Replace(fallbackElse, "!reopenedThisTick && ", "", 1)), fallbackElse},
		{"拍首占位串挂起兜底不核对 meta.Name", replace(fallbackElse, strings.Replace(fallbackElse, "false, meta.Name, lastName", "false, lastName, lastName", 1)), fallbackElse},
		{"拍中途清掉本拍已写", replace(changeHead, "\t\treopenedThisTick = false\n"+changeHead), changeHead},
		{"不声明本拍已写、改用循环外的变量", replace(onceLine, ""), onceLine},
		{"loadEdge.step 不经 classify", replace(stepClassify, "loading := rawOK && raw == 2"), stepClassify},
		{"judgeTick 不经 classify", replace(judgeClassify, "v.st = classifyRaw(in.spec, in.raw)"), judgeClassify},
		{"loadUsable 不看本会话是否判不可信", replace(usableLine, strings.Replace(usableLine, "judge.bad", "false", 1)), usableLine},
		{"变化分支之前重算 loadUsable", replace(changeHead, "\t\tloadUsable = len(mem.Offsets().PlayState.Loading) > 0\n"+changeHead), changeHead},
		// 同一首重开：#245 R2 暂扣支、R3 暂停恢复支、reopenGuard 声明与三处复位
		{"R2 暂扣支放回 !loadUsable 封锁", replace(holdIf, strings.Replace(holdIf, "released && meta.ProgressMs < lastMemProgress", "!loadUsable && released && meta.ProgressMs < lastMemProgress", 1)), holdIf},
		{"R2 暂扣支绕过 shouldReopenByFallback 不查歌名", replace(holdIf, "\t\t\t\tif !reopenedThisTick && !reopenG.consumed && released && meta.ProgressMs < lastMemProgress && assocKey.hasIDs() {\n\t\t\t\t\treopenedThisTick = true\n\t\t\t\t\treopenSong(false, meta.ProgressMs)\n\t\t\t\t}\n"), holdIf},
		{"R2 暂扣支短路跳查 shouldReopenByFallback", replace(holdIf, "\t\t\t\tif !reopenedThisTick && reopenG.shouldReopenByFallback(released && meta.ProgressMs < lastMemProgress, meta.Name, lastName, assocKey.hasIDs()) {\n\t\t\t\t\treopenedThisTick = true\n\t\t\t\t\treopenSong(false, meta.ProgressMs)\n\t\t\t\t}\n"), holdIf},
		{"R2 暂扣支去掉 released", replace(holdIf, strings.Replace(holdIf, "released && ", "", 1)), holdIf},
		{"R2 暂扣支挪出 if seekDetected", move(holdIf, seekIf, false), holdIf},
		{"漏 R3 暂停恢复支", replace(resumeReopenIf, ""), resumeReopenIf},
		{"R3 暂停恢复支绕过 shouldReopenByFallback 不查歌名", replace(resumeReopenIf, "\t\t\tif !reopenedThisTick && !reopenG.consumed && anchorProgressMs < switchStartBandMs && assocKey.hasIDs() {\n\t\t\t\treopenedThisTick = true\n\t\t\t\treopenSong(false, anchorProgressMs)\n\t\t\t}\n"), resumeReopenIf},
		{"R3 暂停恢复支短路跳查 shouldReopenByFallback", replace(resumeReopenIf, "\t\t\tif !reopenedThisTick && reopenG.shouldReopenByFallback(anchorProgressMs < switchStartBandMs, meta.Name, lastName, assocKey.hasIDs()) {\n\t\t\t\treopenedThisTick = true\n\t\t\t\treopenSong(false, anchorProgressMs)\n\t\t\t}\n"), resumeReopenIf},
		{"R3 暂停恢复支漏开头带限制", replace(resumeReopenIf, strings.Replace(resumeReopenIf, "anchorProgressMs < switchStartBandMs", "true", 1)), resumeReopenIf},
		{"R3 暂停恢复支漏 assocKey.hasIDs()", replace(resumeReopenIf, strings.Replace(resumeReopenIf, "assocKey.hasIDs()", "true", 1)), resumeReopenIf},
		{"R3 暂停恢复支挪出 if v.resume", move(resumeReopenIf, retryBlock, false), resumeReopenIf},
		{"换歌漏 reopenG.reset()", replace(claimGuardRst, ""), claimGuardRst},
		{"换歌 reopenG.reset() 挪出换歌分支", move(claimGuardRst, holdHead, false), claimGuardRst},
		{"if v.pause 漏 reopenG.onPause()", replace(pauseGuardRst, ""), pauseGuardRst},
		{"在 if v.pausedSeek 里误调 reopenG.onPause()", replace(pausedSeekBody, "\t\t\treopenG.onPause()\n"+pausedSeekBody), pausedSeekBody},
		{"在 hold.step 开启暂扣处误调 reopenG.onPause()", replace(heldBlock, "\t\tif held {\n\t\t\treopenG.onPause()\n\t\t\tcontinue\n\t\t}\n"), heldBlock},
		{"漏 reopenG.stepProgress", replace(stepProgLine, ""), stepProgLine},
		{"reopenG.stepProgress 挪到暂停检测之前", move(stepProgLine, pauseHead, false), stepProgLine},
		{"reopenG.stepProgress 漏传 loadOpen.loading", replace(stepProgLine, "\t\treopenG.stepProgress(meta.ProgressMs, held, false)\n"), stepProgLine},
		{"循环体内另声明 reopenG 遮蔽跨拍守卫", replace(onceLine, "\t\tvar reopenG reopenGuard\n"+onceLine), onceLine},
		{"reopenG 声明挪到 reopenSong 之后", move(reopenDecl, pollLine, false), reopenDecl},
		{"残留旧死函数 reopenByLoading", replace("func movedWindow(", "func reopenByLoading() {}\nfunc movedWindow("), "func movedWindow("},
		// 同一首重开：reopenSong
		{"reopenSong 漏 reopenG.noteReopen", replace(reopenNoteLine, ""), reopenNoteLine},
		{"去掉 reopen++", replace(reopenInc, ""), reopenInc},
		{"reopen++ 改为 gen++", replace(reopenInc, "\t\tassocKey.gen++\n"), reopenInc},
		{"闭包里加一次 reset", replace(reopenedLine, reopenedLine+"\t\tlyricSt.reset(assocKey.gen, false, time.Time{})\n"), reopenedLine},
		{"闭包里以 reset 代替 reopened", replace(reopenedLine, "\t\tlyricSt.reset(assocKey.gen, false, time.Time{})\n"), reopenedLine},
		{"漏掉 reopened", replace(reopenedLine, ""), reopenedLine},
		{"漏掉写入读取者", replace(reopenSubmit, "\t\tif byLoading {\n"), reopenSubmit},
		{"写入挪到 reopened 之前", replace(reopenedLine+reopenSubmit, "\t\treader.Submit(assocKey)\n"+reopenedLine+"\t\tif byLoading {\n"), reopenedLine + reopenSubmit},
		{"reopenSong 多一处调用", replace(claimSubmit, claimSubmit+"\t\t\treopenSong(true, 0)\n"), claimSubmit},
		// gen 加一时 reopen 归零（换歌分支）
		{"换歌分支的 songKey 沿用 reopen", replace("songKey{gen: assocKey.gen + 1, ", "songKey{gen: assocKey.gen + 1, reopen: assocKey.reopen, "), "songKey{gen: assocKey.gen + 1, "},
		// 详情结果的交接（#218 第 4 版；#220 起随封面结果落地）
		{"去掉封面结果的详情写入", replace(landHandoff, ""), landHandoff},
		{"封面结果的详情写入挪到 noteDetail 之后", move(landHandoff, landNote, true), landHandoff},
		{"封面结果 applyDetail 的所查编号换成 assocKey 自己的", replace(landApply, "applyDetail(assocKey, assocKey.songID, assocKey.songMid, m.det)"), landApply},
		{"封面结果去掉 if、每次都写入", replace(landHandoff, "\t\t\tassocKey, _ = "+landApply+"\n\t\t\treader.Submit(assocKey)\n"), landHandoff},
		{"封面结果的 noteDetail 所查编号换成 assocKey 自己的", replace(landNote, "\t\t\tnoteDetail(assocKey.songID, assocKey.songMid, m.det)\n"), landNote},
		{"漏掉补取尝试封面结果之后的 exhaustDetail", replace(landExhaust, ""), landExhaust},
		{"补取尝试的 exhaustDetail 挪到 applyDetail 之前", move(landExhaust, landHandoff, false), landExhaust},
		{"exhaustDetail 不看 o.fill（认领尝试也写）", replace(landExhaust,
			"\t\t\tif k, ok := exhaustDetail(assocKey); ok {\n\t\t\t\tassocKey = k\n\t\t\t\treader.Submit(assocKey)\n\t\t\t}\n"), landExhaust},
		{"补取尝试封面结果之后不经 exhaustDetail 直接写已失败", replace(landExhaust,
			"\t\t\tif o.fill && assocKey.detail.state == detailNone {\n\t\t\t\tassocKey.detail = songDetail{state: detailFailed}\n\t\t\t\treader.Submit(assocKey)\n\t\t\t}\n"), landExhaust},
		{"漏掉 case backfillGiveUp 的写入", replaceAfter(giveUpCase, exhaustIf, ""), giveUpCase},
		{"漏掉 case backfillHold 的写入", replaceAfter(holdCase, exhaustIf, ""), holdCase},
		{"backfillHold 里不经 exhaustDetail 直接写已失败", replaceAfter(holdCase, exhaustIf,
			"\t\t\t\tassocKey.detail = songDetail{state: detailFailed}\n\t\t\t\treader.Submit(assocKey)\n"), holdCase},
		{"为补全另加一次 fetchCoverURL", replace(fillStart, "\t\t\t\t\tif _, d := fetchCoverURL(ctx, sid, smid); d.state == detailGot {\n"+
			"\t\t\t\t\t\tassocKey.detail = d\n\t\t\t\t\t}\n"+fillStart), fillStart},
		{"每拍取结果时调用 fetchSongMidByID", replace(drainShow, drainShow+"\t\t\t_, _ = fetchSongMidByID(assocKey.songID)\n"), drainShow},
		{"补取块编号由缺到有时不清详情结果", replace(fillClear, ""), fillClear},
		// 改名证据与载入段的记录（#218 第 5 版）
		{"claim 的 loadUsable 换成 true", replace(claimEvLine, strings.Replace(claimEvLine, "claim(loadUsable,", "claim(true,", 1)), claimEvLine},
		{"claim 的 pollInterval 换成 0", replace(claimEvLine, strings.Replace(claimEvLine, ", pollInterval)", ", 0)", 1)), claimEvLine},
		{"claim 挪进补取块编号由缺到有的那一支", move(claimEvLine, fillSubmit, false), claimEvLine},
		{"claim 挪进 reopenSong 闭包", move(claimEvLine, reopenedLine, false), claimEvLine},
		{"换歌分支调两次 claim", replace(claimEvLine, claimEvLine+strings.Replace(claimEvLine, ":=", "=", 1)), claimEvLine},
		{"excludeLocal 写成 lyricSt.localPath()", replace(claimKey, strings.Replace(claimKey, excludeExpr, "excludeLocal: lyricSt.localPath()", 1)), claimKey},
		{"excludeLocal 写成空串", replace(claimKey, strings.Replace(claimKey, excludeExpr, `excludeLocal: ""`, 1)), claimKey},
		{"去掉 logRenameEvidence", replace(logEvLine, ""), logEvLine},
		{"元数据读失败的分支去掉 missed", replace(missedLine, ""), missedLine},
		{"missed 挪到 continue 之后", replace(missedLine+errDrainIf+"\t\t\tcontinue\n", errDrainIf+"\t\t\tcontinue\n"+missedLine), missedLine + errDrainIf + "\t\t\tcontinue\n"},
		{"另建一个 loadEdge 实例求证据", replace(claimEvLine, "\t\t\tvar lw loadEdge\n"+strings.Replace(claimEvLine, "loadOpen.claim(", "lw.claim(", 1)), claimEvLine},
		{"拍首的 step 改传 time.Now()", replace(loadIf, nowStep(loadIf)), loadIf},
		{"loadOpen 改回 var loadOpen loadEdge", replace(newEdgeLine, "\tvar loadOpen loadEdge"), newEdgeLine},
		{"补取块编号由缺到有时清掉 excludeLocal", replace(fillClear, fillClear+"\t\t\t\t\t\tassocKey.excludeLocal = \"\"\n"), fillClear},
		// #248：同首补齐编号保留本地认定 + 首轮本地认定未决窗
		{"换歌分支 reset 不看 LocalCheckPossible", replace(resetLine, "\t\t\tlyricSt.reset(assocKey.gen, false, sampleTime.Add(localDecideWindow))\n"), resetLine},
		{"换歌分支 reset 不设 localDecideWindow 截止", replace(resetLine, "\t\t\tlyricSt.reset(assocKey.gen, reader.LocalCheckPossible(), time.Time{})\n"), resetLine},
		{"补取块放回 assocKey.gen++", replace(fillIDs, "\t\t\t\t\t\tassocKey.gen++\n"+fillIDs), fillIDs},
		{"补取块放回 assocKey.reopen = 0", replace(fillIDs, "\t\t\t\t\t\tassocKey.reopen = 0\n"+fillIDs), fillIDs},
		{"补取块放回 lyricSt.reset", replace(fillSubmit, "\t\t\t\t\t\tlyricSt.reset(assocKey.gen, false, time.Time{})\n"+fillSubmit), fillSubmit},
		{"补取块漏更新 assocKey.songID, assocKey.songMid", replace(fillIDs, ""), fillIDs},
		{"showLyrics 未有结论不看 lyricSt.undecided()", replace(showUndecided, "lyricsUndecided(lines, lyricsPending, lyricSt.source(), false)"), showUndecided},
		{"每拍删掉 lyricSt.expireWait", replace(drainExpire, ""), drainExpire},
		{"每拍 expireWait 移出 if !changed", replace(drainExpire, "\t\tlines, changed = lyricSt.expireWait(now, assocKey.hasIDs(), offsetSec)\n"), drainExpire},
		{"每拍 expireWait 挪到 takeResult 之前", move(drainExpire, drainTake, false), drainExpire},
		{"每拍 expireWait 另加一处 showLyrics", replace(drainExpire, "\t\tif !changed {\n\t\t\tif lines, changed = lyricSt.expireWait(now, assocKey.hasIDs(), offsetSec); changed {\n"+drainShow+"\t\t\t}\n\t\t}\n"), drainExpire},
		{"每拍取结果块起封面下载", replace(drainShow, drainShow+"\t\t\tp.startCover(realQQCoverOps, coverGen, currentCoverURL, currentName, currentSinger, currentTitle)\n"), drainShow},
		// #248（全分支终审 P2 修复）：未决期间缩短轮询休眠、读失败拍解除未决
		{"轮询顶部改回 time.Sleep(pollInterval)", replace(pollSleepIf, "\t\ttime.Sleep(pollInterval)\n"), pollSleepIf},
		{"轮询顶部 sleepOrStop 传 pollInterval 不调 lyricSt.pollSleep", replace(pollSleepIf, "\t\tif p.sleepOrStop(pollInterval) {\n\t\t\treturn\n\t\t}\n"), pollSleepIf},
		{"sleepOrStop 改回 time.After 不释放 timer", replace(sleepStopBody, "\tselect {\n\tcase <-p.StopCh:\n\t\treturn true\n\tcase <-time.After(d):\n\t\treturn false\n\t}\n"), sleepStopBody},
		{"sleepOrStop 的 StopCh 分支漏 t.Stop()", replace(sleepStopBody, strings.Replace(sleepStopBody, "\t\tt.Stop()\n", "", 1)), sleepStopBody},
		{"ReadAllMetadata 失败分支去掉未决 drainAssoc", replace(errDrainIf, ""), errDrainIf},
		{"ReadAllMetadata 失败分支未决 drainAssoc 漏查 lyricSt.undecided()", replace(errDrainIf, strings.Replace(errDrainIf, " && lyricSt.undecided()", "", 1)), errDrainIf},
		{"ReadAllMetadata 失败分支未决 drainAssoc 漏查 lastName", replace(errDrainIf, strings.Replace(errDrainIf, `lastName != "" && `, "", 1)), errDrainIf},
		{"每拍尾部 drainAssoc 改回传 sampleTime 而非 time.Now()", replace(tickBlock, strings.Replace(tickBlock, "drainAssoc(time.Now())", "drainAssoc(sampleTime)", 1)), tickBlock},
		// #231 B4：纯音乐提示语 hint 透传
		{"showLyrics emitNoLyrics 漏传 lyricSt.hint()", replace(showNoLyrics, `p.emitNoLyrics(currentTitle, currentDurationSec, pos, prog, "")`), showNoLyrics},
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
			real := 0 // 报出的接线问题，不算解析失败与门禁失效
			probs := assocWiringProblems(mutated)
			for _, p := range probs {
				if !strings.HasPrefix(p, "解析失败") && !strings.Contains(p, "门禁失效") {
					real++
				}
			}
			if real == 0 {
				t.Fatalf("门禁没有报出这处改写的接线问题：%q", probs)
			}
		})
	}
}
