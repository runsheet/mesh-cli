package node

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"projectmesh.io/mesh-cli/internal/harness"
)

func writeNodeYAML(t *testing.T, body string) {
	t.Helper()
	path, err := ConfigPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// The Latchkey issuer and client `mesh node login` records live in
// node.yaml beside the registration — and are written before there is
// one, because the credential is what `mesh node register` runs on.
func TestSaveLatchkeyBeforeAndAfterRegistration(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	if err := SaveLatchkey("https://auth.test", "client-1"); err != nil {
		t.Fatal(err)
	}
	set, err := LoadSettings()
	if err != nil {
		t.Fatal(err)
	}
	if set.Latchkey != "https://auth.test" || set.LatchkeyClient != "client-1" {
		t.Fatalf("settings before registration: %+v", set)
	}
	// an unregistered machine still reads as unregistered
	if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), "not registered") {
		t.Fatalf("LoadConfig on a settings-only file: %v", err)
	}

	// registering keeps them (`mesh node register` carries them over)
	cfg := &Config{Slug: "mini", Name: "mini", Capacity: Fixed(1), Orgs: []string{"acme"},
		Latchkey: set.Latchkey, LatchkeyClient: set.LatchkeyClient}
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Latchkey != "https://auth.test" || loaded.LatchkeyClient != "client-1" {
		t.Fatalf("after registration: %+v", loaded)
	}

	// and a later login that changes the client keeps the registration
	if err := SaveLatchkey("https://auth.test", "client-2"); err != nil {
		t.Fatal(err)
	}
	loaded, err = LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if loaded.LatchkeyClient != "client-2" || loaded.Slug != "mini" || loaded.Capacity != Fixed(1) {
		t.Fatalf("a re-login must keep the registration: %+v", loaded)
	}
}

// `mesh node login` changes latchkey and latchkey_client and nothing
// else: a v1 node's node.yaml, whose sections the v0 Config does not
// know, keeps every one of them, its order and its comments. On dl360
// on 2026-11-16 a login dropped `v1:` and `cache:` and wrote a
// top-level `capacity: 0`.
func TestSaveLatchkeyKeepsEverythingElse(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	before := `# dl360's node
latchkey: https://latchkey.old
v1:
  capacity: {cpus: 80, mem_gb: 200, slots: 0}
  supervisor: cancel
cache:
  max_gb: 250
  min_free_gb: 60
sandbox:
  limits:
    memory: 64g
sigstore:
  fulcio: https://fulcio.example
host:
  memory_floor: 10%
`
	writeNodeYAML(t, before)
	if err := SaveLatchkey("https://auth.anythink.io", "client-9"); err != nil {
		t.Fatal(err)
	}
	path, _ := ConfigPath()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var was, now map[string]any
	if err := yaml.Unmarshal([]byte(before), &was); err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal(got, &now); err != nil {
		t.Fatalf("%v\n%s", err, got)
	}
	was["latchkey"], was["latchkey_client"] = "https://auth.anythink.io", "client-9"
	if !reflect.DeepEqual(was, now) {
		t.Fatalf("node.yaml after login:\n%s\nwant only latchkey and latchkey_client changed from:\n%s", got, before)
	}
	if _, ok := now["capacity"]; ok {
		t.Fatalf("login wrote a top-level capacity:\n%s", got)
	}
	if !strings.HasPrefix(string(got), "# dl360's node\n") {
		t.Fatalf("the comment went:\n%s", got)
	}
	// the keys stay where they stood: latchkey first, the new client last
	if i, j := strings.Index(string(got), "latchkey:"), strings.Index(string(got), "v1:"); i < 0 || i > j {
		t.Fatalf("latchkey moved:\n%s", got)
	}

	// the same login again leaves the file as it is, byte for byte
	info, _ := os.Stat(path)
	if err := SaveLatchkey("https://auth.anythink.io", "client-9"); err != nil {
		t.Fatal(err)
	}
	again, _ := os.ReadFile(path)
	info2, _ := os.Stat(path)
	if string(again) != string(got) || !info2.ModTime().Equal(info.ModTime()) {
		t.Fatalf("a no-op login rewrote node.yaml:\n%s", again)
	}
}

// A file with a registration but no slug is still the older complaint.
func TestLoadConfigIncomplete(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cfg := &Config{Name: "mini", Capacity: Fixed(1)}
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), "incomplete") {
		t.Fatalf("err = %v, want the incomplete complaint", err)
	}
}

// A plain `capacity: N` is the fixed capacity it always was — min = max
// = N — and saves back as the same plain number.
func TestCapacityPlainNumberRoundTrips(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	const file = "gateway: https://api.test/graphql\nslug: mini\nname: mini\ncapacity: 3\n"
	writeNodeYAML(t, file)
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Capacity != (Capacity{Min: 3, Max: 3}) || cfg.Capacity.IsRange() {
		t.Fatalf("capacity: 3 loaded as %+v, want min=max=3", cfg.Capacity)
	}
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}
	path, _ := ConfigPath()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != file {
		t.Fatalf("saved back as\n%s\nwant\n%s", data, file)
	}
}

// `capacity: {min, max}` is a range, and saves back as one.
func TestCapacityRange(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	writeNodeYAML(t, "slug: mini\nname: mini\ncapacity: {min: 1, max: 4}\n")
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Capacity != (Capacity{Min: 1, Max: 4}) || !cfg.Capacity.IsRange() {
		t.Fatalf("capacity loaded as %+v, want 1–4", cfg.Capacity)
	}
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}
	again, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if again.Capacity != cfg.Capacity {
		t.Fatalf("after a save: %+v", again.Capacity)
	}
}

// A range with max below min, or min below 1, is refused.
func TestCapacityRangeRejected(t *testing.T) {
	for _, c := range []string{"{min: 3, max: 2}", "{min: 0, max: 2}", "{max: 2}", "[1, 2]"} {
		t.Run(c, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			writeNodeYAML(t, "slug: mini\nname: mini\ncapacity: "+c+"\n")
			if cfg, err := LoadConfig(); err == nil {
				t.Fatalf("capacity %s loaded as %+v, want an error", c, cfg.Capacity)
			}
		})
	}
}

// disk.free_min_gb parses, defaults when absent, and refuses a negative.
func TestDiskConfigParsesAndDefaults(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	writeNodeYAML(t, "slug: mini\nname: mini\ncapacity: 1\n")
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Disk.Effective(); got.FreeMinGB != DefaultDiskFreeMinGB || got.Path != "" {
		t.Fatalf("disk left out = %+v, want free_min_gb %v and the work root", got, DefaultDiskFreeMinGB)
	}

	writeNodeYAML(t, "slug: mini\nname: mini\ncapacity: 1\ndisk: {free_min_gb: 25, path: /srv/mesh}\n")
	cfg, err = LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Disk.FreeMinGB != 25 || cfg.Disk.Path != "/srv/mesh" {
		t.Fatalf("disk = %+v, want free_min_gb 25 on /srv/mesh", cfg.Disk)
	}
	if got := cfg.Disk.FloorBytes(); got != 25*(uint64(1)<<30) {
		t.Errorf("FloorBytes() = %d, want %d", got, 25*(uint64(1)<<30))
	}

	writeNodeYAML(t, "slug: mini\nname: mini\ncapacity: 1\ndisk: {free_min_gb: -1}\n")
	if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), "disk.free_min_gb") {
		t.Fatalf("a negative floor: err = %v, want it to name disk.free_min_gb", err)
	}
}

// node.yaml's `update.confirm_within` parses as a duration and
// ConfirmWithin defaults to 5 minutes when it is left out.
func TestUpdateConfirmWithin(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	writeNodeYAML(t, "slug: mini\nname: mini\nupdate:\n  confirm_within: 2m\n")
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Update.ConfirmWithin != 2*time.Minute || cfg.ConfirmWithin() != 2*time.Minute {
		t.Fatalf("confirm_within = %v, ConfirmWithin() = %v, want 2m", cfg.Update.ConfirmWithin, cfg.ConfirmWithin())
	}
}

func TestUpdateConfirmWithinDefault(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	writeNodeYAML(t, "slug: mini\nname: mini\n")
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Update.ConfirmWithin != 0 || cfg.ConfirmWithin() != 5*time.Minute {
		t.Fatalf("with no update block: confirm_within = %v, ConfirmWithin() = %v, want 0 and 5m", cfg.Update.ConfirmWithin, cfg.ConfirmWithin())
	}
}

// node.yaml's `update.drain_wait` parses as a duration and
// UpdateDrainWait reads it: the deadline `mesh node update` asks its
// own v1 drain with.
func TestUpdateDrainWait(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	writeNodeYAML(t, "slug: mini\nname: mini\nupdate:\n  drain_wait: 10m\n")
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Update.DrainWait != 10*time.Minute || cfg.UpdateDrainWait() != 10*time.Minute {
		t.Fatalf("drain_wait = %v, UpdateDrainWait() = %v, want 10m", cfg.Update.DrainWait, cfg.UpdateDrainWait())
	}
}

// With no update.drain_wait, UpdateDrainWait defaults to
// DefaultUpdateDrainWait (30m) rather than waiting forever.
func TestUpdateDrainWaitDefault(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	writeNodeYAML(t, "slug: mini\nname: mini\n")
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Update.DrainWait != 0 || cfg.UpdateDrainWait() != DefaultUpdateDrainWait {
		t.Fatalf("with no update block: drain_wait = %v, UpdateDrainWait() = %v, want 0 and %v", cfg.Update.DrainWait, cfg.UpdateDrainWait(), DefaultUpdateDrainWait)
	}
}

// A node.yaml with a `codex:` block: the binary, both kinds of account
// and the tier mapping load, and CodexModel maps each tier — alias or
// full id — to its Codex model; empty or unmapped is Codex's default.
func TestLoadConfigCodex(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	writeNodeYAML(t, `slug: mini
name: mini
codex:
  binary: /opt/codex/bin/codex
  models:
    opus: gpt-6-astra
    sonnet: gpt-6-sol
    haiku: gpt-6-luna
`)
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	cx := cfg.Codex
	if cx.Binary != "/opt/codex/bin/codex" || len(cx.Accounts) != 0 {
		t.Fatalf("codex %+v", cx)
	}
	for in, want := range map[string]string{
		"opus": "gpt-6-astra", "sonnet": "gpt-6-sol", "haiku": "gpt-6-luna",
		"claude-opus-5": "gpt-6-astra", "claude-sonnet-5": "gpt-6-sol", "claude-haiku-4-5-20251001": "gpt-6-luna",
		"": "", "gpt-4o": "", "claude-unknown-1": "",
	} {
		if got := cx.CodexModel(in); got != want {
			t.Errorf("CodexModel(%q) = %q, want %q", in, got, want)
		}
	}
	// with no models configured, the defaults are sol for opus and luna
	// for sonnet and haiku — astra costs too much to be a default
	for in, want := range map[string]string{"opus": "gpt-6-sol", "sonnet": "gpt-6-luna", "haiku": "gpt-6-luna", "": ""} {
		if got := (CodexConfig{}).CodexModel(in); got != want {
			t.Errorf("CodexModel(%q) with no models = %q, want %q", in, got, want)
		}
	}
	// a tier with no mapping takes its default: sol, luna, luna
	for in, want := range map[string]string{"opus": "gpt-6-o", "sonnet": "gpt-6-luna", "haiku": "gpt-6-luna", "": ""} {
		if got := (CodexConfig{Models: CodexModels{Opus: "gpt-6-o"}}).CodexModel(in); got != want {
			t.Errorf("CodexModel(%q) with only opus mapped = %q, want %q", in, got, want)
		}
	}
}

// A file with no codex block saves back without one.
func TestCodexBlockOmittedWhenEmpty(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cfg := &Config{Slug: "mini", Name: "mini", Capacity: Fixed(1)}
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}
	path, _ := ConfigPath()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "codex") {
		t.Fatalf("saved an empty codex block:\n%s", data)
	}
}

// A provider is an OpenAI-compatible endpoint an account runs against
// instead of OpenAI's own (adr-015): the model names and prices are the
// provider's, as the adapter takes it.
func TestLoadConfigCodexProvider(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	writeNodeYAML(t, `slug: mini
name: mini
codex:
  providers:
    kimi:
      base_url: http://spark-1.lan:8000/v1
      prices:
        kimi-k3:
          input: 0.55
          output: 2.20
  models:
    opus: kimi-k3
`)
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	cx := cfg.Codex
	a := harness.CodexAccount{Provider: cx.Providers["kimi"].Harness("kimi")}
	if a.Provider.Name != "kimi" || a.Provider.BaseURL != "http://spark-1.lan:8000/v1" {
		t.Fatalf("provider %+v", a.Provider)
	}
	if a.Provider.IsZero() {
		t.Fatal("a named provider reads as OpenAI itself")
	}
	// cached_input and cache_write left out are the input price
	p, ok := a.Provider.Price("kimi-k3")
	if !ok || p.Input != 0.55 || p.Output != 2.20 || p.CachedInput != 0.55 || p.CacheWrite != 0.55 {
		t.Fatalf("price %+v ok=%v", p, ok)
	}
	// a provider's table is the only one: OpenAI's prices are not a
	// fallback for a model served locally under a name OpenAI also uses
	if _, ok := a.Provider.Price("gpt-6-sol"); ok {
		t.Fatal("a provider fell back to OpenAI's price table")
	}
	if got := cx.CodexModel("opus"); got != "kimi-k3" {
		t.Fatalf("CodexModel(opus) = %q", got)
	}
	// an account with no provider still runs on OpenAI, priced by its table
	var none harness.CodexAccount
	if p, ok := none.Provider.Price("gpt-6-sol"); !ok || p.Input == 0 {
		t.Fatalf("OpenAI price %+v ok=%v", p, ok)
	}
}

// What the codex block refuses: a provider with no endpoint, and a wire
// the adapter does not speak.
func TestCodexProviderValidate(t *testing.T) {
	prov := map[string]CodexProviderConfig{"kimi": {BaseURL: "http://spark-1.lan:8000/v1"}}
	for name, c := range map[string]CodexConfig{
		"base_url is required": {Providers: map[string]CodexProviderConfig{"kimi": {}}},
		"want chat or responses": {
			Providers: map[string]CodexProviderConfig{"kimi": {BaseURL: "http://x/v1", WireAPI: "grpc"}},
		},
	} {
		err := c.Validate()
		if err == nil {
			t.Fatalf("%s: accepted %+v", name, c)
		}
		if !strings.Contains(err.Error(), name) {
			t.Fatalf("error %q does not say %q", err, name)
		}
	}
	// the good shape passes
	ok := CodexConfig{Providers: prov}
	if err := ok.Validate(); err != nil {
		t.Fatalf("refused a valid provider: %v", err)
	}
}

// node.yaml's `shares:` loads into Config.Shares, and a zero or
// negative weight is refused naming the org (ADR-023).
func TestSharesValidate(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	writeNodeYAML(t, "slug: mini\nname: mini\ncapacity: 1\nshares: {a: 3, b: 1}\n")
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Shares["a"] != 3 || cfg.Shares["b"] != 1 || len(cfg.Shares) != 2 {
		t.Fatalf("shares loaded as %v, want a:3 b:1", cfg.Shares)
	}

	writeNodeYAML(t, "slug: mini\nname: mini\ncapacity: 1\nshares: {a: 0}\n")
	if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), "shares: a:") {
		t.Fatalf("shares: {a: 0} err = %v, want a refusal naming a", err)
	}

	writeNodeYAML(t, "slug: mini\nname: mini\ncapacity: 1\nshares: {a: -1}\n")
	if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), "shares: a:") {
		t.Fatalf("shares: {a: -1} err = %v, want a refusal naming a", err)
	}
}

// node.yaml's `host:` block loads its two thresholds, defaulting each
// left out or zero to 1.5 and 90 (ADR-004's amendment,
// the-node-backs-off-a-hot-host); a negative value is refused naming
// the field.
func TestLoadConfigHost(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	writeNodeYAML(t, "slug: mini\nname: mini\ncapacity: 1\n")
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Host.Effective(); got != (HostConfig{LoadPerCoreMax: 1.5, PackageTempMaxC: 90, OverloadPerCore: 1, CPUSomeAvg60Max: 25, CPUPressureMinLoadPerCore: DefaultCPUPressureMinLoadPerCore, QuietFraction: 0.8, StarveAfter: 15 * time.Minute}) {
		t.Fatalf("no host: section, defaults %+v, want 1.5/90/1", got)
	}

	writeNodeYAML(t, "slug: mini\nname: mini\ncapacity: 1\nhost: {load_per_core_max: 2, package_temp_max_c: 85}\n")
	cfg, err = LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Host.Effective(); got != (HostConfig{LoadPerCoreMax: 2, PackageTempMaxC: 85, OverloadPerCore: 1, CPUSomeAvg60Max: 25, CPUPressureMinLoadPerCore: DefaultCPUPressureMinLoadPerCore, QuietFraction: 0.8, StarveAfter: 15 * time.Minute}) {
		t.Fatalf("host: {2, 85} loaded as %+v, want 2/85/1", got)
	}

	writeNodeYAML(t, "slug: mini\nname: mini\ncapacity: 1\nhost: {overload_per_core: 1.2, overload_cpu_some_avg60: 70, starve_after: 10m}\n")
	cfg, err = LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Host.Effective(); got != (HostConfig{LoadPerCoreMax: 1.5, PackageTempMaxC: 90, OverloadPerCore: 1.2, CPUSomeAvg60Max: 25, CPUPressureMinLoadPerCore: DefaultCPUPressureMinLoadPerCore, QuietFraction: 0.8, OverloadCPUSomeAvg60: 70, StarveAfter: 10 * time.Minute}) {
		t.Fatalf("host: {overload_per_core: 1.2, overload_cpu_some_avg60: 70} loaded as %+v", got)
	}

	writeNodeYAML(t, "slug: mini\nname: mini\ncapacity: 1\nhost: {starve_after: -1m}\n")
	if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), "host.starve_after") {
		t.Fatalf("host.starve_after: -1m err = %v, want a refusal naming it", err)
	}

	writeNodeYAML(t, "slug: mini\nname: mini\ncapacity: 1\nhost: {load_per_core_max: -1}\n")
	if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), "host.load_per_core_max") {
		t.Fatalf("host.load_per_core_max: -1 err = %v, want a refusal naming it", err)
	}

	writeNodeYAML(t, "slug: mini\nname: mini\ncapacity: 1\nhost: {package_temp_max_c: -1}\n")
	if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), "host.package_temp_max_c") {
		t.Fatalf("host.package_temp_max_c: -1 err = %v, want a refusal naming it", err)
	}

	writeNodeYAML(t, "slug: mini\nname: mini\ncapacity: 1\nhost: {overload_per_core: -1}\n")
	if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), "host.overload_per_core") {
		t.Fatalf("host.overload_per_core: -1 err = %v, want a refusal naming it", err)
	}

	writeNodeYAML(t, "slug: mini\nname: mini\ncapacity: 1\nhost: {overload_cpu_some_avg60: -1}\n")
	if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), "host.overload_cpu_some_avg60") {
		t.Fatalf("host.overload_cpu_some_avg60: -1 err = %v, want a refusal naming it", err)
	}
}

// host.cpu_some_avg60_max and host.quiet_fraction (ADR-031) default to
// 25 and 0.8, load as given, and are refused negative — quiet_fraction
// past 1 too — naming the key.
func TestLoadConfigHostPressure(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	writeNodeYAML(t, "slug: mini\nname: mini\ncapacity: 1\n")
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Host.Effective(); got.CPUSomeAvg60Max != 25 || got.QuietFraction != 0.8 {
		t.Fatalf("no host: section, pressure %v quiet %v, want 25 and 0.8", got.CPUSomeAvg60Max, got.QuietFraction)
	}

	writeNodeYAML(t, "slug: mini\nname: mini\ncapacity: 1\nhost: {cpu_some_avg60_max: 40, quiet_fraction: 0.5}\n")
	if cfg, err = LoadConfig(); err != nil {
		t.Fatal(err)
	}
	if got := cfg.Host.Effective(); got.CPUSomeAvg60Max != 40 || got.QuietFraction != 0.5 {
		t.Fatalf("host: {40, 0.5} loaded as %+v", got)
	}

	for _, tc := range []struct{ yaml, key string }{
		{"host: {cpu_some_avg60_max: -1}", "host.cpu_some_avg60_max"},
		{"host: {quiet_fraction: -0.1}", "host.quiet_fraction"},
		{"host: {quiet_fraction: 1.5}", "host.quiet_fraction"},
	} {
		writeNodeYAML(t, "slug: mini\nname: mini\ncapacity: 1\n"+tc.yaml+"\n")
		if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), tc.key) {
			t.Fatalf("%s: err = %v, want a refusal naming %s", tc.yaml, err, tc.key)
		}
	}
}

// An org with no GitHub login is named by its slug where a prompt or the
// context fetch names the project's org, never as a blank.
func TestScopesNameOfFallsBackToSlug(t *testing.T) {
	s := Scopes{{Login: "runsheet", ID: "o1"}, {Slug: "grapevine", ID: "o2"}}
	if got := s.NameOf("o1"); got != "runsheet" {
		t.Errorf("NameOf(o1) = %q, want runsheet", got)
	}
	if got := s.NameOf("o2"); got != "grapevine" {
		t.Errorf("NameOf(o2) = %q, want grapevine", got)
	}
	if got := s.NameOf("nosuch"); got != "" {
		t.Errorf("NameOf(nosuch) = %q, want empty", got)
	}
}
