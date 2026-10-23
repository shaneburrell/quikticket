package mcpsrv

import (
	"context"
	"encoding/json"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/shaneburrell/quikticket/internal/catalog"
	"github.com/shaneburrell/quikticket/internal/repo"
)

// CatalogService is the request-catalog half of the machine surface: an agent
// can shop, order, and (as a manager) decide orders exactly as the web can.
type CatalogService interface {
	Browse(ctx context.Context) ([]repo.CatalogCategory, []catalog.BrowseItem, error)
	Order(ctx context.Context, in catalog.OrderInput) (repo.CatalogOrder, error)
	Get(ctx context.Context, ref string) (repo.CatalogOrder, error)
	Search(ctx context.Context, f catalog.OrderFilter) ([]repo.CatalogOrder, int, error)
	Decide(ctx context.Context, ref string, approve bool, comment string) (repo.CatalogOrder, string, error)
	Cancel(ctx context.Context, ref string) (repo.CatalogOrder, error)
}

func registerCatalogTools(s *mcp.Server, deps Deps) {
	mcp.AddTool(s, &mcp.Tool{
		Name: "catalog_list",
		Description: "Everything in the request catalog: categories and items with prices, " +
			"form schema (JSON Schema subset to fill before ordering) and an entitled flag " +
			"for this caller. Requires catalog:read.",
		Annotations: &mcp.ToolAnnotations{Title: "Browse catalog", ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct{}) (*mcp.CallToolResult, catalogBrowseOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, catalogBrowseOut{}, err
		}
		cats, items, err := deps.Catalog.Browse(c.Context(ctx))
		if err != nil {
			return toolErrorOut(errText(err)), catalogBrowseOut{}, nil
		}
		return nil, browseOut(cats, items), nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "catalog_order",
		Description: "Order catalog items (1..20 lines): {items:[{item, quantity, form_data}]}. " +
			"form_data must satisfy the item's form_schema (see catalog_list). Orders with any " +
			"approval_required item wait for a manager; otherwise fulfillment starts at once. " +
			"Returns the ORD- order and its parent REQ ticket. Requires catalog:order.",
		Annotations: &mcp.ToolAnnotations{Title: "Order catalog items", DestructiveHint: boolPtr(false)},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		Reason string `json:"reason,omitempty" jsonschema:"why this is needed — approvers read this"`
		Items  []struct {
			Item     string         `json:"item" jsonschema:"catalog item name"`
			Quantity int            `json:"quantity,omitempty"`
			FormData map[string]any `json:"form_data,omitempty"`
		} `json:"items"`
	}) (*mcp.CallToolResult, catalogOrderOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, catalogOrderOut{}, err
		}
		var lines []catalog.OrderLine
		for _, li := range in.Items {
			form, _ := json.Marshal(li.FormData)
			if string(form) == "null" {
				form = nil
			}
			lines = append(lines, catalog.OrderLine{Item: li.Item, Quantity: li.Quantity, FormData: form})
		}
		o, err := deps.Catalog.Order(c.Context(ctx), catalog.OrderInput{Reason: in.Reason, Items: lines})
		if err != nil {
			return toolErrorOut(errText(err)), catalogOrderOut{}, nil
		}
		return nil, orderOut(o, ""), nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "catalog_order_get",
		Description: "One order with lines, stamped tasks, state and the parent request ticket. Requires catalog:read.",
		Annotations: &mcp.ToolAnnotations{Title: "Get catalog order", ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		Order string `json:"order" jsonschema:"ORD- number or id"`
	}) (*mcp.CallToolResult, catalogOrderOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, catalogOrderOut{}, err
		}
		o, err := deps.Catalog.Get(c.Context(ctx), in.Order)
		if err != nil {
			return toolErrorOut(errText(err)), catalogOrderOut{}, nil
		}
		return nil, orderOut(o, ""), nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "catalog_orders",
		Description: "List orders: state filter (pending_approval|fulfillment|fulfilled|rejected|cancelled), mine=true for the caller's own. Requires catalog:read.",
		Annotations: &mcp.ToolAnnotations{Title: "Search orders", ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		State  string `json:"state,omitempty"`
		Mine   bool   `json:"mine,omitempty"`
		Limit  int    `json:"limit,omitempty"`
		Offset int    `json:"offset,omitempty" jsonschema:"rows to skip; pair with limit to page"`
	}) (*mcp.CallToolResult, catalogSearchOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, catalogSearchOut{}, err
		}
		orders, total, err := deps.Catalog.Search(c.Context(ctx), catalog.OrderFilter{State: in.State, Mine: in.Mine, Limit: in.Limit, Offst: in.Offset})
		if err != nil {
			return toolErrorOut(errText(err)), catalogSearchOut{}, nil
		}
		out := catalogSearchOut{Total: total, Orders: []catalogOrderView{}}
		for _, o := range orders {
			out.Orders = append(out.Orders, orderView(o))
		}
		return nil, out, nil
	})

	decide := func(approve bool) func(context.Context, *mcp.CallToolRequest, orderDecideIn) (*mcp.CallToolResult, catalogOrderOut, error) {
		return func(ctx context.Context, req *mcp.CallToolRequest, in orderDecideIn) (*mcp.CallToolResult, catalogOrderOut, error) {
			c, err := deps.caller(ctx, req)
			if err != nil {
				return nil, catalogOrderOut{}, err
			}
			o, outcome, err := deps.Catalog.Decide(c.Context(ctx), in.Order, approve, in.Comment)
			if err != nil {
				return toolErrorOut(errText(err)), catalogOrderOut{}, nil
			}
			return nil, orderOut(o, outcome), nil
		}
	}

	mcp.AddTool(s, &mcp.Tool{
		Name: "catalog_approve",
		Description: "Approve the active step on a pending order (candidates only — normally the " +
			"manager step). On approval, fulfillment creates the child tickets under the parent REQ. " +
			"Requires catalog:read.",
		Annotations: &mcp.ToolAnnotations{Title: "Approve order"},
	}, decide(true))

	mcp.AddTool(s, &mcp.Tool{
		Name:        "catalog_reject",
		Description: "Reject a pending order (candidates only). Voids the approval and tells the requester. Requires catalog:read.",
		Annotations: &mcp.ToolAnnotations{Title: "Reject order"},
	}, decide(false))

	mcp.AddTool(s, &mcp.Tool{
		Name:        "catalog_cancel_order",
		Description: "Cancel your own pending or in-fulfillment order. Requires catalog:order.",
		Annotations: &mcp.ToolAnnotations{Title: "Cancel order"},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		Order string `json:"order"`
	}) (*mcp.CallToolResult, catalogOrderOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, catalogOrderOut{}, err
		}
		o, err := deps.Catalog.Cancel(c.Context(ctx), in.Order)
		if err != nil {
			return toolErrorOut(errText(err)), catalogOrderOut{}, nil
		}
		return nil, orderOut(o, ""), nil
	})
}

type orderDecideIn struct {
	Order   string `json:"order" jsonschema:"ORD- number or id"`
	Comment string `json:"comment,omitempty"`
}

// --- views -------------------------------------------------------------------

type catalogBrowseOut struct {
	Categories []catalogCategoryView `json:"categories"`
	Items      []catalogItemView     `json:"items"`
}

type catalogCategoryView struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	SortOrder   int    `json:"sort_order"`
}

type catalogItemView struct {
	Name        string `json:"name"`
	Category    string `json:"category,omitempty"`
	Description string `json:"description,omitempty"`
	PriceCents  int64  `json:"price_cents"`
	FormSchema  any    `json:"form_schema"`
	Fulfillment any    `json:"fulfillment"`
	Generates   string `json:"generates"`
	GenerateCfg any    `json:"generate_config"`
	ApprovalReq bool   `json:"approval_required"`
	Entitled    bool   `json:"entitled"`
}

type catalogOrderView struct {
	Number        string `json:"number"`
	State         string `json:"state"`
	Reason        string `json:"reason,omitempty"`
	CostCents     int64  `json:"cost_cents"`
	Requester     string `json:"requester,omitempty"`
	RequestTicket string `json:"request_ticket_number,omitempty"`
	Lines         any    `json:"lines"`
	CreatedAt     string `json:"created_at"`
}

type catalogOrderOut struct {
	Order   catalogOrderView `json:"order"`
	Outcome string           `json:"outcome,omitempty"`
}

type catalogSearchOut struct {
	Orders []catalogOrderView `json:"orders"`
	Total  int                `json:"total"`
}

func browseOut(cats []repo.CatalogCategory, items []catalog.BrowseItem) catalogBrowseOut {
	out := catalogBrowseOut{Categories: []catalogCategoryView{}, Items: []catalogItemView{}}
	for _, c := range cats {
		out.Categories = append(out.Categories, catalogCategoryView{Name: c.Name, Description: c.Description, SortOrder: c.SortOrder})
	}
	for _, it := range items {
		out.Items = append(out.Items, catalogItemView{
			Name: it.Name, Category: it.CategoryName, Description: it.Description,
			PriceCents: it.PriceCents, FormSchema: decoded(it.FormSchema),
			Fulfillment: decoded(it.Fulfillment), Generates: it.Generates,
			GenerateCfg: decoded(it.GenConfig), ApprovalReq: it.ApprovalReq, Entitled: it.Entitled,
		})
	}
	return out
}

func orderView(o repo.CatalogOrder) catalogOrderView {
	lines := []map[string]any{}
	for _, li := range o.Items {
		lines = append(lines, map[string]any{
			"item": li.ItemName, "quantity": li.Quantity,
			"form_data": decoded(li.FormData), "tasks": decoded(li.Tasks), "state": li.State,
		})
	}
	return catalogOrderView{
		Number: o.Number, State: o.State, Reason: o.Reason, CostCents: o.CostCents,
		Requester: o.RequesterName, RequestTicket: o.RequestTicketNum,
		Lines: lines, CreatedAt: fmtTime(&o.CreatedAt),
	}
}

func orderOut(o repo.CatalogOrder, outcome string) catalogOrderOut {
	return catalogOrderOut{Order: orderView(o), Outcome: outcome}
}
