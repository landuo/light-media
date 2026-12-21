# 逐功能 ponytail 审计 · 第 15 轮（2026-12-21）

## 范围与基线

- 基线：`9e9f017e`（round 14）；未推送、未部署、未访问生产/真实凭据。
- 本轮：多季订阅弹窗接入共享焦点/模态栈（FR-08，前端可访问性）。
- 细目：`work/feature-audit/lead-round15.md`；状态见 `work/feature-audit/MAP.md`。

## 本轮修复（1 项前端）

### 多季订阅弹窗未接入共享焦点/模态栈（FR-08，P2）
- `MultiSeasonSubscribe.vue` 是自定义 `role="dialog"`，此前未接入 `useDialogFocus`：不聚焦容器、Tab 可逃出、Esc 无关闭、关闭后不恢复焦点；关闭按钮直接 `emit('close', completed > 0)`，运行中仅靠 disabled。
- 修复：`useDialogFocus(close)`；`close()` 在 `running` 时忽略关闭，否则 `emit('close', completed.value > 0)`；根 `<section>` 增加 `ref="dialog"`、`tabindex="-1"`；关闭/底部按钮统一调用 `close`。保留逐季提交、重试、运行中禁用与结果提示语义。
- 测试：`web/tests/modal-focus.test.mjs` 共享焦点栈用例加入 `MultiSeasonSubscribe.vue` 绑定与 running guard 断言，并确认无直接 `emit('close', completed > 0)`。

## 验证

- 前端 `npm test`：**725 pass / 0 fail**；`npm run check`、`npm run build` 通过；入口 `index-BlQJDMdV.js` 337.68 kB / gzip 113.65 kB；`web/dist` 已重建。
- `go test ./...` 退出码 0；`go vet ./...` 退出码 0。
- Linux arm64 `modernconly` 交叉编译通过，产物已清理。
- 未做真实浏览器多季弹窗端到端；本轮未改后端。

## 下一轮候选

1. 剩余自定义弹窗（SiteManager、Subscriptions、FileManager、PathPicker/DirectoryPathPicker、ReorganizeDialog）接入模态栈，逐个处理嵌套/busy 语义。
2. 插件元数据图片 SSRF、配置 GET 自身密钥 write-only；完整 app 全量超时前序泄漏定位；真实浏览器 QA。

## ponytail 说明

- 本轮 1 项前端可访问性修复；复用既有 `useDialogFocus`/模态栈，未引入新依赖。
- 风险：未做真实浏览器多季弹窗验证；多季弹窗与 Vuetify/其他弹窗叠加时仍按现有 5 个已接入弹窗的栈语义处理，未覆盖未接入弹窗。
