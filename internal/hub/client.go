package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"claude-sessions/internal/coord"
	"claude-sessions/internal/paths"
	"claude-sessions/internal/store"
)

// Client talks to the hub.
type Client struct {
	cfg  Config
	http *http.Client
}

// NewClient returns a client for the hub in cfg.
func NewClient(cfg Config) *Client {
	return &Client{cfg: cfg, http: &http.Client{Timeout: 10 * time.Second}}
}

func (c *Client) do(ctx context.Context, method, path string, body, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.cfg.URL+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.cfg.Token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("the hub at %s did not answer: %w", c.cfg.URL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		if resp.StatusCode == http.StatusUnauthorized {
			return errors.New("the hub refused the token; join again with the token `cs hub serve` printed")
		}
		return fmt.Errorf("the hub answered %s: %s", resp.Status, strings.TrimSpace(string(msg)))
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 8*maxBody)).Decode(out)
}

// Push publishes this machine's snapshot and returns the other machines'.
func (c *Client) Push(ctx context.Context, snap coord.Snapshot) ([]coord.Snapshot, error) {
	var r PushReply
	err := c.do(ctx, http.MethodPut, "/v1/snapshot", PushRequest{Instance: c.cfg.Instance, Snapshot: snap}, &r)
	return r.Machines, err
}

// Reserve asks the hub for a name.
func (c *Client) Reserve(ctx context.Context, req ReserveRequest) (ReserveReply, error) {
	var r ReserveReply
	err := c.do(ctx, http.MethodPost, "/v1/reserve", req, &r)
	return r, err
}

// Machines lists the machines present on the hub.
func (c *Client) Machines(ctx context.Context) ([]MachineInfo, error) {
	var r MachinesReply
	err := c.do(ctx, http.MethodGet, "/v1/machines", nil, &r)
	return r.Machines, err
}

// Status is the outcome of this machine's syncing, for `cs hub status`.
type Status struct {
	TriedAt, OKAt time.Time
	Error         string
}

func statusFile(p paths.Paths) string { return filepath.Join(p.HubDir(), "status.json") }

// LoadStatus returns the last sync's outcome.
func LoadStatus(p paths.Paths) Status {
	var s Status
	_ = store.ReadJSON(statusFile(p), &s)
	return s
}

// SyncOnce publishes this machine's work and caches the other machines'.
func SyncOnce(ctx context.Context, p paths.Paths) error {
	cfg, ok := LoadConfig(p)
	if !ok {
		return errors.New("this machine has not joined a hub (cs hub join)")
	}
	now := time.Now()
	others, err := NewClient(cfg).Push(ctx, coord.LocalSnapshot(p, cfg.Machine, now))
	st := LoadStatus(p)
	st.TriedAt = now
	if err != nil {
		st.Error = err.Error()
	} else {
		st.OKAt, st.Error = now, ""
		err = coord.SaveRemote(p, coord.Remote{At: now, Machines: others})
	}
	_ = store.WriteJSON(statusFile(p), st)
	return err
}

// syncLock is held by the one process on a machine that keeps it in sync.
const syncLock = "hub-sync"

// Syncing reports whether some process on this machine is keeping it in
// sync with the hub.
func Syncing(p paths.Paths) bool { return store.IsLocked(p, syncLock) }

// SyncIfStale syncs once when this machine joined a hub, nothing is keeping
// it in sync, and the last attempt is older than maxAge. Dashboards call it
// so that they show the other machines when no session runs here.
func SyncIfStale(p paths.Paths, maxAge, timeout time.Duration) {
	if _, ok := LoadConfig(p); !ok || Syncing(p) || time.Since(LoadStatus(p).TriedAt) < maxAge {
		return
	}
	release, err := store.AcquireLock(p, syncLock)
	if err != nil {
		return
	}
	defer release()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	_ = SyncOnce(ctx, p)
}

// Start keeps this machine in sync while the calling process runs, if no
// other process does already; cs's session wrapper calls it. It also
// carries out reservations asked for by sessions that cannot reach the
// network themselves (see Reserve). The returned function stops it.
func Start(p paths.Paths) (stop func()) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		var release func()
		defer func() {
			if release != nil {
				release()
			}
		}()
		tick := time.NewTicker(Interval)
		defer tick.Stop()
		poll := time.NewTicker(250 * time.Millisecond)
		defer poll.Stop()
		for first := true; ; first = false {
			if !first {
				select {
				case <-ctx.Done():
					return
				case <-poll.C:
					if release != nil {
						serveRequests(ctx, p)
					}
					continue
				case <-tick.C:
				}
			}
			if _, ok := LoadConfig(p); !ok {
				continue
			}
			if release == nil {
				r, err := store.AcquireLock(p, syncLock)
				if err != nil {
					continue // another process keeps this machine in sync
				}
				release = r
			}
			sctx, scancel := context.WithTimeout(ctx, Interval)
			if err := SyncOnce(sctx, p); err != nil && ctx.Err() == nil {
				store.Logf(p, "hub: %v", err)
			}
			scancel()
		}
	}()
	return func() {
		cancel()
		<-done
	}
}

// Reservations from inside a sandbox: the session's `cs coord reserve` may
// have no network, but it can write cs's state directory, and the wrapper
// outside the sandbox can reach the hub. So the request is a file the
// syncing process answers.

func requestsDir(p paths.Paths) string { return filepath.Join(p.HubDir(), "requests") }

type relayReply struct {
	Reply ReserveReply
	Error string
}

// Reserve takes a name on the hub: through the process keeping this machine
// in sync when there is one, else directly.
func Reserve(p paths.Paths, req ReserveRequest, wait time.Duration) (ReserveReply, error) {
	cfg, ok := LoadConfig(p)
	if !ok {
		return ReserveReply{}, errors.New("this machine has not joined a hub")
	}
	req.Machine = cfg.Machine
	if !Syncing(p) {
		ctx, cancel := context.WithTimeout(context.Background(), wait)
		defer cancel()
		return NewClient(cfg).Reserve(ctx, req)
	}
	id := randomHex(8)
	reqFile := filepath.Join(requestsDir(p), id+".json")
	replyFile := filepath.Join(requestsDir(p), id+".reply")
	if err := store.WriteJSON(reqFile, req); err != nil {
		return ReserveReply{}, err
	}
	defer os.Remove(reqFile)
	defer os.Remove(replyFile)
	for deadline := time.Now().Add(wait); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		var rr relayReply
		if store.ReadJSON(replyFile, &rr) == nil {
			if rr.Error != "" {
				return ReserveReply{}, errors.New(rr.Error)
			}
			return rr.Reply, nil
		}
	}
	return ReserveReply{}, errors.New("no answer from the hub in time; the name may still have been taken, so run the same reserve again to find out")
}

// serveRequests answers the reservation requests waiting in the requests
// directory.
func serveRequests(ctx context.Context, p paths.Paths) {
	files, _ := filepath.Glob(filepath.Join(requestsDir(p), "*.json"))
	if len(files) == 0 {
		return
	}
	cfg, ok := LoadConfig(p)
	if !ok {
		return
	}
	for _, f := range files {
		replyFile := strings.TrimSuffix(f, ".json") + ".reply"
		if _, err := os.Stat(replyFile); err == nil {
			continue
		}
		var req ReserveRequest
		if store.ReadJSON(f, &req) != nil {
			continue
		}
		req.Machine = cfg.Machine
		rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		reply, err := NewClient(cfg).Reserve(rctx, req)
		cancel()
		rr := relayReply{Reply: reply}
		if err != nil {
			rr.Error = err.Error()
		}
		_ = store.WriteJSON(replyFile, rr)
		_ = os.Remove(f)
	}
}
