package nodev1

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"projectmesh.io/mesh-cli/internal/mcptool"
	"projectmesh.io/mesh-cli/internal/meshapi"
	"projectmesh.io/mesh-cli/internal/nodetools"
	"projectmesh.io/mesh-cli/internal/scheduler"
	"projectmesh.io/mesh-cli/internal/sigstore"
	"projectmesh.io/mesh-cli/internal/validate"
)

const harnValidateYML = "suites:\n" +
	"  - name: good\n    kind: unit\n    command: \"true\"\n" +
	"  - name: bad\n    kind: unit\n    command: \"false\"\n" +
	"  - name: infra\n    kind: unit\n    command: \"false\"\n"

// harnFakeRunner is a SuiteRunner whose steps run nowhere real: "good"
// passes, "bad" is a confirmed failure of its own test, and "infra" is
// the node's own failure to run it — a runner error (as a pod's
// container runtime going down would answer, podsuites.go's podStep) —
// not a failure of anything "infra"'s own code did.
func harnFakeRunner(ctx context.Context, workspace string, steps []validate.Step, env []string) ([]validate.StepResult, error) {
	var out []validate.StepResult
	var runErr error
	for _, st := range steps {
		switch st.Name {
		case "good":
			out = append(out, validate.StepResult{Name: st.Name, Command: st.Command, ExitCode: 0, TestsRun: 1, TestsPassed: 1})
		case "bad":
			out = append(out, validate.StepResult{Name: st.Name, Command: st.Command, ExitCode: 1, TestsRun: 1, TestsFailed: 1,
				Tests: []validate.TestResult{{Package: "bad", Name: "TestBad", Action: "fail"}}})
		case "infra":
			out = append(out, validate.StepResult{Name: st.Name, Command: st.Command, ExitCode: 2})
			runErr = errors.New("the lease's pod crashed: connection refused")
		default:
			out = append(out, validate.StepResult{Name: st.Name, Command: st.Command, ExitCode: 0})
		}
	}
	return out, runErr
}

// newHarnRunSuite is a run_suite tool over harnFakeRunner, its evidence
// kept by mesh (never anywhere this test does not control) and signed
// by key alone: no Sigstore, no signing token, exactly the lease of a
// node with no Fulcio or Rekor configured.
func newHarnRunSuite(t *testing.T, ws string, key ed25519.PrivateKey, mesh *evidenceMesh) *nodetools.RunSuite {
	t.Helper()
	rec := &nodetools.Recorder{
		Lease:  nodetools.Lease{JobID: "job-1", LeaseID: "lease-1", LeaseN: 1, Product: "harn", Tenant: "anythink", NodeID: "node-1"},
		Signer: &nodetools.Signer{NodeKey: key},
		Mesh:   mesh,
	}
	return &nodetools.RunSuite{Workspace: ws, Recorder: rec, Run: harnFakeRunner}
}

// A harn job's checks, each run_suite's own suite: one that passes, one
// whose own test fails, and one the node itself fails to run (the run's
// error, not any test of its own) each answer harn's own check-runner
// JSON, with a node-signed evidence reference that verifies against the
// node's key — and the node's own failure is classed infra, never the
// check's own failure.
func TestMeshRunSuiteAnswersHarnCheckRunner(t *testing.T) {
	ws := t.TempDir()
	if err := os.MkdirAll(filepath.Join(ws, ".runsheet"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, ".runsheet", "validate.yml"), []byte(harnValidateYML), 0o644); err != nil {
		t.Fatal(err)
	}
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	mesh := &evidenceMesh{}
	rs := newHarnRunSuite(t, ws, key, mesh)
	tool := rs.Tool()

	checks := []HarnCheck{{Name: "a-check", Suite: "good"}, {Name: "b-check", Suite: "bad"}, {Name: "c-check", Suite: "infra"}}
	results := RunHarnChecks(context.Background(), tool, checks)
	if len(results) != 3 {
		t.Fatalf("got %d results, want 3", len(results))
	}

	want := map[string]string{"a-check": HarnSuccess, "b-check": HarnFailure, "c-check": HarnInfra}
	for _, r := range results {
		if got := want[r.Name]; got != r.Conclusion {
			t.Errorf("check %s: conclusion %s, want %s", r.Name, r.Conclusion, got)
		}
		if r.Evidence == "" {
			t.Errorf("check %s: no evidence reference", r.Name)
		}
		verifyNodeSignedEvidence(t, mesh, key, r.Evidence)
	}
	if results[2].Conclusion != HarnInfra {
		t.Fatalf("the node's own failure to run the infra check answered %s, not infra", results[2].Conclusion)
	}
}

// verifyNodeSignedEvidence finds id among mesh's records and checks it
// is signed by key: a reader of harn's check-runner JSON has only the
// evidence id, never the key, and must be able to verify the record it
// names against the node's own public key the same way.
func verifyNodeSignedEvidence(t *testing.T, mesh *evidenceMesh, key ed25519.PrivateKey, id string) {
	t.Helper()
	mesh.mu.Lock()
	records := append([]meshapi.EvidencePost(nil), mesh.records...)
	mesh.mu.Unlock()
	pub := key.Public().(ed25519.PublicKey)
	for _, rec := range records {
		var env sigstore.Envelope
		if json.Unmarshal(rec.Envelope, &env) != nil {
			continue
		}
		payload, err := base64.StdEncoding.DecodeString(env.Payload)
		if err != nil || nodetools.Digest(payload) != id {
			continue
		}
		if rec.Signing != meshapi.SigningNode {
			t.Fatalf("evidence %s signed %q, want %q", id, rec.Signing, meshapi.SigningNode)
		}
		if len(env.Signatures) != 1 {
			t.Fatalf("evidence %s has %d signatures, want 1", id, len(env.Signatures))
		}
		sig := env.Signatures[0]
		if want := nodetools.NodeKeyID(pub); sig.KeyID != want {
			t.Fatalf("evidence %s signed by key %s, want %s", id, sig.KeyID, want)
		}
		sigBytes, err := base64.StdEncoding.DecodeString(sig.Sig)
		if err != nil {
			t.Fatalf("evidence %s: decoding its signature: %v", id, err)
		}
		if !ed25519.Verify(pub, sigstore.PAE(nodetools.PayloadType, payload), sigBytes) {
			t.Fatalf("evidence %s's signature does not verify against the node's key", id)
		}
		return
	}
	t.Fatalf("no evidence record posted for id %s", id)
}

// The mesh run_suite process a harn check runs through holds no signing
// key or long-lived credential anywhere a check or a reader could reach
// it — its own environment, its own open files, and the pod filesystem
// (the lease's checkout) a check's steps run in all carry none of the
// node's key, only the evidence reference RunHarnChecks answers: this
// file's whole bridge takes a tool closure and answers JSON, never a
// key of its own (harn_check.go holds no crypto import at all).
func TestMeshRunSuiteHoldsNoKey(t *testing.T) {
	ws := t.TempDir()
	if err := os.MkdirAll(filepath.Join(ws, ".runsheet"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, ".runsheet", "validate.yml"), []byte(harnValidateYML), 0o644); err != nil {
		t.Fatal(err)
	}
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	needles := [][]byte{
		[]byte(key),
		[]byte(base64.StdEncoding.EncodeToString(key)),
		[]byte(hex.EncodeToString(key)),
	}
	mesh := &evidenceMesh{}
	rs := newHarnRunSuite(t, ws, key, mesh)
	tool := rs.Tool()

	results := RunHarnChecks(context.Background(), tool, []HarnCheck{{Name: "a-check", Suite: "good"}})
	if len(results) != 1 || results[0].Evidence == "" {
		t.Fatalf("got %+v, want one check with an evidence reference", results)
	}
	// the evidence reference itself is the one thing allowed through:
	// it must be the plain digest the node answered, never the key.
	for _, n := range needles {
		if bytes.Contains([]byte(results[0].Evidence), n) {
			t.Fatalf("the evidence reference %q carries the node's key", results[0].Evidence)
		}
	}

	for _, kv := range os.Environ() {
		for _, n := range needles {
			if bytes.Contains([]byte(kv), n) {
				t.Fatalf("the process's environment carries the node's key: %s", kv)
			}
		}
	}

	assertNoNeedleUnderProcFD(t, needles)
	assertNoNeedleUnderDir(t, ws, needles)
}

// assertNoNeedleUnderProcFD reads this process's own open files
// (/proc/self/fd) and fails if any regular file among them carries one
// of needles: the node's key, were it ever written to disk, would
// still be open under one of this process's own descriptors.
func assertNoNeedleUnderProcFD(t *testing.T, needles [][]byte) {
	t.Helper()
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Skipf("no /proc/self/fd to read on this system: %v", err)
	}
	for _, e := range entries {
		target, err := os.Readlink(filepath.Join("/proc/self/fd", e.Name()))
		if err != nil || !strings.HasPrefix(target, "/") {
			continue // a pipe, socket or anon_inode, never a key file
		}
		data, err := os.ReadFile(target)
		if err != nil {
			continue
		}
		for _, n := range needles {
			if bytes.Contains(data, n) {
				t.Fatalf("an open file (%s) carries the node's key", target)
			}
		}
	}
}

// assertNoNeedleUnderDir walks dir — the lease's own checkout, what a
// harn check's steps run in (the pod filesystem) — and fails if any
// file under it carries one of needles.
func assertNoNeedleUnderDir(t *testing.T, dir string, needles [][]byte) {
	t.Helper()
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, rerr := os.ReadFile(path)
		if rerr != nil {
			return nil
		}
		for _, n := range needles {
			if bytes.Contains(data, n) {
				t.Fatalf("%s, under the lease's own checkout, carries the node's key", path)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

const harnSlowValidateYML = "suites:\n  - name: slow\n    kind: unit\n    command: \"true\"\n"

// blockingHarnRunner is a SuiteRunner for the "slow" suite: it names
// itself on started the moment it is called, before it does anything
// else, and then waits on release — a stand-in for a run_suite call
// still going, so a test can hold the node's only room for as long as
// it chooses before letting the check finish (as a success, its one
// step passing).
func blockingHarnRunner(id string, started chan<- string, release <-chan struct{}) nodetools.SuiteRunner {
	return func(ctx context.Context, workspace string, steps []validate.Step, env []string) ([]validate.StepResult, error) {
		started <- id
		<-release
		out := make([]validate.StepResult, len(steps))
		for i, st := range steps {
			out[i] = validate.StepResult{Name: st.Name, Command: st.Command, ExitCode: 0, TestsRun: 1, TestsPassed: 1}
		}
		return out, nil
	}
}

// Two harn checks run through the same node never both run past the
// room the node's scheduler holds: each draws its own allocation
// (RunHarnChecksAdmitted), and the second — finding none left — waits
// in the scheduler's own queue for the first's room to come back,
// rather than running alongside it over the node's limit. This is the
// same admission a validate lease's lanes already draw (admit.go), now
// proven for harn's checks, and each check's own run_suite call still
// answers its own evidence, exactly as the unadmitted bridge does
// (TestMeshRunSuiteAnswersHarnCheckRunner): admission only gates when a
// check starts, never what it answers.
func TestMeshRunSuiteUnderAdmission(t *testing.T) {
	ws := t.TempDir()
	if err := os.MkdirAll(filepath.Join(ws, ".runsheet"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, ".runsheet", "validate.yml"), []byte(harnSlowValidateYML), 0o644); err != nil {
		t.Fatal(err)
	}
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	mesh := &evidenceMesh{}
	toolFor := func(run nodetools.SuiteRunner) mcptool.Tool {
		rec := &nodetools.Recorder{
			Lease:  nodetools.Lease{JobID: "job-1", LeaseID: "lease-1", LeaseN: 1, Product: "harn", Tenant: "anythink", NodeID: "node-1"},
			Signer: &nodetools.Signer{NodeKey: key},
			Mesh:   mesh,
		}
		return (&nodetools.RunSuite{Workspace: ws, Recorder: rec, Run: run}).Tool()
	}

	rt := &Runtime{Scheduler: scheduler.New(scheduler.Capacity{CPUs: 1})}

	started := make(chan string, 2)
	releaseA := make(chan struct{})
	releaseB := make(chan struct{})
	resA := make(chan []HarnCheckResult, 1)
	resB := make(chan []HarnCheckResult, 1)

	go func() {
		resA <- rt.RunHarnChecksAdmitted(context.Background(), toolFor(blockingHarnRunner("a", started, releaseA)), []HarnCheck{{Name: "a-check", Suite: "slow"}})
	}()
	select {
	case id := <-started:
		if id != "a" {
			t.Fatalf("got %s started first, want a-check's run", id)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the first check never started")
	}

	go func() {
		resB <- rt.RunHarnChecksAdmitted(context.Background(), toolFor(blockingHarnRunner("b", started, releaseB)), []HarnCheck{{Name: "b-check", Suite: "slow"}})
	}()
	select {
	case id := <-started:
		t.Fatalf("the second check (%s) started while the first still held the node's only room", id)
	case <-time.After(200 * time.Millisecond):
	}

	close(releaseA)
	gotA := <-resA
	if len(gotA) != 1 || gotA[0].Conclusion != HarnSuccess {
		t.Fatalf("a-check: %+v, want one success", gotA)
	}

	select {
	case id := <-started:
		if id != "b" {
			t.Fatalf("got %s started second, want b-check's run", id)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the second check never started once the first's room came back")
	}
	close(releaseB)
	gotB := <-resB
	if len(gotB) != 1 || gotB[0].Conclusion != HarnSuccess {
		t.Fatalf("b-check: %+v, want one success", gotB)
	}

	if gotA[0].Evidence == "" || gotB[0].Evidence == "" || gotA[0].Evidence == gotB[0].Evidence {
		t.Fatalf("each check's own run_suite call should answer its own evidence: a=%q b=%q", gotA[0].Evidence, gotB[0].Evidence)
	}
	verifyNodeSignedEvidence(t, mesh, key, gotA[0].Evidence)
	verifyNodeSignedEvidence(t, mesh, key, gotB[0].Evidence)
}
