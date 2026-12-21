# 逐功能 ponytail 审计 · 第 7 轮（2026-12-21）

## 范围与基线

- 基线：`76750baf`（round 6）；未推送、未部署、未访问生产/真实凭据。
- 本轮：目录规则保存的 Settings 缓存污染修复；按 `testdata/go-regression-fixtures.json` 构建全部可用 owned fixtures 并尝试完整 `internal/app` 全量（超时，未计为通过）。
- 细目：`work/feature-audit/lead-round7.md`；全量日志 `work/feature-audit/r7-full-app.log`；状态见 `work/feature-audit/MAP.md`。

## 本轮修复（1 项产品）

### 失败的目录规则保存污染共享 Settings 缓存（FR-11/FR-16，P2）
- `a.Settings()` 为浅拷贝，`Directories`/`AllowedRoots` 与缓存共享底层数组。`saveManagedDirectory` 在 `saveSettings` 前执行 `c.Directories[index] = in`；若保存因 ctx 取消/校验/DB 失败，缓存中目录规则已是未保存值（与第 1 轮站点保存修复同类）。
- 修复：`saveManagedDirectory` 修改前 clone `c.Directories`；`preparePhysicalDirectory` 的 `AllowedRoots` append 改为 clone 后 append。
- 测试：扩展 `TestCachedSettingsUnaffectedByFailedSiteSavePaths`（保存合法目录规则→取消上下文保存改名规则→缓存不变）。**去掉 clone 时测试失败（Name=must-not-leak），恢复后 PASS**。

## 全量 fixtures 尝试（未作为通过）

- 从 `testdata/go-regression-fixtures.json` 构建 107/109 个 env 制品；9 个因源命令不存在未构建（`plugin-uninstall`、`mp-server-status`、`auto-sign-in`、`owned-stop-order`）。
- 全部可用 fixtures 下 `go test ./internal/app` 全量 **15 分钟超时**（卡在 `TestOriginalHostBusinessMediaExtensionsStartupSnapshotAndLiveAPI`），**不是通过**。
- 超时前失败分类（未逐一修复）：
  - 已知基线：`TestImportMoveDirectoryHistoryDeletesOnlyFrozenEmptySource`。
  - 既有陈旧测试：`TestTransferHistoryDeletionKeepsChangedSourceAfterDeletingTarget`（pre-audit `97c26c94` 同样失败；测试期望先删 target 再因 source 变化失败，当前实现先预检 source 保留 target；需按产品语义确认）。
  - 夹具/环境相关：`TestPluginAuthProductionCLI`、`TestPluginModuleProductionProcessLifecycle`、`TestOriginalAuthLiveDeclarationStillRequiresDisplayMetadata`、site cache/deleted、history softlink、多个 Host downloader/storage/media/message cold worker 测试，及超时点；未确认是否产品缺陷，不计为通过。

## 验证

- `go test ./...` 退出码 0；`go vet ./...` 退出码 0。
- gated 目录/导入/缓存回归（排除既有基线 `TestImportMoveDirectoryHistoryDeletesOnlyFrozenEmptySource`）：**退出码 0**（67.9s）。
- `-race` 缓存/目录事件用例：PASS（8.6s）。
- Linux arm64 `modernconly` 交叉编译通过，产物已清理。
- 前端本轮无改动；插件本轮未改代码；临时 fixtures/tmp 已清理。

## 下一轮候选

1. 按产品语义处理 `TestTransferHistoryDeletionKeepsChangedSourceAfterDeletingTarget`；全量 fixtures 失败项逐一分类（尤其 host cold worker 与 site cache 失败是否真实缺陷）。
2. 排查全量超时点（HostBusinessMediaExtensionsStartupSnapshotAndLiveAPI）；完整 app 全量跑通。
3. 命令/通知/聊天专用 fixtures；插件元数据图片 SSRF/配置密钥 write-only；真实浏览器 QA；其余自定义弹窗。

## ponytail 说明

- 本轮 1 项产品修复（目录保存缓存污染）+ 全量 fixtures 尝试；没有把超时/夹具失败计为通过。
- 风险：完整 `internal/app` 全量仍超时且有多项未分类失败；`TestTransferHistoryDeletion...` 语义需确认；无真实环境联调。
