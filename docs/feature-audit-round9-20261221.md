# 逐功能 ponytail 审计 · 第 9 轮（2026-12-21）

## 范围与基线

- 基线：`c5fc7792`（round 8）；未推送、未部署、未访问生产/真实凭据。
- 本轮：站点 key 变更/删除清除冷却缓存修复；全量 fixtures 失败分类。
- 细目：`work/feature-audit/lead-round9.md`；状态见 `work/feature-audit/MAP.md`。

## 本轮修复（1 项产品）

### 站点变更或删除后旧冷却缓存仍生效（FR-04/FR-19，P2）
- 站点 UA/Cookie/地址等 managed key 变化时只删 `site_state`，未删 `site_cooldown`；删除站点时也只清 `site_state`/统计/图标。旧 15 分钟自动搜索冷却继续阻塞新配置或已删除站点。
- 修复：`runtime.go` 的 site key 变化清理与 `native_site_identity.go` 的站点删除清理均增加 `DELETE FROM site_cooldown WHERE id=?`（同一事务）。
- 测试：既有 `TestSiteUserAgentChangeClearsAuthenticationCooldown` 修复前失败、修复后 PASS；新增 `TestManagedSiteDeletionClearsAuthenticationCooldown` PASS；`TestOriginalSiteCacheDomainAndClearFixedSource` 继续 PASS。

## 全量失败分类（未改产品）

- Host downloader/storage/media/message/business 的 cold worker missing：`newTestApp` 在当前进程设置 `pluginBuiltinDisabled=true`，但冷启动 `New()` 使用默认内置模式；外部 host fixtures 是 external worker，冷启动按内置模式只加载 compiled catalog。属于测试 harness；全局 `LIGHT_MEDIA_PLUGIN_BUILTIN=off` 会破坏内置插件测试（已验证），未改。
- `TestPluginAuthProductionCLI`：缺 `PLUGIN_PROCESS_AUTH_UI_ROOT`；`TestPluginModuleProductionProcessLifecycle`：缺 `PLUGIN_PROCESS_EDITABLE_MARKET=true`；均为测试环境配置。
- `TestOriginalHistorySoftlinkDeleteActualSDK`：provider FileItem 与 frozen 的 path/modify_time 差异，未定位；未改。
- 完整 `internal/app` 全量仍未重跑（沿用第 7 轮 15 分钟超时，不计为通过）。

## 验证

- `go test ./...` 退出码 0；`go vet ./...` 退出码 0。
- gated 站点冷却/站点缓存/历史删除/导入目录历史：**退出码 0**（7.0s）。
- `-race` 上述相关用例：PASS（45.0s）。
- Linux arm64 `modernconly` 交叉编译通过，产物已清理。
- 前端/插件业务代码本轮无改动；临时 host fixture 已清理。

## 下一轮候选

1. Host 测试冷启动 external 模式 harness 修复；`TestOriginalHistorySoftlinkDeleteActualSDK` 定位。
2. 重跑完整 app 全量；插件元数据图片 SSRF、配置 GET 自身密钥 write-only；真实浏览器 QA；其余自定义弹窗。

## ponytail 说明

- 本轮 1 项产品修复（站点冷却缓存清理）+ 全量失败分类；未把测试环境问题当产品缺陷，也没有把超时全量计为通过。
- 风险：完整 `internal/app` 全量仍超时且多项未分类；站点冷却清理未做真实站点/搜索端到端验证。
