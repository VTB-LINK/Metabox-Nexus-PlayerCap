//go:build !windows

package watchdog

// 非 Windows 平台没有 COOL Radio：快照恒为空，EnsureDebugMode 恒报未运行。
var defaultOps = operations{
	snapshot: func() ([]proc, error) { return nil, nil },
}
