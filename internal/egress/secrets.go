package egress

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

// FindKnownSecret (mesh-specs gap 28 item 5's amendment, generic secret
// shapes): a well-known secret's shape — an AWS access key id, a GitHub
// token or a PEM private key header — never one of the lease's own
// injected values. Seen in a call, it is refused and reported, never an
// exposure: no injected value crossed, so the job is never failed over
// it (CodeSecretSeen, unlike CodeExposed).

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
	// bytes before it. A model request is scanned as the JSON it is sent
	// as, where the line break before a key reads `\n`: an escape ends a
	// run too, though its last character is a letter or a digit (base64
	// holds no backslash). A terminal's own colour and erase codes
	// (`grep --color`'s `\x1b[01;31m\x1b[K`) and a URL-encoded or
	// JS-escaped byte (`%3D`, `\x3d`, `\v`, `\0`) end in a letter or digit
	// the same way, and tool output carries a real id straight after one
	// of them just as often as after a line break; each ends a run too.
	// JSON turns the raw escape byte itself into `\u001b`, never the
	// bytes around it, so the CSI branch below reads either form.
	{SecretAWSAccessKeyID, regexp.MustCompile(`(?:[^A-Za-z0-9+/]|\\(?:[bfnrtv0]|x[0-9A-Fa-f]{2}|u[0-9A-Fa-f]{4})|%[0-9A-Fa-f]{2}|(?:\x1b|\\u001[bB])\[[0-9;]*[A-Za-z])((?:AKIA|ABIA|ACCA|ASIA)[0-9A-Z]{16})(?:[^A-Za-z0-9]|$)`)},
	{SecretGitHubToken, regexp.MustCompile(`gh[opsur]_[0-9A-Za-z]{36,}`)},
	{SecretPEMPrivateKey, regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----`)},
}

// FindKnownSecret says which well-known secret shape b holds, if any: an
// AWS access key id, a GitHub token or a PEM private key header. A body
// with none of those shapes is a clean miss, "", false.
func FindKnownSecret(b []byte) (string, bool) {
	label, _, ok := FindKnownSecretMatch(b)
	return label, ok
}

// FindKnownSecretMatch is FindKnownSecret, also answering the bytes that
// matched: an AWS access key id's own twenty characters (the shape's
// boundary characters, which are not part of the id, dropped), or
// another shape's whole match. A caller that needs to say where the
// secret came from, never what it is, looks for this in a larger
// structure (SourceOf); FindKnownSecret itself never keeps it.
func FindKnownSecretMatch(b []byte) (label string, match []byte, ok bool) {
	for _, s := range knownSecretShapes {
		if s.label == SecretAWSAccessKeyID {
			if id, ok := awsKeyIDMatch(s.re, b); ok {
				return s.label, id, true
			}
			continue
		}
		if m := s.re.FindIndex(b); m != nil {
			return s.label, b[m[0]:m[1]], true
		}
	}
	return "", nil, false
}

// awsKeyIDMatch answers the AWS access key id b holds that is not a
// documentation one, if any. AWS's documentation ids end in EXAMPLE, and
// test fixtures across every tenant carry AWS's own; refusing them
// stopped every build and evaluate that read such a fixture
// (runsheet#8606, 2026-12-12) while runsheet's own secret scan already
// passed them. Go's regexp has no lookahead, so each match is read for
// its id.
func awsKeyIDMatch(re *regexp.Regexp, b []byte) ([]byte, bool) {
	// not FindAll: a match takes in the character after the id, and that
	// character may be the one before the next id ("doc id, real id"
	// split by a single space), which FindAll would then step over
	for at := 0; at < len(b); {
		m := re.FindSubmatchIndex(b[at:])
		if m == nil {
			break
		}
		id := b[at+m[2] : at+m[3]] // the group: the id without what is around it
		if !strings.HasSuffix(string(id), "EXAMPLE") {
			return id, true
		}
		at += m[3]
	}
	return nil, false
}

// IsKnownSecretLabel says label is one of FindKnownSecret's, never a
// lease's own injected value's ref (which is never so marked).
func IsKnownSecretLabel(label string) bool {
	return strings.HasPrefix(label, "secret:")
}

// SecretSource is where a known secret shape's match sat inside a model
// request's own messages: the tool call whose result (or, failing that,
// whose own input) carried it, and the path one of that tool's known
// fields named, when it named one.
type SecretSource struct {
	Tool string
	Path string
}

// String is src named the way a hand-back reason reads it: "" when src
// is the zero value (the match sat in plain text, or the body did not
// parse as a messages request).
func (src SecretSource) String() string {
	switch {
	case src.Tool == "":
		return ""
	case src.Path != "":
		return fmt.Sprintf("the tool %s (%s)", src.Tool, src.Path)
	default:
		return fmt.Sprintf("the tool %s", src.Tool)
	}
}

// pathField is the tool_use input field each read or write tool Claude
// Code ships names a file in, the same keys stoprules.EditTools reads
// for its own write tools, with the read-only tools' own added.
var pathField = map[string]string{
	"Edit": "file_path", "Write": "file_path", "MultiEdit": "file_path", "NotebookEdit": "notebook_path",
	"Read": "file_path", "Glob": "path", "Grep": "path",
}

// messagesBlock is the one shape this reads out of a Messages-API
// request's "messages[].content[]": a tool_use's id, name and input, or
// a tool_result's own tool_use_id and content, whichever it is.
type messagesBlock struct {
	Type      string          `json:"type"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	Content   json.RawMessage `json:"content"`
}

// SourceOf is where match sat inside a model request's body b: the
// tool_use/tool_result pair whose content held it, named by the tool
// and, when one of that tool's own input fields names a path, that
// path. The zero SecretSource when none is found — match sat in plain
// text, or b is not a Messages-API request — never an error: a model
// relay refuses the call either way, and names no source rather than a
// wrong one.
func SourceOf(b, match []byte) SecretSource {
	if len(match) == 0 {
		return SecretSource{}
	}
	var req struct {
		Messages []struct {
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if json.Unmarshal(b, &req) != nil {
		return SecretSource{}
	}
	uses := map[string]messagesBlock{}
	var blocks []messagesBlock
	for _, m := range req.Messages {
		var cs []messagesBlock
		if json.Unmarshal(m.Content, &cs) != nil {
			continue
		}
		blocks = append(blocks, cs...)
		for _, c := range cs {
			if c.Type == "tool_use" {
				uses[c.ID] = c
			}
		}
	}
	for _, c := range blocks {
		if c.Type == "tool_result" && len(c.Content) > 0 && bytes.Contains(c.Content, match) {
			if use, ok := uses[c.ToolUseID]; ok {
				return SecretSource{Tool: use.Name, Path: pathOf(use)}
			}
		}
	}
	for _, c := range blocks {
		if c.Type == "tool_use" && bytes.Contains(c.Input, match) {
			return SecretSource{Tool: c.Name, Path: pathOf(c)}
		}
	}
	return SecretSource{}
}

// pathOf is the path use's own input names, in the field its tool is
// known to name one in; "" when its tool names none, or named one that
// is not a string.
func pathOf(use messagesBlock) string {
	field, ok := pathField[use.Name]
	if !ok {
		return ""
	}
	var in map[string]any
	if json.Unmarshal(use.Input, &in) != nil {
		return ""
	}
	s, _ := in[field].(string)
	return s
}
