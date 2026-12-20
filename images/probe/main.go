// Command probe is the staging probe (arena plan P1.1 D7, T12): a tiny HTTP and UDP echo server that reports when
// its process started. FluxArena's staging cycles run it on Flux slots until the agent exists: an extension must
// leave the start time unchanged (no redeploy), and a move to a new image must change it once.
//
// GET on any path answers {"startedAt": "<RFC 3339 time, nanoseconds>"}; any other method answers 405. Every UDP
// datagram is sent back unchanged to its sender. The ports come from PROBE_HTTP_PORT and PROBE_UDP_PORT.
//
// It also measures what the node gives its container (arena plan P2.8 T02, Q1; report.go): printed as one JSON line
// when it starts, and served at GET /report. PROBE_VOLUME is the volume's path (default /data).
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

// Default ports, used when the environment names none.
const (
	defaultHTTPPort = "8080"
	defaultUDPPort  = "8081"
	defaultVolume   = "/data" // Architecture › How a slot runs: the default data path
)

// maxDatagram is the largest UDP payload over IPv4.
const maxDatagram = 65507

func main() {
	if len(os.Args) > 1 && os.Args[1] == exitArg {
		os.Exit(0)
	}
	started := time.Now().UTC()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	rep, err := json.Marshal(measure("/", envOr("PROBE_VOLUME", defaultVolume)))
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("probe report: %s", rep)
	if err := run(ctx, started, rep, envOr("PROBE_HTTP_PORT", defaultHTTPPort), envOr("PROBE_UDP_PORT", defaultUDPPort)); err != nil {
		log.Fatal(err)
	}
}

func envOr(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

func run(ctx context.Context, started time.Time, report []byte, httpPort, udpPort string) error {
	ln, err := net.Listen("tcp", ":"+httpPort)
	if err != nil {
		return err
	}
	pc, err := net.ListenPacket("udp", ":"+udpPort)
	if err != nil {
		_ = ln.Close()
		return err
	}
	log.Printf("probe started at %s: HTTP on %s, UDP echo on %s", started.Format(time.RFC3339Nano), ln.Addr(), pc.LocalAddr())
	srv := &http.Server{Handler: handler(started, report), ReadHeaderTimeout: 10 * time.Second}
	errs := make(chan error, 2)
	go func() { errs <- srv.Serve(ln) }()
	go func() { errs <- echo(pc) }()
	select {
	case <-ctx.Done():
	case err = <-errs:
	}
	_ = pc.Close()
	shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdown)
	if errors.Is(err, http.ErrServerClosed) || errors.Is(err, net.ErrClosed) {
		return nil
	}
	return err
}

// handler answers GET /report with the report, and every other GET with the start time.
func handler(started time.Time, report []byte) http.Handler {
	body, _ := json.Marshal(struct {
		StartedAt string `json:"startedAt"`
	}{started.Format(time.RFC3339Nano)})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		if r.URL.Path == "/report" {
			_, _ = fmt.Fprintf(w, "%s\n", report)
			return
		}
		_, _ = fmt.Fprintf(w, "%s\n", body)
	})
}

// echo sends every datagram back to its sender until pc is closed.
func echo(pc net.PacketConn) error {
	buf := make([]byte, maxDatagram)
	for {
		n, addr, err := pc.ReadFrom(buf)
		if err != nil {
			return err
		}
		if _, err := pc.WriteTo(buf[:n], addr); err != nil {
			log.Printf("udp echo to %s: %v", addr, err)
		}
	}
}
