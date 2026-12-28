// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 noir017

package syncer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"gsyncer/internal/config"
	"gsyncer/internal/execx"
	"gsyncer/internal/schedule"
)

// stderr23 is rsync 3.x's stderr for an exit-23 run with an unreadable
// directory and unreadable files (format captured from a real run).
const stderr23 = `rsync: [sender] opendir "/home/u/apps/locked" failed: Permission denied (13)
rsync: [sender] send_files failed to open "/home/u/apps/auths/a.json": Permission denied (13)
rsync: [sender] send_files failed to open "/home/u/apps/auths/b.json": Permission denied (13)
rsync error: some files/attrs were not transferred (see previous errors) (code 23) at main.c(1394) [sender=3.5.0]
`

// stdout23 is the same run's stdout: the skip notice lands here, not on stderr,
// and can be glued to a progress line.
const stdout23 = `     33,958,730   6%    4.80MB/s    0:00:06 (xfr#420, ir-chk=1014/3363)IO error encountered -- skipping file deletion
Number of regular files transferred: 420
`

func TestTransferWarningParsesExit23(t *testing.T) {
	w := transferWarning(execx.Result{Code: 23, Stdout: stdout23, Stderr: stderr23}, "/home/u/apps")
	want := &Warning{Code: 23, Unreadable: 3, NoDelete: true,
		Paths: []string{"locked/", "auths/a.json", "auths/b.json"}}
	if !reflect.DeepEqual(w, want) {
		t.Fatalf("got %+v, want %+v", w, want)
	}
}

// Exit 24 (files vanished mid-transfer) is routine on a live tree: no warning.
func TestTransferWarningIgnoresExit24(t *testing.T) {
	if w := transferWarning(execx.Result{Code: 24, Stderr: `file has vanished: "/home/u/apps/x.tmp"`}, "/home/u/apps"); w != nil {
		t.Fatalf("exit 24 must not warn, got %+v", w)
	}
}

// Older rsync prints no role tag; duplicates count once; Paths is capped while
// Unreadable keeps the full count; paths outside remote_path stay absolute.
func TestTransferWarningOldFormatDedupAndCap(t *testing.T) {
	stderr := `rsync: send_files failed to open "/r/a": Permission denied (13)
rsync: send_files failed to open "/r/a": Permission denied (13)
rsync: readlink_stat("/r/b") failed: Permission denied (13)
rsync: read errors mapping "/r/c": Input/output error (5)
rsync: link_stat "/elsewhere/d" failed: No such file or directory (2)
rsync: [receiver] mkstemp "/dst/.e.XXXX" failed: Permission denied (13)`
	w := transferWarning(execx.Result{Code: 23, Stderr: stderr}, "/r/")
	if w.Unreadable != 4 || w.NoDelete {
		t.Fatalf("got %+v, want 4 unreadable, deletion not skipped", w)
	}
	if want := []string{"a", "b", "c"}; !reflect.DeepEqual(w.Paths, want) {
		t.Fatalf("paths = %q, want %q", w.Paths, want)
	}
	if got, want := w.Text(), "exit 23：4 个文件读不到（a、b、c…）"; got != want {
		t.Fatalf("text = %q, want %q", got, want)
	}
}

func TestWarningText(t *testing.T) {
	cases := []struct {
		w    Warning
		want string
	}{
		{Warning{Code: 23, Unreadable: 1, Paths: []string{"auths/a.json"}},
			"exit 23：1 个文件读不到（auths/a.json）"},
		{Warning{Code: 23, Unreadable: 1, Paths: []string{"locked/"}, NoDelete: true},
			"exit 23：1 个文件读不到（locked/）；rsync 因此跳过了整次删除，源端已删的文件会留在 current/"},
		{Warning{Code: 23}, "exit 23：部分文件没传成，详见运行日志"},
	}
	for _, c := range cases {
		if got := c.w.Text(); got != c.want {
			t.Errorf("Text() = %q, want %q", got, c.want)
		}
	}
}

func TestSummaryLine(t *testing.T) {
	clean := []Result{{Name: "a", OK: true}, {Name: "b", Err: errors.New("x")}}
	if got, want := SummaryLine(clean, 3400*time.Millisecond), "成功 1 / 失败 1 / 耗时 3.4s"; got != want {
		t.Fatalf("clean run summary = %q, want %q (unchanged format)", got, want)
	}
	mixed := []Result{
		{Name: "a", OK: true},
		{Name: "oracle", OK: true, Warning: &Warning{Code: 23, Unreadable: 7, Paths: []string{"x"}}},
		{Name: "c", Skipped: true},
	}
	want := "成功 1 / 警告 1 / 失败 0 / 跳过 1 / 耗时 1.0s · oracle exit 23：7 个文件读不到（x…）"
	if got := SummaryLine(mixed, time.Second); got != want {
		t.Fatalf("summary =\n%s\nwant\n%s", got, want)
	}
}

func exit23Runner() *execx.FakeRunner {
	return &execx.FakeRunner{Handler: func(name string, args []string) (execx.Result, error) {
		switch {
		case name == "rsync" && len(args) == 1 && args[0] == "--version":
			return execx.Result{Stdout: "rsync version 3"}, nil
		case name == "rsync":
			return execx.Result{
				Stdout: stdout23,
				Stderr: stderr23,
				Code:   23,
			}, errors.New("exit status 23")
		case name == "cp":
			return cpHardlinkFake(args)
		}
		return execx.Result{}, nil
	}}
}

// Exit 23 keeps the entry OK and snapshotted, but carries a Warning.
func TestSyncOneRsyncExit23Warns(t *testing.T) {
	s := okEntry(t)
	s.RemotePath = "/home/u/apps"
	d := config.Defaults{Retention: config.Retention{Recent: 5}}
	deps := Deps{Runner: exit23Runner(), FSType: ext4FS, Log: &captureLog{},
		Now: func() time.Time { return time.Date(2026, 6, 24, 3, 0, 0, 0, time.UTC) }}
	res := SyncOne(context.Background(), s, d, deps, false)
	if !res.OK || res.Err != nil || !res.Warned() {
		t.Fatalf("exit 23 should be OK with a warning, res = %+v", res)
	}
	if res.Warning.Unreadable != 3 || !res.Warning.NoDelete {
		t.Fatalf("warning = %+v", res.Warning)
	}
	if _, err := os.Stat(filepath.Join(s.LocalPath, "snapshots", "2026-06-24_030000")); err != nil {
		t.Fatalf("snapshot not created on warning path: %v", err)
	}
}

// A scheduled run with a warning is recorded as such, for `gsyncer status`; the
// next clean run clears it.
func TestTickRecordsWarning(t *testing.T) {
	e := newTickEnv(t, "5 3 * * *", config.OfflineForce)
	e.entry.RemotePath = "/home/u/apps"
	e.rsync = func() (execx.Result, error) {
		return execx.Result{Stderr: stderr23, Code: 23}, errors.New("exit status 23")
	}
	e.setState(schedule.State{NextRun: cstAt("2026-12-06 03:05:00")})
	r := e.tick("2026-12-06 03:05:01", false)
	if r.Event != TickRan || !r.Warned() {
		t.Fatalf("got %+v", r)
	}
	st := e.state()
	if st.LastResult != schedule.ResultWarning || st.LastWarning != r.Warning.Text() {
		t.Fatalf("state = %+v", st)
	}

	e.rsync = func() (execx.Result, error) { return execx.Result{}, nil }
	e.tick("2026-12-07 03:05:01", false)
	if st := e.state(); st.LastResult != schedule.ResultOK || st.LastWarning != "" {
		t.Fatalf("clean run should clear the warning, state = %+v", st)
	}
}
