package mcpsrv

import (
	"context"
	"encoding/json"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/shaneburrell/quikticket/internal/cmdb"
	"github.com/shaneburrell/quikticket/internal/repo"
)

// CMDBService is the CMDB half of the machine surface: same service methods and
// same permission checks as REST (cmdb:read to look, cmdb:write to change,
// cmdb:sync for discovery agents).
type CMDBService interface {
	ListTypes(ctx context.Context) ([]repo.CIType, error)
	UpsertType(ctx context.Context, name string, in cmdb.TypeInput) (string, error)
	Search(ctx context.Context, f cmdb.Filters) ([]repo.CI, int, error)
	Get(ctx context.Context, ref string) (repo.CI, error)
	Create(ctx context.Context, name string, in cmdb.CIInput) (string, error)
	Update(ctx context.Context, ref string, in cmdb.CIInput) (repo.CI, error)
	Merge(ctx context.Context, fromRef, intoRef string) error
	Relationships(ctx context.Context, ref string) ([]repo.CIRelation, error)
	AddRelationship(ctx context.Context, in cmdb.RelationshipInput) (string, error)
	Impact(ctx context.Context, ref, direction string, depth int) ([]repo.ImpactRow, error)
	GraphParts(ctx context.Context) ([]repo.CI, []repo.CIRelation, []repo.BusinessService, error)
	ListServices(ctx context.Context) ([]repo.BusinessService, error)
	SearchAssets(ctx context.Context, q, status, class string, limit, offset int) ([]repo.Asset, int, error)
	UpsertAsset(ctx context.Context, tag string, in cmdb.AssetInput) (string, error)
	CheckoutAsset(ctx context.Context, idOrTag string, in cmdb.AssetCheckoutInput) (repo.AssetCustodyEvent, error)
	CheckinAsset(ctx context.Context, idOrTag string, in cmdb.AssetCheckinInput) (repo.AssetCustodyEvent, error)
	ListAssetCustody(ctx context.Context, idOrTag string) ([]repo.AssetCustodyEvent, error)
	ListContracts(ctx context.Context) ([]repo.Contract, error)
	UpsertContract(ctx context.Context, number string, in cmdb.ContractInput) (string, error)
	ListLicenses(ctx context.Context) ([]repo.License, error)
	UpsertLicense(ctx context.Context, name string, in cmdb.LicenseInput) (string, error)
	SubmitInventory(ctx context.Context, items []cmdb.InventoryItem) (*cmdb.InventoryReport, error)
}

func registerCMDBTools(s *mcp.Server, deps Deps) {
	mcp.AddTool(s, &mcp.Tool{
		Name: "cmdb_types_list",
		Description: "Configuration-item taxonomy: type names (needed by ci_create_or_update) " +
			"and their classes. Requires cmdb:read.",
		Annotations: &mcp.ToolAnnotations{Title: "List CI types", ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct{}) (*mcp.CallToolResult, cmdbTypesOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, cmdbTypesOut{}, err
		}
		types, err := deps.CMDB.ListTypes(c.Context(ctx))
		if err != nil {
			return toolErrorOut(errText(err)), cmdbTypesOut{}, nil
		}
		out := cmdbTypesOut{Types: []ciTypeView{}}
		for _, t := range types {
			out.Types = append(out.Types, toCITypeView(t))
		}
		return nil, out, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "cmdb_type_upsert",
		Description: "Create or replace a CI type in the taxonomy (needs cmdb:write). class " +
			"must be one of application|service|hardware|software|network|cloud|database|other. " +
			"ci_create_or_update only accepts types that exist, so build the taxonomy first.",
		Annotations: &mcp.ToolAnnotations{Title: "Upsert CI type"},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		Name        string `json:"name" jsonschema:"type name, unique per tenant"`
		Class       string `json:"class" jsonschema:"structural class from the fixed enum"`
		Description string `json:"description,omitempty"`
	}) (*mcp.CallToolResult, ciIDOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, ciIDOut{}, err
		}
		id, err := deps.CMDB.UpsertType(c.Context(ctx), in.Name, cmdb.TypeInput{Class: in.Class, Description: in.Description})
		if err != nil {
			return toolErrorOut(errText(err)), ciIDOut{}, nil
		}
		return nil, ciIDOut{ID: id, Name: in.Name, Created: true}, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "cmdb_search",
		Description: "Search configuration items by substring (name/description/sys_id) and " +
			"filters: class (application|service|hardware|software|network|cloud|database|other), " +
			"type, status, criticality. Requires cmdb:read.",
		Annotations: &mcp.ToolAnnotations{Title: "Search CMDB", ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in cmdbSearchIn) (*mcp.CallToolResult, cmdbSearchOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, cmdbSearchOut{}, err
		}
		cis, total, err := deps.CMDB.Search(c.Context(ctx), cmdb.Filters{
			Q: in.Q, Class: in.Class, Type: in.Type, Status: in.Status,
			Criticality: in.Criticality, Limit: in.Limit, Offset: in.Offset,
		})
		if err != nil {
			return toolErrorOut(errText(err)), cmdbSearchOut{}, nil
		}
		return nil, cmdbSearchOut{CIs: toCIViews(cis), Total: total}, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "ci_get",
		Description: "One configuration item by name, id, or sys_id, with its direct " +
			"relationships (both directions). Requires cmdb:read.",
		Annotations: &mcp.ToolAnnotations{Title: "Get configuration item", ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		Ref string `json:"ref" jsonschema:"CI name, id, or sys_id"`
	}) (*mcp.CallToolResult, ciGetOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, ciGetOut{}, err
		}
		ci, err := deps.CMDB.Get(c.Context(ctx), in.Ref)
		if err != nil {
			return toolErrorOut(errText(err)), ciGetOut{}, nil
		}
		rels, err := deps.CMDB.Relationships(c.Context(ctx), ci.ID)
		if err != nil {
			return toolErrorOut(errText(err)), ciGetOut{}, nil
		}
		if rels == nil {
			rels = []repo.CIRelation{}
		}
		return nil, ciGetOut{CI: toCIView(ci), Relationships: rels}, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "ci_create_or_update",
		Description: "Create or update a CI by name (needs cmdb:write). Existing CIs get only " +
			"the fields you send. attributes is a free-form JSON object. Relation ends elsewhere " +
			"always accept name/id/sys_id. Requires a valid type from cmdb_types_list on create.",
		Annotations: &mcp.ToolAnnotations{Title: "Create or update CI"},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in ciUpsertIn) (*mcp.CallToolResult, ciIDOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, ciIDOut{}, err
		}
		var attrs json.RawMessage
		if in.Attributes != nil {
			b, err := json.Marshal(in.Attributes)
			if err != nil {
				return toolErrorOut("attributes must be a JSON object"), ciIDOut{}, nil
			}
			attrs = b
		}
		ciIn := cmdb.CIInput{Type: in.Type, Description: in.Description, Status: in.Status,
			UseStatus: in.UseStatus, Criticality: in.Criticality, Attributes: attrs,
			Location: in.Location, SupportGroup: in.SupportGroup, SysID: in.SysID}
		existing, err := deps.CMDB.Get(c.Context(ctx), in.Name)
		if err == nil && existing.ID != "" {
			upd, err := deps.CMDB.Update(c.Context(ctx), existing.ID, ciIn)
			if err != nil {
				return toolErrorOut(errText(err)), ciIDOut{}, nil
			}
			return nil, ciIDOut{ID: upd.ID, Name: upd.Name, Created: false}, nil
		}
		id, err := deps.CMDB.Create(c.Context(ctx), in.Name, ciIn)
		if err != nil {
			return toolErrorOut(errText(err)), ciIDOut{}, nil
		}
		return nil, ciIDOut{ID: id, Name: in.Name, Created: true}, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "ci_relationships_add",
		Description: "Link two CIs (needs cmdb:write). relation is one of depends_on, runs_on, " +
			"hosted_by, load_balanced_by, connects_to, read as `source <relation> target` " +
			"(web-01 runs_on db-01). Impact analysis walks these backwards: if the target dies, " +
			"the source breaks. Structural relations reject cycles; re-adding is idempotent.",
		Annotations: &mcp.ToolAnnotations{Title: "Add CI relationship"},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in cmdbRelIn) (*mcp.CallToolResult, ciIDOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, ciIDOut{}, err
		}
		id, err := deps.CMDB.AddRelationship(c.Context(ctx), cmdb.RelationshipInput{
			Source: in.Source, Target: in.Target, Relation: in.Relation, Notes: in.Notes,
		})
		if err != nil {
			return toolErrorOut(errText(err)), ciIDOut{}, nil
		}
		return nil, ciIDOut{ID: id, Created: true}, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "ci_impact_analysis",
		Description: "Blast radius: direction=impacts answers \"what breaks if this CI dies\" " +
			"(walks depends_on/runs_on/hosted_by backwards; connects_to shows degraded), " +
			"direction=dependencies answers \"what does it need\", both is the full map. " +
			"Each row: name, class, depth, via relation, breaks=breaks|degraded. Requires cmdb:read.",
		Annotations: &mcp.ToolAnnotations{Title: "CMDB impact analysis", ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		CI        string `json:"ci" jsonschema:"CI name, id, or sys_id"`
		Direction string `json:"direction,omitempty" jsonschema:"impacts (default) | dependencies | both"`
		Depth     int    `json:"depth,omitempty" jsonschema:"max hops, default 6, max 12"`
	}) (*mcp.CallToolResult, cmdbImpactOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, cmdbImpactOut{}, err
		}
		rows, err := deps.CMDB.Impact(c.Context(ctx), in.CI, in.Direction, in.Depth)
		if err != nil {
			return toolErrorOut(errText(err)), cmdbImpactOut{}, nil
		}
		out := cmdbImpactOut{CI: in.CI, Direction: orDefault2(in.Direction, "impacts"), Impacts: []impactView{}}
		for _, r := range rows {
			out.Impacts = append(out.Impacts, impactView{
				Name: r.Name, Class: r.Class, Criticality: r.Criticality, Status: r.Status,
				Depth: r.Depth, ParentID: r.ParentID, Via: r.ViaRelation, Breaks: r.Breaks,
			})
		}
		return nil, out, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "service_map",
		Description: "The whole (bounded) service graph: business services, CI nodes, and " +
			"edges — feed to a visualizer or walk it directly. Requires cmdb:read.",
		Annotations: &mcp.ToolAnnotations{Title: "Service graph", ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct{}) (*mcp.CallToolResult, cmdbGraphOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, cmdbGraphOut{}, err
		}
		cis, rels, svcs, err := deps.CMDB.GraphParts(c.Context(ctx))
		if err != nil {
			return toolErrorOut(errText(err)), cmdbGraphOut{}, nil
		}
		if rels == nil {
			rels = []repo.CIRelation{}
		}
		if svcs == nil {
			svcs = []repo.BusinessService{}
		}
		return nil, cmdbGraphOut{CIs: toCIViews(cis), Relationships: rels, Services: svcs}, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "assets_search",
		Description: "Asset ledger: filter by substring (tag/name/serial), status " +
			"(procured|deployed|in_maintenance|retired), class. Shows linked CI and contract. " +
			"Requires cmdb:read.",
		Annotations: &mcp.ToolAnnotations{Title: "Search assets", ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		Q      string `json:"q,omitempty"`
		Status string `json:"status,omitempty"`
		Class  string `json:"class,omitempty"`
		Limit  int    `json:"limit,omitempty"`
		Offset int    `json:"offset,omitempty" jsonschema:"rows to skip; pair with limit to page"`
	}) (*mcp.CallToolResult, cmdbAssetsOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, cmdbAssetsOut{}, err
		}
		assets, total, err := deps.CMDB.SearchAssets(c.Context(ctx), in.Q, in.Status, in.Class, in.Limit, in.Offset)
		if err != nil {
			return toolErrorOut(errText(err)), cmdbAssetsOut{}, nil
		}
		out := cmdbAssetsOut{Total: total, Assets: []assetView{}}
		for _, a := range assets {
			out.Assets = append(out.Assets, assetView{
				ID: a.ID, AssetTag: a.AssetTag, Name: a.Name, Class: a.Class, Status: a.Status,
				SerialNumber: a.SerialNumber, Model: a.Model, Vendor: a.Vendor,
				CIName: a.CIName, AssignedName: a.AssignedName, Location: a.Location,
				CostCenter: a.CostCenter, Cost: a.Cost, ContractNumber: a.ContractNumber,
				WarrantyExpiry: fmtTime(a.WarrantyExpiry),
			})
		}
		return nil, out, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "discovery_submit",
		Description: "Submit an inventory batch (upserts CIs by sys_id; needs cmdb:sync — " +
			"an agent-scoped token). type names a ci_types_list entry, class is the fallback. " +
			"Returns created/updated counts and per-row errors; a bad row never sinks the batch.",
		Annotations: &mcp.ToolAnnotations{Title: "Submit discovery inventory"},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in discoveryIn) (*mcp.CallToolResult, cmdbDiscoveryOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, cmdbDiscoveryOut{}, err
		}
		items := make([]cmdb.InventoryItem, 0, len(in.Items))
		for _, it := range in.Items {
			var attrs json.RawMessage
			if it.Attributes != nil {
				b, err := json.Marshal(it.Attributes)
				if err != nil {
					return toolErrorOut("attributes must be a JSON object"), cmdbDiscoveryOut{}, nil
				}
				attrs = b
			}
			items = append(items, cmdb.InventoryItem{
				SysID: it.SysID, Name: it.Name, Type: it.Type, Class: it.Class,
				Status: it.Status, Criticality: it.Criticality, Description: it.Description,
				Attributes: attrs, Location: it.Location, SupportGroup: it.SupportGroup,
			})
		}
		rep, err := deps.CMDB.SubmitInventory(c.Context(ctx), items)
		if err != nil {
			return toolErrorOut(errText(err)), cmdbDiscoveryOut{}, nil
		}
		return nil, cmdbDiscoveryOut{Created: rep.Created, Updated: rep.Updated, Errors: rep.Errors}, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "ci_merge",
		Description: "Merge a duplicate configuration item (from) into a canonical target CI (into). " +
			"Re-points relationships, tickets, and changes, then deletes the duplicate. Requires cmdb:write.",
		Annotations: &mcp.ToolAnnotations{Title: "Merge duplicate CI"},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		From string `json:"from" jsonschema:"duplicate CI name, id, or sys_id to fold"`
		Into string `json:"into" jsonschema:"canonical target CI name, id, or sys_id"`
	}) (*mcp.CallToolResult, ciIDOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, ciIDOut{}, err
		}
		if err := deps.CMDB.Merge(c.Context(ctx), in.From, in.Into); err != nil {
			return toolErrorOut(errText(err)), ciIDOut{}, nil
		}
		return nil, ciIDOut{ID: in.Into, Name: in.Into}, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "asset_upsert",
		Description: "Create or update an ITAM hardware/software asset by asset_tag (needs cmdb:write). " +
			"status: procured|in_stock|deployed|in_repair|retired|disposed. class: hardware|software|network|cloud|furniture|other.",
		Annotations: &mcp.ToolAnnotations{Title: "Upsert asset"},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in assetUpsertIn) (*mcp.CallToolResult, ciIDOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, ciIDOut{}, err
		}
		id, err := deps.CMDB.UpsertAsset(c.Context(ctx), in.AssetTag, cmdb.AssetInput{
			Name: in.Name, Class: in.Class, SerialNumber: in.SerialNumber,
			Model: in.Model, Vendor: in.Vendor, Status: in.Status,
			CI: in.CI, AssignedTo: in.AssignedTo, Location: in.Location,
			CostCenter: in.CostCenter, Cost: in.Cost, Contract: in.Contract, Notes: in.Notes,
		})
		if err != nil {
			return toolErrorOut(errText(err)), ciIDOut{}, nil
		}
		return nil, ciIDOut{ID: id, Name: in.AssetTag, Created: true}, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "contracts_list",
		Description: "List ITAM vendor support, license, lease, and service contracts. Requires cmdb:read.",
		Annotations: &mcp.ToolAnnotations{Title: "List contracts", ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct{}) (*mcp.CallToolResult, cmdbContractsOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, cmdbContractsOut{}, err
		}
		rows, err := deps.CMDB.ListContracts(c.Context(ctx))
		if err != nil {
			return toolErrorOut(errText(err)), cmdbContractsOut{}, nil
		}
		out := cmdbContractsOut{Contracts: []contractView{}}
		for _, k := range rows {
			out.Contracts = append(out.Contracts, contractView{
				ID: k.ID, Number: k.Number, Title: k.Title, Vendor: k.Vendor,
				Kind: k.Kind, StartDate: fmtTime(k.StartDate), EndDate: fmtTime(k.EndDate),
				Value: k.Value, AutoRenew: k.AutoRenew, Notes: k.Notes,
			})
		}
		return nil, out, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "contract_upsert",
		Description: "Create or update an ITAM contract by contract number (needs cmdb:write). " +
			"kind: support|license|lease|service. Dates are YYYY-MM-DD.",
		Annotations: &mcp.ToolAnnotations{Title: "Upsert contract"},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in contractUpsertIn) (*mcp.CallToolResult, ciIDOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, ciIDOut{}, err
		}
		id, err := deps.CMDB.UpsertContract(c.Context(ctx), in.Number, cmdb.ContractInput{
			Title: in.Title, Vendor: in.Vendor, Kind: in.Kind,
			StartDate: in.StartDate, EndDate: in.EndDate,
			Value: in.Value, AutoRenew: in.AutoRenew, OwnerID: in.OwnerID, Notes: in.Notes,
		})
		if err != nil {
			return toolErrorOut(errText(err)), ciIDOut{}, nil
		}
		return nil, ciIDOut{ID: id, Name: in.Number, Created: true}, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "licenses_list",
		Description: "List software license entitlements, seat counts, and expiry dates. Requires cmdb:read.",
		Annotations: &mcp.ToolAnnotations{Title: "List licenses", ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct{}) (*mcp.CallToolResult, cmdbLicensesOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, cmdbLicensesOut{}, err
		}
		rows, err := deps.CMDB.ListLicenses(c.Context(ctx))
		if err != nil {
			return toolErrorOut(errText(err)), cmdbLicensesOut{}, nil
		}
		out := cmdbLicensesOut{Licenses: []licenseView{}}
		for _, l := range rows {
			out.Licenses = append(out.Licenses, licenseView{
				ID: l.ID, Name: l.Name, Publisher: l.Publisher, PartNumber: l.PartNumber,
				Kind: l.Kind, Seats: l.Seats, UsedSeats: l.UsedSeats,
				ExpiryDate: fmtTime(l.ExpiryDate), Cost: l.Cost, Notes: l.Notes,
			})
		}
		return nil, out, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "license_upsert",
		Description: "Create or update a software license entitlement by name (needs cmdb:write). " +
			"kind: per_user|per_device|per_core|site.",
		Annotations: &mcp.ToolAnnotations{Title: "Upsert license"},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in licenseUpsertIn) (*mcp.CallToolResult, ciIDOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, ciIDOut{}, err
		}
		id, err := deps.CMDB.UpsertLicense(c.Context(ctx), in.Name, cmdb.LicenseInput{
			Publisher: in.Publisher, PartNumber: in.PartNumber, Kind: in.Kind,
			Seats: in.Seats, UsedSeats: in.UsedSeats, ExpiryDate: in.ExpiryDate,
			Cost: in.Cost, Contract: in.Contract, Notes: in.Notes,
		})
		if err != nil {
			return toolErrorOut(errText(err)), ciIDOut{}, nil
		}
		return nil, ciIDOut{ID: id, Name: in.Name, Created: true}, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "asset_checkout",
		Description: "Check out an asset by asset_tag or id to an active tenant user (id or email). " +
			"Transitions status to deployed and appends an immutable custody ledger entry. Requires cmdb:write.",
		Annotations: &mcp.ToolAnnotations{Title: "Check out asset"},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		AssetTag  string `json:"asset_tag" jsonschema:"asset tag or id"`
		User      string `json:"user" jsonschema:"tenant user id or email"`
		Condition string `json:"condition,omitempty"`
		Note      string `json:"note,omitempty"`
	}) (*mcp.CallToolResult, repo.AssetCustodyEvent, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, repo.AssetCustodyEvent{}, err
		}
		ev, err := deps.CMDB.CheckoutAsset(c.Context(ctx), in.AssetTag, cmdb.AssetCheckoutInput{
			User: in.User, Condition: in.Condition, Note: in.Note,
		})
		if err != nil {
			return toolErrorOut(errText(err)), repo.AssetCustodyEvent{}, nil
		}
		return nil, ev, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "asset_checkin",
		Description: "Check in an asset by asset_tag or id back to inventory (clears assigned_to, " +
			"sets status to procured|in_maintenance|retired, and appends a custody ledger entry). Requires cmdb:write.",
		Annotations: &mcp.ToolAnnotations{Title: "Check in asset"},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		AssetTag  string `json:"asset_tag" jsonschema:"asset tag or id"`
		Status    string `json:"status,omitempty" jsonschema:"procured|in_maintenance|retired, default procured"`
		Condition string `json:"condition,omitempty"`
		Note      string `json:"note,omitempty"`
	}) (*mcp.CallToolResult, repo.AssetCustodyEvent, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, repo.AssetCustodyEvent{}, err
		}
		ev, err := deps.CMDB.CheckinAsset(c.Context(ctx), in.AssetTag, cmdb.AssetCheckinInput{
			Status: in.Status, Condition: in.Condition, Note: in.Note,
		})
		if err != nil {
			return toolErrorOut(errText(err)), repo.AssetCustodyEvent{}, nil
		}
		return nil, ev, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "asset_custody_list",
		Description: "List check-out, check-in, repair, and retirement custody events for an asset. Requires cmdb:read.",
		Annotations: &mcp.ToolAnnotations{Title: "List asset custody log", ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		AssetTag string `json:"asset_tag" jsonschema:"asset tag or id"`
	}) (*mcp.CallToolResult, struct {
		Custody []repo.AssetCustodyEvent `json:"custody"`
	}, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, struct {
				Custody []repo.AssetCustodyEvent `json:"custody"`
			}{}, err
		}
		items, err := deps.CMDB.ListAssetCustody(c.Context(ctx), in.AssetTag)
		if err != nil {
			return toolErrorOut(errText(err)), struct {
				Custody []repo.AssetCustodyEvent `json:"custody"`
			}{}, nil
		}
		return nil, struct {
			Custody []repo.AssetCustodyEvent `json:"custody"`
		}{Custody: items}, nil
	})
}

// --- views + input shapes ---------------------------------------------------------

// fmtTime renders an optional timestamp compactly for tool output ("" when nil).
func fmtTime(t *time.Time) string {
	if t == nil {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func orDefault2(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

type ciTypeView struct {
	Name        string `json:"name"`
	Class       string `json:"class"`
	Description string `json:"description,omitempty"`
	IsActive    bool   `json:"is_active"`
	Attributes  any    `json:"attributes"`
}

func toCITypeView(t repo.CIType) ciTypeView {
	return ciTypeView{Name: t.Name, Class: t.Class, Description: t.Description,
		IsActive: t.IsActive, Attributes: decoded(t.Attributes)}
}

type ciView struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	Type         string `json:"type"`
	Class        string `json:"class"`
	SysID        string `json:"sys_id,omitempty"`
	Description  string `json:"description,omitempty"`
	Status       string `json:"status"`
	UseStatus    string `json:"use_status"`
	Criticality  string `json:"criticality"`
	Location     string `json:"location,omitempty"`
	OwnerName    string `json:"owner_name,omitempty"`
	SupportGroup string `json:"support_group,omitempty"`
	Source       string `json:"source"`
	LastSeenAt   string `json:"last_seen_at,omitempty"`
	Attributes   any    `json:"attributes"`
}

func toCIView(c repo.CI) ciView {
	return ciView{ID: c.ID, Name: c.Name, Type: c.TypeName, Class: c.Class,
		SysID: c.SysID, Description: c.Description, Status: c.Status,
		UseStatus: c.UseStatus, Criticality: c.Criticality, Location: c.Location,
		OwnerName: c.OwnerName, SupportGroup: c.SupportGroup, Source: c.Source,
		LastSeenAt: fmtTime(c.LastSeenAt), Attributes: decoded(c.Attributes)}
}

func toCIViews(cis []repo.CI) []ciView {
	out := make([]ciView, 0, len(cis))
	for _, c := range cis {
		out = append(out, toCIView(c))
	}
	return out
}

type impactView struct {
	Name        string `json:"name"`
	Class       string `json:"class"`
	Criticality string `json:"criticality"`
	Status      string `json:"status"`
	Depth       int    `json:"depth"`
	ParentID    string `json:"parent_id,omitempty"`
	Via         string `json:"via"`
	Breaks      string `json:"breaks"`
}

type assetView struct {
	ID             string  `json:"id"`
	AssetTag       string  `json:"asset_tag"`
	Name           string  `json:"name"`
	Class          string  `json:"class"`
	Status         string  `json:"status"`
	SerialNumber   string  `json:"serial_number,omitempty"`
	Model          string  `json:"model,omitempty"`
	Vendor         string  `json:"vendor,omitempty"`
	CIName         string  `json:"ci_name,omitempty"`
	AssignedName   string  `json:"assigned_name,omitempty"`
	Location       string  `json:"location,omitempty"`
	CostCenter     string  `json:"cost_center,omitempty"`
	ContractNumber string  `json:"contract_number,omitempty"`
	WarrantyExpiry string  `json:"warranty_expiry,omitempty"`
	Cost           float64 `json:"cost"`
}

type cmdbTypesOut struct {
	Types []ciTypeView `json:"types"`
}

type cmdbSearchIn struct {
	Q           string `json:"q,omitempty"`
	Class       string `json:"class,omitempty"`
	Type        string `json:"type,omitempty"`
	Status      string `json:"status,omitempty"`
	Criticality string `json:"criticality,omitempty"`
	Limit       int    `json:"limit,omitempty"`
	Offset      int    `json:"offset,omitempty" jsonschema:"rows to skip; pair with limit to page"`
}

type cmdbSearchOut struct {
	CIs   []ciView `json:"cis"`
	Total int      `json:"total"`
}

type ciGetOut struct {
	CI            ciView            `json:"ci"`
	Relationships []repo.CIRelation `json:"relationships"`
}

type ciIDOut struct {
	ID      string `json:"id"`
	Name    string `json:"name,omitempty"`
	Created bool   `json:"created"`
}

type ciUpsertIn struct {
	Name         string         `json:"name" jsonschema:"human name; doubles as the match key"`
	Type         string         `json:"type,omitempty" jsonschema:"ci type name (required on create)"`
	SysID        *string        `json:"sys_id,omitempty"`
	Description  *string        `json:"description,omitempty"`
	Status       *string        `json:"status,omitempty" jsonschema:"operational|in_maintenance|in_testing|defective|retired"`
	UseStatus    *string        `json:"use_status,omitempty" jsonschema:"live|pre-production|retired"`
	Criticality  *string        `json:"criticality,omitempty" jsonschema:"critical|high|medium|low|unknown"`
	Attributes   map[string]any `json:"attributes,omitempty"`
	Location     *string        `json:"location,omitempty"`
	SupportGroup *string        `json:"support_group,omitempty"`
}

type cmdbRelIn struct {
	Source   string `json:"source" jsonschema:"source CI name/id/sys_id"`
	Target   string `json:"target" jsonschema:"target CI name/id/sys_id"`
	Relation string `json:"relation" jsonschema:"depends_on|runs_on|hosted_by|load_balanced_by|connects_to"`
	Notes    string `json:"notes,omitempty"`
}

type cmdbImpactOut struct {
	CI        string       `json:"ci"`
	Direction string       `json:"direction"`
	Impacts   []impactView `json:"impacts"`
}

type cmdbGraphOut struct {
	CIs           []ciView               `json:"cis"`
	Relationships []repo.CIRelation      `json:"relationships"`
	Services      []repo.BusinessService `json:"services"`
}

type cmdbAssetsOut struct {
	Assets []assetView `json:"assets"`
	Total  int         `json:"total"`
}

type discoveryItemIn struct {
	SysID        string         `json:"sys_id"`
	Name         string         `json:"name"`
	Type         string         `json:"type,omitempty"`
	Class        string         `json:"class,omitempty"`
	Status       string         `json:"status,omitempty"`
	Criticality  string         `json:"criticality,omitempty"`
	Description  string         `json:"description,omitempty"`
	Attributes   map[string]any `json:"attributes,omitempty"`
	Location     string         `json:"location,omitempty"`
	SupportGroup string         `json:"support_group,omitempty"`
}

type discoveryIn struct {
	Items []discoveryItemIn `json:"items" jsonschema:"1..500 agent-reported rows"`
}

type cmdbDiscoveryOut struct {
	Created int                      `json:"created"`
	Updated int                      `json:"updated"`
	Errors  []cmdb.InventoryRowError `json:"errors"`
}

type assetUpsertIn struct {
	AssetTag     string  `json:"asset_tag" jsonschema:"unique asset tag"`
	Name         string  `json:"name" jsonschema:"asset display name"`
	Class        string  `json:"class,omitempty" jsonschema:"hardware|software|network|cloud|furniture|other"`
	Status       string  `json:"status,omitempty" jsonschema:"procured|in_stock|deployed|in_repair|retired|disposed"`
	SerialNumber string  `json:"serial_number,omitempty"`
	Model        string  `json:"model,omitempty"`
	Vendor       string  `json:"vendor,omitempty"`
	CI           string  `json:"ci,omitempty"`
	AssignedTo   string  `json:"assigned_to,omitempty"`
	Location     string  `json:"location,omitempty"`
	CostCenter   string  `json:"cost_center,omitempty"`
	Cost         float64 `json:"cost,omitempty"`
	Contract     string  `json:"contract,omitempty"`
	Notes        string  `json:"notes,omitempty"`
}

type contractView struct {
	ID        string  `json:"id"`
	Number    string  `json:"number"`
	Title     string  `json:"title"`
	Vendor    string  `json:"vendor,omitempty"`
	Kind      string  `json:"kind"`
	StartDate string  `json:"start_date,omitempty"`
	EndDate   string  `json:"end_date,omitempty"`
	Value     float64 `json:"value"`
	AutoRenew bool    `json:"auto_renew"`
	Notes     string  `json:"notes,omitempty"`
}

type cmdbContractsOut struct {
	Contracts []contractView `json:"contracts"`
}

type contractUpsertIn struct {
	Number    string  `json:"number" jsonschema:"contract number"`
	Title     string  `json:"title"`
	Vendor    string  `json:"vendor,omitempty"`
	Kind      string  `json:"kind,omitempty" jsonschema:"support|license|lease|service"`
	StartDate string  `json:"start_date,omitempty" jsonschema:"YYYY-MM-DD"`
	EndDate   string  `json:"end_date,omitempty" jsonschema:"YYYY-MM-DD"`
	Value     float64 `json:"value,omitempty"`
	AutoRenew bool    `json:"auto_renew,omitempty"`
	OwnerID   string  `json:"owner_id,omitempty"`
	Notes     string  `json:"notes,omitempty"`
}

type licenseView struct {
	ID         string  `json:"id"`
	Name       string  `json:"name"`
	Publisher  string  `json:"publisher,omitempty"`
	PartNumber string  `json:"part_number,omitempty"`
	Kind       string  `json:"kind"`
	Seats      int     `json:"seats"`
	UsedSeats  int     `json:"used_seats"`
	ExpiryDate string  `json:"expiry_date,omitempty"`
	Cost       float64 `json:"cost"`
	Notes      string  `json:"notes,omitempty"`
}

type cmdbLicensesOut struct {
	Licenses []licenseView `json:"licenses"`
}

type licenseUpsertIn struct {
	Name       string  `json:"name" jsonschema:"license entitlement name"`
	Publisher  string  `json:"publisher,omitempty"`
	PartNumber string  `json:"part_number,omitempty"`
	Kind       string  `json:"kind,omitempty" jsonschema:"per_user|per_device|per_core|site"`
	Seats      int     `json:"seats"`
	UsedSeats  int     `json:"used_seats,omitempty"`
	ExpiryDate string  `json:"expiry_date,omitempty" jsonschema:"YYYY-MM-DD"`
	Cost       float64 `json:"cost,omitempty"`
	Contract   string  `json:"contract,omitempty"`
	Notes      string  `json:"notes,omitempty"`
}
