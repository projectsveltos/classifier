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
	"testing"
)

func TestParseMemoryLimit(t *testing.T) {
	tests := []struct {
		name  string
		value string
		want  int64
	}{
		{"empty", "", 0},
		{"invalid", "lots", 0},
		{"bytes, as injected by resourceFieldRef", "536870912", 536870912},
		{"quantity", "512Mi", 536870912},
		{"gibibyte", "1Gi", 1073741824},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := parseMemoryLimit(tt.value); got != tt.want {
				t.Errorf("parseMemoryLimit(%q) = %d, want %d", tt.value, got, tt.want)
			}
		})
	}
}

func TestGoMemoryLimit(t *testing.T) {
	tests := []struct {
		name      string
		container int64
		want      int64
	}{
		{"unknown container limit leaves the runtime default", 0, 0},
		{"negative container limit is ignored", -1, 0},
		{"512Mi container", 512 << 20, 512 << 20 / 100 * 80},
		{"1Gi container", 1 << 30, 1 << 30 / 100 * 80},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := goMemoryLimit(tt.container)
			if got != tt.want {
				t.Errorf("goMemoryLimit(%d) = %d, want %d", tt.container, got, tt.want)
			}
			if tt.container > 0 && got >= tt.container {
				t.Errorf("Go limit %d must be below the container limit %d", got, tt.container)
			}
		})
	}
}
