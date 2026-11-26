/* Shared FileES native SVN helper. WC-local verbs plus metadata-only move. */
#ifndef FILEES_SVN_H
#define FILEES_SVN_H

#include <apr_file_info.h>
#include <apr_file_io.h>
#include <apr_pools.h>
#include <apr_tables.h>
#include <svn_client.h>
#include <svn_error.h>
#include <svn_types.h>
#include <svn_wc.h>

#define FILEES_SVN_MARKER ".filees-native-probe"
#define FILEES_SVN_SCHEMA "filees.native-svn/v1"
/* argv/local batches stay bounded. Atomic commits use bounded stdin instead. */
#define FILEES_SVN_MAX_PATHS 512
#define FILEES_SVN_MAX_TARGETS 65536
#define FILEES_SVN_TARGET_BYTES (16 * 1024 * 1024)

svn_error_t *filees_refuse(const char *message);
void filees_json_string(const char *s);
int filees_failure(svn_error_t *err);
svn_error_t *filees_pull_pause_attach(svn_client_ctx_t *ctx, apr_pool_t *pool);
int filees_safe_relative(const char *path);
const char *filees_status_kind(enum svn_wc_status_kind kind);
const char *filees_node_kind(svn_node_kind_t kind);
svn_error_t *filees_writer_open(apr_file_t **file, const char **pending,
                                 const char *wc, apr_pool_t *pool);
svn_error_t *filees_writer_set(apr_file_t *file, const char *marker, apr_pool_t *pool);
svn_error_t *filees_writer_guard(const char *wc, apr_pool_t *pool);
int filees_projection_available(void);
svn_error_t *filees_projection_configure(const char *token);
svn_error_t *filees_projection_begin(const char *root, apr_pool_t *pool);

/* Exact WC root. live requires .filees; disposable requires the probe marker. */
/* Read-only pre-adoption inspection must not create/require a FileES marker. */
svn_error_t *filees_inspect_wc(const char **wc_abspath, svn_client_ctx_t **ctx,
                               const char *wc_arg, apr_pool_t *pool);
svn_error_t *filees_require_wc(const char **wc_abspath, svn_client_ctx_t **ctx,
                               const char *wc_arg, svn_boolean_t live,
                               apr_pool_t *pool);
svn_error_t *filees_plain_node(const char *path, apr_filetype_e wanted,
                               svn_boolean_t missing, apr_pool_t *pool);
svn_error_t *filees_relpath(const char **rel, const char *wc,
                            const char *abspath, apr_pool_t *pool);
svn_error_t *filees_abs_paths(apr_array_header_t **out, const char *wc,
                              const char **rels, int nrels, apr_pool_t *pool);

svn_error_t *filees_record_move(const char *wc_arg, const char *old_rel,
                                const char *new_rel, svn_boolean_t live,
                                const char **state, apr_pool_t *pool);
/* Metadata-only undo of a scheduled, uncommitted move whose destination left
 * the disk before the commit carried it. Never touches files or the server. */
svn_error_t *filees_unschedule_move(const char *wc_arg, const char *old_rel,
                                    const char *new_rel, svn_boolean_t live,
                                    const char **state, apr_pool_t *pool);

/* Plain uncommitted adds only, complete preflight, metadata-only revert.
 * No bytes, BASE files, copied/moved ancestry or remote transactions touched. */
svn_error_t *filees_unschedule_plain_adds(const char *wc_arg, svn_boolean_t live,
    const char **rels, int n, apr_pool_t *pool);

#ifdef _WIN32
/* Inspect the exact incoming add; reconcile only after a verified rename
 * receipt and a pinned update. Never acts on the physical pathname alias. */
svn_error_t *filees_reconcile_case_shadow(const char *wc, svn_boolean_t live,
    const char *url, const char *uuid, svn_revnum_t *origin, svn_revnum_t revision,
    svn_boolean_t inspect,
    const char *src, const char *peer, const char *dst, apr_pool_t *pool);
#endif

/* Unchanged received directory, or exact same-path incoming-delete conflict;
 * no resident descendants, local schedules or properties. Metadata-only.
 * Caller supplies bound remote absence and pins the physical directory. */
svn_error_t *filees_reconcile_empty_incoming_delete(const char *wc, svn_boolean_t live,
    const char *url, const char *uuid, svn_revnum_t revision, const char *rel,
    apr_pool_t *pool);

/* Offline tree metadata phases; exact remote receipt and physical object pins
 * are coordinator preconditions, NOT implied by a helper success. */
svn_error_t *filees_local_tree(const char *phase, const char *wc, svn_boolean_t live,
    const char *root, const char *uuid, svn_revnum_t base, svn_revnum_t revision,
    const char *source, const char *destination, apr_pool_t *pool);

/* One-file metadata acknowledgement; no fetch, content reads or filesystem
 * deletion. Remote receipt, completion and writer fence belong to caller. */
svn_error_t *filees_local_file_delete(const char *phase, const char *wc, svn_boolean_t live,
    const char *root, const char *uuid, svn_revnum_t base, svn_revnum_t revision,
    const char *source, apr_pool_t *pool);

/* Remote verbs. No working copy, no .filees marker; see ra.c for the guard. */
svn_error_t *filees_remote_tree_move(const char *root, const char *uuid,
    svn_revnum_t base, const char *marker, const char *message,
    const char *source, const char *destination, apr_pool_t *pool);
svn_error_t *filees_remote_file_delete(const char *root, const char *uuid,
    svn_revnum_t base, const char *marker, const char *message,
    const char *source, apr_pool_t *pool);
svn_error_t *filees_ra_ctx(svn_client_ctx_t **ctx, apr_pool_t *pool);
svn_error_t *filees_ra_ctx_auth(svn_client_ctx_t *ctx, apr_pool_t *pool);
svn_error_t *filees_ra_target(const char **canonical, const char *url,
                              apr_pool_t *pool);
svn_error_t *filees_ra_cat(const char *url, const char *out_path,
                           svn_revnum_t revision, apr_pool_t *pool);
svn_error_t *filees_ra_checkout(const char *url, const char *wc,
                                svn_revnum_t revision, svn_boolean_t force,
                                svn_depth_t depth,
                                apr_pool_t *pool);
svn_error_t *filees_ra_update(const char *wc, svn_boolean_t live,
                              const char **rels, int n, svn_depth_t depth,
                              svn_boolean_t depth_is_sticky,
                              svn_revnum_t revision, svn_boolean_t make_parents,
                              svn_boolean_t adopt, apr_pool_t *pool);
/* One clean file with a verified retained copy outside WC. No backup retirement. */
svn_error_t *filees_exclude_retained(const char *wc, const char *retained,
                                    const char *rel, apr_pool_t *pool);
/* Offline WC metadata only; not permission to replace a path or retire bytes. */
svn_error_t *filees_inspect_excluded(const char *wc, const char *rel, apr_pool_t *pool);
int filees_conditional_exclusion_available(void);
int filees_bound_exclusion_available(void);
int filees_idle_bound_exclusion_available(void);
int filees_bound_resume_available(void);
svn_error_t *filees_resume_bound(const char *wc, const char *retained, const char *rel,
    const char *source_id, svn_revnum_t revision, const char *uuid, const char *url, apr_pool_t *pool);
svn_error_t *filees_exclude_bound(const char *wc, const char *retained, const char *rel,
    const char *source_id, svn_revnum_t revision, const char *uuid, const char *url, apr_pool_t *pool);
/* commit --progress: stream per-file and byte progress on stderr. */
void filees_ra_commit_progress(svn_boolean_t enabled);
svn_error_t *filees_ra_commit(const char *wc, svn_boolean_t live,
                              const char **rels, int n, const char *message,
                              svn_boolean_t keep_locks, const char **revprops,
                              int nrevprops, apr_pool_t *pool);
svn_error_t *filees_ra_lock(const char *wc, svn_boolean_t live,
                            const char **rels, int n, const char *comment,
                            apr_pool_t *pool);
/* First message of a commit failure that sent nothing to the server. */
#define FILEES_COMMIT_NOT_SENT "filees.commit-not-sent"
svn_error_t *filees_writer_inspect(const char *wc, svn_boolean_t live, apr_pool_t *pool);
svn_error_t *filees_writer_release(const char *wc, svn_boolean_t live,
                                   const char *marker, apr_pool_t *pool);
svn_error_t *filees_recover_commit(const char *wc, svn_boolean_t live,
                                   const char *url, const char *marker,
                                   svn_revnum_t revision, const char **rels,
                                   int n, apr_pool_t *pool);
svn_error_t *filees_ra_unlock(const char *wc, svn_boolean_t live,
                              const char **rels, int n, apr_pool_t *pool);
svn_error_t *filees_ra_unlock_token(const char *wc, svn_boolean_t live,
                                    const char *rel, const char *token, apr_pool_t *pool);
svn_error_t *filees_log(svn_client_ctx_t *ctx, const char *target,
                        const svn_opt_revision_t *peg,
                        const svn_opt_revision_t *start,
                        const svn_opt_revision_t *end, int limit,
                        svn_boolean_t changed_paths, const char **revprops,
                        int nrevprops, apr_pool_t *pool);

/* History reads for Wehikuł czasu; see history.c. Always an explicit revision,
 * which is also the peg, so paths gone from HEAD stay reachable. */
svn_error_t *filees_history_list(const char *url, svn_revnum_t revision,
                                 apr_pool_t *pool);
svn_error_t *filees_history_list_tree(const char *url, const char *out_path,
                                      svn_revnum_t revision, apr_pool_t *pool);
/* pairs holds npairs (repository path, local path) entries, 2 * npairs strings. */
svn_error_t *filees_history_fetch_tree(const char *url, const char *dest,
                                       svn_revnum_t revision, const char **pairs,
                                       int npairs, apr_pool_t *pool);
svn_error_t *filees_history_fetch_file(const char *url, const char *out_path,
                                       svn_revnum_t revision, apr_pool_t *pool);

svn_error_t *filees_wc_add(const char *wc, svn_boolean_t live,
                           const char **rels, int n, apr_pool_t *pool);
svn_error_t *filees_wc_delete(const char *wc, svn_boolean_t live,
                              const char **rels, int n, apr_pool_t *pool);
svn_error_t *filees_wc_status(const char *wc, svn_boolean_t live,
                              const char **rels, int n, svn_depth_t depth,
                              svn_boolean_t remote, svn_boolean_t inspect,
                              svn_boolean_t inventory, apr_pool_t *pool);
svn_error_t *filees_info(const char *url, const char *wc, svn_boolean_t live,
                            svn_boolean_t inspect, svn_boolean_t idle_writer,
                            const char **rels, int n, apr_pool_t *pool);
svn_error_t *filees_wc_propset(const char *wc, svn_boolean_t live,
                               const char *name, const char *value,
                               const char **rels, int n, apr_pool_t *pool);
svn_error_t *filees_wc_propdel(const char *wc, svn_boolean_t live,
                               const char *name, const char **rels, int n,
                               apr_pool_t *pool);
svn_error_t *filees_wc_propget(const char *wc, svn_boolean_t live,
                               const char *name, const char **rels, int n,
                               svn_boolean_t recursive, apr_pool_t *pool);
svn_error_t *filees_wc_cleanup(const char *wc, svn_boolean_t live,
                               apr_pool_t *pool);
svn_error_t *filees_wc_revert(const char *wc, svn_boolean_t live,
                              const char **rels, int n, apr_pool_t *pool);
svn_error_t *filees_wc_resolve(const char *wc, svn_boolean_t live,
                               const char **rels, int n,
                               svn_wc_conflict_choice_t choice, apr_pool_t *pool);

#endif
