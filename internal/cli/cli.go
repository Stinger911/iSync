// Package cli implements the isync command line and the isyncd entry
// point. See plan.md Phase 7 and README.
package cli

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/term"

	"github.com/Stinger911/iSync/internal/apiclient"
	"github.com/Stinger911/iSync/internal/apiclient/real"
	"github.com/Stinger911/iSync/internal/auth"
	"github.com/Stinger911/iSync/internal/config"
	"github.com/Stinger911/iSync/internal/credstore"
	"github.com/Stinger911/iSync/internal/daemon"
	"github.com/Stinger911/iSync/internal/exclude"
	"github.com/Stinger911/iSync/internal/ipc"
	"github.com/Stinger911/iSync/internal/pacer"
	"github.com/Stinger911/iSync/internal/stateindex"
	"github.com/Stinger911/iSync/internal/syncengine"
	"github.com/Stinger911/iSync/internal/trash"
)

// Version is the release version, overridable with -ldflags -X.
var Version = "0.2.0"

// IO bundles the process streams so tests can drive the CLI.
type IO struct {
	In       io.Reader
	Out, Err io.Writer
}

// StdIO is the process's real streams.
func StdIO() IO { return IO{In: os.Stdin, Out: os.Stdout, Err: os.Stderr} }

type app struct {
	io     IO
	reader *bufio.Reader
}

// Main runs the isync CLI with args (without the program name) and
// returns the exit code.
func Main(args []string, stdio IO) int {
	a := &app{io: stdio, reader: bufio.NewReader(stdio.In)}
	if len(args) == 0 {
		a.usage()
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cmds := map[string]func(context.Context, []string) error{
		"login": a.login, "logout": a.logout, "ls": a.ls, "add": a.add, "edit": a.edit, "remove": a.remove,
		"list": a.list, "status": a.status, "sync": a.sync, "daemon": a.daemon,
	}
	switch args[0] {
	case "version", "--version", "-v":
		fmt.Fprintln(a.io.Out, "isync", Version)
		return 0
	case "help", "-h", "--help":
		a.usage()
		return 0
	}
	fn, ok := cmds[args[0]]
	if !ok {
		fmt.Fprintf(a.io.Err, "isync: unknown command %q\n\n", args[0])
		a.usage()
		return 2
	}
	if err := fn(ctx, args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 2
		}
		fmt.Fprintf(a.io.Err, "isync %s: %v\n", args[0], err)
		return 1
	}
	return 0
}

// Daemon is the isyncd entry point.
func Daemon(stdio IO) int {
	a := &app{io: stdio, reader: bufio.NewReader(stdio.In)}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := a.daemon(ctx, nil); err != nil {
		fmt.Fprintf(a.io.Err, "isyncd: %v\n", err)
		return 1
	}
	return 0
}

func (a *app) usage() {
	fmt.Fprint(a.io.Err, `usage: isync <command> [arguments]

  login [--apple-id ID]           sign in with your Apple ID (incl. 2FA)
  logout                          remove stored credentials
  ls [ICLOUD-PATH]                list an iCloud Drive folder (default /)
  add ID LOCAL-DIR ICLOUD-PATH [--include-hidden] [-e PATTERN]...
                                  register a folder pair
  edit ID [-e PATTERN]... [--remove-except PATTERN]... [--clear-except]
          [--include-hidden=true|false]
                                  change a folder pair
  remove ID                       unregister a folder pair
  list                            list folder pairs
  sync [ID] [--dry-run] [--allow-mass-delete] [-e PATTERN]...
                                  run one sync pass now

-e/--except PATTERN (repeatable) leaves matching files and folders alone on
both sides: "Archive" matches at any depth, "Projects/old" or "/Archive" only
from the pair's root; * and ? work within one path component.
  status                          show what the daemon is doing
  daemon                          run the sync daemon in the foreground
  version                         print the version

The master passphrase is read from $ISYNC_MASTER_PASSPHRASE,
$ISYNC_MASTER_PASSPHRASE_FILE or ~/.config/isync/master-passphrase,
or asked for interactively.
`)
}

// parse handles flags placed before or after positional arguments.
func parse(fs *flag.FlagSet, args []string) ([]string, error) {
	var flags, pos []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		// Phones and chat apps turn "--" into an em or en dash.
		for _, dash := range []string{"\u2014", "\u2013"} {
			if strings.HasPrefix(arg, dash) {
				arg = "--" + strings.TrimPrefix(arg, dash)
			}
		}
		if arg == "--" {
			pos = append(pos, args[i+1:]...)
			break
		}
		if strings.HasPrefix(arg, "-") && len(arg) > 1 {
			flags = append(flags, arg)
			name := strings.TrimLeft(arg, "-")
			if !strings.Contains(name, "=") {
				if f := fs.Lookup(name); f != nil {
					if bf, ok := f.Value.(interface{ IsBoolFlag() bool }); !ok || !bf.IsBoolFlag() {
						if i+1 < len(args) {
							flags = append(flags, args[i+1])
							i++
						}
					}
				}
			}
			continue
		}
		pos = append(pos, arg)
	}
	if err := fs.Parse(flags); err != nil {
		return nil, err
	}
	return pos, nil
}

func (a *app) newFlags(name string) *flag.FlagSet {
	fs := flag.NewFlagSet("isync "+name, flag.ContinueOnError)
	fs.SetOutput(a.io.Err)
	return fs
}

// --- prompts ---

func (a *app) isTTY() bool {
	f, ok := a.io.In.(*os.File)
	return ok && term.IsTerminal(int(f.Fd()))
}

func (a *app) prompt(text string) (string, error) {
	fmt.Fprint(a.io.Err, text)
	s, err := a.reader.ReadString('\n')
	if err != nil && s == "" {
		return "", fmt.Errorf("reading input: %w", err)
	}
	return strings.TrimSpace(s), nil
}

func (a *app) promptSecret(text string) (string, error) {
	if !a.isTTY() {
		return a.prompt(text)
	}
	fmt.Fprint(a.io.Err, text)
	b, err := term.ReadPassword(int(a.io.In.(*os.File).Fd()))
	fmt.Fprintln(a.io.Err)
	if err != nil {
		return "", fmt.Errorf("reading input: %w", err)
	}
	return string(b), nil
}

// passphrase returns the master passphrase from the environment/file, or
// asks for it. confirm asks twice (when choosing a new one).
func (a *app) passphrase(credPath string, confirm bool) (string, error) {
	p, err := auth.Passphrase(credPath)
	if err == nil {
		return p, nil
	}
	if !errors.Is(err, auth.ErrNoPassphrase) {
		return "", err
	}
	if !confirm {
		return a.promptSecret("iSync master passphrase: ")
	}
	p1, err := a.promptSecret("Choose an iSync master passphrase (encrypts the stored login): ")
	if err != nil {
		return "", err
	}
	if p1 == "" {
		return "", errors.New("the master passphrase must not be empty")
	}
	p2, err := a.promptSecret("Repeat the passphrase: ")
	if err != nil {
		return "", err
	}
	if p1 != p2 {
		return "", errors.New("passphrases do not match")
	}
	return p1, nil
}

// --- session ---

type session struct {
	store  *auth.Store
	client *real.Client
	paced  apiclient.Client
	sess   apiclient.Session
	who    string
}

func (s *session) close(a *app) {
	if err := s.store.Flush(); err != nil {
		fmt.Fprintf(a.io.Err, "warning: could not save the refreshed session: %v\n", err)
	}
}

// open loads the stored login and makes sure it still works.
func (a *app) open(ctx context.Context) (*session, error) {
	credPath, err := config.CredentialPath()
	if err != nil {
		return nil, err
	}
	if !credstore.Exists(credPath) {
		return nil, errors.New("not logged in; run `isync login` first")
	}
	pass, err := a.passphrase(credPath, false)
	if err != nil {
		return nil, err
	}
	store := auth.NewStore(credPath, pass)
	who, sess, err := store.Load()
	if err != nil {
		if errors.Is(err, credstore.ErrWrongPassphrase) {
			return nil, errors.New("wrong master passphrase")
		}
		return nil, err
	}
	s := &session{store: store, who: who}
	s.client = real.New(
		real.WithSessionHook(func(ns apiclient.Session) { _ = store.Remember(ns) }),
		real.WithLogger(func(f string, args ...any) { fmt.Fprintf(a.io.Err, "  "+f+"\n", args...) }),
	)
	s.sess, err = s.client.Refresh(ctx, sess)
	if err != nil {
		if errors.Is(err, apiclient.ErrSessionExpired) {
			return nil, fmt.Errorf("the stored iCloud login has expired; run `isync login` (%v)", err)
		}
		return nil, err
	}
	s.paced = pacer.Wrap(s.client, pacer.Policy{
		Pacer: pacer.New(pacer.Config{}), Limiter: pacer.NewLimiter(config.DefaultMaxConcurrentXfers),
		Logf: func(f string, args ...any) { fmt.Fprintf(a.io.Err, "  "+f+"\n", args...) },
	})
	return s, nil
}

// --- commands ---

func (a *app) login(ctx context.Context, args []string) error {
	fs := a.newFlags("login")
	appleID := fs.String("apple-id", "", "Apple ID (email)")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 && *appleID == "" {
		*appleID = pos[0]
	}
	credPath, err := config.CredentialPath()
	if err != nil {
		return err
	}
	if *appleID == "" {
		if *appleID, err = a.prompt("Apple ID: "); err != nil {
			return err
		}
	}
	if *appleID == "" {
		return errors.New("an Apple ID is required")
	}
	password, err := a.promptSecret("Apple ID password: ")
	if err != nil {
		return err
	}
	master, err := a.passphrase(credPath, !credstore.Exists(credPath))
	if err != nil {
		return err
	}
	if credstore.Exists(credPath) {
		// Re-login: keep the existing passphrase, and check it now rather
		// than after the user typed a 2FA code.
		if _, err := credstore.Load(credPath, master); errors.Is(err, credstore.ErrWrongPassphrase) {
			return errors.New("wrong master passphrase for the existing credential file (run `isync logout` to start over)")
		}
	}

	client := real.New(real.WithLogger(func(f string, args ...any) { fmt.Fprintf(a.io.Err, f+"\n", args...) }))
	sess, ch, err := client.Authenticate(ctx, *appleID, password)
	if err != nil {
		return err
	}
	if ch != nil {
		if sess, err = a.twoFactor(ctx, ch); err != nil {
			return err
		}
	}
	store := auth.NewStore(credPath, master)
	if err := store.Save(*appleID, sess); err != nil {
		return fmt.Errorf("saving credentials: %w", err)
	}
	fmt.Fprintf(a.io.Out, "Logged in as %s. Credentials saved to %s.\n", *appleID, credPath)
	if items, err := client.List(ctx, sess, "/"); err == nil {
		fmt.Fprintf(a.io.Out, "iCloud Drive has %d items at the top level; see them with `isync ls`.\n", len(items))
	} else {
		fmt.Fprintf(a.io.Err, "warning: logged in, but listing iCloud Drive failed: %v\n", err)
	}
	return nil
}

func (a *app) twoFactor(ctx context.Context, ch *apiclient.TwoFactorChallenge) (apiclient.Session, error) {
	smsHint := ""
	if ch.RequestSMS != nil && len(ch.Phones) > 0 {
		smsHint = " (or type sms)"
	}
	for attempt := 0; attempt < 3; attempt++ {
		code, err := a.prompt("Two-factor code from your Apple device" + smsHint + ": ")
		if err != nil {
			return apiclient.Session{}, err
		}
		if strings.EqualFold(code, "sms") && smsHint != "" {
			return a.smsCode(ctx, ch)
		}
		sess, err := ch.Submit(ctx, code)
		if err == nil {
			return sess, nil
		}
		if !errors.Is(err, apiclient.ErrInvalidCredentials) {
			return apiclient.Session{}, err
		}
		fmt.Fprintln(a.io.Err, "That code was not accepted.")
	}
	return apiclient.Session{}, errors.New("too many wrong codes")
}

func (a *app) smsCode(ctx context.Context, ch *apiclient.TwoFactorChallenge) (apiclient.Session, error) {
	phone := ch.Phones[0]
	if len(ch.Phones) > 1 {
		for i, p := range ch.Phones {
			fmt.Fprintf(a.io.Err, "  %d) %s\n", i+1, p.Number)
		}
		choice, err := a.prompt("Send the code to which number? ")
		if err != nil {
			return apiclient.Session{}, err
		}
		n, err := strconv.Atoi(choice)
		if err != nil || n < 1 || n > len(ch.Phones) {
			return apiclient.Session{}, errors.New("invalid choice")
		}
		phone = ch.Phones[n-1]
	}
	if err := ch.RequestSMS(ctx, phone.ID); err != nil {
		return apiclient.Session{}, err
	}
	for attempt := 0; attempt < 3; attempt++ {
		code, err := a.prompt(fmt.Sprintf("Code sent to %s: ", phone.Number))
		if err != nil {
			return apiclient.Session{}, err
		}
		sess, err := ch.SubmitSMS(ctx, phone.ID, code)
		if err == nil {
			return sess, nil
		}
		if !errors.Is(err, apiclient.ErrInvalidCredentials) {
			return apiclient.Session{}, err
		}
		fmt.Fprintln(a.io.Err, "That code was not accepted.")
	}
	return apiclient.Session{}, errors.New("too many wrong codes")
}

func (a *app) logout(ctx context.Context, args []string) error {
	credPath, err := config.CredentialPath()
	if err != nil {
		return err
	}
	if err := os.Remove(credPath); err != nil && !os.IsNotExist(err) {
		return err
	}
	fmt.Fprintln(a.io.Out, "Stored login removed.")
	return nil
}

func (a *app) ls(ctx context.Context, args []string) error {
	fs := a.newFlags("ls")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	p := "/"
	if len(pos) > 0 {
		p = pos[0]
	}
	s, err := a.open(ctx)
	if err != nil {
		return err
	}
	defer s.close(a)
	items, err := s.paced.List(ctx, s.sess, p)
	if err != nil {
		return err
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Path < items[j].Path })
	for _, it := range items {
		name := path.Base(it.Path)
		if it.IsDir {
			fmt.Fprintf(a.io.Out, "%-20s  %10s  %s/\n", "", "", name)
			continue
		}
		fmt.Fprintf(a.io.Out, "%-20s  %10d  %s\n", it.ModifiedTime.Local().Format("2006-01-02 15:04:05"), it.Size, name)
	}
	return nil
}

func (a *app) add(ctx context.Context, args []string) error {
	fs := a.newFlags("add")
	hidden := fs.Bool("include-hidden", false, "also sync dot-files and dot-folders (e.g. .obsidian)")
	var except multiFlag
	fs.Var(&except, "e", "leave PATTERN alone on both sides (repeatable)")
	fs.Var(&except, "except", "same as -e")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) < 2 || len(pos) > 3 {
		return errors.New("usage: isync add ID LOCAL-DIR ICLOUD-PATH [--include-hidden] [-e PATTERN]...")
	}
	id, localDir := pos[0], pos[1]
	remote := ""
	if len(pos) == 3 {
		remote = pos[2]
	} else if remote, err = a.prompt("iCloud Drive path (e.g. /Documents): "); err != nil {
		return err
	}
	if id == "" || strings.ContainsAny(id, "/ ") {
		return errors.New("the pair ID must be a single word")
	}
	if !strings.HasPrefix(remote, "/") {
		return errors.New("the iCloud Drive path must start with /")
	}
	abs, err := filepath.Abs(localDir)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(abs, 0o755); err != nil {
		return fmt.Errorf("creating %s: %w", abs, err)
	}
	cfgPath, err := config.DefaultPath()
	if err != nil {
		return err
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return err
	}
	for _, p := range cfg.Pairs {
		if p.ID == id {
			return fmt.Errorf("pair %q already exists", id)
		}
		if p.LocalPath == abs {
			return fmt.Errorf("%s is already synced by pair %q", abs, p.ID)
		}
	}
	pair := config.Pair{ID: id, LocalPath: abs, ICloudPath: path.Clean(remote), Enabled: true, IncludeHidden: *hidden}
	if pair.Exclude, err = normalizeExcepts(nil, except, pair); err != nil {
		return err
	}
	cfg.Pairs = append(cfg.Pairs, pair)
	if err := config.Save(cfgPath, cfg); err != nil {
		return err
	}
	fmt.Fprintf(a.io.Out, "Added pair %q: %s <-> iCloud Drive %s\n", id, abs, path.Clean(remote))
	if len(pair.Exclude) > 0 {
		fmt.Fprintf(a.io.Out, "Excluded: %s\n", strings.Join(pair.Exclude, ", "))
	}
	fmt.Fprintln(a.io.Out, "Preview the first sync with `isync sync "+id+" --dry-run`.")
	return nil
}

// multiFlag collects a repeatable string flag.
type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, ",") }
func (m *multiFlag) Set(v string) error { *m = append(*m, v); return nil }

// normalizeExcepts appends extra patterns to have, after cleaning them.
// A pattern spelled as a full local path or full iCloud path inside the
// pair is turned into a root-anchored one; duplicates are dropped.
func normalizeExcepts(have, extra []string, p config.Pair) ([]string, error) {
	out := append([]string(nil), have...)
	seen := map[string]bool{}
	for _, e := range out {
		seen[e] = true
	}
	for _, raw := range extra {
		pat := strings.TrimSpace(raw)
		if filepath.IsAbs(pat) || strings.HasPrefix(pat, "~/") {
			if strings.HasPrefix(pat, "~/") {
				if home, err := os.UserHomeDir(); err == nil {
					pat = filepath.Join(home, pat[2:])
				}
			}
			for _, root := range []string{filepath.Clean(p.LocalPath), path.Clean(p.ICloudPath)} {
				if rel, ok := strings.CutPrefix(filepath.Clean(pat), root+"/"); ok {
					pat = "/" + rel
					break
				}
			}
		}
		n, err := exclude.Normalize(pat)
		if err != nil {
			return nil, err
		}
		if !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	return out, nil
}

func (a *app) edit(ctx context.Context, args []string) error {
	fs := a.newFlags("edit")
	var add, drop multiFlag
	fs.Var(&add, "e", "leave PATTERN alone on both sides (repeatable)")
	fs.Var(&add, "except", "same as -e")
	fs.Var(&drop, "remove-except", "stop excluding PATTERN (repeatable)")
	clear := fs.Bool("clear-except", false, "remove all exclusions")
	hidden := fs.Bool("include-hidden", false, "sync dot-files and dot-folders (use --include-hidden=false to stop)")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return errors.New("usage: isync edit ID [-e PATTERN]... [--remove-except PATTERN]... [--clear-except] [--include-hidden=true|false]")
	}
	cfgPath, err := config.DefaultPath()
	if err != nil {
		return err
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return err
	}
	idx := -1
	for i, p := range cfg.Pairs {
		if p.ID == pos[0] {
			idx = i
		}
	}
	if idx < 0 {
		return fmt.Errorf("pair %q not found", pos[0])
	}
	p := &cfg.Pairs[idx]
	if *clear {
		p.Exclude = nil
	}
	if len(drop) > 0 {
		rm, err := normalizeExcepts(nil, drop, *p)
		if err != nil {
			return err
		}
		var kept []string
		for _, e := range p.Exclude {
			if !slices.Contains(rm, e) {
				kept = append(kept, e)
			}
		}
		for _, r := range rm {
			if !slices.Contains(p.Exclude, r) {
				fmt.Fprintf(a.io.Err, "warning: %q was not excluded\n", r)
			}
		}
		p.Exclude = kept
	}
	if p.Exclude, err = normalizeExcepts(p.Exclude, add, *p); err != nil {
		return err
	}
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "include-hidden" {
			p.IncludeHidden = *hidden
		}
	})
	if err := config.Save(cfgPath, cfg); err != nil {
		return err
	}
	except := "nothing"
	if len(p.Exclude) > 0 {
		except = strings.Join(p.Exclude, ", ")
	}
	fmt.Fprintf(a.io.Out, "Pair %q: include hidden files: %v; except: %s\n", p.ID, p.IncludeHidden, except)
	fmt.Fprintln(a.io.Out, "A running daemon picks this up after `systemctl --user restart isyncd`.")
	return nil
}

func (a *app) remove(ctx context.Context, args []string) error {
	if len(args) != 1 {
		return errors.New("usage: isync remove ID")
	}
	cfgPath, err := config.DefaultPath()
	if err != nil {
		return err
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return err
	}
	for i, p := range cfg.Pairs {
		if p.ID == args[0] {
			cfg.Pairs = append(cfg.Pairs[:i], cfg.Pairs[i+1:]...)
			if err := config.Save(cfgPath, cfg); err != nil {
				return err
			}
			fmt.Fprintf(a.io.Out, "Removed pair %q (files on both sides are untouched).\n", args[0])
			return nil
		}
	}
	return fmt.Errorf("pair %q not found", args[0])
}

func (a *app) list(ctx context.Context, args []string) error {
	cfgPath, err := config.DefaultPath()
	if err != nil {
		return err
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return err
	}
	if len(cfg.Pairs) == 0 {
		fmt.Fprintln(a.io.Out, "No folder pairs registered.")
		return nil
	}
	for _, p := range cfg.Pairs {
		state := "enabled"
		if !p.Enabled {
			state = "disabled"
		}
		extra := ""
		if p.IncludeHidden {
			extra = ", including hidden files"
		}
		fmt.Fprintf(a.io.Out, "%s [%s%s]\n  local:  %s\n  iCloud: %s\n", p.ID, state, extra, p.LocalPath, p.ICloudPath)
		if len(p.Exclude) > 0 {
			fmt.Fprintf(a.io.Out, "  except: %s\n", strings.Join(p.Exclude, ", "))
		}
	}
	return nil
}

func (a *app) status(ctx context.Context, args []string) error {
	statusPath, err := ipc.DefaultStatusPath()
	if err != nil {
		return err
	}
	st, err := ipc.NewStatusStore(statusPath).Read()
	if err != nil {
		return err
	}
	if st.UpdatedAt.IsZero() {
		fmt.Fprintln(a.io.Out, "The daemon has not run yet (no status file). Start it with `systemctl --user start isyncd`.")
		return nil
	}
	running := st.PID > 0 && syscall.Kill(st.PID, 0) == nil
	health := "healthy"
	if !st.Healthy {
		health = "needs attention"
	}
	state := "not running"
	if running {
		state = fmt.Sprintf("running (pid %d)", st.PID)
	}
	fmt.Fprintf(a.io.Out, "daemon: %s, %s; updated %s\n", state, health, st.UpdatedAt.Local().Format(time.RFC3339))
	if st.Message != "" {
		fmt.Fprintf(a.io.Out, "  %s\n", st.Message)
	}
	ids := make([]string, 0, len(st.PairStatuses))
	for id := range st.PairStatuses {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		ps := st.PairStatuses[id]
		state := "ok"
		switch {
		case ps.LastAttemptAt.IsZero():
			state = "waiting for first pass"
		case !ps.OK:
			state = "error"
		}
		fmt.Fprintf(a.io.Out, "pair %s: %s\n", id, state)
		if !ps.LastSyncAt.IsZero() {
			fmt.Fprintf(a.io.Out, "  last sync: %s\n", ps.LastSyncAt.Local().Format(time.RFC3339))
		}
		if ps.Summary != "" {
			fmt.Fprintf(a.io.Out, "  last pass: %s\n", ps.Summary)
		}
		if ps.Error != "" {
			fmt.Fprintf(a.io.Out, "  error: %s\n", ps.Error)
		}
		for _, e := range ps.PathErrors {
			fmt.Fprintf(a.io.Out, "  failed: %s\n", e)
		}
		for _, s := range ps.Skipped {
			fmt.Fprintf(a.io.Out, "  skipped: %s\n", s)
		}
	}
	return nil
}

func (a *app) sync(ctx context.Context, args []string) error {
	fs := a.newFlags("sync")
	dry := fs.Bool("dry-run", false, "show what would change without changing anything")
	mass := fs.Bool("allow-mass-delete", false, "allow a pass that deletes most synced files")
	var except multiFlag
	fs.Var(&except, "e", "also leave PATTERN alone in this run (repeatable)")
	fs.Var(&except, "except", "same as -e")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	cfgPath, err := config.DefaultPath()
	if err != nil {
		return err
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return err
	}
	var pairs []config.Pair
	for _, p := range cfg.Pairs {
		if (len(pos) == 0 && p.Enabled) || (len(pos) > 0 && p.ID == pos[0]) {
			pairs = append(pairs, p)
		}
	}
	if len(pairs) == 0 {
		if len(pos) > 0 {
			return fmt.Errorf("pair %q not found", pos[0])
		}
		return errors.New("no folder pairs; add one with `isync add`")
	}
	s, err := a.open(ctx)
	if err != nil {
		return err
	}
	defer s.close(a)

	statePath, err := config.StatePath()
	if err != nil {
		return err
	}
	state, err := stateindex.Open(statePath)
	if err != nil {
		return fmt.Errorf("%w (is the daemon running? stop it with `systemctl --user stop isyncd` first)", err)
	}
	defer state.Close()
	trashPath, err := config.TrashPath()
	if err != nil {
		return err
	}
	tr := trash.New(trashPath, time.Duration(cfg.Daemon.TrashRetentionDays)*24*time.Hour)

	for i := range pairs {
		if pairs[i].Exclude, err = normalizeExcepts(pairs[i].Exclude, except, pairs[i]); err != nil {
			return err
		}
	}

	failed := false
	for _, p := range pairs {
		ex, err := exclude.New(p.Exclude)
		if err != nil {
			return fmt.Errorf("pair %s: %w", p.ID, err)
		}
		runner := syncengine.NewRunner(s.paced, state, tr, int64(cfg.Daemon.MaxFileSize),
			syncengine.WithDryRun(*dry), syncengine.WithAllowMassDelete(*mass), syncengine.WithIncludeHidden(p.IncludeHidden),
			syncengine.WithExclude(ex),
			syncengine.WithLogger(func(f string, args ...any) { fmt.Fprintf(a.io.Out, "  "+f+"\n", args...) }))
		fmt.Fprintf(a.io.Out, "%s: %s <-> iCloud Drive %s\n", p.ID, p.LocalPath, p.ICloudPath)
		if len(p.Exclude) > 0 {
			fmt.Fprintf(a.io.Out, "  except: %s\n", strings.Join(p.Exclude, ", "))
		}
		fmt.Fprintln(a.io.Err, "  listing both sides (large iCloud folders take a while; progress every 10 s)...")
		rep, err := runner.SyncPair(ctx, p.ID, p.LocalPath, p.ICloudPath, s.sess)
		if *dry {
			a.printPlan(rep)
		}
		for _, sk := range rep.Skipped {
			fmt.Fprintf(a.io.Out, "  skipped: %s\n", sk)
		}
		for _, pe := range rep.Errors {
			fmt.Fprintf(a.io.Out, "  failed: %v\n", pe)
		}
		if err != nil {
			fmt.Fprintf(a.io.Err, "%s: %v\n", p.ID, err)
			failed = true
			if ctx.Err() != nil || errors.Is(err, apiclient.ErrSessionExpired) {
				break
			}
			continue
		}
		if !*dry {
			fmt.Fprintf(a.io.Out, "  done: %s\n", rep)
		}
		if len(rep.Errors) > 0 {
			failed = true
		}
	}
	if failed {
		return errors.New("some changes failed; see above")
	}
	return nil
}

func (a *app) printPlan(rep syncengine.Report) {
	if len(rep.Planned) == 0 {
		fmt.Fprintln(a.io.Out, "  nothing to do")
		return
	}
	counts := map[string]int{}
	for _, d := range rep.Planned {
		counts[d.Action.String()]++
	}
	const maxShown = 50
	for i, d := range rep.Planned {
		if i == maxShown {
			fmt.Fprintf(a.io.Out, "  ... and %d more\n", len(rep.Planned)-maxShown)
			break
		}
		fmt.Fprintf(a.io.Out, "  would %-20s %s\n", d.Action, d.Path)
	}
	var parts []string
	for k, v := range counts {
		parts = append(parts, fmt.Sprintf("%d %s", v, k))
	}
	sort.Strings(parts)
	fmt.Fprintf(a.io.Out, "  dry run: %s (nothing was changed)\n", strings.Join(parts, ", "))
}

func (a *app) daemon(ctx context.Context, args []string) error {
	cfgPath, err := config.DefaultPath()
	if err != nil {
		return err
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return err
	}
	credPath, err := config.CredentialPath()
	if err != nil {
		return err
	}
	if !credstore.Exists(credPath) {
		return errors.New("not logged in; run `isync login` first")
	}
	pass, err := auth.Passphrase(credPath)
	if err != nil {
		return err
	}
	store := auth.NewStore(credPath, pass)
	_, sess, err := store.Load()
	if err != nil {
		if errors.Is(err, credstore.ErrWrongPassphrase) {
			return errors.New("wrong master passphrase")
		}
		if !errors.Is(err, apiclient.ErrSessionExpired) {
			return err
		}
		// Keep running and report "login required" in the status.
	}
	logf := func(f string, args ...any) {
		fmt.Fprintf(a.io.Err, "%s "+f+"\n", append([]any{time.Now().Format("15:04:05")}, args...)...)
	}
	d, err := daemon.New(cfg, sess, daemon.Options{Store: store, Logf: logf})
	if err != nil {
		return err
	}
	defer d.Close()
	logf("isyncd %s started; %d pair(s)", Version, len(cfg.Pairs))
	err = d.Run(ctx)
	logf("isyncd stopped")
	return err
}
