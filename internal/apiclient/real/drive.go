package real

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/textproto"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/Stinger911/iSync/internal/apiclient"
)

const (
	cloudDocsZone = "com.apple.CloudDocs"
	rootDrivewsID = "FOLDER::" + cloudDocsZone + "::root"
	walkBatch     = 20 // folders per retrieveItemDetailsInFolders call
)

// driveNode is an item as returned by drivews retrieveItemDetailsInFolders.
type driveNode struct {
	DrivewsID    string      `json:"drivewsid"`
	Docwsid      string      `json:"docwsid"`
	Zone         string      `json:"zone"`
	Name         string      `json:"name"`
	Extension    string      `json:"extension"`
	Type         string      `json:"type"` // FILE, FOLDER, APP_LIBRARY, APP_CONTAINER
	Etag         string      `json:"etag"`
	Size         int64       `json:"size"`
	DateModified string      `json:"dateModified"`
	Status       string      `json:"status"` // set on lookup failures, e.g. ID_INVALID
	Items        []driveNode `json:"items"`
}

var rootNode = driveNode{DrivewsID: rootDrivewsID, Docwsid: "root", Zone: cloudDocsZone, Type: "FOLDER"}

func (n driveNode) fullName() string {
	if n.Extension != "" {
		return n.Name + "." + n.Extension
	}
	return n.Name
}

func (n driveNode) isFolder() bool {
	switch strings.ToUpper(n.Type) {
	case "FOLDER", "APP_LIBRARY", "APP_CONTAINER":
		return true
	}
	return false
}

func (n driveNode) zone() string {
	if n.Zone != "" {
		return n.Zone
	}
	if parts := strings.SplitN(n.DrivewsID, "::", 3); len(parts) == 3 && parts[1] != "" {
		return parts[1]
	}
	return cloudDocsZone
}

func (n driveNode) modTime() time.Time {
	t, err := time.Parse(time.RFC3339, n.DateModified)
	if err != nil {
		return time.Time{}
	}
	return t.UTC()
}

func (n driveNode) identity() driveNode {
	n.Items = nil
	return n
}

func (n driveNode) item(p string) apiclient.Item {
	return apiclient.Item{Path: p, IsDir: n.isFolder(), Size: n.Size, ModifiedTime: n.modTime(), ETag: n.Etag}
}

func cleanPath(p string) string { return path.Clean("/" + p) }

// ready returns the live state for session, refreshing it first if it
// lacks the Drive endpoints (e.g. an imported session).
func (c *Client) ready(ctx context.Context, session apiclient.Session) (*state, error) {
	st, err := c.use(session)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	missing := st.ServiceRoot == "" || st.DocumentRoot == ""
	c.mu.Unlock()
	if missing {
		if err := c.refresh(ctx, st); err != nil {
			return nil, err
		}
	}
	return st, nil
}

func (c *Client) roots(st *state) (drivews, docws string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return st.ServiceRoot, st.DocumentRoot
}

// getNodes fetches folders by drivewsid. Folders Apple reports as invalid
// or missing are absent from the result.
func (c *Client) getNodes(ctx context.Context, st *state, ids []string) (map[string]driveNode, error) {
	body := make([]map[string]any, 0, len(ids))
	for _, id := range ids {
		body = append(body, map[string]any{"drivewsid": id, "partialData": false})
	}
	drivews, _ := c.roots(st)
	raw, err := c.driveCall(ctx, st, request{method: http.MethodPost, url: drivews + "/retrieveItemDetailsInFolders", body: body})
	if err != nil {
		return nil, fmt.Errorf("apiclient/real: retrieveItemDetailsInFolders: %w", err)
	}
	var nodes []driveNode
	if err := json.Unmarshal(raw, &nodes); err != nil {
		return nil, fmt.Errorf("apiclient/real: decoding folder details: %w", err)
	}
	out := make(map[string]driveNode, len(nodes))
	for _, n := range nodes {
		if n.Status != "" && n.Status != "OK" {
			continue
		}
		out[n.DrivewsID] = n
	}
	return out, nil
}

func (c *Client) children(ctx context.Context, st *state, folder driveNode) ([]driveNode, error) {
	nodes, err := c.getNodes(ctx, st, []string{folder.DrivewsID})
	if err != nil {
		return nil, err
	}
	n, ok := nodes[folder.DrivewsID]
	if !ok {
		return nil, apiclient.ErrNotFound
	}
	return n.Items, nil
}

func (c *Client) cached(p string) (driveNode, bool) {
	if p == "/" {
		return rootNode, true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	n, ok := c.folders[p]
	return n, ok
}

func (c *Client) remember(p string, n driveNode) {
	if p == "/" || !n.isFolder() {
		return
	}
	c.mu.Lock()
	c.folders[p] = n.identity()
	c.mu.Unlock()
}

// forget drops p and everything below it from the folder cache.
func (c *Client) forget(p string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for k := range c.folders {
		if k == p || strings.HasPrefix(k, p+"/") {
			delete(c.folders, k)
		}
	}
}

// matchChild finds name among a folder's children. At the Drive root a
// Mac container directory name (e.g. "iCloud~md~obsidian", as seen under
// ~/Library/Mobile Documents) also matches the app library in zone
// "iCloud.md.obsidian".
func matchChild(parent driveNode, kids []driveNode, name string, wantFolder bool) (driveNode, bool) {
	for _, k := range kids {
		if k.fullName() == name && (!wantFolder || k.isFolder()) {
			return k, true
		}
	}
	if wantFolder && parent.DrivewsID == rootDrivewsID && strings.Contains(name, "~") {
		zone := strings.ReplaceAll(name, "~", ".")
		for _, k := range kids {
			if strings.EqualFold(k.Type, "APP_LIBRARY") && strings.EqualFold(k.zone(), zone) {
				return k, true
			}
		}
	}
	return driveNode{}, false
}

// resolveFolder maps a path to its folder node, walking from the root and
// caching folder identities.
func (c *Client) resolveFolder(ctx context.Context, st *state, p string) (driveNode, error) {
	p = cleanPath(p)
	if n, ok := c.cached(p); ok {
		return n, nil
	}
	parentPath, name := path.Split(p)
	parent, err := c.resolveFolder(ctx, st, parentPath)
	if err != nil {
		return driveNode{}, err
	}
	kids, err := c.children(ctx, st, parent)
	if errors.Is(err, apiclient.ErrNotFound) && cleanPath(parentPath) != "/" {
		// Stale cache entry (folder moved/deleted): retry from scratch once.
		c.forget(cleanPath(parentPath))
		if parent, err = c.resolveFolder(ctx, st, parentPath); err != nil {
			return driveNode{}, err
		}
		kids, err = c.children(ctx, st, parent)
	}
	if err != nil {
		return driveNode{}, err
	}
	for _, k := range kids {
		if k.isFolder() {
			c.remember(path.Join(cleanPath(parentPath), k.fullName()), k)
		}
	}
	if n, ok := matchChild(parent, kids, name, true); ok {
		c.remember(p, n)
		return n, nil
	}
	// The Mac shows app library content under ".../<container>/Documents";
	// on the web that "Documents" level is the library itself.
	if name == "Documents" && strings.EqualFold(parent.Type, "APP_LIBRARY") {
		c.remember(p, parent)
		return parent, nil
	}
	return driveNode{}, fmt.Errorf("%w: %s", apiclient.ErrNotFound, p)
}

// resolveEntry finds the file or folder at p together with its parent.
func (c *Client) resolveEntry(ctx context.Context, st *state, p string) (node, parent driveNode, err error) {
	p = cleanPath(p)
	if p == "/" {
		return rootNode, driveNode{}, nil
	}
	parentPath, name := path.Split(p)
	parent, err = c.resolveFolder(ctx, st, parentPath)
	if err != nil {
		return driveNode{}, driveNode{}, err
	}
	kids, err := c.children(ctx, st, parent)
	if err != nil {
		return driveNode{}, driveNode{}, err
	}
	if n, ok := matchChild(parent, kids, name, false); ok {
		return n, parent, nil
	}
	if n, ok := matchChild(parent, kids, name, true); ok {
		return n, parent, nil
	}
	return driveNode{}, parent, fmt.Errorf("%w: %s", apiclient.ErrNotFound, p)
}

// List implements apiclient.Client.
func (c *Client) List(ctx context.Context, session apiclient.Session, p string) ([]apiclient.Item, error) {
	st, err := c.ready(ctx, session)
	if err != nil {
		return nil, err
	}
	p = cleanPath(p)
	folder, err := c.resolveFolder(ctx, st, p)
	if err != nil {
		return nil, err
	}
	kids, err := c.children(ctx, st, folder)
	if err != nil {
		return nil, err
	}
	items := make([]apiclient.Item, 0, len(kids))
	for _, k := range kids {
		kp := path.Join(p, k.fullName())
		c.remember(kp, k)
		items = append(items, k.item(kp))
	}
	return items, nil
}

// Walk implements apiclient.Walker with breadth-first, batched folder
// lookups: one request per walkBatch folders instead of one per folder.
func (c *Client) Walk(ctx context.Context, session apiclient.Session, root string, skip func(rel string) bool) ([]apiclient.Item, error) {
	st, err := c.ready(ctx, session)
	if err != nil {
		return nil, err
	}
	root = cleanPath(root)
	top, err := c.resolveFolder(ctx, st, root)
	if err != nil {
		return nil, err
	}
	type entry struct {
		path string
		node driveNode
	}
	var out []apiclient.Item
	queue := []entry{{root, top}}
	// Guard against Apple returning a folder inside its own subtree
	// (or the same folder under two names): each folder is listed once.
	seen := map[string]bool{top.DrivewsID: true}
	folders, files := 0, 0
	lastReport := time.Now()
	first := true
	for len(queue) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if time.Since(lastReport) > 10*time.Second {
			lastReport = time.Now()
			c.logf("listing iCloud Drive %s: %d folders, %d files so far; %d folders queued (at %s)", root, folders, files, len(queue), queue[0].path)
		}
		n := len(queue)
		if n > walkBatch {
			n = walkBatch
		}
		batch := queue[:n]
		queue = queue[n:]
		ids := make([]string, 0, len(batch))
		for _, e := range batch {
			ids = append(ids, e.node.DrivewsID)
		}
		nodes, err := c.getNodes(ctx, st, ids)
		if err != nil {
			return nil, err
		}
		for _, e := range batch {
			full, ok := nodes[e.node.DrivewsID]
			if !ok {
				if first {
					c.forget(root)
					return nil, fmt.Errorf("%w: %s", apiclient.ErrNotFound, root)
				}
				// Vanished between listings; report the subtree as absent
				// would look like a mass delete, so fail the walk instead.
				return nil, fmt.Errorf("%w: folder %s disappeared during listing", apiclient.ErrTransient, e.path)
			}
			for _, k := range full.Items {
				kp := path.Join(e.path, k.fullName())
				if k.fullName() == "" || k.fullName() == "." || k.fullName() == ".." || strings.Contains(k.fullName(), "/") {
					c.logf("warning: skipping an item with an unusable name %q in %s", k.fullName(), e.path)
					continue
				}
				if k.isFolder() {
					if skip != nil && skip(apiclient.RelTo(root, kp)) {
						continue
					}
					if seen[k.DrivewsID] {
						c.logf("warning: iCloud listed folder %s more than once (loop?); skipping the repeat", kp)
						continue
					}
					seen[k.DrivewsID] = true
					if strings.Count(kp, "/") > 256 {
						return nil, fmt.Errorf("apiclient/real: folder nesting deeper than 256 levels at %s", kp)
					}
					folders++
				} else {
					files++
				}
				out = append(out, k.item(kp))
				if k.isFolder() {
					c.remember(kp, k)
					queue = append(queue, entry{kp, k})
				}
			}
		}
		first = false
	}
	return out, nil
}

// Fetch implements apiclient.Client.
func (c *Client) Fetch(ctx context.Context, session apiclient.Session, p string) (io.ReadCloser, error) {
	st, err := c.ready(ctx, session)
	if err != nil {
		return nil, err
	}
	node, _, err := c.resolveEntry(ctx, st, p)
	if err != nil {
		return nil, err
	}
	if node.isFolder() {
		return nil, fmt.Errorf("apiclient/real: %s is a folder", p)
	}
	if node.Size == 0 {
		// Apple answers 400 to downloads of empty files.
		return io.NopCloser(strings.NewReader("")), nil
	}
	_, docws := c.roots(st)
	raw, err := c.driveCall(ctx, st, request{
		method: http.MethodGet,
		url:    docws + "/ws/" + url.PathEscape(node.zone()) + "/download/by_id?document_id=" + url.QueryEscape(node.Docwsid),
	})
	if err != nil {
		return nil, fmt.Errorf("apiclient/real: requesting download URL for %s: %w", p, err)
	}
	var tok struct {
		DataToken    *struct{ URL string } `json:"data_token"`
		PackageToken *struct{ URL string } `json:"package_token"`
	}
	if err := json.Unmarshal(raw, &tok); err != nil {
		return nil, fmt.Errorf("apiclient/real: decoding download token: %w", err)
	}
	if tok.DataToken == nil || tok.DataToken.URL == "" {
		if tok.PackageToken != nil {
			return nil, fmt.Errorf("apiclient/real: %s is a package document (Mac bundle); not supported", p)
		}
		return nil, fmt.Errorf("apiclient/real: download response for %s has no data_token", p)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, tok.DataToken.URL, nil)
	if err != nil {
		return nil, fmt.Errorf("apiclient/real: building download request: %w", err)
	}
	req.Header.Set("User-Agent", userAgent)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: downloading %s: %v", apiclient.ErrTransient, p, err)
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, statusError(resp.StatusCode, tok.DataToken.URL, nil)
	}
	return resp.Body, nil
}

// ensureFolder resolves p, creating missing folders along the way.
func (c *Client) ensureFolder(ctx context.Context, st *state, p string) (driveNode, error) {
	p = cleanPath(p)
	n, err := c.resolveFolder(ctx, st, p)
	if err == nil || !errors.Is(err, apiclient.ErrNotFound) || p == "/" {
		return n, err
	}
	parentPath, name := path.Split(p)
	parent, err := c.ensureFolder(ctx, st, parentPath)
	if err != nil {
		return driveNode{}, err
	}
	kids, err := c.children(ctx, st, parent)
	if err != nil {
		return driveNode{}, err
	}
	if _, clash := matchChild(parent, kids, name, false); clash {
		return driveNode{}, fmt.Errorf("apiclient/real: cannot create folder %s: a file with that name exists", p)
	}
	drivews, _ := c.roots(st)
	raw, err := c.driveCall(ctx, st, request{
		method: http.MethodPost, url: drivews + "/createFolders",
		body: map[string]any{
			"destinationDrivewsId": parent.DrivewsID,
			"folders":              []map[string]any{{"clientId": "FOLDER::UNKNOWN_ZONE::TempId-" + newUUID(), "name": name}},
		},
	})
	if err != nil {
		return driveNode{}, fmt.Errorf("apiclient/real: createFolders %s: %w", p, err)
	}
	var created struct {
		Folders []driveNode `json:"folders"`
	}
	if json.Unmarshal(raw, &created) == nil && len(created.Folders) == 1 && created.Folders[0].DrivewsID != "" {
		c.remember(p, created.Folders[0])
		return created.Folders[0], nil
	}
	return c.resolveFolder(ctx, st, p)
}

// Mkdir implements apiclient.Client.
func (c *Client) Mkdir(ctx context.Context, session apiclient.Session, p string) error {
	st, err := c.ready(ctx, session)
	if err != nil {
		return err
	}
	_, err = c.ensureFolder(ctx, st, p)
	return err
}

// Upload implements apiclient.Client: request an upload slot, stream the
// content, move any existing file of that name to iCloud's Recently
// Deleted, then commit the new document (rclone's overwrite strategy).
func (c *Client) Upload(ctx context.Context, session apiclient.Session, p string, content io.Reader, size int64, modTime time.Time) (apiclient.Item, error) {
	st, err := c.ready(ctx, session)
	if err != nil {
		return apiclient.Item{}, err
	}
	p = cleanPath(p)
	dir, name := path.Split(p)
	parent, err := c.ensureFolder(ctx, st, dir)
	if err != nil {
		return apiclient.Item{}, err
	}
	kids, err := c.children(ctx, st, parent)
	if err != nil {
		return apiclient.Item{}, err
	}
	existing, exists := matchChild(parent, kids, name, false)
	if exists && existing.isFolder() {
		return apiclient.Item{}, fmt.Errorf("apiclient/real: cannot upload %s: a folder with that name exists", p)
	}

	zone := url.PathEscape(parent.zone())
	_, docws := c.roots(st)
	contentType := mime.TypeByExtension(path.Ext(name))
	raw, err := c.driveCall(ctx, st, request{
		method: http.MethodPost, url: docws + "/ws/" + zone + "/upload/web",
		body: map[string]any{"filename": name, "type": "FILE", "content_type": contentType, "size": size},
	})
	if err != nil {
		return apiclient.Item{}, fmt.Errorf("apiclient/real: upload/web %s: %w", p, err)
	}
	var slots []struct {
		DocumentID string `json:"document_id"`
		URL        string `json:"url"`
	}
	if err := json.Unmarshal(raw, &slots); err != nil || len(slots) == 0 || slots[0].URL == "" {
		return apiclient.Item{}, fmt.Errorf("apiclient/real: unexpected upload/web response for %s", p)
	}

	// Stream a single-part multipart body with an exact Content-Length.
	boundary := "isync" + strings.ReplaceAll(newUUID(), "-", "")
	partHeader := textproto.MIMEHeader{}
	partHeader.Set("Content-Disposition", fmt.Sprintf(`form-data; name=%q; filename=%q`, name, name))
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	partHeader.Set("Content-Type", contentType)
	var head strings.Builder
	head.WriteString("--" + boundary + "\r\n")
	for k, vs := range partHeader {
		for _, v := range vs {
			head.WriteString(k + ": " + v + "\r\n")
		}
	}
	head.WriteString("\r\n")
	tail := "\r\n--" + boundary + "--\r\n"
	body := io.MultiReader(strings.NewReader(head.String()), io.LimitReader(content, size), strings.NewReader(tail))
	headers := c.webHeaders()
	headers["Content-Type"] = "multipart/form-data; boundary=" + boundary
	_, upRaw, err := c.do(ctx, st, request{
		method: http.MethodPost, url: slots[0].URL, body: body, headers: headers,
		length: int64(head.Len()) + size + int64(len(tail)),
	})
	if err != nil {
		if statusOf(err) == http.StatusRequestEntityTooLarge {
			return apiclient.Item{}, apiclient.ErrFileTooLarge
		}
		return apiclient.Item{}, fmt.Errorf("apiclient/real: uploading content of %s: %w", p, err)
	}
	var up struct {
		SingleFile struct {
			Size              int64  `json:"size"`
			FileChecksum      string `json:"fileChecksum"`
			WrappingKey       string `json:"wrappingKey"`
			ReferenceChecksum string `json:"referenceChecksum"`
			Receipt           string `json:"receipt"`
		} `json:"singleFile"`
	}
	if err := json.Unmarshal(upRaw, &up); err != nil {
		return apiclient.Item{}, fmt.Errorf("apiclient/real: decoding content upload response: %w", err)
	}

	if exists {
		if err := c.trash(ctx, st, existing); err != nil {
			return apiclient.Item{}, fmt.Errorf("apiclient/real: replacing %s: %w", p, err)
		}
	}

	ms := modTime.UnixMilli()
	data := map[string]any{
		"signature":           up.SingleFile.FileChecksum,
		"wrapping_key":        up.SingleFile.WrappingKey,
		"reference_signature": up.SingleFile.ReferenceChecksum,
		"size":                up.SingleFile.Size,
	}
	if up.SingleFile.Receipt != "" {
		data["receipt"] = up.SingleFile.Receipt
	}
	commitRaw, err := c.driveCall(ctx, st, request{
		method: http.MethodPost, url: docws + "/ws/" + zone + "/update/documents",
		body: map[string]any{
			"data":              data,
			"command":           "add_file",
			"create_short_guid": true,
			"document_id":       slots[0].DocumentID,
			"path":              map[string]any{"starting_document_id": parent.Docwsid, "path": name},
			"allow_conflict":    true,
			"file_flags":        map[string]any{"is_writable": true, "is_executable": false, "is_hidden": false},
			"mtime":             ms,
			"btime":             ms,
		},
	})
	if err != nil {
		return apiclient.Item{}, fmt.Errorf("apiclient/real: committing %s: %w", p, err)
	}
	var commit struct {
		Results []struct {
			Status commitStatus `json:"status"`
		} `json:"results"`
	}
	if json.Unmarshal(commitRaw, &commit) == nil && len(commit.Results) > 0 && commit.Results[0].Status.failed() {
		return apiclient.Item{}, fmt.Errorf("apiclient/real: committing %s: %s", p, commit.Results[0].Status.ErrorMessage)
	}

	// Read back what Drive now reports, so the caller's state matches the
	// next listing exactly.
	if kids, err := c.children(ctx, st, parent); err == nil {
		if n, ok := matchChild(parent, kids, name, false); ok {
			return n.item(p), nil
		}
	}
	return apiclient.Item{Path: p, Size: size, ModifiedTime: time.UnixMilli(ms).UTC()}, nil
}

// commitStatus is the per-document status in an update/documents reply.
type commitStatus struct {
	StatusCode   *int   `json:"status_code"`
	ErrorMessage string `json:"error_message"`
}

// failed reports a rejected commit. Drive also fills error_message on
// success ("OK", with status_code 0 or 2xx), so the message alone is not
// an error.
func (s commitStatus) failed() bool {
	if s.ErrorMessage == "" || strings.EqualFold(s.ErrorMessage, "ok") {
		return false
	}
	if s.StatusCode != nil && (*s.StatusCode == 0 || (*s.StatusCode >= 200 && *s.StatusCode < 300)) {
		return false
	}
	return true
}

// trash moves node to iCloud Drive's Recently Deleted.
func (c *Client) trash(ctx context.Context, st *state, node driveNode) error {
	drivews, _ := c.roots(st)
	etag := node.Etag
	for attempt := 0; attempt < 2; attempt++ {
		raw, err := c.driveCall(ctx, st, request{
			method: http.MethodPost, url: drivews + "/moveItemsToTrash",
			body: map[string]any{"items": []map[string]any{{"drivewsid": node.DrivewsID, "etag": etag, "clientId": node.DrivewsID}}},
		})
		if err != nil {
			return fmt.Errorf("apiclient/real: moveItemsToTrash: %w", err)
		}
		var r struct {
			Items []struct {
				Status string `json:"status"`
				Etag   string `json:"etag"`
			} `json:"items"`
		}
		if err := json.Unmarshal(raw, &r); err != nil || len(r.Items) == 0 {
			return nil // older responses carry no per-item status
		}
		switch r.Items[0].Status {
		case "", "OK":
			return nil
		case "ETAG_CONFLICT":
			etag = r.Items[0].Etag
			continue
		default:
			return fmt.Errorf("apiclient/real: moveItemsToTrash: %s", r.Items[0].Status)
		}
	}
	return errors.New("apiclient/real: moveItemsToTrash: etag kept changing")
}

// Delete implements apiclient.Client. Items go to iCloud's Recently
// Deleted, recoverable for 30 days.
func (c *Client) Delete(ctx context.Context, session apiclient.Session, p string) error {
	st, err := c.ready(ctx, session)
	if err != nil {
		return err
	}
	p = cleanPath(p)
	if p == "/" {
		return errors.New("apiclient/real: refusing to delete the Drive root")
	}
	node, _, err := c.resolveEntry(ctx, st, p)
	if err != nil {
		return err
	}
	if err := c.trash(ctx, st, node); err != nil {
		return err
	}
	c.forget(p)
	return nil
}
