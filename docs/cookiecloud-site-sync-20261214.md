# CookieCloud 站点同步（复刻 MoviePilot）

日期：2026-12-14

## 范围

光影此前只能从 JSON 文件导入站点，没有 CookieCloud 同步。本次按 MoviePilot 的
`CookieCloudHelper.download`、`SiteChain.sync_cookies` 与 `/cookiecloud` 服务端接口实现：

- 远端 CookieCloud 下载、CryptoJS AES 解密、按可注册域名归组 Cookie；
- 本地 CookieCloud 服务器：`/cookiecloud/`、`/update`、`/get/{uuid}`，支持 gzip 上传和可选
  `X-CookieCloud-Auth`；
- 同步语义：
  - 已存在且启用的站点先做连接/登录探测，正常的站点保留原 Cookie；
  - 探测失败时只替换 Cookie，保留站点 ID、启用状态和其他配置；
  - 目录内已支持且探测通过的新站点加入站点管理；
  - 黑名单只阻止新增，不阻止已有站点更新；
  - 远端 `cf_clearance` 单独一组时跳过；
  - 结果文案沿用原版：`更新了X个站点，新增了Y个站点`，失败时追加
    `，N个站点添加失败，下次同步时将重试，也可以手动添加`；
- 设置项：服务地址、用户 KEY、端对端加密密码、本地服务开关、同步间隔、黑名单；
- 手动同步：站点管理右下角云朵按钮，任务进入现有后台任务队列，可查看进度和逐条警告；
- 定时同步：按设置分钟数注册 `site_cookiecloud_sync` 任务，凭据缺失时不调度；
- 手动同步成功/失败沿用原版系统消息标题 `CookieCloud同步成功` / `CookieCloud同步失败`。

未复刻：RSS 地址自动生成。光影当前没有 RSS 调度能力，站点编辑页也明确标注“暂不支持
RSS 调度”，因此同步只更新 Cookie 和新增站点，不写 RSS。

## 原版对应

| MoviePilot v2 / 原版 | 本次实现 |
| --- | --- |
| `CookieCloudHelper.download` 远端/本地读取、解密、域名归组 | `internal/cookiecloud` |
| `SiteChain.sync_cookies` 探测、更新、新增、黑名单、结果文案 | `internal/app/cookiecloud_sync.go` |
| `SiteChain.test` 的登录标记与 Cloudflare 判定 | `internal/sites/probe.go` |
| `internal/handler/cookiecloud_handler.go` 本地服务 | `internal/app/cookiecloud_http.go` |
| 设置页 `站点同步` 卡片 | `Settings.vue` 的“站点同步”面板 |
| 调度任务 `cookiecloud` | `site_cookiecloud_sync` + `scheduleCookieCloudSync` |

## 验证

### 自动化

```bash
go test ./internal/cookiecloud ./internal/sites ./internal/sourceindexer -count=1
go vet ./internal/app ./internal/cookiecloud ./internal/sites ./internal/sourceindexer
TMPDIR="$PWD/work/cookiecloud-fixtures/tmp" \
OWNED_TRANSFER_EVENTS_BINARY="$PWD/work/cookiecloud-fixtures/transfer-events" \
go test ./internal/app -run 'CookieCloud' -count=1
npm --prefix web run check
npm --prefix web run build
```

结果：上述命令全部通过。`internal/app` 整包中另有两条与本次无关的基线失败
（`source_site_message_parent_settings_required` 和缺少单独编译的 target SDK worker），
已在基线提交 `b4f6a041` 复现，未计入本次改动。

覆盖点：CryptoJS 解密、远端/本地下载、域名归一化、`cf_clearance` 过滤、黑名单、
新增站点、健康站点保留 Cookie、失败站点替换 Cookie、本地服务上传/读取/错误密码返回
`null`、认证头、调度去重、设置默认值与非法地址拒绝。

### 本机 UI

用真实浏览器登录独立测试实例（`127.0.0.1:3121`，临时数据目录）验证：

- 设置页出现“站点同步”面板，保存后状态为“已配置”；
- 站点管理出现“从 CookieCloud 同步”按钮，弹窗显示服务/间隔/KEY 状态；
- 点击“开始同步”后任务从排队、执行到“同步完成”，显示 `更新了1个站点，新增了0个站点`。

截图：[cookiecloud-sync-dialog-20261214.png](validation/cookiecloud-sync-dialog-20261214.png)

### NAS 真实二进制与真实 CookieCloud

在 NAS 用新二进制启动一次性实例（`127.0.0.1:3122`、临时数据目录）：

1. 写入合成 CookieCloud 上传文件（用户 KEY、加密密码均为测试值）；
2. 新增 `hdhome.org` 测试站点，Cookie 为 `old=1`，地址指向不可用本机端口；
3. 触发 `/api/sites/cookiecloud/sync`；
4. 任务成功，事件为 `更新了1个站点，新增了0个站点`，站点 Cookie 变为 `uid=synthetic`。

测试实例、临时数据、上传文件和测试管理员随后删除，未写入生产配置。

随后用用户浏览器中 CookieCloud 插件的真实配置联调。插件原本指向
`http://192.168.8.129:3000/cookiecloud`，该端口当时没有服务；诊断阶段曾临时启动一个
独立 CookieCloud 容器，用于确认插件上传格式和真实快照内容。确认后已改为使用光影内置的
本地 CookieCloud 服务，独立容器和 `/vol1/1000/docker/cookiecloud` 数据均已删除：

- 光影设置：`cookiecloud_enable_local=true`，不再需要 3000 端口；
- 插件服务器地址改为 `http://192.168.8.129:3120/cookiecloud`；
- 插件“手动同步”向光影上传 1 个加密快照（110824 字节，存放在光影数据目录 `cookies/`）；
- 上传完成后确认 3000 端口关闭、无 `cookiecloud` 容器；
- 再从光影手动同步：`更新了0个站点，新增了0个站点`，21 个非 PT 域名跳过；
- 本地服务已补 CORS/OPTIONS 预检，浏览器扩展可直接上传。

真实快照包含 36 个域名；15 个匹配光影已维护站点，21 个非 PT 域名按原版语义跳过。
早期使用独立容器时，快照成功将 UBits 更新为可用 Cookie；切换到内置本地服务后，
健康站点不再被重复覆盖，手动刷新 UBits 连接为 `ok`（耗时 1.9s）。

同步任务详情接口原先在 1.6GB 数据库上因决策记录全表扫描超时；已改为无工作流时跳过，
实测 `/api/jobs/{id}` 从 15s 超时降到 0.32s。

## 部署

- 版本 `0.58.109`，构建 `nas-manual-c5612143`，源码提交 `c5612143`；
- 镜像 `light-media-nas:0.58.109`，镜像 ID
  `sha256:8940113ff4b8b9846964032630fffaa0fa2ec7296831b508757f2d5850c65dc4`；
- 二进制 `/vol1/1000/docker/light-media/bin/light-media-server-0.58.109`，
  SHA-256 `9b4af5ad9ec15fa22f7608c89a2170122fd1d8a81950820a13e0f6becd18627e`；
- compose 中镜像与二进制 bind mount 均指向 0.58.109；
- **没有独立的 CookieCloud 容器**；浏览器插件直接上传到光影内置的
  `http://192.168.8.129:3120/cookiecloud`，同步读取光影数据目录 `cookies/`；
- 部署后 `/healthz`：`status ok`、`version 0.58.109`、`build nas-manual-c5612143`，
  容器运行中、`RestartCount=0`；
- 数据：站点 16、订阅 16（与部署前站点数量一致）；
- 前端入口 `assets/index-DZGOpL3w.js`；`assets/Settings-DVl0EJLq.js` 45696 字节，
  `assets/SiteManager-DbNggaMm.js` 51919 字节，均包含 CookieCloud 入口；
- 光影自身 `/cookiecloud/` 在本地服务未启用时返回 400
  `{"detail":"本地CookieCloud服务器未启用"}`；
- `/api/sites/cookiecloud/sync` 未登录返回 401，符合现有认证边界；
- 生产 CookieCloud 使用内置本地模式，插件地址
  `http://192.168.8.129:3120/cookiecloud`，同步间隔 1440 分钟；KEY/密码不写入本文件。
- 本地服务的上传接口默认沿用原版行为不校验额外头；如需要，可通过设置中的
  `cookiecloud_auth_header` 增加 `X-CookieCloud-Auth` 共享密钥。

### 回滚

```bash
cd /vol1/1000/docker/light-media
cp deployment-backups/compose.yaml.before-cookiecloud-local-0.58.109 compose.yaml
docker compose up -d light-media
```

部署前 compose 备份 SHA-256：
`0e2992d63bc788016dde074be03b0eb3d3b26b4cb0bc9e079ee6e5c194d76ca0`
（`compose.yaml.before-cookiecloud-local-0.58.109`）。
旧镜像 `light-media-nas:0.58.108`、`0.58.107`、`0.58.106`、`0.58.100` 和旧二进制
`bin/light-media-server-0.58.108`、`0.58.107`、`0.58.106`、`0.58.105` 均保留。

## 现场状态与限制

- 生产 CookieCloud 使用光影内置本地服务，插件已改为直接上传到光影；真实快照同步为
  0 个更新、0 个新增，自动同步间隔 1440 分钟。
- 36 个域名中 21 个是浏览器中的普通网站（Google、GitHub、知乎等），按原版语义跳过；
  不会把它们误建为 NexusPHP 站点。
- 新站点只能来自既有 17 条已审核索引器模板；未知域名不会自动按通用 NexusPHP 新增。
- API Key 类型站点（馒头、Rousi）不会从 CookieCloud 新建可用凭据；已有站点仍会更新
  Cookie，但真正的账户连接仍使用原 API Key。
- 启动时仍有一批插件宿主初始化 `register_*_failed` 瞬时错误，属既有已知现象；本次未新增
  CookieCloud 相关运行期错误。
