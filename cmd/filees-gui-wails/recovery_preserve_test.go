package main

import (
	"context"
	"filees/internal/gui/platform"
	contract "filees/pkg/contract/v1"
	"path/filepath"
	"strings"
	"testing"
)

type recoveryPreviewDaemon struct{ fakeHeadBatchDaemon }

func (d *recoveryPreviewDaemon) AnchorPlan(ctx context.Context, p contract.RepoAnchorPlanPayload) (*contract.RepoAnchorPlan, error) {
	plan, err := d.fakeHeadBatchDaemon.AnchorPlan(ctx, p)
	if err == nil {
		plan.PreservePaths = []string{"projekt.pdf", "szkic.pdf", "opis.pdf"}
	}
	return plan, err
}

func TestRecoveryPreserveRequiresFreshPreviewAndConfirmation(t *testing.T) {
	for _, accept := range []bool{false, true} {
		t.Run(map[bool]string{false: "cancel", true: "confirm"}[accept], func(t *testing.T) {
			snapshot := headBrowserSnapshot()
			snapshot.Capabilities = append(snapshot.Capabilities, contract.CapRepoAnchorBatch, contract.CapRepoRecoveryPreserve)
			snapshot.Repositories[1].Access = "rw"
			d := &recoveryPreviewDaemon{}
			service := newHeadBrowserService(d, func() Snapshot { return snapshot }, func(c, k string, _ map[string]string) string { return c + k }, func(_ string, fallback string) string { return fallback })
			opened := ""
			service.open = func(_ context.Context, path string) error { opened = path; return nil }
			service.confirm = func(_ context.Context, p platform.ConfirmRequest) (bool, error) {
				if len(d.batches) == 1 {
					if !accept || p.ConfirmText != "Pokaż zachowaną kopię" || !strings.Contains(p.Text, "FileES-odzyskane") {
						t.Fatal("unexpected archive prompt", p)
					}
					return true, nil
				}
				if !strings.Contains(p.Text, "projekt.pdf\nszkic.pdf\nopis.pdf") {
					t.Fatal("missing exact preview paths", p)
				}
				if !strings.Contains(p.Text, "FileES-odzyskane") || !strings.Contains(p.Text, "3") {
					t.Fatal("unclear copy destination/count", p)
				}
				if len(d.batches) != 0 || len(d.plans) != 1 {
					t.Fatal("mutation before consent")
				}
				return accept, nil
			}
			result, err := service.PreserveRecovery("office", "sparse")
			if err != nil {
				t.Fatal(err)
			}
			if len(d.plans) != 1 || d.plans[0].Action != "preserve" || d.plans[0].Path != "." {
				t.Fatal(d.plans)
			}
			if accept {
				if filepath.Base(opened) != "FileES-odzyskane" || len(d.batches) != 1 || d.batches[0].Fingerprint != strings.Repeat("ab", 32) || result.Completed != 3 {
					t.Fatal(d.batches, result)
				}
			} else if opened != "" || len(d.batches) != 0 || result.State != "cancelled" {
				t.Fatal("cancel performed action", d.batches, result)
			}
			snapshot.Stale = true
			if _, err := service.PreserveRecovery("office", "sparse"); err == nil {
				t.Fatal("stale projection admitted")
			}
		})
	}
}
