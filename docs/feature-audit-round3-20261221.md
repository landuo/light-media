# 逐功能 ponytail 审计 · 第 3 轮（2026-12-21）

## 范围与基线

- 目标：继续按功能走查并优化，不重复前两轮已修项。基线 `605645ea`；未推送、未部署、未访问生产/真实凭据。
- 覆盖：FR-13 飞牛适配、FR-14 既有库导入、FR-15/下载整理余项、FR-20 移除/缺失/补获取审计、FR-19 插件元数据/刮削/目录/浏览器/聊天命令扩展、前端遗留低风险 UI、审计接口与敏感导出。
- 状态：`work/feature-audit/MAP.md`；细目：`work/feature-audit/{backend,core,plugin,frontend,lead}-round3.md`。

## 本轮修复（9 项）

### 1. `/api/audit` 查询错误表，正常运行时恒为空（lead，P1）
- 记录拆表后 `audit` 写入 `audit_log`（`auditRequest`、整理请求审计、库登记等），但 `auditRecords` 仍查 `plugin_record WHERE kind='audit'`；真实审计从未出现在 `/api/audit`。
- `auditListSQL` 改为 `SELECT payload FROM audit_log ORDER BY updated_at DESC,id LIMIT ?`；`record_queries_test` 种子改到 `audit_log`。**API 响应现在返回真实审计字段（time/actor/operation/request_id/http_status 等），不再是旧 `plugin_record` 占位行；当前前端无 `/api/audit` 消费者。**

### 2. 包含站点凭据的导出没有审计记录（lead，P2）
- `/api/sites/export` 为 GET 且含 cookie/apikey/token/rss/note；请求中间件只审计非 GET，日志导出已有专项审计而站点导出没有。
- 在响应编码成功后写 `GET.sites.export` 审计行（只含操作/请求号/状态，不含凭据）；导出内容/no-store/附件头不变。
- 测试 `TestSiteExportCredentialDownloadIsAuditedWithoutCredentials`：导出确实携带凭据，审计行存在且不含 Cookie 秘密。

### 3. 无效/错误类型 `tvshow.nfo` 仍向祖先搜索，误认库根剧集（backend，P1）
- `asset_scan.go` 在剧集目录 `tvshow.nfo` 存在但损坏/根类型不符时继续向父目录查找，可能采用库根另一个有效 `tvshow.nfo`，与 `importSeriesNFO` 的冲突即停语义不一致。
- 仅 `os.IsNotExist` 继续向上；存在但不可读/非 `tvshow` 停止，文件进入 `LIBRARY_SHOW_UNCONFIRMED` 待人工确认。
- 测试 `TestLibraryScanStopsAtInvalidShowNFO`：修复前生成 media 123 外部资产，修复后无资产、候选 pending、扫描 complete。

### 4. fnOS 同步失败时用旧快照覆盖并发移除的新资产状态（backend，P1）
- `runFNOSSync` 在释放 `importMu` 的网络调用期间，用户可移除资产；错误 defer 把解锁前的 `asset`（State present/external）整条写回，覆盖已 `removed` 的状态（槽已删，资产“复活”）。
- 错误持久化前在持久化 context 重读当前资产；若已删除/removed/missing_confirmed/superseded 或 root/path/media 已变则跳过；否则只在当前记录更新 `FNOSState/Error`。
- 测试 `TestFNOSSyncErrorDoesNotOverwriteAssetChangedDuringScan`（本地 httptest fnOS 阻塞 `/mdb/scan`，期间移除资产；修复前 State 变回 present，修复后保持 removed 且保留用户错误）。
- 未修记录：成功路径仍写网络前快照，可能覆盖并发 `missing_pending/changed` 或其他 FNOS 字段；需统一合并/版本化（见报告）。

### 5. `download_preview`/`download_review` 过期记录无清理（core，FR-15/09/11）
- 下载预览与纠错 review 写入 10 分钟 `expires_at`，但从未删除，表会无限增长。
- 新增 `cleanupDownloadPreviews`（每批 500、每小时在现有 maintenance block 调用）：
  - 普通预览：过期且未被 intent `preview_id`、`download_context`、`subscription_quality_download`、`download_selection` 引用的才删。
  - 纠错 review：未确认（`confirmed!=1`）**永不删**（`guardDownloadReviewPlan` 依赖它阻止绕过直接执行 import plan）；已确认的过期 7 天后、且无进行中的 import job、无未终止 intent 引用其 plan 才删。
- 测试 `TestDownloadPreviewRetentionKeepsLiveReferencedAndUnconfirmed` 覆盖 live/expired/referenced/unconfirmed/confirmed-active/confirmed-terminal；未确认 review 仍可能无界增长（设计取舍）。

### 6. 短 hash 可使下载器任务移除 panic（core，FR-09/FR-15）
- `native_download.go` `downloaderTaskAction` 用 `actual[:40]` 拼 SQL 前缀；若 daemon 返回短 hash 且所有权匹配会 panic。
- 新增 `downloadHashPrefix`（<40 原样，≥40 取前 40）用于前缀参数；匹配语义不变。测试 `TestDownloadHashPrefixGuardsShortDaemonHashes`；真实 qB List 会先拒绝短 hash，属防御性加固。

### 7. Catalog 分页连点跳页 + 演员无作品空白（frontend，P2）
- `Catalog.vue` 上一页/下一页直接改 page 并请求、加载中未禁重；无 loading/boundary guard。改为 `previousPage()/nextPage()` 守卫并禁用按钮。
- 演员作品区为空时显示“暂无出演作品/没有符合条件的作品”空态，不再渲染空白 `MediaCards`；分页不变。
- 测试 `catalog-audit.test.mjs`：延迟 API 下连续两次 `nextPage()` 只请求/推进一页，末页拒绝；真实模板空 credits 显示空态、不渲染卡片。

### 8. Schedule 预览可重复提交、周几按钮无 aria-pressed（frontend，P2）
- `Schedule.vue` 预览无进行中标志，连点会并发 `/schedule/preview`，后返回覆盖先返回；周几按钮无 `aria-pressed`/`type`。
- 新增 `previewing` guard、按钮禁用与“正在计算…”；周几按钮加 `type="button"` 与 `aria-pressed`，例外日期/预览按钮补 `type`。
- 测试 `schedule.test.mjs`：aria-pressed 与 weekdays 同步；pending 期间重复点击只发 1 请求，完成后恢复。

### 9. ExploreDetail 成功但非对象响应导致空白页（frontend，P2）
- `ExploreDetail.vue` 对 `null`/数组/非对象响应只把 media 赋空、不报错，页面空白。
- 新增 `detailResult()` 校验对象（themoviedb 与 explore-detail 两条路径），失败进入现有错误条+重试；成功保留 source/source_id 注入。
- 测试 `explore-detail-audit.test.mjs`：先返回 `[]` → alert 且不渲染详情，重试对象 → 正常渲染。

## 逐功能审计记录

- **FR-13 飞牛适配**：连接/地址规范化/TLS/私网与代理、库列表/Scan/Verify/EpisodeInventory、`matchFNOSDirectory`、`runFNOSSync`、fnos_sync 收尾、fnosprovider CLI 只读走查；修复错误路径覆盖。P2：库根有文件时 Scan 拒绝；`sensitive` 短密码子串可能误伤库名；成功路径旧快照。未连接真实 NAS。
- **FR-14 既有库导入**：library_scan 遍历/NFO 解析/候选确认/`/api/library/candidates|register`、asset 检查/移除/缺失、mounted roots 走查；修复 tvshow.nfo 祖先冲突。P2：异常大库候选无扫描内上限（>10000 才在 finalize 报错）。
- **FR-15 任务持久化/下载整理**：download_preview 保留策略、短 hash、download_review 取消索引（自愈评估）、legacy 分页（不改）走查；修复 2 项。
- **FR-20 移除/缺失/补获取**：history_delete（权限/快照/源占用/暂存 rename/收据/墓碑/事件）、core_download_file_deleted（密封事实、不可重放 dispatch、unknown 守卫、源事件与下载器确认分离）、native_site_deleted（身份 tombstone）、asset_manage/library_review 只读走查；未发现新的高置信小缺陷。P2/未验证：物理删除/断电/真实下载器删除事件/缺失补获取全链路故障注入未做。
- **FR-19 插件扩展**：元数据旁车/ provider NFO/批量刮削/清理、catalog/person/seasons 扩展、browser 下载/变更/存储安全校验、聊天/命令、内置插件余项复核；本轮无高置信小改。P2：元数据图片 URL 未经主机/SSRF 白名单（源版同行为，需产品/源码确认）、storage 错误 best-effort 返回 null、media/search 零/负页不报 422、插件配置 GET 仍回填插件自身密钥（需跨插件+前端设计）。
- **前端**：Catalog/ExploreDetail/Schedule 修复；其余已审页面未发现新问题；记录弹窗焦点陷阱、插件日志 600 行 windowing、Operations 日志虚拟滚动等设计项。
- **FR-16/17**：审计接口改读真实表、敏感导出审计；认证/备份/日志流等前轮修复保持。

## 验证

- `go test ./... -count=1`：退出码 0；`go vet ./...`：退出码 0。
- 夹具驱动 `internal/app` 定向组合回归（包含本轮新增、FR-13/14、download retention、审计/导出、订阅/调度、日志、导入、目录等；排除 3 个既有环境/基线用例外）：**退出码 0**（139.1 秒）。
- `-race`：本轮 app 新用例（NFO 冲突、fnOS 并发移除、download_preview 清理、短 hash、站点导出审计、审计查询）及 Catalog/订阅前轮用例通过；后端 fnos/fnosprovider race 通过。
- 前端 `npm test` **718 通过 / 0 失败**（+5）；`npm run check`、`npm run build` 通过；入口 `index-CszQHAzY.js` 337.63 kB / gzip 113.62 kB；`web/dist` 已重建。
- Linux arm64 `modernconly` 交叉编译通过，产物已清理。
- 未执行：完整 `internal/app` 全量夹具套件、真实 NAS/fnOS、真实下载器/站点、真实浏览器逐页 QA、生产 profile；既有基线失败未计为通过（此前 `TestOrdinaryCompletion...` 已在第 2 轮修复；`TestImportMoveDirectoryHistoryDeletesOnlyFrozenEmptySource`、两个需额外夹具的本地仓库用例等仍为基线问题）。

## 下一轮候选

1. **真实环境/夹具轮**：补齐 `OWNED_*` 真实 worker，跑插件 ActualSDK / 质量升级 / 采集批次 / 本地仓库集成测试；获取生产 profile 验证 44s 启动等。
2. **FR-13 成功路径原子性**：`runFNOSSync` Scan 成功/Verify 写入仍用网络前 asset，并发 `checkAsset`/第二同步可能覆盖；需版本化/合并写入。
3. **FR-19 P2**：元数据图片 URL 的 SSRF 限制（需与 MoviePilot/产品确认）；插件配置 write-only 跨插件+前端改造；原版 StorageChain best-effort 错误可见性。
4. **FR-20/15 余项**：`download_review` 直接取消的显式索引同步；未确认纠错 review 的保留生命周期；下载/历史收据增长与清理；legacy 下载分页契约。
5. **FR-01/06/19 需 oracle 项**：Explore 缓存粒度、FilterParams 重复快照、SourcePersonCredits adult 过滤、1000-key badge 上限、前端弹窗焦点陷阱/大日志窗口化。
6. **测试盲区**：`/api/audit` 无前端消费者；站点导出审计仅单测；真实删除/恢复断电故障注入；fnOS 根目录平铺库。

## ponytail 说明

- 本轮修 9 个高置信问题（2 个 lead、2 个 backend、2 个 core、3 个 frontend）；plugin 审计未凑改动，只记录 P2；大改/真实环境验证留待后续。
- 风险：`/api/audit` 返回结构由旧 legacy 占位变为真实 audit_log 字段；fnOS 成功路径仍存在旧快照并发覆盖；download_preview 清理会删除过期未引用预览，保留引用与未确认纠错；均以现有测试与源码走查为据，未做真实 NAS/浏览器联调。
