//go:build !windows

package smtc

// ReadPlaybackStatus 在非 Windows 平台恒返回 ErrUnsupported。
func ReadPlaybackStatus(string) (Status, error) { return 0, ErrUnsupported }
