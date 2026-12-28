package kapsule

import (
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/clock"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
)

func failing(b *brakes, from, to int) {
	for n := from; n < to; n++ {
		b.fail(&karpv1.NodeClaim{ObjectMeta: metav1.ObjectMeta{UID: types.UID(fmt.Sprint(n)), CreationTimestamp: metav1.Now()}}, "bad", longestPause)
		time.Sleep(time.Second)
	}
}

func TestAPauseGrowsUpToItsLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBrakes(clock.RealClock{})
		failing(b, 0, 2)
		for n, want := range []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 15 * time.Minute, 15 * time.Minute} {
			start := time.Now()
			failing(b, 2+n, 3+n)
			time.Sleep(want - time.Since(start) - time.Millisecond)
			if _, paused := b.on(""); !paused {
				t.Fatalf("round %d ended before %s", n, want)
			}
			time.Sleep(2 * time.Millisecond)
			if _, paused := b.on(""); paused {
				t.Fatalf("round %d is longer than %s", n, want)
			}
		}
	})
}

func TestAGoodNodeLiftsOnlyThePauseOfBadServers(t *testing.T) {
	for name, tc := range map[string]struct {
		bad  bool
		hold time.Duration
		want bool
	}{
		"bad servers":                    {bad: true, want: false},
		"quota":                          {hold: time.Hour, want: true},
		"bad servers and a shorter hold": {bad: true, hold: time.Second, want: false},
		"bad servers and a longer hold":  {bad: true, hold: time.Hour, want: true},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				b := newBrakes(clock.RealClock{})
				if tc.bad {
					failing(b, 0, 3)
				}
				if tc.hold > 0 {
					b.hold("", tc.hold, "held")
				}
				time.Sleep(time.Millisecond)
				b.works(time.Now(), "")
				if _, paused := b.on(""); paused != tc.want {
					t.Errorf("paused = %t, want %t", paused, tc.want)
				}
			})
		})
	}
}

func TestOldWaitsAreForgotten(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := NewProvider(Config{Clock: clock.RealClock{}})
		p.lasting("used")
		for n := range 100 {
			p.lasting(fmt.Sprint(n))
			time.Sleep(5 * time.Minute)
			p.lasting("used")
		}
		if got := p.lasting("used"); got != 500*time.Minute {
			t.Errorf("a wait that is still used lasts %s, want 500 minutes", got)
		}
		if len(p.since) > 20 {
			t.Errorf("%d waits are kept", len(p.since))
		}
	})
}
