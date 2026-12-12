package egress

import (
	"regexp"
	"strings"
)

// FindKnownSecret (mesh-specs gap 28 item 5's amendment, generic secret
// shapes): a well-known secret's shape — an AWS access key id, a GitHub
// token or a PEM private key header — never one of the lease's own
// injected values. Seen in a call, it is refused and reported, never an
// exposure: no injected value crossed, so the job is not ended over it
// (CodeSecretSeen, unlike CodeExposed).

// Secret* are FindKnownSecret's labels, one per shape it knows.
const (
	SecretAWSAccessKeyID = "secret:aws_access_key_id"
	SecretGitHubToken    = "secret:github_token"
	SecretPEMPrivateKey  = "secret:pem_private_key"
)

// CodeSecretSeen is the relay's refusal of a call that carried a
// well-known secret shape that was never one of the lease's own
// injected values.
const CodeSecretSeen = "secret_seen"

// MaxKnownSecretLen bounds the shortest of the shapes FindKnownSecret
// knows; a stream holds back at least this many bytes so a shape split
// across a read is still found whole.
const MaxKnownSecretLen = 80

var knownSecretShapes = []struct {
	label string
	re    *regexp.Regexp
}{
	// An AWS access key id stands alone: a character that cannot
	// continue a base64 run before it, and none that continues the id
	// after. Unbounded, the shape matched inside base64 — Next.js's
	// compiled edge runtime inlines wasm as base64 (`…UABIAEMAUABQAFAAUABQA…`),
	// so every OpenNext Worker upload was refused as carrying a key
	// (GrapevineNetwork/portal's production deploy, 2026-11-25). No
	// anchors: a streamed body is scanned in windows whose edges fall
	// mid-run, so a key must show the character before it; one that is a
	// body's very first bytes is not seen. Its end may be the input's end
	// (`AWS_ACCESS_KEY_ID=AKIA…` as a file's last line): a window's edge
	// reads as a false key only where a base64 run starts exactly twenty
	// bytes before it.
	{SecretAWSAccessKeyID, regexp.MustCompile(`[^A-Za-z0-9+/](?:AKIA|ABIA|ACCA|ASIA)[0-9A-Z]{16}(?:[^A-Za-z0-9]|$)`)},
	{SecretGitHubToken, regexp.MustCompile(`gh[opsur]_[0-9A-Za-z]{36,}`)},
	{SecretPEMPrivateKey, regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----`)},
}

// FindKnownSecret says which well-known secret shape b holds, if any: an
// AWS access key id, a GitHub token or a PEM private key header. A body
// with none of those shapes is a clean miss, "", false.
func FindKnownSecret(b []byte) (string, bool) {
	for _, s := range knownSecretShapes {
		if s.label == SecretAWSAccessKeyID {
			if awsKeyIDIn(s.re, b) {
				return s.label, true
			}
			continue
		}
		if s.re.Match(b) {
			return s.label, true
		}
	}
	return "", false
}

// awsKeyIDIn says b holds an AWS access key id that is not a
// documentation one. AWS's documentation ids end in EXAMPLE, and test
// fixtures across every tenant carry AWS's own; refusing them stopped
// every build and evaluate that read such a fixture (runsheet#8606,
// 2026-12-12) while runsheet's own secret scan already passed them.
// Go's regexp has no lookahead, so each match is read for its id.
func awsKeyIDIn(re *regexp.Regexp, b []byte) bool {
	for _, m := range re.FindAllIndex(b, -1) {
		// the match carries the character before the id and, unless
		// the input ended, the one after it
		id := b[m[0]+1 : m[1]]
		if len(id) > 20 {
			id = id[:20]
		}
		if !strings.HasSuffix(string(id), "EXAMPLE") {
			return true
		}
	}
	return false
}

// IsKnownSecretLabel says label is one of FindKnownSecret's, never a
// lease's own injected value's ref (which is never so marked).
func IsKnownSecretLabel(label string) bool {
	return strings.HasPrefix(label, "secret:")
}
