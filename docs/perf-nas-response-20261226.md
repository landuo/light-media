# NAS 光影页面响应专项排查（2026-12-26）

## 现象

用户于 2026-12-25 22:57 报告：NAS 上的光影响应很慢，页面都没有在 1 秒内展示数据。

## 生产只读证据（0.58.170，2026-12-25 22:45–23:40 本地时间）

### 主机与容器

- 容器 `light-media` 正常运行，0 次重启，CPU 约 0.4%–0.6%，内存约 140–200 MiB（限制 512 MiB/1 CPU），`/healthz` 正常。
- 同一时刻 NAS 主机 load average 6.3–12.9（8 核），`iowait` 样本 10%–23%，空闲内存约 80–250 MiB，swap 已用 2.6–2.8 GiB。
- Frigate 容器于 22:49 启动（比用户报告早约 8 分钟），随后约 176% CPU、1.2 GiB 内存，另有多个 ffmpeg/检测进程；`light-media` 容器在 30 秒窗口内基本未被 cgroup 节流。
- `light-media` 的 Go 堆活集约 62–68 MiB，`GOMEMLIMIT=96 MiB` 导致 `next_gc` 贴近活堆，日志持续出现 `memory_limit_gc_clamped`（部分时刻 11.5 次/秒）。这属于需要另行评估的余量问题，本轮未调整，避免在宿主机内存吃紧时提高容器内存峰值。

### 慢阶段与慢请求

- `history_list read_snapshot`：14:58:20Z 耗时 22,285 ms；13:23:15Z 7,904 ms。默认整理历史请求（无搜索词）仍触发完整 1,696 行、约 8.4 MiB 的 `transferhistory` 快照读取。
- `auth/status`：14:57:38Z 1,671 ms 后客户端取消。
- 13:23–13:30 手动整理准备期间，多个页面接口曾等待 18–57 秒并超时（当时另有整理准备/主库写入竞争）。
- 主机 I/O 压力下，任何 SQLite 页缓存未命中的请求都可能被拖到数百毫秒至数秒。

### 浏览器可见页面冷加载（Chrome 可见标签，browser-use）

| 页面 | 首个数据 | 备注 |
|---|---:|---|
| 日志 | 1.70 s（稳定后 3.30 s） | `/api/logs?` 180–1,380 ms，偶发触发 800 ms 扫描上限并显示“尚未查完” |
| 整理历史 | 149 ms（缓存命中）/ 22 s 级慢阶段 | 版本变更后需全表 JSON 提取 |
| 下载管理 | 181 ms | `/api/downloads?...view=cards` |
| 仪表板 | 2.46 s | `SiteStatistic/dashboard` 1.92 s，另有插件设置请求约 300 ms |
| 站点刷流 | 5.12 s | `BrushFlowLanduo/status` 4.27 s（站点外网请求） |
| 推荐 | 首屏 0.23 s；完整卡片/图片约 4 s | 4 个推荐来源接口 0.45–2.48 s，海报图 1.2 s 量级 |
| 站点管理 | 0.93 s | `/api/sites/manage` 0.70 s（并发冷读） |
| 订阅、日历、文件、设置、插件、探索 | 0.12–0.47 s | 探索结果在冷请求 1.17 s 时也曾超过 1 秒 |

直接 API 复测（绕过浏览器、内存中带登录态）：

- 多数本地接口 15–60 ms；`/api/downloads?view=compact&limit=40` 中位 335 ms、最大 1,020 ms；`/api/downloads` 全量 3.16 MB 为 365–546 ms。
- `/api/logs?` 180–445 ms（高负载时更高）；`/api/plugins` 偶发 1.8–2.6 s；插件仪表板/刷流状态接口 1.9–4.2 s。
- 从 NAS 实测外网基线：TMDB 0.77 s、AniList 0.74 s、Bangumi 0.85 s、HHClub 2.15 s、UBits 1.37 s（单次含 TLS），外部依赖本身是部分页面 >1 s 的主要来源。

## 根因与改动

### 1. 主机 I/O/CPU 竞争（主要环境原因）

Frigate/ffmpeg 与 swap 压力使 NAS 的 SQLite 随机读、外网请求和文件 I/O 出现间歇性秒级阻塞；光影响应自身的空闲 CPU 极低、容器未被节流，重启计数为 0。该因素无法仅靠光影代码消除，需要同时处理 NAS 主机负载（详见“后续”）。

### 2. 日志页始终 flush 并反向读盘（本轮修复）

`queryLogs` 对无游标请求固定执行 150 ms writer flush、`logFiles()` 和 64 KiB 反向盘读；独立接口实测 180–1,380 ms，冷页面 1.7–3.3 s。现优先从 768 KiB 内存环形日志组装首页，校验环形日志连续覆盖请求窗口；模拟原盘读的过滤器、描述、时间窗、64 条旧记录截止、脱敏和二次匹配。只有能确定完整结果时才返回，否则原磁盘路径不变。写日志时记录磁盘偏移，满页游标可直接续接磁盘翻页；游标请求仍全部走磁盘。

改动：`internal/app/logs_query.go`、`internal/app/logs_runtime.go`；新增 `logs_ring_fast_path_test.go`。

### 3. 整理历史默认页全表快照（本轮修复）

默认/仅状态筛选现在直接走 `ORDER BY date DESC,id DESC` 的索引分页 SQL（`COUNT(*)` + `LIMIT/OFFSET`），不再每次版本变化都读取 1,696 行并逐行解析 `src_fileitem`。文本搜索仍保留原快照 + 正则语义。快照路径的 JSON 提取由每行多次改为一次，并把全表加载移出缓存命中锁，使用单飞加载和版本保护。

改动：`internal/app/transfer_history_single_read.go`、`internal/app/history_snapshot.go`、`internal/app/store.go`；新增 `history_snapshot_test.go`。合成基准：全量快照 16.15 ms / 1.87 MB 分配，分页 50 行 0.54 ms / 111 KB 分配。

### 4. 任务列表下载器轮询串行且无缓存（本轮修复）

`/api/downloads?view=compact` 首屏此前同步等待所有下载器的实时网络查询。现每个下载器并发查询，并增加 2 秒新鲜期 + 后台过期刷新缓存；缓存键包含选择器、有效下载器配置摘要和插件代际，下载动作或接受新下载后失效。冷启动仍同步获取实例，不伪造“已连接实例 0”；非 compact 调用保持同步语义。

改动：`internal/app/search_download.go`、`internal/app/store.go`；新增 `search_download_test.go`。

## 验证

- 新增测试全部通过：日志快路径 7 个；历史分页/搜索/并发 3 个；下载缓存/并发/键 3 个。
- 集成回归 58 项通过、0 失败（历史、下载、日志、此前下载重试修复等）。
- `go vet ./internal/app ./internal/media/...` 通过；`go test ./... -run '^$'` 全包编译通过。
- 全量 `go test ./internal/app` 需要额外 SDK 夹具环境，当前环境有既有夹具缺失失败（已在基线复现）；另 4 个 runtime/queue 用例在未改代码基线上同样失败，与本轮无关。
- 提交：`a4c66bcd`。
- 尚未部署生产；生产前后对比需部署后复测。

## 后续

1. 部署后复测冷页面：日志、整理历史、下载管理、设置/站点、仪表板/刷流。重点确认日志页首屏 <1 s、整理历史版本变化后不再出现秒级请求。
2. 仪表板与插件 App（站点刷流）仍会等待插件自身的外网查询（本轮实测 1.9–4.3 s）；如需严格 1 秒展示，需要插件侧缓存/异步刷新或前端渐进渲染，单独决策。
3. NAS 主机的 Frigate/ffmpeg 占用与 swap 压力需要处理（例如限制检测相机/并发、错峰录制、检查 Frigate 重启后的负载），否则任何依赖磁盘或外网的页面都可能继续出现偶发秒级延迟。
4. Go 堆 `GOMEMLIMIT=96 MiB` 相对当前 62–68 MiB 活集已出现持续 `gc_clamped`；如后续提高内存余量，需同时核对 `lightmedia.slice` 的 `MemoryHigh=256 MiB` 与容器 512 MiB 限制后再调整。
