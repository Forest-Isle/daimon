package main

import "testing"

func TestNormalizeMCPMemoryOwner(t *testing.T) {
	owner, err := normalizeMCPMemoryOwner(" u1 ", " s1 ")
	if err != nil || owner.UserID != "u1" || owner.SessionID != "s1" {
		t.Fatalf("owner=%+v err=%v", owner, err)
	}
	owner, err = normalizeMCPMemoryOwner("", "")
	if err != nil || owner.UserID != "" || owner.SessionID != "" {
		t.Fatalf("global-only owner=%+v err=%v", owner, err)
	}
	if _, err := normalizeMCPMemoryOwner("", "s1"); err == nil {
		t.Fatal("session-only MCP owner was accepted")
	}
}
