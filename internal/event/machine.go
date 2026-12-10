package event

import (
	"os"
	"strings"
)

// Machine returns the short hostname, the default value of an event's
// machine field. It is a placeholder for a configurable name later.
func Machine() string {
	name, err := os.Hostname()
	if err != nil {
		return "unknown"
	}
	return ShortHostname(name)
}

// ShortHostname returns the first label of a hostname: "laptop" for
// "laptop.example.com". An empty name becomes "unknown".
func ShortHostname(name string) string {
	if i := strings.IndexByte(name, '.'); i >= 0 {
		name = name[:i]
	}
	if name == "" {
		return "unknown"
	}
	return name
}
