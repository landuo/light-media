# 全项目性能审查第四轮（2026-12-21）

## 范围与基线

- 接续 [第一轮](performance-audit-20261221.md)、[第二轮](performance-audit-round2-20261221.md)、[第三轮](performance-audit-round3-20261221.md)，提交基线 `04ff24df`。
- 仍按单管理员 NAS、SQLite、常驻后台调度和单页前端判断；本轮主要处理第三轮遗留的调度物化、站点解析、插件对象读取、前端大列表和隐藏页定时器。
- 未推送、未部署、未访问生产/NAS、未使用真实凭据。基准为本机 M1 Pro 合成数据，证据在 `work/perf-*-audit/`。

## 已修复

### 1. 订阅调度每 30 秒解码最多 500 条完整订阅（物化时钟表）

文件：[subscription_clock.go](../internal/app/subscription_clock.go)、[store.go](../internal/app/store.go)、[jobs.go](../internal/app/jobs.go)、[subscription_clock_test.go](../internal/app/subscription_clock_test.go)。

- 问题：`dueSubscriptionChecks` 每 30 秒执行 `SELECT payload FROM subscribe ... LIMIT 500` 并 Go 解码完整订阅（含集数/日期/策略）；500 条 × 24 集基准 **10.5–10.9 ms、1.22 MB、6,024–6,025 allocs**。第三轮实测把 JSON 投影放在每次轮询里反而慢 3 倍，已回退。
- 修改：新增派生表 `subscription_clock(uid, updated_at, clock)` 和覆盖索引 `(updated_at DESC, uid, clock)`；`subscribe` 的插入/更新/删除/record_kind 变化触发器维护时钟；`OpenStore` 在迁移完成后、读者/任务启动前从规范 `subscribe` 行重建一次，兼容旧库、恢复备份和中断写入。`dueSubscriptionChecks` 在只读事务中读取最多 500 条时钟行，仍在 Go 中按原条件过滤，只用候选 UID 取完整 payload 并在同一快照内完整解码验证/取 `ID`、`Revision`。
- 证据（500 订阅 × 24 集，`BenchmarkSubscriptionIdlePoll`）：`10.5–10.9 ms、1.22 MB` → **1.65–1.72 ms、541 KB**（约 6.2 倍，字节不到一半）；分配次数从 6,024 升到 8,527（每行解码一个小对象），候选为 0 时只有 BeginTx + 时钟查询。
- 代价：单条订阅 `Store.Put` 写时钟约 **+100 µs**（701–734 vs 577–626 µs）；打开数据库时重建 500 条约 **29 ms**，启动前完成；`OpenStore` 重建失败会 fail-closed。
- 测试：3 个新测试覆盖触发器维护（原生 INSERT、payload UPDATE、`Store.Put` upsert、DELETE）、due/future/manual/paused/预算延期/坏时钟/坏 schedule/坏 episodes/修订号/排序；旧库删除时钟表和触发器后重开重建；畸形 JSON 旧行在重建和轮询时被跳过。既有 `TestSubscriptionPollAdmission`、`TestSubscriptionPollWindowBeforeAdmission` 通过。

### 2. 站点 HTML 登录挑战扫描和 DOM 多次遍历

文件：[challenge.go](../internal/sites/challenge.go)、[challenge_scan_test.go](../internal/sites/challenge_scan_test.go)、[html.go](../internal/sites/html.go)、[dom_test.go](../internal/sites/dom_test.go)。

- `hasLoginChallenge`：原实现逐字符 Go 循环，每 rune 调用 `unicode.ToLower`，每个 4 KiB 块执行 6 次 marker 扫描。现在按 ASCII 连续段批量小写进固定块；仅在 `/` 后字节可能小写为 `c` 时尝试被动路径；`lowerNonASCII` 只保留实际小写为 ASCII 的两个 rune（`U+0130`→`i`、`U+212A`→`k`），其余/非法 UTF-8 仍是分隔符。marker 扫描为 4 个字面量加一次共享 `captcha` 后缀扫描，并按 `h-`/`g-re` 前缀精确验证。
- 证据（2 MB、0 allocs/0 B）：ASCII `5.14→3.22 ms`，UnicodePassive `6.08→3.81 ms`，UnicodeLate `6.10→3.86 ms`，UnicodeEarly `9.80→6.10 µs`（约 1.6 倍）；新增真实混合 HTML 基准 5.12 ms（旧分配版 oracle 10.66 ms）。oracle 对比 `strings.ToLower`+`ReplaceAll`，含 `captcha` 前缀假阳性、跨块 marker、被动路径删除拼接、`İ`/invalid UTF-8；Fuzz 共 230,770 次执行无分歧。
- DOM/行解析：`hasClass` 对纯 ASCII class 直接按空白切分，含非 ASCII 时回退 `strings.FieldsSeq`，保持首个 `class` 属性与尾随空白语义；`find` 直接按元素前序递归；`walkElements` 将 `parseRow` 三次独立全行遍历（Hit&Run/促销系数、促销到期带 title 的 span、标签）合并为一次前序遍历，保持节点顺序、字段赋值时间和标签上限/顺序。
- 证据（`BenchmarkNexusHTMLSearch100Rows`，安静机器）：`2,147,048 ns、920,606 B、20,722 allocs` → **2,044,067 ns、911,861 B、20,222 allocs**（约 4.8% 更快，少 500 次分配/8.7 KB）；共享机器负载下时间波动明显，分配数稳定。
- 未采用：`classify` 合并正则原型约 14% 更快，但分配从 450 B 升到 833 B 且引入边界/顺序风险；`pageDOM` 密码/登出检查仍需完整遍历，保留原实现。

### 3. BrushFlow 宿主读取重复校验整个对象

文件：[standard_host.go](../builtinplugins/plugins/brushflowlanduo/standard_host.go)、[records.go](../builtinplugins/plugins/brushflowlanduo/records.go)、[get_decode_test.go](../builtinplugins/plugins/brushflowlanduo/get_decode_test.go)。

- 问题：`standardHost.Get` 对对象载荷先 `json.Valid` 扫描一遍，再作为 `RawMessage` 交给 `RecordSet` 扫描/解码；profile 中 `json.Valid` 约 50 ms/0.33%。
- 修改：对象字节直接返回（trim），`RecordSet.unmarshalJSON` 在闭合 `}` 后检查只允许空白/EOF，保留旧宿主对尾随内容的拒绝；畸形数据仍在修改状态前失败。
- 证据（`BenchmarkStandardHostGetRecordObject`，400 条约 60 KB 对象）：`174,845–179,866 ns` → **7,588–10,104 ns**（约 18–23 倍），分配保持 9 次/约 66 KB（必需的 raw 拷贝）。
- 测试：`TestMalformedHostRecordsStillFail` 覆盖截断、尾随垃圾、两个对象及合法尾随空白。

### 4. 自动重载关闭时本地仓库观察器每秒空醒

文件：[plugin_original_local_repositories.go](../internal/app/plugin_original_local_repositories.go)、[plugin_standard_config_events.go](../internal/app/plugin_standard_config_events.go)、[plugin_original_local_watch_wake_test.go](../internal/app/plugin_original_local_watch_wake_test.go)。

- 问题：`PluginAutoReload` 关闭且非开发者模式时，1 秒 ticker 仍唤醒 goroutine 读缓存设置后返回。
- 修改：关闭时阻塞在每 App 的容量 1 唤醒通道与 ctx 上；仅在 `PLUGIN_AUTO_RELOAD` 或 `PLUGIN_LOCAL_REPO_PATHS` 保存后由设置发布钩子唤醒；启用时继续 1 秒 tick 并响应唤醒；初始扫描不变。唤醒通道有缓冲，设置保存不会被阻塞。
- 测试：新增 3 个 waiter/wake 测试（禁用忽略已就绪 tick、取消退出、启用 tick/wake、唤醒到达和合并）；既有设置失败/全量保存测试通过。注意原 ticker 在禁用时仍由运行时到期进缓冲通道，但不再唤醒 goroutine 或读取设置。

### 5. 搜索结果缓存的逐行 SQL 执行与临时结构分配

文件：[search_parallel.go](../internal/app/search_parallel.go)、[cache_search_resources_test.go](../internal/app/cache_search_resources_test.go)。

- 问题：第二轮预编译单行 INSERT 已把 256 条资源从 19.3 ms 降到 5.84 ms，但仍对每条资源单独执行一次 INSERT，并用 `map[string]any` 编码载荷；每次还重复处理连接/触发器调用。
- 修改：每 128 条构成一条多行 `INSERT ... ON CONFLICT DO UPDATE`，用 `cachedSearchResource` 结构体直接编码（字段与旧 map JSON 一致），显式写入与 `recordInsertSQL` 相同的 `expires_at` 投影；旧上下文批量删除和私有插件上下文保存顺序保持。
- 证据（`BenchmarkCacheSearchResources`，256 条资源）：`19.30 ms、1.03 MB、16,446 allocs`（第一轮前）→ `5.84 ms、609 KB、9,811 allocs`（第二轮）→ **5.21–5.49 ms、390 KB、2,145 allocs**（本轮）；**测试覆盖分块和重复 ID 最后写入胜出（130 行 + 重复项）**，插件上下文加密/删除测试通过。

### 6. 前端结果网格/历史列表、重复站点请求和剩余隐藏页定时器

文件：[ResourceSearchResults.vue](../web/src/components/ResourceSearchResults.vue)、[SubscriptionHistoryDialog.vue](../web/src/components/SubscriptionHistoryDialog.vue)、[ExploreActions.vue](../web/src/components/ExploreActions.vue)、[explore-actions.ts](../web/src/features/explore-actions.ts)、[TransferHistory.vue](../web/src/components/TransferHistory.vue)、[FileManager.vue](../web/src/components/FileManager.vue)。

- 结果网格：40 条及以上给根节点加 `is-contained`，对卡片应用 `content-visibility:auto` + `contain-intrinsic-size:auto`（网格 280px / 列表 120px）；所有卡片仍在 DOM 中，保留顺序、key、props、选择、弹窗和键盘焦点，少于 40 条布局不变。避免离屏卡片布局绘制；旧浏览器忽略属性。
- 订阅历史：用 computed `rows` 一次生成 `{item, posterURL, label}`，海报加 `loading="lazy" decoding="async"`；不再每次渲染重复调用 `poster()`/`title()`，100 行弹窗只请求视口附近海报。
- 资源搜索动作：从已加载的 `settings.sites` 直接取启用站点（与资源页同一数据源），不再无条件 `GET /sites/manage`；只有 settings 无 `sites` 数组时才回退，保留 token 取消守卫。
- 历史轮询：隐藏时清除 3 秒 interval，可见时立即 tick 并重新装 3 秒；文件管理刮削等待隐藏时改为可取消的 `visibilitychange` 等待（无 1 秒定时器），卸载时释放等待/监听器且不晚到读任务。
- 验证：`npm test` **696 通过 / 0 失败**（+7），`npm run check` 退出码 0，`npm run build` 退出码 0（入口 `337.63 kB` / gzip `113.63 kB`），`web/dist` 已重建；相关测试覆盖 39/40 卡片边界与 CSS、真实 SFC 历史列表、AniList/站点回退、隐藏/恢复/卸载定时器。

## 验证

- `go test ./... -count=1`：退出码 0（无 `OWNED_*` 时 `internal/app` 按既有 TestMain 跳过）。
- 夹具驱动 `internal/app` 定向回归：**126 个顶层用例通过**（91.6 秒，覆盖时钟/订阅轮询/调度器、local watcher、SSE、缓存、刮削、目录/导入、订阅完成、store 迁移/重开与既有回归）；另 2 个既有本地仓库集成用例需要未设置的 `OWNED_STANDARD_FIXTURE_BINARY`/`_V2_BINARY` 编译夹具，在夹具缺失处按原测试断言失败，未计为通过。
- `-race`：新时钟/订阅轮询/调度器/local watcher/缓存/SSE 与 `internal/sites`、`brushflowlanduo/...` 通过。
- `go vet ./...` 无输出；gofmt/Prettier 通过。
- 前端：`npm test` 696 通过、`npm run check`、`npm run build` 通过；`web/dist` 由当前源码重建。
- Linux arm64 `modernconly` 服务端交叉编译通过，产物已清理。
- 未运行完整 `internal/app` 全量夹具套件（既有基线失败及上述缺少标准夹具的集成用例）；未在真实浏览器做网格/滚动采样；未重新采集生产 profile，未部署。

## 剩余边界 / 下一轮候选

1. **阻塞 import 的每秒 SQL 准入**：多个 `import` 任务与在途任务冲突时，import worker 仍会随索引到期每秒重新扫描队列并读取 scope；可设计 admission 释放/新任务唤醒 + 有限退避，需覆盖独立任务不被饿死和快照语义。
2. **订阅时钟改用列而非 JSON**：当前每行仍解码小对象（8527 allocs）；列投影可能更快/更少分配，但需要触发器列语义与旧库迁移测试，收益相对 6.2 倍已实现部分较小。
3. **站点解析**：`x/net/html.Parse` 仍是 0.63 s 主体；`classify` 合并正则原型收益 14% 但增加分配，未采用。若继续需要解析器级重构。
4. **本地仓库禁用态 ticker**：goroutine 已休眠，但 `time.Ticker` 仍每秒产生运行时定时器事件；可只在启用时创建 ticker（需额外生命周期测试）。
5. **前端结果网格**：仍是 `content-visibility` 而非 DOM 窗口化；虚拟化会联动选择、弹窗、键盘焦点和滚动恢复，需要产品约定。实时日志隐藏时保持 SSE 连接、最多缓冲最新 2000 条，关闭重连仍不安全。
6. **Linux 观察器**仍只在 darwin 交叉编译/vet；需 Linux 实机执行 `removelink`/`scrapefileclean` 测试。
7. 其余已评估不采用项：Transmission 单次强类型解码（错误优先级风险）、`classify` 合并正则（内存/边界）、`pageDOM` 减少扫描（受 `html.Parse` 主导）、CookieCloud/下载确认等已处理。
