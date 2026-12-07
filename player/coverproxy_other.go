//go:build !windows

package player

// readSystemProxy 在 Windows 以外返回未设代理：系统代理只从 Windows 注册表读（#130 设计 §4.10），本文件只为 player 包
// 保持 Linux 可编译。
func readSystemProxy() (coverSysProxy, error) {
	return coverSysProxy{}, nil
}
