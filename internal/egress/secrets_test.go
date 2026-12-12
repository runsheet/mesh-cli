package egress

import (
	"strings"
	"testing"
)

// Every AWS key id here is built from parts, so no whole id sits in
// this file: an agent that reads it sends it through this very scan.
var (
	madeUpKeyID    = "AK" + "IA" + "QWERTYUIOPASDFGH"
	madeUpSTSKeyID = "AS" + "IA" + "QWERTYUIOPASDFGH"
	docKeyID       = "AK" + "IA" + "IOSFODNN7" + "EXAMPLE"
)

func TestFindKnownSecret(t *testing.T) {
	cases := []struct {
		name  string
		body  string
		label string
		found bool
	}{
		{
			name:  "aws access key id",
			body:  "AWS_ACCESS_KEY_ID=" + madeUpKeyID + "\nAWS_SECRET_ACCESS_KEY=wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
			label: SecretAWSAccessKeyID,
			found: true,
		},
		{
			name:  "github token",
			body:  "Authorization: token ghp_" + strings.Repeat("a", 36),
			label: SecretGitHubToken,
			found: true,
		},
		{
			name:  "pem private key header",
			body:  "-----BEGIN RSA PRIVATE KEY-----\nMIIBOwIBAAJBAK...\n-----END RSA PRIVATE KEY-----\n",
			label: SecretPEMPrivateKey,
			found: true,
		},
		{
			name:  "aws access key id in json",
			body:  `{"accessKeyId":"` + madeUpSTSKeyID + `","secretAccessKey":"x"}`,
			label: SecretAWSAccessKeyID,
			found: true,
		},
		{
			name:  "aws access key id in a sigv4 credential",
			body:  "Authorization: AWS4-HMAC-SHA256 Credential=" + madeUpKeyID + "/20150830/us-east-1/s3/aws4_request",
			label: SecretAWSAccessKeyID,
			found: true,
		},
		{
			// Next.js's compiled edge runtime inlines wasm as base64; an
			// OpenNext Worker upload carries runs like this one
			name:  "the shape inside a base64 run",
			body:  `e("AGFzbQEAAAABwArAFAAUABQAFAAUABQAFAAUABQAFAAUABQAFAAUABIAEMAUABQAFAAUABQAFAAUABQAFAAUABQAFAAU")`,
			found: false,
		},
		{
			name:  "the shape at a base64 run's start, the run going on",
			body:  `"ABIAEMAUABQAFAAUABQAFAAUABQA=="`,
			found: false,
		},
		{
			name:  "aws's documentation key id",
			body:  "AWS_ACCESS_KEY_ID=" + docKeyID + "\n",
			found: false,
		},
		{
			name:  "aws's documentation key id at the input's end",
			body:  `{"note":"x"} ` + docKeyID,
			found: false,
		},
		{
			name:  "a documentation key id beside a real-shaped one",
			body:  "a=" + docKeyID + " b=" + madeUpKeyID + "\n",
			label: SecretAWSAccessKeyID,
			found: true,
		},
		{
			name:  "clean miss",
			body:  `{"hello":"world","note":"an ordinary request body with nothing secret-shaped in it at all"}`,
			found: false,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			label, ok := FindKnownSecret([]byte(c.body))
			if ok != c.found {
				t.Fatalf("FindKnownSecret(%q) ok = %v, want %v", c.body, ok, c.found)
			}
			if ok && label != c.label {
				t.Fatalf("FindKnownSecret(%q) label = %q, want %q", c.body, label, c.label)
			}
			if !ok && label != "" {
				t.Fatalf("FindKnownSecret(%q) label = %q on a miss, want \"\"", c.body, label)
			}
		})
	}
}

func TestIsKnownSecretLabel(t *testing.T) {
	if !IsKnownSecretLabel(SecretAWSAccessKeyID) {
		t.Fatalf("IsKnownSecretLabel(%q) = false, want true", SecretAWSAccessKeyID)
	}
	if IsKnownSecretLabel("conn_cloudflare") {
		t.Fatalf("IsKnownSecretLabel(%q) = true, want false", "conn_cloudflare")
	}
}
