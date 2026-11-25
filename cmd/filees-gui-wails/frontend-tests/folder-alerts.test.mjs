import test from "node:test";
import assert from "node:assert/strict";
import {readFileSync} from "node:fs";
import {runInNewContext} from "node:vm";
import {folderAlertBadges} from "../frontend/folder-alerts.js";
import {languages} from "../frontend/i18n.js";

const read = name => readFileSync(new URL("../frontend/" + name, import.meta.url), "utf8");
const app = read("app.js");
const canReview = runInNewContext(app.slice(app.indexOf("function canReviewConflicts("), app.indexOf("function conflictReviewAction(")) + "\ncanReviewConflicts");
const repo = {server_id:"S1", id:"one", attached:true, access:"rw", display_name:"<Projekt>", display_state:"attention"};
const snapshot = {connected:true, capabilities:["repo.conflicts.review.v1"], servers:[{id:"S1",display_name:"Serwer A"}]};
const render = (repos,extra) => folderAlertBadges({...snapshot,repositories:repos,...extra}, canReview, key=>key, v=>v.replaceAll("<","&lt;").replaceAll(">","&gt;"));

test("header shortcuts are independent of drawers, scoped per folder and server, and use current capabilities",()=>{
  const other={...repo,id:"two", server_id:"S2",conflicts:2};
  const html=render([repo,other]);
  assert.match(html,/data-repo-id="one" data-server-id="S1" data-action="settings"/);
  assert.match(html,/data-repo-id="two" data-server-id="S2" data-action="review_conflicts"/);
  assert.match(html,/Serwer A/); assert.match(html,/&lt;Projekt&gt;/);
  assert.doesNotMatch(render([other],{capabilities:[]}),/review_conflicts/);
  const blocked={...repo,working_copy_recovery:{phase:"decision_required",retained:[{path:"old.pdf",reason:"ordinary_file"}]}};
  assert.match(render([blocked],{capabilities:["repo.recovery_preserve"]}),/data-action="preserve_recovery"/);
  assert.doesNotMatch(render([blocked],{capabilities:[]}),/data-action="preserve_recovery"/);
  assert.match(render([{...repo,anchor_damage_entries:2}]),/data-action="repair_anchor"/);
  assert.match(render([{...repo,server_deleted:true,local_copy_preserved:true}]),/data-action="copy-info"/);
  assert.match(render([{...repo,server_deleted:true}]),/data-action="journal"/);
  assert.match(render([{...repo,display_state:"revoked"}]),/data-action="settings"/);
  assert.equal(render([{...repo,attached:false,attachment_policy:"optional",display_state:"revoked"}]),"");
});

test("resolved errors, old journal entries, existing decision banners and temporary waits do not generate badges",()=>{
  assert.equal(render([repo],{stale:true}),"");
  assert.equal(render([repo],{connected:false}),"");
  for(const display_state of ["active","paused","busy","offline","initializing"]) {
    assert.equal(render([{...repo,display_state}],{journal:[{emphasized:true,repo_id:repo.id}]}),"");
  }
  assert.equal(render([{...repo,intent_resolution_required:true},{...repo,commit_recovery_required:true}]),"");
  for(const lang of languages) assert.ok(lang.messages["folderAlerts.label"],lang.code);
});

test("badges use the existing controller or read-only view and never need a repository row",()=>{
  const calls=[];
  let click;
  const source=app.slice(app.indexOf('$("#folder-alerts").addEventListener'),app.indexOf('$("#intent-alerts").addEventListener'));
  runInNewContext(source,{$:()=>({addEventListener:(_,cb)=>{click=cb;}}),openJournal:()=>calls.push("journal"),preserveRecovery:b=>calls.push([b.dataset.action,b.dataset.serverId,b.dataset.repoId]),openDeletedCopyInfo:b=>calls.push(b.dataset.action),triggerAction:b=>calls.push([b.dataset.action,b.dataset.serverId,b.dataset.repoId])});
  for(const action of ["review_conflicts","settings","preserve_recovery","copy-info","journal"]) click({target:{closest:()=>({dataset:{action,serverId:"S2",repoId:"two"}})}});
  assert.deepEqual(calls,[["review_conflicts","S2","two"],["settings","S2","two"],["preserve_recovery","S2","two"],"copy-info","journal"]);
  assert.match(read("index.html"),/id="notification-dock"[^>]*>\s*<aside id="folder-alerts"/);
});
