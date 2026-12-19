# 整理历史删除与源文件联动清理修复（0.58.165）

日期：2026-12-19。线上版本从 `0.58.164` 更新到 `0.58.165`，build
`nas-manual-9000a3ac`，二进制 SHA-256
`1997fc949f80038149f8df0ebbdb456e033d0902217957f9b88610a1f81ba228`。

## 用户报告与生产证据

第一批（04:00Z）用户批量删除整理历史（同时勾选记录、源文件和媒体库文件）：

- `1968` 诛仙 S04E17：`FILE_SNAPSHOT_CHANGED`「关联目标文件发生变化，未删除」
- `1663` 诛仙 S04E16：`CORE_DOWNLOAD_DELETE_INVALID`「文件删除与下载历史的可信绑定无法核对，未操作下载器」
- `1476` Zhu Xian He Ji Pian：`NOT_FOUND`「记录不存在」
- `1279/1278/1277` 诛仙 S04E09/E06/E08：`NOT_FOUND`「记录不存在」
- `648` 诛仙 S04E15：`HISTORY_TARGET_CHANGED`「关联文件已被其他整理结果接管」

第二批（05:43Z，仍为 0.58.164）用户重试，仍是同样的 6 条失败；说明修复
代码当时还没有部署。第一批的 `1968` 在第二批已不在失败列表中。

## 根因

### 源文件联动清理插件「启用了但没效果」

- 生产日志 2026-12-19T03:58:33Z：
  `目录监控已停止，需重载后重新扫描：no such file or directory`。
- 当时 qBittorrent 临时目录在 `/media/download/国漫` 下创建后随即被重命名/移除
  （如 `...__DHPfDF`、`...__LbEEGi`）。内置插件
  `builtinplugins/plugins/scrapefileclean` 的 Linux inotify 扫描在 `addTree`
  中遇到子目录 `ENOENT` 时直接 `fail`，整个监听退出；之后所有源文件删除都不再
  被处理，插件表面仍处于启用状态。
- 另外，生产配置的 `monitor_dirs` 只有 `/media/download`，没有媒体库目录。
  按原版插件要求，源目录和硬链接目录都需要参与监控；只监控下载目录时，插件
  无法识别并删除媒体库中的硬链接目标（历史记录可以按源路径清理）。

### 整理历史删除

- `1277/1278/1279`：历史行、计划和归档的 `_import_meta` 还在，但没有
  `import_receipt`。`removeHistoricalPublishedTarget` 读取发布收据得到
  `sql.ErrNoRows`，HTTP 层把任意 `sql.ErrNoRows` 映射为 404「记录不存在」。
  三条目标文件都存在且与计划文件快照完全一致（inode/size/mtime/device）。
- `1476`：`dest_fileitem` 是 JSON `null`，前端选择的删除目标被静默清掉，只执行
  源文件删除；`removeHistorySource` 写入 `state=deleting` 的源文件收据后，
  `originalHistoryFrozenItem` 读取缺失的归档 `import_meta`，返回
  `sql.ErrNoRows` → 404。旧计划的目标为空，`source` 与 `target` 都存在。
- `648`、`523`：2026-11-13/14 之间主机文件系统 `st_dev` 从 `64769` 变为
  `65024`；旧发布收据和计划仍是旧设备号，而 `managed_file` 和当前文件是新
  设备号。inode、size、mtime 完全一致，仅设备号不同，被当作
  「已被其他整理结果接管」。
- `1663`：旧下载意图（`dl_zxHWGoydpJF-mWH7ihC8b8Mm`）没有
  `download.accepted` 域事件和密封的 `download_accepted` 回执；源文件删除后
  发布 `downloadfile.deleted` 时身份核对失败。MoviePilot v2
  `TransferService.deleteHistoryOriginal` 只发布历史行的 `download_hash` 并删除
  记录，不要求 accepted 回执。
- `1968`：2026-12-19T03:54Z 通过应用添加了同版本 E17 下载；新下载写入了旧的
  硬链接 inode，目标文件 mtime 变为 12:00:14。历史删除时目标快照确实发生变化，
  拒绝删除是保护生效，本次不放开该检查。等新下载整理完成并更新同一条历史后，
  或选择「仅删除整理记录」即可清除。

## 代码改动

提交（main）：

- `06290806` fix: keep ScrapeFileClean watcher alive across transient directory removal
- `ea77367a` fix: delete legacy organization history files with verified ownership
- `9000a3ac` fix: publish history source deletion for legacy download intents

具体：

- `builtinplugins/plugins/scrapefileclean/observer_linux.go`：仅对非根目录的
  `fs.ErrNotExist` 忽略；`addTree` 的 open/add-watch/Readdir 以及
  `directoryMove` 的二次遍历都按此处理；根目录启动缺失、根目录丢失/移动、
  inotify 队列溢出、重命名预算仍按原逻辑停止监听。根目录 `IN_IGNORED` 也按
  根丢失处理。新增 `observer_linux_test.go`（8 个测试，Linux 构建），包括
  在注入 open 回调中让子目录消失、随后真实源文件删除仍收到且只收到一次事件；
  包含根丢失和负向对照（修复前代码会失败）。
- `internal/app/history_auxiliary.go`：先读发布收据；无收据时走旧迁移目标的
  计划快照核对（当前 target 必须在已配置媒体库根内，inode/size/mtime 一致，
  设备号漂移仅在当前根设备一致时接受；有不同 `managed_file`/`library_asset`
  归属时仍拒绝；目录、软链接、共享目录保持严格比较）。抽取
  `removeHistoricalTargetPublication`，目标删除收据改为存当前设备快照，并对
  机械漂移的未完成收据升级；`finishHistoricalTargetRemoval` 在没有旧迁移资产
  记录时不再要求资产行。
- `internal/app/history_delete.go`：源文件设备号漂移按当前父目录设备核对
  （仍要求 inode+size+mtime 一致）；旧迁移源文件缺失且不在当前允许目录时按
  absent 记录（不产生删除）；卡在 `deleting` 的源文件收据可继续完成；新增
  `historyRemovalFrozenItem`，仅当归档 `import_meta` 确实不存在时返回 nil，
  其他数据库错误继续返回。
- `internal/app/transfer_history.go`：迁移行有非空 `dest` 但
  `dest_fileitem` 为 `null` 时保留目标的删除意图，由删除路径用计划快照做实际
  核对。生产上 96 条此类旧记录不再静默跳过目标。
- `internal/app/core_download_file_deleted.go`：accepted 事件和密封回执都在时
  保持原严格校验；两者都不存在时回退到意图自身持久化的 hash（绝不从路径推导，
  空 hash 不触发下载器任务）；只存在一半时仍拒绝；意图记录完全缺失时发布空
  hash 并允许删除记录（与 MP 一致）。下游 `download_file_deleted` 任务对旧
  fact 仍用原标签和精确 hash/归属守卫，不会删除无关任务。

## 验证

- 新增测试 12 个（旧历史删除）+ 4 个（下载绑定）+ 8 个（Linux 监听）。
- 针对性测试（使用 `work/history-mp-alignment-20261115/workers` 的
  OWNED fixture）：39 个顶层用例通过，0 失败；证据
  `work/history-scrape-fix-20261219/focused-tests.log`。
- 同一批测试中 15 个用例在干净 HEAD `9a692009` 上以相同 fixture 同样失败，
  是该环境原有的 fixture/归档选择问题（`REVIEW_DIRECTORY_SELECTION`、缺少
  额外 OWNED worker 等），与本改动无关；证据
  `work/history-scrape-fix-20261219/baseline-clean-head-failing-set.log`。
- 使用生产数据库和 `/media` 的硬链接隔离副本回放（真实删除、真实文件）：
  - `1968` 仍返回 `FILE_SNAPSHOT_CHANGED`（目标确实被重新下载改写）
  - `1663`、`1476`、`1279`、`1278`、`1277`、`648` 全部成功并删除对应行；
    `1476` 的源文件和媒体库目标都被删除
  - 额外验证设备漂移同类 `523`、有元数据无收据 `1256`、无元数据源文件类
    `1586/1607`、常规记录 `2855` 均成功
  - 证据 `work/history-scrape-fix-20261219/prod-copy-verification.log`
- 隔离的完整服务容器（同一 0.58.165 二进制）加载推荐的插件配置
  `monitor_dirs=/media`、`exclude_dirs=/media/download`：
  - 删除下载目录中的源文件后，插件自动删除媒体库硬链接目标和整理历史行；
  - 删除媒体库目标后，源文件保留（排除目录生效），整理历史行被清理；
  - 说明见 `work/history-scrape-fix-20261219/` 下的验证记录与命令。
- 部署后生产：`/healthz` 返回 200，version `0.58.165`，build
  `nas-manual-9000a3ac`，automation running；容器内 inotify 统计有 5 个实例、
  1260 个 watch，其中 973 个 watch 对应 `/media` 目录树（插件监控已重新建立）。
  部署后启动日志中没有 `目录监控启动失败/停止`、`ScrapeFileClean` 加载失败或
  `submitted_method_failed` 源文件清理错误。

## 生产配置与回滚

- 部署前备份：
  - `deployment-backups/compose.yaml.before-0.58.165`
  - `deployment-backups/light-media-db-before-0.58.165.db`
  - `deployment-backups/scrapefileclean-config-before-0.58.165.hex`（旧密封配置）
- `compose.yaml` 的二进制 bind 从 `light-media-server-0.58.164` 改为
  `light-media-server-0.58.165`，`docker compose up -d` 重建容器。
- ScrapeFileClean 配置写入为 revision 3：
  `monitor_dirs=/media`、`exclude_dirs=/media/download`，其余保持用户原值
  （enabled、delete_history、delete_scrap_infos、delete_torrents=false、
  delayed_deletion=false、delay_seconds=30）。
- 回滚：恢复 `compose.yaml` 备份并执行 `docker compose up -d`；如仅需回滚
  插件配置，用备份的旧密封值更新 `plugin_values` 对应行后重启。数据库全量
  回滚会丢失 13:49Z 之后的用户数据，只在明确需要时使用。

## 后续确认：整理历史删除原文件时会移除下载器任务

2026-12-19T06:00Z（本地 14:00）用户重试后，这批删除全部成功。`history_hidden`
显示本次共删除 9 条：`1663/1476/1277/1278/1279/648`，以及新整理行
`2859`（S04E19）、`2863`（S04E20）、`2862`（S04E18）；后三条的
`delete_source` 和 `delete_target` 都为 true（前端对应「删除媒体库文件、
整理记录和原文件」按钮）。

核心 `download_file_deleted` 任务结果：

- `1663`（E16，hash `f7395832…`）：`file_deleted_no_match`
- `648`（E15，hash `52a58e6c…`）：`file_deleted_no_match`
- `2859`（E19，hash `c73c034c…`）：`file_deleted_no_match`
- `2863`（E20，hash `2abeaee9…`，`job_-PT0Bfvfc5SbBRhTqr6FBoWr`）：
  `file_deleted_removing`，从默认下载器 qbittorrent-0 请求保留数据删种
- `2862`（E18，hash `3c017599…`，`job_PQz0_qlEXm1qwjpfdomC2hT7`）：
  `file_deleted_removing`

`1476/1277/1278/1279` 没有下载绑定，不会产生删种任务。ScrapeFileClean 的
`delete_torrents` 仍为 false，本次删种不是插件触发，也不是 0.58.165 新增的
行为：MoviePilot 原版 `TransferHistory` 删除接口在 `deletesrc=true` 时总会
发布 `DownloadFileDeleted`，核心 `DownloadChain.download_file_deleted` 对匹配
任务执行 `remove_torrents(delete_file=False)`。`联动删除种子` 仅控制
ScrapeFileClean 自己删源文件时是否发出该事件，不影响手动整理历史删除。
2026-12-19T06:00Z 的两次删种任务对应的是用户重新下载并整理后的 E18/E20；
旧迁移行的任务均未匹配到下载器任务。

若要保留做种任务，历史删除时应使用不含「原文件」的按钮（仅删除整理记录 /
删除媒体库文件和整理记录）；此限制是原版语义，若需改变应由用户明确选择。
