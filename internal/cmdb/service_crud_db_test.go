package cmdb

// CRUD-depth tests: the delete/list paths around the portal world built by
// the main suite — business services, windows, contracts, licenses, CI and
// relationship removal, and CI-type lifecycle with its in-use guard.

import (
	"testing"
	"time"
)

func TestBusinessServiceLifecycle(t *testing.T) {
	e := newEnv(t)
	ctx := e.as("admin")
	buildPortalWorld(t, e)

	if _, err := e.cmdb.UpsertService(ctx, "Payments", ServiceInput{CI: "nope"}); err == nil {
		t.Fatal("unknown ci must be rejected")
	}
	if _, err := e.cmdb.UpsertService(ctx, "Payments", ServiceInput{}); err == nil {
		t.Fatal("service needs a ci")
	}
	id, err := e.cmdb.UpsertService(ctx, "Payments", ServiceInput{
		CI: "Customer Portal", Criticality: "critical", Description: "checkout and billing",
	})
	if err != nil {
		t.Fatal(err)
	}
	// update path: same name, new criticality, deactivated
	inactive := false
	if id2, err := e.cmdb.UpsertService(ctx, "Payments", ServiceInput{
		CI: "Customer Portal", Criticality: "high", IsActive: &inactive,
	}); err != nil || id2 != id {
		t.Fatalf("upsert update: %v %s != %s", err, id2, id)
	}
	list, err := e.cmdb.ListServices(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].Name != "Payments" || list[0].Criticality != "high" {
		t.Fatalf("services list wrong: %+v", list)
	}
	if err := e.cmdb.DeleteService(ctx, id); err != nil {
		t.Fatal(err)
	}
	if list, _ := e.cmdb.ListServices(ctx); len(list) != 0 {
		t.Fatalf("service survived delete: %+v", list)
	}
	if err := e.cmdb.DeleteService(ctx, id); err == nil {
		t.Fatal("double delete must report not found")
	}
}

func TestCIRelationshipAndTypeDeletion(t *testing.T) {
	e := newEnv(t)
	ctx := e.as("admin")
	buildPortalWorld(t, e)

	// relationship delete: drop Customer Portal → depends_on → auth-svc
	rels, err := e.cmdb.Relationships(ctx, "Customer Portal")
	if err != nil {
		t.Fatal(err)
	}
	var relID string
	for _, r := range rels {
		if r.TargetName == "auth-svc" {
			relID = r.ID
		}
	}
	if relID == "" {
		t.Fatalf("no auth-svc edge found: %+v", rels)
	}
	if err := e.cmdb.DeleteRelationship(ctx, relID); err != nil {
		t.Fatal(err)
	}
	if err := e.cmdb.DeleteRelationship(ctx, relID); err == nil {
		t.Fatal("double relationship delete must fail")
	}

	// CI delete takes its edges with it
	// (the blank-string update arms route through nilIfEmpty → SQL NULL)
	if _, err := e.cmdb.Update(ctx, "web-01", CIInput{SysID: sptr(""), SupportGroup: sptr("")}); err != nil {
		t.Fatal(err)
	}
	if err := e.cmdb.Delete(ctx, "postgres-replica"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.cmdb.Get(ctx, "postgres-replica"); err == nil {
		t.Fatal("deleted CI must be gone")
	}
	if err := e.cmdb.Delete(ctx, "ghost-ci"); err == nil {
		t.Fatal("deleting a ghost CI must fail")
	}

	// CI type lifecycle: in-use refused, unused deletable
	balancerID, err := e.cmdb.UpsertType(ctx, "Load Balancer", TypeInput{Class: "network"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.cmdb.Create(ctx, "lb-01", CIInput{Type: "Load Balancer"}); err != nil {
		t.Fatal(err)
	}
	if err := e.cmdb.DeleteType(ctx, balancerID); err == nil {
		t.Fatal("type with members must not vanish")
	}
	if err := e.cmdb.Delete(ctx, "lb-01"); err != nil {
		t.Fatal(err)
	}
	if err := e.cmdb.DeleteType(ctx, balancerID); err != nil {
		t.Fatalf("unused type delete: %v", err)
	}
	if err := e.cmdb.DeleteType(ctx, balancerID); err == nil {
		t.Fatal("double type delete must fail")
	}
}

func TestWindowContractLicenseHousekeeping(t *testing.T) {
	e := newEnv(t)
	ctx := e.as("admin")
	buildPortalWorld(t, e)
	now := time.Now().UTC()

	winID, err := e.cmdb.UpsertWindow(ctx, "switch swap", WindowInput{
		StartAt: now.Add(-time.Hour), EndAt: now.Add(time.Hour), CIs: []string{"edge-router"},
	})
	if err != nil {
		t.Fatal(err)
	}
	wins, err := e.cmdb.ListWindows(ctx)
	if err != nil || len(wins) != 1 || wins[0].Name != "switch swap" {
		t.Fatalf("list windows: %v %+v", err, wins)
	}
	if err := e.cmdb.DeleteWindow(ctx, winID); err != nil {
		t.Fatal(err)
	}
	if err := e.cmdb.DeleteWindow(ctx, winID); err == nil {
		t.Fatal("double window delete must fail")
	}

	// contract date validation + lifecycle
	if _, err := e.cmdb.UpsertContract(ctx, "CT-BAD", ContractInput{
		Title: "oops", StartDate: "jan/2026"}); err == nil {
		t.Fatal("unparsable date must be rejected")
	}
	if _, err := e.cmdb.UpsertContract(ctx, "CT-BAD", ContractInput{
		Title: "oops", StartDate: "2026-06-01", EndDate: "2026-01-01"}); err == nil {
		t.Fatal("end before start must be rejected")
	}
	if _, err := e.cmdb.UpsertContract(ctx, "CT-BAD", ContractInput{
		Title: "oops", Kind: "vibes"}); err == nil {
		t.Fatal("unknown kind must be rejected")
	}
	ctID, err := e.cmdb.UpsertContract(ctx, "CT-9", ContractInput{
		Title: "Netbox renewal", Vendor: "IPAM Co", Kind: "license",
		StartDate: "2026-01-01", EndDate: "2026-12-31", Value: 4000, AutoRenew: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	cts, err := e.cmdb.ListContracts(ctx)
	if err != nil || len(cts) != 1 || cts[0].Number != "CT-9" {
		t.Fatalf("list contracts: %v %+v", err, cts)
	}
	if err := e.cmdb.DeleteContract(ctx, ctID); err != nil {
		t.Fatal(err)
	}
	if err := e.cmdb.DeleteContract(ctx, ctID); err == nil {
		t.Fatal("double contract delete must fail")
	}

	// license list + delete
	if _, err := e.cmdb.UpsertLicense(ctx, "Vault", LicenseInput{
		Publisher: "Hashi", Kind: "per_user", Seats: 10, UsedSeats: 3, ExpiryDate: "2027-01-31"}); err != nil {
		t.Fatal(err)
	}
	lics, err := e.cmdb.ListLicenses(ctx)
	if err != nil || len(lics) != 1 || lics[0].Name != "Vault" {
		t.Fatalf("list licenses: %v %+v", err, lics)
	}
	if err := e.cmdb.DeleteLicense(ctx, lics[0].ID); err != nil {
		t.Fatal(err)
	}
	if err := e.cmdb.DeleteLicense(ctx, lics[0].ID); err == nil {
		t.Fatal("double license delete must fail")
	}
}
