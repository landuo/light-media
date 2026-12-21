# 逐功能 ponytail 审计 · 第 11 轮（2026-12-21）

## 范围与基线

- 基线：`8c1c5695`（round 10）；未推送、未部署、未访问生产/真实凭据。
- 本轮：修复 host external-worker 冷启动测试 harness；补充 `TestOriginalAuthLiveDeclaration...` 契约冲突记录。
- 细目：`work/feature-audit/lead-round11.md`；状态见 `work/feature-audit/MAP.md`。

## 本轮修复（测试 harness，无产品行为改动）

### Host external-worker 冷启动测试未继承 external 模式
- `newTestApp` 只在当前进程设置 `pluginBuiltinDisabled=true`；测试直接 `New(Options{DataDir: dir})` 的冷启动使用默认内置模式，只加载 compiled catalog，外部 host fixture 不启动，导致多组 `cold worker missing` 失败（第 7 轮全量超时点之一）。
- 修复：9 个 host 测试文件的冷启动 `New()` 后显式设置 `pluginBuiltinDisabled=true`，声明验证 external worker 路径。未改产品默认内置行为，也未全局设置 `LIGHT_MEDIA_PLUGIN_BUILTIN=off`（已验证会破坏内置插件测试）。
- 结果：5 个此前失败的 host 冷启动用例在 fixtures 下 7.1s 通过，含第 7 轮全量超时点 `TestOriginalHostBusinessMediaExtensionsStartupSnapshotAndLiveAPI`；`-race` host history 通过（8.1s）。

## 其他记录（未改）

- `TestOriginalAuthLiveDeclarationStillRequiresDisplayMetadata` 失败：`originalDisplayName` 对非 clone 且仍加载对象直接返回 manifest 名称（`plugin_original_identity_test.go` 要求 reader 占用时也可读），该测试却在 drop `plugin_instance_metadata` 后要求失败；契约冲突需按产品/原版语义决定，本轮未改。
- 完整 `internal/app` 全量 15 分钟超时未重跑；本轮只验证 host 冷启动子集。

## 验证

- `go test ./...` 退出码 0；`go vet ./...` 退出码 0。
- gated host 冷启动子集：**退出码 0**（7.1s）。
- `-race` host history 冷启动：PASS（8.1s）。
- Linux arm64 `modernconly` 交叉编译通过，产物已清理。
- 临时 host fixtures 已清理；前端/插件业务代码本轮无改动。

## 下一轮候选

1. 重跑完整 `internal/app` 全量（超时点已修复，观察剩余失败）。
2. 处理 `TestOriginalAuthLiveDeclaration...` 与 display-name 优化的契约冲突。
3. 插件元数据图片 SSRF、配置 GET 自身密钥 write-only；真实浏览器 QA；其余自定义弹窗。

## ponytail 说明

- 本轮只改测试 harness，不改产品默认内置模式；清理了此前多组 host 冷启动失败与全量超时点。
- 风险：完整 app 全量仍待重跑；auth 声明契约冲突未决；无真实环境联调。
