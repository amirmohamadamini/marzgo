package main

import "testing"

func TestBuildVersionPrefersLinkerValue(t *testing.T) {
	old := version
	t.Cleanup(func() { version = old })
	version = "0.1.0"
	if got := buildVersion(); got != "0.1.0" {
		t.Fatalf("buildVersion() = %q, want 0.1.0", got)
	}
	version = ""
	if got := buildVersion(); got == "" {
		t.Fatal("buildVersion() is empty without a linker value")
	}
}
