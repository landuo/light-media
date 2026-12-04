# 全页面耗时检查（2026-12-04）

## 测量方式

生产实例 `0.58.81`（前端路由修复后），LAN 直连 `http://192.168.8.129:3120`。每个页面用新标签整页加载，等待 5–6 秒后读取 `performance.getEntriesByType('resource')` 中的 `/api/` 请求与 `document.body.innerText.length`，判断业务内容是否出现。没有执行写操作。

## 修复：带前导斜杠的 hash 让所有页面空白

地址栏、书签或外部链接写成 `#/settings` 时，`normalizeRoute` 返回 `/settings`，`pageKey` 变成空字符串，所有页面分支都不命中，只剩 `Operations` 的空壳和导航外壳（innerText 91 字符）。站内导航写的是 `#settings`，所以平时点菜单不触发。

修复：`normalizeRoute` 先 `value.replace(/^\/+/, '')`。见 `web/src/App.vue`。

## 测量结果（0.58.81，整页加载）

| 页面 | 首屏文本长度 | 最慢接口 |
| --- | ---: | --- |
| 推荐 discover | 456 | `/api/catalog/explore/image` 772 ms（首图，外部代理） |
| 探索 explore | 284 | `/api/plugins/navigation` 122 ms |
| 仪表板 dashboard | 263 | `/api/plugins/SiteStatistic/dashboard` 1778 ms（首次，热读 130 ms） |
| 电影订阅 | 143 | `/api/subscriptions` 52 ms |
| 电视剧订阅 | 188 | `/api/subscriptions` 23 ms |
| 日历 | 464 | `/api/calendar` 17 ms |
| 下载管理 | 104 | `/api/downloads` 82 ms |
| 整理历史 | 17256 | `/api/history/transfers` 32 ms |
| 文件管理 | 159 | `/api/files/list` 108 ms |
| 站点管理 | 965 | `/api/sites/manage/icon` 25 ms |
| 插件 | 1114 | `/api/plugins` 182 ms |
| 日志 | 11816 | `/api/logs` 101 ms |
| 设置 | 659 | `/api/downloaders/manage` 149 ms |
| 详情 `#detail/tv/101172` | 98（卡在「正在加载影视资料」） | `/api/catalog/detail` 未返回 |

除详情页外，所有页面在 5 秒窗口内渲染出业务内容，接口冷读均 <1 秒（两个例外：仪表板插件统计首次 1.7 s、推荐首图 772 ms）。

## 未修复：catalog（TMDB）通道阻塞

详情页与推荐页依赖 TMDB。线上 `/api/catalog/detail` 与 `/api/catalog/browse` 长时间不返回：日志为 47–83 秒后 `REQUEST_TIMEOUT`（504），`/api/catalog/browse` 72 秒。

已排除与已尝试：

- `/api/system/nettest?target_id=tmdb_api` 通过应用内代理请求 `api.themoviedb.org/3/movie/550`，689 ms 返回「连接正常」，代理与出站可用。
- `fallbackTransport` 原先在代理失败一次后进入 60 秒冷却，期间全部直连；TMDB 直连在容器内 12 秒超时。已改为冷却期直连失败后重试代理，冷却缩短到 30 秒（`internal/networkproxy/fallback.go`）。
- `catalog.NewWithProxy` 原先用 `Config.Transport` 的 fallback 包装，已改为与连通性测试相同的 `networkproxy.Apply` 显式代理（`internal/catalog/client.go`）。
- 改完后重启复测，`/api/catalog/browse` 仍 72 秒超时、`/api/catalog/detail` 仍不返回。根因尚未定位，可能与容器内代理 CONNECT 的具体行为或 catalog 单飞/缓存路径有关，需要下一步加请求级 trace 或抓包。

当前影响：影视详情、推荐、探索的海报与列表在 TMDB 不返回时停在加载态；站点、订阅、下载、整理、文件、插件、日志、设置等页面不受影响。

## 其它已知

- 仪表板首次打开 1.7 秒是 `SiteStatistic` 插件首次读取统计与站点数据，同一接口热读 130 ms。
- 推荐首图 772 ms 是首张海报经 `/api/catalog/explore/image` 代理取图，后续图片走缓存。
- 带前导斜杠的 hash 是常见外部入口（书签、聊天链接），修复前所有页面空白，修复后正常。
