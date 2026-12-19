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
	"bufio"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// NFSMountStats holds what the health check needs from one NFS entry of
// /proc/<pid>/mountstats. All counters are cumulative since the mount was
// created.
type NFSMountStats struct {
	Device     string
	MountPoint string
	FSType     string
	// Opts holds the key=value options of the opts: line. Flags without a
	// value are stored with an empty value.
	Opts map[string]string
	// Age is the age of the mount in seconds (age: line).
	Age uint64
	// Completed is the sum of the ops column of all per-op statistics lines.
	Completed uint64
	// Sends and Recvs are summed over all xprt: lines (one per transport).
	Sends uint64
	Recvs uint64
	// HasXprt is false for transports whose xprt: line is not parsed.
	HasXprt bool
	// LeaseTime and LeaseExpired come from the nfsv4: line, in seconds.
	// HasLease is false when the line does not print them.
	LeaseTime    uint64
	LeaseExpired uint64
	HasLease     bool
}

// Server returns the server address of the mount: the addr= option if the
// kernel printed one, else the host part of the device.
func (s *NFSMountStats) Server() string {
	if a, ok := s.Opts["addr"]; ok && a != "" {
		return a
	}
	dev := s.Device
	if strings.HasPrefix(dev, "[") {
		if i := strings.Index(dev, "]"); i > 0 {
			return dev[1:i]
		}
	}
	if i := strings.LastIndex(dev, ":"); i >= 0 {
		return dev[:i]
	}
	return dev
}

// Port returns the server port from the port= option, or 0.
func (s *NFSMountStats) Port() int {
	p, err := strconv.Atoi(s.Opts["port"])
	if err != nil {
		return 0
	}
	return p
}

// MinorVersion returns the NFSv4 minor version from vers=4.N, or -1 when the
// mount is not NFSv4.N.
func (s *NFSMountStats) MinorVersion() int {
	v := s.Opts["vers"]
	if !strings.HasPrefix(v, "4.") {
		if v == "4" {
			return 0
		}
		return -1
	}
	n, err := strconv.Atoi(strings.TrimPrefix(v, "4."))
	if err != nil {
		return -1
	}
	return n
}

// ParseMountStats parses /proc/<pid>/mountstats and returns its NFS entries
// (fstype nfs or nfs4). Other entries are skipped.
func ParseMountStats(r io.Reader) ([]*NFSMountStats, error) {
	var (
		out       []*NFSMountStats
		cur       *NFSMountStats
		inPerOp   bool
		scanner   = bufio.NewScanner(r)
		lineCount int
	)
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	for scanner.Scan() {
		lineCount++
		line := scanner.Text()
		if strings.HasPrefix(line, "device ") {
			cur = nil
			inPerOp = false
			m, err := parseDeviceLine(line)
			if err != nil {
				return nil, fmt.Errorf("line %d: %w", lineCount, err)
			}
			if m.FSType == "nfs" || m.FSType == "nfs4" {
				cur = m
				out = append(out, m)
			}
			continue
		}
		if cur == nil {
			continue
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if trimmed == "per-op statistics" {
			inPerOp = true
			continue
		}
		key, rest, ok := strings.Cut(trimmed, ":")
		if !ok {
			continue
		}
		rest = strings.TrimSpace(rest)
		if inPerOp {
			fields := strings.Fields(rest)
			if len(fields) == 0 {
				continue
			}
			ops, err := strconv.ParseUint(fields[0], 10, 64)
			if err != nil {
				return nil, fmt.Errorf("line %d: per-op %s: %w", lineCount, key, err)
			}
			cur.Completed += ops
			continue
		}
		switch key {
		case "opts":
			cur.Opts = parseOpts(rest)
		case "age":
			age, err := strconv.ParseUint(rest, 10, 64)
			if err != nil {
				return nil, fmt.Errorf("line %d: age: %w", lineCount, err)
			}
			cur.Age = age
		case "nfsv4":
			parseLease(cur, rest)
		case "xprt":
			if err := parseXprt(cur, rest); err != nil {
				return nil, fmt.Errorf("line %d: %w", lineCount, err)
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// parseDeviceLine parses
// "device <dev> mounted on <mountpoint> with fstype <type> [statvers=<v>]".
func parseDeviceLine(line string) (*NFSMountStats, error) {
	rest := strings.TrimPrefix(line, "device ")
	dev, rest, ok := strings.Cut(rest, " mounted on ")
	if !ok {
		return nil, fmt.Errorf("malformed device line %q", line)
	}
	i := strings.LastIndex(rest, " with fstype ")
	if i < 0 {
		return nil, fmt.Errorf("malformed device line %q", line)
	}
	mp := rest[:i]
	typeFields := strings.Fields(rest[i+len(" with fstype "):])
	if len(typeFields) == 0 {
		return nil, fmt.Errorf("malformed device line %q", line)
	}
	return &NFSMountStats{
		Device:     unescapeOctal(dev),
		MountPoint: unescapeOctal(mp),
		FSType:     typeFields[0],
		Opts:       map[string]string{},
	}, nil
}

func parseOpts(s string) map[string]string {
	m := map[string]string{}
	for _, kv := range strings.Split(s, ",") {
		if kv == "" {
			continue
		}
		k, v, _ := strings.Cut(kv, "=")
		m[k] = v
	}
	return m
}

func parseLease(m *NFSMountStats, s string) {
	var haveTime, haveExpired bool
	for _, kv := range strings.Split(s, ",") {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		n, err := strconv.ParseUint(v, 10, 64)
		if err != nil {
			continue
		}
		switch k {
		case "lease_time":
			m.LeaseTime, haveTime = n, true
		case "lease_expired":
			m.LeaseExpired, haveExpired = n, true
		}
	}
	m.HasLease = haveTime && haveExpired
}

// parseXprt parses an xprt: line. Field order, from net/sunrpc/xprtsock.c:
//
//	tcp: srcport bind_count connect_count connect_time idle_time sends recvs bad_xids req_u bklog_u max_slots sending_u pending_u
//	udp: srcport bind_count sends recvs bad_xids req_u bklog_u max_slots sending_u pending_u
//
// Other transports (rdma, local) are ignored.
func parseXprt(m *NFSMountStats, s string) error {
	f := strings.Fields(s)
	if len(f) == 0 {
		return nil
	}
	var sendIdx, recvIdx int
	switch f[0] {
	case "tcp":
		sendIdx, recvIdx = 6, 7
	case "udp":
		sendIdx, recvIdx = 3, 4
	default:
		return nil
	}
	if len(f) <= recvIdx {
		return fmt.Errorf("xprt %s: %d fields, want more than %d", f[0], len(f), recvIdx)
	}
	sends, err := strconv.ParseUint(f[sendIdx], 10, 64)
	if err != nil {
		return fmt.Errorf("xprt sends: %w", err)
	}
	recvs, err := strconv.ParseUint(f[recvIdx], 10, 64)
	if err != nil {
		return fmt.Errorf("xprt recvs: %w", err)
	}
	m.Sends += sends
	m.Recvs += recvs
	m.HasXprt = true
	return nil
}

// unescapeOctal undoes the \ooo escaping that seq_escape applies to spaces,
// tabs, newlines and backslashes in device names and mount points.
func unescapeOctal(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+4 <= len(s) {
			if n, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(n))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}
