package hongguo

import (
	"sync"
	"time"
)

const (
	routeEmptyCooldownBase = 30 * time.Second
	routeEmptyCooldownMax  = 5 * time.Minute
)

type routeHealthEntry struct {
	lastSuccess      time.Time
	blockedUntil     time.Time
	consecutiveEmpty int
}

var (
	routeHealthMu sync.Mutex
	routeHealth   = map[string]*routeHealthEntry{}
	routeClock    = time.Now
)

func resetRouteHealth() {
	routeHealthMu.Lock()
	routeHealth = map[string]*routeHealthEntry{}
	routeHealthMu.Unlock()
}

func recordRouteSuccess(route string) {
	if route == "" {
		return
	}
	now := routeClock()
	routeHealthMu.Lock()
	e := routeHealth[route]
	if e == nil {
		e = &routeHealthEntry{}
		routeHealth[route] = e
	}
	e.lastSuccess = now
	e.blockedUntil = time.Time{}
	e.consecutiveEmpty = 0
	routeHealthMu.Unlock()
}

func recordRouteEmpty(route string) {
	if route == "" {
		return
	}
	now := routeClock()
	routeHealthMu.Lock()
	e := routeHealth[route]
	if e == nil {
		e = &routeHealthEntry{}
		routeHealth[route] = e
	}
	e.consecutiveEmpty++
	cooldown := routeEmptyCooldownBase
	for i := 1; i < e.consecutiveEmpty && cooldown < routeEmptyCooldownMax; i++ {
		cooldown *= 2
	}
	if cooldown > routeEmptyCooldownMax {
		cooldown = routeEmptyCooldownMax
	}
	e.blockedUntil = now.Add(cooldown)
	routeHealthMu.Unlock()
}

func isRouteBlocked(route string) bool {
	if route == "" {
		return false
	}
	now := routeClock()
	routeHealthMu.Lock()
	defer routeHealthMu.Unlock()
	e := routeHealth[route]
	return e != nil && now.Before(e.blockedUntil)
}

// selectActiveRoutes filters configured routes against the circuit breaker.
// Healthy routes preserve their configured order (with the most recently
// successful route promoted if the primary is cooling down). When every
// configured route is cooling down, only the single earliest-expiring route is
// returned as a bounded foreground probe so repeated retries never storm the
// gateway.
func selectActiveRoutes(configured []string) []string {
	if len(configured) == 0 {
		return nil
	}
	now := routeClock()
	routeHealthMu.Lock()
	defer routeHealthMu.Unlock()

	var available []string
	var bestProbe string
	var earliestUnlock time.Time
	for _, r := range configured {
		e := routeHealth[r]
		if e == nil || !now.Before(e.blockedUntil) {
			available = append(available, r)
			continue
		}
		if bestProbe == "" || e.blockedUntil.Before(earliestUnlock) {
			bestProbe = r
			earliestUnlock = e.blockedUntil
		}
	}
	if len(available) > 0 {
		return available
	}
	if bestProbe != "" {
		return []string{bestProbe}
	}
	return append([]string(nil), configured...)
}
