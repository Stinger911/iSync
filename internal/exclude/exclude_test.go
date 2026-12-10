package exclude

import "testing"

func TestMatch(t *testing.T) {
	m, err := New([]string{"node_modules", "*.tmp", "Archive/2020", "/Attachments", "./Daily/old/", "Projects/*/build"})
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]bool{
		"node_modules":                 true,
		"a/b/node_modules/x.js":        true,
		"notes/draft.tmp":              true,
		"Archive/2020":                 true,
		"Archive/2020/jan.md":          true,
		"Archive/2021/jan.md":          false,
		"Other/Archive/2020/x.md":      false, // anchored
		"Attachments/img.png":          true,
		"Notes/Attachments/img.png":    false, // leading slash anchors
		"Daily/old/2019-01-01.md":      true,
		"Daily/new.md":                 false,
		"Projects/app/build/out.bin":   true,
		"Projects/app/src/main.go":     false,
		"Ideas.md":                     false,
		"node_modules_not_really/a.md": false,
		"":                             false,
	}
	for p, want := range cases {
		if got := m.Match(p); got != want {
			t.Errorf("Match(%q) = %v, want %v", p, got, want)
		}
	}
}

func TestNormalizeRejectsBadPatterns(t *testing.T) {
	for _, p := range []string{"", "  ", "/", ".", "../x", "a/../../b", "[unclosed"} {
		if _, err := Normalize(p); err == nil {
			t.Errorf("Normalize(%q) accepted", p)
		}
	}
	for in, want := range map[string]string{"./a/b/": "a/b", "/a": "/a", "/a/b": "a/b", `a\b`: "a/b", " x ": "x"} {
		if got, err := Normalize(in); err != nil || got != want {
			t.Errorf("Normalize(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
}

func TestEmptyMatcher(t *testing.T) {
	var m *Matcher
	if m.Match("a") || !m.Empty() {
		t.Fatal("nil matcher should match nothing")
	}
}
