package hubsetup

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"

	hubdeploy "github.com/avislash/crucible/deploy/hub"
)

const (
	composeVersionPlaceholder   = "crucible-hub:${CRUCIBLE_VERSION:-dev}"
	composeBindPlaceholder      = "${CRUCIBLE_BIND_ADDRESS:-127.0.0.1}"
	composeRetentionPlaceholder = "${CRUCIBLE_RETENTION:-720h}"
	// composeAllowedHostPlaceholder is the whole api command element that is
	// replaced with the client address, or removed when the API already
	// accepts it. The template always keeps a separate "--allowed-host", "api"
	// element before it for the gateway's Compose-network requests.
	composeAllowedHostPlaceholder = `"--allowed-host=${CRUCIBLE_ALLOWED_HOST:-}"`
	// composeAllowedHostWithCommaPlaceholder includes the comma before the
	// element, so removing the flag leaves the JSON array valid.
	composeAllowedHostWithCommaPlaceholder = ", " + composeAllowedHostPlaceholder
	// composeHubFolderPlaceholder and composeHubIDPlaceholder are the quoted
	// ownership-label values, replaced with this install's folder and id.
	composeHubFolderPlaceholder = `"${CRUCIBLE_HUB_FOLDER:-}"`
	composeHubIDPlaceholder     = `"${CRUCIBLE_HUB_ID:-}"`
	// DockerfilePath is the Dockerfile path relative to a source checkout root.
	DockerfilePath = "deploy/hub/Dockerfile"
)

// VersionTag returns the image tag for a build version.
func VersionTag(version string) string {
	if strings.TrimSpace(version) == "" {
		return "dev"
	}
	return version
}

// ImageName returns the image the Compose file references.
func ImageName(version string) string {
	return "crucible-hub:" + VersionTag(version)
}

// BuildCommand returns the exact command that builds the hub image from a
// source checkout.
func BuildCommand(version string) string {
	return "docker build -f " + DockerfilePath + " -t " + ImageName(version) + " ."
}

// RenderCompose returns compose.yaml for a hub folder. The image version, the
// published bind address, the client address, the retention window and the
// hub's ownership labels are substituted, so the installed file is
// self-describing. The api service always accepts the gateway's Compose
// service name ("api") because the gateway posts events to http://api:8800
// with that Host. When the client address is not one of the loopback names the
// API accepts, the api service is also given --allowed-host for that address.
// The same bind value is also written to .env, so a bind-address change
// updates both files. hubFolder must be absolute: it is the ownership label a
// later run compares against.
func RenderCompose(version, bindAddress, clientAddress string, retentionDays int, hubFolder, hubID string) ([]byte, error) {
	if retentionDays <= 0 {
		return nil, errors.New("hubsetup: retention must be a positive number of days")
	}
	if strings.TrimSpace(bindAddress) == "" {
		return nil, errors.New("hubsetup: bind address is empty")
	}
	if !filepath.IsAbs(hubFolder) {
		return nil, fmt.Errorf("hubsetup: hub folder %q is not absolute", hubFolder)
	}
	if strings.TrimSpace(hubID) == "" {
		return nil, errors.New("hubsetup: hub id is empty")
	}

	out := string(hubdeploy.ComposeYAML)
	out = strings.ReplaceAll(out, composeVersionPlaceholder, "crucible-hub:"+VersionTag(version))
	out = strings.ReplaceAll(out, composeBindPlaceholder, ComposeBindValue(bindAddress))
	out = strings.ReplaceAll(out, composeRetentionPlaceholder, fmt.Sprintf("%dh", retentionDays*24))
	out = strings.ReplaceAll(out, composeHubFolderPlaceholder, strconv.Quote(hubFolder))
	out = strings.ReplaceAll(out, composeHubIDPlaceholder, strconv.Quote(hubID))

	if allowedHost := ComposeAllowedHost(clientAddress); allowedHost == "" {
		out = strings.ReplaceAll(out, composeAllowedHostWithCommaPlaceholder, "")
	} else {
		quoted, err := json.Marshal(allowedHost)
		if err != nil {
			return nil, fmt.Errorf("hubsetup: encode allowed host: %w", err)
		}
		out = strings.ReplaceAll(out, composeAllowedHostPlaceholder,
			`"--allowed-host", `+string(quoted))
	}

	if strings.Contains(out, composeVersionPlaceholder) ||
		strings.Contains(out, composeBindPlaceholder) ||
		strings.Contains(out, composeRetentionPlaceholder) ||
		strings.Contains(out, composeAllowedHostPlaceholder) ||
		strings.Contains(out, composeHubFolderPlaceholder) ||
		strings.Contains(out, composeHubIDPlaceholder) {
		return nil, errors.New("hubsetup: compose template contains an unresolved placeholder")
	}
	return []byte(out), nil
}

// ComposeAllowedHost returns the host value the api service must accept with
// --allowed-host, or "" when the API already accepts it. The API accepts
// localhost, 127.0.0.1 and ::1 on any port without configuration; every other
// host name or address needs the flag. The gw service only serves /healthz and
// forwards the pass-through, so it has no Host check and needs no flag.
func ComposeAllowedHost(address string) string {
	switch host := normalizeClientHost(address); host {
	case "", "localhost", "127.0.0.1", "::1":
		return ""
	default:
		return host
	}
}

// normalizeClientHost reduces an address clients use to a bare lower-case
// host: it drops a URL scheme, a port, the brackets around an IPv6 literal and
// a trailing dot.
func normalizeClientHost(address string) string {
	address = strings.TrimSpace(address)
	if address == "" {
		return ""
	}
	if strings.Contains(address, "://") {
		if u, err := url.Parse(address); err == nil && u.Host != "" {
			address = u.Host
		}
	}
	if host, _, err := net.SplitHostPort(address); err == nil {
		address = host
	}
	address = strings.TrimSuffix(address, ".")
	address = strings.TrimPrefix(address, "[")
	address = strings.TrimSuffix(address, "]")
	return strings.ToLower(address)
}

// ComposeBindValue returns the address as Compose's port short syntax expects
// it. IPv6 addresses are bracketed; IPv4 addresses are unchanged.
func ComposeBindValue(address string) string {
	ip := net.ParseIP(address)
	if ip != nil && ip.To4() == nil {
		return "[" + address + "]"
	}
	return address
}

// NormalizeBindAddress validates the address published ports bind to. It maps
// "localhost" to 127.0.0.1, refuses the unspecified addresses (0.0.0.0 and ::)
// because they expose the hub on every interface, and reports whether the
// address is loopback. A non-loopback address is allowed only after the caller
// asks the user to confirm.
func NormalizeBindAddress(input string) (address string, loopback bool, err error) {
	input = strings.TrimSpace(input)
	if input == "" {
		return "", false, errors.New("bind address is empty")
	}
	if strings.EqualFold(input, "localhost") {
		return "127.0.0.1", true, nil
	}
	ip := net.ParseIP(input)
	if ip == nil {
		return "", false, fmt.Errorf("%q is not an IP address; use a loopback or LAN address", input)
	}
	if ip.IsUnspecified() {
		return "", false, fmt.Errorf("refusing %s: it binds every interface; choose a loopback or LAN address", input)
	}
	return ip.String(), ip.IsLoopback(), nil
}
