# 整理历史存储收敛 / 0.58.157

## 现在历史读取到底用几张表

- 历史列表/搜索只从 `transferhistory` 读取。
- 读取使用进程内快照（`history_snapshot.go`），以 `navigation_list_versions.history` 为版本；
  快照仅包含 MP 历史字段，不读恢复大字段。
- 已删除历史辅助表/索引：
  - `history_search_terms`
  - `history_execution`
  - `history_search_fts`（及其 shadow tables）
  - `history_search_fts_meta`
- 仍存在的相关表：
  - `transferhistory`：MP 形状历史表（唯一历史表）。
  - `history_recovery`：仅保存完成后历史重做/插件回调所需的原始导入上下文，不参与历史列表/搜索。
  - `import_plan` / `import_meta`：活动任务的持久队列/重启恢复状态，不是历史；MP 没有持久化整理队列。
  - `history_cleanup` / `history_hidden` / `history_receipt` / `history_target_receipt`：其他历史操作的记录表，不参与列表/搜索。

## 大字段是什么

`history_recovery` 约 1575 行、69.3 MiB，平均压缩后约 46 KiB，最大约 123 KiB。
其中主要体积来自 `importMetadata.original_transfer`：为插件回调/历史重做保存的原始识别
`meta`、`mediainfo`、`fileitem` 和 `episodes_info`。抽样 200 行时，`original_transfer`
原始 JSON 平均约 85 KiB，占大头。

MP 的 `transferhistory`/`download_history` 不保存这份原始识别上下文；历史重做时按 MP
流程重新识别或从历史字段重建。因此 MP 可以只有一张历史表。光影保存它是为了保持现有
插件回调精确上下文和历史重做/删除的安全证明。

要把它变成小字段，只有两类选择：

1. 严格 MP：完成任务后不保存完整 `original_transfer`，删除 `history_recovery`，
   历史重做/插件回调改为重新识别。这样历史只保留一张表。
2. 保留现有精确回放能力：只能继续保存原始 `meta/mediainfo`；可以改用更紧凑的二进制
   压缩或做内容去重，但不能变成真正的小字段，也不能删掉这张表。

## 本轮性能

清理前：`src_fileitem._import_meta` 1579 行、约 71 MiB、单行最大约 124 KiB，
历史页读取大字段导致 50/100/500 行约 1/6/16 秒。

清理后：

- `transferhistory.src_fileitem` 平均约 745 字节，最大约 952 字节。
- `transferhistory` 中 `_import_meta` 残留 0 行。
- 删除搜索/执行/FTS 辅助表后，历史列表/搜索使用进程内快照。
- 实际 API：
  - 默认 50 行：0.057 秒
  - `status=success` 500 行：0.027 秒
  - 搜索 `诛仙`：0.134 秒
  - `q=诛仙` + `status=success`：0.083 秒

## 仍待处理

- 数据库文件仍约 1.7 GiB，`freelist_count` 仍约 32.6 万页（约 1.28 GiB）。
  历史页已不再受其直接拖累，但物理压实仍需低峰 VACUUM。
- 如果决定按严格 MP 去掉 `history_recovery`，需要先改历史重做/插件回调为重新识别流程，
  否则会丢失现有历史操作的原始上下文。
