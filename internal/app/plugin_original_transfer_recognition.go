package app

import (
	"context"
	"encoding/json"
	"slices"
	"strconv"

	"light-media/internal/catalog"
	"light-media/internal/plugins"
)

// The directory monitor and manual transfer use the same MetaInfo recognition
// and enrich the resulting MediaInfo before planning.
func (a *App) recognizeTransferFile(ctx context.Context, request ImportRequest, file ImportFileRequest, scanned importScanFile) (ImportRequest, error) {
	phase := a.performanceStages(ctx, "transfer_identify", "parse_path")
	defer phase("")
	path := file.Path
	if file.originalMetadataPath != "" {
		path = file.originalMetadataPath
	}
	meta := file.originalResolvedMeta.DeepCopy()
	if meta == nil {
		var err error
		if scanned.isOriginalDisc() {
			meta, err = a.originalDiscPathMeta(ctx, path)
		} else {
			meta, err = a.originalTransferPathMeta(ctx, path)
		}
		if err != nil {
			return request, err
		}
	}
	if file.SeasonExplicit || file.Season != 0 {
		meta.Set("begin_season", file.Season)
	}
	if len(file.Episodes) > 0 {
		meta.Set("begin_episode", file.Episodes[0])
		meta.Set("end_episode", nil)
		if len(file.Episodes) > 1 {
			meta.Set("end_episode", file.Episodes[len(file.Episodes)-1])
		}
	}
	if file.Part != "" {
		meta.Set("part", file.Part)
	}
	if request.MediaType == "movie" {
		meta.Set("type", "电影")
	} else if request.MediaType == "tv" {
		meta.Set("type", "电视剧")
	}
	shareMeta, err := meta.ToDict()
	if err != nil {
		return request, err
	}
	phase("recognize_media")
	recognized, err := a.originalCatalogRecognizeWithNameFallback(ctx, meta, func() (json.RawMessage, error) {
		fields, err := meta.ToDict()
		if err != nil {
			return nil, err
		}
		return a.originalHostMediaRecognizeMethod(ctx, "recognize_media", plugins.MediaRecognizeRequest{
			Meta: fields, ShareMeta: shareMeta, Source: request.originalRecognitionSource, EpisodeGroup: request.EpisodeGroup,
		})
	})
	if err != nil {
		return request, err
	}
	if !originalModuleResultTruthy(recognized) {
		message := "未识别到匹配的影视，请在“手动整理”中确认影视类型并查询或填写来源编号"
		if request.originalRecognitionSource == "themoviedb" || request.originalRecognitionSource == "" && a.effectiveRecognitionSource() == "themoviedb" {
			message = "未识别到匹配的影视，请在“手动整理”中选择电影或电视剧类型，并查询或填写TheMovieDb编号"
		}
		return request, &APIError{"MEDIA_NOT_FOUND", message, 404}
	}
	phase("obtain_images")
	recognized, err = a.originalTransferObtainImages(ctx, recognized)
	if err != nil {
		return request, err
	}
	identity, err := transferRecognizedMedia(ctx, recognized)
	if err != nil {
		return request, err
	}
	request.MediaType, request.TMDBID, request.originalResolvedMedia = identity.MediaType, identity.ID, recognized
	if !validMedia(identity.MediaType, identity.ID) {
		provider := originalChatMediaProvider{Source: identity.Source, ID: identity.SourceID}
		info, e := originalChatProviderSearchInformation(recognized, &provider, identity.MediaType)
		if e != nil {
			return request, e
		}
		request.providerIdentity = info.Media
		request.originalManualProvider, request.originalDirectoryProvider = request.Manual, !request.Manual
		request.MediaType, request.TMDBID = info.Media.MediaType, 0
	}
	file.originalResolvedMeta = meta
	if identity.MediaType == "tv" {
		// Once the provider confirms a TV series, MetaInfo defaults an
		// omitted season to 1 for numbered episodes.
		meta.Set("type", "电视剧")
		seasons, e := meta.SeasonList()
		if e != nil {
			return request, e
		}
		if len(seasons) > 1 || len(seasons) == 1 && (!seasons[0].IsInt64() || seasons[0].Sign() < 0 || seasons[0].Int64() > 1000) {
			return request, bad("DIRECTORY_NUMBERING_REVIEW", "单个视频需要明确且有效的季号，请在“手动整理”中确认")
		}
		episodes, e := meta.EpisodeList()
		if e != nil {
			return request, e
		}
		if !file.SeasonExplicit && file.Season == 0 && len(seasons) == 1 && (meta.Number("begin_season") != nil || len(episodes) > 0 && !scanned.isOriginalDisc()) {
			file.Season, file.SeasonExplicit = int(seasons[0].Int64()), true
		}
		if len(file.Episodes) == 0 {
			for _, n := range episodes {
				if !n.IsInt64() || n.Sign() <= 0 || n.Int64() > 9999 {
					return request, bad("DIRECTORY_NUMBERING_REVIEW", "剧集编号超出受支持范围")
				}
				file.Episodes = append(file.Episodes, int(n.Int64()))
			}
		}
	}
	request.Files = []ImportFileRequest{file}
	return request, nil
}

func (a *App) transferRecognitionAvailable(request ImportRequest) bool {
	settings := a.Settings()
	if request.originalRecognitionSource != "" || a.effectiveRecognitionSource() != "themoviedb" || settings.TMDB != (TMDBConfig{}) {
		return true
	}
	for _, plugin := range a.originalLoadedPluginSnapshot() {
		if slices.Contains(plugin.manifest.Methods, "get_module") && plugin.mayDeclareModule("recognize_media") {
			return true
		}
	}
	return a.originalEventHasHandler(plugins.EventQuery{Kind: plugins.ChainEventKind, Type: "name.recognize"})
}

func (a *App) originalTransferObtainImages(ctx context.Context, recognized json.RawMessage) (json.RawMessage, error) {
	return a.originalObtainCatalogImagesMethod(ctx, "obtain_images", recognized, func(raw json.RawMessage) (json.RawMessage, error) {
		return originalCatalogTMDBImages(raw, "themoviedb", func(kind string, id any, language any) (json.RawMessage, error) {
			parsed, e := strconv.ParseInt(sourceStringValue(id), 10, 64)
			if e != nil {
				return nil, e
			}
			return a.cachedTMDBImages(ctx, kind, parsed, sourceText(language))
		}, a.Settings().TMDBImageDomain)
	})
}

func (a *App) recognizeTransferTMDBMedia(ctx context.Context, input catalog.Media) (sourceMediaInformation, error) {
	return a.originalRecognizeTMDBMedia(ctx, input, func() (sourceMediaInformation, error) {
		return a.nativeTransferTMDBInformation(ctx, input)
	})
}
