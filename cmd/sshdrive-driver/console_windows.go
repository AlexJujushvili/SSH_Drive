//go:build windows

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"unsafe"

	"sshdrive/internal/config"

	"golang.org/x/term"
)

// ---------------------------------------------------------------------------
// Pretty console logging
//
// In console mode the driver is a long-running terminal program: the
// window stays open, file-system and connection events stream by as
// colour-coded one-liners, and closing the window (or Ctrl+C) stops the
// program cleanly. NO_COLOR=1 (or TERM=dumb) disables the colours.

var colorEnabled = os.Getenv("NO_COLOR") == "" && os.Getenv("TERM") != "dumb"

func c(code, s string) string {
	if !colorEnabled {
		return s
	}
	return "\x1b[" + code + "m" + s + "\x1b[0m"
}

// enableVirtualTerminalProcessing turns on ANSI escape sequences for the
// stderr console (Windows 10+).
func enableVirtualTerminalProcessing() {
	getMode := kernel32.NewProc("GetConsoleMode")
	setMode := kernel32.NewProc("SetConsoleMode")
	var mode uint32
	handle := os.Stderr.Fd()
	if r, _, _ := getMode.Call(handle, uintptr(unsafe.Pointer(&mode))); r != 0 {
		const enableVirtualTerminalProcessing = 0x0004
		_, _, _ = setMode.Call(handle, uintptr(mode|enableVirtualTerminalProcessing))
	}
}

// consoleHandler is a compact, colourised slog handler:
//
//	14:02:11  INFO   S: mounted  drive=S: target=ubuntu@...
//	14:02:13  INFO   ↓ read .profile (946 B ×1)    ← rendered in dim attrs
type consoleHandler struct {
	w     io.Writer
	level slog.Level
	attrs []slog.Attr
	group string
	mu    *sync.Mutex
}

func newConsoleHandler(w io.Writer) *consoleHandler {
	return &consoleHandler{w: w, level: slog.LevelDebug, mu: &sync.Mutex{}}
}

func (h *consoleHandler) Enabled(_ context.Context, l slog.Level) bool {
	return l >= h.level
}

func levelPill(l slog.Level) string {
	switch {
	case l >= slog.LevelError:
		return c("1;31", "ERROR")
	case l >= slog.LevelWarn:
		return c("1;33", "WARN ")
	case l >= slog.LevelInfo:
		return c("1;32", "INFO ")
	default:
		return c("90", "DEBUG")
	}
}

func (h *consoleHandler) Handle(_ context.Context, r slog.Record) error {
	var b strings.Builder
	b.WriteString(c("90", r.Time.Format("15:04:05")))
	b.WriteString("  ")
	b.WriteString(levelPill(r.Level))
	b.WriteString("  ")
	b.WriteString(r.Message)

	appendAttr := func(a slog.Attr) {
		key := a.Key
		if h.group != "" {
			key = h.group + "." + key
		}
		val := a.Value.String()
		if strings.ContainsAny(val, " \t\"") {
			val = fmt.Sprintf("%q", val)
		}
		b.WriteString(c("90", "  "+key+"="+val))
	}
	for _, a := range h.attrs {
		appendAttr(a)
	}
	r.Attrs(func(a slog.Attr) bool {
		appendAttr(a)
		return true
	})
	b.WriteByte('\n')

	h.mu.Lock()
	defer h.mu.Unlock()
	_, err := io.WriteString(h.w, b.String())
	return err
}

func (h *consoleHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	clone := *h
	clone.attrs = append(append([]slog.Attr{}, h.attrs...), attrs...)
	return &clone
}

func (h *consoleHandler) WithGroup(name string) slog.Handler {
	clone := *h
	if h.group == "" {
		clone.group = name
	} else {
		clone.group = h.group + "." + name
	}
	return &clone
}

// printBanner draws the session header shown when the console opens.
func printBanner(cfg config.Config) {
	rule := c("90", strings.Repeat("─", 58))
	fmt.Fprintln(os.Stderr, rule)
	fmt.Fprintf(os.Stderr, "  %s %s\n", c("1;36", "SSHDrive"), c("90", "v"+version))
	fmt.Fprintf(os.Stderr, "  %s  %s@%s  ->  %s:\n", c("90", "Server "), cfg.User, cfg.Address(), cfg.DriveLetter)
	fmt.Fprintf(os.Stderr, "  %s  %s\n", c("90", "Remote "), cfg.RemotePath)
	fmt.Fprintf(os.Stderr, "  %s  %s\n", c("90", "Drive  "), cfg.VolumeName)
	fmt.Fprintf(os.Stderr, "  %s\n", c("90", "Close this window or press Ctrl+C to disconnect."))
	fmt.Fprintln(os.Stderr, rule)
}

// printConfigCreated announces, prominently, that a new empty config file
// was created and must be filled in before the program can run.
func printConfigCreated(path string) {
	enableVirtualTerminalProcessing()
	rule := c("90", strings.Repeat("─", 58))
	fmt.Fprintln(os.Stderr, rule)
	fmt.Fprintf(os.Stderr, "  %s\n", c("1;33", "Created a new EMPTY config file:"))
	fmt.Fprintf(os.Stderr, "  %s\n\n", c("1;36", path))
	fmt.Fprintln(os.Stderr, c("90", "  Fill in at least these fields, then run the program again:"))
	fmt.Fprintln(os.Stderr, "    \"host\"         server IP address or hostname")
	fmt.Fprintln(os.Stderr, "    \"user\"         SSH username")
	fmt.Fprintln(os.Stderr, "    \"driveLetter\"  Windows drive letter, e.g. \"S\"")
	fmt.Fprintln(os.Stderr)
	fmt.Fprintln(os.Stderr, c("90", "  A full example is in config.example.json (project root)."))
	fmt.Fprintln(os.Stderr, rule)
}

// promptConfig walks the user through filling a new/incomplete config
// file in the terminal. Each question shows a suggested value in
// [brackets] - pressing Enter accepts it, typing replaces it. The
// remaining fields are written automatically with sensible values.
// The finished config is saved to path and returned.
func promptConfig(initial config.Config, path string, created bool, input io.Reader) (config.Config, error) {
	enableVirtualTerminalProcessing()
	reader := bufio.NewReader(input)

	rule := c("90", strings.Repeat("─", 58))
	fmt.Fprintln(os.Stderr, rule)
	fmt.Fprintf(os.Stderr, "  %s\n", c("1;36", "SSHDrive first-run setup"))
	if created {
		fmt.Fprintf(os.Stderr, "  %s %s\n", c("1;33", "Created a new EMPTY config file:"), c("1;36", path))
	} else {
		fmt.Fprintf(os.Stderr, "  %s %s\n", c("1;33", "Config file needs attention:"), c("1;36", path))
	}
	fmt.Fprintln(os.Stderr, c("90", "  Press Enter to accept the value in [brackets], or type your own."))
	fmt.Fprintln(os.Stderr, rule)

	// ask shows current (or the suggestion when current is empty) and
	// returns the typed value, or the shown one on a bare Enter.
	ask := func(label, current, suggestion string) string {
		shown := suggestion
		if strings.TrimSpace(current) != "" {
			shown = current
		}
		fmt.Fprintf(os.Stderr, "  %s [%s]: ", c("1;36", label), shown)
		line, err := reader.ReadString('\n')
		if err != nil && line == "" {
			return shown // EOF: accept the shown value
		}
		if v := strings.TrimSpace(line); v != "" {
			return v
		}
		return shown
	}

	cfg := initial
	cfg.Host = ask("host", cfg.Host, "141.147.61.240")
	for {
		s := ask("port", portString(cfg.Port), "22")
		if n, err := strconv.Atoi(s); err == nil && n >= 1 && n <= 65535 {
			cfg.Port = n
			break
		}
		fmt.Fprintln(os.Stderr, c("1;31", "  Please enter a number between 1 and 65535."))
	}
	cfg.User = ask("user", cfg.User, "ubuntu")
	cfg.KeyPath = ask("keyPath", cfg.KeyPath, `C:\Users\Alex751\Desktop\shh\ssh-key-2026-08-21.key`)
	cfg.RemotePath = ask("remotePath", cfg.RemotePath, "/home/ubuntu")
	for {
		s := ask("driveLetter", cfg.DriveLetter, "S")
		s = strings.ToUpper(strings.TrimSpace(strings.TrimSuffix(s, ":")))
		if len(s) == 1 && s[0] >= 'A' && s[0] <= 'Z' {
			cfg.DriveLetter = s
			break
		}
		fmt.Fprintln(os.Stderr, c("1;31", "  Please enter a single letter, e.g. S."))
	}

	// The rest is written automatically.
	if cfg.VolumeName == "" {
		cfg.VolumeName = "SSHDrive"
	}
	if cfg.HostKeyPolicy == "" {
		cfg.HostKeyPolicy = config.HostKeyTOFU
	}
	if cfg.ConnectTimeoutSec <= 0 {
		cfg.ConnectTimeoutSec = 15
	}

	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return cfg, err
	}
	if err := os.WriteFile(path, append(data, '\n'), 0o600); err != nil {
		return cfg, fmt.Errorf("save config %s: %w", path, err)
	}
	fmt.Fprintf(os.Stderr, "  %s %s\n", c("1;32", "Saved:"), path)
	fmt.Fprintln(os.Stderr, rule)
	return cfg, nil
}

func portString(port int) string {
	if port == 0 {
		return ""
	}
	return strconv.Itoa(port)
}

// waitForEnterIfTerminal keeps an early-exit message readable when the
// program was launched by double-clicking the exe: without it the console
// window would close before the message can be read. It is skipped when
// stdin is not a terminal, and when the caller (connect.bat) already
// pauses at the end (SSHDRIVE_WAIT_HANDLED=1).
func waitForEnterIfTerminal() {
	if os.Getenv("SSHDRIVE_WAIT_HANDLED") != "" {
		return
	}
	if !term.IsTerminal(int(os.Stdin.Fd())) {
		return
	}
	fmt.Fprint(os.Stderr, c("90", "Press Enter to close..."))
	_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
}

// ---------------------------------------------------------------------------
// Window-close handling
//
// os/signal delivers Ctrl+C (SIGINT) on Windows, but clicking the console
// window's × button generates CTRL_CLOSE_EVENT, which Go does not turn
// into a signal - the process would simply be killed mid-flight. Register
// our own SetConsoleCtrlHandler so a window close cancels the context
// (unmount, close SSH, exit) and returns TRUE to stop default termination
// until main returns.

var consoleCtrlCancel context.CancelFunc

var (
	procSetConsoleCtrlHandler = kernel32.NewProc("SetConsoleCtrlHandler")
	consoleCtrlCallback       = syscall.NewCallback(onConsoleCtrl)
)

const (
	ctrlCEvent        = 0
	ctrlBreakEvent    = 1
	ctrlCloseEvent    = 2
	ctrlLogoffEvent   = 5
	ctrlShutdownEvent = 6
)

func onConsoleCtrl(ctrlType uint32) uintptr {
	switch ctrlType {
	case ctrlCEvent, ctrlBreakEvent, ctrlCloseEvent, ctrlLogoffEvent, ctrlShutdownEvent:
		if consoleCtrlCancel != nil {
			consoleCtrlCancel()
		}
		return 1 // TRUE: handled, do not terminate us yet
	}
	return 0
}

func installConsoleCtrlHandler(cancel context.CancelFunc) {
	consoleCtrlCancel = cancel
	_, _, _ = procSetConsoleCtrlHandler.Call(consoleCtrlCallback, 1)
}
