// Current folder state only. The journal is history, and the search box and
// closed drawers are presentation choices, not a filter on active problems.
export function folderAlertBadges(snapshot, canReview, t, escape) {
  if (!snapshot?.connected || snapshot.stale) return "";
  const servers = new Map((snapshot.servers || []).map(s => [s.id, s.display_name || s.id]));
  const badges = [];
  for (const repo of snapshot.repositories || []) {
    if (!repo.id || !repo.server_id || repo.intent_resolution_required || repo.commit_recovery_required) continue; // Already has a direct decision banner.
    const review = canReview(snapshot, repo);
    const damage = !repo.server_deleted && Number(repo.anchor_damage_entries) > 0;
    const revoked = repo.display_state === "revoked" &&
      (repo.attached || repo.local_provisioning || repo.attachment_policy !== "optional");
    if (!review && !damage && !revoked && repo.display_state !== "attention") continue;
    let action = "settings", label = "repo.problem.whatToDo";
    if (review) { action = "review_conflicts"; label = "conflictReview.action"; }
    else if (repo.attached && !repo.server_deleted && repo.access === "rw" && repo.working_copy_recovery?.retained?.length &&
             (snapshot.capabilities || []).includes("repo.recovery_preserve")) {
      action = "preserve_recovery"; label = "retained.preserve";
    }
    else if (damage) { action = "repair_anchor"; label = "anchorDamage.repair"; }
    else if (repo.server_deleted) {
      action = repo.local_copy_preserved ? "copy-info" : "journal";
      label = repo.local_copy_preserved ? "copy.info" : "journal.title";
    }
    const server = servers.get(repo.server_id) || repo.server_id;
    badges.push(`<button type="button" data-repo-id="${escape(repo.id)}" data-server-id="${escape(repo.server_id)}" data-action="${action}"><strong>${escape(repo.display_name || repo.id)}</strong> <small>${escape(server)}</small> · ${escape(t(label))}</button>`);
  }
  return badges.length ? `<strong>${escape(t("folderAlerts.label"))}</strong> ${badges.join(" ")}` : "";
}
