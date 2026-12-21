package app

import "light-media/internal/plugins/artifacts"

// Source all_plugins combines imported local classes with processed market
// declarations. A catalog name alone is neither a local class nor a repository
// declaration, so it must not create an invented unavailable marketplace card.
func (a *App) originalMarketCards(locals []pluginCard, sources []artifacts.Discovery, states map[string]bool) []pluginCard {
	byID := make(map[string]pluginCard, len(locals))
	for _, local := range locals {
		byID[local.InstanceID] = local
	}
	items := []pluginCard{}
	seen := make(map[string]bool)
	for _, source := range sources {
		local, imported := byID[source.PluginID]
		card := pluginCard{SystemVersion: source.SystemVersion, SystemVersionCompatible: source.SystemVersionCompatible, SystemVersionMessage: source.SystemVersionMessage, Manifest: source.Current.Manifest, InstanceID: source.PluginID,
			RepositoryURL: source.RepositoryURL, RepositoryVersion: source.CurrentVersion,
			Label: source.Label, AddTime: source.AddTime, Available: source.UnavailableReason == "", UnavailableReason: source.UnavailableReason,
			Installed: imported && local.Installed, State: states[source.RepositoryURL+"\x00"+source.PluginID]}
		// _process_plugin_info checks page presence on the current object.
		card.HasPage = false
		if running, ok := a.pluginRunningInstances.Load(source.PluginID); ok {
			card.HasPage = running.(*originalPluginInstance).manifest.HasPage
		}
		if imported {
			version := local.Version
			if local.DisplayVersion != "" {
				version = local.DisplayVersion
			}
			// Repository declarations (including incompatible Go artifacts)
			// retain the source's version-based update badge so the installed
			// card can expose the blocked update and its reason. Upstream-only
			// Python metadata has no repository declaration annotation and stays
			// view-only without an update badge.
			updateVersion := compareOriginalPluginVersion(source.CurrentVersion, version) > 0
			card.HasUpdate = updateVersion && (source.UnavailableReason == "" || source.SystemVersionCompatible != nil)
			card.SourceInstanceID = local.SourceInstanceID
			card.UpdateBlockedReason = source.UnavailableReason
		}
		if !card.Installed || card.HasUpdate {
			items = append(items, card)
			seen[card.InstanceID] = true
		}
	}
	for _, local := range locals {
		if !local.Installed && !seen[local.InstanceID] {
			items = append(items, local)
		}
	}
	return items
}
