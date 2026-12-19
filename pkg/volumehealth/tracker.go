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
	"errors"
	"fmt"
	"time"

	"k8s.io/klog/v2"
)

// Health is the verdict for one mount.
type Health int

const (
	// Unknown: not enough information. Reported as not abnormal.
	Unknown Health = iota
	Healthy
	Abnormal
)

func (h Health) String() string {
	switch h {
	case Unknown:
		return "unknown"
	case Healthy:
		return "healthy"
	case Abnormal:
		return "abnormal"
	}
	return fmt.Sprintf("Health(%d)", int(h))
}

// Verdict is the latest judgement for one mount.
type Verdict struct {
	Health  Health
	Message string
}

const (
	DefaultSampleInterval      = 30 * time.Second
	DefaultStallThreshold      = 2 * time.Minute
	DefaultProxyRecoveryWindow = time.Minute
)

// Config holds the tunables of the check.
type Config struct {
	// SampleInterval is how often the monitor reads its source.
	SampleInterval time.Duration
	// StallThreshold is how long requests may go unanswered before a busy
	// mount is abnormal. It is also the lower bound of the idle window.
	StallThreshold time.Duration
	// ProxyRecoveryWindow is how long a TLS proxy may be down before the
	// mount is abnormal.
	ProxyRecoveryWindow time.Duration
}

func (c Config) Validate() error {
	if c.SampleInterval <= 0 {
		return errors.New("volume-health-sample-interval must be positive")
	}
	if c.StallThreshold < 2*c.SampleInterval {
		return fmt.Errorf("volume-health-stall-threshold (%s) must be at least twice volume-health-sample-interval (%s)", c.StallThreshold, c.SampleInterval)
	}
	if c.ProxyRecoveryWindow <= 0 {
		return errors.New("volume-health-proxy-recovery-window must be positive")
	}
	return nil
}

type mountState struct {
	last Counters
	// baseline is true until the second sample of this mount.
	baseline bool
	// lastProgress is when Completed or Replies last went up, or the
	// baseline time if they have not since.
	lastProgress time.Time
	progressSeen bool
	// sentSinceProgress is true when Attempts went up after lastProgress.
	sentSinceProgress bool
	// proxyDownSince is when the proxy was first seen down; zero when it is not.
	proxyDownSince time.Time
	verdict        Verdict
}

// Tracker turns successive snapshots into per-mount verdicts. It judges
// progress, not latency: a slow mount that keeps completing requests is
// healthy, one that stops completing them is not. It is not safe for
// concurrent use.
type Tracker struct {
	cfg    Config
	mounts map[string]*mountState
}

func NewTracker(cfg Config) *Tracker {
	return &Tracker{cfg: cfg, mounts: map[string]*mountState{}}
}

// Update feeds one snapshot taken at now. Mounts missing from it are dropped.
func (t *Tracker) Update(now time.Time, snap map[string]Counters) {
	for mp := range t.mounts {
		if _, ok := snap[mp]; !ok {
			delete(t.mounts, mp)
		}
	}
	for mp, c := range snap {
		st, ok := t.mounts[mp]
		prevHealth := Unknown
		if ok {
			prevHealth = st.verdict.Health
		}
		if !ok || replaced(st.last, c) {
			st = &mountState{baseline: true, lastProgress: now}
			t.mounts[mp] = st
		} else {
			st.baseline = false
			prev := st.last
			switch {
			case c.Completed > prev.Completed || c.Replies > prev.Replies:
				st.lastProgress = now
				st.progressSeen = true
				st.sentSinceProgress = false
			case c.Attempts > prev.Attempts:
				st.sentSinceProgress = true
			}
		}
		st.last = c
		switch c.Proxy {
		case ProxyDown:
			if st.proxyDownSince.IsZero() {
				st.proxyDownSince = now
			}
		case ProxyRunning, ProxyNotUsed:
			st.proxyDownSince = time.Time{}
		}
		st.verdict = t.judge(now, st)
		if st.verdict.Health != prevHealth && (st.verdict.Health == Abnormal || prevHealth == Abnormal) {
			if st.verdict.Health == Abnormal {
				klog.Warningf("volume health: %s is abnormal: %s", mp, st.verdict.Message)
			} else {
				klog.Infof("volume health: %s is no longer abnormal (%s)", mp, st.verdict.Health)
			}
		}
	}
}

// Verdicts returns a copy of the current verdicts keyed by mount point.
func (t *Tracker) Verdicts() map[string]Verdict {
	out := make(map[string]Verdict, len(t.mounts))
	for mp, st := range t.mounts {
		out[mp] = st.verdict
	}
	return out
}

// replaced reports whether cur belongs to a new mount at the same path: its
// age or any cumulative counter went down.
func replaced(prev, cur Counters) bool {
	return cur.Age < prev.Age ||
		cur.Completed < prev.Completed ||
		cur.Replies < prev.Replies ||
		cur.Attempts < prev.Attempts
}

func (t *Tracker) idleWindow(c Counters) time.Duration {
	w := t.cfg.StallThreshold
	if c.HeartbeatExpected && 2*c.LeaseTime > w {
		w = 2 * c.LeaseTime
	}
	return w
}

func (t *Tracker) judge(now time.Time, st *mountState) Verdict {
	c := st.last
	if !st.proxyDownSince.IsZero() {
		if down := now.Sub(st.proxyDownSince); down >= t.cfg.ProxyRecoveryWindow {
			return Verdict{Abnormal, fmt.Sprintf("TLS proxy down for %s: %s", down.Round(time.Second), c.ProxyDetail)}
		}
	}
	if st.baseline {
		return Verdict{Unknown, "first sample of this mount; no baseline yet"}
	}
	since := now.Sub(st.lastProgress)
	if st.sentSinceProgress {
		if since >= t.cfg.StallThreshold {
			return Verdict{Abnormal, fmt.Sprintf("requests were sent but none completed and no replies arrived for %s", since.Round(time.Second))}
		}
		if st.progressSeen {
			return Verdict{Healthy, ""}
		}
		return Verdict{Unknown, "no progress observed yet"}
	}
	if c.HeartbeatExpected {
		w := t.idleWindow(c)
		if since >= w {
			msg := fmt.Sprintf("no requests completed for %s although the NFSv4.1 lease (%s) should be renewed while idle", since.Round(time.Second), c.LeaseTime)
			if c.HasLease {
				msg += fmt.Sprintf("; lease_expired=%ds", int64(c.LeaseExpired/time.Second))
			}
			return Verdict{Abnormal, msg}
		}
		if st.progressSeen {
			return Verdict{Healthy, ""}
		}
		return Verdict{Unknown, "no progress observed yet"}
	}
	if st.progressSeen && since < t.cfg.StallThreshold {
		return Verdict{Healthy, ""}
	}
	return Verdict{Unknown, "mount is idle and has no keep-alive; silence proves nothing"}
}
