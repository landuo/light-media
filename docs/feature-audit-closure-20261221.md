# 逐功能 ponytail 审计 · 收尾（2026-12-21）

## 结论

`使用ponytail逐功能对代码进行审计，继续优化项目代码` 已完成 20 轮审计与修复（round 1–20，另含 round 14 环境验证、round 21 收尾）。全部 21 个功能域已至少走查一次并记录于 `work/feature-audit/MAP.md`；高置信、可测的小缺陷已修复；剩余项为需要产品/原版语义确认、真实环境联调或较大改造的条目，列于下方。

- 最新提交：`eb80b8b1`（round 20）。
- 逐轮记录：`docs/feature-audit-round{1..20}-20261221.md`；细目：`work/feature-audit/*-round*.md`。
- 未推送、未部署、未访问生产/真实凭据。

## 主要修复（按主题）

- **安全/凭据**：`/api/settings` 不再返回 write-only GitHub Token；`/api/plugins/markets` 只回 `_set`；站点凭据导出增加审计；站点更新/删除清理 `site_cooldown` 冷却缓存；站点更新事件清理改查 `site_cooldown`（不再误读写 `site_state`）。
- **状态一致性/并发**：NFO 无效 `tvshow.nfo` 停止祖先搜索；fnOS 同步错误/成功路径重读当前权威资产；完成准备等待选中下载全部有结果；下载器删除数据后取消 `retry_wait` 任务；目录事件非归属规则保留观测；失败目录规则保存不再污染 Settings 缓存；历史记录删除后软链资产删除仍取原始冻结 FileItem。
- **数据正确性**：`/api/audit` 改读 `audit_log`；`download_preview`/`download_review` 有界保留清理；短 hash 防御；历史删除/导入目录历史测试对齐 source 预检与 target 保留；质量/识别 Actual 测试对齐 `plugin_record` 契约并真实跑通。
- **插件/集成**：真实 owned fixtures 下修复已安装 Go 插件系统版本阻塞更新卡片被丢弃；插件市场/目录/本地仓库/仪表盘 ActualSDK 测试通过；host 冷启动测试显式 external 模式；auth/plugin 生产流程测试环境补齐后通过。
- **前端**：读取失败错误态/防误保存；Catalog/Schedule/ExploreDetail 防重与错误态；死过滤字段清理；自定义弹窗共享焦点栈（SiteImport、CookieCloud、DownloadReview、AddDownload、SiteResource、MultiSeasonSubscribe、PathPicker、ReorganizeDialog+媒体选择、Subscriptions、SiteManager、FileManager）；Headless Chrome 验证模态栈核心行为。

## 最终验证（最近一次）

- `go test ./... -count=1`：退出码 0；`go vet ./...`：退出码 0（round 20）。
- 前端 `npm test`：730 通过 / 0 失败；`npm run check`、`npm run build` 通过（round 20，入口 `index-tXS3XDDT.js`）。
- Linux arm64 `modernconly` 交叉编译通过，产物已清理（round 20）。
- 定向验证：质量/识别/采集 Actual、fnOS 并发、站点冷却、软链历史删除、下载器删除 retry_wait、host 冷启动、auth/plugin 生产流程等均有通过记录。
- **完整 `internal/app` 全量未通过**：最近一次（r12）在 15 分钟超时，卡在 `TestOriginalHostMediaBangumiNativeFixedSource/bangumi_skip_id_and_missing`；该用例单独运行通过（0.13s），指向全量顺序/资源隔离或套件时长问题。auth/plugin 生产测试失败已确认是缺少测试环境变量（补齐后通过）；host 冷启动/媒体缓存/下载器删除等失败已在本轮修复。全量未计为通过。

## 仍未解决/需产品决定（不阻塞收尾）

1. **完整 `internal/app` 全量**：15 分钟超时/顺序隔离未定位；9 个 fixture env 因源命令不存在未构建；测试环境变量（`PLUGIN_PROCESS_AUTH_UI_ROOT`、`OWNED_AUTH_PROCESS_BINARY`、`PLUGIN_PROCESS_EDITABLE_MARKET`）需按 `testdata/go-regression-fixtures.json` environment 段提供。
2. **插件安全**：元数据图片 URL 未做主机/SSRF 限制（需 MoviePilot/产品确认）；插件配置 GET 仍回填部分插件自身密钥（通用 write-only 需跨插件+前端设计）。
3. **真实环境**：真实 NAS/fnOS、真实下载器/站点、真实浏览器端到端、生产 profile 未验证；fnOS 成功路径并发拒绝后的重试语义需真实环境验证。
4. **设计/产品项**：`preparePhysicalDirectory` 自动追加 AllowedRoots 策略；未确认 `download_review` 保留生命周期；`downloadList` legacy 分页；Operations/插件日志大列表窗口化；DirectoryPathPicker 仍用局部键盘实现（已可用，未迁入共享栈）。
5. **测试清理**：`subscription_quality_overwrite_test.go` 仍有一处旧 `subscription_receipt` 恒 0 断言；部分全量 fixtures 失败为测试环境/旧夹具配置。

## ponytail 说明

- 20 轮只做高置信、可测、最小完整的修复；没有把全量超时或环境失败计为通过，也没有为凑改动重构。
- 风险：完整 app 全量仍未跑通；插件 SSRF/配置密钥 write-only、真实 NAS/下载器/浏览器联调未完成；以上已逐项记录。
