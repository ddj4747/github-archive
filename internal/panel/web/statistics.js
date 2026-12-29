"use strict";

// Statistics page and the overview calendar. Loaded before app.js, which owns
// the shared helpers and calls setupStatistics once they exist.
const statMetrics = {
  commits: { name: "commits", one: "commit", many: "commits" },
  events: { name: "GitHub events", one: "event", many: "events" },
  ref_changes: { name: "ref updates", one: "ref update", many: "ref updates" },
};
const statPeriods = { "24h": "24 hours", "7d": "7 days", "30d": "30 days", "90d": "90 days", "1y": "year" };
const statistics = { range: "24h", from: "", to: "", repository: "", metric: "commits", result: null, serial: 0, retry: 0, key: "" };
const calendar = { days: null, loadedAt: 0, serial: 0, retry: 0 };

function svgNode(tag, attributes = {}) {
  const element = document.createElementNS("http://www.w3.org/2000/svg", tag);
  for (const [key, value] of Object.entries(attributes)) element.setAttribute(key, String(value));
  return element;
}
function svgText(x, y, value, anchor = "start", className = "chart-axis") {
  const label = svgNode("text", { x, y, class: className, "text-anchor": anchor });
  label.textContent = value;
  return label;
}
function counted(value, metric) { return number(value) + " " + (value === 1 ? statMetrics[metric].one : statMetrics[metric].many); }
function percent(part, whole) { return whole ? Math.round(100 * part / whole) + "%" : "—"; }
function timeZoneOffset() { return -new Date().getTimezoneOffset(); }
// The server splits days with the browser's current offset, also for dates on the
// other side of a clock change. Labels use the same offset so they always match.
function serverDay(value) { return new Date(new Date(value).getTime() + timeZoneOffset() * 60000); }
function formatter(options) {
  const format = new Intl.DateTimeFormat(undefined, { ...options, timeZone: "UTC" });
  return { format: value => format.format(serverDay(value)) };
}
const dayFormat = formatter({ day: "numeric", month: "short" });
const longDayFormat = formatter({ weekday: "short", day: "numeric", month: "short", year: "numeric" });
const hourFormat = formatter({ hour: "2-digit", minute: "2-digit" });
function dateValue(date) {
  return serverDay(date).toISOString().slice(0, 10);
}
function calendarDate(day) { return new Date(new Date(day + "T00:00:00Z") - timeZoneOffset() * 60000); }
function weekdayName(day, style = "long") { return formatter({ weekday: style }).format(calendarDate("2024-01-" + String(7 + day).padStart(2, "0"))); }

// The axis needs a short label; the readout names the exact span of a bar.
function axisLabel(start, seconds) {
  const date = new Date(start);
  if (seconds >= 30 * 86400) return formatter({ month: "short", year: "2-digit" }).format(date);
  if (seconds >= 86400) return dayFormat.format(date);
  return seconds >= 21600 ? formatter({ weekday: "short", hour: "2-digit" }).format(date) : hourFormat.format(date);
}
function spanLabel(start, seconds) {
  const from = new Date(start), to = new Date(from.getTime() + seconds * 1000);
  if (seconds < 86400) return formatter({ weekday: "short", day: "numeric", month: "short" }).format(from) + ", " + hourFormat.format(from) + "–" + hourFormat.format(to);
  if (seconds === 86400) return longDayFormat.format(from);
  return dayFormat.format(from) + " – " + formatter({ day: "numeric", month: "short", year: "numeric" }).format(new Date(to.getTime() - 1));
}
function roundedMaximum(value) {
  if (value <= 4) return 4;
  const step = 10 ** Math.floor(Math.log10(value));
  return [1, 1.2, 1.6, 2, 2.4, 3, 4, 5, 6, 8, 10].map(n => n * step).find(n => n >= value && n % 4 === 0) || Math.ceil(value / 4) * 4;
}

function renderTimeline(container, result, metric) {
  clear(container);
  const series = asArray(result.series), previous = asArray(result.previous_series), seconds = Number(result.bucket_seconds) || 3600;
  const width = Math.max(280, container.clientWidth - 40), height = 240, left = 48, right = 4, top = 12, bottom = 28;
  const plotWidth = width - left - right, plotHeight = height - top - bottom;
  const max = roundedMaximum(Math.max(0, ...series.map(b => b[metric] || 0), ...previous.map(b => b[metric] || 0)));
  const total = (result.totals || {})[metric] || 0;
  const chart = svgNode("svg", { viewBox: `0 0 ${width} ${height}`, class: "timeline-chart", role: "img", "aria-label": counted(total, metric) + " in this period. The CSV export contains every value." });
  for (const fraction of [0, 0.5, 1]) {
    const y = Math.round(top + plotHeight * (1 - fraction)) + 0.5;
    chart.append(svgNode("line", { x1: left, x2: width - right, y1: y, y2: y, class: "chart-grid" }), svgText(left - 12, y + 4, number(max * fraction), "end"));
  }
  const slot = plotWidth / series.length, gap = slot > 6 ? Math.min(4, slot * 0.2) : 1;
  const labelEvery = Math.max(1, Math.ceil(series.length / Math.max(2, Math.floor(plotWidth / 84))));
  const readout = $("#stats-readout"), y = value => top + plotHeight - (value ? Math.max(2, plotHeight * value / max) : 0);
  const until = new Date(result.until).getTime();
  series.forEach((bucket, index) => {
    const x = left + index * slot, value = bucket[metric] || 0, before = previous[index]?.[metric] || 0;
    const start = new Date(bucket.start).getTime(), future = start > until, partial = !future && start + seconds * 1000 > until + 1000;
    const drill = seconds >= 86400 && !future;
    const group = svgNode("g", { class: "chart-bucket" + (partial ? " partial" : "") + (drill ? " drill" : "") });
    group.append(svgNode("rect", { x, y: top, width: slot, height: plotHeight, class: "chart-hit" }));
    if (value) group.append(svgNode("rect", { x: x + gap / 2, y: y(value), width: Math.max(1, slot - gap), height: top + plotHeight - y(value), class: "chart-bar" }));
    group.addEventListener("pointerenter", () => {
      readout.textContent = spanLabel(bucket.start, seconds) + ": " + counted(value, metric) + ", " + number(before) + " the period before" +
        (partial ? ", still counting" : "") + (metric === "ref_changes" && bucket.force_pushes ? ", " + number(bucket.force_pushes) + " force-pushed" : "");
    });
    if (drill) group.addEventListener("click", () => {
      const last = new Date(Math.min(start + seconds * 1000 - 1, until));
      openStatistics({ range: "custom", from: dateValue(new Date(start)), to: dateValue(last) });
    });
    chart.append(group);
    if (index % labelEvery === 0 && x + 40 < width) chart.append(svgText(x + gap / 2, height - 8, axisLabel(bucket.start, seconds)));
  });
  if (previous.some(b => b[metric])) {
    const path = previous.map((bucket, index) => `${index ? "L" : "M"} ${left + index * slot} ${y(bucket[metric] || 0)} H ${left + (index + 1) * slot}`).join(" ");
    chart.append(svgNode("path", { d: path, class: "chart-previous" }));
  }
  chart.addEventListener("pointerleave", () => { readout.textContent = periodSummary(result); });
  readout.textContent = periodSummary(result);
  container.append(chart);
}
function periodSummary(result) {
  // The period ends just before the next day or hour starts.
  const from = new Date(result.from), until = new Date(new Date(result.until) - 1);
  const range = result.bucket_seconds < 86400 && until - from <= 2 * 86400000
    ? longDayFormat.format(from) + ", " + hourFormat.format(from) + " to " + longDayFormat.format(until) + ", " + hourFormat.format(until)
    : longDayFormat.format(from) + " to " + longDayFormat.format(until);
  return range + (result.bucket_seconds >= 86400 ? ". Choose a bar to look inside it" : "");
}
function change(now, before) {
  if (!before) return now ? "none before" : "same as before";
  const share = Math.round(100 * (now - before) / before);
  if (now === before) return "same as before";
  if (Math.abs(share) < 1) return (now > before ? "+" : "−") + number(Math.abs(now - before)) + " from " + number(before);
  if (share > 999) return "from " + number(before);
  return (share > 0 ? "+" : share < 0 ? "−" : "") + Math.abs(share) + "% from " + number(before);
}

function heatLevels(values) {
  const sorted = values.filter(Boolean).sort((a, b) => a - b);
  // Quartiles keep one exceptional day from flattening the rest.
  const cuts = [0.25, 0.5, 0.75].map(q => sorted[Math.floor(q * (sorted.length - 1))] || 0);
  return value => !value ? 0 : 1 + cuts.filter(cut => value > cut).length;
}
function renderHeatmap(container, grid) {
  clear(container);
  const rows = asArray(grid), level = heatLevels(rows.flat().map(Number));
  const map = node("div", "heatmap"); map.setAttribute("role", "img"); map.setAttribute("aria-label", "Commits by weekday and hour");
  map.append(node("span", "heat-label"));
  for (let hour = 0; hour < 24; hour++) map.append(node("span", "heat-label", hour % 3 === 0 ? String(hour).padStart(2, "0") : ""));
  for (const day of [1, 2, 3, 4, 5, 6, 0]) {
    map.append(node("span", "heat-label", weekdayName(day, "short")));
    for (let hour = 0; hour < 24; hour++) {
      const count = Number(rows[day]?.[hour]) || 0, cell = node("span", "heat-cell level-" + level(count));
      cell.title = weekdayName(day) + " " + String(hour).padStart(2, "0") + ":00, " + counted(count, "commits");
      map.append(cell);
    }
  }
  container.append(map);
}
function definition(list, label, value, note = "", className = "") {
  const item = node("div", className);
  item.append(node("dt", "", label), node("dd", "", value));
  if (note) item.append(node("dd", "figure-note", note));
  list.append(item);
}
function renderPatterns(list, result, metric) {
  clear(list);
  const grid = asArray(result.heatmap), hours = Array(24).fill(0), days = Array(7).fill(0);
  grid.forEach((row, day) => asArray(row).forEach((count, hour) => { hours[hour] += count; days[day] += count; }));
  const commits = days.reduce((sum, n) => sum + n, 0), peak = values => values.indexOf(Math.max(...values));
  const series = asArray(result.series), best = series.reduce((top, b) => (b[metric] || 0) > (top?.[metric] || 0) ? b : top, null);
  const elapsed = (new Date(result.until) - new Date(result.from)) / 86400000, total = result.totals?.[metric] || 0;
  const unit = { 3600: "hour", 21600: "six hours", 86400: "day", 604800: "week" }[result.bucket_seconds] || "month";
  if (best && !(unit === "hour" && elapsed < 1.5)) definition(list, "Busiest " + unit, unit === "hour" || unit === "six hours" ? axisLabel(best.start, result.bucket_seconds) : dayFormat.format(new Date(best.start)), counted(best[metric], metric));
  if (elapsed > 1.5) definition(list, "Average day", counted(Math.round(total / elapsed), metric));
  if (commits) {
    const hour = peak(hours), night = hours.reduce((sum, n, h) => sum + (h >= 22 || h < 6 ? n : 0), 0);
    if (elapsed > 6) definition(list, "Busiest weekday", weekdayName(peak(days)), percent(days[peak(days)], commits));
    definition(list, "Busiest hour", String(hour).padStart(2, "0") + ":00", percent(hours[hour], commits));
    definition(list, "Between 22:00 and 06:00", percent(night, commits));
    if (elapsed > 6) definition(list, "On weekends", percent(days[0] + days[6], commits));
  }
  if (result.new_authors !== null && result.new_authors !== undefined) definition(list, "First-time authors", number(result.new_authors), result.totals?.authors ? "of " + number(result.totals.authors) : "");
  if (!list.childElementCount) list.append(node("p", "state", "No commits in this period."));
}
function linkedLabel(label, title, handler) {
  const button = node("button", "bar-label", label);
  button.type = "button"; button.title = title;
  button.addEventListener("click", handler);
  return button;
}
function findCommitUsers(q, field) { location.hash = "commit-users?" + query({ q, field }); }

function renderStatistics() {
  const { result, metric } = statistics;
  if (!result) return;
  const totals = result.totals || {}, before = result.previous || {}, summary = result.summary || {};
  for (const button of $$("[data-stats-metric]")) button.setAttribute("aria-pressed", String(button.dataset.statsMetric === metric));
  for (const key of Object.keys(statMetrics)) {
    text("#stats-total-" + key, number(totals[key]));
    text("#stats-delta-" + key, change(totals[key] || 0, before[key] || 0));
  }
  text("#stats-previous-label", result.range === "custom" ? "The same length of time before" : "The " + statPeriods[result.range] + " before");
  renderTimeline($("#stats-timeline"), result, metric);
  const figures = $("#stats-figures"); clear(figures);
  for (const [label, key] of [["Force-pushes", "force_pushes"], ["Deleted refs", "deletions"], ["Commit authors", "authors"], ["People with events", "people"], ["Active repositories", "repositories"]]) {
    definition(figures, label, number(totals[key] || 0), change(totals[key] || 0, before[key] || 0), "figure");
  }
  const filterTo = repo => openStatistics({ repository: targetName(repo.owner, repo.name) });
  renderBars($("#stats-repos"), asArray(result.top_repositories), "No repository activity in this period.",
    repo => linkedLabel(targetName(repo.owner, repo.name), "Show statistics for this repository", () => filterTo(repo)),
    repo => (repo.commits || 0) + (repo.events || 0) + (repo.ref_changes || 0),
    repo => [counted(repo.commits || 0, "commits"), counted(repo.events || 0, "events"), counted(repo.ref_changes || 0, "ref_changes")].join(", "));
  renderBars($("#stats-types"), asArray(result.event_types), "No GitHub events in this period.", item => node("span", "bar-label", eventName(item.label)), item => item.count || 0);
  renderBars($("#stats-actors"), asArray(result.top_actors), "No GitHub events in this period.",
    item => linkedLabel(item.label, "Find in Commit users", () => findCommitUsers(item.label, "login")), item => item.count || 0);
  renderBars($("#stats-authors"), asArray(result.top_authors), "No archived commits in this period.",
    item => item.email ? linkedLabel(item.name || item.email, "Find in Commit users", () => findCommitUsers(item.email, "email")) : node("span", "bar-label", item.name || "Unknown"),
    item => item.commits || 0, item => item.email || "");
  renderBars($("#stats-domains"), asArray(result.email_domains), "No author emails in this period.",
    item => linkedLabel(item.label, "Find everyone at this domain", () => findCommitUsers("*@" + item.label, "email")), item => item.count || 0);
  const kinds = { update: "Fast-forward", create: "Created", force_push: "Force-push", delete: "Deleted" };
  renderBars($("#stats-kinds"), asArray(result.ref_kinds), "No ref updates in this period.", item => node("span", "bar-label", kinds[item.label] || item.label), item => item.count || 0);
  renderHeatmap($("#stats-heatmap"), result.heatmap);
  renderPatterns($("#stats-patterns"), result, metric);
  const rewrites = asArray(result.recent_rewrites), list = $("#stats-rewrites"), key = JSON.stringify(rewrites);
  if (list.dataset.renderKey !== key) {
    clear(list);
    if (!rewrites.length) showState(list, "No force-pushes or deletions in this period.");
    else for (const ref of rewrites) list.append(refRow(ref));
    list.dataset.renderKey = key;
  }
  renderPolling($("#stats-polling"), result.polling);
  text("#stats-now", "In the last hour: " + counted(summary.commits_hour || 0, "commits") + ", " + counted(summary.events_hour || 0, "events") + " and " + counted(summary.ref_changes_hour || 0, "ref_changes"));
}
function statisticsHash() {
  const { range, from, to, repository, metric } = statistics;
  return "#statistics?" + query({ range, ...(range === "custom" ? { from, to } : {}), repository, metric: metric === "commits" ? "" : metric });
}
function openStatistics(values) {
  Object.assign(statistics, values);
  const hash = statisticsHash();
  if (location.hash === hash) loadStatistics(); else location.hash = hash;
}
function readStatisticsHash(params) {
  const range = params.get("range"), metric = params.get("metric");
  if (range === "custom" || Object.hasOwn(statPeriods, range || "")) statistics.range = range;
  statistics.from = params.get("from") || statistics.from;
  statistics.to = params.get("to") || statistics.to;
  statistics.repository = params.get("repository") || "";
  statistics.metric = Object.hasOwn(statMetrics, metric || "") ? metric : "commits";
}
function syncStatisticsForm() {
  const form = $("#stats-filter").elements;
  for (const button of $$("[data-stats-range]")) button.setAttribute("aria-pressed", String(button.dataset.statsRange === statistics.range));
  $("#stats-custom").hidden = statistics.range !== "custom";
  form.from.value = statistics.from; form.to.value = statistics.to;
  if (document.activeElement !== form.repository) form.repository.value = statistics.repository;
}
async function loadStatistics(quiet = false) {
  const serial = ++statistics.serial, chart = $("#stats-timeline"), status = $("#stats-status");
  clearTimeout(statistics.retry);
  if (!quiet) syncStatisticsForm();
  const { range, from, to, repository } = statistics;
  const path = "/api/statistics?" + query({ range, ...(range === "custom" ? { from, to } : {}), repository, tz: timeZoneOffset() });
  if (!statistics.result) showState(chart, "Loading statistics…");
  if (!quiet) $("#page-statistics").querySelector(".chart-panel").setAttribute("aria-busy", String(Boolean(statistics.result)));
  try {
    const result = await pageRequest(path);
    if (serial !== statistics.serial || state.route !== "statistics") return true;
    status.hidden = true;
    if (result.building) {
      // Older history is still being read. Ask again shortly.
      if (!statistics.result || !quiet) {
        statistics.result = null; statistics.key = "";
        showState(chart, "Reading older history, " + Math.floor(100 * (result.progress || 0)) + "% done. This happens once after the panel starts.");
        text("#stats-readout", "Shorter periods are ready first");
      }
      statistics.retry = setTimeout(() => { if (state.route === "statistics") loadStatistics(true); }, 2000);
    } else {
      const key = path + JSON.stringify({ ...result, generated_at: "", until: "" });
      if (key !== statistics.key || !quiet) { statistics.result = result; statistics.key = key; renderStatistics(); }
      $("#stats-export").disabled = false;
    }
    return true;
  } catch (error) {
    if (serial !== statistics.serial || error.name === "AbortError") return true;
    status.textContent = "Could not load statistics: " + friendlyError(error); status.hidden = false;
    if (!statistics.result) showState(chart, "Statistics are unavailable.", true);
    return false;
  } finally {
    if (serial === statistics.serial) $("#page-statistics").querySelector(".chart-panel").removeAttribute("aria-busy");
  }
}
function exportStatistics() {
  const { result } = statistics;
  if (!result) return;
  const keys = ["commits", "events", "ref_changes", "force_pushes"], previous = asArray(result.previous_series);
  const lines = [["start", ...keys, "previous_start", ...keys.map(key => "previous_" + key)].join(",")];
  asArray(result.series).forEach((bucket, i) => lines.push([bucket.start, ...keys.map(key => bucket[key] || 0), previous[i]?.start || "", ...keys.map(key => previous[i]?.[key] || 0)].join(",")));
  const link = node("a"), url = URL.createObjectURL(new Blob([lines.join("\r\n") + "\r\n"], { type: "text/csv" }));
  link.href = url;
  link.download = ["statistics", result.repository.replace("/", "-"), dateValue(result.from), dateValue(new Date(result.until) - 1)].filter(Boolean).join("-") + ".csv";
  link.click();
  setTimeout(() => URL.revokeObjectURL(url), 1000);
}

function renderCalendar() {
  const container = $("#calendar"), metric = $("#calendar-metric").value, days = calendar.days;
  if (!days) return;
  clear(container);
  const values = days.map(day => day[metric] || 0), level = heatLevels(values), cell = 16, left = 32, top = 20;
  const weeks = Math.ceil(days.length / 7), chart = svgNode("svg", { viewBox: `0 0 ${left + weeks * cell} ${top + 7 * cell}`, class: "calendar-chart", role: "img", "aria-label": "One square per day for the last year" });
  for (const day of [0, 2, 4]) chart.append(svgText(0, top + day * cell + 11, weekdayName(day + 1, "short"), "start", ""));
  let labelled = -4;
  days.forEach((day, index) => {
    const week = Math.floor(index / 7), date = calendarDate(day.date);
    if (Number(day.date.slice(8)) <= 7 && index % 7 === 0 && week - labelled >= 3 && week < weeks - 1) {
      chart.append(svgText(left + week * cell, 11, formatter({ month: "short" }).format(date), "start", "")); labelled = week;
    }
    const square = svgNode("rect", { x: left + week * cell, y: top + (index % 7) * cell, width: cell - 3, height: cell - 3, rx: 2, class: "level-" + level(values[index]) });
    const title = svgNode("title"); title.textContent = longDayFormat.format(date) + ": " + counted(values[index], metric);
    square.append(title);
    square.addEventListener("click", () => openStatistics({ range: "custom", from: day.date, to: day.date, repository: "", metric }));
    chart.append(square);
  });
  container.append(chart);
  container.scrollLeft = container.scrollWidth;
  const total = values.reduce((sum, n) => sum + n, 0), best = values.indexOf(Math.max(...values));
  let longest = 0, run = 0;
  for (const value of values) { run = value ? run + 1 : 0; longest = Math.max(longest, run); }
  text("#calendar-summary", total ? counted(total, metric) + ". Busiest day " + longDayFormat.format(calendarDate(days[best].date)) + " with " + number(values[best]) +
    ". Longest run " + number(longest) + (longest === 1 ? " day" : " days") : "No " + statMetrics[metric].name + " in the last year");
}
async function loadCalendar() {
  if (calendar.days && Date.now() - calendar.loadedAt < 600000) return;
  const serial = ++calendar.serial;
  clearTimeout(calendar.retry);
  try {
    const result = await request("/api/activity-calendar?" + query({ tz: timeZoneOffset() }));
    if (serial !== calendar.serial) return;
    if (result.building) {
      const message = "Reading history, " + Math.floor(100 * (result.progress || 0)) + "% done";
      text("#calendar-summary", message); showState($("#calendar"), message);
      calendar.retry = setTimeout(() => { if (state.route === "overview") loadCalendar(); }, 2000);
      return;
    }
    calendar.days = asArray(result.days); calendar.loadedAt = Date.now();
    renderCalendar();
  } catch (error) {
    if (serial !== calendar.serial || calendar.days) return;
    text("#calendar-summary", "Could not be loaded");
    showState($("#calendar"), "Could not load the calendar: " + friendlyError(error), true);
  }
}

function setupStatistics() {
  const form = $("#stats-filter"), today = new Date(), repository = form.elements.repository;
  form.elements.from.max = form.elements.to.max = dateValue(today);
  statistics.to = dateValue(today);
  statistics.from = dateValue(today).slice(0, 8) + "01";
  for (const button of $$("[data-stats-range]")) button.addEventListener("click", () => openStatistics({ range: button.dataset.statsRange }));
  for (const button of $$("[data-stats-metric]")) button.addEventListener("click", () => {
    statistics.metric = button.dataset.statsMetric;
    history.replaceState(null, "", statisticsHash());
    renderStatistics();
  });
  form.addEventListener("submit", event => {
    event.preventDefault();
    const values = { repository: repository.value.trim() };
    if (statistics.range === "custom") {
      const from = form.elements.from.value, to = form.elements.to.value;
      if (!from || !to || from > to) {
        const status = $("#stats-status");
        status.textContent = "Choose a start date and an end date that is not before it."; status.hidden = false;
        return;
      }
      Object.assign(values, { from, to });
    }
    openStatistics(values);
  });
  let timer;
  repository.addEventListener("input", () => {
    clearTimeout(timer);
    if (!repository.value) return void openStatistics({ repository: "" });
    timer = setTimeout(async () => {
      try {
        const data = await request("/api/filter-options?" + query({ q: repository.value.trim(), limit: 20 }));
        $("#stats-repository-options").replaceChildren(...asArray(data.repositories).map(repo => {
          const option = node("option"); option.value = targetName(repo.owner, repo.name); return option;
        }));
      } catch (_) { /* Suggestions are optional. */ }
    }, 250);
  });
  repository.addEventListener("change", () => { if (repository.value.trim() !== statistics.repository) openStatistics({ repository: repository.value.trim() }); });
  $("#stats-export").addEventListener("click", exportStatistics);
  $("#stats-all-rewrites").addEventListener("click", () => {
    const refs = $("#ref-filter"), [owner, name] = statistics.repository.split("/");
    refs.reset();
    refs.elements.owner.value = owner || ""; refs.elements.repository.value = name || ""; refs.elements.kind.value = "force_push";
    state.refFilters = { sort: "newest", kind: "force_push", owner, repository: name }; state.refOffset = 0;
    location.hash = "refs";
  });
  $("#calendar-metric").addEventListener("change", renderCalendar);
  let resize;
  window.addEventListener("resize", () => { clearTimeout(resize); resize = setTimeout(() => { if (state.route === "statistics" && statistics.result) renderTimeline($("#stats-timeline"), statistics.result, statistics.metric); }, 100); });
}
