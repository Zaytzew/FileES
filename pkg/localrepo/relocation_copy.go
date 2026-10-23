package localrepo

import (
	"errors"
	"github.com/google/uuid"
	"path/filepath"
)

func (s *Store) BeginRelocationCopy(id string) (Record, error) {
	return s.update(id, func(r *Record) error {
		if r.State != StateRelocating || !r.RelocationMoveExisting || r.ConversionID != "" {
			return errors.New("relocating working copy required")
		}
		if r.RelocationCopyJournal == "" {
			r.RelocationCopyJournal = filepath.Join(filepath.Dir(s.path), "moves", uuid.NewString()+".json")
		}
		return nil
	})
}
func (s *Store) CompleteRelocationCopyCleanup(id, journal string) (Record, error) {
	return s.update(id, func(r *Record) error {
		if r.State != StateAttached || journal == "" || r.RelocationCopyJournal != journal {
			return errors.New("relocation cleanup identity changed")
		}
		r.RelocationCopyJournal = ""
		r.LastError = ""
		r.LastErrorKey = ""
		return nil
	})
}

func (s *Store) RecordRelocationCopyError(id string, cause error) error {
	_, err := s.update(id, func(r *Record) error {
		if r.RelocationCopyJournal == "" || cause == nil {
			return errors.New("cross-volume transfer and cause required")
		}
		r.LastError = cause.Error()
		r.LastErrorKey = "repo.locate_failed"
		return nil
	})
	return err
}
