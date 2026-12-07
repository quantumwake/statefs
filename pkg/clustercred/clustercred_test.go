package clustercred

import (
	"net/http/httptest"
	"testing"
)

func TestStaticGatesWhenConfigured(t *testing.T) {
	c := NewStatic("secret")
	if !c.Enabled() {
		t.Fatal("configured credential reports disabled")
	}

	r := httptest.NewRequest("GET", "/", nil)
	if c.Verify(r) {
		t.Fatal("missing credential verified")
	}

	r.Header.Set(Header, "wrong")
	if c.Verify(r) {
		t.Fatal("wrong credential verified")
	}

	c.Attach(r)
	if !c.Verify(r) || !Presented(r) {
		t.Fatal("attached credential did not verify")
	}
}

func TestStaticOpenWhenEmpty(t *testing.T) {
	c := NewStatic("")
	r := httptest.NewRequest("GET", "/", nil)
	c.Attach(r)
	if c.Enabled() || !c.Verify(r) || Presented(r) {
		t.Fatal("open credential must verify everything and stamp nothing")
	}
}
