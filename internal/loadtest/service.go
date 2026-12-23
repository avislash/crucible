package loadtest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	// serviceReadyTimeout bounds how long a started service gets to create and
	// listen on its events socket.
	serviceReadyTimeout = 15 * time.Second
	// serviceStopTimeout bounds a graceful shutdown before the process is
	// killed.
	serviceStopTimeout = 30 * time.Second
	// serviceLogLimit bounds the service output the tool keeps (the tail).
	serviceLogLimit = 64 << 10
)

// serviceHandle is one running local service.
type serviceHandle interface {
	// PID returns the service process ID, used for /proc sampling.
	PID() int
	// WaitReady blocks until the events socket accepts connections.
	WaitReady(ctx context.Context) error
	// Stop shuts the service down gracefully.
	Stop(ctx context.Context) error
	// LogTail returns the last n lines the service wrote to stderr.
	LogTail(n int) []string
}

// replaceEnv removes the named keys from base and appends kv, keeping the
// parent environment otherwise.
func replaceEnv(base []string, remove []string, kv map[string]string) []string {
	out := make([]string, 0, len(base)+len(kv))
	for _, entry := range base {
		key, _, _ := strings.Cut(entry, "=")
		if _, drop := kv[key]; drop {
			continue
		}
		skip := false
		for _, name := range remove {
			if key == name {
				skip = true
				break
			}
		}
		if skip {
			continue
		}
		out = append(out, entry)
	}
	for key, value := range kv {
		out = append(out, key+"="+value)
	}
	return out
}

// baseEnv is the environment shared by the service and the hook processes:
// every run uses its own runtime, state, config and home folders.
func baseEnv(runtimeBase, stateHome, configHome, tmpDir, home string) []string {
	return replaceEnv(os.Environ(), []string{"CRUCIBLE_HUB", "CRUCIBLE_SESSION_ID"}, map[string]string{
		"XDG_RUNTIME_DIR": runtimeBase,
		"XDG_STATE_HOME":  stateHome,
		"XDG_CONFIG_HOME": configHome,
		"TMPDIR":          tmpDir,
		"HOME":            home,
	})
}

// binaryService runs "<crucible> service run".
type binaryService struct {
	cmd        *exec.Cmd
	done       chan struct{}
	waitErr    error
	socketPath string
	log        *tailBuffer
}

func startBinaryService(crucible, socketPath, hubURL string, env []string) (*binaryService, error) {
	args := []string{"service", "run", "--hub", hubURL}
	if hubURL != "" {
		// The fake hub is tokenless and on loopback. The shipped command only
		// forwards without a machine token under this explicit test flag.
		args = append(args, "--insecure-no-auth")
	}
	// The process lifetime is managed with signals in Stop and Kill, so it is
	// deliberately not tied to a cancellable context.
	// #nosec G204 -- crucible is the operator-supplied path to the built binary.
	cmd := exec.CommandContext(context.Background(), crucible, args...)
	cmd.Env = env
	cmd.SysProcAttr = childSysProcAttr()
	logw := newTailBuffer(serviceLogLimit)
	cmd.Stdout = io.Discard
	cmd.Stderr = logw
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("loadtest: start service: %w", err)
	}
	s := &binaryService{
		cmd:        cmd,
		done:       make(chan struct{}),
		socketPath: socketPath,
		log:        logw,
	}
	go func() {
		s.waitErr = cmd.Wait()
		close(s.done)
	}()
	return s, nil
}

func (s *binaryService) PID() int { return s.cmd.Process.Pid }

func (s *binaryService) WaitReady(ctx context.Context) error {
	err := waitFor(ctx, serviceReadyTimeout, 20*time.Millisecond, "the service events socket", func() bool {
		select {
		case <-s.done:
			return false
		default:
		}
		return dialUnix(s.socketPath) == nil
	})
	if err != nil {
		return fmt.Errorf("%w (service output: %s)", err, s.log.String())
	}
	return nil
}

func (s *binaryService) Stop(ctx context.Context) error {
	select {
	case <-s.done:
		return nil
	default:
	}
	if err := s.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		_ = s.cmd.Process.Kill()
		<-s.done
		return nil
	}
	timer := time.NewTimer(serviceStopTimeout)
	defer timer.Stop()
	select {
	case <-s.done:
		return nil
	case <-timer.C:
		_ = s.cmd.Process.Kill()
		<-s.done
		return errors.New("loadtest: service did not stop after SIGTERM; killed it")
	case <-ctx.Done():
		_ = s.cmd.Process.Kill()
		<-s.done
		return ctx.Err()
	}
}

func (s *binaryService) Kill() error {
	select {
	case <-s.done:
		return nil
	default:
	}
	_ = s.cmd.Process.Kill()
	<-s.done
	return nil
}

func (s *binaryService) LogTail(n int) []string { return s.log.LogTail(n) }

// childService runs the configurable service as a child process of
// crucible-load ("crucible-load __serve ..."). The shipped "service run"
// command has no flag for the outbox cap or the forwarder backoff, so a run
// that needs either uses this mode. It is a separate process, so the service
// does not share the load generator's CPU or memory.
type childService struct {
	cmd        *exec.Cmd
	done       chan struct{}
	waitErr    error
	socketPath string
	log        *tailBuffer
}

func startChildService(runtimeDir, outboxPath, socketPath, hubURL string, capBytes int64, initialBackoff, maxBackoff, trimInterval time.Duration) (*childService, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("loadtest: find executable: %w", err)
	}
	args := []string{
		"__serve",
		"--runtime-dir", runtimeDir,
		"--outbox", outboxPath,
		"--hub", hubURL,
		"--initial-backoff", initialBackoff.String(),
		"--max-backoff", maxBackoff.String(),
		"--trim-interval", trimInterval.String(),
	}
	if capBytes > 0 {
		args = append(args, "--cap-bytes", strconv.FormatInt(capBytes, 10))
	}

	var cmd *exec.Cmd
	if strings.HasSuffix(exe, ".test") {
		// In a test binary, run the helper test that calls Serve.
		helperArgs := append([]string{"-test.run=TestServeHelper", "--"}, args...)
		// #nosec G204 -- the executable is this test binary and the arguments are fixed.
		cmd = exec.CommandContext(context.Background(), exe, helperArgs...)
		cmd.Env = append(os.Environ(), "LOADTEST_SERVE_HELPER=1")
	} else {
		// #nosec G204 -- the executable is this tool and the arguments are fixed.
		cmd = exec.CommandContext(context.Background(), exe, args...)
	}

	cmd.SysProcAttr = childSysProcAttr()
	logw := newTailBuffer(serviceLogLimit)
	cmd.Stdout = io.Discard
	cmd.Stderr = logw
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("loadtest: start service child: %w", err)
	}
	s := &childService{
		cmd:        cmd,
		done:       make(chan struct{}),
		socketPath: socketPath,
		log:        logw,
	}
	go func() {
		s.waitErr = cmd.Wait()
		close(s.done)
	}()
	return s, nil
}

func (s *childService) PID() int { return s.cmd.Process.Pid }

func (s *childService) WaitReady(ctx context.Context) error {
	err := waitFor(ctx, serviceReadyTimeout, 20*time.Millisecond, "the child service events socket", func() bool {
		select {
		case <-s.done:
			return false
		default:
		}
		return dialUnix(s.socketPath) == nil
	})
	if err != nil {
		return fmt.Errorf("%w (service output: %s)", err, s.log.String())
	}
	return nil
}

func (s *childService) Stop(ctx context.Context) error {
	select {
	case <-s.done:
		return nil
	default:
	}
	if err := s.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		_ = s.cmd.Process.Kill()
		<-s.done
		return nil
	}
	timer := time.NewTimer(serviceStopTimeout)
	defer timer.Stop()
	select {
	case <-s.done:
		return nil
	case <-timer.C:
		_ = s.cmd.Process.Kill()
		<-s.done
		return errors.New("loadtest: service child did not stop after SIGTERM; killed it")
	case <-ctx.Done():
		_ = s.cmd.Process.Kill()
		<-s.done
		return ctx.Err()
	}
}

func (s *childService) Kill() error {
	select {
	case <-s.done:
		return nil
	default:
	}
	_ = s.cmd.Process.Kill()
	<-s.done
	return nil
}

func (s *childService) LogTail(n int) []string { return s.log.LogTail(n) }

// dialUnix tries one connection to a Unix socket.
func dialUnix(path string) error {
	var dialer net.Dialer
	conn, err := dialer.Dial("unix", path)
	if err != nil {
		return err
	}
	return conn.Close()
}
