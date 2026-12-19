/*
Copyright 2026 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package volumehealth

import (
	"strings"
	"testing"
	"time"
)

var testCfg = Config{
	SampleInterval:      30 * time.Second,
	StallThreshold:      2 * time.Minute,
	ProxyRecoveryWindow: time.Minute,
}

const mp = "/mnt/a"

// sim drives a Tracker for one mount with a fake clock.
type sim struct {
	t   *testing.T
	tr  *Tracker
	now time.Time
	c   Counters
}

func newSim(t *testing.T, c Counters) *sim {
	c.MountPoint = mp
	s := &sim{t: t, tr: NewTracker(testCfg), now: time.Unix(1_000_000, 0), c: c}
	s.tr.Update(s.now, map[string]Counters{mp: s.c})
	return s
}

// step advances the clock by one interval, applies f to the counters and
// returns the verdict.
func (s *sim) step(f func(c *Counters)) Verdict {
	s.now = s.now.Add(testCfg.SampleInterval)
	s.c.Age += uint64(testCfg.SampleInterval / time.Second)
	if f != nil {
		f(&s.c)
	}
	s.tr.Update(s.now, map[string]Counters{mp: s.c})
	return s.tr.Verdicts()[mp]
}

func (s *sim) expect(v Verdict, h Health, msg string) {
	s.t.Helper()
	if v.Health != h || !strings.Contains(v.Message, msg) {
		s.t.Fatalf("got %s %q, want %s containing %q", v.Health, v.Message, h, msg)
	}
}

func busy(c *Counters)  { c.Attempts += 10; c.Replies += 10; c.Completed += 10 }
func stuck(c *Counters) { c.Attempts++ }
func beat(c *Counters)  { c.Attempts++; c.Replies++; c.Completed++ }

func v41() Counters {
	return Counters{Age: 100, HeartbeatExpected: true, HasLease: true, LeaseTime: 90 * time.Second}
}

func TestBaselineIsUnknown(t *testing.T) {
	s := newSim(t, v41())
	s.expect(s.tr.Verdicts()[mp], Unknown, "first sample")
}

func TestBusyMountIsHealthy(t *testing.T) {
	s := newSim(t, v41())
	for i := 0; i < 20; i++ {
		s.expect(s.step(busy), Healthy, "")
	}
}

func TestSlowButProgressingIsHealthy(t *testing.T) {
	s := newSim(t, v41())
	// Requests keep being sent; one completes every 90s. Never stalled 2m.
	for i := 1; i <= 20; i++ {
		v := s.step(func(c *Counters) {
			c.Attempts += 5
			if i%3 == 0 {
				c.Replies++
				c.Completed++
			}
		})
		if i >= 3 && v.Health != Healthy {
			t.Fatalf("step %d: %s %q", i, v.Health, v.Message)
		}
	}
}

func TestBusyButStuck(t *testing.T) {
	s := newSim(t, v41())
	s.expect(s.step(busy), Healthy, "")
	s.expect(s.step(stuck), Healthy, "") // 30s
	s.expect(s.step(stuck), Healthy, "") // 60s
	s.expect(s.step(stuck), Healthy, "") // 90s
	s.expect(s.step(stuck), Abnormal, "requests were sent but none completed and no replies arrived for 2m0s")
	// Recovery: one reply is progress again.
	s.expect(s.step(func(c *Counters) { c.Replies++ }), Healthy, "")
}

func TestStuckWithoutHeartbeatIsDetected(t *testing.T) {
	s := newSim(t, Counters{Age: 5}) // NFSv3: no keep-alive
	s.step(busy)
	for i := 0; i < 3; i++ {
		s.step(stuck)
	}
	s.expect(s.step(stuck), Abnormal, "none completed")
}

func TestIdleWithHeartbeatIsHealthy(t *testing.T) {
	s := newSim(t, v41())
	// Renewal every 60s (2/3 of a 90s lease).
	for i := 1; i <= 20; i++ {
		f := func(c *Counters) {}
		if i%2 == 0 {
			f = beat
		}
		v := s.step(f)
		if i >= 2 && v.Health != Healthy {
			t.Fatalf("step %d: %s %q", i, v.Health, v.Message)
		}
	}
}

func TestIdleHeartbeatStops(t *testing.T) {
	s := newSim(t, v41())
	s.expect(s.step(beat), Healthy, "")
	// Nothing sent, nothing completed: window is max(2m, 2x90s) = 3m.
	for i := 1; i < 6; i++ {
		s.expect(s.step(nil), Healthy, "")
	}
	s.c.LeaseExpired = 0
	v := s.step(func(c *Counters) { c.LeaseExpired = 45 * time.Second })
	s.expect(v, Abnormal, "no requests completed for 3m0s")
	s.expect(v, Abnormal, "lease_expired=45s")
}

func TestLongLeaseWidensIdleWindow(t *testing.T) {
	c := v41()
	c.LeaseTime = 300 * time.Second
	s := newSim(t, c)
	s.step(beat)
	// 2 x 300s = 10m = 20 intervals.
	for i := 1; i < 20; i++ {
		s.expect(s.step(nil), Healthy, "")
	}
	s.expect(s.step(nil), Abnormal, "10m0s")
}

func TestIdleWithoutHeartbeatIsUnknown(t *testing.T) {
	s := newSim(t, Counters{Age: 5, HasLease: true, LeaseTime: 90 * time.Second}) // v4.0
	s.expect(s.step(busy), Healthy, "")
	for i := 0; i < 3; i++ {
		s.step(nil)
	}
	for i := 0; i < 20; i++ {
		s.expect(s.step(nil), Unknown, "no keep-alive")
	}
}

func TestRemountResetsBaseline(t *testing.T) {
	s := newSim(t, v41())
	s.step(busy)
	for i := 0; i < 4; i++ {
		s.step(stuck)
	}
	s.expect(s.tr.Verdicts()[mp], Abnormal, "")
	// Same path, new mount: age and counters restart.
	s.expect(s.step(func(c *Counters) { c.Age = 1; c.Attempts, c.Replies, c.Completed = 1, 1, 1 }), Unknown, "first sample")
	s.expect(s.step(busy), Healthy, "")
}

func TestCounterGoingDownIsRemount(t *testing.T) {
	s := newSim(t, v41())
	s.step(busy)
	s.expect(s.step(func(c *Counters) { c.Completed-- }), Unknown, "first sample")
}

func TestProxyDownAndBack(t *testing.T) {
	s := newSim(t, v41())
	s.step(busy)
	down := func(c *Counters) {
		busy(c)
		c.Proxy, c.ProxyDetail = ProxyDown, "TLS proxy pid 7 (port 20049) is not running"
	}
	s.expect(s.step(down), Healthy, "") // down 0s
	s.expect(s.step(down), Healthy, "") // down 30s
	s.expect(s.step(down), Abnormal, "TLS proxy down for 1m0s: TLS proxy pid 7")
	// Unknown proxy state neither clears nor starts the window.
	s.expect(s.step(func(c *Counters) { busy(c); c.Proxy = ProxyUnknown }), Abnormal, "TLS proxy down")
	s.expect(s.step(func(c *Counters) { busy(c); c.Proxy, c.ProxyDetail = ProxyRunning, "" }), Healthy, "")
}

func TestProxyRestartedWithinWindow(t *testing.T) {
	s := newSim(t, v41())
	s.step(busy)
	s.step(func(c *Counters) { busy(c); c.Proxy = ProxyDown })
	s.step(func(c *Counters) { busy(c); c.Proxy = ProxyDown })
	s.expect(s.step(func(c *Counters) { busy(c); c.Proxy = ProxyRunning }), Healthy, "")
	s.expect(s.step(func(c *Counters) { busy(c); c.Proxy = ProxyDown }), Healthy, "")
}

func TestMountGoneIsDropped(t *testing.T) {
	s := newSim(t, v41())
	s.tr.Update(s.now.Add(time.Second), map[string]Counters{})
	if _, ok := s.tr.Verdicts()[mp]; ok {
		t.Fatal("verdict kept for a mount that is gone")
	}
}

func TestConfigValidate(t *testing.T) {
	ok := testCfg
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]Config{
		"zero interval": {0, time.Minute, time.Minute},
		"short stall":   {30 * time.Second, 59 * time.Second, time.Minute},
		"zero proxy":    {30 * time.Second, time.Minute, 0},
	} {
		if err := c.Validate(); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}
