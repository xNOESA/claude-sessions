package coord

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"claude-sessions/internal/paths"
	"claude-sessions/internal/store"
)

// repo makes a git repository with one commit and a second worktree on its
// own branch, and returns the main checkout and the worktree.
func repo(t *testing.T) (string, string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	d := t.TempDir()
	main := filepath.Join(d, "proj")
	run := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	os.MkdirAll(main, 0o755)
	run(main, "init", "-q", "-b", "main")
	os.WriteFile(filepath.Join(main, "Makefile"), []byte("all:\n"), 0o644)
	run(main, "add", ".")
	run(main, "commit", "-q", "-m", "init")
	run(main, "worktree", "add", "-q", "-b", "feature", ".worktrees/feature")
	main, _ = filepath.EvalSymlinks(main)
	return main, filepath.Join(main, ".worktrees", "feature")
}

func TestLocateMainCheckoutAndWorktree(t *testing.T) {
	main, wt := repo(t)
	a, ok := Locate(filepath.Join(main, "Makefile"))
	if !ok || a.Repo != filepath.Join(main, ".git") || a.Worktree != main || a.Rel != "Makefile" || a.Branch != "main" {
		t.Fatalf("main checkout: %+v %v", a, ok)
	}
	b, ok := Locate(filepath.Join(wt, "sub", "new.go")) // need not exist
	if !ok || b.Repo != a.Repo || b.Worktree != wt || b.Rel != "sub/new.go" || b.Branch != "feature" {
		t.Fatalf("worktree: %+v %v", b, ok)
	}
	if a.Name() != "proj" {
		t.Errorf("name = %q", a.Name())
	}
	if _, ok := Locate(t.TempDir()); ok {
		t.Error("a directory outside any repository was located")
	}
}

type world struct {
	t       *testing.T
	p       paths.Paths
	release []func()
}

func newWorld(t *testing.T) *world {
	w := &world{t: t, p: paths.Paths{Home: filepath.Join(t.TempDir(), "cs")}}
	t.Cleanup(func() {
		for _, r := range w.release {
			r()
		}
	})
	return w
}

// live makes a running cs session named name, started in cwd.
func (w *world) live(id, name, cwd string) {
	w.t.Helper()
	if err := store.UpdateSession(w.p, id, func(s *store.Session) {
		s.Managed, s.Name, s.Cwd, s.Profile = true, name, cwd, "work"
		s.Identity.Email = name + "@acme.com"
	}); err != nil {
		w.t.Fatal(err)
	}
	rel, err := store.AcquireLock(w.p, id)
	if err != nil {
		w.t.Fatal(err)
	}
	w.release = append(w.release, rel)
}

func TestTouchingAcrossWorktreesAndClaims(t *testing.T) {
	main, wt := repo(t)
	w := newWorld(t)
	now := time.Now()
	w.live("aaaa1111", "me", main)
	w.live("bbbb2222", "peer", main)

	inWT, _ := Locate(filepath.Join(wt, "Makefile"))
	if err := NoteEdit(w.p, "bbbb2222", inWT, now.Add(-10*time.Minute)); err != nil {
		t.Fatal(err)
	}
	mine, _ := Locate(filepath.Join(main, "Makefile"))
	hits := Touching(w.p, mine, "aaaa1111", now)
	if len(hits) != 1 || hits[0].Peer.Label() != "peer" || hits[0].Edit == nil || hits[0].Edit.Branch != "feature" {
		t.Fatalf("hits = %+v", hits)
	}
	if got := Touching(w.p, mine, "bbbb2222", now); len(got) != 0 {
		t.Errorf("a session's own edits came back as a peer's: %+v", got)
	}
	warn := Warning(hits, mine, now)
	for _, want := range []string{"Makefile", `"peer"`, "branch feature", ".worktrees/feature", "10m ago"} {
		if !strings.Contains(warn, want) {
			t.Errorf("warning lacks %q:\n%s", want, warn)
		}
	}
	if strings.Contains(warn, "SAME WORKING COPY") {
		t.Error("a different worktree was called the same working copy")
	}

	// A claim covers paths below it, even with no edit.
	if err := AddClaims(w.p, "bbbb2222", mine.Repo, []string{"core/ledger"}, "rewriting the relay", now); err != nil {
		t.Fatal(err)
	}
	relay, _ := Locate(filepath.Join(main, "core", "ledger", "relay.go"))
	hits = Touching(w.p, relay, "aaaa1111", now)
	if len(hits) != 1 || hits[0].Claim == nil || hits[0].Edit != nil {
		t.Fatalf("claim hits = %+v", hits)
	}
	if n, _ := Release(w.p, "bbbb2222", mine.Repo, nil); n != 1 {
		t.Errorf("released %d claims, want 1", n)
	}
	if len(Touching(w.p, relay, "aaaa1111", now)) != 0 {
		t.Error("a released claim still counts")
	}
}

func TestOldEditsAndStoppedSessionsDoNotCount(t *testing.T) {
	main, _ := repo(t)
	w := newWorld(t)
	now := time.Now()
	w.live("aaaa1111", "me", main)
	loc, _ := Locate(filepath.Join(main, "Makefile"))
	// A session that is not running (no lock held).
	store.UpdateSession(w.p, "cccc3333", func(s *store.Session) { s.Managed, s.Name, s.Cwd = true, "gone", main })
	NoteEdit(w.p, "cccc3333", loc, now)
	w.live("dddd4444", "old", t.TempDir())
	NoteEdit(w.p, "dddd4444", loc, now.Add(-Window-time.Minute))
	if hits := Touching(w.p, loc, "aaaa1111", now); len(hits) != 0 {
		t.Errorf("hits = %+v", hits)
	}
	if peers := Peers(w.p, loc.Repo, "aaaa1111", now); len(peers) != 0 {
		t.Errorf("peers = %+v", peers)
	}
}

func TestSummaryAndDigest(t *testing.T) {
	main, wt := repo(t)
	w := newWorld(t)
	now := time.Now()
	w.live("aaaa1111", "me", main)
	repoDir := filepath.Join(main, ".git")
	if s := Summary(w.p, repoDir, "aaaa1111", now); s != "" {
		t.Errorf("summary with no peers = %q", s)
	}
	w.live("bbbb2222", "peer", wt)
	d1 := Digest(w.p, repoDir, "aaaa1111", now)
	loc, _ := Locate(filepath.Join(wt, "api", "routes.go"))
	NoteEdit(w.p, "bbbb2222", loc, now)
	AddNote(w.p, Note{Session: "bbbb2222", Name: "peer", Repo: repoDir, Text: "main is red until #12 merges", At: now})
	s := Summary(w.p, repoDir, "aaaa1111", now)
	for _, want := range []string{"(proj)", `"peer" (peer@acme.com) edited: api/routes.go (branch feature`, "main is red until #12 merges"} {
		if !strings.Contains(s, want) {
			t.Errorf("summary lacks %q:\n%s", want, s)
		}
	}
	if d2 := Digest(w.p, repoDir, "aaaa1111", now.Add(time.Minute)); d2 == d1 {
		t.Error("digest did not change after an edit and a note")
	} else if Digest(w.p, repoDir, "aaaa1111", now.Add(2*time.Minute)) != d2 {
		t.Error("digest changed with time alone")
	}
}

func TestReserveOnce(t *testing.T) {
	w := newWorld(t)
	now := time.Now()
	ok, _, err := Reserve(w.p, "/r/.git", "ADR-0285", "aaaa1111", "me", now)
	if err != nil || !ok {
		t.Fatalf("first reserve: %v %v", ok, err)
	}
	ok, holder, err := Reserve(w.p, "/r/.git", "ADR-0285", "bbbb2222", "peer", now)
	if err != nil || ok || holder.Label != "me" {
		t.Fatalf("second reserve: %v %+v %v", ok, holder, err)
	}
	if ok, _, _ := Reserve(w.p, "/other/.git", "ADR-0285", "bbbb2222", "peer", now); !ok {
		t.Error("a name in another repository was refused")
	}
	if _, _, err := Reserve(w.p, "/r/.git", "../x", "a", "a", now); err == nil {
		t.Error("a name with a slash was accepted")
	}
}

func TestClaimMatches(t *testing.T) {
	for _, c := range []struct {
		pat, rel string
		want     bool
	}{
		{"core/ledger", "core/ledger/relay.go", true},
		{"core/ledger/", "core/ledger/relay.go", true},
		{"core/ledger/**", "core/ledger/a/b.go", true},
		{"core/ledger", "core/ledgers/x.go", false},
		{"Makefile", "Makefile", true},
		{"docs/*.md", "docs/plan.md", true},
		{"docs/*.md", "docs/sub/plan.md", false},
	} {
		if got := (Claim{Pattern: c.pat}).Matches(c.rel); got != c.want {
			t.Errorf("%q matches %q = %v", c.pat, c.rel, got)
		}
	}
}
