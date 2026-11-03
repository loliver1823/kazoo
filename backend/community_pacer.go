package backend

// Request pacing for the community API.
//
// The download-URL endpoint meters us: the Retry-After it returns on a 429 is
// the meter period minus however long we have been away. Measured across 87
// downloads, the correlation between "time since our last accepted request"
// and "seconds we are told to wait" is -0.98 with a slope of -1.00 — the two
// always sum to the same period. Nothing about that is fixable from this
// side: it is the server's throughput budget, and prefetching or pipelining
// would not beat it.
//
// What is fixable is how we meet it. Firing a request we can predict will be
// refused spends one extra call on someone else's server per track, logs a
// "transient error" for something that is neither transient nor an error,
// and leaves the UI with an unexplained stall. So: learn the period from the
// refusals we do get, then wait it out before asking.
//
// Learning only ever happens from a real 429, and the existing retry stays
// as the backstop — if the estimate is low we recover exactly as before.

import (
	"sync"
	"time"
)

const (
	// Guard against arriving a hair early and being refused anyway.
	communityPaceGuard = 500 * time.Millisecond
	// A meter period longer than this is not a meter, it is a break; leave
	// those to the 503 cooldown path rather than silently stalling downloads.
	communityPaceMaxInterval = 5 * time.Minute
)

type servicePace struct {
	interval time.Duration // learned meter period; zero until a 429 teaches us
	accepted time.Time     // when the last non-refused request went out
}

var (
	communityPaceMu sync.Mutex
	communityPace   = map[string]*servicePace{}
)

func paceFor(service string) *servicePace {
	p := communityPace[service]
	if p == nil {
		p = &servicePace{}
		communityPace[service] = p
	}
	return p
}

// communityPaceDelay is how long to hold off before the next request to a
// service. Zero when nothing has been learned yet, so a fresh session and an
// unmetered server both run at full speed.
func communityPaceDelay(service string) time.Duration {
	communityPaceMu.Lock()
	defer communityPaceMu.Unlock()
	p := paceFor(service)
	if p.interval <= 0 || p.accepted.IsZero() {
		return 0
	}
	if remaining := p.interval - time.Since(p.accepted); remaining > 0 {
		return remaining
	}
	return 0
}

// noteCommunityAccepted records a request the server did not refuse. The
// meter runs from here.
func noteCommunityAccepted(service string) {
	communityPaceMu.Lock()
	defer communityPaceMu.Unlock()
	paceFor(service).accepted = time.Now()
}

// noteCommunityRefused learns the meter period from a refusal: however long
// we had been away, plus however long we are told to keep waiting.
func noteCommunityRefused(service string, retryAfter time.Duration) {
	if retryAfter <= 0 {
		return
	}
	communityPaceMu.Lock()
	defer communityPaceMu.Unlock()
	p := paceFor(service)
	away := time.Duration(0)
	if !p.accepted.IsZero() {
		away = time.Since(p.accepted)
	}
	interval := away + retryAfter + communityPaceGuard
	if interval <= 0 || interval > communityPaceMaxInterval {
		return
	}
	p.interval = interval
	Dbgf("%s community API meters ~%.0fs between downloads; pacing to it\n",
		service, interval.Seconds())
}

// resetCommunityPace forgets what was learned. A new session gets its own
// budget, so carrying the old period over would stall it for no reason.
func resetCommunityPace() {
	communityPaceMu.Lock()
	defer communityPaceMu.Unlock()
	communityPace = map[string]*servicePace{}
}

// resetCommunityPaceFor forgets what was learned about some services only,
// for a session that meters just those.
func resetCommunityPaceFor(services ...string) {
	communityPaceMu.Lock()
	defer communityPaceMu.Unlock()
	for _, service := range services {
		delete(communityPace, service)
	}
}

// CommunityPaceSeconds reports the current wait for a service so the UI can
// show a real countdown instead of an unexplained pause.
func CommunityPaceSeconds(service string) float64 {
	return communityPaceDelay(service).Seconds()
}
