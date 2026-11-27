# FileES native SVN client — explicit platform integration

## Windows case-shadow conflicts

`reconcile-case-shadow` is an offline, metadata-only primitive for a
tree conflict where one incoming filename is hidden by another local
spelling. Origin zero inspects the exact incoming add and the unoccupied
destination; it does not remove anything. A nonzero original revision
requires the WC to be at the receipted rename revision and both surviving
files to have distinct local identities. Reconciliation only drops the
old shadow metadata, which may already be gone after an interrupted reply.

The helper does not execute, authorize, or verify a remote rename. Its
caller must prove the remote receipt and apply the exact receipted
revision before invoking the metadata removal. It is not a general-purpose
resolve command, and has no path or byte fallback.

## Controlled automatic pull pause — 2026-10-27

`pull_pause_v1` is required before a pause-aware `update`, `checkout` or
`fetch-file`. The Go owner creates a private 37-byte mailbox: `0` followed
by a 36-byte random UUID. It passes its absolute path and exact token in
`FILEES_SVN_PULL_PAUSE` / `FILEES_SVN_PULL_TOKEN`, retaining the open file.
The RA context installs a libsvn cancellation callback, checks a regular
file of exactly 37 bytes and the token, and polls the open descriptor at
most every 50ms. Changing the first byte to `1` returns SVN_ERR_CANCELLED.
The descriptor remains bound if someone replaces the pathname.

Go removes these variables from inherited environments and sets them only
for opted-in pulls, never commit, commit recovery, cleanup or metadata
receipts. Parent metadata context remains live. After 2s of blocked I/O
the existing process owner terminates/reaps the helper and descendants;
its own stop is returned as deferred pull, not a network failure. Finished
files remain; ordinary SVN cleanup/update reconciles unfinished work before
publication. This is NOT byte-range resume or a receipt for partial bytes.
The mailbox is removed after the helper exits; no document content is stored.

## Private CFAPI work-queue replay — 2026-10-21

Windows `workqueue_projection_v1` requires the reviewed private runtime's
process-local callback. Only explicitly opted-in `cleanup`/`update` install
it, under the native WC writer. An actual `file-remove` item emits a bounded
`filees.svn-projection/v1` request (operation, sequence, root, relative path,
volume/FileID); the private parent pipe must acknowledge that exact request.
The connected provider, not this process, performs the physical projection.
After acknowledgement SVN retires its own work item; there is no second
pathname unlink, SQL mutation, remote delete, or permission shared by PID.

Metadata comes from `CfGetPlaceholderInfo`, not the Win32 reparse attribute
that Cloud Filter can virtualize. Ordinary/replaced public files, unknown
objects and recursive directory removals refuse. Missing files are already
handled. Nonrecursive public directory removals retain the CFAPI skeleton;
administrative `.svn/` operations keep ordinary SVN semantics. A later bound
remote-tree pass owns actual empty-directory projection, not Explorer's
remote deletion coordinator. No document content is read by this callback.

This is not an operator cleanup bypass: do not manually acknowledge requests.
The daemon requires current lifecycle/root/manifest, exact FileID, USN,
identity, size and zero resident/modified bytes. Its durable local-recovery
fence survives refusal/restart and is retried before the HEAD shortcut.
The virtual view is restored under the same service writer before clearing
that fence or allowing watcher checkpoints. Bound reprojection hints remain
until the regular HEAD observer confirms its generation. No alpha rollout or
native acceptance follows merely from the presence of this feature.

Single-file deletion preflight, 2026-10-19, base r2203 plus delta:
`local-file-delete --wc WC --phase preflight --url ROOT --uuid UUID
--base MANIFEST_REV --revision 0 SOURCE` requires the advertised
`local_file_delete_preflight_v1`. This offline phase returns the actual
`local_base_revision`, pristine `checksum_sha1` and private
`local_lock_token` (explicit null when absent). It reads no document bytes
and does not authorize deletion or observe a repository lock. Normal BASE,
root/URL/UUID, properties, ancestry, copies/moves/conflicts are checked;
a local token is permitted only in this read phase, never inspect/stage/
ack/verify. The coordinator must independently verify an older CFAPI pin,
conditional unlock ACK and completed OS action. A fully resident remote
identity additionally needs a SHA1/USN/FileID proof prepared outside the
delete callback; no automatic OS retry or forced hydration follows.

Internal remote-tree prerequisite, 2026-10-09, base r2039 plus delta:
`remote-tree-move --url ROOT --uuid UUID --revision N --operation-id UUID
--message TEXT -- SOURCE DESTINATION` advertises `remote_tree_move_bound_v1`.
It drives the public RA commit editor: one copyfrom at N and one deletion,
one revision, without a WC or fetching file bytes. UUID and canonical exact
repository root must match; HEAD must equal N before opening the editor.
Root/private/overlapping paths, an occupied destination or absent parent
refuse. Parents are opened once, depth-first. Server authz, hooks and locks
remain authoritative; no lock tokens are stolen or bypassed. The operation
does not grant a writer lease for any local WC.

`filees:commit-id` and the exact callback receipt support read-only outcome
inspection by `pkg/client/remote_tree.go`. Pre-editor failures carry
`filees.commit-not-sent`; failures after requesting an editor are uncertain,
even if abort_edit succeeds. Neither an absent response nor an absent marker
permits blind replay or proves a writer can no longer finish. The future
coordinator must durably record the intent, own its process/WC guards and
protect/reconcile local files before exposing the action to GUI/Explorer.
This optional primitive is not yet called by the daemon, CLI or GUI.

Internal effect inspection prerequisite, 2026-10-06, base r1938 plus delta:
`inspect-excluded --wc WC -- REL` advertises optional
`sparse_inspect_excluded_v1`. It reads exactly one committed file through
public `svn_client_info4`, with both revisions NULL and fetch_excluded TRUE.
No network, byte read, SQL, writer record or WC mutation. The receipt includes
WC/path, URL, repository root/UUID and revision. Only an exact excluded node
with normal schedule and no copy/move/conflict is `excluded`; missing ordinary
files and scheduled deletions are `not_excluded`. Unknown/new nodes refuse.
This is a metadata snapshot, not permission to replace any filesystem object.
An obstruction at the same path is preserved, even when SVN reports exclusion.
Since base r1940, the receipt also requires no covering SVN write lock before
and after the metadata read (`wc_idle: true`, optional feature
`sparse_inspect_excluded_idle_v1`). A failed file removal can already expose
excluded metadata while SVN still has a pending work item. That state refuses
inspection; the read never performs cleanup or releases SVN locks. The Go
adapter and private recovery require the newer proof and refuse older helpers.
Idle is a snapshot, not a reservation against later external SVN operations.
No status/CLI fallback.
Tests inspect the native CFAPI/SVN cycle, including a restored remote seed,
and a separate unavailable-repository fixture after discarding the mutation
receipt. This does not implement process-kill recovery or a release coordinator.

Internal exclusion prerequisite, 2026-10-06, base r1935 plus working delta:
`exclude-retained --wc WC --retained FILE -- REL` advertises optional
`sparse_exclude_retained_v1`. It excludes exactly one clean committed file
only with an equal, independent retained file outside WC. It verifies the
full working bytes against pristine, not only cached size/mtime. Local and
remote locks, properties/conflicts, missing evidence, special files and
EOL/keyword translation refuse. Windows admits ordinary local attributes
before READ guards which deny writers; the retained copy also denies delete.
On Windows, since base r1941 plus delta, mutation requires private runtime
feature `sparse_exclude_conditional_v1`, detected in the actually loaded WC
library. Unmodified runtime refuses before writer/WC mutation. The source
guard pins its verified identity while allowing the runtime to acquire DELETE
access. A durable conditional work item rechecks directory/file IDs and full
SHA-256 before each removal by handle, including cleanup after process death.
Full pristine comparison is repeated under the SVN write lock. This covers
ordinary single-link NTFS files, not translated files or redirected/network
paths. Unix retains the earlier primitive; equivalent fencing is not claimed.
The FileES writer lease does not fence arbitrary SVN. Wrapping stock exclusion
in deny-delete and swallowing the error is still prohibited: it can leave an
unconditional pending removal. Old SVN cleanup refuses the NEW private work
item; retain the modified runtime while it remains pending. Never erase the
work queue or locks as a workaround.
The operation preserves its backup and does not commit or create a CFAPI
placeholder. It is not an idempotent transaction; errors after mutation must
retain the backup for the future coordinator's inspection/recovery. No Go,
GUI or IPC entry calls it yet; normal update depth choices are unchanged.

The isolated builder is `packaging/windows/build-conditional-svn-runtime.ps1`.
It accepts only the reviewed 1.14.5 archive and a new workspace `tmp` output;
`native/subversion-filees/apply-runtime.cjs` checks upstream hashes/unique
anchors, then modifies the copied source. The existing SDK is never edited.
Staging requires modification source/transform notices for the optional ABI.
`FILEES_SVN_BUILD_RELEASE_PROBE=ON` builds a separate disposable probe for
cancel/process exit after the BASE transaction; it is OFF by default and not
staged. Native tests additionally require `FILEES_SVN_RELEASE_PROBE` and
`FILEES_SVN_UNMODIFIED_PROBE` (fresh helper with stock libraries).

Windows adapter checkpoint 2026-09-08, base r995 plus working delta:
`pkg/client/native_ra.go` routes managed-local info, checkout/update,
commit, lock/unlock, bounded log and CatTo when the existing Windows opt-in
is enabled. `svnfetch` uses CatTo for Windows distribution downloads.
Native errors never trigger a retry using CLI. Commit callback `null`
does not publish a foreign HEAD or consume a shout; lock outcomes are checked
per path, even at exit 0. The subsequent 2026-09-09 target-list checkpoint
removes the 512-target commit barrier without splitting transactions.

`commit --targets-stdin` reads UTF-8 paths terminated by NUL (including the
last path). It is mutually exclusive with argv targets. The entire stream
is validated before opening the WC or contacting the repository: at most
65536 paths and 16 MiB, no duplicates, invalid UTF-8, control characters,
empty records, traversal or metadata paths. EOF mid-record refuses. Stdin
is binary on Windows and does not depend on Windows command-line length.
The Go adapter always uses this mode after checking feature
`commit_targets_stdin_v1`; an older helper refuses before the commit.
No temporary response files or split transactions. The separate local/argv
path batches remain 512; this does not remove every possible argv limit.
Native Windows and OpenBSD acceptance: implementation notes (not distributed)

Update/checkout advertise and require `features: ["update_changes"]`.
Sparse checkout additionally requires `sparse_checkout_v1` and passes
`checkout --depth empty` through the native helper. It creates only the WC
root; selected children are fetched later. This transport ability does not
by itself attach an upload shelf or disable repository supervision.
Their receipt carries `changes: [{path, action}]` (plain A/U/D) alongside
`conflicts`; merged/conflicted work is not reported as a clean incoming edit.
Go passes these notifications to the existing received journal and conflict
reconciliation, without manufacturing CLI text. Older helpers are refused
before these mutations.

Integration checkpoint 2026-09-09 (r1019 base + working delta): URL info/HEAD,
remote lock observations and unmanaged pre-adoption checks now route through C
on Windows opt-in, as do provisioning/attachment/service-WC factories.
`info --inspect-wc` and offline `status --inspect-wc` never stamp ownership;
mutations still require the managed marker. Lifecycle validates URL and its
durable authority before creating that marker (also before resume cleanup).
Native checkout itself does not create it. Linux routing is unchanged.
Remote status returns separate local_lock/repos_lock and against_revision;
ConfirmLock requires matching local and remote tokens/owner/comment. Missing
evidence is an error, never a fabricated empty lock list.

The local status correction for an existing nested unversioned file verifies
its plain node and unversioned/ignored ancestor before returning its status.
Missing paths, unsafe targets and other WC errors still refuse.
Local argv batches now respect both 512 paths and a conservative 12000 UTF-16
unit budget; Windows refuses a complete command over 30000 units before launch.
Distribution downloads accept a separate explicit pinned SSH profile.
This is not complete CLI removal acceptance: DLL/MSI packaging and the
consolidated daemon/VM fault/lifecycle round remain release gates.
Evidence and remaining release gates: implementation notes (not distributed)

Documentation reconciliation: 2026-09-07, source r917. Native WC-local
verbs landed in r911; r913 fixed listing limits, batching and property/status
results. This describes source capabilities, not a new runtime acceptance.

Private client on the public Apache SVN 1.14 C API. Separate process: the
Go daemon does not use cgo. `filees-svn --version` lists implemented verbs.

`recover-commit --wc WC --url URL --commit-id UUID --revision R --targets-stdin`
advertises `recover_plain_add_v1`. It is a narrow local repair of a confirmed
plain nonempty file addition, not a retry of commit. Before update it verifies
WC URL and repository UUID, exact revision marker, changed-path A without copy history and absence
of both local and committed properties. All targets are admitted before any
update. Only a matching incoming text conflict may keep the working text;
existing/tree/property conflicts refuse. Update is depth-empty and pinned to
R; newer BASE is never downgraded. Final status/revision/checksum are checked.
The Windows Go adapter invokes this before the daemon acknowledges its original
publication snapshot. It does not change Unix routing or add a CLI fallback.
`writer_lease_v1` fences every native mutation of an existing WC with an OS
exclusive nonblocking lock on the stable `.svn/filees-native-writer-v1` file.
Marked commits persist their commit-id there before SVN mutation, and clear it
only on successful completion. The file is never replaced or unlinked; process
death releases the OS lock, not the durable provenance. No PID/age heuristic.
The Windows adapter requires this feature before creating a commit intent.

Recovery holds that same lock. Only a matching durable owner plus the exact
remote receipt and all target/identity admission checks permit cleanup of an
orphaned SVN lock/work queue, before pinned repair. Cleanup does not vacuum,
touch timestamps, remove DAV cache or include externals. A live native writer,
foreign/torn owner, or an unowned SVN lock refuses; ordinary mutators cannot
clear a pending owner. Read-only operations remain available. No blind retry.

Real Windows daemon+C crash -> automatic recovery without manual cleanup is
accepted for this plain-add shape, including preservation and later ordinary
publication of an edited generation. C tests also run natively on OpenBSD.
Other metadata shapes, simultaneous external edits and a crash during repair
remain gaps. The lease coordinates cooperating helpers, not arbitrary SVN
tools that bypass it or adversarial filesystem substitution. No power-loss
durability claim follows from process-kill tests. Evidence:
`implementation notes (not distributed)`; the preceding conditional
manual-cleanup result remains in `implementation notes (not distributed)`.

Linux and Windows now route all supported WC-local and RA operations through
`filees-svn` when selected. Distribution builds embed the helper and its complete
private library closure in the daemon (`native_svn_bundle`); an untagged developer
build can select it explicitly with `FILEES_NATIVE_SVN`. A native client refuses
CLI routing gaps. Linux self-update uses the same adapter as ordinary WC/history.

Linux packaging uses `packaging/linux/stage-native-runtime.py` after CMake:
DT_RPATH=$ORIGIN, measured transitive ELF dependencies, RPM/dpkg license texts,
source and binary hashes. glibc/loader and OpenSSH remain host dependencies.
Build releases on the oldest supported Linux image: copying libraries does not
make a Fedora-built ELF compatible with older glibc. The cache is immutable,
content-addressed and verified on startup. `bin/filees-svn` is a compatibility
entrypoint resolving the runtime from its sibling daemon; the service directly
uses the extracted helper. No global LD_LIBRARY_PATH is needed or exported to SSH.

Developer pair (no release archive, signature or publication):
`FILEES_BUILD_NATIVE_SVN=1 DIST=/absolute/new/dev-dir sh packaging/build-pair.sh`.
Linux native commands own a private process group; cancellation kills helper and
SSH descendants, with the existing bounded pipe drain. This does not prove a
remote mutation was rolled back: the commit intent/recovery contract still applies.
Evidence and scope: `implementation notes (not distributed)`.

`commit`, `lock` and `unlock` change server state, and three things about them
are deliberate.

**The message travels through `log_msg_func3`, not the revprop table.**
`svn_client_commit6` has no message parameter, and setting `svn:log` in
`revprop_table` is refused outright (`E195011`, "Standard properties can't be
set explicitly as revision properties"). Measured 2026-09-08: the first version
passed no message at all and every commit succeeded with an empty `svn:log` —
which would have silently emptied the Shouting Commit lane, because
announcements ride in exactly that property. `--revprop svn:log=…` is refused
so the message keeps one source.

**Lock and unlock report each path separately.** Subversion does not fail the
whole call when one path is refused: it notifies and carries on. A verb
reporting only its exit status would turn "somebody else holds this file" into
silence, which is the one thing a reservation must never be. The receipt is a
list of `{path, ok, error}`, and a contested lock comes back as a successful
process containing a failed path.

**Neither steals nor breaks.** Subversion offers both; the inventory in
`implementation notes (not distributed)` deliberately does not, and the register
records that force-lock did not become an accepted reservation-migration
mechanism by being inventoried. A capability the product has not accepted has
no business being one keystroke away in the binary that would make it one, so
`--steal` and `--break` are not implemented and are refused as unknown flags.

`commit` uses `svn_depth_empty` with `commit_as_operations`, meaning "these
paths and nothing else". A commit that quietly widened its own scope would
publish work the caller never listed — and FileES builds its batches
deliberately, filtering ignored files and withheld deletions on the way. The
revision comes from the commit callback rather than from a second question to
the server; the `filees:commit-id` marker still works for recognising a
revision after a lost acknowledgement.

An empty commit is not an error: Subversion produces no revision and the
receipt says `null`. The caller decides whether that was expected.

`checkout` and `update` are remote and write to a working copy. Two things
about them are load-bearing.

**Conflicts are reported structurally**, taken from Subversion's notifications
rather than from its printed lines. `pkg/commit/reconcile.go` consumes the
structured native receipt; its text parser remains only for the CLI backend.
Native conflict handling does not depend on Subversion's wording or locale.

**`--force` on checkout is not a convenience.** Measured 2026-09-08 against an
unversioned file colliding with a repository path — the shape FileES meets
whenever the owner points it at a folder that already holds work:

| | without `--force` | with `--force` |
|---|---|---|
| result | `ok`, path becomes a **tree conflict** (`svn status` `D     C`) | `ok`, no conflict |
| the file | broken from the first second | plain local modification (`M`) |
| owner's bytes | kept | kept |

Both keep the bytes, so a check that only compares content cannot tell them
apart. That is why `pkg/client` always passes `--force`, and why removing it
would look harmless right up to the first import.

`update` uses `svn_depth_unknown` for a whole-tree update — "respect what each
directory already records", not "infinity". Passing infinity would quietly
deepen a sparse checkout, turning an update into a download nobody asked for.
Depth is never sticky here: this verb reports history, it does not redefine
what the working copy is.

`checkout` cannot stand on the `.filees` marker, since there is no working copy
yet. It requires an absolute destination with no symlink in its parent chain,
and refuses a destination that is already a working copy — that is a different
operation with a different failure mode, and the caller chooses between them
rather than discovering which one it got.

`log` answers one question with different fields, replacing three CLI
invocations: the shout inbox reads revision and message, the commit-receipt
lookup reads a named revprop (`--revprop`), and move-result recovery reads
changed paths with copyfrom (`--changed-paths`). The target is either `--url`
or `--wc WC -- REL`, exactly one of them, and `--revision A[:B]` is required —
a log with no bound is a way to ask for the whole repository by accident.
Entries are collected before anything is printed, because this protocol
promises one JSON document per invocation and a truncated one is worse than a
late one; bound the size with `--limit`.

Only the three standard revprops plus those named with `--revprop` are
requested. Passing NULL would fetch every revprop the repository holds, which
is somebody else's data.

`cat` is the first remote verb, and the first with no working copy at all. It
writes one repository file to an absolute `--out`, optionally at `--revision`,
and reports the byte count. Two decisions are worth knowing:

- **Keywords are not expanded**, unlike the CLI default. Expansion substitutes
  the URL and revision into the bytes, so the same committed file would differ
  depending on where it was fetched from; this verb carries release material
  verified by signature, and a signature over context-dependent bytes verifies
  nothing. Verified 2026-09-08 against the production server: the output is
  byte-for-byte identical to `svn cat` for real material.
- **It never overwrites, and never leaves a partial.** The download lands on a
  `.part` sibling opened exclusively and is renamed only after the stream
  closes, so an interrupted self-update leaves nothing that looks finished. A
  failed fetch removes the partial, or the next attempt would fail on the
  exclusive open instead of on the real reason.

Since it has no `.filees` marker to stand on, its guard is different in kind:
the target must be a URL and nothing else, and `--out` must be absolute with no
symlink anywhere in its parent chain.

Not routed by the Go adapter yet; `internal/serverinstall/svnfetch` still calls
the CLI and buffers the whole file in memory.

`list` and `fetch-file` are the history reads for Wehikuł czasu
(`implementation notes (not distributed)`), added 2026-09-15:

```
filees-svn list       --url URL --revision N
filees-svn fetch-file --url URL --revision N --out PATH
```

- **The revision is mandatory and is also the peg.** An omitted revision would
  quietly mean HEAD, which answers the wrong question for history. As the peg,
  it makes a name mean the object that lived there in that revision, so
  folders a reorganisation removed stay listable and readable.
- `list` (`svn_client_list4`, immediates) returns entries sorted by name with
  kind, size for files, last changing revision, its date and `last_author`,
  and refuses a URL that is not a directory.
- `fetch-file` returns the **repository bytes**, which `cat` cannot: with
  keyword expansion off, `svn_client_cat3` still translates line endings for
  any file carrying `svn:eol-style` (libsvn_client/cat.c, 1.14.5, lines
  264-307), and `svn_client_export5` does too. `fetch-file` uses
  `svn_ra_get_file`, which is why the main target now links `libsvn_ra`. It
  shares `cat`'s `.part` and never-overwrite rules, and refuses a path absent in
  that revision, a directory, and an `svn:special` node until the concept
  settles the export policy for special nodes.
- `log --revision` also takes a dated revision, `{2026-09-12T10:00:00.000000Z}`
  or `{…}:0`: the newest revision not later than that moment, resolved by the
  repository. Only SVN's own UTC timestamp form is accepted, so there is no
  local-time ambiguity; a range splits after the closing brace, because the
  timestamp has colons of its own. Wehikuł czasu uses `log {moment}:0 --limit 1`
  to turn a moment into a revision without paging the log.
- Tree export uses one process and one RA session per step, because composing
  `list` and `fetch-file` per file costs an SSH handshake per file:

  ```text
  filees-svn list-tree  --url URL --revision N --out FILE
  filees-svn fetch-tree --url ROOT --revision N --dest DIR --manifest-stdin
  ```

  `list-tree` (`svn_client_list4`, depth infinity, externals not followed)
  writes the plan to `FILE` as one JSON object per line, `{"path","kind"}`
  plus `size` for files, because a whole repository does not fit the
  adapter's bounded stdout; stdout carries only the receipt with `dirs`,
  `files` and `bytes`. It refuses a file target and an existing `--out`.
  `fetch-tree` reads NUL-terminated (repository path, local path) pairs from
  stdin. Local paths pass the working-copy target guard and may not repeat;
  the destination and every ancestor must be real directories; each file goes
  through an exclusive `.part` and is never replaced. Local names are the
  daemon's choice (portable names, Windows collisions such as `a(A).txt`).
  An `svn:special` node is removed again and listed under `skipped` with reason
  `special`: the owner's rule is to fetch the rest and say what was left out.
- Advertised by `verbs` as `history_list_v1`, `history_raw_file_v1`,
  `history_dated_log_v1` and `history_tree_v1`. Routed by `pkg/client/history.go` (`HistoryReader`)
  and served to the GUI through `repo.history_*` IPC commands.

`info` is implemented in the helper but **not yet routed** by the Go adapter.
Its two callers need deciding first: `Revision()` accepts a URL as well as a
working-copy path (client.go:666), and `VerifyCommittedMove` asks for
`dst@BASE` (native_move.go:133) while verifying a commit receipt - a path
where a semantic change deserves its own step. The verb answers only about the
working copy and never contacts the repository: `svn_client_info4` takes its
local branch solely when peg and revision are both NULL or unspecified
(libsvn_client/info.c:353), so WORKING and BASE - the obvious translations of
the CLI's `@BASE` - would silently open an RA session instead. RA verbs (checkout, update, commit, lock,
log, cat) remain on CLI until implemented here. Windows build recipe:
[WINDOWS.md](WINDOWS.md). Native acceptance on Windows is still deferred.

## Contract and trust boundary

`filees-svn record-move --wc WC OLD_REL NEW_REL` records an already
physically moved regular file using `svn_client_move7(metadata_only=TRUE)`.
It does not move user bytes, commit, connect to a server, acquire locks,
infer identity from content, edit wc.db directly, or expose arbitrary SVN
arguments. Additional bounded WC-local verbs are described above. The WC root must be exact and contain a regular `.filees` directory.
This is an accidental-use guard, not authentication.

Relative paths must be canonical and inside the WC; symlinks, metadata
aliases, special files, replacements, switched/conflicted files and
cross-WC moves are rejected. Missing source ancestors are allowed without
recreating them. A source must be a committed missing file, and destination
an unversioned regular file. Destination parents must already be scheduled
or versioned; the daemon adds new parents non-recursively.

Success JSON schema `filees.native-svn/v1` has `ok:true` and state
`scheduled`, or `already_scheduled` only for an exact, reciprocal
SVN moved-from/moved-to pair. Plain delete/add is not accepted as a receipt.
Failure returns nonzero and `ok:false, errors:[{code,message}]` containing
Apache/APR numeric errors. The adapter validates success receipts and caps execution at 30 seconds.
Record-move output and stderr are limited to 64 KiB; WC-local JSON stdout
allows 8 MiB after r913, with path batches of 512. On failure the current
Go adapter embeds errors[] as text rather than preserving typed SVN/APR
codes (M46). Structured classification in the existing errcat and retaining
unknown diagnostics through GUI are still open.
This process protocol is not the GUI IPC or the final i18n error catalog.

## Daemon integration and recovery

Linux and Windows opt in with the absolute `FILEES_NATIVE_SVN` executable
path. A missing executable while enabled is an error, not feature
auto-disable. The main repository factory passes the adapter into the
existing pipeline. Extra WC-local verbs are ignored on Linux even when
the helper binary contains them.

- The watcher persists Linux device/inode/birth-time identity, accepts only
  unique regular-file matches with one hard link, and detects edited moves
  independently of equal bytes. Missing/ambiguous identity holds publication.
  Known different identities do not assert continuity.
- Pending move intent is saved before native mutation, and scheduling state
  after it, using the existing commit cache. Without durable cache no move.
- A service mutex serializes event acceptance, poll/update and publication;
  the adapter shares the existing CLI operation mutex.
- Existing publication/passport locking still applies. If SVN acquires a
  lock for a missing source but fails its chmod, success requires matching
  local AND server tokens and the exact requested comment, not a force retry.
- Normal commit records copyfrom and source deletion together. Existing
  properties and first-committer continuity survive. Empty old directory
  deletion is deferred until contained file moves have committed.
- Restart after a lost native reply recognizes the exact scheduled pair.
  Lost commit acknowledgement requires actual committed copyfrom/delete
  history, not just a clean status. Inconclusive history holds the intent.
- An unscheduled rename chain can collapse to its original source. A further
  rename after scheduling is held for review; no half-chain publication.
  A genuinely unpublished file becomes a new addition only after SVN status
  confirms no source object. A stale Added cache entry cannot erase ancestry.

No error or ambiguity falls back to delete/add in the enabled path.
There is no automatic revert, rollback or force takeover. The only automatic
cleanup is the receipt/provenance-gated recovery described above.
Concurrent external WC writers and adversarial filesystem substitution are
not protected by the native lease; this is not a security boundary.
Whole-directory identity is not implemented: contained files may move
individually, but directory-object continuity is not claimed.

## Build and tests

Build tools belong on the developer host: coherent SVN 1.14/APR headers
and libraries, C compiler and CMake >= 3.18. Nothing is downloaded or
installed by the build scripts.

```sh
DIST=/tmp/filees-native-build sh packaging/build-native-svn.sh
FILEES_SVN_PROBE=/tmp/filees-native-build/filees-svn \
  go test -race -count=1 -buildvcs=false -tags=native_svn_probe \
  ./native/filees-svn ./pkg/client ./pkg/commit ./pkg/watcher
```

The historical `FILEES_SVN_PROBE` variable and `native_svn_probe` tag
select disposable harnesses only; they do not enable the daemon.
The C harness keeps `--disposable-wc` with `.filees-native-probe` marker.
Real integration tests use `--wc` on temporary FileES WCs and real SVN.

For a private SDK set `FILEES_CMAKE`, `SVN_INCLUDE_DIR`,
`APR_INCLUDE_DIR`, `SVN_CLIENT_LIBRARY`, `SVN_WC_LIBRARY`,
`SVN_SUBR_LIBRARY`, `APR_LIBRARY` to coherent absolute paths.
Use `FILEES_BUILD_NATIVE_SVN=1` with `packaging/build-pair.sh` to
also build the helper; ordinary builds/installers are unchanged.
Runtime still needs the matching SVN/APR shared-library dependency closure.

Windows preparation is a recipe, NOT acceptance: configure the same
CMake source with a coherent x64 SVN/APR SDK, build the wide-argument entry
point and place matching DLLs beside `filees-svn.exe`. Set
`FILEES_PROBE_SVN` and `FILEES_PROBE_SVNADMIN` for a separate CLI if
needed, then run `./native/filees-svn` with the same tag and native binary.
Symlink fixture capability is required. Linux-only integration tests do not
substitute for Windows Unicode, case-only moves, long paths or DLL testing.
The current daemon ignores opt-in on platforms other than Linux and Windows.

## Rollout and withdrawal

Deploy daemon, GUI and helper as the desktop user; retain the previous pair.
Enable the explicit path in a user-service drop-in, then restart normally.
Observe `native-move scheduled/already_scheduled` logs and queue progress.
A successful lab smoke starts observation under workload, not proof of
long-term reliability or acceptance of every application save pattern.

Before disabling/removing the helper, drain or explicitly reconcile native
pending intents and check SVN status. The new daemon holds native intents
if the helper is disabled; reverting blindly to an older daemon loses that
guard. Do not use delete/add, revert or cache deletion as a rollback shortcut.

Remaining gates: sustained Linux workload, abrupt kill during library
mutation, external-writer races/TOCTOU, unsupported filesystem identity,
scheduled rename-chain recovery UI, Windows native integration and runtime
packaging/licensing, oldest supported Linux runtime. Broker path-owner transport is implemented separately in r910; its rollout
and full group autolock remain open.

The isolated historical result remains in
the r896 report (implementation notes, not distributed).
Linux r898 deployment and first real two-realm move are recorded in
the live report (implementation notes, not distributed).
API: [Apache SVN move7](https://subversion.apache.org/docs/api/1.14/group__Move.html).

### CFAPI release refusal before the BASE transition (2026-10-09)

A durable `exclude_requested` may precede a native admission failure and
leave a normal BASE with no pending work. `resume-bound` still refuses that
case: it only executes an exact durable private item. The coordinator may
instead re-admit the saved ordinary object after independently checking the
recorded BASE, identity and complete source/retained bytes. This requires
`sparse_exclude_idle_bound_v1`, advertised only with the new private runtime
export. The BASE transaction refuses a pre-existing WORK_QUEUE atomically;
all existing write-lock, source-handle, pristine and repository checks remain.
Older runtimes refuse this recovery rather than attempting generic cleanup.
Alpha packaging requires the new receipt. No new release record format.

The opt-in `TestIdleBoundExclusionRefusesExistingQueue` uses
`FILEES_TEST_SQLITE` to create foreign work only in a disposable test WC and
verifies both queue/BASE and original/retained bytes remain unchanged.

### Copied-tree merge into CFAPI (2026-10-13, base r2130 + WC)

`unschedule-add` / `unschedule_plain_add_v1` is a narrowly scoped local
metadata repair, not generic revert or commit recovery. Under the existing
writer guard it preflights every selected node: same WC, plain addition,
no valid BASE revision, copy/move ancestry or conflict, ordinary local node
and parents. Selected children precede parents. `svn_client_revert4` uses
depth-empty, metadata-only and added-keep-local; no recursive or CLI fallback.
Unselected scheduled children may cause SVN to refuse, and local metadata
may already be partially changed; callers must re-read status on retry.
This operation never removes local bytes or retires a durable commit intent.

The daemon requires this feature before repairing earlier mistaken adds,
with at most 512 exact paths per repair selection. Ship the rebuilt helper
and daemon together, including the usual native runtime trust manifest.
An older helper refuses before repair. Existing `sparse_adopt_v1` then adopts
directories depth-empty and files at the lifecycle-bound manifest revision,
preserving copied bytes and leaving unselected remote files off disk.
Different local bytes become modifications; genuine new paths remain adds.
Concurrent remote changes still face ordinary SVN conflict checks, never
an automatic switch to HEAD. An existing uncertain HOLD must first pass
the separate, explicit no-effect recovery contract below.

### Bounded copied-tree adoption (2026-10-15, base r2153 + WC)

`sparse_adopt_batch_v1` adds `update --adopt-batch` for 1–16 explicit
targets at one positive pinned revision and one sticky depth (empty or
infinity). The existing native writer/context surrounds the whole call;
every target must return that exact revision. Ordinary conflict and local
byte preservation checks still apply. It is not an atomic multi-target
transaction: a failed/cancelled batch may leave completed metadata, so the
daemon re-reads status before resuming rather than replaying blindly.

The daemon lists the pinned metadata tree once, prepares parents first,
and batches only equal depths. Directories remain depth-empty, leaving
remote children unhydrated. Feature preflight precedes unscheduling plain
adds. Ship the helper and daemon together. Progress counts only successful
batch receipts; planning is separate, and counters clear on every exit.
This does not promise one SSH session for all native update targets.

### Recovery owner consistency (2026-09-28)

Optional `idle_writer_info_v1`: `info --wc <root> --idle-writer` inspects
the same durable writer under the same nonblocking native lease. An owner
is returned intact, without entries. With an empty record it also reports
the local root's ordinary info in that process; missing entries prove no
revision. No network, release, change to WC contents or cross-poll cache.
Ordinary info and older runtimes keep their existing semantics.

Optional `idle_writer_batch_v1`: `idle-writer-batch -- ABS_WC ABS_WC ...`
performs the identical managed-root inspection for 2–8 roots, in order. The
outer receipt contains `rows`, each with the exact argv spelling in `wc` and
a complete single-WC success or failure in `info`. The outer success is
not evidence for any individual root. Each lease ends before the next one.
Windows combines concurrent callers only; it does not cache results or mix
remote operations, and old images continue to use ordinary single-WC info.

`writer-inspect` / `writer_inspect_v1` returns `commit_id` under the existing
nonblocking OS lease without clearing the durable owner. A busy or malformed
record refuses. Desktop commit/recovery requires this feature in the selected
native runtime; ship the daemon and rebuilt helper together. A CLI client has
no native record. Unsupported writer release is an error, never permission to
retire the daemon intent. `commit-not-sent` is emitted only after successful
fence clearing, and the daemon verifies that the record is empty.

The desktop retains one previous completed transaction before replacing the
current transaction. A mismatched owner can be retired only with its own
matching WC/repository record and a first_revision the server has not reached,
then exact-owner native release and a second HEAD check. The newer intent's
baseline or absence of a log marker cannot substitute for that proof. Legacy
installations without the previous record retain HOLD; recover the original
record from an operator backup for inspection, never manufacture its baseline.
