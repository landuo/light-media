# 逐功能 ponytail 审计 · 第 2 轮（2026-12-21）

## 目标与基线

- 目标：继续 ponytail 逐功能审计，不重复前五轮性能修复；按用户可见功能从 UI/API → 服务 → 存储/外部服务 → 测试逐段走查，找不合理设计/重复/错误归类/状态泄漏/边界/安全问题。
- 基线：`2ff82f40`（第 1 轮 feature audit 提交）；本轮改动未推送、未部署、未访问生产/真实凭据。
- 分工与状态：`work/feature-audit/MAP.md`；各组细目 `work/feature-audit/{backend,core,plugin,frontend,lead}-round2.md`。
- 本轮覆盖：下载/文件管理前端、订阅后端、身份识别/NFO、内置插件与命令/聊天/通知、认证 setup/站点管理余项等。

## 本轮修复（8 项）

### 1. 设置面板读取失败显示成可编辑空态，保存可能清空已有配置（frontend，P1）
- `DownloaderManager.vue`：`/downloaders/manage` 失败只 toast，默认空数据被显示为“尚未添加下载器”，保存会 PUT `downloaders: []` 清空配置。新增 `loading/loaded/loadError`，失败显示 `role=alert` 错误条 + 重试，加载成功前禁用并 guard 保存/添加，只有成功加载后的空列表才显示空态。
- `ProxySettings.vue`：`refreshSettings` 失败后字段为空，保存会清空 `proxy_host/trusted_proxies`。同样加错误/加载守卫，失败重试不破坏现有值。
- `DirectoryManager.vue`：已有 `loadError` 无重试且失败后仍可保存空目录列表；加 `loaded/loadError` 守卫、重试按钮，失败不显示“尚未添加目录”。
- `Settings.vue`：`/settings` 失败导致整页空白、`/settings/logging` 失败导致维护页签无面板；分别增加 `settingsError`/`loggingError` 与重试，日志重试只重读日志策略，不覆盖表单草稿。
- 测试 +5：`downloader-management.test.mjs`、新 `proxy-settings.test.mjs`、新 `directory-manager-load.test.mjs`、`settings-app-domain.test.mjs` +2。

### 2. SiteManager 初始读取失败显示“暂无站点”且无重试（frontend，P1/P2）
- `SiteManager.vue`：`/sites/manage` 失败沿用 zeros 空态并误报“暂无站点”；新增独立 `loadError`（保留通用操作 `error`），显示“读取站点失败”+ 重试，`loadError` 时不显示空态；刷新/测试后的 `load()` 仍会清空错误。
- 测试 +1：`site-management.test.mjs` 首次失败不显示“暂无站点”，重试恢复。

### 3. 库扫描丢弃 release-notes NFO 后的 `movie.nfo` 回退（backend，P1）
- `asset_scan.go` 只在 `os.IsNotExist` 时回退 `movie.nfo`，而 `import_nfo.go` 预览路径把 `errNFOReleaseNotes` 也视为非身份证据；同一媒体（同名纯文本压制说明 NFO + 有效 `movie.nfo`）预览可识别、库扫描却记为 `LIBRARY_NFO_INVALID`。
- 对齐条件为 `os.IsNotExist(e) || errors.Is(e, errNFOReleaseNotes)`；新增 `TestLibraryScanFallsBackToMovieNFOAfterReleaseNotes`（修复前 `sql: no rows`，修复后识别为 movie 外部资产）。

### 4. 源修复路径吞掉 reservation 查询错误（backend，P2）
- `import_repair.go` `releaseFinishedReservations` 查询失败直接 `(0, nil)` 且不检查 `rows.Err()`，`/api/import/repair` 会在 DB/context 错误时报告 `source_repaired` 成功。
- 改为原样返回查询/遍历错误；新增 `TestReleaseFinishedReservationsReportsQueryError`（取消 context 触发，修复前返回 nil，修复后返回错误）。

### 5. 订阅检查 jitter 覆盖用户配置的检查间隔（core，P1）
- `schedule_runtime.go` 的 `nextScheduleCheck` 先按 `ActiveMinutes/FallbackMinutes` 计算，再用 `subscriptionCheckJitter`（07:00–23:00 随机 20–40 分钟，窗口外强制等到 07:00）覆盖；用户可见的 `Schedule.vue` 间隔配置失效，也破坏自定义/元数据/固定计划。
- 原 MoviePilot 20–40 分钟 cadence 是调度器级全局 `subscribe_refresh` job，不是每条订阅的 `next_check`；删除逐订阅覆盖、helper 与 `math/rand`，恢复 `ActiveMinutes/FallbackMinutes` 与已知播出窗口优先语义。
- 修复前失败：`TestScheduleOldMissingEpisodesCheckedBeforeFriday`（10:31 vs 10:00+24h）、`TestMetadataDateOnlyAndManualFixedModes`、`TestNewSubscriptionFirstCheckUsesNormalCadence`、`TestNewSubscriptionFirstCheckUsesKnownMetadataWindowAndExceptions`；修复后通过。
- **需注意的行为变化**：若仍要 MoviePilot 全局随机刷新 parity，应放到调度器全局 job 层，不能覆盖逐订阅显式间隔；本轮未新增全局随机刷新。

### 6. 过期完成准备仍在内存 job 索引中阻塞替代任务（core，P1）
- `subscription_completion_ordinary.go` 取消旧 revision 的 `subscription_completion_prepare` 后计数当前 revision，但 `enqueueTx` 的 `subjectBusy` 仍可能看到内存索引中的已取消旧任务，返回 `JOB_EXISTS`，替代准备无法入队。
- 修复：在事务内完成 UPDATE+COUNT 后，以 `enqueueAcceptedTxMode(..., nil, true)` 入队，仅跳过陈旧的 `subjectBusy` 守卫；事务串行化 + 当前 revision 计数仍防重复。
- 原先记录的既有失败 `TestOrdinaryCompletionNewRevisionRevokesOnlyObsoletePreparation` 现通过，包括同事务重复入队幂等与旧任务取消/generation 断言。

### 7. `/api/auth/setup` 的 admin 与 MoviePilot user 投影非原子写入（lead，P2）
- 两表分两次 Exec：user 写入失败会返回 setup 失败但留下 admin 行，重试得到 `ALREADY_CONFIGURED`（需重启 `ensureUserTable` 回填）。`bootstrapAdmin` 同样。
- 改为同一事务内写 `admin` 与 `user`（`syncAdminUser` 接受现有 `execer` 接口），任一步失败 rollback；`ALREADY_CONFIGURED` 映射、`ensureUserTable` 回填保持不变。
- 测试：`TestAuthSetupRollsBackAdminWhenUserProjectionFails`：user 表失败触发器 → setup 500 → `admin` 行数为 0（修复前 1）→ 移除触发器重试 → 200 且两表各 1 行。

### 8. MediaServerRefresh 无效延迟/取消等待泄漏待刷新批次（plugin，P2）
- `builtinplugins/plugins/mediaserverrefresh/refresh.go` `debounce` 先把 item 加入 pending 再验证 delay，非法 delay 报错但 pending 持续增长，后续合法事件会 flush 旧批次；取消等待的 context 也保留 pending/deadline。
- 修复：先校验 delay 再改 pending/deadline；`ctx.Done()` 时清空 pending/deadline/inDelay。正常合批/延迟刷新不变。
- 新 `refresh_test.go`：`TestDebounceInvalidDelayDoesNotRetainItem`（修复前 `pending=1`）、`TestDebounceCanceledWaitDropsPendingBatch`；`-race` 通过。

## 逐功能审计结论（本轮）

| 功能 | 本轮覆盖 |
|---|---|
| FR-07/08 订阅后端 | 调度/间隔/时区/例外/集号、缺集/在途/排除/入库/缺失、运行时/调度、普通完成/质量/续作、搜索回退、统计/历史/文件、日历；修复 F3/F4。质量升级/采集批次真实 SDK 冷路径因缺 `OWNED_*` 夹具未计为通过，需夹具轮。 |
| FR-10 身份识别与纠错 | download review/confirm、episode group/scope、集号推荐、recognition 词/设置、import repair/preflight、NFO 证据；修复 repair 错误吞掉。 |
| FR-12 NFO/刮削 | `runScrape`→NFO/图片/`writeAssetMetadata`→`publishImport`/`managed_file`、库扫描 NFO、provider scrape；修复 release-notes NFO 回退。 |
| FR-18 日历/追更 | 日历范围/预测/状态优先级、自定义 occurrence、时区；修复 jitter 对窗口/间隔的覆盖。 |
| FR-19 内置插件/命令/聊天/通知 | MediaServerRefresh 修复；SystemProcess、SubscribeGroup、Chat no-session 退出/关闭、Notice v2、命令注册走查，确认与 oracle/源码一致，不改；插件自身配置凭据/卸载部分失败等 P2 记录。 |
| FR-04 站点管理余项 | 导入/导出/双向格式/凭据、CookieCloud 同步/根端点、账号/统计/历史缓存走查；未发现新高置信缺陷；P2 记录 `managedSiteAccountTx` 畸形时间被忽略、导出未额外审计等。 |
| FR-09/11/14 前端管理页 | DownloaderManager/ProxySettings/DirectoryManager/Settings/SiteManager 修复；DownloaderTasks/TransferHistory/AddDownload/FileManager/Reorganize/RuleManager/Policy/Mapping/Site 弹窗/Plugins 等走查无新修复；低风险项记录。 |
| FR-16/17/21 | setup 原子性修复；日志流/查询/导出边界复查；全局暂停三态走查；管理页错误态修复；未做崩溃注入/慢客户端压力。 |

## 验证

- `go test ./... -count=1`：退出码 0；`go vet ./...`：退出码 0。
- 夹具驱动 `internal/app` 定向组合回归：纳入本轮新增/相关用例（订阅/调度/日历、auth setup、NFO 扫描、repair、插件市场、日志、下载、整理、订阅完成等），排除 3 个既有环境/基线用例（`TestOriginalLocalRepositoryActualInstallWatchCloneAndFailure`、`TestOriginalLocalRepositoryClosedAdmissionDoesNotReload`、`TestImportMoveDirectoryHistoryDeletesOnlyFrozenEmptySource`）后**退出码 0**（124.8 秒）。
- `-race`：新 app 用例（auth 原子性、NFO 回退、repair 错误、schedule/完成准备）24.9 秒通过；`mediaserverrefresh` 1.4 秒通过；`internal/catalog` AniList、`internal/notice` 等前轮用例保持通过。
- 前端：`npm test` **713 通过 / 0 失败**（+6）；`npm run check` 退出 0；`npm run build` 退出 0，入口 `index-iyxyzXvp.js` 337.63 kB / gzip 113.63 kB；`web/dist` 已重建；Prettier 通过。
- Linux arm64 `modernconly` 交叉编译通过，产物已清理。
- 未执行：完整 `internal/app` 全量夹具套件、`subscription_quality` 真 SDK 冷路径、真实浏览器逐页 QA、生产 profile。已知剩余基线失败（`TestImportMoveDirectoryHistoryDeletesOnlyFrozenEmptySource`、两个需额外夹具的本地仓库用例及此前记录的站点消息用例）未计为通过；`TestOrdinaryCompletionNewRevisionRevokesOnlyObsoletePreparation` 本轮已修复并通过。

## 下一轮候选

1. **FR-13 飞牛适配、FR-14 既有库导入后端、FR-20 移除/缺失/补获取**仍未完整审计。
2. **FR-15/FR-09/FR-11 余项**：`download_preview` 过期记录无清理（真实无界存储，需保留契约）；download_review 取消索引同步；平铺 TV 根目录刮削边界；NFO 查找规则重复。
3. **FR-19 内置插件**：其余插件/聊天/命令深路径；插件自身配置凭据是否全面 write-only（跨插件+前端设计）；fixture-backed 质量升级/采集批次测试。
4. **FR-01/02/06**：Explore/Recommend 缓存粒度、`FilterParams` 重复快照、进度候选 O(n) 重建、`SourcePersonCredits` adult 过滤需 oracle；`decorateMedia` 1000-key badge 上限。
5. **FR-04/16/17**：站点观察账户畸形时间防御、导出审计；认证/备份故障注入、日志慢客户端/轮转压力；`downloaderTaskAction` 短 hash 防御。
6. 前端第 1 轮记录的低风险项：Catalog 分页加载中禁重、Schedule 预览防重/周几 aria-pressed、人物无作品空态、ExploreDetail 非对象响应。

## ponytail 说明

- 本轮只修 8 个高置信、最小完整、可测试的问题；全局随机刷新 parity、插件配置 write-only 等大改只记录。
- 跳过/未验证：真实外部服务与浏览器联调、真 SDK 夹具冷路径、完整 app 套件、生产运行；风险见各组报告。
