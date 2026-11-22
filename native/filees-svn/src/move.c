#include "filees_svn.h"

#include <string.h>

#include <apr_strings.h>
#include <svn_dirent_uri.h>
#include <svn_props.h>
#include <svn_path.h>
#include <svn_pools.h>
#ifdef _WIN32
#include <windows.h>
#endif

struct observation {
    const char *path;
    apr_pool_t *pool;
    svn_client_status_t *status;
};
static svn_error_t *read_status(svn_client_status_t **status, const char *path,
    svn_client_ctx_t *ctx, apr_pool_t *pool);

struct empty_delete {
    const char *wc, *target, *url, *uuid;
    const svn_client_info2_t *info;
    svn_client_ctx_t *ctx;
    apr_pool_t *pool;
    int count, root_seen, root_conflict;
};

static svn_error_t *empty_delete_info(void *baton, const char *path,
    const svn_client_info2_t *info, apr_pool_t *pool)
{
    struct empty_delete *b = baton;
    (void)path; (void)pool;
    if (b->info) return filees_refuse("incoming delete returned multiple exact nodes");
    b->info = svn_client_info2_dup(info, b->pool);
    return SVN_NO_ERROR;
}

static svn_error_t *empty_delete_status(void *baton, const char *path,
    const svn_client_status_t *s, apr_pool_t *pool)
{
    struct empty_delete *b = baton;
    apr_finfo_t info;
    apr_status_t err;
    const char *rel = svn_dirent_skip_ancestor(b->target, s->local_abspath);
    (void)path;
    if (!rel || ++b->count > 100000 || !s->versioned || s->switched ||
        s->file_external || s->moved_from_abspath || s->moved_to_abspath ||
        (s->prop_status != svn_wc_status_none && s->prop_status != svn_wc_status_normal))
        return filees_refuse("incoming directory contains unrelated or modified metadata");
    if (!*rel) {
        b->root_seen++;
        if (s->kind != svn_node_dir ||
            (b->root_conflict && (s->node_status != svn_wc_status_added || !s->copied || !s->conflicted)) ||
            (!b->root_conflict && (s->conflicted || s->copied ||
                (s->node_status != svn_wc_status_missing && s->node_status != svn_wc_status_normal))))
            return filees_refuse("expected an unchanged received directory or its incoming delete conflict");
        return SVN_NO_ERROR;
    }
    if (s->conflicted || s->node_status != svn_wc_status_missing)
        return filees_refuse("incoming directory has a surviving or changed descendant");
    {
        struct empty_delete child;
        const svn_wc_info_t *w;
        const char *wc_rel = svn_dirent_skip_ancestor(b->wc, s->local_abspath);
        memset(&child, 0, sizeof child);
        child.pool = b->pool;
        SVN_ERR(svn_client_info4(s->local_abspath, NULL, NULL, svn_depth_empty,
            TRUE, TRUE, FALSE, NULL, empty_delete_info, &child, b->ctx, pool));
        w = child.info ? child.info->wc_info : NULL;
        if (!w || !wc_rel || w->schedule != svn_wc_schedule_normal ||
            w->moved_from_abspath || w->moved_to_abspath ||
            !child.info->URL || strcmp(child.info->URL, svn_path_url_add_component2(b->url, wc_rel, pool)) ||
            !child.info->repos_UUID || strcmp(child.info->repos_UUID, b->uuid))
            return filees_refuse("incoming directory contains an independently scheduled descendant");
    }
    err = apr_stat(&info, s->local_abspath, APR_FINFO_TYPE | APR_FINFO_LINK, pool);
    if (!APR_STATUS_IS_ENOENT(err) && !APR_STATUS_IS_ENOTDIR(err))
        return filees_refuse("incoming directory descendant is still present or unknown");
    return SVN_NO_ERROR;
}

/* SVN 1.14 exposes metadata-only removal (destroy_wf=FALSE) through its public
 * compatibility API. Keep this exception local to the reconcilers; the rest of
 * the helper must still build with -Werror, including deprecations. */
#if defined(__GNUC__)
#pragma GCC diagnostic push
#pragma GCC diagnostic ignored "-Wdeprecated-declarations"
#endif

#ifdef _WIN32
static const WCHAR *case_wide(const char *p, apr_pool_t *pool)
{
    int n = MultiByteToWideChar(CP_UTF8, MB_ERR_INVALID_CHARS, p, -1, NULL, 0);
    WCHAR *w;
    if (!n) return NULL;
    w = apr_palloc(pool, (size_t)n * sizeof *w);
    return MultiByteToWideChar(CP_UTF8, MB_ERR_INVALID_CHARS, p, -1, w, n) ? w : NULL;
}

static apr_status_t case_close(void *baton)
{
    CloseHandle((HANDLE)baton);
    return APR_SUCCESS;
}

/* Attributes only: never open a cloud stream or read either file body. Keep
 * these handles over metadata removal so the selected files cannot be renamed. */
static svn_error_t *case_file_id(BY_HANDLE_FILE_INFORMATION *info, const char *path,
    apr_pool_t *pool)
{
    const WCHAR *w = case_wide(svn_dirent_local_style(path, pool), pool);
    HANDLE h = w ? CreateFileW(w, FILE_READ_ATTRIBUTES, FILE_SHARE_READ | FILE_SHARE_WRITE,
        NULL, OPEN_EXISTING, FILE_FLAG_OPEN_REPARSE_POINT, NULL) : INVALID_HANDLE_VALUE;
    if (h == INVALID_HANDLE_VALUE) return filees_refuse("case conflict file is busy or unavailable");
    apr_pool_cleanup_register(pool, h, case_close, apr_pool_cleanup_null);
    if (!GetFileInformationByHandle(h, info) || !info->nNumberOfLinks ||
        (info->dwFileAttributes & (FILE_ATTRIBUTE_DIRECTORY | FILE_ATTRIBUTE_REPARSE_POINT |
            FILE_ATTRIBUTE_OFFLINE | 0x00040000 /* recall on open */ |
            0x00400000 /* recall on data access */)))
        return filees_refuse("case conflict requires ordinary local files");
    return SVN_NO_ERROR;
}

static svn_boolean_t case_same_file(const BY_HANDLE_FILE_INFORMATION *a,
    const BY_HANDLE_FILE_INFORMATION *b)
{
    return a->dwVolumeSerialNumber == b->dwVolumeSerialNumber &&
        a->nFileIndexHigh == b->nFileIndexHigh && a->nFileIndexLow == b->nFileIndexLow;
}

static svn_error_t *case_exact_info(const svn_client_info2_t **info,
    const char *wc, const char *target, const char *url, const char *uuid,
    svn_client_ctx_t *ctx, apr_pool_t *pool)
{
    struct empty_delete b = {0};
    b.pool = pool;
    SVN_ERR(svn_client_info4(target, NULL, NULL, svn_depth_empty,
        TRUE, TRUE, FALSE, NULL, empty_delete_info, &b, ctx, pool));
    if (!b.info || !b.info->URL || strcmp(b.info->URL, url) ||
        !b.info->repos_UUID || strcmp(b.info->repos_UUID, uuid) ||
        !b.info->wc_info || !b.info->wc_info->wcroot_abspath ||
        strcmp(b.info->wc_info->wcroot_abspath, wc) ||
        b.info->wc_info->copyfrom_url || b.info->wc_info->moved_from_abspath ||
        b.info->wc_info->moved_to_abspath)
        return filees_refuse("case conflict metadata binding changed");
    *info = b.info;
    return SVN_NO_ERROR;
}

static svn_error_t *case_actual_names(const char *parent, const char *source,
    const char *sibling, const char *destination, svn_boolean_t inspect, apr_pool_t *pool)
{
    apr_dir_t *dir;
    apr_finfo_t entry;
    apr_status_t rc;
    svn_boolean_t found_sibling = FALSE, found_destination = FALSE, found_source = FALSE;
    SVN_ERR(filees_plain_node(parent, APR_DIR, FALSE, pool));
    rc = apr_dir_open(&dir, parent, pool);
    if (rc) return svn_error_wrap_apr(rc, "case conflict parent");
    while (!(rc = apr_dir_read(&entry, APR_FINFO_NAME, dir))) {
        found_source |= !strcmp(entry.name, source);
        found_sibling |= !strcmp(entry.name, sibling);
        found_destination |= !strcmp(entry.name, destination);
    }
    apr_dir_close(dir);
    if (!APR_STATUS_IS_ENOENT(rc) || found_source || !found_sibling || found_destination == inspect)
        return filees_refuse("case conflict physical filename set changed");
    return SVN_NO_ERROR;
}

/* Only after a coordinator has verified the remote move and applied that
 * exact revision. The helper validates local evidence under an SVN lock;
 * destination BASE alone is NOT independent proof of the remote receipt. */
static svn_error_t *case_reconcile_locked(const char *wc, const char *url, const char *uuid,
    svn_revnum_t *origin, svn_revnum_t revision, svn_boolean_t inspect, const char *src, const char *peer,
    const char *dst, svn_client_ctx_t *ctx, svn_wc_adm_access_t *adm, apr_pool_t *pool)
{
    const char *source = svn_dirent_join(wc, src, pool), *sibling = svn_dirent_join(wc, peer, pool);
    const char *destination = svn_dirent_join(wc, dst, pool);
    const char *parent = svn_dirent_dirname(source, pool);
    const char *source_url = svn_path_url_add_component2(url, src, pool);
    const char *base = svn_dirent_basename(source, pool), *other = svn_dirent_basename(sibling, pool);
    const char *new_name = svn_dirent_basename(destination, pool);
    const WCHAR *a = case_wide(base, pool), *b = case_wide(other, pool), *d = case_wide(new_name, pool);
    int distinct = a && d ? CompareStringOrdinal(a, -1, d, -1, TRUE) : 0;
    const svn_client_info2_t *info;
    svn_client_status_t *status;
    svn_client_conflict_t *conflict;
    svn_boolean_t text, tree;
    apr_array_header_t *props;
    const char *root_url, *root_uuid, *incoming;
    svn_revnum_t incoming_rev;
    svn_node_kind_t incoming_kind;
    svn_wc_adm_access_t *parent_adm;
    BY_HANDLE_FILE_INFORMATION src_id, peer_id, dst_id;
    if (!a || !b || !d || !strcmp(base, other) ||
        strcmp(parent, svn_dirent_dirname(sibling, pool)) ||
        strcmp(parent, svn_dirent_dirname(destination, pool)) ||
        CompareStringOrdinal(a, -1, b, -1, TRUE) != CSTR_EQUAL ||
        (distinct != CSTR_LESS_THAN && distinct != CSTR_GREATER_THAN))
        return filees_refuse("case conflict requires two spellings and a distinct sibling destination");
    SVN_ERR(case_exact_info(&info, wc, wc, url, uuid, ctx, pool));
    if (info->kind != svn_node_dir || info->rev != revision ||
        info->wc_info->schedule != svn_wc_schedule_normal)
        return filees_refuse("case conflict WC is not at the receipted revision");
    SVN_ERR(case_actual_names(parent, base, other, new_name, inspect, pool));
    SVN_ERR(case_file_id(&src_id, source, pool));
    SVN_ERR(case_file_id(&peer_id, sibling, pool));
    if (!case_same_file(&src_id, &peer_id))
        return filees_refuse("case conflict physical identities changed");
    SVN_ERR(case_exact_info(&info, wc, sibling, svn_path_url_add_component2(url, peer, pool), uuid, ctx, pool));
    if (info->kind != svn_node_file || info->rev != revision ||
        info->wc_info->schedule != svn_wc_schedule_normal)
        return filees_refuse("case conflict sibling is not a retained versioned file");
    SVN_ERR(read_status(&status, sibling, ctx, pool));
    if (!status->versioned || status->conflicted || status->switched || status->file_external ||
        (status->node_status != svn_wc_status_normal && status->node_status != svn_wc_status_modified))
        return filees_refuse("case conflict sibling has unrelated local metadata");
    if (inspect) {
        SVN_ERR(filees_plain_node(destination, APR_REG, TRUE, pool));
        SVN_ERR(read_status(&status, destination, ctx, pool));
        if (status->versioned || status->conflicted ||
            (status->node_status != svn_wc_status_none && status->node_status != svn_wc_status_unversioned))
            return filees_refuse("case conflict destination already has local metadata");
    } else {
        SVN_ERR(case_file_id(&dst_id, destination, pool));
        if (case_same_file(&peer_id, &dst_id))
            return filees_refuse("case conflict destination aliases the sibling");
        SVN_ERR(case_exact_info(&info, wc, destination, svn_path_url_add_component2(url, dst, pool), uuid, ctx, pool));
        if (info->kind != svn_node_file || info->rev != revision ||
            info->wc_info->schedule != svn_wc_schedule_normal)
            return filees_refuse("case conflict destination is not a received file");
        SVN_ERR(read_status(&status, destination, ctx, pool));
        if (!status->versioned || status->conflicted || status->switched || status->file_external ||
            status->node_status != svn_wc_status_normal)
            return filees_refuse("case conflict destination was independently changed");
    }
    SVN_ERR(read_status(&status, source, ctx, pool));
    if (!inspect && !status->versioned && !status->conflicted &&
        (status->node_status == svn_wc_status_none || status->node_status == svn_wc_status_unversioned))
        return SVN_NO_ERROR; /* already applied after a lost local ACK */
    if (!status->versioned || !status->conflicted || status->switched || status->file_external ||
        status->node_status != svn_wc_status_deleted)
        return filees_refuse("case conflict source is not the exact shadow node");
    SVN_ERR(case_exact_info(&info, wc, source, source_url, uuid, ctx, pool));
    if (info->kind != svn_node_file || info->rev < 1 ||
        info->wc_info->schedule != svn_wc_schedule_delete)
        return filees_refuse("case conflict source metadata changed");
    SVN_ERR(svn_client_conflict_get(&conflict, source, ctx, pool, pool));
    SVN_ERR(svn_client_conflict_get_conflicted(&text, &props, &tree, conflict, pool, pool));
    if (!tree || text || (props && props->nelts) ||
        svn_client_conflict_get_operation(conflict) != svn_wc_operation_update ||
        svn_client_conflict_get_incoming_change(conflict) != svn_wc_conflict_action_add ||
        svn_client_conflict_get_local_change(conflict) != svn_wc_conflict_reason_unversioned)
        return filees_refuse("not an incoming file add against a case alias");
    SVN_ERR(svn_client_conflict_get_repos_info(&root_url, &root_uuid, conflict, pool, pool));
    SVN_ERR(svn_client_conflict_get_incoming_new_repos_location(&incoming, &incoming_rev, &incoming_kind,
        conflict, pool, pool));
    if (!root_url || !root_uuid || strcmp(root_uuid, uuid) || !incoming ||
        incoming_rev != info->rev || incoming_kind != svn_node_file ||
        strcmp(svn_path_url_add_component2(root_url, incoming, pool), source_url))
        return filees_refuse("case conflict original path or revision changed");
    if (inspect) {
        if (incoming_rev > revision)
            return filees_refuse("case conflict revision is newer than the working copy");
        *origin = incoming_rev;
        return SVN_NO_ERROR;
    }
    if (incoming_rev != *origin)
        return filees_refuse("case conflict original revision differs from the plan");
    SVN_ERR(svn_wc_adm_retrieve(&parent_adm, adm, parent, pool));
    /* No working-file destruction, plain resolve, revert, or server calls. */
    SVN_ERR(svn_wc_remove_from_revision_control(parent_adm, base, FALSE, TRUE,
        ctx->cancel_func, ctx->cancel_baton, pool));
    SVN_ERR(read_status(&status, source, ctx, pool));
    if (status->versioned || status->conflicted ||
        (status->node_status != svn_wc_status_none && status->node_status != svn_wc_status_unversioned))
        return filees_refuse("case conflict old metadata is still present");
    return SVN_NO_ERROR;
}

svn_error_t *filees_reconcile_case_shadow(const char *wc_arg, svn_boolean_t live,
    const char *url, const char *uuid, svn_revnum_t *origin, svn_revnum_t revision,
    svn_boolean_t inspect,
    const char *src, const char *peer, const char *dst, apr_pool_t *pool)
{
    const char *wc;
    svn_client_ctx_t *ctx;
    svn_wc_adm_access_t *adm;
    svn_error_t *err;
    apr_pool_t *scratch;
    if (!filees_safe_relative(src) || !filees_safe_relative(peer) || !filees_safe_relative(dst) ||
        revision < 1 || !origin || (inspect ? *origin != 0 : (*origin < 1 || *origin >= revision)) ||
        !url || !*url || !uuid || !*uuid)
        return filees_refuse("invalid case conflict receipt binding");
    SVN_ERR(filees_require_wc(&wc, &ctx, wc_arg, live, pool));
    SVN_ERR(filees_writer_guard(wc, pool));
    SVN_ERR(svn_wc_adm_open3(&adm, NULL, wc, TRUE, -1, NULL, NULL, pool));
    scratch = svn_pool_create(pool);
    err = case_reconcile_locked(wc, url, uuid, origin, revision, inspect, src, peer, dst, ctx, adm, scratch);
    apr_pool_destroy(scratch);
    return svn_error_compose_create(err, svn_wc_adm_close2(adm, pool));
}
#endif

/* The caller has an owned SVN write lock while every metadata check and the
 * metadata-only removal run. Public compatibility API uses that same baton. */
static svn_error_t *reconcile_empty_delete_locked(const char *wc_arg, svn_boolean_t live,
    const char *url, const char *uuid, svn_revnum_t revision, const char *rel,
    svn_wc_adm_access_t *adm, apr_pool_t *pool)
{
    const char *wc, *target, *root_url, *root_uuid, *old_path, *new_path;
    svn_revnum_t old_rev, new_rev;
    svn_node_kind_t old_kind, new_kind;
    svn_client_ctx_t *ctx;
    svn_client_conflict_t *conflict;
    svn_boolean_t text, tree;
    apr_array_header_t *props;
    svn_opt_revision_t working;
    struct empty_delete b;
    apr_finfo_t info;
    apr_status_t err;
    svn_client_status_t *after;
    svn_wc_adm_access_t *parent_adm;
    if (!filees_safe_relative(rel) || !url || !uuid || revision < 1)
        return filees_refuse("invalid bound incoming directory selection");
    SVN_ERR(filees_require_wc(&wc, &ctx, wc_arg, live, pool));
    target = svn_dirent_join(wc, rel, pool);
    memset(&b, 0, sizeof b);
    b.wc = wc; b.target = target; b.url = url; b.uuid = uuid; b.pool = pool; b.ctx = ctx;
    SVN_ERR(svn_client_info4(wc, NULL, NULL, svn_depth_empty, TRUE, TRUE, FALSE,
        NULL, empty_delete_info, &b, ctx, pool));
    if (!b.info || !b.info->URL || strcmp(b.info->URL, url) ||
        !b.info->repos_UUID || strcmp(b.info->repos_UUID, uuid) ||
        b.info->rev != revision || !b.info->wc_info || !b.info->wc_info->wcroot_abspath ||
        strcmp(b.info->wc_info->wcroot_abspath, wc))
        return filees_refuse("incoming directory WC identity or revision differs");
    root_url = b.info->repos_root_URL;
    b.info = NULL;
    SVN_ERR(svn_client_info4(target, NULL, NULL, svn_depth_empty, TRUE, TRUE, FALSE,
        NULL, empty_delete_info, &b, ctx, pool));
    if (!b.info || b.info->kind != svn_node_dir || !b.info->wc_info ||
        !b.info->URL || strcmp(b.info->URL, svn_path_url_add_component2(url, rel, pool)) ||
        !b.info->repos_UUID || strcmp(b.info->repos_UUID, uuid) ||
        b.info->wc_info->moved_from_abspath || b.info->wc_info->moved_to_abspath)
        return filees_refuse("incoming directory identity differs");
    b.root_conflict = b.info->wc_info->schedule == svn_wc_schedule_add;
    if (b.root_conflict) {
      if (!b.info->wc_info->copyfrom_url ||
          strcmp(b.info->wc_info->copyfrom_url, svn_path_url_add_component2(url, rel, pool)))
          return filees_refuse("incoming directory is not an exact same-path copied baseline");
      SVN_ERR(svn_client_conflict_get(&conflict, target, ctx, pool, pool));
    SVN_ERR(svn_client_conflict_get_conflicted(&text, &props, &tree, conflict, pool, pool));
    if (!tree || text || props->nelts ||
        svn_client_conflict_get_operation(conflict) != svn_wc_operation_update ||
        svn_client_conflict_get_incoming_change(conflict) != svn_wc_conflict_action_delete ||
        svn_client_conflict_get_local_change(conflict) != svn_wc_conflict_reason_edited)
        return filees_refuse("not an isolated incoming directory deletion conflict");
    SVN_ERR(svn_client_conflict_get_repos_info(&root_url, &root_uuid, conflict, pool, pool));
    SVN_ERR(svn_client_conflict_get_incoming_old_repos_location(&old_path, &old_rev, &old_kind, conflict, pool, pool));
    SVN_ERR(svn_client_conflict_get_incoming_new_repos_location(&new_path, &new_rev, &new_kind, conflict, pool, pool));
    if (!root_url || !root_uuid || strcmp(root_uuid, uuid) || !old_path || !new_path ||
        strcmp(old_path, new_path) ||
        strcmp(svn_path_url_add_component2(root_url, old_path, pool), svn_path_url_add_component2(url, rel, pool)) ||
        old_kind != svn_node_dir || new_kind != svn_node_none ||
        old_rev < 0 || old_rev >= new_rev || new_rev != revision ||
        b.info->wc_info->copyfrom_rev != old_rev)
        return filees_refuse("incoming directory conflict has different source or receipt");
    } else if (b.info->wc_info->schedule != svn_wc_schedule_normal || b.info->wc_info->copyfrom_url ||
               b.info->rev < 0 || b.info->rev > revision) {
        return filees_refuse("incoming directory has an unrelated local operation");
    }
    err = apr_stat(&info, target, APR_FINFO_TYPE | APR_FINFO_LINK, pool);
    if (!APR_STATUS_IS_ENOENT(err)) {
        apr_dir_t *dir;
        if (err || info.filetype != APR_DIR) return filees_refuse("incoming directory is not absent or ordinary");
        SVN_ERR(filees_plain_node(target, APR_DIR, FALSE, pool));
        err = apr_dir_open(&dir, target, pool);
        if (err) return filees_refuse("cannot inspect incoming empty directory");
        while (!(err = apr_dir_read(&info, APR_FINFO_NAME, dir))) {
            if (strcmp(info.name, ".") && strcmp(info.name, "..")) {
                apr_dir_close(dir);
                return filees_refuse("incoming directory still contains local entries");
            }
        }
        apr_dir_close(dir);
        if (!APR_STATUS_IS_ENOENT(err)) return filees_refuse("incoming directory enumeration failed");
    }
    working.kind = svn_opt_revision_working;
    SVN_ERR(svn_client_status6(NULL, ctx, target, &working, svn_depth_infinity,
        TRUE, FALSE, TRUE, TRUE, TRUE, FALSE, NULL, empty_delete_status, &b, pool));
    if (b.root_seen != 1) return filees_refuse("incoming directory status is incomplete");
    /* destroy_wf=FALSE is mandatory. No revert materialization, recursive
     * filesystem deletion, SQL, revision manufacture, or remote mutation. */
    SVN_ERR(svn_wc_adm_retrieve(&parent_adm, adm, svn_dirent_dirname(target, pool), pool));
    SVN_ERR(svn_wc_remove_from_revision_control(parent_adm, svn_dirent_basename(target, pool), FALSE, TRUE,
        ctx->cancel_func, ctx->cancel_baton, pool));
    SVN_ERR(read_status(&after, target, ctx, pool));
    if (after->versioned || after->conflicted ||
        (after->node_status != svn_wc_status_none && after->node_status != svn_wc_status_unversioned))
        return filees_refuse("incoming directory metadata reconciliation is not complete");
    return SVN_NO_ERROR;
}

svn_error_t *filees_reconcile_empty_incoming_delete(const char *wc_arg, svn_boolean_t live,
    const char *url, const char *uuid, svn_revnum_t revision, const char *rel,
    apr_pool_t *pool)
{
    const char *wc;
    svn_client_ctx_t *ctx;
    svn_wc_adm_access_t *adm;
    svn_error_t *err;
    SVN_ERR(filees_require_wc(&wc, &ctx, wc_arg, live, pool));
    SVN_ERR(filees_writer_guard(wc, pool));
    SVN_ERR(svn_wc_adm_open3(&adm, NULL, wc, TRUE, -1, NULL, NULL, pool));
    err = reconcile_empty_delete_locked(wc_arg, live, url, uuid, revision, rel, adm, pool);
    return svn_error_compose_create(err, svn_wc_adm_close2(adm, pool));
}

#if defined(__GNUC__)
#pragma GCC diagnostic pop
#endif

static svn_error_t *observe(void *baton, const char *path,
                            const svn_client_status_t *status, apr_pool_t *pool)
{
    struct observation *o = baton;
    (void)path;
    (void)pool;
    if (!strcmp(status->local_abspath, o->path))
        o->status = svn_client_status_dup(status, o->pool);
    return SVN_NO_ERROR;
}

static svn_error_t *read_status(svn_client_status_t **status, const char *path,
                                svn_client_ctx_t *ctx, apr_pool_t *pool)
{
    struct observation o = {path, pool, NULL};
    svn_opt_revision_t rev;
    rev.kind = svn_opt_revision_working;
    SVN_ERR(svn_client_status6(NULL, ctx, path, &rev, svn_depth_empty,
                              TRUE, FALSE, TRUE, TRUE, TRUE, FALSE,
                              NULL, observe, &o, pool));
    if (!o.status) return filees_refuse("SVN did not describe the exact requested path");
    *status = o.status;
    return SVN_NO_ERROR;
}

svn_error_t *filees_unschedule_plain_adds(const char *wc_arg, svn_boolean_t live,
    const char **rels, int n, apr_pool_t *pool)
{
    const char *wc;
    svn_client_ctx_t *ctx;
    apr_array_header_t *targets;
    int i;
    if (n < 1) return filees_refuse("unschedule-add requires selected plain adds");
    SVN_ERR(filees_require_wc(&wc, &ctx, wc_arg, live, pool));
    SVN_ERR(filees_writer_guard(wc, pool));
    SVN_ERR(filees_abs_paths(&targets, wc, rels, n, pool));
    for (i = 0; i < targets->nelts; ++i) {
        const char *p = APR_ARRAY_IDX(targets, i, const char *);
        const char *root;
        svn_client_status_t *s;
        SVN_ERR(svn_client_get_wc_root(&root, p, ctx, pool, pool));
        if (strcmp(root, wc)) return filees_refuse("add belongs to another WC");
        SVN_ERR(read_status(&s, p, ctx, pool));
        if (!s->versioned || s->node_status != svn_wc_status_added ||
            SVN_IS_VALID_REVNUM(s->revision) || s->copied || s->conflicted ||
            s->moved_from_abspath || s->moved_to_abspath ||
            (s->kind != svn_node_file && s->kind != svn_node_dir))
            return filees_refuse("not a plain addition without BASE or ancestry");
        SVN_ERR(filees_plain_node(p, s->kind == svn_node_dir ? APR_DIR : APR_REG, FALSE, pool));
    }
    /* Children must precede selected parents. Nonselected scheduled children
     * make SVN refuse; never recurse or remove their content as a fallback. */
    SVN_ERR(svn_client_revert4(targets, svn_depth_empty, NULL, FALSE,
                              TRUE /* metadata_only */, TRUE /* added_keep_local */, ctx, pool));
    return SVN_NO_ERROR;
}

svn_error_t *filees_record_move(const char *wc_arg, const char *old_rel,
                                const char *new_rel, svn_boolean_t live,
                                const char **state, apr_pool_t *pool)
{
    const char *wc, *root, *src, *dst, *parent;
    svn_client_ctx_t *ctx;
    svn_client_status_t *s, *d, *p;
    const svn_string_t *special;
    apr_array_header_t *sources;
    if (!filees_safe_relative(old_rel) || !filees_safe_relative(new_rel) || !strcmp(old_rel, new_rel))
        return filees_refuse("expected two distinct canonical relative data paths");
    SVN_ERR(filees_require_wc(&wc, &ctx, wc_arg, live, pool));
    SVN_ERR(filees_writer_guard(wc, pool));
    src = svn_dirent_join(wc, old_rel, pool);
    dst = svn_dirent_join(wc, new_rel, pool);
    parent = svn_dirent_dirname(dst, pool);
    SVN_ERR(filees_plain_node(src, APR_REG, TRUE, pool));
    SVN_ERR(filees_plain_node(dst, APR_REG, FALSE, pool));
    SVN_ERR(svn_client_get_wc_root(&root, src, ctx, pool, pool));
    if (strcmp(root, wc)) return filees_refuse("source belongs to another WC");
    SVN_ERR(svn_client_get_wc_root(&root, parent, ctx, pool, pool));
    if (strcmp(root, wc)) return filees_refuse("destination belongs to another WC");
    SVN_ERR(read_status(&s, src, ctx, pool));
    SVN_ERR(read_status(&d, dst, ctx, pool));
    SVN_ERR(read_status(&p, parent, ctx, pool));
    if (live && s->node_status == svn_wc_status_deleted && d->node_status == svn_wc_status_added &&
        !s->conflicted && !d->conflicted && !s->wc_is_locked && !d->wc_is_locked &&
        s->moved_to_abspath && d->moved_from_abspath &&
        !strcmp(s->moved_to_abspath, dst) && !strcmp(d->moved_from_abspath, src)) {
        *state = "already_scheduled";
        return SVN_NO_ERROR;
    }
    if (!s->versioned || s->kind != svn_node_file || s->node_status != svn_wc_status_missing ||
        !SVN_IS_VALID_REVNUM(s->revision) || s->copied || s->conflicted || s->switched ||
        s->file_external || s->wc_is_locked || s->moved_from_abspath || s->moved_to_abspath)
        return filees_refuse("source is not a plain missing committed file");
    if (d->versioned || d->node_status != svn_wc_status_unversioned || d->conflicted)
        return filees_refuse("destination is not an unversioned regular file");
    if (!p->versioned || p->kind != svn_node_dir || p->copied || p->switched ||
        p->conflicted || p->wc_is_locked ||
        (p->node_status != svn_wc_status_normal && p->node_status != svn_wc_status_modified &&
         p->node_status != svn_wc_status_added))
        return filees_refuse("destination parent is not a plain versioned directory");
    SVN_ERR(svn_wc_prop_get2(&special, ctx->wc_ctx, src, SVN_PROP_SPECIAL, pool, pool));
    if (special) return filees_refuse("source metadata describes a special file, not a regular file");
    sources = apr_array_make(pool, 1, sizeof(const char *));
    APR_ARRAY_PUSH(sources, const char *) = src;
    return svn_client_move7(sources, dst, FALSE, FALSE, FALSE, TRUE,
                            NULL, NULL, NULL, ctx, pool);
}

/* The one race a quiet period before scheduling cannot close: the owner moves
 * a renamed file on again between scheduling and the commit that carries it.
 * The scheduled pair (source deleted and moved to the destination, the
 * destination moved here and now missing) is reverted in metadata only:
 * nothing is restored to disk and nothing is asked of the server. The source
 * returns to a plain missing committed file, so the daemon can schedule the
 * whole chain again as one move. Anything else is refused untouched. */
svn_error_t *filees_unschedule_move(const char *wc_arg, const char *old_rel,
                                    const char *new_rel, svn_boolean_t live,
                                    const char **state, apr_pool_t *pool)
{
    const char *wc, *root, *src, *dst;
    svn_client_ctx_t *ctx;
    svn_client_status_t *s, *d;
    apr_array_header_t *targets;
    apr_finfo_t finfo;
    if (!filees_safe_relative(old_rel) || !filees_safe_relative(new_rel) || !strcmp(old_rel, new_rel))
        return filees_refuse("expected two distinct canonical relative data paths");
    SVN_ERR(filees_require_wc(&wc, &ctx, wc_arg, live, pool));
    SVN_ERR(filees_writer_guard(wc, pool));
    src = svn_dirent_join(wc, old_rel, pool);
    dst = svn_dirent_join(wc, new_rel, pool);
    /* Both paths must be absent from disk: this never reverts over a file. */
    if (apr_stat(&finfo, src, APR_FINFO_LINK, pool) == APR_SUCCESS ||
        apr_stat(&finfo, dst, APR_FINFO_LINK, pool) == APR_SUCCESS)
        return filees_refuse("a path of the scheduled move still exists on disk");
    SVN_ERR(svn_client_get_wc_root(&root, src, ctx, pool, pool));
    if (strcmp(root, wc)) return filees_refuse("source belongs to another WC");
    SVN_ERR(read_status(&s, src, ctx, pool));
    if (s->versioned && s->kind == svn_node_file && s->node_status == svn_wc_status_missing &&
        SVN_IS_VALID_REVNUM(s->revision) && !s->copied && !s->conflicted &&
        !s->moved_from_abspath && !s->moved_to_abspath) {
        /* Retried after a lost reply: already undone. */
        *state = "already_unscheduled";
        return SVN_NO_ERROR;
    }
    SVN_ERR(read_status(&d, dst, ctx, pool));
    if (!s->versioned || s->kind != svn_node_file || s->node_status != svn_wc_status_deleted ||
        s->conflicted || s->wc_is_locked || !s->moved_to_abspath || strcmp(s->moved_to_abspath, dst))
        return filees_refuse("source is not deleted and moved to the destination");
    /* SVN reports neither moved-from nor copied for a missing node; the
     * source's moved-to above is the authoritative half of the pair. */
    if (!d->versioned || d->node_status != svn_wc_status_missing ||
        d->conflicted || d->wc_is_locked ||
        (d->moved_from_abspath && strcmp(d->moved_from_abspath, src)))
        return filees_refuse("destination is not a missing node moved here from the source");
    targets = apr_array_make(pool, 2, sizeof(const char *));
    APR_ARRAY_PUSH(targets, const char *) = dst;
    APR_ARRAY_PUSH(targets, const char *) = src;
    SVN_ERR(svn_client_revert4(targets, svn_depth_empty, NULL, FALSE, TRUE, TRUE, ctx, pool));
    *state = "unscheduled";
    return SVN_NO_ERROR;
}
