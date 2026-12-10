// Package exclude matches a folder pair's --except patterns against
// slash-separated paths relative to the pair root.
//
// A pattern without a slash matches a file or folder of that name at any
// depth ("node_modules", "*.tmp"). A pattern with a slash, or with a
// leading slash, is anchored at the pair root ("Archive/2020",
// "/Attachments"). Shell globs (*, ?, [...]) work within one path
// component. A match on a folder excludes everything below it.
package exclude

import (
	"fmt"
	"path"
	"strings"
)

// Matcher is a compiled set of patterns. The zero value matches nothing.
type Matcher struct {
	anywhere []string   // single-component patterns
	anchored [][]string // component lists, matched from the root
}

// Normalize cleans one pattern ("./a/b/" -> "a/b", "/a" -> "/a") and
// checks its syntax.
func Normalize(p string) (string, error) {
	p = strings.TrimSpace(strings.ReplaceAll(p, "\\", "/"))
	anchored := strings.HasPrefix(p, "/")
	p = strings.TrimPrefix(p, "./")
	p = strings.Trim(p, "/")
	if p == "" || p == "." {
		return "", fmt.Errorf("empty exclude pattern")
	}
	p = path.Clean(p)
	if p == ".." || strings.HasPrefix(p, "../") {
		return "", fmt.Errorf("exclude pattern %q points outside the folder", p)
	}
	if _, err := path.Match(p, ""); err != nil {
		return "", fmt.Errorf("exclude pattern %q: %w", p, err)
	}
	if anchored && !strings.Contains(p, "/") {
		p = "/" + p
	}
	return p, nil
}

// New compiles patterns; it fails on a malformed one.
func New(patterns []string) (*Matcher, error) {
	m := &Matcher{}
	for _, raw := range patterns {
		p, err := Normalize(raw)
		if err != nil {
			return nil, err
		}
		if strings.Contains(p, "/") {
			m.anchored = append(m.anchored, strings.Split(strings.TrimPrefix(p, "/"), "/"))
		} else {
			m.anywhere = append(m.anywhere, p)
		}
	}
	return m, nil
}

// Empty reports whether the matcher has no patterns.
func (m *Matcher) Empty() bool {
	return m == nil || (len(m.anywhere) == 0 && len(m.anchored) == 0)
}

// Match reports whether rel (relative to the pair root, slash-separated)
// is excluded, either itself or because a parent folder is.
func (m *Matcher) Match(rel string) bool {
	if m.Empty() {
		return false
	}
	rel = strings.Trim(rel, "/")
	if rel == "" {
		return false
	}
	parts := strings.Split(rel, "/")
	for _, part := range parts {
		for _, pat := range m.anywhere {
			if ok, _ := path.Match(pat, part); ok {
				return true
			}
		}
	}
	for _, pat := range m.anchored {
		if len(parts) < len(pat) {
			continue
		}
		matched := true
		for i, seg := range pat {
			if ok, _ := path.Match(seg, parts[i]); !ok {
				matched = false
				break
			}
		}
		if matched {
			return true
		}
	}
	return false
}
