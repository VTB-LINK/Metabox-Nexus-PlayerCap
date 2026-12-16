// Package smtc 从系统媒体传输控件（SMTC）读某个应用会话的播放状态（#297，设计 3.7.1、3.7.2）。只读：按
// SourceAppUserModelId 在 GetSessions 里找会话、读 GetPlaybackInfo().PlaybackStatus，不取系统当前会话，不调任何
// 控制方法，不读标题与缩略图。
package smtc

import (
	"strings"

	"Metabox-Nexus-PlayerCap/i18n"
)

// Status 是 GlobalSystemMediaTransportControlsSessionPlaybackStatus 的取值（windows.media.control.idl）。
type Status int32

const (
	Closed   Status = 0
	Opened   Status = 1
	Changing Status = 2
	Stopped  Status = 3
	Playing  Status = 4
	Paused   Status = 5
)

func (s Status) String() string {
	switch s {
	case Closed:
		return "Closed"
	case Opened:
		return "Opened"
	case Changing:
		return "Changing"
	case Stopped:
		return "Stopped"
	case Playing:
		return "Playing"
	case Paused:
		return "Paused"
	}
	return "Unknown"
}

// maxSessions 是至多看的会话个数。
const maxSessions = 64

var (
	ErrNoSession        = i18n.Sentinel("no SMTC session of the application")
	ErrMultipleSessions = i18n.Sentinel("more than one SMTC session of the application")
	// ErrInterface 表示 WinRT 接口这一层失败（初始化、取工厂、请求管理器、列会话等），与「没有会话」区分。
	ErrInterface   = i18n.Sentinel("SMTC interface call failed")
	ErrUnsupported = i18n.Sentinel("SMTC is not supported on this platform")
)

// MatchAUMID 报告会话的 SourceAppUserModelId 是否就是 want：逐字比较，不分大小写，不按子串。
func MatchAUMID(aumid, want string) bool { return aumid != "" && strings.EqualFold(aumid, want) }

// selectSession 在前 maxSessions 个会话的 AUMID 里找 want：恰有一个返回其下标；没有返回 ErrNoSession，多于一个
// 返回 ErrMultipleSessions。
func selectSession(aumids []string, want string) (int, error) {
	idx := -1
	for i, a := range aumids[:min(len(aumids), maxSessions)] {
		if !MatchAUMID(a, want) {
			continue
		}
		if idx >= 0 {
			return -1, ErrMultipleSessions
		}
		idx = i
	}
	if idx < 0 {
		return -1, ErrNoSession
	}
	return idx, nil
}
