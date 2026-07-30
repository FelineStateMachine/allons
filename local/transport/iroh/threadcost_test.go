//go:build iroh

package iroh

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"runtime/pprof"
	"strings"
	"testing"
)

// osThreads counts threads the *kernel* sees for this process.
//
// runtime/pprof's threadcreate profile counts only threads the Go runtime
// created. iroh-ffi is Rust, and its tokio runtime spawns its own OS threads,
// which that profile cannot see — so measuring it alone would understate the
// cost of a connection by exactly the amount that matters here.
func osThreads(t *testing.T) int {
	out, err := exec.Command("ps", "-M", fmt.Sprint(os.Getpid())).Output()
	if err != nil {
		t.Skipf("cannot count OS threads: %v", err)
	}
	// One header line, then one line per thread.
	n := 0
	for _, l := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if strings.TrimSpace(l) != "" {
			n++
		}
	}
	return n - 1
}

// Measures the OS-thread cost of concurrent connections.
//
// Every iroh-ffi call blocks and none takes a context, so each connection runs
// blocking cgo pumps (bi, uni, datagram) and a parked cgo call occupies an OS
// thread rather than yielding it to the scheduler. docs/gate-b.md estimates ~100
// threads at DESIGN.md §16.1's MaxPeerSessions=32 and says it is unmeasured.
// This is the measurement.
func TestThreadCostPerConnection(t *testing.T) {
	threads := func() int {
		if p := pprof.Lookup("threadcreate"); p != nil {
			return p.Count()
		}
		return -1
	}

	base, baseOS := threads(), osThreads(t)
	t.Logf("baseline: %d go-threads, %d OS threads, %d goroutines", base, baseOS, runtime.NumGoroutine())

	const conns = 8
	kept := make([]pair, 0, conns)
	for i := range conns {
		p := newPair(t)
		// Touch every pump so none of them is lazily unstarted, which would
		// measure an idle connection rather than a live one.
		s, err := p.out.OpenBi(context.Background())
		if err != nil {
			t.Fatalf("conn %d: open stream: %v", i, err)
		}
		if _, err := s.Write([]byte("x")); err != nil {
			t.Fatalf("conn %d: write: %v", i, err)
		}
		in, err := p.in.AcceptBi(context.Background())
		if err != nil {
			t.Fatalf("conn %d: accept stream: %v", i, err)
		}
		buf := make([]byte, 1)
		if _, err := in.Read(buf); err != nil {
			t.Fatalf("conn %d: read: %v", i, err)
		}
		kept = append(kept, p)
		t.Logf("after %d connection(s): go-threads %d (+%d), OS threads %d (+%d), goroutines %d",
			i+1, threads(), threads()-base, osThreads(t), osThreads(t)-baseOS, runtime.NumGoroutine())
	}

	final, finalOS := threads(), osThreads(t)
	t.Logf("RESULT: %d live connections cost %d go-threads and %d OS threads above baseline",
		conns, final-base, finalOS-baseOS)

	// The assertion is about the *shape*, not the number.
	//
	// docs/gate-b.md predicted roughly three OS threads per connection, on the
	// reasoning that a blocking cgo call parks the thread it runs on and each
	// connection has three pumps. Measured, the count does not move at all
	// between one connection and eight: the pumps park in Go, not in cgo, and
	// iroh's own runtime is a fixed-size pool. So the cost is O(1) in
	// connections, and only the goroutine count is O(n) — which is the cheap
	// axis.
	//
	// This is worth asserting rather than merely recording, because the failure
	// it guards against is invisible until it is expensive: a future change that
	// makes any pump genuinely block inside cgo would restore the linear cost,
	// and nothing else in the suite would notice. At §16.1's MaxPeerSessions=32
	// that is the difference between ~11 threads and ~100.
	if grew := finalOS - baseOS; grew >= conns {
		t.Errorf("OS threads grew by %d for %d connections — the cost is linear in "+
			"connections again, which means a pump is parking inside cgo rather than "+
			"in Go. At MaxPeerSessions=32 (DESIGN.md §16.1) that is ~%d threads.",
			grew, conns, baseOS+grew*32/conns)
	}
	if runtime.NumGoroutine() < conns {
		t.Errorf("only %d goroutines for %d live connections — the pumps are not running, "+
			"so this test measured idle connections and proved nothing",
			runtime.NumGoroutine(), conns)
	}
	_ = kept
}
