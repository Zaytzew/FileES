package contracttests

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	contract "filees/pkg/contract/v1"
	"filees/pkg/ipcclient"
	"filees/pkg/ipcserver"
)

func TestGalleryDiscoveryWire(t *testing.T) {
	sock := testSocketPath(t)
	s := ipcserver.New(sock)
	s.SetVersion("discovery-test")
	for _, n := range []string{"3", "2", "1"} {
		id := "srv-" + n
		s.RegisterActivation(contract.ActivationStatus{ServerID: id, DisplayName: "Example " + n, RealmID: "realm", ClientID: "client", ViewSyncedAt: "2026-11-28T12:00:00Z", ViewGeneration: 1})
		switch n {
		case "1":
			s.BeginGalleryWatch(t.Context(), id)("client", "realm", "supported", []string{"galeria.reader/v1"}, nil)
		case "2":
			s.BeginGalleryWatch(t.Context(), id)("client", "realm", "unsupported", nil, nil)
		case "3":
			old := s.BeginGalleryWatch(t.Context(), id)
			s.BeginGalleryWatch(t.Context(), id)
			old("client", "realm", "supported", []string{"galeria.reader/v1"}, nil)
		}
	}
	if err := s.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	client := ipcclient.New(sock, "filees-gallery/test")
	for key, command := range map[string]string{"hello": contract.CmdSystemHello, "context": contract.CmdGalleryContext} {
		req := contract.Request{Protocol: contract.Protocol, RequestID: key, ClientID: "filees-gallery/test", Command: command, Payload: json.RawMessage("{}")}
		resp, err := client.Do(t.Context(), req)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile("testdata/gallery/" + key + ".json")
		if err != nil {
			t.Fatal(err)
		}
		gotRaw, err := json.Marshal(resp)
		if err != nil {
			t.Fatal(err)
		}
		var got, want any
		if json.Unmarshal(gotRaw, &got) != nil || json.Unmarshal(raw, &want) != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("%s response: %s", key, gotRaw)
		}
	}
	// Losing freshness or removing a profile must not keep serving yesterday's
	// positive announcement; a later successful sync can enable it again.
	query := func() []contract.GalleryServer {
		t.Helper()
		resp, err := client.Do(t.Context(), contract.Request{Protocol: contract.Protocol, RequestID: "transition", ClientID: "filees-gallery/test", Command: contract.CmdGalleryContext, Payload: json.RawMessage("{}")})
		var result contract.GalleryContextResult
		if err != nil || json.Unmarshal(resp.Result, &result) != nil {
			t.Fatalf("context: %v, %v", resp, err)
		}
		return result.Servers
	}
	for _, a := range []contract.ActivationStatus{{ViewSyncFailures: 1}, {Detached: true}, {ServerViewGeneration: 2, ViewGeneration: 1}, {}} {
		a.ServerID = "srv-1"
		a.ViewSyncedAt = "2026-11-28T12:05:00Z"
		s.SetActivationFreshness(a)
		want := "unavailable"
		if !a.Detached && a.ViewSyncFailures == 0 && a.ServerViewGeneration == 0 {
			want = "supported"
		}
		if got := query()[0]; got.Gallery != want || (len(got.Reader) != 0) != (want == "supported") {
			t.Fatal(got, want)
		}
	}
	// Only a local absolute path enables execution. Keep the discovery-only
	// fixture for old clients and normalize OS-specific paths in this example.
	executable := filepath.Join(t.TempDir(), "filees")
	s.SetGalleryExecutable(executable)
	v, err := client.GalleryContext(t.Context())
	if err != nil || v.Exec != executable {
		t.Fatal(v, err)
	}
	raw, err := os.ReadFile("testdata/gallery/context-exec.json")
	if err != nil {
		t.Fatal(err)
	}
	var want contract.GalleryContextResult
	if err = json.Unmarshal(raw, &want); err != nil {
		t.Fatal(err)
	}
	want.Exec = executable
	if !reflect.DeepEqual(*v, want) {
		t.Fatalf("got %+v, want %+v", *v, want)
	}
	s.SetGalleryExecutable("relative")
	v, err = client.GalleryContext(t.Context())
	if err != nil || v.Exec != "" || v.Servers[0].ClientID != "" {
		t.Fatalf("relative exec: %+v, %v", v, err)
	}
	s.RemoveServer("srv-1")
	if got := query(); len(got) != 2 || got[0].ServerID != "srv-2" {
		t.Fatal(got)
	}
}
