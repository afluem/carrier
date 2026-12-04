package carrier

import (
	"net"
	"testing"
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
