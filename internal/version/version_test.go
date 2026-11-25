package version

import (
	"runtime/debug"
	"testing"
)

func TestFromSettings(t *testing.T) {
	tests := []struct {
		name     string
		base     Info
		settings []debug.BuildSetting
		want     Info
	}{
		{
			name: "fills revision and time when empty",
			base: Info{Version: "dev", GoVersion: "go1.27.4", Platform: "linux/amd64"},
			settings: []debug.BuildSetting{
				{Key: "vcs.revision", Value: "3d3c42e5aac5e9f0123456789abcdef01234567"},
				{Key: "vcs.time", Value: "2026-11-25T06:00:00Z"},
			},
			want: Info{
				Version:   "dev",
				Commit:    "3d3c42e5aac5e9f0123456789abcdef01234567",
				Date:      "2026-11-25T06:00:00Z",
				GoVersion: "go1.27.4",
				Platform:  "linux/amd64",
			},
		},
		{
			name: "ldflags values win when set",
			base: Info{
				Version:   "0.1.0",
				Commit:    "aaaaaaaaaaaa",
				Date:      "2026-11-25T06:00:00Z",
				GoVersion: "go1.27.4",
				Platform:  "linux/arm64",
			},
			settings: []debug.BuildSetting{
				{Key: "vcs.revision", Value: "bbbbbbbbbbbb"},
				{Key: "vcs.time", Value: "2026-11-24T00:00:00Z"},
			},
			want: Info{
				Version:   "0.1.0",
				Commit:    "aaaaaaaaaaaa",
				Date:      "2026-11-25T06:00:00Z",
				GoVersion: "go1.27.4",
				Platform:  "linux/arm64",
			},
		},
		{
			name: "modified true sets Modified",
			base: Info{Version: "dev", Commit: "3d3c42e5aac5"},
			settings: []debug.BuildSetting{
				{Key: "vcs.modified", Value: "true"},
			},
			want: Info{Version: "dev", Commit: "3d3c42e5aac5", Modified: true},
		},
		{
			name: "modified false leaves Modified false",
			base: Info{Version: "dev", Commit: "3d3c42e5aac5", Modified: true},
			settings: []debug.BuildSetting{
				{Key: "vcs.modified", Value: "false"},
			},
			want: Info{Version: "dev", Commit: "3d3c42e5aac5"},
		},
		{
			name:     "no settings leaves base unchanged",
			base:     Info{Version: "dev", GoVersion: "go1.27.4", Platform: "linux/amd64"},
			settings: nil,
			want:     Info{Version: "dev", GoVersion: "go1.27.4", Platform: "linux/amd64"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := fromSettings(tt.base, tt.settings); got != tt.want {
				t.Errorf("fromSettings() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestInfoString(t *testing.T) {
	tests := []struct {
		name string
		info Info
		want string
	}{
		{
			name: "release build",
			info: Info{
				Version:   "0.1.0",
				Commit:    "3d3c42e5aac5e9f0123456789abcdef01234567",
				Date:      "2026-11-25T06:00:00Z",
				GoVersion: "go1.27.4",
				Platform:  "linux/arm64",
			},
			want: "crucible 0.1.0 (commit 3d3c42e5aac5, committed 2026-11-25T06:00:00Z, go1.27.4, linux/arm64)",
		},
		{
			name: "modified build",
			info: Info{
				Version:   "dev",
				Commit:    "3d3c42e5aac5e9f0123456789abcdef01234567",
				Date:      "2026-11-25T06:00:00Z",
				Modified:  true,
				GoVersion: "go1.27.4",
				Platform:  "linux/amd64",
			},
			want: "crucible dev (commit 3d3c42e5aac5-modified, committed 2026-11-25T06:00:00Z, go1.27.4, linux/amd64)",
		},
		{
			name: "no commit or date",
			info: Info{
				Version:   "dev",
				GoVersion: "go1.27.4",
				Platform:  "linux/amd64",
			},
			want: "crucible dev (go1.27.4, linux/amd64)",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.info.String(); got != tt.want {
				t.Errorf("String() = %q, want %q", got, tt.want)
			}
		})
	}
}
