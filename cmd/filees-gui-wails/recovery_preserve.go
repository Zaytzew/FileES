package main

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"filees/internal/gui/platform"
	contract "filees/pkg/contract/v1"
)

// Explicit resolution, independent of the last browser focus. GUI snapshot
// paths are diagnostic only: daemon builds and binds a fresh exact plan.
func (service *HeadBrowserService) PreserveRecovery(serverID, repoID string) (contract.RepoAnchorBatchResult, error) {
	var zero contract.RepoAnchorBatchResult
	finish, err := beginDirectDisplayCall(service.beginDisplayCall)
	if err != nil {
		return zero, err
	}
	defer finish()
	repo, ok := service.lookup(serverID, repoID)
	if !ok || !repo.CanBatch || repo.Access != "rw" {
		return zero, errors.New("retained-file resolution is unavailable")
	}
	offered := false
	for _, c := range service.projection().Capabilities {
		offered = offered || c == contract.CapRepoRecoveryPreserve
	}
	daemon, ok := service.daemon.(headBrowserBatchDaemon)
	if !offered || !ok || service.confirm == nil {
		return zero, errors.New("retained-file resolution is unavailable")
	}
	ctx, cancel := context.WithTimeout(context.Background(), headBrowserWriteTimeout)
	defer cancel()
	payload := contract.RepoAnchorPlanPayload{ServerID: serverID, RepoID: repoID, Path: ".", Action: "preserve"}
	plan, err := daemon.AnchorPlan(ctx, payload)
	if err != nil {
		return zero, err
	}
	if plan == nil || plan.Files == 0 {
		return zero, errors.New("no retained files in the current recovery plan")
	}
	archive := filepath.Join(filepath.Dir(repo.LocalPath), "FileES-odzyskane")
	prompt := platform.ConfirmRequest{
		Title:       service.text("retained.preserve", "Zachowaj kopie i uzgodnij"),
		Text:        fmt.Sprintf(service.text("retained.confirm", "Zachować %d lokalnych plików poza folderem projektu i odebrać stan serwera? Oryginały trafią do %s. Powstanie też niezależna kopia bezpieczeństwa. Pliki nie zostaną ponownie opublikowane."), plan.Files, archive),
		ConfirmText: service.text("retained.preserve", "Zachowaj kopie i uzgodnij"), CancelText: service.text("common.cancel", "Anuluj"),
	}
	if len(plan.PreservePaths) > 0 {
		prompt.Text += "\n\n" + strings.Join(plan.PreservePaths, "\n")
	}
	agreed, err := service.confirm(ctx, prompt)
	if err != nil {
		return zero, err
	}
	if !agreed {
		zero.State = "cancelled"
		return zero, nil
	}
	// Recheck access/capabilities after the user's decision. The daemon also
	// compares the current selection fingerprint immediately before effects.
	current, ok := service.lookup(serverID, repoID)
	if !ok || current.LocalPath != repo.LocalPath || current.Access != "rw" {
		return zero, errors.New("folder changed; preview again")
	}
	result, err := daemon.AnchorBatch(ctx, contract.RepoAnchorBatchPayload{RepoAnchorPlanPayload: payload, Fingerprint: plan.Fingerprint})
	if err != nil {
		return zero, err
	}
	if result == nil {
		return zero, errors.New("missing preservation receipt")
	}
	if result.State != "attached" || result.Completed != plan.Files || result.Total != plan.Files {
		return *result, errors.New("preservation is incomplete; retained files remain protected")
	}
	if len(plan.PreservePaths) > 0 {
		show, err := service.confirm(ctx, platform.ConfirmRequest{Title: service.text("retained.show", "Pokaż zachowaną kopię"), Text: service.text("retained.preserved", "Lokalne pliki zachowano. Synchronizacja dokończy uzgodnienie z serwerem.") + "\n" + archive, ConfirmText: service.text("retained.show", "Pokaż zachowaną kopię"), CancelText: service.text("common.close", "Zamknij")})
		if err == nil && show {
			if err = service.openPath(archive); err != nil {
				return *result, err
			}
		}
	}
	return *result, nil
}
