package app

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"light-media/internal/media/words"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"light-media/internal/catalog"
	"light-media/internal/networkproxy"

	"golang.org/x/crypto/bcrypt"
)

type App struct {
	manualParser                     manualRecognitionParser
	organizeLive                     organizeLive
	organizeInbox                    *organizeInbox
	organizeProgress                 sync.Map // file ID -> actual native copied bytes; no per-chunk database writes.
	originalFNOSRefresh              originalFNOSRefreshRuntime
	originalPluginTemporary          originalPluginTemporaryState
	pluginOriginalSourceSites        originalSourceSites
	pluginOriginalSourceConnections  originalSourceConnections
	originalHostBrowserHumanize      bool
	originalHostBrowserHumanPreset   string
	pluginOriginalBase               originalBaseState
	pluginOriginalLarkTestOrigin     string       // Set only by an owned App fixture before Start.
	seedRescueIYUUOrigin             string       // Set only by an owned App fixture before Start.
	cloudflareTestClient             *http.Client // Owned fixture only; never selected by plugin input.
	pluginCustomHostsTestPath        string       // Owned fixture only; never selected by plugin input.
	pluginOriginalSiteInteractions   originalSlashInteractions
	pluginOriginalSubscribes         originalSlashInteractions
	originalChatRSSInvalid           originalChatRSSInvalidEnclosures
	pluginOriginalChatMedia          originalChatMediaInteractions
	originalLocalBackupMu            sync.Mutex
	pluginOriginalMarkets            originalMarketCache
	pluginOriginalInput              originalPluginInputRuntime
	pluginOriginalNotice             originalNoticeRuntime
	pluginImplementationMu           sync.RWMutex
	pluginOriginalEventsMu           sync.Mutex
	pluginOriginalChainHandlers      map[string][]originalMutableEventHandler
	pluginOriginalRunningMu          sync.Mutex
	pluginOriginalRunningOrder       []string
	pluginOriginalCommandsMu         sync.Mutex
	pluginOriginalCommands           map[string]map[string]any
	pluginOriginalRegisteredCommands map[string]json.RawMessage
	pluginOriginalServicesMu         sync.Mutex
	pluginOriginalBackground         originalBackgroundAdmission
	// pluginLoadFailure keeps the most recent plugin load error for the public
	// health endpoint so an operator can read the cause without log access.
	pluginLoadFailure atomic.Pointer[string]
	// pluginIdleTicks counts reaper passes for the health diagnostic probe.
	pluginIdleTicks atomic.Int64
	// startupReconcile carries the last startup source-reconcile outcome.
	startupReconcile atomic.Pointer[startupReconcileStats]
	// jobIndex holds every pending task so dispatch never scans the table.
	jobIndex *jobIndex
	// pluginBuiltinDisabled forces the external worker path. It exists for two
	// honest reasons: an operator rollback (LIGHT_MEDIA_PLUGIN_BUILTIN=off)
	// and framework tests that exercise the wire path with a compiled sample.
	pluginBuiltinDisabled           bool
	pluginOriginalUserUID           atomic.Pointer[string]
	pluginOriginalDirectJobs        originalDirectJobs
	pluginRegisteredAPIs            sync.Map // Exact instance routes refreshed by original register_plugin_api.
	pluginOriginalClasses           sync.Map // Original _plugins: imported compiled class, independent of running and installed.
	pluginOriginalClassOrder        []string // guarded by pluginOriginalRunningMu; source _plugins insertion order
	pluginSubmittedObjects          sync.Map // Exact objects held by accepted asynchronous calls, including failed init.
	pluginRunningInstances          sync.Map // Original _running_plugins: successful initialized call objects, not business enable state.
	systemMessages                  systemMessageRuntime
	bigMemoryMode                   bool               // Trusted startup option; not worker or plugin configuration.
	safeMode                        bool               // Recovery startup skips automatic plugin and background execution.
	pluginDeveloperMode             bool               // Immutable DEV startup option, scoped to plugin local monitoring.
	pluginMarketOverride            *[]string          // Immutable process environment override; never persisted by the settings UI.
	brushRoots                      []string           // Trusted mounts for brush file checks; never exposed as media roots.
	pluginLogRotation               *PluginLogRotation // Source ordinary log environment overrides, fixed for this process.
	resourceSearchPages             *big.Int           // Trusted ordinary SEARCH_RESOURCE_PAGES, normalized at main startup.
	originalSearchKeywordMu         sync.Mutex
	originalSearchKeywordNext       time.Time
	originalSearchKeywordOverflow   bool
	mediaSearchConfiguration        *MediaSearchConfiguration
	transferExtensions              nativeTransferExtensionRuntime
	subscriptionStats               subscriptionStatsRuntime
	recognitionMu                   sync.Mutex
	recognitionMatcher              atomic.Pointer[words.Matcher]
	directoryFileMu                 [32]sync.Mutex
	jobDisplayCache                 atomic.Pointer[jobQueueDisplay]
	jobDisplayRefresh               atomic.Bool
	historySnapshotMu               sync.Mutex
	historySnapshot                 *historySnapshotCache
	brushInventoryCache             atomic.Pointer[brushSiteDisplay]
	sourceSiteDisplayCache          atomic.Pointer[sourceSiteDisplay]
	managedSitesCache               atomic.Pointer[managedSiteDisplay]
	managedSiteHistoryCache         atomic.Pointer[managedSiteHistoryDisplay]
	datedSourceAccounts             datedAccountDisplay
	nativeAccountCache              nativeAccountCache
	latestSourceAccounts            atomic.Pointer[sourceAccountDisplay]
	siteArchive                     atomic.Pointer[accountArchiveDisplay]
	startupPending                  atomic.Bool
	RestartRequested                chan struct{}
	logs                            *runtimeLogger
	logError                        string
	catMu                           sync.Mutex
	mediaCategories                 mediaCategoryRuntime
	catClient                       *catalog.Client
	catCreds                        TMDBConfig
	catProxy                        networkproxy.Config
	metadataProxyMu                 sync.Mutex
	metadataProxyConfig             networkproxy.Config
	metadataProxyClient             *http.Client
	metadataAPITransport            http.RoundTripper
	metadataAPIConfig               networkproxy.Config
	posterDisplay                   posterCache
	imageWork                       catalogImageWork
	cacheReads                      cachedReadFlights
	Store                           *Store
	Dir                             string
	web                             http.Handler
	frontendVersion                 string
	cfgMu                           sync.RWMutex
	settingsCache                   atomic.Pointer[Settings] // Derived snapshot; invalidated on every config write.
	settingsMu                      sync.Mutex
	originalHostOCRHost             string // Immutable ordinary OCR_HOST startup snapshot; never exposed to workers.
	originalHostBrowserEmulation    string
	originalHostFlareSolverrURL     string
	originalHostSettingsMu          sync.Mutex
	originalHostSettingsValues      map[string]json.RawMessage
	originalHostMediaRecognition    *HostMediaRecognitionConfiguration
	originalHostMediaCache          originalHostMediaRecognitionCache
	originalHostMediaProviderCaches sync.Map
	originalHostDouban              originalHostDoubanState
	config                          Settings
	controlMu                       sync.Mutex
	control                         string
	activeWrites                    int
	logMu                           sync.Mutex
	authMu                          sync.Mutex
	pluginOriginalAuth              originalAuthRuntime
	authAttempts                    map[string][]time.Time
	jobWake                         chan struct{}
	importWake                      chan struct{}
	subscriptionWake                chan struct{}
	jobRunningMu                    sync.Mutex
	jobRunning                      map[string]context.CancelFunc
	wg                              sync.WaitGroup
	importMu                        sync.RWMutex
	importTargetProbe               importTargetProbe
	importAdmissionsMu              sync.Mutex
	importAdmissions                map[string]*importAdmission
	importSourceLink                func(int, string, int, string, int) error // Owned syscall-failure seam; nil uses actual Linkat.
	importAutoCommit                func(*sql.Tx) error                       // Owned lost-ack seam; nil uses actual Commit.
	importClaimProbe                func()                                    // Owned test seam; counts real SQL admission attempts.
	// Import admission backoff: a blocked queue keeps due imports in the
	// index, so the queue poller would otherwise wake the import lane every
	// second into an SQL/scope pass that cannot claim anything.
	importBackoffMu    sync.Mutex
	importBlockedUntil time.Time
	importBlockedStep  int
	importBlockedDue   int
	subMu              sync.Mutex
	downloadMu         sync.RWMutex
	downloadLocks      sync.Map // downloader ID -> *sync.Mutex; readers share downloadMu.
	downloaderClients  sync.Map // downloader ID -> *cachedDownloaderClient; cleared with settings.
	materialMu         sync.Mutex
	materials          map[string][]byte
	siteLocks          sync.Map
	// cookieCloudProbe is an owned test seam for the CookieCloud synchronizer;
	// nil uses the real site client. It never affects production behavior.
	cookieCloudProbe func(context.Context, SiteConfig, bool) error
	cancel           context.CancelFunc
	pluginMu         sync.Mutex
	// Serialize original endpoint operations separately from live SDK calls.
	// Shutdown may join workers and must not hold a callback snapshot lock.
	pluginOriginalOperationMu sync.Mutex
	pluginOriginalBroadcast   originalBroadcastRuntime
	pluginStore               *PluginStore
	pluginWake                chan struct{}
	pluginProcess             chan struct{}
}

type Options struct {
	PluginTemporaryFileDays *big.Int // Trusted normalized startup snapshot; nil reads process environment.
	PluginLogRotation       *PluginLogRotation
	ResourceSearchPages     *big.Int
	MediaSearch             *MediaSearchConfiguration
	HostMediaRecognition    *HostMediaRecognitionConfiguration
	PluginDeveloperMode     bool      // Original DEV: plugin monitoring only; no other business debug switches.
	BigMemoryMode           bool      // Original BIG_MEMORY_MODE pool selection, fixed for this App lifetime.
	SafeMode                bool      // Management remains available without automatic background tasks.
	PluginMarketsOverride   *[]string // nil means no process override; an empty list is an explicit empty override.
	DataDir                 string
	Web                     http.Handler
	FrontendVersion         string
}

// appVersion is a var so a release build can stamp the deployed version without
// editing the tree.
var appVersion = "0.58.0"

// buildID identifies the exact build so a deployment can be verified without
// trusting file size. Release builds stamp it with the commit hash.
var buildID = "dev"

// Version reports the compiled application version. The startup updater needs
// it before any App exists.
func Version() string { return appVersion }

// BuildID reports the stamped build identifier.
func BuildID() string { return buildID }

type APIError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Status  int    `json:"-"`
}

func (e *APIError) Error() string { return e.Message }

// HostErrorCode exposes the stable capability error code to in-process builtin
// plugins without coupling them to this package's concrete error type.
func (e *APIError) HostErrorCode() string { return e.Code }

func bad(code, message string) *APIError { return &APIError{Code: code, Message: message, Status: 400} }
func New(opts Options) (*App, error) {
	s, e := OpenStore(opts.DataDir)
	if e != nil {
		return nil, e
	}
	a := &App{pluginDeveloperMode: opts.PluginDeveloperMode, bigMemoryMode: opts.BigMemoryMode, safeMode: opts.SafeMode, RestartRequested: make(chan struct{}, 1), Store: s, Dir: opts.DataDir, web: opts.Web, control: "running", authAttempts: map[string][]time.Time{}, jobWake: make(chan struct{}, generalWakeWorkers), importWake: make(chan struct{}, importWorkerCount), subscriptionWake: make(chan struct{}, subscriptionWorkerCount), materials: map[string][]byte{}}
	a.frontendVersion = opts.FrontendVersion
	a.originalHostDouban.searchStamp = time.Now().Format("20060102")
	a.originalHostOCRHost = originalHostOCRStartupHost(os.LookupEnv)
	a.originalHostBrowserEmulation, a.originalHostFlareSolverrURL = originalHostBrowserStartup(os.LookupEnv)
	a.originalHostBrowserHumanize, a.originalHostBrowserHumanPreset, e = originalHostBrowserHumanStartup(os.LookupEnv)
	if e != nil {
		_ = s.Close()
		return nil, e
	}
	a.originalHostMediaRecognition = cloneHostMediaRecognitionConfiguration(opts.HostMediaRecognition)
	if a.originalHostMediaRecognition == nil {
		a.originalHostMediaRecognition, e = HostMediaRecognitionEnvironment(os.LookupEnv)
		if e != nil {
			_ = s.Close()
			return nil, e
		}
	}
	a.pluginLogRotation = clonePluginLogRotation(opts.PluginLogRotation)
	a.mediaSearchConfiguration = cloneMediaSearchConfiguration(opts.MediaSearch)
	if a.mediaSearchConfiguration == nil {
		a.mediaSearchConfiguration, _ = MediaSearchEnvironment(os.LookupEnv)
	}
	if opts.ResourceSearchPages != nil {
		a.resourceSearchPages = new(big.Int).Set(opts.ResourceSearchPages)
	}
	if opts.PluginMarketsOverride != nil {
		sources := append([]string{}, (*opts.PluginMarketsOverride)...)
		a.pluginMarketOverride = &sources
	}
	var raw []byte
	e = s.DB.QueryRow(`SELECT payload FROM systemconfig WHERE uid='main'`).Scan(&raw)
	if e == nil {
		e = s.Unseal(raw, &a.config)
	} else if errors.Is(e, sql.ErrNoRows) {
		e = nil
		a.config = Settings{Sites: []SiteConfig{}, Downloaders: []DownloaderConfig{}, Roots: []Root{}, AllowedRoots: []string{}}
	}
	if e != nil {
		s.Close()
		return nil, e
	}
	if e = a.originalHostInitializeMediaExtensions(os.LookupEnv); e != nil {
		_ = s.Close()
		return nil, e
	}
	// Earlier releases imported Rousi as generic NexusPHP. Select its native
	// adapter on load while preserving the saved site ID, origin and credentials.
	// The encrypted configuration is left intact until the user next saves it.
	for i := range a.config.Sites {
		site := &a.config.Sites[i]
		if site.Kind == "nexusphp" {
			if kind, _, _, err := siteImportOrigin(site.BaseURL); err == nil && kind == "rousi" {
				site.Kind = "rousi"
			}
		}
	}
	if e = a.bootstrapNativeSiteIdentities(context.Background()); e != nil {
		s.Close()
		return nil, e
	}
	if e = a.ensureSiteTable(context.Background()); e != nil {
		s.Close()
		return nil, e
	}
	if e = ensureUserTable(context.Background(), s.DB); e != nil {
		s.Close()
		return nil, e
	}
	a.pluginStore, e = NewPluginStore(context.Background(), s)
	if e == nil {
		e = a.loadRecognitionWords(context.Background())
	}
	if e != nil {
		s.Close()
		return nil, e
	}
	a.pluginWake = make(chan struct{}, 1)
	a.pluginProcess = make(chan struct{}, 1)
	// The global default is fixed; explicit directory and manual choices remain independent.
	a.config.AutoImportMode = "hardlink"
	if e = mountedMediaRoots(&a.config, a.Dir, os.Getenv("LIGHT_MEDIA_MEDIA_ROOTS")); e != nil {
		s.Close()
		return nil, e
	}
	if a.brushRoots, e = mountedDirectoryRoots(a.Dir, os.Getenv("LIGHT_MEDIA_BRUSH_ROOTS"), "LIGHT_MEDIA_BRUSH_ROOTS"); e != nil {
		s.Close()
		return nil, e
	}
	var control struct {
		State string `json:"state"`
	}
	if s.Get(context.Background(), "control", "global", &control) == nil && control.State != "running" {
		a.control = "paused"
	}
	if e = os.MkdirAll(filepath.Join(a.Dir, "logs"), 0700); e != nil {
		s.Close()
		return nil, e
	}
	// Temporary diagnostics are intentionally never restored from persisted settings.
	for i := range a.config.Downloaders {
		a.config.Downloaders[i].SharedPaths = true
	}
	a.config.DebugUntil = ""
	if a.config.LogLevel == "DEBUG" {
		a.config.LogLevel = "INFO"
	}
	a.invalidateSettings()
	a.logs, e = newRuntimeLogger(a)
	if e != nil {
		s.Close()
		return nil, e
	}
	a.originalHostMediaCache.mu.Lock()
	e = a.originalHostMediaCacheLoadLocked(context.Background())
	a.originalHostMediaCache.mu.Unlock()
	if e != nil {
		a.log("ERROR", "metadata", "recognize_cache_restore_failed", "恢复媒体识别缓存失败", "", "")
	}
	if e = a.initializeOriginalPluginTemporary(opts.PluginTemporaryFileDays); e != nil {
		a.logs.close()
		_ = s.Close()
		return nil, e
	}
	// Match the original CategoryHelper process lifetime. Syntax failures start
	// empty on a cold process; a later failed/empty reload retains these maps.
	_, _ = a.currentMediaCategoryPolicy()
	a.organizeInbox, e = openOrganizeInbox(a.Dir)
	if e == nil {
		e = a.restoreOrganizeSubjects(context.Background())
		if e != nil {
			_ = a.organizeInbox.db.Close()
		}
	}
	if e != nil {
		a.logs.close()
		_ = s.Close()
		return nil, e
	}
	a.primeHistorySnapshot()
	return a, nil
}
func (a *App) Start(parent context.Context) {
	ctx, cancel := context.WithCancel(parent)
	a.cancel = cancel
	// Return idle high-water pages even in safe mode: recovery sessions hold the
	// same mapped heap without running any plugin.
	a.wg.Add(1)
	go func() { defer a.wg.Done(); a.runMemoryReclaim(ctx) }()
	// Report a heap limit that pins every GC goal to the live set: the symptom
	// is one busy core with no error, so it must not stay silent.
	a.wg.Add(1)
	go func() { defer a.wg.Done(); a.runGCPressureMonitor(ctx) }()
	// A failed download job from an older host may have left its intent planned
	// with a reservation. Settle that no-effect state before subscriptions and
	// workers can treat the slot as in-flight.
	if settled, settleErr := a.settleStaleDownloadIntents(ctx); settleErr != nil {
		a.log("ERROR", "downloads", "stale_download_settle_failed", "清理未提交下载任务的季集占用失败："+a.clean(settleErr.Error()), "", "")
	} else if settled > 0 {
		a.log("INFO", "downloads", "stale_download_settled", fmt.Sprintf("已释放 %d 个未提交下载任务的季集占用", settled), "", "")
	}
	// Load pending work into the dispatch index before any worker starts, so
	// rows written by a previous run are claimable and the queue never needs a
	// table scan to find them.
	if err := a.loadJobIndex(ctx); err != nil {
		a.log("WARN", "jobs", "index_load_failed", "无法装入待执行任务，调度将退回表查询", "", "")
	}
	a.wg.Add(1)
	go func() { defer a.wg.Done(); a.drainOrganizeInbox(ctx) }()
	// One pass per start releases source files a restart could have baselined.
	a.wg.Add(1)
	go func() { defer a.wg.Done(); a.runDirectoryStartupReconcile(ctx) }()
	// Plugin worker retirement is a no-op in safe mode: no plugin object is
	// loaded, so the loop observes an empty snapshot.
	a.wg.Add(1)
	go func() { defer a.wg.Done(); a.runPluginIdleReaper(ctx) }()
	if a.safeMode {
		a.log("INFO", "runtime", "safe_mode", "安全模式已启动：跳过插件加载、定时任务、监控和自动同步，管理接口仍可使用", "", "")
		return
	}
	// Populate the small local read models once, independently of readiness.
	// Normal requests check their committed versions on every use.
	a.wg.Add(1)
	go func() { defer a.wg.Done(); a.warmNavigationData(ctx) }()
	// Align persisted installation rows with the compiled-in catalog before
	// any object loads: shipping this build upgrades every builtin plugin.
	a.adoptBuiltinVersions(ctx)
	if err := a.restoreOriginalPluginCode(ctx); err != nil {
		a.log("ERROR", "plugins", "code_restore_failed", "恢复插件代码备份失败，继续加载现有插件", "", "")
	}
	if err := a.initializeOriginalSourceConnections(ctx, nil); err != nil {
		a.log("ERROR", "downloaders", "source_connection_initialize_failed", "下载器模块连接初始化中断", "", "")
	}
	a.initializeOriginalCommonService(time.Now())
	if err := a.initializeOriginalPlugins(ctx); err != nil {
		a.log("ERROR", "plugins", "initialize_failed", "恢复插件初始化失败，请查看插件执行记录", "", "")
	}
	a.wg.Add(1)
	go func() { defer a.wg.Done(); a.warmNavigationFrontends(ctx) }()
	a.completeOriginalChatRestart(ctx)
	if err := a.recoverOriginalScrapeBatches(ctx); err != nil {
		a.log("ERROR", "import", "scrape_batch_recovery_failed", "整理刮削批次恢复失败，请检查任务状态", "", "")
	}
	for i := 0; i < localWorkerCount; i++ {
		a.wg.Add(1)
		go func() { defer a.wg.Done(); a.jobWorker(ctx, localJobs) }()
	}
	a.wg.Add(1)
	go func() { defer a.wg.Done(); a.jobWorker(ctx, externalJobs) }()
	for i := 0; i < importWorkerCount; i++ {
		a.wg.Add(1)
		go func() { defer a.wg.Done(); a.jobWorker(ctx, importJobs) }()
	}
	for i := 0; i < subscriptionWorkerCount; i++ {
		a.wg.Add(1)
		go func() { defer a.wg.Done(); a.jobWorker(ctx, subscriptionJobs) }()
	}
	a.wg.Add(1)
	go func() { defer a.wg.Done(); a.queuePoller(ctx) }()
	a.wg.Add(1)
	go func() { defer a.wg.Done(); a.scheduler(ctx) }()
	a.wg.Add(1)
	go func() { defer a.wg.Done(); a.watchDirectoryEvents(ctx) }()
	a.wg.Add(1)
	go func() { defer a.wg.Done(); a.subscriptionScheduler(ctx) }()
	a.wg.Add(1)
	go func() { defer a.wg.Done(); a.runOriginalPluginScheduler(ctx) }()
	a.wg.Add(1)
	go func() { defer a.wg.Done(); a.runOriginalLocalRepositoryWatcher(ctx) }()
	a.wg.Add(1)
	go func() { defer a.wg.Done(); a.runOriginalMarketRefresh(ctx) }()
	a.wg.Add(1)
	go func() { defer a.wg.Done(); a.runOriginalNoticeQueue(ctx) }()
	a.wg.Add(1)
	go func() { defer a.wg.Done(); a.runImportMetaArchive(ctx) }()
	a.wg.Add(1)
	go func() { defer a.wg.Done(); a.runHistoryRecoveryMigration(ctx) }()
	if a.admitOriginalBackground() {
		go func() { defer a.wg.Done(); a.synchronizeOriginalPluginsAtStartup(ctx) }()
	}
	a.log("INFO", "runtime", "started", "服务已启动", "", "")
	a.controlMu.Lock()
	initialControl := a.control
	a.controlMu.Unlock()
	controlLabel := map[string]string{"running": "运行中", "paused": "已暂停", "pausing": "暂停中"}[initialControl]
	if controlLabel == "" {
		controlLabel = initialControl
	}
	a.logStructured("INFO", "runtime", "recovery_checked", "核对启动恢复", "", logResultSuccess, fmt.Sprintf("数据库版本 1；启动恢复 %d 个未完成任务；自动化%s", a.Store.RecoveredJobs, controlLabel), "", "")
}
func (a *App) Close() error {
	// Source Scheduler.stop joins accepted public services while their ordinary
	// manager/notice/continuation authority is still available.
	a.drainOriginalPluginScheduler()
	backupPluginCode := func() {
		if !a.safeMode {
			if err := a.backupOriginalPluginCode(context.Background()); err != nil {
				a.log("ERROR", "plugins", "code_backup_failed", "备份插件代码失败，继续停止插件", "", "")
			}
		}
	}
	privateOwners := a.beginOriginalPrivateSchedulerDrain()
	boundOwners := a.beginOriginalBoundEntriesShutdown()
	if privateOwners || boundOwners {
		a.pluginOriginalOperationMu.Lock()
		backupPluginCode()
		a.pluginOriginalOperationMu.Unlock()
		a.closeOriginalSessions()
	}
	if boundOwners {
		a.drainOriginalBoundEvents()
	}
	a.closeOriginalBackgroundAdmission()
	if a.cancel != nil {
		a.cancel()
	}
	a.pluginOriginalInput.clear()
	a.stopOriginalNoticeQueue()
	// Join any package update before closing its loaded object. Both automatic
	// synchronizers recheck sealed admission under this same operation lock.
	a.pluginOriginalOperationMu.Lock()
	if !privateOwners && !boundOwners {
		backupPluginCode()
		a.closeOriginalSessions()
	}
	a.pluginOriginalOperationMu.Unlock()
	a.stopOriginalUnpublishedSubmissions(context.Background(), "")
	a.systemMessages.close()
	a.stopSubscriptionStatistics()
	a.wg.Wait()
	if err := a.saveOriginalHostMediaCache(context.Background()); err != nil {
		a.log("ERROR", "metadata", "recognize_cache_save_failed", "保存媒体识别缓存失败", "", "")
	}
	a.closeSubscriptionStatisticsHTTP()
	a.log("INFO", "runtime", "stopped", "服务已停止", "", "")
	a.catMu.Lock()
	if a.catClient != nil {
		a.catClient.CloseIdleConnections()
	}
	a.catMu.Unlock()
	a.closeImageWork()
	a.metadataProxyMu.Lock()
	if a.metadataProxyClient != nil {
		a.metadataProxyClient.CloseIdleConnections()
	}
	a.closeMetadataAPITransportLocked()
	a.metadataProxyMu.Unlock()
	// Source stop_modules disposes its DB before clear_temp. This Go logger
	// persists shutdown diagnostics in Store, so keep only logger/store open
	// until this host-owned step completes; all plugin/callback joins precede it.
	if err := a.clearOriginalPluginTemporary(); err != nil {
		a.log("ERROR", "plugins", "temp_cleanup_failed", fmt.Sprintf("清理插件共享临时目录失败，继续关闭服务: %v", err), "", "")
	}
	a.logs.close()
	var inboxErr error
	if a.organizeInbox != nil {
		inboxErr = a.organizeInbox.db.Close()
	}
	return errors.Join(inboxErr, a.Store.Close())
}
func (a *App) Settings() Settings { return *a.settingsSnapshot() }

// settingsCacheDisabledForTests lets package tests mutate a.config directly
// without reading a stale derived snapshot. TestMain enables it for the test
// binary; production keeps the cache and covers invalidation explicitly.
var settingsCacheDisabledForTests atomic.Bool

func (a *App) settingsSnapshot() *Settings {
	// Settings is read on hot paths such as the directory monitor, where the
	// JSON round trip and per-site credential decoding used to dominate CPU.
	// The cached value is only read by callers; slices are never mutated in
	// place, so sharing them keeps the copy cheap.
	if !settingsCacheDisabledForTests.Load() {
		if cached := a.settingsCache.Load(); cached != nil {
			return cached
		}
	}
	a.cfgMu.Lock()
	defer a.cfgMu.Unlock()
	if !settingsCacheDisabledForTests.Load() {
		if cached := a.settingsCache.Load(); cached != nil {
			return cached
		}
	}
	b, _ := json.Marshal(a.config)
	var c Settings
	_ = json.Unmarshal(b, &c)
	if c.PluginServerURL == nil {
		value := originalPluginDefaultServerURL(os.LookupEnv)
		c.PluginServerURL = &value
	}
	applyCookieCloudDefaults(&c)
	if a.pluginMarketOverride != nil {
		c.PluginMarkets = append([]string{}, (*a.pluginMarketOverride)...)
	}
	c.redactions = settingsRedactions(c)
	c.redactionReplacer = newSettingsRedactionReplacer(c.redactions)
	c.redactionsBuilt = true
	c.accountCacheKey = siteAccountCacheKey(c.Sites)
	c.siteAccountKeys = make(map[string]string, len(c.Sites))
	for _, site := range c.Sites {
		c.siteAccountKeys[site.ID] = tokenHash(string(mustCleanSeedJSON(site)))
	}
	if !settingsCacheDisabledForTests.Load() {
		a.settingsCache.Store(&c)
	}
	return &c
}

// invalidateSettings drops the derived snapshot after any config write.
func (a *App) invalidateSettings() {
	a.settingsCache.Store(nil)
	a.downloaderClients.Range(func(key, _ any) bool {
		a.downloaderClients.Delete(key)
		return true
	})
	a.brushInventoryCache.Store(nil)
	a.managedSitesCache.Store(nil)
	a.sourceSiteDisplayCache.Store(nil)
}
func (a *App) saveSettings(ctx context.Context, c Settings) error {
	a.pluginMu.Lock()
	defer a.pluginMu.Unlock()
	return a.saveSettingsWithEffect(ctx, c, nil)
}

// Callers hold settingsMu. The existing download/import lock order also binds
// plugin site changes to the same publication boundary as all other settings.
func (a *App) saveSettingsWithEffect(ctx context.Context, c Settings, effect func(context.Context, *sql.Tx, *Settings) error) error {
	return a.persistSettingsWithEffect(ctx, c, effect, false)
}

func (a *App) persistSettingsWithEffect(ctx context.Context, c Settings, effect func(context.Context, *sql.Tx, *Settings) error, credentialsOnly bool) error {
	if a.pluginMarketOverride != nil {
		a.cfgMu.RLock()
		c.PluginMarkets = append([]string(nil), a.config.PluginMarkets...)
		a.cfgMu.RUnlock()
	}
	if err := validateRecognitionSource(c.RecognitionSource); err != nil {
		return err
	}
	if err := normalizeProxySettings(&c); err != nil {
		return err
	}
	normalizeCookieCloudSettings(&c)
	c.DebugUntil = ""
	c.AutoImportMode = "hardlink"
	for i := range c.Downloaders {
		c.Downloaders[i].APIKey = strings.TrimSpace(c.Downloaders[i].APIKey)
		if c.Downloaders[i].ClearAPIKey {
			c.Downloaders[i].APIKey = ""
		}
		c.Downloaders[i].ClearAPIKey = false
	}
	// Effects may mutate configuration inside the transaction, so they never
	// qualify for the authentication-only lock bypass. Normalize every enabled
	// site before deciding: a legacy *other* site can change identity too.
	credentialsOnly = credentialsOnly && effect == nil
	if credentialsOnly {
		for i := range c.Sites {
			if c.Sites[i].Enabled {
				if err := normalizeManagedSite(&c.Sites[i]); err != nil {
					return err
				}
			}
		}
	}
	// Normalization can change non-site settings too; never let a legacy
	// configuration silently widen the credential-only bypass.
	credentialsOnly = credentialsOnly && siteCredentialsOnly(a.Settings(), c)
	phase := a.performanceStages(ctx, "settings_save", "download_lock")
	defer phase("")
	if !credentialsOnly {
		if err := lockSettingsContext(ctx, &a.downloadMu); err != nil {
			return err
		}
		defer a.downloadMu.Unlock()
		phase("import_lock")
		if err := lockSettingsContext(ctx, &a.importMu); err != nil {
			return err
		}
		defer a.importMu.Unlock()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	previous := a.Settings()
	phase("writer_wait")
	tx, err := a.Store.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	phase("validate_and_persist")
	if effect != nil {
		if err := effect(ctx, tx, &c); err != nil {
			return err
		}
	}
	for i := range c.Sites {
		if c.Sites[i].Enabled {
			if err := normalizeManagedSite(&c.Sites[i]); err != nil {
				return err
			}
		}
	}
	if err := validateSettings(c); err != nil {
		return err
	}
	if err := a.reconcileNativeSiteIdentitiesTx(ctx, tx, previous, c); err != nil {
		return err
	}
	if err := a.pruneDeletedCoreSiteReferencesTx(ctx, tx, previous, &c); err != nil {
		return err
	}
	if err := validateSettings(c); err != nil {
		return err
	}
	if err := bumpPriorityRuleRevisions(ctx, tx, previous.PriorityRules, c.PriorityRules); err != nil {
		return err
	}
	sealed, err := a.Store.Seal(c)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO systemconfig(uid,key,payload,updated_at,record_kind) VALUES('main','main',?,?,'config') ON CONFLICT(uid) DO UPDATE SET payload=excluded.payload,updated_at=excluded.updated_at`, sealed, now()); err != nil {
		return err
	}
	if err := replaceSiteTableTx(ctx, tx, c.Sites); err != nil {
		return err
	}
	for _, site := range c.Sites {
		for _, old := range previous.Sites {
			if old.ID == site.ID && a.managedSiteKey(old) != a.managedSiteKey(site) {
				for _, query := range []string{`DELETE FROM site_state WHERE id=?`, `DELETE FROM site_cooldown WHERE id=?`} {
					if _, err := tx.ExecContext(ctx, query, site.ID); err != nil {
						return err
					}
				}
			}
		}
	}
	phase("commit")
	if err := tx.Commit(); err != nil {
		return err
	}
	phase("publish_and_plugins")
	a.cfgMu.Lock()
	a.config = c
	a.invalidateSettings()
	a.cfgMu.Unlock()
	a.reloadInitializedOriginalSourceConnections(ctx, previous.Downloaders, c.Downloaders)
	a.emitStandardSiteDeletions(ctx, previous, c)
	a.emitStandardPluginSettingsChanged(ctx, previous, a.Settings())
	a.logStructured("INFO", "settings", "updated", "保存系统设置", "", logResultSuccess, "连接和路径设置已更新", "", "")
	return nil
}

func (a *App) paused() bool {
	a.controlMu.Lock()
	defer a.controlMu.Unlock()
	return a.control != "running"
}
func (a *App) beginWrite() (func(), error) {
	a.controlMu.Lock()
	defer a.controlMu.Unlock()
	if a.control != "running" {
		return nil, &APIError{"AUTOMATION_PAUSED", "自动化已暂停，请先恢复后执行写操作", 409}
	}
	a.activeWrites++
	return func() {
		a.controlMu.Lock()
		defer a.controlMu.Unlock()
		a.activeWrites--
		if a.control == "pausing" && a.activeWrites == 0 {
			a.control = "paused"
			_ = a.Store.Put(context.Background(), "control", "global", map[string]string{"state": "paused"})
		}
	}, nil
}
func (a *App) setControl(ctx context.Context, pause bool) error {
	a.controlMu.Lock()
	defer a.controlMu.Unlock()
	state := "running"
	if pause {
		state = "paused"
		if a.activeWrites > 0 {
			state = "pausing"
		}
	}
	if e := a.Store.Put(ctx, "control", "global", map[string]string{"state": state}); e != nil {
		return e
	}
	a.control = state
	if !pause {
		// Rows parked by older builds are released with the rest of the queue.
		_, _ = a.Store.DB.ExecContext(ctx, `UPDATE jobs SET state='queued',run_at=unixepoch() WHERE state IN ('waiting_paused','retry_wait')`)
		a.wakeAllQueues()
	}
	a.log("INFO", "control", state, map[string]string{"running": "全局自动化已运行", "paused": "全局自动化已暂停", "pausing": "正在暂停全局自动化，等待当前写入结束"}[state], "", "")
	return nil
}

var urlPattern = regexp.MustCompile(`(?i)https?://[^\s"<>]+`)

func settingsRedactions(c Settings) []string {
	if c.redactionsBuilt {
		return c.redactions
	}
	secrets := []string{c.TMDB.APIKey, c.TMDB.AccessToken, c.FNOS.Password, c.APIToken}
	secrets = append(secrets, proxySecrets(c.ProxyHost)...)
	secrets = append(secrets, c.GitHubToken, c.RepoGitHubToken)
	for _, pair := range strings.Split(c.RepoGitHubToken, ",") {
		if parts := strings.Split(pair, ":"); len(parts) == 2 {
			secrets = append(secrets, strings.TrimSpace(parts[1]))
		}
	}
	for _, x := range c.Sites {
		secrets = append(secrets, x.Cookie, x.APIKey, x.Token, x.RSS, string(x.Note))
	}
	for _, x := range c.Downloaders {
		secrets = append(secrets, x.Password, x.APIKey)
	}
	return secrets
}
func newSettingsRedactionReplacer(secrets []string) *strings.Replacer {
	pairs := make([]string, 0, len(secrets)*2)
	for _, v := range secrets {
		if v != "" {
			pairs = append(pairs, v, "[REDACTED]")
		}
	}
	if len(pairs) == 0 {
		return nil
	}
	return strings.NewReplacer(pairs...)
}

func cleanWithSettings(s string, c Settings) string {
	if s == "" {
		return ""
	}
	if c.redactionsBuilt {
		if c.redactionReplacer != nil {
			s = c.redactionReplacer.Replace(s)
		}
		return urlPattern.ReplaceAllString(s, "[URL]")
	}
	return redactSettingsValues(s, settingsRedactions(c))
}
func redactSettingsValues(s string, secrets []string) string {
	if s == "" {
		return ""
	}
	if replacer := newSettingsRedactionReplacer(secrets); replacer != nil {
		s = replacer.Replace(s)
	}
	return urlPattern.ReplaceAllString(s, "[URL]")
}
func (a *App) clean(s string) string {
	return boundedLogString(cleanWithSettings(s, a.Settings()), 2048)
}
func (a *App) log(level, module, event, message, workflow, job string) {
	entry := map[string]any{"time": now(), "id": id("log_"), "level": level, "module": module, "event": event, "message": message, "app_version": appVersion, "workflow_id": workflow, "job_id": job}
	a.writeLog(entry)
}
func (a *App) logEntry(level, module, event, message, action, target, result, detail, workflow, job string, extra map[string]any) map[string]any {
	entry := map[string]any{"time": now(), "id": id("log_"), "level": level, "module": module, "event": event, "message": message, "app_version": appVersion, "workflow_id": workflow, "job_id": job}
	if action != "" {
		entry["action"] = action
	}
	if target != "" {
		entry["target"] = target
	}
	if result != "" {
		entry["result"] = result
	}
	if detail != "" {
		entry["detail"] = detail
	}
	for k, v := range extra {
		entry[k] = v
	}
	return entry
}
func (a *App) logStructuredExtra(level, module, event, action, target, result, detail, workflow, job string, extra map[string]any) {
	message := composeLogMessage(action, target, result, detail)
	a.writeLog(a.logEntry(level, module, event, message, action, target, result, detail, workflow, job, extra))
}
func (a *App) logStructured(level, module, event, action, target, result, detail, workflow, job string) {
	a.logStructuredExtra(level, module, event, action, target, result, detail, workflow, job, nil)
}
func (a *App) writeLog(entry map[string]any) {
	if a.logs != nil {
		a.logs.enqueue(entry)
	}
}
func (a *App) debugJobEventEnabled(module string) bool {
	return a.logs != nil && a.logs.debugModuleEnabled(module)
}

func (a *App) recordJobEvent(ctx context.Context, j Job, level, module, event, message, action, target, result, detail string) {
	if level == "DEBUG" && !a.debugJobEventEnabled(module) {
		return
	}
	_, _ = a.Store.DB.ExecContext(ctx, `INSERT INTO events(time,workflow_id,job_id,level,module,event,message) VALUES(?,?,?,?,?,?,?)`, now(), j.WorkflowID, j.ID, level, module, event, message)
	a.writeLog(a.logEntry(level, module, event, message, action, target, result, detail, j.WorkflowID, j.ID, nil))
}
func (a *App) event(ctx context.Context, j Job, level, module, event, message string) {
	if level == "DEBUG" && !a.debugJobEventEnabled(module) {
		return
	}
	meta := jobLogMetaFromContext(ctx)
	action := logEventAction(module, event, meta.Action)
	if action == "" {
		action = jobActionLabel(j.Kind)
	}
	target := meta.Target
	message = logHumanizeMessage(message)
	if target != "" && !strings.Contains(message, target) {
		message = prefixLogTarget(action, target, message)
	}
	message = a.clean(message)
	a.recordJobEvent(ctx, j, level, module, event, message, action, target, "", "")
}

// eventResult writes a job event whose operation/outcome is known by the
// caller. The event message and the structured application log share the
// exact same sentence.
func (a *App) eventResult(ctx context.Context, j Job, level, module, event, result, detail string) {
	if level == "DEBUG" && !a.debugJobEventEnabled(module) {
		return
	}
	meta := jobLogMetaFromContext(ctx)
	action := logEventAction(module, event, meta.Action)
	if action == "" {
		action = jobActionLabel(j.Kind)
	}
	message := a.clean(composeLogMessage(action, meta.Target, result, detail))
	a.recordJobEvent(ctx, j, level, module, event, message, action, meta.Target, result, detail)
}

// Kept for internal callers; HTTP uses the explicit cursor/coverage response.
func (a *App) readLogs(q map[string]string) ([]map[string]any, error) {
	page, err := a.queryLogs(context.Background(), q)
	return page.Entries, err
}
func tokenHash(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }
func (a *App) hasAdmin() bool {
	ok, _ := a.hasAdminContext(context.Background())
	return ok
}
func (a *App) hasAdminContext(ctx context.Context) (bool, error) {
	var n int
	err := a.Store.bootstrapReader().QueryRowContext(ctx, `SELECT COUNT(*) FROM admin`).Scan(&n)
	return n > 0, err
}
func (a *App) auth(w http.ResponseWriter, r *http.Request) (bool, error) {
	var in struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if e := decodeBody(w, r, &in); e != nil {
		return false, e
	}
	if len(in.Username) < 1 || len(in.Username) > 64 || len(in.Password) < 10 || len(in.Password) > 72 {
		return false, bad("INVALID_CREDENTIALS", "用户名需为1–64字节，密码需为10–72字节")
	}
	host := loginClientHost(r, a.Settings().TrustedProxies)
	a.authMu.Lock()
	ts := a.authAttempts[host]
	valid := ts[:0]
	for _, t := range ts {
		if time.Since(t) < 15*time.Minute {
			valid = append(valid, t)
		}
	}
	if len(valid) >= 10 {
		a.authMu.Unlock()
		return false, &APIError{"RATE_LIMITED", "登录尝试过多，请15分钟后重试", 429}
	}
	// Reserve an attempt before bcrypt so concurrent requests cannot bypass the
	// limit. Only failed attempts remain after a successful authentication.
	a.authAttempts[host] = append(valid, time.Now())
	if len(a.authAttempts) > 1000 {
		a.authAttempts = map[string][]time.Time{host: a.authAttempts[host]}
	}
	a.authMu.Unlock()
	if r.URL.Path == "/api/auth/setup" {
		hash, e := bcrypt.GenerateFromPassword([]byte(in.Password), bcrypt.DefaultCost)
		if e != nil {
			return false, e
		}
		// Create the credential authority and its MoviePilot projection in one
		// transaction: a failed projection must not leave a half-configured admin.
		tx, e := a.Store.DB.BeginTx(r.Context(), nil)
		if e != nil {
			return false, e
		}
		defer tx.Rollback()
		if _, e = tx.ExecContext(r.Context(), `INSERT INTO admin(id,username,password_hash) VALUES(1,?,?)`, in.Username, hash); e != nil {
			return false, &APIError{"ALREADY_CONFIGURED", "管理员已创建，请登录", 409}
		}
		if e = syncAdminUser(r.Context(), tx, in.Username, hash); e != nil {
			return false, e
		}
		if e = tx.Commit(); e != nil {
			return false, e
		}
	} else {
		var name string
		var hash []byte
		e := a.Store.DB.QueryRowContext(r.Context(), `SELECT username,password_hash FROM admin WHERE id=1`).Scan(&name, &hash)
		if e != nil || name != in.Username || bcrypt.CompareHashAndPassword(hash, []byte(in.Password)) != nil {
			return false, &APIError{"UNAUTHORIZED", "用户名或密码不正确", 401}
		}
	}
	a.pruneExpiredSessions(r.Context())
	token := id("")
	_, e := a.Store.DB.ExecContext(r.Context(), `INSERT INTO sessions VALUES(?,?)`, tokenHash(token), time.Now().Add(7*24*time.Hour).Unix())
	if e != nil {
		return false, e
	}
	a.authMu.Lock()
	delete(a.authAttempts, host)
	a.authMu.Unlock()
	http.SetCookie(w, sessionCookie(r, token, 604800))
	a.log("INFO", "auth", "login", "管理员已登录", "", "")
	return true, nil
}
func (a *App) pruneExpiredSessions(ctx context.Context) {
	if _, e := a.Store.DB.ExecContext(ctx, `DELETE FROM sessions WHERE expires_at<=?`, time.Now().Unix()); e != nil {
		a.log("WARN", "auth", "session_prune_failed", "清理过期会话失败: "+a.clean(e.Error()), "", "")
	}
}

func (a *App) authenticated(r *http.Request) bool {
	cookie, e := r.Cookie(sessionCookie(r, "", 0).Name)
	if e != nil || len(cookie.Value) > 128 {
		return false
	}
	var expires int64
	e = a.Store.bootstrapReader().QueryRowContext(r.Context(), `SELECT expires_at FROM sessions WHERE token_hash=?`, tokenHash(cookie.Value)).Scan(&expires)
	return e == nil && expires > time.Now().Unix()
}
func (a *App) cached(ctx context.Context, key string, ttl time.Duration, dst any, fetch func() (any, error)) (time.Time, error) {
	result := a.cachedRead(ctx, key, ttl, fetch)
	if result.err != nil {
		return result.at, result.err
	}
	return result.at, json.Unmarshal(result.data, dst)
}

func (a *App) catalog() *catalog.Client {
	settings := a.Settings()
	c := settings.TMDB
	proxy, err := networkproxy.Resolve(settings.ProxyHost, os.Getenv)
	if err != nil {
		proxy = networkproxy.Config{HTTP: "invalid", HTTPS: "invalid"}
	}
	a.catMu.Lock()
	defer a.catMu.Unlock()
	if a.catClient == nil || a.catCreds != c || a.catProxy != proxy {
		if a.catClient != nil {
			a.catClient.CloseIdleConnections()
		}
		a.catClient = catalog.NewWithProxy(catalog.Credentials{APIKey: c.APIKey, AccessToken: c.AccessToken}, proxy)
		a.catCreds = c
		a.catProxy = proxy
	}
	return a.catClient
}

// replaceSiteTableTx populates MoviePilot's site table from the settings
// payload. Sites stay authored in the encrypted config until the read path is
// switched, but the table is the canonical relational projection and keeps the
// MoviePilot columns and indexes authoritative for lookups.
func replaceSiteTableTx(ctx context.Context, tx *sql.Tx, sites []SiteConfig) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM site`); err != nil {
		return err
	}
	table := recordTableForKind("site")
	at := now()
	for _, site := range sites {
		raw, err := json.Marshal(site)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, recordInsertSQL("site", table), site.ID, raw, at); err != nil {
			return err
		}
	}
	return nil
}

// ensureSiteTable backfills the site table once for databases that predate the
// split and for a fresh import of an existing config.
func (a *App) ensureSiteTable(ctx context.Context) error {
	var rows int
	if err := a.Store.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM site`).Scan(&rows); err != nil {
		return err
	}
	if rows > 0 || len(a.config.Sites) == 0 {
		return nil
	}
	tx, err := a.Store.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = replaceSiteTableTx(ctx, tx, a.config.Sites); err != nil {
		return err
	}
	return tx.Commit()
}

// ensureUserTable backfills MoviePilot's user row from the single administrator
// for installs created before the split.
func ensureUserTable(ctx context.Context, db *sql.DB) error {
	var rows int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM "user"`).Scan(&rows); err != nil {
		return err
	}
	if rows > 0 {
		return nil
	}
	var name string
	var hash []byte
	if err := db.QueryRowContext(ctx, `SELECT username,password_hash FROM admin WHERE id=1`).Scan(&name, &hash); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	return syncAdminUser(ctx, db, name, hash)
}
