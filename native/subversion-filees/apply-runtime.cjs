// Mechanical, fail-closed transformation of an isolated Apache SVN 1.14.5 tree.
// No download, no SQL and no edits to the installed SDK. Hashes are normalized
// for upstream LF vs generated Windows CRLF; every anchor must be unique.
const fs = require('node:fs');
const path = require('node:path');
const crypto = require('node:crypto');
const root = path.resolve(process.argv[2] || '');
if (!process.argv[2] || !root.includes(`${path.sep}tmp${path.sep}`)) throw Error('isolated tmp source tree required');
function read(p) { return fs.readFileSync(path.join(root, p), 'utf8').replace(/\r\n/g, '\n'); }
function replace(s, a, b) {
  if (s.split(a).length !== 2) throw Error(`ambiguous/missing upstream anchor: ${a.slice(0, 70)}`);
  return s.replace(a, b);
}
const files = new Map();
const upstream = {
  'subversion/libsvn_wc/workqueue.c': 'fded75adb12e1f5e709541c7b7d760b146eb3ddc9f0d36f5f185ba3a80e1fa0b',
  'subversion/libsvn_wc/translate.c': '27aa7e70d4376ca0817f720a8c788e524f15324e878fd7752ad9e02382eb0c9b',
  'subversion/libsvn_wc/translate.h': '45b3d0742406201263bd16a8cf2ae281ea31710ff05765b221756832dd854fa3',
  'subversion/libsvn_wc/adm_ops.c': 'ab77daeab3ee76f080e583bea9ec9776294a32b5d983641928c57d43a9c9799c',
  'subversion/libsvn_wc/wc_db.c': '9fdb9e705b2958b16866ac07a1b9e9ae13e8edf4ff1f371da356c5cfbccd89d4',
  'subversion/libsvn_wc/wc_db.h': '561cec5f4da317d944b701d0c4b294313517e7d0dcebf50450d50dbeb89d3d1b',
  'subversion/include/private/svn_wc_private.h': '5f3b7aec691d061c0adfc88bd7df68d84b9671a4ee258f64871d53de152827e6',
  'subversion/libsvn_wc/wc-queries.sql': 'c828ef8fb39487fb43ca36554c504ce65a77609d9e145289953660457799b3c9',
};
function load(p) {
  const s = read(p);
  if (crypto.createHash('sha256').update(s).digest('hex') !== upstream[p]) throw Error(`unrecognized upstream source: ${p}`);
  files.set(p, s); return s;
}
let db = load('subversion/libsvn_wc/wc_db.c');
db = replace(db, '               svn_skel_t *work_items,\n               apr_pool_t *scratch_pool)\n{\n  svn_sqlite__stmt_t *stmt;',
  '               svn_skel_t *work_items,\n               svn_boolean_t filees_conditional,\n               apr_pool_t *scratch_pool)\n{\n  svn_sqlite__stmt_t *stmt;');
db = replace(db, '  /* Step 1: Create workqueue operations to remove files and dirs in the',
  `  /* FileES private single-file operation supplies the only removal item.
     Reject any WORKING layer rather than silently retaining/copying it. */
  if (filees_conditional && (kind != svn_node_file || wrk_kind != svn_node_file
      || status != svn_wc__db_status_normal || op_depth != 0
      || keep_working || no_delete_wc || !work_items || file_external))
    return svn_error_create(SVN_ERR_WC_OBSTRUCTED_UPDATE, NULL,
                            "FileES conditional exclusion requires a normal BASE file");

  /* Step 1: Create workqueue operations to remove files and dirs in the`);
db = replace(db, '  if (!keep_working && !no_delete_wc)\n', '  if (!keep_working && !no_delete_wc && !filees_conditional)\n');
db = replace(db, '                                     conflict, work_items, scratch_pool),',
  '                                     conflict, work_items, FALSE, scratch_pool),');
db = replace(db, '\nsvn_error_t *\nsvn_wc__db_base_get_info_internal(', `
static svn_error_t *
filees_exclude_txn(svn_wc__db_wcroot_t *wcroot, const char *rel,
    svn_wc__db_t *db, svn_revnum_t revision, svn_skel_t *item,
    apr_pool_t *pool)
{
  svn_sqlite__stmt_t *stmt;
  svn_boolean_t row;
  SVN_ERR(svn_sqlite__get_statement(&stmt, wcroot->sdb, STMT_FILEES_WORK_ITEMS));
  SVN_ERR(svn_sqlite__step(&row, stmt));
  SVN_ERR(svn_sqlite__reset(stmt));
  if (row) return svn_error_create(SVN_ERR_WC_OBSTRUCTED_UPDATE, NULL,
                                  "FileES exclusion refuses an existing work queue");
  return db_base_remove(wcroot, rel, db, FALSE, FALSE, TRUE, revision,
                        NULL, item, TRUE, pool);
}

/* FileES extension: same atomic BASE transition, never a pathname removal. */
svn_error_t *
svn_wc__db_filees_exclude(svn_wc__db_t *db, const char *local_abspath,
                        svn_revnum_t revision, svn_skel_t *work_item,
                        apr_pool_t *scratch_pool)
{
  svn_wc__db_wcroot_t *wcroot;
  const char *local_relpath;
  SVN_ERR_ASSERT(svn_dirent_is_absolute(local_abspath));
  SVN_ERR(svn_wc__db_wcroot_parse_local_abspath(&wcroot, &local_relpath, db,
                              local_abspath, scratch_pool, scratch_pool));
  VERIFY_USABLE_WCROOT(wcroot);
  SVN_WC__DB_WITH_TXN(filees_exclude_txn(wcroot, local_relpath, db,
                                      revision, work_item, scratch_pool), wcroot);
  SVN_ERR(flush_entries(wcroot, local_abspath, svn_depth_empty, scratch_pool));
  return SVN_NO_ERROR;
}

svn_error_t *
svn_wc__db_base_get_info_internal(`);
files.set('subversion/libsvn_wc/wc_db.c', db);
// Only this library owns DB access. Recovery processes exactly one private
// item in one immediate transaction; it never executes unrelated work/cleanup.
db += `
static svn_error_t *
filees_resume_txn(svn_wc__db_wcroot_t *wcroot, svn_wc__db_t *db,
    const char *path, const char *rel, svn_wc__db_filees_resume_cb_t callback,
    void *baton, apr_pool_t *pool)
{
  svn_sqlite__stmt_t *stmt;
  svn_boolean_t row, extra;
  apr_uint64_t id;
  apr_size_t size;
  const void *raw;
  svn_skel_t *item;
  const char *parent = svn_relpath_dirname(rel, pool);
  SVN_ERR(svn_sqlite__get_statement(&stmt, wcroot->sdb, STMT_FILEES_WORK_ITEMS));
  SVN_ERR(svn_sqlite__step(&row, stmt));
  if (!row) { SVN_ERR(svn_sqlite__reset(stmt));
    return svn_error_create(SVN_ERR_WC_OBSTRUCTED_UPDATE, NULL, "FileES recovery has no pending private item"); }
  id = svn_sqlite__column_int64(stmt, 0);
  raw = svn_sqlite__column_blob(stmt, 1, &size, pool);
  item = svn_skel__parse(raw, size, pool);
  SVN_ERR(svn_sqlite__step(&extra, stmt));
  SVN_ERR(svn_sqlite__reset(stmt));
  if (extra || !item) return svn_error_create(SVN_ERR_WC_OBSTRUCTED_UPDATE, NULL, "FileES recovery refuses mixed work queues");
  SVN_ERR(svn_sqlite__get_statement(&stmt, wcroot->sdb, STMT_FILEES_WC_LOCKS));
  SVN_ERR(svn_sqlite__bind_int64(stmt, 1, wcroot->wc_id));
  SVN_ERR(svn_sqlite__step(&row, stmt));
  if (!row || strcmp(svn_sqlite__column_text(stmt, 0, pool), parent)
      || svn_sqlite__column_int(stmt, 1) != -1)
    { SVN_ERR(svn_sqlite__reset(stmt)); return svn_error_create(SVN_ERR_WC_OBSTRUCTED_UPDATE, NULL, "FileES recovery refuses an unrelated WC lock"); }
  SVN_ERR(svn_sqlite__step(&extra, stmt));
  SVN_ERR(svn_sqlite__reset(stmt));
  if (extra) return svn_error_create(SVN_ERR_WC_OBSTRUCTED_UPDATE, NULL, "FileES recovery refuses additional WC locks");
  SVN_ERR(callback(baton, db, path, item, pool));
  SVN_ERR(svn_sqlite__get_statement(&stmt, wcroot->sdb, STMT_DELETE_WORK_ITEM));
  SVN_ERR(svn_sqlite__bind_int64(stmt, 1, id));
  SVN_ERR(svn_sqlite__step_done(stmt));
  SVN_ERR(svn_sqlite__get_statement(&stmt, wcroot->sdb, STMT_DELETE_WC_LOCK));
  SVN_ERR(svn_sqlite__bindf(stmt, "is", wcroot->wc_id, parent));
  return svn_sqlite__step_done(stmt);
}

svn_error_t *
svn_wc__db_filees_resume(svn_wc__db_t *db, const char *path,
    svn_wc__db_filees_resume_cb_t callback, void *baton, apr_pool_t *pool)
{
  svn_wc__db_wcroot_t *wcroot;
  const char *rel;
  SVN_ERR(svn_wc__db_wcroot_parse_local_abspath(&wcroot, &rel, db, path, pool, pool));
  VERIFY_USABLE_WCROOT(wcroot);
  SVN_SQLITE__WITH_IMMEDIATE_TXN(filees_resume_txn(wcroot, db, path, rel, callback, baton, pool), wcroot->sdb);
  return SVN_NO_ERROR;
}
`;
db += '\n#include "filees_tree.inc"\n';
files.set('subversion/libsvn_wc/wc_db.c', db);
let queries = load('subversion/libsvn_wc/wc-queries.sql');
queries += `
-- STMT_FILEES_WORK_ITEMS
SELECT id, work FROM work_queue ORDER BY id LIMIT 2

-- STMT_FILEES_WC_LOCKS
SELECT local_dir_relpath, locked_levels FROM wc_lock WHERE wc_id = ?1 LIMIT 2

-- STMT_FILEES_TREE_PAIR_INVALID
SELECT 1 WHERE NOT EXISTS (SELECT 1 FROM nodes s
 JOIN nodes del ON del.wc_id = s.wc_id AND del.local_relpath = s.local_relpath
 JOIN nodes d ON d.wc_id = s.wc_id AND d.local_relpath = ?3
 WHERE s.wc_id = ?1 AND s.local_relpath = ?2 AND s.op_depth = 0
 AND s.kind = MAP_DIR AND s.presence = MAP_NORMAL AND s.revision = ?5
 AND del.op_depth = ?6 AND del.presence = MAP_BASE_DELETED AND del.moved_to IS NULL
 AND d.op_depth = ?4 AND d.presence = MAP_NORMAL AND d.kind = MAP_DIR
 AND d.revision = ?5 AND d.repos_id IS s.repos_id AND d.repos_path IS s.repos_path)

-- STMT_FILEES_TREE_COPY_INVALID
SELECT 1 FROM nodes d
LEFT JOIN nodes s ON s.wc_id = d.wc_id AND s.op_depth = 0
 AND s.local_relpath = RELPATH_SKIP_JOIN(?3, ?2, d.local_relpath)
WHERE d.wc_id = ?1 AND (d.local_relpath = ?3 OR IS_STRICT_DESCENDANT_OF(d.local_relpath, ?3))
 AND (s.local_relpath IS NULL OR d.op_depth < ?4 OR d.moved_to IS NOT NULL
 OR s.file_external IS NOT NULL OR s.revision > ?5
 OR NOT ((d.op_depth = ?4 AND d.presence = MAP_NOT_PRESENT AND d.local_relpath <> ?3)
 OR (d.presence IS s.presence AND d.kind IS s.kind AND d.repos_id IS s.repos_id
 AND d.repos_path IS s.repos_path AND d.revision IS s.revision
 AND d.checksum IS s.checksum AND d.properties IS s.properties AND d.depth IS s.depth
 AND d.symlink_target IS s.symlink_target))) LIMIT 1

-- STMT_FILEES_TREE_COPY_MISSING
SELECT 1 FROM nodes s WHERE s.wc_id = ?1 AND s.op_depth = 0
 AND (s.local_relpath = ?2 OR IS_STRICT_DESCENDANT_OF(s.local_relpath, ?2))
 AND (s.file_external IS NOT NULL OR s.revision > ?5
 OR (s.local_relpath = ?2 AND (s.kind <> MAP_DIR OR s.revision <> ?5))
 OR NOT EXISTS (SELECT 1 FROM nodes d WHERE d.wc_id = s.wc_id
 AND d.local_relpath = RELPATH_SKIP_JOIN(?2, ?3, s.local_relpath) AND d.op_depth >= ?4
 AND d.presence IS s.presence AND d.kind IS s.kind AND d.repos_id IS s.repos_id
 AND d.repos_path IS s.repos_path AND d.revision IS s.revision
 AND d.checksum IS s.checksum AND d.properties IS s.properties AND d.depth IS s.depth
 AND d.symlink_target IS s.symlink_target)) LIMIT 1

-- STMT_FILEES_TREE_COPY_REMOVE
DELETE FROM nodes WHERE wc_id = ?1 AND op_depth >= ?3
 AND (local_relpath = ?2 OR IS_STRICT_DESCENDANT_OF(local_relpath, ?2))

-- STMT_FILEES_TREE_FLAT_MISSING
SELECT 1 FROM nodes s WHERE s.wc_id = ?1 AND s.op_depth = 0
 AND (s.local_relpath = ?2 OR IS_STRICT_DESCENDANT_OF(s.local_relpath, ?2))
 AND (s.file_external IS NOT NULL OR s.revision > ?5
 OR (s.local_relpath = ?2 AND (s.kind <> MAP_DIR OR s.revision <> ?5))
 OR NOT EXISTS (SELECT 1 FROM nodes d WHERE d.wc_id = s.wc_id
 AND d.local_relpath = RELPATH_SKIP_JOIN(?2, ?3, s.local_relpath) AND d.op_depth = ?4
 AND d.presence IS s.presence AND d.kind IS s.kind AND d.repos_id IS s.repos_id
 AND d.repos_path IS s.repos_path AND d.revision IS s.revision
 AND d.checksum IS s.checksum AND d.properties IS s.properties AND d.depth IS s.depth
 AND d.symlink_target IS s.symlink_target)) LIMIT 1

-- STMT_FILEES_TREE_COPY_INSERT
INSERT INTO nodes (wc_id, local_relpath, op_depth, parent_relpath,
 repos_id, repos_path, revision, presence, depth, kind, changed_revision,
 changed_date, changed_author, checksum, properties, symlink_target,
 inherited_props, translated_size, last_mod_time)
SELECT wc_id, RELPATH_SKIP_JOIN(?2, ?3, local_relpath), ?4,
 CASE WHEN local_relpath = ?2 THEN ?5 ELSE
 RELPATH_SKIP_JOIN(?2, ?3, parent_relpath) END, repos_id, repos_path, revision,
 presence, depth, kind, changed_revision, changed_date, changed_author,
 checksum, properties, symlink_target, NULL, NULL, NULL
FROM nodes WHERE wc_id = ?1 AND op_depth = 0
 AND (local_relpath = ?2 OR IS_STRICT_DESCENDANT_OF(local_relpath, ?2))
`;
files.set('subversion/libsvn_wc/wc-queries.sql', queries);
let h = load('subversion/libsvn_wc/wc_db.h');
h = replace(h, '\nsvn_error_t *\nsvn_wc__db_base_remove(', `
/* Private FileES guarded file exclusion; work item is created by runtime. */
svn_error_t *
svn_wc__db_filees_exclude(svn_wc__db_t *db, const char *local_abspath,
                        svn_revnum_t revision, svn_skel_t *work_item,
                        apr_pool_t *scratch_pool);

svn_error_t *
svn_wc__db_base_remove(`);
files.set('subversion/libsvn_wc/wc_db.h', h);
h = replace(h, '\n#ifdef __cplusplus\n}\n#endif /* __cplusplus */', `
typedef svn_error_t *(*svn_wc__db_filees_resume_cb_t)(void *, svn_wc__db_t *,
    const char *, const svn_skel_t *, apr_pool_t *);
svn_error_t *svn_wc__db_filees_resume(svn_wc__db_t *, const char *,
    svn_wc__db_filees_resume_cb_t, void *, apr_pool_t *);

#ifdef __cplusplus
}
#endif /* __cplusplus */`);
files.set('subversion/libsvn_wc/wc_db.h', h);
let wq = load('subversion/libsvn_wc/workqueue.c');
// Only a standalone sync-file-flags item has nothing left to chmod when
// the leaf has been removed. File installation and all DB/RA errors remain
// strict. Use the same executor on the first attempt and crash replay.
const flagSig = 'svn_wc__sync_flags_with_props(svn_boolean_t *did_set,';
const flagSigNew = flagSig + '\n                              svn_boolean_t standalone_flags,';
const trans = 'subversion/libsvn_wc/translate.c', transH = 'subversion/libsvn_wc/translate.h';
let th = replace(load(transH), flagSig, flagSigNew);
th = replace(th, '/* Internal version of svn_wc_translated_stream2()', `/* Ignore only a confirmed absent leaf after an isolated attribute change. */
svn_error_t *svn_wc__filees_flag_result(svn_error_t *, svn_boolean_t,
                                        const char *, apr_pool_t *);

/* Internal version of svn_wc_translated_stream2()`);
files.set(transH, th);
let tr = replace(load(trans), flagSig, flagSigNew);
tr = replace(tr, 'svn_error_t *\n' + flagSigNew, `
svn_error_t *
svn_wc__filees_flag_result(svn_error_t *err, svn_boolean_t standalone,
                   const char *path, apr_pool_t *pool)
{
#ifdef WIN32
  if (standalone && err && !err->child &&
      err->apr_err == APR_FROM_OS_ERROR(ERROR_FILE_NOT_FOUND))
    {
      svn_node_kind_t parent, leaf;
      svn_boolean_t special;
      svn_error_t *check = svn_io_check_special_path(
          svn_dirent_dirname(path, pool), &parent, &special, pool);
      if (!check && parent == svn_node_dir && !special)
        {
          check = svn_io_check_special_path(path, &leaf, &special, pool);
          if (!check && leaf == svn_node_none)
            { svn_error_clear(err); return SVN_NO_ERROR; }
        }
      return svn_error_compose_create(err, check);
    }
#endif
  return err;
}

svn_error_t *
` + flagSigNew);
for (const fn of ['read_write','read_only']) {
  const call = `svn_io_set_file_${fn}(local_abspath, FALSE, scratch_pool)`;
  tr = replace(tr, `SVN_ERR(${call});`, `SVN_ERR(svn_wc__filees_flag_result(${call}, standalone_flags, local_abspath, scratch_pool));`);
}
files.set(trans, tr);
// svn_wc_add_lock2 persists the granted token, then calls chmod directly;
// unlock, in contrast, records the replayable sync-file-flags work item.
const admPath = 'subversion/libsvn_wc/adm_ops.c';
let adm = replace(load(admPath), '#include "wc.h"', '#include "wc.h"\n#include "translate.h"');
adm = replace(adm, '  if (needs_lock)\n    SVN_ERR(svn_io_set_file_read_write(local_abspath, FALSE, scratch_pool));',
  '  if (needs_lock)\n    SVN_ERR(svn_wc__filees_flag_result(svn_io_set_file_read_write(local_abspath, FALSE, scratch_pool), TRUE, local_abspath, scratch_pool));');
files.set(admPath, adm);
wq = replace(wq, 'svn_wc__sync_flags_with_props(overwrote_working, db,', 'svn_wc__sync_flags_with_props(overwrote_working, FALSE, db,');
wq = replace(wq, 'svn_wc__sync_flags_with_props(NULL, db,', 'svn_wc__sync_flags_with_props(NULL, TRUE, db,');
wq = replace(wq, 'static svn_error_t *\nrun_file_remove(',
  '#include "filees_projection.inc"\n\nstatic svn_error_t *\nrun_file_remove(');
wq = replace(wq,
  '  /* Remove the path, no worrying if it isn\'t there.  */\n  return svn_error_trace(svn_io_remove_file2(local_abspath, TRUE,',
  `#ifdef WIN32
  if (filees_projection_callback)
    {
      svn_boolean_t handled = FALSE;
      SVN_ERR(filees_projection_callback(filees_projection_baton,
                                         local_abspath, 0, &handled, scratch_pool));
      if (handled)
        return SVN_NO_ERROR;
    }
#endif
  /* Remove the path, no worrying if it isn't there. */
  return svn_error_trace(svn_io_remove_file2(local_abspath, TRUE,`);
wq = replace(wq,
  '  /* Remove the path, no worrying if it isn\'t there.  */\n  if (recursive)',
  `#ifdef WIN32
  if (filees_projection_callback)
    {
      svn_boolean_t handled = FALSE;
      SVN_ERR(filees_projection_callback(filees_projection_baton,
                                         local_abspath, recursive ? 2 : 1,
                                         &handled, scratch_pool));
      if (handled)
        return SVN_NO_ERROR;
    }
#endif
  /* Remove the path, no worrying if it isn't there.  */
  if (recursive)`);
wq = replace(wq, 'static const struct work_item_dispatch dispatch_table[] = {',
  '#include "filees_release.inc"\n\nstatic const struct work_item_dispatch dispatch_table[] = {\n#ifdef WIN32\n  { "filees-remove-verified-v1", run_filees_remove },\n#endif');
files.set('subversion/libsvn_wc/workqueue.c', wq);
let pub = load('subversion/include/private/svn_wc_private.h');
pub = replace(pub, '#ifdef __cplusplus\n}\n#endif /* __cplusplus */', `
/* FileES private ABI v1. Expected source handle is borrowed, never closed.
   Windows only. No ordinary file-remove fallback. */
typedef svn_error_t *(*svn_wc__filees_projection_fn)(void *, const char *, int,
    svn_boolean_t *, apr_pool_t *);
void svn_wc__filees_projection_v1(svn_wc__filees_projection_fn callback,
                                  void *baton);

svn_error_t *
svn_wc__filees_exclude_retained_v1(svn_wc_context_t *wc_ctx,
                                  const char *local_abspath,
                                  const char *retained_abspath,
                                  void *expected_source_handle,
                                  svn_cancel_func_t cancel_func,
                                  void *cancel_baton,
                                  apr_pool_t *scratch_pool);

svn_error_t *
svn_wc__filees_exclude_bound_v1(svn_wc_context_t *wc_ctx,
    const char *local_abspath, const char *retained_abspath, void *expected_source_handle,
    svn_revnum_t expected_revision, const char *expected_uuid, const char *expected_url,
    svn_cancel_func_t cancel_func, void *cancel_baton, apr_pool_t *scratch_pool);

/* Same bound operation, with atomic refusal of any pre-existing work queue. */
svn_error_t *
svn_wc__filees_exclude_idle_bound_v1(svn_wc_context_t *wc_ctx,
    const char *local_abspath, const char *retained_abspath, void *expected_source_handle,
    svn_revnum_t expected_revision, const char *expected_uuid, const char *expected_url,
    svn_cancel_func_t cancel_func, void *cancel_baton, apr_pool_t *scratch_pool);

svn_error_t *
svn_wc__filees_resume_bound_v1(svn_wc_context_t *wc_ctx,
    const char *local_abspath, const char *retained_abspath,
    const char *expected_source_id, svn_revnum_t expected_revision,
    const char *expected_uuid, const char *expected_url,
    svn_cancel_func_t cancel_func, void *cancel_baton, apr_pool_t *scratch_pool);

/* Metadata-only staged mixed-copy normalization under an owned WC lock.
   Not a commit ACK: keeps pristine and ACTUAL data and performs no file IO. */
svn_error_t *
svn_wc__filees_tree_flatten_v1(svn_wc_context_t *wc_ctx,
    const char *source_abspath, const char *destination_abspath,
    svn_revnum_t base, apr_pool_t *scratch_pool);

/* Read-only completeness proof using the DB whose compatibility lock is owned
   by ADM. Must precede roots-only ACK; top-layer info can hide deleted copies. */
svn_error_t *
svn_wc__filees_tree_check_v1(svn_wc_adm_access_t *adm,
    const char *source_abspath, const char *destination_abspath,
    svn_revnum_t base, apr_pool_t *scratch_pool);

#ifdef __cplusplus
}
#endif /* __cplusplus */`);
files.set('subversion/include/private/svn_wc_private.h', pub);
// Modern Expat indents '# define'. Same configure-only fix as the existing SDK.
const generatorPath = 'build/generator/gen_win_dependencies.py';
let generator = read(generatorPath);
for (const version of ['MAJOR', 'MINOR', 'MICRO']) {
  generator = replace(generator, `r'^\\s*#define\\s+XML_${version}_VERSION\\s+(\\d+)'`,
    `r'^\\s*#\\s*define\\s+XML_${version}_VERSION\\s+(\\d+)'`);
}
files.set(generatorPath, generator);
// All source reads/anchors completed before any generated tree is modified.
for (const [p, s] of files) {
  const notice = p.endsWith('.py') ? '# FileES modification: Expat configure compatibility.\n' :
    '/* FileES modification: private conditional file exclusion, 2026-10-06. */\n';
  fs.writeFileSync(path.join(root, p), notice + s);
}
fs.copyFileSync(path.join(__dirname, 'filees_release.inc'), path.join(root, 'subversion/libsvn_wc/filees_release.inc'));
fs.copyFileSync(path.join(__dirname, 'filees_tree.inc'), path.join(root, 'subversion/libsvn_wc/filees_tree.inc'));
fs.copyFileSync(path.join(__dirname, 'filees_projection.inc'), path.join(root, 'subversion/libsvn_wc/filees_projection.inc'));
console.log(`Applied FileES conditional exclusion v1 to ${root}`);
