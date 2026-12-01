package run

import (
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"claude-sessions/internal/accounts"
	"claude-sessions/internal/codex"
	"claude-sessions/internal/hub"
	"claude-sessions/internal/project"
	"claude-sessions/internal/store"
)

// A Codex session runs under cs much like a Claude one: cs picks a Codex
// account, holds the session's lock, and stays the parent of codex until it
// ends. Codex has no hooks for cs to inject, so the wrapper follows the
// session's log instead (internal/codex) for its state, model, context and
// the account's rate limits. Codex names a new session itself, when it
// writes the log; until then cs tracks it under a provisional id.

// codexOwned are codex arguments cs sets itself.
var codexOwned = []string{"resume", "exec", "e", "login", "logout", "apply", "a", "mcp", "proto", "completion", "--cd", "-C"}

func codexOwnedArg(args []string) string {
	for _, a := range args {
		name, _, _ := strings.Cut(a, "=")
		for _, f := range codexOwned {
			if name == f {
				return f
			}
		}
	}
	return ""
}

func (r *Runner) newCodex(o Opts) int {
	id, err := newUUID()
	if err != nil {
		return r.errf("%v", err)
	}
	return r.launchCodex(id, false, "", store.Session{}, o)
}

// resumeCodex continues the Codex session id, under any Codex account: their
// session logs are shared, so any of them can pick it up.
func (r *Runner) resumeCodex(o Opts, id string) int {
	if store.IsLocked(r.P, id) {
		return r.errf("session %s is already running under cs", short(id))
	}
	info, err := codex.Find(r.P.CodexDir, id)
	if err != nil {
		return r.errf("no Codex session %s in %s", short(id), filepath.Join(r.P.CodexDir, "sessions"))
	}
	prev, hadState := store.GetSession(r.P, info.ID)
	if !o.Force {
		cleanExit := hadState && prev.Managed && prev.State == store.StateEnded && !info.ModTime.After(prev.UpdatedAt.Add(2*time.Second))
		if (!cleanExit && time.Since(info.ModTime) < time.Minute) || codexOpenElsewhere(info.ID) {
			return r.errf("session %s appears to be open in another terminal (its log changed in the last minute, or a codex process has it open). Close it there first, or pass --force.", short(info.ID))
		}
	}
	if o.Compact {
		fmt.Fprintln(r.Stdio.Err, "cs: --compact applies to Claude sessions only; resuming as it is")
	}
	if o.Name == "" {
		o.Name = prev.Name
	}
	if info.Cwd != "" {
		if st, err := os.Stat(info.Cwd); err == nil && st.IsDir() {
			r.Cwd = info.Cwd
		}
	}
	return r.launchCodex(info.ID, true, info.Path, prev, o)
}

// codexOpenElsewhere reports whether some codex process was started to
// resume this session. Best effort, like openElsewhere.
func codexOpenElsewhere(id string) bool {
	out, err := exec.Command("ps", "-axo", "pid=,args=").Output()
	if err != nil {
		return false
	}
	self := strconv.Itoa(os.Getpid())
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) < 2 || f[0] == self {
			continue
		}
		if strings.Contains(line, id) && strings.Contains(line, "resume") && strings.Contains(line, "codex") && !strings.Contains(line, " cs ") {
			return true
		}
	}
	return false
}

type codexWrapper struct {
	r         *Runner
	id        string
	release   func()
	acct      accounts.Account
	ident     store.Identity
	known     bool // id is Codex's own (resumed, or found in its log)
	started   time.Time
	tail      *codex.Tail
	lastState string
}

func (r *Runner) launchCodex(id string, resume bool, rollout string, prev store.Session, o Opts) int {
	o.Codex = true
	if f := codexOwnedArg(o.ClaudeArgs); f != "" {
		return r.errf("%s is set by cs and cannot be passed to codex; use `cs resume` to continue a session", f)
	}
	root := project.Root(r.Cwd)
	settings := project.Load(r.P, root)
	name, err := ChooseAccount(r.P, root, o, prev.Profile, settings, r.ask)
	if err != nil {
		return r.errf("%v", err)
	}
	acct, ident, err := checkAccount(r.P, root, name, settings)
	if err != nil {
		return r.errf("%v", err)
	}
	if !acct.IsCodex() {
		return r.errf("%v", kindError(acct))
	}
	if warnings, _ := accounts.CheckLinks(r.P, acct); len(warnings) > 0 {
		for _, w := range warnings {
			fmt.Fprintln(r.Stdio.Err, "cs: warning: "+w)
		}
	}
	release, err := store.AcquireLock(r.P, id)
	if err != nil {
		return r.errf("session %s is already running under cs", short(id))
	}
	w := &codexWrapper{r: r, id: id, release: release, acct: acct, ident: ident, known: resume, started: time.Now()}
	defer func() { w.release() }()
	defer hub.Start(r.P)()

	if rollout != "" {
		w.tail = &codex.Tail{Path: rollout}
		w.tail.Read() // catch up, so only what happens from now on counts
		w.tail.Live.State = ""
	}
	err = store.UpdateSession(r.P, id, func(s *store.Session) {
		s.Agent = store.AgentCodex
		s.Cwd, s.ProjectRoot = r.Cwd, root
		s.Profile, s.Identity, s.AccountKey = acct.Name, ident, ident.Key(acct.Name)
		s.NoteAccount(s.AccountKey, time.Now())
		s.Managed, s.WrapperPID = true, os.Getpid()
		s.State, s.StartedAt = store.StateStarting, time.Now()
		s.SwitchTo, s.SwitchForce, s.SwitchCompact = "", false, false
		s.Background = nil
		if o.Name != "" {
			s.Name = o.Name
		}
		if rollout != "" {
			s.TranscriptPath = rollout
		}
	})
	if err != nil {
		return r.errf("%v", err)
	}
	if removed := r.presentOf(accounts.CodexStrippedEnv); len(removed) > 0 {
		fmt.Fprintf(r.Stdio.Err, "cs: not passing %s to the session: it would override the account's login\n", strings.Join(removed, ", "))
	}

	// --no-daemon: by default the TUI hands the session to a background
	// app-server shared by every codex using this CODEX_HOME, which would
	// write the log, keep the environment of whichever codex started it, and
	// outlive this session. Embedded, the session is this process's alone.
	args := []string{"--no-daemon"}
	if resume {
		args = append(args, "resume", id)
	}
	args = append(args, o.ClaudeArgs...)
	if !resume && o.Prompt != "" {
		args = append(args, o.Prompt)
	}
	cmd := exec.Command(r.P.CodexBin, args...)
	cmd.Dir = r.Cwd
	cmd.Env = w.environ()
	cmd.Stdin, cmd.Stdout, cmd.Stderr = r.Stdio.In, r.Stdio.Out, r.Stdio.Err
	return w.run(cmd)
}

// presentOf lists which of names are set (non-empty) in the session's environment.
func (r *Runner) presentOf(names []string) []string {
	var out []string
	for _, kv := range r.Environ {
		k, v, _ := strings.Cut(kv, "=")
		for _, s := range names {
			if k == s && v != "" {
				out = append(out, k)
			}
		}
	}
	return out
}

func (w *codexWrapper) environ() []string {
	r := w.r
	env := make([]string, 0, len(r.Environ)+6)
	for _, kv := range r.Environ {
		k, _, _ := strings.Cut(kv, "=")
		switch k {
		case "CS_SESSION", "CS_SESSION_ID", "CS_PROFILE", "CS_USER_STATUSLINE", "CS_HOME", "CS_CLAUDE_DIR", "CS_BIN":
			continue
		}
		env = append(env, kv)
	}
	env = accounts.Environ(r.P, w.acct, env)
	return append(env,
		"CS_SESSION=1",
		"CS_SESSION_ID="+w.id,
		"CS_PROFILE="+w.acct.Name,
		"CS_HOME="+r.P.Home,
		"CS_BIN="+r.CSBin,
	)
}

func (w *codexWrapper) run(cmd *exec.Cmd) int {
	r := w.r
	drop := make(chan os.Signal, 1)
	signal.Notify(drop, syscall.SIGINT, syscall.SIGQUIT)
	defer signal.Stop(drop)
	sigs := make(chan os.Signal, 8)
	signal.Notify(sigs, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGUSR1)
	defer signal.Stop(sigs)

	if err := cmd.Start(); err != nil {
		w.finish()
		return r.errf("cannot start %s: %v (install Codex, or set CS_CODEX_BIN)", r.P.CodexBin, err)
	}
	done := waitChan(cmd)
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case err := <-done:
			w.follow(cmd) // the last lines, so usage and the final state are kept
			w.finish()
			return exitCode(err)
		case s := <-sigs:
			if s == syscall.SIGUSR1 {
				// A switch request: Codex sessions cannot move while running.
				_ = store.UpdateSession(r.P, w.id, func(x *store.Session) { x.SwitchTo, x.SwitchForce, x.SwitchCompact = "", false, false })
				continue
			}
			_ = cmd.Process.Signal(s)
		case <-tick.C:
			w.follow(cmd)
		}
	}
}

// follow finds the session's log if it is not known yet, then reads what
// Codex has added to it and records the changes.
func (w *codexWrapper) follow(cmd *exec.Cmd) {
	if w.tail == nil && !w.discover(cmd) {
		return
	}
	if !w.tail.Read() {
		return
	}
	live := w.tail.Live
	_ = store.UpdateSession(w.r.P, w.id, func(s *store.Session) {
		if live.State != "" {
			s.State = live.State
		}
		if live.Model != "" {
			s.Model = live.Model
		}
		if live.ContextPct != nil {
			s.ContextPct = live.ContextPct
		}
		if s.Name == "" {
			if info, ok := codex.Describe(w.tail.Path); ok && info.FirstPrompt != "" {
				s.Name = info.FirstPrompt
			}
		}
	})
	w.saveLimits(live.Limits)
}

// discover looks for the log of the session cs just started: a new rollout
// in this directory that no other cs session has claimed. When several
// qualify, the one codex holds open decides.
func (w *codexWrapper) discover(cmd *exec.Cmd) bool {
	if w.known {
		info, err := codex.Find(w.r.P.CodexDir, w.id)
		if err != nil {
			return false
		}
		w.tail = &codex.Tail{Path: info.Path}
		return true
	}
	var free []codex.Info
	for _, c := range codex.NewSince(w.r.P.CodexDir, w.r.Cwd, w.started) {
		if !store.IsLocked(w.r.P, c.ID) {
			free = append(free, c)
		}
	}
	var pick *codex.Info
	switch {
	case len(free) == 1:
		pick = &free[0]
	case len(free) > 1:
		open := openFiles(cmd.Process.Pid)
		for i := range free {
			if open[free[i].Path] {
				pick = &free[i]
				break
			}
		}
	}
	if pick == nil {
		return false
	}
	w.adopt(*pick)
	return true
}

// adopt moves the session from its provisional id to Codex's own.
func (w *codexWrapper) adopt(info codex.Info) {
	p := w.r.P
	release, err := store.AcquireLock(p, info.ID)
	if err != nil {
		return // another cs took it after all; try again next tick
	}
	old, _ := store.GetSession(p, w.id)
	if err := store.UpdateSession(p, info.ID, func(s *store.Session) {
		id := s.ID
		*s = old
		s.ID = id
		s.TranscriptPath = info.Path
	}); err != nil {
		release()
		return
	}
	oldID := w.id
	w.release()
	_ = os.Remove(p.SessionFile(oldID))
	_ = os.Remove(p.LockFile(oldID))
	w.id, w.release, w.known = info.ID, release, true
	w.tail = &codex.Tail{Path: info.Path}
}

// openFiles lists the files the process tree under pid has open (best effort).
func openFiles(pid int) map[string]bool {
	out := map[string]bool{}
	pids := []string{strconv.Itoa(pid)}
	if b, err := exec.Command("pgrep", "-P", strconv.Itoa(pid)).Output(); err == nil {
		pids = append(pids, strings.Fields(string(b))...)
	}
	b, err := exec.Command("lsof", "-n", "-Fn", "-p", strings.Join(pids, ",")).Output()
	if err != nil && len(b) == 0 {
		return out
	}
	for _, l := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(l, "n") && strings.Contains(l, "rollout-") {
			path := l[1:]
			out[path] = true
			if real, err := filepath.EvalSymlinks(path); err == nil {
				out[real] = true
			}
		}
	}
	return out
}

// saveLimits records the rate limits Codex reported for the account.
func (w *codexWrapper) saveLimits(l codex.Limits) {
	if l.At.IsZero() {
		return
	}
	p := w.r.P
	key := w.ident.Key(w.acct.Name)
	var u store.Usage
	_ = store.ReadJSON(p.UsageFile(key), &u)
	if !u.SeenAt.Before(l.At) {
		return // already have this reading, or a newer one
	}
	u.Identity, u.Profile = w.ident, w.acct.Name
	if l.FiveHour != nil {
		u.FiveHour = l.FiveHour
	}
	if l.Week != nil {
		u.SevenDay = l.Week
	}
	u.SeenAt = l.At
	u.Available = true
	if w.ident.Plan != "" {
		u.Plan = w.ident.Plan
	}
	if err := store.SaveUsage(p, u); err != nil {
		store.Logf(p, "usage %s: save: %v", w.acct.Name, err)
	}
}

func (w *codexWrapper) finish() {
	_ = store.UpdateSession(w.r.P, w.id, func(s *store.Session) {
		s.State, s.WrapperPID = store.StateEnded, 0
		s.SwitchTo, s.SwitchForce, s.SwitchCompact = "", false, false
	})
	if !w.known {
		// Codex never wrote a log (it was closed before the first message):
		// there is nothing to resume, so leave nothing behind.
		_ = os.Remove(w.r.P.SessionFile(w.id))
	}
}
