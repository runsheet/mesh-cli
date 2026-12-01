package nodev1

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"projectmesh.io/mesh-cli/internal/meshapi"
)

// A replacement build whose brief carries a checkpoint moves its
// checkout onto the checkpoint's own work ref, never the base, and
// resumes the checkpoint's own session when the lease's own harness
// still matches the one that made it (goal
// a-build-session-checkpoints-after-each-push-and-carries-its-generation,
// item 2).
func TestAReplacementBuildResumesFromTheBriefsCheckpoint(t *testing.T) {
	var head, resume string
	sess := &stubSession{result: SessionResult{SessionID: "sess-new"}}
	sess.inspect = func(spec SessionSpec) {
		out, _ := sessionGit(spec.Workspace, "rev-parse", "HEAD")
		head, resume = strings.TrimSpace(out), spec.Resume
	}
	g := newRig(t, sess)
	cpSHA := pushOnTop(t, g, "refs/heads/mesh/checkpoint")
	g.offer(t, func(b *meshapi.Brief) {
		writeBrief(b)
		b.Checkpoint = &meshapi.Checkpoint{Head: cpSHA, WorkRef: "refs/heads/mesh/checkpoint", SessionRef: "sess-earlier", Adapter: HarnessClaudeCode}
	})
	if err := run(t, g, context.Background()); err != nil {
		t.Fatal(err)
	}
	if head != cpSHA {
		t.Fatalf("the checkout is at %s, want the checkpoint's %s (never the base)", head, cpSHA)
	}
	if resume != "sess-earlier" {
		t.Fatalf("the session resumed %q, want the checkpoint's own session sess-earlier", resume)
	}
}

// A replacement build with no checkpoint, and one whose checkpoint
// names a work ref the code host no longer has, both fall back to the
// base — but the prompt still carries the record's own notes and
// branch state, not a bare base checkout.
func TestAReplacementBuildWithNoUsableCheckpointStartsFreshWithTheRecordsNotes(t *testing.T) {
	for _, tc := range []struct {
		name  string
		mut   func(b *meshapi.Brief, earlier string)
		wants func(earlier string) string
	}{
		{
			name: "no checkpoint, but the record remembers a push that is gone now",
			mut: func(b *meshapi.Brief, earlier string) {
				b.Pushed = []meshapi.BriefPushed{{Ref: "refs/heads/mesh/gone", SHA: earlier, LeaseN: 1}}
			},
			wants: func(earlier string) string {
				return "An earlier lease (lease 1) pushed mesh/gone at " + earlier[:12]
			},
		},
		{
			name: "a checkpoint whose work ref is gone",
			mut: func(b *meshapi.Brief, earlier string) {
				b.Checkpoint = &meshapi.Checkpoint{Head: earlier, WorkRef: "refs/heads/mesh/checkpoint-gone", SessionRef: "sess-earlier", Adapter: HarnessClaudeCode}
			},
			wants: func(earlier string) string {
				return "The job's record names an earlier checkpoint at " + earlier[:12] + " on mesh/checkpoint-gone"
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var head, prompt string
			sess := &stubSession{result: SessionResult{SessionID: "sess-fresh"}}
			sess.inspect = func(spec SessionSpec) {
				out, _ := sessionGit(spec.Workspace, "rev-parse", "HEAD")
				head, prompt = strings.TrimSpace(out), spec.Prompt
			}
			g := newRig(t, sess)
			// a commit that once existed on some other ref, so the
			// record can name a real sha without it being reachable
			// from the fixture's own head
			earlier := pushOnTop(t, g, "refs/heads/mesh/scratch")
			g.offer(t, func(b *meshapi.Brief) {
				writeBrief(b)
				tc.mut(b, earlier)
			})
			if err := run(t, g, context.Background()); err != nil {
				t.Fatal(err)
			}
			if head != g.github.head {
				t.Fatalf("the checkout is at %s, want the base %s (no checkpoint or pushed ref was usable)", head, g.github.head)
			}
			wants := tc.wants(earlier)
			if !strings.Contains(prompt, wants) {
				t.Fatalf("the prompt does not say %q:\n%s", wants, prompt)
			}
			if !strings.Contains(prompt, "Your working directory is a checkout of") {
				t.Fatalf("the prompt does not say where the checkout is:\n%s", prompt)
			}
		})
	}
}

// A checkpoint whose own adapter differs from the lease's own never
// resumes the session it names — a harness's --resume is its own
// session id in its own format, meaningless to the other one — and
// says so once, in the lease's own progress note.
func TestAReplacementBuildWithADifferentAdapterStartsFreshAndSaysSo(t *testing.T) {
	var resume string
	sess := &stubSession{result: SessionResult{SessionID: "sess-new"}}
	sess.inspect = func(spec SessionSpec) { resume = spec.Resume }
	g := newRig(t, sess)
	cpSHA := pushOnTop(t, g, "refs/heads/mesh/checkpoint")
	job := g.offer(t, func(b *meshapi.Brief) {
		writeBrief(b)
		b.Checkpoint = &meshapi.Checkpoint{Head: cpSHA, WorkRef: "refs/heads/mesh/checkpoint", SessionRef: "sess-earlier", Adapter: "codex"}
	})
	if err := run(t, g, context.Background()); err != nil {
		t.Fatal(err)
	}
	if resume != "" {
		t.Fatalf("the session resumed %q, want a fresh session: the checkpoint's adapter differs", resume)
	}
	lease := g.fake.LeaseOf(job)
	calls := g.fake.Calls("progress")
	var notes []string
	for _, c := range calls {
		var req meshapi.ProgressRequest
		if err := json.Unmarshal(c.Body, &req); err != nil {
			t.Fatalf("progress call: %v", err)
		}
		if c.LeaseID != lease {
			t.Errorf("a progress call names lease %q, want %s", c.LeaseID, lease)
		}
		notes = append(notes, req.Note)
	}
	if len(notes) != 1 || notes[0] != "session not resumed (adapter changed)" {
		t.Fatalf("the progress notes are %+v, want exactly one: %q", notes, "session not resumed (adapter changed)")
	}
}
