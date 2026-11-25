// Aggregates desktop memory watcher samples into per-process series.
const fs = require('fs');
const path = require('path');
const root = process.argv[2];
const out = process.argv[3];

function walk(dir, files = []) {
  for (const e of fs.readdirSync(dir, { withFileTypes: true })) {
    const p = path.join(dir, e.name);
    if (e.isDirectory()) walk(p, files);
    else if (e.name.endsWith('.json') && !e.name.endsWith('.marker.json')) files.push(p);
  }
  return files;
}

const files = walk(path.join(root, 'samples')).sort();
const perDay = {};
const series = new Map(); // key name|pid|start -> {name,pid,start,image,points:[]}
const samples = []; // {t, webviewOk, errors, wvPrivate, wvCount, sys}
let bad = 0;
for (const f of files) {
  let s;
  try { s = JSON.parse(fs.readFileSync(f, 'utf8').replace(/^﻿/, '')); } catch { bad++; continue; }
  const t = Date.parse(s.sampled_utc);
  const day = s.sampled_utc.slice(0, 10);
  perDay[day] = (perDay[day] || 0) + 1;
  let wvPrivate = 0, wvWs = 0, wvCount = 0, wvHandles = 0;
  for (const p of s.processes || []) {
    if (p.name === 'msedgewebview2') { wvPrivate += p.private_bytes; wvWs += p.working_set_bytes; wvHandles += p.handles; wvCount++; }
    const key = p.name + '|' + p.pid + '|' + p.started_utc;
    if (!series.has(key)) series.set(key, { name: p.name, pid: p.pid, start: p.started_utc, image: p.image, version: p.image_version, points: [] });
    series.get(key).points.push([t, p.private_bytes, p.working_set_bytes, p.handles, p.threads, p.cpu_milliseconds, p.read_bytes, p.write_bytes]);
  }
  samples.push({ t, ok: s.webview_discovery === 'available' && !(s.errors || []).length, errors: (s.errors || []).length, wvPrivate, wvWs, wvCount, wvHandles,
    committed: s.system_memory && s.system_memory.committed_bytes, freePhys: s.system_memory && s.system_memory.free_physical_bytes });
}
const starts = fs.readdirSync(path.join(root, 'starts')).map(n => JSON.parse(fs.readFileSync(path.join(root, 'starts', n), 'utf8').replace(/^﻿/, '')));
fs.writeFileSync(out, JSON.stringify({ files: files.length, bad, perDay, starts,
  series: [...series.values()].map(s => ({ ...s, points: s.points.sort((a, b) => a[0] - b[0]) })), samples }));
console.log('files', files.length, 'bad', bad, 'series', series.size, 'starts', starts.length);
console.log(JSON.stringify(perDay));
console.log(JSON.stringify(starts[0]));
