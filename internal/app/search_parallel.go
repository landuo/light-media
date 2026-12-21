package app

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"sync"
	"time"

	"light-media/internal/catalog"
	"light-media/internal/decision"
	"light-media/internal/priorityrules"
	"light-media/internal/sites"
)

const concurrentBackgroundSearchSites = 5
const siteSearchTimeout = 45 * time.Second

// MoviePilot gives each site search 30 seconds. Subscribe checks use that
// bound so one slow tracker cannot hold the whole check for 45+ seconds.
const subscribeSiteSearchTimeout = 30 * time.Second

// Subscribe checks search every selected site in parallel, matching
// MoviePilot's fan-out (one goroutine per site). Interactive and other
// background searches keep the bounded background pool.
type subscribeSearchParallelKey struct{}

func withSubscribeSearchParallel(ctx context.Context) context.Context {
	return context.WithValue(ctx, subscribeSearchParallelKey{}, true)
}

func subscribeSearchParallel(ctx context.Context) bool {
	value, _ := ctx.Value(subscribeSearchParallelKey{}).(bool)
	return value
}

// interactiveSearchBudget bounds a keyword search the user is waiting on.
// Background subscription checks keep the longer per-site timeout because they
// are not blocking a request.
const interactiveSearchBudget = 15 * time.Second

func selectedSearchSites(selectedIDs []string, settings Settings) []SiteConfig {
	selected := map[string]bool{}
	if len(selectedIDs) == 0 {
		selectedIDs = settings.IndexerSites
	}
	for _, key := range selectedIDs {
		selected[key] = true
	}
	configs := []SiteConfig{}
	for _, config := range settings.Sites {
		if config.Enabled && (len(selected) == 0 || selected[config.ID]) {
			configs = append(configs, config)
		}
	}
	sort.SliceStable(configs, func(i, j int) bool { return configs[i].Priority < configs[j].Priority })
	return configs
}

type siteSearchOutput struct {
	status     SiteStatus
	candidates []Candidate
}

// Sites run independently, while withSite still serializes every request for a
// particular configured site and enforces its shared budget and cooldown.
// Only the collector calls the progress callback / writes the HTTP stream.
func (a *App) searchSites(ctx context.Context, in SearchRequest, out SearchOutput, auto bool, run func(context.Context, SiteConfig) siteSearchOutput) (SearchOutput, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	settings := a.Settings()
	filter, err := a.preparePriorityFilter(ctx, in, settings)
	if err != nil {
		return out, err
	}
	sorter, err := a.preparePrioritySorter(ctx, in, settings)
	if err != nil {
		return out, err
	}
	// search() snapshots Policy.FilterParams before any in-flight work; reuse
	// that isolated copy instead of marshaling the same filter a second time.
	additional := additionalFilter{params: in.Policy.FilterParams}
	configs := selectedSearchSites(in.SiteIDs, settings)
	status := "searching"
	var slots chan struct{}
	if auto {
		status = "queued"
		if subscribeSearchParallel(ctx) {
			status = "searching"
		} else {
			slots = make(chan struct{}, concurrentBackgroundSearchSites)
		}
	}
	for _, config := range configs {
		out.Sites = append(out.Sites, SiteStatus{ID: config.ID, Status: status})
	}
	if len(configs) == 0 {
		return out, bad("NO_SITES", "请先添加并启用资源站点")
	}
	emitSearchProgress(ctx, out)
	type event struct {
		index   int
		started bool
		partial bool
		result  siteSearchOutput
	}
	updates := make(chan event, 2*len(configs))
	if _, streaming := ctx.Value(searchProgressKey{}).(func(SearchOutput)); streaming {
		indexes := map[string]int{}
		for index, config := range configs {
			indexes[config.ID] = index
		}
		progressCtx := ctx
		ctx = context.WithValue(ctx, originalResourcePageProgressKey{}, originalResourcePageProgress(func(site SiteConfig, result sites.SearchResult, finished bool) {
			if in.mediaModuleSearch != nil {
				previous := in.mediaModuleSearch.results[site.ID].result.Resources
				result.Resources = append(append([]sites.Resource{}, previous...), result.Resources...)
			}
			status := a.searchStatus(progressCtx, site.ID, len(result.Resources), nil, 1)
			if !finished {
				status.Status = "searching"
			}
			found := siteSearchOutput{status: status, candidates: []Candidate{}}
			for _, resource := range result.Resources {
				choice := a.evaluateResourceContext(progressCtx, resource, *in.priorityTarget, decision.NativePolicy(decisionPolicy(in.Policy)))
				candidate := Candidate{Resource: resource, Accepted: choice.Accepted, NeedsConfirmation: choice.NeedsConfirmation, Reasons: choice.Reasons, Season: choice.Season, Episodes: choice.Episodes}
				found.candidates = append(found.candidates, candidate)
			}
			select {
			case updates <- event{index: indexes[site.ID], partial: true, result: found}:
			case <-progressCtx.Done():
			}
		}))
	}
	if in.mediaModuleSearch != nil {
		in.mediaModuleSearch.ctx, in.mediaModuleSearch.configs = ctx, append([]SiteConfig(nil), configs...)
	}
	var workers sync.WaitGroup
	defer func() { cancel(); workers.Wait() }()
	for i, config := range configs {
		workers.Add(1)
		go func() {
			defer workers.Done()
			if slots != nil {
				select {
				case slots <- struct{}{}:
				case <-ctx.Done():
					return
				}
				defer func() { <-slots }()
				select {
				case updates <- event{index: i, started: true}:
				case <-ctx.Done():
					return
				}
			}
			if ctx.Err() != nil {
				return
			}
			start := time.Now()
			timeout := siteSearchTimeout
			if subscribeSearchParallel(ctx) {
				timeout = subscribeSiteSearchTimeout
			}
			siteCtx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()
			result := run(siteCtx, config)
			result.status.ID = config.ID
			result.status.ElapsedMS = time.Since(start).Milliseconds()
			select {
			case updates <- event{index: i, result: result}:
			case <-ctx.Done():
			}
		}()
	}
	var collected []Candidate
	partial := map[int][]Candidate{}
	for completed := 0; completed < len(configs); {
		select {
		case <-ctx.Done():
			deadline := errors.Is(ctx.Err(), context.DeadlineExceeded)
			for i := range out.Sites {
				if out.Sites[i].Status == "queued" || out.Sites[i].Status == "searching" {
					out.Sites[i].Status, out.Sites[i].Message = "cancelled", "搜索已停止，已完成的结果保留"
					if deadline {
						out.Sites[i].Status, out.Sites[i].Message = "timeout", "搜索超时，已完成的结果保留"
					}
				}
			}
			// Return what already arrived instead of dropping a finished site's
			// results when the interactive budget expires.
			out.Candidates = append([]Candidate{}, collected...)
			for index := range configs {
				out.Candidates = append(out.Candidates, partial[index]...)
			}
			ids := context.WithoutCancel(ctx)
			if filtered, filterErr := filter.apply(ids, a, out); filterErr == nil {
				out = filtered
				sorter.sort(a, out.Candidates, in.Policy)
			} else {
				sortSearchCandidates(out.Candidates, in.Policy)
			}
			emitSearchProgress(ctx, out)
			if deadline {
				return out, nil
			}
			return out, ctx.Err()
		case update := <-updates:
			if update.started {
				if out.Sites[update.index].Status == "queued" {
					out.Sites[update.index].Status = "searching"
				}
			} else {
				if !update.partial {
					completed++
				}
				filtered, filterErr := additional.apply(ctx, update.result.candidates)
				if filterErr != nil {
					out.Candidates = []Candidate{}
					a.log("ERROR", "rules", "subscription_filter_failed", filterErr.Error(), out.WorkflowID, "")
					emitSearchProgress(ctx, out)
					return out, filterErr
				}
				update.result.candidates = filtered
				if in.Policy.FilterParams != nil {
					update.result.status.Count = len(filtered)
				}
				out.Sites[update.index] = update.result.status
				if update.partial {
					partial[update.index] = update.result.candidates
				} else {
					delete(partial, update.index)
					collected = append(collected, update.result.candidates...)
				}
				out.Candidates = append([]Candidate{}, collected...)
				for index := range configs {
					out.Candidates = append(out.Candidates, partial[index]...)
				}
				sortSearchCandidates(out.Candidates, in.Policy)
				if !update.partial {
					a.logSite(update.result.status, out.WorkflowID)
				}
			}
			emitSearchProgress(ctx, out)
		}
	}
	if err := ctx.Err(); err != nil {
		return out, err
	}
	out.Candidates = append([]Candidate{}, collected...)
	out, err = filter.apply(ctx, a, out)
	if err != nil {
		emitSearchProgress(ctx, out)
		return out, err
	}
	sorter.sort(a, out.Candidates, in.Policy)
	if in.mediaModuleSearch != nil {
		out, err = originalMediaResourceDeduplicate(out, configs)
		if err != nil {
			return out, err
		}
	}
	emitSearchProgress(ctx, out)
	return out, nil
}

func sortSearchCandidates(candidates []Candidate, policy Policy) {
	if len(candidates) == 0 {
		return
	}
	rankPolicy := decisionPolicy(policy)
	for i := range candidates {
		candidates[i].sortRank = decision.Rank(candidates[i].Resource, rankPolicy)
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		return searchCandidateBefore(&candidates[i], &candidates[j])
	})
}

func searchCandidateBefore(left, right *Candidate) bool {
	if left.Accepted != right.Accepted {
		return left.Accepted
	}
	if left, right := priorityrules.PriorityKey(left.Resource.PriorityOrder), priorityrules.PriorityKey(right.Resource.PriorityOrder); left != right {
		return left > right
	}
	if left.sortRank != right.sortRank {
		return left.sortRank > right.sortRank
	}
	if left.Resource.Free != right.Resource.Free {
		return left.Resource.Free
	}
	return left.Resource.Seeders > right.Resource.Seeders
}

func (a *App) searchStatus(ctx context.Context, key string, count int, err error, successfulQueries int) SiteStatus {
	status := SiteStatus{ID: key, Status: "ok", Count: count}
	if err == nil {
		if count == 0 {
			status.Status = "empty"
		}
		return status
	}
	status.Status, status.Message = "failed", a.clean(err.Error())
	if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
		status.Status, status.Message = "timeout", "站点搜索超时，已返回的结果保留"
	} else if errors.Is(ctx.Err(), context.Canceled) || errors.Is(err, context.Canceled) {
		status.Status, status.Message = "cancelled", "搜索已停止，已返回的结果保留"
	}
	if count > 0 || successfulQueries > 0 {
		status.Status = "partial"
	}
	return status
}

const searchResourceBatchRows = 128

type cachedSearchResource struct {
	Resource  sites.Resource `json:"resource"`
	Query     string         `json:"query"`
	Page      int            `json:"page"`
	FetchedAt string         `json:"fetched_at"`
	MediaKey  string         `json:"media_key"`
}

// cache_entry has only the expires_at projection; the resource batch supplies
// it explicitly and keeps the same upsert columns/trigger projections as the
// single-row store path.
func searchResourceBatchSQL(rows int) string {
	var b strings.Builder
	b.Grow(180 + rows*52)
	b.WriteString(`INSERT INTO cache_entry(id,payload,updated_at,record_kind,expires_at) VALUES `)
	for i := 0; i < rows; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(`(?,?,?,'resource',json_extract(?,'$.expires_at'))`)
	}
	b.WriteString(` ON CONFLICT(id) DO UPDATE SET payload=excluded.payload,updated_at=excluded.updated_at,record_kind=excluded.record_kind,expires_at=excluded.expires_at`)
	return b.String()
}

// A listing may contain hundreds of rows. Persist its preview lookup hints in
// one transaction and chunked multi-row inserts instead of a synchronous
// SQLite commit or statement per resource.
func (a *App) cacheSearchResources(ctx context.Context, resources []sites.Resource, queries map[string]string, page int, identity string) error {
	if len(resources) == 0 {
		return nil
	}
	private := map[string]downloadContextSnapshot{}
	for _, resource := range resources {
		if len(resource.ModuleSourceFields) == 0 {
			continue
		}
		snapshot, e := a.prepareDownloadContext(ctx, "search_resource", resource.SiteID+":"+resource.ID, "", resource)
		if e != nil {
			return e
		}
		if e = a.buildOriginalDownloadContext(ctx, &snapshot, Candidate{Resource: resource}, catalog.Media{}, resource.ModuleMediaFields); e != nil {
			return e
		}
		private[resource.SiteID+":"+resource.ID] = snapshot
	}
	tx, err := a.Store.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	fetchedAt := now()
	for start := 0; start < len(resources); start += searchResourceBatchRows {
		end := min(start+searchResourceBatchRows, len(resources))
		args := make([]any, 0, (end-start)*4)
		for _, resource := range resources[start:end] {
			payload, e := json.Marshal(cachedSearchResource{
				Resource: resource, Query: queries[resource.ID], Page: page,
				FetchedAt: fetchedAt, MediaKey: identity,
			})
			if e != nil {
				return e
			}
			key := resource.SiteID + ":" + resource.ID
			args = append(args, key, payload, fetchedAt, payload)
		}
		if _, e := tx.ExecContext(ctx, searchResourceBatchSQL(end-start), args...); e != nil {
			return e
		}
	}
	var staleContexts []string
	for _, resource := range resources {
		key := resource.SiteID + ":" + resource.ID
		if snapshot, ok := private[key]; ok {
			if err = a.saveDownloadContextTx(ctx, tx, snapshot); err != nil {
				return err
			}
		} else {
			// A new native response supersedes a stale plugin-only context.
			staleContexts = append(staleContexts, "search_resource:"+key)
		}
	}
	if len(staleContexts) > 0 {
		ids, e := json.Marshal(staleContexts)
		if e != nil {
			return e
		}
		if _, e = tx.ExecContext(ctx, `DELETE FROM download_context WHERE id IN (SELECT value FROM json_each(?))`, string(ids)); e != nil {
			return e
		}
	}
	return tx.Commit()
}
