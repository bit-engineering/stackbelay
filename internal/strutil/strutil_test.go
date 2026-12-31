package strutil

import "testing"

func TestTail(t *testing.T) {
	if got := Tail("  hello\n"); got != "hello" {
		t.Errorf("Tail trims: %q", got)
	}
	long := string(make([]byte, 3000))
	got := Tail(long)
	if len(got) != 2003 || got[:3] != "..." {
		t.Errorf("Tail shortens to 2000 + marker: len=%d", len(got))
	}
	if got[3:] != long[1000:] {
		t.Error("Tail keeps the last 2000 bytes")
	}
	if got := Tail("short"); got != "short" {
		t.Errorf("Tail keeps short strings: %q", got)
	}
}
