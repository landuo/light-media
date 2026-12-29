# 整理/删除按 MoviePilot 语义解耦下载记录、归属与占位

日期：2026-12-29

## 背景

生产实例 0.58.172 中，下载目录没有启用目录规则时，下载完成后不会自动整理；从整理历史重试也失败，提示“下载已完成；此下载目录未配置启用的整理规则”。上一版修复已让手动整理和自动轮询不再因为缺少目录规则而失败，但整理历史重做/删除仍被下载记录、资产归属、发布收据、做种/占用占位等条件拦截。

用户明确要求：整理和删除只依据源文件、媒体文件和整理记录，按 MoviePilot 语义开发，不再把下载记录、归属快照或季集占位作为准入条件。

## MoviePilot 对照

- 手动整理（`internal/service/transfer_manual.go`）只使用源文件、识别后的媒体、目标路径与规则；没有 DownloadHistory、intent、占位、asset/managed_file、做种检查。历史重做通过 logid 清理该条历史自己的旧目标。
- 历史删除（`internal/service/transfer_service.go`、`transfer_history_delete.go`）只依据整理记录及记录中的源/目标路径。目标删除失败被忽略，源文件删除失败则保留记录。
- 本地目录监控（原版 `monitor/dispatcher.py`）由文件和稳定性事件驱动，不查下载任务或 DownloadHistory；下载器监控才以完成的任务和下载记录作为触发与身份线索。

## 实现

### 手动整理与整理历史重做

- 手动整理不再使用 `findDownloadImportRetry`/`DownloadRetry` 证明，不接管下载 intent，不写入或争用 `reservations`/`asset_slots`。
- 手动预览跳过资产槽位冲突与占位接管；自动整理仍保留下载记录用于触发与完成登记，但手动/本地目录规则的整理计划不依赖它们。
- 历史记录仍优先复用完整的资产/收据清理路径（共享目录、软链接、插件清理）；资产或收据缺失、失效时回退到历史记录中的源/目标路径，不因归属校验失败而拒绝重做。
- 重做目标与历史记录中的旧目标相同时允许替换，旧目标在提交前按记录清理；没有资产证据时使用记录路径清理。
- 手动整理、历史重做和本地目录监控产生的计划不绑定下载 intent；重做不会修改下载状态或订阅占位。

### 整理历史删除

- 删除只要求记录存在，并核对对话框携带的 `file_id`（防止旧页面误删已更新的执行）；不再要求 `HISTORY_FILE_UNMANAGED`、做种/运行中任务、源/目标快照、资产归属、发布收据或下载记录证明。
- 源文件和媒体库文件按记录路径删除。资产/收据路径完整时继续走原有清理（保留共享目录、软链接、隔离恢复、删除收据和下载删除事件）；该路径因归属或快照校验失败时，回退到记录路径直接删除。
- 目标删除失败忽略并继续删除记录；源文件删除失败返回错误并保留记录，符合 MoviePilot 语义。
- 保留根目录/一级路径保护、Blu-ray 目录识别、符号链接不跟随、空父目录清理，以及删除后对本地资产索引的非阻塞清理。
- 下载文件删除事件仍是后续下载器/bookkeeping 的尽力通知；通知失败不回滚已经完成的文件和历史删除。

### 本地目录规则

- `monitor_type=monitor` 的本地目录规则不再读取下载器任务/下载记录提示，不等待下载 intent 完成，也不接管下载占位；文件稳定且符合规则时直接按源文件与规则识别整理。
- `monitor_type=downloader` 仍以下载器任务作为触发和完成线索；下载记录不参与整理计划的目标/归属门槛。
- 移除了等待下载记录的延迟队列分支（`DIRECTORY_DOWNLOAD_PENDING`）。

## 保留的限制

- 整理目标仍必须位于已配置/用户在弹窗中确认的媒体库根路径内；目标文件冲突仍按覆盖策略处理。
- 手动整理仍以源文件识别和媒体类型/TMDB 身份为依据，不猜测写入。
- 自动下载完成流程继续保留下载记录用于下载触发、订阅状态和完成登记；这是下载流程自身的工作，不再作为手动整理、历史重做/删除和本地目录规则的准入门槛。
- 删除请求仍检查记录中的执行文件 ID；页面过期时要求刷新后重试，这是整理记录一致性校验，不涉及下载记录或资产归属。

## 验证

- `go build ./...`
- `go vet ./internal/app ./internal/download`
- 新增/更新测试：
  - `TestManualOrganizeIgnoresCompletedDownloadOwnership`
  - `TestManualOrganizeIgnoresMatchingRuleRootOwnership`
  - `TestCancelledManualOrganizeRetriesWithoutOwnership`
  - `TestFailedHistoryRetryIgnoresCompletedDownloadOwnership`
  - `TestDirectoryMonitorClaimsCompletedDownloadWithoutDownloadOwnership`
  - `TestDirectoryMonitorDoesNotWaitForDownloadingIntent`
  - `TestHistoryRedoWithoutAssetReplacesRecordedDestination`
  - `TestHistoryDeleteIgnoresOwnershipAndSnapshotChanges`
  - 更新 `TestHistoryBatchContinuesAfterMissingAndUnavailableRows`、`TestHistoryDeleteImportedStoredFileItems`、`TestHistoryDownloadFileDeletedAcceptedFactStillStrict`、`TestAuxiliaryHistoryTargetChangeAndColdDeletionRecovery`、`TestAuxiliaryHistoryDeletionChecksActivePlanForSameSource` 等旧限制断言。
- 回归：`work/no-restriction-regression8.log`（定向相关测试全部通过）、`work/no-restriction-race.log`（新解耦用例 `-race` 通过）及上述辅助历史用例定向运行通过。
- 说明：全量 `internal/app` 运行仍包含大量与本次改动无关的缺失外部 fixture 用例（HostDownloader/Original SDK、CategoryEditorStandard 等）；本次以定向相关套件与新增用例作为验收依据。

## 部署状态

- 代码提交：`bc40ce06`，已 fast-forward 合并到 `main` 并推送；`fix/organize-no-rule-download` 分支也已推送。
- 2026-12-29 21:15（Asia/Shanghai）已按 `0.58.173` / `nas-manual-bc40ce06` 部署到 NAS `light-media`，容器由 `6fa086f7` 重建为 `1c627f15`，旧二进制 `0.58.172` 保留。
- 部署后 `/healthz`：`status=ok, version=0.58.173, build=nas-manual-bc40ce06, automation=running, plugins_loaded=19, plugins_enabled=15, restarts=0`。
- 部署证据与回滚点见[部署报告](no-rule-organize-0.58.173-deployment-20261229.json)。
