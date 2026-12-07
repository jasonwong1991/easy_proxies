// Package version exposes build metadata and minimal semantic version helpers.
package version

import (
	"runtime/debug"
	"strings"
)

// Overridden at build time, for example:
//
//	-ldflags "-X easy_proxies/internal/version.Version=v3.4.0"
var (
	Version = "dev"
	Commit  = ""
	Date    = ""
)

// Current returns the running version, falling back to module build info.
func Current() string {
	if v := strings.TrimSpace(Version); v != "" && v != "dev" {
		return v
	}
	if info, ok := debug.ReadBuildInfo(); ok {
		if v := strings.TrimSpace(info.Main.Version); v != "" && v != "(devel)" {
			return v
		}
	}
	return "dev"
}

// Commitish returns the build commit when known.
func Commitish() string {
	if v := strings.TrimSpace(Commit); v != "" {
		return v
	}
	return buildSetting("vcs.revision")
}

// BuildDate returns the build timestamp when known.
func BuildDate() string {
	if v := strings.TrimSpace(Date); v != "" {
		return v
	}
	return buildSetting("vcs.time")
}

// String renders a single machine-readable line; field 2 is the version.
func String() string {
	line := "easy_proxies " + Current()
	var details []string
	if commit := Commitish(); commit != "" {
		if len(commit) > 12 {
			commit = commit[:12]
		}
		details = append(details, "commit "+commit)
	}
	if date := BuildDate(); date != "" {
		details = append(details, "built "+date)
	}
	if len(details) > 0 {
		line += " (" + strings.Join(details, ", ") + ")"
	}
	return line
}

func buildSetting(key string) string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return ""
	}
	for _, setting := range info.Settings {
		if setting.Key == key {
			return setting.Value
		}
	}
	return ""
}

type semver struct {
	major, minor, patch string
	pre                 string
}

func parse(value string) (semver, bool) {
	raw := strings.TrimSpace(value)
	if strings.HasPrefix(raw, "v") || strings.HasPrefix(raw, "V") {
		raw = raw[1:]
	}
	if raw == "" {
		return semver{}, false
	}
	if index := strings.IndexByte(raw, '+'); index >= 0 {
		if !validIdentifiers(raw[index+1:], false) {
			return semver{}, false
		}
		raw = raw[:index]
	}
	parsed := semver{major: "0", minor: "0", patch: "0"}
	if index := strings.IndexByte(raw, '-'); index >= 0 {
		parsed.pre, raw = raw[index+1:], raw[:index]
		if !validIdentifiers(parsed.pre, true) {
			return semver{}, false
		}
	}
	parts := strings.Split(raw, ".")
	if len(parts) > 3 {
		return semver{}, false
	}
	for index, part := range parts {
		if !isNumeric(part) || (len(part) > 1 && part[0] == '0') {
			return semver{}, false
		}
		switch index {
		case 0:
			parsed.major = part
		case 1:
			parsed.minor = part
		case 2:
			parsed.patch = part
		}
	}
	return parsed, true
}

func isNumeric(value string) bool {
	if value == "" {
		return false
	}
	for _, ch := range value {
		if ch < '0' || ch > '9' {
			return false
		}
	}
	return true
}

func validIdentifiers(value string, prerelease bool) bool {
	for _, identifier := range strings.Split(value, ".") {
		if identifier == "" {
			return false
		}
		for _, ch := range identifier {
			if !((ch >= '0' && ch <= '9') || (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || ch == '-') {
				return false
			}
		}
		if prerelease && isNumeric(identifier) && len(identifier) > 1 && identifier[0] == '0' {
			return false
		}
	}
	return true
}

func compareNumeric(a, b string) int {
	// Comparing digit lengths avoids overflow for valid large identifiers.
	if len(a) < len(b) {
		return -1
	}
	if len(a) > len(b) {
		return 1
	}
	return strings.Compare(a, b)
}

// IsPrerelease excludes malformed versions from pre-release detection.
func IsPrerelease(value string) bool {
	parsed, ok := parse(value)
	return ok && parsed.pre != ""
}

// Compare orders two semantic versions and reports whether both are parsable.
func Compare(a, b string) (int, bool) {
	left, ok := parse(a)
	if !ok {
		return 0, false
	}
	right, ok := parse(b)
	if !ok {
		return 0, false
	}
	for _, pair := range [][2]string{{left.major, right.major}, {left.minor, right.minor}, {left.patch, right.patch}} {
		if order := compareNumeric(pair[0], pair[1]); order != 0 {
			return order, true
		}
	}
	// A final release outranks any pre-release of the same numbers.
	if (left.pre == "") != (right.pre == "") {
		if left.pre == "" {
			return 1, true
		}
		return -1, true
	}
	if left.pre == right.pre {
		return 0, true
	}
	leftIDs, rightIDs := strings.Split(left.pre, "."), strings.Split(right.pre, ".")
	for index := 0; index < len(leftIDs) && index < len(rightIDs); index++ {
		a, b := leftIDs[index], rightIDs[index]
		if a == b {
			continue
		}
		aNumeric, bNumeric := isNumeric(a), isNumeric(b)
		if aNumeric && bNumeric {
			return compareNumeric(a, b), true
		}
		if aNumeric != bNumeric {
			if aNumeric {
				return -1, true
			}
			return 1, true
		}
		return strings.Compare(a, b), true
	}
	if len(leftIDs) < len(rightIDs) {
		return -1, true
	}
	return 1, true
}
