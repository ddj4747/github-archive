"use strict";

const $ = (selector, root = document) => root.querySelector(selector);
const $$ = (selector, root = document) => Array.from(root.querySelectorAll(selector));
const pageSize = 20;
const targetPageSize = 5;
const peopleLookahead = 32;
const searchIdleMs = 900;
const state = { route: "overview", eventOffset: 0, refOffset: 0, targetOffset: 0, userOffset: 0, eventMore: false, refMore: false, targetMore: false, userMore: false, eventFilters: {}, refFilters: { sort: "newest" }, config: null, targets: null, repo: null, historyOffset: 0, historyMore: false, selectedSHA: "", sourcePath: "", sourceRequest: 0, searchRequest: 0, refreshing: false };
const titles = { overview: "Overview", statistics: "Statistics", workers: "Workers", activity: "Activity", refs: "Ref history", credentials: "Credentials", "commit-users": "Commit users", targets: "Targets", repository: "Repository" };
Object.assign(state, { credentialOffset: 0, credentialFilters: {}, credentialRequest: 0 });
Object.assign(state, { commitUserOffset: 0, commitUserFilters: {}, commitUserRequest: 0, commitUserMore: false, commitUserTyping: false });

function node(tag, className, value) {
  const element = document.createElement(tag);
  if (className) element.className = className;
  if (value !== undefined) element.textContent = String(value);
  return element;
}
function clear(element) { element.replaceChildren(); }
function text(selector, value) { $(selector).textContent = String(value); }
function showState(container, message, error = false) {
  delete container.dataset.renderKey;
  clear(container);
  container.append(node("div", "state" + (error ? " error" : ""), message));
}
function notice(message, error = false) {
  const el = $("#notice");
  el.textContent = message;
  el.classList.toggle("error", error);
  el.hidden = false;
}
function friendlyError(error) { return error instanceof Error ? error.message : "An unexpected error occurred."; }
async function request(path, options) {
  const response = await fetch(path, options);
  if (!response.ok) {
    let message = "Request failed (" + response.status + ").";
    const type = response.headers.get("content-type") || "";
    try {
      if (type.includes("json")) {
        const result = await response.json();
        if (typeof result.error === "string" && result.error.length < 500) message = result.error;
      } else {
        const result = await response.text();
        if (result && result.length < 500) message = result;
      }
    } catch (_) { /* Keep the status-based error. */ }
    const error = new Error(message);
    error.status = response.status;
    error.retryAfter = response.headers.get("Retry-After") || "";
    throw error;
  }
  return response.status === 204 ? null : response.json();
}
// Share identical in-flight refreshes. Abort obsolete reads so back-to-back
// filters and navigation don't leave expensive searches running on the server.
const pendingPages = new Map();
function pageRequest(path) {
  const key = path.split("?", 1)[0];
  const previous = pendingPages.get(key);
  if (previous?.path === path && !previous.controller.signal.aborted) return previous.promise;
  previous?.controller.abort();
  const controller = new AbortController();
  const promise = request(path, { signal: controller.signal }).finally(() => {
    if (pendingPages.get(key)?.controller === controller) pendingPages.delete(key);
  });
  pendingPages.set(key, { path, controller, promise });
  return promise;
}
function query(values) {
  const params = new URLSearchParams();
  for (const [key, value] of Object.entries(values)) if (value !== "" && value !== null && value !== undefined) params.set(key, String(value));
  return params.toString();
}
const dateFormatter = new Intl.DateTimeFormat(undefined, { year: "numeric", month: "short", day: "numeric", hour: "2-digit", minute: "2-digit" });
const numberFormatter = new Intl.NumberFormat();
function compactTime(value) {
  if (!value) return "Time unavailable";
  const date = new Date(value);
  if (Number.isNaN(date.getTime())) return String(value);
  return dateFormatter.format(date);
}
function number(value) { return Number.isFinite(Number(value)) ? numberFormatter.format(Number(value)) : "—"; }
function eventName(value) { return String(value || "Activity").replace(/Event$/, "").replace(/([a-z])([A-Z])/g, "$1 $2"); }
function targetName(owner, name) { return [owner, name].filter(Boolean).join("/"); }
function captureListFocus(container) {
  const active = document.activeElement;
  if (!active || !container.contains(active)) return null;
  const row = active.closest("[data-row-key]");
  if (!row) return null;
  if (active.tagName !== "BUTTON") return null;
  const buttons = Array.from(row.querySelectorAll("button")).filter(button => button.textContent === active.textContent);
  return { key: row.dataset.rowKey, label: active.textContent, index: buttons.indexOf(active) };
}
function restoreListFocus(container, saved) {
  if (!saved || saved.index < 0) return;
  const row = Array.from(container.querySelectorAll("[data-row-key]")).find(item => item.dataset.rowKey === saved.key);
  const button = row && Array.from(row.querySelectorAll("button")).filter(item => item.textContent === saved.label)[saved.index];
  if (button) button.focus({ preventScroll: true });
}

function setupTargetControls() {
  const repoFilters = node("form", "target-filters"); repoFilters.id = "target-filters"; repoFilters.setAttribute("role", "search");
  const repoLabel = node("label", "", "Search repositories"), repoInput = node("input");
  repoInput.name = "q"; repoInput.placeholder = "Owner or repository name"; repoInput.autocomplete = "off"; repoLabel.append(repoInput);
  const statusLabel = node("label", "", "Monitoring status"), status = node("select"); status.name = "status";
  for (const [value, label] of [["", "All statuses"], ["configured", "Configured"], ["discovered", "Discovered"], ["paused", "Paused"], ["archived", "Archive only"]]) {
    const option = node("option", "", label); option.value = value; status.append(option);
  }
  statusLabel.append(status); repoFilters.append(repoLabel, statusLabel); $("#configured-repos").before(repoFilters);
  const userFilter = node("div", "target-filters"), userLabel = node("label", "", "Search people"), userInput = node("input");
  userInput.id = "target-user-filter"; userInput.placeholder = "Filter configured people"; userInput.autocomplete = "off";
  userLabel.append(userInput); userFilter.append(userLabel); $("#configured-users").before(userFilter);
  let timer;
  const changed = offset => {
    clearTimeout(timer);
    state.targetRequest = (state.targetRequest || 0) + 1;
    state[offset] = 0;
    if (offset === "userOffset") state.userPageStarts = [];
    state.targetTyping = true;
    timer = setTimeout(() => { state.targetTyping = false; loadTargets(); }, searchIdleMs);
  };
  repoInput.addEventListener("input", () => changed("targetOffset"));
  status.addEventListener("change", () => changed("targetOffset"));
  userInput.addEventListener("input", () => changed("userOffset"));
  repoFilters.addEventListener("submit", event => { event.preventDefault(); clearTimeout(timer); state.targetTyping = false; state.targetOffset = 0; loadTargets(); });
}

function setupRecentRefs() {
  const section = node("article", "panel recent-refs"), heading = node("div", "panel-heading");
  const description = node("div"); description.append(node("div", "section-kicker", "OBSERVED IN LOCAL MIRRORS"), node("h2", "", "Git ref changes"), node("p", "panel-description", "Changes detected by the archiver can appear here before GitHub publishes an activity event."));
  heading.append(description);
  const note = node("div", "panel-foot"); note.id = "recent-refs-note";
  const list = node("div", "ref-list"); list.id = "recent-refs-list";
  section.append(heading, list, note); $("#event-filter").closest(".panel").before(section);
}

function eventRow(event) {
  const row = node("div", "activity-row");
  row.dataset.rowKey = JSON.stringify([event.scope, event.event_id]);
  const icon = node("div", "activity-icon", "◷"); icon.setAttribute("aria-hidden", "true");
  const body = node("div", "activity-body");
  const title = node("button", "event-open row-title", eventName(event.event_type)); title.type = "button";
  title.setAttribute("aria-label", "View " + eventName(event.event_type) + " event " + (event.event_id || ""));
  title.addEventListener("click", () => openEvent(event));
  const detail = node("div", "row-subtitle");
  if (event.login) detail.append(document.createTextNode(event.login + " · "));
  if (event.repo_owner && event.repo_name) detail.append(repoLink({ owner: event.repo_owner, name: event.repo_name }));
  else detail.append(document.createTextNode(event.scope || "GitHub"));
  if (event.event_id) detail.append(document.createTextNode(" · #" + event.event_id));
  body.append(title, detail);
  row.append(icon, body, node("time", "row-time", compactTime(event.at)));
  return row;
}
function openEvent(event) {
  const target = $("#event-state");
  target.hidden = false; target.replaceChildren(node("div", "", "Checking whether this event has an archived commit…"));
  const requestID = state.eventStateRequest = (state.eventStateRequest || 0) + 1;
  text("#dialog-title", eventName(event.event_type));
  const meta = $("#dialog-meta");
  meta.textContent = [event.scope, event.event_id ? "Event " + event.event_id : "", compactTime(event.at)].filter(Boolean).join("  ·  ");
  $("#event-repository").hidden = true;
  text("#dialog-raw", "Loading event…");
  const key = query({ scope: event.scope, event_id: event.event_id });
  request("/api/events?" + key + "&limit=1").then(result => {
    if (requestID !== state.eventStateRequest || !$("#event-dialog").open) return;
    if (result.items.length) renderEventBody(result.items[0]);
    else text("#dialog-raw", "Event unavailable.");
  }).catch(error => {
    if (requestID === state.eventStateRequest && $("#event-dialog").open) text("#dialog-raw", friendlyError(error));
  });
  $("#event-dialog").showModal();
  request("/api/event-state?" + key).then(result => {
    if (requestID === state.eventStateRequest && $("#event-dialog").open) renderArchivedState(target, result);
  }).catch(error => {
    if (requestID === state.eventStateRequest && $("#event-dialog").open) target.textContent = "Could not check archived state: " + friendlyError(error);
  });
}
function renderEventBody(event) {
  let raw = event.raw || "No raw event available.";
  let parsed;
  try { parsed = JSON.parse(raw); raw = JSON.stringify(parsed, null, 2); } catch (_) { /* Show the original text. */ }
  const link = $("#event-repository");
  const repoName = event.repo_owner && event.repo_name ? targetName(event.repo_owner, event.repo_name) :
    parsed?.repo?.name || (event.scope?.startsWith("repo:") ? event.scope.slice(5) : "");
  const validRepo = typeof repoName === "string" && /^[\w.-]+\/[\w.-]+$/.test(repoName);
  link.hidden = !validRepo;
  link.onclick = null;
  if (validRepo) {
    const [owner, name] = repoName.split("/");
    link.textContent = "Open repository · " + repoName;
    link.onclick = () => {
      $("#event-dialog").close();
      openRepository({ owner, name });
    };
  }
  text("#dialog-raw", raw);
}
function renderEvents(container, items, empty) {
  const key = JSON.stringify(items);
  if (container.dataset.renderKey === key) return;
  const focus = captureListFocus(container);
  clear(container);
  if (!Array.isArray(items) || !items.length) return showState(container, empty);
  for (const event of items) container.append(eventRow(event));
  container.dataset.renderKey = key;
  restoreListFocus(container, focus);
}
function refRow(ref) {
  const row = node("div", "ref-row");
  row.dataset.rowKey = JSON.stringify([ref.owner, ref.name, ref.ref_name, ref.old_sha, ref.new_sha]);
  const icon = node("div", "activity-icon", "⑂"); icon.setAttribute("aria-hidden", "true");
  const body = node("div", "ref-body");
  body.append(repoLink(ref), node("div", "row-subtitle", ref.ref_name || "Unknown ref"));
  const shas = node("div", "sha");
  shas.append(document.createTextNode(ref.old_sha || "∅"), node("span", "sha-sep", "→"), document.createTextNode(ref.new_sha || "∅"));
  body.append(shas);
  const actions = node("div", "ref-state-actions");
  const output = node("div", "archived-state-result");
  let stateRequest = 0;
  const check = async side => {
    const id = ++stateRequest;
    output.textContent = "Checking archived " + side + " state…";
    try {
      // Empty IDs are part of a ref change's identity and must reach the server.
      const params = new URLSearchParams({ owner: ref.owner || "", name: ref.name || "", ref_name: ref.ref_name || "", old_sha: ref.old_sha || "", new_sha: ref.new_sha || "", side });
      const result = await request("/api/ref-state?" + params.toString());
      if (id === stateRequest) renderArchivedState(output, result);
    } catch (error) { if (id === stateRequest) output.textContent = "Could not check archived state: " + friendlyError(error); }
  };
  actions.append(action("Before", () => check("before")), action("After", () => check("after")));
  body.append(actions, output);
  const source = { observation: "Observed", github_push: "GitHub push", tip_commit: "Tip commit date" }[ref.time_source];
  if (source && ref.timeline_at) {
    const date = node("time", "row-subtitle", source + " · " + compactTime(ref.timeline_at));
    date.dateTime = ref.timeline_at;
    body.append(date);
  } else if (Object.hasOwn(ref, "detected_at")) {
    body.append(node("div", "row-subtitle", "Change date unavailable"));
  }
  row.append(icon, body, node("span", "kind " + (["force_push", "delete"].includes(ref.kind) ? ref.kind : ""), String(ref.kind || "change").replaceAll("_", " ")));
  return row;
}
function repoLink(repo) {
  const repoButton = node("button", "repo-link", targetName(repo.owner, repo.name));
  repoButton.type = "button";
  repoButton.addEventListener("click", () => openRepository(repo));
  return repoButton;
}
function repoRow(repo, options = {}) {
  const row = node("div", "target-row");
  row.dataset.rowKey = JSON.stringify([repo.owner, repo.name]);
  const icon = node("div", "target-icon", "▣"); icon.setAttribute("aria-hidden", "true");
  const body = node("div", "target-body");
  body.append(repoLink(repo));
  const subtitle = [options.source, options.inactive ? "Not monitored · archive retained" : options.excluded ? (options.manual ? "Auto-monitoring paused · configured target active" : "Auto-monitoring paused · archive retained") : "", repo.last_synced ? "Last successful sync " + compactTime(repo.last_synced) : "", repo.last_polled ? "Last attempt " + compactTime(repo.last_polled) : ""].filter(Boolean).join(" · ");
  body.append(node("div", "row-subtitle", subtitle || "Repository mirror"));
  row.append(icon, body);
  if (options.actions) {
    const actions = node("div", "target-actions");
    actions.append(action("View log", () => viewLog({ owner: repo.owner, name: repo.name }, targetName(repo.owner, repo.name))));
    actions.append(action("Download bundle", () => bundle(repo)));
    if (options.manual) actions.append(action("Edit", () => editTarget("repo", repo)));
    if (options.manual) actions.append(action("Remove", () => removeRepo(repo), true));
    if (options.user) actions.append(action(options.excluded ? "Resume auto-monitoring" : "Stop auto-monitoring", () => toggleExcluded(repo, options.user, !options.excluded)));
    row.append(actions);
  }
  return row;
}
function action(label, handler, danger = false) {
  const button = node("button", "target-action" + (danger ? " danger" : ""), label);
  button.type = "button";
  button.addEventListener("click", handler);
  return button;
}
function bundle(repo) {
  window.location.assign("/api/repository/bundle?" + query({ owner: repo.owner, name: repo.name }));
}
function archivedDownload(value, endpoint) {
  window.location.assign("/api/repository/" + endpoint + "?" + query({ owner: value.owner, name: value.name, sha: value.sha }));
}
function renderArchivedState(container, value) {
  clear(container);
  if (!value.available) {
    container.append(node("div", "archived-state-explanation", value.reason || "No archived commit is available for this state."));
    return;
  }
  container.append(node("div", "archived-state-explanation", "Files at " + value.sha.slice(0, 12) + (value.ref ? " on " + value.ref : "") + ". Other refs may have differed."));
  const actions = node("div", "archived-state-buttons");
  actions.append(action("Browse files", () => {
    if ($("#event-dialog").open) $("#event-dialog").close();
    openRepository({ owner: value.owner, name: value.name }, value);
  }), action("Download ZIP", () => archivedDownload(value, "snapshot")), action("Download commit bundle", () => archivedDownload(value, "commit-bundle")));
  container.append(actions);
}
async function viewLog(target, name) {
  try {
    const result = await request("/api/log?" + query(target));
    text("#dialog-title", "Target log");
    text("#dialog-meta", name);
    text("#dialog-raw", result.text || "No log entries yet.");
    $("#event-repository").hidden = true;
    state.eventStateRequest = (state.eventStateRequest || 0) + 1;
    $("#event-state").hidden = true;
    $("#event-dialog").showModal();
  } catch (error) { notice("Could not load target log: " + friendlyError(error), true); }
}
function pageButton(prefix, offset, more, size = pageSize) {
  text("#" + prefix + "-page-label", "Page " + (Math.floor(offset / size) + 1));
  $("#" + prefix + "-prev").disabled = offset <= 0;
  $("#" + prefix + "-next").disabled = !more;
}
async function loadStats(quiet = false) {
  try {
    const result = await request("/api/stats");
    text("#stat-events", number(result.events)); text("#nav-events", number(result.events));
    text("#stat-refs", number(result.refs)); text("#stat-repos", number(result.repositories)); text("#stat-users", number(result.users));
    const label = $("#worker-label"), dot = $("#worker-dot");
    const detail = node("small", "", result.worker_running ? "Collecting configured targets" : "Start the archiver to collect activity");
    label.replaceChildren(document.createTextNode(result.worker_running ? "Archiver running" : "Archiver stopped"), detail);
    dot.classList.toggle("offline", !result.worker_running);
    $("#worker-guidance").hidden = Boolean(result.worker_running);
    return true;
  } catch (error) {
    const label = $("#worker-label");
    label.replaceChildren(document.createTextNode("Status unavailable"), node("small", "", "Could not reach the local panel"));
    $("#worker-dot").classList.add("offline");
    if (!quiet) notice("Could not load archive totals: " + friendlyError(error), true);
    return false;
  }
}
async function loadOverview(quiet = false) {
  const requestID = state.overviewRequest = (state.overviewRequest || 0) + 1;
  const activity = $("#recent-activity");
  if (!quiet) showState(activity, "Loading activity…");
  const stats = loadStats(quiet);
  const recent = pageRequest("/api/events?" + query({ summary: 1, limit: 6, offset: 0 })).then(result => { if (requestID !== state.overviewRequest) return false; renderEvents(activity, result.items, "No activity recorded yet. Events will appear here as targets are polled."); return true; })
    .catch(error => { if (requestID === state.overviewRequest && !quiet) showState(activity, "Could not load activity: " + friendlyError(error), true); return false; });
  const targets = pageRequest("/api/targets?limit=6&offset=0").then(result => {
    if (requestID !== state.overviewRequest) return false;
    const container = $("#overview-repos"), repos = asArray(result.repositories), key = JSON.stringify(repos), focus = captureListFocus(container);
    if (container.dataset.renderKey === key) return true;
    clear(container);
    if (!repos.length) showState(container, "No repositories yet. Add a target to get started.");
    else { for (const repo of repos) container.append(repoRow(repo, { source: repo.status || repo.source })); container.dataset.renderKey = key; restoreListFocus(container, focus); }
    return true;
  }).catch(error => { if (requestID === state.overviewRequest && !quiet) showState($("#overview-repos"), "Could not load targets: " + friendlyError(error), true); return false; });
  const results = await Promise.all([stats, recent, targets]);
  return results.every(Boolean);
}
async function loadEvents(quiet = false) {
  loadRecentRefs(quiet);
  const requestID = state.eventRequest = (state.eventRequest || 0) + 1;
  const list = $("#event-list"); if (!quiet) showState(list, "Loading events…");
  try {
    const result = await pageRequest("/api/events?" + query({ ...state.eventFilters, summary: 1, limit: pageSize, offset: state.eventOffset }));
    if (requestID !== state.eventRequest) return false;
    renderEvents(list, result.items, "No events match these filters.");
    state.eventMore = Boolean(result.has_more);
  } catch (error) { if (requestID !== state.eventRequest) return false; if (!quiet) { state.eventMore = false; showState(list, "Could not load events: " + friendlyError(error), true); } return false; }
  pageButton("event", state.eventOffset, state.eventMore);
  return true;
}
async function loadRecentRefs(quiet = false) {
  const requestID = state.recentRefsRequest = (state.recentRefsRequest || 0) + 1;
  const list = $("#recent-refs-list"), note = $("#recent-refs-note"), f = state.eventFilters;
  if ((f.type && f.type !== "PushEvent") || f.login) {
    showState(list, "Ref observations do not have a GitHub actor or event type and are hidden for these filters.");
    note.textContent = "Clear the event type and actor filters to see recent ref changes.";
    return true;
  }
  note.textContent = "Date filters use the date shown on each row. Event text and scope apply only to GitHub events below.";
  if (!quiet) showState(list, "Loading recent ref changes…");
  try {
    const result = await pageRequest("/api/recent-ref-changes?" + query({
      repo_owner: f.repo_owner, repo_name: f.repo_name, from: f.from, before: f.before, sort: f.sort, limit: 6, offset: 0
    }));
    if (requestID !== state.recentRefsRequest) return false;
    const key = JSON.stringify(result.items), focus = captureListFocus(list);
    if (list.dataset.renderKey === key) return true;
    clear(list);
    const items = asArray(result.items);
    if (!items.length) showState(list, "No matching ref observations yet.");
    else { for (const ref of items) list.append(refRow({ ...ref, detected_at: ref.detected_at || "" })); list.dataset.renderKey = key; restoreListFocus(list, focus); }
    return true;
  } catch (error) { if (requestID !== state.recentRefsRequest) return false; if (!quiet) showState(list, "Could not load recent ref observations: " + friendlyError(error), true); return false; }
}
async function loadRefs(quiet = false) {
  const requestID = state.refRequest = (state.refRequest || 0) + 1;
  const list = $("#ref-list"); if (!quiet) showState(list, "Loading ref changes…");
  try {
    const result = await pageRequest("/api/refs?" + query({ ...state.refFilters, limit: pageSize, offset: state.refOffset }));
    if (requestID !== state.refRequest) return false;
    const key = JSON.stringify(result.items), focus = captureListFocus(list);
    if (list.dataset.renderKey !== key) {
      clear(list);
      if (!Array.isArray(result.items) || !result.items.length) {
        const dates = state.refFilters;
        const datedOnly = (dates.from || dates.before) && !dates.include_undated;
        showState(list, datedOnly ?
          "No dated changes match. Select Include undated changes and apply the filters to see older records." :
          "No ref changes match these filters.");
      }
      else { for (const ref of result.items) list.append(refRow(ref)); list.dataset.renderKey = key; restoreListFocus(list, focus); }
    }
    state.refMore = Boolean(result.has_more);
  } catch (error) { if (requestID !== state.refRequest) return false; if (!quiet) { state.refMore = false; showState(list, "Could not load ref changes: " + friendlyError(error), true); } return false; }
  pageButton("ref", state.refOffset, state.refMore);
  return true;
}
function commitUserRow(user) {
  const details = node("details", "commit-user");
  details.dataset.userKey = String(user.id || JSON.stringify([user.kind, user.login, user.name]));
  const summary = node("summary"), title = node("span", "row-title", user.login || user.name || asArray(user.names)[0] || "Unnamed identity");
  const emails = asArray(user.emails), pusher = user.kind === "pusher";
  summary.append(title, node("span", "kind", pusher ? "GitHub pusher" : "Git identity"),
    node("span", "row-subtitle", number(emails.length) + " emails · " + number(user.commits) + " commits · " + number(asArray(user.repositories).length) + " repositories"));
  details.append(summary);
  details.append(node("p", "row-subtitle", pusher ?
    "Emails observed in commits this account pushed — not verified email ownership. Dates refer to archived pushes." :
    "Unverified author/committer identity. Entries are grouped by exact email, not by display name. Dates come from commits or archived event evidence."));
  const names = asArray(user.names);
  if (names.length) details.append(node("p", "row-subtitle", "Recorded names: " + names.join(" · ")));
  if (!pusher && !emails.length) details.append(node("p", "row-subtitle",
    "Name-only evidence: matching names can represent unrelated people."));
  const sourceNames = { git: "local Git metadata", event: "archived event metadata", push: "archived push" };
  const sources = asArray(user.sources);
  if (sources.length) details.append(node("p", "row-subtitle", "Evidence: " + sources.map(source => sourceNames[source] || source).join(" · ")));
  if (user.first_seen || user.last_seen) details.append(node("p", "row-subtitle",
    "First: " + compactTime(user.first_seen) + " · Last: " + compactTime(user.last_seen)));
  const list = node("ul", "commit-user-emails");
  for (const email of emails) {
    const row = node("li"), address = node("code", "", email.email || "(No email recorded)");
    row.append(address, node("div", "row-subtitle", [
      asArray(email.roles).join(" / "), asArray(email.names).join(" · "), number(email.commits) + " commits"
    ].filter(Boolean).join(" · ")));
    if (email.first_seen || email.last_seen) row.append(node("div", "row-subtitle",
      "First recorded: " + compactTime(email.first_seen) + " · Last recorded: " + compactTime(email.last_seen)));
    list.append(row);
  }
  if (emails.length) details.append(list);
  else details.append(node("p", "row-subtitle", "No email was recorded in the available metadata. Missing local objects may become available after a later fetch."));
  const repos = node("div", "commit-user-repos");
  for (const repo of asArray(user.repositories)) {
    const [owner, name, extra] = String(repo).split("/");
    if (owner && name && !extra) repos.append(repoLink({ owner, name }));
  }
  details.append(repos);
  return details;
}
async function loadCommitUsers(quiet = false) {
  if (quiet && state.commitUserTyping) return true;
  const serial = ++state.commitUserRequest, offset = state.commitUserOffset, list = $("#commit-user-list");
  list.setAttribute("aria-busy", "true");
  if (!quiet) {
    // Retain the cards during a refresh so expanded rows and keyboard focus survive.
    if (!list.dataset.renderKey) showState(list, "Loading commit users…");
    $("#commit-user-prev").disabled = true;
    $("#commit-user-next").disabled = true;
  }
  try {
    const result = await pageRequest("/api/commit-users?" + query({ ...state.commitUserFilters, limit: pageSize, offset }));
    if (serial !== state.commitUserRequest || state.route !== "commit-users") return false;
    const queue = result.queue || {}, items = asArray(result.items), key = JSON.stringify(items);
    text("#commit-user-status", number(result.indexed_commits) + " commits indexed · " +
      number(queue.pending) + " repositories queued · " + number(queue.running) + " running · " +
      number(queue.failed) + " failed / awaiting retry");
    if (list.dataset.renderKey !== key) {
      const expanded = new Set($$("details[open]", list).map(el => el.dataset.userKey));
      const active = document.activeElement?.closest("#commit-user-list summary")?.parentElement?.dataset.userKey;
      clear(list);
      if (!items.length) showState(list, "No commit users match. Background workers will backfill retained history while the collector is running.");
      for (const user of items) {
        const row = commitUserRow(user);
        row.open = expanded.has(row.dataset.userKey);
        list.append(row);
      }
      list.dataset.renderKey = key;
      if (active) {
        const replacement = $$(".commit-user", list).find(el => el.dataset.userKey === active);
        if (replacement) $("summary", replacement).focus({ preventScroll: true });
      }
    }
    text("#commit-user-page-label", "Page " + (Math.floor(offset / pageSize) + 1) + " · " + number(result.total) + " users / identities");
    state.commitUserMore = offset + items.length < result.total;
    $("#commit-user-prev").disabled = offset <= 0;
    $("#commit-user-next").disabled = !state.commitUserMore;
    list.setAttribute("aria-busy", "false");
    return true;
  } catch (error) {
    if (serial === state.commitUserRequest && state.route === "commit-users") {
      text("#commit-user-status", "Could not update commit users: " + friendlyError(error));
      if (!quiet) showState(list, "Could not load commit users: " + friendlyError(error), true);
      $("#commit-user-prev").disabled = offset <= 0;
      $("#commit-user-next").disabled = true;
      state.commitUserMore = false;
      list.setAttribute("aria-busy", "false");
    }
    return false;
  }
}
function appendCredentialSource(details, finding) {
  const label = node("p", "row-subtitle", "Full source line · " + finding.path + ":" + finding.line);
  const code = node("pre", "credential-value credential-source");
  const status = node("p", "row-subtitle");
  status.setAttribute("aria-live", "polite");
  let loaded = false, loading = false;
  const render = result => {
    code.textContent = String(result.source_line ?? "");
    code.hidden = false;
    status.textContent = result.source_line_truncated
      ? "Source line exceeds the display limit; showing its first 64 KiB."
      : "Original archived source line, including its variable name and surrounding text.";
    loaded = true;
  };
  code.hidden = true;
  const retry = action("Retry source line", () => load());
  retry.hidden = true;
  const load = async () => {
    if (!details.open || loading || loaded) return;
    loading = true;
    retry.hidden = true;
    status.textContent = "Loading source line from the archived commit…";
    try {
      const result = await request("/api/credentials/source?" + query({
        owner: finding.owner, name: finding.name, sha: finding.sha,
        path: finding.path, line: finding.line
      }));
      if (!result.source_line_available) throw new Error("No saved source line or retained Git object.");
      render(result);
    } catch (error) {
      status.textContent = "Source line unavailable: " + friendlyError(error).trim() +
        " Older findings need their original local mirror. The credential above is still available.";
      retry.hidden = false;
    } finally {
      loading = false;
    }
  };
  if (finding.source_line_available) render(finding);
  else status.textContent = "The source line will load from the archived commit when expanded.";
  details.append(label, code, status, retry);
  details.addEventListener("toggle", () => { if (details.open) load(); });
  if (details.open) queueMicrotask(load);
}
async function loadCredentials(quiet = false) {
  const serial = ++state.credentialRequest, offset = state.credentialOffset, list = $("#credential-list");
  if (!quiet) showState(list, "Loading findings…");
  try {
    const result = await pageRequest("/api/credentials?" + query({ ...state.credentialFilters, grouped: 1, limit: pageSize, offset }));
    if (serial !== state.credentialRequest || state.route !== "credentials") return false;
    const queue = result.queue || {};
    const engineLabel = result.engine !== undefined && !String(result.engine).startsWith("betterleaks")
      ? "Legacy results — awaiting Betterleaks" : "Betterleaks";
    let scannerStatus = engineLabel + " · " + number(result.scanned_commits) + " commits scanned · " +
      number(queue.pending) + " repositories queued · " + number(queue.running) + " running · " +
      number(queue.failed) + " failed / awaiting retry · " + number(result.suppressed || 0) +
      (state.credentialFilters.include_suppressed ? " filtered / superseded candidates" : " filtered / superseded candidates hidden");
    if (result.rescan_pending) scannerStatus += " · full rescan in progress (run " + number(result.rescan_epoch) + ")";
    if (result.scanner_unavailable > 0) scannerStatus += " · Betterleaks is unavailable to the collector. Install it or set BETTERLEAKS_BIN, restart the collector, then rescan.";
    if (result.scanner_incompatible > 0) scannerStatus += " · Incompatible Betterleaks version. Use the supported Betterleaks 1.10.1 release, then rescan.";
    text("#credential-status", scannerStatus);
    const items = asArray(result.items), key = JSON.stringify(items);
    if (list.dataset.renderKey !== key) {
      const expanded = new Set($$("details[open]", list).map(el => el.dataset.findingKey));
      const focus = captureListFocus(list);
      const focusedFinding = list.contains(document.activeElement) && document.activeElement.tagName === "SUMMARY"
        ? document.activeElement.closest("details").dataset.findingKey : null;
      clear(list);
      if (!items.length) showState(list, "No findings match. Pending or failed scans may still contain unchecked history.");
      const groups = new Map();
      for (const finding of items) {
        const repoKey = JSON.stringify([finding.owner, finding.name]);
        let group = groups.get(repoKey);
        if (!group) {
          group = node("section", "credential-group");
          const heading = node("h2"); heading.append(repoLink(finding)); group.append(heading);
          groups.set(repoKey, group); list.append(group);
        }
        const details = node("details", "credential-finding");
        details.dataset.findingKey = JSON.stringify([finding.owner, finding.name, finding.path, finding.line, finding.kind, finding.value]);
        details.open = expanded.has(details.dataset.findingKey);
        const summary = node("summary");
        const occurrences = Number(finding.occurrences) || 1;
        summary.append(node("strong", "", String(finding.kind || "Potential secret").replaceAll("_", " ") + (finding.suppressed ? " · filtered" : "")),
          node("span", "row-subtitle", finding.path + ":" + finding.line + " · " +
            (occurrences > 1 ? number(occurrences) + " commits" : String(finding.sha || "").slice(0, 12))));
        const location = node("p", "row-subtitle", (occurrences > 1 ? "One matching commit: " : "Commit ") + finding.sha);
        details.append(summary, location, node("p", "row-subtitle", "Credential / key"),
          node("pre", "credential-value", finding.value));
        appendCredentialSource(details, finding);
        if (finding.suppressed) details.append(node("p", "row-subtitle", "Filtered: " + String(finding.suppression_reason || "low confidence").replaceAll("_", " ")));
        group.append(details);
      }
      list.dataset.renderKey = key;
      restoreListFocus(list, focus);
      if (focusedFinding) {
        const replacement = $$("details", list).find(el => el.dataset.findingKey === focusedFinding);
        if (replacement) $("summary", replacement).focus({ preventScroll: true });
      }
    }
    text("#credential-page-label", "Page " + (Math.floor(offset / pageSize) + 1) + " · " + number(result.total) + " findings");
    $("#credential-prev").disabled = offset <= 0;
    $("#credential-next").disabled = offset + items.length >= result.total;
    return true;
  } catch (error) {
    if (serial === state.credentialRequest && !quiet) {
      showState(list, "Could not load findings: " + friendlyError(error), true);
      text("#credential-status", "Scanner status unavailable.");
      $("#credential-next").disabled = true;
    }
    return false;
  }
}
function same(a, b) { return String(a || "").toLowerCase() === String(b || "").toLowerCase(); }
function asArray(value) { return Array.isArray(value) ? value : []; }
function renderTargets() {
  const config = state.config || {}, targets = state.targets || {};
  const repos = asArray(targets.repositories), users = asArray(config.users), manual = asArray(config.repositories);
  const peopleByLogin = new Map(users.map(user => [user.login.toLowerCase(), user]));
  const configured = new Set(manual.map(repo => targetName(repo.owner, repo.name).toLowerCase()));
  const repoList = $("#configured-repos"), repoFocus = captureListFocus(repoList); clear(repoList);
  for (const repo of repos) {
    const isManual = configured.has(targetName(repo.owner, repo.name).toLowerCase());
    const sourceUser = peopleByLogin.get(repo.source.toLowerCase()) || peopleByLogin.get(repo.owner.toLowerCase());
    const user = sourceUser && sourceUser.discover_repositories ? sourceUser : null;
    const excluded = !!user && asArray(user.exclude_repositories).some(name => same(name, repo.name));
    const status = repo.status || (isManual ? "configured" : "discovered");
    const label = { configured: "Configured", discovered: "Discovered", paused: "Paused", archived: "Archive only" }[status] || status;
    repoList.append(repoRow(repo, { actions: true, source: label + (repo.source && repo.source !== "configured" ? " · " + repo.source : ""), manual: isManual, user, excluded, inactive: status === "archived" }));
  }
  if (!repoList.childElementCount) showState(repoList, "No repositories match these filters.");
  restoreListFocus(repoList, repoFocus);
  text("#repo-count", number(repos.length) + " shown");
  state.targetMore = Boolean(targets.has_more);
  pageButton("target", state.targetOffset, state.targetMore, targetPageSize);
  const friendSettings = state.friendSettings || { max_connections: 100, max_depth: 1, max_checks: 40 };
  const userList = $("#configured-users"), userFocus = captureListFocus(userList); clear(userList);
  const matchingUsers = asArray(targets.users).map(target => peopleByLogin.get(target.login.toLowerCase()) || target);
  if (!matchingUsers.length) showState(userList, "No people match this filter.");
  for (const user of matchingUsers) {
    const depth = user.auto_added_depth || (user.auto_added ? 1 : 0);
    const row = node("div", "target-row");
    row.dataset.rowKey = user.login;
    const icon = node("div", "target-icon", "◎"); icon.setAttribute("aria-hidden", "true");
    const body = node("div", "target-body");
    body.append(node("div", "row-title", user.login), node("div", "row-subtitle", [depth > 0 ? "Auto-added (depth " + depth + ")" : "", user.discover_repositories ? "Repository discovery" : "Public activity", user.authenticated_events ? "Authenticated events" : "", user.poll_interval || "Default interval"].filter(Boolean).join(" · ")));
    const actions = node("div", "target-actions");
    if (depth < friendSettings.max_depth) actions.append(action("Check friends", () => checkFriends({ login: user.login })));
    actions.append(action("View log", () => viewLog({ login: user.login }, user.login)), action("Edit", () => editTarget("user", user)), action("Remove", () => removeUser(user), true));
    row.append(icon, body, actions); userList.append(row);
  }
  fitPeoplePage();
  restoreListFocus(userList, userFocus);
  renderFriendSettings(friendSettings);
  const form = $("#settings-form");
  for (const name of ["token_env", "poll_interval", "data_root", "database_root"]) $("[name=" + name + "]", form).value = config[name] || "";
}
function renderFriendSettings(settings) {
  const form = $("#friend-settings-form");
  if (!form || form.contains(document.activeElement)) return;
  form.elements.max_connections.value = settings.max_connections;
  form.elements.max_depth.value = settings.max_depth;
  form.elements.max_checks.value = settings.max_checks;
  const label = $("#auto-add-friends-label");
  if (label) label.textContent = "Also track less-popular friends (<" + number(settings.max_connections) + " followers + following, depth " + settings.max_depth + ")";
}
function fitPeoplePage() {
  const list = $("#configured-users");
  if (!list.clientHeight) return;
  const rows = $$(".target-row", list);
  list.scrollTop = 0;
  for (const row of rows) row.hidden = false;
  const top = list.getBoundingClientRect().top;
  const firstOverflow = rows.findIndex(row => row.getBoundingClientRect().bottom - top > list.clientHeight + 0.5);
  const visible = firstOverflow < 0 ? rows.length : Math.max(1, firstOverflow);
  for (const row of rows.slice(visible)) row.hidden = true;
  state.userVisible = visible;
  state.userMore = visible < rows.length || Boolean(state.targets?.users_have_more);
  const previousPages = state.userPageStarts?.length || 0;
  text("#user-count", number(visible) + " shown");
  text("#target-user-page-label", "Page " + (previousPages + 1));
  $("#target-user-prev").disabled = previousPages === 0;
  $("#target-user-next").disabled = !state.userMore;
}
async function loadTargets(quiet = false) {
  if (quiet && state.targetTyping) return true;
  const requestID = state.targetRequest = (state.targetRequest || 0) + 1;
  const form = $("#target-filters"), user = $("#target-user-filter");
  try {
    const params = { ...filters(form), user_q: user.value.trim(), limit: targetPageSize, offset: state.targetOffset, user_limit: peopleLookahead, user_offset: state.userOffset };
    const [targets, config, friendSettings] = await Promise.all([pageRequest("/api/targets?" + query(params)), request("/api/config"), request("/api/targets/users/friend-settings").catch(() => state.friendSettings || { max_connections: 100, max_depth: 1, max_checks: 40 })]);
    if (requestID !== state.targetRequest) return false;
    const emptyRepoPage = params.offset > 0 && !asArray(targets.repositories).length;
    const emptyUserPage = params.user_offset > 0 && !asArray(targets.users).length;
    if (emptyRepoPage || emptyUserPage) {
      if (emptyRepoPage) state.targetOffset = 0;
      if (emptyUserPage) { state.userOffset = 0; state.userPageStarts = []; }
      return loadTargets(quiet);
    }
    state.targets = targets; state.config = config; state.friendSettings = friendSettings; renderTargets(); return true;
  } catch (error) {
    if (requestID !== state.targetRequest || error.name === "AbortError") return false;
    if (!quiet) for (const selector of ["#overview-repos", "#configured-repos", "#configured-users"]) showState($(selector), "Could not load targets: " + friendlyError(error), true);
    return false;
  }
}
async function updateConfig(change, success) {
  try {
    const config = await request("/api/config");
    config.repositories = asArray(config.repositories); config.users = asArray(config.users);
    change(config);
    await request("/api/config", { method: "PUT", headers: { "Content-Type": "application/json" }, body: JSON.stringify(config) });
    notice(success + " Changes apply while the archiver is running. Existing archive data is retained.");
    await loadTargets();
    return true;
  } catch (error) { notice("Could not save configuration: " + friendlyError(error), true); return false; }
}
function removeRepo(repo) {
  if (!window.confirm("Remove " + targetName(repo.owner, repo.name) + " from configured repositories? Its archive will be kept.")) return;
  updateConfig(config => { config.repositories = config.repositories.filter(item => !(same(item.owner, repo.owner) && same(item.name, repo.name))); }, "Repository removed from configuration.");
}
function removeUser(user) {
  if (!window.confirm("Remove " + user.login + " from configured people? Their archive will be kept.")) return;
  updateConfig(config => { config.users = config.users.filter(item => !same(item.login, user.login)); }, "Person removed from configuration.");
}
async function checkFriends(payload, button = null) {
  if (state.checkingFriends) return;
  state.checkingFriends = true;
  const allButton = $("#check-all-friends");
  const targetButton = button || allButton;
  const previousLabel = targetButton ? targetButton.textContent : "";
  if (allButton) allButton.disabled = true;
  if (targetButton) targetButton.textContent = "Checking…";
  notice(payload.all ? "Checking friends for all configured people…" : "Checking friends for " + payload.login + "…");
  try {
    const result = await request("/api/targets/users/friends", { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify(payload) });
    const added = asArray(result.added_friends);
    const parts = [];
    if (added.length) {
      const preview = added.slice(0, 5).join(", ") + (added.length > 5 ? " +" + (added.length - 5) + " more" : "");
      parts.push("Added " + added.length + " " + (added.length === 1 ? "friend" : "friends") + " (" + preview + ").");
    } else if (result.skipped_popular && !payload.all) {
      parts.push("Skipped " + payload.login + " (100+ followers/following).");
    } else if (result.rate_limited) {
      parts.push("GitHub API rate limit reached before friends could be checked.");
    } else if (result.friend_error) {
      parts.push("Could not check friends (" + result.friend_error + ").");
    } else if (payload.all && !result.checked_users) {
      parts.push("No configured people to check.");
    } else {
      parts.push("No new less-popular friends found.");
    }
    if (added.length && result.rate_limited) parts.push("Stopped early due to GitHub API rate limit.");
    else if (result.truncated) parts.push("Stopped early after reaching the friend lookup limit.");
    if (added.length) parts.push("Changes apply while the archiver is running.");
    notice(parts.join(" "));
    if (added.length) await loadTargets();
  } catch (error) {
    notice("Could not check friends: " + friendlyError(error), true);
  } finally {
    state.checkingFriends = false;
    if (allButton) allButton.disabled = false;
    if (targetButton) targetButton.textContent = previousLabel;
  }
}
function toggleExcluded(repo, user, excluded) {
  updateConfig(config => {
    const current = config.users.find(item => same(item.login, user.login));
    if (!current) throw new Error("The configured person no longer exists.");
    current.exclude_repositories = asArray(current.exclude_repositories).filter(name => !same(name, repo.name));
    if (excluded) current.exclude_repositories.push(repo.name);
  }, excluded ? "Auto-monitoring paused for " + targetName(repo.owner, repo.name) + "." : "Auto-monitoring resumed for " + targetName(repo.owner, repo.name) + ".");
}
function editTarget(kind, target) {
  const form = $("#edit-form");
  const current = kind === "repo" ? asArray(state.config.repositories).find(repo => same(repo.owner, target.owner) && same(repo.name, target.name)) : asArray(state.config.users).find(user => same(user.login, target.login));
  if (!current) { notice("This target is no longer configured.", true); return; }
  state.edit = { kind, target };
  text("#edit-title", kind === "repo" ? targetName(target.owner, target.name) : target.login);
  form.elements.poll_interval.value = current.poll_interval || "";
  form.elements.discover_repositories.checked = Boolean(current.discover_repositories);
  form.elements.authenticated_events.checked = Boolean(current.authenticated_events);
  $("#edit-user-options").hidden = kind !== "user";
  $("#edit-dialog").showModal();
}
function filters(form) {
  const data = new FormData(form), result = {};
  for (const [key, value] of data.entries()) result[key] = String(value).trim();
  return result;
}
const optionFilters = [];
function setupOptionFilters() {
  const definitions = { event_types: "All event types", users: "All actors", repositories: "All repositories" };
  for (const container of $$(".option-filter")) {
    const kind = container.dataset.option, search = $(".option-search", container), select = $("select", container);
    const previous = $(".option-prev", container), next = $(".option-next", container), status = $(".option-status", container), paging = $(".option-paging", container);
    if (kind === "users") $("label", container).textContent = "User (actor)";
    select.after(search);
    search.hidden = true; paging.hidden = true;
    let offset = 0, serial = 0, controller, timer, more = false;
    const prepare = () => { const id = ++serial; if (controller) controller.abort(); controller = new AbortController(); return id; };
    const render = data => {
      const selected = select.value, values = asArray(data[kind]);
      clear(select); const all = node("option", "", definitions[kind]); all.value = ""; select.append(all);
      for (const value of values) {
        const name = kind === "repositories" ? targetName(value.owner, value.name) : String(value);
        if (!name) continue;
        const option = node("option", "", name); option.value = name; select.append(option);
      }
      if (selected && !Array.from(select.options).some(option => option.value === selected)) {
        const option = node("option", "", selected); option.value = selected; select.append(option);
      }
      select.value = selected;
      more = data.more ? Boolean(data.more[kind]) : Boolean(data.has_more);
      previous.disabled = offset === 0; next.disabled = !more;
      const showTools = more || offset > 0 || Boolean(search.value.trim());
      search.hidden = !showTools; paging.hidden = !showTools;
      status.textContent = "Page " + (Math.floor(offset / 100) + 1) + (values.length ? " · " + values.length + " shown" : " · no matches");
    };
    const load = async () => {
      const id = prepare();
      status.textContent = "Loading…"; previous.disabled = true; next.disabled = true;
      try {
        const data = await request("/api/filter-options?" + query({ q: search.value.trim(), limit: 100, offset }), { signal: controller.signal });
        if (id !== serial) return;
        render(data);
      } catch (error) {
        if (id !== serial || error.name === "AbortError") return;
        status.textContent = "Options unavailable: " + friendlyError(error);
        previous.disabled = offset === 0;
      }
    };
    search.addEventListener("input", () => { clearTimeout(timer); serial++; if (controller) controller.abort(); offset = 0; timer = setTimeout(load, 300); });
    previous.addEventListener("click", () => { offset = Math.max(0, offset - 100); load(); });
    next.addEventListener("click", () => { offset += 100; load(); });
    container.reloadOptions = () => { clearTimeout(timer); offset = 0; load(); };
    optionFilters.push({ prepareShared: () => { if (search.value.trim() || offset > 0) return null; clearTimeout(timer); return prepare(); }, renderShared: (id, data) => { if (id !== null && id === serial) render(data); }, failShared: (id, message) => { if (id !== null && id === serial) { paging.hidden = false; status.textContent = message; } }, reset: () => { offset = 0; search.value = ""; } });
  }
}
async function loadFilterOptions() {
  const ids = optionFilters.map(option => option.prepareShared());
  try {
    const data = await request("/api/filter-options?limit=100&offset=0");
    optionFilters.forEach((option, i) => option.renderShared(ids[i], data));
  } catch (error) {
    optionFilters.forEach((option, i) => option.failShared(ids[i], "Options unavailable: " + friendlyError(error)));
  }
}
function openRepository(repo, archived = null) {
  resetRepository(repo);
  if (archived) selectCommit({ sha: archived.sha, subject: "Archived commit tree" + (archived.ref ? " · " + archived.ref : "") });
  const fragment = "#repository?" + query(state.repo);
  if (location.hash === fragment) route(); else location.hash = fragment;
}
function resetRepository(repo) {
  state.repo = { owner: String(repo.owner), name: String(repo.name) };
  state.historyOffset = 0; state.historyMore = false; state.historyDataKey = ""; state.historyCommits = [];
  state.historyFocus = null; state.selectedSHA = ""; state.sourcePath = "";
  state.repoChangeOffset = 0; state.repoChangeRequest = 0;
  state.repoChangeKey = ""; state.refFocusRequest = 0;
  $("#repo-change-kind").value = "rewrites";
  $("#repo-change-pages").hidden = true;
  text("#history-view-label", "All archived commits");
  $("#history-show-all").hidden = true;
  clear($("#history-focus-tips"));
  state.sourceRequest++;
  text("#repository-title", targetName(repo.owner, repo.name));
  text("#source-title", "Select a commit");
  text("#source-description", "Choose a commit to explore its archived files.");
  $("#snapshot-download").disabled = true;
  $("#commit-bundle-download").disabled = true;
  clear($("#source-breadcrumbs"));
  showState($("#source-content"), "Select a commit from the history graph.");
}
function repoQuery(extra = {}) { return { owner: state.repo.owner, name: state.repo.name, ...extra }; }
function focusHistory(ref, before, after) {
  state.historyFocus = { tip: before || after, compare: before && after !== before ? after : "" };
  state.historyOffset = 0;
  const label = before && after ? "Before and after " : before ? "Before " : "After ";
  text("#history-view-label", label + (ref.kind === "delete" ? "deletion" : "force-push") + " · " + ref.ref_name);
  $("#history-show-all").hidden = false;
  const tips = $("#history-focus-tips");
  clear(tips);
  for (const [side, sha] of [["Before", before], ["After", after]]) {
    if (sha) tips.append(action(side + " · " + sha.slice(0, 12), () => selectCommit({ sha, subject: ref.ref_name + " · " + side.toLowerCase() })));
  }
  loadHistory();
}
function repoChangeRow(ref) {
  const row = node("div", "repo-change");
  const details = node("div", "repo-change-details");
  const kind = ref.kind === "delete" ? "Deleted" : "Force-pushed";
  const short = id => id ? id.slice(0, 12) : "deleted";
  details.append(node("div", "row-title", ref.ref_name), node("div", "commit-meta", short(ref.old_sha) + " → " + short(ref.new_sha)));
  const status = node("span", "commit-meta"); status.setAttribute("role", "status");
  const button = action(ref.kind === "delete" ? "Show deleted history" : "Compare before and after", async () => {
    const repo = state.repo;
    const serial = ++state.refFocusRequest;
    button.disabled = true;
    status.textContent = "Looking up archived commits…";
    const lookup = side => request("/api/ref-state?" + query({
      owner: ref.owner, name: ref.name, ref_name: ref.ref_name, old_sha: ref.old_sha, new_sha: ref.new_sha, side
    }));
    try {
      const [old, next] = await Promise.all([lookup("before"), ref.new_sha ? lookup("after") : null]);
      if (repo !== state.repo || serial !== state.refFocusRequest || state.route !== "repository" || !row.isConnected) {
        status.textContent = "";
        return;
      }
      if (!old.available && !next?.available) {
        status.textContent = old.reason || next?.reason || "No retained commit for this change.";
        return;
      }
      status.textContent = ref.new_sha && (!old.available || !next.available) ? "Only one side is retained." : "";
      const selected = old.available ? old : next;
      selectCommit({ sha: selected.sha, subject: ref.ref_name + (old.available ? " before the change" : " after the change") });
      focusHistory(ref, old.available ? old.sha : "", next?.available ? next.sha : "");
      $("#history-view-label").scrollIntoView({ block: "nearest" });
    } catch (error) {
      status.textContent = "Could not open the change. " + friendlyError(error);
    } finally {
      button.disabled = false;
    }
  });
  const controls = node("div", "repo-change-controls");
  controls.append(button, status);
  row.append(node("span", "kind " + ref.kind, kind), details, controls);
  return row;
}
async function loadRepoChanges(quiet = false) {
  const repo = state.repo, offset = state.repoChangeOffset;
  const serial = ++state.repoChangeRequest;
  const list = $("#repo-change-list");
  const kind = $("#repo-change-kind").value;
  if (!quiet) {
    showState(list, "Loading changes…");
    $("#repo-change-pages").hidden = true;
  }
  try {
    const result = await pageRequest("/api/refs?" + query(repoQuery({ kind, limit: pageSize, offset })));
    if (repo !== state.repo || serial !== state.repoChangeRequest) return false;
    const key = JSON.stringify([offset, kind, result]);
    if (quiet && (key === state.repoChangeKey || list.contains(document.activeElement) || $("button:disabled", list))) return true;
    clear(list);
    for (const ref of asArray(result.items)) list.append(repoChangeRow(ref));
    if (!list.childElementCount) showState(list, "No matching changes have been recorded for this repository.");
    pageButton("repo-change", offset, result.has_more);
    $("#repo-change-pages").hidden = !offset && !result.has_more;
    state.repoChangeKey = key;
    return true;
  } catch (error) {
    if (!quiet && repo === state.repo && serial === state.repoChangeRequest) showState(list, "Could not load changes. " + friendlyError(error), true);
    return false;
  }
}
function svgNode(tag, attrs) {
  const element = document.createElementNS("http://www.w3.org/2000/svg", tag);
  for (const [name, value] of Object.entries(attrs)) element.setAttribute(name, String(value));
  return element;
}
function drawGraph(commits, container) {
  const old = $(".graph-canvas", container); if (old) old.remove();
  const rows = $$(".commit-row", container); if (!rows.length) return;
  let lanes = [], maxLanes = 1;
  const plans = commits.map(commit => {
    const before = lanes.slice();
    let lane = lanes.indexOf(commit.sha), incoming = lane >= 0;
    if (lane < 0) { lane = lanes.indexOf(null); if (lane < 0) lane = lanes.length; lanes[lane] = commit.sha; }
    const after = lanes.slice(); after[lane] = null;
    const destinations = [];
    for (const parent of asArray(commit.parents)) {
      let to = after.indexOf(parent);
      if (to < 0) { to = after.indexOf(null); if (to < 0) to = after.length; after[to] = parent; }
      destinations.push(to);
    }
    while (after.length && after[after.length - 1] === null) after.pop();
    maxLanes = Math.max(maxLanes, before.length, after.length, lane + 1);
    lanes = after;
    return { before, after, lane, incoming, destinations };
  });
  const width = Math.max(62, maxLanes * 18 + 22);
  container.style.setProperty("--graph-width", (width + 8) + "px");
  const height = container.scrollHeight;
  const graph = svgNode("svg", { class: "graph-canvas", width, height, "aria-hidden": "true" });
  const colors = ["#b5a0ff", "#78cbaa", "#7fb3f0", "#e9bd7d", "#db96ba", "#8acbd2"];
  const x = lane => 18 + lane * 18;
  function line(x1, y1, x2, y2, lane) {
    graph.append(svgNode("path", { d: `M ${x1} ${y1} L ${x2} ${y2}`, fill: "none", stroke: colors[lane % colors.length], "stroke-width": 2, opacity: 0.85 }));
  }
  plans.forEach((plan, i) => {
    const row = rows[i], top = row.offsetTop, mid = top + row.offsetHeight / 2, bottom = top + row.offsetHeight;
    plan.before.forEach((sha, lane) => { if (!sha) return; if (lane === plan.lane) line(x(lane), top, x(lane), mid, lane); else if (plan.after[lane] === sha) line(x(lane), top, x(lane), bottom, lane); });
    plan.destinations.forEach(to => line(x(plan.lane), mid, x(to), bottom, to));
    graph.append(svgNode("circle", { cx: x(plan.lane), cy: mid, r: 5, fill: colors[plan.lane % colors.length], stroke: "#131720", "stroke-width": 2 }));
  });
  container.prepend(graph);
}
function displayTime(value) {
  if (typeof value === "number") return compactTime(value < 1e12 ? value * 1000 : value);
  if (typeof value === "string" && /^\d+$/.test(value)) { const n = Number(value); return compactTime(n < 1e12 ? n * 1000 : n); }
  return compactTime(value);
}
async function loadHistory(quiet = false) {
  if (!state.repo) return;
  const currentRepo = state.repo, offset = state.historyOffset, focus = state.historyFocus, list = $("#commit-list");
  const serial = state.historyRequest = (state.historyRequest || 0) + 1;
  if (!quiet) showState(list, "Loading commit history…");
  try {
    const result = await pageRequest("/api/repository/history?" + query(repoQuery({ limit: pageSize, offset, ...focus })));
    if (currentRepo !== state.repo || serial !== state.historyRequest) return false;
    const key = JSON.stringify([offset, focus, result.commits, result.has_more]);
    if (quiet && key === state.historyDataKey) return true;
    const graphScroll = $(".graph-scroll"), previousLeft = graphScroll.scrollLeft, previousTop = graphScroll.scrollTop;
    const pageX = window.scrollX, pageY = window.scrollY;
    const focused = document.activeElement;
    const focusedSHA = focused && list.contains(focused) ? focused.dataset.sha : "";
    clear(list);
    const commits = asArray(result.commits); state.historyMore = Boolean(result.has_more);
    if (!commits.length) showState(list, "No commits are available in this mirror yet.");
    for (const commit of commits) {
      const row = node("div", "commit-row");
      const button = node("button", "commit-select" + (state.selectedSHA === commit.sha ? " selected" : ""));
      button.type = "button";
      button.dataset.sha = commit.sha || "";
      button.append(node("div", "commit-subject", commit.subject || "Untitled commit"));
      button.append(node("div", "commit-meta", [String(commit.sha || "").slice(0, 12), commit.author, displayTime(commit.timestamp)].filter(Boolean).join(" · ")));
      for (const ref of asArray(commit.refs)) button.append(node("span", "ref-tag" + (String(ref).startsWith("refs/keep/") ? " keep" : ""), ref));
      for (const change of asArray(commit.changes)) {
        const label = change.kind === "delete" ? "Before deletion" : change.side === "before" ? "Before force-push" : "After force-push";
        button.append(node("span", "ref-tag history-change " + change.kind, label + " · " + change.ref_name));
      }
      if (commit.changes_truncated) button.append(node("span", "ref-tag", "More recorded changes"));
      button.addEventListener("click", () => selectCommit(commit));
      row.append(button); list.append(row);
    }
    state.historyCommits = commits;
    state.historyDataKey = key;
    if (commits.length) requestAnimationFrame(() => { if (state.repo === currentRepo && state.historyCommits === commits) drawGraph(commits, list); });
    if (focusedSHA) {
      const replacement = $$(".commit-select", list).find(button => button.dataset.sha === focusedSHA);
      if (replacement) replacement.focus({ preventScroll: true });
    }
    graphScroll.scrollLeft = previousLeft;
    graphScroll.scrollTop = previousTop;
    if (quiet) window.scrollTo(pageX, pageY);
    text("#history-page-label", "Page " + (Math.floor(offset / pageSize) + 1));
    $("#history-prev").disabled = offset <= 0; $("#history-next").disabled = !state.historyMore;
    return true;
  } catch (error) {
    if (!quiet && currentRepo === state.repo && serial === state.historyRequest) { showState(list, "Could not load commit history: " + friendlyError(error), true); state.historyMore = false; $("#history-next").disabled = true; }
    return false;
  }
}
function selectCommit(commit) {
  state.selectedSHA = String(commit.sha || ""); state.sourcePath = "";
  for (const el of $$(".commit-select")) el.classList.toggle("selected", el.dataset.sha === state.selectedSHA);
  text("#source-title", "Files at " + state.selectedSHA.slice(0, 12));
  text("#source-description", commit.subject || "Archived commit");
  $("#snapshot-download").disabled = !state.selectedSHA;
  $("#commit-bundle-download").disabled = !state.selectedSHA;
  loadTree("");
}
function sourceCrumbs(path, isFile = false) {
  const bar = $("#source-breadcrumbs"); clear(bar);
  const root = node("button", "crumb-button", "root"); root.type = "button"; root.addEventListener("click", () => loadTree("")); bar.append(root);
  const parts = path ? path.split("/") : [];
  parts.forEach((part, index) => {
    bar.append(node("span", "", "/"));
    if (isFile && index === parts.length - 1) { bar.append(node("span", "", part)); return; }
    const button = node("button", "crumb-button", part); button.type = "button";
    const selectedPath = parts.slice(0, index + 1).join("/");
    button.addEventListener("click", () => loadTree(selectedPath)); bar.append(button);
  });
}
async function loadTree(path, offset = 0) {
  if (!state.repo || !state.selectedSHA) return;
  const requestID = ++state.sourceRequest, sha = state.selectedSHA, repo = state.repo;
  state.sourcePath = path; sourceCrumbs(path);
  const content = $("#source-content"); showState(content, "Loading files…");
  try {
    const result = await request("/api/repository/tree?" + query(repoQuery({ sha, path, offset })));
    if (requestID !== state.sourceRequest || repo !== state.repo || sha !== state.selectedSHA) return;
    clear(content); const entries = asArray(result.entries);
    if (!entries.length) showState(content, "This directory is empty.");
    for (const entry of entries) {
      const row = node("div", "source-entry"), isDirectory = entry.type === "tree" || entry.type === "directory";
      row.append(node("span", "entry-icon", isDirectory ? "▸" : "·"));
      const button = node("button", "", entry.name); button.type = "button";
      button.addEventListener("click", () => {
        if (isDirectory) loadTree(entry.path);
        else if (entry.type === "commit") {
          sourceCrumbs(entry.path, true);
          clear(content);
          content.append(node("div", "source-file-message", "This entry is a Git submodule reference. Its separate repository is not included in this mirror's file preview."));
        } else loadFile(entry.path);
      });
      row.append(button);
      if (Number.isFinite(entry.size) && !isDirectory) row.append(node("span", "entry-size", number(entry.size) + " B"));
      content.append(row);
    }
    if (offset > 0 || result.truncated) {
      const paging = node("div", "source-pagination"), previous = node("button", "button subtle", "Previous entries"), next = node("button", "button subtle", "Next entries");
      previous.type = next.type = "button"; previous.disabled = offset === 0; next.disabled = !result.truncated;
      previous.addEventListener("click", () => loadTree(path, Math.max(0, offset - 500)));
      next.addEventListener("click", () => loadTree(path, offset + 500));
      paging.append(previous, node("span", "", "Entries " + (offset + 1) + "–" + (offset + entries.length)), next); content.append(paging);
    }
  } catch (error) { if (requestID === state.sourceRequest) showState(content, "Could not load files: " + friendlyError(error), true); }
}
async function loadFile(path, offset = 0, previousOffsets = [], binary = false) {
  if (!state.repo || !state.selectedSHA) return;
  const requestID = ++state.sourceRequest, sha = state.selectedSHA, repo = state.repo;
  state.sourcePath = path; sourceCrumbs(path, true);
  const content = $("#source-content"); showState(content, "Loading file…");
  try {
    const result = await request("/api/repository/file?" + query(repoQuery({ sha, path, offset, binary: binary ? 1 : "" })));
    if (requestID !== state.sourceRequest || repo !== state.repo || sha !== state.selectedSHA) return;
    clear(content);
    binary = binary || result.encoding === "base64";
    if (result.encoding === "base64") {
      try {
        const data = atob(result.content || "");
        if (data.length > 4096) throw new Error("Binary preview exceeds its limit");
        const lines = [];
        for (let i = 0; i < data.length; i += 16) {
          const bytes = Array.from(data.slice(i, i + 16), character => character.charCodeAt(0));
          const hex = bytes.map(byte => byte.toString(16).padStart(2, "0")).join(" ").padEnd(47, " ");
          const ascii = bytes.map(byte => byte >= 32 && byte <= 126 ? String.fromCharCode(byte) : ".").join("");
          lines.push((offset + i).toString(16).padStart(8, "0") + "  " + hex + "  |" + ascii + "|");
        }
        content.append(node("div", "source-file-message", "Binary file · hexadecimal and ASCII preview"), node("pre", "source-file", lines.join("\n")));
      } catch (_) { content.append(node("div", "source-file-message", "Binary preview is unavailable. You can download the snapshot to retrieve this file.")); }
    }
    else if (result.encoding === "utf-8" || result.encoding === "utf8" || !result.encoding) content.append(node("pre", "source-file", result.content || ""));
    else content.append(node("div", "source-file-message", "This file uses an unsupported encoding. Download the snapshot to retrieve it."));
    const nextOffset = Number(result.next_offset);
    if (previousOffsets.length || (Number.isFinite(nextOffset) && nextOffset > offset)) {
      const paging = node("div", "source-pagination"), previous = node("button", "button subtle", "Previous part"), next = node("button", "button subtle", "Next part");
      previous.type = next.type = "button"; previous.disabled = !previousOffsets.length; next.disabled = !Number.isFinite(nextOffset) || nextOffset <= offset;
      previous.addEventListener("click", () => loadFile(path, previousOffsets[previousOffsets.length - 1], previousOffsets.slice(0, -1), binary));
      next.addEventListener("click", () => loadFile(path, nextOffset, [...previousOffsets, offset], binary));
      paging.append(previous, node("span", "", "Showing part " + (previousOffsets.length + 1) + " · " + number(result.size) + " bytes total"), next); content.append(paging);
    }
  } catch (error) { if (requestID === state.sourceRequest) showState(content, "Could not load file: " + friendlyError(error), true); }
}
async function searchUsers() {
  const input = $("#user-search"), value = input.value.trim(), status = $("#user-search-status"), results = $("#user-search-results");
  const requestID = ++state.searchRequest; clear(results);
  state.searchResults = []; state.searchIndex = -1; input.setAttribute("aria-expanded", "false"); input.removeAttribute("aria-activedescendant");
  if (state.searchController) state.searchController.abort();
  state.searchController = new AbortController();
  if (!value) { status.textContent = "Enter a username to search."; return; }
  status.textContent = "Searching GitHub…";
  try {
    const data = await request("/api/search/users?" + query({ q: value }), { signal: state.searchController.signal });
    if (requestID !== state.searchRequest) return;
    const users = asArray(data.users);
    state.searchResults = users;
    input.setAttribute("aria-expanded", users.length ? "true" : "false");
    status.textContent = users.length ? "Choose a user to fill in the form." : "No users found. Try another search.";
    for (const [index, user] of users.entries()) {
      const button = node("button", "search-result"); button.type = "button";
      button.id = "user-result-" + index; button.setAttribute("role", "option"); button.setAttribute("aria-selected", "false");
      const avatar = node("span", "search-avatar"), fallback = node("span", "avatar-fallback", String(user.login || "?").slice(0, 1).toUpperCase());
      avatar.append(fallback);
      try {
        const url = new URL(user.avatar_url);
        if (url.protocol === "https:" && url.hostname === "avatars.githubusercontent.com" && !url.username && !url.password && !url.port) {
          const image = node("img", "avatar-image"); image.alt = ""; image.loading = "lazy"; image.referrerPolicy = "no-referrer";
          image.addEventListener("load", () => { fallback.hidden = true; });
          image.addEventListener("error", () => { image.remove(); fallback.hidden = false; });
          image.src = url.href; avatar.append(image);
        }
      } catch (_) { /* Keep the initial when the avatar URL is unavailable. */ }
      button.append(avatar, node("span", "", user.login));
      button.addEventListener("click", () => selectSearchUser(user));
      results.append(button);
    }
  } catch (error) {
    if (requestID === state.searchRequest && error.name !== "AbortError") {
      const retry = error.retryAfter ? " Retry after " + error.retryAfter + (/^\d+$/.test(error.retryAfter) ? " seconds." : ".") : "";
      status.textContent = "Search unavailable: " + friendlyError(error) + retry + " You can still enter a username manually.";
    }
  }
}
function cancelUserSearch(clearStatus = false) {
  clearTimeout(userSearchTimer); ++state.searchRequest;
  if (state.searchController) state.searchController.abort();
  state.searchResults = []; state.searchIndex = -1;
  clear($("#user-search-results"));
  $("#user-search").setAttribute("aria-expanded", "false");
  $("#user-search").removeAttribute("aria-activedescendant");
  if (clearStatus) $("#user-search-status").textContent = "";
}
function selectSearchUser(user) {
  cancelUserSearch();
  $("#user-form").elements.login.value = user.login;
  $("#user-search-status").textContent = "Selected " + user.login + ". Review the options below and add this person.";
  $("#user-form").elements.login.focus();
}
function moveSearchSelection(delta) {
  const users = asArray(state.searchResults); if (!users.length) return;
  state.searchIndex = Math.max(0, Math.min(users.length - 1, (state.searchIndex ?? -1) + delta));
  for (const [index, button] of $$(".search-result", $("#user-search-results")).entries()) {
    const selected = index === state.searchIndex;
    button.classList.toggle("active", selected); button.setAttribute("aria-selected", String(selected));
    if (selected) { $("#user-search").setAttribute("aria-activedescendant", button.id); button.scrollIntoView({ block: "nearest" }); }
  }
}
Object.assign(state, { statsRange: "24h", statsRequest: 0 });
const svgNS = "http://www.w3.org/2000/svg";
const statSeries = [["commits", "Commits", "series-commits"], ["events", "GitHub events", "series-events"], ["ref_changes", "Ref updates", "series-refs"]];
function svgNode(tag, attributes = {}) {
  const element = document.createElementNS(svgNS, tag);
  for (const [key, value] of Object.entries(attributes)) element.setAttribute(key, String(value));
  return element;
}
function svgText(x, y, value, anchor) {
  const label = svgNode("text", { x, y, class: "chart-axis", "text-anchor": anchor });
  label.textContent = value;
  return label;
}
function bucketLabel(start, seconds) {
  const date = new Date(start);
  if (Number.isNaN(date.getTime())) return "";
  if (seconds >= 86400) return new Intl.DateTimeFormat(undefined, { month: "short", day: "numeric" }).format(date);
  if (seconds >= 21600) return new Intl.DateTimeFormat(undefined, { weekday: "short", hour: "2-digit" }).format(date);
  return new Intl.DateTimeFormat(undefined, { hour: "2-digit", minute: "2-digit" }).format(date);
}
function renderTimeline(container, series, seconds) {
  clear(container);
  if (!series.length) return showState(container, "No activity in this period.");
  const width = 960, height = 230, left = 44, right = 8, top = 14, bottom = 28;
  const plotWidth = width - left - right, plotHeight = height - top - bottom;
  const max = Math.max(1, ...series.flatMap(bucket => statSeries.map(([key]) => Number(bucket[key]) || 0)));
  const chart = svgNode("svg", { viewBox: `0 0 ${width} ${height}`, class: "timeline-chart", role: "img", "aria-label": "Commits, GitHub events, and ref updates over time" });
  for (const fraction of [0, 0.5, 1]) {
    const y = top + plotHeight * (1 - fraction);
    chart.append(svgNode("line", { x1: left, x2: width - right, y1: y, y2: y, class: "chart-grid" }), svgText(left - 8, y + 4, number(Math.round(max * fraction)), "end"));
  }
  const slot = plotWidth / series.length, bar = Math.max(1, (slot - 3) / statSeries.length), labelEvery = Math.ceil(series.length / 8);
  series.forEach((bucket, index) => {
    const x = left + index * slot + 1.5, group = svgNode("g", { class: "chart-bucket" }), title = svgNode("title");
    const parts = statSeries.map(([key, label]) => label + ": " + number(bucket[key] || 0));
    if (bucket.force_pushes) parts.push("Force-pushes: " + number(bucket.force_pushes));
    title.textContent = bucketLabel(bucket.start, seconds) + "\n" + parts.join("\n");
    group.append(title, svgNode("rect", { x: x - 1.5, y: top, width: slot, height: plotHeight, class: "chart-hit" }));
    statSeries.forEach(([key, , className], offset) => {
      const value = Number(bucket[key]) || 0, barHeight = value ? Math.max(2, plotHeight * value / max) : 0;
      if (barHeight) group.append(svgNode("rect", { x: x + offset * bar, y: top + plotHeight - barHeight, width: Math.max(1, bar - 1), height: barHeight, rx: Math.min(2, bar / 3), class: className }));
    });
    if (bucket.force_pushes) group.append(svgNode("circle", { cx: x + (slot - 3) / 2, cy: top - 6, r: 4, class: "series-force" }));
    chart.append(group);
    if (index % labelEvery === 0) chart.append(svgText(x + (slot - 3) / 2, height - 8, bucketLabel(bucket.start, seconds), "middle"));
  });
  const legend = node("div", "chart-legend");
  for (const [className, label] of [...statSeries.map(([, label, className]) => [className, label]), ["series-force", "Force-push"]]) {
    const item = node("span", "legend-item"), swatch = node("span", "legend-swatch " + className);
    swatch.setAttribute("aria-hidden", "true"); item.append(swatch, document.createTextNode(label)); legend.append(item);
  }
  container.append(chart, legend);
}
function renderBars(container, items, empty, label, value, detail) {
  clear(container);
  if (!items.length) return showState(container, empty);
  const max = Math.max(1, ...items.map(value));
  for (const item of items) {
    const row = node("div", "bar-row"), head = node("div", "bar-head"), track = node("div", "bar-track"), fill = node("div", "bar-fill");
    head.append(label(item), node("span", "bar-value", number(value(item))));
    fill.style.width = Math.max(1, 100 * value(item) / max) + "%"; track.append(fill);
    row.append(head, track);
    if (detail) row.append(node("div", "row-subtitle", detail(item)));
    container.append(row);
  }
}
function renderHeatmap(container, grid) {
  clear(container);
  const rows = asArray(grid), max = Math.max(1, ...rows.flat().map(Number).filter(Number.isFinite));
  const map = node("div", "heatmap"); map.setAttribute("role", "table"); map.setAttribute("aria-label", "Commits by weekday and hour");
  map.append(node("span", "heat-label"));
  for (let hour = 0; hour < 24; hour++) map.append(node("span", "heat-label heat-hour", hour % 3 === 0 ? String(hour).padStart(2, "0") : ""));
  const weekday = new Intl.DateTimeFormat(undefined, { weekday: "short" });
  for (const day of [1, 2, 3, 4, 5, 6, 0]) {
    const dayName = weekday.format(new Date(2024, 0, 7 + day));
    map.append(node("span", "heat-label", dayName));
    for (let hour = 0; hour < 24; hour++) {
      const count = Number(rows[day]?.[hour]) || 0, cell = node("span", "heat-cell level-" + (count ? Math.ceil(4 * count / max) : 0));
      cell.title = dayName + " " + String(hour).padStart(2, "0") + ":00 · " + number(count) + (count === 1 ? " commit" : " commits");
      map.append(cell);
    }
  }
  container.append(map);
}
function duration(seconds) {
  const value = Number(seconds);
  if (!Number.isFinite(value) || value <= 0) return "—";
  if (value < 1) return Math.round(value * 1000) + " ms";
  if (value < 90) return (Math.round(value * 10) / 10) + " s";
  if (value < 5400) return Math.round(value / 60) + " min";
  return (Math.round(value / 360) / 10) + " h";
}
function renderPolling(container, polling) {
  clear(container);
  const schedule = polling?.schedule, facts = [
    ["Discovered repositories", number(polling?.discovered)],
    ["Checked in the last hour", number(polling?.polled_hour)],
    ["Checked in the last 24 hours", number(polling?.polled_day)],
    ["Never checked yet", number(polling?.never)],
    ["Oldest check", polling?.oldest ? compactTime(polling.oldest) : "—"],
  ];
  if (schedule) facts.push(
    ["Selected targets", number(schedule.selected_targets)],
    ["Friend repositories rotation", duration(schedule.friend_period_seconds) + " for " + number(schedule.friend_targets)],
    ["Time between friend checks", duration(schedule.friend_spacing_ms / 1000)],
    ["Average repository check", duration(schedule.average_repo_poll_ms / 1000)],
    ["Checks running now", number(schedule.repositories_busy) + " of " + number(schedule.workers)],
    ["Plan updated", compactTime(schedule.updated_at)],
  );
  for (const [label, value] of facts) {
    const fact = node("div", "stat-fact");
    fact.append(node("span", "", label), node("strong", "", value));
    container.append(fact);
  }
  if (!schedule) container.append(node("p", "panel-description", "The archiver publishes its schedule after it starts with this version."));
}
async function loadStatistics(quiet = false) {
  const requestID = ++state.statsRequest, range = state.statsRange;
  for (const button of $$("[data-stats-range]")) button.setAttribute("aria-pressed", String(button.dataset.statsRange === range));
  if (!quiet && !$("#stats-timeline").dataset.loaded) showState($("#stats-timeline"), "Loading statistics…");
  try {
    const result = await pageRequest("/api/statistics?" + query({ range, tz: -new Date().getTimezoneOffset() }));
    if (requestID !== state.statsRequest || state.route !== "statistics") return true;
    const summary = result.summary || {}, periodName = { "24h": "24 hours", "7d": "7 days", "30d": "30 days" }[range];
    $("#stats-status").hidden = true;
    text("#stat-commits-hour", number(summary.commits_hour));
    text("#stat-commits-day", number(summary.commits_day) + " in the last 24 hours");
    text("#stat-events-hour", number(summary.events_hour));
    text("#stat-events-day", number(summary.events_day) + " in the last 24 hours · " + number(summary.pushes_hour) + " pushes this hour");
    text("#stat-refs-hour", number(summary.ref_changes_hour));
    text("#stat-refs-day", number(summary.ref_changes_day) + " in the last 24 hours");
    text("#stat-force", number(summary.force_pushes));
    text("#stat-deletions", number(summary.deletions) + " deletions in the last " + periodName);
    text("#stats-active", number(summary.active_repositories) + " active repositories and " + number(summary.active_people) + " active people in the last " + periodName + ".");
    renderTimeline($("#stats-timeline"), asArray(result.series), Number(result.bucket_seconds) || 3600);
    $("#stats-timeline").dataset.loaded = "true";
    renderBars($("#stats-repos"), asArray(result.top_repositories), "No repository activity in this period.", repoLink,
      repo => (repo.commits || 0) + (repo.events || 0) + (repo.ref_changes || 0),
      repo => [number(repo.commits || 0) + " commits", number(repo.events || 0) + " events", number(repo.ref_changes || 0) + " ref updates"].join(" · "));
    renderBars($("#stats-types"), asArray(result.event_types), "No GitHub events in this period.", item => node("span", "bar-label", eventName(item.label)), item => item.count || 0);
    renderBars($("#stats-actors"), asArray(result.top_actors), "No GitHub events in this period.", item => node("span", "bar-label", item.label || "Unknown"), item => item.count || 0);
    renderBars($("#stats-authors"), asArray(result.top_authors), "No archived commits in this period.", item => node("span", "bar-label", item.name || item.email || "Unknown"), item => item.commits || 0, item => item.email || "");
    renderHeatmap($("#stats-heatmap"), result.heatmap);
    const rewrites = asArray(result.recent_rewrites), list = $("#stats-rewrites"), key = JSON.stringify(rewrites);
    if (list.dataset.renderKey !== key) {
      clear(list);
      if (!rewrites.length) showState(list, "No force-pushes or deletions in this period.");
      else { for (const ref of rewrites) list.append(refRow(ref)); list.dataset.renderKey = key; }
    }
    renderPolling($("#stats-polling"), result.polling);
    return true;
  } catch (error) {
    if (requestID !== state.statsRequest) return true;
    const status = $("#stats-status");
    status.textContent = "Could not load statistics: " + friendlyError(error); status.hidden = false;
    if (!$("#stats-timeline").dataset.loaded) showState($("#stats-timeline"), "Statistics are unavailable.", true);
    return false;
  }
}
for (const button of $$("[data-stats-range]")) button.addEventListener("click", () => {
  if (state.statsRange === button.dataset.statsRange) return;
  state.statsRange = button.dataset.statsRange;
  loadStatistics();
});
$("#stats-all-rewrites").addEventListener("click", () => {
  const form = $("#ref-filter");
  for (const field of form.elements) if (field.name && field.tagName !== "BUTTON") field.value = field.name === "sort" ? "newest" : field.name === "kind" ? "force_push" : "";
  state.refFilters = { sort: "newest", kind: "force_push" }; state.refOffset = 0;
  location.hash = "refs";
});
Object.assign(state, { workersRequest: 0 });
const jobKinds = { feed: "Event feed", authenticated_feed: "Private event feed", discovery: "Repository discovery", repository: "Repository check" };
const jobFailures = {
  mirror_unavailable: "Mirror not downloaded yet", git_read_failed: "Git history could not be read", unsupported_or_oversized: "Unsupported or oversized commit",
  invalid_repository: "Invalid repository name", cancelled: "Stopped before finishing", betterleaks_unavailable: "Scanner not installed",
  betterleaks_incompatible: "Scanner version not supported", betterleaks_invalid_report: "Scanner report unreadable", betterleaks_scan_failed: "Scanner failed",
};
function elapsed(from, to = Date.now()) {
  const start = new Date(from).getTime();
  return Number.isNaN(start) ? "—" : duration(Math.max(0, (to - start) / 1000));
}
function progressBar(done, total, label) {
  const wrap = node("div", "progress"), track = node("div", "bar-track"), fill = node("div", "bar-fill");
  const share = total > 0 ? Math.min(100, 100 * done / total) : 0;
  fill.style.width = share + "%"; track.append(fill);
  track.setAttribute("role", "progressbar"); track.setAttribute("aria-label", label);
  track.setAttribute("aria-valuemin", "0"); track.setAttribute("aria-valuemax", "100"); track.setAttribute("aria-valuenow", String(Math.round(share)));
  const head = node("div", "bar-head");
  head.append(node("span", "bar-label", label), node("span", "bar-value", total > 0 ? Math.floor(share) + "% · " + number(done) + " of " + number(total) : "Nothing queued"));
  wrap.append(head, track);
  return wrap;
}
function jobRow(job, finished) {
  const row = node("div", "job-row" + (job.failed ? " failed" : ""));
  const icon = node("div", "activity-icon", job.kind === "repository" ? "⑂" : job.kind === "discovery" ? "⌕" : "◷"); icon.setAttribute("aria-hidden", "true");
  const body = node("div", "ref-body"), title = node("div", "job-title");
  title.append(node("strong", "", jobKinds[job.kind] || String(job.kind || "Job")));
  const target = String(job.target || "");
  if (job.kind === "repository" && target.includes("/")) {
    const [owner, name] = target.split("/", 2); title.append(repoLink({ owner, name }));
  } else title.append(node("span", "job-target", target));
  body.append(title, node("div", "row-subtitle", [job.reason ? "Why: " + job.reason : "", job.friend ? "Friend target" : "Selected target",
    finished ? "Started " + compactTime(job.started) : "Started " + elapsed(job.started) + " ago"].filter(Boolean).join(" · ")));
  const side = finished ? node("span", "kind" + (job.failed ? " delete" : " ok"), (job.failed ? "Failed · " : "OK · ") + duration((job.duration_ms || 0) / 1000))
    : node("span", "kind running", "Running · " + elapsed(job.started));
  row.append(icon, body, side);
  return row;
}
function renderQueue(container, queue, unit) {
  clear(container);
  const q = queue || {}, total = (q.pending || 0) + (q.running || 0) + (q.failed || 0) + (q.completed || 0);
  container.append(progressBar(q.completed || 0, total, "Repositories finished"));
  const counts = node("div", "queue-counts");
  for (const [label, value] of [["Waiting", q.pending], ["Working", q.running], ["Will retry", q.failed], ["Finished", q.completed]]) {
    const item = node("div", "queue-count"); item.append(node("strong", "", number(value || 0)), node("span", "", label)); counts.append(item);
  }
  container.append(counts, node("p", "panel-description", number(q.commits || 0) + " " + unit.toLowerCase() + "."));
  const active = asArray(q.active);
  container.append(node("div", "section-kicker worker-sub", active.length ? "WORKING ON" : "IDLE"));
  if (!active.length) container.append(node("p", "panel-description", (q.pending || 0) ? "Waiting for the next repository to be claimed." : "No repositories are waiting."));
  for (const repo of active) {
    const row = node("div", "worker-active"); row.append(repoLink(repo), node("span", "bar-value", number(repo.commits) + " commits done so far")); container.append(row);
  }
  const errors = asArray(q.errors);
  if (errors.length) {
    container.append(node("div", "section-kicker worker-sub", "WAITING TO RETRY"));
    for (const item of errors) {
      const row = node("div", "worker-active"); row.append(node("span", "bar-label", jobFailures[item.label] || String(item.label || "Unknown").replaceAll("_", " ")), node("span", "bar-value", number(item.count))); container.append(row);
    }
  }
}
function renderWorkers(result) {
  const plan = result.schedule, collector = result.collector || {}, now = Date.now();
  const running = Boolean(collector.running);
  text("#workers-state", running ? "Running" : collector.state === "stopped" ? "Stopped" : "Not responding");
  $("#workers-dot").className = "stat-icon " + (running ? "mint" : "amber");
  text("#workers-uptime", running && plan?.started_at ? "Schedule running for " + elapsed(plan.started_at, now) : collector.last_seen ? "Last seen " + compactTime(collector.last_seen) : "Never seen");
  const age = plan ? (now - new Date(plan.updated_at).getTime()) / 1000 : Infinity, stale = $("#workers-stale");
  stale.hidden = Boolean(plan) && age < 30;
  stale.textContent = !plan ? "The archiver has not published its activity yet. It does so every few seconds after it starts with this version." : "This activity snapshot is from " + compactTime(plan.updated_at) + (running ? "." : "; the archiver is not running.");
  const hour = asArray(plan?.last_hour), done = hour.reduce((sum, c) => sum + (c.done || 0), 0), failed = hour.reduce((sum, c) => sum + (c.failed || 0), 0);
  text("#workers-busy", plan ? number(plan.repositories_busy) + " of " + number(plan.workers) : "—");
  text("#workers-waiting", plan ? number(plan.selected_due) + " selected repositories due · " + number(plan.triggered_waiting) + " triggered by activity" : "—");
  text("#workers-done", plan ? number(done) : "—");
  text("#workers-failed", plan ? number(failed) + " failed" : "—");
  const friends = plan?.friend_targets || 0, fresh = plan?.friend_fresh || 0;
  text("#workers-rotation", friends ? Math.floor(100 * fresh / friends) + "%" : "—");
  text("#workers-rotation-detail", friends ? duration(plan.friend_period_seconds) + " rotation for " + number(friends) + " targets" : "No friend-added targets");

  const list = $("#workers-running"), jobs = asArray(plan?.running);
  clear(list);
  if (!jobs.length) showState(list, plan ? "Nothing is running right now." : "No activity published yet.");
  for (const job of jobs) list.append(jobRow(job, false));
  const next = plan?.next_friend_at ? new Date(plan.next_friend_at).getTime() : NaN;
  text("#workers-next", !plan ? "Waiting for the archiver." : friends ? "Next friend check " + (next > now ? "in " + elapsed(now, next) : "as soon as a worker is free") + " · one every " + duration(plan.friend_spacing_ms / 1000) + " · average repository check " + duration(plan.average_repo_poll_ms / 1000) + "." : "Average repository check " + duration(plan.average_repo_poll_ms / 1000) + ".");

  const rotation = $("#workers-rotation-panel");
  clear(rotation);
  if (!friends) showState(rotation, "No friend-added targets.");
  else {
    rotation.append(progressBar(fresh, friends, "Checked this rotation"));
    const facts = node("div", "queue-counts");
    for (const [label, value] of [["Rotation", duration(plan.friend_period_seconds)], ["Between checks", duration(plan.friend_spacing_ms / 1000)], ["Still waiting", number(friends - fresh)], ["Selected targets", number(plan.selected_targets)]]) {
      const item = node("div", "queue-count"); item.append(node("strong", "", value), node("span", "", label)); facts.append(item);
    }
    rotation.append(facts);
  }
  renderBars($("#workers-hour"), hour, plan ? "No checks finished in the last hour." : "No activity published yet.",
    c => node("span", "bar-label", (jobKinds[c.kind] || c.kind) + (c.friend ? " · friends" : " · selected")), c => c.done || 0,
    c => (c.failed ? number(c.failed) + " failed" : "No failures"));
  renderQueue($("#workers-credentials"), result.credentials, "Commits scanned");
  renderQueue($("#workers-identities"), result.commit_users, "Commits indexed");
  if (result.pushes_queued) $("#workers-identities").append(node("p", "panel-description", number(result.pushes_queued) + " archived pushes are waiting for their commits to be linked."));

  const recent = $("#workers-recent"), finished = asArray(plan?.recent);
  clear(recent);
  if (!finished.length) showState(recent, plan ? "No checks have finished since the archiver started." : "No activity published yet.");
  for (const job of finished) recent.append(jobRow(job, true));

  const tasks = $("#workers-panel-tasks"), ref = result.ref_dates || {}, friendsCheck = result.friend_checks || {};
  clear(tasks);
  for (const [label, value] of [
    ["Historical ref dates", ref.running ? "Indexing now" : "Up to date"],
    ["Commit dates recorded", number(ref.indexed)],
    ["Refs still undated", number(ref.unresolved)],
    ["Last friend discovery", friendsCheck.last ? compactTime(friendsCheck.last) : "Never"],
    ["Friend checks · 24 hours", number(friendsCheck.checked_day)],
    ["Friend checks · total", number(friendsCheck.checked)],
  ]) {
    const fact = node("div", "stat-fact"); fact.append(node("span", "", label), node("strong", "", value)); tasks.append(fact);
  }
}
async function loadWorkers(quiet = false) {
  const requestID = ++state.workersRequest;
  if (!quiet && !$("#workers-running").dataset.loaded) showState($("#workers-running"), "Loading workers…");
  try {
    const result = await request("/api/workers");
    if (requestID !== state.workersRequest || state.route !== "workers") return true;
    $("#workers-status").hidden = true;
    renderWorkers(result);
    $("#workers-running").dataset.loaded = "true";
    return true;
  } catch (error) {
    if (requestID !== state.workersRequest) return true;
    const status = $("#workers-status");
    status.textContent = "Could not load worker status: " + friendlyError(error); status.hidden = false;
    return false;
  }
}
function route() {
  const previousRoute = state.route;
  const [candidate, params] = (location.hash.slice(1) || "overview").split("?", 2);
  state.route = Object.hasOwn(titles, candidate) ? candidate : "overview";
  if (state.route === "repository" && params) {
    const query = new URLSearchParams(params);
    const owner = query.get("owner"), name = query.get("name");
    if (!owner || !name) state.route = "targets";
    else if (state.repo?.owner !== owner || state.repo?.name !== name) resetRepository({ owner, name });
  }
  if (state.route === "repository" && !state.repo) state.route = "targets";
  if (previousRoute !== state.route) {
    for (const { controller } of pendingPages.values()) controller.abort();
    pendingPages.clear();
  }
  if (previousRoute === "targets" && state.route !== "targets") cancelUserSearch(true);
  for (const page of $$(".page")) page.hidden = page.id !== "page-" + state.route;
  for (const link of $$("[data-route]")) {
    const active = link.dataset.route === state.route || (state.route === "repository" && link.dataset.route === "targets");
    link.classList.toggle("active", active);
    if (active) link.setAttribute("aria-current", "page"); else link.removeAttribute("aria-current");
  }
  text("#breadcrumb", titles[state.route]);
  if (state.route === "overview") loadOverview();
  if (state.route === "statistics") loadStatistics();
  if (state.route === "workers") loadWorkers();
  if (state.route === "activity") { loadFilterOptions(); loadEvents(); }
  if (state.route === "refs") loadRefs();
  if (state.route === "credentials") loadCredentials();
  if (state.route === "commit-users") loadCommitUsers();
  if (state.route === "targets") loadTargets();
  if (state.route === "repository") { loadHistory(); loadRepoChanges(); }
}

window.addEventListener("hashchange", route);
$("#refresh").addEventListener("click", route);
for (const button of $$('[data-go]')) button.addEventListener("click", () => { location.hash = button.dataset.go; });
$("#close-dialog").addEventListener("click", () => $("#event-dialog").close());
$("#close-edit").addEventListener("click", () => $("#edit-dialog").close());
$("#cancel-edit").addEventListener("click", () => $("#edit-dialog").close());
$("#edit-form").addEventListener("submit", async event => {
  event.preventDefault();
  const form = event.currentTarget, edit = state.edit;
  if (!edit) return;
  const ok = await updateConfig(config => {
    const item = edit.kind === "repo" ? config.repositories.find(repo => same(repo.owner, edit.target.owner) && same(repo.name, edit.target.name)) : config.users.find(user => same(user.login, edit.target.login));
    if (!item) throw new Error("This target is no longer configured.");
    item.poll_interval = form.elements.poll_interval.value.trim();
    if (edit.kind === "user") {
      item.discover_repositories = form.elements.discover_repositories.checked;
      item.authenticated_events = form.elements.authenticated_events.checked;
    }
  }, "Target settings saved.");
  if (ok) $("#edit-dialog").close();
});
function dateFilters(form, dateError) {
  const values = filters(form);
  dateError.hidden = true;
  const start = values.from_date ? new Date(values.from_date + "T00:00:00") : null;
  const end = values.to_date ? new Date(values.to_date + "T00:00:00") : null;
  if ((start && !Number.isFinite(start.getTime())) || (end && !Number.isFinite(end.getTime())) || (start && end && end < start)) {
    dateError.textContent = "Choose a valid date range. The end date must be on or after the start date.";
    dateError.hidden = false;
    return null;
  }
  if (start) values.from = start.toISOString();
  if (end) {
    end.setDate(end.getDate() + 1);
    values.before = end.toISOString();
  }
  delete values.from_date;
  delete values.to_date;
  return values;
}
$("#event-filter").addEventListener("submit", event => {
  event.preventDefault();
  const values = dateFilters(event.currentTarget, $("#event-date-error"));
  if (!values) return;
  state.eventFilters = values;
  if (state.eventFilters.repo) {
    const [owner, name] = state.eventFilters.repo.split("/");
    state.eventFilters.repo_owner = owner; state.eventFilters.repo_name = name;
  }
  delete state.eventFilters.repo;
  state.eventOffset = 0; loadEvents();
});
$("#ref-filter").addEventListener("submit", event => {
  event.preventDefault();
  const values = dateFilters(event.currentTarget, $("#ref-date-error"));
  if (!values) return;
  state.refFilters = values;
  state.refOffset = 0;
  loadRefs();
});
$("#event-filter").addEventListener("reset", () => { $("#event-date-error").hidden = true; state.eventFilters = {}; state.eventOffset = 0; loadEvents(); setTimeout(() => { optionFilters.forEach(option => option.reset()); loadFilterOptions(); }, 0); });
$("#ref-filter").addEventListener("reset", () => {
  $("#ref-date-error").hidden = true;
  state.refFilters = { sort: "newest" };
  state.refOffset = 0;
  loadRefs();
});
$("#event-prev").addEventListener("click", () => { state.eventOffset = Math.max(0, state.eventOffset - pageSize); loadEvents(); });
$("#event-next").addEventListener("click", () => { if (state.eventMore) { state.eventOffset += pageSize; loadEvents(); } });
$("#ref-prev").addEventListener("click", () => { state.refOffset = Math.max(0, state.refOffset - pageSize); loadRefs(); });
$("#credential-filter").addEventListener("submit", event => {
  event.preventDefault();
  state.credentialFilters = filters(event.currentTarget);
  state.credentialOffset = 0;
  loadCredentials();
});
$("#credential-filter").addEventListener("reset", () => {
  state.credentialFilters = {};
  state.credentialOffset = 0;
  loadCredentials();
});
$("#credential-prev").addEventListener("click", () => { state.credentialOffset = Math.max(0, state.credentialOffset - pageSize); loadCredentials(); });
$("#credential-next").addEventListener("click", () => { state.credentialOffset += pageSize; loadCredentials(); });
$("#credential-rescan").addEventListener("click", async event => {
  const button = event.currentTarget;
  button.disabled = true;
  button.textContent = "Queueing rescan…";
  try {
    const result = await request("/api/credentials/rescan", { method: "POST" });
    state.credentialOffset = 0;
    ++state.credentialRequest;
    notice("Full credential rescan queued for " + number(result.repositories) +
      " repositories. All retained commits will be checked again, regardless of filters. The collector processes this queue.");
    if (state.route === "credentials") await loadCredentials();
  } catch (error) {
    notice("Could not queue credential rescan: " + friendlyError(error), true);
  } finally {
    button.disabled = false;
    button.textContent = "Rescan all commits";
  }
});
let commitUserSearchTimer;
function applyCommitUserFilters() {
  clearTimeout(commitUserSearchTimer);
  state.commitUserTyping = false;
  state.commitUserFilters = filters($("#commit-user-filter"));
  state.commitUserOffset = 0;
  loadCommitUsers();
}
$("#commit-user-filter").addEventListener("submit", event => { event.preventDefault(); applyCommitUserFilters(); });
$("#commit-user-filter [name=q]").addEventListener("input", () => {
  clearTimeout(commitUserSearchTimer);
  pendingPages.get("/api/commit-users")?.controller.abort();
  ++state.commitUserRequest; // Ignore results for a query superseded by typing.
  state.commitUserTyping = true;
  $("#commit-user-prev").disabled = true;
  $("#commit-user-next").disabled = true;
  commitUserSearchTimer = setTimeout(applyCommitUserFilters, searchIdleMs);
});
$("#commit-user-filter [name=kind]").addEventListener("change", applyCommitUserFilters);
$("#commit-user-filter").addEventListener("reset", () => {
  clearTimeout(commitUserSearchTimer);
  state.commitUserTyping = false;
  state.commitUserFilters = {};
  state.commitUserOffset = 0;
  loadCommitUsers();
});
$("#commit-user-prev").addEventListener("click", () => {
  state.commitUserOffset = Math.max(0, state.commitUserOffset - pageSize);
  loadCommitUsers();
});
$("#commit-user-next").addEventListener("click", () => {
  if (state.commitUserMore) { state.commitUserOffset += pageSize; loadCommitUsers(); }
});
$("#ref-next").addEventListener("click", () => { if (state.refMore) { state.refOffset += pageSize; loadRefs(); } });
$("#target-prev").addEventListener("click", () => {
  state.targetOffset = Math.max(0, state.targetOffset - targetPageSize);
  loadTargets();
});
$("#target-next").addEventListener("click", () => {
  if (!state.targetMore) return;
  state.targetOffset += targetPageSize;
  loadTargets();
});
$("#target-user-prev").addEventListener("click", () => {
  if (!state.userPageStarts?.length) return;
  state.userOffset = state.userPageStarts.pop();
  $("#target-user-prev").disabled = $("#target-user-next").disabled = true;
  loadTargets();
});
$("#target-user-next").addEventListener("click", () => {
  if (!state.userMore || !state.userVisible) return;
  (state.userPageStarts ??= []).push(state.userOffset);
  state.userOffset += state.userVisible;
  $("#target-user-prev").disabled = $("#target-user-next").disabled = true;
  loadTargets();
});
$("#history-prev").addEventListener("click", () => { state.historyOffset = Math.max(0, state.historyOffset - pageSize); loadHistory(); });
$("#history-next").addEventListener("click", () => { if (state.historyMore) { state.historyOffset += pageSize; loadHistory(); } });
$("#history-show-all").addEventListener("click", () => {
  state.refFocusRequest++;
  state.historyFocus = null;
  state.historyOffset = 0;
  text("#history-view-label", "All archived commits");
  $("#history-show-all").hidden = true;
  clear($("#history-focus-tips"));
  loadHistory();
});
$("#repo-change-kind").addEventListener("change", () => { state.repoChangeOffset = 0; loadRepoChanges(); });
$("#repo-change-prev").addEventListener("click", () => { state.repoChangeOffset = Math.max(0, state.repoChangeOffset - pageSize); loadRepoChanges(); });
$("#repo-change-next").addEventListener("click", () => { state.repoChangeOffset += pageSize; loadRepoChanges(); });
$("#repo-bundle").addEventListener("click", () => { if (state.repo) bundle(state.repo); });
$("#snapshot-download").addEventListener("click", () => {
  if (state.repo && state.selectedSHA) window.location.assign("/api/repository/snapshot?" + query(repoQuery({ sha: state.selectedSHA })));
});
$("#commit-bundle-download").addEventListener("click", () => {
  if (state.repo && state.selectedSHA) window.location.assign("/api/repository/commit-bundle?" + query(repoQuery({ sha: state.selectedSHA })));
});
let userSearchTimer;
$("#user-search").addEventListener("input", event => {
  cancelUserSearch(true);
  if (!event.isComposing && event.currentTarget.value.trim().length >= 2) {
    userSearchTimer = setTimeout(searchUsers, searchIdleMs);
  }
});
$("#user-search-button").addEventListener("click", () => { clearTimeout(userSearchTimer); searchUsers(); });
$("#user-search").addEventListener("keydown", event => {
  if (event.isComposing) return;
  if (event.key === "ArrowDown" && asArray(state.searchResults).length) { event.preventDefault(); moveSearchSelection(1); }
  else if (event.key === "ArrowUp" && asArray(state.searchResults).length) { event.preventDefault(); moveSearchSelection(-1); }
  else if (event.key === "Escape") { event.preventDefault(); cancelUserSearch(true); }
  else if (event.key === "Enter") {
    event.preventDefault(); clearTimeout(userSearchTimer);
    if (state.searchIndex >= 0 && asArray(state.searchResults)[state.searchIndex]) selectSearchUser(state.searchResults[state.searchIndex]); else searchUsers();
  }
});
for (const button of $$('[data-export]')) button.addEventListener("click", () => {
  const values = button.dataset.export === "events" ? state.eventFilters : state.refFilters;
  window.location.assign("/api/export/" + button.dataset.export + "?" + query({ ...values, format: button.dataset.format }));
});
$("#repo-form").addEventListener("submit", async event => {
  event.preventDefault();
  const form = event.currentTarget, value = filters(form);
  const ok = await updateConfig(config => config.repositories.push({ owner: value.owner, name: value.name, poll_interval: value.poll_interval }), "Repository added.");
  if (ok) form.reset();
});
$("#user-form").addEventListener("submit", async event => {
  event.preventDefault();
  const form = event.currentTarget, value = filters(form);
  const submit = $("button[type=submit]", form);
  const autoAddFriends = form.elements.auto_add_friends.checked;
  const payload = { login: value.login, poll_interval: value.poll_interval, discover_repositories: form.elements.discover_repositories.checked, authenticated_events: form.elements.authenticated_events.checked, auto_add_friends: autoAddFriends };
  submit.disabled = true;
  const previousLabel = submit.textContent;
  submit.textContent = autoAddFriends ? "Checking friends…" : "Adding…";
  try {
    const result = await request("/api/targets/users", { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify(payload) });
    const parts = ["Person added."];
    const added = asArray(result.added_friends);
    if (added.length) {
      const preview = added.slice(0, 5).join(", ") + (added.length > 5 ? " +" + (added.length - 5) + " more" : "");
      parts.push("Also added " + added.length + " " + (added.length === 1 ? "friend" : "friends") + " (" + preview + ").");
    } else if (result.skipped_popular) {
      parts.push("Skipped friend check (100+ followers/following).");
    } else if (result.rate_limited) {
      parts.push("GitHub API rate limit reached before friends could be checked.");
    } else if (result.friend_error) {
      parts.push("Could not check friends (" + result.friend_error + ").");
    } else if (autoAddFriends && result.already_tracked && !result.checked_friends) {
      parts.push("All friends are already tracked.");
    }
    if (added.length && result.rate_limited) parts.push("Stopped early due to GitHub API rate limit.");
    else if (result.truncated) parts.push("Stopped early after reaching the friend lookup limit.");
    parts.push("Changes apply while the archiver is running. Existing archive data is retained.");
    notice(parts.join(" "));
    form.reset();
    await loadTargets();
  } catch (error) {
    notice("Could not save configuration: " + friendlyError(error), true);
  } finally {
    submit.disabled = false;
    submit.textContent = previousLabel;
  }
});
$("#user-search").setAttribute("role", "combobox");
$("#user-search").setAttribute("aria-autocomplete", "list");
$("#user-search").setAttribute("aria-controls", "user-search-results");
$("#user-search").setAttribute("aria-expanded", "false");
$("#user-search-results").setAttribute("role", "listbox");
$("#check-all-friends").addEventListener("click", event => checkFriends({ all: true }, event.currentTarget));
$("#friend-settings-form").addEventListener("submit", async event => {
  event.preventDefault();
  const form = event.currentTarget;
  const payload = {
    max_connections: Number.parseInt(form.elements.max_connections.value, 10),
    max_depth: Number.parseInt(form.elements.max_depth.value, 10),
    max_checks: Number.parseInt(form.elements.max_checks.value, 10)
  };
  try {
    const saved = await request("/api/targets/users/friend-settings", { method: "PUT", headers: { "Content-Type": "application/json" }, body: JSON.stringify(payload) });
    state.friendSettings = saved;
    renderTargets();
    notice("Friend scan limits saved.");
  } catch (error) {
    notice("Could not save friend scan limits: " + friendlyError(error), true);
  }
});
setupTargetControls();
new ResizeObserver(fitPeoplePage).observe($("#configured-users"));
setupRecentRefs();
setupOptionFilters();
$("#live-status").textContent = "View updates every 10 seconds";
$("#live-status").title = "The browser refreshes this view every 10 seconds. The archiver polls GitHub on its configured schedule.";
route();
if (location.hash && location.hash !== "#overview") loadStats();
async function liveRefresh() {
  if (document.hidden || state.refreshing) return;
  if (pendingPages.size) { await loadStats(true); return; }
  state.refreshing = true;
  const status = $("#live-status");
  try {
    const browsing = Boolean(document.querySelector("dialog[open]"));
    let ok = true;
    if (state.route === "overview" && !browsing) ok = await loadOverview(true);
    else {
      ok = await loadStats(true);
      if (state.route === "repository" && state.historyOffset === 0) ok = (await loadHistory(true)) && ok;
      if (state.route === "repository" && state.repoChangeOffset === 0) ok = (await loadRepoChanges(true)) && ok;
      if (!browsing) {
        if (state.route === "statistics") ok = (await loadStatistics(true)) && ok;
        if (state.route === "workers") ok = (await loadWorkers(true)) && ok;
        if (state.route === "activity") ok = (await loadEvents(true)) && ok;
        if (state.route === "refs") ok = (await loadRefs(true)) && ok;
        if (state.route === "credentials") ok = (await loadCredentials(true)) && ok;
        if (state.route === "commit-users") ok = (await loadCommitUsers(true)) && ok;
        if (state.route === "targets") ok = (await loadTargets(true)) && ok;
      }
    }
    status.textContent = ok ? "View refreshed " + new Intl.DateTimeFormat(undefined, { hour: "2-digit", minute: "2-digit", second: "2-digit" }).format(new Date()) : "View refresh failed; retrying";
    status.classList.toggle("error", !ok);
  } catch (_) { status.textContent = "Update failed; retrying"; status.classList.add("error"); }
  finally { state.refreshing = false; }
}
setInterval(liveRefresh, 10000);
document.addEventListener("visibilitychange", () => { if (!document.hidden) liveRefresh(); });
let resizeTimer;
window.addEventListener("resize", () => {
  clearTimeout(resizeTimer);
  resizeTimer = setTimeout(() => { if (state.route === "repository" && state.historyCommits) drawGraph(state.historyCommits, $("#commit-list")); }, 100);
});
