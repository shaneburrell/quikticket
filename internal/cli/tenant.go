package cli

// The tenant subcommand: operator-side provisioning for new tenants
// (Day-14 onboarding). Creation is deliberately an operator action — this
// is an internal-facing multi-tenant deployment, not a self-serve SaaS; the
// web onboarding wizard starts where this command hands off.

import (
	"context"
	"flag"
	"fmt"
	"strings"
	"time"

	"github.com/shaneburrell/quikticket/internal/authn"
	"github.com/shaneburrell/quikticket/internal/config"
	"github.com/shaneburrell/quikticket/internal/db"
	"github.com/shaneburrell/quikticket/internal/repo"
)

func runTenant(ctx context.Context, args []string) error {
	if len(args) == 0 || args[0] != "create" {
		return fmt.Errorf("usage: quikticket tenant create -slug acme -name \"Acme Corp\" -admin-email it@acme.example [-prefix ACM]")
	}
	fs := flag.NewFlagSet("tenant create", flag.ExitOnError)
	slug := fs.String("slug", "", "url-safe tenant slug (required)")
	name := fs.String("name", "", "display name (required)")
	prefix := fs.String("prefix", "", "tenant ticket_prefix, recorded for export/import metadata (default: upper(slug)); ticket numbers use per-type prefixes (INC-, REQ-, ...)")
	adminEmail := fs.String("admin-email", "", "email that receives the first admin invite (required)")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	*slug = strings.ToLower(strings.TrimSpace(*slug))
	if *slug == "" || *name == "" || !strings.Contains(*adminEmail, "@") {
		return fmt.Errorf("tenant create: -slug, -name and a valid -admin-email are required")
	}
	if *prefix == "" {
		*prefix = strings.ToUpper(strings.ReplaceAll(*slug, "-", ""))
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	pool, err := db.Open(ctx, cfg)
	if err != nil {
		return err
	}
	defer pool.Close()
	if err := db.Wait(ctx, pool); err != nil {
		return err
	}

	var tenantID string
	err = pool.QueryRow(ctx, `
		INSERT INTO tenants (slug, name, ticket_prefix)
		VALUES ($1, $2, $3)
		RETURNING id::text`, *slug, *name, *prefix).Scan(&tenantID)
	if err != nil {
		return fmt.Errorf("tenant create (slug %q may already exist): %w", *slug, err)
	}
	// A tenant without a workflow cannot create a single ticket; install the
	// shipped default set now so the onboarding wizard inherits a working
	// tenant, not an empty shell.
	if err := repo.NewTickets(pool).InstallDefaultWorkflow(ctx, tenantID); err != nil {
		return fmt.Errorf("tenant create: default workflow: %w", err)
	}

	admin := strings.ToLower(strings.TrimSpace(*adminEmail))
	ident := repo.NewIdentity(pool)
	// An established account (a real password hash) is attached as admin.
	// A missing user, or a row that cannot sign in (inbound mail stores
	// "!"), gets an invite instead — attaching that row would make a
	// password-less account the tenant admin.
	var userID, hash string
	err = pool.QueryRow(ctx, `
		SELECT id::text, password_hash FROM users WHERE email = $1`, admin).Scan(&userID, &hash)
	switch {
	case db.IsNotFound(err):
		return inviteFirstAdmin(ctx, ident, cfg, tenantID, *slug, *prefix, admin)
	case err != nil:
		return fmt.Errorf("tenant create: lookup admin: %w", err)
	case passwordHashCanVerify(hash):
		if _, err := pool.Exec(ctx, `
			INSERT INTO memberships (tenant_id, user_id, role)
			VALUES ($1, $2, 'admin')
			ON CONFLICT (tenant_id, user_id) DO NOTHING`, tenantID, userID); err != nil {
			return fmt.Errorf("tenant create: membership: %w", err)
		}
		fmt.Printf("tenant %q created (ticket_prefix %s recorded for export); existing account %s attached as admin.\n", *slug, *prefix, admin)
		return nil
	default:
		return inviteFirstAdmin(ctx, ident, cfg, tenantID, *slug, *prefix, admin)
	}
}

// passwordHashCanVerify reports whether stored is a PHC password hash a
// person can sign in with. Argon2id hashes start with '$'. The mail
// gateway's "!" sentinel, and anything else that does not, cannot.
func passwordHashCanVerify(stored string) bool {
	return strings.HasPrefix(stored, "$")
}

// inviteFirstAdmin stores the first-admin invite and prints the accept link.
func inviteFirstAdmin(ctx context.Context, ident *repo.Identity, cfg *config.Config, tenantID, slug, prefix, admin string) error {
	state, err := ident.InviteStatus(ctx, tenantID, admin)
	if err != nil {
		return fmt.Errorf("tenant create: invite status: %w", err)
	}
	if state == "pending" {
		fmt.Printf("tenant %q created; an admin invite for %s is already pending\n", slug, admin)
		return nil
	}
	secret, err := authn.NewToken(32)
	if err != nil {
		return err
	}
	if _, err := ident.CreateInvite(ctx, tenantID, admin, "admin",
		authn.HashToken(secret), "", time.Now().UTC().Add(7*24*time.Hour)); err != nil {
		return fmt.Errorf("tenant create: invite: %w", err)
	}
	fmt.Printf("tenant %q created (ticket_prefix %s recorded for export).\n", slug, prefix)
	fmt.Printf("first admin invite for %s — acceptance link:\n  %s/accept-invite?token=%s\n", admin, cfg.Notify.BaseURL, secret)
	fmt.Println("the invite expires in 7 days; the invitee sets their own password.")
	return nil
}
