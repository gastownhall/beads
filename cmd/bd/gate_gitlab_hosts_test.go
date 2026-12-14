package main

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func stubGLabHosts(t *testing.T, hosts map[string]glabHost) {
	t.Helper()
	previous := glabHostsFunc
	glabHostsFunc = func() (map[string]glabHost, error) { return hosts, nil }
	t.Cleanup(func() { glabHostsFunc = previous })
}

// A self-managed instance under a relative URL root: the web UI and API live
// at web.corp.test/gitlab and git remotes use git.corp.test.
var (
	glLegacyAPIHost = map[string]glabHost{"git.corp.test": {APIHost: "web.corp.test/gitlab"}}
	glSubfolderSSH  = map[string]glabHost{"web.corp.test": {Subfolder: "/gitlab/", SSHHost: "git.corp.test"}}
)

func TestGitLabURLHostResolution(t *testing.T) {
	for _, tt := range []struct {
		name, repo    string
		hosts         map[string]glabHost
		project, host string
		hint          bool
		errContains   string
	}{
		{name: "api_host path, browser URL", repo: "https://web.corp.test/gitlab/ns/proj", hosts: glLegacyAPIHost, project: "ns%2Fproj", host: "git.corp.test"},
		{name: "api_host path, git host URL", repo: "https://git.corp.test/ns/proj", hosts: glLegacyAPIHost, project: "ns%2Fproj", host: "git.corp.test"},
		{name: "api_host path, nested namespace", repo: "https://web.corp.test/gitlab/ns/sub/proj.git", hosts: glLegacyAPIHost, project: "ns%2Fsub%2Fproj", host: "git.corp.test"},
		{name: "subfolder, browser URL", repo: "https://web.corp.test/gitlab/ns/sub/proj", hosts: glSubfolderSSH, project: "ns%2Fsub%2Fproj", host: "web.corp.test"},
		{name: "subfolder, ssh_host URL", repo: "https://git.corp.test/ns/proj", hosts: glSubfolderSSH, project: "ns%2Fproj", host: "web.corp.test"},
		{name: "host case ignored", repo: "https://WEB.Corp.Test/gitlab/ns/proj", hosts: glSubfolderSSH, project: "ns%2Fproj", host: "web.corp.test"},
		{name: "subfolder is case sensitive", repo: "https://web.corp.test/GitLab/ns/proj", hosts: glSubfolderSSH, project: "GitLab%2Fns%2Fproj", host: "web.corp.test"},
		{name: "nested subfolder", repo: "https://example.test/apps/gitlab/team/project", hosts: map[string]glabHost{"example.test": {Subfolder: "apps/gitlab"}}, project: "team%2Fproject", host: "example.test"},
		{name: "subfolder wins over api_host path", repo: "https://k.test/gl/team/project", hosts: map[string]glabHost{"k.test": {APIHost: "k.test/other", Subfolder: "gl"}}, project: "team%2Fproject", host: "k.test"},
		{name: "api_host without path plus subfolder", repo: "https://api.test/gl/team/project", hosts: map[string]glabHost{"k.test": {APIHost: "api.test", Subfolder: "gl"}}, project: "team%2Fproject", host: "k.test"},
		{name: "port kept in key", repo: "https://code.example.org:8443/gitlab/team/project", hosts: map[string]glabHost{"code.example.org:8443": {Subfolder: "gitlab"}}, project: "team%2Fproject", host: "code.example.org:8443"},
		{name: "longest subfolder wins", repo: "https://web.corp.test/gitlab/ns/proj", hosts: map[string]glabHost{"git.corp.test": {APIHost: "web.corp.test/gitlab"}, "web.corp.test": {}}, project: "ns%2Fproj", host: "git.corp.test"},
		{name: "root instance on the same host", repo: "https://web.corp.test/ns/proj", hosts: map[string]glabHost{"git.corp.test": {APIHost: "web.corp.test/gitlab"}, "web.corp.test": {}}, project: "ns%2Fproj", host: "web.corp.test"},
		{name: "exact key breaks a tie", repo: "https://a.test/team/project", hosts: map[string]glabHost{"a.test": {}, "b.test": {APIHost: "a.test"}}, project: "team%2Fproject", host: "a.test"},
		{name: "unconfigured gitlab.com", repo: "https://gitlab.com/team/project", project: "team%2Fproject", host: "gitlab.com", hint: true},
		{name: "outside the subfolder", repo: "https://web.corp.test/other/ns/proj", hosts: glLegacyAPIHost, project: "other%2Fns%2Fproj", host: "web.corp.test", hint: true},
		{name: "ambiguous", repo: "https://web.corp.test/gitlab/ns/proj", hosts: map[string]glabHost{"a.test": {APIHost: "web.corp.test/gitlab"}, "b.test": {APIHost: "web.corp.test/gitlab"}}, errContains: "a.test, b.test"},
		{name: "no project after subfolder", repo: "https://web.corp.test/gitlab/proj", hosts: glSubfolderSSH, errContains: "NAMESPACE/PROJECT"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			stubGLabHosts(t, tt.hosts)
			project, host, hint, err := resolveGitLabProject(tt.repo)
			if tt.errContains != "" {
				if err == nil || !strings.Contains(err.Error(), tt.errContains) {
					t.Fatalf("err = %v, want it to contain %q", err, tt.errContains)
				}
				return
			}
			if err != nil || project != tt.project || host != tt.host || (hint != "") != tt.hint {
				t.Fatalf("resolve = %q %q hint=%q err=%v, want %q %q hint=%v", project, host, hint, err, tt.project, tt.host, tt.hint)
			}
		})
	}
}

func TestGitLabURLHostArguments(t *testing.T) {
	stubGLabHosts(t, glLegacyAPIHost)
	want := []string{"api", "projects/ns%2Fproj/pipelines/42", "--method", "GET", "--hostname", "git.corp.test"}
	var response glPipeline
	if err := queryGitLabAPI("https://web.corp.test/gitlab/ns/proj", "pipelines/42", glFixtureRunner(t, want, `{"id":42,"status":"running"}`), &response); err != nil {
		t.Fatal(err)
	}

	failing := func(...string) ([]byte, []byte, error) {
		return nil, []byte("glab: HTTP 404"), errors.New("exit status 1")
	}
	err := queryGitLabAPI("https://web.corp.test/other/ns/proj", "pipelines/42", failing, &response)
	if err == nil || !strings.Contains(err.Error(), "HTTP 404") || !strings.Contains(err.Error(), `no glab host configuration matches "web.corp.test"`) {
		t.Fatalf("unmatched host error = %v", err)
	}
	err = queryGitLabAPI("https://web.corp.test/gitlab/ns/proj", "pipelines/42", failing, &response)
	if err == nil || strings.Contains(err.Error(), "no glab host configuration") {
		t.Fatalf("matched host error = %v", err)
	}
}

func TestGitLabURLHostConfigError(t *testing.T) {
	previous := glabHostsFunc
	glabHostsFunc = func() (map[string]glabHost, error) { return nil, errors.New("broken config") }
	t.Cleanup(func() { glabHostsFunc = previous })
	if _, _, _, err := resolveGitLabProject("https://web.corp.test/gitlab/ns/proj"); err == nil || !strings.Contains(err.Error(), "broken config") {
		t.Fatalf("err = %v", err)
	}
	if project, host, _, err := resolveGitLabProject("ns/proj"); err != nil || project != "ns%2Fproj" || host != "" {
		t.Fatalf("bare path read the glab config: %q %q %v", project, host, err)
	}
}

func writeGLabConfig(t *testing.T, dir, content string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.yml"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func clearGLabEnv(t *testing.T) {
	t.Helper()
	for _, name := range []string{"GLAB_CONFIG_DIR", "XDG_CONFIG_HOME", "LOCALAPPDATA", "APPDATA", "GITLAB_API_HOST", "GITLAB_SUBFOLDER", "GITLAB_SSH_HOST"} {
		t.Setenv(name, "")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
}

func TestLoadGLabHosts(t *testing.T) {
	const config = `
git_protocol: ssh
hosts:
  git.corp.test:
    api_host: web.corp.test/gitlab
    token: secret
  web.corp.test:
    subfolder: gitlab
    ssh_host: git.corp.test
`
	want := map[string]glabHost{"git.corp.test": {APIHost: "web.corp.test/gitlab"}, "web.corp.test": {Subfolder: "gitlab", SSHHost: "git.corp.test"}}

	t.Run("GLAB_CONFIG_DIR", func(t *testing.T) {
		clearGLabEnv(t)
		dir := t.TempDir()
		writeGLabConfig(t, dir, config)
		writeGLabConfig(t, filepath.Join(os.Getenv("HOME"), ".config", "glab-cli"), "hosts: {other.test: {}}\n")
		t.Setenv("GLAB_CONFIG_DIR", dir)
		if hosts, err := loadGLabHosts(); err != nil || !reflect.DeepEqual(hosts, want) {
			t.Fatalf("hosts = %v %v", hosts, err)
		}
	})
	t.Run("legacy before XDG", func(t *testing.T) {
		clearGLabEnv(t)
		xdg := t.TempDir()
		t.Setenv("XDG_CONFIG_HOME", xdg)
		writeGLabConfig(t, filepath.Join(xdg, "glab-cli"), "hosts: {other.test: {}}\n")
		if hosts, err := loadGLabHosts(); err != nil || !reflect.DeepEqual(hosts, map[string]glabHost{"other.test": {}}) {
			t.Fatalf("XDG hosts = %v %v", hosts, err)
		}
		writeGLabConfig(t, filepath.Join(os.Getenv("HOME"), ".config", "glab-cli"), config)
		if hosts, err := loadGLabHosts(); err != nil || !reflect.DeepEqual(hosts, want) {
			t.Fatalf("legacy hosts = %v %v", hosts, err)
		}
	})
	t.Run("no config", func(t *testing.T) {
		clearGLabEnv(t)
		t.Setenv("GLAB_CONFIG_DIR", t.TempDir())
		if hosts, err := loadGLabHosts(); err != nil || hosts != nil {
			t.Fatalf("hosts = %v %v", hosts, err)
		}
	})
	t.Run("invalid config", func(t *testing.T) {
		clearGLabEnv(t)
		dir := t.TempDir()
		writeGLabConfig(t, dir, "hosts: [\n")
		t.Setenv("GLAB_CONFIG_DIR", dir)
		if _, err := loadGLabHosts(); err == nil || !strings.Contains(err.Error(), "parse glab config") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("environment overrides", func(t *testing.T) {
		clearGLabEnv(t)
		dir := t.TempDir()
		writeGLabConfig(t, dir, "hosts:\n  web.corp.test:\n    subfolder: old\n")
		t.Setenv("GLAB_CONFIG_DIR", dir)
		t.Setenv("GITLAB_SUBFOLDER", "gitlab")
		t.Setenv("GITLAB_SSH_HOST", "git.corp.test")
		hosts, err := loadGLabHosts()
		if err != nil || !reflect.DeepEqual(hosts, map[string]glabHost{"web.corp.test": {Subfolder: "gitlab", SSHHost: "git.corp.test"}}) {
			t.Fatalf("hosts = %v %v", hosts, err)
		}
	})
}
