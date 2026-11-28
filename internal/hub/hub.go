// Package hub lets sessions on different machines see each other.
//
// One machine runs `cs hub serve`; every machine (that one included) joins
// it with `cs hub join`. While any cs session runs on a machine, its wrapper
// publishes the machine's live work (coord.LocalSnapshot) to the hub every
// few seconds and caches the other machines' snapshots for coord, so hooks
// never wait on the network and keep working inside a sandbox that has
// none. Reservations are the one thing that must be decided in one place,
// so they go to the hub itself.
//
// Only coordination data crosses machines: session names, account emails,
// repository remotes, branches, file paths, claims and notes. The hub runs
// no commands and never sees code or transcripts. Every request carries the
// hub's token; run it on a private network such as Tailscale.
package hub

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"claude-sessions/internal/coord"
	"claude-sessions/internal/paths"
	"claude-sessions/internal/store"
)

// Port is the hub's default port.
const Port = 7478

// MachineTTL is how long the hub counts a machine as present after its last
// snapshot.
const MachineTTL = 60 * time.Second

// Interval is how often a machine publishes its snapshot.
const Interval = 5 * time.Second

// Config is how this machine reaches the hub (~/.claude-sessions/hub.json).
type Config struct {
	URL      string
	Token    string
	Machine  string // this machine's name on the hub
	Instance string // random, tells two machines that picked one name apart
}

// LoadConfig returns this machine's hub settings, if it joined one.
func LoadConfig(p paths.Paths) (Config, bool) {
	var c Config
	if store.ReadJSON(p.HubFile(), &c) != nil || c.URL == "" || c.Token == "" || c.Machine == "" {
		return Config{}, false
	}
	return c, true
}

// SaveConfig stores the hub settings (mode 0600: it holds the token).
func SaveConfig(p paths.Paths, c Config) error {
	if c.Instance == "" {
		c.Instance = randomHex(8)
	}
	return store.WriteJSON(p.HubFile(), c)
}

// Leave forgets the hub and the other machines' work.
func Leave(p paths.Paths) error {
	_ = os.Remove(remoteCache(p))
	err := os.Remove(p.HubFile())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func remoteCache(p paths.Paths) string { return filepath.Join(p.CoordDir(), "remote.json") }

// CheckURL accepts an http or https URL with a host and nothing after it
// but an optional path.
func CheckURL(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return "", fmt.Errorf("%q is not a hub address; it looks like http://100.101.102.103:%d", raw, Port)
	}
	return strings.TrimSuffix(u.String(), "/"), nil
}

// DefaultMachine names this machine: its host name up to the first dot,
// lowercased.
func DefaultMachine() string {
	h, err := os.Hostname()
	if err != nil || h == "" {
		return "machine-" + randomHex(3)
	}
	h, _, _ = strings.Cut(h, ".")
	return strings.ToLower(h)
}

// ValidMachine reports whether name can name a machine on the hub.
func ValidMachine(name string) bool {
	if name == "" || len(name) > 64 {
		return false
	}
	for _, r := range name {
		if !(r == '-' || r == '_' || r == '.' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9') {
			return false
		}
	}
	return true
}

func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

// The wire format. Every request has `Authorization: Bearer <token>`.

// PushRequest is PUT /v1/snapshot.
type PushRequest struct {
	Instance string
	Snapshot coord.Snapshot
}

// PushReply carries the other machines present on the hub.
type PushReply struct {
	Machines []coord.Snapshot
}

// ReserveRequest is POST /v1/reserve.
type ReserveRequest struct {
	RepoID, Name, Machine, Session, Label string
}

// ReserveReply says whether the name was free; Holder is who has it.
type ReserveReply struct {
	OK     bool
	Holder Reservation
}

// Reservation is who took a name, on which machine.
type Reservation struct {
	Name, Machine, Session, Label string
	At                            time.Time
}

// MachinesReply is GET /v1/machines.
type MachinesReply struct {
	Machines []MachineInfo
}

// MachineInfo is one machine present on the hub.
type MachineInfo struct {
	Machine  string
	Seen     time.Time
	Sessions int
}
