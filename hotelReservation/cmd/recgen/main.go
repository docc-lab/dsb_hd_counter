// recgen: a direct gRPC load generator for the HotelReservation recommendation service (Phase L, Nov 29 2026).
// It drives GetRecommendations straight at the service — not through the frontend, whose path on the sm110p's node-2 passed only
// 16-25 % of the offered rate (RESULTS-J 11.1 (3b)) — with Poisson arrivals at the scheduled rate over a pool of gRPC connections, and
// writes wlgen's per-second record (t, step, mix, rate, sent, done, err, inflight, all=[n,p50,p90,p99,mean] ns; plus ugen's lat_p50_us /
// lat_p99_us / backlog) and wlgen's step events, so served_rec, the J3 sweep and jc_alpha read it unchanged; the arrivals-equals-offered check
// and served_of() read it unchanged.
// Phase L4 additions: -burst PEAKX:ON_S:PERIOD_S modulates a step's rate as a square wave with the step's rate as its MEAN (PEAKX x rate for
// ON_S, then (1 - PEAKX ON/PERIOD) / (1 - ON/PERIOD) x rate for the rest of the period), from the schedule step -burst-from-step on (the
// intrinsic-tail scenario: bursty arrivals at a mean below the limit; the record keeps the mean in "rate" and carries "burst" = PEAKX while
// a burst is on); -redial D re-dials one connection of the pool every D (round robin), so endpoints that appear (a replica) receive new
// connections within conns x D (the replication arm).
// usage: recgen -addr 10.0.0.1:8085 -schedule "10000:60,12000:60" [-conns 32] [-workers 8] [-warmup 10] [-require dis] [-lat 38.0] [-lon -122.1]
//        [-burst 1.5:1:2 -burst-from-step 1] [-redial 500ms] -out recgen.jsonl
// build: cd hotelReservation && CGO_ENABLED=0 go build -mod=vendor -o recgen ./cmd/recgen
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

	recommendation "github.com/docc-lab/dsb_hd_counter/hotelReservation/services/recommendation/proto"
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
	addr := flag.String("addr", "127.0.0.1:8085", "recommendation service address (gRPC)")
	sched := flag.String("schedule", "1000:10", "rate:seconds,...")
	conns := flag.Int("conns", 32, "gRPC connections")
	workers := flag.Int("workers", 8, "concurrent requests per connection")
	warm := flag.Float64("warmup", 0, "seconds at the first step's rate before the schedule (not separated in the output)")
	require := flag.String("require", "dis", "requirement: dis | rate | price")
	lat := flag.Float64("lat", 38.0, "latitude")
	lon := flag.Float64("lon", -122.1, "longitude")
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
	req := &recommendation.Request{Require: *require, Lat: *lat, Lon: *lon}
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
					_, err := recommendation.NewRecommendationClient(s.cc.Load()).GetRecommendations(ctx, req)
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
