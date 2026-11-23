// Provider readiness is not SVN connectivity or a transfer percentage.
export function anchorRuntimeMarkup(repo, t, escape, dateTime) {
  if (!repo.attached || repo.server_deleted || !repo.anchor_runtime) return "";
  const {phase, since, detail} = repo.anchor_runtime;
  if (phase === "ready") return "";
  const known = ["preparing", "connecting", "refreshing", "failed"].includes(phase);
  const waiting = phase === "connecting" && (detail === "waiting for Windows provider metadata" || detail?.startsWith("waiting for Windows provider metadata: "));
  const label = waiting ? "probeWait" : known ? phase : "unknown";
  const timestamp = since && Number.isFinite(Date.parse(since))
    ? ` ${escape(t("anchorRuntime.since", {time: dateTime(since)}))}` : "";
  const diagnostic = ["failed", "refreshing"].includes(phase) && detail
    ? `<details><summary>${escape(t("anchorRuntime.diagnostic"))}</summary><pre>${escape(detail)}</pre></details>` : "";
  const help = phase === "refreshing" ? "refreshingHelp" : phase === "failed" ? "failureHelp" : phase === "connecting" ? "connectingHelp" : "waitHelp";
  return `<div class="repo-problem" role="status"><strong>${escape(t(`anchorRuntime.${label}`))}</strong>${timestamp}<small>${escape(t(`anchorRuntime.${help}`))}</small>${diagnostic}</div>`;
}
