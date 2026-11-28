package coord

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestNormalizeRemote(t *testing.T) {
	for in, want := range map[string]string{
		"https://github.com/xNOESA/incanus.git":          "github.com/xnoesa/incanus",
		"https://github.com/xNOESA/incanus":              "github.com/xnoesa/incanus",
		"https://user:tok@github.com/xNOESA/incanus.git": "github.com/xnoesa/incanus",
		"git@github.com:xNOESA/incanus.git":              "github.com/xnoesa/incanus",
		"ssh://git@github.com:22/xNOESA/incanus.git":     "github.com/xnoesa/incanus",
		"github.com:xNOESA/incanus":                      "github.com/xnoesa/incanus",
		"https://gitlab.example.com/a/b/c.git/":          "gitlab.example.com/a/b/c",
		"/srv/git/incanus.git":                           "",
		"../incanus":                                     "",
		"file:///srv/git/incanus.git":                    "",
		"":                                               "",
		"https://github.com":                             "",
	} {
		if got := NormalizeRemote(in); got != want {
			t.Errorf("NormalizeRemote(%q) = %q, want %q", in, got, want)
		}
	}
}

func setOrigin(t *testing.T, main, url string) {
	t.Helper()
	cmd := exec.Command("git", "remote", "add", "origin", url)
	cmd.Dir = main
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git remote add: %v\n%s", err, out)
	}
}

func TestRepoIDReadsOriginFromAWorktreeToo(t *testing.T) {
	main, wt := repo(t)
	gitDir := filepath.Join(main, ".git")
	if id := RepoID(gitDir); id != "" {
		t.Errorf("a repository with no remote got %q", id)
	}
	setOrigin(t, main, "git@github.com:xNOESA/Incanus.git")
	loc, _ := Locate(filepath.Join(wt, "Makefile"))
	if id := RepoID(loc.Repo); id != "github.com/xnoesa/incanus" {
		t.Errorf("RepoID = %q", id)
	}
}

// Two machines, each with its own clone of one repository: what machine B
// publishes shows up in machine A's peers, warnings, notes and overview.
func TestOtherMachinesWorkJoinsPeersWarningsNotesAndOverview(t *testing.T) {
	mainA, _ := repo(t)
	mainB, wtB := repo(t)
	setOrigin(t, mainA, "https://github.com/xNOESA/incanus.git")
	setOrigin(t, mainB, "git@github.com:xNOESA/incanus.git")
	a, b := newWorld(t), newWorld(t)
	now := time.Now()
	a.live("aaaa1111", "me", mainA)
	b.live("bbbb2222", "far", mainB)
	locB, _ := Locate(filepath.Join(wtB, "Makefile"))
	if err := NoteEdit(b.p, "bbbb2222", locB, now.Add(-5*time.Minute)); err != nil {
		t.Fatal(err)
	}
	AddClaims(b.p, "bbbb2222", locB.Repo, []string{"core/ledger"}, "rewriting the relay", now)
	AddNote(b.p, Note{Session: "bbbb2222", Name: "far", Repo: locB.Repo, Text: "main is red", At: now})

	snap := LocalSnapshot(b.p, "studio", now)
	if len(snap.Sessions) != 1 || len(snap.Sessions[0].Edits) != 1 || snap.Sessions[0].Edits[0].Place != ".worktrees/feature" || len(snap.Notes) != 1 {
		t.Fatalf("snapshot = %+v", snap)
	}
	for _, e := range snap.Sessions[0].Edits {
		if strings.Contains(e.Place, mainB) {
			t.Errorf("a local path left the machine: %q", e.Place)
		}
	}
	if err := SaveRemote(a.p, Remote{At: now, Machines: []Snapshot{snap}}); err != nil {
		t.Fatal(err)
	}

	locA, _ := Locate(filepath.Join(mainA, "Makefile"))
	hits := Touching(a.p, locA, "aaaa1111", now)
	if len(hits) != 1 || hits[0].Peer.Machine != "studio" || hits[0].Edit == nil {
		t.Fatalf("hits = %+v", hits)
	}
	warn := Warning(hits, locA, now)
	for _, want := range []string{`"far" (far@acme.com on studio)`, "branch feature", ".worktrees/feature", "on studio", "5m ago"} {
		if !strings.Contains(warn, want) {
			t.Errorf("warning lacks %q:\n%s", want, warn)
		}
	}
	if strings.Contains(warn, "SAME WORKING COPY") {
		t.Error("a checkout on another machine was called the same working copy")
	}
	relay, _ := Locate(filepath.Join(mainA, "core", "ledger", "relay.go"))
	if h := Touching(a.p, relay, "aaaa1111", now); len(h) != 1 || h[0].Claim == nil {
		t.Errorf("a remote claim did not cover a file below it: %+v", h)
	}
	if s := Summary(a.p, locA.Repo, "aaaa1111", now); !strings.Contains(s, `"far" on studio: main is red`) {
		t.Errorf("summary lacks the remote note:\n%s", s)
	}

	// The overview shows the repository even with no local session in it,
	// once this machine has seen it.
	a.release[0]()
	a.release = a.release[1:]
	if v := Overview(a.p, now); len(v) != 0 {
		t.Errorf("an unknown repository appeared: %+v", v)
	}
	RememberRepo(a.p, locA.Repo)
	v := Overview(a.p, now)
	if len(v) != 1 || len(v[0].Sessions) != 1 || v[0].Sessions[0].Machine != "studio" {
		t.Fatalf("overview = %+v", v)
	}

	// A view that stopped being refreshed is ignored.
	if h := Touching(a.p, locA, "aaaa1111", now.Add(RemoteMaxAge+time.Second)); len(h) != 0 {
		t.Errorf("stale remote work still counts: %+v", h)
	}
}

func TestLocalSnapshotLeavesOutRepositoriesWithoutARemote(t *testing.T) {
	main, _ := repo(t)
	w := newWorld(t)
	w.live("aaaa1111", "me", main)
	loc, _ := Locate(filepath.Join(main, "Makefile"))
	NoteEdit(w.p, "aaaa1111", loc, time.Now())
	if s := LocalSnapshot(w.p, "here", time.Now()); len(s.Sessions) != 0 || len(s.Notes) != 0 {
		t.Errorf("snapshot = %+v", s)
	}
}
