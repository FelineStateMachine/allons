package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"
)

// `allons dev`'s side of the port handshake (DESIGN.md §17, §17.2).
//
// The framework binds the port and records the address (local/devserve); this
// command reserves it, passes it, waits for it to answer, and only then claims a
// URL. These tests hold the last two: a real listener on the reserved port
// produces §17.2's line, and no listener produces no line — because a ready line
// naming a port nobody bound is exactly the defect this milestone closed.

// listenOn stands in for the application's dev listener.
func listenOn(t *testing.T) (port int, close func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("binding a stand-in listener: %v", err)
	}
	return ln.Addr().(*net.TCPAddr).Port, func() { ln.Close() }
}

func TestReadyLineNamesTheBoundPort(t *testing.T) {
	port, stop := listenOn(t)
	defer stop()

	var out, errOut bytes.Buffer
	s := &devSession{
		u:          &ui{out: &out, err: &errOut},
		tgt:        &target{Replica: "alice"},
		replicas:   1,
		port:       port,
		generation: 1,
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if !waitForPort(ctx, port) {
		t.Fatal("waitForPort did not see a listener that is accepting connections")
	}
	s.announceReady(1)

	// §17.2 verbatim, with this session's numbers:
	//   ready · http://localhost:34117 · 3 replicas (alice bob carol) · inspector /_allons/dev
	want := fmt.Sprintf("ready · http://localhost:%d · 1 replica (alice) · inspector /_allons/dev\n", port)
	if out.String() != want {
		t.Errorf("ready line =\n%q\nwant\n%q", out.String(), want)
	}
}

// The JSON form carries the same address as separate fields, because an editor
// opening the application wants the URL and not a sentence to parse (§17.2).
func TestReadyEventCarriesTheURL(t *testing.T) {
	port, stop := listenOn(t)
	defer stop()

	var out, errOut bytes.Buffer
	s := &devSession{
		u:          &ui{out: &out, err: &errOut, asJSON: true},
		tgt:        &target{Replica: "alice"},
		replicas:   1,
		port:       port,
		generation: 1,
	}
	s.announceReady(1)

	var ev struct {
		Event     string   `json:"event"`
		URL       string   `json:"url"`
		Inspector string   `json:"inspector"`
		Replicas  int      `json:"replicas"`
		Names     []string `json:"replica_names"`
	}
	if err := json.Unmarshal(out.Bytes(), &ev); err != nil {
		t.Fatalf("--json emitted something unparseable: %v\n%s", err, out.String())
	}
	if ev.Event != "ready" || ev.Replicas != 1 || ev.Inspector != inspectorRoute {
		t.Errorf("ready event = %+v", ev)
	}
	if want := fmt.Sprintf("http://localhost:%d", port); ev.URL != want {
		t.Errorf("url = %q, want %q", ev.URL, want)
	}
	if len(ev.Names) != 1 || ev.Names[0] != "alice" {
		t.Errorf("replica_names = %v, want [alice]", ev.Names)
	}
}

// Nothing listening means no claim. A URL printed for a port that refuses a
// connection sends a developer to a browser error page and then to the wrong
// bug: they debug their application when the framework never bound the port.
func TestNoReadyLineWhileNothingIsListening(t *testing.T) {
	port, stop := listenOn(t)
	stop() // free it again: this port now refuses connections

	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	if waitForPort(ctx, port) {
		t.Fatalf("waitForPort claimed port %d answers, and nothing is on it", port)
	}

	// A reservation that failed outright is the other half: `dev` says where the
	// address will be instead of printing one it cannot predict.
	var out, errOut bytes.Buffer
	u := &ui{out: &out, err: &errOut}
	u.advise(advice{Cause: "could not reserve a localhost port", Action: "recorded in " + endpointFile})
	if !strings.Contains(errOut.String(), endpointFile) {
		t.Errorf("the advice does not name the rendezvous file:\n%s", errOut.String())
	}
}

// A probe that arrives after a reload belongs to a process this session already
// replaced, and printing it would advertise a dead generation.
func TestStaleReadyProbeIsDiscarded(t *testing.T) {
	var out, errOut bytes.Buffer
	s := &devSession{
		u:          &ui{out: &out, err: &errOut},
		tgt:        &target{Replica: "alice"},
		replicas:   1,
		port:       34117,
		generation: 2,
	}
	s.announceReady(1)
	if out.Len() != 0 {
		t.Errorf("a stale probe printed: %q", out.String())
	}
}
