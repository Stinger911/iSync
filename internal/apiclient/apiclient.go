// Package apiclient defines the interface iSync uses to talk to iCloud's
// private web API, isolating the sync engine from the reverse-engineered,
// unofficial integration (see INTENT.md Constraints and spec.md NFR-7).
//
// Two implementations satisfy this interface: internal/apiclient/real
// (talks to Apple's actual private web API) and internal/apiclient/fake
// (an in-memory fake used by all automated tests — see spec.md §2.5 and
// plan.md Phase 2/3).
package apiclient

import (
	"context"
	"io"
	"strings"
	"time"
)

// Item describes a single file or folder as reported by iCloud Drive.
type Item struct {
	Path         string
	IsDir        bool
	Size         int64
	ModifiedTime time.Time
	ETag         string // Apple's reported checksum/etag, when available.
}

// Session holds whatever the real client needs to make authenticated
// requests after a successful login (session cookies, trust token, etc.).
// Its concrete shape is defined by the implementation; callers persist it
// (encrypted, via internal/credstore) and pass it back opaquely.
type Session struct {
	Raw []byte
}

// TrustedPhone is a phone number Apple can send a 2FA code to.
type TrustedPhone struct {
	ID     int
	Number string // obfuscated, as Apple shows it (e.g. "+48 ••• ••• •79")
	Mode   string // "sms" or "voice"
}

// TwoFactorChallenge is returned by Authenticate when Apple requires an
// interactive 2FA code before a session can be established.
type TwoFactorChallenge struct {
	// Submit completes the challenge with the code the user received on
	// a trusted device, returning the now-authenticated Session.
	Submit func(ctx context.Context, code string) (Session, error)

	// Phones lists the account's trusted phone numbers. Empty when the
	// backend does not support SMS delivery.
	Phones []TrustedPhone

	// RequestSMS asks Apple to send a code to the phone with the given
	// ID. Nil when SMS delivery is unsupported.
	RequestSMS func(ctx context.Context, phoneID int) error

	// SubmitSMS completes the challenge with a code received by SMS.
	// Nil when SMS delivery is unsupported.
	SubmitSMS func(ctx context.Context, phoneID int, code string) (Session, error)
}

// Client is the narrow interface the sync engine and CLI depend on. It
// deliberately does not leak HTTP/transport details so it can be backed
// by either the real Apple API or the fake test server.
type Client interface {
	// Authenticate begins a login with an Apple ID and password. If the
	// account requires 2FA, challenge is non-nil and the caller must
	// call challenge.Submit with the code before the session is usable.
	Authenticate(ctx context.Context, appleID, password string) (session Session, challenge *TwoFactorChallenge, err error)

	// List returns the immediate children of path in iCloud Drive.
	List(ctx context.Context, session Session, path string) ([]Item, error)

	// Fetch streams the content of the file at path.
	Fetch(ctx context.Context, session Session, path string) (io.ReadCloser, error)

	// Upload sends content as the file at path, creating or replacing it
	// and creating missing parent folders. modTime is recorded as the
	// remote modification time. It returns the remote item as stored.
	Upload(ctx context.Context, session Session, path string, content io.Reader, size int64, modTime time.Time) (Item, error)

	// Mkdir creates the folder at path and any missing parents. It is not
	// an error if the folder already exists.
	Mkdir(ctx context.Context, session Session, path string) error

	// Delete removes the file or folder at path.
	Delete(ctx context.Context, session Session, path string) error
}

// Walker is implemented by clients that can list a whole subtree more
// efficiently than one List call per folder. Walk returns every
// descendant of root (not root itself), with paths spelled under root.
// When skip is non-nil, folders for which skip(path relative to root)
// is true are neither returned nor listed.
type Walker interface {
	Walk(ctx context.Context, session Session, root string, skip func(rel string) bool) ([]Item, error)
}

// RelTo returns p relative to root ("" if p is root or outside it).
func RelTo(root, p string) string {
	prefix := strings.TrimSuffix(root, "/") + "/"
	if !strings.HasPrefix(p, prefix) {
		return ""
	}
	return strings.TrimPrefix(p, prefix)
}

// Refresher is implemented by clients that can renew a stored session
// without user interaction (re-validating cookies or exchanging the
// long-lived session token). It returns ErrSessionExpired when the user
// has to log in again.
type Refresher interface {
	Refresh(ctx context.Context, session Session) (Session, error)
}
