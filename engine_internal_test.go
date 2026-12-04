package carrier

import (
	"net"
	"testing"
	"time"
)

func TestNilResolverIsTheSystemResolver(t *testing.T) {
	var e Engine
	if e.resolver() != Resolver(net.DefaultResolver) {
		t.Errorf("resolver() = %v, want net.DefaultResolver", e.resolver())
	}
}

func TestNilErrorHasAMessage(t *testing.T) {
	var e *Error
	if got := e.Error(); got == "" {
		t.Error("(*Error)(nil).Error() is empty")
	}
}

func TestMaxSignalPauseIsTheLongestRulePause(t *testing.T) {
	var longest time.Duration
	for _, r := range shapingRules {
		longest = max(longest, r.pause)
	}
	if longest != MaxSignalPause {
		t.Errorf("MaxSignalPause = %s, the longest rule pause is %s", MaxSignalPause, longest)
	}
}
