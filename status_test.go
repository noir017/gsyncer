// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 noir017

package main

import (
	"strings"
	"testing"
	"time"

	"gsyncer/internal/config"
	"gsyncer/internal/schedule"
)

func TestComputeStatusNoSnapshots(t *testing.T) {
	now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	st := computeStatus("web", "hardlink", nil, now, 26)
	if st.Count != 0 || st.Latest != "" || !st.Stale {
		t.Fatalf("no-snapshot status = %+v", st)
	}
}

func TestComputeStatusFreshNotStale(t *testing.T) {
	now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	times := []time.Time{now.Add(-2 * time.Hour)}
	st := computeStatus("web", "btrfs", times, now, 26)
	if st.Stale {
		t.Fatalf("2h-old should not be stale: %+v", st)
	}
	if st.Count != 1 || st.AgeHours < 1.9 || st.AgeHours > 2.1 {
		t.Fatalf("age wrong: %+v", st)
	}
}

func TestComputeStatusOldIsStale(t *testing.T) {
	now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	times := []time.Time{now.Add(-48 * time.Hour)}
	st := computeStatus("web", "hardlink", times, now, 26)
	if !st.Stale {
		t.Fatalf("48h-old should be stale: %+v", st)
	}
}

func TestComputeStatusThresholdZeroNeverStale(t *testing.T) {
	now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	if computeStatus("a", "hardlink", nil, now, 0).Stale {
		t.Fatal("threshold 0 must not flag missing snapshots stale")
	}
	old := []time.Time{now.Add(-1000 * time.Hour)}
	if computeStatus("b", "hardlink", old, now, 0).Stale {
		t.Fatal("threshold 0 must not flag old snapshots stale")
	}
}

func TestComputeStatusPicksNewest(t *testing.T) {
	now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	times := []time.Time{
		time.Date(2026, 6, 30, 3, 0, 0, 0, time.UTC),
		time.Date(2026, 7, 1, 3, 0, 0, 0, time.UTC), // newest
		time.Date(2026, 6, 29, 3, 0, 0, 0, time.UTC),
	}
	st := computeStatus("web", "hardlink", times, now, 26)
	if st.Latest != "2026-07-01_030000" {
		t.Fatalf("latest = %q", st.Latest)
	}
}

// A scheduled run that warned shows up in status: in the NOTE column of the
// table, and as last_warning in --json.
func TestStatusShowsLastWarning(t *testing.T) {
	now := time.Date(2026, 12, 6, 9, 0, 0, 0, time.Local)
	store := schedule.Store{Dir: t.TempDir()}
	warn := "exit 23：7 个文件读不到（auths/a.json…）"
	if err := store.Save("oracle-apps", schedule.State{
		Schedule: "5 3 * * *", NextRun: time.Date(2026, 12, 7, 3, 5, 0, 0, time.Local),
		LastResult: schedule.ResultWarning, LastWarning: warn,
	}); err != nil {
		t.Fatal(err)
	}
	st := EntryStatus{Name: "oracle-apps"}
	applySchedule(&st, config.Sync{Name: "oracle-apps", Schedule: "5 3 * * *"}, config.Defaults{}, store, now)
	if st.LastWarning != warn {
		t.Fatalf("last_warning = %q", st.LastWarning)
	}
	var b strings.Builder
	writeStatusTable(&b, []EntryStatus{st})
	if !strings.Contains(b.String(), "上次排程运行有警告："+warn) {
		t.Fatalf("table lacks the warning:\n%s", b.String())
	}
}
