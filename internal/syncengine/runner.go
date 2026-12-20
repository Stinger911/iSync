package syncengine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/Stinger911/iSync/internal/apiclient"
	"github.com/Stinger911/iSync/internal/exclude"
	"github.com/Stinger911/iSync/internal/stateindex"
)

// Client is the remote API surface the runner needs.
type Client interface {
	List(ctx context.Context, session apiclient.Session, path string) ([]apiclient.Item, error)
	Fetch(ctx context.Context, session apiclient.Session, path string) (io.ReadCloser, error)
	Upload(ctx context.Context, session apiclient.Session, path string, content io.Reader, size int64, modTime time.Time) (apiclient.Item, error)
	Mkdir(ctx context.Context, session apiclient.Session, path string) error
	Delete(ctx context.Context, session apiclient.Session, path string) error
}

// Trash abstracts the quarantine manager for the runner.
type Trash interface {
	Move(relPath, src string) (string, error)
}

// ErrMassDelete is returned when a pass would delete an implausibly large
// share of the synced files, which usually means one side was misread
// (unmounted disk, API glitch) rather than a real mass deletion.
var ErrMassDelete = errors.New("syncengine: refusing a mass delete")

// Runner performs one sync pass for a folder pair: scan local and remote,
// diff against the last-known state, apply decisions, and update the state
// index. It is the I/O-wiring counterpart to the pure Diff function.
type Runner struct {
	client          Client
	state           *stateindex.Store
	trash           Trash
	maxFileSize     int64
	hasher          func(string) (string, error)
	dryRun          bool
	allowMassDelete bool
	includeHidden   bool
	exclude         *exclude.Matcher
	logf            func(string, ...any)
	device          string
	now             func() time.Time
}

// Option configures a Runner.
type Option func(*Runner)

// WithHasher overrides the content-hash function (used in tests).
func WithHasher(h func(string) (string, error)) Option {
	return func(r *Runner) { r.hasher = h }
}

// WithDryRun makes SyncPair plan without changing anything.
func WithDryRun(v bool) Option { return func(r *Runner) { r.dryRun = v } }

// WithAllowMassDelete disables the mass-delete safety check.
func WithAllowMassDelete(v bool) Option { return func(r *Runner) { r.allowMassDelete = v } }

// WithIncludeHidden syncs dot-files and dot-directories (e.g. .obsidian).
func WithIncludeHidden(v bool) Option { return func(r *Runner) { r.includeHidden = v } }

// WithExclude leaves paths matching m (see package exclude) untouched on
// both sides: they are not listed, transferred, or deleted.
func WithExclude(m *exclude.Matcher) Option { return func(r *Runner) { r.exclude = m } }

// WithLogger receives one line per applied action.
func WithLogger(fn func(string, ...any)) Option { return func(r *Runner) { r.logf = fn } }

// WithDeviceName names this machine in conflict copies of local versions
// (default: the short hostname).
func WithDeviceName(name string) Option { return func(r *Runner) { r.device = name } }

// NewRunner returns a Runner. maxFileSize <= 0 disables the size gate.
func NewRunner(client Client, state *stateindex.Store, trash Trash, maxFileSize int64, opts ...Option) *Runner {
	r := &Runner{
		client:      client,
		state:       state,
		trash:       trash,
		maxFileSize: maxFileSize,
		hasher:      hashFile,
		logf:        func(string, ...any) {},
		now:         time.Now,
	}
	for _, opt := range opts {
		opt(r)
	}
	if r.device == "" {
		r.device = shortHostname()
	}
	return r
}

func shortHostname() string {
	h, err := os.Hostname()
	if err != nil || h == "" {
		return "this computer"
	}
	if i := strings.IndexByte(h, '.'); i > 0 {
		h = h[:i]
	}
	return h
}

// PathError is a failure confined to one path; the pass continues.
type PathError struct {
	Path string
	Err  error
}

func (e PathError) Error() string { return e.Path + ": " + e.Err.Error() }

// Report summarizes one pass.
type Report struct {
	Uploaded, Downloaded        int
	DeletedLocal, DeletedRemote int
	Conflicts                   int
	DirsCreated, DirsRemoved    int
	Recorded                    int
	// Skipped lists files not synced by policy (e.g. over the size limit).
	Skipped []string
	// Planned lists every decision; in dry-run mode nothing was applied.
	Planned []Decision
	Errors  []PathError
}

// Changes counts applied transfers/deletions/folder changes.
func (r Report) Changes() int {
	return r.Uploaded + r.Downloaded + r.DeletedLocal + r.DeletedRemote + r.DirsCreated + r.DirsRemoved
}

func (r Report) String() string {
	s := fmt.Sprintf("%d up, %d down, %d deleted locally, %d deleted in iCloud, %d conflicts, %d folders created, %d folders removed",
		r.Uploaded, r.Downloaded, r.DeletedLocal, r.DeletedRemote, r.Conflicts, r.DirsCreated, r.DirsRemoved)
	if len(r.Skipped) > 0 {
		s += fmt.Sprintf(", %d skipped", len(r.Skipped))
	}
	if len(r.Errors) > 0 {
		s += fmt.Sprintf(", %d errors", len(r.Errors))
	}
	return s
}

// Err folds per-path errors into one error (nil if none).
func (r Report) Err() error {
	if len(r.Errors) == 0 {
		return nil
	}
	first := r.Errors[0]
	if len(r.Errors) == 1 {
		return first
	}
	return fmt.Errorf("%d paths failed; first: %w", len(r.Errors), first)
}

// fatal reports errors that make continuing the pass pointless.
func fatal(ctx context.Context, err error) bool {
	return ctx.Err() != nil || errors.Is(err, apiclient.ErrSessionExpired) || errors.Is(err, apiclient.ErrInvalidCredentials)
}

// ignored reports whether a path component should never be synced.
func (r *Runner) ignored(name string) bool {
	if strings.HasSuffix(name, ".isync.tmp") || name == ".DS_Store" || strings.HasPrefix(name, "._") {
		return true
	}
	return strings.HasPrefix(name, ".") && !r.includeHidden
}

func (r *Runner) ignoredPath(rel string) bool {
	if r.exclude.Match(rel) {
		return true
	}
	for _, part := range strings.Split(rel, "/") {
		if r.ignored(part) {
			return true
		}
	}
	return false
}

type entry struct {
	path          string
	prior         Record
	hasPrior      bool
	priorIsDir    bool
	local, remote Observation
}

// SyncPair runs one full sync pass for the given pair and session. Per-path
// failures are collected in the report; the returned error is non-nil only
// when the pass as a whole could not run (or was cut short).
func (r *Runner) SyncPair(ctx context.Context, pairID, localRoot, remoteRoot string, session apiclient.Session) (Report, error) {
	var rep Report
	remoteRoot = path.Clean("/" + remoteRoot)

	local, err := r.scanLocal(localRoot)
	if err != nil {
		return rep, fmt.Errorf("syncengine: scanning local %s: %w", localRoot, err)
	}
	remote, err := r.scanRemote(ctx, session, remoteRoot)
	if err != nil {
		if errors.Is(err, apiclient.ErrNotFound) {
			return rep, fmt.Errorf("syncengine: iCloud folder %s not found (check the path with `isync ls`): %w", remoteRoot, err)
		}
		return rep, fmt.Errorf("syncengine: scanning iCloud %s: %w", remoteRoot, err)
	}

	entries := map[string]*entry{}
	get := func(p string) *entry {
		e, ok := entries[p]
		if !ok {
			e = &entry{path: p}
			entries[p] = e
		}
		return e
	}
	for p, o := range local {
		get(p).local = o
	}
	for p, o := range remote {
		get(p).remote = o
	}
	trackedFiles := 0
	if err := r.state.ForEach(pairID, func(p string, rec stateindex.Record) error {
		if r.ignoredPath(p) {
			return nil
		}
		e := get(p)
		e.hasPrior, e.priorIsDir = true, rec.IsDir
		e.prior = Record{
			LocalModified: rec.LocalModified, LocalSize: rec.LocalSize, LocalHash: rec.LocalHash,
			RemoteModified: rec.RemoteModified, RemoteETag: rec.RemoteETag, LastSyncedAt: rec.LastSyncedAt,
		}
		if !rec.IsDir {
			trackedFiles++
		}
		return nil
	}); err != nil {
		return rep, fmt.Errorf("syncengine: reading state index: %w", err)
	}

	paths := make([]string, 0, len(entries))
	for p := range entries {
		paths = append(paths, p)
	}
	sort.Strings(paths)

	// Plan file actions.
	type planned struct {
		e *entry
		d Decision
	}
	var plan []planned
	var dirs []*entry
	deletes := 0
	for _, p := range paths {
		e := entries[p]
		isDir := e.local.IsDir || e.remote.IsDir || (e.priorIsDir && !e.local.Exists && !e.remote.Exists)
		if e.local.Exists && e.remote.Exists && e.local.IsDir != e.remote.IsDir {
			rep.Errors = append(rep.Errors, PathError{p, errors.New("is a file on one side and a folder on the other; rename one of them")})
			continue
		}
		if isDir {
			dirs = append(dirs, e)
			continue
		}
		if e.priorIsDir {
			e.prior, e.hasPrior = Record{}, false // was a folder, now a file
		}
		d, err := Diff(e.prior, e.local, e.remote, p)
		if errors.Is(err, ErrHashRequired) {
			h, herr := r.hasher(r.localPath(localRoot, p))
			if herr != nil {
				rep.Errors = append(rep.Errors, PathError{p, herr})
				continue
			}
			e.local.Hash = h
			d, err = Diff(e.prior, e.local, e.remote, p)
		}
		if err != nil {
			rep.Errors = append(rep.Errors, PathError{p, err})
			continue
		}
		if d.Action == ActionNoOp {
			if !e.local.Exists && !e.remote.Exists && e.hasPrior && !r.dryRun {
				_ = r.state.Delete(pairID, p)
			}
			continue
		}
		if d.Action == ActionDeleteLocal || d.Action == ActionDeleteRemote {
			deletes++
		}
		plan = append(plan, planned{e, d})
		rep.Planned = append(rep.Planned, d)
	}

	if !r.allowMassDelete && deletes > 0 &&
		((trackedFiles >= 10 && deletes*2 > trackedFiles) || (trackedFiles >= 3 && deletes == trackedFiles)) {
		return rep, fmt.Errorf("%w: %d of %d synced files would be deleted; if that is intended, run `isync sync --allow-mass-delete`", ErrMassDelete, deletes, trackedFiles)
	}

	// Names already in use on either side; conflict copies must not collide.
	taken := make(map[string]bool, len(entries))
	for p := range entries {
		taken[p] = true
	}

	deletedRemote := map[string]bool{}
	if !r.dryRun {
		for _, pl := range plan {
			if err := r.apply(ctx, pairID, localRoot, remoteRoot, session, pl.e, pl.d, taken, &rep); err != nil {
				if fatal(ctx, err) {
					return rep, err
				}
				rep.Errors = append(rep.Errors, PathError{pl.e.path, err})
				continue
			}
			if pl.d.Action == ActionDeleteRemote {
				deletedRemote[pl.e.path] = true
			}
		}
	}

	if err := r.syncDirs(ctx, pairID, localRoot, remoteRoot, session, dirs, remote, deletedRemote, &rep); err != nil {
		return rep, err
	}
	return rep, nil
}

func (r *Runner) localPath(root, rel string) string {
	return filepath.Join(root, filepath.FromSlash(rel))
}

func (r *Runner) remotePath(root, rel string) string {
	return path.Join(root, rel)
}

func (r *Runner) scanLocal(root string) (map[string]Observation, error) {
	info, err := os.Stat(root)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%s is not a directory", root)
	}
	out := make(map[string]Observation)
	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err // unreadable subtree: abort rather than treat as deleted
		}
		if p == root {
			return nil
		}
		if r.ignored(d.Name()) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 || (!d.IsDir() && !d.Type().IsRegular()) {
			return nil // symlinks, sockets, devices are not synced
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if r.exclude.Match(rel) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			out[rel] = Observation{Exists: true, IsDir: true}
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		out[rel] = Observation{Exists: true, Modified: fi.ModTime().UTC().Truncate(time.Second), Size: fi.Size()}
		return nil
	})
	return out, err
}

func (r *Runner) scanRemote(ctx context.Context, session apiclient.Session, root string) (map[string]Observation, error) {
	var items []apiclient.Item
	var err error
	skip := func(rel string) bool { return rel != "" && r.ignoredPath(rel) }
	if w, ok := r.client.(apiclient.Walker); ok {
		items, err = w.Walk(ctx, session, root, skip)
	} else {
		items, err = walkByList(ctx, r.client, session, root, skip)
	}
	if err != nil {
		return nil, err
	}
	out := make(map[string]Observation, len(items))
	prefix := strings.TrimSuffix(root, "/") + "/"
	for _, it := range items {
		p := path.Clean("/" + it.Path)
		if !strings.HasPrefix(p, prefix) {
			continue
		}
		rel := strings.TrimPrefix(p, prefix)
		if rel == "" || r.ignoredPath(rel) {
			continue
		}
		out[rel] = Observation{
			Exists:   true,
			IsDir:    it.IsDir,
			Modified: it.ModifiedTime.UTC().Truncate(time.Second),
			Size:     it.Size,
			ETag:     it.ETag,
		}
	}
	return out, nil
}

func walkByList(ctx context.Context, c Client, session apiclient.Session, root string, skip func(string) bool) ([]apiclient.Item, error) {
	var out []apiclient.Item
	queue := []string{root}
	for len(queue) > 0 {
		dir := queue[0]
		queue = queue[1:]
		items, err := c.List(ctx, session, dir)
		if err != nil {
			return nil, err
		}
		for _, it := range items {
			if it.IsDir && skip(apiclient.RelTo(root, path.Clean("/"+it.Path))) {
				continue
			}
			out = append(out, it)
			if it.IsDir {
				queue = append(queue, it.Path)
			}
		}
	}
	return out, nil
}

func (r *Runner) apply(ctx context.Context, pairID, localRoot, remoteRoot string, session apiclient.Session, e *entry, d Decision, taken map[string]bool, rep *Report) error {
	p := e.path
	switch d.Action {
	case ActionUpload:
		return r.upload(ctx, pairID, localRoot, remoteRoot, session, e, nil, rep)
	case ActionConflictLocalWins:
		return r.upload(ctx, pairID, localRoot, remoteRoot, session, e, taken, rep)
	case ActionDownload:
		return r.download(ctx, pairID, localRoot, remoteRoot, session, e, nil, rep)
	case ActionConflictRemoteWins:
		return r.download(ctx, pairID, localRoot, remoteRoot, session, e, taken, rep)
	case ActionDeleteLocal:
		if _, err := r.trash.Move(p, r.localPath(localRoot, p)); err != nil && !os.IsNotExist(err) {
			return err
		}
		rep.DeletedLocal++
		r.logf("deleted locally (moved to trash): %s", p)
		return r.state.Delete(pairID, p)
	case ActionDeleteRemote:
		err := r.client.Delete(ctx, session, r.remotePath(remoteRoot, p))
		if err != nil && !errors.Is(err, apiclient.ErrNotFound) {
			return err
		}
		rep.DeletedRemote++
		r.logf("deleted in iCloud (Recently Deleted): %s", p)
		return r.state.Delete(pairID, p)
	case ActionRecord:
		h := e.local.Hash
		if h == "" {
			var err error
			if h, err = r.hasher(r.localPath(localRoot, p)); err != nil {
				return err
			}
		}
		rep.Recorded++
		return r.state.Put(pairID, p, stateindex.Record{
			LocalModified: e.local.Modified, LocalSize: e.local.Size, LocalHash: h,
			RemoteModified: e.remote.Modified, RemoteETag: e.remote.ETag, LastSyncedAt: time.Now(),
		})
	default:
		return fmt.Errorf("unknown action %v", d.Action)
	}
}

// upload sends the local file to iCloud. A non-nil taken means this resolves
// a conflict in favour of the local version: the iCloud version is first
// saved next to it as a conflict copy (see keepConflictCopy).
func (r *Runner) upload(ctx context.Context, pairID, localRoot, remoteRoot string, session apiclient.Session, e *entry, taken map[string]bool, rep *Report) error {
	p := e.path
	localPath := r.localPath(localRoot, p)
	f, err := os.Open(localPath)
	if err != nil {
		return err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	if r.maxFileSize > 0 && fi.Size() > r.maxFileSize {
		rep.Skipped = append(rep.Skipped, fmt.Sprintf("%s (%d bytes, over max_file_size)", p, fi.Size()))
		return nil
	}

	conflict := taken != nil
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return err
	}
	hash := hex.EncodeToString(h.Sum(nil))
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}

	copyRel := ""
	if conflict && e.remote.Exists {
		// Save the losing iCloud version as a conflict copy before
		// overwriting it, unless both sides hold the same content.
		copyRel, err = r.saveRemoteAsCopy(ctx, session, remoteRoot, localRoot, e, hash, taken)
		if err != nil {
			return fmt.Errorf("saving the iCloud version before overwriting it: %w", err)
		}
		conflict = copyRel != ""
	}
	mtime := fi.ModTime().UTC().Truncate(time.Second)

	item, err := r.client.Upload(ctx, session, r.remotePath(remoteRoot, p), f, fi.Size(), mtime)
	if err != nil {
		if e.hasPrior {
			// The remote copy may already be in Recently Deleted (replace =
			// trash + add). Forget its old identity so the next pass
			// re-uploads instead of reading "missing remotely" as a delete.
			rec := stateindex.Record{
				LocalModified: e.prior.LocalModified, LocalSize: e.prior.LocalSize, LocalHash: e.prior.LocalHash,
				LastSyncedAt: e.prior.LastSyncedAt,
			}
			_ = r.state.Put(pairID, p, rec)
		}
		return err
	}
	remoteMod := item.ModifiedTime.UTC().Truncate(time.Second)
	if remoteMod.IsZero() {
		remoteMod = mtime
	}
	rep.Uploaded++
	r.logf("uploaded: %s", p)
	if err := r.state.Put(pairID, p, stateindex.Record{
		LocalModified: mtime, LocalSize: fi.Size(), LocalHash: hash,
		RemoteModified: remoteMod, RemoteETag: item.ETag, LastSyncedAt: time.Now(),
	}); err != nil {
		return err
	}
	if conflict {
		rep.Conflicts++
		r.logf("conflict: %s changed on both sides; kept this computer's version, the iCloud version is in %s", p, copyRel)
		return r.uploadCopy(ctx, pairID, localRoot, remoteRoot, session, copyRel, rep)
	}
	return nil
}

// saveRemoteAsCopy fetches the iCloud version of e into a new local conflict
// copy next to it and returns the copy's relative path, or "" when the iCloud
// content equals localHash (no real conflict, nothing to keep).
func (r *Runner) saveRemoteAsCopy(ctx context.Context, session apiclient.Session, remoteRoot, localRoot string, e *entry, localHash string, taken map[string]bool) (string, error) {
	localPath := r.localPath(localRoot, e.path)
	rc, err := r.client.Fetch(ctx, session, r.remotePath(remoteRoot, e.path))
	if err != nil {
		return "", err
	}
	defer rc.Close()
	tmp, err := os.CreateTemp(filepath.Dir(localPath), "."+filepath.Base(localPath)+".*.isync.tmp")
	if err != nil {
		return "", err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) // no-op after a successful rename
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(tmp, h), rc); err != nil {
		tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	if hex.EncodeToString(h.Sum(nil)) == localHash {
		return "", nil
	}
	if err := os.Chmod(tmpName, 0o644); err != nil {
		return "", err
	}
	copyRel := r.conflictName(e.path, "iCloud", e.remote.Modified, localRoot, taken)
	if err := os.Rename(tmpName, r.localPath(localRoot, copyRel)); err != nil {
		return "", err
	}
	if !e.remote.Modified.IsZero() {
		_ = os.Chtimes(r.localPath(localRoot, copyRel), e.remote.Modified, e.remote.Modified)
	}
	return copyRel, nil
}

// conflictName returns a free sibling name for a conflict copy of rel, e.g.
// "notes/Plan (conflict, iCloud, 2026-12-20 18-56).md". side names where the
// losing version came from; modified is that version's modification time.
func (r *Runner) conflictName(rel, side string, modified time.Time, localRoot string, taken map[string]bool) string {
	if modified.IsZero() {
		modified = r.now()
	}
	dir, name := path.Split(rel)
	ext := path.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	if stem == "" { // ".gitignore" and the like: no extension to keep
		stem, ext = name, ""
	}
	label := fmt.Sprintf("conflict, %s, %s", side, modified.Local().Format("2006-01-02 15-04"))
	for i := 1; ; i++ {
		suffix := label
		if i > 1 {
			suffix = fmt.Sprintf("%s, %d", label, i)
		}
		cand := dir + stem + " (" + suffix + ")" + ext
		if taken[cand] {
			continue
		}
		if _, err := os.Lstat(r.localPath(localRoot, cand)); err == nil {
			continue
		}
		taken[cand] = true
		return cand
	}
}

// uploadCopy sends a freshly made conflict copy to iCloud so both sides end
// up with it. If that fails the copy stays local and the next pass uploads
// it as a new file, so the error is reported for the copy only.
func (r *Runner) uploadCopy(ctx context.Context, pairID, localRoot, remoteRoot string, session apiclient.Session, copyRel string, rep *Report) error {
	fi, err := os.Stat(r.localPath(localRoot, copyRel))
	if err == nil {
		ce := &entry{path: copyRel, local: Observation{Exists: true, Modified: fi.ModTime().UTC().Truncate(time.Second), Size: fi.Size()}}
		err = r.upload(ctx, pairID, localRoot, remoteRoot, session, ce, nil, rep)
	}
	if err != nil {
		if fatal(ctx, err) {
			return err
		}
		rep.Errors = append(rep.Errors, PathError{copyRel, err})
	}
	return nil
}

// download fetches the iCloud file. A non-nil taken means this resolves a
// conflict in favour of the iCloud version: the local version is first
// renamed to a conflict copy next to it (and uploaded afterwards).
func (r *Runner) download(ctx context.Context, pairID, localRoot, remoteRoot string, session apiclient.Session, e *entry, taken map[string]bool, rep *Report) error {
	p := e.path
	localPath := r.localPath(localRoot, p)
	if r.maxFileSize > 0 && e.remote.Size > r.maxFileSize {
		rep.Skipped = append(rep.Skipped, fmt.Sprintf("%s (%d bytes, over max_file_size)", p, e.remote.Size))
		return nil
	}
	rc, err := r.client.Fetch(ctx, session, r.remotePath(remoteRoot, p))
	if err != nil {
		return err
	}
	defer rc.Close()

	if err := os.MkdirAll(filepath.Dir(localPath), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(localPath), "."+filepath.Base(localPath)+".*.isync.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) // no-op after a successful rename

	h := sha256.New()
	written, err := io.Copy(io.MultiWriter(tmp, h), rc)
	if err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if e.remote.Size > 0 && written != e.remote.Size {
		return fmt.Errorf("%w: downloaded %d bytes, iCloud listed %d", apiclient.ErrTransient, written, e.remote.Size)
	}
	if err := os.Chmod(tmpName, 0o644); err != nil {
		return err
	}
	remoteHash := hex.EncodeToString(h.Sum(nil))
	copyRel := ""
	if taken != nil {
		if fi, err := os.Lstat(localPath); err == nil {
			localHash, err := r.hasher(localPath)
			if err != nil {
				return err
			}
			if localHash != remoteHash {
				// Keep the losing local version as a conflict copy.
				copyRel = r.conflictName(p, r.device, fi.ModTime(), localRoot, taken)
				if err := os.Rename(localPath, r.localPath(localRoot, copyRel)); err != nil {
					return err
				}
			}
		}
	}
	if err := os.Rename(tmpName, localPath); err != nil {
		if copyRel != "" {
			_ = os.Rename(r.localPath(localRoot, copyRel), localPath) // put the local version back
		}
		return err
	}
	if !e.remote.Modified.IsZero() {
		_ = os.Chtimes(localPath, e.remote.Modified, e.remote.Modified)
	}
	fi, err := os.Stat(localPath)
	if err != nil {
		return err
	}
	rep.Downloaded++
	r.logf("downloaded: %s", p)
	if err := r.state.Put(pairID, p, stateindex.Record{
		LocalModified: fi.ModTime().UTC().Truncate(time.Second), LocalSize: fi.Size(), LocalHash: remoteHash,
		RemoteModified: e.remote.Modified, RemoteETag: e.remote.ETag, LastSyncedAt: time.Now(),
	}); err != nil {
		return err
	}
	if copyRel != "" {
		rep.Conflicts++
		r.logf("conflict: %s changed on both sides; kept the iCloud version, this computer's version is in %s", p, copyRel)
		return r.uploadCopy(ctx, pairID, localRoot, remoteRoot, session, copyRel, rep)
	}
	return nil
}

// syncDirs reconciles folders after files: creates new ones on the other
// side (so empty folders sync too) and removes folders deleted on one side
// once they are empty on the other.
func (r *Runner) syncDirs(ctx context.Context, pairID, localRoot, remoteRoot string, session apiclient.Session, dirs []*entry, remote map[string]Observation, deletedRemote map[string]bool, rep *Report) error {
	dirRecord := stateindex.Record{IsDir: true}
	remoteHasContent := func(dir string) bool {
		prefix := dir + "/"
		for p := range remote {
			if strings.HasPrefix(p, prefix) && !deletedRemote[p] {
				return true
			}
		}
		return false
	}
	pathErr := func(p string, err error) error {
		if fatal(ctx, err) {
			return err
		}
		rep.Errors = append(rep.Errors, PathError{p, err})
		return nil
	}

	// Shallow-first for creation.
	for _, e := range dirs {
		p := e.path
		switch {
		case e.local.Exists && e.remote.Exists:
			if !e.hasPrior && !r.dryRun {
				dirRecord.LastSyncedAt = time.Now()
				_ = r.state.Put(pairID, p, dirRecord)
			}
		case e.local.Exists && !e.hasPrior:
			rep.Planned = append(rep.Planned, Decision{Action: ActionUpload, Path: p + "/"})
			if r.dryRun {
				continue
			}
			if err := r.client.Mkdir(ctx, session, r.remotePath(remoteRoot, p)); err != nil {
				if ferr := pathErr(p, err); ferr != nil {
					return ferr
				}
				continue
			}
			rep.DirsCreated++
			dirRecord.LastSyncedAt = time.Now()
			_ = r.state.Put(pairID, p, dirRecord)
		case e.remote.Exists && !e.hasPrior:
			rep.Planned = append(rep.Planned, Decision{Action: ActionDownload, Path: p + "/"})
			if r.dryRun {
				continue
			}
			if err := os.MkdirAll(r.localPath(localRoot, p), 0o755); err != nil {
				if ferr := pathErr(p, err); ferr != nil {
					return ferr
				}
				continue
			}
			rep.DirsCreated++
			dirRecord.LastSyncedAt = time.Now()
			_ = r.state.Put(pairID, p, dirRecord)
		}
	}

	// Deepest-first for removal.
	for i := len(dirs) - 1; i >= 0; i-- {
		e := dirs[i]
		p := e.path
		if !e.hasPrior {
			continue
		}
		switch {
		case !e.local.Exists && !e.remote.Exists:
			if !r.dryRun {
				_ = r.state.Delete(pairID, p)
			}
		case e.local.Exists && !e.remote.Exists:
			// Deleted in iCloud: remove locally once nothing unsynced is left.
			lp := r.localPath(localRoot, p)
			entries, err := os.ReadDir(lp)
			if err != nil || len(entries) > 0 {
				if !r.dryRun {
					_ = r.state.Delete(pairID, p) // keep it; re-created remotely by its content
				}
				continue
			}
			rep.Planned = append(rep.Planned, Decision{Action: ActionDeleteLocal, Path: p + "/"})
			if r.dryRun {
				continue
			}
			if err := os.Remove(lp); err != nil {
				if ferr := pathErr(p, err); ferr != nil {
					return ferr
				}
				continue
			}
			rep.DirsRemoved++
			_ = r.state.Delete(pairID, p)
		case !e.local.Exists && e.remote.Exists:
			// Deleted locally: remove from iCloud once empty there.
			if remoteHasContent(p) {
				if !r.dryRun {
					_ = r.state.Delete(pairID, p)
				}
				continue
			}
			rep.Planned = append(rep.Planned, Decision{Action: ActionDeleteRemote, Path: p + "/"})
			if r.dryRun {
				continue
			}
			if err := r.client.Delete(ctx, session, r.remotePath(remoteRoot, p)); err != nil && !errors.Is(err, apiclient.ErrNotFound) {
				if ferr := pathErr(p, err); ferr != nil {
					return ferr
				}
				continue
			}
			rep.DirsRemoved++
			for q := range remote {
				if strings.HasPrefix(q, p+"/") {
					deletedRemote[q] = true
				}
			}
			deletedRemote[p] = true
			_ = r.state.Delete(pairID, p)
		}
	}
	return nil
}

func hashFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
