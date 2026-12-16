package i18n

func init() {
	for key, value := range map[string]string{
		// 状态文案（player/coolradio 的 statusFor）
		"COOL Radio is not running":            "COOL Radio 尚未运行",
		"COOL Radio has exited":                "COOL Radio 已退出",
		"COOL Radio connection lost; retrying": "COOL Radio 连接已断开，正在重试",
		"COOL Radio Microsoft Store version unsupported (requires the official installer version)":               "COOL Radio 微软商店版不支持（需官网安装版）",
		"Cannot read the COOL Radio installation path (COOL Radio may be running as administrator)":              "读不到 COOL Radio 的安装路径（COOL Radio 可能以管理员身份运行）",
		"COOL Radio already has a debug port opened by another program; quit it from the tray and open it again": "COOL Radio 已由其他程序开启调试端口，请从托盘退出后重新打开",
		"COOL Radio did not open its debug port after the restart; no automatic restart in this run":             "COOL Radio 重启后未开启调试端口，本次运行不再自动重启",
		// 日志
		"CDP connected, monitoring COOL Radio": "已连上 CDP，开始读取 COOL Radio",
		"COOL Radio capture unavailable: %v":   "COOL Radio 采集暂不可用：%v",
		"COOL Radio is the Microsoft Store version (%s) and cannot be restarted with the debug port; skipped COOL Radio capture":                       "COOL Radio 为微软商店版（%s），无法带调试端口重启，已跳过 COOL Radio 采集",
		"Cannot read the installation path of COOL Radio; it was not restarted automatically. Run COOL Radio with the same privileges as this program": "读不到 COOL Radio 的安装路径，未自动重启；请以与本程序相同的权限运行 COOL Radio",
		"COOL Radio already has a debug port opened by another program; it was not restarted. Quit it from the tray and open it again":                 "COOL Radio 已由其他程序开启调试端口，未重启；请从托盘退出后重新打开",
		// 会话（player/coolradio 的 session.go）
		"COOL Radio page is not ready": "COOL Radio 页面未就绪",
		"The COOL Radio website has been updated; playback information cannot be read for now": "COOL Radio 网站已更新，暂时读不到播放信息",
		"No station is selected in COOL Radio":                                                 "COOL Radio 未选择电台",
		"COOL Radio is not showing a song or programme":                                        "COOL Radio 没有显示歌曲或节目",
		"COOL Radio page connection ended: %v":                                                 "COOL Radio 页面连接已结束：%v",
		"COOL Radio shell version: %s":                                                         "COOL Radio 壳程序版本：%s",
		"The COOL Radio page does not have the expected shape (%s); playback information cannot be read until the website or this program is updated": "COOL Radio 页面的形状不符（%s），在网站或本程序更新之前读不到播放信息",
		// player/coolradio/cdp
		"COOL Radio CDP is not ready, or no COOL Radio page is available":               "COOL Radio 的 CDP 尚未就绪，或没有 COOL Radio 的页面",
		"COOL Radio page evaluation threw an exception or returned an unexpected value": "COOL Radio 页面求值抛出异常或返回了意外的值",
		"coolradio: CDP request failed: %w":                                             "COOL Radio：CDP 请求失败：%w",
		"coolradio: CDP connection failed: %w":                                          "COOL Radio：CDP 连接失败：%w",
		"coolradio: CDP response failed: %w":                                            "COOL Radio：CDP 响应失败：%w",
		// player/coolradio/watchdog 的重启
		"COOL Radio has no debug port; restarting it once with %s":         "COOL Radio 未开调试端口，带 %s 重启一次",
		"%d COOL Radio processes did not exit; starting COOL Radio anyway": "COOL Radio 有 %d 个进程未退出，照常拉起",
		"COOL Radio restart token: PID %d":                                 "COOL Radio 重启令牌：PID %d",
		"COOL Radio restarted with the debug port on %d":                   "COOL Radio 已带调试端口 %d 重启",
		"coolradio: controlled restart failed: %w":                         "COOL Radio：受控重启失败：%w",
		"The COOL Radio instance started by the restart was replaced or has exited before its debug port was confirmed; no automatic restart in this run": "重启拉起的 COOL Radio 在确认开启调试端口之前已被替换或退出，本次运行不再自动重启",
		// 续播（player/coolradio 的 resume.go 与 watchdog）
		"COOL Radio was playing before the restart; playback will resume after it has loaded":                                         "重启前在播放，载入后自动恢复播放",
		"COOL Radio was not playing before the restart; it stays stopped after the restart":                                           "重启前未在播放，重启后保持停止",
		"COOL Radio page was not ready; playback was not resumed":                                                                     "COOL Radio 页面未就绪，未能恢复播放",
		"COOL Radio was already started; playback was not clicked":                                                                    "COOL Radio 已自行开始播放，未再点播放",
		"COOL Radio playback was not resumed (the page returned %.16q)":                                                               "未恢复 COOL Radio 的播放（页面返回 %.16q）",
		"Resumed COOL Radio playback":                                                                                                 "已恢复 COOL Radio 的播放",
		"Resuming COOL Radio playback did not take effect":                                                                            "COOL Radio 恢复播放未生效",
		"COOL Radio playback will not be resumed: the instance started by the restart was replaced or has exited":                     "不恢复 COOL Radio 的播放：重启拉起的实例已被替换或退出",
		"COOL Radio playback will not be resumed: the instance changed before the page was ready":                                     "不恢复 COOL Radio 的播放：页面就绪之前实例已变",
		"COOL Radio playback state not read: the previous SMTC read has not returned":                                                 "未读 COOL Radio 的播放状态：上一次 SMTC 读取尚未返回",
		"COOL Radio SMTC playback state: %s":                                                                                          "COOL Radio 的 SMTC 播放状态：%s",
		"COOL Radio SMTC read failed: %v":                                                                                             "COOL Radio 的 SMTC 读取失败：%v",
		"COOL Radio SMTC read: %v":                                                                                                    "COOL Radio 的 SMTC 读取：%v",
		"Cannot read the COOL Radio playback state from the system media controls; COOL Radio will not be resumed after restarts: %v": "读不到系统媒体控件里 COOL Radio 的播放状态，重启后不会自动恢复播放：%v",
		"%w: timed out after %s":                                                                                                      "%w：%s 内未返回",
		// player/coolradio/smtc；HRESULT 一条原样输出
		"no SMTC session of the application":            "没有该应用的 SMTC 会话",
		"more than one SMTC session of the application": "该应用的 SMTC 会话不止一个",
		"SMTC interface call failed":                    "SMTC 接口调用失败",
		"SMTC is not supported on this platform":        "此平台不支持 SMTC",
		"the asynchronous request did not complete":     "异步请求未完成",
		"HRESULT 0x%08X":                                "HRESULT 0x%08X",
		// 包级 sentinel（player/coolradio/watchdog；「COOL Radio is not running」与状态文案共用上面那条）
		"COOL Radio debug port is not ready yet":              "COOL Radio 调试端口尚未就绪",
		"COOL Radio process identity is ambiguous":            "COOL Radio 进程身份不明确",
		"COOL Radio debug port was opened by another program": "COOL Radio 的调试端口已由其他程序开启",
		"The COOL Radio instance of an earlier automatic restart has not been confirmed to have opened its debug port; no automatic restart in this run": "先前自动重启的 COOL Radio 尚未确认开启调试端口，本次运行不再自动重启",
	} {
		chinese[key] = value
	}
}
