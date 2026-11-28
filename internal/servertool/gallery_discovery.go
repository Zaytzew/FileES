package servertool

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"filees/pkg/activation"
	"filees/pkg/clientview"
	"filees/pkg/onboarding"
	"filees/pkg/serverconfig"
	"github.com/google/uuid"
)

func runGalleryReconcile(path string, stdout, stderr io.Writer) int {
	_, c, err := openFiles(path, toolAccess{name: "filees-operation/reconcile-gallery", areas: onboarding.AreaOperations, needSVN: true, needCapacityWriter: true})
	if err != nil {
		report(stderr, "gallery configuration", err)
		return ExitConfig
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	updated, err := reconcileGalleryDiscovery(ctx, c)
	if err != nil {
		report(stderr, "gallery announcements", err)
		return ExitTempFail
	}
	if writeJSON(stdout, map[string]any{"schema": "filees.operation-result/v1", "status": "ok", "gallery_announcements_updated": updated}) != nil {
		return ExitSoftware
	}
	return ExitOK
}

// Only the existing capacity-admitted maintenance command calls this. Use the
// same WC lock/cleanup as other service projections. Never touch user repos.
func reconcileGalleryDiscovery(ctx context.Context, c serverconfig.Config) (int, error) {
	realm := ""
	if c.Gallery != nil && c.Gallery.Enabled {
		realm = c.Activation.GalleryReaderRealm
		id, err := uuid.Parse(realm)
		if err != nil || id == uuid.Nil || id.String() != realm || realm != c.Gallery.RealmID {
			return 0, errors.New("enabled Gallery requires a configured preview reader; no announcements changed")
		}
	}
	count := 0
	err := withServiceWorkingCopy(ctx, c.Activation, func() error {
		paths, err := galleryEdits(c.Activation.ServiceWorkingCopy, realm)
		if err != nil || len(paths) == 0 {
			return err
		}
		var targets []string
		svn := func(args ...string) error {
			out, e := exec.CommandContext(ctx, c.Activation.SVNBinary, args...).CombinedOutput()
			if e != nil {
				return fmt.Errorf("svn %s: %w: %.512s", args[0], e, out)
			}
			return nil
		}
		for _, p := range paths {
			if p.content != nil {
				if err = stageGalleryAnnouncement(p.path, p.content); err != nil {
					return err
				}
				if err = svn("add", "--force", "--non-interactive", "--", p.path); err != nil {
					return err
				}
			} else if err = svn("delete", "--non-interactive", "--", p.path); err != nil {
				return err
			}
			targets = append(targets, p.path)
		}
		if err = svn(append([]string{"commit", "--depth", "empty", "--non-interactive", "--no-auth-cache", "-m", "filees: reconcile Gallery reader announcements", "--"}, targets...)...); err != nil {
			return err
		}
		count = len(targets)
		return nil
	})
	return count, err
}

type galleryEdit struct {
	path    string
	content []byte
}

func stageGalleryAnnouncement(path string, raw []byte) error {
	// Replace the WC directory entry; never truncate an existing inode.
	// Only the later SVN commit makes the staged bytes durable for clients.
	f, err := os.CreateTemp(filepath.Dir(path), ".gallery-stage-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, writeErr := f.Write(raw)
	if err = errors.Join(writeErr, f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

// Build the complete plan before the first write. Parents and children in
// the service repo are versioned; an SVN symlink is never a write target.
func galleryEdits(wc, realm string) ([]galleryEdit, error) {
	// A typo can still be a canonical UUID. Do not withdraw the previous
	// realm's announcements if the requested destination does not exist.
	if realm != "" {
		var r activation.Realm
		if err := galleryRecord(wc, filepath.Join("realms", realm+".json"), &r); err != nil {
			return nil, err
		}
		if r.Schema != activation.RealmSchema || r.RealmID != realm || r.State != "active" {
			return nil, errors.New("selected realm is not active")
		}
	}
	root := filepath.Join(wc, "clients")
	info, err := os.Lstat(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, errors.New("invalid clients projection root")
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	raw, err := json.MarshalIndent(clientview.ReaderAnnouncement(), "", "  ")
	if err != nil {
		return nil, err
	}
	raw = append(raw, '\n')
	var edits []galleryEdit
	for _, d := range entries {
		id := d.Name()
		u, e := uuid.Parse(id)
		if e != nil || u == uuid.Nil || u.String() != id || !d.IsDir() {
			return nil, fmt.Errorf("invalid client projection directory %q", id)
		}
		dir := filepath.Join(root, id)
		p := filepath.Join(dir, clientview.GalleryFileName)
		st, e := os.Lstat(p)
		exists := e == nil
		if e != nil && !errors.Is(e, os.ErrNotExist) {
			return nil, e
		}
		if exists && (!st.Mode().IsRegular() || st.Size() > 16384) {
			return nil, fmt.Errorf("unexpected announcement for %s", id)
		}
		want := false
		if realm != "" {
			var client struct {
				Schema      string
				ClientID    string `json:"client_id"`
				RealmID     string `json:"realm_id"`
				State, Kind string
			}
			if e = galleryRecord(wc, filepath.Join("clients", id+".json"), &client); e != nil {
				return nil, e
			}
			if client.Schema != activation.ClientSchema || client.ClientID != id {
				return nil, fmt.Errorf("invalid canonical client %s", id)
			}
			want = client.RealmID == realm && client.State == "active" && (client.Kind == "" || client.Kind == onboarding.KindDesktop)
			if want {
				vp := filepath.Join(dir, "view.json")
				fi, e := os.Lstat(vp)
				if e != nil {
					return nil, e
				}
				if !fi.Mode().IsRegular() {
					return nil, errors.New("invalid client view file")
				}
				v, e := clientview.Load(vp)
				if e != nil {
					return nil, e
				}
				if v.ClientID != id || v.RealmID != realm {
					return nil, fmt.Errorf("projection identity differs for %s", id)
				}
			}
		}
		if !want {
			if exists {
				edits = append(edits, galleryEdit{path: p})
			}
			continue
		}
		if exists {
			old, e := os.ReadFile(p)
			if e != nil {
				return nil, e
			}
			if bytes.Equal(old, raw) {
				continue
			}
		}
		edits = append(edits, galleryEdit{p, raw})
	}
	return edits, nil
}

func galleryRecord(wc, relative string, value any) error {
	p := filepath.Join(wc, "admin", relative)
	for _, parent := range []string{filepath.Join(wc, "admin"), filepath.Dir(p)} {
		st, e := os.Lstat(parent)
		if e != nil {
			return e
		}
		if !st.IsDir() {
			return errors.New("invalid canonical record directory")
		}
	}
	st, e := os.Lstat(p)
	if e != nil {
		return e
	}
	if !st.Mode().IsRegular() || st.Size() > 65536 {
		return errors.New("invalid canonical record file")
	}
	raw, e := os.ReadFile(p)
	if e != nil {
		return e
	}
	return json.Unmarshal(raw, value)
}
