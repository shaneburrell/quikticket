package notify

import (
	"net/mail"
	"regexp"
	"strings"
)

var dmarcHeaderFromRE = regexp.MustCompile(`(?i)\bheader\.from=([a-z0-9._-]+)`)

// DMARCPassAligned reports whether the message carries a passing DMARC result
// whose header.from organizational domain aligns with the parsed From address.
// Inbound mail must not elevate untrusted From headers to staff authority
// without this signal from the receiving MTA.
func DMARCPassAligned(from string, h mail.Header) bool {
	from = strings.ToLower(strings.TrimSpace(from))
	if from == "" {
		return false
	}
	fromDomain := addrDomain(from)
	if fromDomain == "" {
		return false
	}
	for key, lines := range h {
		if !strings.HasPrefix(strings.ToLower(key), "authentication-results") {
			continue
		}
		for _, line := range lines {
			if dmarcPassAlignedLine(line, fromDomain) {
				return true
			}
		}
	}
	return false
}

func dmarcPassAlignedLine(authResults, fromDomain string) bool {
	lower := strings.ToLower(authResults)
	if !strings.Contains(lower, "dmarc=pass") {
		return false
	}
	m := dmarcHeaderFromRE.FindStringSubmatch(authResults)
	if len(m) < 2 {
		return false
	}
	return domainsAlign(strings.ToLower(m[1]), fromDomain)
}

func addrDomain(addr string) string {
	at := strings.LastIndex(addr, "@")
	if at < 0 || at == len(addr)-1 {
		return ""
	}
	return strings.ToLower(addr[at+1:])
}

func domainsAlign(hdrFrom, fromDomain string) bool {
	hdrFrom = strings.TrimPrefix(strings.ToLower(hdrFrom), ".")
	fromDomain = strings.TrimPrefix(fromDomain, ".")
	if hdrFrom == "" || fromDomain == "" {
		return false
	}
	if hdrFrom == fromDomain {
		return true
	}
	return strings.HasSuffix(fromDomain, "."+hdrFrom) || strings.HasSuffix(hdrFrom, "."+fromDomain)
}
