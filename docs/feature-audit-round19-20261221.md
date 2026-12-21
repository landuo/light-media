# 逐功能 ponytail 审计 · 第 19 轮（2026-12-21）

## 范围与基线

- 基线：`54a20275`（round 18）；未推送、未部署、未访问生产/真实凭据。
- 本轮：SiteManager 编辑/删除/统计弹窗接入动态共享焦点栈（FR-04，前端可访问性）。
- 细目：`work/feature-audit/lead-round19.md`；状态见 `work/feature-audit/MAP.md`。

## 本轮修复（1 项前端）

### SiteManager 三个自定义弹窗未接入共享焦点栈（FR-04，P2）
- `SiteManager.vue` 是常驻页面组件，编辑站点 form、删除确认、站点统计三个条件渲染 `role="dialog"` 均未接入共享焦点栈；打开不聚焦、Tab 可逃出、Esc 无关闭、关闭后不恢复触发元素。
- 修复：新增 `closeEditor()`（`!saving`）、`closeDelete()`（`!working`）、`closeStatistics()`；三个弹窗分别使用 `useDialogFocusWhen(() => Boolean(editing/deleting/statistics), closeX)`；根节点增加 `ref="editorDialog"`/`ref="deleteDialog"`/`ref="statisticsDialog"`、`tabindex="-1"`；backdrop/关闭/取消按钮统一调用对应 close，保留保存/删除/统计逻辑与 busy guard。
- 测试：`modal-focus.test.mjs` 新增 SiteManager 绑定与 closeEditor guard 断言；`site-management.test.mjs` 的 modal-focus mock 增加 `useDialogFocusWhen`，既有 SFC 用例继续通过。

## 验证

- 前端 `npm test`：**729 通过 / 0 失败**（+1）；`npm run check`、`npm run build` 通过；入口 `index-Bftyo-B6.js` 337.69 kB / gzip 113.65 kB；`web/dist` 已重建。
- `go test ./...` 退出码 0；`go vet ./...` 退出码 0。
- Linux arm64 `modernconly` 交叉编译通过，产物已清理。
- 未做真实浏览器 SiteManager 弹窗端到端；未改后端。

## 下一轮候选

1. 剩余 FileManager（operation/scrape/recognition）与 DirectoryPathPicker 的焦点栈接入评估。
2. 插件元数据图片 SSRF、配置 GET 自身密钥 write-only；完整 app 全量超时前序泄漏定位；真实浏览器 QA。

## ponytail 说明

- 本轮 1 项前端可访问性修复；复用 `useDialogFocusWhen`，未改后端/依赖。
- 风险：未做真实浏览器验证；FileManager 多弹窗组件尚未接入。
