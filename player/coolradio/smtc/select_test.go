package smtc

// 本文件测按 AUMID 选会话（设计 3.7.1，第 47 条），与平台无关。
//
// 变异自证（go test -overlay 换入改过的 smtc.go，实测变红的用例）：AUMID 按子串比较：TestMatchAUMID；区分大小写：
// TestMatchAUMID、TestSelectSession；只看第一个会话（系统当前会话）、多于一个时取第一个、不限 64 个：TestSelectSession。

import (
	"errors"
	"testing"
)

func TestMatchAUMID(t *testing.T) {
	for _, s := range []string{"cool-radio.exe", "COOL-RADIO.EXE", "Cool-Radio.exe"} {
		if !MatchAUMID(s, "cool-radio.exe") {
			t.Errorf("%q 应匹配", s)
		}
	}
	for _, s := range []string{"chrome.exe", "cool-radio.exe.bak", "xcool-radio.exe", "cool-radio", "", " cool-radio.exe", "cool-radio.exe "} {
		if MatchAUMID(s, "cool-radio.exe") {
			t.Errorf("%q 不应匹配", s)
		}
	}
}

func TestSelectSession(t *testing.T) {
	const want = "cool-radio.exe"
	if i, err := selectSession([]string{"chrome.exe", "cool-radio.exe"}, want); err != nil || i != 1 {
		t.Errorf("[chrome.exe（当前会话）, cool-radio.exe] → (%d, %v)，期望取后者", i, err)
	}
	if _, err := selectSession([]string{"cool-radio.exe", "COOL-RADIO.EXE"}, want); !errors.Is(err, ErrMultipleSessions) {
		t.Errorf("两个匹配 → %v，期望多于一个", err)
	}
	if _, err := selectSession([]string{"chrome.exe", "Spotify.exe"}, want); !errors.Is(err, ErrNoSession) {
		t.Errorf("没有匹配 → %v", err)
	}
	if _, err := selectSession(nil, want); !errors.Is(err, ErrNoSession) {
		t.Errorf("没有会话 → %v", err)
	}
	many := make([]string, 65)
	for i := range many {
		many[i] = "other.exe"
	}
	many[64] = want
	if _, err := selectSession(many, want); !errors.Is(err, ErrNoSession) {
		t.Errorf("第 65 个才匹配 → %v，期望不看、按没有会话", err)
	}
	many[63] = want
	if i, err := selectSession(many, want); err != nil || i != 63 {
		t.Errorf("第 64 个匹配 → (%d, %v)", i, err)
	}
}
