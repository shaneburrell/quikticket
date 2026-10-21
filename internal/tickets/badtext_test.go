package tickets

import (
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestBadTextMapsOnlyEncodingErrors(t *testing.T) {
	nul := &pgconn.PgError{Code: "22021", Message: `invalid byte sequence for encoding "UTF8": 0x00`}
	got := badText(nul)
	if !errors.Is(got, ErrInvalid) {
		t.Fatalf("22021 must map to ErrInvalid, got %v", got)
	}
	if errors.Is(got, &pgconn.PgError{}) {
		t.Fatalf("raw pgerror must not leak through")
	}
	other := &pgconn.PgError{Code: "23505", Message: "unique"}
	if badText(other) != error(other) {
		t.Fatalf("non-encoding errors must pass through untouched")
	}
}
