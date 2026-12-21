// Package tools：原生 function 工具 + 工具调用分发器（对应 core/tools/__init__.py + system_tools.py）
package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"

	"go-shell/internal/config"
	"go-shell/internal/envelope"
	"go-shell/internal/events"
	"go-shell/internal/toolcall"
	"go-shell/internal/trim"
)

var skillRe = regexp.MustCompile(`(?i)^#\s*skill\s*:\s*(\S+)\s*$`)

// ToolsSchema 返回工具定义列表（schema 保持静态，与 Python 版对齐）。
func ToolsSchema() []map[string]any {
	tools := []map[string]any{
		{"type": "function", "function": map[string]any{
			"name":        "get_system_info",
			"description": "获取当前操作系统的详细信息，包括系统类型、版本、架构等。适用于了解运行环境。",
			"parameters":  map[string]any{"type": "object", "properties": map[string]any{}, "required": []any{}},
		}},
		{"type": "function", "function": map[string]any{
			"name": "ask_user",
			"description": "需要用户决定或补充信息时调用，返回用户的选择。" +
				"单问题用 question+options，多问题用 questions 数组；选项的 next 可挂分支追问。",
			"parameters": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"questions": map[string]any{
						"type":        "array",
						"description": "问题数组（1~12 项，按顺序提问），与 question/options 二选一",
						"items": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"question": map[string]any{"type": "string", "description": "问题文本"},
								"header":   map[string]any{"type": "string", "description": "可选短标签"},
								"options":  askOptionsSchema(),
								"default":  map[string]any{"type": "integer", "description": "默认项序号"},
							},
							"required": []any{"options"},
						},
					},
					"question": map[string]any{"type": "string", "description": "单个问题的问题文本（与 options 搭配使用）"},
					"options":  askOptionsSchema(),
					"default":  map[string]any{"type": "integer", "description": "单问题默认项序号"},
					"answers": map[string]any{
						"type":        "array",
						"description": "直接答案数组（按提问顺序填序号/选项原文/自定义文本；分支未触发则跳过）",
						"items":       map[string]any{"type": "string"},
					},
					"answer": map[string]any{"type": "string", "description": "单问题直接答案（序号/选项原文/自定义文本）"},
				},
				"required": []any{},
			},
		}},
		{"type": "function", "function": map[string]any{
			"name":        "execute_system_command",
			"description": "执行系统命令（Linux/macOS bash 或 Windows PowerShell/CMD，按当前系统语法）。",
			"parameters": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"command": map[string]any{
						"type":        "string",
						"description": "要执行的命令，如 'ls -la' / 'dir'",
					},
				},
				"required": []any{"command"},
			},
		}},
		{"type": "function", "function": map[string]any{
			"name":        "skill",
			"description": "技能入口（skill/ 目录自动注册）：all=true 列出全部；仅传 skill 查看用法；skill+arguments 执行。",
			"parameters": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"all":       map[string]any{"type": "boolean", "description": "true 时列出全部 skill"},
					"skill":     map[string]any{"type": "string", "description": "skill 名称（列表见会话上下文或 all=true）"},
					"arguments": map[string]any{"type": "object", "description": "执行参数对象；不传则返回用法"},
				},
				"required": []any{},
			},
		}},
		{"type": "function", "function": map[string]any{
			"name":        "skill_hub",
			"description": "远程技能仓库（GitHub/Gitea）：list 列出可装技能；install/remove 按 name 安装/卸载。安装即信任并在进程内执行其代码。",
			"parameters": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"action": map[string]any{"type": "string", "description": "操作，默认 list"},
					"name":   map[string]any{"type": "string", "description": "技能名（install/remove 必填）"},
				},
				"required": []any{},
			},
		}},
		{"type": "function", "function": map[string]any{
			"name": "compress_context",
			"description": "上下文压缩（交接文档）：上下文过长或把工作交给后续时调用。" +
				"摘要需包含已完成工作与关键决策、关键结论/文件路径/约束与用户偏好、" +
				"未完成或下一步（只指向最新 <todo version=N>，不要复制待办正文）、" +
				"关键数据/示例/引用；若已有旧 <history> 摘要，应合并仍为真的事实，不要丢弃。" +
				"保存摘要新版本并请求压缩当前上下文；" +
				"下一轮（无论是否 -n）自动新开会话并注入 <history>。" +
				"待办留在 todo，不要复制进摘要；content 与 path 至少提供一个。",
			"parameters": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"content": map[string]any{"type": "string", "description": "摘要正文（Markdown）：背景、已完成工作与关键决策、关键结论/文件路径/约束与用户偏好、未完成或下一步（只指向最新 <todo version=N>，不要复制待办正文）、关键数据/示例/引用；已有旧 <history> 摘要时合并仍为真的事实"},
					"path":    map[string]any{"type": "string", "description": "可选：本地文本文件，内容一并写入摘要"},
				},
				"required": []any{},
			},
		}},
		{"type": "function", "function": map[string]any{
			"name": "work_state",
			"description": "工作状态：todo 是线程待办（未完成项跨会话继承），摘要记录已完成工作与背景。" +
				"action：todo_list 查看；todo_add 增待办；todo_update 改内容/状态（需 base_version）；" +
				"summary_get 查看摘要/版本（可分页）；summary_edit 局部替换或追加生成新版本" +
				"（需 base_version；不传 old_text 则追加 new_text）。" +
				"改摘要不压缩上下文，需要交接压缩用 compress_context。" +
				"<todo version=N> 是当时快照，以版本号最大的最新块为准。",
			"parameters": map[string]any{
				"type":     "object",
				"required": []any{"action"},
				"properties": map[string]any{
					"action": map[string]any{
						"type":        "string",
						"enum":        []any{"todo_list", "todo_add", "todo_update", "summary_get", "summary_edit"},
						"description": "要执行的动作",
					},
					"base_version": map[string]any{
						"type":        "integer",
						"description": "期望版本（修改时必填）；summary_get 时为要查看的版本",
					},
					"items": map[string]any{
						"type":        "array",
						"description": "todo_add: [{content}]；todo_update: [{id, content?, status?}]",
						"items": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"id":      map[string]any{"type": "string", "description": "短编号（如 3/#3）"},
								"content": map[string]any{"type": "string", "description": "待办内容"},
								"status": map[string]any{
									"type":        "string",
									"enum":        []any{"pending", "in_progress", "done", "cancelled"},
									"description": "待办状态",
								},
							},
						},
					},
					"id": map[string]any{"type": "string", "description": "单个 todo 短编号（如 3/#3）"},
					"status": map[string]any{
						"type":        "string",
						"enum":        []any{"pending", "in_progress", "done", "cancelled"},
						"description": "todo 状态",
					},
					"old_text":  map[string]any{"type": "string", "description": "summary_edit 要替换的旧片段（须唯一匹配）"},
					"new_text":  map[string]any{"type": "string", "description": "替换后的文本；无 old_text 时追加到末尾"},
					"offset":    map[string]any{"type": "integer", "description": "summary_get 起始偏移（字符）"},
					"max_chars": map[string]any{"type": "integer", "description": "单页最大字符数"},
				},
			},
		}},
	}
	if config.WebSearch {
		tools = append(tools, map[string]any{"type": "web_search"})
	}
	return tools
}

// ---------- 原生工具实现 ----------

// askOptionsSchema ask_user 的选项 schema（字符串或 {label,value,description,next}）。
func askOptionsSchema() map[string]any {
	return map[string]any{
		"type":        "array",
		"description": "选项数组（1~20 项）；元素为字符串或 {label, value?, description?, next?}",
		"items": map[string]any{
			"anyOf": []any{
				map[string]any{"type": "string"},
				map[string]any{
					"type": "object",
					"properties": map[string]any{
						"label":       map[string]any{"type": "string", "description": "显示文本"},
						"value":       map[string]any{"type": "string", "description": "返回值（与 label 不同时）"},
						"description": map[string]any{"type": "string", "description": "补充说明"},
						"next": map[string]any{
							"type":        "array",
							"description": "选中后追问的问题数组（同 questions 元素，最多 4 层）",
							"items":       map[string]any{"type": "object"},
						},
					},
					"required": []any{"label"},
				},
			},
		},
	}
}

// GetSystemInfo 获取系统信息
func GetSystemInfo() map[string]any {
	info := map[string]any{
		"os":             runtime.GOOS,
		"os_release":     "",
		"machine":        runtime.GOARCH,
		"processor":      "",
		"go_version":     runtime.Version(),
		"python_version": "",
	}
	if runtime.GOOS == "windows" {
		info["os"] = "Windows"
	} else {
		info["os"] = strings.Title(runtime.GOOS) //nolint:staticcheck
		if b, err := os.ReadFile("/etc/os-release"); err == nil {
			for _, line := range strings.Split(string(b), "\n") {
				if strings.HasPrefix(line, "PRETTY_NAME=") {
					info["os_release"] = strings.Trim(strings.TrimPrefix(line, "PRETTY_NAME="), `"`)
					break
				}
			}
		}
	}
	if runtime.GOOS == "linux" {
		if b, err := os.ReadFile("/proc/cpuinfo"); err == nil {
			for _, line := range strings.Split(string(b), "\n") {
				if strings.HasPrefix(line, "model name") {
					if i := strings.Index(line, ":"); i >= 0 {
						info["processor"] = strings.TrimSpace(line[i+1:])
					}
					break
				}
			}
		}
	}
	return info
}

// ExecuteSystemCommand 执行系统命令并返回结果（信封 JSON 字符串）
func ExecuteSystemCommand(command string) string {
	var cmdArgs []string
	if runtime.GOOS == "windows" {
		if _, err := exec.LookPath("powershell.exe"); err == nil {
			cmdArgs = []string{"powershell.exe", "-Command", command}
		} else {
			cmdArgs = []string{"cmd.exe", "/c", command}
		}
	} else {
		if _, err := exec.LookPath("bash"); err == nil {
			cmdArgs = []string{"/bin/bash", "-c", command}
		} else {
			cmdArgs = []string{"/bin/sh", "-c", command}
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3600*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, cmdArgs[0], cmdArgs[1:]...)
	cmd.Stdout = &syncBuffer{}
	cmd.Stderr = &syncBuffer{}
	setProcGroup(cmd)
	if err := cmd.Start(); err != nil {
		return envelope.Error("执行失败 - "+err.Error(), "internal")
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	var waitErr error
	select {
	case waitErr = <-done:
	case <-ctx.Done():
		// 超时：杀整棵进程树
		killTree(cmd.Process)
		<-done
		return envelope.Error("命令执行超时（1小时）", "timeout")
	}

	// toUTF8：中文 Windows 上 cmd/PowerShell 输出的是 GBK 字节，直接当 UTF-8
	// 用会变成乱码（终端显示与模型上下文同时被毁）
	stdout := normalizeCRLF(toUTF8(cmd.Stdout.(*syncBuffer).String()))
	stderr := normalizeCRLF(toUTF8(cmd.Stderr.(*syncBuffer).String()))
	returnCode := 0
	if waitErr != nil {
		if ee, ok := waitErr.(*exec.ExitError); ok {
			returnCode = ee.ExitCode()
			if returnCode < 0 {
				returnCode = 1
			}
		} else {
			returnCode = 1
		}
	}
	output := strings.TrimSpace(stdout)
	if output == "" {
		output = strings.TrimSpace(stderr)
	}
	if output == "" {
		output = "命令执行成功（无输出）"
	}

	// 先过输出修剪服务，再按字符上限截断；服务异常时保留原始输出
	var trimInfo map[string]any
	if stdout != "" || stderr != "" {
		if trimmed, stats, ok := safeTrim(output); ok {
			output, trimInfo = trimmed, stats
		}
	}

	truncated := false
	limited := []rune(output)
	if len(limited) > maxOutputChars {
		output = string(limited[:maxOutputChars]) + fmt.Sprintf("\n... (输出被截断，原长度 %d 字符)", len(limited))
		truncated = true
	}
	result := map[string]any{
		"output": output, "exit_code": returnCode, "truncated": truncated,
	}
	if trimInfo != nil {
		result["trim"] = trimInfo
	}
	return envelope.Ok(result)
}

// maxOutputChars 回给模型的输出上限（按字符计，与 shell-tool 的 len(str) 一致）。
// 按字节截会把中文输出砍到三分之一，还可能切在 UTF-8 半个字符上。
//
// 兜底用：正常路径由修剪服务按 OUTPUT_TRIM_MAX_CHARS 裁到预算内（并保住报错行），
// 这里只在服务不可用 / 跳过修剪时才生效。
const maxOutputChars = 6000

// safeTrim 调修剪服务，任何 panic 都当作"没修剪"——修剪是锦上添花，
// 绝不能因为它让一条正常执行完的命令变成失败。
func safeTrim(text string) (trimmed string, stats map[string]any, ok bool) {
	defer func() {
		if r := recover(); r != nil {
			trimmed, stats, ok = "", nil, false
		}
	}()
	return trim.Apply(text)
}

// normalizeCRLF 规范化子进程输出的换行符：\r\n → \n，孤立 \r → \n。
// Windows 下 powershell/where.exe 等输出 CRLF；若 \r 残留进信封，终端渲染时
// 每行末尾的 \r 会把光标拉回列 0，随后的填充空格从行首覆盖，把内容左半截
// 盖没、边框字符顶到行中间（表现为路径缺左边、散落竖线）。孤立 \r（进度条
// 刷新）按换行处理，避免更新内容挤成一行。
func normalizeCRLF(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	return strings.ReplaceAll(s, "\r", "\n")
}

// syncBuffer 并发安全字节缓冲
type syncBuffer struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// ---------- 工具分发 ----------

// ParseToolArguments 解析工具调用参数 JSON，对 LLM 常见输出瑕疵容错
func ParseToolArguments(raw any) (map[string]any, string) {
	switch v := raw.(type) {
	case map[string]any:
		return v, ""
	case string:
		text := strings.TrimSpace(v)
		if text == "" {
			text = "{}"
		}
		var out map[string]any
		if json.Unmarshal([]byte(text), &out) == nil {
			return out, ""
		}
		// 去除尾随逗号
		trailing := regexp.MustCompile(`,(\s*[}\]])`)
		cleaned := trailing.ReplaceAllString(text, "$1")
		if json.Unmarshal([]byte(cleaned), &out) == nil {
			return out, ""
		}
		// 补全未闭合括号
		opens := strings.Count(cleaned, "{") + strings.Count(cleaned, "[")
		closes := strings.Count(cleaned, "}") + strings.Count(cleaned, "]")
		if opens > closes {
			if json.Unmarshal([]byte(cleaned+strings.Repeat("}", opens-closes)), &out) == nil {
				return out, ""
			}
		}
		return nil, fmt.Sprintf("参数不是合法 JSON（已尝试容错修复仍失败）: %.200s", v)
	}
	return map[string]any{}, ""
}

// ProcessToolCalls 并发执行工具调用，返回 tool 结果消息列表
func ProcessToolCalls(ctx context.Context, sink events.Sink, toolCalls []map[string]any) []map[string]any {
	if len(toolCalls) == 0 {
		return nil
	}
	results := make([]map[string]any, len(toolCalls))
	var wg sync.WaitGroup
	for i, tc := range toolCalls {
		wg.Add(1)
		go func(i int, tc map[string]any) {
			defer wg.Done()
			results[i] = executeSingleTool(ctx, sink, tc)
		}(i, tc)
	}
	wg.Wait()
	return results
}

func executeSingleTool(ctx context.Context, sink events.Sink, tc map[string]any) map[string]any {
	functionName := toolcall.Name(tc)
	rawArgs := toolcall.Arguments(tc)
	callID := toolcall.ID(tc)

	arguments, errStr := ParseToolArguments(toolcall.RawArguments(tc))
	if errStr != "" {
		events.ToolCall(sink, functionName, nil, rawArgs, callID, errStr)
		return map[string]any{
			"role": "tool", "tool_call_id": callID,
			"content": fmt.Sprintf("Error: 工具 %s 参数不是合法 JSON，无法执行 - %s", functionName, errStr),
		}
	}
	events.ToolCall(sink, functionName, arguments, "", callID, "")

	resultStr := runTool(ctx, sink, functionName, arguments)
	events.ToolResult(sink, functionName, callID, resultStr, false, strings.HasPrefix(resultStr, "{\"status\": \"error") || strings.Contains(resultStr[:min(len(resultStr), 20)], "error"))
	return map[string]any{"role": "tool", "tool_call_id": callID, "content": resultStr}
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func stringOf(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

// orDefault 空串兜底
func orDefault(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

func runTool(ctx context.Context, sink events.Sink, name string, args map[string]any) string {
	switch name {
	case "get_system_info":
		return envelope.Ok(GetSystemInfo())
	case "ask_user":
		return AskUser(args)
	case "compress_context":
		return CompressContextWithSink(sink, stringOf(args["content"]), stringOf(args["path"]), SessionIDFromContext(ctx))
	case "work_state":
		return WorkStateWithSink(sink, args, SessionIDFromContext(ctx))
	case "execute_system_command":
		return ExecuteSystemCommand(stringOf(args["command"]))
	case "skill":
		all := false
		if b, ok := args["all"].(bool); ok {
			all = b
		}
		skillName := stringOf(args["skill"])
		arguments, hasArgs := args["arguments"]
		return SkillTool(all, skillName, arguments, hasArgs, ctx)
	case "skill_hub":
		return SkillHub(stringOf(args["action"]), stringOf(args["name"]))
	default:
		return fmt.Sprintf("Error: 未知工具 %s", name)
	}
}
