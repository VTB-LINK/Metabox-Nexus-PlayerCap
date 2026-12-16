// Package procscan 发现在跑的播放器进程：Toolhelp 快照枚举、同名集合里的主进程定位、
// PID 身份复核（防复用 TOCTOU）。MainPID/Proc 无 windows 依赖，纯 Go 可测；
// 快照枚举与身份复核在 procscan_windows.go，进程名清单在 names_windows.go。
package procscan

import "strings"

// Proc 是进程快照里的一条记录。
type Proc struct {
	PID  uint32
	Name string
	PPID uint32
	// CreateTime 为进程创建时间（Windows 文件时间纳秒）。
	// Phase 1 未逐进程采集（避免每 tick 全表 OpenProcess）；如需按创建时间强化 PID 复用防护，由调用方对候选 PID 单独取。
	CreateTime int64
}

// matchesAny 报告 target 是否精确匹配 names 中任一非空项（大小写不敏感）。
func matchesAny(target string, names []string) bool {
	for _, n := range names {
		if n != "" && strings.EqualFold(target, n) {
			return true
		}
	}
	return false
}

// MainPIDAny 在 procs 里挑出映像名精确匹配 names 中任一非空项（大小写不敏感）的进程族「主进程」：
// 将匹配任一名称的进程并入同一家族集合，排除父进程仍在家族内的子进程后取 PID 最小者（稳定）；
// 全成环时退化取家族内 PID 最小者。忽略空串名称，无有效名称或找不到任何匹配进程返回 (0, false)。
func MainPIDAny(procs []Proc, names ...string) (uint32, bool) {
	var valid []string
	for _, n := range names {
		if n != "" {
			valid = append(valid, n)
		}
	}
	if len(valid) == 0 {
		return 0, false
	}
	same := make(map[uint32]bool, len(procs))
	for _, p := range procs {
		if matchesAny(p.Name, valid) {
			same[p.PID] = true
		}
	}
	if len(same) == 0 {
		return 0, false
	}
	var main, any uint32
	mainFound, anyFound := false, false
	for _, p := range procs {
		if !matchesAny(p.Name, valid) {
			continue
		}
		if !anyFound || p.PID < any {
			any, anyFound = p.PID, true
		}
		if same[p.PPID] {
			continue // 父也在同一进程族内 → 是子进程
		}
		if !mainFound || p.PID < main {
			main, mainFound = p.PID, true
		}
	}
	if mainFound {
		return main, true
	}
	// 进程族互为父子成环（真实快照不会发生）——退化取 PID 最小者，避免误判无进程。
	return any, anyFound
}

// MainPID 在 procs 里挑出名为 name（大小写不敏感）的同名进程集合的「主进程」：
// 其父进程不在同名集合中的那个——Chromium/Electron 主进程无 --type=，其父不是同名浏览器；
// 而子进程的父是主进程、落在同名集合内。多个候选取 PID 最小（稳定）。
// 空串或找不到任何同名进程返回 (0, false)。
func MainPID(procs []Proc, name string) (uint32, bool) {
	return MainPIDAny(procs, name)
}

// ChildRootPID 在 procs 里找映像名为 child、父进程是某个映像名为 parent 的进程的进程（名字不分大小写），恰好一个时
// 返回它：出声的进程是宿主的子进程而不是宿主进程族的一员时，以它为捕获的根（COOL Radio：宿主 cool-radio.exe，
// 根为它的 WebView2 浏览器进程，设计 doc/design/coolradio-297-design.md 第 5 节）。零个或多个都不捕获。
//
// 只比父进程号，不读命令行、不比创建时间（快照不带创建时间）：误配只影响捕获，不结束任何进程。宿主刚启动、浏览器
// 进程还没起来时，父进程号恰与宿主 PID 相同的遗留进程可能被认作根，下一轮浏览器进程起来后候选成为两个即停。
// 不能对 child 用 MainPIDAny：它会在本机全部 WebView2 程序的进程族里挑一个。
func ChildRootPID(procs []Proc, parent, child string) (uint32, bool) {
	if parent == "" || child == "" {
		return 0, false
	}
	parents := map[uint32]bool{}
	for _, p := range procs {
		if strings.EqualFold(p.Name, parent) {
			parents[p.PID] = true
		}
	}
	var root uint32
	n := 0
	for _, p := range procs {
		if strings.EqualFold(p.Name, child) && parents[p.PPID] {
			root, n = p.PID, n+1
		}
	}
	if n != 1 {
		return 0, false
	}
	return root, true
}
