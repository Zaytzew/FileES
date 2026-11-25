// Per-build comparison: GUI and daemon sessions grouped by executable hash,
// named by release when a map from release-hashes.sh is given.
//   node builds.cjs <collected.json> [release-map.txt] [minHours=6]
// Columns per session: private-memory slope (MB/day, Theil–Sen over hourly
// medians after a 30-minute warm-up), WebView2 slope for GUI sessions, mean CPU
// (% of one core) and mean write rate (MB/s). The last line of each group is
// the median over its sessions.
const fs = require('fs');
const data = JSON.parse(fs.readFileSync(process.argv[2], 'utf8'));
const mapFile = process.argv[3] && !/^\d+(\.\d+)?$/.test(process.argv[3]) ? process.argv[3] : null;
const minHours = Number((mapFile ? process.argv[4] : process.argv[3]) || 6);
const MB = 1 << 20, H = 3600e3, D = 24 * H;

const median = a => { const s = a.filter(Number.isFinite).sort((x, y) => x - y), n = s.length; return n ? (n % 2 ? s[(n - 1) / 2] : (s[n / 2 - 1] + s[n / 2]) / 2) : NaN; };
function hourly(points) {
  const b = new Map();
  for (const [t, v] of points) { const h = Math.floor(t / H); if (!b.has(h)) b.set(h, []); b.get(h).push(v); }
  return [...b].map(([h, v]) => [h * H, median(v)]).sort((x, y) => x[0] - y[0]);
}
function theilSen(pts) {
  const slopes = [], step = Math.max(1, Math.floor(pts.length / 120));
  for (let i = 0; i < pts.length; i += step) for (let j = i + step; j < pts.length; j += step) slopes.push((pts[j][1] - pts[i][1]) / (pts[j][0] - pts[i][0]));
  return median(slopes) * D;
}

const releases = new Map();
if (mapFile) for (const line of fs.readFileSync(mapFile, 'utf8').split(/\r?\n/)) {
  const [hash, release] = line.trim().split(/\s+/);
  if (hash && release) releases.set(hash.toLowerCase(), release);
}
const hashOf = new Map(); // name|pid|started_utc -> sha256
for (const s of data.starts) hashOf.set(s.process_name + '|' + s.pid + '|' + s.started_utc, (s.image_sha256_at_observation || '').toLowerCase());

const groups = new Map();
for (const s of data.series) {
  if (s.name !== 'filees-gui-wails' && s.name !== 'filees') continue;
  const t0 = Date.parse(s.start);
  const warm = s.points.filter(p => p[0] - t0 >= 0.5 * H);
  if (warm.length < 10 || (warm[warm.length - 1][0] - warm[0][0]) / H < minHours) continue;
  const a = warm[0], b = warm[warm.length - 1], secs = (b[0] - a[0]) / 1000;
  const row = {
    start: s.start.slice(0, 16).replace('T', ' '), hours: secs / 3600,
    priv: theilSen(hourly(warm.map(p => [p[0], p[1]]))) / MB,
    cpu: (b[5] - a[5]) / (secs * 1000) * 100,
    write: ((b[7] || 0) - (a[7] || 0)) / secs / MB,
    webview: NaN,
  };
  if (s.name === 'filees-gui-wails') {
    const wv = data.samples.filter(x => x.t >= a[0] && x.t <= b[0] && x.ok && x.wvCount > 0).map(x => [x.t, x.wvPrivate]);
    if (wv.length >= 20) row.webview = theilSen(hourly(wv)) / MB;
  }
  const hash = hashOf.get(s.name + '|' + s.pid + '|' + s.start) || '';
  const build = releases.get(hash) || (hash ? 'dev ' + hash.slice(0, 12) : 'unknown');
  const key = s.name + '\t' + build;
  if (!groups.has(key)) groups.set(key, { name: s.name, build, first: row.start, rows: [] });
  groups.get(key).rows.push(row);
}

const f = (x, w, d = 0) => (Number.isFinite(x) ? x.toFixed(d) : '-').padStart(w);
for (const name of ['filees-gui-wails', 'filees']) {
  console.log(`\n== ${name}: sessions of at least ${minHours} h, grouped by build`);
  console.log('build                 session start     hours  MB/day  WebView2 MB/day  CPU%  write MB/s');
  for (const g of [...groups.values()].filter(g => g.name === name).sort((x, y) => x.first.localeCompare(y.first))) {
    for (const r of g.rows) console.log(`${g.build.padEnd(20)}  ${r.start}  ${f(r.hours, 5)}  ${f(r.priv, 6)}  ${f(r.webview, 15)}  ${f(r.cpu, 4)}  ${f(r.write, 9, 1)}`);
    if (g.rows.length > 1) {
      const m = k => median(g.rows.map(r => r[k]));
      console.log(`${(g.build + ' median').padEnd(20)}  ${String(g.rows.length + ' sessions').padEnd(16)}  ${f(m('hours'), 5)}  ${f(m('priv'), 6)}  ${f(m('webview'), 15)}  ${f(m('cpu'), 4)}  ${f(m('write'), 9, 1)}`);
    }
  }
}
