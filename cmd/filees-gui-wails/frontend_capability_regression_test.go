package main

import (
	"os/exec"
	"strings"
	"testing"
)

func TestFrontendKeepsOldDaemonHistoryAndShelfReadableWithoutUnsupportedActions(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node unavailable")
	}
	part := func(source, name string) string {
		t.Helper()
		start := strings.Index(source, name)
		if start < 0 {
			t.Fatal(name)
		}
		end := strings.Index(source[start:], "\n}\n")
		if end < 0 {
			t.Fatal("function end", name)
		}
		return source[start:start+end+2] + "\n"
	}
	timeSource := embeddedFrontendFile(t, "frontend/timemachine.js")
	shelfSource := embeddedFrontendFile(t, "frontend/repository.js")
	program := `const assert=require('node:assert/strict');
const nodes=new Map();function $(id){if(!nodes.has(id))nodes.set(id,{hidden:false,value:'',replaceChildren(){},classList:{toggle(){}}});return nodes.get(id)}
const document={hidden:false,createElement(){return {}},body:{classList:{toggle(){}}}};
const window={clearTimeout(){},setTimeout(){throw Error('unexpected indexing poll')}};
const state={repo:null,token:0,expanded:new Map(),selection:new Map()};const repoKey=r=>r.repo_id;
let supported=false,densityCalls=0,resolved=0,tab='';
const TimeMachine={Repositories:async()=>[{server_id:'s',repo_id:'r',name:'Project',density_available:supported}],Density:async()=>{densityCalls++;return {buckets:[],indexing:false}}};
const renderAll=()=>{},renderChart=()=>{},renderSlider=()=>{},parseBars=b=>b,offsetMinutes=()=>0;
const toast=()=>{throw Error('unexpected toast')},errorText=String;
const resolveMoment=async()=>{resolved++;state.snapshot={snapshot_id:'snap'}};
const withSnapshot=async f=>f('snap');const showTab=t=>tab=t;
` + part(timeSource, "async function loadRepositories(") + part(timeSource, "async function openRepository(") + part(timeSource, "async function loadDensity(") + `
let currentSnapshot={shelf_can_fetch:false,shelf_can_import:false};const escapeHTML=String,labelHTML=x=>x,shelfTime=()=>'';
` + part(shelfSource, "function shelfCard(") + `
(async()=>{
await loadRepositories(null);await loadDensity();assert.equal(resolved,1);assert.equal(densityCalls,0);assert.equal(tab,'files');assert.equal($('#tm-chart').hidden,true);
assert.equal($('#tm-chart-card > header').hidden,true);assert.equal($('#tab-changes').hidden,true);assert.equal($('#tm-goto').hidden,false);
supported=true;await loadRepositories(null);await loadDensity();assert.ok(densityCalls>0);assert.equal($('#tm-chart').hidden,false);
const before=densityCalls;supported=false;await loadRepositories(null);await loadDensity();assert.equal(densityCalls,before);assert.equal($('#tm-chart').hidden,true);
const item={upload_id:'u',original_name:'still-visible.pdf'};let html=shelfCard(item);assert.ok(html.includes('still-visible.pdf'));assert.ok(!html.includes('data-shelf-fetch='));
currentSnapshot.shelf_can_fetch=true;html=shelfCard(item);assert.ok(html.includes('data-shelf-fetch="u"'));
})().catch(e=>{console.error(e);process.exitCode=1});`
	cmd := exec.CommandContext(t.Context(), node)
	cmd.Stdin = strings.NewReader(program)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
}
