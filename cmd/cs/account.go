package main

import (
	"fmt"
	"os"
	"os/exec"

	"claude-sessions/internal/accounts"
	"claude-sessions/internal/paths"
)

func cmdAccount(p paths.Paths, args []string) int {
	codex := false
	var rest []string
	for _, a := range args {
		if a == "--codex" {
			codex = true
		} else {
			rest = append(rest, a)
		}
	}
	args = rest
	if len(args) == 0 {
		args = []string{"list"}
	}
	switch args[0] {
	case "list":
		for _, a := range accounts.List(p) {
			in := "signed out"
			if accounts.LoggedIn(p, a) {
				in = "signed in"
			}
			kind := "claude"
			if a.IsCodex() {
				kind = "codex"
			}
			fmt.Printf("%-16s %-6s %-40s %s\n", a.Name, kind, accounts.IdentityOf(a).Label(a.Name), in)
		}
		return 0
	case "add":
		if len(args) != 2 {
			return fail("usage: cs account add <name> [--codex]")
		}
		kind := accounts.KindClaude
		if codex {
			kind = accounts.KindCodex
		}
		a, err := accounts.CreateKind(p, args[1], kind)
		if err != nil {
			return fail(err.Error())
		}
		fmt.Printf("Created %s account %q. Signing in:\n", a.Tool(), a.Name)
		if err := claudeAuth(p, a, "login"); err != nil {
			return fail(fmt.Sprintf("sign-in did not complete (%v). Run `cs account login %s` to try again.", err, a.Name))
		}
		return 0
	case "login":
		if len(args) != 2 {
			return fail("usage: cs account login <name>")
		}
		a, ok := accounts.Get(p, args[1])
		if !ok {
			return fail(fmt.Sprintf("no account named %q", args[1]))
		}
		if err := accounts.EnsureLinks(p, a); err != nil {
			return fail(err.Error())
		}
		if err := claudeAuth(p, a, "login"); err != nil {
			return fail(err.Error())
		}
		return 0
	case "remove":
		if len(args) != 2 {
			return fail("usage: cs account remove <name>")
		}
		a, ok := accounts.Get(p, args[1])
		if !ok {
			return fail(fmt.Sprintf("no account named %q", args[1]))
		}
		if a.Name == paths.DefaultAccount {
			return fail("the default account is ~/.claude itself and cannot be removed")
		}
		// Sign out first so no login is left behind in the Keychain.
		if err := claudeAuth(p, a, "logout"); err != nil {
			fmt.Fprintf(os.Stderr, "cs: sign-out reported: %v (continuing)\n", err)
		}
		if err := accounts.Delete(p, a.Name); err != nil {
			return fail(err.Error())
		}
		fmt.Printf("Removed account %q.\n", a.Name)
		return 0
	}
	return fail("usage: cs account add|login|list|remove [name] [--codex]")
}

// claudeAuth runs the account's own sign-in or sign-out: `claude auth <sub>`,
// or `codex login`/`codex logout` for a Codex account.
func claudeAuth(p paths.Paths, a accounts.Account, sub string) error {
	cmd := exec.Command(p.ClaudeBin, "auth", sub)
	if a.IsCodex() {
		cmd = exec.Command(p.CodexBin, sub) // "login" or "logout"
	}
	cmd.Env = accounts.Environ(p, a, os.Environ())
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd.Run()
}

func fail(msg string) int {
	fmt.Fprintln(os.Stderr, "cs: "+msg)
	return 1
}
