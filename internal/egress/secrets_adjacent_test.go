package egress

import (
	"encoding/json"
	"io"
	"strings"
	"testing"
	"testing/iotest"
)

// between is what can split two ids, or come before one: a character of
// one byte, one of several, and those JSON writes as an escape.
var between = []string{" ", ",", `"`, "\n", "\r\n", "\t", "<", "\x1b", "\u00a0", "\u201c", "\u2028"}

// asJSON is text as a model request carries it.
func asJSON(t *testing.T, text string) string {
	t.Helper()
	b, err := json.Marshal(map[string]string{"content": text})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestARealKeyIDIsFoundWhateverIsBeforeIt: alone or beside documentation
// ids, as raw text, as JSON and as JSON inside JSON.
func TestARealKeyIDIsFoundWhateverIsBeforeIt(t *testing.T) {
	for _, sep := range between {
		for name, ids := range map[string][]string{
			"alone":                 {madeUpKeyID},
			"documentation first":   {docKeyID, madeUpKeyID},
			"real first":            {madeUpKeyID, docKeyID},
			"after several of them": {docKeyID, docKeyID, madeUpKeyID},
		} {
			raw := "ids" + sep + strings.Join(ids, sep) + sep
			for form, body := range map[string]string{"raw": raw, "json": asJSON(t, raw), "json in json": asJSON(t, asJSON(t, raw))} {
				label, match, ok := FindKnownSecretMatch([]byte(body))
				if !ok || label != SecretAWSAccessKeyID || string(match) != madeUpKeyID {
					t.Errorf("%s, split by %q, %s: got %q %q %v, want the real-shaped id", name, sep, form, label, match, ok)
				}
				// and when the body arrives a byte at a time
				s := ScanBody(io.NopCloser(iotest.OneByteReader(strings.NewReader(body))), FindKnownSecret, func() int { return MaxKnownSecretLen }, nil)
				if _, err := io.ReadAll(s); err == nil {
					t.Errorf("%s, split by %q, %s: a streamed body passed", name, sep, form)
				}
			}
		}
	}
}

func TestDocumentationKeyIDsAlonePassWhateverIsBetweenThem(t *testing.T) {
	for _, sep := range between {
		for _, end := range []string{"", sep} {
			raw := "ids" + sep + docKeyID + sep + docKeyID + end
			for form, body := range map[string]string{"raw": raw, "json": asJSON(t, raw)} {
				if label, ok := FindKnownSecret([]byte(body)); ok {
					t.Errorf("split by %q, ending %q, %s: refused as %q", sep, end, form, label)
				}
			}
		}
	}
}

// colourPrefixes: an ANSI escape sequence a key id can sit directly
// after — an SGR colour code, a reset code, and grep --color's own
// chained SGR-then-erase pair.
var colourPrefixes = []string{
	"\x1b[01;31m",
	"\x1b[0m",
	"\x1b[01;31m\x1b[K",
}

// encodedPrefixes: a URL-encoded or JS-escaped byte a key id can sit
// directly after.
var encodedPrefixes = []string{"%3D", "%20", "\\x3d", "\\v", "\\0"}

// checkAdjacent checks that a real key id placed directly after each of
// prefixes is found in raw text, as JSON, as JSON inside JSON and
// streamed a byte at a time, with the matched bytes equal to
// madeUpKeyID exactly.
func checkAdjacent(t *testing.T, prefixes []string) {
	t.Helper()
	for _, prefix := range prefixes {
		raw := "ids " + prefix + madeUpKeyID + " "
		for form, body := range map[string]string{"raw": raw, "json": asJSON(t, raw), "json in json": asJSON(t, asJSON(t, raw))} {
			label, match, ok := FindKnownSecretMatch([]byte(body))
			if !ok || label != SecretAWSAccessKeyID || string(match) != madeUpKeyID {
				t.Errorf("after %q, %s: got %q %q %v, want the real-shaped id", prefix, form, label, match, ok)
			}
			s := ScanBody(io.NopCloser(iotest.OneByteReader(strings.NewReader(body))), FindKnownSecret, func() int { return MaxKnownSecretLen }, nil)
			if _, err := io.ReadAll(s); err == nil {
				t.Errorf("after %q, %s: a streamed body passed", prefix, form)
			}
		}
	}
}

// TestARealKeyIDIsFoundAfterATerminalColourCode: an SGR colour code, a
// reset code, and grep --color's own chained SGR-then-erase pair all
// end in a letter, the same way a line break's own escape does.
func TestARealKeyIDIsFoundAfterATerminalColourCode(t *testing.T) {
	checkAdjacent(t, colourPrefixes)
}

// TestARealKeyIDIsFoundAfterAnEncodedCharacter: a URL-encoded or
// JS-escaped byte ends in a letter or digit the same way.
func TestARealKeyIDIsFoundAfterAnEncodedCharacter(t *testing.T) {
	checkAdjacent(t, encodedPrefixes)
}

// TestDocumentationKeyIDsPassAfterAColourCodeOrAnEncodedCharacter: a
// documentation id, ending EXAMPLE, is never flagged, colour code or
// encoded character before it or not.
func TestDocumentationKeyIDsPassAfterAColourCodeOrAnEncodedCharacter(t *testing.T) {
	for _, prefix := range append(append([]string{}, colourPrefixes...), encodedPrefixes...) {
		docRaw := "ids " + prefix + docKeyID + " "
		for form, body := range map[string]string{"raw": docRaw, "json": asJSON(t, docRaw)} {
			if label, ok := FindKnownSecret([]byte(body)); ok {
				t.Errorf("documentation id after %q, %s: refused as %q", prefix, form, label)
			}
		}
	}
}

// TestAKeyShapeInsideARunIsNotAnID: the escapes open no way into base64.
func TestAKeyShapeInsideARunIsNotAnID(t *testing.T) {
	for _, before := range []string{"n", "An", "u00a0", "+", "/"} {
		if label, ok := FindKnownSecret([]byte(" Q" + before + madeUpKeyID + "Q ")); ok {
			t.Errorf("after %q: refused as %q", before, label)
		}
		if label, ok := FindKnownSecret([]byte(" Q" + before + madeUpKeyID + " ")); ok {
			t.Errorf("after %q, ending a run: refused as %q", before, label)
		}
	}
}
