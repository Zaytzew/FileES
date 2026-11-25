// Per-instance trend table for long-lived FileES processes and the GUI's WebView2 set.
const fs = require('fs');
const data = JSON.parse(fs.readFileSync(process.argv[2], 'utf8'));
const MB = 1 << 20, H = 3600e3, D = 24 * H;
const minHours = Number(process.argv[3] || 6);

function median(a) { const s = [...a].sort((x, y) => x - y); const n = s.length; return n ? (n % 2 ? s[(n - 1) / 2] : (s[n / 2 - 1] + s[n / 2]) / 2) : NaN; }
// Hourly medians, then Theil–Sen slope in units per day.
function hourly(points, idx) {
  const buckets = new Map();
  for (const p of points) { const h = Math.floor(p[0] / H); if (!buckets.has(h)) buckets.set(h, []); buckets.get(h).push(p[idx]); }
  return [...buckets.entries()].map(([h, v]) => [h * H, median(v)]).sort((a, b) => a[0] - b[0]);
}
function theilSen(pts) {
  const slopes = [];
  const step = Math.max(1, Math.floor(pts.length / 120));
  for (let i = 0; i < pts.length; i += step) for (let j = i + step; j < pts.length; j += step) if (pts[j][0] !== pts[i][0]) slopes.push((pts[j][1] - pts[i][1]) / (pts[j][0] - pts[i][0]));
  return median(slopes) * D;
}
function fmt(x, d = 0) { return Number.isFinite(x) ? x.toFixed(d) : '-'; }

const rows = [];
for (const s of data.series) {
  const pts = s.points;
  if (pts.length < 10) continue;
  const span = (pts[pts.length - 1][0] - pts[0][0]) / H;
  if (span < minHours) continue;
  const t0 = Date.parse(s.start);
  const warm = pts.filter(p => p[0] - t0 >= 0.5 * H);
  if (warm.length < 10) continue;
  const first = warm.filter(p => p[0] - warm[0][0] < H), last = warm.filter(p => warm[warm.length - 1][0] - p[0] < H);
  const hp = hourly(warm, 1), hh = hourly(warm, 3), hw = hourly(warm, 2);
  rows.push({ name: s.name, pid: s.pid, start: s.start.slice(5, 16).replace('T', ' '), uptimeH: (pts[pts.length - 1][0] - t0) / H, observedH: span, n: pts.length,
    privFirst: median(first.map(p => p[1])) / MB, privLast: median(last.map(p => p[1])) / MB, privMax: Math.max(...pts.map(p => p[1])) / MB,
    slopePriv: theilSen(hp) / MB, slopeWs: theilSen(hw) / MB, hFirst: median(first.map(p => p[3])), hLast: median(last.map(p => p[3])), slopeH: theilSen(hh),
    thrFirst: median(first.map(p => p[4])), thrLast: median(last.map(p => p[4])),
    cpuH: (pts[pts.length - 1][5] - pts[0][5]) / H, writeGB: ((pts[pts.length - 1][7] || 0) - (pts[0][7] || 0)) / 2 ** 30, image: s.image });
}
rows.sort((a, b) => a.name.localeCompare(b.name) || a.start.localeCompare(b.start));
console.log('name             pid    start        upH  obsH    n  privMB first→last (max)  MB/day  ws MB/day  handles first→last /day  thr      cpuH  wrGB');
for (const r of rows) {
  console.log([r.name.padEnd(16), String(r.pid).padStart(6), r.start, fmt(r.uptimeH).padStart(5), fmt(r.observedH).padStart(5), String(r.n).padStart(5),
    (fmt(r.privFirst) + '→' + fmt(r.privLast) + ' (' + fmt(r.privMax) + ')').padStart(20), fmt(r.slopePriv, 1).padStart(7), fmt(r.slopeWs, 1).padStart(8),
    (fmt(r.hFirst) + '→' + fmt(r.hLast)).padStart(12), fmt(r.slopeH, 0).padStart(6), (fmt(r.thrFirst) + '→' + fmt(r.thrLast)).padStart(8),
    fmt(r.cpuH, 2).padStart(6), fmt(r.writeGB, 1).padStart(6)].join(' '));
}
const images = [...new Set(rows.map(r => r.name + ' ' + r.image))];
console.log('\nimages:'); for (const i of images) console.log(' ', i);
