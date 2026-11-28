package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"claude-sessions/internal/coord"
	"claude-sessions/internal/hub"
	"claude-sessions/internal/paths"
)

const hubUsage = `usage: cs hub <command>   (sessions on several machines see each other)

  cs hub serve [--listen host:port] [--any-interface]
        run the hub on this machine (leave it running). It listens on
        127.0.0.1:7478 and on this machine's Tailscale address as soon as it
        has one, and prints the command that joins another machine to it.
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
	srv, err := hub.NewServer(p.HubDir() + "/server")
	if err != nil {
		return fail(err.Error())
	}
	port := strconv.Itoa(hub.Port)
	loopback := net.JoinHostPort("127.0.0.1", port)
	joinLine := func(addr string) {
		fmt.Printf("%s Other machines join with:\n\n  cs hub join http://%s %s\n\n", time.Now().Format(time.RFC3339), addr, srv.Token())
	}
	var addrs []string
	var more func() string
	if listen != "" {
		host, _, err := net.SplitHostPort(listen)
		if err != nil {
			return fail("--listen takes host:port, e.g. 100.101.102.103:7478")
		}
		if ip := net.ParseIP(host); (host == "" || ip != nil && ip.IsUnspecified()) && !any {
			return fail("refusing to listen on every interface; give one address (a Tailscale or other private one), or pass --any-interface if you mean it")
		}
		addrs = []string{listen}
	} else {
		// This machine always reaches its hub on loopback; other machines on
		// the Tailscale address, which may come up after the hub (at login,
		// or once Tailscale is installed), so it keeps looking for one.
		addrs = []string{loopback}
		more = func() string {
			if ip := tailscaleIP(); ip != "" {
				return net.JoinHostPort(ip, port)
			}
			return ""
		}
		if a := more(); a != "" {
			addrs = append(addrs, a)
		}
	}
	if _, joined := hub.LoadConfig(p); !joined {
		self := addrs[0]
		if err := hub.SaveConfig(p, hub.Config{URL: "http://" + self, Token: srv.Token(), Machine: hub.DefaultMachine()}); err == nil {
			fmt.Printf("This machine joined its own hub as %q.\n", hub.DefaultMachine())
		}
	}
	fmt.Printf("Hub listening on %s.\n", strings.Join(addrs, " and "))
	switch {
	case listen != "":
		joinLine(listen)
	case len(addrs) > 1:
		joinLine(addrs[1])
	default:
		fmt.Println("No Tailscale address yet, so only this machine can reach the hub. It starts listening on one as soon as Tailscale is up, and prints the join command then.")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	added := func(addr string) {
		fmt.Printf("%s Tailscale is up: also listening on %s.\n", time.Now().Format(time.RFC3339), addr)
		joinLine(addr)
	}
	if err := srv.Serve(ctx, addrs, more, added); err != nil && !errors.Is(err, context.Canceled) {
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
		fmt.Println("Sync     not yet: it runs while a session started by this version of cs runs here")
	case st.Error != "":
		fmt.Printf("Sync     failing (%s): %s\n", coord.Ago(now.Sub(st.TriedAt)), st.Error)
	default:
		fmt.Printf("Sync     ok, %s", coord.Ago(now.Sub(st.OKAt)))
		if !hub.Syncing(p) {
			fmt.Print(" (nothing is keeping this machine in sync now: sessions keep it in sync, but only ones started by this version of cs; resume the others to include them)")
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
