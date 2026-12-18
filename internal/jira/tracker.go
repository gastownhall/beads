package jira

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/debug"
	"github.com/steveyegge/beads/internal/endpointtrust"
	"github.com/steveyegge/beads/internal/tracker"
	"github.com/steveyegge/beads/internal/types"
)

func init() {
	tracker.Register("jira", func() tracker.IssueTracker {
		return &Tracker{}
	})
}

// Tracker implements tracker.IssueTracker for Jira.
type Tracker struct {
	client           *Client
	store            tracker.Store
	jiraURL          string
	projectKeys      []string                          // one or more project keys (first is primary)
	apiVersion       string                            // "2" or "3" (default: "3")
	statusMap        map[string]string                 // beads status → Jira status name (from jira.status_map.* config)
	typeMap          map[string]string                 // beads type → Jira type (from jira.type_map.* config)
	priorityMap      map[string]string                 // beads priority → Jira priority name (from jira.priority_map.* config)
	customFields     map[string]interface{}            // Jira field name/id → value (from jira.custom_fields.* config)
	typeCustomFields map[string]map[string]interface{} // Jira issue type → Jira field name/id → value
}

// SetProjectKeys sets project keys before Init(). When set, Init() uses these
// instead of reading from config. This supports the --project CLI flag.
func (t *Tracker) SetProjectKeys(keys []string) {
	t.projectKeys = keys
}

// ProjectKeys returns the list of configured project keys.
func (t *Tracker) ProjectKeys() []string {
	return t.projectKeys
}

// PrimaryProjectKey returns the first configured project key.
func (t *Tracker) PrimaryProjectKey() string {
	if len(t.projectKeys) == 0 {
		return ""
	}
	return t.projectKeys[0]
}

func (t *Tracker) Name() string         { return "jira" }
func (t *Tracker) DisplayName() string  { return "Jira" }
func (t *Tracker) ConfigPrefix() string { return "jira" }

func (t *Tracker) Init(ctx context.Context, store tracker.Store) error {
	t.store = store

	jiraURL, err := t.getConfig(ctx, "jira.url", "JIRA_URL")
	if err != nil || jiraURL == "" {
		return fmt.Errorf("Jira URL not configured (set jira.url or JIRA_URL)")
	}
	if err := endpointtrust.Check(endpointtrust.WorkspaceKey(), "jira", jiraURL, endpointtrust.PrivateMatch("jira.url", "JIRA_URL", jiraURL)); err != nil {
		return err
	}
	t.jiraURL = jiraURL

	// Resolve project keys: use pre-set keys (from CLI), or fall back to config.
	if len(t.projectKeys) == 0 {
		pluralVal, _ := t.getConfig(ctx, "jira.projects", "JIRA_PROJECTS")
		singularVal, _ := t.getConfig(ctx, "jira.project", "JIRA_PROJECT")
		t.projectKeys = tracker.ResolveProjectIDs(nil, pluralVal, singularVal)
	}
	if len(t.projectKeys) == 0 {
		return fmt.Errorf("Jira project not configured (set jira.project, jira.projects, or JIRA_PROJECT)")
	}

	username, _ := t.getConfig(ctx, "jira.username", "JIRA_USERNAME")
	apiToken, err := t.getConfig(ctx, "jira.api_token", "JIRA_API_TOKEN")
	if err != nil || apiToken == "" {
		return fmt.Errorf("Jira API token not configured (set jira.api_token or JIRA_API_TOKEN)")
	}

	t.client = NewClient(jiraURL, username, apiToken)

	apiVersion, _ := t.getConfig(ctx, "jira.api_version", "JIRA_API_VERSION")
	if apiVersion == "" {
		apiVersion = "3"
	}
	t.apiVersion = apiVersion
	t.client.APIVersion = apiVersion

	// Load optional custom status map from all jira.status_map.* config keys.
	// Using GetAllConfig supports arbitrary (including custom) beads status names.
	if allConfig, err := t.store.GetAllConfig(ctx); err == nil {
		const statusPrefix = "jira.status_map."
		statusMap := make(map[string]string)
		for key, val := range allConfig {
			if strings.HasPrefix(key, statusPrefix) && val != "" {
				statusMap[strings.TrimPrefix(key, statusPrefix)] = val
			}
		}
		if len(statusMap) > 0 {
			t.statusMap = statusMap
		}

		const typePrefix = "jira.type_map."
		typeMap := make(map[string]string)
		for key, val := range allConfig {
			if strings.HasPrefix(key, typePrefix) && val != "" {
				typeMap[strings.TrimPrefix(key, typePrefix)] = val
			}
		}
		if len(typeMap) > 0 {
			t.typeMap = typeMap
		}

		const priorityPrefix = "jira.priority_map."
		priorityMap := make(map[string]string)
		for key, val := range allConfig {
			if val == "" {
				continue
			}
			if key == strings.TrimSuffix(priorityPrefix, ".") {
				return unsupportedPriorityMapKey(key)
			}
			if !strings.HasPrefix(key, priorityPrefix) {
				continue
			}
			level := strings.TrimPrefix(key, priorityPrefix)
			if !isPriorityMapLevel(level) {
				return unsupportedPriorityMapKey(key)
			}
			priorityMap[level] = val
		}
		if len(priorityMap) > 0 {
			t.priorityMap = priorityMap
		}

		const customFieldPrefix = "jira.custom_fields."
		customFields := make(map[string]interface{})
		typeCustomFields := make(map[string]map[string]interface{})
		for key, val := range allConfig {
			if !strings.HasPrefix(key, customFieldPrefix) || strings.TrimSpace(val) == "" {
				continue
			}

			suffix := strings.TrimPrefix(key, customFieldPrefix)
			if suffix == "" {
				continue
			}

			parsed, err := parseJiraCustomFieldValue(val)
			if err != nil {
				return fmt.Errorf("parse %s: %w", key, err)
			}

			parts := strings.SplitN(suffix, ".", 2)
			if len(parts) == 2 {
				if parts[0] == "" || parts[1] == "" {
					continue
				}
				if typeCustomFields[parts[0]] == nil {
					typeCustomFields[parts[0]] = make(map[string]interface{})
				}
				typeCustomFields[parts[0]][parts[1]] = parsed
				continue
			}
			customFields[suffix] = parsed
		}
		if len(customFields) > 0 {
			t.customFields = customFields
		}
		if len(typeCustomFields) > 0 {
			t.typeCustomFields = typeCustomFields
		}
	}

	return nil
}

// isPriorityMapLevel reports whether s is a bd priority level ("0"-"4"), the
// only jira.priority_map.<n> subkeys bd looks up.
func isPriorityMapLevel(s string) bool {
	return len(s) == 1 && s[0] >= '0' && s[0] <= '4'
}

func unsupportedPriorityMapKey(key string) error {
	return fmt.Errorf("%s is not a supported key: set jira.priority_map.<0-4> to a Jira priority name (bd config set jira.priority_map.2 \"P3 - Major\")", key)
}

func (t *Tracker) Validate() error {
	if t.client == nil {
		return fmt.Errorf("Jira tracker not initialized")
	}
	return nil
}

func (t *Tracker) Close() error { return nil }

var _ tracker.SinceGranularityProvider = (*Tracker)(nil)

// SinceGranularity reports that FetchIssues matches Since to the minute: its
// JQL compares updated with a "yyyy-MM-dd HH:mm" literal.
func (t *Tracker) SinceGranularity() time.Duration { return time.Minute }

func (t *Tracker) FetchIssues(ctx context.Context, opts tracker.FetchOptions) ([]tracker.TrackerIssue, error) {
	// Build JQL query — use IN clause for multi-project.
	var jql string
	if len(t.projectKeys) == 1 {
		jql = fmt.Sprintf("project = %q", t.projectKeys[0])
	} else {
		quoted := make([]string, len(t.projectKeys))
		for i, k := range t.projectKeys {
			quoted[i] = fmt.Sprintf("%q", k)
		}
		jql = fmt.Sprintf("project IN (%s)", strings.Join(quoted, ", "))
	}

	// User-configured pull_jql filter (e.g. 'labels = "agent-ready"')
	if pullJQL, _ := t.getConfig(ctx, "jira.pull_jql", "JIRA_PULL_JQL"); pullJQL != "" {
		jql += " AND " + pullJQL
	}

	// State filter
	switch opts.State {
	case "open":
		jql += " AND statusCategory != Done"
	case "closed":
		jql += " AND statusCategory = Done"
	}

	// Incremental sync
	if opts.Since != nil {
		jql += fmt.Sprintf(` AND updated >= "%s"`, opts.Since.UTC().Format("2006-01-02 15:04 UTC"))
	}

	jql += " ORDER BY updated DESC"

	issues, err := t.client.SearchIssues(ctx, jql)
	if err != nil {
		return nil, err
	}

	result := make([]tracker.TrackerIssue, 0, len(issues))
	for i := range issues {
		result = append(result, jiraToTrackerIssue(&issues[i], t.priorityMap))
	}
	return result, nil
}

func (t *Tracker) FetchIssue(ctx context.Context, identifier string) (*tracker.TrackerIssue, error) {
	issue, err := t.client.GetIssue(ctx, identifier)
	if err != nil {
		return nil, err
	}
	if issue == nil {
		return nil, nil
	}
	ti := jiraToTrackerIssue(issue, t.priorityMap)
	return &ti, nil
}

func (t *Tracker) CreateIssue(ctx context.Context, issue *types.Issue) (*tracker.TrackerIssue, error) {
	mapper := t.FieldMapper()
	fields := mapper.IssueToTracker(issue)

	// Set project to primary (first) project key.
	fields["project"] = map[string]string{"key": t.PrimaryProjectKey()}

	created, err := t.client.CreateIssue(ctx, fields)
	if err != nil {
		return nil, t.priorityRejectionHint(err, fields, issue.Priority, t.PrimaryProjectKey())
	}

	ti := jiraToTrackerIssue(created, t.priorityMap)
	return &ti, nil
}

func (t *Tracker) UpdateIssue(ctx context.Context, externalID string, issue *types.Issue) (*tracker.TrackerIssue, error) {
	mapper := t.FieldMapper()
	fields := mapper.IssueToTracker(issue)

	if err := t.client.UpdateIssue(ctx, externalID, fields); err != nil {
		return nil, t.priorityRejectionHint(err, fields, issue.Priority, t.projectKeyOf(externalID))
	}

	// Fetch current state to check whether a status transition is actually needed.
	current, err := t.client.GetIssue(ctx, externalID)
	if err != nil {
		return nil, err
	}

	desiredName, _ := mapper.StatusToTracker(issue.Status).(string)
	currentName := ""
	if current.Fields.Status != nil {
		currentName = current.Fields.Status.Name
	}

	if !strings.EqualFold(currentName, desiredName) {
		// Status differs — apply the workflow transition.
		if err := t.applyTransition(ctx, externalID, issue.Status); err != nil {
			return nil, err
		}
		// Re-fetch to return the state after the transition.
		current, err = t.client.GetIssue(ctx, externalID)
		if err != nil {
			return nil, err
		}
	}

	ti := jiraToTrackerIssue(current, t.priorityMap)
	return &ti, nil
}

// applyTransition finds and applies the Jira workflow transition matching the given beads status.
// If no matching transition is available (e.g., the issue is already in the target state or the
// workflow doesn't permit the path), it silently succeeds.
func (t *Tracker) applyTransition(ctx context.Context, key string, status types.Status) error {
	mapper := t.FieldMapper()
	desiredName, ok := mapper.StatusToTracker(status).(string)
	if !ok || desiredName == "" {
		return nil
	}

	transitions, err := t.client.GetIssueTransitions(ctx, key)
	if err != nil {
		return err
	}

	for _, tr := range transitions {
		if strings.EqualFold(tr.To.Name, desiredName) {
			return t.client.TransitionIssue(ctx, key, tr.ID)
		}
	}

	debug.Logf("jira: no available transition to %q for %s (%d transitions checked)\n", desiredName, key, len(transitions))
	return nil
}

// priorityRejectionHint wraps a Jira 400 that rejects the priority field with
// the name bd sent and the jira.priority_map.<n> key that controls it, so a
// project whose scheme lacks the default names (e.g. "P1 - Blocker" ...
// "P5 - Trivial") tells the user what to configure. Any other error is
// returned unchanged. The wrap keeps the original error (and *APIError) via %w.
func (t *Tracker) priorityRejectionHint(err error, fields map[string]interface{}, priority int, projectKey string) error {
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusBadRequest || apiErr.FieldErrors["priority"] == "" {
		return err
	}
	sent := ""
	if p, ok := fields["priority"].(map[string]string); ok {
		sent = p["name"]
	}
	level := strconv.Itoa(priority)
	mapKey := "jira.priority_map." + level
	source := "default name; " + mapKey + " is not set"
	if _, ok := t.priorityMap[level]; ok {
		source = "from " + mapKey
	}
	return fmt.Errorf("Jira rejected priority %q (bd priority %d, %s) for project %s; if %s's priority scheme lacks that name, set %s to one it offers: %w",
		sent, priority, source, projectKey, projectKey, mapKey, err)
}

// projectKeyOf returns the project prefix of a Jira issue key ("QAA-77" →
// "QAA"), or the primary project key when the key has no "-".
func (t *Tracker) projectKeyOf(issueKey string) string {
	if i := strings.LastIndex(issueKey, "-"); i > 0 {
		return issueKey[:i]
	}
	return t.PrimaryProjectKey()
}

func (t *Tracker) FieldMapper() tracker.FieldMapper {
	return &jiraFieldMapper{
		apiVersion:       t.apiVersion,
		statusMap:        t.statusMap,
		typeMap:          t.typeMap,
		priorityMap:      t.priorityMap,
		customFields:     t.customFields,
		typeCustomFields: t.typeCustomFields,
	}
}

func (t *Tracker) IsExternalRef(ref string) bool {
	return IsJiraExternalRef(ref, t.jiraURL)
}

func (t *Tracker) ExtractIdentifier(ref string) string {
	return ExtractJiraKey(ref)
}

func (t *Tracker) BuildExternalRef(issue *tracker.TrackerIssue) string {
	return fmt.Sprintf("%s/browse/%s", t.jiraURL, issue.Identifier)
}

// getConfig reads a config value from storage, falling back to env var.
// For yaml-only keys (e.g. jira.api_token), reads from config.yaml first
// to avoid leaking secrets when pushing the Dolt database to remotes.
func (t *Tracker) getConfig(ctx context.Context, key, envVar string) (string, error) {
	// Secret keys are stored in config.yaml, not the Dolt database,
	// to avoid leaking secrets when pushing to remotes.
	if config.IsYamlOnlyKey(key) {
		if val := config.GetString(key); val != "" {
			return val, nil
		}
		if envVar != "" {
			if envVal := os.Getenv(envVar); envVal != "" {
				return envVal, nil
			}
		}
		return "", nil
	}

	val, err := t.store.GetConfig(ctx, key)
	if err == nil && val != "" {
		return val, nil
	}
	if envVar != "" {
		if envVal := os.Getenv(envVar); envVal != "" {
			return envVal, nil
		}
	}
	return "", nil
}

func parseJiraCustomFieldValue(value string) (interface{}, error) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return "", nil
	}
	if strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
		var parsed interface{}
		if err := json.Unmarshal([]byte(trimmed), &parsed); err != nil {
			return nil, err
		}
		return parsed, nil
	}
	return trimmed, nil
}

// jiraToTrackerIssue converts a Jira API Issue to the generic TrackerIssue format.
// priorityMap is optional (nil uses hardcoded defaults).
func jiraToTrackerIssue(ji *Issue, priorityMap map[string]string) tracker.TrackerIssue {
	ti := tracker.TrackerIssue{
		ID:         ji.ID,
		Identifier: ji.Key,
		URL:        ji.Self,
		Title:      ji.Fields.Summary,
		Labels:     ji.Fields.Labels,
		Raw:        ji,
	}

	// Description: convert ADF to plain text
	ti.Description = DescriptionToPlainText(ji.Fields.Description)

	// Priority
	if ji.Fields.Priority != nil {
		ti.Priority = jiraPriorityToNumeric(ji.Fields.Priority.Name, priorityMap)
	}

	// State
	if ji.Fields.Status != nil {
		ti.State = ji.Fields.Status.Name
	}

	// Type
	if ji.Fields.IssueType != nil {
		ti.Type = ji.Fields.IssueType.Name
	}

	// Assignee
	if ji.Fields.Assignee != nil {
		ti.Assignee = ji.Fields.Assignee.DisplayName
		ti.AssigneeEmail = ji.Fields.Assignee.EmailAddress
		ti.AssigneeID = ji.Fields.Assignee.AccountID
	}

	// Timestamps
	if t, err := ParseTimestamp(ji.Fields.Created); err == nil {
		ti.CreatedAt = t
	}
	if t, err := ParseTimestamp(ji.Fields.Updated); err == nil {
		ti.UpdatedAt = t
	}

	// Store Jira-specific metadata
	ti.Metadata = map[string]interface{}{
		"source_system": fmt.Sprintf("jira:%s:%s", projectKeyFromIssue(ji), ji.Key),
	}
	if ji.Fields.IssueType != nil {
		ti.Metadata["jira_type"] = ji.Fields.IssueType.Name
	}

	return ti
}

// priorityMapLevel finds the bd level whose jira.priority_map entry matches
// name (case-insensitive). Levels are checked 0..4 in order, so a name shared
// by several levels maps back to the lowest-numbered (most severe) one.
func priorityMapLevel(name string, priorityMap map[string]string) (int, bool) {
	for v := 0; v <= 4; v++ {
		if jiraName, ok := priorityMap[strconv.Itoa(v)]; ok && strings.EqualFold(name, jiraName) {
			return v, true
		}
	}
	return 0, false
}

// jiraPriorityToNumeric converts a Jira priority name to a numeric value (0=highest, 4=lowest).
// If priorityMap is non-nil, it checks the custom mapping first (inverted: find which beads
// priority key maps to a Jira name matching the input).
func jiraPriorityToNumeric(name string, priorityMap map[string]string) int {
	// Check custom map first (inverted lookup: find beads key whose value matches name).
	if v, ok := priorityMapLevel(name, priorityMap); ok {
		return v
	}
	// Hardcoded defaults.
	switch strings.ToLower(name) {
	case "highest":
		return 0
	case "high":
		return 1
	case "medium":
		return 2
	case "low":
		return 3
	case "lowest":
		return 4
	default:
		return 2
	}
}

// projectKeyFromIssue extracts the project key from a Jira issue.
func projectKeyFromIssue(ji *Issue) string {
	if ji.Fields.Project != nil {
		return ji.Fields.Project.Key
	}
	// Fall back to extracting from issue key (e.g., "PROJ-123" → "PROJ")
	if idx := strings.LastIndex(ji.Key, "-"); idx > 0 {
		return ji.Key[:idx]
	}
	return ""
}
