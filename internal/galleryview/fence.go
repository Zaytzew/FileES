package galleryview

import (
	"encoding/json"
	"errors"
	"sort"
)

// Change is pending with Revision zero, or committed to a positive canonical
// SVN revision. Epoch is deliberately not part of the fence decision.
type Change struct {
	ID       string `json:"change_id"`
	State    string `json:"state"`
	Revision int64  `json:"source_rev,omitempty"`
}

// Fence returns the wire document and whether it still blocks this revision.
// No changes means no fence file (not an empty or null JSON document).
// Invalid input never returns permission to serve.
func Fence(realm string, revision int64, changes []Change) (document []byte, blocked bool, err error) {
	if !id(realm) || revision < 1 {
		return nil, true, errors.New("invalid gallery fence identity")
	}
	if len(changes) == 0 {
		return nil, false, nil
	}
	ordered := append([]Change(nil), changes...)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].ID < ordered[j].ID })
	for i, c := range ordered {
		if !id(c.ID) || (i > 0 && ordered[i-1].ID == c.ID) {
			return nil, true, errors.New("invalid or duplicate gallery change")
		}
		switch c.State {
		case "pending":
			if c.Revision != 0 {
				return nil, true, errors.New("pending change has revision")
			}
			blocked = true
		case "committed":
			if c.Revision < 1 {
				return nil, true, errors.New("missing change revision")
			}
			blocked = blocked || revision < c.Revision
		default:
			return nil, true, errors.New("unknown gallery fence state")
		}
	}
	document, err = json.MarshalIndent(struct {
		Schema  string   `json:"schema"`
		Realm   string   `json:"realm_id"`
		Changes []Change `json:"changes"`
	}{"filees.gallery-fence/v1", realm, ordered}, "", "  ")
	return document, blocked, err
}
