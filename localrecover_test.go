package main

// 本文件只测 localRecover（音频管理器 goroutine 的本地兜底）的上报（issue #121）：panic 时恰报一次、不再抛出，
// 没有 panic 时不报。上报本身的开关、去重、不阻塞、不抛出由 telemetry/recoveredpanic_test.go 守。

import "testing"

// TestLocalRecoverReportsWithoutRepanic 断言 localRecover 接住 panic 后以 label 为 site、原 panic 值上报一次，
// panic 不穿出；正常返回时不上报。
//
// 变异自证（实测）：删掉 localRecover 里的上报调用，panic 一例红；上报之后改成重新抛出，panic 一例红；把上报挪到
// recover 判断之外，正常一例红。
func TestLocalRecoverReportsWithoutRepanic(t *testing.T) {
	type call struct {
		site string
		r    any
	}
	for _, c := range []struct {
		name  string
		panic bool
		want  []call
	}{
		{"panic", true, []call{{"audio-manager", "测试注入的管理器 panic"}}},
		{"正常返回", false, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			var got []call
			orig := reportRecovered
			reportRecovered = func(site string, r any) { got = append(got, call{site, r}) }
			t.Cleanup(func() { reportRecovered = orig })

			escaped := func() (escaped any) {
				defer func() { escaped = recover() }()
				func() {
					defer localRecover("audio-manager")
					if c.panic {
						panic("测试注入的管理器 panic")
					}
				}()
				return nil
			}()
			if escaped != nil {
				t.Fatalf("localRecover 没接住 panic: %v —— 会杀掉主进程", escaped)
			}
			if len(got) != len(c.want) || (len(got) == 1 && got[0] != c.want[0]) {
				t.Fatalf("上报记录 = %v，期望 %v", got, c.want)
			}
		})
	}
}
