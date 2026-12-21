# 逐功能 ponytail 审计 · 第 16 轮（2026-12-21）

## 范围与基线

- 基线：`b54da7af`（round 15）；未推送、未部署、未访问生产/真实凭据。
- 本轮：PathPicker 动态弹窗接入共享焦点/模态栈（FR-11，前端可访问性）。
- 细目：`work/feature-audit/lead-round16.md`；状态见 `work/feature-audit/MAP.md`。

## 本轮修复（1 项前端）

### PathPicker 目录选择弹窗未接入共享焦点栈（FR-11，P2）
- `PathPicker` 通过 Teleport 条件渲染弹窗在同一组件内；现有 `useDialogFocus` 只在组件挂载时入栈，无法直接覆盖条件渲染弹窗，导致打开后不聚焦、Tab 可逃出、Esc 无关闭、关闭后不恢复触发元素。
- 修复：`modal-focus.ts` 新增 `useDialogFocusWhen(open, close)`——仅 `open()` 为 true 时入共享栈并监听 document keydown，nextTick 后绑定实际容器并聚焦；关闭/卸载时出栈、移除监听、恢复原焦点；复用既有模态栈/纯 helper，无新依赖。`PathPicker` 使用该 helper，根 `<section>` 增加 `ref="dialog"`、`tabindex="-1"`。
- 测试：`web/tests/modal-focus.test.mjs` 新增 PathPicker 源码绑定用例。

## 验证

- 前端 `npm test`：**726 通过 / 0 失败**（+1）；`npm run check`、`npm run build` 通过；入口 `index-aHHa15XM.js` 337.68 kB / gzip 113.66 kB；`web/dist` 已重建。
- `go test ./...` 退出码 0；`go vet ./...` 退出码 0。
- Linux arm64 `modernconly` 交叉编译通过，产物已清理。
- 未做真实浏览器 PathPicker 弹窗端到端；未改后端。

## 下一轮候选

1. 剩余自定义弹窗：SiteManager/Subscriptions（同一组件多弹窗需拆分或条件 helper）、FileManager、ReorganizeDialog、DirectoryPathPicker。
2. 插件元数据图片 SSRF、配置 GET 自身密钥 write-only；完整 app 全量超时前序泄漏定位；真实浏览器 QA。

## ponytail 说明

- 本轮 1 项前端可访问性修复；新增一个最小动态 helper 复用既有栈，未改后端/依赖。
- 风险：未做真实浏览器验证；同一组件多弹窗场景尚未接入，SiteManager/Subscriptions 等仍需拆分或逐个条件 helper。
