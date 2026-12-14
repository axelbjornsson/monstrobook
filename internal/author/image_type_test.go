package author

import "testing"

func TestIsRasterImage(t *testing.T) {
	for kind, want := range map[string]bool{
		"image/jpeg":                   true,
		"IMAGE/PNG; charset=binary":    true,
		"image/svg+xml":                false,
		"image/svg+xml; charset=utf-8": false,
		"Image/SVG+XML":                false,
		"text/html":                    false,
		"":                             false,
	} {
		if got := isRasterImage(kind); got != want {
			t.Errorf("%q: %v", kind, got)
		}
	}
}
