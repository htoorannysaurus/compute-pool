package main

import (
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"compute-pool/internal/compute"
)

func main() {
	defSock, defDB := compute.DefaultPaths()
	sockPath := flag.String("sock", defSock, "Unix socket path")
	dbPath := flag.String("db", defDB, "SQLite WAL database path")
	noHealth := flag.Bool("no-health", false, "Disable background health probes")
	flag.Parse()

	store, err := compute.OpenStore(*dbPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "computed: open db %s: %v\n", *dbPath, err)
		os.Exit(1)
	}
	defer store.Close()

	specs, err := compute.LoadNodeSpecs()
	if err != nil {
		fmt.Fprintf(os.Stderr, "computed: %v\n", err)
		os.Exit(1)
	}
	d, err := compute.NewDaemonWith(store, *sockPath, specs)
	if err != nil {
		fmt.Fprintf(os.Stderr, "computed: init daemon: %v\n", err)
		os.Exit(1)
	}
	if err := d.Start(); err != nil {
		fmt.Fprintf(os.Stderr, "computed: listen %s: %v\n", *sockPath, err)
		os.Exit(1)
	}
	if !*noHealth {
		d.StartHealthLoop()
	}

	fmt.Fprintf(os.Stderr, "computed %s listening on %s (db %s)\n", compute.Version, *sockPath, *dbPath)

	sig := make(chan os.Signal, 2)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	<-sig
	fmt.Fprintf(os.Stderr, "computed: shutting down\n")
	d.Stop()
}
