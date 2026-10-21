package repo

// clampPage normalizes offset-style paging before the values reach SQL.
// Postgres rejects negative LIMIT/OFFSET with an error, so junk from a
// query string ("?offset=-3") must land on sane values here — per API.md
// every offset-style list "clamps the same way": bad limit ⇒ default,
// hard cap; negative offset ⇒ first page. A clamp failure here used to
// surface as a 500, which is exactly what this prevents.
func clampPage(limit, offset, defLimit, maxLimit int) (int, int) {
	if limit <= 0 || limit > maxLimit {
		limit = defLimit
	}
	if offset < 0 {
		offset = 0
	}
	return limit, offset
}
