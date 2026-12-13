package app

import (
	"errors"
	"fmt"
	"maps"
	"regexp"
	"time"
	"unicode/utf8"

	"github.com/harmflow/harmflow-app/daemon/internal/domain"
)

// Settings are the preferences the dashboard changes.
type Settings struct {
	SchemaVersion string `json:"schemaVersion"`
	Language      string `json:"language"`
	// Typeface is the interface's typeface: harmflow, the fonts the app bundles, or system, the operating system's own.
	// Settings saved without it read harmflow.
	Typeface    string `json:"typeface"`
	TrayEnabled bool   `json:"trayEnabled"`
	// KeepTrayOnQuit makes ⌘Q, and Quit in the app menu, only hide the dashboard while the tray is shown, as closing
	// the window does. Off by default.
	KeepTrayOnQuit bool `json:"keepTrayOnQuit"`
	// ShowRestrictionWarnings shows, in an execution's detail, a banner for each restriction the harness does not
	// enforce. It changes only what the dashboard shows: the events and the logs name each restriction whatever it
	// says. On by default.
	ShowRestrictionWarnings bool `json:"showRestrictionWarnings"`
	// ShowSystemWidget shows the System widget, the machine's CPU, RAM, and disk, in the expanded sidebar; off, the
	// dashboard reads nothing from /system. On by default.
	ShowSystemWidget bool `json:"showSystemWidget"`
	// ShowGitHubWidget shows the GitHub widget, the gh login's rate-limit use, in the expanded sidebar; off, the
	// dashboard reads nothing from /github/rate-limit. On by default.
	ShowGitHubWidget  bool              `json:"showGitHubWidget"`
	NotificationLevel string            `json:"notificationLevel"`
	LogRetentionDays  int               `json:"logRetentionDays"`
	Theme             string            `json:"theme"`
	PathVariables     map[string]string `json:"pathVariables"`
	// AllowedFolders are where, beside the home folder and the mounted volumes, a path that lets a harness write may
	// lead.
	AllowedFolders      []string `json:"allowedFolders"`
	OnboardingCompleted bool     `json:"onboardingCompleted"`
	// Quota is the share of each harness's quota HarmFlow may spend, keyed by the harness's identifier. A harness it
	// leaves out may spend the whole of each window.
	Quota map[string]QuotaShare `json:"quota"`
	// SystemPrompt is the user's general instructions, which every harness session receives before HarmFlow's own
	// context. Empty by default, and then a session receives nothing of it.
	SystemPrompt string `json:"systemPrompt"`
	// HarnessSandbox runs each AI tool in its own sandbox: Codex's sandbox mode for each permission profile, and Claude
	// Code's sandbox around the shell of a workspace_write task restricted to its workspace. An experimental setting, off
	// by default: off, no harness runs sandboxed, and what a profile asks that a harness then does not enforce is warned.
	HarnessSandbox bool `json:"harnessSandbox"`
}

// typefaces are the values the typeface setting takes.
var typefaces = []string{"harmflow", "system"}

// maxSystemPromptLength is the most characters the general system prompt may hold.
const maxSystemPromptLength = 20000

// QuotaShare is the share of each of a harness's quota windows HarmFlow may spend, in percent: above 0 and at most
// 100. An attempt does not start while a window is used at or above it; a running attempt is never ended by it.
// CheckIntervalMinutes is how often the daemon reads the harness's quota, whether or not a task runs, and an attempt
// checks the latest reading; a whole number from 1 to 60 minutes; nil leaves the default of five. It is a pointer,
// so that a 0 sent is refused and not read as left out, and a number, so that a fraction decodes and is refused with
// its own message, not as a body that is no JSON.
type QuotaShare struct {
	MaxPercent           float64  `json:"maxPercent"`
	CheckIntervalMinutes *float64 `json:"checkIntervalMinutes,omitempty"`
}

// AutostartView is whether the daemon starts with the user's session, by which mechanism, none when the daemon has no
// service manager, and where its definition lives.
type AutostartView struct {
	Enabled   bool   `json:"enabled"`
	Mechanism string `json:"mechanism"`
	PlistPath string `json:"plistPath,omitempty"`
}

// SettingsView is the settings as the API returns them, with the state of autostart.
type SettingsView struct {
	Settings
	Autostart AutostartView `json:"autostart"`
}

// SettingsPatch is a change to the settings: a nil field leaves its setting as it is, and a path-variable map or a
// folder list that is set replaces the whole one. Autostart enables or disables the start with the user's session.
type SettingsPatch struct {
	Language                *string           `json:"language"`
	Typeface                *string           `json:"typeface"`
	TrayEnabled             *bool             `json:"trayEnabled"`
	KeepTrayOnQuit          *bool             `json:"keepTrayOnQuit"`
	ShowRestrictionWarnings *bool             `json:"showRestrictionWarnings"`
	ShowSystemWidget        *bool             `json:"showSystemWidget"`
	ShowGitHubWidget        *bool             `json:"showGitHubWidget"`
	NotificationLevel       *string           `json:"notificationLevel"`
	LogRetentionDays        *int              `json:"logRetentionDays"`
	Autostart               *bool             `json:"autostart"`
	PathVariables           map[string]string `json:"pathVariables"`
	AllowedFolders          []string          `json:"allowedFolders"`
	OnboardingCompleted     *bool             `json:"onboardingCompleted"`
	// Quota replaces the whole map of quota shares when it is set.
	Quota map[string]QuotaShare `json:"quota"`
	// SystemPrompt replaces the general system prompt when it is set; an empty text clears it.
	SystemPrompt *string `json:"systemPrompt"`
	// HarnessSandbox turns the AI tools' own sandboxes on or off, for the attempts that start from then on.
	HarnessSandbox *bool `json:"harnessSandbox"`
}

func defaultSettings() Settings {
	return Settings{SchemaVersion: "1", Language: "system", Typeface: "harmflow", TrayEnabled: true, ShowRestrictionWarnings: true,
		ShowSystemWidget: true, ShowGitHubWidget: true, NotificationLevel: "all",
		LogRetentionDays: 30, Theme: "harmflow-dark", PathVariables: map[string]string{}, AllowedFolders: []string{},
		Quota: map[string]QuotaShare{}}
}

func (a *App) loadSettings() error {
	s := defaultSettings()
	if _, err := a.d.State.Load("settings", &s); err != nil {
		return err
	}
	if s.PathVariables == nil {
		s.PathVariables = map[string]string{}
	}
	if s.AllowedFolders == nil {
		s.AllowedFolders = []string{}
	}
	if s.LogRetentionDays <= 0 {
		s.LogRetentionDays = 30
	}
	if !containsString(typefaces, s.Typeface) {
		// An empty or unknown typeface, written by hand, reads as the bundled fonts.
		s.Typeface = "harmflow"
	}
	quota := map[string]QuotaShare{}
	for _, h := range sortedKeys(s.Quota) {
		q := s.Quota[h]
		if err := checkQuotaInterval(h, q); err != nil {
			// An interval edited by hand outside the bounds is refused alone: the harness keeps its share and the
			// default interval.
			a.log.Printf("loading the settings, the interval is refused: %s", err.Text.Message)
			q.CheckIntervalMinutes = nil
		}
		if err := checkQuotaShare(h, q); err != nil {
			// A share edited by hand outside the bounds is refused, and its harness may spend the whole of each window.
			a.log.Printf("loading the settings, the share is refused: %s", err.Text.Message)
			continue
		}
		quota[h] = q
	}
	s.Quota = quota
	a.mu.Lock()
	a.settings = s
	a.mu.Unlock()
	return nil
}

// GetSettings returns a copy of the settings, with the state of autostart.
func (a *App) GetSettings() SettingsView {
	a.mu.Lock()
	s := a.settings
	vars := map[string]string{}
	for k, v := range s.PathVariables {
		vars[k] = v
	}
	s.PathVariables = vars
	s.AllowedFolders = append([]string{}, s.AllowedFolders...)
	s.Quota = maps.Clone(s.Quota)
	a.mu.Unlock()
	v := SettingsView{Settings: s, Autostart: AutostartView{Mechanism: "none"}}
	if a.d.Service != nil {
		v.Autostart = AutostartView{Enabled: a.d.Service.Enabled(), Mechanism: a.d.Service.Mechanism(),
			PlistPath: a.d.Service.Location()}
	}
	return v
}

var varName = regexp.MustCompile(`^[A-Z_][A-Z0-9_]*$`)

// UpdateSettings applies a patch. Autostart is opt-in: it changes only when the user asks.
func (a *App) UpdateSettings(p SettingsPatch) (SettingsView, error) {
	if p.Language != nil && !containsString([]string{"pt-BR", "en-US", "es-ES", "system"}, *p.Language) {
		return SettingsView{}, newError(CodeValidationFailed,
			domain.T("settings_language_invalid", "language must be pt-BR, en-US, es-ES, or system"))
	}
	if p.Typeface != nil && !containsString(typefaces, *p.Typeface) {
		return SettingsView{}, newError(CodeValidationFailed,
			domain.T("settings_typeface_invalid", "typeface must be harmflow or system"))
	}
	if p.NotificationLevel != nil && !containsString([]string{"all", "failures_and_attention", "none"}, *p.NotificationLevel) {
		return SettingsView{}, newError(CodeValidationFailed, domain.T("settings_notification_level_invalid",
			"notificationLevel must be all, failures_and_attention, or none"))
	}
	if p.LogRetentionDays != nil && (*p.LogRetentionDays < 1 || *p.LogRetentionDays > 3650) {
		return SettingsView{}, newError(CodeValidationFailed,
			domain.T("settings_log_retention_invalid", "logRetentionDays must be between 1 and 3650"))
	}
	for k := range p.PathVariables {
		if !varName.MatchString(k) {
			return SettingsView{}, newError(CodeValidationFailed, domain.T("settings_path_variable_invalid",
				`path variable "{{name}}" must be uppercase letters, digits, and _`, "name", k))
		}
	}
	for _, h := range sortedKeys(p.Quota) {
		if err := checkQuotaShare(h, p.Quota[h]); err != nil {
			return SettingsView{}, err
		}
		if err := checkQuotaInterval(h, p.Quota[h]); err != nil {
			return SettingsView{}, err
		}
	}
	if p.SystemPrompt != nil && utf8.RuneCountInString(*p.SystemPrompt) > maxSystemPromptLength {
		text := domain.T("settings_system_prompt_too_long", "systemPrompt must be at most 20000 characters")
		return SettingsView{}, &Error{Code: CodeValidationFailed, Text: text, Validation: fieldIssue("/systemPrompt", text)}
	}
	if err := a.checkPathSettings(p); err != nil {
		return SettingsView{}, err
	}
	if p.Autostart != nil && a.d.Service != nil {
		var err error
		switch {
		case *p.Autostart && a.d.DaemonExecutable == "":
			// The daemon could not find its own path at start; an agent with no program would never start it.
			err = errors.New("the daemon's executable is unknown")
		case *p.Autostart:
			err = a.d.Service.Enable(a.d.DaemonExecutable, a.d.DaemonArgs, a.d.DaemonEnv)
		default:
			err = a.d.Service.Disable()
		}
		if err != nil {
			return SettingsView{}, fmt.Errorf("autostart: %w", err)
		}
	}
	a.mu.Lock()
	s := &a.settings
	if p.Language != nil {
		s.Language = *p.Language
	}
	if p.Typeface != nil {
		s.Typeface = *p.Typeface
	}
	if p.TrayEnabled != nil {
		s.TrayEnabled = *p.TrayEnabled
	}
	if p.KeepTrayOnQuit != nil {
		s.KeepTrayOnQuit = *p.KeepTrayOnQuit
	}
	if p.ShowRestrictionWarnings != nil {
		s.ShowRestrictionWarnings = *p.ShowRestrictionWarnings
	}
	if p.ShowSystemWidget != nil {
		s.ShowSystemWidget = *p.ShowSystemWidget
	}
	if p.ShowGitHubWidget != nil {
		s.ShowGitHubWidget = *p.ShowGitHubWidget
	}
	if p.NotificationLevel != nil {
		s.NotificationLevel = *p.NotificationLevel
	}
	if p.LogRetentionDays != nil {
		s.LogRetentionDays = *p.LogRetentionDays
	}
	if p.PathVariables != nil {
		s.PathVariables = map[string]string{}
		for k, v := range p.PathVariables {
			s.PathVariables[k] = v
		}
	}
	if p.AllowedFolders != nil {
		s.AllowedFolders = append([]string{}, p.AllowedFolders...)
	}
	if p.OnboardingCompleted != nil {
		s.OnboardingCompleted = *p.OnboardingCompleted
	}
	if p.Quota != nil {
		s.Quota = maps.Clone(p.Quota)
	}
	if p.SystemPrompt != nil {
		s.SystemPrompt = *p.SystemPrompt
	}
	sandboxChanged := p.HarnessSandbox != nil && *p.HarnessSandbox != s.HarnessSandbox
	if p.HarnessSandbox != nil {
		s.HarnessSandbox = *p.HarnessSandbox
	}
	saved := *s
	a.mu.Unlock()
	if err := a.d.State.Save("settings", saved); err != nil {
		return SettingsView{}, err
	}
	if sandboxChanged {
		// What a harness enforces depends on its sandbox, so every task's warnings are read again, on the loop Start
		// launched: the end of the request cuts nothing short, and each task whose warnings change is announced.
		select {
		case a.recheck <- struct{}{}:
		default: // a check is already asked for, and covers this change too
		}
	}
	return a.GetSettings(), nil
}

// harnessSandbox reports whether the settings run each AI tool in its own sandbox.
func (a *App) harnessSandbox() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.settings.HarnessSandbox
}

// quotaShare is the share of the harness's quota HarmFlow may spend: the one the settings give it, or the whole of each
// window.
func (a *App) quotaShare(harness string) float64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	if q, ok := a.settings.Quota[harness]; ok {
		return q.MaxPercent
	}
	return domain.FullShare
}

// quotaInterval is how long a reading of the harness's quota stands: the interval the settings give it, or five
// minutes.
func (a *App) quotaInterval(harness string) time.Duration {
	a.mu.Lock()
	defer a.mu.Unlock()
	if q, ok := a.settings.Quota[harness]; ok && q.CheckIntervalMinutes != nil {
		return time.Duration(*q.CheckIntervalMinutes) * time.Minute
	}
	return domain.DefaultQuotaCheckMinutes * time.Minute
}

// checkQuotaInterval refuses a quota check interval that is set and not a whole number from 1 to 60 minutes, 0
// included, naming it by its harness.
func checkQuotaInterval(harness string, q QuotaShare) *Error {
	if q.CheckIntervalMinutes == nil || domain.ValidQuotaCheckMinutes(*q.CheckIntervalMinutes) {
		return nil
	}
	text := domain.T("settings_quota_interval_invalid",
		"quota.{{harness}}.checkIntervalMinutes must be a whole number from 1 to 60", "harness", harness)
	return &Error{Code: CodeValidationFailed, Text: text,
		Validation: fieldIssue(fmt.Sprintf("/quota/%s/checkIntervalMinutes", harness), text)}
}

// checkQuotaShare refuses a share of a harness HarmFlow does not run, and one that is not above 0 and at most 100,
// naming it by its harness.
func checkQuotaShare(harness string, q QuotaShare) *Error {
	field := fmt.Sprintf("/quota/%s/maxPercent", harness)
	if harness != domain.HarnessClaudeCode && harness != domain.HarnessCodex {
		text := domain.T("settings_quota_harness_unknown", "quota.{{harness}} names no AI tool HarmFlow runs",
			"harness", harness)
		return &Error{Code: CodeValidationFailed, Text: text, Validation: fieldIssue(fmt.Sprintf("/quota/%s", harness), text)}
	}
	if !domain.ValidShare(q.MaxPercent) {
		text := domain.T("settings_quota_share_invalid", "quota.{{harness}}.maxPercent must be above 0 and at most 100",
			"harness", harness)
		return &Error{Code: CodeValidationFailed, Text: text, Validation: fieldIssue(field, text)}
	}
	return nil
}

// checkPathSettings refuses an allowed folder in a place no harness may write, and a change to the path variables or
// the allowed folders that would put a saved task's path outside the rule, naming the task.
func (a *App) checkPathSettings(p SettingsPatch) error {
	if p.PathVariables == nil && p.AllowedFolders == nil {
		return nil
	}
	for i, f := range p.AllowedFolders {
		real, err := a.allowedFolder(f)
		if err == nil {
			err = a.pathEnvFor(Settings{}).rule.Forbidden(real)
		}
		if err != nil {
			return &Error{Code: CodeValidationFailed, Text: domain.T("settings_allowed_folder_invalid",
				"allowed folder {{folder}} is refused: {{detail}}", "folder", f).Nest("detail", domain.TextOf(err)),
				Validation: fieldIssue(fmt.Sprintf("/allowedFolders/%d", i), domain.TextOf(err))}
		}
	}
	a.mu.Lock()
	current := a.settings
	after := current
	if p.PathVariables != nil {
		after.PathVariables = p.PathVariables
	}
	if p.AllowedFolders != nil {
		after.AllowedFolders = p.AllowedFolders
	}
	docs := map[string]domain.TaskDocument{}
	for id, e := range a.tasks {
		if e.invalid == nil && !e.deletePending {
			docs[id] = e.doc
		}
	}
	a.mu.Unlock()
	before, then := a.pathEnvFor(current), a.pathEnvFor(after)
	for _, id := range sortedKeys(docs) {
		broken := newPathIssues(a.taskPathIssues(docs[id], before), a.taskPathIssues(docs[id], then))
		if len(broken) == 0 {
			continue
		}
		is := broken[0]
		return &Error{Code: CodeValidationFailed, Text: domain.T("settings_change_breaks_task",
			"this change would put {{field}} of task {{task}} outside the allowed paths: {{detail}}",
			"field", is.path, "task", id).Nest("detail", is.text), Validation: fieldIssue(is.path, is.text)}
	}
	return nil
}

// fieldIssue is a ValidationResult with the one error at path, for a refusal that is not a task's.
func fieldIssue(path string, text domain.Text) *ValidationResult {
	return &ValidationResult{Errors: []schemaIssue{{Path: path, Text: text, Code: "semantic"}}, Warnings: []schemaIssue{}}
}
