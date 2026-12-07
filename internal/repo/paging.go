package repo

// clampPage normalizes offset-style paging before the values reach SQL.
// Postgres rejects negative LIMIT/OFFSET with an error, so junk from a
// query string ("?offset=-3") must land on sane values here — per API.md
// every offset-style list "clamps the same way": bad or oversized limit ⇒ 50
// (cap 200); negative offset ⇒ first page. A clamp failure here used to
// surface as a 500, which is exactly what this prevents.
func clampPage(limit, offset int) (int, int) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}
	return limit, offset
}
