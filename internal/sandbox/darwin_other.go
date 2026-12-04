//go:build !darwin

package sandbox

import "errors"

// ErrDarwinOnly is NewDarwinRuntime's answer anywhere but darwin: a
// lease's own macOS user (ADR-007's darwin amendment, darwin.go) is
// nowhere else to make. It exists so the rest of internal/sandbox, and
// every non-darwin build of mesh-cli, keep compiling without the
// darwin-tagged file.
var ErrDarwinOnly = errors.New("sandbox: the darwin runtime runs only on darwin")

// NewDarwinRuntime refuses everywhere but darwin; darwin.go's own
// build-tagged file is what a Mac mini gets instead.
func NewDarwinRuntime() (Runtime, error) {
	return nil, ErrDarwinOnly
}
