package catalog

import (
	"encoding/json"
	"testing"

	"github.com/shaneburrell/quikticket/internal/tenant"
)

func TestEntitledWrongShapeFailsClosed(t *testing.T) {
	actor := tenant.Actor{Role: "manager"}
	raw := json.RawMessage(`{"kind":"role","ref":"manager"}`)

	if entitled(raw, actor, nil) {
		t.Fatal("object-shaped entitlements must deny access")
	}
}
