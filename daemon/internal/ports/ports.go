// Package ports declares the output ports the use cases depend on. Every vendor,
// tool, and operating-system detail lives behind one of them, in an adapter.
package ports

import (
	"context"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/harmflow/harmflow-app/daemon/internal/domain"
)

// Clock is injectable so the scheduler can be tested without waiting.
type Clock interface {
	Now() time.Time
}

// WakeMonitor tells the scheduler when the machine last woke from sleep or hibernation, so a firing due while it was
// suspended follows the missed-run policy however soon it wakes. Tests replace it, as they do Clock.
type WakeMonitor interface {
	// LastWake is when the machine was last seen awake after a suspension; zero when none was seen.
	LastWake() time.Time
}

// TaskFile is one task definition as stored: the raw YAML is kept so comments survive edits from the editor.
type TaskFile struct {
	ID       string
	Path     string
	Content  []byte
	Revision string
	ModTime  time.Time
}

// TaskRepository holds task YAML files; the daemon is their only writer.
type TaskRepository interface {
	List() ([]TaskFile, error)
	Get(id string) (TaskFile, error)
	// Save writes atomically; expectedRevision, when set, must match the file on disk or ErrConflict is returned.
	Save(id string, content []byte, expectedRevision string) (TaskFile, error)
	Delete(id string) error
	Dir() string
}

// TemplateRepository holds the YAML files of the user's task templates, one per template, as TaskRepository holds the
// task files: a TaskFile's ID is the template's identifier. The daemon is their only writer.
type TemplateRepository interface {
	List() ([]TaskFile, error)
	Get(id string) (TaskFile, error)
	// Save writes atomically; expectedRevision, when set, must match the file on disk or ErrConflict is returned.
	Save(id string, content []byte, expectedRevision string) (TaskFile, error)
	Delete(id string) error
	Dir() string
}

// StateStore persists operational state as versioned JSON, written atomically.
type StateStore interface {
	Load(name string, v any) (bool, error)
	Save(name string, v any) error
}

// ExecutionRepository keeps execution records with no time limit, and an index of their summaries derived from them.
type ExecutionRepository interface {
	Save(x *domain.Execution) error
	// Load returns one execution's full record, as it was saved; ErrNotFound when there is none.
	Load(id string) (*domain.Execution, error)
	// Summaries returns the summary of every record from the index, rebuilt from the records where it is missing,
	// unreadable, or behind them.
	Summaries() ([]*domain.ExecutionSummary, error)
	// HoldIndex holds back the writes of the index until release, which writes it once when a save changed it
	// meanwhile: a pass that saves many records writes the index once, not once per record.
	HoldIndex() (release func())
}

// EventLog writes one JSONL file per execution and publishes every event live.
type EventLog interface {
	Append(e domain.Event) domain.Event
	Replay(executionID string, after int64, limit int) ([]domain.Event, bool, error)
	Subscribe(after int64) (events <-chan domain.Event, replayGap bool, cancel func())
	RawWriter(executionID string, attempt int) (io.WriteCloser, error)
	// ReadRaw returns the end of an attempt's raw capture, at most limit bytes; a capture never written reads empty.
	ReadRaw(executionID string, attempt int, limit int64) (RawCapture, error)
	DeleteLog(executionID string) error
	LogModTime(executionID string) (time.Time, bool)
}

// RawCapture is the end of one attempt's raw output: Text starts at byte Offset of a capture of Size bytes.
type RawCapture struct {
	Size   int64
	Offset int64
	Text   string
}

// SecretStore keeps a secret in the operating system's credential store: the local API token, or a harness's
// long-lived token.
type SecretStore interface {
	Get() (string, error)
	Set(token string) error
	// Delete removes the secret; a store that holds none is no error.
	Delete() error
	Kind() string
}

// HostServiceManager enables and disables the daemon's start with the user's session.
type HostServiceManager interface {
	Enabled() bool
	Enable(executable string, args []string, env map[string]string) error
	Disable() error
	Mechanism() string
	Location() string
}

// HarnessInfo is what detection found.
type HarnessInfo struct {
	ID                  string            `json:"id"`
	Name                string            `json:"name"`
	Detected            bool              `json:"detected"`
	Path                string            `json:"path,omitempty"`
	PathSource          string            `json:"pathSource,omitempty"`
	Installations       []string          `json:"installations"`
	Installation        string            `json:"installation,omitempty"` // the entry of Installations in use
	Version             string            `json:"version,omitempty"`
	VersionSupport      string            `json:"versionSupport,omitempty"`
	Authentication      string            `json:"authentication"`
	Readiness           string            `json:"readiness"`
	Models              []ModelInfo       `json:"models"`
	Efforts             []string          `json:"efforts"`
	CapabilitySource    string            `json:"capabilitySource,omitempty"`
	EnforceableControls []string          `json:"enforceableControls"`
	LastCheckedAt       time.Time         `json:"lastCheckedAt"`
	Diagnostic          string            `json:"diagnostic,omitempty"`
	DiagnosticKey       string            `json:"diagnosticKey,omitempty"`
	DiagnosticParams    map[string]string `json:"diagnosticParams,omitempty"`
	// SignIn is the state of the sign-in the daemon can run for the harness, SignInAvailable or SignInRunning; empty
	// for a harness that has none. The use cases set it, not detection.
	SignIn string `json:"signIn,omitempty"`
	// TakesToken says the daemon can keep a long-lived token for the harness, and Token is the one the user saved,
	// without its value; nil when none is saved. The use cases set both, not detection.
	TakesToken bool       `json:"takesToken,omitempty"`
	Token      *TokenInfo `json:"token,omitempty"`
	// Account is how the account the harness runs under signs in, and its plan; nil for a harness that does not say.
	Account *HarnessAccount `json:"account,omitempty"`
	// ManagedRequirements are the settings an administrator allows the harness; nil when it could not say.
	ManagedRequirements *ManagedRequirements `json:"managedRequirements,omitempty"`
	// InstallationID is what a task's harness profile names this installation by, in its installation key; empty for a
	// harness whose installations are its binaries alone.
	InstallationID string `json:"installationId,omitempty"`
	// Home is the folder of the installation's own configuration and sign-in, which its probes and attempts run with;
	// empty for a harness that has none.
	Home string `json:"home,omitempty"`
	// Homes are the installations of the binary in use, one per home detection found, each with what its own probes
	// read; the one in use is among them, and none has Homes of its own. Empty for a harness without homes.
	Homes []HarnessInfo `json:"homes,omitempty"`
	// CustomEntries are the installations the owner added from a command line, each probed with its own assignments,
	// listed after Homes; none has Homes or CustomEntries of its own. The use cases set them, not detection.
	CustomEntries []HarnessInfo `json:"customEntries,omitempty"`
	// EntryName is the name the owner gave a custom entry; empty for any other installation.
	EntryName string `json:"entryName,omitempty"`
	// EntryLine is the command line a custom entry was added from, as typed; empty for any other installation.
	EntryLine string `json:"entryLine,omitempty"`
	// EntryEnv are a custom entry's `NAME=value` assignments, expanded, which its probes and attempts add to their
	// environment and nothing else does. Never shown.
	EntryEnv []string `json:"-"`
	// EntryArgs are the arguments a custom entry's command line gives after its executable, which each attempt on it
	// passes first. Never shown.
	EntryArgs []string `json:"-"`
	// Skills are the names of the skills an entry of Homes or CustomEntries finds in its own list that a task can
	// cite, sorted, the built-ins left out; empty when the list could not be read or holds none, and on the harness
	// itself.
	Skills []string `json:"skills,omitempty"`
	// Quota is the last reading of the own quota of an entry of Homes or CustomEntries, by the daemon's scheduled read,
	// the check before an attempt on it, or a running one's report; nil before any, and on the harness itself.
	Quota    *InstallationQuota `json:"quota,omitempty"`
	Features map[string]bool    `json:"-"`
	// FeaturesUnknown is true when the help that lists the CLI's flags could not be read within its check's limit, so
	// Features cannot tell a flag the CLI lacks from one the help did not get to.
	FeaturesUnknown bool `json:"-"`
	// UnknownFeatures are the features beyond those flags whose check could not finish within its limit, such as a
	// command another help lists: Features reads false for each, though the CLI may have it, and the first use proves it.
	UnknownFeatures map[string]bool `json:"-"`
}

// HarnessAccount is how a harness's account signs in and its plan, and never a credential, an ID, or an e-mail.
// SignInMethod is chatgpt, api_key, or unknown. Plan is the harness's own name of the plan, unknown with the reason
// when the harness does not know it or could not be asked, and empty for a sign-in that has no plan.
type HarnessAccount struct {
	SignInMethod     string            `json:"signInMethod"`
	Plan             string            `json:"plan,omitempty"`
	PlanReason       string            `json:"planReason,omitempty"`
	PlanReasonKey    string            `json:"planReasonKey,omitempty"`
	PlanReasonParams map[string]string `json:"planReasonParams,omitempty"`
}

// SetPlanUnknown records that the plan is unknown, and why; PlanReason is the en-US text.
func (a *HarnessAccount) SetPlanUnknown(why domain.Text) {
	a.Plan = "unknown"
	a.PlanReason, a.PlanReasonKey, a.PlanReasonParams = why.Message, why.Key, why.Params
}

// InstallationQuota is a reading of an installation's quota as Settings shows it: its plan windows, and when it was
// read.
type InstallationQuota struct {
	Windows []QuotaWindowInfo `json:"windows"`
	ReadAt  time.Time         `json:"readAt"`
}

// QuotaWindowInfo is one plan window of an InstallationQuota: its name, as the harness names it, the share of it used,
// in percent, and when it resets, nil when the harness gives no time.
type QuotaWindowInfo struct {
	Name        string     `json:"name"`
	UsedPercent float64    `json:"usedPercent"`
	ResetsAt    *time.Time `json:"resetsAt,omitempty"`
}

// ManagedRequirements are the settings an administrator allows a harness: whether one manages them, and the approval
// policies, the reviewers of approvals, the permission profiles, and the sandbox modes they allow. A nil list allows
// any value; an empty one allows none.
type ManagedRequirements struct {
	Managed            bool     `json:"managed"`
	ApprovalPolicies   []string `json:"approvalPolicies"`
	ApprovalsReviewers []string `json:"approvalsReviewers"`
	PermissionProfiles []string `json:"permissionProfiles"`
	// SandboxModes are read by the adapter that prepares a run, which the API does not show.
	SandboxModes []string `json:"-"`
}

// SetDiagnostic records what is wrong with the harness; Diagnostic is the en-US text.
func (h *HarnessInfo) SetDiagnostic(t domain.Text) {
	h.Diagnostic, h.DiagnosticKey, h.DiagnosticParams = t.Message, t.Key, t.Params
}

// HasFeature reports whether the CLI has feature, as its help listed it. With FeaturesUnknown, every feature counts as
// there: the first attempt proves the ones it uses, and one that fails on a missing flag fails over as any attempt
// does.
func (h HarnessInfo) HasFeature(feature string) bool { return h.FeaturesUnknown || h.Features[feature] }

// DiagnosticText is the text SetDiagnostic recorded.
func (h HarnessInfo) DiagnosticText() domain.Text {
	return domain.Text{Key: h.DiagnosticKey, Params: h.DiagnosticParams, Message: h.Diagnostic}
}

// ModelInfo is a model a harness accepts, with the reasoning efforts it accepts for that model.
type ModelInfo struct {
	ID      string   `json:"id"`
	Efforts []string `json:"efforts,omitempty"`
}

// Ready reports whether an execution may start on the harness.
func (h HarnessInfo) Ready() bool { return h.Readiness == "ready" }

// InstallationNamed is the installation of the harness that a profile's installation key id names: the one in use, h
// itself, for an empty id, and otherwise the entry of Homes or CustomEntries with that InstallationID. found is false
// when none has it.
func (h HarnessInfo) InstallationNamed(id string) (inst HarnessInfo, found bool) {
	if id == "" {
		return h, true
	}
	for _, home := range append(slices.Clone(h.Homes), h.CustomEntries...) {
		if home.InstallationID == id {
			return home, true
		}
	}
	return HarnessInfo{}, false
}

// Custom reports whether the installation is a custom entry the owner added from a command line.
func (h HarnessInfo) Custom() bool { return h.EntryLine != "" }

// EntryProber is a HarnessAdapter that can probe a custom entry. EntryExecutable is the executable a command line
// names: name itself when it is an absolute path to an executable file, otherwise the first of that name on the PATH
// detection looks the harness up on; "" when there is none. ProbeEntry reads the binary at path, run with the entry's
// `NAME=value` assignments added to its environment, as the installation of the home those assignments set, or of the
// home in use when they set none. The probes are those of Detect; the result names no other installation.
type EntryProber interface {
	EntryExecutable(name string) string
	ProbeEntry(ctx context.Context, path string, assignments []string) HarnessInfo
}

// WithAssignments is env, or the daemon's own environment when env is nil, with assignments added after it, so each
// assignment wins over a variable of the same name. It is a copy.
func WithAssignments(env, assignments []string) []string {
	if env == nil {
		env = os.Environ()
	}
	return append(slices.Clone(env), assignments...)
}

// AssignmentValue is the value the last of assignments gives name, and whether one does.
func AssignmentValue(assignments []string, name string) (string, bool) {
	value, found := "", false
	for _, kv := range assignments {
		if v, ok := strings.CutPrefix(kv, name+"="); ok {
			value, found = v, true
		}
	}
	return value, found
}

// Resolved agent or skill, delivered to the harness.
type ResolvedItem struct {
	Name        string
	Kind        string // agent or skill
	Builtin     bool
	Path        string // file of an agent, folder of a skill
	Description string
}

// TemplateFile is a task template's file: its name without the extension, its path, and its content, or the error that
// kept it from being read.
type TemplateFile struct {
	Name    string
	Path    string
	Content []byte
	Err     error
}

// RunRequest is everything an adapter needs to start one attempt.
type RunRequest struct {
	ExecutionID string
	TaskID      string
	Attempt     int
	Prompt      string
	Context     string // HarmFlow's orchestration context, delivered as a system prompt where the harness has one
	Agents      []ResolvedItem
	Skills      []ResolvedItem
	Model       string
	Effort      string
	// KeepSession asks a SessionKeeper to keep the session where its harness keeps its own; false, the zero value, runs
	// it ephemeral where the harness can.
	KeepSession    bool
	WorkDir        string
	AdditionalDirs []string
	Permissions    domain.Permissions
	ExecutionDir   string
	Env            []string
	// MaxCostUSD is the most the attempt may spend, in US dollars, which a CostCapper passes to its harness; zero is no
	// cap.
	MaxCostUSD float64
	// Sandbox turns on the harness's own sandbox, as the user's experimental setting asks. False, the default, runs the
	// harness with no sandbox, and an adapter reports what the profile then asks that the harness does not enforce.
	Sandbox bool
	// PolicyCheck marks a request that validation makes only to learn the restrictions: no attempt starts. WorkDir and
	// AdditionalDirs are the task's, resolved as an execution resolves them, though they may not exist yet; a folder that
	// does not resolve is left out, and WorkDir is then empty.
	PolicyCheck bool
}

// Restriction is one declared restriction and whether the harness enforces it. Text says how; the user sees
// it only for a restriction not enforced, so only those texts carry a key.
type Restriction struct {
	Name     string
	Enforced bool
	Text     domain.Text
}

// Invocation is the process an adapter asks the executor to start.
type Invocation struct {
	Path         string
	Args         []string
	Env          []string
	Dir          string
	Stdin        string
	Restrictions []Restriction
	// ExecutionID is the value of HARMFLOW_EXECUTION_ID in Env. Ending the process also ends every process that still
	// carries it, wherever it moved; empty, only the process's own tree is ended.
	ExecutionID string
	// Interactive keeps the process's stdin open for the attempt's parser, which is then a Conversation: Stdin is
	// ignored, and the parser writes what the harness reads.
	Interactive bool
}

// Conversation is the OutputParser of a harness that is spoken to while it runs, over its stdin: it opens the session,
// and it sends the owner's answers to the harness's approval requests.
type Conversation interface {
	OutputParser
	// Begin is given the process's stdin once the process started, and writes what opens the session.
	Begin(stdin io.WriteCloser) error
	// Answer sends the decision for the pending request id; an error says the request is not pending, or the harness
	// could not be written to.
	Answer(id string, decision domain.ApprovalDecision) error
	// Pending are the requests that wait for an answer.
	Pending() []domain.ApprovalRequest
}

// HarnessEventKind is a normalized observation of the harness's structured output.
type HarnessEventKind string

// The kinds of a HarnessEvent: the session started, the agent wrote a message, a tool call started or completed, a file
// changed, the harness printed a warning or a rate-limit notice, it said its own requirements override a setting
// HarmFlow ran it with, it began to wait for the network, or it reported its token use.
const (
	HarnessStarted     HarnessEventKind = "started"
	HarnessMessage     HarnessEventKind = "message"
	HarnessToolStarted HarnessEventKind = "tool_started"
	HarnessToolDone    HarnessEventKind = "tool_completed"
	HarnessFileChanged HarnessEventKind = "file_changed"
	HarnessWarning     HarnessEventKind = "warning"
	HarnessRateLimit   HarnessEventKind = "rate_limit"
	// HarnessSettingOverridden is the harness's notice that the requirements an administrator manages do not allow a
	// setting HarmFlow ran it with, such as its approval policy, and that it falls back to one they allow; its Message
	// is the harness's own notice.
	HarnessSettingOverridden HarnessEventKind = "setting_overridden"
	// HarnessNetworkWait is the first notice of a stretch in which the harness cannot reach its provider and waits for
	// the network; its Message is the harness's own notice.
	HarnessNetworkWait HarnessEventKind = "network_wait"
	// HarnessUsage carries the attempt's token use so far, each time the harness reports more.
	HarnessUsage HarnessEventKind = "usage"
	// HarnessQuota carries the quota the harness reported while it runs, extra usage included.
	HarnessQuota HarnessEventKind = "quota"
	// HarnessApprovalRequested is a request that waits for the owner, in Approval; HarnessApprovalWithdrawn is the
	// harness's word that a pending request, Approval.ID, no longer waits, as when its turn ended.
	HarnessApprovalRequested HarnessEventKind = "approval_requested"
	HarnessApprovalWithdrawn HarnessEventKind = "approval_withdrawn"
	// HarnessAutoReviewStarted and HarnessAutoReviewCompleted are the harness's own automatic review of an approval, in
	// Review, which HarmFlow records and never answers for.
	HarnessAutoReviewStarted   HarnessEventKind = "auto_review_started"
	HarnessAutoReviewCompleted HarnessEventKind = "auto_review_completed"
)

// HarnessEvent is one observation an OutputParser read from the harness's output; which fields it carries depends on
// its Kind.
type HarnessEvent struct {
	Kind      HarnessEventKind
	Message   string
	ToolID    string
	Tool      string
	Command   string
	Path      string
	ExitCode  *int
	IsError   bool
	Declined  bool // on HarnessToolDone: the harness refused the call before it ran, so IsError stays false
	Output    string
	SessionID string
	// SessionDir is the folder where the harness keeps the session, on HarnessStarted; empty when it keeps none.
	SessionDir string
	// Model and Effort are what the harness says it runs with, on HarnessStarted; empty when it does not say.
	Model  string
	Effort string
	Usage  *domain.Usage
	Quota  *domain.Quota
	// Approval is the request of HarnessApprovalRequested and HarnessApprovalWithdrawn.
	Approval *domain.ApprovalRequest
	// Review is the automatic review of HarnessAutoReviewStarted and HarnessAutoReviewCompleted.
	Review *domain.AutoReview
	// Text is the daemon's own words for Message, with their key, when the adapter wrote them rather than the harness.
	Text *domain.Text
}

// OutputParser turns one attempt's stdout lines into events and classifies its end.
type OutputParser interface {
	Line(line []byte) []HarnessEvent
	Finish(exitCode int, stderrTail string, timedOut, cancelled bool) domain.AttemptEnd
}

// HarnessAdapter is the HarnessRunner port of one harness: detect, declare capabilities, run
// non-interactively, capture events, and recognize quota failure. Cancellation is the executor's, by process group.
type HarnessAdapter interface {
	ID() string
	Name() string
	Detect(ctx context.Context, manualPath string) HarnessInfo
	ValidateProfile(info HarnessInfo, model, effort string) error
	Prepare(info HarnessInfo, req RunRequest) (Invocation, OutputParser, error)
	// UserItem looks up an agent or skill in the user's harness configuration. It is given the task's workspace, a folder
	// that is never empty, and the folders a session of the task adds, added, for a harness that finds items per folder;
	// one that is an InstallationLister for the kind ignores them. An error says the harness's list could not be read,
	// which is not the item missing; the discovery errors are what the harness reported it could not load on the way.
	UserItem(ctx context.Context, info HarnessInfo, kind, name, workspace string, added []string) (ResolvedItem, bool, []DiscoveryError, error)
	// UserItems lists the agents or skills of the user's harness configuration, given the workspace and the added folders
	// as UserItem is, each name once, with the discovery errors the harness reported; an error says the list could not
	// be read.
	UserItems(ctx context.Context, info HarnessInfo, kind, workspace string, added []string) ([]ResolvedItem, []DiscoveryError, error)
}

// DiscoveryError is what a harness reported it could not load while it listed the user's items, such as a SKILL.md
// whose front matter it rejects: the file, and the harness's own message.
type DiscoveryError struct {
	Path    string `json:"path"`
	Message string `json:"message"`
}

// ItemReloader is a HarnessAdapter whose harness caches the user's items: ReloadUserItems makes its next list read them
// from disk again, as an explicit refresh asks.
type ItemReloader interface {
	ReloadUserItems()
}

// InstallationLister is a HarnessAdapter that asks its harness which items of a kind its installation loads, rather
// than reading a folder of its configuration: ListsInstallation says which kinds. The list is the same for every task,
// whatever its workspace, so HarmFlow neither reads a task's project for more items nor copies the harness's rules for
// finding them.
type InstallationLister interface {
	ListsInstallation(kind string) bool
}

// UnverifiedItemsAllower is a HarnessAdapter whose harness loads a task's items of a kind itself, so a list of them it
// could not give leaves them unverified, not missing: validation warns and does not refuse the task. AllowsUnverified
// says which kinds.
type UnverifiedItemsAllower interface {
	AllowsUnverified(kind string) bool
}

// SessionKeeper is a HarnessAdapter whose harness can keep a session for the owner to read or resume, which a
// RunRequest asks with KeepSession. Any other harness runs every session as it always does, and a task cannot ask it to
// keep one.
type SessionKeeper interface {
	KeepsSessions() bool
}

// HarnessCloser is a HarnessAdapter that keeps a process of its harness running between calls; Close ends it.
type HarnessCloser interface {
	Close()
}

// HarnessIdentifier is a HarnessAdapter that tells whether a file is its harness: an executable file whose --version
// output names it.
type HarnessIdentifier interface {
	Identify(ctx context.Context, path string) error
}

// TokenInfo is a harness's long-lived token as the inventory shows it, never its value: when the user saved it, when it
// expires by the count of its year, and whether the harness rejected it, so it is no longer used.
type TokenInfo struct {
	SavedAt   time.Time `json:"savedAt"`
	ExpiresAt time.Time `json:"expiresAt"`
	Rejected  bool      `json:"rejected"`
}

// TokenSignIn is a HarnessAdapter whose harness can run on a long-lived token the user gives HarmFlow, in place of its
// own sign-in: UseToken sets the token its checks and sessions run with from then on, none when token is empty.
type TokenSignIn interface {
	UseToken(token string)
}

// The states of HarnessInfo.SignIn: the daemon can start a sign-in for the harness, or one runs.
const (
	SignInAvailable = "available"
	SignInRunning   = "running"
)

// SignInDriver is a HarnessAdapter that signs its harness in again the way an interactive session of it does: it starts
// the session in dir, runs the harness's own sign-in, which opens the browser for the user to approve, and ends the
// session once the harness says the sign-in succeeded. It returns then, or when the session shows a screen the adapter
// does not recognize, or ends, or when ctx ends, which ends the session.
type SignInDriver interface {
	SignIn(ctx context.Context, info HarnessInfo, dir string) SignInResult
}

// SignInOutcome is how a SignIn ended.
type SignInOutcome string

// The outcomes of a SignIn: the harness said the sign-in succeeded; the session showed a screen the adapter does not
// recognize; the session ended, or could not start, before the sign-in finished; ctx ended first.
const (
	SignInSucceeded     SignInOutcome = "succeeded"
	SignInUnknownScreen SignInOutcome = "unknown_screen"
	SignInEnded         SignInOutcome = "ended"
	SignInStopped       SignInOutcome = "stopped"
)

// SignInResult is what a SignIn found. Screen is the text of the session's last screen, its secrets masked, for a
// screen the adapter does not recognize; Err says why the session could not start.
type SignInResult struct {
	Outcome SignInOutcome
	Screen  string
	Err     error
}

// ProfileWarner is a HarnessAdapter whose capabilities cannot always check a model and effort: ProfileWarning says so,
// and the save keeps them with that warning.
type ProfileWarner interface {
	ProfileWarning(info HarnessInfo, model, effort string) (domain.Text, bool)
}

// QuotaReader is a HarnessAdapter that reads its harness's quota without a model call. An error says the quota could
// not be read: the command failed, timed out, or printed what the adapter does not understand.
type QuotaReader interface {
	ReadQuota(ctx context.Context, info HarnessInfo) (domain.Quota, error)
}

// ExtraUsageReporter is a HarnessAdapter whose running harness reports when it turns to extra usage, in a HarnessQuota
// event, so the attempt can be ended then. Any other harness can be checked only before its attempt starts.
type ExtraUsageReporter interface {
	ReportsExtraUsage() bool
}

// CostCapper is a HarnessAdapter whose harness stops an attempt at RunRequest.MaxCostUSD, ending it as
// domain.ClassBudgetExhausted. Any other harness runs its attempts with no cap.
type CostCapper interface {
	CapsCost() bool
}

// SystemInfo reads the gauges of the sidebar.
type SystemInfo interface {
	Snapshot(dir string) SystemGauges
}

// SystemGauges is the last sample of each gauge of the machine and of HarmFlow's own directory. A gauge that cannot be
// read, or has not been sampled yet, is nil and left out.
type SystemGauges struct {
	CPUPercent       *float64 `json:"cpuPercent,omitempty"`
	MemoryUsedBytes  *int64   `json:"memoryUsedBytes,omitempty"`
	MemoryTotalBytes *int64   `json:"memoryTotalBytes,omitempty"`
	DiskUsedBytes    *int64   `json:"diskUsedBytes,omitempty"`
	DiskTotalBytes   *int64   `json:"diskTotalBytes,omitempty"`
	HarmflowDirBytes *int64   `json:"harmflowDirBytes,omitempty"`
}

// SystemJobReader reads, with the user's own rights and on demand, the jobs the operating system's own scheduler
// defines on this machine. It only reads: it never writes a definition, changes a job's state, or starts a job's
// program, and it never asks for elevation.
type SystemJobReader interface {
	ReadJobs(ctx context.Context) SystemJobReading
}

// SystemJobReading is one reading of the system's job definitions: whether any of the places they live in exists on
// this machine, the jobs read, and the places and definitions that could not be read.
type SystemJobReading struct {
	// SourcesPresent is false when none of the places the jobs live in exists, as on a system without launchd.
	SourcesPresent bool
	Jobs           []SystemJob
	Unreadable     []UnreadableJob
}

// SystemJob is one job definition as its file states it, with what the scheduler reports of it. Program and Arguments
// are redacted as an execution's raw output is, and of its environment only the variables' names are kept: a reader
// never returns a credential the definition holds.
type SystemJob struct {
	Label string
	// Path is the file that defines the job.
	Path string
	// Scope is SystemJobScopeUser for a job of the user's own folder, SystemJobScopeSystem for any other.
	Scope string
	// Protected is true for a job the operating system itself ships, under /System/Library.
	Protected        bool
	Program          string
	Arguments        []string
	EnvironmentNames []string
	// Calendars are the job's calendar triggers, one per dictionary of StartCalendarInterval.
	Calendars []CalendarInterval
	// IntervalSeconds is the job's StartInterval, 0 when it has none.
	IntervalSeconds int64
	// Disabled is the job's state as the scheduler applies it: its override when one is recorded, else the definition's
	// own Disabled key.
	Disabled bool
	// LastExitCode is the status of the job's last exit as the scheduler reports it, a negative number for the signal
	// that ended it; nil when it never exited, is running, or cannot be read.
	LastExitCode *int
}

// CalendarInterval is one dictionary of launchd's StartCalendarInterval. A nil field is a wildcard, as launchd reads a
// missing key.
type CalendarInterval struct {
	Minute  *int `json:"minute,omitempty"`
	Hour    *int `json:"hour,omitempty"`
	Day     *int `json:"day,omitempty"`
	Weekday *int `json:"weekday,omitempty"`
	Month   *int `json:"month,omitempty"`
}

// The scopes of a SystemJob.
const (
	SystemJobScopeUser   = "user"
	SystemJobScopeSystem = "system"
)

// UnreadableJob is a place, or a job definition, that a SystemJobReader could not read: its path, Kind
// (UnreadableLocation or UnreadableEntry), why (one of the Unreadable reasons), and the operating system's own words
// for it, which carry no key.
type UnreadableJob struct {
	Path   string `json:"path"`
	Kind   string `json:"kind"`
	Reason string `json:"reason"`
	Detail string `json:"detail,omitempty"`
}

// The kinds and reasons of an UnreadableJob.
const (
	UnreadableLocation = "location"
	UnreadableEntry    = "entry"

	UnreadableNotPermitted = "not_permitted"
	UnreadableNotParseable = "not_parseable"
	UnreadableReadFailed   = "read_failed"
)

// ToolProber reports git and gh.
type ToolProber interface {
	Probe(ctx context.Context) []ToolInfo
}

// GitHubRateLimitReader reads how much of the signed-in GitHub login's hourly limits is used, as GitHub counts it.
type GitHubRateLimitReader interface {
	RateLimit(ctx context.Context) GitHubRateLimit
}

// GitHubRateLimit is GitHub's own count of the signed-in login's hourly limits, the REST API's and GraphQL's, which
// every request made with that login spends, in HarmFlow or outside it. A bucket that cannot be read is nil and left
// out: both are when gh is missing, signed out, or fails.
type GitHubRateLimit struct {
	REST    *RateLimitBucket `json:"rest,omitempty"`
	GraphQL *RateLimitBucket `json:"graphql,omitempty"`
}

// RateLimitBucket is one of GitHub's rate-limit buckets: the limit GitHub reports for it, how much of it the current
// window used, and when the window resets.
type RateLimitBucket struct {
	Limit   int64     `json:"limit"`
	Used    int64     `json:"used"`
	ResetAt time.Time `json:"resetAt"`
}

// WorkspaceReader reads, from an execution's workspace itself, which files an attempt changed there, whatever wrote
// them: the checkpoint taken before a switch.
type WorkspaceReader interface {
	// Mark is where a later Changes measures from, taken as an attempt starts: the time, and the HEAD of each Git
	// repository at the workspace's root or directly under it.
	Mark(ctx context.Context, workspace string) WorkspaceMark
	// Changes lists the files changed in the workspace since mark.
	Changes(ctx context.Context, workspace string, mark WorkspaceMark) *domain.Checkpoint
	// Heads names what each Git repository at the workspace's root or directly under it has checked out now.
	Heads(ctx context.Context, workspace string) []RepositoryHead
}

// RepositoryHead is a Git repository of a workspace as it stands: its path relative to the workspace, "." for the
// workspace's root, the branch it has checked out, empty when its HEAD is detached, and its HEAD commit.
type RepositoryHead struct {
	Path   string
	Branch string
	Commit string
}

// WorkspaceMark is what a WorkspaceReader measures the changes of an attempt from: when the attempt started, by the
// machine's own clock, which file modification times follow, and the HEAD commit of each Git repository then, by its
// path relative to the workspace, "." for the workspace's root.
type WorkspaceMark struct {
	At    time.Time
	Heads map[string]string
}

// ToolInfo is what a ToolProber found of one tool, git or gh: where it is, its version, and its authentication.
type ToolInfo struct {
	ID               string            `json:"id"`
	Detected         bool              `json:"detected"`
	Path             string            `json:"path,omitempty"`
	Version          string            `json:"version,omitempty"`
	Authentication   string            `json:"authentication,omitempty"`
	Diagnostic       string            `json:"diagnostic,omitempty"`
	DiagnosticKey    string            `json:"diagnosticKey,omitempty"`
	DiagnosticParams map[string]string `json:"diagnosticParams,omitempty"`
}

// SetDiagnostic records what is wrong with the tool; Diagnostic is the en-US text.
func (t *ToolInfo) SetDiagnostic(text domain.Text) {
	t.Diagnostic, t.DiagnosticKey, t.DiagnosticParams = text.Message, text.Key, text.Params
}
