import test from "node:test";
import {queueSummary} from "../frontend/queue-state.js";
import assert from "node:assert/strict";
import {readFileSync} from "node:fs";
import {runInNewContext} from "node:vm";
import {languages} from "../frontend/i18n.js";

test("unverified share rows explain disabled management without enabling actions", () => {
  const source=readFileSync(new URL("../frontend/app.js",import.meta.url),"utf8");
  const start=source.indexOf("function renderPublicShares(");
  const render=source.slice(start,source.indexOf("\n}",start)+2);
  const nodes=new Map();const get=key=>{if(!nodes.has(key))nodes.set(key,{});return nodes.get(key)};
  const ctx={$:get,t:key=>key,escapeHTML:String,shortDateTime:String,publicShareState:String,
    selectedPublicShares:new Set(),selectedPublicShareServer:"",replaceHTMLIfChanged:(node,html)=>node.innerHTML=html};
  runInNewContext(render,ctx);
  const share={server_id:"cloud",repo_id:"repo",channel_id:"one",address:"realm/share",state:"active",stale:true,can_open:false,can_revoke:false};
  ctx.renderPublicShares({connected:true,public_shares_known:true,public_shares:[share]});
  assert.match(get("#public-shares").innerHTML,/aria-disabled="true" tabindex="0" title="share.awaitingRefresh"/);
  assert.match(get("#public-shares").innerHTML,/<small>share.awaitingRefresh<\/small>/);
  assert.doesNotMatch(get("#public-shares").innerHTML,/data-action="manage_public_shares"|data-action="revoke_public_share"/);
  share.stale=false;share.can_open=true;share.can_revoke=true;
  ctx.renderPublicShares({connected:true,public_shares_known:true,public_shares:[share]});
  assert.match(get("#public-shares").innerHTML,/data-action="manage_public_shares"/);
  assert.doesNotMatch(get("#public-shares").innerHTML,/share.awaitingRefresh/);
  for(const language of languages) assert.equal(typeof language.messages["share.awaitingRefresh"],"string");
});

test("reservation card uses the same pending count as the header and stops on failure", () => {
  const source = readFileSync(new URL("../frontend/app.js", import.meta.url), "utf8");
  const extract = name => { const start = source.indexOf(`function ${name}(`); return start < 0 ? "" : source.slice(start, source.indexOf("\n}", start) + 2); };
  const nodes = new Map();
  const get = key => {
    if (!nodes.has(key)) nodes.set(key, {dataset:{}, setAttribute(name, value) { this[name] = value; }});
    return nodes.get(key);
  };
  const context = {$:get, t:key=>key, escapeHTML:String, replaceHTMLIfChanged:(node, html)=>node.innerHTML=html};
  runInNewContext(["countWaitsForServer", "renderWaitingCount", "renderReservations"].map(extract).join("\n"), context);
  const snapshot = {connected:true, projection:{state:"server_unverified"},
    reservation_status:{state:"partial", unavailable:[], offline:[], stale:[]}};
  const count = get("#reservations-count");
  const css = readFileSync(new URL("../frontend/app.css", import.meta.url), "utf8");
  assert.match(css, /\.count-badge \.metric-spinner\s*\{[^}]*display:inline-block;[^}]*width:12px;[^}]*height:12px;/);
  for (const state of ["server_unverified", "refreshing"]) {
    snapshot.projection.state = state;
    context.renderReservations(snapshot);
    assert.equal(count.innerHTML, "");
    assert.equal(count.textContent, "…");
    assert.equal(count["aria-busy"], "true");
    assert.equal(count["aria-label"], "summary.loading");
    assert.equal(get("#reservations-card").hidden, false);
  }
  for (const state of ["current", "server_unavailable", "daemon_offline"]) {
    snapshot.projection.state = state;
    snapshot.connected = state !== "daemon_offline";
    context.renderReservations(snapshot);
    assert.equal(count.innerHTML, "");
    assert.equal(count.textContent, "…");
    assert.equal(count["aria-busy"], "false");
    assert.equal(count.title, "");
  }
  snapshot.connected = true;
  snapshot.projection.state = "refreshing";
  snapshot.servers = [{health:"server_unavailable"}];
  context.renderReservations(snapshot);
  assert.equal(count.innerHTML, "");
  snapshot.servers = [];
  snapshot.reservation_status.state = "complete";
  context.renderReservations(snapshot);
  assert.equal(count.innerHTML, "");
  assert.equal(count.textContent, 0);
  assert.equal(count["aria-busy"], "false");
  assert.equal(get("#reservations-card").hidden, true);
});

test("stale public shares do not claim a connected daemon is offline", () => {
  const source = readFileSync(new URL("../frontend/app.js", import.meta.url), "utf8");
  const render = source.slice(source.indexOf("function renderMetrics("), source.indexOf("function plural("));
  const nodes = new Map();
  const get = key => { if (!nodes.has(key)) nodes.set(key, {dataset:{}, setAttribute(name, value) { this[name] = value; }}); return nodes.get(key); };
  const context = {queueSummary, $:get, t:key=>key, tn:key=>key, bytes:()=>""};
  runInNewContext(render, context);
  const snapshot = {connected:true, repos:[], public_shares_known:true,
    reservation_status:{state:"current"}, public_shares:[{state:"active",stale:true}]};
  context.renderMetrics(snapshot);
  assert.equal(get("#metric-public-shares").textContent, 1);
  assert.equal(get("#metric-public-shares-note").textContent, "summary.lastKnownUnverified");
  snapshot.connected=false;
  context.renderMetrics(snapshot);
  assert.equal(get("#metric-public-shares-note").textContent, "summary.lastKnown");
  snapshot.errors = [{severity:"INFO",message_key:"commit.recovery_resolved"},{severity:"WARN"}];
  context.renderMetrics(snapshot);
  assert.equal(get("#metric-attention").textContent, 1);
  snapshot.connected=true; snapshot.public_shares[0].stale=false;
  context.renderMetrics(snapshot);
  assert.equal(get("#metric-public-shares").textContent, 1);
  assert.equal(get("#metric-public-shares-note").textContent, "count.links");
});

test("public share loading hides unknown counts and keeps known counts calm", () => {
 const source=readFileSync(new URL("../frontend/app.js",import.meta.url),"utf8");
 const nodes=new Map(); const get=key=>{if(!nodes.has(key))nodes.set(key,{dataset:{},setAttribute(name,value){this[name]=value}});return nodes.get(key)};
 const ctx={queueSummary,$:get,t:key=>key,tn:key=>key,bytes:()=>""};
 runInNewContext(source.slice(source.indexOf("function renderMetrics("),source.indexOf("function plural(")),ctx);
 const snapshot={connected:true,projection:{state:"current"},public_shares_known:false,public_shares_loading:true,reservation_status:{state:"complete"}};
 ctx.renderMetrics(snapshot);
 assert.equal(get("#metric-public-shares")["aria-busy"],"true");
 assert.equal(get("#metric-public-shares").textContent,"…");
 assert.equal(get("#metric-public-shares").innerHTML,"");
 assert.equal(get("#metric-public-shares-note").textContent,"summary.loading");
 snapshot.public_shares_known=true; snapshot.public_shares_stale=true; snapshot.public_shares=[{state:"active",stale:true}];
 ctx.renderMetrics(snapshot);
 assert.equal(get("#metric-public-shares")["aria-busy"],"false");
 assert.equal(get("#metric-public-shares").textContent,1);
 assert.equal(get("#metric-public-shares-note").textContent,"summary.lastKnownUnverified");
 snapshot.public_shares_stale=false; snapshot.public_shares[0].stale=false; ctx.renderMetrics(snapshot);
 assert.equal(get("#metric-public-shares-note").textContent,"count.links");
 snapshot.public_shares_stale=true;
 snapshot.public_shares_loading=false; ctx.renderMetrics(snapshot);
 assert.equal(get("#metric-public-shares").textContent,1);
 assert.equal(get("#metric-public-shares")["aria-busy"],"false");
 assert.equal(get("#metric-public-shares-note").textContent,"summary.lastKnownUnverified");
 snapshot.connected=false; snapshot.public_shares_loading=true; ctx.renderMetrics(snapshot);
 assert.equal(get("#metric-public-shares")["aria-busy"],"false");
 snapshot.connected=true; snapshot.public_shares_loading=false; snapshot.public_shares=[]; ctx.renderMetrics(snapshot);
 assert.equal(get("#metric-public-shares").textContent,0);
 assert.equal(get("#metric-public-shares-note").textContent,"summary.lastKnownUnverified");
});

test("unknown metrics use neutral loading, then settle to data or unavailable", () => {
  const source = readFileSync(new URL("../frontend/app.js", import.meta.url), "utf8");
  const render = source.slice(source.indexOf("function renderMetrics("), source.indexOf("function plural("));
  const nodes = new Map();
  const get = key => {
    if (!nodes.has(key)) nodes.set(key, {dataset:{}, setAttribute(name, value) { this[name] = value; }});
    return nodes.get(key);
  };
  const context = {queueSummary, $:get, t:key=>key, tn:key=>key, bytes:()=>""};
  runInNewContext(render, context);
  const snapshot = {connected:true, projection:{state:"server_unverified"},
    public_shares_known:false, reservations:[{}],
    reservation_status:{state:"partial", unavailable:[{}]}};
  for (const state of ["server_unverified", "refreshing"]) {
    snapshot.projection.state = state;
    context.renderMetrics(snapshot);
    for (const id of ["#metric-public-shares", "#metric-reservations"]) {
      assert.equal(get(id).innerHTML, "");
      assert.equal(get(id).textContent, "…");
      assert.equal(get(id)["aria-busy"], "true");
      assert.equal(get(id)["aria-label"], "summary.loading");
    }
    assert.equal(get("#metric-reservations-note").textContent, "summary.loading");
  }
  for (const state of ["current", "server_unavailable", "daemon_offline"]) {
    snapshot.projection.state = state;
    snapshot.connected = state !== "daemon_offline";
    context.renderMetrics(snapshot);
    assert.equal(get("#metric-public-shares").innerHTML, "");
    assert.equal(get("#metric-public-shares").textContent, "…");
    assert.equal(get("#metric-public-shares")["aria-busy"], "false");
    assert.equal(get("#metric-reservations").innerHTML, "");
    assert.equal(get("#metric-reservations").textContent, "…");
    assert.equal(get("#metric-reservations-note").textContent, "summary.dataUnavailable");
  }
  snapshot.connected = true;
  snapshot.public_shares_known = true;
  snapshot.public_shares = [{state:"active"}];
  snapshot.reservation_status.state = "complete";
  snapshot.projection.state = "current";
  context.renderMetrics(snapshot);
  assert.equal(get("#metric-public-shares").textContent, 1);
  assert.equal(get("#metric-reservations").textContent, 1);
  // A refresh must not replace already verified counts with a spinner.
  snapshot.projection.state = "refreshing";
  context.renderMetrics(snapshot);
  assert.equal(get("#metric-public-shares").innerHTML, "");
  assert.equal(get("#metric-reservations").innerHTML, "");
  // A different server's pending first check must not hide a known failure.
  snapshot.public_shares_known = false;
  snapshot.servers = [{health:"server_unavailable"}];
  context.renderMetrics(snapshot);
  assert.equal(get("#metric-public-shares").innerHTML, "");
});

test("header never exposes partial queue counts or bytes, then shows the complete total", () => {
  const source = readFileSync(new URL("../frontend/app.js", import.meta.url), "utf8");
  const nodes = new Map();
  const get = key => {
    if (!nodes.has(key)) nodes.set(key, {dataset:{}, setAttribute(name, value) { this[name] = value; }});
    return nodes.get(key);
  };
  const context = {queueSummary, $:get, t:key=>key, tn:key=>key, bytes:String};
  runInNewContext(source.slice(source.indexOf("function renderMetrics("), source.indexOf("function plural(")), context);
  const snapshot = {connected:true, projection:{state:"current"},
    queue_scan:{files:4,bytes:987654,observed:59,total:60},
    reservation_status:{state:"partial",unavailable:[{}]},reservations:[{},{}]};
  for (let refresh = 0; refresh < 3; refresh++) {
    context.renderMetrics(snapshot);
    assert.equal(get("#metric-pending").textContent,"…");
    assert.equal(get("#metric-pending-note").textContent,"summary.loading");
    assert.equal(get("#metric-pending")["aria-busy"],"true");
    assert.equal(get("#metric-reservations").textContent,"…");
    assert.equal(get("#metric-reservations-note").textContent,"summary.dataUnavailable");
    assert.equal(get("#metric-reservations")["aria-busy"],"false");
  }
  snapshot.queue_scan = null;
  snapshot.repositories = [{attached:true,display_state:"active",cycle:{phase:"waiting"},pending_files:4,pending_bytes:987654}];
  snapshot.reservation_status.state = "complete";
  context.renderMetrics(snapshot);
  assert.equal(get("#metric-pending").textContent,4);
  assert.equal(get("#metric-pending")["aria-busy"],"false");
  assert.equal(get("#metric-reservations").textContent,2);
});
