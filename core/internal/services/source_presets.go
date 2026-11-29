package services

import "github.com/alpkeskin/rota/core/internal/models"

// ListPresets returns the built-in catalog of known proxy providers. Selecting a
// preset in the dashboard pre-fills a new source form; the user only adds their
// own API key for the freemium entries. The six keyless presets are verified
// working endpoints; the two freemium entries wire up auth and use best-known
// base URLs that remain editable in the form (confirm against vendor docs).
func ListPresets() []models.SourcePreset {
	return []models.SourcePreset{
		{
			ID:          "proxyscrape-free",
			Label:       "ProxyScrape (free list)",
			URL:         "https://api.proxyscrape.com/v4/free-proxy-list/get",
			Format:      "text",
			AuthType:    "none",
			QueryParams: map[string]string{"request": "getproxies", "protocol": "{protocol}", "country": "all", "limit": "1000"},
		},
		{
			ID:          "geonode",
			Label:       "Geonode (rich JSON)",
			URL:         "https://proxylist.geonode.com/api/proxy-list",
			Format:      "json",
			AuthType:    "none",
			QueryParams: map[string]string{"limit": "100", "page": "1", "country": "all"},
			Mapping:     models.SourceMapping{ItemsPath: "data", IP: "ip", Port: "port"},
		},
		{
			ID:       "proxifly",
			Label:    "Proxifly (jsDelivr, 5-min refresh)",
			URL:      "https://cdn.jsdelivr.net/gh/proxifly/free-proxy-list@main/proxies/protocols/{protocol}/data.txt",
			Format:   "text",
			AuthType: "none",
		},
		{
			ID:       "openproxylist",
			Label:    "openproxylist.xyz",
			URL:      "https://openproxylist.xyz/{protocol}.txt",
			Format:   "text",
			AuthType: "none",
		},
		{
			ID:          "proxy-list-download",
			Label:       "proxy-list.download",
			URL:         "https://www.proxy-list.download/api/v1/get",
			Format:      "text",
			AuthType:    "none",
			QueryParams: map[string]string{"type": "{protocol}"},
		},
		{
			ID:       "monosans",
			Label:    "monosans/proxy-list (GitHub JSON)",
			URL:      "https://raw.githubusercontent.com/monosans/proxy-list/main/proxies.json",
			Format:   "json",
			AuthType: "none",
			Mapping:  models.SourceMapping{IP: "host", Port: "port"},
		},
		{
			// TODO: confirm the exact list endpoint + header name from webshare.io/docs.
			ID:         "webshare-free",
			Label:      "Webshare (free tier — add your API key)",
			URL:        "https://proxy.webshare.io/api/v2/proxies",
			Format:     "json",
			AuthType:   "api_key",
			AuthHeader: "X-API-Key",
		},
		{
			// TODO: confirm the exact account list endpoint from dashboard.proxyscrape.com.
			ID:         "proxyscrape-account",
			Label:      "ProxyScrape (account / trial — add api-token)",
			URL:        "https://api.proxyscrape.com/v4/account/proxy-list/get",
			Format:     "json",
			AuthType:   "api_key",
			AuthHeader: "api-token",
		},
	}
}
