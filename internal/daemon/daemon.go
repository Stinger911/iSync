// Package daemon wires the local watcher, remote poller, sync runner,
// state index, session store and status file into the long-running
// isyncd process. See plan.md Phase 7.
package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Stinger911/iSync/internal/apiclient"
	"github.com/Stinger911/iSync/internal/apiclient/real"
	"github.com/Stinger911/iSync/internal/auth"
	"github.com/Stinger911/iSync/internal/config"
	"github.com/Stinger911/iSync/internal/exclude"
	"github.com/Stinger911/iSync/internal/ipc"
	"github.com/Stinger911/iSync/internal/pacer"
	"github.com/Stinger911/iSync/internal/poller"
	"github.com/Stinger911/iSync/internal/stateindex"
	"github.com/Stinger911/iSync/internal/syncengine"
	"github.com/Stinger911/iSync/internal/trash"
	"github.com/Stinger911/iSync/internal/watcher"
)

// Options configure a Daemon. Zero values pick production defaults.
type Options struct {
	StatePath, TrashPath, StatusPath string
	// Client overrides the paced real Apple client (tests).
	Client apiclient.Client
	// Store persists refreshed sessions and lets the daemon pick up a new
	// `isync login` without a restart. May be nil.
	Store *auth.Store
	// Debounce is the quiet period after local changes (default 3s).
	Debounce time.Duration
	Logf     func(format string, args ...any)
}

type pairRun struct {
	mu      sync.Mutex // held while a pass runs
	pending atomic.Bool
	status  ipc.PairStatus
}

// Daemon is the running sync service.
type Daemon struct {
	cfg     config.Config
	client  apiclient.Client
	store   *auth.Store
	state   *stateindex.Store
	trash   *trash.Manager
	watcher *watcher.Manager
	poller  *poller.Poller
	sig     *poller.ActivitySignal
	status  *ipc.StatusStore
	logf    func(string, ...any)

	mu        sync.Mutex
	session   apiclient.Session
	authErr   error
	credMtime time.Time
	lastSweep time.Time
	pairs     map[string]*pairRun
	excludes  map[string]*exclude.Matcher
}

// New builds a Daemon from the loaded config and stored session.
func New(cfg config.Config, session apiclient.Session, opts Options) (*Daemon, error) {
	var err error
	if opts.StatePath == "" {
		if opts.StatePath, err = config.StatePath(); err != nil {
			return nil, err
		}
	}
	if opts.TrashPath == "" {
		if opts.TrashPath, err = config.TrashPath(); err != nil {
			return nil, err
		}
	}
	if opts.StatusPath == "" {
		if opts.StatusPath, err = ipc.DefaultStatusPath(); err != nil {
			return nil, err
		}
	}
	if opts.Debounce == 0 {
		opts.Debounce = 3 * time.Second
	}
	logf := opts.Logf
	if logf == nil {
		logf = func(f string, a ...any) { fmt.Fprintf(os.Stderr, f+"\n", a...) }
	}

	state, err := stateindex.Open(opts.StatePath)
	if err != nil {
		return nil, fmt.Errorf("opening state index: %w", err)
	}

	client := opts.Client
	if client == nil {
		var hook func(apiclient.Session)
		if opts.Store != nil {
			store := opts.Store
			hook = func(s apiclient.Session) {
				if err := store.Remember(s); err != nil {
					logf("saving refreshed session: %v", err)
				}
			}
		}
		rc := real.New(real.WithSessionHook(hook), real.WithLogger(logf))
		client = pacer.Wrap(rc, pacer.Policy{
			Pacer:   pacer.New(pacer.Config{}),
			Limiter: pacer.NewLimiter(cfg.Daemon.MaxConcurrentXfers),
			Logf:    logf,
		})
	}

	sig := poller.NewActivitySignal()
	d := &Daemon{
		cfg:      cfg,
		client:   client,
		store:    opts.Store,
		state:    state,
		trash:    trash.New(opts.TrashPath, time.Duration(cfg.Daemon.TrashRetentionDays)*24*time.Hour),
		watcher:  watcher.NewManager(opts.Debounce),
		sig:      sig,
		status:   ipc.NewStatusStore(opts.StatusPath),
		logf:     logf,
		session:  session,
		pairs:    map[string]*pairRun{},
		excludes: map[string]*exclude.Matcher{},
	}
	if opts.Store != nil {
		d.credMtime = opts.Store.ModTime()
	}
	for _, p := range cfg.Pairs {
		if p.Enabled {
			d.pairs[p.ID] = &pairRun{}
			m, err := exclude.New(p.Exclude)
			if err != nil {
				_ = state.Close()
				return nil, fmt.Errorf("pair %s: %w", p.ID, err)
			}
			d.excludes[p.ID] = m
		}
	}
	d.poller = poller.New(poller.Strategy{
		Idle:     cfg.Daemon.PollIntervalIdle.Std(),
		Active:   cfg.Daemon.PollIntervalActive.Std(),
		Baseline: cfg.Daemon.PollIntervalBaseline.Std(),
	}, sig)
	return d, nil
}

// Run syncs every enabled pair immediately, then on local changes and on
// the adaptive poll schedule, until ctx is cancelled. It returns nil on a
// clean shutdown.
func (d *Daemon) Run(ctx context.Context) error {
	if len(d.pairs) == 0 {
		return errors.New("no enabled folder pairs")
	}
	for _, p := range d.cfg.Pairs {
		if !p.Enabled {
			continue
		}
		if _, err := d.watcher.Add(p.ID, p.LocalPath, func(id string, paths []string) {
			if ex := d.excludes[id]; !ex.Empty() {
				relevant := false
				for _, rel := range paths {
					if !ex.Match(filepath.ToSlash(rel)) {
						relevant = true
						break
					}
				}
				if !relevant {
					return // only excluded files changed
				}
			}
			d.sig.Notify()
			go d.syncOne(ctx, id)
		}); err != nil {
			return fmt.Errorf("watching %s: %w", p.LocalPath, err)
		}
	}

	d.refreshSession(ctx)
	d.writeStatus()
	d.syncAll(ctx)

	err := d.poller.Run(ctx, func(ctx context.Context) error {
		d.housekeeping()
		d.syncAll(ctx)
		return nil
	})
	d.flushSession()
	if errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

// Close releases the watcher and state index. Call after Run returns.
func (d *Daemon) Close() error {
	_ = d.watcher.Close()
	d.flushSession()
	return d.state.Close()
}

func (d *Daemon) currentSession() apiclient.Session {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.session
}

// refreshSession validates the stored session at startup (and after a
// re-login), so expiry is reported before any sync is attempted.
func (d *Daemon) refreshSession(ctx context.Context) {
	r, ok := d.client.(apiclient.Refresher)
	if !ok {
		return
	}
	s, err := r.Refresh(ctx, d.currentSession())
	d.mu.Lock()
	defer d.mu.Unlock()
	switch {
	case err == nil:
		d.session, d.authErr = s, nil
	case errors.Is(err, apiclient.ErrSessionExpired) || errors.Is(err, apiclient.ErrInvalidCredentials):
		d.authErr = err
		d.logf("iCloud login needs renewing: %v", err)
	default:
		d.logf("could not validate the iCloud session yet: %v", err)
	}
}

// authBlocked reports whether syncing must wait for `isync login`. It
// reloads the credential file when it has changed since the last check.
func (d *Daemon) authBlocked(ctx context.Context) error {
	d.mu.Lock()
	authErr := d.authErr
	d.mu.Unlock()
	if authErr == nil {
		return nil
	}
	if d.store == nil {
		return authErr
	}
	mt := d.store.ModTime()
	d.mu.Lock()
	changed := !mt.Equal(d.credMtime)
	d.credMtime = mt
	d.mu.Unlock()
	if !changed {
		return authErr
	}
	_, s, err := d.store.Load()
	if err != nil {
		d.mu.Lock()
		d.authErr = err
		d.mu.Unlock()
		return err
	}
	d.mu.Lock()
	d.session, d.authErr = s, nil
	d.mu.Unlock()
	d.logf("credential file changed; using the new login")
	d.refreshSession(ctx)
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.authErr
}

func (d *Daemon) flushSession() {
	if d.store == nil {
		return
	}
	if err := d.store.Flush(); err != nil {
		d.logf("saving session: %v", err)
	}
}

func (d *Daemon) housekeeping() {
	d.flushSession()
	if time.Since(d.lastSweep) > 24*time.Hour {
		d.lastSweep = time.Now()
		if err := d.trash.Sweep(); err != nil {
			d.logf("trash cleanup: %v", err)
		}
	}
}

func (d *Daemon) syncAll(ctx context.Context) {
	for _, p := range d.cfg.Pairs {
		if p.Enabled {
			d.syncOne(ctx, p.ID)
		}
	}
}

// syncOne runs a pass for one pair. If a pass is already running, it
// asks that pass to run once more instead of starting a second one.
func (d *Daemon) syncOne(ctx context.Context, id string) {
	pr, ok := d.pairs[id]
	if !ok {
		return
	}
	if !pr.mu.TryLock() {
		pr.pending.Store(true)
		return
	}
	defer pr.mu.Unlock()
	for {
		pr.pending.Store(false)
		d.runPass(ctx, id, pr)
		if ctx.Err() != nil || !pr.pending.Load() {
			return
		}
	}
}

func (d *Daemon) pair(id string) (config.Pair, bool) {
	for _, p := range d.cfg.Pairs {
		if p.ID == id {
			return p, true
		}
	}
	return config.Pair{}, false
}

func (d *Daemon) runPass(ctx context.Context, id string, pr *pairRun) {
	p, ok := d.pair(id)
	if !ok {
		return
	}
	now := time.Now()
	st := ipc.PairStatus{LastAttemptAt: now, LastSyncAt: pr.status.LastSyncAt}

	if err := d.authBlocked(ctx); err != nil {
		st.Error = "iCloud login required: run `isync login` (" + err.Error() + ")"
		d.setPairStatus(id, pr, st)
		return
	}

	runner := syncengine.NewRunner(d.client, d.state, d.trash, int64(d.cfg.Daemon.MaxFileSize),
		syncengine.WithIncludeHidden(p.IncludeHidden),
		syncengine.WithExclude(d.excludes[id]),
		syncengine.WithLogger(func(f string, a ...any) { d.logf("["+id+"] "+f, a...) }))
	rep, err := runner.SyncPair(ctx, p.ID, p.LocalPath, p.ICloudPath, d.currentSession())
	if ctx.Err() != nil {
		return
	}
	if errors.Is(err, apiclient.ErrSessionExpired) || errors.Is(err, apiclient.ErrInvalidCredentials) {
		d.mu.Lock()
		d.authErr = err
		d.mu.Unlock()
		d.logf("[%s] iCloud login expired: %v", id, err)
	}
	st.Summary = rep.String()
	st.Skipped = rep.Skipped
	for i, pe := range rep.Errors {
		if i == 20 {
			st.PathErrors = append(st.PathErrors, fmt.Sprintf("... and %d more", len(rep.Errors)-20))
			break
		}
		st.PathErrors = append(st.PathErrors, pe.Error())
	}
	switch {
	case err != nil:
		st.Error = err.Error()
		d.logf("[%s] sync failed: %v", id, err)
	default:
		st.LastSyncAt = now
		st.OK = len(rep.Errors) == 0
		if rep.Changes() > 0 || len(rep.Errors) > 0 {
			d.logf("[%s] %s", id, rep)
		}
		for _, pe := range rep.Errors {
			d.logf("[%s] %v", id, pe)
		}
	}
	d.setPairStatus(id, pr, st)
}

func (d *Daemon) setPairStatus(id string, pr *pairRun, st ipc.PairStatus) {
	d.mu.Lock()
	pr.status = st
	d.mu.Unlock()
	d.writeStatus()
}

func (d *Daemon) writeStatus() {
	d.mu.Lock()
	status := ipc.Status{
		UpdatedAt:    time.Now(),
		Healthy:      d.authErr == nil,
		PID:          os.Getpid(),
		PairStatuses: make(map[string]ipc.PairStatus, len(d.pairs)),
	}
	if d.authErr != nil {
		status.Message = "iCloud login required: run `isync login`; the daemon picks up the new login automatically"
	}
	for id, pr := range d.pairs {
		status.PairStatuses[id] = pr.status
		if !pr.status.LastAttemptAt.IsZero() && !pr.status.OK {
			status.Healthy = false
		}
	}
	d.mu.Unlock()
	if err := d.status.Write(status); err != nil {
		d.logf("writing status: %v", err)
	}
}
