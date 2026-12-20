# CPU / 内存审查与优化（2026-12-18）

## 现场数据

- 版本：0.58.160，build `nas-manual-fce284e4`
- 容器内存采样：约 88–114 MiB（容器限制 512 MiB）
- Go heap live：约 20 MiB；GOMEMLIMIT 96 MiB；GC 次数低，未出现 GC 压力告警
- 审查期间临时开启了仅容器内 127.0.0.1 的 pprof，完成后已删除 debug.addr 并重启关闭；无端口暴露

## CPU Profile 结论

优化前 30 秒 profile（总 CPU 采样 3.19 秒，平均 10.60%）：

- `inspectDirectoryFiles` / `pollDirectoryFileRule`：累计 2.44 秒（76.49%）
- `directoryFilesForDownloader`：1.28 秒（40.13%）
- `sharedDirectoryPathWithIdentity`：0.41 秒（12.85%）
- `filepath.Clean`：0.39 秒（12.23%）
- downloader Files/trRPC：约 0.46 秒（14.42%）
- SQLite `_sqlite3VdbeExec`：0.45 秒（14.11%）

主要是 5 分钟一次的目录规则完整核对：4 条 monitor 规则在同一个周期内重复读取下载器文件列表、任务状态，并重复做绑定挂载路径身份检查。

优化后 5 分钟 profile（总 CPU 采样 4.76 秒，平均 1.59%）：

- `inspectDirectoryFiles` 单次核对约 0.45 秒，较优化前 2.44 秒下降约 5.4 倍
- 下载器文件列表、任务状态、路径映射不再在四条规则间重复执行
- 其余 CPU 主要在：
  - 空闲 job worker 的 SQLite `claimJob` 准备/执行（约 26% 样本）
  - 下载任务 30 秒轮询 `pollDownloads`（约 18%）
  - BrushFlow `CheckPromotion`（约 15%，插件自身行为）

## 已实施优化

1. `directory_download_cache.go`
   - 一个目录巡检周期内缓存每个下载器的任务列表、任务文件列表、任务状态。
   - 4 条目录规则共享同一次 downloader RPC 与 JSON 解析结果。
2. `directory_filesystem.go`
   - 缓存同一轮中相同保存目录的 `sharedDirectoryPath`、`mapDownloaderPath` 结果。
   - 缓存路径安全校验/清理结果，避免逐任务重复做身份解析。
3. `directory_priority.go`
   - 按 (source, 所在目录) 缓存绑定挂载别名解析；保留逐文件 basename containment 检查，不改变归属语义。
4. `third_party/go-dateparser/internal/timezone`
   - 时区正则表改为首次使用时初始化，降低启动阶段内存峰值；后台任务首次解析日期后仍会占用这部分内存（约 5 MiB 正则对象），属于静态依赖成本，不是泄漏。

## 内存结论

- Go 堆 live 约 20 MiB，RSS 约 114 MiB；主要保留对象是静态正则、内置插件表和 JSON 结构，另有 history 快照约 1–2.5 MiB。
- 没有发现持续增长的 Go 堆或 goroutine；GC 未进入高频状态。
- 优化重点应放在减少重复分配/重复网络与路径解析，而不是继续压低 GOMEMLIMIT。继续压低会与内置插件运行时的 live heap 冲突。

## 验证

- `TestDirectoryDownloaderCycleReusesTaskList`、`TestDownloaderClientCacheReusesSessionAndInvalidatesOnSettingsChange`、`TestHistorySearchJiebaQueriesIndependentSQLFields` 通过。
- dateparser `go test ./...` 通过。
- 目录巡检目标套件中的原有失败集合与 0.58.158 基线一致，无新增失败。
- 生产 `/healthz`：status=ok，version=0.58.160，build=nas-manual-fce284e4。

## 2026-12-20 遗留热点处理（本分支）

按上述排序继续处理 4 项剩余热点，未改动内存参数、`GOMEMLIMIT` 或插件运行时。

### 1. 空闲 worker 的领取 SQL 兜底

- `jobIndex` 增加“可信”状态：只有 `loadJobIndex` 成功加载全部待执行任务后才可信；索引加载失败、数据库探测失败时保留 SQL 兜底。`PRAGMA data_version` 在唯一的写连接 `Store.DB` 上采样，本进程自己的写入不会移动它，其他连接/进程的提交会移动它；采样发生在读取任务行之前，加载或刷新期间的并发提交留给下一次探测发现。
- 空闲时 worker 不再执行 `claimJobByQuery`；可信索引为空且无外部写入时只做 `data_version` 探测。import lane 也先走同一信任判定，只有索引里存在到期 import 才进入 SQL 准入查询。可信索引的普通 worker 兜底定时器放宽到 5 分钟，不可信时仍为 30 秒。
- `queuePoller` 继续每秒从内存堆唤醒到期任务；`data_version` 探测放在独立 goroutine（30 秒一次，2 秒超时），避免长写事务阻塞每秒的内存唤醒。外部写入被发现后增量刷新索引并唤醒所有 lane。
- import lane 增加独立到期堆，`wakeDueIndexedJobs` 改为 O(log n) 的堆顶探测，删除每秒 O(n) 遍历 `entries` 的 `indexDueKind`。领取成功的 import 会把内存副本同步为 running，避免运行期间继续被当作到期任务。
- 保留 `wakeAllQueues`，并让它设置一次 `reconcile` 标记：`setControl(false)` 恢复旧版本遗留的 `waiting_paused`/`retry_wait` 行、以及直接经 SQL 把任务写回 queued 的路径，会在下一次可信领取时补一次全量索引刷新。该标记使用原子变量，避免 `controlMu` 与索引锁的锁顺序反转。
- 审计额外发现并修复两处可信索引下的直接状态改写：
  - `organize_file` 在执行中把同一行提升为 queued import，原分支在 `finishJob` 前返回，索引会一直保留旧的 running organize_file；现在 `runClaimedJob` 发现行已移动时调用 `syncIndexAfterRowMoved` 同步索引并唤醒新 lane。
  - 浏览器确认保存订阅时，行先被直接置为 running，再由 `queueAfterSave` 直接写回 queued；索引可能已丢失该条目。现在 inline 阶段把索引置为 running，保存后使用 `wakeAllQueues` 触发一次对账后再唤醒 worker。

### 2. 下载轮询只解码相关 imported intent

- `pollDownloads` 的实例发现只来自 intent：活跃状态或任意 imported 历史（不再 `LIMIT 500`）。目录规则的下载器不再加入这个轮询集合；`pollDirectoryFilesFor("downloader")` 自己会读取规则下载器并写入 `directory_status`，因此只有目录规则而没有 intent 的下载器不再产生额外的空 `List`。
- `pollDownloaderInstance` 先 `client.List` 并建立 hash 索引，再查询：
  - 活跃 intent（accepted/downloading/downloaded/reconcile_pending，全部加载）；
  - imported intent 中命中当前“未标记且 progress>=1”任务的 hash 候选，跨全历史、无 500 限制。
- imported 的 SQL 候选覆盖 `sameHash` 的 40/64 前缀双向规则，Go 侧再用 `downloadTaskIndex.matches` 做精确确认；已带“已整理”的任务不参与候选，因此稳定状态下 imported intent 的解码数为 0。`List` 失败时只加载活跃 intent 并记录错误，不向 imported 历史写错误；`markOriginalTorrentCompleted` 的归属、快照、完成度和已整理标签语义未变。
- 为避免大量未标记种子触发 SQLite 变量数上限，候选 hash 集合通过 `json_each(?)` 传入而不是每 hash 一个占位符。

### 3. BrushFlow 促销检查缓存

- `nextPromotionFrom` 计算出的下次检查时刻（`expiry - promotionStopMargin`、`last_probe + 900`、paused 重新核验、`now` 等最小值）写入 `Runtime(id)["promotion_next_at"]`，保留亚秒。
- `CheckPromotion` 在加载 records 之前检查：任务启用且 `del_no_free`、未处于 `promotion_retry_at` 退避、且 `now < promotion_next_at` 时直接返回。到期前 margin 已折叠进缓存值；加载 records 后仍保留 `promotionDeadlineDueFrom` 作为旧数据安全网。
- 正常检查结束后由 `refreshPromotionNext` 刷新缓存；失败时 `markPromotionFailure` 清除缓存，使 `promotion_retry_at` 到期后的重试不会被旧的未来缓存继续跳过。任务编辑、启停、清空、全局动态删种以及 Brush 持久化 records 后都会失效对应缓存。无待观察记录时使用 15 分钟空闲缓存，Brush/编辑会提前失效。
- 为保持缓存不变式，暂停记录也包含到期 margin，已确认“无截止时间免费”的记录按 probe 节奏而不是每分钟重查。失败退避、删除/暂停、已整理等业务判断未改。

### 4. 订阅读取频率

- `subscriptionScheduler` 的 tick 从 15 秒放宽到 30 秒（`next_check` 为分钟级），全量读取 subscribe / JSON 解析次数减半；`dueSubscriptionChecks` 的准入窗口和原有边界测试不变。

### 验证（本地 + 生产 0.58.167）

- 新增行为测试：
  - `internal/app/job_index_trust_test.go`（12 个）：可信索引不查表、外部连接插入、加载失败兜底、探测失败保留信任、增量刷新与未提交 enqueue、暂停恢复、import 到期堆、organize 提升与订阅确认后的可信领取、30 秒订阅 tick。
  - `internal/app/download_poll_intents_test.go`（7 个）：空载/仅目录规则不 `List`、活跃推进、imported 标记一次、完整/暂停门槛、同下载器超过 500 条更新历史、下载器被挤出全局最近 500 窗口、40↔64 前缀与近失配、`List` 失败只写活跃 intent。
  - `internal/app/subscription_add_index_test.go`（1 个）：可信索引下订阅确认后的 queued continuation 仍可领取并完成。
  - `builtinplugins/plugins/brushflowlanduo/promotion_cache_test.go`（10 个）：节流跳过、临近 margin 检查、暂停 margin、失败退避重试、任务编辑/启停/清空/删除/设置/Brush 失效、空记录缓存。
- 运行结果（`TMPDIR=/private/tmp`，预编译 `OWNED_*_BINARY` 夹具）：
  - `internal/app` 定向回归（新增测试 + 下载轮询、TransferChain、目录、订阅、组织任务、job 队列等既有测试）通过（33.8 秒）；
  - 新增相关测试 `-race` 通过（65.2 秒）；
  - `builtinplugins/plugins/brushflowlanduo/...` 全包及 `-race` 通过；
  - `go vet ./internal/app ./builtinplugins/plugins/brushflowlanduo/...` 通过；
  - `CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -tags modernconly -trimpath ./cmd/server` 通过。
- `BenchmarkSubscriptionIdlePoll`（fixtures）：单次空载轮询约 10.3 ms、1.22 MB 临时分配、6025 allocs；30 秒 tick 相比 15 秒使这部分频率减半（约 2 次/分钟）。
- 本轮已完成推送与生产部署；部署记录另见 [cpu-opt-0.58.167-20261220.json](<cpu-opt-0.58.167-20261220.json>)。

### 生产部署与 5 分钟 pprof（2026-12-20）

- 代码提交 `977d3dfd` 已 fast-forward 到 `main` 并推送 `origin/main`（`f31668f6..977d3dfd main -> main`），随后部署记录提交再推送。
- 版本 `0.58.166` → `0.58.167`，build `nas-manual-977d3dfd`；Linux arm64 二进制 SHA-256 `95176de5f9b2521c8fdb6fcccc7e3cc55ca9867e5d026db1d55ad6beecfdbde1`。compose 仅把镜像 bind 从 `light-media-server-0.58.166` 改为 `light-media-server-0.58.167`；备份 `deployment-backups/compose.yaml.before-cpu-opt-0.58.167`。
- 部署后 `/healthz`：`status=ok`、`version=0.58.167`、`build=nas-manual-977d3dfd`、`automation=running`、`plugins_loaded=19`、`plugins_enabled=15`；首页 200，标题「光影 · Light Media」。旧 `0.58.166` 二进制保留用于回滚。
- 临时在数据目录写入 `debug.addr=127.0.0.1:6060`，仅监听回环，采集 300 秒 CPU profile（`2026-12-20T09:44:46Z..09:49:47Z`，即北京时间 17:44:46–17:49:47）；采集后删除 `debug.addr` 并重启，确认 6060 无监听、`debug.addr` 不存在，最终服务于 09:50:48Z 就绪。
- profile 总计 15.00s 样本（5 分钟平均 5.00%）。窗口内有活跃订阅搜索（`searchSites` 4.59s、30.60%）和一次真实 BrushFlow `Check`，不是空载窗口；因此不与审查时的空载 4.76s（1.59%）做直接百分比相加比较，按符号绝对开销/构成判断：

| 符号 | 5 分钟 profile（0.58.167） | 审查前空载记录 | 说明 |
| --- | --- | --- | --- |
| `claimJob` / `claimImportJob` | 未出现在 profile；低于 0.07s 丢弃阈值 | 约 26%（约 1.24s/5min） | `jobWorker` 累计 2.03s 中 1.98s 为 `checkSubscription` 实际执行；未观察到空闲领取 SQL 开销 |
| `pollDownloads`（含 `pollDownloaderInstance`） | 0.18s，1.20%（实例轮询 0.14s） | 约 18%（约 0.86s/5min） | 活跃窗口下仍从约 0.86s 降到 0.18s |
| `CheckPromotion` | 1.08s，7.20%；其中真实 `Check` 0.93s、records 读取 0.15s（1.0%） | 约 15%（约 0.71s/5min） | 重启后内存缓存为空，窗口内执行了一次真实检查；纯促销时钟/记录读取仅 0.15s，未见每分钟重复读取累计 |
| `inspectDirectoryFiles` | 1.54s，10.27% | 上轮已优化，本轮未改 | 四项中当前剩余最大项，可作为下一轮候选 |

- 生产日志复查：最终启动后未出现本轮相关的 `index_load_failed`、`monitor_failed`、`poll_failed`、panic 或任务队列错误；仅有站点搜索的外部 5xx/结构变化告警与既有插件命令菜单告警。完整日志与 profile 证据在 `work/deploy-cpu-opt-20261220/`。

### 已知边界

- `PRAGMA data_version` 是连接级值；驱动重连会重置计数。`Store.DB` 单连接且无连接生命周期，仅异常重连时可能漏掉一次外部写入，下一次探测/重启会恢复，代价是偶发一次外部写入的延迟。
- 外部写入通过 30 秒探测发现；极短窗口内的提交最迟在下一次探测或 worker 的 5 分钟兜底扫描被看到。
- 任意下载器只要还有 imported intent，就仍是 `pollDownloads` 的候选，会保持每 30 秒一次 `List`；这是保留 TransferChain 全历史命中兜底的代价，稳定状态下只省去无关 intent 的解码。
- 被准入冲突阻塞的 queued import 仍可能按既有的每秒唤醒节奏反复做 SQL 准入（本轮未改）。
- 促销 records 若被插件 API 之外直接改写，缓存最多延迟 15 分钟；任务编辑、启停、清空、Brush 与全局删种已覆盖。
- `promotion_next_at` 是进程内 Runtime 缓存，重启后首个分钟 tick 会重新读取一次 records；若已有记录到达下次检查/到期 margin 则立即执行一次真实 Check，之后恢复缓存节流。
