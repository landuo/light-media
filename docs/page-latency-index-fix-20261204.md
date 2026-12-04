# 页面接口首屏延迟排查与修复（2026-12-04）

## 排查方式

生产容器 `light-media` 0.58.72，LAN 直连 `http://192.168.8.129:3120`。使用本机 Chrome 中已登录的光影会话，在页面内用同步 XHR 串行请求各页面首屏接口，记录 `performance.now()` 差值；同时用服务端 `request_completed` 日志与 `sqlite3 -readonly` 复核 SQL 计划与耗时。没有执行写操作。

## 修复前（0.58.72）

| 接口 | 耗时 | 说明 |
| --- | ---: | --- |
| `GET /api/status` | 16.4–20.9 s | 稳定慢，响应仅 315 B |
| `GET /api/jobs` | 14.5 s（首次），0.46 s（再次） | 进程内展示缓存命中后快 |
| `GET /api/import/plans` | 19.6–50.1 s | 无缓存，越查越慢 |
| `GET /api/message/web` | 4.5–6.6 s | 每次分页都慢 |
| `GET /api/assets` | >120 s（首次，AppleEvent 超时），15.0 s（再次） | 500 条 2.7 MB |
| `GET /api/downloads` | 0.87–0.92 s | 1.5 MB |
| `GET /api/subscriptions`、`/sites/manage`、`/settings`、`/plugins/*`、`/logs`、`/calendar` | 0.04–0.5 s | 正常 |

## 根因

1. `Store.List` 的通用列表 SQL 是 `WHERE record_kind=? ORDER BY updated_at DESC,id LIMIT ?`，`import_plan` 与 `library_asset` 没有对应索引。`EXPLAIN QUERY PLAN` 为 `SCAN import_plan` + `USE TEMP B-TREE FOR ORDER BY`，每次请求全表扫描并排序。
2. `/api/message/web` 按 `coalesce(json_extract(payload,'$.source_registered_at'), substr(json_extract(payload,'$.created_at'),1,19)) DESC, rowid DESC` 排序，没有匹配索引，同样全表扫描 + 临时排序。
3. 主库 `light-media.db` 1.2 GB，位于机械盘 `/vol1`（`decision_log` 542 MB、`import_meta` 316 MB 占大头）；`import_plan` 31 MB、`library_asset` 23 MB 的 payload 分散在库中，只读连接页缓存仅 1 MiB，冷读是随机 4 KiB I/O（约 180 KB/s 有效带宽）。
4. 页面首屏一次取完整列表：资产 500 条 2.7 MB、整理计划 100 条 0.9 MB。

`/api/status` 慢在 4 个 `COUNT(*)` 与 2 个 jobs 统计，其中 `import_plan` 的 COUNT 冷读约 8.3 s；`/api/jobs` 首次慢在显示缓存未命中后的全量查询。

## 修复

- `import_plan` 增加 `(record_kind, updated_at DESC, id)` 覆盖索引。
- `library_asset` 增加同名覆盖索引。
- `message` 增加 web 历史排序的部分表达式索引 `message_web_order`，并把查询的 `rowid DESC` 改为 `id DESC`（`id` 是 rowid 别名）。
- `/api/assets`、`/api/import/plans` 支持 `limit` 参数；首页资产只取 24 条、历史整理计划取 20 条，底部「加载更多」按 offset 追加，排序与筛选行为不变。
- 新增 `TestRecordListIndexesCoverSlowPageQueries` 断言三条查询计划必须使用上述索引，防止回退为全表扫描。

## 修复后实测（0.58.75，重启后立即测量）

| 接口 | 冷启动首次 | 热读 |
| --- | ---: | ---: |
| `GET /api/status` | 497 ms | 261 ms |
| `GET /api/jobs` | 213 ms | 216 ms |
| `GET /api/message/web` | 206 ms | 132 ms |
| `GET /api/assets?limit=24`（182 KB） | 778 ms | 111 ms |
| `GET /api/import/plans?limit=20`（162 KB） | 1298 ms | 22 ms |
| `GET /api/downloads`（1.5 MB） | 919 ms | 909 ms |

入口已切换到 `assets/index-CJixjmFw.js`，操作页 chunk 含「加载更多媒体资产」。

## 剩余

- `/api/downloads` 仍一次返回约 1.5 MB，接近 1 秒；下载管理页有实时状态，暂未改分页。
- `/api/import/plans` 冷启动首次约 1.3 s，属于 HDD 上首个请求的随机读成本；再次访问 22 ms。
- 若要求所有首屏在机械盘上稳定 <1 s，下一步是减少主库随机读：把数据目录迁到 eMMC，或清理/归档 `decision_log`（542 MB）、`import_meta`（316 MB），或为资产与计划提供只含投影列的轻量列表接口。


## 追加：按 MoviePilot 分域查询（0.58.76–0.58.79）

`Store.List(kind, limit, offset)` 是 v1 单表时代的通用取页入口，拆表后仍被四个 HTTP 接口共用。它只能 `SELECT payload` + 固定 `updated_at` 排序，无法按域投影，漏索引就全表扫描。按 MoviePilot 每域一个 Oper/repository 的做法改为各域专用查询：

| 业务 | 专用方法 | SQL 与索引 |
| --- | --- | --- |
| 整理计划 | `importPlanRecords` | `import_plan`，`INDEXED BY import_plan_list` |
| 媒体资产 | `libraryAssetRecords` | `library_asset`，`INDEXED BY library_asset_list` |
| 审计 | `auditRecords` | `plugin_record`，`INDEXED BY plugin_record_updated` |
| 下载意图 / 原生下载 | `downloadIntentRecords` / `nativeDownloadRecords` | `downloadhistory`，`INDEXED BY download_list`（新增 `(record_kind,updated_at DESC,uid)`） |
| 通知历史 | `notificationRecords` | `message` |
| 健康订阅统计 | `activeSubscriptionRecords` | `subscribe ... WHERE state='active'` |

共用部分只剩 `scanPayloadRows`（把 payload 列扫成记录，不含表/kind/排序语义）。`Store.List` 已删除，测试与 `storetest` 改用专用方法或直接 SQL。

首批数据量也压到一屏：资产 12 条、整理计划 10 条、下载 40 条、通知面板 50 条，均有「加载更多」。

### 冷启动实测（0.58.79，重启后立即）

| 接口 | 耗时 |
| --- | ---: |
| `/api/downloads?limit=40` | 493 ms |
| `/api/import/plans?limit=10` | 455 ms |
| `/api/assets?limit=12` | 722 ms |
| `/api/notifications` | 615 ms |
| `/api/status` | 403 ms |
| `/api/jobs` | 132 ms |
| `/api/message/web` | 63 ms |
| `/api/audit` | 112 ms |
