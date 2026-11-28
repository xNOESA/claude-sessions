package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"claude-sessions/internal/coord"
	"claude-sessions/internal/hub"
	"claude-sessions/internal/paths"
	"claude-sessions/internal/store"
)

const coordUsage = `usage: cs coord <command>   (run inside a session started by cs; works from any directory of the repository)

  cs coord peers [--json]               other live sessions in this repository and what they are editing
  cs coord claim <path>... [-m note]    tell the others you are changing these paths (a file, a directory, or a glob)
  cs coord release [path...]            drop your claims (all of them with no path)
  cs coord note <text>                  leave a note for the sessions in this repository
  cs coord notes                        the last day's notes
  cs coord reserve <name>               take a name once, e.g. ADR-0285; fails if another session has it
  cs coord overview --json              every repository with live sessions (for dashboards)
`

func cmdCoord(p paths.Paths, args []string) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		fmt.Print(coordUsage)
		return 0
	}
	now := time.Now()
	if args[0] == "overview" {
		// Dashboards ask for this; with no session running here nothing else
		// fetches the other machines' work.
		hub.SyncIfStale(p, 15*time.Second, 2*time.Second)
		return printJSON(coord.Overview(p, time.Now()))
	}
	cwd, err := os.Getwd()
	if err != nil {
		return fail(err.Error())
	}
	here, ok := coord.Locate(cwd)
	if !ok {
		return fail("coord: not inside a git repository")
	}
	self := os.Getenv("CS_SESSION_ID")
	label := self
	if s, ok := store.GetSession(p, self); ok && s.Name != "" {
		label = s.Name
	}
	needSelf := func() bool {
		if self == "" {
			fmt.Fprintln(os.Stderr, "cs: coord: this needs a session started by cs (CS_SESSION_ID is not set)")
			return false
		}
		return true
	}
	rest := args[1:]
	switch args[0] {
	case "peers":
		if len(rest) == 1 && rest[0] == "--json" {
			return printJSON(coord.Peers(p, here.Repo, self, now))
		}
		s := coord.Summary(p, here.Repo, self, now)
		if s == "" {
			s = fmt.Sprintf("No other live session is working in %s.\n", here.Name())
		}
		fmt.Print(s)
		return 0
	case "claim":
		if !needSelf() {
			return 1
		}
		var pats []string
		note := ""
		for i := 0; i < len(rest); i++ {
			if rest[i] == "-m" && i+1 < len(rest) {
				note = rest[i+1]
				i++
				continue
			}
			rel, err := repoPath(here, cwd, rest[i])
			if err != nil {
				return fail(err.Error())
			}
			pats = append(pats, rel)
		}
		if len(pats) == 0 {
			return fail("usage: cs coord claim <path>... [-m note]")
		}
		if err := coord.AddClaims(p, self, here.Repo, pats, note, now); err != nil {
			return fail(err.Error())
		}
		fmt.Printf("Claimed %s in %s.\n", strings.Join(pats, ", "), here.Name())
		for _, pat := range pats {
			for _, pr := range coord.Peers(p, here.Repo, self, now) {
				for _, e := range pr.Edits {
					if (coord.Claim{Pattern: pat}).Matches(e.Rel) {
						fmt.Printf("Note: %q (%s) edited %s %s (%s).\n", pr.Label(), pr.WhoWhere(), e.Rel, coord.Ago(now.Sub(e.At)), coord.Where(e))
					}
				}
			}
		}
		return 0
	case "release":
		if !needSelf() {
			return 1
		}
		var pats []string
		for _, a := range rest {
			rel, err := repoPath(here, cwd, a)
			if err != nil {
				return fail(err.Error())
			}
			pats = append(pats, rel)
		}
		n, err := coord.Release(p, self, here.Repo, pats)
		if err != nil {
			return fail(err.Error())
		}
		fmt.Printf("Released %d claim(s).\n", n)
		return 0
	case "note":
		if !needSelf() {
			return 1
		}
		text := strings.TrimSpace(strings.Join(rest, " "))
		if text == "" {
			return fail("usage: cs coord note <text>")
		}
		if err := coord.AddNote(p, coord.Note{Session: self, Name: label, Repo: here.Repo, Text: text, At: now}); err != nil {
			return fail(err.Error())
		}
		fmt.Println("Noted; the other sessions here see it on their next prompt.")
		return 0
	case "notes":
		ns := coord.Notes(p, here.Repo, now.Add(-24*time.Hour))
		if len(ns) == 0 {
			fmt.Println("No notes in the last day.")
		}
		for _, n := range ns {
			fmt.Printf("%s  %s: %s\n", coord.Ago(now.Sub(n.At)), n.Name, n.Text)
		}
		return 0
	case "reserve":
		if !needSelf() {
			return 1
		}
		if len(rest) != 1 {
			return fail("usage: cs coord reserve <name>")
		}
		if _, joined := hub.LoadConfig(p); joined {
			if id := coord.RepoID(here.Repo); id != "" {
				// Shared with other machines: only the hub can say who was first.
				r, err := hub.Reserve(p, hub.ReserveRequest{RepoID: id, Name: rest[0], Session: self, Label: label}, 10*time.Second)
				if err != nil {
					return fail("reserve: " + err.Error())
				}
				if !r.OK {
					fmt.Fprintf(os.Stderr, "%s is taken: reserved by %q on %s %s. Try the next one.\n", rest[0], r.Holder.Label, r.Holder.Machine, coord.Ago(now.Sub(r.Holder.At)))
					return 1
				}
				fmt.Printf("Reserved %s in %s, across every machine on the hub.\n", rest[0], here.Name())
				return 0
			}
		}
		ok, holder, err := coord.Reserve(p, here.Repo, rest[0], self, label, now)
		if err != nil {
			return fail(err.Error())
		}
		if !ok {
			fmt.Fprintf(os.Stderr, "%s is taken: reserved by %q %s. Try the next one.\n", rest[0], holder.Label, coord.Ago(now.Sub(holder.At)))
			return 1
		}
		fmt.Printf("Reserved %s in %s.\n", rest[0], here.Name())
		return 0
	}
	fmt.Fprint(os.Stderr, coordUsage)
	return 2
}

// repoPath turns a path given on the command line (relative to cwd, or
// absolute) into a path inside the repository, keeping a trailing glob.
func repoPath(here coord.Loc, cwd, arg string) (string, error) {
	abs := arg
	if !filepath.IsAbs(abs) {
		abs = filepath.Join(cwd, arg)
	}
	loc, ok := coord.Locate(abs)
	if !ok || loc.Repo != here.Repo {
		return "", fmt.Errorf("%s is not in this repository", arg)
	}
	if loc.Rel == "" {
		return "", fmt.Errorf("claim a path inside the repository, not all of it")
	}
	return loc.Rel, nil
}

func printJSON(v any) int {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return fail(err.Error())
	}
	fmt.Println(string(b))
	return 0
}
