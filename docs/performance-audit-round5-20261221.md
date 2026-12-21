# 全项目性能审查第五轮（2026-12-21）

## 范围与基线

- 接续 [第一轮](performance-audit-20261221.md)、[第二轮](performance-audit-round2-20261221.md)、[第三轮](performance-audit-round3-20261221.md)、[第四轮](performance-audit-round4-20261221.md)，提交基线 `5e26f381`。
- 本轮收尾第四轮列出的明确残留：阻塞 import 的每秒 SQL 准入、禁用态本地仓库 watcher 的 ticker、空闲通知队列每 10 秒的复制/读取、决策标签的无条件文本扫描，以及其余大卡片网格的离屏布局。
- 未推送、未部署、未访问生产/NAS、未使用真实凭据。基准为本机合成数据，证据在 `work/perf-*-audit/`。

## 已修复

### 1. 被冲突阻塞的 import 任务每秒重跑 SQL 准入

文件：[import_backoff.go](../internal/app/import_backoff.go)、[import_backoff_test.go](../internal/app/import_backoff_test.go)、[import_parallel.go](../internal/app/import_parallel.go)、[job_index.go](../internal/app/job_index.go)、[jobs.go](../internal/app/jobs.go)、[runtime.go](../internal/app/runtime.go)。

- 问题：有 queued/due import 与在途或等待中的 import 冲突（或独占屏障需等待在途任务排空）时，`queuePoller` 仍因 due heap 非空每秒唤醒 import worker；每次 `claimImportJob` 都重新扫描最多 64 条 SQL 候选并做 `importJobScope` 的 plan/meta/身份/覆盖等读取，最后仍返回 `ErrNoRows`。
- 修改：每次看到 due import 却因冲突/独占屏障未能领取时，记录应用级退避 `2s→4s→8s→16s→30s`（封顶）。退避期间 `wakeDueIndexedJobs` 跳过 import 通道，只做内存堆的 due 计数检查；计数变化（例如未来 `RunAt` 到期）或退避到期仍会唤醒。真实新工作（enqueue/retry/requeue，`wakeQueuedJob("import")`）、`wakeAllLaneChannels`（恢复/外部变更）、成功领取和 `importAdmission.release()` 清退避并立即唤醒；队列轮询器自身只用 `signalImportWake`，不会清除退避。
- 语义保持：领取顺序、等待者冲突矩阵、独占屏障、64 条 SQL 批、条件 UPDATE 领取事务、scope 读取和 payload 校验均不改；仅拆出 `claimImportJobAdmission` 并在阻塞/成功路径记录状态。暂停态提前返回；恢复通过现有 `wakeAllLaneChannels` 清退避。测试用 `importClaimProbe`（生产为 nil）统计真实 SQL 准入次数。
- 证据：单阻塞准入趟次 `~50.0–50.5 µs/op、5.32 KB、97 allocs`（`r5-blocked-bench.txt`；真实 64 候选趟次随 scope 读取放大）。单阻塞队列的准入频次：原来 60 次/分钟，现为 t=0、2、6、14、30、60 共 **5 次/首分钟**（约 12 倍），稳态 2 次/分钟（约 30 倍），其余 tick 只是内存 due 计数检查。
- 测试（4 个新用例）：退避中 tick 不唤醒且探针不增长、到期安全网与漏唤醒重试、未来 import 到期仍唤醒、release 清退避并立即唤醒后领取；新 enqueue 清退避并唤醒；有界延迟序列；真实并行 import 夹具中独立年轻剧集立即被领取、较旧冲突行保持阻塞。
- 边界/风险：未合并多个 worker 同趟的退避步进（最坏只是略过度退避，上限 30s）；同一 tick 内等量替换（旧阻塞任务被取消并同时新增 due import）不会触发计数变化，最多等一个退避周期；无生产测量。

### 2. 禁用态本地仓库 watcher 的 1 秒 ticker 与空闲通知队列

文件：[plugin_original_local_repositories.go](../internal/app/plugin_original_local_repositories.go)、[plugin_original_watch_wake_test.go](../internal/app/plugin_original_local_watch_wake_test.go)、[queue_pending.go](../internal/notice/queue_pending.go)、[pending_count_test.go](../internal/notice/pending_count_test.go)、[plugin_original_notice.go](../internal/app/plugin_original_notice.go)、[plugin_original_notice_tick_test.go](../internal/app/plugin_original_notice_tick_test.go)、[formal_provenance_test.go](../internal/notice/formal_provenance_test.go)。

- watcher：第四轮已让禁用态 goroutine 阻塞，但仍有一个每秒到期的 `time.Ticker` 向缓冲通道投递。本轮拆出 `runOriginalLocalRepositoryLoop`，仅在启用时创建 ticker，禁用时停止并清空 tick 通道；唤醒后立即扫描，启用时重新建 ticker；初始扫描、唤醒合并、取消与 Close 行为不变。测试 `TestOriginalLocalRepositoryLoopStopsTickerWhileDisabled` 验证禁用不建 ticker、启用+唤醒建一次、tick 扫描、禁用仅停止一次不重建、取消退出。
- notice：原 `runOriginalNoticeQueue` 每 10 秒读取 `noticePeriods`、无条件 `SetPeriods`（深拷贝每个 period）并 `Tick`，即使队列为空。新增轻量 `Queue.PendingCount()`（在锁内只返回 `len(pending)`，不克隆调用），`originalNoticeTick` 空闲时立即返回；有 pending 时先读取/比较缓存 period，仅变化时才 `SetPeriods`，再 `Tick`。`originalNoticeQueue` 在 `Send` 前仍会刷新 period 快照，热更新窗口/错误行为保持；`Pending()` 深拷贝语义不变。新文件哈希已登记进 formal provenance 测试。
- 证据（`BenchmarkOriginalNoticeIdleTick`，20 万次）：空闲 tick `14.77 ns、0 B、0 allocs` vs 旧路径 `1,038 ns、1,056 B、37 allocs`；有积压时快速路径 `450.3 ns、528 B、18 allocs` vs 依赖 `Pending()` 克隆的旧式检查 `32,396 ns、40,006 B、558 allocs`。
- 测试：新增 3 个 notice tick/period 相等测试 + 4 个 watcher/loop 测试；`internal/notice`（含 provenance）与插件包通过。插件子任务在收尾前中断，本轮由 lead 重跑上述测试、验证 provenance 哈希并补齐 `work/perf-plugin-audit/plugin-runtime-audit.md` 的 Round 5 记录。
- 边界/风险：剩余插件定时器复核未发现额外安全的空闲 DB/JSON 操作；`plugin_original_market_refresh` 30 分钟 TTL、idle reaper 1 分钟内存快照、notice period 已有缓存。未在真实 Linux/生产运行插件计时器。

### 3. 决策标签检查在无标签策略时仍扫描标题后缀

文件：[tags.go](../internal/decision/tags.go)。

- 问题：`Evaluate` 每次进入 `checkTags` 都先计算 `releaseTagSuffix(resource.Title)` 并拼接 subtitle 文本，即使策略没有 Source/HDR/Languages/Subtitles（空策略、仅质量过滤等常见路径）。
- 修改：先执行所有长度/首选分组/首选分辨率校验（顺序和错误码不变），四项标签策略全空时直接返回；仅在有标签策略时计算 suffix/text。
- 证据（5 次中位数）：`EvaluateAliasTitleBatch` `67,753 ns、7,175 B、143 allocs` → **60,759 ns、6,823 B、128 allocs**（约 10%）；`EvaluateLongSeason` `6,759→6,578 ns`、`19→17 allocs`；`EvaluateLongSeasonFilters` `7,907→7,738 ns`、`19→17 allocs`；有标签策略的 `EvaluateLanguagePolicyBatch` 保持 `146.65 µs/145 allocs`（隔离复测；共享机噪声下的 207–304 µs 已排除）。
- 边界：被跳过的文本是纯计算，不参与前置校验；完整 decision 测试通过。

### 4. 其余大卡片网格（MediaCards）离屏布局

文件：[MediaCards.vue](../web/src/components/MediaCards.vue)、[media-cards-containment.test.mjs](../web/tests/media-cards-containment.test.mjs)。

- 问题：`MediaCards` 用于 Explore、推荐更多、插件额外来源和 Catalog 的滚动网格，可累积 40+ 海报卡片，离屏卡片仍参与布局/绘制。
- 修改：仅在 `items.length >= 40` 时给 `.media-grid` 加 `is-contained`，对直接子 `.media-card` 应用 `content-visibility: auto; contain-intrinsic-size: auto 240px`。固定 2/3 宽高比已决定行高，240px 只是首次绘制前估计；DOM 节点、key、顺序、悬停/聚焦浮层、`ExploreActions` 弹窗和组件实例保持，<40 张布局不变。
- 证据：新测试渲染真实 SFC：39 张无类且 39 个 article，40 张有类且 40 个 article 保持 keys/顺序，并固定 CSS 规则与 `aspect-ratio: 2/3`。无头 Chrome 夹具（同网格/卡片 CSS，120 张，900px 宽，`media-cards-containment-chrome-20261221.txt`）：加/不加 containment 的卡片高度均为 `250.78px`、文档 `scrollHeight` 均为 `6387`（无布局/滚动高度偏移）。
- 边界/风险：旧浏览器忽略 `content-visibility` 保持原布局；若以后修改宽高比/网格尺寸需重估 240px；未做完整应用 Chrome trace。

## 检查后未改 / 仍属边界

- **pageDOM 合并遍历**：原型在典型页约 900 vs 904 µs、登出在文档末尾 1,034 vs 1,016 µs（约 1.8%），分配相同，`x/net/html.Parse` 主导；未采用，仅保留 `BenchmarkPageDOM` 与错误优先级/登出链接测试（[dom_test.go](../internal/sites/dom_test.go)）。
- **sites.classify 合并正则**：约 14% 局部提速但 450→833 B 分配、边界/`^` 语义复杂，未采用。
- **download.trRPC 单遍强类型解码**：会改变 JSON-RPC/legacy 错误优先级、尾随/类型校验、session 重试等，风险高，未采用；协议回放测试保持。
- **前端初始请求**：逐页复核 App/Recommend/Explore/Subscriptions/SiteManager/Plugins/Catalog/Settings/Operations 未发现可安全删除的重复读；`Settings` 的 `/settings` 与 `/settings/logging` 顺序读取因表单渲染/错误处理取舍保留。剩余 timer 仅 CookieCloud 与 TransferHistory 两个 interval，均隐藏即清；Operations 实时日志隐藏时保连接并延迟渲染是既定的 gap 语义。
- **其他列表**：订阅网格 24/页；`TransferHistory` 已用 `VDataTableVirtual`；下载器/插件卡片数量小或高度可变，未加 containment。

## 验证（本轮，基线 `5e26f381`）

- `go test ./... -count=1`：退出码 0（无 `OWNED_*` 时 `internal/app` 按 TestMain 跳过）。
- `go vet ./...`：无输出，退出码 0。
- 夹具驱动 `internal/app` 定向回归（后端 31/31 + 组合套件）：组合套件纳入时钟/订阅、目录/导入、缓存、SSE、插件本地仓库/通知、import 退避等；排除 3 个既有环境/基线用例后干净复跑 **189/189 顶层用例通过**（130.9s，退出码 0）。其中 `TestImportMoveDirectoryHistoryDeletesOnlyFrozenEmptySource` 已在基线 `5e26f381` 临时隔离工作树复现相同失败，属既有无关问题，**未计为通过**；另两个既有本地仓库集成用例需要未设置的 `OWNED_STANDARD_FIXTURE_BINARY`/`_V2_BINARY` 编译夹具，按原断言失败，同样未计为通过。
- `-race`：`internal/app` 的退避/通知/本地仓库/时钟/缓存用例通过（23.2s；后端专项 36.0s）；`internal/sites`、`internal/decision`、`internal/notice`、`brushflowlanduo/...` 通过。
- 前端：`npm test` **698 通过 / 0 失败**（681 顶层，+2）；`npm run check` 退出 0；`npm run build` 退出 0（入口 `index-BVMrWbST.js` `337.63 kB` / gzip `113.62 kB`）；`web/dist` 已重建；Prettier 检查本轮文件通过。
- Linux arm64 `modernconly` 交叉编译通过，产物已清理。
- 未执行完整 `internal/app` 全量夹具套件（上述既有失败与缺夹具用例）；未做真实浏览器完整 trace（仅无头 Chrome 布局夹具）；未在 Linux 执行观察器测试；未部署、未重新采集生产 profile。

## 剩余候选

1. **站点解析器级优化**：`x/net/html.Parse` 仍是主要成本；DOM 合并遍历/`classify` 合并正则已试无足够收益或增加分配。
2. **Transmission 单遍解码**：需在不改变错误优先级/重试/回放语义的前提下做解析器级重构，风险高。
3. **订阅时钟列化**：当前物化 clock 仍每行解码小对象（8.5k allocs/500 行）；改列需触发器/旧库迁移测试，收益相对 6.2 倍提速较小。
4. **前端 DOM 窗口化**：资源/海报网格目前用 containment 而非虚拟滚动；虚拟化联动选择、弹窗、键盘和滚动恢复，需要产品约定。实时日志隐藏时保持 SSE 连接且最多缓冲最新 2000 条，重连 gap 语义需另行设计。
5. **生产启动/运行期 profile**：本地空库启动约 2s，不能代表生产 1.7GB 数据库与已安装插件；若要继续需在授权环境采集真实 profile。
