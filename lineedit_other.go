//go:build !linux

package main

import "errors"

// makeRaw is unsupported off Linux; callers fall back to line-buffered input.
// (poclaw targets the Pomera / Linux; this keeps host builds compiling.)
func makeRaw(fd uintptr) (func(), error) {
	return nil, errors.New("raw mode unsupported on this platform")
}
