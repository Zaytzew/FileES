import test from "node:test";
import assert from "node:assert/strict";
import {queuePreparing, queuedChangesLine, queueSummary} from "../frontend/queue-state.js";
import {languages} from "../frontend/i18n.js";
const t = key => key;
const ready = {attached:true,display_state:"active",cycle:{phase:"waiting",cycle_id:0}};

test("zero uploads never claims that an unfinished local SVN operation is complete",()=>{
  const result=queueSummary({connected:true,repositories:[{...ready,working_copy_recovery:{phase:"blocked"}}]},t,String);
  assert.deepEqual(result,{value:0,note:"progress.localRecovery.blocked"});
});

test("initial incremental scan hides partial counts and bytes until complete",()=>{
  const snapshot={connected:true,stale:true,repositories:[{...ready,pending_files:900}],
    queue_scan:{observed:1,total:60,files:2,bytes:30}};
  assert.deepEqual(queueSummary(snapshot,t,String),{value:"…",note:"summary.loading"});
  assert.deepEqual(queueSummary({...snapshot,queue_scan:{observed:0,total:60,files:0,bytes:0}},t,String),
    {value:"…",note:"summary.loading"});
  assert.equal(queueSummary({...snapshot,connected:false},t,String).value,900);
  assert.equal(queueSummary({...snapshot,stale:false,queue_scan:null,repositories:[ready]},t,String).value,0);
  for (const files of [0,4,5000]) {
    const bytesMustNotBeFormatted = () => { throw new Error("partial bytes must not be displayed"); };
    assert.deepEqual(queueSummary({...snapshot,queue_scan:{observed:59,total:60,files,bytes:102400}},t,bytesMustNotBeFormatted),
      {value:"…",note:"summary.loading"});
  }
});

test("startup does not declare an empty queue before local runtime is ready",()=>{
  for(const repo of [
    {attached:false,local_copy_presence:"present",display_state:"unattached"},
    {...ready,cycle:{}}, {...ready,display_state:"initializing"},
    {local_copy_presence:"checking"},
  ]) {
    assert.equal(queuePreparing(repo),true);
    assert.deepEqual(queueSummary({connected:true,repositories:[repo]},t,String),{value:"…",note:"summary.loading"});
  }
  assert.equal(queuePreparing(ready),false); // cycle zero with scheduled runtime is ready
  assert.deepEqual(queueSummary({connected:true,repositories:[ready]},t,String),{value:0,note:"summary.emptyQueue"});
  assert.deepEqual(queueSummary({connected:true,repositories:[ready,{local_copy_presence:"present",pending_files:1,pending_bytes:10}]},t,String),{value:"…",note:"summary.loading"});
  assert.equal(queuedChangesLine({...ready,display_state:"initializing",pending_files:4,pending_bytes:10},t,String),"summary.loading");
});

test("remote, missing, shelf and offline folders never spin indefinitely",()=>{
  for(const repo of [{display_state:"unattached"}, {...ready,local_copy_presence:"unavailable"}, {...ready,purpose:"upload_shelf"}, {...ready,display_state:"offline"}]) assert.equal(queuePreparing(repo),false);
  const snapshot={connected:false,repositories:[{...ready,pending_files:1,pending_bytes:10}]};
  assert.match(queueSummary(snapshot,t,String).note,/summary.lastKnown/);
  assert.match(queueSummary({...snapshot,connected:true,stale:true},t,String).note,/summary.lastKnown/);
});

test("blocked pending work is distinguished from ordinary waiting",()=>{
  for(const [display_state,key] of [["attention","attention"],["offline","offline"],["paused","paused"]]) {
    const repo={...ready,display_state,pending_files:1,pending_bytes:10809858};
    assert.equal(queuedChangesLine(repo,t,String),`1 · 10809858 · queue.${key}`);
    if(key==="attention") assert.match(queueSummary({connected:true,repositories:[repo]},t,String).note,/queue.attention/);
  }
  assert.equal(queuedChangesLine({...ready,pending_files:1,pending_bytes:10},t,String),"1 · 10");
  for(const language of languages) for(const key of ["loading","attention","offline","paused"]) assert.equal(typeof language.messages[`queue.${key}`],"string");
  for(const language of languages) for(const key of ["summary.loading","summary.dataUnavailable"]) assert.equal(typeof language.messages[key],"string");
});
