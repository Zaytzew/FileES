package localrepo

import "errors"

// BindRelocationPublication is a CAS AFTER runtime drain, never IPC input.
func (s *Store) BindRelocationPublication(expected Record, proof string) (Record, error) {
	return s.update(expected.OperationID, func(r *Record) error {
		if *r != expected || r.State != StateRelocating || !r.RelocationPreserveRecovery || !r.RelocationMoveExisting || r.Anchor || r.Sparse || r.Purpose != "" || r.RemoteDeletionObserved || r.ConversionID != "" || proof == "" {
			return errors.New("publication relocation snapshot lacks exact stopped intent")
		}
		if r.PublicationRelocationProof != "" && (r.PublicationRelocationSource != r.LocalPath || r.PublicationRelocationProof != proof) {
			return errors.New("publication relocation snapshot changed")
		}
		r.PublicationRelocationSource, r.PublicationRelocationProof = r.LocalPath, proof
		return nil
	})
}

func (s *Store) CompletePublicationRelocation(expected Record) (Record, error) {
	return s.update(expected.OperationID, func(r *Record) error {
		if *r != expected || r.State != StateAttached || r.PublicationRelocationProof == "" || r.RemoteDeletionObserved {
			return errors.New("publication relocation activation changed")
		}
		r.PublicationRelocationSource, r.PublicationRelocationProof = "", ""
		return nil
	})
}
