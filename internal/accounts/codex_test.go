package accounts

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"claude-sessions/internal/paths"
)

func codexPaths(t *testing.T) paths.Paths {
	t.Helper()
	p := testPaths(t)
	p.CodexDir = filepath.Join(filepath.Dir(p.ClaudeDir), ".codex")
	os.MkdirAll(p.CodexDir, 0o700)
	return p
}

func fakeJWT(claims map[string]any) string {
	b, _ := json.Marshal(claims)
	return "eyJhbGciOiJSUzI1NiJ9." + base64.RawURLEncoding.EncodeToString(b) + ".sig"
}

func TestCodexAccount(t *testing.T) {
	p := codexPaths(t)
	os.WriteFile(filepath.Join(p.CodexDir, "config.toml"), []byte("model = \"gpt-5-codex\"\n"), 0o600)
	a, err := CreateKind(p, "oa", KindCodex)
	if err != nil {
		t.Fatal(err)
	}
	if !a.IsCodex() || a.ConfigDir != p.AccountDir("oa") {
		t.Fatalf("account = %+v", a)
	}
	for _, n := range []string{"sessions", "config.toml", "skills", "rules"} {
		if !isLinkTo(t, filepath.Join(a.ConfigDir, n), filepath.Join(p.CodexDir, n)) {
			t.Errorf("%s is not linked to the shared Codex store", n)
		}
	}
	if _, err := os.Lstat(filepath.Join(a.ConfigDir, "projects")); !os.IsNotExist(err) {
		t.Errorf("a Codex account got Claude's links: %v", err)
	}
	got, ok := Get(p, "oa")
	if !ok || !got.IsCodex() {
		t.Errorf("kind not stored: %+v", got)
	}

	if id := IdentityOf(a); id.Known {
		t.Errorf("signed out account has identity %+v", id)
	}
	auth := map[string]any{"OPENAI_API_KEY": nil, "tokens": map[string]any{
		"id_token": fakeJWT(map[string]any{"email": "me@example.com", "https://api.openai.com/auth": map[string]any{
			"chatgpt_plan_type": "pro", "chatgpt_account_id": "acct-1",
			"organizations": []map[string]any{{"title": "Personal", "is_default": true}},
		}}),
		"access_token": "secret", "account_id": "acct-1",
	}}
	b, _ := json.Marshal(auth)
	os.WriteFile(filepath.Join(a.ConfigDir, "auth.json"), b, 0o600)
	id := IdentityOf(a)
	if !id.Known || id.Email != "me@example.com" || id.Plan != "pro" || id.AccountID != "acct-1" || id.OrgName != "Personal" {
		t.Errorf("identity = %+v", id)
	}
	if id.Key("oa") == (IdentityOf(Account{Name: "default", ConfigDir: p.ClaudeDir})).Key("default") {
		t.Error("usage keys collide")
	}

	env := Environ(p, a, []string{"PATH=/bin", "OPENAI_API_KEY=sk-x", "CODEX_HOME=/elsewhere", "ANTHROPIC_API_KEY=keep"})
	joined := strings.Join(env, " ")
	if !strings.Contains(joined, "CODEX_HOME="+a.ConfigDir) || strings.Contains(joined, "sk-x") || strings.Contains(joined, "/elsewhere") || strings.Contains(joined, "CLAUDE_CONFIG_DIR") {
		t.Errorf("env = %v", env)
	}
}

func TestCodexAPIKeyLogin(t *testing.T) {
	p := codexPaths(t)
	a, _ := CreateKind(p, "key", KindCodex)
	os.WriteFile(filepath.Join(a.ConfigDir, "auth.json"), []byte(`{"OPENAI_API_KEY":"sk-123"}`), 0o600)
	if id := IdentityOf(a); !id.Known || id.Plan != "api" {
		t.Errorf("identity = %+v", id)
	}
}

func TestCodexPrivateSessionsIsAnError(t *testing.T) {
	p := codexPaths(t)
	a, _ := CreateKind(p, "oa", KindCodex)
	os.Remove(filepath.Join(a.ConfigDir, "sessions"))
	os.MkdirAll(filepath.Join(a.ConfigDir, "sessions"), 0o700)
	if err := EnsureLinks(p, a); err == nil {
		t.Error("a private sessions directory should be refused")
	}
}

func TestUnknownKind(t *testing.T) {
	p := testPaths(t)
	if _, err := CreateKind(p, "x", "gemini"); err == nil {
		t.Error("unknown kind accepted")
	}
}
