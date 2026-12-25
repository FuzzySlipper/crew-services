// Command crew-claude delivers crew fabric messages into Claude Code sessions
// through each session's own inbox socket.
//
//	crew-claude serve [flags]   run the driver (alone, the command prints usage)
//	crew-claude hook EVENT      run as a Claude Code hook (session-start, busy, step, idle, fill-notify)
//	crew-claude send [--policy P] [--as SEAT] --to ADDRESS TEXT...
//	                            send a crew message from this Claude session
//	crew-claude who             list Claude and Codex sessions with crew addresses
//	crew-claude seat COMMAND    take, leave, relieve or read crew seats (seat alone lists the commands)
//	crew-claude board COMMAND   read and write crew-board threads (board alone lists the commands)
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"crew-services/internal/claudedriver"
	"crew-services/internal/crewcli"
	"crew-services/internal/fabricclient"
)

const defaultDriverURL = "http://127.0.0.1:8792"

const usage = `usage:
  crew-claude ` + crewcli.SendUsage + `
  crew-claude who [--all]       list running and recent sessions; --all lists every one
  crew-claude whoami [--person NAME]
  crew-claude seat COMMAND      take, leave, relieve or read crew seats
  crew-claude board COMMAND     read and write crew-board threads
  crew-claude hook EVENT        run as a Claude Code hook
  crew-claude serve [flags]     run the driver, which a user unit already does
`

func main() {
	if len(os.Args) > 1 && os.Args[1] == "hook" {
		// A hook must never break the session: always exit 0.
		hook(os.Args[2:])
		return
	}
	if len(os.Args) > 1 && (os.Args[1] == "send" || os.Args[1] == "who" || os.Args[1] == "whoami" || os.Args[1] == "seat" || os.Args[1] == "board") {
		os.Exit(crewcli.Main(context.Background(), os.Args[1:], os.Getenv("CLAUDE_CODE_SESSION_ID"), driverURL(), os.Stdin, os.Stdout, os.Stderr))
	}
	args, code, ok := crewcli.ServeArgs(os.Args[1:], usage, os.Stdout, os.Stderr)
	if !ok {
		os.Exit(code)
	}
	if err := serve(args); err != nil {
		fmt.Fprintln(os.Stderr, "crew-claude:", err)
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
	var in claudedriver.HookInput
	if json.Unmarshal(data, &in) != nil {
		return
	}
	out := claudedriver.RunHook(context.Background(), driverURL(), args[0], in, claudedriver.HookEnv{Socket: os.Getenv("CLAUDE_CODE_MESSAGING_SOCKET"), Token: os.Getenv("CLAUDE_CODE_MESSAGING_TOKEN")})
	if len(out) > 0 {
		_, _ = os.Stdout.Write(out)
	}
}

func driverURL() string {
	if url := os.Getenv("CREW_CLAUDE_URL"); url != "" {
		return url
	}
	return defaultDriverURL
}

func serve(args []string) error {
	home, _ := os.UserHomeDir()
	flags := flag.NewFlagSet("crew-claude", flag.ContinueOnError)
	listen := flags.String("listen", "127.0.0.1:8792", "loopback address for the hook API")
	fabricURL := flags.String("fabric", "http://127.0.0.1:8787", "crew-messaging base URL")
	statePath := flags.String("state", filepath.Join(home, ".local/state/crew-claude/sessions.json"), "driver state file (socket paths and tokens; mode 0600)")
	adapterID := flags.String("adapter-id", "claude-code", "stable fabric adapter ID")
	interval := flags.Duration("interval", 2*time.Second, "delivery pass interval")
	leaseDuration := flags.Duration("lease-duration", 5*time.Minute, "fabric adapter lease duration")
	// A stable instance ID lets a restarted driver take over its own lease
	// instead of waiting for the previous process's lease to expire.
	instanceID := flags.String("instance-id", "crew-claude-local", "stable fabric adapter instance ID")
	projectsDir := flags.String("projects", filepath.Join(home, ".claude/projects"), "Claude Code transcript root, for sessions that registered without a transcript path")
	acceptTimeout := flags.Duration("accept-timeout", 2*time.Minute, "how long a posted message may take to enter the conversation before it becomes outcome_unknown and the next one goes out")
	queuedTimeout := flags.Duration("queued-timeout", 6*time.Hour, "how long after posting to keep looking for a message that became outcome_unknown, to correct it to delivered")
	if err := flags.Parse(args); err != nil {
		return err
	}
	host, _, err := net.SplitHostPort(*listen)
	if err != nil {
		return fmt.Errorf("invalid -listen: %w", err)
	}
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		return errors.New("-listen must be a loopback address")
	}
	listener, err := crewcli.Listen(*listen)
	if err != nil {
		return err
	}
	defer listener.Close()
	fabric, err := fabricclient.New(*fabricURL)
	if err != nil {
		return err
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	driver, err := claudedriver.New(fabric, claudedriver.SocketInbox{}, time.Now, claudedriver.Config{AdapterID: *adapterID, InstanceID: *instanceID, StatePath: *statePath, LeaseDuration: *leaseDuration, ProjectsDir: *projectsDir, AcceptTimeout: *acceptTimeout, QueuedTimeout: *queuedTimeout}, log)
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
	server := &http.Server{Addr: *listen, Handler: claudedriver.Handler(driver), ReadHeaderTimeout: 5 * time.Second}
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
	log.Info("crew-claude running", "listen", *listen, "fabric", *fabricURL)
	return driver.Run(ctx, *interval)
}
