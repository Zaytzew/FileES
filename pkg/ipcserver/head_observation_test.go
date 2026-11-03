package ipcserver

import (
	contract "filees/pkg/contract/v1"
	"testing"
)

func TestObservedHeadDistinguishesUnknownEmptyAndOffline(t *testing.T) {
	rs := &RepoState{}
	if rev, online, known := rs.ObservedHeadRevision(); rev != 0 || online || known {
		t.Fatal(rev, online, known)
	}
	rs.SetConnectivity(contract.ConnOnline)
	rs.SetHeadRev(99) // display fallback is not a remote observation
	if _, online, known := rs.ObservedHeadRevision(); !online || known {
		t.Fatal("unknown was promoted")
	}
	rs.SetObservedHeadRevision(0)
	if rev, online, known := rs.ObservedHeadRevision(); rev != 0 || !online || !known {
		t.Fatal("empty repository not confirmed", rev, online, known)
	}
	rs.SetObservedHeadRevision(7)
	rs.SetConnectivity(contract.ConnOffline)
	if rev, online, known := rs.ObservedHeadRevision(); rev != 7 || online || !known {
		t.Fatal("offline lost knowledge or claimed freshness")
	}
}
