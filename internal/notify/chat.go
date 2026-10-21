package notify

import (
	"encoding/json"
	"strings"
)

// chatCard is one human notification rendered for a chat platform. These are
// deliberately stubs in the Day-14 sense: plain text cards, no interactive
// buttons, no threading, nothing inbound. What they do deliver is the same
// prose the inbox shows, formatted the way each platform's incoming webhook
// expects, so a room sees "agent moved INC-1042 — fix" instead of raw JSON.
type chatCard struct {
	title string
	body  string // already ends with the link line from the template
	link  string
}

// payload renders the platform card body. ok=false means "no card available"
// (unknown platform, or the event produced no human text) and the caller
// falls back to the raw event JSON rather than sending an empty card.
func (cc chatCard) payload(platform string) ([]byte, bool) {
	if cc.title == "" {
		return nil, false
	}
	switch platform {
	case "slack":
		b, err := json.Marshal(map[string]string{
			"text": "*" + cc.title + "*\n" + cc.body,
		})
		return b, err == nil
	case "msteams":
		// MessageCard is the shape every Teams connector still accepts.
		b, err := json.Marshal(map[string]any{
			"@type":      "MessageCard",
			"@context":   "https://schema.org/extensions",
			"title":      cc.title,
			"text":       strings.ReplaceAll(cc.body, "\n", "<br>"),
			"themeColor": "0076D6",
			"potentialAction": []map[string]string{{
				"@type": "OpenUrl", "name": "Open in quikticket", "target": cc.link,
			}},
		})
		return b, err == nil
	}
	return nil, false
}
