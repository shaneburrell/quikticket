package tickets

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/google/uuid"
)

// A concurrent transition race must never surface as "ticket not found".
// The wide GetTicketForUpdate projection (it joins ticket_statuses on
// t.status) silently DROPPED the row for the blocked session when the
// winner committed: Postgres re-checks the updated row against the query's
// joins and RLS policies after lock release, and a no-match is reported as
// zero rows — clients saw a 404 for a ticket that plainly exists. GetTicketForUpdate
// now locks with a narrow tickets-only statement and re-reads wide.
func TestTransitionRaceNoFalseNotFound(t *testing.T) {
	e := newEnv(t)
	ctxA, ctxB := e.as("agent"), e.as("agent")

	for round := 0; round < 20; round++ {
		tkt := e.create(ctxA, CreateInput{Title: "race " + uuid.NewString()[:8]})

		var wg sync.WaitGroup
		var mu sync.Mutex
		errs := map[int]error{}
		start := make(chan struct{})
		run := func(n int, ctx context.Context) {
			defer wg.Done()
			<-start
			_, _, err := e.svc.Transition(ctx, tkt.ID, TransitionInput{To: "in_progress", Comment: "mine"})
			mu.Lock()
			errs[n] = err
			mu.Unlock()
		}
		wg.Add(2)
		go run(0, ctxA)
		go run(1, ctxB)
		close(start)
		wg.Wait()

		aOK, bOK := errs[0] == nil, errs[1] == nil
		if aOK == bOK {
			t.Fatalf("round %d: expected exactly one winner, got err0=%v err1=%v", round, errs[0], errs[1])
		}
		loser := errs[0]
		if bOK == false {
			loser = errs[1]
		}
		if errors.Is(loser, ErrNotFound) {
			t.Fatalf("round %d: race loser was told the ticket does not exist: %v", round, loser)
		}
		if !errors.Is(loser, ErrTransition) && !errors.Is(loser, ErrVersionConflict) {
			t.Fatalf("round %d: loser got unexpected error: %v", round, loser)
		}
		got, err := e.svc.Get(e.as("admin"), tkt.ID)
		if err != nil || got.Status != "in_progress" {
			t.Fatalf("round %d: ticket should be in_progress, got %q (%v)", round, got.Status, err)
		}
	}
}
