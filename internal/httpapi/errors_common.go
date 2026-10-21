package httpapi

import (
	"errors"
	"net/http"

	"github.com/jackc/pgx/v5"

	"github.com/shaneburrell/quikticket/internal/authz"
	"github.com/shaneburrell/quikticket/internal/features"
	"github.com/shaneburrell/quikticket/internal/repo"
)

// writeCommonError maps the cross-cutting errors every domain mapper must treat
// the same way: no identity is 401, a missing permission is 403, a disabled
// feature is 403 feature_disabled, and dangling references or empty lookups are
// 404. Domain mappers call it after their own cases so the answers cannot drift
// between REST surfaces. It reports whether it wrote a response.
func writeCommonError(w http.ResponseWriter, r *http.Request, err error) bool {
	var denied authz.ErrDenied
	switch {
	case errors.Is(err, authz.ErrNoActor):
		writeProblem(w, r, http.StatusUnauthorized, "unauthenticated", "sign in first")
	case errors.As(err, &denied):
		writeProblem(w, r, http.StatusForbidden, "permission_denied", err.Error())
	case errors.Is(err, features.ErrFeatureDisabled):
		writeProblem(w, r, http.StatusForbidden, "feature_disabled", err.Error())
	case errors.Is(err, repo.ErrTicketRef), errors.Is(err, repo.ErrKBRef), errors.Is(err, pgx.ErrNoRows):
		writeProblem(w, r, http.StatusNotFound, "not_found", "no such record (or not visible to you)")
	default:
		return false
	}
	return true
}
