package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
)

// Only native account writes can change these snapshots. An unrelated site
// refresh must not force hundreds of historical encrypted rows to be reread.
func nativeAccountStampSchema() string {
	var ddl strings.Builder
	ddl.WriteString("CREATE TABLE IF NOT EXISTS native_account_stamps(site TEXT PRIMARY KEY, stamp TEXT NOT NULL) WITHOUT ROWID;")
	for _, table := range []string{"sitestatistic", "site_statistic_event"} {
		for _, op := range []string{"INSERT", "UPDATE", "DELETE"} {
			name := "native_account_stamp_" + table + "_" + op
			fmt.Fprintf(&ddl, "DROP TRIGGER IF EXISTS %s; CREATE TRIGGER %s AFTER %s ON %s BEGIN ", name, name, op, table)
			for _, side := range []string{"OLD", "NEW"} {
				if side == "NEW" && op == "DELETE" || side == "OLD" && op == "INSERT" {
					continue
				}
				key := side + ".uid"
				if table == "site_statistic_event" {
					key = "substr(" + side + ".id,1,instr(" + side + ".id,':')-1)"
				}
				fmt.Fprintf(&ddl, "INSERT INTO native_account_stamps VALUES(%s,hex(randomblob(16))) ON CONFLICT(site) DO UPDATE SET stamp=excluded.stamp;", key)
			}
			ddl.WriteString("END;")
		}
	}
	return ddl.String()
}

type nativeAccountEntry struct {
	key     string
	stamp   string
	rows    []accountObservation
	domains []string
	size    int
}
type nativeAccountDomainEntry struct {
	key     string
	domains []string
}
type nativeAccountCache struct {
	mu      sync.Mutex
	entries map[string]nativeAccountEntry
	domains map[string]nativeAccountDomainEntry
	bytes   int
}

func (c *nativeAccountCache) rememberDomains(siteID, key string, domains []string) {
	if siteID == "" || key == "" || len(domains) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.domains == nil || len(c.domains) >= 64 {
		if _, exists := c.domains[siteID]; !exists && c.domains != nil {
			return
		}
	}
	if c.domains == nil {
		c.domains = map[string]nativeAccountDomainEntry{}
	}
	entry := c.domains[siteID]
	if entry.key != key {
		entry = nativeAccountDomainEntry{key: key}
	}
	seen := make(map[string]bool, len(entry.domains)+len(domains))
	for _, domain := range entry.domains {
		seen[domain] = true
	}
	for _, domain := range domains {
		if domain != "" && !seen[domain] {
			seen[domain] = true
			entry.domains = append(entry.domains, domain)
		}
	}
	c.domains[siteID] = entry
}

func (c *nativeAccountCache) knownDomains(siteID, key string) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if entry, ok := c.domains[siteID]; ok && entry.key == key {
		return append([]string(nil), entry.domains...)
	}
	return nil
}

func (a *App) nativeLatestCandidates(ctx context.Context, tx *sql.Tx, site SiteConfig) ([]accountObservation, error) {
	var stamp string
	if err := tx.QueryRowContext(ctx, "SELECT COALESCE((SELECT stamp FROM native_account_stamps WHERE site=?),'')", site.ID).Scan(&stamp); err != nil {
		return nil, err
	}
	siteKey := a.settingsSnapshot().siteAccountKeys[site.ID]
	if siteKey == "" {
		siteKey = tokenHash(string(mustCleanSeedJSON(site)))
	}
	c := &a.nativeAccountCache
	c.mu.Lock()
	cached, ok := c.entries[site.ID]
	hit := ok && cached.key == siteKey && cached.stamp == stamp
	var knownDomains []string
	if ok && cached.key == siteKey && len(cached.domains) > 0 {
		knownDomains = append([]string(nil), cached.domains...)
	}
	c.mu.Unlock()
	if len(knownDomains) == 0 {
		knownDomains = c.knownDomains(site.ID, siteKey)
	}
	if hit {
		return cached.rows, nil
	}
	scope := siteAccountViewScope{latestOnly: true}
	if len(knownDomains) > 0 {
		scope.latestDomains = make(map[string]bool, len(knownDomains))
		for _, domain := range knownDomains {
			scope.latestDomains[domain] = true
		}
	}
	view, err := a.readSiteAccountViewTx(ctx, tx, []SiteConfig{site}, scope)
	if err != nil {
		return nil, err
	}
	// Another site on the same domain may supply a newer good day. Keep all
	// rows that could match it, including failures on or after our last success.
	days := map[string]string{}
	for _, r := range view.Rows {
		if r.Header.Good {
			days[r.Header.Domain] = max(days[r.Header.Domain], r.Header.Day)
		}
	}
	var rows []accountObservation
	for _, r := range view.Rows {
		if r.Header.Day >= days[r.Header.Domain] {
			rows = append(rows, r)
		}
	}
	domainsSet := map[string]bool{}
	for _, domain := range knownDomains {
		domainsSet[domain] = true
	}
	for _, row := range view.Rows {
		if row.Header.Domain != "" {
			domainsSet[row.Header.Domain] = true
		}
	}
	domains := make([]string, 0, len(domainsSet))
	for domain := range domainsSet {
		domains = append(domains, domain)
	}
	c.rememberDomains(site.ID, siteKey, domains)
	encoded, err := json.Marshal(rows)
	if err != nil || len(encoded) > 64<<10 {
		// Large latest views are not cached, but the domain set must survive:
		// otherwise the next refresh falls back to decrypting all history again.
		return rows, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	previous, exists := c.entries[site.ID]
	if c.entries == nil || c.bytes+len(encoded)-previous.size > 512<<10 || len(c.entries) >= 64 && !exists {
		c.entries = make(map[string]nativeAccountEntry)
		c.bytes = 0
	}
	c.bytes += len(encoded) - previous.size
	c.entries[site.ID] = nativeAccountEntry{key: siteKey, stamp: stamp, rows: rows, domains: domains, size: len(encoded)}
	return rows, nil
}

func (a *App) sourceAccountDisplayView(ctx context.Context, tx *sql.Tx, sites []SiteConfig, latest bool, day string) (siteAccountView, error) {
	if latest && a.pluginStore != nil {
		archive, err := a.siteArchiveInSnapshot(ctx, tx)
		if err != nil {
			return siteAccountView{}, err
		}
		native := archive.proof == nil
		for _, site := range sites {
			if strings.Contains(site.ID, ":") {
				native = false
				break
			}
		}
		if native {
			view := siteAccountView{Sites: map[string]SiteConfig{}}
			for _, s := range sites {
				view.Sites[s.ID] = s
				rows, err := a.nativeLatestCandidates(ctx, tx, s)
				if err != nil {
					return view, err
				}
				view.Rows = append(view.Rows, rows...)
			}
			sort.SliceStable(view.Rows, func(i, j int) bool { return view.Rows[i].Order < view.Rows[j].Order })
			return view, nil
		}
	}
	return a.readSiteAccountViewTx(ctx, tx, sites, siteAccountViewScope{day: day})
}
