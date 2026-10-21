package change

import (
	"context"
	"errors"
	"sync"
	"testing"
)

// Two decisions landing on the same step at the same time must stay clean:
// RecordDecision used to absorb the unique violation with a caught error and
// continue — but a failed statement aborts the whole Postgres transaction, so
// the next query died with 25P02 and the second caller got a 500. The insert
// now uses ON CONFLICT DO NOTHING, so the loser is genuinely idempotent.
func TestDecideRaceStaysClean(t *testing.T) {
	e := newEnv(t)
	adm, mgr := e.as("admin"), e.as("manager")

	c, err := e.change.Create(adm, CreateInput{
		ShortDescription: "concurrent CAB decision", Risk: "high", Impact: "high",
		ImplPlan: "do it", BackoutPlan: "undo it",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := e.change.Submit(adm, c.Number); err != nil {
		t.Fatalf("submit: %v", err)
	}

	var wg sync.WaitGroup
	start := make(chan struct{})
	errs := make([]error, 2)
	outcomes := make([]string, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			<-start
			_, outcomes[n], errs[n] = e.change.Decide(mgr, c.Number, true, "race")
		}(i)
	}
	close(start)
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("decide %d returned an error (500 territory): %v", i, err)
		}
	}

	// Legal race outcomes: the second call was a no-op (request still pending)
	// or it legitimately decided step 2 (already approved). Only keep deciding
	// while the request is actually still pending.
	outcome := "pending"
	if outcomes[0] != "pending" || outcomes[1] != "pending" {
		outcome = "approved"
	}
	for i := 0; i < 4 && outcome == "pending"; i++ {
		_, outcome, err = e.change.Decide(mgr, c.Number, true, "finish")
		if err != nil {
			t.Fatalf("follow-up decide %d: %v", i, err)
		}
	}
	if outcome != "approved" {
		t.Fatalf("request never reached approved, outcome=%q", outcome)
	}

	// No duplicate (step, actor) decisions — the unique index plus ON CONFLICT
	// must have collapsed the race into exactly one row per step per actor.
	var dups int
	if err := e.pool.QueryRow(e.as("admin"), `
		SELECT count(*) FROM (
			SELECT step_id, actor_id FROM approval_decisions
			WHERE tenant_id = $1 GROUP BY step_id, actor_id HAVING count(*) > 1
		) d`, e.tenantID).Scan(&dups); err != nil {
		t.Fatal(err)
	}
	if dups != 0 {
		t.Fatalf("%d duplicated (step, actor) decision rows", dups)
	}
}

// Submit, Transition, and Update take LockChange at the start of the tenant
// transaction (Decide already did). Without it two Submits both observed
// "no pending request" and inserted one each; UpdateChange matched on id
// alone, so the slower writer overwrote a state the faster one had already
// moved. The partial unique index on pending approval_requests is the
// backstop: the loser is ErrState, and exactly one pending row remains.
func TestSubmitLockOnePending(t *testing.T) {
	e := newEnv(t)
	ctx := e.as("admin")
	c, err := e.change.Create(ctx, fullPlans(CreateInput{
		ShortDescription: "double submit", Risk: "high", Impact: "high",
	}))
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	var wg sync.WaitGroup
	start := make(chan struct{})
	errs := make([]error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			<-start
			_, errs[n] = e.change.Submit(ctx, c.Number)
		}(i)
	}
	close(start)
	wg.Wait()

	wins := 0
	for _, err := range errs {
		if err == nil {
			wins++
			continue
		}
		if !errors.Is(err, ErrState) {
			t.Fatalf("losing submit must be ErrState, got %v", err)
		}
	}
	if wins != 1 {
		t.Fatalf("want exactly one successful submit, got %d (%v)", wins, errs)
	}
	var pending int
	if err := e.pool.QueryRow(context.Background(), `
		SELECT count(*) FROM approval_requests
		WHERE tenant_id = $1 AND entity_id = $2::uuid AND state = 'pending'`,
		e.tenantID, c.ID).Scan(&pending); err != nil {
		t.Fatal(err)
	}
	if pending != 1 {
		t.Fatalf("pending requests = %d, want 1", pending)
	}
}
