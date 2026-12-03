# 资源搜索对齐 MoviePilot（2026-12-03）

## 问题

资源搜索页出现「不符合当前规则」标签，且未设置任何规则也会出现。对照 MoviePilot 后确认该标签与判定是自创行为。

## 原版基线（只读核对）

- 前端：`moviepilot-v2/frontend/src/pages/resource.vue`（MoviePilot v2.13.10）
  - 请求 `GET /api/v1/search/title?keyword=&sites=&page=`（媒体 ID 搜索走 `search/media/<id>`），**不携带任何资源规则参数**。
  - 结果全部展示；筛选、排序、分组、「更多来源」都由前端 `useTorrentFilter` 完成（站点 / 免费状态 / 季集 / 制作组 / 编码 / 分辨率 / 版本）。
  - 卡片分组键：`meta_info.name + resource_pix + edition + resource_team + season_episode + size`。
  - 卡片没有「规则拒绝」「需要核对」之类状态，也不存在最低做种数、体积、正则等资源级判定。
- 后端（Go 移植版，注释对应原版 `app/chain/search.py`、`app/api/endpoints/search.py`）
  - `internal/handler/search_handler.go` `ByTitle` / `SearchStream` 直接返回 `WrapContexts(results)`。
  - `internal/service/search_service.go` `FilterSearchResults` → `applySearchFilterRules`：仅当设置项 `SearchFilterRuleGroups` 非空时，用工作流规则引擎**剔除**不合格种子；空数组直接返回原结果。默认空。
  - 订阅链路由 `subscribe` 传入自己的 rule_groups，与资源搜索页无关。

结论：MoviePilot 的资源搜索 = 站点返回什么就显示什么；用户的搜索规则组只做“剔除”，不产生“不符合当前规则”的展示，也不默认施加任何做种数/体积/分辨率门槛。

## 光影原有差异（已修正）

| 位置 | 原行为 | 与 MP 的差异 |
| --- | --- | --- |
| `internal/app/resource_search.go` `keywordCandidatePage.evaluate` | 对每行调用 `decision.EvaluateResourceContext`，`reject()` 的行 `accepted=false`，并额外追加 `media_identity_required` | MP 不做资源级判定 |
| 同上 | 零值 Policy 仍会拒绝 `size<=0`、`seeders<0` 的行 | MP 不因站点缺字段剔除 |
| `web/src/components/KeywordResources.vue` | 搜索设置内提供「搜索规则」面板，默认 `min_seeders: 1`，随请求下发 | MP 资源页无规则面板 |
| `web/src/components/ResourceCard.vue` | `<details>` 显示「匹配详情 / 需要核对 / 不符合当前规则」及原因 | MP 卡片无此状态 |
| `web/src/components/SiteResourceDialog.vue` | 同上的「不符合搜索规则」 | 同上 |
| `web/src/features/resources.ts` `groupResources` | 分组键只有标题 + 体积 + 季集 | MP 还包含分辨率/版本/制作组 |

## 改动

后端：

- `internal/app/resource_search.go`
  - `keywordCandidatePage.evaluate` 不再接收 Policy，不再调用 `decision`；每行原样成为候选（`accepted=true`、`needs_confirmation=false`、`reasons=[]`），仅保留语法级 `season/episodes` 建议。
  - `searchResources` 去掉 `FilterParams` 快照与订阅策略校验；日志改为按 MoviePilot 语义返回全部站点结果。
  - `browseManagedSiteResources` 同步为原样返回。

前端：

- `KeywordResources.vue`：删除 `policy` 状态、`Policy` 面板与请求字段；`eligible` 不再按 accepted 过滤（并发/增量/分页/站点多选保持不变）。
- `ResourceCard.vue`：删除审核详情块与 `showIdentityReview`，卡片恢复“始终可点、可勾选”。
- `ResourceSearchResults.vue`、`SiteResourceDialog.vue`：同步移除审核展示与禁用条件。
- `features/resources.ts`：删除 `resourceReviewReasons`；`groupResources` 分组键补上分辨率、编码、来源、制作组，向 MP 的 `meta_info` 分组键靠拢。
- `web/tests/resources.test.mjs`：删除针对已移除函数的用例。

测试：

- `internal/app/resource_search_test.go`：`TestKeywordResourceListingReturnsEverySiteRowWithoutRuleFiltering` 验证带 Policy 的请求依旧返回全部 5 行且无原因标记；身份用例改为断言 `accepted=true`、`reasons` 为空、不虚构季集。
- `internal/app/keyword_search_sites_test.go`：跟随 `evaluate` 新签名。

## 保留（用户要求）

- 分站点并发搜索（`searchKeywordSites` 每站一个 goroutine，结果按到达合并）。
- SSE 增量返回（每个站点完成即推送）、站点进度与失败状态。
- 显式搜索/翻页才请求；离开返回保留结果。
- 优先级规则组（`Settings.PriorityRules.SearchGroups`，对应 MP 的 `SearchFilterRuleGroups`）：配置后按 MP 语义**剔除**不合格种子，默认空。

## 验证

| 项目 | 命令 | 结果 |
| --- | --- | --- |
| Go 编译 | `go build ./...` | 通过 |
| Go vet | `go vet ./internal/app/` | 通过 |
| 资源/关键词用例（夹具） | `go test ./internal/app -run '^(TestKeyword|TestResource|TestSingleEpisodePreview)'` | 通过 |
| 前端类型 | `npm run check` | 通过 |
| 前端构建 | `npm run build` | 通过（产物已还原，发布前重跑） |
| 前端单测 | `npm test` | 665 通过 |

验证性质：协议回放（httptest 站点夹具）。未连接真实 PT 站点，未在用户实例上重放真实搜索。

## 未对齐项（保持可见）

1. 空关键词浏览站点首页：MP 资源页支持，光影资源页仍要求关键词（单站点浏览入口见「站点资源」弹窗）。
2. 字幕搜索、媒体 ID 搜索（`tmdb:123`）、AI 智能推荐：光影资源页未实现。
3. MP 前端筛选栏含「版本 / edition」维度，光影资源字段无 edition，未新增该筛选项。
