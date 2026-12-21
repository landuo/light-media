# 逐功能 ponytail 审计 · 第 14 轮（2026-12-21）

## 范围与基线

- 基线：`ef298241`（round 13）；未推送、未部署、未访问生产/真实凭据。
- 本轮：验证第 12 轮全量剩余失败的环境原因（auth/plugin 生产流程、host media 固定源超时），无产品代码改动。
- 细目：`work/feature-audit/lead-round14.md`；状态见 `work/feature-audit/MAP.md`。

## 本轮结论（无产品代码改动）

- **Auth 生产流程**：`TestPluginAuthProductionCLI` 失败因缺 `PLUGIN_PROCESS_AUTH_UI_ROOT`（及正确 env `OWNED_AUTH_PROCESS_BINARY`）；补齐后 **PASS (2.87s)**，验证 HMAC/ticket/Cookie、重放/并发 once、provider-disable、source/clone PID 隔离等，无真实身份服务。
- **Plugin 生产流程**：`TestPluginModuleProductionProcessLifecycle` 失败因缺 `PLUGIN_PROCESS_EDITABLE_MARKET=true`（带 `PLUGIN_MARKET` env 时 PUT markets 按设计拒绝）；补齐后 **PASS (6.62s)**，验证生产 market 元数据、重启持久化、失败缓存/历史恢复、制品获取/重启/clone 隔离。
- **Host media 固定源超时**：`TestOriginalHostMediaBangumiNativeFixedSource/bangumi_skip_id_and_missing` 单独运行 **PASS (0.13s)**；不是该用例产品逻辑 hang，更像全量顺序中的测试隔离/资源/DB 连接泄漏（超时栈显示 SQLite 调用）；未定位前序用例，未改。

## 验证

- `go test ./...` 退出码 0；`go vet ./...` 退出码 0。
- 定向：auth 生产流程 PASS；plugin 生产流程 PASS；host media bangumi 固定源 PASS。
- 完整 `internal/app` 全量仍未通过（r12 超时；本轮未重跑），不计为通过。
- 前端/插件业务代码无改动；临时 fixtures 已清理。

## 下一轮候选

1. 定位全量顺序下 host media 固定源超时的前序测试/泄漏（SQLite 连接/全局 transport）。
2. 插件元数据图片 SSRF、配置 GET 自身密钥 write-only；真实浏览器端到端 QA；其余自定义弹窗接入模态栈。

## ponytail 说明

- 本轮无产品代码改动，只做环境验证；确认 auth/plugin 生产流程失败是测试环境而非产品缺陷，host media 超时单测可过。
- 风险：完整 `internal/app` 全量仍超时且原因未定位；无真实环境联调。
