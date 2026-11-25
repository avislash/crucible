// Package version describes the crucible build.
package version

import (
	"runtime"
	"runtime/debug"
	"strings"
)

var (
	// Version is the semantic version without the leading "v", e.g. "0.1.0". Set at release time with -ldflags -X.
	Version = "dev"
	// Commit is the full git commit hash. Set at release time with -ldflags -X.
	Commit = ""
	// Date is the commit time in RFC 3339 UTC. Set at release time with -ldflags -X.
	Date = ""
)

// Info describes this build.
type Info struct {
	Version   string `json:"version"`
	Commit    string `json:"commit"`
	Date      string `json:"date"`
	Modified  bool   `json:"modified"`   // true if built from a tree with uncommitted changes (from build info)
	GoVersion string `json:"go_version"` // runtime.Version()
	Platform  string `json:"platform"`   // runtime.GOOS + "/" + runtime.GOARCH
}

// Get returns information about the running build.
func Get() Info {
	base := Info{
		Version:   Version,
		Commit:    Commit,
		Date:      Date,
		GoVersion: runtime.Version(),
		Platform:  runtime.GOOS + "/" + runtime.GOARCH,
	}
	if bi, ok := debug.ReadBuildInfo(); ok {
		return fromSettings(base, bi.Settings)
	}
	return base
}

// fromSettings fills in build information that was not set at release time.
func fromSettings(base Info, settings []debug.BuildSetting) Info {
	for _, s := range settings {
		switch s.Key {
		case "vcs.revision":
			if base.Commit == "" {
				base.Commit = s.Value
			}
		case "vcs.time":
			if base.Date == "" {
				base.Date = s.Value
			}
		case "vcs.modified":
			base.Modified = s.Value == "true"
		}
	}
	return base
}

// String returns a single-line human-readable description of the build.
func (i Info) String() string {
	var parts []string
	if i.Commit != "" {
		commit := i.Commit
		if len(commit) > 12 {
			commit = commit[:12]
		}
		if i.Modified {
			commit += "-modified"
		}
		parts = append(parts, "commit "+commit)
	}
	if i.Date != "" {
		parts = append(parts, "committed "+i.Date)
	}
	if i.GoVersion != "" {
		parts = append(parts, i.GoVersion)
	}
	if i.Platform != "" {
		parts = append(parts, i.Platform)
	}
	if len(parts) == 0 {
		return "crucible " + i.Version
	}
	return "crucible " + i.Version + " (" + strings.Join(parts, ", ") + ")"
}
