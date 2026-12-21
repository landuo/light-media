# 逐功能 ponytail 审计 · 第 17 轮（2026-12-21）

## 范围与基线

- 基线：`0cb1c4d7`（round 16）；未推送、未部署、未访问生产/真实凭据。
- 本轮：ReorganizeDialog 与嵌套媒体选择弹窗接入共享焦点/模态栈（FR-11，前端可访问性）。
- 细目：`work/feature-audit/lead-round17.md`；状态见 `work/feature-audit/MAP.md`。

## 本轮修复（1 项前端）

### ReorganizeDialog/媒体选择弹窗未接入共享焦点栈（FR-11，P2）
- 手动整理主弹窗（条件挂载）未接入 `useDialogFocus`：打开不聚焦、Tab 可逃出、Esc 不关闭/关闭后不恢复；嵌套“选择媒体信息”弹窗（同一组件内条件渲染）也无焦点/键盘处理。
- 修复：主弹窗 `useDialogFocus(close)`，根 `<section>` 增加 `ref="dialog"`/`tabindex="-1"`；媒体选择弹窗 `useDialogFocusWhen(() => picker.value, ...)`，根 `<section>` 增加 `ref="mediaDialog"`/`tabindex="-1"`。共享栈保证仅顶层响应 Esc/Tab，关闭后焦点回到触发按钮；`DirectoryPathPicker` 保持原有局部键盘处理，不重复响应。
- 测试：`modal-focus.test.mjs` 新增 ReorganizeDialog 绑定用例；`reorganize-dialog.test.mjs` 加载器增加 `../features/modal-focus` mock，既有 28 个真实 SFC 交互用例继续通过。

## 验证

- 前端 `npm test`：**727 通过 / 0 失败**（+1）；`npm run check`、`npm run build` 通过；入口 `index-CYvFhVnk.js` 337.69 kB / gzip 113.66 kB；`web/dist` 已重建。
- `go test ./...` 退出码 0；`go vet ./...` 退出码 0。
- Linux arm64 `modernconly` 交叉编译通过，产物已清理。
- 未做真实浏览器 ReorganizeDialog/媒体选择弹窗端到端；未改后端。

## 下一轮候选

1. 剩余自定义弹窗：SiteManager/Subscriptions（同一组件多弹窗，需拆分或条件 helper）、FileManager、DirectoryPathPicker。
2. 插件元数据图片 SSRF、配置 GET 自身密钥 write-only；完整 app 全量超时前序泄漏定位；真实浏览器 QA。

## ponytail 说明

- 本轮 1 项前端可访问性修复；复用既有 `useDialogFocus`/`useDialogFocusWhen`，未改后端/依赖。
- 风险：未做真实浏览器验证；SiteManager/Subscriptions 等同一组件多弹窗尚未接入。
