package repo

import "testing"

// clampPage keeps junk paging out of SQL (see paging.go): Postgres refuses
// negative LIMIT/OFFSET, so a query-string typo must never become a 500.
func TestClampPage(t *testing.T) {
	cases := []struct{ lim, off, wantL, wantO int }{
		{0, 0, 50, 0},      // missing limit → default
		{-5, 0, 50, 0},     // negative limit → default (was: 500 via SQL)
		{-3, -3, 50, 0},    // the live repro: offset=-3 used to 500
		{10, -99, 10, 0},   // negative offset → first page
		{5000, 0, 50, 0},   // over cap → default (repo convention)
		{100, 20, 100, 20}, // honest values pass through
	}
	for _, c := range cases {
		l, o := clampPage(c.lim, c.off, 50, 200)
		if l != c.wantL || o != c.wantO {
			t.Errorf("clampPage(%d,%d) = %d,%d want %d,%d", c.lim, c.off, l, o, c.wantL, c.wantO)
		}
	}
}
