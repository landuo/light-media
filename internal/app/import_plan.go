package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"light-media/internal/decision"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"

	"light-media/internal/catalog"
	"light-media/internal/media"
	"light-media/internal/plugins"
	"light-media/internal/releasemeta"
	"light-media/internal/transferextensions"
)

type ImportFileRequest struct {
	originalItem         *plugins.ModuleFileItem
	originalResolvedMeta *releasemeta.MetaObject
	originalMetadataPath string
	Path                 string `json:"path"`
	Season               int    `json:"season"`
	SeasonExplicit       bool   `json:"season_explicit,omitempty"`
	SourceEpisodeID      int64  `json:"source_episode_id,omitempty"`
	Episodes             []int  `json:"episodes"`
	Part                 string `json:"part,omitempty"`
}

type ImportRequest struct {
	displayPreview            bool // The interactive dialog displays the result without executing this plan ID.
	audit                     *organizeRequestAudit
	originalDirectoryPlanned  bool
	originalDirectoryProvider bool
	originalDirectoryListings map[string][]map[string]any
	originalSingleHistory     bool
	originalResolvedMedia     json.RawMessage
	originalDownloadCategory  string
	originalRecoveredWhole    bool
	originalRetry             bool
	originalHistoryProvider   bool
	originalManualProvider    bool
	originalRecognitionSource string
	providerIdentity          catalog.Media
	originalModulePreview     bool
	directoryRule             *DirectoryRule
	directorySelection        *nativeDirectorySelection
	qualityReplacement        bool
	HistorySource             string              `json:"-"`
	Manual                    bool                `json:"-"`
	ReorganizeAssetID         string              `json:"-"`
	Renaming                  *bool               `json:"renaming,omitempty"`
	Scraping                  *bool               `json:"scraping,omitempty"`
	LibraryTypeFolder         *bool               `json:"library_type_folder,omitempty"`
	MediaType                 string              `json:"media_type"`
	TMDBID                    int64               `json:"tmdb_id"`
	EpisodeGroup              string              `json:"episode_group,omitempty"`
	RootID                    string              `json:"root_id"`
	TargetPath                string              `json:"target_path,omitempty"`
	Mode                      string              `json:"mode"`
	IntentID                  string              `json:"intent_id"`
	WorkflowID                string              `json:"workflow_id"`
	Files                     []ImportFileRequest `json:"files"`
	Mappings                  []media.MappingRule `json:"mappings"`
}

type importSidecar struct {
	Item       *plugins.ModuleFileItem      `json:"original_fileitem,omitempty"`
	NamingBase string                       `json:"original_naming_base,omitempty"`
	Original   *originalTransferFileContext `json:"original_transfer,omitempty"`
	Kind       string                       `json:"kind,omitempty"`
	Source     string                       `json:"source"`
	Target     string                       `json:"target"`
	Snapshot   importSnapshot               `json:"snapshot"`
}

// intentAdoption records the completed download fields replaced when a manual
// organize or directory rule takes over its plan. Cancelling that queued plan
// restores these values and keeps the download's reservation.
type intentAdoption struct {
	ImportPlanID string `json:"import_plan_id,omitempty"`
	RootID       string `json:"root_id,omitempty"`
	ImportMode   string `json:"import_mode,omitempty"`
	Error        string `json:"error,omitempty"`
}

type importMetadata struct {
	IntentAdoption      *intentAdoption                        `json:"intent_adoption,omitempty"`
	DownloadRetry       *downloadImportRetry                   `json:"download_retry,omitempty"`
	OriginalPreview     bool                                   `json:"original_preview,omitempty"`
	OriginalNamingBases map[string]string                      `json:"original_naming_bases,omitempty"`
	OriginalTransfer    map[string]originalTransferFileContext `json:"original_transfer,omitempty"`
	ExtensionInputSHA   string                                 `json:"extension_input_sha,omitempty"`
	Overwrite           *importOverwritePolicy                 `json:"overwrite,omitempty"`
	Reorganize          *importReorganize                      `json:"reorganize,omitempty"`
	RootPath            string                                 `json:"root_path"`
	Methods             map[string]string                      `json:"methods"`
	Episodes            map[string]catalog.Episode             `json:"episodes"`
	Sidecars            map[string][]importSidecar             `json:"sidecars"`
}

type importScanFile struct {
	queueHistory              *transferHistoryItem
	originalResolvedMeta      *releasemeta.MetaObject
	originalDirectoryPlanned  bool
	originalItem              *plugins.ModuleFileItem
	originalDirectoryListings map[string][]map[string]any
	originalMetadataPath      string
	materialKind              string
	Path                      string               `json:"path"`
	Size                      int64                `json:"size"`
	Parsed                    media.ParseResult    `json:"parsed"`
	InferredMedia             *importInferredMedia `json:"inferred_media,omitempty"`
	Numbering                 *media.Numbering     `json:"numbering,omitempty"`
	IdentitySource            string               `json:"identity_source,omitempty"`
	IdentityReason            string               `json:"identity_reason,omitempty"`
	Snapshot                  *importSnapshot      `json:"-"`
	Unchanged                 bool                 `json:"-"`
}

type importInferredMedia struct {
	Type      string `json:"type"`
	MediaType string `json:"media_type"`
	ID        int64  `json:"id"`
	Title     string `json:"title"`
	Year      int    `json:"year"`
	EpisodeID int64  `json:"episode_id,omitempty"`
}

func parseManualImportName(file ImportFileRequest, name string) media.ParseResult {
	parsed := media.Parse(name)
	if file.SeasonExplicit && file.Season == 0 && parsed.Original == nil {
		// Keep global S00 recognition conservative. Once a user explicitly
		// selects specials, reuse only the filename's title and episode syntax;
		// the real season remains 0 and is checked against TMDB before import.
		if index := strings.Index(strings.ToLower(name), "s00e"); index >= 0 {
			parsed = media.Parse(name[:index] + "S01E" + name[index+4:])
		}
	}
	if parsed.Original != nil && parsed.Original.Season == nil && file.SeasonExplicit {
		// An explicit season supplies the missing context of an EP-only name.
		// Specials use a syntactic stand-in here; the actual requested season
		// remains 0 and previewImport verifies the real TMDB specials metadata.
		season := file.Season
		if season == 0 {
			season = 1
		}
		numbering := *parsed.Original
		numbering.Season = &season
		parsed.Original = &numbering
	}
	return parsed
}

func (a *App) scanFiles(ctx context.Context, directory string, recursive bool) (any, error) {
	return a.scanImportFilesUntil(ctx, directory, recursive, nil, nil, nil, time.Now().Add(800*time.Millisecond))
}

func (a *App) scanImportFiles(ctx context.Context, directory string, recursive bool, inspectFailed func(string, error) error, unchanged func(string, importSnapshot) bool, automaticDiscs ...bool) (any, error) {
	return a.scanImportFilesUntil(ctx, directory, recursive, inspectFailed, unchanged, automaticDiscs, time.Time{})
}

func (a *App) scanImportFilesUntil(ctx context.Context, directory string, recursive bool, inspectFailed func(string, error) error, unchanged func(string, importSnapshot) bool, automaticDiscs []bool, deadline time.Time) (any, error) {
	if !a.sourceAllowed(directory) {
		return nil, bad("INVALID_SOURCE", "请扫描允许目录内的规范绝对路径")
	}
	root, err := importDir(directory, false)
	if err != nil {
		return nil, err
	}
	root.Close()
	classifier, err := a.transferMediaClassifier(ctx)
	if err != nil {
		return nil, err
	}
	files, visited, truncated := []importScanFile{}, 0, false
	var walk func(string, int) error
	walk = func(dir string, depth int) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !deadline.IsZero() && time.Now().After(deadline) {
			truncated = true
			return nil
		}
		if depth > 16 {
			truncated = true
			return nil
		}
		if len(automaticDiscs) > 0 && automaticDiscs[0] {
			file, disc, e := a.automaticDiscCandidate(ctx, dir, classifier, unchanged)
			if e != nil {
				if inspectFailed != nil {
					return inspectFailed(dir, e)
				}
				return e
			}
			if disc {
				if file == nil {
					return nil
				}
				if len(files) >= 2000 {
					truncated = true
					return nil
				}
				files = append(files, *file)
				return nil
			}
		}
		opened, err := importDir(dir, false)
		if err != nil {
			if depth > 0 && inspectFailed != nil && errors.Is(err, fs.ErrNotExist) {
				return inspectFailed(dir, err)
			}
			return err
		}
		defer opened.Close()
		for {
			entries, readErr := opened.ReadDir(100)
			for _, entry := range entries {
				if !deadline.IsZero() && time.Now().After(deadline) {
					truncated = true
					return nil
				}
				visited++
				if visited > 20000 || len(files) >= 2000 {
					truncated = true
					return nil
				}
				if entry.Type()&os.ModeSymlink != 0 || strings.HasPrefix(entry.Name(), ".") {
					continue
				}
				name := filepath.Join(dir, entry.Name())
				if entry.IsDir() {
					if recursive {
						if err := walk(name, depth+1); err != nil {
							return err
						}
					}
				} else if matched, _ := classifier.Media(transferextensions.PathFile(name)); matched {
					// The walk already holds this entry's exact parent open.
					// Snapshotting through it avoids re-walking every path
					// component from / for each file.
					file, err := a.scanImportVideoAt(opened, name, unchanged)
					if err != nil {
						if inspectFailed == nil {
							return err
						}
						if err = inspectFailed(name, err); err != nil {
							return err
						}
						continue
					}
					files = append(files, file)
				}
			}
			if readErr == io.EOF {
				return nil
			}
			if readErr != nil {
				return readErr
			}
		}
	}
	if err := walk(directory, 0); err != nil {
		return nil, err
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	return map[string]any{"files": files, "truncated": truncated}, nil
}

func (a *App) scanImportVideo(path string, unchanged func(string, importSnapshot) bool) (importScanFile, error) {
	stamp, err := snapshotPath(path)
	if err != nil {
		return importScanFile{}, err
	}
	return a.scanImportVideoStamp(path, stamp, unchanged), nil
}

// scanImportVideoAt reads the entry through the parent directory handle the
// walker already opened with O_NOFOLLOW. This keeps the same containment check
// without re-opening every ancestor for each file.
func (a *App) scanImportVideoAt(parent *os.File, path string, unchanged func(string, importSnapshot) bool) (importScanFile, error) {
	if !importPath(path) {
		return importScanFile{}, bad("INVALID_PATH", "文件路径无效")
	}
	opened, info, err := importRegularAt(parent, filepath.Base(path))
	if err != nil {
		return importScanFile{}, err
	}
	opened.Close()
	stamp, err := snapshot(info)
	if err != nil {
		return importScanFile{}, err
	}
	return a.scanImportVideoStamp(path, stamp, unchanged), nil
}

func (a *App) scanImportVideoStamp(path string, stamp importSnapshot, unchanged func(string, importSnapshot) bool) importScanFile {
	file := importScanFile{Path: path, Size: stamp.Size, Snapshot: &stamp}
	if unchanged != nil && unchanged(path, stamp) {
		file.Unchanged = true
		return file
	}
	file.Parsed = a.parseMediaName(filepath.Base(path))
	file.InferredMedia, file.Numbering, file.IdentityReason = a.importNFOEvidence(path)
	if file.InferredMedia != nil {
		file.IdentitySource = "nfo"
	}
	return file
}

// adoptDownloadedIntent lets a manual organize take over reservations left by
// a completed download that was never imported. Without this the file is
// permanently reported as "owned by another download" even though the user is
// organizing exactly that downloaded file.
func (a *App) adoptDownloadedIntent(ctx context.Context, owner string, plan *ImportPlan, file PlanFile) (bool, error) {
	var intent Intent
	if err := a.Store.Get(ctx, "intent", owner, &intent); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	if intent.State != "downloaded" || mediaKey(intent.Media) != mediaKey(plan.Media) {
		return false, nil
	}
	if intent.DownloadPath != "" && !within(intent.DownloadPath, file.Source) {
		return false, nil
	}
	overlap := false
	intentEpisodes := intent.Episodes
	if plan.Media.MediaType == "movie" && len(intentEpisodes) == 0 {
		// Movie downloads carry no episode list; the file's episode-zero
		// inventory slot is still their completion.
		intentEpisodes = []int{0}
	}
	for _, slot := range file.inventorySlots(plan.Media.MediaType) {
		if intent.Season == slot.Season && slices.Contains(intentEpisodes, slot.Episode) {
			overlap = true
			break
		}
	}
	if !overlap {
		return false, nil
	}
	plan.IntentID = owner
	return true, nil
}

const managedVideoByInodeSQL = `SELECT payload FROM managed_file WHERE json_extract(payload,'$.kind')='video'
		AND json_extract(payload,'$.snapshot.device')=? AND json_extract(payload,'$.snapshot.inode')=?
		LIMIT 1`

func (a *App) managedFileByInode(ctx context.Context, device, inode uint64) (managedFile, bool) {
	if device == 0 || inode == 0 {
		return managedFile{}, false
	}
	var raw []byte
	err := a.Store.reader().QueryRowContext(ctx, managedVideoByInodeSQL, device, inode).Scan(&raw)
	if err != nil {
		return managedFile{}, false
	}
	var file managedFile
	if json.Unmarshal(raw, &file) != nil || file.AssetID == "" {
		return managedFile{}, false
	}
	return file, true
}

func (a *App) previewImport(ctx context.Context, request ImportRequest) (ImportPlan, error) {
	// On preparation errors return only facts already obtained. Callers still
	// require a nil error to execute; failure history need not re-recognize.
	var plan ImportPlan
	phase := a.performanceStages(ctx, "import_prepare", "extensions_and_settings")
	defer phase("")
	if request.originalDirectoryListings != nil {
		ctx = context.WithValue(ctx, originalTransferDirectoryListingsKey{}, request.originalDirectoryListings)
	}
	var prepareErr error
	ctx, extensions, prepareErr := a.observeTransferExtensions(ctx)
	if prepareErr != nil {
		return plan, prepareErr
	}
	classifier, prepareErr := transferextensions.New(extensions.Constructor)
	if prepareErr != nil {
		return plan, prepareErr
	}
	ctx, prepareErr = a.ensureResourceRecognition(ctx)
	if prepareErr != nil {
		return plan, prepareErr
	}
	if request.Mode == "softlink" && request.Manual && len(request.Files) == 1 {
		path := request.Files[0].Path
		resolved, e := a.resolveSoftlinkReorganizeSource(ctx, path)
		if e != nil {
			return plan, e
		}
		if resolved != path {
			var owned managedFile
			if e = a.Store.Get(ctx, "managed_file", tokenHash(path), &owned); e != nil {
				return plan, e
			}
			if owned.Kind == "video" {
				if request.ReorganizeAssetID != "" && request.ReorganizeAssetID != owned.AssetID {
					return plan, bad("REVIEW_REORGANIZE_OWNER", "所选软链接的归属与重整资产不同")
				}
				request.ReorganizeAssetID = owned.AssetID
				var asset Asset
				if e = a.Store.Get(ctx, "asset", owned.AssetID, &asset); e != nil {
					return plan, e
				}
				request.HistorySource = asset.SourcePath
			}
			request.Files[0].Path = resolved
		}
	}
	// The dialog already selected and validated this explicit destination
	// while resolving the file's episode. A display-only preview can reuse
	// that decision; a softlink or history-provider resolution may change it.
	if !request.displayPreview || request.directorySelection == nil || request.TargetPath == "" || request.Mode == "softlink" || request.originalHistoryProvider {
		request, prepareErr = a.prepareManualImport(ctx, request)
		if prepareErr != nil {
			return plan, prepareErr
		}
	}
	providerImport := request.providerImport()
	if request.EpisodeGroup != "" && (providerImport || request.MediaType != "tv") {
		return plan, bad("INVALID_EPISODE_GROUP", "剧集组仅用于TMDB电视剧")
	}
	plan.EpisodeGroup = request.EpisodeGroup
	if (!providerImport && !validMedia(request.MediaType, request.TMDBID)) || len(request.Files) == 0 || len(request.Files) > 2000 || (request.Mode != "hardlink" && request.Mode != "copy" && request.Mode != "auto" && request.Mode != "move" && request.Mode != "softlink") || len(request.Mappings) > 100 {
		return plan, bad("INVALID_IMPORT", "请选择明确影视身份、1–2000 个源文件及有效整理方式")
	}
	var root Root
	var err error
	if request.displayPreview && request.TargetPath != "" {
		// An arbitrary manual destination need only become a configured root
		// when a transfer is actually planned for execution.
		root, _, err = physicalTargetRoot(a.settingsSnapshot().Roots, request.TargetPath, request.MediaType)
		request.RootID = root.ID
	} else {
		if request.TargetPath != "" {
			phase("target_configuration")
			request.RootID, err = a.ensureImportTarget(ctx, request.TargetPath, request.MediaType, request.Files, request.Manual)
			if err != nil {
				return plan, err
			}
		}
		root, err = a.importRoot(request.RootID)
	}
	if err != nil {
		return plan, err
	}
	if root.Kind != "mixed" && root.Kind != request.MediaType {
		return plan, bad("INVALID_ROOT_KIND", "媒体类型与目标库类型不符")
	}
	plan.RootID, plan.Mode = root.ID, request.Mode
	phase("target_write_probe")
	rootDir, err := importDir(root.Path, false)
	if err != nil {
		return plan, err
	}
	rootInfo, err := rootDir.Stat()
	if err != nil {
		rootDir.Close()
		return plan, err
	}
	availableSpace, spaceErr := importAvailableSpace(rootDir)
	if spaceErr == nil && !request.originalModulePreview {
		if ctx.Err() != nil {
			spaceErr = ctx.Err()
		} else {
			var finish func()
			finish, spaceErr = a.beginWrite()
			if spaceErr == nil {
				spaceErr = a.importTargetProbe.check(ctx, rootDir, rootInfo)
				finish()
			}
		}
	}
	rootDir.Close()
	if spaceErr != nil {
		return plan, spaceErr
	}
	rootStat, ok := rootInfo.Sys().(*syscall.Stat_t)
	if !ok {
		return plan, bad("INVALID_ROOT", "无法确定目标文件系统")
	}
	phase("metadata")
	var identity catalog.Media
	var originalMedia json.RawMessage
	var selectedGroup catalogEpisodeGroupResponse
	if request.EpisodeGroup != "" {
		selectedGroup, err = a.organizeEpisodeGroup(ctx, request.TMDBID, request.EpisodeGroup)
		if err != nil {
			return plan, err
		}
		var raw json.RawMessage
		raw, err = a.originalHostMediaRecognize(ctx, plugins.MediaRecognizeRequest{Source: "themoviedb", Type: "tv", TMDBID: request.TMDBID, EpisodeGroup: request.EpisodeGroup})
		if err == nil {
			complete, e := a.originalRecognitionProjection(catalog.Media{ID: request.TMDBID, MediaType: "tv"}, raw)
			identity, originalMedia, err = complete.Media, complete.MediaInfo, e
			// MediaInfo contains group seasons for naming/SDK consumers. The
			// compact inventory identity keeps the provider's canonical seasons.
			var canonical struct {
				Seasons []catalog.SeasonSummary `json:"seasons"`
			}
			_ = json.Unmarshal(complete.ProviderInfo, &canonical)
			identity.Seasons = canonical.Seasons
		}
	} else if providerImport {
		provider := originalChatMediaProvider{Source: request.providerIdentity.ProviderSource, ID: request.providerIdentity.ProviderID}
		complete, e := originalChatProviderSearchInformation(request.originalResolvedMedia, &provider, request.MediaType)
		identity, originalMedia, err = complete.Media, complete.MediaInfo, e
	} else if len(request.originalResolvedMedia) > 0 {
		complete, e := a.transferRecognitionProjection(ctx, catalog.Media{ID: request.TMDBID, MediaType: request.MediaType}, request.originalResolvedMedia)
		identity, originalMedia, err = complete.Media, complete.MediaInfo, e
	} else if a.originalTransferHasHandlers() {
		complete, e := a.recognizeTransferTMDBMedia(ctx, catalog.Media{ID: request.TMDBID, MediaType: request.MediaType})
		identity, originalMedia, err = complete.Media, complete.MediaInfo, e
	} else {
		identity, err = a.media(ctx, request.MediaType, request.TMDBID)
	}
	if err != nil {
		return plan, err
	}
	if identity.ID != request.TMDBID || identity.MediaType != request.MediaType || importName(identity.Title) == "" {
		return plan, bad("INVALID_METADATA", "未取得可靠影视身份")
	}
	plan.Media = identity
	// Classification belongs to the recognized media, independently of whether
	// the destination uses a category folder. Preserve an explicit source DTO
	// value; display-only classification never adds a metadata request.
	category := ""
	if importBool(request.LibraryTypeFolder, false) && request.originalDownloadCategory != "" {
		category = request.originalDownloadCategory
	} else if importBool(request.LibraryTypeFolder, false) {
		identity, category, err = a.importMediaCategory(ctx, identity)
		if err != nil {
			return plan, err
		}
	}
	var classified struct {
		Category string `json:"category"`
	}
	_ = json.Unmarshal(originalMedia, &classified)
	recognizedCategory := classified.Category
	if request.originalDownloadCategory != "" {
		classified.Category = request.originalDownloadCategory
	}
	if classified.Category == "" {
		classified.Category = category
	}
	if classified.Category == "" && identity.CategoryMetadataKnown {
		if policy, policyErr := a.currentMediaCategoryPolicy(); policyErr == nil {
			complete := true
			for _, field := range policy.extraFields(identity.MediaType) {
				if _, known := identity.CategoryFields[field]; !known {
					complete = false
					break
				}
			}
			if complete {
				classified.Category, _ = policy.categoryWithError(identity)
			}
		}
	}
	plan.Media, plan.Category = identity, classified.Category
	phase("ownership_and_policy")
	qualityDownload, err := a.qualityImportDownload(ctx, request)
	if err != nil {
		return plan, err
	}
	reorganize, err := a.prepareImportReorganize(ctx, request)
	if err != nil {
		return plan, err
	}
	plan = ImportPlan{ID: id("plan_"), WorkflowID: request.WorkflowID, Media: identity, Category: classified.Category, RootID: root.ID, Mode: request.Mode, Renaming: request.Renaming, Scraping: request.Scraping, LibraryTypeFolder: request.LibraryTypeFolder, Files: []PlanFile{}, State: "preview", IntentID: request.IntentID, CreatedAt: now()}
	plan.EpisodeGroup = request.EpisodeGroup
	plan.DirectorySourceVersion = 2
	plan.Manual, plan.ReorganizeAssetID = request.Manual, request.ReorganizeAssetID
	if plan.WorkflowID == "" {
		plan.WorkflowID = id("wf_")
	}
	if err = a.importIntentActive(ctx, plan); err != nil {
		return plan, err
	}
	plan.SpaceAvailable = availableSpace
	plan.Warnings = []string{"空间是视频、字幕及有上限的刮削图片的保守预估；实际写入前仍会复核可用空间。"}
	meta := importMetadata{RootPath: root.Path, Methods: map[string]string{}, Episodes: map[string]catalog.Episode{}, Sidecars: map[string][]importSidecar{}}
	meta.OriginalPreview = request.originalModulePreview
	meta.Reorganize = reorganize
	meta.ExtensionInputSHA = extensions.InputSHA
	policy, policyErr := a.resolveImportOverwrite(ctx, request)
	if policyErr != nil {
		return plan, policyErr
	}
	if policy.Selection != nil {
		policy.Selection.Plan = plan.ID
	}
	meta.Overwrite = &policy
	seasons := map[int]catalog.Season{}
	seenSources, seenTargets, seenSlots := map[string]bool{}, map[string]bool{}, map[string]bool{}
	seenSourceInodes := map[string]bool{}
	phase("file_plans")
	filePhase := a.performanceStages(ctx, "organize_file_preview", "")
	defer filePhase("")
	for _, requested := range request.Files {
		filePhase("source_snapshot")
		file := PlanFile{ID: id("file_"), Source: requested.Path, Season: requested.Season, Episodes: append([]int(nil), requested.Episodes...), Part: strings.TrimSpace(requested.Part), Status: "ready"}
		if len(request.Files) == 1 {
			file.HistorySource = request.HistorySource
		}
		block := func(reason string) { file.Status = "blocked"; file.Reason = reason }
		if len([]rune(file.Part)) > 64 || importName(file.Part) != file.Part {
			block("Part 必须是有效的文件名片段，不能包含路径或特殊控制字符")
		}
		class := originalImportFileClass(requested)
		video, _ := classifier.Media(class)
		if !video && request.Manual {
			// An HTTP organize carries no module file item, so the classifier has
			// nothing to inspect. Judge by what the operator actually picked: a video
			// extension, or the disc layout when the target is a Blu-ray directory
			// (MoviePilot organizes a disc as a directory, not as one m2ts).
			switch strings.ToLower(filepath.Ext(file.Source)) {
			case ".mkv", ".mp4", ".avi", ".m4v", ".ts", ".mov", ".m2ts", ".wmv", ".flv", ".rmvb":
				video = true
			}
			if !video {
				if info, statErr := os.Stat(filepath.Join(file.Source, "BDMV")); statErr == nil && info.IsDir() {
					video = true
				}
			}
		}
		if request.Manual && !video {
			if classifier.Subtitle(class) {
				file.MaterialKind = "subtitle"
			} else if classifier.Audio(class) {
				file.MaterialKind = "audio"
			}
		}
		sourceAllowed := a.importSourceAllowed(file.Source, request.Manual)
		if !sourceAllowed || !video && file.MaterialKind == "" || seenSources[file.Source] {
			block("源路径未获允许、不是视频或重复选择")
		} else if !request.Manual {
			for _, configured := range a.Settings().Roots {
				if within(configured.Path, file.Source) {
					block("源文件已在配置的媒体库中，请使用资产核对功能")
				}
			}
		}
		seenSources[file.Source] = true
		var inferred *importInferredMedia
		var numbering *media.Numbering
		var nfoReason string
		if sourceAllowed {
			inferred, numbering, nfoReason = a.transferNFOEvidence(ctx, importNFOAnchor(file.Source, class.Bluray))
			if inferred != nil && (inferred.Type != identity.MediaType || inferred.ID != identity.ID) {
				plan.Warnings = append(plan.Warnings, "源 NFO 身份与本次明确选择不同；本计划按你选择的 TMDB 身份整理，请核对后确认。")
			}
		}
		if file.Status == "ready" {
			var locked importSnapshot
			var e error
			if request.displayPreview && request.originalDirectoryPlanned && class.Bluray {
				// Disc member validation was deferred by the display-only collector.
				// A root which changed into a file is no longer the selected disc.
				var entries []originalDirectoryEntry
				locked, entries, e = snapshotOriginalDirectory(file.Source)
				if e != nil {
					var apiErr *APIError
					if errors.As(e, &apiErr) {
						return plan, apiErr
					}
					return plan, bad("INVALID_FILE", "蓝光原盘成员不可访问、包含符号链接或不是普通文件")
				}
				// Manual transfers include these members. The preview can flag them
				// from this same walk without changing admission or snapshot identity.
				file.previewTemporaryFiles, _ = a.countDiscTemporaryFiles(entries)
			} else {
				locked, e = snapshotTransferPath(file.Source)
			}
			if e != nil {
				block("源文件不可访问、包含符号链接或不是普通文件")
			} else {
				file.Device, file.Inode, file.Size, file.ModNS = locked.Device, locked.Inode, locked.Size, locked.ModNS
				file.DirectoryDigest = locked.Directory
				inodeKey := fmt.Sprintf("%d:%d", locked.Device, locked.Inode)
				if seenSourceInodes[inodeKey] {
					block("同一个源 inode 被重复选择，不能冒充不同影片或季集")
				}
				seenSourceInodes[inodeKey] = true
				if locked.Size <= 0 && locked.Directory == "" {
					block("空视频文件不能整理")
				}
			}
		}
		filePhase("episode_information")
		if request.MediaType == "movie" {
			file.Season = 0
			file.Episodes = nil
		} else if file.Status == "ready" && file.DirectoryDigest == "" {
			explicitSeason := requested.SeasonExplicit
			nfoEpisodeID := requested.SourceEpisodeID
			if !providerImport && nfoReason == "" && inferred != nil && inferred.Type == "tv" && inferred.ID == identity.ID && numbering != nil && numbering.Season != nil && len(numbering.Episodes) == 1 && len(file.Episodes) == 0 {
				if !explicitSeason && file.Season == 0 || file.Season == *numbering.Season {
					file.Season = *numbering.Season
					file.Episodes = append([]int(nil), numbering.Episodes...)
					explicitSeason = true
					nfoEpisodeID = inferred.EpisodeID
				}
			}
			parsed := a.parseManualImportFileContext(ctx, requested)
			if explicitSeason && len(file.Episodes) == 0 && parsed.Original != nil && len(parsed.Original.Episodes) > 0 && len(request.Mappings) == 0 {
				// An explicit season override (including 0) changes the season,
				// never the episode number or the video's actual file contents.
				file.Episodes = append([]int(nil), parsed.Original.Episodes...)
			}
			if len(file.Episodes) == 0 && parsed.Original != nil && parsed.Original.Season != nil && len(request.Mappings) == 0 {
				file.Season = *parsed.Original.Season
				file.Episodes = append([]int(nil), parsed.Original.Episodes...)
				explicitSeason = true
			}
			if len(file.Episodes) == 0 && parsed.Original != nil {
				seasonNumber := file.Season
				if seasonNumber == 0 && parsed.Original.Season != nil {
					seasonNumber = *parsed.Original.Season
				}
				if seasonNumber > 0 && seasonNumber <= 1000 {
					season, exists := seasons[seasonNumber]
					if !exists {
						season, err = a.importSeason(ctx, identity, originalMedia, seasonNumber, request.EpisodeGroup)
						if err != nil {
							return plan, err
						}
						seasons[seasonNumber] = season
					}
					known := []media.Episode{}
					for _, episode := range season.Episodes {
						known = append(known, media.Episode{Season: seasonNumber, Episode: episode.EpisodeNumber})
					}
					resolved := media.Resolve(mediaKey(identity), decision.AliasSeasonNumbering(identity, seasonNumber, *parsed.Original), media.Source{}, request.Mappings, known, nil)
					if resolved.Status == media.Parsed {
						for _, episode := range resolved.Standard {
							if file.Season != 0 && file.Season != episode.Season {
								block("映射跨季，需要人工拆分确认")
								break
							}
							file.Season = episode.Season
							file.Episodes = append(file.Episodes, episode.Episode)
						}
					}
				}
			}
			// Fixed MP treats ranges longer than two episodes as the first
			// episode of this physical file, not as evidence for a whole season.
			if len(file.Episodes) > 2 {
				file.Episodes = file.Episodes[:1]
			}
			if file.Season < 0 || file.Season == 0 && !explicitSeason || file.Season > 1000 ||
				len(file.Episodes) == 0 || file.Episodes[0] < 1 {
				block("需要明确标准季集；特别篇须明确第0季")
			}
			if file.Status == "ready" {
				season, exists := seasons[file.Season]
				if !exists {
					season, err = a.importSeason(ctx, identity, originalMedia, file.Season, request.EpisodeGroup)
					if err != nil {
						if ctx.Err() != nil {
							return plan, ctx.Err()
						}
						plan.Warnings = append(plan.Warnings, "未取得该季的辅助集信息，按已识别的季集号整理")
					}
					seasons[file.Season] = season
				}
				if !providerImport && season.SeriesID != 0 && season.SeriesID != identity.ID {
					season.Episodes = nil
				}
				found := 0
				for _, episode := range season.Episodes {
					if file.Status != "ready" {
						break
					}
					// Fixed TmdbEpisode intentionally has no provider episode ID.
					// A validated original module DTO establishes season/episode
					// membership without inventing a native TMDB episode identity.
					if (request.EpisodeGroup != "" || episode.SeasonNumber == file.Season) && slices.Contains(file.Episodes, episode.EpisodeNumber) && (providerImport || episode.ID > 0 || len(episode.OriginalEpisode) > 0) {
						if nfoEpisodeID > 0 && episode.ID != nfoEpisodeID {
							block("NFO 单集来源 ID 与 TMDB 季集不符，需人工核对")
							break
						}
						if episode.EpisodeNumber == file.Episodes[0] {
							meta.Episodes[file.ID] = episode
						}
						found++
						if found == len(file.Episodes) {
							break
						}
					}
				}
			}
		}
		if file.Status == "ready" && request.EpisodeGroup != "" {
			// MP's TV naming defaults an unnumbered Blu-ray directory to season
			// one. This is presentation only, not a claim about disc contents.
			if file.DirectoryDigest != "" && file.Season == 0 && !requested.SeasonExplicit {
				file.Season = 1
			}
			if e := applyImportEpisodeGroup(&file, selectedGroup); e != nil {
				block(e.Error())
			}
		}
		if file.Status == "ready" {
			for _, scope := range file.inventoryScopes() {
				if e := a.ensureNotExcluded(ctx, identity, scope.Season, scope.Episodes); e != nil {
					block(e.Error())
					break
				}
			}
		}
		if file.Status == "ready" {
			title := importName(identity.Title)
			filePhase("naming_context")
			folder := title
			if identity.Year > 0 {
				folder = fmt.Sprintf("%s (%d)", title, identity.Year)
			} else if providerImport {
				folder = fmt.Sprintf("%s (%s-%s)", title, identity.ProviderSource, identity.ProviderID)
			} else {
				folder = fmt.Sprintf("%s (tmdb-%d)", title, identity.ID)
			}
			base := folder
			baseDir := root.Path
			if importBool(request.LibraryTypeFolder, false) && category != "" {
				baseDir = filepath.Join(baseDir, category)
			}
			targetDir := filepath.Join(baseDir, folder)
			if file.Part != "" {
				base += "-" + file.Part
			}
			renaming := importBool(request.Renaming, true)
			hasTransferHandlers := a.originalTransferHasHandlers()
			modulePreview := request.originalModulePreview && (hasTransferHandlers || file.MaterialKind != "" || file.DirectoryDigest != "")
			transferContext := request.Mode == "move" || request.Mode == "softlink" || request.EpisodeGroup != "" || providerImport || hasTransferHandlers || modulePreview || file.MaterialKind != "" || requested.originalResolvedMeta != nil
			metadataPath := file.Source
			if requested.originalMetadataPath != "" {
				metadataPath = requested.originalMetadataPath
			}
			if renaming && identity.MediaType == "movie" && !transferContext {
				parsed, e := a.originalTransferPathMeta(ctx, metadataPath)
				if e != nil {
					return plan, e
				}
				if resolution := parsed.Text("resource_pix"); resolution != "" {
					base += " - " + resolution
				}
			}
			file.Target = filepath.Join(targetDir, base+strings.ToLower(filepath.Ext(file.Source)))
			if !renaming {
				// MoviePilot keeps the original basename directly in the destination
				// when smart naming is off, without title or Season subdirectories.
				file.Target = filepath.Join(baseDir, filepath.Base(file.Source))
			} else if identity.MediaType == "tv" && !transferContext {
				file.Target, err = a.originalTVImportTarget(ctx, identity, file, baseDir, metadataPath)
				if err != nil {
					return plan, err
				}
			}
			if transferContext {
				metadataFile := file
				metadataFile.Source = metadataPath
				original, e := a.originalTransferContextWithMedia(ctx, identity, metadataFile, originalMedia, requested.originalResolvedMeta)
				if e != nil {
					return plan, e
				}
				if len(originalMedia) == 0 || plan.Category != recognizedCategory {
					if e = original.setCategory(plan.Category); e != nil {
						return plan, e
					}
				}
				if (request.Mode == "move" || request.Mode == "softlink") && original.Item == nil {
					original.Item, e = originalLocalFileItem(file.Source)
					if e != nil {
						return plan, e
					}
				}
				if requested.originalItem != nil {
					original.Item = requested.originalItem.Clone()
				}
				if meta.OriginalTransfer == nil {
					meta.OriginalTransfer = map[string]originalTransferFileContext{}
				}
				if season, exists := seasons[file.presentationFile().Season]; !providerImport && exists {
					original.Episodes, e = transferModuleEpisodeRows(ctx, season.Episodes)
					if e != nil {
						return plan, e
					}
				}
				meta.OriginalTransfer[file.ID] = original
				if renaming && !modulePreview {
					var episodes []catalog.Episode
					if season, exists := seasons[file.presentationFile().Season]; !providerImport && exists {
						episodes = season.Episodes
					}
					file.Target, e = a.originalTransferNativeRename(ctx, identity, file, baseDir, original, episodes, false)
					if e != nil {
						return plan, e
					}
					if meta.OriginalNamingBases == nil {
						meta.OriginalNamingBases = map[string]string{}
					}
					meta.OriginalNamingBases[file.ID] = baseDir
				}
			}
			if modulePreview {
				filePhase("module_preview")
				file.Method = request.Mode
				if file.Method == "auto" {
					file.Method = "hardlink"
					if file.Device != uint64(rootStat.Dev) {
						file.Method = "copy"
					}
				}
				meta.Methods[file.ID] = file.Method
				var episodes []catalog.Episode
				if season, exists := seasons[file.presentationFile().Season]; !providerImport && exists {
					episodes = season.Episodes
				}
				preview, callback, e := a.originalTransferModulePreview(ctx, plan, file, meta, request.directorySelection, baseDir, episodes)
				file.Target, file.OriginalPreviewCallback = preview, callback
				if e != nil {
					block(e.Error())
				}
				// The manual source plans related files as separate tasks. Their
				// preview callbacks never probe target existence or publish files.
				plan.Files = append(plan.Files, file)
				if file.MaterialKind != "" || request.originalDirectoryPlanned || request.originalSingleHistory {
					continue
				}
				filePhase("related_files")
				related, e := a.originalTransferRelatedPreview(ctx, plan, file, &meta, request.directorySelection, baseDir, episodes)
				if e != nil {
					return plan, e
				}
				plan.Files = append(plan.Files, related...)
				continue
			}
			filePhase("target_and_slots")
			inPlace := reorganize != nil && file.Target == reorganize.Asset.Path && (request.Mode == "softlink") == (reorganize.Video.Softlink != nil)
			// A hardlink already owned by this library is not a new transfer.
			// Match its original source as well as device/inode. A different
			// source path still follows its own history and overwrite policy.
			if file.Status == "ready" && qualityDownload == nil && reorganize == nil && request.Mode != "move" && request.Mode != "softlink" {
				if owner, ok := a.managedFileByInode(ctx, file.Device, file.Inode); ok && owner.AssetID != "" {
					var existing Asset
					// The record saying "present" is not proof: a file removed outside the
					// program leaves the row behind, and treating that as a completed
					// import made every re-organize answer already_imported — no history
					// row, no copy, nothing in the library.
					if a.Store.Get(ctx, "asset", owner.AssetID, &existing) == nil && existing.State == "present" && existing.RootID == root.ID && existing.SourcePath == file.Source && mediaKey(existing.Media) == mediaKey(identity) && sameCanonicalSlots(existing.inventorySlots(), file.inventorySlots(plan.Media.MediaType)) {
						if _, statErr := os.Stat(existing.Path); statErr == nil || !errors.Is(statErr, fs.ErrNotExist) {
							file.Status = "already_imported"
							file.AssetID = existing.ID
							file.Target = existing.Path
						}
					}
				}
			}
			// An unregistered hardlink is not a completed import. Keep it ready
			// so submission still binds download ownership and execution saves
			// the asset, receipt and callback instead of silently skipping them.
			if !importPath(file.Target) || !within(root.Path, file.Target) || file.Source == file.Target && !inPlace || seenTargets[file.Target] {
				block("目标路径重复、重叠或逃逸")
			} else {
				seenTargets[file.Target] = true
			}
			method := request.Mode
			if method == "auto" {
				method = "hardlink"
				if file.Device != uint64(rootStat.Dev) {
					method = "copy"
				}
			}
			meta.Methods[file.ID] = method
			file.Method = method
			if method == "hardlink" && file.Device != uint64(rootStat.Dev) {
				block("源与目标跨文件系统，硬链接不可用；请选择复制或自动")
			}
			var qualityOwner *qualityAssetSnapshot
			var qualityOwnerErr error
			if meta.Overwrite == nil {
				qualityOwner, qualityOwnerErr = qualityTargetOwner(qualityDownload, file)
			}
			if qualityOwnerErr != nil {
				block(qualityOwnerErr.Error())
			}
			if _, e := os.Lstat(file.Target); e == nil {
				if file.Status == "already_imported" {
					// Keep the inode-owned asset as the authoritative target.
				} else if qualityOwner != nil && file.Status == "ready" {
					stamp, inspectErr := snapshotOwnedTransferPath(file.Target, qualityOwner.Video.Snapshot, qualityOwner.Video.Softlink, true, qualityOwner.Video.SharedDirectory)
					if inspectErr != nil || stamp != qualityOwner.Video.Snapshot {
						block("洗版原视频在预览时已变化")
					}
				} else if inPlace {
					actual, inspectErr := snapshotOwnedTransferPath(file.Target, reorganize.Video.Snapshot, reorganize.Video.Softlink, true, reorganize.Video.SharedDirectory)
					if inspectErr != nil || actual != reorganize.Video.Snapshot {
						block("原整理目标已被外部修改，不能原位重新整理")
					}
				} else {
					var existing Asset
					e = a.assetAtPath(ctx, file.Target, &existing)
					var ownership managedFile
					ownershipErr := a.Store.Get(ctx, "managed_file", tokenHash(file.Target), &ownership)
					actual, targetErr := snapshotOwnedTransferPath(file.Target, ownership.Snapshot, ownership.Softlink, true, ownership.SharedDirectory)
					if request.Mode != "move" && request.Mode != "softlink" && e == nil && mediaKey(existing.Media) == mediaKey(identity) && sameCanonicalSlots(existing.inventorySlots(), file.inventorySlots(plan.Media.MediaType)) && existing.RootID == root.ID && existing.SourcePath == file.Source && (existing.State == "present" || existing.State == "external") && ownershipErr == nil && ownership.RootID == root.ID && ownership.Kind == "video" && ownership.AssetID == existing.ID && ownership.SourceSnapshot == planSnapshot(file) && targetErr == nil && ownership.Snapshot == actual {
						file.Status = "already_imported"
						file.AssetID = existing.ID
					} else {
						if meta.Overwrite == nil {
							block("目标已存在，禁止覆盖")
						}
					}
				}
			} else if !os.IsNotExist(e) {
				block("无法检查目标冲突")
			}
			if file.Status == "ready" && file.MaterialKind == "" {
				for _, canonical := range file.inventorySlots(plan.Media.MediaType) {
					slot := fmt.Sprintf("%d:%d", canonical.Season, canonical.Episode)
					if seenSlots[slot] {
						block("同一季集被多次选择")
						break
					}
					seenSlots[slot] = true
					var count int
					if e := a.Store.reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM asset_slots WHERE media_key=? AND season=? AND episode=? AND asset_id!=?`, mediaKey(identity), canonical.Season, canonical.Episode, request.ReorganizeAssetID).Scan(&count); e != nil {
						return plan, e
					}
					if count > 0 && qualityDownload == nil && meta.Overwrite == nil {
						block("该影片或季集已存在资产，需先核对冲突")
						break
					}
					// A reservation records an in-flight acquisition so the same
					// slot is not fetched twice. It says nothing about whether an
					// existing, complete file may be organized, so it is adopted
					// (or noted) rather than treated as a conflict: organization is
					// driven by the file system.
					var owner string
					e := a.Store.reader().QueryRowContext(ctx, `SELECT intent_id FROM reservations WHERE media_key=? AND season=? AND episode=?`, mediaKey(identity), canonical.Season, canonical.Episode).Scan(&owner)
					if e == nil && owner != request.IntentID {
						adopted, adoptErr := a.adoptDownloadedIntent(ctx, owner, &plan, file)
						if adoptErr != nil {
							return plan, adoptErr
						}
						if request.Manual && len(request.Files) == 1 && meta.DownloadRetry == nil {
							// A manual retry of a failed downloaded source needs a
							// durable proof of the old failed plan. The directory
							// policy may have changed since the download, so the
							// proof lets the current manual selection proceed.
							meta.DownloadRetry, adoptErr = findDownloadImportRetry(ctx, a.Store.reader(), owner, plan, file)
							if adoptErr != nil {
								return plan, adoptErr
							}
							if meta.DownloadRetry != nil {
								adopted = true
							}
						}
						if !adopted {
							// Keep the reservation for the running acquisition but
							// let this file through; the slot is not duplicated by
							// organizing a file that already exists.
							a.log("INFO", "imports", "reservation_kept",
								"整理源文件时保留其他下载的季集占位：该文件已存在，占位仅用于避免重复获取", request.WorkflowID, "")
						}
					}
					if e != nil && !errors.Is(e, sql.ErrNoRows) {
						return plan, e
					}
				}
			}
			if file.Status == "ready" && !inPlace && file.MaterialKind == "" && !request.originalDirectoryPlanned && !request.originalSingleHistory {
				var sidecars []importSidecar
				var e error
				if meta.Overwrite != nil {
					sidecars, e = a.sourceImportSidecars(ctx, file, true)
				} else {
					sidecars, e = a.qualityImportSidecars(ctx, file, qualityDownload)
				}
				if e != nil {
					block("字幕旁车不可访问或发生冲突")
				} else {
					if original, ok := meta.OriginalTransfer[file.ID]; ok {
						for i := range sidecars {
							extra := file
							extra.Source, extra.Target, extra.Size = sidecars[i].Source, sidecars[i].Target, sidecars[i].Snapshot.Size
							// The pinned planner deep-copies the main task metadata for
							// an associated extra; it does not parse the extra's name.
							projection := original
							projection.Item = sidecars[i].Item
							if (request.Mode == "move" || request.Mode == "softlink") && projection.Item == nil {
								projection.Item, e = originalLocalFileItem(sidecars[i].Source)
								if e != nil {
									return plan, e
								}
							}
							sidecars[i].Original = &projection
							if importBool(request.Renaming, true) {
								var episodes []catalog.Episode
								if season, exists := seasons[file.presentationFile().Season]; !providerImport && exists {
									episodes = season.Episodes
								}
								path, e := a.originalTransferNativeRename(ctx, identity, extra, baseDir, projection, episodes, false)
								if e != nil {
									return plan, e
								}
								sidecars[i].NamingBase = baseDir
								sidecars[i].Target = path
								if !within(root.Path, sidecars[i].Target) || sidecars[i].Target == sidecars[i].Source || seenTargets[sidecars[i].Target] {
									return plan, bad("INVALID_TARGET", "插件附加文件命名重复、重叠或逃逸")
								}
								seenTargets[sidecars[i].Target] = true
							}
						}
					}
					meta.Sidecars[file.ID] = sidecars
				}
			}
		}
		plan.Files = append(plan.Files, file)
	}
	filePhase("")
	if meta.DownloadRetry != nil {
		plan.IntentID = meta.DownloadRetry.IntentID
	}
	plan.SpaceNeeded = importSpaceEstimate(plan, meta, uint64(rootStat.Dev))
	if plan.SpaceNeeded > plan.SpaceAvailable && !request.originalModulePreview {
		plan.Warnings = append(plan.Warnings, "当前可用空间不足，不能执行此计划")
		for index := range plan.Files {
			if plan.Files[index].Status == "ready" {
				plan.Files[index].Status = "blocked"
				plan.Files[index].Reason = "媒体库可用空间不足，请释放空间后重新预览"
			}
		}
	}
	if request.displayPreview {
		plan.ID = ""
		return plan, nil
	}
	phase("writer_wait")
	tx, err := a.Store.DB.BeginTx(ctx, nil)
	if err != nil {
		return plan, err
	}
	defer tx.Rollback()
	phase("persist_plan")
	if err = txPut(ctx, tx, "import_plan", plan.ID, plan); err == nil {
		err = txPut(ctx, tx, "import_meta", plan.ID, meta)
	}
	if err != nil {
		return plan, err
	}
	if err = a.saveQualityImportProofTx(ctx, tx, plan, meta, qualityDownload); err != nil {
		return plan, err
	}
	if err = a.saveNativeDirectoryAuthorizationTx(ctx, tx, plan, meta, request.directorySelection); err != nil {
		return plan, err
	}
	return plan, request.audit.commit(ctx, tx)
}

func importEpisodes(episodes []int) []int {
	if len(episodes) == 0 {
		return []int{0}
	}
	return episodes
}

const importAssetAtPathSQL = `SELECT payload FROM library_asset INDEXED BY asset_path WHERE path=? AND state NOT IN ('removed','superseded') LIMIT 1`

func (a *App) assetAtPath(ctx context.Context, path string, dst *Asset) error {
	phase := a.performanceStages(ctx, "asset_lookup", "read_by_path")
	defer phase("")
	var raw []byte
	err := a.Store.reader().QueryRowContext(ctx, importAssetAtPathSQL, path).Scan(&raw)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, dst)
}
