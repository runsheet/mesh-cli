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

// SourceOf names the tool call whose result (or, failing that, whose own
// input) carried a match, and the path that tool's known field named;
// never the match itself, and nothing at all for plain text or a body
// that is not a Messages-API request.
func TestSourceOf(t *testing.T) {
	use := func(id, name, input string) string {
		return `{"type":"tool_use","id":"` + id + `","name":"` + name + `","input":` + input + `}`
	}
	result := func(id, content string) string {
		return `{"type":"tool_result","tool_use_id":"` + id + `","content":"` + content + `"}`
	}
	msgs := func(blocks ...string) string {
		return `{"model":"m","messages":[{"role":"assistant","content":[` + strings.Join(blocks, ",") + `]}]}`
	}
	cases := []struct {
		name, body, want string
	}{
		{"a Read's result names its file", msgs(use("t1", "Read", `{"file_path":"/repo/.env"}`), result("t1", "KEY="+madeUpKeyID)), "the tool Read (/repo/.env)"},
		{"an MCP tool's result names the tool", msgs(use("t1", "mcp__conform__brief", `{}`), result("t1", "x "+madeUpKeyID)), "the tool mcp__conform__brief"},
		{"a Bash's result names the tool alone", msgs(use("t1", "Bash", `{"command":"cat creds"}`), result("t1", madeUpKeyID)), "the tool Bash"},
		{"a Write's own input names its file", msgs(use("t1", "Write", `{"file_path":"cfg.ini","content":"k=`+madeUpKeyID+`"}`)), "the tool Write (cfg.ini)"},
		{"the result that holds it, not another", msgs(use("t1", "Read", `{"file_path":"a"}`), use("t2", "Read", `{"file_path":"b"}`), result("t1", "clean"), result("t2", madeUpKeyID)), "the tool Read (b)"},
		{"plain text names nothing", `{"messages":[{"role":"user","content":"k ` + madeUpKeyID + `"}]}`, ""},
		{"a body that is not a request names nothing", `not json ` + madeUpKeyID, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, match, ok := FindKnownSecretMatch([]byte(c.body))
			if !ok {
				t.Fatal("no match")
			}
			if string(match) != madeUpKeyID {
				t.Fatalf("matched %q, want the id alone", match)
			}
			got := SourceOf([]byte(c.body), match).String()
			if got != c.want {
				t.Fatalf("source %q, want %q", got, c.want)
			}
			if strings.Contains(got, madeUpKeyID) {
				t.Fatalf("the source %q carries the value", got)
			}
		})
	}
}
