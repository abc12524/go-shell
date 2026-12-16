package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"go-shell/internal/chat"
	"go-shell/internal/config"
	"go-shell/internal/events"
	"go-shell/internal/interject"
)

// ===== 异步任务 / 有界队列 / 事件 ring buffer + SSE 续传 =====
//
// 对应 shell-tool server/api.py 的 Task / TaskManager / _task_sse_generator：
// 每次 /chat 或 /chat/stream 提交一个 Task（queued → running → done/error/cancelled），
// 由固定 worker goroutine 直接跑 chat.RunTurn（单进程引擎，不再 fork 子进程）。
// 事件写入每任务有界 ring buffer（单调递增 event id），SSE 连接只读 buffer，
// 支持 Last-Event-ID 断线续传，客户端断开默认不影响任务继续执行。

const (
	statusQueued    = "queued"
	statusRunning   = "running"
	statusDone      = "done"
	statusError     = "error"
	statusCancelled = "cancelled"
)

var errTaskQueueFull = errors.New("任务队列已满，请稍后重试")

func isTerminalStatus(status string) bool {
	return status == statusDone || status == statusError || status == statusCancelled
}

func cancelledEventFields() map[string]any {
	return map[string]any{"error": "任务已取消", "code": "cancelled"}
}

func timeToUnix(t time.Time) float64 {
	return float64(t.UnixNano()) / 1e9
}

// ---------- 事件 ring buffer ----------

type taskEvent struct {
	id    int64
	event map[string]any
}

// eventRing 有界环形缓冲：容量满了覆盖最旧事件，保持事件按 id 递增顺序。
type eventRing struct {
	buf  []taskEvent
	head int
	size int
	max  int
}

func newEventRing(max int) *eventRing {
	if max < 1 {
		max = 1
	}
	return &eventRing{max: max}
}

func (r *eventRing) push(ev taskEvent) {
	if r.size < r.max {
		r.buf = append(r.buf, ev)
		r.size++
		return
	}
	r.buf[r.head] = ev
	r.head = (r.head + 1) % r.max
}

func (r *eventRing) at(i int) taskEvent {
	return r.buf[(r.head+i)%r.max]
}

func (r *eventRing) count() int { return r.size }

func (r *eventRing) firstID() int64 {
	if r.size == 0 {
		return 0
	}
	return r.at(0).id
}

func (r *eventRing) after(cursor int64) []taskEvent {
	var out []taskEvent
	for i := 0; i < r.size; i++ {
		e := r.at(i)
		if e.id > cursor {
			out = append(out, taskEvent{id: e.id, event: cloneEvent(e.event)})
		}
	}
	return out
}

func cloneEvent(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// ---------- Task ----------

// Task 一个 HTTP 对话任务/回合，同时实现 events.Sink（TaskSink）。
// 生命周期 queued → running → done/error/cancelled。
type Task struct {
	id         string
	data       map[string]any
	opts       *chat.Options
	question   string
	session    string
	captureTxt bool

	mu              sync.Mutex
	events          *eventRing
	nextEventID     int64
	lastEventID     int64
	status          string
	createdAt       time.Time
	startedAt       time.Time
	finishedAt      time.Time
	errText         string
	cancelRequested bool
	cancelFn        context.CancelFunc
	textParts       []string
	notify          chan struct{}
}

var _ events.Sink = (*Task)(nil)

func newTask(id string, data map[string]any, opts *chat.Options, question, session string, captureText bool, maxEvents int) *Task {
	if maxEvents < 1 {
		maxEvents = 1
	}
	t := &Task{
		id:          id,
		data:        data,
		opts:        opts,
		question:    question,
		session:     session,
		captureTxt:  captureText,
		events:      newEventRing(maxEvents),
		nextEventID: 1,
		status:      statusQueued,
		createdAt:   time.Now(),
		notify:      make(chan struct{}),
	}
	t.mu.Lock()
	t.emitTypeLocked("start", nil)
	t.mu.Unlock()
	return t
}

func (t *Task) isTerminalLocked() bool {
	return isTerminalStatus(t.status)
}

func (t *Task) isTerminal() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.isTerminalLocked()
}

func (t *Task) broadcastLocked() {
	close(t.notify)
	t.notify = make(chan struct{})
}

// emitLockedEvent 写入事件（附加 task_id、分配单调递增 id、累积聚合文本、通知等待方）。
// 调用方需持有 t.mu。
func (t *Task) emitLockedEvent(ev map[string]any) int64 {
	ev["task_id"] = t.id
	eid := t.nextEventID
	t.nextEventID++
	t.events.push(taskEvent{id: eid, event: ev})
	t.lastEventID = eid
	if t.captureTxt {
		switch ev["type"] {
		case "content", "reasoning":
			if s, ok := ev["content"].(string); ok {
				t.textParts = append(t.textParts, s)
			}
		case "log":
			if s, ok := ev["text"].(string); ok {
				t.textParts = append(t.textParts, s)
			}
		}
	}
	t.broadcastLocked()
	return eid
}

func (t *Task) emitTypeLocked(eventType string, fields map[string]any) int64 {
	ev := make(map[string]any, len(fields)+2)
	ev["type"] = eventType
	for k, v := range fields {
		ev[k] = v
	}
	return t.emitLockedEvent(ev)
}

// Emit 实现 events.Sink：把引擎语义事件（t=kind）转成任务事件（type=kind + task_id）。
// 任务进入终态后不再接收事件。
func (t *Task) Emit(evt map[string]any) {
	if evt == nil {
		return
	}
	kind, _ := evt["t"].(string)
	if kind == "" {
		kind, _ = evt["type"].(string)
	}
	payload := make(map[string]any, len(evt)+2)
	if kind != "" {
		payload["type"] = kind
	}
	for k, v := range evt {
		if k == "t" || k == "type" {
			continue
		}
		payload[k] = v
	}
	sessionID := ""
	if kind == "session" {
		if id, ok := evt["id"].(string); ok {
			sessionID = id
		}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if sessionID != "" {
		t.session = sessionID
	}
	if t.isTerminalLocked() {
		return
	}
	t.emitLockedEvent(payload)
}

func (t *Task) markRunning() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.isTerminalLocked() || t.cancelRequested {
		return false
	}
	t.status = statusRunning
	t.startedAt = time.Now()
	t.broadcastLocked()
	return true
}

func (t *Task) setCancelFn(cancel context.CancelFunc) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.cancelFn = cancel
	return t.cancelRequested || t.isTerminalLocked()
}

func (t *Task) finish(status, eventType string, fields map[string]any, errorText string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.isTerminalLocked() {
		return false
	}
	t.status = status
	t.finishedAt = time.Now()
	t.errText = errorText
	if eventType != "" {
		t.emitTypeLocked(eventType, fields)
	} else {
		t.broadcastLocked()
	}
	return true
}

func (t *Task) terminalState() (bool, time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.isTerminalLocked(), t.finishedAt
}

func (t *Task) cancelState() (bool, string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.cancelRequested, t.status
}

func (t *Task) eventsAfterLocked(cursor int64) []taskEvent {
	return t.events.after(cursor)
}

// info 任务描述（字段与 Python Task.info() 对齐；未开始/未结束/无错误为 null）。
func (t *Task) info() map[string]any {
	t.mu.Lock()
	defer t.mu.Unlock()
	firstID := int64(0)
	if t.events.count() > 0 {
		firstID = t.events.firstID()
	}
	var started any
	if !t.startedAt.IsZero() {
		started = timeToUnix(t.startedAt)
	}
	var finished any
	if !t.finishedAt.IsZero() {
		finished = timeToUnix(t.finishedAt)
	}
	var errVal any
	if t.errText != "" {
		errVal = t.errText
	}
	return map[string]any{
		"task_id":        t.id,
		"status":         t.status,
		"session":        t.session,
		"created_at":     timeToUnix(t.createdAt),
		"started_at":     started,
		"finished_at":    finished,
		"last_event_id":  t.lastEventID,
		"first_event_id": firstID,
		"event_count":    t.events.count(),
		"error":          errVal,
	}
}

// waitTerminal 等待任务进入终态，超时返回 false（若超时瞬间恰好进入终态算成功）。
func (t *Task) waitTerminal(timeout time.Duration) bool {
	t.mu.Lock()
	if t.isTerminalLocked() {
		t.mu.Unlock()
		return true
	}
	if timeout <= 0 {
		t.mu.Unlock()
		return false
	}
	notify := t.notify
	t.mu.Unlock()

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case <-notify:
			t.mu.Lock()
			if t.isTerminalLocked() {
				t.mu.Unlock()
				return true
			}
			notify = t.notify
			t.mu.Unlock()
		case <-timer.C:
			t.mu.Lock()
			defer t.mu.Unlock()
			return t.isTerminalLocked()
		}
	}
}

func (t *Task) chatResult() (status, reply, errText, id string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.status, strings.Join(t.textParts, ""), t.errText, t.id
}

// ---------- TaskManager ----------

type taskRunFunc func(ctx context.Context, opts *chat.Options, sink events.Sink) (string, error)

func defaultTaskRunner(ctx context.Context, opts *chat.Options, sink events.Sink) (string, error) {
	return chat.RunTurn(ctx, opts, sink)
}

type taskManagerConfig struct {
	maxWorkers           int
	maxQueue             int
	eventBuffer          int
	ttlSeconds           float64
	maxRetained          int
	continueOnDisconnect bool
	runner               taskRunFunc
}

// TaskManager 有界队列 + 固定 worker 池 + 已完成任务 TTL/数量淘汰。
type TaskManager struct {
	mu                   sync.Mutex
	tasks                map[string]*Task
	order                []string
	queue                chan *Task
	maxWorkers           int
	maxQueue             int
	eventBuffer          int
	ttl                  time.Duration
	maxRetained          int
	continueOnDisconnect bool
	runner               taskRunFunc
	seq                  int64
	stop                 chan struct{}
	stopOnce             sync.Once
}

func newTaskManager(cfg taskManagerConfig) *TaskManager {
	if cfg.maxWorkers <= 0 {
		cfg.maxWorkers = 2
	}
	if cfg.maxQueue <= 0 {
		cfg.maxQueue = 16
	}
	if cfg.eventBuffer <= 0 {
		cfg.eventBuffer = 2000
	}
	if cfg.eventBuffer < 1 {
		cfg.eventBuffer = 1
	}
	if cfg.ttlSeconds <= 0 {
		cfg.ttlSeconds = 1800
	}
	if cfg.maxRetained <= 0 {
		cfg.maxRetained = 100
	}
	if cfg.runner == nil {
		cfg.runner = defaultTaskRunner
	}
	m := &TaskManager{
		tasks:                map[string]*Task{},
		queue:                make(chan *Task, cfg.maxQueue),
		maxWorkers:           cfg.maxWorkers,
		maxQueue:             cfg.maxQueue,
		eventBuffer:          cfg.eventBuffer,
		ttl:                  time.Duration(cfg.ttlSeconds * float64(time.Second)),
		maxRetained:          cfg.maxRetained,
		continueOnDisconnect: cfg.continueOnDisconnect,
		runner:               cfg.runner,
		stop:                 make(chan struct{}),
	}
	for i := 0; i < m.maxWorkers; i++ {
		go m.worker()
	}
	return m
}

func newTaskManagerFromConfig() *TaskManager {
	return newTaskManager(taskManagerConfig{
		maxWorkers:           config.TaskMaxWorkers,
		maxQueue:             config.TaskMaxQueue,
		eventBuffer:          config.TaskEventBuffer,
		ttlSeconds:           config.TaskTTLSeconds,
		maxRetained:          config.TaskMaxRetained,
		continueOnDisconnect: config.TaskContinueOnDisconnect,
		runner:               defaultTaskRunner,
	})
}

// taskManager 全局任务管理器；Run 启动时按加载后的配置重建，测试可直接替换。
var taskManager = newTaskManager(taskManagerConfig{
	maxWorkers:           2,
	maxQueue:             16,
	eventBuffer:          2000,
	ttlSeconds:           1800,
	maxRetained:          100,
	continueOnDisconnect: true,
	runner:               defaultTaskRunner,
})

func (m *TaskManager) shutdown() {
	m.stopOnce.Do(func() { close(m.stop) })
}

func (m *TaskManager) removeOrderLocked(tid string) {
	for i, id := range m.order {
		if id == tid {
			m.order = append(m.order[:i], m.order[i+1:]...)
			return
		}
	}
}

// evictLocked 淘汰过期完成任务；pruneRetained 为 true 时同时为即将新增的任务腾出
// 保留名额（len >= maxRetained 时淘汰最老已完成任务）。调用方需持有 m.mu。
func (m *TaskManager) evictLocked(pruneRetained bool) {
	now := time.Now()
	for _, tid := range append([]string(nil), m.order...) {
		task := m.tasks[tid]
		if task == nil {
			m.removeOrderLocked(tid)
			continue
		}
		terminal, finishedAt := task.terminalState()
		if terminal && !finishedAt.IsZero() && now.Sub(finishedAt) > m.ttl {
			delete(m.tasks, tid)
			m.removeOrderLocked(tid)
		}
	}
	for pruneRetained && len(m.tasks) >= m.maxRetained {
		victim := ""
		for _, tid := range m.order {
			task := m.tasks[tid]
			if task == nil {
				victim = tid
				break
			}
			terminal, _ := task.terminalState()
			if terminal {
				victim = tid
				break
			}
		}
		if victim == "" {
			break
		}
		delete(m.tasks, victim)
		m.removeOrderLocked(victim)
	}
}

// submit 提交任务；排队数达到上限返回 errTaskQueueFull。
func (m *TaskManager) submit(data map[string]any, opts *chat.Options, question string, captureText bool) (*Task, error) {
	var dataCopy map[string]any
	if data != nil {
		dataCopy = make(map[string]any, len(data))
		for k, v := range data {
			dataCopy[k] = v
		}
	}
	if opts == nil {
		opts = &chat.Options{Question: question}
	}
	session := ""
	if s, ok := dataCopy["session"].(string); ok {
		session = s
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	m.evictLocked(true)
	if len(m.queue) >= m.maxQueue {
		return nil, errTaskQueueFull
	}
	m.seq++
	taskID := fmt.Sprintf("task-%d", m.seq)
	task := newTask(taskID, dataCopy, opts, question, session, captureText, m.eventBuffer)
	m.tasks[taskID] = task
	m.order = append(m.order, taskID)
	select {
	case m.queue <- task:
		return task, nil
	default:
		delete(m.tasks, taskID)
		m.removeOrderLocked(taskID)
		return nil, errTaskQueueFull
	}
}

func (m *TaskManager) getTask(taskID string, cleanup bool) *Task {
	m.mu.Lock()
	defer m.mu.Unlock()
	if cleanup {
		m.evictLocked(false)
	}
	return m.tasks[taskID]
}

func (m *TaskManager) listTasks() []map[string]any {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.evictLocked(false)
	items := make([]map[string]any, 0, len(m.order))
	for _, tid := range m.order {
		if task := m.tasks[tid]; task != nil {
			items = append(items, task.info())
		}
	}
	return items
}

func (m *TaskManager) cancel(taskID string) *Task {
	task := m.getTask(taskID, false)
	if task == nil {
		return nil
	}
	task.mu.Lock()
	if task.isTerminalLocked() {
		task.mu.Unlock()
		return task
	}
	task.cancelRequested = true
	cancelFn := task.cancelFn
	task.mu.Unlock()

	if cancelFn != nil {
		cancelFn()
	}
	task.finish(statusCancelled, "error", cancelledEventFields(), "任务已取消")
	return task
}

func (m *TaskManager) worker() {
	for {
		select {
		case <-m.stop:
			return
		case task := <-m.queue:
			m.runTask(task)
		}
	}
}

func (m *TaskManager) runTask(task *Task) {
	defer func() {
		if r := recover(); r != nil {
			task.finish(statusError, "error",
				map[string]any{"error": fmt.Sprintf("任务执行异常：%v", r), "code": "internal"},
				fmt.Sprintf("%v", r))
		}
	}()
	if !task.markRunning() {
		if !task.isTerminal() {
			task.finish(statusCancelled, "error", cancelledEventFields(), "任务已取消")
		}
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if task.setCancelFn(cancel) {
		cancel()
		task.finish(statusCancelled, "error", cancelledEventFields(), "任务已取消")
		return
	}
	ctx = interject.WithTaskID(ctx, task.id)
	_, err := m.runner(ctx, task.opts, task)
	if err != nil {
		if task.isTerminal() {
			return
		}
		if ctx.Err() != nil {
			task.finish(statusCancelled, "error", cancelledEventFields(), "任务已取消")
			return
		}
		task.finish(statusError, "error",
			map[string]any{"error": err.Error(), "code": "process_error"}, err.Error())
		return
	}
	task.finish(statusDone, "done", nil, "")
}

// ---------- SSE 生成 ----------

func formatSSEEvent(id int64, payload map[string]any) string {
	b, _ := json.Marshal(payload)
	return fmt.Sprintf("id: %d\ndata: %s\n\n", id, b)
}

func formatSSEData(payload map[string]any) string {
	b, _ := json.Marshal(payload)
	return "data: " + string(b) + "\n\n"
}

// parseLastEventID 取续传游标：Last-Event-ID 请求头 > 查询参数 last_event_id >
// POST 请求体 last_event_id（非法或非正数按 0）。
func parseLastEventID(r *http.Request, body map[string]any) int64 {
	raw := ""
	if r != nil {
		raw = strings.TrimSpace(r.Header.Get("Last-Event-ID"))
		if raw == "" {
			raw = strings.TrimSpace(r.URL.Query().Get("last_event_id"))
		}
	}
	if raw == "" && body != nil {
		if v, ok := body["last_event_id"]; ok && v != nil {
			switch n := v.(type) {
			case string:
				raw = strings.TrimSpace(n)
			case int:
				raw = strconv.Itoa(n)
			case int64:
				raw = strconv.FormatInt(n, 10)
			case float64:
				raw = strconv.FormatFloat(n, 'f', -1, 64)
			default:
				raw = strings.TrimSpace(fmt.Sprint(n))
			}
		}
	}
	if raw == "" {
		return 0
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || v <= 0 {
		return 0
	}
	return v
}

func sseHeartbeatDuration() time.Duration {
	v := config.SSEHeartbeatInterval
	if v <= 0 {
		v = 15
	}
	return time.Duration(v * float64(time.Second))
}

func chatSyncTimeout() time.Duration {
	v := config.ChatSyncTimeout
	if v <= 0 {
		v = 120
	}
	return time.Duration(v * float64(time.Second))
}

// streamEvents 从任务 ring buffer 读取事件生成 SSE；支持 Last-Event-ID 重放后实时推送。
// 对应 Python _task_sse_generator：无新事件时按 heartbeat 发 ": heartbeat" 注释保活；
// 检测到缓冲区丢弃缺口时发一次 warning 事件；任务终态且事件发完后结束。
func (m *TaskManager) streamEvents(ctx context.Context, task *Task, lastEventID int64, heartbeat time.Duration, write func(string) error) {
	if ctx == nil {
		ctx = context.Background()
	}
	cursor := lastEventID
	if cursor < 0 {
		cursor = 0
	}
	if heartbeat <= 0 {
		heartbeat = 15 * time.Second
	}
	sentGapWarning := false

loop:
	for {
		if ctx.Err() != nil {
			break
		}
		task.mu.Lock()
		hasEvents := task.events.count() > 0
		firstID := int64(0)
		if hasEvents {
			firstID = task.events.firstID()
		}
		gap := !sentGapWarning && hasEvents && firstID > cursor+1
		var pending []taskEvent
		if !gap {
			pending = task.eventsAfterLocked(cursor)
		}
		terminal := task.isTerminalLocked()
		notify := task.notify
		task.mu.Unlock()

		if gap {
			sentGapWarning = true
			warn := map[string]any{
				"type":    "warning",
				"message": "部分早期事件已因缓冲区上限被丢弃，无法重放",
				"code":    "events_missed",
				"task_id": task.id,
			}
			if err := write(formatSSEData(warn)); err != nil {
				break
			}
			continue
		}
		if len(pending) > 0 {
			for _, pe := range pending {
				if err := write(formatSSEEvent(pe.id, pe.event)); err != nil {
					break loop
				}
				cursor = pe.id
			}
			continue
		}
		if terminal {
			break
		}

		timer := time.NewTimer(heartbeat)
		select {
		case <-notify:
			timer.Stop()
			continue
		case <-timer.C:
			// 与 Python 一致：超时后再确认一次有没有新事件 / 是否已终态
			task.mu.Lock()
			pendingNow := task.eventsAfterLocked(cursor)
			terminalNow := task.isTerminalLocked()
			task.mu.Unlock()
			if len(pendingNow) > 0 {
				continue
			}
			if terminalNow {
				break loop
			}
			if err := write(": heartbeat\n\n"); err != nil {
				break loop
			}
		case <-ctx.Done():
			timer.Stop()
			break loop
		}
	}
	if !m.continueOnDisconnect {
		m.cancel(task.id)
	}
}

// serveSSE 写出 SSE 响应（含任务头与 id 行）；断线续传由 lastEventID 决定。
func (m *TaskManager) serveSSE(w http.ResponseWriter, r *http.Request, task *Task, lastEventID int64) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeJSON(w, 500, map[string]any{"status": "error", "error": "streaming unsupported", "code": "internal"})
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Task-Id", task.id)
	w.WriteHeader(http.StatusOK)
	flusher.Flush()
	write := func(chunk string) error {
		if _, err := io.WriteString(w, chunk); err != nil {
			return err
		}
		flusher.Flush()
		return nil
	}
	m.streamEvents(r.Context(), task, lastEventID, sseHeartbeatDuration(), write)
}
