package actions

import (
	"context"
	"filees/internal/gui/tray"
)

type syncPauser interface {
	SyncPause(context.Context, bool) error
}

type repoPauser interface {
	RepoPause(context.Context, string, string, bool) error
}

func (c *Controller) startRepoPause(ctx context.Context, intent tray.Intent) {
	vm := c.cfg.ViewModel()
	repo, ok := findRepo(vm, intent.RepoID)
	if !ok || repo.ServerID != intent.ServerID || !vm.CanPauseRepository(repo) {
		return
	}
	key := "repo-pause:" + intent.ServerID + ":" + intent.RepoID
	if !c.beginOperation(key) {
		return
	}
	c.tasks.Add(1)
	go func() {
		defer c.tasks.Done()
		defer c.endOperation(key)
		pauser, ok := c.cfg.Shouts.(repoPauser)
		if !ok {
			return
		}
		latest := c.cfg.ViewModel()
		current, ok := findRepo(latest, intent.RepoID)
		if !ok || current.ServerID != intent.ServerID || !latest.CanPauseRepository(current) {
			return
		}
		if err := pauser.RepoPause(ctx, intent.ServerID, intent.RepoID, intent.Kind == tray.IntentPauseRepository); err != nil {
			c.reportActionError(ctx, key, c.uiText("pause.failed", "Nie udało się zmienić pauzy"), c.actionErrorBody(err))
		}
		if c.cfg.Refresh != nil {
			c.cfg.Refresh()
		}
	}()
}

func (c *Controller) startSyncPause(ctx context.Context, kind tray.IntentKind) {
	if !c.beginOperation("sync-pause") {
		return
	}
	c.tasks.Add(1)
	go func() {
		defer c.tasks.Done()
		defer c.endOperation("sync-pause")
		pauser, ok := c.cfg.Shouts.(syncPauser)
		if !ok {
			return
		}
		if err := pauser.SyncPause(ctx, kind == tray.IntentPauseSync); err != nil {
			c.reportActionError(ctx, "sync-pause", c.uiText("pause.failed", "Nie udało się zmienić pauzy"), c.actionErrorBody(err))
		}
		if c.cfg.Refresh != nil {
			c.cfg.Refresh()
		}
	}()
}
