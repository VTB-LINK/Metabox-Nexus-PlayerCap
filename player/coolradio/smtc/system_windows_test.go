package smtc

// 第 53 条：在真实系统上按一个不存在的 AUMID 读。只读：列出会话、读各会话的 AUMID 比对，没有会话匹配，不读任何
// 会话的播放状态，不调任何控制方法。CI 的 Windows runner 以 SYSTEM 运行，可能取不到会话管理器，走错误分支同样
// 算通过；IID 与 vtable 次序的完整核对在设计第 9 节第 12 步。

import (
	"errors"
	"testing"
	"time"
)

func TestReadOnSystemWithUnknownAUMID(t *testing.T) {
	for i := range 20 {
		start := time.Now()
		st, err := ReadPlaybackStatus("playercap-test-none.exe")
		if d := time.Since(start); d > 2*time.Second {
			t.Fatalf("第 %d 次读取用了 %v", i+1, d)
		}
		if err == nil {
			t.Fatalf("第 %d 次读取返回了状态 %v，期望没有会话或错误", i+1, st)
		}
		if i == 0 {
			t.Logf("结果：%v（没有会话：%v）", err, errors.Is(err, ErrNoSession))
		}
	}
}
