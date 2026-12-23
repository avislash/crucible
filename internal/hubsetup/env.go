package hubsetup

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
)

// Environment keys written to the hub's .env.
const (
	// These are environment key names, not credentials.
	EnvPostgresPassword = "POSTGRES_PASSWORD" //nolint:gosec
	EnvGatewayToken     = "CRUCIBLE_GW_TOKEN" //nolint:gosec
	EnvUID              = "CRUCIBLE_UID"
	EnvGID              = "CRUCIBLE_GID"
	EnvBindAddress      = "CRUCIBLE_BIND_ADDRESS"
)

// Env is the non-secret and secret settings the Compose stack reads from
// .env. It is never printed: RenderEnv is for writing the file, and MaskEnv
// is for previews.
type Env struct {
	PostgresPassword string
	GatewayToken     string
	UID              int
	GID              int
	BindAddress      string
}

// NewDatabasePassword returns a fresh URL-safe Postgres password. Hex digits
// need no escaping in the database URL. The value is never logged.
func NewDatabasePassword() (string, error) {
	var raw [24]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("hubsetup: generate database password: %w", err)
	}
	return hex.EncodeToString(raw[:]), nil
}

// ParseEnv reads KEY=VALUE lines. Unknown keys and comments are ignored.
func ParseEnv(data []byte) Env {
	var env Env
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSuffix(line, "\r")
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		switch strings.TrimSpace(key) {
		case EnvPostgresPassword:
			env.PostgresPassword = strings.TrimSpace(value)
		case EnvGatewayToken:
			env.GatewayToken = strings.TrimSpace(value)
		case EnvUID:
			if uid, err := strconv.Atoi(strings.TrimSpace(value)); err == nil {
				env.UID = uid
			}
		case EnvGID:
			if gid, err := strconv.Atoi(strings.TrimSpace(value)); err == nil {
				env.GID = gid
			}
		case EnvBindAddress:
			env.BindAddress = strings.TrimSpace(value)
		}
	}
	return env
}

// RenderEnv returns the .env file contents in a fixed key order, so a re-run
// with unchanged values byte-compares equal.
func RenderEnv(env Env) []byte {
	var b strings.Builder
	b.WriteString(EnvPostgresPassword + "=" + env.PostgresPassword + "\n")
	b.WriteString(EnvGatewayToken + "=" + env.GatewayToken + "\n")
	b.WriteString(EnvUID + "=" + fmt.Sprintf("%d", env.UID) + "\n")
	b.WriteString(EnvGID + "=" + fmt.Sprintf("%d", env.GID) + "\n")
	b.WriteString(EnvBindAddress + "=" + env.BindAddress + "\n")
	return []byte(b.String())
}

// MaskEnv returns a copy of .env content with every secret value replaced, for
// showing a diff before writing. It leaves unknown lines untouched.
func MaskEnv(data []byte) []byte {
	if data == nil {
		return nil
	}
	var b bytes.Buffer
	for _, line := range strings.Split(string(data), "\n") {
		if line == "" {
			continue
		}
		key, _, ok := strings.Cut(line, "=")
		if ok && isSecretEnvKey(strings.TrimSpace(key)) {
			b.WriteString(strings.TrimSpace(key) + "=[redacted]\n")
			continue
		}
		b.WriteString(line + "\n")
	}
	return b.Bytes()
}

// isSecretEnvKey reports whether a key's value must never be shown.
func isSecretEnvKey(key string) bool {
	return key == EnvPostgresPassword || key == EnvGatewayToken
}
