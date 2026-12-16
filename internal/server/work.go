package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"go-shell/internal/chat"
	"go-shell/internal/config"
	"go-shell/internal/db"
)

func registerWorkRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/sessions/{session_id}/todo", withAccess(handlerSessionTodo))
	mux.HandleFunc("/sessions/{session_id}/todos", withAccess(handlerSessionTodo))
	mux.HandleFunc("/sessions/{session_id}/todo/{item_id}", withAccess(handlerSessionTodoItem))
	mux.HandleFunc("/sessions/{session_id}/todos/{item_id}", withAccess(handlerSessionTodoItem))
	mux.HandleFunc("/sessions/{session_id}/summary", withAccess(handlerSessionSummary))
	mux.HandleFunc("/sessions/{session_id}/summaries", withAccess(handlerSessionSummary))
	mux.HandleFunc("/sessions/{session_id}/summary/{version}", withAccess(handlerSessionSummaryVersion))

	mux.HandleFunc("/threads/{thread_id}/todo", withAccess(handlerThreadTodo))
	mux.HandleFunc("/threads/{thread_id}/todos", withAccess(handlerThreadTodo))
	mux.HandleFunc("/threads/{thread_id}/todo/{item_id}", withAccess(handlerThreadTodoItem))
	mux.HandleFunc("/threads/{thread_id}/todos/{item_id}", withAccess(handlerThreadTodoItem))
	mux.HandleFunc("/threads/{thread_id}/summary", withAccess(handlerThreadSummary))
	mux.HandleFunc("/threads/{thread_id}/summaries", withAccess(handlerThreadSummary))
	mux.HandleFunc("/threads/{thread_id}/summary/{version}", withAccess(handlerThreadSummaryVersion))
}

func ensureWorkDB() bool {
	return chat.EnsureDB(nil) == nil
}

func workJSONError(w http.ResponseWriter, status int, msg, code string, extra map[string]any) {
	payload := map[string]any{"status": "error", "error": msg, "code": code}
	for k, v := range extra {
		payload[k] = v
	}
	writeJSON(w, status, payload)
}

func workErrorResponse(w http.ResponseWriter, err error) {
	var vc *db.VersionConflict
	if errors.As(err, &vc) {
		extra := map[string]any{"current_version": vc.CurrentVersion}
		if vc.HasExpected {
			extra["expected_version"] = vc.ExpectedVersion
		}
		workJSONError(w, 409, vc.Message, "version_conflict", extra)
		return
	}
	var wse *db.WorkStateError
	if errors.As(err, &wse) {
		status := 400
		if wse.Code == "version_conflict" {
			status = 409
		} else if wse.Code == "not_found" {
			status = 404
		}
		code := wse.Code
		if code == "" {
			code = "error"
		}
		extra := map[string]any{}
		for k, v := range wse.Extra {
			if v != nil {
				extra[k] = v
			}
		}
		workJSONError(w, status, wse.Message, code, extra)
		return
	}
	workJSONError(w, 500, err.Error(), "internal", nil)
}

func threadFromSession(w http.ResponseWriter, sessionID string) (string, bool) {
	if !ensureWorkDB() {
		workJSONError(w, 503, "数据库不可用", "db_unavailable", nil)
		return "", false
	}
	if !db.SessionExists(sessionID) {
		workJSONError(w, 404, "会话不存在", "session_not_found", nil)
		return "", false
	}
	threadID := db.GetThreadIDForSession(sessionID, true)
	if threadID == "" {
		workJSONError(w, 500, "无法创建会话线程", "internal", nil)
		return "", false
	}
	return threadID, true
}

func threadFromID(w http.ResponseWriter, threadID string) (string, bool) {
	if !ensureWorkDB() {
		workJSONError(w, 503, "数据库不可用", "db_unavailable", nil)
		return "", false
	}
	if db.GetThread(threadID) == nil {
		workJSONError(w, 404, "线程不存在", "thread_not_found", nil)
		return "", false
	}
	return threadID, true
}

func decodeBodyMap(r *http.Request) map[string]any {
	data := map[string]any{}
	if r.Body == nil {
		return data
	}
	var decoded map[string]any
	if err := json.NewDecoder(r.Body).Decode(&decoded); err != nil || decoded == nil {
		return data
	}
	return decoded
}

func parseJSONInt(v any) (int, bool) {
	switch x := v.(type) {
	case float64:
		if x != math.Trunc(x) || math.IsInf(x, 0) || math.IsNaN(x) {
			return 0, false
		}
		return int(x), true
	case int:
		return x, true
	case int64:
		return int(x), true
	case json.Number:
		n, err := x.Int64()
		if err != nil {
			return 0, false
		}
		return int(n), true
	case string:
		s := strings.TrimSpace(x)
		if s == "" {
			return 0, false
		}
		n, err := strconv.Atoi(s)
		if err != nil {
			return 0, false
		}
		return n, true
	}
	return 0, false
}

func anyToPyStr(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case bool:
		if x {
			return "True"
		}
		return "False"
	case float64:
		if x == float64(int64(x)) {
			return strconv.FormatInt(int64(x), 10)
		}
		return strconv.FormatFloat(x, 'f', -1, 64)
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	default:
		return fmt.Sprint(x)
	}
}

func optionalBaseVersion(data map[string]any) (*int, bool) {
	raw, ok := data["base_version"]
	if !ok || raw == nil {
		return nil, true
	}
	n, ok := parseJSONInt(raw)
	if !ok {
		return nil, false
	}
	return &n, true
}

func handlerSessionTodo(w http.ResponseWriter, r *http.Request) {
	sessionID := r.PathValue("session_id")
	threadID, ok := threadFromSession(w, sessionID)
	if !ok {
		return
	}
	handleTodoCollection(w, r, threadID)
}

func handlerThreadTodo(w http.ResponseWriter, r *http.Request) {
	threadID, ok := threadFromID(w, r.PathValue("thread_id"))
	if !ok {
		return
	}
	handleTodoCollection(w, r, threadID)
}

func handleTodoCollection(w http.ResponseWriter, r *http.Request, threadID string) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, 200, map[string]any{
			"status": "ok",
			"result": db.ListTodoItems(threadID, false),
		})
	case http.MethodPost:
		handleTodoAdd(w, r, threadID)
	default:
		workJSONError(w, 405, "只支持 GET/POST", "method_not_allowed", nil)
	}
}

func handleTodoAdd(w http.ResponseWriter, r *http.Request, threadID string) {
	data := decodeBodyMap(r)
	var itemsVal any
	hasItems := false
	if raw, ok := data["items"]; ok && raw != nil {
		itemsVal = raw
		hasItems = true
	}
	if !hasItems {
		if contentVal, ok := data["content"]; ok && contentVal != nil {
			itemsVal = []any{map[string]any{"content": contentVal}}
			hasItems = true
		}
	}
	list, ok := itemsVal.([]any)
	if !ok || len(list) == 0 {
		workJSONError(w, 400, "需要 content 或非空 items", "bad_request", nil)
		return
	}
	base, ok := optionalBaseVersion(data)
	if !ok {
		workJSONError(w, 400, "base_version 必须是整数", "bad_request", nil)
		return
	}
	res, err := db.AddTodoItems(threadID, list, base)
	if err != nil {
		workErrorResponse(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"status": "ok", "result": res})
}

func unescapeSegment(v string) string {
	if un, err := url.PathUnescape(v); err == nil {
		return un
	}
	return v
}

func handlerSessionTodoItem(w http.ResponseWriter, r *http.Request) {
	threadID, ok := threadFromSession(w, r.PathValue("session_id"))
	if !ok {
		return
	}
	handleTodoItem(w, r, threadID)
}

func handlerThreadTodoItem(w http.ResponseWriter, r *http.Request) {
	threadID, ok := threadFromID(w, r.PathValue("thread_id"))
	if !ok {
		return
	}
	handleTodoItem(w, r, threadID)
}

func handleTodoItem(w http.ResponseWriter, r *http.Request, threadID string) {
	itemID := unescapeSegment(r.PathValue("item_id"))
	switch r.Method {
	case http.MethodPatch, http.MethodPut, http.MethodDelete:
		handleTodoUpdate(w, r, threadID, itemID, r.Method == http.MethodDelete)
	default:
		workJSONError(w, 405, "只支持 PATCH/PUT/DELETE", "method_not_allowed", nil)
	}
}

func handleTodoUpdate(w http.ResponseWriter, r *http.Request, threadID, itemID string, del bool) {
	data := decodeBodyMap(r)
	base, ok := optionalBaseVersion(data)
	if !ok {
		workJSONError(w, 400, "base_version 必须是整数", "bad_request", nil)
		return
	}
	var res map[string]any
	var err error
	if del {
		res, err = db.DeleteTodoItem(threadID, itemID, base)
	} else {
		update := map[string]any{"id": itemID}
		if contentVal, ok := data["content"]; ok && contentVal != nil {
			update["content"] = contentVal
		}
		if statusVal, ok := data["status"]; ok && statusVal != nil {
			update["status"] = statusVal
		}
		res, err = db.UpdateTodoItems(threadID, []map[string]any{update}, base, false)
	}
	if err != nil {
		workErrorResponse(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"status": "ok", "result": res})
}

func handlerSessionSummary(w http.ResponseWriter, r *http.Request) {
	sessionID := r.PathValue("session_id")
	threadID, ok := threadFromSession(w, sessionID)
	if !ok {
		return
	}
	handleSummary(w, r, threadID, sessionID)
}

func handlerThreadSummary(w http.ResponseWriter, r *http.Request) {
	threadID, ok := threadFromID(w, r.PathValue("thread_id"))
	if !ok {
		return
	}
	handleSummary(w, r, threadID, "")
}

func handleSummary(w http.ResponseWriter, r *http.Request, threadID, sessionID string) {
	switch r.Method {
	case http.MethodGet:
		handleSummaryGet(w, r, threadID, nil)
	case http.MethodPut, http.MethodPost, http.MethodPatch:
		handleSummaryPut(w, r, threadID, sessionID)
	default:
		workJSONError(w, 405, "只支持 GET/PUT/POST/PATCH", "method_not_allowed", nil)
	}
}

func handlerSessionSummaryVersion(w http.ResponseWriter, r *http.Request) {
	threadID, ok := threadFromSession(w, r.PathValue("session_id"))
	if !ok {
		return
	}
	if r.Method != http.MethodGet {
		workJSONError(w, 405, "只支持 GET", "method_not_allowed", nil)
		return
	}
	versionRaw := unescapeSegment(r.PathValue("version"))
	handleSummaryGet(w, r, threadID, &versionRaw)
}

func handlerThreadSummaryVersion(w http.ResponseWriter, r *http.Request) {
	threadID, ok := threadFromID(w, r.PathValue("thread_id"))
	if !ok {
		return
	}
	if r.Method != http.MethodGet {
		workJSONError(w, 405, "只支持 GET", "method_not_allowed", nil)
		return
	}
	versionRaw := unescapeSegment(r.PathValue("version"))
	handleSummaryGet(w, r, threadID, &versionRaw)
}

func handleSummaryGet(w http.ResponseWriter, r *http.Request, threadID string, versionOverride *string) {
	query := r.URL.Query()
	latestVersion := 0
	if current, ok := db.GetCurrentSummary(threadID); ok && current != nil {
		latestVersion = current.Version
	}
	versionRaw := ""
	hasVersion := false
	if v := query.Get("version"); v != "" {
		versionRaw = v
		hasVersion = true
	}
	if versionOverride != nil {
		versionRaw = *versionOverride
		hasVersion = strings.TrimSpace(versionRaw) != ""
	}
	version := latestVersion
	if hasVersion && strings.TrimSpace(versionRaw) != "" {
		v, ok := parseSummaryVersion(versionRaw)
		if !ok {
			workJSONError(w, 400, "version 必须是整数", "bad_request", nil)
			return
		}
		version = v
	}
	offset := 0
	if raw := query.Get("offset"); raw != "" {
		n, err := strconv.Atoi(strings.TrimSpace(raw))
		if err != nil {
			workJSONError(w, 400, "offset / max_chars 必须是整数", "bad_request", nil)
			return
		}
		offset = n
	}
	maxChars := config.SummaryPageChars
	if maxChars <= 0 {
		maxChars = 4000
	}
	if raw := query.Get("max_chars"); raw != "" {
		n, err := strconv.Atoi(strings.TrimSpace(raw))
		if err != nil {
			workJSONError(w, 400, "offset / max_chars 必须是整数", "bad_request", nil)
			return
		}
		maxChars = n
	}
	if offset < 0 || maxChars <= 0 {
		workJSONError(w, 400, "offset 不能为负且 max_chars 必须大于 0", "bad_request", nil)
		return
	}
	if version <= 0 {
		writeJSON(w, 200, map[string]any{"status": "ok", "result": map[string]any{
			"kind": "summary", "thread_id": threadID, "version": 0,
			"latest_version": latestVersion, "total_chars": 0,
			"length": 0, "offset": 0, "content": "", "next_offset": nil,
			"source": "", "created_at": nil,
		}})
		return
	}
	row, ok := db.GetSummaryVersion(threadID, version)
	if !ok || row == nil {
		workJSONError(w, 404, "摘要版本不存在", "not_found", map[string]any{
			"version": version, "latest_version": latestVersion,
		})
		return
	}
	runes := []rune(row.Content)
	total := len(runes)
	start := offset
	if start > total {
		start = total
	}
	end := start + maxChars
	if end > total {
		end = total
	}
	page := string(runes[start:end])
	var nextOffset any
	if end < total {
		nextOffset = end
	}
	writeJSON(w, 200, map[string]any{"status": "ok", "result": map[string]any{
		"kind": "summary", "thread_id": threadID, "version": row.Version,
		"latest_version": latestVersion, "total_chars": total,
		"length": total, "offset": offset, "content": page,
		"next_offset": nextOffset, "source": row.Source,
		"created_at": row.CreatedAt,
	}})
}

func parseSummaryVersion(raw string) (int, bool) {
	s := strings.TrimSpace(strings.TrimLeft(raw, "#"))
	n, err := strconv.Atoi(s)
	return n, err == nil
}

func handleSummaryPut(w http.ResponseWriter, r *http.Request, threadID, sessionID string) {
	data := decodeBodyMap(r)
	baseRaw, hasBase := data["base_version"]
	if !hasBase || baseRaw == nil {
		workJSONError(w, 400, "需要 base_version（期望的当前摘要版本）", "missing_base_version", nil)
		return
	}
	if s, ok := baseRaw.(string); ok && s == "" {
		workJSONError(w, 400, "需要 base_version（期望的当前摘要版本）", "missing_base_version", nil)
		return
	}
	base, ok := parseJSONInt(baseRaw)
	if !ok {
		workJSONError(w, 400, "base_version 必须是整数", "bad_request", nil)
		return
	}

	content := ""
	haveContent := false
	contentRaw, hasContent := data["content"]
	if hasContent && contentRaw != nil {
		s, ok := contentRaw.(string)
		if !ok {
			workJSONError(w, 400, "摘要内容必须是字符串", "bad_request", nil)
			return
		}
		content = s
		haveContent = true
	}

	_, hasOldKey := data["old_text"]
	_, hasNewKey := data["new_text"]
	if !haveContent && (hasOldKey || hasNewKey) {
		current, hasCurrent := db.GetCurrentSummary(threadID)
		curVer := 0
		oldContent := ""
		if hasCurrent && current != nil {
			curVer = current.Version
			oldContent = current.Content
		}
		if curVer != base {
			workErrorResponse(w, db.NewVersionConflictError(curVer, base))
			return
		}
		oldVal, oldKeyPresent := data["old_text"]
		oldS := ""
		if oldKeyPresent && oldVal != nil {
			oldS = anyToPyStr(oldVal)
		}
		if oldKeyPresent && oldVal != nil && oldS != "" {
			cnt := strings.Count(oldContent, oldS)
			if cnt == 0 {
				workErrorResponse(w, db.WorkStateErrorFrom("old_text 未找到", "old_text_not_found", nil))
				return
			}
			if cnt > 1 {
				workErrorResponse(w, db.WorkStateErrorFrom(
					"old_text 匹配不唯一", "old_text_not_unique", map[string]any{"matches": cnt}))
				return
			}
			newS := ""
			if newVal, ok := data["new_text"]; ok && newVal != nil {
				newS = anyToPyStr(newVal)
			}
			content = strings.Replace(oldContent, oldS, newS, 1)
			haveContent = true
		} else {
			newS := ""
			newVal, newPresent := data["new_text"]
			if newPresent && newVal != nil {
				newS = anyToPyStr(newVal)
			}
			if !newPresent || newVal == nil || newS == "" {
				workJSONError(w, 400, "需要 content 或 old_text/new_text", "bad_request", nil)
				return
			}
			sep := ""
			if oldContent != "" && !strings.HasSuffix(oldContent, "\n") {
				sep = "\n"
			}
			content = oldContent + sep + newS
			haveContent = true
		}
	}
	if !haveContent {
		workJSONError(w, 400, "需要 content", "bad_request", nil)
		return
	}

	saved, err := db.SaveSummary(threadID, content, db.SourceUserEdit, sessionID, &base)
	if err != nil {
		workErrorResponse(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"status": "ok", "result": map[string]any{
		"kind": "summary", "thread_id": threadID,
		"version": saved.Version, "base_version": base,
		"source": saved.Source, "length": saved.Length,
		"note": "新摘要版本已保存（未触发压缩）；后续会话或下一次压缩使用最新版本。",
	}})
}
