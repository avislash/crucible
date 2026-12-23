package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/spf13/cobra"

	"github.com/avislash/crucible/internal/server/gw"
	"github.com/avislash/crucible/internal/server/hubkey"
	"github.com/avislash/crucible/internal/server/store"
)

// payloadStore is the store the payload queue needs, plus Close.
type payloadStore interface {
	gw.PayloadWriter
	Close()
}

// openPayloadStore is a test seam for the retrying opener.
var openPayloadStore = func(ctx context.Context, databaseURL string, log io.Writer) (payloadStore, error) {
	return store.Open(ctx, databaseURL, log)
}

// Retry delays are test seams. The shipped values are 1s doubling to 30s.
var (
	payloadRetryInitial = time.Second
	payloadRetryMax     = 30 * time.Second
)

// openGWPayloads wires the gateway's payload store when both the key file and
// the database URL are configured. A database that is not ready at start is
// retried in the background; until it opens, payloads are dropped and counted.
// Forwarding and metadata events never depend on it.
func openGWPayloads(ctx context.Context, errOut io.Writer) (gw.PayloadSink, func()) {
	noop := func() {}

	keyPath := strings.TrimSpace(os.Getenv("CRUCIBLE_PAYLOAD_KEY_FILE"))
	if keyPath == "" {
		_, _ = fmt.Fprintln(errOut, "gw: CRUCIBLE_PAYLOAD_KEY_FILE is not set; payload storage is off")
		return nil, noop
	}
	databaseURL := strings.TrimSpace(os.Getenv("CRUCIBLE_DATABASE_URL"))
	if databaseURL == "" {
		_, _ = fmt.Fprintln(errOut, "gw: CRUCIBLE_DATABASE_URL is not set; payload storage is off")
		return nil, noop
	}

	key, err := hubkey.LoadPayloadKey(keyPath)
	if err != nil {
		// LoadPayloadKey never includes the key bytes in its error.
		_, _ = fmt.Fprintf(errOut, "gw: payload key file refused: %v; payload storage is off\n", err)
		return nil, noop
	}

	sink := newRetryingPayloadSink(ctx, errOut, databaseURL, key)
	return sink, sink.Close
}

// retryingPayloadSink opens the store in the background and forwards payloads
// to a queue once it is ready.
type retryingPayloadSink struct {
	ctx         context.Context
	log         io.Writer
	databaseURL string
	key         *hubkey.PayloadKey

	mu     sync.Mutex
	queue  *gw.PayloadQueue
	store  payloadStore
	closed bool

	dropped   atomic.Int64
	dropNoted atomic.Bool

	cancel    context.CancelFunc
	done      chan struct{}
	closeOnce sync.Once
}

func newRetryingPayloadSink(ctx context.Context, log io.Writer, databaseURL string, key *hubkey.PayloadKey) *retryingPayloadSink {
	runCtx, cancel := context.WithCancel(ctx)
	s := &retryingPayloadSink{
		ctx:         runCtx,
		log:         log,
		databaseURL: databaseURL,
		key:         key,
		cancel:      cancel,
		done:        make(chan struct{}),
	}
	go s.openLoop()
	return s
}

// openLoop retries opening the store with exponential backoff and logs once
// when it succeeds.
func (s *retryingPayloadSink) openLoop() {
	defer close(s.done)

	backoff := payloadRetryInitial
	if backoff <= 0 {
		backoff = time.Second
	}
	maxBackoff := payloadRetryMax
	if maxBackoff < backoff {
		maxBackoff = backoff
	}

	first := true
	for {
		st, err := openPayloadStore(s.ctx, s.databaseURL, s.log)
		if err == nil {
			queue := gw.NewPayloadQueue(gw.PayloadQueueConfig{
				Writer: st,
				Key:    s.key,
				Log:    s.log,
			})
			s.mu.Lock()
			if s.closed {
				s.mu.Unlock()
				queue.Close()
				st.Close()
				return
			}
			s.queue = queue
			s.store = st
			s.mu.Unlock()
			s.logf("payload storage ready")
			return
		}
		if first {
			s.logf("payload storage unavailable: %s; retrying in the background",
				redactDatabaseError(err, s.databaseURL))
			first = false
		}

		timer := time.NewTimer(backoff)
		select {
		case <-s.ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		backoff *= 2
		if backoff > maxBackoff {
			backoff = maxBackoff
		}
	}
}

// Record forwards the payload once the store is ready; before that it is
// dropped and counted, never blocking forwarding.
func (s *retryingPayloadSink) Record(call gw.CallPayload) {
	s.mu.Lock()
	queue := s.queue
	s.mu.Unlock()
	if queue == nil {
		s.dropped.Add(1)
		if s.dropNoted.CompareAndSwap(false, true) {
			s.logf("payload storage not ready; dropping payloads until it opens")
		}
		return
	}
	queue.Record(call)
}

// Close stops the retry loop and closes the queue and store. It is idempotent.
func (s *retryingPayloadSink) Close() {
	s.closeOnce.Do(func() {
		s.cancel()
		<-s.done

		s.mu.Lock()
		s.closed = true
		queue := s.queue
		st := s.store
		s.queue, s.store = nil, nil
		s.mu.Unlock()

		if queue != nil {
			queue.Close()
		}
		if st != nil {
			st.Close()
		}
	})
}

func (s *retryingPayloadSink) logf(format string, args ...any) {
	_, _ = fmt.Fprintf(s.log, "gw: "+format+"\n", args...)
}

// newServerKeygenCommand generates the payload encryption key.
func newServerKeygenCommand() *cobra.Command {
	var path string
	cmd := &cobra.Command{
		Use:   "keygen",
		Short: "Generate the payload encryption key",
		Long: "Write a new 32-byte payload encryption key to a private file. " +
			"Keep a backup: without the key, stored payloads cannot be decrypted.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if strings.TrimSpace(path) == "" {
				return errors.New("--out is required")
			}
			if err := hubkey.WritePayloadKey(path); err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			_, _ = fmt.Fprintf(out, "wrote payload key to %s\n", path)
			_, _ = fmt.Fprintln(out, "back up this file; without it, stored payloads cannot be decrypted")
			return nil
		},
	}
	cmd.Flags().StringVar(&path, "out", "", "path for the new key file (must not exist)")
	return cmd
}

// newServerPurgeCommand deletes old model calls, unreferenced blocks and old
// events.
func newServerPurgeCommand() *cobra.Command {
	var olderThan time.Duration
	cmd := &cobra.Command{
		Use:   "purge",
		Short: "Delete old model-call payloads and events",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if olderThan <= 0 {
				return errors.New("--older-than must be positive")
			}
			st, err := openHubStore(cmd.Context())
			if err != nil {
				return err
			}
			defer st.Close()

			cutoff := time.Now().Add(-olderThan)
			calls, blocks, err := st.PurgePayloads(cmd.Context(), cutoff)
			if err != nil {
				return err
			}
			events, err := st.PurgeEvents(cmd.Context(), cutoff)
			if err != nil {
				return err
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(),
				"purged %d model calls, %d payload blocks and %d events\n", calls, blocks, events)
			return err
		},
	}
	cmd.Flags().DurationVar(&olderThan, "older-than", 720*time.Hour,
		"delete model calls older than this duration")
	return cmd
}

// newServerCallCommand returns the hub-side model-call inspection commands.
func newServerCallCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "call",
		Short: "Inspect stored model calls on the hub",
	}
	cmd.AddCommand(newServerCallShowCommand())
	return cmd
}

// callShowOutput is the JSON printed by `call show`. The request is the
// redacted, pseudonymized body reassembled from its blocks.
type callShowOutput struct {
	RequestID        string  `json:"request_id"`
	Session          *string `json:"session"`
	ClaudeSessionID  *string `json:"claude_session_id"`
	Class            string  `json:"class"`
	Incomplete       bool    `json:"incomplete"`
	IncompleteReason *string `json:"incomplete_reason"`
	Request          any     `json:"request"`
	Response         any     `json:"response"`
}

// newServerCallShowCommand decrypts and prints one stored call. It needs the
// payload key file and the database URL, so it only works with shell access to
// the hub.
func newServerCallShowCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "show <request_id>",
		Short: "Show one stored model call, decrypted",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			keyPath := strings.TrimSpace(os.Getenv("CRUCIBLE_PAYLOAD_KEY_FILE"))
			if keyPath == "" {
				return errors.New("CRUCIBLE_PAYLOAD_KEY_FILE is not set")
			}
			key, err := hubkey.LoadPayloadKey(keyPath)
			if err != nil {
				return err
			}

			st, err := openHubStore(cmd.Context())
			if err != nil {
				return err
			}
			defer st.Close()

			call, err := st.LoadModelCall(cmd.Context(), args[0])
			if err != nil {
				return err
			}

			skeletonBlock, err := st.LoadPayloadBlock(cmd.Context(), call.RequestSkeleton)
			if err != nil {
				return err
			}
			skeleton, err := key.Decrypt(skeletonBlock.Nonce, skeletonBlock.Ciphertext, skeletonBlock.Hash)
			if err != nil {
				return err
			}
			request, err := gw.ReassembleRequest(skeleton, func(hash []byte) ([]byte, error) {
				block, err := st.LoadPayloadBlock(cmd.Context(), hash)
				if err != nil {
					return nil, err
				}
				return key.Decrypt(block.Nonce, block.Ciphertext, block.Hash)
			})
			if err != nil {
				return err
			}

			var response any
			if call.ResponseBlock != nil {
				block, err := st.LoadPayloadBlock(cmd.Context(), call.ResponseBlock)
				if err != nil {
					return err
				}
				plain, err := key.Decrypt(block.Nonce, block.Ciphertext, block.Hash)
				if err != nil {
					return err
				}
				if err := json.Unmarshal(plain, &response); err != nil {
					return fmt.Errorf("decode stored response: %w", err)
				}
			}

			out := callShowOutput{
				RequestID:       call.RequestID,
				Session:         call.Session,
				ClaudeSessionID: call.ClaudeSessionID,
				Class:           call.Class,
				Incomplete:      call.Incomplete,
				Request:         request,
				Response:        response,
			}
			encoder := json.NewEncoder(cmd.OutOrStdout())
			encoder.SetIndent("", "  ")
			encoder.SetEscapeHTML(false)
			return encoder.Encode(out)
		},
	}
}
