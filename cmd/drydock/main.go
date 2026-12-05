package main

import (
	"flag"
	"fmt"
	"net/http"
	"os"
	"path/filepath"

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
		adminUser := flags.String("admin-user", os.Getenv("DRYDOCK_ADMIN_USER"), "administrator username")
		if err := flags.Parse(args[1:]); err != nil {
			return 2
		}
		if flags.NArg() != 0 || *token == "" || (*adminUser != "" && !store.ValidName(*adminUser)) {
			fmt.Fprintln(os.Stderr, "serve requires a token, a valid optional admin user, and no positional arguments")
			return 2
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
		if err := http.ListenAndServe(*addr, server.New(db, *token, *adminUser)); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		return 0
	}
	fmt.Println("drydock: self-hosted GitHub REST and bare-git forge for Shipyard")
	fmt.Println("usage: drydock <serve|version>")
	return 0
}
func main() { os.Exit(run(os.Args[1:])) }
