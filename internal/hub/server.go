package hub

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"claude-sessions/internal/coord"
	"claude-sessions/internal/store"
)

// discoverEvery is how often Serve looks for another address.
var discoverEvery = 10 * time.Second

// maxBody bounds a request: a machine's snapshot is a few kilobytes.
const maxBody = 1 << 20

// Server holds what the machines published. Snapshots live in memory (the
// machines publish again within seconds of a restart); reservations are
// kept on disk, because a name once taken must stay taken.
type Server struct {
	dir   string
	token string
	now   func() time.Time

	mu       sync.Mutex
	machines map[string]present
	reserved map[string]Reservation // RepoID + "\x00" + name
}

type present struct {
	instance string
	seen     time.Time
	snap     coord.Snapshot
}

// TokenFile is where the hub keeps its token, under its directory.
func TokenFile(dir string) string { return filepath.Join(dir, "token") }

// NewServer opens the hub's state in dir, creating its token on first use.
func NewServer(dir string) (*Server, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	tok, err := os.ReadFile(TokenFile(dir))
	if errors.Is(err, os.ErrNotExist) {
		tok = []byte(randomHex(24))
		err = os.WriteFile(TokenFile(dir), append(tok, '\n'), 0o600)
	}
	if err != nil {
		return nil, err
	}
	s := &Server{dir: dir, token: strings.TrimSpace(string(tok)), now: time.Now,
		machines: map[string]present{}, reserved: map[string]Reservation{}}
	if s.token == "" {
		return nil, errors.New("the hub token file is empty: " + TokenFile(dir))
	}
	_ = store.ReadJSON(s.reservedFile(), &s.reserved)
	if s.reserved == nil {
		s.reserved = map[string]Reservation{}
	}
	return s, nil
}

// Token is what machines need to join.
func (s *Server) Token() string { return s.token }

func (s *Server) reservedFile() string { return filepath.Join(s.dir, "reserved.json") }

// Handler serves the hub's API.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/snapshot", s.snapshot)
	mux.HandleFunc("/v1/reserve", s.reserve)
	mux.HandleFunc("/v1/machines", s.list)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || subtle.ConstantTimeCompare([]byte(got), []byte(s.token)) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxBody)
		mux.ServeHTTP(w, r)
	})
}

// Serve runs the hub on every address in addrs until ctx ends. When more is
// not nil it is asked every 10 seconds for another address to listen on (a
// Tailscale address that comes up after the hub started), and added is told
// about each one the hub then listens on.
func (s *Server) Serve(ctx context.Context, addrs []string, more func() string, added func(addr string)) error {
	srv := &http.Server{Handler: s.Handler(),
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second, IdleTimeout: time.Minute}
	errc := make(chan error, 1)
	listening := map[string]bool{}
	listen := func(addr string) error {
		l, err := net.Listen("tcp", addr)
		if err != nil {
			return err
		}
		listening[addr] = true
		go func() {
			if err := srv.Serve(l); err != nil && !errors.Is(err, http.ErrServerClosed) {
				select {
				case errc <- err:
				default:
				}
			}
		}()
		return nil
	}
	for _, a := range addrs {
		if err := listen(a); err != nil {
			_ = srv.Close()
			return err
		}
	}
	tick := time.NewTicker(discoverEvery)
	defer tick.Stop()
	for {
		select {
		case err := <-errc:
			_ = srv.Close()
			return err
		case <-ctx.Done():
			sctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			return srv.Shutdown(sctx)
		case <-tick.C:
			if more == nil {
				continue
			}
			if a := more(); a != "" && !listening[a] {
				if err := listen(a); err == nil && added != nil {
					added(a)
				}
			}
		}
	}
}

func (s *Server) snapshot(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPut {
		http.Error(w, "use PUT", http.StatusMethodNotAllowed)
		return
	}
	var req PushRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad snapshot", http.StatusBadRequest)
		return
	}
	m := req.Snapshot.Machine
	if !ValidMachine(m) || req.Instance == "" {
		http.Error(w, "bad machine name", http.StatusBadRequest)
		return
	}
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if old, ok := s.machines[m]; ok && old.instance != req.Instance && now.Sub(old.seen) < MachineTTL {
		http.Error(w, "another machine is using the name "+m+"; join with --machine <another name>", http.StatusConflict)
		return
	}
	s.machines[m] = present{instance: req.Instance, seen: now, snap: req.Snapshot}
	reply := PushReply{Machines: []coord.Snapshot{}}
	for name, p := range s.machines {
		switch {
		case now.Sub(p.seen) >= MachineTTL:
			delete(s.machines, name)
		case name != m:
			reply.Machines = append(reply.Machines, p.snap)
		}
	}
	sort.Slice(reply.Machines, func(i, j int) bool { return reply.Machines[i].Machine < reply.Machines[j].Machine })
	writeJSON(w, reply)
}

func (s *Server) reserve(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "use POST", http.StatusMethodNotAllowed)
		return
	}
	var req ReserveRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.RepoID == "" || req.Name == "" || len(req.Name) > 200 || !ValidMachine(req.Machine) {
		http.Error(w, "bad reservation", http.StatusBadRequest)
		return
	}
	key := req.RepoID + "\x00" + req.Name
	s.mu.Lock()
	defer s.mu.Unlock()
	if h, ok := s.reserved[key]; ok {
		writeJSON(w, ReserveReply{OK: false, Holder: h})
		return
	}
	mine := Reservation{Name: req.Name, Machine: req.Machine, Session: req.Session, Label: req.Label, At: s.now()}
	s.reserved[key] = mine
	if err := store.WriteJSON(s.reservedFile(), s.reserved); err != nil {
		delete(s.reserved, key)
		http.Error(w, "could not record the reservation", http.StatusInternalServerError)
		return
	}
	writeJSON(w, ReserveReply{OK: true, Holder: mine})
}

func (s *Server) list(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "use GET", http.StatusMethodNotAllowed)
		return
	}
	now := s.now()
	s.mu.Lock()
	reply := MachinesReply{Machines: []MachineInfo{}}
	for name, p := range s.machines {
		if now.Sub(p.seen) < MachineTTL {
			reply.Machines = append(reply.Machines, MachineInfo{Machine: name, Seen: p.seen, Sessions: len(p.snap.Sessions)})
		}
	}
	s.mu.Unlock()
	sort.Slice(reply.Machines, func(i, j int) bool { return reply.Machines[i].Machine < reply.Machines[j].Machine })
	writeJSON(w, reply)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}
