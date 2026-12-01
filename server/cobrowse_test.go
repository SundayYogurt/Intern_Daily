package main

import (
	"testing"
	"time"
)

func TestCobrowseExpiry(t *testing.T) {
	now := time.Now()
	cobrowse.Lock()
	cobrowse.m = map[string]*cobrowseSession{
		"p":    {ID: "p", Status: "pending", Created: now.Add(-3 * time.Minute)},
		"a":    {ID: "a", Status: "active", Created: now, Started: now, LastFrame: now.Add(-time.Minute), HTML: "<p>x</p>"},
		"ok":   {ID: "ok", Status: "active", Created: now, Started: now, LastFrame: now},
		"long": {ID: "long", Status: "active", Created: now.Add(-31 * time.Minute), Started: now.Add(-31 * time.Minute), LastFrame: now},
	}
	ended := expireLocked(now)
	got := map[string]string{}
	for id, s := range cobrowse.m {
		got[id] = s.Status + "/" + s.EndReason
	}
	html := cobrowse.m["a"].HTML
	cobrowse.m = map[string]*cobrowseSession{}
	cobrowse.Unlock()
	if got["p"] != "declined/timeout" || got["a"] != "ended/timeout" || got["ok"] != "active/" || got["long"] != "ended/timeout" {
		t.Fatalf("unexpected states: %v", got)
	}
	if len(ended) != 2 || html != "" {
		t.Fatalf("ended=%d html=%q (snapshot must be dropped when a session ends)", len(ended), html)
	}
}
