package nodev1

// EAS job kind: trigger, poll, fetch and sign the report (goal
// the-app-is-tested-on-an-emulator-lane-and-eas-from-mesh, item 3): a
// lease running an EAS build triggers it on the EAS API, carrying the
// lease's own token, polls its status until it finishes, downloads
// the report, video and screenshot files the finished status names,
// and signs the bundle of what it downloaded through the lease's own
// Signer (nodetools, "Evidence signing") the same way every other
// node-recorded record is signed — keyless through Fulcio and Rekor
// as the lease's session when the node has them, by the node's own
// key otherwise — so the finish's artifact bundle verifies like any
// other evidence the node posts.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	"projectmesh.io/mesh-cli/internal/meshapi"
	"projectmesh.io/mesh-cli/internal/nodetools"
)

// EASPollEvery is how long between two polls of the EAS API's status
// endpoint, when EASConfig names none.
const EASPollEvery = 3 * time.Second

// easStatusFinished and its siblings are the EAS API's own status
// values (Expo's EAS Build): a poll stops on any of the three, and
// only "finished" names files to fetch.
const (
	easStatusFinished = "finished"
	easStatusErrored  = "errored"
	easStatusCanceled = "canceled"
)

// EASConfig is what one EAS job needs to trigger and poll its build.
type EASConfig struct {
	// BaseURL is the EAS API's base URL; Trigger posts to
	// BaseURL+"/builds".
	BaseURL string
	// Token is the lease's own token, presented as the trigger's and
	// every poll's bearer (Authorization: Bearer <token>) — never a
	// bare credential of the job's own (AGENTS.md, "No third-party
	// integrations"): the relay mints and injects it the way it does
	// every other job credential.
	Token string
	// Build is the trigger request's own body.
	Build map[string]any

	// Client is the EAS API's own HTTP client; http.DefaultClient
	// when nil.
	Client *http.Client
	// PollEvery is how long between two polls; EASPollEvery when zero.
	PollEvery time.Duration
}

// easTriggerAnswer is the EAS API's answer to a trigger: the build's
// id and where to poll its status.
type easTriggerAnswer struct {
	ID        string `json:"id"`
	StatusURL string `json:"status_url"`
}

// easStatusAnswer is the EAS API's answer to a poll: its status, and,
// once finished, the files it names.
type easStatusAnswer struct {
	Status string `json:"status"`
	Error  string `json:"error,omitempty"`
	Files  struct {
		Report     string `json:"report"`
		Video      string `json:"video"`
		Screenshot string `json:"screenshot"`
	} `json:"files"`
}

// EASArtifact is one file RunEASJob downloaded: its name ("report",
// "video" or "screenshot"), its size and its SHA-256, as the signed
// bundle carries them, and the bytes themselves, which the bundle
// never does.
type EASArtifact struct {
	Name   string `json:"name"`
	SHA256 string `json:"sha256"`
	Bytes  int    `json:"bytes"`
	Data   []byte `json:"-"`
}

// EASBundle is the artifact bundle RunEASJob signs: the build's id
// and each downloaded file's name, size and digest — never the bytes
// themselves, which the lease's own workspace holds and the node
// never puts in evidence.
type EASBundle struct {
	Build     string        `json:"build"`
	Artifacts []EASArtifact `json:"artifacts"`
}

// RunEASJob triggers cfg's build on the EAS API, polls it to its end,
// downloads the files its finished status names, and signs the
// resulting bundle through signer, gating (nodetools.Signer.Sign):
// the finish depends on it, so a Fulcio or Rekor that cannot be
// reached is tried again before signing falls back to the node's own
// key. It answers what it downloaded and the signed evidence post for
// the finish's artifact bundle.
func RunEASJob(ctx context.Context, cfg EASConfig, signer *nodetools.Signer) ([]EASArtifact, meshapi.EvidencePost, error) {
	client := cfg.Client
	if client == nil {
		client = http.DefaultClient
	}
	pollEvery := cfg.PollEvery
	if pollEvery <= 0 {
		pollEvery = EASPollEvery
	}

	trig, err := easTrigger(ctx, client, cfg)
	if err != nil {
		return nil, meshapi.EvidencePost{}, fmt.Errorf("triggering the EAS build: %w", err)
	}
	status, err := easPoll(ctx, client, cfg, trig.StatusURL, pollEvery)
	if err != nil {
		return nil, meshapi.EvidencePost{}, fmt.Errorf("polling the EAS build %s: %w", trig.ID, err)
	}
	artifacts, err := easFetch(ctx, client, status)
	if err != nil {
		return nil, meshapi.EvidencePost{}, fmt.Errorf("fetching the EAS build %s's report: %w", trig.ID, err)
	}

	bundle := EASBundle{Build: trig.ID, Artifacts: artifacts}
	payload, err := json.Marshal(bundle)
	if err != nil {
		return artifacts, meshapi.EvidencePost{}, fmt.Errorf("marshaling the EAS build %s's artifact bundle: %w", trig.ID, err)
	}
	if signer == nil {
		return artifacts, meshapi.EvidencePost{}, fmt.Errorf("the EAS build %s's artifact bundle cannot be signed: this lease has no signer", trig.ID)
	}
	post, err := signer.Sign(ctx, payload, true)
	if err != nil {
		return artifacts, meshapi.EvidencePost{}, fmt.Errorf("signing the EAS build %s's artifact bundle: %w", trig.ID, err)
	}
	return artifacts, post, nil
}

// easTrigger posts cfg's build to the EAS API, carrying the lease's
// token as its bearer.
func easTrigger(ctx context.Context, client *http.Client, cfg EASConfig) (easTriggerAnswer, error) {
	body, err := json.Marshal(cfg.Build)
	if err != nil {
		return easTriggerAnswer{}, fmt.Errorf("the build's own body: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.BaseURL+"/builds", bytes.NewReader(body))
	if err != nil {
		return easTriggerAnswer{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+cfg.Token)
	data, status, err := easDo(client, req)
	if err != nil {
		return easTriggerAnswer{}, err
	}
	if status != http.StatusOK {
		return easTriggerAnswer{}, fmt.Errorf("%d: %s", status, clip(string(data), 500))
	}
	var out easTriggerAnswer
	if err := json.Unmarshal(data, &out); err != nil {
		return easTriggerAnswer{}, fmt.Errorf("answered %q: %w", clip(string(data), 200), err)
	}
	if out.ID == "" || out.StatusURL == "" {
		return easTriggerAnswer{}, fmt.Errorf("answered no id or status_url: %s", clip(string(data), 200))
	}
	return out, nil
}

// easPoll asks the EAS API's status URL, carrying the lease's token,
// until it answers a status other than "in_progress"/"pending" (any
// status not named below is read as still running): finished answers
// its files, errored or canceled is the poll's own error.
func easPoll(ctx context.Context, client *http.Client, cfg EASConfig, statusURL string, every time.Duration) (easStatusAnswer, error) {
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, statusURL, nil)
		if err != nil {
			return easStatusAnswer{}, err
		}
		req.Header.Set("Authorization", "Bearer "+cfg.Token)
		data, status, err := easDo(client, req)
		if err != nil {
			return easStatusAnswer{}, err
		}
		if status != http.StatusOK {
			return easStatusAnswer{}, fmt.Errorf("%d: %s", status, clip(string(data), 500))
		}
		var st easStatusAnswer
		if err := json.Unmarshal(data, &st); err != nil {
			return easStatusAnswer{}, fmt.Errorf("answered %q: %w", clip(string(data), 200), err)
		}
		switch st.Status {
		case easStatusFinished:
			return st, nil
		case easStatusErrored, easStatusCanceled:
			reason := st.Error
			if reason == "" {
				reason = "no reason given"
			}
			return easStatusAnswer{}, fmt.Errorf("the build %s: %s", st.Status, reason)
		}
		if err := easWait(ctx, every); err != nil {
			return easStatusAnswer{}, err
		}
	}
}

// easWait pauses for d, or answers ctx's error should it end first.
func easWait(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// easFetch downloads status's named files, skipping any it names
// none for.
func easFetch(ctx context.Context, client *http.Client, status easStatusAnswer) ([]EASArtifact, error) {
	var out []EASArtifact
	for _, f := range []struct{ name, url string }{
		{"report", status.Files.Report},
		{"video", status.Files.Video},
		{"screenshot", status.Files.Screenshot},
	} {
		if f.url == "" {
			continue
		}
		data, err := easDownload(ctx, client, f.url)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", f.name, err)
		}
		sum := sha256.Sum256(data)
		out = append(out, EASArtifact{Name: f.name, SHA256: hex.EncodeToString(sum[:]), Bytes: len(data), Data: data})
	}
	return out, nil
}

// easDownload is one file's bytes, GET without the lease's token: EAS
// names its report, video and screenshot files by pre-signed URL, not
// behind the trigger's own auth.
func easDownload(ctx context.Context, client *http.Client, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	data, status, err := easDo(client, req)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("%d: %s", status, clip(string(data), 500))
	}
	return data, nil
}

// easDo runs req and reads its whole body.
func easDo(client *http.Client, req *http.Request) ([]byte, int, error) {
	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, resp.StatusCode, err
	}
	return data, resp.StatusCode, nil
}
