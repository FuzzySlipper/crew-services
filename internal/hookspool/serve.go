package hookspool

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"crew-services/internal/crewcli"
	"crew-services/internal/dshdriver"
	"crew-services/internal/fabricclient"
)

// ServeOptions names a hooks driver.
type ServeOptions struct {
	// Command is the driver command ("crew-zcode"), Runtime the runtime as
	// crew lists it ("zcode") and RuntimeName its display name ("ZCode").
	Command, Runtime, RuntimeName string
	AdapterID                     string
	// DriverURL is the driver's loopback API, StateDir its spool.
	DriverURL, StateDir string
	FabricURL           string
}

// Serve runs a hooks driver until it is stopped: the dshdriver's delivery
// machinery over the spool in StateDir, and its loopback API at DriverURL.
func Serve(o ServeOptions, args []string) error {
	cfg := dshdriver.Defaults()
	cfg.FabricURL = o.FabricURL
	cfg.AdapterID = o.AdapterID
	host, _ := os.Hostname()
	user := os.Getenv("USER")
	if user == "" {
		user = os.Getenv("USERNAME")
	}
	cfg.InstanceID = cfg.AdapterID + "-" + user + "@" + host
	cfg.ControlListen = strings.TrimPrefix(o.DriverURL, "http://")
	cfg.ReplyCommand, cfg.Runtime = o.Command, o.Runtime
	keep := 30 * 24 * time.Hour
	flags := flag.NewFlagSet(o.Command, flag.ContinueOnError)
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
	spool, err := New(o.StateDir, o.RuntimeName, keep, time.Now)
	if err != nil {
		return err
	}
	driver := dshdriver.NewDriver(fabric, spool, time.Now, cfg, log)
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
			spool.Prune()
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Hour):
			}
		}
	}()
	log.Info(o.Command+" running", "listen", cfg.ControlListen, "fabric", cfg.FabricURL, "state", o.StateDir)
	return driver.Run(ctx, cfg.PollInterval)
}
