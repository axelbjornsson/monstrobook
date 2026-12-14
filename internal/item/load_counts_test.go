package item

import (
	"strings"
	"testing"
)

func TestBookCountsScan(t *testing.T) {
	raw := `[{"exclude":false,"metadata":{"size":100}},{"exclude":true,"metadata":{"size":50}},{"exclude":false,"metadata":{"size":25}}]`
	want := bookCounts{NumAudioFiles: 3, NumTracks: 2, AudioSize: 175}
	// >1024 bytes exercises the streaming json.NewDecoder branch in bookAudioCountsString.
	largeValid := "[" + strings.TrimSuffix(strings.Repeat(`{"exclude":false,"metadata":{"size":10}},`, 40), ",") + "]"
	if len(largeValid) <= 1024 {
		t.Fatalf("largeValid too short: %d", len(largeValid))
	}

	for name, src := range map[string]any{
		"string": raw,
		"bytes":  []byte(raw),
	} {
		var got bookCounts
		if err := got.Scan(src); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got != want {
			t.Errorf("%s: got %+v, want %+v", name, got, want)
		}
	}
	var gotLarge bookCounts
	if err := gotLarge.Scan(largeValid); err != nil {
		t.Fatalf("large-string: %v", err)
	}
	if wantLarge := (bookCounts{NumAudioFiles: 40, NumTracks: 40, AudioSize: 400}); gotLarge != wantLarge {
		t.Errorf("large-string: got %+v, want %+v", gotLarge, wantLarge)
	}

	for name, src := range map[string]any{
		"nil":                 nil,
		"empty":               "",
		"empty-array":         "  []  ",
		"malformed":           "[{bad",
		"trailing-junk":       `[{"exclude":false}] trailing`,
		"non-array-json":      `{"a":1}`,
		"large-malformed":     largeValid[:len(largeValid)-2],
		"large-trailing-junk": largeValid + " trailing",
	} {
		var got bookCounts
		if err := got.Scan(src); err != nil {
			t.Fatalf("%s: unexpected error %v", name, err)
		}
		if got != (bookCounts{}) {
			t.Errorf("%s: got %+v, want zero", name, got)
		}
	}

	var bad bookCounts
	if err := bad.Scan(123); err == nil {
		t.Error("expected error on non-string/bytes type")
	}
}
