package app

import (
	"context"
	"database/sql"
	"errors"
)

type ExplorePreferences struct {
	TabOrder []string `json:"tab_order"`
}

func (a *App) catalogExplorePreferences(ctx context.Context) (ExplorePreferences, error) {
	var stored ExplorePreferences
	err := a.Store.Get(ctx, "ui_preferences", "catalog_explore", &stored)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return ExplorePreferences{}, err
	}
	return normalizePluginExplorePreferences(stored)
}

func (a *App) saveCatalogExplorePreferences(ctx context.Context, in ExplorePreferences) (ExplorePreferences, error) {
	result, err := normalizePluginExplorePreferences(in)
	if err != nil {
		return ExplorePreferences{}, err
	}
	if err = a.Store.Put(ctx, "ui_preferences", "catalog_explore", result); err != nil {
		return ExplorePreferences{}, err
	}
	return result, nil
}

// Fixed discover tab preferences keep temporarily absent plugin prefixes. Source
// discovery is requested by the page only; preference IO must not send events.
func normalizePluginExplorePreferences(in ExplorePreferences) (ExplorePreferences, error) {
	result := ExplorePreferences{TabOrder: []string{}}
	seen := map[string]bool{}
	for _, source := range append(append([]string{}, in.TabOrder...), "themoviedb", "douban", "bangumi", "anilist") {
		if !seen[source] {
			seen[source] = true
			result.TabOrder = append(result.TabOrder, source)
		}
	}
	return result, nil
}
