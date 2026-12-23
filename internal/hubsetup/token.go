package hubsetup

import (
	"errors"
	"strings"
)

// ParseInternalToken extracts the machine token from
// `crucible server machine add-internal <name>` output. The token is returned
// to the caller to write into .env and is never printed. The error never
// includes the command's output.
func ParseInternalToken(output []byte) (string, error) {
	for _, line := range strings.Split(string(output), "\n") {
		line = strings.TrimSpace(line)
		const prefix = "token: "
		if !strings.HasPrefix(line, prefix) {
			continue
		}
		token := strings.TrimSpace(strings.TrimPrefix(line, prefix))
		if token == "" || strings.ContainsAny(token, " \t\r\n") {
			continue
		}
		return token, nil
	}
	return "", errors.New("hubsetup: could not read the gateway token from the api container")
}
