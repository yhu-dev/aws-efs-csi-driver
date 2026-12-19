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

package driver

import (
	"context"
	"flag"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/kubernetes-sigs/aws-efs-csi-driver/pkg/volumehealth"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type fakeHealthChecker struct {
	cond  volumehealth.Condition
	paths []string
}

func (f *fakeHealthChecker) Check(volumePath string) volumehealth.Condition {
	f.paths = append(f.paths, volumePath)
	return f.cond
}

func TestNodeGetVolumeStatsVolumeHealth(t *testing.T) {
	existing := t.TempDir()
	// A path that does not exist stands in for a stuck mount: if the driver
	// called stat on it, the call would fail with NotFound.
	missing := filepath.Join(existing, "stuck")
	cached := []*csi.VolumeUsage{{Unit: csi.VolumeUsage_BYTES, Used: 1, Available: 2, Total: 3}}
	abnormal := volumehealth.Condition{Abnormal: true, Message: "requests were sent but none completed"}
	healthy := volumehealth.Condition{}

	tests := []struct {
		name          string
		path          string
		cond          volumehealth.Condition
		metrics       bool
		cache         bool
		wantCode      codes.Code
		wantUsage     []*csi.VolumeUsage
		wantCondition *csi.VolumeCondition
	}{
		{
			name:          "abnormal, metrics off: condition only, path never stat'ed",
			path:          missing,
			cond:          abnormal,
			wantCondition: &csi.VolumeCondition{Abnormal: true, Message: abnormal.Message},
		},
		{
			name:          "abnormal, metrics on, cached usage: condition and cached usage",
			path:          missing,
			cond:          abnormal,
			metrics:       true,
			cache:         true,
			wantUsage:     cached,
			wantCondition: &csi.VolumeCondition{Abnormal: true, Message: abnormal.Message},
		},
		{
			name:          "abnormal, metrics on, nothing cached: condition only, no usage walk",
			path:          missing,
			cond:          abnormal,
			metrics:       true,
			wantCondition: &csi.VolumeCondition{Abnormal: true, Message: abnormal.Message},
		},
		{
			name:          "healthy, metrics off: condition only",
			path:          existing,
			cond:          healthy,
			wantCondition: &csi.VolumeCondition{},
		},
		{
			name:          "healthy, metrics on: usage and condition",
			path:          existing,
			cond:          healthy,
			metrics:       true,
			cache:         true,
			wantUsage:     cached,
			wantCondition: &csi.VolumeCondition{},
		},
		{
			name:     "healthy, path missing: NotFound as before",
			path:     missing,
			cond:     healthy,
			wantCode: codes.NotFound,
		},
		{
			name:          "unknown is reported as not abnormal",
			path:          existing,
			cond:          volumehealth.Condition{Message: "volume health unknown: no keep-alive"},
			wantCondition: &csi.VolumeCondition{Message: "volume health unknown: no keep-alive"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			checker := &fakeHealthChecker{cond: tc.cond}
			d := &Driver{
				volStatter:      NewVolStatter(),
				volMetricsOptIn: tc.metrics,
				volumeHealth:    checker,
			}
			if tc.cache {
				mu.Lock()
				volUsageCache[volumeId] = &volMetrics{volPath: tc.path, timeStamp: time.Now(), volUsage: cached}
				mu.Unlock()
			}
			defer func() {
				mu.Lock()
				delete(volUsageCache, volumeId)
				mu.Unlock()
			}()

			resp, err := d.NodeGetVolumeStats(context.Background(), &csi.NodeGetVolumeStatsRequest{VolumeId: volumeId, VolumePath: tc.path})
			if tc.wantCode != codes.OK {
				if status.Code(err) != tc.wantCode {
					t.Fatalf("got error %v, want code %s", err, tc.wantCode)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(checker.paths, []string{tc.path}) {
				t.Errorf("checker asked about %v", checker.paths)
			}
			if !reflect.DeepEqual(resp.GetUsage(), tc.wantUsage) {
				t.Errorf("usage = %v, want %v", resp.GetUsage(), tc.wantUsage)
			}
			if !reflect.DeepEqual(resp.GetVolumeCondition(), tc.wantCondition) {
				t.Errorf("condition = %v, want %v", resp.GetVolumeCondition(), tc.wantCondition)
			}
			mu.RLock()
			_, started := volStatterJobTracker[volumeId]
			mu.RUnlock()
			if started {
				t.Error("a usage walk was started")
			}
		})
	}
}

func TestNodeGetVolumeStatsWithoutVolumeHealthHasNoCondition(t *testing.T) {
	path := t.TempDir()
	d := &Driver{volStatter: NewVolStatter(), volMetricsOptIn: true}
	mu.Lock()
	volUsageCache[volumeId] = &volMetrics{volPath: path, timeStamp: time.Now(), volUsage: []*csi.VolumeUsage{{Unit: csi.VolumeUsage_BYTES}}}
	mu.Unlock()
	defer func() {
		mu.Lock()
		delete(volUsageCache, volumeId)
		mu.Unlock()
	}()
	resp, err := d.NodeGetVolumeStats(context.Background(), &csi.NodeGetVolumeStatsRequest{VolumeId: volumeId, VolumePath: path})
	if err != nil {
		t.Fatal(err)
	}
	if resp.GetVolumeCondition() != nil {
		t.Errorf("condition reported with volume health off: %v", resp.GetVolumeCondition())
	}
}

func TestNodeCapabilities(t *testing.T) {
	stats := csi.NodeServiceCapability_RPC_GET_VOLUME_STATS
	cond := csi.NodeServiceCapability_RPC_VOLUME_CONDITION
	tests := []struct {
		metrics, health bool
		want            []csi.NodeServiceCapability_RPC_Type
	}{
		{false, false, []csi.NodeServiceCapability_RPC_Type{}},
		{true, false, []csi.NodeServiceCapability_RPC_Type{stats}},
		{false, true, []csi.NodeServiceCapability_RPC_Type{stats, cond}},
		{true, true, []csi.NodeServiceCapability_RPC_Type{stats, cond}},
	}
	for _, tc := range tests {
		if got := nodeCapabilities(tc.metrics, tc.health); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("nodeCapabilities(%v, %v) = %v, want %v", tc.metrics, tc.health, got, tc.want)
		}
	}
	if got := SetNodeCapOptInFeatures(true); !reflect.DeepEqual(got, []csi.NodeServiceCapability_RPC_Type{stats}) {
		t.Errorf("SetNodeCapOptInFeatures(true) = %v", got)
	}

	d := &Driver{nodeCaps: nodeCapabilities(false, true)}
	resp, err := d.NodeGetCapabilities(context.Background(), &csi.NodeGetCapabilitiesRequest{})
	if err != nil {
		t.Fatal(err)
	}
	var types []csi.NodeServiceCapability_RPC_Type
	for _, c := range resp.GetCapabilities() {
		types = append(types, c.GetRpc().GetType())
	}
	if !reflect.DeepEqual(types, []csi.NodeServiceCapability_RPC_Type{stats, cond}) {
		t.Errorf("NodeGetCapabilities = %v", types)
	}
}

func TestValidateVolumeHealthOptions(t *testing.T) {
	dur := func(d time.Duration) *time.Duration { return &d }
	base := func() *Options {
		return &Options{
			MaxInflightMountCallsOptIn: boolPtr(false),
			MaxInflightMountCalls:      int64Ptr(UnsetMaxInflightMountCounts),
			VolumeAttachLimitOptIn:     boolPtr(false),
			VolumeAttachLimit:          int64Ptr(UnsetVolumeAttachLimit),
			EfsUtilsConfOverrides:      strPtr(""),
			S3FilesUtilsConfOverrides:  strPtr(""),
		}
	}

	// Off: the duration flags are not checked.
	o := base()
	o.VolumeHealthOptIn = boolPtr(false)
	o.VolumeHealthStallThreshold = dur(time.Second)
	if err := o.Validate(); err != nil {
		t.Fatalf("off: %v", err)
	}

	// On with defaults (flags left nil).
	o = base()
	o.VolumeHealthOptIn = boolPtr(true)
	if err := o.Validate(); err != nil {
		t.Fatalf("on with defaults: %v", err)
	}
	want := volumehealth.Config{SampleInterval: 30 * time.Second, StallThreshold: 2 * time.Minute, ProxyRecoveryWindow: time.Minute}
	if o.volumeHealth != want {
		t.Errorf("config = %+v, want %+v", o.volumeHealth, want)
	}

	// On with a stall threshold shorter than two intervals.
	o = base()
	o.VolumeHealthOptIn = boolPtr(true)
	o.VolumeHealthSampleInterval = dur(time.Minute)
	o.VolumeHealthStallThreshold = dur(90 * time.Second)
	o.VolumeHealthProxyRecoveryWindow = dur(time.Minute)
	if err := o.Validate(); err == nil || !strings.Contains(err.Error(), "at least twice") {
		t.Fatalf("short stall threshold: %v", err)
	}
}

func TestVolumeHealthFlags(t *testing.T) {
	oldArgs := os.Args
	defer func() { os.Args = oldArgs }()

	flag.CommandLine = flag.NewFlagSet("test", flag.ExitOnError)
	os.Args = []string{"test"}
	opts := NewOptions()
	flag.Parse()
	if *opts.VolumeHealthOptIn || *opts.VolumeHealthSampleInterval != 30*time.Second ||
		*opts.VolumeHealthStallThreshold != 2*time.Minute || *opts.VolumeHealthProxyRecoveryWindow != time.Minute {
		t.Errorf("defaults = %v %v %v %v", *opts.VolumeHealthOptIn, *opts.VolumeHealthSampleInterval,
			*opts.VolumeHealthStallThreshold, *opts.VolumeHealthProxyRecoveryWindow)
	}

	flag.CommandLine = flag.NewFlagSet("test", flag.ExitOnError)
	os.Args = []string{"test",
		"--volume-health-opt-in=true",
		"--volume-health-sample-interval=10s",
		"--volume-health-stall-threshold=1m",
		"--volume-health-proxy-recovery-window=45s",
	}
	opts = NewOptions()
	flag.Parse()
	if !*opts.VolumeHealthOptIn || *opts.VolumeHealthSampleInterval != 10*time.Second ||
		*opts.VolumeHealthStallThreshold != time.Minute || *opts.VolumeHealthProxyRecoveryWindow != 45*time.Second {
		t.Errorf("parsed = %v %v %v %v", *opts.VolumeHealthOptIn, *opts.VolumeHealthSampleInterval,
			*opts.VolumeHealthStallThreshold, *opts.VolumeHealthProxyRecoveryWindow)
	}
}
