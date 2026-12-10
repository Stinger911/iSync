// Package appletest is an HTTP stand-in for the parts of Apple's iCloud web
// API that internal/apiclient/real uses: idmsa sign-in (with real SRP-6a
// verification and 2FA), setup.icloud.com account endpoints, and the
// drivews/docws iCloud Drive services, including app-library zones.
//
// It mimics behaviours that broke earlier versions of iSync: idmsa answers
// 404 without the browser headers, Drive answers 421 without valid
// cookies, and committing a file whose name exists creates "name 2".
package appletest

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/pbkdf2"
)

// Options configure the fake account.
type Options struct {
	AppleID  string
	Password string
	// TwoFactorCode, when set, makes sign-in require 2FA with this code
	// (trusted-device push). SMSCode is accepted via SMS.
	TwoFactorCode string
	SMSCode       string
	// AcceptedCodeAs409 mimics idmsa since mid-2026: an accepted code is
	// answered with 409 plus a session token.
	AcceptedCodeAs409 bool
	// PCSRequired turns on Advanced Data Protection: Drive needs the PCS
	// cookie, granted on the second requestPCS call ("device approval").
	PCSRequired bool
}

type node struct {
	drivewsid, docwsid, zone string
	name, ext, typ           string
	parent                   string // parent drivewsid
	content                  []byte
	mtime                    time.Time
	etag                     string
}

// Server is the fake. Create with New; Close when done.
type Server struct {
	*httptest.Server
	opts Options

	mu           sync.Mutex
	log          []string
	scnt         string
	sessionID    string
	srpB         *big.Int
	srpb         *big.Int
	srpA         *big.Int
	srpSalt      []byte
	srpIter      int
	authed       bool // password proof accepted
	codeOK       bool
	sessionToken string
	trustToken   string
	webToken     string
	pcsCalls     int
	pcsGranted   bool
	nodes        map[string]*node // by drivewsid
	uploads      map[string][]byte
	contentURLs  map[string]string // token -> drivewsid
	seq          int
	links        map[string][]string // extra children by parent drivewsid (LinkFolder)
	PushRequests int
	SMSRequests  int
}

const cloudDocs = "com.apple.CloudDocs"

// New starts the fake with an empty iCloud Drive plus an "Obsidian" app
// library (zone iCloud.md.obsidian).
func New(opts Options) *Server {
	s := &Server{
		opts:        opts,
		nodes:       map[string]*node{},
		uploads:     map[string][]byte{},
		contentURLs: map[string]string{},
	}
	root := &node{drivewsid: "FOLDER::" + cloudDocs + "::root", docwsid: "root", zone: cloudDocs, typ: "FOLDER"}
	s.nodes[root.drivewsid] = root
	lib := &node{drivewsid: "FOLDER::iCloud.md.obsidian::documents", docwsid: "documents", zone: "iCloud.md.obsidian", name: "Obsidian", typ: "APP_LIBRARY", parent: root.drivewsid}
	s.nodes[lib.drivewsid] = lib
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	return s
}

// AuthRoot, SetupRoot and HomeRoot are the endpoint roots for the client.
func (s *Server) AuthRoot() string  { return s.URL + "/appleauth/auth" }
func (s *Server) SetupRoot() string { return s.URL + "/setup/ws/1" }
func (s *Server) HomeRoot() string  { return s.URL }

// Log returns "METHOD /path" for every request so far.
func (s *Server) Log() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.log...)
}

// ExpireWebCookies invalidates the iCloud web cookie, as Apple does after
// a while; the session token still works for accountLogin.
func (s *Server) ExpireWebCookies() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.webToken = "expired-" + s.newID()
}

// RevokeSession invalidates everything; the user must log in again.
func (s *Server) RevokeSession() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.webToken = "revoked-" + s.newID()
	s.sessionToken = "revoked-" + s.newID()
}

func (s *Server) newID() string {
	s.seq++
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return fmt.Sprintf("%X-%d", b, s.seq)
}

// --- Drive model helpers (exported for tests) ---

func (s *Server) lookup(p string) *node {
	p = path.Clean("/" + p)
	cur := s.nodes["FOLDER::"+cloudDocs+"::root"]
	if p == "/" {
		return cur
	}
	for _, part := range strings.Split(strings.TrimPrefix(p, "/"), "/") {
		var next *node
		for _, n := range s.nodes {
			if n.parent == cur.drivewsid && n.fullName() == part {
				next = n
				break
			}
		}
		if next == nil {
			return nil
		}
		cur = next
	}
	return cur
}

func (n *node) fullName() string {
	if n.ext != "" {
		return n.name + "." + n.ext
	}
	return n.name
}

func (n *node) isFolder() bool { return n.typ != "FILE" }

func splitName(name string) (string, string) {
	i := strings.LastIndex(name, ".")
	if i <= 0 {
		return name, ""
	}
	return name[:i], name[i+1:]
}

// PutFile creates or replaces a file at a display path such as
// "/Obsidian/Vault/note.md" (folders created as needed).
func (s *Server) PutFile(p string, content []byte, mtime time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	dir, name := path.Split(path.Clean("/" + p))
	parent := s.mkdirLocked(dir)
	if old := s.childLocked(parent, name); old != nil {
		delete(s.nodes, old.drivewsid)
	}
	s.addFileLocked(parent, name, content, mtime)
}

// File returns the content at a display path.
func (s *Server) File(p string) ([]byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := s.lookup(p)
	if n == nil || n.isFolder() {
		return nil, false
	}
	return append([]byte(nil), n.content...), true
}

// Names lists child names of a folder at a display path, sorted.
func (s *Server) Names(p string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := s.lookup(p)
	if n == nil {
		return nil
	}
	var out []string
	for _, c := range s.nodes {
		if c.parent == n.drivewsid {
			out = append(out, c.fullName())
		}
	}
	sort.Strings(out)
	return out
}

// Mtime returns the stored modification time at a display path.
func (s *Server) Mtime(p string) time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	if n := s.lookup(p); n != nil {
		return n.mtime
	}
	return time.Time{}
}

func (s *Server) mkdirLocked(dir string) *node {
	dir = path.Clean("/" + dir)
	cur := s.nodes["FOLDER::"+cloudDocs+"::root"]
	if dir == "/" {
		return cur
	}
	for _, part := range strings.Split(strings.TrimPrefix(dir, "/"), "/") {
		next := s.childLocked(cur, part)
		if next == nil {
			next = s.addFolderLocked(cur, part)
		}
		cur = next
	}
	return cur
}

func (s *Server) childLocked(parent *node, name string) *node {
	for _, n := range s.nodes {
		if n.parent == parent.drivewsid && n.fullName() == name {
			return n
		}
	}
	return nil
}

func (s *Server) addFolderLocked(parent *node, name string) *node {
	id := s.newID()
	n := &node{drivewsid: "FOLDER::" + parent.zone + "::" + id, docwsid: id, zone: parent.zone, name: name, typ: "FOLDER", parent: parent.drivewsid, etag: s.newEtag()}
	s.nodes[n.drivewsid] = n
	return n
}

func (s *Server) addFileLocked(parent *node, name string, content []byte, mtime time.Time) *node {
	id := s.newID()
	base, ext := splitName(name)
	n := &node{drivewsid: "FILE::" + parent.zone + "::" + id, docwsid: id, zone: parent.zone, name: base, ext: ext, typ: "FILE",
		parent: parent.drivewsid, content: content, mtime: mtime.UTC().Truncate(time.Second), etag: s.newEtag()}
	s.nodes[n.drivewsid] = n
	return n
}

// LinkFolder makes the folder at target also appear as a child of the
// folder at into, so listings can contain a loop (as seen with some real
// iCloud trees).
func (s *Server) LinkFolder(target, into string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, in := s.lookup(target), s.lookup(into)
	if t == nil || in == nil {
		panic("appletest: LinkFolder: no such folder")
	}
	if s.links == nil {
		s.links = map[string][]string{}
	}
	s.links[in.drivewsid] = append(s.links[in.drivewsid], t.drivewsid)
}

func (s *Server) newEtag() string {
	s.seq++
	return fmt.Sprintf("%x::%x", s.seq, s.seq+1)
}

func (s *Server) nodeJSON(n *node, withItems bool) map[string]any {
	m := map[string]any{
		"drivewsid": n.drivewsid, "docwsid": n.docwsid, "zone": n.zone, "name": n.name,
		"type": n.typ, "etag": n.etag, "parentId": n.parent,
	}
	if n.ext != "" {
		m["extension"] = n.ext
	}
	if !n.isFolder() {
		m["size"] = len(n.content)
		m["dateModified"] = n.mtime.Format(time.RFC3339)
	}
	if withItems {
		items := []map[string]any{}
		var kids []*node
		for _, c := range s.nodes {
			if c.parent == n.drivewsid {
				kids = append(kids, c)
			}
		}
		for _, id := range s.links[n.drivewsid] {
			if c, ok := s.nodes[id]; ok {
				kids = append(kids, c)
			}
		}
		sort.Slice(kids, func(i, j int) bool { return kids[i].fullName() < kids[j].fullName() })
		for _, c := range kids {
			items = append(items, s.nodeJSON(c, false))
		}
		m["items"] = items
	}
	return m
}

// --- HTTP ---

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func notFoundPage(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/html")
	w.WriteHeader(http.StatusNotFound)
	_, _ = io.WriteString(w, "<!DOCTYPE html><html><body>Apple - Page Not Found</body></html>")
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.log = append(s.log, r.Method+" "+r.URL.Path)
	s.mu.Unlock()

	switch {
	case strings.HasPrefix(r.URL.Path, "/appleauth/auth"):
		s.serveAuth(w, r, strings.TrimPrefix(r.URL.Path, "/appleauth/auth"))
	case strings.HasPrefix(r.URL.Path, "/setup/ws/1/"):
		s.serveSetup(w, r, strings.TrimPrefix(r.URL.Path, "/setup/ws/1"))
	case strings.HasPrefix(r.URL.Path, "/drivews/"):
		if !s.webAuthorized(w, r) {
			return
		}
		s.serveDrivews(w, r, strings.TrimPrefix(r.URL.Path, "/drivews"))
	case strings.HasPrefix(r.URL.Path, "/docws/"):
		if !s.webAuthorized(w, r) {
			return
		}
		s.serveDocws(w, r, strings.TrimPrefix(r.URL.Path, "/docws"))
	case strings.HasPrefix(r.URL.Path, "/content/"):
		s.serveContent(w, r)
	case strings.HasPrefix(r.URL.Path, "/upload/"):
		s.serveUpload(w, r)
	case strings.HasPrefix(r.URL.Path, "/_test/"):
		s.serveControl(w, r)
	default:
		notFoundPage(w)
	}
}

// serveControl lets out-of-process tests (scripts/e2e.sh) inspect and
// change the fake Drive: /_test/file, /_test/put, /_test/names,
// /_test/delete, /_test/expire, /_test/revoke.
func (s *Server) serveControl(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Query().Get("path")
	switch strings.TrimPrefix(r.URL.Path, "/_test/") {
	case "file":
		data, ok := s.File(p)
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write(data)
	case "put":
		data, _ := io.ReadAll(r.Body)
		mt := time.Now()
		if v := r.URL.Query().Get("mtime"); v != "" {
			if sec, err := strconv.ParseInt(v, 10, 64); err == nil {
				mt = time.Unix(sec, 0)
			}
		}
		s.PutFile(p, data, mt)
	case "names":
		_, _ = io.WriteString(w, strings.Join(s.Names(p), "\n"))
	case "delete":
		s.mu.Lock()
		if n := s.lookup(p); n != nil {
			s.removeLocked(n)
		}
		s.mu.Unlock()
	case "expire":
		s.ExpireWebCookies()
	case "revoke":
		s.RevokeSession()
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// browserHeadersOK enforces what real idmsa checks (verified live: without
// these, signin/init answers a 404 HTML page).
func browserHeadersOK(r *http.Request) bool {
	return r.Header.Get("Origin") != "" && r.Header.Get("Referer") != "" &&
		r.Header.Get("X-Apple-I-FD-Client-Info") != "" && r.Header.Get("X-Apple-Widget-Key") != ""
}

func (s *Server) serveAuth(w http.ResponseWriter, r *http.Request, p string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if p == "/authorize/signin" && r.Method == http.MethodGet {
		s.scnt, s.sessionID = "scnt-"+s.newID(), "sid-"+s.newID()
		w.Header().Set("scnt", s.scnt)
		w.Header().Set("X-Apple-ID-Session-Id", s.sessionID)
		w.Header().Set("X-Apple-Auth-Attributes", "attrs-1")
		http.SetCookie(w, &http.Cookie{Name: "aasp", Value: "aasp-" + s.newID(), Path: "/"})
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "<html>sign in</html>")
		return
	}
	if !browserHeadersOK(r) {
		notFoundPage(w)
		return
	}
	if p != "/federate" && (r.Header.Get("scnt") != s.scnt || r.Header.Get("X-Apple-ID-Session-Id") != s.sessionID) {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "bad scnt/session"})
		return
	}
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)

	switch {
	case p == "/federate" && r.Method == http.MethodPost:
		writeJSON(w, 200, map[string]any{"federated": false, "showFederatedIdpConfirmation": false})
	case p == "/signin/init" && r.Method == http.MethodPost:
		if !strings.EqualFold(fmt.Sprint(body["accountName"]), s.opts.AppleID) {
			writeJSON(w, http.StatusBadRequest, map[string]any{"serviceErrors": []any{map[string]string{"code": "-20101"}}})
			return
		}
		aRaw, _ := base64.StdEncoding.DecodeString(fmt.Sprint(body["a"]))
		s.srpA = new(big.Int).SetBytes(aRaw)
		s.srpSalt = []byte("fake-salt-" + s.opts.AppleID)
		s.srpIter = 1000
		bb := make([]byte, 32)
		_, _ = rand.Read(bb)
		s.srpb = new(big.Int).SetBytes(bb)
		v := s.verifier()
		gb := new(big.Int).Exp(srpG, s.srpb, srpN)
		s.srpB = new(big.Int).Mod(new(big.Int).Add(new(big.Int).Mul(srpK(), v), gb), srpN)
		writeJSON(w, 200, map[string]any{
			"iteration": s.srpIter, "salt": base64.StdEncoding.EncodeToString(s.srpSalt), "protocol": "s2k",
			"b": base64.StdEncoding.EncodeToString(pad(s.srpB)), "c": "c-" + s.newID(),
		})
	case p == "/signin/complete" && r.Method == http.MethodPost:
		m1, _ := base64.StdEncoding.DecodeString(fmt.Sprint(body["m1"]))
		if s.srpB == nil || hex.EncodeToString(m1) != hex.EncodeToString(s.expectedM1()) {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"serviceErrors": []any{map[string]string{"code": "-20101", "message": "Your Apple ID or password was incorrect."}}})
			return
		}
		s.authed = true
		s.sessionToken = "st-" + s.newID()
		w.Header().Set("X-Apple-Session-Token", s.sessionToken)
		if s.opts.TwoFactorCode != "" {
			writeJSON(w, http.StatusConflict, map[string]any{"authType": "hsa2"})
			return
		}
		writeJSON(w, 200, map[string]any{"authType": "non-sa"})
	case p == "" && r.Method == http.MethodGet:
		writeJSON(w, 200, map[string]any{"phoneNumberVerification": map[string]any{
			"trustedPhoneNumbers": []any{map[string]any{"id": 2, "numberWithDialCode": "+48 ••• ••• •79", "pushMode": "sms"}},
			"hsa2Account":         true,
		}})
	case p == "/verify/trusteddevice/securitycode" && r.Method == http.MethodPut:
		s.PushRequests++
		w.WriteHeader(http.StatusAccepted)
	case p == "/verify/phone" && r.Method == http.MethodPut:
		s.SMSRequests++
		writeJSON(w, 200, map[string]any{"trustedPhoneNumber": map[string]any{"id": 2}})
	case (p == "/verify/trusteddevice/securitycode" || p == "/verify/phone/securitycode") && r.Method == http.MethodPost:
		want := s.opts.TwoFactorCode
		if p == "/verify/phone/securitycode" {
			want = s.opts.SMSCode
		}
		sc, _ := body["securityCode"].(map[string]any)
		if !s.authed || want == "" || fmt.Sprint(sc["code"]) != want {
			writeJSON(w, http.StatusBadRequest, map[string]any{"service_errors": []any{map[string]string{"code": "-21669", "message": "Incorrect verification code."}}})
			return
		}
		s.codeOK = true
		s.sessionToken = "st2-" + s.newID()
		w.Header().Set("X-Apple-Session-Token", s.sessionToken)
		if s.opts.AcceptedCodeAs409 {
			writeJSON(w, http.StatusConflict, map[string]any{"securityCode": map[string]any{"valid": true}})
			return
		}
		w.WriteHeader(http.StatusNoContent)
	case p == "/2sv/trust" && r.Method == http.MethodGet:
		if !s.codeOK {
			writeJSON(w, http.StatusUnauthorized, map[string]any{})
			return
		}
		s.sessionToken = "st3-" + s.newID()
		s.trustToken = "tt-" + s.newID()
		w.Header().Set("X-Apple-Session-Token", s.sessionToken)
		w.Header().Set("X-Apple-TwoSV-Trust-Token", s.trustToken)
		w.WriteHeader(http.StatusNoContent)
	default:
		notFoundPage(w)
	}
}

func (s *Server) accountJSON() map[string]any {
	return map[string]any{
		"dsInfo":               map[string]any{"dsid": "1945194349", "hsaVersion": 2},
		"hsaChallengeRequired": false,
		"hsaTrustedBrowser":    true,
		"webservices": map[string]any{
			"drivews": map[string]any{"url": s.URL + "/drivews", "status": "active", "pcsRequired": s.opts.PCSRequired},
			"docws":   map[string]any{"url": s.URL + "/docws", "status": "active", "pcsRequired": s.opts.PCSRequired},
		},
	}
}

func (s *Server) issueWebCookie(w http.ResponseWriter) {
	s.webToken = "wt-" + s.newID()
	http.SetCookie(w, &http.Cookie{Name: "X-APPLE-WEBAUTH-TOKEN", Value: s.webToken, Path: "/", MaxAge: 3600})
	http.SetCookie(w, &http.Cookie{Name: "X-APPLE-WEBAUTH-VALIDATE", Value: "v=1:t=" + s.webToken, Path: "/"})
}

func (s *Server) serveSetup(w http.ResponseWriter, r *http.Request, p string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r.Header.Get("Origin") == "" {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "missing origin"})
		return
	}
	switch p {
	case "/accountLogin":
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if s.sessionToken == "" || fmt.Sprint(body["dsWebAuthToken"]) != s.sessionToken {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "invalid token"})
			return
		}
		info := s.accountJSON()
		if s.opts.TwoFactorCode != "" && !s.codeOK && fmt.Sprint(body["trustToken"]) != s.trustToken {
			info["hsaChallengeRequired"] = true
			info["hsaTrustedBrowser"] = false
		}
		s.issueWebCookie(w)
		writeJSON(w, 200, info)
	case "/validate":
		if c, err := r.Cookie("X-APPLE-WEBAUTH-TOKEN"); err != nil || c.Value != s.webToken {
			writeJSON(w, 421, map[string]any{"error": "Misdirected Request"})
			return
		}
		writeJSON(w, 200, s.accountJSON())
	case "/requestPCS":
		if c, err := r.Cookie("X-APPLE-WEBAUTH-TOKEN"); err != nil || c.Value != s.webToken {
			writeJSON(w, 421, map[string]any{})
			return
		}
		s.pcsCalls++
		if s.pcsCalls < 2 {
			writeJSON(w, 200, map[string]any{"status": "failure", "message": "Requested the device to upload cookies."})
			return
		}
		s.pcsGranted = true
		http.SetCookie(w, &http.Cookie{Name: "X-APPLE-WEBAUTH-PCS-Documents", Value: "pcs-" + s.newID(), Path: "/"})
		writeJSON(w, 200, map[string]any{"status": "success"})
	default:
		notFoundPage(w)
	}
}

func (s *Server) webAuthorized(w http.ResponseWriter, r *http.Request) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, err := r.Cookie("X-APPLE-WEBAUTH-TOKEN")
	if err != nil || c.Value == "" || c.Value != s.webToken {
		writeJSON(w, 421, map[string]any{"error": "Misdirected Request"})
		return false
	}
	if s.opts.PCSRequired {
		if _, err := r.Cookie("X-APPLE-WEBAUTH-PCS-Documents"); err != nil {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "PCS required"})
			return false
		}
	}
	return true
}

func (s *Server) serveDrivews(w http.ResponseWriter, r *http.Request, p string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch p {
	case "/retrieveItemDetailsInFolders":
		var req []map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		out := []map[string]any{}
		for _, q := range req {
			id := fmt.Sprint(q["drivewsid"])
			n, ok := s.nodes[id]
			if !ok || !n.isFolder() {
				out = append(out, map[string]any{"drivewsid": id, "status": "ID_INVALID"})
				continue
			}
			out = append(out, s.nodeJSON(n, true))
		}
		writeJSON(w, 200, out)
	case "/createFolders":
		var req struct {
			Dest    string `json:"destinationDrivewsId"`
			Folders []struct {
				Name string `json:"name"`
			} `json:"folders"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		parent, ok := s.nodes[req.Dest]
		if !ok || len(req.Folders) != 1 {
			writeJSON(w, http.StatusBadRequest, map[string]any{})
			return
		}
		n := s.addFolderLocked(parent, req.Folders[0].Name)
		writeJSON(w, 200, map[string]any{"destinationDrivewsId": req.Dest, "folders": []any{s.nodeJSON(n, false)}})
	case "/moveItemsToTrash":
		var req struct {
			Items []struct {
				Drivewsid string `json:"drivewsid"`
				Etag      string `json:"etag"`
			} `json:"items"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		var res []map[string]any
		for _, it := range req.Items {
			n, ok := s.nodes[it.Drivewsid]
			switch {
			case !ok:
				res = append(res, map[string]any{"drivewsid": it.Drivewsid, "status": "ID_INVALID"})
			case it.Etag != n.etag:
				res = append(res, map[string]any{"drivewsid": it.Drivewsid, "status": "ETAG_CONFLICT", "etag": n.etag})
			default:
				s.removeLocked(n)
				res = append(res, map[string]any{"drivewsid": it.Drivewsid, "status": "OK"})
			}
		}
		writeJSON(w, 200, map[string]any{"items": res})
	default:
		notFoundPage(w)
	}
}

func (s *Server) removeLocked(n *node) {
	for _, c := range s.nodes {
		if c.parent == n.drivewsid {
			s.removeLocked(c)
		}
	}
	delete(s.nodes, n.drivewsid)
}

func (s *Server) serveDocws(w http.ResponseWriter, r *http.Request, p string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	parts := strings.Split(strings.TrimPrefix(p, "/"), "/") // ws/<zone>/<op...>
	if len(parts) < 4 || parts[0] != "ws" {
		notFoundPage(w)
		return
	}
	zone, op := parts[1], strings.Join(parts[2:], "/")
	switch op {
	case "download/by_id":
		docID := r.URL.Query().Get("document_id")
		for _, n := range s.nodes {
			if n.docwsid == docID && n.zone == zone && !n.isFolder() {
				tok := "c" + s.newID()
				s.contentURLs[tok] = n.drivewsid
				writeJSON(w, 200, map[string]any{"document_id": docID, "data_token": map[string]any{"url": s.URL + "/content/" + tok}})
				return
			}
		}
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "no such document in zone " + zone})
	case "upload/web":
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		id := s.newID()
		s.uploads[id] = nil
		writeJSON(w, 200, []any{map[string]any{"document_id": id, "url": s.URL + "/upload/" + id + "?zone=" + zone}})
	case "update/documents":
		var req struct {
			DocumentID string `json:"document_id"`
			Path       struct {
				Start string `json:"starting_document_id"`
				Path  string `json:"path"`
			} `json:"path"`
			Data struct {
				Signature string `json:"signature"`
			} `json:"data"`
			Mtime int64 `json:"mtime"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		content, ok := s.uploads[req.Data.Signature]
		if !ok {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "unknown upload"})
			return
		}
		var parent *node
		for _, n := range s.nodes {
			if n.isFolder() && n.zone == zone && n.docwsid == req.Path.Start {
				parent = n
			}
		}
		if parent == nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"status": map[string]any{"status_code": 400, "error_message": "parent not found in zone " + zone}})
			return
		}
		name := req.Path.Path
		if s.childLocked(parent, name) != nil { // allow_conflict: Apple keeps both
			b, e := splitName(name)
			name = b + " 2"
			if e != "" {
				name += "." + e
			}
		}
		n := s.addFileLocked(parent, name, content, time.UnixMilli(req.Mtime))
		delete(s.uploads, req.Data.Signature)
		writeJSON(w, 200, map[string]any{"results": []any{map[string]any{"status": map[string]any{"status_code": 0}, "document": map[string]any{"document_id": n.docwsid, "etag": n.etag}}}})
	default:
		notFoundPage(w)
	}
}

func (s *Server) serveContent(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id, ok := s.contentURLs[strings.TrimPrefix(r.URL.Path, "/content/")]
	n := s.nodes[id]
	if !ok || n == nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(n.content)))
	_, _ = w.Write(n.content)
}

func (s *Server) serveUpload(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/upload/")
	if r.ContentLength < 0 {
		writeJSON(w, http.StatusLengthRequired, map[string]any{"error": "length required"})
		return
	}
	_, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	mr := multipart.NewReader(r.Body, params["boundary"])
	part, err := mr.NextPart()
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	data, err := io.ReadAll(part)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.uploads[id]; !ok {
		writeJSON(w, http.StatusNotFound, map[string]any{})
		return
	}
	s.uploads[id] = data
	sum := sha256.Sum256(data)
	writeJSON(w, 200, map[string]any{"singleFile": map[string]any{
		"fileChecksum": id, "wrappingKey": "wk", "referenceChecksum": hex.EncodeToString(sum[:8]),
		"size": len(data), "receipt": "r-" + id,
	}})
}

// --- SRP-6a server side (RFC 5054 2048-bit group, Apple's variants) ---

var (
	srpN, _ = new(big.Int).SetString(""+
		"AC6BDB41324A9A9BF166DE5E1389582FAF72B6651987EE07FC3192943DB56050"+
		"A37329CBB4A099ED8193E0757767A13DD52312AB4B03310DCD7F48A9DA04FD50"+
		"E8083969EDB767B0CF6095179A163AB3661A05FBD5FAAAE82918A9962F0B93B8"+
		"55F97993EC975EEAA80D740ADBF4FF747359D041D5C33EA71D281E446B14773B"+
		"CA97B43A23FB801676BD207A436C6481F1D2B9078717461A5B9D32E688F87748"+
		"544523B524B0D57D5EA77A2775D2ECFA032CFBDBF52FB37861602790"+
		"04E57AE6AF874E7303CE53299CCC041C7BC308D82A5698F3A8D0C38271AE35F8"+
		"E9DBFBB694B5C803D89F7AE435DE236D525F54759B65E372FCD68EF20FA7111F"+
		"9E4AFF73", 16)
	srpG = big.NewInt(2)
)

func pad(n *big.Int) []byte {
	b := n.Bytes()
	if len(b) >= 256 {
		return b
	}
	out := make([]byte, 256)
	copy(out[256-len(b):], b)
	return out
}

func h(parts ...[]byte) []byte {
	d := sha256.New()
	for _, p := range parts {
		d.Write(p)
	}
	return d.Sum(nil)
}

func srpK() *big.Int { return new(big.Int).SetBytes(h(srpN.Bytes(), pad(srpG))) }

func (s *Server) x() *big.Int {
	pw := sha256.Sum256([]byte(s.opts.Password))
	key := pbkdf2.Key(pw[:], s.srpSalt, s.srpIter, 32, sha256.New)
	return new(big.Int).SetBytes(h(s.srpSalt, h([]byte(":"), key)))
}

func (s *Server) verifier() *big.Int { return new(big.Int).Exp(srpG, s.x(), srpN) }

func (s *Server) expectedM1() []byte {
	u := new(big.Int).SetBytes(h(pad(s.srpA), pad(s.srpB)))
	v := s.verifier()
	S := new(big.Int).Exp(new(big.Int).Mul(s.srpA, new(big.Int).Exp(v, u, srpN)), s.srpb, srpN)
	K := h(pad(S))
	hg, hn := h(pad(srpG)), h(srpN.Bytes())
	xor := make([]byte, len(hg))
	for i := range xor {
		xor[i] = hg[i] ^ hn[i]
	}
	return h(xor, h([]byte(strings.ToLower(s.opts.AppleID))), s.srpSalt, pad(s.srpA), pad(s.srpB), K)
}
