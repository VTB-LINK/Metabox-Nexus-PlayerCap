package telemetry

// 本文件只测一件事：**隐私提示与代码实际采集的东西是否一致**。
//
// 这段文案的风险不在措辞，在于**它迟早会和代码分叉**：有人加了一类新采集，忘了改文案 ——
// 于是我们对主播的承诺变成了假的，而四道门禁全绿、谁也不会发现。
//
// 所以下面不测「有没有打印」（那是同义反复），只测「文案有没有漏掉实际采集面」。

import (
	"strings"
	"testing"
	"time"

	"github.com/getsentry/sentry-go"

	"Metabox-Nexus-PlayerCap/config"
)

// noticeCoverage 把「实际会上报的 context / tag」映射到「文案里对应的那句话」。
//
// **新增采集面时，这张表和文案都要改** —— 下面的测试会先一步红。
// 值是文案里必须出现的关键词，用它反查那句话还在不在。
var noticeCoverage = map[string]string{
	// ── context ──
	"os":                  "Windows 版本",
	"device":              "CPU 架构", // arch / cpu_cores，归在「系统」那行
	"playercap":           "程序",
	"windows_compat_shim": "Windows 版本", // 只在检出兼容模式时出现，报的仍是系统版本

	// ── tag ──
	"os.build":               "Windows 版本",
	"os.edition":             "edition",
	"locale":                 "语言",
	"timezone":               "时区",
	"arch":                   "CPU 架构",
	"windows.compat_shim":    "Windows 版本",
	"config.customized":      "config.yml",
	"config.effect_strategy": "config.yml", // 是 config.yml 里的一项
	"unexpected":             "异常类型",
	"process":                "音频采集", // 只有音频采集 helper 的事件带它（Options.Process）
	"recovered_panic":        "调用栈",  // ReportRecovered 的事件带它，值是发生 panic 的音频 goroutine 名（recoveredpanic_test.go 核对）
}

// noticeExempt 是**不必**写进隐私提示的 context —— 它们由 sentry 自动附加，且不含任何
// 用户数据。豁免必须写明理由：这张表是「我们承认它会被发出去，但它不是用户的东西」的
// 唯一出口，不写理由就成了后门。
var noticeExempt = map[string]string{
	// 实测：即使 EnableTracing: false，sentry-go 仍会给每个事件挂一个 trace context
	// （Sentry UI 里显示为「Trace: bc9ce361…」）。内容只有随机生成的 trace_id 与 span_id，
	// 用于把同一次操作的多个事件串起来 —— 与主播的任何信息无关。
	"trace": "sentry 自动生成的随机关联 ID（trace_id/span_id），不含用户数据",
}

// TestPrivacyNoticeCoversEveryContextAndTag 钉死文案覆盖每一项实际采集。
//
// 手法：把 Init 会挂的东西全挂到一个 scope 上，生成事件，然后逐个 context/tag 检查
// noticeCoverage 里有没有它、且对应的关键词还在文案里。
//
// 变异自证：给 applyOSInfo 加一个新 context（或新 tag）而不改文案，即红。
func TestPrivacyNoticeCoversEveryContextAndTag(t *testing.T) {
	scope := sentry.NewScope()
	// 用「有 shim」的 osInfo，好把 windows_compat_shim 这个条件 context 也覆盖到 ——
	// 它平时不出现，但出现时同样会发出去，文案得管它。
	applyOSInfo(scope, osInfo{
		Major: 10, Minor: 0, Build: 22631,
		ShimMajor: 6, ShimMinor: 2, ShimBuild: 9200, Shimmed: true,
		Edition: "Pro", Locale: "zh-CN", TimeZone: "China Standard Time",
		Arch: "x64", CPUCores: 8,
	})
	applyAppInfo(scope, collectAppInfo("1.0.0", config.DefaultConfig(), []string{"wesing"}))
	applyProcess(scope, "audio-helper") // 只在子进程出现，出现时同样会发出去
	applyUserIP(scope)

	ev := scope.ApplyToEvent(&sentry.Event{}, nil, nil)
	if ev == nil {
		t.Fatal("ApplyToEvent 返回 nil")
	}

	check := func(kind, name string) {
		if reason, exempt := noticeExempt[name]; exempt {
			t.Logf("%s %q 已豁免：%s", kind, name, reason)
			return
		}
		keyword, known := noticeCoverage[name]
		if !known {
			t.Errorf("会上报 %s %q，但 noticeCoverage 与 noticeExempt 里都没有它 —— "+
				"要么把它写进隐私提示并登记在 noticeCoverage，要么在 noticeExempt 里写明"+
				"「它不含用户数据」的理由，要么别采它。"+
				"我们对主播的承诺不能落后于代码。", kind, name)
			return
		}
		if !strings.Contains(privacyNotice, keyword) {
			t.Errorf("%s %q 对应的文案关键词 %q 已经从隐私提示里消失了", kind, name, keyword)
		}
	}

	for name := range ev.Contexts {
		check("context", name)
	}
	for name := range ev.Tags {
		check("tag", name)
	}

	// IP 是单独一条路径（User 而非 context/tag），单独核对。
	if ev.User.IPAddress != "" && !strings.Contains(privacyNotice, "公网 IP") {
		t.Error("会上报 IP，但隐私提示里没有「公网 IP」那句")
	}
}

// TestPrivacyNoticeStatesPurposeAndRecipient 钉死「干什么用」和「给谁」还在。
//
// 「收集了什么」只是一半，主播真正关心的是另一半。这两句被删掉的话，
// 剩下的就只是一张吓人的清单。
func TestPrivacyNoticeStatesPurposeAndRecipient(t *testing.T) {
	for _, must := range []string{
		"用途",        // 干什么用
		"sentry.io", // 给谁 —— 断言域名而非品牌名「Sentry」：域名更具体，
		// 且文案可以用「遥测服务端」这类中性措辞而不必点名品牌。
		"30 天", // 存多久
		"不上报",  // 边界：哪些不碰
		// player/qqmusic/mem.go 的 qqmusic.unknown_version 事件在 extra 里带 name_sample（歌名），
		// 遥测段须写明，「不上报」也须把它除外。
		"歌名样本",
	} {
		if !strings.Contains(privacyNotice, must) {
			t.Errorf("隐私提示里缺少 %q —— 只说「收集了什么」而不说「干什么用、给谁、存多久」，"+
				"等于只把人吓一跳", must)
		}
	}
}

// TestPrivacyNoticeSkippedWhenDisabled 钉死**两段都不适用时不打印、不等待**。
//
// 这条是给开发者的：本地 go build 既不上报遥测、也不查版本（非 semver 版本号会让
// checkAndUpdate 直接返回），一个字节都不会外发。这时候摆一段「我们会上报…」的告示
// 是在撒谎，还要白等 10 秒 —— 每次调试都等。
//
// 变异自证：删掉 PrintPrivacyNotice 里的 `if text == "" { return }` 即红（会真等 10 秒）。
func TestPrivacyNoticeSkippedWhenDisabled(t *testing.T) {
	orig := dsn
	t.Cleanup(func() { dsn = orig })
	dsn = ""

	start := time.Now()
	PrintPrivacyNotice(10*time.Second, false, false)

	if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
		t.Errorf("遥测、版本检查与使用统计均未启用时 PrintPrivacyNotice 等了 %v（应当立即返回）—— "+
			"本地每次调试都要白等这么久", elapsed)
	}
}

// TestNoticeSectionsFollowTheirOwnSwitch 钉死三段（遥测、版本检查、匿名使用统计）各归各的开关。
//
// 这是加入新上报通路时**两个方向的谎**：印多了（未启用却声称会上报）与印少了（实际会上报却只字不提）。
// 整块文案共用一个开关时两种都会发生，而且都不会有人发现——没人会去核对一段没打印出来的文字。
func TestNoticeSectionsFollowTheirOwnSwitch(t *testing.T) {
	cases := []struct {
		name                             string
		telemetryOn, versionCheck, rumOn bool
	}{
		{"三个全开：正式发布版的常态", true, true, true},
		{"遥测+版本检查：未配 RUM 的发布版", true, true, false},
		{"遥测+RUM：异常独立组合", true, false, true},
		{"版本检查+RUM：未配 DSN 的发布版", false, true, true},
		{"只有遥测：注入了 DSN 的本地构建", true, false, false},
		{"只查版本：未注入 DSN 与 RUM 的发布版", false, true, false},
		{"只有 RUM：单开使用统计", false, false, true},
		{"三个全关：本地 go build 的常态", false, false, false},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			text := noticeFor(c.telemetryOn, c.versionCheck, c.rumOn)

			if !c.telemetryOn && !c.versionCheck && !c.rumOn {
				if text != "" {
					t.Fatalf("三段都不适用时仍拼出了文案：\n%s", text)
				}
				return
			}
			if text == "" {
				t.Fatal("有段落适用，却拼出了空文案")
			}

			// 用各段独有的关键词判在不在，别拿整段做子串比较——那样改一个字就红，
			// 门禁会变成「谁也不敢动文案」而不是「文案不许落后于代码」。
			if got := strings.Contains(text, "sentry.io"); got != c.telemetryOn {
				t.Errorf("遥测段出现=%v，期望 %v", got, c.telemetryOn)
			}
			if got := strings.Contains(text, "gateway.vtb.link"); got != c.versionCheck {
				t.Errorf("更新段出现=%v，期望 %v", got, c.versionCheck)
			}
			if got := strings.Contains(text, "posthog.com"); got != c.rumOn {
				t.Errorf("RUM 使用统计段出现=%v，期望 %v", got, c.rumOn)
			}
		})
	}
}

// TestPrivacyNoticeCoversRUMSection 钉死中文 RUM 隐私告知段已纳入全集且关键承诺完整。
//
// 变异自证：删掉 noticeRUMSection 里的「公网 IP」或「posthog.com」即红。
func TestPrivacyNoticeCoversRUMSection(t *testing.T) {
	for _, must := range []string{
		"预发布版",
		"MachineGuid",
		"与版本检查所用相同",
		"兼容模式",
		"管理员权限",
		"公网 IP",
		"歌名",
		"歌手",
		"专辑名",
		"歌词正文",
		"歌词与封面获取情况", // 封面的处理结果与耗时会上报，封面地址不上报，两句都要在
		"封面地址",
		"本地路径",
		"Windows 用户名",
		"前端地址与参数",
		"未识别的配置内容",
		"接收方",
		"posthog.com",
	} {
		if !strings.Contains(noticeRUMSection, must) {
			t.Errorf("RUM 中文隐私告知段缺少 %q", must)
		}
		if !strings.Contains(privacyNotice, must) {
			t.Errorf("中文隐私告知全集缺少 RUM 关键说明 %q", must)
		}
	}
}

// TestIsProcessElevatedAndCollectSystemProfile 钉死提权查询与系统画像采集行为。
func TestIsProcessElevatedAndCollectSystemProfile(t *testing.T) {
	// 真实 Windows API 调用不得 panic；结果应为稳定 bool。
	_ = IsProcessElevated()

	origQuery := queryProcessElevation
	t.Cleanup(func() { queryProcessElevation = origQuery })

	fakeVersions(t, 10, 0, 22631, 6, 2, 9200)

	queryProcessElevation = func() (bool, error) { return true, nil }
	if !IsProcessElevated() {
		t.Fatal("提权查询返回 true 时 IsProcessElevated 应返回 true")
	}
	prof := CollectSystemProfile()
	if prof.OSVersion != "10.0.22631" || prof.OSBuild != 22631 || !prof.OSCompatShim || !prof.IsElevated {
		t.Errorf("CollectSystemProfile 返回 %+v，期望 version=10.0.22631 build=22631 shim=true elevated=true", prof)
	}
	if prof.Arch == "" || prof.CPUCores == 0 {
		t.Errorf("CollectSystemProfile 应采集 Arch 与 CPUCores，实际 %+v", prof)
	}

	queryProcessElevation = func() (bool, error) { return false, nil }
	if IsProcessElevated() {
		t.Fatal("提权查询返回 false 时 IsProcessElevated 应返回 false")
	}
	if CollectSystemProfile().IsElevated {
		t.Error("未提权时 CollectSystemProfile().IsElevated 应为 false")
	}

	queryProcessElevation = func() (bool, error) { return true, errElevationProbeFailed }
	if IsProcessElevated() {
		t.Fatal("提权查询报错时 IsProcessElevated 必须安全返回 false")
	}
}

var errElevationProbeFailed = &elevationProbeError{}

type elevationProbeError struct{}

func (*elevationProbeError) Error() string { return "probe failed" }

// TestCountdownZeroReturnsImmediately wait 为 0 时不能卡住。
func TestCountdownZeroReturnsImmediately(t *testing.T) {
	start := time.Now()
	Countdown(0)
	if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
		t.Errorf("Countdown(0) 花了 %v", elapsed)
	}
}
