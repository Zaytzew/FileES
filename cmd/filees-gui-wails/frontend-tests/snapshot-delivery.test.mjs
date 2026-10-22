import test from "node:test";
import assert from "node:assert/strict";
import {createSnapshotReceiver} from "../frontend/snapshot-delivery.js";

const tick = () => new Promise(resolve => setImmediate(resolve));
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
