package cli

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/avislash/crucible/internal/server/store"
)

// defaultResetLoginUsername is the username used when --username is omitted.
const defaultResetLoginUsername = "admin"

// newServerResetLoginCommand sets the hub UI's admin password and revokes every
// session. The password never appears in output, errors, arguments or the
// environment.
func newServerResetLoginCommand() *cobra.Command {
	var (
		username  string
		fromStdin bool
	)
	cmd := &cobra.Command{
		Use:           "reset-login",
		Short:         "Set the hub UI's admin password and revoke its sessions",
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runServerResetLogin(cmd, username, fromStdin)
		},
	}
	cmd.Flags().StringVar(&username, "username", defaultResetLoginUsername, "admin username")
	cmd.Flags().BoolVar(&fromStdin, "stdin", false,
		"read the password from standard input (one line) instead of prompting")
	return cmd
}

func runServerResetLogin(cmd *cobra.Command, username string, fromStdin bool) error {
	username = strings.TrimSpace(username)
	if username == "" {
		return errors.New("username is empty")
	}

	password, err := readResetPassword(cmd, fromStdin)
	if err != nil {
		return err
	}
	if utf8.RuneCountInString(password) < minAdminPasswordLength {
		return fmt.Errorf("password must be at least %d characters", minAdminPasswordLength)
	}

	hash, err := store.HashPassword(password)
	if err != nil {
		return err
	}

	st, err := openHubStore(cmd.Context())
	if err != nil {
		return err
	}
	defer st.Close()

	if err := st.SetUserPassword(cmd.Context(), username, hash, time.Now()); err != nil {
		return err
	}
	_, err = fmt.Fprintf(cmd.OutOrStdout(), "✓ Admin login set for %q; all sessions revoked\n", username)
	return err
}

// readResetPassword reads the new password. --stdin reads one line with no
// prompt. Otherwise a terminal is asked twice with no echo; a scripted stdin
// (tests, pipes) reads two lines so the flow still works without a TTY.
func readResetPassword(cmd *cobra.Command, fromStdin bool) (string, error) {
	in := cmd.InOrStdin()
	out := cmd.ErrOrStderr()

	if fromStdin {
		reader := bufio.NewReader(in)
		return readSecretLine(reader)
	}

	newPrompt := fmt.Sprintf("New password (at least %d characters): ", minAdminPasswordLength)
	if f, ok := in.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
		first, err := readTerminalSecret(out, f, newPrompt)
		if err != nil {
			return "", err
		}
		second, err := readTerminalSecret(out, f, "Repeat password: ")
		if err != nil {
			return "", err
		}
		if first != second {
			return "", errors.New("passwords do not match")
		}
		return first, nil
	}

	reader := bufio.NewReader(in)
	_, _ = fmt.Fprint(out, newPrompt)
	first, err := readSecretLine(reader)
	if err != nil {
		return "", err
	}
	_, _ = fmt.Fprint(out, "Repeat password: ")
	second, err := readSecretLine(reader)
	if err != nil {
		return "", err
	}
	if first != second {
		return "", errors.New("passwords do not match")
	}
	return first, nil
}

// readTerminalSecret prompts and reads one line with echo disabled.
func readTerminalSecret(out io.Writer, f *os.File, prompt string) (string, error) {
	_, _ = fmt.Fprint(out, prompt)
	data, err := term.ReadPassword(int(f.Fd()))
	_, _ = fmt.Fprintln(out)
	if err != nil {
		return "", fmt.Errorf("read password: %w", err)
	}
	return string(data), nil
}

// readSecretLine reads one line without echoing it and strips the line ending.
func readSecretLine(reader *bufio.Reader) (string, error) {
	line, err := reader.ReadString('\n')
	if err != nil && line == "" {
		return "", errors.New("could not read the password")
	}
	return strings.TrimRight(line, "\r\n"), nil
}
