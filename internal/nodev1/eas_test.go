package nodev1

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"projectmesh.io/mesh-cli/internal/meshapi"
	"projectmesh.io/mesh-cli/internal/nodetools"
	"projectmesh.io/mesh-cli/internal/sigstore"
)

// fakeEAS stands in for the EAS API: it answers a trigger with a
// build id and its own status URL, answers "in_progress" to the
// first two polls and "finished" to the third, naming the report,
// video and screenshot fixtures below, and serves those fixtures byte
// for byte.
type fakeEAS struct {
	srv *httptest.Server

	mu       sync.Mutex
	triggers []map[string]any
	auths    []string
	polls    int32
}

const (
	fakeEASReport     = `{"result":"pass","suites":3}`
	fakeEASVideo      = "fake-mp4-bytes-not-really-a-video-but-long-enough-to-matter"
	fakeEASScreenshot = "\x89PNG-fake-screenshot-bytes"
)

func newFakeEAS(t *testing.T, pollsBeforeFinished int) *fakeEAS {
	t.Helper()
	f := &fakeEAS{}
	mux := http.NewServeMux()
	mux.HandleFunc("/builds", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		f.triggers = append(f.triggers, body)
		f.auths = append(f.auths, r.Header.Get("Authorization"))
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"id":"build-1","status_url":"%s/builds/build-1"}`, f.srv.URL)
	})
	mux.HandleFunc("/builds/build-1", func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&f.polls, 1)
		w.Header().Set("Content-Type", "application/json")
		if int(n) <= pollsBeforeFinished {
			fmt.Fprint(w, `{"status":"in_progress"}`)
			return
		}
		fmt.Fprintf(w, `{"status":"finished","files":{"report":"%[1]s/files/report.json","video":"%[1]s/files/video.mp4","screenshot":"%[1]s/files/screenshot.png"}}`, f.srv.URL)
	})
	mux.HandleFunc("/files/report.json", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, fakeEASReport) })
	mux.HandleFunc("/files/video.mp4", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, fakeEASVideo) })
	mux.HandleFunc("/files/screenshot.png", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, fakeEASScreenshot) })
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

// verifyEASNodeSigned checks a node-signed evidence post the same way
// sign_test.go's verifyNodeSigned does: its keyid is the node's and
// its ed25519 signature is over the DSSE PAE of its own payload.
func verifyEASNodeSigned(t *testing.T, post meshapi.EvidencePost, key ed25519.PrivateKey) EASBundle {
	t.Helper()
	if post.Signing != meshapi.SigningNode {
		t.Fatalf("signed %q, want %q", post.Signing, meshapi.SigningNode)
	}
	var env sigstore.Envelope
	if err := json.Unmarshal(post.Envelope, &env); err != nil || len(env.Signatures) != 1 {
		t.Fatalf("envelope: %v %s", err, post.Envelope)
	}
	pub := key.Public().(ed25519.PublicKey)
	if env.Signatures[0].KeyID != nodetools.NodeKeyID(pub) {
		t.Fatalf("keyid %q, want %q", env.Signatures[0].KeyID, nodetools.NodeKeyID(pub))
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
		t.Fatal("the bundle's signature does not verify against the node's key")
	}
	var bundle EASBundle
	if err := json.Unmarshal(payload, &bundle); err != nil {
		t.Fatalf("the signed payload is not the bundle: %v", err)
	}
	return bundle
}

// RunEASJob triggers the build carrying the lease's token, polls the
// fake server's status endpoint until it answers finished, downloads
// the report, video and screenshot files it names, and signs the
// resulting bundle through the lease's Signer: the signature verifies
// and the downloaded bytes match the fake server's fixtures exactly.
func TestEASJobTriggersPollsFetchesAndSigns(t *testing.T) {
	eas := newFakeEAS(t, 2)
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer := &nodetools.Signer{NodeKey: key}

	cfg := EASConfig{
		BaseURL:   eas.srv.URL,
		Token:     "lease-token-abc123",
		Build:     map[string]any{"platform": "ios", "profile": "preview"},
		PollEvery: 5 * time.Millisecond,
	}
	artifacts, post, err := RunEASJob(context.Background(), cfg, signer)
	if err != nil {
		t.Fatal(err)
	}

	eas.mu.Lock()
	triggers, auths := eas.triggers, eas.auths
	eas.mu.Unlock()
	if len(triggers) != 1 {
		t.Fatalf("the EAS API got %d trigger requests, want 1", len(triggers))
	}
	if got := triggers[0]; got["platform"] != "ios" || got["profile"] != "preview" {
		t.Fatalf("the trigger request carried %v, want the build's own body", got)
	}
	if len(auths) != 1 || auths[0] != "Bearer lease-token-abc123" {
		t.Fatalf("the trigger request carried authorization %q, want the lease's own token", auths)
	}
	if n := atomic.LoadInt32(&eas.polls); n < 3 {
		t.Fatalf("the status endpoint was polled %d times, want at least 3 (two in_progress, one finished)", n)
	}

	want := map[string]string{"report": fakeEASReport, "video": fakeEASVideo, "screenshot": fakeEASScreenshot}
	if len(artifacts) != len(want) {
		t.Fatalf("got %d artifacts, want %d", len(artifacts), len(want))
	}
	for _, a := range artifacts {
		wantData, ok := want[a.Name]
		if !ok {
			t.Fatalf("an unexpected artifact %q", a.Name)
		}
		if string(a.Data) != wantData {
			t.Fatalf("artifact %s: got %q, want the fake server's fixture %q", a.Name, a.Data, wantData)
		}
		if a.Bytes != len(wantData) {
			t.Fatalf("artifact %s: bytes %d, want %d", a.Name, a.Bytes, len(wantData))
		}
	}

	bundle := verifyEASNodeSigned(t, post, key)
	if bundle.Build != "build-1" {
		t.Fatalf("the bundle names build %q, want build-1", bundle.Build)
	}
	if len(bundle.Artifacts) != len(want) {
		t.Fatalf("the bundle names %d artifacts, want %d", len(bundle.Artifacts), len(want))
	}
	for _, a := range bundle.Artifacts {
		if len(a.Data) != 0 {
			t.Fatalf("the bundle carries artifact %s's bytes, which it must never do", a.Name)
		}
		if a.SHA256 == "" || a.Bytes == 0 {
			t.Fatalf("the bundle's artifact %s has no digest or size", a.Name)
		}
	}
}

// A build the EAS API answers errored ends the poll with its reason,
// never a result to sign.
func TestEASJobErroredBuildRefuses(t *testing.T) {
	srv := httptest.NewUnstartedServer(nil)
	mux := http.NewServeMux()
	mux.HandleFunc("/builds", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"id":"build-2","status_url":"%s/builds/build-2"}`, srv.URL)
	})
	mux.HandleFunc("/builds/build-2", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"status":"errored","error":"the simulator crashed"}`)
	})
	srv.Config.Handler = mux
	srv.Start()
	defer srv.Close()

	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cfg := EASConfig{BaseURL: srv.URL, Token: "t", Build: map[string]any{}, PollEvery: 5 * time.Millisecond}
	_, _, err = RunEASJob(context.Background(), cfg, &nodetools.Signer{NodeKey: key})
	if err == nil || !strings.Contains(err.Error(), "the simulator crashed") {
		t.Fatalf("got %v, want an error naming the build's own reason", err)
	}
}
