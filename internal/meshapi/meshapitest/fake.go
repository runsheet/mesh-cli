package meshapitest

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"projectmesh.io/mesh-cli/internal/meshapi"
)

// Fake is a stateful Mesh node API for nodev1's tests: register,
// heartbeat, take, and the lease routes, each answering in its fixture's
// shape — a take's brief is the take-lease fixture's, changed by the
// test's Offer — and recording every call.
type Fake struct {
	// TakeWait is how long a take with nothing offered waits before its
	// 204; 50 ms when zero.
	TakeWait time.Duration
	// LeaseTTL is a lease's life from its take or renew; 90 s when zero.
	LeaseTTL time.Duration
	// Session answers POST /v1/leases/{id}/session; the lease-session
	// fixture's answer when nil.
	Session func(leaseID, jkt string) (*meshapi.SessionCredential, int)
	// Security, set, answers a lease's security reports with a status
	// (202, 422, 503…); 202 when nil.
	Security func(leaseID string, reports []meshapi.SecurityReport) int
	// Refuse, set, answers a connection with a refusal (status, code,
	// message) when its status is not 0: Mesh's 404 not_found for a
	// product that has not published, say.
	Refuse func(req meshapi.ConnectRequest) (int, string, string)
	// RefuseFail, set, refuses a lease's fail with its status when not
	// 0, the lease still live: a Mesh older than a cause answers 422.
	RefuseFail func(req meshapi.FailRequest) int
	// RefuseHandBack, set, refuses a lease's hand-back with its status
	// when not 0, the lease still live: a Mesh older than a cause
	// (account_refused) answers 422.
	RefuseHandBack func(req meshapi.HandBackRequest) int
	// RefuseFinish, set, refuses a lease's finish with its status when
	// not 0, the lease still live: a finish naming a generation Mesh no
	// longer holds the lease at answers 409 meshapi.StaleGeneration.
	RefuseFinish func(req meshapi.FinishRequest) int
	// RefuseMessagesSeen, set, refuses a renewal that names
	// messages_seen 400, as a Mesh that does not take the field yet does.
	RefuseMessagesSeen bool
	// RefuseProvider, set, refuses a usage report that names provider
	// 400, as a Mesh that does not take the field yet does.
	RefuseProvider bool
	// refuseFinishField is SetRefuseFinishField's current value, under
	// mu (unlike RefuseFinish/RefuseMessagesSeen/RefuseProvider above,
	// each set once before a run starts and read with no lock): a test
	// fixes the fake by clearing it while the node's own retry loop is
	// still calling finish concurrently.
	refuseFinishField string
	// AskSession answers POST /v1/leases/{id}/asks/{ask}/session for a
	// dispatcher's sub-agent; the ask-session fixture's answer when nil.
	AskSession func(leaseID, askID, jkt string) (*meshapi.SessionCredential, int)

	fx      map[string]Fixture
	mu      sync.Mutex
	mux     *http.ServeMux
	nodeID  string
	seq     int
	offers  []meshapi.Brief
	leases  map[string]*fakeLease
	calls   []Call
	cancel  []string
	drain   bool
	offered chan struct{}
	streams map[chan meshapi.NodeEvent]chan struct{}
	// turns are each thread job's turns (Turn), and seen the newest
	// turns_seen a renewal of the job's lease said.
	turns map[string][]meshapi.Turn
	seen  map[string]int64
	// messages are each job's queued messages (Message), msgsSeen the
	// newest messages_seen a renewal of the job's lease said, and
	// delivered the time each seq was first acked this way
	// (MessageDeliveredAt).
	messages  map[string][]meshapi.MessageEvent
	msgsSeen  map[string]int64
	delivered map[string]map[int64]time.Time
	// asksEnded are the asks a dispatcher's lease finished, by ask id
	// (AskEnded); a renewal never answers one again, as Mesh acks its
	// turn at the finish
	asksEnded map[string]AskEnd
}

// AskEnd is how a dispatcher's lease finished an ask.
type AskEnd struct {
	LeaseID string
	meshapi.AskFinishRequest
}

type fakeLease struct {
	brief   meshapi.Brief
	expires time.Time
	ended   string
}

// Call is one request the fake answered.
type Call struct {
	Route   string // register, connect, drain, heartbeat, take, renew, session, evidence, access, usage, progress, security, finish, fail, hand-back, no-longer-needed, blob, checkpoints
	LeaseID string
	Auth    string
	Body    json.RawMessage
}

// NewFake is a fake over the contract's fixtures.
func NewFake(t testing.TB) *Fake {
	f := &Fake{fx: Load(t), leases: map[string]*fakeLease{}, offered: make(chan struct{}, 1), streams: map[chan meshapi.NodeEvent]chan struct{}{},
		turns: map[string][]meshapi.Turn{}, seen: map[string]int64{}, asksEnded: map[string]AskEnd{},
		messages: map[string][]meshapi.MessageEvent{}, msgsSeen: map[string]int64{}, delivered: map[string]map[int64]time.Time{}}
	f.mux = http.NewServeMux()
	f.mux.HandleFunc("POST /v1/nodes", f.register)
	f.mux.HandleFunc("POST /v1/nodes/{id}/heartbeat", f.heartbeat)
	f.mux.HandleFunc("POST /v1/nodes/{id}/connections", f.connect)
	f.mux.HandleFunc("POST /v1/nodes/{id}/drain", f.drainNode)
	f.mux.HandleFunc("GET /v1/nodes/{id}/events", f.events)
	f.mux.HandleFunc("POST /v1/take", f.take)
	f.mux.HandleFunc("POST /v1/leases/{id}/{route}", f.lease)
	f.mux.HandleFunc("POST /v1/leases/{id}/asks/{ask}/{verb}", f.ask)
	f.mux.HandleFunc("PUT /v1/blobs/{digest}", func(w http.ResponseWriter, r *http.Request) {
		body := f.record(r, "blob", "")
		sum := sha256.Sum256(body)
		if d := r.PathValue("digest"); d != "sha256:"+hex.EncodeToString(sum[:]) {
			writeErr(w, http.StatusUnprocessableEntity, "refused", "the bytes are not "+d)
			return
		}
		writeJSON(w, http.StatusCreated, meshapi.BlobPut{Digest: r.PathValue("digest"), Size: int64(len(body))})
	})
	return f
}

func (f *Fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
		writeErr(w, http.StatusUnauthorized, "unauthorized", "no bearer")
		return
	}
	f.mux.ServeHTTP(w, r)
}

// Offer queues a job whose brief is the take-lease fixture's, changed by
// mut; it answers the job's id.
func (f *Fake) Offer(mut func(*meshapi.Brief)) string {
	var tk meshapi.Take
	if err := json.Unmarshal(f.fx["take-lease"].Response, &tk); err != nil || tk.Brief == nil {
		panic("meshapitest: the take-lease fixture has no brief")
	}
	b := *tk.Brief
	f.mu.Lock()
	f.seq++
	b.JobID = fmt.Sprintf("job_%d", f.seq)
	f.mu.Unlock()
	if mut != nil {
		mut(&b)
	}
	f.mu.Lock()
	f.offers = append(f.offers, b)
	f.mu.Unlock()
	select {
	case f.offered <- struct{}{}:
	default:
	}
	return b.JobID
}

// CancelLease has the next heartbeat ask the node to cancel id. As Mesh
// does, the lease stays live until the node hands it back.
func (f *Fake) CancelLease(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cancel = append(f.cancel, id)
}

// StreamCancel sends a cancel for the lease over every connected event
// stream and answers how many streams took it.
func (f *Fake) StreamCancel(leaseID, cause, reason string) int {
	f.mu.Lock()
	jobID := ""
	if l := f.leases[leaseID]; l != nil {
		jobID = l.brief.JobID
	}
	f.mu.Unlock()
	data, _ := json.Marshal(meshapi.CancelEvent{LeaseID: leaseID, JobID: jobID, Cause: cause, Reason: reason})
	return f.Stream(meshapi.NodeEvent{Event: meshapi.EventCancel, Data: data})
}

// Stream sends e over every connected event stream and answers how many
// took it.
func (f *Fake) Stream(e meshapi.NodeEvent) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for c := range f.streams {
		select {
		case c <- e:
			n++
		default:
		}
	}
	return n
}

// DropStreams closes every connected event stream, as a dropped
// connection would; the node connects again.
func (f *Fake) DropStreams() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for c, drop := range f.streams {
		close(drop)
		delete(f.streams, c)
	}
}

// Streams is how many event streams are connected.
func (f *Fake) Streams() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.streams)
}

// events serves GET /v1/nodes/{id}/events: server-sent events, as Stream
// sends them, until the client goes.
func (f *Fake) events(w http.ResponseWriter, r *http.Request) {
	f.record(r, "events", "")
	f.mu.Lock()
	known := r.PathValue("id") == f.nodeID
	c := make(chan meshapi.NodeEvent, 16)
	drop := make(chan struct{})
	if known {
		f.streams[c] = drop
	}
	f.mu.Unlock()
	if !known {
		writeErr(w, http.StatusForbidden, "forbidden", "not this machine's node")
		return
	}
	defer func() {
		f.mu.Lock()
		delete(f.streams, c)
		f.mu.Unlock()
	}()
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	fl, _ := w.(http.Flusher)
	fmt.Fprint(w, ": open\n\n")
	if fl != nil {
		fl.Flush()
	}
	for {
		select {
		case <-r.Context().Done():
			return
		case <-drop:
			return
		case e := <-c:
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", e.Event, e.Data)
			if fl != nil {
				fl.Flush()
			}
		}
	}
}

// ExpireLease ends id as Mesh's timer would: its renew and every other
// lease route then answer 409 lease_not_live.
func (f *Fake) ExpireLease(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if l := f.leases[id]; l != nil && l.ended == "" {
		l.ended = "expired"
	}
}

// SetRefuseFinishField has a lease's finish refused 400 "unknown
// field", naming field, whenever its body still carries that key; ""
// lifts the refusal. Unlike RefuseFinish, RefuseMessagesSeen and
// RefuseProvider — each set once before a run starts and read with no
// lock — this is safe to call while the node's own retry keeps calling
// finish concurrently, to simulate Mesh's schema catching up mid-run.
func (f *Fake) SetRefuseFinishField(field string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refuseFinishField = field
}

func (f *Fake) refuseFinishFieldLocked() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.refuseFinishField
}

// Drain has the next heartbeat ask the node to drain.
func (f *Fake) Drain() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.drain = true
}

// Draining says whether the node is drained, by Drain or its own POST
// /v1/nodes/{id}/drain.
func (f *Fake) Draining() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.drain
}

// drainNode is POST /v1/nodes/{id}/drain: as Mesh, drain true has every
// heartbeat answer drain and false clears it.
func (f *Fake) drainNode(w http.ResponseWriter, r *http.Request) {
	body := f.record(r, "drain", "")
	var req meshapi.DrainRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	f.mu.Lock()
	known := r.PathValue("id") == f.nodeID
	if known {
		f.drain = req.Drain
	}
	f.mu.Unlock()
	if known && req.Drain {
		// a take waiting on its long poll reads the drain now
		select {
		case f.offered <- struct{}{}:
		default:
		}
	}
	if !known {
		writeErr(w, http.StatusConflict, "node_not_registered", "the node has not registered")
		return
	}
	out := meshapi.Drained{NodeID: r.PathValue("id"), Draining: req.Drain}
	if req.Drain {
		out.DrainReason = req.Reason
	}
	writeJSON(w, http.StatusOK, out)
}

// Calls are the calls of route ("" for all), in order.
func (f *Fake) Calls(route string) []Call {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []Call
	for _, c := range f.calls {
		if route == "" || c.Route == route {
			out = append(out, c)
		}
	}
	return out
}

// Turn adds a turn to the job (a thread, or any job whose brief names a
// turn tool), as a product's POST
// /v1/jobs/{id}/turns would: renewals that say a turns_seen below it
// answer it (projectmesh-io/api ADR 001 amendment, threads:
// "Acknowledged turns"). It reaches no event stream; Stream does that.
func (f *Fake) Turn(jobID string, t meshapi.Turn) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.turns[jobID] = append(f.turns[jobID], t)
}

// TurnsSeen is the newest turns_seen a renewal of the job's lease said,
// -1 when none said one.
func (f *Fake) TurnsSeen(jobID string) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	if s, ok := f.seen[jobID]; ok {
		return s
	}
	return -1
}

// Message queues a message for the job's lease, as Mesh's own push
// would: a renewal that says a messages_seen below it answers it. It
// reaches no event stream; Stream does that.
func (f *Fake) Message(jobID string, m meshapi.MessageEvent) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.messages[jobID] = append(f.messages[jobID], m)
}

// MessagesSeen is the newest messages_seen a renewal of the job's lease
// said, -1 when none said one.
func (f *Fake) MessagesSeen(jobID string) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	if s, ok := f.msgsSeen[jobID]; ok {
		return s
	}
	return -1
}

// MessageDeliveredAt is when a renewal first acked the job's message
// seq, nil when none has.
func (f *Fake) MessageDeliveredAt(jobID string, seq int64) *time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	if t, ok := f.delivered[jobID][seq]; ok {
		return &t
	}
	return nil
}

// LeaseOf is the lease the job's last take made, "" when none.
func (f *Fake) LeaseOf(jobID string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	id := ""
	for lid, l := range f.leases {
		if l.brief.JobID == jobID && lid > id {
			id = lid
		}
	}
	return id
}

// Ended is how the lease ended: finish, fail, hand-back,
// no-longer-needed, expired, or ""
// while it is live.
func (f *Fake) Ended(leaseID string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if l := f.leases[leaseID]; l != nil {
		return l.ended
	}
	return ""
}

func (f *Fake) record(r *http.Request, route, lease string) json.RawMessage {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, Call{Route: route, LeaseID: lease, Auth: r.Header.Get("Authorization"), Body: body})
	return body
}

func (f *Fake) register(w http.ResponseWriter, r *http.Request) {
	body := f.record(r, "register", "")
	var req meshapi.RegisterRequest
	if json.Unmarshal(body, &req) != nil || req.Name == "" || req.SigningKey == "" {
		writeErr(w, http.StatusUnprocessableEntity, "invalid", "a node needs a name and a signing key")
		return
	}
	var n meshapi.Node
	json.Unmarshal(f.fx["nodes-register"].Response, &n)
	f.mu.Lock()
	f.nodeID = n.NodeID
	f.mu.Unlock()
	writeJSON(w, f.fx["nodes-register"].Status, n)
}

// connect accepts every offer as the nodes-connect fixture does, for
// the tenant and product asked.
func (f *Fake) connect(w http.ResponseWriter, r *http.Request) {
	body := f.record(r, "connect", "")
	var req meshapi.ConnectRequest
	if json.Unmarshal(body, &req) != nil || req.Tenant == "" || req.Product == "" {
		writeErr(w, http.StatusBadRequest, "bad_request", "tenant and product are required")
		return
	}
	f.mu.Lock()
	known := r.PathValue("id") == f.nodeID
	f.mu.Unlock()
	if !known {
		writeErr(w, http.StatusConflict, "node_not_registered", "the node has not registered")
		return
	}
	if f.Refuse != nil {
		if status, code, msg := f.Refuse(req); status != 0 {
			writeErr(w, status, code, msg)
			return
		}
	}
	var c meshapi.Connection
	json.Unmarshal(f.fx["nodes-connect"].Response, &c)
	c.NodeID, c.Tenant, c.Product = r.PathValue("id"), req.Tenant, req.Product
	writeJSON(w, f.fx["nodes-connect"].Status, c)
}

func (f *Fake) heartbeat(w http.ResponseWriter, r *http.Request) {
	f.record(r, "heartbeat", "")
	f.mu.Lock()
	known := r.PathValue("id") == f.nodeID
	resp := meshapi.HeartbeatResponse{Cancel: f.cancel, Drain: f.drain, RenewEveryS: 30}
	if resp.Cancel == nil {
		resp.Cancel = []string{}
	}
	f.cancel = nil
	f.mu.Unlock()
	if !known {
		writeErr(w, http.StatusNotFound, "no_such_node", "no such node")
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (f *Fake) take(w http.ResponseWriter, r *http.Request) {
	f.record(r, "take", "")
	wait := f.TakeWait
	if wait == 0 {
		wait = 50 * time.Millisecond
	}
	deadline := time.After(wait)
	for {
		f.mu.Lock()
		if f.drain {
			// as Mesh: a draining node is offered nothing, each pass
			f.mu.Unlock()
			WriteFixture(w, f.fx["take-waiting"])
			return
		}
		if len(f.offers) > 0 {
			b := f.offers[0]
			f.offers = f.offers[1:]
			f.seq++
			ttl := f.ttl()
			b.LeaseID = fmt.Sprintf("lse_%d", f.seq)
			b.LeaseExpiresAt = time.Now().Add(ttl).UTC().Truncate(time.Second)
			f.leases[b.LeaseID] = &fakeLease{brief: b, expires: b.LeaseExpiresAt}
			f.mu.Unlock()
			writeJSON(w, http.StatusOK, meshapi.Take{
				Lease: &meshapi.Lease{LeaseID: b.LeaseID, JobID: b.JobID, N: b.LeaseN, ExpiresAt: b.LeaseExpiresAt, RenewEveryS: b.RenewEveryS},
				Brief: &b,
			})
			return
		}
		f.mu.Unlock()
		select {
		case <-f.offered:
		case <-deadline:
			WriteFixture(w, f.fx["take-waiting"])
			return
		case <-r.Context().Done():
			return
		}
	}
}

func (f *Fake) ttl() time.Duration {
	if f.LeaseTTL > 0 {
		return f.LeaseTTL
	}
	return 90 * time.Second
}

func (f *Fake) lease(w http.ResponseWriter, r *http.Request) {
	id, route := r.PathValue("id"), r.PathValue("route")
	body := f.record(r, route, id)
	f.mu.Lock()
	l := f.leases[id]
	live := l != nil && l.ended == ""
	f.mu.Unlock()
	if route == "security" && l != nil {
		// a lease may report while live or after it ended, as Mesh takes it
		var req meshapi.SecurityRequest
		json.Unmarshal(body, &req)
		status := http.StatusAccepted
		if f.Security != nil {
			status = f.Security(id, req.Reports)
		}
		if status != http.StatusAccepted {
			writeErr(w, status, "refused", "the fake refused the reports")
			return
		}
		writeJSON(w, status, meshapi.SecurityAccepted{JobID: l.brief.JobID, LeaseID: id, Accepted: len(req.Reports)})
		return
	}
	if !live {
		writeErr(w, http.StatusConflict, "lease_not_live", "lease "+id+" is not live")
		return
	}
	if route == "fail" && f.RefuseFail != nil {
		var fr meshapi.FailRequest
		json.Unmarshal(body, &fr)
		if status := f.RefuseFail(fr); status != 0 {
			writeErr(w, status, "refused", "cause is work or stopped_by_rule")
			return
		}
	}
	if route == "hand-back" && f.RefuseHandBack != nil {
		var hb meshapi.HandBackRequest
		json.Unmarshal(body, &hb)
		if status := f.RefuseHandBack(hb); status != 0 {
			writeErr(w, status, "refused", "cause is not one Mesh knows")
			return
		}
	}
	if route == "renew" && f.RefuseMessagesSeen {
		var req meshapi.RenewRequest
		if json.Unmarshal(body, &req) == nil && req.MessagesSeen != nil {
			writeErr(w, http.StatusBadRequest, "bad_request", `the body does not parse: json: unknown field "messages_seen"`)
			return
		}
	}
	if route == "finish" {
		if field := f.refuseFinishFieldLocked(); field != "" {
			var raw map[string]json.RawMessage
			if json.Unmarshal(body, &raw) == nil {
				if _, ok := raw[field]; ok {
					writeErr(w, http.StatusBadRequest, "bad_request", fmt.Sprintf(`the body does not parse: json: unknown field %q`, field))
					return
				}
			}
		}
		if f.RefuseFinish != nil {
			var fin meshapi.FinishRequest
			json.Unmarshal(body, &fin)
			if status := f.RefuseFinish(fin); status != 0 {
				writeErr(w, status, meshapi.StaleGeneration, "the lease is no longer at that generation")
				return
			}
		}
	}
	switch route {
	case "renew":
		f.mu.Lock()
		l.expires = time.Now().Add(f.ttl()).UTC().Truncate(time.Second)
		resp := meshapi.RenewResponse{LeaseID: id, ExpiresAt: l.expires, RenewEveryS: l.brief.RenewEveryS}
		var req meshapi.RenewRequest
		if json.Unmarshal(body, &req) == nil {
			if req.TurnsSeen != nil && (l.brief.Thread != nil || l.brief.TurnTool != "") {
				job := l.brief.JobID
				f.seen[job] = max(f.seen[job], *req.TurnsSeen)
				resp.TurnsThrough = *req.TurnsSeen
				for _, t := range f.turns[job] {
					if _, done := f.asksEnded[t.TurnID]; done && t.Kind == meshapi.TurnKindAsk {
						// an ask finished is acked: never answered again
						resp.TurnsThrough = max(resp.TurnsThrough, t.Seq)
						continue
					}
					if t.Seq > *req.TurnsSeen {
						resp.Turns = append(resp.Turns, t)
						resp.TurnsThrough = max(resp.TurnsThrough, t.Seq)
					}
				}
			}
			if req.MessagesSeen != nil {
				job := l.brief.JobID
				f.msgsSeen[job] = max(f.msgsSeen[job], *req.MessagesSeen)
				resp.MessagesThrough = *req.MessagesSeen
				if f.delivered[job] == nil {
					f.delivered[job] = map[int64]time.Time{}
				}
				for _, m := range f.messages[job] {
					if m.Seq > *req.MessagesSeen {
						resp.Messages = append(resp.Messages, m)
						resp.MessagesThrough = max(resp.MessagesThrough, m.Seq)
						continue
					}
					if _, acked := f.delivered[job][m.Seq]; !acked {
						f.delivered[job][m.Seq] = time.Now()
					}
				}
			}
		}
		f.mu.Unlock()
		writeJSON(w, http.StatusOK, resp)
	case "session":
		var req meshapi.SessionRequest
		if json.Unmarshal(body, &req) != nil || req.JKT == "" {
			writeErr(w, http.StatusUnprocessableEntity, "invalid", "a session needs the key's jkt")
			return
		}
		if f.Session != nil {
			s, status := f.Session(id, req.JKT)
			writeJSON(w, status, s)
			return
		}
		WriteFixture(w, f.fx["lease-session"])
	case "evidence":
		var req meshapi.EvidenceRequest
		json.Unmarshal(body, &req)
		// each id is its statement's digest, as Mesh gives it
		ids := make([]string, len(req.Records))
		for i, rec := range req.Records {
			var env struct {
				Payload string `json:"payload"`
			}
			json.Unmarshal(rec.Envelope, &env)
			payload, err := base64.StdEncoding.DecodeString(env.Payload)
			if err != nil || len(payload) == 0 {
				writeErr(w, http.StatusUnprocessableEntity, "refused", fmt.Sprintf("record %d: the envelope carries no payload", i))
				return
			}
			sum := sha256.Sum256(payload)
			ids[i] = "sha256:" + hex.EncodeToString(sum[:])
		}
		writeJSON(w, http.StatusCreated, meshapi.EvidenceResponse{IDs: ids})
	case "usage":
		// as a Mesh before provider: its strict decoding refuses the field
		if f.RefuseProvider && bytes.Contains(body, []byte(`"provider"`)) {
			writeErr(w, http.StatusBadRequest, "bad_request", `the body does not parse: json: unknown field "provider"`)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	case "access":
		w.WriteHeader(http.StatusNoContent)
	case "checkpoints":
		w.WriteHeader(http.StatusNoContent)
	case "progress":
		// the lease's newest note, counted as Mesh's LeaseProgress counts
		var req meshapi.ProgressRequest
		json.Unmarshal(body, &req)
		at := time.Now().UTC().Truncate(time.Second)
		f.mu.Lock()
		var notes int64
		for _, c := range f.calls {
			if c.Route == "progress" && c.LeaseID == id {
				notes++
			}
		}
		job := l.brief.JobID
		f.mu.Unlock()
		writeJSON(w, http.StatusOK, meshapi.Progressed{JobID: job, Status: "running",
			Progress: &meshapi.ProgressNote{LeaseID: id, Note: req.Note, At: &at, Notes: notes}})
	case "finish", "fail", "hand-back", "no-longer-needed":
		f.mu.Lock()
		l.ended = route
		state := meshapi.JobState{JobID: l.brief.JobID, Status: "ended", Handbacks: l.brief.Handbacks}
		switch route {
		case "finish":
			state.End = "finished"
		case "no-longer-needed":
			// the job ends quietly: no hand-back is counted (Mesh ADR 001
			// amendment, a job is still needed or ends quietly)
			state.End = meshapi.EndNoLongerNeeded
		case "fail":
			// only causes work and credential_exposed end the job here;
			// any other cause is a hand-back, as Mesh's FailJob had it
			var fr meshapi.FailRequest
			json.Unmarshal(body, &fr)
			if fr.Cause == meshapi.CauseWork || fr.Cause == meshapi.CauseCredentialExposed {
				state.End = "failed"
				break
			}
			state.Status = "queued"
			state.Handbacks++
		default:
			var hb meshapi.HandBackRequest
			json.Unmarshal(body, &hb)
			if hb.Cause == meshapi.CauseCancelled {
				// a cancelled job's lease ends it cancelled (Mesh wave 1.5)
				state.End = "cancelled"
				break
			}
			if hb.Cause == meshapi.CauseParked {
				// a thread's park is never counted (Mesh wave 4.1)
				state.Status = "parked"
				break
			}
			if hb.Cause == meshapi.CauseAccountRefused {
				// an account its vendor refused is not the job's fault
				// (Mesh ADR 001 amendment, account failover)
				state.Status = "queued"
				break
			}
			state.Status = "queued"
			state.Handbacks++
		}
		f.mu.Unlock()
		writeJSON(w, http.StatusOK, state)
	default:
		writeErr(w, http.StatusNotFound, "not_found", "no route "+route)
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]string{"error": code, "message": msg})
}

// MarkAskEnded has the ask finished end before the test, as an earlier
// lease of its dispatcher would have.
func (f *Fake) MarkAskEnded(askID, end string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asksEnded[askID] = AskEnd{AskFinishRequest: meshapi.AskFinishRequest{End: end}}
}

// AskEnded is how a dispatcher's lease finished the ask, ok false while
// none has.
func (f *Fake) AskEnded(askID string) (AskEnd, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	e, ok := f.asksEnded[askID]
	return e, ok
}

// ask answers a dispatcher's ask routes: its sub-agent's session and its
// finish (projectmesh-io/api ADR 001 amendment, assistant dispatcher),
// for an ask that is one of the lease's job's turns of kind ask.
func (f *Fake) ask(w http.ResponseWriter, r *http.Request) {
	id, askID, verb := r.PathValue("id"), r.PathValue("ask"), r.PathValue("verb")
	body := f.record(r, "ask-"+verb, id)
	f.mu.Lock()
	l := f.leases[id]
	live := l != nil && l.ended == ""
	mine := false
	if l != nil {
		for _, t := range f.turns[l.brief.JobID] {
			mine = mine || (t.TurnID == askID && t.Kind == meshapi.TurnKindAsk)
		}
	}
	f.mu.Unlock()
	switch {
	case !live:
		writeErr(w, http.StatusConflict, "lease_not_live", "lease "+id+" is not live")
		return
	case !mine:
		writeErr(w, http.StatusNotFound, "not_found", "no ask "+askID+" on the lease's job")
		return
	}
	switch verb {
	case "session":
		var req meshapi.SessionRequest
		if json.Unmarshal(body, &req) != nil || req.JKT == "" {
			writeErr(w, http.StatusBadRequest, "bad_request", "a session needs the key's jkt")
			return
		}
		if f.AskSession != nil {
			s, status := f.AskSession(id, askID, req.JKT)
			writeJSON(w, status, s)
			return
		}
		WriteFixture(w, f.fx["ask-session"])
	case "finish":
		var req meshapi.AskFinishRequest
		json.Unmarshal(body, &req)
		f.mu.Lock()
		if e, ok := f.asksEnded[askID]; ok && e.End != req.End {
			f.mu.Unlock()
			writeErr(w, http.StatusConflict, "conflict", "the ask already ended "+e.End)
			return
		}
		f.asksEnded[askID] = AskEnd{LeaseID: id, AskFinishRequest: req}
		f.mu.Unlock()
		writeJSON(w, http.StatusOK, meshapi.AskFinished{AskID: askID, DispatcherJob: l.brief.JobID, End: req.End, EndedAt: time.Now().UTC()})
	default:
		writeErr(w, http.StatusNotFound, "not_found", "no route "+verb)
	}
}
