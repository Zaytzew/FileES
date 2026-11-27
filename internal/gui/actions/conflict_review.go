package actions

import (
	"context"
	"fmt"
	"path"
	"strings"
	"time"

	"filees/internal/gui/platform"
	"filees/pkg/portablepath"
)

type ConflictReviewer interface {
	ReviewConflicts(ctx context.Context, repoID string) (ConflictReview, error)
}

type ConflictReview struct {
	Total                                  int
	Rows                                   []ConflictReviewRow
	CaseRenameAvailable, CaseRenamePending bool
}

type CaseRenameRequest struct{ Action, Path, NewName, PlanID string }
type CaseRenameResult struct {
	State, PlanID, Source, Sibling, Destination string
	BaseRevision                                int64
}

type CaseRenameResolver interface {
	CaseRename(context.Context, string, CaseRenameRequest) (*CaseRenameResult, error)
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
		resolver, canRename := c.cfg.ConflictReviewer.(CaseRenameResolver)
		canRename = canRename && repo.Access == "rw" && result.CaseRenameAvailable && vm.CanCaseRename()
		if canRename && result.CaseRenamePending {
			ok, err := c.cfg.Prompter.Confirm(ctx, platform.ConfirmRequest{
				Title:       title,
				Text:        c.uiText("caseRename.pending", "Decyzja została zapisana. Sprawdzenie wyniku nie wyśle zmiany nazwy ponownie."),
				ConfirmText: c.uiText("caseRename.resume", "Sprawdź i dokończ"),
				CancelText:  c.uiText("action.close", "Zamknij"),
			})
			if err == nil && ok {
				c.finishCaseRename(ctx, resolver, repoID, key, title, CaseRenameRequest{Action: "resume"})
			}
			return
		}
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
		if canRename && c.offerCaseRename(ctx, resolver, repoID, key, title, body, result.Rows, vm.CanReceiveCaseRename()) {
			return
		}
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

func (c *Controller) offerCaseRename(ctx context.Context, resolver CaseRenameResolver, repoID, key, title, body string, rows []ConflictReviewRow, discover bool) bool {
	var options []platform.ChoiceOption
	peers := make(map[string]string)
	for _, r := range rows {
		if r.Kind == "tree" && r.CaseSibling != "" {
			options = append(options, platform.ChoiceOption{Value: r.Path, Label: r.Path + " ↔ " + r.CaseSibling})
			peers[r.Path] = r.CaseSibling
		}
	}
	if len(options) == 0 {
		return false
	}
	var source string
	if len(options) == 1 {
		source = options[0].Value
		ok, err := c.cfg.Prompter.Confirm(ctx, platform.ConfirmRequest{Title: title, Text: body,
			ConfirmText: c.uiText("caseRename.offer", "Zachowaj oba pliki"), CancelText: c.uiText("action.close", "Zamknij")})
		if err != nil || !ok {
			return true
		}
	} else {
		choice, ok := c.cfg.Prompter.(platform.ChoicePrompter)
		if !ok {
			return false
		}
		src, chosen, err := choice.ChooseOne(ctx, platform.ChoiceRequest{Title: title, Text: body, Options: options,
			ConfirmText: c.uiText("caseRename.offer", "Zachowaj oba pliki"), CancelText: c.uiText("action.close", "Zamknij")})
		if err != nil || !chosen || peers[src] == "" {
			return true
		}
		source = src
	}
	if discover {
		closeProgress := c.showProgress(ctx, c.uiText("caseRename.checking", "Sprawdzanie nazwy…"), source)
		read, cancel := context.WithTimeout(ctx, 95*time.Second)
		plan, err := resolver.CaseRename(read, repoID, CaseRenameRequest{Action: "discover", Path: source})
		cancel()
		closeProgress()
		if err != nil || plan == nil || plan.Source != source ||
			(plan.State != "needs_name" && (plan.State != "received" || plan.PlanID == "" || plan.Sibling != peers[source] ||
				plan.BaseRevision < 1 || path.Dir(plan.Destination) != path.Dir(source) ||
				portablepath.SegmentProblem(path.Base(plan.Destination)) != nil || strings.EqualFold(plan.Destination, source))) {
			c.reportActionError(ctx, key, c.uiText("conflictReview.failed", "Nie można sprawdzić konfliktów"), c.actionErrorBody(err))
			return true
		}
		if plan.State == "received" {
			ok, err := c.cfg.Prompter.Confirm(ctx, platform.ConfirmRequest{Title: title,
				Text:        fmt.Sprintf(c.uiText("caseRename.received", "W historii serwera potwierdzono zmianę %s → %s. Rozliczyć stary konflikt w tej kopii (r%d)?"), source, plan.Destination, plan.BaseRevision),
				ConfirmText: c.uiText("caseRename.resume", "Sprawdź i dokończ"), CancelText: c.uiText("action.close", "Zamknij")})
			if err == nil && ok {
				c.finishCaseRename(ctx, resolver, repoID, key, title, CaseRenameRequest{Action: "settle_received", PlanID: plan.PlanID})
			}
			return true
		}
	}
	name, err := c.cfg.Prompter.PromptText(ctx, platform.PromptTextRequest{Title: title, MaxLength: 255,
		Text:  c.uiText("caseRename.prompt", "Wpisz nową nazwę. Jeśli pominiesz rozszerzenie, FileES zachowa dotychczasowe. Odwołania w projektach nie zostaną zmienione.") + "\n\n" + source,
		Label: c.uiText("caseRename.name", "Nowa nazwa pliku")})
	if err != nil || name.Cancelled || name.Value == "" {
		return true
	}
	ext := path.Ext(source)
	target := name.Value
	if path.Ext(target) == "" {
		target += ext
	}
	if portablepath.SegmentProblem(name.Value) != nil || len(target) > 255 ||
		portablepath.SegmentProblem(target) != nil || !strings.EqualFold(path.Ext(target), ext) {
		_ = c.cfg.Prompter.ShowInfo(ctx, platform.InfoRequest{Title: title, Text: c.uiText("caseRename.invalidName", "Podaj poprawną nazwę pliku. Rozszerzenie możesz pominąć, ale nie możesz go zmienić.")})
		return true
	}
	closeProgress := c.showProgress(ctx, c.uiText("caseRename.checking", "Sprawdzanie nazwy…"), source)
	read, cancel := context.WithTimeout(ctx, 95*time.Second)
	plan, err := resolver.CaseRename(read, repoID, CaseRenameRequest{Action: "plan", Path: source, NewName: target})
	cancel()
	closeProgress()
	if err != nil || plan == nil || plan.State != "planned" || plan.PlanID == "" || plan.BaseRevision < 1 ||
		plan.Source != source || plan.Sibling != peers[source] || plan.Destination != path.Join(path.Dir(source), target) {
		c.reportActionError(ctx, key, c.uiText("conflictReview.failed", "Nie można wykonać tej decyzji"), c.actionErrorBody(err))
		return true
	}
	ok, err := c.cfg.Prompter.Confirm(ctx, platform.ConfirmRequest{Title: title,
		Text:        fmt.Sprintf(c.uiText("caseRename.confirm", "FileES zmieni nazwę na serwerze:\n%s → %s\n\nPlik %s oraz jego lokalne zmiany zostaną zachowane. Zmiana będzie widoczna dla innych osób (stan r%d)."), plan.Source, plan.Destination, plan.Sibling, plan.BaseRevision),
		ConfirmText: c.uiText("caseRename.publish", "Zmień nazwę na serwerze"), CancelText: c.uiText("action.close", "Zamknij")})
	if err == nil && ok {
		c.finishCaseRename(ctx, resolver, repoID, key, title, CaseRenameRequest{Action: "apply", PlanID: plan.PlanID})
	}
	return true
}

func (c *Controller) finishCaseRename(ctx context.Context, resolver CaseRenameResolver, repoID, key, title string, req CaseRenameRequest) {
	closeProgress := c.showProgress(ctx, c.uiText("caseRename.working", "Rozliczanie zmiany nazwy…"), title)
	op, cancel := context.WithTimeout(ctx, 95*time.Second)
	result, err := resolver.CaseRename(op, repoID, req)
	cancel()
	closeProgress()
	if err != nil || result == nil || (result.State != "completed" && result.State != "pending") {
		c.reportActionError(ctx, key, c.uiText("caseRename.unconfirmed", "Nie potwierdzono wyniku zmiany nazwy"), c.actionErrorBody(err))
		return
	}
	body := c.uiText("caseRename.complete", "Oba pliki są zachowane pod różnymi nazwami. Ten konflikt został rozliczony.")
	if result.State == "pending" {
		body = c.uiText("caseRename.pending", "Decyzja została zapisana. Sprawdzenie wyniku nie wyśle zmiany nazwy ponownie.")
	}
	_ = c.cfg.Prompter.ShowInfo(ctx, platform.InfoRequest{Title: title, Text: body})
}
