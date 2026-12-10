// Package real implements apiclient.Client against Apple's private iCloud
// web API: idmsa.apple.com sign-in (SRP + 2FA), setup.icloud.com account
// endpoints, and the drivews/docws iCloud Drive services.
//
// The protocol follows rclone's iclouddrive backend (MIT,
// backend/iclouddrive/api) and pyicloud (MIT), which track Apple's web
// client. Nothing here is documented by Apple; see README's disclaimer.
package real

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/Stinger911/iSync/internal/apiclient"
)

// apiCallTimeout bounds one JSON API request (not file transfers).
var apiCallTimeout = 2 * time.Minute

const (
	authEndpoint  = "https://idmsa.apple.com/appleauth/auth"
	homeEndpoint  = "https://www.icloud.com"
	setupEndpoint = "https://setup.icloud.com/setup/ws/1"

	// appleWidgetKey is the public OAuth client ID of the icloud.com web
	// app (rclone's default client_id).
	appleWidgetKey = "d39ba9916b7251055b22c7f910e2ea796ee65e98b2ddecea8f5dde8d9d1a815d"

	userAgent = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.3.1 Safari/605.1.15"
)

// Option configures a Client.
type Option func(*Client)

// WithEndpoints points the client at alternative auth/setup/home roots.
// Used by tests (an httptest server standing in for Apple).
func WithEndpoints(auth, setup, home string) Option {
	return func(c *Client) {
		c.authRoot = strings.TrimRight(auth, "/")
		c.setupRoot = strings.TrimRight(setup, "/")
		c.homeRoot = strings.TrimRight(home, "/")
	}
}

// WithHTTPClient replaces the HTTP client (tests).
func WithHTTPClient(h *http.Client) Option { return func(c *Client) { c.http = h } }

// WithSessionHook registers fn to be called whenever the live session
// changes (cookies rotated, session refreshed) so the caller can persist
// it. fn runs synchronously and must not call back into the Client.
func WithSessionHook(fn func(apiclient.Session)) Option {
	return func(c *Client) { c.onChange = fn }
}

// WithLogger routes informational messages (e.g. "approve on your device")
// to fn. By default they are discarded.
func WithLogger(fn func(format string, args ...any)) Option {
	return func(c *Client) { c.logf = fn }
}

// WithPCSWait bounds how long the client waits for the user to approve
// Advanced Data Protection access on a trusted device (default 30 x 10s).
func WithPCSWait(attempts int, interval time.Duration) Option {
	return func(c *Client) { c.pcsAttempts, c.pcsInterval = attempts, interval }
}

// Client is the real apiclient.Client implementation. Construct with New.
// It is safe for concurrent use.
type Client struct {
	http                          *http.Client
	authRoot, setupRoot, homeRoot string
	onChange                      func(apiclient.Session)
	logf                          func(string, ...any)
	pcsAttempts                   int
	pcsInterval                   time.Duration

	mu      sync.Mutex
	live    *state // current session; cookies rotate in place
	lastIn  string // last Session.Raw a caller handed us
	lastOut string // last Session.Raw we exported
	folders map[string]driveNode

	refreshMu sync.Mutex // serializes session refreshes
}

// New returns a Client for Apple's production endpoints. The
// ISYNC_DEV_APPLE_AUTH/_SETUP/_HOME environment variables redirect it to a
// local fake server for end-to-end testing; normal use never sets them.
func New(opts ...Option) *Client {
	c := &Client{
		http:        &http.Client{Timeout: 30 * time.Minute},
		authRoot:    authEndpoint,
		setupRoot:   setupEndpoint,
		homeRoot:    homeEndpoint,
		logf:        func(string, ...any) {},
		pcsAttempts: 30,
		pcsInterval: 10 * time.Second,
		folders:     make(map[string]driveNode),
	}
	a, s, h := os.Getenv("ISYNC_DEV_APPLE_AUTH"), os.Getenv("ISYNC_DEV_APPLE_SETUP"), os.Getenv("ISYNC_DEV_APPLE_HOME")
	if a != "" && s != "" && h != "" {
		WithEndpoints(a, s, h)(c)
	}
	for _, o := range opts {
		o(c)
	}
	return c
}

var (
	_ apiclient.Client    = (*Client)(nil)
	_ apiclient.Walker    = (*Client)(nil)
	_ apiclient.Refresher = (*Client)(nil)
)

// cookie is a persisted HTTP cookie. Domain is "" for cookies whose origin
// is unknown (imported sessions); those are sent to every Apple host.
type cookie struct {
	Name    string    `json:"name"`
	Value   string    `json:"value"`
	Domain  string    `json:"domain,omitempty"`
	Expires time.Time `json:"expires,omitempty"`
}

// state is everything needed to resume an authenticated session. It is
// serialized into apiclient.Session.Raw and persisted encrypted.
type state struct {
	AppleID        string   `json:"apple_id"`
	ClientID       string   `json:"client_id"` // frame/OAuth state UUID
	SessionID      string   `json:"session_id,omitempty"`
	SCNT           string   `json:"scnt,omitempty"`
	SessionToken   string   `json:"session_token,omitempty"`
	TrustToken     string   `json:"trust_token,omitempty"`
	AccountCountry string   `json:"account_country,omitempty"`
	AuthAttributes string   `json:"auth_attributes,omitempty"`
	DSID           string   `json:"dsid,omitempty"`
	Cookies        []cookie `json:"cookies,omitempty"`
	ServiceRoot    string   `json:"service_root,omitempty"`  // drivews base URL
	DocumentRoot   string   `json:"document_root,omitempty"` // docws base URL
	PCSRequired    bool     `json:"pcs_required,omitempty"`
}

// UnmarshalJSON accepts the current format plus the one written by
// cmd/isync-import, where cookies were a name->value map.
func (st *state) UnmarshalJSON(data []byte) error {
	type plain state
	var aux struct {
		plain
		Cookies json.RawMessage `json:"cookies"`
	}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	*st = state(aux.plain)
	st.Cookies = nil
	if len(aux.Cookies) == 0 || string(aux.Cookies) == "null" {
		return nil
	}
	if err := json.Unmarshal(aux.Cookies, &st.Cookies); err == nil {
		return nil
	}
	var m map[string]string
	if err := json.Unmarshal(aux.Cookies, &m); err != nil {
		return fmt.Errorf("apiclient/real: decoding session cookies: %w", err)
	}
	for name, value := range m {
		st.Cookies = append(st.Cookies, cookie{Name: name, Value: strings.Trim(value, `"'`)})
	}
	return nil
}

func newUUID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func decodeState(raw []byte) (*state, error) {
	if len(raw) == 0 {
		return nil, apiclient.ErrSessionExpired
	}
	var st state
	if err := json.Unmarshal(raw, &st); err != nil {
		return nil, fmt.Errorf("apiclient/real: decoding session: %w", err)
	}
	if st.ClientID == "" {
		st.ClientID = newUUID()
	}
	return &st, nil
}

// use returns the live state for session, loading it when the caller
// hands us a session we have not seen (e.g. after a fresh login).
func (c *Client) use(session apiclient.Session) (*state, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	raw := string(session.Raw)
	if c.live != nil && (raw == c.lastIn || raw == c.lastOut) {
		return c.live, nil
	}
	st, err := decodeState(session.Raw)
	if err != nil {
		return nil, err
	}
	c.live, c.lastIn, c.lastOut = st, raw, raw
	c.folders = make(map[string]driveNode)
	return st, nil
}

// Session returns the client's current (possibly refreshed) session.
func (c *Client) Session() (apiclient.Session, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.live == nil {
		return apiclient.Session{}, false
	}
	return c.exportLocked(c.live), true
}

func (c *Client) exportLocked(st *state) apiclient.Session {
	raw, _ := json.Marshal(st)
	return apiclient.Session{Raw: raw}
}

// export snapshots st as a Session. If st is the live state it is
// remembered (so callers may hand it back) and the hook is notified.
func (c *Client) export(st *state) apiclient.Session {
	c.mu.Lock()
	s := c.exportLocked(st)
	live := c.live == st
	if live {
		c.lastOut = string(s.Raw)
	}
	hook := c.onChange
	c.mu.Unlock()
	if live && hook != nil {
		hook(s)
	}
	return s
}

// adopt makes st (a freshly authenticated state) the live one.
func (c *Client) adopt(st *state) apiclient.Session {
	c.mu.Lock()
	c.live = st
	c.folders = make(map[string]driveNode)
	s := c.exportLocked(st)
	c.lastIn, c.lastOut = string(s.Raw), string(s.Raw)
	c.mu.Unlock()
	return s
}

// --- cookies ---

func domainMatch(host, domain string) bool {
	if domain == "" {
		return true
	}
	domain = strings.TrimPrefix(strings.ToLower(domain), ".")
	host = strings.ToLower(host)
	return host == domain || strings.HasSuffix(host, "."+domain)
}

// cookieHeader builds the Cookie header for a request to host.
// Caller holds c.mu.
func (st *state) cookieHeader(host string, now time.Time) string {
	var parts []string
	for _, ck := range st.Cookies {
		if ck.Value == "" || (!ck.Expires.IsZero() && ck.Expires.Before(now)) {
			continue
		}
		if domainMatch(host, ck.Domain) {
			parts = append(parts, ck.Name+"="+ck.Value)
		}
	}
	return strings.Join(parts, "; ")
}

// mergeCookies folds a response's Set-Cookie headers into st. An empty
// value, negative Max-Age or past expiry deletes the cookie. It reports
// whether anything changed. Caller holds c.mu.
func (st *state) mergeCookies(host string, set []*http.Cookie, now time.Time) bool {
	changed := false
	for _, hc := range set {
		domain := strings.TrimPrefix(strings.ToLower(hc.Domain), ".")
		if domain == "" {
			domain = strings.ToLower(host)
		}
		expires := hc.Expires
		if hc.MaxAge > 0 {
			expires = now.Add(time.Duration(hc.MaxAge) * time.Second)
		}
		remove := hc.Value == "" || hc.MaxAge < 0 || (!expires.IsZero() && expires.Before(now))
		idx := -1
		for i, ck := range st.Cookies {
			// An imported cookie without a domain is superseded by the
			// same name arriving from any Apple host.
			if ck.Name == hc.Name && (ck.Domain == domain || ck.Domain == "") {
				idx = i
				break
			}
		}
		switch {
		case remove && idx >= 0:
			st.Cookies = append(st.Cookies[:idx], st.Cookies[idx+1:]...)
			changed = true
		case remove:
		case idx >= 0:
			if st.Cookies[idx].Value != hc.Value || st.Cookies[idx].Domain != domain {
				changed = true
			}
			st.Cookies[idx] = cookie{Name: hc.Name, Value: hc.Value, Domain: domain, Expires: expires}
		default:
			st.Cookies = append(st.Cookies, cookie{Name: hc.Name, Value: hc.Value, Domain: domain, Expires: expires})
			changed = true
		}
	}
	return changed
}

func (st *state) hasCookie(name string) bool {
	for _, ck := range st.Cookies {
		if ck.Name == name && ck.Value != "" {
			return true
		}
	}
	return false
}

// --- transport ---

// httpError carries a non-2xx status alongside the typed apiclient error.
type httpError struct {
	status int
	url    string
	base   error
	body   string
}

func (e *httpError) Error() string {
	msg := fmt.Sprintf("%s returned HTTP %d", redactURL(e.url), e.status)
	if e.body != "" {
		msg += ": " + e.body
	}
	if e.base != nil {
		return e.base.Error() + ": " + msg
	}
	return "apiclient/real: " + msg
}

func (e *httpError) Unwrap() error { return e.base }

func statusOf(err error) int {
	var he *httpError
	if errors.As(err, &he) {
		return he.status
	}
	return 0
}

func redactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "<url>"
	}
	u.RawQuery = ""
	return u.String()
}

func statusError(status int, rawURL string, body []byte) error {
	snippet := ""
	if len(body) > 0 && len(body) < 300 && (body[0] == '{' || body[0] == '[') {
		snippet = string(body)
	}
	he := &httpError{status: status, url: rawURL, body: snippet}
	switch {
	case status == http.StatusTooManyRequests || status == 503:
		he.base = apiclient.ErrRateLimited
	case status == 401 || status == 421 || status == 423:
		he.base = apiclient.ErrSessionExpired
	case status == http.StatusForbidden:
		he.base = apiclient.ErrInvalidCredentials
	case status == http.StatusNotFound:
		he.base = apiclient.ErrNotFound
	case status == 450 || status >= 500:
		he.base = apiclient.ErrTransient
	}
	return he
}

// request is one HTTP call. body is JSON-encoded unless it is an
// io.Reader, which is streamed as-is.
type request struct {
	method   string
	url      string
	body     any
	headers  map[string]string
	okStatus []int // extra statuses that are not errors (409 = "2FA required")
	noCookie bool  // content CDN requests carry no session cookies
	length   int64 // Content-Length for streamed bodies (0 = unknown)
}

// do performs req with st's cookies and folds Apple's session headers and
// Set-Cookie updates back into st. The response body is fully read.
func (c *Client) do(ctx context.Context, st *state, req request) (*http.Response, []byte, error) {
	var body io.Reader
	switch b := req.body.(type) {
	case nil:
	case io.Reader:
		body = b
	default:
		raw, err := json.Marshal(b)
		if err != nil {
			return nil, nil, fmt.Errorf("apiclient/real: encoding request: %w", err)
		}
		body = bytes.NewReader(raw)
	}
	if _, streamed := req.body.(io.Reader); !streamed {
		// API calls (not uploads) should answer quickly; a stalled
		// connection must not hold a sync for the client's 30-minute
		// transfer timeout.
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, apiCallTimeout)
		defer cancel()
	}
	hr, err := http.NewRequestWithContext(ctx, req.method, req.url, body)
	if err != nil {
		return nil, nil, fmt.Errorf("apiclient/real: building request: %w", err)
	}
	if req.length > 0 {
		hr.ContentLength = req.length
	}
	hr.Header.Set("User-Agent", userAgent)
	hr.Header.Set("Accept", "*/*")
	for k, v := range req.headers {
		hr.Header.Set(k, v)
	}
	if !req.noCookie {
		c.mu.Lock()
		if h := st.cookieHeader(hr.URL.Hostname(), time.Now()); h != "" {
			hr.Header.Set("Cookie", h)
		}
		c.mu.Unlock()
	}
	debug := os.Getenv("ISYNC_DEBUG_HTTP") != ""
	if debug {
		detail := ""
		if ids, ok := req.body.([]map[string]any); ok {
			detail = fmt.Sprintf(" (%d folders)", len(ids))
		}
		fmt.Fprintf(os.Stderr, "[isync] -> %s %s%s\n", req.method, redactURL(req.url), detail)
	}
	started := time.Now()

	resp, err := c.http.Do(hr)
	if err != nil {
		if debug {
			fmt.Fprintf(os.Stderr, "[isync] <- error after %v: %v\n", time.Since(started).Round(time.Millisecond), err)
		}
		if errors.Is(ctx.Err(), context.DeadlineExceeded) && errors.Is(err, context.DeadlineExceeded) {
			return nil, nil, fmt.Errorf("%w: no answer from %s within %v", apiclient.ErrTransient, redactURL(req.url), apiCallTimeout)
		}
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		return nil, nil, fmt.Errorf("%w: %v", apiclient.ErrTransient, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp, nil, fmt.Errorf("%w: reading response: %v", apiclient.ErrTransient, err)
	}
	if debug {
		// Never log cookie values or tokens: only counts and sizes.
		fmt.Fprintf(os.Stderr, "[isync] <- %d %s (%d bytes, %d cookies set, %v)\n", resp.StatusCode, redactURL(req.url), len(data), len(resp.Cookies()), time.Since(started).Round(time.Millisecond))
	}

	if !req.noCookie {
		c.mu.Lock()
		changed := st.mergeCookies(hr.URL.Hostname(), resp.Cookies(), time.Now())
		for header, field := range map[string]*string{
			"X-Apple-ID-Session-Id":      &st.SessionID,
			"scnt":                       &st.SCNT,
			"X-Apple-Session-Token":      &st.SessionToken,
			"X-Apple-TwoSV-Trust-Token":  &st.TrustToken,
			"X-Apple-ID-Account-Country": &st.AccountCountry,
			"X-Apple-Auth-Attributes":    &st.AuthAttributes,
		} {
			if v := resp.Header.Get(header); v != "" && *field != v {
				*field = v
				changed = true
			}
		}
		live := c.live == st
		c.mu.Unlock()
		if changed && live {
			c.export(st)
		}
	}

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return resp, data, nil
	}
	for _, ok := range req.okStatus {
		if resp.StatusCode == ok {
			return resp, data, nil
		}
	}
	return resp, data, statusError(resp.StatusCode, req.url, data)
}

// webHeaders are sent to setup.icloud.com and the drivews/docws services.
func (c *Client) webHeaders() map[string]string {
	return map[string]string{
		"Content-Type": "application/json",
		"Origin":       c.homeRoot,
		"Referer":      c.homeRoot + "/",
	}
}

// authHeaders are sent to idmsa.apple.com (rclone's getSRPAuthHeaders).
// Apple answers signin/init with a 404 page unless Origin, Referer and
// X-Apple-I-FD-Client-Info are present (verified live 2026-12-10).
func (c *Client) authHeaders(st *state) map[string]string {
	origin := strings.TrimSuffix(c.authRoot, "/appleauth/auth")
	frame := "auth-" + st.ClientID
	h := map[string]string{
		"Accept":                           "application/json",
		"Content-Type":                     "application/json",
		"Origin":                           origin,
		"Referer":                          origin + "/",
		"X-Apple-Widget-Key":               appleWidgetKey,
		"X-Apple-OAuth-Client-Id":          appleWidgetKey,
		"X-Apple-OAuth-Client-Type":        "firstPartyAuth",
		"X-Apple-OAuth-Redirect-URI":       c.homeRoot,
		"X-Apple-OAuth-Require-Grant-Code": "true",
		"X-Apple-OAuth-Response-Mode":      "web_message",
		"X-Apple-OAuth-Response-Type":      "code",
		"X-Apple-OAuth-State":              frame,
		"X-Apple-Frame-Id":                 frame,
		"X-Requested-With":                 "XMLHttpRequest",
		"X-Apple-Mandate-Security-Upgrade": "0",
		"X-Apple-I-Require-UE":             "true",
		"X-Apple-I-FD-Client-Info":         `{"U":"` + userAgent + `","L":"en-US","Z":"GMT+01:00","V":"1.1","F":""}`,
	}
	c.mu.Lock()
	if st.AuthAttributes != "" {
		h["X-Apple-Auth-Attributes"] = st.AuthAttributes
	}
	if st.SCNT != "" {
		h["scnt"] = st.SCNT
	}
	if st.SessionID != "" {
		h["X-Apple-ID-Session-Id"] = st.SessionID
	}
	c.mu.Unlock()
	return h
}

// driveCall performs an authenticated setup/drivews/docws request. On a
// session-expiry status it refreshes the session once and retries, unless
// the body is a stream that cannot be replayed.
func (c *Client) driveCall(ctx context.Context, st *state, req request) ([]byte, error) {
	if req.headers == nil {
		req.headers = c.webHeaders()
	}
	_, data, err := c.do(ctx, st, req)
	if err == nil || !errors.Is(err, apiclient.ErrSessionExpired) {
		return data, err
	}
	if s, ok := req.body.(io.Seeker); ok {
		if _, serr := s.Seek(0, io.SeekStart); serr != nil {
			return nil, err
		}
	} else if _, stream := req.body.(io.Reader); stream {
		return nil, err
	}
	if rerr := c.refresh(ctx, st); rerr != nil {
		return nil, rerr
	}
	_, data, err = c.do(ctx, st, req)
	return data, err
}
