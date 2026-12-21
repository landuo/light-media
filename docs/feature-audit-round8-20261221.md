# 逐功能 ponytail 审计 · 第 8 轮（2026-12-21）

## 范围与基线

- 基线：`69490b6a`（round 7）；未推送、未部署、未访问生产/真实凭据。
- 本轮：修复站点更新事件清理站点冷却缓存的错误表；对齐历史删除/站点删除/导入目录历史的陈旧测试（含第 7 轮记录的已知基线失败）。
- 细目：`work/feature-audit/lead-round8.md`；状态见 `work/feature-audit/MAP.md`。

## 本轮修复（1 项产品）

### 站点更新事件清理读写了错误的表（FR-04/FR-19，P1/P2）
- 拆表后站点冷却缓存写入 `site_cooldown`（`Store.Put("site_cooldown", ...)`，`search_download.go` 读取），但 `consumeOriginalCoreSiteDataClear` 仍查询/删除 `site_state`（站点连接状态表）。结果站点更新后的旧冷却未被清除，且可能误删 `site_state` 连接状态。
- 修复：查询/删除改为 `site_cooldown`；域名前缀匹配、逐 key 提交语义不变。
- 测试：`TestOriginalSiteCacheDomainAndClearFixedSource` 改用 `site_cooldown` 建行/触发器/断言；5 个子用例 PASS（修复前 cache-other/cache-foo 计数与 per-key 失败边界失败）。

## 陈旧测试对齐（无产品行为改动）

- `plugin_original_core_site_deleted_test.go`：`subscribe` 应用 ID 在 `uid` 列，失败触发器从 `NEW.id` 改为 `NEW.uid`；`TestOriginalCoreSiteDeletedKeepsEarlierSourceCommitsOnFailure` 由失败转 PASS。
- `history_delete_test.go`：`TestTransferHistoryDeletionKeepsChangedSourceAfterDeletingTarget` 改为 `...RejectsChangedSourceBeforeDeletingTarget`，断言 source 快照变化时保留 target（与 `119cdbeb` 的 source 预检设计一致）。
- `import_move_history_directory_test.go`：blocked 分支断言 target 保留；`wrong-receipt` 期望当前 `FILE_SNAPSHOT_CHANGED`；已知基线 `TestImportMoveDirectoryHistoryDeletesOnlyFrozenEmptySource` 4 子用例全部 PASS。

## 验证

- `go test ./... -count=1` 退出码 0；`go vet ./...` 退出码 0。
- gated 站点缓存/站点删除/历史删除/导入目录历史测试：**退出码 0**（10.6s）。
- `-race` 上述用例：PASS（47.3s）。
- Linux arm64 `modernconly` 交叉编译通过，产物已清理。
- 前端/插件业务代码本轮无改动；完整 `internal/app` 全量仍沿用第 7 轮 15 分钟超时结果（未重跑，不计为通过）；其余 host cold worker 等失败未分类。

## 下一轮候选

1. 重跑完整 app 全量并分类剩余 Host cold worker/site cache 失败；清理/补齐全量 manifest 中 9 个缺失 env（源命令不存在）。
2. 插件元数据图片 SSRF（需产品/源码确认）、配置 GET 自身密钥 write-only。
3. 真实浏览器端到端 QA；其余自定义弹窗接入模态栈；日志大列表窗口化等设计项。

## ponytail 说明

- 本轮 1 项产品修复（站点冷却缓存清理目标表）+ 3 处陈旧测试对齐；把第 7 轮记录的已知基线失败清掉。
- 风险：完整 `internal/app` 全量仍超时且多项未分类；站点缓存清理只覆盖事件消费路径，真实站点更新/冷却未做端到端验证。
