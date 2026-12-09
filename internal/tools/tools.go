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
			"description": "需要用户拍板或补充信息时调用：可一次提出多个问题，选项可挂分支追问，返回用户的选择。" +
				"单个问题用 question + options；多个问题用 questions 数组（按顺序提问）；" +
				"选项里的 next 是该选项被选中后继续追问的问题数组。",
			"parameters": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"questions": map[string]any{
						"type":        "array",
						"description": "问题数组，按顺序提问（1~12 个），每项 {question, header?, options, default?}；与 question/options 二选一",
						"items": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"question": map[string]any{"type": "string", "description": "要问用户的问题"},
								"header":   map[string]any{"type": "string", "description": "可选短标签，用于在结果里标识该问题"},
								"options":  askOptionsSchema(),
								"default":  map[string]any{"type": "integer", "description": "默认项序号（回车采用，可选）"},
							},
							"required": []any{"options"},
						},
					},
					"question": map[string]any{"type": "string", "description": "单个问题的问题文本（与 options 搭配使用）"},
					"options":  askOptionsSchema(),
					"default":  map[string]any{"type": "integer", "description": "单个问题的默认项序号（回车采用，可选）"},
					"answers": map[string]any{
						"type":        "array",
						"description": "直接给出答案：按实际提问顺序排列的回复数组（序号 / 选项原文 / 自定义文本）；分支未触发时跳过对应答案",
						"items":       map[string]any{"type": "string"},
					},
					"answer": map[string]any{"type": "string", "description": "单问题的直接答案（序号 / 选项原文 / 自定义文本）"},
				},
				"required": []any{},
			},
		}},
		{"type": "function", "function": map[string]any{
			"name":        "execute_system_command",
			"description": "执行系统命令（支持 Windows PowerShell/CMD 和 Linux/macOS bash）。注意：命令需要是当前操作系统支持的格式。",
			"parameters": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"command": map[string]any{
						"type":        "string",
						"description": "要执行的系统命令，例如：'ls -la' (Linux/macOS) 或 'dir' (Windows)",
					},
				},
				"required": []any{"command"},
			},
		}},
		{"type": "function", "function": map[string]any{
			"name":        "skill",
			"description": "skill 合集（由 skill/ 目录脚本自动注册）。all=true 列出所有 skill 及说明；skill='名称' 查看用法；skill='名称' 并传 arguments={参数} 执行。",
			"parameters": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"all":       map[string]any{"type": "boolean", "description": "设为 true 时列出所有已注册 skill 及说明"},
					"skill":     map[string]any{"type": "string", "description": "要查询或执行的 skill 名称；完整列表见会话中的 skill 上下文或用 all=true 获取"},
					"arguments": map[string]any{"type": "object", "description": `执行参数对象（如 {"action": "search", "query": "..."}）；不传则返回该 skill 用法`},
				},
				"required": []any{},
			},
		}},
		{"type": "function", "function": map[string]any{
			"name":        "skill_hub",
			"description": "从远程技能仓库（GitHub / Gitea）查看 / 下载 / 卸载 skill。action='list' 列出远程可装技能（含平台/依赖）；action='install' 并传 name 下载安装到本地 skill/；action='remove' 并传 name 卸载。下载即信任其代码（会在进程内执行）。",
			"parameters": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"action": map[string]any{"type": "string", "description": "操作：list（默认，列出远程技能）/ install（安装）/ remove（卸载）"},
					"name":   map[string]any{"type": "string", "description": "技能名，action=install/remove 时必填"},
				},
				"required": []any{},
			},
		}},
		{"type": "function", "function": map[string]any{
			"name": "compress_context",
			"description": "上下文压缩（交接文档）。上下文过长、或当前工作要留给后续继续时调用：" +
				"把已完成的工作、关键结论与文件路径、待办与下一步、注意事项整理成一份交接文档提交。" +
				"文档保存为本地库中的 insert_user 记录并包在 <history> 内；" +
				"下一轮对话（无论用户是否加 -n）会自动开启新会话，并注入该 <history> 继续工作。content 与 path 至少提供一个。",
			"parameters": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"content": map[string]any{"type": "string", "description": "交接文档正文（Markdown 即可）：目标、已完成、关键结论/文件路径、待办、注意事项"},
					"path":    map[string]any{"type": "string", "description": "可选：本地文本文件路径，读取其内容一并写入交接文档"},
				},
				"required": []any{},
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
		"description": "选项数组，1~20 项；元素可以是字符串或 {label, value?, description?, next?}",
		"items": map[string]any{
			"anyOf": []any{
				map[string]any{"type": "string"},
				map[string]any{
					"type": "object",
					"properties": map[string]any{
						"label":       map[string]any{"type": "string", "description": "显示文本"},
						"value":       map[string]any{"type": "string", "description": "可选：选项值（与 label 不同时返回）"},
						"description": map[string]any{"type": "string", "description": "可选：补充说明"},
						"next":        map[string]any{"type": "array", "description": "分支追问：该选项被选中后继续问的问题数组（结构同 questions 元素，最多 4 层）", "items": map[string]any{"type": "object"}},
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
	fn, _ := tc["function"].(map[string]any)
	functionName, _ := fn["name"].(string)
	rawArgs := stringOf(fn["arguments"])
	callID := stringOf(tc["id"])

	arguments, errStr := ParseToolArguments(fn["arguments"])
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
		return CompressContext(stringOf(args["content"]), stringOf(args["path"]), SessionIDFromContext(ctx))
	case "execute_system_command":
		return ExecuteSystemCommand(stringOf(args["command"]))
	case "skill":
		all := false
		if b, ok := args["all"].(bool); ok {
			all = b
		}
		skillName := stringOf(args["skill"])
		arguments, hasArgs := args["arguments"]
		return SkillTool(all, skillName, arguments, hasArgs)
	case "skill_hub":
		return SkillHub(stringOf(args["action"]), stringOf(args["name"]))
	default:
		return fmt.Sprintf("Error: 未知工具 %s", name)
	}
}
