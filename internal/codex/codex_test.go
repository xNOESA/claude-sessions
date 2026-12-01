package codex

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"claude-sessions/internal/store"
)

const sid = "0199a213-81c0-7800-8aa1-bbab2a035a53"

func writeRollout(t *testing.T, dir string, lines ...string) string {
	t.Helper()
	day := filepath.Join(dir, "sessions", "2026", "11", "30")
	if err := os.MkdirAll(day, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(day, "rollout-2026-11-30T10-11-12-"+sid+".jsonl")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func appendLines(t *testing.T, path string, lines ...string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	f.WriteString(strings.Join(lines, "\n") + "\n")
}

const (
	meta    = `{"timestamp":"2026-11-30T10:11:12.000Z","type":"session_meta","payload":{"id":"` + sid + `","timestamp":"2026-11-30T10:11:12.000Z","cwd":"/work/proj","originator":"codex_cli_rs","cli_version":"0.58.0"}}`
	turnCtx = `{"timestamp":"2026-11-30T10:11:20.000Z","type":"turn_context","payload":{"cwd":"/work/proj","approval_policy":"on-request","model":"gpt-5-codex"}}`
	user    = `{"timestamp":"2026-11-30T10:11:20.000Z","type":"event_msg","payload":{"type":"user_message","message":"Fix the flaky test\nin the relay","images":[]}}`
	started = `{"timestamp":"2026-11-30T10:11:20.100Z","type":"event_msg","payload":{"type":"task_started","model_context_window":272000}}`
	tokens  = `{"timestamp":"2026-11-30T10:11:40.000Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"total_tokens":60000},"last_token_usage":{"total_tokens":27200},"model_context_window":272000},"rate_limits":{"primary":{"used_percent":12.5,"window_minutes":300,"resets_at":1796040000},"secondary":{"used_percent":40,"window_minutes":10080,"resets_in_seconds":3600}}}}`
	done    = `{"timestamp":"2026-11-30T10:12:00.000Z","type":"event_msg","payload":{"type":"task_complete","last_agent_message":"Done."}}`
	// Paginated history (the default since 0.1xx) and a second limit.
	userItem   = `{"timestamp":"2026-11-30T10:13:00.000Z","type":"event_msg","payload":{"type":"item_completed","thread_id":"t","turn_id":"u2","item":{"type":"UserMessage","id":"i1","content":[{"type":"text","text":"Now the docs","text_elements":[]}]}}}`
	agentItem  = `{"timestamp":"2026-11-30T10:13:30.000Z","type":"event_msg","payload":{"type":"item_completed","thread_id":"t","turn_id":"u2","item":{"type":"AgentMessage","id":"i2","content":[{"type":"Text","text":"Updated."}]}}}`
	otherLimit = `{"timestamp":"2026-11-30T10:13:31.000Z","type":"event_msg","payload":{"type":"token_count","info":null,"rate_limits":{"limit_id":"codex_other","primary":{"used_percent":99,"window_minutes":300,"resets_at":1796040000},"secondary":null}}}`
	started2   = `{"timestamp":"2026-11-30T10:13:00.100Z","type":"event_msg","payload":{"type":"turn_started","turn_id":"u2"}}`
	done2      = `{"timestamp":"2026-11-30T10:13:40.000Z","type":"event_msg","payload":{"type":"turn_complete","turn_id":"u2"}}`
)

func TestFirstPromptFromPaginatedHistory(t *testing.T) {
	dir := t.TempDir()
	writeRollout(t, dir, meta, turnCtx, userItem)
	if got := List(dir)[0].FirstPrompt; got != "Now the docs" {
		t.Errorf("first prompt = %q", got)
	}
	if role, text := Message([]byte(`{"type":"item_completed","item":{"type":"AgentMessage","content":[{"type":"Text","text":"Updated."}]}}`)); role != "assistant" || text != "Updated." {
		t.Errorf("agent item = %q %q", role, text)
	}
}

func TestListAndFind(t *testing.T) {
	dir := t.TempDir()
	path := writeRollout(t, dir, meta, turnCtx, user)
	os.WriteFile(filepath.Join(filepath.Dir(path), "notes.txt"), []byte("x"), 0o600)
	list := List(dir)
	if len(list) != 1 {
		t.Fatalf("list = %+v", list)
	}
	i := list[0]
	if i.ID != sid || i.Cwd != "/work/proj" || i.Path != path || i.FirstPrompt != "Fix the flaky test" {
		t.Errorf("info = %+v", i)
	}
	if want := time.Date(2026, 11, 30, 10, 11, 12, 0, time.UTC); !i.Started.Equal(want) {
		t.Errorf("started = %v", i.Started)
	}
	for _, ref := range []string{sid, sid[:8], strings.ToUpper(sid[:8])} {
		if got, err := Find(dir, ref); err != nil || got.ID != sid {
			t.Errorf("Find(%q) = %+v, %v", ref, got, err)
		}
	}
	if _, err := Find(dir, "ffff"); err != ErrNotFound {
		t.Errorf("unknown ref: %v", err)
	}
	if _, err := Find("", sid); err != ErrNotFound {
		t.Errorf("no dir: %v", err)
	}
}

func TestTailFollowsATurn(t *testing.T) {
	dir := t.TempDir()
	path := writeRollout(t, dir, meta)
	tl := &Tail{Path: path}
	if tl.Read() || tl.Live.State != "" {
		t.Fatalf("header alone changed state: %+v", tl.Live)
	}
	appendLines(t, path, turnCtx, user, started)
	if !tl.Read() || tl.Live.State != store.StateWorking || tl.Live.Model != "gpt-5-codex" {
		t.Fatalf("after start: %+v", tl.Live)
	}
	appendLines(t, path, tokens)
	tl.Read()
	if tl.Live.ContextPct == nil || *tl.Live.ContextPct != 10 {
		t.Errorf("context = %v", tl.Live.ContextPct)
	}
	l := tl.Live.Limits
	if l.FiveHour == nil || l.FiveHour.UsedPct != 12.5 || !l.FiveHour.ResetsAt.Equal(time.Unix(1796040000, 0)) {
		t.Errorf("5h = %+v", l.FiveHour)
	}
	at := time.Date(2026, 11, 30, 10, 11, 40, 0, time.UTC)
	if l.Week == nil || l.Week.UsedPct != 40 || !l.Week.ResetsAt.Equal(at.Add(time.Hour)) || !l.At.Equal(at) {
		t.Errorf("week = %+v at %v", l.Week, l.At)
	}
	appendLines(t, path, done)
	if !tl.Read() || tl.Live.State != store.StateIdle {
		t.Errorf("after complete: %+v", tl.Live)
	}
	appendLines(t, path, userItem, started2, agentItem, otherLimit)
	if tl.Read(); tl.Live.State != store.StateWorking {
		t.Errorf("second turn: %+v", tl.Live)
	}
	if tl.Live.Limits.FiveHour.UsedPct != 12.5 {
		t.Errorf("another limit id overwrote the account's: %+v", tl.Live.Limits.FiveHour)
	}
	appendLines(t, path, done2)
	if tl.Read(); tl.Live.State != store.StateIdle {
		t.Errorf("second turn done: %+v", tl.Live)
	}
}

func TestTailWaitsForWholeLines(t *testing.T) {
	dir := t.TempDir()
	path := writeRollout(t, dir, meta)
	tl := &Tail{Path: path}
	tl.Read()
	f, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString(started[:30])
	if tl.Read() {
		t.Error("half a line changed something")
	}
	f.WriteString(started[30:] + "\n")
	f.Close()
	if !tl.Read() || tl.Live.State != store.StateWorking {
		t.Errorf("whole line: %+v", tl.Live)
	}
}

func TestWindowsByPositionWhenUnlabelled(t *testing.T) {
	dir := t.TempDir()
	path := writeRollout(t, dir, meta, `{"timestamp":"2026-11-30T10:11:40.000Z","type":"event_msg","payload":{"type":"token_count","info":null,"rate_limits":{"primary":{"used_percent":5},"secondary":{"used_percent":9}}}}`)
	tl := &Tail{Path: path}
	tl.Read()
	l := tl.Live.Limits
	if l.FiveHour == nil || l.FiveHour.UsedPct != 5 || l.Week == nil || l.Week.UsedPct != 9 {
		t.Errorf("limits = %+v", l)
	}
}

func TestNewSince(t *testing.T) {
	dir := t.TempDir()
	writeRollout(t, dir, strings.Replace(meta, "2026-11-30T10:11:12.000Z\",\"cwd", time.Now().UTC().Format(time.RFC3339Nano)+"\",\"cwd", 1))
	if got := NewSince(dir, "/work/proj", time.Now().Add(-time.Minute)); len(got) != 1 {
		t.Errorf("same dir: %+v", got)
	}
	if got := NewSince(dir, "/elsewhere", time.Now().Add(-time.Minute)); len(got) != 0 {
		t.Errorf("other dir: %+v", got)
	}
	if got := NewSince(dir, "/work/proj", time.Now().Add(time.Minute)); len(got) != 0 {
		t.Errorf("older than start: %+v", got)
	}
}
