package v1

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestHeadScopeInventoryAndUnknown(t *testing.T) {
	a, b := "00000000-0000-4000-8000-000000000001", "00000000-0000-4000-8000-000000000002"
	q := HeadRequest{HeadSchema, strings.Repeat("c", 64), []string{a, b}}
	zero, negative := int64(0), int64(-1)
	for _, tc := range []struct {
		name string
		rows []HeadEntry
		ok   bool
	}{
		{"zero and unknown", []HeadEntry{{a, b, &zero}, {ID: b}}, true},
		{"negative", []HeadEntry{{a, b, &negative}, {ID: b}}, false},
		{"out of order", []HeadEntry{{ID: b}, {ID: a}}, false},
		{"missing", []HeadEntry{{ID: a}}, false},
		{"revision without uuid", []HeadEntry{{ID: a, Revision: &zero}, {ID: b}}, false},
		{"uuid without revision", []HeadEntry{{ID: a, UUID: b}, {ID: b}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, _ := json.Marshal(HeadResponse{HeadSchema, q.Scope, "lab", a, b, tc.rows})
			_, err := ParseHeadResponse(raw, q, "lab", a, b)
			if (err == nil) != tc.ok {
				t.Fatal(err)
			}
		})
	}
	for _, ids := range [][]string{nil, {a, a}, {b, a}, {"../x"}, {strings.ToUpper("aaaaaaaa-0000-4000-8000-000000000001")}, make([]string, HeadBatchSize+1)} {
		bad := q
		bad.IDs = ids
		if bad.Validate() == nil {
			t.Fatal("bad inventory", ids)
		}
	}
	raw, _ := json.Marshal(q)
	if _, err := ParseHeadRequest(append(raw, []byte("{}")...)); err == nil {
		t.Fatal("extra frame")
	}
}
