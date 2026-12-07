package gordion

import (
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// The stats endpoint sums the recorder's flushed windows: arrivals and completions since the start, for server
// recorders only.
func TestStatsSumsFlushedWindows(t *testing.T) {
	t.Setenv("GORDION_GATE", "0")
	r, err := newRecorderOut("statsvc", []string{"Nearby"}, filepath.Join(t.TempDir(), "rec.jsonl"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Stop()
	c, _ := newRecorderOut("statsvc@client", []string{"Nearby"}, filepath.Join(t.TempDir(), "cli.jsonl"), false)
	defer c.Stop()
	registryMu.Lock()
	registry["statsvc"], registry["statsvc@client"] = r, c
	registryMu.Unlock()
	defer func() {
		registryMu.Lock()
		delete(registry, "statsvc")
		delete(registry, "statsvc@client")
		registryMu.Unlock()
	}()

	for i := 0; i < 3; i++ { // three windows' worth: 7 arrivals and 5 completions counted without timers each
		atomic.AddInt64(&r.arrivals[0], 7)
		atomic.AddInt64(&r.ncomp[0], 5)
		atomic.AddInt64(&c.arrivals[0], 100)
		time.Sleep(3 * time.Duration(r.windowNs))
	}
	w := httptest.NewRecorder()
	statsHandler(w, httptest.NewRequest("GET", "/stats", nil))
	var got struct {
		T         int64
		Recorders []struct {
			Svc     string
			A, N    int64
			Windows int64
			Last    int64
		}
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("stats JSON %q: %v", w.Body.String(), err)
	}
	if len(got.Recorders) != 1 || got.Recorders[0].Svc != "statsvc" {
		t.Fatalf("want the server recorder only, got %+v", got.Recorders)
	}
	g := got.Recorders[0]
	if g.A != 21 || g.N != 15 {
		t.Fatalf("cumulative arrivals / completions = %d / %d, want 21 / 15", g.A, g.N)
	}
	if g.Windows < 3 || g.Last <= 0 || got.T < g.Last {
		t.Fatalf("windows %d last %d t %d", g.Windows, g.Last, got.T)
	}
}

// Without GORDION_STATS_PORT nothing listens.
func TestStatsOffByDefault(t *testing.T) {
	t.Setenv("GORDION_STATS_PORT", "")
	startStats() // must return without opening anything (statsOnce stays unused)
	done := make(chan struct{})
	go func() { statsOnce.Do(func() {}); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("statsOnce blocked")
	}
}
