package app

import "path/filepath"

type directorySharedPathResult struct {
	mapped   string
	relevant bool
}

// directoryRuleOwnsFile is the uncached entry point used by one-off checks.
func directoryRuleOwnsFile(settings *Settings, rule DirectoryRule, file importScanFile, identity func(string) (mountedDirectoryID, error)) bool {
	return directoryRuleOwnsFileCached(settings, rule, file, identity, nil)
}

// The directory list is an ordered rule list, as in MoviePilot. A file belongs
// to the first active rule accepting its path and media type, even when another
// watcher also sees that file through an overlapping bind mount. During one
// periodic scan many files share a directory; cache the expensive bind-alias
// resolution per (source directory, containing directory) and retain the exact
// per-file basename containment check.
func directoryRuleOwnsFileCached(settings *Settings, rule DirectoryRule, file importScanFile, identity func(string) (mountedDirectoryID, error), cache map[string]directorySharedPathResult) bool {
	kind := ""
	if file.InferredMedia != nil {
		kind = file.InferredMedia.Type
	}
	if kind == "" && file.Parsed.Title != "" {
		if file.Parsed.Type == "episode" {
			kind = "tv"
		} else {
			kind = "movie"
		}
	}
	// MoviePilot's pickTransferDir (transfer_service.go:1738) is a three-pass
	// choice: an exact media-type match first, then a type-agnostic rule
	// (media_type ""/None/全部), and finally any rule with a library path. Only the
	// first pass existed here, so a movie that landed under a TV rule reported
	// "此下载目录未配置启用的整理规则" instead of being organized at all.
	// One pass keeps the three MoviePilot choices in order without allocating
	// a slice for every file on every five-minute sweep.
	var firstExact, firstAgnostic, firstAny string
	haveAny := false
	dir := filepath.Dir(file.Path)
	base := filepath.Base(file.Path)
	for _, other := range settings.Directories {
		if !other.Enabled || other.MonitorType == "none" || other.RootID == "" {
			continue
		}
		source, err := directorySourceWithSettings(*settings, other)
		if err != nil {
			continue
		}
		var shared directorySharedPathResult
		key := source + "\x00" + dir
		if cached, ok := cache[key]; ok {
			shared = cached
		} else {
			shared.mapped, shared.relevant = sharedDirectoryPathWithIdentity(source, dir, identity)
			if cache != nil {
				cache[key] = shared
			}
		}
		if !shared.relevant || !within(source, filepath.Join(shared.mapped, base)) {
			continue
		}
		if !haveAny {
			firstAny, haveAny = other.ID, true
		}
		if kind != "" && firstExact == "" && other.MediaType == kind {
			firstExact = other.ID
		}
		if firstAgnostic == "" && (other.MediaType == "" || other.MediaType == "mixed" || other.MediaType == "None" || other.MediaType == "全部") {
			firstAgnostic = other.ID
		}
	}
	if !haveAny {
		return false
	}
	if firstExact != "" {
		return firstExact == rule.ID
	}
	if firstAgnostic != "" {
		return firstAgnostic == rule.ID
	}
	// Fall through to the first covering rule, like the original's last loop.
	return firstAny == rule.ID
}
