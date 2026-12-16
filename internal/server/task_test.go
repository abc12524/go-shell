package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"go-shell/internal/chat"
	"go-shell/internal/config"
	"go-shell/internal/events"
	"go-shell/internal/interject"
)

// ---------- 测试辅助 ----------

func immediateRunner(_ context.Context, _ *chat.Options, _ events.Sink) (string, error) {
	return "ok", nil
}

func newTestManager(t *testing.T, runner taskRunFunc, mutate func(*taskManagerConfig)) *TaskManager {
	t.Helper()
	cfg := taskManagerConfig{
		maxWorkers:           1,
		maxQueue:             4,
		eventBuffer:          20,
		ttlSeconds:           60,
		maxRetained:          10,
		continueOnDisconnect: true,
		runner:               runner,
	}
	if mutate != nil {
		mutate(&cfg)
	}
	m := newTaskManager(cfg)
	t.Cleanup(m.shutdown)
	return m
}

func installTaskManager(t *testing.T, m *TaskManager) {
	t.Helper()
	old := taskManager
	taskManager = m
	t.Cleanup(func() { taskManager = old })
}

func saveHttpConfig(t *testing.T) {
	t.Helper()
	oldSync := config.ChatSyncTimeout
	oldHB := config.SSEHeartbeatInterval
	oldAccess := config.AccessKey
	oldGrace := config.InterjectGrace
	config.AccessKey = ""
	config.SSEHeartbeatInterval = 1
	config.InterjectGrace = 0
	t.Cleanup(func() {
		config.ChatSyncTimeout = oldSync
		config.SSEHeartbeatInterval = oldHB
		config.AccessKey = oldAccess
		config.InterjectGrace = oldGrace
	})
}

type parsedSSE struct {
	hasID bool
	id    int64
	event map[string]any
}

func parseSSEChunks(body string) []parsedSSE {
	var out []parsedSSE
	for _, block := range strings.Split(body, "\n\n") {
		block = strings.TrimSpace(block)
		if block == "" || strings.HasPrefix(block, ":") {
			continue
		}
		var pe parsedSSE
		for _, line := range strings.Split(block, "\n") {
			switch {
			case strings.HasPrefix(line, "id:"):
				raw := strings.TrimSpace(strings.TrimPrefix(line, "id:"))
				if n, err := strconv.ParseInt(raw, 10, 64); err == nil {
					pe.hasID = true
					pe.id = n
				}
			case strings.HasPrefix(line, "data:"):
				raw := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
				var ev map[string]any
				if json.Unmarshal([]byte(raw), &ev) == nil {
					pe.event = ev
				}
			}
		}
		if pe.event != nil {
			out = append(out, pe)
		}
	}
	return out
}

func sseTypes(events []parsedSSE) []string {
	out := make([]string, 0, len(events))
	for _, e := range events {
		kind, _ := e.event["type"].(string)
		out = append(out, kind)
	}
	return out
}

func sseIDs(events []parsedSSE) []int64 {
	out := make([]int64, 0, len(events))
	for _, e := range events {
		out = append(out, e.id)
	}
	return out
}

func decodeJSONBody(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("响应不是合法 JSON：%v body=%s", err, rec.Body.String())
	}
	return body
}

// ---------- Task / ring buffer / 事件 ----------

func TestTaskEventIDsAndCaptureText(t *testing.T) {
	task := newTask("task-1", nil, &chat.Options{Question: "q"}, "q", "", true, 10)
	task.Emit(map[string]any{"t": "content", "content": "你"})
	task.Emit(map[string]any{"t": "reasoning", "content": "思"})
	task.Emit(map[string]any{"t": "log", "text": "日"})

	task.mu.Lock()
	evs := task.eventsAfterLocked(0)
	task.mu.Unlock()
	if len(evs) != 4 {
		t.Fatalf("应有 4 条事件（start+3），实际 %d", len(evs))
	}
	wantTypes := []string{"start", "content", "reasoning", "log"}
	for i, e := range evs {
		if e.id != int64(i+1) {
			t.Fatalf("事件 id 应单调递增从 1 开始：第 %d 条为 %d", i, e.id)
		}
		if got, _ := e.event["type"].(string); got != wantTypes[i] {
			t.Fatalf("第 %d 条事件类型应为 %s，实际 %s", i, wantTypes[i], got)
		}
		if got, _ := e.event["task_id"].(string); got != "task-1" {
			t.Fatalf("事件应带 task_id=task-1，实际 %q", got)
		}
	}

	status, reply, errText, id := task.chatResult()
	if status != statusQueued || reply != "你思日" || errText != "" || id != "task-1" {
		t.Fatalf("聚合结果不对：status=%s reply=%q err=%q id=%q", status, reply, errText, id)
	}

	info := task.info()
	if info["status"] != statusQueued || info["task_id"] != "task-1" {
		t.Fatalf("info 基本字段不对：%+v", info)
	}
	if info["first_event_id"].(int64) != 1 || info["last_event_id"].(int64) != 4 || info["event_count"].(int) != 4 {
		t.Fatalf("info 事件范围不对：%+v", info)
	}
	if info["started_at"] != nil || info["finished_at"] != nil || info["error"] != nil {
		t.Fatalf("未开始/未结束/无错误应为 null：%+v", info)
	}
	if ts, ok := info["created_at"].(float64); !ok || ts <= 0 {
		t.Fatalf("created_at 应为正数时间戳：%+v", info["created_at"])
	}

	// 终态后不可再 emit
	if !task.finish(statusDone, "done", nil, "") {
		t.Fatal("首次 finish 应成功")
	}
	task.Emit(map[string]any{"t": "content", "content": "迟到的内容"})
	task.mu.Lock()
	evs = task.eventsAfterLocked(0)
	task.mu.Unlock()
	if len(evs) != 5 {
		t.Fatalf("终态后不应再追加事件，实际 %d 条", len(evs))
	}
	if got, _ := evs[len(evs)-1].event["type"].(string); got != "done" {
		t.Fatalf("终态事件应为 done，实际 %s", got)
	}
	_, reply, _, _ = task.chatResult()
	if reply != "你思日" {
		t.Fatalf("终态后聚合文本不应变化：%q", reply)
	}
	info = task.info()
	if info["status"] != statusDone || info["finished_at"] == nil || info["error"] != nil {
		t.Fatalf("done 后 info 不对：%+v", info)
	}
}

func TestRingBufferEvictionAndGapWarning(t *testing.T) {
	m := newTestManager(t, func(_ context.Context, _ *chat.Options, sink events.Sink) (string, error) {
		for _, s := range []string{"a", "b", "c"} {
			sink.Emit(map[string]any{"t": "content", "content": s})
		}
		return "", nil
	}, func(c *taskManagerConfig) { c.eventBuffer = 3 })

	task, err := m.submit(nil, &chat.Options{Question: "q"}, "q", false)
	if err != nil {
		t.Fatalf("submit 失败：%v", err)
	}
	if !task.waitTerminal(time.Second) {
		t.Fatal("任务未在预期时间内结束")
	}
	// 事件：start1 content2 content3 content4 done5；容量 3 → 保留 3,4,5
	info := task.info()
	if info["first_event_id"].(int64) != 3 || info["last_event_id"].(int64) != 5 || info["event_count"].(int) != 3 {
		t.Fatalf("ring buffer 淘汰后 info 不对：%+v", info)
	}

	var out strings.Builder
	m.streamEvents(context.Background(), task, 0, time.Second, func(s string) error {
		out.WriteString(s)
		return nil
	})
	chunks := parseSSEChunks(out.String())
	if len(chunks) != 4 {
		t.Fatalf("应输出 warning + 3 条事件，实际 %d：%s", len(chunks), out.String())
	}
	if chunks[0].hasID {
		t.Fatal("缺口 warning 不应带 id 行")
	}
	if chunks[0].event["type"] != "warning" || chunks[0].event["code"] != "events_missed" {
		t.Fatalf("首条应为 events_missed warning，实际 %+v", chunks[0].event)
	}
	if chunks[0].event["task_id"] != task.id {
		t.Fatalf("warning 应带 task_id：%+v", chunks[0].event)
	}
	wantIDs := []int64{3, 4, 5}
	for i, want := range wantIDs {
		if chunks[i+1].id != want {
			t.Fatalf("重放 id 应为 %v，实际 %v", wantIDs, sseIDs(chunks[1:]))
		}
	}

	// 从 id=3 续传不应再报缺口，只重放 4,5
	out.Reset()
	m.streamEvents(context.Background(), task, 3, time.Second, func(s string) error {
		out.WriteString(s)
		return nil
	})
	chunks = parseSSEChunks(out.String())
	if got := sseTypes(chunks); len(got) != 2 || got[0] != "content" || got[1] != "done" {
		t.Fatalf("从 id=3 续传应只得到 content/done，实际 %v", got)
	}
}

func TestStreamEventsReplayResumeAndTerminal(t *testing.T) {
	m := newTestManager(t, func(_ context.Context, _ *chat.Options, sink events.Sink) (string, error) {
		sink.Emit(map[string]any{"t": "content", "content": "hello"})
		return "hello", nil
	}, nil)

	task, err := m.submit(nil, &chat.Options{Question: "q"}, "q", false)
	if err != nil {
		t.Fatalf("submit 失败：%v", err)
	}
	if !task.waitTerminal(time.Second) {
		t.Fatal("任务未结束")
	}

	var out strings.Builder
	m.streamEvents(context.Background(), task, 0, time.Second, func(s string) error {
		out.WriteString(s)
		return nil
	})
	chunks := parseSSEChunks(out.String())
	if got := sseTypes(chunks); len(got) != 3 || got[0] != "start" || got[1] != "content" || got[2] != "done" {
		t.Fatalf("重放事件类型不对：%v", got)
	}
	if got := sseIDs(chunks); len(got) != 3 || got[0] != 1 || got[1] != 2 || got[2] != 3 {
		t.Fatalf("事件 id 应为 1,2,3，实际 %v", got)
	}
	for _, c := range chunks {
		if c.event["task_id"] != task.id {
			t.Fatalf("SSE 事件应带 task_id：%+v", c.event)
		}
	}
	if !strings.Contains(out.String(), "id: 1\ndata: ") {
		t.Fatalf("SSE 帧应带 id 行与 data 行：%s", out.String())
	}

	// 按 id 续传：只发 id > cursor 的事件
	out.Reset()
	m.streamEvents(context.Background(), task, 1, time.Second, func(s string) error {
		out.WriteString(s)
		return nil
	})
	chunks = parseSSEChunks(out.String())
	if got := sseIDs(chunks); len(got) != 2 || got[0] != 2 || got[1] != 3 {
		t.Fatalf("从 id=1 续传应得到 2,3，实际 %v", got)
	}

	// 终态且已追平事件后直接结束，无额外输出
	out.Reset()
	m.streamEvents(context.Background(), task, 3, time.Second, func(s string) error {
		out.WriteString(s)
		return nil
	})
	if out.Len() != 0 {
		t.Fatalf("已追平终态任务不应再输出：%q", out.String())
	}
}

func TestStreamEventsLiveThenTerminal(t *testing.T) {
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	m := newTestManager(t, func(ctx context.Context, _ *chat.Options, sink events.Sink) (string, error) {
		sink.Emit(map[string]any{"t": "content", "content": "part1"})
		started <- struct{}{}
		select {
		case <-release:
			sink.Emit(map[string]any{"t": "content", "content": "part2"})
			return "part2", nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}, nil)

	task, err := m.submit(nil, &chat.Options{Question: "q"}, "q", false)
	if err != nil {
		t.Fatalf("submit 失败：%v", err)
	}
	<-started

	var mu sync.Mutex
	var chunks []string
	seen := make(chan struct{}, 64)
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.streamEvents(context.Background(), task, 0, 50*time.Millisecond, func(s string) error {
			mu.Lock()
			chunks = append(chunks, s)
			mu.Unlock()
			select {
			case seen <- struct{}{}:
			default:
			}
			return nil
		})
	}()

	deadline := time.After(2 * time.Second)
	for {
		mu.Lock()
		joined := strings.Join(chunks, "")
		mu.Unlock()
		if strings.Contains(joined, `"part1"`) {
			break
		}
		select {
		case <-seen:
		case <-deadline:
			t.Fatal("实时流未收到 part1 事件")
		}
	}
	close(release)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("任务终态后 SSE 流未结束")
	}

	mu.Lock()
	body := strings.Join(chunks, "")
	mu.Unlock()
	parsed := parseSSEChunks(body)
	types := sseTypes(parsed)
	if len(types) < 4 || types[0] != "start" || types[len(types)-1] != "done" {
		t.Fatalf("实时流事件序列不对：%v", types)
	}
	if !strings.Contains(body, `"part2"`) {
		t.Fatalf("实时流应包含 part2：%s", body)
	}
}

// ---------- Last-Event-ID 解析 ----------

func TestParseLastEventID(t *testing.T) {
	cases := []struct {
		name   string
		header string
		query  string
		body   map[string]any
		want   int64
	}{
		{"请求头优先", "5", "3", map[string]any{"last_event_id": 2}, 5},
		{"查询参数次之", "", "3", map[string]any{"last_event_id": 2}, 3},
		{"请求体最后", "", "", map[string]any{"last_event_id": 4}, 4},
		{"请求体字符串", "", "", map[string]any{"last_event_id": " 6 "}, 6},
		{"请求体数字", "", "", map[string]any{"last_event_id": float64(7)}, 7},
		{"请求头非法不回退", "abc", "3", map[string]any{"last_event_id": 2}, 0},
		{"非法按 0", "", "x", nil, 0},
		{"非正数按 0", "0", "", nil, 0},
		{"负数的请求体按 0", "", "", map[string]any{"last_event_id": -2}, 0},
		{"小数按 0", "", "", map[string]any{"last_event_id": "1.5"}, 0},
		{"都没有", "", "", nil, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			url := "/chat/stream"
			if tc.query != "" {
				url += "?last_event_id=" + tc.query
			}
			req := httptest.NewRequest(http.MethodPost, url, nil)
			if tc.header != "" {
				req.Header.Set("Last-Event-ID", tc.header)
			}
			if got := parseLastEventID(req, tc.body); got != tc.want {
				t.Fatalf("parseLastEventID=%d，期望 %d", got, tc.want)
			}
		})
	}
}

// ---------- 队列 / 取消 / 淘汰 ----------

func TestQueueFullAndCancelQueued(t *testing.T) {
	started := make(chan struct{}, 4)
	release := make(chan struct{})
	m := newTestManager(t, func(ctx context.Context, _ *chat.Options, _ events.Sink) (string, error) {
		started <- struct{}{}
		select {
		case <-release:
			return "ok", nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}, func(c *taskManagerConfig) {
		c.maxWorkers = 1
		c.maxQueue = 1
	})

	t1, err := m.submit(nil, &chat.Options{Question: "q1"}, "q1", false)
	if err != nil {
		t.Fatalf("第一个任务提交失败：%v", err)
	}
	<-started
	t2, err := m.submit(nil, &chat.Options{Question: "q2"}, "q2", false)
	if err != nil {
		t.Fatalf("第二个任务（排队）提交失败：%v", err)
	}
	if _, err := m.submit(nil, &chat.Options{Question: "q3"}, "q3", false); !errors.Is(err, errTaskQueueFull) {
		t.Fatalf("队列已满应返回 errTaskQueueFull，实际 %v", err)
	}

	cancelled := m.cancel(t2.id)
	if cancelled == nil {
		t.Fatal("取消排队任务应返回任务")
	}
	info := t2.info()
	if info["status"] != statusCancelled || info["error"] != "任务已取消" || info["finished_at"] == nil {
		t.Fatalf("排队任务取消后 info 不对：%+v", info)
	}
	t2.mu.Lock()
	evs := t2.eventsAfterLocked(0)
	t2.mu.Unlock()
	if len(evs) != 2 {
		t.Fatalf("取消事件后应有 start+error 两条事件，实际 %d", len(evs))
	}
	last := evs[len(evs)-1].event
	if last["type"] != "error" || last["code"] != "cancelled" || last["error"] != "任务已取消" {
		t.Fatalf("取消事件不对：%+v", last)
	}

	close(release)
	if !t1.waitTerminal(time.Second) {
		t.Fatal("第一个任务应在释放后结束")
	}
	info1 := t1.info()
	if info1["status"] != statusDone {
		t.Fatalf("第一个任务应正常完成：%+v", info1)
	}
}

func TestCancelRunning(t *testing.T) {
	started := make(chan struct{}, 1)
	m := newTestManager(t, func(ctx context.Context, _ *chat.Options, _ events.Sink) (string, error) {
		started <- struct{}{}
		<-ctx.Done()
		return "", ctx.Err()
	}, nil)

	task, err := m.submit(nil, &chat.Options{Question: "q"}, "q", false)
	if err != nil {
		t.Fatalf("submit 失败：%v", err)
	}
	<-started

	res := m.cancel(task.id)
	if res == nil {
		t.Fatal("取消运行中任务应返回任务")
	}
	info := res.info()
	if info["status"] != statusCancelled || info["error"] != "任务已取消" || info["finished_at"] == nil {
		t.Fatalf("运行中任务取消后 info 不对：%+v", info)
	}
	countAfterCancel := info["event_count"].(int)

	// 再次取消（已终态）不改状态、不追加事件
	m.cancel(task.id)
	task.mu.Lock()
	evs := task.eventsAfterLocked(0)
	task.mu.Unlock()
	if len(evs) != countAfterCancel {
		t.Fatalf("重复取消不应追加事件：原 %d，现 %d", countAfterCancel, len(evs))
	}
	last := evs[len(evs)-1].event
	if last["type"] != "error" || last["code"] != "cancelled" {
		t.Fatalf("终态事件应为 cancelled error：%+v", last)
	}
	cancelRequested, status := task.cancelState()
	if !cancelRequested || status != statusCancelled {
		t.Fatalf("cancelState 不对：%v %s", cancelRequested, status)
	}
}

func TestTTLAndMaxRetainedEviction(t *testing.T) {
	t.Run("TTL 过期淘汰", func(t *testing.T) {
		m := newTestManager(t, immediateRunner, func(c *taskManagerConfig) {
			c.ttlSeconds = 0.05
			c.maxRetained = 100
		})
		task, err := m.submit(nil, &chat.Options{Question: "q"}, "q", false)
		if err != nil {
			t.Fatalf("submit 失败：%v", err)
		}
		if !task.waitTerminal(time.Second) {
			t.Fatal("任务未结束")
		}
		time.Sleep(80 * time.Millisecond)
		if items := m.listTasks(); len(items) != 0 {
			t.Fatalf("超过 TTL 应被淘汰，实际仍有 %d 个任务", len(items))
		}
		if got := m.getTask(task.id, true); got != nil {
			t.Fatalf("过期任务应查不到，实际仍存在")
		}
	})

	t.Run("保留上限淘汰最老已完成任务", func(t *testing.T) {
		m := newTestManager(t, immediateRunner, func(c *taskManagerConfig) {
			c.ttlSeconds = 60
			c.maxRetained = 2
		})
		var ids []string
		for i := 0; i < 3; i++ {
			task, err := m.submit(nil, &chat.Options{Question: "q"}, "q", false)
			if err != nil {
				t.Fatalf("第 %d 个任务提交失败：%v", i, err)
			}
			if !task.waitTerminal(time.Second) {
				t.Fatalf("第 %d 个任务未结束", i)
			}
			ids = append(ids, task.id)
		}
		items := m.listTasks()
		if len(items) != 2 {
			t.Fatalf("max_retained=2 应只剩 2 个任务，实际 %d", len(items))
		}
		if items[0]["task_id"] != ids[1] || items[1]["task_id"] != ids[2] {
			t.Fatalf("应淘汰最老的 %s，实际保留 %v", ids[0], []any{items[0]["task_id"], items[1]["task_id"]})
		}
	})
}

func TestRunErrorEmitsProcessError(t *testing.T) {
	m := newTestManager(t, func(_ context.Context, _ *chat.Options, _ events.Sink) (string, error) {
		return "", errors.New("boom")
	}, nil)
	task, err := m.submit(nil, &chat.Options{Question: "q"}, "q", true)
	if err != nil {
		t.Fatalf("submit 失败：%v", err)
	}
	if !task.waitTerminal(time.Second) {
		t.Fatal("任务未结束")
	}
	info := task.info()
	if info["status"] != statusError || info["error"] != "boom" {
		t.Fatalf("错误任务 info 不对：%+v", info)
	}
	if info["started_at"] == nil || info["finished_at"] == nil {
		t.Fatalf("已执行任务应有 started_at/finished_at：%+v", info)
	}
	task.mu.Lock()
	evs := task.eventsAfterLocked(0)
	task.mu.Unlock()
	last := evs[len(evs)-1].event
	if last["type"] != "error" || last["error"] != "boom" || last["code"] != "process_error" {
		t.Fatalf("错误事件不对：%+v", last)
	}
}

// ---------- HTTP 路由 ----------

func TestTaskRoutesListGetCancel(t *testing.T) {
	saveHttpConfig(t)
	m := newTestManager(t, immediateRunner, nil)
	installTaskManager(t, m)

	task, err := m.submit(map[string]any{"session": "sess-a"}, &chat.Options{Question: "hi"}, "hi", false)
	if err != nil {
		t.Fatalf("submit 失败：%v", err)
	}
	if !task.waitTerminal(time.Second) {
		t.Fatal("任务未结束")
	}

	mux := http.NewServeMux()
	registerTaskRoutes(mux)

	// GET /tasks
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/tasks", nil))
	if rec.Code != 200 {
		t.Fatalf("GET /tasks 状态码应为 200，实际 %d body=%s", rec.Code, rec.Body.String())
	}
	body := decodeJSONBody(t, rec)
	if body["status"] != "ok" {
		t.Fatalf("GET /tasks 响应不对：%+v", body)
	}
	tasks, _ := body["tasks"].([]any)
	if len(tasks) != 1 {
		t.Fatalf("任务列表应有 1 项，实际 %d", len(tasks))
	}
	first, _ := tasks[0].(map[string]any)
	if first["task_id"] != task.id || first["session"] != "sess-a" || first["status"] != statusDone {
		t.Fatalf("任务列表项不对：%+v", first)
	}

	// GET /tasks/{id}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/tasks/"+task.id, nil))
	if rec.Code != 200 {
		t.Fatalf("GET /tasks/{id} 状态码应为 200，实际 %d body=%s", rec.Code, rec.Body.String())
	}
	info := decodeJSONBody(t, rec)
	if info["task_id"] != task.id || info["status"] != statusDone {
		t.Fatalf("GET /tasks/{id} 响应不对：%+v", info)
	}
	if _, ok := info["first_event_id"]; !ok {
		t.Fatalf("任务信息缺少 first_event_id：%+v", info)
	}

	// 404
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/tasks/task-404", nil))
	if rec.Code != 404 {
		t.Fatalf("不存在的任务应 404，实际 %d", rec.Code)
	}
	if body := decodeJSONBody(t, rec); body["code"] != "not_found" || body["error"] != "任务不存在" {
		t.Fatalf("404 响应不对：%+v", body)
	}

	// POST /tasks/{id}/cancel（已完成任务：终态不变，cancelled=false）
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/tasks/"+task.id+"/cancel", nil))
	if rec.Code != 200 {
		t.Fatalf("POST cancel 状态码应为 200，实际 %d body=%s", rec.Code, rec.Body.String())
	}
	cancelBody := decodeJSONBody(t, rec)
	if cancelBody["task_id"] != task.id || cancelBody["cancelled"] != false {
		t.Fatalf("已完成任务的 cancel 响应不对：%+v", cancelBody)
	}

	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/tasks/task-404/cancel", nil))
	if rec.Code != 404 {
		t.Fatalf("取消不存在的任务应 404，实际 %d", rec.Code)
	}
}

func TestTaskRouteCancelRunning(t *testing.T) {
	saveHttpConfig(t)
	started := make(chan struct{}, 1)
	m := newTestManager(t, func(ctx context.Context, _ *chat.Options, _ events.Sink) (string, error) {
		started <- struct{}{}
		<-ctx.Done()
		return "", ctx.Err()
	}, nil)
	installTaskManager(t, m)

	task, err := m.submit(nil, &chat.Options{Question: "q"}, "q", false)
	if err != nil {
		t.Fatalf("submit 失败：%v", err)
	}
	<-started

	mux := http.NewServeMux()
	registerTaskRoutes(mux)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/tasks/"+task.id+"/cancel", nil))
	if rec.Code != 200 {
		t.Fatalf("取消运行中任务应 200，实际 %d body=%s", rec.Code, rec.Body.String())
	}
	body := decodeJSONBody(t, rec)
	if body["status"] != statusCancelled || body["cancelled"] != true || body["error"] != "任务已取消" {
		t.Fatalf("取消运行中任务响应不对：%+v", body)
	}
}

func TestChatSyncSuccessAndError(t *testing.T) {
	saveHttpConfig(t)
	config.ChatSyncTimeout = 2

	t.Run("成功聚合文本", func(t *testing.T) {
		m := newTestManager(t, func(_ context.Context, _ *chat.Options, sink events.Sink) (string, error) {
			sink.Emit(map[string]any{"t": "content", "content": "hello"})
			sink.Emit(map[string]any{"t": "log", "text": "!"})
			sink.Emit(map[string]any{"t": "reasoning", "content": "?"})
			return "hello", nil
		}, nil)
		installTaskManager(t, m)

		mux := http.NewServeMux()
		mux.HandleFunc("/chat", withAccess(handlerChat))
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/chat", strings.NewReader(`{"question":"你好"}`))
		mux.ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Fatalf("/chat 应 200，实际 %d body=%s", rec.Code, rec.Body.String())
		}
		body := decodeJSONBody(t, rec)
		if body["status"] != "ok" {
			t.Fatalf("/chat 响应 status 不对：%+v", body)
		}
		result, _ := body["result"].(map[string]any)
		if result["question"] != "你好" || result["reply"] != "hello!?" || result["error"] != nil {
			t.Fatalf("/chat result 不对：%+v", result)
		}
		if id, _ := result["task_id"].(string); id == "" {
			t.Fatalf("/chat result 应带 task_id：%+v", result)
		}
	})

	t.Run("任务失败返回 error 文本", func(t *testing.T) {
		m := newTestManager(t, func(_ context.Context, _ *chat.Options, _ events.Sink) (string, error) {
			return "", errors.New("boom")
		}, nil)
		installTaskManager(t, m)

		mux := http.NewServeMux()
		mux.HandleFunc("/chat", withAccess(handlerChat))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/chat", strings.NewReader(`{"question":"hi"}`)))
		if rec.Code != 200 {
			t.Fatalf("/chat 任务失败仍应 200，实际 %d body=%s", rec.Code, rec.Body.String())
		}
		body := decodeJSONBody(t, rec)
		result, _ := body["result"].(map[string]any)
		if result["error"] != "boom" {
			t.Fatalf("/chat 失败 result.error 应为 boom：%+v", result)
		}
		taskID, _ := result["task_id"].(string)
		info := m.getTask(taskID, false).info()
		if info["status"] != statusError || info["error"] != "boom" {
			t.Fatalf("任务 info 应为 error：%+v", info)
		}
	})
}

func TestChatSyncTimeout(t *testing.T) {
	saveHttpConfig(t)
	config.ChatSyncTimeout = 0.05

	m := newTestManager(t, func(ctx context.Context, _ *chat.Options, _ events.Sink) (string, error) {
		<-ctx.Done()
		return "", ctx.Err()
	}, nil)
	installTaskManager(t, m)

	mux := http.NewServeMux()
	mux.HandleFunc("/chat", withAccess(handlerChat))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/chat", strings.NewReader(`{"question":"slow"}`)))
	if rec.Code != 504 {
		t.Fatalf("同步超时应 504，实际 %d body=%s", rec.Code, rec.Body.String())
	}
	body := decodeJSONBody(t, rec)
	if body["code"] != "timeout" || body["error"] != "请求超时" {
		t.Fatalf("超时响应不对：%+v", body)
	}
	items := m.listTasks()
	if len(items) != 1 {
		t.Fatalf("超时后应保留 1 个任务记录，实际 %d", len(items))
	}
	if items[0]["status"] != statusCancelled || items[0]["error"] != "任务已取消" {
		t.Fatalf("超时任务应被取消：%+v", items[0])
	}
}

func TestChatStreamResumeAndErrors(t *testing.T) {
	saveHttpConfig(t)
	m := newTestManager(t, func(_ context.Context, _ *chat.Options, sink events.Sink) (string, error) {
		sink.Emit(map[string]any{"t": "content", "content": "hi"})
		return "hi", nil
	}, nil)
	installTaskManager(t, m)

	task, err := m.submit(nil, &chat.Options{Question: "q"}, "q", false)
	if err != nil {
		t.Fatalf("submit 失败：%v", err)
	}
	if !task.waitTerminal(time.Second) {
		t.Fatal("任务未结束")
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/chat/stream", withAccess(handlerStream))

	// POST {"task_id": ...} 续传
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/chat/stream", strings.NewReader(`{"task_id":"`+task.id+`"}`))
	mux.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("续传应 200，实际 %d body=%s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("X-Task-Id"); got != task.id {
		t.Fatalf("X-Task-Id 应为 %s，实际 %q", task.id, got)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("Content-Type 应为 text/event-stream，实际 %q", ct)
	}
	chunks := parseSSEChunks(rec.Body.String())
	if got := sseTypes(chunks); len(got) != 3 || got[0] != "start" || got[1] != "content" || got[2] != "done" {
		t.Fatalf("续传事件类型不对：%v", got)
	}
	if got := sseIDs(chunks); len(got) != 3 || got[0] != 1 || got[2] != 3 {
		t.Fatalf("续传事件 id 不对：%v", got)
	}

	// POST 带 Last-Event-ID：只补发之后的事件
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/chat/stream", strings.NewReader(`{"task_id":"`+task.id+`"}`))
	req.Header.Set("Last-Event-ID", "2")
	mux.ServeHTTP(rec, req)
	chunks = parseSSEChunks(rec.Body.String())
	if got := sseIDs(chunks); len(got) != 1 || got[0] != 3 {
		t.Fatalf("Last-Event-ID=2 续传应只有 id=3，实际 %v", got)
	}

	// GET ?task_id=... 续传
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/chat/stream?task_id="+task.id, nil)
	mux.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("GET 续传应 200，实际 %d body=%s", rec.Code, rec.Body.String())
	}
	if got := sseTypes(parseSSEChunks(rec.Body.String())); len(got) != 3 || got[0] != "start" {
		t.Fatalf("GET 续传事件不对：%v", got)
	}

	// GET 缺 task_id → 400
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/chat/stream", nil))
	if rec.Code != 400 {
		t.Fatalf("GET 缺 task_id 应 400，实际 %d", rec.Code)
	}
	if body := decodeJSONBody(t, rec); body["code"] != "bad_request" {
		t.Fatalf("GET 缺 task_id 响应不对：%+v", body)
	}

	// 不存在的 task_id → 404（POST / GET）
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/chat/stream", strings.NewReader(`{"task_id":"task-999"}`)))
	if rec.Code != 404 {
		t.Fatalf("POST 不存在任务应 404，实际 %d", rec.Code)
	}
	if body := decodeJSONBody(t, rec); body["code"] != "not_found" {
		t.Fatalf("POST 404 响应不对：%+v", body)
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/chat/stream?task_id=task-999", nil))
	if rec.Code != 404 {
		t.Fatalf("GET 不存在任务应 404，实际 %d", rec.Code)
	}

	// 新提交：POST {"question": ...}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/chat/stream", strings.NewReader(`{"question":"hi"}`)))
	if rec.Code != 200 {
		t.Fatalf("新流式对话应 200，实际 %d body=%s", rec.Code, rec.Body.String())
	}
	newID := rec.Header().Get("X-Task-Id")
	if newID == "" {
		t.Fatal("新任务应返回 X-Task-Id")
	}
	chunks = parseSSEChunks(rec.Body.String())
	if got := sseTypes(chunks); len(got) != 3 || got[0] != "start" || got[2] != "done" {
		t.Fatalf("新任务事件不对：%v", got)
	}
	for _, c := range chunks {
		if c.event["task_id"] != newID {
			t.Fatalf("新任务事件 task_id 应为 %s：%+v", newID, c.event)
		}
	}
}

func TestInterjectTaskIDRouting(t *testing.T) {
	saveHttpConfig(t)
	turn := interject.Begin("sess-1")
	turn.SetTaskID("task-9")
	defer turn.End()

	rec := httptest.NewRecorder()
	handlerInterjectStatus(rec, httptest.NewRequest(http.MethodGet, "/interject/status?task_id=task-9", nil))
	if rec.Code != 200 {
		t.Fatalf("/interject/status 应 200，实际 %d", rec.Code)
	}
	body := decodeJSONBody(t, rec)
	if body["turn_id"] != turn.ID || body["task_id"] != "task-9" || body["session"] != "sess-1" {
		t.Fatalf("/interject/status 按 task_id 定位不对：%+v", body)
	}

	// 无参数：返回最近活跃轮次与空字段缺省
	rec = httptest.NewRecorder()
	handlerInterjectStatus(rec, httptest.NewRequest(http.MethodGet, "/interject/status", nil))
	body = decodeJSONBody(t, rec)
	if body["turn_id"] != turn.ID || body["task_id"] != "task-9" {
		t.Fatalf("/interject/status 默认目标不对：%+v", body)
	}

	// /interject 用 task_id 定位轮次
	rec = httptest.NewRecorder()
	handlerInterject(rec, httptest.NewRequest(http.MethodPost, "/interject",
		strings.NewReader(`{"text":"改个方向","task_id":"task-9"}`)))
	if rec.Code != 200 {
		t.Fatalf("/interject 按 task_id 递进应 200，实际 %d body=%s", rec.Code, rec.Body.String())
	}
	body = decodeJSONBody(t, rec)
	if body["turn_id"] != turn.ID || body["status"] == "idle" {
		t.Fatalf("/interject 未定位到 task 对应轮次：%+v", body)
	}

	// 显式 task_id 未命中时不回落到最近轮次（对齐 Python _pick_turn）
	rec = httptest.NewRecorder()
	handlerInterject(rec, httptest.NewRequest(http.MethodPost, "/interject",
		strings.NewReader(`{"text":"乱投","task_id":"task-404"}`)))
	if rec.Code != 409 {
		t.Fatalf("/interject 未知 task_id 应 409 idle，实际 %d body=%s", rec.Code, rec.Body.String())
	}
}
