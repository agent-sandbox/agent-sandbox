package config

import (
	corev1 "k8s.io/api/core/v1"
)

// WorkerScaler is the WorkerScaler part of the ApiServer configuration
// (ConfigMap key workerScaler.json).
// See docs/06-workerscaler.md.
type WorkerScaler struct {
	// Enabled turns the scaler on. Off by default so a cluster can run with
	// hand-made Worker Pods (development, M1/M2).
	Enabled bool `json:"enabled"`
	// Interval is how often the scaler checks the Worker is idle and deletes it when scaleDownUnneededTime has passed.
	Interval Duration     `json:"interval"`
	Pools    []WorkerPool `json:"pools"`
}

type WorkerPool struct {
	Name       string `json:"name"`
	MinWorkers int    `json:"minWorkers"`
	MaxWorkers int    `json:"maxWorkers"`
	// TargetUtilization (percent, default 60): scale up when the pool's
	// allocated requests exceed this share of its allocatable capacity (CPU,
	// memory or sandbox count), adding Workers until they are back within it;
	// 60 keeps 40% headroom for bursts. 100 turns it off.
	TargetUtilization int `json:"targetUtilization"`
	// MinFree is an optional absolute floor on free capacity, checked too.
	MinFree PoolWatermark `json:"minFree"`
	// ScaleDownUnneededTime: a Worker that has hosted no sandbox for this long
	// is removed, like the cluster autoscaler's scale-down-unneeded-time (docs/06-workerscaler.md §3).
	ScaleDownUnneededTime Duration               `json:"scaleDownUnneededTime"`
	PodTemplate           corev1.PodTemplateSpec `json:"podTemplate"`
}

type PoolWatermark struct {
	Sandboxes int64 `json:"sandboxes"`
	CPUMilli  int64 `json:"cpuMilli"`
	MemoryMiB int64 `json:"memoryMiB"`
}
