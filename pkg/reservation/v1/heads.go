package v1

import "errors"

// Head batches are transient observations, not reservation versions or write receipts.
const HeadSchema = "filees.repository-heads/v1"
const HeadBatchSize = 64
const HeadRequestBytes = 4096
const HeadResponseBytes = 16 << 10

type HeadRequest struct {
	Schema string   `json:"schema"`
	Scope  string   `json:"scope"`
	IDs    []string `json:"ids"`
}
type HeadEntry struct {
	ID       string `json:"id"`
	UUID     string `json:"uuid,omitempty"`
	Revision *int64 `json:"revision,omitempty"` // nil is unavailable; zero is an observed empty repository
}
type HeadResponse struct {
	Schema  string      `json:"schema"`
	Scope   string      `json:"scope"`
	Server  string      `json:"server"`
	Client  string      `json:"client"`
	Realm   string      `json:"realm"`
	Entries []HeadEntry `json:"entries"`
}

func (r HeadRequest) Validate() error {
	if r.Schema != HeadSchema || !batchHash(r.Scope) || len(r.IDs) == 0 || len(r.IDs) > HeadBatchSize {
		return errors.New("invalid HEAD batch")
	}
	for i, id := range r.IDs {
		if !batchID(id) || (i > 0 && r.IDs[i-1] >= id) {
			return errors.New("invalid HEAD batch IDs")
		}
	}
	return nil
}
func ParseHeadRequest(raw []byte) (r HeadRequest, err error) {
	if len(raw) > HeadRequestBytes {
		return r, errors.New("oversize HEAD request")
	}
	if err = decodeExactlyOne(raw, &r); err != nil {
		return
	}
	return r, r.Validate()
}
func ParseHeadResponse(raw []byte, req HeadRequest, server, client, realm string) (r HeadResponse, err error) {
	if err = req.Validate(); err != nil {
		return
	}
	if len(raw) > HeadResponseBytes {
		return r, errors.New("oversize HEAD response")
	}
	if err = decodeExactlyOne(raw, &r); err != nil {
		return
	}
	if r.Schema != HeadSchema || r.Scope != req.Scope || server == "" || !batchID(client) || !batchID(realm) || r.Server != server || r.Client != client || r.Realm != realm || len(r.Entries) != len(req.IDs) {
		return HeadResponse{}, errors.New("HEAD response scope or inventory changed")
	}
	for i, e := range r.Entries {
		if e.ID != req.IDs[i] || (e.Revision == nil && e.UUID != "") || (e.Revision != nil && (!batchID(e.UUID) || *e.Revision < 0)) {
			return HeadResponse{}, errors.New("invalid HEAD observation")
		}
	}
	return r, nil
}
