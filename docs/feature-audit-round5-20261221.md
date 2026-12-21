# 逐功能 ponytail 审计 · 第 5 轮（2026-12-21）

## 范围与基线

- 基线：`79013eed`（round 4）；未推送、未部署、未访问生产/真实凭据。
- 本轮：FR-13 fnOS 成功路径并发安全；FR-07/08/11 质量升级/采集/识别 Actual 测试真实跑通；前端模态栈与更多自定义弹窗焦点；插件剩余 owned fixtures 任务因执行异常未完成。
- 细目：`work/feature-audit/{backend,core,frontend,lead}-round5.md`、`frontend-round5.md`、`browser-round5/result.txt`；状态见 `work/feature-audit/MAP.md`。

## 本轮修复（3 项产品/测试修复 + 前端扩展）

### 1. fnOS 成功路径旧快照覆盖并发状态（P1，FR-13）
- `runFNOSSync` 成功路径（Scan 后写 ScanAt/Scope、Verify 后写 visible/GUID）仍用网络前 `asset` 快照。Scan/Verify 期间释放 `importMu`，并发 `checkAsset` 可把资产改为 `missing_pending/changed`，或另一同步发布 `visible`；旧快照会覆盖这些权威更新（错误路径已在第 3 轮修复）。
- 新增 `currentFNOSAsset`：网络调用后重读当前资产；已 `removed/missing_confirmed/superseded`、root/path/media 变化、State 不再是 present/external、ScrapeState 不再是 scraped/external 时返回 `REVIEW_ASSET`/`REVIEW_ASSET_CHANGED`，不写成功。成功写只更新本同步拥有的字段，保留并发 Error/状态/其他字段；错误 defer 也基于当前行，仅清理自己的 `scan_requested`。
- 新增测试：`TestFNOSSyncScanSuccessPreservesConcurrentMissingState`（Scan 阻塞时并发 missing_pending）、`TestFNOSSyncVerifySuccessPreservesConcurrentVisibleSync`（Verify 阻塞时并发 visible）；既有错误路径/设置/自动匹配通过。

### 2. 质量升级/采集/识别 Actual 测试与当前存储/队列契约对齐（FR-07/08/11，测试修复，无产品改动）
- fixture gate 打开后 3 个测试失败（pre-audit `97c26c94` 同样失败）：
  - 批次测试删除 `subscription_acquisition` 专用表、读取/篡改 `subscription_receipt` 专用表；拆表后 sealed 记录在 `plugin_record`（`ddb8d828`），专用表为空，所以“root 删除”和“receipt 篡改”未真正作用于当前记录。
  - Full-mode 测试统计 `subscription_receipt`（恒 0），而非 `plugin_record kind='subscription_quality_accepted'`。
  - 识别测试第一个选中下载接受后会合法入队 `subscription_completion_prepare`，下一次 claim 可能先拿到它；测试仅关注选集上下文/重启，helper 现取消该无关准备任务后再 claim 下一个 download。
- 测试更新后：质量批次 21 子用例、full-mode 4 子用例、识别 2 子用例全部 PASS；整组 `TestSubscriptionQualityActual*`/`RecognitionActual*`/`QualityBatch*`/`Acquisition*` 15.6s 通过。
- 未改产品代码；完成准备任务在多个选中下载间的队列优先级/入队时机留待按原版确认；`subscription_quality_overwrite_test.go` 仍有一处旧 `subscription_receipt` 恒 0 断言，记录未改。

### 3. 前端模态栈 + 3 个自定义弹窗（P2，FR-04/05/06/09）
- `features/modal-focus.ts` 新增 `createDialogFocusStack`：仅栈顶响应 Esc/Tab；嵌套关闭后焦点优先回原触发元素（仍在新顶层内），否则聚焦新顶层；最后关闭恢复页面原焦点；父先卸载/子后卸载也能恢复。
- 接入 `DownloadReview`、`AddDownloadDialog`（busy 禁止关闭）、`SiteResourceDialog`（active 子层打开时忽略外层关闭），累计 5 个自定义弹窗；`ReorganizeDialog` 因嵌套 picker/busy 层未接入，记录。
- 新增 3 个测试；Headless Chrome 使用真实转译 `modal-focus.ts` + Vue 浏览器构建验证：初始聚焦、Tab/Shift+Tab 回绕、嵌套 top-only Esc、逐层焦点恢复；证据 `work/feature-audit/browser-round5/result.txt`。

## 未完成

- **plugin round 5**：子代理异常终止，未构建剩余 owned fixtures、未跑 module/catalog/legacy/frontend/command/notice 等 ActualSDK 测试，无代码/报告；留待后续。
- 未执行真实 NAS/fnOS/下载器/站点/浏览器端到端、完整 `internal/app` 全量套件、生产 profile。

## 验证

- `go test ./... -count=1` 退出码 0；`go vet ./...` 退出码 0。
- gated `internal/app` 定向回归（fnOS 全套、质量/识别/采集 Actual、download review/FilterParams、library scan/import、目录事件、preview retention、短 hash、审计/导出/设置凭据；仅排除既有基线 `TestImportMoveDirectoryHistoryDeletesOnlyFrozenEmptySource`）：**退出码 0**（71.2s）。
  - 首跑包含两个 local repo 测试因未设置临时 `OWNED_STANDARD_FIXTURE_BINARY` 失败；该两用例第 4 轮已用真实 fixtures 通过，本轮不计为通过/失败依据。
- `-race`：fnOS 三个并发/错误路径 + 质量批次 + full-mode + 识别 **ok (96.4s)**。
- 前端 `npm test` **725 通过 / 0 失败**（+3），`npm run check`、`npm run build` 通过；入口 `index-DqSyk7da.js` 337.67 kB / gzip 113.65 kB；`web/dist` 已重建。
- Linux arm64 `modernconly` 交叉编译通过，产物已清理；临时 `work/feature-audit/tmp` 已清理。
- 未计为通过：plugin 剩余 fixtures/ActualSDK、完整 app 全量、真实环境联调；已知基线失败保持记录。

## 下一轮候选

1. 重跑 plugin 剩余 owned fixtures 验证（module V1/V2/V3、catalog event override、legacy id、frontend process、command/notice 等），修真实失败。
2. 完成准备任务在多个选中下载间的队列优先级/入队时机按 MoviePilot 原版确认；overwrite 测试旧表断言清理。
3. fnOS 成功路径并发拒绝后的任务/重试语义与真实 NAS 验证；插件元数据图片 SSRF、配置 GET 自身密钥 write-only。
4. 真实浏览器端到端 QA；其余自定义弹窗接入模态栈。
5. `preparePhysicalDirectory` 自动 AllowedRoots 策略、未确认 download_review 生命周期、日志大列表窗口化等产品/设计项。

## ponytail 说明

- 本轮 2 项产品修复（fnOS 并发、前端模态栈/弹窗）+ 1 组测试契约修复；质量/识别 Actual 测试首次真正跑通，未发现新的产品逻辑缺陷（失败均源于测试仍使用拆表前专用表/未预期完成准备任务）。
- 风险：fnOS 成功路径在并发变化时会返回 `REVIEW_ASSET*` 错误（需下次检查/同步恢复）；完成准备任务顺序未改产品；前端模态栈仅覆盖 5 个自定义弹窗，Headless 验证是 helper + Vue 生命周期而非真实后端业务弹窗；plugin 剩余集成验证本轮未做。
