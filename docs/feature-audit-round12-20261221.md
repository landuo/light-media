# 逐功能 ponytail 审计 · 第 12 轮（2026-12-21）

## 范围与基线

- 基线：`c246de08`（round 11）；未推送、未部署、未访问生产/真实凭据。
- 本轮：重跑完整 `internal/app` 全量（继续收敛）；auth live provider 测试与 live display-name 设计对齐；host media cache 冷启动 harness 修复。
- 细目：`work/feature-audit/lead-round12.md`；全量日志 `work/feature-audit/r12-full-app.log`；状态见 `work/feature-audit/MAP.md`。

## 本轮改动（测试/契约对齐，无产品行为改动）

### Auth live provider 测试对齐
- `originalDisplayName` 对非 clone 且仍加载对象直接返回 manifest 名称（`0e192d26` 的优化；`TestLoadedPluginDisplayNamesReadOnlyCloneMetadata` 要求 reader 被占用时也可读），而旧 `TestOriginalAuthLiveDeclarationStillRequiresDisplayMetadata` 在 drop `plugin_instance_metadata` 后要求读取失败，契约冲突。
- 改为 `TestOriginalAuthLiveDeclarationUsesLiveNameWithoutMetadata`：drop 元数据表后 live provider 仍以 live manifest/声明名称返回、`plugin_id=OwnedAuth`；skipped declarations 测试保持“不读 metadata”。两个测试 PASS。

### Host media cache 冷启动 harness
- `plugin_original_host_media_cache_sdk_test.go` 两处冷启动 `New()` 后补 `pluginBuiltinDisabled = true`；`TestOriginalHostMediaNativeCacheActualSDKCloneAndColdRecovery` 由 `cold worker did not load` 转为 PASS（`-race` PASS）。

## 全量 `internal/app` 重跑（r12-full-app.log）

- 全部可用 fixtures（107/109；9 个 env 源命令不存在）下完整 app：**15 分钟超时**，卡在 `TestOriginalHostMediaBangumiNativeFixedSource/bangumi_skip_id_and_missing`；较第 7 轮超时点推进，第 11 轮 host 冷启动修复生效。
- 超时前失败：
  - `TestPluginAuthProductionCLI`：缺 `PLUGIN_PROCESS_AUTH_UI_ROOT`（环境）。
  - `TestPluginModuleProductionProcessLifecycle`：缺 `PLUGIN_PROCESS_EDITABLE_MARKET=true`（环境）。
  - `TestOriginalAuthLiveDeclarationStillRequiresDisplayMetadata`：本轮已对齐测试（该次运行使用旧测试）。
  - `TestHostDownloaderDeleteFilesActualSDKOwnedAndFailures/confirmed`：selected-intent job 仍为 `retry_wait` 而非 `cancelled`；未定位产品/测试，记录未改。
  - `TestOriginalHostMediaNativeCacheActualSDKCloneAndColdRecovery`：本轮已修 harness。
- 完整 app 全量仍未通过，不计为通过。

## 验证

- `go test ./...` 退出码 0；`go vet ./...` 退出码 0。
- gated auth live/skipped + host media cache + host business history：**退出码 0**（4.9s）。
- `-race` host media cache 冷启动：PASS（9.7s）。
- Linux arm64 `modernconly` 交叉编译通过，产物已清理。
- 临时 fixtures 已清理；前端/插件业务代码本轮无改动。

## 下一轮候选

1. 定位 `TestHostDownloaderDeleteFiles.../confirmed` 的 selected-intent 取消状态（产品或测试）；排查 `TestOriginalHostMediaBangumiNativeFixedSource/bangumi_skip_id_and_missing` 超时。
2. 补齐测试环境（auth UI root、editable market）后重跑全量；插件元数据图片 SSRF、配置 GET 自身密钥 write-only；真实浏览器 QA；其余自定义弹窗。

## ponytail 说明

- 本轮 2 处测试/契约对齐 + 全量重跑；没有把超时全量计为通过，也没有改产品默认内置/名称语义。
- 风险：完整 `internal/app` 全量仍超时，host downloader selected-intent 状态未定位；无真实环境联调。
