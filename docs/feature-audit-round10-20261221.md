# 逐功能 ponytail 审计 · 第 10 轮（2026-12-21）

## 范围与基线

- 基线：`32911ce7`（round 9）；未推送、未部署、未访问生产/真实凭据。
- 本轮：修复仅删除整理记录后软链资产删除丢失原始冻结 FileItem；补充全量失败分类。
- 细目：`work/feature-audit/lead-round10.md`；状态见 `work/feature-audit/MAP.md`。

## 本轮修复（1 项产品）

### 仅删除整理记录后，软链资产删除 provider 收到重建 FileItem（FR-20/FR-11/FR-19，P2）
- `assetSoftlinkDeleteItem` 只从可见 `transferhistory` 行读取原始执行；先“仅删除整理记录”后，历史行不存在，函数返回 nil，删除软链目录时退回 `originalTransferPreviewItem` 重建 FileItem（缺 `modify_time`、目录 path 无尾斜杠），provider 不再收到原始冻结项。
- 修复：历史行缺失时通过 `import_receipt WHERE target=? AND state='published'`（ID=`planID/fileID`）读取 `import_plan`，按 `AssetID + Target` 匹配原计划文件，再用 `originalHistoryFrozenItem` 读取原始 `target_item`。仅回退读取既有冻结数据，不重建/不重放外部动作。
- 测试：`TestOriginalHistorySoftlinkDeleteActualSDK/directory-asset-metadata` 修复前失败（`provider lost original FileItem`），修复后该测试 10 个子用例全部 PASS；`-race` PASS。

## 全量失败分类补充

- Host cold worker 缺失已确认是测试 harness：cold `New()` 需设置 `pluginBuiltinDisabled=true`（或等价 external 模式）；验证后 host history 测试通过，未改产品默认内置行为。全局 `LIGHT_MEDIA_PLUGIN_BUILTIN=off` 会破坏内置插件测试，未采用。
- 其余失败（auth UI root、PLUGIN_PROCESS_EDITABLE_MARKET、部分 host fixtures）为测试环境配置；完整 `internal/app` 全量未重跑（第 7 轮 15 分钟超时结果，不计为通过）。

## 验证

- `go test ./...` 退出码 0；`go vet ./...` 退出码 0。
- gated 软链历史删除/历史删除/导入目录历史/站点冷却测试：**退出码 0**（14.9s）。
- `-race` 软链历史删除 ActualSDK：PASS（44.2s）。
- Linux arm64 `modernconly` 交叉编译通过，产物已清理。
- 前端/插件业务代码本轮无改动；临时 host fixture 已清理。

## 下一轮候选

1. Host 测试冷启动 external 模式 harness；重跑完整 app 全量并分类剩余失败。
2. 插件元数据图片 SSRF、配置 GET 自身密钥 write-only；真实浏览器端到端 QA；其余自定义弹窗接入模态栈。

## ponytail 说明

- 本轮 1 项产品修复（软链资产删除保留原始冻结 FileItem）+ 全量失败分类；没有改产品默认内置模式。
- 风险：完整 `internal/app` 全量仍超时且多项未分类；软链删除修复仅由 owned SDK fixture 验证，未做真实文件系统/外部存储端到端。
