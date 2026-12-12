# AGENTS.md

本文件面向在此仓库中工作的 AI 与人类贡献者，描述**已经存在的事实**与**不可随意打破的约束**。
与 README 的分工：README 讲「怎么用」，本文件讲「怎么改」。

## 1. 项目事实

- 定位：`shell-tool`（Python）的 Go 重写版，单二进制交付的终端 AI agent——同一套 LLM 对话、
  同一套 skill 体系、同一份配置项与事件协议。
- 三种运行模式，共用一套引擎（`internal/chat`）：
  1. 本机对话（默认）：直接跑引擎，SQLite + 终端渲染；
  2. `go-shell server`：HTTP/SSE 服务端（`internal/server`）；
  3. `go-shell -h <别名>`：远程客户端（`internal/client`），只渲染 SSE 事件，不碰数据库。
- **协议基准是 Python 版**：工具 schema、事件字段（`t=kind`）、信封格式、配置项名、会话表结构，
  都与 `shell-tool` 的 `dp.py` / `core/*` / `server/api.py` 对齐。改这些之前先看原版，不要「重新设计」。
- 技术栈：标准库 `net/http`（无 Web 框架）；SQLite 用 `modernc.org/sqlite`（纯 Go，免 CGO，
  交叉编译靠它）；MySQL 用 `go-sql-driver/mysql`；终端渲染用 `charmbracelet/glamour` +
  `lipgloss`；`golang.org/x/{term,sys,text}` 处理终端与编码。
- Go 版本见 `go.mod`（`go 1.26.0`）。风格以 `gofmt` 为准。
- 版本号只有一个来源：`main.go` 的 `version` 变量（默认 `v0.1.10`）。发布流水线用
  `-ldflags "-X main.version=vX.Y.Z"` 覆盖，帮助首行与 Release 页面都看它。
- 单二进制：`//go:embed` 打进两个文件——`runner.py`（`internal/tools/runner.go`）与
  `.env.example`（`main.go`，作为配置模板）。部署目录只需一个二进制。
- `main.go` 只做组装：`console.Init()` → 预扫 `-c` → `config.Load()` → 按模式分派。不在这里写业务。

## 2. 目录与分层

```
main.go                    入口：控制台初始化 → 配置 → 模式分派（server / update / remote / 对话）
internal/
  config/                  配置唯一来源：.env/go.config 解析、配置根查找、远程主机表、UpdateEnv 写回
  console/                 Windows 控制台代码页 + ANSI 初始化（非 Windows 空实现，build tag 分文件）
  chat/                    对话主流程 RunTurn：会话解析 → 记忆注入 → llm 循环 → 落库 → 用量
  llm/                     唯一 LLM 出口：Responses / Chat Completions 流式 + 工具调用循环 + 重试
  tools/                   原生工具：get_system_info / ask_user / execute_system_command / skill / skill_hub / compress_context
    runner.go, runner.py   skill 执行 shim（内嵌，运行期落到临时目录）
    proc_*.go              子进程树超时击杀（Unix 进程组 / Windows taskkill /T）
    charset.go             Windows GBK→UTF-8 修正
    skillhub.go            远程 skill 仓库（GitHub / Gitea）列表 / 安装 / 卸载 / 更新
    skillhub_meta.go       .hub.json 安装记录：版本、来源、文件 blob SHA、增量更新判断
  events/                  语义事件层：Sink 接口、Terminal 渲染（render.go）、Channel（SSE）
  envelope/                工具结果信封 {"status":"ok",...} / {"status":"error",...}
  db/                      存储层：SQLite 唯一读写源 + MySQL 幂等同步副本
  recall/                  OpenViking 记忆召回 / profile / session 抓取
  interject/               运行中轮次的中途插话（进程内队列 + 工具边界递进）
  trim/                    命令输出交给修剪服务压缩，异常一律回退原文
  billing/                 DeepSeek / OpenCode Go 峰谷计价与费用
  selfupdate/              -u：查 Release → 下载 → sha256 校验 → 原地替换自身
  server/                  HTTP 传输层：路由 + 访问校验 + SSE 写出
  client/                  -h：POST /chat/stream 并把 SSE 还原成本地渲染
```

调用链只有一个方向：

```
main / server（传输层）
   → chat.RunTurn（唯一编排：会话、注入、llm、落库、用量）
       → llm（出网）   tools（子进程/工具）   db（SQL）   recall（记忆）   events（输出）
```

- 只有 `llm`、`client`、`recall`、`selfupdate`、`trim`、`tools`（skill_hub / web 相关）允许发 HTTP。
- 只有 `db` 允许写 SQL；只有 `tools` 允许起 Python / 系统命令子进程。
- `server` 与 `client` 都**不许**自己实现对话流程：前者调 `chat.RunTurn`，后者只转发与渲染。

## 3. 硬性规则

### 3.1 引擎唯一

- CLI 与 server 必须走同一条 `chat.RunTurn`。需要「服务端特有的行为」时，改 `RunTurn` 或
  `Options`，不要复制一份平行流程。
- `client` 模式不读本地数据库、不改配置（`-k`/`-m` 在该模式下被忽略并提示），远端才是唯一真相。
- 会话解析（`ResolveSession`）与「默认复用最近活跃会话」的语义不要在两处实现。

### 3.2 事件协议

- `events.Sink` 只产出**语义事件**（`t=kind` + 字段），展示形态交给 Sink：终端是
  `render.go`，服务端是 `Channel` → SSE。不要在 `chat`/`llm` 里直接 `fmt.Print` 面向用户的正文。
- 新增或修改事件类型时，三处必须同时处理：`events.Terminal`、`events.Channel`、`client` 的 SSE
  还原（并在需要时同步 Python 版字段名）。漏一处就表现为「本地有、远端没有」。
- SSE 帧格式固定：`data: {"type":...}` 逐行 + `: heartbeat` 注释保活。字段改名等于破坏协议，
  Web 端与 `-h` 客户端都依赖它。

### 3.3 工具与 skill

- 工具 schema 在 `tools.ToolsSchema()`，与 Python 版**逐字一致**（含描述文案）。工具集只有
  `get_system_info` / `ask_user` / `execute_system_command` / `skill` / `skill_hub` /
  `compress_context`；`LLM_WEB_SEARCH=true`
  时追加服务端内置的 `{"type":"web_search"}`（Responses API 的服务端工具，不是本地实现）。
- 工具返回值**必须是信封 JSON 字符串**：成功 `envelope.Ok`，失败 `envelope.Error(msg, code)`。
  不要返回裸文本、不要返回 Go 结构体。
- skill 仍是 Python 脚本（与 `shell-skills` 仓库兼容）：`runner.py` 把 skill 目录的父目录加进
  `sys.path`，按 `<目录名>.<skill 名>.skill` 导入并调用 `run(arguments)`。
  - 目录名会被当 Python 包名用，**只能是字母/数字/下划线**；
  - 子进程 cwd = skill 目录的父目录（skill 里相对路径找 `data/` 靠它）；
  - 磁盘上没有 `core` 包时，runner 会注入内存版 `core.tools.envelope` 兼容层——不要为了兼容
    再去部署目录拷 `core/`。
- 解释器来自 `config.PythonBin`，不要硬编码 `python3`：默认会自动认家目录 `~/.venv`
  （与 shell-tool `deploy.py` 同一约定，见 `config.venvDir`），首次生成配置时还会顺手建。
- skill 子进程的环境变量不能丢：`PYTHONUTF8=1`、`PYTHONIOENCODING=utf-8`，以及解释器所在目录
  前置到 `PATH`（venv 里的 CLI 才对 skill 可见）。输出必须过 `toUTF8` + `normalizeCRLF`
  ——Windows 中文环境下 skill 子进程输出是 GBK，不过这一层就是乱码 + JSON 解析失败。
- skill 头部注释（`# skill:` / `# description:` / `# status:` / `# usage:`）是注册表唯一来源，
  格式改动要同时改 `skill.go` 的正则与 `SetStatus` 的回写逻辑。
- 安装/更新在 `skill/<名称>/.hub.json` 记录版本、来源与文件 blob SHA；`-U` 用
  `CheckUpdate` 先比版本、再按 Contents API 的目录 sha 比对，未变化不下载。该文件以 `.`
  开头，注册器跳过；不要把它纳入 skill 分发内容。

### 3.4 配置

- 优先级：**真实环境变量 > 配置文件**（与 python-dotenv 一致）。不要在代码里读别的地方。
- 配置根查找顺序（`config.Load` 的 `switch`）：`-c` 指定 → `GO_SHELL_HOME` / `XDG_CONFIG_HOME`
  → `~/.config/go-shell`（存在 `go.config`）→ 二进制目录 `.env`（老部署，配置与数据都不搬家）
  → 都没有则在 `~/.config/go-shell` 生成。**不要改动这个顺序**，老部署会「被搬家」。
- 写回配置只有一条路：`config.UpdateEnv`（`-k`/`-m` 用）。写回后要同步内存字段，否则本次进程
  行为与文件不一致。
- 新增配置项要**同时**改三处：`config.go`（字段 + 解析 + 注释）、`.env.example`（它就是内嵌模板）、
  `README.md` 的配置段。漏了模板，新机器生成的配置就没有这一项。
- 访问口令：`API_ACCESS_KEY` ≥ 8 位才生效，除 `/health` 外所有接口都要 `withAccess`。
  不要为了调试放宽这段逻辑，也不要把 `/health` 之外的路径加进白名单。

### 3.5 存储

- SQLite 是唯一读写源；MySQL 只是同步副本：按 `uid` 幂等去重、`synced` 标记失败重试。
- MySQL 未配置（`MYSQL_HOST/USER/DB` 任一为空）或 ping 失败时**必须静默降级**，只落本地。
  任何落库改动都要保住这个行为——数据库不能拖垮对话。
- 表结构改动要同时改两份 DDL：`sqliteSchema` 与 `initSchemaMySQL`（字段类型/索引对齐）。
  旧数据补 `uid` 的迁移语句在 `ResolveBackend` 里，不要删。

### 3.6 平台差异

- 平台相关代码用 build tag 分文件（`console_*.go`、`proc_*.go`、`cursor_*.go`），不要在一个函数里
  堆 `runtime.GOOS` 分支（`systemPython` 这类「探测」逻辑除外）。
- Windows：控制台代码页 936→65001 在 `console.Init` 里做一次，不要在别处 `fmt.Print` ANSI 兜底；
  子进程超时用 `taskkill /T` 整树击杀，Unix 用进程组。
- 仓库行尾统一 LF（`.gitattributes`：`* text=auto eol=lf`，`*.bat/*.cmd/*.ps1` 例外）。
  不要把编辑器默认的 CRLF 提交进来。

### 3.7 输出修剪（trim）

- `trim.Apply` 只省 token：服务不可达、超时、非 2xx、解码失败、压缩后不更短，**一律静默回退原文**。
- 不要让它影响 `execute_system_command` 的退出码、`lossy` 判断之外的语义，也不要把它变成硬依赖。

### 3.8 自更新

- 只替换自身二进制：Windows 不能覆盖运行中的 exe，先改名 `.old` 再换；Linux 直接 rename。
  `.old` / 临时文件不能进仓库。
- Release 源默认 GitHub latest，内网用 `UPDATE_API` 指到 Gitea；两种 JSON（单对象 / 数组）都要认。
- 目标是私网/环回地址时要绕过 `HTTP_PROXY`（本机常驻代理会把请求送进代理而失败）。

### 3.9 中途插话（interject）

- `interject.Begin` / `turn.End` 必须成对（`defer`），否则插话会被投进没人消费的队列，客户端等到超时。
- 只在工具边界递进；这一轮没走到边界就返回 `timeout`，由客户端按新消息重发，不要跨轮次复用队列。

### 3.10 提示词与注入

- 注入给模型的上下文一律走「当天消息 + `injectTurnContext` 包裹」，不要往 `buildSystemPrompt`
  里拼可变内容（system prompt 变化会破坏上下文缓存的稳定性假设）。
- skill 列表是**一次性注入**（新会话或 skill 集变化时）。不要把全部 skill 说明塞进每一轮。

## 4. 命令

```bash
# 构建（本机 Windows 仅用于看编译错误；正式编译在 nuc5）
go build -o go-shell .

# 测试 / 静态检查（离线，不触网、不连库）
go test ./... -count=1
go test ./internal/config -run TestVenvPythonLayouts -v
go vet ./...
gofmt -l .            # 有输出即未格式化：gofmt -w .

# 本地试跑
go run . "你好"
go run . -U                          # 更新已装 skill（不带名称=全部）
go run . server                     # 服务端（SERVER_HOST / SERVER_PORT）
go run . -h nuc5 "看看磁盘"          # 远程客户端（REMOTE_HOSTS 里的别名）

# 交叉编译（modernc sqlite 纯 Go，CGO 必须关）
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags '-s -w' -o go-shell .

# 发布（推 tag 即版本号）
git tag v0.1.11 && git push origin v0.1.11 && git push github v0.1.11
```

## 5. 测试要求

- 测试**不得访问外网、不得连数据库、不得起真实 socket**。上游用 `httptest` 或直接测纯函数。
- 已有用例的包：`config`、`events`、`tools`、`trim`、`interject`、`billing`。改动这些包的
  解析/裁剪/编码/协议逻辑必须补用例；纯渲染调整至少保证 `go test ./...` 仍全绿。
- 编码相关改动要有 GBK / CRLF 的真实字节用例（`tools/charset_test.go`、`events/crlf_test.go`
  已有样例，别用「看起来对」的 ASCII 糊过去）。
- `llm` / `chat` 没有 mock 层，改完至少手工跑一轮：流式正文、工具调用、`/chat/stream` 客户端
  模式、`-h` 远程模式各一次。
- 提交前 `go vet ./...` 与 `go test ./... -count=1` 必须干净。

## 6. 部署与发布

- 生产：nuc5（`192.168.30.181`）的 `/opt/go-shell`（git 仓库，origin 指 Gitea），systemd
  `go-shell.service` 拉起 `/usr/local/bin/go-shell`，监听 `0.0.0.0:8000`。
  **生效配置是 `/root/.config/go-shell/go.config`**；`/opt/go-shell/.env` 是历史遗留，不要当权威。
- 更新流程：`git pull` → `go build` → `install -m755 go-shell /usr/local/bin/go-shell` →
  `systemctl restart go-shell`。Go 编译在 nuc5 上做，工具链版本要满足 `go.mod` 的要求
  （不够时用 `GOTOOLCHAIN=auto` 让它自己拉，内网配好 `GOPROXY`）。
- CI：`.gitea/workflows/ci.yml`（手动 dispatch：vet + test + 四平台交叉编译，只编译不发布）；
  `.gitea/workflows/release.yml`（推 `v*` tag 或手动 dispatch；`publish=false` 只编译）。
  两处都**不用 `uses: actions/*`**，checkout 直接 `git` + token——内网拉 action 仓库会偶发 EOF。
- 产物：`linux-amd64` / `linux-arm64` / `linux-armv7` / `windows-amd64`，`tar.gz`（Unix）
  与 `zip`（Windows），附 `checksums.txt`（自更新靠它校验 sha256）。
- 双远端：`origin` = 自建 Gitea（`hollow/go-shell`），`github` = `git@github.com:abc12524/go-shell.git`
  （用 SSH——HTTPS 走 gh 的 OAuth token 缺 `workflow` scope，推带 `.github/workflows/` 的提交会被拒）。
  业务提交两端都推。

## 7. 不要做

- 不要在本机（Windows）编译产物用于部署；编译放 nuc5。
- 不要把 `go.config` / `.env` / `data/` / 二进制 / `*.old` 提交进仓库（`.gitignore` 已覆盖，别加例外）。
- 不要为「以后可能要」预埋抽象层、配置开关或空包；当前分层够用。
- 不要在仓库里留临时脚本、调试输出、截图、测试产物；临时文件放仓库外。
- 不要给 server / client 各写一套对话或渲染流程；不要绕开 `RunTurn` 与 `events.Sink`。
- 不要为了「更 Go 一点」改掉与 Python 版对齐的字段名、配置名、信封结构。
- 不要自行 `git commit` / `git push`，除非明确要求。
- 不要顺手改与当前任务无关的代码或格式。
