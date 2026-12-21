# 逐功能 ponytail 审计 · 第 18 轮（2026-12-21）

## 范围与基线

- 基线：`baaf9061`（round 17）；未推送、未部署、未访问生产/真实凭据。
- 本轮：Subscriptions 编辑弹窗与更新详情弹窗接入动态共享焦点栈（FR-08，前端可访问性）。
- 细目：`work/feature-audit/lead-round18.md`；状态见 `work/feature-audit/MAP.md`。

## 本轮修复（1 项前端）

### Subscriptions 编辑/更新详情弹窗未接入共享焦点栈（FR-08，P2）
- `Subscriptions.vue` 是常驻页面组件，内部编辑弹窗与“更新详情”弹窗均条件渲染；编辑弹窗只有局部 `@keydown.esc="closeEditor"`（焦点不在 section 内不生效），更新详情无 Esc/焦点管理。
- 修复：编辑弹窗 `useDialogFocusWhen(() => Boolean(editing.value) && !multiSeason.value, closeEditor)`，根 section 增加 `ref="editorDialog"`/`tabindex="-1"`，移除局部 Esc 路径；`multiSeason` 打开时编辑弹窗不渲染，由 `MultiSeasonSubscribe` 自己的 `useDialogFocus` 接管。更新详情 `useDialogFocusWhen(() => Boolean(selectedEvent.value), ...)`，根 section 增加 `ref="eventDialog"`/`tabindex="-1"`。
- 测试：`modal-focus.test.mjs` 新增 Subscriptions 绑定/单 Esc 路径断言；`subscription-dialog.test.mjs` 加载器增加 `../features/modal-focus` mock，既有 SFC 交互用例继续通过。

## 验证

- 前端 `npm test`：**728 通过 / 0 失败**（+1）；`npm run check`、`npm run build` 通过；入口 `index-JDm0aCUa.js` 337.69 kB / gzip 113.65 kB；`web/dist` 已重建。
- `go test ./...` 退出码 0；`go vet ./...` 退出码 0。
- Linux arm64 `modernconly` 交叉编译通过，产物已清理。
- 未做真实浏览器 Subscriptions 编辑/更新详情弹窗端到端；未改后端。

## 下一轮候选

1. 剩余自定义弹窗：SiteManager（编辑/删除/统计）、FileManager（operation/scrape/recognition）、DirectoryPathPicker（已有局部键盘处理）。
2. 插件元数据图片 SSRF、配置 GET 自身密钥 write-only；完整 app 全量超时前序泄漏定位；真实浏览器 QA。

## ponytail 说明

- 本轮 1 项前端可访问性修复；复用 `useDialogFocusWhen`，未改后端/依赖。
- 风险：未做真实浏览器验证；SiteManager/FileManager 等多弹窗组件尚未接入。
