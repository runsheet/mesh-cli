package selfupdate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
)

// RunsheetReleaseBaseURL is runsheet's own release channel for mesh-cli
// (runsheet ADR 082): where a release shipped through runsheet is
// published, read with no token (the bytes are vouched for by SHA256SUMS
// and Sigstore, not by who may fetch them); the version and the asset name
// follow it, as GitHub's ReleaseBaseURL does.
const RunsheetReleaseBaseURL = "https://runsheet.dev/releases/runsheet/mesh-cli/"

// RunsheetLatestURL lists runsheet's releases of runsheet/mesh-cli, newest
// first.
const RunsheetLatestURL = "https://runsheet.dev/releases/runsheet/mesh-cli/latest"

// Runsheet is the Source of runsheet's own release channel: what
// production builds in place of the GitHub mirror (adr-002, "releases
// ship through runsheet, not GitHub").
type Runsheet struct {
	// Client makes the requests; nil is http.DefaultClient. Tests give it
	// a Transport that never touches the network.
	Client *http.Client
	// BaseURL overrides RunsheetReleaseBaseURL; empty is
	// RunsheetReleaseBaseURL.
	BaseURL string
	// LatestURL overrides RunsheetLatestURL; empty is RunsheetLatestURL.
	LatestURL string
}

// Asset downloads <base><version>/<name> from runsheet's release channel.
func (r Runsheet) Asset(ctx context.Context, version, name string) ([]byte, error) {
	base := r.BaseURL
	if base == "" {
		base = RunsheetReleaseBaseURL
	}
	body, err := httpAsset(ctx, r.Client, base, version, name)
	if errors.Is(err, errAssetNotFound) {
		return nil, refuse(ErrMissingAsset, nil, "release %s has no %s on runsheet's release channel (404: not published there, or not a signed release)", version, name)
	}
	return body, err
}

// Latest is the newest release on runsheet's channel that is neither a
// draft nor a prerelease — the same filter selfupdate.GitHub.Latest
// applies, over the channel's own list rather than GitHub's single
// "latest" object.
func (r Runsheet) Latest(ctx context.Context) (string, error) {
	u := r.LatestURL
	if u == "" {
		u = RunsheetLatestURL
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", err
	}
	client := r.Client
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("latest release: %w", err)
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return "", errors.New("latest release: runsheet's release channel has no release yet")
	case resp.StatusCode != http.StatusOK:
		return "", fmt.Errorf("latest release: %s", resp.Status)
	}
	var rels []struct {
		TagName    string `json:"tag_name"`
		Prerelease bool   `json:"prerelease"`
		Draft      bool   `json:"draft"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&rels); err != nil {
		return "", fmt.Errorf("latest release: %w", err)
	}
	for _, rel := range rels {
		if rel.TagName != "" && !rel.Prerelease && !rel.Draft {
			return rel.TagName, nil
		}
	}
	return "", errors.New("latest release: runsheet's release channel answered no published release")
}
