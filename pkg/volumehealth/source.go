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
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// ProxyStatus is the state of the local TLS proxy (efs-proxy or stunnel) that
// a mount sends its traffic through.
type ProxyStatus int

const (
	// ProxyNotUsed: the mount talks to its server directly.
	ProxyNotUsed ProxyStatus = iota
	// ProxyUnknown: the mount uses a local proxy, but its state could not be read.
	ProxyUnknown
	// ProxyRunning: the proxy process named by efs-utils is running.
	ProxyRunning
	// ProxyDown: the proxy process is gone, a zombie, or its pid was reused.
	ProxyDown
)

func (p ProxyStatus) String() string {
	switch p {
	case ProxyNotUsed:
		return "not used"
	case ProxyUnknown:
		return "unknown"
	case ProxyRunning:
		return "running"
	case ProxyDown:
		return "down"
	}
	return fmt.Sprintf("ProxyStatus(%d)", int(p))
}

// Counters is a backend-neutral snapshot of one mount. All counters are
// cumulative for the life of the mount.
type Counters struct {
	MountPoint string
	// Age of the mount in seconds. It going down means the mount was replaced.
	Age uint64
	// Completed counts requests the client finished, of any kind.
	Completed uint64
	// Replies counts replies received on the transport.
	Replies uint64
	// Attempts counts transmissions, retransmissions included.
	Attempts uint64
	// HeartbeatExpected is true when a healthy idle mount still completes
	// requests on its own (NFSv4.1+ lease renewal). It must only be set by a
	// source whose client has such a keep-alive.
	HeartbeatExpected bool
	// LeaseTime is the lease period; LeaseExpired is how long the lease has
	// been expired (0 while it is current). Valid when HasLease.
	LeaseTime    time.Duration
	LeaseExpired time.Duration
	HasLease     bool
	Proxy        ProxyStatus
	ProxyDetail  string
}

// Source produces a snapshot of all mounts it can see, keyed by clean mount
// point. One call should be cheap and must not touch the file systems.
type Source interface {
	Sample() (map[string]Counters, error)
}

const (
	DefaultMountStatsPath = "/proc/self/mountstats"
	DefaultStateDir       = "/var/run/efs"
	DefaultProcRoot       = "/proc"
)

// MountStatsSource fills Counters from mountstats and, for mounts that go
// through a local TLS proxy, from the efs-utils state files.
type MountStatsSource struct {
	MountStatsPath string
	StateDir       string
	ProcRoot       string
}

func NewMountStatsSource() *MountStatsSource {
	return &MountStatsSource{
		MountStatsPath: DefaultMountStatsPath,
		StateDir:       DefaultStateDir,
		ProcRoot:       DefaultProcRoot,
	}
}

func (s *MountStatsSource) Sample() (map[string]Counters, error) {
	f, err := os.Open(s.MountStatsPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	mounts, err := ParseMountStats(f)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", s.MountStatsPath, err)
	}
	out := make(map[string]Counters, len(mounts))
	for _, m := range mounts {
		mp := filepath.Clean(m.MountPoint)
		c := Counters{
			MountPoint: mp,
			Age:        m.Age,
			Completed:  m.Completed,
			Replies:    m.Recvs,
			Attempts:   m.Sends,
			HasLease:   m.HasLease,
		}
		if m.HasLease {
			c.LeaseTime = time.Duration(m.LeaseTime) * time.Second
			c.LeaseExpired = time.Duration(m.LeaseExpired) * time.Second
		}
		// NFSv4.1+ renews its lease with a standalone SEQUENCE when idle.
		c.HeartbeatExpected = m.MinorVersion() >= 1 && m.HasLease && m.LeaseTime > 0
		if isLoopback(m.Server()) && m.Port() > 0 {
			c.Proxy, c.ProxyDetail = CheckProxy(s.StateDir, s.ProcRoot, mp, m.Port())
		}
		// A later entry for the same mount point is mounted over the earlier one.
		out[mp] = c
	}
	return out, nil
}

func isLoopback(addr string) bool {
	return addr == "127.0.0.1" || addr == "::1" || addr == "localhost"
}
