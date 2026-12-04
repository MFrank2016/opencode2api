# 用量时间跨度统一切换 — 实施计划

基于 `docs/superpowers/specs/2026-12-04-usage-range-unified-design.md`（方案 A，已获用户确认）。

## 任务 1：后端历史桶扩展

范围：`internal/telemetry/metrics.go`、`internal/telemetry/usage_store.go`

- `UsageHistoryBucket` 增加 `UsageRequests uint64 json:"usage_requests"`、`Models map[string]TokenCounts json:"models,omitempty"`、`Tiers map[string]TokenCounts json:"tiers,omitempty"`。
- 内部 `usageHistoryBucket` 增加同名字段；小时变化时初始化两个 map。`Record` 的 tier 分支累加 `usage_requests`，并用 `addTokenMap` 写 models/tiers。
- `usageHistoryLocked()` 返回时复制 map（避免在锁外与环形数组共享可变 map）；`LoadUsage` 回填时初始化 map。
- 版本仍为 2：旧文件缺字段时自然为零值/空 map。接口形状自动包含新字段。

## 任务 2：测试

范围：`internal/telemetry/usage_store_test.go`

- 往返断言覆盖 `UsageRequests`、`Models`、`Tiers`。
- 命令：`go test ./internal/telemetry ./internal/admin`、`go build ./...`。

## 任务 3：页面结构与文案

范围：`webui/index.html`、`webui/js/i18n.js`、`webui/js/ui.js`

- 删除独立「历史用量」section 与四个范围按钮；在趋势 section 头部增加 `<select id="usage-range">`，选项 `1h/1d/7d/30d/60d`，默认 `1h`。
- 给用量总卡片的注解加 id（如 `u-window`），随跨度显示「最近 60 分钟 / 24 小时 / 7 天 / 30 天 / 60 天」。
- 复用 `#usage-trend`、`#usage-trend-meta` 作为唯一趋势容器；模型排行与 Tier 分布容器不变。
- i18n：en/vi/it 增加 `usage.range.label`、`usage.range.1h/1d/7d/30d/60d`、`usage.window`、`usage.trend.peakRange`；更新 `usage.trend.caption`；移除不再使用的 `usage.history.title/caption/range.*`，保留 `usage.history.bar/meta/empty` 复用。
- `ui.js:bindTabs` 恢复 `.tabs .tab`。

## 任务 4：overview.js 统一口径

范围：`webui/js/pages/overview.js`

- `usageState = { range: "1h", history: null, loadedAt: 0 }`；非 1 小时时 `loadUsageHistory()` 拉取并缓存 60 秒，失败静默且允许下次重试。
- 统一函数：`rangePoints()` 产出柱点（1h 分钟、1d 小时、7/30/60 天）；`rangeUsage()` 产出卡片/模型/Tier 所需对象（1h 用 monitor 实时数据，其余由历史桶聚合，覆盖率 = 已上报/已路由）。
- `renderUsage()` 统一刷新卡片、趋势、模型排行、Tier 分布；`renderTrend()` 接受带 label 的通用点；`show()` 与下拉框 change 触发重绘；3 秒 monitor 刷新继续实时更新 1 小时视图。
- 命令：`node --check` 三个 JS 文件。

## 任务 5：业务核对、发布与冒烟

- 用户已确认的业务规则：五档跨度、默认 1 小时、1h/1d/7d/30d/60d 的数据源与聚合口径、卡片/模型/Tier 随跨度变化、旧桶允许空值。派 validator 按最小范围核对。
- 提交推送、重建镜像部署。
- 线上浏览器冒烟：逐档切换验证柱数、卡片、模型排行、Tier 分布与累计；空历史提示；1 小时实时刷新。
