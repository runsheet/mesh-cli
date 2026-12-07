package selfupdate

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
)

// ReleaseBaseURL is where tag releases are downloaded from: the public
// mirror runsheet/mesh, anonymous, no token; the version and the asset name
// follow it.
const ReleaseBaseURL = "https://github.com/runsheet/mesh/releases/download/"

// The release's signed files, beside the binaries (adr-002).
const (
	SumsAsset   = "SHA256SUMS"
	BundleAsset = "SHA256SUMS.sigstore.json"
)

// maxAssetSize bounds any one download; the node binary is tens of MB.
const maxAssetSize = 512 << 20

// AssetName is the release binary for an OS/arch: mesh-<os>-<arch>.
func AssetName(goos, goarch string) string {
	return "mesh-" + goos + "-" + goarch
}

// Source hands out a release's assets by name. A missing asset is an error
// wrapping ErrMissingAsset.
type Source interface {
	Asset(ctx context.Context, version, name string) ([]byte, error)
}

// GitHub is the Source of the mirror's releases: runsheet/mesh, the public
// download channel for tags signed on runsheet/mesh-cli.
type GitHub struct {
	// Client makes the requests; nil is http.DefaultClient. Tests give it
	// a Transport that never touches the network.
	Client *http.Client
	// BaseURL overrides ReleaseBaseURL; empty is ReleaseBaseURL.
	BaseURL string
	// LatestURL overrides LatestReleaseURL; empty is LatestReleaseURL.
	LatestURL string
}

// errAssetNotFound is httpAsset's own signal that the server answered 404;
// each Source turns it into its own ErrMissingAsset reason, naming its own
// channel.
var errAssetNotFound = errors.New("asset not found")

// httpAsset downloads <base><version>/<name> with client (http.DefaultClient
// when nil), bounded by maxAssetSize. A 404 is errAssetNotFound; the caller
// wraps it into its own ErrMissingAsset reason.
func httpAsset(ctx context.Context, client *http.Client, base, version, name string) ([]byte, error) {
	u := base + url.PathEscape(version) + "/" + url.PathEscape(name)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("download %s: %w", name, err)
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return nil, errAssetNotFound
	case resp.StatusCode != http.StatusOK:
		return nil, fmt.Errorf("download %s: %s", name, resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxAssetSize+1))
	if err != nil {
		return nil, fmt.Errorf("download %s: %w", name, err)
	}
	if len(body) > maxAssetSize {
		return nil, fmt.Errorf("download %s: larger than %d bytes", name, maxAssetSize)
	}
	return body, nil
}

// Asset downloads <base><version>/<name>, following GitHub's redirect to
// its object store.
func (g GitHub) Asset(ctx context.Context, version, name string) ([]byte, error) {
	base := g.BaseURL
	if base == "" {
		base = ReleaseBaseURL
	}
	body, err := httpAsset(ctx, g.Client, base, version, name)
	if errors.Is(err, errAssetNotFound) {
		return nil, refuse(ErrMissingAsset, nil, "release %s has no %s on runsheet/mesh (404: not published there, or not a signed release)", version, name)
	}
	return body, err
}

// Release is one version's binary for this OS/arch and the signed sums
// that vouch for it. Nothing in it is trusted until Verify says so.
type Release struct {
	Version string
	Asset   string // mesh-<os>-<arch>
	Binary  []byte
	Sums    []byte // SHA256SUMS
	Bundle  []byte // SHA256SUMS.sigstore.json
}

// Fetch downloads version's binary for goos/goarch, SHA256SUMS and its
// Sigstore bundle from src. It does not verify them.
func Fetch(ctx context.Context, src Source, version, goos, goarch string) (*Release, error) {
	if version == "" {
		return nil, errors.New("selfupdate: no version to fetch")
	}
	rel := &Release{Version: version, Asset: AssetName(goos, goarch)}
	for _, a := range []struct {
		name string
		dst  *[]byte
	}{
		{SumsAsset, &rel.Sums},
		{BundleAsset, &rel.Bundle},
		{rel.Asset, &rel.Binary},
	} {
		b, err := src.Asset(ctx, version, a.name)
		if err != nil {
			return nil, err
		}
		*a.dst = b
	}
	return rel, nil
}
