// Command crew-codex delivers crew fabric messages into threads of the shared
// Codex app-server daemon. It connects to the daemon's control socket and
// never starts, stops or restarts Codex or its threads.
//
//	crew-codex serve [flags]     run the driver (alone, the command prints usage)
//	crew-codex hook EVENT        run as a Codex hook (session-start, fill-notify)
//
// Where Codex has no shared daemon (Codex Desktop on Windows), crew-codex runs
// in hooks mode instead: each thread's own Codex hooks hand its mail in
// (internal/codexadapter/spool.go, docs/codex-desktop.md).
//
//	crew-codex serve-spool [flags]   run the hooks-mode driver
//	crew-codex hook spool EVENT      run as a hooks-mode hook (session-start, prompt, post-tool, stop)
//	crew-codex install-spool [--remove] [--hooks FILE]
//	                                 add (or remove) the hooks-mode hooks in ~/.codex/hooks.json
//	crew-codex send [--policy P] [--as SEAT] --to ADDRESS TEXT...
//	                             send a crew message from this Codex thread
//	crew-codex who               list Claude and Codex sessions with crew addresses
//	crew-codex seat COMMAND      take, leave, relieve or read crew seats (seat alone lists the commands)
//	crew-codex board COMMAND     read and write crew-board threads (board alone lists the commands)
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"crew-services/internal/codexadapter"
	"crew-services/internal/crewcli"
	"crew-services/internal/fabricclient"
	"crew-services/internal/hookspool"
)

const defaultDriverURL = "http://127.0.0.1:8788"

const usage = `usage:
  crew-codex send [--policy P] [--as SEAT] --to ADDRESS TEXT...
  crew-codex who [--all]        list running and recent sessions; --all lists every one
  crew-codex whoami [--person NAME]
  crew-codex seat COMMAND       take, leave, relieve or read crew seats
  crew-codex board COMMAND      read and write crew-board threads
  crew-codex hook EVENT         run as a Codex hook
  crew-codex serve [flags]      run the driver, which a user unit already does

hooks mode, for a Codex with no shared daemon (Codex Desktop on Windows):
  crew-codex serve-spool [-fabric-url URL] [-poll-interval D] [-keep D]
  crew-codex install-spool [--remove] [--hooks FILE]
  crew-codex hook spool EVENT
`

func main() {
	crewcli.LoadEnvDefaults()
	if len(os.Args) > 2 && os.Args[1] == "hook" && os.Args[2] == "spool" {
		spoolHook(os.Args[3:])
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "serve-spool" {
		crewcli.SetDefault("CREW_FABRIC_URL", "http://127.0.0.1:8787")
		if err := hookspool.Serve(hookspool.ServeOptions{Command: "crew-codex", Runtime: "codex", RuntimeName: "Codex Desktop", AdapterID: spoolAdapter(), DriverURL: driverURL(), StateDir: spoolDir(), FabricURL: os.Getenv("CREW_FABRIC_URL")}, os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "crew-codex:", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "install-spool" {
		os.Exit(installSpool(os.Args[2:]))
	}
	if len(os.Args) > 1 && os.Args[1] == "hook" {
		// A hook must never break the thread: always exit 0.
		hook(os.Args[2:])
		return
	}
	if len(os.Args) > 1 && (os.Args[1] == "send" || os.Args[1] == "who" || os.Args[1] == "whoami" || os.Args[1] == "seat" || os.Args[1] == "board") {
		os.Exit(crewcli.Main(context.Background(), os.Args[1:], os.Getenv("CODEX_THREAD_ID"), driverURL(), os.Stdin, os.Stdout, os.Stderr))
	}
	args, code, ok := crewcli.ServeArgs(os.Args[1:], usage, os.Stdout, os.Stderr)
	if !ok {
		os.Exit(code)
	}
	if err := serve(args); err != nil {
		fmt.Fprintln(os.Stderr, "crew-codex:", err)
		os.Exit(1)
	}
}

func hook(args []string) {
	if len(args) != 1 {
		return
	}
	data, err := io.ReadAll(io.LimitReader(os.Stdin, 1<<20))
	if err != nil {
		return
	}
	var in codexadapter.HookInput
	if json.Unmarshal(data, &in) != nil {
		return
	}
	if out := codexadapter.RunHook(context.Background(), driverURL(), args[0], in); len(out) > 0 {
		_, _ = os.Stdout.Write(out)
	}
}

// spoolDir is the hooks mode's spool, shared by the driver and the hooks.
func spoolDir() string {
	if dir := os.Getenv("CREW_CODEX_STATE"); dir != "" {
		return dir
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".crew-codex")
}

// spoolAdapter is the hooks-mode driver's fabric adapter. It starts with
// "crew-codex-" so posts name the runtime Codex, and differs from the daemon
// driver's so both can run against one fabric.
func spoolAdapter() string {
	if id := strings.TrimSpace(os.Getenv("CREW_CODEX_ADAPTER")); id != "" {
		return id
	}
	return "crew-codex-hooks"
}

func spoolHook(args []string) {
	if len(args) != 1 {
		return
	}
	data, err := io.ReadAll(io.LimitReader(os.Stdin, 4<<20))
	if err != nil {
		return
	}
	var in hookspool.HookInput
	if json.Unmarshal(data, &in) != nil {
		return
	}
	if in.SessionID == "" {
		in.SessionID = os.Getenv("CODEX_THREAD_ID")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	h := hookspool.Hooks{Dir: spoolDir(), DriverURL: driverURL(), FabricURL: os.Getenv("CREW_FABRIC_URL"), Client: &http.Client{Timeout: 3 * time.Second}, Intro: codexadapter.SpoolContext}
	if out := h.Run(ctx, args[0], in); len(out) > 0 {
		_, _ = os.Stdout.Write(out)
	}
}

func installSpool(args []string) int {
	home, _ := os.UserHomeDir()
	codexHome := os.Getenv("CODEX_HOME")
	if codexHome == "" {
		codexHome = filepath.Join(home, ".codex")
	}
	flags := flag.NewFlagSet("crew-codex install-spool", flag.ContinueOnError)
	file := flags.String("hooks", filepath.Join(codexHome, "hooks.json"), "Codex's hooks file")
	remove := flags.Bool("remove", false, "take crew-codex's hooks out instead")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	command, err := os.Executable()
	if err != nil {
		fmt.Fprintln(os.Stderr, "install-spool:", err)
		return 1
	}
	if err := codexadapter.InstallSpoolHooks(*file, command, *remove); err != nil {
		fmt.Fprintln(os.Stderr, "install-spool:", err)
		return 1
	}
	if *remove {
		fmt.Println("removed crew-codex's hooks from", *file)
	} else {
		fmt.Println("added crew-codex's hooks-mode hooks to", *file, "(running", command+"). Codex holds new hooks back until a person reviews them in Codex; new threads pick them up after that.")
	}
	return 0
}

func driverURL() string {
	if url := os.Getenv("CREW_CODEX_URL"); url != "" {
		return url
	}
	return defaultDriverURL
}

func serve(args []string) error {
	cfg, err := codexadapter.Parse(args)
	if err != nil {
		return err
	}
	listener, err := crewcli.Listen(cfg.ControlListen)
	if err != nil {
		return err
	}
	defer listener.Close()
	fabric, err := fabricclient.New(cfg.FabricURL)
	if err != nil {
		return err
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	driver, err := codexadapter.NewDriver(fabric, time.Now, cfg, log)
	if err != nil {
		return err
	}
	driver.Lookup = crewcli.Lookup
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	for {
		if err = driver.Start(ctx); err == nil {
			break
		}
		log.Warn("fabric not reachable; retrying", "error", err)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(5 * time.Second):
		}
	}
	server := &http.Server{Addr: cfg.ControlListen, Handler: codexadapter.Handler(driver), ReadHeaderTimeout: 5 * time.Second}
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdown)
	}()
	go func() {
		if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Error("hook API stopped", "error", err)
			stop()
		}
	}()
	log.Info("crew-codex running", "listen", cfg.ControlListen, "fabric", cfg.FabricURL, "daemon", cfg.DaemonSocket)
	return driver.Run(ctx, cfg.PollInterval, func(ctx context.Context) (codexadapter.Connection, error) {
		dialCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		return codexadapter.DialDaemon(dialCtx, cfg.DaemonSocket)
	})
}
