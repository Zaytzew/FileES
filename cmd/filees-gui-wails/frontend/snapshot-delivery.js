// One render/ACK in flight and one replaceable latest view. This is not a
// domain acknowledgement: failed rendering must not release the Go sender.
function applyClocks(last, patch) {
  if (!last?.connected || last.stale || last.revision !== patch.clock_base ||
      !Number.isSafeInteger(patch.revision) || patch.revision <= patch.clock_base ||
      !Number.isSafeInteger(patch.uptime_sec) || typeof patch.last_refresh !== "string" ||
      typeof patch.next_cycle_at !== "string" || !Array.isArray(patch.clocks)) return null;
  const next = {...last, revision: patch.revision, uptime_sec: patch.uptime_sec};
  for (const key of ["last_refresh", "next_cycle_at"]) {
    if (patch[key]) next[key] = patch[key]; else delete next[key];
  }
  const touched = new Set();
  for (const r of patch.clocks) {
    if (!r || !Number.isSafeInteger(r.index) || touched.has(r.index)) return null;
    const previous = last.repositories?.[r.index];
    const c = r.cycle;
    if (!previous || previous.id !== r.id || previous.server_id !== r.server_id || !c ||
        !Number.isSafeInteger(c.cycle_id) || c.cycle_id < 0 ||
        (previous.cycle?.phase ?? "") !== (c.phase ?? "")) return null;
    const cycle = {...previous.cycle, cycle_id: c.cycle_id};
    for (const key of ["last_tick_at", "next_tick_at"]) {
      if (c[key] !== undefined && typeof c[key] !== "string") return null;
      if (c[key]) cycle[key] = c[key]; else delete cycle[key];
    }
    if (!touched.size) next.repositories = last.repositories.slice();
    touched.add(r.index);
    next.repositories[r.index] = {...previous, cycle};
  }
  return next;
}

export function createSnapshotReceiver({render, renderClock = render, acknowledge, recover, onError, timeoutMs = 15000}) {
  let pending = null;
  let running = false;
  let last = null, retry = null, delay = 500;
  async function bounded(call) {
    if (!recover) return call;
    let timer;
    try {
      return await Promise.race([call, new Promise((_, reject) => {
        timer = setTimeout(() => {
          reject(new Error("view receipt or recovery timed out"));
          call?.cancel?.();
        }, timeoutMs);
      })]);
    } finally { clearTimeout(timer); }
  }
  async function restore(minimum) {
    const full = await bounded(recover());
    if (!full || "clock_base" in full || !Number.isSafeInteger(full.revision) ||
        full.revision < Math.max(minimum, last?.revision ?? -1)) throw new Error("stale full view");
    render(full);
    last = full;
    await bounded(acknowledge(full.revision));
  }
  async function drain() {
    if (running) return;
    running = true;
    try {
      while (pending || retry !== null) {
        if (retry !== null) {
          const minimum = retry;
          try {
            await restore(minimum);
            retry = null; delay = 500;
          } catch (error) {
            onError(error);
            await new Promise(resolve => setTimeout(resolve, delay));
            delay = Math.min(delay * 2, 10000);
          }
          continue;
        }
        const snapshot = pending;
        pending = null;
        const revision = Number(snapshot.revision || 0);
        if (revision < (last?.revision ?? -1)) continue;
        try {
          const delta = "clock_base" in snapshot;
          const next = delta ? applyClocks(last, snapshot) : snapshot;
          if (!next) throw new Error("clock view base mismatch");
          (delta ? renderClock : render)(next);
          last = next;
          await bounded(acknowledge(revision));
        } catch (error) {
          if (!recover) throw error;
          onError(error);
          retry = revision;
        }
      }
    } catch (error) {
      onError(error);
    } finally {
      running = false;
    }
  }
  return snapshot => {
    if (!snapshot) return;
    const revision = Number(snapshot.revision || 0);
    if (revision < (last?.revision ?? -1) || (pending && revision < Number(pending.revision || 0))) return;
    pending = snapshot;
    void drain();
  };
}
