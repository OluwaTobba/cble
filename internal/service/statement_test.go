package service

import (
	"encoding/base64"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestCursorRoundTrip(t *testing.T) {
	asOf := time.Date(2026, 3, 10, 12, 0, 0, 123456000, time.UTC)
	w := window{account: uuid.New(), f: 4, t: 9, after: 6, from: "2026-03-01", to: "2026-03-10", asOf: asOf}
	token, err := encodeCursor(w)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if len(token) > maxCursorBytes {
		t.Fatalf("cursor is %d bytes, over the %d limit", len(token), maxCursorBytes)
	}
	c, err := decodeCursor(token)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if *c.A != w.account || *c.F != 4 || *c.T != 9 || *c.After != 6 || c.From != "2026-03-01" || c.To != "2026-03-10" {
		t.Fatalf("round trip lost fields: %+v", c)
	}
	got, err := time.Parse(time.RFC3339Nano, c.AsOf)
	if err != nil || !got.Equal(asOf) {
		t.Fatalf("as_of = %v (%v), want %v", got, err, asOf)
	}
}

func TestDecodeCursorRejects(t *testing.T) {
	account := uuid.New()
	build := func(body string) string { return base64.RawURLEncoding.EncodeToString([]byte(body)) }
	cases := map[string]string{
		"too long":      strings.Repeat("A", maxCursorBytes+1),
		"not base64":    "@@@",
		"not json":      build("nope"),
		"trailing":      build(`{"v":1}x`),
		"unknown field": build(`{"v":1,"a":"` + account.String() + `","f":0,"t":0,"after":0,"as_of":"x","z":1}`),
		"no version":    build(`{"a":"` + account.String() + `","f":0,"t":0,"after":0,"as_of":"x"}`),
		"no account":    build(`{"v":1,"f":0,"t":0,"after":0,"as_of":"x"}`),
		"bad from":      build(`{"v":1,"a":"` + account.String() + `","f":0,"t":0,"after":0,"from":"2026-02-30","as_of":"x"}`),
	}
	for name, raw := range cases {
		_, err := decodeCursor(raw)
		var se *Error
		if !errors.As(err, &se) || se.Code != "INVALID_CURSOR" || se.Status != http.StatusBadRequest {
			t.Fatalf("%s: err = %v, want 400 INVALID_CURSOR", name, err)
		}
	}
}

func TestParseDateIsStrict(t *testing.T) {
	for _, ok := range []string{"2026-03-01", "2024-02-29"} {
		if _, has, err := parseDate(ok); err != nil || !has {
			t.Fatalf("%s rejected: %v", ok, err)
		}
	}
	for _, bad := range []string{"2026-02-30", "2025-02-29", "2026-3-1", "2026/03/01", "2026-03-01 "} {
		_, _, err := parseDate(bad)
		var se *Error
		if !errors.As(err, &se) || se.Code != "INVALID_DATE" {
			t.Fatalf("%q: err = %v, want INVALID_DATE", bad, err)
		}
	}
	if _, has, err := parseDate(""); err != nil || has {
		t.Fatalf("empty date: has=%v err=%v", has, err)
	}
}

func TestPageLimitBounds(t *testing.T) {
	if n, err := pageLimit(""); err != nil || n != defaultPageSize {
		t.Fatalf("default = %d, %v", n, err)
	}
	if n, err := pageLimit("200"); err != nil || n != 200 {
		t.Fatalf("200 = %d, %v", n, err)
	}
	for _, bad := range []string{"0", "201", "+5", "5 ", "x"} {
		if _, err := pageLimit(bad); err == nil {
			t.Fatalf("%q accepted", bad)
		}
	}
}
