package daemon

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Stinger911/iSync/internal/apiclient"
	"github.com/Stinger911/iSync/internal/apiclient/fake"
	"github.com/Stinger911/iSync/internal/auth"
	"github.com/Stinger911/iSync/internal/config"
	"github.com/Stinger911/iSync/internal/ipc"
)

type env struct {
	t       *testing.T
	ctx     context.Context
	client  *fake.Server
	session apiclient.Session
	local   string
	tmp     string
	status  *ipc.StatusStore
	d       *Daemon
	done    chan error
}

func start(t *testing.T, store func(env *env) *auth.Store) *env {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)
	e := &env{t: t, ctx: ctx, client: fake.NewServer(), tmp: t.TempDir(), done: make(chan error, 1)}
	e.client.AddAccount("test@example.com", "pass")
	var err error
	e.session, _, err = e.client.Authenticate(ctx, "test@example.com", "pass")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.client.Mkdir(ctx, e.session, "/iCloud/docs"); err != nil {
		t.Fatal(err)
	}
	e.local = filepath.Join(e.tmp, "local")
	_ = os.MkdirAll(e.local, 0o700)

	cfg := config.Default()
	cfg.Pairs = []config.Pair{{ID: "docs", LocalPath: e.local, ICloudPath: "/iCloud/docs", Enabled: true}}
	cfg.Daemon.PollIntervalBaseline = config.Duration(300 * time.Millisecond)
	cfg.Daemon.PollIntervalActive = config.Duration(200 * time.Millisecond)
	cfg.Daemon.PollIntervalIdle = config.Duration(500 * time.Millisecond)

	statusPath := filepath.Join(e.tmp, "status.json")
	e.status = ipc.NewStatusStore(statusPath)
	opts := Options{
		StatePath: filepath.Join(e.tmp, "state.db"), TrashPath: filepath.Join(e.tmp, "trash"), StatusPath: statusPath,
		Client: e.client, Debounce: 100 * time.Millisecond, Logf: t.Logf,
	}
	if store != nil {
		opts.Store = store(e)
	}
	e.d, err = New(cfg, e.session, opts)
	if err != nil {
		t.Fatal(err)
	}
	runCtx, stop := context.WithCancel(ctx)
	go func() { e.done <- e.d.Run(runCtx) }()
	t.Cleanup(func() {
		stop()
		select {
		case err := <-e.done:
			if err != nil {
				t.Errorf("Run returned %v on shutdown", err)
			}
		case <-time.After(10 * time.Second):
			t.Error("daemon did not stop")
		}
		_ = e.d.Close()
	})
	return e
}

func (e *env) waitFor(what string, cond func() bool) {
	e.t.Helper()
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); {
		if cond() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	st, _ := e.status.Read()
	e.t.Fatalf("timed out waiting for %s; status=%+v", what, st)
}

func (e *env) remote(rel string) string {
	rc, err := e.client.Fetch(e.ctx, e.session, "/iCloud/docs/"+rel)
	if err != nil {
		return ""
	}
	defer rc.Close()
	b, _ := io.ReadAll(rc)
	return string(b)
}

func TestDaemonSyncsBothDirections(t *testing.T) {
	e := start(t, nil)
	e.waitFor("initial pass", func() bool {
		st, _ := e.status.Read()
		return st.PairStatuses["docs"].OK && st.PID == os.Getpid()
	})

	if err := os.WriteFile(filepath.Join(e.local, "a.txt"), []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	e.waitFor("local file uploaded", func() bool { return e.remote("a.txt") == "hello" })

	if _, err := e.client.Upload(e.ctx, e.session, "/iCloud/docs/sub/b.txt", strings.NewReader("from icloud"), 11, time.Now()); err != nil {
		t.Fatal(err)
	}
	e.waitFor("remote file downloaded by polling", func() bool {
		b, err := os.ReadFile(filepath.Join(e.local, "sub/b.txt"))
		return err == nil && string(b) == "from icloud"
	})
}

func TestDaemonReportsExpiredLoginAndResumesAfterRelogin(t *testing.T) {
	credPath := ""
	var store *auth.Store
	e := start(t, func(e *env) *auth.Store {
		credPath = filepath.Join(e.tmp, "credentials.age")
		store = auth.NewStore(credPath, "test-pass")
		if err := store.Save("test@example.com", e.session); err != nil {
			t.Fatal(err)
		}
		return store
	})
	e.waitFor("initial pass", func() bool { st, _ := e.status.Read(); return st.PairStatuses["docs"].OK })

	e.client.ExpireSession(e.session)
	if err := os.WriteFile(filepath.Join(e.local, "c.txt"), []byte("c"), 0o600); err != nil {
		t.Fatal(err)
	}
	e.waitFor("unhealthy status asking for login", func() bool {
		st, _ := e.status.Read()
		return !st.Healthy && strings.Contains(st.Message, "isync login") && strings.Contains(st.PairStatuses["docs"].Error, "login")
	})

	// `isync login` writes a fresh session; the daemon must notice it.
	fresh, _, err := e.client.Authenticate(e.ctx, "test@example.com", "pass")
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond) // distinct mtime
	if err := store.Save("test@example.com", fresh); err != nil {
		t.Fatal(err)
	}
	e.session = fresh
	e.waitFor("upload after re-login", func() bool { return e.remote("c.txt") == "c" })
	e.waitFor("healthy again", func() bool { st, _ := e.status.Read(); return st.Healthy })
}
