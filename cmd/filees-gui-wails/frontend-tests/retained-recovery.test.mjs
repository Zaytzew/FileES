import test from "node:test";
import assert from "node:assert/strict";
import {retainedRecovery} from "../frontend/retained-recovery.js";
import {reconcileProgressLine} from "../frontend/import-progress.js";
import {queueSummary} from "../frontend/queue-state.js";
import {languages,translate} from "../frontend/i18n.js";
const escape = s => String(s).replaceAll("&","&amp;").replaceAll("<","&lt;").replaceAll('"',"&quot;");
const catalogues=Object.fromEntries(languages.map(l=>[l.code,l.messages]));
test("retained files are explicit, escaped and translated without granting an action",()=>{
 for(const l of languages){
  const t=(k,a)=>translate(catalogues,l.code,k,a);
  const repo={attached:true,display_state:"attention",cycle:{phase:"waiting"},
   working_copy_recovery:{phase:"decision_required",retained_total:4,revision:54,retained:[
    {path:'Camera/<img src=x onerror=alert(1)>.jpg',reason:"remote_deleted"},
    {path:"Camera/b.jpg",reason:"remote_changed"},
    {path:"Camera/c.jpg",reason:"future_reason"}]}};
  const html=retainedRecovery(repo,t,escape);
  assert.ok(html.includes("&lt;img"));
  assert.ok(html.includes("Camera/b.jpg"));
  assert.ok(html.includes(t("retained.more",{count:1})));
  assert.doesNotMatch(html,/<img|data-action|\[retained\.|\{count\}/);
  assert.ok(html.includes(t("retained.unverified")));
  assert.equal(reconcileProgressLine(repo,t),t("progress.localRecovery.decision_required"));
  assert.equal(queueSummary({connected:true,repositories:[repo]},t,String).note,t("progress.localRecovery.decision_required"));
  repo.working_copy_recovery.phase="waiting";
  assert.ok(retainedRecovery(repo,t,escape).includes(t("retained.lastKnown")));
 }
 assert.equal(retainedRecovery({},()=>"",escape),"");
});

test("preservation is an explicit capability-gated action in every language",()=>{
 for(const l of languages){
  const t=(k,a)=>translate(catalogues,l.code,k,a);
  const repo={working_copy_recovery:{phase:"decision_required",retained:[{path:"local.dwg",reason:"remote_deleted"}]}};
  assert.doesNotMatch(retainedRecovery(repo,t,escape,false),/data-action/);
  const html=retainedRecovery(repo,t,escape,true);
  assert.match(html,/data-action="preserve_recovery"/);
  assert.ok(html.includes(t("retained.preserve")));
  assert.doesNotMatch(html,/\[retained\./);
 }
});
