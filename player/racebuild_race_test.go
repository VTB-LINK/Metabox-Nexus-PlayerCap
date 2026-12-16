//go:build race

package player

// 本文件与 racebuild_norace_test.go 只定义 raceBuild：测试是否以 -race 构建。封面规范化是单 goroutine 的纯函数，race
// 检查不出东西，而它的解码、缩放与 PNG 编码在 race 构建下慢约 9 倍（本机 TestCoverResizesTo800 由 11 s 变为 108 s），
// 几个只核对像素与格式的重用例在 race 构建下跳过（skipUnderRace），普通 go test 照跑。
const raceBuild = true
