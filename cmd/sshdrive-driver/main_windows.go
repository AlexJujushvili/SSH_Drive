//go:build windows

// Command sshdrive-driver mounts an SSH server's directory as a Windows
// drive over SFTP - the SSH counterpart of androidfs-driver. By default a
// terminal window stays open streaming the operations log; closing it
// (or Ctrl+C) unmounts and exits. Pass -background to run hidden instead.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"

	"sshdrive/internal/config"
	"sshdrive/internal/driver"
	"sshdrive/internal/remote"

	"golang.org/x/term"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

type options struct {
	configPath string
	console    bool
	background bool
	check      bool
}

func main() {
	var opt options
	fs := flag.NewFlagSet("sshdrive-driver", flag.ExitOnError)

	fs.StringVar(&opt.configPath, "config", "", "path to the config file (default: config.json next to the exe; created empty if missing)")
	fs.BoolVar(&opt.console, "console", false, "keep the console window open with the operations log (this is the default)")
	fs.BoolVar(&opt.background, "background", false, "run without a window: hide the console and log to a file instead")
	fs.BoolVar(&opt.background, "hide", false, "alias for -background")
	fs.BoolVar(&opt.check, "check", false, "only connect, list the remote root and exit (no mount)")
	fs.BoolVar(&flagVersion, "version", false, "print version and exit")

	fs.Parse(os.Args[1:])
	if flagVersion {
		fmt.Println("sshdrive-driver " + version)
		return
	}

	if opt.configPath == "" {
		opt.configPath = config.DefaultPath()
	}
	// The config file is the only configuration source. A missing file is
	// created empty (next to the exe by default) so there is always
	// something concrete to edit; stop there and let the user fill it in.
	cfg, created, err := config.LoadOrCreate(opt.configPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "sshdrive-driver:", err)
		waitForEnterIfTerminal()
		os.Exit(1)
	}
	if created || cfg.Host == "" || cfg.User == "" || cfg.DriveLetter == "" {
		// First run (or an incomplete file): in a terminal, walk through
		// filling it in with prompts and carry on; without one, create
		// the empty file, say so, and stop.
		if term.IsTerminal(int(os.Stdin.Fd())) {
			filled, err := promptConfig(cfg, opt.configPath, created, os.Stdin)
			if err != nil {
				fmt.Fprintln(os.Stderr, "sshdrive-driver:", err)
				waitForEnterIfTerminal()
				os.Exit(1)
			}
			cfg = filled
		} else {
			if created {
				printConfigCreated(opt.configPath)
				waitForEnterIfTerminal()
				os.Exit(1)
			}
		}
	}
	if err := cfg.Validate(); err != nil {
		fmt.Fprintf(os.Stderr, "sshdrive-driver: %v\n  config: %s\n", err, opt.configPath)
		waitForEnterIfTerminal()
		os.Exit(1)
	}

	// The terminal window stays open by default and streams the
	// operations log; closing it (or Ctrl+C) stops the program. Only an
	// explicit -background / SSHDRIVE_BACKGROUND=1 (or SSHDRIVE_CONSOLE=0)
	// runs hidden with a log file. -check always behaves like console mode.
	consoleMode := true
	if os.Getenv("SSHDRIVE_BACKGROUND") != "" || os.Getenv("SSHDRIVE_CONSOLE") == "0" {
		consoleMode = false
	}
	if os.Getenv("SSHDRIVE_CONSOLE") != "" && os.Getenv("SSHDRIVE_CONSOLE") != "0" {
		consoleMode = true
	}
	if opt.console {
		consoleMode = true
	}
	if opt.background {
		consoleMode = false
	}
	if opt.check {
		consoleMode = true
	}
	setupLogging(consoleMode)

	// Prompting needs a real console; in hidden mode the password must
	// come from the config file. When a key file is
	// configured, do not prompt at all - key authentication may well be
	// all the server needs, and asking on every launch is pure friction.
	if cfg.Password == "" && consoleMode && !keyFileUsable(cfg.KeyPath) {
		cfg.Password = promptPassword(cfg)
	}

	if consoleMode && !opt.check {
		printBanner(cfg)
	}

	if opt.check {
		if err := check(cfg); err != nil {
			slog.Error("check failed", "error", err)
			os.Exit(1)
		}
		return
	}

	release, ok := acquireInstance()
	if !ok {
		slog.Warn("another sshdrive-driver instance is already running; exiting")
		return
	}
	defer release()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if consoleMode {
		// Also stop cleanly when the console window itself is closed
		// (CTRL_CLOSE_EVENT), which os/signal does not deliver.
		installConsoleCtrlHandler(stop)
	}

	slog.Info("sshdrive-driver starting", "version", version, "config", opt.configPath, "target", cfg.String())
	if err := driver.Run(ctx, cfg); err != nil {
		slog.Error("driver stopped", "error", err)
		os.Exit(1)
	}
	slog.Info("disconnected — drive unmounted. Goodbye!")
}

var flagVersion bool

func setupLogging(consoleMode bool) {
	if consoleMode {
		enableVirtualTerminalProcessing()
		slog.SetDefault(slog.New(newConsoleHandler(os.Stderr)))
		return
	}
	hideConsole()
	if logFile := openLogFile(); logFile != nil {
		slog.SetDefault(slog.New(slog.NewTextHandler(logFile, &slog.HandlerOptions{
			Level: slog.LevelInfo,
		})))
	}
}

// keyFileUsable reports whether cfg names an existing private key file.
func keyFileUsable(path string) bool {
	if path == "" {
		return false
	}
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

// promptPassword asks for the login password on the terminal without
// echoing it. It only runs in console mode; an empty answer means
// "try key authentication only".
func promptPassword(cfg config.Config) string {
	fd := int(os.Stdin.Fd())
	if !term.IsTerminal(fd) {
		return ""
	}
	fmt.Fprintf(os.Stderr, "SSH password for %s@%s (Enter for key-only): ", cfg.User, cfg.Host)
	data, err := term.ReadPassword(fd)
	fmt.Fprintln(os.Stderr)
	if err != nil {
		return ""
	}
	return strings.TrimRight(string(data), "\r\n")
}

// check connects, lists the remote root and reports the free space.
func check(cfg config.Config) error {
	client, err := remote.Dial(cfg, nil)
	if err != nil {
		return err
	}
	defer func() { _ = client.Close() }()

	root, err := client.RemoteRoot()
	if err != nil {
		return err
	}
	entries, err := client.SFTP().ReadDir(root)
	if err != nil {
		return fmt.Errorf("list %s: %w", root, err)
	}
	fmt.Printf("OK %s (remote root %s)\n", cfg.String(), root)
	for _, e := range entries {
		kind := "file"
		if e.IsDir() {
			kind = "dir "
		} else if e.Mode()&os.ModeSymlink != 0 {
			kind = "link"
		}
		fmt.Printf("  %s %10d  %s\n", kind, e.Size(), e.Name())
	}
	if vfs, err := client.SFTP().StatVFS(root); err == nil {
		fmt.Printf("  disk: %d bytes total, %d bytes free\n", vfs.TotalSpace(), vfs.FreeSpace())
	}
	return nil
}

var (
	kernel32         = syscall.NewLazyDLL("kernel32.dll")
	procCreateMutexW = kernel32.NewProc("CreateMutexW")
	procSetLastError = kernel32.NewProc("SetLastError")
)

// acquireInstance allows only one driver per Windows session.
func acquireInstance() (release func(), ok bool) {
	name, err := syscall.UTF16PtrFromString(`Local\SshDriveDriver`)
	if err != nil {
		return func() {}, true
	}

	procSetLastError.Call(0)
	handle, _, callErr := procCreateMutexW.Call(0, 0, uintptr(unsafe.Pointer(name)))
	if handle == 0 {
		return func() {}, true
	}

	release = func() { _ = syscall.CloseHandle(syscall.Handle(handle)) }
	if callErr == syscall.ERROR_ALREADY_EXISTS {
		release()
		return func() {}, false
	}
	return release, true
}

// hideConsole detaches the process from the console so starting the driver
// does not leave a terminal window behind. Use -console or
// SSHDRIVE_CONSOLE=1 to keep it.
func hideConsole() {
	freeConsole := kernel32.NewProc("FreeConsole")
	_, _, _ = freeConsole.Call()
}

// openLogFile returns the log destination used when the console is hidden.
func openLogFile() *os.File {
	dir, err := os.UserCacheDir()
	if err != nil {
		dir = os.TempDir()
	}
	dir = filepath.Join(dir, "SshDrive")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil
	}

	file, err := os.OpenFile(filepath.Join(dir, "sshdrive-driver.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return nil
	}
	return file
}
