package notify

import (
	"net/mail"
	"testing"
)

func TestDMARCPassAligned(t *testing.T) {
	hdr := mail.Header{
		"Authentication-Results": {
			"mx.example.com; spf=pass; dkim=pass; dmarc=pass header.from=example.com",
		},
	}
	if !DMARCPassAligned("pat@example.com", hdr) {
		t.Fatal("expected dmarc=pass with aligned header.from")
	}
	if DMARCPassAligned("pat@evil.test", hdr) {
		t.Fatal("misaligned From must not pass")
	}
	if !DMARCPassAligned("pat@mail.example.com", hdr) {
		t.Fatal("subdomain aligned to header.from must pass")
	}
	hdrMisalign := mail.Header{
		"Authentication-Results": {
			"mx.example.com; dmarc=pass header.from=other.com",
		},
	}
	if DMARCPassAligned("pat@example.com", hdrMisalign) {
		t.Fatal("dmarc pass with wrong header.from must not align")
	}
	hdrFail := mail.Header{
		"Authentication-Results": {
			"mx.example.com; dmarc=fail header.from=example.com",
		},
	}
	if DMARCPassAligned("pat@example.com", hdrFail) {
		t.Fatal("dmarc=fail must not pass")
	}
}
