package meshapi

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// The Mesh v1 node API's shapes (Mesh v1 spec, "Node API" and "The job
// brief"). JSON is snake_case throughout; the field names runsheet ADR
// 079 gave the brief's code (onto, apply, apply_mode, apply_as,
// push_to) are kept. Every shape here has a fixture in testdata, the
// copy of projectmesh-io/api's contracts/v1 this client is held to.

// Capacity is a node's resources: its total, what it cannot offer now,
// or what it has free.
type Capacity struct {
	CPUs  float64 `json:"cpus"`
	MemGB float64 `json:"mem_gb"`
	Slots int     `json:"slots,omitempty"`
}

// Resources are what one job needs.
type Resources struct {
	CPUs  float64 `json:"cpus"`
	MemGB float64 `json:"mem_gb"`
}

// RegisterRequest is POST /v1/nodes: the node as it starts.
type RegisterRequest struct {
	Name      string   `json:"name"`
	Version   string   `json:"version"`
	OS        string   `json:"os"`
	Arch      string   `json:"arch"`
	Harnesses []string `json:"harnesses"`
	Tools     []Tool   `json:"tools"`
	// GPU is the host's first GPU, nvidia-smi's model and total VRAM;
	// nil on a host nvidia-smi does not find a GPU on.
	GPU           *GPU     `json:"gpu,omitempty"`
	CapacityTotal Capacity `json:"capacity_total"`
	// SigningKey is the node's public key its ToolRecords are signed
	// with: "ed25519:<base64 raw key>".
	SigningKey string `json:"signing_key"`
}

// Tool is one toolchain the node found on PATH at register, with the
// version its own command printed ("" when it prints none that can be
// read from it).
type Tool struct {
	Name    string `json:"name"`
	Version string `json:"version,omitempty"`
}

// GPU is one GPU a node's registration reports: the model nvidia-smi
// names and its total VRAM in megabytes.
type GPU struct {
	Model  string `json:"model"`
	VRAMMB int    `json:"vram_mb"`
}

// Node is Mesh's answer to a registration.
type Node struct {
	NodeID string `json:"node_id"`
	// HeartbeatEveryS is how often Mesh wants a heartbeat; 0 leaves the
	// node's default.
	HeartbeatEveryS int `json:"heartbeat_every_s,omitempty"`
}

// ConnectRequest is POST /v1/nodes/{id}/connections: the node's keeper
// offers it to a tenant for a product (runsheet ADR 066). Mesh accepts it
// on creation when the keeper is the estate admin or owns the tenant;
// otherwise it waits as offered.
type ConnectRequest struct {
	Tenant  string `json:"tenant"`
	Product string `json:"product"`
}

// Connection is a node's connection as Mesh answers it: status offered,
// accepted or revoked, and via estate or own when accepted on creation.
// Only an accepted connection lets the node take the product's jobs for
// the tenant.
type Connection struct {
	ConnectionID string `json:"connection_id"`
	NodeID       string `json:"node_id,omitempty"`
	Tenant       string `json:"tenant"`
	Product      string `json:"product"`
	Status       string `json:"status"`
	Via          string `json:"via,omitempty"`
}

// LeaseBeat is one live lease in a heartbeat.
type LeaseBeat struct {
	LeaseID    string    `json:"lease_id"`
	ProgressAt time.Time `json:"progress_at"`
}

// AccountReport is one model account's standing as the node saw it
// (projectmesh-io/api wave 2.2): its limit windows, its overage status,
// and, when the vendor refuses it now, until when. Mesh keeps the
// latest report per account, whichever node sent it, and paces the
// account's jobs by it.
type AccountReport struct {
	AccountRef   string          `json:"account_ref"`
	Windows      []AccountWindow `json:"windows,omitempty"`
	Overage      string          `json:"overage,omitempty"`
	LimitedUntil *time.Time      `json:"limited_until,omitempty"`
}

// AccountWindow is one limit window of an account: five_hour,
// seven_day, …, the percent of it used, and when it resets.
type AccountWindow struct {
	Window   string     `json:"window"`
	UsedPct  int        `json:"used_pct"`
	ResetsAt *time.Time `json:"resets_at,omitempty"`
}

// HeartbeatRequest is POST /v1/nodes/{id}/heartbeat.
type HeartbeatRequest struct {
	Version       string          `json:"version"`
	CapacityTotal Capacity        `json:"capacity_total"`
	Unavailable   Capacity        `json:"unavailable"`
	Leases        []LeaseBeat     `json:"leases"`
	Accounts      []AccountReport `json:"accounts"`
	// Host is the node's own HostProbe's latest cached reading (Mesh v1
	// spec amendment, "A node reports its host's cpu, memory, disk and
	// temperature"): nil before the node has read it once, or with no
	// HostProbe set.
	Host *Host `json:"host,omitempty"`
	// Usage is what each kind's leases have used so far (Mesh v1 spec
	// amendment, "A node reports its per-kind usage samples"): empty
	// before the node has ended a measured lease of any kind.
	Usage []UsageSample `json:"usage,omitempty"`
}

// UsageSample is one kind's leases as the node has measured them
// (internal/nodev1's usage.go): how many ended, run now and ran at
// most at once since the node started, how many of the ended were
// measured, and their CPU (cores) and memory (GiB) peaks' median,
// 95th percentile and highest.
type UsageSample struct {
	Kind      string    `json:"kind"`
	Ended     int       `json:"ended"`
	Running   int       `json:"running"`
	MaxAtOnce int       `json:"max_at_once"`
	Measured  int       `json:"measured"`
	CPUP50    float64   `json:"cpu_p50"`
	CPUP95    float64   `json:"cpu_p95"`
	CPUMax    float64   `json:"cpu_max"`
	MemGBP50  float64   `json:"mem_gb_p50"`
	MemGBP95  float64   `json:"mem_gb_p95"`
	MemGBMax  float64   `json:"mem_gb_max"`
	Since     time.Time `json:"since"`
}

// Host is one reading of the node's own host: its load, memory, CPU
// and memory pressure, package temperature, and disk at the lease and
// cache paths, as internal/nodev1's HostProbe last read it. Each
// pressure, temperature and disk field has its own Has flag; a source
// that could not be read leaves its field zero with its flag false,
// never an error.
type Host struct {
	Load1 float64 `json:"load1"`
	CPUs  int     `json:"cpus"`
	// LoadPerCore is Load1 divided by CPUs (0 when CPUs is 0): Load1 and
	// CPUs are both already on the wire, but a node reading this field
	// does not need to carry CPUs along to make sense of Load1 itself.
	LoadPerCore  float64 `json:"load_per_core"`
	MemAvailable uint64  `json:"mem_available"`

	CPUSomeAvg10   float64 `json:"cpu_some_avg10,omitempty"`
	CPUSomeAvg60   float64 `json:"cpu_some_avg60,omitempty"`
	HasCPUPressure bool    `json:"has_cpu_pressure,omitempty"`

	MemSomeAvg10   float64 `json:"mem_some_avg10,omitempty"`
	MemSomeAvg60   float64 `json:"mem_some_avg60,omitempty"`
	HasMemPressure bool    `json:"has_mem_pressure,omitempty"`

	PackageTempC float64 `json:"package_temp_c,omitempty"`
	HasTemp      bool    `json:"has_temp,omitempty"`

	LeaseDisk DiskReading `json:"lease_disk"`
	CacheDisk DiskReading `json:"cache_disk"`
}

// DiskReading is a disk path's free space and percent used, as
// internal/nodev1's HostProbe last read it. Has is false when the path
// could not be read.
type DiskReading struct {
	FreeBytes   uint64  `json:"free_bytes"`
	PercentUsed float64 `json:"percent_used"`
	Has         bool    `json:"has"`
}

// HeartbeatResponse is what Mesh asks of the node: leases to cancel,
// whether to drain, and how often to renew.
type HeartbeatResponse struct {
	Cancel      []string `json:"cancel"`
	Drain       bool     `json:"drain"`
	RenewEveryS int      `json:"renew_every_s,omitempty"`
}

// DrainRequest is POST /v1/nodes/{id}/drain: drain true stops Mesh
// offering the node anything (its take answers 204, every heartbeat
// answers drain), false lets it take again. A restart does not clear
// it; only drain false does.
type DrainRequest struct {
	Drain  bool   `json:"drain"`
	Reason string `json:"reason,omitempty"`
}

// Drained is a drain's answer.
type Drained struct {
	NodeID      string `json:"node_id"`
	Draining    bool   `json:"draining"`
	DrainReason string `json:"drain_reason,omitempty"`
}

// TakeRequest is POST /v1/take, a long-poll of at most WaitS (≤25) seconds.
// A WaitS of 0 is left out, as contracts/v1/take-waiting sends it: the
// service answers at once either way.
type TakeRequest struct {
	NodeID    string    `json:"node_id"`
	Free      *Capacity `json:"free,omitempty"`
	Harnesses []string  `json:"harnesses"`
	WaitS     int       `json:"wait_s,omitempty"`
	// Reserved is room the node keeps for ReservedKinds alone, beside
	// Free (goal one-assistant-dispatcher-per-org-answers-every-ask P1):
	// Mesh places a queued job of one of those kinds that fits Free and
	// Reserved together first. Both are left out when the node keeps no
	// reserve.
	Reserved      *Capacity `json:"reserved,omitempty"`
	ReservedKinds []string  `json:"reserved_kinds,omitempty"`
	// Routes are the node's harness routes (node.yaml's
	// v1.harness_routes): a job of a routed kind is placed on one of
	// its route's harnesses, the first whose account has room. Left out
	// when the node sets none, so a take is as it always was.
	Routes []TakeRoute `json:"routes,omitempty"`
}

// TakeRoute is one harness route a take carries: the kind (its short
// name, or * for every kind), the tenant or repository (owner/name) it
// is held to, if either, and the harnesses a job it matches may run on
// — one, or both for a route of either. Mesh takes the most specific
// route that matches a job: a repository's, then a tenant's, then one
// for every tenant, and the kind's own before *'s.
type TakeRoute struct {
	Kind      string   `json:"kind"`
	Tenant    string   `json:"tenant,omitempty"`
	Repo      string   `json:"repo,omitempty"`
	Harnesses []string `json:"harnesses"`
}

// Take is a take's answer: a lease and its brief, or Waiting — why no
// job fits the node now — with both nil.
type Take struct {
	Lease   *Lease `json:"lease,omitempty"`
	Brief   *Brief `json:"brief,omitempty"`
	Waiting string `json:"waiting,omitempty"`
}

// Lease is one node's run of a job.
type Lease struct {
	LeaseID     string    `json:"lease_id"`
	JobID       string    `json:"job_id"`
	N           int       `json:"n"`
	ExpiresAt   time.Time `json:"expires_at"`
	RenewEveryS int       `json:"renew_every_s"`
}

// Brief is everything a node needs to run one lease of a job.
type Brief struct {
	JobID          string          `json:"job_id"`
	LeaseID        string          `json:"lease_id"`
	LeaseExpiresAt time.Time       `json:"lease_expires_at"`
	RenewEveryS    int             `json:"renew_every_s"`
	Kind           string          `json:"kind"`
	Product        string          `json:"product"`
	Tenant         string          `json:"tenant"`
	Subject        Subject         `json:"subject"`
	LeaseN         int             `json:"lease_n"`
	Handbacks      int             `json:"handbacks"`
	Harness        BriefHarness    `json:"harness"`
	Guidance       string          `json:"guidance"`
	BriefTool      string          `json:"brief_tool"`
	FinishTool     string          `json:"finish_tool"`
	FinishSchema   json.RawMessage `json:"finish_schema,omitempty"`
	TurnTool       string          `json:"turn_tool,omitempty"`
	// LearningsTool is the product's tool a session hands its learnings
	// to, {learnings:[{lesson, kind, area?}]}: the node's Stop hook asks
	// for them by name, and the node hands the finish's learnings to it
	// when the session did not (projectmesh-io/api ADR 001 amendment,
	// learnings and transcripts). Empty when the kind names none.
	LearningsTool string `json:"learnings_tool,omitempty"`
	// LastTurn is a thread's newest turn when the lease was taken, and
	// SessionRef the session its last lease parked or ended with: a node
	// that holds that session resumes it and starts with the turn
	// (projectmesh-io/api ADR 001 amendment "threads").
	LastTurn         *Turn    `json:"last_turn,omitempty"`
	SessionRef       string   `json:"session_ref,omitempty"`
	Servers          []Server `json:"servers"`
	NodeTools        []string `json:"node_tools"`
	EvidenceRequired []string `json:"evidence_required"`
	// WaivedBy names, per required tool, the finish result's top-level
	// fields that waive its record when present and truthy, as the
	// catalogue wrote it (projectmesh-io/api ADR 001 amendment, evidence
	// waivers): the stop gate does not ask for a tool the finish waives.
	WaivedBy  map[string][]string `json:"waived_by,omitempty"`
	Code      *Code               `json:"code,omitempty"`
	Git       *Git                `json:"git,omitempty"`
	Access    *Access             `json:"access,omitempty"`
	Resources Resources           `json:"resources"`
	Pods      []json.RawMessage   `json:"pods,omitempty"`
	Thread    *Thread             `json:"thread,omitempty"`
	// Dispatcher is a dispatcher kind's job's settings
	// (projectmesh-io/api ADR 001 amendment, assistant dispatcher): its
	// turns of kind ask are asks the node answers, each through a
	// sub-agent of its own (dispatcher.go). Nil for any other job.
	Dispatcher    *BriefDispatcher `json:"dispatcher,omitempty"`
	CredentialRef string           `json:"credential_ref,omitempty"`
	// Pushed are the refs the job's earlier leases pushed, ok, the most
	// recent last; a retried lease's checkout starts from the last.
	Pushed []BriefPushed `json:"pushed,omitempty"`
	// Checkpoint is the job's own newest checkpoint, when Mesh has one for
	// it: a replacement build resumes from it, or carries its facts into a
	// fresh session's prompt when it cannot (checkout.go's
	// resumeCheckpoint, prompt.go's recordOf; goal
	// a-build-session-checkpoints-after-each-push-and-carries-its-generation,
	// item 2). Nil for a job's first lease, or one Mesh never has a
	// checkpoint for.
	Checkpoint *Checkpoint `json:"checkpoint,omitempty"`
	// StopRules are the kind's stop rules, which the node checks over the
	// session's stream, and Transcript the product's location for the
	// session's redacted transcript (stoprules.go). Results is where
	// run_suite's full raw test output goes when the product offers one,
	// the signed record naming its digest alone; nil keeps the output
	// blob posted to Mesh as before.
	StopRules  []StopRule       `json:"stop_rules,omitempty"`
	Transcript *Transcript      `json:"transcript,omitempty"`
	Results    *ResultsLocation `json:"results,omitempty"`
	// Tools are the kind's tool slots and Egress where its session may
	// reach (projectmesh-io/api ADR 001 amendment, tool slots and
	// egress); each nil when the kind declares none, which is not the
	// same as empty.
	Tools  *BriefTools `json:"tools,omitempty"`
	Egress *Egress     `json:"egress,omitempty"`
	// Granted is the lease's effective egress, which Mesh computed once
	// at the take: the kind's baseline hosts narrowed by the tenant's
	// egress policy and widened by the offer's own extra_hosts where
	// that policy allows them (projectmesh-io/api ADR 001 amendment,
	// tenant egress policy; mesh-specs gap 33). The relay enforces
	// Granted, never Egress directly: ApplyGranted folds it into Egress
	// once, as the take is read. Nil from a Mesh that sends none, which
	// leaves Egress the kind's baseline as before.
	Granted *Egress `json:"granted,omitempty"`
	// Registry is the artifact registry the kind's sessions reach
	// through the relay, which serves it on the session's loopback as
	// MESH_REGISTRY (projectmesh-io/api ADR 001 amendment, registry
	// through the relay); nil when the kind names none.
	Registry *Registry `json:"registry,omitempty"`
	// Preconditions are what the offer said must still be true when the
	// job starts (projectmesh-io/api ADR 001 amendment, a job is still
	// needed or ends quietly): the node checks each against the code
	// host before it starts the lease's work, and ends the job
	// no_longer_needed when one no longer holds (ADR-052). Nil when the
	// offer named none.
	Preconditions []Precondition `json:"preconditions,omitempty"`
}

// The precondition types a brief carries.
const (
	// PreconditionRefHead holds while Repo's Ref still points at SHA.
	PreconditionRefHead = "ref_head"
	// PreconditionPRHead holds while the head of Repo's pull request
	// Number is still SHA.
	PreconditionPRHead = "pr_head"
)

// Precondition is one thing that must still be true when a job starts:
// {type: ref_head, repo, ref, sha} or {type: pr_head, repo, number, sha}.
type Precondition struct {
	Type   string `json:"type"`
	Repo   string `json:"repo"`
	Ref    string `json:"ref,omitempty"`
	Number int    `json:"number,omitempty"`
	SHA    string `json:"sha"`
}

// NoLongerNeededRequest is POST /v1/leases/{id}/no-longer-needed: which
// precondition no longer holds, in the node's words.
type NoLongerNeededRequest struct {
	Reason string `json:"reason,omitempty"`
}

// EndNoLongerNeeded is the end of a job whose node found, before it
// started, that a precondition no longer held: no hand-back, no failure.
const EndNoLongerNeeded = "no_longer_needed"

// Registry is a brief's artifact registry: its https origin, serving the
// OCI Distribution API at /v2/ and binaries at /artifacts/.
type Registry struct {
	BaseURL string `json:"base_url"`
}

// BriefTools are the tools a kind's session is served: the required
// ones always, the optional ones when the tenant has filled the slot.
type BriefTools struct {
	Required []SlotTool `json:"required"`
	Optional []SlotTool `json:"optional"`
}

// Where a slot's tool comes from.
const (
	ToolFromProduct    = "product"    // the product's MCP server
	ToolFromMesh       = "mesh"       // a node tool, also in node_tools
	ToolFromConnection = "connection" // a slot an org or project fills
)

// SlotTool is one tool as the session sees it: its name and
// description, whatever serves it.
type SlotTool struct {
	Name        string `json:"name"`
	From        string `json:"from"`
	Description string `json:"description"`
	// Binding is a connection slot's binding, as the take resolved it
	// from the tenant's bindings at Latchkey: the opaque ref the relay
	// reaches Latchkey's proxy for the slot's connection by. "" for a
	// product or mesh tool, and for a connection slot nothing fills
	// (projectmesh-io/api ADR 001 amendment, slot bindings).
	Binding string `json:"binding,omitempty"`
}

// Egress is where a kind's session may reach beyond the relay's git
// route: Hosts by HTTPS (host and SNI, port 443, exact), the products
// whose MCP servers it reaches, and whether it calls a model.
// Registries are URL prefixes (https://api.runsheet.dev/npm/) whose
// every request the relay signs with the lease's session token in the
// DPoP scheme (mesh-specs gap 31); a prefix's host is reached only when
// Hosts names it too, and nil or empty signs nothing.
type Egress struct {
	Hosts      []string `json:"hosts"`
	MCP        []string `json:"mcp"`
	Model      bool     `json:"model"`
	Registries []string `json:"registries,omitempty"`
}

// ApplyGranted makes b's Egress the lease's effective egress: its hosts
// become Granted's, so every reader of Egress.Hosts (the tunnel, the
// relay sidecar, credential injection, interception) enforces what Mesh
// granted for this lease — a repository's extra hosts included — and
// not the kind's baseline alone. MCP, model and registries stay the
// kind's, which no tenant policy narrows or widens yet. Nothing changes
// when either is nil (a kind with no egress keeps it open; a Mesh that
// sends no grant keeps the baseline). Calling it again changes nothing.
func (b *Brief) ApplyGranted() {
	if b == nil || b.Egress == nil || b.Granted == nil {
		return
	}
	hosts := make([]string, len(b.Granted.Hosts))
	copy(hosts, b.Granted.Hosts)
	b.Egress.Hosts = hosts
}

// Subject is what a job is about, in the product's own terms.
type Subject struct {
	Type string `json:"type"`
	ID   string `json:"id"`
}

// BriefHarness is the harness a job runs on, its model policy and budget.
type BriefHarness struct {
	Name   string      `json:"name"`
	Model  ModelPolicy `json:"model"`
	Budget Budget      `json:"budget"`
}

// ModelPolicy is the kind's model: its default, the escalation ladder,
// what escalates (red, conflict, stall, asked) and the ceiling.
type ModelPolicy struct {
	Default  string   `json:"default"`
	Escalate []string `json:"escalate"`
	On       []string `json:"on"`
	Max      string   `json:"max"`
}

// Budget caps a session.
type Budget struct {
	USD     float64 `json:"usd"`
	Minutes int     `json:"minutes"`
	Turns   int     `json:"turns"`
}

// Server is one product MCP server the session reaches through the
// node's sessionproxy.
type Server struct {
	Name string `json:"name"`
	URL  string `json:"url"`
}

// Code is the brief's code inputs (runsheet ADR 079's names).
type Code struct {
	Repo      Repo     `json:"repo"`
	BaseRef   string   `json:"base_ref"`
	BaseSHA   string   `json:"base_sha"`
	Onto      *Onto    `json:"onto,omitempty"`
	Apply     []Apply  `json:"apply,omitempty"`
	ApplyMode string   `json:"apply_mode,omitempty"`
	ApplyAs   *ApplyAs `json:"apply_as,omitempty"`
	PushTo    string   `json:"push_to,omitempty"`
}

// Repo names a repository on its host.
type Repo struct {
	Host     string `json:"host"`
	FullName string `json:"full_name"`
}

// Onto is the commit a job's changes are applied onto.
type Onto struct {
	Ref string `json:"ref"`
	SHA string `json:"sha"`
}

// Apply is one change to apply.
type Apply struct {
	SHA  string `json:"sha"`
	Ref  string `json:"ref"`
	Base string `json:"base"`
}

// ApplyAs is the identity and date applied commits carry.
type ApplyAs struct {
	Name  string `json:"name"`
	Email string `json:"email"`
	Date  string `json:"date"`
}

// Git is the job's git policy, opaque to Mesh and enforced by the
// node's relay. Vendor and BaseURL name the git vendor the job reaches
// (Mesh v1 spec, "Many git vendors"): GitHub at Host when empty.
type Git struct {
	Host         string         `json:"host"`
	Vendor       string         `json:"vendor,omitempty"`
	BaseURL      string         `json:"base_url,omitempty"`
	Repo         string         `json:"repo"`
	Access       string         `json:"access"`
	ReadRepos    []string       `json:"read_repos,omitempty"`
	Push         []PushRule     `json:"push,omitempty"`
	AlsoCheckout []AlsoCheckout `json:"also_checkout,omitempty"`
}

// AlsoCheckout is a sibling repository a validate job's brief wants
// fetched read-only at its own pinned candidate sha, into a directory
// beside the job's own workspace, never through the session: a
// validation that checks its partner repository's state at the same
// candidate names it this way rather than as a read_repos entry, which
// names a repository the session itself may fetch, on no pin.
type AlsoCheckout struct {
	Repo string `json:"repo"`
	SHA  string `json:"sha"`
}

// PushRule is one ref a push may touch: an exact ref or a prefix
// ending "/*". FastForwardOnly is true when absent: the relay refuses a
// force push unless the rule says false.
type PushRule struct {
	Ref             string `json:"ref"`
	CreateOnly      bool   `json:"create_only"`
	FastForwardOnly *bool  `json:"fast_forward_only,omitempty"`
}

// Pin is the one exact, create-only ref g's push rules grant a push to —
// "" when they grant none, or more than one (adr-050, porting
// gateway.JobBrief.Pin's algorithm from the v0 node to the v1 wire shape).
// A prefix rule, ending "/*", never qualifies: it names a family of refs,
// not the one the lease's final head is pinned to.
func (g *Git) Pin() string {
	if g == nil {
		return ""
	}
	pin := ""
	for _, r := range g.Push {
		if !r.CreateOnly || strings.HasSuffix(r.Ref, "*") {
			continue
		}
		if pin != "" {
			return ""
		}
		pin = r.Ref
	}
	return pin
}

// Access is what a job may reach. Secrets, Mint and Federation are the
// credentials the product carried from its offer (projectmesh-io/api ADR
// 001 amendment "carried access"; mesh-specs gaps 28 and 32): opaque refs
// Latchkey resolves for the lease's relay, never a value. Each is nil
// when the offer named none.
type Access struct {
	Repo  bool        `json:"repo"`
	API   []APIAccess `json:"api,omitempty"`
	MCP   []string    `json:"mcp"`
	Model bool        `json:"model"`
	// Secrets are Latchkey Secret refs the relay injects (latchkey ADR
	// 031).
	Secrets []string `json:"secrets,omitempty"`
	// Mint are scoped connections the relay is minted a child of for the
	// lease (latchkey ADR 027 §9).
	Mint []MintGrant `json:"mint,omitempty"`
	// Federation are FederationTarget refs (latchkey ADR 031 §3, gap 32).
	Federation []FederationRef `json:"federation,omitempty"`
	// MacSigning are Latchkey Secret refs a mobile_build lease's own
	// mac-signing material is asked on — the signing certificate, its
	// password, the mobile provisioning profile and the lease's own
	// temporary keychain's password (nodev1/macsigning.go,
	// MacSigningRefs) — written once under the lease's own directory for
	// its session's own build tools, never injected into a request as
	// Secrets is.
	MacSigning []string `json:"mac_signing,omitempty"`
}

// MintGrant is one entry of access.mint: a connection the lease's relay
// may be minted a scoped child of, what the child may hold, and its
// longest life in seconds (0: Latchkey's bound). Latchkey reads the
// scope from the job itself; the relay names only the connection.
type MintGrant struct {
	ConnectionRef string   `json:"connection_ref"`
	Permissions   []string `json:"permissions,omitempty"`
	Resources     []string `json:"resources,omitempty"`
	TTL           int64    `json:"ttl,omitempty"`
}

// FederationRef is one entry of access.federation: a FederationTarget's
// ref and the purpose it is minted for ("" is the kind's name).
type FederationRef struct {
	Ref     string `json:"ref"`
	Purpose string `json:"purpose,omitempty"`
}

// UnmarshalJSON reads either form Mesh answers: the bare ref, or
// {ref, purpose?}.
func (f *FederationRef) UnmarshalJSON(b []byte) error {
	var ref string
	if json.Unmarshal(b, &ref) == nil {
		*f = FederationRef{Ref: ref}
		return nil
	}
	type plain FederationRef
	var p plain
	if err := json.Unmarshal(b, &p); err != nil {
		return fmt.Errorf("a federation entry is a ref or {ref, purpose?}: %w", err)
	}
	*f = FederationRef(p)
	return nil
}

// APIAccess is one vendor API the job may call through Latchkey's proxy.
type APIAccess struct {
	Vendor  string   `json:"vendor"`
	Methods []string `json:"methods"`
	Paths   []string `json:"paths"`
}

// Turn is a job's turn by its ids alone, with its kind and who it is
// from (projectmesh-io/api ADR 001 amendment, threads: "Turns into any
// live job"): content-free, they say how the node puts the turn to its
// session. A Mesh before them sends neither: a turn from the product.
type Turn struct {
	TurnID string `json:"turn_id"`
	Seq    int64  `json:"seq"`
	Kind   string `json:"kind,omitempty"`
	From   string `json:"from,omitempty"`
}

// A turn's kinds: a turn the session answers, the platform's advisory
// nudge, and an interrupt that stops the session's turn in flight first.
const (
	TurnKindTurn      = "turn"
	TurnKindNudge     = "nudge"
	TurnKindInterrupt = "interrupt"
)

// Who a turn is from: the product, or a person through it.
const (
	TurnFromProduct = "product"
	TurnFromPerson  = "person"
)

// BriefDispatcher is a dispatcher job's settings: the kinds it answers
// asks of, how many sub-agents run at once, how long a thread's
// sub-agent waits for a follow-up, and AckedThrough, the seq at or below
// which every ask of the job is finished — a new lease's turns_seen
// starts there, and its renewals bring every ask above it not yet
// finished.
type BriefDispatcher struct {
	Serves       []string `json:"serves"`
	Cap          int      `json:"cap"`
	ThreadIdleS  int      `json:"thread_idle_s"`
	AckedThrough int64    `json:"acked_through"`
}

// TurnKindAsk is a dispatcher job's turn: an ask, whose turn_id is the
// ask's Mesh id (projectmesh-io/api ADR 001 amendment, assistant
// dispatcher).
const TurnKindAsk = "ask"

// How an ask ends (POST /v1/leases/{id}/asks/{ask}/finish): its
// sub-agent answered it, handed it back for the product to answer
// another way, or failed.
const (
	AskEndAnswered   = "answered"
	AskEndHandedBack = "handed_back"
	AskEndFailed     = "failed"
)

// AskFinishRequest is POST /v1/leases/{id}/asks/{ask}/finish's body.
type AskFinishRequest struct {
	End    string          `json:"end"`
	Result json.RawMessage `json:"result,omitempty"`
}

// AskFinished is its answer.
type AskFinished struct {
	AskID         string    `json:"ask_id"`
	DispatcherJob string    `json:"dispatcher_job"`
	Seq           int64     `json:"seq"`
	End           string    `json:"end"`
	EndedAt       time.Time `json:"ended_at"`
}

// Thread is a thread job's timing.
type Thread struct {
	ParkAfterS int `json:"park_after_s"`
	IdleCloseS int `json:"idle_close_s"`
}

// RenewRequest is POST /v1/leases/{id}/renew's body. TurnsSeen is, for
// a thread's lease, the newest seq at or below which its session has
// every turn: Mesh acks those and answers the ones above. MessagesSeen
// is every lease's own: the newest seq at or below which its session
// has every queued message, turns and messages acked apart from one
// another.
type RenewRequest struct {
	TurnsSeen    *int64 `json:"turns_seen,omitempty"`
	MessagesSeen *int64 `json:"messages_seen,omitempty"`
}

// RenewResponse is POST /v1/leases/{id}/renew's answer. Turns are the
// thread's turns above the renewal's turns_seen, oldest first, and
// TurnsThrough the seq Mesh looked through: once the session has every
// one of Turns, the lease has the thread through TurnsThrough. Messages
// and MessagesThrough are the same backstop for a queued message the
// event stream missed, every lease's own rather than a thread's alone.
type RenewResponse struct {
	LeaseID         string         `json:"lease_id"`
	ExpiresAt       time.Time      `json:"expires_at"`
	RenewEveryS     int            `json:"renew_every_s"`
	Turns           []Turn         `json:"turns,omitempty"`
	TurnsThrough    int64          `json:"turns_through,omitempty"`
	Messages        []MessageEvent `json:"messages,omitempty"`
	MessagesThrough int64          `json:"messages_through,omitempty"`
}

// SessionRequest is POST /v1/leases/{id}/session: the thumbprint of the
// P-256 key the session's tokens are bound to.
type SessionRequest struct {
	JKT string `json:"jkt"`
}

// SessionCredential is Mesh's answer, once: the Latchkey session it
// opened as attester and its request credential (lksr_…), which the
// node trades at RequestURL for DPoP-bound mesh-session tokens. String
// never prints the credential.
type SessionCredential struct {
	SessionID    string    `json:"session_id"`
	RequestURL   string    `json:"request_url"`
	RequestToken string    `json:"request_token"`
	ExpiresAt    time.Time `json:"expires_at"`
}

func (s *SessionCredential) String() string {
	if s == nil {
		return "no session"
	}
	return "session " + s.SessionID
}

// Evidence (Mesh v1 spec, "Evidence signing"): each node tool signs
// its own ToolRecord, an in-toto statement (ToolPredicateType) in a DSSE
// envelope, before the model sees its output. The evidence id is
// "sha256:" and the hex SHA-256 of the statement's bytes.
const (
	// ToolPredicateType is a ToolRecord statement's predicate type.
	ToolPredicateType = "https://projectmesh.io/attest/tool/v1"
	// SigningSigstore is a record signed keylessly: a Fulcio certificate
	// for the lease's mesh-session identity, the signature in Rekor.
	SigningSigstore = "sigstore"
	// SigningNode is a record signed by the node's own ed25519 key, when
	// Fulcio or Rekor could not be used.
	SigningNode = "node"
	// NoteNodeSigned is how Mesh marks a node-signed record.
	NoteNodeSigned = "node-signed, unverified identity"
)

// EvidencePost is one signed ToolRecord as the node posts it: the DSSE
// envelope of its statement, how it was signed, Rekor's entry for a
// sigstore signature, and why a node-signed one is not sigstore's.
type EvidencePost struct {
	Signing          string          `json:"signing"`
	Envelope         json.RawMessage `json:"envelope"`
	RekorEntry       json.RawMessage `json:"rekor_entry,omitempty"`
	UnverifiedReason string          `json:"unverified_reason,omitempty"`
}

// EvidenceRequest is POST /v1/leases/{id}/evidence.
type EvidenceRequest struct {
	Records []EvidencePost `json:"records"`
}

// EvidenceResponse names the evidence ids Mesh gave the records, in
// order: each its statement's digest.
type EvidenceResponse struct {
	IDs []string `json:"ids"`
}

// EvidenceRecord is one record as a product reads it (GET
// /v1/evidence/{digest}).
type EvidenceRecord struct {
	ID               string          `json:"id"`
	JobID            string          `json:"job_id"`
	LeaseID          string          `json:"lease_id"`
	LeaseN           int             `json:"lease_n"`
	Tool             string          `json:"tool"`
	Exit             int             `json:"exit"`
	Summary          string          `json:"summary"`
	InputDigest      string          `json:"input_digest"`
	OutputDigest     string          `json:"output_digest,omitempty"`
	StartedAt        time.Time       `json:"started_at"`
	EndedAt          time.Time       `json:"ended_at"`
	Signing          string          `json:"signing"`
	Note             string          `json:"note,omitempty"`
	UnverifiedReason string          `json:"unverified_reason,omitempty"`
	Envelope         json.RawMessage `json:"envelope"`
	RekorEntry       json.RawMessage `json:"rekor_entry,omitempty"`
	RecordedAt       time.Time       `json:"recorded_at"`
}

// BlobPut is PUT /v1/blobs/{digest}'s answer.
type BlobPut struct {
	Digest string `json:"digest"`
	Size   int64  `json:"size"`
}

// AccessRecord is one access the node's relay answered for a lease.
type AccessRecord struct {
	Kind    string   `json:"kind"` // git, api or mcp
	Repo    string   `json:"repo,omitempty"`
	Vendor  string   `json:"vendor,omitempty"`
	Service string   `json:"service,omitempty"`
	Method  string   `json:"method,omitempty"`
	Path    string   `json:"path,omitempty"`
	Refs    []string `json:"refs,omitempty"`
	// Pushed are a push's ref updates and the commit each names after
	// it (git receive-pack only).
	Pushed  []PushedRef `json:"pushed,omitempty"`
	Outcome string      `json:"outcome"`
	Reason  string      `json:"reason,omitempty"`
	Bytes   int64       `json:"bytes"`
	At      time.Time   `json:"at"`
}

// SecurityRequest is what a lease's relay saw, for Tripline: POST
// /v1/leases/{id}/security (projectmesh-io/api ADR 001 amendment,
// security events).
type SecurityRequest struct {
	Reports []SecurityReport `json:"reports"`
}

// SecurityReport is one thing a lease's relay saw, content-free: never a
// URL, path, header, body, match or token.
type SecurityReport struct {
	// Type is egress, dlp, fingerprint or sandbox (Report*).
	Type string `json:"type"`
	// Host is the destination's bare hostname or IP address; an egress
	// report names one.
	Host  string `json:"host,omitempty"`
	Bytes int64  `json:"bytes,omitempty"`
	// Verdict is allow, deny or redact (Verdict*).
	Verdict string `json:"verdict"`
	// Rule names the rule that gave the verdict: at most 64 of
	// [a-z0-9_.:/-].
	Rule string     `json:"rule,omitempty"`
	At   *time.Time `json:"at,omitempty"`
}

// A SecurityReport's types and verdicts.
const (
	ReportEgress      = "egress"
	ReportDLP         = "dlp"
	ReportFingerprint = "fingerprint"
	ReportSandbox     = "sandbox"
	VerdictAllow      = "allow"
	VerdictDeny       = "deny"
	VerdictRedact     = "redact"
)

// MaxSecurityReports bounds one post.
const MaxSecurityReports = 100

// MaxAccessPost bounds one post of AccessRecords: Mesh refuses more.
const MaxAccessPost = 500

// SecurityAccepted is Mesh's answer: how many it took, and whether it
// forwards them (false while Tripline is not configured).
type SecurityAccepted struct {
	JobID     string `json:"job_id"`
	LeaseID   string `json:"lease_id"`
	Accepted  int    `json:"accepted"`
	Forwarded bool   `json:"forwarded"`
}

// PushedRef is one ref a push updated and the commit it names now.
type PushedRef struct {
	Ref string `json:"ref"`
	SHA string `json:"sha"`
}

// BriefPushed is one ref an earlier lease of the job pushed, ok, at its
// latest commit: the brief's pushed (projectmesh-io/api #33), the most
// recent last.
type BriefPushed struct {
	Ref    string `json:"ref"`
	SHA    string `json:"sha"`
	LeaseN int    `json:"lease_n"`
}

// AccessRequest is POST /v1/leases/{id}/access.
type AccessRequest struct {
	Records []AccessRecord `json:"records"`
}

// ModelUsage is what a lease spent on one model (projectmesh-io/api
// contracts/v1/lease-usage.json): tokens_input counts every input token,
// cached ones included; cost_list_cents is the session's spend at list
// price, and cost_actual_cents what the account was charged for it —
// the list price on an api-key account, nothing on a subscription.
type ModelUsage struct {
	Model            string `json:"model"`
	TokensInput      int64  `json:"tokens_input"`
	TokensOutput     int64  `json:"tokens_output"`
	TokensCacheRead  int64  `json:"tokens_cache_read"`
	TokensCacheWrite int64  `json:"tokens_cache_write"`
	CostListCents    int64  `json:"cost_list_cents"`
	CostActualCents  int64  `json:"cost_actual_cents"`
	Turns            int64  `json:"turns"`
}

// UsageRequest is POST /v1/leases/{id}/usage, runsheet ADR 078's
// JobUsage as projectmesh-io/api copied it: the lease's spend so far,
// summed and by model, and the escalations its session took, in order.
// Each report is the lease's whole usage so far and replaces its last
// one at Mesh. AccountRef is the account the node ran the session on;
// Mesh books the one its take picked whatever the node names.
type UsageRequest struct {
	Harness string `json:"harness"`
	// Provider is the model provider the session ran on: its account's
	// vendor, else the harness's own (anthropic, openai). Left out for a
	// Mesh that does not take it yet (Runtime.postUsage).
	Provider         string       `json:"provider,omitempty"`
	Model            string       `json:"model"`
	AccountRef       string       `json:"account_ref"`
	TokensInput      int64        `json:"tokens_input"`
	TokensOutput     int64        `json:"tokens_output"`
	TokensCacheRead  int64        `json:"tokens_cache_read"`
	TokensCacheWrite int64        `json:"tokens_cache_write"`
	CostListCents    int64        `json:"cost_list_cents"`
	CostActualCents  int64        `json:"cost_actual_cents"`
	DurationMS       int64        `json:"duration_ms"`
	Turns            int64        `json:"turns"`
	Models           []ModelUsage `json:"models"`
	Escalations      []Escalation `json:"escalations"`
	// Counts are the lease's content-free counts (stoprules.go).
	Counts
}

// Escalation is one step up a kind's model ladder in a lease's session:
// from one model to the next, on a trigger (red, conflict, stall,
// asked), at a time — null in JSON when unknown. Failed, when set, is
// why the session did not take the step and stayed on From: the node
// keeps it in its log, and Mesh hears only the steps taken.
type Escalation struct {
	From   string    `json:"from"`
	To     string    `json:"to"`
	On     string    `json:"on"`
	Reason string    `json:"reason"`
	At     time.Time `json:"-"`
	Failed string    `json:"-"`
}

// escalationJSON is Escalation on the wire: at is null when unknown.
type escalationJSON struct {
	From   string     `json:"from"`
	To     string     `json:"to"`
	On     string     `json:"on"`
	Reason string     `json:"reason"`
	At     *time.Time `json:"at"`
}

// MarshalJSON writes at as null when it is the zero time.
func (e Escalation) MarshalJSON() ([]byte, error) {
	w := escalationJSON{From: e.From, To: e.To, On: e.On, Reason: e.Reason}
	if !e.At.IsZero() {
		at := e.At.UTC()
		w.At = &at
	}
	return json.Marshal(w)
}

// UnmarshalJSON reads a null at as the zero time.
func (e *Escalation) UnmarshalJSON(b []byte) error {
	var w escalationJSON
	if err := json.Unmarshal(b, &w); err != nil {
		return err
	}
	*e = Escalation{From: w.From, To: w.To, On: w.On, Reason: w.Reason}
	if w.At != nil {
		e.At = *w.At
	}
	return nil
}

// FinishRequest is POST /v1/leases/{id}/finish: the product's opaque
// result and the session's ref, for a later resume, and the lease's own
// provenance — the harness it ran on and that harness's own version, the
// model it ended on, the route that placed it there (empty when no route
// named one), this node's mesh-cli version, the image its pod ran on
// (empty when the lease ran unsandboxed) and the node tools its brief
// named (goal a-mesh-job-reports-its-harness-model-and-route-at-finish).
// Generation is the lease's own take-count (Brief.LeaseN): a finish
// behind the lease's current generation is another session's, already
// superseded, and Mesh refuses it stale_generation (GenerationRefused)
// rather than take it over a later lease's own finish.
type FinishRequest struct {
	Result         json.RawMessage `json:"result"`
	SessionRef     string          `json:"session_ref,omitempty"`
	Evidence       []string        `json:"evidence,omitempty"`
	Harness        string          `json:"harness,omitempty"`
	HarnessVersion string          `json:"harness_version,omitempty"`
	Model          string          `json:"model,omitempty"`
	Route          string          `json:"route,omitempty"`
	MeshCLIVersion string          `json:"mesh_cli_version,omitempty"`
	ImageDigest    string          `json:"image_digest,omitempty"`
	Tools          []string        `json:"tools,omitempty"`
	Generation     int             `json:"generation,omitempty"`
}

// CheckpointRequest is POST /v1/leases/{id}/checkpoints: a build
// session's own checkpoint after a push it made — the head it pushed,
// the ref it pushed to, the session that pushed it, the harness it ran
// on (goal a-build-session-checkpoints-after-each-push-and-carries-its-generation,
// item 2 — the same name Brief.Harness.Name and FinishRequest.Harness
// use), and the lease's own generation (Brief.LeaseN), so a checkpoint
// from a generation the node no longer holds is refused
// stale_generation rather than accepted over a later lease's.
type CheckpointRequest struct {
	Head       string `json:"head"`
	WorkRef    string `json:"work_ref"`
	SessionRef string `json:"session_ref,omitempty"`
	Adapter    string `json:"adapter,omitempty"`
	Generation int    `json:"generation"`
}

// Checkpoint is a job's own newest checkpoint (CheckpointRequest, above)
// as Mesh hands it back on a replacement lease: the head and ref an
// earlier lease's session last pushed, the session it pushed from, and
// the harness that session ran on. A replacement build's checkout moves
// onto WorkRef without ever checking out the base first (checkout.go's
// resumeCheckpoint), and its session resumes SessionRef too, but only
// when Adapter still names the harness this lease itself runs on —
// a session's --resume is harness-specific, so a lease that would run a
// different harness than the one that made the checkpoint starts fresh
// instead (goal
// a-build-session-checkpoints-after-each-push-and-carries-its-generation,
// item 2).
type Checkpoint struct {
	Head       string `json:"head"`
	WorkRef    string `json:"work_ref"`
	SessionRef string `json:"session_ref,omitempty"`
	Adapter    string `json:"adapter,omitempty"`
}

// FailRequest is POST /v1/leases/{id}/fail: a work failure, which ends
// the job, or a product, platform or infrastructure failure, which Mesh
// takes as a hand-back.
type FailRequest struct {
	Cause  string `json:"cause"`
	Reason string `json:"reason"`
	// ExitCode is the killed step's exit code (137, 143) when the cause
	// is a hand-back's (mesh-specs gap 14); 0 sends none.
	ExitCode int `json:"exit_code,omitempty"`
}

// HandBackRequest is POST /v1/leases/{id}/hand-back: the lease ends and
// the job is offered again, keeping its place.
type HandBackRequest struct {
	Cause      string `json:"cause"`
	Reason     string `json:"reason"`
	SessionRef string `json:"session_ref,omitempty"`
	ExitCode   int    `json:"exit_code,omitempty"`
	// Account is an account_refused hand-back's account and what its
	// vendor answered (projectmesh-io/api ADR 001 amendment, account
	// failover).
	Account *RefusedAccount `json:"account,omitempty"`
}

// RefusedAccount is the model account a vendor refused, and its answer:
// the status (401 or 403) and the vendor's error type and message,
// bounded and redacted of the lease's values.
type RefusedAccount struct {
	AccountRef   string `json:"account_ref,omitempty"`
	Vendor       string `json:"vendor,omitempty"`
	Status       int    `json:"status,omitempty"`
	ErrorType    string `json:"error_type,omitempty"`
	ErrorMessage string `json:"error_message,omitempty"`
}

// JobState is the answer of every route that ends a lease: the job's
// status after it.
type JobState struct {
	JobID     string `json:"job_id"`
	Status    string `json:"status"`
	End       string `json:"end,omitempty"`
	Handbacks int    `json:"handbacks"`
}

// The causes a lease ends with (Mesh v1 spec, "Job and Lease").
const (
	CauseWork        = "work"
	CauseCannotRun   = "cannot_run"
	CausePodKilled   = "pod_killed"
	CauseStalled     = "stalled"
	CauseNodeUpdate  = "node_update"
	CauseNodeRestart = "node_restart"
	CausePanic       = "panic"
	CauseRevoked     = "revoked"
	CauseParked      = "parked"
	// CauseProduct, CausePlatform and CauseInfrastructure are failures
	// that are not the work's own: Mesh counts them as hand-backs, which
	// feed the kind breaker and re-offer the job (Mesh v1 spec, "Job and
	// Lease").
	CauseProduct        = "product"
	CausePlatform       = "platform"
	CauseInfrastructure = "infrastructure"
	// CauseNoFinish, CauseCredentialTimeout and CauseToolUnavailable are
	// infrastructure's classes (projectmesh-io/api ADR 001 amendment,
	// finish enforcement; mesh-specs gaps 1 and 14): a session that ended
	// without its finish tool and whose last message did not fit the
	// kind's finish_schema, a credential not had in time, and a tool that
	// would not serve. Each is a hand-back, never a red verdict.
	CauseNoFinish          = "no_finish"
	CauseCredentialTimeout = "credential_timeout"
	CauseToolUnavailable   = "tool_unavailable"
	// CauseCancelled is a node stopping on Mesh's cancel: the job then
	// ends cancelled (projectmesh-io/api wave 1.5).
	CauseCancelled = "cancelled"
	// CauseAccountRefused is the lease's model account refused by its
	// vendor (401 or 403): Mesh does not count it against the job, cools
	// the account down and offers the job again on another (ADR-048).
	CauseAccountRefused = "account_refused"
	// CauseModelRateLimited is a lease whose model account its vendor
	// limits now: Mesh offers the job again once an account has room.
	CauseModelRateLimited = "model_rate_limited"
	// CauseEgressDied was the node's own name for the lease's egress
	// process — its own process group, outside the node's and the
	// pod's — ending on its own while the lease was still live. Mesh
	// never took it (422: it is in no hand-back enum of projectmesh-io/
	// api), so the node hands that death back pod_killed, the process
	// named in the reason (ADR-044 amendment, 2026-11-16). It stays only
	// so an actor.json an older node wrote with it can be read and
	// reported as MeshCause has it; the node never sends it.
	CauseEgressDied = "egress_died"
)

// HandBackCauses are the causes Mesh takes on a hand-back. It mirrors
// projectmesh-io/api's service/meshgen/models_gen.go HandBackCause
// (generated from its loom schema) less "expired", which only Mesh
// itself sets: server/leases.go's handBack refuses anything else 422.
var HandBackCauses = []string{
	CauseCannotRun, CausePodKilled, CauseStalled, CauseNodeUpdate, CauseNodeRestart,
	CausePanic, CauseRevoked, CauseParked, CauseProduct, CausePlatform, CauseInfrastructure,
	CauseCancelled, CauseNoFinish, CauseCredentialTimeout, CauseToolUnavailable,
	CauseAccountRefused, CauseModelRateLimited,
}

// FailCauses are the causes Mesh takes on a fail: work and the two
// terminal causes, or any hand-back cause, which Mesh then takes as a
// hand-back (projectmesh-io/api server/leases.go fail and
// service/aggregates Terminal).
var FailCauses = append([]string{CauseWork, CauseStoppedByRule, CauseCredentialExposed}, HandBackCauses...)

// MeshCause is the cause Mesh takes for one the node may hold from
// before Mesh's set was checked: egress_died, read back from an older
// node's actor.json, is pod_killed; every other cause is itself.
func MeshCause(cause string) string {
	if cause == CauseEgressDied {
		return CausePodKilled
	}
	return cause
}
