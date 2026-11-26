// From the project root: node tools/desktop-memory-analysis/scan-overlay.cjs
// Build/test with -overlay <printed JSON>. Never edits the three source files.
'use strict';
const fs = require('node:fs'), path = require('node:path');
const abs = p => path.resolve(p);
const out = fs.mkdtempSync(abs('tmp/scan-meter-'));
const Replace = {};
function instrument(p, edits) {
  let s = fs.readFileSync(p, 'utf8').replace(/\r\n/g, '\n');
  for (const [before, after] of edits) {
    if (s.split(before).length !== 2) throw Error('Changed or ambiguous measurement site: '+p+' '+before);
    s = s.replace(before, ()=>after);
  }
  const dst = path.join(out,path.basename(p));
  fs.writeFileSync(dst,s);
  Replace[abs(p)] = dst;
}
const injectImport = ['"filees/pkg/ipcserver"', '"filees/pkg/ipcserver"\n\thostruntime "filees/pkg/runtime"'];
instrument('pkg/watcher/watcher.go',[
  ['if err := filepath.WalkDir(s.wc, walkFn); err != nil {','finishWalk := hostruntime.ScanMeterBegin(0)\n\twalkErr := filepath.WalkDir(s.wc, walkFn)\n\tfinishWalk(0)\n\tif walkErr != nil {'],
]);
instrument('cmd/filees/explorer_anchor_state.go',[
  injectImport,
  ['if local.begin(now, generation+dbChanges) {','if local.begin(now, generation+dbChanges) {\n\t\t\tif !local.pass && local.retry == 0 { hostruntime.ScanMeterPass(false) }'],
  ['if !more && failure == nil {','if !more && failure == nil {\n\t\t\t\tif ctx.Err() == nil { hostruntime.ScanMeterPass(true) }'],
  ['err := filepath.WalkDir(root, func(abs string, entry fs.DirEntry, walkErr error) error {','finishWalk := hostruntime.ScanMeterBegin(1)\n\terr := filepath.WalkDir(root, func(abs string, entry fs.DirEntry, walkErr error) error {'],
  ['if fullPass && err == nil {','finishWalk(0)\n\tif fullPass && err == nil {'],
]);
instrument('cmd/filees/explorer_anchor_tree_windows.go',[
  injectImport,
  ['if _, err = io.Copy(h, file); err != nil {','finishHash := hostruntime.ScanMeterBegin(2)\n\t\tn, copyErr := io.Copy(h, file)\n\t\tfinishHash(n)\n\t\tif err = copyErr; err != nil {'],
]);
for(const [name,src] of [['scanmeter_overlay.go','scan-meter.go.in'],['scanmeter_overlay_test.go','scan-meter-test.go.in']]){
  const virtual=abs('pkg/runtime/'+name);
  if(fs.existsSync(virtual)) throw Error('Refusing to shadow '+virtual);
  const dst=path.join(out,name); fs.copyFileSync(path.join(__dirname,src),dst); Replace[virtual]=dst;
}
const manifest=path.join(out,'overlay.json');
fs.writeFileSync(manifest,JSON.stringify({Replace})); console.log(manifest);
