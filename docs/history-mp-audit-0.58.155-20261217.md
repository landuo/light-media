# 整理历史 MP 对齐审查 / 2026-12-17

## 参考实现

- 当前 MoviePilot v2 Go 移植：`/Users/accidia/projects/moviepilot-v2/backend`
- 历史保存/查询：`internal/repository/download_history_repo.go`
- 历史写入：`internal/service/transfer_history_native_original.go`、`internal/service/transfer_manual.go`
- 历史接口：`internal/handler/transfer_handler.go`（默认 `count=30`）
- 原 Python 语义参考：`internal/pluginhost/shim/app/core/transfer_plan_original.py` 的 `TransferHistoryFieldsOriginal`

## 结论

当前光影的整理历史与 MP 存在以下差异：

1. **存储表不同**
   - 当前 MP Go 端口把整理历史放在 `download_history`（`channel='transfer'`），
     `source/dest/status/errmsg/fileitems` 等放在 `note` JSON 中。
   - 光影使用独立 `transferhistory` 表，字段与 MP Python 的 `transferhistory`
     表接近，并额外维护 `history_recovery`、`history_search_terms`、
     `history_execution` 等内部辅助表。
   - 因此若严格按当前 MP Go 端口，光影不是同表结构；若严格按旧 Python
     `transferhistory`，又多了内部辅助字段/表和恢复元数据。
2. **保存语义**
   - 同一 `src` 重新整理：两边都先删除旧记录再插入新记录，ID 会变化；
     这一点一致。
   - 光影 `writeTransferHistoryMPTx` 保存了 `imdbid`，但把 `tvdbid`、
     `doubanid`、`bangumiid`、`anilistid` 固定写为空/0，`image` 也取决于调用方
     是否传值；MP `add_success/add_fail` 会从 `mediainfo` 写入全部这些字段、
     poster image、完整 `src_fileitem`、`files`。
   - 光影列表 API 的输出字段也不同于 MP 的原始 `TransferHistory` 输出：
     缺少/未返回 poster、完整 src/dest FileItem、files、imdb/tvdb/douban 等字段。
3. **搜索语义**
   - MP：`title=成功/失败` 映射状态，其余标题通过 jieba（HMM=False）分词后用
     `lower(title/source/dest) LIKE lower(pattern)` 查询，wildcard 直接转 SQL LIKE。
   - 光影：`q` + `status` 分开传参，保留同样的 jieba + LIKE 语义，但搜索走
     `history_search_terms` 轻量表，不是 MP 的原查询路径。
   - 本地辅助表必须与 `transferhistory` 触发器同步；本轮发现
     `q + status` 组合会因 query predicate 被错误切片而 500，已修复并加入回归测试。
4. **加载语义**
   - MP Go 的 `TransferService.List` 每行 `os.Stat(src)` 计算大小；光影使用
     `transferhistory` 保存的 size 与 `history_execution.size`，避免逐文件 stat。
   - MP 默认 count=30；两边前端默认都是 50，但都允许 500/1000。页越大，冷盘加载越慢。

## 历史慢的直接原因

1. 此前完成任务的恢复元数据被压缩写进 `transferhistory.src_fileitem._import_meta`：
   1579 行、约 71 MiB、单行最大约 124 KiB。历史列表/搜索只要读取或 JSON 提取
   `src_fileitem`，就会触发大量跨页随机读。这是主要根因，也是与 MP 最大的存储出入之一。
2. 本轮已把这 1579 行恢复元数据迁移到 `history_recovery`，并从
   `transferhistory.src_fileitem` 移除：当前 `_import_meta` 残留 0 行，
   `src_fileitem` 平均约 745 字节、最大 952 字节。
3. 数据文件仍有约 1.7 GiB，`page_count=439651`、`freelist_count=326660`
   （约 1.28 GiB 空闲页）。SQLite 行虽然已经变小，但冷盘第一次读取时仍要跨
   分散历史页，当前页 500 的首次 API 仍有约 4.2 秒；这需要后续低峰 VACUUM
   把物理文件和页布局压实。
4. 新加的两个轻量投影表（`history_search_terms`/`history_execution`）虽然让热查询
   很快，但它们不是 MP 自带结构，增加了同步与回填复杂度；严格对齐 MP 时应评估
   在数据库压实后去掉这两张表，回到 MP 的直接 LIKE 查询。

## 本轮部署与实测

- 版本：`0.58.155`，build `nas-manual-c57c4448`
- 修复：`q + status` 组合 500；历史档案大字段已移出 MP 形状行。
- 清理后实际 API（临时本地会话，不影响用户会话）：
  - 默认列表 `page_size=50` 冷请求：0.759 秒
  - `status=success&page_size=100` 冷请求：0.343 秒
  - `status=success&page_size=500` 冷请求：4.188 秒
  - `q=诛仙&page_size=50` 冷请求：1.678 秒；随后同查询 0.027/0.059/0.042 秒
  - `q=诛仙&status=failed`：0.118 秒，200
- 热查询 SQL 实测：status 500 行约 0.013 秒；q 查询约 0.006–0.009 秒。
- 因此当前瓶颈已从“查询算法 + src_fileitem 大字段”转为“1.7 GiB 物理数据库的冷盘页读取”；
  默认页热请求已低于 0.1 秒，冷请求和大页码仍建议通过 VACUUM/低峰维护解决。
