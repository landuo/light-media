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
