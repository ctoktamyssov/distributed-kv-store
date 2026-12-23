package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"kvstore/server"
	"kvstore/store"
	"kvstore/wal"
)

func main() {
	port := flag.Int("port", 6379, "port to listen on")
	dataDir := flag.String("data", "data", "directory to keep the write-ahead log in")
	fsync := flag.String("fsync", "always", "when to fsync the log: always, batch, or never")
	flag.Parse()

	// Check the flags before touching the disk, so a typo fails fast.
	policy, err := wal.ParseSyncPolicy(*fsync)
	if err != nil {
		log.Fatal(err)
	}

	if err := os.MkdirAll(*dataDir, 0o755); err != nil {
		log.Fatal(err)
	}
	path := filepath.Join(*dataDir, "wal.log")

	// Open replays the log, so when it returns, every acknowledged write
	// from previous runs is back in memory.
	st, err := store.Open(path, policy)
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("opened %s (fsync=%s)", path, *fsync)

	// ctx is cancelled when the process gets Ctrl+C (os.Interrupt) or a
	// polite kill (SIGTERM). kill -9 can't be caught; that's what the WAL's
	// crash recovery is for.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	srv := server.New(fmt.Sprintf("localhost:%d", *port), st)
	serveErr := srv.ListenAndServe(ctx) // blocks until ctx is cancelled

	log.Print("shutting down")
	if err := st.Close(); err != nil { // final fsync, then close the log file
		log.Printf("close store: %v", err)
	}
	if serveErr != nil {
		log.Fatal(serveErr)
	}
}
