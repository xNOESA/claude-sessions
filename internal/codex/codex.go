// Package codex reads OpenAI Codex CLI's session logs ("rollouts"). It is the
// only code that knows their format, which is internal to Codex and may
// change: everything here degrades to "unknown" rather than fail.
//
// Format as of Codex 0.172: <CODEX_HOME>/sessions/YYYY/MM/DD/
// rollout-<time>-<session id>.jsonl, one {"timestamp","type","payload"}
// object per line. The first is "session_meta" (id, cwd); "turn_context"
// carries the model; "event_msg" lines carry what happened: task_started,
// task_complete and turn_aborted bound each turn, token_count carries the
// account's rate limits, and the conversation itself is "item_completed"
// (paginated history, the default) or user_message/agent_message (legacy).
// Approval requests are never written, so a session waiting on one still
// reads as working.
package codex

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"claude-sessions/internal/store"
)

// Info describes one Codex session found in the shared sessions directory.
type Info struct {
	ID, Cwd, Path string
	Started       time.Time // from session_meta, else the file's name
	ModTime       time.Time
	FirstPrompt   string // the first thing the user typed, as a fallback name
}

var (
	ErrNotFound  = errors.New("no such session")
	ErrAmbiguous = errors.New("more than one session matches")
)

// rollout-2025-10-02T09-14-07-0199a1b2-…-uuid.jsonl
var fileRE = regexp.MustCompile(`^rollout-(\d{4}-\d{2}-\d{2}T\d{2}-\d{2}-\d{2})-([0-9a-fA-F-]{36})\.jsonl$`)

// IDFromPath returns the session id in a rollout file's name, or "".
func IDFromPath(path string) string {
	m := fileRE.FindStringSubmatch(filepath.Base(path))
	if m == nil {
		return ""
	}
	return strings.ToLower(m[2])
}

type line struct {
	Timestamp string          `json:"timestamp"`
	Type      string          `json:"type"`
	Payload   json.RawMessage `json:"payload"`
}

type cacheKey struct {
	path      string
	mod, size int64
}

var (
	cacheMu sync.Mutex
	cache   = map[cacheKey]Info{}
)

// Files returns every rollout file under dir/sessions.
func Files(dir string) []string {
	if dir == "" {
		return nil
	}
	files, _ := filepath.Glob(filepath.Join(dir, "sessions", "[0-9][0-9][0-9][0-9]", "[0-9][0-9]", "[0-9][0-9]", "rollout-*.jsonl"))
	return files
}

// List returns every Codex session under dir (a CODEX_HOME or the shared
// store), newest first.
func List(dir string) []Info {
	var out []Info
	for _, f := range Files(dir) {
		if info, ok := Describe(f); ok {
			out = append(out, info)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ModTime.After(out[j].ModTime) })
	return out
}

// Describe reads a rollout file's header.
func Describe(path string) (Info, bool) {
	id := IDFromPath(path)
	if id == "" {
		return Info{}, false
	}
	st, err := os.Stat(path)
	if err != nil || st.IsDir() {
		return Info{}, false
	}
	k := cacheKey{path, st.ModTime().UnixNano(), st.Size()}
	cacheMu.Lock()
	info, ok := cache[k]
	cacheMu.Unlock()
	if ok {
		return info, true
	}
	info = Info{ID: id, Path: path, ModTime: st.ModTime()}
	if m := fileRE.FindStringSubmatch(filepath.Base(path)); m != nil {
		info.Started, _ = time.ParseInLocation("2006-01-02T15-04-05", m[1], time.Local)
	}
	readHead(path, &info)
	cacheMu.Lock()
	cache[k] = info
	cacheMu.Unlock()
	return info, true
}

func readHead(path string, info *Info) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 16*1024*1024)
	for n := 0; sc.Scan() && n < 200; n++ {
		var l line
		if json.Unmarshal(sc.Bytes(), &l) != nil {
			continue
		}
		switch l.Type {
		case "session_meta":
			var m struct {
				ID        string `json:"id"`
				Cwd       string `json:"cwd"`
				Timestamp string `json:"timestamp"`
			}
			if json.Unmarshal(l.Payload, &m) == nil {
				if m.Cwd != "" {
					info.Cwd = m.Cwd
				}
				if t, err := time.Parse(time.RFC3339Nano, m.Timestamp); err == nil {
					info.Started = t
				}
			}
		case "event_msg":
			if info.FirstPrompt == "" {
				if role, text := Message(l.Payload); role == "user" {
					info.FirstPrompt = firstLine(text)
				}
			}
		}
		if info.Cwd != "" && info.FirstPrompt != "" {
			return
		}
	}
}

// Message returns the role ("user" or "assistant") and text of an event_msg
// payload that is a conversation message, in either history format.
func Message(payload json.RawMessage) (role, text string) {
	var e struct {
		Type    string `json:"type"`
		Message string `json:"message"`
		Item    *struct {
			Type    string `json:"type"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"item"`
	}
	if json.Unmarshal(payload, &e) != nil {
		return "", ""
	}
	switch e.Type {
	case "user_message":
		return "user", e.Message
	case "agent_message":
		return "assistant", e.Message
	case "item_completed":
		if e.Item == nil {
			return "", ""
		}
		var parts []string
		for _, c := range e.Item.Content {
			if c.Text != "" {
				parts = append(parts, c.Text)
			}
		}
		switch e.Item.Type {
		case "UserMessage":
			return "user", strings.Join(parts, "\n")
		case "AgentMessage":
			return "assistant", strings.Join(parts, "\n")
		}
	}
	return "", ""
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if r := []rune(s); len(r) > 60 {
		s = string(r[:59]) + "…"
	}
	return s
}

// Find returns the session whose id is ref or starts with it.
func Find(dir, ref string) (Info, error) {
	ref = strings.ToLower(strings.TrimSpace(ref))
	if len(ref) < 4 {
		return Info{}, ErrNotFound
	}
	var hits []string
	for _, f := range Files(dir) {
		id := IDFromPath(f)
		if id == ref {
			hits = []string{f}
			break
		}
		if strings.HasPrefix(id, ref) {
			hits = append(hits, f)
		}
	}
	switch len(hits) {
	case 0:
		return Info{}, ErrNotFound
	case 1:
		if info, ok := Describe(hits[0]); ok {
			return info, nil
		}
		return Info{}, ErrNotFound
	}
	return Info{}, ErrAmbiguous
}

// NewSince returns rollout files under dir created at or after t whose
// session started in cwd, newest first: the candidates for a session cs has
// just launched.
func NewSince(dir, cwd string, t time.Time) []Info {
	var out []Info
	for _, f := range Files(dir) {
		st, err := os.Stat(f)
		if err != nil || st.ModTime().Before(t) {
			continue
		}
		info, ok := Describe(f)
		if !ok || info.Started.Before(t.Add(-2*time.Second)) {
			continue
		}
		if cwd != "" && info.Cwd != "" && filepath.Clean(info.Cwd) != filepath.Clean(cwd) {
			continue
		}
		out = append(out, info)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Started.After(out[j].Started) })
	return out
}

// Live is what a session's log says about it so far.
type Live struct {
	State      string // store.StateWorking, StateIdle or StateNeedsYou; "" before any turn
	Model      string
	ContextPct *float64
	Limits     Limits
	ChangedAt  time.Time // when the last state-changing line was written
}

// Limits are the rate-limit windows Codex last reported for the account.
type Limits struct {
	FiveHour, Week *store.Window
	At             time.Time // when they were reported; zero if never
}

// Tail follows a rollout file as Codex appends to it.
type Tail struct {
	Path    string
	off     int64
	partial []byte
	Live    Live
}

// Read consumes whatever was appended since the last call and reports
// whether anything in Live changed.
func (t *Tail) Read() bool {
	f, err := os.Open(t.Path)
	if err != nil {
		return false
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return false
	}
	if st.Size() < t.off { // rewritten: start again
		t.off, t.partial = 0, nil
	}
	if st.Size() == t.off {
		return false
	}
	if _, err := f.Seek(t.off, io.SeekStart); err != nil {
		return false
	}
	b, err := io.ReadAll(io.LimitReader(f, st.Size()-t.off))
	if err != nil {
		return false
	}
	t.off += int64(len(b))
	b = append(t.partial, b...)
	end := strings.LastIndexByte(string(b), '\n')
	if end < 0 {
		t.partial = b
		return false
	}
	t.partial = append([]byte(nil), b[end+1:]...)
	before := t.Live
	for _, raw := range strings.Split(string(b[:end]), "\n") {
		t.apply([]byte(raw))
	}
	return !sameLive(before, t.Live)
}

func sameLive(a, b Live) bool {
	if a.State != b.State || a.Model != b.Model || !a.Limits.At.Equal(b.Limits.At) {
		return false
	}
	if (a.ContextPct == nil) != (b.ContextPct == nil) {
		return false
	}
	return a.ContextPct == nil || *a.ContextPct == *b.ContextPct
}

type tokenUsage struct {
	TotalTokens int64 `json:"total_tokens"`
}

type rateWindow struct {
	UsedPercent     float64  `json:"used_percent"`
	WindowMinutes   *int64   `json:"window_minutes"`
	ResetsInSeconds *float64 `json:"resets_in_seconds"`
	ResetsAt        *float64 `json:"resets_at"` // unix seconds, newer versions
}

func (t *Tail) apply(raw []byte) {
	var l line
	if json.Unmarshal(raw, &l) != nil {
		return
	}
	at, _ := time.Parse(time.RFC3339Nano, l.Timestamp)
	if at.IsZero() {
		at = time.Now()
	}
	switch l.Type {
	case "turn_context":
		var c struct {
			Model string `json:"model"`
		}
		if json.Unmarshal(l.Payload, &c) == nil && c.Model != "" {
			t.Live.Model = c.Model
		}
	case "response_item":
		// The model is calling tools or replying: a turn is under way, even
		// when the version writing this log does not record task_started.
		if t.Live.State == "" {
			t.setState(store.StateWorking, at)
		}
	case "event_msg":
		var e struct {
			Type string `json:"type"`
			Info *struct {
				Last          *tokenUsage `json:"last_token_usage"`
				ContextWindow *int64      `json:"model_context_window"`
			} `json:"info"`
			RateLimits *struct {
				LimitID   *string     `json:"limit_id"`
				Primary   *rateWindow `json:"primary"`
				Secondary *rateWindow `json:"secondary"`
			} `json:"rate_limits"`
		}
		if json.Unmarshal(l.Payload, &e) != nil {
			return
		}
		switch e.Type {
		case "task_started", "user_message":
			t.setState(store.StateWorking, at)
		case "task_complete", "turn_complete", "turn_aborted":
			t.setState(store.StateIdle, at)
		case "turn_started":
			t.setState(store.StateWorking, at)
		case "item_completed":
			if t.Live.State == "" {
				t.setState(store.StateWorking, at)
			}
		case "token_count":
			if i := e.Info; i != nil && i.Last != nil && i.ContextWindow != nil && *i.ContextWindow > 0 {
				pct := float64(i.Last.TotalTokens) * 100 / float64(*i.ContextWindow)
				if pct > 100 {
					pct = 100
				}
				t.Live.ContextPct = &pct
			}
			// Only the account's main Codex limit: other limit ids (per-model
			// limits such as "codex_other") would overwrite it.
			if rl := e.RateLimits; rl != nil && (rl.LimitID == nil || *rl.LimitID == "" || *rl.LimitID == "codex") {
				lim := Limits{At: at}
				for _, w := range []*rateWindow{rl.Primary, rl.Secondary} {
					if w == nil {
						continue
					}
					win := &store.Window{UsedPct: w.UsedPercent}
					switch {
					case w.ResetsAt != nil && *w.ResetsAt > 0:
						win.ResetsAt = time.Unix(int64(*w.ResetsAt), 0)
					case w.ResetsInSeconds != nil:
						win.ResetsAt = at.Add(time.Duration(*w.ResetsInSeconds * float64(time.Second)))
					}
					if isWeekly(w, rl.Primary == w) {
						lim.Week = win
					} else {
						lim.FiveHour = win
					}
				}
				if lim.FiveHour != nil || lim.Week != nil {
					t.Live.Limits = lim
				}
			}
		}
	}
}

// isWeekly tells the weekly window from the short one: by its length when
// Codex says it, else by position (primary is the short window).
func isWeekly(w *rateWindow, primary bool) bool {
	if w.WindowMinutes != nil && *w.WindowMinutes > 0 {
		return *w.WindowMinutes >= 24*60
	}
	return !primary
}

func (t *Tail) setState(s string, at time.Time) {
	if t.Live.State != s {
		t.Live.State = s
		t.Live.ChangedAt = at
	}
}
