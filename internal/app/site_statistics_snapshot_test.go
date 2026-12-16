package app

import (
	"context"
	"sort"
	"time"

	"light-media/internal/plugins/statistic"
)

func (a *App) siteStatisticsSnapshot(ctx context.Context) (statistic.Snapshot, error) {
	snapshot := statistic.Snapshot{Latest: []statistic.Data{}, History: []statistic.Data{}, ActiveDomains: []string{}, Now: time.Now().In(shanghai())}
	config := a.Settings()
	tx, err := a.Store.DB.BeginTx(ctx, nil)
	if err != nil {
		return snapshot, err
	}
	defer tx.Rollback()
	view, err := a.siteAccountViewTx(ctx, tx, config.Sites)
	if err != nil {
		return snapshot, err
	}
	latest := []accountObservation{}
	wantedDays := map[string]bool{}
	for _, site := range config.Sites {
		if !site.Enabled {
			continue
		}
		snapshot.ActiveDomains = append(snapshot.ActiveDomains, siteStatisticDomain(site))
		rows := view.latest(site.ID)
		latest = append(latest, rows...)
		if len(rows) == 0 {
			continue
		}
		day, _ := time.Parse("2006-01-02", rows[0].Header.Day)
		for back := 1; back <= 7; back++ {
			wantedDays[day.AddDate(0, 0, -back).Format("2006-01-02")] = true
		}
	}
	sort.SliceStable(latest, func(i, j int) bool { return accountObservationLess(latest[i], latest[j], view.Rank) })
	for _, o := range latest {
		d, e := a.siteAccountStatisticTx(ctx, tx, view, o)
		if e != nil {
			return snapshot, e
		}
		snapshot.Latest = append(snapshot.Latest, d)
	}
	for _, o := range view.Rows {
		if !wantedDays[o.Header.Day] {
			continue
		}
		// Keep every original history row, including removed sites, for the
		// original name-based fallback. Native disabled instances stay excluded.
		if o.Native != nil && !view.Sites[o.SiteID].Enabled {
			continue
		}
		d, e := a.siteAccountStatisticTx(ctx, tx, view, o)
		if e != nil {
			return snapshot, e
		}
		snapshot.History = append(snapshot.History, d)
	}
	return snapshot, tx.Commit()
}

// A full refresh is a host job, as in SiteChain.refresh_userdatas. The plugin's
// three-second date callback only submits it; slow sites do not hold a plugin
// process or block all other plugin configuration for minutes.
