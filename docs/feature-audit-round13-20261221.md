# 逐功能 ponytail 审计 · 第 13 轮（2026-12-21）

## 范围与基线

- 基线：`02026e07`（round 12）；未推送、未部署、未访问生产/真实凭据。
- 本轮：修复下载器删除数据后 `retry_wait` 选中任务未取消；记录全量剩余失败。
- 细目：`work/feature-audit/lead-round13.md`；状态见 `work/feature-audit/MAP.md`。

## 本轮修复（1 项产品）

### 删除下载器选中任务数据后，关联 retry_wait 任务仍可重试（FR-09/FR-19/FR-20，P2）
- `originalHostDownloaderCancelDeleted` 在删除文件成功后标记 intent cancelled、清 reservations，但取消 jobs 的 SQL 只匹配 `state='queued'`；`retry_wait` 的选中任务仍保留，之后可能重试重新添加已删除任务。`TestHostDownloaderDeleteFilesActualSDKOwnedAndFailures/confirmed` 修复前 `selected-intent retry_wait 0`，期望 cancelled/0。
- 修复：选中 intent 关联的 `download`/`native_download` 任务取消条件改为 `state IN ('queued','retry_wait')`；仍只作用于精确 downloader/hash 选择，未关联/其他 hash 的 retry_wait 任务保留。
- 测试：`TestHostDownloaderDeleteFilesActualSDKOwnedAndFailures` 11 个子用例全部 PASS（修复前 confirmed 失败）；`-race` PASS。

## 全量剩余（r12-full-app.log，未重跑）

- 第 12 轮全量 15 分钟超时点：`TestOriginalHostMediaBangumiNativeFixedSource/bangumi_skip_id_and_missing`；本轮未排查。
- 第 12 轮超时前失败中，auth live（已对齐测试）、host media cache（已修 harness）、host downloader delete files（本轮修复）已处理；auth UI root/editable market 仍为测试环境配置。
- 完整 `internal/app` 全量仍未通过，不计为通过。

## 验证

- `go test ./...` 退出码 0；`go vet ./...` 退出码 0。
- gated host downloader delete/mutation/trackers + 软链历史删除：**退出码 0**（20.5s）。
- `-race` host downloader delete files：PASS（38.0s）。
- Linux arm64 `modernconly` 交叉编译通过，产物已清理。
- 临时 host fixture 已清理；前端业务代码本轮无改动。

## 下一轮候选

1. 排查 `TestOriginalHostMediaBangumiNativeFixedSource/bangumi_skip_id_and_missing` 超时；补齐 auth UI root/editable market 环境后重跑全量。
2. 插件元数据图片 SSRF、配置 GET 自身密钥 write-only；真实浏览器 QA；其余自定义弹窗。

## ponytail 说明

- 本轮 1 项产品修复（retry_wait 选中任务取消）+ 全量剩余记录；未把超时全量计为通过。
- 风险：完整 `internal/app` 全量仍超时；host media 固定源测试超时原因未定位；无真实环境联调。
