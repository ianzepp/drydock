package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/ianzepp/drydock/internal/dispatcher"
	"github.com/ianzepp/drydock/internal/gitstore"
	"github.com/ianzepp/drydock/internal/server"
	"github.com/ianzepp/drydock/internal/store"
)

const version = "0.1.0-dev"

func envOr(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

func envInt(key string, fallback int) int {
	value, err := strconv.Atoi(os.Getenv(key))
	if os.Getenv(key) == "" {
		return fallback
	}
	if err != nil || value < 1 {
		return 0
	}
	return value
}
func run(args []string) int {
	if len(args) > 0 && (args[0] == "--version" || args[0] == "-v" || args[0] == "version") {
		fmt.Printf("drydock %s\n", version)
		return 0
	}
	if len(args) > 0 && args[0] == "serve" {
		flags := flag.NewFlagSet("serve", flag.ContinueOnError)
		addr := flags.String("addr", envOr("DRYDOCK_ADDR", "127.0.0.1:8080"), "listen address")
		dir := flags.String("data-dir", envOr("DRYDOCK_DATA_DIR", "./data"), "data directory")
		token := flags.String("token", os.Getenv("DRYDOCK_TOKEN"), "API token")
		uiNoAuth := flags.Bool("ui-no-auth", false, "allow unauthenticated read-only UI access on 127.0.0.1 only; sign in with the token to make changes")
		adminUser := flags.String("admin-user", os.Getenv("DRYDOCK_ADMIN_USER"), "administrator username")
		shipyardDir := flags.String("shipyard-dir", os.Getenv("DRYDOCK_SHIPYARD_DIR"), "Shipyard checkout for native workflow scripts")
		workers := flags.Int("workers", envInt("DRYDOCK_WORKERS", 4), "native workflow worker slots")
		publicURL := flags.String("public-url", os.Getenv("DRYDOCK_PUBLIC_URL"), "public base URL recorded on workflow runs")
		if err := flags.Parse(args[1:]); err != nil {
			return 2
		}
		if flags.NArg() != 0 || *token == "" || (*adminUser != "" && !store.ValidName(*adminUser)) || *workers < 1 {
			fmt.Fprintln(os.Stderr, "serve requires a token, a valid optional admin user, a positive worker count, and no positional arguments")
			return 2
		}
		if *uiNoAuth {
			host, _, err := net.SplitHostPort(*addr)
			if err != nil || host != "127.0.0.1" {
				fmt.Fprintln(os.Stderr, "--ui-no-auth requires a 127.0.0.1 listen address")
				return 2
			}
		}
		if err := os.MkdirAll(*dir, 0700); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		db, err := store.Open(filepath.Join(*dir, "drydock.db"))
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		defer db.Close()
		if err := gitstore.New(db.DataDir).ProvisionExisting(context.Background(), db); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		listener, err := net.Listen("tcp", *addr)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		defer listener.Close()
		handler := server.New(db, *token, *adminUser)
		var d *dispatcher.Dispatcher
		if *shipyardDir != "" {
			baseURL := *publicURL
			if baseURL == "" {
				baseURL = "http://" + listener.Addr().String()
			}
			d = dispatcher.NewPaused(dispatcher.Config{
				Store: db, Git: gitstore.New(db.DataDir), DataDir: db.DataDir,
				ShipyardDir: *shipyardDir, APIURL: baseURL, APIToken: *token,
				Workers: *workers, Timeout: 30 * time.Minute,
			})
			defer d.Close()
			handler = server.NewWithDispatcher(db, *token, d, *adminUser)
		}
		handler.SetUINoAuth(*uiNoAuth)
		httpServer := &http.Server{Addr: *addr, Handler: handler}
		signals, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		finished := make(chan error, 1)
		go func() { finished <- httpServer.Serve(listener) }()
		if d != nil {
			d.Start()
		}
		select {
		case err := <-finished:
			if !errors.Is(err, http.ErrServerClosed) {
				fmt.Fprintln(os.Stderr, err)
				return 1
			}
		case <-signals.Done():
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := httpServer.Shutdown(ctx); err != nil {
				_ = httpServer.Close()
				fmt.Fprintln(os.Stderr, err)
				return 1
			}
			if err := <-finished; !errors.Is(err, http.ErrServerClosed) {
				fmt.Fprintln(os.Stderr, err)
				return 1
			}
		}
		return 0
	}
	fmt.Println("drydock: self-hosted GitHub REST and bare-git forge for Shipyard")
	fmt.Println("usage: drydock <serve|version>")
	return 0
}
func main() { os.Exit(run(os.Args[1:])) }
