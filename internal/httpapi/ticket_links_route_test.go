package httpapi

import (
	"io"
	"log/slog"
	"net/http"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/shaneburrell/quikticket/internal/config"
)

// GET /ticket-links/{link} used to call the delete handler. CSRF does not
// cover GET, so the only removal verb is DELETE.
func TestTicketLinkRemovalIsDeleteOnly(t *testing.T) {
	metrics := NewMetrics()
	srv := &Server{
		Cfg:     &config.Config{},
		Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
		Metrics: metrics,
		Reg:     metrics.Registry,
	}
	router, ok := NewRouter(srv).(chi.Routes)
	if !ok {
		t.Fatal("router is not a chi.Routes")
	}
	var methods []string
	if err := chi.Walk(router, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		if route == "/api/v1/ticket-links/{link}" {
			methods = append(methods, method)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, m := range methods {
		got[m] = true
	}
	if !got[http.MethodDelete] {
		t.Fatalf("DELETE /api/v1/ticket-links/{link} missing, saw %v", methods)
	}
	if got[http.MethodGet] {
		t.Fatalf("GET /api/v1/ticket-links/{link} still deletes, saw %v", methods)
	}
}
