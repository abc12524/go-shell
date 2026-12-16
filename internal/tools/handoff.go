package tools

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"unicode/utf8"

	"go-shell/internal/db"
	"go-shell/internal/envelope"
	"go-shell/internal/events"
)

// maxHandoffChars 交接文档正文上限（字符）：与 db.SummaryMaxChars 对齐，超限拒绝保存。
const maxHandoffChars = db.SummaryMaxChars

type sessionIDKey struct{}

// WithSessionID 把当前会话 id 塞进 context，供 compress_context / work_state 等工具使用。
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

type savedEntry struct {
	uid       string
	sessionID string
	text      string
}

var (
	savedMu   sync.Mutex
	savedByID = map[string]savedEntry{}
	savedSeq  []string
	lastSaved *savedEntry
)

func rememberSaved(uidVal, sessionID, text string) {
	savedMu.Lock()
	defer savedMu.Unlock()
	entry := savedEntry{uid: uidVal, sessionID: sessionID, text: text}
	lastSaved = &entry
	if uidVal != "" {
		if _, exists := savedByID[uidVal]; !exists {
			savedSeq = append(savedSeq, uidVal)
		}
		savedByID[uidVal] = entry
		for len(savedSeq) > 16 {
			oldest := savedSeq[0]
			savedSeq = savedSeq[1:]
			delete(savedByID, oldest)
		}
	}
}

// LastSavedText 取最近保存的摘要正文（按 uid 优先，其次 session，再次最近一次）。
func LastSavedText(uidVal, sessionID string) string {
	savedMu.Lock()
	defer savedMu.Unlock()
	if uidVal != "" {
		if e, ok := savedByID[uidVal]; ok {
			return e.text
		}
	}
	if sessionID != "" {
		for i := len(savedSeq) - 1; i >= 0; i-- {
			if e, ok := savedByID[savedSeq[i]]; ok && e.sessionID == sessionID {
				return e.text
			}
		}
	}
	if uidVal == "" && sessionID == "" && lastSaved != nil {
		return lastSaved.text
	}
	return ""
}

func expandTilde(p string) string {
	if p == "~" {
		if home, err := os.UserHomeDir(); err == nil {
			return home
		}
		return p
	}
	if strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, p[2:])
		}
	}
	return p
}

func resolveHandoffPath(path string) string {
	p := strings.TrimSpace(path)
	p = strings.Trim(p, `"'`)
	if p == "" {
		return ""
	}
	p = expandTilde(p)
	if abs, err := filepath.Abs(p); err == nil {
		return abs
	}
	return p
}

func workErrEnvelope(err error) string {
	var vc *db.VersionConflict
	if errors.As(err, &vc) {
		return envelope.ErrorWith(vc.Message, "version_conflict", map[string]any{
			"current_version": vc.CurrentVersion,
		})
	}
	var wse *db.WorkStateError
	if errors.As(err, &wse) {
		return envelope.ErrorWith(wse.Message, wse.Code, wse.Extra)
	}
	return envelope.Error("work_state 执行失败："+err.Error(), "internal")
}

// CompressContext 保存摘要新版本与待接走交接记录：content 与 path 至少提供一个。
func CompressContext(content, path, sessionID string) string {
	return compressContextWithSink(nil, content, path, sessionID)
}

// CompressContextWithSink 同 CompressContext，并在保存后发出 summary_changed 事件。
func CompressContextWithSink(sink events.Sink, content, path, sessionID string) string {
	return compressContextWithSink(sink, content, path, sessionID)
}

func compressContextWithSink(sink events.Sink, content, path, sessionID string) string {
	text := strings.TrimSpace(content)
	fileText := ""
	resolved := ""
	sourceFile := ""
	if strings.TrimSpace(path) != "" {
		resolved = resolveHandoffPath(path)
		st, err := os.Stat(resolved)
		if err != nil || !st.Mode().IsRegular() {
			return envelope.Error(fmt.Sprintf("文件不存在或不是普通文件：%s", resolved), "not_found")
		}
		data, err := os.ReadFile(resolved)
		if err != nil {
			return envelope.Error(fmt.Sprintf("读取文件失败：%v", err), "read_failed")
		}
		fileText = strings.TrimSpace(strings.ToValidUTF8(string(data), "\uFFFD"))
		if fileText != "" {
			sourceFile = filepath.Base(resolved)
		}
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
		return envelope.Error("content 与 path 至少提供一个（交接摘要正文或本地文件路径）", "empty")
	}
	limit := maxHandoffChars
	if db.SummaryMaxChars < limit {
		limit = db.SummaryMaxChars
	}
	length := utf8.RuneCountInString(text)
	if limit > 0 && length > limit {
		return envelope.ErrorWith(
			fmt.Sprintf("摘要超过单份上限 %d 字符（当前 %d），已拒绝保存；请精简内容", limit, length),
			"too_long", map[string]any{"limit": limit, "length": length})
	}
	if sessionID == "" {
		return envelope.Error("无法确定当前会话，交接文档未保存", "no_session")
	}
	threadID := db.GetThreadIDForSession(sessionID, true)
	saved, err := db.SaveSummaryAndHandoff(
		threadID, text, db.SourceModelCompress, sessionID, "compress")
	if err != nil {
		var wse *db.WorkStateError
		if errors.As(err, &wse) {
			return envelope.ErrorWith(wse.Message, wse.Code, wse.Extra)
		}
		return envelope.Error("保存交接文档失败："+err.Error(), "save_failed")
	}
	rememberSaved(saved.Summary.UID, sessionID, text)
	events.SummaryChanged(sink, threadID, saved.Summary.Version, saved.Summary.Source, saved.Summary.Length)

	result := map[string]any{
		"saved":              true,
		"uid":                saved.Summary.UID,
		"summary_uid":        saved.Summary.UID,
		"handoff_uid":        saved.Handoff.UID,
		"summary_version":    saved.Summary.Version,
		"thread_id":          threadID,
		"requested_compress": true,
		"compress_requested": true,
		"compress":           true,
		"session":            sessionID,
		"chars":              saved.Summary.Length,
		"truncated":          false,
		"source_file":        sourceFile,
		"note": fmt.Sprintf(
			"摘要新版本 v%d 已保存，已请求压缩当前上下文。下一轮对话"+
				"（无论是否加 -n）会自动开启新会话，并把 <history> 注入上下文，"+
				"按当前 todo 与摘要继续工作。", saved.Summary.Version),
	}
	return envelope.Ok(result)
}
