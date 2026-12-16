package chat

import (
	"reflect"
	"testing"
)

func TestParseArgsTodoActions(t *testing.T) {
	cases := []struct {
		name   string
		args   []string
		action string
		params []string
	}{
		{"default list", []string{"--todo"}, "list", nil},
		{"short list", []string{"-T"}, "list", nil},
		{"long list", []string{"--todo-list"}, "list", nil},
		{"list action", []string{"--todo", "list"}, "list", nil},
		{"add", []string{"--todo", "add", "buy", "milk"}, "add", []string{"buy milk"}},
		{"add with dash text", []string{"--todo", "add", "-x", "foo"}, "add", []string{"-x foo"}},
		{"todo-add flag", []string{"--todo-add", "one", "two"}, "add", []string{"one two"}},
		{"delete", []string{"--todo", "delete", "3"}, "delete", []string{"3"}},
		{"remove alias", []string{"--todo", "remove", "#2"}, "delete", []string{"#2"}},
		{"del alias", []string{"--todo", "del", "7"}, "delete", []string{"7"}},
		{"todo-delete flag", []string{"--todo-delete", "4"}, "delete", []string{"4"}},
		{"content", []string{"--todo", "content", "5", "new", "text"}, "content", []string{"5", "new text"}},
		{"status", []string{"--todo", "status", "5", "done"}, "status", []string{"5", "done"}},
		{"set-status", []string{"--todo", "set-status", "5", "in_progress"}, "status", []string{"5", "in_progress"}},
		{"done alias", []string{"--todo", "done", "1"}, "done", []string{"1"}},
		{"complete alias", []string{"--todo", "complete", "1"}, "done", []string{"1"}},
		{"completed alias", []string{"--todo", "completed", "1"}, "done", []string{"1"}},
		{"cancel alias", []string{"--todo", "cancel", "1"}, "cancelled", []string{"1"}},
		{"canceled alias", []string{"--todo", "canceled", "1"}, "cancelled", []string{"1"}},
		{"pending alias", []string{"--todo", "pending", "1"}, "pending", []string{"1"}},
		{"todo alias", []string{"--todo", "todo", "1"}, "pending", []string{"1"}},
		{"progress alias", []string{"--todo", "progress", "1"}, "in_progress", []string{"1"}},
		{"doing alias", []string{"--todo", "doing", "1"}, "in_progress", []string{"1"}},
		{"update action", []string{"--todo", "update", "2", "done"}, "update", []string{"2", "done"}},
		{"update content words", []string{"--todo", "update", "2", "content", "hello", "world"}, "update", []string{"2", "content", "hello", "world"}},
		{"todo-update flag", []string{"--todo-update", "2", "hello"}, "update", []string{"2", "hello"}},
		{"stops at option", []string{"--todo", "add", "buy", "milk", "-s", "sess"}, "add", []string{"buy milk"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			opts, errMsg := ParseArgs(tc.args)
			if errMsg != "" {
				t.Fatalf("unexpected error: %s", errMsg)
			}
			if opts.TodoAction == nil {
				t.Fatalf("TodoAction nil")
			}
			if opts.TodoAction.Action != tc.action {
				t.Fatalf("action=%q want %q", opts.TodoAction.Action, tc.action)
			}
			if !reflect.DeepEqual(opts.TodoAction.Params, tc.params) {
				t.Fatalf("params=%#v want %#v", opts.TodoAction.Params, tc.params)
			}
		})
	}
}

func TestParseArgsTodoStopsAtOptionAndKeepsSession(t *testing.T) {
	opts, errMsg := ParseArgs([]string{"-s", "sess", "--todo", "add", "buy", "milk"})
	if errMsg != "" {
		t.Fatalf("unexpected error: %s", errMsg)
	}
	if opts.SessionID != "sess" {
		t.Fatalf("session=%q want sess", opts.SessionID)
	}
	if opts.TodoAction == nil || opts.TodoAction.Action != "add" ||
		!reflect.DeepEqual(opts.TodoAction.Params, []string{"buy milk"}) {
		t.Fatalf("unexpected todo action: %#v", opts.TodoAction)
	}
	if opts.Question != "" {
		t.Fatalf("question=%q want empty", opts.Question)
	}
}

func TestParseArgsTodoMissingArgs(t *testing.T) {
	cases := []struct {
		args []string
		want string
	}{
		{[]string{"--todo-add"}, "--todo-add 需要待办内容"},
		{[]string{"--todo", "add"}, "--todo add 需要待办内容"},
		{[]string{"--todo-update", "1"}, "--todo-update 需要 <编号> <状态|内容>"},
		{[]string{"--todo", "update", "1"}, "--todo update 需要 <编号> <状态|内容>"},
		{[]string{"--todo-delete"}, "--todo-delete 需要 <编号>"},
		{[]string{"--todo", "delete"}, "--todo delete 需要 <编号>"},
		{[]string{"--todo", "content", "1"}, "--todo content 需要 <编号> <内容>"},
		{[]string{"--todo", "status", "1"}, "--todo status 需要 <编号> <状态>"},
		{[]string{"--todo", "done"}, "--todo done 需要 <编号>"},
	}
	for _, tc := range cases {
		_, errMsg := ParseArgs(tc.args)
		if errMsg != tc.want {
			t.Errorf("args=%v err=%q want %q", tc.args, errMsg, tc.want)
		}
	}
}

func TestParseArgsSummaryActions(t *testing.T) {
	cases := []struct {
		name   string
		args   []string
		action string
		params []string
	}{
		{"default get", []string{"--summary"}, "get", nil},
		{"get", []string{"--summary", "get"}, "get", nil},
		{"view version", []string{"--summary", "view", "#2"}, "get", []string{"#2"}},
		{"show version", []string{"--summary", "show", "3"}, "get", []string{"3"}},
		{"bare version", []string{"--summary", "2"}, "get", []string{"2"}},
		{"bare hash version", []string{"--summary", "#3"}, "get", []string{"#3"}},
		{"summary-get flag", []string{"--summary-get"}, "get", nil},
		{"summary-get version", []string{"--summary-get", "#4"}, "get", []string{"#4"}},
		{"edit", []string{"--summary", "edit"}, "edit", nil},
		{"summary-edit flag", []string{"--summary-edit"}, "edit", nil},
		{"set", []string{"--summary", "set", "hello", "world"}, "set", []string{"hello world"}},
		{"summary-set flag", []string{"--summary-set", "goodbye"}, "set", []string{"goodbye"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			opts, errMsg := ParseArgs(tc.args)
			if errMsg != "" {
				t.Fatalf("unexpected error: %s", errMsg)
			}
			if opts.SummaryAction == nil {
				t.Fatalf("SummaryAction nil")
			}
			if opts.SummaryAction.Action != tc.action {
				t.Fatalf("action=%q want %q", opts.SummaryAction.Action, tc.action)
			}
			if !reflect.DeepEqual(opts.SummaryAction.Params, tc.params) {
				t.Fatalf("params=%#v want %#v", opts.SummaryAction.Params, tc.params)
			}
		})
	}
}

func TestParseArgsSummaryMissingAndStops(t *testing.T) {
	if _, errMsg := ParseArgs([]string{"--summary-set"}); errMsg != "--summary-set 需要摘要内容" {
		t.Fatalf("unexpected error: %q", errMsg)
	}
	if _, errMsg := ParseArgs([]string{"--summary", "set"}); errMsg != "--summary set 需要摘要内容" {
		t.Fatalf("unexpected error: %q", errMsg)
	}
	opts, errMsg := ParseArgs([]string{"--summary", "set", "text", "-s", "sid"})
	if errMsg != "" {
		t.Fatalf("unexpected error: %s", errMsg)
	}
	if opts.SessionID != "sid" {
		t.Fatalf("session=%q want sid", opts.SessionID)
	}
	if opts.SummaryAction == nil || opts.SummaryAction.Action != "set" ||
		!reflect.DeepEqual(opts.SummaryAction.Params, []string{"text"}) {
		t.Fatalf("unexpected summary action: %#v", opts.SummaryAction)
	}
	opts, errMsg = ParseArgs([]string{"--summary-get", "abc"})
	if errMsg != "" {
		t.Fatalf("unexpected error: %s", errMsg)
	}
	if opts.SummaryAction == nil || !reflect.DeepEqual(opts.SummaryAction.Params, []string{"abc"}) {
		t.Fatalf("unexpected summary action: %#v", opts.SummaryAction)
	}
}
