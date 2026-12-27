# PTT 每日访问次数上限排查（2026-12-27）

## 现象

用户于 2026-12-26 23:50 本地时间反馈 PTT 登录提示：

> 您的账号今日访问次数已达上限，请明天再试! 实时量：505PV 用户等级控制量：500PV

用户账号在 PTT 的每日访问上限为 500PV，当天触及上限后登录被拒。

## 结论

根因是 **PTT 种子下载链接被通用 Nexus 适配器改写成裸链接，导致下载请求全部 302，订阅检查每 30 分钟重复取种失败**：

- PTT 搜索结果/详情页的下载链接实际是 `/download.php?id=…&passkey=…&uid=…`；原版 MoviePilot 的 PTT spider 直接使用页面上的 `download` href。
- 通用 Nexus 适配器只从结果中取数字 ID，再重建 `/download.php?id=…`。浏览器使用有效登录态请求该裸链接，PTT 返回同源 302 到 `/downloadnotice.php?torrentid=…&type=…`（HTML 提示页）。
- 站点客户端拒绝重定向；302 又不属于现有的“订阅取种确定失败”分类，因此这次失败没有进入取种失败冷却。下一轮订阅检查再次尝试同一批候选。
- 生产日志中，这一循环正好表现为每约 30 分钟集中出现 6 次 `external.material` / `material_fetch`，全部 HTTP 302。

该失败循环单独在 2026-12-26 产生了 **234 次** 无效请求；同一天其他请求（每轮订阅检查的标题/IMDb/年份搜索、站点数据刷新、自动登录/签到等）再叠加，已达到账号 500PV 上限。不把账号全部 505PV 都归因于应用，但 234 次失败取种是最大的一项可消除流量。

## 生产只读证据

生产实例为 `0.58.171`，查询期间未执行写操作。2026-12-27 的窗口均为本地时间（Asia/Shanghai）。

- 2026-12-26 00:00–24:00：PTT 站点日志共 292 条相关记录，其中 `external.material` / `material_fetch` **234 次，HTTP 状态全部 302**；`sites` / `search_result` 57 条；`external.site` / `site_search` 530 错误 1 条。234 次 302 在时间上以 6 次一组、每约 30 分钟出现。
- 2026-12-26 23:05–23:39：PTT 搜索连续失败，错误为 `site_authentication_or_template_changed` / “站点协议或页面结构已变化”；与此前 23:02 开始失去登录态一致。用户 23:48–23:49 浏览器访问 PTT 被转到登录页。
- 2026-12-26 23:50 后用户收到 505PV / 500PV 提示。2026-12-27 00:00 后 PTT 搜索恢复；00:01 自动签到和模拟登录成功，00:04 搜索成功，说明上限是每日额度而非永久封禁。
- 2026-12-27 00:00–15:05：PTT 日志已有 **168 次**新的取种 302 和 34 条搜索记录。修复未部署前，失败循环仍在继续。
- 浏览器只读协议核查（未输出 cookie、passkey 或完整带凭据链接）：
  - 详情页是服务端渲染 HTML；原始响应含 `download.php`、`passkey`、`logout.php`。页面上的下载链接查询参数为 `id`、`passkey`、`uid`；`passkey` 为 32 位字母数字，`uid` 为数字。
  - 有效登录态请求裸 `/download.php?id=…`：302，最终到同源 `/downloadnotice.php?torrentid=…&type=…`，内容为 HTML。
  - 有效登录态请求详情页自带链接 `/download.php?id=…&passkey=…&uid=…`：200，`Content-Type: application/x-bittorrent`，约 20KB。
  - 详情页原始响应约 50,926 字节；未保存页面内容、cookie 或 passkey 原值。

## 修复

- `internal/sites/client.go`：`pttDownloadHost` 识别 PTT 配置来源（`pttime.org` / `pttime.top`，含 `www.`）；PTT 下载改走详情页解析，不再重建裸 `/download.php?id=…`。
- `internal/sites/html.go`：抽出 HHan 已使用的详情页 passkey 链接解析，供 HHan 与 PTT 共用。PTT 额外允许一个可选数字 `uid`；仍然要求：
  - 与配置站点同源、无 userinfo、无 fragment；
  - 路径严格为当前配置 origin 的 `/download.php`；
  - 查询只允许 `id`、`passkey`，PTT 可额外带一个 `uid`；
  - `id` 与请求资源 ID 一致，`passkey` 通过既有 16–128 位安全字符校验，`uid` 为数字；
  - 普通仅 cookie 的链接跳过；跨域、额外参数、重复参数、非法 passkey、非法 uid 等安全失败，不发出下载请求；
  - HTTP 重定向继续拒绝，不向重定向目标发送凭据或 passkey。
- `internal/sites/README.md`：记录 HHan/PTT 详情页取链契约及 PTT 的裸链接行为。
- 未添加自定义 PV 配额或自行发明的限流状态；按用户约定，保持原版行为，只修复导致超额的请求根因。

## 验证

- 新增 `internal/sites/pttime_test.go`，包含：
  - PTT 主机识别；
  - `www.pttime.org`、`www.pttime.top`（订阅取种）和 `pttime.org`（仅 passkey）详情页取链成功；
  - 16 个不安全/缺失链接子用例，覆盖普通 cookie 链接、错误 ID、子路径、跨域/后缀域/带 userinfo、fragment、缺失/空/过短 passkey、带/不带 uid 的额外参数、重复 passkey、重复 uid、非数字 uid、空 uid；
  - HHan 共用解析拒绝 uid 与额外参数（3 个子用例）；
  - 详情页缺少登录标记时不下载；PTT passkey 下载遇 302 仍拒绝；非 PTT 通用 Nexus 不请求详情页。
- `go test ./internal/sites -count=1`：通过。
- `go test -race ./internal/sites -count=1`：通过。
- `go vet ./internal/sites`：通过。
- `go test ./internal/app -run '^$' -count=1`（测试编译）：通过。
- 未做：合并/部署；使用应用自身 PTT 凭据在 0.58.171 之后实机下载；部署后 24 小时账号 PV 实测。上述浏览器证据是独立的实站协议观察。

## 后续风险与观察点

- 修复预期停止当前的 6 次/轮失败取种循环（12-26 实测 234 次/日）；成功下载一次会新增详情页 + 种子共 2 次请求，但不会像现在这样每 30 分钟重复失败。本次未部署，**不能给出修复后的实测 PV**；需要在部署后重新读取 PTT 日志和账号提示确认。
- 其他流量仍在：该订阅具备 IMDb ID，按 `fallbackSearchQueries` 每轮可发出标题、IMDb、年份 3 次搜索；站点数据刷新、每日自动签到/模拟登录也继续产生访问。若部署后仍接近 500PV，需要基于新的日志再评估是否调整查询节奏或增加站点级限制；本轮未自行降低搜索范围。
- PTT 每日上限页目前仍会被客户端视为认证/模板异常，没有独立的“今日访问已达上限”错误映射。缺少可用于回放的限流页样本；本轮未猜测其 HTTP 形态。
- 如果 PTT 后续改变详情页下载链接的路径或查询参数，解析会安全失败（不会退回裸链接或跟随重定向），需要重新采集协议样本。

## 部署与生产验证（2026-12-27 补充）

- 用户 15:54 回复“同意”后，`feat/ptt-505pv-500pv-2` 已 fast-forward 合并到 `main`（`12bf7aa5`），并推送到 `origin/main`。
- 已按 `0.58.172` / `nas-manual-12bf7aa5` 构建并部署到 NAS `light-media`。容器启动于 `2026-12-27T07:57:28Z`；`/healthz` 为 `status=ok, version=0.58.172, build=nas-manual-12bf7aa5, automation=running, plugins_loaded=19, plugins_enabled=15, restarts=0`。
- 部署后第一个订阅周期（16:12:20–16:13:44 本地）PTT 搜索成功，订阅成功，未再出现 PTT 取种 302；该周期 PTT 共 9 次站点请求。16:13:34–40 的六次请求两两成对，与“详情页 + passkey 下载”两步取种路径一致，但没有成功响应日志或新的下载接受记录，因此不能宣称实机取种成功。
- 尚未读取完整 24 小时 PV，也未观察到 PTT 每日上限页的独立错误映射；仍需在下一自然日复核 PTT 日志。
- 部署证据与回滚点见 [部署报告](ptt-daily-pv-limit-0.58.172-deployment-20261227.json)。
