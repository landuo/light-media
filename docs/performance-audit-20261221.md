# 全项目性能审查与修复（2026-12-21）

## 范围与基线

- 用户要求：使用 ponytail 审查项目代码，找出不合理、糟糕、运行缓慢的设计，并用合理、响应更快的方式修改。
- 代码基线：`bf94e2d2`（0.58.168 文档提交），工作树中的 0.58.167 生产 profile 作为热点线索：
  `.worktrees/feat-cpu-cpu-memory-audit-0/work/deploy-cpu-opt-20261220/cpu-after-300s.pb.gz`。
  该 profile 是 300 秒活跃窗口（含一次真实订阅搜索和一次 BrushFlow Check），不是空载基线。
- 预期负载：单管理员 NAS，SQLite、后台轮询和少量定时任务常驻；按这个负载判断，不按多租户服务判断。
- 本轮只修改本地工作树：不推送、不部署、不访问生产/NAS、不使用真实凭据。`work/` 下只保留本次证据，临时测试二进制已清理。

## 已修复

### 1. 目录巡检为每个文件重复做安全打开和完整路径遍历

文件：[directory_filesystem.go](../internal/app/directory_filesystem.go)、[import_plan.go](../internal/app/import_plan.go)、[import_fs.go](../internal/app/import_fs.go)、[directory_priority.go](../internal/app/directory_priority.go)。

- 问题：`scanImportFilesUntil` 已经持有每个目录的 `O_NOFOLLOW` 目录句柄，却仍对每个文件从 `/` 逐级重开路径做快照；随后 `inspectDirectoryFiles` 又对同一文件做一次完整快照。0.58.167 profile 中 `inspectDirectoryFiles` 为 1.54 秒 / 10.27%，是本轮开始时最大的剩余热点。
- 修改：目录遍历直接用已打开的父目录句柄快照文件；巡检循环只有在 `Lstat` 仍确认同一普通文件时才复用巡检快照，符号链接、改写、消失或目录变化都会退回原来的安全快照。规则归属判断由三次遍历加切片分配改为一次遍历，保留原版“精确类型 → 类型无关 → 第一覆盖规则”的顺序。
- 证据（`BenchmarkDirectoryPollWarm844`，4 条规则、844 个文件，本机 M1 Pro）：

  | | ns/op | B/op | allocs/op |
  | --- | ---: | ---: | ---: |
  | 修改前 | 262,068,042 | 7,952,141 | 79,421 |
  | 修改后 | 42,046,017–43,496,092 | 6,643,560–6,673,459 | 49,880–49,882 |

  时间约降至 1/6.2–1/6.0，分配字节数减少约 16%，分配次数减少约 37%。最终版本补充了文件名合法性校验后复测取 43.5 毫秒，仍保持同一量级。
- 测试：新增 `TestDirectoryScanSnapshotReuseRejectsChangedPath`（改写、删除、符号链接替换均不复用旧快照）和 `TestDirectoryScanKeepsImportPathValidation`（直接使用父目录句柄时仍拒绝受保护导入路径会拒绝的文件名，例如控制字符）；目录/导入定向套件通过。

### 2. 识别规则对同一标题重复执行全部正则

文件：[matcher.go](../internal/media/words/matcher.go)。

- 问题：`Matcher.Prepare` 在一轮搜索评估、排序、跨站重复标题和周期性订阅检查中会对同一标题反复执行全部 CustomIdentifiers 规则；生产 profile 中该函数占 3.14 秒 / 20.93%，其中 replace/regexp2 约 2.04 秒。
- 修改：每个不可变 `Matcher` 增加有界 memo（最多 2048 条、约 4 MiB）；跳过 `Limited` 结果，返回 `Applied` 副本避免调用方互相污染。
- 证据（`BenchmarkPrepareRepeatedReleaseTitles`，20 条规则）：`6.5–6.9 µs/op、4622 B、108 allocs` → `51.7–52.6 ns/op、32 B、1 alloc`。
- 测试：[prepare_memo_test.go](../internal/media/words/prepare_memo_test.go) 覆盖复用、Limited 不缓存、上限。命中率取决于实际标题重复比例，未在生产复测。

### 3. 每次候选下载前完整解码订阅记录

文件：[subscription_runtime.go](../internal/app/subscription_runtime.go)。

- 问题：`guardSubscriptionState` 在 profile 中占 0.60 秒 / 4.00%，几乎全部用于 `Store.Get` 解码整个订阅（集数、日期、映射），实际只比较 `state` 和 `revision`。
- 修改：使用一条 `json_extract(payload,'$.state','$.revision')` 查询和最小结构体，保留暂停手动搜索授权、修订号与 expected-state 校验。
- 证据（1200 集订阅）：约 `467–473 µs/op、239 kB、2484 allocs` → `135–141 µs/op、1.2 kB、31 allocs`。
- 测试：[subscription_guard_read_test.go](../internal/app/subscription_guard_read_test.go) 覆盖 active、旧 revision、paused+grant、expected-state、缺失行。

### 4. 旧版影视名解析每次 token 重建 Unicode 正则和替换器

文件：[anime_legacy.go](../internal/releasemeta/anime_legacy.go)、[full_regex.go](../internal/releasemeta/full_regex.go)、[regex.go](../internal/releasemeta/regex.go)、[anime.go](../internal/releasemeta/anime.go)、[full_cn_number.go](../internal/releasemeta/full_cn_number.go)、[search_keyword.go](../internal/releasemeta/search_keyword.go)。

- 问题：legacy 模式每个 token 都把完整 Unicode 数字/空白字符类重新展开成新表达式；静态正则缓存的键用 `"i:"+pattern` 拼字符串，既每次分配，又会把字面量 `i:abc` 和忽略大小写的 `abc` 混为同一缓存项。
- 修改：legacy 展开走已有的有界 `preparedSourcePattern` 缓存；静态正则缓存键改为 `{pattern, ignoreCase}`；循环内的 `[0-9]+`、`[a-zA-Z]+` 和 `strings.NewReplacer` 提到包级。
- 证据（`BenchmarkFullRegexOrdinaryTitles/legacy`）：`1,187,141 ns/op、6,437,316 B、1,833 allocs` → `271,689 ns/op、51,609 B、751 allocs`（约 4.4 倍，内存约 1/125）。`rust` 与重复订阅标题基准持平。
- 测试：新增 `TestStaticRegexKeepsIgnoreCaseDistinct`（修改前失败）与 `TestLegacyAnimePatternMatchesExpandedClasses`。

### 5. Transmission legacy 响应解码后重编码

文件：[transmission.go](../internal/download/transmission.go)。

- 问题：legacy 响应先 `json.Marshal`，再 `Decoder.UseNumber` 解成 `any`，递归复制后再次 `json.Marshal`，最后重新解析成 RawMessage；2048 行回放时约 77% 的分配来自这里。
- 修改：改为一次原始 JSON 结构扫描，只改已知 key；标量、未知内容和大整数原文保留，嵌套对象/数组、转义 key 都处理，无法扫描时原样返回。
- 证据（`BenchmarkListDecodeProtocolReplay/legacy`）：`37.2 ms、21.4 MB、208,400 allocs` → `17.0 ms、6.85 MB、17,832 allocs`（约 2.2 倍，分配约 1/11.7）；`qb`、`jsonrpc` 对照保持不变。
- 测试：[transmission_legacy_test.go](../internal/download/transmission_legacy_test.go) 覆盖嵌套、转义 key、空白、精确大整数、畸形输入。

### 6. 站点统计每页重复编译正则、每次构造时区

文件：[stats.go](../internal/sites/stats.go)、[mteam.go](../internal/sites/mteam.go)。

- 修改：用户统计页的 10 个正则在解析循环外预编译；`time.FixedZone("CST", …)` 改为包级 `siteCST`。
- 证据：新增 `BenchmarkParseUserHTML` 为 13.3 µs / 2.77 KB / 45 allocs；单独测量被移除的 7 次编译约 113 µs / 138.7 KB / 516 allocs。`BenchmarkNexusHTMLSearch100Rows` 分配从 21,922 降到 20,722，内存 985 KB 降到 920 KB，时间在噪声内。

### 7. 决策过滤对每个候选重新编译正则

文件：[decision.go](../internal/decision/decision.go)。

- 修改：加入有界（64 条）编译缓存，供 include/exclude 规则复用；非法表达式仍按原原因拒绝。
- 证据（`BenchmarkEvaluateLongSeasonFilters`）：`14.68 µs、5,757 B、65 allocs` → `11.48 µs、755 B、20 allocs`；无附加过滤的长季场景保持原值。
- 测试：`TestPolicyPatternReuseIsConcurrent`（12 个并发评估器 + 非法表达式）。

### 8. 刷流检查按种子重复读取站点和下载器投影

文件：[brushflowlanduo/core.go](../builtinplugins/plugins/brushflowlanduo/core.go)、[check.go](../builtinplugins/plugins/brushflowlanduo/check.go)、[brush.go](../builtinplugins/plugins/brushflowlanduo/brush.go)、[api.go](../builtinplugins/plugins/brushflowlanduo/api.go)、[torrents.go](../builtinplugins/plugins/brushflowlanduo/torrents.go)。

- 问题：一次任务检查先校验站点，再在 `syncTags` 中重新读取下载器；每个只带全局标签、尚无记录的新种子又各做一次完整站点投影；刷流轮次还会重复读站点三次。
- 修改：校验结果一次加载并传下去；无需改变站点选择、接管、转换字段或删除语义。
- 证据：[site_reads_test.go](../builtinplugins/plugins/brushflowlanduo/site_reads_test.go) 在 8 个全局标签种子下断言站点投影从 17 降到 1，下载器服务读取从 3 降到 2；修改前该测试失败。

### 9. RemoveLink 在 Linux 上空转的 20ms 定时器

文件：[watch_linux.go](../builtinplugins/plugins/removelink/watch_linux.go)。

- 问题：空闲观察器每 20ms 醒来做非阻塞 read，仅为每 500ms 处理一次过期移动 cookie，即每个监听目录约 50 次/秒空唤醒。
- 修改：阻塞在 `unix.Poll` 上，忽略 inotify 描述符和自唤醒管道；超时只取最早待处理 cookie 的剩余时间（无待处理时为 -1），`Close` 写管道立即唤醒。事件映射、cookie 顺序与过期语义不变。
- 测试：[watch_linux_poll_test.go](../builtinplugins/plugins/removelink/watch_linux_poll_test.go)（仅 Linux 构建）覆盖超时计算、空闲关闭、移出文件仍会过期。当前主机为 darwin，Linux 测试只做交叉编译/vet，未执行。

### 10. 插件等待订阅任务每 100ms 查一次 SQLite

文件：[plugin_original_subscribe_chat.go](../internal/app/plugin_original_subscribe_chat.go)、[plugin_original_subscribe_group_history.go](../internal/app/plugin_original_subscribe_group_history.go)。

- 问题：两个等待函数以 100ms 固定间隔查询 `jobs.state`，5 分钟最多约 3000 次数据库读取。
- 修改：共用 `originalJobWait`，重试间隔 100ms → 200 → 400 → 800 → 1s 封顶；终态、错误、取消、超时和关闭判断均保留。5 分钟等待约 300 次读取，完成发现延迟最多 1 秒。
- 测试：[plugin_original_job_wait_test.go](../internal/app/plugin_original_job_wait_test.go)（含并发取消）通过 `-race`。

### 11. 前端滚动事件触发整页重渲染

文件：[Explore.vue](../web/src/components/Explore.vue)、[Recommend.vue](../web/src/components/Recommend.vue)、[RecommendBrowse.vue](../web/src/components/RecommendBrowse.vue)。

- 问题：每个滚动事件都写响应式 `scrollY`，模板只用它判断是否超过 200px 显示返回顶部按钮；Explore/RecommendBrowse 的无限滚动卡片列表因此随滚动反复重渲染。
- 修改：继续用普通变量保存位置用于返回恢复，只有跨越 200px 阈值时才切换布尔 ref；非激活页面的滚动事件忽略，避免路由复位覆盖已保存位置。

### 12. 隐藏标签页里的轮询

文件：[PluginDashboard.vue](../web/src/components/PluginDashboard.vue)、[TransferHistory.vue](../web/src/components/TransferHistory.vue)。

- 插件仪表板原按各插件 `refresh`（内置值 5s/10s）持续读取；现在隐藏时清除定时器、不发起新读取，回到可见时每个启用项立即补读一次。
- 整理历史原每 3s 轮询准备、队列和待处理历史；现在隐藏时跳过，可见时立即补一次，可见频率不变。
- 证据：[plugin-dashboard-loading.test.mjs](../web/tests/plugin-dashboard-loading.test.mjs)、[transfer-history-component.test.mjs](../web/tests/transfer-history-component.test.mjs) 统计隐藏期间 0 次、恢复后 1 次请求。

### 13. 日历翻月/切换视图重复读取全部订阅

文件：[Subscriptions.vue](../web/src/components/Subscriptions.vue)。

- 修改：拆出 `readSubscriptions` / `readCalendar`，翻月、今天、切换月/周/列表只读日历；列表读取、保存后读取和日历读取使用独立代次，旧响应不会覆盖新状态，翻日历也不会丢弃进行中的订阅读取。
- 测试：[subscription-dialog.test.mjs](../web/tests/subscription-dialog.test.mjs) 断言 `/subscriptions` 只读 1 次，`/calendar` 随翻月/切视图递增。

## 验证

- `go test ./...`（无 `OWNED_*` 时 `internal/app` 自动跳过）：退出码 0，其余包通过；`internal/app` 定向套件另用夹具运行。
- `go test ./internal/app -run '^(TestDirectory|TestImportSource|TestSharedDirectory|TestScanFiles|TestGuardSubscriptionState|TestOriginalJob|TestSubscribeGroupDownloadHistoryWaitsForAcquisition|TestOriginalSubscriptionSearch)' -count=1`：通过（55.6 秒）。
- 新增/修改的 app 定向用例 `-race` 通过（修复了等待测试自身对 `attempts` 的无同步读写）。
- `go test` 覆盖的包：`internal/media/words`、`internal/releasemeta/...`、`internal/download`、`internal/sites`、`internal/decision`、`builtinplugins/plugins/brushflowlanduo/...`、`builtinplugins/plugins/removelink` 全部通过；核心四包 `-race` 由实现者验证通过。
- `go vet ./...`：无输出。
- 前端：`npm test` 671 通过 / 0 失败；`npm run check` 退出码 0；`npm run build` 退出码 0，入口 `337.54 kB`（gzip `113.60 kB`）。
- `CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -tags modernconly -trimpath ./cmd/server`：通过（产物仅用于验证，已清理）。
- `web/dist` 是 Go embed 的真实发布输入，已随前端源码重建并保留；不是手工编辑。
- 未运行完整 `internal/app` 全量夹具套件（仓库既有基线含非本轮改动相关失败）；未在真实浏览器做滚动 profile；未重新采集生产 profile，也未部署。

## 尚未处理 / 下一轮候选

来自 0.58.167 profile 或本轮审查，未在本轮修改：

1. `cacheSearchResources`（`internal/app/search_parallel.go:316`）每条搜索结果一次 `txPut`，profile 约 0.65 秒 / 4.33%；可考虑批量写入，但需要覆盖 ON CONFLICT/触发器和下载上下文子的语义。
2. `siteMessageSourceExistsTx`（`internal/app/site_message_collection.go:584`）每个待处理站点消息步骤做一次 `message` 全表扫描和逐行解封。
3. `cache_entry` 的 `expires_at` 索引已有但淘汰行没有清理，缓存记录会随浏览/搜索增长。
4. `browserScrape`（`internal/app/file_manager.go:1339`）一次性操作仍加载全部 `library_asset`，虽然已有 `asset_path` 索引和子树范围辅助函数。
5. `/api/system/message` SSE 每 3 秒重复认证和空 `data:` 保活；日志页 2000 行上限仍未虚拟化。
6. `internal/app/plugin_original_local_repositories.go` 在自动重载关闭时仍每秒醒来一次（仅读缓存设置，成本低）；`internal/app/plugin_original_notice.go` 10 秒 ticker 在队列为空时仍会读取队列状态。两者都需要评估跨文件唤醒契约后再改。
7. Linux inotify 新路径只做过交叉编译/vet，需在 Linux 实机或容器里跑 `go test ./builtinplugins/plugins/removelink/` 后才能算实机验证。

## 风险与边界

- 本报告的数据来自本机 M1 Pro 上的合成基准或已有生产 profile 线索；不同硬件、SSD/HDD 和真实标题分布会改变绝对收益。
- 目录巡检快照复用依赖 `Lstat` 元数据一致性；不一致时退回原来的受保护快照，实际整理执行仍会重新核对身份、路径和快照。文件在扫描后、检测前变化可能延迟到下一轮才被识别，和原实现的竞态窗口同类，但不会放宽执行时的安全校验。
- 插件等待从 100ms 改为最长 1s 发现完成，属于延迟与数据库读取的取舍；5 分钟上限和取消语义未变。
- 前端隐藏标签页暂停的是后台定时刷新，不改变显式操作、可见页面的轮询频率或既有业务结果。
