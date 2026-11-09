package clientupdate

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestRunningMSIReleasePersistsFloorAcrossOlderReinstall(t *testing.T) {
	store := StateStore{Path: filepath.Join(t.TempDir(), "state.json")}
	newer := &Service{State: store, CurrentVersion: "0.2.0.2424", Resolver: resolverStub{resolved: resolvedRelease(2424, "r2424", "0.2.0.2424")}, Installer: &installerStub{}}
	if _, err := newer.Status(context.Background()); err != nil {
		t.Fatal(err)
	}
	state, err := store.Load()
	if err != nil || state.HighestSequence != 2424 {
		t.Fatalf("MSI release did not establish floor: %+v %v", state, err)
	}
	installer := &installerStub{}
	older := &Service{State: store, CurrentVersion: "0.2.0.2406", Resolver: resolverStub{resolved: resolvedRelease(2412, "r2412", "0.2.0.2412")}, Installer: installer}
	if _, err := older.Apply(context.Background()); err == nil || installer.applyCalls != 0 {
		t.Fatal("older reinstallation bypassed floor", err, installer.applyCalls)
	}
	older.Resolver = resolverStub{resolved: resolvedRelease(2424, "r2424", "0.2.0.2424")}
	if _, err := older.Apply(context.Background()); err != nil || installer.applyCalls != 1 {
		t.Fatal("valid repair to recorded floor refused", err, installer.applyCalls)
	}
	accepted, err := store.Load()
	if err != nil || accepted.ReleaseID != "r2424" {
		t.Fatal("completed install did not bind release identity", accepted, err)
	}
	fork := resolvedRelease(2424, "other", "0.2.0.2424")
	if accepted.Check(fork.Envelope) == nil {
		t.Fatal("same-sequence fork accepted after completed repair")
	}
}

func TestRunningReleaseObservationIsOfflineAndNeverLowersReceipts(t *testing.T) {
	for _, version := range []string{"0.2.0.2424", "0.2.0+r2424", "0.2.0+r9999-dev", "dev", "1.2.3", "0.2.0.18446744073709551616"} {
		t.Run(version, func(t *testing.T) {
			store := StateStore{Path: filepath.Join(t.TempDir(), "state.json")}
			prior := State{Schema: 1, HighestSequence: 2406, SecurityEpoch: 3, ReleaseID: "r2406", InstalledVersion: "0.2.0.2406"}
			if err := store.Save(prior); err != nil {
				t.Fatal(err)
			}
			s := &Service{State: store, CurrentVersion: version}
			if err := s.ObserveRunningRelease(); err != nil {
				t.Fatal(err)
			}
			got, err := store.Load()
			if err != nil {
				t.Fatal(err)
			}
			if version == "0.2.0.2424" || version == "0.2.0+r2424" {
				if got.HighestSequence != 2424 || got.SecurityEpoch != 3 || got.ReleaseID != "" {
					t.Fatal("invented or lost receipt", got)
				}
				s.CurrentVersion = "0.2.0.2406"
				if err := s.ObserveRunningRelease(); err != nil {
					t.Fatal(err)
				}
				after, _ := store.Load()
				if after != got {
					t.Fatal("older install lowered floor", after, got)
				}
			} else if got != prior {
				t.Fatal("development/unknown version changed floor", got)
			}
		})
	}
}

func TestRunningReleaseDoesNotBypassEpochForkOrPersistenceFailure(t *testing.T) {
	for _, mode := range []string{"epoch", "fork", "inconsistent-version", "persist"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			store := StateStore{Path: filepath.Join(root, "state.json")}
			prior := State{Schema: 1, HighestSequence: 2424, SecurityEpoch: 2, ReleaseID: "r2424"}
			if err := store.Save(prior); err != nil {
				t.Fatal(err)
			}
			remote := resolvedRelease(2412, "r2412", "0.2.0.2412")
			remote.Envelope.SecurityEpoch = 2
			switch mode {
			case "epoch":
				remote.Envelope.SecurityEpoch = 1
			case "fork":
				remote.Envelope.Sequence = 2424
				remote.Envelope.ReleaseID = "other"
			case "inconsistent-version":
				remote.Manifest.Version = "0.2.0.2500"
			case "persist":
				store.Path = filepath.Join(root, "file", "state.json")
				if err := os.WriteFile(filepath.Join(root, "file"), []byte("obstruction"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			installer := &installerStub{}
			s := &Service{State: store, CurrentVersion: "0.2.0.2424", Resolver: resolverStub{resolved: remote}, Installer: installer}
			if _, err := s.Apply(context.Background()); err == nil || installer.applyCalls != 0 {
				t.Fatal("unsafe update accepted", mode, err)
			}
		})
	}
}
