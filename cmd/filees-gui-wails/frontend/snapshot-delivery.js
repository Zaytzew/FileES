// One render/ACK in flight and one replaceable latest view. This is not a
// domain acknowledgement: failed rendering must not release the Go sender.
export function createSnapshotReceiver({render, acknowledge, onError}) {
  let pending = null;
  let running = false;
  let renderedRevision = -1;
  async function drain() {
    if (running) return;
    running = true;
    try {
      while (pending) {
        const snapshot = pending;
        pending = null;
        const revision = Number(snapshot.revision || 0);
        if (revision < renderedRevision) continue;
        render(snapshot);
        renderedRevision = revision;
        await acknowledge(revision);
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
    if (revision < renderedRevision || (pending && revision < Number(pending.revision || 0))) return;
    pending = snapshot;
    void drain();
  };
}
