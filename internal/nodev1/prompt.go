package nodev1

import (
	"fmt"
	"sort"
	"strings"

	"projectmesh.io/mesh-cli/internal/meshapi"
)

// Prompt is a lease's prompt: the kind's guidance, as the product wrote
// it, then the job's facts and how it reaches its product. Mesh carries
// no content of the work itself; the session reads it with the product's
// brief tool.
func Prompt(b *meshapi.Brief) string {
	return leasePrompt(b, nil)
}

// leasePrompt is Prompt for a lease whose checkout starts from resumed —
// what an earlier lease of the job pushed — when not nil.
func leasePrompt(b *meshapi.Brief, resumed *resumePoint) string {
	var sb strings.Builder
	if g := strings.TrimSpace(b.Guidance); g != "" {
		sb.WriteString(g)
		sb.WriteString("\n\n")
	}
	sb.WriteString("## This job\n\n")
	fmt.Fprintf(&sb, "You are running job %s, a %s job for %s (tenant %s), about %s %s.\n",
		b.JobID, b.Kind, b.Product, b.Tenant, b.Subject.Type, b.Subject.ID)
	if b.Handbacks > 0 {
		fmt.Fprintf(&sb, "It was handed back %d time(s) before; start from what the product's brief says now.\n", b.Handbacks)
	}
	names := make([]string, 0, len(b.Servers))
	for _, s := range b.Servers {
		names = append(names, s.Name)
	}
	sort.Strings(names)
	if len(names) > 0 {
		fmt.Fprintf(&sb, "The product's tools are on the MCP server(s) %s.\n", strings.Join(names, ", "))
	}
	if b.BriefTool != "" {
		fmt.Fprintf(&sb, "Start by calling `%s` for the work.\n", b.BriefTool)
	}
	if b.FinishTool != "" {
		fmt.Fprintf(&sb, "When the work is done, call `%s`", b.FinishTool)
		if len(b.FinishSchema) > 0 {
			fmt.Fprintf(&sb, " with an input matching this JSON schema: %s", strings.TrimSpace(string(b.FinishSchema)))
		}
		sb.WriteString(", then stop.\n")
	}
	if b.Code != nil && b.Code.Repo.FullName != "" {
		if resumed == nil {
			fmt.Fprintf(&sb, "Your working directory is a checkout of %s at %s.\n", b.Code.Repo.FullName, shortSHA(b.Code.BaseSHA))
			if notes := recordOf(b); notes != "" {
				sb.WriteString(notes)
			}
		} else {
			by := "An earlier run of this job"
			if resumed.LeaseN > 0 {
				by = fmt.Sprintf("An earlier run of this job (lease %d)", resumed.LeaseN)
			}
			fmt.Fprintf(&sb, "Your working directory is a checkout of %s. %s already pushed %s, at %s, and the checkout starts from that push, not from the base %s: build on what it did, and push only on top of it.\n",
				b.Code.Repo.FullName, by, strings.TrimPrefix(resumed.Ref, "refs/heads/"), shortSHA(resumed.SHA), shortSHA(b.Code.BaseSHA))
		}
	}
	if b.Git != nil && b.Git.Repo != "" && len(b.Git.ReadRepos) > 0 {
		fmt.Fprintf(&sb, "You may fetch, read-only, %s through the same git relay as your checkout's origin: the origin's URL with <repo>.git in place of its own; a push to one is refused.\n", strings.Join(b.Git.ReadRepos, ", "))
	}
	return sb.String()
}

// recordOf is the job's record's own notes for a fresh session whose
// checkout could not resume from anything (checkout.go: no checkpoint,
// one whose work ref is gone, or the lease is not a write lease) — the
// branch state the checkout itself leaves out, so the session starts
// with the record's facts in the prompt rather than a bare base
// checkout (goal
// a-build-session-checkpoints-after-each-build-and-carries-its-generation,
// item 2). "" when the record has nothing to add.
func recordOf(b *meshapi.Brief) string {
	var lines []string
	if c := b.Checkpoint; c != nil && c.Head != "" {
		lines = append(lines, fmt.Sprintf("The job's record names an earlier checkpoint at %s on %s, but this session does not resume from it.",
			shortSHA(c.Head), strings.TrimPrefix(c.WorkRef, "refs/heads/")))
	}
	if n := len(b.Pushed); n > 0 {
		p := b.Pushed[n-1]
		lines = append(lines, fmt.Sprintf("An earlier lease (lease %d) pushed %s at %s; this checkout does not build on it.",
			p.LeaseN, strings.TrimPrefix(p.Ref, "refs/heads/"), shortSHA(p.SHA)))
	}
	if len(lines) == 0 {
		return ""
	}
	return strings.Join(lines, " ") + "\n"
}

func shortSHA(s string) string {
	if len(s) > 12 {
		return s[:12]
	}
	return s
}
