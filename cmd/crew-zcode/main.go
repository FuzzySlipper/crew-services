// Command crew-zcode makes ZCode sessions crew participants (docs/zcode.md):
// each session gets a crew address, and crew mail reaches it through ZCode's
// own hooks. It runs where ZCode runs, and reaches the fabric and crew-board
// directly or through an SSH tunnel's local ends.
//
//	crew-zcode serve [flags]     run the driver
//	crew-zcode hook EVENT        run as a ZCode hook (session-start, prompt, post-tool, stop)
//	crew-zcode install [--remove] [--config FILE]
//	                             add (or remove) the hooks in ZCode's user config
//	crew-zcode send|who|whoami|seat|board ...
//	                             the crew commands, as this ZCode session
//	crew-zcode address           print this session's crew address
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

	"crew-services/internal/crewcli"
	"crew-services/internal/dshdriver"
	"crew-services/internal/fabricclient"
	"crew-services/internal/zcodedriver"
)

const (
	defaultDriverURL = "http://127.0.0.1:8799"
	defaultFabricURL = "http://127.0.0.1:8787"
	defaultBoardURL  = "http://127.0.0.1:8794"
)

const usage = `usage:
  crew-zcode send [--policy P] [--as SEAT] --to ADDRESS TEXT...
  crew-zcode who [--all]       list running and recent sessions; --all lists every one
  crew-zcode whoami [--person NAME]
  crew-zcode seat COMMAND      take, leave, relieve or read crew seats
  crew-zcode board COMMAND     read and write crew-board threads
  crew-zcode address           print this session's crew address
  crew-zcode install [--remove] [--config FILE]
                               add (or remove) crew-zcode's hooks in ZCode's user config
  crew-zcode hook EVENT        run as a ZCode hook
  crew-zcode serve [flags]     run the driver, which a service already does
`

func main() {
	loadEnvDefaults()
	setDefault("CREW_FABRIC_URL", defaultFabricURL)
	setDefault("CREW_BOARD_URL", defaultBoardURL)
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "hook":
			// A hook must never break the session: always exit 0.
			hook(os.Args[2:])
			return
		case "send", "who", "whoami", "seat", "board":
			os.Exit(crewcli.Main(context.Background(), os.Args[1:], session(), driverURL(), os.Stdin, os.Stdout, os.Stderr))
		case "address":
			os.Exit(address())
		case "install":
			os.Exit(install(os.Args[2:]))
		}
	}
	args, code, ok := crewcli.ServeArgs(os.Args[1:], usage, os.Stdout, os.Stderr)
	if !ok {
		os.Exit(code)
	}
	if err := serve(args); err != nil {
		fmt.Fprintln(os.Stderr, "crew-zcode:", err)
		os.Exit(1)
	}
}

// loadEnvDefaults reads ~/.config/crew/env, KEY=VALUE lines, for variables
// not already set: ZCode's hooks and shells inherit only ZCode's environment.
func loadEnvDefaults() {
	home, err := os.UserHomeDir()
	if err != nil {
		return
	}
	data, err := os.ReadFile(filepath.Join(home, ".config", "crew", "env"))
	if err != nil {
		return
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if name, value, ok := strings.Cut(line, "="); ok {
			setDefault(strings.TrimSpace(name), strings.Trim(strings.TrimSpace(value), `"'`))
		}
	}
}

func setDefault(name, value string) {
	if os.Getenv(name) == "" {
		_ = os.Setenv(name, value)
	}
}

func driverURL() string {
	if url := os.Getenv("CREW_ZCODE_URL"); url != "" {
		return url
	}
	return defaultDriverURL
}

// session is the ZCode session this command runs in, or "" outside one.
// ZCode gives every shell and hook ZCODE_SESSION_ID; it also sets Claude
// Code's variables, which are only trusted next to ZCode's own.
func session() string {
	if id := os.Getenv("ZCODE_SESSION_ID"); id != "" {
		return id
	}
	if os.Getenv("ZCODE_PROJECT_DIR") != "" {
		return os.Getenv("CLAUDE_SESSION_ID")
	}
	return ""
}

func stateDir() string {
	if dir := os.Getenv("CREW_ZCODE_STATE"); dir != "" {
		return dir
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".crew-zcode")
}

func adapterID() string {
	if id := strings.TrimSpace(os.Getenv("CREW_ZCODE_ADAPTER")); id != "" {
		return id
	}
	return "crew-zcode"
}

func hook(args []string) {
	if len(args) < 1 {
		return
	}
	data, err := io.ReadAll(io.LimitReader(os.Stdin, 4<<20))
	if err != nil {
		return
	}
	var in zcodedriver.HookInput
	if json.Unmarshal(data, &in) != nil {
		return
	}
	if in.SessionID == "" {
		in.SessionID = session()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	h := zcodedriver.Hooks{Dir: stateDir(), DriverURL: driverURL(), FabricURL: os.Getenv("CREW_FABRIC_URL"), Client: &http.Client{Timeout: 3 * time.Second}}
	if out := h.Run(ctx, args[0], in); len(out) > 0 {
		_, _ = os.Stdout.Write(out)
	}
}

func address() int {
	id := session()
	if id == "" {
		fmt.Fprintln(os.Stderr, "not running inside a ZCode session (ZCODE_SESSION_ID is not set)")
		return 1
	}
	for _, s := range func() []crewcli.SessionInfo {
		s, _ := crewcli.Who(context.Background(), map[string]string{"zcode": driverURL()})
		return s
	}() {
		if s.NativeID == id {
			fmt.Println(s.Address)
			return 0
		}
	}
	fmt.Fprintln(os.Stderr, "no crew address for session", id)
	return 1
}

func install(args []string) int {
	home, _ := os.UserHomeDir()
	flags := flag.NewFlagSet("crew-zcode install", flag.ContinueOnError)
	config := flags.String("config", filepath.Join(home, ".zcode", "cli", "config.json"), "ZCode's user config")
	remove := flags.Bool("remove", false, "take crew-zcode's hooks out instead")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	command, err := os.Executable()
	if err != nil {
		fmt.Fprintln(os.Stderr, "install:", err)
		return 1
	}
	if err := zcodedriver.InstallHooks(*config, command, *remove); err != nil {
		fmt.Fprintln(os.Stderr, "install:", err)
		return 1
	}
	if *remove {
		fmt.Println("removed crew-zcode's hooks from", *config)
	} else {
		fmt.Println("added crew-zcode's hooks to", *config, "(running", command+"); new ZCode sessions pick them up")
	}
	return 0
}

func serve(args []string) error {
	cfg := dshdriver.Defaults()
	cfg.FabricURL = os.Getenv("CREW_FABRIC_URL")
	cfg.AdapterID = adapterID()
	host, _ := os.Hostname()
	user := os.Getenv("USER")
	if user == "" {
		user = os.Getenv("USERNAME")
	}
	cfg.InstanceID = cfg.AdapterID + "-" + user + "@" + host
	cfg.ControlListen = strings.TrimPrefix(driverURL(), "http://")
	cfg.ReplyCommand, cfg.Runtime = "crew-zcode", "zcode"
	keep := 30 * 24 * time.Hour
	flags := flag.NewFlagSet("crew-zcode", flag.ContinueOnError)
	flags.StringVar(&cfg.FabricURL, "fabric-url", cfg.FabricURL, "crew-messaging base URL")
	flags.DurationVar(&cfg.PollInterval, "poll-interval", cfg.PollInterval, "delivery pass interval")
	flags.DurationVar(&keep, "keep", keep, "how long a session that ran no hook keeps its address listed")
	if err := flags.Parse(args); err != nil {
		return err
	}
	cfg.Recent = keep
	if err := cfg.Validate(); err != nil {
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
	zcode, err := zcodedriver.New(stateDir(), keep, time.Now)
	if err != nil {
		return err
	}
	driver := dshdriver.NewDriver(fabric, zcode, time.Now, cfg, log)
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
	mux := http.NewServeMux()
	// A session's posts carry its model.
	mux.HandleFunc("GET /v1/sessions/{sessionID}/model", crewcli.ServeAbout(func(r *http.Request, id string) crewcli.About {
		return crewcli.About{Model: driver.Model(r.Context(), id)}
	}))
	mux.Handle("/", dshdriver.Handler(driver))
	server := &http.Server{Addr: cfg.ControlListen, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdown)
	}()
	go func() {
		if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Error("control API stopped", "error", err)
			stop()
		}
	}()
	go func() {
		for {
			zcode.Prune()
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Hour):
			}
		}
	}()
	log.Info("crew-zcode running", "listen", cfg.ControlListen, "fabric", cfg.FabricURL, "state", stateDir())
	return driver.Run(ctx, cfg.PollInterval)
}
