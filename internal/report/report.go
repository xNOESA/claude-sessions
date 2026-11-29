// Package report records what a running session tells us through Claude
// Code's hooks and status line. It runs inside the session (and inside any
// sandbox around it), so it must be fast and must never fail the session.
package report

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"claude-sessions/internal/accounts"
	"claude-sessions/internal/coord"
	"claude-sessions/internal/paths"
	"claude-sessions/internal/store"
	"claude-sessions/internal/transcript"
)

// editTools are the tools that change files, for the coordination hooks.
const editTools = "Edit|Write|MultiEdit|NotebookEdit"

// hookEvents maps Claude Code hook names (and a tool matcher) to `cs
// report` events.
var hookEvents = []struct{ hook, matcher, event string }{
	{"SessionStart", "", "session-start"},
	{"UserPromptSubmit", "", "prompt"},
	{"Stop", "", "stop"},
	{"SubagentStop", "", "subagent-stop"},
	{"Notification", "", "notification"},
	{"SessionEnd", "", "session-end"},
	{"TaskCreated", "", "tasks"},
	{"TaskCompleted", "", "tasks"},
	{"PreToolUse", editTools, "editing"},
	{"PostToolUse", editTools, "edited"},
}

// ShellQuote quotes s as one POSIX shell word.
func ShellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// InjectedSettings is the settings JSON passed to claude with --settings so
// the session reports to cs. The user's own settings are not edited.
func InjectedSettings(csBin string) []byte {
	type hook struct {
		Type    string `json:"type"`
		Command string `json:"command"`
	}
	type matcher struct {
		Matcher string `json:"matcher,omitempty"`
		Hooks   []hook `json:"hooks"`
	}
	bin := ShellQuote(csBin)
	hooks := map[string][]matcher{}
	for _, e := range hookEvents {
		hooks[e.hook] = append(hooks[e.hook], matcher{Matcher: e.matcher, Hooks: []hook{{Type: "command", Command: bin + " report " + e.event}}})
	}
	b, _ := json.MarshalIndent(map[string]any{
		"hooks":      hooks,
		"statusLine": hook{Type: "command", Command: bin + " report statusline"},
	}, "", "  ")
	return b
}

// UserStatusLine returns the status line command from the user's shared
// settings, so cs can keep showing it.
func UserStatusLine(claudeDir string) string {
	var d struct {
		StatusLine struct {
			Command string `json:"command"`
		} `json:"statusLine"`
	}
	_ = store.ReadJSON(claudeDir+"/settings.json", &d)
	return d.StatusLine.Command
}

type input struct {
	SessionID      string `json:"session_id"`
	SessionName    string `json:"session_name"`
	TranscriptPath string `json:"transcript_path"`
	Cwd            string `json:"cwd"`
	ToolName       string `json:"tool_name"`
	ToolInput      struct {
		FilePath     string `json:"file_path"`
		NotebookPath string `json:"notebook_path"`
	} `json:"tool_input"`
	// NotificationType distinguishes "waiting for your input" reminders
	// (idle_prompt) from prompts that block the session.
	NotificationType string `json:"notification_type"`
	// BackgroundTasks is the work still in flight, on Stop and SubagentStop.
	// Nil when Claude Code doesn't send it (older versions).
	BackgroundTasks *[]backgroundTask `json:"background_tasks"`
	Model           struct {
		DisplayName string `json:"display_name"`
	} `json:"model"`
	Cost struct {
		TotalCostUSD *float64 `json:"total_cost_usd"`
	} `json:"cost"`
	ContextWindow struct {
		UsedPercentage *float64 `json:"used_percentage"`
	} `json:"context_window"`
	RateLimits *struct {
		FiveHour *window `json:"five_hour"`
		SevenDay *window `json:"seven_day"`
	} `json:"rate_limits"`
}

type window struct {
	UsedPercentage float64 `json:"used_percentage"`
	ResetsAt       float64 `json:"resets_at"`
}

type backgroundTask struct {
	Type        string `json:"type"`
	Description string `json:"description"`
	Command     string `json:"command"`
	AgentType   string `json:"agent_type"`
	Name        string `json:"name"`
	Server      string `json:"server"`
	Tool        string `json:"tool"`
}

// background converts Claude Code's list (every entry is still in flight).
func background(list []backgroundTask) []store.BackgroundTask {
	if len(list) == 0 {
		return nil
	}
	out := make([]store.BackgroundTask, 0, len(list))
	for _, t := range list {
		detail := t.Command
		switch {
		case t.AgentType != "":
			detail = t.AgentType
		case t.Name != "":
			detail = t.Name
		case t.Server != "" && t.Tool != "":
			detail = t.Server + " " + t.Tool
		}
		out = append(out, store.BackgroundTask{Type: t.Type, Description: clip(t.Description, 200), Detail: clip(detail, 200)})
	}
	return out
}

func clip(s string, n int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) <= n {
		return string(r)
	}
	return string(r[:n-1]) + "…"
}

func (w *window) toStore() *store.Window {
	if w == nil {
		return nil
	}
	out := &store.Window{UsedPct: w.UsedPercentage}
	if w.ResetsAt > 0 {
		out.ResetsAt = time.Unix(int64(w.ResetsAt), 0)
	}
	return out
}

// Handle processes one report. It does nothing outside a cs-run session,
// swallows every error (logging it), and writes to stdout only for the
// status line.
func Handle(p paths.Paths, event string, stdin io.Reader, stdout io.Writer, getenv func(string) string) {
	if getenv("CS_SESSION") != "1" {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			store.Logf(p, "report %s: panic: %v", event, r)
		}
	}()
	raw, _ := io.ReadAll(io.LimitReader(stdin, 8<<20))
	var in input
	if err := json.Unmarshal(raw, &in); err != nil || in.SessionID == "" {
		store.Logf(p, "report %s: unusable input (%v)", event, err)
		if event == "statusline" {
			chainOrPrint(p, raw, stdout, getenv, "")
		}
		return
	}

	if event == "statusline" {
		line := statusline(p, in, getenv)
		chainOrPrint(p, raw, stdout, getenv, line)
		return
	}
	if event == "editing" || event == "edited" {
		fileEvent(p, event, in, stdout)
		return
	}

	var signalPID int
	err := store.UpdateSession(p, in.SessionID, func(s *store.Session) {
		common(s, in, getenv)
		switch event {
		case "session-start":
			s.State = store.StateIdle
			s.Background = nil
		case "prompt":
			s.State = store.StateWorking
		case "stop":
			// Background work keeps going after the turn and will report
			// back with a new turn (prompt, then stop with a fresh list).
			s.Background = nil
			if in.BackgroundTasks != nil {
				s.Background = background(*in.BackgroundTasks)
			}
			s.State = store.StateIdle
			if len(s.Background) > 0 {
				s.State = store.StateBackground
			}
		case "subagent-stop":
			// An agent finished: the list is fresh, but the turn state only
			// changes between idle and background.
			if in.BackgroundTasks == nil {
				break
			}
			s.Background = background(*in.BackgroundTasks)
			if s.State == store.StateBackground && len(s.Background) == 0 {
				s.State = store.StateIdle
			} else if s.State == store.StateIdle && len(s.Background) > 0 {
				s.State = store.StateBackground
			}
		case "notification":
			// The idle reminder is not a request: the session stays idle,
			// and so stays switchable. Anything else wants the user.
			if in.NotificationType != "idle_prompt" {
				s.State = store.StateNeedsYou
			}
		case "session-end":
			s.State = store.StateEnded
			s.Background = nil
		}
		if (event == "stop" || event == "tasks") && s.TranscriptPath != "" {
			s.Tasks = transcript.Tasks(s.TranscriptPath)
		}
		if s.State == store.StateIdle && (event == "stop" || event == "subagent-stop") && s.SwitchTo != "" && s.WrapperPID > 0 {
			signalPID = s.WrapperPID
		}
	})
	if err != nil {
		store.Logf(p, "report %s: %v", event, err)
		return
	}
	if signalPID > 0 {
		// Tell the wrapper the turn is over so a pending switch can go ahead.
		_ = syscall.Kill(signalPID, syscall.SIGUSR1)
	}
	if event == "session-start" || event == "prompt" {
		tellPeers(p, event, in, stdout)
	}
}

// tellPeers adds the other sessions in this repository to the session's
// context (plain stdout on these two hooks): always at the start, and on a
// prompt only when something changed since the session was last told.
func tellPeers(p paths.Paths, event string, in input, stdout io.Writer) {
	loc, ok := coord.Locate(in.Cwd)
	if !ok {
		return
	}
	if event == "session-start" {
		coord.RememberRepo(p, loc.Repo)
	}
	now := time.Now()
	digest := coord.Digest(p, loc.Repo, in.SessionID, now)
	told := coord.LoadRecord(p, in.SessionID).Told
	if event == "prompt" && digest == told {
		return
	}
	summary := coord.Summary(p, loc.Repo, in.SessionID, now)
	if event == "prompt" && summary == "" && told == "" {
		return
	}
	_ = coord.UpdateRecord(p, in.SessionID, func(r *coord.Record) { r.Told = digest })
	switch {
	case event == "session-start" && summary == "":
		fmt.Fprintf(stdout, "cs: no other live session is working in this repository (%s) now. %s\n", loc.Name(), coord.Help)
	case event == "session-start":
		fmt.Fprintf(stdout, "cs: %s%s\n", summary, coord.Help)
	case summary == "":
		fmt.Fprintln(stdout, "cs: the other sessions in this repository have stopped or moved on.")
	default:
		fmt.Fprintf(stdout, "cs: update on other sessions. %s", summary)
	}
}

// fileEvent handles the edit hooks: before an edit, warn when another live
// session is working on the same file; after it, record the edit.
func fileEvent(p paths.Paths, event string, in input, stdout io.Writer) {
	f := in.ToolInput.FilePath
	if f == "" {
		f = in.ToolInput.NotebookPath
	}
	if f == "" {
		return
	}
	if !filepath.IsAbs(f) && in.Cwd != "" {
		f = filepath.Join(in.Cwd, f)
	}
	loc, ok := coord.Locate(f)
	if !ok || loc.Rel == "" {
		return
	}
	now := time.Now()
	if event == "edited" {
		if err := coord.NoteEdit(p, in.SessionID, loc, now); err != nil {
			store.Logf(p, "report edited: %v", err)
		}
		return
	}
	if w := coord.Warning(coord.Touching(p, loc, in.SessionID, now), loc, now); w != "" {
		// No permissionDecision: the user's own permission rules still decide.
		b, _ := json.Marshal(map[string]any{"hookSpecificOutput": map[string]any{
			"hookEventName":     "PreToolUse",
			"additionalContext": w,
		}})
		fmt.Fprintln(stdout, string(b))
	}
}

func common(s *store.Session, in input, getenv func(string) string) {
	if in.Cwd != "" && s.Cwd == "" {
		s.Cwd = in.Cwd
	}
	if in.TranscriptPath != "" {
		s.TranscriptPath = in.TranscriptPath
	}
	if s.Profile == "" {
		s.Profile = getenv("CS_PROFILE")
	}
}

func statusline(p paths.Paths, in input, getenv func(string) string) string {
	cfg := getenv("CLAUDE_CONFIG_DIR")
	if cfg == "" {
		cfg = p.ClaudeDir
	}
	id := accounts.ResolveIdentity(cfg)
	var profile string
	err := store.UpdateSession(p, in.SessionID, func(s *store.Session) {
		common(s, in, getenv)
		if in.SessionName != "" {
			s.Name = in.SessionName
		}
		if in.Model.DisplayName != "" {
			s.Model = in.Model.DisplayName
		}
		if in.ContextWindow.UsedPercentage != nil {
			s.ContextPct = in.ContextWindow.UsedPercentage
		}
		if in.Cost.TotalCostUSD != nil {
			s.CostUSD = in.Cost.TotalCostUSD
		}
		s.Identity = id
		s.AccountKey = id.Key(s.Profile)
		s.NoteAccount(s.AccountKey, time.Now())
		profile = s.Profile
	})
	if err != nil {
		store.Logf(p, "report statusline: %v", err)
		profile = getenv("CS_PROFILE")
	}

	parts := []string{id.Label(profile)}
	if in.RateLimits != nil && (in.RateLimits.FiveHour != nil || in.RateLimits.SevenDay != nil) {
		u := store.Usage{Identity: id, Profile: profile}
		_ = store.ReadJSON(p.UsageFile(id.Key(profile)), &u) // keep a window this report omits
		u.Identity, u.Profile, u.SeenAt = id, profile, time.Now()
		if w := in.RateLimits.FiveHour.toStore(); w != nil {
			u.FiveHour = w
			parts = append(parts, fmt.Sprintf("5h %.0f%%", w.UsedPct))
		}
		if w := in.RateLimits.SevenDay.toStore(); w != nil {
			u.SevenDay = w
			parts = append(parts, fmt.Sprintf("wk %.0f%%", w.UsedPct))
		}
		if err := store.SaveUsage(p, u); err != nil {
			store.Logf(p, "report statusline: usage: %v", err)
		}
	}
	return strings.Join(parts, " · ")
}

// chainOrPrint shows the user's own status line if they had one, otherwise
// cs's line.
func chainOrPrint(p paths.Paths, raw []byte, stdout io.Writer, getenv func(string) string, line string) {
	if user := getenv("CS_USER_STATUSLINE"); user != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, "sh", "-c", user)
		cmd.Stdin = bytes.NewReader(raw)
		cmd.Stderr = nil
		cmd.Env = os.Environ()
		cmd.WaitDelay = 200 * time.Millisecond
		out, err := cmd.Output()
		if err == nil && len(bytes.TrimSpace(out)) > 0 {
			_, _ = stdout.Write(out)
			return
		}
		if err != nil {
			store.Logf(p, "report statusline: user command: %v", err)
		}
	}
	if line != "" {
		fmt.Fprintln(stdout, line)
	}
}
