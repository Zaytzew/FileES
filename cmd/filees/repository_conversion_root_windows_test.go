//go:build windows && !nocfapi

package main

import (
	"os"
	"path/filepath"
	"testing"

	"filees/pkg/localrepo"
	"github.com/google/uuid"
)

func conversionLegacyPlanFixture(t *testing.T) (*nativeConversionEffects, localrepo.ConversionRecord) {
	t.Helper()
	f := &nativeConversionEffects{directory: t.TempDir()}
	p := conversionFSPlan{Schema: "filees.conversion-fs/v1", Operation: uuid.NewString(), Attachment: uuid.NewString(), URL: "svn+ssh://fixture/repo", UUID: uuid.NewString(), SourceID: "child", Revision: 7,
		Objects: []conversionObject{{Path: "!!!", ID: "child", Directory: true}, {Path: ".", ID: "root", Directory: true}, {Path: "last", ID: "last", Size: 1}}}
	if err := conversionWriteJSON(f.receipt("plan"), p, true); err != nil {
		t.Fatal(err)
	}
	digest, err := conversionDigest(p)
	if err != nil {
		t.Fatal(err)
	}
	r := localrepo.ConversionRecord{ID: p.Operation, AttachmentID: p.Attachment, RepoURL: p.URL, SourceFileID: p.SourceID, Revision: p.Revision, PlanPath: f.receipt("plan"), PlanSHA256: digest, Prepared: true, Phase: localrepo.ConversionRetaining}
	return f, r
}

func TestConversionLegacyRootRequiresExactPlanAndCorrectionReceipt(t *testing.T) {
	for _, action := range []string{"inspect", "no-receipt", "corrected", "wrong-receipt", "digest", "binding", "duplicate-root", "unsorted", "missing-root", "later-phase", "normal-with-correction"} {
		t.Run(action, func(t *testing.T) {
			f, r := conversionLegacyPlanFixture(t)
			before, err := os.ReadFile(r.PlanPath)
			if err != nil {
				t.Fatal(err)
			}
			var p conversionFSPlan
			if err = conversionReadJSON(r.PlanPath, &p); err != nil {
				t.Fatal(err)
			}
			inspect, success := false, false
			switch action {
			case "inspect":
				inspect, success = true, true
			case "corrected":
				r.RootFileID = "root"
				success = true
			case "wrong-receipt":
				r.RootFileID = "other"
			case "digest":
				r.PlanSHA256 = "different"
			case "binding":
				r.AttachmentID = uuid.NewString()
			case "duplicate-root":
				p.Objects = append(p.Objects, p.Objects[1])
				inspect = true
			case "unsorted":
				p.Objects[0], p.Objects[2] = p.Objects[2], p.Objects[0]
				r.SourceFileID = p.Objects[0].ID
				p.SourceID = r.SourceFileID
				inspect = true
			case "missing-root":
				p.Objects = p.Objects[:1]
				inspect = true
			case "later-phase":
				r.Phase = localrepo.ConversionRetained
				inspect = true
			case "normal-with-correction":
				p.Objects[0], p.Objects[1] = p.Objects[1], p.Objects[0]
				p.SourceID = "root"
				r.SourceFileID = "root"
				r.RootFileID = "child"
			}
			if action == "duplicate-root" || action == "unsorted" || action == "missing-root" || action == "normal-with-correction" {
				if err = conversionWriteJSON(r.PlanPath, p, false); err != nil {
					t.Fatal(err)
				}
				r.PlanSHA256, err = conversionDigest(p)
				if err != nil {
					t.Fatal(err)
				}
				before, err = os.ReadFile(r.PlanPath)
				if err != nil {
					t.Fatal(err)
				}
			}
			legacy, err := f.validatePreparedPlan(t.Context(), r, inspect)
			if (err == nil) != success {
				t.Fatal(action, legacy, err)
			}
			if success && (f.plan.Objects[0].Path != "." || f.plan.Objects[0].ID != "root") {
				t.Fatal("wrong execution root", f.plan)
			}
			after, err := os.ReadFile(filepath.Clean(r.PlanPath))
			if err != nil || string(before) != string(after) {
				t.Fatal("immutable plan rewritten", err)
			}
		})
	}
}
