package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"claude-sessions/internal/coord"
	"claude-sessions/internal/paths"
	"claude-sessions/internal/store"
)

func newHub(t *testing.T) (*Server, *httptest.Server) {
	t.Helper()
	s, err := NewServer(filepath.Join(t.TempDir(), "hub"))
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	return s, ts
}

func TestTheHubWantsItsToken(t *testing.T) {
	s, ts := newHub(t)
	for _, auth := range []string{"", "Bearer wrong", s.Token()} {
		req, _ := http.NewRequest(http.MethodGet, ts.URL+"/v1/machines", nil)
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("Authorization %q: status %d", auth, resp.StatusCode)
		}
	}
	_, err := NewClient(Config{URL: ts.URL, Token: "nope", Machine: "a", Instance: "1"}).Machines(context.Background())
	if err == nil || !strings.Contains(err.Error(), "refused the token") {
		t.Errorf("err = %v", err)
	}
}

func TestPushSeesTheOtherMachinesAndForgetsQuietOnes(t *testing.T) {
	s, ts := newHub(t)
	clock := time.Now()
	s.now = func() time.Time { return clock }
	a := NewClient(Config{URL: ts.URL, Token: s.Token(), Machine: "laptop", Instance: "i1"})
	b := NewClient(Config{URL: ts.URL, Token: s.Token(), Machine: "studio", Instance: "i2"})
	ctx := context.Background()
	if others, err := a.Push(ctx, coord.Snapshot{Machine: "laptop"}); err != nil || len(others) != 0 {
		t.Fatalf("first push: %v %v", others, err)
	}
	if _, err := b.Push(ctx, coord.Snapshot{Machine: "studio", Sessions: []coord.RemoteSession{{ID: "s1", Name: "far"}}}); err != nil {
		t.Fatal(err)
	}
	others, err := a.Push(ctx, coord.Snapshot{Machine: "laptop"})
	if err != nil || len(others) != 1 || others[0].Machine != "studio" || others[0].Sessions[0].Name != "far" {
		t.Fatalf("others = %+v, %v", others, err)
	}
	// Another machine claiming a name in use is refused...
	dup := NewClient(Config{URL: ts.URL, Token: s.Token(), Machine: "studio", Instance: "i3"})
	if _, err := dup.Push(ctx, coord.Snapshot{Machine: "studio"}); err == nil || !strings.Contains(err.Error(), "--machine") {
		t.Errorf("duplicate name: %v", err)
	}
	// ...and a machine that stops publishing drops out.
	clock = clock.Add(MachineTTL + time.Second)
	if others, _ := a.Push(ctx, coord.Snapshot{Machine: "laptop"}); len(others) != 0 {
		t.Errorf("a quiet machine is still present: %+v", others)
	}
	if _, err := dup.Push(ctx, coord.Snapshot{Machine: "studio"}); err != nil {
		t.Errorf("the name was not freed: %v", err)
	}
}

func TestReservationsAreOnceAndSurviveARestart(t *testing.T) {
	s, ts := newHub(t)
	ctx := context.Background()
	a := NewClient(Config{URL: ts.URL, Token: s.Token(), Machine: "laptop", Instance: "i1"})
	r, err := a.Reserve(ctx, ReserveRequest{RepoID: "github.com/x/y", Name: "ADR-0300", Machine: "laptop", Label: "me"})
	if err != nil || !r.OK {
		t.Fatalf("first: %+v %v", r, err)
	}
	s2, err := NewServer(s.dir)
	if err != nil {
		t.Fatal(err)
	}
	ts2 := httptest.NewServer(s2.Handler())
	defer ts2.Close()
	b := NewClient(Config{URL: ts2.URL, Token: s2.Token(), Machine: "studio", Instance: "i2"})
	r, err = b.Reserve(ctx, ReserveRequest{RepoID: "github.com/x/y", Name: "ADR-0300", Machine: "studio", Label: "far"})
	if err != nil || r.OK || r.Holder.Label != "me" || r.Holder.Machine != "laptop" {
		t.Fatalf("after restart: %+v %v", r, err)
	}
	if r, _ := b.Reserve(ctx, ReserveRequest{RepoID: "github.com/x/z", Name: "ADR-0300", Machine: "studio"}); !r.OK {
		t.Error("the same name in another repository was refused")
	}
}

func TestBadRequestsAreRefused(t *testing.T) {
	s, ts := newHub(t)
	put := func(body string) int {
		req, _ := http.NewRequest(http.MethodPut, ts.URL+"/v1/snapshot", bytes.NewBufferString(body))
		req.Header.Set("Authorization", "Bearer "+s.Token())
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	big, _ := json.Marshal(PushRequest{Instance: "i", Snapshot: coord.Snapshot{Machine: "m", Notes: []coord.RemoteNote{{Text: strings.Repeat("x", maxBody)}}}})
	for name, body := range map[string]string{
		"not JSON":    "{",
		"no instance": `{"Snapshot":{"Machine":"m"}}`,
		"bad name":    `{"Instance":"i","Snapshot":{"Machine":"../m"}}`,
		"too large":   string(big),
	} {
		if code := put(body); code != http.StatusBadRequest {
			t.Errorf("%s: status %d", name, code)
		}
	}
}

// machine is one machine's cs state, with a clone of a shared repository.
type machine struct {
	p    paths.Paths
	repo string // the clone's main checkout
}

func newMachine(t *testing.T, name string, release *[]func()) machine {
	t.Helper()
	d := t.TempDir()
	m := machine{p: paths.Paths{Home: filepath.Join(d, "cs")}, repo: filepath.Join(d, "incanus")}
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = m.repo
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	os.MkdirAll(m.repo, 0o755)
	git("init", "-q", "-b", "main")
	git("remote", "add", "origin", "https://github.com/xNOESA/incanus.git")
	m.repo, _ = filepath.EvalSymlinks(m.repo)
	id := name + "-session"
	store.UpdateSession(m.p, id, func(s *store.Session) {
		s.Managed, s.Name, s.Cwd, s.Profile = true, name+" work", m.repo, "work"
		s.Identity.Email = name + "@acme.com"
	})
	rel, err := store.AcquireLock(m.p, id)
	if err != nil {
		t.Fatal(err)
	}
	*release = append(*release, rel)
	return m
}

// Two machines join one hub over HTTP. The edit made on one is in the
// other's warnings after a sync each, and a reservation made from inside a
// "sandbox" (through the syncing wrapper's relay) is unique across both.
func TestTwoMachinesThroughARealHub(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	s, ts := newHub(t)
	var release []func()
	defer func() {
		for _, r := range release {
			r()
		}
	}()
	laptop, studio := newMachine(t, "laptop", &release), newMachine(t, "studio", &release)
	for _, m := range []struct {
		machine
		name string
	}{{laptop, "laptop"}, {studio, "studio"}} {
		if err := SaveConfig(m.p, Config{URL: ts.URL, Token: s.Token(), Machine: m.name}); err != nil {
			t.Fatal(err)
		}
	}
	loc, _ := coord.Locate(filepath.Join(studio.repo, "core", "ledger.go"))
	coord.NoteEdit(studio.p, "studio-session", loc, time.Now())

	ctx := context.Background()
	for _, p := range []paths.Paths{laptop.p, studio.p, laptop.p} {
		if err := SyncOnce(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	here, _ := coord.Locate(filepath.Join(laptop.repo, "core", "ledger.go"))
	hits := coord.Touching(laptop.p, here, "laptop-session", time.Now())
	if len(hits) != 1 || hits[0].Peer.Machine != "studio" {
		t.Fatalf("hits on the laptop = %+v", hits)
	}
	if w := coord.Warning(hits, here, time.Now()); !strings.Contains(w, "studio@acme.com on studio") {
		t.Errorf("warning:\n%s", w)
	}
	if st := LoadStatus(laptop.p); st.Error != "" || st.OKAt.IsZero() {
		t.Errorf("status = %+v", st)
	}

	// The studio's wrapper is syncing; its session asks through the relay.
	stop := Start(studio.p)
	defer stop()
	for i := 0; i < 50 && !Syncing(studio.p); i++ {
		time.Sleep(20 * time.Millisecond)
	}
	if !Syncing(studio.p) {
		t.Fatal("Start did not take the sync lock")
	}
	r, err := Reserve(studio.p, ReserveRequest{RepoID: "github.com/xnoesa/incanus", Name: "ADR-0300", Session: "studio-session", Label: "studio work"}, 5*time.Second)
	if err != nil || !r.OK || r.Holder.Machine != "studio" {
		t.Fatalf("relayed reserve: %+v %v", r, err)
	}
	// The laptop has no syncing process: it asks the hub directly.
	r, err = Reserve(laptop.p, ReserveRequest{RepoID: "github.com/xnoesa/incanus", Name: "ADR-0300", Session: "laptop-session", Label: "laptop work"}, 5*time.Second)
	if err != nil || r.OK || r.Holder.Machine != "studio" {
		t.Fatalf("second reserve: %+v %v", r, err)
	}
	if left, _ := filepath.Glob(filepath.Join(requestsDir(studio.p), "*")); len(left) != 0 {
		t.Errorf("relay files left behind: %v", left)
	}
}

func TestCheckURL(t *testing.T) {
	for in, ok := range map[string]bool{
		"http://100.101.102.103:7478": true,
		"https://hub.tailnet.ts.net/": true,
		"ftp://x":                     false,
		"100.101.102.103:7478":        false,
		"http://u:p@host:7478":        false,
		"http://host:7478/?token=abc": false,
	} {
		if _, err := CheckURL(in); (err == nil) != ok {
			t.Errorf("CheckURL(%q) err = %v", in, err)
		}
	}
}

func freeAddr(t *testing.T, network, host string) string {
	t.Helper()
	l, err := net.Listen(network, host+":0")
	if err != nil {
		t.Skipf("no %s loopback: %v", network, err)
	}
	a := l.Addr().String()
	l.Close()
	return a
}

// A Tailscale address that comes up after the hub started is added.
func TestServeAddsAnAddressThatAppearsLater(t *testing.T) {
	old := discoverEvery
	discoverEvery = 50 * time.Millisecond
	defer func() { discoverEvery = old }()
	s, err := NewServer(filepath.Join(t.TempDir(), "hub"))
	if err != nil {
		t.Fatal(err)
	}
	first, later := freeAddr(t, "tcp4", "127.0.0.1"), freeAddr(t, "tcp6", "[::1]")
	var up atomic.Bool
	added := make(chan string, 1)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- s.Serve(ctx, []string{first}, func() string {
			if up.Load() {
				return later
			}
			return ""
		}, func(a string) { added <- a })
	}()
	reach := func(addr string) error {
		c := NewClient(Config{URL: "http://" + addr, Token: s.Token(), Machine: "m", Instance: "i"})
		_, err := c.Machines(context.Background())
		return err
	}
	for i := 0; i < 50 && reach(first) != nil; i++ {
		time.Sleep(20 * time.Millisecond)
	}
	if err := reach(first); err != nil {
		t.Fatal(err)
	}
	if reach(later) == nil {
		t.Fatal("listening on the later address before it was up")
	}
	up.Store(true)
	select {
	case a := <-added:
		if a != later {
			t.Errorf("added %q", a)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the later address was never added")
	}
	if err := reach(later); err != nil {
		t.Errorf("later address: %v", err)
	}
	cancel()
	if err := <-done; err != nil {
		t.Errorf("Serve: %v", err)
	}
}
