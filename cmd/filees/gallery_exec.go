package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"filees/pkg/clientprofile"
	contract "filees/pkg/contract/v1"
	"filees/pkg/errcat"
	"filees/pkg/ipcclient"
	"filees/pkg/sshexec"
)

const galleryReader = "galeria.reader/v1"

func galleryExecutable() string {
	allowed, err := clientChannelSelectionAllowed()
	if err != nil || !allowed {
		return ""
	}
	path, err := os.Executable()
	if err != nil || !filepath.IsAbs(path) {
		return ""
	}
	return path
}

func galleryExecMain(args []string, in io.Reader, out, diag io.Writer) int {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	refuse := func(key errcat.Key, code int) int {
		fmt.Fprintln(diag, errcat.New(key, nil, nil))
		return code
	}
	flags := flag.NewFlagSet("gallery-exec", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	id := flags.String("server", "", "")
	reader := flags.String("contract", "", "")
	if flags.Parse(args) != nil || flags.NArg() != 0 || *id == "" || *id == "." || *id == ".." || strings.ContainsAny(*id, "/\\\x00\r\n\t ") || *reader != galleryReader {
		return refuse("gallery.contract_unsupported", 64)
	}
	if galleryExecutable() == "" {
		return refuse("gallery.reader_unsupported", 69)
	}
	if err := watchGalleryParent(ctx, cancel); err != nil {
		return refuse("gallery.reader_unavailable", 75)
	}
	c := ipcclient.New(ipcclient.DefaultSocketPath(), "filees-gallery-exec")
	check, stop := context.WithTimeout(ctx, 5*time.Second)
	view, err := c.GalleryContext(check)
	if err != nil {
		stop()
		return refuse("gallery.daemon_unavailable", 69)
	}
	entry, key := galleryGrant(*view, *id)
	if key == "gallery.server_unknown" {
		if status, e := c.SystemStatus(check); e == nil {
			for _, d := range status.Detachments {
				if d.ServerID == *id {
					key = "gallery.profile_inactive"
					break
				}
			}
		}
	}
	stop()
	if key != "" {
		return refuse(key, 69)
	}
	p, err := galleryProfile(clientprofile.DefaultRoot(), entry)
	if err != nil {
		return refuse("gallery.profile_inactive", 69)
	}
	host := p.Address
	if h, _, e := net.SplitHostPort(host); e == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	if host == "" || strings.ContainsAny(host, "@/\\ \t\n\r\x00") {
		return refuse("gallery.profile_inactive", 69)
	}
	opts := sshexec.Options{Identity: p.IdentityFile, KnownHosts: p.KnownHosts, Port: p.SSHPort, AliveInterval: 15 * time.Second, AliveCountMax: 3, CloseOnInputEOF: true}
	code, err := sshexec.Run(ctx, opts, "_filees-client@"+host, "filees gallery-read-v1", in, out, diag)
	if err != nil {
		fmt.Fprintln(diag, errcat.New(errcat.KeyConnectionDropped, nil, err))
	}
	return code
}

func galleryGrant(view contract.GalleryContextResult, id string) (contract.GalleryServer, errcat.Key) {
	for _, e := range view.Servers {
		if e.ServerID != id {
			continue
		}
		switch {
		case e.Detached:
			return e, "gallery.profile_inactive"
		case view.Exec == "" || e.Gallery == "unsupported":
			return e, "gallery.reader_unsupported"
		case e.Gallery != "supported" || e.ClientID == "":
			return e, "gallery.reader_unavailable"
		case !slices.Contains(e.Reader, galleryReader):
			return e, "gallery.reader_unsupported"
		default:
			return e, ""
		}
	}
	return contract.GalleryServer{}, "gallery.server_unknown"
}

func galleryProfile(root string, e contract.GalleryServer) (clientprofile.Profile, error) {
	dir, err := clientprofile.ServerDir(root, e.ServerID)
	if err != nil {
		return clientprofile.Profile{}, err
	}
	p, err := clientprofile.Load(filepath.Join(dir, "client-profile.json"))
	if err != nil || p.ServerID != e.ServerID || p.ClientID != e.ClientID {
		return clientprofile.Profile{}, errors.New("activation changed")
	}
	return p, nil
}
