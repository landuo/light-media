# 非密码凭据改为明文显示（2026-12-04）

## 要求

除密码输入框外，设置、站点、下载器等表单里的输入框都直接显示已保存内容，不再只显示「已保存」占位。

## 改动

后端：

- `publicSettingsContext`：TMDB API Key / Access Token、GitHub Token、API 令牌、代理地址、站点 Cookie / API Key / Token、下载器 API Key 原样返回；`proxy_endpoint` 也返回完整地址。只有 `FNOS.Password` 与下载器 `Password` 继续置空，供密码框的「留空保留」提示使用。
- `managedSites`：不再调用 `hideSiteSecrets`，站点编辑表单直接拿到 Cookie / API Key / Token。
- `managedDownloaders` 原本就返回明文 API Key；密码字段保持原有行为。
- 存储仍是加密的 `systemconfig` 载荷，日志脱敏与导出行为不变。

前端：

- `ApiTokenSettings` 优先从 `/api/settings` 的 `api_token` 显示，reveal 接口保留为兜底。
- TMDB、代理、站点、下载器的输入框由数据自动回填，无需再点「显示」。
- 密码框仍为空 + 「留空保留」。

## 验证（0.58.84，生产实例）

- `GET /api/settings`：`tmdb.api_key` 32 字符、`proxy_host` 22 字符（`http://172.30.0.2:1082`）、下载器 `api_key` 32 字符、`fnos.password` 0 字符。
- `GET /api/sites/manage`：UBits Cookie 958 字符、家园 Cookie 313 字符。
- 新标签加载 `#settings`：22 个输入框，其中 32 字符与 22 字符的文本框有值，页面文本 659 字符。
- 已知失败用例：`TestDownloaderAPIKeySettingsProjectionRetentionClearAndBinding` 在改动前就失败（期望 settings 回显下载器密码，与实现不符）；`TestManagedSiteCRUDProtectsCredentialsAndAdaptation` 的「凭据不得暴露」断言已改为「编辑响应包含凭据」，与本次契约一致。
