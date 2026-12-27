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
	stubGLabHostsErr(t, hosts, nil)
}

func stubGLabHostsErr(t *testing.T, hosts map[string]glabHost, err error) {
	t.Helper()
	previous := glabHostsFunc
	glabHostsFunc = func() (map[string]glabHost, error) { return hosts, err }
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
		{name: "unmatched host is lowercased", repo: "https://GitLab.Example.com/ns/proj", project: "ns%2Fproj", host: "gitlab.example.com", hint: true},
		{name: "empty port", repo: "https://web.corp.test:/gitlab/ns/proj", hosts: glSubfolderSSH, project: "ns%2Fproj", host: "web.corp.test"},
		{name: "www.gitlab.com", repo: "https://www.gitlab.com/ns/proj", project: "ns%2Fproj", host: "gitlab.com"},
		{name: "clone URL", repo: "ssh://git@git.corp.test/ns/proj.git", errContains: "use https://HOST/NAMESPACE/PROJECT"},
		{name: "trailing slash", repo: "https://web.corp.test/gitlab/ns/proj/", hosts: glSubfolderSSH, project: "ns%2Fproj", host: "web.corp.test"},
		{name: "inherited ssh_host never picks gitlab.com", repo: "https://git.corp.test/ns/proj", hosts: map[string]glabHost{"web.corp.test": {APIHost: "web.corp.test", Subfolder: "gitlab", SSHHost: "git.corp.test", Own: true}, "gitlab.com": {APIHost: "gitlab.com", Subfolder: "gitlab", SSHHost: "git.corp.test", Own: true, Default: true}}, project: "ns%2Fproj", host: "web.corp.test"},
		{name: "default https port", repo: "https://web.corp.test:443/gitlab/ns/proj", hosts: glSubfolderSSH, project: "ns%2Fproj", host: "web.corp.test"},
		{name: "default https port, uppercase scheme", repo: "HTTPS://web.corp.test:443/gitlab/ns/proj", hosts: glSubfolderSSH, project: "ns%2Fproj", host: "web.corp.test"},
		{name: "default http port", repo: "http://web.corp.test:80/gitlab/ns/proj", hosts: glSubfolderSSH, project: "ns%2Fproj", host: "web.corp.test"},
		{name: "https on port 80 keeps the port", repo: "https://web.corp.test:80/gitlab/ns/proj", hosts: glSubfolderSSH, errContains: "refuses ports"},
		{name: "gitlab.com has no subfolder", repo: "https://gitlab.com/gitlab/x/y", hosts: map[string]glabHost{"gitlab.com": {Subfolder: "gitlab", Default: true}}, project: "gitlab%2Fx%2Fy", host: "gitlab.com"},
		{name: "inherited settings go to the default host", repo: "https://git.corp.test/ns/proj", hosts: map[string]glabHost{"web.corp.test": {Subfolder: "gitlab", SSHHost: "git.corp.test", Default: true}, "other.test": {Subfolder: "gitlab", SSHHost: "git.corp.test"}}, project: "ns%2Fproj", host: "web.corp.test"},
		{name: "own settings beat inherited", repo: "https://git.corp.test/ns/proj", hosts: map[string]glabHost{"web.corp.test": {Subfolder: "gitlab", SSHHost: "git.corp.test", Own: true}, "other.test": {SSHHost: "git.corp.test"}}, project: "ns%2Fproj", host: "web.corp.test"},
		{name: "ambiguous never suggests gitlab.com", repo: "https://web.corp.test/gitlab/ns/proj", hosts: map[string]glabHost{"gitlab.com": {APIHost: "web.corp.test/gitlab"}, "z.test": {APIHost: "web.corp.test/gitlab"}}, errContains: "https://z.test/NAMESPACE/PROJECT"},
		{name: "port in key", repo: "https://code.example.org:8443/gitlab/team/project", hosts: map[string]glabHost{"code.example.org:8443": {Subfolder: "gitlab"}}, errContains: "refuses ports"},
		{name: "unmatched port", repo: "https://code.example.org:8443/team/project", errContains: "refuses ports"},
		{name: "page URL", repo: "https://web.corp.test/gitlab/ns/proj/-/merge_requests/3", hosts: glSubfolderSSH, errContains: "page inside a project"},
		{name: "default gitlab.com entry", repo: "https://gitlab.com/team/project", hosts: map[string]glabHost{"gitlab.com": {}}, project: "team%2Fproject", host: "gitlab.com"},
		{name: "longest subfolder wins", repo: "https://web.corp.test/gitlab/ns/proj", hosts: map[string]glabHost{"git.corp.test": {APIHost: "web.corp.test/gitlab"}, "web.corp.test": {}}, project: "ns%2Fproj", host: "git.corp.test"},
		{name: "root instance on the same host", repo: "https://web.corp.test/ns/proj", hosts: map[string]glabHost{"git.corp.test": {APIHost: "web.corp.test/gitlab"}, "web.corp.test": {}}, project: "ns%2Fproj", host: "web.corp.test", hint: true},
		{name: "exact key breaks a tie", repo: "https://a.test/team/project", hosts: map[string]glabHost{"a.test": {}, "b.test": {APIHost: "a.test"}}, project: "team%2Fproject", host: "a.test", hint: true},
		{name: "unconfigured gitlab.com", repo: "https://gitlab.com/team/project", project: "team%2Fproject", host: "gitlab.com"},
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

	failWith := func(stderr string) ghCommandRunner {
		return func(...string) ([]byte, []byte, error) { return nil, []byte(stderr), errors.New("exit status 1") }
	}
	const hint = `glab host "web.corp.test" has no subfolder`
	for _, tt := range []struct {
		repo, stderr string
		wantHint     bool
	}{
		{"https://web.corp.test/other/ns/proj", "glab: HTTP 404", true},
		{"https://web.corp.test/other/ns/proj", "glab: HTTP 401", false},
		{"https://web.corp.test/gitlab/ns/proj", "glab: HTTP 404", false},
	} {
		err := queryGitLabAPI(tt.repo, "pipelines/42", failWith(tt.stderr), &response)
		if err == nil || !strings.Contains(err.Error(), tt.stderr) || strings.Contains(err.Error(), hint) != tt.wantHint {
			t.Errorf("%s with %q: err = %v, want hint %v", tt.repo, tt.stderr, err, tt.wantHint)
		}
	}
}

func TestGitLabURLHostConfigError(t *testing.T) {
	stubGLabHostsErr(t, nil, errors.New("broken config"))
	project, host, hint, err := resolveGitLabProject("https://web.corp.test/gitlab/ns/proj")
	if err != nil || project != "gitlab%2Fns%2Fproj" || host != "web.corp.test" || !strings.Contains(hint, "broken config") {
		t.Fatalf("resolve = %q %q hint=%q err=%v", project, host, hint, err)
	}
	if project, host, _, err := resolveGitLabProject("ns/proj"); err != nil || project != "ns%2Fproj" || host != "" {
		t.Fatalf("bare path read the glab config: %q %q %v", project, host, err)
	}
}

func TestGitLabURLHostHint(t *testing.T) {
	stubGLabHosts(t, map[string]glabHost{"web.corp.test": {APIHost: "web.corp.test", Own: true}, "sub.corp.test": {Subfolder: "gitlab", Default: true}, "gitlab.com": {Subfolder: "gitlab"}})
	project, host, hint, err := resolveGitLabProject("https://web.corp.test/gitlab/ns/proj")
	if err != nil || project != "gitlab%2Fns%2Fproj" || host != "web.corp.test" || !strings.Contains(hint, "--host web.corp.test") {
		t.Fatalf("entry without a subfolder: resolve = %q %q hint=%q err=%v", project, host, hint, err)
	}
	for _, repo := range []string{"https://sub.corp.test/gitlab/ns/proj", "https://gitlab.com/ns/proj", "https://www.gitlab.com/ns/proj"} {
		if _, host, hint, err := resolveGitLabProject(repo); err != nil || hint != "" {
			t.Errorf("%s: host=%q hint=%q err=%v", repo, host, hint, err)
		}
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
	for _, name := range []string{"GLAB_CONFIG_DIR", "XDG_CONFIG_HOME", "LOCALAPPDATA", "APPDATA", "GITLAB_HOST", "GITLAB_URI", "GL_HOST", "GITLAB_API_HOST", "GITLAB_SUBFOLDER", "GITLAB_SSH_HOST"} {
		t.Setenv(name, "")
	}
	t.Setenv("XDG_CONFIG_DIRS", t.TempDir())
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
	want := map[string]glabHost{"git.corp.test": {APIHost: "web.corp.test/gitlab", Own: true}, "web.corp.test": {Subfolder: "gitlab", SSHHost: "git.corp.test", Own: true}, "gitlab.com": {Default: true}}
	load := func(t *testing.T) map[string]glabHost {
		t.Helper()
		hosts, err := loadGLabHosts()
		if err != nil {
			t.Fatal(err)
		}
		return hosts
	}
	useConfig := func(t *testing.T, content string) {
		t.Helper()
		dir := t.TempDir()
		writeGLabConfig(t, dir, content)
		t.Setenv("GLAB_CONFIG_DIR", dir)
	}

	t.Run("GLAB_CONFIG_DIR", func(t *testing.T) {
		clearGLabEnv(t)
		writeGLabConfig(t, filepath.Join(os.Getenv("HOME"), ".config", "glab-cli"), "hosts: {other.test: {}}\n")
		useConfig(t, config)
		if hosts := load(t); !reflect.DeepEqual(hosts, want) {
			t.Fatalf("hosts = %v", hosts)
		}
	})
	t.Run("search order", func(t *testing.T) {
		clearGLabEnv(t)
		empty, system := t.TempDir(), t.TempDir()
		t.Setenv("XDG_CONFIG_DIRS", empty+string(os.PathListSeparator)+system)
		writeGLabConfig(t, filepath.Join(system, "glab-cli"), "hosts: {system.test: {}}\n")
		if hosts := load(t); !reflect.DeepEqual(hosts, map[string]glabHost{"system.test": {}, "gitlab.com": {Default: true}}) {
			t.Fatalf("system hosts = %v", hosts)
		}
		xdg := t.TempDir()
		t.Setenv("XDG_CONFIG_HOME", xdg)
		writeGLabConfig(t, filepath.Join(xdg, "glab-cli"), "hosts: {other.test: {}}\n")
		if hosts := load(t); !reflect.DeepEqual(hosts, map[string]glabHost{"other.test": {}, "gitlab.com": {Default: true}}) {
			t.Fatalf("XDG hosts = %v", hosts)
		}
		writeGLabConfig(t, filepath.Join(os.Getenv("HOME"), ".config", "glab-cli"), config)
		if hosts := load(t); !reflect.DeepEqual(hosts, want) {
			t.Fatalf("legacy hosts = %v", hosts)
		}
	})
	t.Run("no config", func(t *testing.T) {
		clearGLabEnv(t)
		t.Setenv("GLAB_CONFIG_DIR", t.TempDir())
		if hosts := load(t); !reflect.DeepEqual(hosts, map[string]glabHost{"gitlab.com": {Default: true}}) {
			t.Fatalf("hosts = %v", hosts)
		}
	})
	t.Run("invalid YAML", func(t *testing.T) {
		clearGLabEnv(t)
		useConfig(t, "hosts: [\n  glpat-secret\n")
		_, err := loadGLabHosts()
		if err == nil || !strings.Contains(err.Error(), "invalid YAML") || strings.Contains(err.Error(), "glpat") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("lenient like glab", func(t *testing.T) {
		clearGLabEnv(t)
		useConfig(t, `
host: web.corp.test
subfolder: gitlab
hosts:
  a.test:
    gitlab_ssh_host: git.a.test
  a.test:
    ssh_host: ignored.test
  b.test: glpat-not-a-mapping
  c.test:
    subfolder: [x]
    api_host: &api api.c.test
  d.test:
    api_host: *api
    subfolder: ""
`)
		wantHosts := map[string]glabHost{
			"a.test":        {Subfolder: "gitlab"},
			"b.test":        {Subfolder: "gitlab"},
			"c.test":        {Subfolder: "gitlab", APIHost: "api.c.test", Own: true},
			"d.test":        {Subfolder: "gitlab", APIHost: "api.c.test", Own: true},
			"web.corp.test": {Subfolder: "gitlab", Default: true},
		}

		if hosts := load(t); !reflect.DeepEqual(hosts, wantHosts) {
			t.Fatalf("hosts = %v", hosts)
		}
	})
	t.Run("default host case", func(t *testing.T) {
		for name, defaultHost := range map[string]string{"bare": "Web.Corp.Test", "with scheme": "https://Web.Corp.Test"} {
			t.Run(name, func(t *testing.T) {
				clearGLabEnv(t)
				useConfig(t, "hosts:\n  web.corp.test:\n    subfolder: gitlab\n")
				t.Setenv("GITLAB_HOST", defaultHost)
				want := map[string]glabHost{"web.corp.test": {Subfolder: "gitlab", Own: true, Default: true}}
				if hosts := load(t); !reflect.DeepEqual(hosts, want) {
					t.Fatalf("hosts = %v", hosts)
				}
			})
		}
		t.Run("no config entry", func(t *testing.T) {
			clearGLabEnv(t)
			useConfig(t, "hosts: {}\n")
			t.Setenv("GITLAB_HOST", "Web.Corp.Test")
			want := map[string]glabHost{"web.corp.test": {Default: true}}
			if hosts := load(t); !reflect.DeepEqual(hosts, want) {
				t.Fatalf("hosts = %v", hosts)
			}
		})
		t.Run("exact config key wins", func(t *testing.T) {
			clearGLabEnv(t)
			useConfig(t, "hosts:\n  Web.Corp.Test:\n    subfolder: a\n  web.corp.test:\n    subfolder: b\n")
			t.Setenv("GITLAB_HOST", "web.corp.test")
			want := map[string]glabHost{"Web.Corp.Test": {Subfolder: "a", Own: true}, "web.corp.test": {Subfolder: "b", Own: true, Default: true}}
			if hosts := load(t); !reflect.DeepEqual(hosts, want) {
				t.Fatalf("hosts = %v", hosts)
			}
		})
		t.Run("config key keeps its case", func(t *testing.T) {
			clearGLabEnv(t)
			useConfig(t, "hosts:\n  Web.Corp.Test:\n    subfolder: gitlab\n")
			t.Setenv("GITLAB_HOST", "web.corp.test")
			want := map[string]glabHost{"Web.Corp.Test": {Subfolder: "gitlab", Own: true, Default: true}}
			if hosts := load(t); !reflect.DeepEqual(hosts, want) {
				t.Fatalf("hosts = %v", hosts)
			}
		})
	})
	t.Run("environment", func(t *testing.T) {
		for _, tt := range []struct {
			name, urlHost, urlPath, key, path string
			env                               map[string]string
			extra                             string
		}{
			{"GITLAB_API_HOST legacy path", "web.corp.test", "gitlab/ns/proj", "git.corp.test", "ns/proj",
				map[string]string{"GITLAB_HOST": "git.corp.test", "GITLAB_API_HOST": "web.corp.test/gitlab"}, ""},
			{"subfolder and ssh_host, browser URL", "web.corp.test", "gitlab/ns/proj", "web.corp.test", "ns/proj",
				map[string]string{"GITLAB_HOST": "https://web.corp.test", "GITLAB_SUBFOLDER": "gitlab", "GITLAB_SSH_HOST": "git.corp.test"}, "  web.corp.test:\n    api_host: web.corp.test\n"},
			{"subfolder and ssh_host, git host URL", "git.corp.test", "ns/proj", "web.corp.test", "ns/proj",
				map[string]string{"GL_HOST": "web.corp.test", "GITLAB_SUBFOLDER": "gitlab", "GITLAB_SSH_HOST": "git.corp.test"}, "  web.corp.test:\n    api_host: web.corp.test\n"},
			{"GITLAB_SSH_HOST with no default host", "git.corp.test", "ns/proj", "web.corp.test", "ns/proj",
				map[string]string{"GITLAB_SSH_HOST": "git.corp.test"}, "  web.corp.test:\n    api_host: web.corp.test\n"},
			{"GITLAB_HOST path is not a subfolder", "web.corp.test", "gitlab/ns/proj", "git.corp.test", "ns/proj",
				map[string]string{"GITLAB_HOST": "https://Web.Corp.Test/gitlab/"}, "  git.corp.test:\n    api_host: web.corp.test/gitlab\n"},
		} {
			t.Run(tt.name, func(t *testing.T) {
				clearGLabEnv(t)
				config := "hosts:\n  gitlab.com:\n    api_host: gitlab.com\n    token: x\n"
				useConfig(t, config+tt.extra)
				for name, value := range tt.env {
					t.Setenv(name, value)
				}
				key, path, ok, err := matchGLabHost(tt.urlHost, tt.urlPath, load(t))
				if err != nil || !ok || key != tt.key || path != tt.path {
					t.Fatalf("match = %q %q %v %v, want %q %q", key, path, ok, err, tt.key, tt.path)
				}
			})
		}
	})
}
