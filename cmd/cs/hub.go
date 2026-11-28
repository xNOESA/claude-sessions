package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"claude-sessions/internal/coord"
	"claude-sessions/internal/hub"
	"claude-sessions/internal/paths"
)

const hubUsage = `usage: cs hub <command>   (sessions on several machines see each other)

  cs hub serve [--listen host:port] [--any-interface]
        run the hub on this machine (leave it running). It listens on this
        machine's Tailscale address when it has one, else 127.0.0.1, port 7478,
        and prints the command that joins another machine to it.
  cs hub join <url> <token> [--machine name]
        join this machine to a hub; the name defaults to the host name
  cs hub status                         the hub, the last sync and the other machines
  cs hub leave                          stop sharing this machine's work

Only coordination data crosses machines: session names, account emails,
repository remotes, branches, file paths, claims and notes. Repositories are
matched by their origin remote; one without a remote stays on its machine.
`

func cmdHub(p paths.Paths, args []string) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		fmt.Print(hubUsage)
		return 0
	}
	rest := args[1:]
	switch args[0] {
	case "serve":
		return hubServe(p, rest)
	case "join":
		return hubJoin(p, rest)
	case "status":
		return hubStatus(p)
	case "leave":
		if err := hub.Leave(p); err != nil {
			return fail(err.Error())
		}
		fmt.Println("This machine left the hub; its sessions no longer share their work with other machines.")
		return 0
	}
	fmt.Fprint(os.Stderr, hubUsage)
	return 2
}

func hubServe(p paths.Paths, args []string) int {
	listen, any := "", false
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--listen" && i+1 < len(args):
			listen = args[i+1]
			i++
		case args[i] == "--any-interface":
			any = true
		default:
			return fail("usage: cs hub serve [--listen host:port] [--any-interface]")
		}
	}
	note := ""
	if listen == "" {
		if ip := tailscaleIP(); ip != "" {
			listen = net.JoinHostPort(ip, strconv.Itoa(hub.Port))
		} else {
			listen = net.JoinHostPort("127.0.0.1", strconv.Itoa(hub.Port))
			note = "No Tailscale address found, so only this machine can reach the hub. Pass --listen <address>:7478 with an address the other machines can reach on a private network."
		}
	}
	host, _, err := net.SplitHostPort(listen)
	if err != nil {
		return fail("--listen takes host:port, e.g. 100.101.102.103:7478")
	}
	if ip := net.ParseIP(host); (host == "" || ip != nil && ip.IsUnspecified()) && !any {
		return fail("refusing to listen on every interface; give one address (a Tailscale or other private one), or pass --any-interface if you mean it")
	}
	srv, err := hub.NewServer(p.HubDir() + "/server")
	if err != nil {
		return fail(err.Error())
	}
	url := "http://" + listen
	if _, joined := hub.LoadConfig(p); !joined {
		if err := hub.SaveConfig(p, hub.Config{URL: url, Token: srv.Token(), Machine: hub.DefaultMachine()}); err == nil {
			fmt.Printf("This machine joined its own hub as %q.\n", hub.DefaultMachine())
		}
	}
	fmt.Printf("Hub listening on %s. On each other machine, run:\n\n  cs hub join %s %s\n\n", listen, url, srv.Token())
	if note != "" {
		fmt.Println(note)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := srv.Serve(ctx, listen); err != nil && !errors.Is(err, context.Canceled) {
		return fail(err.Error())
	}
	return 0
}

// tailscaleIP is this machine's Tailscale IPv4 address (100.64.0.0/10), if any.
func tailscaleIP() string {
	_, cgnat, _ := net.ParseCIDR("100.64.0.0/10")
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return ""
	}
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil && cgnat.Contains(n.IP) {
			return n.IP.String()
		}
	}
	return ""
}

func hubJoin(p paths.Paths, args []string) int {
	var pos []string
	machine := hub.DefaultMachine()
	for i := 0; i < len(args); i++ {
		if args[i] == "--machine" && i+1 < len(args) {
			machine = args[i+1]
			i++
			continue
		}
		pos = append(pos, args[i])
	}
	if len(pos) != 2 {
		return fail("usage: cs hub join <url> <token> [--machine name]")
	}
	url, err := hub.CheckURL(pos[0])
	if err != nil {
		return fail(err.Error())
	}
	if !hub.ValidMachine(machine) {
		return fail("a machine name is letters, digits, '-', '_' and '.', up to 64 characters")
	}
	cfg := hub.Config{URL: url, Token: pos[1], Machine: machine}
	old, hadOld := hub.LoadConfig(p)
	if hadOld && old.Machine == machine {
		cfg.Instance = old.Instance
	}
	if err := hub.SaveConfig(p, cfg); err != nil {
		return fail(err.Error())
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := hub.SyncOnce(ctx, p); err != nil {
		if hadOld {
			_ = hub.SaveConfig(p, old) // keep the hub that worked
		} else {
			_ = hub.Leave(p)
		}
		return fail("could not join: " + err.Error())
	}
	fmt.Printf("Joined the hub at %s as %q. Sessions started by cs here now share their work with the other machines.\n", url, machine)
	return 0
}

func hubStatus(p paths.Paths) int {
	cfg, ok := hub.LoadConfig(p)
	if !ok {
		fmt.Println("This machine has not joined a hub. See cs hub help.")
		return 0
	}
	now := time.Now()
	fmt.Printf("Hub      %s\nMachine  %s\n", cfg.URL, cfg.Machine)
	st := hub.LoadStatus(p)
	switch {
	case st.TriedAt.IsZero():
		fmt.Println("Sync     not yet: it runs while a cs session runs here")
	case st.Error != "":
		fmt.Printf("Sync     failing (%s): %s\n", coord.Ago(now.Sub(st.TriedAt)), st.Error)
	default:
		fmt.Printf("Sync     ok, %s", coord.Ago(now.Sub(st.OKAt)))
		if !hub.Syncing(p) {
			fmt.Print(" (no cs session is running here, so it is not syncing now)")
		}
		fmt.Println()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ms, err := hub.NewClient(cfg).Machines(ctx)
	if err != nil {
		fmt.Println("Machines unknown: " + err.Error())
		return 1
	}
	fmt.Println("Machines on the hub:")
	for _, m := range ms {
		me := ""
		if m.Machine == cfg.Machine {
			me = " (this machine)"
		}
		fmt.Printf("  %-20s %d live session(s), seen %s%s\n", m.Machine, m.Sessions, coord.Ago(now.Sub(m.Seen)), me)
	}
	return 0
}
