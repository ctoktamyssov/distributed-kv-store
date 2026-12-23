package server

import (
	"bufio"
	"context"
	"fmt"
	"log"
	"net"
	"strings"

	"kvstore/store"
)

type Server struct {
	addr  string
	store *store.Store
}

func New(addr string, st *store.Store) *Server {
	return &Server{addr: addr, store: st}
}

// ListenAndServe accepts connections until ctx is cancelled, then returns
// nil. It returns an error only if it cannot start listening.
func (s *Server) ListenAndServe(ctx context.Context) error {
	ln, err := net.Listen("tcp", s.addr)
	if err != nil {
		return err
	}
	log.Printf("listening on %s", s.addr)

	// Accept blocks until a client connects, so it can't watch ctx itself.
	// This goroutine closes the listener when ctx is cancelled, which makes
	// the blocked Accept return with an error and ends the loop below.
	go func() {
		<-ctx.Done()
		ln.Close()
	}()

	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil // we closed the listener on purpose: shutting down
			}
			log.Printf("accept error: %v", err)
			continue
		}
		// TODO: what happens if you call handleConn without `go`?
		// Try it with two netcat clients before adding `go`.
		go s.handleConn(conn)
	}
}

// handleConn reads one command per line and writes one reply per line.
func (s *Server) handleConn(conn net.Conn) {
	defer conn.Close()
	log.Printf("client connected: %s", conn.RemoteAddr())

	scanner := bufio.NewScanner(conn)
	for scanner.Scan() {
		line := scanner.Text()
		reply := s.execute(line)
		fmt.Fprintln(conn, reply)
	}
	log.Printf("client disconnected: %s", conn.RemoteAddr())
}

// execute parses one line and returns the reply string.
func (s *Server) execute(line string) string {
	parts := strings.Fields(line)
	if len(parts) == 0 {
		return "ERR empty command"
	}

	cmd := strings.ToUpper(parts[0])
	switch cmd {
	case "SET":
		if len(parts) != 3 {
			return "ERR wrong number of args"
		}

		key, value := parts[1], parts[2]
		if err := s.store.Set(key, value); err != nil {
			return writeFailed("SET", err)
		}
		return "OK"
	case "GET":
		if len(parts) != 2 {
			return "ERR wrong number of args"
		}

		key := parts[1]
		value, ok := s.store.Get(key)

		if !ok {
			return "NOT_FOUND"
		}
		return value
	case "DEL":
		if len(parts) != 2 {
			return "ERR wrong number of args"
		}

		key := parts[1]
		if err := s.store.Delete(key); err != nil {
			return writeFailed("DEL", err)
		}
		return "OK"
	default:
		return "ERR unknown command"
	}
}

// writeFailed logs the full error for the operator and gives the client a
// short reply. OK must only ever mean "this write is in the log".
func writeFailed(cmd string, err error) string {
	log.Printf("%s failed: %v", cmd, err)
	return "ERR write failed"
}
