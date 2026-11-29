package report

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"claude-sessions/internal/paths"
	"claude-sessions/internal/store"
)

const sid = "11111111-2222-4333-8444-555555555555"

type env map[string]string

func (e env) get(k string) string { return e[k] }

func setup(t *testing.T) (paths.Paths, string, env) {
	t.Helper()
	d := t.TempDir()
	p := paths.Paths{Home: filepath.Join(d, "cs"), ClaudeDir: filepath.Join(d, "claude"), ClaudeBin: "claude"}
	cfg := filepath.Join(d, "acct")
	os.MkdirAll(cfg, 0o700)
	writeIdentity(t, cfg, "a@b.c", "acc1", "org1")
	return p, cfg, env{"CS_SESSION": "1", "CLAUDE_CONFIG_DIR": cfg}
}

func writeIdentity(t *testing.T, cfg, email, acc, org string) {
	t.Helper()
	b, _ := json.Marshal(map[string]any{"oauthAccount": map[string]string{"emailAddress": email, "accountUuid": acc, "organizationUuid": org}})
	if err := os.WriteFile(filepath.Join(cfg, ".claude.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func hookInput(transcript string) string {
	b, _ := json.Marshal(map[string]string{"session_id": sid, "transcript_path": transcript, "cwd": "/work/my proj"})
	return string(b)
}

func handle(p paths.Paths, event, stdin string, e env) string {
	var out bytes.Buffer
	Handle(p, event, strings.NewReader(stdin), &out, e.get)
	return out.String()
}

func session(t *testing.T, p paths.Paths) store.Session {
	t.Helper()
	s, ok := store.GetSession(p, sid)
	if !ok {
		t.Fatal("no session state written")
	}
	return s
}

func TestHandleIgnoredOutsideCS(t *testing.T) {
	p, _, e := setup(t)
	delete(e, "CS_SESSION")
	if out := handle(p, "stop", hookInput(""), e); out != "" {
		t.Errorf("output %q", out)
	}
	if _, err := os.Stat(p.Home); !os.IsNotExist(err) {
		t.Error("state written outside a cs session")
	}
}

func TestStateTransitions(t *testing.T) {
	p, _, e := setup(t)
	for _, c := range []struct{ event, want string }{
		{"session-start", store.StateIdle}, {"prompt", store.StateWorking}, {"stop", store.StateIdle},
		{"notification", store.StateNeedsYou}, {"prompt", store.StateWorking}, {"session-end", store.StateEnded},
	} {
		if out := handle(p, c.event, hookInput(""), e); out != "" {
			t.Errorf("%s printed %q", c.event, out)
		}
		s := session(t, p)
		if s.State != c.want {
			t.Errorf("after %s state = %q, want %q", c.event, s.State, c.want)
		}
		if s.Cwd != "/work/my proj" {
			t.Errorf("cwd = %q", s.Cwd)
		}
	}
}

// stopInput is a Stop or SubagentStop input; tasks nil leaves the field out,
// as older Claude Code versions do.
func stopInput(tasks []map[string]string) string {
	m := map[string]any{"session_id": sid, "cwd": "/work/my proj"}
	if tasks != nil {
		m["background_tasks"] = tasks
	}
	b, _ := json.Marshal(m)
	return string(b)
}

func TestBackgroundWorkKeepsTheSessionBusy(t *testing.T) {
	p, _, e := setup(t)
	agent := map[string]string{"id": "a1", "type": "subagent", "status": "running", "description": "Review the diff", "agent_type": "Explore"}
	shell := map[string]string{"id": "b1", "type": "shell", "status": "running", "description": "Run the tests", "command": "go test ./..."}
	state := func(want string, n int) {
		t.Helper()
		s := session(t, p)
		if s.State != want || len(s.Background) != n {
			t.Fatalf("state %q with %d background tasks, want %q with %d (%+v)", s.State, len(s.Background), want, n, s.Background)
		}
	}
	handle(p, "prompt", hookInput(""), e)
	// The turn ends with an agent and a shell command still running.
	handle(p, "stop", stopInput([]map[string]string{agent, shell}), e)
	state(store.StateBackground, 2)
	if s := session(t, p); s.Background[0] != (store.BackgroundTask{Type: "subagent", Description: "Review the diff", Detail: "Explore"}) ||
		s.Background[1].Detail != "go test ./..." {
		t.Errorf("tasks = %+v", s.Background)
	}
	if got := store.BackgroundSummary(session(t, p).Background); got != "1 agent, 1 shell" {
		t.Errorf("summary = %q", got)
	}
	// The idle reminder doesn't change that.
	handle(p, "notification", `{"session_id":"`+sid+`","notification_type":"idle_prompt"}`, e)
	state(store.StateBackground, 2)
	// The agent finishes; the shell is still running.
	handle(p, "subagent-stop", stopInput([]map[string]string{shell}), e)
	state(store.StateBackground, 1)
	// The shell's report starts a new turn, which ends with nothing left.
	handle(p, "prompt", hookInput(""), e)
	state(store.StateWorking, 1)
	handle(p, "stop", stopInput([]map[string]string{}), e)
	state(store.StateIdle, 0)
}

func TestSubagentStopDuringATurnLeavesItWorking(t *testing.T) {
	p, _, e := setup(t)
	handle(p, "prompt", hookInput(""), e)
	handle(p, "subagent-stop", stopInput([]map[string]string{}), e)
	if s := session(t, p); s.State != store.StateWorking {
		t.Errorf("state = %q", s.State)
	}
}

func TestLastBackgroundAgentFinishingMakesItIdle(t *testing.T) {
	p, _, e := setup(t)
	handle(p, "stop", stopInput([]map[string]string{{"type": "subagent", "description": "x"}}), e)
	handle(p, "subagent-stop", stopInput([]map[string]string{}), e)
	if s := session(t, p); s.State != store.StateIdle || s.Background != nil {
		t.Errorf("state %q, tasks %+v", s.State, s.Background)
	}
}

func TestStopWithoutTheListIsIdle(t *testing.T) {
	p, _, e := setup(t)
	handle(p, "stop", stopInput([]map[string]string{{"type": "shell", "description": "x"}}), e)
	// An older Claude Code: no list, so nothing is known to be running.
	handle(p, "stop", stopInput(nil), e)
	if s := session(t, p); s.State != store.StateIdle || s.Background != nil {
		t.Errorf("state %q, tasks %+v", s.State, s.Background)
	}
	// And SubagentStop without the list changes nothing.
	handle(p, "stop", stopInput([]map[string]string{{"type": "shell", "description": "x"}}), e)
	handle(p, "subagent-stop", stopInput(nil), e)
	if s := session(t, p); s.State != store.StateBackground {
		t.Errorf("state %q", s.State)
	}
}

func TestTasksReadFromTranscript(t *testing.T) {
	p, _, e := setup(t)
	tr, _ := filepath.Abs(filepath.Join("..", "transcript", "testdata", "tasks-create-update.jsonl"))
	handle(p, "tasks", hookInput(tr), e)
	s := session(t, p)
	if s.Tasks != (store.TaskProgress{Done: 1, Total: 3, Current: "beta", Known: true}) {
		t.Errorf("tasks = %+v", s.Tasks)
	}
	if s.State != "" {
		t.Errorf("tasks event changed state to %q", s.State)
	}
	if s.TranscriptPath != tr {
		t.Errorf("transcript path = %q", s.TranscriptPath)
	}
}

func statusInput(rate string) string {
	return `{"session_id":"` + sid + `","session_name":"demo","cwd":"/work/my proj","model":{"display_name":"Opus"},` +
		`"cost":{"total_cost_usd":1.25},"context_window":{"used_percentage":48}` + rate + `}`
}

func TestStatuslineRecordsIdentityAndUsage(t *testing.T) {
	p, _, e := setup(t)
	store.UpdateSession(p, sid, func(s *store.Session) { s.Profile = "work" })
	out := handle(p, "statusline", statusInput(`,"rate_limits":{"five_hour":{"used_percentage":62,"resets_at":1800000000},"seven_day":{"used_percentage":31.5,"resets_at":1800500000}}`), e)
	s := session(t, p)
	if !s.Identity.Known || s.Identity.Email != "a@b.c" || s.AccountKey != "org1_acc1" {
		t.Errorf("identity = %+v key %q", s.Identity, s.AccountKey)
	}
	if s.Name != "demo" || s.Model != "Opus" || s.ContextPct == nil || *s.ContextPct != 48 || s.CostUSD == nil || *s.CostUSD != 1.25 {
		t.Errorf("session = %+v", s)
	}
	us := store.LoadUsage(p)
	if len(us) != 1 {
		t.Fatalf("usage files = %d", len(us))
	}
	u := us[0]
	if u.FiveHour == nil || u.FiveHour.UsedPct != 62 || !u.FiveHour.ResetsAt.Equal(time.Unix(1800000000, 0)) {
		t.Errorf("five hour = %+v", u.FiveHour)
	}
	if u.SevenDay == nil || u.SevenDay.UsedPct != 31.5 || u.Profile != "work" || time.Since(u.SeenAt) > time.Minute {
		t.Errorf("usage = %+v", u)
	}
	if _, err := os.Stat(p.UsageFile("org1_acc1")); err != nil {
		t.Errorf("usage not stored under the identity key: %v", err)
	}
	if strings.TrimSpace(out) != "a@b.c · 5h 62% · wk 32%" {
		t.Errorf("status line = %q", out)
	}
}

func TestStatuslineWithoutRateLimits(t *testing.T) {
	p, _, e := setup(t)
	out := handle(p, "statusline", statusInput(""), e)
	if len(store.LoadUsage(p)) != 0 {
		t.Error("usage written without rate limits")
	}
	if strings.TrimSpace(out) != "a@b.c" {
		t.Errorf("status line = %q", out)
	}
}

func TestStatuslineKeepsOtherWindow(t *testing.T) {
	p, _, e := setup(t)
	handle(p, "statusline", statusInput(`,"rate_limits":{"five_hour":{"used_percentage":10,"resets_at":1800000000},"seven_day":{"used_percentage":20,"resets_at":1800500000}}`), e)
	handle(p, "statusline", statusInput(`,"rate_limits":{"five_hour":{"used_percentage":11,"resets_at":1800000000}}`), e)
	u := store.LoadUsage(p)[0]
	if u.FiveHour.UsedPct != 11 || u.SevenDay == nil || u.SevenDay.UsedPct != 20 {
		t.Errorf("usage = %+v %+v", u.FiveHour, u.SevenDay)
	}
}

func TestStatuslineUnknownIdentity(t *testing.T) {
	p, cfg, e := setup(t)
	os.Remove(filepath.Join(cfg, ".claude.json"))
	store.UpdateSession(p, sid, func(s *store.Session) { s.Profile = "work" })
	out := handle(p, "statusline", statusInput(""), e)
	s := session(t, p)
	if s.Identity.Known || s.AccountKey != "profile_work" || strings.TrimSpace(out) != "work ?" {
		t.Errorf("identity %+v key %q line %q", s.Identity, s.AccountKey, out)
	}
}

func TestStatuslineChainsUserCommand(t *testing.T) {
	p, _, e := setup(t)
	e["CS_USER_STATUSLINE"] = `grep -c session_id; echo mine`
	out := handle(p, "statusline", statusInput(""), e)
	if out != "1\nmine\n" {
		t.Errorf("status line = %q, want the user's command output fed the same stdin", out)
	}
	if session(t, p).Name != "demo" {
		t.Error("state not recorded when chaining")
	}
}

func TestIdentityFollowsRelogin(t *testing.T) {
	p, cfg, e := setup(t)
	handle(p, "statusline", statusInput(""), e)
	writeIdentity(t, cfg, "other@x.y", "acc2", "org2")
	handle(p, "statusline", statusInput(""), e)
	s := session(t, p)
	if s.Identity.Email != "other@x.y" || s.AccountKey != "org2_acc2" {
		t.Errorf("identity = %+v key %q", s.Identity, s.AccountKey)
	}
}

func TestHandleNeverFails(t *testing.T) {
	p, _, e := setup(t)
	for _, ev := range []string{"stop", "statusline", "nonsense", ""} {
		handle(p, ev, "not json at all", e)
		handle(p, ev, "", e)
	}
	// Unwritable home: a file where the directory should be.
	blocked := filepath.Join(t.TempDir(), "file")
	os.WriteFile(blocked, []byte("x"), 0o600)
	p.Home = filepath.Join(blocked, "cs")
	if out := handle(p, "stop", hookInput(""), e); out != "" {
		t.Errorf("hook printed %q", out)
	}
	handle(p, "statusline", statusInput(""), e)
}

func TestInjectedSettingsShape(t *testing.T) {
	var d struct {
		Hooks map[string][]struct {
			Matcher string
			Hooks   []struct{ Type, Command string }
		}
		StatusLine struct{ Type, Command string }
	}
	if err := json.Unmarshal(InjectedSettings("/opt/my tools/cs"), &d); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"SessionStart": "session-start", "UserPromptSubmit": "prompt", "Stop": "stop", "SubagentStop": "subagent-stop", "Notification": "notification",
		"SessionEnd": "session-end", "TaskCreated": "tasks", "TaskCompleted": "tasks",
		"PreToolUse": "editing", "PostToolUse": "edited",
	}
	if len(d.Hooks) != len(want) {
		t.Errorf("hook events = %d, want %d", len(d.Hooks), len(want))
	}
	for ev, arg := range want {
		h := d.Hooks[ev]
		if len(h) != 1 || len(h[0].Hooks) != 1 || h[0].Hooks[0].Type != "command" || h[0].Hooks[0].Command != `'/opt/my tools/cs' report `+arg {
			t.Errorf("%s hook = %+v", ev, h)
		}
	}
	for _, ev := range []string{"PreToolUse", "PostToolUse"} {
		if h := d.Hooks[ev]; len(h) != 1 || h[0].Matcher != "Edit|Write|MultiEdit|NotebookEdit" {
			t.Errorf("%s matcher = %+v", ev, h)
		}
	}
	if d.StatusLine.Type != "command" || d.StatusLine.Command != `'/opt/my tools/cs' report statusline` {
		t.Errorf("status line = %+v", d.StatusLine)
	}
}

func TestUserStatusLine(t *testing.T) {
	d := t.TempDir()
	if UserStatusLine(d) != "" {
		t.Error("no settings should give no command")
	}
	os.WriteFile(filepath.Join(d, "settings.json"), []byte(`{"statusLine":{"type":"command","command":"~/bin/line.sh"}}`), 0o600)
	if got := UserStatusLine(d); got != "~/bin/line.sh" {
		t.Errorf("got %q", got)
	}
}

func TestIdlePromptNotificationKeepsIdle(t *testing.T) {
	p, _, e := setup(t)
	handle(p, "stop", hookInput(""), e)
	idle := `{"session_id":"` + sid + `","cwd":"/work/my proj","notification_type":"idle_prompt","message":"Claude is waiting for your input"}`
	handle(p, "notification", idle, e)
	if s := session(t, p); s.State != store.StateIdle {
		t.Errorf("idle reminder changed state to %q; an idle session must stay switchable", s.State)
	}
	perm := `{"session_id":"` + sid + `","cwd":"/work/my proj","notification_type":"permission_prompt","message":"Claude needs your permission"}`
	handle(p, "notification", perm, e)
	if s := session(t, p); s.State != store.StateNeedsYou {
		t.Errorf("permission prompt gave state %q, want needs_you", s.State)
	}
}

func TestReloginInsideSessionStartsNewAccountSpan(t *testing.T) {
	p, cfg, e := setup(t)
	handle(p, "statusline", statusInput(""), e)
	handle(p, "statusline", statusInput(""), e)
	if s := session(t, p); len(s.Spans) != 1 || s.Spans[0].Key != "org1_acc1" {
		t.Fatalf("spans = %+v", s.Spans)
	}
	writeIdentity(t, cfg, "other@x.y", "acc2", "org2")
	handle(p, "statusline", statusInput(""), e)
	if s := session(t, p); len(s.Spans) != 2 || s.Spans[1].Key != "org2_acc2" {
		t.Errorf("spans = %+v", s.Spans)
	}
}

func gitRepo(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	d, _ := filepath.EvalSymlinks(t.TempDir())
	dir := filepath.Join(d, "proj")
	os.MkdirAll(dir, 0o755)
	cmd := exec.Command("git", "init", "-q", "-b", "main")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	return dir
}

func toolInput(session, cwd, file string) string {
	b, _ := json.Marshal(map[string]any{"session_id": session, "cwd": cwd, "tool_name": "Edit",
		"tool_input": map[string]string{"file_path": file}})
	return string(b)
}

func TestCoordinationHooks(t *testing.T) {
	p, _, e := setup(t)
	dir := gitRepo(t)
	const peer = "99999999-2222-4333-8444-555555555555"
	store.UpdateSession(p, peer, func(s *store.Session) {
		s.Managed, s.Name, s.Cwd = true, "billing work", dir
		s.Identity.Email = "bo@other.org"
	})
	release, err := store.AcquireLock(p, peer)
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	start := func() string {
		b, _ := json.Marshal(map[string]string{"session_id": sid, "cwd": dir})
		return handle(p, "session-start", string(b), e)
	}
	if out := start(); !strings.Contains(out, `"billing work" (bo@other.org): no edits here yet`) || !strings.Contains(out, "cs coord claim") {
		t.Errorf("session start said:\n%s", out)
	}

	// The peer edits a file; nothing is printed for a recorded edit.
	file := filepath.Join(dir, "api", "routes.go")
	if out := handle(p, "edited", toolInput(peer, dir, file), e); out != "" {
		t.Errorf("edited printed %q", out)
	}
	// Before this session edits the same file, it is told.
	out := handle(p, "editing", toolInput(sid, dir, file), e)
	var d struct {
		HookSpecificOutput struct {
			HookEventName, AdditionalContext string
			PermissionDecision               *string
		}
	}
	if err := json.Unmarshal([]byte(out), &d); err != nil {
		t.Fatalf("editing printed %q: %v", out, err)
	}
	h := d.HookSpecificOutput
	if h.HookEventName != "PreToolUse" || !strings.Contains(h.AdditionalContext, "api/routes.go") || !strings.Contains(h.AdditionalContext, `"billing work"`) {
		t.Errorf("warning = %+v", h)
	}
	if h.PermissionDecision != nil {
		t.Error("the warning must not take a permission decision")
	}
	// A file nobody else touched: silence.
	if out := handle(p, "editing", toolInput(sid, dir, filepath.Join(dir, "README.md")), e); out != "" {
		t.Errorf("editing an untouched file printed %q", out)
	}
	// The next prompt carries the change once, then stays quiet.
	b, _ := json.Marshal(map[string]string{"session_id": sid, "cwd": dir})
	if out := handle(p, "prompt", string(b), e); !strings.Contains(out, "update on other sessions") || !strings.Contains(out, "api/routes.go") {
		t.Errorf("first prompt after the edit said %q", out)
	}
	if out := handle(p, "prompt", string(b), e); out != "" {
		t.Errorf("unchanged peers were repeated: %q", out)
	}
}

func TestCoordinationOutsideARepositoryIsSilent(t *testing.T) {
	p, _, e := setup(t)
	b, _ := json.Marshal(map[string]string{"session_id": sid, "cwd": t.TempDir()})
	if out := handle(p, "session-start", string(b), e); out != "" {
		t.Errorf("session start outside a repository printed %q", out)
	}
	if out := handle(p, "editing", toolInput(sid, t.TempDir(), "/tmp/x.txt"), e); out != "" {
		t.Errorf("editing outside a repository printed %q", out)
	}
}
