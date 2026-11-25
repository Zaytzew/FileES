// WebView2 total per GUI session: private MB first hour -> last hour and Theil-Sen MB/day.
const fs = require('fs');
const data = JSON.parse(fs.readFileSync(process.argv[2], 'utf8'));
const MB = 1 << 20, H = 3600e3, D = 24 * H;
const median = a => { const s = [...a].sort((x, y) => x - y), n = s.length; return n ? (n % 2 ? s[(n - 1) / 2] : (s[n / 2 - 1] + s[n / 2]) / 2) : NaN; };
function theilSen(pts) {
  const slopes = [], step = Math.max(1, Math.floor(pts.length / 120));
  for (let i = 0; i < pts.length; i += step) for (let j = i + step; j < pts.length; j += step) slopes.push((pts[j][1] - pts[i][1]) / (pts[j][0] - pts[i][0]));
  return median(slopes) * D;
}
for (const g of data.series.filter(s => s.name === 'filees-gui-wails')) {
  const a = g.points[0][0], b = g.points[g.points.length - 1][0];
  if ((b - a) / H < 6) continue;
  const t0 = Date.parse(g.start) + 0.5 * H;
  const ws = data.samples.filter(s => s.t >= t0 && s.t <= b && s.ok && s.wvCount > 0);
  if (ws.length < 20) continue;
  const buckets = new Map();
  for (const s of ws) { const h = Math.floor(s.t / H); if (!buckets.has(h)) buckets.set(h, []); buckets.get(h).push(s.wvPrivate); }
  const hp = [...buckets.entries()].map(([h, v]) => [h * H, median(v)]).sort((x, y) => x[0] - y[0]);
  const first = median(ws.filter(s => s.t - ws[0].t < H).map(s => s.wvPrivate)) / MB;
  const last = median(ws.filter(s => ws[ws.length - 1].t - s.t < H).map(s => s.wvPrivate)) / MB;
  const counts = median(ws.map(s => s.wvCount));
  console.log(`${g.start.slice(5, 16)} gui ${String(g.pid).padStart(6)}  webview ${first.toFixed(0).padStart(5)} -> ${last.toFixed(0).padStart(5)} MB  ${(theilSen(hp) / MB).toFixed(0).padStart(5)} MB/day  procs ${counts}`);
}
