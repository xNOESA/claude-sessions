package coord

import (
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"claude-sessions/internal/paths"
)

// maxFiles is how many of a peer's files a summary lists.
const maxFiles = 8

// Help tells a session how to use coord. It is part of the session-start
// summary.
const Help = "Coordinate with `cs coord`: `cs coord peers` (who is working here and on what), " +
	"`cs coord claim <path>... -m \"why\"` before larger changes, `cs coord release` when done, " +
	"`cs coord note \"text\"` to tell the others something, `cs coord reserve <name>` to take a " +
	"\"next free\" number (an ADR, an id) no other session will also take. If a file you need is " +
	"being changed by another session, prefer other work or leave a note, and tell the user."

// Where describes where an edit was made: its branch and worktree.
func Where(e Edit) string {
	var parts []string
	if e.Branch != "" {
		parts = append(parts, "branch "+e.Branch)
	}
	if e.Machine != "" {
		// The session is already named with its machine ("ana@acme.com on studio").
		if e.Place != "" {
			parts = append(parts, e.Place)
		}
	} else if w := worktreeLabel(e.Repo, e.Worktree); w != "" {
		parts = append(parts, w)
	}
	return strings.Join(parts, ", ")
}

func worktreeLabel(repo, wt string) string {
	main := filepath.Dir(repo)
	if wt == main {
		return "main checkout"
	}
	if rel, err := filepath.Rel(main, wt); err == nil && !strings.HasPrefix(rel, "..") {
		return rel
	}
	return wt
}

// Ago formats a duration for people.
func Ago(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	default:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	}
}

// Summary describes the other live sessions in repo for a session, and the
// last day's notes. It is "" when there is nothing to say.
func Summary(p paths.Paths, repo, self string, now time.Time) string {
	peers := Peers(p, repo, self, now)
	notes := Notes(p, repo, now.Add(-24*time.Hour))
	if len(peers) == 0 && len(notes) == 0 {
		return ""
	}
	var b strings.Builder
	if len(peers) > 0 {
		fmt.Fprintf(&b, "Other live sessions in this repository (%s):\n", RepoName(repo))
		for _, pr := range peers {
			fmt.Fprintf(&b, "- %q (%s)", pr.Label(), pr.WhoWhere())
			if len(pr.Edits) == 0 {
				b.WriteString(": no edits here yet")
			} else {
				b.WriteString(" edited:")
				for i, e := range pr.Edits {
					if i == maxFiles {
						fmt.Fprintf(&b, " and %d more", len(pr.Edits)-maxFiles)
						break
					}
					fmt.Fprintf(&b, " %s (%s; %s)", e.Rel, Where(e), Ago(now.Sub(e.At)))
					if i < len(pr.Edits)-1 && i < maxFiles-1 {
						b.WriteString(",")
					}
				}
			}
			b.WriteString("\n")
			for _, c := range pr.Claims {
				fmt.Fprintf(&b, "  claims %s", c.Pattern)
				if c.Note != "" {
					fmt.Fprintf(&b, ": %s", c.Note)
				}
				b.WriteString("\n")
			}
		}
	}
	if len(notes) > 0 {
		b.WriteString("Notes from sessions here (last 24h):\n")
		start := 0
		if len(notes) > 5 {
			start = len(notes) - 5
		}
		for _, n := range notes[start:] {
			name := fmt.Sprintf("%q", n.Name)
			if n.Machine != "" {
				name += " on " + n.Machine
			}
			fmt.Fprintf(&b, "- %s, %s: %s\n", Ago(now.Sub(n.At)), name, n.Text)
		}
	}
	return b.String()
}

// Digest identifies a summary's content without its times, so a session is
// told again only when something changed.
func Digest(p paths.Paths, repo, self string, now time.Time) string {
	h := sha1.New()
	for _, pr := range Peers(p, repo, self, now) {
		fmt.Fprintf(h, "%s|", pr.Session.ID)
		for _, e := range pr.Edits {
			fmt.Fprintf(h, "%s@%s|", e.Rel, e.Branch)
		}
		for _, c := range pr.Claims {
			fmt.Fprintf(h, "c:%s:%s|", c.Pattern, c.Note)
		}
	}
	for _, n := range Notes(p, repo, now.Add(-24*time.Hour)) {
		fmt.Fprintf(h, "n:%s:%s|", n.Session, n.At)
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// Warning is what a session is told before it edits a file other sessions
// are working on; "" when none are.
func Warning(hits []Hit, loc Loc, now time.Time) string {
	if len(hits) == 0 {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "cs: %s is also being worked on by another live session:\n", loc.Rel)
	for _, h := range hits {
		fmt.Fprintf(&b, "- %q (%s)", h.Peer.Label(), h.Peer.WhoWhere())
		if h.Edit != nil {
			same := ""
			if h.Edit.Machine == "" && h.Edit.Worktree == loc.Worktree {
				same = " IN THIS SAME WORKING COPY"
			}
			fmt.Fprintf(&b, " edited it %s (%s)%s", Ago(now.Sub(h.Edit.At)), Where(*h.Edit), same)
		}
		if h.Claim != nil {
			if h.Edit != nil {
				b.WriteString(";")
			}
			fmt.Fprintf(&b, " claims %s", h.Claim.Pattern)
			if h.Claim.Note != "" {
				fmt.Fprintf(&b, " (%s)", h.Claim.Note)
			}
		}
		b.WriteString("\n")
	}
	b.WriteString("Keep your change to this file small and separate, or leave it and tell the user; `cs coord note` reaches the other session.")
	return b.String()
}
