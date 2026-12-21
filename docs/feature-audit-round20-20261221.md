# 逐功能 ponytail 审计 · 第 20 轮（2026-12-21）

## 范围与基线

- 基线：`6b1caa8b`（round 19）；未推送、未部署、未访问生产/真实凭据。
- 本轮：FileManager 操作/刮削/识别弹窗接入动态共享焦点栈（FR-11，前端可访问性）。
- 细目：`work/feature-audit/lead-round20.md`；状态见 `work/feature-audit/MAP.md`。

## 本轮修复（1 项前端）

### FileManager 三个自定义弹窗未接入共享焦点栈（FR-11，P2）
- 文件管理页条件渲染的“新建/重命名/删除操作”“确认刮削”“识别结果”弹窗均未接入共享焦点栈：打开不聚焦、Tab 可逃出、Esc 无关闭、关闭后不恢复触发元素。
- 修复：新增 `closeOperation()`（`!operationBusy`）、`closeScrape()`（`!scrapeBusy`）、`closeRecognition()`；三个弹窗使用 `useDialogFocusWhen`；根节点增加 `ref="operationDialog"`/`ref="scrapeDialog"`/`ref="recognitionDialog"`、`tabindex="-1"`；backdrop/关闭/取消按钮统一走 close，保留 operation/scrape/recognition 既有逻辑与 busy guard。
- 测试：`modal-focus.test.mjs` 新增 FileManager 绑定与 closeOperation guard 断言；`file-selection.test.mjs`/`file-tree-lifecycle.test.mjs` 加载器增加 `../features/modal-focus` mock，既有 FileManager SFC 用例继续通过。

## 验证

- 前端 `npm test`：**730 通过 / 0 失败**（+1）；`npm run check`、`npm run build` 通过；入口 `index-tXS3XDDT.js` 337.69 kB / gzip 113.65 kB；`web/dist` 已重建。
- `go test ./...` 退出码 0；`go vet ./...` 退出码 0。
- Linux arm64 `modernconly` 交叉编译通过，产物已清理。
- 未做真实浏览器 FileManager 弹窗端到端；未改后端。

## 下一轮候选

1. DirectoryPathPicker 已有局部键盘处理，可评估是否迁入共享栈；剩余其它自定义弹窗盘点。
2. 插件元数据图片 SSRF、配置 GET 自身密钥 write-only；完整 app 全量超时前序泄漏定位；真实浏览器 QA。

## ponytail 说明

- 本轮 1 项前端可访问性修复；复用 `useDialogFocusWhen`，未改后端/依赖。
- 风险：未做真实浏览器验证；DirectoryPathPicker 仍为局部键盘实现。
