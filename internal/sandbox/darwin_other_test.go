//go:build !darwin

package sandbox

import (
	"errors"
	"testing"
)

// TestNewDarwinRuntimeRefusesOffDarwin proves the cross-platform stub
// (darwin_other.go) that the Linux validation sandbox, and every other
// non-darwin build, compiles in place of darwin.go's real
// DarwinRuntime.
func TestNewDarwinRuntimeRefusesOffDarwin(t *testing.T) {
	rt, err := NewDarwinRuntime()
	if rt != nil {
		t.Fatalf("NewDarwinRuntime: got a Runtime off darwin: %v", rt)
	}
	if !errors.Is(err, ErrDarwinOnly) {
		t.Fatalf("NewDarwinRuntime: got err %v, want ErrDarwinOnly", err)
	}
}
