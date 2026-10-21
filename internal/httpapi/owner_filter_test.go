package httpapi

import "testing"

// ownerFilter is the contract for ?owner= on the changes and CMDB lists:
// empty passes, "me" becomes the viewer, a uuid passes through, everything
// else is a clean bad-filter (junk used to reach the ::uuid cast as a 500).
func TestOwnerFilter(t *testing.T) {
	const me = "01a135ee-f971-74df-b4a2-d4922f9ce08b"
	if v, err := ownerFilter("", me); err != nil || v != "" {
		t.Errorf("empty: %q %v", v, err)
	}
	if v, err := ownerFilter("me", me); err != nil || v != me {
		t.Errorf(`"me": got %q want %v (err %v)`, v, me, err)
	}
	if v, err := ownerFilter(me, me); err != nil || v != me {
		t.Errorf("uuid: %q %v", v, err)
	}
	for _, junk := range []string{"someone@demo.local", "admin", "01a135ee", "me ", "ME"} {
		if _, err := ownerFilter(junk, me); err == nil {
			t.Errorf("junk %q must be a bad filter", junk)
		}
	}
}
