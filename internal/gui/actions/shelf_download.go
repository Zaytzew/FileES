package actions

import (
	"context"
	"errors"
	"filees/internal/gui/platform"
	contract "filees/pkg/contract/v1"
	"filees/pkg/portablepath"
	"fmt"
	"path/filepath"
	"strings"
	"time"
)

func (c *Controller) shelfStatusText(state string) string {
	switch state {
	case "queued", "running":
		return c.uiText("shelf.download.running", "Pobieranie z półki trwa")
	case "complete":
		return c.uiText("shelf.download.complete", "Pobrano plik z półki")
	case "failed":
		return c.uiText("feedback.n055", "Nie udało się pobrać pliku")
	}
	return ""
}

type ShelfImporter interface {
	ShelfImport(context.Context, string, string, string, string, string, string) (ShelfDownload, error)
}

func (c *Controller) canFetchShelf() bool {
	if c.cfg.ViewModel == nil {
		return false
	}
	vm := c.cfg.ViewModel()
	return vm.Connected && !vm.Stale && vm.HasCap(contract.CapRepoShelfFetch)
}

func (c *Controller) downloadShelfItem(ctx context.Context, key, serverID, repoID, channelID, uploadID, shelfName string, importing ...bool) (completed bool) {
	if !c.canFetchShelf() {
		return false
	}
	downloads, ok := c.cfg.Shelf.(ShelfDownloader)
	if !ok {
		return
	}
	fail := func(err error) {
		title := c.uiText("feedback.n055", "Nie udało się pobrać pliku")
		if len(importing) > 0 && importing[0] {
			title = c.uiText("shelf.import.failed", "Nie udało się umieścić pliku")
		}
		c.reportActionError(ctx, key, title, c.actionErrorBody(err))
	}
	status, err := downloads.ShelfFetch(ctx, serverID, repoID, channelID, "", "", true)
	if err != nil {
		fail(err)
		return
	}
	if status.State == "queued" || status.State == "running" {
		c.notify(ctx, platform.Notification{ID: key, Group: key, Title: c.uiText("shelf.download.running", "Pobieranie z półki trwa"), Body: status.LocalPath})
		return
	}
	localPath := status.LocalPath
	destination := ""
	if len(importing) > 0 && importing[0] {
		if !status.CanImport || !filepath.IsAbs(status.ParentPath) {
			fail(errors.New(c.uiText("shelf.import.unavailable", "Folder macierzysty nie jest gotowy do zapisu. Sprawdź jego stan i odśwież półkę.")))
			return
		}
		if _, ok := c.cfg.Shelf.(ShelfImporter); !ok {
			fail(errors.New(c.uiText("shelf.import.unavailable", "Folder macierzysty nie jest gotowy do zapisu. Sprawdź jego stan i odśwież półkę.")))
			return
		}
		destination = status.ParentPath
	}
	// Import owns no folder choices. The daemon prepares its private sparse
	// cache on first use; a standalone shelf download still asks for a folder.
	newFolder := localPath == "" && destination == ""
chooseLocalFolder:
	if newFolder {
		if c.cfg.FolderPicker == nil {
			return
		}
		picked, err := c.cfg.FolderPicker.PickFolder(ctx, platform.PickFolderRequest{Title: c.uiText("shelf.create.location", "Wybierz miejsce na nowy folder półki")})
		if err != nil {
			fail(err)
			return
		}
		if picked.Cancelled || picked.Path == "" {
			return
		}
		if c.cfg.Prompter == nil {
			return
		}
		name, err := c.cfg.Prompter.PromptText(ctx, platform.PromptTextRequest{
			Title:   c.uiText("shelf.create.title", "Utwórz lokalny folder półki"),
			Text:    c.uiText("shelf.create.description", "Podaj nazwę nowego folderu. Istniejące foldery nie zostaną zmienione.") + "\n" + picked.Path,
			Default: shelfName,
		})
		if err != nil {
			fail(err)
			return
		}
		if name.Cancelled {
			return
		}
		if strings.TrimSpace(name.Value) == "" || portablepath.SegmentProblem(name.Value) != nil {
			_ = c.cfg.Prompter.ShowInfo(ctx, platform.InfoRequest{Title: c.uiText("shelf.create.title", "Utwórz lokalny folder półki"), Text: c.uiText("shelf.create.invalid", "Podaj samą nazwę folderu, bez ścieżki.")})
			goto chooseLocalFolder
		}
		localPath = filepath.Join(picked.Path, name.Value)
	}
	if !c.canFetchShelf() {
		return false
	} // Recheck after the native picker/consent.
	if destination != "" {
		status, err = c.cfg.Shelf.(ShelfImporter).ShelfImport(ctx, serverID, repoID, channelID, uploadID, localPath, destination)
	} else {
		status, err = downloads.ShelfFetch(ctx, serverID, repoID, channelID, uploadID, localPath, false)
	}
	if err != nil {
		var presentation interface {
			PresentationError() (string, string, string, string)
		}
		if newFolder && errors.As(err, &presentation) {
			_, _, _, message := presentation.PresentationError()
			if message == "repo.rename_target_exists" {
				_ = c.cfg.Prompter.ShowInfo(ctx, platform.InfoRequest{Title: c.uiText("shelf.create.title", "Utwórz lokalny folder półki"), Text: c.uiText("shelf.create.exists", "Ta nazwa jest już zajęta. Wybierz inną nazwę lub miejsce. Niczego nie nadpisano.")})
				goto chooseLocalFolder
			}
		}
		fail(err)
		return
	}
	runningTitle := c.uiText("shelf.download.running", "Pobieranie z półki trwa")
	if destination != "" {
		runningTitle = c.uiText("shelf.import.running", "Pobieranie i umieszczanie pliku")
	}
	c.notify(ctx, platform.Notification{ID: key, Group: key, Title: runningTitle, Body: localPath})
	operationID, fetchID := status.OperationID, status.FetchID
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return // only presentation ends; daemon owns the transfer
		case <-ticker.C:
		}
		status, err = downloads.ShelfFetchStatus(ctx, operationID)
		if err != nil {
			fail(err)
			return
		}
		if status.FetchID != fetchID {
			return
		}
		if status.State == "failed" {
			fail(fmt.Errorf("%s", status.Error))
			return
		}
		if status.State == "complete" {
			title := c.uiText("shelf.download.complete", "Pobrano plik z półki")
			if destination != "" {
				title = c.uiText("shelf.import.complete", "Plik umieszczony w folderze macierzystym")
			}
			body := status.LocalPath
			if status.Destination != "" {
				body = status.Destination
			}
			c.notify(ctx, platform.Notification{ID: key, Group: key, Title: title, Body: body})
			return true
		}
	}
}

// The displayed list is the entire consent boundary. Do not relist to extend
// it while importing: every selected upload is reauthorized by the daemon.
func (c *Controller) importShelfItems(ctx context.Context, key, serverID, repoID, channelID, shelfName string, items []platform.ShelfItem) {
	if len(items) == 0 || c.cfg.Prompter == nil {
		return
	}
	seen := make(map[string]bool, len(items))
	for _, item := range items {
		if strings.TrimSpace(item.UploadID) == "" || seen[item.UploadID] {
			c.reportActionError(ctx, key, c.uiText("shelf.import.failed", "Nie udało się umieścić pliku"), c.uiText("feedback.n053", "Wybrany plik nie pochodzi z aktualnej listy."))
			return
		}
		seen[item.UploadID] = true
	}
	confirmed, err := c.cfg.Prompter.Confirm(ctx, platform.ConfirmRequest{
		PresentationKey: "confirm.shelfImportAll", PresentationArgs: map[string]string{"count": fmt.Sprint(len(items)), "name": shelfName},
		Title:       c.uiText("shelf.import.all", "Umieść wszystkie w folderze macierzystym"),
		Text:        fmt.Sprintf("Półka %s: %d plików. Istniejące pliki nie zostaną nadpisane. Błąd zatrzyma pozostałą część zadania.", shelfName, len(items)),
		ConfirmText: c.uiText("shelf.import.action", "Umieść w folderze macierzystym"), CancelText: c.uiText("action.cancel", "Anuluj"),
	})
	if err != nil || !confirmed || ctx.Err() != nil {
		return
	}
	done := 0
	for _, item := range items {
		if ctx.Err() != nil {
			return
		}
		if !c.downloadShelfItem(ctx, key, serverID, repoID, channelID, item.UploadID, shelfName, true) {
			if ctx.Err() == nil {
				c.notify(ctx, platform.Notification{ID: key + ".batch", Group: key, Title: c.uiText("shelf.import.batchStopped", "Osadzanie półki zatrzymane"), Body: fmt.Sprintf("%d / %d", done, len(items)), Urgency: platform.UrgencyCritical})
			}
			return
		}
		done++
		c.notify(ctx, platform.Notification{ID: key + ".batch", Group: key, Title: c.uiText("shelf.import.batchProgress", "Umieszczono pliki w folderze macierzystym"), Body: fmt.Sprintf("%d / %d", done, len(items))})
	}
}
