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
	"sync"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"

	libsveltosset "github.com/projectsveltos/libsveltos/lib/set"
)

type PatchTracker struct {
	// Maps ConfigMap NamespacedName to a set of Clusters using it
	trackedConfigMaps map[types.NamespacedName]*libsveltosset.Set
	mux               sync.RWMutex
}

var (
	instance *PatchTracker
	once     sync.Once
)

// GetPatchTracker returns the singleton instance
func getPatchTracker() *PatchTracker {
	once.Do(func() {
		instance = &PatchTracker{
			trackedConfigMaps: make(map[types.NamespacedName]*libsveltosset.Set),
		}
	})
	return instance
}

// SetClusterConfigMaps records the ConfigMaps the cluster references, replacing whatever was recorded for
// that cluster before. A ConfigMap the cluster does not reference anymore (the annotation points elsewhere or
// has been removed) stops being tracked, unless another cluster still references it.
func (p *PatchTracker) SetClusterConfigMaps(clusterRef *corev1.ObjectReference, configMaps []types.NamespacedName) {
	p.mux.Lock()
	defer p.mux.Unlock()

	p.eraseCluster(clusterRef)

	for i := range configMaps {
		if _, exists := p.trackedConfigMaps[configMaps[i]]; !exists {
			p.trackedConfigMaps[configMaps[i]] = &libsveltosset.Set{}
		}
		p.trackedConfigMaps[configMaps[i]].Insert(clusterRef)
	}
}

// UntrackCluster removes the cluster from the tracker, for instance because the cluster has been deleted.
func (p *PatchTracker) UntrackCluster(clusterRef *corev1.ObjectReference) {
	p.mux.Lock()
	defer p.mux.Unlock()

	p.eraseCluster(clusterRef)
}

// eraseCluster removes the cluster from every ConfigMap and forgets the ConfigMaps no cluster references anymore.
// p.mux must be held by the caller.
func (p *PatchTracker) eraseCluster(clusterRef *corev1.ObjectReference) {
	for configMap, clusters := range p.trackedConfigMaps {
		clusters.Erase(clusterRef)
		if clusters.Len() == 0 {
			delete(p.trackedConfigMaps, configMap)
		}
	}
}

// IsPatchConfigMap checks if a specific NamespacedName is known to contain patches
func (p *PatchTracker) IsPatchConfigMap(configMap types.NamespacedName) bool {
	p.mux.RLock()
	defer p.mux.RUnlock()

	_, exists := p.trackedConfigMaps[configMap]
	return exists
}
