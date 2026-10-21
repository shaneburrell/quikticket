package repo

import (
	"strings"
	"testing"
)

func TestPriorityCursorUsesIntegerRankOnBothSides(t *testing.T) {
	pred := cursorPredicate("priority", false, 7, 8)
	col := "CASE t.priority WHEN 'critical' THEN 0 WHEN 'high' THEN 1 WHEN 'medium' THEN 2 ELSE 3 END"
	cur := "CASE $7 WHEN 'critical' THEN 0 WHEN 'high' THEN 1 WHEN 'medium' THEN 2 ELSE 3 END"
	if !strings.Contains(pred, col) || !strings.Contains(pred, cur) {
		t.Fatalf("predicate = %s", pred)
	}
	if strings.Contains(pred, "::text") || strings.Contains(pred, "::timestamptz") {
		t.Fatalf("priority cursor must compare ranks, got %s", pred)
	}
	if !strings.Contains(pred, "$8::uuid") || !strings.Contains(pred, "> (") {
		t.Fatalf("keyset shape: %s", pred)
	}
	desc := cursorPredicate("priority", true, 3, 4)
	if !strings.Contains(desc, "CASE $3 WHEN 'critical'") || !strings.Contains(desc, "< (") {
		t.Fatalf("desc predicate = %s", desc)
	}
	title := cursorPredicate("title", false, 2, 9)
	if !strings.Contains(title, "lower(t.title)") || !strings.Contains(title, "$2::text") {
		t.Fatalf("title cursor = %s", title)
	}
	// The cursor value itself stays the priority name; this predicate must
	// not cast that name.
	if strings.Contains(sortExpr("priority"), "::text") {
		t.Fatalf("sort expr = %s", sortExpr("priority"))
	}
}

func TestRemoveLinkComparesIDAsText(t *testing.T) {
	if !strings.Contains(removeLinkSQL, "id::text = $2") {
		t.Fatalf("sql = %s", removeLinkSQL)
	}
	if strings.Contains(removeLinkSQL, "id = $2") {
		t.Fatalf("junk ids must not be compared as uuid: %s", removeLinkSQL)
	}
}

func TestLinkKindForViewer(t *testing.T) {
	cases := []struct {
		kind   string
		source bool
		want   string
	}{
		{"parent_of", true, "parent_of"},
		{"parent_of", false, "child_of"},
		{"child_of", true, "child_of"},
		{"child_of", false, "parent_of"},
		{"related_to", false, "related_to"},
		{"duplicate_of", false, "duplicate_of"},
		{"caused_by", false, "caused_by"},
	}
	for _, c := range cases {
		if got := linkKindForViewer(c.kind, c.source); got != c.want {
			t.Errorf("linkKindForViewer(%q, source=%v) = %q, want %q", c.kind, c.source, got, c.want)
		}
	}
}

func TestInverseLinkKind(t *testing.T) {
	cases := []struct {
		kind string
		inv  string
		ok   bool
	}{
		{"parent_of", "child_of", true},
		{"child_of", "parent_of", true},
		{"related_to", "related_to", true},
		{"duplicate_of", "", false},
		{"caused_by", "", false},
	}
	for _, c := range cases {
		inv, ok := inverseLinkKind(c.kind)
		if ok != c.ok || inv != c.inv {
			t.Errorf("inverseLinkKind(%q) = %q, %v want %q, %v", c.kind, inv, ok, c.inv, c.ok)
		}
	}
}
