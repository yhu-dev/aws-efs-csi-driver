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
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"time"

	"k8s.io/klog/v2"
)

// staleIntervals is how many sample intervals without a successful sample
// make every answer unknown.
const staleIntervals = 3

// Condition is the answer for one volume, in the shape of CSI VolumeCondition.
type Condition struct {
	Abnormal bool
	Message  string
}

// Checker answers health queries for volume paths. Check must not block on
// the file system.
type Checker interface {
	Check(volumePath string) Condition
}

// Monitor samples a Source in the background and answers Check from the
// latest verdicts.
type Monitor struct {
	source   Source
	interval time.Duration
	now      func() time.Time

	mu          sync.RWMutex
	tracker     *Tracker
	verdicts    map[string]Verdict
	lastSuccess time.Time
	lastErr     error
}

func NewMonitor(source Source, cfg Config) *Monitor {
	return &Monitor{
		source:   source,
		interval: cfg.SampleInterval,
		now:      time.Now,
		tracker:  NewTracker(cfg),
		verdicts: map[string]Verdict{},
	}
}

// Run samples once right away and then every interval until ctx is done.
func (m *Monitor) Run(ctx context.Context) {
	klog.Infof("volume health: sampling every %s", m.interval)
	m.SampleOnce()
	ticker := time.NewTicker(m.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.SampleOnce()
		}
	}
}

// SampleOnce reads the source once and updates the verdicts.
func (m *Monitor) SampleOnce() {
	snap, err := m.source.Sample()
	now := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	if err != nil {
		if m.lastErr == nil {
			klog.Warningf("volume health: sampling failed: %v", err)
		}
		m.lastErr = err
		return
	}
	m.lastErr = nil
	m.tracker.Update(now, snap)
	m.verdicts = m.tracker.Verdicts()
	m.lastSuccess = now
}

func (m *Monitor) Check(volumePath string) Condition {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.lastSuccess.IsZero() {
		return unknown("no sample taken yet")
	}
	if age := m.now().Sub(m.lastSuccess); age > staleIntervals*m.interval {
		msg := fmt.Sprintf("last successful sample was %s ago", age.Round(time.Second))
		if m.lastErr != nil {
			msg += fmt.Sprintf(": %v", m.lastErr)
		}
		return unknown(msg)
	}
	v, ok := m.verdicts[filepath.Clean(volumePath)]
	if !ok {
		return unknown("no NFS mount found at the volume path")
	}
	switch v.Health {
	case Abnormal:
		return Condition{Abnormal: true, Message: v.Message}
	case Unknown:
		return unknown(v.Message)
	}
	return Condition{}
}

func unknown(reason string) Condition {
	return Condition{Message: "volume health unknown: " + reason}
}
