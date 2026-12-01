package run

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"claude-sessions/internal/accounts"
	"claude-sessions/internal/codex"
	"claude-sessions/internal/project"
	"claude-sessions/internal/store"
)

// withCodex adds the fake codex and a signed-in Codex account "oa".
func (f *fixture) withCodex() accounts.Account {
	f.t.Helper()
	fake, _ := filepath.Abs(filepath.Join("..", "..", "testdata", "fakecodex"))
	f.p.CodexBin = fake
	f.p.CodexDir = filepath.Join(filepath.Dir(f.p.ClaudeDir), ".codex")
	f.r.P = f.p
	a, err := accounts.CreateKind(f.p, "oa", accounts.KindCodex)
	if err != nil {
		f.t.Fatal(err)
	}
	claims, _ := json.Marshal(map[string]any{"email": "me@example.com", "https://api.openai.com/auth": map[string]any{"chatgpt_plan_type": "plus", "chatgpt_account_id": "acct-oa"}})
	auth, _ := json.Marshal(map[string]any{"tokens": map[string]any{"id_token": "h." + base64.RawURLEncoding.EncodeToString(claims) + ".s"}})
	os.WriteFile(filepath.Join(a.ConfigDir, "auth.json"), auth, 0o600)
	return a
}

func (f *fixture) codexLaunches() []string {
	b, _ := os.ReadFile(f.log)
	var out []string
	for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if strings.HasPrefix(l, "NEW=") || strings.HasPrefix(l, "RESUME=") {
			out = append(out, l)
		}
	}
	return out
}

func TestNewCodexSession(t *testing.T) {
	f := newFixture(t, "FAKE_EXIT_NOW=1", "OPENAI_API_KEY=sk-leak")
	a := f.withCodex()
	if code := f.r.New(Opts{Account: "oa", Name: "relay", Prompt: "fix it", ClaudeArgs: []string{"-m", "gpt-fake"}}); code != 0 {
		t.Fatalf("exit %d: %s", code, f.err.String())
	}
	l := f.codexLaunches()
	if len(l) != 1 {
		t.Fatalf("launches = %v (stderr %s)", l, f.err.String())
	}
	codexID := field(l[0], "NEW")
	if field(l[0], "HOME") != a.ConfigDir || field(l[0], "CWD") != f.r.Cwd || field(l[0], "KEY") != "" {
		t.Errorf("launch env: %s", l[0])
	}
	if got := field(l[0], "ARGV"); got != "--no-daemon -m gpt-fake fix it" {
		t.Errorf("argv = %q", got)
	}
	if !strings.Contains(f.err.String(), "OPENAI_API_KEY") {
		t.Errorf("no note about the stripped key: %s", f.err.String())
	}
	// The provisional id is gone; the session carries Codex's own id.
	s := f.onlySession()
	if s.ID != codexID || s.Agent != store.AgentCodex || s.Profile != "oa" || s.Name != "relay" || s.State != store.StateEnded {
		t.Errorf("session = %+v", s)
	}
	if s.Model != "gpt-fake" || s.ContextPct == nil || *s.ContextPct != 25 || !strings.HasSuffix(s.TranscriptPath, codexID+".jsonl") {
		t.Errorf("live details = model %q ctx %v path %q", s.Model, s.ContextPct, s.TranscriptPath)
	}
	if s.Identity.Email != "me@example.com" {
		t.Errorf("identity = %+v", s.Identity)
	}
	// The rate limits Codex reported are the account's usage.
	var u store.Usage
	if err := store.ReadJSON(f.p.UsageFile(s.Identity.Key("oa")), &u); err != nil {
		t.Fatal(err)
	}
	if u.FiveHour == nil || u.FiveHour.UsedPct != 33 || u.SevenDay == nil || u.SevenDay.UsedPct != 66 || u.Plan != "plus" {
		t.Errorf("usage = %+v", u)
	}
	// Written through the account's link into the shared store.
	if _, err := codex.Find(f.p.CodexDir, codexID); err != nil {
		t.Errorf("session log not in the shared store: %v", err)
	}
}

func TestCodexSessionGoesIdleWhileRunning(t *testing.T) {
	f := newFixture(t)
	f.withCodex()
	s, stop := f.startAsync(func() int { return f.r.New(Opts{Codex: true}) })
	if s.Agent != store.AgentCodex || s.Profile != "oa" || s.WrapperPID != os.Getpid() {
		t.Errorf("running session = %+v", s)
	}
	if code := stop(); code != 0 {
		t.Errorf("exit %d: %s", code, f.err.String())
	}
}

func TestResumeCodexSession(t *testing.T) {
	f := newFixture(t, "FAKE_EXIT_NOW=1")
	f.withCodex()
	if code := f.r.New(Opts{Codex: true}); code != 0 {
		t.Fatalf("new: %s", f.err.String())
	}
	id := f.onlySession().ID
	// A second Codex account can pick it up: the logs are shared.
	b, err := accounts.CreateKind(f.p, "oa2", accounts.KindCodex)
	if err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(filepath.Dir(f.r.Cwd), "elsewhere")
	os.MkdirAll(other, 0o755)
	f.r.Cwd = other
	if code := f.r.Resume(Opts{SessionRef: id[:8], Account: "oa2", Force: true}); code != 0 {
		t.Fatalf("resume exit: %s", f.err.String())
	}
	l := f.codexLaunches()
	if len(l) != 2 || field(l[1], "RESUME") != id || field(l[1], "HOME") != b.ConfigDir {
		t.Fatalf("launches = %v", l)
	}
	if field(l[1], "CWD") == other {
		t.Error("resumed outside the session's own directory")
	}
	s := f.onlySession()
	if s.Profile != "oa2" || s.State != store.StateEnded || len(s.Spans) != 2 {
		t.Errorf("session = %+v", s)
	}
}

func TestCodexAccountKinds(t *testing.T) {
	f := newFixture(t, "FAKE_EXIT_NOW=1")
	f.withCodex()
	if code := f.r.New(Opts{Codex: true, Account: "work"}); code == 0 || !strings.Contains(f.err.String(), "Claude account") {
		t.Errorf("Codex on a Claude account: %d %s", code, f.err.String())
	}
	if code := f.r.New(Opts{Account: "default", ClaudeArgs: nil}); code != 0 {
		t.Fatalf("claude: %s", f.err.String())
	}
	id := f.onlySession().ID
	f.transcriptFor(id, time.Hour)
	if code := f.r.Resume(Opts{SessionRef: id, Account: "oa"}); code == 0 || !strings.Contains(f.err.String(), "Codex account") {
		t.Errorf("Claude session on a Codex account: %d %s", code, f.err.String())
	}
	// With no account named, a Codex launch only considers Codex accounts.
	name, err := ChooseAccount(f.p, f.r.Cwd, Opts{Codex: true}, "work", project.Settings{}, nil)
	if err != nil || name != "oa" {
		t.Errorf("chose %q, %v", name, err)
	}
}

func TestCodexClosedBeforeFirstMessageLeavesNothing(t *testing.T) {
	f := newFixture(t, "FAKE_EXIT_NOW=1", "FAKE_NO_ROLLOUT=1")
	f.withCodex()
	if code := f.r.New(Opts{Codex: true}); code != 0 {
		t.Fatalf("exit: %s", f.err.String())
	}
	if ss := store.LoadSessions(f.p); len(ss) != 0 {
		t.Errorf("left %+v", ss)
	}
}

func TestSwitchRefusesCodex(t *testing.T) {
	f := newFixture(t)
	f.withCodex()
	s, _ := f.startAsync(func() int { return f.r.New(Opts{Codex: true}) })
	if _, err := Switch(f.p, s.ID, "default", SwitchOpts{}); err == nil || !strings.Contains(err.Error(), "Codex") {
		t.Errorf("switch: %v", err)
	}
}
