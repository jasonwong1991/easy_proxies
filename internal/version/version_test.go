package version

import (
	"strings"
	"testing"
)

func TestCompareOrdersSemanticVersions(t *testing.T) {
	cases := []struct {
		left, right string
		want        int
	}{
		{"v3.3.0", "v3.4.0", -1},
		{"v3.10.0", "v3.9.0", 1},
		{"3.3.0", "v3.3.0", 0},
		{"v3.3", "v3.3.0", 0},
		{"v3.3.1", "v3.3.0", 1},
		{"v3.4.0-rc.1", "v3.4.0", -1},
		{"v3.4.0", "v3.4.0-rc.1", 1},
		{"v3.4.0-rc.1", "v3.4.0-rc.2", -1},
		{"v3.3.0+build7", "v3.3.0", 0},
	}
	for _, tc := range cases {
		got, ok := Compare(tc.left, tc.right)
		if !ok || got != tc.want {
			t.Errorf("Compare(%q, %q) = %d, %v; want %d, true", tc.left, tc.right, got, ok, tc.want)
		}
	}
}

func TestCompareRejectsUnparsableVersions(t *testing.T) {
	for _, pair := range [][2]string{{"dev", "v3.4.0"}, {"v3.4.0", "dev"}, {"", "v1.0.0"}, {"v1.0.0", "latest"}, {"v1.x.0", "v1.0.0"}} {
		if got, ok := Compare(pair[0], pair[1]); ok {
			t.Errorf("Compare(%q, %q) = %d, true; want unparsable", pair[0], pair[1], got)
		}
	}
}

func TestStringReportsVersionAsSecondField(t *testing.T) {
	original := Version
	t.Cleanup(func() { Version = original })
	Version = "v3.3.0"
	if current := Current(); current != "v3.3.0" {
		t.Fatalf("Current() = %q, want v3.3.0", current)
	}
	fields := strings.Fields(String())
	if len(fields) < 2 || fields[0] != "easy_proxies" || fields[1] != "v3.3.0" {
		t.Fatalf("String() = %q, want easy_proxies v3.3.0 ...", String())
	}
}
