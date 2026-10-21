package repo

import "testing"

func TestSplitFingerprint(t *testing.T) {
	fp := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	if got, body := splitFingerprint(idempotencyFPPrefix + fp + `{"ok":true}`); got != fp || body != `{"ok":true}` {
		t.Errorf("stored: %q %q", got, body)
	}
	if got, body := splitFingerprint(idempotencyFPPrefix + fp); got != fp || body != "" {
		t.Errorf("in-progress: %q %q", got, body)
	}
	if got, body := splitFingerprint(`{"legacy":1}`); got != "" || body != `{"legacy":1}` {
		t.Errorf("legacy row must replay untouched: %q %q", got, body)
	}
}
