# 逐功能 ponytail 审计 · 第 4 轮（2026-12-21）

## 范围与基线

- 基线：`02ee4e3e`（round 3）；未推送、未部署、未访问生产/真实凭据。
- 本轮重点：把此前缺夹具未跑的集成测试真正跑起来并修发现的问题；补 FR-11 自动整理/目录监控、FR-15 下载纠错/搜索快照、前端死代码与弹窗键盘可访问性。
- 细目：`work/feature-audit/{backend,core,plugin,frontend,lead}-round4.md`；功能状态：`work/feature-audit/MAP.md`。

## 本轮修复（7 项）

### 1. `/api/settings` 暴露 write-only 的 GitHub Token（lead，P1 安全）
- 构建 owned fixtures 后运行此前被跳过的 `TestOriginalGitHubSettingsActualHTTPEncryptedPreservedAndSecretEvents`，真实失败：`ordinary settings query exposed saved credentials`。
- `/api/plugins/markets` 已只回 `_set`，但 `publicSettingsContext` 仍序列化完整 `Settings` map，含 `github_token`/`repo_github_token` 原文；前端只在插件网络设置页使用 `_set`，`Settings.vue` 不消费这两个字段，`preserveSecrets` 在设置 PUT 时已保留旧值。
- 修复：`publicSettingsContext` 写入 `secret_state` 后删除 `github_token`/`repo_github_token`；设置 PUT 保留/清除逻辑与 `/api/plugins/markets` 行为不变。
- 测试：扩展 `TestPluginMarketSettingsReadKeepsGitHubTokensWriteOnly` 验证 `/api/settings` 无哨兵 Token 且 `secret_state` 两布尔为 true；真实集成 `TestOriginalGitHubSettingsActualHTTPEncryptedPreservedAndSecretEvents` 修复前 FAIL、修复后 PASS（含 `-race`）。

### 2. 已安装 Go 插件的系统版本/平台受限更新卡片被丢弃（plugin，P1/P2，真实 fixture 发现）
- `TestOriginalSystemVersionMarketAndInstallationKeepActualWorker` 报 `system-version market declaration missing`。
- `originalMarketCards` 要求 `HasUpdate` 必须 `UnavailableReason == ""`；已安装 v1 插件遇到 v2 Go 发布因系统版本不兼容被标记 unavailable 时 `HasUpdate=false`，再被 `!card.Installed || card.HasUpdate` 过滤，卡片消失，看不到阻塞更新与原因。
- 修复：真实 Go 仓库声明（`SystemVersionCompatible != nil`）即使 unavailable 也按版本比较保留 `HasUpdate`；卡片保持 installed/available=false/update_blocked_reason/兼容性说明；上游 Python 元数据（null）仍仅查看、不显示更新徽标。
- 测试：新增 `TestOriginalMarketCardsRetainBlockedGoUpdateButNotPythonMetadata`；系统版本集成测试修复前失败、修复后 PASS（含 `-race`）；既有更新徽标测试通过。

### 3. 目录事件模式下非归属规则覆盖已有观测（backend，P1，FR-11）
- 事件模式仅在配置了下载器时加载 `allObserved`；若事件落在已不归当前规则所有的文件（如更靠前规则接管），非归属分支看不到已有 `directory_file` 行，直接写 `baseline`，覆盖原有 `error/needs_review/queued/imported` 及 `PlanID/JobID/Reason`；周期全扫则保留非 pending 行，两者不一致。
- 修复：`!seen` 时按 `directoryFileID(rule.ID, file.Path)` 读取已有行；仅不存在或旧状态为 `directoryInspectionPending` 才写 baseline，其余保持。
- 测试：`TestDirectoryEventNonOwnerPreservesExistingObservation`（无下载器、重叠 movie/tv 规则；修复前 error 被覆盖为 baseline，修复后保留 error/plan/job）。

### 4. 下载纠错确认直接取消旧任务后未同步内存 job 索引（core，P2，FR-09/10/11/15）
- `confirmDownloadReview` 直接 `UPDATE jobs SET state='cancelled'` 取消旧 subscription（及 import）任务；import lane 由旧 prune 自愈，subscription/general 需下一次 claim 失败才移除，多一次唤醒/SQL。
- 修复：两处取消改为 `UPDATE ... RETURNING id`（新增 `cancelJobsReturningIDs`），事务 commit 后仅对实际取消的 ID 调 `indexRemove`；rollback 不动索引。
- 测试：扩展 `TestDownloadIdentityCorrectionRequiresConfirmationAndPausesOriginalSubscription`：入队 subscription job→确认（SQL cancelled、index 清理、重复确认幂等）→索引保持干净；`-race` 通过。

### 5. `searchSites` 对 FilterParams 重复快照（core，P2，FR-05/06）
- `search()` 已在入口 snapshot `Policy.FilterParams`，`searchSites` 再次 marshal/unmarshal 同一过滤参数；`searchSites` 仅由 `search()` 调用。
- 修复：移除第二次 snapshot，直接以 `additionalFilter{params: in.Policy.FilterParams}` 复用隔离副本；调用方并发修改原参数的测试仍通过。风险记录：未来直接调用 `searchSites` 必须先 snapshot。

### 6. 死过滤字段清理（frontend，P2）：`ResourceFilters.seeders`/`state`
- 全仓确认这两个字段只在 `features/resources.ts` 定义/分支和旧测试中出现；`ResourceFilterBar` 无对应控件，调用方始终留空；排序项 `seeders` 属有效功能保留。
- 删除类型字段、`emptyResourceFilters`、过滤分支及不再使用的 `filterResources` 第 5 参数（downloads）；更新 `Resources.vue`/`KeywordResources.vue`/`resources.test.mjs`。无 UI/行为变化。

### 7. 自定义弹窗键盘/焦点收尾（frontend，P2）
- 新增 `features/modal-focus.ts`：在弹窗挂载时记录当前焦点、聚焦容器（`tabindex=-1`）、document 级 Esc 关闭（尊重 `defaultPrevented` 与 close busy guard）、Tab/Shift+Tab 边界回绕与外部焦点拉回、卸载时恢复原焦点、跳过 disabled/hidden/aria-hidden/inert 控件。
- 接入 `SiteImportDialog`（替换原局部 `@keydown.esc.stop`，保留导入/读取中不关闭语义）与 `CookieCloudSyncDialog`（补 Esc，close 时停轮询/清理语义不变）；其他自定义弹窗/ Vuetify 弹窗未改。
- 测试：新增 `modal-focus.test.mjs` 4 个用例（Tab 回绕/过滤/Esc/defaultPrevented/真实组件接入），既有 CookieCloud/站点/import 测试更新依赖后通过。

## Owned fixtures 集成验证（lead + plugin）

本轮在 `work/feature-audit/fixtures/` 构建（用后已删除，不入 Git）：`owned-standard-v1`、`owned-standard-v2`、`owned-standard-dashboard-multi`、`owned-standard-dashboard-none`、`owned-event`；使用既有 `work/history-mp-alignment-20261115/workers/*`。

实际执行并通过的代表性此前被跳过测试：

- `TestOriginalLocalRepositoryActualInstallWatchCloneAndFailure`、`TestOriginalLocalRepositoryClosedAdmissionDoesNotReload`（此前 3 轮均因缺 `OWNED_STANDARD_FIXTURE_BINARY`/`_V2` 排除，本轮真实 PASS）。
- `TestOriginalDashboardMetadata*`、`TestOriginalGitHub*`（含修复后的 Settings 凭据事件）、`TestOriginalSystemVersionMarketAndInstallationKeepActualWorker`、`TestOriginalMarketParity*`/`Network*`/`Standard*` 等（plugin 组执行；仅系统版本用例修复前失败）。
- Metadata/Browser/Scrape/Catalog：运行 `TestOriginalMetadata*`/`Browser*`/`Scrape*`/`Catalog*`；仅缺额外专用夹具的用例失败；`TestOriginalMetadataScrapeActualSDKWritesUnregisteredSidecars` 补 `OWNED_INPUT_FIXTURE_BINARY` + `OWNED_DOWNLOADER_CONTROL_FIXTURE_BINARY` 后 PASS；`TestOriginalMetadataNFOActualSDKFixedSource`、`TestOriginalMetadataStorageActualSDKFixedSource` 等 PASS。
- 仍缺夹具未计为通过：`OWNED_MODULE_FIXTURE_BINARY`（3 个 catalog clone/update/watcher 测试）、`OWNED_CATALOG_EVENT_OVERRIDE_BINARY`、`OWNED_LEGACY_ID_FIXTURE_BINARY`、`OWNED_FRONTEND_PROCESS_FIXTURE_BINARY`、命令/通知专用 workers；这些为夹具缺失断言，不是产品失败。

## 其他审计记录

- **FR-11 自动整理/目录监控**：watch refresh/inotify/事件合批/周期 poll、startup reconcile、health/priority、下载器缓存/映射、auto disc、规则管理、overwrite/queue/auto-copy 走查；修复事件非归属覆盖。P2 记录：`preparePhysicalDirectory` 自动把 SourcePath 追加到 AllowedRoots 且删除规则后保留（策略确认）、pending_count 可能重复计数、停用下载器在途检查的 path 列回退、`directoryDownloadTaskState` 聚合字段、事件丢弃依赖 sweep、`IN_DELETE` 未订阅。
- **FR-09/15**：`download_review` 取消索引显式同步完成；legacy `downloadList` 双分页不改（旧 API 形状）；未确认纠错 review 保留策略沿用 round3。
- **FR-19**：fixture 集成只发现系统版本更新卡片缺陷并修复；元数据图片 URL SSRF、storage best-effort 错误可见性等仍为 P2（需源码/产品确认）。
- **前端**：死过滤字段与两个弹窗焦点收尾；其余自定义弹窗焦点、Operations/插件日志窗口化只记录。

## 验证

- `go test ./... -count=1` 退出码 0；`go vet ./...` 退出码 0。
- 夹具驱动 `internal/app` 定向组合回归（宽集合，含本轮与历轮新用例、standard/event/dashboard fixtures、两个 local repo 集成用例；仅排除既有基线失败 `TestImportMoveDirectoryHistoryDeletesOnlyFrozenEmptySource`）：**退出码 0**（164.5 秒）。
- `-race`：round4 新用例与关键集成（目录事件、download review、FilterParams、插件市场/GitHub/系统版本、local repo 安装/关闭准入）27.2 秒通过；后端 90 目录测试、core/plugin 各自 race 通过。
- 前端 `npm test` **722 通过 / 0 失败**（+4），`npm run check`、`npm run build` 通过；入口 `index-vGArm_yj.js` 337.63 kB / gzip 113.63 kB；`web/dist` 已重建。
- Linux arm64 `modernconly` 交叉编译通过，产物已清理；临时 fixture 二进制与 tmp 目录已清理。
- 未执行：完整 `internal/app` 全量套件（仍需更多专用 owned fixtures）、真实 NAS/fnOS/下载器/站点/浏览器联调、生产 profile；已知基线失败未计为通过。

## 下一轮候选

1. 继续构建/运行剩余 `OWNED_*` 专用 fixtures（module v1/v2、catalog event、legacy id、frontend process、command/notice），把插件全部 ActualSDK 冷路径跑通并修真实失败。
2. FR-13 fnOS 成功路径仍使用网络前 asset 快照，可能覆盖并发 `checkAsset`/其他 FNOS 更新；需版本化或合并写。
3. 真实浏览器/端到端 QA（登录、资源搜索、订阅、下载、整理、站点/插件页面），以及剩余 11 个自定义弹窗的焦点陷阱统一接入。
4. FR-19 元数据图片 URL 的 SSRF 边界（需 MoviePilot/产品确认）、插件配置 GET 自身密钥 write-only 改造。
5. `preparePhysicalDirectory` 自动 AllowedRoots 策略、download_review 未确认记录保留生命周期、插件日志/Operations 大列表窗口化等产品/设计决策。

## ponytail 说明

- 本轮 7 项均为真实缺陷/死代码/可访问性小改，其中 2 项来自此前无法执行的真实集成测试；没有为了凑改动重构。
- 风险：`/api/settings` 不再返回 GitHub Token，依赖该字段的非前端客户端需改用 `secret_state`/专用设置接口；插件市场阻塞更新卡片的 `HasUpdate` 语义扩展需后续界面验收；弹窗焦点 helper 尚未在真实浏览器验证，且仅接入 2 个自定义弹窗；fixtures 部分路径仍缺专用制品未验证。
