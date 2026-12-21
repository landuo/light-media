# 逐功能 ponytail 审计 · 第 1 轮（2026-12-21）

## 目标与方法

- 目标：用 ponytail 原则逐功能审计代码并继续优化，不再只按性能 profile 找热点；本轮从用户入口 → 前端状态/API → App 服务 → SQLite/文件/外部服务 → 测试逐段走查，优先找不合理/重复/过度设计/死代码、错误与空态失真、安全/状态一致性、并发/边界问题和慢路径。
- 基线：`main` = `97c26c94`（前五轮性能优化已提交）；本轮改动未推送、未部署、未访问生产/真实凭据。
- 分工与逐功能覆盖矩阵：`work/feature-audit/MAP.md`（FR-01…FR-21；本轮把 13 项推进到“部分”，其余待下一轮）。
- 各组详细记录：`work/feature-audit/{backend,core,plugin,frontend,lead}-round1.md`（工作目录 Git 忽略）。

## 本轮修复（10 项 + 1 个死文件清理）

### 安全 / 状态一致性

1. **实时日志流登出/会话过期后仍继续输出**（lead，`internal/app/logs_http.go`）
   - 路由层只在建立 SSE 时认证一次；之后循环不再复核会话。登出只删 `sessions` 行并清 cookie，不关闭已建立连接；与 `/system/message` 每 tick 复核不一致。
   - `streamLogs` 每轮外层循环调用 `authenticated(r)`，失败即关闭；恢复/游标/心跳/流读取语义不变。
   - 测试：`TestLoggingStreamClosesWhenSessionRevoked`；既有 gap/resume 与插件日志投影直接调用测试改为携带真实 fixture 会话。

2. **`GET /api/plugins/markets` 返回已保存 GitHub Token 原文**（plugin，`plugin_original_markets.go`）
   - GET 响应直接带 `github_token` / `repo_github_token`；前端只需 `_set` 布尔与空值占位。
   - 改为只返回 `github_token_set` / `repo_github_token_set`，PUT 写入/空白保留/清除逻辑不变。
   - 新增 `TestPluginMarketSettingsReadKeepsGitHubTokensWriteOnly`（PUT 哨兵 → GET 不含 Token → 空白保留 → clear 清除）；预修复测试已确认暴露。

3. **失败的站点/优先级/下载器保存污染共享 Settings 缓存**（lead，`internal/app/site_manage.go`）
   - 生产 `Settings()` 返回共享缓存快照；三处保存路径直接改缓存中的切片元素（站点替换、优先级写入、下载器替换），之后校验/保存失败（无效优先级、取消 context、DB 失败）会留下未发布但已生效的运行时配置，并可能并发读取半更新。
   - 三处修改前 `slices.Clone` 对应切片，成功后才交给 `saveSettings` 原子发布；导入/同步/延迟保存等已有 detach 路径保持。
   - 测试：`TestCachedSettingsUnaffectedByFailedSiteSavePaths`（启用测试缓存，两个站 + 下载器，无效优先级/取消的站点保存/取消的下载器保存后比较完整切片）；修复前首个失败优先级保存即失败。

### 功能错误 / 错误态

4. **Explore `cached_at` 总是当前请求时间**（core，`internal/app/catalog_explore.go`）
   - 丢弃了 `a.cached` 返回的存储时间，缓存命中/陈旧回退都显示“更新于 现在”，与 Recommend 不一致。
   - 保留初始 now 供仅插件结果使用；原生缓存/回退路径使用缓存条目时间。新增 `TestCatalogExploreReportsStoredCacheTimestamp`（种子 `now-30m`，断言返回该时间）。

5. **AniList 翻译刷新持全局缓存锁做 HTTP**（core，`internal/catalog/explore_anilist.go`）
   - `aniListTranslations` 持锁最多 12 秒，所有 AniList 请求在读取代理状态时被阻塞，且等待不感知 context。
   - 改为 `refreshDone` 通道：单刷新者在解锁状态下拉取；等待者按自身 context 等通道，取消时取旧数据集；24h 成功/5m 重试与失败保留旧数据语义保持。
   - 新增 `TestAniListTranslationRefreshDoesNotBlockOtherRequests`（阻塞翻译响应期间第二个请求仍发出 GraphQL，释放后两者拿到中文名）；`-race` catalog 通过。

6. **订阅读取失败显示成“空列表/空弹窗”**（frontend，`Subscriptions.vue` 及三个订阅详情弹窗）
   - 读取失败只弹 toast，页面/弹窗落为空态（如“把下一部想看的作品加入这里”“没有更新安排”“暂无订阅历史”），且无重试入口；类型化订阅页与日历尤其误导。
   - 列表与日历分别记录错误并显示 `role="alert"` 错误条 + 重试，失败时不显示假空态；已有结果/缓存保留，刷新失败不丢旧内容；三个详情弹窗同样显示内联错误 + 重试，不再把失败当空数据。
   - 测试 +5：订阅列表失败/重试、日历失败/重试、历史失败/重试、真实 SFC 文件/季详情弹窗错误态与重试。

7. **资源搜索顶部“重新搜索”绕过站点/季集映射前置校验**（frontend，`Resources.vue`）
   - 设置面板按钮已禁用空站点/映射加载中/映射失败，但右上角刷新只查 `loading`，直接以 `site_ids: []` 请求；后端 `selectedSearchSites` 在空列表时回退默认/全部启用站点，用户清空站点后点刷新反而搜全部，且清空已有结果。TV 映射加载中/失败也会绕过。
   - `search()` 在 abort/清空/请求前校验：无选中站点（区分“有启用站点但未选”与“未启用站点”）、`mappingsLoading`、`mappingsError`；不请求并保留已有输出。
   - 新增 `resources-search-guard.test.mjs` 4 个场景（空站点保留旧结果、无启用站点提示、正常站点带正确 `site_ids`/映射、TV 映射加载中拦截后恢复）。

8. **前端 Explore/Explore 详情错误上报恒被后端拒绝**（lead，`internal/app/logs_http.go`）
   - `frontend-errors.ts` 的页面集合含 `explore`、`explore-detail`，后端白名单缺这两个页面，上报返回 400 被丢弃。
   - 白名单补齐；新增 `TestLoggingFrontendErrorsAcceptExplorePages`（两次 200，日志落两条）。

9. **手动整理准备失败留下幽灵 queued import 索引**（backend，`organize_manual.go` 等）
   - 失败路径先 `enqueueTx` 将 queued import 写入内存索引，再同事务把行改为 failed，提交后未同步；poller 每秒命中 due heap 唤醒 import lane，SQL 永远无 queued 行可领，形成持续无谓唤醒/SQL 扫描。
   - 提交后 `syncIndexFromRow`（`WithoutCancel`）清理；新增 `TestManualOrganizeFailureRemovesFailedImportFromIndex`。

10. **直接取消/改状态路径绕过 import 索引，stale 索引项永不清理**（backend，`import_parallel.go`/`jobs.go`/`job_index.go`/`organize_*`）
    - `cancelOrganizeQueueFile`、`cancelOrganizeFile`、`download_review` 等直接改 SQL 状态而未同步内存索引；import SQL 准入找不到 queued 时不会自动移除索引项，导致永久每秒唤醒/扫描。
    - `claimImportJobAdmission` 返回 blocked 标志（不改准入逻辑）；无结果且非 blocked 时 `pruneStaleImportIndex` 批量核对/清理 due import 项；`cancelOrganizeFile` 与单文件取消提交后直接 `syncIndexFromRow`。
    - 新增 `TestStaleImportIndexEntryPrunedAfterEmptyAdmission`、`TestCancelQueuedOrganizeFileSyncsIndex`；既有历史取消/保留/预留与导入队列测试通过。
11. **清理空壳测试文件**：删除仅含 `package app` 的 `internal/app/plugin_instance_config_read_test.go`（不改变行为）。

## 逐功能审计结论（本轮）

| 功能 | 本轮覆盖与结论 |
|---|---|
| FR-01 影视发现 | 前端 Explore/Recommend/Catalog 首屏、缓存/分页/错误态走查；核心 Explore 缓存时间修复、AniList 锁修复；未发现其他高置信问题。P2：Explore 仅缓存原生回退而 Recommend 缓存合并结果。 |
| FR-02 详情/相关 | 核心详情/相关/演员字段校验、季回退、badge 批量读取走查；无高置信 bug。P2：1000-key badge 上限；plugin 详情文件待续审。 |
| FR-03 演员资料 | 核心 Person/PersonCredits/SourcePersonCredits 走查；无高置信 bug。P2：SourcePersonCredits 未过滤 adult 需 MoviePilot oracle。 |
| FR-04 站点接入/管理 | 搜索/解析侧（M-Team/Nexus/Rousi）无新缺陷；站点保存/优先级/下载器管理发现缓存切片污染并修；导入导出/CookieCloud/账号统计留待下一轮。 |
| FR-05 资源搜索 | 后端搜索流/取消/分页/回退查询/缓存走查无新缺陷；前端顶部刷新绕过站点/映射校验已修。P2：重复 FilterParams 快照、进度候选重建。 |
| FR-06 资源筛选 | decision/torrentfilter/additional-filter/NativePolicy 走查无新 bug。P2：不可达 JSON 错误忽略、空标签仍拼 title+subtitle。 |
| FR-07/08 订阅 | 前端订阅列表/弹窗错误态已修；订阅后端、完成流程、预算/日历后端待下一轮。 |
| FR-09 下载管理 | 下载范围/归属/列表/删除/客户端缓存/轮询走查；未改行为；P2：legacy 分页双查询、短 hash 防御 slice 未改。 |
| FR-11 手动整理/历史 | 提交/队列/取消/历史删除走查；索引同步修复；FR-12 刮削等未展开。 |
| FR-15 任务持久化 | 索引/入队/领取/唤醒/清理走查；ghost/stale import 索引修复。P2：download_review 订阅/通用任务取消后依赖下一次 claim 自愈。 |
| FR-16 基本运维 | 认证/限流/会话/cookie/可信代理/设置保存/备份恢复流程走查；缓存污染修复；备份故障注入与前端管理页待续。P2：setup 的 admin 与 user 投影非同事务。 |
| FR-17 日志系统 | 设置/过滤/游标/导出脱敏/前端错误限流走查；日志流登出停流、explore 页白名单修复。高并发慢客户端/轮转压力未测。 |
| FR-18 日历 | 前端日历错误态修复；后端日历/追更计划待下一轮。 |
| FR-19 插件平台 | 市场/本地仓库/安装/clone/卸载/配置/权限/会话/调度/日志/事件/通知走查；GitHub Token 泄漏修复；内置插件业务/命令/聊天待下一轮。P2：插件自身配置返回凭据、部分失败语义；未知实例卸载返回成功。 |
| FR-21 全局暂停 | 写门禁/暂停中收尾/恢复队列/重启状态走查，无修改。 |

## 验证（合并后）

- `go test ./... -count=1`：退出码 0（无夹具时 `internal/app` 按 TestMain 跳过）。
- `go vet ./...`：无输出，退出码 0。
- 夹具驱动 `internal/app` 定向组合回归：纳入本轮全部新增/相关用例及既有导入、下载、整理历史、订阅时钟、缓存、日志/SSE、目录、插件市场等；排除 3 个既有环境/基线用例（`TestOriginalLocalRepositoryActualInstallWatchCloneAndFailure`、`TestOriginalLocalRepositoryClosedAdmissionDoesNotReload` 需额外标准夹具；`TestImportMoveDirectoryHistoryDeletesOnlyFrozenEmptySource` 已在基线 `5e26f381` 复现）后**退出码 0**（129.2 秒）。
- `-race`：新增 app 用例（索引/日志/设置/插件市场/Explore）21.6 秒通过；`internal/catalog` AniList 1.5 秒通过；后端 49/49 定向（含 race 19.7 秒）、核心 catalog/app 定向、插件市场 race 均通过。
- 前端：`npm test` **707 通过 / 0 失败**（+9）；`npm run check` 退出 0；`npm run build` 退出 0，入口 `index-DAZSkFZA.js` 337.63 kB / gzip 113.62 kB；`web/dist` 已重建；Prettier 本轮文件通过。
- Linux arm64 `modernconly` 交叉编译通过，产物已清理。
- 未执行：完整 `internal/app` 全量夹具套件、真实浏览器逐页 QA、生产/真实下载器/站点/插件运行；已知基线失败未计为通过。

## 下一轮（第 2 轮）候选

1. **FR-07/08/18 订阅后端**：订阅运行时/匹配/完成/季集包/预算/日历调度；当前只有前端错误态已审。
2. **FR-10/12/13/14/20**：身份识别与纠错、NFO/刮削、飞牛适配、既有库导入、移除/缺失/补获取（本轮未展开）。
3. **FR-09/11/15 余项**：下载 legacy 分页一致性、download_review 取消索引自愈、手工整理写盘边界；FR-09 下载器管理后端与前端页面。
4. **FR-19 插件续审**：19 个内置插件业务、命令/聊天/通知 v2、插件自身配置凭据边界（是否 write-only）。
5. **FR-04/16/17 余项**：站点导入导出/CookieCloud/账号历史（FR-04）、认证/备份故障注入、日志慢客户端/轮转压力、前端管理页（Sites/Settings/Operations/Plugins/Downloads/FileManager）逐页审计。
6. 已记录 P2/P3：Explore/Recommend 缓存策略差异、filter snapshot 重复、部分进度 O(n) 重建、SourcePersonCredits adult 过滤、Schedule 预览防重、周几 aria-pressed、Catalog 分页请求中未禁重、ResourceFilters 无 UI 字段等，需 oracle/产品确认后再改。

## ponytail 说明

- 只修高置信、最小完整、可测试的问题；不为了“逐功能”而加抽象/依赖/功能。大改或语义不明项只记录。
- 本轮跳过/未验证：真实浏览器与后端联调、生产 profile、完整 app 夹具套件、Linux 实机；风险见各组报告与上文。
