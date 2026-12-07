package gordion

// The stats endpoint (Dec 7 2026, the replica fixes of RESULTS-L 7.19). With GORDION_STATS_PORT set, the process
// serves GET /stats on that port: every server recorder's arrivals and completions since the process started (the
// sums of its flushed windows), so the controller can tell whether a new replica receives calls without reading the
// recorder's file on another node. It sums the counts the window lines carry, so it needs the count part of
// GORDION_INTERCEPT (the default "full" includes it); with the interceptor off it reports zeros.
//
//	{"t":<unix ms>,"pid":<pid>,"recorders":[{"svc":"geo","a":<arrivals>,"n":<completions>,"windows":<flushed windows>,
//	 "last":<the last flushed window's start, unix ms>}]}

import (
	"fmt"
	"net"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var statsOnce sync.Once

// startStats opens the stats listener once per process when GORDION_STATS_PORT is set (GetRecorder: server
// recorders only). A port that cannot be opened is reported on stderr and the service runs on without it.
func startStats() {
	port := os.Getenv("GORDION_STATS_PORT")
	if port == "" || port == "0" {
		return
	}
	statsOnce.Do(func() {
		ln, err := net.Listen("tcp", ":"+port)
		if err != nil {
			fmt.Fprintf(os.Stderr, "gordion: stats port %s: %v (no stats endpoint)\n", port, err)
			return
		}
		mux := http.NewServeMux()
		mux.HandleFunc("/stats", statsHandler)
		go http.Serve(ln, mux)
	})
}

func statsHandler(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Write(statsJSON(time.Now()))
}

// statsJSON renders the server recorders' cumulative counts (client-side recorders are left out).
func statsJSON(now time.Time) []byte {
	registryMu.Lock()
	recs := make([]*Recorder, 0, len(registry))
	for _, r := range registry {
		if !r.disabled && !strings.HasSuffix(r.service, "@client") {
			recs = append(recs, r)
		}
	}
	registryMu.Unlock()
	sort.Slice(recs, func(i, j int) bool { return recs[i].service < recs[j].service })
	var sb strings.Builder
	sb.WriteString(`{"t":`)
	sb.WriteString(strconv.FormatInt(now.UnixMilli(), 10))
	sb.WriteString(`,"pid":`)
	sb.WriteString(strconv.Itoa(os.Getpid()))
	sb.WriteString(`,"recorders":[`)
	for i, r := range recs {
		if i > 0 {
			sb.WriteByte(',')
		}
		sb.WriteString(`{"svc":"`)
		sb.WriteString(r.service)
		sb.WriteString(`","a":`)
		sb.WriteString(strconv.FormatInt(atomic.LoadInt64(&r.cumA), 10))
		sb.WriteString(`,"n":`)
		sb.WriteString(strconv.FormatInt(atomic.LoadInt64(&r.cumN), 10))
		sb.WriteString(`,"windows":`)
		sb.WriteString(strconv.FormatInt(atomic.LoadInt64(&r.nWin), 10))
		sb.WriteString(`,"last":`)
		sb.WriteString(strconv.FormatInt(atomic.LoadInt64(&r.lastWin), 10))
		sb.WriteByte('}')
	}
	sb.WriteString("]}\n")
	return []byte(sb.String())
}

// countWindow adds one flushed window to the stats counters: its arrivals and its completions (the "nc" count where
// the window line carries it, else the timed completions "n").
func (r *Recorder) countWindow(winStart time.Time, arrivals, completions int64) {
	atomic.AddInt64(&r.cumA, arrivals)
	atomic.AddInt64(&r.cumN, completions)
	atomic.AddInt64(&r.nWin, 1)
	atomic.StoreInt64(&r.lastWin, winStart.UnixMilli())
}
