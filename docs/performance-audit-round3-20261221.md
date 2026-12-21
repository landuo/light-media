# 全项目性能审查第三轮（2026-12-21）

## 范围与基线

- 接续 [第一轮](performance-audit-20261221.md) 与 [第二轮](performance-audit-round2-20261221.md)，基线提交 `f8c3b67c`。
- 热点依据仍为 0.58.167 生产 profile（`.worktrees/feat-cpu-cpu-memory-audit-0/work/deploy-cpu-opt-20261220/cpu-after-300s.pb.gz`）和前两轮修复后的局部 CPU profile；本轮主要处理其中剩余的识别/标签扫描、插件稳态读写、隐藏页定时器与 SSE 空闲行为。
- 预期负载：单管理员 NAS、SQLite、常驻后台调度与单页前端。未推送、未部署、未访问生产/NAS、未使用真实凭据。基准为本机 M1 Pro 合成数据；原始日志保存在 `work/perf-*-audit/` 与 `work/perf-round3/`。

## 已修复

### 1. 候选资源对同一媒体反复归一化别名、计算别名 base 和季号

文件：[decision.go](../internal/decision/decision.go)、[decision_test.go](../internal/decision/decision_test.go)、[tags.go](../internal/decision/tags.go)、[release_tag_test.go](../internal/decision/release_tag_test.go)。

- 问题：每评估一个候选资源，`matchesTitle` 都重新 `normalizeTitle` 标题/原名/别名、重算 `aliasBase`；`aliasSeasonNumbers` 对同一媒体再次归一化；`releaseTagText` 每次扫描三个标记正则，语言策略下同一标题还要扫描第二次。profile 中 `titleIdentity` 0.33 秒，标签/别名扫描另计入 `releaseTagText`。
- 修改：
  - 增加按内容键控、有界（512 条 / 2 MiB）的媒体标题信息缓存，保存归一化别名、别名 base、双语 names 和别名声明的季号；键使用长度前缀的 `Title`、`OriginalTitle` 与前 32 个 `Aliases`（与实际读取范围一致），长度超过栈缓冲时才分配。
  - `matchesTitle` 与 `aliasSeasonNumbers` 复用缓存；季号 map 共享只读。
  - `checkTags` 一次计算 `releaseTagSuffix` 供字幕与音轨检查复用；`lastYearEnd` 以非重叠循环替代 `FindAllStringIndex` 的切片分配。
- 证据（`BenchmarkEvaluateAliasTitleBatch`，6 条斗罗大陆/Soul Land 候选）：约 `106.2 µs、11.4 KB、236 allocs` → `65–68 µs、7.1–7.2 KB、143 allocs`（约 1.57 倍；相对第二轮前累计约 2.7 倍）。
  新增 `BenchmarkEvaluateLanguagePolicyBatch`（4 条，来源+语言+字幕策略）：`153.9 µs、92.0 KB、165 allocs` → `146.5 µs、89.6 KB、145 allocs`。
- 测试：同 ID 改标题/别名不复用旧值；字段边界与冒号分隔不碰撞；超长别名在 `matchesTitle` 跳过继续、在季号扫描中止；第 33 个别名不参与读取也不进入键；16 并发 × 100 次变体；`releaseTagSuffix`/音轨文本与旧全扫描逐项等价（含重叠年份 `202019`/`12019`/`20192020`）。
- 风险：缓存满后新条目只计算不保留，不淘汰已有项；`aliasSeasonNumbers` 返回共享只读 map；含正则元字符或 Unicode 大小写折叠差异的规则继续回退 regexp2。

### 2. `(?i)` 纯字面量识别规则仍走 regexp2 编译/搜索

文件：[matcher.go](../internal/media/words/matcher.go)、[prepare_rules_test.go](../internal/media/words/prepare_rules_test.go)。

- 问题：profile 中 `Matcher.replace` 2.04 秒、regexp2 `ReplaceFunc` 1.57 秒；第二轮快路径只覆盖无正则元字符的模式，`(?i)Example`、`(?i)WEB-DL`、`(?i)中字` 因带括号/问号全部走 regexp2。
- 修改：`literalPattern` 先识别并剥离前导 `(?i)`，再检查剩余部分是否无元字符；仅当标题与字面量中所有非 ASCII 字符不可大小写折叠（`unicode.SimpleFold(r)==r`）、UTF-8 有效且替换值不含反斜杠时，走 ASCII 折叠字节快路径（栈缓冲 `[512]`/`[128]`，`bytes.Count`/`bytes.Index`），并保留 64 KiB 结果上限。含 `É`、`K`、`ſ`、`İ` 等 Unicode 折叠差异的模式回退 regexp2。
- 证据（新增 `BenchmarkPrepareCaseInsensitiveLabels`，13 条 `(?i)` 标签/替换规则、唯一标题）：`4,645 ns、3,747 B、62 allocs` → `4,307 ns、488 B、10 allocs`（内存约 1/7.7，分配约 1/6.2）。混合规则 `BenchmarkPrepareUniqueReleaseTitles`：`63,300 ns/45,300 B/573 allocs` → `61,777 ns/43,193 B/540 allocs`；标题 memo 命中路径维持约 54 ns / 1 alloc。
- 测试：以 regexp2 `ReplaceFunc` 为 oracle 比较 ASCII/中文、Unicode 折叠字符、重叠匹配、`$1` 字面替换、超限与反斜杠回退；分类测试；断言 `(?i)` 纯字面量不会污染 regexp2 编译/替换模板缓存。
- 风险：仅纯字面量、ASCII/不可折叠字符走快路径；任意正则元字符、Unicode 大小写折叠和替换转义仍保留 regexp2 语义。

### 3. BrushFlow 最终统计重新读取刚保存的完整记录集

文件：[core.go](../builtinplugins/plugins/brushflowlanduo/core.go)、[check.go](../builtinplugins/plugins/brushflowlanduo/check.go)、[brush.go](../builtinplugins/plugins/brushflowlanduo/brush.go)、[global_delete.go](../builtinplugins/plugins/brushflowlanduo/global_delete.go)、[record_reuse_test.go](../builtinplugins/plugins/brushflowlanduo/record_reuse_test.go)。

- 问题：检查/刷流在写入 `torrents` 后调用 `recalculate`，又从宿主读取并解码完整 `torrents` 与 `archived` 统计；归档路径刚刚构造过 `archived` 也要再读一次。
- 修改：新增 `recalculateFrom(ctx,id,ts,archived)`；`recalculate` 仍以 nil 调用保持旧入口。`runCheck` 传入内存中的 `ts` 和 `archive` 返回的 `archived`（无归档时为 nil，仍按原路径读取）；`runBrush`、无托管分支和全局删种复用已持有集合。
- 测试：`TestCheckRecalculateReusesLoadedRecordSets`（旧删除记录、`auto_archive_days=1`）在修改前为 `archived:2, torrents:2, unmanaged:1` 次读取，修改后为各一次，且统计 `count=1/deleted=1/unarchived=0` 一致。

### 4. IYUU 自动辅种每轮无条件重写完整配置

文件：[core.go](../builtinplugins/plugins/iyuuautoseed/core.go)、[config_save_test.go](../builtinplugins/plugins/iyuuautoseed/config_save_test.go)。

- 问题：`autoSeed` 结束时总是 `Snapshot` 并 `SaveConfig`，即使没有候选、也没有写入最大可含 1 万条记录的缓存。
- 修改：`cacheAdd` 成功写入时置 `configDirty`；只有 dirty 才快照保存，成功后清零；保存失败保留标记到下一轮。`AutoSeed` 返回早退路径保持原行为。
- 测试：`TestAutoSeedSkipsUnchangedConfigSave` 修改前空跑保存 1 次，修改后 0 次；写入缓存后保存 1 次并持久化 `error_caches`。
- 风险：只优化不改变内存配置；缓存写入后若在保存前返回错误，标记仍为 dirty，下次成功保存。

### 5. 合并通知为路由查询深拷贝每个渠道表单 schema

文件：[plugin.go](../builtinplugins/plugins/mergemessagenotify/plugin.go)、[routing.go](../builtinplugins/plugins/mergemessagenotify/routing.go)、[routing_bench_test.go](../builtinplugins/plugins/mergemessagenotify/routing_bench_test.go)。

- 问题：`dispatch` 调用 `Channels()` 只为建立 key→name 查找，而 `Channels()` 深拷贝每个渠道的 `Elements`/`Defaults`/`Suggested`（真实 forms.json 约 364 KB），每次通知复制约 309 KB。
- 修改：新增保持锁约定的轻量 `channelName(key)`；`dispatch` 只查名字；`Send`/`Form` 仍返回完整深拷贝。
- 证据（`BenchmarkDispatchEventRegisteredChannels`，真实定义）：`201–204 µs、约 308,778 B、2,236 allocs` → `718–724 ns、920 B、9 allocs`（约 280 倍）。
- 测试：`TestSourceNoticeRouting` 通过；发送路径行为与错误/成功计数日志不变。

### 6. `/api/system/message` SSE 每 3 秒发送空 `data:` 事件并重建定时器

文件：[system_messages.go](../internal/app/system_messages.go)、[system_messages_sse_test.go](../internal/app/system_messages_sse_test.go)、[system_messages_test.go](../internal/app/system_messages_test.go)。

- 问题：空闲时每 3 秒写 `data: \n\n`，浏览器的 EventSource 会把它派发为一条空消息让前端解析后丢弃；每轮新建 `time.Timer`，忽略的 `role` 每轮重新解析。
- 修改：空闲 tick 发送标准 SSE 注释 `: heartbeat\n\n`，真实消息仍为 `data: <json>\n\n`；每个流复用一个 `time.Ticker` 并缓存 `role`；保留每个 tick 的 `authenticated(r)` 检查，会话撤销/登出仍最多延迟 3 秒生效，FIFO 消费、认证先于取消息、写入超时、心跳节奏与 Origin 校验不变。
- 测试：新增 3 个 SSE 用例覆盖非法 Origin/匿名拒绝、空闲 heartbeat + 共享 FIFO + 角色忽略 + 一次只取一条、真实登出在间隔内结束流且不消费消息；原有 SSE 测试已更新为按标准注释心跳读取（含真实 3 秒间隔与撤销/停止场景）。
- 风险/边界：闲置帧从空 data 变为 SSE 注释，浏览器端 `EventSource` 不派发消息事件；依赖空 data 帧的外部原生客户端需要按 SSE 标准忽略注释。当前仅前端 EventSource 使用该接口。

### 7. 前端隐藏页剩余定时轮询

文件：[CookieCloudSyncDialog.vue](../web/src/components/CookieCloudSyncDialog.vue)、[AddDownloadDialog.vue](../web/src/components/AddDownloadDialog.vue)、[Operations.vue](../web/src/components/Operations.vue)；测试 [cookiecloud-sync.test.mjs](../web/tests/cookiecloud-sync.test.mjs)、[add-download-dialog.test.mjs](../web/tests/add-download-dialog.test.mjs)、[operations-log-query.test.mjs](../web/tests/operations-log-query.test.mjs)。

- **CookieCloud 同步**：原来运行中每 1.2 秒读 `/jobs/:id`，隐藏页也继续。现在隐藏时清除 interval 但保留 `watching`，可见时立即轮询一次后仅在任务仍运行时恢复 1.2 秒间隔；终态、`finished` 仅成功时触发、错误停止不自动重试、重启/关闭/卸载和监听器清理均保留。
- **下载确认**：原来 `planned`/`submitting` 每 250ms 读取状态，隐藏页仍执行。现在隐藏时等待可取消的 `visibilitychange` Promise，不装 250ms 定时器、不读状态；可见时立即读一次再恢复原 250ms 节奏；卸载取消等待且不晚到读取；可见时锚定的 250ms 等待若在隐藏后到期则不读状态并转入可见等待。
- **实时日志**：评估后不关闭隐藏页的 SSE 连接，因为服务端恢复依赖内存 ring 与 `last_event_id`，客户端未跟踪游标，关闭会提高丢行/缺口风险；改为隐藏时继续解析、过滤、去重和入缓冲，但不触发 80ms 渲染定时器、不改响应式列表，缓冲上限为最新 2000 条，可见时合并刷新一次；隐藏期间 gap/error 仍按原路径处理，查询/追加历史前仍清空旧缓冲。
- 测试：`npm test` **689 通过 / 0 失败**（新增/扩展 7 项）；`npm run check` 退出码 0；`npm run build` 退出码 0，入口 `337.63 kB`（gzip `113.62 kB`），`web/dist` 已重建。
- 风险：CookieCloud 可见时立即轮询但 `poll()` 仍有 `polling` 互斥；下载等待最多遗留一个已排定但隐藏时不会读状态的 250ms 定时器；日志隐藏缓冲超过 2000 时只保留最新窗口，与逐帧滚动上限等价。未做真实浏览器性能采样。

## 已评估、未采用的修改

### `dueSubscriptionChecks` 的 SQL JSON 投影（回退，不提交）

- 基线 `BenchmarkSubscriptionIdlePoll`（500 条订阅 × 24 集、全部 active 未到点）：**10.5–10.9 ms/op、1.22 MB、6,024–6,025 allocs**。
- 用只读事务 + SQLite `json_object(json_extract(...))` 只投影时钟字段、再按候选 UID 取完整载荷：**32.7–32.9 ms/op、594 KB、9,027–9,032 allocs**，约慢 3 倍；SQLite JSON1 每行提取成本高于 Go 忽略未知字段的完整解码。`jobs.go` 已恢复到 HEAD，没有保留该改动。
- SQL 微基准（500 行）：完整 payload 4.1 ms，`json_object` 31 ms，多路径 `json_extract` 11 ms，两个标量提取 5.3 ms，已有 `state` 投影列查询 0.75 ms。真正可提速的方案需要由触发器维护的物化时钟列/表 + 一次回填迁移，属于 schema 变更，本轮不冒险实施。

### `download.trRPC` / `trFiles` 单次解码（不提交）

- profile 中 `trFiles` 0.49 秒 / 3.27%，但其中约 0.18 秒是 HTTP、0.09 秒是读取/解压；单次强类型 envelope 解码会改变 JSON-RPC `error` 与 result、legacy `result!=success` 与 arguments、malformed/缺字段/trailing tail、双 `download_dir`/`download-dir`、`UseNumber` 以及 session 冲突重试之间的错误优先级与校验顺序。现有协议测试覆盖面广，风险大于可确认收益，未改动。

### 站点 HTML 解析（不改）

- `sites.Search` 1.56 秒 / 10.4%，其中 `parseHTML` 1.13 秒，`pageDOM` 0.81 秒，主体是 `x/net/html.Parse` 0.63 秒与登录态/结构扫描，`parseRow` 0.25 秒。没有不改变站点解析顺序、行/大小上限与错误语义的小改动；`sourcezhconv` 等其余核心包也无本轮可复现热点。

## 验证

- `go test ./... -count=1`：退出码 0（无 `OWNED_*` 时 `internal/app` 按既有 TestMain 跳过）。
- `internal/app` 夹具驱动定向回归：**116 个用例通过**（81.6 秒），覆盖本轮 SSE、插件集成用例和前两轮全部后端/目录/订阅/缓存/站点消息回归。原有两条 SSE 用例已改为按注释心跳读取。
- `-race`：`TestSystemMessage*`（含真实 3 秒心跳、登出/停止撤销）通过；`internal/decision`、`internal/media/...`、`brushflowlanduo/...`、`iyuuautoseed/...`、`mergemessagenotify` 通过。
- `go vet ./...`：无输出；`gofmt`/Prettier 对修改文件通过。
- 前端：`npm test` 689 通过 / 0 失败；`npm run check` 退出码 0；`npm run build` 退出码 0（入口 337.63 kB / gzip 113.62 kB）。
- `CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -tags modernconly -trimpath ./cmd/server` 通过；产物验证后已清理。
- 未运行完整 `internal/app` 全量夹具套件（存在与本轮无关的既有基线失败）；未在 Linux 实机运行观察器测试；未采集新的生产 profile，未部署或推送。

## 风险与遗留

- `dueSubscriptionChecks` 若后续要消除 500 行解码，需要设计物化时钟列/表、触发器维护及旧库回填，并验证升级耗时；本轮以实测拒绝更慢的 SQL 投影。
- 站点解析仍由 `x/net/html.Parse` 与现有 DOM 检索主导，后续需要解析器/行扫描重构才值得动。
- 决策媒体标题缓存满 512 条/2 MiB 后不淘汰旧项，新条目暂不加速；季号 map 为共享只读，若未来需要修改必须复制。
- `(?i)` 字面量快路径刻意只覆盖 ASCII 折叠与不可折叠字符；Unicode 大小写折叠或含元字符规则继续走 regexp2。
- 系统消息 SSE 保持每 3 秒会话校验以把登出/过期终止延迟限制在一个间隔；空帧改为标准 SSE 注释，外部客户端需按 SSE 规则忽略注释。
- 前端实时日志在隐藏页保持 SSE 连接并最多保留最新 2000 条缓冲，不保证隐藏期间逐帧历史；资源结果网格未实现 DOM 窗口化（需要产品确认可视项/挂载策略）。
- Linux 观察器（RemoveLink、ScrapeFileClean）本轮未改动，仍只有 darwin 交叉编译/vet 记录，需 Linux 实机执行测试。
