package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Stinger911/iSync/internal/apiclient/real/appletest"
)

type run struct {
	code     int
	out, err string
}

func cli(t *testing.T, stdin string, args ...string) run {
	t.Helper()
	var out, errb bytes.Buffer
	code := Main(args, IO{In: strings.NewReader(stdin), Out: &out, Err: &errb})
	return run{code, out.String(), errb.String()}
}

func setupEnv(t *testing.T, opts appletest.Options) (*appletest.Server, string) {
	t.Helper()
	srv := appletest.New(opts)
	t.Cleanup(srv.Close)
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(tmp, "data"))
	t.Setenv("XDG_RUNTIME_DIR", filepath.Join(tmp, "run"))
	t.Setenv("ISYNC_MASTER_PASSPHRASE", "")
	t.Setenv("ISYNC_MASTER_PASSPHRASE_FILE", "")
	t.Setenv("ISYNC_DEV_APPLE_AUTH", srv.AuthRoot())
	t.Setenv("ISYNC_DEV_APPLE_SETUP", srv.SetupRoot())
	t.Setenv("ISYNC_DEV_APPLE_HOME", srv.HomeRoot())
	return srv, tmp
}

func TestEndToEndObsidianVault(t *testing.T) {
	srv, tmp := setupEnv(t, appletest.Options{AppleID: "me@example.com", Password: "pw", TwoFactorCode: "424242", AcceptedCodeAs409: true})
	mt := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	srv.PutFile("/Obsidian/Obsidian/Daily/2026-12-01.md", []byte("# today"), mt)
	srv.PutFile("/Obsidian/Obsidian/Ideas.md", []byte("ideas"), mt)
	srv.PutFile("/Obsidian/Obsidian/.obsidian/app.json", []byte("{}"), mt)

	// Interactive login: password, new master passphrase twice, 2FA code.
	r := cli(t, "pw\nsecret\nsecret\n424242\n", "login", "--apple-id", "me@example.com")
	if r.code != 0 {
		t.Fatalf("login: %d\n%s\n%s", r.code, r.out, r.err)
	}
	if !strings.Contains(r.out, "Logged in as me@example.com") {
		t.Fatalf("login output: %s", r.out)
	}
	t.Setenv("ISYNC_MASTER_PASSPHRASE", "secret")

	if r = cli(t, "", "ls", "/"); r.code != 0 || !strings.Contains(r.out, "Obsidian/") {
		t.Fatalf("ls: %d %s %s", r.code, r.out, r.err)
	}
	if r = cli(t, "", "ls", "/iCloud~md~obsidian/Obsidian"); r.code != 0 || !strings.Contains(r.out, "Ideas.md") {
		t.Fatalf("ls vault: %d %s %s", r.code, r.out, r.err)
	}

	vault := filepath.Join(tmp, "home", "Obsidian")
	if r = cli(t, "", "add", "obsidian", vault, "/iCloud~md~obsidian/Obsidian", "--include-hidden"); r.code != 0 {
		t.Fatalf("add: %d %s %s", r.code, r.out, r.err)
	}

	r = cli(t, "", "sync", "obsidian", "--dry-run")
	if r.code != 0 || !strings.Contains(r.out, "would download") || !strings.Contains(r.out, "nothing was changed") {
		t.Fatalf("dry run: %d\n%s\n%s", r.code, r.out, r.err)
	}
	if _, err := os.Stat(filepath.Join(vault, "Ideas.md")); !os.IsNotExist(err) {
		t.Fatal("dry run wrote files")
	}

	if r = cli(t, "", "sync"); r.code != 0 {
		t.Fatalf("sync: %d\n%s\n%s", r.code, r.out, r.err)
	}
	for rel, want := range map[string]string{"Daily/2026-12-01.md": "# today", "Ideas.md": "ideas", ".obsidian/app.json": "{}"} {
		b, err := os.ReadFile(filepath.Join(vault, rel))
		if err != nil || string(b) != want {
			t.Fatalf("%s = %q, %v", rel, b, err)
		}
	}

	// Edit locally, create a file, then sync up.
	newMt := mt.Add(time.Hour)
	if err := os.WriteFile(filepath.Join(vault, "Ideas.md"), []byte("ideas v2"), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(filepath.Join(vault, "Ideas.md"), newMt, newMt)
	if err := os.WriteFile(filepath.Join(vault, "Daily", "2026-12-02.md"), []byte("# tomorrow"), 0o644); err != nil {
		t.Fatal(err)
	}
	if r = cli(t, "", "sync", "obsidian"); r.code != 0 {
		t.Fatalf("sync up: %d\n%s\n%s", r.code, r.out, r.err)
	}
	if got, _ := srv.File("/Obsidian/Obsidian/Ideas.md"); string(got) != "ideas v2" {
		t.Fatalf("remote Ideas.md = %q", got)
	}
	if got := strings.Join(srv.Names("/Obsidian/Obsidian"), ","); got != ".obsidian,Daily,Ideas.md" {
		t.Fatalf("remote vault = %s (a duplicate means replace is broken)", got)
	}
	if got, _ := srv.File("/Obsidian/Obsidian/Daily/2026-12-02.md"); string(got) != "# tomorrow" {
		t.Fatalf("remote new file = %q", got)
	}

	// Nothing left to do; also after the web cookies expire.
	srv.ExpireWebCookies()
	r = cli(t, "", "sync", "obsidian", "--dry-run")
	if r.code != 0 || !strings.Contains(r.out, "nothing to do") {
		t.Fatalf("final dry run: %d\n%s\n%s", r.code, r.out, r.err)
	}

	if r = cli(t, "", "status"); r.code != 0 || !strings.Contains(r.out, "has not run yet") {
		t.Fatalf("status: %d %s %s", r.code, r.out, r.err)
	}
}

func TestLoginWrongPasswordAndWrongPassphrase(t *testing.T) {
	_, _ = setupEnv(t, appletest.Options{AppleID: "me@example.com", Password: "pw"})
	if r := cli(t, "nope\nsecret\nsecret\n", "login", "--apple-id", "me@example.com"); r.code == 0 || !strings.Contains(r.err, "rejected") {
		t.Fatalf("wrong password: %d %s %s", r.code, r.out, r.err)
	}
	if r := cli(t, "pw\nsecret\nsecret\n", "login", "me@example.com"); r.code != 0 {
		t.Fatalf("login: %d %s %s", r.code, r.out, r.err)
	}
	t.Setenv("ISYNC_MASTER_PASSPHRASE", "not-it")
	if r := cli(t, "", "ls"); r.code == 0 || !strings.Contains(r.err, "wrong master passphrase") {
		t.Fatalf("wrong passphrase: %d %s %s", r.code, r.out, r.err)
	}
}

func TestSyncReportsExpiredLogin(t *testing.T) {
	srv, tmp := setupEnv(t, appletest.Options{AppleID: "me@example.com", Password: "pw"})
	srv.PutFile("/Docs/a.txt", []byte("a"), time.Now())
	if r := cli(t, "pw\nsecret\nsecret\n", "login", "me@example.com"); r.code != 0 {
		t.Fatalf("login: %s", r.err)
	}
	t.Setenv("ISYNC_MASTER_PASSPHRASE", "secret")
	if r := cli(t, "", "add", "docs", filepath.Join(tmp, "docs"), "/Docs"); r.code != 0 {
		t.Fatalf("add: %s", r.err)
	}
	srv.RevokeSession()
	r := cli(t, "", "sync")
	if r.code == 0 || !strings.Contains(r.err, "isync login") {
		t.Fatalf("expired sync: %d %s %s", r.code, r.out, r.err)
	}
}
