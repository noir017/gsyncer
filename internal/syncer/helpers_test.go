// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 noir017

package syncer

import (
	"strings"
	"testing"

	"gsyncer/internal/config"
)

func TestParseStats(t *testing.T) {
	out := `
Number of files: 100
Number of regular files transferred: 12
Total file size: 999 bytes
Total transferred file size: 3456 bytes
`
	files, bytes := parseStats(out)
	if files != 12 || bytes != 3456 {
		t.Fatalf("files=%d bytes=%d", files, bytes)
	}
}

func TestSSHOptArg(t *testing.T) {
	got := sshOptArg("/k", 2222, false, "/cfg/known_hosts")
	if !strings.Contains(got, "ssh -p 2222") ||
		!strings.Contains(got, "-i /k") ||
		!strings.Contains(got, "BatchMode=yes") ||
		!strings.Contains(got, "ConnectTimeout=10") ||
		!strings.Contains(got, "StrictHostKeyChecking=accept-new") ||
		!strings.Contains(got, "UserKnownHostsFile=/cfg/known_hosts") ||
		!strings.Contains(got, "GlobalKnownHostsFile=/dev/null") {
		t.Fatalf("opt arg = %q", got)
	}
	strict := sshOptArg("/k", 22, true, "/cfg/known_hosts")
	if !strings.Contains(strict, "StrictHostKeyChecking=yes") {
		t.Fatalf("strict opt = %q", strict)
	}
	// No known_hosts configured -> neither option should appear.
	none := sshOptArg("/k", 22, false, "")
	if strings.Contains(none, "UserKnownHostsFile") || strings.Contains(none, "GlobalKnownHostsFile") {
		t.Fatalf("unexpected known_hosts opts = %q", none)
	}
}

func TestBuildRsyncArgs(t *testing.T) {
	s := config.Sync{
		User: "u", Host: "h", RemotePath: "/src", Ignore: []string{"*.log"},
	}
	args := buildRsyncArgs(s, 22, "/local/current", "/cfg/known_hosts", rsyncOpts{})
	j := strings.Join(args, " ")
	if !strings.Contains(j, "-a") || !strings.Contains(j, "--delete") ||
		!strings.Contains(j, "--info=stats2") || !strings.Contains(j, "--timeout 300") {
		t.Fatalf("missing base flags: %v", args)
	}
	if !contains(args, "-s") {
		t.Fatalf("missing --protect-args (-s): %v", args)
	}
	if !contains(args, "--numeric-ids") {
		t.Fatalf("missing --numeric-ids: %v", args)
	}
	if !contains(args, "--partial") || !contains(args, "--partial-dir=.gsyncer-partial") {
		t.Fatalf("missing --partial / --partial-dir: %v", args)
	}
	if !strings.Contains(j, "UserKnownHostsFile=/cfg/known_hosts") {
		t.Fatalf("known_hosts not threaded into -e: %v", args)
	}
	// The partial-dir exclude must precede the user's own filters (rsync is
	// first-match-wins) so nothing can pull the staging dir into the mirror.
	if !strings.Contains(j, "--filter - /.gsyncer-partial/") {
		t.Fatalf("missing partial-dir exclude filter: %v", args)
	}
	if strings.Index(j, "--filter - /.gsyncer-partial/") > strings.Index(j, "--filter - *.log") {
		t.Fatalf("partial-dir exclude must come before user filters: %v", args)
	}
	if !strings.Contains(j, "--filter - *.log") {
		t.Fatalf("missing filter: %v", args)
	}
	if !strings.Contains(j, "u@h:/src/") || !strings.Contains(j, "/local/current/") {
		t.Fatalf("missing src/dst with trailing slash: %v", args)
	}
	if contains(args, "-z") {
		t.Fatalf("compress should be off by default: %v", args)
	}
	if strings.Contains(j, " -n") {
		t.Fatalf("dry-run should be off: %v", args)
	}
	if strings.Contains(j, "--bwlimit") {
		t.Fatalf("bwlimit 0 should add no flag: %v", args)
	}
	if contains(args, "--remove-source-files") {
		t.Fatalf("remove-source-files must be opt-in: %v", args)
	}
	dry := buildRsyncArgs(s, 22, "/local/current", "/cfg/known_hosts", rsyncOpts{dryRun: true})
	if !contains(dry, "-n") {
		t.Fatalf("dry-run flag missing: %v", dry)
	}
	// compress=true adds -z.
	comp := buildRsyncArgs(s, 22, "/local/current", "/cfg/known_hosts", rsyncOpts{compress: true})
	if !contains(comp, "-z") {
		t.Fatalf("compress flag -z missing when enabled: %v", comp)
	}
}

// Archive mode must drop --delete: current/ is the archive, so a file leaving
// the remote (which, with removeSource, is every file just pulled) must not
// propagate into the local copy.
func TestBuildRsyncArgsArchiveDropsDelete(t *testing.T) {
	s := config.Sync{User: "u", Host: "h", RemotePath: "/src"}
	args := buildRsyncArgs(s, 22, "/local/current", "", rsyncOpts{archive: true})
	if contains(args, "--delete") {
		t.Fatalf("archive mode must not pass --delete: %v", args)
	}
	// Everything else about the transfer is unchanged.
	for _, want := range []string{"-a", "-s", "--numeric-ids", "--partial"} {
		if !contains(args, want) {
			t.Fatalf("archive mode dropped %q: %v", want, args)
		}
	}
	// Mirror mode (the zero value) still deletes.
	if !contains(buildRsyncArgs(s, 22, "/local/current", "", rsyncOpts{}), "--delete") {
		t.Fatal("mirror mode must keep --delete")
	}
}

// Remote source deletion goes through rsync's own --remove-source-files, which
// deletes a file only once its transfer is verified — no reimplementation of
// "which files made it across".
func TestBuildRsyncArgsRemoveSourceFiles(t *testing.T) {
	s := config.Sync{User: "u", Host: "h", RemotePath: "/src"}
	args := buildRsyncArgs(s, 22, "/local/current", "", rsyncOpts{archive: true, removeSource: true})
	if !contains(args, "--remove-source-files") {
		t.Fatalf("missing --remove-source-files: %v", args)
	}
	if contains(args, "--delete") {
		t.Fatalf("archive + remove-source must not pass --delete: %v", args)
	}
}

// A dry run must be read-only on the remote too: -n makes rsync's own
// --remove-source-files a no-op, so the preview reports what it would delete
// without deleting it.
func TestBuildRsyncArgsDryRunRemoveSourceIsNoOp(t *testing.T) {
	s := config.Sync{User: "u", Host: "h", RemotePath: "/src"}
	args := buildRsyncArgs(s, 22, "/local/current", "", rsyncOpts{
		archive: true, removeSource: true, dryRun: true,
	})
	if !contains(args, "-n") {
		t.Fatalf("dry-run must pass -n so --remove-source-files does not delete: %v", args)
	}
}

func TestEffectiveCompress(t *testing.T) {
	tru, fls := true, false
	// entry override wins in both directions
	if !(config.Sync{Compress: &tru}).EffectiveCompress(config.Defaults{Compress: false}) {
		t.Fatal("entry compress=true should win over default false")
	}
	if (config.Sync{Compress: &fls}).EffectiveCompress(config.Defaults{Compress: true}) {
		t.Fatal("entry compress=false should win over default true")
	}
	// no override -> falls back to default
	if !(config.Sync{}).EffectiveCompress(config.Defaults{Compress: true}) {
		t.Fatal("nil override should fall back to default true")
	}
	if (config.Sync{}).EffectiveCompress(config.Defaults{Compress: false}) {
		t.Fatal("nil override should fall back to default false")
	}
}

func TestBuildRsyncArgsBwlimit(t *testing.T) {
	s := config.Sync{User: "u", Host: "h", RemotePath: "/src"}
	args := buildRsyncArgs(s, 22, "/local/current", "", rsyncOpts{bwlimit: 500})
	if !strings.Contains(strings.Join(args, " "), "--bwlimit 500") {
		t.Fatalf("bwlimit not passed through: %v", args)
	}
}

func TestBuildRsyncArgsRsyncPath(t *testing.T) {
	s := config.Sync{User: "u", Host: "h", RemotePath: "/r", RsyncPath: "sudo -n rsync"}
	args := buildRsyncArgs(s, 22, "/local/current", "", rsyncOpts{})
	if !contains(args, "--rsync-path=sudo -n rsync") {
		t.Fatalf("rsync_path must become one --rsync-path argument, got %q", args)
	}
	s.RsyncPath = ""
	for _, a := range buildRsyncArgs(s, 22, "/local/current", "", rsyncOpts{}) {
		if strings.HasPrefix(a, "--rsync-path") {
			t.Fatalf("unset rsync_path must not add %q", a)
		}
	}
}

func TestEffectiveBwlimit(t *testing.T) {
	d := config.Defaults{Bwlimit: 100}
	if got := (config.Sync{}).EffectiveBwlimit(d); got != 100 {
		t.Fatalf("inherit default: got %d, want 100", got)
	}
	if got := (config.Sync{Bwlimit: 250}).EffectiveBwlimit(d); got != 250 {
		t.Fatalf("entry override: got %d, want 250", got)
	}
}

func contains(ss []string, want string) bool {
	for _, s := range ss {
		if s == want {
			return true
		}
	}
	return false
}
