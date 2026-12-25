package vsr

import (
	"reflect"
	"strings"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/cards/match"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
)

// The text of a coding agent says little about its difficulty: "fix the failing test" stays the same for dozens of tool steps.
// Its tier comes from what the session does, read from the history that the agent resends on every call.

// multiStepTurns is the number of tool turns after which a read-only exploration counts as a multi-step task.
const multiStepTurns = 3

type toolKind int

const (
	kindOther toolKind = iota
	kindRead
	kindSearch
	kindEdit
	kindExec
	kindPlan
)

// Names in lower case and without separators.
var toolKinds = func() map[string]toolKind {
	m := map[string]toolKind{}
	for k, names := range map[toolKind]string{
		kindRead:   "read readfile readmanyfiles view viewfile cat openfile",
		kindSearch: "grep grepsearch glob ls list listdir listdirectory listfiles find findfiles search searchfiles searchcode searchfilecontent codebasesearch filesearch",
		kindEdit: "edit editfile multiedit write writefile writetofile createfile patch applypatch applydiff strreplace strreplaceeditor " +
			"strreplacebasededittool replaceinfile searchreplace insertedit inserteditintofile notebookedit",
		kindExec: "bash shell shellcommand exec execcommand execbash execute executecommand executebash containerexec run runcommand runbash runterminalcmd " +
			"runterminalcommand runinterminal runshellcommand terminal powershell localshell",
		kindPlan: "todo todowrite todoread updatetodo updatetodolist updateplan think sequentialthinking",
	} {
		for _, n := range strings.Fields(names) {
			m[n] = k
		}
	}
	return m
}()

// kindOf classifies a tool by its name, whatever its style ("edit_file", "MultiEdit") and MCP server prefix.
func kindOf(name string) toolKind {
	if strings.HasPrefix(name, "mcp__") {
		name = name[strings.LastIndex(name, "__")+2:]
	}
	if len(name) > 64 {
		return kindOther
	}
	return toolKinds[strings.Map(func(r rune) rune {
		switch {
		case r >= 'A' && r <= 'Z':
			return r + 'a' - 'A'
		case r >= 'a' && r <= 'z':
			return r
		}
		return -1
	}, name)]
}

type toolCall struct {
	name string
	kind toolKind
	args any // JSON text, or an object from lenient clients
	id   string

	decoded bool
	object  map[string]any
}

func toolCalls(m map[string]any) []toolCall {
	l, _ := m["tool_calls"].([]any)
	out := make([]toolCall, 0, len(l))
	for _, e := range l {
		c, _ := e.(map[string]any)
		f, _ := c["function"].(map[string]any)
		t := toolCall{args: f["arguments"]}
		t.name, _ = f["name"].(string)
		t.id, _ = c["id"].(string)
		// Some editors use one tool to look at a file and to change it.
		if t.kind = kindOf(t.name); t.kind == kindEdit {
			if s, _ := t.args.(string); len(s) < maxArgs && strings.Contains(s, `"view"`) || s == "" {
				if t.arguments()["command"] == "view" {
					t.kind = kindRead
				}
			}
		}
		out = append(out, t)
	}
	return out
}

// maxArgs is the longest argument text that is parsed.
const maxArgs = 32 << 10

// arguments decoded once, or nil.
func (c *toolCall) arguments() map[string]any {
	if !c.decoded {
		c.decoded = true
		switch a := c.args.(type) {
		case map[string]any:
			c.object = a
		case string:
			if len(a) <= maxArgs {
				c.object, _ = oai.DecodeObject([]byte(a))
			}
		}
	}
	return c.object
}

type session struct {
	coding    bool // a coding agent with its tools active in this request
	mutates   bool // it already edited files or ran commands
	toolTurns int  // assistant turns with tool calls
}

var agentPrompt = newSet(map[int]string{0: `coding agent; coding assistant; software engineering; cli tool; cli agent; codebase; code editor; pair programming;
	pair programmer; opencode; claude code; agente de código; ingeniería de software; editor de código`})

// readSession detects a coding agent: it can edit or run commands and has another tool of the trade, or its system prompt says
// so. An assistant that only searches and reads documents is not one, and neither is a request without active tools.
func readSession(body map[string]any, msgs []map[string]any) session {
	var s session
	for _, m := range msgs {
		if calls := toolCalls(m); len(calls) > 0 {
			s.toolTurns++
			for i := range calls {
				s.mutates = s.mutates || calls[i].kind == kindEdit || calls[i].kind == kindExec
			}
		}
	}
	if body["tool_choice"] == "none" {
		return s
	}
	tools, _ := body["tools"].([]any)
	var seen [kindPlan + 1]bool
	kinds := 0
	for _, e := range tools {
		t, _ := e.(map[string]any)
		if f, ok := t["function"].(map[string]any); ok {
			t = f
		}
		name, _ := t["name"].(string)
		if k := kindOf(name); k != kindOther && k != kindPlan && !seen[k] {
			seen[k] = true
			kinds++
		}
	}
	if kinds == 0 {
		return s
	}
	if kinds >= 2 && (seen[kindEdit] || seen[kindExec]) {
		s.coding = true
		return s
	}
	for _, m := range msgs {
		if r := oai.Role(m); r == "system" || r == "developer" {
			agentPrompt.Scan(match.Fold(head(oai.Text(m["content"]), sampleBytes/2)), func(int, int) { s.coding = true })
		}
	}
	return s
}

func (s session) floor(toolTurns int) int {
	if s.mutates || toolTurns >= multiStepTurns {
		return rankXL
	}
	return rankBase
}

// ToolLoop is a tool call that an agent repeats without progress.
type ToolLoop struct {
	Reason    string // exact_repeat | failed_edit
	Tool      string
	Count     int
	Confirmed bool // repeated enough to say that it will not get out on its own
	level     int  // tiers to climb
	span      int  // turns since the first repetition
}

// Reasons of a tool loop.
const (
	LoopExactRepeat = "exact_repeat"
	LoopFailedEdit  = "failed_edit"
)

const (
	loopWindow = 12 // agent turns looked at
	// Repetitions that confirm a loop. Reading the same thing or repeating a failed edit leads nowhere; an edit with other
	// arguments is at least an attempt; anything else may be progressing without showing it in its result.
	confirmUseless     = 3
	confirmFailedEdits = 4
	confirmOther       = 6
)

type step struct {
	toolCall
	result any
}

// findToolLoop looks for the loop that includes the last turn of the agent, or returns nil. A new message of the user starts over.
func findToolLoop(msgs []map[string]any) *ToolLoop {
	turns := agentTurns(msgs)
	if len(turns) < 2 {
		return nil
	}
	last := turns[0]
	useless, ack := true, false
	for i := range last {
		s := &last[i]
		if s.waits() {
			return nil
		}
		failed := s.failed()
		useless = useless && (s.kind == kindRead || s.kind == kindSearch || (s.kind == kindEdit && failed))
		// "ok" does not say whether anything moved: that needs one repetition more.
		ack = ack || (!failed && (s.kind == kindExec || s.kind == kindOther))
	}
	exact := 1
	for exact < len(turns) && sameTurn(last, turns[exact]) {
		exact++
	}
	var loop *ToolLoop
	level, confirm := exact-1, confirmOther
	if ack {
		level--
	}
	if useless {
		confirm = confirmUseless
	}
	if level > 0 {
		loop = &ToolLoop{Reason: LoopExactRepeat, Tool: last[0].name, Count: exact, Confirmed: exact >= confirm, level: level, span: exact - 1}
	}
	if n, span := failedEdits(turns); n > exact && n >= 2 {
		loop = &ToolLoop{Reason: LoopFailedEdit, Tool: last[0].name, Count: n, Confirmed: n >= confirmFailedEdits || (loop != nil && loop.Confirmed), level: n - 1, span: span}
	}
	return loop
}

// failedEdits counts the failed attempts to edit the same file, with any arguments and with nothing but lookups in between.
func failedEdits(turns [][]step) (n, span int) {
	target := ""
	for i, t := range turns {
		attempt := false
		for j := range t {
			s := &t[j]
			switch {
			case s.kind == kindRead || s.kind == kindSearch:
			case s.kind == kindEdit && s.target() != "" && (target == "" || s.target() == target) && s.failed():
				target, attempt = s.target(), true
			default:
				return n, span
			}
		}
		if i == 0 && !attempt {
			return 0, 0
		}
		if attempt {
			n, span = n+1, i
		}
	}
	return n, span
}

// agentTurns returns the answered tool calls of the last turns, newest first. Updating the task list is not a step.
func agentTurns(msgs []map[string]any) [][]step {
	var turns [][]step
	end := len(msgs) // end of the tool results of the message at i
	for i := len(msgs) - 1; i >= 0 && len(turns) < loopWindow; i-- {
		switch oai.Role(msgs[i]) {
		case "tool":
			continue
		case "user":
			if i == 0 || oai.Role(msgs[i-1]) != "tool" || !wrapperOnly(msgs[i]) {
				return turns
			}
		case "assistant":
			var t []step
			for k, c := range toolCalls(msgs[i]) {
				if c.kind == kindPlan {
					continue
				}
				if r, ok := answer(msgs[i+1:end], c.id, k); ok {
					t = append(t, step{toolCall: c, result: r})
				}
			}
			if len(t) > 0 {
				turns = append(turns, t)
			}
		}
		end = i
	}
	return turns
}

// wrapperOnly recognises the context that some agents append as a user message after every tool result.
func wrapperOnly(m map[string]any) bool {
	t := oai.Text(m["content"])
	return strings.TrimSpace(t) != "" && clean(t) == "" && !strings.Contains(strings.ToLower(head(t, 400)), "user sent")
}

func answer(results []map[string]any, id string, position int) (any, bool) {
	for _, r := range results {
		if id != "" && r["tool_call_id"] == id {
			return r["content"], true
		}
	}
	if position < len(results) && results[position]["tool_call_id"] == nil {
		return results[position]["content"], true
	}
	return nil, false
}

func sameTurn(a, b []step) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].name != b[i].name || !sameArguments(&a[i], &b[i]) || !sameResult(&a[i], &b[i]) {
			return false
		}
	}
	return true
}

func sameArguments(a, b *step) bool {
	if x, ok := a.args.(string); ok && x == b.args {
		return true
	}
	x, y := a.arguments(), b.arguments()
	if x == nil || y == nil {
		return false
	}
	if a.kind == kindExec { // models describe the same command in other words each time
		x, y = without(x), without(y)
	}
	return reflect.DeepEqual(x, y)
}

func without(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		if k != "description" && k != "explanation" {
			out[k] = v
		}
	}
	return out
}

func sameResult(a, b *step) bool {
	x, ok1 := a.result.(string)
	y, ok2 := b.result.(string)
	if !ok1 || !ok2 {
		return reflect.DeepEqual(a.result, b.result) // parts: two screenshots with the same caption are different results
	}
	if x == y {
		return true
	}
	if len(x) > sampleBytes || len(y) > sampleBytes {
		return false
	}
	// How long it took only matters when it worked: then it may be what is being measured.
	failed := a.failed() && b.failed()
	return comparable(clean(x), failed) == comparable(clean(y), failed)
}

// comparable drops the clock times of a result, and its durations too if asked.
func comparable(s string, durations bool) string {
	isDigit := func(c byte) bool { return c >= '0' && c <= '9' }
	isLetter := func(c byte) bool { return c|0x20 >= 'a' && c|0x20 <= 'z' }
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); {
		if !isDigit(s[i]) || (i > 0 && (isLetter(s[i-1]) || isDigit(s[i-1]))) {
			out = append(out, s[i])
			i++
			continue
		}
		j, clock := i, false
		for j < len(s) && (isDigit(s[j]) || (j+1 < len(s) && isDigit(s[j+1]) && (s[j] == '.' || s[j] == ':'))) {
			clock = clock || s[j] == ':'
			j++
		}
		unit := j
		if unit < len(s) && s[unit] == ' ' {
			unit++
		}
		end := unit
		for end < len(s) && isLetter(s[end]) {
			end++
		}
		switch {
		case clock:
			i = j
		case durations && isDuration(s[unit:end]):
			i = end
		default:
			out = append(out, s[i:j]...)
			i = j
		}
	}
	return string(out)
}

func isDuration(unit string) bool {
	switch strings.ToLower(unit) {
	case "ms", "s", "sec", "secs", "second", "seconds", "m", "min":
		return true
	}
	return false
}

var (
	failWords = newSet(map[int]string{
		0: `error; errors; failed; failing; fail; failure; failures; exception; traceback; not found; no such file; command not found; could not; exit code; must read;
			not been read; modified since; does not match; multiple matches; no replacement was performed; invalid arguments; err!`,
		1: `0 failed; 0 failures; 0 errors; no errors; exit code 0; exit code: 0; exited with code 0; successfully; success; has been updated; has been edited;
			has been saved; has been created; user rejected; user has rejected`,
	})
	waitWords = newSet(map[int]string{0: `sleep; start sleep; wait; watch; wait on; rollout status; timeout /t`})
	pending   = newSet(map[int]string{0: `pending; in progress; in_progress; queued; starting; not ready; still running; no new output`})
)

func found(s *match.Set, text string) (hits [2]bool) {
	s.Scan(match.Fold(text), func(id, _ int) { hits[id] = true })
	return hits
}

// failed looks at both ends of the result. What a read or a search returns is somebody else's text: it may talk about errors.
func (s *step) failed() bool {
	if s.kind == kindRead || s.kind == kindSearch {
		return false
	}
	text := oai.Text(s.result)
	const end = 400
	if s.kind == kindExec && len(text) > 2*end {
		text = head(text, end) + "\n" + tail(text, end)
	}
	h := found(failWords, head(text, 2*end+1))
	return h[0] && !h[1]
}

// waits reports a step whose repetition is normal: it waits for another process or asks for its state.
func (s *step) waits() bool {
	if s.kind != kindExec && s.kind != kindOther {
		return false
	}
	name := strings.ToLower(s.name)
	for _, w := range []string{"output", "status", "wait", "poll", "sleep"} {
		if strings.HasSuffix(name, w) {
			return true
		}
	}
	if strings.Contains(name, "wait_for") || strings.Contains(name, "waitfor") || strings.HasSuffix(name, "stdin") {
		return true
	}
	if s.kind == kindExec {
		var command string
		switch c := s.arguments(); v := c["command"].(type) {
		case string:
			command = v
		case []any:
			command = string(oai.Encode(v))
		default:
			command, _ = c["cmd"].(string)
		}
		if found(waitWords, head(command, 2048))[0] {
			return true
		}
	}
	return found(pending, head(oai.Text(s.result), 400))[0]
}

// target is the file of an edit, or "".
func (s *step) target() string {
	a := s.arguments()
	for _, k := range []string{"filePath", "file_path", "path", "file", "target_file"} {
		if v, ok := a[k].(string); ok {
			return v
		}
	}
	for _, k := range []string{"patchText", "patch", "input"} {
		if v, ok := a[k].(string); ok {
			for _, mark := range []string{"*** Update File: ", "*** Add File: ", "*** Delete File: "} {
				if _, rest, ok := strings.Cut(v, mark); ok {
					line, _, _ := strings.Cut(rest, "\n")
					return strings.TrimSpace(line)
				}
			}
		}
	}
	return ""
}
