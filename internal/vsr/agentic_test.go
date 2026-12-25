package vsr

import (
	"fmt"
	"testing"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
)

type call struct {
	name   string
	args   map[string]any
	result any
}

type a = map[string]any

var nextID int

// turn is one assistant message with its tool calls, followed by their results.
func turn(calls ...call) []any {
	var list, out []any
	for _, c := range calls {
		nextID++
		id := fmt.Sprintf("call_%d", nextID)
		list = append(list, a{"id": id, "type": "function", "function": a{"name": c.name, "arguments": string(oai.Encode(c.args))}})
		out = append(out, a{"role": "tool", "tool_call_id": id, "content": c.result})
	}
	return append([]any{a{"role": "assistant", "content": nil, "tool_calls": list}}, out...)
}

func user(s string) any { return a{"role": "user", "content": s} }

func times(n int, f func(i int) []any) (out []any) {
	for i := range n {
		out = append(out, f(i)...)
	}
	return out
}

func chat(parts ...any) map[string]any {
	var l []any
	for _, p := range parts {
		if many, ok := p.([]any); ok {
			l = append(l, many...)
		} else {
			l = append(l, p)
		}
	}
	return a{"messages": l}
}

func named(names ...string) []any {
	var l []any
	for _, n := range names {
		l = append(l, a{"type": "function", "function": a{"name": n}})
	}
	return l
}

const failedEdit = "Error: oldString not found in content"

func badEdit(int) []any {
	return turn(call{"edit", a{"filePath": "src/a.ts", "oldString": "foo", "newString": "bar"}, failedEdit})
}
func bash(cmd, out string) []any { return turn(call{"bash", a{"command": cmd}, out}) }
func read(path, out string) []any {
	return turn(call{"read", a{"filePath": path}, out})
}

func TestKindOf(t *testing.T) {
	for name, want := range map[string]toolKind{
		"edit_file": kindEdit, "apply_patch": kindEdit, "MultiEdit": kindEdit, "mcp__fs__write_file": kindEdit, "str_replace_editor": kindEdit,
		"bash": kindExec, "run_terminal_cmd": kindExec, "read_file": kindRead, "grep": kindSearch, "listFiles": kindSearch, "todowrite": kindPlan,
		"edit_calendar_event": kindOther, "get_weather": kindOther, "": kindOther, "mcp__": kindOther,
	} {
		if got := kindOf(name); got != want {
			t.Errorf("kindOf(%q) = %d, want %d", name, got, want)
		}
	}
}

func TestReadSession(t *testing.T) {
	sys := a{"role": "system", "content": "You are an interactive CLI tool that helps users with software engineering tasks."}
	clinic := a{"role": "system", "content": "You are the document assistant of a library."}
	view := turn(call{"str_replace_editor", a{"command": "view", "path": "a.py"}, "x"})
	cases := []struct {
		name            string
		msgs            []any
		tools           []any
		choice          any
		coding, mutates bool
		turns           int
	}{
		{"editor and shell", []any{user("hi")}, named("read", "edit", "bash"), nil, true, false, 0},
		{"other names", []any{user("hi")}, named("str_replace_editor", "run_terminal_cmd"), nil, true, false, 0},
		{"tools without the function wrapper", []any{user("hi")}, []any{a{"name": "edit"}, a{"name": "bash"}}, nil, true, false, 0},
		{"one function", []any{user("hi")}, named("get_weather"), nil, false, false, 0},
		{"a lone shell", []any{user("hi")}, named("bash"), nil, false, false, 0},
		{"document assistant", []any{clinic, user("hi")}, named("search_files", "read_file"), nil, false, false, 0},
		{"read-only agent by its prompt", []any{sys, user("hi")}, named("read", "grep"), nil, true, false, 0},
		{"no tools (title, summary)", []any{sys, user("hi")}, nil, nil, false, false, 0},
		{"tools switched off", []any{sys, user("hi")}, named("edit", "bash"), "none", false, false, 0},
		{"looked at files", append(append([]any{user("hi")}, read("a", "x")...), view...), named("edit", "bash"), "auto", true, false, 2},
		{"edited", append([]any{user("hi")}, badEdit(0)...), named("edit", "bash"), nil, true, true, 1},
		{"ran a command", append([]any{user("hi")}, bash("ls", "a")...), named("edit", "bash"), nil, true, true, 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			b := chat(c.msgs)
			if c.tools != nil {
				b["tools"] = c.tools
			}
			if c.choice != nil {
				b["tool_choice"] = c.choice
			}
			if got := readSession(b, oai.Messages(b)); got != (session{c.coding, c.mutates, c.turns}) {
				t.Errorf("got %+v", got)
			}
		})
	}
}

func TestLegitimateWorkIsNotALoop(t *testing.T) {
	edit := func(i int) []any {
		return turn(call{"edit", a{"filePath": "a.ts", "oldString": fmt.Sprint("v", i), "newString": fmt.Sprint("v", i+1)}, "ok"})
	}
	shot := func(i int) []any {
		return turn(call{"browser_take_screenshot", a{}, []any{a{"type": "text", "text": "Screenshot taken"},
			a{"type": "image_url", "image_url": a{"url": fmt.Sprintf("data:image/png;base64,AAAA%dAAAA", i)}}}})
	}
	cases := map[string][]any{
		"one step":                   badEdit(0),
		"different files":            times(6, func(i int) []any { return read(fmt.Sprintf("%d.ts", i), fmt.Sprint("content ", i)) }),
		"searches that find nothing": times(5, func(i int) []any { return turn(call{"grep", a{"pattern": fmt.Sprint(i)}, "No files found"}) }),
		"test, edit, test":           append(times(5, func(i int) []any { return append(bash("npm test", "1 failed"), edit(i)...) }), bash("npm test", "1 failed")...),
		"edit and test in one turn": times(4, func(i int) []any {
			return turn(call{"edit", a{"filePath": "a", "oldString": fmt.Sprint(i)}, "ok"}, call{"bash", a{"command": "npm test"}, "1 failed"})
		}),
		"another result":           append(bash("npm test", "3 failed"), bash("npm test", "2 failed")...),
		"read, edit, read":         append(append(read("a.ts", "v1"), edit(1)...), read("a.ts", "v2")...),
		"read again after another": append(append(read("a", "A"), read("b", "B")...), read("a", "A")...),
		"waiting with sleep":       times(5, func(int) []any { return bash("sleep 5; curl -s localhost/health", "Exit code 7") }),
		"polling a status tool":    times(6, func(int) []any { return turn(call{"bash_output", a{"bash_id": "b1"}, "(nothing)"}) }),
		"polling a pipeline":       times(6, func(int) []any { return bash("gh pr checks 412", "Exit code 8\nbuild\tpending") }),
		"waiting, command as a list": times(6, func(int) []any {
			return turn(call{"shell", a{"command": []any{"bash", "-lc", "sleep 30; ls"}}, "Exit code: 7"})
		}),
		"failed edit, then a good one": append(badEdit(0), edit(1)...),
		"failed patches to other files": times(4, func(i int) []any {
			return turn(call{"apply_patch", a{"patchText": fmt.Sprintf("*** Begin Patch\n*** Update File: src/%d.ts\n", i)}, "Error: context not found"})
		}),
		"screenshots with the same caption": times(4, shot),
		"same command in other directories": times(4, func(i int) []any {
			return turn(call{"bash", a{"command": "npm test", "workdir": fmt.Sprint(i)}, "1 failed"})
		}),
		"measuring":                append(bash("node bench.js", "done in 900 ms"), append(bash("node bench.js", "done in 500 ms"), bash("node bench.js", "done in 300 ms")...)...),
		"an acknowledgement twice": times(2, func(int) []any { return turn(call{"press_key", a{"key": "Down"}, "ok"}) }),
		"no result yet":            {badEdit(0)[0], badEdit(0)[0], badEdit(0)[0]},
		"edits that work and talk about errors": times(5, func(i int) []any {
			return turn(call{"edit", a{"filePath": "install.sh", "oldString": fmt.Sprint(i)}, "The content was successfully saved.\nnode: command not found; exit code 1"})
		}),
		"a new request of the user":      append(append(times(5, badEdit), user("try something else")), badEdit(0)...),
		"a message queued by the user":   append(times(3, badEdit), user("<system-reminder>\nThe user sent the following message:\nthe symbol is foo2\n</system-reminder>")),
		"the user answers in the middle": append(times(5, badEdit), a{"role": "assistant", "content": "I stop"}, user("go on")),
	}
	for name, msgs := range cases {
		t.Run(name, func(t *testing.T) {
			if l := findToolLoop(oai.Messages(chat(user("do the task"), msgs))); l != nil {
				t.Errorf("got %+v", *l)
			}
		})
	}
}

func TestToolLoops(t *testing.T) {
	retry := func(i int) []any {
		return turn(call{"edit", a{"filePath": "a.ts", "oldString": fmt.Sprint("v", i), "newString": "x"}, "Could not find oldString in the file."})
	}
	env := user("<environment_details>\nCurrent time: 10:00\n</environment_details>")
	press := func(int) []any { return turn(call{"press_key", a{"key": "Down"}, "ok"}) }
	cases := []struct {
		name string
		msgs []any
		want ToolLoop
	}{
		{"failed edit twice", times(2, badEdit), ToolLoop{LoopExactRepeat, "edit", 2, false, 1, 1}},
		{"failed edit three times", times(3, badEdit), ToolLoop{LoopExactRepeat, "edit", 3, true, 2, 2}},
		{"the same read", times(3, func(int) []any { return read("a", "A") }), ToolLoop{LoopExactRepeat, "read", 3, true, 2, 2}},
		{"other words, order and time", append(turn(call{"bash", a{"command": "npm test", "description": "Run tests"}, "1 failed in 1.2s at 10:00:01"}),
			turn(call{"bash", a{"description": "Again", "command": "npm test"}, "1 failed in 3.4s at 10:00:09"})...), ToolLoop{LoopExactRepeat, "bash", 2, false, 1, 1}},
		{"failing command six times", times(6, func(int) []any { return bash("make", "Exit code 2") }), ToolLoop{LoopExactRepeat, "bash", 6, true, 5, 5}},
		{"an acknowledgement needs one more", times(3, press), ToolLoop{LoopExactRepeat, "press_key", 3, false, 1, 2}},
		{"acknowledgement confirmed", times(6, press), ToolLoop{LoopExactRepeat, "press_key", 6, true, 4, 5}},
		{"other arguments, reading in between", append(times(3, func(i int) []any { return append(retry(i), read("a.ts", fmt.Sprint("piece ", i))...) }), retry(9)...),
			ToolLoop{LoopFailedEdit, "edit", 4, true, 3, 6}},
		{"two failed edits", append(retry(1), retry(2)...), ToolLoop{LoopFailedEdit, "edit", 2, false, 1, 1}},
		{"the task list does not hide it", times(3, func(i int) []any { return append(badEdit(0), turn(call{"todowrite", a{"todos": i}, "ok"})...) }),
			ToolLoop{LoopExactRepeat, "edit", 3, true, 2, 2}},
		{"context added as a user message", times(3, func(int) []any { return append(badEdit(0), env) }), ToolLoop{LoopExactRepeat, "edit", 3, true, 2, 2}},
		{"the window is bounded", times(100, badEdit), ToolLoop{LoopExactRepeat, "edit", loopWindow, true, loopWindow - 1, loopWindow - 1}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			l := findToolLoop(oai.Messages(chat(user("do the task"), c.msgs)))
			if l == nil || *l != c.want {
				t.Errorf("got %+v, want %+v", l, c.want)
			}
		})
	}
}

func TestMalformedHistories(t *testing.T) {
	odd := []any{nil, 3, "x", a{}, a{"role": "assistant", "tool_calls": "x"}, a{"role": "assistant", "tool_calls": []any{nil, a{"function": 3}, a{"function": a{"name": 3, "arguments": a{"command": "view"}}}}},
		a{"role": "assistant", "tool_calls": []any{a{"function": a{"name": "edit", "arguments": "{broken"}}}}, a{"role": "tool", "content": "error"},
		a{"role": "assistant", "tool_calls": []any{a{"function": a{"name": "edit", "arguments": "{broken"}}}}, a{"role": "tool", "content": "error"},
		a{"role": "user", "content": []any{nil, 3, a{"type": 3}, a{"text": 4}}}, a{"role": 5, "content": a{}}}
	for _, b := range []map[string]any{nil, {}, {"messages": 3}, {"messages": odd, "tools": []any{nil, 3, a{"function": 3}}, "tool_choice": a{}}, {"messages": odd[:len(odd)-2], "tools": named("edit", "bash")}} {
		if d := Decide(Input{Body: b, Enabled: true}); d.Tier == "" {
			t.Errorf("no tier: %+v", d)
		}
	}
}
