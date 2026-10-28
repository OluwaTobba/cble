package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestExitCodes(t *testing.T) {
	if got := exitCode(0); got != 0 {
		t.Fatalf("clean = %d, want 0", got)
	}
	for _, n := range []int{1, 7} {
		if got := exitCode(n); got != 2 {
			t.Fatalf("%d discrepancies = %d, want 2", n, got)
		}
	}
}

func TestRunRejectsArguments(t *testing.T) {
	var out, errOut bytes.Buffer
	code := run(func(string) (string, bool) { return "", false }, []string{"--fix"}, &out, &errOut)
	if code != exitError {
		t.Fatalf("exit = %d, want %d", code, exitError)
	}
	if out.Len() != 0 {
		t.Fatalf("stdout = %q, want empty", out.String())
	}
}

func TestRunRequiresReadonlyURL(t *testing.T) {
	var out, errOut bytes.Buffer
	env := map[string]string{"APP_ENV": "development"}
	code := run(func(k string) (string, bool) { v, ok := env[k]; return v, ok }, nil, &out, &errOut)
	if code != exitError {
		t.Fatalf("exit = %d, want %d", code, exitError)
	}
	if !strings.Contains(errOut.String(), "DATABASE_READONLY_URL is required") {
		t.Fatalf("stderr = %q", errOut.String())
	}
	if out.Len() != 0 {
		t.Fatalf("stdout = %q, want empty", out.String())
	}
}
