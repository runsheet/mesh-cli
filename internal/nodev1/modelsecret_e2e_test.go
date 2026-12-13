package nodev1

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"projectmesh.io/mesh-cli/internal/egress"
	"projectmesh.io/mesh-cli/internal/meshapi"
)

// TestModelSecretSeenNamesKindAndSourceNotValue runs a lease whose
// session sends its model a request carrying a well-known secret shape
// (an AWS access key id) inside a tool_result attributed to a Read of a
// known file: unlike the same shape in an MCP call (TestTaintAndSecretScan's
// "secret-bearing lease", which only refuses that one call and runs on),
// the model path's conversation would only resend the same content on
// its next turn, so the session is stopped and the lease handed back
// instead, its reason naming the secret's kind and the tool and path it
// came from, never the key itself (ADR-046, the model path's own
// amendment; mesh-specs gap 28 item 5).
func TestModelSecretSeenNamesKindAndSourceNotValue(t *testing.T) {
	const awsKey = "AK" + "IA" + "QWERTYUIOPASDFGH" // built from parts, and not a documentation id (those end EXAMPLE and pass)
	body := fmt.Sprintf(`{"model":"claude-haiku","messages":[`+
		`{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"Read","input":{"file_path":"/repo/.env"}}]},`+
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"AWS_ACCESS_KEY_ID=%s"}]}]}`, awsKey)

	var status int
	var answer string
	sess := &stubSession{result: SessionResult{SessionID: "sess-model-secret"}}
	sess.inspect = func(spec SessionSpec) {
		status, answer = postModel(envValue(spec.Env, "ANTHROPIC_BASE_URL"), "Bearer "+envValue(spec.Env, "CLAUDE_CODE_OAUTH_TOKEN"), body)
	}

	g := newRig(t, sess)
	job := g.offer(t, nil)
	if err := run(t, g, context.Background()); err != nil {
		t.Fatal(err)
	}

	if status != http.StatusForbidden {
		t.Fatalf("the secret-carrying model call answered %d %s, want %d", status, answer, http.StatusForbidden)
	}

	lease := g.fake.LeaseOf(job)
	if ended := g.fake.Ended(lease); ended != "hand-back" {
		t.Fatalf("the lease ended %q, want hand-back", ended)
	}
	for _, c := range g.fake.Calls("fail") {
		if c.LeaseID == lease {
			t.Fatalf("the lease was failed, not handed back: %s", c.Body)
		}
	}

	var hb meshapi.HandBackRequest
	var found bool
	for _, c := range g.fake.Calls("hand-back") {
		if c.LeaseID != lease {
			continue
		}
		if err := json.Unmarshal(c.Body, &hb); err != nil {
			t.Fatalf("unmarshalling the hand-back body: %v", err)
		}
		found = true
	}
	if !found {
		t.Fatalf("no hand-back call for lease %s", lease)
	}
	if hb.Cause != meshapi.CauseCannotRun {
		t.Fatalf("the hand-back cause is %q, want %q", hb.Cause, meshapi.CauseCannotRun)
	}
	if !strings.Contains(hb.Reason, egress.SecretAWSAccessKeyID) {
		t.Fatalf("the hand-back reason %q does not name the secret's kind %q", hb.Reason, egress.SecretAWSAccessKeyID)
	}
	if !strings.Contains(hb.Reason, "Read") || !strings.Contains(hb.Reason, "/repo/.env") {
		t.Fatalf("the hand-back reason %q does not name the tool and path the secret came from", hb.Reason)
	}
	if strings.Contains(hb.Reason, awsKey) {
		t.Fatalf("the hand-back reason %q carries the secret's own value", hb.Reason)
	}

	reps := securityReports(t, g, lease)
	var dlp []meshapi.SecurityReport
	for _, r := range reps {
		if r.Type == meshapi.ReportDLP {
			dlp = append(dlp, r)
		}
	}
	if len(dlp) != 1 || dlp[0].Verdict != meshapi.VerdictDeny || dlp[0].Rule != egress.SecretAWSAccessKeyID {
		t.Fatalf("the dlp report(s) are %+v, want exactly one denying %q", reps, egress.SecretAWSAccessKeyID)
	}
}

// postModel posts body to the model route as the session would, the
// dummy as its bearer, and answers the status and the answer's text.
func postModel(base, auth, body string) (int, string) {
	req, _ := http.NewRequest("POST", base+"/v1/messages", strings.NewReader(body))
	req.Header.Set("Authorization", auth)
	req.Header.Set("X-Api-Key", ModelDummy)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err.Error()
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}
