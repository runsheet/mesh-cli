package nodev1

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	"projectmesh.io/mesh-cli/internal/meshapi"
	"projectmesh.io/mesh-cli/internal/nodetools"
	"projectmesh.io/mesh-cli/internal/sigstore"
)

// A device lane runs its Maestro flows through its MaestroRunner and
// signs the finish payload the report and the recording make: the
// payload it signed decodes back to the runner's own report and
// recording, byte for byte, and the bundle's signature verifies against
// the node's signing key (no Fulcio or Rekor configured: the Signer
// falls back to the node's own key, exactly as nodetools.Signer does for
// any other record).
func TestDeviceLaneRunsMaestroFlowsAndSignsResult(t *testing.T) {
	_, nodeKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	report := MaestroReport{Flows: []MaestroFlowResult{
		{Flow: "sign-in.yaml", Passed: true},
		{Flow: "checkout.yaml", Passed: false, Error: "element not found: #confirm"},
	}}
	const recording = "recordings/run-1.mp4"
	var gotFlows []string
	runner := MaestroRunner(func(_ context.Context, flows []string) (MaestroReport, string, error) {
		gotFlows = flows
		return report, recording, nil
	})
	lane := &DeviceLane{Runner: runner, Signer: &nodetools.Signer{NodeKey: nodeKey}}

	result, post, err := lane.Run(context.Background(), []string{"sign-in.yaml", "checkout.yaml"}, false)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(gotFlows, []string{"sign-in.yaml", "checkout.yaml"}) {
		t.Fatalf("the runner was given %v", gotFlows)
	}
	if !reflect.DeepEqual(result.Report, report) || result.Recording != recording {
		t.Fatalf("result = %+v, want report %+v and recording %q", result, report, recording)
	}
	if post.Signing != meshapi.SigningNode {
		t.Fatalf("signed %s, want %s", post.Signing, meshapi.SigningNode)
	}

	var env sigstore.Envelope
	if err := json.Unmarshal(post.Envelope, &env); err != nil || len(env.Signatures) != 1 {
		t.Fatalf("envelope: %v %s", err, post.Envelope)
	}
	pub := nodeKey.Public().(ed25519.PublicKey)
	if env.Signatures[0].KeyID != nodetools.NodeKeyID(pub) || env.Signatures[0].Cert != "" {
		t.Fatalf("a node-signed bundle's keyid is %q, want %q with no certificate", env.Signatures[0].KeyID, nodetools.NodeKeyID(pub))
	}
	payload, err := base64.StdEncoding.DecodeString(env.Payload)
	if err != nil {
		t.Fatal(err)
	}
	sig, err := base64.StdEncoding.DecodeString(env.Signatures[0].Sig)
	if err != nil {
		t.Fatal(err)
	}
	if !ed25519.Verify(pub, sigstore.PAE(env.PayloadType, payload), sig) {
		t.Fatal("the bundle's signature does not verify against the node's signing key")
	}
	var signed DeviceLaneResult
	if err := json.Unmarshal(payload, &signed); err != nil || !reflect.DeepEqual(signed.Report, report) || signed.Recording != recording {
		t.Fatalf("the signed payload is %s, want it to carry the runner's own report %+v and recording %q", payload, report, recording)
	}
}

// A device lane with no MaestroRunner, no Signer, or whose runner errs
// (the emulator never booted, say), refuses rather than sign an empty
// or partial result.
func TestDeviceLaneRefuses(t *testing.T) {
	_, nodeKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	okRunner := MaestroRunner(func(context.Context, []string) (MaestroReport, string, error) {
		return MaestroReport{}, "", nil
	})
	errRunner := MaestroRunner(func(context.Context, []string) (MaestroReport, string, error) {
		return MaestroReport{}, "", errors.New("the emulator did not boot")
	})
	for name, lane := range map[string]*DeviceLane{
		"no runner":  {Signer: &nodetools.Signer{NodeKey: nodeKey}},
		"no signer":  {Runner: okRunner},
		"runner err": {Runner: errRunner, Signer: &nodetools.Signer{NodeKey: nodeKey}},
	} {
		if _, _, err := lane.Run(context.Background(), []string{"a.yaml"}, false); err == nil {
			t.Errorf("%s: ran with no error", name)
		}
	}
}
