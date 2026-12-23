package unit

import (
	"context"
	"encoding/xml"
	"errors"
	"strings"
	"testing"
)

func TestSystemdSocketUnitGolden(t *testing.T) {
	got, err := SystemdSocketUnit(8803)
	if err != nil {
		t.Fatalf("SystemdSocketUnit: %v", err)
	}
	want := "[Unit]\n" +
		"Description=crucible relay socket\n" +
		"\n" +
		"[Socket]\n" +
		"ListenStream=127.0.0.1:8803\n" +
		"\n" +
		"[Install]\n" +
		"WantedBy=sockets.target\n"
	if string(got) != want {
		t.Errorf("SystemdSocketUnit =\n%q\nwant\n%q", got, want)
	}
}

func TestSystemdServiceUnitGolden(t *testing.T) {
	got, err := SystemdServiceUnit("/usr/local/bin/crucible")
	if err != nil {
		t.Fatalf("SystemdServiceUnit: %v", err)
	}
	want := "[Unit]\n" +
		"Description=crucible service\n" +
		"StartLimitIntervalSec=0\n" +
		"Requires=crucible.socket\n" +
		"After=crucible.socket\n" +
		"\n" +
		"[Service]\n" +
		"ExecStart=/usr/local/bin/crucible service run\n" +
		"Restart=always\n" +
		"RestartSec=1\n" +
		"TimeoutStopSec=75s\n" +
		"KillMode=process\n" +
		"\n" +
		"[Install]\n" +
		"WantedBy=default.target\n"
	if string(got) != want {
		t.Errorf("SystemdServiceUnit =\n%q\nwant\n%q", got, want)
	}
}

func TestSystemdServiceQuotesPath(t *testing.T) {
	got, err := SystemdServiceUnit("/opt/my tools/crucible")
	if err != nil {
		t.Fatalf("SystemdServiceUnit: %v", err)
	}
	if !strings.Contains(string(got), `ExecStart="/opt/my tools/crucible" service run`) {
		t.Errorf("SystemdServiceUnit did not quote the path:\n%s", got)
	}
}

func TestSystemdServiceTimeoutStopSec(t *testing.T) {
	got, err := SystemdServiceUnit("/usr/local/bin/crucible")
	if err != nil {
		t.Fatalf("SystemdServiceUnit: %v", err)
	}
	if !strings.Contains(string(got), "TimeoutStopSec=") {
		t.Errorf("SystemdServiceUnit has no TimeoutStopSec:\n%s", got)
	}
	if SystemdTimeoutStopSec <= 60 {
		t.Errorf("SystemdTimeoutStopSec = %d, want above the relay's 60 s drain limit", SystemdTimeoutStopSec)
	}
	if !strings.Contains(string(got), "KillMode=process") {
		t.Errorf("SystemdServiceUnit lost KillMode=process:\n%s", got)
	}
}

func TestSystemdRejectsBadPaths(t *testing.T) {
	for _, path := range []string{"", "usr/local/bin/crucible", "/opt/a\nb/crucible", "/opt/a;b/crucible"} {
		if _, err := SystemdServiceUnit(path); err == nil {
			t.Errorf("SystemdServiceUnit(%q) accepted a bad path", path)
		}
	}
}

func TestSystemdSocketRejectsBadPort(t *testing.T) {
	for _, port := range []int{0, -1, 65536} {
		if _, err := SystemdSocketUnit(port); err == nil {
			t.Errorf("SystemdSocketUnit(%d) accepted a bad port", port)
		}
	}
}

func TestLaunchdPlistGolden(t *testing.T) {
	got, err := LaunchdPlist("/usr/local/bin/crucible")
	if err != nil {
		t.Fatalf("LaunchdPlist: %v", err)
	}
	for _, want := range []string{
		"<key>Label</key>",
		"<string>" + Label + "</string>",
		"<string>/usr/local/bin/crucible</string>",
		"<string>service</string>",
		"<string>run</string>",
		"<key>KeepAlive</key>",
		"<true/>",
		"<key>AbandonProcessGroup</key>",
	} {
		if !strings.Contains(string(got), want) {
			t.Errorf("LaunchdPlist does not contain %q:\n%s", want, got)
		}
	}
}

func TestLaunchdPlistParsesAsXML(t *testing.T) {
	got, err := LaunchdPlist("/usr/local/bin/crucible")
	if err != nil {
		t.Fatalf("LaunchdPlist: %v", err)
	}
	var plist struct {
		XMLName xml.Name
	}
	if err := xml.Unmarshal(got, &plist); err != nil {
		t.Fatalf("LaunchdPlist is not valid XML: %v", err)
	}
	if plist.XMLName.Local != "plist" {
		t.Errorf("root element = %q, want plist", plist.XMLName.Local)
	}
}

func TestLaunchdEscapesPath(t *testing.T) {
	got, err := LaunchdPlist("/opt/a&b/crucible")
	if err != nil {
		t.Fatalf("LaunchdPlist: %v", err)
	}
	if !strings.Contains(string(got), "/opt/a&amp;b/crucible") {
		t.Errorf("LaunchdPlist did not escape the path:\n%s", got)
	}
}

func TestFiles(t *testing.T) {
	files, err := Files(Linux, "/usr/local/bin/crucible", 8803, "/home/u/.config", "/home/u")
	if err != nil {
		t.Fatalf("Files(Linux): %v", err)
	}
	if len(files) != 2 {
		t.Fatalf("Files(Linux) returned %d files, want 2", len(files))
	}
	if files[0].Path != "/home/u/.config/systemd/user/crucible.socket" {
		t.Errorf("socket path = %q", files[0].Path)
	}
	if files[1].Path != "/home/u/.config/systemd/user/crucible.service" {
		t.Errorf("service path = %q", files[1].Path)
	}

	files, err = Files(Darwin, "/usr/local/bin/crucible", 8803, "/Users/u/.config", "/Users/u")
	if err != nil {
		t.Fatalf("Files(Darwin): %v", err)
	}
	if len(files) != 1 || files[0].Path != "/Users/u/Library/LaunchAgents/"+Label+".plist" {
		t.Errorf("Files(Darwin) = %+v", files)
	}

	if _, err := Files(Other, "/usr/local/bin/crucible", 8803, "/home/u/.config", "/home/u"); err == nil {
		t.Error("Files(Other) accepted an unsupported platform")
	}
	if _, err := Files(Linux, "/usr/local/bin/crucible", 0, "/home/u/.config", "/home/u"); err == nil {
		t.Error("Files accepted port 0")
	}
}

func TestUnits(t *testing.T) {
	units, err := Units(Linux, "/home/u/.config", "/home/u")
	if err != nil {
		t.Fatalf("Units(Linux): %v", err)
	}
	if len(units) != 2 || units[0].Name != SocketName || units[1].Name != ServiceName {
		t.Errorf("Units(Linux) = %+v", units)
	}

	units, err = Units(Darwin, "/Users/u/.config", "/Users/u")
	if err != nil {
		t.Fatalf("Units(Darwin): %v", err)
	}
	if len(units) != 1 || units[0].Name != Label {
		t.Errorf("Units(Darwin) = %+v", units)
	}
}

func TestPlatformFor(t *testing.T) {
	cases := map[string]Platform{
		"linux":   Linux,
		"darwin":  Darwin,
		"windows": Other,
		"freebsd": Other,
	}
	for goos, want := range cases {
		if got := PlatformFor(goos); got != want {
			t.Errorf("PlatformFor(%q) = %v, want %v", goos, got, want)
		}
	}
}

func TestUnsupportedManager(t *testing.T) {
	m := NewManager(Other, nil)
	if m.Platform() != Other {
		t.Errorf("Platform = %v, want Other", m.Platform())
	}
	if err := m.Reload(context.Background()); !errors.Is(err, ErrUnsupported) {
		t.Errorf("Reload = %v, want ErrUnsupported", err)
	}
}
