// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 noir017

package syncer

import (
	"fmt"
	"regexp"
	"strings"
	"time"

	"gsyncer/internal/execx"
)

// Warning describes an entry whose sync completed and was snapshotted, but
// whose transfer left something behind that a person should look at. A nil
// *Warning on a Result means a clean run.
type Warning struct {
	Code int `json:"code"` // rsync exit code
	// Unreadable counts the source files and directories rsync could not read;
	// Paths holds the first few, relative to remote_path where possible.
	Unreadable int      `json:"unreadable"`
	Paths      []string `json:"paths,omitempty"`
	// NoDelete: an I/O error made rsync skip --delete for the whole run, so
	// files deleted on the source stay in current/ until a clean run.
	NoDelete bool `json:"no_delete,omitempty"`
}

// maxWarnPaths caps Warning.Paths: enough to know where to look; the full
// stderr is in the run log.
const maxWarnPaths = 3

// unreadableRe matches rsync's per-path errors for source paths the sender
// could not read, capturing the operation and the quoted path. The "[sender] "
// role tag is optional: older rsync releases do not print it.
var unreadableRe = regexp.MustCompile(
	`^rsync: (?:\[sender\] )?(send_files failed to open|opendir|change_dir|link_stat|readlink_stat\(|read errors mapping) ?"(.*)"`)

// transferWarning extracts a Warning from a partial rsync transfer, or returns
// nil when the exit code is not worth one. Only exit 23 (some files could not
// be transferred) is: exit 24 (files vanished mid-transfer) is routine on a
// live source tree and would alert on every run.
//
// Both streams matter: per-path errors arrive on stderr, but rsync prints the
// "skipping file deletion" notice on stdout, sometimes glued to the end of a
// progress line.
func transferWarning(out execx.Result, remotePath string) *Warning {
	if out.Code != 23 {
		return nil
	}
	w := &Warning{Code: out.Code}
	const skipNotice = "skipping file deletion"
	w.NoDelete = strings.Contains(out.Stdout, skipNotice) || strings.Contains(out.Stderr, skipNotice)
	root := strings.TrimSuffix(remotePath, "/") + "/"
	seen := make(map[string]bool)
	for _, line := range strings.Split(out.Stderr, "\n") {
		m := unreadableRe.FindStringSubmatch(strings.TrimSpace(line))
		if m == nil {
			continue
		}
		p := m[2]
		if rel := strings.TrimPrefix(p, root); rel != p && rel != "" {
			p = rel
		}
		if m[1] == "opendir" || m[1] == "change_dir" {
			p = strings.TrimSuffix(p, "/") + "/"
		}
		if seen[p] {
			continue
		}
		seen[p] = true
		w.Unreadable++
		if len(w.Paths) < maxWarnPaths {
			w.Paths = append(w.Paths, p)
		}
	}
	return w
}

// Text renders w for a person, e.g.
// "exit 23：7 个文件读不到（a.json、b.json、c.json…）".
func (w Warning) Text() string {
	var b strings.Builder
	fmt.Fprintf(&b, "exit %d：", w.Code)
	if w.Unreadable > 0 {
		fmt.Fprintf(&b, "%d 个文件读不到（%s", w.Unreadable, strings.Join(w.Paths, "、"))
		if w.Unreadable > len(w.Paths) {
			b.WriteString("…")
		}
		b.WriteString("）")
	} else {
		b.WriteString("部分文件没传成，详见运行日志")
	}
	if w.NoDelete {
		b.WriteString("；rsync 因此跳过了整次删除，源端已删的文件会留在 current/")
	}
	return b.String()
}

// Warned reports whether r succeeded with a warning: the snapshot was taken,
// but the transfer left something behind.
func (r Result) Warned() bool { return r.OK && r.Warning != nil }

// CountsLine formats a run's outcome counts and duration, e.g.
// "成功 3 / 警告 1 / 失败 0 / 跳过 1 / 耗时 5.0s". Warned entries are counted
// apart from clean successes; 警告 and 跳过 appear only when non-zero, so a
// clean run reads as before.
func CountsLine(results []Result, dur time.Duration) string {
	ok, warn, fail, skip := 0, 0, 0, 0
	for _, r := range results {
		switch {
		case r.Warned():
			warn++
		case r.OK:
			ok++
		case r.Skipped:
			skip++
		default:
			fail++
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "成功 %d", ok)
	if warn > 0 {
		fmt.Fprintf(&b, " / 警告 %d", warn)
	}
	fmt.Fprintf(&b, " / 失败 %d", fail)
	if skip > 0 {
		fmt.Fprintf(&b, " / 跳过 %d", skip)
	}
	fmt.Fprintf(&b, " / 耗时 %.1fs", dur.Seconds())
	return b.String()
}

// WarningNotes returns one " · <name> <warning>" note per warned entry, to
// append to a summary line so summary.log says what went wrong, not just
// that something did.
func WarningNotes(results []Result) string {
	var b strings.Builder
	for _, r := range results {
		if r.Warned() {
			fmt.Fprintf(&b, " · %s %s", r.Name, r.Warning.Text())
		}
	}
	return b.String()
}

// SummaryLine is the one-line run summary written to summary.log.
func SummaryLine(results []Result, dur time.Duration) string {
	return CountsLine(results, dur) + WarningNotes(results)
}
