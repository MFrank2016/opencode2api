# 60 天用量历史（方案 2）

目标：用量页保留最近 60 天数据，按 UTC 小时存 1,440 个桶并持久化到 `usage.json`（state 卷，重启不丢）；新增独立接口与页面区块。现有最近 60 分钟趋势、模型排行、Tier 分布不动。

## 数据契约（后端与前端共同遵守）

`GET /api/usage/history`（需登录，GET 无需 CSRF）：

```json
{
  "retention_days": 60,
  "hourly": [
    {
      "hour": "2026-12-04T10:00:00Z",
      "requests": 12,
      "success": 11,
      "errors": 1,
      "usage_reported": 10,
      "input_tokens": 100,
      "output_tokens": 200,
      "cached_tokens": 10,
      "reasoning_tokens": 5,
      "total_tokens": 300
    }
  ]
}
```

- `hour` 为 UTC 整点；数组按时间从旧到新。
- `requests`/`success`/`errors` 统计全部 HTTP 请求；token 与 `usage_reported` 只统计已路由到 tier 的请求（沿用现有口径）。
- 无数据返回 `hourly: []`。

## 任务 1：后端历史桶与持久化

范围：`internal/telemetry/metrics.go`、`internal/telemetry/usage_store.go`

- 新增导出类型 `UsageHistoryBucket`（`hour time.Time` + 上述计数字段）与 `UsageHistory`（`retention_days int`、`hourly []UsageHistoryBucket`）。
- `Metrics` 增加 `[1440]usageHistoryBucket` 环形数组（内部结构用 `hour int64` 小时编号）；`Record()` 在同一把 `m.mu` 锁内按当前 UTC 小时累加，小时变化时复用槽位。
- 新增 `Metrics.UsageHistory() UsageHistory`，按当前小时往前 1,439 小时扫描，只返回槽位小时匹配的桶，旧→新排序。
- `persistedUsage` 增加 `History []UsageHistoryBucket`；`usageSnapshotVersion` 升为 2（v1 文件仍可加载，历史为空）。`SaveUsage` 在锁内按旧→新生成 History；`LoadUsage` 丢弃超出 60 天窗口的桶并写入环形数组。超过版本 2 仍报错。
- 不新增配置项、不改 Prometheus、不改 monitor 响应。

## 任务 2：接口

范围：`internal/admin/server.go`

- 注册 `mux.Handle("GET /api/usage/history", a.authenticate(http.HandlerFunc(a.handleUsageHistory)))`。
- `handleUsageHistory` 仅返回 `a.monitor.UsageHistory()`，不读请求参数。

## 任务 3：测试

范围：`internal/telemetry/usage_store_test.go`

- 扩展往返测试：`Record` 后保存/加载，历史桶与请求/token 计数一致。
- 兼容性测试：手写 `version: 1` 的 JSON 文件可加载，历史为空。
- 淘汰测试：注入超过 60 天的桶，保存/加载后 `UsageHistory()` 不包含它。

验证命令：`go test ./internal/telemetry ./internal/admin`、`go build ./...`。

## 任务 4：前端历史区块

范围：`webui/index.html`、`webui/js/i18n.js`、`webui/js/pages/overview.js`、`webui/js/ui.js`

- 在用量 tab 的「每分钟 Token 趋势」之后插入「历史用量」section：复用 `.trend`/`.trend-meta` 样式，容器 `#usage-history`、`#usage-history-meta`；范围切换按钮放在 `div.tabs` 内、按钮用 `class="tab"` + `data-range`（`24h`/`7d`/`30d`/`60d`，默认 `7d`）。
- `ui.js:bindTabs` 的选择器改为 `.tabs .tab:not([data-range])`，避免历史范围按钮参与概览 tab 切换。
- `overview.js`：模块级缓存历史响应；`show()` 时调用 `api("/api/usage/history")`（60 秒内不重复请求，失败静默）；范围按钮点击只重绘缓存。
- 聚合：24h 按本地小时补齐 24 根柱；7/30/60 天按浏览器本地日期聚合成天并补齐缺失日期为 0；柱高按 `total_tokens`，悬停显示日期/小时、请求数与 input/output/total；meta 显示所选范围累计 token 与请求数。
- 文案使用 `t()`，`data-i18n` 静态文案同步加入 en/vi/it 字典（zh-CN 用原文）。

验证：前端不跑构建；由 orchestrator 在部署后用浏览器验证范围切换、空数据与 3 秒刷新不影响。

## 任务 5：发布与冒烟

- 提交、推送、按现有 compose 重建 `opencode2api` 镜像并部署。
- 线上浏览器冒烟：拦截 `/api/usage/history` 返回多个小时的桩数据，确认 4 个范围切换、柱数、累计、空数据提示；检查 console 错误。

## 非目标

- 不做按模型 / 按 Key 的 60 天细分；不改 Prometheus；不追溯上线前历史；不改后端分页与资源列表。

## 提交策略

- 后端（含测试）与前端各一个提交；部署前确认工作区干净。
