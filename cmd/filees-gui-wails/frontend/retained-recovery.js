// Diagnostic snapshot only. Never turn these paths into an apply request:
// resolution needs a fresh daemon-owned, identity-bound plan.
export function retainedRecovery(repo, t, escapeHTML, canPreserve = false) {
  const p = repo.working_copy_recovery;
  if (!p || !Array.isArray(p.retained) || !p.retained.length) return "";
  const files = p.retained.slice(0, 256);
  const count = Math.max(files.length, Number(p.retained_total) || 0);
  const rows = files.map(file => {
    const reason = ["remote_deleted", "remote_changed", "ordinary_file", "unverified"].includes(file.reason)
      ? file.reason : "unverified";
    return `<li><code>${escapeHTML(file.path || "")}</code><small>${escapeHTML(t("retained." + reason))}</small></li>`;
  }).join("");
  const stale = p.phase !== "decision_required" ? `<p>${escapeHTML(t("retained.lastKnown"))}</p>` : "";
  const more = count > files.length ? `<p>${escapeHTML(t("retained.more", {count: count - files.length}))}</p>` : "";
  const action = canPreserve ? `<button type="button" data-action="preserve_recovery">${escapeHTML(t("retained.preserve"))}</button>` : "";
  return `<div class="intent-folder-warning retained-recovery"><div><strong>${escapeHTML(t("progress.localRecovery.decision_required"))}</strong><p>${escapeHTML(t("retained.help"))}</p>${stale}<details><summary>${escapeHTML(t("retained.list", {count}))}</summary><ul>${rows}</ul>${more}</details></div>${action}</div>`;
}
