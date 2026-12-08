/*
Copyright 2026. projectsveltos.io. All rights reserved.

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

package controllers

import (
	"context"
	"os"
	"runtime"
	"runtime/debug"
	"time"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/api/resource"

	logs "github.com/projectsveltos/libsveltos/lib/logsettings"
)

const (
	// totalMemoryLimitEnv is set in the manager Deployment from the container memory limit
	// (resourceFieldRef limits.memory).
	totalMemoryLimitEnv = "TOTAL_MEMORY_LIMIT"

	// goMemoryLimitPercent is the percentage of the container memory limit the Go runtime is
	// allowed to use. The rest is left for stacks and other non-heap memory.
	goMemoryLimitPercent = 80

	memoryStatsInterval = 5 * time.Minute

	mebibyte = uint64(1 << 20)
)

// ConfigureMemoryLimitAndReportUsage sets the Go runtime soft memory limit (GOMEMLIMIT) from the
// container memory limit, then logs memory statistics periodically until ctx is done.
// Without a soft limit the Go runtime does not know about the cgroup limit: the GC lets the heap
// grow until the container is OOMKilled, even when the live data would fit.
// Must be run in its own goroutine.
func ConfigureMemoryLimitAndReportUsage(ctx context.Context, logger logr.Logger) {
	containerLimit := parseMemoryLimit(os.Getenv(totalMemoryLimitEnv))
	if goLimit := goMemoryLimit(containerLimit); goLimit > 0 {
		debug.SetMemoryLimit(goLimit)
		logger.V(logs.LogInfo).Info("configured Go memory limit",
			"container_limit_mib", bytesToMiB(containerLimit), "go_limit_mib", bytesToMiB(goLimit))
	} else {
		logger.V(logs.LogInfo).Info("Go memory limit not configured",
			"reason", totalMemoryLimitEnv+" is not set or is not a valid quantity")
	}

	ticker := time.NewTicker(memoryStatsInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			logger.Info("stopping memory usage printer")
			return
		case <-ticker.C:
			var m runtime.MemStats
			runtime.ReadMemStats(&m)
			logger.V(logs.LogInfo).Info("memory stats",
				"Alloc_MiB", bytesToMiB(int64(m.Alloc)), //nolint:gosec // MemStats values fit in int64
				"HeapInuse_MiB", bytesToMiB(int64(m.HeapInuse)), //nolint:gosec // MemStats values fit in int64
				"Sys_MiB", bytesToMiB(int64(m.Sys)), //nolint:gosec // MemStats values fit in int64
				"NumGC", m.NumGC)
		}
	}
}

// goMemoryLimit returns the Go soft memory limit for a container memory limit, or 0 when the
// container limit is unknown.
func goMemoryLimit(containerLimit int64) int64 {
	if containerLimit <= 0 {
		return 0
	}
	return containerLimit / 100 * goMemoryLimitPercent
}

// parseMemoryLimit parses value, which is either a byte count (what a resourceFieldRef injects)
// or a quantity such as 512Mi. It returns 0 if value is empty or invalid.
func parseMemoryLimit(value string) int64 {
	if value == "" {
		return 0
	}

	quantity, err := resource.ParseQuantity(value)
	if err != nil {
		return 0
	}

	return quantity.Value()
}

func bytesToMiB(b int64) int64 {
	return b / int64(mebibyte)
}
