package actions

import (
	"context"
	"fmt"
	"strings"
	"time"

	"filees/internal/gui/platform"
)

type ConflictReviewer interface {
	ReviewConflicts(ctx context.Context, repoID string) (ConflictReview, error)
}

type ConflictReview struct {
	Total int
	Rows  []ConflictReviewRow
}

type ConflictReviewRow struct {
	Path, Kind, CaseSibling string
}

func (c *Controller) startConflictReview(ctx context.Context, serverID, repoID string) {
	key := "review-conflicts:" + serverID + ":" + repoID
	if c.cfg.ConflictReviewer == nil || c.cfg.Prompter == nil || !c.beginOperation(key) {
		return
	}
	c.tasks.Add(1)
	go func() {
		defer c.tasks.Done()
		defer c.endOperation(key)
		vm := c.cfg.ViewModel()
		repo, ok := findRepo(vm, repoID)
		if !ok || repo.ServerID != serverID || !repo.Attached || repo.ServerDeleted || repo.Purpose != "" ||
			(repo.Access != "r" && repo.Access != "rw") || !vm.Connected || vm.Stale || !vm.CanReviewConflicts() {
			return
		}
		closeProgress := c.showProgress(ctx, c.uiText("conflictReview.loading", "Sprawdzanie konfliktów…"), firstNonBlank(repo.DisplayName, repo.ID))
		read, cancel := context.WithTimeout(ctx, 40*time.Second)
		result, err := c.cfg.ConflictReviewer.ReviewConflicts(read, repoID)
		cancel()
		closeProgress()
		if err != nil {
			c.reportActionError(ctx, key, c.uiText("conflictReview.failed", "Nie można sprawdzić konfliktów"), c.actionErrorBody(err))
			return
		}
		title := c.uiText("conflictReview.title", "Konflikty kopii roboczej") + " · " + firstNonBlank(repo.DisplayName, repo.ID)
		if result.Total == 0 {
			_ = c.cfg.Prompter.ShowInfo(ctx, platform.InfoRequest{Title: title, Text: c.uiText("conflictReview.none", "Nie ma już konfliktów w tej kopii.")})
			return
		}
		var lines []string
		for _, row := range result.Rows {
			line := row.Path + " — " + c.uiText("conflictReview."+row.Kind, row.Kind)
			if row.CaseSibling != "" {
				line = row.Path + " ↔ " + row.CaseSibling + "\n" +
					c.uiText("conflictReview.caseAlias", "Te dwie nazwy wskazują ten sam lokalny plik. To nie są dwie lokalne wersje. Nie nadpisuj ani nie usuwaj pliku.")
			}
			lines = append(lines, line)
		}
		if result.Total > len(result.Rows) {
			lines = append(lines, fmt.Sprintf(c.uiText("conflictReview.more", "Pokazano %d z %d konfliktów."), len(result.Rows), result.Total))
		}
		lines = append(lines, c.uiText("conflictReview.readOnly", "Ten podgląd niczego nie zmienia."))
		body := strings.Join(lines, "\n\n")
		if c.cfg.HistoryBrowser != nil && vm.CanBrowseHistory() && ownedHistoryRepository(vm, serverID, repoID) {
			open, err := c.cfg.Prompter.Confirm(ctx, platform.ConfirmRequest{
				Title: title, Text: body,
				ConfirmText: c.uiText("conflictReview.history", "Otwórz historię repozytorium"),
				CancelText:  c.uiText("action.close", "Zamknij"),
			})
			if err == nil && open {
				c.startBrowseHistory(ctx, serverID, repoID)
			}
			return
		}
		_ = c.cfg.Prompter.ShowInfo(ctx, platform.InfoRequest{Title: title, Text: body})
	}()
}
