// Package version exposes build metadata and minimal semantic version helpers.
package version

import (
	"runtime/debug"
	"strconv"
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
	major, minor, patch int
	pre                 string
}

func parse(value string) (semver, bool) {
	raw := strings.TrimSpace(value)
	raw = strings.TrimPrefix(strings.TrimPrefix(raw, "v"), "V")
	if raw == "" {
		return semver{}, false
	}
	if index := strings.IndexByte(raw, '+'); index >= 0 {
		raw = raw[:index]
	}
	parsed := semver{}
	if index := strings.IndexByte(raw, '-'); index >= 0 {
		parsed.pre, raw = raw[index+1:], raw[:index]
	}
	parts := strings.Split(raw, ".")
	if len(parts) == 0 || len(parts) > 3 {
		return semver{}, false
	}
	for index, part := range parts {
		number, err := strconv.Atoi(part)
		if err != nil || number < 0 || (part != "" && part[0] == '+') {
			return semver{}, false
		}
		switch index {
		case 0:
			parsed.major = number
		case 1:
			parsed.minor = number
		case 2:
			parsed.patch = number
		}
	}
	return parsed, true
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
	for _, pair := range [][2]int{{left.major, right.major}, {left.minor, right.minor}, {left.patch, right.patch}} {
		if pair[0] != pair[1] {
			if pair[0] < pair[1] {
				return -1, true
			}
			return 1, true
		}
	}
	// A final release outranks any pre-release of the same numbers.
	if (left.pre == "") != (right.pre == "") {
		if left.pre == "" {
			return 1, true
		}
		return -1, true
	}
	return strings.Compare(left.pre, right.pre), true
}
