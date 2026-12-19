package r9

import (
	"strings"
	"testing"
	"time"

	"github.com/dlclark/regexp2/v2"
)

func TestProtectedLongTable(t *testing.T) {
	long := strings.Repeat("1. 2. 3. 4. ", 4000)
	for input, want := range map[string]bool{
		long: false, long + "animal care": true, "preiacuc": false,
		"X research permit": true, "X\nnew ETHICAL APPROVAL": true,
		"X accepted by": false, "X. accepted by": true,
	} {
		if got := rxHas(nonTargetPattern, input); got != want {
			t.Errorf("length %d: got %t, want %t", len(input), got, want)
		}
	}
}

func TestRegexTimeoutIsLocalToOnePaper(t *testing.T) {
	// Trigger a real regexp2 timeout without modifying any shared regexp.
	slow := regexp2.MustCompile(`^(a+)+$`, regexp2.None)
	slow.MatchTimeout = time.Millisecond
	prev := rx(nonTargetPattern)
	rxCache.Store(nonTargetPattern, slow)
	t.Cleanup(func() { rxCache.Store(nonTargetPattern, prev) })
	blocks := []Block{{"text": strings.Repeat("a", 100) + "!", "page_number": 1, "type": "text"}}
	if out, err := Clean(blocks); err != errRegex || len(out.Cleaned) != 0 {
		t.Fatal("expected a sanitized paper error without partial output")
	}
	rxCache.Store(nonTargetPattern, prev)
	if _, err := Clean(blocks); err != nil {
		t.Fatal("subsequent paper failed")
	}
}
