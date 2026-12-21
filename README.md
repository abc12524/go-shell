# go-shell

单二进制的流式对话 CLI + HTTP API，对话引擎与 HTTP 服务同进程运行，不 fork 子进程。

三种运行模式：

| 命令 | 模式 |
|---|---|
| `go-shell "问题"` | 本机终端：引擎在本进程，直接输出 |
| `go-shell server` | 远程服务端：监听 HTTP，供别的机器连 |
| `go-shell -h 别名 "问题"` | 远程客户端：连远端 server，内容仍在本终端输出 |

## 构建与运行

```bash
GOPROXY=https://goproxy.cn,direct go mod tidy
GOPROXY=https://goproxy.cn,direct go build -o go-shell .
cp .env.example .env          # 首次：填 API Key 等
```

```bash
./go-shell "你好"              # 默认复用最近活跃会话
./go-shell -n "新话题"         # 终结当前会话并新开
./go-shell -s / -s <id>        # 列会话 / 继续指定会话
./go-shell -S / -S <名称>      # 列 skill / 切换 disable
./go-shell -I / -I <名称> / -D <名称>   # 远程 skill 列表 / 安装 / 删除
./go-shell -U / -U <名称...>   # 更新已装 skill（不带名称=全部；版本/文件未变自动跳过）
./go-shell -k <key> / -m <model>        # 改 API Key / 模型，写回当前配置文件
./go-shell --todo [动作]              # 不调模型操作当前/指定(-s)会话 todo：
                                      #   list（默认）/ add <内容> / update <编号> <状态|内容> /
                                      #   content <编号> <内容> / status <编号> <状态> /
                                      #   done|cancel|pending|in_progress <编号> / delete <编号>
./go-shell --summary [动作]           # 查看/编辑摘要：get [版本]（默认最新）/ edit / set <内容>
./go-shell -c /path/to/.env server      # 启动 API
./go-shell -u                  # 自更新：查最新 Release → 下载本平台包 → 校验 → 替换自身
./go-shell -h nuc5 "你好"       # 连 nuc5，内容在本终端输出
```

## 配置位置

查找顺序（决定 `go.config`、`data/`、`skill/` 在哪）：

1. `-c/--config <路径>`
2. `GO_SHELL_HOME` / `XDG_CONFIG_HOME`
3. `~/.config/go-shell/go.config`（存在就用）
4. `<二进制目录>/.env`（老部署，存在就用，配置与数据都留在原地）
5. 都没有 → 在 `~/.config/go-shell/` 生成 `go.config`，并建好 `data/`、`skill/`、
   以及 skill 用的家目录虚拟环境 `~/.venv`（已有则复用，见下）

Windows 同为 `%USERPROFILE%\.config\go-shell`。配置模板 `//go:embed` 在二进制里，
机器上只有 `go-shell` 一个文件也能生成完整配置。

`-c` 只改「配置文件在哪」；`data/`、`skill/` 仍跟二进制目录走，除非该配置目录里本来就有
`data/` 或 `skill/`（此时它也算配置根）。要完全分开就用 `DATA_DIR` / `SKILL_DIR`。

## 功能

- LLM 双协议：DeepSeek Responses API / OpenAI 兼容 Chat Completions，流式输出
- 工具：get_system_info / ask_user / execute_system_command / skill / skill_hub /
  compress_context（可选 web_search）
- 上下文水位：按 `CONTEXT_WINDOW_TOKENS` 显示占用；达到 `CONTEXT_COMPACT_THRESHOLD`
  时注入压缩提醒，模型可用 `compress_context` 提交交接文档，下轮自动新会话并注入 `<history>`
- LLM 额外请求头：`LLM_EXTRA_HEADERS=k=v,k2=v2`，值里的 `{session}` 替换为会话 id 的哈希令牌
- 命令输出修剪：`execute_system_command` 的输出先经 rtk-web 压缩再回模型（`OUTPUT_TRIM_*`；
  服务不可达、超时、返回异常时静默回退原文，不影响退出码）。请求带 `max_chars`
  （`OUTPUT_TRIM_MAX_CHARS`，默认 6000），服务端按预算裁：首行 / 报错行 / 尾段优先，
  其余等间隔采样并标 `[… N lines elided …]`；被裁过时 `trim` 里带 `lossy: true`。
  代码里的 6000 字符截断因此退化为兜底。
- skill：`skill/<名称>/skill.py` 由 `PYTHON_BIN` 子进程执行，runner 经 `//go:embed` 内嵌
  （运行时写临时文件），并自动注入 `core.tools.envelope` 兼容层，部署目录无需带 `core/`
- skill 运行时用家目录虚拟环境（`~/.venv`，与 shell-tool 的 `deploy.py` 同一约定）：
  已存在就直接复用，`PYTHON_BIN` 留空/保持默认 `python3` 时自动认它；首次生成
  `go.config` 时若没有则顺手 `python3 -m venv ~/.venv` 建一个（装 `requests`、`pymysql`），
  并把解释器路径回填进配置。失败只告警，回退系统 `python3`。位置可用 `GO_SHELL_VENV` 改
- 存储：本地 SQLite 唯一读写源 + 在线 MySQL 幂等同步（uid 去重 / synced 标记）
- OpenViking：question/step 记忆注入、profile 索引、session 抓取与 commit
- 计费：DeepSeek / OpenCode Go 峰谷单价、费用与余额查询（`BALANCE_URL` 留空走官方
  `/user/balance` + API Key；配了则查自建网关的 `/api/balance`，无需 Key）
- 远程客户端：`-h 别名` 连远端，SSE 事件还原成本地终端渲染，与本地同一套事件协议；
  支持 `https://` 目标与自签证书（`TLS_CA_FILE` 或 `TLS_INSECURE_SKIP_VERIFY`）
- 自签证书：所有出站 HTTPS（LLM / OpenViking / skill 仓库 / 修剪 / 自更新 / 余额）
  共用一套信任配置；server 也可用 `SERVER_TLS_CERT` / `SERVER_TLS_KEY` 直接以 HTTPS 启动
- 自更新：`-u/--update` 查最新 Release → 下载本平台的包 → sha256 校验 → 原地替换自身
  （源默认 GitHub，内网用 `UPDATE_API` 指到 Gitea）

## 配置（.env）

```bash
SERVER_HOST=127.0.0.1   # 127.0.0.1 仅本机 / 0.0.0.0 所有网卡
SERVER_PORT=8000
SERVER_TLS_CERT=        # 可选：HTTPS 证书（PEM 路径），与下面一项同时配置
SERVER_TLS_KEY=         # 可选：HTTPS 私钥（PEM 路径）；自签证书可直接用
API_ACCESS_KEY=         # 全局验证码：≥8 位生效，留空或过短 = 不校验
SSE_HEARTBEAT_INTERVAL=15  # SSE 心跳保活间隔（秒）
CHAT_SYNC_TIMEOUT=120   # /chat 同步等待上限（秒），超时取消任务并 504
TASK_MAX_WORKERS=2      # 异步任务并发 worker 数
TASK_MAX_QUEUE=16       # 异步任务排队上限，满时 429
TASK_EVENT_BUFFER=2000  # 单任务事件 ring buffer 条数（SSE 可续传）
TASK_TTL_SECONDS=1800   # 任务完成后保留时长（秒）
TASK_MAX_RETAINED=100   # 最多保留任务数
TASK_CONTINUE_ON_DISCONNECT=true  # SSE 断开后任务是否继续执行

TLS_CA_FILE=            # 出站 HTTPS 额外信任的 CA（PEM）；适配内网自签服务
TLS_INSECURE_SKIP_VERIFY=false  # true=跳过证书校验（仅调试；生产优先用 CA）
INTERJECT_GRACE=45      # 插话等待落地的最长秒数
PYTHON_BIN=python3      # skill 解释器；留空/默认值自动认 ~/.venv，写死则按写的来
GO_SHELL_VENV=          # 虚拟环境位置（不填 = ~/.venv）
SKILL_DIR=              # 默认 <配置根>/skill
DATA_DIR=               # 默认 <配置根>/data，SQLite 落这里

REMOTE_HOSTS=           # 别名=地址:端口:访问码，逗号分隔多个
REMOTE_HOST=            # -h 不带值时的默认目标
REMOTE_PORT=8000
REMOTE_KEY=             # 默认访问码（= 对端 API_ACCESS_KEY）
REMOTE_TIMEOUT=15       # 建连 / 健康检查超时（秒），流式对话不设总超时

LLM_EXTRA_HEADERS=      # 额外请求头，如 x-trace-tag=team-a,x-session={session}
CONTEXT_WINDOW_TOKENS=1000000  # 模型上下文窗口大小
CONTEXT_COMPACT_THRESHOLD=0.30 # 达到该比例注入压缩提醒；0=关闭
CONTEXT_COMPACT_REPEAT_STEP=0.10 # 未压缩时再涨这么多才重复提醒
CONTEXT_AUTO_COMPRESS=true      # 硬水位自动压缩开关
CONTEXT_HARD_PERCENT=0.50       # 硬水位比例（0..1）
CONTEXT_KEEP_MESSAGES=8         # 压缩后保留的最近消息单元数
CONTEXT_KEEP_TOOL_CHARS=4000    # 保留的最近工具结果单条字符上限
CONTEXT_KEEP_TOOL_TAIL_CHARS=800 # 截断工具结果时保尾字符数（保住报错/结论）
CONTEXT_PRUNE_TOOL_ON_HARD=true # 硬水位先确定性裁剪超长工具结果
CONTEXT_LOCAL_COMPRESS_MAX_RETRIES=1 # 本地兜底压缩最多次数（0=不限制）
TODO_INJECT_MAX_ITEMS=20        # todo 注入块最多条目数
TODO_INJECT_MAX_CHARS=2000      # todo 注入块字符预算
SUMMARY_PAGE_CHARS=4000         # 摘要分页默认每页字符数

OUTPUT_TRIM_ENABLED=true   # 命令输出是否经修剪服务压缩
OUTPUT_TRIM_HOST=          # 修剪服务地址（留空则跳过）；如 192.168.30.181
OUTPUT_TRIM_PORT=          # 修剪服务端口；如 8787
OUTPUT_TRIM_MODE=auto      # auto（激进有损）/ chain（固定链）
OUTPUT_TRIM_FORMAT=term    # term / json / web / matches / lockfile / auto
OUTPUT_TRIM_TIMEOUT=10     # 单次请求超时（秒）
OUTPUT_TRIM_MAX_CHARS=6000 # 交给服务的字符预算（服务端按它裁，保住报错行）
OUTPUT_TRIM_RETRY_SECONDS=60  # 失败后熔断秒数

BALANCE_URL=               # 余额接口基址（留空=用 Key 查官方 /user/balance）
                           # 配了则查 {BALANCE_URL}/api/balance，无需 Key
```

其余项（API Key、模型、OpenViking、MySQL、工具轮数等）见 `.env.example`。

## 自更新（`-u`）

`go-shell -u`：查最新 Release → 挑本平台资产（linux amd64/arm64/armv7、windows amd64）→
下载并用 `checksums.txt` 校验 sha256 → 解压 → 原地替换当前二进制。

- Release 源默认 GitHub latest；内网把 `UPDATE_API` 指到 Gitea：
  `http://192.168.30.181:3000/api/v1/repos/hollow/go-shell/releases?limit=1`
  （GitHub 的单对象与 Gitea 的数组两种返回都认）
- 目标主机是私网/环回时自动绕过 `HTTP_PROXY`——本机常驻代理时，Gitea 请求会被塞进代理而失败
- 替换：Windows 不能覆盖运行中的 exe，先把旧文件改名 `.old` 再换新；
  Linux 直接 rename（运行中的进程继续用旧 inode），systemd 部署要
  `systemctl restart go-shell` 才生效
- 二进制目录无写权限时报错并提示用 sudo

## 远程客户端（`-h`）

```bash
# 配置里写好别名（访问码 = 对端 API_ACCESS_KEY）
REMOTE_HOSTS=nuc5=192.168.30.181:8018:1a2b3c4d,aml=192.168.30.131:8018

go-shell -h nuc5 "查看磁盘占用"      # -h +nuc5 等价
go-shell -h nuc5 -n "新话题"
go-shell -h nuc5 -s                  # 列远端会话；-s <id> 继续
go-shell -h nuc5 -S                  # 远端 skill 列表；-I / -D 同样发到远端
go-shell -h 192.168.30.181:8018 "…"  # 不配别名，直接写地址（沿用 REMOTE_PORT/KEY）
```

客户端只做「发请求 + 渲染」：不读写本地数据库、不需要 `DEEPSEEK_API_KEY`，会话与数据都在远端。
`-k/-m` 在远程模式下会被忽略（不改远端配置）。连不上或验证码不对时，报错会直接指明是地址、
端口还是 `API_ACCESS_KEY`。

## HTTP API

`API_ACCESS_KEY` 生效时，除 `/health` 外都要带 `Authorization: Bearer <code>`。

| 接口 | 说明 |
|---|---|
| `GET /health` | 健康检查，免鉴权 |
| `POST /chat` | 同步对话，`{"question":"...","new":false}`（内部提交任务，返回含 `task_id`） |
| `POST /chat/stream` | SSE 流式对话；请求体带 `task_id` 续传既有任务 |
| `GET /chat/stream?task_id=...` | SSE 续传既有任务（支持 `Last-Event-ID` 请求头 / `last_event_id` 参数） |
| `GET /tasks` | 任务列表（`{status, tasks:[...]}`） |
| `GET /tasks/<id>` | 单个任务信息；不存在 404 |
| `POST /tasks/<id>/cancel` | 取消任务（queued/running），返回任务信息 + `cancelled` |
| `POST /interject` | 中途插话（可用 `turn_id` / `task_id` / `session` 定位轮次） |
| `GET /interject/status` | `{access_required, grace, turn_id, task_id, session}`，判断能否插话 |
| `GET/POST /sessions/{id}/todo`（及 `/todos`） | 列出 / 新增 todo；`/threads/{thread_id}/...` 同样支持 |
| `PATCH/PUT/DELETE /sessions/{id}/todo/{item_id}` | 更新 / 删除 todo；`item_id` 支持 `#N`、`N` 或 uid |
| `GET/PUT/POST/PATCH /sessions/{id}/summary`（及 `/summaries`） | 查看 / 保存摘要版本（`base_version` 乐观锁） |
| `GET /sessions/{id}/summary/{version}` | 查看指定摘要版本；`/threads/{thread_id}/...` 同上 |

`/chat/stream` 事件：`start/done/error/content/reasoning/tool_call/tool_result/usage/
question/db/session/memory/tool_round/continuing/warning/search/log/turn/interject/todo_changed/summary_changed`，
`: heartbeat` 为保活注释。每条 SSE 事件带 `id: <n>` 与 `task_id` 字段，可凭游标断线续传；
`turn` 给出本轮 id，插话时用它指定目标轮次。

## 中途插话

一轮还在跑时改主意，不必杀进程重来：把话递进本轮，等它走到**工具边界**（一批工具结果刚回来、
下次请求未发出）时作为 `user` 消息进上下文，模型下一步就能改道。插话按新任务处理，工具预算重算。

| 返回 | 含义 | 客户端 |
|---|---|---|
| `{"status":"injected","turn_id":"t7"}` | 已进上下文并落库 | 别重发，继续看这条流 |
| `{"status":"timeout"}` | 没等到工具边界 | 按新消息重发 |
| `{"status":"expired"}` | 本轮已结束 | 按新消息重发 |
| `{"status":"idle"}`（409） | 当前没有在跑的轮次 | 直接发新消息 |

落点只能是整批工具结果之后：夹在两批并行 `function_call_output` 中间会留下没有 output 的
孤立 `function_call`，两种协议都 400 且已写进历史，之后每轮重放都会再错。

## 实现要点

- 引擎与 HTTP 服务同进程，事件经 channel 直达 SSE
- 插话用轮次注册表 + 队列，不依赖阻塞式的 stdin 管道；回执只在落库之后发出
- 客户端模式把 SSE 的 `type` 还原成事件层 `t`，直接复用终端渲染，不另写一套输出
- 终端渲染为简化版（无 rich 面板）

## 目录

`main.go` 入口 · `internal/{chat,llm,tools,trim,events,server,client,db,config,billing,interject,recall,envelope}`
