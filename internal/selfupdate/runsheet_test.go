package selfupdate

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestRunsheetSourceFetchesAndVerifies fetches and verifies a release
// signed under the runsheet identity, served by a local test HTTP server
// standing in for runsheet's own release channel.
func TestRunsheetSourceFetchesAndVerifies(t *testing.T) {
	f := newFixtureFor(t, "v1.2.3")
	platformRelease(t, f, "v1.2.3", platformSAN, PlatformIssuer)

	dir := "/releases/runsheet/mesh-cli/" + f.rel.Version + "/"
	mux := http.NewServeMux()
	for name, body := range map[string][]byte{
		f.rel.Asset: f.rel.Binary,
		SumsAsset:   f.rel.Sums,
		BundleAsset: f.rel.Bundle,
	} {
		name, body := name, body
		mux.HandleFunc(dir+name, func(w http.ResponseWriter, r *http.Request) {
			w.Write(body)
		})
	}
	ts := httptest.NewServer(mux)
	defer ts.Close()

	src := Runsheet{BaseURL: ts.URL + "/releases/runsheet/mesh-cli/"}
	got, err := Fetch(context.Background(), src, f.rel.Version, "linux", "amd64")
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if err := Verify(got, f.policy); err != nil {
		t.Fatalf("Verify: %v", err)
	}

	// A 404 from the channel is ErrMissingAsset, naming the channel.
	_, err = src.Asset(context.Background(), f.rel.Version, "no-such-asset")
	if !errors.Is(err, ErrMissingAsset) {
		t.Fatalf("missing asset: %v, want ErrMissingAsset", err)
	}
	if want := "release v1.2.3 has no no-such-asset on runsheet's release channel (404: not published there, or not a signed release)"; Reason(err) != want {
		t.Errorf("Reason = %q, want %q", Reason(err), want)
	}
}

// TestRunsheetSourceLatest reads a mix of prerelease and non-prerelease
// tags off runsheet's channel and picks the newest one that is neither a
// draft nor a prerelease, the same filter selfupdate.GitHub.Latest applies.
func TestRunsheetSourceLatest(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/releases/runsheet/mesh-cli/latest", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `[
			{"tag_name": "v1.4.0", "prerelease": true, "draft": false},
			{"tag_name": "v1.3.0-rc1", "prerelease": false, "draft": true},
			{"tag_name": "v1.3.0", "prerelease": false, "draft": false},
			{"tag_name": "v1.2.0", "prerelease": false, "draft": false}
		]`)
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	src := Runsheet{LatestURL: ts.URL + "/releases/runsheet/mesh-cli/latest"}
	got, err := src.Latest(context.Background())
	if err != nil {
		t.Fatalf("Latest: %v", err)
	}
	if got != "v1.3.0" {
		t.Fatalf("Latest = %q, want v1.3.0 (newest neither draft nor prerelease)", got)
	}
}

// A channel with nothing but prereleases and drafts answers no release.
func TestRunsheetSourceLatestNonePublished(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/releases/runsheet/mesh-cli/latest", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `[{"tag_name": "v1.4.0", "prerelease": true, "draft": false}]`)
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	src := Runsheet{LatestURL: ts.URL + "/releases/runsheet/mesh-cli/latest"}
	if _, err := src.Latest(context.Background()); err == nil {
		t.Fatal("Latest: want an error, got nil")
	}
}
