package main

import (
	"testing"
)

func TestHashUserID(t *testing.T) {
	h1 := hashUserID("uid-123")
	h2 := hashUserID("uid-123")
	h3 := hashUserID("uid-456")
	if len(h1) != 64 {
		t.Fatalf("hash length = %d, want 64", len(h1))
	}
	if h1 != h2 {
		t.Errorf("hash is not deterministic: %q != %q", h1, h2)
	}
	if h1 == h3 {
		t.Errorf("distinct inputs collided")
	}
}
