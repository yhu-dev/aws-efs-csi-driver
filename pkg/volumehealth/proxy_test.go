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
	"strings"
	"testing"
)

func writeState(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func writeProc(t *testing.T, root string, pid int, state, argv0 string) {
	t.Helper()
	d := filepath.Join(root, fmt.Sprint(pid))
	if err := os.MkdirAll(d, 0o755); err != nil {
		t.Fatal(err)
	}
	stat := fmt.Sprintf("%d (%s) %s 1 %d %d 0 -1", pid, filepath.Base(argv0), state, pid, pid)
	if err := os.WriteFile(filepath.Join(d, "stat"), []byte(stat), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d, "cmdline"), []byte(argv0+"\x00--flag\x00"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestStateFileSuffix(t *testing.T) {
	got := stateFileSuffix("/var/lib/kubelet/pods/p1/volumes/kubernetes.io~csi/pv/mount/", 20049)
	want := ".var.lib.kubelet.pods.p1.volumes.kubernetes.io~csi.pv.mount.20049"
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestFindStateFile(t *testing.T) {
	dir := t.TempDir()
	mp := "/data/mnt"
	writeState(t, dir, "fs-1.data.mnt.20050", "{}")       // other port
	writeState(t, dir, "fs-1.other.data.mnt.20049", "{}") // other mount point that shares the suffix
	writeState(t, dir, "stunnel-config.fs-1.data.mnt.20049", "{}")
	if _, err := FindStateFile(dir, mp, 20049); err == nil {
		t.Fatal("matched a file of another mount")
	}
	writeState(t, dir, "fs-1.data.mnt.20049", "{}")
	got, err := FindStateFile(dir, mp, 20049)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Base(got) != "fs-1.data.mnt.20049" {
		t.Errorf("got %s", got)
	}
}

func TestCheckProxy(t *testing.T) {
	const mp, port, pid = "/data/mnt", 20049, 777
	name := "fs-1" + stateFileSuffix(mp, port)
	tests := []struct {
		name   string
		state  string // state file content; empty means no file
		proc   string // process state; empty means no process
		argv0  string
		want   ProxyStatus
		detail string
	}{
		{name: "no state file", want: ProxyUnknown, detail: "no state file"},
		{name: "bad json", state: "{", want: ProxyUnknown, detail: "parse"},
		{name: "no pid", state: `{"cmd":["/usr/bin/efs-proxy"]}`, want: ProxyUnknown, detail: "no proxy pid"},
		{name: "running", state: `{"pid":777,"cmd":["/usr/bin/efs-proxy","cfg"]}`, proc: "S", argv0: "/usr/bin/efs-proxy", want: ProxyRunning},
		{name: "running without cmd", state: `{"pid":777}`, proc: "R", argv0: "/anything", want: ProxyRunning},
		{name: "gone", state: `{"pid":777,"cmd":["/usr/bin/stunnel"]}`, want: ProxyDown, detail: "not running"},
		{name: "zombie", state: `{"pid":777,"cmd":["/usr/bin/stunnel"]}`, proc: "Z", argv0: "", want: ProxyDown, detail: "zombie"},
		{name: "pid reused", state: `{"pid":777,"cmd":["/usr/bin/stunnel"]}`, proc: "S", argv0: "/usr/bin/python3", want: ProxyDown, detail: "now runs"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			stateDir, procRoot := filepath.Join(dir, "efs"), filepath.Join(dir, "proc")
			if err := os.MkdirAll(stateDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if tc.state != "" {
				writeState(t, stateDir, name, tc.state)
			}
			if tc.proc != "" {
				writeProc(t, procRoot, pid, tc.proc, tc.argv0)
			}
			got, detail := CheckProxy(stateDir, procRoot, mp, port)
			if got != tc.want || !strings.Contains(detail, tc.detail) {
				t.Errorf("got %s %q, want %s containing %q", got, detail, tc.want, tc.detail)
			}
		})
	}
}

func TestProcState(t *testing.T) {
	if got := procState([]byte("12 (a) b) c) Z 1 2")); got != "Z" {
		t.Errorf("got %q", got)
	}
	if got := procState([]byte("garbage")); got != "" {
		t.Errorf("got %q", got)
	}
}
