package main

import "testing"

func TestRequireBasicAuth(t *testing.T) {
	t.Setenv("CF_REQUIRE_BASIC", "")
	if err := requireBasicAuth(false, "", ""); err != nil {
		t.Fatalf("umbrel without basic auth: %v", err)
	}
	if err := requireBasicAuth(false, "umbrel", "secret"); err != nil {
		t.Fatalf("complete pair: %v", err)
	}
	if err := requireBasicAuth(false, "umbrel", ""); err == nil {
		t.Fatal("user without password was accepted")
	}
	if err := requireBasicAuth(true, "", ""); err == nil {
		t.Fatal("spawn-rclone without credentials was accepted")
	}
	t.Setenv("CF_REQUIRE_BASIC", "true")
	if err := requireBasicAuth(false, "umbrel", ""); err == nil {
		t.Fatal("standalone compose without a password was accepted")
	}
	if err := requireBasicAuth(false, "umbrel", "secret"); err != nil {
		t.Fatalf("standalone with both credentials: %v", err)
	}
}
