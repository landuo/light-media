# 诛仙 S04E14 被未提交下载占用：修复（0.58.166）

日期：2026-12-19。线上版本 `0.58.165` → `0.58.166`，build
`nas-manual-7860a753`，二进制 SHA-256
`03000e6edf7cc6b3eedd4a1974a55790e4e09a3674f98e81df57a62c2ae91391`。
发布分支从已验证的生产提交 `9000a3ac` 建立（`7860a753`），未混入 main 上
另一个尚未部署的 `119cdbeb`。

## 现象

用户报告诛仙 S04E14 整理失败，手动整理报错「影片或季集被其他任务占用」。
生产数据：

- 历史行 `2891`：S04E14，status=0（失败），errmsg=「影片或季集被其他任务占用」，
  date 2026-12-19 20:27:11，源文件为 ADWeb 全季包
  `/media/download/国漫/诛仙.Jade.Dynasty.S04.2026.2160p.WEB-DL.H265.DDP2.0-ADWeb/诛仙.Jade.Dynasty.S04E14.2026.2160p.WEB-DL.H265.DDP2.0-ADWeb.mkv`，
  目标 `/media/国漫/诛仙 (2022)/Season 4/诛仙 - S04E14 - 第 14 集.mkv` 不存在。
- `reservations`：`tv:206484` 的 `season=4, episode=14` 被
  `dl_2BB6QOiHhM-DQJ9amlJmvv_M` 占用。
- 该 intent：2026-12-19T04:16:04Z 由订阅
  `sub_l28SKV9DDuNT3b0F6Q7KkWwD` 创建，资源为 MWeb 版 S04E14，state 仍为
  `planned`，`import_plan_id` 为空。其 `download` 任务
  `job_2HrIEfAOyMDOsx5QTQ5bFI-r` 在 2026-12-19T04:17:11Z 以
  `RESOURCE_METADATA_FAILED`（「下载资源元数据解析失败，请检查资源识别配置」）
  失败。订阅随后被取消（state=`cancelled`，revision 5），不会再重试该集。

## 根因

`runDownload` 在 Add 之前（`prepareDownloadContext` 等）失败时直接返回错误，
任务进入终态 `failed`，但 intent 没有被结算，仍是 `planned`，且
`reservations` 行保留。订阅覆盖判断把 `planned` 的预留视为「正在下载」，
因此该集永远不再搜索/下载；随后手动整理到同一集时，`importReserve` 发现
`reservations` 的 owner 是另一个 intent，`canReplaceFailedImportReservation`
只处理失败的 import plan，不处理这种 intent，于是返回
`IMPORT_CONFLICT`「影片或季集被其他任务占用」。生产排查时库里只有这一条
`planned` intent，正是该 E14。

这是下载失败结算缺口，与 0.58.165 的历史删除/插件监听修复无关。

## 修复

提交 `7860a753`（worktree 分支 `fix/e14-stale-reservation-20261219`；main
cherry-pick 为 `551f76ae`）：

- 新增 `internal/app/download_intent_settlement.go`：
  - 下载任务终态失败后，若 intent 仍为 `planned`、未调用模块
    （`source_module_started=false`）、没有活跃 download 任务、不是聊天下载/
    acquisition 批次，则把 intent 标为 `failed`（写入任务错误原因），并删除
    `reservations WHERE intent_id=?`。
  - 只处理「未提交下载器」的形态；已有 Add 尝试或 `post_add`/
    `reconcile_pending` 的 intent 仍走既有恢复路径。
  - 保留 `REVIEW_DOWNLOAD_REJECTED` / `REVIEW_SUBSCRIPTION_DOWNLOAD_REJECTED`
    的既有历史语义（聊天/订阅补全依赖 planned 形态）。
- `jobs.go` 的 `runClaimedJob`：`download` 任务进入终态 `failed` 时调用结算；
  失败结算错误仅记录日志，不影响任务终态保存。
- `runtime.go` 的 `Start`：启动时扫描历史遗留的 `planned` intent，若有终态失败
  的 download 任务且无活跃任务，则结算并释放预留（修复 0.58.165 之前已留下的
  数据，如本 E14）。
- 新增 `internal/app/download_intent_settlement_test.go`（7 个测试）：任务失败
  结算、带失败原因的 RESOURCE_METADATA_FAILED、活跃任务保留、已知拒绝保留、
  启动清理、chat/acquisition 不结算、结算后同一集手动整理可以成功导入。

## 验证

- 新测试在修复后生产提交上全部通过（见 `work/e14-reservation-20261219/`）。
- 使用生产数据库与 `/media` 的硬链接隔离副本回放 E14 真实路径：
  - 修复前：intent=`planned`、reservations=1、历史行失败、目标不存在；
  - `settleStaleDownloadIntents` 结算 1 条：intent=`failed`、reservations=0；
  - 对同一 ADWeb E14 源文件执行手动整理（与用户相同方式）：
    preview ready，提交成功，导入任务 `planState=complete`，历史最新状态
    `status=1`（成功），目标
    `/media/国漫/诛仙 (2022)/Season 4/诛仙 - S04E14 - 第 14 集.mkv` 存在；
  - 证据 `work/e14-reservation-20261219/prod-copy-verification.log`。
- 部署后生产（2026-12-19T12:46:39Z 启动清理）：
  - `/healthz`：200，version `0.58.166`，build `nas-manual-7860a753`，
    automation running；
  - intent `dl_2BB6QOiHhM-DQJ9amlJmvv_M` 已是 `failed`，error 为
    「下载资源元数据解析失败，请检查资源识别配置」；
  - `tv:206484` S04E14 的 reservations 计数 0；
  - 日志出现「释放未提交下载占用」/「已释放 1 个未提交下载任务的季集占用」；
  - 历史行 `2891` 仍是 20:27 的失败记录，等待用户再次手动整理（订阅已取消，
    不会与新的下载任务竞争）。

## 生产备份与回滚

- `deployment-backups/compose.yaml.before-0.58.166`
- `deployment-backups/light-media-db-before-0.58.166.db`
- `compose.yaml` 的二进制 bind 改为 `light-media-server-0.58.166`。
- 回滚：恢复 compose 备份并 `docker compose up -d`；旧二进制
  `bin/light-media-server-0.58.165` 仍在。数据库全量回滚会丢失 12:45Z 之后的
  数据，仅在明确需要时使用。
