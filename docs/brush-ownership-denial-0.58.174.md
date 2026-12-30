# 刷流归属拒绝隔离与重复告警收敛（0.58.174，2026-12-31）

## 问题

Ubits 刷流任务连续出现「刷流检查 - Ubits 执行失败」「促销到期检查 - Ubits 执行失败」等系统消息。通知中心 100 条里 98 条来自 Ubits 刷流：51 条检查失败、35 条促销到期失败、12 条刷新失败。

根因不是 Ubits 站点不可达，而是任务里混入了一个旧种子：`The River Wild 1994 UHD BluRay ...-UBits`（hash `a304e08f...`，旧目录 `/brushflow`，只带 `刷流` 标签，缺 `刷流-f2648c9f` 与 `已整理`）。它没有当前刷流实例的归属凭据，宿主的归属校验在整批删除/重新汇报前拒绝该批次。插件随后每轮把同一批约 50 个满足删除条件的种子再次提交，全部失败；每次失败由调度器写一条系统消息，形成重复告警。

## 修复

- 内置 BrushFlow 在宿主返回归属拒绝时按单 Hash 重试，而不是让一个无法证明归属的旧种子阻塞整批。已证明归属的种子照常删除；被拒绝的种子记录 `ownership_unverified`，继续保留在任务和下载器中，但不再进入删除、促销保护、促销时钟或全局动态删种候选。
- 归属拒绝不再作为定时服务的错误返回，因此同一失败不会每轮触发系统消息；运行报告增加 `ownership_skipped_count`，日志只记录一次跳过原因。
- 补齐 `已整理`、`刷流`、`刷流-<任务ID>` 三个标签后，下一次检查会自动清除跳过标记并重新尝试；未补齐时最多每 6 小时重试一次，避免外部修复被永久隐藏。
- 宿主 `APIError` 通过 `HostErrorCode()` 向进程内内置插件暴露稳定的能力错误码；BrushFlow 同时识别宿主错误与 worker 协议错误。未放宽宿主的整批归属校验，混合批次仍由宿主拒绝。

## 验证

- `go test ./builtinplugins/... -count=1`：通过（含 BrushFlow 全部测试）。
- `go test ./internal/app -run 'TestBrush' -count=1`（带夹具环境）：通过。
- `go test ./internal/app -run 'TestBrushFlowLegacyOwnershipThroughHostDaemon|TestBrushFlowStaleOwnerReceiptIsReplacedByVerifiedLegacyEvidence' -count=1`（带夹具环境）：通过。
- `go test ./builtinplugins/plugins/brushflowlanduo -run 'TestOwnership' -count=1 -v`：通过；覆盖整批拒绝后的单 Hash 隔离、后续检查不再重试、标签修复后重新删除、错误码识别。
- `go build ./...`、`go vet ./internal/app ./builtinplugins/plugins/brushflowlanduo`：通过。
- 部署后 `/healthz`：`status=ok, version=0.58.174, build=nas-manual-ee6d3418, automation=running, plugins_loaded=19, plugins_enabled=15, restarts=0`。
- 部署后 Ubits 01:57:49（CST）检查：`success=true, result=completed, active_count=5, error=null`；部署后日志未出现 `可靠归属` 或 `service_failed`。

部署前该旧种子已从 Ubits 任务/下载器清理，剩余批次在 01:20 成功删除；因此本次生产验证覆盖新版本健康、插件加载和部署后的正常检查，未在生产环境重新注入归属异常。归属隔离路径由上述单测和宿主集成用例覆盖。

## 未包含

Ubits 刷新阶段偶发的 `context deadline exceeded`（拉取站点材料超时）和一次 `invalid brush addition outcome` 是独立问题，本次未修改；它们仍可能产生少量「刷流刷新」失败。系统消息只保存在页面内存中，处理完成后刷新页面即可清除旧列表。

部署记录见 [brush-ownership-denial-0.58.174-deployment-20261231.json](brush-ownership-denial-0.58.174-deployment-20261231.json)。
