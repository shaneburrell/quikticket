package notify

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestQuietHours(t *testing.T) {
	// Wraps midnight in Berlin (October: UTC+2).
	raw := json.RawMessage(`{"start":"22:00","end":"07:00","tz":"Europe/Berlin"}`)
	q, err := parseQuiet(raw)
	if err != nil {
		t.Fatalf("parseQuiet: %v", err)
	}
	evening := time.Date(2026, 10, 11, 21, 30, 0, 0, time.UTC) // 23:30 Berlin → quiet
	if !q.InQuiet(evening) {
		t.Fatal("23:30 Berlin should be quiet")
	}
	morning := time.Date(2026, 10, 11, 5, 0, 0, 0, time.UTC) // 07:00 Berlin → over
	if q.InQuiet(morning) {
		t.Fatal("07:00 sharp should be the end of quiet")
	}
	night := time.Date(2026, 10, 11, 3, 0, 0, 0, time.UTC) // 05:00 Berlin → quiet
	if !q.InQuiet(night) {
		t.Fatal("05:00 Berlin should be quiet")
	}
	day := time.Date(2026, 10, 11, 12, 0, 0, 0, time.UTC) // 14:00 Berlin → awake
	if q.InQuiet(day) {
		t.Fatal("afternoon must not be quiet")
	}
	next := q.NextActive(night)
	if got := next.In(q.loc()); got.Hour() != 7 && got.Minute() != 0 {
		t.Fatalf("NextActive should land on 07:00 local, got %v", got)
	}
	if !next.After(night) {
		t.Fatalf("NextActive(%v) = %v, must be in the future", night, next)
	}

	// Same-day window (lunch nap 12:00-13:00 UTC).
	q2, err := parseQuiet(json.RawMessage(`{"start":"12:00","end":"13:00","tz":"UTC"}`))
	if err != nil {
		t.Fatalf("parseQuiet same-day: %v", err)
	}
	at := time.Date(2026, 10, 11, 12, 30, 0, 0, time.UTC)
	if !q2.InQuiet(at) {
		t.Fatal("12:30 should be inside 12:00-13:00")
	}
	if q2.NextActive(at).Hour() != 13 {
		t.Fatalf("same-day window must end at 13:00 UTC, got %v", q2.NextActive(at))
	}
}

func TestQuietValidation(t *testing.T) {
	bad := []string{`{}`, `{"start":"25:00","end":"07:00"}`, `{"start":"22:00","end":"07:00","tz":"Mars/Olympus"}`, `{"start":"22:00","end":"22:00"}`}
	for _, b := range bad {
		if b == `{}` {
			q, err := parseQuiet(json.RawMessage(b))
			if err != nil || !q.Empty() {
				t.Fatalf("%s: want empty quiet, no error; got %+v %v", b, q, err)
			}
			continue
		}
		if _, err := parseQuiet(json.RawMessage(b)); err == nil {
			t.Fatalf("%s should fail validation", b)
		}
	}
}

func TestNextDigest(t *testing.T) {
	before := time.Date(2026, 10, 11, 6, 0, 0, 0, time.UTC)
	if got := NextDigest(before, 8); got.Hour() != 8 && got.Day() != 11 {
		t.Fatalf("before digest hour: got %v, want 08:00 same day", got)
	}
	after := time.Date(2026, 10, 11, 9, 0, 0, 0, time.UTC)
	got := NextDigest(after, 8)
	if got.Day() != 12 || got.Hour() != 8 {
		t.Fatalf("after digest hour: got %v, want 08:00 next day", got)
	}
	exact := time.Date(2026, 10, 11, 8, 0, 0, 0, time.UTC)
	if NextDigest(exact, 8).Day() != 12 {
		t.Fatal("exactly at the hour must schedule the next day (strictly after)")
	}
}

func TestParseInboundPlain(t *testing.T) {
	raw := []byte("From: Pat <pat@example.com>\r\n" +
		"Subject: VPN keeps dropping\r\n" +
		"Content-Type: text/plain; charset=utf-8\r\n" +
		"\r\n" +
		"Every ~20 minutes the tunnel resets. Restarting helps for an hour.\r\n")
	in, err := ParseInbound(raw)
	if err != nil {
		t.Fatalf("ParseInbound: %v", err)
	}
	if in.From != "pat@example.com" {
		t.Fatalf("from: %q", in.From)
	}
	if in.Subject != "VPN keeps dropping" {
		t.Fatalf("subject: %q", in.Subject)
	}
	if !strings.Contains(in.Body, "tunnel resets") || in.IsHTML {
		t.Fatalf("body: %q (isHTML %v)", in.Body, in.IsHTML)
	}
}

func TestParseInboundMultipartPrefersPlain(t *testing.T) {
	raw := []byte("From: pat@example.com\r\n" +
		"Subject: hi\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: multipart/alternative; boundary=XX\r\n" +
		"\r\n" +
		"--XX\r\n" +
		"Content-Type: text/html\r\n\r\n" +
		"<p><b>HTML</b> only here</p>\r\n" +
		"--XX\r\n" +
		"Content-Type: text/plain\r\n\r\n" +
		"plain wins\r\n" +
		"--XX--\r\n")
	in, err := ParseInbound(raw)
	if err != nil {
		t.Fatalf("ParseInbound multipart: %v", err)
	}
	if in.Body != "plain wins" {
		t.Fatalf("multipart must prefer text/plain, got %q", in.Body)
	}
}

func TestParseInboundHTMLFallbackAndSubjectless(t *testing.T) {
	htmlOnly := []byte("From: pat@example.com\r\n" +
		"Subject: <b>styled</b> subject\r\n" +
		"Content-Type: text/html\r\n\r\n" +
		"<html><style>body{}</style><p>Line <i>one</i></p><br>two</html>")
	in, err := ParseInbound(htmlOnly)
	if err != nil {
		t.Fatalf("ParseInbound html: %v", err)
	}
	if !in.IsHTML || !strings.Contains(in.Body, "Line one") || strings.Contains(in.Body, "<") {
		t.Fatalf("html fallback: %q", in.Body)
	}
	if strings.Contains(in.Subject, "<") {
		t.Logf("subject keeps markup (%q) — acceptable: it becomes a ticket title verbatim", in.Subject)
	}
	if _, err := ParseInbound([]byte("From: x@y.z\r\n\r\nno subject here")); err == nil {
		t.Fatal("subjectless email must be rejected")
	}
}

func TestParseInboundDecodesLatin1(t *testing.T) {
	raw := []byte("From: pat@example.com\r\n" +
		"Subject: cafe\r\n" +
		"Content-Type: text/plain; charset=iso-8859-1\r\n\r\n" +
		"caf\xe9\r\n")
	in, err := ParseInbound(raw)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(in.Body, "café") || !utf8.ValidString(in.Body) {
		t.Fatalf("latin-1 body: %q", in.Body)
	}
}

func TestTruncateRunesDoesNotSplit(t *testing.T) {
	got := TruncateRunes("ééé", 2)
	if got != "éé" || !utf8.ValidString(got) {
		t.Fatalf("truncate %q", got)
	}
}

func TestRenderTemplates(t *testing.T) {
	title, body := render("ticket_assigned", Data{Number: "INC-1", Title: "VPN down", Status: "in_progress", Detail: "high", ActorName: "Ada", Link: "http://x/tickets/INC-1"})
	if title != "Assigned to you: INC-1 VPN down" {
		t.Fatalf("title: %q", title)
	}
	if !strings.Contains(body, "Ada put INC-1 on your queue") || !strings.Contains(body, "http://x/tickets/INC-1") {
		t.Fatalf("body: %q", body)
	}
	// Unknown kind must still produce something, never silence.
	title, _ = render("made_up_kind", Data{Number: "INC-9", Detail: "happened"})
	if !strings.Contains(title, "INC-9") {
		t.Fatalf("fallback title: %q", title)
	}
}

func TestPrefsInputValidate(t *testing.T) {
	good := PrefsInput{Channels: map[string]bool{"in_app": true, "email": false}, Digest: "daily"}
	if err := good.Validate(nil); err != nil {
		t.Fatalf("good prefs rejected: %v", err)
	}
	if err := (PrefsInput{Channels: map[string]bool{"carrier_pigeon": true}}).Validate(nil); err == nil {
		t.Fatal("unknown channel must fail")
	}
	if err := (PrefsInput{Digest: "weekly"}).Validate(nil); err == nil {
		t.Fatal("unknown digest must fail")
	}
	if err := (PrefsInput{QuietHours: json.RawMessage(`{"start":"99:99","end":"07:00"}`)}).Validate(nil); err == nil {
		t.Fatal("bad quiet hours must fail")
	}
}

func TestResolveQuietHoursKeepsStoredWhenOmitted(t *testing.T) {
	stored := json.RawMessage(`{"start":"22:00","end":"07:00","tz":"UTC"}`)
	if got := string(resolveQuietHours(nil, stored)); got != string(stored) {
		t.Fatalf("omitted hours cleared stored value: %s", got)
	}
	if got := string(resolveQuietHours(json.RawMessage(`{}`), stored)); got != `{}` {
		t.Fatalf("explicit empty object should clear, got %s", got)
	}
	if got := string(resolveQuietHours(json.RawMessage(`[]`), stored)); got != `{}` {
		t.Fatalf("explicit empty array should clear, got %s", got)
	}
}
