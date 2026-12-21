# 全项目性能审查第二轮（2026-12-21）

## 范围与基线

- 接续 [第一轮报告](performance-audit-20261221.md)，基线提交 `32f6b40e`；仍按单管理员 NAS、SQLite、常驻后台轮询的负载判断。
- 热点线索：0.58.167 生产 300 秒 profile（`.worktrees/feat-cpu-cpu-memory-audit-0/work/deploy-cpu-opt-20261220/cpu-after-300s.pb.gz`，15.00 秒样本）。第一轮已修项目不重复计算，本轮只看剩余函数。
- 本轮只改本地工作树：未推送、未部署、不访问生产/NAS、不使用真实凭据。基准为 M1 Pro 本机合成数据；原始数据、测试日志和脚本输出保存在 `work/perf-*-audit/` 与 `work/perf-round2/`。

## 已修复

### 1. 搜索结果缓存按行重新准备 SQL

文件：[search_parallel.go](../internal/app/search_parallel.go)、[cache_search_resources_test.go](../internal/app/cache_search_resources_test.go)。

- 问题：`cacheSearchResources` 对每个资源调用一次 `txPut`，每行重新准备 INSERT；profile 中 `cacheSearchResources` 0.65 秒，其中 `txPut` 0.57 秒、SQLite `prepareV2` 0.56 秒。没有插件字段的结果还会逐行准备并执行一次 `DELETE FROM download_context`。
- 修改：每个搜索页只准备一次资源 INSERT；非插件结果的过期上下文收集后通过一次 `json_each` 删除。保留缓存载荷、updated_at、插件私有上下文保存、原生结果覆盖旧插件上下文的顺序。
- 证据（`BenchmarkCacheSearchResources`，256 条资源）：`19.30 ms/op、1.03 MB、16,446 allocs` → `5.84 ms/op、609 KB、9,811 allocs`（约 3.3 倍，分配字节/次数均减少约 41%）。
- 测试：新增 `TestCacheSearchResourcesWritesEveryPublicRow`，并保留原有插件搜索上下文加密/覆盖测试。

### 2. `browserScrape` 全表加载媒体库

文件：[file_manager.go](../internal/app/file_manager.go)、[browser_scrape_test.go](../internal/app/browser_scrape_test.go)。

- 问题：`SELECT payload FROM library_asset WHERE 1=1` 载入并解码所有已登记资产，再在 Go 中按所选路径过滤；`asset_path` 索引已经存在。
- 修改：每个所选路径走索引子树查询（`path=? OR (path>=? AND path<?)`，根 `/` 使用 `path>='/' AND path<'0'`），仍做 `within`、`removed` 过滤、重叠选择去重、1–100 路径/200 结果上限和既有刮削任务复用。
- 证据（`BenchmarkBrowserScrapeSelectedSubtree`，2000 个资产、选择 1 个子树）：`16.2 ms/op、5.64 MB、30,185 allocs` → `71 µs/op、17.7 KB、178 allocs`（约 228 倍）。
- 测试：新增 4 个用例，覆盖子树/嵌套/移除/兄弟前缀/库外、选择外损坏行不读取、重叠去重、既有任务复用、缺失与超限、根 `/`。查询计划确认走 `asset_path`。非规范路径仍由 `sourceAllowed` 的 `importPath` 拒绝，未跳过校验。

### 3. ScrapeFileClean Linux 观察器空闲时每 10ms 轮询

文件：[observer_linux.go](../builtinplugins/plugins/scrapefileclean/observer_linux.go)、[observer_linux_poll_test.go](../builtinplugins/plugins/scrapefileclean/observer_linux_poll_test.go)。

- 问题：非阻塞读取 inotify 后 `time.After(10ms)`，每个监听目录空闲时约 100 次唤醒/秒；profile 中 `nativeWatcher.run` 1.10 秒 / 7.33%。
- 修改：阻塞在 `unix.Poll` 上，监听 inotify fd 与自唤醒管道；超时只设为最早待处理重命名 cookie 的剩余时间（500ms 窗口，无待处理时为 -1）。`context.AfterFunc` 在 Close/父取消时写管道唤醒，退出前等待回调完成再关闭 fd。事件解析、`known` 维护、移动配对、目录移动、根丢失/溢出失败时机及过期语义不变。
- 测试：新增 Linux 专用测试覆盖超时计算、空闲 Close、移出文件仍按 500ms 过期。本机是 darwin，只做 `GOOS=linux go vet` 与 `go test -c`；未在 Linux 实机执行，需后续在 Linux 容器/机器运行确认（此项不算实机验证）。

### 4. 识别 Matcher 为每个标题重新解析规则语法和替换模板

文件：[matcher.go](../internal/media/words/matcher.go)、[prepare_rules_test.go](../internal/media/words/prepare_rules_test.go)。

- 问题：规则列表对一个 Matcher 不可变，但每次 `Prepare` 都用四次 `strings.Contains`、`Split` 和 `combined.FindSubmatch` 判断规则类型；每次正则替换又重解析替换模板（`\1`、`\g<name>`、转义）。
- 修改：`New` 一次把规则解析成 `wordRule` 描述符（skip/replace/offset/complex/malformed），保留顺序、失败计数、截止时间位置和 `Applied` 索引；替换模板使用有界 1024 条缓存（键为 pattern + template，出错结果也缓存）。
- 证据（`BenchmarkPrepareUniqueReleaseTitles`，4096 个唯一标题绕过标题 memo）：`73.9 µs、49.3 KB、677 allocs` → `约 63.3 µs、45.3 KB、573 allocs`（约 14% 更快、15% 更少分配）；标题 memo 命中路径维持约 54 ns / 1 alloc。
- 测试：覆盖畸形 complex/offset 规则、注释/空规则、偏移结果、应用索引、memo 重放、非法组引用及并发替换。

### 5. `NormalizeTitle` 每字符扫描 13 组重音表

文件：[title.go](../internal/media/title.go)、[title_test.go](../internal/media/title_test.go)。

- 修改：重音映射建成包级查找表；ASCII 字母/数字走字节分支；只有首个实际变化字符出现后才分配 Builder，全小写 ASCII 直接返回原字符串。非 ASCII 仍走 `unicode.ToLower`，非字母数字仍删除，非法 UTF-8 仍丢弃。
- 证据（`BenchmarkNormalizeTitleMixed`，5 个标题）：`5,443 ns、104 B、4 allocs` → `588 ns、96 B、4 allocs`（约 9.3 倍）。
- 测试：`TestNormalizeTitleMatchesReference` 以原 `strings.Map` 实现为 oracle，覆盖重音拉丁、全角、中日韩、数字、符号、非法 UTF-8、组合字符和大小写。

### 6. 决策标题身份对每个标题分别扫描三组标记正则

文件：[decision.go](../internal/decision/decision.go)、[decision_test.go](../internal/decision/decision_test.go)。

- 问题：`markerCut` 分别运行 `epMarker`、`seasonPack`、`qualityMarker` 再取最小起点。
- 修改：预编译一个最左优先的并集 `titleMarkers`，只读取最左起点；单独的正则仍保留给需要匹配身份的调用点。
- 证据（`BenchmarkEvaluateAliasTitleBatch`，6 条 `斗罗大陆Ⅱ绝世唐门 / Soul Land` 标题）：`183.9 µs → 115.5 µs（仅 NormalizeTitle）→ 106.2 µs（再加 titleMarkers）`，总体约 1.73 倍；allocs `242 → 236`，字节 `11.8 KB → 11.4 KB`。无过滤长季基准保持约 19 allocs。
- 测试：`TestTitleMarkerUnionMatchesSeparateScans` 对比旧三正则最小值，覆盖边界输入和全部 17×17 片段组合。

### 7. BrushFlow 稳定检查重写完整记录集

文件：[check.go](../builtinplugins/plugins/brushflowlanduo/check.go)、[site_reads_test.go](../builtinplugins/plugins/brushflowlanduo/site_reads_test.go)。

- 问题：`runCheck` 每次检查都通过 `syncTags` 重写完整 `torrents` 和 `unmanaged` 记录集，即使没有标签增删/恢复；`auto_archive_days` 开启时总是读取并写回完整 `archived`，即使没有到龄记录。profile 中 `Check` 相关 0.91 秒，`Core.put`/SaveData 0.48 秒 / 3.20%。
- 修改：无加入/移除/恢复时早返回；归档先收集到龄哈希，为空时跳过读取与保存。真实变更时的进度、最终记录与通知顺序未变。
- 测试：新增 `TestCheckSkipsUnchangedRecordSetWrites`。修改前在同一测试下失败（`archived:1 statistic:1 torrents:3 unmanaged:1`），修改后只剩进度/最终 `torrents` 两次和 `statistic` 一次写入。

### 8. `cache_entry` 只增不减

文件：[cache_retention.go](../internal/app/cache_retention.go)、[logs_runtime.go](../internal/app/logs_runtime.go)、[records_tables.go](../internal/app/records_tables.go)、[cache_retention_test.go](../internal/app/cache_retention_test.go)。

- 问题：`cache`（最长 TTL 7 天，保留供上游故障时回退）与 `resource` 缓存行从不删除，表随搜索/浏览持续增长；`expires_at` 索引未被写入方维护。
- 修改：新增 `cache_entry_updated(updated_at)` 索引；每小时 `cleanupHistory` 在 2 秒预算内用 30 天保留窗（大于最长 TTL）按 500 行分批删除旧缓存，保留 30 天内的回退和搜索资源提示；清理错误文案补充缓存项。
- 测试：31 天旧 `cache`/`resource` 被删，29 天/新行、10 天前已过期 TTL 的坏上游回退行保留；505 行分批清理完成。原有日志/历史清理测试通过。
- 风险：首次打开旧数据库会一次性建立新索引，超大 `cache_entry` 可能拉长启动；未在生产计时。超过 30 天的旧资源提示会失效（需重新搜索）。

### 9. 站点消息来源去重为每条历史执行一次 SQL 比较

文件：[site_message_collection.go](../internal/app/site_message_collection.go)、[site_message_source_scan_test.go](../internal/app/site_message_source_scan_test.go)。

- 问题：`siteMessageSourceExistsTx` 读取全部可删除历史、逐行解封后，又对每条记录发一次 `CAST(? AS TEXT)=CAST(? AS TEXT)` 查询。
- 修改：同为字符串或同为 int64 时在 Go 中比较；NULL 跳过；混合类型、布尔、浮点仍回退到原 SQL 表达式。仍扫描/解封所有行，保持错误出现顺序和值语义（包括 bool/int、json.Number、overflow）。
- 证据（200 条受保护历史行，查询不存在来源）：`2.45–2.46 ms、1.19 MB、11,625–11,630 allocs（200 SQL）` → `1.47–1.49 ms、1.03 MB、7,618 allocs（0 SQL）`。
- 测试：12 组 SQL 值语义矩阵及现有全局站点消息来源去重/删除测试通过。

### 10. 普通订阅完成检查按集数做 N+1 `asset_slots` 查询

文件：[subscription_completion_ordinary.go](../internal/app/subscription_completion_ordinary.go)。

- 问题：`refreshOrdinaryCompletionScopeResolved` 对每个目标集数发一条 `SELECT COUNT(*) FROM asset_slots ... episode=?`，并对 `confirmed` 做线性包含判断；profile 中该函数约 0.10 秒。
- 修改：`confirmed` 建集合；需要本地库存时只懒加载一次该季的 episode 集合。无本地替代或已有确认集的路径行为不变。
- 测试：`TestOrdinarySubscriptionChecksKnownEpisodesWithLongerManualTotal`、`TestOrdinarySubscriptionCompletionUsesRealAcceptedDownloadWithoutPriority100`、`TestOrdinaryCompletionUsesRealInventoryAndKeepsActiveUntilOriginalFinish`、`TestOrdinaryCompletionCombinesEarlierRevisionActualDownloadWithCurrentSeasonInventory` 通过。

### 11. 前端日志逐帧重渲染、资源卡全量重渲染、隐藏页轮询

文件：[Operations.vue](../web/src/components/Operations.vue)、[live-logs.ts](../web/src/features/live-logs.ts)、[ResourceCard.vue](../web/src/components/ResourceCard.vue)、[ResourceSearchResults.vue](../web/src/components/ResourceSearchResults.vue)、[SiteResourceDialog.vue](../web/src/components/SiteResourceDialog.vue)、[FileManager.vue](../web/src/components/FileManager.vue)、[App.vue](../web/src/App.vue)。

- 日志：原来每帧 SSE 做 `entries.some`（O(n)）、`unshift+slice` 拷贝并整页重渲染，且每行渲染时调用两次 `date()` 和 `logFacts()`。现在 80ms 合并一次突发（与插件日志窗口一致），用 Set 去重并按最新在前合并，保持 2000 上限、无 id 行、顺序和过滤；`loadLogs`/`moreLogs` 在替换或追加前取消旧缓冲，避免旧查询帧漏进新快照；行时间/事实使用按不可变条目缓存的 WeakMap；离屏行使用 `content-visibility: auto` 减少布局绘制，DOM 仍保留供复制/导出/搜索。
- 资源卡：`selected` 从整组 `string[]` 改为每卡布尔值，选中一张不再因共享数组变化让整组卡片重渲染；站点资源弹窗表格也改用 Set 判断。
- 隐藏页：文件管理刮削进度在隐藏时停止轮询，可见后下一 tick 恢复；App 启动 `/ready` 1.5 秒探测在隐藏时取消定时器，可见且未就绪时立即检查。
- 测试：新增 [live-logs.test.mjs](../web/tests/live-logs.test.mjs)、[resource-selection.test.mjs](../web/tests/resource-selection.test.mjs)，并扩展日志/资源选择/文件树/启动测试；`npm test` **682 通过 / 0 失败**。
- 风险：`content-visibility` 是渐进增强，旧浏览器照常布局；2000 行初始滚动条高度可能先使用 58px 估算值，建议在低端设备真实浏览器再检查一次。80ms 窗口在查询切换时可能丢弃一个正在缓冲的帧，下一帧及历史查询不受影响。

## 验证

- `go test ./... -count=1`（无 `OWNED_*` 时 `internal/app` 按既有 TestMain 跳过）：退出码 0，其余包全部通过。
- 夹具驱动的 `internal/app` 定向回归：**99 个用例通过**（57.4 秒），覆盖第一轮目录/导入/订阅等待/守卫与第二轮全部后端/插件用例。
- `-race`：新增/修改的 app 用例（browser scrape、cache retention、cacheSearchResources、站点消息来源、普通订阅完成、等待、目录快照）通过；`internal/media/...`、`internal/decision`、`brushflowlanduo/...` 通过。
- `go vet ./...`：无输出。
- 前端：`npm test` 682 pass / 0 fail；`npm run check` 退出码 0；`npm run build` 退出码 0（入口 `337.63 kB` / gzip `113.63 kB`）；`web/dist` 为当前源码重建，已跟踪。
- `CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -tags modernconly -trimpath ./cmd/server` 通过；Linux 观察器 `GOOS=linux GOARCH=amd64 go vet` 与 `go test -c` 通过（二进制已清理）。
- 未运行完整 `internal/app` 全量夹具套件（存在与本轮无关的既有失败）；未在真实 Linux 执行新观察器测试；未做真实浏览器滚动/选择性能采样；未重新部署或采集生产 profile。

## 尚未处理 / 下一轮候选

1. 站点 HTML 解析 `sites.parseHTML`（profile 1.13 秒，主要 `x/net/html.Parse`）与 Transmission `trFiles`/`trRPC` 的 JSON 双重解析（0.49 秒）属于标准库解析主导，尚无小改动方案。
2. `decision.aliasBase`（别名上的 season 标记正则，profile 0.11 秒）与 `releaseTagText` 正则扫描；需要设计按 Media 的别名/基础标题缓存及失效键。
3. `cacheSearchResources` 的每行触发器写入与 `cache_entry` 新索引在超大旧库上的首次启动耗时，需要在真实库计时；`siteMessageSourceExistsTx` 仍需全量解封扫描，若要跳过旧历史需要新的索引/摘要设计（涉及加密边界，不能直接存明文来源）。
4. 前端残余：CookieCloud 同步弹窗 1.2 秒轮询、下载确认弹窗 250ms 接受轮询、实时日志 SSE 连接在隐藏页保持；日志页为 `content-visibility` 而非完整虚拟列表，需真实浏览器测量。
5. Linux inotify 两条新实现（RemoveLink 与 ScrapeFileClean）仍只在 darwin 交叉编译/vet，尚未在 Linux 运行测试。
