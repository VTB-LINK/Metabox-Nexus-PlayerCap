package procscan

// 本文件测 ChildRootPID（#297，设计第 5 节，第 55、56 条）：出声进程不在宿主进程族里而是宿主的子进程时，按父子关系定
// 捕获的根。COOL Radio 的宿主 cool-radio.exe 不出声，出声的是它的 WebView2 浏览器进程 msedgewebview2.exe 之下的音频
// 服务进程；本机别的程序也有 msedgewebview2.exe。
//
// 变异自证（go test -overlay 换入改过的 procscan.go，实测变红的用例）：改用 MainPIDAny(子进程名)：TestChildRootPID、
// names_windows_test.go 的 TestRootPID；子进程不止一个时取 PID 小者：TestChildRootPID。

import "testing"

func TestChildRootPID(t *testing.T) {
	host := Proc{PID: 100, Name: "cool-radio.exe", PPID: 4}
	browser := Proc{PID: 200, Name: "msedgewebview2.exe", PPID: 100}
	audio := []Proc{{PID: 300, Name: "msedgewebview2.exe", PPID: 200}, {PID: 301, Name: "msedgewebview2.exe", PPID: 200}}
	teams := []Proc{{PID: 900, Name: "ms-teams.exe", PPID: 4}, {PID: 50, Name: "msedgewebview2.exe", PPID: 900}, {PID: 51, Name: "msedgewebview2.exe", PPID: 50}}
	cases := []struct {
		name  string
		procs []Proc
		want  uint32
		ok    bool
	}{
		// 第 55 条
		{"宿主 → 浏览器进程 → 子进程", append([]Proc{host, browser}, audio...), 200, true},
		{"另有别的程序的 WebView2（PID 更小）", append(append([]Proc{host, browser}, audio...), teams...), 200, true},
		{"名字大小写不同", []Proc{{PID: 100, Name: "COOL-RADIO.EXE", PPID: 4}, {PID: 200, Name: "MSEdgeWebView2.exe", PPID: 100}}, 200, true},
		// 第 56 条：反例，均不捕获
		{"没有宿主", append([]Proc{browser}, audio...), 0, false},
		{"有宿主而没有父进程为它的浏览器进程", append([]Proc{host}, teams...), 0, false},
		{"父进程为宿主的浏览器进程有两个", []Proc{host, browser, {PID: 150, Name: "msedgewebview2.exe", PPID: 100}}, 0, false},
		{"只有别的程序的 WebView2", append([]Proc{{PID: 101, Name: "cool-radio.exe", PPID: 4}}, teams...), 0, false},
		{"浏览器进程的父进程号指向已不在的宿主", []Proc{{PID: 101, Name: "cool-radio.exe", PPID: 4}, browser}, 0, false},
		{"宿主的子进程不是 WebView2", []Proc{host, {PID: 200, Name: "crashpad.exe", PPID: 100}}, 0, false},
		{"空快照", nil, 0, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, ok := ChildRootPID(c.procs, "cool-radio.exe", "msedgewebview2.exe")
			if got != c.want || ok != c.ok {
				t.Errorf("ChildRootPID = (%d, %v)，期望 (%d, %v)", got, ok, c.want, c.ok)
			}
		})
	}
	// 名字为空不匹配任何进程。
	if _, ok := ChildRootPID(append([]Proc{host, browser}, audio...), "", "msedgewebview2.exe"); ok {
		t.Error("宿主名为空也认出了根")
	}
	if _, ok := ChildRootPID(append([]Proc{host, browser}, audio...), "cool-radio.exe", ""); ok {
		t.Error("子进程名为空也认出了根")
	}
}
