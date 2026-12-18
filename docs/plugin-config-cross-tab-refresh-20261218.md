# 聚合站点保存后目标插件站点选择的跨标签页刷新（0.58.162）

## 问题

在“聚合站点开关”里保存站点范围后，已打开的“站点自动签到”配置页里的
“签到站点”仍显示旧选择，直到关闭并重新打开目标插件配置。

后端核对结果：

- 聚合插件保存时，目标插件配置（AutoSignIn 的 `sign_sites`/`login_sites`、
  SiteStatistic 的 `statistic_sites`、IYUUAutoSeed 的 `sites`）确实同步更新。
- 单标签页重新打开目标插件配置时，表单模型也读取到新列表。
- 缺口是：另一个标签页中已经打开的目标插件配置弹窗不会收到聚合保存通知，
  因而继续显示打开时的旧表单数据。

## 修改

在 `PluginConfigDialog.vue` 中：

- 配置保存成功后，通过 `BroadcastChannel` 广播配置变更；名称包含当前
  origin 和 path，避免同一站点下不同应用实例互相干扰。
- 打开着的、且没有未保存修改的 Vuetify 配置弹窗收到通知后静默重新拉取
  `/form`，更新站点选择；有未保存修改的弹窗不刷新，避免覆盖正在编辑的内容。
- 不支持 `BroadcastChannel` 时回退到 `storage` 事件。
- 远程 Vue 插件配置不做自动覆盖式刷新。

## 验证

- 两个标签页分别打开“聚合站点开关”和“站点自动签到 → 插件配置”。
- 在聚合页保存修改后的启用站点后，另一标签页的 AutoSignIn 签到/登录站点
  列表自动从 16 个更新到 14 个，无需关闭重开；已恢复原配置。
- 后端 API 复核：`AutoSignIn`、`SiteStatistic`、`IYUUAutoSeed` 的站点字段
  与聚合插件的 `enable_sites` 一致，16 个站点均为启用状态，`rss_follow` 保持原值。
- `npm run check` 通过；前端 667 项测试全部通过。
- 生产：版本 0.58.162，build `nas-manual-66aae1ca`，健康检查正常。
