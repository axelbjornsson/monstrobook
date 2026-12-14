package text

import (
	"encoding/json"
	"fmt"
	"os"
	"sync"
	"testing"

	"monstrobook/internal/testassert"
)

type fixture struct {
	Pairs [][4]json.RawMessage `json:"pairs"`
}

// TestMatchesNode compares every recorded pair with the sign Node's
// localeCompare / numeric-base Intl.Collator produced.
func TestMatchesNode(t *testing.T) {
	raw, err := os.ReadFile("testdata/collation.json")
	testassert.NoError(t, err)
	var f fixture
	testassert.NoError(t, json.Unmarshal(raw, &f))
	if len(f.Pairs) == 0 {
		t.Fatal("empty fixture")
	}
	bad := 0
	for _, p := range f.Pairs {
		var a, b string
		var locale, natural int
		_ = json.Unmarshal(p[0], &a)
		_ = json.Unmarshal(p[1], &b)
		_ = json.Unmarshal(p[2], &locale)
		_ = json.Unmarshal(p[3], &natural)
		if got := LocaleCompare(a, b); got != locale {
			bad++
			t.Errorf("LocaleCompare(%q, %q) = %d, node %d", a, b, got, locale)
		}
		if got := NaturalBaseCompare(a, b); got != natural {
			bad++
			t.Errorf("NaturalBaseCompare(%q, %q) = %d, node %d", a, b, got, natural)
		}
		if bad > 30 {
			t.Fatal("too many mismatches")
		}
	}
}

func TestPrefixes(t *testing.T) {
	if got := fmt.Sprint(ParsePrefixes(nil)); got != "[the a]" {
		t.Fatalf("default = %v", got)
	}
	if got := fmt.Sprint(ParsePrefixes([]byte(`{"sortingPrefixes":["le",3,"la"]}`))); got != "[le la]" {
		t.Fatalf("custom = %v", got)
	}
	if got := ParsePrefixes([]byte(`{"sortingPrefixes":[]}`)); len(got) != 0 {
		t.Fatalf("empty list = %v", got)
	}
	for in, want := range map[string][2]string{"The Hobbit": {"Hobbit", "Hobbit, The"}, "the": {"the", "the"}, "Theory": {"Theory", "Theory"}, "A  b": {" b", " b, A"}} {
		if got := TitleIgnorePrefix(in, []string{"the", "a"}); got != want[0] {
			t.Errorf("column %q -> %q, want %q", in, got, want[0])
		}
		if got := PrefixAtEnd(in, []string{"the", "a"}); got != want[1] {
			t.Errorf("display %q -> %q, want %q", in, got, want[1])
		}
	}
}

func TestCollateConcurrent(t *testing.T) {
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 200 {
				if LocaleCompare("alpha", "Beta") >= 0 {
					t.Error("LocaleCompare mismatch")
				}
				if NaturalBaseCompare("Book 2", "book 10") >= 0 {
					t.Error("NaturalBaseCompare mismatch")
				}
			}
		})
	}
	wg.Wait()
}
