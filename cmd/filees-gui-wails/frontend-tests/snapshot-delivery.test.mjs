import test from "node:test";
import assert from "node:assert/strict";
import {readFileSync} from "node:fs";
import vm from "node:vm";
import {createSnapshotReceiver} from "../frontend/snapshot-delivery.js";

const tick = () => new Promise(resolve => setImmediate(resolve));
const full = revision => ({revision, connected:true, repositories:[{id:"r",server_id:"s",cycle:{cycle_id:1,phase:"idle",last_tick_at:"old"}}]});
const patch = (clock_base, revision) => ({clock_base,revision,last_refresh:"now",next_cycle_at:"",uptime_sec:10,
  clocks:[{index:0,id:"r",server_id:"s",cycle:{cycle_id:2,phase:"idle"}}]});

test("dashboard action submits the post-clock revision on the first click", async () => {
  const source=readFileSync(new URL("../frontend/app.js",import.meta.url),"utf8");
  const functionBody=source.match(/let virtualFoldersBusy = false;[\s\S]*?\n}/)[0];
  const wiring=source.match(/const receiveSnapshot = createSnapshotReceiver\(\{[\s\S]*?\n\}\);/)[0];
  const calls=[];let pulled=null;
  const ctx=vm.createContext({createSnapshotReceiver,console,$:()=>({}),t:k=>k,dateTime:String,shortDateTime:String,
    renderRepositories(){}, showToast(){}, SettingsService:{DashboardVirtualFolders:(...args)=>{calls.push(args);return {accepted:true}}},
    GUIService:{PullDashboardClock:async()=>pulled,AcknowledgeClockView(){}, Refresh:()=>Promise.resolve()}});
  vm.runInContext("let currentSnapshot; function render(s){currentSnapshot=s}\n"+functionBody+"\n"+wiring,ctx);
  const receive=vm.runInContext("receiveSnapshot",ctx), click=vm.runInContext("toggleVirtualFolders",ctx);
  receive({...full(2),servers:[{id:"s",virtual_folders:{enabled:false}}]});await tick();
  receive(patch(2,7));await tick();await click("s");
  assert.deepEqual(calls,[["s",true,7]]);
  pulled=patch(7,12);await click("s");
  assert.deepEqual(calls,[["s",true,7],["s",true,12]]);
  // A semantic publication during the read-only preflight must not silently
  // rebase the original gesture onto newer permissions.
  ctx.GUIService.PullDashboardClock=async()=>{receive({...full(14),servers:[]});return null};
  await click("s");
  assert.equal(calls.length,2);
});

test("clock delivery advances the gesture revision without repainting folders or mutating its base", async () => {
  const first = full(2), renders=[], receipts=[]; let displayed;
  const receive=createSnapshotReceiver({render:s=>{renders.push("full");displayed=s},renderClock:s=>{renders.push("clock");displayed=s},
    acknowledge:r=>receipts.push(r), onError:assert.fail});
  receive(first); await tick(); receive(patch(2,7)); await tick();
  assert.deepEqual(renders,["full","clock"]); assert.deepEqual(receipts,[2,7]);
  assert.equal(displayed.revision,7); assert.equal(displayed.repositories[0].cycle.last_tick_at,undefined);
  assert.equal(first.repositories[0].cycle.last_tick_at,"old");
});

test("wrong base or row identity pulls a full view, never acknowledges the rejected patch", async () => {
  for (const modify of [d=>d.clock_base--,d=>d.clocks[0].id="wrong"]) {
    const receipts=[], renders=[]; const d=patch(2,7); modify(d);
    const receive=createSnapshotReceiver({render:s=>renders.push(s.revision),renderClock:assert.fail,
      acknowledge:r=>receipts.push(r),recover:()=>full(9),onError:()=>{}});
    receive(full(2)); await tick(); receive(d); await tick();
    assert.deepEqual(receipts,[2,9]); assert.deepEqual(renders,[2,9]);
  }
});

test("lost receipt forces full recovery and delivery continues", async () => {
  const receipts=[], renders=[]; const receive=createSnapshotReceiver({render:s=>renders.push(s.revision),
    acknowledge:r=>{receipts.push(r); if(r===1) return new Promise(()=>{})}, recover:()=>full(3), timeoutMs:5,onError:()=>{}});
  receive(full(1)); await new Promise(r=>setTimeout(r,30)); receive(patch(3,4)); await tick();
  assert.deepEqual(receipts,[1,3,4]); assert.deepEqual(renders,[1,3,4]);
});
test("slow renderer delivery retains only the latest of ten thousand views", async () => {
  const rendered = [], acks = [];
  let release;
  const blocked = new Promise(resolve => { release = resolve; });
  const receive = createSnapshotReceiver({
    render: s => rendered.push(s.revision),
    acknowledge: revision => { acks.push(revision); return revision === 1 ? blocked : Promise.resolve(); },
    onError: error => { throw error; },
  });
  for (let revision = 1; revision <= 10000; revision++) receive({revision});
  assert.deepEqual(rendered, [1]);
  release();
  await tick();
  assert.deepEqual(rendered, [1, 10000]);
  assert.deepEqual(acks, [1, 10000]);
  receive({revision: 2}); // late bootstrap response must not roll back a new event
  await tick();
  assert.deepEqual(rendered, [1, 10000]);
});

test("failed rendering never acknowledges the view", async () => {
  const errors = [], acks = [];
  const receive = createSnapshotReceiver({render: () => { throw new Error("renderer failed"); },
    acknowledge: revision => acks.push(revision), onError: error => errors.push(error.message)});
  receive({revision: 1});
  await tick();
  assert.deepEqual(acks, []);
  assert.deepEqual(errors, ["renderer failed"]);
});
