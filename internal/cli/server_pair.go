package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/avislash/crucible/internal/server/store"
)

// openHubStore opens the hub database directly. Pairing approval exists only as
// a hub-side command, so it uses the same CRUCIBLE_DATABASE_URL as
// `crucible server api` and needs shell access to the hub machine.
func openHubStore(ctx context.Context) (*store.Postgres, error) {
	databaseURL := strings.TrimSpace(os.Getenv("CRUCIBLE_DATABASE_URL"))
	if databaseURL == "" {
		return nil, errors.New("CRUCIBLE_DATABASE_URL is not set")
	}
	st, err := store.Open(ctx, databaseURL, nil)
	if err != nil {
		return nil, redactDatabaseError(err, databaseURL)
	}
	return st, nil
}

// newServerPairCommand returns the hub-side pairing commands.
func newServerPairCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "pair",
		Short: "Manage pairing requests on the hub",
	}
	cmd.AddCommand(
		newServerPairListCommand(),
		newServerPairApproveCommand(),
		newServerPairDenyCommand(),
	)
	return cmd
}

// newServerMachineCommand returns the hub-side paired-machine commands.
func newServerMachineCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "machine",
		Short: "Manage paired machines on the hub",
	}
	cmd.AddCommand(
		newServerMachineListCommand(),
		newServerMachineRevokeCommand(),
		newServerMachineRemoveCommand(),
		newServerMachineAddInternalCommand(),
		newServerMachineTerminalCommand("allow-terminal", true),
		newServerMachineTerminalCommand("deny-terminal", false),
	)
	return cmd
}

func newServerPairListCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List pending pairing requests",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			st, err := openHubStore(cmd.Context())
			if err != nil {
				return err
			}
			defer st.Close()

			now := time.Now()
			requests, err := st.ListPendingPairRequests(cmd.Context(), now)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if len(requests) == 0 {
				_, err := fmt.Fprintln(out, "no pending pair requests")
				return err
			}
			tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
			_, _ = fmt.Fprintln(tw, "CODE\tNAME\tMACHINE\tAGE")
			for _, req := range requests {
				_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n",
					req.Code, req.Name, req.Machine, formatAge(now.Sub(req.CreatedAt)))
			}
			return tw.Flush()
		},
	}
}

func newServerPairApproveCommand() *cobra.Command {
	var approvedName string
	cmd := &cobra.Command{
		Use:   "approve <code>",
		Short: "Approve a pending pairing request",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			code, ok := store.NormalizePairCode(args[0])
			if !ok {
				return errors.New("invalid pairing code")
			}
			st, err := openHubStore(cmd.Context())
			if err != nil {
				return err
			}
			defer st.Close()

			req, err := st.ApprovePairRequest(cmd.Context(), code, approvedName, time.Now())
			if err != nil {
				return err
			}
			name := req.Name
			if req.ApprovedName != nil {
				name = *req.ApprovedName
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "approved pair request for %q (machine %s)\n", name, req.Machine)
			return err
		},
	}
	cmd.Flags().StringVar(&approvedName, "name", "",
		"display name for the paired machine (default: the requested name)")
	return cmd
}

func newServerPairDenyCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "deny <code>",
		Short: "Deny a pending pairing request",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			code, ok := store.NormalizePairCode(args[0])
			if !ok {
				return errors.New("invalid pairing code")
			}
			st, err := openHubStore(cmd.Context())
			if err != nil {
				return err
			}
			defer st.Close()

			req, err := st.DenyPairRequest(cmd.Context(), code, time.Now())
			if err != nil {
				return err
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "denied pair request for %q\n", req.Name)
			return err
		},
	}
}

func newServerMachineListCommand() *cobra.Command {
	var format string
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List paired machines",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if format != "text" && format != "json" {
				return fmt.Errorf("unknown format %q (want text or json)", format)
			}
			st, err := openHubStore(cmd.Context())
			if err != nil {
				return err
			}
			defer st.Close()

			machines, err := st.ListMachines(cmd.Context())
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if format == "json" {
				return writeMachinesJSON(out, machines)
			}
			if len(machines) == 0 {
				_, err := fmt.Fprintln(out, "no paired machines")
				return err
			}
			tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
			_, _ = fmt.Fprintln(tw, "NAME\tMACHINE\tPAIRED AT\tLAST SEEN\tREVOKED\tINTERNAL\tTERMINAL")
			for _, m := range machines {
				_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
					m.Name, m.Machine, formatTime(&m.PairedAt), formatTime(m.LastSeenAt),
					revokedLabel(m.RevokedAt), internalLabel(m.Internal), terminalLabel(m.AllowedTerminal))
			}
			return tw.Flush()
		},
	}
	cmd.Flags().StringVar(&format, "format", "text", "output format: text or json")
	return cmd
}

// machineJSON is one row of `server machine list --format json`. The field
// names are the stable contract `server status` reads.
type machineJSON struct {
	ID              int64      `json:"id"`
	Name            string     `json:"name"`
	Machine         string     `json:"machine"`
	PairedAt        *time.Time `json:"paired_at"`
	LastSeenAt      *time.Time `json:"last_seen_at"`
	Revoked         bool       `json:"revoked"`
	Internal        bool       `json:"internal"`
	AllowedTerminal bool       `json:"allowed_terminal"`
}

// writeMachinesJSON prints the machines as one JSON array. An empty list prints
// [], never null.
func writeMachinesJSON(w io.Writer, machines []store.Machine) error {
	rows := make([]machineJSON, 0, len(machines))
	for _, m := range machines {
		pairedAt := m.PairedAt
		rows = append(rows, machineJSON{
			ID:              m.ID,
			Name:            m.Name,
			Machine:         m.Machine,
			PairedAt:        &pairedAt,
			LastSeenAt:      m.LastSeenAt,
			Revoked:         m.RevokedAt != nil,
			Internal:        m.Internal,
			AllowedTerminal: m.AllowedTerminal,
		})
	}
	data, err := json.MarshalIndent(rows, "", "  ")
	if err != nil {
		return fmt.Errorf("encode machine list: %w", err)
	}
	_, err = fmt.Fprintln(w, string(data))
	return err
}

// newServerMachineAddInternalCommand creates an active machine token for an
// internal service such as the gateway, without a pairing request. The token is
// printed once and never stored in clear.
func newServerMachineAddInternalCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "add-internal <name>",
		Short: "Create an internal service's machine token (printed once)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			st, err := openHubStore(cmd.Context())
			if err != nil {
				return err
			}
			defer st.Close()

			token, err := st.CreateInternalMachine(cmd.Context(), args[0], "hub", time.Now())
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			_, _ = fmt.Fprintf(out, "created internal machine %q\n", args[0])
			_, _ = fmt.Fprintf(out, "token: %s\n", token)
			_, _ = fmt.Fprintln(out, "store this token now; it is not shown again")
			return nil
		},
	}
}

// newServerMachineTerminalCommand returns the hub-side command that allows or
// denies browser terminal access for a machine.
func newServerMachineTerminalCommand(use string, allowed bool) *cobra.Command {
	verb := "allow"
	past := "allowed"
	if !allowed {
		verb = "deny"
		past = "denied"
	}
	return &cobra.Command{
		Use:   use + " <name>",
		Short: verb + " browser terminal access for a paired machine",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			st, err := openHubStore(cmd.Context())
			if err != nil {
				return err
			}
			defer st.Close()

			if err := st.SetMachineTerminal(cmd.Context(), args[0], allowed); err != nil {
				return err
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s terminal access for machine %q\n", past, args[0])
			return err
		},
	}
}

func newServerMachineRevokeCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "revoke <name>",
		Short: "Revoke a paired machine's token",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			st, err := openHubStore(cmd.Context())
			if err != nil {
				return err
			}
			defer st.Close()

			if err := st.RevokeMachine(cmd.Context(), args[0], time.Now()); err != nil {
				return err
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "revoked machine %q\n", args[0])
			return err
		},
	}
}

// newServerMachineRemoveCommand deletes a revoked machine row. The argument is
// the machine's numeric id, or its name for convenience. Live machines are
// refused, internal machines can never be removed, and past events are kept
// with paired_machine_id cleared.
func newServerMachineRemoveCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "remove <id>",
		Short: "Remove a revoked paired machine",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			st, err := openHubStore(cmd.Context())
			if err != nil {
				return err
			}
			defer st.Close()

			id, err := resolveMachineForRemoval(cmd.Context(), st, args[0])
			if err != nil {
				return err
			}
			if err := st.RemoveMachine(cmd.Context(), id); err != nil {
				return err
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "removed machine %q\n", args[0])
			return err
		},
	}
}

// resolveMachineForRemoval accepts a numeric machine id or a machine name and
// returns the id to remove.
func resolveMachineForRemoval(ctx context.Context, st *store.Postgres, identifier string) (int64, error) {
	if id, err := strconv.ParseInt(identifier, 10, 64); err == nil {
		if id <= 0 {
			return 0, store.ErrMachineNotFound
		}
		return id, nil
	}
	machines, err := st.ListMachines(ctx)
	if err != nil {
		return 0, err
	}
	var found *store.Machine
	for i := range machines {
		if machines[i].Name != identifier {
			continue
		}
		if found == nil || (machines[i].RevokedAt != nil && found.RevokedAt == nil) {
			found = &machines[i]
		}
	}
	if found == nil {
		return 0, store.ErrMachineNotFound
	}
	return found.ID, nil
}

// formatTime renders a nullable timestamp; nil means "never".
func formatTime(t *time.Time) string {
	if t == nil {
		return "never"
	}
	return t.UTC().Format(time.RFC3339)
}

// revokedLabel reports whether a machine is revoked.
func revokedLabel(t *time.Time) string {
	if t == nil {
		return "no"
	}
	return "yes"
}

// internalLabel reports whether a machine belongs to an internal hub service.
func internalLabel(internal bool) string {
	if internal {
		return "yes"
	}
	return "no"
}

// terminalLabel reports whether browser terminal access is allowed.
func terminalLabel(allowed bool) string {
	if allowed {
		return "yes"
	}
	return "no"
}
