// Package gordion is the per-endpoint latency recorder of the Gordion
// per-endpoint dictionary work, ported from the Blueprint plugin
// (blueprint/runtime/plugins/gordion) to plain gRPC / net/http services:
// grpc.go wires it as gRPC server/client interceptors, http.go as an HTTP
// middleware for the frontend. A Recorder collects, for every endpoint (method) of one
// service, the within-service latency of each completed request and the
// number of arrivals, and emits one JSON line per fixed window (default
// 100 ms) with per-endpoint and service-level percentiles.
//
// Within-service latency = wall time from the request's arrival at the gRPC
// transport (the tap handle from TapOption stamps
// the arrival before the handler goroutine is scheduled, so run-queue wait is
// included) until the handler returns, minus the time the handler spent
// blocked on downstream calls that are themselves wrapped by the gordion
// client wrapper (PauseBegin/PauseEnd). Total, processing (= total - blocked)
// and queue (= handler start - arrival) latencies are reported. Without a
// transport tap (non-gRPC deployment) the timer starts at handler entry and
// queue is 0.
//
// Output line format (one per window, only endpoints with activity listed):
//
//	{"t":<window start, unix ms>,"svc":"big_service","w":100,"a":<arrivals>,
//	 "n":<completions>,"e":<errors>,"drop":<dropped completions>,
//	 "cpu":<process user+sys CPU ns spent in the window (linux)>,
//	 "mhz":<mean current frequency of the process's cores, sysfs cpufreq (linux, if available)>,
//	 "all":[n,p50,p90,p99,mean,max,pp50,pp90,q50,q90,x50,x90,ns,f50,f90,g50,g90],
//	 "gate":<admission gate capacity (G-A), absent when the gate is off>,
//	 "sched":[p50,p90,count] <runtime scheduler latency of the window (G-B, ns): time goroutines
//	          spent runnable before running, from runtime/metrics "/sched/latencies:seconds">,
//	 "rt":[gc_cpu_ns,gc_stw_pause_ns,mutex_wait_ns] <Phase G: GC CPU time (/cpu/classes/gc/total),
//	          stop-the-world GC pause time (/sched/pauses/total/gc) and goroutine mutex wait
//	          (/sync/mutex/wait/total) of the process during this window, ns; 0 where the Go version lacks the metric>,
//	 "ep":{"Ep000":[a,n,p50,p90,p99,mean,max,pp50,pp90,q50,q90,x50,x90,ns,f50,f90,g50,g90],...}}
//
// g = admission-gate wait (Phase D, G-A): with GORDION_GATE on (default) the
// wrapper acquires a semaphore of capacity GOMAXPROCS-1 (GORDION_GATE_CAP
// overrides) between the arrival/queue timestamp and the handler. With one P
// always free of handlers the transport reader runs promptly, so the request
// is timestamped at the tap before it waits, and the wait is charged to the
// request (and to its endpoint) as g instead of sitting invisibly in the
// kernel socket. g is part of p, pp and f (total, processing, full) because
// the timer starts at the arrival; q (tap -> handler goroutine running) is
// reported separately and no longer includes the gate wait. A handler gives
// its slot back while it is blocked on a gordion-instrumented downstream call
// (PauseBegin/PauseEnd) and re-acquires it afterwards (that wait counts in g
// too): the gate bounds the handlers that are running, not the requests in
// flight. Blocking on uninstrumented I/O (databases, caches) holds the slot.
//
// x = "pre" wait: from the caller's send stamp (gRPC metadata, see Stamp) to
// the server's first in-process timestamp; 0 if the caller sent no stamp.
// ns = number of completions whose caller sent a stamp; f = full latency of
// those completions, send stamp -> handler return minus the time blocked on
// gordion-instrumented downstream calls (= x + queue + processing), i.e. the
// per-endpoint latency Lat_e including the admission wait. Where the caller is
// not instrumented (ns = 0) only p is available and the admission wait is
// invisible to this recorder.
//
// All latencies are in nanoseconds (int). p = total latency, pp = processing
// latency, q = queue wait before the handler ran. Configuration is by
// environment variable:
//
//	GORDION_OUT        "stdout" (default) or a file path (append)
//	GORDION_WINDOW_MS  window length in ms (default 100)
//	GORDION_DISABLE    "1" disables recording (wrappers become pass-through)
//	GORDION_CLIENT_OUT file path for client-side recorders (the gordion client
//	                   wrapper's view of each callee endpoint: RTT as seen by the
//	                   caller, which includes the callee's socket queue and the
//	                   network); unset = client-side recording disabled
//	GORDION_RAW        "1" additionally emits every sample: "raw":{"Ep000":[total_ns,...],...},
//	                   "rawp":{...} (processing ns), "rawq":{...} (queue ns), "rawx":{...} (pre ns),
//	                   "rawf":{...} (full ns, stamped requests only) and "rawg":{...} (gate ns),
//	                   for offline analysis
//	GORDION_GATE       "0" disables the admission gate (G-A); default on for server recorders
//	GORDION_GATE_CAP   gate capacity (default GOMAXPROCS-1, read when the first request arrives)
//
// Phase K5 (RESULTS-K 5, the overhead ladder): the recorder's parts can be switched while the service runs, so each one
// can be measured alone against the same process.
//
//	GORDION_INTERCEPT  per-request work: "full" (default) = count,slot,time; or a comma list of count (arrivals and
//	                   completions per endpoint, "nc" = completions counted without timers), slot (the busy-handler
//	                   integral, "slot" = handler-ns between Begin and End in the window), time (the latency timers,
//	                   percentiles and the admission gate; implies count); "off" = none (a map lookup and an atomic
//	                   load per request remain)
//	GORDION_READS      per-window reads: comma list of cpu (getrusage), mhz (sysfs cpufreq), q (runtime/metrics
//	                   scheduler latencies and mutex wait), g (GC CPU and stop-the-world pauses); default all four;
//	                   "none" = no reads
//	GORDION_CTL        a file polled once per second; a line "intercept=<list> reads=<list>" replaces both settings
//	                   (every change is logged as an {"event":"ctl"} line). With both off the window ticker stops.
//
// K5 follow-up (RESULTS-K 5.8): the timer path in production mode records no per-request completion. A timed request
// adds one relaxed atomic increment to a cumulative log-bucket histogram (8 sub-buckets per octave, about ±4.5 %); the
// collector reads its per-window delta each tick and writes "lat":[n, p50, p90, p99] (ns, timed requests only). Only
// 1 in GORDION_SAMPLE requests is timed (default 8; 1 = every request), decided at the transport tap so a timed
// request still starts at its arrival. Untimed requests allocate nothing and take no lock (count and slot only).
//
//	GORDION_DIAG       "1" keeps the full per-request stream instead (every request timed, its completion sent to the
//	                   collector, per-window sorted percentiles in "all"/"ep", the caller's send stamp); GORDION_RAW=1
//	                   implies it
//	GORDION_SAMPLE     time 1 in N requests in production mode (default 8); the control file's "sample=N" changes it
package gordion

import (
	"bufio"
	"context"
	"fmt"
	"math"
	"math/bits"
	"os"
	"runtime"
	"runtime/metrics"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/tap"
)

type ctxKey struct{}
type arrivalKey struct{}

// arrival is stamped into the stream context by the transport tap.
type arrival struct {
	t   int64
	rec *Recorder
	m   int32
}

type tapEntry struct {
	rec *Recorder
	m   int32
}

var (
	tapMu    sync.RWMutex
	tapMap   = map[string]tapEntry{} // "/ProtoService/Method" -> recorder, index
	tapCache atomic.Value            // map[string]tapEntry keyed by the raw full method name (rec nil: not recorded)
)

// tapLookup resolves a raw gRPC full method name without a lock or an allocation once the name has been seen: the
// cache is copied on write (a miss takes tapMu once per distinct name).
func tapLookup(full string) (tapEntry, bool) {
	if m, _ := tapCache.Load().(map[string]tapEntry); m != nil {
		if e, ok := m[full]; ok {
			return e, e.rec != nil
		}
	}
	tapMu.Lock()
	defer tapMu.Unlock()
	e := tapMap[tapKeyOf(full)]
	old, _ := tapCache.Load().(map[string]tapEntry)
	m := make(map[string]tapEntry, len(old)+1)
	for k, v := range old {
		m[k] = v
	}
	m[full] = e
	tapCache.Store(m)
	return e, e.rec != nil
}

// TapOption is the server option that routes transport-level arrivals to the
// recorders registered through GetRecorder; pass it to grpc.NewServer.
func TapOption() grpc.ServerOption { return grpc.InTapHandle(tapHandle) }

// tapKeyOf normalises a gRPC full method name "/pkg.Service/Method" (the
// generated protos carry a package prefix) to "/Service/Method".
func tapKeyOf(full string) string {
	i := strings.LastIndexByte(full, '/')
	if i <= 0 {
		return full
	}
	svc := full[:i]
	if j := strings.LastIndexByte(svc, '.'); j >= 0 {
		svc = "/" + svc[j+1:]
	}
	return svc + full[i:]
}

// tapHandle runs on the transport's reader goroutine when a stream is opened,
// before the handler goroutine exists: it counts the arrival and stamps the
// arrival time so Begin can include the scheduling wait.
func tapHandle(ctx context.Context, info *tap.Info) (context.Context, error) {
	e, ok := tapLookup(info.FullMethodName)
	if !ok || atomic.LoadInt32(&e.rec.mode)&iTime == 0 {
		return ctx, nil
	}
	if e.rec.diag {
		atomic.AddInt64(&e.rec.arrivals[e.m], 1)
	} else if !e.rec.sample() { // production: Begin counts the arrival; only the timed requests carry a stamp
		return ctx, nil
	}
	return context.WithValue(ctx, arrivalKey{}, &arrival{t: time.Now().UnixNano(), rec: e.rec, m: e.m}), nil
}

// reqState is attached to the request context by Begin so that client-side
// wrappers (PauseBegin/PauseEnd) can account blocked time to this request.
type reqState struct {
	depth       int32 // atomic: number of outstanding downstream calls
	pauseStart  int64 // atomic: unix ns when depth went 0->1
	pausedTotal int64 // atomic: accumulated blocked ns
	rec         *Recorder
	gateHeld    int32 // 1 while the request holds a gate slot (released while blocked downstream)
	gateNs      int64 // total time waited at the gate (Begin + every re-acquire after a downstream call)
}

var statePool = sync.Pool{New: func() any { return &reqState{} }}

// Token identifies an in-flight request between Begin and End.
type Token struct {
	lite   int32 // K5: the interceptor parts in force when the request began (iCount | iSlot | iTime)
	timed  bool  // production mode: this request is one of the sampled ones (its latency goes to the histogram)
	start  int64
	queue  int64
	pre    int64 // ns from the client's send stamp to start (may be negative across hosts); noPre if the caller sent none
	method int32
	st     *reqState
}

type completion struct {
	method  int32
	err     bool
	totalNs int64
	blockNs int64
	queueNs int64
	preNs   int64
	gateNs  int64
}

// noPre marks a request whose caller sent no stamp. A stamped request keeps its
// pre even when negative: across hosts pre = start - sent carries the clock
// offset between caller and callee (sub-ms with NTP, either sign), which the
// idle-load baseline removes offline; dropping negative values would keep only
// the slow requests and bias the f stream.
const noPre = -1 << 62

// sentKey is the gRPC metadata key carrying the caller's send time (unix ns),
// added by Stamp in the client wrapper. On a shared clock, start - sent is the
// time the request spent in the network and in the server's kernel socket
// before user space saw it: the admission wait that no in-process timer can
// measure. Across hosts it also carries the clock offset; the idle-load
// baseline gives that offset plus the one-way network time.
const sentKey = "gordion-sent"

// Stamp adds the caller's send time to the outgoing gRPC metadata.
func Stamp(ctx context.Context) context.Context {
	return metadata.AppendToOutgoingContext(ctx, sentKey, strconv.FormatInt(time.Now().UnixNano(), 10))
}

func sentOf(ctx context.Context) int64 {
	if md, ok := metadata.FromIncomingContext(ctx); ok {
		if v := md.Get(sentKey); len(v) > 0 {
			if t, err := strconv.ParseInt(v[0], 10, 64); err == nil {
				return t
			}
		}
	}
	return 0
}

// Recorder collects timing for one service.
type Recorder struct {
	service  string
	methods  []string
	windowNs int64
	lastCPU  int64 // process CPU ns at the previous flush (0 = none yet)
	disabled bool
	raw      bool
	diag     bool          // GORDION_DIAG (or GORDION_RAW): the full per-request stream
	tapped   bool          // registered with the transport tap (gRPC): the tap decides which requests are timed
	sampleN  uint32        // atomic: time 1 in sampleN requests in production mode
	seq      uint32        // atomic: request sequence for the 1-in-N choice
	hist     [histN]uint64 // atomic: cumulative timed-request latency histogram (production mode)
	histPrev [histN]uint64 // the collector's previous reading

	gateOnce sync.Once
	gate     chan struct{} // admission gate (G-A): buffered channel used as a semaphore; nil = off
	gateCap  int
	sched    *schedLat   // runtime scheduler latency (G-B); nil = unavailable
	rt       *rtCounters // Phase G: GC CPU / STW pause / mutex wait per window; nil = unavailable

	arrivals []int64 // atomic, per method, reset every window
	dropped  int64   // atomic

	// K5: switches and the counters they feed
	mode     int32   // atomic: iCount | iSlot | iTime
	reads    int32   // atomic: rCPU | rMHz | rQ | rG
	ctlPath  string  // GORDION_CTL
	ctlLast  string  // last content applied
	slotAcc  int64   // atomic: busy-handler integral, sum of -begin and +end (ns)
	inflight int64   // atomic: handlers between Begin and End
	ncomp    []int64 // atomic, per method: completions counted without timers (count mode), reset every window
	nerr     []int64 // atomic, per method: their errors
	ch       chan completion
	out      *bufio.Writer
	outFile  *os.File
	stopCh   chan struct{}

	// Dec 7 2026: the stats endpoint's counters (stats.go), added at every flush
	cumA, cumN, nWin, lastWin int64 // atomic
}

var (
	registryMu sync.Mutex
	registry   = map[string]*Recorder{}
)

// GetRecorder returns the process-wide recorder for serviceName, creating and
// starting it on first use. protoService is the gRPC service name used in
// "/protoService/Method" full method names (the interface's base name), used
// to route transport-level arrivals to this recorder. methods is the ordered
// list of endpoint names; method indices passed to Begin refer to this list.
func GetRecorder(serviceName string, protoService string, methods []string) (*Recorder, error) {
	registryMu.Lock()
	defer registryMu.Unlock()
	if r, ok := registry[serviceName]; ok {
		return r, nil
	}
	r, err := newRecorder(serviceName, methods)
	if err != nil {
		return nil, err
	}
	registry[serviceName] = r
	if !r.disabled {
		startStats() // GORDION_STATS_PORT (Dec 7 2026): the cumulative arrivals the controller's serving check reads
		tapMu.Lock()
		for i, m := range methods {
			tapMap["/"+protoService+"/"+m] = tapEntry{rec: r, m: int32(i)}
		}
		r.tapped = true
		tapCache.Store(map[string]tapEntry{}) // names cached as unrecorded may belong to this recorder now
		tapMu.Unlock()
	}
	return r, nil
}

func newRecorder(serviceName string, methods []string) (*Recorder, error) {
	return newRecorderOut(serviceName, methods, os.Getenv("GORDION_OUT"), os.Getenv("GORDION_DISABLE") == "1")
}

func newRecorderOut(serviceName string, methods []string, dest string, disabled bool) (*Recorder, error) {
	r := &Recorder{
		service:  serviceName,
		methods:  methods,
		windowNs: int64(100 * time.Millisecond),
		arrivals: make([]int64, len(methods)),
		ncomp:    make([]int64, len(methods)),
		nerr:     make([]int64, len(methods)),
		mode:     iCount | iSlot | iTime,
		reads:    rCPU | rMHz | rQ | rG,
		ch:       make(chan completion, 1<<16),
		stopCh:   make(chan struct{}),
	}
	if disabled {
		r.disabled = true
		return r, nil
	}
	r.raw = os.Getenv("GORDION_RAW") == "1"
	r.diag = r.raw || os.Getenv("GORDION_DIAG") == "1"
	r.sampleN = 8
	if v := os.Getenv("GORDION_SAMPLE"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 1 {
			r.sampleN = uint32(n)
		}
	}
	if v, ok := os.LookupEnv("GORDION_INTERCEPT"); ok {
		r.mode = parseIntercept(v)
	}
	if v, ok := os.LookupEnv("GORDION_READS"); ok {
		r.reads = parseReads(v)
	}
	r.ctlPath = os.Getenv("GORDION_CTL")
	if v := os.Getenv("GORDION_WINDOW_MS"); v != "" {
		ms, err := strconv.Atoi(v)
		if err != nil || ms <= 0 {
			return nil, fmt.Errorf("gordion: bad GORDION_WINDOW_MS %q", v)
		}
		r.windowNs = int64(ms) * int64(time.Millisecond)
	}
	if dest == "" || dest == "stdout" {
		r.out = bufio.NewWriterSize(os.Stdout, 1<<20)
	} else {
		f, err := os.OpenFile(dest, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
		if err != nil {
			return nil, fmt.Errorf("gordion: open GORDION_OUT %q: %w", dest, err)
		}
		r.outFile = f
		r.out = bufio.NewWriterSize(f, 1<<20)
	}
	r.writeStart()
	go r.loop()
	return r, nil
}

func (r *Recorder) writeStart() {
	var sb strings.Builder
	sb.WriteString(`{"event":"start","t":`)
	sb.WriteString(strconv.FormatInt(time.Now().UnixMilli(), 10))
	sb.WriteString(`,"svc":"`)
	sb.WriteString(r.service)
	sb.WriteString(`","w":`)
	sb.WriteString(strconv.FormatInt(r.windowNs/int64(time.Millisecond), 10))
	sb.WriteString(`,"pid":`)
	sb.WriteString(strconv.Itoa(os.Getpid()))
	sb.WriteString(`,"methods":[`)
	for i, m := range r.methods {
		if i > 0 {
			sb.WriteByte(',')
		}
		sb.WriteByte('"')
		sb.WriteString(m)
		sb.WriteByte('"')
	}
	sb.WriteString("]}\n")
	r.out.WriteString(sb.String())
	r.out.Flush()
}

// GetClientRecorder returns the recorder used by the gordion client wrapper
// for calls to calleeService. It is disabled unless GORDION_CLIENT_OUT is set.
// Its windows have the same format as server recorders, with "svc" =
// calleeService + "@client"; latencies are caller-observed RTTs.
func GetClientRecorder(calleeService string, methods []string) (*Recorder, error) {
	registryMu.Lock()
	defer registryMu.Unlock()
	name := calleeService + "@client"
	if r, ok := registry[name]; ok {
		return r, nil
	}
	dest := os.Getenv("GORDION_CLIENT_OUT")
	r, err := newRecorderOut(name, methods, dest, dest == "" || os.Getenv("GORDION_DISABLE") == "1")
	if err != nil {
		return nil, err
	}
	registry[name] = r
	return r, nil
}

// BeginCall starts the timer for an outgoing call of method m (client side).
// It counts the call as an arrival and does not touch the context.
func (r *Recorder) BeginCall(m int) Token {
	if r.disabled {
		return Token{method: -1}
	}
	atomic.AddInt64(&r.arrivals[m], 1)
	return Token{start: time.Now().UnixNano(), method: int32(m)}
}

// EndCall records the completion of a call started with BeginCall.
func (r *Recorder) EndCall(tok Token, isErr bool) {
	if tok.method < 0 {
		return
	}
	total := time.Now().UnixNano() - tok.start
	select {
	case r.ch <- completion{method: tok.method, err: isErr, totalNs: total, preNs: noPre}:
	default:
		atomic.AddInt64(&r.dropped, 1)
	}
}

// Begin starts the timer for a request of method m (or, if the transport tap
// stamped an arrival, continues it from the arrival and records the queue
// wait). The returned context carries the request state used by
// PauseBegin/PauseEnd.
func (r *Recorder) Begin(ctx context.Context, m int) (context.Context, Token) {
	if r.disabled {
		return ctx, Token{method: -1}
	}
	md := atomic.LoadInt32(&r.mode)
	if md == 0 {
		return ctx, Token{method: -1}
	}
	if md&iTime == 0 { // K5: counting and/or the slot integral only, no timers
		if md&iCount != 0 {
			atomic.AddInt64(&r.arrivals[m], 1)
		}
		if md&iSlot != 0 {
			atomic.AddInt64(&r.inflight, 1)
			atomic.AddInt64(&r.slotAcc, -time.Now().UnixNano())
		}
		return ctx, Token{method: int32(m), lite: md}
	}
	if !r.diag {
		return r.beginProd(ctx, m, md)
	}
	now := time.Now().UnixNano()
	if md&iSlot != 0 {
		atomic.AddInt64(&r.inflight, 1)
		atomic.AddInt64(&r.slotAcc, -now)
	}
	start, queue := now, int64(0)
	if a, ok := ctx.Value(arrivalKey{}).(*arrival); ok && a.rec == r && int(a.m) == m {
		start = a.t
		queue = now - a.t
	} else {
		atomic.AddInt64(&r.arrivals[m], 1)
	}
	st := statePool.Get().(*reqState)
	atomic.StoreInt32(&st.depth, 0)
	atomic.StoreInt64(&st.pauseStart, 0)
	atomic.StoreInt64(&st.pausedTotal, 0)
	st.rec = r
	atomic.StoreInt32(&st.gateHeld, 0)
	atomic.StoreInt64(&st.gateNs, 0)
	ctx = context.WithValue(ctx, ctxKey{}, st)
	pre := int64(noPre)
	if sent := sentOf(ctx); sent > 0 {
		pre = start - sent
	}
	// G-A: admission gate. Initialised on the first request so that GOMAXPROCS reflects
	// the service's own CPU pinning (bigsvc sets it from BIGSVC_CPUSET after start-up).
	r.gateOnce.Do(r.initGate)
	st.acquireGate(ctx)
	return ctx, Token{start: start, queue: queue, pre: pre, method: int32(m), st: st, lite: md}
}

// sample reports whether this request is one of the 1-in-N timed ones (production mode).
func (r *Recorder) sample() bool {
	n := atomic.LoadUint32(&r.sampleN)
	return n <= 1 || atomic.AddUint32(&r.seq, 1)%n == 0
}

// beginProd is Begin in production mode: every request is counted (and enters the slot integral); a timed one gets a
// request state (for the time blocked downstream) and its start, from the tap's stamp when the tap chose it. With the
// admission gate on, every request needs the state, timed or not.
func (r *Recorder) beginProd(ctx context.Context, m int, md int32) (context.Context, Token) {
	atomic.AddInt64(&r.arrivals[m], 1)
	var now int64
	if md&iSlot != 0 {
		now = time.Now().UnixNano()
		atomic.AddInt64(&r.inflight, 1)
		atomic.AddInt64(&r.slotAcc, -now)
	}
	timed, start := false, int64(0)
	if a, ok := ctx.Value(arrivalKey{}).(*arrival); ok && a.rec == r && int(a.m) == m {
		timed, start = true, a.t
	} else if !r.tapped && r.sample() {
		timed = true
	}
	r.gateOnce.Do(r.initGate)
	if !timed && r.gate == nil {
		return ctx, Token{method: int32(m), lite: md}
	}
	if timed && start == 0 {
		if now == 0 {
			now = time.Now().UnixNano()
		}
		start = now
	}
	st := statePool.Get().(*reqState)
	atomic.StoreInt32(&st.depth, 0)
	atomic.StoreInt64(&st.pauseStart, 0)
	atomic.StoreInt64(&st.pausedTotal, 0)
	st.rec = r
	atomic.StoreInt32(&st.gateHeld, 0)
	atomic.StoreInt64(&st.gateNs, 0)
	ctx = context.WithValue(ctx, ctxKey{}, st)
	st.acquireGate(ctx)
	return ctx, Token{start: start, method: int32(m), st: st, lite: md, timed: timed}
}

// endProd is End in production mode: the completion is counted, a timed request's latency (arrival to End, less the
// time blocked downstream) goes to the histogram with one atomic add.
func (r *Recorder) endProd(tok Token, isErr bool) {
	t1 := time.Now().UnixNano()
	if tok.lite&iSlot != 0 {
		atomic.AddInt64(&r.slotAcc, t1)
		atomic.AddInt64(&r.inflight, -1)
	}
	atomic.AddInt64(&r.ncomp[tok.method], 1)
	if isErr {
		atomic.AddInt64(&r.nerr[tok.method], 1)
	}
	if tok.st == nil {
		return
	}
	tok.st.releaseGate()
	if tok.timed {
		lat := t1 - tok.start - atomic.LoadInt64(&tok.st.pausedTotal)
		atomic.AddUint64(&r.hist[histIdx(lat)], 1)
	}
	tok.st.rec = nil
	statePool.Put(tok.st)
}

// the production histogram: 8 sub-buckets per octave of nanoseconds, values below 8 ns exact
const (
	histBits = 3
	histN    = 64 << histBits
)

func histIdx(v int64) int {
	if v < 1<<histBits {
		if v < 0 {
			return 0
		}
		return int(v)
	}
	e := bits.Len64(uint64(v)) - 1
	sub := (uint64(v) >> uint(e-histBits)) & (1<<histBits - 1)
	return (e-histBits+1)<<histBits | int(sub)
}

// histMid is the middle of bucket i in ns.
func histMid(i int) int64 {
	if i < 1<<histBits {
		return int64(i)
	}
	e := i>>histBits + histBits - 1
	sub := int64(i & (1<<histBits - 1))
	return (1<<histBits+sub)<<uint(e-histBits) + (int64(1)<<uint(e-histBits))/2
}

// histWindow returns the timed requests since the previous call and their p50, p90, p99, p10, p25, p75 and p95 (ns; gordionj3 adds
// p10 / p25 / p75, RESULTS-J 4.2g; Phase L4 round 7 adds p95, written as "lat95" beside the lat array), each interpolated inside its bin.
func (r *Recorder) histWindow() (n uint64, p50, p90, p99, p10, p25, p75, p95 int64) {
	var d [histN]uint64
	for i := range d {
		c := atomic.LoadUint64(&r.hist[i])
		d[i] = c - r.histPrev[i]
		r.histPrev[i] = c
		n += d[i]
	}
	if n == 0 {
		return 0, 0, 0, 0, 0, 0, 0, 0
	}
	ps := [7]float64{0.10, 0.25, 0.50, 0.75, 0.90, 0.95, 0.99}
	slot := [7]int{3, 4, 0, 5, 1, 6, 2}
	var q [7]uint64
	for k := range q {
		q[k] = uint64(float64(n)*ps[k] + ps[k]) // (n p + p) truncated: (n+1)/2, (9n+9)/10, (99n+99)/100 for the old three
	}
	var out [7]int64
	var acc uint64
	k := 0
	for i := 0; i < histN && k < 7; i++ {
		before := acc
		acc += d[i]
		for k < 7 && acc >= q[k] {
			// J3 (session 2): interpolated inside the bin instead of its midpoint (no one-bin flips of a p50 on a bin edge)
			f := 1.0
			if d[i] > 0 {
				f = float64(q[k]-before) / float64(d[i])
			}
			lo, hi := histLo(i), histHi(i)
			out[slot[k]] = lo + int64(f*float64(hi-lo))
			k++
		}
	}
	return n, out[0], out[1], out[2], out[3], out[4], out[5], out[6]
}

// histLo and histHi are the edges of bucket i in ns.
func histLo(i int) int64 {
	if i < 1<<histBits {
		return int64(i)
	}
	e := i>>histBits + histBits - 1
	sub := int64(i & (1<<histBits - 1))
	return (1<<histBits + sub) << uint(e-histBits)
}

func histHi(i int) int64 {
	if i < 1<<histBits {
		return int64(i) + 1
	}
	e := i>>histBits + histBits - 1
	return histLo(i) + int64(1)<<uint(e-histBits)
}

// acquireGate takes a gate slot for the request (blocking; a cancelled ctx lets
// the handler run ungated so the error path is the caller's) and charges the
// wait to the request.
func (st *reqState) acquireGate(ctx context.Context) {
	r := st.rec
	if r == nil || r.gate == nil || atomic.LoadInt32(&st.gateHeld) == 1 {
		return
	}
	t0 := time.Now().UnixNano()
	select {
	case r.gate <- struct{}{}:
		atomic.StoreInt32(&st.gateHeld, 1)
	case <-ctx.Done():
	}
	atomic.AddInt64(&st.gateNs, time.Now().UnixNano()-t0)
}

// releaseGate gives the slot back (while blocked downstream, and at End).
func (st *reqState) releaseGate() {
	if st.rec != nil && st.rec.gate != nil && atomic.CompareAndSwapInt32(&st.gateHeld, 1, 0) {
		<-st.rec.gate
	}
}

// initGate sizes the admission gate: GOMAXPROCS-1 slots (at least 1), or
// GORDION_GATE_CAP; GORDION_GATE=0 turns it off. Client recorders never gate.
func (r *Recorder) initGate() {
	if r.disabled || strings.HasSuffix(r.service, "@client") || os.Getenv("GORDION_GATE") == "0" {
		return
	}
	n := runtime.GOMAXPROCS(0) - 1
	if v := os.Getenv("GORDION_GATE_CAP"); v != "" {
		if c, err := strconv.Atoi(v); err == nil {
			n = c
		}
	}
	if n < 1 {
		n = 1
	}
	r.gate = make(chan struct{}, n)
	r.gateCap = n
}

// schedLat reads the Go runtime's scheduler-latency histogram (time goroutines
// spend runnable before running) and reports per-window percentiles (G-B).
type schedLat struct {
	s    []metrics.Sample
	prev []uint64
}

func newSchedLat() *schedLat {
	s := []metrics.Sample{{Name: "/sched/latencies:seconds"}}
	metrics.Read(s)
	if s[0].Value.Kind() != metrics.KindFloat64Histogram {
		return nil
	}
	h := s[0].Value.Float64Histogram()
	return &schedLat{s: s, prev: append([]uint64(nil), h.Counts...)}
}

// delta returns the p50 and p90 (ns, upper edge of the histogram bucket) and the
// number of scheduling waits since the previous call.
func (l *schedLat) delta() (p50, p90 int64, n uint64) {
	metrics.Read(l.s)
	h := l.s[0].Value.Float64Histogram()
	if len(h.Counts) != len(l.prev) {
		l.prev = append(l.prev[:0], h.Counts...)
		return 0, 0, 0
	}
	d := make([]uint64, len(h.Counts))
	var total uint64
	for i, c := range h.Counts {
		d[i] = c - l.prev[i]
		total += d[i]
		l.prev[i] = c
	}
	if total == 0 {
		return 0, 0, 0
	}
	q := func(p float64) int64 {
		target := uint64(math.Ceil(p * float64(total)))
		var acc uint64
		for i, c := range d {
			acc += c
			if acc >= target {
				hi, lo := h.Buckets[i+1], h.Buckets[i]
				if math.IsInf(hi, 1) {
					return int64(lo * 1e9)
				}
				return int64(hi * 1e9)
			}
		}
		return 0
	}
	return q(.5), q(.9), total
}

// End stops the timer and enqueues the completion. Never blocks; if the
// aggregator falls behind the completion is counted as dropped.
func (r *Recorder) End(tok Token, isErr bool) {
	if tok.method < 0 {
		return
	}
	if tok.lite&iTime == 0 { // K5: counting and/or the slot integral only
		if tok.lite&iSlot != 0 {
			atomic.AddInt64(&r.slotAcc, time.Now().UnixNano())
			atomic.AddInt64(&r.inflight, -1)
		}
		if tok.lite&iCount != 0 {
			atomic.AddInt64(&r.ncomp[tok.method], 1)
			if isErr {
				atomic.AddInt64(&r.nerr[tok.method], 1)
			}
		}
		return
	}
	if !r.diag {
		r.endProd(tok, isErr)
		return
	}
	t1 := time.Now().UnixNano()
	total := t1 - tok.start
	if tok.lite&iSlot != 0 {
		atomic.AddInt64(&r.slotAcc, t1)
		atomic.AddInt64(&r.inflight, -1)
	}
	tok.st.releaseGate()
	blocked := atomic.LoadInt64(&tok.st.pausedTotal)
	gateNs := atomic.LoadInt64(&tok.st.gateNs)
	tok.st.rec = nil
	statePool.Put(tok.st)
	select {
	case r.ch <- completion{method: tok.method, err: isErr, totalNs: total, blockNs: blocked, queueNs: tok.queue, preNs: tok.pre, gateNs: gateNs}:
	default:
		atomic.AddInt64(&r.dropped, 1)
	}
}

// PauseBegin marks the start of a downstream call made on behalf of the
// request in ctx. Returns false if ctx carries no gordion request state.
func PauseBegin(ctx context.Context) bool {
	st, ok := ctx.Value(ctxKey{}).(*reqState)
	if !ok {
		return false
	}
	if atomic.AddInt32(&st.depth, 1) == 1 {
		atomic.StoreInt64(&st.pauseStart, time.Now().UnixNano())
		st.releaseGate() // blocked downstream: the slot goes to a handler that can run
	}
	return true
}

// Block marks a blocking call (database, cache, any uninstrumented I/O) made on
// behalf of the request in ctx: `end := gordion.Block(ctx); ...; end()`. The time
// is excluded from Lat_e like a gordion-wrapped downstream call and the gate slot
// is released meanwhile.
func Block(ctx context.Context) func() {
	if !PauseBegin(ctx) {
		return func() {}
	}
	return func() { PauseEnd(ctx) }
}

// PauseEnd marks the end of a downstream call started with PauseBegin.
func PauseEnd(ctx context.Context) {
	st, ok := ctx.Value(ctxKey{}).(*reqState)
	if !ok {
		return
	}
	if atomic.AddInt32(&st.depth, -1) == 0 {
		ps := atomic.LoadInt64(&st.pauseStart)
		if ps > 0 {
			atomic.AddInt64(&st.pausedTotal, time.Now().UnixNano()-ps)
			atomic.StoreInt64(&st.pauseStart, 0)
		}
		st.acquireGate(ctx) // back from downstream: wait for a slot again (charged as gate wait, not as blocked time)
	}
}

type bucket struct {
	total []int64
	proc  []int64
	queue []int64
	pre   []int64 // only requests whose caller sent a stamp
	full  []int64 // pre + total - blocked, same requests as pre: Lat_e incl. the admission wait
	gate  []int64 // admission-gate wait (G-A), every request (0 when the gate is off)
	errs  int
}

func (r *Recorder) add(buckets []bucket, c completion) {
	b := &buckets[c.method]
	b.total = append(b.total, c.totalNs)
	b.proc = append(b.proc, c.totalNs-c.blockNs)
	b.queue = append(b.queue, c.queueNs)
	b.gate = append(b.gate, c.gateNs)
	if c.preNs != noPre {
		b.pre = append(b.pre, c.preNs)
		b.full = append(b.full, c.preNs+c.totalNs-c.blockNs)
	}
	if c.err {
		b.errs++
	}
}

func (r *Recorder) loop() {
	k := len(r.methods)
	buckets := make([]bucket, k)
	ticker := time.NewTicker(time.Duration(r.windowNs))
	defer ticker.Stop()
	ctlTick := time.NewTicker(time.Second)
	defer ctlTick.Stop()
	running := true
	if atomic.LoadInt32(&r.mode) == 0 && atomic.LoadInt32(&r.reads) == 0 {
		ticker.Stop()
		running = false
	}
	winStart := time.Now()
	for {
		select {
		case c := <-r.ch:
			r.add(buckets, c)
		case <-ctlTick.C:
			if r.ctlPath != "" {
				r.pollCtl()
			}
			on := atomic.LoadInt32(&r.mode) != 0 || atomic.LoadInt32(&r.reads) != 0
			if on && !running {
				ticker.Reset(time.Duration(r.windowNs))
				winStart = time.Now()
				running = true
			} else if !on && running {
				ticker.Stop()
				running = false
			}
		case <-ticker.C:
			// drain whatever is already queued so the window is as complete as possible
		drain:
			for {
				select {
				case c := <-r.ch:
					r.add(buckets, c)
				default:
					break drain
				}
			}
			r.flush(winStart, buckets)
			winStart = time.Now()
			for i := range buckets {
				buckets[i].total = buckets[i].total[:0]
				buckets[i].proc = buckets[i].proc[:0]
				buckets[i].queue = buckets[i].queue[:0]
				buckets[i].pre = buckets[i].pre[:0]
				buckets[i].full = buckets[i].full[:0]
				buckets[i].gate = buckets[i].gate[:0]
				buckets[i].errs = 0
			}
		case <-r.stopCh:
			return
		}
	}
}

func pct(sorted []int64, p float64) int64 {
	n := len(sorted)
	if n == 0 {
		return 0
	}
	if n == 1 {
		return sorted[0]
	}
	rank := p * float64(n-1)
	lo := int(rank)
	hi := lo + 1
	if hi >= n {
		return sorted[n-1]
	}
	frac := rank - float64(lo)
	return sorted[lo] + int64(float64(sorted[hi]-sorted[lo])*frac)
}

func sortI64(s []int64) {
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
}

// writeStats appends n,p50,p90,p99,mean,max,pp50,pp90,q50,q90,x50,x90,ns,f50,f90,g50,g90
// (no brackets); x = pre-arrival wait from the caller's stamp (0 when none
// sent), ns = stamped completions, f = full latency (pre + total) of those,
// g = admission-gate wait.
func writeStats(sb *strings.Builder, total, proc, queue, pre, full, gate []int64) {
	sortI64(total)
	sortI64(proc)
	sortI64(queue)
	sortI64(pre)
	sortI64(full)
	sortI64(gate)
	var sum int64
	for _, v := range total {
		sum += v
	}
	n := int64(len(total))
	mean := int64(0)
	mx := int64(0)
	if n > 0 {
		mean = sum / n
		mx = total[n-1]
	}
	sb.WriteString(strconv.FormatInt(n, 10))
	for _, v := range []int64{pct(total, .5), pct(total, .9), pct(total, .99), mean, mx, pct(proc, .5), pct(proc, .9), pct(queue, .5), pct(queue, .9), pct(pre, .5), pct(pre, .9), int64(len(full)), pct(full, .5), pct(full, .9), pct(gate, .5), pct(gate, .9)} {
		sb.WriteByte(',')
		sb.WriteString(strconv.FormatInt(v, 10))
	}
}

// writeRaw appends `],"raw":{"Ep":[..],..}` (closing the preceding array) and
// reopens an array so the caller's `],"ep":{` continues to parse.
func writeRaw(sb *strings.Builder, key string, methods []string, buckets []bucket, which int) {
	sb.WriteString(`],`)
	sb.WriteString(key)
	sb.WriteString(`:{`)
	first := true
	for i := range buckets {
		vals := buckets[i].total
		switch which {
		case 1:
			vals = buckets[i].proc
		case 2:
			vals = buckets[i].queue
		case 3:
			vals = buckets[i].pre
		case 4:
			vals = buckets[i].full
		case 5:
			vals = buckets[i].gate
		}
		if len(vals) == 0 {
			continue
		}
		if !first {
			sb.WriteByte(',')
		}
		first = false
		sb.WriteByte('"')
		sb.WriteString(methods[i])
		sb.WriteString(`":[`)
		for j, v := range vals {
			if j > 0 {
				sb.WriteByte(',')
			}
			sb.WriteString(strconv.FormatInt(v, 10))
		}
		sb.WriteByte(']')
	}
	sb.WriteString(`},"_":[0`)
}

func (r *Recorder) flush(winStart time.Time, buckets []bucket) {
	var allTotal, allProc, allQueue, allPre, allFull, allGate []int64
	var arrivals, errs int64
	for i := range buckets {
		allTotal = append(allTotal, buckets[i].total...)
		allProc = append(allProc, buckets[i].proc...)
		allQueue = append(allQueue, buckets[i].queue...)
		allPre = append(allPre, buckets[i].pre...)
		allFull = append(allFull, buckets[i].full...)
		allGate = append(allGate, buckets[i].gate...)
		errs += int64(buckets[i].errs)
	}
	arr := make([]int64, len(buckets))
	for i := range arr {
		arr[i] = atomic.SwapInt64(&r.arrivals[i], 0)
		arrivals += arr[i]
	}
	dropped := atomic.SwapInt64(&r.dropped, 0)
	md, rd := atomic.LoadInt32(&r.mode), atomic.LoadInt32(&r.reads)
	var nc, ec int64
	ncs := make([]int64, len(buckets))
	for i := range buckets {
		ncs[i] = atomic.SwapInt64(&r.ncomp[i], 0)
		nc += ncs[i]
		ec += atomic.SwapInt64(&r.nerr[i], 0)
	}
	if (md&iTime == 0 || !r.diag) && md&iCount != 0 {
		r.countWindow(winStart, arrivals, nc)
	} else {
		r.countWindow(winStart, arrivals, int64(len(allTotal)))
	}
	var slotNs int64 = -1
	if md&iSlot != 0 {
		n := atomic.LoadInt64(&r.inflight)
		t := time.Now().UnixNano()
		slotNs = atomic.SwapInt64(&r.slotAcc, -n*t) + n*t
	}
	if md != 0 && arrivals == 0 && len(allTotal) == 0 && dropped == 0 && nc == 0 && slotNs <= 0 {
		// idle window: emit a heartbeat roughly once per second only (K5: with the interceptor off, every window
		// carries the reads)
		if (winStart.UnixNano()/r.windowNs)%(int64(time.Second)/r.windowNs) != 0 {
			return
		}
	}

	var sb strings.Builder
	sb.Grow(256 + 96*len(buckets))
	sb.WriteString(`{"t":`)
	sb.WriteString(strconv.FormatInt(winStart.UnixMilli(), 10))
	sb.WriteString(`,"svc":"`)
	sb.WriteString(r.service)
	sb.WriteString(`","w":`)
	sb.WriteString(strconv.FormatInt(r.windowNs/int64(time.Millisecond), 10))
	sb.WriteString(`,"a":`)
	sb.WriteString(strconv.FormatInt(arrivals, 10))
	sb.WriteString(`,"n":`)
	sb.WriteString(strconv.Itoa(len(allTotal)))
	sb.WriteString(`,"e":`)
	sb.WriteString(strconv.FormatInt(errs, 10))
	sb.WriteString(`,"drop":`)
	sb.WriteString(strconv.FormatInt(dropped, 10))
	if md&iTime != 0 && !r.diag {
		n, p50, p90, p99, p10, p25, p75, p95 := r.histWindow()
		sb.WriteString(`,"lat":[`)
		sb.WriteString(strconv.FormatUint(n, 10))
		sb.WriteByte(',')
		sb.WriteString(strconv.FormatInt(p50, 10))
		sb.WriteByte(',')
		sb.WriteString(strconv.FormatInt(p90, 10))
		sb.WriteByte(',')
		sb.WriteString(strconv.FormatInt(p99, 10))
		sb.WriteByte(',')
		sb.WriteString(strconv.FormatInt(p10, 10)) // gordionj3: p10, p25, p75
		sb.WriteByte(',')
		sb.WriteString(strconv.FormatInt(p25, 10))
		sb.WriteByte(',')
		sb.WriteString(strconv.FormatInt(p75, 10))
		sb.WriteString(`],"lat95":`) // L4 round 7: the window's p95 (ns), beside the array so every reader of lat[] stands
		sb.WriteString(strconv.FormatInt(p95, 10))
		sb.WriteString(`,"sample":`)
		sb.WriteString(strconv.FormatUint(uint64(atomic.LoadUint32(&r.sampleN)), 10))
	}
	if (md&iTime == 0 || !r.diag) && md&iCount != 0 {
		sb.WriteString(`,"nc":`)
		sb.WriteString(strconv.FormatInt(nc, 10))
		sb.WriteString(`,"ec":`)
		sb.WriteString(strconv.FormatInt(ec, 10))
	}
	if slotNs >= 0 {
		sb.WriteString(`,"slot":`)
		sb.WriteString(strconv.FormatInt(slotNs, 10))
	}
	if rd&rCPU == 0 {
		// K5: the cpu read is off
	} else if cpu := processCPUNs(); cpu >= 0 {
		// process CPU time (user+sys, ns) consumed during this window
		if r.lastCPU > 0 {
			sb.WriteString(`,"cpu":`)
			sb.WriteString(strconv.FormatInt(cpu-r.lastCPU, 10))
		}
		r.lastCPU = cpu
	}
	if rd&rMHz == 0 {
		// K5: the frequency read is off
	} else if mhz := cpuFreqMHz(); mhz > 0 {
		// mean current frequency of the process's cores at the end of the window (sysfs cpufreq)
		sb.WriteString(`,"mhz":`)
		sb.WriteString(strconv.FormatInt(int64(mhz), 10))
	}
	if r.gate != nil {
		sb.WriteString(`,"gate":`)
		sb.WriteString(strconv.Itoa(r.gateCap))
	}
	if r.sched == nil && rd&rQ != 0 && !strings.HasSuffix(r.service, "@client") {
		r.sched = newSchedLat()
	}
	if r.rt == nil && rd&(rQ|rG) != 0 && !strings.HasSuffix(r.service, "@client") {
		r.rt = newRTCounters()
	}
	if r.rt != nil && rd&(rQ|rG) != 0 {
		// Phase G: G (GC CPU, STW pauses) and the Go half of Q (mutex wait), ns in this window (K5: each half only when
		// its read is on; the other reads 0)
		gc, stw, mw := r.rt.delta(rd&rG != 0, rd&rQ != 0)
		sb.WriteString(`,"rt":[`)
		sb.WriteString(strconv.FormatInt(gc, 10))
		sb.WriteByte(',')
		sb.WriteString(strconv.FormatInt(stw, 10))
		sb.WriteByte(',')
		sb.WriteString(strconv.FormatInt(mw, 10))
		sb.WriteByte(']')
	}
	if r.sched != nil && rd&rQ != 0 {
		// G-B: scheduler latency of every goroutine of the process during this window (ns)
		p50, p90, n := r.sched.delta()
		sb.WriteString(`,"sched":[`)
		sb.WriteString(strconv.FormatInt(p50, 10))
		sb.WriteByte(',')
		sb.WriteString(strconv.FormatInt(p90, 10))
		sb.WriteByte(',')
		sb.WriteString(strconv.FormatUint(n, 10))
		sb.WriteByte(']')
	}
	sb.WriteString(`,"all":[`)
	writeStats(&sb, allTotal, allProc, allQueue, allPre, allFull, allGate)
	if r.raw {
		// unsorted per-endpoint samples (writeStats sorts in place afterwards)
		writeRaw(&sb, `"raw"`, r.methods, buckets, 0)
		writeRaw(&sb, `"rawp"`, r.methods, buckets, 1)
		writeRaw(&sb, `"rawq"`, r.methods, buckets, 2)
		writeRaw(&sb, `"rawx"`, r.methods, buckets, 3)
		writeRaw(&sb, `"rawf"`, r.methods, buckets, 4)
		writeRaw(&sb, `"rawg"`, r.methods, buckets, 5)
	}
	sb.WriteString(`],"ep":{`)
	first := true
	for i := range buckets {
		if arr[i] == 0 && len(buckets[i].total) == 0 && ncs[i] == 0 {
			continue
		}
		if !first {
			sb.WriteByte(',')
		}
		first = false
		sb.WriteByte('"')
		sb.WriteString(r.methods[i])
		sb.WriteString(`":[`)
		sb.WriteString(strconv.FormatInt(arr[i], 10))
		sb.WriteByte(',')
		writeStats(&sb, buckets[i].total, buckets[i].proc, buckets[i].queue, buckets[i].pre, buckets[i].full, buckets[i].gate)
		sb.WriteByte(']')
	}
	sb.WriteString("}}\n")
	r.out.WriteString(sb.String())
	r.out.Flush()
}

// Stop halts the flush loop and closes the output file (if any).
func (r *Recorder) Stop() {
	close(r.stopCh)
	if r.out != nil {
		r.out.Flush()
	}
	if r.outFile != nil {
		r.outFile.Close()
	}
}

// rtCounters reads three cumulative runtime/metrics values and reports their per-window deltas (Phase G):
// GC CPU seconds (all GC work, background workers included), stop-the-world GC pause seconds (sum of the pause
// histogram, bucket upper edges) and the total time goroutines spent blocked on sync.Mutex / RWMutex.
type rtCounters struct {
	s         []metrics.Sample
	sg, sq    []metrics.Sample // K5: the G half (GC CPU, pauses) and the Q half (mutex wait), read separately
	gc, mw    float64
	pauseCnts []uint64
	pauseSum  float64
}

func newRTCounters() *rtCounters {
	c := &rtCounters{s: []metrics.Sample{{Name: "/cpu/classes/gc/total:cpu-seconds"}, {Name: "/sched/pauses/total/gc:seconds"}, {Name: "/sync/mutex/wait/total:seconds"}}}
	metrics.Read(c.s)
	ok := false
	for _, v := range c.s {
		if v.Value.Kind() != metrics.KindBad {
			ok = true
		}
	}
	if !ok {
		return nil
	}
	c.sg, c.sq = c.s[:2], c.s[2:]
	c.gc, c.pauseSum, c.mw = c.read(true, true)
	return c
}

// read returns the cumulative values (seconds); a missing metric reads as 0. K5: g and q choose which half is read
// (the other half returns the previous values, so its delta is 0).
func (c *rtCounters) read(g, q bool) (gc, pause, mw float64) {
	gc, pause, mw = c.gc, c.pauseSum, c.mw
	switch {
	case g && q:
		metrics.Read(c.s)
	case g:
		metrics.Read(c.sg)
	case q:
		metrics.Read(c.sq)
	default:
		return
	}
	if g {
		gc, pause = 0, 0
	}
	if g && c.s[0].Value.Kind() == metrics.KindFloat64 {
		gc = c.s[0].Value.Float64()
	}
	if g && c.s[1].Value.Kind() == metrics.KindFloat64Histogram {
		h := c.s[1].Value.Float64Histogram()
		for i, n := range h.Counts {
			if n == 0 {
				continue
			}
			edge := h.Buckets[i+1]
			if math.IsInf(edge, 1) {
				edge = h.Buckets[i]
			}
			pause += float64(n) * edge
		}
	}
	if q && c.s[2].Value.Kind() == metrics.KindFloat64 {
		mw = c.s[2].Value.Float64()
	}
	return
}

// delta returns the ns of GC CPU, STW pause and mutex wait since the previous call.
func (c *rtCounters) delta(g, q bool) (gcNs, stwNs, mwNs int64) {
	gc, pause, mw := c.read(g, q)
	gcNs, stwNs, mwNs = int64((gc-c.gc)*1e9), int64((pause-c.pauseSum)*1e9), int64((mw-c.mw)*1e9)
	c.gc, c.pauseSum, c.mw = gc, pause, mw
	if gcNs < 0 {
		gcNs = 0
	}
	if stwNs < 0 {
		stwNs = 0
	}
	if mwNs < 0 {
		mwNs = 0
	}
	return
}

// K5: the switches.
const (
	iCount = 1 << iota // arrivals and completions per endpoint
	iSlot              // the busy-handler integral
	iTime              // timers, percentiles, the admission gate (implies iCount)
)

const (
	rCPU = 1 << iota // getrusage
	rMHz             // sysfs cpufreq
	rQ               // runtime/metrics: scheduler latencies, mutex wait
	rG               // runtime/metrics: GC CPU, stop-the-world pauses
)

func parseIntercept(v string) int32 {
	v = strings.TrimSpace(v)
	if v == "" || v == "full" {
		return iCount | iSlot | iTime
	}
	var m int32
	for _, p := range strings.Split(v, ",") {
		switch strings.TrimSpace(p) {
		case "full":
			m |= iCount | iSlot | iTime
		case "count":
			m |= iCount
		case "slot":
			m |= iSlot
		case "time":
			m |= iCount | iTime
		}
	}
	return m
}

func parseReads(v string) int32 {
	var m int32
	for _, p := range strings.Split(strings.TrimSpace(v), ",") {
		switch strings.TrimSpace(p) {
		case "all":
			m |= rCPU | rMHz | rQ | rG
		case "cpu":
			m |= rCPU
		case "mhz":
			m |= rMHz
		case "q":
			m |= rQ
		case "g":
			m |= rG
		}
	}
	return m
}

// pollCtl applies the control file's "intercept=<list> reads=<list>" line when it changed, and logs the change.
func (r *Recorder) pollCtl() {
	b, err := os.ReadFile(r.ctlPath)
	if err != nil {
		return
	}
	line := strings.TrimSpace(string(b))
	if line == r.ctlLast {
		return
	}
	r.ctlLast = line
	for _, f := range strings.Fields(line) {
		if k, v, ok := strings.Cut(f, "="); ok {
			switch k {
			case "intercept":
				atomic.StoreInt32(&r.mode, parseIntercept(v))
			case "reads":
				atomic.StoreInt32(&r.reads, parseReads(v))
			case "sample":
				if n, err := strconv.Atoi(v); err == nil && n >= 1 {
					atomic.StoreUint32(&r.sampleN, uint32(n))
				}
			}
		}
	}
	r.out.WriteString(`{"event":"ctl","t":` + strconv.FormatInt(time.Now().UnixMilli(), 10) + `,"intercept":` +
		strconv.Itoa(int(atomic.LoadInt32(&r.mode))) + `,"reads":` + strconv.Itoa(int(atomic.LoadInt32(&r.reads))) +
		`,"line":"` + strings.ReplaceAll(line, `"`, `'`) + `"}` + "\n")
	r.out.Flush()
}
