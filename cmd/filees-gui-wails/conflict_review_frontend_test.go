package main

import (
	"os/exec"
	"strings"
	"testing"
)

func TestJournalOffersConflictReviewOnlyForLiveAccessibleFolders(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node unavailable")
	}
	source := embeddedFrontendFile(t, "frontend/app.js")
	start, end := strings.Index(source, "function canReviewConflicts("), strings.Index(source, "// The countdown moves")
	if start < 0 || end < start {
		t.Fatal("conflict review projection not found")
	}
	program := `
const assert = require("node:assert/strict");
const nodes = {"#activity": {}, "#journal": {}};
const $ = selector => nodes[selector];
const replaceHTMLIfChanged = (node, html) => {node.html=html;};
const escapeHTML = value => String(value ?? "").replaceAll("<","&lt;");
const t = key => key;
` + source[start:end] + `
const snapshot = {connected:true, capabilities:["repo.conflicts.review.v1"],
  repositories:[{id:"job", server_id:"server", display_name:"<Job>", attached:true, access:"rw", conflicts:1}]};
renderJournal(snapshot);
assert.match($("#journal").html,/data-action="review_conflicts"/);
assert.match($("#journal").html,/data-repo-id="job" data-server-id="server"/);
assert.match($("#journal").html,/&lt;Job>/);
for (const change of [{attached:false}, {conflicts:0}, {access:""}, {server_deleted:true}, {purpose:"upload_shelf"}]) {
  assert.equal(canReviewConflicts(snapshot, {...snapshot.repositories[0], ...change}),false);
}
const awaiting = {...snapshot.repositories[0], conflicts:0, case_rename_pending:true};
assert.equal(canReviewConflicts(snapshot, awaiting),true);
assert.equal(canReviewConflicts(snapshot, {...awaiting, access:"r"}),false);
renderJournal({...snapshot, stale:true});
assert.doesNotMatch($("#journal").html,/review_conflicts/);
renderJournal({...snapshot, capabilities:[]});
assert.doesNotMatch($("#journal").html,/review_conflicts/);
`
	cmd := exec.CommandContext(t.Context(), node)
	cmd.Stdin = strings.NewReader(program)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("conflict review UI: %v\n%s", err, out)
	}
}
