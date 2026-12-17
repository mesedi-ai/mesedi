package webhooks

import (
	"net/url"
	"strings"
)

// Webhook addresses can carry their own access token (Slack and Discord
// put it in the path), so a copy of the address outside the webhook's own
// setting shows scheme and host only (outside review round 7; owner
// decision G8, 3 December 2026).

// HostOnly returns the address as scheme and host, with "/..." when there
// was more, or "(address hidden)" when it cannot be read.
func HostOnly(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "(address hidden)"
	}
	out := u.Scheme + "://" + u.Host
	if (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		out += "/..."
	}
	return out
}

// HideURL replaces every copy of the address in msg (as given, and as Go
// prints it) with HostOnly, so an error message or log line can be kept
// without the token.
func HideURL(raw, msg string) string {
	if raw == "" || msg == "" {
		return msg
	}
	short := HostOnly(raw)
	forms := []string{raw}
	if u, err := url.Parse(raw); err == nil {
		forms = append(forms, u.String(), u.Redacted())
	}
	for _, f := range forms {
		if f != "" && f != short {
			msg = strings.ReplaceAll(msg, f, short)
		}
	}
	return msg
}
