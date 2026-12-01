package accounts

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"claude-sessions/internal/paths"
	"claude-sessions/internal/store"
)

// A Codex account is a CODEX_HOME directory of its own: its own auth.json,
// with the session history and the user's configuration linked from the
// shared store (p.CodexDir, ~/.codex), so a session started under one Codex
// account can be resumed under another.
//
// Each account keeps its own login (auth.json), state databases and
// app-server socket; Codex resolves a session by id from its database or,
// failing that, by scanning sessions/, so a shared sessions/ is enough to
// resume anywhere. Codex writes through symlinks, so its own config edits
// (project trust, model choice) land in the shared config.toml.
var (
	codexRequiredDirs = []string{"sessions"}
	codexOptionalDirs = []string{"skills", "rules"}
	codexSharedFiles  = []string{"config.toml", "AGENTS.md", "history.jsonl", "session_index.jsonl"}
)

// CodexStrippedEnv are removed from every codex process cs starts: each
// would sign in some other way than the account's own login, or send its
// requests on behalf of another organization.
var CodexStrippedEnv = []string{"CODEX_API_KEY", "CODEX_ACCESS_TOKEN", "OPENAI_API_KEY", "OPENAI_ORGANIZATION", "OPENAI_PROJECT"}

func checkCodexLinks(p paths.Paths, a Account) (warnings []string, err error) {
	if p.CodexDir == "" {
		return nil, errors.New("no shared Codex directory (set CS_CODEX_DIR)")
	}
	if err := os.MkdirAll(a.ConfigDir, 0o700); err != nil {
		return nil, err
	}
	for _, n := range append(append([]string{}, codexRequiredDirs...), codexOptionalDirs...) {
		if err := os.MkdirAll(filepath.Join(p.CodexDir, n), 0o700); err != nil {
			return nil, err
		}
	}
	required := map[string]bool{}
	for _, n := range codexRequiredDirs {
		required[n] = true
	}
	names := append(append(append([]string{}, codexRequiredDirs...), codexOptionalDirs...), codexSharedFiles...)
	for _, n := range names {
		target := filepath.Join(p.CodexDir, n)
		if _, err := os.Stat(target); err != nil {
			continue
		}
		link := filepath.Join(a.ConfigDir, n)
		st, err := os.Lstat(link)
		if errors.Is(err, os.ErrNotExist) {
			if err := os.Symlink(target, link); err != nil {
				return warnings, err
			}
			continue
		}
		if err != nil {
			return warnings, err
		}
		problem := ""
		if st.Mode()&os.ModeSymlink == 0 {
			problem = fmt.Sprintf("%s is not a link to the shared %s", link, target)
		} else if got, _ := os.Readlink(link); got != target {
			problem = fmt.Sprintf("%s links to %s, not the shared %s", link, got, target)
		}
		if problem == "" {
			continue
		}
		if required[n] {
			return warnings, fmt.Errorf("%s; this account would keep its own %s and sessions could not move between accounts. Move it aside and try again", problem, n)
		}
		warnings = append(warnings, problem+"; account "+a.Name+" uses its own copy")
	}
	return warnings, nil
}

// codexIdentity reads who a CODEX_HOME is signed in to from the claims in
// auth.json's ID token. It reads no secret: the ID token only names the
// user, and its signature is not checked because nothing is granted on it.
func codexIdentity(dir string) store.Identity {
	var d struct {
		Mode   string  `json:"auth_mode"`
		APIKey *string `json:"OPENAI_API_KEY"`
		Tokens *struct {
			IDToken   string `json:"id_token"`
			AccountID string `json:"account_id"`
		} `json:"tokens"`
	}
	if store.ReadJSON(filepath.Join(dir, "auth.json"), &d) != nil {
		return store.Identity{}
	}
	if d.Tokens == nil || d.Tokens.IDToken == "" || d.Mode == "apikey" {
		if (d.APIKey != nil && *d.APIKey != "") || d.Mode == "apikey" {
			// An API-key login has no user; name it so the dashboard can say so.
			return store.Identity{Email: "API key", Known: true, Plan: "api", AccountID: "apikey-" + filepath.Base(dir)}
		}
		return store.Identity{}
	}
	c, ok := jwtClaims(d.Tokens.IDToken)
	if c.Email == "" {
		c.Email = c.Profile.Email
	}
	if !ok || c.Email == "" {
		return store.Identity{}
	}
	id := store.Identity{Email: c.Email, Plan: c.Auth.PlanType, AccountID: c.Auth.AccountID, Known: true}
	if id.AccountID == "" {
		id.AccountID = d.Tokens.AccountID
	}
	if id.AccountID == "" {
		id.AccountID = c.Auth.UserID
	}
	// Usage is per ChatGPT workspace, so that is the "organization".
	id.OrgID = "codex-" + id.AccountID
	for _, o := range c.Auth.Orgs {
		if o.Default && o.Title != "" {
			id.OrgName = o.Title
		}
	}
	return id
}

type codexClaims struct {
	Email   string `json:"email"`
	Profile struct {
		Email string `json:"email"`
	} `json:"https://api.openai.com/profile"`
	Auth struct {
		PlanType  string `json:"chatgpt_plan_type"`
		AccountID string `json:"chatgpt_account_id"`
		UserID    string `json:"chatgpt_user_id"`
		Orgs      []struct {
			Title   string `json:"title"`
			Default bool   `json:"is_default"`
		} `json:"organizations"`
	} `json:"https://api.openai.com/auth"`
}

func jwtClaims(token string) (codexClaims, bool) {
	var c codexClaims
	parts := strings.Split(token, ".")
	if len(parts) < 2 {
		return c, false
	}
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return c, false
	}
	return c, json.Unmarshal(b, &c) == nil
}

// codexEnviron returns env with CODEX_HOME set to the account's directory and
// the variables that would override its login removed.
func codexEnviron(a Account, env []string) []string {
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		if k == "CODEX_HOME" || isCodexStripped(k) {
			continue
		}
		out = append(out, kv)
	}
	return append(out, "CODEX_HOME="+a.ConfigDir)
}

func isCodexStripped(key string) bool {
	for _, s := range CodexStrippedEnv {
		if key == s {
			return true
		}
	}
	return false
}

// codexLoggedIn asks codex whether the account is signed in.
func codexLoggedIn(p paths.Paths, a Account) bool {
	ctx, cancel := context.WithTimeout(context.Background(), loggedInTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, p.CodexBin, "login", "status")
	cmd.Env = codexEnviron(a, os.Environ())
	cmd.WaitDelay = 500 * time.Millisecond
	return cmd.Run() == nil
}
