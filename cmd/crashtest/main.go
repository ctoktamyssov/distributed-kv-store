// Command crashtest checks that the server never loses an acknowledged write.
//
// It builds the server, then repeatedly: starts it, checks that every write
// acknowledged in earlier runs is still there, sends writes as fast as it
// can, and kills the process hard at a random moment.
//
//	go run ./cmd/crashtest
//	go run ./cmd/crashtest -runs 50 -fsync batch
package main

import (
	"bufio"
	"bytes"
	"flag"
	"fmt"
	"log"
	"math/rand/v2"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const notFound = "NOT_FOUND"

// op is a write that was sent but never answered: the server was killed
// before it replied. It may or may not have been logged.
type op struct {
	key  string
	want string // the value after this write, or notFound for a DEL
}

func main() {
	runs := flag.Int("runs", 20, "number of start/write/kill cycles")
	fsync := flag.String("fsync", "always", "fsync policy to pass to the server")
	port := flag.Int("port", 7379, "port for the server under test")
	nkeys := flag.Int("keys", 100, "number of distinct keys to write")
	flag.Parse()

	work, err := os.MkdirTemp("", "crashtest-")
	if err != nil {
		log.Fatal(err)
	}

	bin := filepath.Join(work, "kvserver")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	build := exec.Command("go", "build", "-o", bin, "kvstore")
	build.Stdout, build.Stderr = os.Stderr, os.Stderr
	if err := build.Run(); err != nil {
		log.Fatalf("build server: %v", err)
	}

	addr := fmt.Sprintf("localhost:%d", *port)
	dataDir := filepath.Join(work, "data") // shared by every run, like a real restart

	// want is what GET must return for every key we've touched: the last
	// acknowledged value, or notFound if the last acknowledged write was a DEL.
	want := map[string]string{}
	var pending *op
	totalAcked, tornTails := 0, 0

	for run := 1; run <= *runs; run++ {
		srv, out := start(bin, *port, dataDir, *fsync)

		c, err := dial(addr)
		if err != nil {
			fail(srv, out, work, "run %d: connect: %v", run, err)
		}
		if err := verify(c, want, pending); err != nil {
			fail(srv, out, work, "run %d: %v", run, err)
		}
		verified := len(want)

		// Kill the server at a random moment while the writes are flowing.
		delay := 20*time.Millisecond + rand.N(300*time.Millisecond)
		timer := time.AfterFunc(delay, func() { srv.Process.Kill() })

		acked, p := writeUntilDead(c, want, *nkeys, run)
		pending = p

		timer.Stop()
		srv.Process.Kill() // in case the writer stopped for another reason
		srv.Wait()         // wait until it's really gone and the log file is released
		c.conn.Close()

		// The startup message about a torn tail refers to the previous kill.
		if strings.Contains(out.String(), "dropped") {
			tornTails++
		}
		totalAcked += acked
		fmt.Printf("run %2d: verified %3d keys, then %5d writes acked before kill at %v\n",
			run, verified, acked, delay.Round(time.Millisecond))
	}

	// One last start, to check what the final kill left behind.
	srv, out := start(bin, *port, dataDir, *fsync)
	c, err := dial(addr)
	if err != nil {
		fail(srv, out, work, "final check: connect: %v", err)
	}
	if err := verify(c, want, pending); err != nil {
		fail(srv, out, work, "final check: %v", err)
	}
	srv.Process.Kill()
	srv.Wait()
	c.conn.Close()
	if strings.Contains(out.String(), "dropped") {
		tornTails++
	}

	fmt.Printf("\nPASS: %d runs, %d acknowledged writes, %d keys verified, %d torn tails recovered (fsync=%s)\n",
		*runs, totalAcked, len(want), tornTails, *fsync)
	os.RemoveAll(work) // only on success; on failure the files are kept for inspection
}

// start launches the server as a child process. Its log output is collected
// in the returned buffer, which is safe to read once the process has exited.
func start(bin string, port int, dataDir, fsync string) (*exec.Cmd, *bytes.Buffer) {
	out := &bytes.Buffer{}
	cmd := exec.Command(bin, "-port", strconv.Itoa(port), "-data", dataDir, "-fsync", fsync)
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Start(); err != nil {
		log.Fatalf("start server: %v", err)
	}
	return cmd, out
}

// verify checks every key against want. If the previous run was killed with
// a write in flight, either outcome is fine for that one key, and whichever
// one happened becomes the new truth.
func verify(c *client, want map[string]string, pending *op) error {
	if pending != nil {
		got, err := c.do("GET " + pending.key)
		if err != nil {
			return err
		}
		before, ok := want[pending.key]
		if !ok {
			before = notFound
		}
		switch got {
		case before: // the in-flight write never made it into the log
		case pending.want: // it did
			want[pending.key] = pending.want
		default:
			return fmt.Errorf("GET %s = %q, want %q or %q", pending.key, got, before, pending.want)
		}
	}

	for key, v := range want {
		got, err := c.do("GET " + key)
		if err != nil {
			return err
		}
		if got != v {
			return fmt.Errorf("LOST ACKNOWLEDGED WRITE: GET %s = %q, want %q", key, got, v)
		}
	}
	return nil
}

// writeUntilDead sends random SETs and DELs until the connection breaks
// (because the server was killed). Every write that got OK is recorded in
// want. It returns how many were acknowledged, and the write that was in
// flight when the connection broke.
func writeUntilDead(c *client, want map[string]string, nkeys, run int) (int, *op) {
	for i := 0; ; i++ {
		key := fmt.Sprintf("k%d", rand.IntN(nkeys))
		o := op{key: key, want: fmt.Sprintf("r%d-%d", run, i)}
		cmd := "SET " + key + " " + o.want
		if rand.IntN(10) == 0 {
			o.want = notFound
			cmd = "DEL " + key
		}

		reply, err := c.do(cmd)
		if err != nil {
			return i, &o
		}
		if reply != "OK" {
			log.Fatalf("%s: unexpected reply %q", cmd, reply)
		}
		want[key] = o.want
	}
}

// fail stops the server, prints its log, and exits. The work directory is
// kept so the WAL can be inspected.
func fail(srv *exec.Cmd, out *bytes.Buffer, work, format string, args ...any) {
	srv.Process.Kill()
	srv.Wait()
	fmt.Printf("\nFAIL: "+format+"\n", args...)
	fmt.Printf("\n--- server output ---\n%s", out.String())
	fmt.Printf("--- files kept in %s ---\n", work)
	os.Exit(1)
}

// client is the other end of the server's protocol: one command per line,
// one reply per line.
type client struct {
	conn net.Conn
	r    *bufio.Reader
}

// dial connects to addr, retrying while the server starts up (replay
// happens before it starts listening, so this can take a moment).
func dial(addr string) (*client, error) {
	deadline := time.Now().Add(10 * time.Second)
	for {
		conn, err := net.Dial("tcp", addr)
		if err == nil {
			return &client{conn: conn, r: bufio.NewReader(conn)}, nil
		}
		if time.Now().After(deadline) {
			return nil, err
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// do sends one command and returns the reply line.
func (c *client) do(cmd string) (string, error) {
	c.conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := fmt.Fprintf(c.conn, "%s\n", cmd); err != nil {
		return "", err
	}
	line, err := c.r.ReadString('\n')
	if err != nil {
		return "", err
	}
	return strings.TrimRight(line, "\r\n"), nil
}
