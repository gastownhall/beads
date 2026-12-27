package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"os/exec"
	"strconv"
	"strings"

	"github.com/steveyegge/beads/internal/types"
)

// GitLab API contracts: pipelines use id (not iid); merge requests use the
// project-local iid. Keep the response fields explicit rather than decoding
// presentation output from glab ci or glab mr.
type glPipeline struct {
	ID     int64  `json:"id"`
	Status string `json:"status"`
	SHA    string `json:"sha"`
	Ref    string `json:"ref"`
	Source string `json:"source"`
}

type glMergeRequest struct {
	IID   int64  `json:"iid"`
	State string `json:"state"`
	Title string `json:"title"`
}

var runGLCommandFunc ghCommandRunner = runGLCommand

func runGLCommand(args ...string) (stdout, stderr []byte, err error) {
	cmd := exec.Command("glab", args...) // #nosec G204 -- argument vector, no shell
	var out, diagnostic bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &diagnostic
	err = cmd.Run()
	return out.Bytes(), diagnostic.Bytes(), err
}

func isGitLabGateType(gateType string) bool {
	return gateType == "gl:pipeline" || gateType == "gl:mr"
}

func gitlabRepoFromIssue(issue *types.Issue) (string, error) {
	if issue == nil || len(issue.Metadata) == 0 || string(issue.Metadata) == "null" {
		return "", nil
	}
	var metadata map[string]json.RawMessage
	if err := json.Unmarshal(issue.Metadata, &metadata); err != nil {
		return "", fmt.Errorf("metadata must be a JSON object: %w", err)
	}
	raw, exists := metadata["repo"]
	if !exists {
		return "", nil
	}
	var repo *string
	if err := json.Unmarshal(raw, &repo); err != nil || repo == nil {
		return "", fmt.Errorf("metadata.repo must be a string")
	}
	if *repo != "" {
		if _, _, err := gitlabProjectSelector(*repo); err != nil {
			return "", err
		}
	}
	return *repo, nil
}

// An empty selector delegates remote/project and authenticated-host selection
// to glab. This supports configured self-managed hosts regardless of their
// name. Bare paths allow nested namespaces; URLs disambiguate arbitrary hosts.
// The check is syntactic: a URL's path may still carry a GitLab subfolder,
// which resolveGitLabProject strips against glab's host configuration.
func gitlabProjectSelector(repo string) (project, host string, err error) {
	if repo == "" {
		return ":fullpath", "", nil
	}
	path, host, err := splitGitLabRepo(repo)
	if err != nil {
		return "", "", err
	}
	if err := validateGitLabProjectPath(path); err != nil {
		return "", "", err
	}
	return url.PathEscape(path), host, nil
}

// splitGitLabRepo returns a non-empty repo's project path, without a trailing
// .git, and the host of a URL-form repo with any default port dropped.
func splitGitLabRepo(repo string) (path, host string, err error) {
	if strings.Contains(repo, "://") {
		u, parseErr := url.Parse(repo)
		if parseErr != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return "", "", fmt.Errorf("invalid GitLab project URL %q: use https://HOST/NAMESPACE/PROJECT or NAMESPACE/PROJECT", repo)
		}
		host, repo = u.Host, strings.Trim(u.Path, "/")
		if port := u.Port(); port == "" || (u.Scheme == "https" && port == "443") || (u.Scheme == "http" && port == "80") {
			host = strings.TrimSuffix(strings.TrimSuffix(u.Host, ":"+port), ":")
		}
		if strings.EqualFold(host, "www."+glabDefaultHost) {
			host = glabDefaultHost
		}
	}
	return strings.TrimSuffix(repo, ".git"), host, nil
}

func validateGitLabProjectPath(path string) error {
	parts := strings.Split(path, "/")
	if len(parts) < 2 {
		return fmt.Errorf("GitLab repo must use NAMESPACE/PROJECT or https://HOST/NAMESPACE/PROJECT")
	}
	for _, part := range parts {
		if part == "-" {
			return fmt.Errorf("GitLab path %q names a page inside a project; use the project URL or NAMESPACE/PROJECT", path)
		}
		if part == "" || part == "." || part == ".." || strings.TrimFunc(part, isGitLabPathRune) != "" {
			return fmt.Errorf("invalid GitLab project path %q", path)
		}
	}
	return nil
}

func isGitLabPathRune(c rune) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.'
}

// resolveGitLabProject turns a repo into the project selector and --hostname
// that glab needs. A URL-form repo is matched against glab's host
// configuration so that an instance served under a subfolder, or reached
// through a separate API or SSH host, resolves to its config entry with the
// subfolder stripped from the project path. A URL host that matches no entry is
// still sent to glab, which serves gitlab.com and env-configured hosts without
// one; hint explains a 404 when the resolved host has no subfolder.
func resolveGitLabProject(repo string) (project, host, hint string, err error) {
	if repo == "" {
		return ":fullpath", "", "", nil
	}
	path, host, err := splitGitLabRepo(repo)
	if err != nil || host == "" {
		project, host, err = gitlabProjectSelector(repo)
		return project, host, "", err
	}
	hosts, loadErr := glabHostsFunc()
	key, stripped, matched, err := matchGLabHost(host, path, hosts)
	if err != nil {
		return "", "", "", err
	}
	if !matched {
		key, stripped = strings.ToLower(host), path
	}
	if err := validateGitLabProjectPath(stripped); err != nil {
		if matched {
			return "", "", "", fmt.Errorf("GitLab URL %q under glab host %q: %w", repo, key, err)
		}
		return "", "", "", err
	}
	if _, subfolder := glabAPIBase(key, hosts[key]); subfolder == "" && !strings.EqualFold(key, glabDefaultHost) {
		hint = fmt.Sprintf("glab host %q has no subfolder; if GitLab is served under one, run `glab config set subfolder <path> --host %s`, and set `ssh_host` too if git uses another host", key, key)
		if loadErr != nil {
			hint = fmt.Sprintf("%s (%v)", hint, loadErr)
		}
	}
	if strings.Contains(key, ":") {
		return "", "", "", fmt.Errorf("GitLab URL %q needs glab host %q, which glab api --hostname cannot take (it refuses ports); use NAMESPACE/PROJECT from a checkout whose git remote is on that host", repo, key)
	}
	return url.PathEscape(stripped), key, hint, nil
}

func queryGitLabAPI(repo, resource string, runGL ghCommandRunner, result interface{}) error {
	project, host, hint, err := resolveGitLabProject(repo)
	if err != nil {
		return err
	}
	args := []string{"api", "projects/" + project + "/" + resource, "--method", "GET"}
	if host != "" {
		args = append(args, "--hostname", host)
	}
	stdout, stderr, err := runGL(args...)
	if err != nil {
		diagnostic := strings.TrimSpace(string(stderr))
		if hint != "" && strings.Contains(diagnostic, "404") {
			return fmt.Errorf("glab api failed: %w: %s (%s)", err, diagnostic, hint)
		}
		return fmt.Errorf("glab api failed: %w: %s", err, diagnostic)
	}
	if err := json.Unmarshal(stdout, result); err != nil {
		return fmt.Errorf("parse glab API response: %w", err)
	}
	return nil
}

func checkGLPipeline(gate *types.Issue) (resolved, escalated bool, reason string, err error) {
	return checkGLPipelineWithRunner(gate, runGLCommandFunc)
}

func checkGLPipelineWithRunner(gate *types.Issue, runGL ghCommandRunner) (resolved, escalated bool, reason string, err error) {
	if gate.AwaitID == "" {
		return false, false, "no pipeline ID specified - run bd gate discover", nil
	}
	if !isNumericID(gate.AwaitID) {
		return false, false, "", fmt.Errorf("GitLab pipeline await_id must be a numeric pipeline ID")
	}
	repo, err := gitlabRepoFromIssue(gate)
	if err != nil {
		return false, false, "", err
	}
	var pipeline glPipeline
	if err := queryGitLabAPI(repo, "pipelines/"+gate.AwaitID, runGL, &pipeline); err != nil {
		return false, false, "", err
	}
	if strconv.FormatInt(pipeline.ID, 10) != gate.AwaitID {
		return false, false, "", fmt.Errorf("GitLab response pipeline ID does not match await_id")
	}
	switch pipeline.Status {
	case "success":
		return true, false, "GitLab pipeline succeeded", nil
	case "failed", "canceled":
		return false, true, "GitLab pipeline " + pipeline.Status, nil
	default:
		return false, false, "GitLab pipeline status: " + pipeline.Status, nil
	}
}

func checkGLMR(gate *types.Issue) (resolved, escalated bool, reason string, err error) {
	return checkGLMRWithRunner(gate, runGLCommandFunc)
}

func checkGLMRWithRunner(gate *types.Issue, runGL ghCommandRunner) (resolved, escalated bool, reason string, err error) {
	if gate.AwaitID == "" {
		return false, false, "no merge request IID specified", nil
	}
	if !isNumericID(gate.AwaitID) {
		return false, false, "", fmt.Errorf("GitLab merge request await_id must be a numeric project-local IID")
	}
	repo, err := gitlabRepoFromIssue(gate)
	if err != nil {
		return false, false, "", err
	}
	var mr glMergeRequest
	if err := queryGitLabAPI(repo, "merge_requests/"+gate.AwaitID, runGL, &mr); err != nil {
		return false, false, "", err
	}
	if strconv.FormatInt(mr.IID, 10) != gate.AwaitID {
		return false, false, "", fmt.Errorf("GitLab response merge request IID does not match await_id")
	}
	switch mr.State {
	case "merged":
		return true, false, fmt.Sprintf("merge request '%s' merged", mr.Title), nil
	case "closed":
		return false, true, fmt.Sprintf("merge request '%s' closed without merging", mr.Title), nil
	default:
		return false, false, "GitLab merge request state: " + mr.State, nil
	}
}

// glDiscoveryPageSize bounds how many of the newest pipelines for the HEAD
// commit are inspected. One request keeps discovery cheap while letting an
// unrelated newest pipeline (for example a tag pipeline on the same commit)
// avoid shadowing a valid branch or merge request pipeline behind it.
const glDiscoveryPageSize = 20

const (
	glMergeRequestRefPrefix = "refs/merge-requests/"
	glMergeRequestRefSuffix = "/head"
	glMergeRequestEvent     = "merge_request_event"
)

// isGLMergeRequestHeadRef reports whether ref is exactly
// refs/merge-requests/<positive iid>/head, the ref GitLab reports for
// pipelines that run only for merge requests.
func isGLMergeRequestHeadRef(ref string) bool {
	if !strings.HasPrefix(ref, glMergeRequestRefPrefix) || !strings.HasSuffix(ref, glMergeRequestRefSuffix) {
		return false
	}
	iid := strings.TrimSuffix(strings.TrimPrefix(ref, glMergeRequestRefPrefix), glMergeRequestRefSuffix)
	if iid == "" || iid[0] == '0' {
		return false
	}
	for _, c := range iid {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// acceptsGLDiscoveredPipeline requires the exact HEAD commit and either the
// requested branch ref, or a merge request head ref created by a merge request
// event. Tag, foreign-branch, merge-result and other-source pipelines are not
// accepted.
func acceptsGLDiscoveredPipeline(pipeline glPipeline, branch, sha string) bool {
	if pipeline.ID <= 0 || pipeline.SHA != sha {
		return false
	}
	if pipeline.Ref == branch {
		return true
	}
	return pipeline.Source == glMergeRequestEvent && isGLMergeRequestHeadRef(pipeline.Ref)
}

// discoverGLPipelineWithRunner returns the newest pipeline for sha that ran on
// branch or, for merge-request-only projects, on a merge request head ref. The
// request filters by commit only, because GitLab's ref filter would exclude
// merge request pipelines, and the response is checked client side. An empty
// result list means no pipeline exists yet; a non-empty list with no accepted
// pipeline is an error.
func discoverGLPipelineWithRunner(gate *types.Issue, branch, sha string, runGL ghCommandRunner) (string, error) {
	if branch == "" || branch == "HEAD" || sha == "" {
		return "", fmt.Errorf("GitLab discovery requires the current branch and HEAD commit")
	}
	repo, err := gitlabRepoFromIssue(gate)
	if err != nil {
		return "", err
	}
	query := url.Values{"sha": {sha}, "order_by": {"id"}, "sort": {"desc"}, "per_page": {strconv.Itoa(glDiscoveryPageSize)}}
	var pipelines []glPipeline
	if err := queryGitLabAPI(repo, "pipelines?"+query.Encode(), runGL, &pipelines); err != nil {
		return "", err
	}
	if len(pipelines) == 0 {
		return "", nil
	}
	for _, pipeline := range pipelines {
		if acceptsGLDiscoveredPipeline(pipeline, branch, sha) {
			return strconv.FormatInt(pipeline.ID, 10), nil
		}
	}
	return "", fmt.Errorf("no GitLab pipeline among the newest %d for the requested HEAD matches the branch or a merge request head ref", glDiscoveryPageSize)
}
