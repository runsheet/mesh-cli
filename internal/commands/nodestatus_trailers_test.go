package commands

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

// `mesh node status` names the day's count of commits the push tool
// stripped a Claude co-author trailer from, once there is one, and says
// nothing of it before.
func TestNodeStatusNamesTheTrailerCount(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	v1, err := v1RunState()
	if err != nil {
		t.Fatal(err)
	}
	status := func() string {
		var out bytes.Buffer
		nodeStatusCmd.SetOut(&out)
		defer nodeStatusCmd.SetOut(nil)
		if err := nodeStatusCmd.RunE(nodeStatusCmd, nil); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	if got := status(); strings.Contains(got, "co-author trailer") {
		t.Fatalf("status before any strip: %q", got)
	}
	if err := v1.NoteTrailerStripped(time.Now(), 2); err != nil {
		t.Fatal(err)
	}
	want := "Today the push tool removed a Claude co-author trailer from 2 commit(s)."
	if got := status(); !strings.Contains(got, want) {
		t.Fatalf("status after a strip: %q, want %q", got, want)
	}
	lines, _ := v1StatusLines(v1, time.Now())
	if !strings.Contains(strings.Join(lines, "\n"), want) {
		t.Fatalf("v1StatusLines = %v, want %q", lines, want)
	}
}
