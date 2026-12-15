package meshapi_test

import (
	"encoding/json"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"projectmesh.io/mesh-cli/internal/meshapi"
	"projectmesh.io/mesh-cli/internal/meshapi/meshapitest"
)

// timeType lets typePaths treat time.Time as a leaf: its own fields are
// not JSON fields of anything.
var timeType = reflect.TypeOf(time.Time{})

// typePaths collects t's own JSON field paths, the way encoding/json
// would place them on the wire: a struct's exported, non-"-" fields,
// dotted beneath their parent's name; a field embedded with no name of
// its own promotes its fields to the same level, as encoding/json does
// (Counts inside UsageRequest); a slice or array adds no path segment
// of its own, its elements sharing the field's (so "tools" and
// "tools.name" are both produced for []Tool); a map's own keys are the
// wire's, not the type's, so nothing beneath it is produced (WaivedBy).
// seen guards a type that contains itself.
func typePaths(t reflect.Type, prefix string, out map[string]bool, seen map[reflect.Type]bool) {
	switch t.Kind() {
	case reflect.Ptr:
		typePaths(t.Elem(), prefix, out, seen)
	case reflect.Slice, reflect.Array:
		if t.Elem().Kind() == reflect.Uint8 {
			return // opaque bytes: json.RawMessage and the like
		}
		typePaths(t.Elem(), prefix, out, seen)
	case reflect.Map:
		return // dynamic keys, not the type's own fields
	case reflect.Struct:
		if t == timeType || seen[t] {
			return
		}
		seen[t] = true
		defer delete(seen, t)
		for i := 0; i < t.NumField(); i++ {
			f := t.Field(i)
			if f.PkgPath != "" {
				continue // unexported
			}
			name, promote, skip := fieldJSONName(f)
			if skip {
				continue
			}
			if promote {
				typePaths(f.Type, prefix, out, seen)
				continue
			}
			path := name
			if prefix != "" {
				path = prefix + "." + name
			}
			out[path] = true
			typePaths(f.Type, path, out, seen)
		}
	}
}

// fieldJSONName is f's wire name under its json tag: skip when the tag
// is "-", promote when f is anonymous and names itself nothing, the
// same rules encoding/json follows.
func fieldJSONName(f reflect.StructField) (name string, promote, skip bool) {
	tag, ok := f.Tag.Lookup("json")
	if !ok {
		if f.Anonymous {
			return "", true, false
		}
		return f.Name, false, false
	}
	if tag == "-" {
		return "", false, true
	}
	first, _, _ := strings.Cut(tag, ",")
	if first == "" {
		if f.Anonymous {
			return "", true, false
		}
		return f.Name, false, false
	}
	return first, false, false
}

// jsonPaths collects raw's own key paths, the same way typePaths does
// for a Go type: an object's keys, dotted beneath their parent, an
// array's elements sharing its own path.
func jsonPaths(raw json.RawMessage, prefix string, out map[string]bool) {
	if len(raw) == 0 {
		return
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return
	}
	walkJSON(v, prefix, out)
}

func walkJSON(v any, prefix string, out map[string]bool) {
	switch x := v.(type) {
	case map[string]any:
		for k, child := range x {
			path := k
			if prefix != "" {
				path = prefix + "." + k
			}
			out[path] = true
			walkJSON(child, path, out)
		}
	case []any:
		for _, child := range x {
			walkJSON(child, prefix, out)
		}
	}
}

// unknownPaths is produced's paths that allowed does not have: the
// strict-decode check's own failure, named.
func unknownPaths(produced, allowed map[string]bool) []string {
	var extra []string
	for p := range produced {
		if !allowed[p] {
			extra = append(extra, p)
		}
	}
	sort.Strings(extra)
	return extra
}

// strictGroup is one Go type the client sends or reads, and the
// fixtures — api main's own contracts/v1, as testdata holds them —
// whose request or response is that type's ground truth: the union of
// their keys is every field api's side is known to use there. Each
// group is one TestClientSpeaksTheContract already decodes or sends in
// full, so its fixtures exercise the type's whole shape, not a corner
// of it; types.go's own sparser fields (RegisterRequest.GPU,
// HeartbeatRequest.Host, a kind's Brief, which no fixture fills to the
// same depth) are left out of both tables below rather than claimed as
// checked when they are not. A whole type with no fixture at all is the
// same exemption, just total rather than partial: CheckpointRequest
// (POST /v1/leases/{id}/checkpoints, Client.Checkpoint) is absent from
// requestGroups because testdata carries no "checkpoints" fixture yet —
// api has not published one — so there is nothing here to check it
// against; it belongs in requestGroups the day that fixture lands.
type strictGroup struct {
	typ      reflect.Type
	fixtures []string
}

var requestGroups = []strictGroup{
	{reflect.TypeOf(meshapi.RegisterRequest{}), []string{"nodes-register"}},
	{reflect.TypeOf(meshapi.HeartbeatRequest{}), []string{"nodes-heartbeat", "nodes-heartbeat-accounts"}},
	{reflect.TypeOf(meshapi.TakeRequest{}), []string{
		"take-lease", "take-pushed", "take-stop-rules", "take-carried", "take-registry",
		"take-slots", "take-waiting", "take-preconditions",
	}},
	{reflect.TypeOf(meshapi.ConnectRequest{}), []string{"nodes-connect"}},
	{reflect.TypeOf(meshapi.DrainRequest{}), []string{"nodes-drain"}},
	{reflect.TypeOf(meshapi.RenewRequest{}), []string{"lease-renew-turns", "lease-renew-turn-kinds"}},
	{reflect.TypeOf(meshapi.SessionRequest{}), []string{"lease-session", "ask-session"}},
	{reflect.TypeOf(meshapi.AskFinishRequest{}), []string{"ask-finish"}},
	{reflect.TypeOf(meshapi.EvidenceRequest{}), []string{"lease-evidence"}},
	{reflect.TypeOf(meshapi.AccessRequest{}), []string{"lease-access"}},
	{reflect.TypeOf(meshapi.UsageRequest{}), []string{"lease-usage", "lease-usage-counts"}},
	{reflect.TypeOf(meshapi.FailRequest{}), []string{
		"lease-fail-stopped-by-rule", "lease-fail-credential-exposed", "lease-fail", "lease-fail-no-finish",
	}},
	{reflect.TypeOf(meshapi.FinishRequest{}), []string{"lease-finish", "lease-finish-evidence", "lease-finish-waived"}},
	{reflect.TypeOf(meshapi.SecurityRequest{}), []string{"lease-security", "lease-security-off", "lease-security-refused"}},
	{reflect.TypeOf(meshapi.HandBackRequest{}), []string{
		"lease-hand-back-parked", "lease-hand-back-exit-code", "lease-hand-back-credential-timeout",
		"lease-hand-back-account-refused", "lease-hand-back-tool-unavailable", "lease-hand-back",
	}},
	{reflect.TypeOf(meshapi.ProgressRequest{}), []string{"lease-progress"}},
	{reflect.TypeOf(meshapi.NoLongerNeededRequest{}), []string{"lease-no-longer-needed"}},
}

var responseGroups = []strictGroup{
	{reflect.TypeOf(meshapi.Node{}), []string{"nodes-register"}},
	{reflect.TypeOf(meshapi.Connection{}), []string{"nodes-connect"}},
	{reflect.TypeOf(meshapi.HeartbeatResponse{}), []string{"nodes-heartbeat", "nodes-heartbeat-accounts"}},
	{reflect.TypeOf(meshapi.Drained{}), []string{"nodes-drain"}},
	{reflect.TypeOf(meshapi.RenewResponse{}), []string{"lease-renew", "lease-renew-turns", "lease-renew-turn-kinds"}},
	{reflect.TypeOf(meshapi.SessionCredential{}), []string{"lease-session", "ask-session"}},
	{reflect.TypeOf(meshapi.AskFinished{}), []string{"ask-finish"}},
	{reflect.TypeOf(meshapi.EvidenceResponse{}), []string{"lease-evidence"}},
	{reflect.TypeOf(meshapi.SecurityAccepted{}), []string{"lease-security", "lease-security-off"}},
	{reflect.TypeOf(meshapi.Progressed{}), []string{"lease-progress"}},
	{reflect.TypeOf(meshapi.JobState{}), []string{
		"lease-finish", "lease-finish-evidence", "lease-finish-waived",
		"lease-fail-stopped-by-rule", "lease-fail-credential-exposed", "lease-fail", "lease-fail-no-finish",
		"lease-hand-back-parked", "lease-hand-back-exit-code", "lease-hand-back-credential-timeout",
		"lease-hand-back-account-refused", "lease-hand-back-tool-unavailable", "lease-hand-back",
		"lease-no-longer-needed",
	}},
}

// sparse names, per type, the fields it can produce that no fixture
// currently exercises — each because mesh-cli's own shape runs ahead of
// the example api last published, not because the check is wrong: a
// documented, narrow exception, the same idiom sources_test.go's own map
// uses for a whole fixture rather than one field of it. A path here is
// exempt whether it is the field itself or sits beneath it (so
// "messages" also clears "messages.seq", "messages.text", …). Growing
// this list is the right call only when a field truly is unused by
// every current example; it is never the fix for a field a change
// actually put on the wire that api does not expect.
var sparse = map[string][]string{
	// mailbox.go's own backstop for a message the event stream missed: no
	// fixture's renewal has carried turns_seen alongside a queued message
	// yet, and a Mesh that refuses messages_seen is renewed again without
	// it, so mesh-cli already runs ahead of what every fixture shows.
	"RenewRequest":  {"messages_seen"},
	"RenewResponse": {"messages", "messages_through"},
	// no host-probe fixture exists: HostProbe's own reading is nil until
	// read once, and no take fixture's node has read it. Slots is
	// Capacity's own field, shared with capacity_total, which does carry
	// it; unavailable's never does, since a node's unavailable room is
	// never slots. usage is empty until the node has ended a measured
	// lease of some kind, which no fixture's node has done.
	"HeartbeatRequest": {"host", "unavailable.slots", "usage"},
	// no register fixture's node found a GPU, and its one tools entry is
	// an empty array, so neither tools.name nor tools.version appears.
	"RegisterRequest": {"gpu", "tools.name", "tools.version"},
	// harness routes (node.yaml's v1.harness_routes) and the dispatcher's
	// own reserve are both left out when a node sets neither, which is
	// every take fixture here.
	"TakeRequest": {"reserved", "reserved_kinds", "routes"},
	// the one evidence fixture is a node-signed fallback (Fulcio
	// unavailable); no fixture shows the sigstore-signed path, whose
	// Rekor entry this field carries.
	"EvidenceRequest": {"records.rekor_entry"},
	// the one access fixture's records are all kind "git"; method and
	// path belong to an "api"-kind record, which no fixture shows.
	"AccessRequest": {"records.method", "records.path"},
	// no fail fixture is a hand-back's own killed step, which alone
	// carries a nonzero exit code (mesh-specs gap 14).
	"FailRequest": {"exit_code"},
	// the finish fixtures predate goal
	// a-mesh-job-reports-its-harness-model-and-route-at-finish: no
	// finish fixture yet carries the lease's own provenance it added.
	"FinishRequest": {"generation", "harness", "harness_version", "image_digest", "mesh_cli_version", "model", "route", "tools"},
}

func exempt(path string, anchors []string) bool {
	for _, a := range anchors {
		if path == a || strings.HasPrefix(path, a+".") {
			return true
		}
	}
	return false
}

func checkStrict(t *testing.T, fx map[string]meshapitest.Fixture, g strictGroup, body func(meshapitest.Fixture) json.RawMessage) {
	t.Helper()
	allowed := map[string]bool{}
	for _, name := range g.fixtures {
		f, ok := fx[name]
		if !ok {
			t.Fatalf("no fixture %s", name)
		}
		jsonPaths(body(f), "", allowed)
	}
	produced := map[string]bool{}
	typePaths(g.typ, "", produced, map[reflect.Type]bool{})
	anchors := sparse[g.typ.Name()]
	var extra []string
	for _, p := range unknownPaths(produced, allowed) {
		if !exempt(p, anchors) {
			extra = append(extra, p)
		}
	}
	if len(extra) > 0 {
		t.Errorf("%s has a field api's fixtures %v do not use: %s", g.typ, g.fixtures, strings.Join(extra, ", "))
	}
}

// TestClientTypesDecodeStrictly is mesh-cli's own contract test against
// api's live strict decode: api's server decodes an incoming request
// strictly, refusing a field mesh-cli's wire shape has that api's own
// type does not. We have no live api to decode against here, so this
// runs the same check offline, against api main as published: the
// fixtures testdata holds are byte-for-byte copies of
// projectmesh-io/api's contracts/v1 (meshapitest's own sources_test.go
// enforces it), so the union of a fixture group's keys is every field
// api's main is known to accept there, and a field mesh-cli's Go type
// would put on the wire that no fixture of its group uses fails,
// naming it. Checked both ways — a request's shape against what api's
// fixtures show it sent, a response's against what api's fixtures show
// it answered — so an added field is caught whichever side adds it.
func TestClientTypesDecodeStrictly(t *testing.T) {
	fx := meshapitest.Load(t)
	t.Run("request", func(t *testing.T) {
		for _, g := range requestGroups {
			t.Run(g.typ.Name(), func(t *testing.T) {
				checkStrict(t, fx, g, func(f meshapitest.Fixture) json.RawMessage { return f.Request })
			})
		}
	})
	t.Run("response", func(t *testing.T) {
		for _, g := range responseGroups {
			t.Run(g.typ.Name(), func(t *testing.T) {
				checkStrict(t, fx, g, func(f meshapitest.Fixture) json.RawMessage { return f.Response })
			})
		}
	})
}

// TestClientTypesDecodeStrictlyNamesAnAddedField proves the check
// above bites: a field added to mesh-cli's own request type that api's
// exported types lack — added here alone, never in the type itself —
// fails, naming it.
func TestClientTypesDecodeStrictlyNamesAnAddedField(t *testing.T) {
	fx := meshapitest.Load(t)
	allowed := map[string]bool{}
	jsonPaths(fx["lease-progress"].Request, "", allowed)

	type requestWithAnExtraField struct {
		meshapi.ProgressRequest
		AddedByMeshCLI string `json:"added_by_mesh_cli"`
	}
	produced := map[string]bool{}
	typePaths(reflect.TypeOf(requestWithAnExtraField{}), "", produced, map[reflect.Type]bool{})

	extra := unknownPaths(produced, allowed)
	if len(extra) != 1 || extra[0] != "added_by_mesh_cli" {
		t.Fatalf("expected the check to name added_by_mesh_cli alone, got %v", extra)
	}
}
