package main

import "testing"

func TestProtocolAndArguments(t *testing.T) {
	if err := run([]string{"protocol"}); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{nil, {"protocol", "unexpected"}, {"install", "--unknown"}} {
		if err := run(args); err == nil {
			t.Fatalf("accepted %q", args)
		}
	}
}
