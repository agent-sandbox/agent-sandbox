package workerlet

import (
	"testing"

	"github.com/agent-sandbox/agent-sandbox/pkg/workerapi"
)

func TestAnomalies(t *testing.T) {
	a := NewAnomalies()
	for i := 0; i < maxAnomalies+5; i++ {
		a.Record(workerapi.WorkerAnomaly{Kind: workerapi.AnomalySandboxExited})
	}
	all := a.Since(0)
	if len(all) != maxAnomalies || all[0].Seq != 6 || all[len(all)-1].Seq != maxAnomalies+5 {
		t.Fatalf("kept %d, first %d", len(all), all[0].Seq)
	}
	if got := a.Since(maxAnomalies + 3); len(got) != 2 {
		t.Fatalf("since: %d", len(got))
	}
	var nilA *Anomalies
	nilA.Record(workerapi.WorkerAnomaly{})
	if len(nilA.Since(0)) != 0 {
		t.Fatal("nil")
	}
}
