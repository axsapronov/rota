package models

import "time"

// SourceMapping describes how to extract proxy fields from a JSON or CSV source
// response. For JSON, ItemsPath is a dotted path to the array of records (empty
// means the JSON root is the array). For CSV, the field names are matched against
// the header row. Empty IP/Port fall back to "ip"/"host" and "port".
type SourceMapping struct {
	ItemsPath string `json:"items_path"`
	IP        string `json:"ip"`
	Port      string `json:"port"`
	User      string `json:"user"`
	Pass      string `json:"pass"`
}

// ProxySource represents a remote URL that provides a list of proxies
type ProxySource struct {
	ID              int        `json:"id"`
	Name            string     `json:"name"`
	URL             string     `json:"url"`
	Protocol        string     `json:"protocol"`
	Enabled         bool       `json:"enabled"`
	IntervalMinutes int        `json:"interval_minutes"`
	LastFetchedAt   *time.Time `json:"last_fetched_at,omitempty"`
	LastCount       int        `json:"last_count"` // newly imported on last fetch
	LastTotal       int        `json:"last_total"` // total lines returned on last fetch
	LastError       *string    `json:"last_error,omitempty"`
	CleanupEnabled  bool       `json:"cleanup_enabled"` // per-source opt-in soft cleanup
	CleanupDays     int        `json:"cleanup_days"`    // delete proxies stale for this many days
	CreatedAt       time.Time  `json:"created_at"`
	UpdatedAt       time.Time  `json:"updated_at"`

	AuthType     string            `json:"auth_type"`     // none|api_key|bearer|basic|query
	AuthHeader   string            `json:"auth_header"`   // header name (api_key) / query param name (query)
	AuthUsername string            `json:"auth_username"` // basic auth username
	Format       string            `json:"format"`        // text|json|csv
	Mapping      SourceMapping     `json:"mapping"`
	QueryParams  map[string]string `json:"query_params"`
}

// CreateProxySourceRequest is the payload for creating a source
type CreateProxySourceRequest struct {
	Name            string            `json:"name"     validate:"required"`
	URL             string            `json:"url"      validate:"required"`
	Protocol        string            `json:"protocol" validate:"required,oneof=http https socks4 socks4a socks5"`
	Enabled         bool              `json:"enabled"`
	IntervalMinutes int               `json:"interval_minutes" validate:"min=1"`
	CleanupEnabled  bool              `json:"cleanup_enabled"`
	CleanupDays     int               `json:"cleanup_days" validate:"omitempty,min=1,max=365"`
	AuthType        string            `json:"auth_type"    validate:"omitempty,oneof=none api_key bearer basic query"`
	AuthHeader      string            `json:"auth_header"`
	AuthUsername    string            `json:"auth_username"`
	Format          string            `json:"format"       validate:"omitempty,oneof=text json csv"`
	Mapping         SourceMapping     `json:"mapping"`
	QueryParams     map[string]string `json:"query_params"`
	AuthSecret      string            `json:"auth_secret"` // input-only; stored in system_secrets, never returned
}

// UpdateProxySourceRequest is the payload for updating a source
type UpdateProxySourceRequest struct {
	Name            string             `json:"name"`
	URL             string             `json:"url"`
	Protocol        string             `json:"protocol" validate:"omitempty,oneof=http https socks4 socks4a socks5"`
	Enabled         *bool              `json:"enabled"`
	IntervalMinutes int                `json:"interval_minutes" validate:"omitempty,min=1"`
	CleanupEnabled  *bool              `json:"cleanup_enabled"`
	CleanupDays     int                `json:"cleanup_days" validate:"omitempty,min=1,max=365"`
	AuthType        *string            `json:"auth_type"    validate:"omitempty,oneof=none api_key bearer basic query"`
	AuthHeader      *string            `json:"auth_header"`
	AuthUsername    *string            `json:"auth_username"`
	Format          *string            `json:"format"       validate:"omitempty,oneof=text json csv"`
	Mapping         *SourceMapping     `json:"mapping"`
	QueryParams     *map[string]string `json:"query_params"`
	AuthSecret      string             `json:"auth_secret"` // input-only; empty leaves the stored secret unchanged
}

// SourcePreset is a built-in known provider that pre-fills a new source form.
type SourcePreset struct {
	ID          string            `json:"id"`
	Label       string            `json:"label"`
	URL         string            `json:"url"`
	Format      string            `json:"format"`
	AuthType    string            `json:"auth_type"`
	AuthHeader  string            `json:"auth_header"`
	QueryParams map[string]string `json:"query_params"`
	Mapping     SourceMapping     `json:"mapping"`
}
