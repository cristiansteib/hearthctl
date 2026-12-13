package cloudflare

import (
	"net/url"
	"strings"
)

// TokenDashboardURL is the Cloudflare dashboard page for creating API tokens.
const TokenDashboardURL = "https://dash.cloudflare.com/profile/api-tokens"

// tokenTemplateKeys prefills a token with Zone:Read + DNS:Edit.
const tokenTemplateKeys = `[{"key":"zone","type":"read"},{"key":"dns","type":"edit"}]`

// TokenTemplateURL returns the dashboard URL prefilled with the least-privilege
// template (Zone:Read, DNS:Edit) and tokenName.
func TokenTemplateURL(tokenName string) string {
	q := "permissionGroupKeys=" + queryEscape(tokenTemplateKeys)
	if tokenName != "" {
		q += "&name=" + queryEscape(tokenName)
	}
	return TokenDashboardURL + "?" + q
}

func queryEscape(s string) string { return strings.ReplaceAll(url.QueryEscape(s), "+", "%20") }
