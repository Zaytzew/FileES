//go:build windows && native_cfapi_probe && !nocfapi

package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"testing"

	contract "filees/pkg/contract/v1"
	"filees/pkg/localrepo"
)

// Emit the actual historical plan layout, exclusively in this isolated fixture.
// The production reader must never rewrite these bytes while recovering it.
type conversionLegacyRootEffects struct{ *nativeConversionEffects }

func (f *conversionLegacyRootEffects) Prepare(ctx context.Context, r localrepo.ConversionRecord) (localrepo.ConversionPreparation, error) {
	p, err := f.nativeConversionEffects.Prepare(ctx, r)
	if err != nil {
		return p, err
	}
	var plan conversionFSPlan
	if err = conversionReadJSON(p.PlanPath, &plan); err != nil {
		return p, err
	}
	sort.Slice(plan.Objects, func(i, j int) bool { return plan.Objects[i].Path < plan.Objects[j].Path })
	plan.SourceID = plan.Objects[0].ID
	if plan.Objects[0].Path == "." {
		return p, errors.New("legacy fixture lacks punctuation child")
	}
	if err = conversionWriteJSON(p.PlanPath, plan, false); err != nil {
		return p, err
	}
	p.SourceFileID = plan.SourceID
	p.PlanSHA256, err = conversionDigest(plan)
	return p, err
}

func legacyConversionNativeFixture(t *testing.T) (*conversionNativeRunFixture, localrepo.ConversionRecord, []byte) {
	t.Helper()
	f := newConversionNativeRunFixture(t, 2)
	if err := os.Mkdir(filepath.Join(f.record.LocalPath, "!!!.bak"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.record.LocalPath, "!!!.bak", "note.txt"), []byte("keep punctuation child"), 0600); err != nil {
		t.Fatal(err)
	}
	factory := f.p.newConversionEffects
	f.p.newConversionEffects = func(r localrepo.Record, intent localrepo.ConversionRecord) (conversionEffectsAdapter, error) {
		adapter, err := factory(r, intent)
		if err != nil {
			return nil, err
		}
		return &conversionLegacyRootEffects{adapter.(*nativeConversionEffects)}, nil
	}
	f.run(t, t.Context())
	r, _ := f.p.local.Get(f.record.OperationID)
	j, err := f.p.conversionJournal(r, false)
	if err != nil {
		t.Fatal(err)
	}
	intent := j.Get()
	if intent.Phase != localrepo.ConversionRetaining || intent.Blocked == "" || intent.RootFileID != "" {
		t.Fatal("legacy defect not stopped before effects", intent)
	}
	if _, err = os.Lstat(intent.BackupPath); !conversionMissing(err) {
		t.Fatal("legacy fixture moved despite invalid plan", err)
	}
	raw, err := os.ReadFile(intent.PlanPath)
	if err != nil {
		t.Fatal(err)
	}
	return f, intent, raw
}

func retryLegacyConversion(t *testing.T, f *conversionNativeRunFixture, r localrepo.ConversionRecord) {
	t.Helper()
	if _, err := f.p.WCConversion(t.Context(), contract.WCConversionPayload{ServerID: r.ServerID, RepoID: r.RepoID, Action: "retry", OperationID: r.ID}); err != nil {
		t.Fatal(err)
	}
	// Must execute the same ID; no fresh conversion or replacement plan.
	f.run(t, t.Context())
}

func TestConversionNativeLegacyRootResumesWithoutRewritingEvidence(t *testing.T) {
	for _, cut := range []string{"", "root-identity-verified", "root-identity-receipted"} {
		t.Run(cut, func(t *testing.T) {
			f, original, raw := legacyConversionNativeFixture(t)
			f.restart(t)
			if cut != "" {
				f.hook = func(label string) error {
					if label == cut {
						return errors.New("fixture root correction interruption")
					}
					return nil
				}
			}
			retryLegacyConversion(t, f, original)
			if cut != "" {
				lifecycle, _ := f.p.local.Get(f.record.OperationID)
				j, err := f.p.conversionJournal(lifecycle, false)
				if err != nil {
					t.Fatal(err)
				}
				interrupted := j.Get()
				if interrupted.Phase != localrepo.ConversionRetaining || interrupted.Blocked == "" {
					t.Fatal("wrong interruption boundary", interrupted)
				}
				if cut == "root-identity-verified" && interrupted.RootFileID != "" || cut == "root-identity-receipted" && interrupted.RootFileID == "" {
					t.Fatal("wrong correction receipt boundary", interrupted)
				}
				f.restart(t)
				retryLegacyConversion(t, f, original)
			}
			f.assertComplete(t)
			j, err := localrepo.OpenConversionJournal(filepath.Join(f.p.conversionRoot, f.record.OperationID+".json"))
			if err != nil {
				t.Fatal(err)
			}
			final := j.Get()
			if final.ID != original.ID || final.RootFileID == "" || final.SourceFileID != original.SourceFileID || final.PlanSHA256 != original.PlanSHA256 || final.SourceRootID() == final.SourceFileID {
				t.Fatal("original binding lost", final)
			}
			if got, err := os.ReadFile(original.PlanPath); err != nil || string(got) != string(raw) {
				t.Fatal("plan rewritten", err)
			}
			if b, err := os.ReadFile(filepath.Join(original.SourcePath, "!!!.bak", "note.txt")); err != nil || string(b) != "keep punctuation child" {
				t.Fatal("local punctuation child lost", err)
			}
		})
	}
}

func TestConversionNativeLegacyRootRejectsChangedCustody(t *testing.T) {
	for _, change := range []string{"bytes", "replacement", "backup", "effect-evidence"} {
		t.Run(change, func(t *testing.T) {
			f, r, raw := legacyConversionNativeFixture(t)
			f.restart(t)
			p := filepath.Join(r.SourcePath, "!!!.bak", "note.txt")
			switch change {
			case "bytes":
				if err := os.WriteFile(p, []byte("late bytes kept"), 0600); err != nil {
					t.Fatal(err)
				}
			case "replacement":
				if err := os.Rename(r.SourcePath, r.SourcePath+"-original"); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(r.SourcePath, 0700); err != nil {
					t.Fatal(err)
				}
			case "backup":
				if err := os.Mkdir(r.BackupPath, 0700); err != nil {
					t.Fatal(err)
				}
			case "effect-evidence":
				if err := os.WriteFile(filepath.Join(filepath.Dir(r.PlanPath), "unknown-effect.json"), []byte("keep evidence"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			retryLegacyConversion(t, f, r)
			lifecycle, _ := f.p.local.Get(f.record.OperationID)
			j, err := f.p.conversionJournal(lifecycle, false)
			if err != nil {
				t.Fatal(err)
			}
			if j.Get().Blocked == "" || j.Get().RootFileID != "" || j.Get().Phase != localrepo.ConversionRetaining {
				t.Fatal("changed source admitted", j.Get())
			}
			if got, err := os.ReadFile(r.PlanPath); err != nil || string(got) != string(raw) {
				t.Fatal("plan changed", err)
			}
			if change == "bytes" {
				if got, err := os.ReadFile(p); err != nil || string(got) != "late bytes kept" {
					t.Fatal("late bytes discarded", err)
				}
			}
		})
	}
}

func TestConversionNativeLegacyCorrectedRootRollback(t *testing.T) {
	f, r, raw := legacyConversionNativeFixture(t)
	f.restart(t)
	f.hook = func(label string) error {
		if label == "point-ready" {
			return errors.New("fixture rollback boundary")
		}
		return nil
	}
	retryLegacyConversion(t, f, r)
	lifecycle, _ := f.p.local.Get(f.record.OperationID)
	j, err := f.p.conversionJournal(lifecycle, false)
	if err != nil {
		t.Fatal(err)
	}
	corrected := j.Get()
	if corrected.RootFileID == "" || corrected.Blocked == "" {
		t.Fatal(corrected)
	}
	f.restart(t)
	if _, err = f.p.WCConversion(t.Context(), contract.WCConversionPayload{ServerID: r.ServerID, RepoID: r.RepoID, Action: "rollback", OperationID: r.ID}); err != nil {
		t.Fatal(err)
	}
	f.run(t, t.Context())
	status := f.p.WCConversionStatus(r.ServerID, r.RepoID)
	if status.Phase != "rolled_back" || status.Error != "" {
		t.Fatal(status)
	}
	if got, err := os.ReadFile(r.PlanPath); err != nil || string(got) != string(raw) {
		t.Fatal("rollback changed plan", err)
	}
	if b, err := os.ReadFile(filepath.Join(r.SourcePath, "!!!.bak", "note.txt")); err != nil || string(b) != "keep punctuation child" {
		t.Fatal("rollback lost bytes", err)
	}
}

func TestConversionNativeNewRootBeforePunctuationChild(t *testing.T) {
	f := newConversionNativeRunFixture(t, 2)
	if err := os.WriteFile(filepath.Join(f.record.LocalPath, "!!!.bak"), []byte("ignored punctuation"), 0600); err != nil {
		t.Fatal(err)
	}
	f.run(t, t.Context())
	f.assertComplete(t)
}
