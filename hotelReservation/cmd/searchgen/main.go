// searchgen: a direct gRPC load generator for the HotelReservation search service (Dec 1 2026, the 5.2 port; recgen's twin).
// It drives Search.Nearby straight at the service with Poisson arrivals at the scheduled rate over a pool of gRPC connections, and writes
// wlgen's per-second record (t, step, mix, rate, sent, done, err, inflight, all=[n,p50,p90,p99,mean] ns; plus ugen's lat_p50_us /
// lat_p99_us / backlog) and wlgen's step events, so the sweep watcher, cal_served, the arrivals check and served_of read it unchanged.
// Request content: the frontend's /hotels parameters. -fixed-params (default) = hrgen's fixed content (inDate 2015-04-10, outDate
// 2015-04-12, lat 38.0, lon -122.1); -random = the submission's lua ranges (mixed-workload_type_1.lua search_hotel: inDate 9-23,
// outDate inDate+1..24, lat 38.0235 +- 0.2405, lon -122.095 +- 0.1625), one draw per request.
// Phase L4 options kept from recgen: -burst PEAKX:ON_S:PERIOD_S (square-wave bursts, the step's rate as the mean, from -burst-from-step)
// and -redial D (one pool connection re-dialed every D, so a new replica receives connections within conns x D).
// usage: searchgen -addr 10.0.0.1:8082 -schedule "2000:60,4000:60" [-conns 32] [-workers 8] [-warmup 10] [-random] [-burst 1.5:1:2] [-redial 500ms] -out searchgen.jsonl
// build: cd hotelReservation && CGO_ENABLED=0 go build -mod=vendor -o searchgen ./cmd/searchgen
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"math"
	"math/rand"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	search "github.com/docc-lab/dsb_hd_counter/hotelReservation/services/search/proto"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

type step struct {
	rate float64
	secs float64
}

func parseSchedule(s string) []step {
	var out []step
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		kv := strings.SplitN(part, ":", 2)
		if len(kv) != 2 {
			fmt.Fprintln(os.Stderr, "bad schedule step:", part)
			os.Exit(2)
		}
		r, err1 := strconv.ParseFloat(kv[0], 64)
		d, err2 := strconv.ParseFloat(kv[1], 64)
		if err1 != nil || err2 != nil || r <= 0 || d <= 0 {
			fmt.Fprintln(os.Stderr, "bad schedule step:", part)
			os.Exit(2)
		}
		out = append(out, step{r, d})
	}
	return out
}

// burst is the square-wave modulation: peakX times the step's rate for on seconds out of every period, lowX for the rest, mean = the step's rate.
type burst struct {
	peakX, on, period, lowX float64
}

func parseBurst(s string) *burst {
	if s == "" {
		return nil
	}
	f := strings.Split(s, ":")
	if len(f) != 3 {
		fmt.Fprintln(os.Stderr, "bad -burst (want PEAKX:ON_S:PERIOD_S):", s)
		os.Exit(2)
	}
	px, e1 := strconv.ParseFloat(f[0], 64)
	on, e2 := strconv.ParseFloat(f[1], 64)
	per, e3 := strconv.ParseFloat(f[2], 64)
	if e1 != nil || e2 != nil || e3 != nil || px <= 1 || on <= 0 || per <= on || px*on > per {
		fmt.Fprintln(os.Stderr, "bad -burst: need PEAKX > 1, 0 < ON_S < PERIOD_S, PEAKX x ON_S <= PERIOD_S:", s)
		os.Exit(2)
	}
	return &burst{peakX: px, on: on, period: per, lowX: (1 - px*on/per) / (1 - on/per)}
}

// factor is the rate multiplier at time t since the burst's start, and whether a burst is on.
func (b *burst) factor(t float64) (float64, bool) {
	ph := math.Mod(t, b.period)
	if ph < b.on {
		return b.peakX, true
	}
	return b.lowX, false
}

type rec struct {
	arr, sent, done time.Time
	err             bool
}

// connSlot holds one pool connection; the redialer swaps it.
type connSlot struct {
	cc atomic.Pointer[grpc.ClientConn]
}

func dial(addr string) (*grpc.ClientConn, error) {
	return grpc.Dial(addr, grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithBlock(), grpc.WithTimeout(5*time.Second))
}

func main() {
	addr := flag.String("addr", "127.0.0.1:8082", "search service address (gRPC)")
	sched := flag.String("schedule", "1000:10", "rate:seconds,...")
	conns := flag.Int("conns", 32, "gRPC connections")
	workers := flag.Int("workers", 8, "concurrent requests per connection")
	warm := flag.Float64("warmup", 0, "seconds at the first step's rate before the schedule (not separated in the output)")
	lat := flag.Float64("lat", 38.0, "latitude (fixed params)")
	lon := flag.Float64("lon", -122.1, "longitude (fixed params)")
	inDate := flag.String("in", "2015-04-10", "inDate (fixed params)")
	outDate := flag.String("out-date", "2015-04-12", "outDate (fixed params)")
	randomP := flag.Bool("random", false, "the lua mix's random content per request (dates 9-23 / +1..24, lat 38.0235 +- 0.2405, lon -122.095 +- 0.1625) instead of the fixed params")
	poisson := flag.Bool("poisson", true, "Poisson arrivals (false = deterministic spacing)")
	timeout := flag.Duration("timeout", 10*time.Second, "per-request timeout")
	burstSpec := flag.String("burst", "", "PEAKX:ON_S:PERIOD_S square-wave bursts with the step's rate as the mean (L4 intrinsic tail)")
	burstFrom := flag.Int("burst-from-step", 1, "the schedule step (0-based, warmup excluded) from which -burst applies")
	redial := flag.Duration("redial", 0, "re-dial one pool connection every this interval (0 = never); replicas receive new connections within conns x interval")
	outp := flag.String("out", "recgen.jsonl", "output (JSON lines, one per second)")
	flag.Parse()
	steps := parseSchedule(*sched)
	bst := parseBurst(*burstSpec)
	warmSteps := 0
	if *warm > 0 && len(steps) > 0 {
		steps = append([]step{{steps[0].rate, *warm}}, steps...)
		warmSteps = 1
	}
	out, err := os.Create(*outp)
	if err != nil {
		panic(err)
	}
	w := bufio.NewWriter(out)
	defer func() { w.Flush(); out.Close() }()

	queue := make(chan time.Time, 1<<20)
	results := make(chan rec, 1<<16)
	type stepEv struct {
		idx       int
		rate, dur float64
		burst     string
	}
	stepCh := make(chan stepEv, 64)
	var doneTotal int64
	var wg sync.WaitGroup
	var sentTotal int64
	var burstOn atomic.Int32
	var redials int64
	fixed := &search.NearbyRequest{Lat: float32(*lat), Lon: float32(*lon), InDate: *inDate, OutDate: *outDate}
	day := func(d int) string {
		if d <= 9 {
			return fmt.Sprintf("2015-04-0%d", d)
		}
		return fmt.Sprintf("2015-04-%d", d)
	}
	var reqMu sync.Mutex
	reqRng := rand.New(rand.NewSource(7))
	nextReq := func() *search.NearbyRequest { // the lua's search_hotel draw (one per request) or the fixed content
		if !*randomP {
			return fixed
		}
		reqMu.Lock()
		in := 9 + reqRng.Intn(15)
		out := in + 1 + reqRng.Intn(24-in)
		la := 38.0235 + (float64(reqRng.Intn(482))-240.5)/1000.0
		lo := -122.095 + (float64(reqRng.Intn(326))-157.0)/1000.0
		reqMu.Unlock()
		return &search.NearbyRequest{Lat: float32(la), Lon: float32(lo), InDate: day(in), OutDate: day(out)}
	}
	slots := make([]*connSlot, *conns)
	for i := 0; i < *conns; i++ {
		cc, err := dial(*addr)
		if err != nil {
			fmt.Fprintln(os.Stderr, "dial:", err)
			os.Exit(1)
		}
		slots[i] = &connSlot{}
		slots[i].cc.Store(cc)
		for k := 0; k < *workers; k++ {
			wg.Add(1)
			go func(s *connSlot) {
				defer wg.Done()
				for arr := range queue {
					sent := time.Now()
					atomic.AddInt64(&sentTotal, 1)
					ctx, cancel := context.WithTimeout(context.Background(), *timeout)
					_, err := search.NewSearchClient(s.cc.Load()).Nearby(ctx, nextReq())
					cancel()
					results <- rec{arr: arr, sent: sent, done: time.Now(), err: err != nil}
				}
			}(slots[i])
		}
	}
	// the redialer: every interval the next connection is dialed anew and swapped in; the old one closes 2 s later (in-flight calls finish)
	redialStop := make(chan struct{})
	var redialWG sync.WaitGroup
	if *redial > 0 {
		redialWG.Add(1)
		go func() {
			defer redialWG.Done()
			tk := time.NewTicker(*redial)
			defer tk.Stop()
			i := 0
			for {
				select {
				case <-redialStop:
					return
				case <-tk.C:
					cc, err := dial(*addr)
					if err != nil {
						continue
					}
					old := slots[i%len(slots)].cc.Swap(cc)
					atomic.AddInt64(&redials, 1)
					i++
					go func(o *grpc.ClientConn) { time.Sleep(2 * time.Second); o.Close() }(old)
				}
			}
		}()
	}
	// the collector: one JSON line per second in wlgen's format (latencies in ns), ugen's keys beside them; a step event per schedule step
	var collWG sync.WaitGroup
	collWG.Add(1)
	go func() {
		defer collWG.Done()
		enc := json.NewEncoder(w)
		var lat []float64
		var done, errs int
		curStep, curRate := -1, 0.0
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		flush := func(t time.Time) {
			sort.Float64s(lat)
			q := func(a []float64, p float64) int64 {
				if len(a) == 0 {
					return 0
				}
				return int64(a[int(p*float64(len(a)-1))])
			}
			var mean int64
			if len(lat) > 0 {
				s := 0.0
				for _, v := range lat {
					s += v
				}
				mean = int64(s / float64(len(lat)))
			}
			sent := atomic.LoadInt64(&sentTotal)
			r := map[string]interface{}{"t": t.UnixMilli(), "step": curStep, "mix": 0, "rate": curRate, "sent": sent, "done": done, "err": errs,
				"inflight": sent - atomic.LoadInt64(&doneTotal), "backlog": len(queue),
				"all":        []int64{int64(len(lat)), q(lat, .5), q(lat, .9), q(lat, .99), mean},
				"lat_p50_us": q(lat, .5) / 1000, "lat_p99_us": q(lat, .99) / 1000}
			if bst != nil {
				r["burst"] = 0.0
				if burstOn.Load() == 1 {
					r["burst"] = bst.peakX
				}
			}
			if *redial > 0 {
				r["redials"] = atomic.LoadInt64(&redials)
			}
			enc.Encode(r)
			w.Flush()
			lat, done, errs = lat[:0], 0, 0
		}
		for {
			select {
			case ev := <-stepCh:
				curStep, curRate = ev.idx, ev.rate
				e := map[string]interface{}{"event": "step", "t": time.Now().UnixMilli(), "step": ev.idx, "rate": ev.rate, "dur_s": ev.dur}
				if ev.burst != "" {
					e["burst"] = ev.burst
				}
				enc.Encode(e)
			case r, ok := <-results:
				if !ok {
					flush(time.Now())
					return
				}
				done++
				atomic.AddInt64(&doneTotal, 1)
				if r.err {
					errs++
				}
				lat = append(lat, float64(r.done.Sub(r.arr).Nanoseconds()))
			case t := <-tick.C:
				flush(t)
			}
		}
	}()
	// the arrival process
	rng := rand.New(rand.NewSource(time.Now().UnixNano()))
	for i, st := range steps {
		bursty := bst != nil && i-warmSteps >= *burstFrom
		ev := stepEv{i, st.rate, st.secs, ""}
		if bursty {
			ev.burst = *burstSpec
		}
		stepCh <- ev
		start := time.Now()
		end := start.Add(time.Duration(st.secs * float64(time.Second)))
		next := start
		for time.Now().Before(end) {
			now := time.Now()
			if now.Before(next) {
				time.Sleep(next.Sub(now))
				now = time.Now()
			}
			select {
			case queue <- now:
			default: // the pool is saturated: the arrival is dropped (counted by the gap between sent and the schedule)
			}
			rate := st.rate
			if bursty {
				f, on := bst.factor(now.Sub(start).Seconds())
				rate *= f
				if on {
					burstOn.Store(1)
				} else {
					burstOn.Store(0)
				}
			}
			gap := time.Duration(float64(time.Second) / rate)
			if *poisson {
				next = next.Add(time.Duration(-math.Log(1-rng.Float64()) * float64(gap)))
			} else {
				next = next.Add(gap)
			}
		}
		burstOn.Store(0)
	}
	close(queue)
	wg.Wait()
	close(redialStop)
	redialWG.Wait()
	close(results)
	collWG.Wait()
}
