package servertool

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"filees/internal/svnurl"
	"filees/pkg/repoworker"
	v1 "filees/pkg/reservation/v1"
	"filees/pkg/serverconfig"
)

// One local svn process for all currently authorized roots. SVN resolves
// HEAD independently per URL; there is no cross-repository snapshot promise.
func repositoryHeads(c serverconfig.Config, client string, req v1.HeadRequest) ([]byte, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	var result []byte
	err := repoworker.WithFileLockContext(ctx, filepath.Join(c.Activation.Root, ".service-wc.lock"), func() error {
		fence, err := stateObservationFence(c.Activation.Root)
		if err != nil {
			return err
		}
		view, _, err := authorizedStateView(c.Activation.ServiceWorkingCopy, client, v1.Request{Schema: v1.StateSchema})
		if err != nil {
			return err
		}
		if v1.BatchScope(c.ServerID, view) != req.Scope {
			return errors.New("HEAD authority changed")
		}
		authority := repoworker.PassportReplacementAuthority{ServiceWC: c.Activation.ServiceWorkingCopy}
		session := repoworker.Session{ClientID: client, RealmID: view.RealmID, Repositories: view.Repositories}
		r := v1.HeadResponse{Schema: req.Schema, Scope: req.Scope, Server: c.ServerID, Client: client, Realm: view.RealmID}
		args := []string{"info", "--non-interactive", "-r", "HEAD", "--depth", "empty", "--xml", "--"}
		urls := map[string]int{}
		for i, id := range req.IDs {
			r.Entries = append(r.Entries, v1.HeadEntry{ID: id})
			if authority.AuthorizeOwnershipRead(session, id) != nil {
				continue
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			root := filepath.Join(c.Repositories.Root, id)
			st, err := os.Lstat(root)
			if err != nil || !st.IsDir() || st.Mode()&os.ModeSymlink != 0 {
				continue
			}
			u := svnurl.File(root)
			parsed, err := url.Parse(u)
			if err != nil {
				return err
			}
			urls[parsed.Path] = i
			args = append(args, u+"@")
		}
		if len(urls) > 0 {
			cmd := exec.CommandContext(ctx, c.Activation.SVNBinary, args...)
			stdout, err := cmd.StdoutPipe()
			if err != nil {
				return err
			}
			if err = cmd.Start(); err != nil {
				return err
			}
			raw, err := io.ReadAll(io.LimitReader(stdout, (1<<20)+1))
			stdout.Close()
			waitErr := cmd.Wait()
			if err != nil || waitErr != nil {
				return errors.New("HEAD repository inspection unavailable")
			}
			var info struct {
				XMLName xml.Name `xml:"info"`
				Entries []struct {
					Kind     string `xml:"kind,attr"`
					Revision *int64 `xml:"revision,attr"`
					URL      string `xml:"url"`
					Root     string `xml:"repository>root"`
					UUID     string `xml:"repository>uuid"`
				} `xml:"entry"`
			}
			if len(raw) > 1<<20 || xml.Unmarshal(raw, &info) != nil {
				return errors.New("invalid SVN HEAD inspection")
			}
			for _, e := range info.Entries {
				u, parseErr := url.Parse(e.URL)
				if parseErr != nil || u.Scheme != "file" || u.Host != "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
					return errors.New("invalid SVN HEAD URL")
				}
				i, ok := urls[u.Path]
				if !ok || e.URL != e.Root || e.Kind != "dir" || e.Revision == nil {
					return errors.New("SVN HEAD root mismatch")
				}
				delete(urls, u.Path)
				r.Entries[i].UUID = e.UUID
				r.Entries[i].Revision = e.Revision
			}
			if len(urls) != 0 {
				return errors.New("incomplete SVN HEAD inspection")
			}
		}
		result, err = json.Marshal(r)
		if err != nil {
			return err
		}
		if _, err = v1.ParseHeadResponse(result, req, c.ServerID, client, view.RealmID); err != nil {
			return err
		}
		if err = ctx.Err(); err != nil {
			return err
		}
		return fence()
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}
