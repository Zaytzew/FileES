import { Browser, Events, Window } from "/wails/runtime.js";
import { GUIService } from "./bindings/filees/cmd/filees-gui-wails/index.js";
import * as HeadBrowser from "./bindings/filees/cmd/filees-gui-wails/headbrowserservice.js";
import * as SettingsService from "./bindings/filees/cmd/filees-gui-wails/settingsservice.js";
import { initializeTheme, setThemePreference } from "./theme-preference.js";
import { initializeLanguage, t, tn, getLocale } from "./i18n.js";
import { readRepoView, saveRepoView, repoSection, repoOrder } from "./repo-view.js";
import { initializeLanguageMenu } from "./language-menu.js";
import { shelvesFor, unparentedShelves } from "./shelf-layout.js";
import { parseDrawers, groupDrawers, commitDrawerChange } from "./drawer-layout.js";
import { reconcileRepositoryHTML, repoToolsWidth } from "./repository-dom.js";
import { initializeProgressOverlay } from "./progress-overlay.js";
import { initializePulseOrbits } from "./pulse-orbits.js";
import { updateDownloadLine } from "./update-download.js";
import { storageCapacityMarkup } from "./storage-capacity.js";
import { localAllocationMarkup } from "./local-allocation.js";
import { importProgressLine, reconcileProgressLine } from "./import-progress.js";
import { retainedRecovery } from "./retained-recovery.js";
import { filterRepositories, searchText } from "./repository-search.js";
import { queuePreparing, queuedChangesLine, queueSummary } from "./queue-state.js";
import { anchorRuntimeMarkup } from "./anchor-runtime.js";
import { createSnapshotReceiver } from "./snapshot-delivery.js";
import { folderAlertBadges } from "./folder-alerts.js";

initializeTheme();
initializeLanguage();
initializeLanguageMenu();
// Long waits (repository creation, first publication, first checkout) cover
// the window; see progress-overlay.js.
initializeProgressOverlay({ snapshot: () => currentSnapshot, bytes: (value) => bytes(value) });
// Status rings at 20 fps instead of a CSS animation; see pulse-orbits.js.
initializePulseOrbits();

// Local Wails presentation event, not daemon IPC. Only the main window sends
// the resolved language; secondary windows follow the existing preference.
const syncNativeLanguage = () => Events.Emit("filees:native-language", getLocale())
  .catch(error => console.debug("Native language synchronization failed", error));
window.addEventListener("filees:language-changed", syncNativeLanguage);
syncNativeLanguage();

const $ = (selector) => document.querySelector(selector);
const escapeHTML = (value) => String(value ?? "")
  .replaceAll("&", "&amp;")
  .replaceAll("<", "&lt;")
  .replaceAll(">", "&gt;")
  .replaceAll('"', "&quot;")
  .replaceAll("'", "&#039;");

const localizedStates = new Set(["active", "busy", "initializing", "baselining", "paused", "stopping", "offline", "attention", "unattached", "disabled", "revoked", "unknown", "deleted"]);

const actionErrors = {
  get action_disconnected() { return t("error.action_disconnected"); },
  get action_stale() { return t("error.action_stale"); },
  get action_repository_missing() { return t("error.action_repository_missing"); },
  get action_repository_initializing() { return t("error.action_repository_initializing"); },
  get action_not_attached() { return t("error.action_not_attached"); },
  get action_read_only() { return t("error.action_read_only"); },
  get action_capability_unavailable() { return t("error.action_capability_unavailable"); },

  get actions_unavailable() { return t("error.actionsUnavailable"); },
  get action_unavailable() { return t("error.actionUnavailable"); },
  get action_queue_busy() { return t("error.queueBusy"); },
};

let currentSnapshot = null;
let repositoryQuery = "";
let selectedDeletedCopy = null;
let deletedCopyReturnFocus = null;
let selectedAnnouncementID = "";
let announcementAckPending = "";
let announcementReturnFocus = null;
let selectedLockReleaseID = "";
let lockReleaseReturnFocus = null;
const lockReleaseInFlight = new Set();
const selectedPublicShares = new Set();
let selectedPublicShareServer = "";
const renderedHTML = new WeakMap();
const expandedServers = new Set();
const seenServers = new Set();
const initialWindowWidth = 1180;
const autoFit = {
  enabled: true,
  appliedWidth: initialWindowWidth,
  running: false,
  queued: false,
  suppressResizeUntil: 0,
};

function replaceHTMLIfChanged(node, html) {
  if (renderedHTML.get(node) === html) return false;
  renderedHTML.set(node, html);
  if (node.id === "repositories") reconcileRepositoryHTML(node, html);
  else node.innerHTML = html;
  return true;
}

function recordNumber(value, key) {
  return Number(value?.[key] ?? value?.[key.toLowerCase()] ?? 0);
}

function renderedTextWidth(node) {
  if (!node) return 0;
  const range = document.createRange();
  range.selectNodeContents(node);
  const width = range.getBoundingClientRect().width;
  range.detach?.();
  return width;
}

function prepareRepositoryWidths() {
  const rows = [...document.querySelectorAll(".repo-row")];
  const compactMinimum = window.innerWidth <= 800 ? 220 : window.innerWidth <= 900 ? 230 : 240;
  document.querySelectorAll(".server-folders").forEach((panel) => {
    const panelRows = [...panel.querySelectorAll(".repo-row")];
    const titleWidth = panelRows.reduce((largest, row) => {
      const open = row.querySelector(".repo-open");
      const name = row.querySelector(".repo-name strong");
      // Only the user-facing folder name defines the identity column. The
      // secondary absolute path is allowed to ellipsise inside that width;
      // treating it as a minimum used to push the realm counter and size
      // column outside an otherwise wide enough full-screen panel.
      // A block's scrollWidth includes the grid width assigned during the
      // previous pass. Feeding it back into --repo-title-min made the panel
      // grow on every daemon snapshot. A DOM range measures only the rendered
      // glyphs, so identical repository names now produce a stable minimum.
      const nameWidth = renderedTextWidth(name);
      const natural = (open?.getBoundingClientRect().width || 0) + nameWidth + 9;
      return Math.max(largest, Math.ceil(natural));
    }, compactMinimum);
    const actionsWidth = panelRows.reduce((largest, row) => {
      const tools = row.querySelector(".repo-tools");
      if (!tools) return largest;
      const widths = [...tools.children].map(button => button.getBoundingClientRect().width);
      return Math.max(largest, repoToolsWidth(widths));
    }, 0);
    // Folder names are identifiers, not prose. Keep them whole and let this
    // surface scroll if necessary; only the subordinate path may ellipsise.
    // Actions reserve only buttons that exist in this server panel.
    panel.style.setProperty("--repo-title-min", `${titleWidth}px`);
    panel.style.setProperty("--repo-actions-column", `${Math.max(44, actionsWidth)}px`);
  });
  return rows;
}

function repositoryOverflow(rows) {
  const rowOverflow = rows.reduce((largest, row) => Math.max(largest, row.scrollWidth - row.clientWidth), 0);
  const panelOverflow = [...document.querySelectorAll(".server-folders")]
    .reduce((largest, panel) => Math.max(largest, panel.scrollWidth - panel.clientWidth), 0);
  return Math.max(rowOverflow, panelOverflow);
}

// The columns are measured on every layout change, not only when the window
// may still grow. The HEAD browser action appears only once the snapshot is
// fresh; after an update restart the column kept the width of the stale
// first render and the new button covered the size column (owner,
// 2026-09-25), because a manual shrink or a fit in progress skipped the pass.
function scheduleWindowFit() {
  if (autoFit.queued) return;
  autoFit.queued = true;
  window.requestAnimationFrame(() => {
    autoFit.queued = false;
    prepareRepositoryWidths();
    if (autoFit.enabled) fitWindowToRepositories();
  });
}

async function fitWindowToRepositories() {
  if (!autoFit.enabled || autoFit.running) return;
  const rows = prepareRepositoryWidths();
  if (!rows.length) return;
  const overflow = repositoryOverflow(rows);
  if (overflow <= 2) return;

  autoFit.running = true;
  let resized = false;
  try {
    const [maximised, fullscreen, size, screen, position] = await Promise.all([
      Window.IsMaximised(), Window.IsFullscreen(), Window.Size(), Window.GetScreen(), Window.RelativePosition(),
    ]);
    if (maximised || fullscreen) return;

    const currentWidth = recordNumber(size, "Width");
    const currentHeight = recordNumber(size, "Height");
    const workWidth = recordNumber(screen?.WorkArea, "Width");
    const maxWidth = Math.max(currentWidth, workWidth - 24);
    if (!currentWidth || !currentHeight || currentWidth >= maxWidth - 2) return;

    // The repository column receives roughly two thirds of additional window
    // width while the activity column is visible.  A bounded iterative pass
    // accounts for both that grid ratio and different platform decorations.
    const targetWidth = Math.min(maxWidth, currentWidth + Math.max(24, Math.ceil(overflow * 1.6) + 12));
    if (targetWidth <= currentWidth + 2) return;

    autoFit.suppressResizeUntil = Date.now() + 700;
    autoFit.appliedWidth = Math.max(autoFit.appliedWidth, targetWidth);
    await Window.SetSize(targetWidth, currentHeight);
    resized = true;

    // Growing preserves the upper-left corner.  Keep the new right edge in
    // the current monitor's work area without disturbing a safely placed
    // window.
    const x = recordNumber(position, "X");
    const y = recordNumber(position, "Y");
    const maxX = Math.max(0, workWidth - targetWidth);
    if (x > maxX) await Window.SetRelativePosition(maxX, Math.max(0, y));
  } catch (error) {
    console.warn("Nie udało się dopasować szerokości panelu FileES", error);
  } finally {
    autoFit.running = false;
    // One more layout pass makes the measurement exact after the CSS grid has
    // redistributed the newly available width.
    if (resized) window.setTimeout(scheduleWindowFit, 80);
  }
}

function bytes(value) {
  const amount = Number(value || 0);
  if (amount < 1024) return `${amount} B`;
  const units = ["KB", "MB", "GB", "TB"];
  let scaled = amount / 1024;
  let unit = units[0];
  for (let i = 1; scaled >= 1024 && i < units.length; i += 1) {
    scaled /= 1024;
    unit = units[i];
  }
  return `${scaled.toLocaleString(getLocale(), { maximumFractionDigits: scaled < 10 ? 1 : 0 })} ${unit}`;
}

function dateTime(value) {
  if (!value) return t("time.notRefreshed");
  const date = new Date(value);
  if (Number.isNaN(date.getTime())) return value;
  return t("time.stateAt", { time: date.toLocaleTimeString(getLocale(), { hour: "2-digit", minute: "2-digit", second: "2-digit" }) });
}

// A realm on a demo server ends at demo_expires_at, when the server removes it
// with everything in it. Until then the card counts down; after it the card
// says the demo ended - the server refuses this client from then on, and
// "server unavailable" would suggest waiting for something that never returns.
function demoPresentation(server, now = Date.now()) {
  const expires = Date.parse(server?.demo_expires_at || "");
  if (!Number.isFinite(expires)) return null;
  const at = new Date(expires).toLocaleString(getLocale(), { dateStyle: "short", timeStyle: "short" });
  const left = expires - now;
  if (left <= 0) {
    return { ended: true, text: `${t("server.demo.badge")} · ${t("server.demo.ended")}`, title: t("server.demo.endedDetail") };
  }
  const minutes = Math.max(1, Math.ceil(left / 60000));
  const time = minutes >= 60 ? `${Math.floor(minutes / 60)} h ${minutes % 60} min` : `${minutes} min`;
  return { ended: false, text: `${t("server.demo.badge")} · ${t("server.demo.left", { time })}`, title: t("server.demo.expiresAt", { time: at }) };
}

function shortDateTime(value) {
  if (!value) return "czas nieznany";
  const date = new Date(value);
  if (Number.isNaN(date.getTime())) return value;
  return date.toLocaleString(getLocale(), { day: "2-digit", month: "2-digit", year: "numeric", hour: "2-digit", minute: "2-digit" });
}

// dataAge answers the question the header used to answer with the wrong
// measurement: how old is what we are showing, per server.
//
// The daemon link and the projection are two different facts, and the header
// used to report the first while naming the second. On 2026-09-02 every
// repository on `manual` rendered as current while its view had been refused
// for ten days - the interface was telling the truth about a connection nobody
// had asked about.
//
// The reservation emission is not consulted here on purpose. It answers its
// own question honestly and is already rendered in the reservations panel, but
// the same server can be fresh there and refused here because the two travel
// different SSH commands. Reading one as the other is the mistake this
// replaces, only inverted.
// A detached server is deliberately NOT rendered in the connection header.
//
// A detachment is something the owner did on purpose, confirming three times,
// and a banner naming the server afterwards is neither news nor help: nothing
// about re-activation can be done from the client, so the sentence is pure
// clutter. It can be worse than clutter - the name of a server and of its
// repositories staying on screen after someone deliberately cut ties with it is
// an exposure, not an untidiness, and no wording fixes that.
//
// snapshot.servers never carries a detached server any more: the reducer
// removes it and its repositories entirely. What arrives instead is
// snapshot.detachments, which is the moment rather than the flag, and it is
// rendered only in the collapsed card below and in the journal.

function ageInWords(value) {
  const at = Date.parse(value || "");
  if (!Number.isFinite(at)) return "";
  const minutes = Math.floor((Date.now() - at) / 60000);
  if (minutes < 2) return t("time.justNow");
  if (minutes < 90) return new Intl.RelativeTimeFormat(getLocale()).format(-minutes, "minute");
  const hours = Math.floor(minutes / 60);
  if (hours < 36) return new Intl.RelativeTimeFormat(getLocale()).format(-hours, "hour");
  const days = Math.floor(hours / 24);
  return new Intl.RelativeTimeFormat(getLocale()).format(-days, "day");
}

// Presentation only: chronology and grouping remain the host's projection.
function journalTime(item, now = new Date()) {
  const date = new Date(item.timestamp || "");
  if (!Number.isFinite(date.getTime())) return item.relative_time || "";
  const delta = now - date;
  if (delta < 60000) return t("time.justNow");
  if (delta < 600000) return new Intl.RelativeTimeFormat(getLocale()).format(-Math.floor(delta / 60000), "minute");
  if (date.toDateString() === now.toDateString()) return date.toLocaleTimeString(getLocale(), {hour: "2-digit", minute: "2-digit"});
  const calendarDay = d => Date.UTC(d.getFullYear(), d.getMonth(), d.getDate());
  const days = Math.round((calendarDay(now) - calendarDay(date)) / 86400000);
  return new Intl.RelativeTimeFormat(getLocale(), {numeric: "auto"}).format(-days, "day");
}

function renderSyncPause(snapshot) {
  const state = snapshot.sync_pause || {};
  const paused = Boolean(state.manual || state.draft);
  const button = $("#sync-pause");
  if (!button) return;
  button.dataset.action = state.manual ? "resume_sync" : "pause_sync";
  button.textContent = t(state.manual ? "pause.resume" : "pause.pause");
  button.setAttribute("aria-pressed", String(Boolean(state.manual)));
  button.disabled = !snapshot.connected || snapshot.stale || !(snapshot.capabilities || []).includes("sync.pause");
  const banner = $("#sync-pause-status");
  banner.hidden = !paused;
  banner.textContent = paused ? t(state.draining ? "pause.draining" : state.manual && state.draft ? "pause.both" : state.manual ? "pause.manual" : "pause.draft") : "";
  $("#pulse-card").classList.toggle("is-paused", paused);
}

function renderConnection(snapshot) {
  const core = $("#pulse-core");
  const freshness = $("#projection-freshness");
  core.className = "pulse-core";
  freshness.className = "projection-freshness";
  let connectionLabel = t("fresh.offlineLabel");
  const projection = snapshot.projection || { state: "daemon_offline" };
  if (projection.state === "daemon_offline") {
    core.classList.add("is-offline");
    freshness.classList.add("is-unverified");
    freshness.textContent = t("fresh.offline");
  } else if (projection.state === "server_unverified" || projection.state === "server_unavailable") {
    core.classList.add("is-stale");
    freshness.classList.add("is-unverified");
    const age = ageInWords(projection.since);
    const rest = projection.additional_servers > 0 ? ` (+${projection.additional_servers})` : "";
    if (projection.state === "server_unverified") {
      freshness.textContent = age
        ? t("fresh.unverifiedAge", { name: projection.server_name, age, rest })
        : t("fresh.unverified", { name: projection.server_name, rest });
      connectionLabel = t("fresh.firstCheck");
    } else {
      freshness.textContent = age
        ? t("fresh.unavailableAge", { name: projection.server_name, age, rest })
        : t("fresh.unavailable", { name: projection.server_name, rest });
      connectionLabel = projection.reason ? `${projection.server_name}: ${projection.reason}` : t("server.health.unavailable");
    }
  } else if (projection.state === "refreshing") {
    core.classList.add("is-stale");
    freshness.classList.add("is-refreshing");
    freshness.textContent = t("fresh.refreshing");
    connectionLabel = t("fresh.refreshingLabel");
  } else {
    core.classList.add("is-online");
    freshness.classList.add("is-current");
    freshness.textContent = t("fresh.current");
    connectionLabel = t("fresh.currentLabel");
  }
  $("#offline").hidden = Boolean(snapshot.connected);
  $("#offline-copy").textContent = snapshot.last_refresh
    ? t("fresh.cached", { date: shortDateTime(snapshot.last_refresh) })
    : t("fresh.noCache");
  $("#pulse-card").dataset.connection = !snapshot.connected || projection.state === "daemon_offline"
    ? "offline"
    : projection.state === "current" ? "online" : "stale";
  $("#pulse-card").dataset.connectionLabel = connectionLabel;
}

function renderMetrics(snapshot) {
  const waiting = countWaitsForServer(snapshot);
  const repos = snapshot.repositories || [];
  const queue = queueSummary(snapshot, t, bytes);
  const conflicts = repos.reduce((sum, repo) => sum + Number(repo.conflicts || 0), 0);
  const reservations = snapshot.reservations || [];
  const reservationState = snapshot.reservation_status || { state: "daemon_offline", unavailable: [], offline: [], stale: [] };
  const reservationsOffline = reservationState.state === "daemon_offline";
  const reservationsPartial = reservationState.state === "partial";
  const publicShares = snapshot.public_shares || [];
  const publicSharesStale = snapshot.public_shares_stale || publicShares.some((share) => share.stale);
  const activePublicShares = publicShares.filter((share) => share.state === "active").length;
  const unreadAnnouncements = (snapshot.notices || []).filter((notice) => !notice.acked).length;
  const attention = conflicts + unreadAnnouncements + (snapshot.errors || []).filter(error => error.severity !== "INFO").length
    + (snapshot.lock_release_requests || []).filter(request => request.role === "holder" && request.state === "pending").length;

  $("#metric-servers").textContent = snapshot.servers?.length ?? 0;
  $("#metric-repos").textContent = repos.length;
  renderWaitingCount("#metric-pending", queue.value, queue.value === "…");
  $("#metric-servers-note").textContent = t("summary.activations");
  $("#metric-repos-note").textContent = t("summary.inView");
  $("#metric-attention-note").textContent = t("summary.notes");
  $("#metric-pending-note").textContent = queue.note;
  renderWaitingCount("#metric-reservations", reservationsOffline
    ? reservations.length
    : reservationsPartial ? "…" : reservations.length,
    waiting && reservationsPartial && !reservationsOffline);
  $("#metric-reservations-note").textContent = reservationsOffline
    ? t("summary.lastKnown")
    : reservationsPartial
    ? t(waiting ? "summary.loading" : "summary.dataUnavailable")
    : tn("count.locks", reservations.length);
  // Refreshing a known inventory is routine, not a loss of knowledge.
  const sharesLoading = snapshot.connected && !snapshot.public_shares_known && (snapshot.public_shares_loading
    || (snapshot.public_shares_loading === undefined && waiting));
  renderWaitingCount("#metric-public-shares", snapshot.public_shares_known ? activePublicShares : "…", sharesLoading);
  $("#metric-public-shares-note").textContent = sharesLoading
    ? t("summary.loading")
    : (reservationsOffline || publicSharesStale) && snapshot.public_shares_known
    ? t(snapshot.connected ? "summary.lastKnownUnverified" : "summary.lastKnown")
    : snapshot.public_shares_known
      ? tn("count.links", activePublicShares)
      : t("summary.listUnavailable");
  $("#metric-attention").textContent = attention;
  $("#pulse-value").textContent = repos.length;
  $("#pulse-label").textContent = tn("count.repos", repos.length);
  const connectionLabel = $("#pulse-card").dataset.connectionLabel || t("pulse.unknown");
  if (!snapshot.connected) {
    $("#pulse-card").title = t("pulse.unverified", { connection: connectionLabel });
  } else if (snapshot.stale) {
    $("#pulse-card").title = t("pulse.stale", { connection: connectionLabel });
  } else {
    $("#pulse-card").title = attention > 0
      ? t("pulse.attention", { connection: connectionLabel, count: attention })
      : t("pulse.current", { connection: connectionLabel });
  }
  $("#hero-copy").textContent = snapshot.connected
    ? t("hero.live")
    : snapshot.last_refresh
      ? t("hero.cached")
      : t("hero.noCache");
}

function countWaitsForServer(snapshot) {
  // Reuse the projection verdict; an unknown count alone is not a pending request.
  return snapshot.connected
    && ["server_unverified", "refreshing"].includes(snapshot.projection?.state)
    && !(snapshot.servers || []).some(server => ["server_unavailable", "daemon_offline"].includes(server.health));
}

function renderWaitingCount(selector, value, loading) {
  const node = $(selector);
  node.innerHTML = "";
  node.textContent = loading ? "…" : value;
  node.setAttribute("aria-busy", String(loading));
  node.setAttribute("aria-label", loading ? t("summary.loading") : String(value));
  node.title = loading ? t("summary.loading") : "";
}

function plural(value, one, few, many) {
  const number = Math.abs(Number(value || 0));
  if (number === 1) return one;
  const mod10 = number % 10;
  const mod100 = number % 100;
  return mod10 >= 2 && mod10 <= 4 && !(mod100 >= 12 && mod100 <= 14) ? few : many;
}

function retentionCountdown(value) {
  const deadline = Date.parse(value || "");
  if (!Number.isFinite(deadline)) return "termin nieznany";
  let seconds = Math.max(0, Math.floor((deadline - Date.now()) / 1000));
  if (seconds <= 0) return t("time.expired");
  const days = Math.floor(seconds / 86400); seconds %= 86400;
  const hours = Math.floor(seconds / 3600); seconds %= 3600;
  const minutes = Math.floor(seconds / 60); seconds %= 60;
  const clock = [hours, minutes, seconds].map((part) => String(part).padStart(2, "0")).join(":");
  return days ? t("time.daysClock", { days, clock }) : clock;
}

function updateRetentionCountdowns() {
  document.querySelectorAll("[data-retain-until]").forEach((node) => {
    node.textContent = retentionCountdown(node.dataset.retainUntil);
  });
}

const repoIcons = {
  anchor: '<svg viewBox="0 0 24 24" aria-hidden="true"><circle cx="12" cy="5" r="2"/><path d="M12 7v14M7 11h10M5 14a7 7 0 0 0 14 0"/></svg>',
  retry: '<svg viewBox="0 0 24 24" aria-hidden="true"><path d="M20 12a8 8 0 1 1-2.34-5.66"/><path d="M20 4v5h-5"/></svg>',
  info: '<svg viewBox="0 0 24 24" aria-hidden="true"><circle cx="12" cy="12" r="9"/><path d="M12 11v6M12 7v1"/></svg>',
  lock: '<svg viewBox="0 0 24 24" aria-hidden="true"><rect x="5" y="10" width="14" height="10" rx="2"/><path d="M8 10V7a4 4 0 0 1 8 0v3"/></svg>',
  unlock: '<svg viewBox="0 0 24 24" aria-hidden="true"><rect x="5" y="10" width="14" height="10" rx="2"/><path d="M9 10V7a4 4 0 0 1 7.5-2"/></svg>',
  publish: '<svg viewBox="0 0 24 24" aria-hidden="true"><path d="M3 11v2a2 2 0 0 0 2 2h2l4 4V5L7 9H5a2 2 0 0 0-2 2Z"/><path d="M15 8a5 5 0 0 1 0 8M18 5a9 9 0 0 1 0 14"/></svg>',
  recovery: '<svg viewBox="0 0 24 24" aria-hidden="true"><path d="M12 3v12M7 10l5 5 5-5M5 20h14"/></svg>',
  remove: '<svg viewBox="0 0 24 24" aria-hidden="true"><path d="M4 7h16M9 7V4h6v3M7 7l1 13h8l1-13M10 11v5M14 11v5"/></svg>',
  quarantine: '<svg viewBox="0 0 24 24" aria-hidden="true"><path d="M12 3 20 6v5c0 5-3.4 8.3-8 10-4.6-1.7-8-5-8-10V6l8-3Z"/><path d="M9 9l6 6M15 9l-6 6"/></svg>',
  pin: '<svg viewBox="0 0 24 24" aria-hidden="true"><path d="M9 3h6l-1 5 3 3v2H7v-2l3-3-1-5M12 13v8"/></svg>',
  browse: '<svg viewBox="0 0 24 24" aria-hidden="true"><path d="M4 5h6l2 2h8v4M4 5v14h7"/><circle cx="16.5" cy="16.5" r="3.5"/><path d="M19 19l2.5 2.5"/></svg>',
  settings: '<svg viewBox="0 0 24 24" aria-hidden="true"><circle cx="12" cy="12" r="3"/><path d="M19.4 15a1.7 1.7 0 0 0 .34 1.88l.06.06-2.83 2.83-.06-.06a1.7 1.7 0 0 0-1.88-.34 1.7 1.7 0 0 0-1.03 1.56V21h-4v-.08A1.7 1.7 0 0 0 8.97 19.4a1.7 1.7 0 0 0-1.88.34l-.06.06-2.83-2.83.06-.06A1.7 1.7 0 0 0 4.6 15a1.7 1.7 0 0 0-1.52-1H3v-4h.08A1.7 1.7 0 0 0 4.6 9a1.7 1.7 0 0 0-.34-1.88l-.06-.06 2.83-2.83.06.06A1.7 1.7 0 0 0 8.97 4.6 1.7 1.7 0 0 0 10 3.08V3h4v.08A1.7 1.7 0 0 0 15.03 4.6a1.7 1.7 0 0 0 1.88-.34l.06-.06 2.83 2.83-.06.06A1.7 1.7 0 0 0 19.4 9a1.7 1.7 0 0 0 1.52 1H21v4h-.08A1.7 1.7 0 0 0 19.4 15Z"/></svg>',
};

// A folder whose state the folder window explains says so in its row and
// opens that window: "wymaga uwagi" alone left the owner guessing what to
// click (2026-09-25). The window holds the explanation and the remedy.
function repoProblemLine(repo) {
	const runtime = anchorRuntimeMarkup(repo, t, escapeHTML, dateTime);
	if (runtime) return runtime;
  if (repo.problem !== "borrow_pending") return "";
  return `<small class="repo-problem"><span aria-hidden="true">⚠</span> ${escapeHTML(t("repo.problem.borrowPending"))} · <button class="repo-problem-link" type="button" data-action="settings">${escapeHTML(t("repo.problem.whatToDo"))}</button></small>`;
}

function repoAction(action, label, icon, extraClass = "") {
  return `<button class="repo-icon-action hint-button ${extraClass}" type="button" data-action="${escapeHTML(action)}" data-hint="${escapeHTML(label)}" aria-label="${escapeHTML(label)}">${icon}</button>`;
}

// Sentences are composed here, not carried across the contract. The daemon
// sends a stable token and a detail; the wording belongs to the interface, the
// same rule errcat keys follow.
//
// None of these mention letter case on purpose. A person told "these differ
// only in case" has been told about Windows; they need to be told about their
// own two documents and what to do next.
const unportableReasons = {
  case_collision: (detail) => t("name.caseCollision", { detail }),
  reserved_device: () => t("name.device"),
  reserved_rune: (detail) => t("name.rune", { detail }),
  control_rune: () => t("name.control"),
  separator: (detail) => t("name.separator", { detail }),
  trailing_dot_or_space: (detail) => t("name.trailing", { detail }),
  empty: () => t("name.empty"),
};

// The condition is a state of the folder, not a message: it stays until the
// cause is gone and there is nothing to acknowledge. Dismissing it would leave
// the object outside FileES for good, in silence — the failure this whole gate
// exists to remove.
function renderUnportable(repo) {
  const names = repo.unportable_names || [];
  if (!names.length) return "";
  const items = names
    .map((entry) => {
      const reason = (unportableReasons[entry.kind] || (() => t("name.unknown")))(entry.detail || "");
      return `<li><code>${escapeHTML(entry.path)}</code><span>${escapeHTML(reason)}</span><button class="unportable-rename" type="button" data-action="rename_unportable" data-path="${escapeHTML(entry.path)}">${escapeHTML(t("name.rename"))}</button></li>`;
    })
    .join("");
  return `<div class="repo-unportable"><strong>${escapeHTML(t("name.excluded", { count: names.length }))}</strong><ul>${items}</ul></div>`;
}

// Cached presentation is scoped to the realm as well as the local server profile.
const drawerStates = new Map();
const drawerDrafts = new Map();
function drawerKey(server) { return JSON.stringify([server.id,server.gui_scope]); }
function drawerState(server) {
  const key = drawerKey(server);
  if (!drawerStates.has(key)) {
    const entry = {state:{scope:server.gui_scope,version:"",data:""}, ready:false, busy:false, fetching:false, generation:0, next:0};
    try {
      const saved = JSON.parse(localStorage.getItem("filees.drawers.v1:"+key) || "null");
      if (saved?.scope === server.gui_scope) { parseDrawers(saved.data); entry.state=saved; }
    } catch { /* unreadable cache must not become a new write */ }
    drawerStates.set(key,entry);
  }
  return drawerStates.get(key);
}
function drawerServer(id) { return currentSnapshot?.servers?.find(server=>server.id===id); }
function drawerEnabled(server) { return Boolean(server?.gui_scope && currentSnapshot?.connected && currentSnapshot?.capabilities?.includes("realm.gui_blob.v1")); }
function rememberDrawers(server,entry,state) {
  if (state.scope !== server.gui_scope) throw Error("drawers.changed");
  parseDrawers(state.data);
  entry.state=state; entry.ready=true;
  try { localStorage.setItem("filees.drawers.v1:"+drawerKey(server),JSON.stringify(state)); } catch { /* server is authoritative */ }
}
function refreshDrawers(server) {
  if (!drawerEnabled(server)) return;
  const entry=drawerState(server);
  if (entry.busy || entry.fetching || entry.next>Date.now()) return;
  const generation=entry.generation;
  entry.fetching=true; entry.next=Date.now()+30000;
  GUIService.GetGUIBlob(server.id).then(state=>{
    if (drawerServer(server.id)?.gui_scope !== server.gui_scope || entry.generation !== generation) return;
    rememberDrawers(server,entry,state);
  }).catch(()=>{ if (entry.generation === generation) entry.ready=false; }).finally(()=>{
    entry.fetching=false;
    if (currentSnapshot) { renderRepositories(currentSnapshot); scheduleWindowFit(); }
  });
}
function drawerPicker(repo) {
  if (repo.server_deleted || ["upload_shelf","upload_trash"].includes(repo.purpose)) return "";
  const server=drawerServer(repo.server_id); if (!server?.gui_scope) return "";
  const entry=drawerState(server), layout=parseDrawers(entry.state.data);
  if (!layout.drawers.length) return "";
  const selected=Object.hasOwn(layout.repos,repo.id) ? layout.repos[repo.id] : "";
  return `<select class="drawer-picker" data-drawer-repo="${escapeHTML(repo.id)}" aria-label="${escapeHTML(t("drawers.move"))}" title="${escapeHTML(t("drawers.move"))}" ${!drawerEnabled(server)||!entry.ready||entry.busy?"disabled":""}>
    <option value="">${escapeHTML(t("drawers.none"))}</option>${layout.drawers.map(d=>`<option value="${escapeHTML(d.id)}" ${selected===d.id?"selected":""}>${escapeHTML(d.name)}</option>`).join("")}</select>`;
}
function drawerToolbar(server) {
  if (!server.gui_scope || !currentSnapshot?.capabilities?.includes("realm.gui_blob.v1")) return "";
  const entry=drawerState(server), key=JSON.stringify([server.id,server.gui_scope,"drawer-tools"]);
  return `<details class="drawer-organizer" data-idle-key="${escapeHTML(key)}" ${expandedIdleGroups.has(key)?"open":""}><summary>${escapeHTML(t("drawers.organize"))}</summary>
    <form data-drawer-create><label>${escapeHTML(t("drawers.name"))}<input name="drawer-name" maxlength="80" required value="${escapeHTML(drawerDrafts.get(drawerKey(server))||"")}" autocomplete="off"></label>
    <button type="submit" ${!drawerEnabled(server)||!entry.ready||entry.busy?"disabled":""}>${escapeHTML(t("drawers.create"))}</button>
    ${!entry.ready?`<span role="status">${escapeHTML(t(entry.fetching?"drawers.loading":"drawers.unavailable"))}</span>`:""}</form></details>`;
}
function renderDrawers(server,repos) {
  if (!server.gui_scope) return null;
  const entry=drawerState(server), layout=parseDrawers(entry.state.data);
  if (!layout.drawers.length) return null;
  const {groups,loose}=groupDrawers(repos,layout);
  return groups.map(drawer=>{
    const key=JSON.stringify([server.id,server.gui_scope,"drawer",drawer.id]);
    // Stable presentation colour, independent of order, alias and server health.
    const hue = [...drawer.id].reduce((hash,char)=>(hash*31+char.codePointAt(0))%360,0);
    return `<details class="repo-drawer" data-drawer-id="${escapeHTML(drawer.id)}" data-idle-key="${escapeHTML(key)}" style="--drawer-accent:hsl(${hue} 48% 58%)" ${expandedIdleGroups.has(key)?"open":""}><summary class="drawer-heading"><span class="drawer-chevron" aria-hidden="true">›</span><h4>${escapeHTML(drawer.name)} <small>(${drawer.repos.length})</small></h4></summary>
      <div class="drawer-body"><div class="drawer-controls"><button type="button" data-drawer-delete="${escapeHTML(drawer.id)}" title="${escapeHTML(t("drawers.deleteHint"))}" ${!drawerEnabled(server)||!entry.ready||entry.busy?"disabled":""}>${escapeHTML(t("drawers.delete"))}</button></div>
      ${drawer.repos.length?renderRepoGroup("",drawer.repos,"drawer-content",false,key):`<p class="drawer-empty">${escapeHTML(t("drawers.empty"))}</p>`}</div></details>`;
  }).join("")+renderRepoGroup("",loose,"drawer-loose",false,JSON.stringify([server.id,server.gui_scope,"loose"]));
}
async function modifyDrawers(serverID,action) {
  const server=drawerServer(serverID); if (!drawerEnabled(server)) return;
  const entry=drawerState(server);
  if (!entry.ready || entry.busy) return;
  entry.generation++;
  entry.busy=true;
  renderRepositories(currentSnapshot);
  try {
    const state=await commitDrawerChange(entry.state,action,(version,data)=>GUIService.SetGUIBlob(serverID,version,data));
    if (drawerServer(serverID)?.gui_scope !== server.gui_scope) return;
    rememberDrawers(server,entry,state);
    if (action.type==="create") drawerDrafts.delete(drawerKey(server));
  } catch(error) {
    entry.next=0;
    showToast({title:t("drawers.organize"),message:t(["drawers.invalid","drawers.changed"].includes(error?.message)?error.message:"drawers.failed")});
  } finally {
    entry.busy=false;
    renderRepositories(currentSnapshot); scheduleWindowFit();
  }
}

function renderRepo(repo) {
  const state = repo.display_state || "unknown";
  const deleted = Boolean(repo.server_deleted);
  const localProvisioning = Boolean(repo.local_provisioning);
  const localPresent = repo.local_copy_presence === "present";
  const localCheck = repo.local_copy_presence === "checking";
  const localUnavailable = repo.local_copy_presence === "unavailable";
  const checkingCopy = localPresent && (!repo.attached || ["initializing", "baselining"].includes(state));
  const pending = deleted
    ? (repo.local_copy_preserved ? (repo.local_cleanup_pending ? t("queue.deletedCleanup") : repo.local_copy_status === "clean" ? t("queue.deletedClean") : repo.local_copy_status === "changed" ? t("queue.deletedChanged") : t("queue.deletedCheck")) : repo.recovery_pending && repo.local_cleanup_pending ? t("queue.archiveCleanup") : repo.recovery_pending ? t("queue.archive") : repo.local_cleanup_pending ? t("queue.cleanup") : t("queue.detached"))
    : (repo.conversion ? reconcileProgressLine(repo, t) : "") || (localProvisioning
      ? (state === "attention" ? t("queue.importAttention") : state === "offline" ? t("queue.importOffline") : importProgressLine(repo, t, bytes) || t("queue.importRunning"))
    : ((repo.change_storm ? t("queue.changeStorm") : "") || reconcileProgressLine(repo, t) || queuedChangesLine(repo, t, bytes) || (
      localUnavailable ? t("copy.localUnavailable")
      : localCheck ? t("copy.checking")
      : localPresent && (state === "offline" || repo.local_copy_waiting_connection) ? t("copy.waitingConnection")
      : checkingCopy ? t("copy.refreshing") : queuePreparing(repo) ? t("queue.loading") : t("queue.empty"))));
  const virtualCopy = repo.local_copy_kind === "virtual";
  const source = virtualCopy && repo.local_path ? repo.local_path
    : ["working_copy", "sparse"].includes(repo.local_copy_kind) && repo.local_path
    ? `${repo.local_path} · ${t(`copy.kind.${repo.local_copy_kind}`)}`
    : repo.sparse
    ? `${repo.local_path || t("repo.folder")} · ${t("repo.sparse")}`
    : repo.local_path || t(repo.attached ? "repo.folder" : "repo.remote");
  const actions = [
    repo.can_pause ? repoAction(repo.sync_pause?.paused ? "resume_repository" : "pause_repository", t(repo.sync_pause?.paused ? "pause.resume" : "pause.pause"), repo.sync_pause?.paused ? '<svg viewBox="0 0 24 24"><path d="m8 5 11 7-11 7Z"/></svg>' : '<svg viewBox="0 0 24 24"><path d="M8 5v14M16 5v14"/></svg>', "pause") : "",
    repo.can_browse_shelf ? repoAction("browse_shelf", t("action.browseShelf"), repoIcons.browse, "browse") : "",
    repo.can_browse_head ? repoAction("browse_head", t("repo.browseHead"), repoIcons.browse, "browse") : "",
    deleted && repo.local_copy_preserved ? `<button class="repo-icon-action hint-button" type="button" data-copy-info data-hint="${escapeHTML(t("copy.info"))}" aria-label="${escapeHTML(t("copy.info"))}" aria-haspopup="dialog" aria-controls="deleted-copy-dialog">` + repoIcons.info + `</button>` : "",
    repo.can_attach ? repoAction("attach_repository", t("repo.attach"), repoIcons.pin, "attach") : "",
    // A folder in Explorer with placeholders of the whole tree (Windows builds
    // with the Cloud Files API; owner, 2026-09-28).
    repo.can_create_anchor ? repoAction("create_anchor", t("repo.createAnchor"), repoIcons.anchor, "attach") : "",
    repo.recovery_available ? repoAction("download_recovery", t("repo.recovery"), repoIcons.recovery, "recovery") : "",
    repo.can_dismiss_recovery ? repoAction("dismiss_recovery", t("repo.dismissRecovery"), repoIcons.remove, "recovery-dismiss") : "",
    // A deletion stopped on an error: the folder window that offers this is
    // not reachable for a deleted row, which had no action at all (A12).
    deleted && repo.can_retry_lifecycle ? repoAction("retry_lifecycle", t("repoAction.retry_lifecycle.label"), repoIcons.retry, "mutate") : "",
    repo.can_review_quarantine ? repoAction("review_quarantine", t("repo.quarantine"), repoIcons.quarantine, "quarantine") : "",
    repo.can_lock ? repoAction("lock", t("repo.lock"), repoIcons.lock, "mutate") : "",
    repo.can_unlock ? repoAction("unlock", t("repo.unlock"), repoIcons.unlock, "mutate") : "",
    repo.can_publish ? repoAction("publish", t("repo.publish"), repoIcons.publish, "publish") : "",
  ].join("");
  const stateLabel = localizedStates.has(state) ? t(`state.${state}`) : state;
  const disconnected = !localPresent && (repo.connectivity !== "online" || ["offline", "unattached", "disabled", "revoked", "unknown"].includes(state));
  const stateOverlay = disconnected
    ? '<span class="repo-state-overlay" aria-hidden="true"><svg viewBox="0 0 16 16"><path d="M3 3l10 10M5.2 10.8 3.8 12.2a2 2 0 0 1-2.8-2.8l2.1-2.1M10.8 5.2l1.4-1.4A2 2 0 0 1 15 6.6l-2.1 2.1"/></svg></span>'
    : state === "attention"
      ? '<span class="repo-state-overlay is-attention" aria-hidden="true">!</span>'
      : !repo.local_copy_waiting_connection && (state === "busy" || state === "initializing" || state === "baselining" || localProvisioning || localCheck || checkingCopy)
        ? '<span class="repo-state-overlay is-busy" aria-hidden="true"></span>'
        : "";
  const cloud = virtualCopy ? '<span class="repo-cloud-overlay" aria-hidden="true"><svg viewBox="0 0 24 24"><path d="M6 18h12a4 4 0 0 0 .4-8 6.5 6.5 0 0 0-12.6-1A4.5 4.5 0 0 0 6 18Z"/></svg></span>' : "";
  const iconContents = `<span class="repo-icon" aria-hidden="true">${cloud}${stateOverlay}</span>`;
  const iconLabel = [virtualCopy ? t("copy.kind.virtual") : "", t("repo.open", { state: stateLabel })].filter(Boolean).join(" · ");
  const disabledLabel = [virtualCopy ? t("copy.kind.virtual") : "", stateLabel].filter(Boolean).join(" · ");
  const open = repo.can_open
    ? `<button class="repo-open hint-button ${localPresent ? "is-local" : ""} ${virtualCopy ? "is-virtual" : ""} state-${escapeHTML(state)}" type="button" data-action="open_folder" data-hint="${escapeHTML(iconLabel)}" aria-label="${escapeHTML(iconLabel)}">${iconContents}</button>`
    : `<span class="repo-open is-disabled ${virtualCopy ? "is-virtual" : ""} state-${escapeHTML(state)}" role="img" title="${escapeHTML(disabledLabel)}" aria-label="${escapeHTML(disabledLabel)}">${iconContents}</span>`;
  const settings = deleted ? "" : repoAction("settings", t("repo.settings"), repoIcons.settings, "repo-settings");
  const size = repo.attached && repo.working_copy_size_known && Number.isFinite(Number(repo.working_copy_bytes ?? 0))
    ? bytes(repo.working_copy_bytes ?? 0)
    : "—";
  const recoveryRequired = Boolean(repo.commit_recovery_required);
  // Entries of a virtual folder Windows cannot read; the repair asks for
  // administrator rights (implementation notes (not distributed)).
  const anchorDamage = Number(repo.anchor_damage_entries) > 0 ? Number(repo.anchor_damage_entries) : 0;
  return `<article class="repo-row ${repo.intent_resolution_required || recoveryRequired || anchorDamage ? "requires-decision" : ""}" data-repo-id="${escapeHTML(repo.id)}">
    <div class="repo-title">
      ${open}
      <div class="repo-name"><strong title="${escapeHTML(repo.own_name ? `${repo.display_name} (${t("rename.ownName", {name: repo.own_name})})` : repo.display_name)}">${escapeHTML(repo.display_name || repo.id)}</strong><small title="${escapeHTML(source)}">${escapeHTML(source)}</small>${repo.sync_pause?.paused ? `<small role="status">${escapeHTML(t(repo.sync_pause.draining ? "pause.draining" : "pause.manual"))}</small>` : ""}${repoProblemLine(repo)}${repoSection(repo,readRepoView())==="archived" && repo.last_commit_at ? `<small class="repo-last-commit">${escapeHTML(t("drawers.lastCommit",{date:dateTime(repo.last_commit_at)}))}</small>`:""}${drawerPicker(repo)}</div>
    </div>
    <div class="repo-meta repo-queue"><small>${escapeHTML(t(deleted ? "repo.localState" : "repo.queue"))}</small><span title="${escapeHTML(deleted ? repo.cleanup_error : repo.conversion ? pending : "")}">${escapeHTML(pending)}</span></div>
    <div class="repo-tools">${settings}${actions}</div>
    <div class="repo-meta repo-size"><small>${escapeHTML(t("repo.size"))}</small><span>${escapeHTML(size)}</span></div>
    ${renderUnportable(repo)}
    ${canReviewConflicts(currentSnapshot, repo) ? conflictReviewAction(repo) : ""}
    ${retainedRecovery(repo, t, escapeHTML, repo.access === "rw" && (currentSnapshot.capabilities || []).includes("repo.recovery_preserve"))}
    ${repo.intent_resolution_required ? `<div class="intent-folder-warning"><strong>${escapeHTML(t("intent.required"))}</strong><button type="button" data-action="resolve_intents">${escapeHTML(t("intent.resolve"))}</button></div>` : ""}
    ${recoveryRequired ? `<div class="intent-folder-warning"><div><strong>${escapeHTML(t("commitRecovery.required"))}</strong><p>${escapeHTML(t("commitRecovery.help"))}</p></div><button type="button" data-action="resolve_commit_recovery">${escapeHTML(t("commitRecovery.resolve"))}</button></div>` : ""}
    ${anchorDamage ? `<div class="intent-folder-warning"><div><strong>${escapeHTML(t("anchorDamage.title", {count: anchorDamage}))}</strong><p>${escapeHTML(t("anchorDamage.help"))}</p></div><button type="button" data-action="repair_anchor">${escapeHTML(t("anchorDamage.repair"))}</button></div>` : ""}
  </article>`;
}

const expandedIdleGroups = new Set();
function renderRepoGroup(label, repos, className = "", nested = false, scope = "") {
  if (!repos.length) return "";
  repos = [...repos].sort(repoOrder);
  if (!nested && ["owned", "guest", "unclassified", "drawer-content", "drawer-loose"].includes(className)) {
    const prefs = readRepoView();
    const groups = {active:[],inactive:[],archived:[]};
    for (const repo of repos) {
      const needsAttention = (currentSnapshot?.notices || []).some(n => n.repo_id === repo.id && !n.acked);
      groups[needsAttention ? "active" : repoSection(repo,prefs)].push(repo);
    }
    const fold = (kind, title) => {
      const items = groups[kind]; if (!items.length) return "";
      const key = JSON.stringify([repos[0].server_id,className,scope,kind]);
      return `<details class="idle-group" data-idle-key="${escapeHTML(key)}" ${expandedIdleGroups.has(key)?"open":""}><summary>${escapeHTML(title)} (${items.length})</summary>${renderRepoGroup(label,items,className,true,scope)}</details>`;
    };
    return renderRepoGroup(label,groups.active,className,true,scope)
      + fold("inactive",t("folders.inactiveAfter", { days: prefs.inactive }))
      + fold("archived",t("folders.archived"));
  }
  return `<section class="realm-group ${escapeHTML(className)}">
    ${label ? `<div class="realm-divider"><span>${escapeHTML(label)}</span><b>${repos.length}</b></div>` : ""}
    <div class="repo-list">${repos.map(repo => {
      const shelves = shelvesFor(repo, currentSnapshot?.repositories || []);
      const shelfKey = JSON.stringify([repo.server_id, repo.id, "shelves"]);
      return renderRepo(repo) + (shelves.length ? `<details class="parent-shelves idle-group" data-idle-key="${escapeHTML(shelfKey)}" ${expandedIdleGroups.has(shelfKey) ? "open" : ""}><summary>${escapeHTML(t("repo.groupShelves"))} (${shelves.length})</summary>${renderRepoGroup(t("repo.groupShelves"), shelves, "upload-shelf", true)}</details>` : "");
    }).join("")}</div>
  </section>`;
}

function serverHealthPresentation(value) {
  switch (value) {
    case "current": return { className: "health-current", label: t("server.health.current") };
    case "refreshing": return { className: "health-refreshing", label: t("server.health.refreshing") };
    case "server_unavailable": return { className: "health-unavailable", label: t("server.health.unavailable") };
    case "daemon_offline": return { className: "health-unavailable", label: t("server.health.offline") };
    default: return { className: "health-unverified", label: t("server.health.unverified") };
  }
}

let virtualFoldersBusy = false;
async function toggleVirtualFolders(serverID) {
	const snapshot = currentSnapshot;
	const state = snapshot?.servers?.find(server => server.id === serverID)?.virtual_folders;
	if (virtualFoldersBusy || !state) return;
  virtualFoldersBusy = true;
  renderRepositories(currentSnapshot);
  try {
    // A paced clock may be newer than the clicked view. Never rebase an
    // intent across changed permissions, an epoch change, or a failed render.
    const clock = await GUIService.PullDashboardClock(snapshot.revision);
    if (clock) receiveSnapshot(clock);
    const revision = clock?.revision ?? snapshot.revision;
    if (currentSnapshot?.revision !== revision) throw new Error("dashboard changed");
    const result = await SettingsService.DashboardVirtualFolders(serverID, !state.enabled, revision);
    if (!result.accepted) showToast({ title: t("virtualFolders.label"), message: t(result.code || "virtualFolders.notConfirmed"), level: "critical" });
  } catch {
    showToast({ title: t("virtualFolders.label"), message: t("virtualFolders.notConfirmed"), level: "critical" });
  } finally {
    // The daemon's next snapshot owns the icon. No optimistic state or retry.
    virtualFoldersBusy = false;
    renderRepositories(currentSnapshot);
    GUIService.Refresh().catch(() => {});
  }
}

// After a demo realm expires the client has no server left, and the panel used
// to say only that there were no folders - a dead end (owner's acceptance,
// Windows Sandbox, 2026-09-24). It now says what happened, where the files
// are, and the two ways on: an invitation, or learning what a server is.
function demoEnded(snapshot) {
  return (snapshot.detachments || []).some((item) => item.cause === "demo_expired");
}

function demoEndedHTML() {
  return `<div class="empty-state demo-ended">
    <span>◌</span>
    <h3>${escapeHTML(t("demoEnded.title"))}</h3>
    <p>${escapeHTML(t("demoEnded.files"))}</p>
    <p>${escapeHTML(t("demoEnded.next"))}</p>
    <div class="demo-ended-actions" data-global-action="activation">
      <button class="primary-button" type="button" data-action="activate">${escapeHTML(t("demoEnded.activate"))}</button>
      <button class="text-button" type="button" data-external-url="${FILEES_SITE}">${escapeHTML(t("demoEnded.learn"))}</button>
    </div>
  </div>`;
}

// Fixed product addresses; snapshots cannot choose an external destination.
const FILEES_SITE = "https://filees.space/";
const FILEES_STORE = "https://apps.microsoft.com/detail/9P0J1BRL5K77";

function renderRepositories(snapshot) {
  const root = $("#repositories");
  const allRepos = snapshot.repositories || [];
  const servers = [...(snapshot.servers || [])];
  const searching = Boolean(searchText(repositoryQuery));
  const repos = filterRepositories(allRepos, servers, repositoryQuery);
  $("#repository-search-count").textContent = searching ? t("repoSearch.count", {count: repos.length, total: allRepos.length}) : "";
  $("#repository-search-clear").disabled = repositoryQuery.length === 0;
  if (searching && !repos.length) {
    return replaceHTMLIfChanged(root, `<div class="empty-state"><p>${escapeHTML(t("repoSearch.empty"))}</p></div>`);
  }
  if (!servers.length && !repos.length) {
    return replaceHTMLIfChanged(root, demoEnded(snapshot) ? demoEndedHTML() : `<div class="empty-state"><span>◌</span><p>${escapeHTML(t("repo.empty"))}</p></div>`);
  }
  const known = new Set(servers.map((server) => server.id));
  repos.forEach((repo) => {
    if (!known.has(repo.server_id)) {
      servers.push({ id: repo.server_id, display_name: repo.server_id, address: "" });
      known.add(repo.server_id);
    }
  });
  servers.forEach((server) => {
    if (seenServers.has(server.id)) return;
    seenServers.add(server.id);
    expandedServers.add(server.id);
  });
  const html = servers.filter(server => !searching || repos.some(repo => repo.server_id === server.id)).map((server) => {
    refreshDrawers(server);
    const serverRepos = repos.filter((repo) => repo.server_id === server.id);
    const isShelf = (repo) => repo.purpose === "upload_shelf";
    const isTrash = (repo) => repo.purpose === "upload_trash";
    const deleted = serverRepos.filter((repo) => repo.server_deleted);
    const live = serverRepos.filter((repo) => !repo.server_deleted);
    const shelves = unparentedShelves(live);
    const trash = live.filter(isTrash);
    const rest = live.filter((repo) => !isShelf(repo) && !isTrash(repo));
    // Initial repository creation owns a local source folder before it can
    // truthfully claim an attached SVN working copy. Keep that row in its
    // local realm group while the daemon performs the first commit.
    const attached = rest.filter((repo) => repo.attached || repo.local_provisioning);
    const remote = rest.filter((repo) => !repo.attached && !repo.local_provisioning);
    const owned = attached.filter((repo) => repo.ownership === "owned");
    const guest = attached.filter((repo) => repo.ownership === "guest");
    const unclassified = attached.filter((repo) => !["owned", "guest"].includes(repo.ownership));
    // Search reveals matches in closed drawers and inactive/archive groups.
    // It never writes the user's expansion preferences or changes authority.
    const organized = searching
      ? `<section class="realm-group search-results"><div class="repo-list">${[...serverRepos].sort(repoOrder).map(renderRepo).join("")}</div></section>`
      : renderDrawers(server,rest);
    const demo = demoPresentation(server);
    const context = demo?.ended ? demo.title : (server.realm_alias || server.address || server.id);
    const expanded = searching || expandedServers.has(server.id);
    const health = demo?.ended ? { className: "health-unavailable", label: demo.text } : serverHealthPresentation(server.health);
    const attention = serverRepos.some((repo) => repo.display_state === "attention" || Number(repo.conflicts || 0) > 0)
      || (snapshot.errors || []).some((error) => serverRepos.some((repo) => repo.id === error.repo_id))
      || (snapshot.notices || []).some((notice) => !notice.acked && (notice.server_id === server.id || serverRepos.some((repo) => repo.id === notice.repo_id)));
    const accent = /^#[0-9a-f]{6}$/i.test(server.accent_color || "") ? server.accent_color : "#FF6A00";
    return `<article class="server-panel ${attention ? "has-attention" : ""}" data-server-id="${escapeHTML(server.id)}" data-gui-scope="${escapeHTML(server.gui_scope || "")}" style="--realm-accent:${escapeHTML(accent)}">
      <header class="server-header" data-toggle-server="${escapeHTML(server.id)}" tabindex="0" role="button" aria-expanded="${expanded}" aria-controls="server-folders-${escapeHTML(server.id)}">
        <div class="server-identity"><span class="server-mark ${health.className}" role="img" aria-label="${escapeHTML(health.label)}" title="${escapeHTML(health.label)}"></span><div>
          <div class="server-title-line">
            <h3>${escapeHTML(server.display_name || server.id)}</h3>
            ${storageCapacityMarkup(server.storage_capacity, {t, bytes, escapeHTML})}
            ${localAllocationMarkup(server.local_allocation, {t, bytes, escapeHTML})}
            ${demo ? `<span class="demo-badge ${demo.ended ? "is-ended" : ""}" title="${escapeHTML(demo.title)}">${escapeHTML(demo.text)}</span>` : ""}
            ${server.virtual_folders ? `<button class="server-settings virtual-folders-control ${server.virtual_folders.enabled ? "is-enabled" : ""}" type="button" data-virtual-folders ${virtualFoldersBusy ? "disabled" : ""} aria-pressed="${server.virtual_folders.enabled}" title="${escapeHTML(t("virtualFolders.help"))}" aria-label="${escapeHTML(t("virtualFolders.label"))}">
              <svg viewBox="0 0 24 24" aria-hidden="true"><path d="M6 18h12a4 4 0 0 0 .4-8 6.5 6.5 0 0 0-12.6-1A4.5 4.5 0 0 0 6 18Z"></path>${server.virtual_folders.enabled ? "" : '<path d="M3 3l18 18"></path>'}</svg>
            </button>` : ""}
            <button class="server-settings" type="button" data-action="settings" title="${escapeHTML(t("server.settings"))}" aria-label="${escapeHTML(t("server.settingsName", { name: server.display_name || server.id }))}">
              <svg viewBox="0 0 24 24" aria-hidden="true"><circle cx="12" cy="12" r="3"></circle><path d="M19.4 15a1.7 1.7 0 0 0 .34 1.88l.06.06-2.83 2.83-.06-.06a1.7 1.7 0 0 0-1.88-.34 1.7 1.7 0 0 0-1.03 1.56V21h-4v-.08A1.7 1.7 0 0 0 8.97 19.4a1.7 1.7 0 0 0-1.88.34l-.06.06-2.83-2.83.06-.06A1.7 1.7 0 0 0 4.6 15a1.7 1.7 0 0 0-1.52-1H3v-4h.08A1.7 1.7 0 0 0 4.6 9a1.7 1.7 0 0 0-.34-1.88l-.06-.06 2.83-2.83.06.06A1.7 1.7 0 0 0 8.97 4.6 1.7 1.7 0 0 0 10 3.08V3h4v.08A1.7 1.7 0 0 0 15.03 4.6a1.7 1.7 0 0 0 1.88-.34l.06-.06 2.83 2.83-.06.06A1.7 1.7 0 0 0 19.4 9a1.7 1.7 0 0 0 1.52 1H21v4h-.08A1.7 1.7 0 0 0 19.4 15Z"></path></svg>
            </button>
          </div>
          <p title="${escapeHTML(context)}">${escapeHTML(context)}</p>
        </div></div>
        <div class="server-summary"><span class="server-total">${escapeHTML(tn("count.folders", serverRepos.length))}</span><span class="server-chevron" aria-hidden="true">⌄</span></div>
      </header>
      <div id="server-folders-${escapeHTML(server.id)}" class="server-folders" ${expanded ? "" : "hidden"}>
        ${searching ? "" : drawerToolbar(server)}
        ${serverRepos.length || organized ? `<div class="repo-columns" aria-hidden="true"><span>${escapeHTML(t("repo.columnFolder"))}</span><span class="column-queue">${escapeHTML(t("repo.queue"))}</span><span>${escapeHTML(t("repo.actions"))}</span><span>${escapeHTML(t("repo.size"))}</span></div>
          ${organized ?? (renderRepoGroup(t("repo.groupOwned"), owned, "owned") + renderRepoGroup(t("repo.groupGuest"), guest, "guest"))}
          ${searching ? "" : renderRepoGroup(t("repo.groupShelves"), shelves, "upload-shelf")}
          ${searching ? "" : renderRepoGroup(t("repo.groupQuarantine"), trash, "upload-trash")}
          ${organized === null ? renderRepoGroup(t("repo.groupOther"), unclassified, "unclassified") : ""}
          ${searching ? "" : renderRepoGroup(t("repo.groupDeleted"), deleted, "deleted")}
          ${organized === null ? renderRepoGroup(t("repo.groupRemote"), remote, "remote") : ""}` : `<p class="server-empty">${escapeHTML(t("server.empty"))}</p>`}
      </div>
    </article>`;
  }).join("");
  return replaceHTMLIfChanged(root, html);
}

function renderActions(snapshot) {
  const root = $("#action-status");
  const actions = snapshot.pending_actions || [];
  root.hidden = actions.length === 0;
  const html = actions.map((action) => {
    const repo = (snapshot.repositories || []).find((item) => item.id === action.repo_id);
    const scope = repo?.display_name || action.repo_id || "FileES";
    const detail = !snapshot.connected
      ? t("progress.connection")
      : action.phase === "awaiting_projection"
      ? t("progress.projection")
      : t("progress.running");
    return `<article class="action-badge">
      <span class="action-spinner" aria-hidden="true"></span>
      <div><strong>${escapeHTML(action.label || t("progress.action"))}</strong><small>${escapeHTML(scope)} · ${escapeHTML(detail)}</small></div>
    </article>`;
  }).join("");
  replaceHTMLIfChanged(root, html);
}

function renderReservations(snapshot) {
  const card = $("#reservations-card");
  const root = $("#reservations");
  const reservations = snapshot.reservations || [];
	const holderRequests = (snapshot.lock_release_requests || []).filter((request) => request.role === "holder" && request.state === "pending");
  const reservationState = snapshot.reservation_status || { state: "daemon_offline", unavailable: [], offline: [], stale: [] };
  const reservationsOffline = reservationState.state === "daemon_offline";
  const reservationsPartial = reservationState.state === "partial";
	card.hidden = reservations.length === 0 && holderRequests.length === 0 && !reservationsPartial && !reservationsOffline && reservationState.offline.length === 0 && reservationState.stale.length === 0;
  renderWaitingCount("#reservations-count", reservationsPartial ? "…" : reservations.length,
    countWaitsForServer(snapshot) && reservationsPartial && !reservationsOffline);
	const availabilityHTML = reservationsPartial
		? `<p class="muted">${escapeHTML(t("locks.partial", { servers: reservationState.unavailable.map((server) => server.display_name || server.id || t("locks.server")).join(", ") }))}</p>`
		: reservationsOffline && (reservations.length || holderRequests.length)
		? `<p class="muted">${escapeHTML(t("locks.cached"))}</p>`
		: reservationsOffline
		? `<p class="muted">${escapeHTML(t("locks.unverified"))}</p>`
		: reservationState.offline.length
		? `<p class="muted">${escapeHTML(t("locks.offline", { servers: reservationState.offline.map((server) => server.display_name || server.id || t("locks.server")).join(", ") }))}</p>`
		: reservationState.stale.length
		? `<p class="muted">${escapeHTML(t("locks.stale", { servers: reservationState.stale.map((server) => server.display_name || server.id || t("locks.server")).join(", ") }))}</p>`
		: "";
	if (!reservations.length && !holderRequests.length) {
    replaceHTMLIfChanged(root, availabilityHTML);
    return;
  }
	const requestsHTML = holderRequests.map((request) => `<article class="reservation-row lock-release-request" data-lock-release-request-id="${escapeHTML(request.id)}">
		<div class="reservation-main">
			<strong title="${escapeHTML(request.path)}">${escapeHTML(t("locks.requestPath", { path: request.path || t("locks.file") }))}</strong>
			<p>${escapeHTML(request.counterparty_realm_alias || t("locks.otherPerson"))} · ${escapeHTML(request.repository || request.repo_id)}</p>
			<div class="lock-flags"><span class="lock-flag request">${escapeHTML(t("locks.releaseRequest"))}</span><span>${escapeHTML(shortDateTime(request.created_at))}</span></div>
		</div>
		<div class="reservation-request-actions">
			${request.can_dismiss ? '<button class="reservation-action secondary" data-action="dismiss_lock_release">OK</button>' : ""}
			${request.can_accept ? `<button class="reservation-action" data-action="accept_lock_release">${escapeHTML(t("locks.release"))}</button>` : ""}
		</div>
	</article>`).join("");
	const reservationsHTML = reservations.map((reservation) => {
    const flags = [
      reservation.active_passport ? `<span class="lock-flag passport">${escapeHTML(t("locks.passport"))}</span>` : "",
      reservation.local_changes ? `<span class="lock-flag risk">${escapeHTML(t("locks.localChanges"))}</span>` : "",
    ].join("");
		let action = `<span class="lock-owner">${escapeHTML(t("locks.otherOwner"))}</span>`;
		if (reservation.can_release) action = `<button class="reservation-action" data-action="release_reservation">${escapeHTML(t("locks.release"))}</button>`;
		else if (reservation.can_request_release) action = `<button class="reservation-action" data-action="request_lock_release">${escapeHTML(t("locks.requestRelease"))}</button>`;
		else if (reservation.lock_release_state === "pending") action = `<span class="lock-owner waiting">${escapeHTML(t("locks.requestSent"))}</span>`;
		else if (reservation.lock_release_state === "dismissed") action = `<span class="lock-owner">${escapeHTML(t("locks.kept"))}</span>`;
		else if (reservation.lock_release_state === "accepted") action = `<span class="lock-owner waiting">${escapeHTML(t("locks.releasing"))}</span>`;
    return `<article class="reservation-row" data-reservation-id="${escapeHTML(reservation.id)}">
      <div class="reservation-main">
        <strong title="${escapeHTML(reservation.path)}">${escapeHTML(reservation.path || t("locks.file"))}</strong>
        <p>${escapeHTML(reservation.repository || reservation.repo_id)} · ${escapeHTML(reservation.owner_label || t("locks.unknownOwner"))}</p>
        <div class="lock-flags">${flags}<span>${escapeHTML(shortDateTime(reservation.created_at))}</span></div>
      </div>
      ${action}
    </article>`;
	}).join("");
	replaceHTMLIfChanged(root, availabilityHTML + requestsHTML + reservationsHTML);
}

function publicShareState(state) {
  if (state === "active") return t("share.active");
  if (state === "revoked") return t("share.revoked");
  if (state === "deleted") return t("share.deleted");
  return state || t("share.unknown");
}

function renderPublicShares(snapshot) {
  const card = $("#public-shares-card");
  const root = $("#public-shares");
  const shares = snapshot.public_shares || [];
  card.hidden = !snapshot.public_shares_known || shares.length === 0;
  if (card.hidden) {
    replaceHTMLIfChanged(root, "");
    return;
  }
  const active = shares.filter((share) => share.state === "active").length;
  $("#public-shares-count").textContent = active === shares.length ? active : `${active}/${shares.length}`;
  const servers = new Map((snapshot.servers || []).map((server) => [server.id, server.display_name || server.realm_alias || server.id]));
  const activeShares = new Map(shares.filter((share) => share.can_revoke).map((share) => [share.channel_id, share]));
  for (const channelID of selectedPublicShares) {
    const share = activeShares.get(channelID);
    if (!share || (selectedPublicShareServer && share.server_id !== selectedPublicShareServer)) selectedPublicShares.delete(channelID);
  }
  if (!selectedPublicShares.size) selectedPublicShareServer = "";
  const activeByServer = new Map();
  for (const share of activeShares.values()) {
    if (!activeByServer.has(share.server_id)) activeByServer.set(share.server_id, []);
    activeByServer.get(share.server_id).push(share.channel_id);
  }
  const bulk = selectedPublicShares.size
    ? `<div class="dashboard-share-bulk"><span>${escapeHTML(t("share.selected", { count: selectedPublicShares.size }))}</span><button type="button" data-share-bulk>${escapeHTML(t("share.bulk"))}</button></div>`
    : "";
  let previousServer = "";
  const rows = shares.map((share) => {
    const serverChannels = activeByServer.get(share.server_id) || [];
    const serverHeader = share.server_id !== previousServer
      ? `<div class="dashboard-share-group" data-server-id="${escapeHTML(share.server_id)}"><span>${escapeHTML(servers.get(share.server_id) || share.server_id || t("share.server"))}</span>${serverChannels.length ? `<button type="button" data-share-revoke-all data-channel-ids="${escapeHTML(serverChannels.join(","))}">${escapeHTML(t("share.all"))}</button>` : ""}</div>`
      : "";
    previousServer = share.server_id;
    const activeShare = share.state === "active";
    const scope = share.follow_head ? t("share.follow") : t("share.frozen");
    const audience = share.recipient_count
      ? t("share.recipients", { count: share.recipient_count })
      : t("share.open");
    const objects = t("share.files", { count: share.object_count });
    const freshness = share.stale ? `<small>${escapeHTML(t(snapshot.connected ? "summary.lastKnownUnverified" : "summary.lastKnown"))} · ${escapeHTML(shortDateTime(share.observed_at))}</small>` : "";
    const unavailableReason = t(share.stale ? "share.awaitingRefresh" : "ui.unavailable");
    const manage = share.can_open
      ? `<button class="dashboard-share-open" type="button" data-action="manage_public_shares" aria-label="${escapeHTML(t("share.openName", { name: share.address }))}">
          <span class="dashboard-share-dot ${activeShare ? "active" : ""}" aria-hidden="true"></span>
          <span class="dashboard-share-copy"><strong>${escapeHTML(share.address || t("share.default"))}</strong><small>${escapeHTML(share.repository)} · ${escapeHTML(objects)} · ${escapeHTML(scope)}</small><time>${escapeHTML(shortDateTime(share.updated_at))}</time></span>
        </button>`
      : `<div class="dashboard-share-open is-disabled" role="group" aria-disabled="true" tabindex="0" title="${escapeHTML(unavailableReason)}"><span class="dashboard-share-dot ${activeShare ? "active" : ""}" aria-hidden="true"></span><span class="dashboard-share-copy"><strong>${escapeHTML(share.address || t("share.default"))}</strong><small>${escapeHTML(share.repository)} · ${escapeHTML(objects)} · ${escapeHTML(scope)}</small><time>${escapeHTML(shortDateTime(share.updated_at))}</time><small>${escapeHTML(unavailableReason)}</small></span></div>`;
    const revoke = share.can_revoke ? `<button class="dashboard-share-revoke" type="button" data-action="revoke_public_share">${escapeHTML(t("share.revoke"))}</button>` : "";
    return `${serverHeader}<article class="dashboard-share-row ${activeShare ? "is-active" : "is-inactive"}" data-server-id="${escapeHTML(share.server_id)}" data-repo-id="${escapeHTML(share.repo_id)}" data-channel-id="${escapeHTML(share.channel_id)}">
      <label class="dashboard-share-select" title="${escapeHTML(t("share.select"))}">${share.can_revoke ? `<input type="checkbox" data-share-select ${selectedPublicShares.has(share.channel_id) ? "checked" : ""}><span aria-hidden="true"></span>` : ""}</label>${manage}<div class="dashboard-share-policy"><span>${escapeHTML(publicShareState(share.state))} · ${escapeHTML(audience)}</span><small>${escapeHTML(t("share.lifetime"))}</small>${freshness}</div>${revoke}
    </article>`;
  }).join("");
  replaceHTMLIfChanged(root, bulk + rows);
}

function pendingHolderLockRequests(snapshot) {
  return (snapshot?.lock_release_requests || []).filter(request => request.role === "holder" && request.state === "pending");
}

function canDecideLockRelease(snapshot, request, kind) {
  if (!snapshot?.connected || snapshot.stale || !request || lockReleaseInFlight.has(request.id)) return false;
  return kind === "accept_lock_release" ? !!request.can_accept
    : kind === "dismiss_lock_release" ? !!request.can_dismiss : false;
}

// The request projection remains the authority. Opening/closing this view and
// acceptance by the local action queue never resolve or acknowledge a request.
function renderLockReleaseRequests(snapshot) {
  const pending = pendingHolderLockRequests(snapshot);
  $("#lock-release-banner").hidden = pending.length === 0;
  $("#lock-release-banner-count").textContent = pending.length ? tn("locks.requestsCount", pending.length) : "";
  if (selectedLockReleaseID && !pending.some(request => request.id === selectedLockReleaseID)) {
    selectedLockReleaseID = pending[0]?.id || "";
    if (!selectedLockReleaseID) closeLockReleaseRequests();
  }
  // Both entry points share the same in-flight decision, without replacing a
  // focused button every time a snapshot arrives.
  document.querySelectorAll("[data-lock-release-request-id] [data-action]").forEach(button => {
    const id = button.closest("[data-lock-release-request-id]").dataset.lockReleaseRequestId;
    button.disabled = !canDecideLockRelease(snapshot, pending.find(request => request.id === id), button.dataset.action);
  });
  renderLockReleaseDialog(snapshot);
}

function closeLockReleaseRequests() {
  $("#lock-release-overlay").hidden = true;
  selectedLockReleaseID = "";
  const target = lockReleaseReturnFocus;
  lockReleaseReturnFocus = null;
  if (target?.isConnected) target.focus();
  else if (!$("#lock-release-banner").hidden) $("#open-lock-release").focus();
  else $("#client-version").focus();
}

function openLockReleaseRequests(focusOrigin = null) {
  const first = pendingHolderLockRequests(currentSnapshot)[0];
  if (!first) return;
  if (selectedAnnouncementID) closeAnnouncement();
  selectedLockReleaseID = first.id;
  lockReleaseReturnFocus = focusOrigin;
  renderLockReleaseRequests(currentSnapshot);
  $("#lock-release-overlay").hidden = false;
  $("#close-lock-release").focus();
}

function openNextLockReleaseRequest() {
  const pending = pendingHolderLockRequests(currentSnapshot);
  if (!pending.length) return;
  const index = pending.findIndex(request => request.id === selectedLockReleaseID);
  selectedLockReleaseID = pending[(index + 1) % pending.length].id;
  renderLockReleaseDialog(currentSnapshot);
}

function renderLockReleaseDialog(snapshot) {
  if (!selectedLockReleaseID) return;
  const request = pendingHolderLockRequests(snapshot).find(item => item.id === selectedLockReleaseID);
  if (!request) return;
  $("#lock-release-path").textContent = request.path || t("locks.file");
  $("#lock-release-repository").textContent = request.repository || request.repo_id;
  $("#lock-release-who").textContent = request.counterparty_realm_alias || t("locks.otherPerson");
  $("#lock-release-time").textContent = shortDateTime(request.created_at);
  $("#lock-release-status").textContent = lockReleaseInFlight.has(request.id) ? t("locks.requestSending")
    : !snapshot.connected || snapshot.stale ? t("locks.requestOffline") : t("locks.requestsHelp");
  $("#next-lock-release").hidden = pendingHolderLockRequests(snapshot).length < 2;
  $("#lock-release-accept").hidden = !request.can_accept;
  $("#lock-release-dismiss").hidden = !request.can_dismiss;
  $("#lock-release-accept").disabled = !canDecideLockRelease(snapshot, request, "accept_lock_release");
  $("#lock-release-dismiss").disabled = !canDecideLockRelease(snapshot, request, "dismiss_lock_release");
}

async function decideLockRelease(requestID, kind) {
  const request = pendingHolderLockRequests(currentSnapshot).find(item => item.id === requestID);
  if (!canDecideLockRelease(currentSnapshot, request, kind)) return;
  lockReleaseInFlight.add(requestID);
  renderLockReleaseRequests(currentSnapshot);
  try {
    // Reuse controller confirmation, freshness and fencing-token validation.
    const result = await GUIService.Trigger({ kind, lock_release_request_id: requestID });
    if (!result.accepted) showToast({ level: "normal", title: t("ui.actionUnavailable"), message: actionErrors[result.reason] || actionErrors[result.code] || result.code });
  } catch (error) {
    showToast({ level: "critical", title: t("ui.intentFailed"), message: error?.message || String(error) });
  } finally {
    lockReleaseInFlight.delete(requestID);
    renderLockReleaseRequests(currentSnapshot);
  }
}

function unreadAnnouncements(snapshot) {
  return (snapshot?.notices || []).filter((notice) => !notice.acked);
}

function renderAnnouncementBanner(snapshot) {
  const unread = unreadAnnouncements(snapshot);
  const unresolved = (snapshot.repositories || []).filter(repo => repo.intent_resolution_required);
  const recoveries = (snapshot.repositories || []).filter(repo => repo.commit_recovery_required);
  const decisions = [...unresolved.map(repo => ({repo, kind:"intent"})), ...recoveries.map(repo => ({repo, kind:"recovery"}))];
  const alerts = $("#intent-alerts");
  alerts.hidden = decisions.length === 0;
  // This is persistent state from IPC, not an event toast or notice ACK.
  // Stable markup avoids re-announcing the same decision on every tick.
  replaceHTMLIfChanged(alerts, decisions.map(({repo,kind}) => `<div class="announcement-banner" role="alert" data-repo-id="${escapeHTML(repo.id)}" data-server-id="${escapeHTML(repo.server_id)}"><div><strong>${escapeHTML(t(kind === "recovery" ? "commitRecovery.paused" : "intent.paused", { name: repo.display_name || repo.id }))}</strong><p>${escapeHTML(t(kind === "recovery" ? "commitRecovery.help" : "intent.help"))}</p></div><button type="button" data-action="${kind === "recovery" ? "resolve_commit_recovery" : "resolve_intents"}">${escapeHTML(t(kind === "recovery" ? "commitRecovery.resolve" : "intent.resolve"))}</button></div>`).join(""));
  const banner = $("#announcement-banner");
  banner.hidden = unread.length === 0;
  const releaseRequests = (snapshot.lock_release_requests || []).some(request => request.role === "holder" && request.state === "pending");
  $("#top").classList.toggle("has-announcements", unread.length > 0 || decisions.length > 0 || releaseRequests);
  const heroTitle = decisions.length ? "hero.waitTitle" : unread.length ? "hero.shoutTitle" : "hero.title";
  const heroAccent = decisions.length ? "hero.waitAccent" : unread.length ? "hero.shoutAccent" : "hero.accent";
  replaceHTMLIfChanged($("#hero-title"), `${escapeHTML(t(heroTitle))}<br><span>${escapeHTML(t(heroAccent))}</span>`);
  $("#announcement-banner-count").textContent = unread.length
    ? tn("count.unread", unread.length)
    : "";
}

function renderShouts(snapshot) {
  const card = $("#shouts-card");
  const root = $("#shouts");
  const notices = snapshot.notices || [];
  const unread = notices.filter((notice) => !notice.acked).length;
  card.hidden = notices.length === 0;
  card.classList.toggle("has-unread", unread > 0);
  $("#shouts-count").textContent = unread
    ? tn("count.unread", unread)
    : t("shout.read");
  if (!notices.length) {
    replaceHTMLIfChanged(root, "");
    renderAnnouncementDialog(snapshot);
    return;
  }
  const repositories = new Map((snapshot.repositories || []).map((repo) => [repo.id, repo.display_name || repo.id]));
  // Never let recent acknowledged history hide an older unread announcement.
  const activeRead = notices.filter((n) => n.source === "server" && n.status === "active" && n.acked);
  const visible = [...unreadAnnouncements(snapshot), ...activeRead, ...notices.filter((n) => n.acked && !(n.source === "server" && n.status === "active")).slice(0, 5)];
  const html = visible.map((notice) => {
    const repository = notice.source === "server" ? announcementScope(snapshot, notice) : repositories.get(notice.repo_id) || notice.repo_id || "FileES";
    const revision = Number(notice.revision || 0) > 0 ? ` · r${Number(notice.revision)}` : "";
    const state = notice.source === "server" ? t(notice.status === "resolved" ? "alert.resolved" : "alert.active") : notice.acked ? t("shout.read") : t("shout.review");
    return `<button class="shout-row ${notice.acked ? "is-read" : "is-unread"}" type="button" data-notice-id="${escapeHTML(notice.id)}" aria-label="${escapeHTML(t("shout.open", { title: notice.title }))}">
      <span class="shout-symbol" aria-hidden="true">${repoIcons.publish}</span>
      <span class="shout-main"><strong>${escapeHTML(notice.title || t("shout.default"))}</strong>
      <span>${escapeHTML(repository + revision)}</span><time>${escapeHTML(t("shout.received", { date: shortDateTime(notice.created_at) }))}</time></span>
      <span class="shout-state">${state}</span>
    </button>`;
  }).join("");
  replaceHTMLIfChanged(root, html);
  renderAnnouncementDialog(snapshot);
}

function announcementScope(snapshot, notice) {
  if (notice.source === "server") {
    const server = (snapshot.servers || []).find((item) => item.id === notice.server_id);
    return `${t("alert.server")} · ${server?.display_name || notice.server_id}${notice.stale ? " · " + t("alert.stale") : ""}`;
  }

  const repo = (snapshot.repositories || []).find((item) => item.id === notice.repo_id);
  const server = (snapshot.servers || []).find((item) => item.id === repo?.server_id);
  const repository = repo?.display_name || notice.repo_id || "FileES";
  const serverName = server?.display_name || server?.realm_alias || server?.id || "";
  return serverName ? `${serverName} · ${repository}` : repository;
}

function closeAnnouncement() {
  $("#announcement-overlay").hidden = true;
  selectedAnnouncementID = "";
  announcementAckPending = "";
  const target = announcementReturnFocus;
  announcementReturnFocus = null;
  if (target?.isConnected) target.focus();
  else if (!$("#announcement-banner").hidden) $("#open-announcements").focus();
  else $("#client-version").focus();
}

function openAnnouncement(noticeID, focusOrigin = null) {
  const notice = (currentSnapshot?.notices || []).find((item) => item.id === noticeID);
  if (!notice) return;
  selectedAnnouncementID = noticeID;
  announcementReturnFocus = focusOrigin;
  renderAnnouncementDialog(currentSnapshot);
  $("#announcement-overlay").hidden = false;
  (notice.can_ack ? $("#ack-announcement") : $("#close-announcement")).focus();
}

function openNewestUnreadAnnouncement(focusOrigin = null) {
  const notices = currentSnapshot?.notices || [];
  const notice = notices.find((item) => !item.acked) || notices[0];
  if (notice) openAnnouncement(notice.id, focusOrigin);
}

function openNextUnreadAnnouncement() {
  const unread = unreadAnnouncements(currentSnapshot);
  if (!unread.length) return;
  const index = unread.findIndex((notice) => notice.id === selectedAnnouncementID);
  openAnnouncement(unread[(index + 1) % unread.length].id, announcementReturnFocus);
}

function renderAnnouncementDialog(snapshot) {
  if (!selectedAnnouncementID) return;
  const notice = (snapshot.notices || []).find((item) => item.id === selectedAnnouncementID);
  if (notice && announcementAckPending === notice.id && notice.acked) {
    announcementAckPending = "";
    const next = unreadAnnouncements(snapshot)[0];
    if (next) {
      openAnnouncement(next.id, announcementReturnFocus);
      return;
    }
    closeAnnouncement();
    return;
  }
  if (!notice) {
    closeAnnouncement();
    return;
  }
  $("#announcement-copy").textContent = notice.title || t("shout.default");
  $("#announcement-repository").textContent = announcementScope(snapshot, notice);
  const revision = $("#announcement-revision");
  revision.hidden = !(Number(notice.revision || 0) > 0);
  revision.textContent = revision.hidden ? "" : t("shout.revision", { revision: Number(notice.revision) });
  $("#announcement-time").textContent = t("shout.received", { date: shortDateTime(notice.created_at) });
  const unread = unreadAnnouncements(snapshot);
  $("#announcement-status").textContent = notice.source === "server" ? t(notice.status === "resolved" ? "alert.resolved" : "alert.active") + (notice.acked ? " · " + t("shout.read") : "") : notice.acked ? t("shout.acked") : t("shout.unreadHelp", { count: unread.length });
  $("#next-announcement").hidden = unread.length < 2;
  $(".announcement-dialog .eyebrow").textContent = notice.acked ? t("shout.read") : t("shout.attention");
  const ack = $("#ack-announcement");
  ack.hidden = !notice.can_ack;
  ack.disabled = announcementAckPending === notice.id;
  ack.textContent = ack.disabled ? t("shout.acking") : t("shout.ack");
}

async function acknowledgeAnnouncement() {
  const notice = (currentSnapshot?.notices || []).find((item) => item.id === selectedAnnouncementID);
  if (!notice?.can_ack || announcementAckPending) return;
  announcementAckPending = notice.id;
  renderAnnouncementDialog(currentSnapshot);
  try {
    const result = await GUIService.Trigger({ kind: "ack_notice", notice_id: notice.id });
    if (!result.accepted) {
      announcementAckPending = "";
      renderAnnouncementDialog(currentSnapshot);
      showToast({ level: "normal", title: t("shout.cannotAck"), message: actionErrors[result.reason] || actionErrors[result.code] || result.code });
      return;
    }
    window.setTimeout(() => {
      if (announcementAckPending !== notice.id) return;
      announcementAckPending = "";
      renderAnnouncementDialog(currentSnapshot);
    }, 8000);
  } catch (error) {
    announcementAckPending = "";
    renderAnnouncementDialog(currentSnapshot);
    showToast({ level: "critical", title: t("shout.ackFailed"), message: error?.message || String(error) });
  }
}

// renderDetached shows relationships that have ended, for about forty-eight
// hours after they do.
//
// Every judgement here was made in Go and arrives finished: the sentence, the
// relative time, whether anything is left to do. This function decides nothing
// and remembers nothing - it has no way to check any of it, and a panel that
// answers a question it cannot ask is a panel that lies. Note in particular
// that the lifetime is not applied here: the daemon owns it, and a second
// opinion about time in the frontend would disagree with the first the moment
// either was wrong.
function renderDetached(snapshot) {
  const records = snapshot.detachments || [];
  const card = $("#detached-card");
  card.hidden = records.length === 0;
  $("#detached-count").textContent = String(records.length);
  if (!records.length) {
    replaceHTMLIfChanged($("#detached"), "");
    return;
  }
  replaceHTMLIfChanged($("#detached"), records.map((item) => {
    const paths = item.working_copies || [];
    // The folders are the answer to the only question left: the files stayed
    // on this disk, and this is where they are.
    const folders = paths.length
      ? `<ul class="detached-paths">${paths.map((path) => `<li title="${escapeHTML(path)}">${escapeHTML(path)}</li>`).join("")}</ul>`
      : "";
    const note = item.cause === "demo_expired"
      ? `<p class="detached-note">${escapeHTML(t("journal.demoExpiredDetail"))}</p>`
      : item.needs_reactivation
        ? `<p class="detached-note">${escapeHTML(t("detached.reactivate"))}</p>`
        : item.cause === "forced"
          ? `<p class="detached-note">${escapeHTML(t("detached.forcedNote"))}</p>`
          : "";
    return `<article class="detached-row">
      <div class="detached-head"><strong>${escapeHTML(t(item.cause === "demo_expired" ? "detached.demoExpired" : (item.needs_reactivation ? "detached.remote" : (item.cause === "forced" ? "detached.forced" : "detached.self")), {name: item.name || item.server_id}))}</strong>
      <time datetime="${escapeHTML(item.timestamp || item.exact_time)}">${escapeHTML(journalTime(item))}</time></div>
      ${note}${folders}
    </article>`;
  }).join(""));
}

// A sentence whose count has to agree with a noun arrives as a catalogue key
// and its arguments, because the rule for choosing the form belongs to the
// language and lives here, in Intl.PluralRules. Everything else arrives as one
// finished sentence the host already resolved. The plain text stays the
// fallback, so an entry from an older host still reads.
function journalSummary(item) {
  const message = item.summary_message;
  return message ? t(message.key, message.args || {}) : (item.summary || "");
}

// Details may be several finished sentences. They are joined, never built from
// fragments: each one is a whole catalogue entry a translator can reorder.
function journalDetails(item) {
  const messages = item.details_messages || [];
  return messages.length ? messages.map(message => t(message.key, message.args || {})).join(" ") : (item.details || "");
}

function canReviewConflicts(snapshot, repo) {
  return Boolean(snapshot?.connected && !snapshot.stale && repo.attached && !repo.server_deleted && !repo.purpose &&
    ["r", "rw"].includes(repo.access) && (Number(repo.conflicts) > 0 || (repo.access === "rw" && repo.case_rename_pending)) &&
    (snapshot.capabilities || []).includes("repo.conflicts.review.v1"));
}

function conflictReviewAction(repo, includeScope = false) {
  const scope = includeScope ? ` data-repo-id="${escapeHTML(repo.id)}" data-server-id="${escapeHTML(repo.server_id)}"` : "";
  return `<div class="intent-folder-warning"${scope}><strong>${escapeHTML(repo.display_name || repo.id)}</strong><button type="button" data-action="review_conflicts">${escapeHTML(t("conflictReview.action"))}</button></div>`;
}

function renderJournal(snapshot) {
  const entries = snapshot.journal || [];
  const root = $("#activity");
  if (!entries.length) {
    replaceHTMLIfChanged(root, `<p class="muted">${escapeHTML(t("journal.empty"))}</p>`);
  } else {
    replaceHTMLIfChanged(root, entries.slice(0, 6).map((item) => `<article class="activity-row ${item.emphasized ? "is-error" : ""}">
      <span class="activity-dot"></span><div><strong title="${escapeHTML(journalSummary(item))}">${escapeHTML(journalSummary(item))}</strong>
      <p>${escapeHTML(item.repository || "FileES")}</p><time datetime="${escapeHTML(item.timestamp || item.exact_time)}">${escapeHTML(journalTime(item))}</time></div>
    </article>`).join(""));
  }

  const full = $("#journal");
  const activeConflicts = (snapshot.repositories || []).filter(repo => canReviewConflicts(snapshot, repo)).map(repo => conflictReviewAction(repo, true)).join("");
  replaceHTMLIfChanged(full, activeConflicts + (entries.length ? entries.map((item) => `<article class="journal-row ${item.emphasized ? "is-error" : ""}">
    <time>${escapeHTML(item.exact_time)}</time>
    <span class="journal-repo">${escapeHTML(item.repository || "FileES")}</span>
    <div class="journal-copy"><strong>${escapeHTML(journalSummary(item))}</strong>${journalDetails(item) ? `<p>${escapeHTML(journalDetails(item))}</p>` : ""}${item.diagnostics ? `<pre class="journal-diagnostics">${escapeHTML(item.diagnostics)}</pre>` : ""}</div>
  </article>`).join("") : `<p class="muted">${escapeHTML(t("journal.noEntries"))}</p>`));
}

// The countdown moves without a new snapshot; refresh only the server cards,
// and only while one of them is a demo realm.
setInterval(() => {
  if ((currentSnapshot?.servers || []).some((server) => server.demo_expires_at)) {
    renderRepositories(currentSnapshot);
  }
}, 20000);

function render(snapshot) {
  if (!snapshot) return;
  currentSnapshot = snapshot;
  renderDeletedCopyDialog();
  const clientVersion = String(snapshot.client_version || "").trim();
  const versionBadge = $("#client-version");
  versionBadge.textContent = clientVersion || "—";
  versionBadge.title = clientVersion ? `Wersja klienta FileES ${clientVersion}` : "Wersja klienta FileES jest nieznana";
  renderVersionDialog(snapshot);
  $("#activate-demo").hidden = !snapshot.demo_activation_available;
  const pairButton = $("#pair-mobile");
  const capabilities = new Set(snapshot.capabilities || []);
  // A demo server refuses pairing by policy; only another server makes it possible (ViewModel.PairableServer).
  const pairable = (snapshot.servers || []).some((server) => !server.demo_expires_at);
  pairButton.disabled = !snapshot.connected || snapshot.stale || !pairable || !capabilities.has("mobile_pairing.begin");
  renderConnection(snapshot);
  const folderAlerts = $("#folder-alerts");
  const badges = folderAlertBadges(snapshot, canReviewConflicts, t, escapeHTML);
  folderAlerts.hidden = !badges;
  replaceHTMLIfChanged(folderAlerts, badges);
  renderSyncPause(snapshot);
  const memory = snapshot.memory_safety;
  const memoryBanner = $("#memory-safety");
  const memoryPhases = ["warning", "draining", "deferred", "cooldown", "restarting", "recovery_required"];
  memoryBanner.hidden = !memoryPhases.includes(memory?.phase);
  memoryBanner.textContent = memoryBanner.hidden ? "" : t(`memory.${memory.phase}`);
  renderMetrics(snapshot);
  const repositoriesChanged = renderRepositories(snapshot);
  renderActions(snapshot);
  renderReservations(snapshot);
  renderLockReleaseRequests(snapshot);
  renderPublicShares(snapshot);
  renderAnnouncementBanner(snapshot);
  renderShouts(snapshot);
	renderUpdate(snapshot);
  renderDetached(snapshot);
  renderJournal(snapshot);
  $("#last-refresh").textContent = dateTime(snapshot.last_refresh);
  $("#revision").textContent = t("projection.revision", { revision: snapshot.revision || 0 });
  if (repositoriesChanged) scheduleWindowFit();
  updateRetentionCountdowns();
}

function renderVersionDialog(snapshot) {
	const applying = (snapshot?.pending_actions || []).some(action => action.kind === "update_apply");
	$("#version-status").classList.toggle("update-in-progress", applying);
	$("#version-update-actions").querySelectorAll("button").forEach(button => { button.disabled = applying; });
  const clientVersion = String(snapshot?.client_version || "").trim();
  const update = snapshot?.update;
  const store = update?.state === "store";
  const channel = String(update?.channel || "").trim();
  const currentRelease = String(update?.current_version || "").trim();
  const availableRelease = String(update?.available_version || "").trim();
  const available = Boolean(availableRelease) && update?.state !== "current";
  $("#version-client").textContent = clientVersion || t("version.unknownClient");
  $("#version-channel").textContent = store ? t("version.storeChannel") : channel || t("version.unknownChannel");
  $("#version-release").textContent = currentRelease || t("version.unknownRelease");
  if (store) {
    $("#version-status").textContent = t("version.storeSummary");
  } else if (!update) {
    $("#version-status").textContent = t("version.noUpdateInfo");
  } else if (update.state === "restart_required") {
    $("#version-status").textContent = update.summary || t("version.restartSummary");
  } else if (available) {
    $("#version-status").textContent = [update.summary || t("version.availableSummary", { available: availableRelease, current: currentRelease || t("version.unknownRelease") }), updateDownloadLine(update, t, bytes)].filter(Boolean).join(" ");
  } else {
    $("#version-status").textContent = update.summary || t("version.currentSummary");
  }
  $("#version-update-actions").hidden = store || !available || update?.state === "restart_required";
  $("#version-restart-actions").hidden = update?.state !== "restart_required";
  $("#version-store-actions").hidden = !store;
}

function openVersionDialog() {
  renderVersionDialog(currentSnapshot);
  $("#version-overlay").hidden = false;
  $("#close-version").focus();
}

function closeVersionDialog() {
  $("#version-overlay").hidden = true;
  $("#client-version").focus();
}

function renderUpdate(snapshot) {
	const card = $("#update-card");
	const update = snapshot.update;
	const store = update?.state === "store";
	const restart = update?.state === "restart_required" && update.restart_required;
	const available = Boolean(update?.available_version) && update.state !== "current";
	// Store distribution has no actionable updater card. Its fixed link belongs
	// only in About Version, not ahead of the user's files and journal.
	card.hidden = store || (!available && !restart);
	if (card.hidden) return;
	$("#update-title").textContent = t(store ? "version.storeTitle" : restart ? "version.restartTitle" : "version.availableTitle");
	$("#update-actions").hidden = restart || store;
	$("#update-restart-actions").hidden = !restart;
	$("#update-version").textContent = store ? update.current_version : update.available_version;
	$("#update-summary").textContent = store ? t("version.storeSummary") : [update.summary || t("version.installedSummary", { current: update.current_version || t("version.unknownClient") }), restart ? "" : updateDownloadLine(update, t, bytes)].filter(Boolean).join(" ");
}

window.setInterval(updateRetentionCountdowns, 1000);

function showToast(feedback) {
  const root = $("#toasts");
  const toast = document.createElement("article");
  const level = feedback?.level || "normal";
  toast.className = `toast ${level === "critical" ? "critical" : level === "normal" ? "normal" : "low"}`;
  toast.innerHTML = `<strong>${escapeHTML(feedback?.title || "FileES")}</strong>${feedback?.message ? `<span>${escapeHTML(feedback.message)}</span>` : ""}`;
  root.appendChild(toast);
  // The stationary footer is bounded: keep the newest feedback visible.
  root.scrollTop = root.scrollHeight;
  window.setTimeout(() => {
    toast.classList.add("is-leaving");
    window.setTimeout(() => toast.remove(), 220);
  }, level === "critical" ? 8000 : 4800);
}

function deletedCopyRepo() {
  return (currentSnapshot?.repositories || []).find((repo) =>
    repo.id === selectedDeletedCopy?.repoID && repo.server_id === selectedDeletedCopy?.serverID && repo.server_deleted && repo.local_copy_preserved);
}

function renderDeletedCopyDialog() {
  if (!selectedDeletedCopy) return;
  const repo = deletedCopyRepo();
  if (!repo) {
    $("#deleted-copy-dialog").close();
    return;
  }
  $("#deleted-copy-name").textContent = repo.display_name || repo.id;
  $("#deleted-copy-path").textContent = repo.local_path || t("copy.noPath");
  $("#deleted-copy-description").textContent = t("copy.description");
  $("#deleted-copy-status").textContent = repo.local_copy_status === "clean"
    ? t("copy.clean")
    : repo.local_copy_status === "changed"
      ? t("copy.changed")
      : t("copy.unverified");
  $("#deleted-copy-cleanup").textContent = repo.local_cleanup_pending
    ? t("copy.cleanupPending")
    : t("copy.cleanupDone");
  $("#deleted-copy-diagnostics").hidden = !repo.cleanup_error;
  $("#deleted-copy-error").textContent = repo.cleanup_error || "";
  $("#detach-deleted-copy").disabled = !repo.can_detach_local_copy;
  $("#deleted-copy-action-help").textContent = repo.can_detach_local_copy
    ? t("copy.detachHelp")
    : repo.local_cleanup_pending
      ? t("copy.waitCleanup")
      : t("copy.waitDaemon");
}

function openDeletedCopyInfo(button) {
  const row = button.closest("[data-repo-id]");
  const server = button.closest("[data-server-id]");
  selectedDeletedCopy = { repoID: row?.dataset.repoId, serverID: server?.dataset.serverId };
  if (!deletedCopyRepo()) { selectedDeletedCopy = null; return; }
  deletedCopyReturnFocus = button;
  renderDeletedCopyDialog();
  $("#deleted-copy-dialog").showModal();
  $("#close-deleted-copy").focus();
}

async function detachDeletedCopy() {
  const repo = deletedCopyRepo();
  if (!repo?.can_detach_local_copy) return;
  // The action controller rechecks the current state before and after its
  // owned confirmation. This dialog is explanatory, not a second authority.
  $("#deleted-copy-dialog").close();
  try {
    const result = await GUIService.Trigger({ kind: "detach_repository", repo_id: repo.id, server_id: repo.server_id });
    if (!result.accepted) showToast({ level: "normal", title: t("ui.actionUnavailable"), message: actionErrors[result.reason] || actionErrors[result.code] || result.code });
  } catch (error) {
    showToast({ level: "critical", title: t("ui.intentFailed"), message: error?.message || String(error) });
  }
}

function preserveRecovery(button) {
  const row = button.closest("[data-repo-id]");
  const server = button.closest("[data-server-id]");
  button.disabled = true;
  HeadBrowser.PreserveRecovery(server?.dataset.serverId || "", row?.dataset.repoId || "")
    .then(result => { if (result?.state === "attached") showToast({title:t("retained.preserve"),message:t("retained.preserved")}); })
    .catch(error => showToast({title:t("retained.preserve"),message:String(error?.message ?? error ?? "")}))
    .finally(() => { button.disabled = false; });
}

async function triggerAction(button) {
  const repoRow = button.closest("[data-repo-id]");
  const reservationRow = button.closest("[data-reservation-id]");
	const lockReleaseRow = button.closest("[data-lock-release-request-id]");
  const noticeRow = button.closest("[data-notice-id]");
	const publicShareRow = button.closest("[data-channel-id]");
  const serverPanel = button.closest("[data-server-id]");
	const globalAction = button.closest("[data-global-action]");
	if (!repoRow && !reservationRow && !lockReleaseRow && !noticeRow && !serverPanel && !globalAction) return;
  if (lockReleaseRow && ["accept_lock_release", "dismiss_lock_release"].includes(button.dataset.action)) {
    await decideLockRelease(lockReleaseRow.dataset.lockReleaseRequestId, button.dataset.action);
    return;
  }
  button.disabled = true;
  try {
    const result = await GUIService.Trigger({
      kind: button.dataset.action,
      repo_id: repoRow?.dataset.repoId || "",
      server_id: serverPanel?.dataset.serverId || "",
      reservation_id: reservationRow?.dataset.reservationId || "",
		lock_release_request_id: lockReleaseRow?.dataset.lockReleaseRequestId || "",
      notice_id: noticeRow?.dataset.noticeId || "",
		channel_id: publicShareRow?.dataset.channelId || "",
      path: button.dataset.path || "",
    });
    if (!result.accepted) {
      showToast({ level: "normal", title: t("ui.actionUnavailable"), message: actionErrors[result.reason] || actionErrors[result.code] || result.code });
    }
  } catch (error) {
    showToast({ level: "critical", title: t("ui.intentFailed"), message: error?.message || String(error) });
  } finally {
    window.setTimeout(() => { button.disabled = false; }, 450);
  }
}

async function triggerBulkPublicShares(button, serverID, channelIDs) {
  const cleanIDs = [...new Set(channelIDs.filter(Boolean))];
  if (!serverID || !cleanIDs.length) return;
  button.disabled = true;
  try {
    const result = await GUIService.Trigger({ kind: "revoke_public_shares", server_id: serverID, channel_ids: cleanIDs });
    if (!result.accepted) {
      showToast({ level: "normal", title: t("ui.actionUnavailable"), message: actionErrors[result.reason] || actionErrors[result.code] || result.code });
      return;
    }
    selectedPublicShares.clear();
    selectedPublicShareServer = "";
    renderPublicShares(currentSnapshot);
  } catch (error) {
    showToast({ level: "critical", title: t("ui.intentFailed"), message: error?.message || String(error) });
  } finally {
    window.setTimeout(() => { button.disabled = false; }, 450);
  }
}

async function invoke(button, action) {
  button.disabled = true;
  try {
    await action();
  } finally {
    window.setTimeout(() => { button.disabled = false; }, 500);
  }
}

const receiveSnapshot = createSnapshotReceiver({
  render,
  renderClock: snapshot => {
    currentSnapshot = snapshot; // action intents must use the revision actually displayed
    $("#last-refresh").textContent = dateTime(snapshot.last_refresh);
    $("#revision").textContent = t("projection.revision", { revision: snapshot.revision });
    $("#offline-copy").textContent = snapshot.last_refresh
      ? t("fresh.cached", { date: shortDateTime(snapshot.last_refresh) }) : t("fresh.noCache");
  },
  acknowledge: revision => GUIService.AcknowledgeClockView(revision),
  recover: () => GUIService.Snapshot(),
  onError: error => console.error("FileES snapshot presentation failed", error),
});
Events.On("filees:snapshot", (event) => receiveSnapshot(event?.data ?? event));
document.addEventListener("visibilitychange", () => {
  void Events.Emit("filees:dashboard-visibility").catch(() => {});
});
window.addEventListener("filees:language-changed", () => {
  if (currentSnapshot) render(currentSnapshot);
  if (selectedDeletedCopy) renderDeletedCopyDialog();
  document.querySelectorAll("[data-toggle-card]").forEach(updateCardToggleLabel);
  scheduleWindowFit();
});
Events.On("filees:action-feedback", (event) => showToast(event?.data ?? event));
Events.On("filees:open-announcement", () => {
  if (!$("#lock-release-overlay").hidden) closeLockReleaseRequests();
  openNewestUnreadAnnouncement();
});
$("#activate").addEventListener("click", (event) => triggerAction(event.currentTarget));
$("#pair-mobile").addEventListener("click", (event) => triggerAction(event.currentTarget));
$("#activate-demo").addEventListener("click", (event) => triggerAction(event.currentTarget));
function updateThemeToggle() {
  const preference = document.documentElement.dataset.themePreference || "system";
  document.querySelectorAll("[data-theme-preference]").forEach((button) => {
    button.setAttribute("aria-pressed", String(button.dataset.themePreference === preference));
  });
}
$("#theme-switch").addEventListener("click", (event) => {
  const button = event.target.closest("[data-theme-preference]");
  if (button) setThemePreference(button.dataset.themePreference);
});
window.addEventListener("filees:theme-changed", updateThemeToggle);
updateThemeToggle();
$("#refresh").addEventListener("click", (event) => invoke(event.currentTarget, GUIService.Refresh));
$("#reconnect").addEventListener("click", (event) => invoke(event.currentTarget, GUIService.Reconnect));
// Cards also live in the stationary notification dock, outside side-column.
$(".shell").addEventListener("click", (event) => {
  const toggle = event.target.closest("[data-toggle-card]");
  if (!toggle) return;
  const body = document.getElementById(toggle.dataset.toggleCard);
  if (!body) return;
  const expanded = toggle.getAttribute("aria-expanded") === "true";
  body.hidden = expanded;
  toggle.setAttribute("aria-expanded", String(!expanded));
  updateCardToggleLabel(toggle);
});
function updateCardToggleLabel(toggle) {
  const subjects = {"public-shares-body":"shares", "update-body":"update", "reservations-body":"locks", "shouts-body":"shouts", "detached-body":"detached", "activity-body":"activity"};
  const subject = subjects[toggle.dataset.toggleCard];
  if (!subject) return;
  const key = `${toggle.getAttribute("aria-expanded") === "true" ? "collapse" : "expand"}.${subject}`;
  toggle.setAttribute("data-i18n-title", key);
  toggle.setAttribute("data-i18n-aria-label", key);
  toggle.title = t(key);
  toggle.setAttribute("aria-label", t(key));
}
document.querySelectorAll("[data-toggle-card]").forEach(updateCardToggleLabel);
function openJournal() {
  $("#journal-overlay").hidden = false;
  $("#close-journal").focus();
}
Events.On("filees:open-journal", openJournal);
$("#open-journal").addEventListener("click", openJournal);
$("#close-journal").addEventListener("click", () => { $("#journal-overlay").hidden = true; });
$("#journal-overlay").addEventListener("click", (event) => {
  if (event.target === event.currentTarget) event.currentTarget.hidden = true;
});
document.addEventListener("keydown", (event) => {
  if (!$("#lock-release-overlay").hidden && !$("#deleted-copy-dialog").open) {
    if (event.key === "Escape") { event.preventDefault(); closeLockReleaseRequests(); return; }
    if (event.key === "Tab") {
      const overlay = $("#lock-release-overlay");
      const buttons = [...overlay.querySelectorAll("button")].filter(button => !button.hidden && !button.disabled);
      const first = buttons[0], last = buttons[buttons.length - 1];
      if (event.shiftKey && (document.activeElement === first || !overlay.contains(document.activeElement))) {
        event.preventDefault(); last?.focus();
      } else if (!event.shiftKey && (document.activeElement === last || !overlay.contains(document.activeElement))) {
        event.preventDefault(); first?.focus();
      }
      return;
    }
  }
  if (event.key === "Tab" && !$("#announcement-overlay").hidden && !$("#deleted-copy-dialog").open) {
    const buttons = [...document.querySelectorAll("#announcement-overlay button")].filter((button) => !button.hidden && !button.disabled);
    const first = buttons[0], last = buttons[buttons.length - 1];
    if (event.shiftKey && (document.activeElement === first || !$("#announcement-overlay").contains(document.activeElement))) {
      event.preventDefault(); last?.focus();
    } else if (!event.shiftKey && (document.activeElement === last || !$("#announcement-overlay").contains(document.activeElement))) {
      event.preventDefault(); first?.focus();
    }
    return;
  }
  if (event.key !== "Escape") return;
  if ($("#deleted-copy-dialog").open) return; // native dialog handles Escape
  if (!$("#announcement-overlay").hidden) {
    closeAnnouncement();
    return;
  }
  if (!$("#version-overlay").hidden) {
    closeVersionDialog();
    return;
  }
  if (!$("#journal-overlay").hidden) $("#journal-overlay").hidden = true;
});
function updateRepositorySearch() {
  repositoryQuery = $("#repository-search").value;
  if (currentSnapshot) renderRepositories(currentSnapshot);
  if (searchText(repositoryQuery)) $("#repositories").scrollIntoView({block:"start", behavior:"instant"});
}
$("#repository-search").addEventListener("input", updateRepositorySearch);
$("#repository-search-clear").addEventListener("click", () => {
  $("#repository-search").value = "";
  updateRepositorySearch();
  $("#repository-search").focus();
});
$("#repository-search").addEventListener("keydown", event => {
  if (event.key !== "Escape" || !repositoryQuery) return;
  event.preventDefault();
  event.stopPropagation();
  $("#repository-search").value = "";
  updateRepositorySearch();
});
$("#repositories").addEventListener("input",event=>{
  if (event.target.name!=="drawer-name") return;
  const server=drawerServer(event.target.closest("[data-server-id]")?.dataset.serverId);
  if (server) drawerDrafts.set(drawerKey(server),event.target.value);
});
$("#repositories").addEventListener("submit",event=>{
  if (!event.target.matches("[data-drawer-create]")) return;
  event.preventDefault();
  modifyDrawers(event.target.closest("[data-server-id]").dataset.serverId,{type:"create",id:crypto.randomUUID(),name:event.target.elements["drawer-name"].value});
});
$("#repositories").addEventListener("change",event=>{
  if (!event.target.matches("[data-drawer-repo]")) return;
  modifyDrawers(event.target.closest("[data-server-id]").dataset.serverId,{type:"assign",repo:event.target.dataset.drawerRepo,id:event.target.value});
});
$("#repositories").addEventListener("click", (event) => {
  if (event.target.closest("[data-virtual-folders]")) {
    event.preventDefault();
    toggleVirtualFolders(event.target.closest("[data-server-id]")?.dataset.serverId);
    return;
  }
  const remove=event.target.closest("[data-drawer-delete]");
  if (remove) { event.preventDefault(); modifyDrawers(remove.closest("[data-server-id]").dataset.serverId,{type:"delete",id:remove.dataset.drawerDelete}); return; }
  const info = event.target.closest("[data-copy-info]");
  if (info) { openDeletedCopyInfo(info); return; }
  const toggle = event.target.closest("[data-toggle-server]");
  if (toggle && !event.target.closest("button")) {
    if (searchText(repositoryQuery)) return;
    const serverID = toggle.dataset.toggleServer;
    if (expandedServers.has(serverID)) expandedServers.delete(serverID);
    else expandedServers.add(serverID);
    if (renderRepositories(currentSnapshot)) scheduleWindowFit();
    return;
  }
  const button = event.target.closest("[data-action]");
  if (button?.dataset.action === "preserve_recovery") { preserveRecovery(button); return; }
  if (button?.dataset.action === "browse_head") {
    // The browser window checks the repository and the daemon checks every
    // read again; nothing here needs the action controller.
    const repoRow = button.closest("[data-repo-id]");
    const serverPanel = button.closest("[data-server-id]");
    HeadBrowser.Open(serverPanel?.dataset.serverId || "", repoRow?.dataset.repoId || "")
      .catch((error) => showToast({ title: t("repo.browseHead"), message: String(error?.message ?? error ?? "") }));
    return;
  }
  if (button) triggerAction(button);
});
$("#repositories").addEventListener("keydown", (event) => {
  if (event.target.closest("button")) return;
  const toggle = event.target.closest("[data-toggle-server]");
  if (!toggle || !["Enter", " "].includes(event.key)) return;
  event.preventDefault();
  if (searchText(repositoryQuery)) return;
  const serverID = toggle.dataset.toggleServer;
  if (expandedServers.has(serverID)) expandedServers.delete(serverID);
  else expandedServers.add(serverID);
  if (renderRepositories(currentSnapshot)) scheduleWindowFit();
});
$("#folder-alerts").addEventListener("click", event => {
  const button = event.target.closest("button[data-action]");
  if (!button) return;
  if (button.dataset.action === "copy-info") openDeletedCopyInfo(button);
  else if (button.dataset.action === "preserve_recovery") preserveRecovery(button);
  else if (button.dataset.action === "journal") openJournal();
  else triggerAction(button);
});
$("#intent-alerts").addEventListener("click", (event) => {
  const button = event.target.closest("[data-action]");
  if (button) triggerAction(button);
});
$("#journal").addEventListener("click", (event) => {
  const button = event.target.closest('[data-action="review_conflicts"]');
  if (button) triggerAction(button);
});
$("#repositories").addEventListener("toggle", event => {
  const key = event.target.dataset?.idleKey; if (!key || !event.target.isConnected) return;
  if (searchText(repositoryQuery)) return;
  if(event.target.open) expandedIdleGroups.add(key); else expandedIdleGroups.delete(key);
  if(event.target.open) scheduleWindowFit();
}, true);
function refreshRepoViewPreferences() {
  const prefs=readRepoView();
  $("#inactive-days").value=prefs.inactive;
  $("#archive-days").value=prefs.archive;
  if(currentSnapshot) { renderRepositories(currentSnapshot); scheduleWindowFit(); }
}
$("#save-repo-view").addEventListener("click",()=>{
  const inactive=Number($("#inactive-days").value), archive=Number($("#archive-days").value);
  if(![inactive,archive].every(n=>Number.isInteger(n)&&n>=0&&n<=36500)) {
    showToast({title:t("view.daysTitle"),message:t("view.daysInvalid"),level:"critical"});
    return;
  }
  try {
    saveRepoView({...readRepoView(),inactive,archive});
    $(".repo-view-preferences").open=false;
    $(".repo-view-preferences summary").focus();
    showToast({title:t("view.saved"),message:t("view.applied")});
    scheduleWindowFit();
  }
  catch { showToast({title:t("view.saveFailed"),level:"critical"}); }
});
window.addEventListener("storage",event=>{ if(event.key === "filees.repo-view.v1") refreshRepoViewPreferences(); });
window.addEventListener("filees:repo-view",refreshRepoViewPreferences);
refreshRepoViewPreferences();
$("#close-deleted-copy").addEventListener("click", () => $("#deleted-copy-dialog").close());
$("#dismiss-deleted-copy").addEventListener("click", () => $("#deleted-copy-dialog").close());
$("#detach-deleted-copy").addEventListener("click", detachDeletedCopy);
$("#deleted-copy-dialog").addEventListener("close", () => {
  selectedDeletedCopy = null;
  if (deletedCopyReturnFocus?.isConnected) deletedCopyReturnFocus.focus();
  else $("#client-version").focus();
  deletedCopyReturnFocus = null;
});
$("#reservations").addEventListener("click", (event) => {
  const button = event.target.closest("[data-action]");
  if (button) triggerAction(button);
});
$("#public-shares").addEventListener("click", (event) => {
  const all = event.target.closest("[data-share-revoke-all]");
  if (all) {
    triggerBulkPublicShares(all, all.closest("[data-server-id]")?.dataset.serverId || "", (all.dataset.channelIds || "").split(","));
    return;
  }
  const bulk = event.target.closest("[data-share-bulk]");
  if (bulk) {
    triggerBulkPublicShares(bulk, selectedPublicShareServer, [...selectedPublicShares]);
    return;
  }
  const button = event.target.closest("[data-action]");
  if (button) triggerAction(button);
});
$("#public-shares").addEventListener("change", (event) => {
  const checkbox = event.target.closest("[data-share-select]");
  if (!checkbox) return;
  const row = checkbox.closest("[data-channel-id]");
  const channelID = row?.dataset.channelId || "";
  const serverID = row?.dataset.serverId || "";
  if (checkbox.checked) {
    if (selectedPublicShareServer && selectedPublicShareServer !== serverID) selectedPublicShares.clear();
    selectedPublicShareServer = serverID;
    selectedPublicShares.add(channelID);
  } else {
    selectedPublicShares.delete(channelID);
    if (!selectedPublicShares.size) selectedPublicShareServer = "";
  }
  renderPublicShares(currentSnapshot);
});
$("#shouts").addEventListener("click", (event) => {
  const button = event.target.closest("[data-notice-id]");
  if (button) openAnnouncement(button.dataset.noticeId, button);
});
$("#close-announcement").addEventListener("click", closeAnnouncement);
$("#open-lock-release").addEventListener("click", event => openLockReleaseRequests(event.currentTarget));
$("#close-lock-release").addEventListener("click", closeLockReleaseRequests);
$("#dismiss-lock-release-dialog").addEventListener("click", closeLockReleaseRequests);
$("#next-lock-release").addEventListener("click", openNextLockReleaseRequest);
$("#lock-release-accept").addEventListener("click", () => decideLockRelease(selectedLockReleaseID, "accept_lock_release"));
$("#lock-release-dismiss").addEventListener("click", () => decideLockRelease(selectedLockReleaseID, "dismiss_lock_release"));
$("#lock-release-overlay").addEventListener("click", event => {
  if (event.target === event.currentTarget) closeLockReleaseRequests();
});
$("#open-announcements").addEventListener("click", (event) => openNewestUnreadAnnouncement(event.currentTarget));
$("#next-announcement").addEventListener("click", openNextUnreadAnnouncement);
$("#dismiss-announcement").addEventListener("click", closeAnnouncement);
$("#ack-announcement").addEventListener("click", acknowledgeAnnouncement);
$("#announcement-overlay").addEventListener("click", (event) => {
  if (event.target === event.currentTarget) closeAnnouncement();
});
$("#sync-pause").addEventListener("click", (event) => triggerAction(event.currentTarget));
$("#client-version").addEventListener("click", openVersionDialog);
function openFixedExternalLink(event) {
  const external = event.target.closest("[data-external-url]");
  if (!external) return;
  if (external.dataset.externalUrl === FILEES_SITE) Browser.OpenURL(FILEES_SITE).catch(() => {});
  else if (external.dataset.externalUrl === FILEES_STORE) Browser.OpenURL(FILEES_STORE).catch(() => {});
}
// Both actual containers own their clicks; the version dialog is not inside
// repositories and never reached the previous delegated handler.
$("#repositories").addEventListener("click", openFixedExternalLink);
$("#version-store-actions").addEventListener("click", openFixedExternalLink);
$("#close-version").addEventListener("click", closeVersionDialog);
$("#dismiss-version").addEventListener("click", closeVersionDialog);
$("#version-overlay").addEventListener("click", (event) => {
  if (event.target === event.currentTarget) closeVersionDialog();
});
for (const selector of ["#version-update-actions", "#version-restart-actions", "#update-restart-actions"]) $(selector).addEventListener("click", (event) => {
  const button = event.target.closest("[data-action]");
  if (button) triggerAction(button);
});
$("#update-actions").addEventListener("click", (event) => {
	const button = event.target.closest("[data-action]");
	if (button) triggerAction(button);
});
$("#window-minimise").addEventListener("click", () => Window.Minimise());
$("#window-maximise").addEventListener("click", () => Window.ToggleMaximise());
// Closing the panel is a presentation gesture.  Stack shutdown remains the
// explicit, confirmed FileES lifecycle action in the tray.
$("#window-close").addEventListener("click", () => Window.Hide());
$("#titlebar").addEventListener("dblclick", (event) => {
  if (!event.target.closest(".topbar-actions")) Window.ToggleMaximise();
});

let manualResizeTimer = 0;
window.addEventListener("resize", () => {
  window.clearTimeout(manualResizeTimer);
  manualResizeTimer = window.setTimeout(async () => {
    if (Date.now() < autoFit.suppressResizeUntil) return;
    try {
      if (await Window.IsMaximised() || await Window.IsFullscreen()) return;
      const size = await Window.Size();
      const width = recordNumber(size, "Width");
      // A deliberate user shrink wins over automatic content fitting.  A
      // later enlargement remains eligible for future content-driven growth.
      if (width + 8 < autoFit.appliedWidth) autoFit.enabled = false;
      else {
        const resumed = !autoFit.enabled;
        autoFit.enabled = true;
        autoFit.appliedWidth = Math.max(autoFit.appliedWidth, width);
        if (resumed) scheduleWindowFit();
      }
    } catch (error) {
      console.debug("Nie udało się rozpoznać ręcznej zmiany rozmiaru", error);
    }
  }, 180);
});

try {
  receiveSnapshot(await GUIService.Snapshot());
} catch (error) {
  console.error("Nie udało się pobrać projekcji FileES", error);
}
