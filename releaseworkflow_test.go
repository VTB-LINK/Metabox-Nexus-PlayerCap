package main

// 本文件守五件事：发版流水线 release.yml 在演练时不发布（R1–R4，#164，设计见
// doc/design/ci-windows-release-design.md §3.2）、作业与全部 HTTP 请求显式设超时、
// 避免网络慢链或卡死占满 runner（R5，#256；curl 部分 #286），Sentry commit 关联（Associate commits to
// Sentry release）容忍前序发行版 SHA 缺失并在失败时先写入作业摘要再以原退出码退出（R6，#166），
// 发版作业以门禁成功为前提、交叉编译的目标平台固定（R7，#286，设计见
// doc/design/ci-release-linux-286-design.md §5.2），以及下载的外部工具钉版本并在使用前校验 SHA-256
// （R8，#286，同一设计 §5.5）。
//
// 发布与否只看发版作业 env 里的 PUBLISH：tag 推送为真，分支推送与手动派发为假。演练若误建了
// draft，dotcom 那份一旦被人发布就是一次真实发版；Gitee 没有草稿，误建即公开；Sentry 里也会多出
// 非 semver 的 release。
// workflow 不参与编译，改坏这些写法时四道门禁照样全绿，故在这里按 YAML 结构与文本核对：
//
//	R1 判据只在发版作业的 env 里定义一次，写法同设计 §3.2.1；workflow 级 env、其他作业、
//	   步骤级 env 与脚本（经 GITHUB_ENV）都不得再定义 PUBLISH。
//	R2 environment 的表达式与判据一致：发布取 build-production，演练取 build-dev。
//	R3 发布步骤（softprops 建 draft；脚本里调 gh release、generate-notes、Gitee API、sentry-cli 的
//	   releases 与 deploys）的 if 恰为 env.PUBLISH == 'true'，且恰为已知的八步；sentry-cli 只经
//	   $env:SENTRY_CLI（Install sentry-cli 校验通过才写入的绝对路径）调用，不按名字取 PATH 里的（代码审第 1 轮）。
//	R4 三个发布凭据只出现在步骤级 env，每处都写成只在判据为真时取值的形式。
//	R5 发版作业的 timeout-minutes 在 1..60 之间；所有作业的步骤脚本中每处 Invoke-WebRequest /
//	   Invoke-RestMethod 调用都显式指定正整数 -TimeoutSec，每条 curl 命令都带 --max-time <正整数>。
//	R6 Associate commits to Sentry release 步骤保持 continue-on-error: true；经 $env:SENTRY_CLI
//	   调用 releases set-commits 时同时携带 --auto 与 --ignore-missing；其后存在 $LASTEXITCODE
//	   非零检查分支，在首次顶层 exit 之前向 $env:GITHUB_STEP_SUMMARY 追加告警并以原退出码 $LASTEXITCODE exit。
//	R7 发版作业的 needs 含 gates，gates 作业调用 ./.github/workflows/gates.yml，发版作业没有作业级 if
//	   （隐含 success()：门禁失败、取消或被跳过时发版作业跳过）；GOOS、GOARCH 只在 Build Windows executable
//	   的步骤级 env 定义且恰为 windows、amd64，该步生效的 CGO_ENABLED 恰为 0。
//	R8 Set up PowerShell、Set up GitHub CLI、Install sentry-cli 三步各下载一个外部工具：发版作业 env 的版本变量
//	   （PWSH_VERSION、GH_CLI_VERSION、SENTRY_CLI_VERSION）恰为 X.Y.Z，对应的 *_SHA256 为 64 位十六进制字面量，
//	   这六个变量不得在任何步骤级 env 重定义；
//	   该步脚本里的地址只有 toolDownloads 中的一个，版本只经版本变量拼入；该步在首次解压（tar）或执行
//	   （& $exe）下载物之前按 *_SHA256 校验：bash 为引用该变量的 sha256sum -c（同一管道），pwsh 为
//	   Get-FileHash 的结果与 $env:*_SHA256 以 -ne 比较、块内首个顶层 exit 为非零整数。
//
// 只按字面核对。用别的方式发布（如直接调 GitHub API）、用 GITHUB_TOKEN 发布，这里查不到（设计 §3.2.6）。
// R3 按子串匹配脚本，注释也算：不发布的步骤里不要写这几个命令与 Gitee API 的地址。
// R7 不看 gates.yml 的内容，也不看脚本里改写 GOOS 的写法；后者由 Show build info 一步在运行时核对产物。
// R8 不看 bash 一步的 set -e 及吞掉 sha256sum 失败的 || 写法，不核对 Get-FileHash 算的是不是下载的那个文件；
// 地址只认脚本里的 http(s) 字面量，其他步骤新增的下载不在其内；不看经 GITHUB_ENV 改写这六个变量的写法。
//
// 变异自证：TestReleaseWorkflowCatchesMutations 对 release.yml 原文逐条施加变异，每条须被对应规则
// 报出；R7、R8 的变异与放行写法分别见 TestReleaseWorkflowGateAndTargetEdgeCases、
// TestReleaseWorkflowToolDownloadEdgeCases。另在工作区直接改 release.yml
// 实测过（TestReleaseWorkflowPublishGuards 均红，改回即绿）：
// 删掉 Create Release Draft (本仓库) 的 if（R3）、判据去掉 event_name（R1）、Create Sentry release
// 的凭据去掉门控（R4）、environment 写死为 build-production（R2）、删掉 Create Release (Gitee mirror)
// 的 if（R3，#208）、删掉 Prune old releases (Gitee mirror) 的 if（R3，#209）、发版作业加 if: always()
// （R7）、发版作业删掉 needs: gates（R7）、构建步骤删掉 GOOS（R7）、Set up PowerShell 的 curl 去掉
// --max-time（R5）、删掉 Set up PowerShell 的 sha256sum -c 一行（R8）、Set up GitHub CLI 的下载地址改为
// latest（R8）、Install sentry-cli 的比对改用 GH_CLI_SHA256（R8）（后七条 #286）。

import (
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const releaseWorkflowPath = ".github/workflows/release.yml"

const (
	releaseJobID             = "release"
	publishPredicate         = "${{ github.event_name == 'push' && github.ref_type == 'tag' }}"
	releaseEnvExpr           = "${{ github.event_name == 'push' && github.ref_type == 'tag' && 'build-production' || 'build-dev' }}"
	publishCondition         = "env.PUBLISH == 'true'"
	publishActionUses        = "softprops/action-gh-release"
	sentrySetCommitsStepName = "Associate commits to Sentry release"
	gatesJobID               = "gates"
	gatesWorkflowUses        = "./.github/workflows/gates.yml"
	buildStepName            = "Build Windows executable"
)

// buildTarget 是交叉编译的目标平台，只在 buildStepName 一步的步骤级 env 定义（R7）。
var buildTarget = []struct{ key, value string }{{"GOOS", "windows"}, {"GOARCH", "amd64"}}

// toolDownloads 是发版作业下载外部工具的三步（R8）。url 是该步脚本里唯一允许出现的地址，版本只经 versionVar
// 拼入；use 匹配首次解压或执行下载物的命令，SHA-256 校验须在它之前。
var toolDownloads = []struct {
	step, versionVar, shaVar, url string
	use                           *regexp.Regexp
}{
	{"Set up PowerShell", "PWSH_VERSION", "PWSH_SHA256",
		"https://github.com/PowerShell/PowerShell/releases/download/v${PWSH_VERSION}/powershell-${PWSH_VERSION}-linux-x64.tar.gz", toolTar},
	{"Set up GitHub CLI", "GH_CLI_VERSION", "GH_CLI_SHA256",
		"https://github.com/cli/cli/releases/download/v${env:GH_CLI_VERSION}/gh_${env:GH_CLI_VERSION}_linux_amd64.tar.gz", toolTar},
	{"Install sentry-cli", "SENTRY_CLI_VERSION", "SENTRY_CLI_SHA256",
		"https://github.com/getsentry/sentry-cli/releases/download/${env:SENTRY_CLI_VERSION}/sentry-cli-Linux-x86_64", psRunExe},
}

// R8：工具下载核对用正则（toolTar、psRunExe、shSHA256Check 用于去掉引号内容之后的语句）。
var (
	toolURL       = regexp.MustCompile("https?://[^\\s\"'`]+")
	toolVersion   = regexp.MustCompile(`^\d+\.\d+\.\d+$`)
	toolSHA256    = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)
	toolTar       = regexp.MustCompile(`(?:^|[\s(/])tar\s`)
	psRunExe      = regexp.MustCompile(`&\s*\$exe\b`)
	shSHA256Check = regexp.MustCompile(`(?:^|[\s(/])sha256sum\s(?:.*\s)?(?:-c|--check)(?:\s|$)`)
	psGetFileHash = regexp.MustCompile(`(?i)^\$(\w+)\s*=\s*\(?\s*Get-FileHash\b`)
	psNonZeroInt  = regexp.MustCompile(`^[1-9]\d*$`)
)

// publishSecrets 是只在发布时才可引用的凭据。
var publishSecrets = []string{"GH_DOTCOM_TOKEN", "GITEE_TOKEN", "SENTRY_AUTH_TOKEN"}

// publishCommands 出现在某步脚本里，该步即为发布步骤。按名字调用 sentry-cli 的两种写法也算，R3 另报它们。
var publishCommands = []string{"gh release", "generate-notes", "gitee.com/api", "SENTRY_CLI releases", "SENTRY_CLI deploys",
	"sentry-cli releases", "sentry-cli deploys"}

// bareSentryCLI 是按名字调用 sentry-cli：取到的可能是 PATH 里未经校验的另一份。
var bareSentryCLI = regexp.MustCompile(`(?m)^\s*sentry-cli\s`)

// psHTTPCommand 匹配 PowerShell HTTP 请求命令（不区分大小写）。
var psHTTPCommand = regexp.MustCompile(`(?i)\bInvoke-(?:RestMethod|WebRequest)\b`)

// psTimeoutSec 匹配合法正整数 -TimeoutSec 参数（支持空格或冒号分隔，拒绝 0、负数与非正整数）。
var psTimeoutSec = regexp.MustCompile(`(?i)(?:^|\s)-TimeoutSec(?:\s+|:)[1-9]\d*(?:\s|$|[;|\)\}])`)

// curlCommand 匹配作为命令词出现的 curl（第 1 组），前面是行首、空白、分隔符、括号或路径分隔符。
// 引号内的 curl 也算：宁可误报，不漏掉 "$(curl ...)" 这类写法。
var curlCommand = regexp.MustCompile(`(?:^|[\s;&|(/])(curl)(?:\s|$)`)

// curlMaxTime 匹配正整数 --max-time 参数（curl 不认 --max-time=60 的写法，拒绝 0、负数与小数）。
var curlMaxTime = regexp.MustCompile(`(?:^|\s)--max-time\s+[1-9]\d*(?:\s|$)`)

// R6：Sentry set-commits 命令行与失败分支核对用正则。
var (
	psSentrySetCommits  = regexp.MustCompile(`(?i)(?:^\s*|[;&|{(=]\s*)(&\s+\$\{?env:SENTRY_CLI\}?\s+releases\s+set-commits(?:\s|$))`)
	psFlagAuto          = regexp.MustCompile(`(?:^|\s)--auto(?:\s|$)`)
	psFlagIgnoreMissing = regexp.MustCompile(`(?:^|\s)--ignore-missing(?:\s|$)`)
	psLastExitNonZeroIf = regexp.MustCompile(`(?i)\bif\s*\(\s*(?:\$LASTEXITCODE(?:\s+-ne\s+0)?|0\s+-ne\s+\$LASTEXITCODE)\s*\)\s*\{`)
	psAddContentCmd     = regexp.MustCompile(`(?i)(?:^\s*|[;&|{(]\s*)(Add-Content)\b`)
	psOutFileCmd        = regexp.MustCompile(`(?i)(?:^\s*|[;&|{(]\s*)(Out-File)\b`)
	psStepSummaryToken  = regexp.MustCompile(`(?i)^(?:\$\{?env:GITHUB_STEP_SUMMARY\}?|"\$\{?env:GITHUB_STEP_SUMMARY\}?")$`)
	psRedirAppend       = regexp.MustCompile(`>>`)
	psStepSummaryTarget = regexp.MustCompile(`(?i)^\s*(?:\$\{?env:GITHUB_STEP_SUMMARY\}?|"\$\{?env:GITHUB_STEP_SUMMARY\}?")(?:[\s;|\)\}]|$)`)
	psVarAssign         = regexp.MustCompile(`(?i)^\$([A-Za-z_]\w*)\s*=\s*(.+)$`)
	psAnyVarAssignName  = regexp.MustCompile(`(?i)\$([A-Za-z_]\w*)\s*=`)
	psExitCmd           = regexp.MustCompile(`(?i)^exit(?:\s+(.*))?$`)
	psExitWord          = regexp.MustCompile(`(?i)\bexit\b`)
	psLastExitVar       = regexp.MustCompile(`(?i)^\$LASTEXITCODE$`)
	psSimpleVar         = regexp.MustCompile(`(?i)^\$([A-Za-z_]\w*)$`)
)

// psFileWriteSwitches 是 Add-Content / Out-File 常见开关参数（小写），不消费后续词元。
var psFileWriteSwitches = map[string]bool{
	"append":       true,
	"asbytestream": true,
	"confirm":      true,
	"debug":        true,
	"force":        true,
	"noclobber":    true,
	"nonewline":    true,
	"passthru":     true,
	"raw":          true,
	"verbose":      true,
	"whatif":       true,
}

// knownPublishSteps 是 release.yml 的全部发布步骤。新增或改名发布步骤要同步这里，扫描认不出某一步时也在这里暴露。
var knownPublishSteps = []string{
	sentrySetCommitsStepName,
	"Create Release (Gitee mirror)",
	"Create Release Draft (dotcom mirror)",
	"Create Release Draft (本仓库)",
	"Create Sentry release",
	"Finalize Sentry release",
	"Generate release notes (dotcom mirror)",
	"Prune old releases (Gitee mirror)",
}

type workflowFile struct {
	Env  map[string]any         `yaml:"env"`
	Jobs map[string]workflowJob `yaml:"jobs"`
}

type workflowJob struct {
	TimeoutMinutes int    `yaml:"timeout-minutes"`
	Needs          any    `yaml:"needs"`
	Uses           string `yaml:"uses"`
	// If 按节点读：if: !cancelled() 在 YAML 里是带标签的空值，读成字符串即与没写无法区分。
	If          yaml.Node      `yaml:"if"`
	Env         map[string]any `yaml:"env"`
	Environment any            `yaml:"environment"`
	Defaults    struct {
		Run struct {
			Shell string `yaml:"shell"`
		} `yaml:"run"`
	} `yaml:"defaults"`
	Steps []workflowStep `yaml:"steps"`
}

type workflowStep struct {
	Name            string         `yaml:"name"`
	If              string         `yaml:"if"`
	ContinueOnError bool           `yaml:"continue-on-error"`
	Uses            string         `yaml:"uses"`
	Shell           string         `yaml:"shell"`
	Run             string         `yaml:"run"`
	Env             map[string]any `yaml:"env"`
}

func isPublishStep(s workflowStep) bool {
	if strings.HasPrefix(s.Uses, publishActionUses) {
		return true
	}
	for _, c := range publishCommands {
		if strings.Contains(s.Run, c) {
			return true
		}
	}
	return false
}

// psLogicalStatements 将 PowerShell 脚本规范化为逻辑语句：剥除引号外的 <# ... #> 块注释与
// 整行/行尾 # 注释，合并反引号续行与跨行的 @{ ... } 哈希表字面量（普通控制流块 { 不合并）。
func psLogicalStatements(script string) []string {
	normalized := stripPSBlockComments(strings.ReplaceAll(script, "\r\n", "\n"))
	var stmts []string
	var cur strings.Builder
	hashDepth := 0

	flush := func() {
		if cur.Len() > 0 {
			stmts = append(stmts, cur.String())
			cur.Reset()
		}
	}

	for _, raw := range strings.Split(normalized, "\n") {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		line := stripPSInlineComment(trimmed)
		if line == "" {
			continue
		}

		continued := endsWithPSContinuation(line)
		if continued {
			line = strings.TrimRight(line[:len(line)-1], " \t")
		}

		if cur.Len() > 0 {
			cur.WriteByte(' ')
		}
		cur.WriteString(line)

		hashDepth = updatePSHashDepth(line, hashDepth)
		if !continued && hashDepth == 0 {
			flush()
		}
	}
	flush()
	return stmts
}

// stripPSBlockComments 剥除引号与单行 # 注释之外的 PowerShell <# ... #> 块注释（替换为空格并保留换行）。
func stripPSBlockComments(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	var quote byte
	for i := 0; i < len(s); i++ {
		if next, inQuote := consumePSQuote(s, i, &quote); inQuote {
			b.WriteString(s[i : next+1])
			i = next
			continue
		}
		switch s[i] {
		case '\'', '"':
			quote = s[i]
			b.WriteByte(s[i])
		case '#':
			// 单行注释直到行尾，其中的 <# 不开启块注释。
			if i == 0 || strings.ContainsRune("\n \t;|(){}", rune(s[i-1])) {
				end := strings.IndexByte(s[i:], '\n')
				if end < 0 {
					b.WriteString(s[i:])
					return b.String()
				}
				b.WriteString(s[i : i+end])
				i += end - 1
				continue
			}
			b.WriteByte('#')
		case '<':
			if i+1 < len(s) && s[i+1] == '#' && (i == 0 || strings.ContainsRune("\n \t;|(){}", rune(s[i-1]))) {
				b.WriteString("  ")
				i += 2
				for i < len(s) {
					if s[i] == '#' && i+1 < len(s) && s[i+1] == '>' {
						b.WriteString("  ")
						i++
						break
					}
					if s[i] == '\n' {
						b.WriteByte('\n')
					} else {
						b.WriteByte(' ')
					}
					i++
				}
				continue
			}
			b.WriteByte('<')
		default:
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

// consumePSQuote 推进 PowerShell 单双引号内的字符与转义；若 s[i] 在引号内或关闭当前引号，返回新下标与 true。
func consumePSQuote(s string, i int, quote *byte) (int, bool) {
	switch *quote {
	case '\'':
		if s[i] == '\'' {
			if i+1 < len(s) && s[i+1] == '\'' {
				return i + 1, true
			}
			*quote = 0
		}
		return i, true
	case '"':
		if s[i] == '`' && i+1 < len(s) {
			return i + 1, true
		}
		if s[i] == '"' {
			*quote = 0
		}
		return i, true
	}
	return i, false
}

func stripPSInlineComment(line string) string {
	var quote byte
	for i := 0; i < len(line); i++ {
		if next, inQuote := consumePSQuote(line, i, &quote); inQuote {
			i = next
			continue
		}
		switch line[i] {
		case '\'', '"':
			quote = line[i]
		case '#':
			if i == 0 || strings.ContainsRune(" \t;|({}", rune(line[i-1])) {
				return strings.TrimRight(line[:i], " \t")
			}
		}
	}
	return strings.TrimRight(line, " \t")
}

func endsWithPSContinuation(line string) bool {
	n := 0
	for i := len(line) - 1; i >= 0 && line[i] == '`'; i-- {
		n++
	}
	return n%2 == 1
}

func updatePSHashDepth(line string, depth int) int {
	var quote byte
	for i := 0; i < len(line); i++ {
		if next, inQuote := consumePSQuote(line, i, &quote); inQuote {
			i = next
			continue
		}
		switch line[i] {
		case '\'', '"':
			quote = line[i]
		case '@':
			if depth == 0 && i+1 < len(line) && line[i+1] == '{' {
				depth = 1
				i++
			}
		case '{':
			if depth > 0 {
				depth++
			}
		case '}':
			if depth > 0 {
				depth--
			}
		}
	}
	return depth
}

// psCallArgs 返回从 stmt[start:] 开始的单次命令调用的顶层参数文本：
// 跳过引号字面量与嵌套 (...) / { ... } 内部文本，遇到当前层级的 ;、|、&& 或外层闭合括号即止。
func psCallArgs(stmt string, start int) string {
	var b strings.Builder
	var quote byte
	paren, brace := 0, 0

	for i := start; i < len(stmt); i++ {
		if next, inQuote := consumePSQuote(stmt, i, &quote); inQuote {
			i = next
			if quote == 0 {
				b.WriteByte(' ')
			}
			continue
		}
		c := stmt[i]
		switch c {
		case '\'', '"':
			quote = c
			b.WriteByte(' ')
		case '(':
			paren++
			b.WriteByte(' ')
		case ')':
			paren--
			if paren < 0 {
				return b.String()
			}
			b.WriteByte(' ')
		case '{':
			brace++
			b.WriteByte(' ')
		case '}':
			brace--
			if brace < 0 {
				return b.String()
			}
			b.WriteByte(' ')
		case ';', '|':
			if paren == 0 && brace == 0 {
				return b.String()
			}
		case '&':
			if paren == 0 && brace == 0 && i+1 < len(stmt) && stmt[i+1] == '&' {
				return b.String()
			}
			if paren == 0 && brace == 0 {
				b.WriteByte(c)
			}
		default:
			if paren == 0 && brace == 0 {
				b.WriteByte(c)
			}
		}
	}
	return b.String()
}

// psMaskQuoted 将 PowerShell 单双引号字面量（含引号本身）替换为空格，保持字节长度与偏移不变。
func psMaskQuoted(s string) string {
	b := []byte(s)
	var quote byte
	for i := 0; i < len(b); i++ {
		if next, inQuote := consumePSQuote(s, i, &quote); inQuote {
			for j := i; j <= next; j++ {
				if b[j] != '\n' {
					b[j] = ' '
				}
			}
			i = next
			continue
		}
		if b[i] == '\'' || b[i] == '"' {
			quote = b[i]
			b[i] = ' '
		}
	}
	return string(b)
}

// psRawCommandSegment 返回从 rawLine[start:] 开始、按 maskedLine 定位的单次命令原始切片，
// 遇到当前层级的 ;、|、&& 或外层闭合括号即止。
func psRawCommandSegment(rawLine, maskedLine string, start int) string {
	paren, brace := 0, 0
	for i := start; i < len(maskedLine); i++ {
		switch maskedLine[i] {
		case '(':
			paren++
		case ')':
			paren--
			if paren < 0 {
				return rawLine[start:i]
			}
		case '{':
			brace++
		case '}':
			brace--
			if brace < 0 {
				return rawLine[start:i]
			}
		case ';', '|':
			if paren == 0 && brace == 0 {
				return rawLine[start:i]
			}
		case '&':
			if paren == 0 && brace == 0 && i+1 < len(maskedLine) && maskedLine[i+1] == '&' {
				return rawLine[start:i]
			}
		}
	}
	return rawLine[start:]
}

func psFindMatchingBrace(masked string, openIdx int) int {
	depth := 0
	for i := openIdx; i < len(masked); i++ {
		switch masked[i] {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

// psSplitCommandTokens 按顶层空白切分单条 PowerShell 命令的词元，保持引号字符串与成对 ()/{} 完整。
func psSplitCommandTokens(cmd string) []string {
	var tokens []string
	var cur strings.Builder
	var quote byte
	paren, brace := 0, 0
	flush := func() {
		if cur.Len() > 0 {
			tokens = append(tokens, cur.String())
			cur.Reset()
		}
	}
	for i := 0; i < len(cmd); i++ {
		if next, inQuote := consumePSQuote(cmd, i, &quote); inQuote {
			cur.WriteString(cmd[i : next+1])
			i = next
			continue
		}
		c := cmd[i]
		switch c {
		case '\'', '"':
			quote = c
			cur.WriteByte(c)
		case '(':
			paren++
			cur.WriteByte(c)
		case ')':
			if paren > 0 {
				paren--
			}
			cur.WriteByte(c)
		case '{':
			brace++
			cur.WriteByte(c)
		case '}':
			if brace > 0 {
				brace--
			}
			cur.WriteByte(c)
		case ' ', '\t':
			if paren == 0 && brace == 0 {
				flush()
			} else {
				cur.WriteByte(c)
			}
		default:
			cur.WriteByte(c)
		}
	}
	flush()
	return tokens
}

func isPSParamToken(tok string) bool {
	if len(tok) < 2 || tok[0] != '-' {
		return false
	}
	c := tok[1]
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

// psCommandWritesStepSummary 严格核对单条 Add-Content / Out-File 命令将 $env:GITHUB_STEP_SUMMARY
// 绑定为目标路径（显式 -Path/-LiteralPath/Out-File 的 -FilePath，或无显式路径时的 Position 0 位置参数），
// 并要求 Out-File 显式携带 -Append。
func psCommandWritesStepSummary(rawCmd string, isOutFile bool) bool {
	tokens := psSplitCommandTokens(rawCmd)
	if len(tokens) < 2 {
		return false
	}
	hasAppend := !isOutFile
	hasExplicitPath := false
	explicitPathIsSummary := false
	var positional []string
	endOfParams := false

	for i := 1; i < len(tokens); i++ {
		tok := tokens[i]
		if !endOfParams && tok == "--" {
			endOfParams = true
			continue
		}
		if !endOfParams && isPSParamToken(tok) {
			name, inlineVal, hasColon := strings.Cut(tok[1:], ":")
			lowerName := strings.ToLower(name)
			if lowerName == "append" {
				if !hasColon {
					hasAppend = true
				} else {
					hasAppend = strings.EqualFold(inlineVal, "$true") || inlineVal == "1"
				}
				continue
			}
			isPathParam := lowerName == "path" || lowerName == "literalpath" || (isOutFile && lowerName == "filepath")
			if isPathParam {
				if hasExplicitPath {
					return false
				}
				hasExplicitPath = true
				val := inlineVal
				if !hasColon {
					if i+1 >= len(tokens) {
						return false
					}
					i++
					val = tokens[i]
				}
				explicitPathIsSummary = psStepSummaryToken.MatchString(val)
				continue
			}
			if hasColon || psFileWriteSwitches[lowerName] {
				continue
			}
			if i+1 < len(tokens) {
				i++
			}
			continue
		}
		positional = append(positional, tok)
	}
	if !hasAppend {
		return false
	}
	if hasExplicitPath {
		return explicitPathIsSummary
	}
	return len(positional) > 0 && psStepSummaryToken.MatchString(positional[0])
}

// psBranchWritesStepSummary 判定分支体中是否包含向 $env:GITHUB_STEP_SUMMARY 追加写入的命令。
func psBranchWritesStepSummary(branchRaw, branchMasked string) bool {
	rawLines := strings.Split(branchRaw, "\n")
	maskedLines := strings.Split(branchMasked, "\n")
	for i := range rawLines {
		rawLine, maskedLine := rawLines[i], maskedLines[i]
		for _, loc := range psRedirAppend.FindAllStringIndex(maskedLine, -1) {
			if loc[0] > 0 && (maskedLine[loc[0]-1] == '>' || (maskedLine[loc[0]-1] >= '0' && maskedLine[loc[0]-1] <= '9')) {
				continue
			}
			if psStepSummaryTarget.MatchString(rawLine[loc[1]:]) {
				return true
			}
		}
		for _, loc := range psAddContentCmd.FindAllStringSubmatchIndex(maskedLine, -1) {
			rawCmd := psRawCommandSegment(rawLine, maskedLine, loc[2])
			if psCommandWritesStepSummary(rawCmd, false) {
				return true
			}
		}
		for _, loc := range psOutFileCmd.FindAllStringSubmatchIndex(maskedLine, -1) {
			rawCmd := psRawCommandSegment(rawLine, maskedLine, loc[2])
			if psCommandWritesStepSummary(rawCmd, true) {
				return true
			}
		}
	}
	return false
}

type psTopLevelCmd struct {
	text  string
	start int
}

// psTopLevelCommands 提取 branchMasked 顶层（跳过嵌套 { ... } 块）的各条命令及其起始偏移。
func psTopLevelCommands(branchMasked string) []psTopLevelCmd {
	var cmds []psTopLevelCmd
	var cur strings.Builder
	cmdStart := -1
	brace, paren := 0, 0
	flush := func() {
		if s := strings.TrimSpace(cur.String()); s != "" {
			cmds = append(cmds, psTopLevelCmd{text: s, start: cmdStart})
		}
		cur.Reset()
		cmdStart = -1
	}
	appendByte := func(i int, c byte) {
		if cmdStart < 0 && c != ' ' && c != '\t' && c != '\r' && c != '\n' {
			cmdStart = i
		}
		cur.WriteByte(c)
	}
	for i := 0; i < len(branchMasked); i++ {
		c := branchMasked[i]
		if brace > 0 {
			switch c {
			case '{':
				brace++
			case '}':
				brace--
			}
			continue
		}
		switch c {
		case '{':
			flush()
			brace = 1
		case '}':
			flush()
		case '(':
			paren++
			appendByte(i, c)
		case ')':
			if paren > 0 {
				paren--
			}
			appendByte(i, c)
		case '\n', ';':
			if paren == 0 {
				flush()
			} else {
				appendByte(i, c)
			}
		default:
			appendByte(i, c)
		}
	}
	flush()
	return cmds
}

// psBranchFirstExit 查找分支顶层首次出现的无条件 exit，返回其在 branchMasked 中的起始偏移，
// 并判定该首次 exit 是否直接保留了 $LASTEXITCODE（或经顶层赋值链传递的 $LASTEXITCODE），
// 拒绝固定整数退出码（含 exit 0 / exit 1）、裸 exit、未绑定 $LASTEXITCODE 的变量以及含 exit 的 &&/|| 条件链。
// 未找到合法顶层 exit 时返回 (-1, false)。
func psBranchFirstExit(branchMasked string) (int, bool) {
	lastExitVars := make(map[string]bool)
	for _, cmd := range psTopLevelCommands(branchMasked) {
		if strings.Contains(cmd.text, "&&") || strings.Contains(cmd.text, "||") {
			if psExitWord.MatchString(cmd.text) {
				return -1, false
			}
			for _, m := range psAnyVarAssignName.FindAllStringSubmatch(cmd.text, -1) {
				delete(lastExitVars, strings.ToLower(m[1]))
			}
			continue
		}
		if m := psVarAssign.FindStringSubmatch(cmd.text); m != nil {
			name := strings.ToLower(m[1])
			rhs := strings.TrimSpace(m[2])
			if psLastExitVar.MatchString(rhs) {
				lastExitVars[name] = true
			} else if vm := psSimpleVar.FindStringSubmatch(rhs); vm != nil && lastExitVars[strings.ToLower(vm[1])] {
				lastExitVars[name] = true
			} else {
				delete(lastExitVars, name)
			}
			continue
		}
		if m := psExitCmd.FindStringSubmatch(cmd.text); m != nil {
			arg := strings.TrimSpace(m[1])
			if psLastExitVar.MatchString(arg) {
				return cmd.start, true
			}
			if vm := psSimpleVar.FindStringSubmatch(arg); vm != nil && lastExitVars[strings.ToLower(vm[1])] {
				return cmd.start, true
			}
			return cmd.start, false
		}
	}
	return -1, false
}

// checkSentrySetCommitsRun 核对 Associate commits to Sentry release 步骤脚本是否满足 R6 要求。
func checkSentrySetCommitsRun(stepName, run string, report func(rule, format string, args ...any)) {
	stmts := psLogicalStatements(run)
	setCommitsIdx := -1
	var setCommitsArgs string
	var sameLineTail string

	for i, stmt := range stmts {
		masked := psMaskQuoted(stmt)
		loc := psSentrySetCommits.FindStringSubmatchIndex(masked)
		if loc == nil {
			continue
		}
		ampIdx := loc[2]
		setCommitsIdx = i
		setCommitsArgs = psCallArgs(stmt, ampIdx)
		rawCmd := psRawCommandSegment(stmt, masked, ampIdx)
		if end := ampIdx + len(rawCmd); end < len(stmt) && stmt[end] == ';' {
			sameLineTail = strings.TrimSpace(stmt[end+1:])
		}
		break
	}

	if setCommitsIdx < 0 {
		report("R6", "步骤 %q 缺少经 $env:SENTRY_CLI 调用的 releases set-commits 语句", stepName)
		return
	}
	if !psFlagAuto.MatchString(setCommitsArgs) || !psFlagIgnoreMissing.MatchString(setCommitsArgs) {
		report("R6", "步骤 %q 的 releases set-commits 调用须同时携带 --auto 与 --ignore-missing", stepName)
	}

	var afterRaw []string
	if sameLineTail != "" {
		afterRaw = append(afterRaw, sameLineTail)
	}
	afterRaw = append(afterRaw, stmts[setCommitsIdx+1:]...)
	afterMasked := make([]string, len(afterRaw))
	for i, s := range afterRaw {
		afterMasked[i] = psMaskQuoted(s)
	}
	afterRawJoined := strings.Join(afterRaw, "\n")
	afterMaskedJoined := strings.Join(afterMasked, "\n")

	matches := psLastExitNonZeroIf.FindAllStringIndex(afterMaskedJoined, -1)
	if len(matches) == 0 {
		report("R6", "步骤 %q 在 releases set-commits 之后缺少 $LASTEXITCODE 非零检查分支", stepName)
		return
	}

	anySummary, anyExit, anyBoth := false, false, false
	for _, m := range matches {
		openBrace := m[1] - 1
		closeBrace := psFindMatchingBrace(afterMaskedJoined, openBrace)
		if closeBrace < 0 {
			continue
		}
		bRaw := afterRawJoined[openBrace+1 : closeBrace]
		bMasked := afterMaskedJoined[openBrace+1 : closeBrace]
		exitStart, wExit := psBranchFirstExit(bMasked)
		summaryRaw, summaryMasked := bRaw, bMasked
		if exitStart >= 0 {
			summaryRaw, summaryMasked = bRaw[:exitStart], bMasked[:exitStart]
		}
		wSummary := psBranchWritesStepSummary(summaryRaw, summaryMasked)
		if wSummary {
			anySummary = true
		}
		if wExit {
			anyExit = true
		}
		if wSummary && wExit {
			anyBoth = true
		}
	}
	if !anyBoth {
		if !anySummary {
			report("R6", "步骤 %q 的 $LASTEXITCODE 非零分支未在首次 exit 前向 $env:GITHUB_STEP_SUMMARY 追加告警", stepName)
		}
		if !anyExit {
			report("R6", "步骤 %q 的 $LASTEXITCODE 非零分支未以原退出码 $LASTEXITCODE exit", stepName)
		}
		if anySummary && anyExit {
			report("R6", "步骤 %q 未在同一个 $LASTEXITCODE 非零分支内先追加 $env:GITHUB_STEP_SUMMARY 再以原退出码 exit", stepName)
		}
	}
}

// shCommands 把 bash 脚本切成单条命令：去掉引号外以 # 起头的注释，合并行尾反斜杠续行，在引号外的
// seps 字符处切开（R5 用 "\n;|&" 按命令切，R8 不含 | 即按管道切）。每条命令给出原文与把引号内字符
// 换成空格的版本（偏移相同）。
func shCommands(script, seps string) (raw, masked []string) {
	var r, m strings.Builder
	var quote byte
	flush := func() {
		if strings.TrimSpace(r.String()) != "" {
			raw, masked = append(raw, r.String()), append(masked, m.String())
		}
		r.Reset()
		m.Reset()
	}
	s := strings.ReplaceAll(script, "\r\n", "\n")
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case quote == '\'':
			if c == '\'' {
				quote = 0
			}
		case quote == '"':
			if c == '\\' && i+1 < len(s) {
				r.WriteByte(c)
				m.WriteByte(' ')
				i++
				c = s[i]
			} else if c == '"' {
				quote = 0
			}
		case c == '\\' && i+1 < len(s) && s[i+1] == '\n':
			i++
			r.WriteByte(' ')
			m.WriteByte(' ')
			continue
		case c == '\'' || c == '"':
			quote = c
		case c == '#' && (i == 0 || strings.IndexByte(" \t\n;|&(", s[i-1]) >= 0):
			for i+1 < len(s) && s[i+1] != '\n' {
				i++
			}
			continue
		case strings.IndexByte(seps, c) >= 0:
			flush()
			continue
		default:
			r.WriteByte(c)
			m.WriteByte(c)
			continue
		}
		// 引号与引号内的字符：原文照写，masked 里换成空格。
		r.WriteByte(c)
		m.WriteByte(' ')
	}
	flush()
	return raw, masked
}

// curlWithoutMaxTime 返回 run 中未带正整数 --max-time 的 curl 命令个数。shell 为该步生效的 shell：
// pwsh 按 PowerShell 规范化（反引号续行、<# #> 块注释），其余按 bash。--max-time 只认引号外的。
func curlWithoutMaxTime(shell, run string) int {
	n := 0
	if isPwshShell(shell) {
		for _, stmt := range psLogicalStatements(run) {
			for _, loc := range curlCommand.FindAllStringSubmatchIndex(stmt, -1) {
				if !curlMaxTime.MatchString(psCallArgs(stmt, loc[2])) {
					n++
				}
			}
		}
		return n
	}
	raw, masked := shCommands(run, "\n;|&")
	for i := range raw {
		if curlCommand.MatchString(raw[i]) && !curlMaxTime.MatchString(masked[i]) {
			n++
		}
	}
	return n
}

func isPwshShell(shell string) bool {
	return strings.HasPrefix(shell, "pwsh") || strings.HasPrefix(shell, "powershell")
}

// psHashCheckIndex 返回 masked（已去引号的 PowerShell 语句）中第一处 SHA-256 比对所在的下标，没有为 -1：
// 先有 $h = (Get-FileHash ...)，其后 if ($h -ne $env:<shaVar>) {，块内首个顶层 exit 为非零整数。
func psHashCheckIndex(masked []string, shaVar string) int {
	env := `\$\{?env:` + shaVar + `\}?`
	cmp := regexp.MustCompile(`(?i)^if\s*\(\s*(?:\$\{?(\w+)\}?\s+-ne\s+` + env + `|` + env + `\s+-ne\s+\$\{?(\w+)\}?)\s*\)\s*\{`)
	hashVars := map[string]bool{}
	for i, stmt := range masked {
		if m := psGetFileHash.FindStringSubmatch(stmt); m != nil {
			hashVars[strings.ToLower(m[1])] = true
			continue
		}
		m := cmp.FindStringSubmatch(stmt)
		if m == nil || !hashVars[strings.ToLower(m[1]+m[2])] {
			continue
		}
		rest := strings.Join(masked[i:], "\n")
		open := len(m[0]) - 1
		end := psFindMatchingBrace(rest, open)
		if end < 0 {
			continue
		}
		for _, cmd := range psTopLevelCommands(rest[open+1 : end]) {
			if e := psExitCmd.FindStringSubmatch(cmd.text); e != nil {
				if psNonZeroInt.MatchString(strings.TrimSpace(e[1])) {
					return i
				}
				break
			}
		}
	}
	return -1
}

// toolScript 按 shell 把 run 切成语句（bash 一条管道算一条，注释不算），返回其中的全部地址、按 shaVar
// 校验 SHA-256 的语句下标与首条匹配 use 的语句下标（没有为 -1）。
func toolScript(shell, run, shaVar string, use *regexp.Regexp) (urls []string, verify, first int) {
	var raw, masked []string
	verify = -1
	if isPwshShell(shell) {
		raw = psLogicalStatements(run)
		for _, s := range raw {
			masked = append(masked, psMaskQuoted(s))
		}
		verify = psHashCheckIndex(masked, shaVar)
	} else {
		raw, masked = shCommands(run, "\n;&")
		ref := regexp.MustCompile(`\$\{?` + shaVar + `\b`)
		for i := range raw {
			if shSHA256Check.MatchString(masked[i]) && ref.MatchString(raw[i]) {
				verify = i
				break
			}
		}
	}
	for _, s := range raw {
		urls = append(urls, toolURL.FindAllString(s, -1)...)
	}
	return urls, verify, slices.IndexFunc(masked, use.MatchString)
}

// needsJob 判定作业的 needs（字符串或列表）是否含 id。
func needsJob(needs any, id string) bool {
	switch v := needs.(type) {
	case string:
		return v == id
	case []any:
		return slices.Contains(v, any(id))
	}
	return false
}

// envValue 返回 env 里 key 的取值（数字等按 YAML 原文的字面转成字符串）与是否定义。
func envValue(env map[string]any, key string) (string, bool) {
	v, ok := env[key]
	if !ok {
		return "", false
	}
	return fmt.Sprint(v), true
}

// checkReleaseWorkflow 返回 data（release.yml 的内容）违反 R1–R8 的各处，每条以规则名开头。
func checkReleaseWorkflow(data []byte) []string {
	var found []string
	report := func(rule, format string, args ...any) {
		found = append(found, rule+": "+fmt.Sprintf(format, args...))
	}

	var wf workflowFile
	if err := yaml.Unmarshal(data, &wf); err != nil {
		report("parse", "%v", err)
		return found
	}
	job, ok := wf.Jobs[releaseJobID]
	if !ok {
		report("R1", "没有作业 %s", releaseJobID)
		return found
	}

	// R1
	if got, _ := job.Env["PUBLISH"].(string); got != publishPredicate {
		report("R1", "jobs.%s.env.PUBLISH 为 %q，应为 %q", releaseJobID, got, publishPredicate)
	}
	if _, ok := wf.Env["PUBLISH"]; ok {
		report("R1", "workflow 级 env 定义了 PUBLISH")
	}
	for id, j := range wf.Jobs {
		if _, ok := j.Env["PUBLISH"]; ok && id != releaseJobID {
			report("R1", "作业 %s 的 env 定义了 PUBLISH", id)
		}
		for _, s := range j.Steps {
			if _, ok := s.Env["PUBLISH"]; ok {
				report("R1", "步骤 %q 的 env 定义了 PUBLISH", s.Name)
			}
			if strings.Contains(s.Run, "PUBLISH=") {
				report("R1", "步骤 %q 的脚本写了 PUBLISH=", s.Name)
			}
		}
	}

	// R2
	environment, _ := job.Environment.(map[string]any)
	if got, _ := environment["name"].(string); got != releaseEnvExpr {
		report("R2", "jobs.%s.environment.name 为 %q，应为 %q", releaseJobID, got, releaseEnvExpr)
	}

	// R3
	var publishing []string
	for _, j := range wf.Jobs {
		for _, s := range j.Steps {
			if !isPublishStep(s) {
				continue
			}
			publishing = append(publishing, s.Name)
			if s.If != publishCondition {
				report("R3", "发布步骤 %q 的 if 为 %q，应为 %q", s.Name, s.If, publishCondition)
			}
			if bareSentryCLI.MatchString(s.Run) {
				report("R3", "发布步骤 %q 按名字调用 sentry-cli，应经 $env:SENTRY_CLI", s.Name)
			}
		}
	}
	slices.Sort(publishing)
	if !slices.Equal(publishing, knownPublishSteps) {
		report("R3", "发布步骤为 %q，应为 %q", publishing, knownPublishSteps)
	}

	// R4
	text := string(data)
	for _, name := range publishSecrets {
		want := "${{ env.PUBLISH == 'true' && secrets." + name + " || '' }}"
		gated := 0
		for _, j := range wf.Jobs {
			for _, s := range j.Steps {
				for key, value := range s.Env {
					v, _ := value.(string)
					if !strings.Contains(v, "secrets."+name) {
						continue
					}
					if v != want {
						report("R4", "步骤 %q 的 env.%s 为 %q，应为 %q", s.Name, key, v, want)
						continue
					}
					gated++
				}
			}
		}
		refs := len(regexp.MustCompile(`secrets\.`+name+`\b`).FindAllStringIndex(text, -1))
		if refs != gated {
			report("R4", "secrets.%s 在文件里出现 %d 次，其中步骤级 env 里的门控写法只有 %d 次", name, refs, gated)
		}
	}

	// R5
	if job.TimeoutMinutes <= 0 || job.TimeoutMinutes > 60 {
		report("R5", "jobs.%s.timeout-minutes 为 %d，应在 1..60 之间", releaseJobID, job.TimeoutMinutes)
	}
	for _, j := range wf.Jobs {
		for _, s := range j.Steps {
			for _, stmt := range psLogicalStatements(s.Run) {
				for _, loc := range psHTTPCommand.FindAllStringIndex(stmt, -1) {
					cmd := stmt[loc[0]:loc[1]]
					if !psTimeoutSec.MatchString(psCallArgs(stmt, loc[0])) {
						report("R5", "步骤 %q 调用 %s 未显式指定正整数 -TimeoutSec", s.Name, cmd)
					}
				}
			}
			shell := s.Shell
			if shell == "" {
				shell = j.Defaults.Run.Shell
			}
			if n := curlWithoutMaxTime(shell, s.Run); n > 0 {
				report("R5", "步骤 %q 有 %d 处 curl 未显式指定正整数 --max-time", s.Name, n)
			}
		}
	}

	// R6
	foundSetCommits := false
	for _, s := range job.Steps {
		if s.Name != sentrySetCommitsStepName {
			continue
		}
		foundSetCommits = true
		if !s.ContinueOnError {
			report("R6", "步骤 %q 须保持 continue-on-error: true", s.Name)
		}
		checkSentrySetCommitsRun(s.Name, s.Run, report)
	}
	if !foundSetCommits {
		report("R6", "作业 %s 缺少步骤 %q", releaseJobID, sentrySetCommitsStepName)
	}

	// R7
	if !needsJob(job.Needs, gatesJobID) {
		report("R7", "jobs.%s.needs 为 %v，应含 %s", releaseJobID, job.Needs, gatesJobID)
	}
	if got := wf.Jobs[gatesJobID].Uses; got != gatesWorkflowUses {
		report("R7", "jobs.%s.uses 为 %q，应为 %q", gatesJobID, got, gatesWorkflowUses)
	}
	if job.If.Kind != 0 {
		report("R7", "jobs.%s 有作业级 if（%q %q），门禁失败或被跳过后仍可能运行", releaseJobID, job.If.Tag, job.If.Value)
	}
	var build *workflowStep
	builds := 0
	for i, s := range job.Steps {
		if s.Name == buildStepName {
			build = &job.Steps[i]
			builds++
		}
	}
	if builds != 1 {
		report("R7", "作业 %s 里名为 %q 的步骤有 %d 个，应恰为 1 个", releaseJobID, buildStepName, builds)
		build = nil
	}
	for _, t := range buildTarget {
		if _, ok := wf.Env[t.key]; ok {
			report("R7", "workflow 级 env 定义了 %s", t.key)
		}
		for id, j := range wf.Jobs {
			if _, ok := j.Env[t.key]; ok {
				report("R7", "作业 %s 的 env 定义了 %s", id, t.key)
			}
			for _, s := range j.Steps {
				if _, ok := s.Env[t.key]; ok && (id != releaseJobID || s.Name != buildStepName) {
					report("R7", "步骤 %q 的 env 定义了 %s，只应在 %q 定义", s.Name, t.key, buildStepName)
				}
			}
		}
		if build != nil {
			if got, _ := envValue(build.Env, t.key); got != t.value {
				report("R7", "步骤 %q 的 env.%s 为 %q，应为 %q", buildStepName, t.key, got, t.value)
			}
		}
	}
	if build != nil {
		cgo, ok := envValue(build.Env, "CGO_ENABLED")
		if !ok {
			cgo, ok = envValue(job.Env, "CGO_ENABLED")
		}
		if !ok {
			cgo, ok = envValue(wf.Env, "CGO_ENABLED")
		}
		if !ok || cgo != "0" {
			report("R7", "步骤 %q 生效的 CGO_ENABLED 为 %q（定义：%v），应为 0", buildStepName, cgo, ok)
		}
	}

	// R8
	for _, tool := range toolDownloads {
		if v, _ := envValue(job.Env, tool.versionVar); !toolVersion.MatchString(v) {
			report("R8", "jobs.%s.env.%s 为 %q，应为钉死的 X.Y.Z", releaseJobID, tool.versionVar, v)
		}
		if v, _ := envValue(job.Env, tool.shaVar); !toolSHA256.MatchString(v) {
			report("R8", "jobs.%s.env.%s 为 %q，应为 64 位十六进制字面量", releaseJobID, tool.shaVar, v)
		}
		// 步骤级 env 优先于作业级：在步骤里重定义会绕过上面两项核对。
		for _, s := range job.Steps {
			for _, key := range []string{tool.versionVar, tool.shaVar} {
				if _, ok := envValue(s.Env, key); ok {
					report("R8", "步骤 %q 在步骤级 env 定义了 %s，应只在 jobs.%s.env 定义", s.Name, key, releaseJobID)
				}
			}
		}
		var steps []workflowStep
		for _, s := range job.Steps {
			if s.Name == tool.step {
				steps = append(steps, s)
			}
		}
		if len(steps) != 1 {
			report("R8", "作业 %s 里名为 %q 的步骤有 %d 个，应恰为 1 个", releaseJobID, tool.step, len(steps))
			continue
		}
		shell := steps[0].Shell
		if shell == "" {
			shell = job.Defaults.Run.Shell
		}
		urls, verify, use := toolScript(shell, steps[0].Run, tool.shaVar, tool.use)
		if len(urls) == 0 || slices.ContainsFunc(urls, func(u string) bool { return u != tool.url }) {
			report("R8", "步骤 %q 的地址为 %q，应只有 %q", tool.step, urls, tool.url)
		}
		switch {
		case verify < 0:
			report("R8", "步骤 %q 没有按 %s 校验 SHA-256", tool.step, tool.shaVar)
		case use < 0:
			report("R8", "步骤 %q 认不出首次解压或执行下载物的命令（%s）", tool.step, tool.use)
		case verify > use:
			report("R8", "步骤 %q 按 %s 校验 SHA-256 在首次解压或执行之后", tool.step, tool.shaVar)
		}
	}
	return found
}

func readReleaseWorkflow(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(releaseWorkflowPath)
	if err != nil {
		t.Fatalf("读不到 %s: %v", releaseWorkflowPath, err)
	}
	return string(data)
}

// TestReleaseWorkflowPublishGuards 核对现行 release.yml 满足 R1–R8。
func TestReleaseWorkflowPublishGuards(t *testing.T) {
	for _, v := range checkReleaseWorkflow([]byte(readReleaseWorkflow(t))) {
		t.Error(v)
	}
}

// TestReleaseWorkflowCatchesMutations 对 release.yml 原文施加变异，每条须被对应规则报出。
// 变异的原文在文件里须恰好出现一次：release.yml 改动后对不上时本用例先报出来，而不是悄悄失效。
func TestReleaseWorkflowCatchesMutations(t *testing.T) {
	text := readReleaseWorkflow(t)
	const (
		guardedGH     = "${{ env.PUBLISH == 'true' && secrets.GH_DOTCOM_TOKEN || '' }}"
		guardedGitee  = "${{ env.PUBLISH == 'true' && secrets.GITEE_TOKEN || '' }}"
		guardedSentry = "${{ env.PUBLISH == 'true' && secrets.SENTRY_AUTH_TOKEN || '' }}"
	)
	for _, m := range []struct {
		name, rule, old, new string
	}{
		{"判据去掉 event_name（手动派发选 tag 时会发布）", "R1",
			"      PUBLISH: " + publishPredicate + "\n",
			"      PUBLISH: ${{ github.ref_type == 'tag' }}\n"},
		{"workflow 级 env 定义 PUBLISH", "R1",
			"\njobs:\n",
			"\nenv:\n  PUBLISH: 'true'\n\njobs:\n"},
		{"步骤级 env 覆盖 PUBLISH", "R1",
			"          SENTRY_DSN: ${{ secrets.SENTRY_DSN }}\n",
			"          SENTRY_DSN: ${{ secrets.SENTRY_DSN }}\n          PUBLISH: 'true'\n"},
		{"脚本经 GITHUB_ENV 改写 PUBLISH", "R1",
			"          Add-Content -Path $env:GITHUB_ENV -Value \"VERSION=${VERSION}\" -Encoding utf8\n",
			"          Add-Content -Path $env:GITHUB_ENV -Value \"VERSION=${VERSION}\" -Encoding utf8\n" +
				"          Add-Content -Path $env:GITHUB_ENV -Value \"PUBLISH=true\" -Encoding utf8\n"},
		{"environment 写死为 build-production", "R2",
			"      name: " + releaseEnvExpr + "\n",
			"      name: build-production\n"},
		{"删掉 Create Release Draft (本仓库) 的 if", "R3",
			"        if: " + publishCondition + "\n        uses: " + publishActionUses,
			"        uses: " + publishActionUses},
		{"Create Release Draft (dotcom mirror) 的 if 改成 always()", "R3",
			"      - name: Create Release Draft (dotcom mirror)\n        if: " + publishCondition + "\n",
			"      - name: Create Release Draft (dotcom mirror)\n        if: always()\n"},
		{"删掉 Finalize Sentry release 的 if", "R3",
			"      - name: Finalize Sentry release\n        if: " + publishCondition + "\n",
			"      - name: Finalize Sentry release\n"},
		{"Associate commits 改回按名字调用 sentry-cli", "R3",
			"          & $env:SENTRY_CLI releases set-commits $env:VERSION --auto --ignore-missing\n",
			"          sentry-cli releases set-commits $env:VERSION --auto --ignore-missing\n"},
		{"不发布的 Compose 一步里调 gh release", "R3",
			"            [IO.File]::WriteAllBytes($path, $notes.ToArray())\n",
			"            [IO.File]::WriteAllBytes($path, $notes.ToArray())\n            gh release view\n"},
		{"删掉 Create Release (Gitee mirror) 的 if", "R3",
			"      - name: Create Release (Gitee mirror)\n        if: " + publishCondition + "\n",
			"      - name: Create Release (Gitee mirror)\n"},
		{"不发布的 Compose 一步里调 Gitee API", "R3",
			"            $path = Join-Path $PWD $target.Path\n",
			"            $path = Join-Path $PWD $target.Path\n" +
				"            Invoke-RestMethod -Uri 'https://gitee.com/api/v5/repos/VTB-LINK/Metabox-Nexus-PlayerCap/releases'\n"},
		{"删掉 Prune old releases (Gitee mirror) 的 if", "R3",
			"      - name: Prune old releases (Gitee mirror)\n        if: " + publishCondition + "\n",
			"      - name: Prune old releases (Gitee mirror)\n"},
		{"GH_TOKEN 挪回作业级 env", "R4",
			"      SENTRY_ORG: kzmtech\n",
			"      GH_TOKEN: ${{ secrets.GH_DOTCOM_TOKEN }}\n      SENTRY_ORG: kzmtech\n"},
		{"Create Sentry release 的凭据去掉门控", "R4",
			"      - name: Create Sentry release\n        if: " + publishCondition + "\n        continue-on-error: true\n        env:\n          SENTRY_AUTH_TOKEN: " + guardedSentry + "\n",
			"      - name: Create Sentry release\n        if: " + publishCondition + "\n        continue-on-error: true\n        env:\n          SENTRY_AUTH_TOKEN: ${{ secrets.SENTRY_AUTH_TOKEN }}\n"},
		{"Create Release (Gitee mirror) 的令牌去掉门控", "R4",
			"      - name: Create Release (Gitee mirror)\n        if: " + publishCondition + "\n        env:\n          GITEE_TOKEN: " + guardedGitee + "\n",
			"      - name: Create Release (Gitee mirror)\n        if: " + publishCondition + "\n        env:\n          GITEE_TOKEN: ${{ secrets.GITEE_TOKEN }}\n"},
		{"Prune old releases (Gitee mirror) 的令牌去掉门控", "R4",
			"      - name: Prune old releases (Gitee mirror)\n        if: " + publishCondition + "\n        continue-on-error: true\n        env:\n          GITEE_TOKEN: " + guardedGitee + "\n",
			"      - name: Prune old releases (Gitee mirror)\n        if: " + publishCondition + "\n        continue-on-error: true\n        env:\n          GITEE_TOKEN: ${{ secrets.GITEE_TOKEN }}\n"},
		{"门控里的判据写反", "R4",
			"      - name: Generate release notes (dotcom mirror)\n        if: " + publishCondition + "\n        env:\n          GH_HOST: github.com\n          GH_TOKEN: " + guardedGH + "\n",
			"      - name: Generate release notes (dotcom mirror)\n        if: " + publishCondition + "\n        env:\n          GH_HOST: github.com\n          GH_TOKEN: ${{ env.PUBLISH != 'false' && secrets.GH_DOTCOM_TOKEN || '' }}\n"},
		{"softprops 的 with 里引用发布凭据", "R4",
			"          generate_release_notes: true\n",
			"          generate_release_notes: true\n          token: ${{ secrets.GH_DOTCOM_TOKEN }}\n"},
		{"删掉 release 作业的 timeout-minutes", "R5",
			"    timeout-minutes: 60\n",
			""},
		{"release 作业的 timeout-minutes 超过上限", "R5",
			"    timeout-minutes: 60\n",
			"    timeout-minutes: 61\n"},
		{"Set up GitHub CLI 的 Invoke-WebRequest 去掉 -TimeoutSec", "R5",
			" -OutFile $archive -TimeoutSec 120\n",
			" -OutFile $archive\n"},
		{"Set up PowerShell 的 curl 去掉 --max-time", "R5",
			"curl -fsSL --max-time 300 -o \"$archive\" \\\n",
			"curl -fsSL -o \"$archive\" \\\n"},
		{"Set up PowerShell 的 curl 将 --max-time 改为 0", "R5",
			"curl -fsSL --max-time 300 -o \"$archive\" \\\n",
			"curl -fsSL --max-time 0 -o \"$archive\" \\\n"},
		{"Create Release (Gitee mirror) 上传附件的 Invoke-RestMethod 去掉 -TimeoutSec", "R5",
			" -Headers $auth -TimeoutSec 600 -Form ",
			" -Headers $auth -Form "},
		{"Install sentry-cli 的 Invoke-WebRequest 将 -TimeoutSec 改为 0", "R5",
			" -OutFile $exe -TimeoutSec 120\n",
			" -OutFile $exe -TimeoutSec 0\n"},
		{"Associate commits 去掉 --ignore-missing", "R6",
			"          & $env:SENTRY_CLI releases set-commits $env:VERSION --auto --ignore-missing\n",
			"          & $env:SENTRY_CLI releases set-commits $env:VERSION --auto\n"},
		{"Associate commits 去掉 GITHUB_STEP_SUMMARY 写入", "R6",
			"              ) | Add-Content -Path $env:GITHUB_STEP_SUMMARY -Encoding utf8\n",
			"              ) | Out-Null\n"},
		{"Associate commits 去掉失败分支的非零退出", "R6",
			"            exit $code\n",
			""},
		{"Associate commits 失败分支改为 exit 0", "R6",
			"            exit $code\n",
			"            exit 0\n"},
		{"Associate commits 失败分支改为固定 exit 1", "R6",
			"            exit $code\n",
			"            exit 1\n"},
		{"Associate commits 将 exit 挪到 GITHUB_STEP_SUMMARY 写入之前", "R6",
			"            if ($env:GITHUB_STEP_SUMMARY) {\n" +
				"              @(\n" +
				"                \"### Warning: Sentry commit association failed\"\n" +
				"                \"\"\n" +
				"                \"- Release ``$env:VERSION``: commit association exited with code $code.\"\n" +
				"                \"- Release publishing was not blocked, but Suspect Commits will be unavailable in Sentry.\"\n" +
				"              ) | Add-Content -Path $env:GITHUB_STEP_SUMMARY -Encoding utf8\n" +
				"            }\n" +
				"            exit $code\n",
			"            exit $code\n" +
				"            if ($env:GITHUB_STEP_SUMMARY) {\n" +
				"              @(\n" +
				"                \"### Warning: Sentry commit association failed\"\n" +
				"                \"\"\n" +
				"                \"- Release ``$env:VERSION``: commit association exited with code $code.\"\n" +
				"                \"- Release publishing was not blocked, but Suspect Commits will be unavailable in Sentry.\"\n" +
				"              ) | Add-Content -Path $env:GITHUB_STEP_SUMMARY -Encoding utf8\n" +
				"            }\n"},
		{"Associate commits 去掉 continue-on-error: true", "R6",
			"      - name: Associate commits to Sentry release\n        if: " + publishCondition + "\n        continue-on-error: true\n",
			"      - name: Associate commits to Sentry release\n        if: " + publishCondition + "\n"},
	} {
		t.Run(m.name, func(t *testing.T) {
			if n := strings.Count(text, m.old); n != 1 {
				t.Fatalf("变异的原文在 %s 里出现 %d 次，应恰好 1 次：%q", releaseWorkflowPath, n, m.old)
			}
			found := checkReleaseWorkflow([]byte(strings.Replace(text, m.old, m.new, 1)))
			if !slices.ContainsFunc(found, func(v string) bool { return strings.HasPrefix(v, m.rule+": ") }) {
				t.Errorf("变异未被 %s 报出；报出的是 %q", m.rule, found)
			}
		})
	}
}

// TestReleaseWorkflowHTTPTimeoutEdgeCases 核对 R5 对 PowerShell 常见写法的判定边界。
func TestReleaseWorkflowHTTPTimeoutEdgeCases(t *testing.T) {
	hasR5 := func(run string) bool {
		// 仅检查脚本的 R5 规则（其余规则在此合成用例中无关）。
		for _, stmt := range psLogicalStatements(run) {
			for _, loc := range psHTTPCommand.FindAllStringIndex(stmt, -1) {
				if !psTimeoutSec.MatchString(psCallArgs(stmt, loc[0])) {
					return true
				}
			}
		}
		return false
	}

	for _, tc := range []struct {
		name    string
		run     string
		wantErr bool
	}{
		{"整行注释含 Invoke-RestMethod 忽略", "# Invoke-RestMethod -Uri https://example.com\n", false},
		{"行尾注释伪造 -TimeoutSec 须拦截", "Invoke-RestMethod -Uri $u # -TimeoutSec 60\n", true},
		{"反引号续行带 -TimeoutSec 通过", "Invoke-RestMethod `\n  -Uri $u `\n  -TimeoutSec 60\n", false},
		{"多行哈希表后跟 -TimeoutSec 通过", "$r = Invoke-RestMethod -Uri $u -Body @{\n  a = 1\n  b = 2\n} -TimeoutSec 60\n", false},
		{"多行哈希表内伪造 TimeoutSec 须拦截", "$r = Invoke-RestMethod -Uri $u -Body @{\n  TimeoutSec = 60\n}\n", true},
		{"管道后接 Out-Null 通过", "Invoke-RestMethod -Method Delete -Uri $u -TimeoutSec 60 | Out-Null\n", false},
		{"大小写不敏感与冒号写法通过", "invoke-webrequest -Uri $u -timeoutsec:120\n", false},
		{"无前导空格赋值缺 -TimeoutSec 须拦截", "$a =Invoke-RestMethod -Uri $u\n", true},
		{"TimeoutSec 为 0 须拦截", "Invoke-WebRequest -Uri $u -TimeoutSec 0\n", true},
		{"TimeoutSec 为负数须拦截", "Invoke-WebRequest -Uri $u -TimeoutSec -5\n", true},
		{"普通控制流块不跨行合并", "try {\n  Invoke-RestMethod -Uri $a -TimeoutSec 60\n  Invoke-RestMethod -Uri $b\n}\n", true},
		{"嵌套子表达式外层缺 -TimeoutSec 须拦截", "Invoke-RestMethod -Uri $a -Body $(Invoke-RestMethod -Uri $b -TimeoutSec 60)\n", true},
		{"嵌套子表达式内层缺 -TimeoutSec 须拦截", "Invoke-RestMethod -Uri $a -Body $(Invoke-RestMethod -Uri $b) -TimeoutSec 60\n", true},
		{"嵌套子表达式内外均有 -TimeoutSec 通过", "Invoke-RestMethod -Uri $a -Body $(Invoke-RestMethod -Uri $b -TimeoutSec 60) -TimeoutSec 60\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := hasR5(tc.run); got != tc.wantErr {
				t.Errorf("hasR5(%q) = %v，应为 %v", tc.run, got, tc.wantErr)
			}
		})
	}
}

// TestReleaseWorkflowCurlTimeoutEdgeCases 核对 R5 对 curl 的判定边界：每条 curl 命令须带正整数 --max-time。
func TestReleaseWorkflowCurlTimeoutEdgeCases(t *testing.T) {
	for _, tc := range []struct {
		name, shell, run string
		want             int
	}{
		{"bash 缺 --max-time 须拦截", "bash", "curl -fsSL -o f URL\n", 1},
		{"bash 带 --max-time 通过", "bash", "curl -fsSL --max-time 120 -o f URL\n", 0},
		{"bash --max-time 为 0 须拦截", "bash", "curl --max-time 0 -o f URL\n", 1},
		{"bash --max-time 为负数须拦截", "bash", "curl --max-time -5 -o f URL\n", 1},
		{"bash --max-time 为小数须拦截", "bash", "curl --max-time 2.5 -o f URL\n", 1},
		{"bash --max-time=60 写法 curl 不认须拦截", "bash", "curl --max-time=60 -o f URL\n", 1},
		{"bash 粘连选项 --max-timeout 须拦截", "bash", "curl --max-timeout 60 -o f URL\n", 1},
		{"bash --max-time 写在反斜杠续行的下一行通过", "bash", "curl -fsSL -o f \\\n  --max-time 60 \\\n  URL\n", 0},
		{"bash 整行注释里的 curl 忽略", "bash", "# curl -o f URL\necho ok\n", 0},
		{"bash 行尾注释伪造 --max-time 须拦截", "bash", "curl -o f URL # --max-time 60\n", 1},
		{"bash 续行之后的注释伪造 --max-time 须拦截", "bash", "curl -o f \\\n  URL # --max-time 60\n", 1},
		{"bash 单引号内伪造 --max-time 须拦截", "bash", "curl -o f 'URL --max-time 60'\n", 1},
		{"bash 双引号内伪造 --max-time 须拦截", "bash", "curl -o f \"URL --max-time 60\"\n", 1},
		{"bash 引号内的 # 不当注释通过", "bash", "curl --max-time 60 -o 'a#b' URL\n", 0},
		{"bash URL 片段里的 # 不当注释通过", "bash", "curl --max-time 60 -o f https://example.com/#frag\n", 0},
		{"bash 两条 curl 一条缺 --max-time 须拦截", "bash", "curl --max-time 60 -o a URL\ncurl -o b URL\n", 1},
		{"bash && 连接的第二条缺 --max-time 须拦截", "bash", "curl --max-time 60 -o a URL && curl -o b URL\n", 1},
		{"bash 分号后的另一条命令伪造 --max-time 须拦截", "bash", "curl -o f URL; echo --max-time 60\n", 1},
		{"bash 管道后接校验通过", "bash", "curl --max-time 60 -fsSL URL | sha256sum -c -\n", 0},
		{"bash 绝对路径调用缺 --max-time 须拦截", "bash", "/usr/bin/curl -o f URL\n", 1},
		{"bash 命令替换里缺 --max-time 须拦截", "bash", "v=$(curl -fsSL URL)\n", 1},
		{"bash 双引号内的命令替换按误报处理（--max-time 在引号内不计）", "bash", "v=\"$(curl --max-time 60 -fsSL URL)\"\n", 1},
		{"bash 不含 curl 的脚本通过", "bash", "sha256sum -c sums\ntar -xzf a.tar.gz\n", 0},
		{"未写 shell 按 bash 判定", "", "curl -o f URL\n", 1},
		{"pwsh 缺 --max-time 须拦截", "pwsh", "curl -o f URL\n", 1},
		{"pwsh 带 --max-time 通过", "pwsh", "curl --max-time 60 -o f URL\nif ($LASTEXITCODE) { exit $LASTEXITCODE }\n", 0},
		{"pwsh --max-time 写在反引号续行的下一行通过", "pwsh", "curl -o f URL `\n  --max-time 60\n", 0},
		{"pwsh 块注释伪造 --max-time 须拦截", "pwsh", "curl -o f URL <# --max-time 60 #>\n", 1},
		{"pwsh 行尾注释伪造 --max-time 须拦截", "pwsh", "curl -o f URL # --max-time 60\n", 1},
		{"pwsh 调用运算符 & 带 --max-time 通过", "pwsh", "& curl --max-time 60 -o f URL\n", 0},
		{"pwsh 分号后第二条缺 --max-time 须拦截", "pwsh", "curl --max-time 60 -o a URL; curl -o b URL\n", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := curlWithoutMaxTime(tc.shell, tc.run); got != tc.want {
				t.Errorf("curlWithoutMaxTime(%q, %q) = %d，应为 %d", tc.shell, tc.run, got, tc.want)
			}
		})
	}
}

// TestReleaseWorkflowGateAndTargetEdgeCases 对 release.yml 原文施加改写，核对 R7 报与不报。
// 改写的原文在文件里须恰好出现一次：release.yml 改动后对不上时本用例先报出来，而不是悄悄失效。
func TestReleaseWorkflowGateAndTargetEdgeCases(t *testing.T) {
	text := readReleaseWorkflow(t)
	const (
		needsLine  = "    needs: gates\n"
		gatesUses  = "    uses: ./.github/workflows/gates.yml\n"
		gatesJob   = "  gates:\n" + gatesUses + "    permissions:\n      contents: read\n"
		jobCGO     = "      CGO_ENABLED: '0'\n"
		stepGOOS   = "          GOOS: windows\n"
		stepGOARCH = "          GOARCH: amd64\n"
		buildStep  = "      - name: " + buildStepName + "\n"
		prepare    = "      - name: Prepare files for packaging\n        run: |\n"
		jobsLine   = "\njobs:\n"
	)
	type edit = workflowEdit
	withIf := func(cond string) []edit { return []edit{{needsLine, needsLine + "    if: " + cond + "\n"}} }
	for _, tc := range []struct {
		name   string
		edits  []edit
		wantR7 bool
	}{
		{"现行写法通过", nil, false},
		{"needs 写成列表通过", []edit{{needsLine, "    needs: [gates]\n"}}, false},
		{"needs 写成块列表通过", []edit{{needsLine, "    needs:\n      - gates\n"}}, false},
		{"needs 含 gates 与其他作业通过", []edit{{needsLine, "    needs: [build, gates]\n"}}, false},
		{"删掉 needs 须拦截", []edit{{needsLine, ""}}, true},
		{"needs 不含 gates 须拦截", []edit{{needsLine, "    needs: [build]\n"}}, true},
		{"needs 写错作业名须拦截", []edit{{needsLine, "    needs: gate\n"}}, true},
		{"gates 改调别的 workflow 须拦截", []edit{{gatesUses, "    uses: ./.github/workflows/build-windows.yml\n"}}, true},
		{"gates 改调别的仓库里的同名 workflow 须拦截", []edit{{gatesUses, "    uses: VTB-LIVE/other/.github/workflows/gates.yml@main\n"}}, true},
		{"删掉 gates 作业须拦截", []edit{{gatesJob, ""}}, true},
		{"gates 作业加 if: false 时发版作业随之跳过，通过", []edit{{gatesUses, "    if: false\n" + gatesUses}}, false},
		{"if: always() 须拦截", withIf("always()"), true},
		{"if: ${{ always() }} 须拦截", withIf("${{ always() }}"), true},
		{"if: failure() 须拦截", withIf("failure()"), true},
		{"if: !cancelled()（YAML 带标签的空值）须拦截", withIf("!cancelled()"), true},
		{"if: ${{ !cancelled() }} 须拦截", withIf("${{ !cancelled() }}"), true},
		{"if: success() || failure() 须拦截", withIf("success() || failure()"), true},
		{"if: needs.gates.result != 'failure'（门禁被跳过时照常运行）须拦截", withIf("needs.gates.result != 'failure'"), true},
		{"if: 门禁成功或被跳过须拦截", withIf("needs.gates.result == 'success' || needs.gates.result == 'skipped'"), true},
		{"if: needs.gates.result == 'success'（语义正确，同样不放行）须拦截", withIf("needs.gates.result == 'success'"), true},
		{"if: true 须拦截", withIf("true"), true},
		{"if: '' 须拦截", withIf("''"), true},
		{"构建步骤删 GOOS 须拦截", []edit{{stepGOOS, ""}}, true},
		{"构建步骤删 GOARCH 须拦截", []edit{{stepGOARCH, ""}}, true},
		{"构建步骤 GOOS: linux 须拦截", []edit{{stepGOOS, "          GOOS: linux\n"}}, true},
		{"构建步骤 GOOS 大小写不符须拦截", []edit{{stepGOOS, "          GOOS: Windows\n"}}, true},
		{"构建步骤 GOOS 为空串须拦截", []edit{{stepGOOS, "          GOOS: ''\n"}}, true},
		{"构建步骤 GOARCH: arm64 须拦截", []edit{{stepGOARCH, "          GOARCH: arm64\n"}}, true},
		{"GOOS 挪回作业级须拦截", []edit{{stepGOOS, ""}, {jobCGO, "      GOOS: windows\n" + jobCGO}}, true},
		{"作业级与构建步骤都写 GOOS 须拦截", []edit{{jobCGO, "      GOOS: windows\n" + jobCGO}}, true},
		{"作业级写 GOARCH 须拦截", []edit{{jobCGO, "      GOARCH: amd64\n" + jobCGO}}, true},
		{"workflow 级 env 写 GOOS 须拦截", []edit{{jobsLine, "\nenv:\n  GOOS: windows\n" + jobsLine}}, true},
		{"Prepare files for packaging 加 GOOS 须拦截", []edit{{prepare, "      - name: Prepare files for packaging\n        env:\n          GOOS: windows\n        run: |\n"}}, true},
		{"Prepare files for packaging 加 GOARCH 须拦截", []edit{{prepare, "      - name: Prepare files for packaging\n        env:\n          GOARCH: amd64\n        run: |\n"}}, true},
		{"构建步骤改名须拦截", []edit{{buildStep, "      - name: Build executable\n"}}, true},
		{"构建步骤以 CGO_ENABLED: '1' 覆盖作业级须拦截", []edit{{stepGOARCH, stepGOARCH + "          CGO_ENABLED: '1'\n"}}, true},
		{"作业级与步骤级都不写 CGO_ENABLED 须拦截", []edit{{jobCGO, ""}}, true},
		{"作业级 CGO_ENABLED: '1' 须拦截", []edit{{jobCGO, "      CGO_ENABLED: '1'\n"}}, true},
		{"workflow 级 '0' 但作业级 '1' 须拦截", []edit{{jobsLine, "\nenv:\n  CGO_ENABLED: '0'\n" + jobsLine}, {jobCGO, "      CGO_ENABLED: '1'\n"}}, true},
		{"作业级删掉、构建步骤写 CGO_ENABLED: '0' 通过", []edit{{jobCGO, ""}, {stepGOARCH, stepGOARCH + "          CGO_ENABLED: '0'\n"}}, false},
		{"作业级 '1'、构建步骤 '0' 通过", []edit{{jobCGO, "      CGO_ENABLED: '1'\n"}, {stepGOARCH, stepGOARCH + "          CGO_ENABLED: '0'\n"}}, false},
		{"作业级 CGO_ENABLED: 0 不加引号通过", []edit{{jobCGO, "      CGO_ENABLED: 0\n"}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r7 := findingsAfterEdits(t, text, tc.edits, "R7")
			if got := len(r7) > 0; got != tc.wantR7 {
				t.Errorf("R7 报出 %q，应为 %v", r7, tc.wantR7)
			}
		})
	}
}

type workflowEdit struct{ old, new string }

// findingsAfterEdits 对 text 依次施加 edits，返回 rule 报出的各处。每处改写的原文须在 text 里恰好出现一次，
// 改写后须仍能解析，否则用例不成立。
func findingsAfterEdits(t *testing.T, text string, edits []workflowEdit, rule string) []string {
	t.Helper()
	mutated := text
	for _, e := range edits {
		if n := strings.Count(text, e.old); n != 1 {
			t.Fatalf("改写的原文在 %s 里出现 %d 次，应恰好 1 次：%q", releaseWorkflowPath, n, e.old)
		}
		mutated = strings.Replace(mutated, e.old, e.new, 1)
	}
	var found []string
	for _, v := range checkReleaseWorkflow([]byte(mutated)) {
		if strings.HasPrefix(v, "parse: ") {
			t.Fatalf("改写后的 YAML 解析失败，用例不成立：%s", v)
		}
		if strings.HasPrefix(v, rule+": ") {
			found = append(found, v)
		}
	}
	return found
}

// TestReleaseWorkflowToolDownloadEdgeCases 对 release.yml 原文施加改写，核对 R8 报与不报。
// 改写的原文在文件里须恰好出现一次：release.yml 改动后对不上时本用例先报出来，而不是悄悄失效。
// 作业级 env 的版本与 SHA-256 按键名取行，升级版本不必改这里。
func TestReleaseWorkflowToolDownloadEdgeCases(t *testing.T) {
	text := readReleaseWorkflow(t)
	envLine := func(key string) string { return regexp.MustCompile(`(?m)^      ` + key + `: .*\n`).FindString(text) }
	setEnv := func(key, value string) []workflowEdit {
		return []workflowEdit{{envLine(key), "      " + key + ": " + value + "\n"}}
	}
	envVal := func(key string) string {
		return strings.TrimSuffix(strings.TrimPrefix(envLine(key), "      "+key+": "), "\n")
	}
	pwshURL, ghURL, sentryURL := toolDownloads[0].url, toolDownloads[1].url, toolDownloads[2].url
	const (
		pwshCheck = "          echo \"${PWSH_SHA256}  ${archive}\" | sha256sum -c -\n"
		pwshTar   = "          tar -xzf \"$archive\" -C \"$dir\"\n"
		ghHash    = "          $hash = (Get-FileHash -Algorithm SHA256 -LiteralPath $archive).Hash\n"
		ghIf      = "          if ($hash -ne $env:GH_CLI_SHA256) {\n"
		ghError   = "            Write-Output \"::error::gh archive SHA-256 mismatch: got ${hash}, want ${env:GH_CLI_SHA256}\"\n"
		ghCheck   = ghHash + ghIf + ghError + "            exit 1\n          }\n"
		ghTar     = "          tar -xzf $archive -C $env:RUNNER_TEMP\n"
		ghIWR     = "          Invoke-WebRequest -Uri \"" + "https://github.com/cli/cli/releases/download/v${env:GH_CLI_VERSION}/gh_${env:GH_CLI_VERSION}_linux_amd64.tar.gz" + "\" -OutFile $archive -TimeoutSec 120\n"
		sentryIf  = "          if ($hash -ne $env:SENTRY_CLI_SHA256) {\n"
		sentryErr = "            Write-Output \"::error::sentry-cli SHA-256 mismatch: got ${hash}, want ${env:SENTRY_CLI_SHA256}\"\n"
		sentryChk = "          $hash = (Get-FileHash -Algorithm SHA256 -LiteralPath $exe).Hash\n" + sentryIf + sentryErr + "            exit 1\n          }\n"
		sentryChm = "          chmod +x $exe\n"
		// 执行之后的下一行：sentry-cli 的版本核对（gh 一步的写法不同，故可唯一定位）。
		sentryVer = "          if ($version[0] -ne \"sentry-cli ${env:SENTRY_CLI_VERSION}\") {\n"
	)
	for _, tc := range []struct {
		name   string
		edits  []workflowEdit
		wantR8 bool
	}{
		{"现行写法通过", nil, false},

		// 作业级 env：版本须为 X.Y.Z，SHA-256 须为 64 位十六进制字面量。
		{"删掉 PWSH_VERSION 须拦截", []workflowEdit{{envLine("PWSH_VERSION"), ""}}, true},
		{"删掉 SENTRY_CLI_VERSION 须拦截", []workflowEdit{{envLine("SENTRY_CLI_VERSION"), ""}}, true},
		{"GH_CLI_VERSION: latest 须拦截", setEnv("GH_CLI_VERSION", "latest"), true},
		{"PWSH_VERSION 只写到次版本（7.6，YAML 读成小数）须拦截", setEnv("PWSH_VERSION", "7.6"), true},
		{"SENTRY_CLI_VERSION 写成 3.x 须拦截", setEnv("SENTRY_CLI_VERSION", "3.x"), true},
		{"GH_CLI_VERSION 带 v 前缀须拦截", setEnv("GH_CLI_VERSION", "v"+envVal("GH_CLI_VERSION")), true},
		{"GH_CLI_VERSION 为空串须拦截", setEnv("GH_CLI_VERSION", "''"), true},
		{"PWSH_VERSION 取自变量表达式须拦截", setEnv("PWSH_VERSION", "${{ vars.PWSH_VERSION }}"), true},
		{"删掉 PWSH_SHA256 须拦截", []workflowEdit{{envLine("PWSH_SHA256"), ""}}, true},
		{"GH_CLI_SHA256 为空串须拦截", setEnv("GH_CLI_SHA256", "''"), true},
		{"SENTRY_CLI_SHA256 少一位须拦截", setEnv("SENTRY_CLI_SHA256", envVal("SENTRY_CLI_SHA256")[1:]), true},
		{"PWSH_SHA256 多一位须拦截", setEnv("PWSH_SHA256", envVal("PWSH_SHA256")+"0"), true},
		{"GH_CLI_SHA256 含非十六进制字符须拦截", setEnv("GH_CLI_SHA256", "g"+envVal("GH_CLI_SHA256")[1:]), true},
		{"SENTRY_CLI_SHA256 取自 secret 须拦截", setEnv("SENTRY_CLI_SHA256", "${{ secrets.SENTRY_CLI_SHA256 }}"), true},
		{"PWSH_SHA256 写成大写十六进制通过", setEnv("PWSH_SHA256", strings.ToUpper(envVal("PWSH_SHA256"))), false},

		// 步骤级 env 优先于作业级，六个变量只能在作业级定义。变异自证：去掉 R8 的步骤级 env 核对，下面五条红。
		{"Set up PowerShell 在步骤级覆盖 PWSH_SHA256 须拦截", []workflowEdit{{"      - name: Set up PowerShell\n",
			"      - name: Set up PowerShell\n        env:\n          PWSH_SHA256: ${{ vars.PWSH_SHA256 }}\n"}}, true},
		{"Set up PowerShell 在步骤级覆盖 PWSH_VERSION 须拦截", []workflowEdit{{"      - name: Set up PowerShell\n",
			"      - name: Set up PowerShell\n        env:\n          PWSH_VERSION: ${{ vars.PWSH_VERSION }}\n"}}, true},
		{"Set up GitHub CLI 在步骤级以相同字面量重定义 GH_CLI_VERSION 须拦截", []workflowEdit{{"      - name: Set up GitHub CLI\n",
			"      - name: Set up GitHub CLI\n        env:\n          GH_CLI_VERSION: " + envVal("GH_CLI_VERSION") + "\n"}}, true},
		{"Install sentry-cli 在步骤级覆盖 SENTRY_CLI_SHA256 须拦截", []workflowEdit{{"      - name: Install sentry-cli\n",
			"      - name: Install sentry-cli\n        env:\n          SENTRY_CLI_SHA256: " + strings.Repeat("0", 64) + "\n"}}, true},
		{"无关步骤在步骤级定义 GH_CLI_SHA256 须拦截", []workflowEdit{{"      - name: Check TCP congestion control\n",
			"      - name: Check TCP congestion control\n        env:\n          GH_CLI_SHA256: x\n"}}, true},

		// 下载地址：只能是版本变量拼成的固定写法。
		{"gh 的地址改为 latest 须拦截", []workflowEdit{{ghURL, "https://github.com/cli/cli/releases/latest/download/gh_linux_amd64.tar.gz"}}, true},
		{"sentry-cli 的地址改为 latest 须拦截", []workflowEdit{{sentryURL, "https://github.com/getsentry/sentry-cli/releases/latest/download/sentry-cli-Linux-x86_64"}}, true},
		{"pwsh 的地址改为 latest 须拦截", []workflowEdit{{pwshURL, "https://github.com/PowerShell/PowerShell/releases/latest/download/powershell-linux-x64.tar.gz"}}, true},
		{"pwsh 的地址去掉版本变量、写死版本须拦截", []workflowEdit{{pwshURL, strings.ReplaceAll(pwshURL, "${PWSH_VERSION}", envVal("PWSH_VERSION"))}}, true},
		{"gh 的地址把版本变量换成另一个变量须拦截", []workflowEdit{{ghURL, strings.ReplaceAll(ghURL, "GH_CLI_VERSION", "GH_VERSION")}}, true},
		{"sentry-cli 的地址改取 Windows 资产须拦截", []workflowEdit{{sentryURL, sentryURL + ".exe"}}, true},
		{"gh 一步另下载一个 latest 资产须拦截", []workflowEdit{{ghIWR, ghIWR +
			"          Invoke-WebRequest -Uri 'https://github.com/cli/cli/releases/latest/download/gh.tar.gz' -OutFile x -TimeoutSec 120\n"}}, true},
		{"注释里的 latest 地址忽略", []workflowEdit{{ghIWR, "          # 不用 https://github.com/cli/cli/releases/latest\n" + ghIWR}}, false},

		// Set up PowerShell（bash）：sha256sum -c 引用 PWSH_SHA256，在 tar 之前。
		{"删掉 pwsh 的 sha256sum 校验行须拦截", []workflowEdit{{pwshCheck, ""}}, true},
		{"pwsh 的校验行改为注释须拦截", []workflowEdit{{pwshCheck, "          # echo \"${PWSH_SHA256}  ${archive}\" | sha256sum -c -\n"}}, true},
		{"pwsh 的校验引用 GH_CLI_SHA256 须拦截", []workflowEdit{{pwshCheck, strings.Replace(pwshCheck, "PWSH_SHA256", "GH_CLI_SHA256", 1)}}, true},
		{"pwsh 的校验引用 PWSH_SHA256X 须拦截", []workflowEdit{{pwshCheck, strings.Replace(pwshCheck, "${PWSH_SHA256}", "$PWSH_SHA256X", 1)}}, true},
		{"pwsh 的 sha256sum 去掉 -c（只打印不校验）须拦截", []workflowEdit{{pwshCheck, strings.Replace(pwshCheck, "sha256sum -c -", "sha256sum", 1)}}, true},
		{"pwsh 的变量与 sha256sum -c 分在两条语句须拦截", []workflowEdit{{pwshCheck, "          echo \"${PWSH_SHA256}\"; sha256sum -c sums.txt\n"}}, true},
		{"pwsh 的校验挪到解压之后须拦截", []workflowEdit{{pwshCheck, ""}, {pwshTar, pwshTar + pwshCheck}}, true},
		{"pwsh 的校验写成 sha256sum --check 通过", []workflowEdit{{pwshCheck, strings.Replace(pwshCheck, "-c -", "--check -", 1)}}, false},
		{"pwsh 的校验写成 $PWSH_SHA256 不带花括号通过", []workflowEdit{{pwshCheck, strings.Replace(pwshCheck, "${PWSH_SHA256}", "$PWSH_SHA256", 1)}}, false},
		{"pwsh 的校验与解压之间插一行日志通过", []workflowEdit{{pwshCheck, pwshCheck + "          echo verified\n"}}, false},

		// Set up GitHub CLI（pwsh）：Get-FileHash 的结果与 GH_CLI_SHA256 比较、不等即非零 exit，在 tar 之前。
		{"删掉 gh 的哈希比对须拦截", []workflowEdit{{ghCheck, ""}}, true},
		{"gh 只算哈希不比对须拦截", []workflowEdit{{ghCheck, ghHash}}, true},
		{"gh 的比对改为注释须拦截", []workflowEdit{{ghIf, "          # if ($hash -ne $env:GH_CLI_SHA256) {\n          if ($false) {\n"}}, true},
		{"gh 的比对引用 SENTRY_CLI_SHA256 须拦截", []workflowEdit{{ghIf, strings.Replace(ghIf, "GH_CLI_SHA256", "SENTRY_CLI_SHA256", 1)}}, true},
		{"gh 的比对对象不是 Get-FileHash 的结果须拦截", []workflowEdit{{ghIf, strings.Replace(ghIf, "$hash", "$archive", 1)}}, true},
		{"gh 的比对写成 -eq 须拦截", []workflowEdit{{ghIf, strings.Replace(ghIf, "-ne", "-eq", 1)}}, true},
		{"gh 的比对不等时 exit 0 须拦截", []workflowEdit{{ghError + "            exit 1\n", ghError + "            exit 0\n"}}, true},
		{"gh 的比对不等时只打印不退出须拦截", []workflowEdit{{ghError + "            exit 1\n", ghError}}, true},
		{"gh 的比对不等时先 exit 0 再 exit 1 须拦截", []workflowEdit{{ghError + "            exit 1\n", ghError + "            exit 0\n            exit 1\n"}}, true},
		{"gh 的比对挪到解压之后须拦截", []workflowEdit{{ghCheck, ""}, {ghTar, ghTar + ghCheck}}, true},
		{"gh 的哈希仍在解压之前、比对挪到解压之后须拦截", []workflowEdit{{ghIf + ghError + "            exit 1\n          }\n", ""},
			{ghTar, ghTar + ghIf + ghError + "            exit 1\n          }\n"}}, true},
		{"gh 的比对操作数对调通过", []workflowEdit{{ghIf, "          if ($env:GH_CLI_SHA256 -ne $hash) {\n"}}, false},
		{"gh 的比对写成单行通过", []workflowEdit{{ghIf + ghError + "            exit 1\n          }\n",
			"          if (${hash} -ne ${env:GH_CLI_SHA256}) { Write-Output 'mismatch'; exit 1 }\n"}}, false},

		// Install sentry-cli（pwsh）：比对在首次执行下载物（& $exe）之前。
		{"删掉 sentry-cli 的哈希比对须拦截", []workflowEdit{{sentryChk, ""}}, true},
		{"sentry-cli 的比对引用 GH_CLI_SHA256 须拦截", []workflowEdit{{sentryIf, strings.Replace(sentryIf, "SENTRY_CLI_SHA256", "GH_CLI_SHA256", 1)}}, true},
		{"sentry-cli 的比对不等时 exit 0 须拦截", []workflowEdit{{sentryErr + "            exit 1\n", sentryErr + "            exit 0\n"}}, true},
		{"sentry-cli 的比对挪到执行之后须拦截", []workflowEdit{{sentryChk, ""}, {sentryVer, sentryChk + sentryVer}}, true},
		{"sentry-cli 的比对挪到 chmod 之后、执行之前通过", []workflowEdit{{sentryChk, ""}, {sentryChm, sentryChm + sentryChk}}, false},

		// 步骤认不出时报出，而不是跳过。
		{"Set up GitHub CLI 改名须拦截", []workflowEdit{{"      - name: Set up GitHub CLI\n", "      - name: Install gh\n"}}, true},
		{"删掉 Set up PowerShell 一步的 name 须拦截", []workflowEdit{{"      - name: Set up PowerShell\n        shell: bash\n", "      - shell: bash\n"}}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r8 := findingsAfterEdits(t, text, tc.edits, "R8")
			if got := len(r8) > 0; got != tc.wantR8 {
				t.Errorf("R8 报出 %q，应为 %v", r8, tc.wantR8)
			}
		})
	}
}

// TestReleaseWorkflowSentrySetCommitsEdgeCases 核对 R6 对 PowerShell 常见与伪造写法的判定边界。
func TestReleaseWorkflowSentrySetCommitsEdgeCases(t *testing.T) {
	checkR6 := func(run string) []string {
		var found []string
		checkSentrySetCommitsRun(sentrySetCommitsStepName, run, func(rule, format string, args ...any) {
			found = append(found, rule+": "+fmt.Sprintf(format, args...))
		})
		return found
	}

	const validScript = `
if (-not $env:SENTRY_CLI) {
  exit 1
}
& $env:SENTRY_CLI releases set-commits $env:VERSION --auto --ignore-missing
if ($LASTEXITCODE -ne 0) {
  $code = $LASTEXITCODE
  Write-Output "::warning::failed (exit $code)"
  if ($env:GITHUB_STEP_SUMMARY) {
    @(
      "### Warning: Sentry commit association failed"
      ""
      "- Release ` + "`" + `` + "`" + `$env:VERSION` + "`" + `` + "`" + `: exit $code."
    ) | Add-Content -Path $env:GITHUB_STEP_SUMMARY -Encoding utf8
  }
  exit $code
}
`

	for _, tc := range []struct {
		name    string
		run     string
		wantErr bool
	}{
		{"标准写法通过", validScript, false},
		{"反引号续行与单行 if 写摘要并退出通过", "& $env:SENTRY_CLI releases set-commits $env:VERSION `\n  --auto `\n  --ignore-missing\nif ($LASTEXITCODE) { Add-Content -Path $env:GITHUB_STEP_SUMMARY -Value 'warn'; exit $LASTEXITCODE }\n", false},
		{"Out-File 带 -Append 与双引号路径通过", "& $env:SENTRY_CLI releases set-commits $env:VERSION --auto --ignore-missing\nif ($LASTEXITCODE -ne 0) { 'warn' | Out-File -FilePath \"$env:GITHUB_STEP_SUMMARY\" -Append; exit $LASTEXITCODE }\n", false},
		{"追加重定向 >> 写摘要通过", "& $env:SENTRY_CLI releases set-commits $env:VERSION --auto --ignore-missing\nif ($LASTEXITCODE -ne 0) { 'warn' >> $env:GITHUB_STEP_SUMMARY; exit $LASTEXITCODE }\n", false},
		{"整行注释伪造 --ignore-missing 须拦截", "& $env:SENTRY_CLI releases set-commits $env:VERSION --auto\n# --ignore-missing\nif ($LASTEXITCODE -ne 0) { Add-Content -Path $env:GITHUB_STEP_SUMMARY -Value 'warn'; exit $LASTEXITCODE }\n", true},
		{"行尾注释伪造 --ignore-missing 须拦截", "& $env:SENTRY_CLI releases set-commits $env:VERSION --auto # --ignore-missing\nif ($LASTEXITCODE -ne 0) { Add-Content -Path $env:GITHUB_STEP_SUMMARY -Value 'warn'; exit $LASTEXITCODE }\n", true},
		{"同行后一条命令参数伪造 --ignore-missing 须拦截", "& $env:SENTRY_CLI releases set-commits $env:VERSION --auto; Write-Output --ignore-missing\nif ($LASTEXITCODE -ne 0) { Add-Content -Path $env:GITHUB_STEP_SUMMARY -Value 'warn'; exit $LASTEXITCODE }\n", true},
		{"粘连选项 --ignore-missing-extra 须拦截", "& $env:SENTRY_CLI releases set-commits $env:VERSION --auto --ignore-missing-extra\nif ($LASTEXITCODE -ne 0) { Add-Content -Path $env:GITHUB_STEP_SUMMARY -Value 'warn'; exit $LASTEXITCODE }\n", true},
		{"缺少 --auto 只带 --ignore-missing 须拦截", "& $env:SENTRY_CLI releases set-commits $env:VERSION --ignore-missing\nif ($LASTEXITCODE -ne 0) { Add-Content -Path $env:GITHUB_STEP_SUMMARY -Value 'warn'; exit $LASTEXITCODE }\n", true},
		{"整行注释伪造 GITHUB_STEP_SUMMARY 写入须拦截", "& $env:SENTRY_CLI releases set-commits $env:VERSION --auto --ignore-missing\nif ($LASTEXITCODE -ne 0) {\n  # Add-Content -Path $env:GITHUB_STEP_SUMMARY -Value 'warn'\n  exit $LASTEXITCODE\n}\n", true},
		{"行尾注释伪造 GITHUB_STEP_SUMMARY 写入须拦截", "& $env:SENTRY_CLI releases set-commits $env:VERSION --auto --ignore-missing\nif ($LASTEXITCODE -ne 0) {\n  Write-Output 'warn' # | Add-Content -Path $env:GITHUB_STEP_SUMMARY\n  exit $LASTEXITCODE\n}\n", true},
		{"仅判 if ($env:GITHUB_STEP_SUMMARY) 未写入须拦截", "& $env:SENTRY_CLI releases set-commits $env:VERSION --auto --ignore-missing\nif ($LASTEXITCODE -ne 0) {\n  if ($env:GITHUB_STEP_SUMMARY) { Write-Output 'warn' }\n  exit $LASTEXITCODE\n}\n", true},
		{"字符串字面量伪造 Add-Content 须拦截", "& $env:SENTRY_CLI releases set-commits $env:VERSION --auto --ignore-missing\nif ($LASTEXITCODE -ne 0) {\n  Write-Output \"Add-Content -Path $env:GITHUB_STEP_SUMMARY\"\n  exit $LASTEXITCODE\n}\n", true},
		{"单引号路径不展开 GITHUB_STEP_SUMMARY 须拦截", "& $env:SENTRY_CLI releases set-commits $env:VERSION --auto --ignore-missing\nif ($LASTEXITCODE -ne 0) {\n  Add-Content -Path '$env:GITHUB_STEP_SUMMARY' -Value 'warn'\n  exit $LASTEXITCODE\n}\n", true},
		{"Out-File 缺少 -Append 须拦截", "& $env:SENTRY_CLI releases set-commits $env:VERSION --auto --ignore-missing\nif ($LASTEXITCODE -ne 0) {\n  'warn' | Out-File -FilePath $env:GITHUB_STEP_SUMMARY\n  exit $LASTEXITCODE\n}\n", true},
		{"失败分支写成 exit 0 须拦截", "& $env:SENTRY_CLI releases set-commits $env:VERSION --auto --ignore-missing\nif ($LASTEXITCODE -ne 0) {\n  Add-Content -Path $env:GITHUB_STEP_SUMMARY -Value 'warn'\n  exit 0\n}\n", true},
		{"失败分支省略 exit 且文案含 (exit $code) 须拦截", "& $env:SENTRY_CLI releases set-commits $env:VERSION --auto --ignore-missing\nif ($LASTEXITCODE -ne 0) {\n  $code = $LASTEXITCODE\n  Write-Output \"::warning::failed (exit $code)\"\n  Add-Content -Path $env:GITHUB_STEP_SUMMARY -Value 'warn'\n}\n", true},
		{"失败分支裸 exit 无退出码须拦截", "& $env:SENTRY_CLI releases set-commits $env:VERSION --auto --ignore-missing\nif ($LASTEXITCODE -ne 0) {\n  Add-Content -Path $env:GITHUB_STEP_SUMMARY -Value 'warn'\n  exit\n}\n", true},
		{"失败分支将退出变量赋 0 后 exit 须拦截", "& $env:SENTRY_CLI releases set-commits $env:VERSION --auto --ignore-missing\nif ($LASTEXITCODE -ne 0) {\n  $code = 0\n  Add-Content -Path $env:GITHUB_STEP_SUMMARY -Value 'warn'\n  exit $code\n}\n", true},
		{"exit 误放在内层 if ($env:GITHUB_STEP_SUMMARY) 块内须拦截", "& $env:SENTRY_CLI releases set-commits $env:VERSION --auto --ignore-missing\nif ($LASTEXITCODE -ne 0) {\n  $code = $LASTEXITCODE\n  if ($env:GITHUB_STEP_SUMMARY) {\n    Add-Content -Path $env:GITHUB_STEP_SUMMARY -Value 'warn'\n    exit $code\n  }\n}\n", true},
		{"反向条件 if ($LASTEXITCODE -eq 0) 须拦截", "& $env:SENTRY_CLI releases set-commits $env:VERSION --auto --ignore-missing\nif ($LASTEXITCODE -eq 0) {\n  Add-Content -Path $env:GITHUB_STEP_SUMMARY -Value 'warn'\n  exit $LASTEXITCODE\n}\n", true},
		{"LASTEXITCODE 检查位于 set-commits 之前须拦截", "if ($LASTEXITCODE -ne 0) {\n  Add-Content -Path $env:GITHUB_STEP_SUMMARY -Value 'warn'\n  exit $LASTEXITCODE\n}\n& $env:SENTRY_CLI releases set-commits $env:VERSION --auto --ignore-missing\n", true},
		{"摘要写入与 exit 拆到两个不同 if 分支须拦截", "& $env:SENTRY_CLI releases set-commits $env:VERSION --auto --ignore-missing\nif ($LASTEXITCODE -ne 0) { Add-Content -Path $env:GITHUB_STEP_SUMMARY -Value 'warn' }\nif ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }\n", true},
		{"行内块注释伪造 --ignore-missing 须拦截", "& $env:SENTRY_CLI releases set-commits $env:VERSION --auto <# --ignore-missing #>\nif ($LASTEXITCODE -ne 0) { Add-Content -Path $env:GITHUB_STEP_SUMMARY -Value 'warn'; exit $LASTEXITCODE }\n", true},
		{"跨行块注释伪造 set-commits 命令与选项须拦截", "<#\n& $env:SENTRY_CLI releases set-commits $env:VERSION --auto --ignore-missing\n#>\nif ($LASTEXITCODE -ne 0) { Add-Content -Path $env:GITHUB_STEP_SUMMARY -Value 'warn'; exit $LASTEXITCODE }\n", true},
		{"跨行块注释伪造 GITHUB_STEP_SUMMARY 写入与 exit 须拦截", "& $env:SENTRY_CLI releases set-commits $env:VERSION --auto --ignore-missing\nif ($LASTEXITCODE -ne 0) {\n  <#\n  Add-Content -Path $env:GITHUB_STEP_SUMMARY -Value 'warn'\n  exit $LASTEXITCODE\n  #>\n}\n", true},
		{"引号内字面 <# ... #> 不误作块注释通过", "& $env:SENTRY_CLI releases set-commits $env:VERSION --auto --ignore-missing\nif ($LASTEXITCODE -ne 0) {\n  Write-Output \"note <# not comment #>\"\n  Add-Content -Path $env:GITHUB_STEP_SUMMARY -Value 'literal <# marker'\n  exit $LASTEXITCODE\n}\n", false},
		{"单行 # 注释含 <# 不吞后续脚本通过", "# comment mentioning <# block syntax\n& $env:SENTRY_CLI releases set-commits $env:VERSION --auto --ignore-missing\nif ($LASTEXITCODE -ne 0) { Add-Content -Path $env:GITHUB_STEP_SUMMARY -Value 'warn'; exit $LASTEXITCODE }\n", false},
		{"Add-Content -Path 指向别处且仅 -Value 含摘要变量须拦截", "& $env:SENTRY_CLI releases set-commits $env:VERSION --auto --ignore-missing\nif ($LASTEXITCODE -ne 0) {\n  Add-Content -Path other.md -Value $env:GITHUB_STEP_SUMMARY\n  exit $LASTEXITCODE\n}\n", true},
		{"Add-Content 第 1 位置参数为别处且第 2 参数为摘要变量须拦截", "& $env:SENTRY_CLI releases set-commits $env:VERSION --auto --ignore-missing\nif ($LASTEXITCODE -ne 0) {\n  Add-Content other.md $env:GITHUB_STEP_SUMMARY\n  exit $LASTEXITCODE\n}\n", true},
		{"Out-File -FilePath 指向别处且仅 -InputObject 含摘要变量须拦截", "& $env:SENTRY_CLI releases set-commits $env:VERSION --auto --ignore-missing\nif ($LASTEXITCODE -ne 0) {\n  'warn' | Out-File -FilePath other.md -Append -InputObject $env:GITHUB_STEP_SUMMARY\n  exit $LASTEXITCODE\n}\n", true},
		{"Out-File -Append:$false 须拦截", "& $env:SENTRY_CLI releases set-commits $env:VERSION --auto --ignore-missing\nif ($LASTEXITCODE -ne 0) {\n  'warn' | Out-File -Append:$false $env:GITHUB_STEP_SUMMARY\n  exit $LASTEXITCODE\n}\n", true},
		{"Add-Content 位置路径绑定摘要变量通过", "& $env:SENTRY_CLI releases set-commits $env:VERSION --auto --ignore-missing\nif ($LASTEXITCODE -ne 0) {\n  Add-Content $env:GITHUB_STEP_SUMMARY 'warn'\n  exit $LASTEXITCODE\n}\n", false},
		{"Add-Content 跳过命名参数与开关后位置路径绑定摘要变量通过", "& $env:SENTRY_CLI releases set-commits $env:VERSION --auto --ignore-missing\nif ($LASTEXITCODE -ne 0) {\n  Add-Content -Encoding utf8 -Force -NoNewline \"$env:GITHUB_STEP_SUMMARY\" 'warn'\n  exit $LASTEXITCODE\n}\n", false},
		{"Out-File 跳过 -Append 后位置路径绑定摘要变量通过", "& $env:SENTRY_CLI releases set-commits $env:VERSION --auto --ignore-missing\nif ($LASTEXITCODE -ne 0) {\n  'warn' | Out-File -Append $env:GITHUB_STEP_SUMMARY\n  exit $LASTEXITCODE\n}\n", false},
		{"Add-Content 冒号写法 -LiteralPath 绑定摘要变量通过", "& $env:SENTRY_CLI releases set-commits $env:VERSION --auto --ignore-missing\nif ($LASTEXITCODE -ne 0) {\n  'warn' | Add-Content -LiteralPath:$env:GITHUB_STEP_SUMMARY -Encoding:utf8\n  exit $LASTEXITCODE\n}\n", false},
		{"exit $code 位于摘要写入之前须拦截", "& $env:SENTRY_CLI releases set-commits $env:VERSION --auto --ignore-missing\nif ($LASTEXITCODE -ne 0) {\n  $code = $LASTEXITCODE\n  exit $code\n  Add-Content -Path $env:GITHUB_STEP_SUMMARY -Value 'warn'\n}\n", true},
		{"固定非零退出码 exit 1 须拦截", "& $env:SENTRY_CLI releases set-commits $env:VERSION --auto --ignore-missing\nif ($LASTEXITCODE -ne 0) {\n  Add-Content -Path $env:GITHUB_STEP_SUMMARY -Value 'warn'\n  exit 1\n}\n", true},
		{"固定非零变量赋值 $code = 1 后 exit 须拦截", "& $env:SENTRY_CLI releases set-commits $env:VERSION --auto --ignore-missing\nif ($LASTEXITCODE -ne 0) {\n  $code = 1\n  Add-Content -Path $env:GITHUB_STEP_SUMMARY -Value 'warn'\n  exit $code\n}\n", true},
		{"首次顶层 exit 1 后跟摘要写入与 exit $code 须拦截", "& $env:SENTRY_CLI releases set-commits $env:VERSION --auto --ignore-missing\nif ($LASTEXITCODE -ne 0) {\n  $code = $LASTEXITCODE\n  exit 1\n  Add-Content -Path $env:GITHUB_STEP_SUMMARY -Value 'warn'\n  exit $code\n}\n", true},
		{"&& 条件执行 exit $code 后跟 exit 0 须拦截", "& $env:SENTRY_CLI releases set-commits $env:VERSION --auto --ignore-missing\nif ($LASTEXITCODE -ne 0) {\n  $code = $LASTEXITCODE\n  Add-Content -Path $env:GITHUB_STEP_SUMMARY -Value 'warn'\n  Get-Item -LiteralPath missing.file -ErrorAction SilentlyContinue && exit $code\n  exit 0\n}\n", true},
		{"&& 条件执行 exit 0 后跟 exit $code 须拦截", "& $env:SENTRY_CLI releases set-commits $env:VERSION --auto --ignore-missing\nif ($LASTEXITCODE -ne 0) {\n  $code = $LASTEXITCODE\n  Add-Content -Path $env:GITHUB_STEP_SUMMARY -Value 'warn'\n  Test-Path . && exit 0\n  exit $code\n}\n", true},
		{"|| 条件执行 exit $code 须拦截", "& $env:SENTRY_CLI releases set-commits $env:VERSION --auto --ignore-missing\nif ($LASTEXITCODE -ne 0) {\n  $code = $LASTEXITCODE\n  Add-Content -Path $env:GITHUB_STEP_SUMMARY -Value 'warn'\n  Test-Path . || exit $code\n}\n", true},
		{"&& 条件链覆写退出变量 $code = 0 后 exit $code 须拦截", "& $env:SENTRY_CLI releases set-commits $env:VERSION --auto --ignore-missing\nif ($LASTEXITCODE -ne 0) {\n  $code = $LASTEXITCODE\n  Add-Content -Path $env:GITHUB_STEP_SUMMARY -Value 'warn'\n  Test-Path . && $code = 0\n  exit $code\n}\n", true},
		{"无关 && 条件链后无条件 exit $code 通过", "& $env:SENTRY_CLI releases set-commits $env:VERSION --auto --ignore-missing\nif ($LASTEXITCODE -ne 0) {\n  $code = $LASTEXITCODE\n  Add-Content -Path $env:GITHUB_STEP_SUMMARY -Value 'warn'\n  Test-Path . && Write-Output 'warn'\n  exit $code\n}\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			found := checkR6(tc.run)
			if gotErr := len(found) > 0; gotErr != tc.wantErr {
				t.Errorf("checkR6(%q) = %q (err=%v)，应为 err=%v", tc.run, found, gotErr, tc.wantErr)
			}
		})
	}
}
