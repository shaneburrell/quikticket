package cmdb

import (
	"testing"

	"github.com/shaneburrell/quikticket/internal/repo"
)

func TestDedupeImpact(t *testing.T) {
	row := func(id string, depth int, hard bool) repo.ImpactRow {
		r := repo.ImpactRow{Depth: depth, Hard: hard}
		r.ID = id
		return r
	}
	tests := []struct {
		name string
		in   []repo.ImpactRow
		want []repo.ImpactRow
	}{
		{"empty", nil, []repo.ImpactRow{}},
		{"distinct", []repo.ImpactRow{row("a", 1, true), row("b", 1, false)},
			[]repo.ImpactRow{row("a", 1, true), row("b", 1, false)}},
		{"shortest distance wins", []repo.ImpactRow{row("a", 3, true), row("b", 1, true), row("a", 2, false)},
			[]repo.ImpactRow{row("a", 2, false), row("b", 1, true)}},
		{"hard beats soft at equal distance", []repo.ImpactRow{row("a", 2, false), row("a", 2, true), row("a", 2, false)},
			[]repo.ImpactRow{row("a", 2, true)}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := dedupeImpact(tc.in)
			if len(got) != len(tc.want) {
				t.Fatalf("got %d rows, want %d: %+v", len(got), len(tc.want), got)
			}
			for i := range got {
				if got[i].ID != tc.want[i].ID || got[i].Depth != tc.want[i].Depth || got[i].Hard != tc.want[i].Hard {
					t.Fatalf("row %d = %+v, want %+v", i, got[i], tc.want[i])
				}
			}
		})
	}
}
