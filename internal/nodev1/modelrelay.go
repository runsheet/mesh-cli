package nodev1

import (
	"bytes"
	"compress/gzip"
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
	// meter, with prices, has every model call the account carries
	// metered and priced against the run_id the request's RunIDHeader
	// named (mesh-specs ADR 022 item 5); nil meters none, as a test's
	// own account that never sets it.
	meter   *modelMeter
	prices  *pricing.Table
	mu      sync.Mutex
	cred    *modelCredential // the job's account; nil otherwise
	own     string           // the node's own key
	refusal *accountRefusedError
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
		// checked at the dial (pinnedDial); metered when the account
		// carries a meter (meteredTransport)
		Transport: a.meteredTransport(ups),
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

// RunIDHeader is the run_id a model request carries, as the harness
// sets it on every call it makes through the relay (mesh-specs ADR
// 022 item 5, "the relay ... records [usage] on the call's run_id").
// meteringTransport reads it and strips it before the request ever
// reaches a vendor.
const RunIDHeader = "X-Mesh-Run-Id"

// CallUsage is one model call's usage, in raw tokens: input, output
// (a reasoning model's reasoning tokens counted as output, adr-022
// item 5 — "Codex reasoning tokens count as output"), cache read and
// cache write. A vendor with no cache-write price (OpenAI, Google)
// simply never sets CacheWriteTokens.
type CallUsage struct {
	InputTokens      int64
	OutputTokens     int64
	CacheReadTokens  int64
	CacheWriteTokens int64
}

// MeterRecord is one model call's usage and price, on the run_id the
// request carried, and the price table revision it was priced at
// (pricing.Table.Revision), so a later-raised price never moves what
// this call already reports.
type MeterRecord struct {
	RunID    string
	Provider string
	Model    string
	Usage    CallUsage
	Cents    float64
	Revision int
}

// modelMeter keeps every call an account's calls have made, as
// meteringTransport records them. Its zero value is usable.
type modelMeter struct {
	mu   sync.Mutex
	recs []MeterRecord
}

// newModelMeter is an empty meter.
func newModelMeter() *modelMeter {
	return &modelMeter{}
}

func (m *modelMeter) record(rec MeterRecord) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.recs = append(m.recs, rec)
}

// records is every record this meter has kept, for runID alone when
// runID is not empty, oldest first.
func (m *modelMeter) records(runID string) []MeterRecord {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]MeterRecord, 0, len(m.recs))
	for _, r := range m.recs {
		if runID == "" || r.RunID == runID {
			out = append(out, r)
		}
	}
	return out
}

// meteredBodyMax bounds how much of a model response's body
// meteringTransport tees to read its usage: a usage object sits in at
// most a few KB of a response however large the rest of it, so the
// relay never holds a model's whole answer to price one call.
const meteredBodyMax = 1 << 20

// meteringTransport wraps a RoundTripper, metering and pricing every
// call it carries a run_id for (mesh-specs ADR 022 item 5): the
// vendor it was to, named by matching the request's URL against ups
// (model()'s own, so a provider the account does not relay is never
// guessed at); the response's usage, read as it streams back to the
// session, never slowing or holding it up past meteredBodyMax. A call
// with no run_id, to a provider ups does not name, or whose body the
// relay cannot parse usage out of, meters nothing — never refused for
// it.
type meteringTransport struct {
	next   http.RoundTripper
	ups    map[string]string
	meter  *modelMeter
	prices *pricing.Table
}

func (t *meteringTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	runID := req.Header.Get(RunIDHeader)
	req.Header.Del(RunIDHeader)
	resp, err := t.next.RoundTrip(req)
	if err != nil || resp == nil || runID == "" {
		return resp, err
	}
	provider := providerOfURL(t.ups, req.URL)
	if provider == "" {
		return resp, nil
	}
	encoding := resp.Header.Get("Content-Encoding")
	resp.Body = &usageTee{ReadCloser: resp.Body, max: meteredBodyMax, fire: func(raw []byte) {
		t.record(runID, provider, decodeBody(raw, encoding))
	}}
	return resp, nil
}

func (t *meteringTransport) record(runID, provider string, body []byte) {
	model, usage, ok := parseUsage(provider, body)
	if !ok {
		return
	}
	price, rev, _ := t.prices.Current(model)
	cents := price.Cost(usage.InputTokens, usage.OutputTokens, usage.CacheReadTokens, usage.CacheWriteTokens)
	t.meter.record(MeterRecord{RunID: runID, Provider: provider, Model: model, Usage: usage, Cents: cents, Revision: rev})
}

// providerOfURL is ups' provider whose base URL's host matches u,
// case-insensitively; "" when none does.
func providerOfURL(ups map[string]string, u *url.URL) string {
	for p, base := range ups {
		if bu, err := url.Parse(base); err == nil && bu.Host != "" && strings.EqualFold(bu.Host, u.Host) {
			return p
		}
	}
	return ""
}

// usageTee tees up to max bytes of the ReadCloser it wraps, firing
// once — on the read that first sees EOF, or on Close, whichever
// comes first — with what it held; the bytes it passes through are
// never held back or delayed by it.
type usageTee struct {
	io.ReadCloser
	buf  bytes.Buffer
	max  int
	fire func([]byte)
	done bool
}

func (t *usageTee) Read(p []byte) (int, error) {
	n, err := t.ReadCloser.Read(p)
	if n > 0 && t.buf.Len() < t.max {
		room := t.max - t.buf.Len()
		if room > n {
			room = n
		}
		t.buf.Write(p[:room])
	}
	if err == io.EOF {
		t.fireOnce()
	}
	return n, err
}

func (t *usageTee) Close() error {
	t.fireOnce()
	return t.ReadCloser.Close()
}

func (t *usageTee) fireOnce() {
	if t.done {
		return
	}
	t.done = true
	t.fire(t.buf.Bytes())
}

// decodeBody is body as the relay reads it to parse usage from, by
// its answer's Content-Encoding (gzip or none, VendorError's own
// pair): nil for any other encoding, or a gzip stream that will not
// open, so parseUsage simply finds nothing in it rather than reading
// compressed bytes as JSON.
func decodeBody(body []byte, encoding string) []byte {
	switch strings.ToLower(strings.TrimSpace(encoding)) {
	case "", "identity":
		return body
	case "gzip":
		zr, err := gzip.NewReader(bytes.NewReader(body))
		if err != nil {
			return nil
		}
		raw, _ := io.ReadAll(zr)
		return raw
	default:
		return nil
	}
}

// sseDataLines is body's "data:" lines, each trimmed and decoded, for
// an SSE stream; a blank line or the "[DONE]" sentinel is skipped. nil
// for a body with no such line — a non-streamed answer, one JSON
// object whole.
func sseDataLines(body []byte) [][]byte {
	var out [][]byte
	for _, line := range strings.Split(string(body), "\n") {
		data, ok := strings.CutPrefix(strings.TrimSpace(line), "data:")
		if !ok {
			continue
		}
		data = strings.TrimSpace(data)
		if data == "" || data == "[DONE]" {
			continue
		}
		out = append(out, []byte(data))
	}
	return out
}

// parseUsage is body's model name and usage, by provider: body is
// either one JSON object (a non-streamed answer) or an SSE stream of
// them (sseDataLines). ok is false when the relay found no usage in
// it at all — a provider it does not know how to read, an error
// answer, or a body meteredBodyMax cut short before the usage arrived.
func parseUsage(provider string, body []byte) (model string, usage CallUsage, ok bool) {
	switch provider {
	case "anthropic":
		return parseAnthropicUsage(body)
	case "openai":
		return parseOpenAIUsage(body)
	case "google":
		return parseGoogleUsage(body)
	default:
		return "", CallUsage{}, false
	}
}

// anthUsage is Anthropic's usage object, streamed or not.
type anthUsage struct {
	InputTokens              int64 `json:"input_tokens"`
	OutputTokens             int64 `json:"output_tokens"`
	CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
}

// anthEvent is one Anthropic Messages event: the non-streamed answer
// itself ({"type":"message", "model", "usage"}), or one SSE event of
// a streamed one — message_start, carrying the model and the input
// and cache usage, its own output_tokens still 0; message_delta,
// carrying the final output_tokens alone.
type anthEvent struct {
	Type    string    `json:"type"`
	Model   string    `json:"model"`
	Usage   anthUsage `json:"usage"`
	Message struct {
		Model string    `json:"model"`
		Usage anthUsage `json:"usage"`
	} `json:"message"`
}

func parseAnthropicUsage(body []byte) (model string, usage CallUsage, ok bool) {
	lines := sseDataLines(body)
	if len(lines) == 0 {
		lines = [][]byte{body}
	}
	for _, line := range lines {
		var e anthEvent
		if json.Unmarshal(line, &e) != nil {
			continue
		}
		switch e.Type {
		case "message":
			model = e.Model
			usage = CallUsage{
				InputTokens: e.Usage.InputTokens, OutputTokens: e.Usage.OutputTokens,
				CacheReadTokens: e.Usage.CacheReadInputTokens, CacheWriteTokens: e.Usage.CacheCreationInputTokens,
			}
			ok = true
		case "message_start":
			model = e.Message.Model
			usage.InputTokens = e.Message.Usage.InputTokens
			usage.CacheReadTokens = e.Message.Usage.CacheReadInputTokens
			usage.CacheWriteTokens = e.Message.Usage.CacheCreationInputTokens
			if e.Message.Usage.OutputTokens > 0 {
				usage.OutputTokens = e.Message.Usage.OutputTokens
			}
			ok = true
		case "message_delta":
			if e.Usage.OutputTokens > 0 {
				usage.OutputTokens = e.Usage.OutputTokens
			}
			ok = true
		}
	}
	return model, usage, ok
}

// openaiUsage is OpenAI's usage object, either the Chat Completions
// shape (prompt_tokens/completion_tokens) or the Responses API shape
// (input_tokens/output_tokens Codex itself calls through) — both
// vendor shapes already fold their reasoning tokens into the one
// output total (adr-022 item 5: "Codex reasoning tokens count as
// output"), so usage() adds nothing of its own for them.
type openaiUsage struct {
	PromptTokens        int64 `json:"prompt_tokens"`
	CompletionTokens    int64 `json:"completion_tokens"`
	InputTokens         int64 `json:"input_tokens"`
	OutputTokens        int64 `json:"output_tokens"`
	PromptTokensDetails struct {
		CachedTokens int64 `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
	InputTokensDetails struct {
		CachedTokens int64 `json:"cached_tokens"`
	} `json:"input_tokens_details"`
}

func (u openaiUsage) usage() CallUsage {
	return CallUsage{
		InputTokens:     u.PromptTokens + u.InputTokens,
		OutputTokens:    u.CompletionTokens + u.OutputTokens,
		CacheReadTokens: u.PromptTokensDetails.CachedTokens + u.InputTokensDetails.CachedTokens,
	}
}

// openaiEvent is one OpenAI answer: a Chat Completion or its stream's
// chunk (object "chat.completion"/"chat.completion.chunk", model and
// usage at the top), a Responses API answer not streamed (object
// "response", model and usage at the top), or a Responses API
// stream's "response.completed" event, whose usage sits a level
// deeper, in its own "response".
type openaiEvent struct {
	Model    string      `json:"model"`
	Usage    openaiUsage `json:"usage"`
	Type     string      `json:"type"`
	Response struct {
		Model string      `json:"model"`
		Usage openaiUsage `json:"usage"`
	} `json:"response"`
}

func parseOpenAIUsage(body []byte) (model string, usage CallUsage, ok bool) {
	lines := sseDataLines(body)
	if len(lines) == 0 {
		lines = [][]byte{body}
	}
	for _, line := range lines {
		var e openaiEvent
		if json.Unmarshal(line, &e) != nil {
			continue
		}
		if e.Model != "" {
			model = e.Model
		}
		if e.Type == "response.completed" {
			if e.Response.Model != "" {
				model = e.Response.Model
			}
			usage, ok = e.Response.Usage.usage(), true
			continue
		}
		if u := e.Usage.usage(); u != (CallUsage{}) {
			usage, ok = u, true
		}
	}
	return model, usage, ok
}

// googleUsage is Google's usageMetadata, cumulative per chunk of a
// streamed answer, so the last chunk alone already carries the call's
// final totals; thoughtsTokenCount is Gemini's own reasoning tokens,
// folded into output the same way adr-022 item 5 folds Codex's.
type googleUsage struct {
	PromptTokenCount        int64 `json:"promptTokenCount"`
	CandidatesTokenCount    int64 `json:"candidatesTokenCount"`
	CachedContentTokenCount int64 `json:"cachedContentTokenCount"`
	ThoughtsTokenCount      int64 `json:"thoughtsTokenCount"`
}

func parseGoogleUsage(body []byte) (model string, usage CallUsage, ok bool) {
	lines := sseDataLines(body)
	if len(lines) == 0 {
		lines = [][]byte{body}
	}
	for _, line := range lines {
		var e struct {
			ModelVersion  string      `json:"modelVersion"`
			UsageMetadata googleUsage `json:"usageMetadata"`
		}
		if json.Unmarshal(line, &e) != nil {
			continue
		}
		if e.ModelVersion != "" {
			model = e.ModelVersion
		}
		if e.UsageMetadata != (googleUsage{}) {
			usage = CallUsage{
				InputTokens:     e.UsageMetadata.PromptTokenCount,
				OutputTokens:    e.UsageMetadata.CandidatesTokenCount + e.UsageMetadata.ThoughtsTokenCount,
				CacheReadTokens: e.UsageMetadata.CachedContentTokenCount,
			}
			ok = true
		}
	}
	return model, usage, ok
}

// meteredTransport is model()'s Transport: a.transport() itself,
// unchanged — nil included, so a pinned account's transport keeps its
// own *http.Transport type for a test that asserts it directly — when
// the account meters nothing (a.meter nil, as every account but a
// lease metering one carries); wrapped in a meteringTransport over ups
// when it does.
func (a *sessionAccount) meteredTransport(ups map[string]string) http.RoundTripper {
	if a.meter == nil {
		return a.transport()
	}
	next := a.transport()
	if next == nil {
		next = http.DefaultTransport
	}
	effUps := ups
	if effUps == nil {
		effUps = sessionproxy.DefaultModelUpstreams
	}
	return &meteringTransport{next: next, ups: effUps, meter: a.meter, prices: a.prices}
}
