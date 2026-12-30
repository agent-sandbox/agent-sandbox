package config

import (
	"slices"
	"testing"
)

func setWorkerEnv(t *testing.T) {
	t.Helper()
	for _, n := range WorkerletEnvNames {
		t.Setenv(n, "")
	}
	t.Setenv("POD_UID", "uid")
	t.Setenv("CPU_REQUEST", "8000")
	t.Setenv("CPU_LIMIT", "8000")
	t.Setenv("MEMORY_REQUEST", "16384")
	t.Setenv("MEMORY_LIMIT", "16384")
}

func TestLoadWorkerlet(t *testing.T) {
	setWorkerEnv(t)
	c, err := LoadWorkerlet()
	if err != nil || c.ImageCache.MaxGiB != 200 || c.Listen != ":9090" || c.Capacity.CPULimitMilli != 8000 || c.AllowSuid || c.Capacity.EvictionMemoryAvailablePercent != 5 {
		t.Fatalf("defaults: %+v %v", c, err)
	}
	t.Setenv("WORKERLET_IMAGE_CACHE_MAX_GIB", "40")
	t.Setenv("WORKERLET_LOG_LEVEL", "debug")
	t.Setenv("WORKERLET_EVICTION_MEMORY_AVAILABLE_PERCENT", "0") // off
	t.Setenv("WORKERLET_ENVD_READY_WAIT", "30s")
	t.Setenv("SANDBOX_ALLOW_SUID", "true")
	t.Setenv("SANDBOX_SYS_ADMIN", "true")
	t.Setenv("SANDBOX_ALLOWED_PRIVATE_TCP", "10.20.30.40:443")
	t.Setenv("SANDBOX_DNS", "10.0.0.2, 10.0.0.3")
	t.Setenv("SANDBOX_ARGS", "/bin/sh  -c  true")
	t.Setenv("SANDBOX_ENV", "A=1 2\nB=3")
	c, err = LoadWorkerlet()
	if err != nil || c.ImageCache.MaxGiB != 40 || c.LogLevel != "debug" || c.Capacity.EvictionMemoryAvailablePercent != 0 || c.EnvdReadyWait.Seconds() != 30 ||
		!c.AllowSuid || !c.SandboxSysAdmin || c.ImageCache.PullTimeout.Minutes() != 10 ||
		c.AllowedPrivateTCP != "10.20.30.40:443" ||
		!slices.Equal(c.SandboxDNS, []string{"10.0.0.2", "10.0.0.3"}) ||
		!slices.Equal(c.SandboxArgs, []string{"/bin/sh", "-c", "true"}) ||
		!slices.Equal(c.SandboxEnv, []string{"A=1 2", "B=3"}) {
		t.Fatalf("env: %+v %v", c, err)
	}
}

func TestLoadWorkerletErrors(t *testing.T) {
	for env, val := range map[string]string{
		"WORKERLET_IMAGE_CACHE_MAX_GIB": "lots",
		"WORKERLET_ENVD_READY_WAIT":     "soon",
		"SANDBOX_ALLOW_SUID":            "maybe",
		"SANDBOX_SYS_ADMIN":             "2x",
		"WORKERLET_RESERVED_CPU_MILLI":  "9000", // not below the Pod's requests

		"WORKERLET_EVICTION_MEMORY_AVAILABLE_PERCENT": "26",
	} {
		setWorkerEnv(t)
		t.Setenv(env, val)
		if _, err := LoadWorkerlet(); err == nil {
			t.Errorf("%s=%s accepted", env, val)
		}
	}
	setWorkerEnv(t)
	t.Setenv("POD_UID", "")
	if _, err := LoadWorkerlet(); err == nil {
		t.Error("missing POD_UID accepted")
	}
}
