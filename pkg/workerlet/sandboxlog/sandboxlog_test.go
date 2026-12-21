package sandboxlog

import (
	"strings"
	"testing"
)

func TestRotateAndTail(t *testing.T) {
	dir := t.TempDir()
	f, err := Create(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for i := 0; i < 10; i++ {
		f.WriteString("old line\n")
	}
	if ok, err := Rotate(dir, 50); !ok || err != nil {
		t.Fatalf("rotate %v %v", ok, err)
	}
	f.WriteString("new 1\nnew 2\n") // O_APPEND: lands at the start of the truncated file
	b, truncated, err := Tail(dir, 1<<20)
	if err != nil || !truncated || !strings.HasSuffix(string(b), "old line\nnew 1\nnew 2\n") {
		t.Fatalf("tail %q %v %v", b, truncated, err)
	}
	b, truncated, _ = Tail(dir, 8)
	if string(b) != "new 2\n" || !truncated {
		t.Fatalf("short tail %q %v", b, truncated)
	}
	if ok, _ := Rotate(dir, 1<<20); ok {
		t.Fatal("rotated below the cap")
	}
	if got := LastLines([]byte("a\nb\nc\n"), 2); got != "b\nc" {
		t.Fatalf("lastLines %q", got)
	}
}
