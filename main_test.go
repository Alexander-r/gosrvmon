package main

import (
	"fmt"
	"testing"
	"time"
)

func TestGetCheckType(t *testing.T) {
	for host, want := range map[string]CheckType{
		"example.org": checkIcmp, "a": checkIcmp, "localhost": checkIcmp, "example.org.": checkIcmp,
		"my_host-1.local": checkIcmp, "8.8.8.8": checkIcmp, "::1": checkIcmp, "2606:2800:220:1::1946": checkIcmp,
		"example.org:80": checkTcp, "example.org:65535": checkTcp, "[::1]:80": checkTcp, "[fe80::1%eth0]:80": checkTcp,
		"http://example.org/?a=1&b=2": checkHttp, "https://[::1]:8443/": checkHttp,

		"": checkInvalid, "two words": checkInvalid, "a;b": checkInvalid, "-x": checkInvalid, "x-.org": checkInvalid,
		"a..b": checkInvalid, "example.org:0": checkInvalid, "example.org:65536": checkInvalid, "example.org:": checkInvalid,
		"http://": checkInvalid, "http:///path": checkInvalid,
	} {
		if got := getCheckType(host); got != want {
			t.Errorf("%q: got %d, want %d", host, got, want)
		}
	}
}

func TestNextTick(t *testing.T) {
	at := func(s int) time.Time { return time.Date(2026, 1, 2, 12, 0, s, 0, time.UTC) }
	equal(t, nextTick(at(5), time.Time{}, time.Minute), at(60))
	equal(t, nextTick(at(60), at(60), time.Minute), at(120))
	// Clock is a bit behind the timer, so it is still before the check that was already done
	equal(t, nextTick(at(59), at(60), time.Minute), at(120))
	// Clock was moved back
	equal(t, nextTick(at(5), at(3660), time.Minute), at(60))
}

func TestNegativeConfig(t *testing.T) {
	oldConfig, oldConfigStr := Config, *configStr
	t.Cleanup(func() { Config, *configStr = oldConfig, oldConfigStr })
	for _, cfg := range []string{
		`"Checks":{"Interval":%d}`, `"Checks":{"Timeout":%d}`, `"Checks":{"Retention":%d}`,
		`"Listen":{"ReadTimeout":%d}`, `"Listen":{"WriteTimeout":%d}`,
	} {
		for value, ok := range map[int]bool{-1: false, 0: true, 5: true} {
			Config = Configuration{}
			*configStr = "{" + fmt.Sprintf(cfg, value) + "}"
			if err := loadConfiguration(); (err == nil) != ok {
				t.Errorf("%s: %v", *configStr, err)
			}
		}
	}
}
