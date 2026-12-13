package claudecode

import (
	"context"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/harmflow/harmflow-app/daemon/internal/adapters/harness/procutil"
	"github.com/harmflow/harmflow-app/daemon/internal/domain"
	"github.com/harmflow/harmflow-app/daemon/internal/ports"
)

// defaultQuotaTimeout bounds `claude -p "/usage"`, which answered in about 3.6 seconds.
const defaultQuotaTimeout = 20 * time.Second

// usageLineRe reads one plan window of the usage report, as "Current session: 4% used · resets Oct 27 at 1:39pm
// (America/Sao_Paulo)", "Current week (all models): 20% used", or, as Claude Code 2.1.341 prints it, "Current session:
// 94% used · 4h 49m of 5h · resets Dec 12 at 12am (America/Sao_Paulo)". Its last group holds every "·" segment after
// the use, which usageResets reads the reset from.
var usageLineRe = regexp.MustCompile(`(?m)^[ \t]*(Current [^:\n]+):[ \t]*(\d+(?:\.\d+)?)%[ \t]+used((?:[ \t]*·[^·\n]*)*)$`)

// resetsPrefix starts the segment of a usage line that says when its window resets.
const resetsPrefix = "resets "

// usageResets is the reset the segments of a usage line name, in the CLI's own words, or "" when none does. A segment
// of another kind, such as the time gone in the window, is skipped.
func usageResets(segments string) string {
	for s := range strings.SplitSeq(segments, "·") {
		if s = strings.TrimSpace(s); strings.HasPrefix(s, resetsPrefix) {
			return strings.TrimSpace(strings.TrimPrefix(s, resetsPrefix))
		}
	}
	return ""
}

// ReadQuota implements ports.QuotaReader with `claude -p "/usage"`, which runs no turn and makes no model call: the
// plan windows it prints, each reset in the CLI's own words. A custom entry's report is its own account's, read with
// its assignments.
//
// The report holds no plan window under a long-lived token (harmflow-app#1254), so where the saved token signs the
// installation in, the report is read without it, on the CLI's own sign-in: whether that sign-in is the token's account
// is not checked. When that read fails, the CLI has no sign-in of its own that reads the quota, and the error says the
// token cannot read it; a read that runs out of time is still a command that failed, and a report the read gives but
// names no plan window in is still one the adapter does not understand.
func (a *Adapter) ReadQuota(ctx context.Context, info ports.HarnessInfo) (domain.Quota, error) {
	timeout := a.quotaTimeout
	if timeout == 0 {
		timeout = defaultQuotaTimeout
	}
	env := a.installationEnv(info, a.env())
	byToken := a.tokenSignsIn(info) && a.savedToken() != ""
	if byToken {
		env = withoutToken(env)
	}
	readCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	out, _, err := procutil.Output(readCtx, timeout, env, info.Path, "-p", "/usage")
	if err != nil && (!byToken || readCtx.Err() != nil) {
		return domain.Quota{}, domain.TextErr("command_failed", "{{command}} failed: {{detail}}",
			"command", `claude -p "/usage"`, "detail", err.Error())
	}
	if err != nil {
		return domain.Quota{}, domain.TextErr("quota_token_unreadable",
			"{{harness}}'s plan quota cannot be read with a long-lived token, and the CLI has no sign-in of its own that reads it",
			"harness", Name)
	}
	q := parseUsageReport(out)
	if len(q.Windows) == 0 {
		return domain.Quota{}, domain.TextErr("quota_report_unrecognized",
			"{{harness}}'s usage report names no plan window HarmFlow can read", "harness", Name)
	}
	return q, nil
}

// savedToken is the long-lived token UseToken set, "" when none is.
func (a *Adapter) savedToken() string {
	a.tokenMu.Lock()
	defer a.tokenMu.Unlock()
	return a.token
}

// withoutToken is env without the long-lived token's variable, in a copy.
func withoutToken(env []string) []string {
	return slices.DeleteFunc(slices.Clone(env), func(kv string) bool {
		return strings.HasPrefix(kv, tokenVariable+"=")
	})
}

// parseUsageReport reads the plan windows of the usage report; a line of another shape is skipped.
func parseUsageReport(out string) domain.Quota {
	var q domain.Quota
	for _, m := range usageLineRe.FindAllStringSubmatch(out, -1) {
		used, err := strconv.ParseFloat(m[2], 64)
		if err != nil {
			continue
		}
		q.Windows = append(q.Windows, domain.QuotaWindow{Name: m[1], UsedPercent: used, Resets: usageResets(m[3])})
	}
	return q
}

// rateLimitInfo is the rate_limit_info of a rate_limit_event, which the CLI sends with each API call. A rejected status
// with isUsingOverage set is a plan window used up and the session going on with extra usage.
type rateLimitInfo struct {
	Status                string                   `json:"status"`
	ResetsAt              int64                    `json:"resetsAt"`
	RateLimitType         string                   `json:"rateLimitType"`
	OverageStatus         string                   `json:"overageStatus"`
	OverageDisabledReason string                   `json:"overageDisabledReason"`
	IsUsingOverage        bool                     `json:"isUsingOverage"`
	UnifiedWindows        map[string]unifiedWindow `json:"unifiedWindows"`
}

// zeroCreditLimit marks an overageDisabledReason that says the usage allocation itself is disabled: a credit limit of
// zero, as member_zero_credit_limit. Any other reason explains only why extra usage is off, with the plan's allocation
// still there, so it does not count, even one that says "disabled".
const zeroCreditLimit = "zero_credit_limit"

// allocationDisabled reports whether the call was rejected, on no plan window, because the account's usage allocation
// is disabled (harmflow-app#973). No retry on this harness mends that until an admin acts, whatever text the session
// ends with, so Finish reads it as an exhausted quota; a rejection with no such reason stays a temporary rate limit.
func (r rateLimitInfo) allocationDisabled() bool {
	return r.Status == "rejected" && !planWindow(r.RateLimitType) &&
		strings.Contains(r.OverageDisabledReason, zeroCreditLimit)
}

// unifiedWindow is one plan window of a rate-limit report: its use as a fraction of 1, and when it resets.
type unifiedWindow struct {
	Utilization *float64 `json:"utilization"`
	ResetsAt    int64    `json:"resetsAt"`
}

// quota is the reading the report gives: its windows, the limit it rejected the call on, and whether the session is
// spending extra usage.
func (r rateLimitInfo) quota() *domain.Quota {
	q := &domain.Quota{UsingExtraUsage: r.IsUsingOverage}
	for _, name := range slices.Sorted(maps.Keys(r.UnifiedWindows)) {
		w := r.UnifiedWindows[name]
		if w.Utilization == nil {
			continue
		}
		q.Windows = append(q.Windows, domain.QuotaWindow{Name: name, UsedPercent: *w.Utilization * 100,
			ResetsAt: unixTime(w.ResetsAt)})
	}
	// A call rejected on a plan window is a limit reached; one rejected on anything else is a temporary rate limit, which
	// retries on the same harness, as Finish classifies it.
	if r.Status == "rejected" && planWindow(r.RateLimitType) {
		q.Limit = &domain.QuotaWindow{Name: r.RateLimitType, ResetsAt: unixTime(r.ResetsAt)}
	}
	return q
}

// planWindow reports whether a rate limit's type names a plan window, such as five_hour or seven_day.
func planWindow(rateLimitType string) bool {
	return strings.Contains(rateLimitType, "hour") || strings.Contains(rateLimitType, "day") ||
		strings.Contains(rateLimitType, "week")
}

// unixTime is a time in seconds since the epoch; zero when not reported.
func unixTime(s int64) time.Time {
	if s <= 0 {
		return time.Time{}
	}
	return time.Unix(s, 0)
}
