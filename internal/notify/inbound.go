package notify

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"html"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/mail"
	"regexp"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/encoding/htmlindex"
	"golang.org/x/text/transform"
)

// InboundAttachment is a decoded file attachment extracted from a multipart
// inbound email message.
type InboundAttachment struct {
	FileName    string
	ContentType string
	Data        []byte
}

// Inbound is a parsed incoming notification email: what an email-in gateway
// hands the ticket service.
type Inbound struct {
	From        string
	FromName    string
	CC          []string
	Subject     string
	Body        string
	MessageID   string
	InReplyTo   string
	References  []string
	TicketRef   string
	Attachments []InboundAttachment
	IsHTML      bool
	// AuthResults is the raw Authentication-Results header (all instances).
	// ReplyToken is the plus-address or X-Quik-Reply-Token credential.
	AuthResults string
	ReplyToken  string
	// IsAutoReply marks traffic that smells automatic (RFC 3834 heuristics):
	// vacation notices and out-of-office robots feeding an intake that itself
	// sends notifications would otherwise ping-pong until someone's mailbox
	// quota becomes the outage report.
	IsAutoReply bool
}

// Sentinel errors let a caller distinguish "this mail is incomplete" (a real
// mailbox gets those daily — a gateway may file it with placeholders) from
// "this is not mail at all". Errors.Is callers depend on these identities.
var (
	ErrNoSubject   = errors.New("notify: inbound email has no subject")
	ErrNoBody      = errors.New("notify: inbound email has no readable body")
	ErrInvalidUTF8 = errors.New("notify: inbound email is not valid UTF-8")
	ErrMIMELimit   = errors.New("notify: inbound email exceeds MIME limits")
)

const (
	maxMIMEDepth = 8
	maxMIMEParts = 32
	maxPartBytes = 2 << 20
)

type mimeState struct {
	depth int
	parts int
}

// ParseInbound turns raw RFC-822 bytes into an Inbound. The parse test is the
// acceptance gate for "email creates tickets": subject becomes the title, the
// plain-text part (or de-tagged HTML) becomes the description. Incomplete mail
// returns ErrNoSubject or ErrNoBody — with every field that did parse still
// populated, because lenient gateways still want to file those messages.
func ParseInbound(raw []byte) (Inbound, error) {
	msg, err := mail.ReadMessage(strings.NewReader(string(raw)))
	if err != nil {
		return Inbound{}, fmt.Errorf("notify: parse inbound: %w", err)
	}
	var in Inbound
	in.MessageID = strings.TrimSpace(msg.Header.Get("Message-Id"))
	in.InReplyTo = strings.TrimSpace(msg.Header.Get("In-Reply-To"))
	if refs := strings.Fields(msg.Header.Get("References")); len(refs) > 0 {
		in.References = refs
	}
	in.IsAutoReply = looksAutoReplied(msg.Header)
	if from, err := mail.ParseAddress(msg.Header.Get("From")); err == nil && from != nil {
		in.From = strings.ToLower(from.Address)
		in.FromName = strings.TrimSpace(from.Name)
	}
	if ccRaw := strings.TrimSpace(msg.Header.Get("Cc")); ccRaw != "" {
		if addrs, err := mail.ParseAddressList(ccRaw); err == nil {
			seenCC := map[string]bool{in.From: true}
			for _, a := range addrs {
				addr := strings.ToLower(strings.TrimSpace(a.Address))
				if addr != "" && !seenCC[addr] {
					seenCC[addr] = true
					in.CC = append(in.CC, addr)
				}
			}
		}
	}
	// Real clients encode non-ASCII subjects as RFC 2047 encoded-words.
	if dec, err := (&mime.WordDecoder{}).DecodeHeader(msg.Header.Get("Subject")); err == nil {
		in.Subject = strings.TrimSpace(dec)
	} else {
		in.Subject = strings.TrimSpace(msg.Header.Get("Subject"))
	}
	in.TicketRef = extractTicketRef(in.Subject, in.InReplyTo, in.References)
	in.AuthResults = strings.Join(msg.Header["Authentication-Results"], " ")
	in.ReplyToken = extractReplyToken(msg.Header)

	body, htmlPart, atts, err := extractBodyAndAttachments(msg)
	if err != nil {
		return in, err
	}
	in.Body, in.IsHTML, in.Attachments = stripQuotedReply(body), htmlPart != "", atts
	in.Body = truncateBytes(strings.TrimSpace(in.Body), 64*1024)
	if !utf8.ValidString(in.Subject) || !utf8.ValidString(in.Body) {
		return in, ErrInvalidUTF8
	}
	// Both checks come after extraction so the returned Inbound carries
	// everything that was readable, whichever rule rejects the whole.
	if in.Subject == "" {
		return in, ErrNoSubject
	}
	if in.Body == "" {
		return in, ErrNoBody
	}
	return in, nil
}

// looksAutoReplied applies the RFC 3834 heuristics: Auto-Submitted other
// than "no", the historic X-Autoreply family, or a Precedence that only
// automated systems set. "list" is deliberately NOT in the precedence set:
// mailing-list traffic can be a legitimate intake channel.
// X-Auto-Response-Suppress is a request ("do not autoreply to this
// message"), which Outlook stamps on ordinary mail, so it is not evidence
// the message itself is an autoreply. The narrow interface keeps this
// testable and avoids pinning down mail.Header's exact underlying type.
func looksAutoReplied(h interface{ Get(string) string }) bool {
	if v := strings.ToLower(strings.TrimSpace(h.Get("Auto-Submitted"))); v != "" && v != "no" {
		return true
	}
	for _, hdr := range []string{"X-Autoreply", "X-Auto-Reply", "X-Autorespond"} {
		if v := strings.ToLower(strings.TrimSpace(h.Get(hdr))); v != "" && v != "no" {
			return true
		}
	}
	switch strings.ToLower(strings.TrimSpace(h.Get("Precedence"))) {
	case "junk", "bulk", "auto-replied", "auto-reply", "auto_reply", "auto-notified":
		return true
	}
	return false
}

// extractBody prefers text/plain and falls back to de-tagged text/html, digging
// into multipart structures the way mail clients do.
func extractBody(msg *mail.Message) (plain, htmlBody string, err error) {
	p, h, _, err := extractBodyAndAttachments(msg)
	return p, h, err
}

func extractBodyAndAttachments(msg *mail.Message) (plain, htmlBody string, atts []InboundAttachment, err error) {
	return walkMIME(msg, &mimeState{})
}

func walkMIME(msg *mail.Message, st *mimeState) (plain, htmlBody string, atts []InboundAttachment, err error) {
	if st.depth > maxMIMEDepth {
		return "", "", nil, ErrMIMELimit
	}
	ct := msg.Header.Get("Content-Type")
	mtype, params, perr := mime.ParseMediaType(ct)
	if perr != nil {
		mtype, params = "text/plain", map[string]string{}
	}
	switch {
	case strings.HasPrefix(mtype, "multipart/"):
		st.depth++
		defer func() { st.depth-- }()
		if st.depth > maxMIMEDepth {
			return "", "", nil, ErrMIMELimit
		}
		mr := multipart.NewReader(msg.Body, params["boundary"])
		for {
			p, err := mr.NextPart()
			if err == io.EOF {
				break
			}
			if err != nil {
				return "", "", nil, err
			}
			st.parts++
			if st.parts > maxMIMEParts {
				return "", "", nil, ErrMIMELimit
			}
			data, err := readAtMost(p, maxPartBytes)
			if err != nil {
				return "", "", nil, err
			}
			pct := p.Header.Get("Content-Type")
			pmt, pparams, _ := mime.ParseMediaType(pct)
			if pparams == nil {
				pparams = map[string]string{}
			}
			disp, dparams, _ := mime.ParseMediaType(p.Header.Get("Content-Disposition"))
			if dparams == nil {
				dparams = map[string]string{}
			}
			fname := strings.TrimSpace(dparams["filename"])
			if fname == "" {
				fname = strings.TrimSpace(pparams["name"])
			}
			if fname == "" {
				fname = strings.TrimSpace(p.FileName())
			}
			isAttachment := strings.EqualFold(disp, "attachment") || (fname != "" && !strings.HasPrefix(pmt, "text/plain") && !strings.HasPrefix(pmt, "text/html") && !strings.HasPrefix(pmt, "multipart/"))
			switch {
			case strings.HasPrefix(pmt, "multipart/"):
				nested, err := mail.ReadMessage(strings.NewReader(
					"Content-Type: " + pct + "\r\n\r\n" + string(data)))
				if err != nil {
					continue
				}
				nplain, nhtml, natts, err := walkMIME(nested, st)
				if err != nil {
					return "", "", nil, err
				}
				if plain == "" {
					plain = nplain
				}
				if htmlBody == "" {
					htmlBody = nhtml
				}
				atts = append(atts, natts...)
			case isAttachment:
				rawBytes := decodeCTEBytes(p, data)
				if len(rawBytes) > 0 && len(atts) < 10 {
					if fname == "" {
						fname = "attachment.bin"
					}
					if pmt == "" {
						pmt = "application/octet-stream"
					}
					atts = append(atts, InboundAttachment{
						FileName:    fname,
						ContentType: pmt,
						Data:        rawBytes,
					})
				}
			case strings.HasPrefix(pmt, "text/plain") && plain == "":
				text, err := decodeText(p.Header.Get("Content-Transfer-Encoding"), pparams["charset"], data)
				if err != nil {
					return "", "", nil, err
				}
				plain = text
			case strings.HasPrefix(pmt, "text/html") && htmlBody == "":
				text, err := decodeText(p.Header.Get("Content-Transfer-Encoding"), pparams["charset"], data)
				if err != nil {
					return "", "", nil, err
				}
				htmlBody = text
			}
		}
		if plain != "" {
			return plain, "", atts, nil
		}
		if htmlBody != "" {
			return stripHTML(htmlBody), htmlBody, atts, nil
		}
		return "", "", atts, nil
	case strings.HasPrefix(mtype, "text/html"):
		data, err := readAtMost(msg.Body, maxPartBytes)
		if err != nil {
			return "", "", nil, err
		}
		h, err := decodeText(msg.Header.Get("Content-Transfer-Encoding"), params["charset"], data)
		if err != nil {
			return "", "", nil, err
		}
		return stripHTML(h), h, nil, nil
	default:
		data, err := readAtMost(msg.Body, maxPartBytes)
		if err != nil {
			return "", "", nil, err
		}
		text, err := decodeText(msg.Header.Get("Content-Transfer-Encoding"), params["charset"], data)
		if err != nil {
			return "", "", nil, err
		}
		return text, "", nil, nil
	}
}

func readAtMost(r io.Reader, max int) ([]byte, error) {
	var buf bytes.Buffer
	n, err := io.Copy(&buf, io.LimitReader(r, int64(max)+1))
	if err != nil {
		return nil, err
	}
	if n > int64(max) {
		return nil, ErrMIMELimit
	}
	return buf.Bytes(), nil
}

func decodeCTEBytes(p *multipart.Part, data []byte) []byte {
	switch strings.ToLower(strings.TrimSpace(p.Header.Get("Content-Transfer-Encoding"))) {
	case "base64":
		cleaned := strings.Map(func(r rune) rune {
			if r == '\r' || r == '\n' || r == ' ' || r == '\t' {
				return -1
			}
			return r
		}, string(data))
		if dec, err := base64.StdEncoding.DecodeString(cleaned); err == nil {
			return dec
		}
	case "quoted-printable":
		if dec, err := io.ReadAll(quotedprintable.NewReader(strings.NewReader(string(data)))); err == nil {
			return dec
		}
	}
	return data
}

func decodeText(cte, charsetName string, data []byte) (string, error) {
	raw := data
	switch strings.ToLower(strings.TrimSpace(cte)) {
	case "base64":
		cleaned := strings.Map(func(r rune) rune {
			if r == '\r' || r == '\n' || r == ' ' || r == '\t' {
				return -1
			}
			return r
		}, string(data))
		if dec, err := base64.StdEncoding.DecodeString(cleaned); err == nil {
			raw = dec
		}
	case "quoted-printable":
		if dec, err := io.ReadAll(quotedprintable.NewReader(bytes.NewReader(data))); err == nil {
			raw = dec
		}
	}
	text, err := decodeCharset(raw, charsetName)
	if err != nil {
		return "", err
	}
	if !utf8.ValidString(text) {
		return "", ErrInvalidUTF8
	}
	return text, nil
}

func decodeCharset(data []byte, charsetName string) (string, error) {
	cs := strings.ToLower(strings.TrimSpace(charsetName))
	switch cs {
	case "", "utf-8", "utf8", "us-ascii", "ascii":
		return string(data), nil
	}
	enc, err := htmlindex.Get(cs)
	if err != nil {
		if utf8.Valid(data) {
			return string(data), nil
		}
		return "", ErrInvalidUTF8
	}
	decoded, err := io.ReadAll(transform.NewReader(bytes.NewReader(data), enc.NewDecoder()))
	if err != nil {
		return "", ErrInvalidUTF8
	}
	return string(decoded), nil
}

// truncateBytes cuts s to at most max bytes without splitting a rune.
func truncateBytes(s string, max int) string {
	if max < 0 || len(s) <= max {
		return s
	}
	s = s[:max]
	for len(s) > 0 && !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
}

// TruncateRunes cuts s to at most max runes.
func TruncateRunes(s string, max int) string {
	if max <= 0 {
		return ""
	}
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	i := 0
	for n := 0; n < max && i < len(s); n++ {
		_, size := utf8.DecodeRuneInString(s[i:])
		if size <= 0 {
			break
		}
		i += size
	}
	return s[:i]
}

var plusTokenRe = regexp.MustCompile(`(?i)\+([a-f0-9]{32})@`)

func extractReplyToken(h mail.Header) string {
	if v := strings.TrimSpace(h.Get("X-Quik-Reply-Token")); v != "" {
		return strings.ToLower(v)
	}
	var b strings.Builder
	for _, key := range []string{"To", "Cc", "Delivered-To", "X-Original-To", "Envelope-To"} {
		for _, v := range h[key] {
			b.WriteString(v)
			b.WriteByte(' ')
		}
	}
	if m := plusTokenRe.FindStringSubmatch(b.String()); len(m) > 1 {
		return strings.ToLower(m[1])
	}
	return ""
}

// AuthFromTrusted reports whether Authentication-Results contains dkim=pass
// or spf=pass. When authserv is non-empty, that id must appear in the header.
func AuthFromTrusted(header, authserv string) bool {
	h := strings.ToLower(header)
	if strings.TrimSpace(h) == "" {
		return false
	}
	if id := strings.ToLower(strings.TrimSpace(authserv)); id != "" && !strings.Contains(h, id) {
		return false
	}
	return authPassRe.MatchString(h)
}

var authPassRe = regexp.MustCompile(`(?:^|[\s;])(dkim|spf)=pass(?:$|[\s;])`)

var (
	tagRe         = regexp.MustCompile(`<[^>]*>`)
	spaceRe       = regexp.MustCompile(`[ \t]+`)
	nlRe          = regexp.MustCompile(`\n{3,}`)
	scriptRe      = regexp.MustCompile(`(?is)<(script|style)[^>]*>.*?</(script|style)>`)
	breakRe       = regexp.MustCompile(`(?i)<br\s*/?>`)
	paraRe        = regexp.MustCompile(`(?i)</p\s*>`)
	subjectRefRe  = regexp.MustCompile(`(?i)\[([A-Z]{2,6}-\d+)\]|(?:^|\s)#?((?:INC|REQ|PRB|CHG)-\d+)\b`)
	msgIDRefRe    = regexp.MustCompile(`(?i)<ticket-([a-z]{2,6}-\d+)(?:-[^@>]+)?@`)
	wroteHeaderRe = regexp.MustCompile(`(?i)^On .+ wrote:\s*$`)
)

func extractTicketRef(subject, inReplyTo string, refs []string) string {
	for _, candidate := range append([]string{inReplyTo}, refs...) {
		if m := msgIDRefRe.FindStringSubmatch(candidate); len(m) > 1 {
			return strings.ToUpper(m[1])
		}
	}
	if m := subjectRefRe.FindStringSubmatch(subject); len(m) > 0 {
		if m[1] != "" {
			return strings.ToUpper(m[1])
		}
		if m[2] != "" {
			return strings.ToUpper(m[2])
		}
	}
	return ""
}

// stripQuotedReply removes trailing quoted email history ("On ... wrote:" and
// trailing ">" quote blocks or "-- " signatures) while preserving the new reply
// text above it. If stripping would leave an empty body, the original is kept.
func stripQuotedReply(s string) string {
	lines := strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n")
	var kept []string
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "-----Original Message-----" || strings.HasPrefix(trimmed, "From: ") && i > 0 {
			break
		}
		if wroteHeaderRe.MatchString(trimmed) {
			break
		}
		if line == "-- " || line == "--" {
			break
		}
		kept = append(kept, line)
	}
	// Trim trailing '>' quoted lines from the bottom of kept.
	for len(kept) > 0 && strings.HasPrefix(strings.TrimSpace(kept[len(kept)-1]), ">") {
		kept = kept[:len(kept)-1]
	}
	res := strings.TrimSpace(strings.Join(kept, "\n"))
	if res == "" {
		return strings.TrimSpace(s)
	}
	return res
}

// stripHTML is a deliberate blunt instrument: enough to make a notification email
// readable as plain text, not a full parser. Anything exotic gets flattened.
func stripHTML(s string) string {
	s = scriptRe.ReplaceAllString(s, " ")
	s = breakRe.ReplaceAllString(s, "\n")
	s = paraRe.ReplaceAllString(s, "\n\n")
	s = tagRe.ReplaceAllString(s, "")
	s = html.UnescapeString(s)
	s = spaceRe.ReplaceAllString(s, " ")
	s = nlRe.ReplaceAllString(s, "\n\n")
	return strings.TrimSpace(s)
}
