package tools

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"go-shell/internal/db"
	"go-shell/internal/envelope"
)

// maxHandoffChars 交接文档正文上限（字符），超限截断并留标记。
const maxHandoffChars = 60000

type sessionIDKey struct{}

// WithSessionID 把当前会话 id 塞进 context，供 compress_context 等工具使用。
func WithSessionID(ctx context.Context, sessionID string) context.Context {
	return context.WithValue(ctx, sessionIDKey{}, sessionID)
}

// SessionIDFromContext 取当前会话 id。
func SessionIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	s, _ := ctx.Value(sessionIDKey{}).(string)
	return s
}

// CompressContext 保存交接文档：content（正文）与 path（本地文件）至少一个。
func CompressContext(content, path, sessionID string) string {
	text := strings.TrimSpace(content)
	fileText := ""
	resolved := ""
	if strings.TrimSpace(path) != "" {
		p := strings.Trim(strings.TrimSpace(path), `"'`)
		if abs, err := filepath.Abs(p); err == nil {
			resolved = abs
		} else {
			resolved = p
		}
		st, err := os.Stat(resolved)
		if err != nil || st.IsDir() {
			return envelope.Error(fmt.Sprintf("文件不存在或不是普通文件：%s", resolved), "not_found")
		}
		data, err := os.ReadFile(resolved)
		if err != nil {
			return envelope.Error(fmt.Sprintf("读取文件失败：%v", err), "read_failed")
		}
		fileText = strings.TrimSpace(string(data))
	}
	if fileText != "" {
		if text != "" {
			text = text + "\n\n" + fileText
		} else {
			text = fileText
		}
	} else if strings.TrimSpace(path) != "" && text == "" {
		return envelope.Error("文件内容为空，且未提供 content", "empty")
	}
	if text == "" {
		return envelope.Error("content 与 path 至少提供一个（交接文档正文或本地文件路径）", "empty")
	}
	truncated := false
	if runes := []rune(text); len(runes) > maxHandoffChars {
		text = strings.TrimRight(string(runes[:maxHandoffChars]), " \t\r\n") + "\n…（超出上限，已截断）"
		truncated = true
	}
	if sessionID == "" {
		return envelope.Error("无法确定当前会话，交接文档未保存", "no_session")
	}
	uid, chars, err := db.SaveHandoff(sessionID, text)
	if err != nil {
		return envelope.Error("保存交接文档失败："+err.Error(), "save_failed")
	}
	result := map[string]any{
		"saved": true, "uid": uid, "session": sessionID,
		"chars": chars, "truncated": truncated,
		"note": "交接文档已保存。下一轮对话（无论是否加 -n）会自动开启新会话，并把 <history> 注入首轮上下文，按文档继续工作。",
	}
	if fileText != "" {
		result["source_file"] = filepath.Base(resolved)
	}
	return envelope.Ok(result)
}
