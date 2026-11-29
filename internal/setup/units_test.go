package setup

import (
	"encoding/xml"
	"slices"
	"strings"
	"testing"
)

func TestSystemdUnitGolden(t *testing.T) {
	t.Parallel()

	got, err := SystemdUnit("/usr/local/bin/crucible")
	if err != nil {
		t.Fatalf("SystemdUnit: %v", err)
	}
	want := "[Unit]\n" +
		"Description=crucible service\n" +
		"\n" +
		"[Service]\n" +
		"ExecStart=/usr/local/bin/crucible service run\n" +
		"Restart=on-failure\n" +
		"KillMode=process\n" +
		"\n" +
		"[Install]\n" +
		"WantedBy=default.target\n"
	if got != want {
		t.Errorf("SystemdUnit =\n%q\nwant\n%q", got, want)
	}
}

func TestSystemdUnitQuotesPath(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		binPath string
		want    string
	}{
		{
			name:    "plain path stays unquoted",
			binPath: "/usr/local/bin/crucible",
			want:    "ExecStart=/usr/local/bin/crucible service run",
		},
		{
			name:    "space is quoted",
			binPath: "/opt/my tools/crucible",
			want:    `ExecStart="/opt/my tools/crucible" service run`,
		},
		{
			name:    "several spaces are quoted",
			binPath: "/opt/my  tools/crucible",
			want:    `ExecStart="/opt/my  tools/crucible" service run`,
		},
		{
			name:    "dollar is doubled without quotes",
			binPath: "/opt/a$b/crucible",
			want:    "ExecStart=/opt/a$$b/crucible service run",
		},
		{
			name:    "percent is doubled without quotes",
			binPath: "/opt/a%b/crucible",
			want:    "ExecStart=/opt/a%%b/crucible service run",
		},
		{
			name:    "space and dollar",
			binPath: "/opt/a $b/crucible",
			want:    `ExecStart="/opt/a $$b/crucible" service run`,
		},
		{
			name:    "space and percent",
			binPath: "/opt/a %b/crucible",
			want:    `ExecStart="/opt/a %%b/crucible" service run`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := SystemdUnit(tt.binPath)
			if err != nil {
				t.Fatalf("SystemdUnit: %v", err)
			}
			if !strings.Contains(got, tt.want+"\n") {
				t.Errorf("SystemdUnit(%q) does not contain %q:\n%s", tt.binPath, tt.want, got)
			}
		})
	}
}

func TestSystemdUnitRejectsBadPaths(t *testing.T) {
	t.Parallel()

	paths := []string{
		"",
		"usr/local/bin/crucible",
		"./crucible",
	}
	for _, binPath := range paths {
		got, err := SystemdUnit(binPath)
		if err == nil {
			t.Errorf("SystemdUnit(%q) = %q, nil; want error", binPath, got)
		}
	}
}

func TestSystemdUnitRejectsSpecialCharacters(t *testing.T) {
	t.Parallel()

	// systemd-analyze rejects these in an executable path whatever the
	// quoting, so the unit must refuse to generate one.
	chars := []string{
		"\n", "\r", "\x00", "\t",
		`"`, `\`, `;`, `'`, "`",
		"!", "#", "&", "(", ")", ",", ":", "=",
		"[", "]", "{", "}", "~", "^", "*", "?", "<", ">", "|",
	}
	for _, char := range chars {
		binPath := "/opt/a" + char + "b/crucible"
		got, err := SystemdUnit(binPath)
		if err == nil {
			t.Errorf("SystemdUnit(%q) = %q, nil; want error", binPath, got)
			continue
		}
		if !strings.Contains(err.Error(), "systemd cannot run an executable") {
			t.Errorf("SystemdUnit(%q) error = %q; want it to say systemd cannot run an executable", binPath, err)
		}
	}
}

func TestLaunchdPlistGolden(t *testing.T) {
	t.Parallel()

	got, err := LaunchdPlist("/usr/local/bin/crucible")
	if err != nil {
		t.Fatalf("LaunchdPlist: %v", err)
	}
	want := `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>io.github.avislash.crucible</string>
	<key>ProgramArguments</key>
	<array>
		<string>/usr/local/bin/crucible</string>
		<string>service</string>
		<string>run</string>
	</array>
	<key>RunAtLoad</key>
	<true/>
	<key>KeepAlive</key>
	<dict>
		<key>SuccessfulExit</key>
		<false/>
	</dict>
	<key>AbandonProcessGroup</key>
	<true/>
	<key>ProcessType</key>
	<string>Background</string>
</dict>
</plist>
`
	if got != want {
		t.Errorf("LaunchdPlist =\n%q\nwant\n%q", got, want)
	}
}

type launchdDoc struct {
	XMLName xml.Name `xml:"plist"`
	Dict    struct {
		Keys    []string `xml:"key"`
		Strings []string `xml:"string"`
		Arrays  []struct {
			Strings []string `xml:"string"`
		} `xml:"array"`
		Trues  []struct{} `xml:"true"`
		Falses []struct{} `xml:"false"`
		Dicts  []struct {
			Keys   []string   `xml:"key"`
			Falses []struct{} `xml:"false"`
		} `xml:"dict"`
	} `xml:"dict"`
}

func TestLaunchdPlistParsesAsXML(t *testing.T) {
	t.Parallel()

	const binPath = "/usr/local/bin/crucible"
	plist, err := LaunchdPlist(binPath)
	if err != nil {
		t.Fatalf("LaunchdPlist: %v", err)
	}
	var doc launchdDoc
	if err := xml.Unmarshal([]byte(plist), &doc); err != nil {
		t.Fatalf("launchd plist is not well-formed XML: %v", err)
	}

	wantKeys := []string{"Label", "ProgramArguments", "RunAtLoad", "KeepAlive", "AbandonProcessGroup", "ProcessType"}
	if !slices.Equal(doc.Dict.Keys, wantKeys) {
		t.Errorf("top-level keys = %q, want %q", doc.Dict.Keys, wantKeys)
	}

	wantStrings := []string{LaunchdLabel, "Background"}
	if !slices.Equal(doc.Dict.Strings, wantStrings) {
		t.Errorf("top-level strings = %q, want %q", doc.Dict.Strings, wantStrings)
	}

	if len(doc.Dict.Arrays) != 1 {
		t.Fatalf("arrays = %d, want 1", len(doc.Dict.Arrays))
	}
	wantArgs := []string{binPath, "service", "run"}
	if !slices.Equal(doc.Dict.Arrays[0].Strings, wantArgs) {
		t.Errorf("ProgramArguments = %q, want %q", doc.Dict.Arrays[0].Strings, wantArgs)
	}

	if len(doc.Dict.Trues) != 2 {
		t.Errorf("top-level true values = %d, want 2 (RunAtLoad, AbandonProcessGroup)", len(doc.Dict.Trues))
	}
	if len(doc.Dict.Dicts) != 1 {
		t.Fatalf("nested dicts = %d, want 1 (KeepAlive)", len(doc.Dict.Dicts))
	}
	if !slices.Equal(doc.Dict.Dicts[0].Keys, []string{"SuccessfulExit"}) {
		t.Errorf("KeepAlive keys = %q, want [SuccessfulExit]", doc.Dict.Dicts[0].Keys)
	}
	if len(doc.Dict.Dicts[0].Falses) != 1 {
		t.Errorf("KeepAlive false values = %d, want 1", len(doc.Dict.Dicts[0].Falses))
	}
}

func TestLaunchdPlistEscapesPath(t *testing.T) {
	t.Parallel()

	binPath := `/opt/a&b<c>"d'e/crucible`
	plist, err := LaunchdPlist(binPath)
	if err != nil {
		t.Fatalf("LaunchdPlist: %v", err)
	}

	for _, escaped := range []string{"&amp;", "&lt;", "&gt;", "&#34;", "&#39;"} {
		if !strings.Contains(plist, escaped) {
			t.Errorf("plist does not contain %q:\n%s", escaped, plist)
		}
	}

	var doc launchdDoc
	if err := xml.Unmarshal([]byte(plist), &doc); err != nil {
		t.Fatalf("escaped plist is not well-formed XML: %v", err)
	}
	if len(doc.Dict.Arrays) != 1 || len(doc.Dict.Arrays[0].Strings) == 0 {
		t.Fatal("ProgramArguments missing from parsed plist")
	}
	if got := doc.Dict.Arrays[0].Strings[0]; got != binPath {
		t.Errorf("ProgramArguments[0] = %q, want %q", got, binPath)
	}
}

func TestLaunchdPlistRejectsBadPaths(t *testing.T) {
	t.Parallel()

	paths := []string{
		"",
		"usr/local/bin/crucible",
		"./crucible",
		"/usr/local/bin/crucible\n",
		"/usr/local/bin/crucible\r",
		"/usr/local/bin/crucible\x00",
	}
	for _, binPath := range paths {
		got, err := LaunchdPlist(binPath)
		if err == nil {
			t.Errorf("LaunchdPlist(%q) = %q, nil; want error", binPath, got)
		}
	}
}

func TestLaunchdPlistAllowsSystemdForbiddenCharacters(t *testing.T) {
	t.Parallel()

	// launchd takes the path as a plain argument, so characters systemd
	// rejects are fine here as long as XML escaping keeps the plist valid.
	binPath := "/opt/a;b\"c\\d'e\tf/crucible"
	plist, err := LaunchdPlist(binPath)
	if err != nil {
		t.Fatalf("LaunchdPlist: %v", err)
	}

	var doc launchdDoc
	if err := xml.Unmarshal([]byte(plist), &doc); err != nil {
		t.Fatalf("plist is not well-formed XML: %v", err)
	}
	if len(doc.Dict.Arrays) != 1 || len(doc.Dict.Arrays[0].Strings) == 0 {
		t.Fatal("ProgramArguments missing from parsed plist")
	}
	if got := doc.Dict.Arrays[0].Strings[0]; got != binPath {
		t.Errorf("ProgramArguments[0] = %q, want %q", got, binPath)
	}
}

func TestUnitPaths(t *testing.T) {
	t.Parallel()

	if got, want := SystemdUnitPath("/home/user/.config"), "/home/user/.config/systemd/user/crucible.service"; got != want {
		t.Errorf("SystemdUnitPath = %q, want %q", got, want)
	}
	if got, want := LaunchdPlistPath("/Users/user"), "/Users/user/Library/LaunchAgents/io.github.avislash.crucible.plist"; got != want {
		t.Errorf("LaunchdPlistPath = %q, want %q", got, want)
	}
	if LaunchdLabel != "io.github.avislash.crucible" {
		t.Errorf("LaunchdLabel = %q", LaunchdLabel)
	}
}
