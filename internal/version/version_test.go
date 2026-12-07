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
		{"V3", "v3.0.0", 0},
		{"V3.3", "v3.3.0", 0},
		{"v3.4.0-rc.2", "v3.4.0-rc.10", -1},
		{"v3.4.0-rc.999999999999999999999999", "v3.4.0-rc.1000000000000000000000000", -1},
		{"v3.4.0-1", "v3.4.0-alpha", -1},
		{"v3.4.0-alpha", "v3.4.0-alpha.1", -1},
		{"v3.4.0-alpha.1", "v3.4.0-alpha.beta", -1},
		{"v3.4.0-alpha.beta", "v3.4.0-beta", -1},
		{"v3.4.0-beta", "v3.4.0-beta.2", -1},
		{"v3.4.0-beta.2", "v3.4.0-beta.11", -1},
		{"v3.4.0-beta.11", "v3.4.0-rc.1", -1},
		{"v3.4.0-rc.2+build.01", "v3.4.0-rc.2+different.99", 0},
		{"v3.4.0+build.01", "v3.4.0+build.99", 0},
		{"v3.4.0-01a", "v3.4.0-1a", -1},
		{"v3.4.0-RC", "v3.4.0-rc", -1},
		{"v999999999999999999999999.0.0", "v1000000000000000000000000.0.0", -1},
	}
	for _, tc := range cases {
		got, ok := Compare(tc.left, tc.right)
		if !ok || got != tc.want {
			t.Errorf("Compare(%q, %q) = %d, %v; want %d, true", tc.left, tc.right, got, ok, tc.want)
		}
		if got, ok := Compare(tc.right, tc.left); !ok || got != -tc.want {
			t.Errorf("Compare(%q, %q) = %d, %v; want %d, true", tc.right, tc.left, got, ok, -tc.want)
		}
	}
}

func TestCompareRejectsUnparsableVersions(t *testing.T) {
	invalid := []string{
		"", "dev", "latest", "v", "V", "vV1.0.0", "Vv1.0.0", "vv1.0.0",
		"v1.x.0", "1.2.3.4", "1..3", ".1", "1.", "1.2.",
		"-1.2.3", "+1.2.3", "1.-2.3", "1.+2.3", "01.2.3", "1.02.3", "1.2.03",
		"1.2.3-", "1.2.3-rc.", "1.2.3-.rc", "1.2.3-rc..1", "1.2.3-rc.01", "1.2.3-00",
		"1.2.3-rc_1", "1.2.3-rc/1", "1.2.3-预览", "1.2.3-rc 1",
		"1.2.3+", "1.2.3+build.", "1.2.3+.build", "1.2.3+build..1", "1.2.3+build+1",
		"1.2.3+build_1", "1.2.3+build/1", "1.2.3+构建", "1.2.3+build 1", "1. 2.3",
	}
	for _, value := range invalid {
		for _, pair := range [][2]string{{value, "v1.0.0"}, {"v1.0.0", value}} {
			if got, ok := Compare(pair[0], pair[1]); ok {
				t.Errorf("Compare(%q, %q) = %d, true; want unparsable", pair[0], pair[1], got)
			}
		}
		if IsPrerelease(value) {
			t.Errorf("IsPrerelease(%q) = true; want false", value)
		}
	}
}

func TestIsPrerelease(t *testing.T) {
	for _, value := range []string{"v3.4.0-rc.1", "V3-rc.10+build.01", "3.4-beta", "1.2.3-0", "1.2.3-01a", "1.2.3--"} {
		if !IsPrerelease(value) {
			t.Errorf("IsPrerelease(%q) = false; want true", value)
		}
		if _, ok := Compare(value, value); !ok {
			t.Errorf("Compare(%q, %q) rejected a valid pre-release", value, value)
		}
	}
	for _, value := range []string{"v3.4.0", "V3", "3.4", "3.4.0+build-rc.01"} {
		if IsPrerelease(value) {
			t.Errorf("IsPrerelease(%q) = true; want false", value)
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
