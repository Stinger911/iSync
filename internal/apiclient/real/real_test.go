package real

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Stinger911/iSync/internal/apiclient"
	"github.com/Stinger911/iSync/internal/apiclient/real/appletest"
)

const (
	testID   = "User@Example.com"
	testPass = "correct horse battery staple"
)

func newPair(t *testing.T, opts appletest.Options, copts ...Option) (*appletest.Server, *Client) {
	t.Helper()
	if opts.AppleID == "" {
		opts.AppleID = strings.ToLower(testID)
	}
	if opts.Password == "" {
		opts.Password = testPass
	}
	srv := appletest.New(opts)
	t.Cleanup(srv.Close)
	all := append([]Option{WithEndpoints(srv.AuthRoot(), srv.SetupRoot(), srv.HomeRoot()), WithPCSWait(5, 10*time.Millisecond)}, copts...)
	return srv, New(all...)
}

func ctx(t *testing.T) context.Context {
	c, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	return c
}

func login(t *testing.T, c *Client, code string) apiclient.Session {
	t.Helper()
	s, ch, err := c.Authenticate(ctx(t), testID, testPass)
	if err != nil {
		t.Fatalf("Authenticate: %v", err)
	}
	if ch != nil {
		if s, err = ch.Submit(ctx(t), code); err != nil {
			t.Fatalf("Submit: %v", err)
		}
	}
	return s
}

func TestLoginWithoutTwoFactor(t *testing.T) {
	srv, c := newPair(t, appletest.Options{})
	s := login(t, c, "")
	st, err := decodeState(s.Raw)
	if err != nil {
		t.Fatal(err)
	}
	if st.AppleID != "user@example.com" || st.ServiceRoot != srv.URL+"/drivews" || st.DocumentRoot != srv.URL+"/docws" || st.SessionToken == "" {
		t.Fatalf("state = %+v", st)
	}
	if !st.hasCookie("X-APPLE-WEBAUTH-TOKEN") {
		t.Fatal("web auth cookie not persisted in the session")
	}
	want := []string{"GET /appleauth/auth/authorize/signin", "POST /appleauth/auth/federate", "POST /appleauth/auth/signin/init", "POST /appleauth/auth/signin/complete", "POST /setup/ws/1/accountLogin"}
	if got := srv.Log(); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("requests = %v\nwant %v", got, want)
	}
}

func TestLoginWrongPassword(t *testing.T) {
	_, c := newPair(t, appletest.Options{})
	_, _, err := c.Authenticate(ctx(t), testID, "wrong")
	if !errors.Is(err, apiclient.ErrInvalidCredentials) {
		t.Fatalf("err = %v, want ErrInvalidCredentials", err)
	}
}

func TestLoginTwoFactorPushCodeAcceptedWith409(t *testing.T) {
	srv, c := newPair(t, appletest.Options{TwoFactorCode: "123456", AcceptedCodeAs409: true})
	_, ch, err := c.Authenticate(ctx(t), testID, testPass)
	if err != nil || ch == nil {
		t.Fatalf("Authenticate: ch=%v err=%v", ch, err)
	}
	if srv.PushRequests != 1 {
		t.Errorf("push requests = %d, want 1 (iOS 26.4+ needs an explicit push)", srv.PushRequests)
	}
	if len(ch.Phones) != 1 || ch.Phones[0].ID != 2 {
		t.Errorf("phones = %+v", ch.Phones)
	}
	if _, err := ch.Submit(ctx(t), "000000"); !errors.Is(err, apiclient.ErrInvalidCredentials) {
		t.Fatalf("wrong code err = %v", err)
	}
	s, err := ch.Submit(ctx(t), "123456")
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	st, _ := decodeState(s.Raw)
	if st.TrustToken == "" {
		t.Fatal("trust token not captured from /2sv/trust")
	}
	if _, err := c.List(ctx(t), s, "/"); err != nil {
		t.Fatalf("List after 2FA: %v", err)
	}
}

func TestLoginTwoFactorBySMS(t *testing.T) {
	srv, c := newPair(t, appletest.Options{TwoFactorCode: "123456", SMSCode: "654321"})
	_, ch, err := c.Authenticate(ctx(t), testID, testPass)
	if err != nil || ch == nil {
		t.Fatalf("Authenticate: %v", err)
	}
	if err := ch.RequestSMS(ctx(t), ch.Phones[0].ID); err != nil {
		t.Fatal(err)
	}
	if srv.SMSRequests != 1 {
		t.Fatalf("sms requests = %d", srv.SMSRequests)
	}
	s, err := ch.SubmitSMS(ctx(t), ch.Phones[0].ID, "654321")
	if err != nil {
		t.Fatalf("SubmitSMS: %v", err)
	}
	if _, err := c.List(ctx(t), s, "/"); err != nil {
		t.Fatal(err)
	}
}

func TestAdvancedDataProtectionWaitsForApproval(t *testing.T) {
	var msgs []string
	_, c := newPair(t, appletest.Options{PCSRequired: true}, WithLogger(func(f string, a ...any) { msgs = append(msgs, f) }))
	s := login(t, c, "")
	st, _ := decodeState(s.Raw)
	if !st.PCSRequired || !st.hasCookie("X-APPLE-WEBAUTH-PCS-Documents") {
		t.Fatalf("PCS cookie missing: %+v", st.Cookies)
	}
	if len(msgs) == 0 {
		t.Error("user was not told to approve on a device")
	}
	if _, err := c.List(ctx(t), s, "/"); err != nil {
		t.Fatal(err)
	}
}

func names(items []apiclient.Item) string {
	var out []string
	for _, it := range items {
		out = append(out, it.Path)
	}
	return strings.Join(out, ",")
}

func TestAppLibraryPathsAndRoundTrip(t *testing.T) {
	srv, c := newPair(t, appletest.Options{})
	s := login(t, c, "")
	mt := time.Date(2026, 11, 2, 9, 30, 0, 0, time.UTC)
	srv.PutFile("/Obsidian/Vault/notes/a.md", []byte("hello"), mt)
	srv.PutFile("/Obsidian/Vault/b.md", []byte("bee"), mt)

	for _, root := range []string{"/Obsidian/Vault", "/iCloud~md~obsidian/Vault", "/iCloud~md~obsidian/Documents/Vault"} {
		items, err := c.Walk(ctx(t), s, root, nil)
		if err != nil {
			t.Fatalf("Walk(%s): %v", root, err)
		}
		want := root + "/b.md," + root + "/notes," + root + "/notes/a.md"
		if got := names(items); got != want {
			t.Fatalf("Walk(%s) = %s\nwant %s", root, got, want)
		}
	}

	root := "/iCloud~md~obsidian/Vault"
	rc, err := c.Fetch(ctx(t), s, root+"/notes/a.md")
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(rc)
	rc.Close()
	if string(data) != "hello" {
		t.Fatalf("Fetch = %q", data)
	}

	// New file in a new nested folder, inside the app-library zone.
	mt2 := mt.Add(time.Hour)
	item, err := c.Upload(ctx(t), s, root+"/new/deep/c.md", strings.NewReader("sea"), 3, mt2)
	if err != nil {
		t.Fatalf("Upload: %v", err)
	}
	if !item.ModifiedTime.Equal(mt2) || item.ETag == "" {
		t.Fatalf("uploaded item = %+v", item)
	}
	if got, _ := srv.File("/Obsidian/Vault/new/deep/c.md"); string(got) != "sea" {
		t.Fatalf("server content = %q", got)
	}

	// Replace: must not leave an Apple-style "b 2.md" duplicate.
	if _, err := c.Upload(ctx(t), s, root+"/b.md", strings.NewReader("bee v2"), 6, mt2); err != nil {
		t.Fatalf("replace Upload: %v", err)
	}
	if got := strings.Join(srv.Names("/Obsidian/Vault"), ","); got != "b.md,new,notes" {
		t.Fatalf("folder after replace = %s", got)
	}
	if got, _ := srv.File("/Obsidian/Vault/b.md"); string(got) != "bee v2" {
		t.Fatalf("replaced content = %q", got)
	}
	if !srv.Mtime("/Obsidian/Vault/b.md").Equal(mt2) {
		t.Fatalf("mtime not preserved: %v", srv.Mtime("/Obsidian/Vault/b.md"))
	}

	if err := c.Mkdir(ctx(t), s, root+"/empty/inner"); err != nil {
		t.Fatal(err)
	}
	if err := c.Mkdir(ctx(t), s, root+"/empty/inner"); err != nil {
		t.Fatalf("Mkdir of existing folder: %v", err)
	}
	if err := c.Delete(ctx(t), s, root+"/notes"); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(srv.Names("/Obsidian/Vault"), ","); got != "b.md,empty,new" {
		t.Fatalf("folder after delete = %s", got)
	}
	if _, err := c.List(ctx(t), s, root+"/notes"); !errors.Is(err, apiclient.ErrNotFound) {
		t.Fatalf("List deleted folder err = %v", err)
	}
	if _, err := c.List(ctx(t), s, "/No/Such"); !errors.Is(err, apiclient.ErrNotFound) {
		t.Fatalf("List missing err = %v", err)
	}
}

func TestWalkStopsOnFolderLoop(t *testing.T) {
	srv, c := newPair(t, appletest.Options{})
	s := login(t, c, "")
	mt := time.Now()
	srv.PutFile("/Obsidian/Vault/a/x.md", []byte("x"), mt)
	srv.PutFile("/Obsidian/Vault/a/b/y.md", []byte("y"), mt)
	srv.LinkFolder("/Obsidian/Vault/a", "/Obsidian/Vault/a/b") // a/b contains a again

	done := make(chan struct{})
	var items []apiclient.Item
	var err error
	go func() { items, err = c.Walk(ctx(t), s, "/Obsidian/Vault", nil); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Walk did not terminate on a folder loop")
	}
	if err != nil {
		t.Fatal(err)
	}
	want := "/Obsidian/Vault/a,/Obsidian/Vault/a/b,/Obsidian/Vault/a/x.md,/Obsidian/Vault/a/b/y.md"
	if got := names(items); got != want {
		t.Fatalf("Walk = %s\nwant %s", got, want)
	}
}

func TestWalkSkipsExcludedFolders(t *testing.T) {
	srv, c := newPair(t, appletest.Options{})
	s := login(t, c, "")
	mt := time.Now()
	srv.PutFile("/Obsidian/Vault/keep/x.md", []byte("x"), mt)
	srv.PutFile("/Obsidian/Vault/Archive/deep/y.md", []byte("y"), mt)
	var asked []string
	items, err := c.Walk(ctx(t), s, "/Obsidian/Vault", func(rel string) bool {
		asked = append(asked, rel)
		return rel == "Archive"
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := names(items); got != "/Obsidian/Vault/keep,/Obsidian/Vault/keep/x.md" {
		t.Fatalf("Walk = %s", got)
	}
	for _, rel := range asked {
		if strings.HasPrefix(rel, "Archive/") {
			t.Fatalf("Walk descended into the skipped folder (asked about %s)", rel)
		}
	}
}

func TestEmptyFileRoundTrip(t *testing.T) {
	srv, c := newPair(t, appletest.Options{})
	s := login(t, c, "")
	if _, err := c.Upload(ctx(t), s, "/Docs/empty.txt", strings.NewReader(""), 0, time.Now()); err != nil {
		t.Fatal(err)
	}
	if got, ok := srv.File("/Docs/empty.txt"); !ok || len(got) != 0 {
		t.Fatalf("empty file = %q %v", got, ok)
	}
	rc, err := c.Fetch(ctx(t), s, "/Docs/empty.txt")
	if err != nil {
		t.Fatal(err)
	}
	rc.Close()
}

func TestExpiredCookiesAreRefreshedAndPersisted(t *testing.T) {
	var mu sync.Mutex
	var saved []apiclient.Session
	hook := WithSessionHook(func(s apiclient.Session) { mu.Lock(); saved = append(saved, s); mu.Unlock() })
	srv, c := newPair(t, appletest.Options{TwoFactorCode: "111111"}, hook)
	s := login(t, c, "111111")
	srv.PutFile("/Docs/x.txt", []byte("x"), time.Now())

	srv.ExpireWebCookies()
	mu.Lock()
	saved = nil
	mu.Unlock()
	if _, err := c.List(ctx(t), s, "/Docs"); err != nil {
		t.Fatalf("List after cookie expiry: %v", err)
	}
	mu.Lock()
	n := len(saved)
	var latest apiclient.Session
	if n > 0 {
		latest = saved[n-1]
	}
	mu.Unlock()
	if n == 0 {
		t.Fatal("refreshed session was not handed to the hook")
	}

	// A new process with the persisted session works without logging in
	// (trust token avoids a second 2FA prompt).
	_, c2 := func() (*appletest.Server, *Client) {
		return srv, New(WithEndpoints(srv.AuthRoot(), srv.SetupRoot(), srv.HomeRoot()))
	}()
	if _, err := c2.List(ctx(t), latest, "/Docs"); err != nil {
		t.Fatalf("List with persisted session: %v", err)
	}
	srv.ExpireWebCookies()
	refreshed, err := c2.Refresh(ctx(t), latest)
	if err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if _, err := c2.List(ctx(t), refreshed, "/Docs"); err != nil {
		t.Fatal(err)
	}
}

func TestRevokedSessionReportsExpired(t *testing.T) {
	srv, c := newPair(t, appletest.Options{})
	s := login(t, c, "")
	srv.RevokeSession()
	_, err := c.List(ctx(t), s, "/")
	if !errors.Is(err, apiclient.ErrSessionExpired) {
		t.Fatalf("err = %v, want ErrSessionExpired", err)
	}
	if _, err := c.Refresh(ctx(t), s); !errors.Is(err, apiclient.ErrSessionExpired) {
		t.Fatalf("Refresh err = %v, want ErrSessionExpired", err)
	}
}

func TestImportedSessionFormatStillLoads(t *testing.T) {
	raw, _ := json.Marshal(map[string]any{
		"apple_id": "user@example.com", "session_token": "tok",
		"cookies": map[string]string{"X-APPLE-WEBAUTH-TOKEN": `"v=2:t=abc"`},
	})
	st, err := decodeState(raw)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Cookies) != 1 || st.Cookies[0].Value != "v=2:t=abc" || st.ClientID == "" {
		t.Fatalf("state = %+v", st)
	}
}

func TestCookieMerge(t *testing.T) {
	st := &state{Cookies: []cookie{{Name: "A", Value: "1"}, {Name: "B", Value: "2", Domain: "icloud.com"}}}
	now := time.Now()
	if h := st.cookieHeader("p31-drivews.icloud.com", now); h != "A=1; B=2" {
		t.Fatalf("header = %q", h)
	}
	if h := st.cookieHeader("idmsa.apple.com", now); h != "A=1" {
		t.Fatalf("idmsa header = %q", h)
	}
}
