# 飞牛 NAS 光影 GC 空转诊断（2026-12-09）

## 结论

容器持续占用约一个 CPU 核，原因不是业务循环，而是 Go 运行时的 GC 空转：进程内存上限（GOMEMLIMIT）56 MiB 已低于活堆约 50 MB，回收目标被压到活堆本身，回收一结束就再次触发。运行 29 小时累计 1,171,854 次 GC（约 11 次/秒），与实测 70%–90% 的单核占用吻合。

## 现场

- 容器 `light-media` 0.58.95（镜像 `light-media-nas:0.58.95`），2026-12-08 21:15 启动，已运行 29 小时；`network_mode: host`、`cpus: 1.0`、`mem_limit: 512m`，父切片 `lightmedia.slice` 的 `MemoryHigh` 为 170,000,000。
- `docker stats` 连续采样 51%–89%；`docker top` 显示容器只有一个进程，累计 CPU 21h16m / 29h（73%）。
- 10 秒逐线程采样：9 个线程合计 934 ticks，其中用户态约 700、内核态约 70，属于 CPU 计算而非系统调用或磁盘等待。
- 进程内 `GOMAXPROCS=2`（Go 1.26 按 cgroup 配额 1 计算，最低取 2），线程数与堆内分配一致，未见单线程死循环。

## 证据链

| 指标 | 处置前 | 来源 |
|---|---:|---|
| `go_memory_limit` | 58,720,256（56 MiB） | `/healthz?view=memory` |
| `heap_live` | 50.0 MB | 同上 |
| `next_gc` | 50.0 MB（等于活堆） | 同上 |
| `num_gc` | 1,171,854（29 小时，约 11.1 次/秒） | 同上 |
| `total_alloc` | 292.8 GB（约 2.9 MB/s） | 同上 |
| `VmRSS` | 133 MB | 同上 |
| 父切片 `memory.current` / `memory.high` | 169.9 MB / 170.0 MB | `/sys/fs/cgroup/lightmedia.slice/` |

判定依据是 `next_gc == heap_live`：GOGC=200 时回收目标本应是活堆的 3 倍，但内存上限把目标钳制到活堆附近，回收完成后立即满足下一次触发条件，形成无限回收。

## 堆剖析

通过临时会话读取 `/api/debug/heap?format=pprof`（未重启进程；会话 1 小时后已删除，剖析文件见 `work/nas-gc-spin-20261209/heap-20261209T0228.pb.gz`）：

- 22.5 MB（48%）由 `io.ReadAll` 持有，调用链为 `encodingdetector.inflate` ← `loadAll` ← `Decode` ← `autosignin.PageResponse.text` ← `autosignin.Engine.Do`：首次签到解码页面时载入的 chardet 语言模型权重（344 × 64 KiB），随进程常驻。
- 约 10.4 MB 为启动期静态表（`regexp.MustCompile` 等）。
- 约 3.9 MB 为插件会话桥接的在途数据。

三项合计与 50 MB 活堆相符。56 MiB 上限是按早期约 22 MB 活堆设定的；内置插件加入大表后（0.58.95 已含 19 个插件），该上限不再成立。

## 处置

1. `compose.yaml` 增加 `GOMEMLIMIT: "100663296"`（96 MiB），其余配置不变；备份 `/vol1/1000/docker/light-media/compose.yaml.before-gc-spin-0.58.95`。
2. 父切片 `MemoryHigh` 由 170,000,000 调整为 268,435,456（256 MiB），以 `/etc/systemd/system/lightmedia.slice` 为准；备份 `lightmedia.slice.before-gc-spin`。
3. `docker compose up -d` 重建容器（`RestartCount=0`，重启后约 2 分钟插件宿主初始化完成）。

## 处置后实测

- GC 6 次/分钟（原约 11 次/秒，降低约 120 倍）；`next_gc` 77.5 MB > 活堆 27 MB，内存上限不再钳制回收目标。
- `docker stats` 空闲 0.8%–2.0%，业务动作时 15%–46%（刷流检查、站点抓取）；处置前为持续 51%–89%。
- RSS 152–158 MB，父切片 `memory.current` 约 201 MB（含页缓存），峰值 236 MB，低于 256 MB。
- `/healthz` 返回 `status ok`，19 个插件、12 个调度项；重启后仅有已知的插件宿主初始化瞬时错误（18:34:38Z 一批 `register_*_failed`），之后无新增错误。

## 代码修复（0.58.96）

处置只改了运行参数，默认值仍是 56 MiB，换一台机器会再次出现同样问题。0.58.96 同时修改代码：

- `cmd/server/main.go`：默认 `GOMEMLIMIT` 由 56 MiB 提高到 96 MiB，并按当前活堆（内置插件表约 50 MB）写明理由；
- `internal/app/gc_pressure.go`：每 10 秒读取 `/gc/heap/live:bytes`、`/gc/heap/goal:bytes`、`/gc/gomemlimit:bytes`。目标落在活堆 5% 以内、活堆 ≥ 8 MiB 且连续 3 个采样成立时记录 `WARN memory_limit_gc_clamped`，给出活堆、目标、上限与每秒回收次数；恢复后记录一次 `INFO memory_limit_gc_recovered`；重复告警间隔 5 分钟；
- `internal/app/runtime.go`：监控与既有 `runMemoryReclaim` 并列启动，安全模式同样生效。

采集项集中在一个变量里，配套测试直接读取同名指标断言类型，改名不会把读数悄悄变成零。

## 验证

- 单元测试：`TestGCGoalClamped`、`TestGCPressureMessageNamesTheLimit`、`TestGCPressureTrackerSustainsAndRecovers`、`TestGCPressureTrackerIgnoresSmallLiveSet`、`TestGCPressureMetricsAreReadable` 全部通过（须带 `OWNED_TRANSFER_EVENTS_BINARY` 才会执行）。
- 运行时目标实测：活堆 50 MiB、无上限时 goal=151 MiB；上限 56 MiB 时 goal=50 MiB（钳制）；上限 96 MiB 时 goal=87 MiB（不钳制）。
- 端到端告警：用 0.58.96 镜像以 `GOMEMLIMIT=12MiB`、`--network none`、临时数据目录启动一次性容器，日志出现 `memory_limit_gc_clamped`：活堆 10 MiB、目标 10 MiB、上限 12 MiB、11.6 次/秒。容器与目录随后删除。
- 生产容器 0.58.96 日志中无该告警，符合 96 MiB 上限高于活堆的预期；空闲 CPU 0.5%–1.4%。

## 部署

- 版本 0.58.96，构建 `nas-manual-bd4f16e9`，镜像 `light-media-nas:0.58.96`（`sha256:7e937599af4d8b2c33da0cc5d39d0ad5f3edf655ae2470526f3c5bdb0fb20706`），二进制 `sha256:3b8d294e69c638159d448c802669103b5fc81bff4aa0cfac87ecbbb010e1eaae`；
- 部署后 `/healthz`：`status ok`、19 个插件、12 个调度项，`go_memory_limit=96 MiB`、活堆约 14.6 MB（签到尚未载入模型表）、RSS 104 MB；
- 备份与回滚见 [gc-pressure-0.58.96-deployment-20261209.json](gc-pressure-0.58.96-deployment-20261209.json)。

## 后续

- 签到任务 16:01 首次运行后活堆会回到约 50 MB，回收目标届时仍高于活堆（96 MiB 上限），按当前分配速率约 20 秒一次回收，CPU 预计低于 5%；
- 父切片 `MemoryHigh` 现在是 256 MB，容器页缓存高峰期 `memory.current` 约 250–266 MB。当前 `memory.pressure` 为 0，若之后长期贴近上限，可再单独评估是否放宽到 320 MB。

## 复现命令

```sh
curl -s 'http://<nas>:3120/healthz?view=memory' | python3 -m json.tool
ssh root@<nas> 'docker stats --no-stream light-media'
ssh root@<nas> 'docker exec light-media sh -c "for t in /proc/1/task/*; do cat \$t/stat; done"'
```
