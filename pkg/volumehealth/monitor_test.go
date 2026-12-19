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
	"strings"
	"testing"
	"time"
)

type fakeSource struct {
	snap map[string]Counters
	err  error
}

func (f *fakeSource) Sample() (map[string]Counters, error) { return f.snap, f.err }

func newTestMonitor(src Source) (*Monitor, *time.Time) {
	m := NewMonitor(src, testCfg)
	now := time.Unix(2_000_000, 0)
	m.now = func() time.Time { return now }
	return m, &now
}

func TestMonitorCheck(t *testing.T) {
	c := v41()
	src := &fakeSource{snap: map[string]Counters{mp: c}}
	m, now := newTestMonitor(src)

	if got := m.Check(mp); got.Abnormal || !strings.Contains(got.Message, "no sample taken yet") {
		t.Fatalf("before first sample: %+v", got)
	}
	m.SampleOnce()
	if got := m.Check(mp + "/"); got.Abnormal || !strings.Contains(got.Message, "first sample") {
		t.Fatalf("baseline: %+v", got)
	}
	if got := m.Check("/not/a/mount"); got.Abnormal || !strings.Contains(got.Message, "no NFS mount") {
		t.Fatalf("unknown path: %+v", got)
	}

	*now = now.Add(30 * time.Second)
	busy(&c)
	src.snap = map[string]Counters{mp: c}
	m.SampleOnce()
	if got := m.Check(mp); got != (Condition{}) {
		t.Fatalf("healthy: %+v", got)
	}

	for i := 0; i < 4; i++ {
		*now = now.Add(30 * time.Second)
		stuck(&c)
		src.snap = map[string]Counters{mp: c}
		m.SampleOnce()
	}
	if got := m.Check(mp); !got.Abnormal || !strings.Contains(got.Message, "none completed") {
		t.Fatalf("stuck: %+v", got)
	}
}

func TestMonitorStaleness(t *testing.T) {
	c := v41()
	src := &fakeSource{snap: map[string]Counters{mp: c}}
	m, now := newTestMonitor(src)
	m.SampleOnce()
	for i := 0; i < 5; i++ {
		*now = now.Add(30 * time.Second)
		stuck(&c)
		src.snap = map[string]Counters{mp: c}
		m.SampleOnce()
	}
	if !m.Check(mp).Abnormal {
		t.Fatal("expected abnormal before sampling fails")
	}

	src.err = errors.New("read failed")
	for i := 1; i <= 3; i++ {
		*now = now.Add(30 * time.Second)
		m.SampleOnce()
		if !m.Check(mp).Abnormal {
			t.Fatalf("after %d failed samples the last verdict should still hold", i)
		}
	}
	*now = now.Add(30 * time.Second)
	m.SampleOnce()
	got := m.Check(mp)
	if got.Abnormal || !strings.Contains(got.Message, "last successful sample was 2m0s ago: read failed") {
		t.Fatalf("stale: %+v", got)
	}

	src.err = nil
	*now = now.Add(30 * time.Second)
	m.SampleOnce()
	if m.Check(mp).Message == got.Message {
		t.Fatal("still stale after a successful sample")
	}
}
