# 逐功能 ponytail 审计 · 第 6 轮（2026-12-21）

## 范围与基线

- 基线：`5f08daaa`（round 5）；未推送、未部署、未访问生产/真实凭据。
- 本轮：FR-07/08/11 完成准备任务入队时机修复；FR-19 插件剩余 owned fixtures 补齐与 ActualSDK 集成验证（第 5 轮 plugin 子代理失败后由 lead 直接完成）。
- 细目：`work/feature-audit/{core,plugin,lead}-round6.md`；状态见 `work/feature-audit/MAP.md`。

## 本轮修复（1 项产品）

### 完成准备任务提前入队（FR-07/08/11，P2）
- 问题：一次订阅检查选中多个下载时，第一个下载接受后立即入队 `subscription_completion_prepare`，即使同一修订仍有 `planned/submitting/reconcile_pending` 的选中 intent。完成准备会与后续选中下载竞争 claim，并可能观察到“部分已接受”的选择集；识别选集测试因此拿到 completion_prepare 而非第二个 download（第 5 轮只在测试中取消该任务）。
- 修复：`enqueueSubscriptionCompletionPreparationForTx` 入队前查询 `downloadhistory`（`state IN ('planned','submitting','reconcile_pending') AND record_kind='intent'` 且 subscription_id/revision 匹配）；有未结束选中 intent 时暂不入队，等最后一个下载接受或后续检查/失败路径再入队。查询利用 `ix_downloadhistory_state` 索引，旧修订 intent 不阻塞新修订。
- 测试：`TestSubscriptionRecognitionActualSelectionContextSurvivesRestartAndRecheck` 恢复原始 helper，并新增断言“第一个选中下载接受后、第二个 claim 前不得存在 completion_prepare，随后 claim 必须是 download”；修复前失败、修复后 PASS。质量批次/full-mode/OrdinaryCompletion/SubscriptionCompletion 均通过。

## 插件剩余 fixtures 验证（FR-19，无新缺陷）

- 构建 module v1-v4、second、clone（`OwnedModuleFixtureexact` v2）、catalog-event（`fixtureCatalogEvents=true`）、legacy-id（module fixture `AutoSignIn`）、frontend process v1/v2、dashboard multi/none、dashboard parameters zero/one/two/invalid、input/downloader-control 等。
- 插件宽组 `TestOriginal(Market.*|Catalog.*|Local.*|Frontend.*|Standard.*|DashboardMetadata.*|SystemVersion.*|GitHub.*|ArtifactRegistrationOrder.*|ArtifactUpgradeIsolation.*)`：**77.3s，全组通过**（首次仅缺 dashboard 变体，补齐后通过）。
- `TestOriginalMarketCatalog*` 4 项、`CatalogOpaque...`、`LegacyCatalogID...`、`LocalResourcePublication...`、`LocalMetadataPublication...`、`DashboardMetadata*`、`DashboardParametersActualWorker` 全部 PASS。
- 注意：legacy 测试需 pure SDK module fixture；standard base fixture 加 `AutoSignIn` 会因 base 能力与 pure 契约不匹配而被正确拒绝，非产品缺陷。fixtures 路径必须在非 symlink TMPDIR 下运行，否则 macOS `/var` 会触发 `unsafe root ancestor`，非产品缺陷。
- 未执行：命令/通知/聊天专用 owned workers；真实插件市场/浏览器。

## 验证

- `go test ./... -count=1` 退出码 0；`go vet ./...` 退出码 0。
- gated `internal/app` 宽订阅回归（`TestSubscription.*|TestOrdinary.*|TestAcquisition.*|TestDownloadWorkflow.*|TestImportPreflight.*|TestFNOS.*`）：**退出码 0**（42.5s）。
- 质量/识别/完成测试：PASS（9.1s / 16.4s）；`-race` 识别 + 质量批次 + fnOS 并发：PASS（81.7s）。
- 插件 fixtures 宽组：PASS（77.3s）。
- Linux arm64 `modernconly` 交叉编译通过，产物已清理；`work/feature-audit/fixtures`、`work/feature-audit/tmp` 已清理。
- 前端本轮无改动；`web/dist` 保持第 5 轮构建（`index-DqSyk7da.js`）。
- 未执行：完整 `internal/app` 全量套件、命令/通知/聊天专用 fixtures、真实 NAS/下载器/站点/浏览器、生产 profile。

## 下一轮候选

1. 命令/通知/聊天专用 owned fixtures 与 ActualSDK 测试。
2. 完成准备失败/取消路径故障注入（选中下载失败后是否仍能及时完成判定）；overwrite 测试旧表断言清理。
3. 插件元数据图片 SSRF（需产品/源码确认）、插件配置 GET 自身密钥 write-only。
4. 真实浏览器端到端 QA；其余自定义弹窗接入模态栈；`preparePhysicalDirectory` 自动 AllowedRoots 策略、未确认 download_review 生命周期、日志大列表窗口化。
5. 真实 NAS/fnOS 验证 fnOS 成功路径并发拒绝后的重试语义。

## ponytail 说明

- 本轮 1 项产品修复（完成准备入队时机）+ 1 组插件 fixtures 集成验证；修复直接消除了第 5 轮测试中的取消 workaround，并补了产品级断言。
- 风险：完成准备在选中下载失败/取消后的入队路径未做故障注入；插件剩余命令/通知/聊天专用 fixtures 未验证；无真实环境联调。
