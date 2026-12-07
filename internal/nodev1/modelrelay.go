package nodev1

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"projectmesh.io/mesh-cli/internal/egress"
	"projectmesh.io/mesh-cli/internal/nodev1/pricing"
	"projectmesh.io/mesh-cli/internal/sandbox"
	"projectmesh.io/mesh-cli/internal/sessionproxy"
)

// No model key in the session (projectmesh-io/api ADR 001 amendment
// "model relay", 2026-10-30). A lease's account — the job's, read from
// Latchkey on the session token, or a key in the node's own environment
// — stays in the node's memory. The lease's sessionproxy serves it at
// /model/<provider>/ (sessionproxy.Model), stripping what the session
// sent and setting the real credential on each request; the session's
// environment names the relay as its harness's base URL and holds a
// fixed dummy in the variable the harness reads, so the harness signs
// in the way the credential's kind asks (a subscription's OAuth bearer,
// or an API key), and the dummy is all a session can ever leak.
// CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC keeps Claude Code from
// opening any connection but the relay's.

// ModelDummy is the credential a session's harness holds in place of
// the real one. It is no secret; the relay drops it.
const ModelDummy = "mesh-relay-dummy"

// ModelUpstreamEnv names a test's override of a provider's origin
// (MESH_MODEL_UPSTREAM_ANTHROPIC, MESH_MODEL_UPSTREAM_OPENAI).
const ModelUpstreamEnv = "MESH_MODEL_UPSTREAM_"

// refreshSkew reads a credential again this long before it expires.
const refreshSkew = 30 * time.Second

// modelAuth is how a credential travels: the provider whose route it
// serves, the header the relay sets upstream (Authorization as a bearer,
// or X-Api-Key), and the variable the session's harness holds the dummy
// in. baseURL and headers are the account's own, when it names them: an
// account behind a gateway of its own, or one that wants a static header
// (an org id) on every call (ADR-050, ADR-046).
type modelAuth struct {
	provider string
	header   string
	bearer   bool
	envVar   string
	baseURL  string
	headers  map[string]string
}

// modelVendor is whether authOf recognizes vendor, so a vendor it does
// not run at all is told apart from a known vendor's unsupported kind.
func modelVendor(vendor string) bool {
	switch strings.ToLower(vendor) {
	case "anthropic", "openai":
		return true
	}
	return false
}

// authOf is the travel of a vendor's credential of a kind; false when
// the relay does not carry it.
func authOf(vendor, kind string) (modelAuth, bool) {
	switch strings.ToLower(vendor) {
	case "anthropic":
		switch strings.ToLower(kind) {
		case "subscription", "personal_subscription", "oauth_token":
			return modelAuth{provider: "anthropic", header: "Authorization", bearer: true, envVar: "CLAUDE_CODE_OAUTH_TOKEN"}, true
		case "auth_token":
			return modelAuth{provider: "anthropic", header: "Authorization", bearer: true, envVar: "ANTHROPIC_AUTH_TOKEN"}, true
		case "api_key":
			return modelAuth{provider: "anthropic", header: "X-Api-Key", envVar: "ANTHROPIC_API_KEY"}, true
		}
	case "openai":
		// Codex's account: a ChatGPT Pro subscription's OAuth token or
		// an API key, both a bearer on OpenAI's API. The harness is
		// claude-code, so a v1 node runs one only behind an account's
		// own base_url (an OpenAI-compatible gateway), but the relay
		// carries it all the same.
		switch strings.ToLower(kind) {
		case "subscription", "personal_subscription", "oauth_token", "api_key":
			return modelAuth{provider: "openai", header: "Authorization", bearer: true, envVar: "OPENAI_API_KEY"}, true
		}
	}
	return modelAuth{}, false
}

// relayEnv is the session's environment for a relayed credential: the
// harness's base URL on the relay, its dummy, and for Claude Code no
// traffic but the relay's.
func (a modelAuth) relayEnv(base string) []string {
	switch a.provider {
	case "openai":
		return []string{
			"OPENAI_BASE_URL=" + base + sessionproxy.ModelPrefix + "openai/v1",
			"OPENAI_API_KEY=" + ModelDummy, "CODEX_API_KEY=" + ModelDummy,
		}
	}
	return []string{
		"ANTHROPIC_BASE_URL=" + base + sessionproxy.ModelPrefix + "anthropic",
		a.envVar + "=" + ModelDummy,
		"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1",
	}
}

// sessionAccount is what a session runs on: the job's model account,
// the node's own key, or (neither set) the CLI's own sign-in on the
// node's disk, which is not relayed.
type sessionAccount struct {
	auth modelAuth
	// reread reads the job's account again (Latchkey's for-job route);
	// nil for the node's own key, which does not change under a lease.
	reread func(ctx context.Context) (*modelCredential, error)
	// upstream is where the account's calls go: the node's own
	// ANTHROPIC_BASE_URL for its own key, or the job's account's own
	// base_url (ADR-050); "" is the provider's default.
	upstream string
	// base is the relay's address as the session reaches it, once
	// served.
	base string
	// resolve looks up an account base_url's host (upstreamsWith, and
	// again at each dial); nil is net.DefaultResolver. A test's own
	// answers.
	resolve func(ctx context.Context, host string) ([]net.IPAddr, error)
	// dial dials an address the relay's transport chose (pinnedDial);
	// nil is a net.Dialer. A test's own sees each address dialled.
	dial func(ctx context.Context, network, addr string) (net.Conn, error)
	// pinned is the account base_url's host:port that accountUpstream
	// checked; its dials are pinned to checked addresses (transport).
	pinned string

	// inspect sees each model request's body: the lease's canaries
	// (canary.go); nil sees none
	inspect func([]byte) error
	// onRefused hears the first refusal of the job's account by its
	// vendor (accountrefused.go): it ends the lease. nil hears none.
	onRefused func(error)
	mu        sync.Mutex
	cred      *modelCredential // the job's account; nil otherwise
	own       string           // the node's own key
	refusal   *accountRefusedError
	// meter is the lease's own model spend (meterFor): created the
	// first time model() asks for it, on an empty price table, so a
	// test naming its own sessionAccount{} can set it first instead.
	meter *Meter
	// report, set, hears every call meter records: the relay's own
	// forward of each to Mesh as its own RecordRunCall (mesh-specs TRD
	// "Run", internal/nodev1's reportRunCall). nil forwards nothing, as
	// a lease with no Mesh API client, or a test naming its own
	// sessionAccount{}, leaves it.
	report func(MeterRecord)
}

// meterFor is a's own Meter: a.meter when it is already set (a test's
// own, or a prior call), else a fresh one on an empty price table —
// an unpriced model still has its tokens kept, at zero cents.
func (a *sessionAccount) meterFor() *Meter {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.meter == nil {
		a.meter = NewMeter(pricing.NewTable())
	}
	return a.meter
}

// ownLogin is the node's own login, as its environment holds it: the
// variable Claude Code itself would sign in with (ANTHROPIC_AUTH_TOKEN,
// then ANTHROPIC_API_KEY, then CLAUDE_CODE_OAUTH_TOKEN). None is the
// CLI's own sign-in, which nothing relays.
func ownLogin(environ []string) *sessionAccount {
	get := func(name string) string {
		for i := len(environ) - 1; i >= 0; i-- {
			if k, v, ok := strings.Cut(environ[i], "="); ok && k == name {
				return strings.TrimSpace(v)
			}
		}
		return ""
	}
	for _, c := range []struct{ env, kind string }{
		{"ANTHROPIC_AUTH_TOKEN", "auth_token"}, {"ANTHROPIC_API_KEY", "api_key"}, {"CLAUDE_CODE_OAUTH_TOKEN", "oauth_token"},
	} {
		if v := get(c.env); v != "" {
			a, _ := authOf("anthropic", c.kind)
			return &sessionAccount{auth: a, own: v, upstream: get("ANTHROPIC_BASE_URL")}
		}
	}
	return &sessionAccount{}
}

// relays is whether the relay carries the account's credential.
func (a *sessionAccount) relays() bool {
	if a == nil {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.cred != nil || a.own != ""
}

// ref is the account's opaque ref; "" on the node's own login.
func (a *sessionAccount) ref() string {
	if a == nil {
		return ""
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.cred == nil {
		return ""
	}
	return a.cred.AccountRef
}

// apiKey is whether the job's account is charged per token.
func (a *sessionAccount) apiKey() bool {
	if a == nil {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.cred.apiKey()
}

// credential is the account's credential for one request on provider's
// route: read again from Latchkey when fresh (the upstream refused the
// last one) or about to expire. A provider not the account's is refused,
// so a session cannot spend the account on another vendor's API.
func (a *sessionAccount) credential(ctx context.Context, provider string, fresh bool) (sessionproxy.ModelCredential, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if provider != a.auth.provider {
		return sessionproxy.ModelCredential{}, fmt.Errorf("%w: the lease's model account is not for %s", sessionproxy.ErrModelRefused, provider)
	}
	secret := a.own
	if a.cred != nil {
		expiring := !a.cred.ExpiresAt.IsZero() && time.Until(a.cred.ExpiresAt) < refreshSkew
		if (fresh || expiring) && a.reread != nil {
			cred, err := a.reread(ctx)
			if err != nil {
				return sessionproxy.ModelCredential{}, err
			}
			auth, err := cred.auth()
			if err != nil {
				return sessionproxy.ModelCredential{}, err
			}
			if auth.provider != a.auth.provider {
				return sessionproxy.ModelCredential{}, fmt.Errorf("the job's account is now a %s account", auth.provider)
			}
			// the route was checked and fixed on the base_url the lease
			// opened with (upstreamsWith); a reread naming another is
			// never sent the credential
			if auth.baseURL != a.auth.baseURL {
				return sessionproxy.ModelCredential{}, fmt.Errorf("the job's %s now names another base_url, which the lease's model route was not checked for", cred)
			}
			a.cred, a.auth = cred, auth
		}
		secret = a.cred.Secret
	}
	v := secret
	if a.auth.bearer {
		v = "Bearer " + secret
	}
	return sessionproxy.ModelCredential{Header: a.auth.header, Value: v, Extra: a.auth.headers}, nil
}

// serve has p carry the account's model calls, reaching upstreams
// (each provider's origin, else sessionproxy's defaults, else the
// node's own base for its own key), and logs each call against the
// lease. A host session reaches it on loopback (ListenModel); base is
// that address.
func (a *sessionAccount) serve(p *sessionproxy.Proxy, upstreams map[string]string, logf func(string, ...any), lease string) error {
	if !a.relays() {
		return nil
	}
	ups, err := a.upstreamsWith(upstreams)
	if err != nil {
		return fmt.Errorf("the lease's model relay: %w", err)
	}
	p.Model = a.model(ups, logf, lease)
	base, err := p.ListenModel()
	if err != nil {
		return fmt.Errorf("the lease's model relay: %w", err)
	}
	a.base = base
	return nil
}

// forward has p, the node's side of a lease's socket to its relay
// sidecar, carry the account's model calls on the forwarder's paths
// alone (sessionproxy.ForwarderPaths): the one place the node reads HTTP
// a pod sent, since no lease-scoped model token exists to hand the
// sidecar. base is where the session reaches it: the sidecar's loopback.
func (a *sessionAccount) forward(p *sessionproxy.Proxy, upstreams map[string]string, logf func(string, ...any), lease, base string) error {
	if !a.relays() {
		return nil
	}
	ups, err := a.upstreamsWith(upstreams)
	if err != nil {
		return fmt.Errorf("the lease's model relay: %w", err)
	}
	m := a.model(ups, logf, lease)
	m.Paths = sessionproxy.ForwarderPaths
	p.Model = m
	a.base = base
	return nil
}

// upstreamsWith are each provider's origin: sessionproxy's defaults, the
// node's own base for its own key, then upstreams (which stand in for
// each provider's API), then the job's account's own base_url (ADR-050):
// an account naming its upstream is never sent to the provider's API.
// That base_url is Latchkey's answer, not the operator's, so it is held
// to accountUpstream before the credential is sent there.
func (a *sessionAccount) upstreamsWith(upstreams map[string]string) (map[string]string, error) {
	ups := map[string]string{}
	for k, v := range sessionproxy.DefaultModelUpstreams {
		ups[k] = v
	}
	own := a.cred == nil
	if a.upstream != "" && own {
		ups[a.auth.provider] = a.upstream
	}
	for k, v := range upstreams {
		ups[k] = v
	}
	if a.upstream != "" && !own {
		if err := a.accountUpstream(upstreams); err != nil {
			return nil, err
		}
		ups[a.auth.provider] = a.upstream
	}
	return ups, nil
}

// accountUpstreamWait bounds the lookup of an account base_url's host.
const accountUpstreamWait = 10 * time.Second

// accountUpstream is whether the job's account's own base_url may carry
// its credential: an https URL with a host and no userinfo whose host
// resolves only to public addresses (egress.PublicIP: no loopback,
// private, link-local, CGNAT, multicast or unspecified range), so a bad
// or tampered base_url cannot send the account's secret into the node's
// LAN or host. A base_url on the origin of one of the operator's own
// upstreams (Runtime.ModelUpstreams, $MESH_MODEL_UPSTREAM_<PROVIDER>) is
// the operator's choice and allowed as it is. A base_url it passes is
// pinned (a.pinned): the relay's transport dials that host only on the
// addresses it checks at the dial itself (pinnedDial), so a name that
// rebinds after this check reaches nothing private.
func (a *sessionAccount) accountUpstream(operator map[string]string) error {
	refuse := func(why string) error {
		return fmt.Errorf("the job's %s names base_url %q, which %s; the relay does not send its credential there", a.cred, a.upstream, why)
	}
	u, err := url.Parse(a.upstream)
	if err != nil || u.Host == "" || u.User != nil {
		return refuse("is not a URL with a host")
	}
	for _, v := range operator {
		if o, err := url.Parse(v); err == nil && o.Host != "" && strings.EqualFold(o.Scheme, u.Scheme) && strings.EqualFold(o.Host, u.Host) {
			return nil
		}
	}
	if u.Scheme != "https" {
		return refuse("is not https")
	}
	ctx, cancel := context.WithTimeout(context.Background(), accountUpstreamWait)
	defer cancel()
	if _, err := a.publicAddrs(ctx, u.Hostname()); err != nil {
		return refuse(err.Error())
	}
	port := u.Port()
	if port == "" {
		port = "443"
	}
	a.pinned = net.JoinHostPort(strings.ToLower(u.Hostname()), port)
	return nil
}

// publicAddrs are host's addresses, every one of them public
// (egress.PublicIP); an error says why not, naming the address.
func (a *sessionAccount) publicAddrs(ctx context.Context, host string) ([]net.IPAddr, error) {
	var ips []net.IPAddr
	if ip := net.ParseIP(host); ip != nil {
		ips = []net.IPAddr{{IP: ip}}
	} else {
		resolve := a.resolve
		if resolve == nil {
			resolve = net.DefaultResolver.LookupIPAddr
		}
		var err error
		if ips, err = resolve(ctx, host); err != nil {
			return nil, errors.New("does not resolve: " + err.Error())
		}
	}
	if len(ips) == 0 {
		return nil, errors.New("resolves to no address")
	}
	for _, ip := range ips {
		if !egress.PublicIP(ip.IP) {
			return nil, fmt.Errorf("reaches %s, not a public address", ip.IP)
		}
	}
	return ips, nil
}

// transport is the relay's transport for the account's model calls:
// nil (http.DefaultTransport) unless its base_url was pinned. Pinned, the
// base_url's host is resolved again at each dial, every answer checked
// (publicAddrs), and only those checked addresses dialled; TLS is the
// transport's own over that connection, so SNI and certificate
// verification stay on the base_url's hostname. No proxy is used: one
// would resolve the name itself, out of the check's reach.
func (a *sessionAccount) transport() http.RoundTripper {
	if a.pinned == "" {
		return nil
	}
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Proxy = nil
	t.DialContext = a.pinnedDial
	return t
}

// pinnedDial dials addr: the pinned base_url's host only on addresses
// publicAddrs checks at this dial, anything else (a provider's default
// API) as it is.
func (a *sessionAccount) pinnedDial(ctx context.Context, network, addr string) (net.Conn, error) {
	dial := a.dial
	if dial == nil {
		dial = (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	if !strings.EqualFold(net.JoinHostPort(host, port), a.pinned) {
		return dial(ctx, network, addr)
	}
	ips, err := a.publicAddrs(ctx, host)
	if err != nil {
		return nil, fmt.Errorf("the account's base_url host %s %s; the relay does not dial it", host, err)
	}
	var last error
	for _, ip := range ips {
		c, err := dial(ctx, network, net.JoinHostPort(ip.IP.String(), port))
		if err == nil {
			return c, nil
		}
		last = err
	}
	return nil, last
}

// model is the account's model route to ups, logging each call against
// the lease.
func (a *sessionAccount) model(ups map[string]string, logf func(string, ...any), lease string) *sessionproxy.Model {
	return &sessionproxy.Model{
		Upstreams:  ups,
		Credential: a.credential,
		// an account base_url's host is dialled only on addresses
		// checked at the dial (pinnedDial); meteringTransport reads the
		// call's usage from the answer it carries, as it streams past
		Transport: &meteringTransport{next: a.transport(), provider: a.auth.provider, meter: a.meterFor(), report: a.report},
		// the lease's injected values are canaries in every model
		// request (canary.go)
		Inspect: a.inspect,
		Log: func(c sessionproxy.ModelCall) {
			line := fmt.Sprintf("nodev1: lease %s: model %s %s %s answered %d, %d bytes in %s", lease, c.Provider, c.Method, c.Path, c.Status, c.Bytes, c.Latency.Round(time.Millisecond))
			if c.Refreshed {
				line += ", after reading the credential again"
			}
			if c.Err != "" {
				line += ": " + c.Err
			}
			// the vendor's own error on a 4xx or 5xx: its type and message,
			// bounded and redacted by the relay (ADR-048)
			if c.Status >= 400 && (c.ErrorType != "" || c.ErrorMessage != "") {
				line += ": " + vendorErrorLine(c.ErrorType, c.ErrorMessage)
			}
			logf("%s", line)
			a.noteRefusal(c, logf, lease)
		},
	}
}

// apply puts the account into the session's spec. None of the node's
// own model variables reach it, ever; a relayed account adds the
// relay's base URL and the dummy. No secret is in the spec.
func (a *sessionAccount) apply(spec *SessionSpec) {
	spec.Unset = append(slices.Clone(spec.Unset), modelAuthEnv...)
	if a.relays() && a.base != "" {
		spec.Env = append(spec.Env, a.auth.relayEnv(a.base)...)
	}
}

// podEnv is env for a session in the lease's pod: the relay's address
// the account was served on (the host's loopback, which the pod cannot
// reach) replaced by base, the pod's bridge onto the lease's socket,
// whose sessionproxy serves the same /model/ route. The dummy and
// CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC stay as they are.
func (a *sessionAccount) podEnv(env []string, base string) []string {
	if !a.relays() || a.base == "" {
		return env
	}
	return sandbox.SetEnv(env, a.auth.relayEnv(base))
}

// modelUpstreams are the test overrides of each provider's origin in
// the node's environment (ModelUpstreamEnv).
func modelUpstreams() map[string]string {
	out := map[string]string{}
	for p := range sessionproxy.DefaultModelUpstreams {
		if v := strings.TrimSpace(os.Getenv(ModelUpstreamEnv + strings.ToUpper(p))); v != "" {
			out[p] = v
		}
	}
	return out
}

// RunIDHeader is the run tree's own node of a model call (mesh-specs
// ADR 022 §4, "the relay tags each model call with the run_id header
// the harness sets for it"): the request's own header, read and
// forwarded upstream untouched, same as X-Mesh-Node-Id and the relay's
// other X-Mesh- headers.
const RunIDHeader = "X-Mesh-Run-Id"

// meterBodyMax bounds how much of a model answer meteringTransport
// holds to read its usage, matching sessionproxy's own request-body
// limit (modelBodyMax): a model's usage sits in small control events
// (streamed or not), never the bulk of a long answer, but the cap
// still stops an unbounded body from being held in memory twice over.
const meterBodyMax = 40 << 20

// MeterRecord is one model call's usage and price, as recorded on its
// run_id: the tokens the call spent, what they cost under the price
// table entry read when the call was priced, and that entry's own
// revision — so a later price change never reaches a call already
// recorded (pricing.Entry's own guarantee, kept here by value).
type MeterRecord struct {
	RunID    string
	Provider string
	Model    string
	Usage    pricing.Usage
	Cents    float64
	Revision int64
}

// Meter is a lease's own model spend: every call its relay metered,
// by the run_id the request carried, priced from one versioned price
// table (mesh-specs ADR 022 §5).
type Meter struct {
	table *pricing.Table
	mu    sync.Mutex
	byRun map[string][]MeterRecord
}

// NewMeter is an empty Meter, pricing from tb.
func NewMeter(tb *pricing.Table) *Meter {
	return &Meter{table: tb, byRun: map[string][]MeterRecord{}}
}

// Table is the Meter's own price table, for a test (or the operator)
// to raise a model's price in.
func (m *Meter) Table() *pricing.Table {
	return m.table
}

// record prices u under model's current price table entry — zero price,
// revision 0, for a model the table carries no price for, u's tokens
// still kept — and keeps it on runID.
func (m *Meter) record(runID, provider, model string, u pricing.Usage) MeterRecord {
	entry, _ := m.table.Entry(model)
	rec := MeterRecord{RunID: runID, Provider: provider, Model: model, Usage: u, Cents: entry.Price.Cents(u), Revision: entry.Revision}
	m.mu.Lock()
	m.byRun[runID] = append(m.byRun[runID], rec)
	m.mu.Unlock()
	return rec
}

// Records are every call metered on runID, oldest first.
func (m *Meter) Records(runID string) []MeterRecord {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]MeterRecord(nil), m.byRun[runID]...)
}

// meteringTransport reads a model call's usage from the answer it
// carries, as it streams past to the session, and meters it on the
// request's own run_id header: next sends the request exactly as it
// would unwrapped, so a test or the operator that reaches into model()'s
// own Transport still finds it, one layer under meteringTransport's own
// (modelrelay_test.go).
type meteringTransport struct {
	next     http.RoundTripper
	provider string
	meter    *Meter
	// report, set, is forwarded onto each call's own meteredBody, which
	// calls it once the call is metered (sessionAccount.report).
	report func(MeterRecord)
}

// RoundTrip sends req unchanged and, when it carries a run_id, tees the
// answer's body to meter its usage once it ends: a request with no
// run_id (nothing of this item's reach yet sets one) is relayed exactly
// as before, metering nothing.
func (t *meteringTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	runID := strings.TrimSpace(req.Header.Get(RunIDHeader))
	var reqModel string
	if runID != "" {
		reqModel = requestModelOf(req)
	}
	next := t.next
	if next == nil {
		next = http.DefaultTransport
	}
	resp, err := next.RoundTrip(req)
	if err != nil || resp == nil || runID == "" {
		return resp, err
	}
	resp.Body = &meteredBody{
		ReadCloser:   resp.Body,
		meter:        t.meter,
		runID:        runID,
		provider:     t.provider,
		contentType:  resp.Header.Get("Content-Type"),
		requestModel: reqModel,
		report:       t.report,
	}
	return resp, nil
}

// meteredBody tees what streams through it, unbounded to meterBodyMax,
// and meters the call once — on the first of its own Read to answer
// io.EOF, or its own Close, whichever a caller reaches first (serveModel
// reaches both: Close is always deferred, so a reader that stops short
// of EOF still meters the call on resp.Body.Close()).
type meteredBody struct {
	io.ReadCloser
	meter        *Meter
	runID        string
	provider     string
	contentType  string
	requestModel string
	// report, set, hears the record finish makes, after meter does
	// (meteringTransport.report).
	report func(MeterRecord)

	mu   sync.Mutex
	buf  bytes.Buffer
	done bool
}

func (b *meteredBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 {
		b.mu.Lock()
		if room := meterBodyMax - b.buf.Len(); room > 0 {
			if room > n {
				room = n
			}
			b.buf.Write(p[:room])
		}
		b.mu.Unlock()
	}
	if err == io.EOF {
		b.finish()
	}
	return n, err
}

func (b *meteredBody) Close() error {
	b.finish()
	return b.ReadCloser.Close()
}

func (b *meteredBody) finish() {
	b.mu.Lock()
	if b.done {
		b.mu.Unlock()
		return
	}
	b.done = true
	body := append([]byte(nil), b.buf.Bytes()...)
	b.mu.Unlock()
	usage, model := providerUsage(b.provider, b.contentType, body)
	if model == "" {
		model = b.requestModel
	}
	if model == "" {
		return
	}
	rec := b.meter.record(b.runID, b.provider, model, usage)
	if b.report != nil {
		b.report(rec)
	}
}

// requestModelOf is the model a session's own request named: Google's
// own (the only vendor whose answer may carry no model field at all),
// read from its :generateContent/:streamGenerateContent path, else the
// request body's own "model" field (Anthropic's and OpenAI's requests
// both carry one, read again as req.GetBody — never consuming req's own
// body, which the real RoundTrip still has to send).
func requestModelOf(req *http.Request) string {
	if req.URL != nil {
		if _, rest, ok := strings.Cut(req.URL.Path, "/models/"); ok {
			name, _, _ := strings.Cut(rest, ":")
			name, _, _ = strings.Cut(name, "/")
			if name != "" {
				return name
			}
		}
	}
	if req.GetBody == nil {
		return ""
	}
	rc, err := req.GetBody()
	if err != nil {
		return ""
	}
	defer rc.Close()
	b, err := io.ReadAll(io.LimitReader(rc, meterBodyMax))
	if err != nil {
		return ""
	}
	var v struct {
		Model string `json:"model"`
	}
	if json.Unmarshal(b, &v) != nil {
		return ""
	}
	return v.Model
}

// providerUsage is body's usage and model, vendor by vendor: body
// streamed (isEventStream) is read as sseEvents, each of body's own
// shape otherwise. A provider none of anthropicCall/openaiCall/
// googleCall know answers no usage and no model.
func providerUsage(provider, contentType string, body []byte) (pricing.Usage, string) {
	body = bytes.TrimSpace(body)
	if len(body) == 0 {
		return pricing.Usage{}, ""
	}
	var events [][]byte
	if isEventStream(contentType, body) {
		events = sseEvents(body)
	} else {
		events = [][]byte{body}
	}
	if len(events) == 0 {
		return pricing.Usage{}, ""
	}
	switch provider {
	case "anthropic":
		return anthropicCall(events)
	case "openai":
		return openaiCall(events)
	case "google":
		return googleCall(events)
	default:
		return pricing.Usage{}, ""
	}
}

// isEventStream is whether body is an SSE stream: the answer's own
// Content-Type, or (a test's fixture, naming none) body's own framing.
func isEventStream(contentType string, body []byte) bool {
	if strings.Contains(strings.ToLower(contentType), "text/event-stream") {
		return true
	}
	return bytes.HasPrefix(body, []byte("event:")) || bytes.HasPrefix(body, []byte("data:"))
}

// sseEvents are body's own "data:" lines, blank-line-delimited events
// split further into their own lines: the "[DONE]" sentinel (OpenAI's)
// and a blank data line dropped, everything else kept as one JSON value
// a vendor's own event type unmarshals.
func sseEvents(body []byte) [][]byte {
	var out [][]byte
	for _, chunk := range bytes.Split(body, []byte("\n\n")) {
		for _, line := range bytes.Split(chunk, []byte("\n")) {
			line = bytes.TrimSpace(line)
			data, ok := bytes.CutPrefix(line, []byte("data:"))
			if !ok {
				continue
			}
			data = bytes.TrimSpace(data)
			if len(data) == 0 || bytes.Equal(data, []byte("[DONE]")) {
				continue
			}
			out = append(out, data)
		}
	}
	return out
}

// anthropicUsage is the Messages API's own usage shape, streamed
// (nested under message_start's "message", or message_delta's own top-
// level "usage") or not (the answer's own top-level "usage"): the same
// struct either way, so anthropicCall reads both through one field.
type anthropicUsage struct {
	InputTokens              int64 `json:"input_tokens"`
	OutputTokens             int64 `json:"output_tokens"`
	CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
}

// anthropicEvent is one line of a Messages API answer, streamed or not:
// message_start's own nested "message" (model and the call's input and
// cache usage), message_delta's own top-level "usage" (the running
// output_tokens), or (not streamed) the answer itself, "model" and
// "usage" both top-level.
type anthropicEvent struct {
	Model   string          `json:"model"`
	Usage   *anthropicUsage `json:"usage"`
	Message *struct {
		Model string         `json:"model"`
		Usage anthropicUsage `json:"usage"`
	} `json:"message"`
}

// anthropicCall is events' own usage and model: each field kept the
// latest non-zero a line named, so message_start's own input and cache
// tokens survive message_delta's later, output-only "usage", and a
// non-streamed answer's one event sets every field at once.
func anthropicCall(events [][]byte) (pricing.Usage, string) {
	var u pricing.Usage
	var model string
	keep := func(mu anthropicUsage) {
		if mu.InputTokens > 0 {
			u.Input = mu.InputTokens
		}
		if mu.OutputTokens > 0 {
			u.Output = mu.OutputTokens
		}
		if mu.CacheReadInputTokens > 0 {
			u.CacheRead = mu.CacheReadInputTokens
		}
		if mu.CacheCreationInputTokens > 0 {
			u.CacheWrite = mu.CacheCreationInputTokens
		}
	}
	for _, raw := range events {
		var e anthropicEvent
		if json.Unmarshal(raw, &e) != nil {
			continue
		}
		if e.Model != "" {
			model = e.Model
		}
		if e.Message != nil {
			if e.Message.Model != "" {
				model = e.Message.Model
			}
			keep(e.Message.Usage)
		}
		if e.Usage != nil {
			keep(*e.Usage)
		}
	}
	return u, model
}

// openaiUsage is either API's own usage shape: the Chat Completions
// API's prompt_tokens/completion_tokens, or the Responses API's
// input_tokens/output_tokens, each with its own cached-token detail —
// a subset of the total, unlike Anthropic's own disjoint cache fields,
// so usage() subtracts it out of the total to find Input. Reasoning
// tokens (Codex's own) are already inside completion_tokens/
// output_tokens — a detail, never additive — so counting them as
// output needs no arithmetic of its own: the top-level field is taken
// as it is.
type openaiUsage struct {
	PromptTokens        int64 `json:"prompt_tokens"`
	CompletionTokens    int64 `json:"completion_tokens"`
	InputTokens         int64 `json:"input_tokens"`
	OutputTokens        int64 `json:"output_tokens"`
	PromptTokensDetails *struct {
		CachedTokens int64 `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
	InputTokensDetails *struct {
		CachedTokens int64 `json:"cached_tokens"`
	} `json:"input_tokens_details"`
}

func (u openaiUsage) usage() pricing.Usage {
	if u.PromptTokens > 0 || u.CompletionTokens > 0 {
		var cached int64
		if u.PromptTokensDetails != nil {
			cached = u.PromptTokensDetails.CachedTokens
		}
		return pricing.Usage{Input: u.PromptTokens - cached, Output: u.CompletionTokens, CacheRead: cached}
	}
	var cached int64
	if u.InputTokensDetails != nil {
		cached = u.InputTokensDetails.CachedTokens
	}
	return pricing.Usage{Input: u.InputTokens - cached, Output: u.OutputTokens, CacheRead: cached}
}

// openaiEvent is one line of either API's answer, streamed or not: the
// Chat Completions API's own top-level "model"/"usage" (every line
// carries model, only the last — the one stream_options:
// include_usage asks for — carries usage), or the Responses API's own,
// top-level when not streamed, nested under a streamed answer's final
// "response.completed" event's own "response".
type openaiEvent struct {
	Model    string       `json:"model"`
	Usage    *openaiUsage `json:"usage"`
	Response *struct {
		Model string       `json:"model"`
		Usage *openaiUsage `json:"usage"`
	} `json:"response"`
}

func openaiCall(events [][]byte) (pricing.Usage, string) {
	var u pricing.Usage
	var model string
	for _, raw := range events {
		var e openaiEvent
		if json.Unmarshal(raw, &e) != nil {
			continue
		}
		if e.Model != "" {
			model = e.Model
		}
		if e.Usage != nil {
			u = e.Usage.usage()
		}
		if e.Response != nil {
			if e.Response.Model != "" {
				model = e.Response.Model
			}
			if e.Response.Usage != nil {
				u = e.Response.Usage.usage()
			}
		}
	}
	return u, model
}

// googleUsage is Gemini's own usageMetadata: promptTokenCount a total
// that cachedContentTokenCount is a subset of (subtracted out, as
// OpenAI's own cached count is), and thoughtsTokenCount — a thinking
// model's own reasoning tokens — counted as output, same as Codex's,
// added rather than taken alone since Gemini reports it as its own
// disjoint bucket beside candidatesTokenCount, not inside it.
type googleUsage struct {
	PromptTokenCount        int64 `json:"promptTokenCount"`
	CandidatesTokenCount    int64 `json:"candidatesTokenCount"`
	CachedContentTokenCount int64 `json:"cachedContentTokenCount"`
	ThoughtsTokenCount      int64 `json:"thoughtsTokenCount"`
}

// googleEvent is one line of a generateContent/streamGenerateContent
// answer: modelVersion (not every answer names it; requestModelOf's own
// path fallback is what Google usually needs) and usageMetadata, each
// line's own cumulative totals, latest line's usageMetadata kept.
type googleEvent struct {
	ModelVersion  string       `json:"modelVersion"`
	UsageMetadata *googleUsage `json:"usageMetadata"`
}

func googleCall(events [][]byte) (pricing.Usage, string) {
	var u pricing.Usage
	var model string
	for _, raw := range events {
		var e googleEvent
		if json.Unmarshal(raw, &e) != nil {
			continue
		}
		if e.ModelVersion != "" {
			model = e.ModelVersion
		}
		if e.UsageMetadata != nil {
			m := e.UsageMetadata
			u = pricing.Usage{
				Input:     m.PromptTokenCount - m.CachedContentTokenCount,
				Output:    m.CandidatesTokenCount + m.ThoughtsTokenCount,
				CacheRead: m.CachedContentTokenCount,
			}
		}
	}
	return u, model
}
