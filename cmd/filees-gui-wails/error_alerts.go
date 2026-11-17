package main

import (
	"fmt"
	"strings"
	"time"

	"filees/internal/gui/platform"
	"filees/pkg/errcat"
)

// errorAlertPolicy observes only fresh presentation snapshots. Historical
// records establish a baseline, not an OS notification storm after startup.
// Details are deliberately absent from ErrorProjection and from native toasts.
type errorAlertPolicy struct {
	initialized bool
	seen        map[string]bool
	active      map[string]bool
	states      map[string]string
	since       time.Time
	now         func() time.Time
}

const errorAlertMemory = 1000

func actionableError(record ErrorProjection) bool {
	if record.Severity == string(errcat.SevFatal) {
		return true
	}
	if record.Severity != string(errcat.SevError) && record.Severity != string(errcat.SevWarn) {
		return false
	}
	// Retry hints explicitly mean that the current observation is not a
	// permanent verdict. Never infer persistence from an English message.
	return record.Hint == string(errcat.HintRequireAction) || record.Hint == string(errcat.HintAdminOnly)
}

func (policy *errorAlertPolicy) Observe(snapshot Snapshot, locales ...nativeLanguage) []platform.Notification {
	if !snapshot.Connected || snapshot.Stale {
		return nil
	}
	states := make(map[string]string, len(snapshot.Repositories))
	names := make(map[string]string, len(snapshot.Repositories))
	for _, repo := range snapshot.Repositories {
		states[repo.ID] = repo.State
		if repo.State == "active" && (repo.Connectivity != "online" || repo.DisplayState == "attention") {
			states[repo.ID] = "unconfirmed"
		}
		names[repo.ID] = repo.DisplayName
	}
	if !policy.initialized {
		policy.initialized = true
		policy.since = time.Now().UTC().Truncate(time.Second)
		if policy.now != nil {
			policy.since = policy.now().UTC().Truncate(time.Second)
		}
		policy.seen, policy.active = map[string]bool{}, map[string]bool{}
		for _, record := range snapshot.Errors {
			policy.seen[record.RepoID+"\x00"+record.ID] = true
		}
		policy.states = states
		return nil
	}
	for key := range policy.active {
		repo := strings.SplitN(key, "\x00", 2)[0]
		if before, known := policy.states[repo]; known && before != "active" && states[repo] == "active" {
			delete(policy.active, key) // Only a fresh observed recovery rearms an episode.
		}
	}
	policy.states = states
	var fresh []ErrorProjection
	for _, record := range snapshot.Errors {
		if record.ID == "" || policy.seen[record.RepoID+"\x00"+record.ID] {
			continue
		}
		policy.seen[record.RepoID+"\x00"+record.ID] = true
		at, err := time.Parse(time.RFC3339Nano, record.Timestamp)
		if err != nil || at.Before(policy.since) {
			continue
		}
		key := record.RepoID + "\x00" + record.Code
		if !actionableError(record) || policy.active[key] {
			continue
		}
		policy.active[key] = true
		fresh = append(fresh, record)
	}
	if len(policy.seen) > errorAlertMemory {
		// Keep the current feed as baseline; active episodes remain remembered
		// even when journal retention temporarily drops their records.
		policy.seen = map[string]bool{}
		for _, record := range snapshot.Errors {
			policy.seen[record.RepoID+"\x00"+record.ID] = true
		}
	}
	if len(fresh) == 0 {
		return nil
	}
	language := nativePresentationLanguage(locales)
	var body string
	if len(fresh) == 1 {
		record := fresh[0]
		name := strings.TrimSpace(names[record.RepoID])
		if name == "" {
			name = record.RepoID
		}
		if name == "" {
			name = "FileES"
		}
		body = language.format("notification.actionError.body", map[string]string{
			"repo": compactAlertText(name, 64), "code": compactAlertText(record.Code, 24), "message": compactAlertText(record.Message, 120),
		})
	} else {
		var repositories []string
		included := map[string]bool{}
		for _, record := range fresh {
			name := strings.TrimSpace(names[record.RepoID])
			if name == "" {
				name = record.RepoID
			}
			if name == "" {
				name = "FileES"
			}
			if !included[name] && len(repositories) < 3 {
				included[name] = true
				repositories = append(repositories, compactAlertText(name, 48))
			}
		}
		body = language.format("notification.actionError.multiple", map[string]string{
			"count": fmt.Sprint(len(fresh)), "repos": strings.Join(repositories, ", "),
		})
	}
	return []platform.Notification{{ID: "sync.action-errors." + fresh[len(fresh)-1].RepoID + ":" + fresh[len(fresh)-1].ID,
		Group: "sync.action-errors." + fresh[0].RepoID + "." + fresh[0].Code, Title: language.text("notification.actionError.title"),
		Body: body, Urgency: platform.UrgencyCritical}}
}

func compactAlertText(value string, limit int) string {
	text := []rune(strings.Join(strings.Fields(value), " "))
	if len(text) > limit {
		return string(text[:limit-1]) + "…"
	}
	return string(text)
}
