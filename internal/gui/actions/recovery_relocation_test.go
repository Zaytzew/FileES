package actions

import (
	"context"
	"filees/internal/gui/app"
	"filees/internal/gui/platform"
	"filees/internal/gui/platform/platformtest"
	contract "filees/pkg/contract/v1"
	"path/filepath"
	"testing"
)

type recoveryRelocator struct {
	localRenameRelocator
	recovery bool
}

func (r *recoveryRelocator) RelocateRecoveryRepository(_ context.Context, _, _, target string) (string, error) {
	r.target = target
	r.recovery = true
	return "op", nil
}

func TestRecoveryRelocationMenuAndConfirmationUseExplicitIntent(t *testing.T) {
	testRecoveryRelocationIntent(t, false)
}

func TestPublicationRelocationMenuPreservesUncertainPublication(t *testing.T) {
	testRecoveryRelocationIntent(t, true)
}

func testRecoveryRelocationIntent(t *testing.T, publication bool) {
	source := filepath.Join(t.TempDir(), "Project")
	repo := app.RepoViewModel{ID: "r", ServerID: "s", Attached: true, Access: "rw", LocalPath: source, State: contract.StateDegraded, WorkingCopyRecovery: &contract.WorkingCopyRecoveryStatus{Phase: "blocked"}}
	vm := app.ViewModel{Connected: true, Capabilities: map[string]bool{contract.CapRepoRelocate: true, contract.CapRepoRelocateRecovery: true}, Repos: []app.RepoViewModel{repo}}
	if publication {
		repo.WorkingCopyRecovery = nil
		repo.CommitRecoveryRequired = true
		repo.LocalCopy = &contract.LocalCopySummary{Kind: "working_copy"}
		vm.Capabilities[contract.CapRepoRelocatePublication] = true
		vm.Repos = []app.RepoViewModel{repo}
	}
	r := &recoveryRelocator{}
	fake := &platformtest.Fake{
		PickFolderFunc: func(context.Context, platform.PickFolderRequest) (platform.PickFolderResult, error) {
			return platform.PickFolderResult{Path: filepath.Join(filepath.Dir(source), "destination")}, nil
		},
		PromptTextFunc: func(context.Context, platform.PromptTextRequest) (platform.PromptTextResult, error) {
			return platform.PromptTextResult{Value: "Project"}, nil
		},
		ConfirmFunc: func(_ context.Context, q platform.ConfirmRequest) (bool, error) {
			if q.PresentationKey != "confirm.moveFolderRecovery" {
				t.Error(q)
			}
			return true, nil
		},
	}
	c := New(Config{ViewModel: func() app.ViewModel { return vm }, FolderPicker: fake, Prompter: fake, Notifier: fake, RepositoryRelocator: r})
	row, _ := settingsServerRow(vm, app.ServerViewModel{ID: "s", Repos: vm.Repos}, nil, false, false)
	if len(row.Folders) != 1 || !row.Folders[0].CanMove {
		t.Fatal("move missing from settings menu", row)
	}
	c.startMoveRepository(t.Context(), "s", "r")
	c.tasks.Wait()
	if !vm.CanMoveRepository(repo) || !r.recovery || r.target == "" {
		t.Fatal("recovery move not submitted", r)
	}
}
