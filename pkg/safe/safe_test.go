package safe

import (
	"strings"
	"testing"
)

func TestCallTurnsPanicIntoError(t *testing.T) {
	err := Call("x", func() error { var m map[string]int; m["a"] = 1; return nil })
	if err == nil || !strings.Contains(err.Error(), "internal error in x") {
		t.Fatalf("err %v", err)
	}
	done := make(chan struct{})
	Go("y", func() { defer close(done); panic("boom") })
	<-done // the process is still alive
}
