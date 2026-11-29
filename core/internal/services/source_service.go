package services

import (
	"bufio"
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/alpkeskin/rota/core/internal/models"
	"github.com/alpkeskin/rota/core/internal/repository"
	"github.com/alpkeskin/rota/core/pkg/logger"
	"github.com/alpkeskin/rota/core/pkg/safeworker"
)

// parsedProxy holds the extracted fields from a single proxy list line.
type parsedProxy struct {
	address  string  // host:port
	protocol string  // http|https|socks4|socks4a|socks5 — empty means "use source default"
	username *string // nil if not present
	password *string // nil if not present
}

// Supported formats (auth is always optional):
//
//	host:port
//	host:port:user:pass
//	host:port:meta      (trailing segment ignored, e.g. ip:port:country)
//	user:pass@host:port
//	protocol://host:port
//	protocol://host:port:user:pass
//	protocol://user:pass@host:port
func parseProxyLine(line string) (parsedProxy, bool) {
	line = strings.TrimSpace(line)
	if line == "" || strings.HasPrefix(line, "#") {
		return parsedProxy{}, false
	}

	var proto string
	var user, pass *string

	// ── 1. Strip protocol scheme if present ──────────────────────────────
	if idx := strings.Index(line, "://"); idx != -1 {
		scheme := strings.ToLower(line[:idx])
		switch scheme {
		case "http", "https", "socks4", "socks4a", "socks5":
			proto = scheme
		default:
			// Unknown scheme — treat whole thing as address and hope for the best
		}
		line = line[idx+3:]
	}

	// ── 1.5 host:port:user:pass — colon-separated creds ──────────────────
	// Disambiguated by validating the port: only triggers when the segment
	// between the first two ':' parses as a 1–65535 integer. Skipped for
	// inputs containing '@' (handled by step 2) and bracketed IPv6 hosts.
	if !strings.ContainsRune(line, '@') && !strings.HasPrefix(line, "[") {
		if i1 := strings.IndexByte(line, ':'); i1 > 0 {
			rest := line[i1+1:]
			if i2 := strings.IndexByte(rest, ':'); i2 > 0 {
				portStr := rest[:i2]
				host := line[:i1]

				if port, err := strconv.Atoi(portStr); err == nil && port >= 1 && port <= 65535 && isValidProxyHost(host) {
					tail := rest[i2+1:]
					if iu := strings.IndexByte(tail, ':'); iu > 0 {
						u := tail[:iu]
						p := tail[iu+1:]

						return parsedProxy{
							address:  host + ":" + portStr,
							protocol: proto,
							username: &u,
							password: &p,
						}, true
					}
					// No second ':' in tail → 3-segment form host:port:meta
					// (e.g. ip:port:country from public lists). The trailing
					// segment is metadata, not part of the address.
					return parsedProxy{
						address:  host + ":" + portStr,
						protocol: proto,
					}, true
				}
			}
		}
	}

	// ── 2. Try url.Parse for user:pass@host:port ─────────────────────────
	// Wrap with a fake scheme so url.Parse handles the userinfo correctly.
	parsed, err := url.Parse("x://" + line)
	if err == nil && parsed.Host != "" {
		if ui := parsed.User; ui != nil {
			u := ui.Username()
			if u != "" {
				user = &u
			}
			if p, ok := ui.Password(); ok && p != "" {
				pass = &p
			}
		}

		host := parsed.Host
		// url.Parse puts host:port in Host
		if !strings.Contains(host, ":") {
			return parsedProxy{}, false // no port — unusable
		}

		return parsedProxy{
			address:  host,
			protocol: proto,
			username: user,
			password: pass,
		}, true
	}

	// ── 3. Fallback: bare host:port (no userinfo) ─────────────────────────
	if strings.Contains(line, ":") {
		return parsedProxy{address: line, protocol: proto}, true
	}

	return parsedProxy{}, false
}

// isValidProxyHost reports whether s looks like a usable proxy host:
// a non-empty IPv4/IPv6 literal or a hostname-shaped token (letters,
// digits, dots, hyphens — no spaces or URL metacharacters).
func isValidProxyHost(s string) bool {
	if s == "" || strings.ContainsAny(s, " \t\r\n/?#@") {
		return false
	}

	if net.ParseIP(s) != nil {
		return true
	}

	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z',
			r >= 'A' && r <= 'Z',
			r >= '0' && r <= '9',
			r == '-', r == '.', r == '_':
		default:
			return false
		}
	}

	return true
}

// ProxyTester is the subset of HealthChecker used by SourceService.
type ProxyTester interface {
	CheckAllProxies(ctx context.Context) ([]models.ProxyTestResult, error)
}

// SourceService fetches proxy lists from remote URLs and imports them into the DB.
type SourceService struct {
	sourceRepo *repository.SourceRepository
	proxyRepo  *repository.ProxyRepository
	poolRepo   *repository.PoolRepository
	geoSvc     *GeoIPService
	secretRepo *repository.SecretRepository
	geoQueue   *geoQueue
	tester     ProxyTester // optional: auto health-check after import
	logger     *logger.Logger
	client     *http.Client

	mu       sync.Mutex
	fetching bool // guarded by mu: true while a fetchDueSources batch is running
	stopCh   chan struct{}

	// geoSyncMu guards geoSyncLast: re-sync of auto pools after a geo batch
	// is throttled to at most once every 5 minutes.
	geoSyncMu   sync.Mutex
	geoSyncLast time.Time
}

// NewSourceService creates a new SourceService.
func NewSourceService(
	sourceRepo *repository.SourceRepository,
	proxyRepo *repository.ProxyRepository,
	poolRepo *repository.PoolRepository,
	geoSvc *GeoIPService,
	secretRepo *repository.SecretRepository,
	log *logger.Logger,
) *SourceService {
	return &SourceService{
		sourceRepo: sourceRepo,
		proxyRepo:  proxyRepo,
		poolRepo:   poolRepo,
		geoSvc:     geoSvc,
		secretRepo: secretRepo,
		geoQueue:   newGeoQueue(),
		logger:     log,
		client:     &http.Client{Timeout: 30 * time.Second},
		stopCh:     make(chan struct{}),
	}
}

// SetHealthChecker sets the proxy tester for auto health checks after import.
func (s *SourceService) SetHealthChecker(t ProxyTester) {
	s.tester = t
}

// StoreSecret persists a source's auth secret (API key / password). Called by the
// API handler after create/update when the client supplied a secret. An empty
// secret is a no-op so an omitted field never wipes a stored value.
func (s *SourceService) StoreSecret(ctx context.Context, sourceID int, secret string) error {
	if s.secretRepo == nil || secret == "" {
		return nil
	}
	return s.secretRepo.Set(ctx, sourceSecretKey(sourceID), secret)
}

// ForgetSecret removes a source's auth secret. Called on source deletion.
func (s *SourceService) ForgetSecret(ctx context.Context, sourceID int) error {
	if s.secretRepo == nil {
		return nil
	}
	return s.secretRepo.Delete(ctx, sourceSecretKey(sourceID))
}

// Start runs a background goroutine that checks for due sources every
// minute, plus the geo enrichment worker.
func (s *SourceService) Start(ctx context.Context) {
	go func() {
		ticker := time.NewTicker(1 * time.Minute)
		defer ticker.Stop()
		s.logger.Info("source service started")
		for {
			select {
			case <-ticker.C:
				safeworker.Call(s.logger, "source_fetch", func() {
					s.fetchDueSources(ctx)
				})
			case <-ctx.Done():
				s.logger.Info("source service stopped")
				return
			}
		}
	}()
	s.StartGeoWorker(ctx)
}

// StartGeoWorker runs the single geo enrichment consumer. Every 300 ms it
// drains the in-memory queue (falling back to the DB backlog when the queue
// is empty), resolves geo data via the GeoIPService, and writes the results
// back to the DB.
func (s *SourceService) StartGeoWorker(ctx context.Context) {
	go func() {
		ticker := time.NewTicker(300 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				safeworker.Call(s.logger, "geo_enrich", func() {
					s.geoWorkerTick(ctx)
				})
			case <-ctx.Done():
				s.logger.Info("geo enrichment worker stopped")
				return
			}
		}
	}()
}

// geoWorkerTick is one pass of the geo enrichment worker.
func (s *SourceService) geoWorkerTick(ctx context.Context) {
	// 1. Collect addresses: in-memory queue first, then the DB backlog.
	// The drain size is provider-aware: the local MaxMind DB is drained
	// faster (LocalBatchSize) than the external ip-api (BatchSize).
	drainSize := s.geoSvc.DrainBatchSize()
	addresses := s.geoQueue.Drain(drainSize)
	if len(addresses) == 0 {
		addresses = s.drainGeoBacklog(ctx, drainSize)
	}

	// 2. Refresh the queue-state metrics (in-memory depth + DB backlog).
	dbBacklog := s.countGeoBacklog(ctx)
	s.geoSvc.SetQueueState(s.geoQueue.Len(), dbBacklog)

	if len(addresses) == 0 {
		return
	}

	// 3. Normalize and dedupe by IP (ip -> address). Addresses that cannot
	// be looked up (unparseable, reserved) are marked processed so they stop
	// matching the DB backlog query — otherwise they are re-drained every
	// tick forever.
	ipToAddr := make(map[string]string, len(addresses))
	var ips []netip.Addr
	var skipped []string
	for _, addr := range addresses {
		ip, reason := ExtractPublicIP(addr)
		if reason != "" {
			skipped = append(skipped, addr)
			continue
		}
		key := ip.String()
		if _, seen := ipToAddr[key]; !seen {
			ipToAddr[key] = addr
			ips = append(ips, ip)
		}
	}
	if len(skipped) > 0 {
		s.markGeoSkipped(ctx, skipped)
	}
	if len(ips) == 0 {
		return
	}

	// 4. Enrich.
	updated, failures, err := s.geoSvc.EnrichBatch(ctx, ips)
	if err != nil {
		s.logger.Warn("geo batch failed", "ips", len(ips), "error", err)
	}

	// 5. Persist successes (keyed by address).
	geoByAddr := make(map[string]models.GeoInfo, len(updated))
	for ip, geo := range updated {
		if addr, ok := ipToAddr[ip]; ok {
			geoByAddr[addr] = geo
		}
	}
	if n := s.updateGeo(ctx, geoByAddr); n > 0 {
		s.geoSvc.RecordIPsUpdated(n)
		s.scheduleGeoPoolSync(ctx)
	}

	for _, f := range failures {
		// Retryable failures stay in the DB backlog and come back on a
		// later drain; permanent ones are logged for visibility.
		s.logger.Warn("geo enrichment failed for ip",
			"ip", f.IP, "reason", f.Reason, "retryable", f.Retryable)
	}

	s.logger.Info("geo batch processed",
		"addresses", len(addresses),
		"ips", len(ips),
		"updated", len(geoByAddr),
		"failed", len(failures),
		"db_backlog", dbBacklog,
	)
}

// drainGeoBacklog pulls up to limit addresses without geo data from the DB —
// the restart-safe fallback when the in-memory queue is empty.
func (s *SourceService) drainGeoBacklog(ctx context.Context, limit int) []string {
	if limit <= 0 {
		limit = 100
	}
	rows, err := s.proxyRepo.GetDB().Pool.Query(ctx,
		`SELECT address FROM proxies WHERE country_code IS NULL AND geo_updated_at IS NULL LIMIT $1`, limit)
	if err != nil {
		s.logger.Warn("geo backlog drain query failed", "error", err)
		return nil
	}
	defer rows.Close()

	var addresses []string
	for rows.Next() {
		var addr string
		if err := rows.Scan(&addr); err != nil {
			continue
		}
		addresses = append(addresses, addr)
	}
	return addresses
}

// countGeoBacklog counts proxies without geo data (the work still to do).
func (s *SourceService) countGeoBacklog(ctx context.Context) int {
	var n int
	err := s.proxyRepo.GetDB().Pool.QueryRow(ctx,
		`SELECT COUNT(*)::int FROM proxies WHERE country_code IS NULL`).Scan(&n)
	if err != nil {
		s.logger.Warn("failed to count geo backlog", "error", err)
		return 0
	}
	return n
}

// scheduleGeoPoolSync re-syncs auto pools after a geo batch changed rows,
// throttled to at most once every 5 minutes.
func (s *SourceService) scheduleGeoPoolSync(ctx context.Context) {
	s.geoSyncMu.Lock()
	if time.Since(s.geoSyncLast) < 5*time.Minute {
		s.geoSyncMu.Unlock()
		return
	}
	s.geoSyncLast = time.Now()
	s.geoSyncMu.Unlock()
	go s.syncAllPools(ctx)
}

// FetchNow fetches a single source immediately (called from API handler).
func (s *SourceService) FetchNow(ctx context.Context, sourceID int) (*models.ProxySource, int, error) {
	src, err := s.sourceRepo.GetByID(ctx, sourceID)
	if err != nil || src == nil {
		return nil, 0, fmt.Errorf("source not found: %w", err)
	}
	imported, total, fetchErr := s.fetchAndImport(ctx, src)
	_ = s.sourceRepo.UpdateFetchResult(ctx, src.ID, imported, total, fetchErr)
	if fetchErr != nil {
		return src, 0, fetchErr
	}
	updated, _ := s.sourceRepo.GetByID(ctx, src.ID)
	return updated, imported, nil
}

// fetchDueSources finds all sources that are overdue and fetches them.
func (s *SourceService) fetchDueSources(ctx context.Context) {
	// Only guard the shared "am I already fetching?" flag with the mutex — never
	// hold it across the network fetch/import loop below (which can take minutes).
	s.mu.Lock()
	if s.fetching {
		s.mu.Unlock()
		return
	}
	s.fetching = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.fetching = false
		s.mu.Unlock()
	}()

	sources, err := s.sourceRepo.GetDueForFetch(ctx)
	if err != nil {
		s.logger.Error("failed to get due sources", "error", err)
		return
	}
	for _, src := range sources {
		srcCopy := src
		imported, total, fetchErr := s.fetchAndImport(ctx, &srcCopy)
		if updateErr := s.sourceRepo.UpdateFetchResult(ctx, src.ID, imported, total, fetchErr); updateErr != nil {
			s.logger.Error("failed to update source fetch result", "source_id", src.ID, "error", updateErr)
		}
		if fetchErr != nil {
			s.logger.Error("failed to fetch source", "source_id", src.ID, "url", src.URL, "error", fetchErr)
		} else {
			s.logger.Info("fetched source",
				"source_id", src.ID, "name", src.Name,
				"imported", imported, "total", total)
		}
	}

	// After all sources are fetched, re-sync all auto_sync pools
	go s.syncAllPools(ctx)
}

// syncAllPools re-syncs all auto_sync pools — called after a fetch batch completes
func (s *SourceService) syncAllPools(ctx context.Context) {
	synced, err := s.poolRepo.SyncAllAutoSyncPools(ctx)
	if err != nil {
		s.logger.Error("auto pool sync after fetch failed", "error", err)
	} else if synced > 0 {
		s.logger.Info("auto-synced pools after fetch", "pools", synced)
	}
}

// fetchAndImport downloads the list, parses it, and upserts proxies.
// Returns (imported, total, err):
//   - imported = number of NEW proxies created this fetch
//   - total    = total number of parseable proxy lines returned by the source
func (s *SourceService) fetchAndImport(ctx context.Context, src *models.ProxySource) (int, int, error) {
	finalURL, err := buildSourceURL(src)
	if err != nil {
		return 0, 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, finalURL, nil)
	if err != nil {
		return 0, 0, fmt.Errorf("failed to build request: %w", err)
	}
	req.Header.Set("User-Agent", "Rota-SourceFetcher/1.0")

	// Load the source's secret (if any) and apply the configured auth. The
	// secret value is never written to the logs.
	secret := ""
	if s.secretRepo != nil && src.AuthType != "" && src.AuthType != "none" {
		secret, _ = s.secretRepo.Get(ctx, sourceSecretKey(src.ID))
	}
	if err := applyAuth(req, src, secret); err != nil {
		return 0, 0, err
	}

	resp, err := s.client.Do(req)
	if err != nil {
		return 0, 0, fmt.Errorf("fetch failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return 0, 0, fmt.Errorf("unexpected HTTP %d from %s", resp.StatusCode, src.URL)
	}

	var parsed []parsedProxy
	switch src.Format {
	case "", "text":
		parsed, err = parseProxyList(resp.Body)
	case "json":
		parsed, err = parseJSONList(resp.Body, src.Mapping)
	case "csv":
		parsed, err = parseCSVList(resp.Body, src.Mapping)
	default:
		return 0, 0, fmt.Errorf("unknown source format %q", src.Format)
	}
	if err != nil {
		return 0, 0, fmt.Errorf("parse failed: %w", err)
	}
	total := len(parsed)
	if total == 0 {
		return 0, 0, nil
	}

	// Build upsert requests — protocol from line takes priority over source default
	requests := make([]models.CreateProxyRequest, 0, total)
	addresses := make([]string, 0, total)
	for _, p := range parsed {
		proto := src.Protocol
		if p.protocol != "" {
			proto = p.protocol
		}
		requests = append(requests, models.CreateProxyRequest{
			Address:  p.address,
			Protocol: proto,
			Username: p.username,
			Password: p.password,
			SourceID: &src.ID,
		})
		addresses = append(addresses, p.address)
	}

	created, _ := s.bulkUpsert(ctx, requests)

	// Stamp every address present in this fetch as "last seen now" so the
	// soft-cleanup cron knows they're still live.
	if err := s.sourceRepo.MarkSeen(ctx, src.ID, addresses); err != nil {
		s.logger.Warn("failed to mark proxies as seen", "source_id", src.ID, "error", err)
	}

	// Per-source soft cleanup: delete proxies that have been absent from this
	// source's fetch output for longer than cleanup_days.
	if src.CleanupEnabled && src.CleanupDays > 0 {
		deleted, err := s.sourceRepo.DeleteStaleForSource(ctx, src.ID, src.CleanupDays)
		if err != nil {
			s.logger.Warn("source cleanup failed", "source_id", src.ID, "error", err)
		} else if deleted > 0 {
			s.logger.Info("source cleanup removed stale proxies",
				"source_id", src.ID, "deleted", deleted, "threshold_days", src.CleanupDays)
		}
	}

	// Queue geo enrichment — the geo worker drains it (and the DB backlog)
	// in the background under the ip-api rate limit.
	if queued := s.geoQueue.Enqueue(addresses); queued > 0 {
		s.logger.Info("geo enrichment queued",
			"source_id", src.ID, "added", queued, "queue_len", s.geoQueue.Len())
	}

	return created, total, nil
}

// bulkUpsert upserts proxies. Returns (created, failed).
// Uses Upsert so that username/password from the list update existing entries.
func (s *SourceService) bulkUpsert(ctx context.Context, proxies []models.CreateProxyRequest) (int, int) {
	created := 0
	failed := 0
	for _, req := range proxies {
		_, status, err := s.proxyRepo.Upsert(ctx, req)
		if err != nil {
			failed++
		} else if status == "created" {
			created++
		}
		// "updated" counts neither as created nor failed — it's an update
	}
	return created, failed
}

// updateGeo writes geo data for the given addresses to the DB.
// Returns the number of rows written.
func (s *SourceService) updateGeo(ctx context.Context, geos map[string]models.GeoInfo) int {
	if len(geos) == 0 {
		return 0
	}

	updated := 0
	for addr, geo := range geos {
		if _, err := s.proxyRepo.GetDB().Pool.Exec(ctx, `
			UPDATE proxies SET
				country_code   = $1,
				country_name   = $2,
				region_name    = $3,
				city_name      = $4,
				latitude       = $5,
				longitude      = $6,
				isp            = $7,
				geo_updated_at = NOW()
			WHERE address = $8
		`, geo.CountryCode, geo.CountryName, geo.RegionName, geo.CityName,
			geo.Latitude, geo.Longitude, geo.ISP, addr,
		); err != nil {
			s.logger.Warn("failed to update geo for proxy", "address", addr, "error", err)
		} else {
			updated++
		}
	}
	return updated
}

// markGeoSkipped stamps addresses that can never be enriched (unparseable or
// reserved IPs) with geo_updated_at so they leave the DB backlog.
func (s *SourceService) markGeoSkipped(ctx context.Context, addresses []string) {
	for _, addr := range addresses {
		if _, err := s.proxyRepo.GetDB().Pool.Exec(ctx,
			`UPDATE proxies SET geo_updated_at = NOW()
			 WHERE address = $1 AND geo_updated_at IS NULL`, addr,
		); err != nil {
			s.logger.Warn("failed to mark geo-skipped proxy", "address", addr, "error", err)
		}
	}
}

// EnrichAll queues geo enrichment for all proxies that have no geo data yet
// (no LIMIT — the whole backlog). It returns the number of addresses placed
// in the queue; the geo worker processes them in the background under the
// ip-api rate limit and re-syncs auto pools as rows get geo data.
func (s *SourceService) EnrichAll(ctx context.Context) (int, error) {
	rows, err := s.proxyRepo.GetDB().Pool.Query(ctx,
		`SELECT address FROM proxies WHERE country_code IS NULL`)
	if err != nil {
		return 0, err
	}
	defer rows.Close()

	var addresses []string
	for rows.Next() {
		var addr string
		if err := rows.Scan(&addr); err != nil {
			continue
		}
		addresses = append(addresses, addr)
	}

	queued := s.geoQueue.Enqueue(addresses)
	if queued > 0 {
		s.logger.Info("geo enrichment queued from EnrichAll",
			"queued", queued, "queue_len", s.geoQueue.Len())
	}
	return queued, nil
}

// Bounds on how much we're willing to read from a single (possibly hostile)
// proxy source, and how long one line may be.
const (
	maxSourceBytes = 32 << 20 // 32 MiB total per source response
	maxLineBytes   = 1 << 20  // 1 MiB per line (bufio default is 64 KiB)
)

// parseProxyList parses a proxy list file, one entry per line.
// Returns a slice of parsedProxy; invalid lines are silently skipped.
// The reader is bounded with an io.LimitReader so an oversized/hostile source
// can't blow up memory, and the scanner buffer is raised so a single long line
// doesn't trip bufio.ErrTooLong and fail the whole fetch.
func parseProxyList(r io.Reader) ([]parsedProxy, error) {
	var proxies []parsedProxy
	scanner := bufio.NewScanner(io.LimitReader(r, maxSourceBytes))
	scanner.Buffer(make([]byte, 0, 64*1024), maxLineBytes)
	for scanner.Scan() {
		if p, ok := parseProxyLine(scanner.Text()); ok {
			proxies = append(proxies, p)
		}
	}
	return proxies, scanner.Err()
}

// sourceSecretKey is the system_secrets key under which a source's auth secret
// (API key / password) is stored.
func sourceSecretKey(id int) string {
	return fmt.Sprintf("source_auth:%d", id)
}

// placeholderRe matches {name} placeholders in a source URL.
var placeholderRe = regexp.MustCompile(`\{([a-zA-Z0-9_]+)\}`)

// applyAuth sets the authentication for a request according to the source's
// auth_type. secret is the stored secret value (API key or password).
func applyAuth(req *http.Request, src *models.ProxySource, secret string) error {
	switch src.AuthType {
	case "", "none":
		// no auth
	case "api_key":
		h := src.AuthHeader
		if h == "" {
			h = "X-API-Key"
		}
		req.Header.Set(h, secret)
	case "bearer":
		req.Header.Set("Authorization", "Bearer "+secret)
	case "basic":
		req.SetBasicAuth(src.AuthUsername, secret)
	case "query":
		p := src.AuthHeader
		if p == "" {
			p = "key"
		}
		q := req.URL.Query()
		q.Set(p, secret)
		req.URL.RawQuery = q.Encode()
	default:
		return fmt.Errorf("unknown auth type %q", src.AuthType)
	}
	return nil
}

// buildSourceURL resolves {placeholder} tokens in the source URL and appends its
// query_params. Placeholders are substituted from the query_params map plus the
// source's protocol; params not consumed as placeholders become the query string.
func buildSourceURL(src *models.ProxySource) (string, error) {
	u, err := url.Parse(src.URL)
	if err != nil {
		return "", fmt.Errorf("invalid source url: %w", err)
	}

	// Placeholder values: query params first, then the source protocol, so that
	// {protocol} always resolves to the source's own protocol even if a param is
	// also named "protocol".
	vars := make(map[string]string, len(src.QueryParams)+1)
	for k, v := range src.QueryParams {
		vars[k] = v
	}
	vars["protocol"] = src.Protocol

	consumed := map[string]bool{}
	subst := func(s string) string {
		return placeholderRe.ReplaceAllStringFunc(s, func(match string) string {
			key := match[1 : len(match)-1]
			if val, ok := vars[key]; ok {
				consumed[key] = true
				return val
			}
			return match
		})
	}
	u.Path = subst(u.Path)

	q := u.Query()
	for k, v := range src.QueryParams {
		if !consumed[k] {
			q.Set(k, subst(v))
		}
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// parseJSONList parses a JSON proxy list. m.ItemsPath points at the array of
// records (empty = root is the array); each record is an object whose fields are
// named by m.IP / m.Port / m.User / m.Pass. Bare-string array elements are also
// accepted and parsed as plain ip:port lines.
func parseJSONList(r io.Reader, m models.SourceMapping) ([]parsedProxy, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxSourceBytes))
	if err != nil {
		return nil, err
	}
	var root any
	if err := json.Unmarshal(data, &root); err != nil {
		return nil, fmt.Errorf("invalid json: %w", err)
	}

	ipField := m.IP
	if ipField == "" {
		ipField = "ip"
	}
	portField := m.Port
	if portField == "" {
		portField = "port"
	}

	var proxies []parsedProxy
	for _, item := range navigateJSON(root, m.ItemsPath) {
		switch rec := item.(type) {
		case string:
			if p, ok := parseProxyLine(rec); ok {
				proxies = append(proxies, p)
			}
		case map[string]any:
			ip := jsonString(rec[ipField])
			port := jsonString(rec[portField])
			if ip == "" || port == "" {
				continue
			}
			pp := parsedProxy{address: ip + ":" + port}
			if m.User != "" {
				if u := jsonString(rec[m.User]); u != "" {
					pp.username = &u
				}
			}
			if m.Pass != "" {
				if p := jsonString(rec[m.Pass]); p != "" {
					pp.password = &p
				}
			}
			proxies = append(proxies, pp)
		}
	}
	return proxies, nil
}

// navigateJSON walks a dotted path through nested maps and indexed slices to
// reach an array of records. It returns nil if the path does not resolve to a
// slice. An empty path treats the root itself as the array.
func navigateJSON(root any, path string) []any {
	cur := root
	if path == "" {
		if arr, ok := cur.([]any); ok {
			return arr
		}
		return nil
	}
	for _, part := range strings.Split(path, ".") {
		switch node := cur.(type) {
		case map[string]any:
			cur = node[part]
		case []any:
			i, err := strconv.Atoi(part)
			if err != nil || i < 0 || i >= len(node) {
				return nil
			}
			cur = node[i]
		default:
			return nil
		}
	}
	if arr, ok := cur.([]any); ok {
		return arr
	}
	return nil
}

// jsonString renders a decoded JSON value as a string. Integral floats are
// rendered without a trailing .0 so ports (often delivered as JSON numbers)
// come out clean.
func jsonString(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case float64:
		if t == math.Trunc(t) && math.Abs(t) < 1e15 {
			return strconv.FormatInt(int64(t), 10)
		}
		return strconv.FormatFloat(t, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(t)
	case nil:
		return ""
	default:
		return fmt.Sprintf("%v", t)
	}
}

// parseCSVList parses a CSV proxy list. Column positions are resolved from the
// header row using the names in m (falling back to "ip"/"host" and "port").
func parseCSVList(r io.Reader, m models.SourceMapping) ([]parsedProxy, error) {
	reader := csv.NewReader(io.LimitReader(r, maxSourceBytes))
	reader.FieldsPerRecord = -1 // tolerate ragged rows
	records, err := reader.ReadAll()
	if err != nil {
		return nil, err
	}
	if len(records) < 2 {
		return nil, nil
	}

	idx := make(map[string]int, len(records[0]))
	for i, h := range records[0] {
		idx[strings.ToLower(strings.TrimSpace(h))] = i
	}
	col := func(names ...string) int {
		for _, n := range names {
			if i, ok := idx[strings.ToLower(n)]; ok {
				return i
			}
		}
		return -1
	}
	ipCol := col(m.IP, "ip", "host", "address")
	portCol := col(m.Port, "port")
	userCol := col(m.User, "user", "username", "login")
	passCol := col(m.Pass, "pass", "password")

	var proxies []parsedProxy
	for _, rec := range records[1:] {
		get := func(c int) string {
			if c >= 0 && c < len(rec) {
				return strings.TrimSpace(rec[c])
			}
			return ""
		}
		ip := get(ipCol)
		port := get(portCol)
		if ip == "" || port == "" {
			continue
		}
		pp := parsedProxy{address: ip + ":" + port}
		if u := get(userCol); u != "" {
			pp.username = &u
		}
		if p := get(passCol); p != "" {
			pp.password = &p
		}
		proxies = append(proxies, pp)
	}
	return proxies, nil
}
