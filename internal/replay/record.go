// Package replay replays a past build job's session from its own
// record, in a fresh sandbox, and reports whether it reproduces the
// job's diff (adr-054).
package replay

// Record is what a past build job did, kept once and read again to
// replay it: the repository and commit its session started from, the
// session's first message, the environment its session held (never the
// node's own — Run passes it on as the replayed session's whole
// environment, nothing added), and the diff the job's session produced.
type Record struct {
	// JobID names the job this record is of, for a replay's own
	// reporting; Run does not read it.
	JobID string `json:"job_id,omitempty"`
	// Repo is the git repository the job ran against: a local path (a
	// clone or mirror) Run can check out from with no network and no
	// credential of its own.
	Repo string `json:"repo"`
	// BaseSHA is the commit the job's workspace was checked out at.
	BaseSHA string `json:"base_sha"`
	// Prompt is the session's first message.
	Prompt string `json:"prompt"`
	// Env is the session's own KEY=VALUE environment entries, exactly as
	// the job's session held them. A replay's session runs on Env alone:
	// none of the node's own variables reach it.
	Env []string `json:"env,omitempty"`
	// Diff is the job's own diff: `git diff --cached <BaseSHA>` once its
	// session ended and every change (staged, unstaged and untracked)
	// was added to the index.
	Diff string `json:"diff"`
}
