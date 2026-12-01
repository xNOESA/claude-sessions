# claude-sessions

`cs` runs Claude Code sessions under several Claude accounts on one machine.
Any account can start a session, continue one another account began, or take
over a running one, and a dashboard shows every session, its account, usage
and progress.

## How it works

- `~/.claude` stays as it is. It is the shared history and the `default`
  account, so plain `claude` keeps working and sees the same sessions.
- Each extra account gets its own Claude Code config directory under
  `~/.claude-sessions/accounts/`, signed in once, with its history, task
  lists, settings, skills and plugins linked back to `~/.claude`.
- `cs new` and `cs resume` wrap `claude`. The wrapper holds a lock on the
  session and relaunches it under another account when you run `cs switch`.
- Hooks and the status line, added for that launch only, report state to
  `~/.claude-sessions/state/`. The dashboard reads those files.

`cs` never reads, copies or stores a login. Claude Code keeps its own.

## Install

Go 1.22 or newer; macOS or Linux.

```bash
go install ./cmd/cs
```

## First run

```bash
cs account add work
```

That creates the `work` account and runs `claude auth login` for it. Then,
in a project directory:

```bash
cs new -a work -n "first task"
```

In another terminal:

```bash
cs
```

## Commands

| Command | What it does |
| --- | --- |
| `cs` or `cs status` | Live dashboard, drawn on a black background for contrast (`--no-black` keeps your terminal's own). `--once` prints it once, `--json` for scripts, `--all` includes sessions older than 24 hours. |
| `cs account add <name> [--codex]` | Create an account and sign in to it. `--codex` makes an OpenAI Codex account (see "Codex accounts"). |
| `cs account login <name>` | Sign in again. |
| `cs account list` | Accounts, who each is signed in as, and whether the login is current. |
| `cs account remove <name>` | Sign out and delete the account's directory. Shared history is untouched. |
| `cs new [--codex] [-a account] [-n name] [--prompt text] [-- claude flags]` | Start a session in the current directory. `--codex`, or a Codex account after `-a`, starts Codex instead of Claude Code. |
| `cs resume [session] [-a account] [--compact] [--force] [-- claude flags]` | Continue a session under any account. With no session, pick from this project's. |
| `cs switch <session> <account> [--compact] [--yes] [--force]` | Move a running session to another account. Waits for the current turn, and any background work it left running, to finish unless forced. See "Switching between organizations". |
| `cs project show` / `cs project set <key> <value>` | Optional settings for the current project. |
| `cs coord ...` | Sessions in the same repository coordinate. See "Sessions working in the same repository". |
| `cs hub serve` / `join` / `status` / `leave` | Share that coordination between machines. See "Sessions on several machines". |

Flags after `--` go to `claude` and are repeated every time the session is
relaunched for a switch, so put only flags there (`-- --model opus`). Give a
first message with `--prompt`; it is sent once. `cs` sets `--resume`,
`--session-id` and `--settings` itself and refuses them after `--`.

A session is named by its id, the start of its id, or its name. With no
`-a`, `cs` uses the account the session last ran under, then the project's
default, then asks.

## Codex accounts

`cs` also runs OpenAI's Codex CLI. `cs account add oa --codex` makes a Codex
account: its own `CODEX_HOME` under `~/.claude-sessions/accounts/oa`, signed
in with `codex login`, with `sessions/`, `config.toml`, `AGENTS.md`,
`history.jsonl`, `session_index.jsonl`, `skills/` and `rules/` linked from
`~/.codex` so every Codex account sees the same sessions and settings (the
same idea as `~/.claude` for Claude accounts). Its login, state databases and
background server stay its own.

- `cs new --codex` (or `cs new -a oa`) starts `codex --no-daemon` under a
  Codex account, so the session runs in that process rather than in Codex's
  shared background server; flags after `--` go to `codex`. `cs resume <id>`
  continues a Codex session under any Codex account (`codex resume`).
  `CODEX_API_KEY`, `CODEX_ACCESS_TOKEN`, `OPENAI_API_KEY`,
  `OPENAI_ORGANIZATION` and `OPENAI_PROJECT` are not passed on, so the
  account's own login is used.
- `cs` follows the session's log in `~/.codex/sessions/` for its state
  (working or idle), model and context, and for the 5-hour and weekly limits
  Codex reports. Those limits are the account's usage on the dashboard; they
  update while a Codex session runs, not from a probe. Codex doesn't log
  approval requests, so a session waiting for one shows as working, not as
  needing you.
- A Codex session names itself when it writes its first log line; until then
  `cs` shows it under a provisional id. If it closes before the first
  message, nothing is left behind.
- Accounts don't mix: a Codex session runs only on Codex accounts and a
  Claude session only on Claude accounts. `cs switch` doesn't move a running
  Codex session; end it and `cs resume <id> -a <other>`.
- `cs coord` and background-work reporting are Claude-only.

Set `CS_CODEX_DIR` and `CS_CODEX_BIN` to use another shared directory or
`codex` executable.

## Switching between organizations

Claude's thinking is bound to the organization that produced it. When a
session moves to an account in another organization, the conversation
carries over but Claude cannot reuse its earlier thinking there: it shows a
"can't use thinking from another organization" notice, and its next replies
are slower and use more tokens. Accounts in the same organization are not
affected, and moving the session back makes the thinking usable again.

`cs` knows each account's organization, so:

- Switching within an organization just happens.
- `cs switch` to another organization stops and asks first. Answer at the
  prompt, or pass one of:
  - `--compact` summarises the session under the current account before
    the move, so no earlier thinking is left behind. It costs one
    summarising request on the current account and, like any compact,
    trades detail for a shorter history. If that account has no usage left
    the compact fails; `cs` says so and switches anyway.
  - `--yes` switches as it is and accepts the notice.
- `cs resume -a <account>` into another organization prints a note;
  `--compact` works there too.
- When `cs` asks which account to resume under, each is marked as the same
  or another organization.

## The dashboard

```
PROJECT  SESSION      STATE      ACCOUNT       5h   WEEK  CTX  MODELS                      TASK           PLAN
api      week-10 run  working    ana@acme.com  16%  52%   48%  Fable $33.83 · Haiku $0.06  3/5 fix relay  week 10/14
site     mailer       needs you  bo@other.org  8%   3%    12%  Sonnet $1.12                1/2 form test  —

ACCOUNTS
default  ana@acme.com  [Acme] · max  · 4m ago   ● active
   $$    ━━━━━━━━━━━━━━━━━━━━━━──────────────────  55%  $21.99 / $40.00
   5h    ━━━━━━──────────────────────────────────  16%  resets 3h 32m · 00:10
   7d    ━━━━━━━━━━━━━━━━━━━━━───────────────────  52%  resets 1d 7h · Nov 15 03:59
   Fable ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━──────  85%  resets 1d 7h · Nov 15 04:00
   models 5h  Fable ≈$33.83 · Haiku ≈$0.06
   models 7d  Fable ≈$212.40 · Sonnet ≈$4.10 · Haiku ≈$0.92

work     bo@other.org  [Other Org] · max  · 4m ago   ● active
   5h    ━━━─────────────────────────────────────   8%  resets 1h 2m · 21:40
   7d    ━───────────────────────────────────────   3%  resets 4d 22h · Nov 18 19:00
   models 5h  Sonnet ≈$1.12
```

Sessions:

- **ACCOUNT** is the login the session is really using, re-read on every
  status line refresh, so a `/login` inside a session shows up.
- **5h / WEEK** are that account's limits. Amber from 75%, red from 90%.
- **MODELS** lists each model the session has used, subagents included,
  with the cost Claude Code recorded for it. Costs are at API prices, so on
  a subscription they measure how much was used, not what you paid. The
  figure can trail a running session by a few turns.
- **TASK** is the session's own to-do list.
- **PLAN** is the project's plan, when one is found.
- **STATE** is `working` during a turn, `needs you` when it waits on you,
  and `idle` when it's done. `background: 2 agents, 1 shell` means the turn
  is over but work it started is still running (background agents, shell
  commands, monitors) and will report back. It is read from the list Claude
  Code passes to the Stop and SubagentStop hooks, so it updates when a turn
  ends or an agent finishes, not continuously. `cs switch` waits for that
  work too (`--force` stops it). `unmanaged` means the session was started
  with plain `claude`; `cs resume` picks it up.

Accounts, one block each, headed by the name you pass to `-a`:

- **$$** is extra-usage spend against its monthly limit, when enabled.
- **5h**, **7d** and any per-model weekly limits (e.g. **Fable**) show how
  full each window is and when it resets.
- **● active** marks accounts with a running session; `· 4m ago` is the age
  of the reading.
- **models 5h / 7d** estimate what each model cost on that account in its
  current 5-hour and 7-day windows (`≈`). They come from the session
  histories on this machine only, so use on other devices or on claude.ai is
  not included. A session that moved between accounts is split at the
  moment of each switch; anything from before `cs` first ran a session, and
  sessions started with plain `claude`, count against the `default` account.

Account usage is read by asking Claude Code itself: every five minutes while
the dashboard is open, `cs` starts `claude` briefly under each account and
sends its `get_usage` request. That makes no model call and costs nothing,
and it works for accounts with no session running. `cs` still never touches
a login. `cs status --no-refresh` skips the check and shows what is stored.

That `claude` is left to exit by itself after it answers (about a second;
SIGTERM after ten, SIGKILL only if that fails), because it may be saving a
refreshed login on the way out, and cutting it off then signs the account
out. An account whose running sessions are already reporting 5h and week
figures through the status line is checked every 30 minutes instead, for its
per-model and extra-usage figures, and only one check per account runs at a
time even when Central and a dashboard both ask.

## Sessions working in the same repository

Sessions started by `cs` know about each other when they work in the same
repository, whichever account they run under. A repository is its git
clone, so every worktree of it counts, and a file is the same file on any
branch.

- **At the start** a session is told which other live sessions are in the
  repository, what each has edited in the last 12 hours (branch and
  worktree), their claims, and the last day's notes. A later prompt repeats
  this only when something changed.
- **Before an edit** to a file another live session edited or claimed, the
  session is told who, where and when. It is a note in Claude's context, not
  a block, and your permission settings still decide as usual.
- **`cs coord`**, from inside a session, for what the hooks cannot infer:

  | Command | What it does |
  | --- | --- |
  | `cs coord peers` | Who else is working here and on what. |
  | `cs coord claim <path>... -m "why"` | Mark paths you are about to change; others are warned before editing them. |
  | `cs coord release [path...]` | Drop your claims. Claims of a session that stops are dropped too. |
  | `cs coord note "text"` | Leave a note; the others see it on their next prompt. |
  | `cs coord reserve <name>` | Take a name once, such as the next ADR number. Anyone after you is refused. |
  | `cs coord overview --json` | Every repository with live sessions, their files and the overlaps, for dashboards. |

All of this is kept in `~/.claude-sessions/state/coord/`. Edits are
recorded by a hook after each Edit, Write, MultiEdit or NotebookEdit; files
changed another way (a script, `git checkout`) are not seen. Sessions on
other machines are seen only through a hub (next section).

## Sessions on several machines

With a hub, everything in the previous section also covers sessions on
other machines: who is working in the repository, the warning before an
edit, claims, notes and reservations. A repository is the same on two
machines when its `origin` remote is the same, whatever its path, so every
machine needs its own clone; a repository with no remote stays on its
machine.

On the machine that will run the hub, and leave it running:

```bash
cs hub serve
```

It joins that machine to itself and prints the command for the others
(pass `--listen <address>:7478` to use another private address instead):

```bash
cs hub join http://100.101.102.103:7478 <token> [--machine name]
```

`cs hub status` shows the hub, the last sync and the machines on it;
`cs hub leave` stops sharing.

The hub listens on 127.0.0.1:7478 for its own machine and, as soon as the
machine has a Tailscale address (at login, or once Tailscale is installed),
on that address too, printing the join command then. To keep it running on
macOS, save this as `~/Library/LaunchAgents/com.claude-sessions.hub.plist`
(with your path to `cs`) and run
`launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/com.claude-sessions.hub.plist`:

```xml
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key><string>com.claude-sessions.hub</string>
	<key>ProgramArguments</key>
	<array><string>/Users/you/go/bin/cs</string><string>hub</string><string>serve</string></array>
	<key>RunAtLoad</key><true/>
	<key>KeepAlive</key><true/>
	<key>ThrottleInterval</key><integer>10</integer>
	<key>StandardOutPath</key><string>/Users/you/.claude-sessions/state/hub/server.log</string>
	<key>StandardErrorPath</key><string>/Users/you/.claude-sessions/state/hub/server.log</string>
</dict>
</plist>
```

After upgrading cs, restart it with
`launchctl kickstart -k gui/$(id -u)/com.claude-sessions.hub`.

How it works:

- While any cs session runs on a machine, its wrapper sends the machine's
  live work to the hub every 5 seconds and keeps the other machines' work in
  `state/coord/remote.json`. Hooks read only that file, so they never wait on
  the network and work inside a sandbox that has none. Work from a machine
  that stops syncing is dropped after about a minute and a half.
- `cs coord reserve` asks the hub, so a name is taken once across all
  machines. Inside a sandbox the request goes through the wrapper.
- Central and `cs coord overview` sync on their own when no session is
  running on the machine.

What crosses machines: session names, account emails, repository remotes,
branches, file paths relative to the repository, worktree names, claims and
notes. Never code, transcripts or logins. The hub runs no commands. Every
request carries the hub's token (kept in `state/hub/server/token` on the hub
and in `~/.claude-sessions/hub.json`, mode 0600, on each machine). The hub
speaks plain HTTP: run it on a private network such as Tailscale, which
encrypts the traffic. It refuses to listen on every interface unless given
`--any-interface`.

## Per-project settings

All optional, stored in `~/.claude-sessions/projects.json`, nothing is added
to the project. A project is the main repository of the current git checkout
(worktrees share their repository's settings), or the directory itself.

| Key | Meaning |
| --- | --- |
| `plan.file` | Markdown file whose `- [ ]` / `- [x]` items are counted. |
| `plan.command` | Shell command, run in the project root, that prints `done total [label]`. At most once a minute, 5 second limit. |
| `default_account` | Account used when none is given. |
| `allowed_accounts` | Comma-separated emails, organization names or account names. Any other account is refused. |
| `launch` | Command that wraps Claude, with `{claude}`, `{config_dir}` and `{state_dir}` placeholders. |

Without settings, `cs` looks for the newest `docs/superpowers/plans/*.md`,
then `PLAN.md`, `TODO.md` and `docs/plan.md`.

A plan that is not a checklist, for example a JSON array of items with a
`status` field, needs a command. Put it in a small script:

```bash
#!/bin/sh
# plan-progress.sh: prints "done total"
jq -r '"\([.[] | select(.status == "Done")] | length) \(length)"' tracker.json
```

```bash
cs project set plan.command "sh plan-progress.sh"
```

### Allowed accounts

Resuming or switching a session sends that project's whole conversation,
code included, through the other account's organization. By default every
account may run every project. To restrict one:

```bash
cs project set allowed_accounts "ana@acme.com"
```

### Sandboxed projects

If a project runs Claude inside a sandbox wrapper, set `launch`. `cs` itself
stays outside the sandbox. Inside it, Claude needs its config directory and
the reporter needs the state directory, so grant exactly those:

```bash
cs project set launch "nono run --allow-cwd --profile claude --allow {config_dir} --allow {state_dir} -- {claude}"
```

Check your sandbox's own flags; the ones above are an illustration. The
sandbox must also be able to execute the `cs` binary. If the reporter cannot
write, the session still runs and the dashboard shows it as
`running, no reports`.

## Limits

- Subscription (claude.ai) logins only. API-key and Console accounts are not
  supported. `ANTHROPIC_API_KEY`, `ANTHROPIC_AUTH_TOKEN` and
  `CLAUDE_CODE_OAUTH_TOKEN` are removed from sessions, and `cs` refuses to
  launch if the shared settings define `apiKeyHelper`.
- A session restarts to change account. It keeps its conversation.
- Plain `claude --resume` on a session `cs` is running is not prevented.
  `cs` refuses to resume a session that looks open elsewhere, on a best
  effort basis.
- MCP servers added with `claude mcp add` at user or local scope are per
  account. Project-level servers and permissions follow the session.
- A project may ask for trust once per account.
- If an account's directory already holds its own `settings.json` or
  similar where a link to the shared one belongs, `cs` warns and carries on
  with the private copy. A private history directory is refused.
- No automatic account rotation: every switch is your command.
- The `get_usage` request is how Claude Code's own usage screen gets its
  numbers, but it is not in the public documentation and could change. If it
  stops answering, the account shows "usage unavailable" and the 5h and week
  figures fall back to what running sessions report.
- The transcript format is internal to Claude Code. If it changes, task
  progress shows `—` until the parser is updated.

## Compatibility

`cs` relies on a few Claude Code behaviours that its documentation does not
promise: resuming a session under a different config directory, hooks and a
status line passed with `--settings`, and where the signed-in account is
recorded. The scripts in `proofs/` check each one against real accounts.
Run them once before first use and again after upgrading Claude Code;
`docs/acceptance.md` explains what to do if one fails.

## Development

```bash
make test
```

Tests use `testdata/fakeclaude`; none needs a login or the network.
