package commit

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"testing/fstest"

	"filees/pkg/client"
	"filees/pkg/portablepath"
	"filees/pkg/talk"
	"filees/pkg/watcher"
)

// statusClient answers one full-working-copy status and nothing else.
type statusClient struct {
	client.Client
	entries []client.StatusEntry
}

func (c *statusClient) Status(_ context.Context, _ string, _ []string) ([]client.StatusEntry, error) {
	return c.entries, nil
}

func TestOrdinaryNamesPassTheGate(t *testing.T) {
	wc := t.TempDir()
	for _, rel := range []string{"rysunek.dwg", "Umowa 2026-09.pdf", "kropka.w.srodku.txt"} {
		if problem := gateProblem(wc, rel); problem != nil {
			t.Errorf("gateProblem(%q) = %v, want accepted", rel, problem)
		}
	}
}

func TestReservedNameIsRefused(t *testing.T) {
	wc := t.TempDir()
	problem := gateProblem(wc, "projekt/CON.txt")
	if problem == nil || problem.Kind != portablepath.ReservedDevice {
		t.Fatalf("gateProblem = %v, want ReservedDevice", problem)
	}
}

// The name is fine alone; the sibling already on disk is what makes it
// impossible. This is the case that only a case-sensitive client can create,
// and the one the owner's message is written for.
func TestCollisionWithAnExistingSiblingIsRefused(t *testing.T) {
	wc := t.TempDir()
	if err := os.WriteFile(filepath.Join(wc, "Tekst.txt"), []byte("umowa"), 0o600); err != nil {
		t.Fatal(err)
	}
	problem := gateProblem(wc, "tekst.txt")
	if problem == nil || problem.Kind != portablepath.CaseCollision {
		t.Fatalf("gateProblem = %v, want CaseCollision", problem)
	}
	if problem.Detail != "Tekst.txt" {
		t.Fatalf("Detail = %q, want the colliding sibling named", problem.Detail)
	}
}

// A directory that cannot be read is not evidence of anything. Refusing here
// would turn one unreadable directory into a permanent block on every file in
// it.
func TestAnUnreadableDirectoryDoesNotBlock(t *testing.T) {
	wc := t.TempDir()
	if problem := gateProblem(wc, "nie/ma/takiego/katalogu/plik.txt"); problem != nil {
		t.Fatalf("gateProblem = %v, want accepted", problem)
	}
}

// Only new objects are gated. A path already under version control is past this
// question, and refusing its modifications would strand work FileES itself
// accepted earlier.
func TestOnlyNewObjectsAreGated(t *testing.T) {
	wc := t.TempDir()
	if err := os.WriteFile(filepath.Join(wc, "Tekst.txt"), []byte("umowa"), 0o600); err != nil {
		t.Fatal(err)
	}
	service := &Service{Logger: talk.With("portable-gate-test"), wc: wc}

	for _, op := range []watcher.OpType{watcher.Modified, watcher.Deleted} {
		if service.refuseUnportable(watcher.Event{Rel: "tekst.txt", Op: op}) {
			t.Errorf("op %v must not be gated", op)
		}
	}
	if !service.refuseUnportable(watcher.Event{Rel: "tekst.txt", Op: watcher.Added}) {
		t.Error("a new object with a colliding name must be refused")
	}
}

func TestUnportableNamesAreDerivedFromDisk(t *testing.T) {
	wc := t.TempDir()
	if err := os.WriteFile(filepath.Join(wc, "Tekst.txt"), []byte("umowa"), 0o600); err != nil {
		t.Fatal(err)
	}
	service := &Service{Cli: &statusClient{entries: []client.StatusEntry{
		{Path: "tekst.txt", Item: "unversioned"},   // collides with Tekst.txt
		{Path: "CON.txt", Item: "unversioned"},     // reserved device
		{Path: "rysunek.dwg", Item: "unversioned"}, // perfectly fine
		{Path: "Tekst.txt", Item: "normal"},        // versioned, not our question
		{Path: "rysunek.dwl", Item: "unversioned"}, // AutoCAD litter, ignored by policy
	}}}

	got, err := service.UnportableNames(context.Background(), wc)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d entries, want 2: %+v", len(got), got)
	}
	if got[0].Rel != "tekst.txt" || got[1].Rel != "CON.txt" {
		t.Fatalf("unexpected entries: %+v", got)
	}
	if got[0].Kind != portablepath.CaseCollision.Token() || got[0].Detail != "Tekst.txt" {
		t.Fatalf("first entry = %+v, want a named case collision", got[0])
	}
	if got[1].Kind != portablepath.ReservedDevice.Token() {
		t.Fatalf("second entry = %+v, want a reserved device", got[1])
	}
}

func TestSweepNameProblemsMatchesGateAndReadsEachParentOnce(t *testing.T) {
	wc := t.TempDir()
	var status []client.StatusEntry
	for _, dir := range []string{"first", "second"} {
		if err := os.Mkdir(filepath.Join(wc, dir), 0700); err != nil {
			t.Fatal(err)
		}
		for i := range 128 {
			name := fmt.Sprintf("Szkic-%03d.txt", i)
			if err := os.WriteFile(filepath.Join(wc, dir, name), nil, 0600); err != nil {
				t.Fatal(err)
			}
			status = append(status, client.StatusEntry{Path: fmt.Sprintf("%s/szkic-%03d.txt", dir, i), Item: "unversioned"})
		}
	}
	status = append(status, client.StatusEntry{Path: "gone/x", Item: "unversioned"}, client.StatusEntry{Path: "gone/y", Item: "unversioned"},
		client.StatusEntry{Path: "invalid/CON.txt", Item: "unversioned"}, client.StatusEntry{Path: "ignore/x.dwl", Item: "unversioned"},
		client.StatusEntry{Path: "versioned/x", Item: "normal"})
	var want []UnportableName
	for _, e := range status[:len(status)-2] {
		if p := gateProblem(wc, e.Path); p != nil {
			want = append(want, UnportableName{e.Path, p.Kind.Token(), p.Detail})
		}
	}
	reads := map[string]int{}
	got, err := sweepNameProblems(context.Background(), wc, status, func(p string) ([]os.DirEntry, error) {
		reads[filepath.Base(p)]++
		return os.ReadDir(p)
	})
	if err != nil || len(want) != 257 || !slices.Equal(want, got) {
		t.Fatalf("legacy=%d sweep=%d equal=%v err=%v", len(want), len(got), slices.Equal(want, got), err)
	}
	if len(reads) != 3 || reads["first"] != 1 || reads["second"] != 1 || reads["gone"] != 1 {
		t.Fatalf("readDir counts %v", reads)
	}
	if err := os.Remove(filepath.Join(wc, "first", "Szkic-000.txt")); err != nil {
		t.Fatal(err)
	}
	if p := gateProblem(wc, status[0].Path); p != nil {
		t.Fatalf("stale live check: %+v", p)
	}
	got, err = sweepNameProblems(context.Background(), wc, status, os.ReadDir)
	if err != nil || !slices.Equal(want[1:], got) {
		t.Fatal("next sweep reused old directory")
	}
}

func TestSweepNameProblemsUnicodeAndExactMatch(t *testing.T) {
	fs := fstest.MapFS{"I.txt": {}, "i.txt": {}, "ı.txt": {}, "einzeln": {}}
	names := []string{"I.txt", "i.txt", "ı.txt", "einzeln"}
	var status []client.StatusEntry
	var want []UnportableName
	for _, name := range names {
		status = append(status, client.StatusEntry{Path: name, Item: "unversioned"})
		if other := portablepath.Collides(name, []string{"I.txt", "einzeln", "i.txt", "ı.txt"}); other != "" {
			want = append(want, UnportableName{name, portablepath.CaseCollision.Token(), other})
		}
	}
	got, err := sweepNameProblems(context.Background(), ".", status, fs.ReadDir)
	if err != nil || len(want) != 3 || !slices.Equal(got, want) {
		t.Fatalf("got=%v want=%v err=%v", got, want, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if got, err := sweepNameProblems(ctx, ".", status, fs.ReadDir); err != context.Canceled || got != nil {
		t.Fatalf("cancel = %v, %v", got, err)
	}
}

func BenchmarkPortableNameSweep(b *testing.B) {
	wc := b.TempDir()
	var rows []client.StatusEntry
	for i := range 512 {
		name := fmt.Sprintf("drawing-%04d.txt", i)
		if err := os.WriteFile(filepath.Join(wc, name), nil, 0600); err != nil {
			b.Fatal(err)
		}
		rows = append(rows, client.StatusEntry{Path: name, Item: "unversioned"})
	}
	b.Run("per-entry", func(b *testing.B) {
		for b.Loop() {
			for _, row := range rows {
				if gateProblem(wc, row.Path) != nil {
					b.Fatal("unexpected refusal")
				}
			}
		}
	})
	b.Run("per-directory", func(b *testing.B) {
		for b.Loop() {
			out, err := sweepNameProblems(context.Background(), wc, rows, os.ReadDir)
			if err != nil || len(out) != 0 {
				b.Fatal(out, err)
			}
		}
	})
}
