package claudecode

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/harmflow/harmflow-app/daemon/internal/domain"
	"github.com/harmflow/harmflow-app/daemon/internal/ports"
)

// The shape of `claude -p "/usage"` as Claude Code 2.1.309 prints it, around its plan windows.
const usageReport = `You are currently using your subscription to power your Claude Code usage

Current session: 100% used · resets Oct 27 at 1:39pm (Europe/Lisbon)
Current week (all models): 20% used · resets Oct 28 at 6pm (Europe/Lisbon)

What's contributing to your limits usage?
Last 24h · 720 requests · 16 sessions
  96%  Start fresh when you switch tasks · run /clear
`

// quotaStandIn is a CLI that answers `-p /usage` with the script's output, and any other call with nothing.
func quotaStandIn(t *testing.T, script string) ports.HarnessInfo {
	t.Helper()
	path := filepath.Join(tempDir(t), "claude")
	body := "#!/bin/sh\n[ \"$1 $2\" = \"-p /usage\" ] || exit 2\n" + script + "\n"
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return ports.HarnessInfo{ID: ID, Detected: true, Path: path, Readiness: "ready"}
}

// The usage report gives one window per plan window it prints, its reset in the CLI's own words; a report that names
// none, or a command that fails, is a quota that cannot be read.
func TestReadQuota(t *testing.T) {
	a := &Adapter{Home: tempDir(t)}
	q, err := a.ReadQuota(t.Context(), quotaStandIn(t, "cat <<'EOF'\n"+usageReport+"EOF"))
	if err != nil {
		t.Fatalf("ReadQuota = %v", err)
	}
	want := []domain.QuotaWindow{
		{Name: "Current session", UsedPercent: 100, Resets: "Oct 27 at 1:39pm (Europe/Lisbon)"},
		{Name: "Current week (all models)", UsedPercent: 20, Resets: "Oct 28 at 6pm (Europe/Lisbon)"},
	}
	if len(q.Windows) != len(want) || q.Windows[0] != want[0] || q.Windows[1] != want[1] {
		t.Errorf("ReadQuota windows = %+v, want %+v", q.Windows, want)
	}
	if w, exhausted := q.Exhausted(); !exhausted || w.Name != "Current session" {
		t.Errorf("Exhausted() = %+v, %v, want the session window", w, exhausted)
	}

	for _, c := range []struct{ name, script, key string }{
		{"a report of another shape", "echo 'Usage: nothing to show'", "quota_report_unrecognized"},
		{"a command that fails", "echo 'Error: not logged in' >&2; exit 1", "command_failed"},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, err := a.ReadQuota(t.Context(), quotaStandIn(t, c.script))
			if got := domain.TextOf(err); err == nil || got.Key != c.key {
				t.Errorf("ReadQuota = %v (%s), want %s", err, got.Key, c.key)
			}
		})
	}
}

// harmflow-app#1254: under a long-lived token the usage report holds no plan window, so with the saved token signing
// the installation in, the report is read without it, on the CLI's own sign-in. With no such sign-in, the error says
// that the token cannot read the quota; a report of an unknown shape is still one, and a custom entry with its own
// token, and a read that runs out of time, are left as they were.
func TestReadQuotaWithSavedToken(t *testing.T) {
	// The stand-in prints no plan window while the token is in its environment, as Claude Code 2.1.341 does, and the
	// report of its own sign-in otherwise.
	signedIn := "if [ -n \"$" + tokenVariable + "\" ]; then echo 'Usage of your token'; exit 0; fi\ncat <<'EOF'\n" +
		usageReport + "EOF"
	signedOut := "if [ -n \"$" + tokenVariable + "\" ]; then echo 'Usage of your token'; exit 0; fi\n" +
		"echo 'Not logged in · Please run /login' >&2; exit 1"
	unknownOwn := "if [ -n \"$" + tokenVariable + "\" ]; then echo 'Usage of your token'; exit 0; fi\necho 'Usage: nothing to show'"

	a := &Adapter{Home: tempDir(t)}
	a.UseToken("saved")
	q, err := a.ReadQuota(t.Context(), quotaStandIn(t, signedIn))
	if err != nil || len(q.Windows) != 2 || q.Windows[0].UsedPercent != 100 {
		t.Errorf("ReadQuota with a token saved and a CLI signed in = %+v, %v; want both plan windows", q, err)
	}
	for _, c := range []struct{ name, script, key string }{
		{"a CLI with no sign-in of its own", signedOut, "quota_token_unreadable"},
		{"a CLI whose own report names no plan window", unknownOwn, "quota_report_unrecognized"},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, err := a.ReadQuota(t.Context(), quotaStandIn(t, c.script))
			if got := domain.TextOf(err); err == nil || got.Key != c.key {
				t.Errorf("ReadQuota = %v (%s), want %s", err, got.Key, c.key)
			}
		})
	}

	t.Run("an entry with its own token", func(t *testing.T) {
		info := quotaStandIn(t, signedIn)
		info.EntryEnv = []string{tokenVariable + "=own"}
		_, err := a.ReadQuota(t.Context(), info)
		if got := domain.TextOf(err); err == nil || got.Key != "quota_report_unrecognized" {
			t.Errorf("ReadQuota of an entry with its own token = %v (%s), want quota_report_unrecognized", err, got.Key)
		}
	})

	t.Run("a read that runs out of time", func(t *testing.T) {
		slow := &Adapter{Home: tempDir(t), quotaTimeout: time.Second}
		slow.UseToken("saved")
		_, err := slow.ReadQuota(t.Context(), quotaStandIn(t, "exec sleep 30"))
		if got := domain.TextOf(err); err == nil || got.Key != "command_failed" {
			t.Errorf("ReadQuota that runs out of time with a token saved = %v (%s), want command_failed", err, got.Key)
		}
	})

	t.Run("no token saved", func(t *testing.T) {
		t.Setenv(tokenVariable, "") // the daemon's own environment carries none either
		plain := &Adapter{Home: tempDir(t)}
		_, err := plain.ReadQuota(t.Context(), quotaStandIn(t, signedOut))
		if got := domain.TextOf(err); err == nil || got.Key != "command_failed" {
			t.Errorf("ReadQuota with no token and no sign-in = %v (%s), want command_failed", err, got.Key)
		}
	})
}

// A plan window line is read whatever segments the CLI puts between the use and the reset, as Claude Code 2.1.341
// puts the time gone in the window: a line skipped there would leave its window out of the reading, unseen.
func TestParseUsageReportSegments(t *testing.T) {
	for _, c := range []struct {
		name, line string
		want       domain.QuotaWindow
	}{
		{"the time gone before the reset", "Current session: 94% used · 4h 49m of 5h · resets Dec 12 at 12am (America/Sao_Paulo)",
			domain.QuotaWindow{Name: "Current session", UsedPercent: 94, Resets: "Dec 12 at 12am (America/Sao_Paulo)"}},
		{"the time gone with no reset", "Current session: 12.5% used · 10m of 5h",
			domain.QuotaWindow{Name: "Current session", UsedPercent: 12.5}},
		{"no segment", "Current week (Fable): 0% used",
			domain.QuotaWindow{Name: "Current week (Fable)"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			q := parseUsageReport("You are currently using your subscription\n\n" + c.line + "\n")
			if len(q.Windows) != 1 || q.Windows[0] != c.want {
				t.Errorf("parseUsageReport(%q) windows = %+v, want [%+v]", c.line, q.Windows, c.want)
			}
		})
	}
}

// A usage report that never comes ends at the read's bound, long before the stand-in would answer: the read is a
// command that failed, and the stand-in's process is gone once it returns.
func TestReadQuotaThatTimesOut(t *testing.T) {
	pidFile := filepath.Join(tempDir(t), "pid")
	a := &Adapter{Home: tempDir(t), quotaTimeout: 2 * time.Second}
	info := quotaStandIn(t, "echo $$ > '"+pidFile+"'\nexec sleep 30")
	began := time.Now()
	_, err := a.ReadQuota(t.Context(), info)
	took := time.Since(began)
	if got := domain.TextOf(err); err == nil || got.Key != "command_failed" {
		t.Errorf("ReadQuota of a stand-in that never answers = %v (%s), want command_failed", err, got.Key)
	}
	if limit := a.quotaTimeout + 5*time.Second; took < a.quotaTimeout || took > limit {
		t.Errorf("ReadQuota of a stand-in that never answers took %v, want between its bound %v and %v", took,
			a.quotaTimeout, limit)
	}
	data, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("os.ReadFile(%s) = %v, want the stand-in's process ID", pidFile, err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatalf("strconv.Atoi(%q) = %v, want the stand-in's process ID", data, err)
	}
	if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Errorf("syscall.Kill(%d, 0) once ReadQuota returned = %v, want ESRCH: the stand-in still runs", pid, err)
	}
}

// A recorded stream of a session whose plan window ran out: the CLI rejects the call on the window, yet goes on with
// extra usage and finishes. Its rate-limit report says so, and is the harness's quota reading.
func TestParseExtraUsage(t *testing.T) {
	if !(&Adapter{}).ReportsExtraUsage() {
		t.Error("ReportsExtraUsage() = false, want true: every rate-limit report says whether extra usage is in use")
	}
	p, events := replay(t, "extra-usage.jsonl")
	var quotas []*domain.Quota
	for _, e := range events {
		if e.Kind == ports.HarnessQuota {
			quotas = append(quotas, e.Quota)
		}
	}
	if len(quotas) != 1 || quotas[0] == nil {
		t.Fatalf("quota events %+v, want one", quotas)
	}
	q := quotas[0]
	resets := time.Unix(1792719600, 0)
	if !q.UsingExtraUsage || len(q.Windows) != 1 || q.Windows[0].Name != "five_hour" || q.Windows[0].UsedPercent != 100 ||
		!q.Windows[0].ResetsAt.Equal(resets) || q.Limit == nil || q.Limit.Name != "five_hour" {
		t.Errorf("quota %+v, want extra usage on the five_hour window at 100%%, rejected, resetting at %v", q, resets)
	}
	// Left to run, the session ends well: only the daemon, told of the extra usage, ends it.
	if end := p.Finish(0, "", false, false); end.Class != domain.ClassNone || !strings.Contains(end.FinalText, "answer") {
		t.Errorf("end %+v, want success", end)
	}

	// A call rejected on anything but a plan window is a temporary rate limit, which retries: no limit is reached.
	if q := (rateLimitInfo{Status: "rejected", RateLimitType: "requests"}).quota(); q.Limit != nil {
		t.Errorf("quota() of a call rejected on requests = %+v, want no limit reached", q)
	}

	// A report within the plan says so too, with no extra usage and nothing exhausted.
	_, events = replay(t, "success.jsonl")
	for _, e := range events {
		if e.Kind == ports.HarnessQuota {
			if _, exhausted := e.Quota.Exhausted(); exhausted || e.Quota.UsingExtraUsage {
				t.Errorf("quota %+v within the plan reads exhausted or on extra usage", e.Quota)
			}
		}
	}
}
