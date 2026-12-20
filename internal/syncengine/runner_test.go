package syncengine

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/Stinger911/iSync/internal/apiclient"
	"github.com/Stinger911/iSync/internal/apiclient/fake"
	"github.com/Stinger911/iSync/internal/exclude"
	"github.com/Stinger911/iSync/internal/stateindex"
	"github.com/Stinger911/iSync/internal/trash"
)

const remoteRoot = "/iCloud/docs"

type harness struct {
	t        *testing.T
	ctx      context.Context
	client   *fake.Server
	session  apiclient.Session
	state    *stateindex.Store
	trashDir string
	local    string
	opts     []Option
}

func newHarness(t *testing.T, opts ...Option) *harness {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	client := fake.NewServer()
	client.AddAccount("test@example.com", "pass")
	session, _, err := client.Authenticate(ctx, "test@example.com", "pass")
	if err != nil {
		t.Fatalf("authenticate: %v", err)
	}
	if err := client.Mkdir(ctx, session, remoteRoot); err != nil {
		t.Fatalf("mkdir remote root: %v", err)
	}
	tmp := t.TempDir()
	st, err := stateindex.Open(filepath.Join(tmp, "state.db"))
	if err != nil {
		t.Fatalf("open state: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	local := filepath.Join(tmp, "local")
	if err := os.MkdirAll(local, 0o755); err != nil {
		t.Fatal(err)
	}
	return &harness{t: t, ctx: ctx, client: client, session: session, state: st, trashDir: filepath.Join(tmp, "trash"), local: local, opts: opts}
}

func (h *harness) sync(extra ...Option) Report {
	h.t.Helper()
	rep, err := h.syncErr(extra...)
	if err != nil {
		h.t.Fatalf("SyncPair: %v", err)
	}
	if len(rep.Errors) > 0 {
		h.t.Fatalf("SyncPair path errors: %v", rep.Errors)
	}
	return rep
}

func (h *harness) syncErr(extra ...Option) (Report, error) {
	r := NewRunner(h.client, h.state, trash.New(h.trashDir, 0), 0, append(append([]Option{}, h.opts...), extra...)...)
	return r.SyncPair(h.ctx, "docs", h.local, remoteRoot, h.session)
}

func (h *harness) writeLocal(rel, content string, mtime time.Time) {
	h.t.Helper()
	p := filepath.Join(h.local, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		h.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		h.t.Fatal(err)
	}
	if !mtime.IsZero() {
		if err := os.Chtimes(p, mtime, mtime); err != nil {
			h.t.Fatal(err)
		}
	}
}

func (h *harness) readLocal(rel string) (string, bool) {
	b, err := os.ReadFile(filepath.Join(h.local, filepath.FromSlash(rel)))
	if err != nil {
		return "", false
	}
	return string(b), true
}

func (h *harness) writeRemote(rel, content string, mtime time.Time) {
	h.t.Helper()
	if _, err := h.client.Upload(h.ctx, h.session, remoteRoot+"/"+rel, strings.NewReader(content), int64(len(content)), mtime); err != nil {
		h.t.Fatalf("remote upload: %v", err)
	}
}

func (h *harness) readRemote(rel string) (string, bool) {
	rc, err := h.client.Fetch(h.ctx, h.session, remoteRoot+"/"+rel)
	if err != nil {
		return "", false
	}
	defer rc.Close()
	b, _ := io.ReadAll(rc)
	return string(b), true
}

func (h *harness) trashFiles() []string {
	var out []string
	_ = filepath.Walk(h.trashDir, func(p string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			b, _ := os.ReadFile(p)
			out = append(out, filepath.Base(p)+"="+string(b))
		}
		return nil
	})
	sort.Strings(out)
	return out
}

// assertQuiet runs another pass and requires it to do nothing at all.
func (h *harness) assertQuiet() {
	h.t.Helper()
	h.client.ResetOps()
	rep := h.sync()
	ops := h.client.Ops()
	if rep.Changes() != 0 || ops.Uploads+ops.Fetches+ops.Deletes+ops.Mkdirs != 0 {
		h.t.Fatalf("second pass not idempotent: report=%s planned=%v ops=%+v", rep, rep.Planned, ops)
	}
}

var (
	base = time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	tA   = base.Add(time.Hour)
	tB   = base.Add(2 * time.Hour)
)

func TestRunnerFirstSyncDownloadsNestedTreeAndIsIdempotent(t *testing.T) {
	h := newHarness(t)
	h.writeRemote("a.md", "alpha", base)
	h.writeRemote("notes/b.md", "bravo", base)
	h.writeRemote("notes/deep/c.md", "charlie", base)
	if err := h.client.Mkdir(h.ctx, h.session, remoteRoot+"/empty"); err != nil {
		t.Fatal(err)
	}

	rep := h.sync()
	if rep.Downloaded != 3 {
		t.Fatalf("downloaded = %d, want 3 (%s)", rep.Downloaded, rep)
	}
	for rel, want := range map[string]string{"a.md": "alpha", "notes/b.md": "bravo", "notes/deep/c.md": "charlie"} {
		if got, _ := h.readLocal(rel); got != want {
			t.Errorf("%s = %q, want %q", rel, got, want)
		}
	}
	fi, err := os.Stat(filepath.Join(h.local, "notes/deep/c.md"))
	if err != nil || !fi.ModTime().Equal(base) {
		t.Errorf("downloaded mtime = %v, want %v (err %v)", fi.ModTime(), base, err)
	}
	if fi, err := os.Stat(filepath.Join(h.local, "empty")); err != nil || !fi.IsDir() {
		t.Errorf("empty remote folder not created locally: %v", err)
	}
	h.assertQuiet()
}

func TestRunnerFirstSyncUploadsNestedTreeAndIsIdempotent(t *testing.T) {
	h := newHarness(t)
	h.writeLocal("x.txt", "x-ray", base)
	h.writeLocal("dir/y.txt", "yankee", base)
	if err := os.MkdirAll(filepath.Join(h.local, "dir/empty"), 0o755); err != nil {
		t.Fatal(err)
	}

	rep := h.sync()
	if rep.Uploaded != 2 || rep.DirsCreated == 0 {
		t.Fatalf("report = %s", rep)
	}
	if got, _ := h.readRemote("dir/y.txt"); got != "yankee" {
		t.Errorf("remote dir/y.txt = %q", got)
	}
	items, err := h.client.List(h.ctx, h.session, remoteRoot+"/dir")
	if err != nil {
		t.Fatal(err)
	}
	foundEmpty := false
	for _, it := range items {
		if it.Path == remoteRoot+"/dir/empty" && it.IsDir {
			foundEmpty = true
		}
	}
	if !foundEmpty {
		t.Errorf("empty local folder not created remotely: %+v", items)
	}
	h.assertQuiet()
}

func TestRunnerPropagatesEditsBothWays(t *testing.T) {
	h := newHarness(t)
	h.writeLocal("l.txt", "v1", base)
	h.writeRemote("r.txt", "v1", base)
	h.sync()

	h.writeLocal("l.txt", "v2-local", tA)
	h.writeRemote("r.txt", "v2-remote", tA)
	rep := h.sync()
	if rep.Uploaded != 1 || rep.Downloaded != 1 || rep.Conflicts != 0 {
		t.Fatalf("report = %s", rep)
	}
	if got, _ := h.readRemote("l.txt"); got != "v2-local" {
		t.Errorf("remote l.txt = %q", got)
	}
	if got, _ := h.readLocal("r.txt"); got != "v2-remote" {
		t.Errorf("local r.txt = %q", got)
	}
	h.assertQuiet()
}

func TestRunnerTouchWithoutChangeIsNotUploaded(t *testing.T) {
	h := newHarness(t)
	h.writeLocal("t.txt", "same", base)
	h.sync()
	if err := os.Chtimes(filepath.Join(h.local, "t.txt"), tA, tA); err != nil {
		t.Fatal(err)
	}
	h.client.ResetOps()
	rep := h.sync()
	if rep.Uploaded != 0 || rep.Recorded != 1 || h.client.Ops().Uploads != 0 {
		t.Fatalf("touch caused transfer: %s ops=%+v", rep, h.client.Ops())
	}
	h.assertQuiet()
}

// conflictCopy is the name a conflict copy of rel gets for a version from side
// modified at t (see Runner.conflictName).
func conflictCopy(stem, ext, side string, t time.Time) string {
	return stem + " (conflict, " + side + ", " + t.Local().Format("2006-01-02 15-04") + ")" + ext
}

func TestRunnerConflictRemoteWinsKeepsLocalAsConflictCopy(t *testing.T) {
	h := newHarness(t, WithDeviceName("box"))
	h.writeLocal("n/c.txt", "base", base)
	h.sync()
	h.writeLocal("n/c.txt", "local edit", tA)
	h.writeRemote("n/c.txt", "remote edit", tB)
	rep := h.sync()
	if rep.Conflicts != 1 || rep.Downloaded != 1 || rep.Uploaded != 1 {
		t.Fatalf("report = %s", rep)
	}
	copyRel := "n/" + conflictCopy("c", ".txt", "box", tA)
	for _, side := range []struct {
		name string
		read func(string) (string, bool)
	}{{"local", h.readLocal}, {"iCloud", h.readRemote}} {
		if got, _ := side.read("n/c.txt"); got != "remote edit" {
			t.Errorf("%s c.txt = %q, want the newer iCloud edit", side.name, got)
		}
		if got, ok := side.read(copyRel); !ok || got != "local edit" {
			t.Errorf("%s %s = %q (exists %v), want the older local edit", side.name, copyRel, got, ok)
		}
	}
	fi, err := os.Stat(filepath.Join(h.local, filepath.FromSlash(copyRel)))
	if err != nil || !fi.ModTime().Equal(tA) {
		t.Errorf("conflict copy mtime = %v, want the local edit's %v (err %v)", fi.ModTime(), tA, err)
	}
	if tr := h.trashFiles(); len(tr) != 0 {
		t.Errorf("trash = %v, want empty: the losing version is a conflict copy now", tr)
	}
	h.assertQuiet()
}

func TestRunnerConflictLocalWinsKeepsICloudVersionAsConflictCopy(t *testing.T) {
	h := newHarness(t, WithDeviceName("box"))
	h.writeLocal("c.txt", "base", base)
	h.sync()
	h.writeRemote("c.txt", "remote edit", tA)
	h.writeLocal("c.txt", "local edit", tB)
	rep := h.sync()
	if rep.Conflicts != 1 || rep.Uploaded != 2 {
		t.Fatalf("report = %s (want the local version and the conflict copy uploaded)", rep)
	}
	copyRel := conflictCopy("c", ".txt", "iCloud", tA)
	for _, side := range []struct {
		name string
		read func(string) (string, bool)
	}{{"local", h.readLocal}, {"iCloud", h.readRemote}} {
		if got, _ := side.read("c.txt"); got != "local edit" {
			t.Errorf("%s c.txt = %q, want the newer local edit", side.name, got)
		}
		if got, ok := side.read(copyRel); !ok || got != "remote edit" {
			t.Errorf("%s %s = %q (exists %v), want the older iCloud edit", side.name, copyRel, got, ok)
		}
	}
	if tr := h.trashFiles(); len(tr) != 0 {
		t.Errorf("trash = %v, want empty", tr)
	}
	h.assertQuiet()
}

func TestRunnerSameEditOnBothSidesMakesNoConflictCopy(t *testing.T) {
	for _, tc := range []struct {
		name            string
		localT, remoteT time.Time
	}{{"remote newer", tA, tB}, {"local newer", tB, tA}} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, WithDeviceName("box"))
			h.writeLocal("s.md", "base", base)
			h.sync()
			h.writeLocal("s.md", "same edit", tc.localT)
			h.writeRemote("s.md", "same edit", tc.remoteT)
			rep := h.sync()
			if rep.Conflicts != 0 {
				t.Fatalf("report = %s, want no conflict for identical content", rep)
			}
			entries, _ := os.ReadDir(h.local)
			if len(entries) != 1 {
				t.Errorf("local files = %v, want only s.md", entries)
			}
			if got, _ := h.readRemote("s.md"); got != "same edit" {
				t.Errorf("remote = %q", got)
			}
			h.assertQuiet()
		})
	}
}

func TestRunnerConflictCopyNamesNeverCollide(t *testing.T) {
	h := newHarness(t, WithDeviceName("box"))
	h.writeLocal(".gitignore", "base", base)
	h.writeLocal("c.txt", "base", base)
	h.sync()
	// A file already holds the first candidate name, on the iCloud side only.
	taken := conflictCopy("c", ".txt", "box", tA)
	h.writeRemote(taken, "unrelated", base)
	h.writeLocal("c.txt", "local edit", tA)
	h.writeRemote("c.txt", "remote edit", tB)
	h.writeLocal(".gitignore", "local ignore", tA)
	h.writeRemote(".gitignore", "remote ignore", tB)
	r, err := h.syncErr(WithIncludeHidden(true))
	if err != nil || len(r.Errors) > 0 {
		t.Fatalf("sync: %v %v", err, r.Errors)
	}
	if got, _ := h.readRemote(taken); got != "unrelated" {
		t.Errorf("existing %s was overwritten: %q", taken, got)
	}
	second := strings.TrimSuffix(taken, ").txt") + ", 2).txt"
	if got, _ := h.readLocal(second); got != "local edit" {
		t.Errorf("%s = %q, want the local edit", second, got)
	}
	dot := ".gitignore (conflict, box, " + tA.Local().Format("2006-01-02 15-04") + ")"
	if got, _ := h.readRemote(dot); got != "local ignore" {
		t.Errorf("%s = %q, want the local .gitignore", dot, got)
	}
}

func TestRunnerDeletesPropagateAndLandInTrash(t *testing.T) {
	h := newHarness(t)
	for _, n := range []string{"keep1", "keep2", "keep3", "gone-local", "gone-remote"} {
		h.writeLocal("d/"+n+".txt", n, base)
	}
	h.sync()

	if err := os.Remove(filepath.Join(h.local, "d/gone-local.txt")); err != nil {
		t.Fatal(err)
	}
	if err := h.client.Delete(h.ctx, h.session, remoteRoot+"/d/gone-remote.txt"); err != nil {
		t.Fatal(err)
	}
	rep := h.sync()
	if rep.DeletedLocal != 1 || rep.DeletedRemote != 1 {
		t.Fatalf("report = %s", rep)
	}
	if _, ok := h.readRemote("d/gone-local.txt"); ok {
		t.Error("local delete not propagated to iCloud")
	}
	if _, ok := h.readLocal("d/gone-remote.txt"); ok {
		t.Error("iCloud delete not propagated locally")
	}
	if tr := h.trashFiles(); len(tr) != 1 || tr[0] != "gone-remote.txt=gone-remote" {
		t.Errorf("trash = %v", tr)
	}
	h.assertQuiet()
}

func TestRunnerRemovesFoldersDeletedOnOneSide(t *testing.T) {
	h := newHarness(t)
	h.writeLocal("keep.txt", "k", base)
	h.writeLocal("keep2.txt", "k", base)
	h.writeLocal("keep3.txt", "k", base)
	h.writeLocal("old/one.txt", "1", base)
	h.writeRemote("rold/two.txt", "2", base)
	h.sync()

	if err := os.RemoveAll(filepath.Join(h.local, "old")); err != nil {
		t.Fatal(err)
	}
	if err := h.client.Delete(h.ctx, h.session, remoteRoot+"/rold"); err != nil {
		t.Fatal(err)
	}
	rep := h.sync()
	if rep.DirsRemoved != 2 {
		t.Fatalf("dirs removed = %d, report=%s planned=%v", rep.DirsRemoved, rep, rep.Planned)
	}
	if _, err := h.client.List(h.ctx, h.session, remoteRoot+"/old"); !errors.Is(err, apiclient.ErrNotFound) {
		t.Errorf("remote folder old still exists (err=%v)", err)
	}
	if _, err := os.Stat(filepath.Join(h.local, "rold")); !os.IsNotExist(err) {
		t.Errorf("local folder rold still exists (err=%v)", err)
	}
	h.assertQuiet()
}

func TestRunnerRefusesMassDelete(t *testing.T) {
	h := newHarness(t)
	for i := 0; i < 12; i++ {
		h.writeLocal("m/"+string(rune('a'+i))+".txt", "x", base)
	}
	h.sync()
	if err := os.RemoveAll(filepath.Join(h.local, "m")); err != nil {
		t.Fatal(err)
	}
	h.client.ResetOps()
	_, err := h.syncErr()
	if !errors.Is(err, ErrMassDelete) {
		t.Fatalf("err = %v, want ErrMassDelete", err)
	}
	if h.client.Ops().Deletes != 0 {
		t.Fatal("deleted despite the guard")
	}
	rep, err := h.syncErr(WithAllowMassDelete(true))
	if err != nil || rep.DeletedRemote != 12 {
		t.Fatalf("with override: err=%v report=%s", err, rep)
	}
}

func TestRunnerMissingLocalRootIsAnErrorNotADelete(t *testing.T) {
	h := newHarness(t)
	h.writeLocal("a.txt", "a", base)
	h.sync()
	if err := os.RemoveAll(h.local); err != nil {
		t.Fatal(err)
	}
	h.client.ResetOps()
	if _, err := h.syncErr(); err == nil {
		t.Fatal("expected an error for a missing local root")
	}
	if h.client.Ops().Deletes != 0 {
		t.Fatal("remote files deleted because the local root vanished")
	}
}

func TestRunnerMissingRemoteRootIsAnError(t *testing.T) {
	h := newHarness(t)
	r := NewRunner(h.client, h.state, trash.New(h.trashDir, 0), 0)
	_, err := r.SyncPair(h.ctx, "docs", h.local, "/does/not/exist", h.session)
	if !errors.Is(err, apiclient.ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
}

func TestRunnerDryRunChangesNothing(t *testing.T) {
	h := newHarness(t)
	h.writeLocal("up.txt", "u", base)
	h.writeRemote("down.txt", "d", base)
	h.client.ResetOps()
	rep, err := h.syncErr(WithDryRun(true))
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Planned) != 2 || rep.Changes() != 0 {
		t.Fatalf("planned=%v report=%s", rep.Planned, rep)
	}
	if ops := h.client.Ops(); ops.Uploads+ops.Fetches+ops.Deletes+ops.Mkdirs != 0 {
		t.Fatalf("dry run touched the server: %+v", ops)
	}
	if _, ok := h.readLocal("down.txt"); ok {
		t.Fatal("dry run wrote a local file")
	}
	n := 0
	_ = h.state.ForEach("docs", func(string, stateindex.Record) error { n++; return nil })
	if n != 0 {
		t.Fatalf("dry run wrote %d state records", n)
	}
}

func TestRunnerSkipsOversizedFiles(t *testing.T) {
	h := newHarness(t)
	h.writeLocal("big.bin", strings.Repeat("x", 100), base)
	h.writeLocal("small.bin", "x", base)
	r := NewRunner(h.client, h.state, trash.New(h.trashDir, 0), 10)
	rep, err := r.SyncPair(h.ctx, "docs", h.local, remoteRoot, h.session)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Uploaded != 1 || len(rep.Skipped) != 1 || !strings.HasPrefix(rep.Skipped[0], "big.bin") {
		t.Fatalf("report = %s skipped=%v", rep, rep.Skipped)
	}
	if _, ok := h.readRemote("big.bin"); ok {
		t.Fatal("oversized file uploaded")
	}
}

func TestRunnerHiddenFilesAreOptIn(t *testing.T) {
	h := newHarness(t)
	h.writeLocal(".obsidian/app.json", "{}", base)
	h.writeLocal("note.md", "n", base)
	h.sync()
	if _, ok := h.readRemote(".obsidian/app.json"); ok {
		t.Fatal("hidden file synced without include_hidden")
	}
	h.sync(WithIncludeHidden(true))
	if got, _ := h.readRemote(".obsidian/app.json"); got != "{}" {
		t.Fatalf("hidden file not synced with include_hidden: %q", got)
	}
}

func mustExclude(t *testing.T, patterns ...string) *exclude.Matcher {
	t.Helper()
	m, err := exclude.New(patterns)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestRunnerExcludedPathsAreLeftAloneOnBothSides(t *testing.T) {
	h := newHarness(t, WithExclude(mustExclude(t, "Archive", "/Big", "*.tmp")))
	h.writeLocal("Archive/old.md", "old", base)
	h.writeLocal("notes/a.md", "a", base)
	h.writeLocal("notes/cache/x.tmp", "tmp", base)
	h.writeRemote("Archive/remote-only.md", "r", base)
	h.writeRemote("Big/huge.bin", "huge", base)
	h.writeRemote("notes/r.md", "r", base)
	h.writeRemote("notes/Big/kept.md", "k", base) // "/Big" is anchored

	rep := h.sync()
	if rep.Uploaded != 1 || rep.Downloaded != 2 {
		t.Fatalf("report = %s, planned %v", rep, rep.Planned)
	}
	if _, ok := h.readRemote("Archive/old.md"); ok {
		t.Error("excluded local file was uploaded")
	}
	if _, ok := h.readRemote("notes/cache/x.tmp"); ok {
		t.Error("excluded *.tmp was uploaded")
	}
	for _, rel := range []string{"Archive/remote-only.md", "Big/huge.bin"} {
		if _, ok := h.readLocal(rel); ok {
			t.Errorf("excluded remote file %s was downloaded", rel)
		}
	}
	if got, _ := h.readLocal("notes/Big/kept.md"); got != "k" {
		t.Error("anchored /Big also excluded notes/Big")
	}
	if got, _ := h.readRemote("Archive/remote-only.md"); got != "r" {
		t.Error("excluded remote file was touched")
	}
	h.assertQuiet()
}

func TestRunnerExcludingSyncedFolderDeletesNothing(t *testing.T) {
	h := newHarness(t)
	h.writeLocal("Archive/a.md", "a", base)
	h.writeLocal("Archive/b.md", "b", base)
	h.writeLocal("Archive/c.md", "c", base)
	h.writeLocal("keep.md", "k", base)
	h.sync()

	// Free local space: exclude the folder, then remove the local copy.
	if err := os.RemoveAll(filepath.Join(h.local, "Archive")); err != nil {
		t.Fatal(err)
	}
	h.opts = []Option{WithExclude(mustExclude(t, "Archive"))}
	rep := h.sync()
	if rep.Changes() != 0 {
		t.Fatalf("excluded folder caused changes: %s %v", rep, rep.Planned)
	}
	for _, rel := range []string{"Archive/a.md", "Archive/b.md", "Archive/c.md"} {
		if _, ok := h.readRemote(rel); !ok {
			t.Fatalf("%s deleted in iCloud although excluded", rel)
		}
	}
	h.assertQuiet()
}

func TestRunnerContinuesPastPerFileErrors(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read 0000 files")
	}
	h := newHarness(t)
	h.writeLocal("ok.txt", "fine", base)
	h.writeLocal("locked.txt", "nope", base)
	if err := os.Chmod(filepath.Join(h.local, "locked.txt"), 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(h.local, "locked.txt"), 0o644) })
	rep, err := h.syncErr()
	if err != nil {
		t.Fatal(err)
	}
	if rep.Uploaded != 1 || len(rep.Errors) != 1 || rep.Errors[0].Path != "locked.txt" {
		t.Fatalf("report = %s errors=%v", rep, rep.Errors)
	}
}

func TestRunnerFailedReplaceDoesNotTurnIntoALocalDelete(t *testing.T) {
	h := newHarness(t)
	h.writeLocal("f.txt", "v1", base)
	h.sync()
	// Worst case of a replace: the old iCloud copy is already gone
	// (Recently Deleted) and the new one was never committed.
	if err := h.client.Delete(h.ctx, h.session, remoteRoot+"/f.txt"); err != nil {
		t.Fatal(err)
	}
	h.writeLocal("f.txt", "v2", tA)
	// Fail only the upload: the walk is the first request of the pass.
	h.client.FailRequestsAfter(1, 1)
	rep, err := h.syncErr()
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Errors) != 1 {
		t.Fatalf("expected one failed upload, got %s %v", rep, rep.Errors)
	}
	h.sync()
	if got, ok := h.readLocal("f.txt"); !ok || got != "v2" {
		t.Fatalf("local file lost after failed upload: %q %v", got, ok)
	}
	if got, _ := h.readRemote("f.txt"); got != "v2" {
		t.Fatalf("remote = %q, want v2", got)
	}
}

func TestRunnerUploadsZeroByteFiles(t *testing.T) {
	h := newHarness(t)
	h.writeLocal("empty.txt", "", base)
	h.sync()
	if got, ok := h.readRemote("empty.txt"); !ok || got != "" {
		t.Fatalf("remote empty.txt = %q %v", got, ok)
	}
	h.assertQuiet()
}

func TestRunnerFirstSyncAdoptsIdenticalFiles(t *testing.T) {
	h := newHarness(t)
	h.writeLocal("same.txt", "12345", base)
	h.writeRemote("same.txt", "12345", base)
	h.client.ResetOps()
	rep := h.sync()
	if rep.Recorded != 1 || h.client.Ops().Uploads+h.client.Ops().Fetches != 0 {
		t.Fatalf("identical file transferred: %s ops=%+v", rep, h.client.Ops())
	}
	h.assertQuiet()
}

func TestRunnerTypeMismatchIsReportedNotApplied(t *testing.T) {
	h := newHarness(t)
	h.writeLocal("x", "file", base)
	h.writeRemote("x/inner.txt", "dir", base)
	rep, err := h.syncErr()
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Errors) == 0 || rep.Errors[0].Path != "x" {
		t.Fatalf("errors = %v", rep.Errors)
	}
	if got, _ := h.readLocal("x"); got != "file" {
		t.Fatalf("local x clobbered: %q", got)
	}
}
