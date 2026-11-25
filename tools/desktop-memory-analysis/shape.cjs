// Hour-by-hour shape of chosen GUI instances, with the WebView2 total and activity.
const fs = require('fs');
const data = JSON.parse(fs.readFileSync(process.argv[2], 'utf8'));
const pids = process.argv.slice(3).map(Number);
const MB = 1 << 20, H = 3600e3;
const wv = data.samples;
for (const pid of pids) {
  const s = data.series.find(x => x.name === 'filees-gui-wails' && x.pid === pid);
  if (!s) { console.log('no', pid); continue; }
  const d = data.series.find(x => x.name === 'filees' && Math.abs(Date.parse(x.start) - Date.parse(s.start)) < 120e3 && x.points.length > 50);
  console.log(`\n== GUI ${pid} start ${s.start}  (daemon ${d ? d.pid : '-'})`);
  console.log('local hour        guiMB  dGUI  wvMB  nWV  guiCPU%  guiWr MB/s  daemonMB  dThr');
  const pts = s.points;
  let prev = null;
  for (let t = pts[0][0]; t <= pts[pts.length - 1][0]; t += 2 * H) {
    const win = pts.filter(p => p[0] >= t && p[0] < t + 2 * H);
    if (win.length < 3) continue;
    const a = win[0], b = win[win.length - 1];
    const priv = win[win.length - 1][1] / MB;
    const cpu = (b[5] - a[5]) / (b[0] - a[0]) * 100;
    const wr = ((b[7] || 0) - (a[7] || 0)) / ((b[0] - a[0]) / 1000) / MB;
    const ws = wv.filter(x => x.t >= t && x.t < t + 2 * H && x.ok);
    const wvMB = ws.length ? ws[ws.length - 1].wvPrivate / MB : NaN;
    const nwv = ws.length ? ws[ws.length - 1].wvCount : NaN;
    let dm = '-', dthr = '-';
    if (d) { const dw = d.points.filter(p => p[0] >= t && p[0] < t + 2 * H); if (dw.length) { dm = (dw[dw.length - 1][1] / MB).toFixed(0); dthr = dw[dw.length - 1][4]; } }
    const local = new Date(t + 3600e3).toISOString().slice(5, 16).replace('T', ' ');
    console.log(`${local}     ${priv.toFixed(0).padStart(5)} ${prev === null ? '    ' : (priv - prev).toFixed(0).padStart(5)} ${wvMB.toFixed(0).padStart(5)} ${String(nwv).padStart(4)} ${cpu.toFixed(1).padStart(8)} ${wr.toFixed(2).padStart(10)} ${String(dm).padStart(9)} ${String(dthr).padStart(5)}`);
    prev = priv;
  }
}
