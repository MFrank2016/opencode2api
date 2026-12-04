// Page: 概览 — readiness checklist, metrics, resources and token usage.
import * as store from "../store.js";
import { $, $$, bindTabs, el, emptyRow, formatNumber, timeOnly } from "../ui.js";
import { api } from "../api.js";
import { t, onChange } from "../i18n.js";

const RESOURCE_PAGE_SIZE = 50;
const HISTORY_RANGES = { "24h": 24, "7d": 7 * 24, "30d": 30 * 24, "60d": 60 * 24 };
const resourcePager = { proxy: { page: 1 }, key: { page: 1 } };
const historyState = { range: "7d", data: null, loadedAt: 0 };

function paginateResources(name, items) {
  const state = resourcePager[name];
  const total = items.length;
  const pages = Math.max(1, Math.ceil(total / RESOURCE_PAGE_SIZE));
  state.page = Math.min(Math.max(1, state.page), pages);
  $(`#overview-${name}-page`).textContent = t(
    `第 ${state.page} / ${pages} 页 · 共 ${total} 条`,
    "diag.pager.info",
    state.page,
    pages,
    total,
  );
  $(`#overview-${name}-prev`).disabled = state.page <= 1;
  $(`#overview-${name}-next`).disabled = state.page >= pages;
  return items.slice((state.page - 1) * RESOURCE_PAGE_SIZE, state.page * RESOURCE_PAGE_SIZE);
}

function changeResourcePage(name, delta) {
  resourcePager[name].page += delta;
  const monitor = store.get("monitor");
  if (monitor) renderResources(monitor.resources);
}

function renderChecklist() {
  const config = store.get("config");
  const monitor = store.get("monitor");
  if (!config || !monitor) return;
  const resources = monitor.resources;
  const models = resources.models || {};
  const modelDescription = models.stale
    ? t(
        `目录来自${models.cache_source || "磁盘"}快取，等待后台刷新。`,
        "guide.models.cached",
        models.cache_source || "磁盘",
      )
    : t("上游目录已完成首次刷新且有可暴露模型。", "guide.models.ready");
  const checks = [
    [
      t("配置本地 Key", "guide.step.serverkey"),
      t("客户端使用 Server Key 访问 Gateway。", "guide.step.serverkey.desc"),
      (config.server_keys || []).length > 0,
    ],
    [
      t("选择上游通道", "guide.step.upstream"),
      t("至少有 Zen / Go Key，或启用匿名通道。", "guide.step.upstream.desc"),
      (config.zen_keys || []).length + (config.go_keys || []).length > 0 || config.anonymous,
    ],
    [
      t("检查 Proxy", "guide.step.proxy"),
      t("至少一个代理节点健康，或 WARP 正在承载免费流量。", "guide.step.proxy.desc"),
      (resources.warp?.active || 0) > 0 ||
        (resources.proxies || []).some((proxy) => proxy.healthy),
    ],
    [
      t("等待模型目录", "guide.step.models"),
      modelDescription,
      models.exposed > 0 && !!models.updated_at,
    ],
  ];
  const card = $("#overview-checklist");
  const ready = checks.every(([, , done]) => done);
  card.classList.toggle("hidden", ready);
  if (ready) return;
  const host = $("#guide-steps");
  host.replaceChildren();
  checks.forEach(([title, description, done]) => {
    host.append(
      el("article", { class: "guide-step" }, [
        el("h3", { text: title }),
        el("p", { text: description }),
        el("div", {
          class: `step-state ${done ? "ok" : "warn"}`,
          text: done ? t("✓ 已就绪", "guide.done") : t("○ 待处理", "guide.todo"),
        }),
      ]),
    );
  });
}

function renderResources(resources) {
  const allProxies = resources.proxies || [];
  const proxies = $("#proxy-table");
  proxies.replaceChildren();
  paginateResources("proxy", allProxies).forEach((proxy) => {
    proxies.append(
      el("tr", {}, [
        el("td", { text: proxy.address }),
        el("td", {
          class: `status ${proxy.healthy ? "ok" : "bad"}`,
          text: proxy.healthy ? t("正常", "state.healthy") : t("不可用", "state.unavailable"),
        }),
        el("td", {
          text: `Z ${proxy.zen_keys} · G ${proxy.go_keys} · A ${
            proxy.anonymous ? t("开", "common.on") : t("关", "common.off")
          }`,
        }),
      ]),
    );
  });
  const warp = resources.warp;
  if (warp?.enabled) {
    // WARP is not a proxy: show it beside them so the egress that carries
    // free-model traffic is visible without pretending it is a bound node.
    proxies.append(
      el("tr", {}, [
        el("td", { text: `WARP · ${warp.stack}` }),
        el("td", {
          class: `status ${warp.active > 0 ? "ok" : "bad"}`,
          text: warp.active > 0 ? t("正常", "state.healthy") : t("不可用", "state.unavailable"),
        }),
        el("td", {
          text: `${warp.active}/${warp.size} · ${(warp.egress || []).join(", ") || "-"}`,
        }),
      ]),
    );
  }
  if (!proxies.children.length) emptyRow(proxies, 3);
  const keys = $("#key-table");
  keys.replaceChildren();
  if (resources.anonymous) {
    keys.append(
      el("tr", {}, [
        el("td", { text: "anonymous" }),
        el("td", { text: "zen" }),
        el("td", { class: "status ok", text: t("已启用", "state.enabled") }),
      ]),
    );
  }
  const allKeys = resources.keys || [];
  paginateResources("key", allKeys).forEach((key) => {
    keys.append(
      el("tr", {}, [
        el("td", { text: key.id }),
        el("td", { text: key.tier }),
        el("td", {
          class: `status ${key.cooldown_until ? "warn" : "ok"}`,
          text: key.cooldown_until ? t("冷却中", "state.cooling") : t("可用", "state.available"),
        }),
      ]),
    );
  });
  if (!keys.children.length) emptyRow(keys, 3);
}

function renderBreakdowns(metrics) {
  const host = $("#breakdowns");
  host.replaceChildren();
  [
    [t("端点", "breakdown.endpoint"), metrics.endpoints],
    [t("状态码", "breakdown.status"), metrics.statuses],
    [t("模型", "breakdown.model"), metrics.models],
    ["Tier", metrics.tiers],
  ].forEach(([title, data]) => {
    const body = el("tbody");
    Object.entries(data || {})
      .sort((a, b) => b[1] - a[1])
      .slice(0, 10)
      .forEach(([key, value]) => {
        body.append(el("tr", {}, [el("td", { text: key }), el("td", { class: "num", text: value })]));
      });
    if (!body.children.length) emptyRow(body, 2, t("暂无请求", "breakdown.empty"));
    host.append(
      el("div", { class: "breakdown" }, [
        el("h3", { text: title }),
        el("div", { class: "table-wrap" }, [el("table", { class: "table" }, [body])]),
      ]),
    );
  });
}

function renderSummary(monitor) {
  const metrics = monitor.metrics;
  $("#m-total").textContent = formatNumber(metrics.last_hour.total);
  $("#m-rate").textContent = `${((metrics.last_hour.success_rate || 0) * 100).toFixed(1)}%`;
  $("#m-p95").textContent = `${metrics.last_hour.p95_ms || 0} ms`;
  $("#m-active").textContent = `${metrics.active_requests || 0} / ${metrics.active_streams || 0}`;
  renderResources(monitor.resources);
  renderBreakdowns(metrics);
}

function renderTrend(metrics) {
  const trend = $("#usage-trend");
  const series = metrics?.series || [];
  const maximum = Math.max(1, ...series.map((point) => point.total_tokens || 0));
  trend.replaceChildren();
  series.forEach((point) => {
    const bar = el("div", { class: "trend-bar" });
    bar.style.height = `${Math.max(2, Math.round(((point.total_tokens || 0) / maximum) * 100))}%`;
    bar.title = `${timeOnly(point.minute)} · input ${formatNumber(point.input_tokens)} · output ${formatNumber(point.output_tokens)} · total ${formatNumber(point.total_tokens)}`;
    trend.append(bar);
  });
  $("#usage-trend-meta").textContent = series.length
    ? t(
        `峰值 ${formatNumber(maximum)} tokens / 分钟 · 近 ${series.length} 分钟`,
        "usage.trend.peak",
        formatNumber(maximum),
        series.length,
      )
    : t("尚无趋势数据", "usage.trend.empty");
}

function historyRangeLabel() {
  const range = historyState.range;
  return t(
    { "24h": "24 小时", "7d": "7 天", "30d": "30 天", "60d": "60 天" }[range],
    `usage.history.range.${range}`,
  );
}

function localDayKey(value) {
  const date = new Date(value);
  return `${date.getFullYear()}-${String(date.getMonth() + 1).padStart(2, "0")}-${String(date.getDate()).padStart(2, "0")}`;
}

function historyPoints(range) {
  const byHour = new Map();
  for (const bucket of historyState.data?.hourly || []) {
    const hour = Math.floor(new Date(bucket.hour).getTime() / 3600000) * 3600000;
    byHour.set(hour, bucket);
  }
  const points = [];
  if (range === "24h") {
    const nowHour = Math.floor(Date.now() / 3600000) * 3600000;
    for (let i = 23; i >= 0; i--) {
      const timestamp = nowHour - i * 3600000;
      const bucket = byHour.get(timestamp) || {};
      points.push({
        label: timeOnly(timestamp),
        requests: bucket.requests || 0,
        input: bucket.input_tokens || 0,
        output: bucket.output_tokens || 0,
        total: bucket.total_tokens || 0,
      });
    }
    return points;
  }
  const byDay = new Map();
  for (const [hour, bucket] of byHour) {
    const key = localDayKey(hour);
    const day = byDay.get(key) || { requests: 0, input: 0, output: 0, total: 0 };
    day.requests += bucket.requests || 0;
    day.input += bucket.input_tokens || 0;
    day.output += bucket.output_tokens || 0;
    day.total += bucket.total_tokens || 0;
    byDay.set(key, day);
  }
  const today = new Date();
  today.setHours(0, 0, 0, 0);
  for (let i = HISTORY_RANGES[range] / 24 - 1; i >= 0; i--) {
    const date = new Date(today);
    date.setDate(date.getDate() - i);
    const key = localDayKey(date);
    points.push({ label: key, ...(byDay.get(key) || { requests: 0, input: 0, output: 0, total: 0 }) });
  }
  return points;
}

function renderUsageHistory() {
  const host = $("#usage-history");
  const meta = $("#usage-history-meta");
  if (!host || !meta) return;
  const points = historyPoints(historyState.range);
  const maximum = Math.max(1, ...points.map((point) => point.total));
  host.replaceChildren();
  for (const point of points) {
    const bar = el("div", { class: "trend-bar" });
    bar.style.height = `${Math.max(2, Math.round((point.total / maximum) * 100))}%`;
    bar.title = t(
      `${point.label} · ${formatNumber(point.requests)} 请求 · input ${formatNumber(point.input)} · output ${formatNumber(point.output)} · total ${formatNumber(point.total)}`,
      "usage.history.bar",
      point.label,
      formatNumber(point.requests),
      formatNumber(point.input),
      formatNumber(point.output),
      formatNumber(point.total),
    );
    host.append(bar);
  }
  const totals = points.reduce(
    (sum, point) => ({ requests: sum.requests + point.requests, total: sum.total + point.total }),
    { requests: 0, total: 0 },
  );
  const label = historyRangeLabel();
  meta.textContent = totals.requests
    ? t(
        `${label} · 累计 ${formatNumber(totals.total)} tokens · ${formatNumber(totals.requests)} 请求`,
        "usage.history.meta",
        label,
        formatNumber(totals.total),
        formatNumber(totals.requests),
      )
    : t("尚无历史用量数据", "usage.history.empty");
}

async function loadUsageHistory() {
  if (Date.now() - historyState.loadedAt < 60000) return;
  historyState.loadedAt = Date.now();
  try {
    historyState.data = await api("/api/usage/history");
    renderUsageHistory();
  } catch {
    historyState.loadedAt = 0;
  }
}

function renderUsageModels(usage) {
  const host = $("#usage-models");
  host.replaceChildren();
  Object.entries(usage.models || {})
    .sort((a, b) => (b[1].total_tokens || 0) - (a[1].total_tokens || 0))
    .slice(0, 15)
    .forEach(([model, value]) => {
      host.append(
        el("tr", {}, [
          el("td", { class: "mono", text: model }),
          el("td", { class: "num", text: formatNumber(value.input_tokens) }),
          el("td", { class: "num", text: formatNumber(value.output_tokens) }),
          el("td", { class: "num", text: formatNumber(value.total_tokens) }),
        ]),
      );
    });
  if (!host.children.length) emptyRow(host, 4, t("尚无 Token 用量", "usage.empty.models"));
}

function renderTiers(usage) {
  const host = $("#usage-tiers");
  const entries = Object.entries(usage.tiers || {}).sort(
    (a, b) => (b[1].total_tokens || 0) - (a[1].total_tokens || 0),
  );
  const total = Math.max(1, ...entries.map(([, value]) => value.total_tokens || 0));
  host.replaceChildren();
  entries.forEach(([tier, value]) => {
    const fill = el("div", { class: "tier-fill" });
    fill.style.width = `${Math.round(((value.total_tokens || 0) / total) * 100)}%`;
    host.append(
      el("div", { class: "tier-row" }, [
        el("strong", { text: tier }),
        el("div", { class: "tier-track" }, [fill]),
        el("span", { class: "tier-value", text: formatNumber(value.total_tokens) }),
      ]),
    );
  });
  if (!entries.length) host.append(el("div", { class: "empty", text: t("尚无 Tier 用量", "usage.empty.tiers") }));
}

function renderUsage(monitor) {
  const usage = monitor.usage?.last_hour || {};
  const tokens = usage.tokens || {};
  $("#u-coverage").textContent = `${((usage.coverage || 0) * 100).toFixed(1)}%`;
  $("#u-total").textContent = formatNumber(tokens.total_tokens);
  $("#u-cached").textContent = formatNumber(tokens.cached_tokens);
  $("#u-reasoning").textContent = formatNumber(tokens.reasoning_tokens);
  renderTrend(monitor.metrics);
  renderUsageModels(usage);
  renderTiers(usage);
}

function render() {
  renderChecklist();
  const monitor = store.get("monitor");
  if (!monitor) return;
  renderSummary(monitor);
  renderUsage(monitor);
}

export default {
  id: "overview",
  title: "概览",
  sub: "运行指标、Token 用量与资源状态。",
  init() {
    bindTabs($("#page-overview"));
    $("#overview-proxy-prev").addEventListener("click", () => changeResourcePage("proxy", -1));
    $("#overview-proxy-next").addEventListener("click", () => changeResourcePage("proxy", 1));
    $("#overview-key-prev").addEventListener("click", () => changeResourcePage("key", -1));
    $("#overview-key-next").addEventListener("click", () => changeResourcePage("key", 1));
    $$("#usage-history-ranges [data-range]").forEach((button) => {
      button.addEventListener("click", () => {
        historyState.range = button.dataset.range;
        $$("#usage-history-ranges [data-range]").forEach((item) =>
          item.classList.toggle("active", item === button),
        );
        renderUsageHistory();
      });
    });
    store.on("monitor", render);
    store.on("config", renderChecklist);
    onChange(() => {
      render();
      renderUsageHistory();
    });
  },
  show() {
    render();
    loadUsageHistory();
  },
};
