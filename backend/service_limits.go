package backend

// What the download services still allow, for the queue screen: how much of
// arcod's allowance is used and when more is free, and how long zarz's pass or
// its refusal lasts. Kept on disk, so a restart does not ask a service that
// wanted to be left alone.

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	serviceLimitsFile = "service-limits.json"
	// What arcod's refusal says: "Hourly stream limit reached (120/hour)."
	arcodHourlyDefault = 120
	limitsKeepUses     = 24 * time.Hour
)

// ServiceLimits is what the queue screen shows. Times are Unix seconds, 0 when
// there is nothing to say.
type ServiceLimits struct {
	// Arcod: songs asked for by this Kazoo in the last hour and day. Other
	// Kazoos in the same home share the allowance but are not counted.
	HourUsed  int   `json:"hour_used"`
	HourLimit int   `json:"hour_limit"`
	DayUsed   int   `json:"day_used"`
	DayLimit  int   `json:"day_limit"` // 0: the service never named one
	FreesAt   int64 `json:"frees_at"`  // when the oldest song of this hour stops counting
	BlockedTo int64 `json:"blocked_to"`
	ArcodDown bool  `json:"arcod_down"` // blocked because it does not deliver

	// Zarz: until when its pass is good, or until when it wants no check.
	PassUntil    int64 `json:"pass_until"`
	RefusedUntil int64 `json:"refused_until"`
	PassRefused  bool  `json:"pass_refused"` // it refused a pass it had just given
}

type serviceLimitState struct {
	Uses        []int64 `json:"uses"`
	HourLimit   int     `json:"hour_limit,omitempty"`
	DayLimit    int     `json:"day_limit,omitempty"`
	BlockedToMs int64   `json:"blocked_to_ms,omitempty"`
	ArcodDown   bool    `json:"arcod_down,omitempty"`
	// Artists and labels arcod may not deliver, until when (arcod_health.go).
	BlockedOwners map[string]int64 `json:"blocked_owners,omitempty"`
	RefusedUntil  int64            `json:"refused_until,omitempty"`
	PassRefused   bool             `json:"pass_refused,omitempty"`
}

var (
	limitsMu     sync.Mutex
	limits       serviceLimitState
	limitsPass   int64
	limitsLoaded bool // nothing is written before the app loaded it
)

// LoadServiceLimits reads what was known when Kazoo last ran.
func LoadServiceLimits() {
	var saved serviceLimitState
	if dir, err := GetAppDir(); err == nil {
		data, err := os.ReadFile(filepath.Join(dir, serviceLimitsFile))
		if err == nil {
			err = json.Unmarshal(data, &saved)
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			Dbgf("Service limits not read: %v\n", err)
		}
	}
	limitsMu.Lock()
	limits, limitsLoaded = saved, true
	limitsMu.Unlock()
	if saved.BlockedToMs > time.Now().UnixMilli() {
		arcodLimitUntil.Store(saved.BlockedToMs)
	}
	zarzSession.mu.Lock()
	if until := time.Unix(saved.RefusedUntil, 0); time.Until(until) > 0 {
		zarzSession.refusedUntil, zarzSession.passRefused = until, saved.PassRefused
	}
	_, _ = zarzSession.loadLocked() // notes how long its pass lasts
	zarzSession.mu.Unlock()
}

func changeLimits(change func(*serviceLimitState)) {
	limitsMu.Lock()
	defer limitsMu.Unlock()
	change(&limits)
	if !limitsLoaded {
		return
	}
	dir, err := EnsureAppDir()
	if err != nil {
		return
	}
	data, err := json.Marshal(limits)
	if err != nil {
		return
	}
	path := filepath.Join(dir, serviceLimitsFile)
	if err := os.WriteFile(path+".tmp", data, 0o600); err == nil {
		err = os.Rename(path+".tmp", path)
		if err != nil {
			Dbgf("Service limits not saved: %v\n", err)
		}
	}
}

// noteArcodUse counts one song asked for.
func noteArcodUse(now time.Time) {
	changeLimits(func(l *serviceLimitState) {
		oldest := now.Add(-limitsKeepUses).Unix()
		kept := l.Uses[:0]
		for _, at := range l.Uses {
			if at > oldest {
				kept = append(kept, at)
			}
		}
		l.Uses = append(kept, now.Unix())
	})
}

var reArcodLimit = regexp.MustCompile(`(?i)\((\d+)\s*/\s*(hour|day)\)`)

// noteArcodLimit records a refusal and returns how long to leave arcod alone.
func noteArcodLimit(header http.Header, body []byte, now time.Time) time.Duration {
	text := string(body)
	named := reArcodLimit.FindStringSubmatch(text)
	daily := strings.Contains(strings.ToLower(text), "daily") || named != nil && strings.EqualFold(named[2], "day")
	pause, longest := arcodLimitPause, time.Hour
	if daily {
		pause, longest = time.Hour, 24*time.Hour
	}
	if secs := retryAfterSeconds(header); secs > 0 {
		pause = min(time.Duration(secs)*time.Second, longest)
	}
	until := now.Add(pause)
	arcodLimitUntil.Store(until.UnixMilli())
	changeLimits(func(l *serviceLimitState) {
		l.BlockedToMs, l.ArcodDown = until.UnixMilli(), false
		// A refused request does not count.
		if n := len(l.Uses); n > 0 {
			l.Uses = l.Uses[:n-1]
		}
		if named != nil {
			n, _ := strconv.Atoi(named[1])
			if daily {
				l.DayLimit = n
			} else {
				l.HourLimit = n
			}
		}
	})
	Notef("arcod's limit is reached (daily: %v), next try in %v", daily, pause.Round(time.Second))
	return pause
}

// notePass and noteRefusal keep the zarz lines up to date. Only that session
// is shown.
func (s *signedSession) notePass(record *signedSessionRecord) {
	if s.cfg.name != "zarz" {
		return
	}
	until := int64(0)
	if s.usable(record, time.Now()) {
		if at, ok := parseSessionExpiry(record.ExpiresAt); ok {
			until = at.Unix()
		}
	}
	limitsMu.Lock()
	limitsPass = until
	limitsMu.Unlock()
}

func (s *signedSession) noteRefusal() {
	if s.cfg.name != "zarz" {
		return
	}
	until, passRefused := s.refusedUntil.Unix(), s.passRefused
	changeLimits(func(l *serviceLimitState) { l.RefusedUntil, l.PassRefused = until, passRefused })
}

// checksRefused reports whether the check service wants to be left alone.
func checksRefused(nowMs int64) bool {
	limitsMu.Lock()
	defer limitsMu.Unlock()
	return limits.RefusedUntil*1000 > nowMs
}

// GetServiceLimits is what the services allow now.
func GetServiceLimits(now time.Time) ServiceLimits {
	limitsMu.Lock()
	defer limitsMu.Unlock()
	out := ServiceLimits{HourLimit: limits.HourLimit, DayLimit: limits.DayLimit}
	if out.HourLimit == 0 {
		out.HourLimit = arcodHourlyDefault
	}
	hourAgo, dayAgo := now.Add(-time.Hour).Unix(), now.Add(-limitsKeepUses).Unix()
	for _, at := range limits.Uses {
		if at > dayAgo {
			out.DayUsed++
		}
		if at > hourAgo {
			if out.HourUsed == 0 {
				out.FreesAt = at + int64(time.Hour/time.Second)
			}
			out.HourUsed++
		}
	}
	if until := arcodLimitUntil.Load(); until > now.UnixMilli() {
		out.BlockedTo, out.ArcodDown = (until+999)/1000, limits.ArcodDown
	}
	if limitsPass > now.Unix() {
		out.PassUntil = limitsPass
	} else if limits.RefusedUntil > now.Unix() {
		out.RefusedUntil, out.PassRefused = limits.RefusedUntil, limits.PassRefused
	}
	return out
}
