package meshapi_test

import (
	"errors"
	"net/http"
	"testing"

	"projectmesh.io/mesh-cli/internal/meshapi"
)

// RefusedField decodes which field a 400 names Mesh's strict decoding
// refused the request body for, the shape both the renewal's
// messages_seen refusal and the usage report's provider refusal take
// live (internal/meshapi/meshapitest/fake.go). A non-400 or a 400
// whose message names none answers ok=false.
func TestRefusedField(t *testing.T) {
	cases := []struct {
		name   string
		err    error
		field  string
		wantOK bool
	}{
		{
			name:   "the live messages_seen refusal",
			err:    &meshapi.Error{Status: http.StatusBadRequest, Code: "bad_request", Message: `the body does not parse: json: unknown field "messages_seen"`},
			field:  "messages_seen",
			wantOK: true,
		},
		{
			name:   "the live provider refusal",
			err:    &meshapi.Error{Status: http.StatusBadRequest, Code: "bad_request", Message: `the body does not parse: json: unknown field "provider"`},
			field:  "provider",
			wantOK: true,
		},
		{
			name:   "a 400 naming no field",
			err:    &meshapi.Error{Status: http.StatusBadRequest, Code: "bad_request", Message: "the body does not parse"},
			wantOK: false,
		},
		{
			name:   "a non-400 Error",
			err:    &meshapi.Error{Status: http.StatusConflict, Code: "stale_generation", Message: `unknown field "provider"`},
			wantOK: false,
		},
		{
			name:   "not a *meshapi.Error at all",
			err:    errors.New(`unknown field "provider"`),
			wantOK: false,
		},
		{
			name:   "no error",
			err:    nil,
			wantOK: false,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			field, ok := meshapi.RefusedField(c.err)
			if ok != c.wantOK {
				t.Fatalf("RefusedField(%v) ok = %v, want %v", c.err, ok, c.wantOK)
			}
			if ok && field != c.field {
				t.Fatalf("RefusedField(%v) field = %q, want %q", c.err, field, c.field)
			}
		})
	}
}
