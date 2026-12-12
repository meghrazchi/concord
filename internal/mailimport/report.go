package mailimport

import (
	"fmt"
	"io"
	"strings"
)

// OversizeMessage is a message left out because it exceeds the size cap.
type OversizeMessage struct {
	UID  uint32
	Size int64
}

// FailedMessage is a message that could not be copied.
type FailedMessage struct {
	UID    uint32
	Reason string
}

// FolderReport is the outcome for one source folder.
type FolderReport struct {
	Source      string
	Destination string
	// SkipReason is set when the folder was not imported.
	SkipReason string
	// Error is set when the folder could not be processed at all.
	Error string
	// UIDValidityReset is true when the source renumbered the folder and the
	// import restarted it, checking the destination for each message.
	UIDValidityReset bool
	// Pending is the number of messages that were to be copied (a dry run
	// counts them without copying).
	Pending     int
	PendingSize int64
	Copied      int
	CopiedBytes int64
	// Duplicates are messages already in the destination or already imported
	// from another Gmail label.
	Duplicates int
	Oversize   []OversizeMessage
	Failed     []FailedMessage
	// Infected are the messages the malware scan rejected; they were not
	// copied.
	Infected []InfectedMessage
	// Unscanned are the UIDs copied without a scan (--allow-unscanned).
	Unscanned []uint32
}

// Report is the outcome of a whole import.
type Report struct {
	DryRun  bool
	Folders []FolderReport
}

// Totals sums the per-folder counts.
func (r Report) Totals() FolderReport {
	var total FolderReport
	for index := range r.Folders {
		folder := &r.Folders[index]
		total.Pending += folder.Pending
		total.PendingSize += folder.PendingSize
		total.Copied += folder.Copied
		total.CopiedBytes += folder.CopiedBytes
		total.Duplicates += folder.Duplicates
		total.Oversize = append(total.Oversize, folder.Oversize...)
		total.Failed = append(total.Failed, folder.Failed...)
		total.Infected = append(total.Infected, folder.Infected...)
		total.Unscanned = append(total.Unscanned, folder.Unscanned...)
	}
	return total
}

// HasFailures is true when a message or a whole folder failed. Skipped
// folders, duplicates and oversize messages are not failures.
func (r Report) HasFailures() bool {
	for index := range r.Folders {
		if folder := &r.Folders[index]; len(folder.Failed) > 0 || folder.Error != "" {
			return true
		}
	}
	return false
}

// Write prints the report: one line per folder, the oversize and failed
// messages, and the totals.
func (r Report) Write(out io.Writer) {
	heading := "Import report"
	if r.DryRun {
		heading = "Dry run (nothing was copied)"
	}
	printf(out, "%s\n", heading)
	for index := range r.Folders {
		r.writeFolder(out, &r.Folders[index])
	}
	total := r.Totals()
	if r.DryRun {
		printf(out, "Total: %d to copy (%s), %d too large; each message copied is scanned for malware first\n",
			total.Pending, formatBytes(total.PendingSize), len(total.Oversize))
		return
	}
	printf(out, "Total: %d copied (%s), %d skipped as duplicates, %d too large, %d infected (not copied), %d failed\n",
		total.Copied, formatBytes(total.CopiedBytes), total.Duplicates, len(total.Oversize), len(total.Infected), len(total.Failed))
	if len(total.Unscanned) > 0 {
		printf(out, "WARNING: %d messages were copied WITHOUT a malware scan (--allow-unscanned); they are listed above\n", len(total.Unscanned))
	}
}

func (r Report) writeFolder(out io.Writer, folder *FolderReport) {
	switch {
	case folder.SkipReason != "":
		printf(out, "  %s: skipped (%s)\n", folder.Source, folder.SkipReason)
		return
	case folder.Error != "":
		printf(out, "  %s -> %s: FAILED (%s)\n", folder.Source, folder.Destination, folder.Error)
	case r.DryRun:
		printf(out, "  %s -> %s: %d to copy (%s), %d too large\n",
			folder.Source, folder.Destination, folder.Pending, formatBytes(folder.PendingSize), len(folder.Oversize))
	default:
		printf(out, "  %s -> %s: %d copied, %d duplicates, %d too large, %d infected, %d failed\n",
			folder.Source, folder.Destination, folder.Copied, folder.Duplicates, len(folder.Oversize), len(folder.Infected), len(folder.Failed))
	}
	if folder.UIDValidityReset {
		printf(out, "    note: the source renumbered this folder (UIDVALIDITY changed); it was restarted and checked against the destination by Message-ID\n")
	}
	for _, message := range folder.Oversize {
		printf(out, "    too large: UID %d (%s)\n", message.UID, formatBytes(message.Size))
	}
	for _, message := range folder.Infected {
		printf(out, "    INFECTED, not copied: UID %d (%s)\n", message.UID, message.Signature)
	}
	for _, uid := range folder.Unscanned {
		printf(out, "    UNSCANNED, copied anyway: UID %d\n", uid)
	}
	for _, message := range folder.Failed {
		printf(out, "    failed: UID %d: %s\n", message.UID, message.Reason)
	}
}

func printf(out io.Writer, format string, args ...any) {
	if _, err := fmt.Fprintf(out, format, args...); err != nil {
		return
	}
}

// formatBytes prints a size in binary units.
func formatBytes(size int64) string {
	const unit = 1024
	if size < unit {
		return fmt.Sprintf("%d B", size)
	}
	value := float64(size)
	units := []string{"KiB", "MiB", "GiB", "TiB"}
	var name string
	for _, name = range units {
		value /= unit
		if value < unit {
			break
		}
	}
	return strings.TrimSpace(fmt.Sprintf("%.1f %s", value, name))
}
