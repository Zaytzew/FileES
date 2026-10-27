package contracttests

import (
	"testing"

	contract "filees/pkg/contract/v1"
	"filees/pkg/ipcclient"
)

func TestRepoPauseClientCarriesServerAndRepoIdentity(t *testing.T) {
	for _, paused := range []bool{true, false} {
		command := contract.CmdRepoResume
		if paused {
			command = contract.CmdRepoPause
		}
		requests := make(chan contract.Request, 1)
		sock := startFakeDaemon(t, func(req contract.Request) contract.Response {
			requests <- req
			return contract.OKResponse(req.RequestID, contract.RepoPauseStatus{Paused: paused})
		})
		if err := ipcclient.New(sock, "pause-test").RepoPause(t.Context(), "server", "repo", paused); err != nil {
			t.Fatal(err)
		}
		req := <-requests
		var payload contract.RepoPausePayload
		if err := contract.DecodePayload(req.Payload, &payload); err != nil || payload.ServerID != "server" || req.RepoID != "repo" || req.Command != command {
			t.Fatal(req, payload, err)
		}
	}
}
