// Package config：.env 加载 + 全局配置（对应 Python core/config.py）
//
// 配置解析优先级与 python-dotenv 一致：真实环境变量 > .env 文件。
//
// 配置根（ConfigHome）决定 go.config、data/、skill/ 的默认位置，查找顺序：
//
//	-c/--config 指定 > GO_SHELL_HOME > XDG_CONFIG_HOME > ~/.config/go-shell（存在 go.config）
//	> <二进制目录>/.env（老部署）> 都没有则在 ~/.config/go-shell 生成
//
// 即 ~/.config/go-shell/{go.config, data/, skill/} 优先；老部署（配置和数据都在
// 二进制目录）行为不变，不会被"搬家"。DATA_DIR / SKILL_DIR 可单独覆盖。
package config

import (
	"context"
	"crypto/subtle"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

var (
	// ProjectRoot 二进制所在目录（相对路径基准、recall peer 标识用）。
	ProjectRoot string
	// ConfigHome 配置根：go.config / data / skill 默认都放这里。
	ConfigHome string
	// EnvPath 实际加载的配置文件路径。
	EnvPath string

	// ConfigOverride 由 CLI -c/--config 指定的配置文件路径（main 在 Load 前设置）。
	// 非空时 EnvPath 用它替代默认位置；-k/-m 写回也落到该文件。
	ConfigOverride string

	// exampleConfig 由 main 通过 go:embed 注入的配置模板：全新机器只有二进制时
	// 也能生成一份完整可用的 go.config（不再依赖 exe 旁边有 .env.example）。
	exampleConfig string

	// ===== LLM =====
	APIKey   string
	BaseURL  string
	Model    string
	APIType  string // responses | chat
	Provider string // deepseek | opencode-go | commandcode
	// SessionHeader 会话标识请求头（如 x-opencode-session）：发送的是会话 id 的哈希令牌。
	SessionHeader string
	UserAgent     string
	// ExtraHeaders：LLM_EXTRA_HEADERS 解析出的额外请求头（k=v,k2=v2）；
	// 值里的 {session} 会替换成当前会话 id 的哈希令牌，空值表示删除该请求头。
	ExtraHeaders map[string]string

	// ===== 出站 HTTPS / 自签证书 =====
	// TLSCAFile：额外信任的 CA 证书（PEM）。内网 Gitea / OpenViking / LLM 网关
	// 等使用自签证书时填它；留空则只认系统根证书（另兼容标准环境变量
	// SSL_CERT_FILE / REQUESTS_CA_BUNDLE / CURL_CA_BUNDLE）。
	TLSCAFile string
	// TLSInsecureSkipVerify：跳过证书校验。仅内网自签调试用，生产优先配 TLSCAFile。
	TLSInsecureSkipVerify bool

	// ===== 账户余额查询 =====
	// 留空 = 用 DEEPSEEK_API_KEY 查官方 {DEEPSEEK_BASE_URL}/user/balance；
	// 配置后改查自建网关（此地址作基址自动拼 /api/balance，无需 Key）。
	BalanceURL string

	// ===== 工具调用 =====
	MaxToolRounds  int // 0 = 不限制（模型自己决定何时收尾）
	ToolRoundsHint int // 轮数软提醒阈值，只提示可先总结，不限制调用；0 = 关闭
	WebSearch      bool

	// ===== 上下文窗口水位 =====
	// CONTEXT_WINDOW_TOKENS：模型上下文窗口（不是累计 token）；
	// CONTEXT_COMPACT_THRESHOLD：达到该比例时注入压缩提醒，0=关闭；
	// CONTEXT_COMPACT_REPEAT_STEP：未压缩时水位再涨这么多才重复提醒。
	ContextWindowTokens      int
	ContextCompactThreshold  float64
	ContextCompactRepeatStep float64
	// 硬水位自动压缩：达到 CONTEXT_HARD_PERCENT 先注入 compress_context 指令，
	// 已提醒过仍触发则回退确定性本地摘要/截断兜底。
	ContextAutoCompress bool
	ContextHardPercent  float64
	// 压缩重建时保留的最近消息单元数与单条工具结果字符上限（保头保尾）。
	ContextKeepMessages            int
	ContextKeepToolChars           int
	ContextKeepToolTailChars       int
	ContextPruneToolOnHard         bool
	ContextLocalCompressMaxRetries int
	// Todo 注入预算（只影响注入块，不影响正式存储）。
	TodoInjectMaxItems int
	TodoInjectMaxChars int
	// 摘要查看/分页默认每页字符数。
	SummaryPageChars int

	// ===== 命令输出修剪（后端 rtk-web 实现）=====
	// execute_system_command 的输出先交给修剪服务压缩；服务不可达、超时、非 2xx
	// 或返回异常时静默回退原始输出。
	TrimEnabled      bool
	TrimHost         string  // 留空 = 不修剪（不回退任何内置地址）
	TrimPort         int     // host 自带端口时可留空
	TrimMode         string  // auto | chain
	TrimFormat       string  // term | json | web | matches | lockfile | auto
	TrimTimeout      float64 // 单次请求超时（秒）
	TrimRetrySeconds float64 // 请求失败后暂停调用的秒数（熔断）
	TrimMaxChars     int     // 交给修剪服务的字符预算，与 6000 截断对齐

	// ===== 调试 =====
	DebugSendSeq bool

	// ===== 用户自定义提示 =====
	UserTips string

	// ===== OpenViking =====
	OpenVikingURL   string
	OpenVikingKey   string
	OpenVikingUser  string
	OpenVikingAgent string

	OVFindThreshold         float64
	OVFindLimit             int
	OVInject                string // off | question | step | both
	OVProfile               bool
	OVCapture               bool
	OVCaptureAssistantTurns bool
	OVCaptureMaxLength      int
	OVCaptureToolMaxChars   int
	OVMinQueryLength        int
	OVRecallDedupTurns      int
	OVProfileTokenBudget    int
	OVWorkspacePeer         bool
	OVPeerID                string

	// ===== skill 远程仓库 =====
	SkillHubType   string
	SkillHubBase   string
	SkillHubRepo   string
	SkillHubBranch string
	SkillHubToken  string

	// ===== 自更新（-u/--update）=====
	// Release API 地址；留空 = 内置的 GitHub latest，内网可指到自建 Gitea
	UpdateAPI string

	// ===== 数据库 =====
	DBOnline   bool
	SQLitePath string
	MySQLHost  string
	MySQLPort  int
	MySQLUser  string
	MySQLPass  string
	MySQLDB    string

	// ===== HTTP 服务（go-shell server）=====
	ServerHost string // 127.0.0.1 或 0.0.0.0
	ServerPort int
	// ServerTLSCert / ServerTLSKey：两个都配时 server 用 HTTPS 启动；
	// 自签证书可直接填 PEM 文件路径。留空仍是 HTTP。
	ServerTLSCert string
	ServerTLSKey  string
	// SSEHeartbeatInterval：SSE 无新事件时发 ": heartbeat" 保活注释的间隔（秒，默认 15，最小 1）。
	SSEHeartbeatInterval float64
	// ChatSyncTimeout：POST /chat 同步等待任务终态的上限（秒，默认 120，最小 1），超时取消任务并 504。
	ChatSyncTimeout float64
	// TaskMaxWorkers / TaskMaxQueue：异步任务队列的 worker 数（默认 2）与排队上限（默认 16），队列满返回 429。
	TaskMaxWorkers int
	TaskMaxQueue   int
	// TaskEventBuffer：单任务事件 ring buffer 条数（默认 2000，最小 10），SSE 续传依据。
	TaskEventBuffer int
	// TaskTTLSeconds：任务完成后保留 buffer 的秒数（默认 1800，最小 1）。
	TaskTTLSeconds float64
	// TaskMaxRetained：最多保留的任务数（默认 100，最小 1），超出优先淘汰最老的已结束任务。
	TaskMaxRetained int
	// TaskContinueOnDisconnect：SSE 客户端断开后是否继续执行任务（默认 true）。
	TaskContinueOnDisconnect bool

	// ===== 远程客户端（go-shell -h <别名>）=====
	// RemoteHosts 别名 → 目标（REMOTE_HOSTS 解析结果）
	RemoteHosts map[string]RemoteTarget
	// RemoteHost/RemotePort/RemoteKey 是 `-h` 不带别名时用的默认远程目标
	RemoteHost string
	RemotePort int
	RemoteKey  string
	// RemoteTimeout 建连与健康检查的超时秒数（流式对话本身不设总超时）
	RemoteTimeout int

	// AccessKey 访问 API 服务的全局验证码：至少 8 位，长度没有上限。
	// 配了就强制校验（只认请求头 Authorization: Bearer <code>，不用 query / 自定义头），
	// 空或短于 8 位 = 不校验（仅本机/内网自用），启动时打印告警。
	AccessKey string

	// InterjectGrace 中途插话等待"递进上下文"的最长秒数（超时回 timeout，客户端自己重发）
	InterjectGrace int

	// ===== skill 运行时 =====
	// PythonBin 执行 skill/*.py 用的解释器（默认 python3）。
	// 值含目录（如 /root/.venv/bin/python3）时，该目录自动前置到 skill 子进程的
	// PATH——venv 里 pip 装的 CLI 工具对 skill 直接可见，无需再单独配路径。
	// 留空或仍是默认的 python3/python 时自动改认家目录 ~/.venv（见 venvDir），
	// 显式写成别的路径（系统解释器、别的 venv）则完全按配置走。
	PythonBin string

	// SkillCtxSkills 需要会话上下文的 skill 名单（SKILL_CTX_SKILLS，逗号分隔，
	// 默认 nohup_run）。只有名单内的 skill 会被注入保留参数 `_ctx`；其余 skill
	// 拿到的 arguments 与模型发来的完全一致，严格校验参数也不会被多出的键绊倒。
	SkillCtxSkills []string

	// ===== 目录（相对路径按 ProjectRoot 解析）=====
	DataDir     string // 数据目录（SQLite 默认落这里；默认 <配置根>/data）
	SkillDirCfg string // skill 脚本目录（默认 <配置根>/skill）

	MaxAPIAttempts int
)

// env 是加载后的原始键值（供 UpdateEnv 写回判断）
var envMap map[string]string

// resolveRoot：GO_SHELL_ROOT > 可执行文件目录 > 当前目录
func resolveRoot() string {
	if v := strings.TrimSpace(os.Getenv("GO_SHELL_ROOT")); v != "" {
		return v
	}
	if exe, err := os.Executable(); err == nil {
		if resolved, err := filepath.EvalSymlinks(exe); err == nil {
			return filepath.Dir(resolved)
		}
		return filepath.Dir(exe)
	}
	wd, _ := os.Getwd()
	return wd
}

// resolveHome 默认配置根：GO_SHELL_HOME > XDG_CONFIG_HOME/go-shell > ~/.config/go-shell
func resolveHome() string {
	if v := strings.TrimSpace(os.Getenv("GO_SHELL_HOME")); v != "" {
		return absPath(v)
	}
	if v := strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME")); v != "" {
		return filepath.Join(absPath(v), "go-shell")
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".config", "go-shell")
	}
	return ProjectRoot
}

func absPath(p string) string {
	if abs, err := filepath.Abs(p); err == nil {
		return abs
	}
	return p
}

func fileExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && !st.IsDir()
}

func dirExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

// ===== 家目录虚拟环境（.venv）=====
//
// 与 shell-tool 的 deploy.py 同一约定：skill 用的 Python 环境放 ~/.venv。
// shell-tool 部署时建好的那份，go-shell 直接复用（依赖不必装两遍）；
// 本机没有则首次生成配置时现建一个，并把解释器路径写进 PYTHON_BIN。
// 换位置用 GO_SHELL_VENV（绝对路径）。

// venvHome 默认虚拟环境目录：家目录下的 .venv（拿不到家目录时返回空）
func venvHome() string {
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".venv")
	}
	return ""
}

// VenvPath 实际使用的虚拟环境目录，由 Load 按 GO_SHELL_VENV 解析（相对路径按
// ProjectRoot）；留空即家目录 ~/.venv。首次生成配置时配置还没解析，只有环境变量可依。
var VenvPath string

// venvDir 虚拟环境目录：GO_SHELL_VENV > ~/.venv
func venvDir() string {
	if VenvPath != "" {
		return VenvPath
	}
	if v := strings.TrimSpace(os.Getenv("GO_SHELL_VENV")); v != "" {
		return absPath(v)
	}
	return venvHome()
}

// venvPython 返回虚拟环境里的解释器路径，没有返回空。
// POSIX（bin/python3）与 Windows（Scripts/python.exe）两套布局都探：
// 部署包跨平台移动、或 WSL 里挂载 Windows 家目录时也能认出来。
func venvPython(dir string) string {
	if dir == "" {
		return ""
	}
	for _, p := range []string{
		filepath.Join(dir, "bin", "python3"),
		filepath.Join(dir, "bin", "python"),
		filepath.Join(dir, "Scripts", "python.exe"),
	} {
		if fileExists(p) {
			return p
		}
	}
	return ""
}

// systemPython 找可用的系统解释器，返回 argv 前缀（如 ["/usr/bin/python3"]、["py","-3"]）。
// 每个候选都真跑一次 -c：Windows 的 python3 常是商店占位程序，存在但一执行就失败。
func systemPython() []string {
	cands := [][]string{{"python3"}, {"python"}}
	if runtime.GOOS == "windows" {
		cands = append(cands, []string{"py", "-3"})
	}
	for _, c := range cands {
		path, err := exec.LookPath(c[0])
		if err != nil {
			continue
		}
		argv := append([]string{path}, c[1:]...)
		if _, err := runPython(argv, 15*time.Second, "-c", "import sys"); err == nil {
			return argv
		}
	}
	return nil
}

// runPython 以 argv 前缀执行 Python 命令，超时即杀，返回合并输出。
func runPython(argv []string, timeout time.Duration, extra ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	args := append(append([]string{}, argv[1:]...), extra...)
	return exec.CommandContext(ctx, argv[0], args...).CombinedOutput()
}

// venvDeps 新建环境后装的最小依赖：与 shell-tool requirements.txt 的常用项对齐，
// skill 里 requests / pymysql 出现频率最高，缺了直接 ModuleNotFoundError。
var venvDeps = []string{"requests", "pymysql"}

// ensureVenv 确保家目录虚拟环境可用，返回解释器路径（失败返回空，只告警不阻断）。
// 只在首次生成配置时调用：已存在就复用，不重装、不升级，失败也不影响用系统 Python。
func ensureVenv(dir string) string {
	if py := venvPython(dir); py != "" {
		return py
	}
	if dir == "" {
		return ""
	}
	sys := systemPython()
	if sys == nil {
		fmt.Fprintln(os.Stderr, "未找到可用的 python3，跳过创建虚拟环境（skill 用系统默认解释器）")
		return ""
	}
	fmt.Fprintf(os.Stderr, "首次运行：正在创建 skill 虚拟环境 %s …\n", dir)
	if out, err := runPython(sys, 180*time.Second, "-m", "venv", dir); err != nil {
		fmt.Fprintf(os.Stderr, "创建虚拟环境 %s 失败：%v %s\n", dir, err, tailText(out, 3))
		return ""
	}

	py := venvPython(dir)
	if py == "" {
		fmt.Fprintf(os.Stderr, "虚拟环境已创建但没找到解释器：%s\n", dir)
		return ""
	}
	// 装依赖要联网，失败不算错：环境本身可用，缺的库用到时再补
	pipArgs := append([]string{"-m", "pip", "install", "--quiet", "--disable-pip-version-check"}, venvDeps...)
	if _, err := runPython([]string{py}, 300*time.Second, pipArgs...); err != nil {
		fmt.Fprintf(os.Stderr, "虚拟环境依赖未装齐（%v），用到时手动补：%s -m pip install %s\n",
			err, py, strings.Join(venvDeps, " "))
	}
	return py
}

// tailText 取输出末 n 行，避免把整段 pip 日志糊到终端。
func tailText(out []byte, n int) string {
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.TrimSpace(strings.Join(lines, " "))
}

// setConfigLine 把配置文件里的 key 改成 value（没有则追加），不碰内存状态。
// 供首次生成配置后回填 PYTHON_BIN 用——那时 envMap 还没建立，不能借 UpdateEnv。
func setConfigLine(path, key, value string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	done := false
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") || !strings.Contains(line, "=") {
			continue
		}
		if strings.TrimSpace(strings.SplitN(line, "=", 2)[0]) == key {
			lines[i] = key + "=" + value
			done = true
			break
		}
	}
	if !done {
		lines = append(lines, key+"="+value)
	}
	return os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644)
}

// SetExampleConfig 注入配置模板（main 里 //go:embed .env.example）。
// 必须在 Load 之前调用；不注入时退回内置最小模板。
func SetExampleConfig(text string) { exampleConfig = text }

const minimalConfig = `DEEPSEEK_API_KEY=
DEEPSEEK_BASE_URL=https://api.deepseek.com
DEEPSEEK_MODEL=deepseek-v4-flash

# 服务端：绑定的 IP 与端口（0.0.0.0 可被局域网访问）
SERVER_HOST=127.0.0.1
SERVER_PORT=8000
API_ACCESS_KEY=

# 远程主机（客户端模式 -h 使用）：别名=地址:端口:访问码，逗号分隔多个
REMOTE_HOSTS=
REMOTE_HOST=
REMOTE_PORT=8000
REMOTE_KEY=
`

// ensureConfigFile 写出配置模板
func ensureConfigFile(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	content := exampleConfig
	if strings.TrimSpace(content) == "" {
		content = minimalConfig
	}
	return os.WriteFile(path, []byte(content), 0o644)
}

// parseDotenv 解析 .env 内容为键值对（支持 export 前缀、引号、双引号内 \n 转义）
func parseDotenv(content string) map[string]string {
	out := map[string]string{}
	for _, raw := range strings.Split(content, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		eq := strings.Index(line, "=")
		if eq <= 0 {
			continue
		}
		key := strings.TrimSpace(line[:eq])
		val := strings.TrimSpace(line[eq+1:])
		if len(val) >= 2 {
			if (val[0] == '"' && val[len(val)-1] == '"') || (val[0] == '\'' && val[len(val)-1] == '\'') {
				q := val[0]
				val = val[1 : len(val)-1]
				if q == '"' {
					val = strings.NewReplacer(`\n`, "\n", `\t`, "\t", `\r`, "\r", `\"`, `"`, `\\`, `\`).Replace(val)
				}
			}
		}
		out[key] = val
	}
	return out
}

func str(m map[string]string, key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	if v, ok := m[key]; ok && strings.TrimSpace(v) != "" {
		return v
	}
	return def
}

// ParseExtraHeaders 解析 LLM_EXTRA_HEADERS：'k=v,k2=v2' / 分号分隔。
// 空值保留为 ""（表示删除该请求头），非法片段忽略。
func ParseExtraHeaders(text string) map[string]string {
	out := map[string]string{}
	for _, part := range strings.FieldsFunc(text, func(r rune) bool { return r == ',' || r == ';' }) {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		eq := strings.Index(part, "=")
		if eq <= 0 {
			continue
		}
		key := strings.TrimSpace(part[:eq])
		if key == "" {
			continue
		}
		out[key] = strings.TrimSpace(part[eq+1:])
	}
	return out
}

// splitNames 解析逗号（或空白）分隔的名字列表，空项丢弃；结果永远非 nil。
func splitNames(text string) []string {
	out := []string{}
	for _, part := range strings.FieldsFunc(text, func(r rune) bool {
		return r == ',' || r == ';' || r == ' ' || r == '\t'
	}) {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

func boolean(m map[string]string, key string, def bool) bool {
	v := strings.ToLower(str(m, key, ""))
	if v == "" {
		return def
	}
	return v == "1" || v == "true" || v == "yes" || v == "on"
}

func integer(m map[string]string, key string, def int) int {
	v := strings.TrimSpace(str(m, key, ""))
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return def
	}
	return n
}

func float(m map[string]string, key string, def float64) float64 {
	v := strings.TrimSpace(str(m, key, ""))
	if v == "" {
		return def
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil {
		return def
	}
	return f
}

// resolveDir 目录类配置：相对路径按 ProjectRoot 解析为绝对路径，空值取默认。
func resolveDir(m map[string]string, key, def string) string {
	v := strings.TrimSpace(str(m, key, ""))
	if v == "" {
		v = def
	}
	if !filepath.IsAbs(v) {
		v = filepath.Join(ProjectRoot, v)
	}
	return v
}

// InferProvider 按 base_url 推断服务商
func InferProvider(baseURL string) string {
	u := strings.ToLower(baseURL)
	if strings.Contains(u, "opencode.ai") && strings.Contains(u, "/go") {
		return "opencode-go"
	}
	if strings.Contains(u, "commandcode.ai") {
		return "commandcode"
	}
	return "deepseek"
}

// Load 加载配置到全局变量。幂等，可重复调用。
//
// 配置根查找：-c > GO_SHELL_HOME/XDG 下的 go.config > <二进制目录>/.env > 生成 go.config。
// 老部署（二进制目录有 .env）继续用它，配置与数据都不搬家。
func Load() {
	ProjectRoot = resolveRoot()
	home := resolveHome()
	exeEnv := filepath.Join(ProjectRoot, ".env")

	switch {
	case ConfigOverride != "":
		// 配置与数据不一定同处（如 -c /etc/go-shell/go.conf + 二进制在 /opt/go-shell）：
		// 只有配置文件所在目录里确实有 data/ 或 skill/ 才把它当配置根，否则跟二进制目录
		dir := filepath.Dir(absPath(ConfigOverride))
		if dirExists(filepath.Join(dir, "data")) || dirExists(filepath.Join(dir, "skill")) {
			ConfigHome = dir
		} else {
			ConfigHome = ProjectRoot
		}
	case fileExists(filepath.Join(home, "go.config")):
		ConfigHome = home
	case fileExists(exeEnv):
		ConfigHome = ProjectRoot
	default:
		ConfigHome = home
	}

	switch {
	case ConfigOverride != "":
		EnvPath = absPath(ConfigOverride)
		if _, err := os.Stat(EnvPath); err != nil {
			fmt.Fprintf(os.Stderr, "配置文件不存在或不可读：%s\n", EnvPath)
			os.Exit(1)
		}
	case ConfigHome == home:
		EnvPath = filepath.Join(ConfigHome, "go.config")
	default:
		EnvPath = filepath.Join(ConfigHome, ".env")
	}

	if !fileExists(EnvPath) {
		_ = os.MkdirAll(filepath.Join(ConfigHome, "data"), 0o755)
		_ = os.MkdirAll(filepath.Join(ConfigHome, "skill"), 0o755)
		// 首次生成配置时顺手把 skill 解释器准备好：~/.venv 有就复用（shell-tool 建的那份），
		// 没有就现建一个，再把解释器路径回填进 PYTHON_BIN——省得装完还得手动改配置。
		venvPy := ensureVenv(venvDir())
		if err := ensureConfigFile(EnvPath); err != nil {
			fmt.Fprintf(os.Stderr, "生成默认配置失败：%v\n", err)
		} else {
			if venvPy != "" {
				if err := setConfigLine(EnvPath, "PYTHON_BIN", venvPy); err != nil {
					fmt.Fprintf(os.Stderr, "写入 PYTHON_BIN 失败：%v\n", err)
				}
			}
			if ConfigHome == home {
				fmt.Fprintf(os.Stderr, "已生成默认配置：%s（数据与 skill 同级）\n", EnvPath)
			}
			if venvPy != "" {
				fmt.Fprintf(os.Stderr, "skill 解释器：%s\n", venvPy)
			}
		}
	}
	data, err := os.ReadFile(EnvPath)
	envMap = map[string]string{}
	if err == nil {
		envMap = parseDotenv(string(data))
	}

	APIKey = str(envMap, "DEEPSEEK_API_KEY", "")
	BaseURL = str(envMap, "DEEPSEEK_BASE_URL", "https://api.deepseek.com")
	Model = str(envMap, "DEEPSEEK_MODEL", "deepseek-v4-flash")
	APIType = strings.ToLower(str(envMap, "DEEPSEEK_API_TYPE", "responses"))
	if APIType != "chat" {
		APIType = "responses"
	}

	Provider = strings.ToLower(str(envMap, "LLM_PROVIDER", ""))
	if Provider == "command-code" {
		Provider = "commandcode"
	}
	if Provider == "" {
		Provider = InferProvider(BaseURL)
	}
	sessionHeader := strings.TrimSpace(str(envMap, "LLM_SESSION_HEADER", ""))
	switch strings.ToLower(sessionHeader) {
	case "none", "off", "-":
		sessionHeader = ""
	case "":
		if strings.HasPrefix(Provider, "opencode") {
			sessionHeader = "x-opencode-session"
		} else if Provider == "commandcode" {
			// Command Code Provider API 要求每个会话稳定携带，缺失会 400 session_id_required
			sessionHeader = "CommandCode-Session-Id"
		}
	}
	SessionHeader = sessionHeader
	UserAgent = str(envMap, "LLM_USER_AGENT", "")
	ExtraHeaders = ParseExtraHeaders(str(envMap, "LLM_EXTRA_HEADERS", ""))

	// 出站 HTTPS：自定义 CA / 跳过校验（自签证书）
	TLSCAFile = strings.TrimSpace(str(envMap, "TLS_CA_FILE", ""))
	if TLSCAFile != "" && !filepath.IsAbs(TLSCAFile) {
		TLSCAFile = filepath.Join(ProjectRoot, TLSCAFile)
	}
	TLSInsecureSkipVerify = boolean(envMap, "TLS_INSECURE_SKIP_VERIFY", false)

	BalanceURL = strings.TrimSpace(str(envMap, "BALANCE_URL", ""))

	// 工具轮上限：0 = 不限制；正数超出后强制基于已有结果作答
	MaxToolRounds = integer(envMap, "MAX_TOOL_ROUNDS", 12)
	// 软提醒阈值：累计到该轮数提示「可先总结」，每满该轮数再提醒；不限制、不终结
	ToolRoundsHint = integer(envMap, "TOOL_ROUNDS_HINT", 60)
	WebSearch = boolean(envMap, "LLM_WEB_SEARCH", false)

	ContextWindowTokens = integer(envMap, "CONTEXT_WINDOW_TOKENS", 1000000)
	if ContextWindowTokens <= 0 {
		ContextWindowTokens = 1000000
	}
	ContextCompactThreshold = float(envMap, "CONTEXT_COMPACT_THRESHOLD", 0.30)
	if ContextCompactThreshold < 0 || ContextCompactThreshold >= 1 {
		ContextCompactThreshold = 0.30
	}
	ContextCompactRepeatStep = float(envMap, "CONTEXT_COMPACT_REPEAT_STEP", 0.10)
	if ContextCompactRepeatStep <= 0 || ContextCompactRepeatStep >= 1 {
		ContextCompactRepeatStep = 0.10
	}
	ContextAutoCompress = boolean(envMap, "CONTEXT_AUTO_COMPRESS", true)
	ContextHardPercent = float(envMap, "CONTEXT_HARD_PERCENT", 0.50)
	if ContextHardPercent < 0 || ContextHardPercent > 1 {
		ContextHardPercent = 0.50
	}
	ContextKeepMessages = integer(envMap, "CONTEXT_KEEP_MESSAGES", 8)
	if ContextKeepMessages < 0 {
		ContextKeepMessages = 8
	}
	ContextKeepToolChars = integer(envMap, "CONTEXT_KEEP_TOOL_CHARS", 4000)
	if ContextKeepToolChars < 200 {
		ContextKeepToolChars = 4000
	}
	ContextKeepToolTailChars = integer(envMap, "CONTEXT_KEEP_TOOL_TAIL_CHARS", 800)
	if ContextKeepToolTailChars < 0 {
		ContextKeepToolTailChars = 800
	}
	ContextPruneToolOnHard = boolean(envMap, "CONTEXT_PRUNE_TOOL_ON_HARD", true)
	ContextLocalCompressMaxRetries = integer(envMap, "CONTEXT_LOCAL_COMPRESS_MAX_RETRIES", 1)
	if ContextLocalCompressMaxRetries < 0 {
		ContextLocalCompressMaxRetries = 1
	}
	TodoInjectMaxItems = integer(envMap, "TODO_INJECT_MAX_ITEMS", 20)
	if TodoInjectMaxItems < 1 {
		TodoInjectMaxItems = 20
	}
	TodoInjectMaxChars = integer(envMap, "TODO_INJECT_MAX_CHARS", 2000)
	if TodoInjectMaxChars < 100 {
		TodoInjectMaxChars = 2000
	}
	SummaryPageChars = integer(envMap, "SUMMARY_PAGE_CHARS", 4000)
	if SummaryPageChars < 100 {
		SummaryPageChars = 4000
	}

	TrimEnabled = boolean(envMap, "OUTPUT_TRIM_ENABLED", true)
	TrimHost = strings.TrimSpace(str(envMap, "OUTPUT_TRIM_HOST", ""))
	TrimPort = integer(envMap, "OUTPUT_TRIM_PORT", 0)
	TrimMode = strings.ToLower(str(envMap, "OUTPUT_TRIM_MODE", "auto"))
	if TrimMode != "chain" {
		TrimMode = "auto"
	}
	TrimFormat = strings.ToLower(str(envMap, "OUTPUT_TRIM_FORMAT", "term"))
	switch TrimFormat {
	case "term", "json", "web", "matches", "lockfile", "auto":
	default:
		TrimFormat = "term"
	}
	TrimTimeout = float(envMap, "OUTPUT_TRIM_TIMEOUT", 10)
	if TrimTimeout < 0.5 {
		TrimTimeout = 0.5
	}
	TrimRetrySeconds = float(envMap, "OUTPUT_TRIM_RETRY_SECONDS", 60)
	if TrimRetrySeconds < 0 {
		TrimRetrySeconds = 0
	}
	// 预算跟 execute_system_command 的 6000 截断对齐：服务端按预算裁，
	// 保首行 / 报错行 / 尾段，宿主那道截断就退化为兜底。
	TrimMaxChars = integer(envMap, "OUTPUT_TRIM_MAX_CHARS", 6000)
	if TrimMaxChars < 200 {
		TrimMaxChars = 6000
	}

	DebugSendSeq = boolean(envMap, "DEBUG_SEND_SEQ", false)
	UserTips = strings.TrimSpace(str(envMap, "user_tips", ""))

	OpenVikingURL = str(envMap, "OPENVIKING_URL", "")
	OpenVikingKey = str(envMap, "OPENVIKING_KEY", "")
	OpenVikingUser = str(envMap, "OPENVIKING_USER", "")
	OpenVikingAgent = str(envMap, "OPENVIKING_AGENT", "default")

	OVFindThreshold = float(envMap, "OV_FIND_THRESHOLD", 0.4)
	OVFindLimit = integer(envMap, "OV_FIND_LIMIT", 3)
	OVInject = strings.ToLower(str(envMap, "OV_INJECT", "question"))
	if OVInject != "off" && OVInject != "question" && OVInject != "step" && OVInject != "both" {
		OVInject = "question"
	}
	OVProfile = boolean(envMap, "OV_PROFILE", false)
	OVCapture = boolean(envMap, "OV_CAPTURE", false)
	OVCaptureAssistantTurns = boolean(envMap, "OV_CAPTURE_ASSISTANT_TURNS", true)
	OVCaptureMaxLength = integer(envMap, "OV_CAPTURE_MAX_LENGTH", 24000)
	OVCaptureToolMaxChars = integer(envMap, "OV_CAPTURE_TOOL_MAX_CHARS", 1000000)
	OVMinQueryLength = integer(envMap, "OV_MIN_QUERY_LENGTH", 3)
	OVRecallDedupTurns = integer(envMap, "OV_RECALL_DEDUP_TURNS", 5)
	OVProfileTokenBudget = integer(envMap, "OV_PROFILE_TOKEN_BUDGET", 1000)
	OVWorkspacePeer = boolean(envMap, "OV_WORKSPACE_PEER", false)
	OVPeerID = str(envMap, "OV_PEER_ID", "")

	SkillHubType = strings.ToLower(str(envMap, "SKILL_HUB_TYPE", ""))
	SkillHubBase = strings.TrimRight(str(envMap, "SKILL_HUB_BASE", ""), "/")
	SkillHubRepo = strings.Trim(str(envMap, "SKILL_HUB_REPO", "abc12524/shell-skills"), "/")
	SkillHubBranch = str(envMap, "SKILL_HUB_BRANCH", "main")
	if SkillHubBranch == "" {
		SkillHubBranch = "main"
	}
	SkillHubToken = str(envMap, "SKILL_HUB_TOKEN", "")

	// 自更新（-u/--update）的 Release API；留空用内置的 GitHub latest，
	// 内网可指到 Gitea：http://<host>:3000/api/v1/repos/<owner>/<repo>/releases?limit=1
	UpdateAPI = strings.TrimSpace(str(envMap, "UPDATE_API", ""))

	DBOnline = boolean(envMap, "DB_ONLINE", true)
	DataDir = resolveDir(envMap, "DATA_DIR", filepath.Join(ConfigHome, "data"))
	SQLitePath = str(envMap, "SQLITE_DB_PATH", filepath.Join(DataDir, "shell_tool.db"))

	MySQLHost = str(envMap, "MYSQL_HOST", "")
	MySQLPort = integer(envMap, "MYSQL_PORT", 3306)
	MySQLUser = str(envMap, "MYSQL_USER", "")
	MySQLPass = str(envMap, "MYSQL_PASSWORD", "")
	MySQLDB = str(envMap, "MYSQL_DB", "")

	ServerHost = str(envMap, "SERVER_HOST", "127.0.0.1")
	ServerPort = integer(envMap, "SERVER_PORT", 8000)
	ServerTLSCert = strings.TrimSpace(str(envMap, "SERVER_TLS_CERT", ""))
	ServerTLSKey = strings.TrimSpace(str(envMap, "SERVER_TLS_KEY", ""))

	// SSE / 同步接口 / 异步任务队列（对齐 shell-tool server/api.py 的配置常量）
	SSEHeartbeatInterval = float(envMap, "SSE_HEARTBEAT_INTERVAL", 15)
	if SSEHeartbeatInterval < 1 {
		SSEHeartbeatInterval = 1
	}
	ChatSyncTimeout = float(envMap, "CHAT_SYNC_TIMEOUT", 120)
	if ChatSyncTimeout < 1 {
		ChatSyncTimeout = 1
	}
	TaskMaxWorkers = integer(envMap, "TASK_MAX_WORKERS", 2)
	if TaskMaxWorkers < 1 {
		TaskMaxWorkers = 1
	}
	TaskMaxQueue = integer(envMap, "TASK_MAX_QUEUE", 16)
	if TaskMaxQueue < 1 {
		TaskMaxQueue = 1
	}
	TaskEventBuffer = integer(envMap, "TASK_EVENT_BUFFER", 2000)
	if TaskEventBuffer < 10 {
		TaskEventBuffer = 10
	}
	TaskTTLSeconds = float(envMap, "TASK_TTL_SECONDS", 1800)
	if TaskTTLSeconds < 1 {
		TaskTTLSeconds = 1
	}
	TaskMaxRetained = integer(envMap, "TASK_MAX_RETAINED", 100)
	if TaskMaxRetained < 1 {
		TaskMaxRetained = 1
	}
	TaskContinueOnDisconnect = boolean(envMap, "TASK_CONTINUE_ON_DISCONNECT", true)

	// 远程客户端：别名表 + 默认目标
	RemoteHosts = parseRemoteHosts(str(envMap, "REMOTE_HOSTS", ""))
	RemoteHost = strings.TrimSpace(str(envMap, "REMOTE_HOST", ""))
	RemotePort = integer(envMap, "REMOTE_PORT", 8000)
	RemoteKey = strings.TrimSpace(str(envMap, "REMOTE_KEY", ""))
	RemoteTimeout = integer(envMap, "REMOTE_TIMEOUT", 15)
	if RemoteTimeout < 1 {
		RemoteTimeout = 1
	}

	// 访问口令：API 服务的全局验证码，至少 8 位（太短等于没配，避免弱口令半开）
	AccessKey = strings.TrimSpace(str(envMap, "API_ACCESS_KEY", ""))
	InterjectGrace = integer(envMap, "INTERJECT_GRACE", 20)
	if InterjectGrace < 1 {
		InterjectGrace = 1
	}

	// skill 解释器：显式配了就用配的；留空或仍是模板默认的 python3 / python 时，
	// 家目录 .venv 存在就直接用它（shell-tool 装好的依赖立刻对 skill 可见）。
	VenvPath = ""
	if v := strings.TrimSpace(str(envMap, "GO_SHELL_VENV", "")); v != "" {
		VenvPath = v
		if !filepath.IsAbs(VenvPath) {
			VenvPath = filepath.Join(ProjectRoot, VenvPath)
		}
	}
	PythonBin = strings.TrimSpace(str(envMap, "PYTHON_BIN", ""))
	switch PythonBin {
	case "", "python3", "python":
		if py := venvPython(venvDir()); py != "" {
			PythonBin = py
		} else if PythonBin == "" {
			PythonBin = "python3"
		}
	}
	// 写死的是路径但文件已经没了（如 rm -rf ~/.venv 后配置里还留着旧路径）：
	// 退回家目录 venv / 系统 python3，别让所有 skill 都卡在 fork/exec 找不到解释器。
	// 只看带分隔符的路径——裸命令名（python3、py）交给 PATH 去找，不在这里判。
	if strings.ContainsAny(PythonBin, `/\`) && !fileExists(PythonBin) {
		if py := venvPython(venvDir()); py != "" {
			PythonBin = py
		} else {
			PythonBin = "python3"
		}
	}
	SkillDirCfg = resolveDir(envMap, "SKILL_DIR", filepath.Join(ConfigHome, "skill"))
	SkillCtxSkills = splitNames(str(envMap, "SKILL_CTX_SKILLS", "nohup_run"))

	MaxAPIAttempts = integer(envMap, "MAX_API_ATTEMPTS", 4)
	if MaxAPIAttempts < 1 {
		MaxAPIAttempts = 1
	}
}

// MySQLConfigured 是否已配置 MySQL（host/user/database 任一为空视为未配置）
func MySQLConfigured() bool {
	return MySQLHost != "" && MySQLUser != "" && MySQLDB != ""
}

// AccessKeyMinLen 访问验证码的最低长度（按字符数）。短于此值视为未配置，
// 避免「配了个 3 位的」被当成开着——那比不配还危险。
const AccessKeyMinLen = 8

// AccessKeyEnabled 是否启用了 API 访问校验：API_ACCESS_KEY 至少 AccessKeyMinLen 位。
func AccessKeyEnabled() bool { return utf8.RuneCountInString(AccessKey) >= AccessKeyMinLen }

// AccessKeyTooShort 配了但长度不够（启动日志据此明确提示，而不是含糊地当成「没配」）。
func AccessKeyTooShort() bool { return AccessKey != "" && !AccessKeyEnabled() }

// CheckAccessKey 校验客户端带来的验证码（常数时间比对，防时序侧信道）。
// 未配置时返回 true（不校验）；配了就必须一致。
func CheckAccessKey(given string) bool {
	if !AccessKeyEnabled() {
		return true
	}
	return subtle.ConstantTimeCompare([]byte(strings.TrimSpace(given)), []byte(AccessKey)) == 1
}

// UpdateEnv 把配置写回配置文件（已有则替换该行，否则追加），并同步内存配置。
// 供 CLI -k/-m 使用：本次进程立即生效，后续进程（含 server）也读取新值。
func UpdateEnv(updates map[string]string) error {
	var lines []string
	if data, err := os.ReadFile(EnvPath); err == nil {
		lines = strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	}
	pending := map[string]string{}
	for k, v := range updates {
		pending[k] = v
	}
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") || !strings.Contains(line, "=") {
			continue
		}
		key := strings.TrimSpace(strings.SplitN(line, "=", 2)[0])
		if _, ok := pending[key]; ok {
			lines[i] = fmt.Sprintf("%s=%s", key, pending[key])
			delete(pending, key)
		}
	}
	for k, v := range pending {
		lines = append(lines, fmt.Sprintf("%s=%s", k, v))
	}
	if err := os.WriteFile(EnvPath, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		return err
	}
	// 同步内存配置
	for k, v := range updates {
		envMap[k] = v
		switch k {
		case "DEEPSEEK_API_KEY":
			APIKey = v
		case "DEEPSEEK_MODEL":
			Model = v
		}
	}
	return nil
}
