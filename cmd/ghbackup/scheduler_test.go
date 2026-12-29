package main

import (
	"slices"
	"testing"
	"time"
)

func TestBacklogCoalescesWithoutStarvation(t *testing.T) {
	var q schedule
	start := time.Date(2026, 11, 1, 4, 0, 0, 0, time.UTC)
	for i := range 180 {
		q.due(start.Add(time.Duration(i) * time.Minute))
	}
	if !slices.Equal(q, []string{"git", "metadata", "cleanup", "verify", "drill"}) {
		t.Fatal(q)
	}
}
