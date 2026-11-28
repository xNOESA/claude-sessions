// Package coord lets sessions working on the same repository see each other.
//
// Sessions run in separate processes, often under different accounts, and
// each sees only its own branch. Two of them editing the same file on
// different branches find out at merge time. coord records which files each
// session edits (from its PostToolUse hook), lets a session claim paths and
// leave notes, and answers "who else is working here, and on what".
//
// A repository is identified by its git common directory, so every worktree
// of a clone is the same repository and a file is the same file in all of
// them (its path relative to the worktree). Everything lives in cs's state
// directory, which sandboxed sessions may already write, and needs no
// network, server or login. Sessions on other machines arrive through the
// hub package as a cached file (remote.go).
package coord

import (
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"claude-sessions/internal/paths"
	"claude-sessions/internal/store"
)

// Window is how far back an edit still counts as current work.
const Window = 12 * time.Hour

// maxEdits bounds a session's record.
const maxEdits = 300

// Loc places a file in its repository.
type Loc struct {
	Repo     string // git common directory, absolute: the repository's identity
	Worktree string // top of the worktree holding the file
	Branch   string // the worktree's branch, or "" when detached or unknown
	Rel      string // the file's path inside the worktree, slash-separated
}

// Name is a short label for the repository: its main checkout's directory name.
func (l Loc) Name() string { return RepoName(l.Repo) }

// RepoName labels a repository by the directory holding its .git.
func RepoName(repo string) string {
	if filepath.Base(repo) == ".git" {
		return filepath.Base(filepath.Dir(repo))
	}
	return strings.TrimSuffix(filepath.Base(repo), ".git")
}

// Locate finds the repository, worktree and relative path of p, reading
// only the filesystem (no git process), so it is fast and cannot be steered
// by a repository's own configuration. p need not exist yet.
func Locate(p string) (Loc, bool) {
	p, err := filepath.Abs(p)
	if err != nil {
		return Loc{}, false
	}
	p = filepath.Clean(p)
	for dir := p; ; {
		dotgit := filepath.Join(dir, ".git")
		if st, err := os.Stat(dotgit); err == nil {
			loc := Loc{Worktree: dir}
			gitdir := dotgit
			if st.IsDir() {
				loc.Repo = dotgit
			} else {
				b, err := os.ReadFile(dotgit)
				if err != nil {
					return Loc{}, false
				}
				g, ok := strings.CutPrefix(strings.TrimSpace(string(b)), "gitdir:")
				if !ok {
					return Loc{}, false
				}
				gitdir = strings.TrimSpace(g)
				if !filepath.IsAbs(gitdir) {
					gitdir = filepath.Join(dir, gitdir)
				}
				loc.Repo = commonDir(gitdir)
			}
			loc.Branch = branch(gitdir)
			if rel, err := filepath.Rel(dir, p); err == nil && rel != "." {
				loc.Rel = filepath.ToSlash(rel)
			}
			loc.Repo = filepath.Clean(loc.Repo)
			return loc, true
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return Loc{}, false
		}
		dir = parent
	}
}

// commonDir returns the common directory of a worktree's git directory.
func commonDir(gitdir string) string {
	if b, err := os.ReadFile(filepath.Join(gitdir, "commondir")); err == nil {
		c := strings.TrimSpace(string(b))
		if !filepath.IsAbs(c) {
			c = filepath.Join(gitdir, c)
		}
		return filepath.Clean(c)
	}
	return gitdir
}

func branch(gitdir string) string {
	b, err := os.ReadFile(filepath.Join(gitdir, "HEAD"))
	if err != nil {
		return ""
	}
	ref, ok := strings.CutPrefix(strings.TrimSpace(string(b)), "ref: refs/heads/")
	if !ok {
		return ""
	}
	return ref
}

// Edit is one file a session changed.
type Edit struct {
	Repo, Worktree, Branch, Rel string
	At                          time.Time
	Machine                     string `json:",omitempty"` // set for an edit on another machine
	Place                       string `json:",omitempty"` // its worktree there, as a label
}

// Record is what coord keeps per session.
type Record struct {
	Session string
	Edits   []Edit
	Told    string // digest of the last peers summary shown to the session
}

func recordFile(p paths.Paths, id string) string {
	return filepath.Join(p.CoordDir(), "sessions", id+".json")
}

func validID(id string) bool {
	return id != "" && id == filepath.Base(id) && !strings.HasPrefix(id, ".")
}

// LoadRecord returns a session's record (empty if none).
func LoadRecord(p paths.Paths, id string) Record {
	var r Record
	if validID(id) {
		_ = store.ReadJSON(recordFile(p, id), &r)
	}
	r.Session = id
	return r
}

// UpdateRecord applies fn to a session's record under its lock.
func UpdateRecord(p paths.Paths, id string, fn func(*Record)) error {
	if !validID(id) {
		return errors.New("bad session id")
	}
	f := recordFile(p, id)
	return store.WithFileLock(f, func() error {
		var r Record
		_ = store.ReadJSON(f, &r)
		r.Session = id
		fn(&r)
		return store.WriteJSON(f, &r)
	})
}

// NoteEdit records that a session edited the file at loc.
func NoteEdit(p paths.Paths, id string, loc Loc, at time.Time) error {
	RememberRepo(p, loc.Repo)
	return UpdateRecord(p, id, func(r *Record) {
		kept := r.Edits[:0]
		for _, e := range r.Edits {
			if !(e.Repo == loc.Repo && e.Worktree == loc.Worktree && e.Rel == loc.Rel) {
				kept = append(kept, e)
			}
		}
		r.Edits = append(kept, Edit{Repo: loc.Repo, Worktree: loc.Worktree, Branch: loc.Branch, Rel: loc.Rel, At: at})
		if n := len(r.Edits); n > maxEdits {
			r.Edits = append([]Edit(nil), r.Edits[n-maxEdits:]...)
		}
	})
}

// Claim marks paths a session intends to change.
type Claim struct {
	Session, Repo, Pattern, Note string
	At                           time.Time
}

// Matches reports whether rel falls under the claim's pattern: the path
// itself, anything below it, or a glob match (`*` within one segment).
func (c Claim) Matches(rel string) bool {
	pat := strings.TrimSuffix(c.Pattern, "/")
	pat = strings.TrimSuffix(pat, "/**")
	if rel == pat || strings.HasPrefix(rel, pat+"/") {
		return true
	}
	ok, _ := path.Match(c.Pattern, rel)
	return ok
}

// Note is a message a session left for the others in a repository.
type Note struct {
	Session, Name, Repo, Text string
	At                        time.Time
	Machine                   string `json:",omitempty"` // set for a note left on another machine
}

func claimsFile(p paths.Paths) string { return filepath.Join(p.CoordDir(), "claims.json") }
func notesFile(p paths.Paths) string  { return filepath.Join(p.CoordDir(), "notes.json") }

// Live reports whether a session is running under cs now.
func Live(p paths.Paths, s store.Session) bool {
	return s.Managed && store.IsLocked(p, s.ID)
}

func liveSet(p paths.Paths) map[string]store.Session {
	out := map[string]store.Session{}
	for _, s := range store.LoadSessions(p) {
		if Live(p, s) {
			out[s.ID] = s
		}
	}
	return out
}

// AddClaims claims patterns in repo for a session. Claims of sessions that
// are no longer running are dropped on the way.
func AddClaims(p paths.Paths, id, repo string, patterns []string, note string, now time.Time) error {
	live := liveSet(p)
	f := claimsFile(p)
	return store.WithFileLock(f, func() error {
		var cs []Claim
		_ = store.ReadJSON(f, &cs)
		kept := cs[:0]
		for _, c := range cs {
			_, alive := live[c.Session]
			if !alive && c.Session != id {
				continue
			}
			dup := false
			for _, pat := range patterns {
				if c.Session == id && c.Repo == repo && c.Pattern == pat {
					dup = true
				}
			}
			if !dup {
				kept = append(kept, c)
			}
		}
		for _, pat := range patterns {
			kept = append(kept, Claim{Session: id, Repo: repo, Pattern: pat, Note: note, At: now})
		}
		return store.WriteJSON(f, kept)
	})
}

// Release drops a session's claims in repo: those for the given patterns,
// or all of them when none are given. It returns how many were dropped.
func Release(p paths.Paths, id, repo string, patterns []string) (int, error) {
	f := claimsFile(p)
	n := 0
	err := store.WithFileLock(f, func() error {
		var cs []Claim
		_ = store.ReadJSON(f, &cs)
		kept := cs[:0]
		for _, c := range cs {
			drop := c.Session == id && c.Repo == repo
			if drop && len(patterns) > 0 {
				drop = false
				for _, pat := range patterns {
					if c.Pattern == pat {
						drop = true
					}
				}
			}
			if drop {
				n++
			} else {
				kept = append(kept, c)
			}
		}
		return store.WriteJSON(f, kept)
	})
	return n, err
}

// AddNote leaves a note in repo. Notes older than a week are dropped.
func AddNote(p paths.Paths, n Note) error {
	f := notesFile(p)
	return store.WithFileLock(f, func() error {
		var ns []Note
		_ = store.ReadJSON(f, &ns)
		kept := ns[:0]
		for _, x := range ns {
			if n.At.Sub(x.At) < 7*24*time.Hour {
				kept = append(kept, x)
			}
		}
		return store.WriteJSON(f, append(kept, n))
	})
}

// Notes returns repo's notes newer than since, oldest first, including
// those left on other machines.
func Notes(p paths.Paths, repo string, since time.Time) []Note {
	var ns, out []Note
	_ = store.ReadJSON(notesFile(p), &ns)
	for _, n := range ns {
		if n.Repo == repo && n.At.After(since) {
			out = append(out, n)
		}
	}
	out = append(out, remoteNotes(p, repo, since, time.Now())...)
	sort.SliceStable(out, func(i, j int) bool { return out[i].At.Before(out[j].At) })
	return out
}

// Reserve takes name in repo for a session, once: the first caller gets it,
// everyone after is told who has it. Use it for anything numbered by "the
// next free one", such as a decision record number.
func Reserve(p paths.Paths, repo, name, id, label string, now time.Time) (ok bool, holder Reservation, err error) {
	if name == "" || strings.ContainsAny(name, "/\\\x00") || name == "." || name == ".." {
		return false, holder, errors.New("a name cannot be empty or contain / or \\")
	}
	dir := filepath.Join(p.CoordDir(), "reserved", repoKey(repo))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return false, holder, err
	}
	f := filepath.Join(dir, name+".json")
	mine := Reservation{Name: name, Session: id, Label: label, At: now}
	b, _ := json.Marshal(mine)
	fh, err := os.OpenFile(f, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			_ = store.ReadJSON(f, &holder)
			return false, holder, nil
		}
		return false, holder, err
	}
	_, werr := fh.Write(b)
	cerr := fh.Close()
	if werr != nil {
		return false, holder, werr
	}
	return true, mine, cerr
}

// Reservation is who reserved a name.
type Reservation struct {
	Name, Session, Label string
	At                   time.Time
}

func repoKey(repo string) string {
	h := sha1.Sum([]byte(repo))
	return RepoName(repo) + "-" + hex.EncodeToString(h[:4])
}

// Peer is another live session working in the same repository.
type Peer struct {
	Machine string // "" for this machine
	Session store.Session
	Edits   []Edit  // in this repository, within Window, newest first
	Claims  []Claim // in this repository
}

// Label names the peer for people: its name, else its id's start.
func (pr Peer) Label() string {
	if pr.Session.Name != "" {
		return pr.Session.Name
	}
	if len(pr.Session.ID) >= 8 {
		return pr.Session.ID[:8]
	}
	return pr.Session.ID
}

// Who is the peer's account, as shown to people.
func (pr Peer) Who() string {
	if pr.Session.Identity.Email != "" {
		return pr.Session.Identity.Email
	}
	return pr.Session.Profile
}

// Peers returns the live sessions other than self that work in repo: those
// started in it, and those that edited it within Window.
func Peers(p paths.Paths, repo, self string, now time.Time) []Peer {
	var claims []Claim
	_ = store.ReadJSON(claimsFile(p), &claims)
	var out []Peer
	for _, s := range store.LoadSessions(p) {
		if s.ID == self || !Live(p, s) {
			continue
		}
		pr := Peer{Session: s}
		for _, e := range LoadRecord(p, s.ID).Edits {
			if e.Repo == repo && now.Sub(e.At) < Window {
				pr.Edits = append(pr.Edits, e)
			}
		}
		sort.Slice(pr.Edits, func(i, j int) bool { return pr.Edits[i].At.After(pr.Edits[j].At) })
		for _, c := range claims {
			if c.Session == s.ID && c.Repo == repo {
				pr.Claims = append(pr.Claims, c)
			}
		}
		inRepo := false
		if loc, ok := Locate(s.Cwd); ok && loc.Repo == repo {
			inRepo = true
		}
		if inRepo || len(pr.Edits) > 0 || len(pr.Claims) > 0 {
			out = append(out, pr)
		}
	}
	out = append(out, remotePeers(p, repo, self, now)...)
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Machine != out[j].Machine {
			return out[i].Machine < out[j].Machine // this machine first
		}
		return out[i].Label() < out[j].Label()
	})
	return out
}

// Hit is another session's current work on one file.
type Hit struct {
	Peer  Peer
	Edit  *Edit  // its latest edit of the file, if any
	Claim *Claim // a claim covering the file, if any
}

// Touching returns the other live sessions that edited or claimed the file
// at loc (the same path in any worktree of the repository).
func Touching(p paths.Paths, loc Loc, self string, now time.Time) []Hit {
	var out []Hit
	for _, pr := range Peers(p, loc.Repo, self, now) {
		h := Hit{Peer: pr}
		for i := range pr.Edits {
			if pr.Edits[i].Rel == loc.Rel {
				h.Edit = &pr.Edits[i]
				break
			}
		}
		for i := range pr.Claims {
			if pr.Claims[i].Matches(loc.Rel) {
				h.Claim = &pr.Claims[i]
				break
			}
		}
		if h.Edit != nil || h.Claim != nil {
			out = append(out, h)
		}
	}
	return out
}

// RepoView is everything coord knows about one repository, for dashboards.
type RepoView struct {
	Repo, Name string
	Sessions   []SessionView
	Overlaps   []Overlap // files more than one live session edited or claimed
	Notes      []Note    // last 24 hours
}

// SessionView is one live session's work in a repository.
type SessionView struct {
	ID, Name, Who, Profile, State string
	Machine                       string `json:",omitempty"` // "" for this machine
	Edits                         []Edit
	Claims                        []Claim
}

// Overlap is a file that several live sessions are working on.
type Overlap struct {
	Rel      string
	Sessions []string // session ids
	Branches []string // distinct branches it was edited on
}

// Overview groups every live session's current work by repository.
func Overview(p paths.Paths, now time.Time) []RepoView {
	repos := map[string]bool{}
	for _, s := range store.LoadSessions(p) {
		if !Live(p, s) {
			continue
		}
		if loc, ok := Locate(s.Cwd); ok {
			repos[loc.Repo] = true
		}
		for _, e := range LoadRecord(p, s.ID).Edits {
			if now.Sub(e.At) < Window {
				repos[e.Repo] = true
			}
		}
	}
	for _, repo := range remoteRepos(p, now) {
		repos[repo] = true
	}
	out := []RepoView{}
	for repo := range repos {
		v := RepoView{Repo: repo, Name: RepoName(repo), Notes: Notes(p, repo, now.Add(-24*time.Hour))}
		touch := map[string]map[string]bool{}
		branches := map[string]map[string]bool{}
		for _, pr := range Peers(p, repo, "", now) {
			v.Sessions = append(v.Sessions, SessionView{ID: pr.Session.ID, Name: pr.Label(), Who: pr.Who(), Machine: pr.Machine,
				Profile: pr.Session.Profile, State: pr.Session.State, Edits: pr.Edits, Claims: pr.Claims})
			mark := func(rel, branch string) {
				if touch[rel] == nil {
					touch[rel], branches[rel] = map[string]bool{}, map[string]bool{}
				}
				touch[rel][pr.Session.ID] = true
				if branch != "" {
					branches[rel][branch] = true
				}
			}
			for _, e := range pr.Edits {
				mark(e.Rel, e.Branch)
			}
			for _, c := range pr.Claims {
				mark(c.Pattern, "")
			}
		}
		// A claim on a directory overlaps the files edited below it.
		for _, sv := range v.Sessions {
			for _, c := range sv.Claims {
				for rel := range touch {
					if rel != c.Pattern && c.Matches(rel) {
						touch[rel][sv.ID] = true
					}
				}
			}
		}
		for rel, ids := range touch {
			if len(ids) < 2 {
				continue
			}
			o := Overlap{Rel: rel}
			for id := range ids {
				o.Sessions = append(o.Sessions, id)
			}
			for b := range branches[rel] {
				o.Branches = append(o.Branches, b)
			}
			sort.Strings(o.Sessions)
			sort.Strings(o.Branches)
			v.Overlaps = append(v.Overlaps, o)
		}
		sort.Slice(v.Overlaps, func(i, j int) bool { return v.Overlaps[i].Rel < v.Overlaps[j].Rel })
		if len(v.Sessions) > 0 || len(v.Notes) > 0 {
			out = append(out, v)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// WhoWhere is the peer's account and, for a session on another machine,
// which machine: "ana@acme.com on studio".
func (pr Peer) WhoWhere() string {
	if pr.Machine != "" {
		return pr.Who() + " on " + pr.Machine
	}
	return pr.Who()
}
