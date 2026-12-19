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
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// stateFile is the part of an efs-utils state file the check reads.
type stateFile struct {
	Pid int      `json:"pid"`
	Cmd []string `json:"cmd"`
}

// stateFileSuffix returns the part of the efs-utils state file name after the
// file system id: ".<mount point with / replaced by ., leading dots
// stripped>.<port>" (get_mount_specific_filename in efs-utils).
func stateFileSuffix(mountPoint string, port int) string {
	safe := strings.TrimLeft(strings.ReplaceAll(filepath.Clean(mountPoint), string(filepath.Separator), "."), ".")
	return fmt.Sprintf(".%s.%d", safe, port)
}

// FindStateFile returns the efs-utils state file in dir for the mount at
// mountPoint whose proxy listens on port.
func FindStateFile(dir, mountPoint string, port int) (string, error) {
	suffix := stateFileSuffix(mountPoint, port)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", err
	}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, suffix) {
			continue
		}
		id := strings.TrimSuffix(name, suffix)
		if id == "" || strings.Contains(id, ".") {
			continue
		}
		return filepath.Join(dir, name), nil
	}
	return "", fmt.Errorf("no state file *%s in %s: %w", suffix, dir, os.ErrNotExist)
}

// CheckProxy reports whether the proxy process that efs-utils recorded for the
// mount is still running. It reads only the state file and /proc.
func CheckProxy(stateDir, procRoot, mountPoint string, port int) (ProxyStatus, string) {
	path, err := FindStateFile(stateDir, mountPoint, port)
	if err != nil {
		return ProxyUnknown, err.Error()
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return ProxyUnknown, err.Error()
	}
	var st stateFile
	if err := json.Unmarshal(data, &st); err != nil {
		return ProxyUnknown, fmt.Sprintf("parse %s: %v", path, err)
	}
	if st.Pid <= 0 {
		return ProxyUnknown, fmt.Sprintf("%s names no proxy pid", path)
	}
	pidDir := filepath.Join(procRoot, fmt.Sprint(st.Pid))
	stat, err := os.ReadFile(filepath.Join(pidDir, "stat"))
	if err != nil {
		if os.IsNotExist(err) {
			return ProxyDown, fmt.Sprintf("TLS proxy pid %d (port %d) is not running", st.Pid, port)
		}
		return ProxyUnknown, err.Error()
	}
	if procState(stat) == "Z" {
		return ProxyDown, fmt.Sprintf("TLS proxy pid %d (port %d) is a zombie", st.Pid, port)
	}
	if len(st.Cmd) > 0 {
		want := filepath.Base(st.Cmd[0])
		cmdline, err := os.ReadFile(filepath.Join(pidDir, "cmdline"))
		if err != nil {
			if os.IsNotExist(err) {
				return ProxyDown, fmt.Sprintf("TLS proxy pid %d (port %d) is not running", st.Pid, port)
			}
			return ProxyUnknown, err.Error()
		}
		argv0, _, _ := bytes.Cut(cmdline, []byte{0})
		if got := filepath.Base(string(argv0)); string(argv0) == "" || got != want {
			return ProxyDown, fmt.Sprintf("TLS proxy pid %d (port %d) now runs %q, not %q", st.Pid, port, string(argv0), want)
		}
	}
	return ProxyRunning, ""
}

// procState returns the state field of /proc/<pid>/stat, which follows the
// last ')' of the command name.
func procState(stat []byte) string {
	i := bytes.LastIndexByte(stat, ')')
	if i < 0 {
		return ""
	}
	f := strings.Fields(string(stat[i+1:]))
	if len(f) == 0 {
		return ""
	}
	return f[0]
}
