# 影视详情/推荐超时修复（2026-12-05）

## 现象

`/api/catalog/browse`、`/api/catalog/detail`、`/api/catalog/recommend` 在 0.58.83–0.58.87 上 30–83 秒后 504，详情页停在「正在加载影视资料」。应用内 `system/nettest?target_id=tmdb_api` 689 ms 正常，宿主 curl 用同一代理、同一 API Key 请求 TMDB 也是 0.69 秒。

## 定位

- 给 `catalogAPI` 加阶段日志后看到：`start` → `cached_done elapsed=136 err=<nil>`，之后 80 秒才写响应，期间没有 `fetch_start`——说明 TMDB 请求和缓存都很快，慢在响应前的 `decorateMedia`。
- `decorateMedia` 为每个结果查 asset/subscription/intent 的卡片状态，SQL 是 `WHERE record_kind=? AND (json_extract(payload,'$.media.media_type')||':'||json_extract(payload,'$.media.id')) IN (...)`。
- 生产库 `library_asset` 2609 行、payload 23 MB。查询计划用 `library_asset_list` 定位所有 asset 行后逐行回表读 payload，机械盘上实测 **39 秒**；三张表叠加后接口 80 秒超时。

## 修复

`internal/app/catalog_state.go`：

- 三张表的查询改为 `INDEXED BY` 各自的媒体键覆盖索引：`asset_media_key_status`、`subscription_media_key_status`、`intent_media_key_status`（都只含表达式键、id、state，不需要回表）。
- 这些是部分索引，谓词为字面量 `record_kind='asset'`；绑定参数无法让 SQLite 证明相等，会报 `no query solution`。因此把 kind（来自固定列表）内联为字面量，只有 IN 列表继续参数化。

## 验证（0.58.89，生产）

| 接口 | 修复前 | 修复后 |
| --- | ---: | ---: |
| `/api/catalog/browse` | 43–72 s 504 | 469 ms |
| `/api/catalog/detail` | 47–83 s 504 | 923 ms |
| `/api/catalog/recommend` | 83 s 504 | 158–220 ms |
| `sqlite3` 同一条 decoration 查询 | 38.98 s | 0.25 s（强制索引） |

- 详情页 `#detail/tv/101172`：innerText 1133 字符，包含「吞噬星空」。
- 推荐页 `#discover`：innerText 504 字符，`/api/catalog/recommend` 158–220 ms。
- 之前针对代理回退的修复（`fallbackTransport` 冷却期重试代理、catalog 改用显式代理 transport）保留，它们是必要的但不足以解决该问题。

## 备注

- `internal/catalog/client.go` 保留每次上游请求一行 `catalog upstream path=... elapsed_ms=...` 日志（不含 query/api_key），便于后续诊断。
- 若以后新增按媒体键扫描的表，同样需要 `(媒体键表达式, id, state) WHERE record_kind=...` 的部分索引并在查询中内联 kind，否则会退回全表扫描。
