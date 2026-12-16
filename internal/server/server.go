// Package server：HTTP API（对应 server/api.py，单进程直跑引擎，不再 fork 子进程）
//
//	POST /chat          同步对话
//	POST /chat/stream   SSE 流式对话
//	POST /interject     中途插话（一句话递进正在跑的那一轮）
//	GET  /interject/status 当前轮次与等待上限
//	GET  /health        健康检查（不受访问验证码限制）
//
// 访问验证码：.env 的 API_ACCESS_KEY（至少 8 位）。配了则除 /health 外都要带对，
// 只认请求头 Authorization: Bearer <code>（不用 query，验证码不该出现在地址栏/日志里）。
// 启动：go-shell server；监听地址取 .env 的 SERVER_HOST（127.0.0.1 / 0.0.0.0）与 SERVER_PORT。
package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"go-shell/internal/chat"
	"go-shell/internal/config"
	"go-shell/internal/events"
	"go-shell/internal/interject"
	"go-shell/internal/tools"
)

// sseEvent 构造 SSE 事件块
func sseEvent(eventType string, fields map[string]any) string {
	payload := map[string]any{"type": eventType}
	for k, v := range fields {
		payload[k] = v
	}
	b, _ := json.Marshal(payload)
	return "data: " + string(b) + "\n\n"
}

// decodeBody 读取 JSON 请求体
func decodeBody(r *http.Request) (map[string]any, error) {
	var data map[string]any
	if err := json.NewDecoder(r.Body).Decode(&data); err != nil || data == nil {
		return nil, fmt.Errorf("请提供 question 参数")
	}
	return data, nil
}

// parseRequestData 从已解析的请求体构造 Options
func parseRequestData(data map[string]any) (*chat.Options, error) {
	opts := &chat.Options{}
	if v, ok := data["new"].(bool); ok {
		opts.New = v
	}
	if v, ok := data["key"].(string); ok && v != "" {
		opts.APIKey = v
	}
	if v, ok := data["model"].(string); ok && v != "" {
		opts.Model = v
	}
	if v, ok := data["question"].(string); ok {
		opts.Question = strings.TrimSpace(v)
	}
	// args 列表只允许数据面参数（-n / -s / -m），不能把 HTTP 层变成任意 CLI 入口：
	// -u / -I / -D / -U / -S / -k 一律 400，否则拿到端口就能装/删/改技能、改 Key。
	if rawArgs, ok := data["args"].([]any); ok {
		argv, err := sanitizeRequestArgs(rawArgs)
		if err != nil {
			return nil, err
		}
		if len(argv) > 0 {
			parsed, errMsg := chat.ParseArgs(argv)
			if errMsg != "" {
				return nil, fmt.Errorf("%s", errMsg)
			}
			if !opts.New {
				opts.New = parsed.New
			}
			if opts.APIKey == "" {
				opts.APIKey = parsed.APIKey
			}
			if opts.Model == "" {
				opts.Model = parsed.Model
			}
			if opts.SessionID == "" {
				opts.SessionID = parsed.SessionID
			}
			opts.ListSessions = opts.ListSessions || parsed.ListSessions
			opts.ShowSkills = opts.ShowSkills || parsed.ShowSkills
			if opts.HubAction == "" {
				opts.HubAction = parsed.HubAction
				opts.HubNames = parsed.HubNames
			}
			if opts.Question == "" {
				opts.Question = parsed.Question
			}
		}
	}
	if tips, ok := data["tips"].(string); ok && tips != "" {
		chat.ApplyRequestEnv(tips, "")
	}
	if openid, ok := data["openid"].(string); ok && openid != "" {
		chat.ApplyRequestEnv("", openid)
	}
	return opts, nil
}

// parseRequest 解析请求体为 Options
func parseRequest(r *http.Request) (*chat.Options, error) {
	data, err := decodeBody(r)
	if err != nil {
		return nil, err
	}
	return parseRequestData(data)
}

// bodyString 取请求体里的字符串字段（去空白；非字符串视为空）
func bodyString(v any) string {
	if s, ok := v.(string); ok {
		return strings.TrimSpace(s)
	}
	return ""
}

// sanitizeRequestArgs 校验 HTTP 请求透传的 CLI 参数白名单。
func sanitizeRequestArgs(raw []any) ([]string, error) {
	allowed := map[string]int{"-n": 0, "-s": 1, "-m": 1}
	out := make([]string, 0, len(raw))
	for i := 0; i < len(raw); i++ {
		flag, ok := raw[i].(string)
		if !ok {
			return nil, fmt.Errorf("args 必须是字符串数组")
		}
		n, ok := allowed[flag]
		if !ok {
			return nil, fmt.Errorf("args 含不允许的参数：%q", flag)
		}
		out = append(out, flag)
		if n == 0 {
			continue
		}
		if i+n >= len(raw) {
			return nil, fmt.Errorf("参数 %s 缺少取值", flag)
		}
		value, ok := raw[i+1].(string)
		if !ok || strings.TrimSpace(value) == "" || strings.HasPrefix(strings.TrimSpace(value), "-") {
			return nil, fmt.Errorf("参数 %s 的取值非法", flag)
		}
		out = append(out, strings.TrimSpace(value))
		i += n
	}
	return out, nil
}

func validateQuestion(opts *chat.Options) string {
	if opts.Question == "" && !opts.New && opts.SessionID == "" &&
		!opts.ListSessions && !opts.ShowSkills && opts.HubAction == "" {
		return "question 不能为空"
	}
	return ""
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(payload)
}

func badRequest(w http.ResponseWriter, msg string) {
	writeJSON(w, 400, map[string]any{"status": "error", "error": msg, "code": "bad_request"})
}

// runAction 处理非对话动作（列会话/skill/hub），返回输出文本
func runAction(opts *chat.Options) (string, bool) {
	switch {
	case opts.ShowSkills:
		return chat.SkillsText(), true
	case opts.HubAction != "":
		text, code := chat.HubText(opts.HubAction, opts.HubNames)
		return text, code == 0
	case opts.ListSessions:
		return chat.ListSessionsText(), true
	}
	return "", false
}

// writeQueueFull 任务队列已满（并发 worker 都在忙且排队达到上限）
func writeQueueFull(w http.ResponseWriter) {
	writeJSON(w, 429, map[string]any{
		"status": "error", "error": "任务队列已满，请稍后重试", "code": "task_queue_full",
	})
}

func writeTaskNotFound(w http.ResponseWriter) {
	writeJSON(w, 404, map[string]any{
		"status": "error", "error": "任务不存在", "code": "not_found",
	})
}

// handlerChat POST /chat：同步对话（复用 TaskManager 提交任务并等待终态）
func handlerChat(w http.ResponseWriter, r *http.Request) {
	data, err := decodeBody(r)
	if err != nil {
		badRequest(w, err.Error())
		return
	}
	opts, err := parseRequestData(data)
	if err != nil {
		badRequest(w, err.Error())
		return
	}
	if msg := validateQuestion(opts); msg != "" {
		badRequest(w, msg)
		return
	}

	// 非对话动作：执行后直接返回文本
	if opts.Question == "" && (opts.ShowSkills || opts.HubAction != "" || opts.ListSessions || opts.New) {
		if opts.New && opts.HubAction == "" && !opts.ShowSkills && !opts.ListSessions {
			// 只开新会话不对话
			if err := chat.EnsureDB(nil); err != nil {
				writeJSON(w, 500, map[string]any{"status": "error", "error": err.Error(), "code": "internal"})
				return
			}
			_, _, errMsg := chat.ResolveSession(opts)
			if errMsg != "" {
				writeJSON(w, 400, map[string]any{"status": "error", "error": errMsg, "code": "bad_request"})
				return
			}
			writeJSON(w, 200, map[string]any{"status": "ok", "result": map[string]any{
				"question": "", "reply": "", "error": nil,
			}})
			return
		}
		text, ok := runAction(opts)
		status := 200
		if !ok {
			status = 500
		}
		writeJSON(w, status, map[string]any{"status": "ok", "result": map[string]any{
			"question": "", "reply": text, "error": nil,
		}})
		return
	}

	task, err := taskManager.submit(data, opts, opts.Question, true)
	if err != nil {
		writeQueueFull(w)
		return
	}
	if !task.waitTerminal(chatSyncTimeout()) {
		taskManager.cancel(task.id)
		writeJSON(w, 504, map[string]any{
			"status": "error", "error": "请求超时", "code": "timeout",
		})
		return
	}
	status, reply, errText, taskID := task.chatResult()
	var taskErr any
	if (status == statusError || status == statusCancelled) && errText != "" {
		taskErr = errText
	}
	writeJSON(w, 200, map[string]any{"status": "ok", "result": map[string]any{
		"question": opts.Question, "reply": reply, "error": taskErr, "task_id": taskID,
	}})
}

// handlerStream POST/GET /chat/stream：SSE 流式对话（支持 task_id 续传）
func handlerStream(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		taskID := strings.TrimSpace(r.URL.Query().Get("task_id"))
		if taskID == "" {
			badRequest(w, "缺少 task_id")
			return
		}
		task := taskManager.getTask(taskID, false)
		if task == nil {
			writeTaskNotFound(w)
			return
		}
		taskManager.serveSSE(w, r, task, parseLastEventID(r, nil))
		return
	}
	if r.Method != http.MethodPost {
		writeJSON(w, 405, map[string]any{"status": "error", "error": "只支持 GET/POST", "code": "method_not_allowed"})
		return
	}

	data, err := decodeBody(r)
	if err != nil {
		badRequest(w, err.Error())
		return
	}
	if resumeID := bodyString(data["task_id"]); resumeID != "" {
		task := taskManager.getTask(resumeID, false)
		if task == nil {
			writeTaskNotFound(w)
			return
		}
		taskManager.serveSSE(w, r, task, parseLastEventID(r, data))
		return
	}

	opts, err := parseRequestData(data)
	if err != nil {
		badRequest(w, err.Error())
		return
	}
	if msg := validateQuestion(opts); msg != "" {
		badRequest(w, msg)
		return
	}

	// 非对话动作：一次性输出文本为 log 事件后 done
	if opts.Question == "" && (opts.ShowSkills || opts.HubAction != "" || opts.ListSessions || opts.New) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			writeJSON(w, 500, map[string]any{"status": "error", "error": "streaming unsupported", "code": "internal"})
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("X-Accel-Buffering", "no")
		w.Header().Set("Connection", "keep-alive")

		fmt.Fprint(w, sseEvent("start", nil))
		flusher.Flush()

		text, ok := runAction(opts)
		if opts.New && opts.HubAction == "" && !opts.ShowSkills && !opts.ListSessions {
			// 只开新会话不对话（远程客户端 -h 别名 -n 走这里）
			if err := chat.EnsureDB(nil); err != nil {
				fmt.Fprint(w, sseEvent("error", map[string]any{"error": err.Error(), "code": "internal"}))
				flusher.Flush()
				return
			}
			sessionID, _, errMsg := chat.ResolveSession(opts)
			if errMsg != "" {
				fmt.Fprint(w, sseEvent("error", map[string]any{"error": errMsg, "code": "bad_request"}))
				flusher.Flush()
				return
			}
			text, ok = fmt.Sprintf("已开启新会话：%s\n", sessionID), true
		}
		if !ok {
			fmt.Fprint(w, sseEvent("error", map[string]any{"error": text, "code": "process_error"}))
		} else {
			fmt.Fprint(w, sseEvent("log", map[string]any{"text": text}))
			fmt.Fprint(w, sseEvent("done", nil))
		}
		flusher.Flush()
		return
	}

	task, err := taskManager.submit(data, opts, opts.Question, false)
	if err != nil {
		writeQueueFull(w)
		return
	}
	taskManager.serveSSE(w, r, task, 0)
}

// registerTaskRoutes 注册异步任务相关路由（/tasks、/tasks/{id}、/tasks/{id}/cancel）
func registerTaskRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/tasks", withAccess(handlerTasksList))
	mux.HandleFunc("/tasks/", withAccess(handlerTaskRoute))
}

// handlerTasksList GET /tasks：按提交顺序返回任务信息列表
func handlerTasksList(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, 405, map[string]any{"status": "error", "error": "只支持 GET", "code": "method_not_allowed"})
		return
	}
	writeJSON(w, 200, map[string]any{"status": "ok", "tasks": taskManager.listTasks()})
}

// handlerTaskRoute 处理 /tasks/{id}（GET）与 /tasks/{id}/cancel（POST）
func handlerTaskRoute(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/tasks/")
	if rest == "" {
		writeTaskNotFound(w)
		return
	}
	parts := strings.Split(rest, "/")
	if len(parts) == 1 {
		if r.Method != http.MethodGet {
			writeJSON(w, 405, map[string]any{"status": "error", "error": "只支持 GET", "code": "method_not_allowed"})
			return
		}
		task := taskManager.getTask(parts[0], true)
		if task == nil {
			writeTaskNotFound(w)
			return
		}
		writeJSON(w, 200, task.info())
		return
	}
	if len(parts) == 2 && parts[1] == "cancel" {
		if r.Method != http.MethodPost {
			writeJSON(w, 405, map[string]any{"status": "error", "error": "只支持 POST", "code": "method_not_allowed"})
			return
		}
		task := taskManager.cancel(parts[0])
		if task == nil {
			writeTaskNotFound(w)
			return
		}
		info := task.info()
		cancelRequested, status := task.cancelState()
		info["cancelled"] = cancelRequested || status == statusCancelled
		writeJSON(w, 200, info)
		return
	}
	writeTaskNotFound(w)
}

// requestKey 取客户端带来的访问验证码：只认 Authorization: Bearer <code>。
//
// 不接受 ?key= —— query 会进服务端访问日志、浏览器历史、Referer 和代理记录，
// 验证码不该出现在这些地方。也不再用自定义头，标准 Bearer 一种就够。
func requestKey(r *http.Request) string {
	const prefix = "bearer "
	v := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(v) <= len(prefix) || !strings.EqualFold(v[:len(prefix)], prefix) {
		return ""
	}
	return strings.TrimSpace(v[len(prefix):])
}

// withAccess 全局限流门：配了 API_ACCESS_KEY（至少 8 位）就必须带对，
// 否则一律 401。没配（或太短被忽略）则放行（仅本机/内网自用，启动日志会告警）。
func withAccess(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !config.AccessKeyEnabled() {
			next(w, r)
			return
		}
		given := requestKey(r)
		if given == "" {
			writeJSON(w, 401, map[string]any{
				"status": "error", "code": "access_code_required",
				"error": "缺少访问验证码（请求头 Authorization: Bearer <code>）",
			})
			return
		}
		if !config.CheckAccessKey(given) {
			writeJSON(w, 401, map[string]any{
				"status": "error", "code": "access_code_invalid",
				"error": "访问验证码不正确",
			})
			return
		}
		next(w, r)
	}
}

// handlerInterject POST /interject：把一句话递进正在跑的那一轮
//
// 访问校验由 withAccess 统一做（.env 的 API_ACCESS_KEY）。递进去的时机由引擎决定
// （工具边界），本接口最多等 INTERJECT_GRACE 秒拿结果：
//
//	{"status":"injected"} 已写进上下文，客户端不必再发新消息
//	{"status":"timeout"}  这一轮还没走到工具边界（多为卡在一条长命令上），请按新消息重发
//	{"status":"expired"}  这一轮已经结束，同上
//	{"status":"idle"}     当前没有正在跑的轮次，直接发新消息即可
func handlerInterject(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, 405, map[string]any{"status": "error", "error": "只支持 POST", "code": "method_not_allowed"})
		return
	}
	var body struct {
		ID      string  `json:"id"`
		Text    string  `json:"text"`
		TurnID  string  `json:"turn_id"`
		TaskID  string  `json:"task_id"`
		Session string  `json:"session"`
		Wait    float64 `json:"wait"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		badRequest(w, "请求体需为 JSON：{\"text\":\"...\"}")
		return
	}
	if strings.TrimSpace(body.Text) == "" {
		badRequest(w, "text 不能为空")
		return
	}

	item, turnID := interject.PushToTarget(body.TurnID, body.Session, body.TaskID, body.ID, body.Text)
	if item == nil {
		writeJSON(w, 409, map[string]any{
			"status": "idle", "code": "no_active_turn",
			"error": "当前没有正在运行的对话轮次，请直接发新消息",
		})
		return
	}

	grace := time.Duration(config.InterjectGrace) * time.Second
	if body.Wait > 0 {
		grace = time.Duration(body.Wait * float64(time.Second))
	}
	status := item.Wait(r.Context(), grace)
	writeJSON(w, 200, map[string]any{
		"status": status, "id": item.ID, "turn_id": turnID,
	})
}

// handlerInterjectStatus GET /interject/status：客户端用它决定要不要走插话这条路
func handlerInterjectStatus(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	turnID, taskID, session := "", "", ""
	if turn := interject.Pick(q.Get("turn_id"), q.Get("session"), q.Get("task_id")); turn != nil {
		turnID, taskID, session = turn.Info()
	}
	writeJSON(w, 200, map[string]any{
		"access_required": config.AccessKeyEnabled(),
		"grace":           config.InterjectGrace,
		"turn_id":         turnID,
		"task_id":         taskID,
		"session":         session,
	})
}
func handlerHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, 200, map[string]any{"status": "ok", "service": "shell-tool-api"})
}

func newMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/health", handlerHealth)
	mux.HandleFunc("/chat", withAccess(handlerChat))
	mux.HandleFunc("/chat/stream", withAccess(handlerStream))
	mux.HandleFunc("/interject", withAccess(handlerInterject))
	mux.HandleFunc("/interject/status", withAccess(handlerInterjectStatus))
	registerWorkRoutes(mux)
	registerTaskRoutes(mux)
	return mux
}

// Run 启动 HTTP 服务
func Run() error {
	tools.SetAPIMode(true)
	taskManager = newTaskManagerFromConfig()
	mux := newMux()

	if err := chat.EnsureDB(events.NewTerminal()); err != nil {
		return fmt.Errorf("数据库初始化失败：%v", err)
	}

	if (config.ServerTLSCert == "") != (config.ServerTLSKey == "") {
		return fmt.Errorf("SERVER_TLS_CERT 与 SERVER_TLS_KEY 必须同时配置（自签证书填 PEM 文件路径）")
	}
	scheme := "http"
	if config.ServerTLSCert != "" {
		scheme = "https"
	}
	addr := fmt.Sprintf("%s:%d", config.ServerHost, config.ServerPort)
	fmt.Printf("配置：%s\n数据：%s\n", config.EnvPath, config.DataDir)
	fmt.Printf("shell-tool API (go) 监听 %s://%s  （SERVER_HOST=%s SERVER_PORT=%d）\n",
		scheme, addr, config.ServerHost, config.ServerPort)
	if config.AccessKeyEnabled() {
		fmt.Printf("访问验证码：已开启（至少 %d 位；请求头 Authorization: Bearer <code>，/health 除外）\n",
			config.AccessKeyMinLen)
	} else if config.AccessKeyTooShort() {
		fmt.Printf("访问验证码：已忽略（API_ACCESS_KEY 只有 %d 位，至少要 %d 位才生效；当前 API 不校验）\n",
			utf8.RuneCountInString(config.AccessKey), config.AccessKeyMinLen)
	} else {
		fmt.Printf("访问验证码：未设置（API 不校验，能连上端口即可用；在 .env 设 API_ACCESS_KEY=至少 %d 位的随机串开启）\n",
			config.AccessKeyMinLen)
	}
	fmt.Printf("中途插话：POST /interject（等待上限 %ds）\n", config.InterjectGrace)
	srv := &http.Server{
		Addr:    addr,
		Handler: mux,
	}
	if config.ServerTLSCert != "" {
		fmt.Printf("TLS：证书 %s，私钥 %s\n", config.ServerTLSCert, config.ServerTLSKey)
		return srv.ListenAndServeTLS(config.ServerTLSCert, config.ServerTLSKey)
	}
	return srv.ListenAndServe()
}
