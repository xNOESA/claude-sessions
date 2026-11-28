package coord

import (
	"bufio"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"claude-sessions/internal/paths"
	"claude-sessions/internal/store"
)

// Sessions on other machines reach coord through a hub (package hub): each
// machine publishes a Snapshot of its live sessions' work, and the snapshots
// of the other machines are cached in coord/remote.json. Everything here only
// reads and writes local files; the network is the hub package's business.
//
// A repository is the same repository on two machines when its origin remote
// is the same (RepoID). Repositories without a remote stay on their machine.

// RemoteMaxAge is how old the cached view of other machines may be before it
// is ignored: the sync that keeps it fresh has stopped.
const RemoteMaxAge = 90 * time.Second

// Snapshot is one machine's live work, as published to the hub.
type Snapshot struct {
	Machine  string
	At       time.Time
	Sessions []RemoteSession `json:",omitempty"`
	Notes    []RemoteNote    `json:",omitempty"`
}

// RemoteSession is a live session as other machines see it.
type RemoteSession struct {
	ID, Name, Who, Profile, State string
	Repos                         []string      `json:",omitempty"` // RepoIDs it was started in
	Edits                         []RemoteEdit  `json:",omitempty"`
	Claims                        []RemoteClaim `json:",omitempty"`
}

// RemoteEdit is an edit, placed by RepoID; Place names its worktree.
type RemoteEdit struct {
	RepoID, Branch, Place, Rel string
	At                         time.Time
}

// RemoteClaim is a claim, placed by RepoID.
type RemoteClaim struct {
	RepoID, Pattern, Note string
	At                    time.Time
}

// RemoteNote is a note, placed by RepoID.
type RemoteNote struct {
	Session, Name, RepoID, Text string
	At                          time.Time
}

// Remote is the cached view of the other machines.
type Remote struct {
	At       time.Time // when it was fetched from the hub
	Machines []Snapshot
}

func remoteFile(p paths.Paths) string { return filepath.Join(p.CoordDir(), "remote.json") }
func reposFile(p paths.Paths) string  { return filepath.Join(p.CoordDir(), "repos.json") }

// SaveRemote caches the other machines' snapshots.
func SaveRemote(p paths.Paths, r Remote) error { return store.WriteJSON(remoteFile(p), r) }

// LoadRemote returns the cached view of other machines, or an empty one
// when there is none or it is older than RemoteMaxAge.
func LoadRemote(p paths.Paths, now time.Time) Remote {
	var r Remote
	if store.ReadJSON(remoteFile(p), &r) != nil || now.Sub(r.At) > RemoteMaxAge {
		return Remote{}
	}
	return r
}

// RepoID names a repository the same way on every machine: its origin
// remote's host and path, lowercased, without scheme, user or ".git"
// ("github.com/xnoesa/incanus"). It is "" for a repository with no remote,
// or one whose remote is a local path, which other machines cannot share.
// It reads the repository's config file directly, like Locate.
func RepoID(repo string) string {
	f, err := os.Open(filepath.Join(repo, "config"))
	if err != nil {
		return ""
	}
	defer f.Close()
	section, first, origin := "", "", ""
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if strings.HasPrefix(line, "[") {
			section = strings.ToLower(strings.Join(strings.Fields(strings.Trim(line, "[]")), " "))
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok || !strings.HasPrefix(section, "remote ") || strings.TrimSpace(strings.ToLower(k)) != "url" {
			continue
		}
		v = strings.TrimSpace(v)
		if section == `remote "origin"` && origin == "" {
			origin = v
		}
		if first == "" {
			first = v
		}
	}
	if origin == "" {
		origin = first
	}
	return NormalizeRemote(origin)
}

// NormalizeRemote turns a git remote URL into a RepoID (see RepoID).
func NormalizeRemote(u string) string {
	u = strings.TrimSpace(u)
	if u == "" || strings.HasPrefix(u, "/") || strings.HasPrefix(u, ".") || strings.HasPrefix(u, "file:") {
		return ""
	}
	if scheme, rest, ok := strings.Cut(u, "://"); ok && scheme != "" {
		u = rest
		if at := strings.LastIndex(strings.SplitN(u, "/", 2)[0], "@"); at >= 0 {
			u = u[at+1:]
		}
		host, path, _ := strings.Cut(u, "/")
		if h, _, ok := strings.Cut(host, ":"); ok {
			host = h // a port names the same repository
		}
		u = host + "/" + path
	} else {
		// scp-like: [user@]host:path
		host, path, ok := strings.Cut(u, ":")
		if !ok || strings.Contains(host, "/") {
			return ""
		}
		if at := strings.LastIndex(host, "@"); at >= 0 {
			host = host[at+1:]
		}
		u = host + "/" + strings.TrimPrefix(path, "/")
	}
	u = strings.ToLower(strings.TrimSuffix(strings.TrimSuffix(u, "/"), ".git"))
	if !strings.Contains(u, "/") || strings.HasSuffix(u, "/") {
		return ""
	}
	return u
}

// RememberRepo records which local repository a RepoID is, so work from
// other machines can be shown for it even when no local session is in it.
func RememberRepo(p paths.Paths, repo string) {
	id := RepoID(repo)
	if id == "" {
		return
	}
	known := map[string]string{}
	_ = store.ReadJSON(reposFile(p), &known)
	if known[id] == repo {
		return
	}
	f := reposFile(p)
	_ = store.WithFileLock(f, func() error {
		_ = store.ReadJSON(f, &known)
		known[id] = repo
		return store.WriteJSON(f, known)
	})
}

// knownRepos maps RepoIDs to local repositories.
func knownRepos(p paths.Paths) map[string]string {
	known := map[string]string{}
	_ = store.ReadJSON(reposFile(p), &known)
	return known
}

// LocalSnapshot is this machine's live work in repositories other machines
// can share, for publishing to the hub.
func LocalSnapshot(p paths.Paths, machine string, now time.Time) Snapshot {
	snap := Snapshot{Machine: machine, At: now}
	ids := map[string]string{} // local repo -> RepoID
	idOf := func(repo string) string {
		id, ok := ids[repo]
		if !ok {
			id = RepoID(repo)
			ids[repo] = id
		}
		return id
	}
	var claims []Claim
	_ = store.ReadJSON(claimsFile(p), &claims)
	for _, s := range store.LoadSessions(p) {
		if !Live(p, s) {
			continue
		}
		pr := Peer{Session: s}
		rs := RemoteSession{ID: s.ID, Name: pr.Label(), Who: pr.Who(), Profile: s.Profile, State: s.State}
		if loc, ok := Locate(s.Cwd); ok {
			if id := idOf(loc.Repo); id != "" {
				rs.Repos = append(rs.Repos, id)
			}
		}
		for _, e := range LoadRecord(p, s.ID).Edits {
			if now.Sub(e.At) >= Window || e.Machine != "" {
				continue
			}
			if id := idOf(e.Repo); id != "" {
				rs.Edits = append(rs.Edits, RemoteEdit{RepoID: id, Branch: e.Branch, Place: worktreeLabel(e.Repo, e.Worktree), Rel: e.Rel, At: e.At})
			}
		}
		for _, c := range claims {
			if c.Session != s.ID {
				continue
			}
			if id := idOf(c.Repo); id != "" {
				rs.Claims = append(rs.Claims, RemoteClaim{RepoID: id, Pattern: c.Pattern, Note: c.Note, At: c.At})
			}
		}
		if len(rs.Repos)+len(rs.Edits)+len(rs.Claims) > 0 {
			snap.Sessions = append(snap.Sessions, rs)
		}
	}
	var notes []Note
	_ = store.ReadJSON(notesFile(p), &notes)
	for _, n := range notes {
		if now.Sub(n.At) >= 24*time.Hour || n.Machine != "" {
			continue
		}
		if id := idOf(n.Repo); id != "" {
			snap.Notes = append(snap.Notes, RemoteNote{Session: n.Session, Name: n.Name, RepoID: id, Text: n.Text, At: n.At})
		}
	}
	return snap
}

// remotePeers are the live sessions on other machines working in repo.
func remotePeers(p paths.Paths, repo, self string, now time.Time) []Peer {
	id := RepoID(repo)
	if id == "" {
		return nil
	}
	var out []Peer
	for _, m := range LoadRemote(p, now).Machines {
		for _, rs := range m.Sessions {
			if rs.ID == self {
				continue
			}
			pr := Peer{Machine: m.Machine, Session: store.Session{ID: rs.ID, Name: rs.Name, Profile: rs.Profile, State: rs.State,
				Identity: store.Identity{Email: rs.Who}}}
			for _, e := range rs.Edits {
				if e.RepoID == id && now.Sub(e.At) < Window {
					pr.Edits = append(pr.Edits, Edit{Repo: repo, Branch: e.Branch, Rel: e.Rel, At: e.At, Machine: m.Machine, Place: e.Place})
				}
			}
			sort.Slice(pr.Edits, func(i, j int) bool { return pr.Edits[i].At.After(pr.Edits[j].At) })
			for _, c := range rs.Claims {
				if c.RepoID == id {
					pr.Claims = append(pr.Claims, Claim{Session: rs.ID, Repo: repo, Pattern: c.Pattern, Note: c.Note, At: c.At})
				}
			}
			in := false
			for _, r := range rs.Repos {
				in = in || r == id
			}
			if in || len(pr.Edits) > 0 || len(pr.Claims) > 0 {
				out = append(out, pr)
			}
		}
	}
	return out
}

// remoteNotes are the notes left in repo on other machines since since.
func remoteNotes(p paths.Paths, repo string, since, now time.Time) []Note {
	id := RepoID(repo)
	if id == "" {
		return nil
	}
	var out []Note
	for _, m := range LoadRemote(p, now).Machines {
		for _, n := range m.Notes {
			if n.RepoID == id && n.At.After(since) {
				out = append(out, Note{Session: n.Session, Name: n.Name, Repo: repo, Text: n.Text, At: n.At, Machine: m.Machine})
			}
		}
	}
	return out
}

// remoteRepos are the local repositories other machines are working in.
func remoteRepos(p paths.Paths, now time.Time) []string {
	known := knownRepos(p)
	seen := map[string]bool{}
	var out []string
	add := func(id string) {
		if repo, ok := known[id]; ok && !seen[repo] {
			seen[repo] = true
			out = append(out, repo)
		}
	}
	for _, m := range LoadRemote(p, now).Machines {
		for _, rs := range m.Sessions {
			for _, r := range rs.Repos {
				add(r)
			}
			for _, e := range rs.Edits {
				add(e.RepoID)
			}
			for _, c := range rs.Claims {
				add(c.RepoID)
			}
		}
		for _, n := range m.Notes {
			add(n.RepoID)
		}
	}
	return out
}
