package catalog

import (
	"fmt"
	"sync"
	"time"

	"github.com/scaleway/scaleway-sdk-go/scw"
	"k8s.io/utils/clock"
)

const (
	OfferingTTL = 3 * time.Minute
	QuotaTTL    = 30 * time.Minute
)

type mark struct {
	instanceType string
	zone         scw.Zone
}

type Unavailable struct {
	clock clock.PassiveClock
	mu    sync.Mutex
	until map[mark]time.Time
}

func NewUnavailable(clk clock.PassiveClock) *Unavailable {
	return &Unavailable{clock: clk, until: map[mark]time.Time{}}
}

func (u *Unavailable) MarkOffering(instanceType string, zone scw.Zone) error {
	if zone == "" {
		return fmt.Errorf("%w: %s", ErrNoZone, instanceType)
	}
	u.mark(mark{instanceType: instanceType, zone: zone}, OfferingTTL)
	return nil
}

func (u *Unavailable) MarkType(instanceType string, ttl time.Duration) {
	u.mark(mark{instanceType: instanceType}, ttl)
}

func (u *Unavailable) IsUnavailable(instanceType string, zone scw.Zone) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.sweep(u.clock.Now())
	_, offering := u.until[mark{instanceType: instanceType, zone: zone}]
	_, whole := u.until[mark{instanceType: instanceType}]
	return offering || whole
}

func (u *Unavailable) Len() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.until)
}

func (u *Unavailable) mark(m mark, ttl time.Duration) {
	u.mu.Lock()
	defer u.mu.Unlock()
	now := u.clock.Now()
	u.sweep(now)
	if end := now.Add(ttl); end.After(u.until[m]) {
		u.until[m] = end
	}
}

func (u *Unavailable) sweep(now time.Time) {
	for m, end := range u.until {
		if !now.Before(end) {
			delete(u.until, m)
		}
	}
}
