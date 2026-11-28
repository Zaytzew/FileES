package ipcserver

import (
	"context"
	"path/filepath"
	"slices"
	"sort"

	contract "filees/pkg/contract/v1"
)

type galleryWatch struct {
	ctx                      context.Context
	clientID, realmID, state string
	reader, index            []string
}

// BeginGalleryWatch invalidates earlier observations, including late
// completions from a replaced credential. The snapshot never performs I/O.
func (s *Server) BeginGalleryWatch(ctx context.Context, serverID string) func(clientID, realmID, state string, reader, index []string) {
	w := &galleryWatch{ctx: ctx}
	s.mu.Lock()
	if s.galleryWatches == nil {
		s.galleryWatches = make(map[string]*galleryWatch)
	}
	s.galleryWatches[serverID] = w
	s.mu.Unlock()
	return func(clientID, realmID, state string, reader, index []string) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.galleryWatches[serverID] != w || ctx.Err() != nil {
			return
		}
		w.clientID, w.realmID, w.state = clientID, realmID, state
		w.reader, w.index = slices.Clone(reader), slices.Clone(index)
	}
}

// SetGalleryExecutable is configured locally before serving requests.
func (s *Server) SetGalleryExecutable(path string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.galleryExecPath = ""
	if filepath.IsAbs(path) {
		s.galleryExecPath = path
	}
}

func (s *Server) galleryContext() contract.GalleryContextResult {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := contract.GalleryContextResult{Exec: s.galleryExecPath, Servers: []contract.GalleryServer{}}
	for id, a := range s.activations {
		entry := contract.GalleryServer{ServerID: id, DisplayName: a.DisplayName, Gallery: "unavailable", Reader: []string{}, Index: []string{}}
		w := s.galleryWatches[id]
		entry.Detached = a.Detached
		if w != nil && w.ctx.Err() == nil && w.realmID != "" && a.RealmID == w.realmID && (a.ClientID == "" || a.ClientID == w.clientID) &&
			!a.Detached && a.ViewSyncedAt != "" && a.ViewSyncError == "" && a.ViewSyncFailures == 0 && a.ServerViewGeneration <= a.ViewGeneration {
			switch w.state {
			case "supported":
				if s.galleryExecPath != "" && a.ClientID == w.clientID {
					entry.ClientID = w.clientID
				}
				entry.Gallery = w.state
				entry.Reader = append(entry.Reader, w.reader...)
				entry.Index = append(entry.Index, w.index...)
			case "unsupported":
				entry.Gallery = w.state
			}
		}
		out.Servers = append(out.Servers, entry)
	}
	sort.Slice(out.Servers, func(i, j int) bool { return out.Servers[i].ServerID < out.Servers[j].ServerID })
	return out
}
