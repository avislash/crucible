package hubsetup

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

const (
	// AnswersFileName holds the non-secret answers from `crucible init server`.
	AnswersFileName = "init-server.json"
	// ComposeFileName is the Compose file written into the hub folder.
	ComposeFileName = "compose.yaml"
	// EnvFileName holds the hub's secrets and container settings.
	EnvFileName = ".env"
	// SecretsDirName holds the payload encryption key.
	SecretsDirName = "secrets"
	// PayloadKeyFileName is the payload encryption key's base name.
	PayloadKeyFileName = "payload.key"
	// BackupsDirName receives backups of files changed by a re-run.
	BackupsDirName = "backups"
	// DefaultRetentionDays matches the API's 30-day payload retention.
	DefaultRetentionDays = 30
	// DefaultAddress is the address clients use when the hub is local.
	DefaultAddress = "localhost"
	// DefaultBindAddress publishes ports on loopback only.
	DefaultBindAddress = "127.0.0.1"
)

// Answers is the content of init-server.json. It never contains a secret: the
// admin username is remembered so a re-run can show the login as set and skip
// it, but the password is never stored here or anywhere on disk.
type Answers struct {
	HubFolder     string `json:"hub_folder"`
	HubID         string `json:"hub_id"`
	Address       string `json:"address"`
	BindAddress   string `json:"bind_address"`
	RetentionDays int    `json:"retention_days"`
	AdminUser     string `json:"admin_user,omitempty"`
}

// NewHubID returns a fresh random hub id. It is stored in init-server.json and
// written as a label on the hub's volume and containers, so a later run can
// tell its resources from another install's.
func NewHubID() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("hubsetup: generate hub id: %w", err)
	}
	return hex.EncodeToString(raw[:]), nil
}

// DefaultAnswers returns the answers for a first run on this machine.
func DefaultAnswers(home string) Answers {
	return Answers{
		HubFolder:     filepath.Join(home, ".crucible", "hub"),
		Address:       DefaultAddress,
		BindAddress:   DefaultBindAddress,
		RetentionDays: DefaultRetentionDays,
	}
}

// AnswersPath returns the answers file path inside a hub folder.
func AnswersPath(hubFolder string) string {
	return filepath.Join(hubFolder, AnswersFileName)
}

// ComposePath returns the Compose file path inside a hub folder.
func ComposePath(hubFolder string) string {
	return filepath.Join(hubFolder, ComposeFileName)
}

// EnvPath returns the .env path inside a hub folder.
func EnvPath(hubFolder string) string {
	return filepath.Join(hubFolder, EnvFileName)
}

// PayloadKeyPath returns the payload key path inside a hub folder.
func PayloadKeyPath(hubFolder string) string {
	return filepath.Join(hubFolder, SecretsDirName, PayloadKeyFileName)
}

// BackupsPath returns the backup directory inside a hub folder.
func BackupsPath(hubFolder string) string {
	return filepath.Join(hubFolder, BackupsDirName)
}

// LoadAnswers reads init-server.json. A missing file returns false and no
// error, so the caller can treat it as a first run.
func LoadAnswers(path string) (Answers, bool, error) {
	data, err := os.ReadFile(path) //nolint:gosec // path is the caller's hub folder.
	if errors.Is(err, fs.ErrNotExist) {
		return Answers{}, false, nil
	}
	if err != nil {
		return Answers{}, false, fmt.Errorf("hubsetup: read %s: %w", path, err)
	}

	var answers Answers
	if err := json.Unmarshal(data, &answers); err != nil {
		return Answers{}, false, fmt.Errorf("hubsetup: decode %s: %w", path, err)
	}
	if answers.RetentionDays <= 0 {
		answers.RetentionDays = DefaultRetentionDays
	}
	return answers, true, nil
}

// MarshalAnswers returns the JSON written to init-server.json. It is
// deterministic, so a re-run with unchanged answers byte-compares equal.
func MarshalAnswers(answers Answers) ([]byte, error) {
	data, err := json.MarshalIndent(answers, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("hubsetup: encode answers: %w", err)
	}
	return append(data, '\n'), nil
}
