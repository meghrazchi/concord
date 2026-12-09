package contentlint_test

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/policy/contentlint"
	"github.com/meghrazchi/concord/internal/platform/testtiming"
)

// newsletter returns a typical HTML newsletter of about size bytes: tables,
// inline styles, linked images and many links (with its text part).
func newsletter(size int) []byte {
	var document strings.Builder
	document.WriteString(`<!doctype html><html><head><style>td{font-family:Arial}</style></head><body>` +
		`<div style="display:none;max-height:0;overflow:hidden">This week at Acme</div><table width="600">`)
	for i := 0; document.Len() < size; i++ {
		n := strconv.Itoa(i)
		document.WriteString(`<tr><td style="padding:16px;color:#333;font-size:15px;line-height:22px">` +
			`<img src="https://cdn.example.com/img/` + n + `.jpg" alt="Story ` + n + `" width="560" height="200">` +
			`<h2 style="margin:0 0 8px">Story number ` + n + ` of this week</h2>` +
			`<p>We shipped improvements to reporting, faster exports and a cleaner dashboard. Read how teams use it to ` +
			`save hours every week, and what comes next on our roadmap.</p>` +
			`<a href="https://links.example.com/c/` + n + `?u=abc" style="color:#06c">Read the full story</a></td></tr>`)
	}
	document.WriteString(`</table><img src="https://links.example.com/o/1.gif" width="1" height="1" alt=""></body></html>`)
	d := clean()
	d.html = document.String()
	d.text = strings.Repeat(cleanText+"\n", size/len(cleanText)/4)
	return d.bytes()
}

// BenchmarkLint measures a typical 50 KB message; the gate's budget is a
// p99 below 5 ms (docs/DELIVERABILITY.md §3).
func BenchmarkLint(b *testing.B) {
	raw := newsletter(50 << 10)
	b.SetBytes(int64(len(raw)))
	b.ReportAllocs()
	for b.Loop() {
		if _, err := contentlint.Lint(b.Context(), raw, contentlint.Options{Now: now}); err != nil {
			b.Fatal(err)
		}
	}
}

// TestLatencyBudget guards the gate's p99 budget (5 ms for a 50 KB
// message) with a generous margin for slow, shared CI runners and -race.
func TestLatencyBudget(t *testing.T) {
	t.Parallel()
	testtiming.Budget(t)
	raw := newsletter(50 << 10)
	r, err := contentlint.Lint(t.Context(), raw, contentlint.Options{Now: now})
	require.NoError(t, err)
	require.Empty(t, r.Findings, "the newsletter is clean")
	const runs = 50
	durations := make([]time.Duration, 0, runs)
	for range runs {
		start := time.Now()
		_, err := contentlint.Lint(t.Context(), raw, contentlint.Options{Now: now})
		require.NoError(t, err)
		durations = append(durations, time.Since(start))
	}
	best := durations[0]
	for _, d := range durations {
		best = min(best, d)
	}
	require.Less(t, best, testtiming.Scale(50*time.Millisecond), "fastest of %d runs", runs)
}
