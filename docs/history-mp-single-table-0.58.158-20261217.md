# 整理历史按 MP 单表收敛 / 0.58.158

## 结果

整理历史现在只保留一个历史数据表：`transferhistory`。

- 入口：成功/失败完成仍通过 `writeTransferHistoryMPTx` 写入；同一 `src` 先删除旧行再插入新行；
  预览和运行中任务不写历史。该语义与 MP `TransferHistoryOper.add_force/add_success/add_fail` 一致。
- 历史表：`transferhistory`，列与 MP `TransferHistory` 对齐。
- 历史列表/搜索只读取 `transferhistory`，使用进程内快照；不再读 `import_meta` 或恢复旁表。
- 已删除/不再创建的历史辅助对象：
  - `history_search_terms`
  - `history_execution`
  - `history_search_fts`、`history_search_fts_meta`、FTS 触发器
- 已通过生产后台迁移删除 `history_recovery` 表。迁移前备份：
  `/vol1/1000/docker/light-media/deployment-backups/history-recovery-before-0.58.158.db`
- 仍保留的活动任务表 `import_plan` / `import_meta` 是持久整理队列的重启恢复状态，不是整理历史；
  MP 的整理队列在内存中，无法满足“重启后继续整理”。任务完成后 `import_meta` 被删除。

## 大字段处理

此前 `importMetadata` 的大头是：

- `original_transfer.*.mediainfo`：平均约 52 KiB、最大约 262 KiB
- `original_transfer.*.episodes_info`：平均约 30 KiB、最大约 78 KiB
- `original_transfer.*.meta`：约 1 KiB
- `original_transfer.*.fileitem`：约 0.5 KiB

完成历史不再保存 `mediainfo` / `episodes_info`。历史行的内部 FileItem 中只保留压缩后的执行引用
（根路径、方法、覆盖/重整证明、sidecar、fileitem、meta 等小字段），用于本地历史重做/插件回调。
生产迁移后：

- 历史行数：1676
- 带内部执行引用的历史行：1580
- `src_fileitem` 平均 3304 字节、最大 7599 字节（含 MP FileItem 字段）
- `src_fileitem` 总量约 5.28 MiB（此前约 71 MiB）
- `history_recovery` 表：0（已删除）

如果后续连这约 2-3 KiB 的本地执行引用也去掉，就必须把历史重做/插件回调全部改为每次重新识别，
并放弃当前历史删除/回调依赖的精确上下文；这会改变现有历史操作行为。

## 性能

历史列表/搜索使用进程内快照，历史数据读取不再依赖 HDD 冷读大字段：

- 默认列表 50 条：0.003 秒
- 500 条：0.007 秒
- 搜索 `诛仙`：0.058 秒

（以上为迁移完成后缓存就绪时的真实 API 计时；迁移期间后台会重建一次快照。）

数据库主文件仍约 1.7 GiB，`freelist_count=344059`（约 1.31 GiB 空闲页），后续低峰 VACUUM
可以缩小物理文件并改善启动/快照冷加载。

## 与当前 MP Go 移植的剩余表结构差异

本地历史保存位置是 MP 原始的 `transferhistory` 表；当前 MP Go 移植为了兼容下载历史把整理历史
放入 `download_history`（`channel='transfer'`）并使用 `note` JSON。本地没有把 `transferhistory`
并入 `downloadhistory` 下载意图表，因为两者主键/UID 体系不同，且会改变既有下载意图和媒体记录
的 ID；这是本轮仍保留的结构差异，需单独做数据/ID 迁移才能合并。
