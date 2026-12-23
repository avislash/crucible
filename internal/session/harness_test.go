package session

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"
	"golang.org/x/term"
)

// TestMain doubles as the fake harness and as a stand-alone holder. When
// CRUCIBLE_TEST_HARNESS is set, Host re-executes the test binary and this
// function acts as the harness; when CRUCIBLE_TEST_HOLDER is set, it calls
// Host and exits immediately afterwards, like the real session-host process.
// The harness check comes first because the holder's harness child inherits
// both variables.
func TestMain(m *testing.M) {
	if mode := os.Getenv("CRUCIBLE_TEST_HARNESS"); mode != "" {
		runHarness(mode)
		return
	}
	if os.Getenv("CRUCIBLE_TEST_HOLDER") != "" {
		runHolder()
		return
	}
	os.Exit(m.Run())
}

// runHolder hosts one session and exits as soon as Host returns, reproducing
// the lifetime of the real session-host process.
func runHolder() {
	self, err := filepath.Abs(os.Args[0])
	if err != nil {
		fmt.Fprintf(os.Stderr, "holder: %v\n", err)
		os.Exit(2)
	}

	env := make([]string, 0, len(os.Environ())+1)
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "CRUCIBLE_TEST_HOLDER=") || strings.HasPrefix(kv, "CRUCIBLE_TEST_HARNESS=") {
			continue
		}
		env = append(env, kv)
	}
	env = append(env, "CRUCIBLE_TEST_HARNESS="+os.Getenv("CRUCIBLE_TEST_HARNESS_MODE"))

	spec := Spec{
		ID:          os.Getenv("CRUCIBLE_TEST_SESSION_ID"),
		Name:        "holder-test",
		Argv:        []string{self},
		Dir:         os.Getenv("CRUCIBLE_TEST_DIR"),
		Env:         env,
		Size:        Size{Cols: 80, Rows: 24},
		ReplayBytes: 64 << 10,
	}
	code, err := Host(context.Background(), os.Getenv("CRUCIBLE_TEST_RUNTIME_DIR"), spec)
	if err != nil {
		fmt.Fprintf(os.Stderr, "holder: Host: %v\n", err)
		os.Exit(2)
	}
	os.Exit(code)
}

func runHarness(mode string) {
	fmt.Printf("ID %s\n", os.Getenv("CRUCIBLE_SESSION_ID"))

	switch mode {
	case "echo":
		echoLoop()
	case "size":
		ch := make(chan os.Signal, 8)
		signal.Notify(ch, syscall.SIGWINCH)
		printSize()
		go func() {
			for range ch {
				printSize()
			}
		}()
		sizeEchoLoop()
	case "exit":
		fmt.Println("READY")
		waitLine()
		fmt.Print("FINAL")
		os.Exit(envInt("CRUCIBLE_TEST_EXIT", 0))
	case "flood":
		// Produce enough output that a view which never reads blocks the
		// holder's writer, then exit.
		fmt.Println("READY")
		waitLine()
		_, _ = os.Stdout.WriteString(strings.Repeat("x", 512<<10))
		fmt.Print("FINAL")
		os.Exit(envInt("CRUCIBLE_TEST_EXIT", 0))
	case "forever":
		// Keep producing output until killed. Used to test active-view
		// back-pressure and stall disconnection.
		fmt.Println("READY")
		chunk := []byte(strings.Repeat("x", 32<<10))
		for {
			if _, err := os.Stdout.Write(chunk); err != nil {
				os.Exit(1)
			}
			time.Sleep(time.Millisecond)
		}
	case "flood8":
		// Produce more than the non-active behind threshold, then exit.
		fmt.Println("READY")
		waitLine()
		chunk := []byte(strings.Repeat("x", 64<<10))
		for i := 0; i < 160; i++ { // 10 MiB
			if _, err := os.Stdout.Write(chunk); err != nil {
				os.Exit(1)
			}
		}
		fmt.Print("FINAL")
		os.Exit(envInt("CRUCIBLE_TEST_EXIT", 0))
	case "query":
		// Ask the terminal for its device attributes, then echo input. The
		// query must not be replayed to a later view.
		fmt.Print("\x1b[c")
		echoLoop()
	case "modes":
		// Change DEC private modes before echoing input, so a later view's
		// replay can be checked for the mode prefix.
		fmt.Print("\x1b[?1049h\x1b[?25lMODES\n")
		echoLoop()
	case "kitty":
		// Push kitty keyboard flags before waiting for input, then pop them.
		// A reattached view must see a balanced push/pop, not two pushes.
		fmt.Print("\x1b[>1uKITTY\n")
		waitLine()
		fmt.Print("\x1b[<uPOPPED\n")
		os.Exit(0)
	case "focus":
		// Enable focus reporting and print a FOCUS line for every focus report
		// the holder writes to the PTY. A view's focus state must be re-applied
		// when it becomes active.
		if _, err := term.MakeRaw(int(os.Stdin.Fd())); err != nil {
			fmt.Fprintf(os.Stderr, "make raw: %v\n", err)
			os.Exit(2)
		}
		fmt.Print("\x1b[?1004hREADY\n")

		var input []byte
		buf := make([]byte, 1024)
		for {
			n, err := os.Stdin.Read(buf)
			if n > 0 {
				input = append(input, buf[:n]...)
			scan:
				for {
					iI := bytes.Index(input, []byte("\x1b[I"))
					iO := bytes.Index(input, []byte("\x1b[O"))
					var idx int
					var state byte
					switch {
					case iI >= 0 && (iO < 0 || iI < iO):
						idx, state = iI, 'I'
					case iO >= 0:
						idx, state = iO, 'O'
					default:
						break scan
					}
					fmt.Printf("FOCUS %c\n", state)
					input = input[idx+3:]
				}
			}
			if err != nil {
				os.Exit(0)
			}
		}
	case "winch":
		// Ask for a cursor position and device attributes on start and on every
		// SIGWINCH, then read the answers the terminals send. The STAT lines let
		// a test see how many resizes happened and which view's answers arrived.
		if _, err := term.MakeRaw(int(os.Stdin.Fd())); err != nil {
			fmt.Fprintf(os.Stderr, "make raw: %v\n", err)
			os.Exit(2)
		}

		var stateMu sync.Mutex
		var outMu sync.Mutex
		winches := 0
		var input []byte

		printStat := func() {
			stateMu.Lock()
			w := winches
			aCPR := bytes.Count(input, []byte("\x1b[10;10R"))
			aDA := bytes.Count(input, []byte("\x1b[?1;2c"))
			bCPR := bytes.Count(input, []byte("\x1b[20;20R"))
			bDA := bytes.Count(input, []byte("\x1b[>1;2c"))
			stateMu.Unlock()

			outMu.Lock()
			fmt.Printf("STAT %d %d %d %d %d\n", w, aCPR, aDA, bCPR, bDA)
			outMu.Unlock()
		}
		sendQueries := func() {
			outMu.Lock()
			fmt.Print("\x1b[6n\x1b[c")
			outMu.Unlock()
		}

		winchCh := make(chan os.Signal, 8)
		signal.Notify(winchCh, syscall.SIGWINCH)
		go func() {
			for range winchCh {
				stateMu.Lock()
				winches++
				stateMu.Unlock()
				sendQueries()
				printStat()
			}
		}()
		go func() {
			ticker := time.NewTicker(100 * time.Millisecond)
			defer ticker.Stop()
			for range ticker.C {
				printStat()
			}
		}()

		fmt.Println("READY")
		sendQueries()

		buf := make([]byte, 1024)
		for {
			n, err := os.Stdin.Read(buf)
			if n > 0 {
				stateMu.Lock()
				input = append(input, buf[:n]...)
				stateMu.Unlock()
				printStat()
			}
			if err != nil {
				os.Exit(0)
			}
		}
	case "grandchild":
		// Start a detached grandchild that floods the PTY forever, then exit.
		// The grandchild keeps the PTY slave open, so the holder sees endless
		// output even after the harness is gone.
		fmt.Println("READY")
		cmd := exec.CommandContext(context.Background(), "sh", "-c", "while :; do printf x; done") // #nosec G204 -- fixed test command
		cmd.Stdout = os.Stdout
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := cmd.Start(); err != nil {
			fmt.Fprintf(os.Stderr, "start grandchild: %v\n", err)
			os.Exit(2)
		}
		if pidFile := os.Getenv("CRUCIBLE_TEST_GRANDCHILD_PID_FILE"); pidFile != "" {
			_ = os.WriteFile(pidFile, []byte(strconv.Itoa(cmd.Process.Pid)), 0o600) // #nosec G703 -- test fixture path from the test environment
		}
		os.Exit(envInt("CRUCIBLE_TEST_EXIT", 3))
	case "region":
		// Print a caller-supplied region sequence in two writes, so the holder
		// must carry a split CSI across reads. CRUCIBLE_TEST_REGION holds the
		// bytes; PRINTED marks the end.
		fmt.Println("READY")
		waitLine()
		seq := []byte(os.Getenv("CRUCIBLE_TEST_REGION"))
		n := len(seq) / 2
		if n == 0 {
			n = len(seq)
		}
		_, _ = os.Stdout.Write(seq[:n])
		time.Sleep(20 * time.Millisecond)
		_, _ = os.Stdout.Write(seq[n:])
		fmt.Println("PRINTED")
		waitLine()
		os.Exit(0)
	case "splitcolor":
		// Write the first half of a colour CSI, signal the test through a file,
		// wait, then write the rest. A holder sequence must not be inserted
		// inside the split sequence. Raw mode keeps the terminal from echoing
		// the test's input newline into the middle of the sequence.
		if _, err := term.MakeRaw(int(os.Stdin.Fd())); err != nil {
			fmt.Fprintf(os.Stderr, "make raw: %v\n", err)
			os.Exit(2)
		}
		fmt.Println("READY")
		waitLine()
		fmt.Print("\x1b[38;5;")
		writePart1Marker()
		waitLine()
		fmt.Print("196mRED\n")
		waitLine()
		os.Exit(0)
	case "splitutf8":
		// Write the first byte of a UTF-8 character, signal the test, wait,
		// then write the rest. A holder sequence must not split the character.
		if _, err := term.MakeRaw(int(os.Stdin.Fd())); err != nil {
			fmt.Fprintf(os.Stderr, "make raw: %v\n", err)
			os.Exit(2)
		}
		fmt.Println("READY")
		waitLine()
		_, _ = os.Stdout.Write([]byte{0xE2})
		writePart1Marker()
		waitLine()
		_, _ = os.Stdout.Write([]byte{0x82, 0xAC})
		fmt.Print("EURO\n")
		waitLine()
		os.Exit(0)
	case "regionflood":
		// Fill the replay buffer with harness region resets, then wait. A very
		// tall view attaching afterwards must not have its attach dropped by
		// the pending limit. Raw mode keeps the replay free of echoed input.
		if _, err := term.MakeRaw(int(os.Stdin.Fd())); err != nil {
			fmt.Fprintf(os.Stderr, "make raw: %v\n", err)
			os.Exit(2)
		}
		fmt.Println("READY")
		waitLine()
		n := envInt("CRUCIBLE_TEST_REGION_FLOOD", 32768)
		_, _ = os.Stdout.WriteString(strings.Repeat("\x1b[r", n))
		fmt.Print("FLOODED")
		waitLine()
		fmt.Println("DONE")
		os.Exit(0)
	case "umask":
		fmt.Println("READY")
		waitLine()
		f, err := os.OpenFile(os.Getenv("CRUCIBLE_TEST_UMASK_FILE"), os.O_CREATE|os.O_WRONLY, 0o666) // #nosec G302,G703 -- test path, and the umask under test decides the final mode
		if err != nil {
			fmt.Fprintf(os.Stderr, "create umask file: %v\n", err)
			os.Exit(2)
		}
		if err := f.Close(); err != nil {
			fmt.Fprintf(os.Stderr, "close umask file: %v\n", err)
			os.Exit(2)
		}
		fmt.Println("CREATED")
		os.Exit(0)
	case "signal":
		fmt.Println("READY")
		waitLine()
		fmt.Print("FINAL")
		// A process-directed signal is delivered asynchronously: the kernel
		// may hand it to another thread, so returning to user code and
		// exiting immediately can win the race and report 99 instead of the
		// signal. Wait for the signal to terminate the process. The sleep is
		// only a fallback, so a signal that is never delivered fails the
		// test with a visible 99 instead of hanging it.
		_ = syscall.Kill(os.Getpid(), envSignal("CRUCIBLE_TEST_SIGNAL"))
		time.Sleep(5 * time.Second)
		os.Exit(99)
	default:
		fmt.Fprintf(os.Stderr, "unknown harness mode %q\n", mode)
		os.Exit(2)
	}
}

// echoLoop reads lines from the terminal and prints a marker for each one.
func echoLoop() {
	scanner := bufio.NewScanner(os.Stdin)
	for scanner.Scan() {
		fmt.Printf("GOT %s\n", scanner.Text())
	}
	os.Exit(0)
}

// sizeEchoLoop reports the current PTY size before echoing each line. A test
// can send input and use the echoed SIZE line as a round trip proving the
// harness saw any earlier resize.
func sizeEchoLoop() {
	scanner := bufio.NewScanner(os.Stdin)
	for scanner.Scan() {
		printSize()
		fmt.Printf("GOT %s\n", scanner.Text())
	}
	os.Exit(0)
}

func waitLine() {
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Scan()
}

// writePart1Marker tells a test that the harness has written the first half of
// a split sequence, without writing anything else to the terminal.
func writePart1Marker() {
	if path := os.Getenv("CRUCIBLE_TEST_PART1_FILE"); path != "" {
		_ = os.WriteFile(path, []byte("1"), 0o600) // #nosec G703 -- test fixture path
	}
}

func printSize() {
	ws, err := pty.GetsizeFull(os.Stdout)
	if err != nil {
		return
	}
	fmt.Printf("SIZE %d %d\n", ws.Cols, ws.Rows)
}

func envInt(key string, fallback int) int {
	value := os.Getenv(key)
	if value == "" {
		return fallback
	}
	n, err := strconv.Atoi(value)
	if err != nil {
		return fallback
	}
	return n
}

func envSignal(key string) syscall.Signal {
	n := envInt(key, int(syscall.SIGTERM))
	return syscall.Signal(n)
}
