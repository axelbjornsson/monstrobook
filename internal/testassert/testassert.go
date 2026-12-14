// Package testassert provides minimal, dependency-free test assertion helpers.
// It imports only the standard library testing package so any package in the
// module can use it without introducing import cycles.
package testassert

import "testing"

// NoError fails the test immediately via t.Fatal(err) if err is non-nil.
func NoError(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
