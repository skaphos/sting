// SPDX-License-Identifier: MIT
package config

import (
	"strings"
	"testing"
	"time"
)

func TestResolversShareUTCWindowPolicy(t *testing.T) {
	now := time.Date(2026, 7, 25, 12, 30, 0, 0, time.FixedZone("offset", -5*60*60))
	for _, tc := range []struct {
		name, since, until, window, wantSince, wantUntil, wantErr string
	}{
		{name: "default", wantSince: "2026-07-18T17:30:00Z", wantUntil: "2026-07-25T17:30:00Z"},
		{name: "window", window: "48h", wantSince: "2026-07-23T17:30:00Z", wantUntil: "2026-07-25T17:30:00Z"},
		{name: "explicit offsets override window", since: "2026-07-18T02:00:00+02:00", until: "2026-07-25T01:00:00-05:00", window: "invalid", wantSince: "2026-07-18T00:00:00Z", wantUntil: "2026-07-25T06:00:00Z"},
		{name: "date only until covers whole day", since: "2026-07-18", until: "2026-07-25", wantSince: "2026-07-18T00:00:00Z", wantUntil: "2026-07-25T23:59:59Z"},
		{name: "same-day date bounds are a full day", since: "2026-12-01", until: "2026-12-01", wantSince: "2026-12-01T00:00:00Z", wantUntil: "2026-12-01T23:59:59Z"},
		{name: "rfc3339 until unchanged", since: "2026-07-18", until: "2026-07-25T00:00:00Z", wantSince: "2026-07-18T00:00:00Z", wantUntil: "2026-07-25T00:00:00Z"},
		{name: "equal bounds", since: "2026-07-18T01:00:00+01:00", until: "2026-07-18T00:00:00Z", wantSince: "2026-07-18T00:00:00Z", wantUntil: "2026-07-18T00:00:00Z"},
		{name: "until first", since: "bad", until: "bad", wantErr: "until:"},
		{name: "since invalid", since: "bad", wantErr: "since:"},
		{name: "window invalid", window: "bad", wantErr: "window:"},
		{name: "reversed offsets", since: "2026-07-25T02:00:00+01:00", until: "2026-07-25T00:00:00Z", wantErr: "since (2026-07-25T02:00:00+01:00) is after until (2026-07-25T00:00:00Z)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Default()
			q, err := cfg.Resolve(Request{Author: "alice", Since: tc.since, Until: tc.until, Window: tc.window}, now)
			a, aerr := cfg.ResolveActivity(ActivityRequest{Repo: "a/b", Since: tc.since, Until: tc.until, Window: tc.window}, now)
			if tc.wantErr != "" {
				if err == nil || aerr == nil || err.Error() != aerr.Error() || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("inconsistent errors: query=%v activity=%v want=%s", err, aerr, tc.wantErr)
				}
				return
			}
			if err != nil || aerr != nil {
				t.Fatalf("query=%v activity=%v", err, aerr)
			}
			if q.Since != a.Since || q.Until != a.Until || q.Since.Location() != time.UTC || q.Until.Location() != time.UTC {
				t.Fatalf("window differs or not UTC: query=%+v activity=%+v", q, a)
			}
			if q.Since.Format(time.RFC3339) != tc.wantSince || q.Until.Format(time.RFC3339) != tc.wantUntil {
				t.Fatalf("got %s..%s, want %s..%s", q.Since, q.Until, tc.wantSince, tc.wantUntil)
			}
		})
	}
}

func TestDateOnlyUntilCoversWholeDay(t *testing.T) {
	now := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	cfg := Default()
	lastSecond := time.Date(2026, 5, 15, 23, 59, 59, 0, time.UTC)
	nextMidnight := time.Date(2026, 5, 16, 0, 0, 0, 0, time.UTC)

	q, err := cfg.Resolve(Request{Author: "alice", Since: "2026-05-01", Until: "2026-05-15"}, now)
	if err != nil {
		t.Fatal(err)
	}
	pq, err := cfg.ResolvePRs(PRRequest{Author: "alice", Since: "2026-05-01", Until: "2026-05-15"}, now)
	if err != nil {
		t.Fatal(err)
	}
	a, err := cfg.ResolveActivity(ActivityRequest{Repo: "a/b", Since: "2026-05-01", Until: "2026-05-15"}, now)
	if err != nil {
		t.Fatal(err)
	}
	for name, until := range map[string]time.Time{"query": q.Until, "prs": pq.Until, "activity": a.Until} {
		if until.Before(lastSecond) {
			t.Errorf("%s: until %s excludes 23:59:59 of the final day", name, until)
		}
		if !until.Before(nextMidnight) {
			t.Errorf("%s: until %s includes the next day's first instant", name, until)
		}
	}

	same, err := cfg.Resolve(Request{Author: "alice", Since: "2026-12-01", Until: "2026-12-01"}, now)
	if err != nil {
		t.Fatal(err)
	}
	if got := same.Until.Sub(same.Since); got != 24*time.Hour-time.Nanosecond {
		t.Errorf("same-day window width = %s, want a full day", got)
	}

	explicit, err := cfg.Resolve(Request{Author: "alice", Since: "2026-05-01", Until: "2026-05-15T00:00:00Z"}, now)
	if err != nil {
		t.Fatal(err)
	}
	if want := time.Date(2026, 5, 15, 0, 0, 0, 0, time.UTC); !explicit.Until.Equal(want) {
		t.Errorf("explicit RFC3339 until = %s, want %s", explicit.Until, want)
	}

	def, err := cfg.Resolve(Request{Author: "alice"}, now)
	if err != nil {
		t.Fatal(err)
	}
	if !def.Until.Equal(now) {
		t.Errorf("default until = %s, want now (%s)", def.Until, now)
	}
}
