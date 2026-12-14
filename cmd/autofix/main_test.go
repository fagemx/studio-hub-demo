package main

import (
	"os"
	"reflect"
	"testing"
)

func TestSplitCommandArgs(t *testing.T) {
	t.Parallel()

	got, err := splitCommandArgs(`go test "./internal/project/..." -run 'TestFoo Bar'`)
	if err != nil {
		t.Fatalf("splitCommandArgs failed: %v", err)
	}
	want := []string{"go", "test", "./internal/project/...", "-run", "TestFoo Bar"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v, want %#v", got, want)
	}

	if _, err := splitCommandArgs(`go test "unterminated`); err == nil {
		t.Fatalf("expected error for unterminated quote")
	}
}

func TestParseNoSpendEnvFailClosed(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		val  string
		want bool
	}{
		{name: "empty", val: "", want: true},
		{name: "whitespace", val: "  \t\n ", want: true},
		{name: "one", val: "1", want: true},
		{name: "true lowercase", val: "true", want: true},
		{name: "TRUE uppercase", val: "TRUE", want: true},
		{name: "YES uppercase", val: "YES", want: true},
		{name: "on", val: "on", want: true},
		{name: "garbage fails closed", val: "garbage", want: true},
		{name: "zero opts out", val: "0", want: false},
		{name: "false opts out", val: "false", want: false},
		{name: "NO opts out", val: "NO", want: false},
		{name: "off opts out", val: "off", want: false},
		{name: "trimmed false opts out", val: "  FaLsE  ", want: false},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := parseNoSpendEnv(tc.val); got != tc.want {
				t.Fatalf("parseNoSpendEnv(%q) = %v, want %v", tc.val, got, tc.want)
			}
		})
	}
}

func TestParseNoSpendEnvWhenUnset(t *testing.T) {
	// Verify unset STUDIO_NO_SPEND fails closed to true.
	orig, existed := os.LookupEnv("STUDIO_NO_SPEND")
	if err := os.Unsetenv("STUDIO_NO_SPEND"); err != nil {
		t.Fatalf("unset STUDIO_NO_SPEND: %v", err)
	}
	t.Cleanup(func() {
		if existed {
			_ = os.Setenv("STUDIO_NO_SPEND", orig)
		} else {
			_ = os.Unsetenv("STUDIO_NO_SPEND")
		}
	})

	if !parseNoSpendEnv(os.Getenv("STUDIO_NO_SPEND")) {
		t.Fatalf("expected unset STUDIO_NO_SPEND to fail closed to true")
	}
}
