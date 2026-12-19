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
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	tlsMount   = "/var/lib/kubelet/pods/p1/volumes/kubernetes.io~csi/pv-tls/mount"
	plainMount = "/var/lib/kubelet/pods/p2/volumes/kubernetes.io~csi/pv plain/mount"
)

func TestParseMountStats(t *testing.T) {
	f, err := os.Open("testdata/mountstats")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	mounts, err := ParseMountStats(f)
	if err != nil {
		t.Fatal(err)
	}
	if len(mounts) != 3 {
		t.Fatalf("got %d NFS mounts, want 3", len(mounts))
	}

	tls := mounts[0]
	if tls.MountPoint != tlsMount || tls.FSType != "nfs4" {
		t.Errorf("tls mount = %q %q", tls.MountPoint, tls.FSType)
	}
	if tls.Server() != "127.0.0.1" || tls.Port() != 20049 || tls.MinorVersion() != 1 {
		t.Errorf("tls server/port/minor = %s %d %d", tls.Server(), tls.Port(), tls.MinorVersion())
	}
	if tls.Age != 3600 || tls.Completed != 246 || tls.Sends != 250 || tls.Recvs != 248 || !tls.HasXprt {
		t.Errorf("tls counters = age %d completed %d sends %d recvs %d", tls.Age, tls.Completed, tls.Sends, tls.Recvs)
	}
	if !tls.HasLease || tls.LeaseTime != 90 || tls.LeaseExpired != 0 {
		t.Errorf("tls lease = %v %d %d", tls.HasLease, tls.LeaseTime, tls.LeaseExpired)
	}

	plain := mounts[1]
	if plain.MountPoint != plainMount {
		t.Errorf("escaped mount point not unescaped: %q", plain.MountPoint)
	}
	if plain.Server() != "fs-0123456789abcdef0.efs.us-east-1.amazonaws.com" || plain.MinorVersion() != 0 {
		t.Errorf("plain server/minor = %s %d", plain.Server(), plain.MinorVersion())
	}
	// Two xprt lines (nconnect) are summed.
	if plain.Completed != 9 || plain.Sends != 10 || plain.Recvs != 9 {
		t.Errorf("plain counters = %d %d %d", plain.Completed, plain.Sends, plain.Recvs)
	}

	v3 := mounts[2]
	if v3.FSType != "nfs" || v3.MinorVersion() != -1 || v3.HasLease {
		t.Errorf("v3 = %s minor %d lease %v", v3.FSType, v3.MinorVersion(), v3.HasLease)
	}
	if v3.Completed != 40 || v3.Sends != 42 || v3.Recvs != 40 {
		t.Errorf("v3 udp counters = %d %d %d", v3.Completed, v3.Sends, v3.Recvs)
	}
}

func TestParseMountStatsErrors(t *testing.T) {
	for name, in := range map[string]string{
		"bad device line": "device x mounted on /a\n",
		"bad age":         "device a:/ mounted on /m with fstype nfs4\n\tage:\tx\n",
		"short xprt":      "device a:/ mounted on /m with fstype nfs4\n\txprt:\ttcp 1 2 3\n",
		"bad per-op":      "device a:/ mounted on /m with fstype nfs4\n\tper-op statistics\n\t        READ: x 0\n",
	} {
		if _, err := ParseMountStats(strings.NewReader(in)); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestServerFromDevice(t *testing.T) {
	for dev, want := range map[string]string{
		"10.0.0.1:/":      "10.0.0.1",
		"[fd00::1]:/":     "fd00::1",
		"host.example:/a": "host.example",
		"no-colon-at-all": "no-colon-at-all",
	} {
		m := &NFSMountStats{Device: dev, Opts: map[string]string{}}
		if got := m.Server(); got != want {
			t.Errorf("Server(%q) = %q, want %q", dev, got, want)
		}
	}
}

func TestMountStatsSource(t *testing.T) {
	dir := t.TempDir()
	stateDir := filepath.Join(dir, "efs")
	procRoot := filepath.Join(dir, "proc")
	writeState(t, stateDir, "fs-0123456789abcdef0"+stateFileSuffix(tlsMount, 20049), `{"pid": 4242, "cmd": ["/usr/bin/efs-proxy", "/var/run/efs/stunnel-config"]}`)
	writeProc(t, procRoot, 4242, "S", "/usr/bin/efs-proxy")

	src := &MountStatsSource{MountStatsPath: "testdata/mountstats", StateDir: stateDir, ProcRoot: procRoot}
	snap, err := src.Sample()
	if err != nil {
		t.Fatal(err)
	}
	if len(snap) != 3 {
		t.Fatalf("got %d mounts, want 3", len(snap))
	}
	tls := snap[tlsMount]
	if !tls.HeartbeatExpected || tls.LeaseTime != 90*time.Second || tls.Proxy != ProxyRunning {
		t.Errorf("tls = %+v", tls)
	}
	if tls.Completed != 246 || tls.Replies != 248 || tls.Attempts != 250 {
		t.Errorf("tls counters = %+v", tls)
	}
	plain := snap[plainMount]
	if plain.HeartbeatExpected || plain.Proxy != ProxyNotUsed {
		t.Errorf("plain v4.0 = %+v", plain)
	}
	if v3 := snap["/mnt/v3"]; v3.HeartbeatExpected || v3.HasLease {
		t.Errorf("v3 = %+v", v3)
	}

	if _, err := (&MountStatsSource{MountStatsPath: filepath.Join(dir, "missing")}).Sample(); err == nil {
		t.Error("missing mountstats: no error")
	}
}
