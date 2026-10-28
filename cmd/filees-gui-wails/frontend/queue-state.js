// Presentation only: never derive an empty queue from a runtime that has not
// restored its local cache yet. No extra disk scan or server request is needed.
export function queuePreparing(repo) {
  if (repo.server_deleted || repo.purpose === "upload_shelf" || repo.purpose === "upload_trash") return false;
  if (["offline", "attention", "paused", "stopping", "disabled", "revoked"].includes(repo.display_state)
      || repo.local_copy_waiting_connection || repo.local_copy_presence === "unavailable") return false;
  const local = repo.attached || ["present", "checking"].includes(repo.local_copy_presence);
  return Boolean(local && (!repo.attached || ["initializing", "baselining"].includes(repo.display_state)
    || (repo.cycle && !repo.cycle.phase)));
}

export function queuedChangesLine(repo, t, bytes) {
  if (repo.pending_files && queuePreparing(repo)) return t("summary.loading");
  if (!repo.pending_files) return "";
  const count = `${repo.pending_files} · ${bytes(repo.pending_bytes)}`;
  const reason = repo.display_state === "attention" ? "queue.attention"
    : repo.display_state === "offline" || repo.local_copy_waiting_connection ? "queue.offline"
    : ["paused", "stopping"].includes(repo.display_state) ? "queue.paused" : "";
  return reason ? `${count} · ${t(reason)}` : count;
}

export function queueSummary(snapshot, t, bytes) {
  // A partial scan is not a useful total. Keep its counts in the model,
  // but show one neutral loading state until the inventory is complete.
  if (snapshot.connected && snapshot.queue_scan) {
    return {value: "…", note: t("summary.loading")};
  }
  const repos = snapshot.repositories || [];
  const pending = repos.reduce((sum, repo) => sum + Number(repo.pending_files || 0), 0);
  const size = repos.reduce((sum, repo) => sum + Number(repo.pending_bytes || 0), 0);
  const cached = !snapshot.connected || snapshot.stale;
  const preparing = !cached && (repos.some(queuePreparing)
    || (!repos.length && (snapshot.servers || []).some(server => server.repositories_ready === false)));
  if (preparing) return {value: "…", note: t("summary.loading")};
  const attention = repos.some(repo => repo.pending_files > 0 && repo.display_state === "attention");
  const recoveries = repos.map(repo => repo.working_copy_recovery).filter(Boolean);
  const recovery = recoveries.some(p => p.phase === "decision_required") ? "decision_required"
    : recoveries.some(p => p.phase === "blocked") ? "blocked"
    : recoveries.some(p => p.phase === "running") ? "running" : "waiting";
  const amount = pending ? t("summary.pendingBytes", {size: bytes(size)}) : "";
  const note = cached ? "summary.lastKnown" : attention ? "queue.attention"
    : recoveries.length ? `progress.localRecovery.${recovery}` : "";
  return {
    value: pending,
    note: note ? [amount, t(note)].filter(Boolean).join(" · ") : amount || t("summary.emptyQueue"),
  };
}
